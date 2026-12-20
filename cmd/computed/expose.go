package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Rashid2G/compute/internal/config"
)

type exposeOptions struct {
	Listen        string
	PublicURL     string
	ConfigPath    string
	EnvFilePath   string
	AdminPassword string
	Restart       bool
	DryRun        bool
}

type exposeResult struct {
	ConfigPath        string
	EnvFilePath       string
	ListenAddr        string
	PublicURL         string
	CandidateURLs     []string
	GeneratedPassword string
	PasswordSource    string
	Restarted         bool
	RestartNote       string
}

func runExpose(args []string) {
	fs := flag.NewFlagSet("expose", flag.ExitOnError)
	listen := fs.String("listen", "", "Listen address (default 0.0.0.0:<current-port>, e.g. 0.0.0.0:18080)")
	publicURL := fs.String("public-url", "", "Externally reachable control-plane URL (auto-detected from Tailscale/LAN IP if omitted)")
	configPath := fs.String("config", "", "Path to daemon.json (auto-detected if omitted)")
	envFile := fs.String("env-file", "", "Path to compute.env for credentials (defaults to <config-dir>/compute.env)")
	adminPassword := fs.String("admin-password", "", "Set admin password (auto-generates a strong random password if currently default 'admin')")
	restart := fs.Bool("restart", false, "Restart computed.service via systemd after updating configuration")
	dryRun := fs.Bool("dry-run", false, "Print planned changes without writing files or restarting services")
	_ = fs.Parse(args)

	res, err := executeExpose(exposeOptions{
		Listen:        *listen,
		PublicURL:     *publicURL,
		ConfigPath:    *configPath,
		EnvFilePath:   *envFile,
		AdminPassword: *adminPassword,
		Restart:       *restart,
		DryRun:        *dryRun,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	printExposeResult(os.Stdout, res, *dryRun)
}

func generateExposePassword() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate admin password: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func defaultExposeConfigPath() string {
	if os.Geteuid() == 0 {
		return "/etc/compute/daemon.json"
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".compute", "daemon.json")
	}
	return "/etc/compute/daemon.json"
}

func parseEnvFileKV(path string) (map[string]string, []string, error) {
	kv := make(map[string]string)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return kv, nil, nil
		}
		return nil, nil, err
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if k, v, ok := strings.Cut(trimmed, "="); ok {
			k = strings.TrimSpace(k)
			v = strings.Trim(strings.TrimSpace(v), `"'`)
			if k != "" {
				kv[k] = v
			}
		}
	}
	return kv, lines, nil
}

func upsertEnvLines(lines []string, updates map[string]string) string {
	applied := make(map[string]bool, len(updates))
	out := make([]string, 0, len(lines)+len(updates))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			if k, _, ok := strings.Cut(trimmed, "="); ok {
				k = strings.TrimSpace(k)
				if newVal, found := updates[k]; found {
					out = append(out, k+"="+newVal)
					applied[k] = true
					continue
				}
			}
		}
		out = append(out, line)
	}
	// Deterministic order for newly added keys.
	for _, k := range []string{"COMPUTE_ADMIN_PASSWORD", "COMPUTE_LISTEN", "COMPUTE_PUBLIC_URL"} {
		if newVal, found := updates[k]; found && !applied[k] {
			out = append(out, k+"="+newVal)
			applied[k] = true
		}
	}
	return strings.Join(out, "\n") + "\n"
}

func executeExpose(opts exposeOptions) (*exposeResult, error) {
	cfgPath := strings.TrimSpace(opts.ConfigPath)
	if cfgPath == "" {
		if _, loaded, err := config.ResolveConfig(""); err == nil && loaded != "" {
			cfgPath = loaded
		} else {
			cfgPath = defaultExposeConfigPath()
		}
	}

	envPath := strings.TrimSpace(opts.EnvFilePath)
	if envPath == "" {
		envPath = filepath.Join(filepath.Dir(cfgPath), "compute.env")
	}

	// Load existing daemon.json if present; otherwise start from default config.
	var cfg config.GlobalConfig
	configExists := false
	if _, err := os.Stat(cfgPath); err == nil {
		configExists = true
		loadedCfg, _, err := config.ResolveConfig(cfgPath)
		if err != nil {
			return nil, fmt.Errorf("load %s: %w", cfgPath, err)
		}
		cfg = loadedCfg
	} else {
		cfg = config.DefaultConfig()
		cfg.Server.AuthEnabled = true
	}

	// Determine target port & listen address.
	port := "18080"
	if addr := strings.TrimSpace(cfg.Server.ListenAddr); addr != "" && !strings.HasPrefix(addr, "unix://") {
		if _, p, err := net.SplitHostPort(strings.TrimPrefix(addr, "tcp://")); err == nil && p != "" {
			port = p
		}
	}
	targetListen := strings.TrimSpace(opts.Listen)
	if targetListen == "" {
		targetListen = net.JoinHostPort("0.0.0.0", port)
	} else if !strings.Contains(targetListen, ":") && !strings.HasPrefix(targetListen, "unix://") {
		targetListen = net.JoinHostPort(targetListen, port)
	}
	if _, p, err := net.SplitHostPort(strings.TrimPrefix(targetListen, "tcp://")); err == nil && p != "" {
		port = p
	}

	scheme := "http"
	if cfg.Server.TLSCertFile != "" {
		scheme = "https"
	}

	detectedIPs := hostReachableIPsFunc()
	candidates := make([]string, 0, len(detectedIPs))
	for _, ip := range detectedIPs {
		candidates = append(candidates, fmt.Sprintf("%s://%s", scheme, net.JoinHostPort(ip, port)))
	}

	targetPublicURL := strings.TrimRight(strings.TrimSpace(opts.PublicURL), "/")
	if targetPublicURL != "" && !strings.Contains(targetPublicURL, "://") {
		targetPublicURL = scheme + "://" + targetPublicURL
	}
	if targetPublicURL == "" {
		if existing := strings.TrimRight(cfg.Server.NormalizedPublicURL(), "/"); existing != "" && !isLoopbackURL(existing) {
			targetPublicURL = existing
		} else if len(candidates) > 0 {
			targetPublicURL = candidates[0]
		}
	}

	// Check existing credentials in compute.env.
	envKV, envLines, err := parseEnvFileKV(envPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", envPath, err)
	}

	envUpdates := make(map[string]string)
	var generatedPW string
	passwordSource := "existing"

	if !isLoopbackListen(targetListen) && cfg.Server.AuthEnabled {
		explicitPW := strings.TrimSpace(opts.AdminPassword)
		existingPW := strings.TrimSpace(envKV["COMPUTE_ADMIN_PASSWORD"])
		existingSecret := strings.TrimSpace(envKV["COMPUTE_ADMIN_SECRET"])

		switch {
		case explicitPW != "":
			if explicitPW == "admin" {
				return nil, fmt.Errorf("refusing to expose on %s with default password \"admin\"; choose a stronger password or omit --admin-password to auto-generate one", targetListen)
			}
			envUpdates["COMPUTE_ADMIN_PASSWORD"] = explicitPW
			passwordSource = "flag"
		case existingPW != "" && existingPW != "admin":
			passwordSource = "env-file"
		case existingSecret != "":
			passwordSource = "admin-secret"
		default:
			pw, err := generateExposePassword()
			if err != nil {
				return nil, err
			}
			generatedPW = pw
			envUpdates["COMPUTE_ADMIN_PASSWORD"] = pw
			passwordSource = "generated"
		}
	} else if explicitPW := strings.TrimSpace(opts.AdminPassword); explicitPW != "" {
		envUpdates["COMPUTE_ADMIN_PASSWORD"] = explicitPW
		passwordSource = "flag"
	}

	// Keep compute.env consistent if it already explicitly sets listen/public URL.
	if _, hasListen := envKV["COMPUTE_LISTEN"]; hasListen {
		envUpdates["COMPUTE_LISTEN"] = targetListen
	}
	if _, hasPub := envKV["COMPUTE_PUBLIC_URL"]; hasPub && targetPublicURL != "" {
		envUpdates["COMPUTE_PUBLIC_URL"] = targetPublicURL
	}

	res := &exposeResult{
		ConfigPath:        cfgPath,
		EnvFilePath:       envPath,
		ListenAddr:        targetListen,
		PublicURL:         targetPublicURL,
		CandidateURLs:     candidates,
		GeneratedPassword: generatedPW,
		PasswordSource:    passwordSource,
	}

	if opts.DryRun {
		return res, nil
	}

	// Update daemon.json preserving existing keys.
	rawMap := make(map[string]any)
	if data, err := os.ReadFile(cfgPath); err == nil && len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, &rawMap); err != nil {
			return nil, fmt.Errorf("parse %s: %w", cfgPath, err)
		}
	}
	serverMap, ok := rawMap["server"].(map[string]any)
	if !ok || serverMap == nil {
		serverMap = make(map[string]any)
	}
	serverMap["listen"] = targetListen
	if !configExists {
		serverMap["auth_enabled"] = true
	}
	if targetPublicURL != "" {
		serverMap["public_url"] = targetPublicURL
	}
	rawMap["server"] = serverMap

	if err := os.MkdirAll(filepath.Dir(cfgPath), 0755); err != nil {
		return nil, fmt.Errorf("create config directory: %w", err)
	}
	encoded, err := json.MarshalIndent(rawMap, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal config: %w", err)
	}
	encoded = append(encoded, '\n')
	if err := os.WriteFile(cfgPath, encoded, 0644); err != nil {
		return nil, fmt.Errorf("write %s: %w", cfgPath, err)
	}

	if len(envUpdates) > 0 {
		if err := os.MkdirAll(filepath.Dir(envPath), 0755); err != nil {
			return nil, fmt.Errorf("create env directory: %w", err)
		}
		if len(envLines) == 0 {
			envLines = []string{"# Compute daemon environment overrides (managed by computed expose)"}
		}
		content := upsertEnvLines(envLines, envUpdates)
		if err := os.WriteFile(envPath, []byte(content), 0600); err != nil {
			return nil, fmt.Errorf("write %s: %w", envPath, err)
		}
	}

	if opts.Restart {
		if _, err := os.Stat("/run/systemd/system"); err == nil {
			if _, lookErr := exec.LookPath("systemctl"); lookErr == nil {
				cmd := exec.Command("systemctl", "restart", "computed.service")
				if out, err := cmd.CombinedOutput(); err != nil {
					res.RestartNote = fmt.Sprintf("could not restart computed.service (%v): %s", err, strings.TrimSpace(string(out)))
				} else {
					res.Restarted = true
				}
			} else {
				res.RestartNote = "systemctl not found; restart computed manually to apply changes"
			}
		} else {
			res.RestartNote = "systemd not active; restart computed manually to apply changes"
		}
	}

	return res, nil
}

func printExposeResult(w io.Writer, res *exposeResult, dryRun bool) {
	if dryRun {
		fmt.Fprintln(w, "Compute Expose (dry-run — no files written):")
	} else {
		fmt.Fprintln(w, "Compute Control Plane Exposed:")
	}
	fmt.Fprintf(w, "  Listen:       %s\n", res.ListenAddr)
	if res.PublicURL != "" {
		fmt.Fprintf(w, "  Public URL:   %s\n", res.PublicURL)
	} else {
		fmt.Fprintln(w, "  Public URL:   (not auto-detected; pass --public-url http://<host-ip>:18080)")
	}
	if len(res.CandidateURLs) > 1 {
		fmt.Fprintf(w, "  Other IPs:    %s\n", strings.Join(res.CandidateURLs[1:], ", "))
	}
	fmt.Fprintf(w, "  Config File:  %s\n", res.ConfigPath)
	fmt.Fprintf(w, "  Env File:     %s\n", res.EnvFilePath)
	if res.GeneratedPassword != "" {
		fmt.Fprintf(w, "\n  Generated Admin Password (saved to %s with mode 0600):\n", res.EnvFilePath)
		fmt.Fprintf(w, "    username: admin\n")
		fmt.Fprintf(w, "    password: %s\n", res.GeneratedPassword)
	}
	if !dryRun {
		if res.Restarted {
			fmt.Fprintln(w, "\n  Restarted computed.service successfully.")
		} else if res.RestartNote != "" {
			fmt.Fprintf(w, "\n  Note: %s\n", res.RestartNote)
		} else {
			fmt.Fprintln(w, "\n  Apply changes by restarting computed (e.g. `sudo systemctl restart computed`).")
		}
		fmt.Fprintln(w, "\n  Next step — invite a remote worker node:")
		fmt.Fprintln(w, "    compute node invite --wait")
	}
}
