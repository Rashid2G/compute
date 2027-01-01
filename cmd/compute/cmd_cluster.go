package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Rashid2G/compute/internal/bootstrap"
	"github.com/Rashid2G/compute/internal/doctor"
	"github.com/Rashid2G/compute/internal/janitor"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/client"
)

const (
	defaultClusterDataDir   = "/var/lib/compute"
	defaultWorkerStateDir   = "/var/lib/compute-worker"
	defaultClusterListen    = "0.0.0.0:8080"
	defaultClusterAdminPass = "admin"
	defaultWorkerPool       = "default"
	defaultComputedEnvPath  = "/etc/compute/compute.env"
	defaultWorkerEnvPath    = "/etc/compute/worker.env"
	defaultModulesLoadPath  = "/etc/modules-load.d/compute.conf"
	defaultSysctlConfPath   = "/etc/sysctl.d/99-compute.conf"
)

var requiredKernelModules = []string{
	"kvm",
	"vhost_vsock",
	"wireguard",
	"tun",
	"nf_tables",
}

// osInfo captures Linux distribution and WSL2 environment details.
type osInfo struct {
	DistroID      string `json:"distro_id,omitempty"`
	DistroName    string `json:"distro_name,omitempty"`
	DistroVersion string `json:"distro_version,omitempty"`
	WSL2          bool   `json:"wsl2"`
	Systemd       bool   `json:"systemd"`
}

// clusterDoctorReport combines host doctor checks with OS/WSL2 metadata.
type clusterDoctorReport struct {
	OS     osInfo        `json:"os"`
	Report doctor.Report `json:"report"`
}

func (a *app) cmdCluster(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage("usage: compute cluster <init|join|doctor|images|token|reset>")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "doctor":
		return a.cmdClusterDoctor(rest)
	case "images":
		return a.cmdClusterImages(ctx, rest)
	case "init":
		return a.cmdClusterInit(ctx, rest)
	case "join":
		return a.cmdClusterJoin(ctx, rest)
	case "token":
		return a.cmdClusterToken(ctx, rest)
	case "reset":
		return a.cmdClusterReset(ctx, rest)
	default:
		return errUsage("unknown cluster subcommand: " + sub)
	}
}

func (a *app) cmdClusterDoctor(args []string) error {
	fs := a.newFlagSet("cluster doctor")
	dataDir := fs.String("data-dir", defaultClusterDataDir, "Data directory to inspect")
	if err := fs.Parse(args); err != nil {
		return err
	}

	info := detectOSInfo()
	rep := doctor.Run(doctor.Options{StateDir: *dataDir})
	out := clusterDoctorReport{
		OS:     info,
		Report: rep,
	}

	if a.jsonOut {
		return a.printJSON(out)
	}

	tw := a.newTabWriter()
	fmt.Fprintf(tw, "DISTRO\t%s\n", firstNonEmptyString(info.DistroName, info.DistroID, "unknown"))
	fmt.Fprintf(tw, "WSL2\t%t\n", info.WSL2)
	fmt.Fprintf(tw, "SYSTEMD\t%t\n", info.Systemd)
	fmt.Fprintf(tw, "READY\t%t\n", rep.OK)
	fmt.Fprintln(tw, "\nCHECK\tSTATUS\tSEVERITY\tDETAIL")
	for _, c := range rep.Checks {
		status := "PASS"
		if !c.OK {
			status = "FAIL"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", c.Name, status, c.Severity, c.Detail)
		if !c.OK && c.Remediation != "" {
			fmt.Fprintf(tw, "\t\tfix\t%s\n", c.Remediation)
		}
	}
	return tw.Flush()
}

func (a *app) cmdClusterImages(ctx context.Context, args []string) error {
	fs := a.newFlagSet("cluster images")
	imagesDir := fs.String("images-dir", bootstrap.DefaultImagesDir, "Directory for VM kernel and rootfs images")
	skipQemu := fs.Bool("skip-qemu", false, "Skip generating qemu.qcow2")
	if err := fs.Parse(args); err != nil {
		return err
	}

	paths, err := bootstrap.EnsureImages(ctx, bootstrap.Options{
		ImagesDir: *imagesDir,
		SkipQemu:  *skipQemu,
	})
	if err != nil {
		return err
	}

	type imageArtifact struct {
		Name string `json:"name"`
		Path string `json:"path"`
		Size int64  `json:"size_bytes"`
	}
	artifacts := []imageArtifact{
		{Name: "kernel", Path: paths.KernelPath, Size: fileSizeOrZero(paths.KernelPath)},
		{Name: "firecracker_rootfs", Path: paths.FirecrackerRootfsPath, Size: fileSizeOrZero(paths.FirecrackerRootfsPath)},
	}
	if !*skipQemu {
		artifacts = append(artifacts, imageArtifact{Name: "qemu_image", Path: paths.QemuImagePath, Size: fileSizeOrZero(paths.QemuImagePath)})
	}

	if a.jsonOut {
		return a.printJSON(map[string]any{
			"images_dir": *imagesDir,
			"agent_bin":  paths.AgentBinPath,
			"artifacts":  artifacts,
		})
	}

	tw := a.newTabWriter()
	fmt.Fprintln(tw, "NAME\tPATH\tSIZE")
	for _, art := range artifacts {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", art.Name, art.Path, formatBytes(art.Size))
	}
	if paths.AgentBinPath != "" {
		fmt.Fprintf(tw, "agent\t%s\t%s\n", paths.AgentBinPath, formatBytes(fileSizeOrZero(paths.AgentBinPath)))
	}
	return tw.Flush()
}

func (a *app) cmdClusterInit(ctx context.Context, args []string) error {
	fs := a.newFlagSet("cluster init")
	mode := fs.String("mode", "all-in-one", "Control-plane mode: all-in-one or control-plane")
	listen := fs.String("listen", defaultClusterListen, "HTTP listen address for computed")
	dataDir := fs.String("data-dir", defaultClusterDataDir, "Data directory for computed")
	adminPass := fs.String("admin-password", defaultClusterAdminPass, "Initial admin password")
	skipImages := fs.Bool("skip-images", false, "Skip downloading/building VM kernel and rootfs images")
	useSystemd := fs.Bool("systemd", false, "Manage computed via systemd (auto-enabled when root on systemd host)")
	noSystemd := fs.Bool("no-systemd", false, "Do not install a systemd unit; run computed as a detached daemon")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *mode != "all-in-one" && *mode != "control-plane" {
		return errUsage("--mode must be 'all-in-one' or 'control-plane'")
	}

	info := detectOSInfo()
	wantSystemd, err := resolveUseSystemd(*useSystemd, *noSystemd, os.Geteuid(), info)
	if err != nil {
		return err
	}

	if os.Geteuid() == 0 {
		applyHostSysctlAndModules()
	}
	rep := doctor.Run(doctor.Options{StateDir: *dataDir})

	if err := os.MkdirAll(*dataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir %s: %w", *dataDir, err)
	}

	var imagePaths *bootstrap.ImagePaths
	if !*skipImages {
		imagesDir := filepath.Join(*dataDir, "images")
		p, err := bootstrap.EnsureImages(ctx, bootstrap.Options{ImagesDir: imagesDir})
		if err != nil {
			return err
		}
		imagePaths = p
	}

	computedBin, err := findSiblingOrPath("computed")
	if err != nil {
		return err
	}

	daemonArgs := []string{
		"--mode", *mode,
		"--listen", *listen,
		"--data-dir", *dataDir,
	}
	daemonEnv := append(os.Environ(), "COMPUTE_ADMIN_PASSWORD="+*adminPass)

	logPath := filepath.Join(*dataDir, "computed.log")
	pidPath := filepath.Join(*dataDir, "computed.pid")
	managedBy := "daemon"

	if wantSystemd {
		envUpdates := map[string]string{
			"COMPUTE_ADMIN_PASSWORD": *adminPass,
		}
		if err := installAndStartSystemdUnit("computed", *dataDir, defaultComputedEnvPath, envUpdates, computedBin, daemonArgs); err != nil {
			fmt.Fprintf(a.stderr, "warning: systemd startup failed (%v); falling back to detached daemon\n", err)
			wantSystemd = false
		} else {
			managedBy = "systemd"
		}
	}
	if !wantSystemd {
		if *useSystemd && (!info.Systemd || info.WSL2) {
			fmt.Fprintf(a.stderr, "info: systemd unavailable or WSL2 detected; starting computed as detached daemon (pid: %s)\n", pidPath)
		}
		if _, err := startDetachedDaemon(computedBin, daemonArgs, daemonEnv, logPath, pidPath); err != nil {
			return fmt.Errorf("start computed: %w", err)
		}
	}

	apiURL := httpURLFromListen(*listen)
	joinURL := advertiseURLFromListen(*listen, detectPrimaryIPv4)

	c := client.New(apiURL)
	if err := waitForReady(ctx, c, 30*time.Second); err != nil {
		return fmt.Errorf("computed did not become ready at %s (see %s): %w", apiURL, logPath, err)
	}

	loginResp, err := c.Login(ctx, api.LoginRequest{
		Username: "admin",
		Password: *adminPass,
	})
	if err != nil {
		return fmt.Errorf("auto-login as admin failed: %w", err)
	}

	cfg, err := a.loadConfig()
	if err != nil {
		cfg = &client.Config{}
	}
	profName := firstNonEmptyString(a.profile, cfg.CurrentProfile, "default")
	cfg.SetProfile(profName, client.Profile{
		ServerURL:     apiURL,
		Token:         loginResp.Token,
		DefaultTenant: loginResp.User.TenantID,
	})
	cfg.CurrentProfile = profName
	savedCfg, err := client.SaveConfig(cfg, a.configPath)
	if err != nil {
		return fmt.Errorf("save config: %w", err)
	}

	authed := client.New(apiURL, client.WithToken(loginResp.Token), client.WithTenant(loginResp.User.TenantID))
	tokResp, err := authed.CreateNodeToken(ctx, api.CreateNodeTokenRequest{
		Name:       "cluster-init-join",
		PoolID:     defaultWorkerPool,
		SingleUse:  false,
		TTLSeconds: 24 * 3600,
	})
	if err != nil {
		return fmt.Errorf("create join token: %w", err)
	}

	freshJoinCmd, cliJoinCmd := formatWorkerJoinCommands(joinURL, tokResp.Secret)

	if a.jsonOut {
		return a.printJSON(map[string]any{
			"ok":              true,
			"mode":            *mode,
			"server_url":      apiURL,
			"join_url":        joinURL,
			"managed_by":      managedBy,
			"data_dir":        *dataDir,
			"log_path":        logPath,
			"pid_path":        pidPath,
			"config_path":     savedCfg,
			"os":              info,
			"doctor_ok":       rep.OK,
			"images":          imagePaths,
			"join_token":      tokResp.Token.ID,
			"install_command": freshJoinCmd,
			"join_command":    cliJoinCmd,
		})
	}

	fmt.Fprintf(a.stdout, "Cluster initialized (%s, managed by %s)\n", *mode, managedBy)
	fmt.Fprintf(a.stdout, "  Server:  %s\n", joinURL)
	fmt.Fprintf(a.stdout, "  Config:  %s (profile %q)\n", savedCfg, profName)
	if managedBy == "systemd" {
		fmt.Fprintf(a.stdout, "  Unit:    computed.service (env: %s)\n", defaultComputedEnvPath)
	} else {
		fmt.Fprintf(a.stdout, "  Logs:    %s\n", logPath)
	}
	if !rep.OK {
		fmt.Fprintf(a.stderr, "warning: %d doctor check(s) failed; run 'compute cluster doctor'\n", len(rep.Failures()))
	}
	fmt.Fprintf(a.stdout, "\nTo join a worker node:\n")
	fmt.Fprintf(a.stdout, "  Fresh Linux host (installs worker dependencies + daemon & joins):\n    %s\n\n", freshJoinCmd)
	fmt.Fprintf(a.stdout, "  Existing Compute install:\n    %s\n", cliJoinCmd)
	return nil
}

func (a *app) cmdClusterJoin(ctx context.Context, args []string) error {
	serverArg, rest, err := requireArg(args, "server-url")
	if err != nil {
		return err
	}
	fs := a.newFlagSet("cluster join")
	token := fs.String("token", "", "Node enrollment token")
	nodeName := fs.String("node-name", "", "Human-readable node name")
	pool := fs.String("pool", defaultWorkerPool, "Node pool ID")
	stateDir := fs.String("state-dir", defaultWorkerStateDir, "Worker state directory")
	wgEndpoint := fs.String("wireguard-endpoint", "", "Advertised WireGuard UDP endpoint (host:port)")
	skipImages := fs.Bool("skip-images", false, "Skip downloading/building VM kernel and rootfs images")
	useSystemd := fs.Bool("systemd", false, "Manage compute-worker via systemd (auto-enabled when root on systemd host)")
	noSystemd := fs.Bool("no-systemd", false, "Do not install a systemd unit; run compute-worker as a detached daemon")
	if err := fs.Parse(rest); err != nil {
		return err
	}

	tokVal := firstNonEmptyString(*token, a.token, os.Getenv("COMPUTE_NODE_TOKEN"))
	if tokVal == "" {
		return errUsage("--token is required")
	}

	wsURL, err := normalizeNodelinkURL(serverArg)
	if err != nil {
		return err
	}

	info := detectOSInfo()
	wantSystemd, err := resolveUseSystemd(*useSystemd, *noSystemd, os.Geteuid(), info)
	if err != nil {
		return err
	}

	if os.Geteuid() == 0 {
		applyHostSysctlAndModules()
	}
	rep := doctor.Run(doctor.Options{StateDir: *stateDir})

	if err := os.MkdirAll(*stateDir, 0o755); err != nil {
		return fmt.Errorf("create state dir %s: %w", *stateDir, err)
	}

	if !*skipImages {
		imagesDir := bootstrap.ResolveImagesDir(*stateDir)
		if _, err := bootstrap.EnsureImages(ctx, bootstrap.Options{ImagesDir: imagesDir}); err != nil {
			return err
		}
	}

	workerBin, err := findSiblingOrPath("compute-worker")
	if err != nil {
		return err
	}

	// Never place --token on CLI argv or inside world-readable systemd unit files;
	// pass COMPUTE_SERVER_URL and COMPUTE_NODE_TOKEN via 0600 worker.env / process env.
	workerArgs := []string{
		"--pool", *pool,
		"--state-dir", *stateDir,
	}
	if strings.TrimSpace(*nodeName) != "" {
		workerArgs = append(workerArgs, "--node-name", strings.TrimSpace(*nodeName))
	}
	if strings.TrimSpace(*wgEndpoint) != "" {
		workerArgs = append(workerArgs, "--wireguard-endpoint", strings.TrimSpace(*wgEndpoint))
	}

	logPath := filepath.Join(*stateDir, "compute-worker.log")
	pidPath := filepath.Join(*stateDir, "compute-worker.pid")
	managedBy := "daemon"

	if wantSystemd {
		envUpdates := map[string]string{
			"COMPUTE_SERVER_URL": wsURL,
			"COMPUTE_NODE_TOKEN": tokVal,
		}
		if err := installAndStartSystemdUnit("compute-worker", *stateDir, defaultWorkerEnvPath, envUpdates, workerBin, workerArgs); err != nil {
			fmt.Fprintf(a.stderr, "warning: systemd startup failed (%v); falling back to detached daemon\n", err)
			wantSystemd = false
		} else {
			managedBy = "systemd"
		}
	}

	var pid int
	if !wantSystemd {
		if *useSystemd && (!info.Systemd || info.WSL2) {
			fmt.Fprintf(a.stderr, "info: systemd unavailable or WSL2 detected; starting compute-worker as detached daemon (pid: %s)\n", pidPath)
		}
		workerEnv := append(os.Environ(),
			"COMPUTE_SERVER_URL="+wsURL,
			"COMPUTE_NODE_TOKEN="+tokVal,
		)
		pid, err = startDetachedDaemon(workerBin, workerArgs, workerEnv, logPath, pidPath)
		if err != nil {
			return fmt.Errorf("start compute-worker: %w", err)
		}
		// Poll briefly to verify the worker did not immediately crash.
		if err := verifyWorkerHealthy(ctx, pid, logPath, 2*time.Second); err != nil {
			return err
		}
	}

	if a.jsonOut {
		return a.printJSON(map[string]any{
			"ok":          true,
			"server_url":  wsURL,
			"pool":        *pool,
			"node_name":   *nodeName,
			"state_dir":   *stateDir,
			"managed_by":  managedBy,
			"pid":         pid,
			"pid_path":    pidPath,
			"log_path":    logPath,
			"doctor_ok":   rep.OK,
			"os_detected": info,
		})
	}

	fmt.Fprintf(a.stdout, "Worker joined %s (pool %s, managed by %s)\n", wsURL, *pool, managedBy)
	if pid > 0 {
		fmt.Fprintf(a.stdout, "  PID:     %d (%s)\n", pid, pidPath)
		fmt.Fprintf(a.stdout, "  Logs:    %s\n", logPath)
	} else {
		fmt.Fprintf(a.stdout, "  Unit:    compute-worker.service (env: %s)\n", defaultWorkerEnvPath)
	}
	if !rep.OK {
		fmt.Fprintf(a.stderr, "warning: %d doctor check(s) failed; run 'compute cluster doctor'\n", len(rep.Failures()))
	}
	return nil
}

func (a *app) cmdClusterToken(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage("usage: compute cluster token <create|list|delete>")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "create":
		fs := a.newFlagSet("cluster token create")
		name := fs.String("name", "", "Token name (auto-generated if omitted)")
		pool := fs.String("pool", defaultWorkerPool, "Pool ID")
		singleUse := fs.Bool("single-use", false, "Allow only one node enrollment")
		ttl := fs.Int("ttl", 24*3600, "TTL in seconds")
		var labels stringSliceFlag
		fs.Var(&labels, "label", "Node label key=value (repeatable)")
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
		tokName := strings.TrimSpace(*name)
		if tokName == "" {
			tokName = fmt.Sprintf("join-%d", time.Now().UnixNano())
		}
		resp, err := c.CreateNodeToken(ctx, api.CreateNodeTokenRequest{
			Name:       tokName,
			PoolID:     *pool,
			NodeLabels: lm,
			SingleUse:  *singleUse,
			TTLSeconds: *ttl,
		})
		if err != nil {
			return err
		}
		joinBase := advertiseURLForJoin(c.BaseURL(), detectPrimaryIPv4)
		freshJoinCmd, cliJoinCmd := formatWorkerJoinCommands(joinBase, resp.Secret)
		if a.jsonOut {
			return a.printJSON(map[string]any{
				"token":           resp.Token,
				"secret":          resp.Secret,
				"install_command": freshJoinCmd,
				"join_command":    cliJoinCmd,
			})
		}
		printNodeTokenCommands(a.stdout, resp.Token.ID, resp.Secret, freshJoinCmd, cliJoinCmd)
		return nil
	case "list", "ls":
		fs := a.newFlagSet("cluster token list")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		list, err := c.ListNodeTokens(ctx)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(list)
		}
		tw := a.newTabWriter()
		fmt.Fprintln(tw, "ID\tNAME\tPOOL\tSINGLE_USE\tUSED_BY\tEXPIRES_AT")
		for _, tok := range list.Items {
			used := tok.UsedByNodeID
			if used == "" {
				used = "-"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%t\t%s\t%s\n",
				tok.ID, tok.Name, tok.PoolID, tok.SingleUse, used, tok.ExpiresAt.Format("2006-01-02T15:04:05Z"))
		}
		return tw.Flush()
	case "delete", "rm":
		id, extra, err := requireArg(rest, "token-id")
		if err != nil {
			return err
		}
		fs := a.newFlagSet("cluster token delete")
		if err := fs.Parse(extra); err != nil {
			return err
		}
		c, err := a.ensureClient()
		if err != nil {
			return err
		}
		res, err := c.DeleteNodeToken(ctx, id)
		if err != nil {
			return err
		}
		if a.jsonOut {
			return a.printJSON(res)
		}
		fmt.Fprintf(a.stdout, "delete token %s: ok=%t\n", id, res.OK)
		return nil
	default:
		return errUsage("unknown cluster token subcommand: " + sub)
	}
}

func (a *app) cmdClusterReset(ctx context.Context, args []string) error {
	fs := a.newFlagSet("cluster reset")
	dataDir := fs.String("data-dir", defaultClusterDataDir, "Control-plane data directory")
	stateDir := fs.String("state-dir", defaultWorkerStateDir, "Worker state directory")
	yes := fs.Bool("yes", false, "Confirm reset without interactive prompt")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if !*yes {
		fmt.Fprintf(a.stderr, "This will stop local computed/compute-worker processes and clean state in %s and %s.\nContinue? [y/N]: ", *dataDir, *stateDir)
		line, _ := bufio.NewReader(a.stdin).ReadString('\n')
		ans := strings.ToLower(strings.TrimSpace(line))
		if ans != "y" && ans != "yes" {
			fmt.Fprintln(a.stdout, "aborted")
			return nil
		}
	}

	var stopped []string
	if isSystemdActive() {
		for _, unit := range []string{"computed.service", "compute-worker.service"} {
			if systemdUnitExists(unit) {
				if err := exec.Command("systemctl", "stop", unit).Run(); err == nil {
					stopped = append(stopped, unit)
				}
				_ = exec.Command("systemctl", "disable", unit).Run()
				_ = exec.Command("systemctl", "reset-failed", unit).Run()
			}
		}
	}

	for _, entry := range []struct {
		name    string
		pidFile string
	}{
		{"computed", filepath.Join(*dataDir, "computed.pid")},
		{"compute-worker", filepath.Join(*stateDir, "compute-worker.pid")},
	} {
		if pid, err := stopPIDFile(entry.pidFile); err == nil && pid > 0 {
			stopped = append(stopped, fmt.Sprintf("%s(%d)", entry.name, pid))
		}
	}

	j := janitor.NewHostJanitor(janitor.Config{
		SandboxesDir: filepath.Join(*stateDir, "sandboxes"),
		GracePeriod:  time.Nanosecond,
	})
	sweepReport := j.Sweep(ctx, janitor.ActiveSet{})

	for _, dir := range []string{*dataDir, *stateDir} {
		if dir == "" || dir == "/" {
			continue
		}
		_ = os.RemoveAll(dir)
	}

	if a.jsonOut {
		return a.printJSON(map[string]any{
			"ok":      true,
			"stopped": stopped,
			"sweep":   sweepReport,
		})
	}

	fmt.Fprintf(a.stdout, "Reset complete (stopped: %d, deleted interfaces: %d, deleted cgroups: %d)\n",
		len(stopped), len(sweepReport.DeletedInterfaces), len(sweepReport.DeletedCgroups))
	return nil
}

func resolveUseSystemd(forceSystemd, noSystemd bool, euid int, info osInfo) (bool, error) {
	if forceSystemd && noSystemd {
		return false, errUsage("--systemd and --no-systemd cannot be used together")
	}
	if noSystemd {
		return false, nil
	}
	if forceSystemd {
		return info.Systemd && !info.WSL2, nil
	}
	return euid == 0 && info.Systemd && !info.WSL2, nil
}

func formatWorkerJoinCommands(serverURL, secret string) (freshCmd, cliCmd string) {
	base := strings.TrimRight(strings.TrimSpace(serverURL), "/")
	freshCmd = fmt.Sprintf(
		"curl -fsSL %s/api/v1/join/install.sh | sudo COMPUTE_NODE_TOKEN=%q bash -s -- --role worker --server %s",
		base, secret, base,
	)
	cliCmd = fmt.Sprintf("sudo compute cluster join %s --token %s", base, secret)
	return freshCmd, cliCmd
}

func printNodeTokenCommands(w interface{ Write([]byte) (int, error) }, id, secret, freshCmd, cliCmd string) {
	fmt.Fprintf(w, "ID:     %s\nSECRET: %s\n\n", id, secret)
	fmt.Fprintf(w, "Fresh Linux host (installs worker dependencies + daemon & joins):\n  %s\n\n", freshCmd)
	fmt.Fprintf(w, "Direct CLI join (if Compute is already installed):\n  %s\n", cliCmd)
}

// normalizeNodelinkURL converts an HTTP(S) or WS(S) control-plane URL into a
// canonical ws(s)://<host>/api/v1/nodelink WebSocket endpoint.
func normalizeNodelinkURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("server URL is required")
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("invalid server URL %q: %w", raw, err)
	}
	if u.Host == "" {
		return "", fmt.Errorf("invalid server URL %q: missing host", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
		u.Scheme = strings.ToLower(u.Scheme)
	default:
		return "", fmt.Errorf("unsupported URL scheme %q (expected http, https, ws, or wss)", u.Scheme)
	}
	path := strings.TrimRight(u.Path, "/")
	if path == "" || path == "/" {
		u.Path = "/api/v1/nodelink"
	} else if !strings.HasSuffix(path, "/api/v1/nodelink") {
		u.Path = path + "/api/v1/nodelink"
	} else {
		u.Path = path
	}
	return u.String(), nil
}

func httpURLFromListen(listen string) string {
	l := strings.TrimSpace(listen)
	if strings.HasPrefix(l, "0.0.0.0:") {
		return "http://127.0.0.1:" + strings.TrimPrefix(l, "0.0.0.0:")
	}
	if strings.HasPrefix(l, "[::]:") {
		return "http://127.0.0.1:" + strings.TrimPrefix(l, "[::]:")
	}
	if strings.HasPrefix(l, ":") {
		return "http://127.0.0.1" + l
	}
	if strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "https://") {
		return strings.TrimRight(l, "/")
	}
	return "http://" + l
}

// advertiseURLFromListen computes the reachable control-plane URL printed in worker
// join instructions. When bound to a wildcard address (0.0.0.0:<port> or :<port>),
// it substitutes the host's primary non-loopback IPv4 address.
func advertiseURLFromListen(listen string, detectIP func() string) string {
	raw := strings.TrimSpace(listen)
	scheme := "http"
	addr := raw
	if strings.HasPrefix(raw, "https://") {
		scheme = "https"
		addr = strings.TrimRight(strings.TrimPrefix(raw, "https://"), "/")
	} else if strings.HasPrefix(raw, "http://") {
		scheme = "http"
		addr = strings.TrimRight(strings.TrimPrefix(raw, "http://"), "/")
	}

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return httpURLFromListen(listen)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		ip := ""
		if detectIP != nil {
			ip = strings.TrimSpace(detectIP())
		}
		if ip == "" {
			ip = "127.0.0.1"
		}
		return scheme + "://" + net.JoinHostPort(ip, port)
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

// advertiseURLForJoin rewrites loopback or wildcard control-plane URLs to the
// host's primary non-loopback IPv4 address so printed worker join commands can
// be copy-pasted directly onto remote machines.
func advertiseURLForJoin(raw string, detectIP func() string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return advertiseURLFromListen(raw, detectIP)
	}
	host := u.Hostname()
	port := u.Port()
	if host == "" || host == "0.0.0.0" || host == "::" || host == "127.0.0.1" || host == "::1" || strings.EqualFold(host, "localhost") {
		ip := ""
		if detectIP != nil {
			ip = strings.TrimSpace(detectIP())
		}
		if ip != "" && ip != "127.0.0.1" {
			if port != "" {
				u.Host = net.JoinHostPort(ip, port)
			} else {
				u.Host = ip
			}
			return strings.TrimRight(u.String(), "/")
		}
	}
	return strings.TrimRight(raw, "/")
}

func detectPrimaryIPv4() string {
	if conn, err := net.DialTimeout("udp4", "8.8.8.8:80", 500*time.Millisecond); err == nil {
		localAddr := conn.LocalAddr()
		_ = conn.Close()
		if udpAddr, ok := localAddr.(*net.UDPAddr); ok {
			if ip4 := udpAddr.IP.To4(); ip4 != nil && !ip4.IsLoopback() && !ip4.IsUnspecified() {
				return ip4.String()
			}
		}
	}

	ifaces, err := net.Interfaces()
	if err == nil {
		var fallback string
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			virtual := isVirtualBridgeIface(iface.Name)
			for _, addr := range addrs {
				var ip net.IP
				switch v := addr.(type) {
				case *net.IPNet:
					ip = v.IP
				case *net.IPAddr:
					ip = v.IP
				}
				ip4 := ip.To4()
				if ip4 == nil || ip4.IsLoopback() || !ip4.IsGlobalUnicast() {
					continue
				}
				if !virtual {
					return ip4.String()
				}
				if fallback == "" {
					fallback = ip4.String()
				}
			}
		}
		if fallback != "" {
			return fallback
		}
	}
	return "127.0.0.1"
}

func isVirtualBridgeIface(name string) bool {
	lower := strings.ToLower(name)
	for _, prefix := range []string{"docker", "br-", "veth", "virbr", "cni", "mft3br", "cmpbr", "podman"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func detectOSInfo() osInfo {
	osRelease, _ := os.ReadFile("/etc/os-release")
	procVersion, _ := os.ReadFile("/proc/version")
	id, name, ver := parseOSRelease(string(osRelease))
	wsl2 := isWSL2(string(procVersion))
	systemd := isSystemdActive()
	return osInfo{
		DistroID:      id,
		DistroName:    name,
		DistroVersion: ver,
		WSL2:          wsl2,
		Systemd:       systemd,
	}
}

func parseOSRelease(content string) (id, name, versionID string) {
	for _, line := range strings.Split(content, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"'`)
		switch k {
		case "ID":
			id = v
		case "PRETTY_NAME":
			name = v
		case "VERSION_ID":
			versionID = v
		}
	}
	return id, name, versionID
}

func isWSL2(procVersion string) bool {
	lower := strings.ToLower(procVersion)
	return strings.Contains(lower, "microsoft") || strings.Contains(lower, "wsl")
}

func isSystemdActive() bool {
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return false
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return false
	}
	return true
}

func systemdUnitExists(unit string) bool {
	for _, dir := range []string{"/etc/systemd/system", "/lib/systemd/system", "/usr/lib/systemd/system"} {
		if _, err := os.Stat(filepath.Join(dir, unit)); err == nil {
			return true
		}
	}
	return exec.Command("systemctl", "is-active", "--quiet", unit).Run() == nil
}

func applyHostSysctlAndModules() {
	persistHostModulesAndSysctl(defaultModulesLoadPath, defaultSysctlConfPath, "/proc/sys/net/ipv4/ip_forward", func(mod string) {
		_ = exec.Command("modprobe", mod).Run()
	})
}

func persistHostModulesAndSysctl(modulesConfPath, sysctlConfPath, procIPForwardPath string, modprobe func(string)) {
	if modulesConfPath != "" {
		_ = os.MkdirAll(filepath.Dir(modulesConfPath), 0o755)
		content := "# Managed by Compute (compute cluster init/join)\n" + strings.Join(requiredKernelModules, "\n") + "\n"
		_ = os.WriteFile(modulesConfPath, []byte(content), 0o644)
	}
	if sysctlConfPath != "" {
		_ = os.MkdirAll(filepath.Dir(sysctlConfPath), 0o755)
		content := "# Managed by Compute (compute cluster init/join)\nnet.ipv4.ip_forward = 1\n"
		_ = os.WriteFile(sysctlConfPath, []byte(content), 0o644)
	}
	if modprobe != nil {
		for _, mod := range requiredKernelModules {
			modprobe(mod)
		}
	}
	if procIPForwardPath != "" {
		_ = os.WriteFile(procIPForwardPath, []byte("1\n"), 0o644)
	}
}

func findSiblingOrPath(name string) (string, error) {
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), name)
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			return cand, nil
		}
	}
	if found, err := exec.LookPath(name); err == nil {
		return found, nil
	}
	return "", fmt.Errorf("%s binary not found next to compute or in PATH", name)
}

func writeEnvFile0600(path string, updates map[string]string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create env dir %s: %w", dir, err)
	}

	var kept []string
	if existing, err := os.ReadFile(path); err == nil {
		for _, line := range strings.Split(string(existing), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			if strings.HasPrefix(trimmed, "#") {
				kept = append(kept, line)
				continue
			}
			k, _, ok := strings.Cut(line, "=")
			if ok {
				if _, replaced := updates[strings.TrimSpace(k)]; replaced {
					continue
				}
			}
			kept = append(kept, line)
		}
	}

	keys := make([]string, 0, len(updates))
	for k := range updates {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		kept = append(kept, k+"="+formatSystemdEnvValue(updates[k]))
	}

	payload := strings.Join(kept, "\n") + "\n"
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp env file: %w", err)
	}
	tmpName := tmp.Name()
	cleanupTmp := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}

	if err := tmp.Chmod(0o600); err != nil {
		cleanupTmp()
		return fmt.Errorf("chmod env file: %w", err)
	}
	if _, err := tmp.WriteString(payload); err != nil {
		cleanupTmp()
		return fmt.Errorf("write env file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close env file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rename env file %s: %w", path, err)
	}
	return os.Chmod(path, 0o600)
}

func formatSystemdEnvValue(v string) string {
	v = strings.ReplaceAll(v, "\r", "")
	v = strings.ReplaceAll(v, "\n", "")
	if v == "" {
		return `""`
	}
	if strings.ContainsAny(v, " \t\"'\\#") {
		escaped := strings.ReplaceAll(v, `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `"`, `\"`)
		return `"` + escaped + `"`
	}
	return v
}

func formatSystemdExecArg(a string) string {
	if strings.ContainsAny(a, " \t\"'\\") {
		escaped := strings.ReplaceAll(a, `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `"`, `\"`)
		return `"` + escaped + `"`
	}
	return a
}

func renderSystemdUnit(name, workDir, envFile, binPath string, args []string) string {
	parts := make([]string, 0, 1+len(args))
	parts = append(parts, formatSystemdExecArg(binPath))
	for _, a := range args {
		parts = append(parts, formatSystemdExecArg(a))
	}
	execStart := strings.Join(parts, " ")
	var workDirLine string
	if strings.TrimSpace(workDir) != "" {
		workDirLine = "WorkingDirectory=" + strings.TrimSpace(workDir) + "\n"
	}
	var envFileLine string
	if strings.TrimSpace(envFile) != "" {
		envFileLine = "EnvironmentFile=-" + strings.TrimSpace(envFile) + "\n"
	}
	return fmt.Sprintf(`[Unit]
Description=Compute %s daemon
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
%sEnvironment=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
%sExecStart=%s
KillMode=process
Restart=always
RestartSec=3
LimitNOFILE=65536
TasksMax=infinity

[Install]
WantedBy=multi-user.target
`, name, workDirLine, envFileLine, execStart)
}

func installAndStartSystemdUnit(name, workDir, envFile string, envUpdates map[string]string, binPath string, args []string) error {
	if envFile != "" && len(envUpdates) > 0 {
		if err := writeEnvFile0600(envFile, envUpdates); err != nil {
			return err
		}
	}
	unitPath := filepath.Join("/etc/systemd/system", name+".service")
	unit := renderSystemdUnit(name, workDir, envFile, binPath, args)
	if err := os.WriteFile(unitPath, []byte(unit), 0o644); err != nil {
		return err
	}
	if out, err := exec.Command("systemctl", "daemon-reload").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.Command("systemctl", "enable", name+".service").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl enable %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.Command("systemctl", "restart", name+".service").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl restart %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func startDetachedDaemon(binPath string, args, env []string, logPath, pidPath string) (int, error) {
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return 0, fmt.Errorf("open log file %s: %w", logPath, err)
	}
	cmd := exec.Command(binPath, args...)
	cmd.Env = env
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return 0, err
	}
	_ = logFile.Close()
	pid := cmd.Process.Pid
	_ = os.WriteFile(pidPath, []byte(strconv.Itoa(pid)+"\n"), 0o644)
	_ = cmd.Process.Release()
	return pid, nil
}

func waitForReady(ctx context.Context, c *client.Client, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		ready, err := c.Ready(rctx)
		cancel()
		if err == nil && ready != nil && (ready.Ready || strings.EqualFold(ready.Status, "ready")) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	return fmt.Errorf("timed out after %s waiting for /api/v1/ready", timeout)
}

func verifyWorkerHealthy(ctx context.Context, pid int, logPath string, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		if !isProcessRunning(pid) {
			tail, _ := os.ReadFile(logPath)
			return fmt.Errorf("compute-worker (pid %d) exited early: %s", pid, strings.TrimSpace(string(tail)))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	if !isProcessRunning(pid) {
		tail, _ := os.ReadFile(logPath)
		return fmt.Errorf("compute-worker (pid %d) exited early: %s", pid, strings.TrimSpace(string(tail)))
	}
	return nil
}

func isProcessRunning(pid int) bool {
	if pid <= 1 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}

func stopPIDFile(pidPath string) (int, error) {
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		_ = os.Remove(pidPath)
		return 0, err
	}
	proc, err := os.FindProcess(pid)
	if err == nil {
		_ = proc.Signal(syscall.SIGTERM)
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && isProcessRunning(pid) {
			time.Sleep(100 * time.Millisecond)
		}
		if isProcessRunning(pid) {
			_ = proc.Signal(syscall.SIGKILL)
		}
	}
	_ = os.Remove(pidPath)
	return pid, nil
}

func fileSizeOrZero(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() {
		return 0
	}
	return fi.Size()
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
