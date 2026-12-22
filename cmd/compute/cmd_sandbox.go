package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/term"

	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/Rashid2G/compute/pkg/api"
)

// queuedVMReason returns the admission-queue reason for a VM, or "" when the
// VM is not queued (or the queue cannot be read).
func queuedVMReason(ctx context.Context, client *DaemonClient, vmID string) string {
	queue, err := client.GetQueue(ctx)
	if err != nil {
		return ""
	}
	for _, item := range queue.QueuedVMs {
		if item != nil && item.VMID == vmID {
			return item.Reason
		}
	}
	return ""
}

// printQueuedHint explains why a sandbox is waiting instead of booting.
func printQueuedHint(ctx context.Context, client *DaemonClient, v *db.VM) {
	reason := queuedVMReason(ctx, client, v.ID)
	if reason == "" {
		reason = "host capacity is insufficient for the requested resources"
	}
	fmt.Printf("  Queue reason:  %s\n", reason)
	fmt.Printf("  Hint:          stop a running sandbox or free host resources; for a smaller\n")
	fmt.Printf("                 request use --memory/--vcpus, then run 'compute sandbox start %s'\n", v.Name)
}

func resolveCreateRuntime(runtimeFlag string, microvm, fullVM, container bool, defaultRuntime string) (string, error) {
	shorthand := ""
	shorthandCount := 0
	if microvm {
		shorthand = "firecracker"
		shorthandCount++
	}
	if fullVM {
		shorthand = "qemu"
		shorthandCount++
	}
	if container {
		shorthand = "podman"
		shorthandCount++
	}
	if shorthandCount > 1 {
		return "", fmt.Errorf("flags --microvm, --full-vm, and --container are mutually exclusive")
	}

	explicit := strings.ToLower(strings.TrimSpace(runtimeFlag))
	if explicit != "" {
		switch explicit {
		case "firecracker", "qemu", "podman":
		default:
			return "", fmt.Errorf("invalid --runtime %q (expected 'firecracker', 'qemu', or 'podman')", runtimeFlag)
		}
	}
	if shorthand != "" && explicit != "" && shorthand != explicit {
		return "", fmt.Errorf("conflicting runtime flags: --runtime=%s conflicts with shorthand selecting %s", explicit, shorthand)
	}
	if explicit != "" {
		return explicit, nil
	}
	if shorthand != "" {
		return shorthand, nil
	}
	return defaultRuntime, nil
}

// Sandbox command implementation
func handleSandboxCommand(ctx context.Context, client *DaemonClient, args []string) {
	handleSandboxCommandWithDefaults(ctx, client, args, "")
}

func handleSandboxCommandWithDefaults(ctx context.Context, client *DaemonClient, args []string, defaultRuntime string) {
	isContainer := defaultRuntime == "podman"
	helpKey := "sandbox"
	if isContainer {
		helpKey = "container"
	}
	args, found, jsonVal := extractLeadingJSONFlag(args)
	if found {
		globalJSON = jsonVal
	}
	if printHelpIfRequested(helpKey, args) {
		return
	}
	if len(args) == 0 {
		fmt.Printf("%s\n\n", commandHelp[helpKey])
		return
	}
	if args[0] == "list" || args[0] == "ls" {
		listCmd := flag.NewFlagSet(helpKey+" list", flag.ContinueOnError)
		listCmd.SetOutput(os.Stderr)
		asJSON := listCmd.Bool("json", false, "Output list as JSON")
		runtimeFilter := listCmd.String("runtime", defaultRuntime, "Filter by runtime (firecracker, qemu, podman)")
		if err := listCmd.Parse(reorderFlagsFirst(args[1:], map[string]bool{"runtime": true})); err != nil {
			printCommandError("invalid list flags.", "Usage: compute "+helpKey+" list [--runtime <kind>] [--json]", helpKey)
		}
		vms, err := client.ListVMs(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error listing sandboxes: %v\n", err)
			os.Exit(1)
		}
		if filter := strings.ToLower(strings.TrimSpace(*runtimeFilter)); filter != "" {
			filtered := make([]*db.VM, 0, len(vms))
			for _, v := range vms {
				if strings.EqualFold(vmRuntimeLabel(v), filter) {
					filtered = append(filtered, v)
				}
			}
			vms = filtered
		}
		if shouldJSON(*asJSON) {
			if vms == nil {
				vms = []*db.VM{}
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			if err := enc.Encode(vms); err != nil {
				fmt.Fprintf(os.Stderr, "Error encoding JSON: %v\n", err)
				os.Exit(1)
			}
			return
		}
		if len(vms) == 0 {
			if isContainer {
				fmt.Println("No containers found. Create one with: compute container create --name <name> --image <image>")
			} else {
				fmt.Println("No sandboxes found. Create one with: compute sandbox create --name <name>")
			}
			return
		}
		writeSandboxList(os.Stdout, vms)
		return
	}

	sub := args[0]
	subArgs := args[1:]
	switch sub {
	case "create":
		createCmd := flag.NewFlagSet(helpKey+" create", flag.ExitOnError)
		name := createCmd.String("name", "", "Human-readable sandbox name")
		tier := createCmd.String("tier", "", "VM tier ('1vcpu', '2vcpu', '4vcpu')")
		vcpus := createCmd.Int("vcpus", 0, "Number of vCPUs: 1, 2, or 4")
		mem := createCmd.Int("memory", 0, "Memory size in MiB")
		disk := createCmd.Int("disk", 0, "Disk size in GiB or MiB")
		image := createCmd.String("image", "", "Base image name")
		template := createCmd.String("template", "", "Template name or ID")
		cloneFrom := createCmd.String("clone-from", "", "VM ID or name to clone persistent disk from")
		runtimeFlag := createCmd.String("runtime", "", "Runtime backend: 'firecracker', 'qemu', or 'podman'")
		microvmFlag := createCmd.Bool("microvm", false, "Shorthand for --runtime firecracker")
		fullVMFlag := createCmd.Bool("full-vm", false, "Shorthand for --runtime qemu")
		containerFlag := createCmd.Bool("container", false, "Shorthand for --runtime podman")
		uefiFlag := createCmd.Bool("uefi", false, "Enable UEFI boot (sets runtime_config.uefi=true)")
		isoFlag := createCmd.String("iso", "", "ISO image path (sets runtime_config.iso_path)")
		cmdOverride := createCmd.String("cmd", "", "Container command override (sets runtime_config.cmd)")
		networkFlag := createCmd.String("network", "", "Named shared network ID or name (sets network_id)")
		sshKey := createCmd.String("ssh-key", "", "SSH public key name or path")
		noSSHKey := createCmd.Bool("no-ssh-key", false, "Exclude the account's default SSH key from this sandbox")
		sshPassword := createCmd.String("ssh-password", "", "Optional SSH password for compute/root (min 8 chars; use '-' to read from stdin)")
		networkIsolation := createCmd.String("network-isolation", "", "Sandbox network isolation mode: 'account' (communicate with account sandboxes) or 'isolated' (own sandbox only)")
		isolated := createCmd.Bool("isolated", false, "Isolate this sandbox on its own network (shorthand for --network-isolation isolated)")
		protected := createCmd.Bool("protected", false, "Enable deletion protection")
		startupScript := createCmd.String("startup-script", "", "Bash startup script string, '-' to read from stdin, or path to script file")
		startupScriptFile := createCmd.String("startup-script-file", "", "Path to bash startup script file")
		buildCommand := createCmd.String("command", "", "Command to execute inside the sandbox on build/start")
		createCmd.StringVar(buildCommand, "build-command", "", "Alias for --command")
		execUser := createCmd.String("user", "compute", "User to run the build command as (default: compute)")
		startNow := createCmd.Bool("start", false, "Immediately boot/start the sandbox after creation")
		bootNow := createCmd.Bool("boot", false, "Alias for --start")
		asJSON := createCmd.Bool("json", false, "Output result as JSON")
		createCmd.Parse(reorderFlagsFirst(subArgs, map[string]bool{
			"name":                true,
			"tier":                true,
			"vcpus":               true,
			"memory":              true,
			"disk":                true,
			"image":               true,
			"template":            true,
			"clone-from":          true,
			"runtime":             true,
			"iso":                 true,
			"cmd":                 true,
			"network":             true,
			"ssh-key":             true,
			"ssh-password":        true,
			"network-isolation":   true,
			"startup-script":      true,
			"startup-script-file": true,
			"command":             true,
			"build-command":       true,
			"user":                true,
		}))
		if strings.TrimSpace(*name) == "" && createCmd.NArg() == 1 {
			*name = strings.TrimSpace(createCmd.Arg(0))
		}
		var explicitVCPUs, explicitMem, explicitDisk bool
		createCmd.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "vcpus":
				explicitVCPUs = true
			case "memory":
				explicitMem = true
			case "disk":
				explicitDisk = true
			}
		})
		if explicitVCPUs && *vcpus <= 0 {
			fmt.Fprintf(os.Stderr, "Error: invalid --vcpus %d: must be greater than 0\n", *vcpus)
			os.Exit(1)
		}
		if explicitMem && *mem <= 0 {
			fmt.Fprintf(os.Stderr, "Error: invalid --memory %d: must be greater than 0\n", *mem)
			os.Exit(1)
		}
		if explicitDisk && *disk <= 0 {
			fmt.Fprintf(os.Stderr, "Error: invalid --disk %d: must be greater than 0\n", *disk)
			os.Exit(1)
		}
		wantJSON := shouldJSON(*asJSON)

		resolvedRuntime, err := resolveCreateRuntime(*runtimeFlag, *microvmFlag, *fullVMFlag, *containerFlag, defaultRuntime)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}

		var runtimeConfig map[string]any
		setRuntimeCfg := func(k string, val any) {
			if runtimeConfig == nil {
				runtimeConfig = make(map[string]any)
			}
			runtimeConfig[k] = val
		}
		if *uefiFlag {
			setRuntimeCfg("uefi", true)
		}
		if iso := strings.TrimSpace(*isoFlag); iso != "" {
			setRuntimeCfg("iso_path", iso)
		}
		if cmdVal := strings.TrimSpace(*cmdOverride); cmdVal != "" {
			setRuntimeCfg("cmd", cmdVal)
		}

		isolatedSet := false
		createCmd.Visit(func(f *flag.Flag) {
			if f.Name == "isolated" {
				isolatedSet = true
			}
		})
		var isolatedPtr *bool
		if isolatedSet {
			val := *isolated
			isolatedPtr = &val
		}

		scriptContent := ""
		if strings.TrimSpace(*startupScriptFile) != "" {
			filePath := expandHome(strings.TrimSpace(*startupScriptFile))
			data, err := os.ReadFile(filePath)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error reading startup script file %s: %v\n", *startupScriptFile, err)
				os.Exit(1)
			}
			scriptContent = string(data)
		} else if strings.TrimSpace(*startupScript) != "" {
			candidate := strings.TrimSpace(*startupScript)
			if candidate == "-" {
				data, err := io.ReadAll(os.Stdin)
				if err != nil {
					fmt.Fprintf(os.Stderr, "Error reading startup script from stdin: %v\n", err)
					os.Exit(1)
				}
				scriptContent = string(data)
			} else if info, err := os.Stat(expandHome(candidate)); err == nil && !info.IsDir() {
				data, err := os.ReadFile(expandHome(candidate))
				if err != nil {
					fmt.Fprintf(os.Stderr, "Error reading startup script file %s: %v\n", candidate, err)
					os.Exit(1)
				}
				scriptContent = string(data)
			} else {
				scriptContent = *startupScript
			}
		}

		password := *sshPassword
		if password == "-" {
			data, err := io.ReadAll(os.Stdin)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error reading SSH password from stdin: %v\n", err)
				os.Exit(1)
			}
			password = strings.TrimRight(string(data), "\r\n")
		}
		// --ssh-key accepts a saved key name/ID, a literal public key, or a path
		// to a public key file. Files and literals are sent inline; names are
		// resolved by the daemon against the caller's account keys.
		sshKeyID := ""
		sshPublicKey := ""
		if strings.TrimSpace(*sshKey) != "" {
			candidate := strings.TrimSpace(*sshKey)
			if looksLikePublicKey(candidate) {
				sshPublicKey = candidate
			} else if data, err := os.ReadFile(expandHome(candidate)); err == nil && len(data) > 0 {
				sshPublicKey = strings.TrimSpace(string(data))
			} else {
				sshKeyID = candidate
			}
			if sshPublicKey != "" {
				if err := validatePublicKey(sshPublicKey); err != nil {
					fmt.Fprintf(os.Stderr, "Error reading SSH key %s: %v\n", candidate, err)
					os.Exit(1)
				}
			}
		}
		v, err := client.CreateVM(ctx, vm.CreateRequest{
			Name:             *name,
			Tier:             *tier,
			VCPUs:            *vcpus,
			MemoryMB:         *mem,
			DiskMB:           *disk,
			Image:            *image,
			Template:         *template,
			CloneFrom:        *cloneFrom,
			Runtime:          resolvedRuntime,
			RuntimeConfig:    runtimeConfig,
			NetworkID:        strings.TrimSpace(*networkFlag),
			SSHKeyID:         sshKeyID,
			SSHPublicKey:     sshPublicKey,
			SSHNoDefaultKey:  *noSSHKey,
			SSHPassword:      password,
			Protected:        protected,
			StartupScript:    scriptContent,
			Command:          *buildCommand,
			ExecUser:         *execUser,
			NetworkIsolation: *networkIsolation,
			Isolated:         isolatedPtr,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error creating sandbox: %v\n", err)
			os.Exit(1)
		}
		if !wantJSON {
			protMsg := ""
			if v.Protected {
				protMsg = " [protected]"
			}
			netMode := v.NetworkIsolation
			if netMode == "" {
				netMode = db.NetworkIsolationAccount
			}
			rtLabel := v.Runtime
			if rtLabel == "" {
				rtLabel = resolvedRuntime
			}
			if rtLabel == "" {
				rtLabel = "firecracker"
			}
			fmt.Printf("Sandbox Created: ID=%s Name=%s Runtime=%s IP=%s Status=%s Network=%s%s (vCPUs=%d, RAM=%dMB)\n",
				v.ID, v.Name, rtLabel, v.IPAddress, v.Status, netMode, protMsg, v.VCPUs, v.MemoryMB)
			if v.NetworkID != "" {
				fmt.Printf("Network ID:      %s\n", v.NetworkID)
			}
			if v.SSHPasswordEnabled {
				fmt.Println("SSH auth:        password enabled for compute and root (embedded public keys also accepted)")
			} else {
				fmt.Println("SSH auth:        public key only (no SSH password configured)")
			}
			if v.StartupScript != "" {
				fmt.Printf("Startup script:  configured (%d bytes bash script)\n", len(v.StartupScript))
			}
		}

		if *startNow || *bootNow {
			if !wantJSON {
				fmt.Printf("Booting sandbox %s...\n", v.Name)
			}
			runningVM, err := client.RunVM(ctx, v.ID)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error booting sandbox %s: %v\n", v.Name, err)
				os.Exit(1)
			}
			v = runningVM
			if !wantJSON {
				fmt.Printf("Sandbox Started: ID=%s Name=%s IP=%s Status=%s\n",
					v.ID, v.Name, v.IPAddress, v.Status)
				if v.Status == db.StatusQueued {
					printQueuedHint(ctx, client, v)
				}
			}
		}

		if *buildCommand != "" {
			if !(*startNow || *bootNow) {
				if !wantJSON {
					fmt.Printf("Booting sandbox %s for build command execution...\n", v.Name)
				}
				runningVM, err := client.RunVM(ctx, v.ID)
				if err != nil {
					fmt.Fprintf(os.Stderr, "Error booting sandbox %s: %v\n", v.Name, err)
					os.Exit(1)
				}
				v = runningVM
				if !wantJSON {
					fmt.Printf("Sandbox Started: ID=%s Name=%s IP=%s Status=%s\n",
						v.ID, v.Name, v.IPAddress, v.Status)
				}
			}
			if !wantJSON {
				fmt.Printf("Executing build command on %s (%s):\n", v.Name, *buildCommand)
			}
			exitCode := 0
			streamErr := ""
			err := client.ExecVMStream(ctx, v.ID, vm.ExecRequest{
				Command: *buildCommand,
				User:    *execUser,
			}, func(ev vm.ExecStreamEvent) error {
				if ev.Data != "" {
					if ev.Stream == "stderr" || wantJSON {
						fmt.Fprint(os.Stderr, ev.Data)
					} else {
						fmt.Fprint(os.Stdout, ev.Data)
					}
				}
				if ev.Error != "" {
					streamErr = ev.Error
				}
				if ev.ExitCode != nil {
					exitCode = *ev.ExitCode
				}
				return nil
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "Build command error: %v\n", err)
				os.Exit(1)
			}
			if streamErr != "" {
				fmt.Fprintf(os.Stderr, "Build command error: %s\n", streamErr)
			}
			if exitCode != 0 {
				fmt.Fprintf(os.Stderr, "Build command exited with code %d\n", exitCode)
				os.Exit(exitCode)
			}
			if !wantJSON {
				fmt.Printf("Build command completed successfully (exit 0).\n")
			}
		}

		if wantJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			if err := enc.Encode(v); err != nil {
				fmt.Fprintf(os.Stderr, "Error encoding JSON: %v\n", err)
				os.Exit(1)
			}
		}

	case "start", "run":
		startFS := flag.NewFlagSet(helpKey+" start", flag.ContinueOnError)
		startFS.SetOutput(os.Stderr)
		asJSON := startFS.Bool("json", false, "Output result as JSON")
		if err := startFS.Parse(reorderFlagsFirst(subArgs, nil)); err != nil {
			os.Exit(1)
		}
		if startFS.NArg() < 1 {
			printCommandError("missing required argument for 'sandbox start'.", "Usage: compute sandbox start <name|id|pattern>... [--json]", "sandbox")
		}
		targets, err := resolveSandboxTargets(ctx, client, startFS.Args())
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error resolving sandbox targets: %v\n", err)
			os.Exit(1)
		}
		var wg sync.WaitGroup
		type startResult struct {
			v   *db.VM
			err error
			id  string
		}
		results := make([]startResult, len(targets))
		for i, id := range targets {
			wg.Add(1)
			go func(idx int, targetID string) {
				defer wg.Done()
				v, err := client.RunVM(ctx, targetID)
				results[idx] = startResult{v: v, err: err, id: targetID}
			}(i, id)
		}
		wg.Wait()
		hasErr := false
		started := make([]*db.VM, 0, len(results))
		for _, res := range results {
			if res.err != nil {
				fmt.Fprintf(os.Stderr, "Error starting sandbox %s: %v\n", res.id, res.err)
				hasErr = true
			} else if res.v != nil {
				started = append(started, res.v)
				if !shouldJSON(*asJSON) {
					fmt.Printf("Sandbox Started: ID=%s Name=%s IP=%s Status=%s", res.v.ID, res.v.Name, res.v.IPAddress, res.v.Status)
					if res.v.PID > 0 {
						fmt.Printf(" PID=%d", res.v.PID)
					}
					fmt.Println()
				}
			}
		}
		if shouldJSON(*asJSON) {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			if len(started) == 1 && !hasErr {
				_ = enc.Encode(started[0])
			} else {
				_ = enc.Encode(started)
			}
		}
		if hasErr {
			os.Exit(1)
		}

	case "stop":
		stopFS := flag.NewFlagSet(helpKey+" stop", flag.ContinueOnError)
		stopFS.SetOutput(os.Stderr)
		asJSON := stopFS.Bool("json", false, "Output result as JSON")
		if err := stopFS.Parse(reorderFlagsFirst(subArgs, nil)); err != nil {
			os.Exit(1)
		}
		if stopFS.NArg() < 1 {
			printCommandError("missing required argument for 'sandbox stop'.", "Usage: compute sandbox stop <name|id|pattern>... [--json]", "sandbox")
		}
		targets, err := resolveSandboxTargets(ctx, client, stopFS.Args())
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error resolving sandbox targets: %v\n", err)
			os.Exit(1)
		}
		var wg sync.WaitGroup
		type stopResult struct {
			v   *db.VM
			err error
			id  string
		}
		results := make([]stopResult, len(targets))
		for i, id := range targets {
			wg.Add(1)
			go func(idx int, targetID string) {
				defer wg.Done()
				v, err := client.StopVM(ctx, targetID)
				results[idx] = stopResult{v: v, err: err, id: targetID}
			}(i, id)
		}
		wg.Wait()
		hasErr := false
		stopped := make([]*db.VM, 0, len(results))
		for _, res := range results {
			if res.err != nil {
				fmt.Fprintf(os.Stderr, "Error stopping sandbox %s: %v\n", res.id, res.err)
				hasErr = true
			} else if res.v != nil {
				stopped = append(stopped, res.v)
				if !shouldJSON(*asJSON) {
					fmt.Printf("Sandbox Stopped: ID=%s Name=%s Status=%s\n", res.v.ID, res.v.Name, res.v.Status)
				}
			}
		}
		if shouldJSON(*asJSON) {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			if len(stopped) == 1 && !hasErr {
				_ = enc.Encode(stopped[0])
			} else {
				_ = enc.Encode(stopped)
			}
		}
		if hasErr {
			os.Exit(1)
		}

	case "pause", "save-state", "snapshot":
		snapFS := flag.NewFlagSet(helpKey+" save-state", flag.ContinueOnError)
		snapFS.SetOutput(os.Stderr)
		asJSON := snapFS.Bool("json", false, "Output result as JSON")
		if err := snapFS.Parse(reorderFlagsFirst(subArgs, nil)); err != nil {
			os.Exit(1)
		}
		if snapFS.NArg() < 1 {
			printCommandError("missing required argument for 'sandbox save-state'.", "Usage: compute sandbox save-state <name|id> [--json]", "sandbox")
		}
		targets, err := resolveSandboxTargets(ctx, client, snapFS.Args()[:1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error resolving sandbox target: %v\n", err)
			os.Exit(1)
		}
		v, err := client.SaveState(ctx, targets[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error saving sandbox state: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(v)
			return
		}
		fmt.Printf("Sandbox Snapshot Saved: ID=%s Name=%s Status=%s Snapshot=%s\n",
			v.ID, v.Name, v.Status, v.SnapshotPath)

	case "resume":
		resFS := flag.NewFlagSet(helpKey+" resume", flag.ContinueOnError)
		resFS.SetOutput(os.Stderr)
		asJSON := resFS.Bool("json", false, "Output result as JSON")
		if err := resFS.Parse(reorderFlagsFirst(subArgs, nil)); err != nil {
			os.Exit(1)
		}
		if resFS.NArg() < 1 {
			printCommandError("missing required argument for 'sandbox resume'.", "Usage: compute sandbox resume <name|id> [--json]", "sandbox")
		}
		targets, err := resolveSandboxTargets(ctx, client, resFS.Args()[:1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error resolving sandbox target: %v\n", err)
			os.Exit(1)
		}
		v, err := client.ResumeVM(ctx, targets[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error resuming sandbox: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(v)
			return
		}
		fmt.Printf("Sandbox Resumed: ID=%s Name=%s Status=%s\n", v.ID, v.Name, v.Status)

	case "delete", "rm":
		delFS := flag.NewFlagSet(helpKey+" delete", flag.ContinueOnError)
		delFS.SetOutput(os.Stderr)
		asJSON := delFS.Bool("json", false, "Output result as JSON")
		forceDelete := delFS.Bool("force", false, "Force deletion (stop/unprotect if needed)")
		delFS.BoolVar(forceDelete, "f", false, "Shorthand for --force")
		if err := delFS.Parse(reorderFlagsFirst(subArgs, nil)); err != nil {
			os.Exit(1)
		}
		_ = *forceDelete
		if delFS.NArg() < 1 {
			printCommandError("missing required argument for 'sandbox delete'.", "Usage: compute sandbox delete <name|id|pattern>... [--force] [--json]", "sandbox")
		}
		targets, err := resolveSandboxTargets(ctx, client, delFS.Args())
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error resolving sandbox targets: %v\n", err)
			os.Exit(1)
		}
		var wg sync.WaitGroup
		type deleteResult struct {
			err error
			id  string
		}
		results := make([]deleteResult, len(targets))
		for i, id := range targets {
			wg.Add(1)
			go func(idx int, targetID string) {
				defer wg.Done()
				err := client.DeleteVM(ctx, targetID)
				results[idx] = deleteResult{err: err, id: targetID}
			}(i, id)
		}
		wg.Wait()
		hasErr := false
		deleted := make([]string, 0, len(results))
		for _, res := range results {
			if res.err != nil {
				fmt.Fprintf(os.Stderr, "Error deleting sandbox %s: %v\n", res.id, res.err)
				hasErr = true
			} else {
				deleted = append(deleted, res.id)
				if !shouldJSON(*asJSON) {
					fmt.Printf("Sandbox Deleted: ID=%s\n", res.id)
				}
			}
		}
		if shouldJSON(*asJSON) {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			if len(deleted) == 1 && !hasErr {
				_ = enc.Encode(map[string]string{"status": "deleted", "id": deleted[0]})
			} else {
				_ = enc.Encode(map[string]interface{}{"status": "deleted", "ids": deleted})
			}
		}
		if hasErr {
			os.Exit(1)
		}

	case "exec":
		handleExecCommand(ctx, client, subArgs)

	case "ssh":
		handleSandboxSSH(context.Background(), client, subArgs)

	case "console":
		handleSandboxConsole(context.Background(), client, subArgs)

	case "info", "inspect", "show":
		infoFS := flag.NewFlagSet(helpKey+" info", flag.ContinueOnError)
		infoFS.SetOutput(os.Stderr)
		asJSON := infoFS.Bool("json", false, "Output result as JSON")
		if err := infoFS.Parse(reorderFlagsFirst(subArgs, nil)); err != nil {
			os.Exit(1)
		}
		if infoFS.NArg() < 1 {
			printCommandError("missing required sandbox name or ID.", "Usage: compute sandbox info <name|id|hostname> [--json]", helpKey)
		}
		v, err := resolveSandboxReference(ctx, client, infoFS.Arg(0))
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error inspecting sandbox: %v\n", err)
			os.Exit(1)
		}
		if shouldJSON(*asJSON) {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			if err := enc.Encode(v); err != nil {
				fmt.Fprintf(os.Stderr, "Error encoding JSON: %v\n", err)
				os.Exit(1)
			}
			return
		}
		fmt.Printf("Sandbox %s:\n", v.Name)
		fmt.Printf("  ID:            %s\n", v.ID)
		fmt.Printf("  Runtime:       %s\n", vmRuntimeLabel(v))
		fmt.Printf("  Status:        %s\n", v.Status)
		fmt.Printf("  vCPUs:         %d\n", v.VCPUs)
		fmt.Printf("  Memory:        %d MB\n", v.MemoryMB)
		fmt.Printf("  IP Address:    %s\n", v.IPAddress)
		if v.NetworkID != "" {
			fmt.Printf("  Network ID:    %s\n", v.NetworkID)
		}
		if v.PublicIP != "" {
			fmt.Printf("  Public IP:     %s\n", v.PublicIP)
		}
		if v.TailnetIP != "" {
			fmt.Printf("  Tailnet IP:    %s\n", v.TailnetIP)
		} else if v.TailscaleEnabled {
			fmt.Printf("  Tailnet:       provisioning in progress\n")
		}
		for _, line := range sandboxAccessLines(sandboxAccessForVM(v, "compute", 0)) {
			fmt.Println(line)
		}
		if v.SSHPasswordEnabled {
			fmt.Printf("  SSH auth:      password enabled for compute and root\n")
		} else {
			fmt.Printf("  SSH auth:      public key only\n")
		}
		netMode := v.NetworkIsolation
		if netMode == "" {
			netMode = db.NetworkIsolationAccount
		}
		if netMode == db.NetworkIsolationIsolated {
			fmt.Printf("  Network:       isolated (own sandbox only)\n")
		} else {
			fmt.Printf("  Network:       account (can communicate with all account sandboxes)\n")
		}
		fmt.Printf("  Protected:     %t\n", v.Protected)
		if v.StartupScript != "" {
			fmt.Printf("  Startup Script: configured (%d bytes bash script)\n", len(v.StartupScript))
		}
		fmt.Printf("  Created:       %s\n", v.CreatedAt.Format(time.RFC3339))
		if v.Status == db.StatusQueued {
			printQueuedHint(ctx, client, v)
		}

	case "url":
		handleSandboxURL(ctx, client, subArgs)

	case "expose":
		handleExposeCommand(ctx, client, subArgs)

	case "ports":
		handlePortsCommand(ctx, client, subArgs)

	case "unexpose":
		handleUnexposeCommand(ctx, client, subArgs)

	case "protect":
		if len(subArgs) < 1 {
			printCommandError("missing required sandbox name or ID.", "Usage: compute sandbox protect <name|id>", "sandbox")
		}
		targetID := subArgs[0]
		v, err := client.ProtectVM(ctx, targetID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error enabling protection for sandbox %s: %v\n", targetID, err)
			os.Exit(1)
		}
		fmt.Printf("Sandbox %s: deletion protection enabled\n", v.Name)

	case "unprotect":
		if len(subArgs) < 1 {
			printCommandError("missing required sandbox name or ID.", "Usage: compute sandbox unprotect <name|id>", "sandbox")
		}
		targetID := subArgs[0]
		v, err := client.UnprotectVM(ctx, targetID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error disabling protection for sandbox %s: %v\n", targetID, err)
			os.Exit(1)
		}
		fmt.Printf("Sandbox %s: deletion protection disabled\n", v.Name)

	case "network-isolation":
		if len(subArgs) < 2 {
			printCommandError("missing required sandbox or mode.", "Usage: compute sandbox network-isolation <name|id> <account|isolated>", "sandbox")
		}
		targetRef, err := resolveSandboxReference(ctx, client, subArgs[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error resolving sandbox %s: %v\n", subArgs[0], err)
			os.Exit(1)
		}
		mode, ok := db.NormalizeNetworkIsolation(subArgs[1])
		if !ok {
			printCommandError(fmt.Sprintf("invalid network isolation mode %q (expected 'account' or 'isolated').", subArgs[1]), "Usage: compute sandbox network-isolation <name|id> <account|isolated>", "sandbox")
		}
		updated, err := client.SetVMNetworkIsolation(ctx, targetRef.ID, mode)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error updating network isolation for sandbox %s: %v\n", subArgs[0], err)
			os.Exit(1)
		}
		fmt.Printf("Sandbox %s: network isolation set to %s\n", updated.Name, updated.NetworkIsolation)

	case "migrate":
		handleSandboxMigrateCommand(ctx, client, subArgs)

	case "images", "image":
		handleImageCommand(ctx, client, append([]string{"list"}, subArgs...))

	case "templates", "template":
		handleTemplateCommand(ctx, client, append([]string{"list"}, subArgs...))

	case "file", "files":
		handleSandboxFileCommand(ctx, client, subArgs)

	case "cp":
		handleSandboxCpCommand(ctx, client, subArgs)

	case "process", "processes", "ps":
		handleSandboxProcessCommand(ctx, client, subArgs)

	default:
		printCommandError(fmt.Sprintf("unknown %s command '%s'.", helpKey, sub), "", helpKey)
	}
}

func handleSandboxMigrateCommand(ctx context.Context, client *DaemonClient, args []string) {
	fs := flag.NewFlagSet("sandbox migrate", flag.ExitOnError)
	targetWorker := fs.String("worker", "", "Destination worker node ID or name")
	targetPool := fs.String("pool", "", "Destination worker pool ID or name")
	startFlag := fs.Bool("start", false, "Start sandbox on target after migration (defaults to keeping current run state)")
	asJSON := fs.Bool("json", false, "Output result as JSON")
	_ = fs.Parse(reorderFlagsFirst(args, map[string]bool{
		"worker": true,
		"pool":   true,
	}))
	if fs.NArg() < 1 {
		printCommandError("missing required sandbox name or ID.", "Usage: compute sandbox migrate <name|id> [--worker <id|name>] [--pool <id|name>] [--start=true|false] [--json]", "sandbox")
	}

	targetRef, err := resolveSandboxReference(ctx, client, fs.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error resolving sandbox %s: %v\n", fs.Arg(0), err)
		os.Exit(1)
	}

	var startPtr *bool
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "start" {
			val := *startFlag
			startPtr = &val
		}
	})

	migCtx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	migrated, err := client.MigrateVM(migCtx, targetRef.ID, api.MigrateVMRequest{
		TargetWorkerID: resolveWorkerID(ctx, client, *targetWorker),
		TargetPoolID:   resolvePoolID(ctx, client, *targetPool),
		Start:          startPtr,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error migrating sandbox %s: %v\n", targetRef.ID, err)
		os.Exit(1)
	}
	if shouldJSON(*asJSON) {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(migrated)
		return
	}
	fmt.Printf("Sandbox %s (%s): migrated to worker %s (pool=%s status=%s)\n",
		migrated.Name, migrated.ID, migrated.WorkerID, migrated.PoolID, migrated.Status)
}

func printConsoleUsage() {
	fmt.Fprintf(os.Stderr, "Usage: compute [vm|sandbox|container] console <name|id|hostname>\n\n")
	fmt.Fprintf(os.Stderr, "Attach to a sandbox's interactive console via WebSocket (/api/v1/vms/<id>/console).\n")
}

func readWSDialError(resp *http.Response, err error) string {
	if resp != nil && resp.Body != nil {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if readErr == nil && len(body) > 0 {
			var errObj struct {
				Error string `json:"error"`
			}
			if json.Unmarshal(body, &errObj) == nil && strings.TrimSpace(errObj.Error) != "" {
				return strings.TrimSpace(errObj.Error)
			}
			if trimmed := strings.TrimSpace(string(body)); trimmed != "" {
				return trimmed
			}
		}
	}
	if err != nil {
		return err.Error()
	}
	return "unknown error"
}

func handleSandboxConsole(ctx context.Context, client *DaemonClient, args []string) {
	if len(args) < 1 {
		printCommandError("missing sandbox target for console.", "Usage: compute [vm|sandbox|container] console <name|id|hostname>", "console")
	}
	var target string
	for _, arg := range args {
		if arg == "-h" || arg == "--help" || arg == "help" {
			printConsoleUsage()
			return
		}
		if strings.HasPrefix(arg, "-") {
			printCommandError(fmt.Sprintf("unknown console flag %q.", arg), "Usage: compute [vm|sandbox|container] console <name|id|hostname>", "console")
		}
		if target == "" {
			target = arg
			continue
		}
		printCommandError(fmt.Sprintf("unexpected argument %q for console.", arg), "Usage: compute [vm|sandbox|container] console <name|id|hostname>", "console")
	}
	if target == "" {
		printCommandError("missing sandbox target for console.", "Usage: compute [vm|sandbox|container] console <name|id|hostname>", "console")
	}

	quickCtx, quickCancel := context.WithTimeout(ctx, 10*time.Second)
	v, err := resolveSandboxReference(quickCtx, client, target)
	quickCancel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error getting sandbox %s: %v\n", target, err)
		os.Exit(1)
	}
	if !v.Status.IsActiveRunning() && v.Status != db.StatusPaused {
		fmt.Fprintf(os.Stderr, "Sandbox '%s' is not running (status: %s). Start it with: compute sandbox start %s\n", v.Name, v.Status, v.Name)
		os.Exit(1)
	}

	connectSandboxConsole(ctx, client, v)
}

func formatConsoleConflictMessage(name, detail string, fromSSH bool) string {
	tip := fmt.Sprintf("Tip: ensure the sandbox is running and supports console attach (or try 'compute ssh %s').", name)
	if fromSSH {
		tip = fmt.Sprintf("Tip: ensure the sandbox and its worker are online, or try 'compute ssh --force-ssh %s' or 'compute exec %s -- /bin/sh'.", name, name)
	}
	return fmt.Sprintf("Console unavailable for '%s' (HTTP 409 Conflict): %s\n%s\n", name, detail, tip)
}

func formatConsoleNotImplementedMessage(name, runtimeLabel, detail string, fromSSH bool) string {
	tip := fmt.Sprintf("Tip: use 'compute ssh %s' to connect instead.", name)
	if fromSSH {
		tip = fmt.Sprintf("Tip: try 'compute ssh --force-ssh %s' or 'compute exec %s -- /bin/sh' instead.", name, name)
	}
	return fmt.Sprintf("Interactive console is not supported for sandbox '%s' (runtime=%s, HTTP 501 Not Implemented): %s\n%s\n", name, runtimeLabel, detail, tip)
}

func connectSandboxConsole(ctx context.Context, client *DaemonClient, v *db.VM) {
	connectSandboxConsoleWithOpts(ctx, client, v, false)
}

func connectSandboxConsoleWithOpts(ctx context.Context, client *DaemonClient, v *db.VM, fromSSH bool) {
	canonicalID := v.InternalID
	if canonicalID == "" {
		canonicalID = v.ID
	}

	isTerminal := term.IsTerminal(int(os.Stdin.Fd()))
	query := url.Values{}
	if isTerminal {
		if w, h, err := term.GetSize(int(os.Stdout.Fd())); err == nil && w > 0 && h > 0 {
			query.Set("cols", strconv.Itoa(w))
			query.Set("rows", strconv.Itoa(h))
		}
		if termEnv := os.Getenv("TERM"); termEnv != "" {
			query.Set("term", termEnv)
		} else {
			query.Set("term", "xterm-256color")
		}
	}

	wsCtx, wsCancel := context.WithCancel(ctx)
	defer wsCancel()

	wsConn, resp, err := client.DialConsoleWebSocket(wsCtx, canonicalID, query)
	if err != nil {
		detail := readWSDialError(resp, err)
		if resp != nil {
			switch resp.StatusCode {
			case http.StatusConflict:
				fmt.Fprint(os.Stderr, formatConsoleConflictMessage(v.Name, detail, fromSSH))
				os.Exit(1)
			case http.StatusNotImplemented:
				fmt.Fprint(os.Stderr, formatConsoleNotImplementedMessage(v.Name, vmRuntimeLabel(v), detail, fromSSH))
				os.Exit(1)
			}
		}
		fmt.Fprintf(os.Stderr, "Error connecting to sandbox console via daemon: %s\n", detail)
		os.Exit(1)
	}
	defer wsConn.Close(websocket.StatusNormalClosure, "client exit")

	var oldState *term.State
	if isTerminal {
		oldState, err = term.MakeRaw(int(os.Stdin.Fd()))
		if err == nil {
			defer term.Restore(int(os.Stdin.Fd()), oldState)
		}
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigCh)
	go func() {
		select {
		case <-sigCh:
			if oldState != nil {
				_ = term.Restore(int(os.Stdin.Fd()), oldState)
			}
			_ = wsConn.Close(websocket.StatusNormalClosure, "interrupted")
			os.Exit(130)
		case <-wsCtx.Done():
		}
	}()

	if isTerminal {
		winchCh := make(chan os.Signal, 1)
		notifyWinch(winchCh)
		go func() {
			for {
				select {
				case <-winchCh:
					if w, h, err := term.GetSize(int(os.Stdout.Fd())); err == nil && w > 0 && h > 0 {
						resizeMsg, _ := json.Marshal(map[string]interface{}{
							"type": "resize",
							"cols": w,
							"rows": h,
						})
						_ = wsConn.Write(wsCtx, websocket.MessageText, resizeMsg)
					}
				case <-wsCtx.Done():
					return
				}
			}
		}()
	}

	go func() {
		buf := make([]byte, 4096)
		for {
			n, rErr := os.Stdin.Read(buf)
			if n > 0 {
				if wErr := wsConn.Write(wsCtx, websocket.MessageBinary, buf[:n]); wErr != nil {
					return
				}
			}
			if rErr != nil {
				return
			}
		}
	}()

	exitCode := 0
	gotExit := false
	for {
		msgType, data, rErr := wsConn.Read(wsCtx)
		if rErr != nil {
			if !gotExit && websocket.CloseStatus(rErr) != websocket.StatusNormalClosure {
				exitCode = 255
			}
			break
		}
		if msgType == websocket.MessageText && len(data) > 0 && data[0] == '{' {
			var ctrl struct {
				Type string `json:"type"`
				Code int    `json:"code"`
			}
			if jErr := json.Unmarshal(data, &ctrl); jErr == nil && ctrl.Type == "exit" {
				exitCode = ctrl.Code
				gotExit = true
				continue
			}
		}
		_, _ = os.Stdout.Write(data)
	}

	wsCancel()
	_ = wsConn.CloseNow()
	if oldState != nil {
		_ = term.Restore(int(os.Stdin.Fd()), oldState)
		oldState = nil
	}
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

func printSSHUsage() {
	fmt.Fprintf(os.Stderr, "Usage: compute [sandbox] ssh [options] [user@]<name|id|hostname> [-- <cmd...> ]\n\n")
	fmt.Fprintf(os.Stderr, "Connect to sandbox SSH via WebSocket connection through the daemon.\n\n")
	fmt.Fprintf(os.Stderr, "Options:\n")
	fmt.Fprintf(os.Stderr, "  -u, --user <username>       SSH user (default: compute)\n")
	fmt.Fprintf(os.Stderr, "      --proxy, --stdio        Run in raw stream mode bridging stdin/stdout (OpenSSH ProxyCommand)\n")
	fmt.Fprintf(os.Stderr, "      --force-ssh             Force SSH even for Podman container sandboxes\n")
	fmt.Fprintf(os.Stderr, "  -p, --password <password>   SSH password\n")
	fmt.Fprintf(os.Stderr, "  -t                          Force pseudo-terminal allocation\n")
	fmt.Fprintf(os.Stderr, "  -T                          Disable pseudo-terminal allocation\n")
}

func handleSandboxSSH(ctx context.Context, client *DaemonClient, args []string) {
	if len(args) < 1 {
		printCommandError("missing sandbox target for SSH.", "Usage: compute [sandbox] ssh [options] [user@]<name|id|hostname> [-- <cmd...> ]", "ssh")
	}

	var user string
	var target string
	var password string
	var forcePTY bool
	var disablePTY bool
	var forceSSH bool
	var proxyMode bool
	var command []string

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			command = args[i+1:]
			break
		}
		if arg == "-h" || arg == "--help" {
			printSSHUsage()
			return
		}
		if arg == "--proxy" || arg == "--stdio" {
			proxyMode = true
			continue
		}
		if arg == "--force-ssh" {
			forceSSH = true
			continue
		}
		if arg == "-u" || arg == "--user" {
			if i+1 < len(args) {
				user = args[i+1]
				i++
				continue
			}
		}
		if strings.HasPrefix(arg, "--user=") {
			user = strings.TrimPrefix(arg, "--user=")
			continue
		}
		if arg == "-p" || arg == "--password" {
			if i+1 < len(args) {
				password = args[i+1]
				i++
				continue
			}
		}
		if strings.HasPrefix(arg, "--password=") {
			password = strings.TrimPrefix(arg, "--password=")
			continue
		}
		if arg == "-t" {
			forcePTY = true
			continue
		}
		if arg == "-T" {
			disablePTY = true
			continue
		}
		if strings.HasPrefix(arg, "-") {
			if (arg == "-i" || arg == "-o") && i+1 < len(args) {
				i++
			}
			continue
		}
		if target == "" {
			target = arg
			continue
		}
		command = args[i:]
		break
	}

	if target == "" {
		printCommandError("missing sandbox target for SSH.", "Usage: compute [sandbox] ssh [options] [user@]<name|id|hostname> [-- <cmd...> ]", "ssh")
	}

	vmID := target
	if strings.Contains(target, "@") {
		parts := strings.SplitN(target, "@", 2)
		if user == "" {
			user = parts[0]
		}
		vmID = parts[1]
	}
	if user == "" {
		user = "compute"
	}

	quickCtx, quickCancel := context.WithTimeout(ctx, 10*time.Second)
	v, err := resolveSandboxReference(quickCtx, client, vmID)
	quickCancel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error getting sandbox %s: %v\n", vmID, err)
		os.Exit(1)
	}

	if !v.Status.IsActiveRunning() && v.Status != db.StatusPaused {
		fmt.Fprintf(os.Stderr, "Sandbox '%s' is not running (status: %s). Start it with: compute sandbox start %s\n", v.Name, v.Status, v.Name)
		os.Exit(1)
	}

	if strings.EqualFold(strings.TrimSpace(v.Runtime), "podman") && !forceSSH && !proxyMode && len(command) == 0 {
		fmt.Fprintf(os.Stderr, "Connecting to container %s via console PTY (use --force-ssh for SSH)...\n", v.Name)
		connectSandboxConsoleWithOpts(ctx, client, v, true)
		return
	}

	canonicalID := v.InternalID
	if canonicalID == "" {
		canonicalID = v.ID
	}

	if proxyMode {
		query := url.Values{}
		query.Set("stream", "raw")
		query.Set("mode", "stdio")
		if user != "" {
			query.Set("user", user)
		}
		if len(command) > 0 {
			if p, convErr := strconv.Atoi(strings.TrimSpace(command[0])); convErr == nil && p > 0 && p <= 65535 {
				query.Set("port", strconv.Itoa(p))
			}
		}

		wsCtx, wsCancel := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer wsCancel()

		wsConn, err := client.DialSSHWebSocket(wsCtx, canonicalID, query)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error connecting to sandbox SSH via daemon: %v\n", err)
			os.Exit(1)
		}
		defer wsConn.CloseNow()

		go func() {
			<-wsCtx.Done()
			_ = wsConn.CloseNow()
		}()

		// Stdin -> WebSocket
		go func() {
			buf := make([]byte, 32768)
			for {
				n, rErr := os.Stdin.Read(buf)
				if n > 0 {
					if wErr := wsConn.Write(wsCtx, websocket.MessageBinary, buf[:n]); wErr != nil {
						return
					}
				}
				if rErr != nil {
					_ = wsConn.Close(websocket.StatusNormalClosure, "stdin EOF")
					return
				}
			}
		}()

		// WebSocket -> Stdout
		for {
			_, data, rErr := wsConn.Read(wsCtx)
			if rErr != nil {
				break
			}
			if len(data) > 0 {
				if _, wErr := os.Stdout.Write(data); wErr != nil {
					break
				}
			}
		}

		interrupted := wsCtx.Err() != nil && ctx.Err() == nil
		wsCancel()
		if interrupted {
			os.Exit(130)
		}
		return
	}

	isTerminal := term.IsTerminal(int(os.Stdin.Fd()))
	usePTY := isTerminal
	if len(command) > 0 {
		usePTY = false
	}
	if forcePTY {
		usePTY = true
	} else if disablePTY {
		usePTY = false
	}

	cols := 80
	rows := 24
	if isTerminal {
		if w, h, err := term.GetSize(int(os.Stdout.Fd())); err == nil && w > 0 && h > 0 {
			cols = w
			rows = h
		}
	}

	query := url.Values{}
	query.Set("user", user)
	query.Set("cols", strconv.Itoa(cols))
	query.Set("rows", strconv.Itoa(rows))
	if termEnv := os.Getenv("TERM"); termEnv != "" {
		query.Set("term", termEnv)
	} else {
		query.Set("term", "xterm-256color")
	}
	if len(command) > 0 {
		query.Set("cmd", strings.Join(command, " "))
	}
	if usePTY {
		query.Set("pty", "true")
	} else {
		query.Set("pty", "false")
	}
	if password != "" {
		query.Set("password", password)
	}
	if forceSSH {
		query.Set("force_ssh", "true")
	}

	sigCtx, sigStop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer sigStop()
	wsCtx, wsCancel := context.WithCancel(sigCtx)
	defer wsCancel()

	wsConn, err := client.DialSSHWebSocket(wsCtx, canonicalID, query)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error connecting to sandbox SSH via daemon: %v\n", err)
		os.Exit(1)
	}
	defer wsConn.CloseNow()

	var oldState *term.State
	if isTerminal && usePTY {
		oldState, err = term.MakeRaw(int(os.Stdin.Fd()))
		if err == nil {
			defer term.Restore(int(os.Stdin.Fd()), oldState)
		}
	}

	sshDone := make(chan struct{})
	defer close(sshDone)
	go func() {
		select {
		case <-sigCtx.Done():
			// defer close(sshDone) runs before defer sigStop(), which cancels
			// sigCtx on normal return; avoid exiting 130 if the command already finished.
			select {
			case <-sshDone:
				return
			default:
			}
			if oldState != nil {
				_ = term.Restore(int(os.Stdin.Fd()), oldState)
			}
			_ = wsConn.CloseNow()
			os.Exit(130)
		case <-sshDone:
		}
	}()

	if isTerminal && usePTY {
		winchCh := make(chan os.Signal, 1)
		notifyWinch(winchCh)
		go func() {
			for range winchCh {
				if w, h, err := term.GetSize(int(os.Stdout.Fd())); err == nil && w > 0 && h > 0 {
					resizeMsg, _ := json.Marshal(map[string]interface{}{
						"type": "resize",
						"cols": w,
						"rows": h,
					})
					_ = wsConn.Write(wsCtx, websocket.MessageText, resizeMsg)
				}
			}
		}()
	}

	go func() {
		buf := make([]byte, 4096)
		for {
			n, rErr := os.Stdin.Read(buf)
			if n > 0 {
				if wErr := wsConn.Write(wsCtx, websocket.MessageBinary, buf[:n]); wErr != nil {
					return
				}
			}
			if rErr != nil {
				if !usePTY {
					_ = wsConn.Write(wsCtx, websocket.MessageText, []byte(`{"type":"eof"}`))
				}
				return
			}
		}
	}()

	exitCode := 0
	gotExit := false
	for {
		msgType, data, rErr := wsConn.Read(wsCtx)
		if rErr != nil {
			if !gotExit && websocket.CloseStatus(rErr) != websocket.StatusNormalClosure {
				exitCode = 255
			}
			break
		}
		if msgType == websocket.MessageText && len(data) > 0 && data[0] == '{' {
			var ctrl struct {
				Type string `json:"type"`
				Code int    `json:"code"`
			}
			if jErr := json.Unmarshal(data, &ctrl); jErr == nil && ctrl.Type == "exit" {
				exitCode = ctrl.Code
				gotExit = true
				break
			}
		}
		_, _ = os.Stdout.Write(data)
	}

	wsCancel()
	_ = wsConn.CloseNow()
	if oldState != nil {
		_ = term.Restore(int(os.Stdin.Fd()), oldState)
		oldState = nil
	}
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

func handleExecCommand(ctx context.Context, client *DaemonClient, args []string) {
	execCmd := flag.NewFlagSet("sandbox exec", flag.ContinueOnError)
	execCmd.SetOutput(os.Stderr)
	noStream := execCmd.Bool("no-stream", false, "Buffer output and print it only when the command finishes")
	jsonOut := execCmd.Bool("json", false, "Print the buffered result as JSON (implies --no-stream)")
	timeout := execCmd.Int("timeout", 0, "Command timeout in seconds (0 = no timeout while streaming)")
	userFlag := execCmd.String("user", "", "Guest user (default: compute for VMs, image default for containers)")

	const usage = "Usage: compute sandbox exec [flags] [user@]<name|id> [--] <command...>"
	if err := execCmd.Parse(args); err != nil {
		printCommandError("invalid exec flags.", usage, "sandbox")
	}
	rest := execCmd.Args()
	if len(rest) < 1 {
		printCommandError("missing sandbox target for exec.", usage, "sandbox")
	}

	target := rest[0]
	user := ""
	if *userFlag != "" {
		user = *userFlag
	}
	vmID := target
	if strings.Contains(target, "@") {
		parts := strings.SplitN(target, "@", 2)
		user = parts[0]
		vmID = parts[1]
	}
	if resolved, err := resolveSandboxReference(ctx, client, vmID); err == nil && resolved != nil {
		vmID = resolved.ID
	}

	cmdArgs := rest[1:]
	if len(cmdArgs) > 0 && cmdArgs[0] == "--" {
		cmdArgs = cmdArgs[1:]
	}
	if len(cmdArgs) == 0 {
		printCommandError("no command specified to execute inside sandbox.", usage, "sandbox")
	}

	req := vm.ExecRequest{
		Command: buildExecCommand(cmdArgs),
		User:    user,
		Timeout: *timeout,
	}

	wantJSON := shouldJSON(*jsonOut)
	if wantJSON {
		*noStream = true
	}
	if *noStream {
		resp, err := client.ExecVM(ctx, vmID, req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Exec error: %v\n", err)
			os.Exit(1)
		}
		if wantJSON {
			_ = json.NewEncoder(os.Stdout).Encode(resp)
		} else {
			if resp.Stdout != "" {
				fmt.Print(resp.Stdout)
			}
			if resp.Stderr != "" {
				fmt.Fprint(os.Stderr, resp.Stderr)
			}
		}
		if resp.ExitCode != 0 {
			os.Exit(resp.ExitCode)
		}
		return
	}

	exitCode := 0
	streamErr := ""
	err := client.ExecVMStream(ctx, vmID, req, func(ev vm.ExecStreamEvent) error {
		if ev.Data != "" {
			if ev.Stream == "stderr" {
				fmt.Fprint(os.Stderr, ev.Data)
			} else {
				fmt.Fprint(os.Stdout, ev.Data)
			}
		}
		if ev.Error != "" {
			streamErr = ev.Error
		}
		if ev.ExitCode != nil {
			exitCode = *ev.ExitCode
		}
		return nil
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Exec error: %v\n", err)
		os.Exit(1)
	}
	if streamErr != "" {
		fmt.Fprintf(os.Stderr, "Exec error: %s\n", streamErr)
	}
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

// quoteForRemoteShell wraps an argument in single quotes if it contains spaces
// or shell metacharacters, escaping any inner single quotes, so that compound
// arguments (e.g. bash -c "mkdir -p /path && cmd") survive remote SSH shell execution.
func quoteForRemoteShell(arg string) string {
	if len(arg) == 0 {
		return "''"
	}
	safe := true
	for i := 0; i < len(arg); i++ {
		c := arg[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.' || c == '/' || c == ':' || c == '=' || c == '@' {
			continue
		}
		safe = false
		break
	}
	if safe {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

// buildExecCommand combines command arguments into a remote shell string.
// If a single argument is supplied, it is treated as a raw shell command string.
// If multiple arguments are supplied, each argument is safely shell-quoted so
// subcommands, flags, and compound commands preserve their boundaries over SSH.
func buildExecCommand(cmdArgs []string) string {
	if len(cmdArgs) == 0 {
		return ""
	}
	if len(cmdArgs) == 1 {
		return cmdArgs[0]
	}
	quoted := make([]string, len(cmdArgs))
	for i, a := range cmdArgs {
		quoted[i] = quoteForRemoteShell(a)
	}
	return strings.Join(quoted, " ")
}
