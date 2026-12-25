package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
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
)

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
	useSystemd := fs.Bool("systemd", false, "Manage computed via systemd when available")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *mode != "all-in-one" && *mode != "control-plane" {
		return errUsage("--mode must be 'all-in-one' or 'control-plane'")
	}

	info := detectOSInfo()
	rep := doctor.Run(doctor.Options{StateDir: *dataDir})

	if os.Geteuid() == 0 {
		applyHostSysctlAndModules()
	}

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

	wantSystemd := *useSystemd && info.Systemd && !info.WSL2
	if wantSystemd {
		if err := installAndStartSystemdUnit("computed", computedBin, daemonArgs, []string{"COMPUTE_ADMIN_PASSWORD=" + *adminPass}); err != nil {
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

	joinCmd := fmt.Sprintf("compute cluster join %s --token %s", apiURL, tokResp.Secret)

	if a.jsonOut {
		return a.printJSON(map[string]any{
			"ok":           true,
			"mode":         *mode,
			"server_url":   apiURL,
			"managed_by":   managedBy,
			"data_dir":     *dataDir,
			"log_path":     logPath,
			"pid_path":     pidPath,
			"config_path":  savedCfg,
			"os":           info,
			"doctor_ok":    rep.OK,
			"images":       imagePaths,
			"join_token":   tokResp.Token.ID,
			"join_command": joinCmd,
		})
	}

	fmt.Fprintf(a.stdout, "Cluster initialized (%s, managed by %s)\n", *mode, managedBy)
	fmt.Fprintf(a.stdout, "  Server:  %s\n", apiURL)
	fmt.Fprintf(a.stdout, "  Config:  %s (profile %q)\n", savedCfg, profName)
	fmt.Fprintf(a.stdout, "  Logs:    %s\n", logPath)
	if !rep.OK {
		fmt.Fprintf(a.stderr, "warning: %d doctor check(s) failed; run 'compute cluster doctor'\n", len(rep.Failures()))
	}
	fmt.Fprintf(a.stdout, "\nTo join a worker node, run:\n  %s\n", joinCmd)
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
	useSystemd := fs.Bool("systemd", false, "Manage compute-worker via systemd when available")
	if err := fs.Parse(rest); err != nil {
		return err
	}

	tokVal := firstNonEmptyString(*token, a.token)
	if tokVal == "" {
		return errUsage("--token is required")
	}

	wsURL, err := normalizeNodelinkURL(serverArg)
	if err != nil {
		return err
	}

	info := detectOSInfo()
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

	workerArgs := []string{
		"--server", wsURL,
		"--token", tokVal,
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

	wantSystemd := *useSystemd && info.Systemd && !info.WSL2
	if wantSystemd {
		if err := installAndStartSystemdUnit("compute-worker", workerBin, workerArgs, nil); err != nil {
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
		pid, err = startDetachedDaemon(workerBin, workerArgs, os.Environ(), logPath, pidPath)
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
	}
	fmt.Fprintf(a.stdout, "  Logs:    %s\n", logPath)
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
		name := fs.String("name", "worker-join", "Token name")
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
		resp, err := c.CreateNodeToken(ctx, api.CreateNodeTokenRequest{
			Name:       *name,
			PoolID:     *pool,
			NodeLabels: lm,
			SingleUse:  *singleUse,
			TTLSeconds: *ttl,
		})
		if err != nil {
			return err
		}
		joinCmd := fmt.Sprintf("compute cluster join %s --token %s", c.BaseURL(), resp.Secret)
		if a.jsonOut {
			return a.printJSON(map[string]any{
				"token":        resp.Token,
				"secret":       resp.Secret,
				"join_command": joinCmd,
			})
		}
		fmt.Fprintf(a.stdout, "ID: %s\nSECRET: %s\nJOIN: %s\n", resp.Token.ID, resp.Secret, joinCmd)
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
	if strings.HasPrefix(l, ":") {
		return "http://127.0.0.1" + l
	}
	if strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "https://") {
		return strings.TrimRight(l, "/")
	}
	return "http://" + l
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

func applyHostSysctlAndModules() {
	_ = os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1\n"), 0o644)
	for _, mod := range []string{"kvm", "wireguard", "vhost_vsock"} {
		_ = exec.Command("modprobe", mod).Run()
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

func installAndStartSystemdUnit(name, binPath string, args, env []string) error {
	unitPath := filepath.Join("/etc/systemd/system", name+".service")
	var envLines strings.Builder
	for _, e := range env {
		envLines.WriteString("Environment=" + e + "\n")
	}
	execStart := binPath
	if len(args) > 0 {
		execStart += " " + strings.Join(args, " ")
	}
	unit := fmt.Sprintf(`[Unit]
Description=Compute %s daemon
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
%sExecStart=%s
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
`, name, envLines.String(), execStart)

	if err := os.WriteFile(unitPath, []byte(unit), 0o644); err != nil {
		return err
	}
	if out, err := exec.Command("systemctl", "daemon-reload").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.Command("systemctl", "enable", "--now", name+".service").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl enable --now %s: %w: %s", name, err, strings.TrimSpace(string(out)))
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
