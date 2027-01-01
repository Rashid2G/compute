package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/coder/websocket"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/client"
	"github.com/Rashid2G/compute/pkg/model"
)

func (a *app) cmdSandbox(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage("usage: compute sandbox <list|create|get|update|start|stop|pause|resume|hibernate|delete|exec|console|ssh|watch>")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "-h", "--help", "help":
		fmt.Fprintln(a.stdout, "usage: compute sandbox <list|create|get|update|start|stop|pause|resume|hibernate|delete|exec|console|ssh|watch>")
		return flag.ErrHelp
	case "list", "ls":
		return a.cmdSandboxList(ctx, rest)
	case "create":
		return a.cmdSandboxCreate(ctx, rest)
	case "get", "inspect":
		return a.cmdSandboxGet(ctx, rest)
	case "update":
		return a.cmdSandboxUpdate(ctx, rest)
	case "start":
		return a.cmdSandboxAction(ctx, "start", rest)
	case "stop":
		return a.cmdSandboxAction(ctx, "stop", rest)
	case "pause":
		return a.cmdSandboxAction(ctx, "pause", rest)
	case "resume":
		return a.cmdSandboxAction(ctx, "resume", rest)
	case "hibernate":
		return a.cmdSandboxAction(ctx, "hibernate", rest)
	case "delete", "rm":
		return a.cmdSandboxAction(ctx, "delete", rest)
	case "exec":
		return a.cmdSandboxExec(ctx, rest)
	case "console":
		return a.cmdSandboxConsole(ctx, rest)
	case "ssh":
		return a.cmdSandboxSSH(ctx, rest)
	case "watch":
		return a.cmdSandboxWatch(ctx, rest)
	default:
		return errUsage("unknown sandbox subcommand: " + sub)
	}
}

func (a *app) cmdSandboxList(ctx context.Context, args []string) error {
	fs := a.newFlagSet("sandbox list")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	list, err := c.ListSandboxes(ctx)
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(list)
	}
	tw := a.newTabWriter()
	fmt.Fprintln(tw, "ID\tNAME\tRUNTIME\tPHASE\tDESIRED\tNODE\tIP")
	for _, s := range list.Items {
		nodeID := "-"
		if s.Binding != nil && s.Binding.NodeID != "" {
			nodeID = s.Binding.NodeID
		}
		ip := s.Status.Endpoints.OverlayIP
		if ip == "" {
			ip = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			s.ID, s.Name, s.Spec.Runtime, s.Status.Phase, s.Spec.DesiredState, nodeID, ip)
	}
	return tw.Flush()
}

func (a *app) cmdSandboxCreate(ctx context.Context, args []string) error {
	fs := a.newFlagSet("sandbox create")
	name := fs.String("name", "", "Sandbox name (or name prefix when --count > 1)")
	count := fs.Int("count", 1, "Number of sandboxes to create (uses bulk API when > 1)")
	runtime := fs.String("runtime", string(model.RuntimeFirecracker), "Runtime (firecracker|qemu|podman)")
	image := fs.String("image", "", "Image/artifact reference")
	vcpu := fs.Int64("milli-vcpu", 1000, "Requested milli-vCPU (1000 = 1 vCPU)")
	memMB := fs.Int64("memory-mb", 512, "Requested memory in MB")
	diskMB := fs.Int64("disk-mb", 4096, "Requested disk in MB")
	networkID := fs.String("network", "", "Network ID to attach")
	poolID := fs.String("pool", "", "Preferred node pool ID")
	nodeID := fs.String("node", "", "Pin to specific node ID")
	desired := fs.String("desired-state", string(model.DesiredStateRunning), "Desired state (Running|Stopped|Suspended)")
	var labels stringSliceFlag
	fs.Var(&labels, "label", "Label key=value (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*name) == "" {
		return errUsage("--name is required")
	}
	if *count < 1 {
		return errUsage("--count must be >= 1")
	}
	labelMap, err := parseKeyValuePairs(labels)
	if err != nil {
		return err
	}

	reqVec := model.ResourceVector{MilliVCPU: *vcpu, MemoryMB: *memMB, DiskMB: *diskMB}
	spec := model.SandboxSpec{
		DesiredState: model.DesiredState(*desired),
		Runtime:      model.RuntimeKind(*runtime),
		ImageRef:     *image,
		Resources: model.ResourceRequirements{
			Requests: reqVec,
			Limits:   reqVec,
		},
		Placement: model.PlacementSpec{
			PoolID: *poolID,
			NodeID: *nodeID,
		},
	}
	if strings.TrimSpace(*networkID) != "" {
		spec.Networks = []model.SandboxNetworkRef{{NetworkID: strings.TrimSpace(*networkID)}}
	}

	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	if *count > 1 {
		resp, err := c.BulkCreateSandboxes(ctx, api.BulkCreateSandboxesRequest{
			NamePrefix: strings.TrimSpace(*name),
			Count:      *count,
			Labels:     labelMap,
			Spec:       spec,
		})
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(resp)
		}
		tw := a.newTabWriter()
		for _, sbx := range resp.Created {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", sbx.ID, sbx.Name, sbx.Status.Phase)
		}
		_ = tw.Flush()
		if len(resp.Errors) > 0 {
			for _, itemErr := range resp.Errors {
				fmt.Fprintf(a.stderr, "error creating %s: %s\n", itemErr.Name, itemErr.Error)
			}
			return fmt.Errorf("%d of %d sandboxes failed to create", len(resp.Errors), *count)
		}
		return nil
	}
	sbx, err := c.CreateSandbox(ctx, api.CreateSandboxRequest{
		Name:   strings.TrimSpace(*name),
		Labels: labelMap,
		Spec:   spec,
	})
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(sbx)
	}
	fmt.Fprintf(a.stdout, "%s\t%s\t%s\n", sbx.ID, sbx.Name, sbx.Status.Phase)
	return nil
}

func (a *app) cmdSandboxGet(ctx context.Context, args []string) error {
	id, rest, err := requireArg(args, "sandbox-id")
	if err != nil {
		return err
	}
	fs := a.newFlagSet("sandbox get")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	sbx, err := c.GetSandbox(ctx, id)
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(sbx)
	}
	tw := a.newTabWriter()
	fmt.Fprintf(tw, "ID\t%s\n", sbx.ID)
	fmt.Fprintf(tw, "NAME\t%s\n", sbx.Name)
	fmt.Fprintf(tw, "RUNTIME\t%s\n", sbx.Spec.Runtime)
	fmt.Fprintf(tw, "IMAGE\t%s\n", sbx.Spec.ImageRef)
	fmt.Fprintf(tw, "DESIRED\t%s\n", sbx.Spec.DesiredState)
	fmt.Fprintf(tw, "PHASE\t%s\n", sbx.Status.Phase)
	if sbx.Binding != nil {
		fmt.Fprintf(tw, "NODE\t%s\n", sbx.Binding.NodeID)
	}
	if sbx.Status.Endpoints.OverlayIP != "" {
		fmt.Fprintf(tw, "IP\t%s\n", sbx.Status.Endpoints.OverlayIP)
	}
	return tw.Flush()
}

func (a *app) cmdSandboxAction(ctx context.Context, action string, args []string) error {
	fs := a.newFlagSet("sandbox " + action)
	if err := fs.Parse(args); err != nil {
		return err
	}
	var ids []string
	for _, raw := range fs.Args() {
		if id := strings.TrimSpace(raw); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return errUsage("missing required argument: sandbox-id")
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	if len(ids) > 1 {
		resp, err := c.BulkSandboxAction(ctx, api.BulkSandboxActionRequest{
			Action:     action,
			SandboxIDs: ids,
		})
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(resp)
		}
		for _, id := range resp.Succeeded {
			fmt.Fprintf(a.stdout, "%s %s: ok=true\n", action, id)
		}
		if len(resp.Errors) > 0 {
			for _, itemErr := range resp.Errors {
				fmt.Fprintf(a.stderr, "%s %s: error=%s\n", action, itemErr.ID, itemErr.Error)
			}
			return fmt.Errorf("%d of %d sandboxes failed %s", len(resp.Errors), len(ids), action)
		}
		return nil
	}
	id := ids[0]
	var res *api.ActionResponse
	switch action {
	case "start":
		res, err = c.StartSandbox(ctx, id)
	case "stop":
		res, err = c.StopSandbox(ctx, id)
	case "pause":
		res, err = c.PauseSandbox(ctx, id)
	case "resume":
		res, err = c.ResumeSandbox(ctx, id)
	case "hibernate":
		res, err = c.HibernateSandbox(ctx, id)
	case "delete":
		res, err = c.DeleteSandbox(ctx, id)
	default:
		return errUsage("unsupported sandbox action: " + action)
	}
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(res)
	}
	fmt.Fprintf(a.stdout, "%s %s: ok=%t\n", action, id, res.OK)
	return nil
}

func (a *app) cmdSandboxUpdate(ctx context.Context, args []string) error {
	id, rest, err := requireArg(args, "sandbox-id")
	if err != nil {
		return err
	}
	fs := a.newFlagSet("sandbox update")
	name := fs.String("name", "", "New sandbox name")
	desiredState := fs.String("desired-state", "", "Desired state (Running|Stopped|Paused|Hibernated)")
	milliVCPU := fs.Int64("milli-vcpu", 0, "CPU request/limit in milli-vCPU")
	memoryMB := fs.Int64("memory-mb", 0, "Memory request/limit in MB")
	diskMB := fs.Int64("disk-mb", 0, "Disk request/limit in MB")
	var labels stringSliceFlag
	fs.Var(&labels, "label", "Label key=value (repeatable)")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	lm, err := parseKeyValuePairs(labels)
	if err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	existing, err := c.GetSandbox(ctx, id)
	if err != nil {
		return err
	}
	rv := existing.ResourceVersion
	req := api.UpdateSandboxRequest{
		ResourceVersion: &rv,
	}
	if strings.TrimSpace(*name) != "" {
		n := strings.TrimSpace(*name)
		req.Name = &n
	}
	if len(lm) > 0 {
		merged := make(map[string]string, len(existing.Labels)+len(lm))
		for k, v := range existing.Labels {
			merged[k] = v
		}
		for k, v := range lm {
			merged[k] = v
		}
		req.Labels = merged
	}
	specChanged := false
	spec := existing.Spec
	if strings.TrimSpace(*desiredState) != "" {
		spec.DesiredState = model.DesiredState(strings.TrimSpace(*desiredState))
		specChanged = true
	}
	if *milliVCPU > 0 {
		spec.Resources.Requests.MilliVCPU = *milliVCPU
		spec.Resources.Limits.MilliVCPU = *milliVCPU
		specChanged = true
	}
	if *memoryMB > 0 {
		spec.Resources.Requests.MemoryMB = *memoryMB
		spec.Resources.Limits.MemoryMB = *memoryMB
		specChanged = true
	}
	if *diskMB > 0 {
		spec.Resources.Requests.DiskMB = *diskMB
		spec.Resources.Limits.DiskMB = *diskMB
		specChanged = true
	}
	if specChanged {
		req.Spec = &spec
	}
	updated, err := c.UpdateSandbox(ctx, id, req)
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(updated)
	}
	fmt.Fprintf(a.stdout, "updated %s (%s)\n", updated.ID, updated.Name)
	return nil
}

func (a *app) cmdSandboxExec(ctx context.Context, args []string) error {
	fs := a.newFlagSet("sandbox exec")
	user := fs.String("user", "", "User to run command as")
	workdir := fs.String("workdir", "", "Working directory")
	timeoutSec := fs.Int("timeout", 0, "Command timeout in seconds")
	var envPairs stringSliceFlag
	fs.Var(&envPairs, "env", "Environment variable KEY=VALUE (repeatable)")

	// Split on "--" first so flags may appear either before or after <sandbox-id>.
	beforeDash := args
	var afterDash []string
	for i, arg := range args {
		if arg == "--" {
			beforeDash = args[:i]
			afterDash = args[i+1:]
			break
		}
	}

	var id string
	var cmdArgs []string
	if len(beforeDash) > 0 && !strings.HasPrefix(beforeDash[0], "-") {
		id = beforeDash[0]
		if err := fs.Parse(beforeDash[1:]); err != nil {
			return err
		}
		cmdArgs = append(fs.Args(), afterDash...)
	} else {
		if err := fs.Parse(beforeDash); err != nil {
			return err
		}
		rest := fs.Args()
		var err error
		id, cmdArgs, err = requireArg(rest, "sandbox-id")
		if err != nil {
			return err
		}
		cmdArgs = append(cmdArgs, afterDash...)
	}

	if len(cmdArgs) == 0 {
		return errUsage("missing command to execute")
	}
	envMap, err := parseKeyValuePairs(envPairs)
	if err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	resp, err := c.ExecSandbox(ctx, id, api.ExecRequest{
		Command:    cmdArgs,
		Env:        envMap,
		WorkDir:    *workdir,
		User:       *user,
		TimeoutSec: *timeoutSec,
	})
	if err != nil {
		return err
	}
	if a.jsonOut {
		return a.printJSON(resp)
	}
	if len(resp.Stdout) > 0 {
		_, _ = a.stdout.Write(resp.Stdout)
	}
	if len(resp.Stderr) > 0 {
		_, _ = a.stderr.Write(resp.Stderr)
	}
	if resp.TimedOut {
		return fmt.Errorf("remote command timed out")
	}
	if resp.ExitCode != 0 {
		return fmt.Errorf("remote command exited with code %d", resp.ExitCode)
	}
	return nil
}

func (a *app) cmdSandboxConsole(ctx context.Context, args []string) error {
	fs := a.newFlagSet("sandbox console")
	rows := fs.Int("rows", 0, "Terminal rows (default: auto-detect or 24)")
	cols := fs.Int("cols", 0, "Terminal columns (default: auto-detect or 80)")
	user := fs.String("user", "", "Guest user to start shell as")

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
		id, _, err = requireArg(fs.Args(), "sandbox-id")
		if err != nil {
			return err
		}
	}

	initRows, initCols := *rows, *cols
	var stdinFD int
	var hasFD bool
	if f, ok := a.stdin.(*os.File); ok {
		stdinFD = int(f.Fd())
		hasFD = true
		if initRows <= 0 || initCols <= 0 {
			if tr, tc, ok := getTerminalSize(stdinFD); ok {
				if initRows <= 0 {
					initRows = tr
				}
				if initCols <= 0 {
					initCols = tc
				}
			}
		}
	}
	if initRows <= 0 {
		initRows = 24
	}
	if initCols <= 0 {
		initCols = 80
	}

	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	sess, err := c.OpenConsoleWithOptions(ctx, id, client.ConsoleOptions{
		Rows: initRows,
		Cols: initCols,
		User: *user,
	})
	if err != nil {
		return err
	}
	defer sess.Close()

	cctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if hasFD {
		restore, isTTY := makeRawTerminal(stdinFD)
		if isTTY {
			defer restore()
			watchTerminalResize(cctx, stdinFD, func(r, c int) {
				_ = sess.Resize(cctx, r, c)
			})
		}
	}

	// Forward stdin to console WebSocket.
	go func() {
		buf := make([]byte, 4096)
		for {
			n, rerr := a.stdin.Read(buf)
			if n > 0 {
				if werr := sess.Write(cctx, buf[:n]); werr != nil {
					cancel()
					return
				}
			}
			if rerr != nil {
				if rerr != io.EOF {
					cancel()
				}
				return
			}
		}
	}()

	for {
		mt, data, rerr := sess.Read(cctx)
		if rerr != nil {
			if cctx.Err() != nil || websocket.CloseStatus(rerr) == websocket.StatusNormalClosure {
				return nil
			}
			return rerr
		}
		if mt == websocket.MessageBinary || mt == websocket.MessageText {
			_, _ = a.stdout.Write(data)
		}
	}
}

func (a *app) cmdSandboxSSH(ctx context.Context, args []string) error {
	id, rest, err := requireArg(args, "sandbox-id")
	if err != nil {
		return err
	}
	fs := a.newFlagSet("sandbox ssh")
	user := fs.String("user", "root", "SSH user")
	identity := fs.String("i", "", "SSH identity file")
	printOnly := fs.Bool("print", false, "Print ssh command without executing")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	sbx, err := c.GetSandbox(ctx, id)
	if err != nil {
		return err
	}
	host := sbx.Status.Endpoints.SSHHost
	if host == "" {
		host = sbx.Status.Endpoints.OverlayIP
	}
	if host == "" {
		return fmt.Errorf("sandbox %s has no SSH host or overlay IP yet", id)
	}
	port := sbx.Status.Endpoints.SSHPort
	if port <= 0 {
		port = 22
	}
	sshArgs := []string{"-p", strconv.Itoa(port)}
	if strings.TrimSpace(*identity) != "" {
		sshArgs = append(sshArgs, "-i", strings.TrimSpace(*identity))
	}
	sshArgs = append(sshArgs, fmt.Sprintf("%s@%s", *user, host))
	sshArgs = append(sshArgs, fs.Args()...)

	if a.jsonOut {
		return a.printJSON(map[string]any{
			"host":    host,
			"port":    port,
			"user":    *user,
			"command": append([]string{"ssh"}, sshArgs...),
		})
	}
	if *printOnly {
		fmt.Fprintf(a.stdout, "ssh %s\n", strings.Join(sshArgs, " "))
		return nil
	}

	cmd := exec.CommandContext(ctx, "ssh", sshArgs...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = a.stdout
	cmd.Stderr = a.stderr
	return cmd.Run()
}

func (a *app) cmdSandboxWatch(ctx context.Context, args []string) error {
	fs := a.newFlagSet("sandbox watch")
	sinceRV := fs.Int64("since-rv", 0, "Resume watch from resource version")
	limit := fs.Int("limit", 0, "Stop after N events (0 = unlimited)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := a.ensureClient()
	if err != nil {
		return err
	}
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()

	ch, err := c.Watch(wctx, model.KindSandbox, *sinceRV)
	if err != nil {
		return err
	}
	count := 0
	for ev := range ch {
		if a.jsonOut {
			_ = a.printJSON(ev)
		} else {
			fmt.Fprintf(a.stdout, "rv=%d\t%s\t%s\t%s\n", ev.ResourceVersion, ev.Type, ev.Kind, ev.ObjectID)
		}
		count++
		if *limit > 0 && count >= *limit {
			cancel()
			return nil
		}
	}
	return nil
}
