package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/coder/websocket"
	"golang.org/x/term"
)

func handleWorkerShellCommand(ctx context.Context, client *DaemonClient, args []string) {
	fs := flag.NewFlagSet("node ssh", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	shell := fs.String("shell", "", "Shell binary to launch on the worker host (default: /bin/bash or /bin/sh)")
	if err := fs.Parse(reorderFlagsFirst(args, map[string]bool{"shell": true})); err != nil {
		os.Exit(1)
	}
	if fs.NArg() < 1 {
		printCommandError("missing required worker ID or name.", "Usage: compute node ssh <id|name> [--shell /bin/bash] [-- <command...>]", "node")
	}
	target := resolveWorkerID(ctx, client, fs.Arg(0))
	remoteCmd := ""
	if fs.NArg() > 1 {
		remoteCmd = strings.Join(fs.Args()[1:], " ")
	}

	rows, cols := 24, 80
	fd := int(os.Stdin.Fd())
	isTTY := term.IsTerminal(fd) && remoteCmd == ""
	if isTTY {
		if w, h, err := term.GetSize(fd); err == nil && w > 0 && h > 0 {
			cols, rows = w, h
		}
	}

	if isTTY {
		oldState, err := term.MakeRaw(fd)
		if err == nil {
			defer term.Restore(fd, oldState)
		}
	}

	var shellStdin io.Reader = os.Stdin
	if remoteCmd != "" && term.IsTerminal(fd) {
		// Never read from a controlling terminal in non-interactive command mode:
		// under `timeout`, subshells, or background job control, reading from a
		// controlling TTY triggers SIGTTIN and stops the process until SIGKILL.
		shellStdin = nil
	}

	exitCode, err := runWorkerShellSession(ctx, client, target, *shell, remoteCmd, shellStdin, os.Stdout, rows, cols, isTTY, fd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error connecting to worker host shell: %v\n", err)
		os.Exit(1)
	}
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

func runWorkerShellSession(
	ctx context.Context,
	client *DaemonClient,
	target, shell, remoteCmd string,
	stdin io.Reader,
	stdout io.Writer,
	rows, cols int,
	isTTY bool,
	ttyFD int,
) (int, error) {
	conn, err := client.DialWorkerShellWSWithOptions(ctx, target, shell, rows, cols, remoteCmd, true)
	if err != nil {
		return 1, err
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	sessCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	done := make(chan struct{})
	defer close(done)

	// Cancel and immediately tear down the WebSocket on SIGINT/SIGTERM or parent
	// context cancellation so the CLI exits promptly instead of hanging.
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	go func() {
		select {
		case <-sigCh:
			cancel()
			_ = conn.CloseNow()
		case <-sessCtx.Done():
			select {
			case <-done:
				return
			default:
				_ = conn.CloseNow()
			}
		case <-done:
		}
	}()

	// Forward terminal resize events (SIGWINCH) to the worker PTY.
	if isTTY {
		winchCh := make(chan os.Signal, 1)
		notifyWinch(winchCh)
		defer signal.Stop(winchCh)
		go func() {
			for {
				select {
				case <-sessCtx.Done():
					return
				case <-winchCh:
					if w, h, err := term.GetSize(ttyFD); err == nil && w > 0 && h > 0 {
						payload, _ := json.Marshal(map[string]interface{}{
							"type": "resize",
							"rows": h,
							"cols": w,
						})
						_ = conn.Write(sessCtx, websocket.MessageText, payload)
					}
				}
			}
		}()
	}

	// Stdin -> WebSocket.
	// On EOF in piped/non-TTY mode, stop sending without tearing down the WebSocket
	// so the remote shell can finish writing output and exit cleanly.
	if stdin != nil {
		go func() {
			buf := make([]byte, 4096)
			for {
				n, rErr := stdin.Read(buf)
				if n > 0 {
					if wErr := conn.Write(sessCtx, websocket.MessageBinary, buf[:n]); wErr != nil {
						return
					}
				}
				if rErr != nil {
					return
				}
			}
		}()
	}

	// WebSocket -> Stdout.
	exitCode := 0
	for {
		msgType, data, rErr := conn.Read(sessCtx)
		if rErr != nil {
			break
		}
		if msgType == websocket.MessageText && len(data) > 0 && data[0] == '{' {
			var evt struct {
				Type     string `json:"type"`
				ExitCode int    `json:"exit_code"`
			}
			if json.Unmarshal(data, &evt) == nil && evt.Type == "exit" {
				exitCode = evt.ExitCode
				continue
			}
		}
		if len(data) > 0 {
			if _, wErr := stdout.Write(data); wErr != nil {
				return exitCode, wErr
			}
		}
	}
	return exitCode, nil
}

func handleWorkerProbeCommand(ctx context.Context, client *DaemonClient, args []string) {
	fs := flag.NewFlagSet("node probe", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	asJSON := fs.Bool("json", false, "Output result as JSON")
	if err := fs.Parse(reorderFlagsFirst(args, nil)); err != nil {
		os.Exit(1)
	}
	if fs.NArg() < 1 {
		printCommandError("missing required worker ID or name.", "Usage: compute node probe <id|name> [--json]", "node")
	}
	target := resolveWorkerID(ctx, client, fs.Arg(0))
	res, err := client.ProbeWorker(ctx, target)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error probing worker: %v\n", err)
		os.Exit(1)
	}
	if shouldJSON(*asJSON) {
		data, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(data))
		return
	}
	fmt.Printf("Worker Probe: %s\n", res.WorkerID)
	if res.HomeDir != "" {
		fmt.Printf("  Worker Home:     %s\n", res.HomeDir)
	}
	fmt.Printf("  Host Control:    %s\n", res.HostControlMode)
	fmt.Printf("  OS / Distro:     %s / %s\n", res.OS, res.Distro)
	fmt.Printf("  Package Manager: %s\n", res.PackageManager)
	if res.RuntimeReady {
		fmt.Printf("  Runtime Status:  ready\n")
	} else if res.RuntimeError != "" {
		fmt.Printf("  Runtime Status:  deferred (%s)\n", res.RuntimeError)
	}
	fmt.Printf("  Summary:         %s\n", res.DoctorSummary)
	if len(res.Runtimes) > 0 {
		fmt.Println("  Runtimes:")
		for name, rt := range res.Runtimes {
			state := "unavailable"
			if rt.Available {
				state = "available"
				if rt.Version != "" {
					state += " (" + rt.Version + ")"
				}
			} else if rt.ReasonUnavailable != "" {
				state += " (" + rt.ReasonUnavailable + ")"
			}
			fmt.Printf("    - %-12s %s\n", name, state)
		}
	}
}

func handleWorkerSetupCommand(ctx context.Context, client *DaemonClient, args []string) {
	fs := flag.NewFlagSet("node setup", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	runtimes := fs.String("runtimes", "", "Comma-separated components to install (podman,firecracker,qemu,base_images,network_deps)")
	componentsFlag := fs.String("components", "", "Alias for --runtimes")
	baseImages := fs.Bool("base-images", false, "Also bootstrap Firecracker base kernel and rootfs images")
	imageMode := fs.String("image-mode", "", "Base image bootstrap mode (auto|download|prebuilt|build)")
	wait := fs.Bool("wait", false, "Wait for the provisioning operation to finish")
	asJSON := fs.Bool("json", false, "Output result as JSON")
	if err := fs.Parse(reorderFlagsFirst(args, map[string]bool{
		"runtimes":   true,
		"components": true,
		"image-mode": true,
	})); err != nil {
		os.Exit(1)
	}
	if fs.NArg() < 1 {
		printCommandError("missing required worker ID or name.", "Usage: compute node setup <id|name> --runtimes podman,firecracker [--base-images] [--wait]", "node")
	}
	target := resolveWorkerID(ctx, client, fs.Arg(0))

	rawList := strings.TrimSpace(*runtimes)
	if rawList == "" {
		rawList = strings.TrimSpace(*componentsFlag)
	}
	var comps []string
	for _, part := range strings.Split(rawList, ",") {
		if p := strings.TrimSpace(part); p != "" {
			comps = append(comps, p)
		}
	}
	if len(comps) == 0 && !*baseImages {
		printCommandError("at least one component is required.", "Usage: compute node setup <id|name> --runtimes podman,firecracker [--base-images] [--wait]", "node")
	}

	resp, err := client.ProvisionWorker(ctx, target, api.WorkerProvisionAPIRequest{
		Components:        comps,
		InstallBaseImages: *baseImages,
		ImageMode:         strings.TrimSpace(*imageMode),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error starting worker setup: %v\n", err)
		os.Exit(1)
	}

	if !*wait {
		if shouldJSON(*asJSON) {
			data, _ := json.MarshalIndent(resp, "", "  ")
			fmt.Println(string(data))
			return
		}
		fmt.Printf("Provisioning started on %s (operation=%s, components=%s)\n", resp.WorkerID, resp.OperationID, strings.Join(resp.Components, ","))
		return
	}

	// Poll operation until terminal state, streaming incremental logs.
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	lastProgress := -1
	printedLogs := 0
	for {
		op, err := client.GetOperation(ctx, resp.OperationID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error polling operation %s: %v\n", resp.OperationID, err)
			os.Exit(1)
		}
		if !shouldJSON(*asJSON) {
			if op.Progress != lastProgress {
				fmt.Printf("[%3d%%] status=%s\n", op.Progress, op.Status)
				lastProgress = op.Progress
			}
			if strings.TrimSpace(op.ResultJSON) != "" {
				var parsed struct {
					Logs []string `json:"logs"`
				}
				if json.Unmarshal([]byte(op.ResultJSON), &parsed) == nil && len(parsed.Logs) > printedLogs {
					for _, line := range parsed.Logs[printedLogs:] {
						fmt.Printf("  %s\n", line)
					}
					printedLogs = len(parsed.Logs)
				}
			}
		}
		if op.Status == "succeeded" || op.Status == "failed" {
			if shouldJSON(*asJSON) {
				data, _ := json.MarshalIndent(op, "", "  ")
				fmt.Println(string(data))
			} else if op.Status == "failed" {
				fmt.Fprintf(os.Stderr, "Provisioning failed: %s\n", op.ErrorMsg)
				os.Exit(1)
			} else {
				fmt.Printf("Provisioning succeeded on %s (operation=%s)\n", resp.WorkerID, op.ID)
			}
			return
		}
		select {
		case <-ctx.Done():
			os.Exit(1)
		case <-ticker.C:
		}
	}
}

func handleWorkerProfileCommand(ctx context.Context, client *DaemonClient, args []string) {
	fs := flag.NewFlagSet("node profile", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	runtimes := fs.String("runtimes", "", "Desired runtimes (comma-separated: firecracker,qemu,podman; empty to clear)")
	autoProv := fs.Bool("auto-provision", false, "Automatically install missing desired runtimes on connect")
	autoProvSet := false
	converge := fs.Bool("converge", false, "Immediately provision any missing desired runtimes")
	asJSON := fs.Bool("json", false, "Output result as JSON")
	if err := fs.Parse(reorderFlagsFirst(args, map[string]bool{"runtimes": true})); err != nil {
		os.Exit(1)
	}
	runtimesSet := false
	convergeSet := false
	fs.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "runtimes":
			runtimesSet = true
		case "auto-provision":
			autoProvSet = true
		case "converge":
			convergeSet = true
		}
	})
	if fs.NArg() < 1 {
		printCommandError("missing required worker ID or name.", "Usage: compute node profile <id|name> [--runtimes podman,firecracker] [--auto-provision] [--converge] [--json]", "node")
	}
	target := resolveWorkerID(ctx, client, fs.Arg(0))

	// Read-only mode when no mutating flags are supplied.
	if !runtimesSet && !autoProvSet && !convergeSet {
		wrk, err := client.GetWorker(ctx, target)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error fetching worker profile: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			data, _ := json.MarshalIndent(map[string]interface{}{
				"worker": wrk,
			}, "", "  ")
			fmt.Println(string(data))
			return
		}
		desired := strings.TrimSpace(wrk.DesiredRuntimesJSON)
		if desired == "" {
			desired = "[]"
		}
		fmt.Printf("Profile for %s: desired_runtimes=%s auto_provision=%t\n", wrk.ID, desired, wrk.AutoProvision)
		return
	}

	var parsedRuntimes []string
	var err error
	if runtimesSet {
		parsedRuntimes, err = parseInviteRuntimes(*runtimes)
		if err != nil {
			printCommandError(err.Error(), "Usage: compute node profile <id|name> --runtimes podman,firecracker", "node")
		}
	} else {
		// Preserve existing desired_runtimes when only toggling --auto-provision or --converge.
		existing, getErr := client.GetWorker(ctx, target)
		if getErr != nil {
			fmt.Fprintf(os.Stderr, "Error fetching current worker profile: %v\n", getErr)
			os.Exit(1)
		}
		if raw := strings.TrimSpace(existing.DesiredRuntimesJSON); raw != "" && raw != "[]" {
			if unmarshalErr := json.Unmarshal([]byte(raw), &parsedRuntimes); unmarshalErr != nil {
				fmt.Fprintf(os.Stderr, "Error parsing current desired_runtimes: %v\n", unmarshalErr)
				os.Exit(1)
			}
		}
	}
	req := api.WorkerProfileUpdateRequest{
		DesiredRuntimes: parsedRuntimes,
		ConvergeNow:     *converge,
	}
	if autoProvSet {
		v := *autoProv
		req.AutoProvision = &v
	}

	wrk, conv, err := client.UpdateWorkerProfile(ctx, target, req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error updating worker profile: %v\n", err)
		os.Exit(1)
	}
	if shouldJSON(*asJSON) {
		data, _ := json.MarshalIndent(map[string]interface{}{
			"worker":   wrk,
			"converge": conv,
		}, "", "  ")
		fmt.Println(string(data))
		return
	}
	fmt.Printf("Updated profile for %s: desired_runtimes=%s auto_provision=%t\n", wrk.ID, wrk.DesiredRuntimesJSON, wrk.AutoProvision)
	if conv != nil {
		fmt.Printf("Convergence: status=%s", conv.Status)
		if conv.OperationID != "" {
			fmt.Printf(" operation=%s", conv.OperationID)
		}
		if conv.Message != "" {
			fmt.Printf(" (%s)", conv.Message)
		}
		fmt.Println()
	}
}

func handleWorkerConvergeCommand(ctx context.Context, client *DaemonClient, args []string) {
	fs := flag.NewFlagSet("node converge", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	asJSON := fs.Bool("json", false, "Output result as JSON")
	if err := fs.Parse(reorderFlagsFirst(args, nil)); err != nil {
		os.Exit(1)
	}
	if fs.NArg() < 1 {
		printCommandError("missing required worker ID or name.", "Usage: compute node converge <id|name> [--json]", "node")
	}
	target := resolveWorkerID(ctx, client, fs.Arg(0))
	res, err := client.ConvergeWorker(ctx, target)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error converging worker: %v\n", err)
		os.Exit(1)
	}
	if shouldJSON(*asJSON) {
		data, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(data))
		return
	}
	fmt.Printf("Worker %s: status=%s", res.WorkerID, res.Status)
	if res.OperationID != "" {
		fmt.Printf(" operation=%s", res.OperationID)
	}
	if res.Message != "" {
		fmt.Printf(" — %s", res.Message)
	}
	fmt.Println()
}

func handleWorkerRollbackCommand(ctx context.Context, client *DaemonClient, args []string) {
	fs := flag.NewFlagSet("node rollback", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	uninstallHost := fs.Bool("uninstall-host", true, "Ask the connected worker to stop its service and remove its unified home directory")
	keepData := fs.Bool("keep-data", false, "When uninstalling the host, preserve <home>/data (SQLite state, VMs, images)")
	keepRecord := fs.Bool("keep-record", false, "Keep the revoked worker record in the control plane instead of removing it")
	yes := fs.Bool("yes", false, "Skip interactive confirmation prompt")
	fs.BoolVar(yes, "y", false, "Shorthand for --yes")
	asJSON := fs.Bool("json", false, "Output result as JSON")
	if err := fs.Parse(reorderFlagsFirst(args, nil)); err != nil {
		os.Exit(1)
	}
	_ = yes
	if fs.NArg() < 1 {
		printCommandError("missing required worker ID or name.", "Usage: compute node rollback <id|name> [--uninstall-host=true|false] [--keep-data] [--keep-record] [--yes|-y] [--json]", "node")
	}
	target := resolveWorkerID(ctx, client, fs.Arg(0))
	res, err := client.DecommissionWorker(ctx, target, api.WorkerDecommissionRequest{
		UninstallHost: *uninstallHost,
		KeepData:      *keepData,
		RemoveRecord:  !*keepRecord,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error rolling back worker %s: %v\n", target, err)
		os.Exit(1)
	}
	if shouldJSON(*asJSON) {
		data, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(data))
		return
	}
	fmt.Printf("Worker %s rolled back (status=%s)\n", res.WorkerID, res.Status)
	fmt.Printf("  Host uninstalled: %t\n", res.HostUninstalled)
	if res.HostError != "" {
		fmt.Printf("  Host note:        %s\n", res.HostError)
	}
	fmt.Printf("  Master record:    ")
	if res.RecordRemoved {
		fmt.Println("removed")
	} else {
		fmt.Println("revoked (retained)")
	}
	if !res.HostUninstalled && res.LocalRollbackCommand != "" {
		fmt.Println()
		fmt.Println("Run on the worker host to finish local cleanup:")
		fmt.Printf("  %s\n", res.LocalRollbackCommand)
	}
}
