package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/doctor"
	"github.com/Rashid2G/compute/internal/network"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/version"
)

// DaemonClient is the unified HTTP REST and WebSocket client for the Compute
// daemon control-plane API.
type DaemonClient struct {
	baseURL      string
	apiKey       string
	httpClient   *http.Client
	streamClient *http.Client

	publicURLMu      sync.Mutex
	publicURL        string
	publicURLFetched bool
}

// DaemonVersion is the daemon's /api/v1/version payload. PublicURL is the
// externally reachable base URL the daemon advertises (empty when unset).
type DaemonVersion struct {
	version.Info
	Mode      string `json:"mode,omitempty"`
	PublicURL string `json:"public_url,omitempty"`
}

// QueueResponse is the daemon's /api/v1/queue payload.
type QueueResponse struct {
	QueuedVMs      []*vm.QueueItem       `json:"queued_vms"`
	Count          int                   `json:"count"`
	RunningVMs     int                   `json:"running_vms"`
	RunningVCPUs   int                   `json:"running_vcpus"`
	RunningMemMB   int                   `json:"running_mem_mb"`
	ResourceLimits config.ResourceLimits `json:"resource_limits"`
}

func normalizeDaemonEndpoint(endpoint string) (string, *http.Transport) {
	if strings.HasPrefix(endpoint, "unix://") {
		sockPath := strings.TrimPrefix(endpoint, "unix://")
		transport := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		}
		return "http://unix", transport
	}
	if !strings.HasPrefix(endpoint, "http://") && !strings.HasPrefix(endpoint, "https://") {
		endpoint = "http://" + endpoint
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	return strings.TrimSuffix(endpoint, "/"), transport
}

func loadDefaultAPIKey() string {
	if key := strings.TrimSpace(os.Getenv("COMPUTE_API_KEY")); key != "" {
		return key
	}
	if key := strings.TrimSpace(os.Getenv("COMPUTE_TOKEN")); key != "" {
		return key
	}
	for _, cfgFile := range ResolveCLIConfigReadPaths() {
		if key := readAPIKeyFromFile(cfgFile); key != "" {
			return key
		}
	}
	return ""
}

// NewDaemonClient constructs a DaemonClient targeting endpoint (http://, https://,
// host:port, or unix://). It loads the API key from COMPUTE_API_KEY or
// ~/.compute/config.json when present.
func NewDaemonClient(endpoint string) *DaemonClient {
	return NewDaemonClientWithAuth(endpoint, loadDefaultAPIKey())
}

// NewDaemonClientWithAuth constructs a DaemonClient targeting endpoint using
// the explicitly provided apiKey (without consulting env vars or disk config).
func NewDaemonClientWithAuth(endpoint, apiKey string) *DaemonClient {
	baseURL, transport := normalizeDaemonEndpoint(strings.TrimSpace(endpoint))
	return &DaemonClient{
		baseURL:      baseURL,
		apiKey:       strings.TrimSpace(apiKey),
		httpClient:   &http.Client{Transport: transport, Timeout: 120 * time.Second},
		streamClient: &http.Client{Transport: transport},
	}
}

func (c *DaemonClient) SetAPIKey(key string) {
	c.apiKey = key
}

func (c *DaemonClient) GetAPIKey() string {
	return c.apiKey
}

// SetPublicURL sets the daemon's advertised public base URL for ingress links.
func (c *DaemonClient) SetPublicURL(publicURL string) {
	c.publicURLMu.Lock()
	c.publicURL = strings.TrimRight(strings.TrimSpace(publicURL), "/")
	c.publicURLFetched = true
	c.publicURLMu.Unlock()
}

// DaemonHTTPError represents a non-2xx HTTP response returned by the daemon.
type DaemonHTTPError struct {
	StatusCode int
	Message    string
}

func (e *DaemonHTTPError) Error() string {
	return e.Message
}

// IsNotFoundError reports whether err is a daemon HTTP 404 response.
func IsNotFoundError(err error) bool {
	var httpErr *DaemonHTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound
}

func (c *DaemonClient) applyAuthHeaders(req *http.Request) {
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
		req.Header.Set("X-API-Key", c.apiKey)
	}
}

func (c *DaemonClient) doRequest(ctx context.Context, method, path string, body interface{}, result interface{}) error {
	return c.doRequestWithClient(ctx, c.httpClient, method, path, body, result)
}

func (c *DaemonClient) doRequestWithClient(ctx context.Context, httpClient *http.Client, method, path string, body interface{}, result interface{}) error {
	if strings.ContainsAny(c.apiKey, "\r\n") {
		return fmt.Errorf("invalid COMPUTE_API_KEY: contains newline characters; expected a single-line API token")
	}
	if strings.ContainsAny(c.baseURL, "\r\n") {
		return fmt.Errorf("invalid COMPUTE_DAEMON: contains newline characters")
	}
	if httpClient == nil {
		httpClient = c.httpClient
	}
	var bodyReader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c.applyAuthHeaders(req)

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("connection to daemon failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errObj struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(respBytes, &errObj) == nil && errObj.Error != "" {
			return &DaemonHTTPError{
				StatusCode: resp.StatusCode,
				Message:    fmt.Sprintf("daemon error: %s", errObj.Error),
			}
		}
		return &DaemonHTTPError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("daemon error (status %d): %s", resp.StatusCode, string(respBytes)),
		}
	}

	if result != nil && len(respBytes) > 0 {
		return json.Unmarshal(respBytes, result)
	}
	return nil
}

// GetCapabilities fetches cluster-wide runtime capabilities, default images,
// protocol version, and scheduling policy from GET /api/v1/capabilities.
func (c *DaemonClient) GetCapabilities(ctx context.Context) (*api.ClusterCapabilitiesResponse, error) {
	var caps api.ClusterCapabilitiesResponse
	if err := c.doRequest(ctx, http.MethodGet, "/api/v1/capabilities", nil, &caps); err != nil {
		return nil, err
	}
	return &caps, nil
}

func (c *DaemonClient) CreateVM(ctx context.Context, req vm.CreateRequest) (*db.VM, error) {
	var v db.VM
	err := c.doRequestWithClient(ctx, c.streamClient, http.MethodPost, "/api/v1/vms", req, &v)
	return &v, err
}

func (c *DaemonClient) CloneVM(ctx context.Context, id string, req vm.CreateRequest) (*db.VM, error) {
	var v db.VM
	err := c.doRequestWithClient(ctx, c.streamClient, http.MethodPost, "/api/v1/vms/"+id+"/clone", req, &v)
	return &v, err
}

func (c *DaemonClient) GetTiers(ctx context.Context) ([]config.VMTier, error) {
	var tiers []config.VMTier
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/tiers", nil, &tiers)
	return tiers, err
}

func (c *DaemonClient) ListVMs(ctx context.Context) ([]*db.VM, error) {
	var vms []*db.VM
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/vms", nil, &vms)
	return vms, err
}

func (c *DaemonClient) GetVM(ctx context.Context, id string) (*db.VM, error) {
	var v db.VM
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/vms/"+id, nil, &v)
	return &v, err
}

func (c *DaemonClient) RunVM(ctx context.Context, id string) (*db.VM, error) {
	var v db.VM
	err := c.doRequestWithClient(ctx, c.streamClient, http.MethodPost, "/api/v1/vms/"+id+"/run", nil, &v)
	return &v, err
}

func (c *DaemonClient) SaveState(ctx context.Context, id string) (*db.VM, error) {
	var v db.VM
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/vms/"+id+"/save-state", nil, &v)
	return &v, err
}

func (c *DaemonClient) ResumeVM(ctx context.Context, id string) (*db.VM, error) {
	var v db.VM
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/vms/"+id+"/resume", nil, &v)
	return &v, err
}

func (c *DaemonClient) MigrateVM(ctx context.Context, id string, req api.MigrateVMRequest) (*db.VM, error) {
	var v db.VM
	err := c.doRequestWithClient(ctx, c.streamClient, http.MethodPost, "/api/v1/vms/"+url.PathEscape(id)+"/migrate", req, &v)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (c *DaemonClient) StopVM(ctx context.Context, id string) (*db.VM, error) {
	var v db.VM
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/vms/"+id+"/stop", nil, &v)
	return &v, err
}

func (c *DaemonClient) DeleteVM(ctx context.Context, id string) error {
	return c.doRequest(ctx, http.MethodDelete, "/api/v1/vms/"+id, nil, nil)
}

func (c *DaemonClient) UpdateVMConfig(ctx context.Context, id string, req vm.UpdateVMConfigRequest) (*db.VM, error) {
	var v db.VM
	err := c.doRequest(ctx, http.MethodPatch, "/api/v1/vms/"+id, req, &v)
	return &v, err
}

func (c *DaemonClient) ProtectVM(ctx context.Context, id string) (*db.VM, error) {
	var v db.VM
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/vms/"+id+"/protect", nil, &v)
	return &v, err
}

func (c *DaemonClient) UnprotectVM(ctx context.Context, id string) (*db.VM, error) {
	var v db.VM
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/vms/"+id+"/unprotect", nil, &v)
	return &v, err
}

func (c *DaemonClient) SetVMNetworkIsolation(ctx context.Context, id, mode string) (*db.VM, error) {
	var v db.VM
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/vms/"+id+"/network-isolation", map[string]string{
		"network_isolation": mode,
	}, &v)
	return &v, err
}

// CreateNetworkRequest is the request payload for POST /api/v1/networks.
type CreateNetworkRequest struct {
	Name       string `json:"name"`
	CIDR       string `json:"cidr,omitempty"`
	EgressMode string `json:"egress_mode,omitempty"`
	DNSEnabled *bool  `json:"dns_enabled,omitempty"`
}

// NetworkRecord represents a named shared virtual network returned by /api/v1/networks.
type NetworkRecord struct {
	ID               string `json:"id"`
	OwnerID          string `json:"owner_id,omitempty"`
	Name             string `json:"name"`
	CIDR             string `json:"cidr"`
	GatewayIP        string `json:"gateway_ip"`
	VNI              int    `json:"vni,omitempty"`
	EgressMode       string `json:"egress_mode"`
	DNSEnabled       bool   `json:"dns_enabled"`
	AllocationsCount int    `json:"allocations_count,omitempty"`
	CreatedAt        int64  `json:"created_at,omitempty"`
	UpdatedAt        int64  `json:"updated_at,omitempty"`
}

// NetworkAllocation represents a sandbox IP lease within a named network.
type NetworkAllocation struct {
	ID        string `json:"id,omitempty"`
	NetworkID string `json:"network_id,omitempty"`
	VMID      string `json:"vm_id"`
	VMName    string `json:"vm_name,omitempty"`
	Runtime   string `json:"runtime,omitempty"`
	DNSName   string `json:"dns_name,omitempty"`
	IP        string `json:"ip,omitempty"`
	MAC       string `json:"mac,omitempty"`
	NodeID    string `json:"node_id,omitempty"`
	Status    string `json:"status,omitempty"`
	CreatedAt int64  `json:"created_at,omitempty"`
}

// NetworkDetail is the detailed response returned by GET /api/v1/networks/<idOrName>.
type NetworkDetail struct {
	NetworkRecord
	Allocations []*NetworkAllocation `json:"allocations,omitempty"`
	DNSNames    []string             `json:"dns_names,omitempty"`
}

func (c *DaemonClient) CreateNetwork(ctx context.Context, req CreateNetworkRequest) (*NetworkRecord, error) {
	var netRec NetworkRecord
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/networks", req, &netRec)
	if err != nil {
		return nil, err
	}
	return &netRec, nil
}

func (c *DaemonClient) ListNetworks(ctx context.Context) ([]*NetworkRecord, error) {
	var nets []*NetworkRecord
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/networks", nil, &nets)
	return nets, err
}

func (c *DaemonClient) GetNetwork(ctx context.Context, idOrName string) (*NetworkDetail, error) {
	var detail NetworkDetail
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/networks/"+url.PathEscape(idOrName), nil, &detail)
	if err != nil {
		return nil, err
	}
	return &detail, nil
}

func (c *DaemonClient) DeleteNetwork(ctx context.Context, idOrName string, force bool) error {
	path := "/api/v1/networks/" + url.PathEscape(idOrName)
	if force {
		path += "?force=true"
	}
	return c.doRequest(ctx, http.MethodDelete, path, nil, nil)
}

func (c *DaemonClient) ListNetworkAllocationsByNetwork(ctx context.Context, idOrName string) ([]*NetworkAllocation, error) {
	var allocs []*NetworkAllocation
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/networks/"+url.PathEscape(idOrName)+"/allocations", nil, &allocs)
	return allocs, err
}

func (c *DaemonClient) GetNetworkInfo(ctx context.Context) (*network.NetworkInfo, error) {
	var info network.NetworkInfo
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/network", nil, &info)
	return &info, err
}

func (c *DaemonClient) GetNetworkAllocations(ctx context.Context) ([]*db.NetworkAllocation, error) {
	var allocs []*db.NetworkAllocation
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/network/allocations", nil, &allocs)
	return allocs, err
}

func (c *DaemonClient) PruneNetwork(ctx context.Context) ([]string, error) {
	var res struct {
		Status     string   `json:"status"`
		PrunedTAPs []string `json:"pruned_taps"`
	}
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/network/prune", nil, &res)
	return res.PrunedTAPs, err
}

func (c *DaemonClient) GetNetworkConfig(ctx context.Context) (*network.Config, error) {
	var cfg network.Config
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/network/config", nil, &cfg)
	return &cfg, err
}

// ExposePort publishes a guest port on the daemon's ingress proxy. A host port
// is not required (host_port is left at 0), so exposure does not consume host
// ports and scales with the number of sandboxes rather than host sockets.
func (c *DaemonClient) ExposePort(ctx context.Context, vmID string, guestPort int, public bool, subdomain string) (*db.PortForward, error) {
	payload := map[string]interface{}{
		"guest_port": guestPort,
		"public":     public,
	}
	if subdomain != "" {
		payload["subdomain"] = subdomain
	}
	var pf db.PortForward
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/sandboxes/"+url.PathEscape(vmID)+"/expose", payload, &pf)
	return &pf, err
}

func (c *DaemonClient) ListPortForwards(ctx context.Context, vmID string) ([]*db.PortForward, error) {
	path := "/api/v1/network/port-forwards"
	if vmID != "" {
		path += "?vm_id=" + url.QueryEscape(vmID)
	}
	var pfs []*db.PortForward
	err := c.doRequest(ctx, http.MethodGet, path, nil, &pfs)
	return pfs, err
}

// ListSandboxPorts lists the published guest ports for one sandbox.
func (c *DaemonClient) ListSandboxPorts(ctx context.Context, vmID string) ([]*db.PortForward, error) {
	return c.ListPortForwards(ctx, vmID)
}

func (c *DaemonClient) UnexposePort(ctx context.Context, vmID string, guestPort int) error {
	return c.doRequest(ctx, http.MethodPost, "/api/v1/sandboxes/"+url.PathEscape(vmID)+"/unexpose", map[string]int{"guest_port": guestPort}, nil)
}

func (c *DaemonClient) SetPortForwardPublic(ctx context.Context, pfID string, public bool) (*db.PortForward, error) {
	var pf db.PortForward
	err := c.doRequest(ctx, http.MethodPatch, "/api/v1/network/port-forwards/"+url.PathEscape(pfID), map[string]bool{"public": public}, &pf)
	return &pf, err
}

func (c *DaemonClient) GetConfig(ctx context.Context) (*config.GlobalConfig, error) {
	var cfg config.GlobalConfig
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/config", nil, &cfg)
	return &cfg, err
}

func (c *DaemonClient) GetQueue(ctx context.Context) (*QueueResponse, error) {
	var res QueueResponse
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/queue", nil, &res)
	return &res, err
}

func (c *DaemonClient) ExecVM(ctx context.Context, id string, req vm.ExecRequest) (*vm.ExecResponse, error) {
	var res vm.ExecResponse
	err := c.doRequestWithClient(ctx, c.streamClient, http.MethodPost, "/api/v1/vms/"+id+"/exec", req, &res)
	return &res, err
}

// ExecVMStream executes a command and calls emit for each output chunk as it
// arrives over server-sent events. The final event carries the exit code.
func (c *DaemonClient) ExecVMStream(ctx context.Context, id string, req vm.ExecRequest, emit func(vm.ExecStreamEvent) error) error {
	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/v1/vms/"+id+"/exec-stream", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	c.applyAuthHeaders(httpReq)

	resp, err := c.streamClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("connection to daemon failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		var errObj struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &errObj) == nil && errObj.Error != "" {
			return &DaemonHTTPError{
				StatusCode: resp.StatusCode,
				Message:    fmt.Sprintf("daemon error: %s", errObj.Error),
			}
		}
		return &DaemonHTTPError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("daemon error (status %d): %s", resp.StatusCode, string(body)),
		}
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev vm.ExecStreamEvent
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
			continue
		}
		if err := emit(ev); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func (c *DaemonClient) InspectNetwork(ctx context.Context, id string) (*vm.NetworkInspectResult, error) {
	var res vm.NetworkInspectResult
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/network/inspect/"+id, nil, &res)
	return &res, err
}

func (c *DaemonClient) GetStats(ctx context.Context) (*vm.StatsResult, error) {
	var stats vm.StatsResult
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/stats", nil, &stats)
	return &stats, err
}

func (c *DaemonClient) SetVMPublicIP(ctx context.Context, id string, enabled bool) (*db.VM, error) {
	reqBody := vm.UpdateVMConfigRequest{
		PublicIP:        &enabled,
		PublicIPEnabled: &enabled,
	}
	var res db.VM
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/vms/"+id+"/public-ip", reqBody, &res)
	return &res, err
}

type ImageItem struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	BaseImage   string   `json:"base_image,omitempty"`
	Packages    []string `json:"packages,omitempty"`
	SizeMB      int      `json:"size_mb"`
	Status      string   `json:"status"`
	Kind        string   `json:"kind"`
	CreatedAt   string   `json:"created_at,omitempty"`
}

func (c *DaemonClient) ListImages(ctx context.Context) ([]ImageItem, error) {
	var images []ImageItem
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/images", nil, &images)
	return images, err
}

func (c *DaemonClient) BuildImage(ctx context.Context, req vm.BuildImageRequest) (*db.CustomImage, error) {
	var img db.CustomImage
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/images", req, &img)
	return &img, err
}

func (c *DaemonClient) GetImage(ctx context.Context, idOrName string) (*ImageItem, error) {
	var img ImageItem
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/images/"+idOrName, nil, &img)
	return &img, err
}

func (c *DaemonClient) DeleteImage(ctx context.Context, idOrName string) error {
	return c.doRequest(ctx, http.MethodDelete, "/api/v1/images/"+idOrName, nil, nil)
}

func (c *DaemonClient) ListTemplates(ctx context.Context) ([]*db.Template, error) {
	var templates []*db.Template
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/templates", nil, &templates)
	return templates, err
}

func (c *DaemonClient) CreateTemplate(ctx context.Context, req vm.CreateTemplateRequest) (*db.Template, error) {
	var tpl db.Template
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/templates", req, &tpl)
	return &tpl, err
}

func (c *DaemonClient) GetTemplate(ctx context.Context, idOrName string) (*db.Template, error) {
	var tpl db.Template
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/templates/"+idOrName, nil, &tpl)
	return &tpl, err
}

func (c *DaemonClient) DeleteTemplate(ctx context.Context, idOrName string) error {
	return c.doRequest(ctx, http.MethodDelete, "/api/v1/templates/"+idOrName, nil, nil)
}

func (c *DaemonClient) LaunchTemplate(ctx context.Context, idOrName string, req vm.CreateRequest) (*db.VM, error) {
	var v db.VM
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/templates/"+idOrName+"/launch", req, &v)
	return &v, err
}

type CreateKeyRequest struct {
	Name         string `json:"name"`
	PublicKey    string `json:"public_key"`
	AllSandboxes bool   `json:"all_sandboxes,omitempty"`
	IsDefault    bool   `json:"is_default,omitempty"`
}

type UpdateKeyRequest struct {
	Name         *string `json:"name,omitempty"`
	PublicKey    *string `json:"public_key,omitempty"`
	AllSandboxes *bool   `json:"all_sandboxes,omitempty"`
	IsDefault    *bool   `json:"is_default,omitempty"`
}

// KeyApplyResult reports an account-wide key reconciliation pass.
type KeyApplyResult struct {
	Key  *db.SSHKey           `json:"key"`
	Sync *vm.SSHKeySyncResult `json:"sync,omitempty"`
}

type KeysResponse struct {
	Keys []*db.SSHKey `json:"keys"`
}

func (c *DaemonClient) Host() string {
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// BaseURL returns the daemon origin used for API calls, e.g.
// "http://127.0.0.1:18080". It is also the origin that path-based ingress
// preview URLs are served from.
func (c *DaemonClient) BaseURL() string {
	return strings.TrimSuffix(c.baseURL, "/")
}

func (c *DaemonClient) ListKeys(ctx context.Context) ([]*db.SSHKey, error) {
	var resp KeysResponse
	if err := c.doRequest(ctx, http.MethodGet, "/api/v1/keys", nil, &resp); err != nil {
		var list []*db.SSHKey
		if err2 := c.doRequest(ctx, http.MethodGet, "/api/v1/keys", nil, &list); err2 == nil {
			return list, nil
		}
		return nil, err
	}
	return resp.Keys, nil
}

func (c *DaemonClient) CreateKey(ctx context.Context, name, pubKey string, allSandboxes, isDefault bool) (*db.SSHKey, error) {
	req := CreateKeyRequest{Name: name, PublicKey: pubKey, AllSandboxes: allSandboxes, IsDefault: isDefault}
	var key db.SSHKey
	if err := c.doRequest(ctx, http.MethodPost, "/api/v1/keys", req, &key); err != nil {
		return nil, err
	}
	return &key, nil
}

func (c *DaemonClient) UpdateKey(ctx context.Context, idOrName string, req UpdateKeyRequest) (*db.SSHKey, error) {
	var key db.SSHKey
	if err := c.doRequest(ctx, http.MethodPatch, "/api/v1/keys/"+url.PathEscape(idOrName), req, &key); err != nil {
		return nil, err
	}
	return &key, nil
}

func (c *DaemonClient) ApplyKey(ctx context.Context, idOrName string) (*KeyApplyResult, error) {
	var res KeyApplyResult
	if err := c.doRequest(ctx, http.MethodPost, "/api/v1/keys/"+url.PathEscape(idOrName)+"/apply", nil, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *DaemonClient) ReconcileKeys(ctx context.Context) (*KeyApplyResult, error) {
	var res struct {
		Status string               `json:"status"`
		Sync   *vm.SSHKeySyncResult `json:"sync"`
	}
	if err := c.doRequest(ctx, http.MethodPost, "/api/v1/keys/reconcile", nil, &res); err != nil {
		return nil, err
	}
	return &KeyApplyResult{Sync: res.Sync}, nil
}

func (c *DaemonClient) ReconcileSandboxSSH(ctx context.Context, idOrName string) error {
	return c.doRequest(ctx, http.MethodPost, "/api/v1/sandboxes/"+url.PathEscape(idOrName)+"/reconcile-ssh", nil, nil)
}

func (c *DaemonClient) GetKey(ctx context.Context, idOrName string) (*db.SSHKey, error) {
	var key db.SSHKey
	if err := c.doRequest(ctx, http.MethodGet, "/api/v1/keys/"+idOrName, nil, &key); err != nil {
		return nil, err
	}
	return &key, nil
}

func (c *DaemonClient) DeleteKey(ctx context.Context, idOrName string) error {
	return c.doRequest(ctx, http.MethodDelete, "/api/v1/keys/"+idOrName, nil, nil)
}

// ResourceRequest exposes the job, worker, and pool control-plane API.
func (c *DaemonClient) ResourceRequest(ctx context.Context, method, path string, body, result interface{}) error {
	return c.doRequest(ctx, method, path, body, result)
}

// FlexTime decodes JSON timestamps formatted as either RFC3339 strings or
// Unix epoch integers (seconds or milliseconds) and marshals as RFC3339.
type FlexTime struct {
	time.Time
}

func (ft *FlexTime) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		ft.Time = time.Time{}
		return nil
	}
	if strings.HasPrefix(s, `"`) {
		var str string
		if err := json.Unmarshal(data, &str); err != nil {
			return err
		}
		str = strings.TrimSpace(str)
		if str == "" {
			ft.Time = time.Time{}
			return nil
		}
		t, err := time.Parse(time.RFC3339Nano, str)
		if err != nil {
			t, err = time.Parse(time.RFC3339, str)
		}
		if err != nil {
			return err
		}
		ft.Time = t
		return nil
	}
	var n int64
	if err := json.Unmarshal(data, &n); err != nil {
		return err
	}
	if n == 0 {
		ft.Time = time.Time{}
		return nil
	}
	if n > 1e12 || n < -1e12 {
		ft.Time = time.UnixMilli(n).UTC()
	} else {
		ft.Time = time.Unix(n, 0).UTC()
	}
	return nil
}

func (ft FlexTime) MarshalJSON() ([]byte, error) {
	if ft.Time.IsZero() {
		return []byte("null"), nil
	}
	return json.Marshal(ft.Time.UTC().Format(time.RFC3339))
}

// CreateNodeInviteRequest is the request payload for POST /api/v1/nodes/invites.
type CreateNodeInviteRequest struct {
	Name             string            `json:"name,omitempty"`
	PoolID           string            `json:"pool_id,omitempty"`
	Labels           map[string]string `json:"labels,omitempty"`
	Runtimes         []string          `json:"runtimes,omitempty"`
	AutoProvision    bool              `json:"auto_provision,omitempty"`
	Reusable         bool              `json:"reusable,omitempty"`
	MaxUses          int               `json:"max_uses,omitempty"`
	ExpiresInSeconds int64             `json:"expires_in_seconds,omitempty"`
	ControlPlaneURL  string            `json:"control_plane_url,omitempty"`
	WorkerHome       string            `json:"worker_home,omitempty"`
}

// NodeInviteRecord represents a node invite returned by /api/v1/nodes/invites.
type NodeInviteRecord struct {
	ID                   string            `json:"id"`
	TokenPrefix          string            `json:"token_prefix,omitempty"`
	Token                string            `json:"token,omitempty"`
	Name                 string            `json:"name,omitempty"`
	PoolID               string            `json:"pool_id,omitempty"`
	Labels               map[string]string `json:"labels,omitempty"`
	Runtimes             []string          `json:"runtimes,omitempty"`
	AutoProvision        bool              `json:"auto_provision,omitempty"`
	Reusable             bool              `json:"reusable,omitempty"`
	MaxUses              int               `json:"max_uses,omitempty"`
	UseCount             int               `json:"use_count,omitempty"`
	CreatedBy            string            `json:"created_by,omitempty"`
	ExpiresAt            FlexTime          `json:"expires_at,omitzero"`
	RevokedAt            *FlexTime         `json:"revoked_at,omitempty"`
	CreatedAt            FlexTime          `json:"created_at,omitzero"`
	ControlPlaneURL      string            `json:"control_plane_url,omitempty"`
	ReachabilityWarning  string            `json:"reachability_warning,omitempty"`
	InstallCommand       string            `json:"install_command,omitempty"`
	UninstallCommand     string            `json:"uninstall_command,omitempty"`
	DockerComposeCommand string            `json:"docker_compose_command,omitempty"`
}

func (c *DaemonClient) GetNodeReachability(ctx context.Context) (*api.NodeReachabilityResponse, error) {
	var resp api.NodeReachabilityResponse
	if err := c.doRequest(ctx, http.MethodGet, "/api/v1/nodes/reachability", nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *DaemonClient) GetTailscaleStatus(ctx context.Context) (*api.TailscaleStatusResponse, error) {
	var resp api.TailscaleStatusResponse
	if err := c.doRequest(ctx, http.MethodGet, "/api/v1/nodes/tailscale", nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *DaemonClient) SetTailscaleServe(ctx context.Context, enabled bool, port int) (*api.TailscaleStatusResponse, error) {
	req := api.TailscaleServeToggleRequest{
		Enabled: enabled,
		Port:    port,
	}
	var resp api.TailscaleStatusResponse
	if err := c.doRequest(ctx, http.MethodPost, "/api/v1/nodes/tailscale/serve", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *DaemonClient) CreateNodeInvite(ctx context.Context, req CreateNodeInviteRequest) (*NodeInviteRecord, error) {
	var rec NodeInviteRecord
	if err := c.doRequest(ctx, http.MethodPost, "/api/v1/nodes/invites", req, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func (c *DaemonClient) ListNodeInvites(ctx context.Context) ([]*NodeInviteRecord, error) {
	var raw json.RawMessage
	if err := c.doRequest(ctx, http.MethodGet, "/api/v1/nodes/invites", nil, &raw); err != nil {
		return nil, err
	}
	var invites []*NodeInviteRecord
	if err := json.Unmarshal(raw, &invites); err == nil {
		return invites, nil
	}
	var wrapped struct {
		Invites []*NodeInviteRecord `json:"invites"`
	}
	if err := json.Unmarshal(raw, &wrapped); err != nil {
		return nil, fmt.Errorf("invalid node invites response: %w", err)
	}
	return wrapped.Invites, nil
}

func (c *DaemonClient) RevokeNodeInvite(ctx context.Context, id string) error {
	return c.doRequest(ctx, http.MethodDelete, "/api/v1/nodes/invites/"+url.PathEscape(id), nil, nil)
}

func (c *DaemonClient) RevokeWorkerNode(ctx context.Context, idOrName string) error {
	return c.doRequest(ctx, http.MethodPost, "/api/v1/nodes/"+url.PathEscape(idOrName)+"/revoke", nil, nil)
}

func (c *DaemonClient) DialEventsWS(ctx context.Context) (*websocket.Conn, error) {
	wsURL := c.wsBaseURL() + "/api/v1/ws"
	header := make(http.Header)
	if c.apiKey != "" {
		header.Set("Authorization", "Bearer "+c.apiKey)
		header.Set("X-API-Key", c.apiKey)
	}
	httpClient := c.streamClient
	if httpClient == nil {
		httpClient = c.httpClient
	}
	opts := &websocket.DialOptions{
		HTTPClient:   httpClient,
		HTTPHeader:   header,
		Subprotocols: []string{api.Subprotocol},
	}
	conn, _, err := websocket.Dial(ctx, wsURL, opts)
	return conn, err
}

// Worker, Pool, and Job client methods

func (c *DaemonClient) CreateWorkerToken(ctx context.Context, req api.WorkerTokenCreateRequest) (*api.WorkerTokenResponse, error) {
	var resp api.WorkerTokenResponse
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/worker-tokens", req, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *DaemonClient) ListWorkers(ctx context.Context) ([]*db.WorkerNode, error) {
	var workers []*db.WorkerNode
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/workers", nil, &workers)
	if err != nil {
		return nil, err
	}
	return workers, nil
}

func (c *DaemonClient) GetWorker(ctx context.Context, id string) (*db.WorkerNode, error) {
	var worker db.WorkerNode
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/workers/"+id, nil, &worker)
	if err != nil {
		return nil, err
	}
	return &worker, nil
}

func (c *DaemonClient) CordonWorker(ctx context.Context, id string) error {
	return c.doRequest(ctx, http.MethodPost, "/api/v1/workers/"+id+"/cordon", nil, nil)
}

func (c *DaemonClient) UncordonWorker(ctx context.Context, id string) error {
	return c.doRequest(ctx, http.MethodPost, "/api/v1/workers/"+id+"/uncordon", nil, nil)
}

func (c *DaemonClient) DrainWorker(ctx context.Context, id string) error {
	return c.doRequest(ctx, http.MethodPost, "/api/v1/workers/"+id+"/drain", nil, nil)
}

func (c *DaemonClient) MigrateWorker(ctx context.Context, id string, req api.MigrateWorkerRequest) (*api.WorkerMigrationResponse, error) {
	var resp api.WorkerMigrationResponse
	err := c.doRequestWithClient(ctx, c.streamClient, http.MethodPost, "/api/v1/workers/"+url.PathEscape(id)+"/migrate", req, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *DaemonClient) DeleteWorker(ctx context.Context, id string) error {
	return c.doRequest(ctx, http.MethodDelete, "/api/v1/workers/"+id, nil, nil)
}

func (c *DaemonClient) ProbeWorker(ctx context.Context, id string) (*api.WorkerHostProbeResult, error) {
	var resp api.WorkerHostProbeResult
	if err := c.doRequest(ctx, http.MethodPost, "/api/v1/workers/"+url.PathEscape(id)+"/probe", nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *DaemonClient) ProvisionWorker(ctx context.Context, id string, req api.WorkerProvisionAPIRequest) (*api.WorkerProvisionAPIResponse, error) {
	var resp api.WorkerProvisionAPIResponse
	if err := c.doRequest(ctx, http.MethodPost, "/api/v1/workers/"+url.PathEscape(id)+"/provision", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *DaemonClient) ListWorkerProvisions(ctx context.Context, id string) ([]*db.Operation, error) {
	var ops []*db.Operation
	if err := c.doRequest(ctx, http.MethodGet, "/api/v1/workers/"+url.PathEscape(id)+"/provisions", nil, &ops); err != nil {
		return nil, err
	}
	return ops, nil
}

func (c *DaemonClient) UpdateWorkerProfile(ctx context.Context, id string, req api.WorkerProfileUpdateRequest) (*db.WorkerNode, *api.WorkerConvergeResponse, error) {
	var resp struct {
		Worker   *db.WorkerNode              `json:"worker"`
		Converge *api.WorkerConvergeResponse `json:"converge"`
	}
	if err := c.doRequest(ctx, http.MethodPut, "/api/v1/workers/"+url.PathEscape(id)+"/profile", req, &resp); err != nil {
		return nil, nil, err
	}
	return resp.Worker, resp.Converge, nil
}

func (c *DaemonClient) ConvergeWorker(ctx context.Context, id string) (*api.WorkerConvergeResponse, error) {
	var resp api.WorkerConvergeResponse
	if err := c.doRequest(ctx, http.MethodPost, "/api/v1/workers/"+url.PathEscape(id)+"/converge", nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *DaemonClient) DecommissionWorker(ctx context.Context, id string, req api.WorkerDecommissionRequest) (*api.WorkerDecommissionResponse, error) {
	var resp api.WorkerDecommissionResponse
	if err := c.doRequest(ctx, http.MethodPost, "/api/v1/workers/"+url.PathEscape(id)+"/decommission", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *DaemonClient) GetOperation(ctx context.Context, id string) (*db.Operation, error) {
	var op db.Operation
	if err := c.doRequest(ctx, http.MethodGet, "/api/v1/operations/"+url.PathEscape(id), nil, &op); err != nil {
		return nil, err
	}
	return &op, nil
}

func (c *DaemonClient) DialWorkerShellWS(ctx context.Context, id, shell string, rows, cols int) (*websocket.Conn, error) {
	return c.DialWorkerShellWSWithOptions(ctx, id, shell, rows, cols, "", false)
}

func (c *DaemonClient) DialWorkerShellWSWithOptions(ctx context.Context, id, shell string, rows, cols int, cmd string, exitEvent bool) (*websocket.Conn, error) {
	q := url.Values{}
	if strings.TrimSpace(shell) != "" {
		q.Set("shell", strings.TrimSpace(shell))
	}
	if rows > 0 {
		q.Set("rows", fmt.Sprintf("%d", rows))
	}
	if cols > 0 {
		q.Set("cols", fmt.Sprintf("%d", cols))
	}
	if termEnv := strings.TrimSpace(os.Getenv("TERM")); termEnv != "" {
		q.Set("term", termEnv)
	}
	if strings.TrimSpace(cmd) != "" {
		q.Set("cmd", cmd)
	}
	if exitEvent {
		q.Set("exit_event", "1")
	}
	wsURL := c.wsBaseURL() + "/api/v1/workers/" + url.PathEscape(id) + "/shell"
	if encoded := q.Encode(); encoded != "" {
		wsURL += "?" + encoded
	}
	header := make(http.Header)
	if c.apiKey != "" {
		header.Set("Authorization", "Bearer "+c.apiKey)
		header.Set("X-API-Key", c.apiKey)
	}
	httpClient := c.streamClient
	if httpClient == nil {
		httpClient = c.httpClient
	}
	opts := &websocket.DialOptions{
		HTTPClient: httpClient,
		HTTPHeader: header,
	}
	conn, _, err := websocket.Dial(ctx, wsURL, opts)
	return conn, err
}

func (c *DaemonClient) ListPools(ctx context.Context) ([]*db.WorkerPool, error) {
	var pools []*db.WorkerPool
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/pools", nil, &pools)
	if err != nil {
		return nil, err
	}
	return pools, nil
}

func (c *DaemonClient) CreatePool(ctx context.Context, name string) (*db.WorkerPool, error) {
	var pool db.WorkerPool
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/pools", api.PoolCreateRequest{Name: name}, &pool)
	if err != nil {
		return nil, err
	}
	return &pool, nil
}

func (c *DaemonClient) MigratePool(ctx context.Context, id string, req api.MigratePoolRequest) (*api.PoolMigrationResponse, error) {
	var resp api.PoolMigrationResponse
	err := c.doRequestWithClient(ctx, c.streamClient, http.MethodPost, "/api/v1/pools/"+url.PathEscape(id)+"/migrate", req, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *DaemonClient) DeletePool(ctx context.Context, id string) error {
	return c.doRequest(ctx, http.MethodDelete, "/api/v1/pools/"+id, nil, nil)
}

func (c *DaemonClient) CreateJob(ctx context.Context, req api.JobCreateRequest) (*db.Job, error) {
	var job db.Job
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/jobs", req, &job)
	if err != nil {
		return nil, err
	}
	return &job, nil
}

func (c *DaemonClient) GetJob(ctx context.Context, id string) (*db.Job, error) {
	var job db.Job
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/jobs/"+id, nil, &job)
	if err != nil {
		return nil, err
	}
	return &job, nil
}

func (c *DaemonClient) ListJobs(ctx context.Context) ([]*db.Job, error) {
	var jobs []*db.Job
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/jobs", nil, &jobs)
	if err != nil {
		return nil, err
	}
	return jobs, nil
}

func (c *DaemonClient) CancelJob(ctx context.Context, id string) error {
	return c.doRequest(ctx, http.MethodPost, "/api/v1/jobs/"+id+"/cancel", nil, nil)
}

func (c *DaemonClient) GetJobLogs(ctx context.Context, id string) ([]*db.JobLog, error) {
	var logs []*db.JobLog
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/jobs/"+id+"/logs", nil, &logs)
	if err != nil {
		return nil, err
	}
	return logs, nil
}

func (c *DaemonClient) GetJobPhases(ctx context.Context, id string) ([]*db.JobPhase, error) {
	var phases []*db.JobPhase
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/jobs/"+id+"/phases", nil, &phases)
	if err != nil {
		return nil, err
	}
	return phases, nil
}

// GetReadiness fetches the daemon readiness report. A 503 response is a valid
// report, not a transport error, so `compute doctor` can print remediation.
func (c *DaemonClient) GetReadiness(ctx context.Context) (*doctor.Report, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/v1/ready", nil)
	if err != nil {
		return nil, err
	}
	c.applyAuthHeaders(req)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("connection to daemon failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusServiceUnavailable {
		return nil, &DaemonHTTPError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("daemon error (status %d): %s", resp.StatusCode, string(body)),
		}
	}
	var report doctor.Report
	if err := json.Unmarshal(body, &report); err != nil {
		return nil, fmt.Errorf("invalid readiness response: %w", err)
	}
	return &report, nil
}

// GetSetupStatus fetches the daemon's post-startup bootstrap status.
func (c *DaemonClient) GetSetupStatus(ctx context.Context) (*api.SetupStatus, error) {
	var status api.SetupStatus
	if err := c.doRequest(ctx, http.MethodGet, "/api/v1/setup/status", nil, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

// TriggerSetupBootstrap asks the daemon to run or retry background base-image
// bootstrapping. Requires admin credentials when auth is enabled.
func (c *DaemonClient) TriggerSetupBootstrap(ctx context.Context) (*api.SetupStatus, error) {
	var status api.SetupStatus
	if err := c.doRequest(ctx, http.MethodPost, "/api/v1/setup/bootstrap", nil, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

func (c *DaemonClient) GetVersion(ctx context.Context) (*DaemonVersion, error) {
	var info DaemonVersion
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/version", nil, &info)
	if err != nil {
		return nil, err
	}
	return &info, nil
}

// DiscoverPublicURL learns the daemon's advertised public base URL once, so
// preview links can be printed as absolute public URLs. Failures are ignored:
// links then fall back to the daemon address the CLI connected to.
func (c *DaemonClient) DiscoverPublicURL(ctx context.Context) {
	c.publicURLMu.Lock()
	if c.publicURLFetched {
		c.publicURLMu.Unlock()
		return
	}
	c.publicURLFetched = true
	c.publicURLMu.Unlock()

	qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	info, err := c.GetVersion(qctx)
	if err != nil || info == nil {
		return
	}
	c.publicURLMu.Lock()
	c.publicURL = strings.TrimRight(strings.TrimSpace(info.PublicURL), "/")
	c.publicURLMu.Unlock()
}

// IngressBaseURL is where preview links should point: the daemon's advertised
// public URL when known, otherwise the address this client uses.
func (c *DaemonClient) IngressBaseURL() string {
	c.publicURLMu.Lock()
	public := c.publicURL
	c.publicURLMu.Unlock()
	if public != "" {
		return public
	}
	return c.BaseURL()
}

func (c *DaemonClient) wsBaseURL() string {
	base := strings.TrimSuffix(c.baseURL, "/")
	if strings.HasPrefix(base, "https://") {
		return "wss://" + strings.TrimPrefix(base, "https://")
	}
	return "ws://" + strings.TrimPrefix(base, "http://")
}

func (c *DaemonClient) SSHWebSocketURL(vmID string, query url.Values) string {
	u := fmt.Sprintf("%s/api/v1/vms/%s/ssh", c.wsBaseURL(), url.PathEscape(vmID))
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	return u
}

func (c *DaemonClient) ConsoleWSURL(vmID string) string {
	return fmt.Sprintf("%s/api/v1/vms/%s/console", c.wsBaseURL(), url.PathEscape(vmID))
}

func (c *DaemonClient) DialSSHWebSocket(ctx context.Context, vmID string, query url.Values) (*websocket.Conn, error) {
	wsURL := c.SSHWebSocketURL(vmID, query)
	header := make(http.Header)
	if c.apiKey != "" {
		header.Set("Authorization", "Bearer "+c.apiKey)
		header.Set("X-API-Key", c.apiKey)
	}
	httpClient := c.streamClient
	if httpClient == nil {
		httpClient = c.httpClient
	}
	opts := &websocket.DialOptions{
		HTTPClient: httpClient,
		HTTPHeader: header,
	}
	conn, _, err := websocket.Dial(ctx, wsURL, opts)
	return conn, err
}

func (c *DaemonClient) DialConsoleWebSocket(ctx context.Context, vmID string, query url.Values) (*websocket.Conn, *http.Response, error) {
	wsURL := c.ConsoleWSURL(vmID)
	if len(query) > 0 {
		wsURL += "?" + query.Encode()
	}
	header := make(http.Header)
	if c.apiKey != "" {
		header.Set("Authorization", "Bearer "+c.apiKey)
		header.Set("X-API-Key", c.apiKey)
	}
	httpClient := c.streamClient
	if httpClient == nil {
		httpClient = c.httpClient
	}
	opts := &websocket.DialOptions{
		HTTPClient: httpClient,
		HTTPHeader: header,
	}
	return websocket.Dial(ctx, wsURL, opts)
}

// Auth API methods

func (c *DaemonClient) Signup(ctx context.Context, email, username, displayName, password string) error {
	req := map[string]string{
		"email":        email,
		"username":     username,
		"display_name": displayName,
		"password":     password,
	}
	return c.doRequest(ctx, http.MethodPost, "/api/v1/auth/signup", req, nil)
}

func (c *DaemonClient) Login(ctx context.Context, username, password string) (string, map[string]interface{}, error) {
	req := map[string]string{
		"username": username,
		"password": password,
	}
	var res struct {
		Token string                 `json:"token"`
		User  map[string]interface{} `json:"user"`
	}
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/auth/login", req, &res)
	if err != nil {
		return "", nil, err
	}
	return res.Token, res.User, nil
}

func (c *DaemonClient) GetMe(ctx context.Context) (map[string]interface{}, error) {
	var res map[string]interface{}
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/auth/me", nil, &res)
	return res, err
}

func (c *DaemonClient) CreateAPIKey(ctx context.Context, name string, expiresInSec int64) (string, error) {
	req := map[string]interface{}{
		"name": name,
	}
	if expiresInSec > 0 {
		req["expires_in_seconds"] = expiresInSec
	}
	var res struct {
		Token string          `json:"token"`
		Key   json.RawMessage `json:"key"`
	}
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/auth/keys", req, &res)
	if err != nil {
		return "", err
	}
	if res.Token != "" {
		return res.Token, nil
	}
	// Backwards compatibility: older daemons returned the secret in "key".
	if len(res.Key) > 0 {
		var keyStr string
		if json.Unmarshal(res.Key, &keyStr) == nil && keyStr != "" {
			return keyStr, nil
		}
		var keyObj struct {
			Token  string `json:"token"`
			Secret string `json:"secret"`
			Value  string `json:"value"`
		}
		if json.Unmarshal(res.Key, &keyObj) == nil {
			if keyObj.Token != "" {
				return keyObj.Token, nil
			}
			if keyObj.Secret != "" {
				return keyObj.Secret, nil
			}
			if keyObj.Value != "" {
				return keyObj.Value, nil
			}
		}
	}
	return "", fmt.Errorf("daemon returned no API key token")
}

func (c *DaemonClient) ListAPIKeys(ctx context.Context) ([]map[string]interface{}, error) {
	var res []map[string]interface{}
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/auth/keys", nil, &res)
	return res, err
}

func (c *DaemonClient) RevokeAPIKey(ctx context.Context, id string) error {
	return c.doRequest(ctx, http.MethodDelete, "/api/v1/auth/keys/"+id, nil, nil)
}

func (c *DaemonClient) ListOrgs(ctx context.Context) ([]map[string]interface{}, error) {
	var res []map[string]interface{}
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/orgs", nil, &res)
	return res, err
}

func (c *DaemonClient) CreateOrg(ctx context.Context, name, slug string) (map[string]interface{}, error) {
	req := map[string]string{
		"name": name,
		"slug": slug,
	}
	var res map[string]interface{}
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/orgs", req, &res)
	return res, err
}

// Filesystem API types & methods

type SandboxFileEntry struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
}

type SandboxFileReadResult struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	Format  string `json:"format"`
	Size    int    `json:"size"`
}

type SandboxProcessInfo struct {
	PID     int     `json:"pid"`
	PPID    int     `json:"ppid"`
	User    string  `json:"user"`
	CPU     float64 `json:"cpu"`
	Memory  float64 `json:"memory"`
	Status  string  `json:"status"`
	Command string  `json:"command"`
	Args    string  `json:"args"`
}

func (c *DaemonClient) WriteFile(ctx context.Context, sandboxID, path, content, format string) error {
	req := map[string]string{
		"path":    path,
		"content": content,
		"format":  format,
	}
	return c.doRequestWithClient(ctx, c.streamClient, http.MethodPost, "/api/v1/sandboxes/"+sandboxID+"/files/write", req, nil)
}

func (c *DaemonClient) MkdirFile(ctx context.Context, sandboxID, path string) error {
	req := map[string]string{
		"path": path,
	}
	return c.doRequest(ctx, http.MethodPost, "/api/v1/sandboxes/"+sandboxID+"/files/mkdir", req, nil)
}

func (c *DaemonClient) ReadFile(ctx context.Context, sandboxID, path, format string) (string, error) {
	res, err := c.ReadFileDetails(ctx, sandboxID, path, format)
	if err != nil {
		return "", err
	}
	return res.Content, nil
}

func (c *DaemonClient) ReadFileDetails(ctx context.Context, sandboxID, path, format string) (*SandboxFileReadResult, error) {
	q := url.Values{}
	q.Set("path", path)
	if format != "" {
		q.Set("format", format)
	}
	var res SandboxFileReadResult
	err := c.doRequestWithClient(ctx, c.streamClient, http.MethodGet, "/api/v1/sandboxes/"+sandboxID+"/files/read?"+q.Encode(), nil, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

func (c *DaemonClient) ListFiles(ctx context.Context, sandboxID, path string) ([]map[string]interface{}, error) {
	q := url.Values{}
	if path != "" {
		q.Set("path", path)
	}
	var res struct {
		Entries []map[string]interface{} `json:"entries"`
	}
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/sandboxes/"+sandboxID+"/files/list?"+q.Encode(), nil, &res)
	if err != nil {
		return nil, err
	}
	return res.Entries, nil
}

func (c *DaemonClient) ListFilesDetails(ctx context.Context, sandboxID, path string) ([]SandboxFileEntry, error) {
	q := url.Values{}
	if path != "" {
		q.Set("path", path)
	}
	var res struct {
		Entries []SandboxFileEntry `json:"entries"`
	}
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/sandboxes/"+sandboxID+"/files/list?"+q.Encode(), nil, &res)
	if err != nil {
		return nil, err
	}
	return res.Entries, nil
}

func (c *DaemonClient) RemoveFile(ctx context.Context, sandboxID, path string) error {
	q := url.Values{}
	q.Set("path", path)
	return c.doRequest(ctx, http.MethodDelete, "/api/v1/sandboxes/"+sandboxID+"/files?"+q.Encode(), nil, nil)
}

// Process API methods

func (c *DaemonClient) ListProcesses(ctx context.Context, sandboxID string) ([]map[string]interface{}, error) {
	var res struct {
		Processes []map[string]interface{} `json:"processes"`
	}
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/sandboxes/"+sandboxID+"/processes", nil, &res)
	if err != nil {
		return nil, err
	}
	return res.Processes, nil
}

func (c *DaemonClient) ListProcessesDetails(ctx context.Context, sandboxID string) ([]SandboxProcessInfo, error) {
	var res struct {
		Processes []SandboxProcessInfo `json:"processes"`
	}
	err := c.doRequest(ctx, http.MethodGet, "/api/v1/sandboxes/"+sandboxID+"/processes", nil, &res)
	if err != nil {
		return nil, err
	}
	return res.Processes, nil
}

func (c *DaemonClient) StartProcess(ctx context.Context, sandboxID, command, cwd string, env map[string]string) (int, error) {
	req := map[string]interface{}{
		"command": command,
		"cwd":     cwd,
		"env":     env,
	}
	var res struct {
		PID int `json:"pid"`
	}
	err := c.doRequest(ctx, http.MethodPost, "/api/v1/sandboxes/"+sandboxID+"/processes", req, &res)
	if err != nil {
		return 0, err
	}
	return res.PID, nil
}

func (c *DaemonClient) KillProcess(ctx context.Context, sandboxID string, pid int, signal string) error {
	req := map[string]interface{}{
		"pid":    pid,
		"signal": signal,
	}
	return c.doRequest(ctx, http.MethodPost, "/api/v1/sandboxes/"+sandboxID+"/processes/kill", req, nil)
}

// Project environment caching API types & methods (/api/v1/project-envs)

// ProjectEnvRecord represents a cached declarative project environment record.
type ProjectEnvRecord struct {
	ID          string   `json:"id"`
	OwnerID     string   `json:"owner_id,omitempty"`
	ProjectName string   `json:"project_name"`
	EnvHash     string   `json:"env_hash"`
	Runtime     string   `json:"runtime"`
	Arch        string   `json:"arch"`
	ArtifactRef string   `json:"artifact_ref,omitempty"`
	SpecJSON    string   `json:"spec_json"`
	SizeBytes   int64    `json:"size_bytes"`
	Status      string   `json:"status"`
	LastUsedAt  FlexTime `json:"last_used_at,omitzero"`
	CreatedAt   FlexTime `json:"created_at,omitzero"`
}

// ProjectEnvResolveRequest is the request payload for POST /api/v1/project-envs/resolve.
type ProjectEnvResolveRequest struct {
	ProjectName string `json:"project_name"`
	ProjectKey  string `json:"project_key"`
	EnvHash     string `json:"env_hash"`
	Runtime     string `json:"runtime,omitempty"`
	Arch        string `json:"arch,omitempty"`
	SpecJSON    string `json:"spec_json,omitempty"`
	Lifecycle   string `json:"lifecycle,omitempty"`
	Fresh       bool   `json:"fresh,omitempty"`
}

// ProjectEnvResolveResponse is the response payload for POST /api/v1/project-envs/resolve.
type ProjectEnvResolveResponse struct {
	Environment            *ProjectEnvRecord `json:"environment,omitempty"`
	CacheHit               bool              `json:"cache_hit"`
	WarmVMID               string            `json:"warm_vm_id,omitempty"`
	LeaseAcquired          bool              `json:"lease_acquired"`
	LeaseToken             string            `json:"lease_token,omitempty"`
	EphemeralCloneRequired bool              `json:"ephemeral_clone_required"`
	TargetArch             string            `json:"target_arch,omitempty"`
}

// ProjectEnvPruneRequest is the request payload for POST /api/v1/project-envs/prune.
type ProjectEnvPruneRequest struct {
	MaxCacheGB float64 `json:"max_cache_gb,omitempty"`
	TTLHours   int     `json:"ttl_hours,omitempty"`
}

// ProjectEnvPruneResponse is the response payload for POST /api/v1/project-envs/prune.
type ProjectEnvPruneResponse struct {
	PrunedCount int      `json:"pruned_count"`
	FreedBytes  int64    `json:"freed_bytes"`
	PrunedIDs   []string `json:"pruned_ids,omitempty"`
}

func (c *DaemonClient) ListProjectEnvs(ctx context.Context) ([]*ProjectEnvRecord, error) {
	var envs []*ProjectEnvRecord
	if err := c.doRequest(ctx, http.MethodGet, "/api/v1/project-envs", nil, &envs); err != nil {
		return nil, err
	}
	return envs, nil
}

func (c *DaemonClient) ResolveProjectEnv(ctx context.Context, req ProjectEnvResolveRequest) (*ProjectEnvResolveResponse, error) {
	var resp ProjectEnvResolveResponse
	if err := c.doRequest(ctx, http.MethodPost, "/api/v1/project-envs/resolve", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *DaemonClient) ReleaseProjectEnvLease(ctx context.Context, id, projectKey, leaseToken string) error {
	payload := map[string]string{
		"project_key": projectKey,
		"lease_token": leaseToken,
	}
	return c.doRequest(ctx, http.MethodPost, "/api/v1/project-envs/"+url.PathEscape(id)+"/release-lease", payload, nil)
}

func (c *DaemonClient) MarkProjectEnvReady(ctx context.Context, id, artifactRef string, sizeBytes int64) (*ProjectEnvRecord, error) {
	payload := map[string]any{
		"artifact_ref": artifactRef,
		"size_bytes":   sizeBytes,
		"status":       "ready",
	}
	var rec ProjectEnvRecord
	if err := c.doRequest(ctx, http.MethodPost, "/api/v1/project-envs/"+url.PathEscape(id)+"/ready", payload, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func (c *DaemonClient) RebuildProjectEnv(ctx context.Context, id string) (*ProjectEnvRecord, error) {
	var rec ProjectEnvRecord
	if err := c.doRequest(ctx, http.MethodPost, "/api/v1/project-envs/"+url.PathEscape(id)+"/rebuild", nil, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func (c *DaemonClient) DeleteProjectEnv(ctx context.Context, id string) error {
	return c.doRequest(ctx, http.MethodDelete, "/api/v1/project-envs/"+url.PathEscape(id), nil, nil)
}

func (c *DaemonClient) PruneProjectEnvs(ctx context.Context, req ProjectEnvPruneRequest) (*ProjectEnvPruneResponse, error) {
	var resp ProjectEnvPruneResponse
	if err := c.doRequest(ctx, http.MethodPost, "/api/v1/project-envs/prune", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}
