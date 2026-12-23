package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

func (a *app) cmdNetwork(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage("usage: compute network <list|create|get|delete|endpoints>")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list", "ls":
		return a.cmdNetworkList(ctx, rest)
	case "create":
		return a.cmdNetworkCreate(ctx, rest)
	case "get", "inspect":
		return a.cmdNetworkGet(ctx, rest)
	case "delete", "rm":
		return a.cmdNetworkDelete(ctx, rest)
	case "endpoints", "ep":
		return a.cmdNetworkEndpoints(ctx, rest)
	default:
		return errUsage("unknown network subcommand: " + sub)
	}
}

func (a *app) cmdNetworkList(ctx context.Context, args []string) error {
	fs := a.newFlagSet("network list")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	list, err := c.ListNetworks(ctx)
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(list)
	}
	tw := a.newTabWriter()
	fmt.Fprintln(tw, "ID\tNAME\tMODE\tCIDR\tVNI\tPHASE\tIPS")
	for _, n := range list.Items {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%d\n",
			n.ID, n.Name, n.Spec.Mode, n.Spec.CIDR, n.Spec.VNI, n.Status.Phase, n.Status.AllocatedIPs)
	}
	return tw.Flush()
}

func (a *app) cmdNetworkCreate(ctx context.Context, args []string) error {
	fs := a.newFlagSet("network create")
	name := fs.String("name", "", "Network name")
	cidr := fs.String("cidr", "", "Subnet CIDR (e.g. 10.42.0.0/24)")
	gateway := fs.String("gateway", "", "Gateway IP")
	vni := fs.Uint("vni", 0, "Overlay VNI")
	mode := fs.String("mode", string(model.NetworkModeIsolated), "Mode (Isolated|Shared|Overlay)")
	dnsZone := fs.String("dns-zone", "", "Scoped DNS zone")
	mtu := fs.Int("mtu", 0, "MTU")
	allowInternet := fs.Bool("allow-internet", true, "Allow internet egress")
	allowLAN := fs.Bool("allow-lan", false, "Allow LAN egress")
	allowIMDS := fs.Bool("allow-imds", false, "Allow IMDS egress")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*name) == "" || strings.TrimSpace(*cidr) == "" {
		return errUsage("--name and --cidr are required")
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	netObj, err := c.CreateNetwork(ctx, api.CreateNetworkRequest{
		Name: strings.TrimSpace(*name),
		Spec: model.NetworkSpec{
			CIDR:    strings.TrimSpace(*cidr),
			Gateway: strings.TrimSpace(*gateway),
			VNI:     uint32(*vni),
			Mode:    model.NetworkMode(*mode),
			DNSZone: strings.TrimSpace(*dnsZone),
			MTU:     *mtu,
			EgressPolicy: model.EgressPolicy{
				AllowInternet: *allowInternet,
				AllowLAN:      *allowLAN,
				AllowIMDS:     *allowIMDS,
			},
		},
	})
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(netObj)
	}
	fmt.Fprintf(a.stdout, "%s\t%s\t%s\n", netObj.ID, netObj.Name, netObj.Spec.CIDR)
	return nil
}

func (a *app) cmdNetworkGet(ctx context.Context, args []string) error {
	id, rest, err := requireArg(args, "network-id")
	if err != nil {
		return err
	}
	fs := a.newFlagSet("network get")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	n, err := c.GetNetwork(ctx, id)
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(n)
	}
	tw := a.newTabWriter()
	fmt.Fprintf(tw, "ID\t%s\n", n.ID)
	fmt.Fprintf(tw, "NAME\t%s\n", n.Name)
	fmt.Fprintf(tw, "MODE\t%s\n", n.Spec.Mode)
	fmt.Fprintf(tw, "CIDR\t%s\n", n.Spec.CIDR)
	fmt.Fprintf(tw, "GATEWAY\t%s\n", n.Spec.Gateway)
	fmt.Fprintf(tw, "VNI\t%d\n", n.Spec.VNI)
	fmt.Fprintf(tw, "PHASE\t%s\n", n.Status.Phase)
	fmt.Fprintf(tw, "ALLOCATED_IPS\t%d\n", n.Status.AllocatedIPs)
	return tw.Flush()
}

func (a *app) cmdNetworkDelete(ctx context.Context, args []string) error {
	id, rest, err := requireArg(args, "network-id")
	if err != nil {
		return err
	}
	fs := a.newFlagSet("network delete")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	res, err := c.DeleteNetwork(ctx, id)
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(res)
	}
	fmt.Fprintf(a.stdout, "delete %s: ok=%t\n", id, res.OK)
	return nil
}

func (a *app) cmdNetworkEndpoints(ctx context.Context, args []string) error {
	id, rest, err := requireArg(args, "network-id")
	if err != nil {
		return err
	}
	fs := a.newFlagSet("network endpoints")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	list, err := c.ListNetworkEndpoints(ctx, id)
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(list)
	}
	tw := a.newTabWriter()
	fmt.Fprintln(tw, "ID\tSANDBOX\tNODE\tIP\tMAC\tPHASE")
	for _, ep := range list.Items {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			ep.ID, ep.Spec.SandboxID, ep.Spec.NodeID, ep.Spec.IP, ep.Spec.MAC, ep.Status.Phase)
	}
	return tw.Flush()
}
