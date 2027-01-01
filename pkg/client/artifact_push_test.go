package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Rashid2G/compute/pkg/model"
)

func TestPushArtifactChunkedUploadAndDedup(t *testing.T) {
	var mu sync.Mutex
	chunks := make(map[string][]byte)
	var putCount int
	var committed model.Artifact

	mux := http.NewServeMux()
	mux.HandleFunc("HEAD /api/v1/artifacts/blobs/chunks/{hash}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		_, ok := chunks[r.PathValue("hash")]
		mu.Unlock()
		if ok {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("PUT /api/v1/artifacts/blobs/chunks/{hash}", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sum := sha256.Sum256(body)
		got := hex.EncodeToString(sum[:])
		if got != r.PathValue("hash") {
			http.Error(w, "hash mismatch", http.StatusBadRequest)
			return
		}
		mu.Lock()
		chunks[got] = body
		putCount++
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("POST /api/v1/artifacts/blobs/manifests", func(w http.ResponseWriter, r *http.Request) {
		var art model.Artifact
		if err := json.NewDecoder(r.Body).Decode(&art); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		art.ID = "art-pushed-1"
		art.Status.Phase = "Ready"
		mu.Lock()
		committed = art
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(art)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Write a 2.5-chunk file with duplicate first two chunks to test deduplication.
	chunkA := bytes.Repeat([]byte("A"), 1024)
	chunkB := bytes.Repeat([]byte("B"), 512)
	content := append(append([]byte{}, chunkA...), chunkA...)
	content = append(content, chunkB...)
	wholeSum := sha256.Sum256(content)
	wantDigest := hex.EncodeToString(wholeSum[:])

	filePath := filepath.Join(t.TempDir(), "custom.ext4")
	if err := os.WriteFile(filePath, content, 0o600); err != nil {
		t.Fatal(err)
	}

	c := New(srv.URL, WithToken("test-tok"))
	var skippedCount int
	art, err := c.PushArtifact(context.Background(), PushArtifactOptions{
		FilePath:  filePath,
		Name:      "custom-ubuntu",
		Kind:      model.ArtifactKindRootFSExt4,
		Arch:      "amd64",
		ChunkSize: 1024,
		OnProgress: func(uploaded, total int64, idx, totalChunks int, skipped bool) {
			if skipped {
				skippedCount++
			}
		},
	})
	if err != nil {
		t.Fatalf("PushArtifact failed: %v", err)
	}
	if art.ID != "art-pushed-1" {
		t.Fatalf("art.ID = %q, want art-pushed-1", art.ID)
	}
	if committed.Spec.Digest != wantDigest {
		t.Fatalf("digest = %q, want %q", committed.Spec.Digest, wantDigest)
	}
	if len(committed.Spec.ChunkHashes) != 3 {
		t.Fatalf("chunk_hashes len = %d, want 3", len(committed.Spec.ChunkHashes))
	}
	if putCount != 2 || skippedCount != 1 {
		t.Fatalf("expected 2 PUTs and 1 skipped dedup chunk, got putCount=%d skippedCount=%d", putCount, skippedCount)
	}
}
