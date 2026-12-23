package csi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	// LocalExt4DriverName is the canonical name of the local sparse ext4 VolumeDriver.
	LocalExt4DriverName = "local-ext4"
)

// FormatFunc formats a raw disk image file at path.
type FormatFunc func(ctx context.Context, path string) error

// ResizeFSFunc resizes a filesystem inside the disk image at path after file truncation.
type ResizeFSFunc func(ctx context.Context, path string) error

// LocalExt4Option configures a LocalExt4Driver.
type LocalExt4Option func(*LocalExt4Driver)

// WithFormatter overrides the default mkfs.ext4 formatter (useful for unit tests without root/mkfs).
func WithFormatter(fn FormatFunc) LocalExt4Option {
	return func(d *LocalExt4Driver) {
		if fn != nil {
			d.formatter = fn
		}
	}
}

// WithResizer overrides the default resize2fs helper.
func WithResizer(fn ResizeFSFunc) LocalExt4Option {
	return func(d *LocalExt4Driver) {
		if fn != nil {
			d.resizer = fn
		}
	}
}

// LocalExt4Driver implements VolumeDriver backed by sparse ext4 image files under <stateDir>/volumes/.
type LocalExt4Driver struct {
	volumesDir   string
	snapshotsDir string
	formatter    FormatFunc
	resizer      ResizeFSFunc
}

// NewLocalExt4Driver creates a LocalExt4Driver storing volumes at <stateDir>/volumes/.
func NewLocalExt4Driver(stateDir string, opts ...LocalExt4Option) (*LocalExt4Driver, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, errors.New("csi: stateDir is required")
	}
	absState, err := filepath.Abs(stateDir)
	if err != nil {
		return nil, fmt.Errorf("csi: resolve stateDir: %w", err)
	}
	volumesDir := filepath.Join(absState, "volumes")
	snapshotsDir := filepath.Join(volumesDir, "snapshots")
	for _, dir := range []string{volumesDir, snapshotsDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("csi: create volume dir %s: %w", dir, err)
		}
	}

	d := &LocalExt4Driver{
		volumesDir:   volumesDir,
		snapshotsDir: snapshotsDir,
		formatter:    defaultFormatExt4,
		resizer:      defaultResizeExt4,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	return d, nil
}

func (d *LocalExt4Driver) Name() string {
	return LocalExt4DriverName
}

func (d *LocalExt4Driver) Path(id string) string {
	return filepath.Join(d.volumesDir, id+".ext4")
}

func (d *LocalExt4Driver) snapshotPath(snapshotID string) string {
	return filepath.Join(d.snapshotsDir, snapshotID+".ext4")
}

func validateVolumeID(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("csi: volume/snapshot id is required")
	}
	if strings.Contains(id, "/") || strings.Contains(id, "\\") || strings.Contains(id, "..") {
		return fmt.Errorf("csi: invalid id %q", id)
	}
	return nil
}

// Create creates a sparse ext4 disk image of sizeMB megabytes and formats it.
func (d *LocalExt4Driver) Create(ctx context.Context, id string, sizeMB int64) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateVolumeID(id); err != nil {
		return "", err
	}
	if sizeMB <= 0 {
		return "", fmt.Errorf("csi: volume sizeMB must be > 0, got %d", sizeMB)
	}

	dst := d.Path(id)
	if _, err := os.Stat(dst); err == nil {
		return "", fmt.Errorf("csi: volume %q already exists at %s", id, dst)
	}

	tmp, err := os.CreateTemp(d.volumesDir, ".create-"+id+"-*.tmp")
	if err != nil {
		return "", fmt.Errorf("csi: create temp volume file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	sizeBytes := sizeMB * 1024 * 1024
	if err := tmp.Truncate(sizeBytes); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("csi: allocate sparse volume %q: %w", id, err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("csi: close temp volume %q: %w", id, err)
	}

	if err := d.formatter(ctx, tmpPath); err != nil {
		return "", fmt.Errorf("csi: format volume %q: %w", id, err)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return "", fmt.Errorf("csi: commit volume %q: %w", id, err)
	}
	cleanup = false
	return dst, nil
}

// Resize grows an existing volume image to newSizeMB and invokes resize2fs (or the configured resizer).
func (d *LocalExt4Driver) Resize(ctx context.Context, id string, newSizeMB int64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateVolumeID(id); err != nil {
		return err
	}
	if newSizeMB <= 0 {
		return fmt.Errorf("csi: newSizeMB must be > 0, got %d", newSizeMB)
	}

	path := d.Path(id)
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("csi: stat volume %q: %w", id, err)
	}

	newBytes := newSizeMB * 1024 * 1024
	if newBytes < info.Size() {
		return fmt.Errorf("csi: shrinking volume %q is not supported (%d -> %d bytes)", id, info.Size(), newBytes)
	}
	if newBytes == info.Size() {
		return nil
	}

	if err := os.Truncate(path, newBytes); err != nil {
		return fmt.Errorf("csi: truncate volume %q to %d bytes: %w", id, newBytes, err)
	}
	if err := d.resizer(ctx, path); err != nil {
		return fmt.Errorf("csi: resize2fs volume %q: %w", id, err)
	}
	return nil
}

// Delete removes the volume image file for id. It is idempotent if already absent.
func (d *LocalExt4Driver) Delete(_ context.Context, id string) error {
	if err := validateVolumeID(id); err != nil {
		return err
	}
	if err := os.Remove(d.Path(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("csi: delete volume %q: %w", id, err)
	}
	return nil
}

// Snapshot creates a COW/reflink/sparse snapshot of volumeID at snapshots/<snapshotID>.ext4.
func (d *LocalExt4Driver) Snapshot(ctx context.Context, volumeID, snapshotID string) (SnapshotMeta, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SnapshotMeta{}, err
	}
	if err := validateVolumeID(volumeID); err != nil {
		return SnapshotMeta{}, err
	}
	if err := validateVolumeID(snapshotID); err != nil {
		return SnapshotMeta{}, err
	}

	src := d.Path(volumeID)
	if _, err := os.Stat(src); err != nil {
		return SnapshotMeta{}, fmt.Errorf("csi: source volume %q not found: %w", volumeID, err)
	}

	dst := d.snapshotPath(snapshotID)
	tmpPath := dst + ".tmp"
	_ = os.Remove(tmpPath)
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := cloneFileCOW(src, tmpPath); err != nil {
		return SnapshotMeta{}, fmt.Errorf("csi: snapshot clone %q -> %q: %w", volumeID, snapshotID, err)
	}

	digest, sizeBytes, err := hashFileSHA256(tmpPath)
	if err != nil {
		return SnapshotMeta{}, fmt.Errorf("csi: hash snapshot %q: %w", snapshotID, err)
	}

	if err := os.Rename(tmpPath, dst); err != nil {
		return SnapshotMeta{}, fmt.Errorf("csi: commit snapshot %q: %w", snapshotID, err)
	}
	cleanup = false

	return SnapshotMeta{
		SnapshotID: snapshotID,
		VolumeID:   volumeID,
		Path:       dst,
		SizeBytes:  sizeBytes,
		Digest:     digest,
		CreatedAt:  time.Now().UTC(),
	}, nil
}

// RestoreFromSnapshot clones snapshotPath into a new volume image for volumeID.
func (d *LocalExt4Driver) RestoreFromSnapshot(ctx context.Context, volumeID, snapshotPath string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := validateVolumeID(volumeID); err != nil {
		return "", err
	}
	if _, err := os.Stat(snapshotPath); err != nil {
		return "", fmt.Errorf("csi: snapshot %q not found: %w", snapshotPath, err)
	}

	dst := d.Path(volumeID)
	tmpPath := dst + ".tmp"
	_ = os.Remove(tmpPath)
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := cloneFileCOW(snapshotPath, tmpPath); err != nil {
		return "", fmt.Errorf("csi: restore volume %q from snapshot: %w", volumeID, err)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return "", fmt.Errorf("csi: commit restored volume %q: %w", volumeID, err)
	}
	cleanup = false
	return dst, nil
}

func defaultFormatExt4(ctx context.Context, path string) error {
	mkfsBin, err := exec.LookPath("mkfs.ext4")
	if err != nil {
		return fmt.Errorf("mkfs.ext4 not found in PATH: %w", err)
	}
	cmd := exec.CommandContext(ctx, mkfsBin, "-F", "-q", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("mkfs.ext4 failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func defaultResizeExt4(ctx context.Context, path string) error {
	resizeBin, err := exec.LookPath("resize2fs")
	if err != nil {
		return fmt.Errorf("resize2fs not found in PATH: %w", err)
	}
	cmd := exec.CommandContext(ctx, resizeBin, "-f", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("resize2fs failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func hashFileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}
