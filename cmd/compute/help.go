package main

import (
	"context"
	"fmt"
	"os"
	"path"
	"strings"
)

var commandHelp = map[string]string{
	"run": `Run a command inside the project's declarative compute.json environment.

Usage:
  compute run [flags] [--] <cmd...>

Flags:
  --fresh                  Run in a fresh ephemeral sandbox clone and delete on exit
  --no-internet            Disable network egress during command execution
  --runtime <rt>           Override sandbox runtime (firecracker, qemu, podman)
  --sync-back              Pull modified workspace files back to the host
  --env <K=V>              Set or override a non-secret environment variable (repeatable)
  --arch <arch>            Override target cluster architecture (amd64, arm64)
  --json                   Output structured JSON execution summary

Behavior:
  - Discovers compute.json by walking up from the current working directory.
  - Resolves and caches the environment via /api/v1/project-envs/resolve, reusing
    a warm sandbox when a lease is acquired or cloning an ephemeral sandbox when
    busy or when --fresh is set.
  - Syncs workspace changes incrementally via .compute-sync-manifest so untracked
    guest build caches (target/, node_modules/, .cache/) are preserved.
  - Injects declared dependencies.secrets strictly in memory from the host
    environment (never persisted to disk or logged).
  - Pulls declared workspace.outputs (or modified files with --sync-back) safely
    and propagates the guest exit code.

Shorthand Dispatch:
  When compute.json exists in the current directory (or a parent):
    compute <script> [args...]   runs scripts.<script> via 'compute run -- sh -c ...'
    compute <cmd> [args...]      runs 'compute run -- <cmd> [args...]'
  Built-in commands always win; edit-distance-1 typos of built-ins prompt for
  disambiguation instead of executing.`,

	"env": `Manage declarative compute.json project environments and cache entries.

Usage:
  compute env init [--force] [--json]
  compute env status [--arch <arch>] [--json]
  compute env rebuild [<id>] [--arch <arch>] [--json]
  compute env clean [<id>] [--all] [--max-cache-gb <n>] [--ttl-hours <n>] [--arch <arch>] [--json]

Commands:
  init                     Generate a starter compute.json for the current project (--force to overwrite).
  status                   Compute the project env_hash and display daemon cache status.
  rebuild                  Mark the project's cached environment for rebuild.
  clean                    Delete the project's cached environment (or prune stale entries with --all).`,

	"sandbox": `Manage isolated Firecracker sandboxes.
Supports Firecracker microVMs, QEMU full VMs, and Podman containers.

Usage:
  compute sandbox list [--runtime <firecracker|qemu|podman>] [--json]
  compute sandbox create [flags]
  compute sandbox start|stop|pause|save-state|resume|delete <name|id|pattern>...
  compute sandbox protect|unprotect <name|id>
  compute sandbox network-isolation <name|id> <account|isolated>
  compute sandbox migrate <name|id> [--worker <id|name>] [--pool <id|name>] [--start=true|false]
  compute sandbox info <name|id|hostname>
  compute sandbox console <name|id|hostname>
  compute sandbox url [flags] <name|id|hostname>
  compute sandbox expose [flags] <name|id> <guest-port>
  compute sandbox ports <name|id>
  compute sandbox unexpose <name|id> <guest-port>
  compute sandbox file <read|write|list|mkdir|remove> <sandbox> [args...]
  compute sandbox cp <src> <dst>
  compute sandbox process <list|start|kill> <sandbox> [args...]
  compute sandbox exec [flags] [user@]<name|id> -- <command...>
  compute sandbox ssh [user@]<name|id|hostname> [<command...>]

Commands:
  list, ls                 List sandboxes with their runtime and URL or SSH name (--runtime, --json).
  create                   Create a sandbox (--name, --tier, --vcpus, --memory, --disk, --image, --template, --runtime <firecracker|qemu|podman>, --microvm, --full-vm, --container, --uefi, --iso <path>, --cmd <command>, --network <name>, --ssh-key <name|path>, --ssh-password, --startup-script <script|file|->, --startup-script-file <path>, --command <cmd>, --network-isolation <account|isolated>, --isolated, --protected, --start/--boot).
  start, run               Start one or more sandboxes.
  stop                     Stop one or more sandboxes.
  pause, save-state        Pause a running sandbox (Firecracker snapshot or QEMU QMP pause).
  resume                   Resume a sandbox from its snapshot.
  delete, rm               Delete one or more sandboxes.
  protect                  Enable deletion protection on a sandbox.
  unprotect                Disable deletion protection on a sandbox.
  network-isolation        Switch sandbox network access between 'account' (all account sandboxes) and 'isolated' (own sandbox only).
  migrate                  Migrate a sandbox's disk to another worker/pool (running sandboxes pre-copy online, stop cleanly for final sync, and start on target; override with --start=true|false).
  images                   Discover available base and custom rootfs images.
  templates                Discover available reusable sandbox templates.
  file                     Interact with sandbox filesystem (read, write, list, mkdir, remove).
  cp                       Copy files between local host and sandbox.
  process, ps              Inspect and manage background processes (list, start, kill).
  info, inspect, show      Display sandbox details, runtime, hostname, SSH command and URLs.
  console                  Attach to a sandbox's interactive console over WebSocket (/api/v1/vms/<id>/console).
  url                      Print the best HTTP URL, or the SSH name when no URL resolves.
  expose                   Publish a sandbox port on the daemon ingress URL.
  ports                    List guest ports exposed on a sandbox.
  unexpose                 Remove a sandbox port exposure.
  exec                     Execute a command inside a sandbox, streaming output live.
  ssh                      Open an SSH session to a sandbox (containers attach via console PTY unless --force-ssh).

Runtime flags (create):
  --runtime <kind>         Runtime backend: firecracker, qemu, or podman.
  --microvm                Shorthand for --runtime firecracker.
  --full-vm                Shorthand for --runtime qemu.
  --container              Shorthand for --runtime podman.
  --uefi                   Enable UEFI boot (sets runtime_config.uefi=true, QEMU full VMs).
  --iso <path>             Attach an ISO image (sets runtime_config.iso_path, QEMU full VMs).
  --cmd <command>          Container command override (sets runtime_config.cmd).
  --network <name>         Attach to a named shared network (sets network_id).

Exec flags (place before the sandbox target):
  --no-stream              Buffer output and print it only when the command finishes.
  --json                   Print the buffered result as JSON (implies --no-stream).
  --timeout <seconds>      Command timeout (0 = no timeout while streaming).
  --user <username>        SSH user (default: compute, or the user@target prefix).

URL flags:
  --json                   Print the full access model as JSON.
  --port <n>               Include the port-scoped ingress URL for guest port <n>.
  -u, --user <name>        SSH user (default: compute).
  -v, --verbose            Show every sandbox name plus SSH/URL hints.

Target patterns support shell-style matching. Quote '*' or other patterns:
  compute sandbox delete '*'
  compute sandbox stop 'dev-*'`,

	"container": `Manage Podman container sandboxes (alias for 'compute sandbox' with default --runtime podman).

Usage:
  compute container list [--json]
  compute container create [flags]
  compute container start|stop|rm|delete <name|id|pattern>...
  compute container exec [flags] <name|id> -- <command...>
  compute container console <name|id|hostname>
  compute container info <name|id|hostname>

Commands:
  list, ls                 List container sandboxes (filters to runtime=podman).
  create                   Create a container sandbox (--name, --image, --cmd, --network, --vcpus, --memory, --start/--boot).
  start, run               Start one or more containers.
  stop                     Stop one or more containers.
  delete, rm               Delete one or more containers.
  exec                     Execute a command inside a container.
  console                  Attach to the container's interactive console PTY over WebSocket.
  info, inspect, show      Display container details and runtime configuration.

Examples:
  compute container create --name redis --image redis:7
  compute container create --name app --image alpine:3.20 --cmd "sleep 3600" --network appnet
  compute container ls
  compute container exec redis -- redis-cli ping
  compute container console redis
  compute container rm redis`,

	"console": `Attach to a sandbox's interactive console over WebSocket.

Usage:
  compute [vm|sandbox|container] console <name|id|hostname>

Connects to /api/v1/vms/<id>/console using raw terminal mode when stdin is a
TTY, restoring terminal state on exit. Returns a clear message if the daemon
replies with HTTP 409 (console unavailable) or HTTP 501 (not supported).`,

	"file": `Manage files and directories inside running sandboxes.

Usage:
  compute sandbox file read <sandbox> <path> [--format text|base64]
  compute sandbox file write <sandbox> <path> [--content <data> | --file <path> | -]
  compute sandbox file list <sandbox> [path]
  compute sandbox file mkdir <sandbox> <path>
  compute sandbox file remove <sandbox> <path>

Actions:
  read                     Read and output file contents from the sandbox.
  write                    Write data from flag, file, or stdin to a remote file.
  list, ls                 List directory contents inside the sandbox (default: /workspace).
  mkdir                    Create a directory tree inside the sandbox.
  remove, rm               Delete a file or directory tree inside the sandbox.`,

	"cp": `Copy files between local filesystem and sandboxes.

Usage:
  compute sandbox cp <src> <dst>
  compute cp <src> <dst>

Examples:
  compute sandbox cp ./app.py my-box:/workspace/app.py
  compute sandbox cp my-box:/workspace/results.json ./results.json
  compute sandbox cp box-1:/workspace/data.bin box-2:/workspace/data.bin`,

	"scp": `Copy files and directories between the local host and sandboxes (scp-style).

Usage:
  compute scp [-r] <src> [<src>...] <dst>

Remote paths are written as <sandbox>:<path>; local paths as plain paths.
Directory sources require -r. A trailing slash on a remote directory source
(e.g. trigger:/home/) copies the directory's contents.

Flags:
  -r, --recursive     Recursively copy directories (required for directory sources).

Examples:
  compute scp ./file trigger:/home/        push a file into a sandbox
  compute scp trigger:/home/file ./        pull a file from a sandbox
  compute scp -r ./mydir trigger:/home/    push a directory tree
  compute scp -r trigger:/home/logs ./     pull a directory tree
  compute scp a.txt b.txt trigger:/tmp/    push multiple files

Transfers run as the sandbox's default user ('compute'); a user@ prefix on
the sandbox name is accepted and ignored.`,

	"process": `Inspect and manage processes inside running sandboxes.

Usage:
  compute sandbox process list <sandbox>
  compute sandbox process start <sandbox> [--cwd <path>] [--env KEY=VAL] [--] <command...>
  compute sandbox process kill <sandbox> <pid> [--signal SIGTERM|SIGKILL]

Actions:
  list, ls, ps             List running processes with PID, PPID, %CPU, %MEM, and command line.
  start, run               Launch a detached background process inside the sandbox.
  kill, signal             Send a termination signal (default SIGTERM) to a process.`,

	"url": `Print the best HTTP URL or SSH target for a sandbox.

Usage:
  compute url [flags] [user@]<name|id|hostname>

Flags:
  --json              Print the full access model as JSON.
  --port <n>          Include the port-scoped ingress URL for guest port <n>.
  -u, --user <name>   SSH user (default: compute).
  -v, --verbose       Show every sandbox name plus SSH/URL hints.

The HTTP URL is only printed when the sandbox DNS zone is expected to resolve.
Names under Tailscale's *.ts.net zone are answered by MagicDNS, so the command
prints the tailnet DNS name or sandbox IP instead and explains why.`,

	"expose": `Publish a sandbox port at its own origin.

Usage:
  compute expose [flags] <name|id> <guest-port>

Flags:
  --public            Publish without authentication (default)
  --private           Require tenant authentication
  --subdomain <name>  Preferred serve label (DNS-safe, made unique)
  --json              Print the port-forward record as JSON

Each exposure gets a dedicated origin so the app sees "/" as its root:
  subdomain mode  https://<sandbox>-<port>.<serve-domain>/
  port mode       https://<daemon-host>:<serve-port>/
  localhost       http://<sandbox>-<port>.localhost:<api-port>/

Redirects, SPA routing, cookies and WebSockets therefore work without URL
rewriting. Public URLs are reachable by anyone who knows them; --private
requires a tenant session or a short-lived serve token.`,

	"ports": `List guest ports exposed on a sandbox.

Usage:
  compute ports <name|id>

Flags:
  --json              Print the port-forward records as JSON`,

	"unexpose": `Remove a sandbox port exposure.

Usage:
  compute unexpose <name|id> <guest-port>`,

	"job": `Run and monitor distributed jobs.

Usage:
  compute job run [flags] -- <command...>
  compute job list
  compute job info <id>
  compute job phases <id>
  compute job logs <id>
  compute job cancel <id>

Commands:
  run                      Submit and run a distributed compute job.
  list, ls                 List recent jobs.
  info                     Display detailed job metadata, status, and environment.
  phases                   Display granular lifecycle phases (boot, env_setup, workload).
  logs                     Display or stream job output logs.
  cancel                   Cancel an active or queued job.

Run flags:
  --template <name>        Instant disk template for pre-configured environment
  --image, --base-image    Base image for job environment (default: daemon default image)
  --packages <list>        Comma-separated packages to pre-install during env_setup
  --setup-script <script>  Pre-flight shell script to execute during env_setup
  --pool <pool>            Target worker pool (default: default)
  --arch <arch>            Target architecture: amd64 or arm64 (default: host arch)
  --vcpus <n>              Number of vCPUs required (default: 2)
  --mem <MiB>              Memory size in MiB (default: 2048)
  --files <path>           Local directory or files to package and transfer
  --cwd <path>             Working directory inside the job sandbox (default: /workspace)
  --timeout <seconds>      Job timeout (0 = no timeout)
  --follow                 Follow and stream logs in real time (default: true)

Jobs run on a connected worker node, or in a local microVM on the daemon host
when no worker is connected (config: jobs.local_execution).`,

	"node": `Manage cluster nodes and node invites (aliased with 'worker').

'worker' is an alias of 'node'. Recommended 3-step workflow:
  1. Enroll & connect first (single unified directory /opt/compute-worker):
     compute node invite --wait
  2. Install dependencies cleanly over the control channel:
     compute node setup <id|name> --runtimes firecracker,qemu,podman --base-images --wait
  3. Post-install host control & clean rollback:
     compute node ssh <id|name>
     compute node rollback <id|name>

Usage:
  compute node invite [--name <name>] [--pool <pool>] [--runtimes auto|firecracker,qemu,podman] [--auto-provision] [--home /opt/compute-worker] [--label k=v] [--reusable] [--max-uses N] [--expires 1h] [--tailscale] [--tailscale-serve] [--tailscale-port 443] [--wait] [--wait-timeout 5m] [--json]
  compute node invites [list|ls|revoke <id>] [--json]
  compute node tailscale [status|serve on|serve off|on|off] [--port 443] [--json]
  compute node list [--json]
  compute node info <id|name> [--json]
  compute node probe <id|name> [--json]
  compute node setup <id|name> --runtimes <list> [--base-images] [--image-mode auto|download|prebuilt|build] [--wait] [--json]
  compute node profile <id|name> --runtimes <list> [--auto-provision] [--converge] [--json]
  compute node converge <id|name> [--json]
  compute node ssh <id|name> [--shell /bin/bash]
  compute node cordon <id|name>
  compute node uncordon <id|name>
  compute node drain <id|name>
  compute node migrate <id|name> [--target-worker <id|name>] [--target-pool <id|name>] [--cordon=true|false]
  compute node rollback <id|name> [--uninstall-host=true|false] [--keep-data] [--keep-record] [--yes|-y] [--json]
  compute node revoke <id|name> [--json]
  compute node delete <id|name>
  compute node token create [--pool <pool>] [--name <worker-name>]

Commands:
  invite                   Create a node invite with a thin connect-first install command
                           (installs into /opt/compute-worker) and rollback command.
                           With --wait, watches /api/v1/ws until the node connects.
  invites                  List or revoke node invites (list, ls, revoke <id>).
  list, ls                 List connected nodes with runtimes, CPU, MEM, DISK, and ARCH (--json).
  info                     Display detailed node specifications and capabilities.
  probe                    Re-probe host OS, worker home, runtimes, and readiness over the control channel.
  setup, provision         Install host dependencies (podman, firecracker, qemu, base_images, network_deps)
                           with streaming progress logs (--wait).
  profile                  Set desired runtimes and auto-provision policy for a node.
  converge                 Install any missing desired runtimes on a connected node.
  ssh, shell               Open an interactive PTY host shell over the authenticated worker WebSocket.
  cordon                   Mark a node as unschedulable.
  uncordon                 Restore a cordoned node to ready/schedulable state.
  drain                    Evict running jobs and cordon a node.
  migrate                  Migrate all sandboxes off a node (disk sync across nodes, --cordon=true|false).
  rollback, decommission   Clean two-sided rollback: uninstall worker home on host, revoke credentials,
                           and remove from master (prints local rollback command if offline).
  revoke                   Revoke a node's credentials and disconnect it from the cluster.
  delete, rm               Remove a node record from the cluster.
  token create             Legacy alias to generate a worker enrollment token.

Invite flags:
  --name <name>            Pin the invite to a node name.
  --pool <pool>            Target pool ID (default: default).
  --runtimes <list>        auto (default) or comma-separated: firecracker,qemu,podman.
  --auto-provision         Automatically install missing desired runtimes right after the node connects.
  --home <dir>             Unified worker home directory on target host (default: /opt/compute-worker).
  --label <k=v>            Attach a node label (repeatable).
  --reusable               Allow multiple nodes to join with this invite.
  --max-uses <n>           Maximum number of joins allowed (0 = default/unlimited if reusable).
  --expires <duration>     Invite expiry duration, e.g. 15m, 1h, 24h, 7d (default: 1h).
  --wait                   Wait on /api/v1/ws for node.joined and print summary.
  --wait-timeout <dur>     Timeout when waiting for node.joined (default: 5m).
  --json                   Output result as JSON.

Aliases:
  compute worker, compute workers, compute nodes`,

	"pool": `Manage worker pools.

Usage:
  compute pool list
  compute pool create <name>
  compute pool migrate <id|name> [--target-pool <id|name>] [--target-worker <id|name>] [--move-workers]
  compute pool delete <id>

Commands:
  list, ls                 List all worker pools.
  create                   Create a new worker pool.
  migrate                  Migrate a pool's sandboxes (and optionally workers via --move-workers) to a destination worker/pool.
  delete, rm               Delete an existing worker pool.`,

	"exec": `Execute commands inside a sandbox with live streaming output.

Usage:
  compute exec [flags] [user@]<name|id> [--] <command...>

Flags:
  --no-stream              Buffer output and print it only when the command finishes.
  --json                   Print the buffered result as JSON (implies --no-stream).
  --timeout <seconds>      Command timeout in seconds (0 = no timeout while streaming).
  --user <username>        SSH user (default: compute, or user@target prefix).
`,

	"image": `Manage base and custom rootfs images.

Usage:
  compute image list
  compute image build --name <name> [--base <image>] [--packages <a,b>] [--command <cmd>] [--size <MiB>] [--desc <text>]
  compute image inspect <name|id>
  compute image delete <name|id>

Commands:
  list, ls                 List all available base and custom images.
  build, create            Build a custom rootfs image with preinstalled packages and optional build command.
  inspect, show            Display image details and installed packages.
  delete, rm               Delete an image.`,

	"template": `Manage reusable VM disk templates.

Usage:
  compute template list
  compute template create [<name>] --vm <name|id> [--name <name>] [--desc <text>]
  compute template launch <name|id> [--name <vm-name>] [--tier <tier>] [--network-isolation <account|isolated>] [--isolated]
  compute template inspect <name|id>
  compute template delete <name|id>

Commands:
  list, ls                 List all saved VM disk templates.
  create                   Create a reusable template snapshot from an existing VM.
  launch                   Provision and start a new VM from a template.
  inspect, show            Display template details and hardware specs.
  delete, rm               Delete a template.`,

	"network": `Manage named shared virtual networks and inspect cluster networking.

Usage:
  compute network create <name> [--cidr <cidr>] [--egress nat|none] [--no-dns] [--json]
  compute network list [--json]
  compute network inspect <name|id> [--json]
  compute network delete <name|id> [--force] [--json]
  compute network allocations [<network>] [--json]
  compute network info
  compute network prune
  compute network config [--json]
  compute network port-forward [list] [--vm <name|id>] [--json]

Commands:
  create                   Create a named shared subnet (--cidr, --egress nat|none, --no-dns, --json).
  list, ls                 List named shared networks (ID, NAME, CIDR, GATEWAY, EGRESS, DNS, ATTACHED).
  inspect                  Show named network details, attached sandboxes, and DNS names (falls back to legacy VM inspect on 404).
  delete, rm               Delete a named network (--force, --json).
  allocations              List IP allocations for a named network, or cluster-wide VM IP leases when omitted.
  info, status, show       Display host bridge/NAT network status.
  prune                    Clean up orphaned TAP devices and stale allocations.
  config                   Display daemon network configuration.
  port-forward             List ingress port-forward records (--vm, --json).

Examples:
  compute network create appnet --cidr 10.200.1.0/24
  compute net create isolated-net --egress none --no-dns
  compute net ls
  compute network inspect appnet
  compute network allocations appnet
  compute network rm appnet --force`,

	"gui": `Launch the Compute Web UI dashboard.

Usage:
  compute gui [--port <port>] [--addr <addr>] [--daemon <addr>]

Options:
  --port <port>            Port to serve Web UI on (default: 8080)
  --addr <addr>            Address to bind Web UI to (default: 0.0.0.0)
  --daemon <addr>          Compute daemon address (default: 127.0.0.1:18080)`,

	"version": `Display version, build, and release information.

Usage:
  compute version [flags]

Flags:
  --client                 Print client version only without querying daemon
  --short                  Print version string only
  --json                   Output version information in JSON format`,

	"capabilities": `Display cluster-wide runtime capabilities, default images, and scheduling policy.

Usage:
  compute capabilities [--json]
  compute --json capabilities

Flags:
  --json                   Output raw ClusterCapabilitiesResponse JSON

Global flag:
  --json                   Accepted before or after subcommands (e.g. compute --json vm ls).`,

	"completion": `Generate shell autocompletion script.

Usage:
  compute completion <bash|zsh|fish|install>

Commands:
  bash                     Generate Bash autocompletion script.
  zsh                      Generate Zsh autocompletion script.
  fish                     Generate Fish autocompletion script.
  install                  Install completion script to ~/.bash_completion.d/compute.`,

	"ssh": `Connect to a sandbox via SSH over WebSocket.

For Podman container sandboxes (runtime=podman), interactive sessions
transparently attach via the console PTY (/api/v1/vms/<id>/console) instead
of requiring sshd unless --force-ssh is passed.

Usage:
  compute [sandbox] ssh [options] [user@]<name|id> [-- <cmd...>]

Options:
  -u, --user <username>       SSH user (default: compute)
  -p, --password <password>   SSH password
      --force-ssh             Force SSH even for container sandboxes
  -t                          Force pseudo-terminal allocation
  -T                          Disable pseudo-terminal allocation`,

	"setup": `Inspect or retry daemon base-image bootstrap, or manage the native systemd service.

Usage:
  compute setup status [--wait] [--interval 2s] [--json]
  compute setup retry  [--wait] [--interval 2s] [--json]
  compute setup systemd [install|status|logs|restart|uninstall|...]

Commands:
  status                   Show post-startup base-image bootstrap status (kernel, rootfs, SSH key).
  retry                    Trigger or retry background base-image bootstrap.
  systemd, service         Delegate to 'computed service' to install/manage computed.service.

Examples:
  compute setup status --wait
  sudo compute setup systemd install --expose
  compute setup systemd status`,

	"doctor": `Query the daemon readiness report and print actionable remediation for any issues.

Usage:
  compute doctor

Checks host virtualization (/dev/kvm), cgroups, kernel/rootfs images, database
access, networking, and (in master mode) connected worker nodes via GET /api/v1/ready.
Exits non-zero if any critical check fails.

Aliases:
  compute check`,

	"keys": `Manage saved SSH public keys for your account.

Usage:
  compute keys list
  compute keys add --name <name> --key-file <path> [--all]
  compute keys update <name|id> [--name <name>] [--key-file <path>] [--all|--no-all]
  compute keys apply <name|id>
  compute keys show <name|id>
  compute keys delete <name|id>...

Commands:
  list, ls                 List saved public keys and their scope.
  add, create              Save a public key (--key-file, or pass the key directly).
  update, set              Rename, replace, or change the scope of a saved key.
  apply                    Mark a key account-wide and push it to every sandbox.
  show, info               Display a saved key's details.
  delete, rm               Delete one or more saved keys.

Flags:
  --name <name>            Descriptive key name.
  --key-file <path>        Public key file, or '-' to read from stdin.
  --all                    Apply to all current and future sandboxes.
  --no-all                 Stop applying the key to every sandbox.

Account-wide keys (--all) are embedded into every sandbox you create and are
pushed to existing running sandboxes over SSH and to stopped sandboxes offline.
Without --all, a key is only embedded when you select it at creation time with
'compute sandbox create --ssh-key <name|path>'.`,
}

func init() {
	commandHelp["vm"] = commandHelp["sandbox"]
	commandHelp["containers"] = commandHelp["container"]
	commandHelp["jobs"] = commandHelp["job"]
	commandHelp["ci"] = commandHelp["job"]
	commandHelp["nodes"] = commandHelp["node"]
	commandHelp["worker"] = commandHelp["node"]
	commandHelp["workers"] = commandHelp["node"]
	commandHelp["pools"] = commandHelp["pool"]
	commandHelp["images"] = commandHelp["image"]
	commandHelp["templates"] = commandHelp["template"]
	commandHelp["autocomplete"] = commandHelp["completion"]
	commandHelp["ui"] = commandHelp["gui"]
	commandHelp["web"] = commandHelp["gui"]
	commandHelp["key"] = commandHelp["keys"]
	commandHelp["ssh-keys"] = commandHelp["keys"]
	commandHelp["net"] = commandHelp["network"]
	commandHelp["networks"] = commandHelp["network"]
	commandHelp["check"] = commandHelp["doctor"]
}

func printCommandError(reason string, usage string, group string) {
	if reason != "" {
		fmt.Fprintf(os.Stderr, "Error: %s\n", reason)
	}
	if usage != "" {
		fmt.Fprintf(os.Stderr, "%s\n", usage)
	}
	fmt.Fprintln(os.Stderr)
	if group != "" {
		if help, ok := commandHelp[group]; ok && help != "" {
			fmt.Fprintln(os.Stderr, help)
			os.Exit(1)
		}
	}
	printUsageTo(os.Stderr)
	os.Exit(1)
}

func printHelpIfRequested(command string, args []string) bool {
	if len(args) == 0 {
		return false
	}
	if len(args) > 1 && (args[0] == "ssh") {
		for _, arg := range args[1:] {
			if arg == "--" {
				break
			}
			if arg == "help" || arg == "-h" || arg == "--help" {
				printSSHUsage()
				return true
			}
		}
		return false
	}
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "help" || arg == "-h" || arg == "--help" {
			fmt.Printf("%s\n\n", commandHelp[command])
			return true
		}
	}
	return false
}

func resolveSandboxTargets(ctx context.Context, client *DaemonClient, args []string) ([]string, error) {
	var targets []string
	seen := make(map[string]bool)
	for _, arg := range args {
		if !strings.ContainsAny(arg, "*?[") {
			if !seen[arg] {
				targets = append(targets, arg)
				seen[arg] = true
			}
			continue
		}

		vms, err := client.ListVMs(ctx)
		if err != nil {
			return nil, err
		}
		for _, v := range vms {
			for _, candidate := range []string{v.ID, v.Name, v.InternalID} {
				if candidate == "" {
					continue
				}
				matched, err := path.Match(arg, candidate)
				if err != nil {
					return nil, fmt.Errorf("invalid sandbox pattern %q: %w", arg, err)
				}
				if matched && !seen[v.ID] {
					targets = append(targets, v.ID)
					seen[v.ID] = true
					break
				}
			}
		}
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("no sandboxes matched")
	}
	return targets, nil
}
