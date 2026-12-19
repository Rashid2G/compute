package main

import (
	"github.com/Rashid2G/compute/pkg/client"
)

// Type aliases delegating to pkg/client so existing CLI code and tests keep
// working against the unified REST + WebSocket daemon client.
type (
	DaemonClient              = client.DaemonClient
	DaemonVersion             = client.DaemonVersion
	QueueResponse             = client.QueueResponse
	CreateNetworkRequest      = client.CreateNetworkRequest
	NetworkRecord             = client.NetworkRecord
	NetworkAllocation         = client.NetworkAllocation
	NetworkDetail             = client.NetworkDetail
	ImageItem                 = client.ImageItem
	CreateKeyRequest          = client.CreateKeyRequest
	UpdateKeyRequest          = client.UpdateKeyRequest
	KeyApplyResult            = client.KeyApplyResult
	KeysResponse              = client.KeysResponse
	CreateNodeInviteRequest   = client.CreateNodeInviteRequest
	NodeInviteRecord          = client.NodeInviteRecord
	SandboxFileEntry          = client.SandboxFileEntry
	SandboxFileReadResult     = client.SandboxFileReadResult
	SandboxProcessInfo        = client.SandboxProcessInfo
	ProjectEnvRecord          = client.ProjectEnvRecord
	ProjectEnvResolveRequest  = client.ProjectEnvResolveRequest
	ProjectEnvResolveResponse = client.ProjectEnvResolveResponse
	ProjectEnvPruneRequest    = client.ProjectEnvPruneRequest
	ProjectEnvPruneResponse   = client.ProjectEnvPruneResponse
	daemonHTTPError           = client.DaemonHTTPError
	flexTime                  = client.FlexTime
)

func NewDaemonClient(endpoint string) *DaemonClient {
	return client.NewDaemonClient(endpoint)
}

func NewDaemonClientWithAuth(endpoint, apiKey string) *DaemonClient {
	return client.NewDaemonClientWithAuth(endpoint, apiKey)
}

func isNotFoundError(err error) bool {
	return client.IsNotFoundError(err)
}
