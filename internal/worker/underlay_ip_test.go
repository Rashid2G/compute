package worker

import (
	"net"
	"testing"
)

func TestExtractControlPlaneHost(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"http://10.128.0.5:18080", "10.128.0.5"},
		{"https://cp.example.com:8443/api", "cp.example.com"},
		{"10.128.0.5:18080", "10.128.0.5"},
		{"[2001:db8::1]:18080", "2001:db8::1"},
		{"10.128.0.5", "10.128.0.5"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := extractControlPlaneHost(tc.in); got != tc.want {
			t.Errorf("extractControlPlaneHost(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDetectUnderlayIP_NeverReturnsLoopbackOrUnspecified(t *testing.T) {
	for _, target := range []string{"", "http://127.0.0.1:18080", "http://10.128.0.1:18080"} {
		ipStr := DetectUnderlayIP(target)
		if ipStr == "" {
			continue // acceptable on a loopback-only container/host
		}
		ip := net.ParseIP(ipStr)
		if ip == nil {
			t.Fatalf("DetectUnderlayIP(%q) returned invalid IP %q", target, ipStr)
		}
		if ip.IsLoopback() || ip.IsUnspecified() {
			t.Fatalf("DetectUnderlayIP(%q) returned loopback/unspecified IP %q", target, ipStr)
		}
	}
}

func TestClientBuildCapabilities_UnderlayIPNotLoopback(t *testing.T) {
	c := &Client{Config: Config{ControlPlaneURL: "http://10.128.0.10:18080"}}
	caps := c.buildCapabilities()
	if raw, ok := caps["underlay_ip"]; ok {
		s, ok := raw.(string)
		if !ok {
			t.Fatalf("caps[underlay_ip] has unexpected type %T", raw)
		}
		ip := net.ParseIP(s)
		if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
			t.Fatalf("caps[underlay_ip] = %q, want valid non-loopback IP", s)
		}
	}
}
