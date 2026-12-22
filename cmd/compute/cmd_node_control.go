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
		printCommandError("missing required worker ID or name.", "Usage: compute node ssh <id|name> [--shell /bin/bash]", "node")
	}
	target := resolveWorkerID(ctx, client, fs.Arg(0))

	rows, cols := 24, 80
	fd := int(os.Stdin.Fd())
	isTTY := term.IsTerminal(fd)
	if isTTY {
		if w, h, err := term.GetSize(fd); err == nil && w > 0 && h > 0 {
			cols, rows = w, h
		}
	}

	conn, err := client.DialWorkerShellWS(ctx, target, *shell, rows, cols)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error connecting to worker host shell: %v\n", err)
		os.Exit(1)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	if isTTY {
		oldState, err := term.MakeRaw(fd)
		if err == nil {
			defer term.Restore(fd, oldState)
		}
	}

	sessCtx, cancel := context.WithCancel(ctx)
	defer cancel()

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
					if w, h, err := term.GetSize(fd); err == nil && w > 0 && h > 0 {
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

	errc := make(chan error, 2)

	// Stdin -> WebSocket
	go func() {
		buf := make([]byte, 4096)
		for {
			n, rErr := os.Stdin.Read(buf)
			if n > 0 {
				if wErr := conn.Write(sessCtx, websocket.MessageBinary, buf[:n]); wErr != nil {
					errc <- wErr
					return
				}
			}
			if rErr != nil {
				if rErr != io.EOF {
					errc <- rErr
				} else {
					errc <- nil
				}
				return
			}
		}
	}()

	// WebSocket -> Stdout
	go func() {
		for {
			_, data, rErr := conn.Read(sessCtx)
			if len(data) > 0 {
				_, _ = os.Stdout.Write(data)
			}
			if rErr != nil {
				errc <- rErr
				return
			}
		}
	}()

	select {
	case <-sessCtx.Done():
	case <-errc:
	}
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
	fs.Visit(func(fl *flag.Flag) {
		if fl.Name == "auto-provision" {
			autoProvSet = true
		}
	})
	if fs.NArg() < 1 {
		printCommandError("missing required worker ID or name.", "Usage: compute node profile <id|name> --runtimes podman,firecracker [--auto-provision] [--converge]", "node")
	}
	target := resolveWorkerID(ctx, client, fs.Arg(0))

	parsedRuntimes, err := parseInviteRuntimes(*runtimes)
	if err != nil {
		printCommandError(err.Error(), "Usage: compute node profile <id|name> --runtimes podman,firecracker", "node")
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
