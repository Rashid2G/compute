package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Rashid2G/compute/pkg/api"
	"github.com/coder/websocket"
)

func TestHostControlModePolicy(t *testing.T) {
	if _, err := NormalizeHostControlMode("invalid-mode"); err == nil {
		t.Fatal("expected error for invalid host_control mode")
	}

	fullCfg := Config{HostControlMode: HostControlFull}
	if !fullCfg.AllowsHostShell() || !fullCfg.AllowsHostProvision() {
		t.Fatalf("full mode should allow shell and provision")
	}
	fullFeats := strings.Join(fullCfg.AdvertisedFeatures(), ",")
	for _, want := range []string{"host_probe", "host_provision", "host_shell"} {
		if !strings.Contains(fullFeats, want) {
			t.Fatalf("full mode missing feature %q in %s", want, fullFeats)
		}
	}

	provCfg := Config{HostControlMode: HostControlProvisionOnly}
	if provCfg.AllowsHostShell() || !provCfg.AllowsHostProvision() {
		t.Fatalf("provision-only mode should allow provision and deny shell")
	}
	provFeats := strings.Join(provCfg.AdvertisedFeatures(), ",")
	if strings.Contains(provFeats, "host_shell") {
		t.Fatalf("provision-only mode must not advertise host_shell: %s", provFeats)
	}
	if !strings.Contains(provFeats, "host_provision") {
		t.Fatalf("provision-only mode must advertise host_provision: %s", provFeats)
	}

	offCfg := Config{HostControlMode: HostControlOff}
	if offCfg.AllowsHostShell() || offCfg.AllowsHostProvision() {
		t.Fatalf("off mode should deny shell and provision")
	}
	offFeats := strings.Join(offCfg.AdvertisedFeatures(), ",")
	if strings.Contains(offFeats, "host_shell") || strings.Contains(offFeats, "host_provision") {
		t.Fatalf("off mode must not advertise host_shell or host_provision: %s", offFeats)
	}
	if !strings.Contains(offFeats, "host_probe") {
		t.Fatalf("off mode should still advertise host_probe: %s", offFeats)
	}
}

func TestNormalizeProvisionComponents(t *testing.T) {
	comps, err := NormalizeProvisionComponents([]string{"fc", "podman", "firecracker"}, true)
	if err != nil {
		t.Fatalf("NormalizeProvisionComponents: %v", err)
	}
	want := []string{ComponentFirecracker, ComponentPodman, ComponentBaseImages}
	if len(comps) != len(want) {
		t.Fatalf("got %v, want %v", comps, want)
	}
	for i := range want {
		if comps[i] != want[i] {
			t.Fatalf("comps[%d]=%q want %q", i, comps[i], want[i])
		}
	}

	// Reject arbitrary shell injection or unknown components.
	if _, err := NormalizeProvisionComponents([]string{"podman; rm -rf /"}, false); err == nil {
		t.Fatal("expected shell-like component to be rejected")
	}
	if _, err := NormalizeProvisionComponents(nil, false); err == nil {
		t.Fatal("expected empty component list to be rejected")
	}
}

func TestHostProvisioner_IdempotentInstallAndProgress(t *testing.T) {
	installed := map[string]bool{
		"apt-get": true,
		"ip":      true,
		"nft":     true,
	}
	var cmds []string
	var imagesBootstrapped bool

	prov := &HostProvisioner{
		Arch: "amd64",
		ReadOSRelease: func() (string, error) {
			return "ID=ubuntu\nVERSION_ID=\"24.04\"\n", nil
		},
		LookPath: func(file string) (string, error) {
			if installed[file] {
				return "/usr/bin/" + file, nil
			}
			return "", errors.New("not found")
		},
		StatFile: func(name string) (os.FileInfo, error) {
			return nil, os.ErrNotExist
		},
		RunCmd: func(ctx context.Context, name string, args ...string) (string, error) {
			cmds = append(cmds, name+" "+strings.Join(args, " "))
			if name == "apt-get" && len(args) > 0 && args[0] == "install" {
				for _, a := range args {
					if a == "podman" {
						installed["podman"] = true
					}
					if a == "qemu-system-x86" {
						installed["qemu-system-x86_64"] = true
					}
				}
			}
			return "ok", nil
		},
		BootstrapImages: func(ctx context.Context, cfg Config, mode string, logf func(string)) error {
			imagesBootstrapped = true
			if logf != nil {
				logf("bootstrapped mock images")
			}
			return nil
		},
	}

	distro, pkgMgr := prov.DetectDistroAndPkgManager()
	if distro != "ubuntu" || pkgMgr != "apt-get" {
		t.Fatalf("got distro=%q pkgMgr=%q, want ubuntu/apt-get", distro, pkgMgr)
	}

	var progressEvents int
	res, err := prov.Provision(context.Background(), Config{ImagesDir: "/tmp/images"}, api.WorkerProvisionRequest{
		OperationID:       "op_test_1",
		Components:        []string{"podman", "qemu", "network_deps"},
		InstallBaseImages: true,
	}, func(component, step, status string, progress int, logLine string) {
		progressEvents++
	})
	if err != nil {
		t.Fatalf("Provision failed: %v", err)
	}
	if !imagesBootstrapped {
		t.Fatal("expected base_images bootstrap to run")
	}
	if progressEvents == 0 {
		t.Fatal("expected progress events to be emitted")
	}
	statusByComp := map[string]string{}
	for _, c := range res.Components {
		statusByComp[c.Component] = c.Status
	}
	if statusByComp[ComponentPodman] != "installed" {
		t.Fatalf("expected podman installed, got %+v", statusByComp)
	}
	if statusByComp[ComponentQEMU] != "installed" {
		t.Fatalf("expected qemu installed, got %+v", statusByComp)
	}
	if statusByComp[ComponentNetworkDeps] != "already_installed" {
		t.Fatalf("expected network_deps already_installed, got %+v", statusByComp)
	}
	if statusByComp[ComponentBaseImages] != "installed" {
		t.Fatalf("expected base_images installed, got %+v", statusByComp)
	}

	// Re-running podman should now be idempotent (already_installed, no new apt-get).
	cmdsBefore := len(cmds)
	res2, err := prov.Provision(context.Background(), Config{}, api.WorkerProvisionRequest{
		Components: []string{"podman"},
	}, nil)
	if err != nil {
		t.Fatalf("second Provision failed: %v", err)
	}
	if len(res2.Components) != 1 || res2.Components[0].Status != "already_installed" {
		t.Fatalf("expected already_installed on second run, got %+v", res2.Components)
	}
	if len(cmds) != cmdsBefore {
		t.Fatalf("expected no commands on idempotent re-run, got %v", cmds[cmdsBefore:])
	}
}

func TestWorkerShellAndProvision_PolicyEnforcementOverWS(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	shellClosed := make(chan api.WorkerShellClose, 1)
	provResp := make(chan api.WorkerRPCResponse, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")

		// Read hello
		_, raw, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var hello api.WorkerHello
		_ = json.Unmarshal(raw, &hello)

		ack, _ := json.Marshal(api.WorkerHelloAck{
			WorkerMessage: api.WorkerMessage{Version: 2, Type: "worker.hello_ack", WorkerID: "wrk-policy"},
			Accepted:      true,
			WorkerID:      "wrk-policy",
		})
		_ = conn.Write(ctx, websocket.MessageText, ack)

		// Send worker.shell.open and host.provision RPC to an "off" worker.
		openMsg, _ := json.Marshal(api.WorkerShellOpen{
			WorkerMessage: api.WorkerMessage{Version: 2, Type: "worker.shell.open", WorkerID: "wrk-policy"},
			SessionID:     "sh_denied",
		})
		_ = conn.Write(ctx, websocket.MessageText, openMsg)

		provPayload, _ := json.Marshal(api.WorkerProvisionRequest{Components: []string{"podman"}})
		rpcMsg, _ := json.Marshal(api.WorkerRPCRequest{
			WorkerMessage: api.WorkerMessage{Version: 2, Type: "worker.rpc.req", WorkerID: "wrk-policy"},
			RequestID:     "req-prov-denied",
			Method:        "host.provision",
			Payload:       provPayload,
		})
		_ = conn.Write(ctx, websocket.MessageText, rpcMsg)

		for {
			_, msg, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var head api.WorkerMessage
			if json.Unmarshal(msg, &head) != nil {
				continue
			}
			switch head.Type {
			case "worker.shell.close":
				var sc api.WorkerShellClose
				_ = json.Unmarshal(msg, &sc)
				select {
				case shellClosed <- sc:
				default:
				}
			case "worker.rpc.resp":
				var rr api.WorkerRPCResponse
				_ = json.Unmarshal(msg, &rr)
				if rr.RequestID == "req-prov-denied" {
					select {
					case provResp <- rr:
					default:
					}
				}
			}
		}
	}))
	defer srv.Close()

	client := &Client{
		Config: Config{
			ControlPlaneURL: srv.URL,
			Name:            "locked-worker",
			Token:           "tok",
			HostControlMode: HostControlOff,
		},
	}
	go func() { _ = client.Run(ctx) }()

	select {
	case sc := <-shellClosed:
		if !strings.Contains(sc.Error, "host shell disabled") {
			t.Fatalf("expected host shell disabled error, got %+v", sc)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for shell policy rejection")
	}

	select {
	case rr := <-provResp:
		if !strings.Contains(rr.Error, "host provisioning disabled") {
			t.Fatalf("expected host provisioning disabled error, got %+v", rr)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for provision policy rejection")
	}
}
