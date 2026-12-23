package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/doctor"
	"github.com/Rashid2G/compute/internal/image"
	"github.com/Rashid2G/compute/internal/network"
	cruntime "github.com/Rashid2G/compute/internal/runtime"
	fcruntime "github.com/Rashid2G/compute/internal/runtime/firecracker"
	podmanruntime "github.com/Rashid2G/compute/internal/runtime/podman"
	qemuruntime "github.com/Rashid2G/compute/internal/runtime/qemu"
	"github.com/Rashid2G/compute/internal/sandbox"
	"github.com/Rashid2G/compute/internal/storage"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/Rashid2G/compute/internal/worker"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/version"
)

func main() {
	if len(os.Args) < 2 {
		printUsage(os.Stderr)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version", "-v", "--version":
		info := version.Get("compute-worker", "Compute Worker")
		fmt.Printf("%s\n\n", info.String())
		fmt.Print(info.Detailed(""))
		fmt.Println()
	case "help", "-h", "--help":
		printUsage(os.Stdout)
	case "check":
		runCheckCommand(os.Args[2:])
	case "init-images":
		runInitImagesCommand(os.Args[2:])
	case "join":
		runJoinCommand(os.Args[2:])
	case "run":
		runWorkerCommand(os.Args[2:])
	case "status":
		runStatusCommand(os.Args[2:])
	case "uninstall":
		runUninstallCommand(os.Args[2:])
	case "rollback-binary":
		runRollbackBinaryCommand(os.Args[2:])
	default:
		printUsage(os.Stderr)
		os.Exit(2)
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "Compute Worker Agent — Firecracker microVM and job executor")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  compute-worker join [flags]            Join a cluster with a one-time token and save credentials")
	fmt.Fprintln(w, "  compute-worker run [flags]             Connect to control plane and execute sandboxes/jobs")
	fmt.Fprintln(w, "  compute-worker status [flags]          Show unified home, enrollment identity, and runtime readiness")
	fmt.Fprintln(w, "  compute-worker check [flags]           Run host KVM/Firecracker/network/image readiness checks")
	fmt.Fprintln(w, "  compute-worker init-images [flags]     Bootstrap base kernel, rootfs, and SSH key")
	fmt.Fprintln(w, "  compute-worker uninstall [flags]       Stop service and cleanly roll back the worker home directory")
	fmt.Fprintln(w, "  compute-worker rollback-binary [flags] Restore previous worker binary backup inside worker home")
	fmt.Fprintln(w, "  compute-worker version                 Show worker binary version")
}

func loadWorkerConfigAllowingMissingCP(path string) (worker.Config, error) {
	c, err := worker.LoadConfig(path)
	if err != nil && err.Error() == "control plane URL is required" {
		return c, nil
	}
	return c, err
}

func runCheckCommand(args []string) {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	configPath := fs.String("config", "", "config file")
	jsonOut := fs.Bool("json", false, "Print the report as JSON")
	imagesDir := fs.String("images-dir", "", "images directory")
	vmsDir := fs.String("vms-dir", "", "VMs working directory")
	stateDir := fs.String("state-dir", "", "worker state directory")
	firecrackerBin := fs.String("firecracker-bin", "", "path to firecracker binary")
	jailer := fs.Bool("jailer", false, "require Firecracker jailer binary")
	jailerSet := false
	jailerBin := fs.String("jailer-bin", "", "path to jailer binary")
	jailerDir := fs.String("jailer-dir", "", "jailer chroot base directory")
	bridge := fs.String("bridge", "", "host sandbox bridge name")
	_ = fs.Parse(args)
	fs.Visit(func(fl *flag.Flag) {
		if fl.Name == "jailer" {
			jailerSet = true
		}
	})

	c, err := loadWorkerConfigAllowingMissingCP(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: invalid configuration: %v\n", err)
		os.Exit(1)
	}
	if *stateDir != "" {
		c.StateDir = *stateDir
		if *vmsDir == "" && strings.TrimSpace(os.Getenv("COMPUTE_VMS_DIR")) == "" {
			c.VMsDir = filepath.Join(c.StateDir, "vms")
		}
	}
	if *imagesDir != "" {
		c.ImagesDir = *imagesDir
		if strings.TrimSpace(os.Getenv("COMPUTE_SSH_KEY_PATH")) == "" {
			c.SSHKeyPath = filepath.Join(c.ImagesDir, "ssh", "id_ed25519")
		}
	}
	if *vmsDir != "" {
		c.VMsDir = *vmsDir
	}
	if *firecrackerBin != "" {
		c.FirecrackerBin = *firecrackerBin
	}
	if jailerSet {
		c.JailerEnabled = *jailer
	}
	if *jailerBin != "" {
		c.JailerBinary = *jailerBin
	}
	if *jailerDir != "" {
		c.JailerBaseDir = *jailerDir
	}
	if *bridge != "" {
		c.BridgeName = *bridge
	}

	report := doctor.RunWorker(workerCheckConfig(c))
	if *jsonOut {
		_ = json.NewEncoder(os.Stdout).Encode(report)
	} else {
		printWorkerDoctorReport(report)
	}
	if !report.OK {
		os.Exit(1)
	}
}

func runInitImagesCommand(args []string) {
	fs := flag.NewFlagSet("init-images", flag.ExitOnError)
	configPath := fs.String("config", "", "config file")
	imagesDir := fs.String("images-dir", "", "images directory")
	kernelName := fs.String("kernel", "", "kernel filename under images-dir")
	rootfsName := fs.String("rootfs", "", "rootfs filename under images-dir")
	sshKeyPath := fs.String("ssh-key", "", "SSH private key path")
	mode := fs.String("mode", "", "bootstrap mode (auto|download|prebuilt|build)")
	_ = fs.Parse(args)

	c, err := loadWorkerConfigAllowingMissingCP(*configPath)
	if err != nil {
		log.Fatalf("[worker] invalid configuration: %v", err)
	}
	if *imagesDir != "" {
		c.ImagesDir = *imagesDir
		if *sshKeyPath == "" && strings.TrimSpace(os.Getenv("COMPUTE_SSH_KEY_PATH")) == "" {
			c.SSHKeyPath = filepath.Join(c.ImagesDir, "ssh", "id_ed25519")
		}
	}
	if *kernelName != "" {
		c.DefaultKernel = *kernelName
	}
	if *rootfsName != "" {
		c.DefaultRootfs = *rootfsName
	}
	if *sshKeyPath != "" {
		c.SSHKeyPath = *sshKeyPath
	}

	bootMode := strings.TrimSpace(*mode)
	if bootMode == "" {
		bootMode = strings.TrimSpace(os.Getenv("COMPUTE_IMAGES_MODE"))
	}
	if bootMode == "" {
		bootMode = image.ModeAuto
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := bootstrapWorkerImages(ctx, c, bootMode); err != nil {
		log.Fatalf("[worker] image initialization failed: %v", err)
	}
}

func executeJoin(ctx context.Context, opts worker.JoinOptions, credsFile, pool string, out io.Writer) (*worker.NodeCredentials, error) {
	creds, err := worker.JoinCluster(ctx, opts)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(pool) != "" && strings.TrimSpace(creds.PoolID) == "" {
		creds.PoolID = strings.TrimSpace(pool)
	}
	if err := worker.SaveCredentials(credsFile, creds); err != nil {
		return nil, err
	}
	if out != nil {
		if creds.PoolID != "" {
			fmt.Fprintf(out, "Joined cluster %s as node %s (id=%s pool=%s). Credentials saved to %s\n",
				creds.ControlPlaneURL, creds.Name, creds.NodeID, creds.PoolID, credsFile)
		} else {
			fmt.Fprintf(out, "Joined cluster %s as node %s (id=%s). Credentials saved to %s\n",
				creds.ControlPlaneURL, creds.Name, creds.NodeID, credsFile)
		}
	}
	return creds, nil
}

func applyCredentialsToConfig(c *worker.Config, explicitName bool) error {
	if strings.TrimSpace(c.CredentialsFile) == "" {
		return nil
	}
	creds, err := worker.LoadCredentials(c.CredentialsFile)
	if err != nil {
		return err
	}
	if strings.TrimSpace(c.ControlPlaneURL) == "" {
		c.ControlPlaneURL = creds.ControlPlaneURL
	}
	if strings.TrimSpace(c.WorkerID) == "" {
		c.WorkerID = creds.NodeID
	}
	if (!explicitName || strings.TrimSpace(c.Name) == "") && strings.TrimSpace(creds.Name) != "" {
		c.Name = creds.Name
	}
	if strings.TrimSpace(c.PoolID) == "" {
		c.PoolID = creds.PoolID
	}
	if strings.TrimSpace(c.Token) == "" {
		c.Token = creds.Credential
	}
	if strings.TrimSpace(c.CACertPath) == "" && strings.TrimSpace(creds.CACertPath) != "" {
		c.CACertPath = strings.TrimSpace(creds.CACertPath)
	}
	return nil
}

func runJoinCommand(args []string) {
	defaultHome := strings.TrimSpace(os.Getenv("COMPUTE_WORKER_HOME"))
	defaultCreds := strings.TrimSpace(os.Getenv("COMPUTE_CREDENTIALS_FILE"))
	f := flag.NewFlagSet("join", flag.ExitOnError)
	homeDir := f.String("home", defaultHome, "unified worker home directory (default /opt/compute-worker)")
	cp := f.String("control-plane", os.Getenv("COMPUTE_CONTROL_PLANE"), "control plane URL")
	token := f.String("token", os.Getenv("COMPUTE_JOIN_TOKEN"), "one-time join token (defaults to COMPUTE_JOIN_TOKEN)")
	name := f.String("name", os.Getenv("COMPUTE_WORKER_NAME"), "worker node name")
	pool := f.String("pool", os.Getenv("COMPUTE_POOL_ID"), "pool ID")
	credsFile := f.String("creds-file", defaultCreds, "path to persist node credentials JSON")
	caCert := f.String("cacert", os.Getenv("COMPUTE_CA_CERT"), "path to custom CA certificate bundle")
	runtimesFlag := f.String("runtimes", os.Getenv("COMPUTE_RUNTIMES"), "comma-separated runtimes to advertise (auto, firecracker, qemu, podman)")
	firecrackerBin := f.String("firecracker-bin", os.Getenv("COMPUTE_FIRECRACKER_BIN"), "path to firecracker binary")
	jailer := f.Bool("jailer", false, "report jailer enabled capability")
	wgPubKey := f.String("wg-public-key", "", "WireGuard public key (optional)")
	wgEndpoint := f.String("wg-endpoint", "", "WireGuard endpoint host:port (optional)")
	runAfter := f.Bool("run", false, "immediately start the worker after joining")
	_ = f.Parse(args)

	if strings.TrimSpace(*credsFile) == "" {
		if strings.TrimSpace(*homeDir) != "" {
			*credsFile = worker.ResolveHomeLayout(*homeDir).CredentialsFile
		} else {
			*credsFile = worker.ResolveHomeLayout(worker.DefaultWorkerHome).CredentialsFile
		}
	}

	if strings.TrimSpace(*cp) == "" {
		log.Fatal("[worker] --control-plane (or COMPUTE_CONTROL_PLANE) is required")
	}
	if strings.TrimSpace(*token) == "" {
		log.Fatal("[worker] --token (or COMPUTE_JOIN_TOKEN) is required")
	}
	parsedRuntimes, err := worker.ParseRuntimes(*runtimesFlag)
	if err != nil {
		log.Fatalf("[worker] invalid --runtimes: %v", err)
	}
	detectedRuntimes := worker.FilterRuntimes(worker.DetectRuntimes(*firecrackerBin, *jailer), parsedRuntimes)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	creds, err := executeJoin(ctx, worker.JoinOptions{
		ControlPlaneURL: *cp,
		JoinToken:       *token,
		Name:            *name,
		Runtimes:        detectedRuntimes,
		CACertPath:      *caCert,
		WGPublicKey:     *wgPubKey,
		WGEndpoint:      *wgEndpoint,
		FirecrackerBin:  *firecrackerBin,
		JailerEnabled:   *jailer,
	}, *credsFile, *pool, os.Stdout)
	if err != nil {
		log.Fatalf("[worker] join failed: %v", err)
	}

	if *runAfter {
		runArgs := []string{"--creds-file", *credsFile}
		if strings.TrimSpace(*caCert) != "" {
			runArgs = append(runArgs, "--cacert", *caCert)
		}
		if strings.TrimSpace(*runtimesFlag) != "" {
			runArgs = append(runArgs, "--runtimes", *runtimesFlag)
		}
		if strings.TrimSpace(creds.PoolID) != "" {
			runArgs = append(runArgs, "--pool", creds.PoolID)
		}
		if strings.TrimSpace(*name) != "" {
			runArgs = append(runArgs, "--name", *name)
		}
		if strings.TrimSpace(*firecrackerBin) != "" {
			runArgs = append(runArgs, "--firecracker-bin", *firecrackerBin)
		}
		if *jailer {
			runArgs = append(runArgs, "--jailer")
		}
		runWorkerCommand(runArgs)
	}
}

func runWorkerCommand(args []string) {
	f := flag.NewFlagSet("run", flag.ExitOnError)
	homeDir := f.String("home", "", "unified worker home directory (stores bin, config, data, and images in one place)")
	configPath := f.String("config", "", "config file")
	cp := f.String("control-plane", "", "control plane URL")
	token := f.String("token", "", "worker token")
	credsFile := f.String("creds-file", "", "path to persisted node credentials JSON")
	caCert := f.String("cacert", "", "path to custom CA certificate bundle")
	name := f.String("name", "", "worker name")
	pool := f.String("pool", "", "pool ID")
	runtimesFlag := f.String("runtimes", "", "comma-separated runtimes to advertise (auto, firecracker, qemu, podman)")
	maxVCPUs := f.Int("max-vcpus", 0, "maximum vCPUs to allocate on this worker")
	maxMemoryMB := f.Int("max-memory-mb", 0, "maximum memory MB to allocate on this worker")
	maxDiskMB := f.Int("max-disk-mb", 0, "maximum disk MB to allocate on this worker")
	healthListen := f.String("health-listen", "", "HTTP health probe listen address (empty/- disables)")
	jailer := f.Bool("jailer", false, "run Firecracker under jailer")
	jailerSet := false
	jailerBin := f.String("jailer-bin", "", "path to jailer binary")
	jailerDir := f.String("jailer-dir", "", "jailer chroot base directory")
	autoInitImages := f.Bool("auto-init-images", false, "bootstrap missing kernel/rootfs/SSH key on startup")
	autoInitSet := false
	imagesDir := f.String("images-dir", "", "images directory")
	vmsDir := f.String("vms-dir", "", "VMs working directory")
	stateDir := f.String("state-dir", "", "worker state directory")
	firecrackerBin := f.String("firecracker-bin", "", "path to firecracker binary")
	bridge := f.String("bridge", "", "host sandbox bridge name")
	networkMode := f.String("network-mode", "", "sandbox network mode (nat|bridge|nic|wired)")
	hostControl := f.String("host-control", "", "post-enrollment host control mode (full|provision-only|off)")
	_ = f.Parse(args)
	healthListenSet := false
	nameSet := strings.TrimSpace(os.Getenv("COMPUTE_WORKER_NAME")) != ""
	f.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "jailer":
			jailerSet = true
		case "auto-init-images":
			autoInitSet = true
		case "health-listen":
			healthListenSet = true
		case "name":
			nameSet = true
		}
	})

	c, e := worker.LoadConfig(*configPath)
	if *homeDir != "" {
		c.HomeDir = *homeDir
		c.ApplyHomeDefaults()
	}
	if e != nil && *cp == "" && *credsFile == "" && c.CredentialsFile == "" {
		log.Fatal(e)
	}
	if *cp != "" {
		c.ControlPlaneURL = *cp
	}
	if *token != "" {
		c.Token = *token
	}
	if *credsFile != "" {
		c.CredentialsFile = *credsFile
	}
	if *caCert != "" {
		c.CACertPath = *caCert
	}
	if *name != "" {
		c.Name = *name
	}
	if *pool != "" {
		c.PoolID = *pool
	}
	if *runtimesFlag != "" {
		parsedRuntimes, err := worker.ParseRuntimes(*runtimesFlag)
		if err != nil {
			log.Fatalf("[worker] invalid --runtimes: %v", err)
		}
		c.Runtimes = parsedRuntimes
	}
	if err := applyCredentialsToConfig(&c, nameSet); err != nil {
		log.Fatalf("[worker] failed to load credentials: %v", err)
	}
	if strings.TrimSpace(c.ControlPlaneURL) == "" {
		log.Fatal("control plane URL is required (set --control-plane, COMPUTE_CONTROL_PLANE, or --creds-file)")
	}
	if *maxVCPUs > 0 {
		c.MaxVCPUs = *maxVCPUs
	}
	if *maxMemoryMB > 0 {
		c.MaxMemoryMB = *maxMemoryMB
	}
	if *maxDiskMB > 0 {
		c.MaxDiskMB = *maxDiskMB
	}
	if healthListenSet {
		c.HealthListen = *healthListen
	}
	if jailerSet {
		c.JailerEnabled = *jailer
	}
	if *jailerBin != "" {
		c.JailerBinary = *jailerBin
	}
	if *jailerDir != "" {
		c.JailerBaseDir = *jailerDir
	}
	if autoInitSet {
		c.AutoInitImages = *autoInitImages
	}
	if *stateDir != "" {
		c.StateDir = *stateDir
		if *vmsDir == "" && strings.TrimSpace(os.Getenv("COMPUTE_VMS_DIR")) == "" {
			c.VMsDir = filepath.Join(c.StateDir, "vms")
		}
	}
	if *imagesDir != "" {
		c.ImagesDir = *imagesDir
		if strings.TrimSpace(os.Getenv("COMPUTE_SSH_KEY_PATH")) == "" {
			c.SSHKeyPath = filepath.Join(c.ImagesDir, "ssh", "id_ed25519")
		}
	}
	if *vmsDir != "" {
		c.VMsDir = *vmsDir
	}
	if *firecrackerBin != "" {
		c.FirecrackerBin = *firecrackerBin
	}
	if *bridge != "" {
		c.BridgeName = *bridge
	}
	if *networkMode != "" {
		c.NetworkMode = *networkMode
	}
	if *hostControl != "" {
		norm, err := worker.NormalizeHostControlMode(*hostControl)
		if err != nil {
			log.Fatalf("[worker] %v", err)
		}
		c.HostControlMode = norm
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// Support zero-touch Docker Compose / container startup with COMPUTE_JOIN_TOKEN:
	// reuse persisted state-dir credentials on restart, or perform one-time join
	// automatically on first boot.
	if c.Token == "" && c.CredentialsFile == "" && !c.AllowLocalExec {
		stateCreds := filepath.Join(c.StateDir, "credentials.json")
		if _, statErr := os.Stat(stateCreds); statErr == nil {
			c.CredentialsFile = stateCreds
		} else if joinToken := strings.TrimSpace(os.Getenv("COMPUTE_JOIN_TOKEN")); joinToken != "" {
			if strings.TrimSpace(c.ControlPlaneURL) == "" {
				log.Fatal("[worker] COMPUTE_CONTROL_PLANE (or --control-plane) is required when using COMPUTE_JOIN_TOKEN")
			}
			creds, joinErr := executeJoin(ctx, worker.JoinOptions{
				ControlPlaneURL: c.ControlPlaneURL,
				JoinToken:       joinToken,
				Name:            c.Name,
				Runtimes:        worker.FilterRuntimes(worker.DetectRuntimes(c.FirecrackerBin, c.JailerEnabled), c.Runtimes),
				CACertPath:      c.CACertPath,
				FirecrackerBin:  c.FirecrackerBin,
				JailerEnabled:   c.JailerEnabled,
			}, stateCreds, c.PoolID, os.Stdout)
			if joinErr != nil {
				log.Fatalf("[worker] auto-join with COMPUTE_JOIN_TOKEN failed: %v", joinErr)
			}
			c.CredentialsFile = stateCreds
			if c.PoolID == "" && strings.TrimSpace(creds.PoolID) != "" {
				c.PoolID = creds.PoolID
			}
		}
	}

	if c.Token == "" && c.CredentialsFile == "" && !c.AllowLocalExec {
		log.Fatal("credentials are required: run `compute-worker join` (or pass --creds-file), set COMPUTE_JOIN_TOKEN, or set COMPUTE_WORKER_TOKEN")
	}

	client := &worker.Client{Config: c}
	var (
		runtimeMu      sync.Mutex
		runtimeCleanup func()
		runtimeReady   bool
		runtimeErrMsg  string
	)
	defer func() {
		runtimeMu.Lock()
		fn := runtimeCleanup
		runtimeMu.Unlock()
		if fn != nil {
			fn()
		}
	}()

	initRuntime := func(initCtx context.Context) error {
		runtimeMu.Lock()
		defer runtimeMu.Unlock()
		if runtimeReady && client.VMManager != nil {
			return nil
		}
		if c.AutoInitImages {
			bootMode := strings.TrimSpace(os.Getenv("COMPUTE_IMAGES_MODE"))
			if bootMode == "" {
				bootMode = image.ModeAuto
			}
			if err := bootstrapWorkerImages(initCtx, c, bootMode); err != nil {
				runtimeReady = false
				runtimeErrMsg = fmt.Sprintf("auto-init-images failed: %v", err)
				return err
			}
		}
		supervisor, cleanup, err := newMicroVMSupervisor(ctx, c)
		if err != nil {
			runtimeReady = false
			runtimeErrMsg = err.Error()
			return err
		}
		client.Supervisor = supervisor
		client.VMManager = supervisor.VMManager()
		client.SandboxService = supervisor.SandboxService()
		runtimeCleanup = cleanup
		runtimeReady = true
		runtimeErrMsg = ""
		return nil
	}

	if c.AllowLocalExec {
		log.Printf("[worker] WARNING: COMPUTE_WORKER_ALLOW_LOCAL_EXEC=true runs assignments with the host shell. Use only for development; sandbox isolation is disabled.")
		client.Supervisor = worker.NewLocalSandboxSupervisor(c.StateDir)
		runtimeReady = true
	} else {
		// Connect-first architecture: attempt to initialize the local microVM
		// runtime, but never block or crash-loop enrollment/connection if host
		// dependencies (KVM, Firecracker, nftables, images) are not installed
		// yet. The control plane can probe, shell into, and provision the host
		// immediately, and ReinitRuntime activates microVMs automatically once
		// dependencies are ready.
		if err := initRuntime(ctx); err != nil {
			log.Printf("[worker] connect-first mode: microVM runtime deferred (%v); connecting to control plane for remote setup/provisioning", err)
		}
		client.ReinitRuntime = initRuntime
		client.RuntimeReady = func() (bool, string) {
			runtimeMu.Lock()
			ready, errMsg := runtimeReady, runtimeErrMsg
			vmMgr := client.VMManager
			runtimeMu.Unlock()
			if !ready {
				return false, errMsg
			}
			if vmMgr != nil {
				if storMgr := vmMgr.GetStorageManager(); storMgr != nil {
					if rootfs := storMgr.GetBaseRootfsPath(); rootfs != "" {
						if _, err := os.Stat(rootfs); err != nil {
							return false, fmt.Sprintf("base rootfs image missing at %s", rootfs)
						}
					}
					if kernel := storMgr.GetBaseKernelPath(); kernel != "" {
						if _, err := os.Stat(kernel); err != nil {
							return false, fmt.Sprintf("base kernel image missing at %s", kernel)
						}
					}
				}
			}
			return true, ""
		}
	}

	client.OnUninstall = func(uCtx context.Context, req api.WorkerHostUninstallRequest) error {
		home := strings.TrimSpace(c.HomeDir)
		if home == "" {
			home = worker.DefaultWorkerHome
		}
		log.Printf("[worker] scheduling detached remote rollback/uninstall for home=%s keep_data=%t", home, req.KeepData)
		return worker.ScheduleDetachedUninstall(uCtx, worker.UninstallOptions{
			HomeDir:     home,
			KeepData:    req.KeepData,
			PurgeLegacy: req.PurgeLegacy,
		})
	}

	stopHealth := startWorkerHealthServer(ctx, c.HealthListen, client)
	defer stopHealth()

	if e = client.Run(ctx); e != nil && ctx.Err() == nil {
		if errors.Is(e, worker.ErrWorkerRevoked) {
			log.Printf("[worker] exiting cleanly after credential revocation")
			return
		}
		log.Fatal(e)
	}
}

func runStatusCommand(args []string) {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	homeDir := fs.String("home", os.Getenv("COMPUTE_WORKER_HOME"), "unified worker home directory")
	jsonOut := fs.Bool("json", false, "output status as JSON")
	_ = fs.Parse(args)

	layout := worker.ResolveHomeLayout(*homeDir)
	manifest, _ := worker.LoadManifest(layout.ManifestFile)
	credsPath := layout.CredentialsFile
	if _, err := os.Stat(credsPath); err != nil {
		if _, legErr := os.Stat(worker.DefaultCredentialsFile); legErr == nil {
			credsPath = worker.DefaultCredentialsFile
		}
	}
	creds, _ := worker.LoadCredentials(credsPath)
	runtimes := worker.DetectRuntimes(layout.FirecrackerBin, false)

	statusObj := map[string]any{
		"home_dir":         layout.HomeDir,
		"binary_path":      layout.BinaryPath,
		"credentials_file": credsPath,
		"enrolled":         creds != nil,
		"runtimes":         runtimes,
	}
	if creds != nil {
		statusObj["node_id"] = creds.NodeID
		statusObj["name"] = creds.Name
		statusObj["pool_id"] = creds.PoolID
		statusObj["control_plane_url"] = creds.ControlPlaneURL
		statusObj["joined_at"] = creds.JoinedAt
	}
	if manifest != nil {
		statusObj["manifest"] = manifest
	}

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(statusObj)
		return
	}
	fmt.Printf("Compute Worker Status\n")
	fmt.Printf("  Home:        %s\n", layout.HomeDir)
	fmt.Printf("  Binary:      %s\n", layout.BinaryPath)
	fmt.Printf("  Credentials: %s\n", credsPath)
	if creds != nil {
		fmt.Printf("  Enrolled:    yes (id=%s name=%s pool=%s)\n", creds.NodeID, creds.Name, creds.PoolID)
		fmt.Printf("  ControlPlane:%s\n", creds.ControlPlaneURL)
	} else {
		fmt.Printf("  Enrolled:    no\n")
	}
	fmt.Printf("  Runtimes:\n")
	for name, rt := range runtimes {
		state := "unavailable"
		if rt.Available {
			state = "available"
			if rt.Version != "" {
				state += " (" + rt.Version + ")"
			}
		} else if rt.ReasonUnavailable != "" {
			state += " (" + rt.ReasonUnavailable + ")"
		}
		fmt.Printf("    - %-12s %s\n", name, state)
	}
}

func runUninstallCommand(args []string) {
	fs := flag.NewFlagSet("uninstall", flag.ExitOnError)
	homeDir := fs.String("home", os.Getenv("COMPUTE_WORKER_HOME"), "unified worker home directory (default /opt/compute-worker)")
	keepData := fs.Bool("keep-data", false, "preserve <home>/data (SQLite state, VMs, and base images)")
	purgeLegacy := fs.Bool("purge-legacy", false, "also remove legacy /etc/compute-worker and /var/lib/compute-worker paths")
	yes := fs.Bool("yes", false, "skip confirmation prompt")
	jsonOut := fs.Bool("json", false, "output result as JSON")
	_ = fs.Parse(args)

	layout := worker.ResolveHomeLayout(*homeDir)
	if !*yes {
		fmt.Fprintf(os.Stderr, "This will stop compute-worker.service and remove %s (keep_data=%t). Re-run with --yes to confirm.\n", layout.HomeDir, *keepData)
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := worker.UninstallHome(ctx, worker.UninstallOptions{
		HomeDir:     layout.HomeDir,
		KeepData:    *keepData,
		PurgeLegacy: *purgeLegacy,
	})
	if err != nil {
		log.Fatalf("[worker] uninstall failed: %v", err)
	}
	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
		return
	}
	fmt.Printf("Uninstalled Compute Worker from %s\n", res.HomeDir)
	if res.ServiceStopped {
		fmt.Println("  - Stopped and disabled compute-worker.service")
	}
	if res.UnitRemoved {
		fmt.Println("  - Removed systemd unit")
	}
	if res.SymlinkRemoved {
		fmt.Println("  - Removed /usr/local/bin/compute-worker symlink")
	}
	if res.KeptDataDir != "" {
		fmt.Printf("  - Preserved data directory: %s\n", res.KeptDataDir)
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(os.Stderr, "  warning: %s\n", w)
	}
}

func runRollbackBinaryCommand(args []string) {
	fs := flag.NewFlagSet("rollback-binary", flag.ExitOnError)
	homeDir := fs.String("home", os.Getenv("COMPUTE_WORKER_HOME"), "unified worker home directory (default /opt/compute-worker)")
	_ = fs.Parse(args)

	restored, err := worker.RollbackBinary(*homeDir)
	if err != nil {
		log.Fatalf("[worker] rollback-binary failed: %v", err)
	}
	fmt.Printf("Restored previous worker binary at %s\n", restored)
}

func bootstrapWorkerImages(ctx context.Context, c worker.Config, mode string) error {
	_, qemuErr := exec.LookPath("qemu-system-x86_64")
	if qemuErr != nil {
		_, qemuErr = exec.LookPath("qemu-system-aarch64")
	}
	skipCloud := strings.TrimSpace(os.Getenv("COMPUTE_SKIP_CLOUDIMG"))
	forceCloud := strings.TrimSpace(os.Getenv("COMPUTE_INCLUDE_CLOUDIMG"))
	includeCloudImg := qemuErr == nil && !strings.EqualFold(skipCloud, "true") && skipCloud != "1"
	if strings.EqualFold(forceCloud, "true") || forceCloud == "1" {
		includeCloudImg = true
	}
	res, err := image.Bootstrap(ctx, image.BootstrapOptions{
		Mode:            mode,
		ManifestURL:     os.Getenv("COMPUTE_IMAGE_MANIFEST_URL"),
		ImagesDir:       c.ImagesDir,
		KernelName:      c.DefaultKernel,
		RootfsName:      c.DefaultRootfs,
		SSHKeyPath:      c.SSHKeyPath,
		KernelSrc:       os.Getenv("COMPUTE_KERNEL_SRC"),
		KernelURL:       os.Getenv("COMPUTE_KERNEL_URL"),
		KernelSHA256:    os.Getenv("COMPUTE_KERNEL_SHA256"),
		IncludeCloudImg: includeCloudImg,
		CloudImgSrc:     strings.TrimSpace(os.Getenv("COMPUTE_CLOUDIMG_SRC")),
		CloudImgURL:     strings.TrimSpace(os.Getenv("COMPUTE_CLOUDIMG_URL")),
		CloudImgSHA256:  strings.TrimSpace(os.Getenv("COMPUTE_CLOUDIMG_SHA256")),
		Logf: func(format string, args ...any) {
			log.Printf("[worker-images] "+format, args...)
		},
	})
	if err != nil {
		return err
	}
	log.Printf("[worker-images] ready mode=%s kernel=%s rootfs=%s ssh_key=%s", res.State.Mode, res.State.Kernel.File, res.State.Rootfs.File, res.KeyPath)
	return nil
}

func workerCheckConfig(c worker.Config) doctor.WorkerCheckConfig {
	stateDir := c.StateDir
	if stateDir == "" {
		stateDir = "/var/lib/compute-worker"
	}
	imagesDir := c.ImagesDir
	if imagesDir == "" {
		imagesDir = "/var/lib/compute/images"
	}
	vmsDir := c.VMsDir
	if vmsDir == "" {
		vmsDir = filepath.Join(stateDir, "vms")
	}
	sshKeyPath := c.SSHKeyPath
	if sshKeyPath == "" {
		sshKeyPath = filepath.Join(imagesDir, "ssh", "id_ed25519")
	}
	bridge := c.BridgeName
	if bridge == "" {
		bridge = "mft3br0"
	}
	return doctor.WorkerCheckConfig{
		DataDir:        stateDir,
		ImagesDir:      imagesDir,
		VMsDir:         vmsDir,
		DBPath:         filepath.Join(stateDir, "worker.db"),
		FirecrackerBin: c.FirecrackerBin,
		DefaultKernel:  c.DefaultKernel,
		DefaultRootfs:  c.DefaultRootfs,
		SSHKeyPath:     sshKeyPath,
		BridgeName:     bridge,
		JailerEnabled:  c.JailerEnabled,
		JailerBinary:   c.JailerBinary,
	}
}

func printWorkerDoctorReport(report doctor.Report) {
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
	if report.OK {
		fmt.Println("\nAll worker critical checks passed.")
	} else {
		fmt.Println("\nWorker critical checks failed; fix the items above before enrolling.")
	}
}

func isTruthyEnv(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func newWorkerHealthHandler(client *worker.Client) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		var workerID string
		var connected, draining bool
		if client != nil {
			workerID = client.WorkerID()
			connected = client.Connected()
			draining = client.Draining()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":    "ok",
			"worker_id": workerID,
			"connected": connected,
			"draining":  draining,
			"version":   version.Version,
		})
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		var workerID string
		var connected, draining bool
		if client != nil {
			workerID = client.WorkerID()
			connected = client.Connected()
			draining = client.Draining()
		}
		w.Header().Set("Content-Type", "application/json")
		status := "not_ready"
		code := http.StatusServiceUnavailable
		if draining {
			status = "draining"
		} else if connected {
			status = "ready"
			code = http.StatusOK
		}
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":    status,
			"worker_id": workerID,
			"connected": connected,
			"draining":  draining,
			"version":   version.Version,
		})
	})
	return mux
}

func startWorkerHealthServer(ctx context.Context, addr string, client *worker.Client) func() {
	addr = strings.TrimSpace(addr)
	if addr == "" || addr == "-" {
		return func() {}
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           newWorkerHealthHandler(client),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		log.Printf("[worker] health probe listening on http://%s (/healthz, /readyz)", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("[worker] health probe server error on %s: %v", addr, err)
		}
	}()
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	return func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}
}

// newMicroVMSupervisor builds the worker-local database, network, storage and
// VM managers. A worker never shares the control-plane database: it keeps its
// own SQLite state and re-adopts its running microVMs after a restart through
// the VM manager's reconciliation path.
func newMicroVMSupervisor(ctx context.Context, c worker.Config) (*worker.MicroVMSupervisor, func(), error) {
	stateDir := c.StateDir
	if stateDir == "" {
		stateDir = "/var/lib/compute-worker"
	}
	if err := os.MkdirAll(stateDir, 0750); err != nil {
		return nil, nil, fmt.Errorf("create state directory %s: %w", stateDir, err)
	}

	store, err := db.NewStore(filepath.Join(stateDir, "worker.db"))
	if err != nil {
		return nil, nil, fmt.Errorf("open worker database: %w", err)
	}

	netCfg := network.DefaultNATConfig()
	if strings.TrimSpace(c.NetworkMode) != "" {
		netCfg.Mode = network.Mode(strings.ToLower(strings.TrimSpace(c.NetworkMode)))
	}
	if c.BridgeName != "" {
		netCfg.BridgeName = c.BridgeName
	}
	if c.BridgeIP != "" {
		netCfg.BridgeIP = c.BridgeIP
	}
	if c.SubnetCIDR != "" {
		netCfg.SubnetCIDR = c.SubnetCIDR
	}
	if c.GatewayIP != "" {
		netCfg.GatewayIP = c.GatewayIP
	}
	if c.EgressFirewallEnabled != nil {
		netCfg.EgressFirewallEnabled = c.EgressFirewallEnabled
	}
	if len(c.EgressDenyCIDRs) > 0 {
		netCfg.EgressDenyCIDRs = c.EgressDenyCIDRs
	}
	if len(c.EgressAllowCIDRs) > 0 {
		netCfg.EgressAllowCIDRs = c.EgressAllowCIDRs
	}
	if c.BlockHostBridgePorts != nil {
		netCfg.BlockHostBridgePorts = c.BlockHostBridgePorts
	}
	netMgr, err := network.NewManager(netCfg, nil)
	if err != nil {
		_ = store.Close()
		return nil, nil, fmt.Errorf("initialize network manager: %w", err)
	}
	netCtx, netCancel := context.WithTimeout(context.Background(), 15*time.Second)
	err = netMgr.EnsureNetwork(netCtx)
	netCancel()
	if err != nil {
		_ = store.Close()
		return nil, nil, fmt.Errorf("initialize sandbox network: %w", err)
	}

	storMgr, err := storage.NewManager(storage.Config{
		BaseImagesDir: c.ImagesDir,
		VMsDir:        c.VMsDir,
		DefaultKernel: c.DefaultKernel,
		DefaultRootfs: c.DefaultRootfs,
		SSHKeyPath:    c.SSHKeyPath,
		AvailableImages: []storage.ImageProfile{
			{Name: "ubuntu-24", Kernel: c.DefaultKernel, Rootfs: c.DefaultRootfs, Description: "Compute worker base image"},
		},
	})
	if err != nil {
		_ = store.Close()
		return nil, nil, fmt.Errorf("initialize storage manager: %w", err)
	}

	cgroupParent := workerCgroupParent(c)
	vmMgr := vm.NewManager(vm.Config{
		FirecrackerBinary:     c.FirecrackerBin,
		JailerBinary:          c.JailerBinary,
		JailerEnabled:         c.JailerEnabled,
		JailerBaseDir:         c.JailerBaseDir,
		CgroupParent:          cgroupParent,
		CgroupEnforce:         c.CgroupEnforce,
		CgroupDevOverride:     !c.CgroupEnforce,
		ManagedByControlPlane: true,
		Defaults: config.DefaultsConfig{
			VCPUs:      1,
			MemoryMB:   2048,
			DiskSizeMB: config.DefaultDiskSizeMB,
			Image:      "ubuntu-24",
		},
		Resources: config.ResourceLimits{
			MaxTotalVCPUs:    c.MaxVCPUs,
			MaxTotalMemoryMB: c.MaxMemoryMB,
			MaxTotalDiskMB:   int64(c.MaxDiskMB),
		},
	}, store, netMgr, storMgr)

	// Re-adopt microVMs that survived a worker restart, then resume VMs whose
	// desired_running flag remained true.
	reconcileCtx, reconcileCancel := context.WithTimeout(context.Background(), 30*time.Second)
	if _, err := vmMgr.ReconcileAndPrune(reconcileCtx); err != nil {
		log.Printf("[worker] VM reconciliation warning: %v", err)
	}
	vmMgr.StartDesiredVMs(reconcileCtx)
	reconcileCancel()

	vmMgr.StartStatusMonitor(ctx, 3*time.Second)

	cleanup := func() {
		flushCtx, flushCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if flushed := vmMgr.FlushGuestFilesystems(flushCtx); flushed > 0 {
			log.Printf("[worker] flushed filesystems for %d running microVM(s) on shutdown", flushed)
		}
		flushCancel()
		_ = store.Close()
	}

	bootTimeout := time.Duration(c.BootTimeout) * time.Second
	if bootTimeout <= 0 {
		bootTimeout = 90 * time.Second
	}

	fcDrv := fcruntime.NewDriver(fcruntime.Config{
		FirecrackerBin: c.FirecrackerBin,
		JailerBin:      c.JailerBinary,
		ChrootBaseDir:  c.JailerBaseDir,
		UseJailer:      c.JailerEnabled,
		WorkDir:        c.VMsDir,
	})
	qemuDrv := qemuruntime.NewDriver(qemuruntime.Config{
		WorkDir:            c.VMsDir,
		AgentBinaryPath:    findWorkerComputeAgentBinary(c.HomeDir),
		ResolveAgentBinary: func() string { return findWorkerComputeAgentBinary(c.HomeDir) },
	})
	podmanDrv := podmanruntime.New(podmanruntime.Config{
		WorkDir: c.VMsDir,
	})
	sandboxSvc := sandbox.NewService(cruntime.NewRegistry(fcDrv, qemuDrv, podmanDrv))

	// Reconcile driver-managed sandboxes (Podman, QEMU) persisted in worker.db
	// against their runtime drivers before reporting state to the control plane.
	drvRecCtx, drvRecCancel := context.WithTimeout(context.Background(), 30*time.Second)
	if updated, err := (&worker.Client{Config: c}).ReconcileDriverSandboxes(drvRecCtx, vmMgr, sandboxSvc); err != nil {
		log.Printf("[worker] driver sandbox reconciliation warning: %v", err)
	} else if updated > 0 {
		log.Printf("[worker] reconciled %d driver-managed sandbox record(s)", updated)
	}
	drvRecCancel()

	sup := worker.NewMicroVMSupervisor(vmMgr, bootTimeout)
	sup.SetSandboxService(sandboxSvc)
	return sup, cleanup, nil
}

func findWorkerComputeAgentBinary(homeDir string) string {
	var candidates []string
	if strings.TrimSpace(homeDir) != "" {
		candidates = append(candidates, filepath.Join(strings.TrimSpace(homeDir), "bin", "compute-agent"))
	}
	candidates = append(candidates, "/usr/local/bin/compute-agent", "/usr/bin/compute-agent")
	if exe, err := os.Executable(); err == nil {
		candidates = append([]string{filepath.Join(filepath.Dir(exe), "compute-agent")}, candidates...)
	}
	for _, p := range candidates {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

// workerCgroupParent returns the configured cgroup v2 parent directory or derives
// an isolated per-worker cgroup directory so multiple workers on one host never collide.
func workerCgroupParent(c worker.Config) string {
	if parent := strings.TrimSpace(c.CgroupParent); parent != "" {
		return parent
	}
	return "/sys/fs/cgroup/compute-worker-" + sanitizeWorkerCgroupSuffix(c.Name)
}

func sanitizeWorkerCgroupSuffix(name string) string {
	name = strings.TrimSpace(name)
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	res := strings.Trim(b.String(), ".-")
	if res == "" || res == "." || res == ".." {
		return "default"
	}
	return res
}
