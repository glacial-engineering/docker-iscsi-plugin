package main

import (
	"testing"
)

func TestValidatePortal(t *testing.T) {
	tests := []struct {
		name   string
		portal string
		want   bool
	}{
		{"empty", "", false},
		{"valid IPv4", "192.168.1.1:3260", true},
		{"valid IPv6", "[::1]:3260", true},
		{"no port", "192.168.1.1", false},
		{"bad port", "192.168.1.1:abc", false},
		{"extra colon", "192.168.1.1:3260:extra", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validatePortal(tt.portal)
			got := err == nil
			if got != tt.want {
				t.Errorf("validatePortal(%q) = %v, want %v", tt.portal, err, tt.want)
			}
		})
	}
}

func TestValidateIQN(t *testing.T) {
	tests := []struct {
		name string
		iqn  string
		want bool
	}{
		{"empty", "", false},
		{"valid", "iqn.1992-08.com.example:diskstation.target-1.abcdef", true},
		{"missing date", "iqn.com.vendor:id", false},
		{"wildcard", "iqn.*", false},
		{"with path sep", "iqn.2020-01.com.test:foo/bar", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateIQN(tt.iqn)
			got := err == nil
			if got != tt.want {
				t.Errorf("validateIQN(%q) = %v, want %v", tt.iqn, err, tt.want)
			}
		})
	}
}


func TestSplitPortal(t *testing.T) {
	tests := []struct {
		portal    string
		wantHost  string
		wantPort  string
	}{
		{"192.168.1.1:3260", "192.168.1.1", "3260"},
		{"[::1]:3260", "::1", "3260"},
		{"192.168.1.1", "192.168.1.1", "3260"},
		{"[2001:db8::1]:3260", "2001:db8::1", "3260"},
	}
	for _, tt := range tests {
		host, port := splitPortal(tt.portal)
		if host != tt.wantHost || port != tt.wantPort {
			t.Errorf("splitPortal(%q) = (%q, %q), want (%q, %q)", tt.portal, host, port, tt.wantHost, tt.wantPort)
		}
	}
}

func TestPluginState(t *testing.T) {
	ps := NewPluginState("")

	// Get non-existent LUN
	_, ok := ps.GetLUN("1.2.3.4:3260", "iqn.test")
	if ok {
		t.Error("GetLUN on empty state should return false")
	}

	// Upsert and get
	ps.UpsertLUN("1.2.3.4:3260", "iqn.test", func(lun *LUNState) {
		lun.RefCount = 1
		lun.MountPoint = "/mnt/test"
	})
	lun, ok := ps.GetLUN("1.2.3.4:3260", "iqn.test")
	if !ok {
		t.Fatal("GetLUN after UpsertLUN should return true")
	}
	if lun.RefCount != 1 || lun.MountPoint != "/mnt/test" {
		t.Errorf("unexpected LUN state: %+v", lun)
	}

	// IncrRef
	ref, ok := ps.IncrRef("1.2.3.4:3260", "iqn.test")
	if !ok || ref != 2 {
		t.Errorf("IncrRef = (%d, %v), want (2, true)", ref, ok)
	}

	// DecrRef
	ref, ok = ps.DecrRef("1.2.3.4:3260", "iqn.test")
	if !ok || ref != 1 {
		t.Errorf("DecrRef = (%d, %v), want (1, true)", ref, ok)
	}

	// DecrRef on non-existent
	_, ok = ps.DecrRef("9.9.9.9:3260", "iqn.missing")
	if ok {
		t.Error("DecrRef on missing LUN should return false")
	}

	// ListLUNs
	luns := ps.ListLUNs()
	if len(luns) != 1 {
		t.Errorf("ListLUNs len = %d, want 1", len(luns))
	}

	// DeleteLUN
	ps.DeleteLUN("1.2.3.4:3260", "iqn.test")
	_, ok = ps.GetLUN("1.2.3.4:3260", "iqn.test")
	if ok {
		t.Error("GetLUN after DeleteLUN should return false")
	}
}
