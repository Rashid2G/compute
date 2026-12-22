package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/coder/websocket"

	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/pkg/api"
)

// Node / Worker Command Implementation
type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	return strings.Join(*s, ",")
}

func (s *stringSliceFlag) Set(val string) error {
	*s = append(*s, val)
	return nil
}

func parseInviteDuration(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("duration cannot be empty")
	}
	if strings.HasSuffix(s, "d") || strings.HasSuffix(s, "D") {
		numStr := strings.TrimSpace(s[:len(s)-1])
		days, err := strconv.ParseFloat(numStr, 64)
		if err != nil || days <= 0 {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		return time.Duration(days * float64(24*time.Hour)), nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: %w", raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("duration %q must be positive", raw)
	}
	return d, nil
}

func parseInviteRuntimes(raw string) ([]string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "auto") {
		return nil, nil
	}
	parts := strings.Split(s, ",")
	var out []string
	seen := make(map[string]bool)
	for _, p := range parts {
		rt := strings.ToLower(strings.TrimSpace(p))
		if rt == "" {
			continue
		}
		if rt == "fc" {
			rt = "firecracker"
		}
		switch rt {
		case "auto", "firecracker", "qemu", "podman":
		default:
			return nil, fmt.Errorf("invalid runtime %q (expected auto, firecracker, qemu, or podman)", rt)
		}
		if !seen[rt] {
			seen[rt] = true
			out = append(out, rt)
		}
	}
	return out, nil
}

func shortRuntimeName(rt string) string {
	switch strings.ToLower(strings.TrimSpace(rt)) {
	case "firecracker", "fc":
		return "fc"
	case "qemu":
		return "qemu"
	case "podman":
		return "podman"
	default:
		return strings.ToLower(strings.TrimSpace(rt))
	}
}

func formatRuntimeList(runtimes []string) string {
	if len(runtimes) == 0 {
		return "auto"
	}
	return formatOrderedRuntimePills(runtimes)
}

func formatOrderedRuntimePills(runtimes []string) string {
	seen := make(map[string]bool)
	var extras []string
	for _, r := range runtimes {
		sr := shortRuntimeName(r)
		if sr == "" || seen[sr] {
			continue
		}
		seen[sr] = true
		if sr != "fc" && sr != "qemu" && sr != "podman" {
			extras = append(extras, sr)
		}
	}
	var ordered []string
	for _, canonical := range []string{"fc", "qemu", "podman"} {
		if seen[canonical] {
			ordered = append(ordered, canonical)
		}
	}
	sort.Strings(extras)
	ordered = append(ordered, extras...)
	if len(ordered) == 0 {
		return "-"
	}
	return strings.Join(ordered, ",")
}

func formatWorkerRuntimes(capabilitiesJSON string) string {
	rawStr := strings.TrimSpace(capabilitiesJSON)
	if rawStr == "" {
		return "-"
	}
	var caps struct {
		Runtimes    map[string]api.RuntimeCapability `json:"runtimes"`
		Firecracker *bool                            `json:"firecracker"`
		QEMU        *bool                            `json:"qemu"`
		Podman      *bool                            `json:"podman"`
	}
	if err := json.Unmarshal([]byte(rawStr), &caps); err != nil {
		return "-"
	}
	var available []string
	if caps.Runtimes != nil {
		for k, rc := range caps.Runtimes {
			if rc.Available {
				available = append(available, k)
			}
		}
	} else {
		if caps.Firecracker != nil && *caps.Firecracker {
			available = append(available, "firecracker")
		}
		if caps.QEMU != nil && *caps.QEMU {
			available = append(available, "qemu")
		}
		if caps.Podman != nil && *caps.Podman {
			available = append(available, "podman")
		}
	}
	if len(available) == 0 {
		return "-"
	}
	return formatOrderedRuntimePills(available)
}

func formatMiB(mb int) string {
	if mb <= 0 {
		return "-"
	}
	if mb >= 1024 && mb%1024 == 0 {
		return fmt.Sprintf("%dGi", mb/1024)
	}
	if mb >= 1024 {
		return fmt.Sprintf("%.1fGi", float64(mb)/1024.0)
	}
	return fmt.Sprintf("%dMi", mb)
}

type nodeJoinedEvent struct {
	InviteID         string          `json:"invite_id,omitempty"`
	ID               string          `json:"id,omitempty"`
	NodeID           string          `json:"node_id,omitempty"`
	Name             string          `json:"name,omitempty"`
	PoolID           string          `json:"pool_id,omitempty"`
	Pool             string          `json:"pool,omitempty"`
	Arch             string          `json:"arch,omitempty"`
	TotalVCPUs       int             `json:"total_vcpus,omitempty"`
	TotalMemMB       int             `json:"total_mem_mb,omitempty"`
	TotalDiskMB      int             `json:"total_disk_mb,omitempty"`
	CPU              int             `json:"cpu,omitempty"`
	MemMB            int             `json:"mem_mb,omitempty"`
	DiskMB           int             `json:"disk_mb,omitempty"`
	CapabilitiesJSON string          `json:"capabilities_json,omitempty"`
	Capabilities     json.RawMessage `json:"capabilities,omitempty"`
	Runtimes         json.RawMessage `json:"runtimes,omitempty"`
}

func (e *nodeJoinedEvent) effectiveID() string {
	if e.ID != "" {
		return e.ID
	}
	return e.NodeID
}

func (e *nodeJoinedEvent) effectivePool() string {
	if e.PoolID != "" {
		return e.PoolID
	}
	return e.Pool
}

func (e *nodeJoinedEvent) effectiveCPU() int {
	if e.TotalVCPUs > 0 {
		return e.TotalVCPUs
	}
	return e.CPU
}

func (e *nodeJoinedEvent) effectiveMemMB() int {
	if e.TotalMemMB > 0 {
		return e.TotalMemMB
	}
	return e.MemMB
}

func (e *nodeJoinedEvent) effectiveDiskMB() int {
	if e.TotalDiskMB > 0 {
		return e.TotalDiskMB
	}
	return e.DiskMB
}

func (e *nodeJoinedEvent) detectedRuntimes() string {
	if strings.TrimSpace(e.CapabilitiesJSON) != "" {
		if got := formatWorkerRuntimes(e.CapabilitiesJSON); got != "-" {
			return got
		}
	}
	if len(e.Capabilities) > 0 && string(e.Capabilities) != "null" {
		if got := formatWorkerRuntimes(string(e.Capabilities)); got != "-" {
			return got
		}
	}
	if len(e.Runtimes) > 0 && string(e.Runtimes) != "null" {
		var list []string
		if err := json.Unmarshal(e.Runtimes, &list); err == nil && len(list) > 0 {
			return formatOrderedRuntimePills(list)
		}
		var capMap map[string]api.RuntimeCapability
		if err := json.Unmarshal(e.Runtimes, &capMap); err == nil && len(capMap) > 0 {
			var avail []string
			for k, rc := range capMap {
				if rc.Available {
					avail = append(avail, k)
				}
			}
			return formatOrderedRuntimePills(avail)
		}
	}
	return "-"
}

func parseNodeJoinedEvent(raw []byte) (*nodeJoinedEvent, bool) {
	var env struct {
		Type  string          `json:"type"`
		T     string          `json:"t"`
		Topic string          `json:"topic"`
		Data  json.RawMessage `json:"data"`
		Node  json.RawMessage `json:"node"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, false
	}
	isNodeJoined := env.Type == "node.joined" || (env.T == "evt" && env.Topic == "node.joined")
	if !isNodeJoined {
		return nil, false
	}
	payload := raw
	if len(env.Data) > 0 && string(env.Data) != "null" {
		payload = env.Data
	} else if len(env.Node) > 0 && string(env.Node) != "null" {
		payload = env.Node
	}
	var ev nodeJoinedEvent
	if err := json.Unmarshal(payload, &ev); err != nil {
		return nil, false
	}
	// Preserve top-level invite_id, hardware specs, and runtime/capability fields when node/data is nested.
	if string(payload) != string(raw) {
		var top struct {
			InviteID         string          `json:"invite_id,omitempty"`
			TotalVCPUs       int             `json:"total_vcpus,omitempty"`
			TotalMemMB       int             `json:"total_mem_mb,omitempty"`
			TotalDiskMB      int             `json:"total_disk_mb,omitempty"`
			CPU              int             `json:"cpu,omitempty"`
			MemMB            int             `json:"mem_mb,omitempty"`
			DiskMB           int             `json:"disk_mb,omitempty"`
			CapabilitiesJSON string          `json:"capabilities_json,omitempty"`
			Capabilities     json.RawMessage `json:"capabilities,omitempty"`
			Runtimes         json.RawMessage `json:"runtimes,omitempty"`
		}
		if json.Unmarshal(raw, &top) == nil {
			if ev.InviteID == "" {
				ev.InviteID = top.InviteID
			}
			if ev.TotalVCPUs == 0 {
				ev.TotalVCPUs = top.TotalVCPUs
			}
			if ev.TotalMemMB == 0 {
				ev.TotalMemMB = top.TotalMemMB
			}
			if ev.TotalDiskMB == 0 {
				ev.TotalDiskMB = top.TotalDiskMB
			}
			if ev.CPU == 0 {
				ev.CPU = top.CPU
			}
			if ev.MemMB == 0 {
				ev.MemMB = top.MemMB
			}
			if ev.DiskMB == 0 {
				ev.DiskMB = top.DiskMB
			}
			if ev.CapabilitiesJSON == "" {
				ev.CapabilitiesJSON = top.CapabilitiesJSON
			}
			if len(ev.Capabilities) == 0 || string(ev.Capabilities) == "null" {
				ev.Capabilities = top.Capabilities
			}
			if len(ev.Runtimes) == 0 || string(ev.Runtimes) == "null" {
				ev.Runtimes = top.Runtimes
			}
		}
	}
	return &ev, true
}

func nodeJoinedMatchesInvite(ev *nodeJoinedEvent, inviteID, inviteName, invitePool string) bool {
	if ev == nil {
		return false
	}
	if inviteID != "" && ev.InviteID != "" {
		return ev.InviteID == inviteID
	}
	if inviteName != "" {
		return strings.EqualFold(ev.Name, inviteName) || ev.effectiveID() == inviteName
	}
	evPool := ev.effectivePool()
	if invitePool != "" && evPool != "" {
		return evPool == invitePool
	}
	return true
}

func waitForNodeJoined(ctx context.Context, client *DaemonClient, inv *NodeInviteRecord, inviteName, invitePool string) (*nodeJoinedEvent, error) {
	conn, err := client.DialEventsWS(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to events WebSocket: %w", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return nil, fmt.Errorf("waiting for node.joined failed: %w", err)
		}
		ev, ok := parseNodeJoinedEvent(data)
		if !ok {
			continue
		}
		if nodeJoinedMatchesInvite(ev, inv.ID, inviteName, invitePool) {
			return ev, nil
		}
	}
}

func handleNodeInviteCommand(ctx context.Context, client *DaemonClient, args []string) {
	fs := flag.NewFlagSet("node invite", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	name := fs.String("name", "", "Pin invite to a specific node name")
	pool := fs.String("pool", "default", "Target worker pool ID")
	runtimes := fs.String("runtimes", "auto", "Allowed runtimes: auto or comma-separated (firecracker,qemu,podman)")
	autoProvision := fs.Bool("auto-provision", false, "Automatically install missing desired runtimes when the node enrolls")
	var labels stringSliceFlag
	fs.Var(&labels, "label", "Node label in key=value format (repeatable)")
	reusable := fs.Bool("reusable", false, "Allow multiple nodes to join with this invite")
	maxUses := fs.Int("max-uses", 0, "Maximum number of joins allowed")
	expires := fs.String("expires", "1h", "Invite expiration duration (e.g. 15m, 1h, 24h, 7d)")
	workerHome := fs.String("home", "", "Unified worker home directory on the target host (default /opt/compute-worker)")
	controlPlane := fs.String("control-plane", "", "Override the control-plane URL embedded in the join command (e.g. http://192.168.1.10:18080)")
	useTailscale := fs.Bool("tailscale", false, "Use the host's Tailscale domain (when served) or Tailscale IP as the control-plane URL")
	enableTailscaleServe := fs.Bool("tailscale-serve", false, "Enable Tailscale Serve on the control plane before creating the invite")
	tailscalePort := fs.Int("tailscale-port", 0, "HTTPS port for --tailscale-serve (default 443)")
	wait := fs.Bool("wait", false, "Wait on /api/v1/ws until the node connects")
	waitTimeout := fs.String("wait-timeout", "5m", "Timeout for --wait (e.g. 5m, 10m)")
	asJSON := fs.Bool("json", false, "Output result as JSON")

	reordered := reorderFlagsFirst(args, map[string]bool{
		"name":           true,
		"pool":           true,
		"runtimes":       true,
		"label":          true,
		"max-uses":       true,
		"expires":        true,
		"home":           true,
		"control-plane":  true,
		"tailscale-port": true,
		"wait-timeout":   true,
	})
	if err := fs.Parse(reordered); err != nil {
		os.Exit(1)
	}

	expDur, err := parseInviteDuration(*expires)
	if err != nil {
		printCommandError(fmt.Sprintf("invalid --expires: %v", err), "Usage: compute node invite [--name <name>] [--pool <pool>] [--runtimes auto|firecracker,qemu,podman] [--label k=v] [--reusable] [--max-uses N] [--expires 1h] [--wait] [--wait-timeout 5m] [--json]", "node")
	}
	waitDur, err := parseInviteDuration(*waitTimeout)
	if err != nil {
		printCommandError(fmt.Sprintf("invalid --wait-timeout: %v", err), "Usage: compute node invite [--wait] [--wait-timeout 5m]", "node")
	}
	parsedRuntimes, err := parseInviteRuntimes(*runtimes)
	if err != nil {
		printCommandError(err.Error(), "Usage: compute node invite [--runtimes auto|firecracker,qemu,podman]", "node")
	}
	if *maxUses < 0 {
		printCommandError("--max-uses cannot be negative.", "Usage: compute node invite [--max-uses N]", "node")
	}

	var labelMap map[string]string
	if len(labels) > 0 {
		labelMap = make(map[string]string, len(labels))
		for _, item := range labels {
			k, v, ok := strings.Cut(item, "=")
			k = strings.TrimSpace(k)
			if !ok || k == "" {
				printCommandError(fmt.Sprintf("invalid --label %q (expected key=value).", item), "Usage: compute node invite [--label k=v]", "node")
			}
			labelMap[k] = strings.TrimSpace(v)
		}
	}

	resolvedControlPlane := strings.TrimSpace(*controlPlane)
	if *enableTailscaleServe {
		tsResp, err := client.SetTailscaleServe(ctx, true, *tailscalePort)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error enabling Tailscale Serve: %v\n", err)
			os.Exit(1)
		}
		if resolvedControlPlane == "" && tsResp.ServeURL != "" {
			resolvedControlPlane = tsResp.ServeURL
		}
	} else if *useTailscale && resolvedControlPlane == "" {
		reach, err := client.GetNodeReachability(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error inspecting Tailscale reachability: %v\n", err)
			os.Exit(1)
		}
		if reach.Tailscale != nil && reach.Tailscale.ServeActive && reach.Tailscale.ServeURL != "" {
			resolvedControlPlane = reach.Tailscale.ServeURL
		} else if reach.Tailscale != nil && reach.Tailscale.TailscaleIP != "" {
			for _, cand := range reach.CandidateURLs {
				if strings.Contains(cand, reach.Tailscale.TailscaleIP) {
					resolvedControlPlane = cand
					break
				}
			}
			if resolvedControlPlane == "" {
				resolvedControlPlane = fmt.Sprintf("http://%s:18080", reach.Tailscale.TailscaleIP)
			}
		} else {
			fmt.Fprintf(os.Stderr, "Error: Tailscale is not active on the control plane. Run `compute node tailscale serve on` or pass --tailscale-serve.\n")
			os.Exit(1)
		}
	}

	req := CreateNodeInviteRequest{
		Name:             strings.TrimSpace(*name),
		PoolID:           strings.TrimSpace(*pool),
		Labels:           labelMap,
		Runtimes:         parsedRuntimes,
		AutoProvision:    *autoProvision,
		Reusable:         *reusable,
		MaxUses:          *maxUses,
		ExpiresInSeconds: int64(expDur / time.Second),
		ControlPlaneURL:  resolvedControlPlane,
		WorkerHome:       strings.TrimSpace(*workerHome),
	}

	inv, err := client.CreateNodeInvite(ctx, req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating node invite: %v\n", err)
		os.Exit(1)
	}

	wantJSON := shouldJSON(*asJSON)
	if wantJSON && !*wait {
		data, _ := json.MarshalIndent(inv, "", "  ")
		fmt.Println(string(data))
		return
	}

	if !wantJSON {
		effectivePool := inv.PoolID
		if effectivePool == "" {
			effectivePool = req.PoolID
		}
		fmt.Println("Node Invite Created:")
		fmt.Printf("  ID:       %s\n", inv.ID)
		if inv.Name != "" {
			fmt.Printf("  Name:     %s\n", inv.Name)
		} else if req.Name != "" {
			fmt.Printf("  Name:     %s\n", req.Name)
		}
		if effectivePool != "" {
			fmt.Printf("  Pool:     %s\n", effectivePool)
		}
		fmt.Printf("  Runtimes: %s\n", formatRuntimeList(inv.Runtimes))
		if !inv.ExpiresAt.IsZero() {
			fmt.Printf("  Expires:  %s\n", inv.ExpiresAt.UTC().Format(time.RFC3339))
		} else {
			fmt.Printf("  Expires:  in %s\n", *expires)
		}
		if inv.Reusable || inv.MaxUses > 0 {
			usesLimit := "unlimited"
			if inv.MaxUses > 0 {
				usesLimit = strconv.Itoa(inv.MaxUses)
			}
			fmt.Printf("  Reusable: %t (max uses: %s)\n", inv.Reusable, usesLimit)
		}
		if inv.Token != "" {
			fmt.Printf("  Token:    %s\n", inv.Token)
		}
		if inv.ControlPlaneURL != "" {
			fmt.Printf("  URL:      %s\n", inv.ControlPlaneURL)
		}
		if inv.ReachabilityWarning != "" {
			fmt.Println()
			fmt.Printf("WARNING: %s\n", inv.ReachabilityWarning)
			fmt.Println("  Hint: Re-run with --tailscale-serve, --tailscale, or --control-plane http://<LAN-IP>:18080")
		}
		installCmd := inv.InstallCommand
		if installCmd == "" && inv.Token != "" {
			nameFlag := ""
			if req.Name != "" {
				nameFlag = fmt.Sprintf(" --name %s", req.Name)
			}
			poolFlag := ""
			if effectivePool != "" {
				poolFlag = fmt.Sprintf(" --pool %s", effectivePool)
			}
			installCmd = fmt.Sprintf(`sudo COMPUTE_JOIN_TOKEN="%s" compute-worker join --control-plane %s%s%s --run`, inv.Token, client.BaseURL(), nameFlag, poolFlag)
		}
		if installCmd != "" {
			fmt.Println()
			fmt.Println("Run on the target node (connect-first into /opt/compute-worker):")
			fmt.Printf("  %s\n", installCmd)
		}
		if inv.UninstallCommand != "" {
			fmt.Println()
			fmt.Println("Rollback on the target node anytime:")
			fmt.Printf("  %s\n", inv.UninstallCommand)
		}
		if inv.DockerComposeCommand != "" {
			fmt.Println()
			fmt.Println("Alternative (Docker Compose):")
			fmt.Printf("  %s\n", inv.DockerComposeCommand)
		}
	}

	if !*wait {
		return
	}

	if wantJSON {
		fmt.Fprintln(os.Stderr, "Waiting for node to connect...")
	} else {
		fmt.Println()
		fmt.Println("Waiting for node to connect...")
	}

	waitCtx, waitCancel := context.WithTimeout(context.Background(), waitDur)
	defer waitCancel()

	inviteName := strings.TrimSpace(inv.Name)
	if inviteName == "" {
		inviteName = req.Name
	}
	invitePool := strings.TrimSpace(inv.PoolID)
	if invitePool == "" {
		invitePool = req.PoolID
	}

	joined, err := waitForNodeJoined(waitCtx, client, inv, inviteName, invitePool)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error waiting for node: %v\n", err)
		os.Exit(1)
	}

	if wantJSON {
		out := map[string]interface{}{
			"invite": inv,
			"node":   joined,
		}
		data, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(data))
		return
	}

	jPool := joined.effectivePool()
	if jPool == "" {
		jPool = "-"
	}
	jArch := joined.Arch
	if jArch == "" {
		jArch = "-"
	}
	fmt.Println("Node joined!")
	if id := joined.effectiveID(); id != "" {
		fmt.Printf("  ID:       %s\n", id)
	}
	fmt.Printf("  Name:     %s\n", joined.Name)
	fmt.Printf("  Pool:     %s\n", jPool)
	fmt.Printf("  Runtimes: %s\n", joined.detectedRuntimes())
	fmt.Printf("  CPU:      %d\n", joined.effectiveCPU())
	fmt.Printf("  MEM:      %s\n", formatMiB(joined.effectiveMemMB()))
	fmt.Printf("  DISK:     %s\n", formatMiB(joined.effectiveDiskMB()))
	fmt.Printf("  Arch:     %s\n", jArch)
}

func handleNodeInvitesCommand(ctx context.Context, client *DaemonClient, args []string) {
	action := "list"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action = args[0]
		rest = args[1:]
	}

	switch action {
	case "list", "ls":
		fs := flag.NewFlagSet("node invites list", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output invites as JSON")
		if err := fs.Parse(reorderFlagsFirst(rest, nil)); err != nil {
			os.Exit(1)
		}
		invites, err := client.ListNodeInvites(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error listing node invites: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			if invites == nil {
				invites = []*NodeInviteRecord{}
			}
			data, _ := json.MarshalIndent(invites, "", "  ")
			fmt.Println(string(data))
			return
		}
		if len(invites) == 0 {
			fmt.Println("No node invites found. Create one with: compute node invite")
			return
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
		fmt.Fprintln(w, "ID\tNAME\tPREFIX\tPOOL\tRUNTIMES\tUSES\tEXPIRES\tSTATUS")
		now := time.Now()
		for _, inv := range invites {
			name := inv.Name
			if name == "" {
				name = "-"
			}
			prefix := inv.TokenPrefix
			if prefix == "" {
				prefix = "-"
			}
			pool := inv.PoolID
			if pool == "" {
				pool = "-"
			}
			uses := fmt.Sprintf("%d/1", inv.UseCount)
			if inv.MaxUses > 0 {
				uses = fmt.Sprintf("%d/%d", inv.UseCount, inv.MaxUses)
			} else if inv.Reusable {
				uses = fmt.Sprintf("%d/unlimited", inv.UseCount)
			}
			expires := "-"
			if !inv.ExpiresAt.IsZero() {
				expires = inv.ExpiresAt.UTC().Format("2006-01-02 15:04:05")
			}
			status := "active"
			if inv.RevokedAt != nil && !inv.RevokedAt.IsZero() {
				status = "revoked"
			} else if !inv.ExpiresAt.IsZero() && inv.ExpiresAt.Before(now) {
				status = "expired"
			} else if inv.MaxUses > 0 && inv.UseCount >= inv.MaxUses {
				status = "exhausted"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				inv.ID, name, prefix, pool, formatRuntimeList(inv.Runtimes), uses, expires, status)
		}
		w.Flush()

	case "revoke":
		fs := flag.NewFlagSet("node invites revoke", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output result as JSON")
		if err := fs.Parse(reorderFlagsFirst(rest, nil)); err != nil {
			os.Exit(1)
		}
		if fs.NArg() < 1 {
			printCommandError("missing required invite ID.", "Usage: compute node invites revoke <id> [--json]", "node")
		}
		id := fs.Arg(0)
		if err := client.RevokeNodeInvite(ctx, id); err != nil {
			fmt.Fprintf(os.Stderr, "Error revoking invite: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			data, _ := json.MarshalIndent(map[string]string{
				"status": "revoked",
				"id":     id,
			}, "", "  ")
			fmt.Println(string(data))
			return
		}
		fmt.Printf("Invite %s revoked\n", id)

	default:
		printCommandError(fmt.Sprintf("unknown invites command '%s'.", action), "Usage: compute node invites [list|ls|revoke <id>] [--json]", "node")
	}
}

func handleNodeTailscaleCommand(ctx context.Context, client *DaemonClient, args []string) {
	action := "status"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action = strings.ToLower(strings.TrimSpace(args[0]))
		rest = args[1:]
		if action == "serve" && len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			action = strings.ToLower(strings.TrimSpace(rest[0]))
			rest = rest[1:]
		}
	}

	fs := flag.NewFlagSet("node tailscale", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	port := fs.Int("port", 0, "HTTPS port for Tailscale Serve (default 443)")
	asJSON := fs.Bool("json", false, "Output result as JSON")
	if err := fs.Parse(reorderFlagsFirst(rest, map[string]bool{"port": true})); err != nil {
		os.Exit(1)
	}

	var (
		st  *api.TailscaleStatusResponse
		err error
	)
	switch action {
	case "status":
		st, err = client.GetTailscaleStatus(ctx)
	case "on", "enable", "start":
		st, err = client.SetTailscaleServe(ctx, true, *port)
	case "off", "disable", "stop":
		st, err = client.SetTailscaleServe(ctx, false, *port)
	default:
		printCommandError(fmt.Sprintf("unknown tailscale action '%s'.", action), "Usage: compute node tailscale [status|serve on|serve off|on|off] [--port 443] [--json]", "node")
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	if shouldJSON(*asJSON) {
		data, _ := json.MarshalIndent(st, "", "  ")
		fmt.Println(string(data))
		return
	}

	fmt.Println("Tailscale Control-Plane Status:")
	fmt.Printf("  Installed:  %t\n", st.Available)
	fmt.Printf("  Running:    %t", st.Running)
	if st.BackendState != "" {
		fmt.Printf(" (%s)", st.BackendState)
	}
	fmt.Println()
	if st.DNSName != "" {
		fmt.Printf("  Domain:     %s\n", st.DNSName)
	}
	if st.TailscaleIP != "" {
		fmt.Printf("  IP:         %s\n", st.TailscaleIP)
	}
	if st.ServeActive {
		fmt.Printf("  Serve:      ACTIVE (%s -> %s)\n", st.ServeURL, st.ServeTarget)
	} else {
		fmt.Printf("  Serve:      INACTIVE (port %d -> %s)\n", st.ServePort, st.ServeTarget)
	}
	if st.ServeConflict != "" {
		fmt.Printf("  Conflict:   %s\n", st.ServeConflict)
	}
	if st.SecurityBlockReason != "" {
		fmt.Printf("  Security:   BLOCKED - %s\n", st.SecurityBlockReason)
	}
	if st.Error != "" {
		fmt.Printf("  Error:      %s\n", st.Error)
	}
}

func handleWorkerCommand(ctx context.Context, client *DaemonClient, args []string) {
	args, found, jsonVal := extractLeadingJSONFlag(args)
	if found {
		globalJSON = jsonVal
	}
	if printHelpIfRequested("node", args) {
		return
	}
	if len(args) == 0 {
		fmt.Printf("%s\n\n", commandHelp["node"])
		return
	}
	if args[0] == "list" || args[0] == "ls" {
		fs := flag.NewFlagSet("node list", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output nodes as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		workers, err := client.ListWorkers(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error listing nodes: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			if workers == nil {
				workers = []*db.WorkerNode{}
			}
			data, _ := json.MarshalIndent(workers, "", "  ")
			fmt.Println(string(data))
			return
		}
		if len(workers) == 0 {
			fmt.Println("No nodes connected. Invite a node with: compute node invite")
			return
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
		fmt.Fprintln(w, "ID\tNAME\tPOOL\tSTATUS\tRUNTIMES\tCPU\tMEM\tDISK\tARCH")
		for _, wrk := range workers {
			pool := wrk.PoolID
			if pool == "" {
				pool = "-"
			}
			arch := wrk.Arch
			if arch == "" {
				arch = "-"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n",
				wrk.ID, wrk.Name, pool, wrk.Status, formatWorkerRuntimes(wrk.CapabilitiesJSON),
				wrk.TotalVCPUs, formatMiB(wrk.TotalMemMB), formatMiB(wrk.TotalDiskMB), arch)
		}
		w.Flush()
		return
	}

	sub := args[0]
	switch sub {
	case "invite":
		handleNodeInviteCommand(ctx, client, args[1:])

	case "invites":
		handleNodeInvitesCommand(ctx, client, args[1:])

	case "tailscale":
		handleNodeTailscaleCommand(ctx, client, args[1:])

	case "ssh", "shell":
		handleWorkerShellCommand(ctx, client, args[1:])

	case "probe":
		handleWorkerProbeCommand(ctx, client, args[1:])

	case "setup", "provision":
		handleWorkerSetupCommand(ctx, client, args[1:])

	case "profile":
		handleWorkerProfileCommand(ctx, client, args[1:])

	case "converge":
		handleWorkerConvergeCommand(ctx, client, args[1:])

	case "rollback", "decommission":
		handleWorkerRollbackCommand(ctx, client, args[1:])

	case "revoke":
		fs := flag.NewFlagSet("node revoke", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		yes := fs.Bool("yes", false, "Skip interactive confirmation prompt")
		fs.BoolVar(yes, "y", false, "Shorthand for --yes")
		asJSON := fs.Bool("json", false, "Output result as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		_ = yes
		if fs.NArg() < 1 {
			printCommandError("missing required node ID or name.", "Usage: compute node revoke <id|name> [--yes|-y] [--json]", "node")
		}
		target := fs.Arg(0)
		if err := client.RevokeWorkerNode(ctx, target); err != nil {
			fmt.Fprintf(os.Stderr, "Error revoking node: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			data, _ := json.MarshalIndent(map[string]string{
				"status": "revoked",
				"id":     target,
			}, "", "  ")
			fmt.Println(string(data))
			return
		}
		fmt.Printf("Node %s revoked\n", target)

	case "token":
		if len(args) < 2 || args[1] != "create" {
			printCommandError("missing or invalid action for 'worker token'.", "Usage: compute worker token create [--pool <pool>]", "worker")
		}
		fmt.Fprintln(os.Stderr, "DEPRECATED: 'compute worker token create' is deprecated and will be removed in a future release. Use 'compute node invite --wait' instead.")
		tokenCmd := flag.NewFlagSet("worker token create", flag.ExitOnError)
		pool := tokenCmd.String("pool", "default", "Worker pool ID")
		name := tokenCmd.String("name", "", "Worker name to bind the token to (default: bind to the first worker that enrolls)")
		tokenCmd.Parse(args[2:])

		resp, err := client.CreateWorkerToken(ctx, api.WorkerTokenCreateRequest{
			Name:   *name,
			PoolID: *pool,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error creating worker token: %v\n", err)
			os.Exit(1)
		}

		fmt.Println("Worker Enrollment Token Generated:")
		fmt.Printf("  Token: %s\n", resp.Token)
		fmt.Println()
		nameFlag := ""
		dockerNameEnv := ""
		if *name != "" {
			nameFlag = fmt.Sprintf(" --name %s", *name)
			dockerNameEnv = fmt.Sprintf(" COMPUTE_WORKER_NAME=%s", *name)
		}
		fmt.Println("Run with Docker Compose on your worker host:")
		fmt.Printf("  COMPUTE_CONTROL_PLANE=%s COMPUTE_WORKER_TOKEN=%s%s COMPUTE_POOL_ID=%s docker compose -f docker-compose.worker.yml up -d\n", client.BaseURL(), resp.Token, dockerNameEnv, *pool)
		fmt.Println()
		fmt.Println("Or run with the compute-worker binary directly:")
		fmt.Printf("  sudo compute-worker run --control-plane %s --token %s%s --pool %s\n", client.BaseURL(), resp.Token, nameFlag, *pool)

	case "info":
		fs := flag.NewFlagSet("node info", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output result as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		if fs.NArg() < 1 {
			printCommandError("missing required worker ID.", "Usage: compute worker info <id> [--json]", "worker")
		}
		target := fs.Arg(0)
		wrk, err := client.GetWorker(ctx, target)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error getting worker: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			data, _ := json.MarshalIndent(wrk, "", "  ")
			fmt.Println(string(data))
			return
		}
		fmt.Printf("Worker Details: %s\n", wrk.ID)
		fmt.Printf("  Name:         %s\n", wrk.Name)
		fmt.Printf("  Pool:         %s\n", wrk.PoolID)
		fmt.Printf("  Status:       %s\n", wrk.Status)
		fmt.Printf("  Arch:         %s\n", wrk.Arch)
		fmt.Printf("  Capabilities: %s\n", wrk.CapabilitiesJSON)

	case "cordon":
		fs := flag.NewFlagSet("node cordon", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output result as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		if fs.NArg() < 1 {
			printCommandError("missing required worker ID.", "Usage: compute worker cordon <id> [--json]", "worker")
		}
		target := fs.Arg(0)
		if err := client.CordonWorker(ctx, target); err != nil {
			fmt.Fprintf(os.Stderr, "Error cordoning worker: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			data, _ := json.MarshalIndent(map[string]string{"status": "cordoned", "id": target}, "", "  ")
			fmt.Println(string(data))
			return
		}
		fmt.Printf("Worker %s cordoned\n", target)

	case "uncordon":
		fs := flag.NewFlagSet("node uncordon", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output result as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		if fs.NArg() < 1 {
			printCommandError("missing required worker ID.", "Usage: compute worker uncordon <id> [--json]", "worker")
		}
		target := fs.Arg(0)
		if err := client.UncordonWorker(ctx, target); err != nil {
			fmt.Fprintf(os.Stderr, "Error uncordoning worker: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			data, _ := json.MarshalIndent(map[string]string{"status": "ready", "id": target}, "", "  ")
			fmt.Println(string(data))
			return
		}
		fmt.Printf("Worker %s uncordoned\n", target)

	case "drain":
		fs := flag.NewFlagSet("node drain", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output result as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		if fs.NArg() < 1 {
			printCommandError("missing required worker ID.", "Usage: compute worker drain <id> [--json]", "worker")
		}
		target := fs.Arg(0)
		if err := client.DrainWorker(ctx, target); err != nil {
			fmt.Fprintf(os.Stderr, "Error draining worker: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			data, _ := json.MarshalIndent(map[string]string{"status": "draining", "id": target}, "", "  ")
			fmt.Println(string(data))
			return
		}
		fmt.Printf("Worker %s draining\n", target)

	case "migrate":
		handleWorkerMigrateCommand(ctx, client, args[1:])

	case "delete", "rm":
		fs := flag.NewFlagSet("node delete", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		yes := fs.Bool("yes", false, "Skip interactive confirmation prompt")
		fs.BoolVar(yes, "y", false, "Shorthand for --yes")
		asJSON := fs.Bool("json", false, "Output result as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		_ = yes
		if fs.NArg() < 1 {
			printCommandError("missing required worker ID.", "Usage: compute worker delete <id> [--yes|-y] [--json]", "worker")
		}
		target := fs.Arg(0)
		if err := client.DeleteWorker(ctx, target); err != nil {
			fmt.Fprintf(os.Stderr, "Error deleting worker: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			data, _ := json.MarshalIndent(map[string]string{"status": "deleted", "id": target}, "", "  ")
			fmt.Println(string(data))
			return
		}
		fmt.Printf("Worker %s removed\n", target)

	default:
		printCommandError(fmt.Sprintf("unknown worker command '%s'.", sub), "", "worker")
	}
}

func resolveWorkerID(ctx context.Context, client *DaemonClient, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	workers, err := client.ListWorkers(ctx)
	if err != nil {
		return ref
	}
	for _, w := range workers {
		if w.ID == ref || w.Name == ref {
			return w.ID
		}
	}
	return ref
}

func resolvePoolID(ctx context.Context, client *DaemonClient, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	pools, err := client.ListPools(ctx)
	if err != nil {
		return ref
	}
	for _, p := range pools {
		if p.ID == ref || p.Name == ref {
			return p.ID
		}
	}
	return ref
}

func handleWorkerMigrateCommand(ctx context.Context, client *DaemonClient, args []string) {
	fs := flag.NewFlagSet("worker migrate", flag.ExitOnError)
	targetWorker := fs.String("target-worker", "", "Destination worker node ID or name")
	targetPool := fs.String("target-pool", "", "Destination worker pool ID or name")
	cordon := fs.Bool("cordon", true, "Cordon the source worker before migrating sandboxes")
	_ = fs.Parse(reorderFlagsFirst(args, map[string]bool{
		"target-worker": true,
		"target-pool":   true,
	}))
	if fs.NArg() < 1 {
		printCommandError("missing required worker ID or name.", "Usage: compute worker migrate <id|name> [--target-worker <id|name>] [--target-pool <id|name>] [--cordon=true|false]", "worker")
	}

	workerID := resolveWorkerID(ctx, client, fs.Arg(0))
	migCtx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	resp, err := client.MigrateWorker(migCtx, workerID, api.MigrateWorkerRequest{
		TargetWorkerID: resolveWorkerID(ctx, client, *targetWorker),
		TargetPoolID:   resolvePoolID(ctx, client, *targetPool),
		CordonSource:   *cordon,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error migrating worker %s: %v\n", workerID, err)
		os.Exit(1)
	}
	fmt.Printf("Worker %s migration (cordoned=%v): migrated=%d failed=%d\n",
		resp.SourceWorkerID, *cordon, resp.SandboxesMigrated, resp.SandboxesFailed)
	if len(resp.MigratedVMIDs) > 0 {
		fmt.Printf("  Migrated sandboxes: %s\n", strings.Join(resp.MigratedVMIDs, ", "))
	}
	for _, errMsg := range resp.Errors {
		fmt.Fprintf(os.Stderr, "  Error: %s\n", errMsg)
	}
	if resp.SandboxesFailed > 0 {
		os.Exit(1)
	}
}

// Pool Command Implementation
func handlePoolCommand(ctx context.Context, client *DaemonClient, args []string) {
	args, found, jsonVal := extractLeadingJSONFlag(args)
	if found {
		globalJSON = jsonVal
	}
	if printHelpIfRequested("pool", args) {
		return
	}
	if len(args) == 0 {
		fmt.Printf("%s\n\n", commandHelp["pool"])
		return
	}
	if args[0] == "list" || args[0] == "ls" {
		fs := flag.NewFlagSet("pool list", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output pools as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		pools, err := client.ListPools(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error listing pools: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			if pools == nil {
				pools = []*db.WorkerPool{}
			}
			data, _ := json.MarshalIndent(pools, "", "  ")
			fmt.Println(string(data))
			return
		}
		if len(pools) == 0 {
			fmt.Println("No worker pools defined. Create one with: compute pool create <name>")
			return
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
		fmt.Fprintln(w, "ID\tNAME\tCREATED")
		for _, p := range pools {
			fmt.Fprintf(w, "%s\t%s\t%s\n", p.ID, p.Name, p.CreatedAt.Format("2006-01-02 15:04:05"))
		}
		w.Flush()
		return
	}

	sub := args[0]
	switch sub {
	case "create":
		fs := flag.NewFlagSet("pool create", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output result as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		if fs.NArg() < 1 {
			printCommandError("missing required pool name.", "Usage: compute pool create <name> [--json]", "pool")
		}
		pool, err := client.CreatePool(ctx, fs.Arg(0))
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error creating pool: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			data, _ := json.MarshalIndent(pool, "", "  ")
			fmt.Println(string(data))
			return
		}
		fmt.Printf("Pool created: ID=%s Name=%s\n", pool.ID, pool.Name)

	case "migrate":
		handlePoolMigrateCommand(ctx, client, args[1:])

	case "delete", "rm":
		fs := flag.NewFlagSet("pool delete", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output result as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		if fs.NArg() < 1 {
			printCommandError("missing required pool ID.", "Usage: compute pool delete <id> [--json]", "pool")
		}
		target := fs.Arg(0)
		if err := client.DeletePool(ctx, target); err != nil {
			fmt.Fprintf(os.Stderr, "Error deleting pool: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			data, _ := json.MarshalIndent(map[string]string{"status": "deleted", "id": target}, "", "  ")
			fmt.Println(string(data))
			return
		}
		fmt.Printf("Pool %s deleted\n", target)

	default:
		printCommandError(fmt.Sprintf("unknown pool command '%s'.", sub), "", "pool")
	}
}

func handlePoolMigrateCommand(ctx context.Context, client *DaemonClient, args []string) {
	fs := flag.NewFlagSet("pool migrate", flag.ExitOnError)
	targetPool := fs.String("target-pool", "", "Destination worker pool ID or name")
	targetWorker := fs.String("target-worker", "", "Specific destination worker node ID or name")
	moveWorkers := fs.Bool("move-workers", false, "Also move non-controller worker nodes into destination pool")
	_ = fs.Parse(reorderFlagsFirst(args, map[string]bool{
		"target-pool":   true,
		"target-worker": true,
	}))
	if fs.NArg() < 1 {
		printCommandError("missing required source pool ID or name.", "Usage: compute pool migrate <id|name> [--target-pool <id|name>] [--target-worker <id|name>] [--move-workers]", "pool")
	}

	poolID := resolvePoolID(ctx, client, fs.Arg(0))
	destPoolID := resolvePoolID(ctx, client, *targetPool)
	destWorkerID := resolveWorkerID(ctx, client, *targetWorker)
	if destPoolID == "" && destWorkerID == "" {
		printCommandError("specify --target-pool or --target-worker.", "Usage: compute pool migrate <id|name> [--target-pool <id|name>] [--target-worker <id|name>] [--move-workers]", "pool")
	}

	migCtx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	resp, err := client.MigratePool(migCtx, poolID, api.MigratePoolRequest{
		TargetPoolID:     destPoolID,
		TargetWorkerID:   destWorkerID,
		MigrateWorkers:   *moveWorkers,
		MigrateSandboxes: true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error migrating pool %s: %v\n", poolID, err)
		os.Exit(1)
	}
	fmt.Printf("Pool %s -> %s migration: sandboxes migrated=%d failed=%d, workers moved=%d failed=%d\n",
		resp.SourcePoolID, resp.TargetPoolID, resp.SandboxesMigrated, resp.SandboxesFailed, resp.WorkersMoved, resp.WorkersFailed)
	if len(resp.MigratedVMIDs) > 0 {
		fmt.Printf("  Migrated sandboxes: %s\n", strings.Join(resp.MigratedVMIDs, ", "))
	}
	for _, errMsg := range resp.Errors {
		fmt.Fprintf(os.Stderr, "  Error: %s\n", errMsg)
	}
	if resp.SandboxesFailed > 0 || resp.WorkersFailed > 0 {
		os.Exit(1)
	}
}
