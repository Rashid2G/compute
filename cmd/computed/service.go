package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/Rashid2G/compute/internal/config"
)

const (
	defaultServiceName        = "computed"
	defaultSystemUnitDir      = "/etc/systemd/system"
	defaultSystemBinPath      = "/usr/local/bin/computed"
	defaultSystemConfigPath   = "/etc/compute/daemon.json"
	defaultSystemEnvPath      = "/etc/compute/compute.env"
	defaultServicePathEnv     = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	defaultModulesLoadContent = "# Managed by computed service install\ntun\nbridge\nbr_netfilter\nvhost_net\nvhost_vsock\nnf_nat\n"
	defaultSysctlContent      = "# Managed by computed service install\nnet.ipv4.ip_forward = 1\nnet.bridge.bridge-nf-call-iptables = 0\nnet.bridge.bridge-nf-call-arptables = 0\n"
)

var (
	defaultKernelModules = []string{"tun", "bridge", "br_netfilter", "vhost_net", "vhost_vsock", "nf_nat"}
	validServiceNameRe   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.@-]{0,63}$`)

	// Injectable hooks for deterministic unit testing.
	serviceGeteuidFunc     = os.Geteuid
	serviceUserHomeDirFunc = os.UserHomeDir
	serviceExecutableFunc  = os.Executable
	serviceLookPathFunc    = exec.LookPath
	serviceSystemdActive   = defaultServiceSystemdActive
	serviceRunCmd          = defaultServiceRunCmd
	serviceModulesLoadPath = "/etc/modules-load.d/compute.conf"
	serviceSysctlPath      = "/etc/sysctl.d/99-compute.conf"
	serviceHealthTimeout   = 10 * time.Second
)

func defaultServiceSystemdActive(scope string) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	if _, err := serviceLookPathFunc("systemctl"); err != nil {
		return false
	}
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		return false
	}
	if scope == "user" {
		// Verify a user systemd manager is reachable (e.g. XDG_RUNTIME_DIR/bus).
		out, err := serviceRunCmd("systemctl", "--user", "show-environment")
		_ = out
		return err == nil
	}
	return true
}

func defaultServiceRunCmd(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func runService(args []string) {
	if len(args) < 1 {
		printServiceUsage(os.Stdout)
		os.Exit(1)
	}

	switch strings.ToLower(strings.TrimSpace(args[0])) {
	case "install", "setup":
		runServiceInstall(args[1:])
	case "uninstall", "remove":
		runServiceUninstall(args[1:])
	case "status":
		runServiceStatus(args[1:])
	case "start":
		runServiceControl("start", args[1:])
	case "stop":
		runServiceControl("stop", args[1:])
	case "restart":
		runServiceControl("restart", args[1:])
	case "enable":
		runServiceControl("enable", args[1:])
	case "disable":
		runServiceControl("disable", args[1:])
	case "logs", "log":
		runServiceLogs(args[1:])
	case "help", "-h", "--help":
		printServiceUsage(os.Stdout)
	default:
		fmt.Fprintf(os.Stderr, "Unknown service command: %s\n\n", args[0])
		printServiceUsage(os.Stderr)
		os.Exit(1)
	}
}

func printServiceUsage(w io.Writer) {
	fmt.Fprintln(w, "Manage computed as a native systemd service (no Docker required).")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  computed service <command> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintln(w, "  install     Install, enable on boot, and start computed.service")
	fmt.Fprintln(w, "  uninstall   Stop, disable, and remove the systemd unit")
	fmt.Fprintln(w, "  status      Show systemd service status and health check")
	fmt.Fprintln(w, "  start       Start the systemd service")
	fmt.Fprintln(w, "  stop        Stop the systemd service")
	fmt.Fprintln(w, "  restart     Restart the systemd service")
	fmt.Fprintln(w, "  enable      Enable the systemd service to start on boot")
	fmt.Fprintln(w, "  disable     Disable automatic startup on boot")
	fmt.Fprintln(w, "  logs        Show recent journald logs for the service")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Examples:")
	fmt.Fprintln(w, "  sudo computed service install")
	fmt.Fprintln(w, "  sudo computed service install --expose")
	fmt.Fprintln(w, "  computed service install --user-service --mode master")
	fmt.Fprintln(w, "  computed service status")
	fmt.Fprintln(w, "  sudo computed service uninstall")
}

type serviceInstallOptions struct {
	Scope          string
	Name           string
	BinaryPath     string
	NoCopyBinary   bool
	ConfigPath     string
	EnvFilePath    string
	DataDir        string
	UnitDir        string
	Mode           string
	ListenAddr     string
	Expose         bool
	PublicURL      string
	AdminPassword  string
	ServiceUser    string
	NoEnable       bool
	NoStart        bool
	NoBootSysctl   bool
	NoLinger       bool
	PreserveConfig bool
	Force          bool
	DryRun         bool

	// Tracks which flags were explicitly set so existing daemon.json is only
	// modified for fields the operator explicitly requested.
	ListenExplicit    bool
	ModeExplicit      bool
	DataDirExplicit   bool
	PublicURLExplicit bool
}

type serviceInstallResult struct {
	Scope             string   `json:"scope"`
	Name              string   `json:"name"`
	UnitName          string   `json:"unit_name"`
	UnitPath          string   `json:"unit_path"`
	UnitContent       string   `json:"unit_content"`
	BinaryPath        string   `json:"binary_path"`
	CopiedBinary      bool     `json:"copied_binary"`
	ConfigPath        string   `json:"config_path"`
	ConfigWritten     bool     `json:"config_written"`
	EnvFilePath       string   `json:"env_file_path"`
	EnvFileWritten    bool     `json:"env_file_written"`
	DataDir           string   `json:"data_dir"`
	Mode              string   `json:"mode"`
	ListenAddr        string   `json:"listen_addr"`
	PublicURL         string   `json:"public_url,omitempty"`
	GeneratedPassword string   `json:"generated_password,omitempty"`
	BootSysctlFiles   []string `json:"boot_sysctl_files,omitempty"`
	SystemdActive     bool     `json:"systemd_active"`
	Enabled           bool     `json:"enabled"`
	Started           bool     `json:"started"`
	Healthy           bool     `json:"healthy"`
	Ready             bool     `json:"ready"`
	ReadinessState    string   `json:"readiness_state,omitempty"`
	ReadinessDetail   string   `json:"readiness_detail,omitempty"`
	ReadinessIssues   []string `json:"readiness_issues,omitempty"`
	LingerEnabled     bool     `json:"linger_enabled,omitempty"`
	Notes             []string `json:"notes,omitempty"`
}

func runServiceInstall(args []string) {
	fs := flag.NewFlagSet("service install", flag.ExitOnError)
	scope := fs.String("scope", "auto", "Install scope: auto (system when root, else user), system, or user")
	userService := fs.Bool("user-service", false, "Shorthand for --scope user")
	name := fs.String("name", defaultServiceName, "Systemd service name (without .service suffix)")
	binaryPath := fs.String("binary", "", "Explicit path to computed binary for ExecStart")
	noCopyBinary := fs.Bool("no-copy-binary", false, "Use the current executable path in-place instead of installing to /usr/local/bin/computed (or ~/.local/bin/computed)")
	configPath := fs.String("config", "", "Path to daemon.json (default /etc/compute/daemon.json or ~/.compute/daemon.json)")
	envFile := fs.String("env-file", "", "Path to compute.env (default <config-dir>/compute.env)")
	dataDir := fs.String("data-dir", "", "Data directory (default /var/lib/compute or ~/.compute)")
	unitDir := fs.String("unit-dir", "", "Override systemd unit directory")
	mode := fs.String("mode", config.ModeAllInOne, "Daemon mode: all-in-one or master")
	listen := fs.String("listen", "", "Listen address (default 127.0.0.1:18080, or 0.0.0.0:18080 with --expose)")
	expose := fs.Bool("expose", false, "Expose on 0.0.0.0:18080 with auto-detected public URL and generated admin password")
	publicURL := fs.String("public-url", "", "Externally reachable control-plane URL")
	adminPassword := fs.String("admin-password", "", "Set admin password in compute.env (auto-generated when --expose is set)")
	serviceUser := fs.String("service-user", "", "Linux user for system service User= directive (default root)")
	noEnable := fs.Bool("no-enable", false, "Install unit without enabling automatic start on boot")
	noStart := fs.Bool("no-start", false, "Install and enable unit without starting it immediately")
	noBootSysctl := fs.Bool("no-boot-sysctl", false, "Skip writing /etc/modules-load.d/compute.conf and /etc/sysctl.d/99-compute.conf")
	noLinger := fs.Bool("no-linger", false, "Skip loginctl enable-linger for --scope user")
	preserveConfig := fs.Bool("preserve-config", false, "Do not modify an existing daemon.json even when path/mode flags are passed")
	force := fs.Bool("force", false, "Overwrite existing daemon.json with freshly generated defaults")
	dryRun := fs.Bool("dry-run", false, "Show planned changes and rendered unit file without writing files or calling systemctl")
	_ = fs.Parse(args)

	opts := serviceInstallOptions{
		Scope:          *scope,
		Name:           *name,
		BinaryPath:     *binaryPath,
		NoCopyBinary:   *noCopyBinary,
		ConfigPath:     *configPath,
		EnvFilePath:    *envFile,
		DataDir:        *dataDir,
		UnitDir:        *unitDir,
		Mode:           *mode,
		ListenAddr:     *listen,
		Expose:         *expose,
		PublicURL:      *publicURL,
		AdminPassword:  *adminPassword,
		ServiceUser:    *serviceUser,
		NoEnable:       *noEnable,
		NoStart:        *noStart,
		NoBootSysctl:   *noBootSysctl,
		NoLinger:       *noLinger,
		PreserveConfig: *preserveConfig,
		Force:          *force,
		DryRun:         *dryRun,
	}
	if *userService {
		opts.Scope = "user"
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "listen":
			opts.ListenExplicit = true
		case "mode":
			opts.ModeExplicit = true
		case "data-dir":
			opts.DataDirExplicit = true
		case "public-url":
			opts.PublicURLExplicit = true
		}
	})

	res, err := executeServiceInstall(opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	printServiceInstallResult(os.Stdout, res, opts.DryRun)
}

func normalizeServiceScope(scope string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "", "auto":
		if serviceGeteuidFunc() == 0 {
			return "system", nil
		}
		return "user", nil
	case "system":
		return "system", nil
	case "user":
		return "user", nil
	default:
		return "", fmt.Errorf("invalid --scope %q: expected auto, system, or user", scope)
	}
}

func normalizeServiceName(name string) (string, error) {
	name = strings.TrimSpace(name)
	name = strings.TrimSuffix(name, ".service")
	if name == "" {
		name = defaultServiceName
	}
	if strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) || !validServiceNameRe.MatchString(name) {
		return "", fmt.Errorf("invalid service name %q: must start with alphanumeric and contain only [a-zA-Z0-9_.@-]", name)
	}
	return name, nil
}

func defaultServicePaths(scope string) (unitDir, binPath, cfgPath, dataDir string, err error) {
	if scope == "system" {
		return defaultSystemUnitDir, defaultSystemBinPath, defaultSystemConfigPath, config.SystemDataDir, nil
	}
	home, err := serviceUserHomeDirFunc()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", "", "", "", fmt.Errorf("determine home directory for user service: %w", err)
	}
	xdgCfg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME"))
	if xdgCfg == "" {
		xdgCfg = filepath.Join(home, ".config")
	}
	unitDir = filepath.Join(xdgCfg, "systemd", "user")
	binPath = filepath.Join(home, ".local", "bin", "computed")
	dataDir = filepath.Join(home, ".compute")
	cfgPath = filepath.Join(dataDir, "daemon.json")
	return unitDir, binPath, cfgPath, dataDir, nil
}

func systemdQuoteArg(arg string) string {
	if arg == "" {
		return `""`
	}
	needsQuote := false
	for _, r := range arg {
		if r == ' ' || r == '\t' || r == '"' || r == '\\' || r == '\'' || r == '%' {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return arg
	}
	escaped := strings.ReplaceAll(arg, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	escaped = strings.ReplaceAll(escaped, `%`, `%%`)
	return `"` + escaped + `"`
}

func renderSystemdUnit(scope, mode, serviceUser, dataDir, envFilePath, binaryPath, configPath string, includeLoopbackDefaultPassword bool) string {
	var b strings.Builder
	desc := "Compute Daemon"
	if mode == config.ModeMaster {
		desc = "Compute Daemon (Control Plane)"
	}

	b.WriteString("[Unit]\n")
	fmt.Fprintf(&b, "Description=%s\n", desc)
	b.WriteString("Documentation=https://github.com/Rashid2G/compute\n")
	if scope == "system" {
		b.WriteString("After=network-online.target\n")
		b.WriteString("Wants=network-online.target\n")
	} else {
		b.WriteString("After=network.target\n")
		b.WriteString("Wants=network.target\n")
	}

	b.WriteString("\n[Service]\n")
	b.WriteString("Type=simple\n")
	if scope == "system" {
		if strings.TrimSpace(serviceUser) == "" {
			serviceUser = "root"
		}
		fmt.Fprintf(&b, "User=%s\n", serviceUser)
	}
	fmt.Fprintf(&b, "WorkingDirectory=%s\n", systemdQuoteArg(dataDir))
	fmt.Fprintf(&b, "Environment=PATH=%s\n", defaultServicePathEnv)
	fmt.Fprintf(&b, "Environment=%s\n", systemdQuoteArg("COMPUTE_DATA_DIR="+dataDir))
	if includeLoopbackDefaultPassword {
		fmt.Fprintf(&b, "# Safe loopback quickstart default; %s overrides this.\n", envFilePath)
		b.WriteString("Environment=COMPUTE_ADMIN_PASSWORD=admin\n")
	} else {
		fmt.Fprintf(&b, "# Credentials and overrides are loaded from %s (mode 0600).\n", envFilePath)
	}
	fmt.Fprintf(&b, "EnvironmentFile=-%s\n", systemdQuoteArg(envFilePath))
	fmt.Fprintf(&b, "ExecStart=%s --config %s\n", systemdQuoteArg(binaryPath), systemdQuoteArg(configPath))
	b.WriteString("# Keep Firecracker microVM processes alive across daemon restarts/upgrades.\n")
	b.WriteString("# Reconciliation re-adopts them by PID when the daemon comes back.\n")
	b.WriteString("KillMode=process\n")
	b.WriteString("Restart=always\n")
	b.WriteString("RestartSec=3s\n")
	b.WriteString("TimeoutStopSec=30s\n")
	if scope == "system" {
		b.WriteString("LimitNOFILE=65536\n")
		b.WriteString("TasksMax=infinity\n")
	}

	b.WriteString("\n[Install]\n")
	if scope == "system" {
		b.WriteString("WantedBy=multi-user.target\n")
	} else {
		b.WriteString("WantedBy=default.target\n")
	}
	return b.String()
}

// atomicWriteFile writes data to a temporary file in the destination directory,
// sets perm before any data is written (avoiding a world-readable window for
// 0600 secret files), fsyncs, and atomically renames it into place.
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create directory %s: %w", dir, err)
	}
	tmpFile, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	// os.CreateTemp uses mode 0600; apply target perm before writing if narrower
	// or after writing if wider so sensitive files never have a permissive window.
	if perm&0077 == 0 {
		if err := tmpFile.Chmod(perm); err != nil {
			_ = tmpFile.Close()
			return fmt.Errorf("chmod temp file %s: %w", tmpPath, err)
		}
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp file %s: %w", tmpPath, err)
	}
	if perm&0077 != 0 {
		if err := tmpFile.Chmod(perm); err != nil {
			_ = tmpFile.Close()
			return fmt.Errorf("chmod temp file %s: %w", tmpPath, err)
		}
	}
	_ = tmpFile.Sync()
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmpPath, path, err)
	}
	cleanupTmp = false
	return nil
}

func atomicCopyExecutable(src, dst string) (bool, error) {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return false, fmt.Errorf("stat source binary %s: %w", src, err)
	}
	if !srcInfo.Mode().IsRegular() {
		return false, fmt.Errorf("source binary %s is not a regular file", src)
	}
	if dstInfo, err := os.Stat(dst); err == nil && os.SameFile(srcInfo, dstInfo) {
		return false, nil
	}

	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return false, fmt.Errorf("create binary directory %s: %w", filepath.Dir(dst), err)
	}

	in, err := os.Open(src)
	if err != nil {
		return false, fmt.Errorf("open source binary %s: %w", src, err)
	}
	defer in.Close()

	tmpFile, err := os.CreateTemp(filepath.Dir(dst), ".computed-install-*")
	if err != nil {
		return false, fmt.Errorf("create temp binary in %s: %w", filepath.Dir(dst), err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmpFile, in); err != nil {
		_ = tmpFile.Close()
		return false, fmt.Errorf("copy binary to %s: %w", tmpPath, err)
	}
	if err := tmpFile.Chmod(0755); err != nil {
		_ = tmpFile.Close()
		return false, fmt.Errorf("chmod temp binary: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return false, fmt.Errorf("close temp binary: %w", err)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return false, fmt.Errorf("install binary to %s: %w", dst, err)
	}
	cleanupTmp = false
	return true, nil
}

func resolveFirecrackerPath(binDir string) string {
	candidate := filepath.Join(binDir, "firecracker")
	if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
		return candidate
	}
	if found, err := serviceLookPathFunc("firecracker"); err == nil && found != "" {
		return found
	}
	return "/usr/local/bin/firecracker"
}

func buildDefaultDaemonConfigMap(mode, listenAddr, publicURL, dataDir, firecrackerBin string) map[string]any {
	serverMap := map[string]any{
		"mode":            mode,
		"listen":          listenAddr,
		"db_path":         filepath.Join(dataDir, "data", "state.db"),
		"firecracker_bin": firecrackerBin,
		"auth_enabled":    true,
		"auto_bootstrap":  true,
	}
	if publicURL != "" {
		serverMap["public_url"] = publicURL
	}
	return map[string]any{
		"server": serverMap,
		"network": map[string]any{
			"mode":        "nat",
			"bridge_name": "mft3br0",
			"bridge_ip":   "172.16.0.1/16",
			"subnet":      "172.16.0.0/16",
			"gateway_ip":  "172.16.0.1",
		},
		"defaults": map[string]any{
			"vcpus":        1,
			"memory_mb":    2048,
			"disk_size_mb": config.DefaultDiskSizeMB,
			"image":        config.DefaultImageName,
		},
		"images": map[string]any{
			"images_dir":     filepath.Join(dataDir, "images"),
			"vms_dir":        filepath.Join(dataDir, "vms"),
			"default_kernel": "vmlinux",
			"default_rootfs": config.DefaultRootfsName,
			"ssh_key_path":   filepath.Join(dataDir, "images", "ssh", "id_ed25519"),
		},
		"resources": map[string]any{
			"max_running_vms":        0,
			"max_total_vcpus":        0,
			"max_total_memory_mb":    0,
			"max_total_disk_mb":      0,
			"min_free_disk_space_mb": 512,
		},
		"jobs": map[string]any{
			"local_execution":      true,
			"max_concurrent":       2,
			"boot_timeout_seconds": 90,
		},
	}
}

func executeServiceInstall(opts serviceInstallOptions) (*serviceInstallResult, error) {
	scope, err := normalizeServiceScope(opts.Scope)
	if err != nil {
		return nil, err
	}
	if scope == "system" && serviceGeteuidFunc() != 0 && !opts.DryRun {
		return nil, fmt.Errorf("installing a system-wide systemd service requires root privileges; re-run with `sudo computed service install` or use `--scope user`")
	}

	serviceName, err := normalizeServiceName(opts.Name)
	if err != nil {
		return nil, err
	}
	unitName := serviceName + ".service"

	normMode, err := config.NormalizeMode(opts.Mode)
	if err != nil {
		return nil, err
	}

	defUnitDir, defBinPath, defCfgPath, defDataDir, err := defaultServicePaths(scope)
	if err != nil {
		return nil, err
	}

	unitDir := strings.TrimSpace(opts.UnitDir)
	if unitDir == "" {
		unitDir = defUnitDir
	}
	unitPath := filepath.Join(unitDir, unitName)

	dataDir := strings.TrimSpace(opts.DataDir)
	if dataDir == "" {
		dataDir = defDataDir
	}
	if abs, absErr := filepath.Abs(dataDir); absErr == nil {
		dataDir = abs
	}

	cfgPath := strings.TrimSpace(opts.ConfigPath)
	if cfgPath == "" {
		cfgPath = defCfgPath
	}
	if abs, absErr := filepath.Abs(cfgPath); absErr == nil {
		cfgPath = abs
	}

	envPath := strings.TrimSpace(opts.EnvFilePath)
	if envPath == "" {
		envPath = filepath.Join(filepath.Dir(cfgPath), "compute.env")
	}
	if abs, absErr := filepath.Abs(envPath); absErr == nil {
		envPath = abs
	}

	// Determine target binary path and whether to copy the current executable.
	srcExe, exeErr := serviceExecutableFunc()
	if exeErr == nil {
		if resolved, evalErr := filepath.EvalSymlinks(srcExe); evalErr == nil {
			srcExe = resolved
		}
	}

	targetBin := strings.TrimSpace(opts.BinaryPath)
	shouldCopyBin := false
	if targetBin != "" {
		if abs, absErr := filepath.Abs(targetBin); absErr == nil {
			targetBin = abs
		}
		if !opts.DryRun {
			info, statErr := os.Stat(targetBin)
			if statErr != nil {
				return nil, fmt.Errorf("--binary %s: %w", targetBin, statErr)
			}
			if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
				return nil, fmt.Errorf("--binary %s is not an executable file", targetBin)
			}
		}
	} else if opts.NoCopyBinary {
		if exeErr != nil {
			return nil, fmt.Errorf("resolve current executable path: %w", exeErr)
		}
		targetBin = srcExe
	} else {
		targetBin = defBinPath
		shouldCopyBin = true
		if exeErr != nil && !opts.DryRun {
			return nil, fmt.Errorf("resolve current executable path: %w", exeErr)
		}
	}

	// Inspect existing daemon.json if present.
	var existingCfg config.GlobalConfig
	configExists := false
	if _, statErr := os.Stat(cfgPath); statErr == nil {
		configExists = true
		if loaded, loadErr := config.LoadConfigFile(cfgPath); loadErr == nil {
			existingCfg = loaded
		} else if !opts.Force {
			return nil, fmt.Errorf("parse existing %s: %w (pass --force to overwrite)", cfgPath, loadErr)
		}
	}

	// Resolve effective mode, listen address, and public URL.
	effectiveMode := normMode
	if configExists && !opts.Force && !opts.ModeExplicit && existingCfg.Server.Mode != "" {
		effectiveMode = existingCfg.EffectiveMode()
	}

	effectiveListen := strings.TrimSpace(opts.ListenAddr)
	if effectiveListen == "" {
		if opts.Expose {
			port := "18080"
			if configExists && existingCfg.Server.ListenAddr != "" && !strings.HasPrefix(existingCfg.Server.ListenAddr, "unix://") {
				if _, p, splitErr := net.SplitHostPort(strings.TrimPrefix(existingCfg.Server.ListenAddr, "tcp://")); splitErr == nil && p != "" {
					port = p
				}
			}
			effectiveListen = net.JoinHostPort("0.0.0.0", port)
		} else if configExists && !opts.Force && strings.TrimSpace(existingCfg.Server.ListenAddr) != "" {
			effectiveListen = strings.TrimSpace(existingCfg.Server.ListenAddr)
		} else {
			effectiveListen = "127.0.0.1:18080"
		}
	}

	scheme := "http"
	if configExists && !opts.Force && existingCfg.Server.TLSCertFile != "" {
		scheme = "https"
	}

	effectivePublicURL := strings.TrimRight(strings.TrimSpace(opts.PublicURL), "/")
	if effectivePublicURL != "" && !strings.Contains(effectivePublicURL, "://") {
		effectivePublicURL = scheme + "://" + effectivePublicURL
	}
	if effectivePublicURL == "" && configExists && !opts.Force {
		effectivePublicURL = strings.TrimRight(existingCfg.Server.NormalizedPublicURL(), "/")
	}
	if effectivePublicURL == "" && (!isLoopbackListen(effectiveListen) || opts.Expose) {
		port := "18080"
		if _, p, splitErr := net.SplitHostPort(strings.TrimPrefix(effectiveListen, "tcp://")); splitErr == nil && p != "" {
			port = p
		}
		if ips := hostReachableIPsFunc(); len(ips) > 0 {
			effectivePublicURL = fmt.Sprintf("%s://%s", scheme, net.JoinHostPort(ips[0], port))
		}
	}

	// Validate and prepare compute.env credentials.
	envKV, envLines, err := parseEnvFileKV(envPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", envPath, err)
	}
	if !opts.ListenExplicit && !opts.Expose {
		if envListen := strings.TrimSpace(envKV["COMPUTE_LISTEN"]); envListen != "" {
			effectiveListen = envListen
		}
	}
	if !opts.PublicURLExplicit && !opts.Expose {
		if envPub := strings.TrimSpace(envKV["COMPUTE_PUBLIC_URL"]); envPub != "" {
			effectivePublicURL = envPub
		}
	}
	envUpdates := make(map[string]string)
	var generatedPW string

	explicitPW := strings.TrimSpace(opts.AdminPassword)
	if !isLoopbackListen(effectiveListen) {
		existingPW := strings.TrimSpace(envKV["COMPUTE_ADMIN_PASSWORD"])
		existingSecret := strings.TrimSpace(envKV["COMPUTE_ADMIN_SECRET"])
		switch {
		case explicitPW != "":
			if explicitPW == "admin" {
				return nil, fmt.Errorf("refusing to configure non-loopback listen %s with default password \"admin\"; choose a stronger password or omit --admin-password to auto-generate one", effectiveListen)
			}
			envUpdates["COMPUTE_ADMIN_PASSWORD"] = explicitPW
		case existingPW != "" && existingPW != "admin":
			// Preserve existing strong password.
		case existingSecret != "":
			// Preserve existing admin secret.
		default:
			pw, genErr := generateExposePassword()
			if genErr != nil {
				return nil, genErr
			}
			generatedPW = pw
			envUpdates["COMPUTE_ADMIN_PASSWORD"] = pw
		}
	} else if explicitPW != "" {
		envUpdates["COMPUTE_ADMIN_PASSWORD"] = explicitPW
	}

	// Keep existing env overrides synchronized if they already override listen/public URL.
	if _, hasListen := envKV["COMPUTE_LISTEN"]; hasListen && (opts.ListenExplicit || opts.Expose) {
		envUpdates["COMPUTE_LISTEN"] = effectiveListen
	}
	if _, hasPub := envKV["COMPUTE_PUBLIC_URL"]; hasPub && effectivePublicURL != "" && (opts.PublicURLExplicit || opts.Expose) {
		envUpdates["COMPUTE_PUBLIC_URL"] = effectivePublicURL
	}

	serviceUser := strings.TrimSpace(opts.ServiceUser)
	if scope == "system" && serviceUser == "" {
		serviceUser = "root"
	}

	envHasPasswordOrSecret := strings.TrimSpace(envKV["COMPUTE_ADMIN_PASSWORD"]) != "" ||
		strings.TrimSpace(envKV["COMPUTE_ADMIN_SECRET"]) != "" ||
		strings.TrimSpace(envUpdates["COMPUTE_ADMIN_PASSWORD"]) != ""
	includeLoopbackDefaultPassword := isLoopbackListen(effectiveListen) && !opts.Expose && !envHasPasswordOrSecret

	unitContent := renderSystemdUnit(scope, effectiveMode, serviceUser, dataDir, envPath, targetBin, cfgPath, includeLoopbackDefaultPassword)

	res := &serviceInstallResult{
		Scope:             scope,
		Name:              serviceName,
		UnitName:          unitName,
		UnitPath:          unitPath,
		UnitContent:       unitContent,
		BinaryPath:        targetBin,
		ConfigPath:        cfgPath,
		EnvFilePath:       envPath,
		DataDir:           dataDir,
		Mode:              effectiveMode,
		ListenAddr:        effectiveListen,
		PublicURL:         effectivePublicURL,
		GeneratedPassword: generatedPW,
	}

	if opts.DryRun {
		return res, nil
	}

	// 1. Create standard directories.
	dirs := []struct {
		path string
		perm os.FileMode
	}{
		{filepath.Dir(cfgPath), 0755},
		{filepath.Dir(envPath), 0755},
		{unitDir, 0755},
		{dataDir, 0755},
		{filepath.Join(dataDir, "data"), 0750},
	}
	if effectiveMode != config.ModeMaster {
		dirs = append(dirs,
			struct {
				path string
				perm os.FileMode
			}{filepath.Join(dataDir, "images"), 0755},
			struct {
				path string
				perm os.FileMode
			}{filepath.Join(dataDir, "images", "ssh"), 0700},
			struct {
				path string
				perm os.FileMode
			}{filepath.Join(dataDir, "vms"), 0755},
			struct {
				path string
				perm os.FileMode
			}{filepath.Join(dataDir, "templates"), 0755},
			struct {
				path string
				perm os.FileMode
			}{filepath.Join(dataDir, "volumes"), 0755},
		)
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d.path, d.perm); err != nil {
			return nil, fmt.Errorf("create directory %s: %w", d.path, err)
		}
	}

	// 2. Install/copy binary if needed.
	if shouldCopyBin {
		copied, copyErr := atomicCopyExecutable(srcExe, targetBin)
		if copyErr != nil {
			return nil, copyErr
		}
		res.CopiedBinary = copied
	}

	// 3. Write or update daemon.json.
	shouldWriteConfig := !configExists || opts.Force || (!opts.PreserveConfig && (opts.ListenExplicit || opts.Expose || opts.ModeExplicit || opts.DataDirExplicit || opts.PublicURLExplicit))
	if shouldWriteConfig {
		var rawMap map[string]any
		if configExists && !opts.Force {
			if data, readErr := os.ReadFile(cfgPath); readErr == nil && len(bytes.TrimSpace(data)) > 0 {
				if unmarshalErr := json.Unmarshal(data, &rawMap); unmarshalErr != nil {
					return nil, fmt.Errorf("parse %s: %w", cfgPath, unmarshalErr)
				}
			}
		}
		if rawMap == nil {
			fcBin := resolveFirecrackerPath(filepath.Dir(targetBin))
			rawMap = buildDefaultDaemonConfigMap(effectiveMode, effectiveListen, effectivePublicURL, dataDir, fcBin)
		} else {
			serverMap, ok := rawMap["server"].(map[string]any)
			if !ok || serverMap == nil {
				serverMap = make(map[string]any)
			}
			if opts.ListenExplicit || opts.Expose {
				serverMap["listen"] = effectiveListen
			}
			if opts.ModeExplicit {
				serverMap["mode"] = effectiveMode
			}
			if opts.PublicURLExplicit || (opts.Expose && effectivePublicURL != "") {
				if effectivePublicURL != "" {
					serverMap["public_url"] = effectivePublicURL
				}
			}
			if opts.DataDirExplicit {
				serverMap["db_path"] = filepath.Join(dataDir, "data", "state.db")
				imagesMap, ok := rawMap["images"].(map[string]any)
				if !ok || imagesMap == nil {
					imagesMap = make(map[string]any)
				}
				imagesMap["images_dir"] = filepath.Join(dataDir, "images")
				imagesMap["vms_dir"] = filepath.Join(dataDir, "vms")
				imagesMap["ssh_key_path"] = filepath.Join(dataDir, "images", "ssh", "id_ed25519")
				rawMap["images"] = imagesMap
			}
			rawMap["server"] = serverMap
		}

		encoded, marshalErr := json.MarshalIndent(rawMap, "", "  ")
		if marshalErr != nil {
			return nil, fmt.Errorf("marshal daemon.json: %w", marshalErr)
		}
		encoded = append(encoded, '\n')
		if writeErr := atomicWriteFile(cfgPath, encoded, 0644); writeErr != nil {
			return nil, fmt.Errorf("write %s: %w", cfgPath, writeErr)
		}
		res.ConfigWritten = true
	}

	// 4. Write compute.env atomically with mode 0600 if updates are needed.
	if len(envUpdates) > 0 {
		if len(envLines) == 0 {
			envLines = []string{"# Compute daemon environment overrides (managed by computed service install)"}
		}
		content := upsertEnvLines(envLines, envUpdates)
		if writeErr := atomicWriteFile(envPath, []byte(content), 0600); writeErr != nil {
			return nil, fmt.Errorf("write %s: %w", envPath, writeErr)
		}
		res.EnvFileWritten = true
	}

	// 5. Persist and immediately apply kernel modules and sysctls for system-wide all-in-one hosts.
	if scope == "system" && effectiveMode != config.ModeMaster && !opts.NoBootSysctl {
		if serviceModulesLoadPath != "" {
			if err := atomicWriteFile(serviceModulesLoadPath, []byte(defaultModulesLoadContent), 0644); err != nil {
				res.Notes = append(res.Notes, fmt.Sprintf("could not write %s: %v", serviceModulesLoadPath, err))
			} else {
				res.BootSysctlFiles = append(res.BootSysctlFiles, serviceModulesLoadPath)
			}
		}
		if _, err := serviceLookPathFunc("modprobe"); err == nil {
			for _, mod := range defaultKernelModules {
				if out, err := serviceRunCmd("modprobe", mod); err != nil {
					res.Notes = append(res.Notes, fmt.Sprintf("modprobe %s warning: %v (%s)", mod, err, out))
				}
			}
		}
		if serviceSysctlPath != "" {
			if err := atomicWriteFile(serviceSysctlPath, []byte(defaultSysctlContent), 0644); err != nil {
				res.Notes = append(res.Notes, fmt.Sprintf("could not write %s: %v", serviceSysctlPath, err))
			} else {
				res.BootSysctlFiles = append(res.BootSysctlFiles, serviceSysctlPath)
				if _, err := serviceLookPathFunc("sysctl"); err == nil {
					if out, err := serviceRunCmd("sysctl", "-p", serviceSysctlPath); err != nil {
						res.Notes = append(res.Notes, fmt.Sprintf("sysctl -p %s warning: %v (%s)", serviceSysctlPath, err, out))
					}
				}
			}
		}
	}

	// 6. Write the systemd unit file atomically.
	if err := atomicWriteFile(unitPath, []byte(unitContent), 0644); err != nil {
		return nil, fmt.Errorf("write systemd unit %s: %w", unitPath, err)
	}

	// 7. Reload systemd, enable on boot, and start.
	res.SystemdActive = serviceSystemdActive(scope)
	if !res.SystemdActive {
		res.Notes = append(res.Notes, fmt.Sprintf("systemd (%s) is not active in this environment; unit written to %s", scope, unitPath))
		return res, nil
	}

	if out, err := runSystemctl(scope, "daemon-reload"); err != nil {
		return nil, fmt.Errorf("systemctl daemon-reload failed: %w (%s)", err, out)
	}

	if !opts.NoEnable {
		if out, err := runSystemctl(scope, "enable", unitName); err != nil {
			return nil, fmt.Errorf("systemctl enable %s failed: %w (%s)", unitName, err, out)
		}
		res.Enabled = true

		if scope == "user" && !opts.NoLinger {
			if curUser, uErr := user.Current(); uErr == nil && curUser.Username != "" {
				if _, lErr := serviceLookPathFunc("loginctl"); lErr == nil {
					if out, lErr := serviceRunCmd("loginctl", "enable-linger", curUser.Username); lErr == nil {
						res.LingerEnabled = true
					} else {
						res.Notes = append(res.Notes, fmt.Sprintf("could not enable user linger automatically (%s); run `sudo loginctl enable-linger %s` so the user service starts on boot before login", out, curUser.Username))
					}
				}
			}
		}
	}

	if !opts.NoStart {
		// Use restart so re-running install picks up an updated binary, unit, or config.
		if out, err := runSystemctl(scope, "restart", unitName); err != nil {
			return nil, fmt.Errorf("systemctl restart %s failed: %w (%s)", unitName, err, out)
		}
		res.Started = true

		if waitForServiceHealth(effectiveListen, scheme == "https", serviceHealthTimeout) {
			res.Healthy = true
			res.Ready, res.ReadinessState, res.ReadinessDetail, res.ReadinessIssues = probeServiceReadiness(effectiveListen, scheme == "https")
		} else {
			activeOut, _ := runSystemctl(scope, "is-active", unitName)
			if strings.TrimSpace(activeOut) != "active" {
				return nil, fmt.Errorf("%s failed to stay active (state=%s); inspect logs with `%s`", unitName, strings.TrimSpace(activeOut), journalctlHint(scope, unitName))
			}
			res.Notes = append(res.Notes, fmt.Sprintf("%s is active, but health probe on %s did not answer within %s; check `%s`", unitName, effectiveListen, serviceHealthTimeout, journalctlHint(scope, unitName)))
		}
	}

	return res, nil
}

func runSystemctl(scope string, args ...string) (string, error) {
	if scope == "user" {
		args = append([]string{"--user"}, args...)
	}
	return serviceRunCmd("systemctl", args...)
}

func journalctlHint(scope, unitName string) string {
	if scope == "user" {
		return fmt.Sprintf("journalctl --user -u %s -n 50 --no-pager", unitName)
	}
	return fmt.Sprintf("sudo journalctl -u %s -n 50 --no-pager", unitName)
}

func probeClientAndBaseURL(listenAddr string, useTLS bool) (*http.Client, string) {
	listenAddr = strings.TrimSpace(listenAddr)
	if strings.HasPrefix(listenAddr, "unix://") {
		sockPath := strings.TrimPrefix(listenAddr, "unix://")
		tr := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sockPath)
			},
		}
		return &http.Client{Transport: tr, Timeout: 1500 * time.Millisecond}, "http://unix"
	}

	addr := strings.TrimPrefix(listenAddr, "tcp://")
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		host = "127.0.0.1"
		port = "18080"
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	scheme := "http"
	tr := &http.Transport{}
	if useTLS {
		scheme = "https"
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // loopback local health probe only
	}
	return &http.Client{Transport: tr, Timeout: 1500 * time.Millisecond}, fmt.Sprintf("%s://%s", scheme, net.JoinHostPort(host, port))
}

func healthProbeClientAndURL(listenAddr string, useTLS bool) (*http.Client, string) {
	client, base := probeClientAndBaseURL(listenAddr, useTLS)
	return client, base + "/api/v1/health"
}

func waitForServiceHealth(listenAddr string, useTLS bool, timeout time.Duration) bool {
	if timeout <= 0 {
		return false
	}
	client, url := healthProbeClientAndURL(listenAddr, useTLS)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := client.Get(url)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return true
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return false
}

type readyProbeReport struct {
	OK     bool `json:"ok"`
	Checks []struct {
		Name     string `json:"name"`
		OK       bool   `json:"ok"`
		Severity string `json:"severity"`
		Detail   string `json:"detail"`
	} `json:"checks"`
}

func probeServiceReadiness(listenAddr string, useTLS bool) (ready bool, state, detail string, issues []string) {
	client, base := probeClientAndBaseURL(listenAddr, useTLS)
	resp, err := client.Get(base + "/api/v1/ready")
	if err != nil {
		return false, "unknown", fmt.Sprintf("could not query /api/v1/ready: %v", err), nil
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var rep readyProbeReport
	parsed := json.Unmarshal(body, &rep) == nil

	if !parsed {
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return true, "ready", "ready (/api/v1/ready OK)", nil
		}
		return false, "unready", fmt.Sprintf("unready (/api/v1/ready returned HTTP %d)", resp.StatusCode), nil
	}

	var criticals, warnings []string
	bootstrapping := false
	for _, c := range rep.Checks {
		if c.OK {
			continue
		}
		entry := c.Name
		if strings.TrimSpace(c.Detail) != "" {
			entry = fmt.Sprintf("%s: %s", c.Name, strings.TrimSpace(c.Detail))
		}
		issues = append(issues, entry)
		lowerName := strings.ToLower(c.Name)
		lowerDetail := strings.ToLower(c.Detail)
		if (strings.Contains(lowerName, "bootstrap") || strings.Contains(lowerName, "setup")) &&
			(strings.Contains(lowerDetail, "running") || strings.Contains(lowerDetail, "progress") || strings.Contains(lowerDetail, "bootstrap") || strings.Contains(lowerDetail, "download") || strings.Contains(lowerDetail, "build")) {
			bootstrapping = true
		}
		if strings.EqualFold(c.Severity, "critical") {
			criticals = append(criticals, entry)
		} else if strings.EqualFold(c.Severity, "warning") {
			warnings = append(warnings, entry)
		}
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 && rep.OK {
		if len(warnings) > 0 {
			return true, "degraded", fmt.Sprintf("ready with %d warning(s): %s", len(warnings), strings.Join(warnings, "; ")), issues
		}
		return true, "ready", "ready (/api/v1/ready OK)", nil
	}
	if bootstrapping {
		return false, "bootstrapping", "still bootstrapping base images (run `compute setup status --wait`)", issues
	}
	if len(criticals) > 0 {
		return false, "unready", fmt.Sprintf("not ready (%d critical): %s", len(criticals), strings.Join(criticals, "; ")), issues
	}
	if len(issues) > 0 {
		return false, "unready", fmt.Sprintf("not ready: %s", strings.Join(issues, "; ")), issues
	}
	return false, "unready", fmt.Sprintf("not ready (/api/v1/ready HTTP %d)", resp.StatusCode), nil
}

func printServiceInstallResult(w io.Writer, res *serviceInstallResult, dryRun bool) {
	if dryRun {
		fmt.Fprintln(w, "Compute Systemd Service Install (dry-run — no files written):")
	} else {
		fmt.Fprintln(w, "Compute Systemd Service Configured:")
	}
	fmt.Fprintf(w, "  Scope:        %s\n", res.Scope)
	fmt.Fprintf(w, "  Unit:         %s (%s)\n", res.UnitName, res.UnitPath)
	fmt.Fprintf(w, "  Binary:       %s", res.BinaryPath)
	if res.CopiedBinary {
		fmt.Fprint(w, " (installed)")
	}
	fmt.Fprintln(w)
	fmt.Fprintf(w, "  Config:       %s\n", res.ConfigPath)
	fmt.Fprintf(w, "  Env File:     %s\n", res.EnvFilePath)
	fmt.Fprintf(w, "  Data Dir:     %s\n", res.DataDir)
	fmt.Fprintf(w, "  Mode:         %s\n", res.Mode)
	fmt.Fprintf(w, "  Listen:       %s\n", res.ListenAddr)
	if res.PublicURL != "" {
		fmt.Fprintf(w, "  Public URL:   %s\n", res.PublicURL)
	}
	if len(res.BootSysctlFiles) > 0 {
		fmt.Fprintf(w, "  Boot Config:  %s\n", strings.Join(res.BootSysctlFiles, ", "))
	}
	if res.GeneratedPassword != "" {
		fmt.Fprintf(w, "\n  Generated Admin Password (saved to %s with mode 0600):\n", res.EnvFilePath)
		fmt.Fprintf(w, "    username: admin\n")
		fmt.Fprintf(w, "    password: %s\n", res.GeneratedPassword)
	}

	if dryRun {
		fmt.Fprintln(w, "\nRendered Unit File:")
		fmt.Fprintln(w, "-------------------------------------------------------------------")
		fmt.Fprint(w, res.UnitContent)
		fmt.Fprintln(w, "-------------------------------------------------------------------")
		return
	}

	if res.SystemdActive {
		fmt.Fprintln(w)
		if res.Enabled {
			fmt.Fprintf(w, "  Boot Startup: enabled (%s will start automatically on boot)\n", res.UnitName)
		} else {
			fmt.Fprintf(w, "  Boot Startup: disabled (--no-enable)\n")
		}
		if res.LingerEnabled {
			fmt.Fprintln(w, "  User Linger:  enabled (starts on boot without login)")
		}
		if res.Started {
			healthText := "active"
			if res.Healthy {
				healthText = "active & healthy (/api/v1/health OK)"
			}
			fmt.Fprintf(w, "  Service:      %s\n", healthText)
			if res.Healthy && res.ReadinessDetail != "" {
				fmt.Fprintf(w, "  Readiness:    %s\n", res.ReadinessDetail)
			}
		} else {
			fmt.Fprintln(w, "  Service:      not started (--no-start)")
		}
	}

	for _, note := range res.Notes {
		fmt.Fprintf(w, "\n  Note: %s\n", note)
	}

	fmt.Fprintln(w)
	fmt.Fprintln(w, "  Useful commands:")
	fmt.Fprintf(w, "    computed service status --name %s", res.Name)
	if res.Scope == "user" {
		fmt.Fprint(w, " --user-service")
	}
	fmt.Fprintln(w)
	fmt.Fprintf(w, "    computed service logs --name %s", res.Name)
	if res.Scope == "user" {
		fmt.Fprint(w, " --user-service")
	}
	fmt.Fprintln(w, " -f")
	fmt.Fprintln(w, "    compute setup status --wait")
	fmt.Fprintln(w, "    compute doctor")
}

type serviceUninstallOptions struct {
	Scope       string
	Name        string
	UnitDir     string
	PurgeSysctl bool
	DryRun      bool
}

type serviceUninstallResult struct {
	Scope        string   `json:"scope"`
	UnitName     string   `json:"unit_name"`
	UnitPath     string   `json:"unit_path"`
	RemovedFiles []string `json:"removed_files,omitempty"`
	Notes        []string `json:"notes,omitempty"`
}

func runServiceUninstall(args []string) {
	fs := flag.NewFlagSet("service uninstall", flag.ExitOnError)
	scope := fs.String("scope", "auto", "Install scope: auto, system, or user")
	userService := fs.Bool("user-service", false, "Shorthand for --scope user")
	name := fs.String("name", defaultServiceName, "Systemd service name (without .service suffix)")
	unitDir := fs.String("unit-dir", "", "Override systemd unit directory")
	purgeSysctl := fs.Bool("purge-sysctl", false, "Also remove /etc/modules-load.d/compute.conf and /etc/sysctl.d/99-compute.conf")
	dryRun := fs.Bool("dry-run", false, "Show actions without modifying files or calling systemctl")
	_ = fs.Parse(args)

	effScope := *scope
	if *userService {
		effScope = "user"
	}

	res, err := executeServiceUninstall(serviceUninstallOptions{
		Scope:       effScope,
		Name:        *name,
		UnitDir:     *unitDir,
		PurgeSysctl: *purgeSysctl,
		DryRun:      *dryRun,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	if *dryRun {
		fmt.Fprintf(os.Stdout, "Compute Systemd Service Uninstall (dry-run):\n  Would stop, disable, and remove %s (%s)\n", res.UnitName, res.UnitPath)
		return
	}
	fmt.Fprintf(os.Stdout, "Uninstalled %s (%s).\n", res.UnitName, res.Scope)
	for _, f := range res.RemovedFiles {
		fmt.Fprintf(os.Stdout, "  Removed: %s\n", f)
	}
	for _, n := range res.Notes {
		fmt.Fprintf(os.Stdout, "  Note: %s\n", n)
	}
	fmt.Fprintln(os.Stdout, "  Data and configuration files were preserved.")
}

func executeServiceUninstall(opts serviceUninstallOptions) (*serviceUninstallResult, error) {
	scope, err := normalizeServiceScope(opts.Scope)
	if err != nil {
		return nil, err
	}
	if scope == "system" && serviceGeteuidFunc() != 0 && !opts.DryRun {
		return nil, fmt.Errorf("uninstalling a system-wide systemd service requires root privileges; re-run with `sudo computed service uninstall` or use `--scope user`")
	}
	serviceName, err := normalizeServiceName(opts.Name)
	if err != nil {
		return nil, err
	}
	unitName := serviceName + ".service"

	defUnitDir, _, _, _, err := defaultServicePaths(scope)
	if err != nil {
		return nil, err
	}
	unitDir := strings.TrimSpace(opts.UnitDir)
	if unitDir == "" {
		unitDir = defUnitDir
	}
	unitPath := filepath.Join(unitDir, unitName)

	res := &serviceUninstallResult{
		Scope:    scope,
		UnitName: unitName,
		UnitPath: unitPath,
	}
	if opts.DryRun {
		return res, nil
	}

	systemdActive := serviceSystemdActive(scope)
	if systemdActive {
		_, _ = runSystemctl(scope, "stop", unitName)
		_, _ = runSystemctl(scope, "disable", unitName)
	}

	if err := os.Remove(unitPath); err == nil {
		res.RemovedFiles = append(res.RemovedFiles, unitPath)
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("remove unit file %s: %w", unitPath, err)
	} else {
		res.Notes = append(res.Notes, fmt.Sprintf("unit file %s was not present", unitPath))
	}

	if scope == "system" && opts.PurgeSysctl {
		for _, p := range []string{serviceModulesLoadPath, serviceSysctlPath} {
			if p == "" {
				continue
			}
			if err := os.Remove(p); err == nil {
				res.RemovedFiles = append(res.RemovedFiles, p)
			}
		}
	}

	if systemdActive {
		if out, err := runSystemctl(scope, "daemon-reload"); err != nil {
			res.Notes = append(res.Notes, fmt.Sprintf("systemctl daemon-reload warning: %v (%s)", err, out))
		}
		_, _ = runSystemctl(scope, "reset-failed", unitName)
	}

	return res, nil
}

type serviceStatusReport struct {
	Scope           string   `json:"scope"`
	UnitName        string   `json:"unit_name"`
	UnitPath        string   `json:"unit_path"`
	Installed       bool     `json:"installed"`
	SystemdActive   bool     `json:"systemd_active"`
	EnabledState    string   `json:"enabled_state"`
	ActiveState     string   `json:"active_state"`
	SubState        string   `json:"sub_state,omitempty"`
	MainPID         string   `json:"main_pid,omitempty"`
	ConfigPath      string   `json:"config_path,omitempty"`
	ListenAddr      string   `json:"listen_addr,omitempty"`
	Healthy         bool     `json:"healthy"`
	Ready           bool     `json:"ready"`
	ReadinessState  string   `json:"readiness_state,omitempty"`
	ReadinessDetail string   `json:"readiness_detail,omitempty"`
	ReadinessIssues []string `json:"readiness_issues,omitempty"`
}

func runServiceStatus(args []string) {
	fs := flag.NewFlagSet("service status", flag.ExitOnError)
	scope := fs.String("scope", "auto", "Install scope: auto, system, or user")
	userService := fs.Bool("user-service", false, "Shorthand for --scope user")
	name := fs.String("name", defaultServiceName, "Systemd service name (without .service suffix)")
	unitDir := fs.String("unit-dir", "", "Override systemd unit directory")
	configPath := fs.String("config", "", "Path to daemon.json for health probe")
	jsonOut := fs.Bool("json", false, "Output status as JSON")
	_ = fs.Parse(args)

	effScope := *scope
	if *userService {
		effScope = "user"
	}

	report, err := queryServiceStatus(effScope, *name, *unitDir, *configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
	} else {
		printServiceStatusReport(os.Stdout, report)
	}
	if !report.Installed || report.ActiveState != "active" {
		os.Exit(1)
	}
}

func queryServiceStatus(scopeFlag, nameFlag, unitDirFlag, configPathFlag string) (*serviceStatusReport, error) {
	scope, err := normalizeServiceScope(scopeFlag)
	if err != nil {
		return nil, err
	}
	// When scope was "auto" and the user isn't root, check if a system unit is installed
	// while no user unit exists so `computed service status` works cleanly without sudo.
	if strings.TrimSpace(scopeFlag) == "" || strings.EqualFold(strings.TrimSpace(scopeFlag), "auto") {
		serviceNameCheck, nErr := normalizeServiceName(nameFlag)
		if nErr == nil && scope == "user" && strings.TrimSpace(unitDirFlag) == "" {
			userUnitDir, _, _, _, dErr := defaultServicePaths("user")
			userUnitPath := ""
			if dErr == nil {
				userUnitPath = filepath.Join(userUnitDir, serviceNameCheck+".service")
			}
			sysUnitPath := filepath.Join(defaultSystemUnitDir, serviceNameCheck+".service")
			if _, uStatErr := os.Stat(userUnitPath); os.IsNotExist(uStatErr) {
				if _, sStatErr := os.Stat(sysUnitPath); sStatErr == nil {
					scope = "system"
				}
			}
		}
	}

	serviceName, err := normalizeServiceName(nameFlag)
	if err != nil {
		return nil, err
	}
	unitName := serviceName + ".service"

	defUnitDir, _, defCfgPath, _, err := defaultServicePaths(scope)
	if err != nil {
		return nil, err
	}
	unitDir := strings.TrimSpace(unitDirFlag)
	if unitDir == "" {
		unitDir = defUnitDir
	}
	unitPath := filepath.Join(unitDir, unitName)

	cfgPath := strings.TrimSpace(configPathFlag)
	if cfgPath == "" {
		cfgPath = defCfgPath
	}

	_, statErr := os.Stat(unitPath)
	report := &serviceStatusReport{
		Scope:         scope,
		UnitName:      unitName,
		UnitPath:      unitPath,
		Installed:     statErr == nil,
		SystemdActive: serviceSystemdActive(scope),
		EnabledState:  "unknown",
		ActiveState:   "unknown",
		ConfigPath:    cfgPath,
	}

	if report.SystemdActive {
		if out, _ := runSystemctl(scope, "is-enabled", unitName); out != "" {
			report.EnabledState = strings.Split(out, "\n")[0]
		}
		if out, _ := runSystemctl(scope, "show", unitName, "--property=ActiveState,SubState,MainPID"); out != "" {
			for _, line := range strings.Split(out, "\n") {
				k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
				if !ok {
					continue
				}
				switch k {
				case "ActiveState":
					report.ActiveState = v
				case "SubState":
					report.SubState = v
				case "MainPID":
					if v != "" && v != "0" {
						report.MainPID = v
					}
				}
			}
		}
	}

	listenAddr := "127.0.0.1:18080"
	useTLS := false
	if loaded, loadErr := config.LoadConfigFile(cfgPath); loadErr == nil {
		if strings.TrimSpace(loaded.Server.ListenAddr) != "" {
			listenAddr = strings.TrimSpace(loaded.Server.ListenAddr)
		}
		useTLS = loaded.Server.TLSCertFile != ""
	}
	report.ListenAddr = listenAddr
	if report.ActiveState == "active" {
		report.Healthy = waitForServiceHealth(listenAddr, useTLS, 1500*time.Millisecond)
		if report.Healthy {
			report.Ready, report.ReadinessState, report.ReadinessDetail, report.ReadinessIssues = probeServiceReadiness(listenAddr, useTLS)
		}
	}
	return report, nil
}

func printServiceStatusReport(w io.Writer, r *serviceStatusReport) {
	fmt.Fprintf(w, "Unit:          %s (%s)\n", r.UnitName, r.Scope)
	fmt.Fprintf(w, "Unit File:     %s", r.UnitPath)
	if r.Installed {
		fmt.Fprintln(w, " (installed)")
	} else {
		fmt.Fprintln(w, " (not installed)")
	}
	fmt.Fprintf(w, "Boot Startup:  %s\n", r.EnabledState)
	if r.SubState != "" {
		fmt.Fprintf(w, "Active State:  %s (%s)\n", r.ActiveState, r.SubState)
	} else {
		fmt.Fprintf(w, "Active State:  %s\n", r.ActiveState)
	}
	if r.MainPID != "" {
		fmt.Fprintf(w, "Main PID:      %s\n", r.MainPID)
	}
	if r.ListenAddr != "" {
		fmt.Fprintf(w, "Listen:        %s\n", r.ListenAddr)
	}
	if r.ActiveState == "active" {
		if r.Healthy {
			fmt.Fprintln(w, "Health Probe:  OK (/api/v1/health)")
			if r.ReadinessDetail != "" {
				fmt.Fprintf(w, "Readiness:     %s\n", r.ReadinessDetail)
			}
		} else {
			fmt.Fprintln(w, "Health Probe:  UNREACHABLE (/api/v1/health)")
		}
	}
}

func runServiceControl(action string, args []string) {
	fs := flag.NewFlagSet("service "+action, flag.ExitOnError)
	scope := fs.String("scope", "auto", "Install scope: auto, system, or user")
	userService := fs.Bool("user-service", false, "Shorthand for --scope user")
	name := fs.String("name", defaultServiceName, "Systemd service name (without .service suffix)")
	_ = fs.Parse(args)

	effScope := *scope
	if *userService {
		effScope = "user"
	}
	normScope, err := normalizeServiceScope(effScope)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	if normScope == "system" && serviceGeteuidFunc() != 0 {
		fmt.Fprintf(os.Stderr, "Error: `computed service %s` for the system service requires root privileges (use `sudo computed service %s` or `--user-service`)\n", action, action)
		os.Exit(1)
	}
	serviceName, err := normalizeServiceName(*name)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	unitName := serviceName + ".service"
	if !serviceSystemdActive(normScope) {
		fmt.Fprintf(os.Stderr, "Error: systemd (%s) is not active on this host\n", normScope)
		os.Exit(1)
	}
	if out, err := runSystemctl(normScope, action, unitName); err != nil {
		fmt.Fprintf(os.Stderr, "Error: systemctl %s %s failed: %v\n%s\n", action, unitName, err, out)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stdout, "Service %s: %s succeeded (%s)\n", unitName, action, normScope)
}

func runServiceLogs(args []string) {
	fs := flag.NewFlagSet("service logs", flag.ExitOnError)
	scope := fs.String("scope", "auto", "Install scope: auto, system, or user")
	userService := fs.Bool("user-service", false, "Shorthand for --scope user")
	name := fs.String("name", defaultServiceName, "Systemd service name (without .service suffix)")
	lines := fs.Int("lines", 50, "Number of recent log lines to show")
	fs.IntVar(lines, "n", 50, "Number of recent log lines to show")
	follow := fs.Bool("follow", false, "Stream logs continuously")
	fs.BoolVar(follow, "f", false, "Stream logs continuously")
	_ = fs.Parse(args)

	effScope := *scope
	if *userService {
		effScope = "user"
	}
	normScope, err := normalizeServiceScope(effScope)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	serviceName, err := normalizeServiceName(*name)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	if (strings.TrimSpace(effScope) == "" || strings.EqualFold(strings.TrimSpace(effScope), "auto")) && normScope == "user" {
		userUnitDir, _, _, _, dErr := defaultServicePaths("user")
		userUnitPath := ""
		if dErr == nil {
			userUnitPath = filepath.Join(userUnitDir, serviceName+".service")
		}
		sysUnitPath := filepath.Join(defaultSystemUnitDir, serviceName+".service")
		if _, uStatErr := os.Stat(userUnitPath); os.IsNotExist(uStatErr) {
			if _, sStatErr := os.Stat(sysUnitPath); sStatErr == nil {
				normScope = "system"
			}
		}
	}

	jArgs := []string{"-u", serviceName + ".service", "-n", fmt.Sprintf("%d", *lines), "--no-pager"}
	if normScope == "user" {
		jArgs = append([]string{"--user"}, jArgs...)
	}
	if *follow {
		jArgs = append(jArgs, "-f")
	}
	cmd := exec.Command("journalctl", jArgs...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "Error running journalctl: %v\n", err)
		os.Exit(1)
	}
}
