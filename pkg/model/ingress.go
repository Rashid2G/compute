package model

// IngressRoute declares an HTTP/HTTPS L7 routing rule targeting a Sandbox port.
type IngressRoute struct {
	ObjectMeta
	Spec   IngressRouteSpec   `json:"spec"`
	Status IngressRouteStatus `json:"status"`
}

// IngressRouteSpec declares desired hostname, path, TLS, and auth settings for an IngressRoute.
type IngressRouteSpec struct {
	SandboxID      string `json:"sandbox_id"`
	Hostname       string `json:"hostname"`
	PathPrefix     string `json:"path_prefix,omitempty"`
	TargetPort     int    `json:"target_port"`
	TLS            bool   `json:"tls,omitempty"`
	Public         bool   `json:"public,omitempty"`
	AuthMode       string `json:"auth_mode,omitempty"`
	TailscaleServe bool   `json:"tailscale_serve,omitempty"`
}

// IngressRouteStatus reports the realized URL and condition state for an IngressRoute.
type IngressRouteStatus struct {
	Phase      string      `json:"phase,omitempty"`
	URL        string      `json:"url,omitempty"`
	Conditions []Condition `json:"conditions,omitempty"`
}

// PortForward declares an L4 forwarding rule targeting a Sandbox port.
type PortForward struct {
	ObjectMeta
	Spec   PortForwardSpec   `json:"spec"`
	Status PortForwardStatus `json:"status"`
}

// PortForwardSpec declares protocol, listen port, and target port for a PortForward.
type PortForwardSpec struct {
	SandboxID  string `json:"sandbox_id"`
	NodeID     string `json:"node_id,omitempty"`
	Protocol   string `json:"protocol"`
	ListenPort int    `json:"listen_port"`
	TargetPort int    `json:"target_port"`
	Public     bool   `json:"public,omitempty"`
}

// PortForwardStatus reports the bound address and condition state for a PortForward.
type PortForwardStatus struct {
	Phase        string      `json:"phase,omitempty"`
	BoundAddress string      `json:"bound_address,omitempty"`
	Conditions   []Condition `json:"conditions,omitempty"`
}
