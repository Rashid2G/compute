package runtime

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"
)

type fakeDriver struct {
	kind Kind
	caps Capabilities
}

func (f *fakeDriver) Kind() Kind                         { return f.kind }
func (f *fakeDriver) Probe(context.Context) Capabilities { return f.caps }
func (f *fakeDriver) Prepare(context.Context, SandboxSpec) (*PreparedSandbox, error) {
	return nil, ErrUnsupported
}
func (f *fakeDriver) Start(context.Context, *PreparedSandbox, *NetAttachment) (RuntimeHandle, error) {
	return RuntimeHandle{}, ErrUnsupported
}
func (f *fakeDriver) Stop(context.Context, *SandboxInstance, time.Duration) error {
	return ErrUnsupported
}
func (f *fakeDriver) Delete(context.Context, *SandboxInstance) error { return ErrUnsupported }
func (f *fakeDriver) Status(context.Context, *SandboxInstance) (RuntimeState, error) {
	return NewRuntimeState(StateUnknown, 0, ""), ErrUnsupported
}
func (f *fakeDriver) Reconcile(context.Context, []SandboxInstance) ([]ReconcileEvent, error) {
	return nil, ErrUnsupported
}
func (f *fakeDriver) Exec(context.Context, *SandboxInstance, ExecRequest) (ExecResult, error) {
	return ExecResult{}, ErrUnsupported
}
func (f *fakeDriver) OpenConsole(context.Context, *SandboxInstance, ConsoleOpts) (io.ReadWriteCloser, error) {
	return nil, ErrUnsupported
}
func (f *fakeDriver) ExportTemplate(context.Context, *SandboxInstance, ExportDest) (ExportResult, error) {
	return ExportResult{}, ErrUnsupported
}
func (f *fakeDriver) Suspend(context.Context, *SandboxInstance, SuspendDest) (SuspendResult, error) {
	return SuspendResult{}, ErrUnsupported
}
func (f *fakeDriver) Resume(context.Context, SandboxSpec, SuspendDest, *NetAttachment) (RuntimeHandle, error) {
	return RuntimeHandle{}, ErrUnsupported
}

func TestNormalizeKindAndValidKind(t *testing.T) {
	tests := []struct {
		in      string
		want    Kind
		wantErr bool
	}{
		{"", KindFirecracker, false},
		{"  ", KindFirecracker, false},
		{"firecracker", KindFirecracker, false},
		{"FIRECRACKER", KindFirecracker, false},
		{"microvm", KindFirecracker, false},
		{"qemu", KindQEMU, false},
		{"full-vm", KindQEMU, false},
		{"fullvm", KindQEMU, false},
		{"Full-VM", KindQEMU, false},
		{"podman", KindPodman, false},
		{"container", KindPodman, false},
		{"oci", KindPodman, false},
		{"docker", "", true},
		{"unknown", "", true},
	}

	for _, tc := range tests {
		got, err := NormalizeKind(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("NormalizeKind(%q): expected error, got %q", tc.in, got)
			}
			if !errors.Is(err, ErrInvalidSpec) {
				t.Errorf("NormalizeKind(%q): expected ErrInvalidSpec, got %v", tc.in, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("NormalizeKind(%q): unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeKind(%q): got %q, want %q", tc.in, got, tc.want)
		}
		if !ValidKind(got) {
			t.Errorf("ValidKind(%q): expected true", got)
		}
	}

	if ValidKind(Kind("bogus")) {
		t.Errorf("ValidKind(bogus): expected false")
	}
}

func TestRuntimeStateHelpers(t *testing.T) {
	for _, st := range []State{StateRunning, StateStopped, StatePaused, StateUnknown} {
		rs := NewRuntimeState(st, 42, "detail")
		if rs.State() != st {
			t.Errorf("NewRuntimeState(%q).State() = %q", st, rs.State())
		}
		if rs.PID != 42 || rs.Detail != "detail" {
			t.Errorf("unexpected PID/Detail: %+v", rs)
		}
	}
}

func TestRegistryGetListProbeDefault(t *testing.T) {
	ctx := context.Background()
	reg := NewRegistry(
		&fakeDriver{kind: KindPodman, caps: Capabilities{Kind: KindPodman, Available: true, SupportsSuspend: false}},
		&fakeDriver{kind: KindQEMU, caps: Capabilities{Kind: KindQEMU, Available: false, ReasonUnavailable: "no kvm"}},
		&fakeDriver{kind: KindFirecracker, caps: Capabilities{Kind: KindFirecracker, Available: false, ReasonUnavailable: "no kvm"}},
		nil,
		&fakeDriver{kind: Kind("invalid")},
	)

	list := reg.List()
	if len(list) != 3 {
		t.Fatalf("expected 3 drivers, got %d", len(list))
	}
	if list[0].Kind() != KindFirecracker || list[1].Kind() != KindQEMU || list[2].Kind() != KindPodman {
		t.Fatalf("unexpected list order: %v, %v, %v", list[0].Kind(), list[1].Kind(), list[2].Kind())
	}

	// Alias lookup
	d, err := reg.Get("microvm")
	if err != nil || d.Kind() != KindFirecracker {
		t.Fatalf("Get(microvm) = %v, %v; want firecracker", d, err)
	}
	d, err = reg.Get("full-vm")
	if err != nil || d.Kind() != KindQEMU {
		t.Fatalf("Get(full-vm) = %v, %v; want qemu", d, err)
	}
	d, err = reg.Get("oci")
	if err != nil || d.Kind() != KindPodman {
		t.Fatalf("Get(oci) = %v, %v; want podman", d, err)
	}
	if _, err := reg.Get("bogus"); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("Get(bogus) err = %v; want ErrInvalidSpec", err)
	}

	emptyReg := NewRegistry()
	if _, err := emptyReg.Get(KindPodman); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty Get(podman) err = %v; want ErrNotFound", err)
	}
	if got := emptyReg.DefaultKind(ctx); got != KindFirecracker {
		t.Fatalf("empty DefaultKind = %q; want firecracker", got)
	}

	all := reg.ProbeAll(ctx)
	if len(all) != 3 {
		t.Fatalf("ProbeAll len = %d; want 3", len(all))
	}
	if all[KindPodman].Available != true || all[KindFirecracker].Available != false {
		t.Fatalf("unexpected ProbeAll caps: %+v", all)
	}

	avail := reg.AvailableKinds(ctx)
	if len(avail) != 1 || avail[0] != KindPodman {
		t.Fatalf("AvailableKinds = %v; want [podman]", avail)
	}
	if got := reg.DefaultKind(ctx); got != KindPodman {
		t.Fatalf("DefaultKind = %q; want podman", got)
	}

	// Register available QEMU -> prefers QEMU over Podman
	reg.Register(&fakeDriver{kind: KindQEMU, caps: Capabilities{Kind: KindQEMU, Available: true}})
	if got := reg.DefaultKind(ctx); got != KindQEMU {
		t.Fatalf("DefaultKind with QEMU available = %q; want qemu", got)
	}

	// Register available Firecracker -> prefers Firecracker over QEMU and Podman
	reg.Register(&fakeDriver{kind: KindFirecracker, caps: Capabilities{Kind: KindFirecracker, Available: true}})
	if got := reg.DefaultKind(ctx); got != KindFirecracker {
		t.Fatalf("DefaultKind with Firecracker available = %q; want firecracker", got)
	}
}

func TestProbeHelpersWithStubs(t *testing.T) {
	origKVM := kvmOpenCheck
	origLook := lookPathFn
	origStat := statFn
	origEuid := geteuidFn
	origRun := runCmdFn
	t.Cleanup(func() {
		kvmOpenCheck = origKVM
		lookPathFn = origLook
		statFn = origStat
		geteuidFn = origEuid
		runCmdFn = origRun
	})

	statFn = func(path string) (os.FileInfo, error) {
		return nil, nil
	}
	kvmOpenCheck = func(string) error { return nil }
	lookPathFn = func(file string) (string, error) {
		switch file {
		case "firecracker":
			return "/usr/local/bin/firecracker", nil
		case "jailer":
			return "/usr/local/bin/jailer", nil
		case "qemu-system-x86_64", "qemu-system-aarch64":
			return "/usr/bin/" + file, nil
		case "qemu-img":
			return "/usr/bin/qemu-img", nil
		case "podman":
			return "/usr/bin/podman", nil
		default:
			return "", errors.New("not found")
		}
	}

	runCmdFn = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "--version" {
			return []byte(name + " v1.2.3\nextra line"), nil
		}
		if len(args) >= 3 && args[0] == "info" {
			return []byte("true\n"), nil
		}
		return nil, errors.New("unexpected")
	}

	fc := ProbeFirecracker("", "")
	if !fc.Available || !fc.RequiresKVM || !fc.SupportsSuspend || !fc.Features["jailer"] || !fc.Features["vsock"] {
		t.Fatalf("unexpected firecracker caps: %+v", fc)
	}
	if fc.Version != "/usr/local/bin/firecracker v1.2.3" {
		t.Fatalf("unexpected firecracker version: %q", fc.Version)
	}

	qemu := ProbeQEMU("")
	if !qemu.Available || !qemu.RequiresKVM || !qemu.SupportsSuspend || !qemu.Features["qemu_img"] {
		t.Fatalf("unexpected qemu caps: %+v", qemu)
	}

	podmanRootless := ProbePodman("")
	if !podmanRootless.Available || podmanRootless.RequiresKVM || podmanRootless.SupportsSuspend {
		t.Fatalf("unexpected podman caps: %+v", podmanRootless)
	}
	if !podmanRootless.Features["rootless"] || podmanRootless.Features["rootful"] {
		t.Fatalf("expected rootless podman features, got %+v", podmanRootless.Features)
	}

	// Rootful podman via podman info
	runCmdFn = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if len(args) >= 3 && args[0] == "info" {
			return []byte("false\n"), nil
		}
		return []byte("podman version 5.0.0"), nil
	}
	podmanRootful := ProbePodman("")
	if podmanRootful.Features["rootless"] || !podmanRootful.Features["rootful"] {
		t.Fatalf("expected rootful podman features, got %+v", podmanRootful.Features)
	}

	// KVM unavailable should disable Firecracker and QEMU while leaving Podman available
	kvmOpenCheck = func(string) error { return errors.New("permission denied") }
	fcNoKVM := ProbeFirecracker("", "")
	if fcNoKVM.Available || fcNoKVM.ReasonUnavailable == "" {
		t.Fatalf("expected firecracker unavailable without KVM, got %+v", fcNoKVM)
	}
	qemuNoKVM := ProbeQEMU("")
	if qemuNoKVM.Available || qemuNoKVM.ReasonUnavailable == "" {
		t.Fatalf("expected qemu unavailable without KVM, got %+v", qemuNoKVM)
	}
	if !ProbePodman("").Available {
		t.Fatalf("expected podman available without KVM")
	}

	// Podman rootful fallback when info command fails
	runCmdFn = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		return nil, errors.New("fail")
	}
	geteuidFn = func() int { return 0 }
	pf := ProbePodman("")
	if !pf.Features["rootful"] || pf.Features["rootless"] {
		t.Fatalf("expected rootful fallback for euid 0, got %+v", pf.Features)
	}
}
