package main

import (
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
)

var (
	socketPath = flag.String("socket", "/run/libplugins/docker-iscsi/exec.sock", "Unix socket path for Docker plugin")
	statePath  = flag.String("state", "/var/run/docker-iscsi-plugin/state.json", "State file path")
	mountBase  = flag.String("mount-base", "/var/lib/docker-volumes/docker-iscsi", "Base directory for LUN mounts")
)

func main() {
	flag.Parse()

	log.SetFlags(log.LstdFlags | log.Lmicroseconds | log.Lshortfile)
	log.Printf("starting docker-iscsi volume plugin")

	// Ensure socket directory exists.
	sockDir := filepath.Dir(*socketPath)
	if err := os.MkdirAll(sockDir, 0o755); err != nil {
		log.Fatalf("create socket dir %s: %v", sockDir, err)
	}

	// Clean up stale socket.
	os.Remove(*socketPath)

	// Initialize state.
	state := NewPluginState(*statePath)
	if err := state.Load(); err != nil {
		log.Printf("warning: load state: %v (starting fresh)", err)
	}

	// On startup, reconcile state with actual system:
	// Remove any LUN entries that have no active iSCSI session.
	reconcileState(state, *mountBase)

	// Create plugin handler.
	vp := NewVolumePlugin(state, *mountBase)

	// Set up HTTP routes per Docker plugin protocol.
	mux := http.NewServeMux()
	mux.HandleFunc("/_ping", vp.ping)
	mux.HandleFunc("/_proto", vp.proto)
	mux.HandleFunc("/Plugin.Activate", vp.activate)
	mux.HandleFunc("/VolumeDriver.Capabilities", vp.capabilities)
	mux.HandleFunc("/VolumeDriver.Create", vp.create)
	mux.HandleFunc("/VolumeDriver.Get", vp.get)
	mux.HandleFunc("/VolumeDriver.List", vp.list)
	mux.HandleFunc("/VolumeDriver.Mount", vp.mount)
	mux.HandleFunc("/VolumeDriver.Path", vp.path)
	mux.HandleFunc("/VolumeDriver.Unmount", vp.unmount)
	mux.HandleFunc("/VolumeDriver.Remove", vp.destroy)

	listener, err := net.Listen("unix", *socketPath)
	if err != nil {
		log.Fatalf("listen on %s: %v", *socketPath, err)
	}
	// Restrict socket permissions so only root/Docker can connect.
	os.Chmod(*socketPath, 0o660)

	log.Printf("listening on %s", *socketPath)

	// Graceful shutdown on SIGTERM/SIGINT.
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
		sig := <-sigCh
		log.Printf("received %v, shutting down", sig)
		listener.Close()
	}()

	if err := http.Serve(listener, mux); err != nil && err != http.ErrServerClosed {
		log.Fatalf("serve: %v", err)
	}

	log.Printf("plugin stopped")
}

// reconcileState removes stale LUN entries from state that no longer have an
// active iSCSI session.  This handles the reboot case where the plugin state
// file may persist but sessions were torn down (or conversely, auto-reconnected
// by open-iscsi).
func reconcileState(state *PluginState, mountBase string) {
	for _, lun := range state.ListLUNs() {
		active, err := SessionExists(lun.IQN)
		if err != nil {
			log.Printf("reconcile: session check failed for %s@%s: %v", lun.Portal, lun.IQN, err)
			continue
		}

		if !active {
			log.Printf("reconcile: session for %s@%s not active, clearing state", lun.Portal, lun.IQN)
			if lun.MountPoint != "" {
				os.Remove(lun.MountPoint)
			}
			state.DeleteLUN(lun.Portal, lun.IQN)
			continue
		}

		mounted, _ := isMounted(lun.MountPoint)
		if !mounted {
			log.Printf("reconcile: %s@%s session active but %s not mounted, remounting", lun.Portal, lun.IQN, lun.MountPoint)
			info, mountErr := EnsureMount(mountBase, lun.Portal, lun.IQN, "")
			if mountErr != nil {
				log.Printf("reconcile: remount failed for %s@%s: %v", lun.Portal, lun.IQN, mountErr)
				state.UpsertLUN(lun.Portal, lun.IQN, func(existing *LUNState) {
					existing.RefCount = 0
				})
				os.Remove(lun.MountPoint)
				continue
			}

			state.UpsertLUN(lun.Portal, lun.IQN, func(existing *LUNState) {
				existing.DevicePath = info.DevicePath
				existing.MountPoint = info.LUNDir
			})
		}
	}

	if err := state.Save(); err != nil {
		log.Printf("reconcile save error: %v", err)
	}
}
