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
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/term"

	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/gui"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/version"
)

const defaultDaemonAddr = "127.0.0.1:18080"

func main() {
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

	if len(os.Args) < 2 {
		printCommandError("no command specified.", "", "")
	}

	cmd := os.Args[1]
	if cmd == "-v" || cmd == "--version" || cmd == "-version" {
		cmd = "version"
	}
	client := NewDaemonClient(daemonAddr)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	switch cmd {
	case "version", "-v", "--version", "-version":
		handleVersionCommand(ctx, client, os.Args[2:])
		return

	case "ssh":
		handleSandboxSSH(context.Background(), client, os.Args[2:])
		return

	case "exec":
		handleExecCommand(ctx, client, os.Args[2:])
		return

	case "url":
		handleSandboxURL(ctx, client, os.Args[2:])
		return

	case "expose":
		handleExposeCommand(ctx, client, os.Args[2:])
		return

	case "ports":
		handlePortsCommand(ctx, client, os.Args[2:])
		return

	case "unexpose":
		handleUnexposeCommand(ctx, client, os.Args[2:])
		return

	case "auth":
		handleAuthCommand(ctx, client, os.Args[2:])
		return

	case "keys", "key", "ssh-keys":
		handleKeysCommand(ctx, client, os.Args[2:])
		return

	case "sandbox", "vm":
		handleSandboxCommand(ctx, client, os.Args[2:])
		return

	case "container", "containers":
		handleSandboxCommandWithDefaults(ctx, client, os.Args[2:], "podman")
		return

	case "file", "files":
		handleSandboxFileCommand(ctx, client, os.Args[2:])
		return

	case "cp":
		handleSandboxCpCommand(ctx, client, os.Args[2:])
		return

	case "scp":
		handleSandboxScpCommand(ctx, client, os.Args[2:])
		return

	case "process", "processes", "ps":
		handleSandboxProcessCommand(ctx, client, os.Args[2:])
		return

	case "job", "jobs":
		handleJobCommand(ctx, client, os.Args[2:])
		return

	case "network", "net":
		handleNetworkCommand(ctx, client, os.Args[2:])
		return

	case "node", "nodes", "worker", "workers":
		handleWorkerCommand(ctx, client, os.Args[2:])
		return

	case "pool", "pools":
		handlePoolCommand(ctx, client, os.Args[2:])
		return

	case "image", "images":
		handleImageCommand(ctx, client, os.Args[2:])
		return

	case "doctor", "check":
		handleDoctorCommand(ctx, client, os.Args[2:])
		return

	case "template", "templates":
		handleTemplateCommand(ctx, client, os.Args[2:])
		return

	case "gui", "web", "ui":
		guiCmd := flag.NewFlagSet("gui", flag.ExitOnError)
		port := guiCmd.Int("port", 8080, "Port to serve the Web UI on")
		addr := guiCmd.String("addr", "0.0.0.0", "Address to bind the Web UI server to")
		targetDaemon := guiCmd.String("daemon", daemonAddr, "Compute daemon URL/address")
		guiCmd.Parse(os.Args[2:])

		listenAddr := fmt.Sprintf("%s:%d", *addr, *port)

		sigCtx, sigCancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer sigCancel()

		if err := gui.StartServer(sigCtx, listenAddr, *targetDaemon); err != nil {
			fmt.Fprintf(os.Stderr, "GUI server error: %v\n", err)
			os.Exit(1)
		}
		return

	case "completion", "autocomplete":
		handleCompletionCommand(os.Args[2:])
		return

	case "__complete":
		if len(os.Args) >= 3 {
			quickCtx, quickCancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
			defer quickCancel()
			switch os.Args[2] {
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
		if len(os.Args) > 2 {
			if help, ok := commandHelp[os.Args[2]]; ok {
				fmt.Println(help)
				return
			}
		}
		printUsage()
		return

	default:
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
	fmt.Fprintln(w, "  doctor, check      Print daemon readiness checks with remediation for failures")
	fmt.Fprintln(w, "  version, -v        Display version, build, and release information (--client, --short, --json)")
	fmt.Fprintln(w, "  gui, web, ui       Launch the Web UI dashboard (--port, --addr, --daemon)")
	fmt.Fprintln(w, "  completion         Generate shell autocompletion script (bash, zsh, fish)")
	fmt.Fprintln(w, "  help               Show help documentation")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Global Options:")
	fmt.Fprintln(w, "  COMPUTE_DAEMON      Daemon address (default: 127.0.0.1:18080)")
}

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
		if err := listCmd.Parse(args[1:]); err != nil {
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
		if *asJSON {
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
		createCmd.Parse(subArgs)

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

		if *startNow || *bootNow {
			fmt.Printf("Booting sandbox %s...\n", v.Name)
			runningVM, err := client.RunVM(ctx, v.ID)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error booting sandbox %s: %v\n", v.Name, err)
				os.Exit(1)
			}
			v = runningVM
			fmt.Printf("Sandbox Started: ID=%s Name=%s IP=%s Status=%s\n",
				v.ID, v.Name, v.IPAddress, v.Status)
			if v.Status == db.StatusQueued {
				printQueuedHint(ctx, client, v)
			}
		}

		if *buildCommand != "" {
			if !(*startNow || *bootNow) {
				fmt.Printf("Booting sandbox %s for build command execution...\n", v.Name)
				runningVM, err := client.RunVM(ctx, v.ID)
				if err != nil {
					fmt.Fprintf(os.Stderr, "Error booting sandbox %s: %v\n", v.Name, err)
					os.Exit(1)
				}
				v = runningVM
				fmt.Printf("Sandbox Started: ID=%s Name=%s IP=%s Status=%s\n",
					v.ID, v.Name, v.IPAddress, v.Status)
			}
			fmt.Printf("Executing build command on %s (%s):\n", v.Name, *buildCommand)
			exitCode := 0
			streamErr := ""
			err := client.ExecVMStream(ctx, v.ID, vm.ExecRequest{
				Command: *buildCommand,
				User:    *execUser,
			}, func(ev vm.ExecStreamEvent) error {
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
			fmt.Printf("Build command completed successfully (exit 0).\n")
		}

	case "start", "run":
		if len(subArgs) < 1 {
			printCommandError("missing required argument for 'sandbox start'.", "Usage: compute sandbox start <name|id|pattern>...", "sandbox")
		}
		targets, err := resolveSandboxTargets(ctx, client, subArgs)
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
		for _, res := range results {
			if res.err != nil {
				fmt.Fprintf(os.Stderr, "Error starting sandbox %s: %v\n", res.id, res.err)
				hasErr = true
			} else if res.v != nil {
				fmt.Printf("Sandbox Started: ID=%s Name=%s IP=%s Status=%s", res.v.ID, res.v.Name, res.v.IPAddress, res.v.Status)
				if res.v.PID > 0 {
					fmt.Printf(" PID=%d", res.v.PID)
				}
				fmt.Println()
			}
		}
		if hasErr {
			os.Exit(1)
		}

	case "stop":
		if len(subArgs) < 1 {
			printCommandError("missing required argument for 'sandbox stop'.", "Usage: compute sandbox stop <name|id|pattern>...", "sandbox")
		}
		targets, err := resolveSandboxTargets(ctx, client, subArgs)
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
		for _, res := range results {
			if res.err != nil {
				fmt.Fprintf(os.Stderr, "Error stopping sandbox %s: %v\n", res.id, res.err)
				hasErr = true
			} else if res.v != nil {
				fmt.Printf("Sandbox Stopped: ID=%s Name=%s Status=%s\n", res.v.ID, res.v.Name, res.v.Status)
			}
		}
		if hasErr {
			os.Exit(1)
		}

	case "save-state", "snapshot":
		if len(subArgs) < 1 {
			printCommandError("missing required argument for 'sandbox save-state'.", "Usage: compute sandbox save-state <name|id>", "sandbox")
		}
		targets, err := resolveSandboxTargets(ctx, client, subArgs[:1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error resolving sandbox target: %v\n", err)
			os.Exit(1)
		}
		v, err := client.SaveState(ctx, targets[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error saving sandbox state: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Sandbox Snapshot Saved: ID=%s Name=%s Status=%s Snapshot=%s\n",
			v.ID, v.Name, v.Status, v.SnapshotPath)

	case "resume":
		if len(subArgs) < 1 {
			printCommandError("missing required argument for 'sandbox resume'.", "Usage: compute sandbox resume <name|id>", "sandbox")
		}
		targets, err := resolveSandboxTargets(ctx, client, subArgs[:1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error resolving sandbox target: %v\n", err)
			os.Exit(1)
		}
		v, err := client.ResumeVM(ctx, targets[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error resuming sandbox: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Sandbox Resumed: ID=%s Name=%s Status=%s\n", v.ID, v.Name, v.Status)

	case "delete", "rm":
		if len(subArgs) < 1 {
			printCommandError("missing required argument for 'sandbox delete'.", "Usage: compute sandbox delete <name|id|pattern>...", "sandbox")
		}
		targets, err := resolveSandboxTargets(ctx, client, subArgs)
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
		for _, res := range results {
			if res.err != nil {
				fmt.Fprintf(os.Stderr, "Error deleting sandbox %s: %v\n", res.id, res.err)
				hasErr = true
			} else {
				fmt.Printf("Sandbox Deleted: ID=%s\n", res.id)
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
		if len(subArgs) < 1 {
			printCommandError("missing required sandbox name or ID.", "Usage: compute sandbox info <name|id|hostname>", helpKey)
		}
		v, err := resolveSandboxReference(ctx, client, subArgs[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error inspecting sandbox: %v\n", err)
			os.Exit(1)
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

func connectSandboxConsole(ctx context.Context, client *DaemonClient, v *db.VM) {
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
				fmt.Fprintf(os.Stderr, "Console unavailable for '%s' (HTTP 409 Conflict): %s\nTip: ensure the sandbox is running and supports console attach (or try 'compute ssh %s').\n", v.Name, detail, v.Name)
				os.Exit(1)
			case http.StatusNotImplemented:
				fmt.Fprintf(os.Stderr, "Interactive console is not supported for sandbox '%s' (runtime=%s, HTTP 501 Not Implemented): %s\nTip: use 'compute ssh %s' to connect instead.\n", v.Name, vmRuntimeLabel(v), detail, v.Name)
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
	for {
		msgType, data, rErr := wsConn.Read(wsCtx)
		if rErr != nil {
			break
		}
		if msgType == websocket.MessageText && len(data) > 0 && data[0] == '{' {
			var ctrl struct {
				Type string `json:"type"`
				Code int    `json:"code"`
			}
			if jErr := json.Unmarshal(data, &ctrl); jErr == nil && ctrl.Type == "exit" {
				exitCode = ctrl.Code
				continue
			}
		}
		_, _ = os.Stdout.Write(data)
	}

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
		connectSandboxConsole(ctx, client, v)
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

		wsCtx, wsCancel := context.WithCancel(context.Background())
		defer wsCancel()

		wsConn, err := client.DialSSHWebSocket(wsCtx, canonicalID, query)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error connecting to sandbox SSH via daemon: %v\n", err)
			os.Exit(1)
		}
		defer wsConn.Close(websocket.StatusNormalClosure, "client exit")

		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		go func() {
			<-sigCh
			_ = wsConn.Close(websocket.StatusNormalClosure, "interrupted")
			os.Exit(130)
		}()

		done := make(chan struct{})

		// Stdin -> WebSocket
		go func() {
			defer close(done)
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

		wsCancel()
		<-done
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

	wsCtx, wsCancel := context.WithCancel(context.Background())
	defer wsCancel()

	wsConn, err := client.DialSSHWebSocket(wsCtx, canonicalID, query)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error connecting to sandbox SSH via daemon: %v\n", err)
		os.Exit(1)
	}
	defer wsConn.Close(websocket.StatusNormalClosure, "client exit")

	var oldState *term.State
	if isTerminal && usePTY {
		oldState, err = term.MakeRaw(int(os.Stdin.Fd()))
		if err == nil {
			defer term.Restore(int(os.Stdin.Fd()), oldState)
		}
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		<-sigCh
		if oldState != nil {
			_ = term.Restore(int(os.Stdin.Fd()), oldState)
		}
		_ = wsConn.Close(websocket.StatusNormalClosure, "interrupted")
		os.Exit(130)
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
				return
			}
		}
	}()

	exitCode := 0
	for {
		msgType, data, rErr := wsConn.Read(wsCtx)
		if rErr != nil {
			break
		}
		if msgType == websocket.MessageText && len(data) > 0 && data[0] == '{' {
			var ctrl struct {
				Type string `json:"type"`
				Code int    `json:"code"`
			}
			if jErr := json.Unmarshal(data, &ctrl); jErr == nil && ctrl.Type == "exit" {
				exitCode = ctrl.Code
				continue
			}
		}
		_, _ = os.Stdout.Write(data)
	}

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
	userFlag := execCmd.String("user", "", "SSH user (default: compute)")

	const usage = "Usage: compute sandbox exec [flags] [user@]<name|id> [--] <command...>"
	if err := execCmd.Parse(args); err != nil {
		printCommandError("invalid exec flags.", usage, "sandbox")
	}
	rest := execCmd.Args()
	if len(rest) < 1 {
		printCommandError("missing sandbox target for exec.", usage, "sandbox")
	}

	target := rest[0]
	user := "compute"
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

	if *jsonOut {
		*noStream = true
	}
	if *noStream {
		resp, err := client.ExecVM(ctx, vmID, req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Exec error: %v\n", err)
			os.Exit(1)
		}
		if *jsonOut {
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

		spec := api.JobSpec{
			ImageID:        *image,
			Architecture:   targetArch,
			VCPUs:          *vcpus,
			MemoryMB:       *mem,
			Command:        cmdArgs,
			CWD:            *cwd,
			Files:          filesPayload,
			TimeoutSeconds: *timeout,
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
		if job.ResultJSON != "" {
			fmt.Printf("  Result:   %s\n", job.ResultJSON)
		}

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
	// Preserve top-level invite_id and runtime/capability fields when node/data is nested.
	if string(payload) != string(raw) {
		var top struct {
			InviteID         string          `json:"invite_id,omitempty"`
			CapabilitiesJSON string          `json:"capabilities_json,omitempty"`
			Capabilities     json.RawMessage `json:"capabilities,omitempty"`
			Runtimes         json.RawMessage `json:"runtimes,omitempty"`
		}
		if json.Unmarshal(raw, &top) == nil {
			if ev.InviteID == "" {
				ev.InviteID = top.InviteID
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
	if inviteID != "" && ev.InviteID != "" && ev.InviteID == inviteID {
		return true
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
	var labels stringSliceFlag
	fs.Var(&labels, "label", "Node label in key=value format (repeatable)")
	reusable := fs.Bool("reusable", false, "Allow multiple nodes to join with this invite")
	maxUses := fs.Int("max-uses", 0, "Maximum number of joins allowed")
	expires := fs.String("expires", "1h", "Invite expiration duration (e.g. 15m, 1h, 24h, 7d)")
	wait := fs.Bool("wait", false, "Wait on /api/v1/ws until the node connects")
	waitTimeout := fs.String("wait-timeout", "5m", "Timeout for --wait (e.g. 5m, 10m)")
	asJSON := fs.Bool("json", false, "Output result as JSON")

	reordered := reorderFlagsFirst(args, map[string]bool{
		"name":         true,
		"pool":         true,
		"runtimes":     true,
		"label":        true,
		"max-uses":     true,
		"expires":      true,
		"wait-timeout": true,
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

	req := CreateNodeInviteRequest{
		Name:             strings.TrimSpace(*name),
		PoolID:           strings.TrimSpace(*pool),
		Labels:           labelMap,
		Runtimes:         parsedRuntimes,
		Reusable:         *reusable,
		MaxUses:          *maxUses,
		ExpiresInSeconds: int64(expDur / time.Second),
	}

	inv, err := client.CreateNodeInvite(ctx, req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating node invite: %v\n", err)
		os.Exit(1)
	}

	if *asJSON && !*wait {
		data, _ := json.MarshalIndent(inv, "", "  ")
		fmt.Println(string(data))
		return
	}

	if !*asJSON {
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
			installCmd = fmt.Sprintf("sudo compute-worker run --control-plane %s --token %s%s%s", client.baseURL, inv.Token, nameFlag, poolFlag)
		}
		if installCmd != "" {
			fmt.Println()
			fmt.Println("Run on the target node:")
			fmt.Printf("  %s\n", installCmd)
		}
		if inv.DockerComposeCommand != "" {
			fmt.Println()
			fmt.Println("Or with Docker Compose:")
			fmt.Printf("  %s\n", inv.DockerComposeCommand)
		}
	}

	if !*wait {
		return
	}

	if *asJSON {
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

	if *asJSON {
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
		if *asJSON {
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
		if *asJSON {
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

func handleWorkerCommand(ctx context.Context, client *DaemonClient, args []string) {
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
		if *asJSON {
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

	case "revoke":
		fs := flag.NewFlagSet("node revoke", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output result as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		if fs.NArg() < 1 {
			printCommandError("missing required node ID or name.", "Usage: compute node revoke <id|name> [--json]", "node")
		}
		target := fs.Arg(0)
		if err := client.RevokeWorkerNode(ctx, target); err != nil {
			fmt.Fprintf(os.Stderr, "Error revoking node: %v\n", err)
			os.Exit(1)
		}
		if *asJSON {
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
		fmt.Printf("  COMPUTE_CONTROL_PLANE=%s COMPUTE_WORKER_TOKEN=%s%s COMPUTE_POOL_ID=%s docker compose -f docker-compose.worker.yml up -d\n", client.baseURL, resp.Token, dockerNameEnv, *pool)
		fmt.Println()
		fmt.Println("Or run with the compute-worker binary directly:")
		fmt.Printf("  sudo compute-worker run --control-plane %s --token %s%s --pool %s\n", client.baseURL, resp.Token, nameFlag, *pool)

	case "info":
		if len(args) < 2 {
			printCommandError("missing required worker ID.", "Usage: compute worker info <id>", "worker")
		}
		wrk, err := client.GetWorker(ctx, args[1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error getting worker: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Worker Details: %s\n", wrk.ID)
		fmt.Printf("  Name:         %s\n", wrk.Name)
		fmt.Printf("  Pool:         %s\n", wrk.PoolID)
		fmt.Printf("  Status:       %s\n", wrk.Status)
		fmt.Printf("  Arch:         %s\n", wrk.Arch)
		fmt.Printf("  Capabilities: %s\n", wrk.CapabilitiesJSON)

	case "cordon":
		if len(args) < 2 {
			printCommandError("missing required worker ID.", "Usage: compute worker cordon <id>", "worker")
		}
		if err := client.CordonWorker(ctx, args[1]); err != nil {
			fmt.Fprintf(os.Stderr, "Error cordoning worker: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Worker %s cordoned\n", args[1])

	case "uncordon":
		if len(args) < 2 {
			printCommandError("missing required worker ID.", "Usage: compute worker uncordon <id>", "worker")
		}
		if err := client.UncordonWorker(ctx, args[1]); err != nil {
			fmt.Fprintf(os.Stderr, "Error uncordoning worker: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Worker %s uncordoned\n", args[1])

	case "drain":
		if len(args) < 2 {
			printCommandError("missing required worker ID.", "Usage: compute worker drain <id>", "worker")
		}
		if err := client.DrainWorker(ctx, args[1]); err != nil {
			fmt.Fprintf(os.Stderr, "Error draining worker: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Worker %s draining\n", args[1])

	case "migrate":
		handleWorkerMigrateCommand(ctx, client, args[1:])

	case "delete", "rm":
		if len(args) < 2 {
			printCommandError("missing required worker ID.", "Usage: compute worker delete <id>", "worker")
		}
		if err := client.DeleteWorker(ctx, args[1]); err != nil {
			fmt.Fprintf(os.Stderr, "Error deleting worker: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Worker %s removed\n", args[1])

	default:
		printCommandError(fmt.Sprintf("unknown worker command '%s'.", sub), "", "worker")
	}
}

// Pool Command Implementation
func handlePoolCommand(ctx context.Context, client *DaemonClient, args []string) {
	if printHelpIfRequested("pool", args) {
		return
	}
	if len(args) == 0 {
		fmt.Printf("%s\n\n", commandHelp["pool"])
		return
	}
	if args[0] == "list" || args[0] == "ls" {
		pools, err := client.ListPools(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error listing pools: %v\n", err)
			os.Exit(1)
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
		if len(args) < 2 {
			printCommandError("missing required pool name.", "Usage: compute pool create <name>", "pool")
		}
		pool, err := client.CreatePool(ctx, args[1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error creating pool: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Pool created: ID=%s Name=%s\n", pool.ID, pool.Name)

	case "migrate":
		handlePoolMigrateCommand(ctx, client, args[1:])

	case "delete", "rm":
		if len(args) < 2 {
			printCommandError("missing required pool ID.", "Usage: compute pool delete <id>", "pool")
		}
		if err := client.DeletePool(ctx, args[1]); err != nil {
			fmt.Fprintf(os.Stderr, "Error deleting pool: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Pool %s deleted\n", args[1])

	default:
		printCommandError(fmt.Sprintf("unknown pool command '%s'.", sub), "", "pool")
	}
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

func handleSandboxMigrateCommand(ctx context.Context, client *DaemonClient, args []string) {
	fs := flag.NewFlagSet("sandbox migrate", flag.ExitOnError)
	targetWorker := fs.String("worker", "", "Destination worker node ID or name")
	targetPool := fs.String("pool", "", "Destination worker pool ID or name")
	startFlag := fs.Bool("start", false, "Start sandbox on target after migration (defaults to keeping current run state)")
	_ = fs.Parse(reorderFlagsFirst(args, map[string]bool{
		"worker": true,
		"pool":   true,
	}))
	if fs.NArg() < 1 {
		printCommandError("missing required sandbox name or ID.", "Usage: compute sandbox migrate <name|id> [--worker <id|name>] [--pool <id|name>] [--start=true|false]", "sandbox")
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
	fmt.Printf("Sandbox %s (%s): migrated to worker %s (pool=%s status=%s)\n",
		migrated.Name, migrated.ID, migrated.WorkerID, migrated.PoolID, migrated.Status)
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

// handleDoctorCommand renders the daemon readiness report with remediation.
func handleDoctorCommand(ctx context.Context, client *DaemonClient, args []string) {
	_ = args
	report, err := client.GetReadiness(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: cannot reach the Compute daemon: %v\n", err)
		fmt.Fprintln(os.Stderr, "Check that the daemon is running and COMPUTE_DAEMON points at it (default 127.0.0.1:18080).")
		os.Exit(1)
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
		fmt.Printf("  ID:       %s\n", img.ID)
		kind := img.Kind
		if kind == "" {
			kind = "custom"
		}
		fmt.Printf("  Kind:     %s\n", kind)
		fmt.Printf("  Status:   %s\n", img.Status)
		fmt.Printf("  Size:     %d MB\n", img.SizeMB)
		fmt.Printf("  Packages: %s\n", strings.Join(img.Packages, ", "))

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

func handleNetworkCommand(ctx context.Context, client *DaemonClient, args []string) {
	if printHelpIfRequested("network", args) {
		return
	}
	if len(args) == 0 {
		args = []string{"status"}
	}
	switch args[0] {
	case "create":
		fs := flag.NewFlagSet("network create", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		cidr := fs.String("cidr", "", "Subnet CIDR (e.g. 10.200.1.0/24)")
		egress := fs.String("egress", "nat", "Egress mode: nat or none")
		noDNS := fs.Bool("no-dns", false, "Disable internal DNS resolution on this network")
		asJSON := fs.Bool("json", false, "Output created network as JSON")
		reordered := reorderFlagsFirst(args[1:], map[string]bool{
			"cidr":   true,
			"egress": true,
		})
		if err := fs.Parse(reordered); err != nil {
			os.Exit(1)
		}
		if fs.NArg() < 1 {
			printCommandError("missing required network name.", "Usage: compute network create <name> [--cidr <cidr>] [--egress nat|none] [--no-dns] [--json]", "network")
		}
		name := strings.TrimSpace(fs.Arg(0))
		if name == "" {
			printCommandError("network name cannot be empty.", "Usage: compute network create <name> [--cidr <cidr>] [--egress nat|none] [--no-dns] [--json]", "network")
		}
		egressMode := strings.ToLower(strings.TrimSpace(*egress))
		if egressMode != "nat" && egressMode != "none" {
			printCommandError(fmt.Sprintf("invalid --egress %q (expected 'nat' or 'none').", *egress), "Usage: compute network create <name> [--cidr <cidr>] [--egress nat|none] [--no-dns] [--json]", "network")
		}
		dnsEnabled := !*noDNS
		req := CreateNetworkRequest{
			Name:       name,
			CIDR:       strings.TrimSpace(*cidr),
			EgressMode: egressMode,
			DNSEnabled: &dnsEnabled,
		}
		netRec, err := client.CreateNetwork(ctx, req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error creating network: %v\n", err)
			os.Exit(1)
		}
		if *asJSON {
			data, _ := json.MarshalIndent(netRec, "", "  ")
			fmt.Println(string(data))
			return
		}
		dnsLabel := "disabled"
		if netRec.DNSEnabled {
			dnsLabel = "enabled"
		}
		fmt.Println("Network Created Successfully")
		fmt.Printf("  ID:       %s\n", netRec.ID)
		fmt.Printf("  Name:     %s\n", netRec.Name)
		fmt.Printf("  CIDR:     %s\n", netRec.CIDR)
		fmt.Printf("  Gateway:  %s\n", netRec.GatewayIP)
		fmt.Printf("  Egress:   %s\n", netRec.EgressMode)
		fmt.Printf("  DNS:      %s\n", dnsLabel)
		if netRec.VNI > 0 {
			fmt.Printf("  VNI:      %d\n", netRec.VNI)
		}

	case "status", "info", "show":
		info, err := client.GetNetworkInfo(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error fetching network status: %v\n", err)
			os.Exit(1)
		}
		nat := "disabled"
		if info.NATEnabled {
			nat = "enabled"
		}
		fmt.Printf("Mode:             %s\n", info.Mode)
		fmt.Printf("Bridge Interface: %s\n", info.BridgeName)
		fmt.Printf("Bridge IP:        %s\n", info.BridgeIP)
		fmt.Printf("Subnet:           %s\n", info.SubnetCIDR)
		fmt.Printf("Gateway:          %s\n", info.GatewayIP)
		fmt.Printf("Netmask:          %s\n", info.Netmask)
		fmt.Printf("NAT Masquerading: %s\n", nat)
		fmt.Printf("Bridge Active:    %t\n", info.BridgeActive)
		fmt.Printf("Allocated IPs:    %d\n", info.AllocatedIPs)
		if len(info.ActiveTAPs) > 0 {
			fmt.Printf("Active TAPs:      %s\n", strings.Join(info.ActiveTAPs, ", "))
		}

	case "list", "ls":
		fs := flag.NewFlagSet("network list", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output networks as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		nets, err := client.ListNetworks(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error listing networks: %v\n", err)
			os.Exit(1)
		}
		if *asJSON {
			if nets == nil {
				nets = []*NetworkRecord{}
			}
			data, _ := json.MarshalIndent(nets, "", "  ")
			fmt.Println(string(data))
			return
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "ID\tNAME\tCIDR\tGATEWAY\tEGRESS\tDNS\tATTACHED")
		for _, n := range nets {
			gw := n.GatewayIP
			if gw == "" {
				gw = "-"
			}
			egress := n.EgressMode
			if egress == "" {
				egress = "-"
			}
			dnsLabel := "disabled"
			if n.DNSEnabled {
				dnsLabel = "enabled"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%d\n", n.ID, n.Name, n.CIDR, gw, egress, dnsLabel, n.AllocationsCount)
		}
		_ = w.Flush()

	case "inspect":
		fs := flag.NewFlagSet("network inspect", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output network details as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		if fs.NArg() < 1 {
			printCommandError("missing required network or sandbox identifier.", "Usage: compute network inspect <name|id> [--json]", "network")
		}
		target := fs.Arg(0)
		detail, err := client.GetNetwork(ctx, target)
		if err == nil {
			if *asJSON {
				data, _ := json.MarshalIndent(detail, "", "  ")
				fmt.Println(string(data))
				return
			}
			dnsLabel := "disabled"
			if detail.DNSEnabled {
				dnsLabel = "enabled"
			}
			egress := detail.EgressMode
			if egress == "" {
				egress = "-"
			}
			gw := detail.GatewayIP
			if gw == "" {
				gw = "-"
			}
			fmt.Printf("Network:    %s (%s)\n", detail.Name, detail.ID)
			fmt.Printf("CIDR:       %s\n", detail.CIDR)
			fmt.Printf("Gateway:    %s\n", gw)
			fmt.Printf("Egress:     %s\n", egress)
			fmt.Printf("DNS:        %s\n", dnsLabel)
			if detail.VNI > 0 {
				fmt.Printf("VNI:        %d\n", detail.VNI)
			}
			if len(detail.Allocations) > 0 {
				fmt.Println("Attached Sandboxes:")
				w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
				fmt.Fprintln(w, "  VM ID\tNAME\tIP\tMAC\tDNS NAME\tSTATUS")
				for _, a := range detail.Allocations {
					vmName := a.VMName
					if vmName == "" {
						vmName = "-"
					}
					ip := a.IP
					if ip == "" {
						ip = "-"
					}
					mac := a.MAC
					if mac == "" {
						mac = "-"
					}
					dnsName := a.DNSName
					if dnsName == "" {
						dnsName = "-"
					}
					status := a.Status
					if status == "" {
						status = "-"
					}
					fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\t%s\n", a.VMID, vmName, ip, mac, dnsName, status)
				}
				_ = w.Flush()
			} else if detail.AllocationsCount > 0 {
				fmt.Printf("Attached:   %d\n", detail.AllocationsCount)
			} else {
				fmt.Println("Attached Sandboxes: none")
			}
			if len(detail.DNSNames) > 0 {
				fmt.Printf("DNS Names:  %s\n", strings.Join(detail.DNSNames, ", "))
			}
			return
		}
		if !isNotFoundError(err) {
			fmt.Fprintf(os.Stderr, "Error inspecting network: %v\n", err)
			os.Exit(1)
		}

		res, legacyErr := client.InspectNetwork(ctx, target)
		if legacyErr != nil {
			fmt.Fprintf(os.Stderr, "Error inspecting network: %v\n", legacyErr)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "Note: named network %q not found; falling back to legacy VM network inspect (deprecated; use 'compute sandbox info %s').\n", target, target)
		if *asJSON {
			data, _ := json.MarshalIndent(res, "", "  ")
			fmt.Println(string(data))
			return
		}
		reach := "Unreachable"
		if res.Reachable {
			reach = "Reachable"
		}
		fmt.Printf("VM:             %s (%s)\n", res.VMName, res.VMID)
		fmt.Printf("Status:         %s\n", res.Status)
		fmt.Printf("IPv4 Address:  %s\n", res.IPAddress)
		fmt.Printf("Public IP:      %s\n", res.PublicIP)
		fmt.Printf("MAC Address:    %s\n", res.MACAddress)
		fmt.Printf("TAP Device:     %s\n", res.TAPDevice)
		fmt.Printf("Bridge:         %s\n", res.BridgeName)
		fmt.Printf("Gateway:        %s\n", res.Gateway)
		fmt.Printf("Connectivity:   %s\n", reach)
		if res.Connectivity != "" {
			fmt.Printf("Details:        %s\n", res.Connectivity)
		}

	case "delete", "rm":
		fs := flag.NewFlagSet("network delete", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		force := fs.Bool("force", false, "Force delete network even if sandboxes are attached")
		asJSON := fs.Bool("json", false, "Output deletion result as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		if fs.NArg() < 1 {
			printCommandError("missing required network name or id.", "Usage: compute network delete <name|id> [--force] [--json]", "network")
		}
		target := fs.Arg(0)
		if err := client.DeleteNetwork(ctx, target, *force); err != nil {
			fmt.Fprintf(os.Stderr, "Error deleting network: %v\n", err)
			os.Exit(1)
		}
		if *asJSON {
			data, _ := json.MarshalIndent(map[string]interface{}{
				"status":  "deleted",
				"network": target,
				"force":   *force,
			}, "", "  ")
			fmt.Println(string(data))
			return
		}
		fmt.Printf("Network Deleted: %s\n", target)

	case "allocations":
		fs := flag.NewFlagSet("network allocations", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output allocations as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		if fs.NArg() >= 1 {
			target := fs.Arg(0)
			allocs, err := client.ListNetworkAllocationsByNetwork(ctx, target)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error listing network allocations: %v\n", err)
				os.Exit(1)
			}
			if *asJSON {
				if allocs == nil {
					allocs = []*NetworkAllocation{}
				}
				data, _ := json.MarshalIndent(allocs, "", "  ")
				fmt.Println(string(data))
				return
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "VM ID\tNAME\tIP\tMAC\tDNS NAME\tNODE\tSTATUS")
			for _, a := range allocs {
				vmName := a.VMName
				if vmName == "" {
					vmName = "-"
				}
				ip := a.IP
				if ip == "" {
					ip = "-"
				}
				mac := a.MAC
				if mac == "" {
					mac = "-"
				}
				dnsName := a.DNSName
				if dnsName == "" {
					dnsName = "-"
				}
				nodeID := a.NodeID
				if nodeID == "" {
					nodeID = "-"
				}
				status := a.Status
				if status == "" {
					status = "-"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", a.VMID, vmName, ip, mac, dnsName, nodeID, status)
			}
			_ = w.Flush()
			return
		}
		allocs, err := client.GetNetworkAllocations(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error listing network allocations: %v\n", err)
			os.Exit(1)
		}
		if *asJSON {
			if allocs == nil {
				allocs = []*db.NetworkAllocation{}
			}
			data, _ := json.MarshalIndent(allocs, "", "  ")
			fmt.Println(string(data))
			return
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "VM ID\tNAME\tSTATUS\tIP ADDRESS\tPUBLIC IP\tMAC\tTAP")
		for _, a := range allocs {
			pub := a.PublicIP
			if pub == "" {
				pub = "-"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", a.VMID, a.VMName, a.Status, a.IPAddress, pub, a.MACAddress, a.TAPDevice)
		}
		_ = w.Flush()

	case "prune":
		pruned, err := client.PruneNetwork(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error pruning network: %v\n", err)
			os.Exit(1)
		}
		if len(pruned) == 0 {
			fmt.Println("Network is clean; no orphaned TAP devices or stale allocations found.")
		} else {
			for _, item := range pruned {
				fmt.Printf("Pruned: %s\n", item)
			}
			fmt.Printf("Network is clean; pruned %d orphaned item(s).\n", len(pruned))
		}

	case "config":
		fs := flag.NewFlagSet("network config", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		asJSON := fs.Bool("json", false, "Output network config as JSON")
		if err := fs.Parse(reorderFlagsFirst(args[1:], nil)); err != nil {
			os.Exit(1)
		}
		cfg, err := client.GetNetworkConfig(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error fetching network config: %v\n", err)
			os.Exit(1)
		}
		if *asJSON {
			data, _ := json.MarshalIndent(cfg, "", "  ")
			fmt.Println(string(data))
			return
		}
		fmt.Printf("Mode:             %s\n", cfg.Mode)
		fmt.Printf("Bridge Interface: %s\n", cfg.BridgeName)
		fmt.Printf("Bridge IP:        %s\n", cfg.BridgeIP)
		fmt.Printf("Subnet:           %s\n", cfg.SubnetCIDR)
		if cfg.GatewayIP != "" {
			fmt.Printf("Gateway:          %s\n", cfg.GatewayIP)
		}
		if cfg.PhysicalNIC != "" {
			fmt.Printf("Physical NIC:     %s\n", cfg.PhysicalNIC)
		}
		if cfg.BaseDomain != "" {
			fmt.Printf("Base Domain:      %s\n", cfg.BaseDomain)
		}

	case "port-forward":
		subArgs := args[1:]
		if len(subArgs) > 0 && (subArgs[0] == "list" || subArgs[0] == "ls") {
			subArgs = subArgs[1:]
		}
		fs := flag.NewFlagSet("network port-forward", flag.ContinueOnError)
		fs.SetOutput(os.Stderr)
		vmID := fs.String("vm", "", "Filter port forwards by VM ID")
		asJSON := fs.Bool("json", false, "Output port forwards as JSON")
		if err := fs.Parse(reorderFlagsFirst(subArgs, map[string]bool{"vm": true})); err != nil {
			os.Exit(1)
		}
		pfs, err := client.ListPortForwards(ctx, *vmID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error listing port forwards: %v\n", err)
			os.Exit(1)
		}
		if *asJSON {
			if pfs == nil {
				pfs = []*db.PortForward{}
			}
			data, _ := json.MarshalIndent(pfs, "", "  ")
			fmt.Println(string(data))
			return
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "ID\tVM\tGUEST PORT\tPUBLIC\tURL\tSTATUS")
		for _, pf := range pfs {
			vmLabel := pf.VMName
			if vmLabel == "" {
				vmLabel = pf.VMID
			}
			pubURL := pf.PublicURL
			if pubURL == "" {
				pubURL = "-"
			}
			fmt.Fprintf(w, "%s\t%s\t%d\t%t\t%s\t%s\n", pf.ID, vmLabel, pf.GuestPort, pf.Public, pubURL, pf.Status)
		}
		_ = w.Flush()

	default:
		printCommandError(fmt.Sprintf("unknown network command '%s'.", args[0]), "Usage: compute network create|list|inspect|delete|allocations|info|prune|config|port-forward", "network")
	}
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

	if *asJSON {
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
			fmt.Printf("\nDaemon (%s):\n  Status:      unreachable (%v)\n", client.baseURL, daemonErr)
		}
		return
	}

	fmt.Printf("%s\n\n", clientInfo.String())
	fmt.Println("Client:")
	fmt.Print(clientInfo.Detailed("  "))
	fmt.Println()

	if daemonInfo != nil {
		fmt.Printf("\nDaemon (%s):\n", client.baseURL)
		if daemonInfo.Mode != "" {
			fmt.Printf("  Mode:        %s\n", daemonInfo.Mode)
		}
		fmt.Print(daemonInfo.Detailed("  "))
		fmt.Println()
	}
}
