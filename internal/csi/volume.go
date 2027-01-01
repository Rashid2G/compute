package csi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

var (
	// ErrDriverNotFound is returned when no VolumeDriver is registered for a driver or storage class.
	ErrDriverNotFound = errors.New("csi: volume driver not found")

	// ErrDriverNotImplemented is returned by stub extension-point drivers (e.g. lvm-thin, zfs, nfs).
	ErrDriverNotImplemented = errors.New("csi: volume driver not implemented")
)

// SnapshotMeta describes a created point-in-time volume snapshot.
type SnapshotMeta struct {
	SnapshotID string    `json:"snapshot_id"`
	VolumeID   string    `json:"volume_id"`
	Path       string    `json:"path"`
	SizeBytes  int64     `json:"size_bytes"`
	Digest     string    `json:"digest,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// VolumeDriver defines the contract for node-local persistent volume lifecycle operations.
type VolumeDriver interface {
	Name() string
	Create(ctx context.Context, id string, sizeMB int64) (string, error)
	Resize(ctx context.Context, id string, newSizeMB int64) error
	Delete(ctx context.Context, id string) error
	Snapshot(ctx context.Context, volumeID, snapshotID string) (SnapshotMeta, error)
	RestoreFromSnapshot(ctx context.Context, volumeID, snapshotPath string) (string, error)
	Path(id string) string
}

// VolumeManager manages registered VolumeDrivers and maps storage classes to drivers.
type VolumeManager struct {
	mu      sync.RWMutex
	drivers map[string]VolumeDriver
	classes map[string]string
}

// NewVolumeManager returns a VolumeManager pre-populated with default storage class
// mappings and extension-point stubs for lvm-thin, zfs, and nfs.
func NewVolumeManager() *VolumeManager {
	vm := &VolumeManager{
		drivers: make(map[string]VolumeDriver),
		classes: map[string]string{
			"":           "local-ext4",
			"default":    "local-ext4",
			"local-ext4": "local-ext4",
			"lvm-thin":   "lvm-thin",
			"zfs":        "zfs",
			"nfs":        "nfs",
		},
	}
	for _, stubName := range []string{"lvm-thin", "zfs", "nfs"} {
		vm.drivers[stubName] = NewStubDriver(stubName)
	}
	return vm
}

// RegisterDriver registers or replaces a VolumeDriver by its Name().
func (m *VolumeManager) RegisterDriver(driver VolumeDriver) error {
	if driver == nil {
		return errors.New("csi: cannot register nil volume driver")
	}
	name := strings.TrimSpace(driver.Name())
	if name == "" {
		return errors.New("csi: volume driver name is required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.drivers[name] = driver
	if _, exists := m.classes[name]; !exists {
		m.classes[name] = name
	}
	return nil
}

// RegisterStorageClass maps a logical storage class name to a registered driver name.
func (m *VolumeManager) RegisterStorageClass(className, driverName string) error {
	className = strings.TrimSpace(className)
	driverName = strings.TrimSpace(driverName)
	if driverName == "" {
		return errors.New("csi: driver name is required for storage class mapping")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.classes[className] = driverName
	return nil
}

// Driver returns the registered VolumeDriver with the given name.
func (m *VolumeManager) Driver(name string) (VolumeDriver, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	d, ok := m.drivers[strings.TrimSpace(name)]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrDriverNotFound, name)
	}
	return d, nil
}

// DriverForClass resolves the VolumeDriver serving className.
func (m *VolumeManager) DriverForClass(className string) (VolumeDriver, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	key := strings.TrimSpace(className)
	driverName, ok := m.classes[key]
	if !ok {
		return nil, fmt.Errorf("%w: storage class %q", ErrDriverNotFound, className)
	}
	d, ok := m.drivers[driverName]
	if !ok {
		return nil, fmt.Errorf("%w: driver %q for class %q", ErrDriverNotFound, driverName, className)
	}
	return d, nil
}

// StubDriver is a placeholder VolumeDriver marking an extension point
// (e.g., lvm-thin, zfs, nfs) that has not yet been backed by a host driver.
type StubDriver struct {
	name string
}

// NewStubDriver constructs a StubDriver with the given driver name.
func NewStubDriver(name string) *StubDriver {
	return &StubDriver{name: name}
}

func (s *StubDriver) Name() string { return s.name }

func (s *StubDriver) Create(_ context.Context, _ string, _ int64) (string, error) {
	return "", fmt.Errorf("%w: %s", ErrDriverNotImplemented, s.name)
}

func (s *StubDriver) Resize(_ context.Context, _ string, _ int64) error {
	return fmt.Errorf("%w: %s", ErrDriverNotImplemented, s.name)
}

func (s *StubDriver) Delete(_ context.Context, _ string) error {
	return fmt.Errorf("%w: %s", ErrDriverNotImplemented, s.name)
}

func (s *StubDriver) Snapshot(_ context.Context, _, _ string) (SnapshotMeta, error) {
	return SnapshotMeta{}, fmt.Errorf("%w: %s", ErrDriverNotImplemented, s.name)
}

func (s *StubDriver) RestoreFromSnapshot(_ context.Context, _, _ string) (string, error) {
	return "", fmt.Errorf("%w: %s", ErrDriverNotImplemented, s.name)
}

func (s *StubDriver) Path(_ string) string { return "" }
