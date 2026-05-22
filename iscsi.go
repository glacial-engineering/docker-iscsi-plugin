package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const iscsiadmCheckTimeout = 5 * time.Second

// iSCSI operations wrapper around iscsiadm.
// Designed for Debian/Raspbian open-iscsi package.

// Discover runs sendtargets discovery and returns whether the target was found.
func Discover(portal, iqn string) (bool, error) {
	// Discovery populates the node DB record.
	cmd := exec.Command("iscsiadm", "-m", "discovery", "-t", "sendtargets", "-p", portal)
	out, err := cmd.CombinedOutput()
	if err != nil {
		outStr := string(out)
		// Some errors are benign (e.g. record already exists), but network/auth
		// failures should be propagated. We log and continue to the verification
		// step; if the target is visible there, we treat discovery as OK.
		if strings.Contains(outStr, "already exists") {
			log.Printf("discovery: target record already exists for %s@%s", portal, iqn)
		} else {
			log.Printf("discovery warning: %v: %s", err, outStr)
		}
	}

	// Verify target appears in discovery list.
	cmd = exec.Command("iscsiadm", "-m", "discovery", "-t", "st", "-p", portal)
	out, err = cmd.CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("check discovery: %w: %s", err, out)
	}
	return strings.Contains(string(out), iqn), nil
}

// EnsureNodeRecord creates the persistent node DB entry so login works.
func EnsureNodeRecord(portal, iqn string) error {
	cmd := exec.Command("iscsiadm", "-m", "node", "-T", iqn, "-p", portal, "-o", "new")
	out, err := cmd.CombinedOutput()
	if err != nil {
		// "already exists" is fine.
		if strings.Contains(string(out), "already exists") {
			return nil
		}
		return fmt.Errorf("create node record: %w: %s", err, out)
	}
	return nil
}

// SetStartupAutomatic configures the target to login on boot.
func SetStartupAutomatic(portal, iqn string) error {
	cmd := exec.Command("iscsiadm", "-m", "node", "-T", iqn, "-p", portal,
		"--op", "update", "-n", "node.startup", "-v", "automatic")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("set startup=automatic: %w: %s", err, out)
	}
	log.Printf("startup=automatic set: %s", out)
	return nil
}

// Login connects to the iSCSI target. Returns immediately if already logged in.
func Login(portal, iqn string) error {
	// Check existing session first.
	exists, _ := SessionExists(iqn)
	if exists {
		log.Printf("iSCSI session already active for %s", iqn)
		return nil
	}

	cmd := exec.Command("iscsiadm", "--mode", "node",
		"--targetname", iqn, "--portal", portal, "--login")
	out, err := cmd.CombinedOutput()
	if err != nil {
		// If "No records found", recreate the node DB and retry.
		if strings.Contains(string(out), "No records found") {
			log.Printf("No iSCSI node records found, recreating...")

			if err := DiscoverAndLogin(portal, iqn); err != nil {
				return err
			}
			return nil
		}
		return fmt.Errorf("iscsi login: %w: %s", err, out)
	}
	log.Printf("iSCSI login success: %s", out)
	return nil
}

// Logout disconnects from the iSCSI target.
func Logout(portal, iqn string) error {
	cmd := exec.Command("iscsiadm", "--mode", "node",
		"--targetname", iqn, "--portal", portal, "--logout")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("iscsi logout: %w: %s", err, out)
	}
	log.Printf("iSCSI logout: %s", out)
	return nil
}

// SessionExists checks if there's an active session for the given IQN.
func SessionExists(iqn string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), iscsiadmCheckTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "iscsiadm", "-m", "session")
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return false, fmt.Errorf("check session timed out after %s", iscsiadmCheckTimeout)
	}
	if err != nil {
		return false, fmt.Errorf("check session: %w: %s", err, out)
	}
	return strings.Contains(string(out), iqn), nil
}

// NodeRecordExists checks if the iSCSI node DB has a record for this target.
func NodeRecordExists(iqn string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), iscsiadmCheckTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "iscsiadm", "-m", "node")
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return false, fmt.Errorf("check node record timed out after %s", iscsiadmCheckTimeout)
	}
	if err != nil {
		return false, fmt.Errorf("check node record: %w: %s", err, out)
	}
	return strings.Contains(string(out), iqn), nil
}

// ResolveByPath finds the stable by-path device for the LUN.
// Pattern: /dev/disk/by-path/ip-192.168.10.10:3260-iscsi-iqn.xxx-lun-*
func ResolveByPath(portal, iqn string) (string, error) {
	host, port := splitPortal(portal)

	// by-path device names use the actual IQN with dots, not underscores
	pattern := fmt.Sprintf("/dev/disk/by-path/ip-%s:%s-iscsi-%s-lun-*", host, port, iqn)

	files, err := resolveByPathGlob(pattern)
	switch {
	case err != nil:
		return "", fmt.Errorf("glob by-path devices (%s): %w", pattern, err)
	case len(files) == 0:
		return "", fmt.Errorf("no by-path device found for pattern %s — session may not be established yet", pattern)
	case len(files) > 1:
		log.Printf("multiple by-path devices matched %s, using first: %v", pattern, files)
	}

	// Sort would be ideal but for single LUN case, head -n1 equivalent suffices.
	return files[0], nil
}

// RescanSession triggers a session rescan + udev settle so new devices appear.
// Returns an error if rescan or settle fails.
func RescanSession() error {
	cmd := exec.Command("iscsiadm", "-m", "session", "-R")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("iscsiadm rescan: %w: %s", err, out)
	}
	if len(out) > 0 {
		log.Printf("rescan output: %s", out)
	}

	// Wait for udev events to settle.
	cmd = exec.Command("udevadm", "settle")
	out, err = cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("udevadm settle: %w: %s", err, out)
	}
	if len(out) > 0 {
		log.Printf("udevadm settle: %s", out)
	}

	// Poll for device appearance with a short backoff instead of a fixed sleep.
	return nil
}

// WaitForDevice polls for the by-path device to appear after a rescan.
func WaitForDevice(portal, iqn string, maxWait time.Duration) (string, error) {
	deadline := time.Now().Add(maxWait)
	interval := 200 * time.Millisecond
	for time.Now().Before(deadline) {
		device, err := ResolveByPath(portal, iqn)
		if err == nil && device != "" {
			return device, nil
		}
		time.Sleep(interval)
		if interval < time.Second {
			interval += 200 * time.Millisecond
		}
	}
	return "", fmt.Errorf("device for %s@%s did not appear within %v", portal, iqn, maxWait)
}

// EnsureServices verifies iscsid and open-iscsi are running.
// Tolerates non-systemd environments by falling back to pgrep.
func EnsureServices() error {
	// Try systemctl first.
	for _, svc := range []string{"iscsid", "open-iscsi"} {
		cmd := exec.Command("systemctl", "is-active", svc)
		out, err := cmd.CombinedOutput()
		if err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "active") {
			continue
		}
		// systemctl check failed — fall back to checking if the daemon process exists.
		cmd = exec.Command("pgrep", "-x", "iscsid")
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("service %s is not active and iscsid process not found (systemctl output: %s)", svc, out)
		}
	}
	return nil
}

// --- Helper functions ---

// splitPortal splits a portal string like "192.168.1.1:3260" or "[::1]:3260"
// into host and port. Defaults to port 3260 if not present.
func splitPortal(portal string) (host, port string) {
	host, port, err := net.SplitHostPort(portal)
	if err != nil {
		return portal, "3260"
	}
	return host, port
}

// resolveByPath reads /dev/disk/by-path/ and finds iSCSI LUN devices.
// Uses filepath.Glob which handles the * wildcard natively.
func resolveByPathGlob(pattern string) ([]string, error) {
	return filepath.Glob(pattern)
}

// DiscoverAndLogin is the full recovery sequence: delete old DB, discover, create, login.
func DiscoverAndLogin(portal, iqn string) error {
	// Delete any stale node record first.
	cmd := exec.Command("iscsiadm", "-m", "node", "-T", iqn, "-p", portal, "-o", "delete")
	out, _ := cmd.CombinedOutput()
	if len(out) > 0 {
		log.Printf("deleted old node record: %s", out)
	}

	// Discovery
	found, err := Discover(portal, iqn)
	if err != nil {
		return fmt.Errorf("discovery: %w", err)
	}
	if !found {
		return fmt.Errorf("target %s not found on portal %s", iqn, portal)
	}

	// Create node record
	if err := EnsureNodeRecord(portal, iqn); err != nil {
		return fmt.Errorf("node record: %w", err)
	}

	// Set automatic startup
	if err := SetStartupAutomatic(portal, iqn); err != nil {
		log.Printf("warning: set startup automatic: %v", err)
	}

	// Login
	return Login(portal, iqn)
}
