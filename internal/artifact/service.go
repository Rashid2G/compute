package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/model"
)

// Service manages content-addressed Artifact manifests in store.Store and binary
// chunks in a BlobStore.
type Service struct {
	store  *store.Store
	blobs  BlobStore
	logger *slog.Logger
}

// NewService creates a new artifact Service.
func NewService(st *store.Store, blobs BlobStore, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		store:  st,
		blobs:  blobs,
		logger: logger,
	}
}

// PutChunk validates sha256Hex and stores the chunk stream in the BlobStore.
func (s *Service) PutChunk(ctx context.Context, sha256Hex string, r io.Reader) error {
	hash, err := ValidateSHA256Hex(sha256Hex)
	if err != nil {
		return err
	}
	return s.blobs.PutChunk(ctx, hash, r)
}

// GetChunk validates sha256Hex and opens the chunk stream from the BlobStore.
func (s *Service) GetChunk(ctx context.Context, sha256Hex string) (io.ReadCloser, int64, error) {
	hash, err := ValidateSHA256Hex(sha256Hex)
	if err != nil {
		return nil, 0, err
	}
	return s.blobs.GetChunk(ctx, hash)
}

// HasChunk reports whether the chunk identified by sha256Hex is stored.
func (s *Service) HasChunk(ctx context.Context, sha256Hex string) bool {
	hash, err := ValidateSHA256Hex(sha256Hex)
	if err != nil {
		return false
	}
	return s.blobs.HasChunk(ctx, hash)
}

// DeleteChunk deletes the chunk identified by sha256Hex from the BlobStore.
func (s *Service) DeleteChunk(ctx context.Context, sha256Hex string) error {
	hash, err := ValidateSHA256Hex(sha256Hex)
	if err != nil {
		return err
	}
	return s.blobs.DeleteChunk(ctx, hash)
}

// CommitArtifact verifies that all chunks referenced by art exist in the BlobStore,
// normalizes digest metadata, marks the manifest Ready, and persists it in store.Store.
func (s *Service) CommitArtifact(ctx context.Context, art *model.Artifact) (*model.Artifact, error) {
	if art == nil {
		return nil, errors.New("artifact: manifest is nil")
	}
	if s.store == nil {
		return nil, errors.New("artifact: store is nil")
	}
	if art.Spec.Kind == "" {
		return nil, errors.New("artifact: spec.kind is required")
	}

	normalizedChunks := make([]string, 0, len(art.Spec.ChunkHashes))
	for _, raw := range art.Spec.ChunkHashes {
		hash, err := ValidateSHA256Hex(raw)
		if err != nil {
			return nil, fmt.Errorf("artifact: chunk hash %q: %w", raw, err)
		}
		if !s.blobs.HasChunk(ctx, hash) {
			return nil, fmt.Errorf("%w: %s", ErrMissingChunk, hash)
		}
		normalizedChunks = append(normalizedChunks, hash)
	}
	art.Spec.ChunkHashes = normalizedChunks

	if strings.TrimSpace(art.Spec.Digest) != "" {
		digest, err := ValidateSHA256Hex(art.Spec.Digest)
		if err != nil {
			return nil, fmt.Errorf("artifact: spec.digest: %w", err)
		}
		art.Spec.Digest = digest
	} else if len(normalizedChunks) == 1 {
		art.Spec.Digest = normalizedChunks[0]
	} else if len(normalizedChunks) > 1 {
		h := sha256.New()
		for _, ch := range normalizedChunks {
			_, _ = io.WriteString(h, ch)
			_, _ = io.WriteString(h, "\n")
		}
		art.Spec.Digest = hex.EncodeToString(h.Sum(nil))
	} else {
		return nil, errors.New("artifact: either spec.digest or spec.chunk_hashes is required")
	}

	if strings.TrimSpace(art.Name) == "" {
		art.Name = string(art.Spec.Kind) + "-" + art.Spec.Digest[:12]
	}

	art.Status.Phase = "Ready"
	model.SetCondition(&art.Status.Conditions, model.Condition{
		Type:               "Ready",
		Status:             model.ConditionTrue,
		Reason:             "Committed",
		Message:            "All artifact chunks verified and committed",
		ObservedGeneration: 1,
	})

	if err := s.store.Create(ctx, model.KindArtifact, art); err != nil {
		return nil, err
	}

	telemetry.LoggerFromContext(ctx, s.logger).Info("artifact committed",
		slog.String("artifact_id", art.ID),
		slog.String("digest", art.Spec.Digest),
		slog.String("kind", string(art.Spec.Kind)),
		slog.Int("chunks", len(art.Spec.ChunkHashes)),
	)
	return art, nil
}

// GetManifest loads an Artifact manifest by ID from store.Store.
func (s *Service) GetManifest(ctx context.Context, id string) (*model.Artifact, error) {
	if s.store == nil {
		return nil, errors.New("artifact: store is nil")
	}
	var art model.Artifact
	if err := s.store.Get(ctx, model.KindArtifact, id, &art); err != nil {
		return nil, err
	}
	return &art, nil
}

// Handler returns an http.Handler serving chunk and manifest endpoints:
//
//	PUT    /chunks/{hash}
//	GET    /chunks/{hash}
//	HEAD   /chunks/{hash}
//	DELETE /chunks/{hash}
//	POST   /manifests
//	GET    /manifests/{id}
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /chunks/{hash}", s.handlePutChunk)
	mux.HandleFunc("GET /chunks/{hash}", s.handleGetChunk)
	mux.HandleFunc("HEAD /chunks/{hash}", s.handleHeadChunk)
	mux.HandleFunc("DELETE /chunks/{hash}", s.handleDeleteChunk)
	mux.HandleFunc("POST /manifests", s.handleCommitManifest)
	mux.HandleFunc("GET /manifests/{id}", s.handleGetManifest)
	return mux
}

func (s *Service) handlePutChunk(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	if err := s.PutChunk(r.Context(), hash, r.Body); err != nil {
		writeArtifactError(w, err)
		return
	}
	norm, _ := ValidateSHA256Hex(hash)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"hash":   norm,
		"status": "stored",
	})
}

func (s *Service) handleGetChunk(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	rc, size, err := s.GetChunk(r.Context(), hash)
	if err != nil {
		writeArtifactError(w, err)
		return
	}
	defer func() { _ = rc.Close() }()

	norm, _ := ValidateSHA256Hex(hash)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.Header().Set("ETag", `"sha256:`+norm+`"`)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

func (s *Service) handleHeadChunk(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	norm, err := ValidateSHA256Hex(hash)
	if err != nil {
		writeArtifactError(w, err)
		return
	}
	if !s.blobs.HasChunk(r.Context(), norm) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("ETag", `"sha256:`+norm+`"`)
	w.WriteHeader(http.StatusOK)
}

func (s *Service) handleDeleteChunk(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	if err := s.DeleteChunk(r.Context(), hash); err != nil {
		writeArtifactError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleCommitManifest(w http.ResponseWriter, r *http.Request) {
	var art model.Artifact
	if err := json.NewDecoder(r.Body).Decode(&art); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON payload: "+err.Error())
		return
	}
	committed, err := s.CommitArtifact(r.Context(), &art)
	if err != nil {
		writeArtifactError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(committed)
}

func (s *Service) handleGetManifest(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	art, err := s.GetManifest(r.Context(), id)
	if err != nil {
		writeArtifactError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(art)
}

func writeArtifactError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrInvalidHash), errors.Is(err, ErrHashMismatch), errors.Is(err, ErrMissingChunk):
		writeJSONError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrBlobNotFound), errors.Is(err, store.ErrNotFound):
		writeJSONError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrAlreadyExists):
		writeJSONError(w, http.StatusConflict, err.Error())
	case errors.Is(err, ErrNotImplemented):
		writeJSONError(w, http.StatusNotImplemented, err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, err.Error())
	}
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
