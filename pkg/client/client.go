// Package client provides a typed Go client and configuration loader for the
// Compute /api/v1/ declarative REST and WebSocket APIs.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	defaultHTTPTimeout = 30 * time.Second
	defaultUserAgent   = "compute-go-client/v1"
	maxErrorBodyBytes  = 64 * 1024
)

// Client communicates with the Compute control-plane REST and WebSocket APIs.
type Client struct {
	baseURL    string
	token      string
	tenant     string
	userAgent  string
	httpClient *http.Client
}

// Option configures a Client instance.
type Option func(*Client)

// WithHTTPClient sets a custom *http.Client.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

// WithToken sets the Bearer token or API key sent in Authorization headers.
func WithToken(token string) Option {
	return func(c *Client) {
		c.token = strings.TrimSpace(token)
	}
}

// WithTenant sets the default tenant header (X-Compute-Tenant).
func WithTenant(tenant string) Option {
	return func(c *Client) {
		c.tenant = strings.TrimSpace(tenant)
	}
}

// WithUserAgent sets the User-Agent header sent on HTTP requests.
func WithUserAgent(ua string) Option {
	return func(c *Client) {
		if strings.TrimSpace(ua) != "" {
			c.userAgent = strings.TrimSpace(ua)
		}
	}
}

// New constructs a new Client targeting baseURL (e.g. "http://127.0.0.1:8080").
func New(baseURL string, opts ...Option) *Client {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = DefaultServerURL
	}
	c := &Client{
		baseURL:    baseURL,
		userAgent:  defaultUserAgent,
		httpClient: &http.Client{Timeout: defaultHTTPTimeout},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// BaseURL returns the normalized base URL of the control plane.
func (c *Client) BaseURL() string { return c.baseURL }

// Token returns the configured Bearer token or API key.
func (c *Client) Token() string { return c.token }

// Tenant returns the configured default tenant ID.
func (c *Client) Tenant() string { return c.tenant }

func (c *Client) authHeader() http.Header {
	h := make(http.Header)
	if c.token != "" {
		h.Set("Authorization", "Bearer "+c.token)
	}
	if c.tenant != "" {
		h.Set("X-Compute-Tenant", c.tenant)
	}
	if c.userAgent != "" {
		h.Set("User-Agent", c.userAgent)
	}
	return h
}

func (c *Client) doJSON(ctx context.Context, method, path string, query url.Values, body, out any) error {
	fullURL := c.baseURL + path
	if len(query) > 0 {
		fullURL += "?" + query.Encode()
	}

	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("marshal request body: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		return fmt.Errorf("build request %s %s: %w", method, path, err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.tenant != "" {
		req.Header.Set("X-Compute-Tenant", c.tenant)
	}
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("read response %s %s: %w", method, path, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseAPIError(resp.StatusCode, respBody)
	}

	if out == nil || len(bytes.TrimSpace(respBody)) == 0 {
		return nil
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("decode response %s %s: %w", method, path, err)
	}
	return nil
}

func parseAPIError(status int, body []byte) error {
	trimmed := body
	if len(trimmed) > maxErrorBodyBytes {
		trimmed = trimmed[:maxErrorBodyBytes]
	}
	var apiErr api.APIError
	if err := json.Unmarshal(trimmed, &apiErr); err == nil && (apiErr.Code != "" || apiErr.Message != "") {
		if apiErr.Code == "" {
			apiErr.Code = httpStatusCodeName(status)
		}
		if apiErr.Message == "" {
			apiErr.Message = http.StatusText(status)
		}
		return &apiErr
	}
	msg := strings.TrimSpace(string(trimmed))
	if msg == "" {
		msg = http.StatusText(status)
	}
	return &api.APIError{
		Code:    httpStatusCodeName(status),
		Message: fmt.Sprintf("HTTP %d: %s", status, msg),
	}
}

func httpStatusCodeName(status int) string {
	switch status {
	case http.StatusBadRequest:
		return api.ErrCodeBadRequest
	case http.StatusUnauthorized:
		return api.ErrCodeUnauthenticated
	case http.StatusForbidden:
		return api.ErrCodePermissionDenied
	case http.StatusNotFound:
		return api.ErrCodeNotFound
	case http.StatusConflict:
		return api.ErrCodeConflict
	case http.StatusPreconditionFailed:
		return api.ErrCodePreconditionFailed
	case http.StatusTooManyRequests:
		return api.ErrCodeRateLimited
	case http.StatusGatewayTimeout:
		return api.ErrCodeTimeout
	case http.StatusServiceUnavailable:
		return api.ErrCodeServiceUnavailable
	default:
		return api.ErrCodeInternalError
	}
}

func (c *Client) wsURL(path string, query url.Values) (string, error) {
	u, err := url.Parse(c.baseURL + path)
	if err != nil {
		return "", fmt.Errorf("invalid base URL %q: %w", c.baseURL, err)
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported URL scheme %q", u.Scheme)
	}
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}
	return u.String(), nil
}

// --- Health, Ready, Version, Overview, Auth ---

func (c *Client) Health(ctx context.Context) (*api.HealthResponse, error) {
	var res api.HealthResponse
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/health", nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) Ready(ctx context.Context) (*api.ReadyResponse, error) {
	var res api.ReadyResponse
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/ready", nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) Version(ctx context.Context) (*api.VersionInfo, error) {
	var res api.VersionInfo
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/version", nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) Overview(ctx context.Context) (*api.ClusterOverview, error) {
	var res api.ClusterOverview
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/overview", nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) Capabilities(ctx context.Context) (*api.ClusterCapabilitiesResponse, error) {
	var res api.ClusterCapabilitiesResponse
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/capabilities", nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// --- API Keys ---

func (c *Client) ListAPIKeys(ctx context.Context) (*api.APIKeyList, error) {
	var res api.APIKeyList
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/api-keys", nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) CreateAPIKey(ctx context.Context, req api.CreateAPIKeyRequest) (*api.CreateAPIKeyResponse, error) {
	var res api.CreateAPIKeyResponse
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/api-keys", nil, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) DeleteAPIKey(ctx context.Context, id string) (*api.ActionResponse, error) {
	var res api.ActionResponse
	if err := c.doJSON(ctx, http.MethodDelete, "/api/v1/api-keys/"+url.PathEscape(id), nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) Login(ctx context.Context, req api.LoginRequest) (*api.LoginResponse, error) {
	var res api.LoginResponse
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/auth/login", nil, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) Me(ctx context.Context) (*model.User, error) {
	var res model.User
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/auth/me", nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// --- Nodes & Node Tokens ---

func (c *Client) ListNodes(ctx context.Context) (*api.NodeList, error) {
	var res api.NodeList
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/nodes", nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) GetNode(ctx context.Context, id string) (*model.Node, error) {
	var res model.Node
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/nodes/"+url.PathEscape(id), nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) UpdateNode(ctx context.Context, id string, req api.UpdateNodeRequest) (*model.Node, error) {
	var res model.Node
	if err := c.doJSON(ctx, http.MethodPatch, "/api/v1/nodes/"+url.PathEscape(id), nil, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) DeleteNode(ctx context.Context, id string) (*api.ActionResponse, error) {
	return c.DeleteNodeWithForce(ctx, id, false)
}

func (c *Client) DeleteNodeWithForce(ctx context.Context, id string, force bool) (*api.ActionResponse, error) {
	var q url.Values
	if force {
		q = url.Values{"force": {"true"}}
	}
	var res api.ActionResponse
	if err := c.doJSON(ctx, http.MethodDelete, "/api/v1/nodes/"+url.PathEscape(id), q, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) CreateNodeToken(ctx context.Context, req api.CreateNodeTokenRequest) (*api.CreateNodeTokenResponse, error) {
	var res api.CreateNodeTokenResponse
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/node-tokens", nil, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) ListNodeTokens(ctx context.Context) (*api.NodeTokenList, error) {
	var res api.NodeTokenList
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/node-tokens", nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) DeleteNodeToken(ctx context.Context, id string) (*api.ActionResponse, error) {
	var res api.ActionResponse
	if err := c.doJSON(ctx, http.MethodDelete, "/api/v1/node-tokens/"+url.PathEscape(id), nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// --- Sandboxes ---

func (c *Client) ListSandboxes(ctx context.Context) (*api.SandboxList, error) {
	var res api.SandboxList
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/sandboxes", nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) CreateSandbox(ctx context.Context, req api.CreateSandboxRequest) (*model.Sandbox, error) {
	var res model.Sandbox
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/sandboxes", nil, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) BulkCreateSandboxes(ctx context.Context, req api.BulkCreateSandboxesRequest) (*api.BulkCreateSandboxesResponse, error) {
	var res api.BulkCreateSandboxesResponse
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/sandboxes/bulk", nil, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) BulkSandboxAction(ctx context.Context, req api.BulkSandboxActionRequest) (*api.BulkSandboxActionResponse, error) {
	var res api.BulkSandboxActionResponse
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/sandboxes/bulk-action", nil, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) GetSandbox(ctx context.Context, id string) (*model.Sandbox, error) {
	var res model.Sandbox
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/sandboxes/"+url.PathEscape(id), nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) UpdateSandbox(ctx context.Context, id string, req api.UpdateSandboxRequest) (*model.Sandbox, error) {
	var res model.Sandbox
	if err := c.doJSON(ctx, http.MethodPatch, "/api/v1/sandboxes/"+url.PathEscape(id), nil, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) DeleteSandbox(ctx context.Context, id string) (*api.ActionResponse, error) {
	var res api.ActionResponse
	if err := c.doJSON(ctx, http.MethodDelete, "/api/v1/sandboxes/"+url.PathEscape(id), nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) sandboxAction(ctx context.Context, id, action string) (*api.ActionResponse, error) {
	var res api.ActionResponse
	path := "/api/v1/sandboxes/" + url.PathEscape(id) + "/" + action
	if err := c.doJSON(ctx, http.MethodPost, path, nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) StartSandbox(ctx context.Context, id string) (*api.ActionResponse, error) {
	return c.sandboxAction(ctx, id, "start")
}

func (c *Client) StopSandbox(ctx context.Context, id string) (*api.ActionResponse, error) {
	return c.sandboxAction(ctx, id, "stop")
}

func (c *Client) PauseSandbox(ctx context.Context, id string) (*api.ActionResponse, error) {
	return c.sandboxAction(ctx, id, "pause")
}

func (c *Client) ResumeSandbox(ctx context.Context, id string) (*api.ActionResponse, error) {
	return c.sandboxAction(ctx, id, "resume")
}

func (c *Client) HibernateSandbox(ctx context.Context, id string) (*api.ActionResponse, error) {
	return c.sandboxAction(ctx, id, "hibernate")
}

func (c *Client) ExecSandbox(ctx context.Context, id string, req api.ExecRequest) (*api.ExecResponse, error) {
	var res api.ExecResponse
	path := "/api/v1/sandboxes/" + url.PathEscape(id) + "/exec"
	if err := c.doJSON(ctx, http.MethodPost, path, nil, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// --- Jobs ---

func (c *Client) ListJobs(ctx context.Context) (*api.JobList, error) {
	var res api.JobList
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/jobs", nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) CreateJob(ctx context.Context, req api.CreateJobRequest) (*model.Job, error) {
	var res model.Job
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/jobs", nil, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) GetJob(ctx context.Context, id string) (*model.Job, error) {
	var res model.Job
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/jobs/"+url.PathEscape(id), nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) DeleteJob(ctx context.Context, id string) (*api.ActionResponse, error) {
	var res api.ActionResponse
	if err := c.doJSON(ctx, http.MethodDelete, "/api/v1/jobs/"+url.PathEscape(id), nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// --- Networks ---

func (c *Client) ListNetworks(ctx context.Context) (*api.NetworkList, error) {
	var res api.NetworkList
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/networks", nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) CreateNetwork(ctx context.Context, req api.CreateNetworkRequest) (*model.Network, error) {
	var res model.Network
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/networks", nil, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) GetNetwork(ctx context.Context, id string) (*model.Network, error) {
	var res model.Network
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/networks/"+url.PathEscape(id), nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) DeleteNetwork(ctx context.Context, id string) (*api.ActionResponse, error) {
	var res api.ActionResponse
	if err := c.doJSON(ctx, http.MethodDelete, "/api/v1/networks/"+url.PathEscape(id), nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) ListNetworkEndpoints(ctx context.Context, networkID string) (*api.NetworkEndpointList, error) {
	var res api.NetworkEndpointList
	path := "/api/v1/networks/" + url.PathEscape(networkID) + "/endpoints"
	if err := c.doJSON(ctx, http.MethodGet, path, nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// --- Volumes ---

func (c *Client) ListVolumes(ctx context.Context) (*api.VolumeList, error) {
	var res api.VolumeList
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/volumes", nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) CreateVolume(ctx context.Context, req api.CreateVolumeRequest) (*model.Volume, error) {
	var res model.Volume
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/volumes", nil, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) GetVolume(ctx context.Context, id string) (*model.Volume, error) {
	var res model.Volume
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/volumes/"+url.PathEscape(id), nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) ResizeVolume(ctx context.Context, id string, req api.ResizeVolumeRequest) (*model.Volume, error) {
	var res model.Volume
	path := "/api/v1/volumes/" + url.PathEscape(id) + "/resize"
	if err := c.doJSON(ctx, http.MethodPatch, path, nil, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) DeleteVolume(ctx context.Context, id string) (*api.ActionResponse, error) {
	var res api.ActionResponse
	if err := c.doJSON(ctx, http.MethodDelete, "/api/v1/volumes/"+url.PathEscape(id), nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) CreateVolumeSnapshot(ctx context.Context, volumeID string, req api.CreateVolumeSnapshotRequest) (*model.VolumeSnapshot, error) {
	var res model.VolumeSnapshot
	if req.VolumeID == "" {
		req.VolumeID = volumeID
	}
	path := "/api/v1/volumes/" + url.PathEscape(volumeID) + "/snapshots"
	if err := c.doJSON(ctx, http.MethodPost, path, nil, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) ListVolumeSnapshots(ctx context.Context, volumeID string) (*api.VolumeSnapshotList, error) {
	var res api.VolumeSnapshotList
	path := "/api/v1/volumes/" + url.PathEscape(volumeID) + "/snapshots"
	if err := c.doJSON(ctx, http.MethodGet, path, nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) AttachVolume(ctx context.Context, volumeID string, req api.AttachVolumeRequest) (*model.VolumeAttachment, error) {
	var res model.VolumeAttachment
	if req.VolumeID == "" {
		req.VolumeID = volumeID
	}
	path := "/api/v1/volumes/" + url.PathEscape(volumeID) + "/attach"
	if err := c.doJSON(ctx, http.MethodPost, path, nil, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) DetachVolume(ctx context.Context, volumeID string) (*api.ActionResponse, error) {
	var res api.ActionResponse
	path := "/api/v1/volumes/" + url.PathEscape(volumeID) + "/detach"
	if err := c.doJSON(ctx, http.MethodPost, path, nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// --- Artifacts ---

func (c *Client) ListArtifacts(ctx context.Context) (*api.ArtifactList, error) {
	var res api.ArtifactList
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/artifacts", nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) CreateArtifact(ctx context.Context, req api.CreateArtifactRequest) (*model.Artifact, error) {
	var res model.Artifact
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/artifacts", nil, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) GetArtifact(ctx context.Context, id string) (*model.Artifact, error) {
	var res model.Artifact
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/artifacts/"+url.PathEscape(id), nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) DeleteArtifact(ctx context.Context, id string) (*api.ActionResponse, error) {
	var res api.ActionResponse
	if err := c.doJSON(ctx, http.MethodDelete, "/api/v1/artifacts/"+url.PathEscape(id), nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// --- Migrations ---

func (c *Client) ListMigrations(ctx context.Context) (*api.MigrationList, error) {
	var res api.MigrationList
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/migrations", nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) CreateMigration(ctx context.Context, req api.CreateMigrationRequest) (*model.Migration, error) {
	var res model.Migration
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/migrations", nil, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) GetMigration(ctx context.Context, id string) (*model.Migration, error) {
	var res model.Migration
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/migrations/"+url.PathEscape(id), nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) DeleteMigration(ctx context.Context, id string) (*api.ActionResponse, error) {
	var res api.ActionResponse
	if err := c.doJSON(ctx, http.MethodDelete, "/api/v1/migrations/"+url.PathEscape(id), nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// --- IngressRoutes & PortForwards ---

func (c *Client) ListIngressRoutes(ctx context.Context) (*api.IngressRouteList, error) {
	var res api.IngressRouteList
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/ingress", nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) CreateIngressRoute(ctx context.Context, req api.CreateIngressRouteRequest) (*model.IngressRoute, error) {
	var res model.IngressRoute
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/ingress", nil, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) DeleteIngressRoute(ctx context.Context, id string) (*api.ActionResponse, error) {
	var res api.ActionResponse
	if err := c.doJSON(ctx, http.MethodDelete, "/api/v1/ingress/"+url.PathEscape(id), nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) ListPortForwards(ctx context.Context) (*api.PortForwardList, error) {
	var res api.PortForwardList
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/port-forwards", nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) CreatePortForward(ctx context.Context, req api.CreatePortForwardRequest) (*model.PortForward, error) {
	var res model.PortForward
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/port-forwards", nil, req, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *Client) DeletePortForward(ctx context.Context, id string) (*api.ActionResponse, error) {
	var res api.ActionResponse
	if err := c.doJSON(ctx, http.MethodDelete, "/api/v1/port-forwards/"+url.PathEscape(id), nil, nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// --- WebSocket Watch & Interactive Console ---

// Watch opens a WebSocket stream to /api/v1/watch and emits decoded WatchEvent
// values on the returned channel until ctx is canceled or the server closes the
// connection.
func (c *Client) Watch(ctx context.Context, kind model.ObjectKind, sinceRV int64) (<-chan model.WatchEvent, error) {
	q := make(url.Values)
	if kind != "" {
		q.Set("kind", string(kind))
	}
	if sinceRV > 0 {
		q.Set("since_rv", strconv.FormatInt(sinceRV, 10))
	}
	if c.tenant != "" {
		q.Set("tenant_id", c.tenant)
	}

	target, err := c.wsURL("/api/v1/watch", q)
	if err != nil {
		return nil, err
	}

	conn, _, err := websocket.Dial(ctx, target, &websocket.DialOptions{
		HTTPHeader: c.authHeader(),
	})
	if err != nil {
		return nil, fmt.Errorf("watch dial %s: %w", target, err)
	}

	ch := make(chan model.WatchEvent, 32)
	go func() {
		defer close(ch)
		defer conn.Close(websocket.StatusNormalClosure, "")
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var ev model.WatchEvent
			if err := json.Unmarshal(data, &ev); err != nil {
				continue
			}
			select {
			case ch <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

// ConsoleSession wraps a live WebSocket PTY session to a Sandbox console.
type ConsoleSession struct {
	conn   *websocket.Conn
	mu     sync.Mutex
	closed bool
}

// ConsoleOptions configures an interactive sandbox console WebSocket session.
type ConsoleOptions struct {
	Rows int
	Cols int
	User string
}

// OpenConsole connects to /api/v1/sandboxes/{id}/console over WebSocket.
func (c *Client) OpenConsole(ctx context.Context, sandboxID string, rows, cols int) (*ConsoleSession, error) {
	return c.OpenConsoleWithOptions(ctx, sandboxID, ConsoleOptions{Rows: rows, Cols: cols})
}

// OpenConsoleWithOptions connects to /api/v1/sandboxes/{id}/console over WebSocket
// with optional terminal dimensions and guest user.
func (c *Client) OpenConsoleWithOptions(ctx context.Context, sandboxID string, opts ConsoleOptions) (*ConsoleSession, error) {
	q := make(url.Values)
	if opts.Rows > 0 {
		q.Set("rows", strconv.Itoa(opts.Rows))
	}
	if opts.Cols > 0 {
		q.Set("cols", strconv.Itoa(opts.Cols))
	}
	if strings.TrimSpace(opts.User) != "" {
		q.Set("user", strings.TrimSpace(opts.User))
	}

	path := "/api/v1/sandboxes/" + url.PathEscape(sandboxID) + "/console"
	target, err := c.wsURL(path, q)
	if err != nil {
		return nil, err
	}

	conn, _, err := websocket.Dial(ctx, target, &websocket.DialOptions{
		HTTPHeader: c.authHeader(),
	})
	if err != nil {
		return nil, fmt.Errorf("console dial %s: %w", target, err)
	}
	return &ConsoleSession{conn: conn}, nil
}

// Conn returns the underlying WebSocket connection.
func (s *ConsoleSession) Conn() *websocket.Conn { return s.conn }

// Read reads the next frame (binary or text) from the console stream.
func (s *ConsoleSession) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	if s == nil || s.conn == nil {
		return 0, nil, errors.New("console session is closed")
	}
	return s.conn.Read(ctx)
}

// Write sends raw input bytes as a binary frame to the sandbox PTY.
func (s *ConsoleSession) Write(ctx context.Context, p []byte) error {
	if s == nil || s.conn == nil {
		return errors.New("console session is closed")
	}
	return s.conn.Write(ctx, websocket.MessageBinary, p)
}

// Resize sends a JSON ConsoleResizeMessage control frame to resize the PTY.
func (s *ConsoleSession) Resize(ctx context.Context, rows, cols int) error {
	if s == nil || s.conn == nil {
		return errors.New("console session is closed")
	}
	msg, err := json.Marshal(api.ConsoleResizeMessage{Rows: rows, Cols: cols})
	if err != nil {
		return err
	}
	return s.conn.Write(ctx, websocket.MessageText, msg)
}

// Close gracefully closes the console WebSocket session.
func (s *ConsoleSession) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.conn == nil {
		return nil
	}
	return s.conn.Close(websocket.StatusNormalClosure, "console closed")
}
