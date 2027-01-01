package artifact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/model"
)

func sha256HexOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestLocalBlobStorePutGetDeleteAndVerify(t *testing.T) {
	dir := t.TempDir()
	bs, err := NewLocalBlobStore(dir)
	if err != nil {
		t.Fatalf("NewLocalBlobStore: %v", err)
	}

	ctx := context.Background()
	data := []byte("hello content-addressed artifact store")
	hash := sha256HexOf(data)

	// Invalid hash rejected.
	if err := bs.PutChunk(ctx, "not-a-hash", bytes.NewReader(data)); !errors.Is(err, ErrInvalidHash) {
		t.Fatalf("expected ErrInvalidHash, got %v", err)
	}

	// Corrupted payload rejected with ErrHashMismatch and no temp file left behind.
	if err := bs.PutChunk(ctx, hash, bytes.NewReader([]byte("corrupted bytes"))); !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("expected ErrHashMismatch, got %v", err)
	}
	if bs.HasChunk(ctx, hash) {
		t.Fatalf("corrupted chunk should not exist")
	}
	assertNoTempFiles(t, dir)

	// Valid chunk stored at <dir>/blobs/sha256/<aa>/<hash>.
	if err := bs.PutChunk(ctx, hash, bytes.NewReader(data)); err != nil {
		t.Fatalf("PutChunk valid: %v", err)
	}
	expectedPath := filepath.Join(dir, "blobs", "sha256", hash[:2], hash)
	if _, err := os.Stat(expectedPath); err != nil {
		t.Fatalf("expected chunk at %s: %v", expectedPath, err)
	}
	if !bs.HasChunk(ctx, hash) {
		t.Fatalf("expected HasChunk=true")
	}
	assertNoTempFiles(t, dir)

	// Deduplication: putting the same valid chunk again succeeds cleanly.
	if err := bs.PutChunk(ctx, strings.ToUpper(hash), bytes.NewReader(data)); err != nil {
		t.Fatalf("PutChunk duplicate: %v", err)
	}
	// Corrupted duplicate must still fail without overwriting existing blob.
	if err := bs.PutChunk(ctx, hash, bytes.NewReader([]byte("bad overwrite"))); !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("expected ErrHashMismatch on duplicate bad write, got %v", err)
	}

	// GetChunk returns exact payload and size.
	rc, size, err := bs.GetChunk(ctx, hash)
	if err != nil {
		t.Fatalf("GetChunk: %v", err)
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if size != int64(len(data)) || !bytes.Equal(got, data) {
		t.Fatalf("GetChunk mismatch: size=%d data=%q", size, string(got))
	}

	// DeleteChunk removes blob and is idempotent.
	if err := bs.DeleteChunk(ctx, hash); err != nil {
		t.Fatalf("DeleteChunk: %v", err)
	}
	if bs.HasChunk(ctx, hash) {
		t.Fatalf("expected HasChunk=false after delete")
	}
	if _, _, err := bs.GetChunk(ctx, hash); !errors.Is(err, ErrBlobNotFound) {
		t.Fatalf("expected ErrBlobNotFound, got %v", err)
	}
	if err := bs.DeleteChunk(ctx, hash); err != nil {
		t.Fatalf("DeleteChunk idempotent: %v", err)
	}
}

func TestServiceCommitManifestAndHTTPRoundTrip(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	bs, err := NewLocalBlobStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalBlobStore: %v", err)
	}
	svc := NewService(st, bs, nil)
	ts := httptest.NewServer(svc.Handler())
	defer ts.Close()

	chunk1 := []byte("chunk-one-data")
	chunk2 := []byte("chunk-two-data")
	h1 := sha256HexOf(chunk1)
	h2 := sha256HexOf(chunk2)

	// Commit with missing chunk must fail.
	_, err = svc.CommitArtifact(context.Background(), &model.Artifact{
		ObjectMeta: model.ObjectMeta{Name: "missing-chunk", TenantID: "tnt_1"},
		Spec: model.ArtifactSpec{
			Kind:        model.ArtifactKindRootFSExt4,
			ChunkHashes: []string{h1},
		},
	})
	if !errors.Is(err, ErrMissingChunk) {
		t.Fatalf("expected ErrMissingChunk, got %v", err)
	}

	// HTTP PUT chunk1 corrupted -> 400.
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/chunks/"+h1, bytes.NewReader([]byte("wrong")))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT bad chunk: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for corrupted chunk, got %d", resp.StatusCode)
	}

	// HTTP PUT valid chunk1 and chunk2 -> 201.
	for _, tc := range []struct {
		hash string
		body []byte
	}{
		{h1, chunk1},
		{h2, chunk2},
	} {
		req, _ := http.NewRequest(http.MethodPut, ts.URL+"/chunks/"+tc.hash, bytes.NewReader(tc.body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("PUT chunk %s: %v", tc.hash, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("expected 201 for chunk %s, got %d", tc.hash, resp.StatusCode)
		}
	}

	// HTTP HEAD chunk1 -> 200.
	resp, err = http.Head(ts.URL + "/chunks/" + h1)
	if err != nil {
		t.Fatalf("HEAD chunk1: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for HEAD chunk1, got %d", resp.StatusCode)
	}

	// HTTP GET chunk1 -> exact bytes.
	resp, err = http.Get(ts.URL + "/chunks/" + h1)
	if err != nil {
		t.Fatalf("GET chunk1: %v", err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(got, chunk1) {
		t.Fatalf("GET chunk1 failed: status=%d body=%q", resp.StatusCode, string(got))
	}

	// HTTP POST /manifests -> 201.
	manifest := model.Artifact{
		ObjectMeta: model.ObjectMeta{Name: "ubuntu-24.04", TenantID: "tnt_1"},
		Spec: model.ArtifactSpec{
			Kind:        model.ArtifactKindRootFSExt4,
			Arch:        "amd64",
			SizeBytes:   int64(len(chunk1) + len(chunk2)),
			ChunkHashes: []string{h1, h2},
		},
	}
	body, _ := json.Marshal(manifest)
	resp, err = http.Post(ts.URL+"/manifests", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST /manifests: %v", err)
	}
	var committed model.Artifact
	if err := json.NewDecoder(resp.Body).Decode(&committed); err != nil {
		t.Fatalf("decode committed manifest: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for POST /manifests, got %d", resp.StatusCode)
	}
	if committed.ID == "" || committed.Spec.Digest == "" || committed.Status.Phase != "Ready" {
		t.Fatalf("unexpected committed manifest: %+v", committed)
	}
	wantDigest := sha256HexOf(append(append([]byte(nil), chunk1...), chunk2...))
	if committed.Spec.Digest != wantDigest {
		t.Fatalf("multi-chunk digest = %s, want SHA256(chunk1||chunk2) = %s", committed.Spec.Digest, wantDigest)
	}

	// HTTP GET /manifests/{id} -> 200.
	resp, err = http.Get(ts.URL + "/manifests/" + committed.ID)
	if err != nil {
		t.Fatalf("GET /manifests/{id}: %v", err)
	}
	var fetched model.Artifact
	if err := json.NewDecoder(resp.Body).Decode(&fetched); err != nil {
		t.Fatalf("decode fetched manifest: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || fetched.ID != committed.ID || fetched.Spec.Digest != committed.Spec.Digest {
		t.Fatalf("GET manifest mismatch: status=%d fetched=%+v", resp.StatusCode, fetched)
	}

	// HTTP GET unknown manifest -> 404.
	resp, err = http.Get(ts.URL + "/manifests/art_nonexistent")
	if err != nil {
		t.Fatalf("GET missing manifest: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for missing manifest, got %d", resp.StatusCode)
	}

	// HTTP DELETE chunk2 -> 204.
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/chunks/"+h2, nil)
	resp, err = http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE chunk2: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected 204 for DELETE chunk2, got %d", resp.StatusCode)
	}
}

func TestS3BlobStoreHook(t *testing.T) {
	s3 := NewS3BlobStore(S3Config{Bucket: "compute-artifacts", Region: "us-east-1"}, nil)
	ctx := context.Background()
	h := sha256HexOf([]byte("x"))
	if err := s3.PutChunk(ctx, h, bytes.NewReader([]byte("x"))); !errors.Is(err, ErrNotImplemented) {
		t.Fatalf("expected ErrNotImplemented, got %v", err)
	}
	if _, _, err := s3.GetChunk(ctx, h); !errors.Is(err, ErrNotImplemented) {
		t.Fatalf("expected ErrNotImplemented, got %v", err)
	}
	if s3.HasChunk(ctx, h) {
		t.Fatalf("expected HasChunk=false")
	}
	if err := s3.DeleteChunk(ctx, h); !errors.Is(err, ErrNotImplemented) {
		t.Fatalf("expected ErrNotImplemented, got %v", err)
	}
}

func assertNoTempFiles(t *testing.T, root string) {
	t.Helper()
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if strings.HasPrefix(filepath.Base(path), ".tmp-") {
			t.Fatalf("leftover temp file found: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
}

func TestArtifactServiceHardeningDigestLimitsSweepAndRace(t *testing.T) {
	dir := t.TempDir()
	// Plant an orphaned temp file and verify NewLocalBlobStore sweeps it on startup.
	shardDir := filepath.Join(dir, "blobs", "sha256", "aa")
	if err := os.MkdirAll(shardDir, 0o750); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(shardDir, ".tmp-orphan-123")
	if err := os.WriteFile(orphan, []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}

	bs, err := NewLocalBlobStore(dir)
	if err != nil {
		t.Fatalf("NewLocalBlobStore: %v", err)
	}
	assertNoTempFiles(t, dir)

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	svc := NewService(st, bs, nil)
	svc.SetMaxChunkBytes(64)
	svc.SetMaxManifestBytes(256)
	ts := httptest.NewServer(svc.Handler())
	defer ts.Close()

	// Oversized chunk upload -> 413 Request Entity Too Large.
	big := bytes.Repeat([]byte("A"), 128)
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/chunks/"+sha256HexOf(big), bytes.NewReader(big))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized chunk, got %d", resp.StatusCode)
	}

	// Validation errors (missing kind) must return 400, not 500.
	resp, err = http.Post(ts.URL+"/manifests", "application/json", strings.NewReader(`{"name":"bad"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for validation error, got %d", resp.StatusCode)
	}

	// Commit with empty ChunkHashes and missing blob must fail with ErrMissingChunk.
	_, err = svc.CommitArtifact(context.Background(), &model.Artifact{
		ObjectMeta: model.ObjectMeta{Name: "ghost", TenantID: "tnt_1"},
		Spec:       model.ArtifactSpec{Kind: model.ArtifactKindRootFSExt4, Digest: sha256HexOf([]byte("absent"))},
	})
	if !errors.Is(err, ErrMissingChunk) {
		t.Fatalf("expected ErrMissingChunk for missing single-blob digest, got %v", err)
	}

	// Declared digest mismatch on multi-chunk commit must fail with ErrHashMismatch.
	c1 := []byte("part-1-")
	c2 := []byte("part-2")
	h1 := sha256HexOf(c1)
	h2 := sha256HexOf(c2)
	if err := bs.PutChunk(context.Background(), h1, bytes.NewReader(c1)); err != nil {
		t.Fatal(err)
	}
	if err := bs.PutChunk(context.Background(), h2, bytes.NewReader(c2)); err != nil {
		t.Fatal(err)
	}
	_, err = svc.CommitArtifact(context.Background(), &model.Artifact{
		ObjectMeta: model.ObjectMeta{Name: "bad-digest", TenantID: "tnt_1"},
		Spec: model.ArtifactSpec{
			Kind:        model.ArtifactKindRootFSExt4,
			Digest:      h1, // wrong: should be SHA256(c1||c2)
			ChunkHashes: []string{h1, h2},
		},
	})
	if !errors.Is(err, ErrHashMismatch) {
		t.Fatalf("expected ErrHashMismatch for mismatched declared digest, got %v", err)
	}

	// Concurrent CommitArtifact + DeleteChunk under -race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = svc.CommitArtifact(context.Background(), &model.Artifact{
				ObjectMeta: model.ObjectMeta{TenantID: "tnt_1"},
				Spec:       model.ArtifactSpec{Kind: model.ArtifactKindRootFSExt4, ChunkHashes: []string{h1, h2}},
			})
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = svc.DeleteChunk(context.Background(), h2)
	}()
	wg.Wait()
}
