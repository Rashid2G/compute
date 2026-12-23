package csi

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Rashid2G/compute/internal/artifact"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	defaultPressureRatio = 0.85
)

var (
	// ErrHashMismatch is returned when a chunk or assembled artifact fails SHA-256 verification.
	ErrHashMismatch = errors.New("csi: sha256 digest mismatch")

	// ErrArtifactNotFound is returned when an artifact digest is not present in the local cache.
	ErrArtifactNotFound = errors.New("csi: artifact not found in cache")
)

// ChunkFetcher retrieves a content-addressed chunk for an artifact.
type ChunkFetcher interface {
	FetchChunk(ctx context.Context, art model.Artifact, chunkHash string) (io.ReadCloser, error)
}

// ChunkFetcherFunc adapts a function to ChunkFetcher.
type ChunkFetcherFunc func(ctx context.Context, art model.Artifact, chunkHash string) (io.ReadCloser, error)

// FetchChunk invokes f.
func (f ChunkFetcherFunc) FetchChunk(ctx context.Context, art model.Artifact, chunkHash string) (io.ReadCloser, error) {
	return f(ctx, art, chunkHash)
}

// ArtifactCacheOption customizes an ArtifactCache.
type ArtifactCacheOption func(*ArtifactCache)

// WithMaxBytes configures the soft cache size ceiling in bytes for EvictUnderPressure.
func WithMaxBytes(maxBytes int64) ArtifactCacheOption {
	return func(c *ArtifactCache) {
		if maxBytes > 0 {
			c.maxBytes = maxBytes
		}
	}
}

// WithPressureRatio sets the filesystem usage ratio (0..1) above which EvictUnderPressure reclaims space.
func WithPressureRatio(ratio float64) ArtifactCacheOption {
	return func(c *ArtifactCache) {
		if ratio > 0 && ratio <= 1 {
			c.pressureRatio = ratio
		}
	}
}

// WithCacheClock injects a clock function for deterministic LRU ordering in tests.
func WithCacheClock(now func() time.Time) ArtifactCacheOption {
	return func(c *ArtifactCache) {
		if now != nil {
			c.now = now
		}
	}
}

// WithCacheLogger injects a structured logger.
func WithCacheLogger(logger *slog.Logger) ArtifactCacheOption {
	return func(c *ArtifactCache) {
		if logger != nil {
			c.logger = logger
		}
	}
}

// EvictionReport summarizes artifacts evicted during a cache GC pass.
type EvictionReport struct {
	EvictedDigests []string `json:"evicted_digests,omitempty"`
	FreedBytes     int64    `json:"freed_bytes"`
	RemainingBytes int64    `json:"remaining_bytes"`
}

type cacheEntry struct {
	digest    string
	path      string
	sizeBytes int64
	lastUsed  time.Time
	lastSeq   uint64
}

type inflightCall struct {
	done chan struct{}
	path string
	err  error
}

// ArtifactCache manages a content-addressed SHA-256 cache rooted at <stateDir>/artifacts/.
// Concurrent Ensure calls for the same digest are deduplicated via single-flight coordination.
type ArtifactCache struct {
	stateDir      string
	rootDir       string
	blobsDir      string
	tmpDir        string
	maxBytes      int64
	pressureRatio float64
	now           func() time.Time
	logger        *slog.Logger

	mu       sync.Mutex
	seq      uint64
	entries  map[string]*cacheEntry
	refs     map[string]int
	inflight map[string]*inflightCall
}

// NewArtifactCache creates and initializes an ArtifactCache rooted at <stateDir>/artifacts/.
func NewArtifactCache(stateDir string, opts ...ArtifactCacheOption) (*ArtifactCache, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, errors.New("csi: stateDir is required")
	}
	absState, err := filepath.Abs(stateDir)
	if err != nil {
		return nil, fmt.Errorf("csi: resolve stateDir: %w", err)
	}

	rootDir := filepath.Join(absState, "artifacts")
	blobsDir := filepath.Join(rootDir, "sha256")
	tmpDir := filepath.Join(rootDir, "tmp")
	for _, dir := range []string{blobsDir, tmpDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("csi: create artifact cache dir %s: %w", dir, err)
		}
	}

	c := &ArtifactCache{
		stateDir:      absState,
		rootDir:       rootDir,
		blobsDir:      blobsDir,
		tmpDir:        tmpDir,
		pressureRatio: defaultPressureRatio,
		now:           time.Now,
		logger:        slog.Default(),
		entries:       make(map[string]*cacheEntry),
		refs:          make(map[string]int),
		inflight:      make(map[string]*inflightCall),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}

	if err := c.indexExisting(); err != nil {
		return nil, err
	}
	return c, nil
}

// RootDir returns <stateDir>/artifacts.
func (c *ArtifactCache) RootDir() string {
	return c.rootDir
}

// Path returns the deterministic cache path for a validated SHA-256 digest.
func (c *ArtifactCache) Path(digest string) (string, error) {
	norm, err := artifact.ValidateSHA256Hex(digest)
	if err != nil {
		return "", err
	}
	return filepath.Join(c.blobsDir, norm), nil
}

// indexExisting scans <stateDir>/artifacts/sha256/ to populate in-memory metadata.
func (c *ArtifactCache) indexExisting() error {
	dirEntries, err := os.ReadDir(c.blobsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("csi: read artifact cache dir: %w", err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	for _, de := range dirEntries {
		if de.IsDir() {
			continue
		}
		norm, err := artifact.ValidateSHA256Hex(de.Name())
		if err != nil {
			continue
		}
		if _, exists := c.entries[norm]; exists {
			continue
		}
		info, err := de.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		c.seq++
		c.entries[norm] = &cacheEntry{
			digest:    norm,
			path:      filepath.Join(c.blobsDir, norm),
			sizeBytes: info.Size(),
			lastUsed:  info.ModTime(),
			lastSeq:   c.seq,
		}
	}
	return nil
}

// Ensure returns the verified local path for art, pulling and verifying missing
// artifacts using fetcher. Concurrent calls for the same digest deduplicate into
// a single download.
func (c *ArtifactCache) Ensure(ctx context.Context, art model.Artifact, fetcher ChunkFetcher) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	digest, err := artifact.ValidateSHA256Hex(art.Spec.Digest)
	if err != nil {
		return "", fmt.Errorf("csi: invalid artifact digest: %w", err)
	}
	dstPath := filepath.Join(c.blobsDir, digest)

	c.mu.Lock()
	if entry, ok := c.entries[digest]; ok {
		if info, statErr := os.Stat(entry.path); statErr == nil && info.Mode().IsRegular() {
			c.seq++
			entry.lastUsed = c.now()
			entry.lastSeq = c.seq
			entry.sizeBytes = info.Size()
			c.mu.Unlock()
			return entry.path, nil
		}
		delete(c.entries, digest)
	}

	if call, ok := c.inflight[digest]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			if call.err != nil {
				return "", call.err
			}
			c.touch(digest)
			return call.path, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	if fetcher == nil {
		c.mu.Unlock()
		return "", errors.New("csi: chunk fetcher is required to pull missing artifact")
	}

	call := &inflightCall{done: make(chan struct{})}
	c.inflight[digest] = call
	c.mu.Unlock()

	sizeBytes, fetchErr := c.pullAndCommit(ctx, art, digest, dstPath, fetcher)

	c.mu.Lock()
	delete(c.inflight, digest)
	if fetchErr == nil {
		c.seq++
		c.entries[digest] = &cacheEntry{
			digest:    digest,
			path:      dstPath,
			sizeBytes: sizeBytes,
			lastUsed:  c.now(),
			lastSeq:   c.seq,
		}
		call.path = dstPath
	} else {
		call.err = fetchErr
	}
	close(call.done)
	c.mu.Unlock()

	if fetchErr != nil {
		return "", fetchErr
	}
	return dstPath, nil
}

func (c *ArtifactCache) pullAndCommit(ctx context.Context, art model.Artifact, digest, dstPath string, fetcher ChunkFetcher) (int64, error) {
	chunks := make([]string, 0, max(1, len(art.Spec.ChunkHashes)))
	if len(art.Spec.ChunkHashes) > 0 {
		for _, ch := range art.Spec.ChunkHashes {
			norm, err := artifact.ValidateSHA256Hex(ch)
			if err != nil {
				return 0, fmt.Errorf("csi: invalid chunk hash %q: %w", ch, err)
			}
			chunks = append(chunks, norm)
		}
	} else {
		chunks = append(chunks, digest)
	}

	tmpFile, err := os.CreateTemp(c.tmpDir, ".pull-"+digest+"-*.tmp")
	if err != nil {
		return 0, fmt.Errorf("csi: create temp artifact file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	fullHasher := sha256.New()
	var totalWritten int64

	for _, chunkHash := range chunks {
		if err := ctx.Err(); err != nil {
			_ = tmpFile.Close()
			return 0, err
		}

		rc, err := fetcher.FetchChunk(ctx, art, chunkHash)
		if err != nil {
			_ = tmpFile.Close()
			return 0, fmt.Errorf("csi: fetch chunk %s for artifact %s: %w", chunkHash, digest, err)
		}

		chunkHasher := sha256.New()
		mw := io.MultiWriter(tmpFile, fullHasher, chunkHasher)
		n, copyErr := io.Copy(mw, &ctxReader{ctx: ctx, r: rc})
		_ = rc.Close()
		if copyErr != nil {
			_ = tmpFile.Close()
			return 0, fmt.Errorf("csi: read chunk %s: %w", chunkHash, copyErr)
		}
		totalWritten += n

		actualChunk := hex.EncodeToString(chunkHasher.Sum(nil))
		if actualChunk != chunkHash {
			_ = tmpFile.Close()
			return 0, fmt.Errorf("%w: chunk %s got %s", ErrHashMismatch, chunkHash, actualChunk)
		}
	}

	actualFull := hex.EncodeToString(fullHasher.Sum(nil))
	if actualFull != digest {
		_ = tmpFile.Close()
		return 0, fmt.Errorf("%w: artifact %s got %s", ErrHashMismatch, digest, actualFull)
	}

	if err := tmpFile.Chmod(0o640); err != nil {
		_ = tmpFile.Close()
		return 0, fmt.Errorf("csi: chmod artifact: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return 0, fmt.Errorf("csi: sync artifact: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return 0, fmt.Errorf("csi: close artifact: %w", err)
	}

	if err := os.Rename(tmpPath, dstPath); err != nil {
		return 0, fmt.Errorf("csi: commit artifact %s: %w", digest, err)
	}
	cleanup = false
	return totalWritten, nil
}

func (c *ArtifactCache) touch(digest string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[digest]; ok {
		c.seq++
		entry.lastUsed = c.now()
		entry.lastSeq = c.seq
	}
}

// Acquire increments the refcount for digest and refreshes its LRU timestamp.
func (c *ArtifactCache) Acquire(digest string) error {
	norm, err := artifact.ValidateSHA256Hex(digest)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refs[norm]++
	if entry, ok := c.entries[norm]; ok {
		c.seq++
		entry.lastUsed = c.now()
		entry.lastSeq = c.seq
	}
	return nil
}

// Release decrements the refcount for digest (clamped at 0) and refreshes its LRU timestamp.
func (c *ArtifactCache) Release(digest string) {
	norm, err := artifact.ValidateSHA256Hex(digest)
	if err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cur := c.refs[norm]; cur <= 1 {
		delete(c.refs, norm)
	} else {
		c.refs[norm] = cur - 1
	}
	if entry, ok := c.entries[norm]; ok {
		c.seq++
		entry.lastUsed = c.now()
		entry.lastSeq = c.seq
	}
}

// RefCount returns the current reference count for digest.
func (c *ArtifactCache) RefCount(digest string) int {
	norm, err := artifact.ValidateSHA256Hex(digest)
	if err != nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.refs[norm]
}

// TotalBytes returns the total size of all indexed artifacts in the cache.
func (c *ArtifactCache) TotalBytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var total int64
	for _, entry := range c.entries {
		total += entry.sizeBytes
	}
	return total
}

// ScanRefs scans sandboxesDir on startup to reconstruct refcounts from:
//   - symlinks pointing into the artifact cache
//   - QCOW2 backing file headers
//   - JSON metadata manifests (manifest.json, metadata.json, sandbox.json, artifact.json)
//
// This guarantees that in-use base images survive node restarts without eviction.
func (c *ArtifactCache) ScanRefs(sandboxesDir string) (map[string]int, error) {
	if err := c.indexExisting(); err != nil {
		return nil, err
	}

	scanned := make(map[string]int)
	if strings.TrimSpace(sandboxesDir) == "" {
		return scanned, nil
	}
	if _, err := os.Stat(sandboxesDir); errors.Is(err, os.ErrNotExist) {
		c.mu.Lock()
		c.refs = make(map[string]int)
		c.mu.Unlock()
		return scanned, nil
	}

	walkErr := filepath.WalkDir(sandboxesDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}

		// 1. Check symlinks pointing at cached artifacts.
		if d.Type()&os.ModeSymlink != 0 {
			target, linkErr := os.Readlink(path)
			if linkErr == nil {
				if !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(path), target)
				}
				if digest, ok := c.extractDigestFromPath(target); ok {
					scanned[digest]++
				}
			}
			return nil
		}

		if d.IsDir() {
			return nil
		}

		base := strings.ToLower(d.Name())
		// 2. Check metadata manifest JSON files.
		switch base {
		case "manifest.json", "metadata.json", "sandbox.json", "artifact.json":
			for _, digest := range extractDigestsFromManifest(path) {
				scanned[digest]++
			}
			return nil
		}

		// 3. Check QCOW2 backing file header.
		if backing, ok := readQCOW2BackingFile(path); ok {
			if digest, match := c.extractDigestFromPath(backing); match {
				scanned[digest]++
			}
		}

		return nil
	})
	if walkErr != nil {
		return nil, fmt.Errorf("csi: scan refs in %s: %w", sandboxesDir, walkErr)
	}

	c.mu.Lock()
	c.refs = make(map[string]int, len(scanned))
	for k, v := range scanned {
		c.refs[k] = v
	}
	c.mu.Unlock()

	return scanned, nil
}

func (c *ArtifactCache) extractDigestFromPath(p string) (string, bool) {
	clean := filepath.Clean(p)
	base := filepath.Base(clean)
	norm, err := artifact.ValidateSHA256Hex(base)
	if err != nil {
		return "", false
	}
	if strings.HasPrefix(clean, c.blobsDir+string(filepath.Separator)) || strings.Contains(clean, string(filepath.Separator)+"sha256"+string(filepath.Separator)) {
		return norm, true
	}
	return "", false
}

// readQCOW2BackingFile reads the backing file path directly from a QCOW2 image header.
func readQCOW2BackingFile(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()

	var hdr [20]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return "", false
	}
	// Magic "QFI\xfb"
	if hdr[0] != 'Q' || hdr[1] != 'F' || hdr[2] != 'I' || hdr[3] != 0xfb {
		return "", false
	}
	version := binary.BigEndian.Uint32(hdr[4:8])
	if version != 2 && version != 3 {
		return "", false
	}
	backingOffset := binary.BigEndian.Uint64(hdr[8:16])
	backingSize := binary.BigEndian.Uint32(hdr[16:20])
	if backingOffset == 0 || backingSize == 0 || backingSize > 4096 {
		return "", false
	}
	buf := make([]byte, backingSize)
	if _, err := f.ReadAt(buf, int64(backingOffset)); err != nil {
		return "", false
	}
	return string(buf), true
}

func extractDigestsFromManifest(path string) []string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var m struct {
		Digest         string   `json:"digest"`
		ImageDigest    string   `json:"image_digest"`
		ArtifactDigest string   `json:"artifact_digest"`
		RootfsDigest   string   `json:"rootfs_digest"`
		BackingDigest  string   `json:"backing_digest"`
		BaseImage      string   `json:"base_image"`
		ArtifactRef    string   `json:"artifact_ref"`
		Artifacts      []string `json:"artifacts"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}

	candidates := []string{
		m.Digest, m.ImageDigest, m.ArtifactDigest, m.RootfsDigest, m.BackingDigest, m.BaseImage, m.ArtifactRef,
	}
	candidates = append(candidates, m.Artifacts...)

	seen := make(map[string]struct{})
	var out []string
	for _, cand := range candidates {
		cand = strings.TrimSpace(cand)
		if cand == "" {
			continue
		}
		norm, err := artifact.ValidateSHA256Hex(cand)
		if err != nil {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out
}

// EvictToTarget removes unreferenced (refcount == 0) cached artifacts oldest-used first
// until total cached bytes is at or below maxBytes (or no evictable entries remain).
func (c *ArtifactCache) EvictToTarget(maxBytes int64) (EvictionReport, error) {
	if maxBytes < 0 {
		maxBytes = 0
	}

	c.mu.Lock()
	var total int64
	evictable := make([]*cacheEntry, 0, len(c.entries))
	for digest, entry := range c.entries {
		total += entry.sizeBytes
		if c.refs[digest] == 0 {
			evictable = append(evictable, entry)
		}
	}

	if total <= maxBytes {
		c.mu.Unlock()
		return EvictionReport{RemainingBytes: total}, nil
	}

	sort.Slice(evictable, func(i, j int) bool {
		if !evictable[i].lastUsed.Equal(evictable[j].lastUsed) {
			return evictable[i].lastUsed.Before(evictable[j].lastUsed)
		}
		return evictable[i].lastSeq < evictable[j].lastSeq
	})

	var report EvictionReport
	var firstErr error
	for _, entry := range evictable {
		if total <= maxBytes {
			break
		}
		if c.refs[entry.digest] > 0 {
			continue
		}
		if err := os.Remove(entry.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			if firstErr == nil {
				firstErr = fmt.Errorf("csi: evict artifact %s: %w", entry.digest, err)
			}
			continue
		}
		delete(c.entries, entry.digest)
		total -= entry.sizeBytes
		report.EvictedDigests = append(report.EvictedDigests, entry.digest)
		report.FreedBytes += entry.sizeBytes
	}
	report.RemainingBytes = total
	c.mu.Unlock()

	if len(report.EvictedDigests) > 0 {
		c.logger.Info("artifact cache evicted entries",
			"evicted_count", len(report.EvictedDigests),
			"freed_bytes", report.FreedBytes,
			"remaining_bytes", report.RemainingBytes,
		)
	}
	return report, firstErr
}

// EvictUnderPressure checks filesystem usage on stateDir via DiskStats (never "/")
// and the configured maxBytes ceiling, evicting unreferenced LRU artifacts when needed.
func (c *ArtifactCache) EvictUnderPressure() (EvictionReport, error) {
	total := c.TotalBytes()
	target := total

	if c.maxBytes > 0 && total > c.maxBytes {
		target = c.maxBytes
	}

	stats, err := DiskStats(c.stateDir)
	if err == nil && stats.TotalBytes > 0 {
		threshold := c.pressureRatio * 100
		if stats.UsedPercent >= threshold {
			usedToReclaim := int64(((stats.UsedPercent - threshold) / 100) * float64(stats.TotalBytes))
			// Reclaim at least a small margin so repeated checks don't thrash.
			if usedToReclaim <= 0 {
				usedToReclaim = int64(float64(total) * 0.20)
			}
			fsTarget := total - usedToReclaim
			if fsTarget < 0 {
				fsTarget = 0
			}
			if fsTarget < target {
				target = fsTarget
			}
		}
	}

	if target >= total {
		return EvictionReport{RemainingBytes: total}, nil
	}
	return c.EvictToTarget(target)
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
