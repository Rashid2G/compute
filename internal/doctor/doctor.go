// Package doctor performs host readiness and upgrade diagnostics for Compute
// control-plane and node hosts, surfacing actionable remediation for failures.
package doctor

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/cri/isolation"
	"github.com/Rashid2G/compute/internal/csi"
)

// Severity controls whether a failed check blocks readiness.
type Severity string

const (
	// Critical failures block node or daemon readiness.
	Critical Severity = "critical"
	// Warning failures are reported but do not block readiness.
	Warning Severity = "warning"
	// Info checks are informational only.
	Info Severity = "info"
)

// Check is a single diagnostic check result.
type Check struct {
	Name        string   `json:"name"`
	OK          bool     `json:"ok"`
	Severity    Severity `json:"severity"`
	Detail      string   `json:"detail,omitempty"`
	Remediation string   `json:"remediation,omitempty"`
}

// Report aggregates all diagnostic checks.
type Report struct {
	OK     bool    `json:"ok"`
	Checks []Check `json:"checks"`
}

// Failures returns all failed checks in the report.
func (r Report) Failures() []Check {
	var out []Check
	for _, c := range r.Checks {
		if !c.OK {
			out = append(out, c)
		}
	}
	return out
}

// Options configures host checks performed by Run.
type Options struct {
	StateDir         string
	FirecrackerBin   string
	QEMUBin          string
	PodmanBin        string
	PodmanStorageDir string
	MinFreeDiskMB    int64
}

// RunFromConfig derives doctor Options from a ControlPlaneConfig and executes Run.
func RunFromConfig(cfg config.ControlPlaneConfig) Report {
	stateDir := cfg.Node.StateDir
	if stateDir == "" {
		stateDir = cfg.DataDir
	}
	return Run(Options{
		StateDir:         stateDir,
		FirecrackerBin:   cfg.Node.FirecrackerBin,
		QEMUBin:          cfg.Node.QEMUBin,
		PodmanBin:        cfg.Node.PodmanBin,
		PodmanStorageDir: cfg.Node.PodmanStorageDir,
		MinFreeDiskMB:    cfg.Node.MinFreeDiskMB,
	})
}

// RunFromNodeConfig derives doctor Options from a NodeConfig and executes Run.
func RunFromNodeConfig(cfg config.NodeConfig) Report {
	return Run(Options{
		StateDir:         cfg.StateDir,
		FirecrackerBin:   cfg.FirecrackerBin,
		QEMUBin:          cfg.QEMUBin,
		PodmanBin:        cfg.PodmanBin,
		PodmanStorageDir: cfg.PodmanStorageDir,
		MinFreeDiskMB:    cfg.MinFreeDiskMB,
	})
}

// Probes abstracts host calls so RunWith is unit-testable without root/KVM.
type Probes struct {
	GOOS           string
	GOARCH         string
	OpenKVM        func() error
	ReadFile       func(string) ([]byte, error)
	Stat           func(string) (os.FileInfo, error)
	LookPath       func(string) (string, error)
	ExecOutput     func(name string, args ...string) ([]byte, error)
	DiskStats      func(stateDir string) (csi.FSStats, error)
	ProbeXFSPQuota func(storageDir string) bool
}

func defaultProbes() Probes {
	return Probes{
		GOOS:   runtime.GOOS,
		GOARCH: runtime.GOARCH,
		OpenKVM: func() error {
			f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
			if err != nil {
				return err
			}
			return f.Close()
		},
		ReadFile: os.ReadFile,
		Stat:     os.Stat,
		LookPath: exec.LookPath,
		ExecOutput: func(name string, args ...string) ([]byte, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, name, args...)
			cmd.WaitDelay = 250 * time.Millisecond
			return cmd.Output()
		},
		DiskStats:      csi.DiskStats,
		ProbeXFSPQuota: isolation.ProbeXFSPQuota,
	}
}

// Run executes host readiness and upgrade checks against the local host.
func Run(opts Options) Report {
	return RunWith(opts, defaultProbes())
}

// RunWith executes host readiness and upgrade checks using the supplied Probes.
func RunWith(opts Options, p Probes) Report {
	if opts.StateDir == "" {
		opts.StateDir = config.DefaultDataDir
	}
	if opts.PodmanStorageDir == "" {
		opts.PodmanStorageDir = filepath.Join(opts.StateDir, "podman")
	}
	if opts.MinFreeDiskMB <= 0 {
		opts.MinFreeDiskMB = 512
	}

	kvmCheck := checkKVM(p)
	fcCheck := checkBinary("firecracker", firstNonEmpty(opts.FirecrackerBin, "firecracker"), p,
		"Install Firecracker or set COMPUTE_FIRECRACKER_BIN to enable the firecracker runtime.")
	qemuBin := firstNonEmpty(opts.QEMUBin, qemuBinaryForArch(p.GOARCH))
	qemuCheck := checkBinary("qemu", qemuBin, p,
		"Install QEMU (qemu-system-x86_64 / qemu-system-aarch64) to enable the qemu runtime.")
	podmanCheck := checkBinary("podman", firstNonEmpty(opts.PodmanBin, "podman"), p,
		"Install Podman to enable the container runtime on non-KVM hosts.")

	var available []string
	if kvmCheck.OK && fcCheck.OK {
		available = append(available, "firecracker")
	}
	if kvmCheck.OK && qemuCheck.OK {
		available = append(available, "qemu")
	}
	if podmanCheck.OK {
		available = append(available, "podman")
	}

	var runtimesCheck Check
	if len(available) > 0 {
		runtimesCheck = ok("runtimes", Critical, "available: "+strings.Join(available, ", "))
	} else {
		runtimesCheck = fail("runtimes", Warning, "no sandbox runtime binaries/KVM detected",
			"Install Firecracker, QEMU (with /dev/kvm), or Podman to execute sandboxes on this node.")
	}

	checks := []Check{
		checkOS(p),
		checkArch(p),
		runtimesCheck,
		kvmCheck,
		fcCheck,
		qemuCheck,
		podmanCheck,
		checkPodmanPQuota(opts.PodmanStorageDir, p),
		checkCgroupV2(p),
		checkNftables(p),
		checkWireGuard(p),
		checkDiskSpace(opts.StateDir, opts.MinFreeDiskMB, p),
		checkLegacyIPTables(p),
	}

	report := Report{OK: true, Checks: checks}
	for _, c := range checks {
		if !c.OK && c.Severity == Critical {
			report.OK = false
		}
	}
	return report
}

func checkOS(p Probes) Check {
	if p.GOOS != "linux" {
		return fail("os", Warning, fmt.Sprintf("running on %s", p.GOOS),
			"Compute runtimes and CNI require Linux; control-plane mode works on any OS.")
	}
	return ok("os", Critical, "linux")
}

func checkArch(p Probes) Check {
	switch p.GOARCH {
	case "amd64", "arm64":
		return ok("arch", Critical, p.GOARCH)
	default:
		return fail("arch", Warning, p.GOARCH+" is not officially supported", "Use amd64 or arm64.")
	}
}

func checkKVM(p Probes) Check {
	if p.OpenKVM == nil {
		return fail("kvm", Warning, "KVM probe unavailable", "Ensure /dev/kvm is accessible.")
	}
	if err := p.OpenKVM(); err != nil {
		return fail("kvm", Warning, fmt.Sprintf("/dev/kvm unavailable: %v", err),
			"Load kvm module and grant read/write access to /dev/kvm for Firecracker/QEMU.")
	}
	return ok("kvm", Warning, "/dev/kvm read/write")
}

func checkBinary(name, path string, p Probes, remediation string) Check {
	if p.Stat != nil && filepath.IsAbs(path) {
		if info, err := p.Stat(path); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return ok(name, Warning, path)
		}
	}
	if p.LookPath != nil {
		if found, err := p.LookPath(path); err == nil {
			return ok(name, Warning, found)
		}
	}
	return fail(name, Warning, path+" not found", remediation)
}

func checkPodmanPQuota(storageDir string, p Probes) Check {
	if p.ProbeXFSPQuota == nil {
		return ok("podman_pquota", Info, "probe unavailable")
	}
	if p.ProbeXFSPQuota(storageDir) {
		return ok("podman_pquota", Info, fmt.Sprintf("XFS pquota enabled on %s", storageDir))
	}
	return fail("podman_pquota", Info,
		fmt.Sprintf("XFS pquota not enabled on %s (Podman disk quotas disabled)", storageDir),
		"Mount the Podman storage filesystem with XFS + prjquota to enforce container disk quotas.")
}

func checkCgroupV2(p Probes) Check {
	if p.ReadFile == nil {
		return ok("cgroup_v2", Info, "probe unavailable")
	}
	data, err := p.ReadFile("/sys/fs/cgroup/cgroup.controllers")
	if err != nil {
		return fail("cgroup_v2", Warning, fmt.Sprintf("cgroup v2 unavailable: %v", err),
			"Boot with unified cgroup v2 hierarchy enabled.")
	}
	controllers := strings.TrimSpace(string(data))
	return ok("cgroup_v2", Warning, controllers)
}

func checkNftables(p Probes) Check {
	if p.ExecOutput == nil {
		return ok("nftables", Info, "probe unavailable")
	}
	if p.LookPath != nil {
		if _, err := p.LookPath("nft"); err != nil {
			return fail("nftables", Warning, "nft binary not found",
				"Install nftables or verify nf_tables kernel support for CNI firewalling.")
		}
	}
	if _, err := p.ExecOutput("nft", "list", "tables"); err != nil {
		return fail("nftables", Warning, fmt.Sprintf("nftables netlink unavailable: %v", err),
			"Run with CAP_NET_ADMIN and ensure the nf_tables kernel module is loaded.")
	}
	return ok("nftables", Warning, "nf_tables available")
}

func checkWireGuard(p Probes) Check {
	if p.Stat != nil {
		if _, err := p.Stat("/sys/module/wireguard"); err == nil {
			return ok("wireguard", Info, "kernel module loaded")
		}
	}
	if p.ExecOutput != nil {
		if out, err := p.ExecOutput("ip", "link", "show", "type", "wireguard"); err == nil && len(out) >= 0 {
			return ok("wireguard", Info, "netlink available")
		}
	}
	return fail("wireguard", Info, "wireguard kernel module not detected",
		"Load the wireguard kernel module (modprobe wireguard) for cross-node overlay networking.")
}

func checkDiskSpace(stateDir string, minMB int64, p Probes) Check {
	if p.DiskStats == nil {
		return ok("disk_space", Info, "probe unavailable")
	}
	stats, err := p.DiskStats(stateDir)
	if err != nil {
		return fail("disk_space", Warning, fmt.Sprintf("DiskStats(%s): %v", stateDir, err),
			"Ensure the state directory exists on a writable mounted filesystem.")
	}
	availMB := int64(stats.AvailableBytes / (1024 * 1024))
	if availMB < minMB {
		return fail("disk_space", Warning,
			fmt.Sprintf("%s has %d MB free (minimum %d MB)", stats.Path, availMB, minMB),
			"Free disk space or lower COMPUTE_MIN_FREE_DISK_MB.")
	}
	return ok("disk_space", Warning, fmt.Sprintf("%s has %d MB free", stats.Path, availMB))
}

func checkLegacyIPTables(p Probes) Check {
	if p.GOOS != "linux" || p.ExecOutput == nil {
		return ok("legacy_iptables", Info, "skipped")
	}
	var found []string
	for _, chain := range []string{"FORWARD", "INPUT"} {
		out, err := p.ExecOutput("iptables", "-w", "-S", chain)
		if err != nil {
			return ok("legacy_iptables", Info, "skipped (iptables unavailable or unprivileged)")
		}
		for _, line := range strings.Split(string(out), "\n") {
			line = strings.TrimSpace(line)
			if containsLegacyComputeChain(line) {
				found = append(found, line)
			}
		}
	}
	if len(found) > 0 {
		return fail("legacy_iptables", Warning,
			fmt.Sprintf("found %d stale legacy iptables COMPUTE rule(s): %s", len(found), found[0]),
			"Remove legacy COMPUTE_* iptables rules/chains; Compute now uses atomic nftables exclusively.")
	}
	return ok("legacy_iptables", Info, "no legacy COMPUTE iptables chains found")
}

func containsLegacyComputeChain(line string) bool {
	if !strings.HasPrefix(line, "-A ") {
		return false
	}
	for _, tok := range []string{"COMPUTE_EGRESS", "COMPUTE_HOST_IN", "COMPUTE_ISO_FWD", "COMPUTE_ISO_IN", "COMPUTE_ISO_OUT"} {
		if strings.Contains(line, tok) {
			return true
		}
	}
	return false
}

func qemuBinaryForArch(arch string) string {
	if arch == "arm64" {
		return "qemu-system-aarch64"
	}
	return "qemu-system-x86_64"
}

func ok(name string, severity Severity, detail string) Check {
	return Check{Name: name, OK: true, Severity: severity, Detail: detail}
}

func fail(name string, severity Severity, detail, remediation string) Check {
	return Check{Name: name, OK: false, Severity: severity, Detail: detail, Remediation: remediation}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
