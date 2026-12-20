// Package doctor performs local installation and runtime health checks and
// returns actionable remediation for every failure. The same checks back the
// daemon readiness endpoint, `computed check`, and `compute doctor`.
package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"golang.org/x/crypto/ssh"
)

// Severity controls whether a failed check blocks readiness.
type Severity string

const (
	// Critical failures make the daemon unready.
	Critical Severity = "critical"
	// Warning failures are reported but do not block readiness.
	Warning Severity = "warning"
	// Info checks are informational only.
	Info Severity = "info"
)

// Check is one diagnostic result.
type Check struct {
	Name        string   `json:"name"`
	OK          bool     `json:"ok"`
	Severity    Severity `json:"severity"`
	Detail      string   `json:"detail,omitempty"`
	Remediation string   `json:"remediation,omitempty"`
}

// Report is the complete diagnostic set.
type Report struct {
	OK     bool    `json:"ok"`
	Checks []Check `json:"checks"`
}

// WorkerCheckConfig defines parameters checked on a compute worker host.
type WorkerCheckConfig struct {
	DataDir            string
	ImagesDir          string
	VMsDir             string
	DBPath             string
	FirecrackerBin     string
	DefaultKernel      string
	DefaultRootfs      string
	SSHKeyPath         string
	BridgeName         string
	MinFreeDiskSpaceMB int64
	JailerEnabled      bool
	JailerBinary       string
}

type runtimeCheckParams struct {
	Mode               string
	DBPath             string
	ImagesDir          string
	DefaultKernel      string
	DefaultRootfs      string
	SSHKeyPath         string
	FirecrackerBin     string
	BridgeName         string
	MinFreeDiskSpaceMB int64
	JailerEnabled      bool
	JailerBinary       string
	IncludeBridge      bool
}

// Run executes the readiness checks for cfg.
func Run(cfg config.GlobalConfig) Report {
	return run(cfg, true)
}

// Preflight runs the checks that must pass before the daemon creates host
// networking. It omits the bridge check because startup creates it.
func Preflight(cfg config.GlobalConfig) Report {
	return run(cfg, false)
}

// RunWorker executes full readiness checks for a compute worker node.
func RunWorker(cfg WorkerCheckConfig) Report {
	return runWorker(cfg, true)
}

// PreflightWorker runs startup checks before worker networking is initialized.
func PreflightWorker(cfg WorkerCheckConfig) Report {
	return runWorker(cfg, false)
}

func run(cfg config.GlobalConfig, includeBridge bool) Report {
	if cfg.IsMasterOnly() {
		dbPath := firstNonEmpty(cfg.Server.DBPath, "/var/lib/compute/data/state.db")
		checks := []Check{
			ok("mode", Info, config.ModeMaster),
			ok("os", Info, runtime.GOOS),
			ok("arch", Info, runtime.GOARCH),
			checkDBWritable(dbPath),
			checkDiskSpace(filepath.Dir(dbPath), cfg.Resources.MinFreeDiskSpaceMB),
		}
		return aggregateChecks(checks)
	}

	return runLocalRuntimeChecks(runtimeCheckParams{
		Mode:               config.ModeAllInOne,
		DBPath:             cfg.Server.DBPath,
		ImagesDir:          cfg.Images.ImagesDir,
		DefaultKernel:      cfg.Images.DefaultKernel,
		DefaultRootfs:      cfg.Images.DefaultRootfs,
		SSHKeyPath:         cfg.Images.SSHKeyPath,
		FirecrackerBin:     cfg.Server.FirecrackerBin,
		BridgeName:         cfg.Network.BridgeName,
		MinFreeDiskSpaceMB: cfg.Resources.MinFreeDiskSpaceMB,
		JailerEnabled:      cfg.Server.JailerEnabled,
		JailerBinary:       cfg.Server.JailerBinary,
		IncludeBridge:      includeBridge,
	})
}

func runWorker(cfg WorkerCheckConfig, includeBridge bool) Report {
	dataDir := firstNonEmpty(cfg.DataDir, "/var/lib/compute")
	imagesDir := firstNonEmpty(cfg.ImagesDir, filepath.Join(dataDir, "images"))
	dbPath := firstNonEmpty(cfg.DBPath, filepath.Join(dataDir, "worker", "worker.db"))
	sshKeyPath := firstNonEmpty(cfg.SSHKeyPath, filepath.Join(imagesDir, "ssh", "id_ed25519"))
	return runLocalRuntimeChecks(runtimeCheckParams{
		Mode:               "worker",
		DBPath:             dbPath,
		ImagesDir:          imagesDir,
		DefaultKernel:      firstNonEmpty(cfg.DefaultKernel, "vmlinux"),
		DefaultRootfs:      firstNonEmpty(cfg.DefaultRootfs, config.DefaultRootfsName),
		SSHKeyPath:         sshKeyPath,
		FirecrackerBin:     firstNonEmpty(cfg.FirecrackerBin, "/usr/local/bin/firecracker"),
		BridgeName:         firstNonEmpty(cfg.BridgeName, "mft3br0"),
		MinFreeDiskSpaceMB: cfg.MinFreeDiskSpaceMB,
		JailerEnabled:      cfg.JailerEnabled,
		JailerBinary:       firstNonEmpty(cfg.JailerBinary, "/usr/local/bin/jailer"),
		IncludeBridge:      includeBridge,
	})
}

type runtimeProbes struct {
	arch       string
	openKVM    func() error
	statFile   func(string) (os.FileInfo, error)
	lookPath   func(string) (string, error)
	execOutput func(name string, args ...string) ([]byte, error)
	geteuid    func() int
}

func defaultRuntimeProbes() runtimeProbes {
	return runtimeProbes{
		arch: runtime.GOARCH,
		openKVM: func() error {
			f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
			if err != nil {
				return err
			}
			_ = f.Close()
			return nil
		},
		statFile: os.Stat,
		lookPath: exec.LookPath,
		execOutput: func(name string, args ...string) ([]byte, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, name, args...)
			cmd.WaitDelay = 250 * time.Millisecond
			return cmd.Output()
		},
		geteuid: os.Geteuid,
	}
}

func runLocalRuntimeChecks(p runtimeCheckParams) Report {
	return runLocalRuntimeChecksWith(p, defaultRuntimeProbes())
}

func runLocalRuntimeChecksWith(p runtimeCheckParams, probes runtimeProbes) Report {
	kvmCheck := checkKVMWith(probes)
	fcCheck := checkFirecrackerWith(p.FirecrackerBin, probes)
	kernelCheck := checkKernel(p.ImagesDir, p.DefaultKernel)
	rootfsCheck := checkRootfs(p.ImagesDir, p.DefaultRootfs)
	qemuCheck := checkQEMUWith(probes)
	podmanCheck := checkPodmanWith(probes)

	var availableRuntimes []string
	if kvmCheck.OK && fcCheck.OK && kernelCheck.OK && rootfsCheck.OK {
		availableRuntimes = append(availableRuntimes, "firecracker")
	}
	if kvmCheck.OK && qemuCheck.OK {
		availableRuntimes = append(availableRuntimes, "qemu")
	}
	if podmanCheck.OK {
		availableRuntimes = append(availableRuntimes, "podman")
	}

	var runtimesCheck Check
	if len(availableRuntimes) > 0 {
		runtimesCheck = ok("runtimes", Critical, "available: "+strings.Join(availableRuntimes, ", "))
		for _, c := range []*Check{&kvmCheck, &fcCheck, &kernelCheck, &rootfsCheck, &qemuCheck, &podmanCheck} {
			if !c.OK {
				c.Severity = Warning
			}
		}
	} else {
		runtimesCheck = fail("runtimes", Critical, "no sandbox runtime is available",
			"Enable at least one runtime: Firecracker (/dev/kvm + firecracker binary + kernel + ext4 rootfs), QEMU (/dev/kvm + qemu-system-x86_64/qemu-system-aarch64), or Podman (install podman and ensure it is rootful or accessible).")
	}

	checks := []Check{
		ok("mode", Info, p.Mode),
		checkOS(),
		checkArch(),
		checkHostNetwork(),
		runtimesCheck,
		kvmCheck,
		fcCheck,
		kernelCheck,
		rootfsCheck,
		qemuCheck,
		podmanCheck,
		checkSSHKey(p.SSHKeyPath),
		checkImagesDir(p.ImagesDir),
		checkDBWritable(p.DBPath),
		checkCgroups(),
		checkDiskSpace(p.ImagesDir, p.MinFreeDiskSpaceMB),
		checkJailer(p.JailerEnabled, p.JailerBinary),
	}
	if p.IncludeBridge {
		checks = append(checks,
			checkBridge(p.BridgeName),
			checkIPForward(),
			checkFirewallConflictsWith(p.BridgeName, probes),
		)
	}
	return aggregateChecks(checks)
}

func aggregateChecks(checks []Check) Report {
	report := Report{OK: true, Checks: checks}
	for _, c := range checks {
		if !c.OK && c.Severity == Critical {
			report.OK = false
		}
	}
	return report
}

// Failures returns failed critical and warning checks.
func (r Report) Failures() []Check {
	var out []Check
	for _, c := range r.Checks {
		if !c.OK {
			out = append(out, c)
		}
	}
	return out
}

func ok(name string, severity Severity, detail string) Check {
	return Check{Name: name, OK: true, Severity: severity, Detail: detail}
}

func fail(name string, severity Severity, detail, remediation string) Check {
	return Check{Name: name, OK: false, Severity: severity, Detail: detail, Remediation: remediation}
}

func checkOS() Check {
	if runtime.GOOS != "linux" {
		return fail("os", Critical, fmt.Sprintf("running on %s", runtime.GOOS), "Compute requires Linux with KVM.")
	}
	return ok("os", Critical, "linux")
}

func checkArch() Check {
	switch runtime.GOARCH {
	case "amd64", "arm64":
		return ok("arch", Critical, runtime.GOARCH)
	default:
		return fail("arch", Critical, runtime.GOARCH+" is not supported", "Use an x86_64 (amd64) or arm64 host.")
	}
}

func checkHostNetwork() Check {
	// The daemon must own the host network namespace so the sandbox bridge,
	// TAPs, NAT rules and DNS answers are visible to host clients.
	if _, err := os.Stat("/.dockerenv"); err == nil && os.Getenv("COMPUTE_HOST_NETWORK") != "1" {
		return fail("host_network", Critical, "container is not marked as host-networked",
			"Run the daemon with network_mode: host and set COMPUTE_HOST_NETWORK=1; bridge-mode containers keep the sandbox bridge, TAPs, NAT rules and DNS answers inside the container.")
	}
	return ok("host_network", Critical, "host network namespace")
}

func checkKVM() Check {
	return checkKVMWith(defaultRuntimeProbes())
}

func checkKVMWith(probes runtimeProbes) Check {
	if err := probes.openKVM(); err != nil {
		return fail("kvm", Critical, fmt.Sprintf("/dev/kvm is not readable/writable: %v", err),
			"Enable nested virtualization on the host, load the kvm module, and pass /dev/kvm into the container (chmod 666 /dev/kvm or add the user to the kvm group).")
	}
	return ok("kvm", Critical, "/dev/kvm read/write")
}

func checkFirecracker(path string) Check {
	return checkFirecrackerWith(path, defaultRuntimeProbes())
}

func checkFirecrackerWith(path string, probes runtimeProbes) Check {
	if path == "" {
		path = "firecracker"
	}
	if info, err := probes.statFile(path); err == nil {
		if info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			return ok("firecracker", Critical, path)
		}
		return fail("firecracker", Critical, path+" is not executable", "Rebuild the daemon image or install a Firecracker binary and set COMPUTE_FIRECRACKER_BIN.")
	}
	if found, err := probes.lookPath(filepath.Base(path)); err == nil {
		return ok("firecracker", Critical, found)
	}
	return fail("firecracker", Critical, path+" not found", "Install Firecracker (the daemon image bundles it) or set COMPUTE_FIRECRACKER_BIN to its absolute path.")
}

func qemuBinaryForArch(arch string) string {
	switch arch {
	case "amd64":
		return "qemu-system-x86_64"
	case "arm64":
		return "qemu-system-aarch64"
	default:
		return "qemu-system-x86_64"
	}
}

func checkQEMU() Check {
	return checkQEMUWith(defaultRuntimeProbes())
}

func checkQEMUWith(probes runtimeProbes) Check {
	bin := qemuBinaryForArch(probes.arch)
	found, err := probes.lookPath(bin)
	if err != nil {
		return fail("qemu", Warning, bin+" not found",
			"Install QEMU (e.g. apt-get install qemu-system-x86 qemu-utils or qemu-system-arm qemu-utils) to enable the QEMU runtime.")
	}
	if _, imgErr := probes.lookPath("qemu-img"); imgErr != nil {
		return ok("qemu", Warning, found+" (qemu-img not found; disk operations may be limited)")
	}
	return ok("qemu", Warning, found)
}

func checkPodman() Check {
	return checkPodmanWith(defaultRuntimeProbes())
}

func checkPodmanWith(probes runtimeProbes) Check {
	found, err := probes.lookPath("podman")
	if err != nil {
		return fail("podman", Warning, "podman not found",
			"Install Podman (e.g. apt-get install podman) to enable the container runtime on non-KVM hosts.")
	}
	if probes.geteuid() == 0 {
		return ok("podman", Warning, found+" (rootful)")
	}
	out, infoErr := probes.execOutput(found, "info", "--format", "json")
	if infoErr != nil {
		return fail("podman", Warning, fmt.Sprintf("%s is not accessible: %v", found, infoErr),
			"Ensure podman is configured and accessible for the current user or run as root for rootful podman.")
	}
	var info struct {
		Host struct {
			Security struct {
				Rootless *bool `json:"rootless"`
			} `json:"security"`
		} `json:"host"`
	}
	if err := json.Unmarshal(out, &info); err == nil && info.Host.Security.Rootless != nil {
		if *info.Host.Security.Rootless {
			return ok("podman", Warning, found+" (rootless; bridge networking unavailable)")
		}
		return ok("podman", Warning, found+" (rootful)")
	}
	return ok("podman", Warning, found)
}

func checkKernel(imagesDir, name string) Check {
	path := filepath.Join(imagesDir, firstNonEmpty(name, "vmlinux"))
	if err := validateELF(path); err != nil {
		return fail("kernel", Critical, err.Error(),
			"Wait for automatic daemon bootstrap (`compute setup status --wait`), retry with `compute setup retry`, or run `computed init --images`.")
	}
	return ok("kernel", Critical, path)
}

func checkRootfs(imagesDir, name string) Check {
	path := filepath.Join(imagesDir, firstNonEmpty(name, "ubuntu-24.04.ext4"))
	if err := validateExt4(path); err != nil {
		return fail("rootfs", Critical, err.Error(),
			"Wait for automatic daemon bootstrap (`compute setup status --wait`), retry with `compute setup retry`, or run `computed init --images`.")
	}
	return ok("rootfs", Critical, path)
}

func checkSSHKey(path string) Check {
	if path == "" {
		path = filepath.Join(config.DefaultDataDir(), "images", "ssh", "id_ed25519")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fail("ssh_key", Critical, fmt.Sprintf("read %s: %v", path, err),
			"Wait for automatic daemon bootstrap (`compute setup status --wait`), retry with `compute setup retry`, or set COMPUTE_SSH_KEY_PATH to a valid key.")
	}
	if _, err := ssh.ParsePrivateKey(data); err != nil {
		return fail("ssh_key", Critical, fmt.Sprintf("%s is not a valid private key: %v", path, err),
			"Move the invalid key aside and run `compute setup retry` (or `computed init --images`); do not reuse a corrupted key.")
	}
	if info, err := os.Stat(path); err == nil && info.Mode().Perm()&0077 != 0 {
		return fail("ssh_key", Warning, fmt.Sprintf("%s permissions are %o", path, info.Mode().Perm()),
			"Run chmod 600 on the internal SSH key (it must not be group/world readable).")
	}
	return ok("ssh_key", Critical, path)
}

func checkImagesDir(path string) Check {
	if path == "" {
		return fail("images_dir", Critical, "images directory is empty", "Set COMPUTE_IMAGES_DIR.")
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return fail("images_dir", Critical, fmt.Sprintf("images directory %s is missing", path),
			"Create it or run `./scripts/install.sh`; the data volume must be mounted at /var/lib/compute.")
	}
	return ok("images_dir", Critical, path)
}

func checkDBWritable(dbPath string) Check {
	if dbPath == "" {
		return fail("database", Critical, "database path is empty", "Set COMPUTE_DB_PATH.")
	}
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fail("database", Critical, fmt.Sprintf("create %s: %v", dir, err), "Ensure the data directory is writable by the daemon.")
	}
	f, err := os.CreateTemp(dir, ".compute-write-check-*")
	if err != nil {
		return fail("database", Critical, fmt.Sprintf("write %s: %v", dir, err), "Ensure the data directory is writable by the daemon.")
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return ok("database", Critical, dbPath)
}

func checkCgroups() Check {
	data, err := os.ReadFile("/sys/fs/cgroup/cgroup.controllers")
	if err != nil {
		return fail("cgroups", Critical, fmt.Sprintf("cgroup v2 controllers unavailable: %v", err),
			"Use a cgroup v2 host and run computed with `cgroup: host` plus /sys/fs/cgroup mounted read-write.")
	}
	controllers := strings.Fields(string(data))
	present := map[string]bool{}
	for _, c := range controllers {
		present[c] = true
	}
	var missing []string
	for _, want := range []string{"cpu", "memory", "pids"} {
		if !present[want] {
			missing = append(missing, want)
		}
	}
	if len(missing) > 0 {
		return fail("cgroups", Warning, "missing controllers: "+strings.Join(missing, ", "),
			"Enable the missing controllers in the host's cgroup v2 hierarchy (see docs/install.md).")
	}
	return ok("cgroups", Critical, strings.Join(controllers, " "))
}

func checkBridge(name string) Check {
	if name == "" {
		name = "mft3br0"
	}
	if _, err := net.InterfaceByName(name); err != nil {
		return fail("bridge", Critical, fmt.Sprintf("interface %s is not up: %v", name, err),
			"Run scripts/host-prepare.sh (or restart computed with NET_ADMIN and host networking); the sandbox bridge must exist on the host.")
	}
	return ok("bridge", Critical, name)
}

func checkIPForward() Check {
	if runtime.GOOS != "linux" {
		return ok("ip_forward", Info, "skipped (non-linux)")
	}
	data, err := os.ReadFile("/proc/sys/net/ipv4/ip_forward")
	if err != nil {
		return ok("ip_forward", Info, fmt.Sprintf("skipped (%v)", err))
	}
	if strings.TrimSpace(string(data)) != "1" {
		return fail("ip_forward", Warning, "net.ipv4.ip_forward is disabled",
			"Enable IPv4 forwarding on the host: sudo sysctl -w net.ipv4.ip_forward=1")
	}
	return ok("ip_forward", Info, "enabled (1)")
}

func checkFirewallConflictsWith(bridgeName string, probes runtimeProbes) Check {
	if runtime.GOOS != "linux" {
		return ok("firewall_conflicts", Info, "skipped (non-linux)")
	}
	if probes.execOutput == nil {
		return ok("firewall_conflicts", Info, "skipped (no exec probe)")
	}
	if bridgeName == "" {
		bridgeName = "mft3br0"
	}
	if _, err := probes.execOutput("nft", "list", "table", "inet", "compute"); err != nil {
		return ok("firewall_conflicts", Info, "nftables table inet compute not active")
	}

	var conflicts []string
	for _, chain := range []string{"FORWARD", "INPUT"} {
		out, err := probes.execOutput("iptables", "-w", "-S", chain)
		if err != nil {
			// Skip cleanly when iptables is absent or caller lacks CAP_NET_ADMIN.
			return ok("firewall_conflicts", Info, "skipped (iptables unavailable or insufficient privileges)")
		}
		for _, line := range strings.Split(string(out), "\n") {
			line = strings.TrimSpace(line)
			if isConflictingLegacyIptablesRule(line, bridgeName) {
				conflicts = append(conflicts, line)
			}
		}
	}

	if len(conflicts) > 0 {
		return fail("firewall_conflicts", Warning,
			fmt.Sprintf("%d stale legacy iptables rule(s) conflict with nftables (e.g. %s)", len(conflicts), conflicts[0]),
			fmt.Sprintf("Restart computed so TeardownLegacyBridgeRules cleans stale rules, or manually remove legacy iptables rules referencing %s / COMPUTE_* chains.", bridgeName))
	}
	return ok("firewall_conflicts", Info, "no conflicting legacy iptables rules")
}

func isConflictingLegacyIptablesRule(line, bridgeName string) bool {
	if !strings.HasPrefix(line, "-A ") {
		return false
	}
	tokens := strings.Fields(line)
	if len(tokens) < 3 {
		return false
	}
	hasBridgeOrTAP := false
	hasDrop := false
	for i := 2; i < len(tokens); i++ {
		switch tokens[i] {
		case "-j":
			if i+1 < len(tokens) {
				target := tokens[i+1]
				switch target {
				case "COMPUTE_EGRESS", "COMPUTE_HOST_IN", "COMPUTE_ISO_FWD", "COMPUTE_ISO_IN", "COMPUTE_ISO_OUT":
					return true
				case "DROP":
					hasDrop = true
				}
				i++
			}
		case "-i", "-o":
			if i+1 < len(tokens) {
				iface := tokens[i+1]
				if (bridgeName != "" && iface == bridgeName) ||
					strings.HasPrefix(iface, "mftap-") ||
					strings.HasPrefix(iface, "cmptap-") {
					hasBridgeOrTAP = true
				}
				i++
			}
		}
	}
	return hasBridgeOrTAP && hasDrop
}

func checkDiskSpace(path string, minMB int64) Check {
	if minMB <= 0 {
		minMB = 512
	}
	availMB, err := statfsMB(path)
	if err != nil {
		return fail("disk_space", Warning, fmt.Sprintf("statfs %s: %v", path, err), "Ensure the data directory is on a mounted filesystem.")
	}
	if availMB < minMB {
		return fail("disk_space", Warning, fmt.Sprintf("only %d MB free (minimum %d MB)", availMB, minMB),
			"Free disk space or lower COMPUTE_MIN_FREE_DISK_MB; base images and VM disks need room.")
	}
	return ok("disk_space", Warning, fmt.Sprintf("%d MB free", availMB))
}

func checkJailer(enabled bool, path string) Check {
	if !enabled {
		return ok("jailer", Info, "disabled")
	}
	if path == "" {
		path = "/usr/local/bin/jailer"
	}
	if info, err := os.Stat(path); err == nil && info.Mode().Perm()&0111 != 0 {
		return ok("jailer", Critical, path)
	}
	return fail("jailer", Critical, path+" is not executable", "Install jailer or set COMPUTE_JAILER_BIN; disable with COMPUTE_JAILER_ENABLED=false.")
}

func validateELF(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	defer f.Close()
	head := make([]byte, 4)
	if _, err := f.Read(head); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if string(head) != "\x7fELF" {
		return fmt.Errorf("%s is not an ELF kernel", path)
	}
	return nil
}

func validateExt4(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	defer f.Close()
	if _, err := f.Seek(1024+56, 0); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	magic := make([]byte, 2)
	if _, err := f.Read(magic); err != nil {
		return fmt.Errorf("%s is not an ext4 image: %w", path, err)
	}
	if magic[0] != 0x53 || magic[1] != 0xEF {
		return fmt.Errorf("%s is not an ext4 image", path)
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
