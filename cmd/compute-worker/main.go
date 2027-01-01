// Command compute-worker is the thin standalone Compute node daemon.
//
// It runs the exact same nodeagent engine as `computed --mode all-in-one`,
// connecting outbound via yamux-over-WebSocket so spare laptops, mini-PCs, and
// cloud VMs can join a cluster behind NAT/Tailscale with zero inbound ports.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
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
	"github.com/Rashid2G/compute/internal/store"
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
	caCert := fs.String("ca-cert", "", "path to custom TLS CA certificate bundle (COMPUTE_CA_CERT)")
	noCNI := fs.Bool("no-cni", false, "disable host CNI/nftables mutation")
	logLevel := fs.String("log-level", "", "log level: debug, info, warn, error")
	logFormat := fs.String("log-format", "", "log format: json or text")

	if err := fs.Parse(args); err != nil {
		return config.NodeConfig{}, err
	}
	if fs.NArg() > 0 {
		return config.NodeConfig{}, fmt.Errorf("unexpected argument %q (known subcommands: version, doctor)", fs.Arg(0))
	}

	cfg, err := config.LoadNodeConfig(*configPath)
	if err != nil {
		return cfg, err
	}
	if *server != "" {
		cfg.ServerURL = *server
	}
	if cfg.ServerURL != "" {
		normalized, nErr := normalizeServerURL(cfg.ServerURL)
		if nErr != nil {
			return cfg, nErr
		}
		cfg.ServerURL = normalized
	}
	if *caCert != "" {
		_ = os.Setenv("COMPUTE_CA_CERT", *caCert)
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

func normalizeServerURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid server URL %q", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("unsupported server URL scheme %q (expected ws, wss, http, or https)", u.Scheme)
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/api/v1/nodelink"
	}
	return u.String(), nil
}

func loadTLSConfigFromEnv() (*tls.Config, error) {
	caPath := strings.TrimSpace(os.Getenv("COMPUTE_CA_CERT"))
	if caPath == "" {
		return nil, nil
	}
	pemBytes, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("read COMPUTE_CA_CERT %s: %w", caPath, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("no valid PEM certificates found in %s", caPath)
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pool,
	}, nil
}

func loadOrCreateNodeID(stateDir, explicit string) (string, error) {
	if id := strings.TrimSpace(explicit); id != "" {
		return id, nil
	}
	idPath := filepath.Join(stateDir, "node_id")
	if data, err := os.ReadFile(idPath); err == nil {
		if id := strings.TrimSpace(string(data)); id != "" {
			return id, nil
		}
	}
	id := store.NewNodeID()
	if err := os.WriteFile(idPath, []byte(id+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("persist node_id at %s: %w", idPath, err)
	}
	return id, nil
}

func buildAgent(cfg config.NodeConfig, logger *slog.Logger, metrics *telemetry.ComputeMetrics) (*nodeagent.Agent, error) {
	if err := os.MkdirAll(cfg.StateDir, 0o750); err != nil {
		return nil, fmt.Errorf("create state dir %s: %w", cfg.StateDir, err)
	}

	nodeID, err := loadOrCreateNodeID(cfg.StateDir, cfg.NodeID)
	if err != nil {
		return nil, err
	}

	tlsCfg, err := loadTLSConfigFromEnv()
	if err != nil {
		return nil, err
	}

	artifactBaseURL := strings.TrimSpace(cfg.ArtifactBaseURL)
	if artifactBaseURL == "" {
		artifactBaseURL = nodeagent.DeriveArtifactBaseURL(cfg.ServerURL)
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
		TLSConfig:         tlsCfg,
		HostUplinkIface:   cfg.HostUplinkIface,
		WireGuardEndpoint: cfg.WireGuardEndpoint,
		ArtifactBaseURL:   artifactBaseURL,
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
