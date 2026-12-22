package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Rashid2G/compute/pkg/api"
)

// ProtocolVersion is the worker protocol version advertised by this agent.
const ProtocolVersion = 2

// FeaturePodmanDefaultBaseImage indicates the worker's Podman driver knows how
// to build the local default base image (localhost/compute-base:ubuntu-24.04)
// on demand instead of trying to pull it from a remote registry.
const FeaturePodmanDefaultBaseImage = "podman_default_base_image"

// DefaultWorkerFeatures lists the optional capabilities supported by this agent.
var DefaultWorkerFeatures = []string{"multi_runtime", "virtual_networks", "node_dns", FeaturePodmanDefaultBaseImage}

type runtimeProbe struct {
	arch       string
	openKVM    func() error
	statFile   func(string) (os.FileInfo, error)
	lookPath   func(string) (string, error)
	execOutput func(name string, args ...string) ([]byte, error)
	geteuid    func() int
}

func defaultRuntimeProbe() runtimeProbe {
	return runtimeProbe{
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
			// Kill the entire process group on timeout and bound pipe draining so
			// descendant processes (e.g., podman's catatonit) cannot hold stdout open
			// and stall the worker handshake past the context deadline.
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
		geteuid: os.Geteuid,
	}
}

var (
	cpuSampleMu    sync.Mutex
	prevCPUIdle    uint64
	prevCPUTotal   uint64
	hasPrevCPUSamp bool
)

// DetectUnderlayIP determines the worker host's primary non-loopback IP address
// suitable for reaching controlPlaneAddr (URL, host:port, or bare host).
// It prefers an outbound UDP route lookup toward the control plane and falls
// back to enumerating active non-loopback network interfaces.
func DetectUnderlayIP(controlPlaneAddr string) string {
	if host := extractControlPlaneHost(controlPlaneAddr); host != "" {
		if ip := dialLocalIP(host); ip != "" {
			return ip
		}
	}
	return firstNonLoopbackIPv4()
}

func extractControlPlaneHost(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Hostname() != "" {
			return u.Hostname()
		}
	}
	if h, _, err := net.SplitHostPort(s); err == nil && h != "" {
		return h
	}
	return strings.Trim(s, "[]")
}

func dialLocalIP(host string) string {
	target := net.JoinHostPort(host, "80")
	conn, err := net.DialTimeout("udp", target, 2*time.Second)
	if err != nil {
		return ""
	}
	defer conn.Close()
	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || addr == nil || addr.IP == nil {
		return ""
	}
	if addr.IP.IsLoopback() || addr.IP.IsUnspecified() {
		return ""
	}
	if v4 := addr.IP.To4(); v4 != nil {
		return v4.String()
	}
	return addr.IP.String()
}

func firstNonLoopbackIPv4() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() {
				continue
			}
			if v4 := ip.To4(); v4 != nil {
				return v4.String()
			}
		}
	}
	return ""
}

func DetectCapabilities() map[string]interface{} {
	var st syscall.Statfs_t
	diskTotal := uint64(0)
	diskAvail := uint64(0)
	if syscall.Statfs("/", &st) == nil {
		bsize := uint64(st.Bsize)
		diskTotal = st.Blocks * bsize / (1024 * 1024)
		diskAvail = st.Bavail * bsize / (1024 * 1024)
	}
	memTotal := uint64(0)
	memAvail := uint64(0)
	var memFree uint64
	if f, e := os.Open("/proc/meminfo"); e == nil {
		s := bufio.NewScanner(f)
		for s.Scan() {
			p := strings.Fields(s.Text())
			if len(p) < 2 {
				continue
			}
			switch p[0] {
			case "MemTotal:":
				n, _ := strconv.ParseUint(p[1], 10, 64)
				memTotal = n / 1024
			case "MemAvailable:":
				n, _ := strconv.ParseUint(p[1], 10, 64)
				memAvail = n / 1024
			case "MemFree:":
				n, _ := strconv.ParseUint(p[1], 10, 64)
				memFree = n / 1024
			}
		}
		f.Close()
	}
	if memAvail == 0 && memFree > 0 {
		memAvail = memFree
	}
	_, kvmErr := os.Stat("/dev/kvm")
	return map[string]interface{}{
		"architecture":        runtime.GOARCH,
		"vcpus":               runtime.NumCPU(),
		"cpus":                runtime.NumCPU(),
		"memory_mb":           memTotal,
		"memory_available_mb": memAvail,
		"disk_mb":             diskTotal,
		"disk_available_mb":   diskAvail,
		"virtualization":      kvmErr == nil,
		"cpu_usage_percent":   sampleCPUUsagePercent(),
	}
}

func sampleCPUUsagePercent() float64 {
	if b, err := os.ReadFile("/proc/stat"); err == nil {
		lines := strings.Split(string(b), "\n")
		if len(lines) > 0 {
			fields := strings.Fields(lines[0])
			if len(fields) >= 5 && fields[0] == "cpu" {
				var total, idle uint64
				for i, f := range fields[1:] {
					v, _ := strconv.ParseUint(f, 10, 64)
					total += v
					if i == 3 || i == 4 { // idle + iowait
						idle += v
					}
				}
				cpuSampleMu.Lock()
				hadPrev := hasPrevCPUSamp
				pIdle, pTotal := prevCPUIdle, prevCPUTotal
				prevCPUIdle, prevCPUTotal = idle, total
				hasPrevCPUSamp = true
				cpuSampleMu.Unlock()
				if hadPrev && total > pTotal {
					dTotal := float64(total - pTotal)
					dIdle := float64(idle - pIdle)
					usage := ((dTotal - dIdle) / dTotal) * 100.0
					if usage < 0 {
						usage = 0
					}
					if usage > 100 {
						usage = 100
					}
					return usage
				}
			}
		}
	}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		fields := strings.Fields(string(b))
		if len(fields) >= 1 {
			if load1, err := strconv.ParseFloat(fields[0], 64); err == nil {
				cpus := float64(runtime.NumCPU())
				if cpus < 1 {
					cpus = 1
				}
				usage := (load1 / cpus) * 100.0
				if usage < 0 {
					usage = 0
				}
				if usage > 100 {
					usage = 100
				}
				return usage
			}
		}
	}
	return 0
}

// DetectFirecrackerVersion returns the Firecracker version string reported by binPath, or "".
func DetectFirecrackerVersion(binPath string) string {
	binPath = strings.TrimSpace(binPath)
	if binPath == "" {
		binPath = "firecracker"
	}
	resolved, err := exec.LookPath(binPath)
	if err != nil {
		return ""
	}
	out, err := exec.Command(resolved, "--version").Output()
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(out))
	for _, f := range fields {
		if strings.HasPrefix(f, "v") && len(f) > 1 {
			return f
		}
	}
	if len(fields) >= 2 && strings.EqualFold(fields[0], "Firecracker") {
		return fields[1]
	}
	return strings.TrimSpace(string(out))
}

// DetectRuntimes probes the host for supported sandbox runtimes (firecracker,
// qemu, and podman) and returns their capability metadata.
func DetectRuntimes(firecrackerBin string, jailerEnabled bool) map[string]api.RuntimeCapability {
	return detectRuntimes(firecrackerBin, jailerEnabled, defaultRuntimeProbe())
}

func detectRuntimes(firecrackerBin string, jailerEnabled bool, p runtimeProbe) map[string]api.RuntimeCapability {
	kvmErr := p.openKVM()
	kvmOK := kvmErr == nil

	return map[string]api.RuntimeCapability{
		"firecracker": probeFirecrackerRuntime(firecrackerBin, jailerEnabled, kvmOK, kvmErr, p),
		"qemu":        probeQEMURuntime(kvmOK, kvmErr, p),
		"podman":      probePodmanRuntime(p),
	}
}

func resolveExecutable(bin string, p runtimeProbe) (string, error) {
	bin = strings.TrimSpace(bin)
	if bin == "" {
		return "", fmt.Errorf("binary path is empty")
	}
	if info, err := p.statFile(bin); err == nil {
		if info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			return bin, nil
		}
		return "", fmt.Errorf("%s is not executable", bin)
	}
	if found, err := p.lookPath(bin); err == nil {
		return found, nil
	}
	if base := filepath.Base(bin); base != bin {
		if found, err := p.lookPath(base); err == nil {
			return found, nil
		}
	}
	return "", fmt.Errorf("%s not found", bin)
}

func probeFirecrackerRuntime(firecrackerBin string, jailerEnabled, kvmOK bool, kvmErr error, p runtimeProbe) api.RuntimeCapability {
	if strings.TrimSpace(firecrackerBin) == "" {
		firecrackerBin = "firecracker"
	}
	resolved, binErr := resolveExecutable(firecrackerBin, p)
	binOK := binErr == nil

	cap := api.RuntimeCapability{
		Kind:               "firecracker",
		RequiresKVM:        true,
		SupportsSuspend:    true,
		SupportsDiskExport: true,
		SupportsConsole:    true,
		SupportsBridgeNet:  true,
		Features: map[string]bool{
			"kvm":       kvmOK,
			"jailer":    jailerEnabled,
			"snapshots": true,
			"vsock":     true,
		},
	}

	if binOK {
		if out, err := p.execOutput(resolved, "--version"); err == nil {
			cap.Version = parseFirecrackerVersion(string(out))
		}
	}

	var reasons []string
	if !kvmOK {
		reasons = append(reasons, fmt.Sprintf("/dev/kvm unavailable: %v", kvmErr))
	}
	if !binOK {
		reasons = append(reasons, fmt.Sprintf("firecracker binary: %v", binErr))
	}
	if len(reasons) == 0 {
		cap.Available = true
	} else {
		cap.ReasonUnavailable = strings.Join(reasons, "; ")
	}
	return cap
}

func parseFirecrackerVersion(out string) string {
	fields := strings.Fields(out)
	for _, f := range fields {
		if strings.HasPrefix(f, "v") && len(f) > 1 {
			return f
		}
	}
	if len(fields) >= 2 && strings.EqualFold(fields[0], "Firecracker") {
		return fields[1]
	}
	return strings.TrimSpace(out)
}

func qemuSystemBinaryForArch(arch string) string {
	switch arch {
	case "amd64":
		return "qemu-system-x86_64"
	case "arm64":
		return "qemu-system-aarch64"
	default:
		return "qemu-system-x86_64"
	}
}

func probeQEMURuntime(kvmOK bool, kvmErr error, p runtimeProbe) api.RuntimeCapability {
	qemuBinName := qemuSystemBinaryForArch(p.arch)
	qemuPath, qemuErr := p.lookPath(qemuBinName)
	qemuOK := qemuErr == nil
	_, imgErr := p.lookPath("qemu-img")
	qemuImgOK := imgErr == nil

	cap := api.RuntimeCapability{
		Kind:               "qemu",
		RequiresKVM:        true,
		SupportsSuspend:    false,
		SupportsDiskExport: true,
		SupportsConsole:    true,
		SupportsBridgeNet:  true,
		Features: map[string]bool{
			"kvm":      kvmOK,
			"qemu_img": qemuImgOK,
		},
	}

	if qemuOK {
		if out, err := p.execOutput(qemuPath, "--version"); err == nil {
			cap.Version = parseQEMUVersion(string(out))
		}
	}

	var reasons []string
	if !kvmOK {
		reasons = append(reasons, fmt.Sprintf("/dev/kvm unavailable: %v", kvmErr))
	}
	if !qemuOK {
		reasons = append(reasons, fmt.Sprintf("%s not found", qemuBinName))
	}
	if !qemuImgOK {
		reasons = append(reasons, "qemu-img not found")
	}
	if len(reasons) == 0 {
		cap.Available = true
	} else {
		cap.ReasonUnavailable = strings.Join(reasons, "; ")
	}
	return cap
}

func parseQEMUVersion(out string) string {
	// Typical first line: "QEMU emulator version 8.2.2 (Debian ...)"
	line := strings.SplitN(strings.TrimSpace(out), "\n", 2)[0]
	fields := strings.Fields(line)
	for i, f := range fields {
		if strings.EqualFold(f, "version") && i+1 < len(fields) {
			return fields[i+1]
		}
	}
	return strings.TrimSpace(line)
}

func probePodmanRuntime(p runtimeProbe) api.RuntimeCapability {
	podmanPath, err := p.lookPath("podman")
	if err != nil {
		return api.RuntimeCapability{
			Kind:               "podman",
			Available:          false,
			RequiresKVM:        false,
			SupportsSuspend:    false,
			SupportsDiskExport: false,
			SupportsConsole:    true,
			SupportsBridgeNet:  false,
			ReasonUnavailable:  "podman binary not found",
			Features: map[string]bool{
				"rootful":    false,
				"rootless":   false,
				"bridge_net": false,
			},
		}
	}

	cap := api.RuntimeCapability{
		Kind:               "podman",
		Available:          true,
		RequiresKVM:        false,
		SupportsSuspend:    false,
		SupportsDiskExport: false,
		SupportsConsole:    true,
	}

	if out, err := p.execOutput(podmanPath, "--version"); err == nil {
		cap.Version = parsePodmanVersion(string(out))
	}

	rootful := p.geteuid() == 0
	if !rootful {
		if out, err := p.execOutput(podmanPath, "info", "--format", "json"); err == nil {
			if isRootless, ok := parsePodmanInfoRootless(out); ok && !isRootless {
				rootful = true
			}
		}
	} else {
		// Honor explicit rootless report even if euid appears 0 (e.g. user namespace).
		if out, err := p.execOutput(podmanPath, "info", "--format", "json"); err == nil {
			if isRootless, ok := parsePodmanInfoRootless(out); ok && isRootless {
				rootful = false
			}
		}
	}

	cap.SupportsBridgeNet = rootful
	cap.Features = map[string]bool{
		"rootful":    rootful,
		"rootless":   !rootful,
		"bridge_net": rootful,
	}
	if !rootful {
		cap.ReasonUnavailable = "podman is rootless-only; bridge networking requires rootful podman"
	}
	return cap
}

func parsePodmanVersion(out string) string {
	// Typical output: "podman version 4.9.3"
	line := strings.SplitN(strings.TrimSpace(out), "\n", 2)[0]
	fields := strings.Fields(line)
	for i, f := range fields {
		if strings.EqualFold(f, "version") && i+1 < len(fields) {
			return fields[i+1]
		}
	}
	return strings.TrimSpace(line)
}

func parsePodmanInfoRootless(data []byte) (rootless bool, ok bool) {
	var info struct {
		Host struct {
			Security struct {
				Rootless *bool `json:"rootless"`
			} `json:"security"`
		} `json:"host"`
	}
	if err := json.Unmarshal(data, &info); err != nil {
		return false, false
	}
	if info.Host.Security.Rootless == nil {
		return false, false
	}
	return *info.Host.Security.Rootless, true
}
