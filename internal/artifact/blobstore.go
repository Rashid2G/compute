package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	// SHA256HexLen is the exact length of a lowercase hex-encoded SHA-256 digest.
	SHA256HexLen = 64
)

var (
	// ErrInvalidHash is returned when a chunk hash is not a valid 64-character hex SHA-256 digest.
	ErrInvalidHash = errors.New("artifact: invalid sha256 hex digest")

	// ErrHashMismatch is returned when streamed chunk content does not match its declared SHA-256 digest.
	ErrHashMismatch = errors.New("artifact: sha256 digest mismatch")

	// ErrBlobNotFound is returned when a requested chunk does not exist in the blob store.
	ErrBlobNotFound = errors.New("artifact: blob not found")

	// ErrMissingChunk is returned when committing a manifest that references a missing chunk.
	ErrMissingChunk = errors.New("artifact: manifest references missing chunk")

	// ErrNotImplemented is returned by optional backend hooks that have not been wired.
	ErrNotImplemented = errors.New("artifact: blob store backend not implemented")

	// ErrValidation is returned when an artifact manifest or request fails validation.
	ErrValidation = errors.New("artifact: validation error")

	// ErrPayloadTooLarge is returned when a chunk or manifest exceeds the configured size limit.
	ErrPayloadTooLarge = errors.New("artifact: payload too large")
)

// BlobStore stores and retrieves content-addressed binary chunks keyed by SHA-256 hex digest.
type BlobStore interface {
	PutChunk(ctx context.Context, sha256Hex string, r io.Reader) error
	GetChunk(ctx context.Context, sha256Hex string) (io.ReadCloser, int64, error)
	HasChunk(ctx context.Context, sha256Hex string) bool
	DeleteChunk(ctx context.Context, sha256Hex string) error
}

// ValidateSHA256Hex normalizes an optional "sha256:" prefix and validates that the
// digest is a 64-character lowercase hex string.
func ValidateSHA256Hex(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "sha256:")
	if len(s) != SHA256HexLen {
		return "", fmt.Errorf("%w: got length %d", ErrInvalidHash, len(s))
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
		if !isHex {
			return "", fmt.Errorf("%w: non-hex character at index %d", ErrInvalidHash, i)
		}
	}
	return s, nil
}

// LocalBlobStore stores chunks on the local filesystem using the content-addressed layout:
//
//	<dir>/blobs/sha256/<aa>/<hash>
//
// Writes stream into a temporary file, verify the SHA-256 digest strictly, fsync,
// and atomically rename into place.
type LocalBlobStore struct {
	rootDir string
}

// NewLocalBlobStore creates a LocalBlobStore rooted at dir and ensures its base layout exists.
func NewLocalBlobStore(dir string) (*LocalBlobStore, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("artifact: local blob store directory is required")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("artifact: resolve blob dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(abs, "blobs", "sha256"), 0o750); err != nil {
		return nil, fmt.Errorf("artifact: create blob dir: %w", err)
	}
	sweepTempFiles(filepath.Join(abs, "blobs", "sha256"))
	return &LocalBlobStore{rootDir: abs}, nil
}

func sweepTempFiles(blobsRoot string) {
	_ = filepath.WalkDir(blobsRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || d == nil || d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".tmp-") {
			_ = os.Remove(path)
		}
		return nil
	})
}

// RootDir returns the root directory of the LocalBlobStore.
func (l *LocalBlobStore) RootDir() string {
	return l.rootDir
}

func (l *LocalBlobStore) blobPath(hash string) string {
	return filepath.Join(l.rootDir, "blobs", "sha256", hash[:2], hash)
}

// PutChunk writes r to the content-addressed location for sha256Hex using an atomic
// temp-file + rename. It strictly verifies the SHA-256 digest before committing and
// rejects corrupted streams with ErrHashMismatch without modifying existing blobs.
func (l *LocalBlobStore) PutChunk(ctx context.Context, sha256Hex string, r io.Reader) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if r == nil {
		return errors.New("artifact: nil chunk reader")
	}
	hash, err := ValidateSHA256Hex(sha256Hex)
	if err != nil {
		return err
	}

	dst := l.blobPath(hash)
	shardDir := filepath.Dir(dst)
	if err := os.MkdirAll(shardDir, 0o750); err != nil {
		return fmt.Errorf("artifact: create shard dir: %w", err)
	}

	tmp, err := os.CreateTemp(shardDir, ".tmp-"+hash+"-*")
	if err != nil {
		return fmt.Errorf("artifact: create temp blob: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	mw := io.MultiWriter(tmp, hasher)
	if _, err := io.Copy(mw, &contextReader{ctx: ctx, r: r}); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("artifact: write temp blob: %w", err)
	}

	actual := hex.EncodeToString(hasher.Sum(nil))
	if actual != hash {
		_ = tmp.Close()
		return fmt.Errorf("%w: expected %s, got %s", ErrHashMismatch, hash, actual)
	}

	// Deduplicate: if an identical verified blob already exists, discard the temp file.
	if info, err := os.Stat(dst); err == nil && info.Mode().IsRegular() {
		_ = tmp.Close()
		return nil
	}

	if err := tmp.Chmod(0o640); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("artifact: chmod temp blob: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("artifact: sync temp blob: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("artifact: close temp blob: %w", err)
	}

	if err := os.Rename(tmpPath, dst); err != nil {
		return fmt.Errorf("artifact: rename blob into place: %w", err)
	}
	if dirF, err := os.Open(shardDir); err == nil {
		_ = dirF.Sync()
		_ = dirF.Close()
	}
	cleanup = false
	return nil
}

// GetChunk opens the chunk for reading and returns its reader and byte length.
func (l *LocalBlobStore) GetChunk(ctx context.Context, sha256Hex string) (io.ReadCloser, int64, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
	}
	hash, err := ValidateSHA256Hex(sha256Hex)
	if err != nil {
		return nil, 0, err
	}

	f, err := os.Open(l.blobPath(hash))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, ErrBlobNotFound
		}
		return nil, 0, fmt.Errorf("artifact: open blob: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("artifact: stat blob: %w", err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, 0, ErrBlobNotFound
	}
	return f, info.Size(), nil
}

// HasChunk reports whether a valid regular chunk file exists for sha256Hex.
func (l *LocalBlobStore) HasChunk(ctx context.Context, sha256Hex string) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	hash, err := ValidateSHA256Hex(sha256Hex)
	if err != nil {
		return false
	}
	info, err := os.Stat(l.blobPath(hash))
	return err == nil && info.Mode().IsRegular()
}

// DeleteChunk removes the chunk file for sha256Hex if present.
func (l *LocalBlobStore) DeleteChunk(ctx context.Context, sha256Hex string) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	hash, err := ValidateSHA256Hex(sha256Hex)
	if err != nil {
		return err
	}
	if err := os.Remove(l.blobPath(hash)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("artifact: delete blob: %w", err)
	}
	return nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// S3Config holds configuration for an optional S3-compatible object store backend.
type S3Config struct {
	Bucket          string `json:"bucket"`
	Region          string `json:"region,omitempty"`
	Endpoint        string `json:"endpoint,omitempty"`
	Prefix          string `json:"prefix,omitempty"`
	AccessKeyID     string `json:"access_key_id,omitempty"`
	SecretAccessKey string `json:"-"`
	UsePathStyle    bool   `json:"use_path_style,omitempty"`
}

// S3BlobStore is an extension point for storing content-addressed chunks in an
// S3-compatible object store without pulling an AWS SDK into core builds.
type S3BlobStore struct {
	Config  S3Config
	Backend BlobStore
}

// NewS3BlobStore constructs an S3BlobStore with cfg and an optional injected backend.
func NewS3BlobStore(cfg S3Config, backend BlobStore) *S3BlobStore {
	return &S3BlobStore{
		Config:  cfg,
		Backend: backend,
	}
}

func (s *S3BlobStore) PutChunk(ctx context.Context, sha256Hex string, r io.Reader) error {
	if s == nil || s.Backend == nil {
		return ErrNotImplemented
	}
	return s.Backend.PutChunk(ctx, sha256Hex, r)
}

func (s *S3BlobStore) GetChunk(ctx context.Context, sha256Hex string) (io.ReadCloser, int64, error) {
	if s == nil || s.Backend == nil {
		return nil, 0, ErrNotImplemented
	}
	return s.Backend.GetChunk(ctx, sha256Hex)
}

func (s *S3BlobStore) HasChunk(ctx context.Context, sha256Hex string) bool {
	if s == nil || s.Backend == nil {
		return false
	}
	return s.Backend.HasChunk(ctx, sha256Hex)
}

func (s *S3BlobStore) DeleteChunk(ctx context.Context, sha256Hex string) error {
	if s == nil || s.Backend == nil {
		return ErrNotImplemented
	}
	return s.Backend.DeleteChunk(ctx, sha256Hex)
}
