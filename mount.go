package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Base directory where LUNs are mounted.  Each LUN gets its own subdirectory
// named after the portal+iqn.
const defaultMountBase = "/var/lib/docker-volumes/docker-iscsi"

// MountInfo holds the paths for a mounted LUN.
type MountInfo struct {
	MountBase   string // /var/lib/docker-volumes/docker-iscsi
	LUNDir      string // .../lun-aa.bb.cc.dd/ (this IS the volume mountpoint)
	VolumeDir   string // same as LUNDir
	DevicePath  string // /dev/disk/by-path/ip-...-lun-0
	IsFormatted bool   // whether we ran mkfs on it
}

// lunDirName creates a stable directory name from portal+iqn.
func lunDirName(portal, iqn string) string {
	// Sanitize portal: replace : and . with _
	p := strings.ReplaceAll(portal, ".", "_")
	p = strings.ReplaceAll(p, ":", "_")
	// Sanitize IQN: replace : with _ but keep dots (existing data uses dots in IQN)
	i := strings.ReplaceAll(iqn, ":", "_")
	return fmt.Sprintf("lun-%s_%s", p, i)
}

// EnsureMount ensures the LUN is logged in, resolved, and mounted. Returns
// mount info. If already mounted, returns the existing paths.
func EnsureMount(mountBase, portal, iqn, fsType string) (*MountInfo, error) {
	if mountBase == "" {
		mountBase = defaultMountBase
	}

	lunDir := filepath.Join(mountBase, lunDirName(portal, iqn))

	info := &MountInfo{
		MountBase: mountBase,
		LUNDir:    lunDir,
		VolumeDir: lunDir,
	}

	// Check if already mounted at our LUN dir.
	mounted, mntSrc := isMounted(lunDir)
	if mounted {
		info.DevicePath = mntSrc
		return info, nil
	}

	// Ensure iSCSI services are running.
	if err := EnsureServices(); err != nil {
		return nil, fmt.Errorf("iscsi services check: %w", err)
	}

	// Login to target.
	if err := Login(portal, iqn); err != nil {
		return nil, fmt.Errorf("iscsi login: %w", err)
	}

	// Set automatic startup.
	if err := SetStartupAutomatic(portal, iqn); err != nil {
		log.Printf("warning: could not set startup=automatic: %v", err)
	}

	// Rescan and settle.
	if err := RescanSession(); err != nil {
		log.Printf("warning: rescan failed: %v", err)
	}

	// Resolve by-path device.
	device, err := ResolveByPath(portal, iqn)
	if err != nil {
		return nil, fmt.Errorf("resolve by-path device: %w", err)
	}
	info.DevicePath = device

	// Create mount directory.
	if err := os.MkdirAll(lunDir, 0o755); err != nil {
		return nil, fmt.Errorf("create mount dir %s: %w", lunDir, err)
	}

	// Determine filesystem type (default ext4).
	if fsType == "" {
		fsType = "ext4"
	}

	// Check if the device has a filesystem. If not, format it. A probe that
	// errors is NOT "blank": treating it that way once meant `mkfs -F` on a
	// LUN that blkid merely failed to read right after an iSCSI login, so any
	// probe error aborts the mount, and "nothing found" must be seen twice
	// (the second time after udev settles) before we format.
	detectedFS, err := detectFilesystem(device)
	if err != nil {
		return nil, fmt.Errorf("refusing to mount: %w", err)
	}
	if detectedFS == "" {
		settleUdev()
		if detectedFS, err = detectFilesystem(device); err != nil {
			return nil, fmt.Errorf("refusing to mount: %w", err)
		}
	}
	if detectedFS == "" {
		// blkid also exits 2 when it cannot open the device, so "nothing
		// found" is only trusted for a readable device whose head is zeroed --
		// what a freshly provisioned LUN looks like.
		if err := requireBlankHead(device); err != nil {
			return nil, fmt.Errorf("refusing to format: %w", err)
		}
		log.Printf("no filesystem detected on %s (probed twice, head zeroed), formatting as %s", device, fsType)
		if err := mkfs(device, fsType); err != nil {
			return nil, fmt.Errorf("format %s: %w", fsType, err)
		}
		info.IsFormatted = true
	} else if detectedFS != fsType {
		log.Printf("warning: device %s has %s filesystem, but driver option requests %s; using existing filesystem", device, detectedFS, fsType)
	}

	// Mount.
	if err := doMount(device, lunDir, fsType, "defaults,_netdev,noatime"); err != nil {
		return nil, fmt.Errorf("mount %s at %s: %w", device, lunDir, err)
	}
	log.Printf("mounted %s at %s", device, lunDir)

	return info, nil
}

// UnmountLUN unmounts the LUN filesystem and logs out the iSCSI session.
func UnmountLUN(mountBase, portal, iqn string) error {
	if mountBase == "" {
		mountBase = defaultMountBase
	}

	lunDir := filepath.Join(mountBase, lunDirName(portal, iqn))

	mounted, _ := isMounted(lunDir)
	if !mounted {
		return nil
	}

	if err := doUnmount(lunDir); err != nil {
		return fmt.Errorf("unmount %s: %w", lunDir, err)
	}
	log.Printf("unmounted %s", lunDir)

	// Clean up the now-empty LUN directory.
	os.Remove(lunDir)

	// Logout from iSCSI.
	return Logout(portal, iqn)
}

// --- Low-level helpers ---

// isMounted checks whether dir is an active mount point and returns the source device.
func isMounted(dir string) (bool, string) {
	// mountpoint -q only succeeds for an exact mountpoint, not parent fs coverage.
	cmd := exec.Command("mountpoint", "-q", dir)
	if err := cmd.Run(); err != nil {
		return false, ""
	}

	cmd = exec.Command("findmnt", "-n", "-M", dir, "-o", "SOURCE", "--noheadings")
	out, err := cmd.Output()
	if err != nil {
		return false, ""
	}
	src := strings.TrimSpace(string(out))
	if src == "" {
		return false, ""
	}
	return true, src
}

// findDeviceMount checks if a block device is currently mounted anywhere.
func findDeviceMount(device string) string {
	cmd := exec.Command("findmnt", "-n", "-S", device, "-o", "TARGET", "--noheadings")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// detectFilesystem returns the filesystem type on a block device. It returns
// ("", nil) only when blkid's low-level probe positively reports no signature
// (exit status 2); every other failure is an error, never "blank".
func detectFilesystem(device string) (string, error) {
	cmd := exec.Command("blkid", "-p", "-s", "TYPE", "-o", "value", device)
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 2 {
			return "", nil
		}
		return "", fmt.Errorf("probe filesystem on %s: %w", device, err)
	}
	fs := strings.TrimSpace(string(out))
	if fs == "" {
		return "", fmt.Errorf("probe filesystem on %s: blkid succeeded but reported no TYPE", device)
	}
	return fs, nil
}

// requireBlankHead returns nil only if the first MiB of device can be read and
// is entirely zero.
func requireBlankHead(device string) error {
	f, err := os.Open(device)
	if err != nil {
		return fmt.Errorf("open %s: %w", device, err)
	}
	defer f.Close()
	buf := make([]byte, 1<<20)
	n, err := io.ReadFull(f, buf)
	if err != nil {
		return fmt.Errorf("read first %d bytes of %s: %w", len(buf), device, err)
	}
	for _, b := range buf[:n] {
		if b != 0 {
			return fmt.Errorf("%s has no recognised filesystem but its first MiB is not blank", device)
		}
	}
	return nil
}

// settleUdev waits for pending udev events so a freshly attached device is
// fully readable before it is probed again.
func settleUdev() {
	if out, err := exec.Command("udevadm", "settle", "--timeout=10").CombinedOutput(); err != nil {
		log.Printf("warning: udevadm settle: %v: %s", err, out)
	}
}

// mkfs formats a block device with the given filesystem type.
func mkfs(device, fsType string) error {
	var cmd *exec.Cmd
	switch fsType {
	case "ext4":
		cmd = exec.Command("mkfs.ext4", "-F", device)
	case "ext3":
		cmd = exec.Command("mkfs.ext3", "-F", device)
	case "xfs":
		cmd = exec.Command("mkfs.xfs", "-f", device)
	case "btrfs":
		cmd = exec.Command("mkfs.btrfs", "-f", device)
	default:
		cmd = exec.Command("mkfs", "-t", fsType, device)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mkfs.%s %s: %w: %s", fsType, device, err, out)
	}
	log.Printf("formatted %s as %s: %s", device, fsType, out)
	return nil
}

func doMount(source, target, fstype, opts string) error {
	cmd := exec.Command("mount", "-t", fstype, "-o", opts, source, target)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mount %s at %s: %w: %s", source, target, err, out)
	}
	return nil
}

func doUnmount(target string) error {
	cmd := exec.Command("umount", target)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("umount %s: %w: %s", target, err, out)
	}
	return nil
}

func ensureSubDir(path string) {
	if err := os.MkdirAll(path, 0o755); err != nil {
		log.Printf("warning: create volume dir %s: %v", path, err)
	}
}
