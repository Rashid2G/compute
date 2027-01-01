// Package doctor performs host readiness and upgrade diagnostics for Compute
// control-plane and node hosts, surfacing actionable remediation for failures.
package doctor

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/Rashid2G/compute/internal/bootstrap"
	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/cri/firecracker"
	"github.com/Rashid2G/compute/internal/cri/isolation"
	"github.com/Rashid2G/compute/internal/cri/qemu"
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
			// Kill the entire process group on timeout and bound pipe draining so
			// descendant processes (e.g., podman's catatonit) cannot hold stdout open
			// and stall doctor checks past the deadline.
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.Cancel = func() error {
				if cmd.Process == nil {
					return nil
				}
				return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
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
	fcCheck := checkFirecracker(opts.FirecrackerBin, p)
	qemuCheck := checkQEMU(opts.QEMUBin, p)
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
		runtimesCheck = fail("runtimes", Critical, "no sandbox runtime binaries/KVM detected",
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
		checkComputeAgent(p),
		checkVMImages(opts.StateDir, p),
		checkVhostVsock(p),
		checkPodmanPQuota(opts.PodmanStorageDir, p),
		checkIPForward(p),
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
		return fail("os", Critical, fmt.Sprintf("running on %s", p.GOOS),
			"Compute runtimes and CNI require Linux; control-plane mode works on any OS.")
	}
	return ok("os", Critical, "linux")
}

func checkArch(p Probes) Check {
	switch p.GOARCH {
	case "amd64", "arm64":
		return ok("arch", Critical, p.GOARCH)
	default:
		return fail("arch", Critical, p.GOARCH+" is not officially supported", "Use amd64 or arm64.")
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
		if info, err := p.Stat(path); err == nil && info != nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return ok(name, Warning, path)
		}
	}
	if p.LookPath != nil {
		if found, err := p.LookPath(path); err == nil {
			return ok(name, Warning, found)
		}
	}
	if p.Stat != nil && !filepath.IsAbs(path) {
		for _, cand := range []string{"/usr/local/bin/" + path, "/usr/bin/" + path} {
			if info, err := p.Stat(cand); err == nil && info != nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
				return ok(name, Warning, cand)
			}
		}
	}
	return fail(name, Warning, path+" not found", remediation)
}

func checkFirecracker(explicit string, p Probes) Check {
	bin, err := firecracker.ResolveFirecrackerBinary(explicit, p.LookPath, p.Stat)
	if err != nil {
		return fail("firecracker", Warning, err.Error(),
			"Install Firecracker or set COMPUTE_FIRECRACKER_BIN to enable the firecracker runtime.")
	}
	return ok("firecracker", Warning, bin)
}

func checkQEMU(explicit string, p Probes) Check {
	bin, err := qemu.ResolveQEMUBinary(explicit, p.GOARCH, p.LookPath, p.Stat)
	if err != nil {
		return fail("qemu", Warning, err.Error(),
			"Install QEMU (qemu-system-x86_64 / qemu-system-aarch64 or qemu-kvm) and qemu-img to enable the qemu runtime.")
	}
	imgFound := false
	if p.LookPath != nil {
		if _, imgErr := p.LookPath("qemu-img"); imgErr == nil {
			imgFound = true
		}
	}
	if !imgFound && p.Stat != nil {
		for _, cand := range []string{"/usr/bin/qemu-img", "/usr/local/bin/qemu-img"} {
			if fi, sErr := p.Stat(cand); sErr == nil && (fi == nil || (!fi.IsDir() && fi.Mode().Perm()&0o111 != 0)) {
				imgFound = true
				break
			}
		}
	}
	if !imgFound {
		return fail("qemu", Warning, fmt.Sprintf("%s found, but qemu-img not found", bin),
			"Install qemu-img (qemu-utils on Debian/Ubuntu, qemu-img on RHEL/Rocky/Fedora) for QEMU overlay disks.")
	}
	return ok("qemu", Warning, fmt.Sprintf("%s (qemu-img ok)", bin))
}

func checkComputeAgent(p Probes) Check {
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "compute-agent"))
	}
	candidates = append(candidates,
		"/usr/local/bin/compute-agent",
		"/usr/local/libexec/compute/compute-agent",
		"/usr/bin/compute-agent",
	)
	if p.Stat != nil {
		for _, cand := range candidates {
			if fi, err := p.Stat(cand); err == nil && (fi == nil || !fi.IsDir()) {
				return ok("compute_agent", Warning, cand)
			}
		}
	}
	if p.LookPath != nil {
		if found, err := p.LookPath("compute-agent"); err == nil {
			return ok("compute_agent", Warning, found)
		}
	}
	return fail("compute_agent", Warning, "compute-agent binary not found",
		"Install compute-agent into /usr/local/bin/compute-agent or next to compute (required for Firecracker/QEMU guest exec).")
}

func checkVMImages(stateDir string, p Probes) Check {
	if p.Stat == nil {
		return ok("vm_images", Info, "probe unavailable")
	}
	dirs := candidateDoctorImageDirs(stateDir)
	required := []string{"vmlinux", "rootfs.ext4", "qemu.qcow2"}
	var found, missing []string
	for _, name := range required {
		hit := ""
		for _, dir := range dirs {
			cand := filepath.Join(dir, name)
			if fi, err := p.Stat(cand); err == nil && (fi == nil || (!fi.IsDir() && fi.Size() > 0)) {
				hit = cand
				break
			}
		}
		if hit != "" {
			found = append(found, name)
		} else {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		detail := fmt.Sprintf("missing %s (searched %s)", strings.Join(missing, ", "), strings.Join(dirs, ", "))
		return fail("vm_images", Warning, detail,
			"Run 'compute cluster images' to download kernel and build VM base images.")
	}
	return ok("vm_images", Warning, fmt.Sprintf("present: %s", strings.Join(found, ", ")))
}

func candidateDoctorImageDirs(stateDir string) []string {
	seen := make(map[string]struct{}, 3)
	var out []string
	add := func(d string) {
		if strings.TrimSpace(d) == "" {
			return
		}
		c := filepath.Clean(d)
		if _, ok := seen[c]; ok {
			return
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	if sd := strings.TrimSpace(stateDir); sd != "" {
		clean := filepath.Clean(sd)
		add(filepath.Join(clean, "images"))
		add(filepath.Join(filepath.Dir(clean), "images"))
	}
	add(bootstrap.DefaultImagesDir)
	return out
}

func checkVhostVsock(p Probes) Check {
	if p.GOOS != "linux" {
		return ok("vhost_vsock", Info, "skipped")
	}
	if p.Stat == nil {
		return ok("vhost_vsock", Info, "probe unavailable")
	}
	if _, err := p.Stat("/dev/vhost-vsock"); err != nil {
		return fail("vhost_vsock", Warning, fmt.Sprintf("/dev/vhost-vsock unavailable: %v", err),
			"Run 'sudo modprobe vhost_vsock' for QEMU guest agent exec/console.")
	}
	return ok("vhost_vsock", Warning, "/dev/vhost-vsock present")
}

func checkIPForward(p Probes) Check {
	if p.GOOS != "linux" {
		return ok("ip_forward", Info, "skipped")
	}
	if p.ReadFile == nil {
		return ok("ip_forward", Info, "probe unavailable")
	}
	data, err := p.ReadFile("/proc/sys/net/ipv4/ip_forward")
	if err != nil {
		return fail("ip_forward", Warning, fmt.Sprintf("unable to read /proc/sys/net/ipv4/ip_forward: %v", err),
			"Run 'sudo sysctl -w net.ipv4.ip_forward=1' (and persist in /etc/sysctl.d/99-compute.conf).")
	}
	if strings.TrimSpace(string(data)) != "1" {
		return fail("ip_forward", Warning, fmt.Sprintf("net.ipv4.ip_forward=%s (expected 1)", strings.TrimSpace(string(data))),
			"Run 'sudo sysctl -w net.ipv4.ip_forward=1' (and persist in /etc/sysctl.d/99-compute.conf).")
	}
	return ok("ip_forward", Warning, "net.ipv4.ip_forward=1")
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
	if p.GOOS != "linux" {
		return ok("cgroup_v2", Info, "skipped")
	}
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
	if p.GOOS != "linux" {
		return ok("nftables", Info, "skipped")
	}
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
	if p.GOOS != "linux" {
		return ok("wireguard", Info, "skipped")
	}
	if p.Stat != nil {
		if _, err := p.Stat("/sys/module/wireguard"); err == nil {
			return ok("wireguard", Info, "kernel module loaded")
		}
	}
	if p.ExecOutput != nil {
		if out, err := p.ExecOutput("ip", "link", "show", "type", "wireguard"); err == nil && len(bytes.TrimSpace(out)) > 0 {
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
		return fail("disk_space", Critical, fmt.Sprintf("DiskStats(%s): %v", stateDir, err),
			"Ensure the state directory exists on a writable mounted filesystem.")
	}
	availMB := int64(stats.AvailableBytes / (1024 * 1024))
	if availMB < minMB {
		return fail("disk_space", Critical,
			fmt.Sprintf("%s has %d MB free (minimum %d MB)", stats.Path, availMB, minMB),
			"Free disk space or lower COMPUTE_MIN_FREE_DISK_MB.")
	}
	return ok("disk_space", Critical, fmt.Sprintf("%s has %d MB free", stats.Path, availMB))
}

func checkLegacyIPTables(p Probes) Check {
	if p.GOOS != "linux" || p.ExecOutput == nil {
		return ok("legacy_iptables", Info, "skipped")
	}
	type iptQuery struct {
		bin  string
		args []string
	}
	queries := []iptQuery{
		{bin: "iptables", args: []string{"-w", "-S", "FORWARD"}},
		{bin: "iptables", args: []string{"-w", "-S", "INPUT"}},
		{bin: "iptables", args: []string{"-w", "-S", "OUTPUT"}},
		{bin: "iptables", args: []string{"-w", "-t", "nat", "-S", "PREROUTING"}},
		{bin: "iptables", args: []string{"-w", "-t", "nat", "-S", "POSTROUTING"}},
		{bin: "iptables", args: []string{"-w", "-S"}},
		{bin: "iptables", args: []string{"-w", "-t", "nat", "-S"}},
		{bin: "ip6tables", args: []string{"-w", "-S", "FORWARD"}},
		{bin: "ip6tables", args: []string{"-w", "-S", "INPUT"}},
		{bin: "ip6tables", args: []string{"-w", "-S", "OUTPUT"}},
	}

	var found []string
	seen := make(map[string]struct{})
	succeeded := 0
	for _, q := range queries {
		out, err := p.ExecOutput(q.bin, q.args...)
		if err != nil {
			continue
		}
		succeeded++
		for _, line := range strings.Split(string(out), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if containsLegacyComputeChain(line) {
				if _, dup := seen[line]; !dup {
					seen[line] = struct{}{}
					found = append(found, line)
				}
			}
		}
	}
	if len(found) > 0 {
		return fail("legacy_iptables", Warning,
			fmt.Sprintf("found %d stale legacy iptables COMPUTE rule(s): %s", len(found), found[0]),
			"Remove legacy COMPUTE_* iptables rules/chains; Compute now uses atomic nftables exclusively.")
	}
	if succeeded == 0 {
		return ok("legacy_iptables", Info, "skipped (iptables unavailable or unprivileged)")
	}
	return ok("legacy_iptables", Info, "no legacy COMPUTE iptables chains found")
}

func containsLegacyComputeChain(line string) bool {
	if !strings.HasPrefix(line, "-A ") && !strings.HasPrefix(line, "-N ") {
		return false
	}
	for _, tok := range []string{
		"COMPUTE_EGRESS",
		"COMPUTE_HOST_IN",
		"COMPUTE_ISO_FWD",
		"COMPUTE_ISO_IN",
		"COMPUTE_ISO_OUT",
		"COMPUTE_NAT",
		"COMPUTE_PREROUTING",
		"COMPUTE_POSTROUTING",
	} {
		if strings.Contains(line, tok) {
			return true
		}
	}
	return false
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
