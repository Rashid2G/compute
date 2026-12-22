package qemu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const defaultQEMUImgBin = "qemu-img"

// CommandRunner executes external CLI commands (e.g. qemu-img) without a shell.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

type defaultExecRunner struct{}

func (defaultExecRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	return cmd.CombinedOutput()
}

// QCow2Manager wraps qemu-img operations and maintains backing-file refcounts so
// base images cannot be deleted while overlays still reference them.
type QCow2Manager struct {
	qemuImgBin string
	runner     CommandRunner

	mu             sync.Mutex
	overlayToBase  map[string]string
	baseToOverlays map[string]map[string]struct{}
}

// NewQCow2Manager constructs a QCow2Manager with optional custom qemu-img binary and runner.
func NewQCow2Manager(qemuImgBin string, runner CommandRunner) *QCow2Manager {
	if strings.TrimSpace(qemuImgBin) == "" {
		qemuImgBin = defaultQEMUImgBin
	}
	if runner == nil {
		runner = defaultExecRunner{}
	}
	return &QCow2Manager{
		qemuImgBin:     qemuImgBin,
		runner:         runner,
		overlayToBase:  make(map[string]string),
		baseToOverlays: make(map[string]map[string]struct{}),
	}
}

func validateImgPath(label, p string) (string, error) {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return "", fmt.Errorf("%s path is required", label)
	}
	if strings.HasPrefix(trimmed, "-") {
		return "", fmt.Errorf("%s path must not start with '-': %q", label, trimmed)
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", fmt.Errorf("%s path contains NUL byte", label)
	}
	return filepath.Clean(trimmed), nil
}

func detectBackingFormat(basePath string) string {
	// Prefer inspecting magic bytes on disk: Ubuntu cloud images frequently use
	// the ".img" extension while actually being QCOW2 ("QFI\xfb").
	if f, err := os.Open(basePath); err == nil {
		var magic [4]byte
		n, _ := f.Read(magic[:])
		_ = f.Close()
		if n == 4 && magic[0] == 'Q' && magic[1] == 'F' && magic[2] == 'I' && magic[3] == 0xfb {
			return "qcow2"
		}
		if n > 0 {
			return "raw"
		}
	}
	switch strings.ToLower(filepath.Ext(basePath)) {
	case ".raw", ".img", ".ext4":
		return "raw"
	default:
		return "qcow2"
	}
}

// CreateOverlay creates a thin qcow2 overlay backed by basePath and registers its refcount.
func (m *QCow2Manager) CreateOverlay(ctx context.Context, basePath, overlayPath string, sizeMB int64) error {
	cleanBase, err := validateImgPath("base image", basePath)
	if err != nil {
		return err
	}
	cleanOverlay, err := validateImgPath("overlay image", overlayPath)
	if err != nil {
		return err
	}
	if sizeMB < 0 {
		return fmt.Errorf("overlay sizeMB must be non-negative, got %d", sizeMB)
	}

	args := []string{
		"create",
		"-f", "qcow2",
		"-F", detectBackingFormat(cleanBase),
		"-b", cleanBase,
		cleanOverlay,
	}
	if sizeMB > 0 {
		args = append(args, fmt.Sprintf("%dM", sizeMB))
	}

	out, err := m.runner.Run(ctx, m.qemuImgBin, args...)
	if err != nil {
		return fmt.Errorf("qemu-img create overlay failed: %w (output: %s)", err, strings.TrimSpace(string(out)))
	}

	m.RegisterOverlay(cleanBase, cleanOverlay)
	return nil
}

// ConvertStandalone flattens overlayPath into a standalone qcow2 image at destPath.
func (m *QCow2Manager) ConvertStandalone(ctx context.Context, overlayPath, destPath string) error {
	cleanOverlay, err := validateImgPath("overlay image", overlayPath)
	if err != nil {
		return err
	}
	cleanDest, err := validateImgPath("destination image", destPath)
	if err != nil {
		return err
	}

	args := []string{
		"convert",
		"-O", "qcow2",
		cleanOverlay,
		cleanDest,
	}
	out, err := m.runner.Run(ctx, m.qemuImgBin, args...)
	if err != nil {
		return fmt.Errorf("qemu-img convert failed: %w (output: %s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// CloneDisk clones srcPath into a standalone qcow2 image at destPath. It passes -U
// (force-share) so cloning succeeds even when a running QEMU process holds a file
// lock on srcPath. If sizeMB is larger than the cloned disk's virtual size, the
// destination image is expanded to sizeMB.
func (m *QCow2Manager) CloneDisk(ctx context.Context, srcPath, destPath string, sizeMB int64) error {
	cleanSrc, err := validateImgPath("source image", srcPath)
	if err != nil {
		return err
	}
	cleanDest, err := validateImgPath("destination image", destPath)
	if err != nil {
		return err
	}
	if sizeMB < 0 {
		return fmt.Errorf("clone sizeMB must be non-negative, got %d", sizeMB)
	}

	args := []string{
		"convert",
		"-U",
		"-O", "qcow2",
		cleanSrc,
		cleanDest,
	}
	out, err := m.runner.Run(ctx, m.qemuImgBin, args...)
	if err != nil {
		return fmt.Errorf("qemu-img clone convert failed: %w (output: %s)", err, strings.TrimSpace(string(out)))
	}

	if sizeMB > 0 {
		targetBytes := sizeMB * 1024 * 1024
		curBytes, infoErr := m.VirtualSize(ctx, cleanDest)
		if infoErr == nil && curBytes > 0 && targetBytes > curBytes {
			resizeOut, rErr := m.runner.Run(ctx, m.qemuImgBin, "resize", cleanDest, fmt.Sprintf("%dM", sizeMB))
			if rErr != nil {
				_ = os.Remove(cleanDest)
				return fmt.Errorf("qemu-img resize failed: %w (output: %s)", rErr, strings.TrimSpace(string(resizeOut)))
			}
		}
	}
	return nil
}

// RegisterOverlay records that overlayPath depends on basePath.
func (m *QCow2Manager) RegisterOverlay(basePath, overlayPath string) {
	if basePath == "" || overlayPath == "" {
		return
	}
	cleanBase := filepath.Clean(basePath)
	cleanOverlay := filepath.Clean(overlayPath)

	m.mu.Lock()
	defer m.mu.Unlock()

	if prevBase, ok := m.overlayToBase[cleanOverlay]; ok {
		if prevBase == cleanBase {
			return
		}
		if set, exists := m.baseToOverlays[prevBase]; exists {
			delete(set, cleanOverlay)
			if len(set) == 0 {
				delete(m.baseToOverlays, prevBase)
			}
		}
	}

	m.overlayToBase[cleanOverlay] = cleanBase
	set := m.baseToOverlays[cleanBase]
	if set == nil {
		set = make(map[string]struct{})
		m.baseToOverlays[cleanBase] = set
	}
	set[cleanOverlay] = struct{}{}
}

// UnregisterOverlay removes overlayPath's reference to its backing base image.
func (m *QCow2Manager) UnregisterOverlay(overlayPath string) {
	if overlayPath == "" {
		return
	}
	cleanOverlay := filepath.Clean(overlayPath)

	m.mu.Lock()
	defer m.mu.Unlock()

	base, ok := m.overlayToBase[cleanOverlay]
	if !ok {
		return
	}
	delete(m.overlayToBase, cleanOverlay)
	if set, exists := m.baseToOverlays[base]; exists {
		delete(set, cleanOverlay)
		if len(set) == 0 {
			delete(m.baseToOverlays, base)
		}
	}
}

// RefCount returns the number of registered overlays referencing basePath.
func (m *QCow2Manager) RefCount(basePath string) int {
	if basePath == "" {
		return 0
	}
	cleanBase := filepath.Clean(basePath)

	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.baseToOverlays[cleanBase])
}

// OverlaysForBase returns a sorted list of overlay paths referencing basePath.
func (m *QCow2Manager) OverlaysForBase(basePath string) []string {
	if basePath == "" {
		return nil
	}
	cleanBase := filepath.Clean(basePath)

	m.mu.Lock()
	defer m.mu.Unlock()

	set := m.baseToOverlays[cleanBase]
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// CanDeleteBase returns an error if one or more overlays still depend on basePath.
func (m *QCow2Manager) CanDeleteBase(basePath string) error {
	count := m.RefCount(basePath)
	if count > 0 {
		return fmt.Errorf("cannot delete base image %q: still referenced by %d overlay(s)", filepath.Clean(basePath), count)
	}
	return nil
}

type qemuImgInfo struct {
	BackingFilename     string `json:"backing-filename"`
	FullBackingFilename string `json:"full-backing-filename"`
	VirtualSize         int64  `json:"virtual-size"`
}

// VirtualSize inspects imgPath with `qemu-img info --output=json` and returns
// its virtual disk size in bytes.
func (m *QCow2Manager) VirtualSize(ctx context.Context, imgPath string) (int64, error) {
	cleanImg, err := validateImgPath("image", imgPath)
	if err != nil {
		return 0, err
	}

	out, err := m.runner.Run(ctx, m.qemuImgBin, "info", "-U", "--output=json", cleanImg)
	if err != nil {
		return 0, fmt.Errorf("qemu-img info failed for %q: %w (output: %s)", cleanImg, err, strings.TrimSpace(string(out)))
	}

	var info qemuImgInfo
	if err := json.Unmarshal(out, &info); err != nil {
		return 0, fmt.Errorf("parse qemu-img info JSON for %q: %w", cleanImg, err)
	}
	return info.VirtualSize, nil
}

// BackingFile inspects overlayPath with `qemu-img info --output=json` and returns
// its backing file path (empty string if standalone).
func (m *QCow2Manager) BackingFile(ctx context.Context, overlayPath string) (string, error) {
	cleanOverlay, err := validateImgPath("overlay image", overlayPath)
	if err != nil {
		return "", err
	}

	out, err := m.runner.Run(ctx, m.qemuImgBin, "info", "--output=json", cleanOverlay)
	if err != nil {
		return "", fmt.Errorf("qemu-img info failed for %q: %w (output: %s)", cleanOverlay, err, strings.TrimSpace(string(out)))
	}

	var info qemuImgInfo
	if err := json.Unmarshal(out, &info); err != nil {
		return "", fmt.Errorf("parse qemu-img info JSON for %q: %w", cleanOverlay, err)
	}
	if info.FullBackingFilename != "" {
		return filepath.Clean(info.FullBackingFilename), nil
	}
	if info.BackingFilename != "" {
		return filepath.Clean(info.BackingFilename), nil
	}
	return "", nil
}

// ScanOverlays inspects each overlay path via `qemu-img info --output=json` and
// registers discovered backing-file relationships. Errors from individual overlays
// are joined and returned after scanning all paths.
func (m *QCow2Manager) ScanOverlays(ctx context.Context, overlayPaths []string) error {
	var errs []error
	for _, p := range overlayPaths {
		backing, err := m.BackingFile(ctx, p)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if backing != "" {
			m.RegisterOverlay(backing, p)
		}
	}
	return errors.Join(errs...)
}
