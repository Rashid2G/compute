package csi

import (
	"bytes"
	"context"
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

func TestLocalExt4ResizeRollbackAndRetry(t *testing.T) {
	stateDir := t.TempDir()
	var failResize atomic.Bool
	failResize.Store(true)
	var resizeCalls atomic.Int32

	drv, err := NewLocalExt4Driver(stateDir,
		WithFormatter(func(_ context.Context, _ string) error { return nil }),
		WithResizer(func(_ context.Context, _ string) error {
			resizeCalls.Add(1)
			if failResize.Load() {
				return errors.New("resize2fs failed")
			}
			return nil
		}),
	)
	if err != nil {
		t.Fatalf("NewLocalExt4Driver: %v", err)
	}

	ctx := context.Background()
	volPath, err := drv.Create(ctx, "vol-rollback", 4)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// First resize fails -> file size must be rolled back to 4 MB.
	if err := drv.Resize(ctx, "vol-rollback", 8); err == nil {
		t.Fatal("expected first resize to fail")
	}
	info, err := os.Stat(volPath)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Size() != 4*1024*1024 {
		t.Fatalf("expected rollback to 4MB, got %d bytes", info.Size())
	}

	// Retry must now succeed and invoke resizer again (not silently no-op).
	failResize.Store(false)
	if err := drv.Resize(ctx, "vol-rollback", 8); err != nil {
		t.Fatalf("retry Resize: %v", err)
	}
	if resizeCalls.Load() != 2 {
		t.Fatalf("expected 2 resizer calls, got %d", resizeCalls.Load())
	}
	info, _ = os.Stat(volPath)
	if info.Size() != 8*1024*1024 {
		t.Fatalf("expected 8MB after retry, got %d", info.Size())
	}

	// Overflow sizeMB must be rejected.
	if err := drv.Resize(ctx, "vol-rollback", maxVolumeSizeMB+1); err == nil {
		t.Fatal("expected overflow sizeMB to be rejected")
	}
}

func TestLocalExt4RestoreConfinedAndNoOverwrite(t *testing.T) {
	stateDir := t.TempDir()
	drv, err := NewLocalExt4Driver(stateDir,
		WithFormatter(func(_ context.Context, _ string) error { return nil }),
	)
	if err != nil {
		t.Fatalf("NewLocalExt4Driver: %v", err)
	}
	ctx := context.Background()

	// Create an outside file that RestoreFromSnapshot must refuse.
	outsideFile := filepath.Join(t.TempDir(), "escape.ext4")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if _, err := drv.RestoreFromSnapshot(ctx, "vol-x", outsideFile); err == nil {
		t.Fatal("expected RestoreFromSnapshot to reject snapshot path outside snapshotsDir")
	}

	// Create valid volume + snapshot, then verify RestoreFromSnapshot refuses to overwrite an existing volume.
	if _, err := drv.Create(ctx, "vol-src", 2); err != nil {
		t.Fatalf("Create: %v", err)
	}
	snap, err := drv.Snapshot(ctx, "vol-src", "snap-1")
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if _, err := drv.RestoreFromSnapshot(ctx, "vol-src", snap.Path); err == nil {
		t.Fatal("expected RestoreFromSnapshot to reject overwriting existing volume")
	}
	// Restore by bare snapshotID into new volume must succeed.
	if _, err := drv.RestoreFromSnapshot(ctx, "vol-restored", "snap-1"); err != nil {
		t.Fatalf("RestoreFromSnapshot by id: %v", err)
	}
}

func TestArtifactCacheSingleFlightCancellationIsolationAndStartupCleanup(t *testing.T) {
	stateDir := t.TempDir()
	tmpDir := filepath.Join(stateDir, "artifacts", "tmp")
	if err := os.MkdirAll(tmpDir, 0o750); err != nil {
		t.Fatalf("mkdir tmpDir: %v", err)
	}
	staleTmp := filepath.Join(tmpDir, ".pull-stale-123.tmp")
	if err := os.WriteFile(staleTmp, []byte("stale"), 0o600); err != nil {
		t.Fatalf("write staleTmp: %v", err)
	}

	cache, err := NewArtifactCache(stateDir)
	if err != nil {
		t.Fatalf("NewArtifactCache: %v", err)
	}
	if _, err := os.Stat(staleTmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected startup sweep to delete .pull-*.tmp, stat err=%v", err)
	}

	payload := bytes.Repeat([]byte("isolation-payload-"), 64)
	digest := sha256Hex(payload)
	art := model.Artifact{
		ObjectMeta: model.ObjectMeta{ID: "art_iso"},
		Spec: model.ArtifactSpec{
			Digest:    digest,
			Kind:      model.ArtifactKindRootFSExt4,
			SizeBytes: int64(len(payload)),
		},
	}

	fetchStarted := make(chan struct{})
	releaseFetch := make(chan struct{})
	fetcher := ChunkFetcherFunc(func(ctx context.Context, _ model.Artifact, _ string) (io.ReadCloser, error) {
		close(fetchStarted)
		select {
		case <-releaseFetch:
			return io.NopCloser(bytes.NewReader(payload)), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})

	ctxA, cancelA := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var errA, errB error
	var pathB string

	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errA = cache.Ensure(ctxA, art, fetcher)
	}()
	<-fetchStarted
	go func() {
		defer wg.Done()
		pathB, errB = cache.EnsureAndAcquire(context.Background(), "sbx-owner-1", art, fetcher)
	}()

	// Give caller B a moment to attach to the in-flight call, then cancel caller A.
	time.Sleep(25 * time.Millisecond)
	cancelA()
	time.Sleep(15 * time.Millisecond)
	close(releaseFetch)
	wg.Wait()

	if !errors.Is(errA, context.Canceled) {
		t.Fatalf("expected caller A to get context.Canceled, got %v", errA)
	}
	if errB != nil || pathB == "" {
		t.Fatalf("expected caller B to succeed despite caller A cancelling, got path=%q err=%v", pathB, errB)
	}
	if got := cache.RefCount(digest); got != 1 {
		t.Fatalf("expected refcount 1 from EnsureAndAcquire, got %d", got)
	}

	// ScanRefs with launch.json must detect rootfs_path and stay idempotent with owner refs.
	sbxDir := filepath.Join(stateDir, "sandboxes", "sbx-owner-1")
	if err := os.MkdirAll(sbxDir, 0o750); err != nil {
		t.Fatalf("mkdir sbxDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sbxDir, "launch.json"), []byte(`{"rootfs_path":"`+pathB+`"}`), 0o640); err != nil {
		t.Fatalf("write launch.json: %v", err)
	}
	refs, err := cache.ScanRefs(filepath.Join(stateDir, "sandboxes"))
	if err != nil {
		t.Fatalf("ScanRefs: %v", err)
	}
	if refs[digest] != 1 {
		t.Fatalf("expected launch.json ScanRefs refcount 1, got %d", refs[digest])
	}
	// Re-acquiring for the same owner after restart must NOT double-count.
	if err := cache.AcquireOwner("sbx-owner-1", digest); err != nil {
		t.Fatalf("AcquireOwner: %v", err)
	}
	if got := cache.RefCount(digest); got != 1 {
		t.Fatalf("expected idempotent refcount 1, got %d", got)
	}
	cache.ReleaseOwner("sbx-owner-1", digest)
	if got := cache.RefCount(digest); got != 0 {
		t.Fatalf("expected refcount 0 after release, got %d", got)
	}
}
