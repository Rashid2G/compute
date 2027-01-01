package csi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Rashid2G/compute/pkg/model"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestArtifactCacheSingleFlight(t *testing.T) {
	stateDir := t.TempDir()
	cache, err := NewArtifactCache(stateDir)
	if err != nil {
		t.Fatalf("NewArtifactCache: %v", err)
	}

	payload := bytes.Repeat([]byte("hello-compute-artifact-"), 128)
	digest := sha256Hex(payload)
	art := model.Artifact{
		ObjectMeta: model.ObjectMeta{ID: "art_1", Name: "ubuntu"},
		Spec: model.ArtifactSpec{
			Digest:    digest,
			Kind:      model.ArtifactKindRootFSExt4,
			SizeBytes: int64(len(payload)),
		},
	}

	var fetchCalls atomic.Int32
	fetcher := ChunkFetcherFunc(func(ctx context.Context, _ model.Artifact, chunkHash string) (io.ReadCloser, error) {
		fetchCalls.Add(1)
		time.Sleep(40 * time.Millisecond)
		if chunkHash != digest {
			return nil, errors.New("unexpected chunk hash")
		}
		return io.NopCloser(bytes.NewReader(payload)), nil
	})

	const callers = 10
	var wg sync.WaitGroup
	paths := make([]string, callers)
	errs := make([]error, callers)
	start := make(chan struct{})

	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			paths[idx], errs[idx] = cache.Ensure(context.Background(), art, fetcher)
		}(i)
	}
	close(start)
	wg.Wait()

	if got := fetchCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 single-flight fetch call, got %d", got)
	}
	for i := 0; i < callers; i++ {
		if errs[i] != nil {
			t.Fatalf("caller %d failed: %v", i, errs[i])
		}
		if paths[i] != paths[0] {
			t.Fatalf("caller %d got path %q, want %q", i, paths[i], paths[0])
		}
	}

	gotBytes, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatalf("read cached artifact: %v", err)
	}
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("cached artifact content mismatch")
	}
}

func TestArtifactCacheSHA256MismatchRejected(t *testing.T) {
	stateDir := t.TempDir()
	cache, err := NewArtifactCache(stateDir)
	if err != nil {
		t.Fatalf("NewArtifactCache: %v", err)
	}

	good := []byte("expected-artifact-content")
	digest := sha256Hex(good)
	art := model.Artifact{
		ObjectMeta: model.ObjectMeta{ID: "art_bad"},
		Spec: model.ArtifactSpec{
			Digest: digest,
			Kind:   model.ArtifactKindRootFSExt4,
		},
	}

	badFetcher := ChunkFetcherFunc(func(_ context.Context, _ model.Artifact, _ string) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader([]byte("corrupted-bytes"))), nil
	})

	if _, err := cache.Ensure(context.Background(), art, badFetcher); !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("expected ErrHashMismatch for whole artifact, got %v", err)
	}
	dst, _ := cache.Path(digest)
	if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupted artifact should not exist in cache, stat err=%v", err)
	}

	// Also verify chunk-level mismatch rejection.
	chunkA := []byte("chunk-a-data")
	chunkB := []byte("chunk-b-data")
	hashA := sha256Hex(chunkA)
	hashB := sha256Hex(chunkB)
	fullHash := sha256Hex(append(append([]byte{}, chunkA...), chunkB...))
	chunkedArt := model.Artifact{
		ObjectMeta: model.ObjectMeta{ID: "art_chunked"},
		Spec: model.ArtifactSpec{
			Digest:      fullHash,
			Kind:        model.ArtifactKindRootFSExt4,
			ChunkHashes: []string{hashA, hashB},
		},
	}
	chunkBadFetcher := ChunkFetcherFunc(func(_ context.Context, _ model.Artifact, chunkHash string) (io.ReadCloser, error) {
		if chunkHash == hashA {
			return io.NopCloser(bytes.NewReader(chunkA)), nil
		}
		return io.NopCloser(bytes.NewReader([]byte("tampered-chunk-b"))), nil
	})
	if _, err := cache.Ensure(context.Background(), chunkedArt, chunkBadFetcher); !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("expected ErrHashMismatch for bad chunk, got %v", err)
	}
}

func writeFakeQCOW2(t *testing.T, path, backingFile string) {
	t.Helper()
	buf := make([]byte, 128+len(backingFile))
	copy(buf[0:4], []byte{'Q', 'F', 'I', 0xfb})
	binary.BigEndian.PutUint32(buf[4:8], 3) // qcow2 v3
	binary.BigEndian.PutUint64(buf[8:16], 128)
	binary.BigEndian.PutUint32(buf[16:20], uint32(len(backingFile)))
	copy(buf[128:], []byte(backingFile))
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatalf("write fake qcow2: %v", err)
	}
}

func TestArtifactCacheScanRefsAndLRU(t *testing.T) {
	stateDir := t.TempDir()
	sandboxesDir := filepath.Join(stateDir, "sandboxes")

	curTime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	cache, err := NewArtifactCache(stateDir, WithCacheClock(func() time.Time {
		curTime = curTime.Add(time.Second)
		return curTime
	}))
	if err != nil {
		t.Fatalf("NewArtifactCache: %v", err)
	}

	makeArt := func(name string, size int) (model.Artifact, string) {
		data := bytes.Repeat([]byte(name), size)
		d := sha256Hex(data)
		art := model.Artifact{
			ObjectMeta: model.ObjectMeta{ID: name},
			Spec: model.ArtifactSpec{
				Digest:    d,
				Kind:      model.ArtifactKindRootFSExt4,
				SizeBytes: int64(len(data)),
			},
		}
		_, ensureErr := cache.Ensure(context.Background(), art, ChunkFetcherFunc(func(_ context.Context, _ model.Artifact, _ string) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(data)), nil
		}))
		if ensureErr != nil {
			t.Fatalf("ensure %s: %v", name, ensureErr)
		}
		return art, d
	}

	_, dSym := makeArt("A", 100)      // referenced via symlink
	_, dQCOW2 := makeArt("B", 100)    // referenced via qcow2 backing file
	_, dManifest := makeArt("C", 100) // referenced via manifest.json
	_, dOld := makeArt("D", 100)      // unreferenced, oldest
	_, dNew := makeArt("E", 100)      // unreferenced, newest

	// Create sandbox references on disk.
	sb1 := filepath.Join(sandboxesDir, "sbx-sym")
	sb2 := filepath.Join(sandboxesDir, "sbx-qcow2")
	sb3 := filepath.Join(sandboxesDir, "sbx-manifest")
	for _, dir := range []string{sb1, sb2, sb3} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	pSym, _ := cache.Path(dSym)
	if err := os.Symlink(pSym, filepath.Join(sb1, "rootfs.ext4")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	pQCOW2, _ := cache.Path(dQCOW2)
	writeFakeQCOW2(t, filepath.Join(sb2, "disk.qcow2"), pQCOW2)
	if err := os.WriteFile(filepath.Join(sb3, "manifest.json"), []byte(`{"rootfs_digest":"`+dManifest+`"}`), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	// Simulate node restart with a brand new ArtifactCache instance scanning refs from disk.
	restarted, err := NewArtifactCache(stateDir, WithCacheClock(func() time.Time {
		curTime = curTime.Add(time.Second)
		return curTime
	}))
	if err != nil {
		t.Fatalf("NewArtifactCache restart: %v", err)
	}

	refs, err := restarted.ScanRefs(sandboxesDir)
	if err != nil {
		t.Fatalf("ScanRefs: %v", err)
	}
	for _, d := range []string{dSym, dQCOW2, dManifest} {
		if refs[d] != 1 {
			t.Fatalf("expected scanned refcount 1 for %s, got %d", d, refs[d])
		}
	}
	if refs[dOld] != 0 || refs[dNew] != 0 {
		t.Fatalf("expected unreferenced artifacts to have refcount 0, got old=%d new=%d", refs[dOld], refs[dNew])
	}

	// Touch dOld then dNew so LRU order is strictly dOld (older) < dNew (newer).
	if err := restarted.Acquire(dOld); err != nil {
		t.Fatalf("acquire dOld: %v", err)
	}
	restarted.Release(dOld)
	if err := restarted.Acquire(dNew); err != nil {
		t.Fatalf("acquire dNew: %v", err)
	}
	restarted.Release(dNew)

	// Evict down to 400 bytes -> must evict ONLY dOld (oldest unreferenced), keeping all 3 in-use and dNew.
	report, err := restarted.EvictToTarget(400)
	if err != nil {
		t.Fatalf("EvictToTarget(400): %v", err)
	}
	if len(report.EvictedDigests) != 1 || report.EvictedDigests[0] != dOld {
		t.Fatalf("expected only dOld (%s) evicted, got %v", dOld, report.EvictedDigests)
	}

	// Evict down to 0 bytes -> must evict dNew, while strictly keeping all 3 referenced artifacts.
	report2, err := restarted.EvictToTarget(0)
	if err != nil {
		t.Fatalf("EvictToTarget(0): %v", err)
	}
	if len(report2.EvictedDigests) != 1 || report2.EvictedDigests[0] != dNew {
		t.Fatalf("expected only dNew (%s) evicted, got %v", dNew, report2.EvictedDigests)
	}
	if report2.RemainingBytes != 300 {
		t.Fatalf("expected 300 bytes remaining (3 referenced artifacts), got %d", report2.RemainingBytes)
	}
}

func TestDiskStats(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "missing")
	stats, err := DiskStats(dir)
	if err != nil {
		t.Fatalf("DiskStats: %v", err)
	}
	if stats.TotalBytes == 0 {
		t.Fatalf("expected non-zero TotalBytes, got %+v", stats)
	}
}

func TestLocalExt4DriverLifecycleAndVolumeManager(t *testing.T) {
	stateDir := t.TempDir()
	var formatted, resized atomic.Int32

	driver, err := NewLocalExt4Driver(stateDir,
		WithFormatter(func(_ context.Context, path string) error {
			formatted.Add(1)
			f, err := os.OpenFile(path, os.O_WRONLY, 0o644)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = f.WriteAt([]byte("EXT4-MARKER"), 0)
			return err
		}),
		WithResizer(func(_ context.Context, _ string) error {
			resized.Add(1)
			return nil
		}),
	)
	if err != nil {
		t.Fatalf("NewLocalExt4Driver: %v", err)
	}

	mgr := NewVolumeManager()
	if err := mgr.RegisterDriver(driver); err != nil {
		t.Fatalf("RegisterDriver: %v", err)
	}

	gotDefault, err := mgr.DriverForClass("")
	if err != nil || gotDefault.Name() != LocalExt4DriverName {
		t.Fatalf("expected local-ext4 for default class, got %v, %v", gotDefault, err)
	}
	for _, stubClass := range []string{"lvm-thin", "zfs", "nfs"} {
		d, err := mgr.DriverForClass(stubClass)
		if err != nil {
			t.Fatalf("DriverForClass(%q): %v", stubClass, err)
		}
		if _, err := d.Create(context.Background(), "v", 16); !errors.Is(err, ErrDriverNotImplemented) {
			t.Fatalf("expected ErrDriverNotImplemented for %s, got %v", stubClass, err)
		}
	}

	ctx := context.Background()
	volPath, err := driver.Create(ctx, "vol-1", 4)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if formatted.Load() != 1 {
		t.Fatalf("expected formatter to be called once, got %d", formatted.Load())
	}
	info, err := os.Stat(volPath)
	if err != nil || info.Size() != 4*1024*1024 {
		t.Fatalf("unexpected volume size: err=%v info=%v", err, info)
	}

	if err := driver.Resize(ctx, "vol-1", 2); err == nil {
		t.Fatalf("expected shrink to fail")
	}
	if err := driver.Resize(ctx, "vol-1", 8); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	if resized.Load() != 1 {
		t.Fatalf("expected resizer to be called once, got %d", resized.Load())
	}
	info, err = os.Stat(volPath)
	if err != nil || info.Size() != 8*1024*1024 {
		t.Fatalf("unexpected resized volume size: err=%v info=%v", err, info)
	}

	snap, err := driver.Snapshot(ctx, "vol-1", "snap-1")
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.SizeBytes != 8*1024*1024 || len(snap.Digest) != 64 {
		t.Fatalf("unexpected snapshot meta: %+v", snap)
	}

	restoredPath, err := driver.RestoreFromSnapshot(ctx, "vol-2", snap.Path)
	if err != nil {
		t.Fatalf("RestoreFromSnapshot: %v", err)
	}
	marker := make([]byte, len("EXT4-MARKER"))
	f, err := os.Open(restoredPath)
	if err != nil {
		t.Fatalf("open restored volume: %v", err)
	}
	if _, err := io.ReadFull(f, marker); err != nil {
		_ = f.Close()
		t.Fatalf("read restored marker: %v", err)
	}
	_ = f.Close()
	if string(marker) != "EXT4-MARKER" {
		t.Fatalf("restored marker mismatch: %q", string(marker))
	}

	if err := driver.Delete(ctx, "vol-1"); err != nil {
		t.Fatalf("Delete vol-1: %v", err)
	}
	if _, err := os.Stat(volPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected vol-1 to be deleted, err=%v", err)
	}
	// Idempotent delete.
	if err := driver.Delete(ctx, "vol-1"); err != nil {
		t.Fatalf("idempotent Delete vol-1: %v", err)
	}
}
