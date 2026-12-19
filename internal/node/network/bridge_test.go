package network

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNetwork_Naming(t *testing.T) {
	if IsolatedBridgeName != "cmpbr-iso" {
		t.Fatalf("expected IsolatedBridgeName cmpbr-iso, got %q", IsolatedBridgeName)
	}

	brName := BridgeName(0x001000)
	if brName != "cmpbr-001000" {
		t.Errorf("expected cmpbr-001000, got %s", brName)
	}
	if len(brName) > MaxLinuxIfNameLen {
		t.Errorf("bridge name %q exceeds IFNAMSIZ-1 (%d)", brName, MaxLinuxIfNameLen)
	}

	// Verify 24-bit masking for VNIs > 0xFFFFFF.
	masked := BridgeName(0x12345678)
	if masked != "cmpbr-345678" {
		t.Errorf("expected 24-bit masked bridge name cmpbr-345678, got %s", masked)
	}

	tap1 := TAPName("ins_01JBX29M0A7")
	tap2 := TAPName("ins_01JBX29M0A7")
	if tap1 != tap2 {
		t.Errorf("expected deterministic TAP names, got %s and %s", tap1, tap2)
	}
	if !strings.HasPrefix(tap1, "cmptap-") {
		t.Errorf("expected cmptap- prefix, got %s", tap1)
	}
	if len(tap1) != 15 { // "cmptap-" (7) + 8 hex chars = 15 chars (IFNAMSIZ-1)
		t.Errorf("expected 15-char TAP name, got %d (%s)", len(tap1), tap1)
	}

	veth1 := VethName("ins_01JBX29M0A7")
	veth2 := VethName("ins_01JBX29M0A7")
	if veth1 != veth2 {
		t.Errorf("expected deterministic veth names, got %s and %s", veth1, veth2)
	}
	if !strings.HasPrefix(veth1, "cmpveth-") {
		t.Errorf("expected cmpveth- prefix, got %s", veth1)
	}
	if len(veth1) != 15 { // "cmpveth-" (8) + 7 hex chars = 15 chars (IFNAMSIZ-1)
		t.Errorf("expected 15-char veth name, got %d (%s)", len(veth1), veth1)
	}
}

func TestDisableIPv6At(t *testing.T) {
	procRoot := t.TempDir()
	brName := BridgeName(42)
	sysctlPath := filepath.Join(procRoot, "sys", "net", "ipv6", "conf", brName, "disable_ipv6")
	if err := os.MkdirAll(filepath.Dir(sysctlPath), 0o755); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}
	if err := os.WriteFile(sysctlPath, []byte("0\n"), 0o644); err != nil {
		t.Fatalf("seed sysctl failed: %v", err)
	}

	if err := disableIPv6At(procRoot, brName); err != nil {
		t.Fatalf("disableIPv6At failed: %v", err)
	}

	got, err := os.ReadFile(sysctlPath)
	if err != nil {
		t.Fatalf("read sysctl failed: %v", err)
	}
	if string(got) != "1\n" {
		t.Errorf("expected sysctl value %q, got %q", "1\n", string(got))
	}

	// Missing sysctl file (e.g. kernel with ipv6.disable=1) should be ignored.
	if err := disableIPv6At(procRoot, IsolatedBridgeName); err != nil {
		t.Errorf("expected missing sysctl to be ignored, got %v", err)
	}

	// Path traversal / overlong names must be rejected.
	for _, bad := range []string{"", "../etc", "a/b", "cmpbr-0123456789abcdef"} {
		if err := disableIPv6At(procRoot, bad); err == nil {
			t.Errorf("expected error for invalid interface name %q", bad)
		}
	}
}

func TestNetwork_NetlinkBridgeAndTAP(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("skipping Netlink TAP test requiring root/CAP_NET_ADMIN privileges")
	}

	bm := NewBridgeManager()
	bridgeName := "cmpbr-tst001"
	tapName := TAPName("unit-test-tap")

	// 1. Create bridge
	br, err := bm.EnsureVPCBridge(bridgeName, "10.99.0.1", 24, "02:6d:66:00:10:00")
	if err != nil {
		t.Fatalf("EnsureVPCBridge failed: %v", err)
	}
	defer bm.DeleteBridge(bridgeName)

	// 2. Create TAP
	tap, err := bm.CreateTAP(tapName, 100000, br)
	if err != nil {
		t.Fatalf("CreateTAP failed: %v", err)
	}
	defer bm.DeleteTAP(tapName)

	if tap.Attrs().Name != tapName {
		t.Errorf("expected TAP name %s, got %s", tapName, tap.Attrs().Name)
	}

	if err := bm.AttachSlave(bridgeName, tapName, true); err != nil {
		t.Fatalf("AttachSlave isolated=true failed: %v", err)
	}
}
