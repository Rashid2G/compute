package model

// NetworkMode selects the isolation and routing topology of a Network.
type NetworkMode string

const (
	NetworkModeIsolated NetworkMode = "Isolated"
	NetworkModeShared   NetworkMode = "Shared"
	NetworkModeOverlay  NetworkMode = "Overlay"
)

// EgressPolicy controls outbound connectivity for endpoints attached to a Network.
type EgressPolicy struct {
	AllowInternet bool     `json:"allow_internet"`
	AllowLAN      bool     `json:"allow_lan"`
	AllowIMDS     bool     `json:"allow_imds"`
	AllowedCIDRs  []string `json:"allowed_cidrs,omitempty"`
}

// Network declares a virtual L2/L3 subnet managed by the control-plane IPAM and node CNI.
type Network struct {
	ObjectMeta
	Spec   NetworkSpec   `json:"spec"`
	Status NetworkStatus `json:"status"`
}

// NetworkSpec declares desired addressing, topology, and egress policy for a Network.
type NetworkSpec struct {
	CIDR         string       `json:"cidr"`
	Gateway      string       `json:"gateway,omitempty"`
	VNI          uint32       `json:"vni"`
	Mode         NetworkMode  `json:"mode"`
	EgressPolicy EgressPolicy `json:"egress_policy"`
	DNSZone      string       `json:"dns_zone,omitempty"`
	MTU          int          `json:"mtu,omitempty"`
}

// NetworkStatus reports observed allocation and peering state for a Network.
type NetworkStatus struct {
	Phase        string      `json:"phase,omitempty"`
	AllocatedIPs int         `json:"allocated_ips"`
	PeerCount    int         `json:"peer_count"`
	Conditions   []Condition `json:"conditions,omitempty"`
}

// NetworkEndpoint binds a Sandbox to a Network with an allocated IP and MAC address.
type NetworkEndpoint struct {
	ObjectMeta
	Spec   NetworkEndpointSpec   `json:"spec"`
	Status NetworkEndpointStatus `json:"status"`
}

// NetworkEndpointSpec declares the desired network attachment for a sandbox.
type NetworkEndpointSpec struct {
	SandboxID string `json:"sandbox_id"`
	NetworkID string `json:"network_id"`
	NodeID    string `json:"node_id"`
	IP        string `json:"ip"`
	MAC       string `json:"mac"`
	Gateway   string `json:"gateway,omitempty"`
	VNI       uint32 `json:"vni,omitempty"`
}

// NetworkEndpointStatus reports the observed host realization of a NetworkEndpoint.
type NetworkEndpointStatus struct {
	Phase         string      `json:"phase,omitempty"`
	HostInterface string      `json:"host_interface,omitempty"`
	Conditions    []Condition `json:"conditions,omitempty"`
}
