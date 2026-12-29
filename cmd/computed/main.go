// Command computed is the thin Compute control-plane daemon.
//
// In --mode all-in-one (default), it embeds a uniform nodeagent connected to the
// control-plane nodelink.Hub over an in-process PipeTransport—using the exact
// same code path as remote compute-worker nodes.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Rashid2G/compute/internal/apiserver"
	"github.com/Rashid2G/compute/internal/artifact"
	"github.com/Rashid2G/compute/internal/cni"
	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/controller"
	"github.com/Rashid2G/compute/internal/controller/job"
	"github.com/Rashid2G/compute/internal/controller/migration"
	"github.com/Rashid2G/compute/internal/cri"
	"github.com/Rashid2G/compute/internal/cri/firecracker"
	"github.com/Rashid2G/compute/internal/cri/podman"
	"github.com/Rashid2G/compute/internal/cri/qemu"
	"github.com/Rashid2G/compute/internal/csi"
	"github.com/Rashid2G/compute/internal/doctor"
	"github.com/Rashid2G/compute/internal/gui"
	"github.com/Rashid2G/compute/internal/ingress"
	"github.com/Rashid2G/compute/internal/janitor"
	"github.com/Rashid2G/compute/internal/nodeagent"
	"github.com/Rashid2G/compute/internal/nodelink"
	"github.com/Rashid2G/compute/internal/scheduler"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/model"
	"github.com/Rashid2G/compute/pkg/version"
	"github.com/Rashid2G/compute/scripts"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version":
			fmt.Printf("computed %s (%s)\n", version.Version, version.GitCommit)
			return
		case "doctor":
			os.Exit(runDoctor(os.Args[2:], os.Stdout))
		}
	}

	cfg, err := parseFlags(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "computed: %v\n", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, cfg, nil); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "computed: %v\n", err)
		os.Exit(1)
	}
}

func runDoctor(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to JSON config file")
	dataDir := fs.String("data-dir", "", "data directory override")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, err := config.LoadControlPlaneConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "doctor: %v\n", err)
		return 2
	}
	if *dataDir != "" {
		cfg.DataDir = *dataDir
		cfg.Node.StateDir = filepath.Join(*dataDir, "node")
		cfg.NormalizeDerived()
	}
	report := doctor.RunFromConfig(cfg)
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	_ = enc.Encode(report)
	if !report.OK {
		return 1
	}
	return 0
}

func parseFlags(args []string) (config.ControlPlaneConfig, error) {
	fs := flag.NewFlagSet("computed", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to JSON config file")
	mode := fs.String("mode", "", "operating mode: all-in-one (default) or control-plane")
	listen := fs.String("listen", "", "HTTP listen address (default 127.0.0.1:8080)")
	dataDir := fs.String("data-dir", "", "data directory (default ./data)")
	noHostNet := fs.Bool("no-host-net", false, "disable privileged CNI/host mutation in all-in-one mode")
	logLevel := fs.String("log-level", "", "log level: debug, info, warn, error")
	logFormat := fs.String("log-format", "", "log format: json or text")

	if err := fs.Parse(args); err != nil {
		return config.ControlPlaneConfig{}, err
	}
	if fs.NArg() > 0 {
		return config.ControlPlaneConfig{}, fmt.Errorf("unexpected argument %q (known subcommands: version, doctor)", fs.Arg(0))
	}

	cfg, err := config.LoadControlPlaneConfig(*configPath)
	if err != nil {
		return cfg, err
	}
	if *mode != "" {
		cfg.Mode = *mode
	}
	if *listen != "" {
		cfg.ListenAddr = *listen
	}
	if *dataDir != "" {
		cfg.DataDir = *dataDir
		cfg.DBPath = filepath.Join(*dataDir, "compute.db")
		cfg.ArtifactsDir = filepath.Join(*dataDir, "artifacts")
		cfg.Node.StateDir = filepath.Join(*dataDir, "node")
		cfg.Node.PodmanStorageDir = filepath.Join(cfg.Node.StateDir, "podman")
	}
	if *noHostNet {
		cfg.NoHostNet = true
	}
	if *logLevel != "" {
		cfg.LogLevel = *logLevel
	}
	if *logFormat != "" {
		cfg.LogFormat = *logFormat
	}
	cfg.NormalizeDerived()
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// run starts the control plane and (in all-in-one mode) the embedded nodeagent.
// If onReady is non-nil, it is invoked with the bound listener address once HTTP is listening.
func run(ctx context.Context, cfg config.ControlPlaneConfig, onReady func(addr string)) error {
	mode, err := cfg.EffectiveMode()
	if err != nil {
		return err
	}

	logger := telemetry.NewLogger(telemetry.LogConfig{
		Format: cfg.LogFormat,
		Level:  cfg.LogLevel,
	})
	reg := telemetry.NewRegistry()
	metrics := telemetry.NewComputeMetrics(reg)

	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return fmt.Errorf("open store %s: %w", cfg.DBPath, err)
	}
	defer func() { _ = st.Close() }()

	adminPass := cfg.AdminPassword
	if adminPass == "" {
		adminPass = randomHex(16)
		logger.Warn("COMPUTE_ADMIN_PASSWORD not set; generated ephemeral password for admin bootstrap",
			slog.String("username", cfg.AdminUsername))
	}
	if _, _, err := apiserver.BootstrapAdmin(ctx, st, cfg.AdminUsername, adminPass); err != nil {
		return fmt.Errorf("bootstrap admin: %w", err)
	}

	jwtSecret := []byte(cfg.JWTSecret)
	if len(jwtSecret) == 0 {
		jwtSecret = []byte(randomHex(32))
		logger.Warn("COMPUTE_JWT_SECRET not set; using ephemeral in-memory signing key")
	}
	tokenTTL, err := cfg.ParsedTokenTTL()
	if err != nil {
		return err
	}

	blobs, err := artifact.NewLocalBlobStore(cfg.ArtifactsDir)
	if err != nil {
		return fmt.Errorf("open artifact blob store: %w", err)
	}
	artSvc := artifact.NewService(st, blobs, logger)

	hub := nodelink.NewHub(nodelink.HubConfig{
		Store:   st,
		Metrics: metrics,
		Logger:  logger,
	})
	defer func() { _ = hub.Close() }()

	sched := scheduler.New(st, scheduler.Options{
		Metrics: metrics,
		Logger:  logger,
	})

	ctrlMgr := controller.NewManager(st, metrics, logger, controller.ManagerOptions{
		Job: job.Options{
			ExecFunc: func(ctx context.Context, nodeID, sandboxID string, cmd []string, env map[string]string, timeout time.Duration) (int, []byte, []byte, error) {
				execCtx := ctx
				var cancel context.CancelFunc
				if timeout > 0 {
					execCtx, cancel = context.WithTimeout(ctx, timeout)
					defer cancel()
				}
				stream, err := hub.OpenExec(execCtx, nodeID, nodelink.StreamHeader{
					Type:      nodelink.StreamExec,
					SandboxID: sandboxID,
					Command:   cmd,
					Env:       env,
				})
				if err != nil {
					return 1, nil, nil, err
				}
				defer func() { _ = stream.Close() }()

				_ = nodelink.WriteFrame(stream, nodelink.FrameStdin, nil)

				var stdout, stderr []byte
				for {
					typ, payload, err := nodelink.ReadFrame(stream)
					if err != nil {
						if errors.Is(err, io.EOF) {
							return 0, stdout, stderr, nil
						}
						return 1, stdout, stderr, err
					}
					switch typ {
					case nodelink.FrameStdout:
						stdout = append(stdout, payload...)
					case nodelink.FrameStderr:
						stderr = append(stderr, payload...)
					case nodelink.FrameExit:
						code, decErr := nodelink.DecodeExitPayload(payload)
						if decErr != nil {
							return 1, stdout, stderr, decErr
						}
						return int(code), stdout, stderr, nil
					case nodelink.FrameError:
						return 1, stdout, stderr, errors.New(string(payload))
					}
				}
			},
		},
		Migration: migration.Options{
			TransferFunc: func(ctx context.Context, mig *model.Migration, sbx *model.Sandbox) (int64, error) {
				targetNodeID := mig.Status.TargetNodeID
				if targetNodeID == "" {
					targetNodeID = mig.Spec.TargetNodeID
				}
				srcStream, err := hub.OpenDiskTransfer(ctx, sbx.Binding.NodeID, nodelink.StreamHeader{
					Type:        nodelink.StreamDiskTransfer,
					SandboxID:   sbx.ID,
					MigrationID: mig.ID,
					TargetIP:    targetNodeID,
				})
				if err != nil {
					return 0, err
				}
				defer func() { _ = srcStream.Close() }()

				if _, err := srcStream.Write([]byte{nodeagent.DiskTransferModePull}); err != nil {
					return 0, fmt.Errorf("request disk pull from %s: %w", sbx.Binding.NodeID, err)
				}

				// Peek initial bytes: 0-byte clean EOF indicates an OCI/container sandbox with no rootfs.ext4.
				firstBuf := make([]byte, 32*1024)
				nFirst, readErr := srcStream.Read(firstBuf)
				if nFirst == 0 && errors.Is(readErr, io.EOF) {
					return 0, nil
				}
				if readErr != nil && !errors.Is(readErr, io.EOF) {
					return 0, fmt.Errorf("read disk stream from %s: %w", sbx.Binding.NodeID, readErr)
				}

				dstStream, err := hub.OpenDiskTransfer(ctx, targetNodeID, nodelink.StreamHeader{
					Type:        nodelink.StreamDiskTransfer,
					SandboxID:   sbx.ID,
					MigrationID: mig.ID,
				})
				if err != nil {
					return 0, fmt.Errorf("open disk push stream to %s: %w", targetNodeID, err)
				}
				defer func() { _ = dstStream.Close() }()

				if _, err := dstStream.Write([]byte{nodeagent.DiskTransferModePush}); err != nil {
					return 0, fmt.Errorf("write disk push mode to %s: %w", targetNodeID, err)
				}
				if _, err := dstStream.Write(firstBuf[:nFirst]); err != nil {
					return 0, fmt.Errorf("relay disk preamble to %s: %w", targetNodeID, err)
				}
				total := int64(nFirst)
				if !errors.Is(readErr, io.EOF) {
					copied, err := io.Copy(dstStream, srcStream)
					total += copied
					if err != nil {
						return total, fmt.Errorf("relay disk stream to %s: %w", targetNodeID, err)
					}
				}
				if err := nodeagent.ReadDiskTransferAck(dstStream); err != nil {
					return total, fmt.Errorf("target %s disk transfer ack: %w", targetNodeID, err)
				}
				return total, nil
			},
			CleanupSourceFunc: func(ctx context.Context, mig *model.Migration, sbx *model.Sandbox) error {
				if mig.Status.SourceNodeID == "" {
					return nil
				}
				stream, err := hub.OpenDiskTransfer(ctx, mig.Status.SourceNodeID, nodelink.StreamHeader{
					Type:        nodelink.StreamDiskTransfer,
					SandboxID:   sbx.ID,
					MigrationID: mig.ID,
				})
				if err != nil {
					return fmt.Errorf("open cleanup stream to %s: %w", mig.Status.SourceNodeID, err)
				}
				defer func() { _ = stream.Close() }()

				if _, err := stream.Write([]byte{nodeagent.DiskTransferModeCleanup}); err != nil {
					return fmt.Errorf("request source cleanup on %s: %w", mig.Status.SourceNodeID, err)
				}
				if err := nodeagent.ReadDiskTransferAck(stream); err != nil {
					return fmt.Errorf("source %s cleanup ack: %w", mig.Status.SourceNodeID, err)
				}
				return nil
			},
		},
	})

	proxy := ingress.NewProxy(ingress.ProxyConfig{
		Store:  st,
		Logger: logger,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, portStr, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			var port int
			_, _ = fmt.Sscanf(portStr, "%d", &port)
			nodeID, sbxID, err := lookupSandboxByIP(ctx, st, host)
			if err != nil {
				return nil, err
			}
			return hub.OpenTunnel(ctx, nodeID, sbxID, host, port)
		},
	})
	if err := proxy.Start(ctx); err != nil {
		return fmt.Errorf("start ingress proxy: %w", err)
	}

	var guiHandler http.Handler
	if h, err := gui.NewStaticAssetHandler(); err == nil {
		guiHandler = h
	} else {
		logger.Debug("embedded GUI assets unavailable", slog.String("error", err.Error()))
	}

	apiSrv := apiserver.New(apiserver.Config{
		Store:         st,
		Scheduler:     sched,
		Hub:           hub,
		Artifacts:     artSvc,
		Metrics:       metrics,
		Logger:        logger,
		JWTSecret:     jwtSecret,
		TokenTTL:      tokenTTL,
		RateLimitRPS:  cfg.RateLimitRPS,
		RateLimitBst:  cfg.RateLimitBurst,
		AllowedOrigin: cfg.AllowedOrigin,
		GUIHandler:    guiHandler,
		DownloadsDir:  filepath.Join(cfg.DataDir, "downloads"),
		InstallScript: scripts.InstallSH,
	})

	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.ListenAddr, err)
	}
	httpSrv := &http.Server{
		Handler:           apiSrv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	g, gctx := errgroup.WithContext(ctx)

	g.Go(func() error { return sched.Run(gctx) })
	g.Go(func() error { return ctrlMgr.Run(gctx) })

	if cfg.DNSEnabled {
		edgeDNS := ingress.NewEdgeDNS(ingress.EdgeDNSConfig{
			Store:       st,
			BaseDomains: cfg.DNSBaseDomains(),
			IngressIP:   cfg.ParsedDNSIngressIP(),
			Logger:      logger,
		})
		if err := edgeDNS.Start(gctx); err != nil {
			return fmt.Errorf("start edge DNS: %w", err)
		}
		g.Go(func() error {
			err := edgeDNS.ListenAndServeUDP(cfg.DNSListenAddr)
			if err != nil && gctx.Err() == nil {
				return err
			}
			return nil
		})
		g.Go(func() error {
			<-gctx.Done()
			edgeDNS.Shutdown()
			return nil
		})
	}

	if cfg.IngressListenAddr != "" {
		ingSrv := &http.Server{
			Addr:              cfg.IngressListenAddr,
			Handler:           proxy,
			ReadHeaderTimeout: 10 * time.Second,
		}
		g.Go(func() error {
			err := ingSrv.ListenAndServe()
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		})
		g.Go(func() error {
			<-gctx.Done()
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			return ingSrv.Shutdown(shutCtx)
		})
	}

	if mode == config.ModeAllInOne {
		localNodeID := cfg.Node.NodeID
		if localNodeID == "" {
			localNodeID = "nod_local"
		}
		hubConn, nodeConn := nodelink.PipeTransport()
		if err := hub.AttachInProcess(gctx, localNodeID, hubConn); err != nil {
			_ = hubConn.Close()
			_ = nodeConn.Close()
			return fmt.Errorf("attach in-process node: %w", err)
		}
		agent, err := buildEmbeddedNodeAgent(cfg, localNodeID, nodeConn, logger, metrics)
		if err != nil {
			_ = hubConn.Close()
			_ = nodeConn.Close()
			return fmt.Errorf("build embedded nodeagent: %w", err)
		}
		logger.Info("all-in-one mode: embedded nodeagent attached via PipeTransport",
			slog.String("node_id", localNodeID))
		g.Go(func() error {
			return agent.Run(gctx)
		})
	}

	g.Go(func() error {
		logger.Info("computed listening",
			slog.String("addr", ln.Addr().String()),
			slog.String("mode", mode),
			slog.String("db", cfg.DBPath))
		if onReady != nil {
			onReady(ln.Addr().String())
		}
		var serveErr error
		if cfg.TLSCertFile != "" && cfg.TLSKeyFile != "" {
			serveErr = httpSrv.ServeTLS(ln, cfg.TLSCertFile, cfg.TLSKeyFile)
		} else {
			serveErr = httpSrv.Serve(ln)
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			return serveErr
		}
		return nil
	})
	g.Go(func() error {
		<-gctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutCtx); err != nil {
			_ = httpSrv.Close()
			if !errors.Is(err, context.DeadlineExceeded) {
				return err
			}
		}
		return nil
	})

	return g.Wait()
}

func buildEmbeddedNodeAgent(cfg config.ControlPlaneConfig, nodeID string, conn net.Conn, logger *slog.Logger, metrics *telemetry.ComputeMetrics) (*nodeagent.Agent, error) {
	stateDir := cfg.Node.StateDir
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		return nil, err
	}

	reg := cri.NewRegistry()
	_ = reg.Register(firecracker.NewDriver(firecracker.Config{
		BinaryPath: cfg.Node.FirecrackerBin,
		StateDir:   stateDir,
		CgroupRoot: cfg.Node.CgroupRoot,
	}))
	_ = reg.Register(qemu.NewDriver(qemu.Config{
		BinaryPath: cfg.Node.QEMUBin,
		StateDir:   stateDir,
		CgroupRoot: cfg.Node.CgroupRoot,
	}))
	_ = reg.Register(podman.NewDriver(podman.Config{
		BinaryPath: cfg.Node.PodmanBin,
		StateDir:   stateDir,
		StorageDir: cfg.Node.PodmanStorageDir,
	}))

	artCache, err := csi.NewArtifactCache(stateDir)
	if err != nil {
		return nil, fmt.Errorf("artifact cache: %w", err)
	}
	ext4Driver, err := csi.NewLocalExt4Driver(stateDir)
	if err != nil {
		return nil, fmt.Errorf("local-ext4 driver: %w", err)
	}
	volMgr := csi.NewVolumeManager()
	_ = volMgr.RegisterDriver(ext4Driver)
	_ = volMgr.RegisterStorageClass("local-ext4", ext4Driver.Name())

	var cniMgr *cni.Manager
	privileged := os.Geteuid() == 0 && !cfg.NoHostNet && !cfg.Node.NoCNI
	if privileged {
		m, err := cni.NewManager(cni.ManagerConfig{
			StateDir:     stateDir,
			NodeID:       nodeID,
			DisableDNS:   cfg.Node.NoDNS,
			DNSUpstreams: cfg.Node.DNSUpstreams,
		})
		if err != nil {
			logger.Warn("CNI unavailable; continuing without host networking", slog.String("error", err.Error()))
		} else {
			cniMgr = m
		}
	} else {
		logger.Info("embedded nodeagent running without host CNI mutation (unprivileged or --no-host-net)")
	}

	jan := janitor.NewHostJanitor(janitor.Config{
		SandboxesDir:   filepath.Join(stateDir, "sandboxes"),
		CgroupSliceDir: cfg.Node.CgroupRoot,
		Logger:         logger,
	})

	agent := nodeagent.New(nodeagent.Config{
		NodeID:            nodeID,
		NodeName:          cfg.Node.NodeName,
		PoolID:            cfg.Node.PoolID,
		Labels:            cfg.Node.Labels,
		StateDir:          stateDir,
		PipeConn:          conn,
		HostUplinkIface:   cfg.Node.HostUplinkIface,
		WireGuardEndpoint: cfg.Node.WireGuardEndpoint,
		ArtifactBaseURL:   cfg.Node.ArtifactBaseURL,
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

func lookupSandboxByIP(ctx context.Context, st *store.Store, ip string) (string, string, error) {
	items, _, err := store.ListTyped[model.Sandbox](ctx, st, model.KindSandbox, store.ListFilter{})
	if err != nil {
		return "", "", err
	}
	for _, s := range items {
		if strings.TrimSpace(s.Status.Endpoints.OverlayIP) == ip && s.Binding.NodeID != "" {
			return s.Binding.NodeID, s.ID, nil
		}
	}
	return "", "", fmt.Errorf("no sandbox found with IP %s", ip)
}

func randomHex(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}
