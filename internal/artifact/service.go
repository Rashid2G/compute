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
	"sync"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	// DefaultMaxChunkBytes bounds single chunk HTTP uploads (256 MiB).
	DefaultMaxChunkBytes int64 = 256 << 20
	// DefaultMaxManifestBytes bounds JSON manifest commit payloads (4 MiB).
	DefaultMaxManifestBytes int64 = 4 << 20
)

// Caller describes an authenticated principal attached by API server middleware
// when serving artifact blob and manifest HTTP endpoints.
type Caller struct {
	UserID      string
	TenantID    string
	IsAdmin     bool
	CanWrite    bool
	IsNodeToken bool
}

type callerContextKey struct{}

// WithCaller attaches caller authorization context for Service.Handler().
func WithCaller(ctx context.Context, c *Caller) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, callerContextKey{}, c)
}

// CallerFromContext extracts Caller from ctx, or nil if unset.
func CallerFromContext(ctx context.Context) *Caller {
	if ctx == nil {
		return nil
	}
	c, _ := ctx.Value(callerContextKey{}).(*Caller)
	return c
}

// Service manages content-addressed Artifact manifests in store.Store and binary
// chunks in a BlobStore.
type Service struct {
	store            *store.Store
	blobs            BlobStore
	logger           *slog.Logger
	maxChunkBytes    int64
	maxManifestBytes int64
	gcMu             sync.RWMutex
}

// NewService creates a new artifact Service.
func NewService(st *store.Store, blobs BlobStore, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		store:            st,
		blobs:            blobs,
		logger:           logger,
		maxChunkBytes:    DefaultMaxChunkBytes,
		maxManifestBytes: DefaultMaxManifestBytes,
	}
}

// SetMaxChunkBytes overrides the maximum allowed HTTP chunk upload size in bytes.
func (s *Service) SetMaxChunkBytes(n int64) {
	if n > 0 {
		s.maxChunkBytes = n
	}
}

// SetMaxManifestBytes overrides the maximum allowed HTTP manifest JSON size in bytes.
func (s *Service) SetMaxManifestBytes(n int64) {
	if n > 0 {
		s.maxManifestBytes = n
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
	s.gcMu.Lock()
	defer s.gcMu.Unlock()
	return s.blobs.DeleteChunk(ctx, hash)
}

// DeleteUnreferencedChunks removes chunks belonging to art that are no longer
// referenced by any other Artifact manifest in store.Store.
func (s *Service) DeleteUnreferencedChunks(ctx context.Context, art *model.Artifact) error {
	if art == nil || s.blobs == nil {
		return nil
	}
	s.gcMu.Lock()
	defer s.gcMu.Unlock()

	candidates := make(map[string]struct{})
	for _, h := range art.Spec.ChunkHashes {
		if norm, err := ValidateSHA256Hex(h); err == nil {
			candidates[norm] = struct{}{}
		}
	}
	if len(candidates) == 0 && art.Spec.Digest != "" {
		if norm, err := ValidateSHA256Hex(art.Spec.Digest); err == nil {
			candidates[norm] = struct{}{}
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	if s.store != nil {
		all, _, err := store.ListTyped[model.Artifact](ctx, s.store, model.KindArtifact, store.ListFilter{IncludeDeleting: true})
		if err != nil {
			return err
		}
		for i := range all {
			other := &all[i]
			if other.ID == art.ID {
				continue
			}
			for _, h := range other.Spec.ChunkHashes {
				if norm, err := ValidateSHA256Hex(h); err == nil {
					delete(candidates, norm)
				}
			}
			if norm, err := ValidateSHA256Hex(other.Spec.Digest); err == nil {
				delete(candidates, norm)
			}
		}
	}

	var firstErr error
	for h := range candidates {
		if err := s.blobs.DeleteChunk(ctx, h); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// CommitArtifact verifies that all chunks referenced by art exist in the BlobStore,
// computes/verifies the artifact SHA-256 digest over the raw concatenated chunk bytes,
// marks the manifest Ready, and persists it in store.Store.
func (s *Service) CommitArtifact(ctx context.Context, art *model.Artifact) (*model.Artifact, error) {
	if art == nil {
		return nil, fmt.Errorf("%w: manifest is nil", ErrValidation)
	}
	if s.store == nil {
		return nil, errors.New("artifact: store is nil")
	}
	if art.Spec.Kind == "" {
		return nil, fmt.Errorf("%w: spec.kind is required", ErrValidation)
	}

	s.gcMu.RLock()
	defer s.gcMu.RUnlock()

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

	var computedDigest string
	var computedSize int64

	if len(normalizedChunks) > 0 {
		h := sha256.New()
		for _, ch := range normalizedChunks {
			rc, _, err := s.blobs.GetChunk(ctx, ch)
			if err != nil {
				if errors.Is(err, ErrBlobNotFound) {
					return nil, fmt.Errorf("%w: %s", ErrMissingChunk, ch)
				}
				return nil, fmt.Errorf("artifact: open chunk %s: %w", ch, err)
			}
			n, copyErr := io.Copy(h, rc)
			_ = rc.Close()
			if copyErr != nil {
				return nil, fmt.Errorf("artifact: read chunk %s: %w", ch, copyErr)
			}
			computedSize += n
		}
		computedDigest = hex.EncodeToString(h.Sum(nil))

		if strings.TrimSpace(art.Spec.Digest) != "" {
			declared, err := ValidateSHA256Hex(art.Spec.Digest)
			if err != nil {
				return nil, fmt.Errorf("artifact: spec.digest: %w", err)
			}
			if declared != computedDigest {
				return nil, fmt.Errorf("%w: manifest digest %s does not match concatenated chunks %s", ErrHashMismatch, declared, computedDigest)
			}
			art.Spec.Digest = declared
		} else {
			art.Spec.Digest = computedDigest
		}

		if art.Spec.SizeBytes < 0 {
			return nil, fmt.Errorf("%w: spec.size_bytes must be non-negative", ErrValidation)
		}
		if art.Spec.SizeBytes > 0 && art.Spec.SizeBytes != computedSize {
			return nil, fmt.Errorf("%w: spec.size_bytes %d does not match actual chunk bytes %d", ErrValidation, art.Spec.SizeBytes, computedSize)
		}
		art.Spec.SizeBytes = computedSize
	} else if strings.TrimSpace(art.Spec.Digest) != "" {
		digest, err := ValidateSHA256Hex(art.Spec.Digest)
		if err != nil {
			return nil, fmt.Errorf("artifact: spec.digest: %w", err)
		}
		rc, size, err := s.blobs.GetChunk(ctx, digest)
		if err != nil {
			if errors.Is(err, ErrBlobNotFound) {
				return nil, fmt.Errorf("%w: %s", ErrMissingChunk, digest)
			}
			return nil, err
		}
		_ = rc.Close()
		art.Spec.Digest = digest
		if art.Spec.SizeBytes < 0 {
			return nil, fmt.Errorf("%w: spec.size_bytes must be non-negative", ErrValidation)
		}
		if art.Spec.SizeBytes > 0 && art.Spec.SizeBytes != size {
			return nil, fmt.Errorf("%w: spec.size_bytes %d does not match actual blob size %d", ErrValidation, art.Spec.SizeBytes, size)
		}
		art.Spec.SizeBytes = size
	} else {
		return nil, fmt.Errorf("%w: either spec.digest or spec.chunk_hashes is required", ErrValidation)
	}

	if strings.TrimSpace(art.Name) == "" {
		art.Name = string(art.Spec.Kind) + "-" + art.Spec.Digest[:12]
	}
	art.AddFinalizer(model.FinalizerArtifactCleanup)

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
	if caller := CallerFromContext(r.Context()); caller != nil {
		if caller.IsNodeToken || !caller.CanWrite {
			writeJSONError(w, http.StatusForbidden, "write permission required to upload chunks")
			return
		}
	}
	hash := r.PathValue("hash")
	limit := s.maxChunkBytes
	if limit <= 0 {
		limit = DefaultMaxChunkBytes
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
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
	if caller := CallerFromContext(r.Context()); caller != nil {
		if !caller.IsAdmin {
			writeJSONError(w, http.StatusForbidden, "admin role required to delete chunks")
			return
		}
	}
	hash := r.PathValue("hash")
	if err := s.DeleteChunk(r.Context(), hash); err != nil {
		writeArtifactError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleCommitManifest(w http.ResponseWriter, r *http.Request) {
	caller := CallerFromContext(r.Context())
	if caller != nil {
		if caller.IsNodeToken || !caller.CanWrite {
			writeJSONError(w, http.StatusForbidden, "write permission required to commit manifests")
			return
		}
	}

	limit := s.maxManifestBytes
	if limit <= 0 {
		limit = DefaultMaxManifestBytes
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)

	var art model.Artifact
	if err := json.NewDecoder(r.Body).Decode(&art); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "manifest payload too large")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid JSON payload: "+err.Error())
		return
	}

	if caller != nil {
		// Prevent caller-controlled ID, tenant spoofing, or status/finalizer injection.
		art.ID = ""
		art.Finalizers = nil
		art.DeletionTime = nil
		art.Status = model.ArtifactStatus{}
		art.TenantID = caller.TenantID
		if strings.EqualFold(strings.TrimSpace(art.Spec.Visibility), "public") && !caller.IsAdmin {
			writeJSONError(w, http.StatusForbidden, "admin role required to publish public artifacts")
			return
		}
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
	if caller := CallerFromContext(r.Context()); caller != nil {
		if !caller.IsAdmin && !caller.IsNodeToken && art.Spec.Visibility != "public" && art.TenantID != caller.TenantID {
			writeJSONError(w, http.StatusForbidden, "access denied for artifact")
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(art)
}

func writeArtifactError(w http.ResponseWriter, err error) {
	var maxErr *http.MaxBytesError
	switch {
	case errors.As(err, &maxErr), errors.Is(err, ErrPayloadTooLarge):
		writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
	case errors.Is(err, ErrInvalidHash), errors.Is(err, ErrHashMismatch), errors.Is(err, ErrMissingChunk), errors.Is(err, ErrValidation):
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
