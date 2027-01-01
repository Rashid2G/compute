package bootstrap

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
		"mount -t tmpfs tmpfs /dev/shm",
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
		"exec /usr/local/bin/compute-agent -port 1024",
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

	// Seed valid ELF header for vmlinux, valid ext4 magic for rootfs.ext4, and valid QCOW2 magic for qemu.qcow2.
	if err := os.WriteFile(p.KernelPath, append([]byte{0x7f, 'E', 'L', 'F'}, make([]byte, 64)...), 0o644); err != nil {
		t.Fatalf("seed kernel: %v", err)
	}
	ext4Buf := make([]byte, 2048)
	ext4Buf[1080] = 0x53
	ext4Buf[1081] = 0xEF
	if err := os.WriteFile(p.FirecrackerRootfsPath, ext4Buf, 0o644); err != nil {
		t.Fatalf("seed rootfs: %v", err)
	}
	if err := os.WriteFile(p.QemuImagePath, []byte{'Q', 'F', 'I', 0xfb, 0, 0, 0, 3}, 0o644); err != nil {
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
	err := ensureRootfs(context.Background(), http.DefaultClient, "http://127.0.0.1:1/rootfs.tar.gz", "", "", "", "amd64", filepath.Join(dir, "rootfs.ext4"), 64, false)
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

type tarSpec struct {
	name     string
	typ      byte
	body     string
	linkname string
	mode     int64
}

func makeTarGz(t *testing.T, entries []tarSpec) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for _, e := range entries {
		mode := e.mode
		if mode == 0 {
			if e.typ == tar.TypeDir {
				mode = 0o755
			} else {
				mode = 0o644
			}
		}
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: e.typ,
			Linkname: e.linkname,
			Mode:     mode,
			Size:     int64(len(e.body)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractTarGzZipSlipSymlinkAndHardlinkProtection(t *testing.T) {
	// 1. Relative symlink escaping root must be rejected.
	badSym := makeTarGz(t, []tarSpec{
		{name: "escape", typ: tar.TypeSymlink, linkname: "../../etc/passwd"},
	})
	badSymPath := filepath.Join(t.TempDir(), "bad-sym.tar.gz")
	_ = os.WriteFile(badSymPath, badSym, 0o644)
	if err := extractTarGz(badSymPath, t.TempDir()); err == nil {
		t.Errorf("expected error for escaping relative symlink")
	}

	// 2. Symlink directory traversal (create dir symlink, then write through it) must be rejected.
	dirSlip := makeTarGz(t, []tarSpec{
		{name: "sub", typ: tar.TypeSymlink, linkname: "/tmp"},
		{name: "sub/pwned.txt", typ: tar.TypeReg, body: "evil"},
	})
	dirSlipPath := filepath.Join(t.TempDir(), "dir-slip.tar.gz")
	_ = os.WriteFile(dirSlipPath, dirSlip, 0o644)
	if err := extractTarGz(dirSlipPath, t.TempDir()); err == nil {
		t.Errorf("expected error when writing file through symlink directory")
	}

	// 3. Hardlink to symlink or outside root must be rejected.
	badHard := makeTarGz(t, []tarSpec{
		{name: "hl", typ: tar.TypeLink, linkname: "../../etc/hosts"},
	})
	badHardPath := filepath.Join(t.TempDir(), "bad-hard.tar.gz")
	_ = os.WriteFile(badHardPath, badHard, 0o644)
	if err := extractTarGz(badHardPath, t.TempDir()); err == nil {
		t.Errorf("expected error for escaping hardlink")
	}

	// 4. Valid Alpine-style rootfs (absolute symlink /sbin/init -> /bin/busybox, sticky /tmp) succeeds.
	good := makeTarGz(t, []tarSpec{
		{name: "bin/", typ: tar.TypeDir, mode: 0o755},
		{name: "bin/busybox", typ: tar.TypeReg, body: "busybox", mode: 0o755},
		{name: "sbin/", typ: tar.TypeDir, mode: 0o755},
		{name: "sbin/init", typ: tar.TypeSymlink, linkname: "/bin/busybox"},
		{name: "tmp/", typ: tar.TypeDir, mode: 0o1777},
	})
	goodPath := filepath.Join(t.TempDir(), "good.tar.gz")
	_ = os.WriteFile(goodPath, good, 0o644)
	dst := t.TempDir()
	if err := extractTarGz(goodPath, dst); err != nil {
		t.Fatalf("valid Alpine-style tarball failed: %v", err)
	}
	fi, err := os.Stat(filepath.Join(dst, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSticky == 0 {
		t.Errorf("expected sticky bit preserved on /tmp, mode=%v", fi.Mode())
	}
}

func TestEnsureImagesRootfsSHA256AndConcurrentLocking(t *testing.T) {
	tarBytes := makeTarGz(t, []tarSpec{
		{name: "bin/", typ: tar.TypeDir},
		{name: "bin/busybox", typ: tar.TypeReg, body: "bb", mode: 0o755},
		{name: "sbin/init", typ: tar.TypeSymlink, linkname: "/bin/busybox"},
	})
	tarSum := sha256.Sum256(tarBytes)
	tarSHA := hex.EncodeToString(tarSum[:])

	kernelBytes := append([]byte{0x7f, 'E', 'L', 'F'}, make([]byte, 64)...)
	kSum := sha256.Sum256(kernelBytes)
	kSHA := hex.EncodeToString(kSum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vmlinux":
			_, _ = w.Write(kernelBytes)
		case "/rootfs.tar.gz":
			_, _ = w.Write(tarBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Provide stub mke2fs and qemu-img that emit valid ext4/qcow2 headers.
	fakeBin := t.TempDir()
	mke2fsStub := "#!/bin/sh\nout=\"\"\nprev=\"\"\nfor a in \"$@\"; do prev=\"$out\"; out=\"$a\"; done\n# -t ext4 -d dir -F <tmpOut> <size>\npython3 -c 'import sys; b=bytearray(2048); b[1080]=0x53; b[1081]=0xEF; open(sys.argv[1],\"wb\").write(b)' \"$prev\"\n"
	qemuImgStub := "#!/bin/sh\nout=\"\"\nfor a in \"$@\"; do out=\"$a\"; done\nprintf 'QFI\\373\\0\\0\\0\\3' > \"$out\"\n"
	_ = os.WriteFile(filepath.Join(fakeBin, "mke2fs"), []byte(mke2fsStub), 0o755)
	_ = os.WriteFile(filepath.Join(fakeBin, "qemu-img"), []byte(qemuImgStub), 0o755)
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	// 1. Wrong RootfsSHA256 must fail fast.
	badDir := t.TempDir()
	_, err := EnsureImages(context.Background(), Options{
		ImagesDir:         badDir,
		KernelURL:         srv.URL + "/vmlinux",
		KernelSHA256:      kSHA,
		RootfsURL:         srv.URL + "/rootfs.tar.gz",
		RootfsSHA256:      strings.Repeat("0", 64),
		HTTPClient:        srv.Client(),
		AllowMissingAgent: true,
	})
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected rootfs sha256 mismatch error, got %v", err)
	}

	// 2. Concurrent EnsureImages calls must serialize safely without clobbering temp files.
	sharedDir := t.TempDir()
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, e := EnsureImages(context.Background(), Options{
				ImagesDir:         sharedDir,
				KernelURL:         srv.URL + "/vmlinux",
				KernelSHA256:      kSHA,
				RootfsURL:         srv.URL + "/rootfs.tar.gz",
				RootfsSHA256:      tarSHA,
				HTTPClient:        srv.Client(),
				AllowMissingAgent: true,
			})
			errs <- e
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatalf("concurrent EnsureImages failed: %v", e)
		}
	}
	p := Paths(sharedDir)
	if !fileIsELF(p.KernelPath) || !fileIsExt4(p.FirecrackerRootfsPath) || !fileIsQCOW2(p.QemuImagePath) {
		t.Fatalf("expected valid kernel/ext4/qcow2 after concurrent EnsureImages")
	}

	// 3. Corrupt 1-byte cached files must NOT be accepted as valid.
	corrupt := filepath.Join(t.TempDir(), "corrupt")
	_ = os.WriteFile(corrupt, []byte("x"), 0o644)
	if fileIsExt4(corrupt) || fileIsQCOW2(corrupt) || fileIsELF(corrupt) {
		t.Errorf("1-byte corrupt file should fail magic validation")
	}
}
