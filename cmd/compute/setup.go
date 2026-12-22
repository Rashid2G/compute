package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/client"
)

func handleSetupCommand(ctx context.Context, c *client.DaemonClient, args []string) {
	if len(args) > 0 {
		switch strings.ToLower(strings.TrimSpace(args[0])) {
		case "-h", "--help", "help":
			printSetupUsage(os.Stdout)
			return
		}
	}
	sub := "status"
	subArgs := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = strings.ToLower(strings.TrimSpace(args[0]))
		subArgs = args[1:]
	}

	switch sub {
	case "status":
		runSetupStatus(ctx, c, subArgs, os.Stdout, os.Stderr)
	case "retry", "run", "bootstrap":
		runSetupRetry(ctx, c, subArgs, os.Stdout, os.Stderr)
	case "systemd", "service":
		runSetupSystemd(subArgs, os.Stdout, os.Stderr)
	case "help", "-h", "--help":
		printSetupUsage(os.Stdout)
	default:
		fmt.Fprintf(os.Stderr, "Unknown setup subcommand: %s\n\n", sub)
		printSetupUsage(os.Stderr)
		os.Exit(1)
	}
}

func printSetupUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: compute setup <command> [options]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintln(w, "  status  [--wait] [--json]   Show post-startup image bootstrap status")
	fmt.Fprintln(w, "  retry   [--wait] [--json]   Retry or trigger background base-image bootstrap")
	fmt.Fprintln(w, "  systemd [install|status|uninstall|...]  Configure computed as a native systemd service")
}

func runSetupSystemd(args []string, stdout, stderr io.Writer) {
	computedBin, err := findLocalComputedBinary()
	if err != nil {
		fmt.Fprintf(stderr, "Error: could not locate the `computed` daemon binary: %v\n", err)
		fmt.Fprintln(stderr, "Install computed first (e.g. `sudo ./scripts/install.sh --systemd`), or run `sudo computed service install` directly.")
		os.Exit(1)
	}

	serviceArgs := []string{"service"}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		serviceArgs = append(serviceArgs, "install")
		serviceArgs = append(serviceArgs, args...)
	} else {
		serviceArgs = append(serviceArgs, args...)
	}

	cmd := exec.Command(computedBin, serviceArgs...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Stdin = os.Stdin
	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			os.Exit(exitErr.ExitCode())
		}
		fmt.Fprintf(stderr, "Error running %s: %v\n", computedBin, err)
		os.Exit(1)
	}
}

func findLocalComputedBinary() (string, error) {
	if exe, err := os.Executable(); err == nil {
		sibling := filepath.Join(filepath.Dir(exe), "computed")
		if info, statErr := os.Stat(sibling); statErr == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			return sibling, nil
		}
	}
	if found, err := exec.LookPath("computed"); err == nil {
		return found, nil
	}
	if info, err := os.Stat("/usr/local/bin/computed"); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
		return "/usr/local/bin/computed", nil
	}
	return "", fmt.Errorf("not found next to `compute`, in PATH, or at /usr/local/bin/computed")
}

func runSetupStatus(ctx context.Context, c *client.DaemonClient, args []string, stdout, stderr io.Writer) {
	fs := flag.NewFlagSet("setup status", flag.ExitOnError)
	wait := fs.Bool("wait", false, "Wait until background setup finishes")
	jsonOut := fs.Bool("json", false, "Output raw JSON")
	interval := fs.Duration("interval", 2*time.Second, "Polling interval when --wait is set")
	_ = fs.Parse(reorderFlagsFirst(args, map[string]bool{"interval": true}))

	wantJSON := shouldJSON(*jsonOut)
	st, err := pollSetupStatus(ctx, c, *wait, *interval, wantJSON, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	if wantJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(st)
	} else {
		printSetupStatus(stdout, st)
	}
	if st.State == "failed" {
		os.Exit(1)
	}
}

func runSetupRetry(ctx context.Context, c *client.DaemonClient, args []string, stdout, stderr io.Writer) {
	fs := flag.NewFlagSet("setup retry", flag.ExitOnError)
	wait := fs.Bool("wait", false, "Wait until background setup finishes")
	jsonOut := fs.Bool("json", false, "Output raw JSON")
	interval := fs.Duration("interval", 2*time.Second, "Polling interval when --wait is set")
	_ = fs.Parse(reorderFlagsFirst(args, map[string]bool{"interval": true}))

	wantJSON := shouldJSON(*jsonOut)
	st, err := c.TriggerSetupBootstrap(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "Error triggering setup bootstrap: %v\n", err)
		os.Exit(1)
	}
	if *wait {
		st, err = pollSetupStatus(ctx, c, true, *interval, wantJSON, stdout)
		if err != nil {
			fmt.Fprintf(stderr, "Error: %v\n", err)
			os.Exit(1)
		}
	}
	if wantJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(st)
	} else {
		printSetupStatus(stdout, st)
	}
	if st.State == "failed" {
		os.Exit(1)
	}
}

func pollSetupStatus(ctx context.Context, c *client.DaemonClient, wait bool, interval time.Duration, quiet bool, w io.Writer) (*api.SetupStatus, error) {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	lastPrinted := map[string]string{}
	for {
		st, err := c.GetSetupStatus(ctx)
		if err != nil {
			return nil, err
		}
		if !wait || st.State == "ready" || st.State == "failed" || st.State == "skipped" {
			return st, nil
		}
		if !quiet {
			for _, step := range st.Steps {
				key := step.Status + "|" + step.Detail
				if lastPrinted[step.Name] != key && step.Status != "pending" {
					lastPrinted[step.Name] = key
					fmt.Fprintf(w, "  [%-7s] %-10s %s\n", strings.ToUpper(step.Status), step.Name, step.Detail)
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
	}
}

func printSetupStatus(w io.Writer, st *api.SetupStatus) {
	if st == nil {
		return
	}
	fmt.Fprintf(w, "Setup State:  %s (mode=%s)\n", st.State, st.Mode)
	fmt.Fprintf(w, "Data Dir:     %s\n", st.DataDir)
	fmt.Fprintf(w, "Images Dir:   %s\n", st.ImagesDir)
	fmt.Fprintf(w, "VMs Dir:      %s\n", st.VMsDir)
	fmt.Fprintf(w, "Database:     %s\n", st.DBPath)
	if st.SSHKeyPath != "" {
		fmt.Fprintf(w, "SSH Key:      %s\n", st.SSHKeyPath)
	}
	if st.Error != "" {
		fmt.Fprintf(w, "Error:        %s\n", st.Error)
	}
	if len(st.Steps) > 0 {
		fmt.Fprintln(w, "\nSteps:")
		for _, step := range st.Steps {
			detail := step.Detail
			if step.Error != "" {
				detail = step.Error
			}
			fmt.Fprintf(w, "  [%-7s] %-10s %s\n", strings.ToUpper(step.Status), step.Name, detail)
		}
	}
	if st.State == "running" {
		fmt.Fprintln(w, "\nBackground setup is in progress. Run `compute setup status --wait` to follow until ready.")
	} else if st.State == "failed" {
		if len(st.Logs) > 0 {
			fmt.Fprintln(w, "\nRecent Logs:")
			start := 0
			if len(st.Logs) > 10 {
				start = len(st.Logs) - 10
			}
			for _, line := range st.Logs[start:] {
				fmt.Fprintf(w, "  %s\n", line)
			}
		}
		fmt.Fprintln(w, "\nRetry with: compute setup retry")
	}
}
