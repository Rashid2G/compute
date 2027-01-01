package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/Rashid2G/compute/pkg/model"
)

const (
	// DefaultArtifactChunkSize is the default chunk size (16 MiB) used when pushing
	// artifact files to /api/v1/artifacts/blobs/chunks/{hash}.
	DefaultArtifactChunkSize int64 = 16 << 20
)

// PushArtifactOptions configures a chunked artifact upload + manifest commit.
type PushArtifactOptions struct {
	FilePath   string
	Name       string
	Kind       model.ArtifactKind
	Arch       string
	Visibility string
	ChunkSize  int64
	Labels     map[string]string
	OnProgress func(uploadedBytes, totalBytes int64, chunkIndex, totalChunks int, skipped bool)
}

func (c *Client) uploadHTTPClient() *http.Client {
	// Use a shallow copy without the short default 30s request timeout so large
	// chunk uploads rely on ctx cancellation instead of timing out mid-stream.
	hc := *c.httpClient
	hc.Timeout = 0
	return &hc
}

// HasArtifactChunk checks whether a content-addressed blob chunk already exists.
func (c *Client) HasArtifactChunk(ctx context.Context, sha256Hex string) (bool, error) {
	path := "/api/v1/artifacts/blobs/chunks/" + url.PathEscape(strings.ToLower(strings.TrimSpace(sha256Hex)))
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, c.baseURL+path, nil)
	if err != nil {
		return false, fmt.Errorf("build HEAD %s: %w", path, err)
	}
	for k, vals := range c.authHeader() {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("HEAD %s: %w", path, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusOK {
		return true, nil
	}
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	return false, parseAPIError(resp.StatusCode, nil)
}

// PutArtifactChunk uploads a single content-addressed chunk to the artifact blob store.
func (c *Client) PutArtifactChunk(ctx context.Context, sha256Hex string, r io.Reader, contentLength int64) error {
	path := "/api/v1/artifacts/blobs/chunks/" + url.PathEscape(strings.ToLower(strings.TrimSpace(sha256Hex)))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.baseURL+path, r)
	if err != nil {
		return fmt.Errorf("build PUT %s: %w", path, err)
	}
	if contentLength >= 0 {
		req.ContentLength = contentLength
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	for k, vals := range c.authHeader() {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	resp, err := c.uploadHTTPClient().Do(req)
	if err != nil {
		return fmt.Errorf("PUT %s: %w", path, err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseAPIError(resp.StatusCode, respBody)
	}
	return nil
}

// CommitArtifactManifest commits an artifact manifest referencing previously uploaded chunks.
func (c *Client) CommitArtifactManifest(ctx context.Context, art model.Artifact) (*model.Artifact, error) {
	var res model.Artifact
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/artifacts/blobs/manifests", nil, art, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// PushArtifact splits a local file into content-addressed chunks, uploads any
// missing chunks to /api/v1/artifacts/blobs/chunks/{hash}, and commits the
// artifact manifest via /api/v1/artifacts/blobs/manifests.
func (c *Client) PushArtifact(ctx context.Context, opts PushArtifactOptions) (*model.Artifact, error) {
	filePath := strings.TrimSpace(opts.FilePath)
	if filePath == "" {
		return nil, fmt.Errorf("file path is required")
	}
	f, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("open artifact file: %w", err)
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat artifact file: %w", err)
	}
	if st.IsDir() {
		return nil, fmt.Errorf("artifact path %q is a directory", filePath)
	}
	totalSize := st.Size()
	if totalSize == 0 {
		return nil, fmt.Errorf("artifact file %q is empty", filePath)
	}

	chunkSize := opts.ChunkSize
	if chunkSize <= 0 {
		chunkSize = DefaultArtifactChunkSize
	}
	totalChunks := int((totalSize + chunkSize - 1) / chunkSize)

	name := strings.TrimSpace(opts.Name)
	if name == "" {
		name = filepath.Base(filePath)
	}
	kind := opts.Kind
	if kind == "" {
		kind = model.ArtifactKindRootFSExt4
	}
	arch := strings.TrimSpace(opts.Arch)
	if arch == "" {
		arch = "amd64"
	}
	visibility := strings.TrimSpace(opts.Visibility)
	if visibility == "" {
		visibility = "private"
	}

	buf := make([]byte, chunkSize)
	wholeHasher := sha256.New()
	chunkHashes := make([]string, 0, totalChunks)
	var uploaded int64

	for idx := 0; ; idx++ {
		n, rerr := io.ReadFull(f, buf)
		if n > 0 {
			chunk := buf[:n]
			wholeHasher.Write(chunk)
			sum := sha256.Sum256(chunk)
			chunkHash := hex.EncodeToString(sum[:])
			chunkHashes = append(chunkHashes, chunkHash)

			exists, herr := c.HasArtifactChunk(ctx, chunkHash)
			if herr != nil {
				return nil, fmt.Errorf("check chunk %d (%s): %w", idx+1, chunkHash[:12], herr)
			}
			if !exists {
				if perr := c.PutArtifactChunk(ctx, chunkHash, bytes.NewReader(chunk), int64(n)); perr != nil {
					return nil, fmt.Errorf("upload chunk %d (%s): %w", idx+1, chunkHash[:12], perr)
				}
			}
			uploaded += int64(n)
			if opts.OnProgress != nil {
				opts.OnProgress(uploaded, totalSize, idx+1, totalChunks, exists)
			}
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return nil, fmt.Errorf("read artifact file: %w", rerr)
		}
	}

	manifest := model.Artifact{
		ObjectMeta: model.ObjectMeta{
			Name:   name,
			Labels: opts.Labels,
		},
		Spec: model.ArtifactSpec{
			Digest:      hex.EncodeToString(wholeHasher.Sum(nil)),
			Kind:        kind,
			Arch:        arch,
			SizeBytes:   totalSize,
			ChunkHashes: chunkHashes,
			Visibility:  visibility,
		},
	}
	return c.CommitArtifactManifest(ctx, manifest)
}
