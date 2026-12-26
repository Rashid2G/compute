//go:build linux

package podman

import (
	"testing"

	"github.com/Rashid2G/compute/internal/cri"
)

func TestFormatIPWithMask(t *testing.T) {
	tests := []struct {
		ip   string
		cidr string
		want string
	}{
		{"10.100.0.2", "10.100.0.0/24", "10.100.0.2/24"},
		{"10.100.1.5", "10.100.0.0/16", "10.100.1.5/16"},
		{"10.100.0.2", "", "10.100.0.2/24"},
		{"10.100.0.2/28", "10.100.0.0/24", "10.100.0.2/28"},
		{"", "10.100.0.0/24", ""},
	}
	for _, tc := range tests {
		if got := formatIPWithMask(tc.ip, tc.cidr); got != tc.want {
			t.Errorf("formatIPWithMask(%q, %q) = %q, want %q", tc.ip, tc.cidr, got, tc.want)
		}
	}
}

func TestResolveContainerAddr(t *testing.T) {
	got, err := resolveContainerAddr(cri.NetworkAttachment{
		IP:   "10.100.0.2",
		CIDR: "10.100.0.0/24",
	})
	if err != nil || got != "10.100.0.2/24" {
		t.Fatalf("resolveContainerAddr(IP+CIDR) = %q, %v; want 10.100.0.2/24", got, err)
	}

	got, err = resolveContainerAddr(cri.NetworkAttachment{
		IP:   "10.100.0.2",
		CIDR: "10.100.0.0/16",
	})
	if err != nil || got != "10.100.0.2/16" {
		t.Fatalf("resolveContainerAddr(IP+/16) = %q, %v; want 10.100.0.2/16", got, err)
	}

	// Bare network CIDR without sandbox IP must be rejected instead of assigning .0/24.
	if _, err := resolveContainerAddr(cri.NetworkAttachment{CIDR: "10.100.0.0/24"}); err == nil {
		t.Fatal("expected error for bare network CIDR without IP")
	}

	// Host CIDR with no IP field still works.
	got, err = resolveContainerAddr(cri.NetworkAttachment{CIDR: "10.100.0.7/24"})
	if err != nil || got != "10.100.0.7/24" {
		t.Fatalf("resolveContainerAddr(host CIDR) = %q, %v; want 10.100.0.7/24", got, err)
	}

	// /32 CIDR is treated as a valid host address.
	got, err = resolveContainerAddr(cri.NetworkAttachment{CIDR: "10.100.0.10/32"})
	if err != nil || got != "10.100.0.10/32" {
		t.Fatalf("resolveContainerAddr(/32) = %q, %v; want 10.100.0.10/32", got, err)
	}
}
