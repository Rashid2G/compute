//go:build linux

package cni

import (
	"testing"

	"github.com/Rashid2G/compute/pkg/model"
	"github.com/google/nftables"
)

func TestLinuxNFTablesCompileAllRuleKinds(t *testing.T) {
	state := PolicyState{
		HostUplinkIface: "eth0",
		Networks: []NetworkPolicy{
			{
				NetworkID:  "net-iso",
				VNI:        10,
				BridgeName: BridgeName(10),
				CIDR:       "10.80.10.0/24",
				GatewayIP:  "10.80.10.1",
				Mode:       model.NetworkModeIsolated,
				EgressPolicy: model.EgressPolicy{
					AllowInternet: true,
					AllowedCIDRs:  []string{"1.1.1.1/32"},
				},
			},
			{
				NetworkID:  "net-airgap",
				VNI:        20,
				BridgeName: BridgeName(20),
				CIDR:       "10.80.20.0/24",
				GatewayIP:  "10.80.20.1",
				Mode:       model.NetworkModeOverlay,
				EgressPolicy: model.EgressPolicy{
					AllowInternet: false,
				},
			},
		},
		Endpoints: []EndpointPolicy{
			{
				SandboxID:  "sb-fc",
				NetworkID:  "net-iso",
				BridgeName: BridgeName(10),
				IfName:     TAPName("sb-fc"),
				IP:         "10.80.10.2",
				MAC:        "02:00:0a:50:0a:02",
				Runtime:    model.RuntimeFirecracker,
			},
			{
				SandboxID:  "sb-pod",
				NetworkID:  "net-airgap",
				BridgeName: BridgeName(20),
				IfName:     VethName("sb-pod"),
				IP:         "10.80.20.2",
				MAC:        "02:00:0a:50:14:02",
				Runtime:    model.RuntimePodman,
			},
		},
		PortForwards: []PortForwardPolicy{
			{
				ID:         "pf-tcp",
				Protocol:   "tcp",
				ListenPort: 8080,
				EndpointIP: "10.80.10.2",
				TargetPort: 80,
				Public:     true,
			},
			{
				ID:         "pf-udp",
				Protocol:   "udp",
				ListenPort: 5353,
				EndpointIP: "10.80.10.2",
				TargetPort: 5353,
				Public:     true,
			},
		},
	}

	rs, err := BuildRuleset(state)
	if err != nil {
		t.Fatalf("BuildRuleset: %v", err)
	}

	tableInet := &nftables.Table{Family: nftables.TableFamilyINet, Name: InetTableName}
	tableBridge := &nftables.Table{Family: nftables.TableFamilyBridge, Name: BridgeTableName}
	wgIface := state.effectiveWGInterface()

	chains := []struct {
		name  string
		table *nftables.Table
		specs []RuleSpec
	}{
		{"inet.input", tableInet, rs.InetInput},
		{"inet.forward", tableInet, rs.InetForward},
		{"inet.prerouting", tableInet, rs.InetPrerouting},
		{"inet.postrouting", tableInet, rs.InetPostrouting},
		{"bridge.prerouting", tableBridge, rs.L2Prerouting},
		{"bridge.forward", tableBridge, rs.L2Forward},
	}

	for _, tc := range chains {
		ch := &nftables.Chain{Name: tc.name, Table: tc.table}
		compiled, err := compileRules(tc.table, ch, tc.specs, wgIface)
		if err != nil {
			t.Fatalf("compileRules(%s): %v", tc.name, err)
		}
		if len(compiled) != len(tc.specs) {
			t.Fatalf("compileRules(%s) len = %d, want %d", tc.name, len(compiled), len(tc.specs))
		}
		for i, r := range compiled {
			if len(r.Exprs) == 0 {
				t.Fatalf("compileRules(%s)[%d] has empty expressions", tc.name, i)
			}
		}
	}
}
