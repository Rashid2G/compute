package runtime

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"
)

const probeTimeout = 3 * time.Second

// Package-level hooks allow unit tests to exercise host probing deterministically.
var (
	kvmOpenCheck = defaultKVMOpenCheck
	lookPathFn   = exec.LookPath
	statFn       = os.Stat
	geteuidFn    = os.Geteuid
	runCmdFn     = defaultRunCmd
)

func defaultKVMOpenCheck(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return f.Close()
}

func defaultRunCmd(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	return cmd.CombinedOutput()
}

// ProbeKVM reports whether /dev/kvm is present and accessible for read/write.
func ProbeKVM() (bool, string) {
	const kvmPath = "/dev/kvm"
	if _, err := statFn(kvmPath); err != nil {
		if os.IsNotExist(err) {
			return false, "/dev/kvm not present (hardware virtualization unavailable)"
		}
		return false, fmt.Sprintf("cannot stat /dev/kvm: %v", err)
	}
	if err := kvmOpenCheck(kvmPath); err != nil {
		return false, fmt.Sprintf("/dev/kvm not accessible: %v", err)
	}
	return true, ""
}

// ProbeFirecracker inspects the host for Firecracker, optional Jailer, and KVM availability.
func ProbeFirecracker(bin, jailerBin string) Capabilities {
	caps := Capabilities{
		Kind:               KindFirecracker,
		RequiresKVM:        true,
		SupportsSuspend:    true,
		SupportsDiskExport: true,
		SupportsConsole:    true,
		SupportsBridgeNet:  true,
		Features: map[string]bool{
			"jailer": false,
			"vsock":  true,
		},
	}

	resolvedBin, err := resolveExecutable(bin, "firecracker", "/usr/local/bin/firecracker")
	if err != nil {
		caps.ReasonUnavailable = fmt.Sprintf("firecracker binary not found: %v", err)
		return caps
	}

	if jailerPath, jErr := resolveExecutable(jailerBin, "jailer", "/usr/local/bin/jailer"); jErr == nil && jailerPath != "" {
		caps.Features["jailer"] = true
	}

	caps.Version = readVersionLine(resolvedBin, "--version")

	kvmOK, kvmReason := ProbeKVM()
	if !kvmOK {
		caps.ReasonUnavailable = kvmReason
		return caps
	}

	caps.Available = true
	return caps
}

// ProbeQEMU inspects the host for QEMU system emulator and KVM availability.
func ProbeQEMU(bin string) Capabilities {
	caps := Capabilities{
		Kind:               KindQEMU,
		RequiresKVM:        true,
		SupportsSuspend:    false,
		SupportsDiskExport: true,
		SupportsConsole:    true,
		SupportsBridgeNet:  true,
		Features:           map[string]bool{},
	}

	defaultName := "qemu-system-x86_64"
	if goruntime.GOARCH == "arm64" {
		defaultName = "qemu-system-aarch64"
	}

	resolvedBin, err := resolveExecutable(bin, defaultName, "/usr/bin/"+defaultName)
	if err != nil {
		caps.ReasonUnavailable = fmt.Sprintf("qemu binary not found: %v", err)
		return caps
	}

	if _, imgErr := resolveExecutable("", "qemu-img", "/usr/bin/qemu-img"); imgErr == nil {
		caps.Features["qemu_img"] = true
	} else {
		caps.Features["qemu_img"] = false
	}

	caps.Version = readVersionLine(resolvedBin, "--version")

	kvmOK, kvmReason := ProbeKVM()
	if !kvmOK {
		caps.ReasonUnavailable = kvmReason
		return caps
	}

	caps.Available = true
	return caps
}

// ProbePodman inspects the host for Podman and detects whether it operates in rootful or rootless mode.
func ProbePodman(bin string) Capabilities {
	caps := Capabilities{
		Kind:               KindPodman,
		RequiresKVM:        false,
		SupportsSuspend:    false,
		SupportsDiskExport: true,
		SupportsConsole:    true,
		SupportsBridgeNet:  true,
		Features:           map[string]bool{},
	}

	resolvedBin, err := resolveExecutable(bin, "podman", "/usr/bin/podman")
	if err != nil {
		caps.ReasonUnavailable = fmt.Sprintf("podman binary not found: %v", err)
		return caps
	}

	caps.Version = readVersionLine(resolvedBin, "--version")

	rootless, modeOK := detectPodmanRootless(resolvedBin)
	if modeOK {
		caps.Features["rootless"] = rootless
		caps.Features["rootful"] = !rootless
	} else {
		isRoot := geteuidFn() == 0
		caps.Features["rootless"] = !isRoot
		caps.Features["rootful"] = isRoot
	}

	caps.Available = true
	return caps
}

func detectPodmanRootless(bin string) (rootless bool, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()

	out, err := runCmdFn(ctx, bin, "info", "--format", "{{.Host.Security.Rootless}}")
	if err != nil {
		return false, false
	}
	switch strings.ToLower(strings.TrimSpace(string(out))) {
	case "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}

func resolveExecutable(explicit string, fallbackNames ...string) (string, error) {
	candidates := make([]string, 0, len(fallbackNames)+1)
	if strings.TrimSpace(explicit) != "" {
		candidates = append(candidates, strings.TrimSpace(explicit))
	} else {
		candidates = append(candidates, fallbackNames...)
	}

	var lastErr error
	for _, cand := range candidates {
		if filepath.IsAbs(cand) {
			fi, err := statFn(cand)
			if err != nil {
				lastErr = err
				continue
			}
			if fi.IsDir() || fi.Mode()&0111 == 0 {
				lastErr = fmt.Errorf("%s is not executable", cand)
				continue
			}
			return cand, nil
		}
		if p, err := lookPathFn(cand); err == nil {
			return p, nil
		} else {
			lastErr = err
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no candidate binary specified")
	}
	return "", lastErr
}

func readVersionLine(bin string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()

	out, err := runCmdFn(ctx, bin, args...)
	if err != nil && len(out) == 0 {
		return ""
	}
	text := strings.TrimSpace(string(out))
	if text == "" {
		return ""
	}
	if idx := strings.IndexByte(text, '\n'); idx >= 0 {
		return strings.TrimSpace(text[:idx])
	}
	return text
}
