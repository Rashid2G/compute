package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/Rashid2G/compute/internal/gui"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/version"
)

const defaultDaemonAddr = "127.0.0.1:18080"

var globalJSON bool

func shouldJSON(local bool) bool {
	return local || globalJSON
}

// extractLeadingJSONFlag peels any leading --json, --json=true, or --json=false
// flags from args so `compute --json <cmd> ...` and `compute <cmd> --json ...`
// both work without disturbing arguments after `--`.
func extractLeadingJSONFlag(args []string) (rest []string, found bool, val bool) {
	i := 0
	for i < len(args) {
		switch args[i] {
		case "--json", "--json=true":
			found = true
			val = true
			i++
		case "--json=false":
			found = true
			val = false
			i++
		default:
			return args[i:], found, val
		}
	}
	return args[i:], found, val
}

func main() {
	globalJSON = false

	daemonAddr := os.Getenv("COMPUTE_DAEMON")
	if daemonAddr == "" {
		daemonAddr = os.Getenv("COMPUTE_HOST")
		if daemonAddr != "" && !strings.Contains(daemonAddr, ":") {
			daemonAddr = daemonAddr + ":18080"
		}
	}
	if daemonAddr == "" {
		daemonAddr = defaultDaemonAddr
	}

	rawArgs, foundJSON, jsonVal := extractLeadingJSONFlag(os.Args[1:])
	if foundJSON {
		globalJSON = jsonVal
	}

	if len(rawArgs) < 1 {
		printCommandError("no command specified.", "", "")
	}

	cmd := rawArgs[0]
	cmdArgs := rawArgs[1:]
	if cmd == "-v" || cmd == "--version" || cmd == "-version" {
		cmd = "version"
	}
	client := NewDaemonClient(daemonAddr)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sigCtx, sigCancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer sigCancel()

	switch cmd {
	case "version", "-v", "--version", "-version":
		handleVersionCommand(ctx, client, cmdArgs)
		return

	case "capabilities":
		handleCapabilitiesCommand(ctx, client, cmdArgs)
		return

	case "run":
		handleRunCommand(sigCtx, client, cmdArgs)
		return

	case "env":
		handleEnvCommand(ctx, client, cmdArgs)
		return

	case "ssh":
		handleSandboxSSH(context.Background(), client, cmdArgs)
		return

	case "exec":
		handleExecCommand(sigCtx, client, cmdArgs)
		return

	case "url":
		if globalJSON {
			cmdArgs = append([]string{"--json"}, cmdArgs...)
		}
		handleSandboxURL(ctx, client, cmdArgs)
		return

	case "expose":
		handleExposeCommand(ctx, client, cmdArgs)
		return

	case "ports":
		handlePortsCommand(ctx, client, cmdArgs)
		return

	case "unexpose":
		handleUnexposeCommand(ctx, client, cmdArgs)
		return

	case "auth":
		handleAuthCommand(ctx, client, cmdArgs)
		return

	case "keys", "key", "ssh-keys":
		handleKeysCommand(ctx, client, cmdArgs)
		return

	case "sandbox", "vm":
		handleSandboxCommand(sigCtx, client, cmdArgs)
		return

	case "container", "containers":
		handleSandboxCommandWithDefaults(sigCtx, client, cmdArgs, "podman")
		return

	case "file", "files":
		handleSandboxFileCommand(sigCtx, client, cmdArgs)
		return

	case "cp":
		handleSandboxCpCommand(sigCtx, client, cmdArgs)
		return

	case "scp":
		handleSandboxScpCommand(sigCtx, client, cmdArgs)
		return

	case "process", "processes", "ps":
		handleSandboxProcessCommand(ctx, client, cmdArgs)
		return

	case "job", "jobs":
		handleJobCommand(sigCtx, client, cmdArgs)
		return

	case "ci":
		handleCICommand(ctx, client, os.Args[2:])
		return

	case "network", "net":
		handleNetworkCommand(ctx, client, cmdArgs)
		return

	case "node", "nodes", "worker", "workers":
		handleWorkerCommand(sigCtx, client, cmdArgs)
		return

	case "pool", "pools":
		handlePoolCommand(ctx, client, cmdArgs)
		return

	case "image", "images":
		handleImageCommand(sigCtx, client, cmdArgs)
		return

	case "doctor", "check":
		handleDoctorCommand(ctx, client, cmdArgs)
		return

	case "setup":
		handleSetupCommand(sigCtx, client, cmdArgs)
		return

	case "template", "templates":
		handleTemplateCommand(ctx, client, cmdArgs)
		return

	case "gui", "web", "ui":
		guiCmd := flag.NewFlagSet("gui", flag.ExitOnError)
		port := guiCmd.Int("port", 8080, "Port to serve the Web UI on")
		addr := guiCmd.String("addr", "0.0.0.0", "Address to bind the Web UI server to")
		targetDaemon := guiCmd.String("daemon", daemonAddr, "Compute daemon URL/address")
		guiCmd.Parse(cmdArgs)

		listenAddr := fmt.Sprintf("%s:%d", *addr, *port)

		sigCtx, sigCancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer sigCancel()

		if err := gui.StartServer(sigCtx, listenAddr, *targetDaemon); err != nil {
			fmt.Fprintf(os.Stderr, "GUI server error: %v\n", err)
			os.Exit(1)
		}
		return

	case "completion", "autocomplete":
		handleCompletionCommand(cmdArgs)
		return

	case "__complete":
		if len(cmdArgs) >= 1 {
			quickCtx, quickCancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
			defer quickCancel()
			switch cmdArgs[0] {
			case "vms", "sandboxes":
				vms, err := client.ListVMs(quickCtx)
				if err == nil {
					seen := make(map[string]bool)
					for _, v := range vms {
						if v.Name != "" && !seen[v.Name] {
							fmt.Println(v.Name)
							seen[v.Name] = true
						}
						if v.ID != "" && !seen[v.ID] {
							fmt.Println(v.ID)
							seen[v.ID] = true
						}
						if v.InternalID != "" && !seen[v.InternalID] {
							fmt.Println(v.InternalID)
							seen[v.InternalID] = true
						}
					}
				}
			case "images":
				images, err := client.ListImages(quickCtx)
				if err == nil {
					seen := make(map[string]bool)
					for _, img := range images {
						if img.Name != "" && !seen[img.Name] {
							fmt.Println(img.Name)
							seen[img.Name] = true
						}
						if img.ID != "" && !seen[img.ID] {
							fmt.Println(img.ID)
							seen[img.ID] = true
						}
					}
				}
			case "templates":
				tmpls, err := client.ListTemplates(quickCtx)
				if err == nil {
					seen := make(map[string]bool)
					for _, t := range tmpls {
						if t.Name != "" && !seen[t.Name] {
							fmt.Println(t.Name)
							seen[t.Name] = true
						}
						if t.ID != "" && !seen[t.ID] {
							fmt.Println(t.ID)
							seen[t.ID] = true
						}
					}
				}
			case "pools":
				pools, err := client.ListPools(quickCtx)
				if err == nil {
					seen := make(map[string]bool)
					for _, p := range pools {
						if p.Name != "" && !seen[p.Name] {
							fmt.Println(p.Name)
							seen[p.Name] = true
						}
						if p.ID != "" && !seen[p.ID] {
							fmt.Println(p.ID)
							seen[p.ID] = true
						}
					}
				}
			case "workers", "nodes":
				workers, err := client.ListWorkers(quickCtx)
				if err == nil {
					seen := make(map[string]bool)
					for _, w := range workers {
						if w.Name != "" && !seen[w.Name] {
							fmt.Println(w.Name)
							seen[w.Name] = true
						}
						if w.ID != "" && !seen[w.ID] {
							fmt.Println(w.ID)
							seen[w.ID] = true
						}
					}
				}
			case "jobs":
				jobs, err := client.ListJobs(quickCtx)
				if err == nil {
					seen := make(map[string]bool)
					for _, j := range jobs {
						if j.ID != "" && !seen[j.ID] {
							fmt.Println(j.ID)
							seen[j.ID] = true
						}
					}
				}
			case "keys":
				keys, err := client.ListKeys(quickCtx)
				if err == nil {
					seen := make(map[string]bool)
					for _, k := range keys {
						if k.Name != "" && !seen[k.Name] {
							fmt.Println(k.Name)
							seen[k.Name] = true
						}
						if k.ID != "" && !seen[k.ID] {
							fmt.Println(k.ID)
							seen[k.ID] = true
						}
					}
				}
			}
			return
		}

	case "help", "-h", "--help":
		if len(cmdArgs) > 0 {
			if help, ok := commandHelp[cmdArgs[0]]; ok {
				fmt.Println(help)
				return
			}
		}
		printUsage()
		return

	default:
		cwd, err := os.Getwd()
		if err == nil {
			action, target, hint := resolveFallbackDispatch(cmd, cmdArgs, cwd)
			switch action {
			case "script", "run":
				exitCode := runProjectCommand(sigCtx, client, cwd, target, os.Stdout, os.Stderr)
				if exitCode != 0 {
					os.Exit(exitCode)
				}
				return
			case "typo":
				fmt.Fprintf(os.Stderr, "Error: Unknown command '%s'. %s\n", cmd, hint)
				os.Exit(1)
			case "error":
				fmt.Fprintf(os.Stderr, "Error: %s\n", hint)
				os.Exit(1)
			}
		}
		printCommandError(fmt.Sprintf("Unknown command '%s'.", cmd), "", "")
	}
}

func printUsage() {
	printUsageTo(os.Stdout)
}

func printUsageTo(w io.Writer) {
	fmt.Fprintln(w, "Usage: compute <command> [subcommand] [options]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Core Commands:")
	fmt.Fprintln(w, "  run                Run a command inside the project's cached compute.json environment")
	fmt.Fprintln(w, "  env                Manage declarative compute.json project environments (init, status, rebuild, clean)")
	fmt.Fprintln(w, "  auth               User accounts, authentication and API keys (login, signup, whoami, keys, logout)")
	fmt.Fprintln(w, "  sandbox, vm        Manage isolated compute sandboxes (list, create, start, stop, exec, ssh, console, migrate, delete, info)")
	fmt.Fprintln(w, "  container          Manage Podman container sandboxes (alias for sandbox with --runtime podman)")
	fmt.Fprintln(w, "  job, jobs          Run and monitor distributed compute jobs (run, list, info, logs, cancel)")
	fmt.Fprintln(w, "  node, worker       Manage cluster nodes and invites (invite, invites, list, info, cordon, uncordon, drain, migrate, revoke, delete)")
	fmt.Fprintln(w, "  pool, pools        Manage worker pools (list, create, migrate, delete)")
	fmt.Fprintln(w, "  network, net       Manage named shared networks and cluster networking (create, list, inspect, delete, allocations, info, prune)")
	fmt.Fprintln(w, "  image, images      Manage base and custom rootfs images (list, build, inspect, delete)")
	fmt.Fprintln(w, "  template, templates Manage VM disk templates (list, create, launch, inspect, delete)")
	fmt.Fprintln(w, "  keys               Manage saved SSH public keys (list, add, update, apply, delete)")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Tools & Utilities:")
	fmt.Fprintln(w, "  file               Read, write, list, mkdir, and remove files in sandboxes")
	fmt.Fprintln(w, "  cp                 Copy files between local host and sandboxes")
	fmt.Fprintln(w, "  scp                Copy files/directories to and from sandboxes (scp-style, -r for directories)")
	fmt.Fprintln(w, "  process, ps        List, start, and kill processes inside sandboxes")
	fmt.Fprintln(w, "  exec               Execute commands on a sandbox with live streaming feedback (--user, --timeout, --no-stream, --json)")
	fmt.Fprintln(w, "  ssh                Connect to sandbox via SSH over WebSocket")
	fmt.Fprintln(w, "  url                Print the best sandbox URL or SSH target (--json, --port)")
	fmt.Fprintln(w, "  expose             Publish a sandbox port on the daemon ingress URL (--private, --subdomain)")
	fmt.Fprintln(w, "  ports              List guest ports exposed on a sandbox")
	fmt.Fprintln(w, "  unexpose           Remove a sandbox port exposure")
	fmt.Fprintln(w, "  capabilities       Display cluster default runtime, available runtimes, default images, and scheduling policy (--json)")
	fmt.Fprintln(w, "  doctor, check      Print daemon readiness checks with remediation for failures")
	fmt.Fprintln(w, "  setup              Manage daemon bootstrap and native systemd service (status, retry, systemd)")
	fmt.Fprintln(w, "  version, -v        Display version, build, and release information (--client, --short, --json)")
	fmt.Fprintln(w, "  gui, web, ui       Launch the Web UI dashboard (--port, --addr, --daemon)")
	fmt.Fprintln(w, "  completion         Generate shell autocompletion script (bash, zsh, fish)")
	fmt.Fprintln(w, "  help               Show help documentation")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Global Options:")
	fmt.Fprintln(w, "  --json             Output JSON where supported (works before or after subcommands)")
	fmt.Fprintln(w, "  COMPUTE_DAEMON     Daemon address (default: 127.0.0.1:18080)")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Project Shorthand:")
	fmt.Fprintln(w, "  Inside a directory containing compute.json, unknown commands run inside the")
	fmt.Fprintln(w, "  project environment (matching scripts in compute.json execute via sh -c).")
	fmt.Fprintln(w, "  Built-in commands always take precedence; distance-1 typos prompt to disambiguate.")
}

func handleCapabilitiesCommand(ctx context.Context, client *DaemonClient, args []string) {
	if printHelpIfRequested("capabilities", args) {
		return
	}
	fs := flag.NewFlagSet("capabilities", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	asJSON := fs.Bool("json", false, "Output cluster capabilities as JSON")
	if err := fs.Parse(reorderFlagsFirst(args, nil)); err != nil {
		printCommandError("invalid capabilities flags.", "Usage: compute capabilities [--json]", "capabilities")
	}

	caps, err := client.GetCapabilities(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error fetching cluster capabilities: %v\n", err)
		os.Exit(1)
	}
	if shouldJSON(*asJSON) {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(caps); err != nil {
			fmt.Fprintf(os.Stderr, "Error encoding JSON: %v\n", err)
			os.Exit(1)
		}
		return
	}

	defaultRT := caps.DefaultRuntime
	if defaultRT == "" {
		defaultRT = "-"
	}
	fmt.Printf("Default Runtime:  %s\n", defaultRT)
	if caps.ProtocolVersion > 0 {
		fmt.Printf("Protocol Version: %d\n", caps.ProtocolVersion)
	}

	fmt.Println()
	fmt.Println("Runtimes:")
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "RUNTIME\tAVAILABLE\tVERSION\tKVM\tSUSPEND\tREASON")
	rtNames := orderedCapabilityNames(caps.Runtimes)
	for _, name := range rtNames {
		rc := caps.Runtimes[name]
		label := rc.Kind
		if label == "" {
			label = name
		}
		ver := rc.Version
		if ver == "" {
			ver = "-"
		}
		reason := rc.ReasonUnavailable
		if reason == "" {
			reason = "-"
		}
		fmt.Fprintf(tw, "%s\t%t\t%s\t%t\t%t\t%s\n",
			label, rc.Available, ver, rc.RequiresKVM, rc.SupportsSuspend, reason)
	}
	_ = tw.Flush()

	if len(caps.DefaultImages) > 0 {
		fmt.Println()
		fmt.Println("Default Images:")
		imgKeys := make([]string, 0, len(caps.DefaultImages))
		for k := range caps.DefaultImages {
			imgKeys = append(imgKeys, k)
		}
		sort.Strings(imgKeys)
		for _, k := range imgKeys {
			fmt.Printf("  %s: %s\n", k, caps.DefaultImages[k])
		}
	}

	sp := caps.SchedulingPolicy
	fmt.Println()
	fmt.Println("Scheduling Policy:")
	strategy := sp.Strategy
	if strategy == "" {
		strategy = "-"
	}
	fmt.Printf("  Strategy:                %s\n", strategy)
	fmt.Printf("  Weights (CPU/Mem/Disk):  %.2f / %.2f / %.2f\n", sp.CPUWeight, sp.MemoryWeight, sp.DiskWeight)
	if sp.CPUSoftOvercommitRatio > 0 || sp.CPUHardOvercommitRatio > 0 {
		fmt.Printf("  CPU Overcommit (S/H):    %.2f / %.2f\n", sp.CPUSoftOvercommitRatio, sp.CPUHardOvercommitRatio)
	}
	fmt.Printf("  Memory Hard Guarantee:   %t\n", sp.MemoryHardGuarantee)
	fmt.Printf("  Idle RAM Snapshot:       %t\n", sp.IdleRAMSnapshotEnabled)
	fmt.Printf("  Disk Hard Enforcement:   %t\n", sp.DiskHardEnforcement)
	if sp.HostReservedVCPUs > 0 || sp.HostReservedMemoryMB > 0 || sp.HostReservedDiskMB > 0 {
		fmt.Printf("  Host Reserved:           %d vCPU, %d MB RAM, %d MB Disk\n",
			sp.HostReservedVCPUs, sp.HostReservedMemoryMB, sp.HostReservedDiskMB)
	}

	if len(caps.Features) > 0 {
		fmt.Println()
		fmt.Printf("Features: %s\n", strings.Join(caps.Features, ", "))
	}
}

func orderedCapabilityNames(runtimes map[string]api.RuntimeCapability) []string {
	seen := make(map[string]bool, len(runtimes))
	var ordered []string
	for _, canonical := range []string{"firecracker", "qemu", "podman"} {
		if _, ok := runtimes[canonical]; ok {
			ordered = append(ordered, canonical)
			seen[canonical] = true
		}
	}
	var extras []string
	for k := range runtimes {
		if !seen[k] {
			extras = append(extras, k)
		}
	}
	sort.Strings(extras)
	return append(ordered, extras...)
}

// Job Command Implementation
func handleJobCommand(ctx context.Context, client *DaemonClient, args []string) {
	if printHelpIfRequested("job", args) {
		return
	}
	if len(args) == 0 {
		fmt.Printf("%s\n\n", commandHelp["job"])
		return
	}
	if args[0] == "list" || args[0] == "ls" {
		jobs, err := client.ListJobs(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error listing jobs: %v\n", err)
			os.Exit(1)
		}
		if len(jobs) == 0 {
			fmt.Println("No jobs found. Run one with: compute job run -- <command>")
			return
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
		fmt.Fprintln(w, "ID\tTYPE\tPOOL\tSTATE\tPRIORITY\tQUEUED")
		for _, j := range jobs {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\n",
				j.ID, j.Type, j.PoolID, j.State, j.Priority, j.QueuedAt.Format("2006-01-02 15:04:05"))
		}
		w.Flush()
		return
	}

	sub := args[0]
	switch sub {
	case "run":
		runCmd := flag.NewFlagSet("job run", flag.ExitOnError)
		image := runCmd.String("image", "", "Base image for job execution (default: daemon default image)")
		baseImage := runCmd.String("base-image", "", "Base image for job execution (alias for --image)")
		template := runCmd.String("template", "", "Disk template to use for instant pre-configured environment")
		packages := runCmd.String("packages", "", "Comma-separated guest packages to pre-install during env_setup phase")
		setupScript := runCmd.String("setup-script", "", "Pre-flight setup shell script to execute during env_setup phase")
		pool := runCmd.String("pool", "default", "Target worker pool")
		arch := runCmd.String("arch", runtime.GOARCH, "Target architecture (amd64 or arm64)")
		vcpus := runCmd.Int("vcpus", 2, "vCPUs required")
		mem := runCmd.Int("mem", 2048, "Memory in MB required")
		files := runCmd.String("files", "", "Path to directory or files to package and sync to the job sandbox")
		cwd := runCmd.String("cwd", "/workspace", "Working directory inside the job sandbox")
		timeout := runCmd.Int("timeout", 0, "Job timeout in seconds (0 = no timeout)")
		follow := runCmd.Bool("follow", true, "Follow and stream job logs")

		var cmdArgs []string
		for i, arg := range args[1:] {
			if arg == "--" {
				runCmd.Parse(args[1 : 1+i])
				cmdArgs = args[1+i+1:]
				break
			}
		}
		if cmdArgs == nil {
			runCmd.Parse(args[1:])
			cmdArgs = runCmd.Args()
		}
		if len(cmdArgs) == 0 {
			printCommandError("no command specified for job.", "Usage: compute job run [flags] -- <command...>", "job")
		}

		selectedImage := strings.TrimSpace(*image)
		if selectedImage == "" {
			selectedImage = strings.TrimSpace(*baseImage)
		}

		var filesPayload string
		if *files != "" {
			var err error
			filesPayload, err = packageFilesToTarGzBase64(*files)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error packaging files from %s: %v\n", *files, err)
				os.Exit(1)
			}
		}

		targetArch := strings.ToLower(strings.TrimSpace(*arch))
		switch targetArch {
		case "":
			targetArch = runtime.GOARCH
		case "x86_64", "x64":
			targetArch = "amd64"
		case "aarch64":
			targetArch = "arm64"
		}

		var pkgList []string
		if *packages != "" {
			for _, p := range strings.Split(*packages, ",") {
				if trimmed := strings.TrimSpace(p); trimmed != "" {
					pkgList = append(pkgList, trimmed)
				}
			}
		}

		var envSpec *api.JobEnvironmentSpec
		if *template != "" || selectedImage != "" || len(pkgList) > 0 || *setupScript != "" {
			envSpec = &api.JobEnvironmentSpec{
				Template:    strings.TrimSpace(*template),
				BaseImage:   selectedImage,
				Packages:    pkgList,
				SetupScript: strings.TrimSpace(*setupScript),
				Hardware: api.HardwareSpec{
					VCPUs:    *vcpus,
					MemoryMB: *mem,
				},
			}
		}

		spec := api.JobSpec{
			ImageID:        selectedImage,
			Architecture:   targetArch,
			VCPUs:          *vcpus,
			MemoryMB:       *mem,
			Command:        cmdArgs,
			CWD:            *cwd,
			Files:          filesPayload,
			TimeoutSeconds: *timeout,
			Environment:    envSpec,
		}

		job, err := client.CreateJob(ctx, api.JobCreateRequest{
			Type:     "command",
			PoolID:   *pool,
			Priority: 10,
			Source:   "cli",
			Spec:     spec,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error creating job: %v\n", err)
			os.Exit(1)
		}

		fmt.Printf("Job submitted: ID=%s State=%s\n", job.ID, job.State)

		if !*follow {
			return
		}

		seenSeqs := make(map[string]bool)
		ticker := time.NewTicker(400 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				logs, _ := client.GetJobLogs(ctx, job.ID)
				for _, l := range logs {
					key := fmt.Sprintf("%s:%d", l.Stream, l.Seq)
					if !seenSeqs[key] {
						seenSeqs[key] = true
						if l.Stream == "stderr" {
							fmt.Fprintln(os.Stderr, l.Data)
						} else {
							fmt.Println(l.Data)
						}
					}
				}

				currentJob, err := client.GetJob(ctx, job.ID)
				if err == nil && currentJob != nil {
					if currentJob.State == "succeeded" {
						fmt.Printf("\n[Job completed successfully]\n")
						return
					} else if currentJob.State == "failed" {
						fmt.Fprintf(os.Stderr, "\n[Job failed]\n")
						os.Exit(1)
					} else if currentJob.State == "canceled" {
						fmt.Fprintf(os.Stderr, "\n[Job canceled]\n")
						os.Exit(130)
					}
				}
			}
		}

	case "info":
		if len(args) < 2 {
			printCommandError("missing required job ID.", "Usage: compute job info <id>", "job")
		}
		job, err := client.GetJob(ctx, args[1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error getting job: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Job %s:\n", job.ID)
		fmt.Printf("  State:    %s\n", job.State)
		fmt.Printf("  Pool:     %s\n", job.PoolID)
		fmt.Printf("  Type:     %s\n", job.Type)
		fmt.Printf("  Queued:   %s\n", job.QueuedAt.Format(time.RFC3339))
		if job.StartedAt != nil {
			fmt.Printf("  Started:  %s\n", job.StartedAt.Format(time.RFC3339))
		}
		if job.FinishedAt != nil {
			fmt.Printf("  Finished: %s\n", job.FinishedAt.Format(time.RFC3339))
		}
		if job.TemplateID != "" {
			fmt.Printf("  Template: %s\n", job.TemplateID)
		}
		if job.BaseImage != "" {
			fmt.Printf("  Image:    %s\n", job.BaseImage)
		}
		if job.EnvSetupDurationMs > 0 {
			fmt.Printf("  Env Setup: %dms\n", job.EnvSetupDurationMs)
		}
		if job.ExecutionDurationMs > 0 {
			fmt.Printf("  Execution: %dms\n", job.ExecutionDurationMs)
		}
		if job.FailurePhase != "" {
			fmt.Printf("  Failure Phase: %s\n", job.FailurePhase)
		}
		if job.ResultJSON != "" {
			fmt.Printf("  Result:   %s\n", job.ResultJSON)
		}

	case "phases":
		if len(args) < 2 {
			printCommandError("missing required job ID.", "Usage: compute job phases <id>", "job")
		}
		phases, err := client.GetJobPhases(ctx, args[1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error getting job phases: %v\n", err)
			os.Exit(1)
		}
		if len(phases) == 0 {
			fmt.Println("No phases recorded for this job.")
			return
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
		fmt.Fprintln(w, "STEP\tPHASE\tSTATUS\tEXIT\tDURATION\tERROR")
		for _, p := range phases {
			errMsg := p.Error
			if len(errMsg) > 50 {
				errMsg = errMsg[:47] + "..."
			}
			fmt.Fprintf(w, "%d\t%s\t%s\t%d\t%dms\t%s\n",
				p.StepIndex, p.Phase, p.Status, p.ExitCode, p.DurationMs, errMsg)
		}
		w.Flush()

	case "logs":
		if len(args) < 2 {
			printCommandError("missing required job ID.", "Usage: compute job logs <id>", "job")
		}
		logs, err := client.GetJobLogs(ctx, args[1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error getting logs: %v\n", err)
			os.Exit(1)
		}
		for _, l := range logs {
			if l.Stream == "stderr" {
				fmt.Fprintln(os.Stderr, l.Data)
			} else {
				fmt.Println(l.Data)
			}
		}

	case "cancel":
		if len(args) < 2 {
			printCommandError("missing required job ID.", "Usage: compute job cancel <id>", "job")
		}
		if err := client.CancelJob(ctx, args[1]); err != nil {
			fmt.Fprintf(os.Stderr, "Error canceling job: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Job %s canceled\n", args[1])

	default:
		printCommandError(fmt.Sprintf("unknown job command '%s'.", sub), "", "job")
	}
}

// CI Command Implementation
func handleCICommand(ctx context.Context, client *DaemonClient, args []string) {
	if printHelpIfRequested("ci", args) {
		return
	}
	if len(args) == 0 {
		fmt.Printf("%s\n\n", commandHelp["ci"])
		return
	}
	handleJobCommand(ctx, client, args)
}

func reorderFlagsFirst(args []string, valueFlags map[string]bool) []string {
	var flags []string
	var positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if len(arg) > 1 && arg[0] == '-' {
			flags = append(flags, arg)
			if !strings.Contains(arg, "=") {
				name := strings.TrimLeft(arg, "-")
				if valueFlags[name] && i+1 < len(args) {
					flags = append(flags, args[i+1])
					i++
				}
			}
			continue
		}
		positional = append(positional, arg)
	}
	return append(flags, positional...)
}

// handleDoctorCommand renders the daemon readiness report with remediation.
func handleDoctorCommand(ctx context.Context, client *DaemonClient, args []string) {
	if printHelpIfRequested("doctor", args) {
		return
	}
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	asJSON := fs.Bool("json", false, "Output readiness report as JSON")
	fs.Usage = func() {
		fmt.Println("Usage: compute doctor [--json]")
		fmt.Println("\nRun daemon readiness checks and print remediation guidance.")
		fmt.Println("\nFlags:")
		fmt.Println("  --json    Output readiness report as JSON")
	}
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return
		}
		os.Exit(2)
	}
	report, err := client.GetReadiness(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: cannot reach the Compute daemon: %v\n", err)
		fmt.Fprintln(os.Stderr, "Check that the daemon is running and COMPUTE_DAEMON points at it (default 127.0.0.1:18080).")
		os.Exit(1)
	}
	if shouldJSON(*asJSON) {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
		if !report.OK {
			os.Exit(1)
		}
		return
	}
	for _, check := range report.Checks {
		status := "OK"
		if !check.OK {
			status = strings.ToUpper(string(check.Severity))
		}
		fmt.Printf("[%-8s] %-14s %s\n", status, check.Name, check.Detail)
		if !check.OK && check.Remediation != "" {
			fmt.Printf("           fix: %s\n", check.Remediation)
		}
	}
	if !report.OK {
		fmt.Println("\nReadiness failed. Fix the critical items above.")
		os.Exit(1)
	}
	fmt.Println("\nReadiness: all critical checks passed.")
}

// Image Command Implementation
func handleImageCommand(ctx context.Context, client *DaemonClient, args []string) {
	if printHelpIfRequested("image", args) {
		return
	}
	if len(args) == 0 {
		fmt.Printf("%s\n\n", commandHelp["image"])
		return
	}
	subcmd := args[0]

	switch subcmd {
	case "list", "ls":
		images, err := client.ListImages(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error listing images: %v\n", err)
			os.Exit(1)
		}
		if len(images) == 0 {
			fmt.Println("No images available.")
			return
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
		fmt.Fprintln(w, "NAME\tKIND\tSTATUS\tSIZE (MB)\tPACKAGES")
		for _, img := range images {
			pkgsStr := strings.Join(img.Packages, ", ")
			if len(pkgsStr) > 35 {
				pkgsStr = pkgsStr[:32] + "..."
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\n",
				img.Name, img.Kind, img.Status, img.SizeMB, pkgsStr)
		}
		w.Flush()

	case "build", "create":
		buildCmd := flag.NewFlagSet("image build", flag.ExitOnError)
		name := buildCmd.String("name", "", "Name for custom image")
		pkgs := buildCmd.String("packages", "", "Comma-separated packages to install")
		base := buildCmd.String("base", "ubuntu-24", "Base image to derive from")
		size := buildCmd.Int("size", 2048, "Image disk size in MiB")
		desc := buildCmd.String("desc", "", "Optional description")
		cmdFlag := buildCmd.String("command", "", "Optional build command or script to execute during image build")
		buildCmd.StringVar(cmdFlag, "run", "", "Alias for --command")
		buildCmd.Parse(args[1:])

		if *name == "" {
			printCommandError("--name is required to build an image.", "Usage: compute image build --name <name> [--base <image>] [--packages <a,b>] [--command <cmd>] [--size <MiB>] [--desc <text>]", "image")
		}
		var pkgList []string
		if *pkgs != "" {
			for _, p := range strings.Split(*pkgs, ",") {
				clean := strings.TrimSpace(p)
				if clean != "" {
					pkgList = append(pkgList, clean)
				}
			}
		}

		img, err := client.BuildImage(ctx, vm.BuildImageRequest{
			Name:        *name,
			BaseImage:   *base,
			Packages:    pkgList,
			Command:     *cmdFlag,
			SizeMB:      *size,
			Description: *desc,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error building image: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Image Built Successfully: Name=%s Status=%s Size=%dMB\n",
			img.Name, img.Status, img.SizeMB)

	case "inspect", "show":
		if len(args) < 2 {
			printCommandError("missing required image name or ID.", "Usage: compute image inspect <name|id>", "image")
		}
		img, err := client.GetImage(ctx, args[1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error inspecting image: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Image Details: %s\n", img.Name)
		fmt.Printf("  ID:          %s\n", img.ID)
		kind := img.Kind
		if kind == "" {
			kind = "custom"
		}
		fmt.Printf("  Kind:        %s\n", kind)
		fmt.Printf("  Status:      %s\n", img.Status)
		fmt.Printf("  Size:        %d MB\n", img.SizeMB)
		if img.BaseImage != "" {
			fmt.Printf("  Base Image:  %s\n", img.BaseImage)
		}
		if img.Description != "" {
			fmt.Printf("  Description: %s\n", img.Description)
		}
		if img.CreatedAt != "" {
			fmt.Printf("  Created At:  %s\n", img.CreatedAt)
		}
		fmt.Printf("  Packages:    %s\n", strings.Join(img.Packages, ", "))

	case "delete", "rm":
		if len(args) < 2 {
			printCommandError("missing required image name or ID.", "Usage: compute image delete <name|id>", "image")
		}
		if err := client.DeleteImage(ctx, args[1]); err != nil {
			fmt.Fprintf(os.Stderr, "Error deleting image: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Image Deleted: %s\n", args[1])

	default:
		printCommandError(fmt.Sprintf("unknown image command '%s'.", subcmd), "", "image")
	}
}

// Template Command Implementation
func handleTemplateCommand(ctx context.Context, client *DaemonClient, args []string) {
	if printHelpIfRequested("template", args) {
		return
	}
	if len(args) == 0 {
		fmt.Printf("%s\n\n", commandHelp["template"])
		return
	}
	subcmd := args[0]

	switch subcmd {
	case "list", "ls":
		templates, err := client.ListTemplates(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error listing templates: %v\n", err)
			os.Exit(1)
		}
		if len(templates) == 0 {
			fmt.Println("No saved templates. Create one with: compute template create <name> --vm <vm_id>")
			return
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
		fmt.Fprintln(w, "NAME\tSOURCE VM\tVCPUS\tMEM(MB)\tDISK(MB)\tCREATED")
		for _, tpl := range templates {
			fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%d\t%s\n",
				tpl.Name, tpl.SourceVMID, tpl.VCPUs, tpl.MemoryMB, tpl.DiskMB,
				tpl.CreatedAt.Format("2006-01-02 15:04:05"))
		}
		w.Flush()

	case "create":
		createCmd := flag.NewFlagSet("template create", flag.ExitOnError)
		nameFlag := createCmd.String("name", "", "Template name")
		sourceVM := createCmd.String("vm", "", "Source VM ID or Name")
		desc := createCmd.String("desc", "", "Optional description")

		var flagArgs, positional []string
		valueFlags := map[string]bool{
			"--vm": true, "-vm": true,
			"--name": true, "-name": true,
			"--desc": true, "-desc": true,
		}
		for i := 1; i < len(args); i++ {
			arg := args[i]
			if arg == "--" {
				positional = append(positional, args[i+1:]...)
				break
			}
			if !strings.HasPrefix(arg, "-") || arg == "-" {
				positional = append(positional, arg)
				continue
			}
			flagArgs = append(flagArgs, arg)
			if valueFlags[arg] && i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
		}
		createCmd.Parse(flagArgs)

		tplName := strings.TrimSpace(*nameFlag)
		if tplName == "" && len(positional) > 0 {
			tplName = strings.TrimSpace(positional[0])
		}
		if tplName == "" {
			printCommandError("missing required template name.", "Usage: compute template create <template_name> --vm <vm_id> [--desc <description>]", "template")
		}
		if *sourceVM == "" {
			printCommandError("--vm is required to specify source VM.", "Usage: compute template create <template_name> --vm <vm_id> [--desc <description>]", "template")
		}

		tpl, err := client.CreateTemplate(ctx, vm.CreateTemplateRequest{
			Name:        tplName,
			VMID:        *sourceVM,
			Description: *desc,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error creating template: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Template Created Successfully: Name=%s SourceVM=%s Specs=(%dvCPU, %dMB RAM, %dMB Disk)\n",
			tpl.Name, tpl.SourceVMID, tpl.VCPUs, tpl.MemoryMB, tpl.DiskMB)

	case "inspect", "show":
		if len(args) < 2 {
			printCommandError("missing required template name or ID.", "Usage: compute template inspect <name|id>", "template")
		}
		tpl, err := client.GetTemplate(ctx, args[1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error inspecting template: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Template Details: %s\n", tpl.Name)
		fmt.Printf("  ID:          %s\n", tpl.ID)
		fmt.Printf("  Source VM:   %s\n", tpl.SourceVMID)
		fmt.Printf("  Specs:       %d vCPUs, %d MB RAM, %d MB Disk\n", tpl.VCPUs, tpl.MemoryMB, tpl.DiskMB)
		if tpl.Description != "" {
			fmt.Printf("  Description: %s\n", tpl.Description)
		}
		fmt.Printf("  Created:     %s\n", tpl.CreatedAt.Format(time.RFC3339))

	case "launch":
		if len(args) < 2 {
			printCommandError("missing required template name or ID.", "Usage: compute template launch <template_name|id> [--name <vm_name>] [--tier <tier>]", "template")
		}
		tplName := args[1]
		launchCmd := flag.NewFlagSet("template launch", flag.ExitOnError)
		name := launchCmd.String("name", "", "Name for launched VM")
		tier := launchCmd.String("tier", "", "VM tier ('1vcpu', '2vcpu', '4vcpu')")
		networkIsolation := launchCmd.String("network-isolation", "", "Sandbox network isolation mode: 'account' or 'isolated'")
		isolated := launchCmd.Bool("isolated", false, "Isolate this sandbox on its own network")
		jsonOut := launchCmd.Bool("json", false, "Output launched sandbox as JSON")
		launchCmd.Parse(args[2:])

		isolatedSet := false
		launchCmd.Visit(func(f *flag.Flag) {
			if f.Name == "isolated" {
				isolatedSet = true
			}
		})
		var isolatedPtr *bool
		if isolatedSet {
			val := *isolated
			isolatedPtr = &val
		}

		v, err := client.LaunchTemplate(ctx, tplName, vm.CreateRequest{
			Name:             *name,
			Tier:             *tier,
			NetworkIsolation: *networkIsolation,
			Isolated:         isolatedPtr,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error launching VM from template %s: %v\n", tplName, err)
			os.Exit(1)
		}
		if shouldJSON(*jsonOut) {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(v)
			return
		}
		fmt.Printf("Sandbox Launched from template '%s': ID=%s Name=%s IP=%s Status=%s\n",
			tplName, v.ID, v.Name, v.IPAddress, v.Status)

	case "delete", "rm":
		if len(args) < 2 {
			printCommandError("missing required template name or ID.", "Usage: compute template delete <name|id>", "template")
		}
		if err := client.DeleteTemplate(ctx, args[1]); err != nil {
			fmt.Fprintf(os.Stderr, "Error deleting template: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Template Deleted: %s\n", args[1])

	default:
		printCommandError(fmt.Sprintf("unknown template command '%s'.", subcmd), "", "template")
	}
}

func packageFilesToTarGzBase64(srcPath string) (string, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	info, err := os.Stat(srcPath)
	if err != nil {
		return "", err
	}

	baseDir := srcPath
	if !info.IsDir() {
		baseDir = filepath.Dir(srcPath)
	}

	err = filepath.Walk(srcPath, func(file string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		relPath, err := filepath.Rel(baseDir, file)
		if err != nil {
			return err
		}
		if relPath == "." {
			return nil
		}

		header, err := tar.FileInfoHeader(fi, fi.Name())
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(relPath)

		if err := tw.WriteHeader(header); err != nil {
			return err
		}

		if fi.Mode().IsRegular() {
			data, err := os.Open(file)
			if err != nil {
				return err
			}
			defer data.Close()
			if _, err := io.Copy(tw, data); err != nil {
				return err
			}
		}
		return nil
	})

	if err != nil {
		return "", err
	}

	if err := tw.Close(); err != nil {
		return "", err
	}
	if err := gw.Close(); err != nil {
		return "", err
	}

	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

func handleVersionCommand(ctx context.Context, client *DaemonClient, args []string) {
	fs := flag.NewFlagSet("version", flag.ExitOnError)
	clientOnly := fs.Bool("client", false, "Display client version only (do not query daemon)")
	fs.BoolVar(clientOnly, "c", false, "Display client version only")
	short := fs.Bool("short", false, "Print only the version number")
	fs.BoolVar(short, "s", false, "Print only the version number")
	asJSON := fs.Bool("json", false, "Output version information in JSON format")
	fs.BoolVar(asJSON, "j", false, "Output version information in JSON format")
	targetDaemon := fs.String("daemon", "", "Compute daemon address to query")
	_ = fs.Parse(args)

	if *targetDaemon != "" {
		client = NewDaemonClient(*targetDaemon)
	}

	clientInfo := version.Get("compute", "Compute CLI")

	if *short {
		fmt.Println(clientInfo.Version)
		return
	}

	var daemonInfo *DaemonVersion
	var daemonErr error
	if !*clientOnly && client != nil {
		queryCtx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		daemonInfo, daemonErr = client.GetVersion(queryCtx)
	}

	if shouldJSON(*asJSON) {
		res := map[string]interface{}{
			"client": clientInfo,
		}
		if daemonInfo != nil {
			res["daemon"] = daemonInfo
		} else if daemonErr != nil && !*clientOnly {
			res["daemon"] = map[string]string{
				"error": daemonErr.Error(),
			}
		}
		data, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(data))
		return
	}

	if *clientOnly || (daemonInfo == nil && daemonErr != nil) {
		fmt.Printf("%s\n\n", clientInfo.String())
		fmt.Println("Client Details:")
		fmt.Print(clientInfo.Detailed("  "))
		fmt.Println()
		if !*clientOnly && daemonErr != nil {
			fmt.Printf("\nDaemon (%s):\n  Status:      unreachable (%v)\n", client.BaseURL(), daemonErr)
		}
		return
	}

	fmt.Printf("%s\n\n", clientInfo.String())
	fmt.Println("Client:")
	fmt.Print(clientInfo.Detailed("  "))
	fmt.Println()

	if daemonInfo != nil {
		fmt.Printf("\nDaemon (%s):\n", client.BaseURL())
		if daemonInfo.Mode != "" {
			fmt.Printf("  Mode:        %s\n", daemonInfo.Mode)
		}
		fmt.Print(daemonInfo.Detailed("  "))
		fmt.Println()
	}
}
