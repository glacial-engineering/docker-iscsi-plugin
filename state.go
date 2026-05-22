package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// StateFile is written to /var/run/ so it survives plugin restarts but not
// full host reboots.  On reboot the kernel + open-iscsi initiator reconnect
// automatically; we rebuild state from live system state on startup.
const defaultStatePath = "/var/run/docker-iscsi-plugin/state.json"

// LUNState tracks per-target iSCSI session + mount bookkeeping.
type LUNState struct {
	Portal     string `json:"portal"` // e.g. "192.168.10.10:3260"
	IQN        string `json:"iqn"`    // target IQN
	DevicePath string `json:"device"` // resolved by-path device
	MountPoint string `json:"mount"`  // top-level ext4 mount dir
	RefCount   int    `json:"ref"`    // number of active volumes using this LUN
	Formatted  bool   `json:"fmt"`    // whether we ran mkfs.ext4 on first use
}

// VolumeEntry maps a Docker volume name to its LUN and options.
type VolumeEntry struct {
	Portal string `json:"portal"`
	IQN    string `json:"iqn"`
	FSType string `json:"fs_type,omitempty"`
}

// PluginState persists across restarts.
type PluginState struct {
	mu      sync.RWMutex
	LUNs    map[string]*LUNState  // key = "portal@iqn"
	Volumes map[string]*VolumeEntry // key = Docker volume name
	path    string                  // path to state file
}

func NewPluginState(path string) *PluginState {
	if path == "" {
		path = defaultStatePath
	}
	return &PluginState{
		LUNs:    make(map[string]*LUNState),
		Volumes: make(map[string]*VolumeEntry),
		path:    path,
	}
}

func (ps *PluginState) Key(portal, iqn string) string {
	return fmt.Sprintf("%s@%s", portal, iqn)
}

// Load reads persisted state from disk, or starts fresh if the file doesn't
// exist (normal on first run or after reboot).
func (ps *PluginState) Load() error {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	data, err := os.ReadFile(ps.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // fresh start
		}
		return fmt.Errorf("read state file: %w", err)
	}

	var loaded struct {
		LUNs    map[string]*LUNState    `json:"luns"`
		Volumes map[string]*VolumeEntry `json:"volumes"`
	}
	if err := json.Unmarshal(data, &loaded); err != nil {
		return fmt.Errorf("decode state file: %w", err)
	}

	ps.LUNs = loaded.LUNs
	if ps.LUNs == nil {
		ps.LUNs = make(map[string]*LUNState)
	}
	ps.Volumes = loaded.Volumes
	if ps.Volumes == nil {
		ps.Volumes = make(map[string]*VolumeEntry)
	}
	return nil
}

// Save writes current state atomically (write to tmp, rename).
func (ps *PluginState) Save() error {
	ps.mu.RLock()
	defer ps.mu.RUnlock()

	dir := filepath.Dir(ps.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}

	tmp, err := os.CreateTemp(dir, "state-*.json.tmp")
	if err != nil {
		return fmt.Errorf("create temp state file: %w", err)
	}
	defer func() {
		tmp.Close()
		os.Remove(tmp.Name())
	}()

	enc := json.NewEncoder(tmp)
	enc.SetIndent("", "  ")
	if err := enc.Encode(map[string]any{"luns": ps.LUNs, "volumes": ps.Volumes}); err != nil {
		return fmt.Errorf("encode state: %w", err)
	}

	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close state file: %w", err)
	}

	if err := os.Rename(tmp.Name(), ps.path); err != nil {
		return fmt.Errorf("rename state file: %w", err)
	}
	return nil
}

// GetLUN returns a copy of the state for a portal+iqn pair.
// Callers cannot mutate shared state through the returned value.
func (ps *PluginState) GetLUN(portal, iqn string) (LUNState, bool) {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	lun, ok := ps.LUNs[ps.Key(portal, iqn)]
	if !ok {
		return LUNState{}, false
	}
	return *lun, true
}

// UpsertLUN creates or updates a LUN entry.
func (ps *PluginState) UpsertLUN(portal, iqn string, fn func(*LUNState)) {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	key := ps.Key(portal, iqn)
	lun, ok := ps.LUNs[key]
	if !ok {
		lun = &LUNState{Portal: portal, IQN: iqn}
		ps.LUNs[key] = lun
	}
	fn(lun)
}

// DeleteLUN removes a LUN entry from state.
func (ps *PluginState) DeleteLUN(portal, iqn string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	delete(ps.LUNs, ps.Key(portal, iqn))
}

// IncrRef increments the reference count and returns the new value.
// The second return value is false if the LUN does not exist.
func (ps *PluginState) IncrRef(portal, iqn string) (int, bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	lun, ok := ps.LUNs[ps.Key(portal, iqn)]
	if !ok {
		return 0, false
	}
	lun.RefCount++
	return lun.RefCount, true
}

// DecrRef decrements the reference count and returns the new value.
// The second return value is false if the LUN does not exist.
func (ps *PluginState) DecrRef(portal, iqn string) (int, bool) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	lun, ok := ps.LUNs[ps.Key(portal, iqn)]
	if !ok {
		return 0, false
	}
	if lun.RefCount > 0 {
		lun.RefCount--
	}
	return lun.RefCount, true
}

// ListLUNs returns a snapshot of all LUN states.
func (ps *PluginState) ListLUNs() []LUNState {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	result := make([]LUNState, 0, len(ps.LUNs))
	for _, lun := range ps.LUNs {
		result = append(result, *lun)
	}
	return result
}

// PutVolume stores a volume name → LUN mapping.
func (ps *PluginState) PutVolume(name string, entry *VolumeEntry) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.Volumes[name] = entry
}

// GetVolume retrieves the volume entry for a Docker volume name.
func (ps *PluginState) GetVolume(name string) (*VolumeEntry, bool) {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	v, ok := ps.Volumes[name]
	if !ok {
		return nil, false
	}
	copy := *v
	return &copy, true
}

// DeleteVolume removes a volume name mapping.
func (ps *PluginState) DeleteVolume(name string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	delete(ps.Volumes, name)
}

// ListVolumes returns all volume entries.
func (ps *PluginState) ListVolumes() map[string]VolumeEntry {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	result := make(map[string]VolumeEntry, len(ps.Volumes))
	for k, v := range ps.Volumes {
		result[k] = *v
	}
	return result
}
