package worker

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Rashid2G/compute/internal/image"
	"github.com/Rashid2G/compute/pkg/api"
)

const (
	ComponentPodman      = "podman"
	ComponentFirecracker = "firecracker"
	ComponentQEMU        = "qemu"
	ComponentBaseImages  = "base_images"
	ComponentNetworkDeps = "network_deps"

	defaultFirecrackerRelease = "v1.10.1"
)

// NormalizeProvisionComponents validates, normalizes, and deduplicates requested
// host provisioning components. Unknown components are rejected to prevent
// arbitrary command execution through the structured provisioning API.
func NormalizeProvisionComponents(raw []string, installBaseImages bool) ([]string, error) {
	seen := make(map[string]bool)
	var out []string
	add := func(comp string) {
		if !seen[comp] {
			seen[comp] = true
			out = append(out, comp)
		}
	}
	for _, item := range raw {
		norm := strings.ToLower(strings.TrimSpace(item))
		if norm == "" {
			continue
		}
		switch norm {
		case "fc", "firecracker":
			add(ComponentFirecracker)
		case "podman":
			add(ComponentPodman)
		case "qemu", "qemu-kvm":
			add(ComponentQEMU)
		case "base_images", "base-images", "images":
			add(ComponentBaseImages)
		case "network_deps", "network-deps", "network":
			add(ComponentNetworkDeps)
		default:
			return nil, fmt.Errorf("unsupported provisioning component %q (allowed: podman, firecracker, qemu, base_images, network_deps)", item)
		}
	}
	if installBaseImages {
		add(ComponentBaseImages)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("at least one provisioning component is required")
	}
	return out, nil
}

// HostProvisioner executes idempotent, allowlisted host setup actions on a worker.
// Its external operations are injectable so unit tests can exercise every installer
// path deterministically without root privileges or network access.
type HostProvisioner struct {
	LookPath        func(file string) (string, error)
	StatFile        func(name string) (os.FileInfo, error)
	RunCmd          func(ctx context.Context, name string, args ...string) (string, error)
	WriteFile       func(name string, data []byte, perm os.FileMode) error
	BootstrapImages func(ctx context.Context, cfg Config, mode string, logf func(string)) error
	ReadOSRelease   func() (string, error)
	Arch            string
}

func defaultHostProvisioner() *HostProvisioner {
	return &HostProvisioner{
		LookPath: exec.LookPath,
		StatFile: os.Stat,
		RunCmd: func(ctx context.Context, name string, args ...string) (string, error) {
			cmd := exec.CommandContext(ctx, name, args...)
			cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
			var buf bytes.Buffer
			cmd.Stdout = &buf
			cmd.Stderr = &buf
			err := cmd.Run()
			return strings.TrimSpace(buf.String()), err
		},
		BootstrapImages: func(ctx context.Context, cfg Config, mode string, logf func(string)) error {
			if strings.TrimSpace(mode) == "" {
				mode = image.ModeAuto
			}
			_, qemuErr := exec.LookPath("qemu-system-x86_64")
			if qemuErr != nil {
				_, qemuErr = exec.LookPath("qemu-system-aarch64")
			}
			includeCloudImg := qemuErr == nil && !strings.EqualFold(strings.TrimSpace(os.Getenv("COMPUTE_SKIP_CLOUDIMG")), "true") && strings.TrimSpace(os.Getenv("COMPUTE_SKIP_CLOUDIMG")) != "1"
			if strings.EqualFold(strings.TrimSpace(os.Getenv("COMPUTE_INCLUDE_CLOUDIMG")), "true") || strings.TrimSpace(os.Getenv("COMPUTE_INCLUDE_CLOUDIMG")) == "1" {
				includeCloudImg = true
			}
			_, err := image.Bootstrap(ctx, image.BootstrapOptions{
				Mode:            mode,
				ManifestURL:     os.Getenv("COMPUTE_IMAGE_MANIFEST_URL"),
				ImagesDir:       cfg.ImagesDir,
				KernelName:      cfg.DefaultKernel,
				RootfsName:      cfg.DefaultRootfs,
				SSHKeyPath:      cfg.SSHKeyPath,
				KernelSrc:       os.Getenv("COMPUTE_KERNEL_SRC"),
				KernelURL:       os.Getenv("COMPUTE_KERNEL_URL"),
				KernelSHA256:    os.Getenv("COMPUTE_KERNEL_SHA256"),
				IncludeCloudImg: includeCloudImg,
				CloudImgSrc:     strings.TrimSpace(os.Getenv("COMPUTE_CLOUDIMG_SRC")),
				CloudImgURL:     strings.TrimSpace(os.Getenv("COMPUTE_CLOUDIMG_URL")),
				CloudImgSHA256:  strings.TrimSpace(os.Getenv("COMPUTE_CLOUDIMG_SHA256")),
				Logf: func(format string, args ...any) {
					if logf != nil {
						logf(fmt.Sprintf(format, args...))
					}
				},
			})
			return err
		},
		ReadOSRelease: func() (string, error) {
			b, err := os.ReadFile("/etc/os-release")
			if err != nil {
				return "", err
			}
			return string(b), nil
		},
		WriteFile: func(name string, data []byte, perm os.FileMode) error {
			if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
				return err
			}
			return os.WriteFile(name, data, perm)
		},
		Arch: runtime.GOARCH,
	}
}

func (p *HostProvisioner) arch() string {
	if p != nil && strings.TrimSpace(p.Arch) != "" {
		return p.Arch
	}
	return runtime.GOARCH
}

// DetectDistroAndPkgManager inspects /etc/os-release and available package managers.
func (p *HostProvisioner) DetectDistroAndPkgManager() (distro string, pkgMgr string) {
	if p == nil {
		p = defaultHostProvisioner()
	}
	if p.ReadOSRelease != nil {
		if raw, err := p.ReadOSRelease(); err == nil {
			sc := bufio.NewScanner(strings.NewReader(raw))
			for sc.Scan() {
				line := strings.TrimSpace(sc.Text())
				if strings.HasPrefix(line, "ID=") {
					distro = strings.Trim(strings.TrimPrefix(line, "ID="), `"'`)
					break
				}
			}
		}
	}
	lookPath := p.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	for _, candidate := range []string{"apt-get", "dnf", "yum", "apk", "pacman"} {
		if _, err := lookPath(candidate); err == nil {
			pkgMgr = candidate
			break
		}
	}
	return distro, pkgMgr
}

func (p *HostProvisioner) hasBinary(name string) bool {
	if strings.TrimSpace(name) == "" {
		return false
	}
	if filepath.IsAbs(name) {
		stat := p.StatFile
		if stat == nil {
			stat = os.Stat
		}
		st, err := stat(name)
		return err == nil && !st.IsDir()
	}
	lookPath := p.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	_, err := lookPath(name)
	return err == nil
}

func (p *HostProvisioner) installPackages(ctx context.Context, pkgMgr string, pkgs []string, logf func(string)) error {
	if len(pkgs) == 0 {
		return nil
	}
	run := p.RunCmd
	if run == nil {
		run = defaultHostProvisioner().RunCmd
	}
	switch pkgMgr {
	case "apt-get":
		if logf != nil {
			logf("running apt-get update")
		}
		if out, err := run(ctx, "apt-get", "update", "-qq"); err != nil {
			return fmt.Errorf("apt-get update failed: %w (%s)", err, trimLogSnippet(out))
		}
		args := append([]string{"install", "-y", "--no-install-recommends"}, pkgs...)
		if logf != nil {
			logf("running apt-get " + strings.Join(args, " "))
		}
		if out, err := run(ctx, "apt-get", args...); err != nil {
			return fmt.Errorf("apt-get install failed: %w (%s)", err, trimLogSnippet(out))
		}
		return nil
	case "dnf", "yum":
		args := append([]string{"install", "-y"}, pkgs...)
		if logf != nil {
			logf("running " + pkgMgr + " " + strings.Join(args, " "))
		}
		if out, err := run(ctx, pkgMgr, args...); err != nil {
			return fmt.Errorf("%s install failed: %w (%s)", pkgMgr, err, trimLogSnippet(out))
		}
		return nil
	case "apk":
		args := append([]string{"add", "--no-cache"}, pkgs...)
		if logf != nil {
			logf("running apk " + strings.Join(args, " "))
		}
		if out, err := run(ctx, "apk", args...); err != nil {
			return fmt.Errorf("apk add failed: %w (%s)", err, trimLogSnippet(out))
		}
		return nil
	case "pacman":
		args := append([]string{"-Sy", "--noconfirm"}, pkgs...)
		if logf != nil {
			logf("running pacman " + strings.Join(args, " "))
		}
		if out, err := run(ctx, "pacman", args...); err != nil {
			return fmt.Errorf("pacman install failed: %w (%s)", err, trimLogSnippet(out))
		}
		return nil
	default:
		return fmt.Errorf("no supported package manager found (checked apt-get, dnf, yum, apk, pacman)")
	}
}

func trimLogSnippet(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 400 {
		return s[len(s)-400:]
	}
	return s
}

// Provision executes each requested component sequentially and emits incremental progress callbacks.
func (p *HostProvisioner) Provision(
	ctx context.Context,
	cfg Config,
	req api.WorkerProvisionRequest,
	emit func(component, step, status string, progress int, logLine string),
) (api.WorkerProvisionResult, error) {
	if p == nil {
		p = defaultHostProvisioner()
	}
	components, err := NormalizeProvisionComponents(req.Components, req.InstallBaseImages)
	if err != nil {
		return api.WorkerProvisionResult{}, err
	}

	res := api.WorkerProvisionResult{
		OperationID: req.OperationID,
		Components:  make([]api.WorkerProvisionComponentResult, 0, len(components)),
	}
	recordLog := func(comp, step, status string, pct int, line string) {
		if line != "" {
			res.Logs = append(res.Logs, line)
		}
		if emit != nil {
			emit(comp, step, status, pct, line)
		}
	}

	_, pkgMgr := p.DetectDistroAndPkgManager()
	total := len(components)
	var firstErr error

	for idx, comp := range components {
		basePct := (idx * 100) / total
		donePct := ((idx + 1) * 100) / total
		recordLog(comp, "check", "running", basePct, fmt.Sprintf("[%s] checking host state", comp))

		compRes, compErr := p.provisionComponent(ctx, cfg, pkgMgr, comp, req.ImageMode, func(line string) {
			recordLog(comp, "install", "running", basePct+(donePct-basePct)/2, fmt.Sprintf("[%s] %s", comp, line))
		})
		res.Components = append(res.Components, compRes)
		if compErr != nil {
			recordLog(comp, "done", "failed", donePct, fmt.Sprintf("[%s] failed: %v", comp, compErr))
			if firstErr == nil {
				firstErr = compErr
			}
			continue
		}
		recordLog(comp, "done", compRes.Status, donePct, fmt.Sprintf("[%s] %s: %s", comp, compRes.Status, compRes.Message))
	}

	// Persist net.ipv4.ip_forward=1 so sandbox bridge NAT survives worker reboots.
	p.ensureSysctlIPForward(ctx, func(line string) {
		recordLog(ComponentNetworkDeps, "sysctl", "running", 100, "[sysctl] "+line)
	})

	return res, firstErr
}

func (p *HostProvisioner) provisionComponent(
	ctx context.Context,
	cfg Config,
	pkgMgr string,
	comp string,
	imageMode string,
	logf func(string),
) (api.WorkerProvisionComponentResult, error) {
	switch comp {
	case ComponentPodman:
		if p.hasBinary("podman") {
			return api.WorkerProvisionComponentResult{
				Component: comp,
				Status:    "already_installed",
				Message:   "podman binary already present",
			}, nil
		}
		pkgs := []string{"podman"}
		if pkgMgr == "apt-get" {
			pkgs = []string{"podman", "uidmap", "slirp4netns"}
		}
		if err := p.installPackages(ctx, pkgMgr, pkgs, logf); err != nil {
			return api.WorkerProvisionComponentResult{
				Component: comp,
				Status:    "failed",
				Message:   err.Error(),
			}, err
		}
		return api.WorkerProvisionComponentResult{
			Component: comp,
			Status:    "installed",
			Message:   "installed podman via " + pkgMgr,
		}, nil

	case ComponentQEMU:
		qemuBin := "qemu-system-x86_64"
		if p.arch() == "arm64" {
			qemuBin = "qemu-system-aarch64"
		}
		if p.hasBinary(qemuBin) && p.hasBinary("qemu-img") {
			p.ensureComputeAgent(ctx, cfg, logf)
			return api.WorkerProvisionComponentResult{
				Component: comp,
				Status:    "already_installed",
				Message:   qemuBin + " and qemu-img already present",
			}, nil
		}
		var pkgs []string
		switch pkgMgr {
		case "apt-get":
			if p.arch() == "arm64" {
				pkgs = []string{"qemu-system-arm", "qemu-utils"}
			} else {
				pkgs = []string{"qemu-system-x86", "qemu-utils"}
			}
		case "dnf", "yum":
			pkgs = []string{"qemu-kvm", "qemu-img"}
		case "apk":
			if p.arch() == "arm64" {
				pkgs = []string{"qemu-system-aarch64", "qemu-img"}
			} else {
				pkgs = []string{"qemu-system-x86_64", "qemu-img"}
			}
		case "pacman":
			pkgs = []string{"qemu-full"}
		}
		if err := p.installPackages(ctx, pkgMgr, pkgs, logf); err != nil {
			return api.WorkerProvisionComponentResult{
				Component: comp,
				Status:    "failed",
				Message:   err.Error(),
			}, err
		}
		p.ensureComputeAgent(ctx, cfg, logf)
		return api.WorkerProvisionComponentResult{
			Component: comp,
			Status:    "installed",
			Message:   "installed QEMU via " + pkgMgr,
		}, nil

	case ComponentFirecracker:
		fcBin := strings.TrimSpace(cfg.FirecrackerBin)
		if fcBin == "" {
			if strings.TrimSpace(cfg.HomeDir) != "" {
				fcBin = ResolveHomeLayout(cfg.HomeDir).FirecrackerBin
			} else {
				fcBin = "/usr/local/bin/firecracker"
			}
		}
		if p.hasBinary(fcBin) || p.hasBinary("firecracker") {
			return api.WorkerProvisionComponentResult{
				Component: comp,
				Status:    "already_installed",
				Message:   "firecracker binary already present",
			}, nil
		}
		if err := p.installFirecracker(ctx, fcBin, logf); err != nil {
			return api.WorkerProvisionComponentResult{
				Component: comp,
				Status:    "failed",
				Message:   err.Error(),
			}, err
		}
		return api.WorkerProvisionComponentResult{
			Component: comp,
			Status:    "installed",
			Message:   "installed firecracker " + defaultFirecrackerRelease + " to " + fcBin,
		}, nil

	case ComponentBaseImages:
		bootFn := p.BootstrapImages
		if bootFn == nil {
			bootFn = defaultHostProvisioner().BootstrapImages
		}
		if err := bootFn(ctx, cfg, imageMode, logf); err != nil {
			return api.WorkerProvisionComponentResult{
				Component: comp,
				Status:    "failed",
				Message:   err.Error(),
			}, err
		}
		return api.WorkerProvisionComponentResult{
			Component: comp,
			Status:    "installed",
			Message:   "base images ready in " + cfg.ImagesDir,
		}, nil

	case ComponentNetworkDeps:
		if p.hasBinary("ip") && p.hasBinary("nft") {
			return api.WorkerProvisionComponentResult{
				Component: comp,
				Status:    "already_installed",
				Message:   "iproute2 and nftables already present",
			}, nil
		}
		pkgs := []string{"iproute2", "nftables"}
		if pkgMgr == "dnf" || pkgMgr == "yum" {
			pkgs = []string{"iproute", "nftables"}
		}
		if err := p.installPackages(ctx, pkgMgr, pkgs, logf); err != nil {
			return api.WorkerProvisionComponentResult{
				Component: comp,
				Status:    "failed",
				Message:   err.Error(),
			}, err
		}
		return api.WorkerProvisionComponentResult{
			Component: comp,
			Status:    "installed",
			Message:   "installed network dependencies via " + pkgMgr,
		}, nil

	default:
		err := fmt.Errorf("unsupported component %q", comp)
		return api.WorkerProvisionComponentResult{
			Component: comp,
			Status:    "failed",
			Message:   err.Error(),
		}, err
	}
}

func (p *HostProvisioner) installFirecracker(ctx context.Context, targetBin string, logf func(string)) error {
	fcArch := "x86_64"
	if p.arch() == "arm64" {
		fcArch = "aarch64"
	}
	release := defaultFirecrackerRelease
	tarName := fmt.Sprintf("firecracker-%s-%s.tgz", release, fcArch)
	downloadURL := fmt.Sprintf("https://github.com/firecracker-microvm/firecracker/releases/download/%s/%s", release, tarName)

	run := p.RunCmd
	if run == nil {
		run = defaultHostProvisioner().RunCmd
	}
	tmpDir, err := os.MkdirTemp("", "compute-fc-install-*")
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	tarPath := filepath.Join(tmpDir, tarName)
	if logf != nil {
		logf("downloading " + downloadURL)
	}
	if out, err := run(ctx, "curl", "-fsSL", "-o", tarPath, downloadURL); err != nil {
		return fmt.Errorf("download firecracker: %w (%s)", err, trimLogSnippet(out))
	}
	if logf != nil {
		logf("extracting " + tarName)
	}
	if out, err := run(ctx, "tar", "-xzf", tarPath, "-C", tmpDir); err != nil {
		return fmt.Errorf("extract firecracker archive: %w (%s)", err, trimLogSnippet(out))
	}
	extractedBin := filepath.Join(tmpDir, fmt.Sprintf("release-%s-%s", release, fcArch), fmt.Sprintf("firecracker-%s-%s", release, fcArch))
	if err := installBinaryFile(extractedBin, targetBin); err != nil {
		return fmt.Errorf("install firecracker binary: %w", err)
	}
	// Also install jailer if present in the archive alongside firecracker.
	extractedJailer := filepath.Join(tmpDir, fmt.Sprintf("release-%s-%s", release, fcArch), fmt.Sprintf("jailer-%s-%s", release, fcArch))
	if _, err := os.Stat(extractedJailer); err == nil {
		jailerTarget := filepath.Join(filepath.Dir(targetBin), "jailer")
		_ = installBinaryFile(extractedJailer, jailerTarget)
	}
	return nil
}

func installBinaryFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmpDst := dst + ".tmp"
	out, err := os.OpenFile(tmpDst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmpDst)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmpDst)
		return err
	}
	return os.Rename(tmpDst, dst)
}

const sysctlComputeConfPath = "/etc/sysctl.d/99-compute.conf"
const sysctlComputeConfBody = "# Managed by Compute worker provisioning\nnet.ipv4.ip_forward = 1\n"

// ensureSysctlIPForward persists net.ipv4.ip_forward=1 to /etc/sysctl.d/99-compute.conf
// and applies it live so sandbox NAT networking survives worker reboots.
func (p *HostProvisioner) ensureSysctlIPForward(ctx context.Context, logf func(string)) {
	if p == nil || p.WriteFile == nil {
		return
	}
	if err := p.WriteFile(sysctlComputeConfPath, []byte(sysctlComputeConfBody), 0o644); err != nil {
		if logf != nil {
			logf(fmt.Sprintf("warning: failed to persist %s: %v", sysctlComputeConfPath, err))
		}
		return
	}
	if logf != nil {
		logf("persisted net.ipv4.ip_forward=1 to " + sysctlComputeConfPath)
	}
	if p.RunCmd != nil {
		_, _ = p.RunCmd(ctx, "sysctl", "-w", "net.ipv4.ip_forward=1")
	}
}

// ensureComputeAgent best-effort downloads compute-agent from the control plane
// into <home>/bin/compute-agent when not already present on the worker, so QEMU
// cloud-init seed ISOs automatically bundle the vsock guest agent.
func (p *HostProvisioner) ensureComputeAgent(ctx context.Context, cfg Config, logf func(string)) {
	if p == nil || p.RunCmd == nil {
		return
	}
	targetBin := "/usr/local/bin/compute-agent"
	if strings.TrimSpace(cfg.HomeDir) != "" {
		targetBin = filepath.Join(strings.TrimSpace(cfg.HomeDir), "bin", "compute-agent")
	}
	if p.hasBinary(targetBin) || p.hasBinary("/usr/local/bin/compute-agent") || p.hasBinary("compute-agent") {
		return
	}
	cpURL := strings.TrimRight(strings.TrimSpace(cfg.ControlPlaneURL), "/")
	if cpURL == "" {
		return
	}
	// Normalize ws:// / wss:// control-plane URLs to http:// / https://.
	cpURL = strings.Replace(cpURL, "wss://", "https://", 1)
	cpURL = strings.Replace(cpURL, "ws://", "http://", 1)
	if idx := strings.Index(cpURL, "/api/"); idx > 0 {
		cpURL = cpURL[:idx]
	}
	agentURL := fmt.Sprintf("%s/downloads/compute-agent-linux-%s", cpURL, p.arch())
	tmpDir, err := os.MkdirTemp("", "compute-agent-dl-*")
	if err != nil {
		return
	}
	defer os.RemoveAll(tmpDir)
	tmpBin := filepath.Join(tmpDir, "compute-agent")
	if logf != nil {
		logf("downloading compute-agent from " + agentURL)
	}
	if out, err := p.RunCmd(ctx, "curl", "-fsSL", "-o", tmpBin, agentURL); err != nil {
		if logf != nil {
			logf(fmt.Sprintf("warning: compute-agent download skipped: %v (%s)", err, trimLogSnippet(out)))
		}
		return
	}
	if err := installBinaryFile(tmpBin, targetBin); err != nil {
		if logf != nil {
			logf(fmt.Sprintf("warning: failed to install compute-agent to %s: %v", targetBin, err))
		}
		return
	}
	if logf != nil {
		logf("installed compute-agent to " + targetBin)
	}
}
