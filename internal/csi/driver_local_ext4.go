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
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	// LocalExt4DriverName is the canonical name of the local sparse ext4 VolumeDriver.
	LocalExt4DriverName = "local-ext4"

	// maxVolumeSizeMB caps volume size at 16 TiB to prevent int64 byte overflow.
	maxVolumeSizeMB int64 = 16 * 1024 * 1024
)

var validVolumeIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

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

	lockMu sync.Mutex
	locks  map[string]*sync.Mutex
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
		locks:        make(map[string]*sync.Mutex),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	return d, nil
}

func (d *LocalExt4Driver) lockID(id string) func() {
	d.lockMu.Lock()
	mu, ok := d.locks[id]
	if !ok {
		mu = &sync.Mutex{}
		d.locks[id] = mu
	}
	d.lockMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (d *LocalExt4Driver) lockTwoIDs(a, b string) func() {
	if a == b {
		return d.lockID(a)
	}
	if a > b {
		a, b = b, a
	}
	unlockA := d.lockID(a)
	unlockB := d.lockID(b)
	return func() {
		unlockB()
		unlockA()
	}
}

func (d *LocalExt4Driver) Name() string {
	return LocalExt4DriverName
}

func (d *LocalExt4Driver) Path(id string) string {
	return filepath.Join(d.volumesDir, id+".ext4")
}

// SnapshotPath returns the canonical filesystem path for a snapshot ID.
func (d *LocalExt4Driver) SnapshotPath(snapshotID string) string {
	return d.snapshotPath(snapshotID)
}

func (d *LocalExt4Driver) snapshotPath(snapshotID string) string {
	return filepath.Join(d.snapshotsDir, snapshotID+".ext4")
}

func validateVolumeID(id string) error {
	if id == "" || id != strings.TrimSpace(id) {
		return fmt.Errorf("csi: invalid id %q", id)
	}
	if strings.Contains(id, "..") || !validVolumeIDRe.MatchString(id) {
		return fmt.Errorf("csi: invalid id %q", id)
	}
	return nil
}

func validateSizeMB(sizeMB int64) (int64, error) {
	if sizeMB <= 0 || sizeMB > maxVolumeSizeMB {
		return 0, fmt.Errorf("csi: volume sizeMB must be in [1, %d], got %d", maxVolumeSizeMB, sizeMB)
	}
	return sizeMB * 1024 * 1024, nil
}

func syncDir(dir string) {
	if f, err := os.Open(dir); err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
}

// Create creates a sparse ext4 disk image of sizeMB megabytes and formats it.
func (d *LocalExt4Driver) Create(ctx context.Context, id string, sizeMB int64) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateVolumeID(id); err != nil {
		return "", err
	}
	sizeBytes, err := validateSizeMB(sizeMB)
	if err != nil {
		return "", err
	}

	unlock := d.lockID("vol:" + id)
	defer unlock()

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

	if err := tmp.Chmod(0o640); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("csi: chmod temp volume %q: %w", id, err)
	}
	if err := tmp.Truncate(sizeBytes); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("csi: allocate sparse volume %q: %w", id, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("csi: sync temp volume %q: %w", id, err)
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
	syncDir(d.volumesDir)
	cleanup = false
	return dst, nil
}

// Resize grows an existing volume image to newSizeMB and invokes resize2fs (or the configured resizer).
// If the filesystem resize fails after file truncation, Resize rolls back the file size to origSize
// so subsequent retries do not silently no-op on an unresized filesystem.
func (d *LocalExt4Driver) Resize(ctx context.Context, id string, newSizeMB int64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateVolumeID(id); err != nil {
		return err
	}
	newBytes, err := validateSizeMB(newSizeMB)
	if err != nil {
		return err
	}

	unlock := d.lockID("vol:" + id)
	defer unlock()

	path := d.Path(id)
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("csi: stat volume %q: %w", id, err)
	}

	origSize := info.Size()
	if newBytes < origSize {
		return fmt.Errorf("csi: shrinking volume %q is not supported (%d -> %d bytes)", id, origSize, newBytes)
	}
	if newBytes == origSize {
		return nil
	}

	if err := os.Truncate(path, newBytes); err != nil {
		return fmt.Errorf("csi: truncate volume %q to %d bytes: %w", id, newBytes, err)
	}
	if err := d.resizer(ctx, path); err != nil {
		// Roll back file size so retries still perform the resize cleanly.
		_ = os.Truncate(path, origSize)
		return fmt.Errorf("csi: resize2fs volume %q: %w", id, err)
	}
	return nil
}

// Delete removes the volume image file for id. It is idempotent if already absent.
func (d *LocalExt4Driver) Delete(_ context.Context, id string) error {
	if err := validateVolumeID(id); err != nil {
		return err
	}
	unlock := d.lockID("vol:" + id)
	defer unlock()

	if err := os.Remove(d.Path(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("csi: delete volume %q: %w", id, err)
	}
	return nil
}

// DeleteSnapshot removes a snapshot image file for snapshotID. It is idempotent if already absent.
func (d *LocalExt4Driver) DeleteSnapshot(_ context.Context, snapshotID string) error {
	if err := validateVolumeID(snapshotID); err != nil {
		return err
	}
	unlock := d.lockID("snap:" + snapshotID)
	defer unlock()

	if err := os.Remove(d.snapshotPath(snapshotID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("csi: delete snapshot %q: %w", snapshotID, err)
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

	unlock := d.lockTwoIDs("vol:"+volumeID, "snap:"+snapshotID)
	defer unlock()

	src := d.Path(volumeID)
	if _, err := os.Stat(src); err != nil {
		return SnapshotMeta{}, fmt.Errorf("csi: source volume %q not found: %w", volumeID, err)
	}

	dst := d.snapshotPath(snapshotID)
	tmpFile, err := os.CreateTemp(d.snapshotsDir, ".snap-"+snapshotID+"-*.tmp")
	if err != nil {
		return SnapshotMeta{}, fmt.Errorf("csi: create temp snapshot file: %w", err)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := cloneFileCOW(src, tmpPath); err != nil {
		return SnapshotMeta{}, fmt.Errorf("csi: snapshot clone %q -> %q: %w", volumeID, snapshotID, err)
	}
	_ = os.Chmod(tmpPath, 0o640)

	digest, sizeBytes, err := hashFileSHA256(tmpPath)
	if err != nil {
		return SnapshotMeta{}, fmt.Errorf("csi: hash snapshot %q: %w", snapshotID, err)
	}

	if err := os.Rename(tmpPath, dst); err != nil {
		return SnapshotMeta{}, fmt.Errorf("csi: commit snapshot %q: %w", snapshotID, err)
	}
	syncDir(d.snapshotsDir)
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

// confineSnapshotPath validates that snapshotPath resolves strictly inside d.snapshotsDir.
// If a bare snapshotID is provided, it resolves to d.snapshotPath(snapshotPath).
func (d *LocalExt4Driver) confineSnapshotPath(snapshotPath string) (string, error) {
	if strings.TrimSpace(snapshotPath) == "" {
		return "", errors.New("csi: snapshot path is required")
	}
	candidate := snapshotPath
	if !strings.Contains(snapshotPath, string(filepath.Separator)) && validateVolumeID(snapshotPath) == nil {
		candidate = d.snapshotPath(snapshotPath)
	}
	absSnapDir, err := filepath.EvalSymlinks(d.snapshotsDir)
	if err != nil {
		absSnapDir = filepath.Clean(d.snapshotsDir)
	}
	absCandidate, err := filepath.Abs(candidate)
	if err != nil {
		return "", fmt.Errorf("csi: resolve snapshot path: %w", err)
	}
	realCandidate, err := filepath.EvalSymlinks(absCandidate)
	if err != nil {
		return "", fmt.Errorf("csi: snapshot %q not found: %w", snapshotPath, err)
	}
	rel, err := filepath.Rel(absSnapDir, realCandidate)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("csi: snapshot path %q escapes snapshots directory", snapshotPath)
	}
	return realCandidate, nil
}

// RestoreFromSnapshot clones snapshotPath (confined strictly to snapshotsDir) into a new volume image for volumeID.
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

	resolvedSnap, err := d.confineSnapshotPath(snapshotPath)
	if err != nil {
		return "", err
	}

	unlock := d.lockID("vol:" + volumeID)
	defer unlock()

	dst := d.Path(volumeID)
	if _, err := os.Stat(dst); err == nil {
		return "", fmt.Errorf("csi: volume %q already exists at %s", volumeID, dst)
	}

	tmpFile, err := os.CreateTemp(d.volumesDir, ".restore-"+volumeID+"-*.tmp")
	if err != nil {
		return "", fmt.Errorf("csi: create temp restore file: %w", err)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := cloneFileCOW(resolvedSnap, tmpPath); err != nil {
		return "", fmt.Errorf("csi: restore volume %q from snapshot: %w", volumeID, err)
	}
	_ = os.Chmod(tmpPath, 0o640)

	if err := os.Rename(tmpPath, dst); err != nil {
		return "", fmt.Errorf("csi: commit restored volume %q: %w", volumeID, err)
	}
	syncDir(d.volumesDir)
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
	if fsckBin, err := exec.LookPath("e2fsck"); err == nil {
		cmd := exec.CommandContext(ctx, fsckBin, "-f", "-p", path)
		if out, err := cmd.CombinedOutput(); err != nil {
			// e2fsck exit code 1 means filesystem errors were corrected cleanly.
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() > 1 {
				return fmt.Errorf("e2fsck failed: %w: %s", err, strings.TrimSpace(string(out)))
			}
		}
	}
	resizeBin, err := exec.LookPath("resize2fs")
	if err != nil {
		return fmt.Errorf("resize2fs not found in PATH: %w", err)
	}
	cmd := exec.CommandContext(ctx, resizeBin, path)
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
