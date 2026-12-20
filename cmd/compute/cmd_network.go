package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/Rashid2G/compute/internal/db"
)

func handleNetworkCommand(ctx context.Context, client *DaemonClient, args []string) {
	args, found, jsonVal := extractLeadingJSONFlag(args)
	if found {
		globalJSON = jsonVal
	}
	if printHelpIfRequested("network", args) {
		return
	}
	if len(args) == 0 {
		args = []string{"status"}
	}
	switch args[0] {
	case "create":
		fs := flag.NewFlagSet("network create", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		cidr := fs.String("cidr", "", "Subnet CIDR (e.g. 10.200.1.0/24)")
		egress := fs.String("egress", "nat", "Egress mode: nat or none")
		noDNS := fs.Bool("no-dns", false, "Disable internal DNS resolution on this network")
		asJSON := fs.Bool("json", false, "Output created network as JSON")
		reordered := reorderFlagsFirst(args[1:], map[string]bool{
			"cidr":   true,
			"egress": true,
		})
		if err := fs.Parse(reordered); err != nil {
			os.Exit(1)
		}
		if fs.NArg() < 1 {
			printCommandError("missing required network name.", "Usage: compute network create <name> [--cidr <cidr>] [--egress nat|none] [--no-dns] [--json]", "network")
		}
		name := strings.TrimSpace(fs.Arg(0))
		if name == "" {
			printCommandError("network name cannot be empty.", "Usage: compute network create <name> [--cidr <cidr>] [--egress nat|none] [--no-dns] [--json]", "network")
		}
		egressMode := strings.ToLower(strings.TrimSpace(*egress))
		if egressMode != "nat" && egressMode != "none" {
			printCommandError(fmt.Sprintf("invalid --egress %q (expected 'nat' or 'none').", *egress), "Usage: compute network create <name> [--cidr <cidr>] [--egress nat|none] [--no-dns] [--json]", "network")
		}
		dnsEnabled := !*noDNS
		req := CreateNetworkRequest{
			Name:       name,
			CIDR:       strings.TrimSpace(*cidr),
			EgressMode: egressMode,
			DNSEnabled: &dnsEnabled,
		}
		netRec, err := client.CreateNetwork(ctx, req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error creating network: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			data, _ := json.MarshalIndent(netRec, "", "  ")
			fmt.Println(string(data))
			return
		}
		dnsLabel := "disabled"
		if netRec.DNSEnabled {
			dnsLabel = "enabled"
		}
		fmt.Println("Network Created Successfully")
		fmt.Printf("  ID:       %s\n", netRec.ID)
		fmt.Printf("  Name:     %s\n", netRec.Name)
		fmt.Printf("  CIDR:     %s\n", netRec.CIDR)
		fmt.Printf("  Gateway:  %s\n", netRec.GatewayIP)
		fmt.Printf("  Egress:   %s\n", netRec.EgressMode)
		fmt.Printf("  DNS:      %s\n", dnsLabel)
		if netRec.VNI > 0 {
			fmt.Printf("  VNI:      %d\n", netRec.VNI)
		}

	case "status", "info", "show":
		info, err := client.GetNetworkInfo(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error fetching network status: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(false) {
			data, _ := json.MarshalIndent(info, "", "  ")
			fmt.Println(string(data))
			return
		}
		nat := "disabled"
		if info.NATEnabled {
			nat = "enabled"
		}
		fmt.Printf("Mode:             %s\n", info.Mode)
		fmt.Printf("Bridge Interface: %s\n", info.BridgeName)
		fmt.Printf("Bridge IP:        %s\n", info.BridgeIP)
		fmt.Printf("Subnet:           %s\n", info.SubnetCIDR)
		fmt.Printf("Gateway:          %s\n", info.GatewayIP)
		fmt.Printf("Netmask:          %s\n", info.Netmask)
		fmt.Printf("NAT Masquerading: %s\n", nat)
		fmt.Printf("Bridge Active:    %t\n", info.BridgeActive)
		fmt.Printf("Allocated IPs:    %d\n", info.AllocatedIPs)
		if len(info.ActiveTAPs) > 0 {
			fmt.Printf("Active TAPs:      %s\n", strings.Join(info.ActiveTAPs, ", "))
		}

	case "list", "ls":
		fs := flag.NewFlagSet("network list", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output networks as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		nets, err := client.ListNetworks(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error listing networks: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			if nets == nil {
				nets = []*NetworkRecord{}
			}
			data, _ := json.MarshalIndent(nets, "", "  ")
			fmt.Println(string(data))
			return
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "ID\tNAME\tCIDR\tGATEWAY\tEGRESS\tDNS\tATTACHED")
		for _, n := range nets {
			gw := n.GatewayIP
			if gw == "" {
				gw = "-"
			}
			egress := n.EgressMode
			if egress == "" {
				egress = "-"
			}
			dnsLabel := "disabled"
			if n.DNSEnabled {
				dnsLabel = "enabled"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%d\n", n.ID, n.Name, n.CIDR, gw, egress, dnsLabel, n.AllocationsCount)
		}
		_ = w.Flush()

	case "inspect":
		fs := flag.NewFlagSet("network inspect", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output network details as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		if fs.NArg() < 1 {
			printCommandError("missing required network or sandbox identifier.", "Usage: compute network inspect <name|id> [--json]", "network")
		}
		target := fs.Arg(0)
		detail, err := client.GetNetwork(ctx, target)
		if err == nil {
			if shouldJSON(*asJSON) {
				data, _ := json.MarshalIndent(detail, "", "  ")
				fmt.Println(string(data))
				return
			}
			dnsLabel := "disabled"
			if detail.DNSEnabled {
				dnsLabel = "enabled"
			}
			egress := detail.EgressMode
			if egress == "" {
				egress = "-"
			}
			gw := detail.GatewayIP
			if gw == "" {
				gw = "-"
			}
			fmt.Printf("Network:    %s (%s)\n", detail.Name, detail.ID)
			fmt.Printf("CIDR:       %s\n", detail.CIDR)
			fmt.Printf("Gateway:    %s\n", gw)
			fmt.Printf("Egress:     %s\n", egress)
			fmt.Printf("DNS:        %s\n", dnsLabel)
			if detail.VNI > 0 {
				fmt.Printf("VNI:        %d\n", detail.VNI)
			}
			if len(detail.Allocations) > 0 {
				fmt.Println("Attached Sandboxes:")
				w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
				fmt.Fprintln(w, "  VM ID\tNAME\tIP\tMAC\tDNS NAME\tSTATUS")
				for _, a := range detail.Allocations {
					vmName := a.VMName
					if vmName == "" {
						vmName = "-"
					}
					ip := a.IP
					if ip == "" {
						ip = "-"
					}
					mac := a.MAC
					if mac == "" {
						mac = "-"
					}
					dnsName := a.DNSName
					if dnsName == "" {
						dnsName = "-"
					}
					status := a.Status
					if status == "" {
						status = "-"
					}
					fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\t%s\n", a.VMID, vmName, ip, mac, dnsName, status)
				}
				_ = w.Flush()
			} else if detail.AllocationsCount > 0 {
				fmt.Printf("Attached:   %d\n", detail.AllocationsCount)
			} else {
				fmt.Println("Attached Sandboxes: none")
			}
			if len(detail.DNSNames) > 0 {
				fmt.Printf("DNS Names:  %s\n", strings.Join(detail.DNSNames, ", "))
			}
			return
		}
		if !isNotFoundError(err) {
			fmt.Fprintf(os.Stderr, "Error inspecting network: %v\n", err)
			os.Exit(1)
		}

		res, legacyErr := client.InspectNetwork(ctx, target)
		if legacyErr != nil {
			fmt.Fprintf(os.Stderr, "Error inspecting network: %v\n", legacyErr)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "Note: named network %q not found; falling back to legacy VM network inspect (deprecated; use 'compute sandbox info %s').\n", target, target)
		if shouldJSON(*asJSON) {
			data, _ := json.MarshalIndent(res, "", "  ")
			fmt.Println(string(data))
			return
		}
		reach := "Unreachable"
		if res.Reachable {
			reach = "Reachable"
		}
		fmt.Printf("VM:             %s (%s)\n", res.VMName, res.VMID)
		fmt.Printf("Status:         %s\n", res.Status)
		fmt.Printf("IPv4 Address:  %s\n", res.IPAddress)
		fmt.Printf("Public IP:      %s\n", res.PublicIP)
		fmt.Printf("MAC Address:    %s\n", res.MACAddress)
		fmt.Printf("TAP Device:     %s\n", res.TAPDevice)
		fmt.Printf("Bridge:         %s\n", res.BridgeName)
		fmt.Printf("Gateway:        %s\n", res.Gateway)
		fmt.Printf("Connectivity:   %s\n", reach)
		if res.Connectivity != "" {
			fmt.Printf("Details:        %s\n", res.Connectivity)
		}

	case "delete", "rm":
		fs := flag.NewFlagSet("network delete", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		force := fs.Bool("force", false, "Force delete network even if sandboxes are attached")
		asJSON := fs.Bool("json", false, "Output deletion result as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		if fs.NArg() < 1 {
			printCommandError("missing required network name or id.", "Usage: compute network delete <name|id> [--force] [--json]", "network")
		}
		target := fs.Arg(0)
		if err := client.DeleteNetwork(ctx, target, *force); err != nil {
			fmt.Fprintf(os.Stderr, "Error deleting network: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			data, _ := json.MarshalIndent(map[string]interface{}{
				"status":  "deleted",
				"network": target,
				"force":   *force,
			}, "", "  ")
			fmt.Println(string(data))
			return
		}
		fmt.Printf("Network Deleted: %s\n", target)

	case "allocations":
		fs := flag.NewFlagSet("network allocations", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output allocations as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		if fs.NArg() >= 1 {
			target := fs.Arg(0)
			allocs, err := client.ListNetworkAllocationsByNetwork(ctx, target)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error listing network allocations: %v\n", err)
				os.Exit(1)
			}
			if shouldJSON(*asJSON) {
				if allocs == nil {
					allocs = []*NetworkAllocation{}
				}
				data, _ := json.MarshalIndent(allocs, "", "  ")
				fmt.Println(string(data))
				return
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "VM ID\tNAME\tIP\tMAC\tDNS NAME\tNODE\tSTATUS")
			for _, a := range allocs {
				vmName := a.VMName
				if vmName == "" {
					vmName = "-"
				}
				ip := a.IP
				if ip == "" {
					ip = "-"
				}
				mac := a.MAC
				if mac == "" {
					mac = "-"
				}
				dnsName := a.DNSName
				if dnsName == "" {
					dnsName = "-"
				}
				nodeID := a.NodeID
				if nodeID == "" {
					nodeID = "-"
				}
				status := a.Status
				if status == "" {
					status = "-"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", a.VMID, vmName, ip, mac, dnsName, nodeID, status)
			}
			_ = w.Flush()
			return
		}
		allocs, err := client.GetNetworkAllocations(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error listing network allocations: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			if allocs == nil {
				allocs = []*db.NetworkAllocation{}
			}
			data, _ := json.MarshalIndent(allocs, "", "  ")
			fmt.Println(string(data))
			return
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "VM ID\tNAME\tSTATUS\tIP ADDRESS\tPUBLIC IP\tMAC\tTAP")
		for _, a := range allocs {
			pub := a.PublicIP
			if pub == "" {
				pub = "-"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", a.VMID, a.VMName, a.Status, a.IPAddress, pub, a.MACAddress, a.TAPDevice)
		}
		_ = w.Flush()

	case "prune":
		pruned, err := client.PruneNetwork(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error pruning network: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(false) {
			if pruned == nil {
				pruned = []string{}
			}
			data, _ := json.MarshalIndent(map[string]interface{}{
				"pruned_taps": pruned,
			}, "", "  ")
			fmt.Println(string(data))
			return
		}
		if len(pruned) == 0 {
			fmt.Println("Network is clean; no orphaned TAP devices or stale allocations found.")
		} else {
			for _, item := range pruned {
				fmt.Printf("Pruned: %s\n", item)
			}
			fmt.Printf("Network is clean; pruned %d orphaned item(s).\n", len(pruned))
		}

	case "config":
		fs := flag.NewFlagSet("network config", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output network config as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		cfg, err := client.GetNetworkConfig(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error fetching network config: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			data, _ := json.MarshalIndent(cfg, "", "  ")
			fmt.Println(string(data))
			return
		}
		fmt.Printf("Mode:             %s\n", cfg.Mode)
		fmt.Printf("Bridge Interface: %s\n", cfg.BridgeName)
		fmt.Printf("Bridge IP:        %s\n", cfg.BridgeIP)
		fmt.Printf("Subnet:           %s\n", cfg.SubnetCIDR)
		if cfg.GatewayIP != "" {
			fmt.Printf("Gateway:          %s\n", cfg.GatewayIP)
		}
		if cfg.PhysicalNIC != "" {
			fmt.Printf("Physical NIC:     %s\n", cfg.PhysicalNIC)
		}
		if cfg.BaseDomain != "" {
			fmt.Printf("Base Domain:      %s\n", cfg.BaseDomain)
		}

	case "port-forward":
		subArgs := args[1:]
		if len(subArgs) > 0 && (subArgs[0] == "list" || subArgs[0] == "ls") {
			subArgs = subArgs[1:]
		}
		fs := flag.NewFlagSet("network port-forward", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		vmID := fs.String("vm", "", "Filter port forwards by VM ID")
		asJSON := fs.Bool("json", false, "Output port forwards as JSON")
		if err := fs.Parse(reorderFlagsFirst(subArgs, map[string]bool{"vm": true})); err != nil {
			os.Exit(1)
		}
		pfs, err := client.ListPortForwards(ctx, *vmID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error listing port forwards: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			if pfs == nil {
				pfs = []*db.PortForward{}
			}
			data, _ := json.MarshalIndent(pfs, "", "  ")
			fmt.Println(string(data))
			return
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "ID\tVM\tGUEST PORT\tPUBLIC\tURL\tSTATUS")
		for _, pf := range pfs {
			vmLabel := pf.VMName
			if vmLabel == "" {
				vmLabel = pf.VMID
			}
			pubURL := pf.PublicURL
			if pubURL == "" {
				pubURL = "-"
			}
			fmt.Fprintf(w, "%s\t%s\t%d\t%t\t%s\t%s\n", pf.ID, vmLabel, pf.GuestPort, pf.Public, pubURL, pf.Status)
		}
		_ = w.Flush()

	default:
		printCommandError(fmt.Sprintf("unknown network command '%s'.", args[0]), "Usage: compute network create|list|inspect|delete|allocations|info|prune|config|port-forward", "network")
	}
}
