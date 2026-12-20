package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setupServiceTestHooks(t *testing.T, euid int, homeDir string) *[][]string {
	t.Helper()
	origEuid := serviceGeteuidFunc
	origHome := serviceUserHomeDirFunc
	origExe := serviceExecutableFunc
	origLook := serviceLookPathFunc
	origActive := serviceSystemdActive
	origRun := serviceRunCmd
	origMods := serviceModulesLoadPath
	origSysctl := serviceSysctlPath
	origTimeout := serviceHealthTimeout
	origIPs := hostReachableIPsFunc

	var calls [][]string
	serviceGeteuidFunc = func() int { return euid }
	serviceUserHomeDirFunc = func() (string, error) { return homeDir, nil }
	serviceLookPathFunc = func(file string) (string, error) { return "/usr/bin/" + file, nil }
	serviceSystemdActive = func(scope string) bool { return true }
	serviceRunCmd = func(name string, args ...string) (string, error) {
		call := append([]string{name}, args...)
		calls = append(calls, call)
		if len(args) >= 1 && args[0] == "is-active" {
			return "active", nil
		}
		if len(args) >= 2 && args[0] == "--user" && args[1] == "is-active" {
			return "active", nil
		}
		return "", nil
	}
	serviceModulesLoadPath = filepath.Join(t.TempDir(), "modules-load.d", "compute.conf")
	serviceSysctlPath = filepath.Join(t.TempDir(), "sysctl.d", "99-compute.conf")
	serviceHealthTimeout = 100 * time.Millisecond
	hostReachableIPsFunc = func() []string { return []string{"100.64.20.9", "192.168.1.10"} }

	t.Cleanup(func() {
		serviceGeteuidFunc = origEuid
		serviceUserHomeDirFunc = origHome
		serviceExecutableFunc = origExe
		serviceLookPathFunc = origLook
		serviceSystemdActive = origActive
		serviceRunCmd = origRun
		serviceModulesLoadPath = origMods
		serviceSysctlPath = origSysctl
		serviceHealthTimeout = origTimeout
		hostReachableIPsFunc = origIPs
	})
	return &calls
}

func makeFakeComputedBinary(t *testing.T, dir string) string {
	t.Helper()
	bin := filepath.Join(dir, "computed")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho fake\n"), 0755); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}
	return bin
}

func TestExecuteServiceInstall_SystemScopeAndBootPersistence(t *testing.T) {
	tmp := t.TempDir()
	calls := setupServiceTestHooks(t, 0, tmp)

	// Start a mock health + readiness server so waitForServiceHealth and probeServiceReadiness succeed.
	healthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/api/v1/ready":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true,"checks":[{"name":"kvm","ok":true,"severity":"critical","detail":"/dev/kvm accessible"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer healthSrv.Close()
	listenAddr := strings.TrimPrefix(healthSrv.URL, "http://")

	srcDir := filepath.Join(tmp, "build")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatal(err)
	}
	srcBin := makeFakeComputedBinary(t, srcDir)
	serviceExecutableFunc = func() (string, error) { return srcBin, nil }

	unitDir := filepath.Join(tmp, "systemd")
	dataDir := filepath.Join(tmp, "var-lib-compute")
	cfgPath := filepath.Join(tmp, "etc-compute", "daemon.json")
	envPath := filepath.Join(tmp, "etc-compute", "compute.env")

	res, err := executeServiceInstall(serviceInstallOptions{
		Scope:          "system",
		Name:           "computed",
		BinaryPath:     srcBin,
		ConfigPath:     cfgPath,
		EnvFilePath:    envPath,
		DataDir:        dataDir,
		UnitDir:        unitDir,
		Mode:           "all-in-one",
		ListenAddr:     listenAddr,
		ListenExplicit: true,
	})
	if err != nil {
		t.Fatalf("executeServiceInstall: %v", err)
	}

	if res.Scope != "system" || res.UnitName != "computed.service" {
		t.Fatalf("unexpected scope/unit: %+v", res)
	}
	if !res.Enabled || !res.Started || !res.Healthy || !res.Ready || res.ReadinessState != "ready" {
		t.Fatalf("expected enabled=true started=true healthy=true ready=true state=ready, got enabled=%v started=%v healthy=%v ready=%v state=%q",
			res.Enabled, res.Started, res.Healthy, res.Ready, res.ReadinessState)
	}

	// Verify unit file contents.
	unitBytes, err := os.ReadFile(res.UnitPath)
	if err != nil {
		t.Fatalf("read unit file: %v", err)
	}
	unit := string(unitBytes)
	for _, want := range []string{
		"After=network-online.target",
		"Wants=network-online.target",
		"User=root",
		"WorkingDirectory=" + dataDir,
		"Environment=COMPUTE_DATA_DIR=" + dataDir,
		"# Safe loopback quickstart default; " + envPath + " overrides this.",
		"Environment=COMPUTE_ADMIN_PASSWORD=admin",
		"EnvironmentFile=-" + envPath,
		"ExecStart=" + srcBin + " --config " + cfgPath,
		"KillMode=process",
		"Restart=always",
		"WantedBy=multi-user.target",
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("unit file missing %q:\n%s", want, unit)
		}
	}

	// Verify boot persistence files were written.
	if len(res.BootSysctlFiles) != 2 {
		t.Fatalf("expected 2 boot sysctl/modules files, got %v", res.BootSysctlFiles)
	}
	modsBytes, err := os.ReadFile(serviceModulesLoadPath)
	if err != nil || !strings.Contains(string(modsBytes), "br_netfilter") {
		t.Fatalf("unexpected modules-load file: err=%v content=%q", err, string(modsBytes))
	}
	sysctlBytes, err := os.ReadFile(serviceSysctlPath)
	if err != nil || !strings.Contains(string(sysctlBytes), "net.ipv4.ip_forward = 1") {
		t.Fatalf("unexpected sysctl file: err=%v content=%q", err, string(sysctlBytes))
	}

	// Verify daemon.json was written with expected fields.
	cfgBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read daemon.json: %v", err)
	}
	var parsed map[string]map[string]any
	if err := json.Unmarshal(cfgBytes, &parsed); err != nil {
		t.Fatalf("unmarshal daemon.json: %v", err)
	}
	if parsed["server"]["listen"] != listenAddr {
		t.Fatalf("daemon.json listen = %v, want %s", parsed["server"]["listen"], listenAddr)
	}
	if parsed["server"]["db_path"] != filepath.Join(dataDir, "data", "state.db") {
		t.Fatalf("daemon.json db_path = %v", parsed["server"]["db_path"])
	}

	// Verify live modprobe + sysctl -p + systemctl sequence.
	wantCalls := []string{
		"modprobe tun",
		"modprobe bridge",
		"modprobe br_netfilter",
		"modprobe vhost_net",
		"modprobe vhost_vsock",
		"modprobe nf_nat",
		"sysctl -p " + serviceSysctlPath,
		"systemctl daemon-reload",
		"systemctl enable computed.service",
		"systemctl restart computed.service",
	}
	if len(*calls) != len(wantCalls) {
		t.Fatalf("command calls = %v, want %v", *calls, wantCalls)
	}
	for i, want := range wantCalls {
		got := strings.Join((*calls)[i], " ")
		if got != want {
			t.Fatalf("call[%d] = %q, want %q", i, got, want)
		}
	}

	// Verify uninstall with --purge-sysctl removes unit + boot persistence files.
	unRes, err := executeServiceUninstall(serviceUninstallOptions{
		Scope:       "system",
		Name:        "computed",
		UnitDir:     unitDir,
		PurgeSysctl: true,
	})
	if err != nil {
		t.Fatalf("executeServiceUninstall: %v", err)
	}
	if len(unRes.RemovedFiles) != 3 {
		t.Fatalf("expected 3 removed files, got %v", unRes.RemovedFiles)
	}
	if _, err := os.Stat(res.UnitPath); !os.IsNotExist(err) {
		t.Fatalf("expected unit file to be removed")
	}
}

func TestExecuteServiceInstall_ExposeGeneratesStrongPasswordAndPreservesConfig(t *testing.T) {
	tmp := t.TempDir()
	setupServiceTestHooks(t, 0, tmp)

	srcBin := makeFakeComputedBinary(t, tmp)
	unitDir := filepath.Join(tmp, "systemd")
	dataDir := filepath.Join(tmp, "data")
	cfgPath := filepath.Join(tmp, "etc", "daemon.json")
	envPath := filepath.Join(tmp, "etc", "compute.env")

	if err := os.MkdirAll(filepath.Dir(cfgPath), 0755); err != nil {
		t.Fatal(err)
	}
	existing := `{"server":{"listen":"127.0.0.1:19090","auth_enabled":true},"network":{"mode":"nat","bridge_name":"custombr0"}}`
	if err := os.WriteFile(cfgPath, []byte(existing), 0644); err != nil {
		t.Fatal(err)
	}

	res, err := executeServiceInstall(serviceInstallOptions{
		Scope:       "system",
		BinaryPath:  srcBin,
		ConfigPath:  cfgPath,
		EnvFilePath: envPath,
		DataDir:     dataDir,
		UnitDir:     unitDir,
		Expose:      true,
		NoStart:     true,
	})
	if err != nil {
		t.Fatalf("executeServiceInstall --expose: %v", err)
	}
	if res.ListenAddr != "0.0.0.0:19090" {
		t.Fatalf("expected port-preserving listen 0.0.0.0:19090, got %q", res.ListenAddr)
	}
	if res.PublicURL != "http://100.64.20.9:19090" {
		t.Fatalf("expected public_url http://100.64.20.9:19090, got %q", res.PublicURL)
	}
	if res.GeneratedPassword == "" || res.GeneratedPassword == "admin" {
		t.Fatalf("expected strong generated password, got %q", res.GeneratedPassword)
	}
	if !res.Enabled || res.Started {
		t.Fatalf("expected enabled=true started=false with --no-start, got enabled=%v started=%v", res.Enabled, res.Started)
	}

	// Verify compute.env mode 0600 and password.
	info, err := os.Stat(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("compute.env mode = %o, want 0600", info.Mode().Perm())
	}
	envData, _ := os.ReadFile(envPath)
	if !strings.Contains(string(envData), "COMPUTE_ADMIN_PASSWORD="+res.GeneratedPassword) {
		t.Fatalf("compute.env missing password: %s", string(envData))
	}

	// Verify hardened unit does NOT bake default admin password when --expose is set.
	unitBytes, err := os.ReadFile(res.UnitPath)
	if err != nil {
		t.Fatalf("read unit: %v", err)
	}
	if strings.Contains(string(unitBytes), "COMPUTE_ADMIN_PASSWORD=admin") {
		t.Fatalf("exposed unit must not bake COMPUTE_ADMIN_PASSWORD=admin:\n%s", string(unitBytes))
	}
	if !strings.Contains(string(unitBytes), "EnvironmentFile=-"+envPath) {
		t.Fatalf("exposed unit missing EnvironmentFile:\n%s", string(unitBytes))
	}

	// Verify custom bridge_name was preserved in daemon.json.
	cfgData, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(cfgData), `"custombr0"`) {
		t.Fatalf("daemon.json lost custom bridge_name: %s", string(cfgData))
	}

	// Re-running should preserve existing password and not regenerate it.
	res2, err := executeServiceInstall(serviceInstallOptions{
		Scope:       "system",
		BinaryPath:  srcBin,
		ConfigPath:  cfgPath,
		EnvFilePath: envPath,
		DataDir:     dataDir,
		UnitDir:     unitDir,
		Expose:      true,
		NoStart:     true,
	})
	if err != nil {
		t.Fatalf("re-run executeServiceInstall: %v", err)
	}
	if res2.GeneratedPassword != "" {
		t.Fatalf("expected existing strong password to be preserved, got newly generated %q", res2.GeneratedPassword)
	}
}

func TestExecuteServiceInstall_UserScopeAndLinger(t *testing.T) {
	tmp := t.TempDir()
	calls := setupServiceTestHooks(t, 1000, tmp)

	srcDir := filepath.Join(tmp, "src")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatal(err)
	}
	srcBin := makeFakeComputedBinary(t, srcDir)
	serviceExecutableFunc = func() (string, error) { return srcBin, nil }

	res, err := executeServiceInstall(serviceInstallOptions{
		Scope:   "user",
		Mode:    "master",
		NoStart: true,
	})
	if err != nil {
		t.Fatalf("executeServiceInstall user scope: %v", err)
	}
	if res.Scope != "user" {
		t.Fatalf("scope = %q, want user", res.Scope)
	}
	if !res.CopiedBinary {
		t.Fatalf("expected binary to be copied to ~/.local/bin/computed")
	}
	wantBin := filepath.Join(tmp, ".local", "bin", "computed")
	if res.BinaryPath != wantBin {
		t.Fatalf("BinaryPath = %q, want %q", res.BinaryPath, wantBin)
	}
	if _, err := os.Stat(wantBin); err != nil {
		t.Fatalf("copied binary missing: %v", err)
	}
	if !res.LingerEnabled {
		t.Fatalf("expected LingerEnabled=true")
	}

	unitBytes, err := os.ReadFile(res.UnitPath)
	if err != nil {
		t.Fatalf("read user unit: %v", err)
	}
	unit := string(unitBytes)
	if strings.Contains(unit, "User=") {
		t.Fatalf("user systemd unit must not contain User= directive:\n%s", unit)
	}
	if !strings.Contains(unit, "WantedBy=default.target") {
		t.Fatalf("user systemd unit missing WantedBy=default.target:\n%s", unit)
	}
	if !strings.Contains(unit, "Description=Compute Daemon (Control Plane)") {
		t.Fatalf("master unit missing control-plane description:\n%s", unit)
	}

	foundUserEnable := false
	foundLinger := false
	for _, c := range *calls {
		joined := strings.Join(c, " ")
		if joined == "systemctl --user enable computed.service" {
			foundUserEnable = true
		}
		if strings.HasPrefix(joined, "loginctl enable-linger ") {
			foundLinger = true
		}
	}
	if !foundUserEnable || !foundLinger {
		t.Fatalf("expected user enable and loginctl enable-linger calls, got: %v", *calls)
	}
}

func TestExecuteServiceInstall_ValidationAndDryRun(t *testing.T) {
	tmp := t.TempDir()
	setupServiceTestHooks(t, 1000, tmp)

	srcBin := makeFakeComputedBinary(t, tmp)

	// Non-root cannot install system service unless --dry-run.
	if _, err := executeServiceInstall(serviceInstallOptions{
		Scope:      "system",
		BinaryPath: srcBin,
	}); err == nil || !strings.Contains(err.Error(), "root privileges") {
		t.Fatalf("expected root privileges error, got %v", err)
	}

	// Reject default password "admin" on non-loopback address.
	if _, err := executeServiceInstall(serviceInstallOptions{
		Scope:         "user",
		BinaryPath:    srcBin,
		ListenAddr:    "0.0.0.0:18080",
		AdminPassword: "admin",
		DryRun:        true,
	}); err == nil || !strings.Contains(err.Error(), `default password "admin"`) {
		t.Fatalf("expected default password rejection, got %v", err)
	}

	// Reject invalid service names.
	for _, bad := range []string{"../evil", "foo/bar", "-bad", "has space"} {
		if _, err := normalizeServiceName(bad); err == nil {
			t.Fatalf("expected normalizeServiceName(%q) to fail", bad)
		}
	}

	// Dry-run does not touch disk.
	unitDir := filepath.Join(tmp, "dry-units")
	cfgPath := filepath.Join(tmp, "dry-etc", "daemon.json")
	res, err := executeServiceInstall(serviceInstallOptions{
		Scope:      "system",
		BinaryPath: srcBin,
		UnitDir:    unitDir,
		ConfigPath: cfgPath,
		DryRun:     true,
	})
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if _, err := os.Stat(res.UnitPath); !os.IsNotExist(err) {
		t.Fatalf("dry-run should not write unit file")
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("dry-run should not write daemon.json")
	}

	var out bytes.Buffer
	printServiceInstallResult(&out, res, true)
	if !strings.Contains(out.String(), "Rendered Unit File:") {
		t.Fatalf("dry-run output missing rendered unit:\n%s", out.String())
	}
}

func TestQueryServiceStatus(t *testing.T) {
	tmp := t.TempDir()
	setupServiceTestHooks(t, 0, tmp)

	healthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer healthSrv.Close()
	listenAddr := strings.TrimPrefix(healthSrv.URL, "http://")

	unitDir := filepath.Join(tmp, "units")
	if err := os.MkdirAll(unitDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unitDir, "computed.service"), []byte("[Unit]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmp, "daemon.json")
	if err := os.WriteFile(cfgPath, []byte(`{"server":{"listen":"`+listenAddr+`"}}`), 0644); err != nil {
		t.Fatal(err)
	}

	serviceRunCmd = func(name string, args ...string) (string, error) {
		if len(args) > 0 && args[0] == "is-enabled" {
			return "enabled", nil
		}
		if len(args) > 0 && args[0] == "show" {
			return "ActiveState=active\nSubState=running\nMainPID=4242\n", nil
		}
		return "", nil
	}

	rep, err := queryServiceStatus("system", "computed", unitDir, cfgPath)
	if err != nil {
		t.Fatalf("queryServiceStatus: %v", err)
	}
	if !rep.Installed || rep.EnabledState != "enabled" || rep.ActiveState != "active" || rep.MainPID != "4242" || !rep.Healthy {
		t.Fatalf("unexpected status report: %+v", rep)
	}
}

func TestSystemdQuoteArg(t *testing.T) {
	if got := systemdQuoteArg("/usr/local/bin/computed"); got != "/usr/local/bin/computed" {
		t.Fatalf("unexpected simple quote: %q", got)
	}
	if got := systemdQuoteArg("/opt/my compute/bin/computed"); got != `"/opt/my compute/bin/computed"` {
		t.Fatalf("unexpected space quote: %q", got)
	}
	if got := systemdQuoteArg("/opt/100%/computed"); got != `"/opt/100%%/computed"` {
		t.Fatalf("unexpected percent quote: %q", got)
	}
}

func TestRenderSystemdUnit_EscapingAndPasswordHardening(t *testing.T) {
	dataDir := "/opt/my compute/100%data"
	envFile := "/etc/my compute/100%.env"
	binPath := "/usr/local/bin/computed"
	cfgPath := "/etc/my compute/daemon.json"

	hardened := renderSystemdUnit("system", "all-in-one", "root", dataDir, envFile, binPath, cfgPath, false)
	if strings.Contains(hardened, "COMPUTE_ADMIN_PASSWORD=admin") {
		t.Fatalf("hardened unit must not contain default password:\n%s", hardened)
	}
	for _, want := range []string{
		`WorkingDirectory="/opt/my compute/100%%data"`,
		`Environment="COMPUTE_DATA_DIR=/opt/my compute/100%%data"`,
		`EnvironmentFile=-"/etc/my compute/100%%.env"`,
		`# Credentials and overrides are loaded from ` + envFile + ` (mode 0600).`,
		`ExecStart=/usr/local/bin/computed --config "/etc/my compute/daemon.json"`,
	} {
		if !strings.Contains(hardened, want) {
			t.Fatalf("hardened unit missing %q:\n%s", want, hardened)
		}
	}

	loopback := renderSystemdUnit("user", "all-in-one", "", "/home/u/.compute", "/home/u/.compute/compute.env", "/home/u/.local/bin/computed", "/home/u/.compute/daemon.json", true)
	if strings.Contains(loopback, "/etc/compute/compute.env") {
		t.Fatalf("user unit comment should not hardcode /etc/compute/compute.env:\n%s", loopback)
	}
	if !strings.Contains(loopback, "# Safe loopback quickstart default; /home/u/.compute/compute.env overrides this.") {
		t.Fatalf("loopback unit missing actual env path comment:\n%s", loopback)
	}
	if !strings.Contains(loopback, "Environment=COMPUTE_ADMIN_PASSWORD=admin") {
		t.Fatalf("loopback unit missing default password:\n%s", loopback)
	}
}

func TestAtomicWriteFile_PermissionsAndNoLeftovers(t *testing.T) {
	dir := t.TempDir()
	secretPath := filepath.Join(dir, "compute.env")
	if err := atomicWriteFile(secretPath, []byte("COMPUTE_ADMIN_PASSWORD=s3cr3t\n"), 0600); err != nil {
		t.Fatalf("atomicWriteFile: %v", err)
	}
	info, err := os.Stat(secretPath)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("perm = %o, want 0600", info.Mode().Perm())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "compute.env" {
		t.Fatalf("unexpected files left in dir: %v", entries)
	}
}

func TestProbeServiceReadiness(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		wantReady bool
		wantState string
		wantSub   string
	}{
		{
			name:      "ready clean",
			status:    http.StatusOK,
			body:      `{"ok":true,"checks":[{"name":"kvm","ok":true,"severity":"critical","detail":"ok"}]}`,
			wantReady: true,
			wantState: "ready",
			wantSub:   "ready (/api/v1/ready OK)",
		},
		{
			name:      "ready with warning",
			status:    http.StatusOK,
			body:      `{"ok":true,"checks":[{"name":"workers","ok":false,"severity":"warning","detail":"no workers connected"}]}`,
			wantReady: true,
			wantState: "degraded",
			wantSub:   "warning(s)",
		},
		{
			name:      "bootstrapping base images",
			status:    http.StatusServiceUnavailable,
			body:      `{"ok":false,"checks":[{"name":"bootstrap","ok":false,"severity":"critical","detail":"image bootstrap running"}]}`,
			wantReady: false,
			wantState: "bootstrapping",
			wantSub:   "still bootstrapping base images",
		},
		{
			name:      "unready critical failure",
			status:    http.StatusServiceUnavailable,
			body:      `{"ok":false,"checks":[{"name":"kvm","ok":false,"severity":"critical","detail":"/dev/kvm missing"}]}`,
			wantReady: false,
			wantState: "unready",
			wantSub:   "not ready (1 critical)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/ready" {
					http.NotFound(w, r)
					return
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			addr := strings.TrimPrefix(srv.URL, "http://")
			ready, state, detail, _ := probeServiceReadiness(addr, false)
			if ready != tc.wantReady || state != tc.wantState || !strings.Contains(detail, tc.wantSub) {
				t.Fatalf("got ready=%v state=%q detail=%q; want ready=%v state=%q containing %q",
					ready, state, detail, tc.wantReady, tc.wantState, tc.wantSub)
			}
		})
	}
}
