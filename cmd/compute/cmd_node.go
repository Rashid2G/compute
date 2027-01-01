package main

import (
	"context"
	"flag"
	"fmt"
	"strings"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

func (a *app) cmdNode(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage("usage: compute node <list|get|cordon|uncordon|delete|token>")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "-h", "--help", "help":
		fmt.Fprintln(a.stdout, "usage: compute node <list|get|cordon|uncordon|delete|token>")
		return flag.ErrHelp
	case "list", "ls":
		return a.cmdNodeList(ctx, rest)
	case "get", "inspect":
		return a.cmdNodeGet(ctx, rest)
	case "cordon":
		return a.cmdNodeSetSchedulable(ctx, rest, true)
	case "uncordon":
		return a.cmdNodeSetSchedulable(ctx, rest, false)
	case "delete", "rm":
		return a.cmdNodeDelete(ctx, rest)
	case "token":
		return a.cmdNodeToken(ctx, rest)
	default:
		return errUsage("unknown node subcommand: " + sub)
	}
}

func (a *app) cmdNodeList(ctx context.Context, args []string) error {
	fs := a.newFlagSet("node list")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	list, err := c.ListNodes(ctx)
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(list)
	}
	tw := a.newTabWriter()
	fmt.Fprintln(tw, "ID\tNAME\tPHASE\tPOOL\tUNSCHED\tALLOCATED\tALLOCATABLE")
	for _, n := range list.Items {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%t\t%dm/%dMB\t%dm/%dMB\n",
			n.ID, n.Name, n.Status.Phase, n.Spec.PoolID, n.Spec.Unschedulable,
			n.Status.Allocated.MilliVCPU, n.Status.Allocated.MemoryMB,
			n.Status.Allocatable.MilliVCPU, n.Status.Allocatable.MemoryMB)
	}
	return tw.Flush()
}

func (a *app) cmdNodeGet(ctx context.Context, args []string) error {
	id, rest, err := requireArg(args, "node-id")
	if err != nil {
		return err
	}
	fs := a.newFlagSet("node get")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	n, err := c.GetNode(ctx, id)
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(n)
	}
	tw := a.newTabWriter()
	fmt.Fprintf(tw, "ID\t%s\n", n.ID)
	fmt.Fprintf(tw, "NAME\t%s\n", n.Name)
	fmt.Fprintf(tw, "PHASE\t%s\n", n.Status.Phase)
	fmt.Fprintf(tw, "POOL\t%s\n", n.Spec.PoolID)
	fmt.Fprintf(tw, "UNSCHEDULABLE\t%t\n", n.Spec.Unschedulable)
	fmt.Fprintf(tw, "OS/ARCH\t%s/%s\n", n.Status.OS, n.Status.Arch)
	fmt.Fprintf(tw, "ALLOCATED\t%dm vCPU, %dMB RAM, %dMB Disk\n",
		n.Status.Allocated.MilliVCPU, n.Status.Allocated.MemoryMB, n.Status.Allocated.DiskMB)
	fmt.Fprintf(tw, "ALLOCATABLE\t%dm vCPU, %dMB RAM, %dMB Disk\n",
		n.Status.Allocatable.MilliVCPU, n.Status.Allocatable.MemoryMB, n.Status.Allocatable.DiskMB)
	return tw.Flush()
}

func (a *app) cmdNodeSetSchedulable(ctx context.Context, args []string, unsched bool) error {
	verb := "uncordon"
	if unsched {
		verb = "cordon"
	}
	id, rest, err := requireArg(args, "node-id")
	if err != nil {
		return err
	}
	fs := a.newFlagSet("node " + verb)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	existing, err := c.GetNode(ctx, id)
	if err != nil {
		return err
	}
	spec := existing.Spec
	spec.Unschedulable = unsched
	rv := existing.ResourceVersion
	updated, err := c.UpdateNode(ctx, id, api.UpdateNodeRequest{
		Spec:            &spec,
		ResourceVersion: &rv,
	})
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(updated)
	}
	fmt.Fprintf(a.stdout, "%s %s: unschedulable=%t\n", verb, updated.ID, updated.Spec.Unschedulable)
	return nil
}

func (a *app) cmdNodeDelete(ctx context.Context, args []string) error {
	fs := a.newFlagSet("node delete")
	force := fs.Bool("force", false, "Force delete node even if sandboxes are bound")
	var id string
	parseArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		id = args[0]
		parseArgs = args[1:]
	}
	if err := fs.Parse(parseArgs); err != nil {
		return err
	}
	if id == "" {
		var err error
		id, _, err = requireArg(fs.Args(), "node-id")
		if err != nil {
			return err
		}
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	res, err := c.DeleteNodeWithForce(ctx, id, *force)
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(res)
	}
	fmt.Fprintf(a.stdout, "delete %s: ok=%t\n", id, res.OK)
	return nil
}

func (a *app) cmdNodeToken(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage("usage: compute node token <create|list|delete>")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "-h", "--help", "help":
		fmt.Fprintln(a.stdout, "usage: compute node token <create|list|delete>")
		return flag.ErrHelp
	case "create":
		fs := a.newFlagSet("node token create")
		name := fs.String("name", "", "Token name")
		pool := fs.String("pool", "", "Pool ID")
		singleUse := fs.Bool("single-use", false, "Allow only one node enrollment")
		ttl := fs.Int("ttl", 3600, "TTL in seconds")
		var labels stringSliceFlag
		fs.Var(&labels, "label", "Node label key=value (repeatable)")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if *name == "" {
			return errUsage("--name is required")
		}
		lm, err := parseKeyValuePairs(labels)
		if err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		resp, err := c.CreateNodeToken(ctx, api.CreateNodeTokenRequest{
			Name:       *name,
			PoolID:     *pool,
			NodeLabels: lm,
			SingleUse:  *singleUse,
			TTLSeconds: *ttl,
		})
		if err != nil {
			return err
		}
		joinBase := advertiseURLForJoin(c.BaseURL(), detectPrimaryIPv4)
		freshJoinCmd, cliJoinCmd := formatWorkerJoinCommands(joinBase, resp.Secret)
		if a.jsonOut {
			return a.printJSON(map[string]any{
				"token":           resp.Token,
				"secret":          resp.Secret,
				"install_command": freshJoinCmd,
				"join_command":    cliJoinCmd,
			})
		}
		printNodeTokenCommands(a.stdout, resp.Token.ID, resp.Secret, freshJoinCmd, cliJoinCmd)
		return nil
	case "list", "ls":
		fs := a.newFlagSet("node token list")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		list, err := c.ListNodeTokens(ctx)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(list)
		}
		tw := a.newTabWriter()
		fmt.Fprintln(tw, "ID\tNAME\tPOOL\tSINGLE_USE\tUSED_BY\tEXPIRES_AT")
		for _, tok := range list.Items {
			used := tok.UsedByNodeID
			if used == "" {
				used = "-"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%t\t%s\t%s\n",
				tok.ID, tok.Name, tok.PoolID, tok.SingleUse, used, tok.ExpiresAt.Format("2006-01-02T15:04:05Z"))
		}
		return tw.Flush()
	case "delete", "rm":
		id, r, err := requireArg(rest, "token-id")
		if err != nil {
			return err
		}
		fs := a.newFlagSet("node token delete")
		if err := fs.Parse(r); err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		res, err := c.DeleteNodeToken(ctx, id)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		fmt.Fprintf(a.stdout, "delete %s: ok=%t\n", id, res.OK)
		return nil
	default:
		return errUsage("unknown node token subcommand: " + sub)
	}
}

// Keep reference to model package clear if needed in future expansions.
var _ = model.KindNode
