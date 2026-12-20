package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Rashid2G/compute/internal/project"
	"github.com/Rashid2G/compute/internal/runtime"
	"github.com/Rashid2G/compute/internal/vm"
)

type envKVFlag []string

func (e *envKVFlag) String() string {
	return strings.Join(*e, ",")
}

func (e *envKVFlag) Set(val string) error {
	key, _, ok := strings.Cut(val, "=")
	if !ok || strings.TrimSpace(key) == "" {
		return fmt.Errorf("invalid --env value %q (expected KEY=VALUE)", val)
	}
	*e = append(*e, val)
	return nil
}

type runResultJSON struct {
	ProjectName  string   `json:"project_name"`
	EnvHash      string   `json:"env_hash"`
	Runtime      string   `json:"runtime"`
	Arch         string   `json:"arch"`
	VMID         string   `json:"vm_id"`
	CacheHit     bool     `json:"cache_hit"`
	Ephemeral    bool     `json:"ephemeral"`
	SyncedFiles  []string `json:"synced_files,omitempty"`
	DeletedFiles []string `json:"deleted_files,omitempty"`
	PulledFiles  []string `json:"pulled_files,omitempty"`
	ExitCode     int      `json:"exit_code"`
	Stdout       string   `json:"stdout,omitempty"`
	Stderr       string   `json:"stderr,omitempty"`
	DurationMs   int64    `json:"duration_ms"`
}

func handleRunCommand(ctx context.Context, client *DaemonClient, args []string) {
	if printHelpIfRequested("run", args) {
		return
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error resolving working directory: %v\n", err)
		os.Exit(1)
	}
	exitCode := runProjectCommand(ctx, client, cwd, args, os.Stdout, os.Stderr)
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

func runProjectCommand(ctx context.Context, client *DaemonClient, cwd string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)

	fresh := fs.Bool("fresh", false, "Run in a fresh ephemeral sandbox clone and delete on exit")
	noInternet := fs.Bool("no-internet", false, "Disable network egress during command execution")
	runtimeOverride := fs.String("runtime", "", "Override sandbox runtime (firecracker, qemu, podman)")
	syncBack := fs.Bool("sync-back", false, "Pull modified workspace files back to the host")
	archOverride := fs.String("arch", "", "Override target cluster architecture (amd64, arm64)")
	asJSON := fs.Bool("json", false, "Output structured JSON result")
	var envFlags envKVFlag
	fs.Var(&envFlags, "env", "Set or override a non-secret environment variable (KEY=VALUE, repeatable)")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	cmdArgs := fs.Args()
	if len(cmdArgs) == 0 {
		fmt.Fprintln(stderr, "Error: no command specified.")
		fmt.Fprintln(stderr, "Usage: compute run [--fresh] [--no-internet] [--runtime <rt>] [--sync-back] [--env K=V] [--arch <arch>] [--json] [--] <cmd...>")
		return 2
	}

	configPath, projectRoot, err := project.Discover(cwd)
	if err != nil {
		if errors.Is(err, project.ErrNotFound) {
			fmt.Fprintf(stderr, "Error: no %s found in %s or parent directories. Run 'compute env init' to create one.\n", project.ConfigFileName, cwd)
		} else {
			fmt.Fprintf(stderr, "Error discovering %s: %v\n", project.ConfigFileName, err)
		}
		return 1
	}

	cfg, err := project.Load(configPath)
	if err != nil {
		fmt.Fprintf(stderr, "Error loading %s: %v\n", configPath, err)
		return 1
	}

	// Apply one-off CLI overrides without mutating compute.json on disk.
	if strings.TrimSpace(*runtimeOverride) != "" {
		kind, normErr := runtime.NormalizeKind(*runtimeOverride)
		if normErr != nil {
			fmt.Fprintf(stderr, "Error: invalid --runtime %q: %v\n", *runtimeOverride, normErr)
			return 2
		}
		prevRuntime := cfg.Runtime
		cfg.Runtime = string(kind)
		// If overriding away from Firecracker while using its default image name,
		// clear the image so the daemon applies the target runtime's default image.
		if prevRuntime != cfg.Runtime {
			imgLower := strings.ToLower(strings.TrimSpace(cfg.Image))
			if prevRuntime == string(runtime.KindFirecracker) && (imgLower == "ubuntu-24" || imgLower == "ubuntu-24.04") {
				cfg.Image = ""
			}
		}
	}
	if *noInternet {
		cfg.Network.EgressDuringRun = "none"
	}
	if *fresh {
		cfg.Lifecycle = "ephemeral"
	}
	if len(envFlags) > 0 {
		if cfg.Dependencies.Env == nil {
			cfg.Dependencies.Env = make(map[string]string, len(envFlags))
		}
		for _, kv := range envFlags {
			k, v, _ := strings.Cut(kv, "=")
			cfg.Dependencies.Env[strings.TrimSpace(k)] = v
		}
	}

	// Scan the local workspace before acquiring a lease or creating a sandbox so
	// local workspace errors fail fast without leaking daemon resources.
	currManifest, err := project.ScanWorkspace(projectRoot, cfg.Workspace)
	if err != nil {
		fmt.Fprintf(stderr, "Error scanning workspace: %v\n", err)
		return 1
	}

	targetArch := resolveProjectTargetArch(ctx, client, *archOverride)
	baseImageDigest := resolveBaseImageDigest(cfg)
	envHash, err := project.ComputeEnvHash(cfg, projectRoot, baseImageDigest, targetArch)
	if err != nil {
		fmt.Fprintf(stderr, "Error computing environment hash: %v\n", err)
		return 1
	}

	projectKey := projectKeyFor(cfg.Name, projectRoot)
	specBytes, err := json.Marshal(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "Error encoding project config: %v\n", err)
		return 1
	}

	resolveRes, err := client.ResolveProjectEnv(ctx, ProjectEnvResolveRequest{
		ProjectName: cfg.Name,
		ProjectKey:  projectKey,
		EnvHash:     envHash,
		Runtime:     cfg.Runtime,
		Arch:        targetArch,
		SpecJSON:    string(specBytes),
		Lifecycle:   cfg.Lifecycle,
		Fresh:       *fresh,
	})
	if err != nil {
		fmt.Fprintf(stderr, "Error resolving project environment: %v\n", err)
		return 1
	}

	if resolveRes.TargetArch != "" {
		targetArch = normalizeArch(resolveRes.TargetArch)
	}

	// Always release the project lease when exiting this command.
	if resolveRes.LeaseAcquired && resolveRes.LeaseToken != "" && resolveRes.Environment != nil && resolveRes.Environment.ID != "" {
		envID := resolveRes.Environment.ID
		token := resolveRes.LeaseToken
		defer func() {
			relCtx, relCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer relCancel()
			_ = client.ReleaseProjectEnvLease(relCtx, envID, projectKey, token)
		}()
	}

	networkIsolation := "account"
	if cfg.Network.Mode == "isolated" || cfg.Network.Mode == "none" || cfg.Network.EgressDuringRun == "none" {
		networkIsolation = "isolated"
	}
	isolatedVal := networkIsolation == "isolated"

	var vmID string
	reuseWarmVM := false
	cleanupVM := false
	freshlyStarted := false

	createReq := vm.CreateRequest{
		Name:             sandboxNameForProject(cfg.Name, envHash, *fresh || resolveRes.EphemeralCloneRequired),
		VCPUs:            cfg.Resources.VCPUs,
		MemoryMB:         cfg.Resources.MemoryMB,
		DiskGB:           cfg.Resources.DiskGB,
		Image:            cfg.Image,
		Runtime:          cfg.Runtime,
		ProjectKey:       projectKey,
		EnvHash:          envHash,
		AutoStart:        true,
		NetworkIsolation: networkIsolation,
		Isolated:         &isolatedVal,
	}

	switch {
	case resolveRes.WarmVMID != "" && resolveRes.LeaseAcquired && !resolveRes.EphemeralCloneRequired && !*fresh:
		vmID = resolveRes.WarmVMID
		reuseWarmVM = true
		if v, getErr := client.GetVM(ctx, vmID); getErr == nil && v != nil {
			switch strings.ToLower(string(v.Status)) {
			case "stopped":
				if _, err := client.RunVM(ctx, vmID); err != nil {
					fmt.Fprintf(stderr, "Error starting warm sandbox %s: %v\n", vmID, err)
					return 1
				}
				freshlyStarted = true
			case "saved":
				if _, err := client.ResumeVM(ctx, vmID); err != nil {
					fmt.Fprintf(stderr, "Error resuming warm sandbox %s: %v\n", vmID, err)
					return 1
				}
				freshlyStarted = true
			}
		}

	case resolveRes.WarmVMID != "" && (resolveRes.EphemeralCloneRequired || *fresh):
		cloned, cloneErr := client.CloneVM(ctx, resolveRes.WarmVMID, createReq)
		if cloneErr != nil {
			fmt.Fprintf(stderr, "Error cloning ephemeral sandbox from %s: %v\n", resolveRes.WarmVMID, cloneErr)
			return 1
		}
		vmID = cloned.ID
		cleanupVM = true
		freshlyStarted = true

	default:
		created, createErr := client.CreateVM(ctx, createReq)
		if createErr != nil {
			fmt.Fprintf(stderr, "Error creating sandbox for project %s: %v\n", cfg.Name, createErr)
			return 1
		}
		vmID = created.ID
		freshlyStarted = true
		if *fresh || resolveRes.EphemeralCloneRequired || strings.EqualFold(cfg.Lifecycle, "ephemeral") || !resolveRes.LeaseAcquired {
			cleanupVM = true
		}
	}

	if cleanupVM && vmID != "" {
		defer func() {
			delCtx, delCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer delCancel()
			_ = client.DeleteVM(delCtx, vmID)
		}()
	}

	// Non-destructive workspace delta sync.
	var prevManifest project.SyncManifest
	if reuseWarmVM {
		prevManifest, err = project.LoadSyncManifest(projectRoot)
		if err != nil {
			fmt.Fprintf(stderr, "Error reading sync manifest: %v\n", err)
			return 1
		}
	} else {
		prevManifest = project.SyncManifest{Files: map[string]string{}}
	}

	changed, deleted := project.ComputeSyncDelta(prevManifest, currManifest)

	workdir := cfg.Workspace.Workdir
	if strings.TrimSpace(workdir) == "" {
		workdir = project.DefaultWorkdir
	}

	if err := syncWorkspaceDelta(ctx, client, vmID, projectRoot, workdir, changed, deleted, freshlyStarted); err != nil {
		fmt.Fprintf(stderr, "Error syncing workspace: %v\n", err)
		return 1
	}

	// Persist manifest only for persistent warm sandboxes after sync succeeds.
	if !cleanupVM {
		if err := project.SaveSyncManifest(projectRoot, currManifest); err != nil {
			fmt.Fprintf(stderr, "Error saving sync manifest: %v\n", err)
			return 1
		}
	}

	// Provision dependencies on a freshly created or unready cache-miss sandbox.
	if !resolveRes.CacheHit {
		if err := runProjectSetup(ctx, client, vmID, workdir, cfg, stderr); err != nil {
			fmt.Fprintf(stderr, "Error provisioning environment: %v\n", err)
			return 1
		}
		if !cleanupVM && resolveRes.Environment != nil && resolveRes.Environment.ID != "" {
			if _, err := client.MarkProjectEnvReady(ctx, resolveRes.Environment.ID, vmID, 0); err != nil {
				fmt.Fprintf(stderr, "Warning: failed to mark project environment ready: %v\n", err)
			}
		}
	}

	// Resolve declared secrets strictly in memory — never persist or log values.
	resolvedSecrets, missingSecrets := project.ResolveExecSecrets(cfg.Dependencies.Secrets, os.LookupEnv)
	if len(missingSecrets) > 0 {
		fmt.Fprintf(stderr, "Warning: unset declared secret(s): %s\n", strings.Join(missingSecrets, ", "))
	}

	execEnv := make(map[string]string, len(cfg.Dependencies.Env)+len(resolvedSecrets))
	for k, v := range cfg.Dependencies.Env {
		execEnv[k] = v
	}
	for k, v := range resolvedSecrets {
		execEnv[k] = v
	}

	execCmd := buildProjectExecCommand(cmdArgs)
	execResp, err := client.ExecVM(ctx, vmID, vm.ExecRequest{
		Command: execCmd,
		WorkDir: workdir,
		Env:     execEnv,
		Timeout: 1800,
	})
	if err != nil {
		fmt.Fprintf(stderr, "Error executing command in sandbox %s: %v\n", vmID, err)
		return 1
	}

	// Safely pull declared outputs (or modified workspace files with --sync-back).
	var pulled []string
	if len(cfg.Workspace.Outputs) > 0 || *syncBack {
		pulled, err = pullProjectOutputs(ctx, client, vmID, workdir, projectRoot, cfg.Workspace.Outputs, *syncBack)
		if err != nil {
			fmt.Fprintf(stderr, "Warning: failed to pull outputs: %v\n", err)
		}
	}

	if shouldJSON(*asJSON) {
		res := runResultJSON{
			ProjectName:  cfg.Name,
			EnvHash:      envHash,
			Runtime:      cfg.Runtime,
			Arch:         targetArch,
			VMID:         vmID,
			CacheHit:     resolveRes.CacheHit,
			Ephemeral:    cleanupVM,
			SyncedFiles:  changed,
			DeletedFiles: deleted,
			PulledFiles:  pulled,
			ExitCode:     execResp.ExitCode,
			Stdout:       execResp.Stdout,
			Stderr:       execResp.Stderr,
			DurationMs:   execResp.DurationMs,
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
		return execResp.ExitCode
	}

	if execResp.Stdout != "" {
		_, _ = io.WriteString(stdout, execResp.Stdout)
	}
	if execResp.Stderr != "" {
		_, _ = io.WriteString(stderr, execResp.Stderr)
	}
	return execResp.ExitCode
}

func isTransientGuestBootError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"connection refused",
		"connection reset",
		"no route to host",
		"timed out",
		"timeout",
		"not ready",
		"broken pipe",
		"eof",
		"ssh_exchange_identification",
		"banner exchange",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func syncWorkspaceDelta(ctx context.Context, client *DaemonClient, vmID, projectRoot, workdir string, changed, deleted []string, waitBoot bool) error {
	mkdirErr := client.MkdirFile(ctx, vmID, workdir)
	if mkdirErr != nil && waitBoot && isTransientGuestBootError(mkdirErr) {
		deadline := time.Now().Add(45 * time.Second)
		delay := 500 * time.Millisecond
		for time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return fmt.Errorf("ensure workdir %s: %w", workdir, ctx.Err())
			case <-time.After(delay):
			}
			mkdirErr = client.MkdirFile(ctx, vmID, workdir)
			if mkdirErr == nil || !isTransientGuestBootError(mkdirErr) {
				break
			}
			if delay < 2*time.Second {
				delay += 250 * time.Millisecond
			}
		}
	}
	if mkdirErr != nil {
		return fmt.Errorf("ensure workdir %s: %w", workdir, mkdirErr)
	}

	if len(changed) > 0 {
		var tarBuf bytes.Buffer
		if err := project.CreateDeltaTar(projectRoot, changed, &tarBuf); err != nil {
			return fmt.Errorf("create delta tar: %w", err)
		}
		remoteTar := fmt.Sprintf("/tmp/.compute-sync-%d.tar.gz", time.Now().UnixNano())
		encoded := base64.StdEncoding.EncodeToString(tarBuf.Bytes())
		if err := client.WriteFile(ctx, vmID, remoteTar, encoded, "base64"); err != nil {
			return fmt.Errorf("upload delta archive: %w", err)
		}
		extractCmd := fmt.Sprintf("tar -xzf %s -C %s && rm -f %s", shellQuote(remoteTar), shellQuote(workdir), shellQuote(remoteTar))
		resp, err := client.ExecVM(ctx, vmID, vm.ExecRequest{
			Command: extractCmd,
			WorkDir: workdir,
			Timeout: 600,
		})
		if err != nil {
			return fmt.Errorf("extract delta archive: %w", err)
		}
		if resp.ExitCode != 0 {
			return fmt.Errorf("extract delta archive exited %d: %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
		}
	}

	if len(deleted) > 0 {
		quoted := make([]string, 0, len(deleted))
		for _, rel := range deleted {
			cleaned, err := sanitizeGuestRelPath(rel)
			if err != nil {
				return fmt.Errorf("invalid deleted path %q: %w", rel, err)
			}
			quoted = append(quoted, shellQuote("./"+cleaned))
		}
		rmCmd := "rm -f -- " + strings.Join(quoted, " ")
		resp, err := client.ExecVM(ctx, vmID, vm.ExecRequest{
			Command: rmCmd,
			WorkDir: workdir,
			Timeout: 300,
		})
		if err != nil {
			return fmt.Errorf("remove deleted files: %w", err)
		}
		if resp.ExitCode != 0 {
			return fmt.Errorf("remove deleted files exited %d: %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
		}
	}

	return nil
}

type setupStep struct {
	command string
	asRoot  bool
}

func runProjectSetup(ctx context.Context, client *DaemonClient, vmID, workdir string, cfg *project.Config, stderr io.Writer) error {
	var steps []setupStep
	if len(cfg.Dependencies.Apt) > 0 {
		pkgs := make([]string, 0, len(cfg.Dependencies.Apt))
		for _, p := range cfg.Dependencies.Apt {
			pkgs = append(pkgs, shellQuote(p))
		}
		steps = append(steps, setupStep{
			command: "DEBIAN_FRONTEND=noninteractive apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq " + strings.Join(pkgs, " "),
			asRoot:  true,
		})
	}
	if len(cfg.Dependencies.Apk) > 0 {
		pkgs := make([]string, 0, len(cfg.Dependencies.Apk))
		for _, p := range cfg.Dependencies.Apk {
			pkgs = append(pkgs, shellQuote(p))
		}
		steps = append(steps, setupStep{
			command: "apk add --no-cache " + strings.Join(pkgs, " "),
			asRoot:  true,
		})
	}
	if len(cfg.Dependencies.Dnf) > 0 {
		pkgs := make([]string, 0, len(cfg.Dependencies.Dnf))
		for _, p := range cfg.Dependencies.Dnf {
			pkgs = append(pkgs, shellQuote(p))
		}
		steps = append(steps, setupStep{
			command: "dnf install -y " + strings.Join(pkgs, " "),
			asRoot:  true,
		})
	}
	for _, cmd := range cfg.Dependencies.Setup {
		steps = append(steps, setupStep{command: cmd, asRoot: false})
	}

	if len(steps) == 0 {
		return nil
	}

	// Setup intentionally uses ONLY non-secret env vars.
	setupEnv := make(map[string]string, len(cfg.Dependencies.Env))
	secretSet := make(map[string]struct{}, len(cfg.Dependencies.Secrets))
	for _, s := range cfg.Dependencies.Secrets {
		secretSet[s] = struct{}{}
	}
	for k, v := range cfg.Dependencies.Env {
		if _, isSecret := secretSet[k]; isSecret {
			continue
		}
		setupEnv[k] = v
	}

	for _, step := range steps {
		trimmed := strings.TrimSpace(step.command)
		if trimmed == "" {
			continue
		}
		req := vm.ExecRequest{
			Command: trimmed,
			WorkDir: workdir,
			Env:     setupEnv,
			Timeout: 600,
		}
		if step.asRoot {
			req.User = "root"
		}
		resp, err := client.ExecVM(ctx, vmID, req)
		if err != nil {
			return fmt.Errorf("setup command failed: %w", err)
		}
		if resp.ExitCode != 0 {
			detail := strings.TrimSpace(resp.Stderr)
			if detail == "" {
				detail = strings.TrimSpace(resp.Stdout)
			}
			return fmt.Errorf("setup command exited %d: %s", resp.ExitCode, detail)
		}
		if resp.Stderr != "" && stderr != nil {
			// Keep setup output quiet unless errors occur; no secrets are present here.
			_ = resp.Stderr
		}
	}
	return nil
}

func pullProjectOutputs(ctx context.Context, client *DaemonClient, vmID, workdir, projectRoot string, outputs []string, syncBack bool) ([]string, error) {
	remoteTar := fmt.Sprintf("/tmp/.compute-outputs-%d.tar", time.Now().UnixNano())
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = client.RemoveFile(cleanCtx, vmID, remoteTar)
	}()

	var tarCmd string
	var allowedPrefixes []string
	if syncBack {
		tarCmd = fmt.Sprintf(
			"tar --exclude='.git' --exclude='%s' --exclude='%s' -cf %s .",
			project.ConfigFileName,
			project.ManifestFileName,
			shellQuote(remoteTar),
		)
		allowedPrefixes = nil
	} else {
		var checks []string
		for _, out := range outputs {
			cleaned, err := sanitizeGuestRelPath(out)
			if err != nil {
				return nil, fmt.Errorf("invalid output path %q: %w", out, err)
			}
			q := shellQuote("./" + cleaned)
			checks = append(checks, fmt.Sprintf("[ -e %s ] && set -- \"$@\" %s || true", q, q))
			allowedPrefixes = append(allowedPrefixes, cleaned)
		}
		tarCmd = fmt.Sprintf(
			"set --; %s; if [ \"$#\" -gt 0 ]; then tar -cf %s -- \"$@\"; fi",
			strings.Join(checks, "; "),
			shellQuote(remoteTar),
		)
	}

	resp, err := client.ExecVM(ctx, vmID, vm.ExecRequest{
		Command: tarCmd,
		WorkDir: workdir,
		Timeout: 600,
	})
	if err != nil {
		return nil, fmt.Errorf("archive outputs: %w", err)
	}
	if resp.ExitCode != 0 {
		return nil, fmt.Errorf("archive outputs exited %d: %s", resp.ExitCode, strings.TrimSpace(resp.Stderr))
	}

	encoded, err := client.ReadFile(ctx, vmID, remoteTar, "base64")
	if err != nil {
		if isNotFoundError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read outputs archive: %w", err)
	}
	if strings.TrimSpace(encoded) == "" {
		return nil, nil
	}
	tarBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return nil, fmt.Errorf("decode outputs archive: %w", err)
	}
	if len(tarBytes) == 0 {
		return nil, nil
	}

	return project.SafeExtractOutputs(bytes.NewReader(tarBytes), projectRoot, allowedPrefixes)
}

func handleEnvCommand(ctx context.Context, client *DaemonClient, args []string) {
	if printHelpIfRequested("env", args) {
		return
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error resolving working directory: %v\n", err)
		os.Exit(1)
	}
	exitCode := runEnvCommand(ctx, client, cwd, args, os.Stdout, os.Stderr)
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

func runEnvCommand(ctx context.Context, client *DaemonClient, cwd string, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintf(stdout, "%s\n\n", commandHelp["env"])
		return 0
	}
	sub := args[0]
	subArgs := args[1:]

	switch sub {
	case "init":
		fs := flag.NewFlagSet("env init", flag.ContinueOnError)
		fs.SetOutput(stderr)
		force := fs.Bool("force", false, "Overwrite existing compute.json")
		asJSON := fs.Bool("json", false, "Output generated config as JSON")
		if err := fs.Parse(reorderFlagsFirst(subArgs, nil)); err != nil {
			return 2
		}

		targetPath := filepath.Join(cwd, project.ConfigFileName)
		if !*force {
			if _, err := os.Stat(targetPath); err == nil {
				fmt.Fprintf(stderr, "Error: %s already exists in %s (use --force to overwrite).\n", project.ConfigFileName, cwd)
				return 1
			}
		}

		cfg, err := project.GenerateStarter(cwd)
		if err != nil {
			fmt.Fprintf(stderr, "Error generating starter %s: %v\n", project.ConfigFileName, err)
			return 1
		}
		data, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "Error formatting %s: %v\n", project.ConfigFileName, err)
			return 1
		}
		data = append(data, '\n')
		if err := os.WriteFile(targetPath, data, 0o644); err != nil {
			fmt.Fprintf(stderr, "Error writing %s: %v\n", targetPath, err)
			return 1
		}
		if shouldJSON(*asJSON) {
			_, _ = stdout.Write(data)
			return 0
		}
		fmt.Fprintf(stdout, "Initialized %s for project '%s' (runtime=%s, image=%s)\n", targetPath, cfg.Name, cfg.Runtime, cfg.Image)
		return 0

	case "status":
		fs := flag.NewFlagSet("env status", flag.ContinueOnError)
		fs.SetOutput(stderr)
		archOverride := fs.String("arch", "", "Target cluster architecture (amd64, arm64)")
		asJSON := fs.Bool("json", false, "Output environment status as JSON")
		if err := fs.Parse(reorderFlagsFirst(subArgs, map[string]bool{"arch": true})); err != nil {
			return 2
		}

		cfg, projectRoot, targetArch, envHash, err := loadProjectAndHash(ctx, client, cwd, *archOverride)
		if err != nil {
			fmt.Fprintf(stderr, "Error: %v\n", err)
			return 1
		}
		envs, err := client.ListProjectEnvs(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "Error listing project environments: %v\n", err)
			return 1
		}
		match := findProjectEnv(envs, envHash, targetArch, cfg.Name)

		if shouldJSON(*asJSON) {
			payload := map[string]any{
				"project_name": cfg.Name,
				"project_root": projectRoot,
				"env_hash":     envHash,
				"runtime":      cfg.Runtime,
				"arch":         targetArch,
				"cache_hit":    match != nil,
				"environment":  match,
			}
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(payload)
			return 0
		}

		tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintf(tw, "Project:\t%s\n", cfg.Name)
		fmt.Fprintf(tw, "Env Hash:\t%s\n", envHash)
		fmt.Fprintf(tw, "Runtime:\t%s\n", cfg.Runtime)
		fmt.Fprintf(tw, "Arch:\t%s\n", targetArch)
		if match == nil {
			fmt.Fprintf(tw, "Cache:\tmiss\n")
		} else {
			fmt.Fprintf(tw, "Cache:\thit\n")
			fmt.Fprintf(tw, "ID:\t%s\n", match.ID)
			fmt.Fprintf(tw, "Status:\t%s\n", match.Status)
			fmt.Fprintf(tw, "Size:\t%s\n", formatBytesHuman(match.SizeBytes))
			if match.ArtifactRef != "" {
				fmt.Fprintf(tw, "Warm Sandbox:\t%s\n", match.ArtifactRef)
			}
			if !match.LastUsedAt.IsZero() {
				fmt.Fprintf(tw, "Last Used:\t%s\n", match.LastUsedAt.UTC().Format(time.RFC3339))
			}
		}
		_ = tw.Flush()
		return 0

	case "rebuild":
		fs := flag.NewFlagSet("env rebuild", flag.ContinueOnError)
		fs.SetOutput(stderr)
		archOverride := fs.String("arch", "", "Target cluster architecture (amd64, arm64)")
		asJSON := fs.Bool("json", false, "Output rebuilt environment as JSON")
		if err := fs.Parse(reorderFlagsFirst(subArgs, map[string]bool{"arch": true})); err != nil {
			return 2
		}

		targetID := ""
		if fs.NArg() > 0 {
			targetID = fs.Arg(0)
		} else {
			cfg, _, targetArch, envHash, err := loadProjectAndHash(ctx, client, cwd, *archOverride)
			if err != nil {
				fmt.Fprintf(stderr, "Error: %v\n", err)
				return 1
			}
			envs, err := client.ListProjectEnvs(ctx)
			if err != nil {
				fmt.Fprintf(stderr, "Error listing project environments: %v\n", err)
				return 1
			}
			match := findProjectEnv(envs, envHash, targetArch, cfg.Name)
			if match == nil {
				fmt.Fprintf(stderr, "Error: no cached environment found for project '%s' (%s)\n", cfg.Name, envHash)
				return 1
			}
			targetID = match.ID
		}

		rec, err := client.RebuildProjectEnv(ctx, targetID)
		if err != nil {
			fmt.Fprintf(stderr, "Error rebuilding project environment %s: %v\n", targetID, err)
			return 1
		}
		if shouldJSON(*asJSON) {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(rec)
			return 0
		}
		fmt.Fprintf(stdout, "Marked project environment %s for rebuild (status=%s)\n", rec.ID, rec.Status)
		return 0

	case "clean":
		fs := flag.NewFlagSet("env clean", flag.ContinueOnError)
		fs.SetOutput(stderr)
		all := fs.Bool("all", false, "Prune stale cached project environments across the daemon")
		maxCacheGB := fs.Float64("max-cache-gb", 0, "Maximum cache size in GB when pruning with --all")
		ttlHours := fs.Int("ttl-hours", 0, "Maximum age in hours when pruning with --all")
		archOverride := fs.String("arch", "", "Target cluster architecture (amd64, arm64)")
		asJSON := fs.Bool("json", false, "Output clean result as JSON")
		if err := fs.Parse(reorderFlagsFirst(subArgs, map[string]bool{
			"max-cache-gb": true,
			"ttl-hours":    true,
			"arch":         true,
		})); err != nil {
			return 2
		}

		if *all {
			pruneRes, err := client.PruneProjectEnvs(ctx, ProjectEnvPruneRequest{
				MaxCacheGB: *maxCacheGB,
				TTLHours:   *ttlHours,
			})
			if err != nil {
				fmt.Fprintf(stderr, "Error pruning project environments: %v\n", err)
				return 1
			}
			if shouldJSON(*asJSON) {
				enc := json.NewEncoder(stdout)
				enc.SetIndent("", "  ")
				_ = enc.Encode(pruneRes)
				return 0
			}
			fmt.Fprintf(stdout, "Pruned %d environment(s), freed %s\n", pruneRes.PrunedCount, formatBytesHuman(pruneRes.FreedBytes))
			return 0
		}

		targetID := ""
		if fs.NArg() > 0 {
			targetID = fs.Arg(0)
		} else {
			cfg, _, targetArch, envHash, err := loadProjectAndHash(ctx, client, cwd, *archOverride)
			if err != nil {
				fmt.Fprintf(stderr, "Error: %v\n", err)
				return 1
			}
			envs, err := client.ListProjectEnvs(ctx)
			if err != nil {
				fmt.Fprintf(stderr, "Error listing project environments: %v\n", err)
				return 1
			}
			match := findProjectEnv(envs, envHash, targetArch, cfg.Name)
			if match == nil {
				fmt.Fprintf(stderr, "Error: no cached environment found for project '%s' (%s)\n", cfg.Name, envHash)
				return 1
			}
			targetID = match.ID
		}

		if err := client.DeleteProjectEnv(ctx, targetID); err != nil {
			fmt.Fprintf(stderr, "Error deleting project environment %s: %v\n", targetID, err)
			return 1
		}
		if shouldJSON(*asJSON) {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(map[string]any{"deleted": true, "id": targetID})
			return 0
		}
		fmt.Fprintf(stdout, "Deleted project environment %s\n", targetID)
		return 0

	default:
		fmt.Fprintf(stderr, "Error: unknown env command '%s'.\n\n%s\n", sub, commandHelp["env"])
		return 1
	}
}

func loadProjectAndHash(ctx context.Context, client *DaemonClient, cwd, archOverride string) (*project.Config, string, string, string, error) {
	configPath, projectRoot, err := project.Discover(cwd)
	if err != nil {
		if errors.Is(err, project.ErrNotFound) {
			return nil, "", "", "", fmt.Errorf("no %s found in %s or parent directories", project.ConfigFileName, cwd)
		}
		return nil, "", "", "", fmt.Errorf("discover %s: %w", project.ConfigFileName, err)
	}
	cfg, err := project.Load(configPath)
	if err != nil {
		return nil, "", "", "", fmt.Errorf("load %s: %w", configPath, err)
	}
	targetArch := resolveProjectTargetArch(ctx, client, archOverride)
	envHash, err := project.ComputeEnvHash(cfg, projectRoot, resolveBaseImageDigest(cfg), targetArch)
	if err != nil {
		return nil, "", "", "", fmt.Errorf("compute env hash: %w", err)
	}
	return cfg, projectRoot, targetArch, envHash, nil
}

func findProjectEnv(envs []*ProjectEnvRecord, envHash, targetArch, projectName string) *ProjectEnvRecord {
	var byHash *ProjectEnvRecord
	var byName *ProjectEnvRecord
	for _, env := range envs {
		if env == nil {
			continue
		}
		if env.EnvHash == envHash {
			if env.Arch == "" || strings.EqualFold(env.Arch, targetArch) {
				return env
			}
			if byHash == nil {
				byHash = env
			}
		}
		if projectName != "" && env.ProjectName == projectName && byName == nil {
			byName = env
		}
	}
	if byHash != nil {
		return byHash
	}
	return byName
}

func resolveProjectTargetArch(ctx context.Context, client *DaemonClient, archOverride string) string {
	if strings.TrimSpace(archOverride) != "" {
		return normalizeArch(archOverride)
	}
	if client != nil {
		workers, err := client.ListWorkers(ctx)
		if err == nil {
			for _, w := range workers {
				if w != nil && strings.EqualFold(w.Status, "ready") && strings.TrimSpace(w.Arch) != "" {
					return normalizeArch(w.Arch)
				}
			}
			for _, w := range workers {
				if w != nil && strings.TrimSpace(w.Arch) != "" {
					return normalizeArch(w.Arch)
				}
			}
		}
	}
	return "amd64"
}

func normalizeArch(arch string) string {
	a := strings.ToLower(strings.TrimSpace(arch))
	switch a {
	case "", "x86_64", "x64":
		return "amd64"
	case "aarch64":
		return "arm64"
	default:
		return a
	}
}

func resolveBaseImageDigest(cfg *project.Config) string {
	if cfg == nil {
		return ""
	}
	return strings.TrimSpace(cfg.Image)
}

var slugRe = regexp.MustCompile(`[^a-z0-9-]+`)

func projectKeyFor(name, projectRoot string) string {
	slug := strings.ToLower(strings.TrimSpace(name))
	slug = slugRe.ReplaceAllString(slug, "-")
	slug = strings.Trim(slug, "-")
	if slug == "" {
		slug = "project"
	}
	if len(slug) > 32 {
		slug = strings.TrimRight(slug[:32], "-")
	}
	sum := sha256.Sum256([]byte(filepath.Clean(projectRoot)))
	return fmt.Sprintf("%s-%s", slug, hex.EncodeToString(sum[:])[:8])
}

func sandboxNameForProject(name, envHash string, ephemeral bool) string {
	slug := strings.ToLower(strings.TrimSpace(name))
	slug = slugRe.ReplaceAllString(slug, "-")
	slug = strings.Trim(slug, "-")
	if slug == "" {
		slug = "project"
	}
	if len(slug) > 20 {
		slug = strings.TrimRight(slug[:20], "-")
	}
	shortHash := strings.TrimPrefix(envHash, "env_")
	if len(shortHash) > 8 {
		shortHash = shortHash[:8]
	}
	if ephemeral {
		return fmt.Sprintf("%s-%s-eph-%d", slug, shortHash, time.Now().UnixNano()%100000)
	}
	return fmt.Sprintf("%s-%s", slug, shortHash)
}

func sanitizeGuestRelPath(raw string) (string, error) {
	if raw == "" || strings.TrimSpace(raw) == "" {
		return "", errors.New("path must not be empty")
	}
	if strings.ContainsRune(raw, '\x00') {
		return "", errors.New("path must not contain NUL bytes")
	}
	if filepath.IsAbs(raw) || strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, `\`) {
		return "", errors.New("absolute paths are not allowed")
	}
	if strings.ContainsRune(raw, '\\') {
		return "", errors.New("backslashes are not allowed")
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", errors.New("path traversal ('..') is not allowed")
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", errors.New("path must stay within workspace root")
	}
	return cleaned, nil
}

var safeShellArgRe = regexp.MustCompile(`^[A-Za-z0-9_./:=+,-]+$`)

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func shellQuoteIfNeeded(s string) string {
	if s != "" && safeShellArgRe.MatchString(s) {
		return s
	}
	return shellQuote(s)
}

func buildProjectExecCommand(cmdArgs []string) string {
	parts := make([]string, len(cmdArgs))
	for i, arg := range cmdArgs {
		parts[i] = shellQuoteIfNeeded(arg)
	}
	return strings.Join(parts, " ")
}

func formatBytesHuman(n int64) string {
	if n <= 0 {
		return "0 B"
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit && exp < 4; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGT"[exp])
}

// Typo-safe fallback dispatch for `compute <cmd>` / `compute <script>`.

var allBuiltinCommands = []string{
	"sandbox", "vm", "vms",
	"container", "containers",
	"run", "env",
	"network", "net",
	"node", "nodes", "worker", "workers",
	"pool", "pools",
	"capabilities",
	"image", "images",
	"template", "templates",
	"volume", "volumes",
	"job", "jobs",
	"file", "files", "cp", "scp",
	"process", "processes", "ps",
	"ssh", "exec", "url",
	"expose", "ports", "unexpose",
	"keys", "key", "ssh-keys",
	"auth", "login", "logout", "whoami",
	"config",
	"version", "help",
	"status", "stats", "queue",
	"doctor", "check", "setup",
	"gui", "web", "ui",
	"completion", "autocomplete",
	"__complete",
}

// builtinCommands returns a fresh sorted copy of every canonical top-level CLI
// command and alias so typo detection stays synchronized with the CLI surface.
func builtinCommands() []string {
	out := make([]string, len(allBuiltinCommands))
	copy(out, allBuiltinCommands)
	sort.Strings(out)
	return out
}

func isBuiltinCommand(cmd string) bool {
	for _, b := range allBuiltinCommands {
		if b == cmd {
			return true
		}
	}
	return false
}

// levenshteinDistance computes the Levenshtein edit distance between a and b.
func levenshteinDistance(a, b string) int {
	ra := []rune(a)
	rb := []rune(b)
	la, lb := len(ra), len(rb)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}

	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := 0; j <= lb; j++ {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			ins := curr[j-1] + 1
			del := prev[j] + 1
			sub := prev[j-1] + cost
			best := ins
			if del < best {
				best = del
			}
			if sub < best {
				best = sub
			}
			curr[j] = best
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}

// resolveFallbackDispatch resolves an unknown top-level command against a
// discovered compute.json while guarding against edit-distance-1 typos of
// built-in commands.
//
// Returned action values:
//   - "builtin": cmd is a built-in command (caller runs built-in handler)
//   - "script":  cmd matched a key in cfg.Scripts; target is ["sh", "-c", script, ...]
//   - "typo":    cmd is within Levenshtein distance <= 1 of a built-in; hint explains both options
//   - "run":     compute.json exists; target is [cmd, args...]
//   - "unknown": no compute.json exists (preserve standard unknown-command error)
//   - "error":   compute.json was found but could not be loaded; hint carries the error
func resolveFallbackDispatch(cmd string, args []string, cwd string) (action string, target []string, hint string) {
	if isBuiltinCommand(cmd) {
		return "builtin", nil, ""
	}

	configPath, _, err := project.Discover(cwd)
	if err != nil {
		if errors.Is(err, project.ErrNotFound) {
			return "unknown", nil, ""
		}
		return "error", nil, err.Error()
	}

	cfg, err := project.Load(configPath)
	if err != nil {
		return "error", nil, err.Error()
	}

	if script, ok := cfg.Scripts[cmd]; ok && strings.TrimSpace(script) != "" {
		if len(args) > 0 {
			target = make([]string, 0, 4+len(args))
			target = append(target, "sh", "-c", script, "--")
			target = append(target, args...)
		} else {
			target = []string{"sh", "-c", script}
		}
		return "script", target, ""
	}

	lower := strings.ToLower(cmd)
	var closest string
	bestDist := 2
	for _, b := range builtinCommands() {
		if strings.HasPrefix(b, "_") || strings.HasPrefix(b, "-") {
			continue
		}
		d := levenshteinDistance(lower, b)
		if d > 0 && d <= 1 && d < bestDist {
			bestDist = d
			closest = b
		}
	}
	if closest != "" {
		return "typo", nil, fmt.Sprintf("Did you mean 'compute %s' or 'compute run -- %s'?", closest, cmd)
	}

	target = make([]string, 0, 1+len(args))
	target = append(target, cmd)
	target = append(target, args...)
	return "run", target, ""
}
