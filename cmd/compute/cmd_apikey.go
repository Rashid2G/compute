package main

import (
	"context"
	"flag"
	"fmt"
	"strings"

	"github.com/Rashid2G/compute/pkg/api"
)

func (a *app) cmdAPIKey(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage("usage: compute api-key <list|create|delete>")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "-h", "--help", "help":
		fmt.Fprintln(a.stdout, "usage: compute api-key <list|create|delete>")
		return flag.ErrHelp
	case "list", "ls":
		fs := a.newFlagSet("api-key list")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		list, err := c.ListAPIKeys(ctx)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(list)
		}
		tw := a.newTabWriter()
		fmt.Fprintln(tw, "ID\tNAME\tSCOPES\tEXPIRES_AT")
		for _, k := range list.Items {
			exp := "-"
			if k.ExpiresAt != nil {
				exp = k.ExpiresAt.Format("2006-01-02T15:04:05Z")
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", k.ID, k.Name, strings.Join(k.Scopes, ","), exp)
		}
		return tw.Flush()
	case "create":
		fs := a.newFlagSet("api-key create")
		name := fs.String("name", "", "API key name")
		scopes := fs.String("scopes", "", "Comma-separated scopes")
		ttl := fs.Int("ttl", 0, "TTL in seconds (0 for no expiry)")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if strings.TrimSpace(*name) == "" {
			return errUsage("--name is required")
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		resp, err := c.CreateAPIKey(ctx, api.CreateAPIKeyRequest{
			Name:       strings.TrimSpace(*name),
			Scopes:     splitComma(*scopes),
			TTLSeconds: *ttl,
		})
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(resp)
		}
		fmt.Fprintf(a.stdout, "ID:     %s\nName:   %s\nSecret: %s\n", resp.APIKey.ID, resp.APIKey.Name, resp.Secret)
		return nil
	case "delete", "rm":
		id, r, err := requireArg(rest, "api-key-id")
		if err != nil {
			return err
		}
		fs := a.newFlagSet("api-key delete")
		if err := fs.Parse(r); err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		res, err := c.DeleteAPIKey(ctx, id)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		fmt.Fprintf(a.stdout, "delete %s: ok=%t\n", id, res.OK)
		return nil
	default:
		return errUsage("unknown api-key subcommand: " + sub)
	}
}

func (a *app) cmdCapabilities(ctx context.Context, args []string) error {
	fs := a.newFlagSet("capabilities")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	caps, err := c.Capabilities(ctx)
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(caps)
	}
	tw := a.newTabWriter()
	fmt.Fprintf(tw, "NODES\t%d/%d ready\n", caps.NodesReady, caps.NodesTotal)
	fmt.Fprintf(tw, "WIREGUARD\t%t\n", caps.SupportsWireGuard)
	fmt.Fprintf(tw, "OVERLAY\t%t\n", caps.SupportsOverlay)
	fmt.Fprintf(tw, "FEATURES\t%s\n", strings.Join(caps.Features, ","))
	for _, rt := range caps.Runtimes {
		fmt.Fprintf(tw, "RUNTIME\t%s (available=%t)\n", rt.Name, rt.Available)
	}
	return tw.Flush()
}
