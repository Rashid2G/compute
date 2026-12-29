// Command compute-worker is the thin standalone Compute node daemon.
//
// It runs the exact same nodeagent engine as `computed --mode all-in-one`,
// connecting outbound via yamux-over-WebSocket so spare laptops, mini-PCs, and
// cloud VMs can join a cluster behind NAT/Tailscale with zero inbound ports.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"golang.org/x/sync/errgroup"

	"github.com/Rashid2G/compute/internal/cni"
	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/cri"
	"github.com/Rashid2G/compute/internal/cri/firecracker"
	"github.com/Rashid2G/compute/internal/cri/podman"
	"github.com/Rashid2G/compute/internal/cri/qemu"
	"github.com/Rashid2G/compute/internal/csi"
	"github.com/Rashid2G/compute/internal/doctor"
	"github.com/Rashid2G/compute/internal/janitor"
	"github.com/Rashid2G/compute/internal/nodeagent"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/version"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "--version", "-version":
			fmt.Printf("compute-worker %s (%s)\n", version.Version, version.GitCommit)
			return
		case "doctor":
			cfg, err := parseFlags(os.Args[2:], false)
			if err != nil {
				fmt.Fprintf(os.Stderr, "compute-worker: %v\n", err)
				os.Exit(2)
			}
			rep := doctor.RunFromNodeConfig(cfg)
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(rep)
			if !rep.OK {
				os.Exit(1)
			}
			return
		}
	}

	cfg, err := parseFlags(os.Args[1:], true)
	if err != nil {
		fmt.Fprintf(os.Stderr, "compute-worker: %v\n", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, cfg); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "compute-worker: %v\n", err)
		os.Exit(1)
	}
}

func parseFlags(args []string, requireServer bool) (config.NodeConfig, error) {
	fs := flag.NewFlagSet("compute-worker", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to JSON config file")
	server := fs.String("server", "", "control-plane WebSocket URL (COMPUTE_SERVER_URL)")
	token := fs.String("token", "", "node enrollment token (COMPUTE_NODE_TOKEN)")
	nodeID := fs.String("node-id", "", "stable node ID (optional)")
	nodeName := fs.String("node-name", "", "human-readable node name")
	pool := fs.String("pool", "", "node pool ID (default default)")
	stateDir := fs.String("state-dir", "", "node state directory")
	labelsRaw := fs.String("labels", "", "comma-separated key=value labels")
	wgEndpoint := fs.String("wireguard-endpoint", "", "advertised WireGuard UDP endpoint (host:port)")
	noCNI := fs.Bool("no-cni", false, "disable host CNI/nftables mutation")
	logLevel := fs.String("log-level", "", "log level: debug, info, warn, error")
	logFormat := fs.String("log-format", "", "log format: json or text")

	if err := fs.Parse(args); err != nil {
		return config.NodeConfig{}, err
	}

	cfg, err := config.LoadNodeConfig(*configPath)
	if err != nil {
		return cfg, err
	}
	if *server != "" {
		cfg.ServerURL = *server
	}
	if *token != "" {
		cfg.Token = *token
	}
	if *nodeID != "" {
		cfg.NodeID = *nodeID
	}
	if *nodeName != "" {
		cfg.NodeName = *nodeName
	}
	if *pool != "" {
		cfg.PoolID = *pool
	}
	if *stateDir != "" {
		cfg.StateDir = *stateDir
		cfg.PodmanStorageDir = filepath.Join(*stateDir, "podman")
	}
	if *labelsRaw != "" {
		parsed, err := config.ParseLabels(*labelsRaw)
		if err != nil {
			return cfg, err
		}
		cfg.Labels = parsed
	}
	if *wgEndpoint != "" {
		cfg.WireGuardEndpoint = *wgEndpoint
	}
	if *noCNI {
		cfg.NoCNI = true
	}
	if *logLevel != "" {
		cfg.LogLevel = *logLevel
	}
	if *logFormat != "" {
		cfg.LogFormat = *logFormat
	}
	if requireServer {
		if err := cfg.ValidateStandalone(); err != nil {
			return cfg, err
		}
	}
	return cfg, nil
}

func buildAgent(cfg config.NodeConfig, logger *slog.Logger, metrics *telemetry.ComputeMetrics) (*nodeagent.Agent, error) {
	if err := os.MkdirAll(cfg.StateDir, 0o750); err != nil {
		return nil, fmt.Errorf("create state dir %s: %w", cfg.StateDir, err)
	}

	nodeID := cfg.NodeID
	if nodeID == "" {
		nodeID = "nod_" + cfg.NodeName
	}

	reg := cri.NewRegistry()
	_ = reg.Register(firecracker.NewDriver(firecracker.Config{
		BinaryPath: cfg.FirecrackerBin,
		StateDir:   cfg.StateDir,
		CgroupRoot: cfg.CgroupRoot,
	}))
	_ = reg.Register(qemu.NewDriver(qemu.Config{
		BinaryPath: cfg.QEMUBin,
		StateDir:   cfg.StateDir,
		CgroupRoot: cfg.CgroupRoot,
	}))
	_ = reg.Register(podman.NewDriver(podman.Config{
		BinaryPath: cfg.PodmanBin,
		StateDir:   cfg.StateDir,
		StorageDir: cfg.PodmanStorageDir,
	}))

	artCache, err := csi.NewArtifactCache(cfg.StateDir)
	if err != nil {
		return nil, fmt.Errorf("artifact cache: %w", err)
	}
	ext4Driver, err := csi.NewLocalExt4Driver(cfg.StateDir)
	if err != nil {
		return nil, fmt.Errorf("local-ext4 driver: %w", err)
	}
	volMgr := csi.NewVolumeManager()
	_ = volMgr.RegisterDriver(ext4Driver)
	_ = volMgr.RegisterStorageClass("local-ext4", ext4Driver.Name())

	var cniMgr *cni.Manager
	if !cfg.NoCNI && os.Geteuid() == 0 {
		m, err := cni.NewManager(cni.ManagerConfig{
			StateDir:     cfg.StateDir,
			NodeID:       nodeID,
			DisableDNS:   cfg.NoDNS,
			DNSUpstreams: cfg.DNSUpstreams,
		})
		if err != nil {
			logger.Warn("CNI unavailable; continuing without host networking", slog.String("error", err.Error()))
		} else {
			cniMgr = m
		}
	} else {
		logger.Info("compute-worker running without CNI host mutation", slog.Bool("no_cni", cfg.NoCNI))
	}

	jan := janitor.NewHostJanitor(janitor.Config{
		SandboxesDir:   filepath.Join(cfg.StateDir, "sandboxes"),
		CgroupSliceDir: cfg.CgroupRoot,
		Logger:         logger,
	})

	agent := nodeagent.New(nodeagent.Config{
		NodeID:            nodeID,
		NodeName:          cfg.NodeName,
		PoolID:            cfg.PoolID,
		Labels:            cfg.Labels,
		StateDir:          cfg.StateDir,
		ControlPlaneURL:   cfg.ServerURL,
		Token:             cfg.Token,
		HostUplinkIface:   cfg.HostUplinkIface,
		WireGuardEndpoint: cfg.WireGuardEndpoint,
		ArtifactBaseURL:   cfg.ArtifactBaseURL,
		AgentVersion:      version.Version,
	})
	agent.CRI = reg
	agent.CNI = cniMgr
	agent.Artifacts = artCache
	agent.Volumes = volMgr
	agent.Janitor = jan
	agent.Logger = logger
	agent.Metrics = metrics
	return agent, nil
}

func run(ctx context.Context, cfg config.NodeConfig) error {
	logger := telemetry.NewLogger(telemetry.LogConfig{
		Format: cfg.LogFormat,
		Level:  cfg.LogLevel,
	})
	reg := telemetry.NewRegistry()
	metrics := telemetry.NewComputeMetrics(reg)

	agent, err := buildAgent(cfg, logger, metrics)
	if err != nil {
		return err
	}

	logger.Info("compute-worker starting",
		slog.String("node_id", agent.Config.NodeID),
		slog.String("node_name", cfg.NodeName),
		slog.String("pool", cfg.PoolID),
		slog.String("server", cfg.ServerURL))

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		return agent.Run(gctx)
	})
	return g.Wait()
}
