package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRequireBlankHead(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	zero := write("zero", make([]byte, 2<<20))
	if err := requireBlankHead(zero); err != nil {
		t.Errorf("zeroed device: want nil, got %v", err)
	}

	dirty := make([]byte, 2<<20)
	dirty[4096] = 0x53 // a stray byte inside the first MiB, e.g. an unknown superblock
	if err := requireBlankHead(write("dirty", dirty)); err == nil {
		t.Error("non-blank head: want error, got nil")
	}

	if err := requireBlankHead(write("short", make([]byte, 512))); err == nil {
		t.Error("device shorter than 1 MiB: want error, got nil")
	}

	if err := requireBlankHead(filepath.Join(dir, "missing")); err == nil {
		t.Error("unreadable device: want error, got nil")
	}
}

func TestDetectFilesystemUnreadableIsNotBlank(t *testing.T) {
	if _, err := os.Stat("/sbin/blkid"); err != nil {
		if _, err := os.Stat("/usr/sbin/blkid"); err != nil {
			t.Skip("blkid not installed")
		}
	}
	// blkid exits 2 for a path it cannot open; EnsureMount must still not format,
	// which is what the requireBlankHead gate guarantees.
	fs, err := detectFilesystem(filepath.Join(t.TempDir(), "missing"))
	if err == nil && fs == "" {
		if err := requireBlankHead(filepath.Join(t.TempDir(), "missing")); err == nil {
			t.Fatal("missing device would have been formatted")
		}
	}
}
