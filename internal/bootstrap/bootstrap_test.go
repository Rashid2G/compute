package bootstrap

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPaths(t *testing.T) {
	p := Paths("/srv/compute/images")
	if p.KernelPath != "/srv/compute/images/vmlinux" {
		t.Errorf("KernelPath = %q", p.KernelPath)
	}
	if p.FirecrackerRootfsPath != "/srv/compute/images/rootfs.ext4" {
		t.Errorf("FirecrackerRootfsPath = %q", p.FirecrackerRootfsPath)
	}
	if p.QemuImagePath != "/srv/compute/images/qemu.qcow2" {
		t.Errorf("QemuImagePath = %q", p.QemuImagePath)
	}

	def := Paths("")
	if def.KernelPath != filepath.Join(DefaultImagesDir, "vmlinux") {
		t.Errorf("default KernelPath = %q", def.KernelPath)
	}
}

func TestInitScript(t *testing.T) {
	script := InitScript()
	mustContain := []string{
		"#!/bin/sh",
		"mount -t proc proc /proc",
		"mount -t sysfs sysfs /sys",
		"mount -t devtmpfs devtmpfs /dev",
		"mount -t devpts devpts /dev/pts",
		"mount -t tmpfs tmpfs /run",
		"mount -t tmpfs tmpfs /tmp",
		"compute.hostname=",
		"compute.ip=",
		"compute.gw=",
		"compute.dns=",
		"/etc/hosts",
		"127.0.0.1 localhost %s",
		"ip route replace default via \"$GUEST_GW\" dev eth0",
		"ip route add default via \"$GUEST_GW\" dev eth0",
		"route add default gw \"$GUEST_GW\" eth0",
		"/etc/resolv.conf",
		"/usr/local/bin/compute-agent -port 1024",
	}
	for _, want := range mustContain {
		if !strings.Contains(script, want) {
			t.Errorf("InitScript missing %q", want)
		}
	}
}

func TestBuildBootArgs(t *testing.T) {
	got := BuildBootArgs(BootArgsOptions{
		BaseArgs: "console=ttyS0 reboot=k panic=1 pci=off",
		Hostname: "sb-demo",
		IP:       "10.88.0.5",
		Gateway:  "10.88.0.1",
		DNS:      []string{"1.1.1.1", "8.8.8.8"},
	})

	for _, want := range []string{
		"console=ttyS0 reboot=k panic=1 pci=off",
		"init=/sbin/init",
		"compute.hostname=sb-demo",
		"compute.ip=10.88.0.5/24",
		"compute.gw=10.88.0.1",
		"compute.dns=1.1.1.1,8.8.8.8",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("BuildBootArgs missing %q in %q", want, got)
		}
	}

	// CIDR takes precedence over bare IP and does not double-append /24.
	gotCIDR := BuildBootArgs(BootArgsOptions{
		BaseArgs: "console=ttyS0 root=/dev/vda rw init=/custom/init",
		IP:       "10.88.0.5",
		CIDR:     "10.88.0.5/16",
		Gateway:  "10.88.0.1",
	})
	if strings.Contains(gotCIDR, "init=/sbin/init") {
		t.Errorf("BuildBootArgs should not override explicit init= in BaseArgs: %q", gotCIDR)
	}
	if !strings.Contains(gotCIDR, "compute.ip=10.88.0.5/16") {
		t.Errorf("BuildBootArgs expected CIDR 10.88.0.5/16, got %q", gotCIDR)
	}
}

func TestEnsureImagesNoOpWhenFilesExist(t *testing.T) {
	dir := t.TempDir()
	p := Paths(dir)

	// Seed valid ELF header for vmlinux and non-empty rootfs + qcow2.
	if err := os.WriteFile(p.KernelPath, append([]byte{0x7f, 'E', 'L', 'F'}, make([]byte, 64)...), 0o644); err != nil {
		t.Fatalf("seed kernel: %v", err)
	}
	if err := os.WriteFile(p.FirecrackerRootfsPath, []byte("ext4-placeholder"), 0o644); err != nil {
		t.Fatalf("seed rootfs: %v", err)
	}
	if err := os.WriteFile(p.QemuImagePath, []byte("qcow2-placeholder"), 0o644); err != nil {
		t.Fatalf("seed qcow2: %v", err)
	}

	// Server fails any request to prove EnsureImages performs zero network calls when cached.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected HTTP request %s when all images exist", r.URL.String())
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer srv.Close()

	got, err := EnsureImages(context.Background(), Options{
		ImagesDir:  dir,
		KernelURL:  srv.URL + "/vmlinux",
		RootfsURL:  srv.URL + "/rootfs.tar.gz",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("EnsureImages: %v", err)
	}
	if got.KernelPath != p.KernelPath || got.FirecrackerRootfsPath != p.FirecrackerRootfsPath || got.QemuImagePath != p.QemuImagePath {
		t.Fatalf("unexpected paths: %+v", got)
	}
}

func TestResolvePathsFromStateDir(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	imagesDir := filepath.Join(root, "images")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(imagesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	kPath := filepath.Join(imagesDir, "vmlinux")
	rPath := filepath.Join(imagesDir, "rootfs.ext4")
	qPath := filepath.Join(imagesDir, "qemu.qcow2")
	_ = os.WriteFile(kPath, []byte("\x7fELFdata"), 0o644)
	_ = os.WriteFile(rPath, []byte("rootfs"), 0o644)
	_ = os.WriteFile(qPath, []byte("qcow2"), 0o644)

	if got := ResolveKernelPath(stateDir, ""); got != kPath {
		t.Errorf("ResolveKernelPath = %q, want %q", got, kPath)
	}
	if got := ResolveFirecrackerRootfs(stateDir, ""); got != rPath {
		t.Errorf("ResolveFirecrackerRootfs = %q, want %q", got, rPath)
	}
	if got := ResolveQemuImage(stateDir, ""); got != qPath {
		t.Errorf("ResolveQemuImage = %q, want %q", got, qPath)
	}
}

func TestResolvePathsWithoutDefaultFallback(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wantImages := filepath.Join(stateDir, "images")
	if got := ResolveImagesDirFrom(stateDir, false); got != wantImages {
		t.Errorf("ResolveImagesDirFrom = %q, want %q", got, wantImages)
	}
	if got := ResolveKernelPathFrom(stateDir, "", false); got != filepath.Join(wantImages, "vmlinux") {
		t.Errorf("ResolveKernelPathFrom = %q, want %q", got, filepath.Join(wantImages, "vmlinux"))
	}
	if got := ResolveFirecrackerRootfsFrom(stateDir, "", false); got != filepath.Join(wantImages, "rootfs.ext4") {
		t.Errorf("ResolveFirecrackerRootfsFrom = %q, want %q", got, filepath.Join(wantImages, "rootfs.ext4"))
	}
	if got := ResolveQemuImageFrom(stateDir, "", false); got != filepath.Join(wantImages, "qemu.qcow2") {
		t.Errorf("ResolveQemuImageFrom = %q, want %q", got, filepath.Join(wantImages, "qemu.qcow2"))
	}
}

func TestEnsureRootfsRequiresAgentBinary(t *testing.T) {
	dir := t.TempDir()
	err := ensureRootfs(context.Background(), http.DefaultClient, "http://127.0.0.1:1/rootfs.tar.gz", "", filepath.Join(dir, "rootfs.ext4"), 64, false)
	if err == nil {
		t.Fatal("expected error when compute-agent binary is missing and AllowMissingAgent=false")
	}
	if !strings.Contains(err.Error(), "compute-agent binary not found") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestFindAgentBinaryExplicit(t *testing.T) {
	dir := t.TempDir()
	agentPath := filepath.Join(dir, "compute-agent")
	if err := os.WriteFile(agentPath, []byte("agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := FindAgentBinary(agentPath); got != agentPath {
		t.Errorf("FindAgentBinary(%q) = %q", agentPath, got)
	}
}
