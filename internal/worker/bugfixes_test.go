package worker

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Rashid2G/compute/internal/db"
	cruntime "github.com/Rashid2G/compute/internal/runtime"
	"github.com/Rashid2G/compute/pkg/api"
)

func TestBuildDetachedProcessCommand_QuotesNestedShellCommands(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
		cwd  string
		env  map[string]string
	}{
		{
			name: "sh -c with single quotes from CLI buildExecCommand",
			cmd:  "sh -c 'sleep 1'",
		},
		{
			name: "sh -c with double quotes and spaces",
			cmd:  `sh -c "echo 'hello world' && sleep 1"`,
			cwd:  "/tmp",
			env:  map[string]string{"FOO": "bar baz", "QUOTE": "it's ok"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bg := buildDetachedProcessCommand(tc.cmd, tc.cwd, tc.env)
			// Verify POSIX /bin/sh parses and executes it cleanly without syntax errors.
			out, err := exec.Command("/bin/sh", "-c", bg).CombinedOutput()
			if err != nil {
				t.Fatalf("sh -c %q failed: %v\noutput: %s", bg, err, string(out))
			}
			pidStr := strings.TrimSpace(string(out))
			if pidStr == "" {
				t.Fatalf("expected PID output from detached process, got empty string")
			}
		})
	}
}

func TestCollectDriverAuthorizedKeys_IncludesMasterWorkerAndUserKeys(t *testing.T) {
	dir := t.TempDir()
	workerKeyBase := filepath.Join(dir, "id_ed25519")
	workerPub := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIWorkerKey0000000000000000000000000000000000 worker@host"
	masterPub := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMasterKey0000000000000000000000000000000000 master@host"
	userPub := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIUserKey000000000000000000000000000000000000 user@laptop"
	if err := os.WriteFile(workerKeyBase+".pub", []byte(workerPub+"\n"), 0o644); err != nil {
		t.Fatalf("write worker pubkey: %v", err)
	}

	got := collectDriverAuthorizedKeys(userPub, []string{masterPub, userPub}, workerKeyBase)
	if len(got) != 3 {
		t.Fatalf("expected 3 deduplicated keys (user, master, worker), got %d: %v", len(got), got)
	}
	joined := strings.Join(got, "\n")
	for _, want := range []string{userPub, masterPub, workerPub} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing expected key %q in %v", want, got)
		}
	}
}

func TestVMListRPC_ReconcilesCrashedPodmanAndQEMUSandboxes(t *testing.T) {
	ctx := context.Background()

	podDrv := &reconcileStubDriver{
		stubWorkerRuntimeDriver: stubWorkerRuntimeDriver{kind: cruntime.KindPodman},
		events: map[string]cruntime.ReconcileEvent{
			"ins_pod_crashed": {
				SandboxID: "ins_pod_crashed",
				Kind:      cruntime.KindPodman,
				State:     cruntime.NewRuntimeState(cruntime.StateStopped, 0, "Exited (137)"),
				Action:    "mark_stopped",
			},
		},
	}
	qemuDrv := &reconcileStubDriver{
		stubWorkerRuntimeDriver: stubWorkerRuntimeDriver{kind: cruntime.KindQEMU},
		events: map[string]cruntime.ReconcileEvent{
			"ins_qemu_crashed": {
				SandboxID: "ins_qemu_crashed",
				Kind:      cruntime.KindQEMU,
				State:     cruntime.NewRuntimeState(cruntime.StateStopped, 0, "not running"),
				Action:    "stopped",
			},
		},
	}

	c, st := newTestWorkerWithSandboxService(t, podDrv, qemuDrv)

	if err := st.SaveVM(ctx, &db.VM{
		ID:         "pod-crashed",
		InternalID: "ins_pod_crashed",
		Name:       "pod-crashed",
		Runtime:    "podman",
		Status:     db.StatusRunning,
		PID:        4242,
	}); err != nil {
		t.Fatalf("save podman vm: %v", err)
	}
	if err := st.SaveVM(ctx, &db.VM{
		ID:         "qemu-crashed",
		InternalID: "ins_qemu_crashed",
		Name:       "qemu-crashed",
		Runtime:    "qemu",
		Status:     db.StatusRunning,
		PID:        5353,
		TAPDevice:  "cmptap-crashed",
	}); err != nil {
		t.Fatalf("save qemu vm: %v", err)
	}

	res, err := c.dispatchRPC(ctx, api.WorkerRPCRequest{Method: "vm.list"})
	if err != nil {
		t.Fatalf("vm.list RPC failed: %v", err)
	}
	vms, ok := res.([]*db.VM)
	if !ok {
		t.Fatalf("expected []*db.VM, got %T", res)
	}
	if len(vms) != 2 {
		t.Fatalf("expected 2 VMs, got %d", len(vms))
	}
	for _, v := range vms {
		if v.Status != db.StatusStopped || v.PID != 0 {
			t.Fatalf("expected crashed %s sandbox %s to be reconciled to stopped (pid=0), got status=%s pid=%d", v.Runtime, v.ID, v.Status, v.PID)
		}
	}
}

func TestQEMUMigrationExportAndImportFinalize(t *testing.T) {
	ctx := context.Background()
	srcClient, srcSt := newTestWorkerWithSandboxService(t, &stubWorkerRuntimeDriver{kind: cruntime.KindQEMU})
	dstClient, _ := newTestWorkerWithSandboxService(t, &stubWorkerRuntimeDriver{kind: cruntime.KindQEMU})
	srcMgr := srcClient.getVMManager()
	dstMgr := dstClient.getVMManager()

	vmDir := filepath.Join(srcClient.Config.VMsDir, "ins_qmig001")
	if err := os.MkdirAll(vmDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	diskPath := filepath.Join(vmDir, "disk.qcow2")
	diskPayload := []byte("QFI\xfb-fake-qcow2-migration-payload-data")
	if err := os.WriteFile(diskPath, diskPayload, 0o644); err != nil {
		t.Fatalf("write fake qcow2: %v", err)
	}

	srcVM := &db.VM{
		ID:         "qmig-1",
		InternalID: "ins_qmig001",
		Name:       "qmig-1",
		OwnerID:    "default",
		Runtime:    "qemu",
		Status:     db.StatusStopped,
		VCPUs:      2,
		MemoryMB:   2048,
		DiskMB:     10240,
		DiskPath:   diskPath,
		RootfsPath: diskPath,
	}
	if err := srcSt.SaveVM(ctx, srcVM); err != nil {
		t.Fatalf("save srcVM: %v", err)
	}

	artMap, err := srcClient.scanDriverMigrationArtifact(ctx, srcMgr, nil, srcVM, 1024*1024, true)
	if err != nil {
		t.Fatalf("scanDriverMigrationArtifact: %v", err)
	}
	if artMap.TotalSize == 0 || len(artMap.Chunks) == 0 {
		t.Fatalf("expected non-empty artifact map, got %+v", artMap)
	}

	vmMeta, _ := json.Marshal(srcVM)
	if _, err := dstClient.importDriverMigrationChunk(ctx, dstMgr, cruntime.KindQEMU, srcVM, api.WorkerVMImportDiskRequest{
		VMID:      srcVM.InternalID,
		Kind:      "disk",
		TotalSize: artMap.TotalSize,
		Init:      true,
		VM:        vmMeta,
	}); err != nil {
		t.Fatalf("init import: %v", err)
	}

	for _, ch := range artMap.Chunks {
		exp, err := srcClient.exportDriverMigrationChunk(ctx, srcMgr, srcVM, ch.Offset, ch.Length)
		if err != nil {
			t.Fatalf("export chunk: %v", err)
		}
		if _, err := dstClient.importDriverMigrationChunk(ctx, dstMgr, cruntime.KindQEMU, nil, api.WorkerVMImportDiskRequest{
			VMID:       srcVM.InternalID,
			Kind:       "disk",
			Offset:     exp.Offset,
			TotalSize:  exp.TotalSize,
			Data:       exp.Data,
			Gzipped:    exp.Gzipped,
			RawLength:  exp.RawLength,
			SHA256:     exp.SHA256,
			NoTruncate: true,
		}); err != nil {
			t.Fatalf("import chunk: %v", err)
		}
	}

	finalVM, err := dstClient.importDriverMigrationChunk(ctx, dstMgr, cruntime.KindQEMU, srcVM, api.WorkerVMImportDiskRequest{
		VMID:              srcVM.InternalID,
		Kind:              "disk",
		NoTruncate:        true,
		Finalize:          true,
		VM:                vmMeta,
		AuthorizedSSHKeys: []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMasterMigKey master@host"},
	})
	if err != nil {
		t.Fatalf("finalize import: %v", err)
	}
	if finalVM.Runtime != "qemu" || finalVM.Status != db.StatusStopped {
		t.Fatalf("unexpected finalized VM: %+v", finalVM)
	}
	if _, err := os.Stat(filepath.Join(dstClient.Config.VMsDir, srcVM.InternalID, "cidata.iso")); err != nil {
		t.Fatalf("expected target cidata.iso to be generated: %v", err)
	}
}

func TestHostProvisioner_PersistsSysctlIPForward(t *testing.T) {
	written := map[string]string{}
	var ranSysctl bool
	p := &HostProvisioner{
		LookPath: func(file string) (string, error) {
			if file == "ip" || file == "nft" || file == "apt-get" {
				return "/usr/bin/" + file, nil
			}
			return "", os.ErrNotExist
		},
		ReadOSRelease: func() (string, error) { return "ID=ubuntu\n", nil },
		WriteFile: func(name string, data []byte, _ os.FileMode) error {
			written[name] = string(data)
			return nil
		},
		RunCmd: func(_ context.Context, name string, args ...string) (string, error) {
			if name == "sysctl" && len(args) == 2 && args[0] == "-w" && args[1] == "net.ipv4.ip_forward=1" {
				ranSysctl = true
			}
			return "", nil
		},
	}

	_, err := p.Provision(context.Background(), Config{}, api.WorkerProvisionRequest{
		Components: []string{ComponentNetworkDeps},
	}, nil)
	if err != nil {
		t.Fatalf("Provision failed: %v", err)
	}
	if !strings.Contains(written[sysctlComputeConfPath], "net.ipv4.ip_forward = 1") {
		t.Fatalf("expected %s to persist ip_forward=1, got %q", sysctlComputeConfPath, written[sysctlComputeConfPath])
	}
	if !ranSysctl {
		t.Fatalf("expected sysctl -w net.ipv4.ip_forward=1 to be invoked")
	}
}
