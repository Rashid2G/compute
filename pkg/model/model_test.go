package model

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func TestResourceVectorMath(t *testing.T) {
	a := ResourceVector{MilliVCPU: 2000, MemoryMB: 4096, DiskMB: 20480, IOPS: 1000, NetMbps: 500, GPUs: 1}
	b := ResourceVector{MilliVCPU: 1000, MemoryMB: 1024, DiskMB: 10240, IOPS: 500, NetMbps: 250, GPUs: 0}

	sum := a.Add(b)
	wantSum := ResourceVector{MilliVCPU: 3000, MemoryMB: 5120, DiskMB: 30720, IOPS: 1500, NetMbps: 750, GPUs: 1}
	if sum != wantSum {
		t.Fatalf("Add: got %+v, want %+v", sum, wantSum)
	}

	diff := a.Sub(b)
	wantDiff := ResourceVector{MilliVCPU: 1000, MemoryMB: 3072, DiskMB: 10240, IOPS: 500, NetMbps: 250, GPUs: 1}
	if diff != wantDiff {
		t.Fatalf("Sub: got %+v, want %+v", diff, wantDiff)
	}

	if !b.FitsIn(a) {
		t.Fatalf("expected %+v to fit in %+v", b, a)
	}
	if a.FitsIn(b) {
		t.Fatalf("expected %+v not to fit in %+v", a, b)
	}
	if !a.FitsIn(a) {
		t.Fatalf("expected vector to fit in itself")
	}

	neg := b.Sub(a)
	clamped := neg.ClampNonNegative()
	if !clamped.IsZero() {
		t.Fatalf("expected clamped %+v to be zero", clamped)
	}
	if neg.IsZero() {
		t.Fatalf("expected negative vector not to be zero")
	}
	if !(ResourceVector{}).IsZero() {
		t.Fatalf("expected zero value to be zero")
	}
}

func TestObjectMetaFinalizersAndDeletion(t *testing.T) {
	var m ObjectMeta
	if m.IsDeleting() {
		t.Fatalf("expected new ObjectMeta not to be deleting")
	}
	if m.HasFinalizer(FinalizerSandboxCleanup) {
		t.Fatalf("unexpected finalizer on empty meta")
	}

	m.AddFinalizer("")
	m.AddFinalizer("   ")
	if len(m.Finalizers) != 0 {
		t.Fatalf("empty finalizer should not be added: %v", m.Finalizers)
	}

	m.AddFinalizer(FinalizerSandboxCleanup)
	m.AddFinalizer(FinalizerSandboxCleanup) // idempotent
	m.AddFinalizer(FinalizerVolumeInUse)
	if len(m.Finalizers) != 2 {
		t.Fatalf("expected 2 unique finalizers, got %v", m.Finalizers)
	}
	if !m.HasFinalizer(FinalizerSandboxCleanup) || !m.HasFinalizer(FinalizerVolumeInUse) {
		t.Fatalf("expected both finalizers present: %v", m.Finalizers)
	}

	if !m.RemoveFinalizer(FinalizerSandboxCleanup) {
		t.Fatalf("expected RemoveFinalizer to report true")
	}
	if m.RemoveFinalizer(FinalizerSandboxCleanup) {
		t.Fatalf("expected second RemoveFinalizer to report false")
	}
	if m.HasFinalizer(FinalizerSandboxCleanup) || !m.HasFinalizer(FinalizerVolumeInUse) {
		t.Fatalf("unexpected remaining finalizers: %v", m.Finalizers)
	}

	now := time.Now().UTC()
	m.DeletionTime = &now
	if !m.IsDeleting() {
		t.Fatalf("expected ObjectMeta with DeletionTime to be deleting")
	}
	zero := time.Time{}
	m.DeletionTime = &zero
	if m.IsDeleting() {
		t.Fatalf("expected ObjectMeta with zero DeletionTime not to be deleting")
	}

	var nilMeta *ObjectMeta
	if nilMeta.HasFinalizer(FinalizerSandboxCleanup) || nilMeta.RemoveFinalizer(FinalizerSandboxCleanup) || nilMeta.IsDeleting() {
		t.Fatalf("nil ObjectMeta methods must return false")
	}
	nilMeta.AddFinalizer(FinalizerSandboxCleanup)
}

func TestSetConditionTransitions(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(5 * time.Minute)
	t2 := t1.Add(5 * time.Minute)

	var conds []Condition

	if !SetCondition(&conds, Condition{
		Type:               "Ready",
		Status:             ConditionFalse,
		Reason:             "Booting",
		Message:            "starting microVM",
		ObservedGeneration: 1,
		LastTransitionTime: t0,
	}) {
		t.Fatalf("expected initial insert to return true")
	}
	if len(conds) != 1 || !conds[0].LastTransitionTime.Equal(t0) {
		t.Fatalf("unexpected condition after insert: %+v", conds)
	}

	// Same status with updated reason/message preserves LastTransitionTime.
	if !SetCondition(&conds, Condition{
		Type:               "Ready",
		Status:             ConditionFalse,
		Reason:             "WaitingAgent",
		Message:            "waiting for vsock",
		ObservedGeneration: 2,
		LastTransitionTime: t1,
	}) {
		t.Fatalf("expected metadata update to return true")
	}
	if !conds[0].LastTransitionTime.Equal(t0) {
		t.Fatalf("LastTransitionTime changed on same status: got %v, want %v", conds[0].LastTransitionTime, t0)
	}
	if conds[0].Reason != "WaitingAgent" || conds[0].ObservedGeneration != 2 {
		t.Fatalf("unexpected updated fields: %+v", conds[0])
	}

	// Identical condition is a no-op.
	if SetCondition(&conds, Condition{
		Type:               "Ready",
		Status:             ConditionFalse,
		Reason:             "WaitingAgent",
		Message:            "waiting for vsock",
		ObservedGeneration: 2,
		LastTransitionTime: t2,
	}) {
		t.Fatalf("expected identical condition update to return false")
	}

	// Status change updates LastTransitionTime.
	if !SetCondition(&conds, Condition{
		Type:               "Ready",
		Status:             ConditionTrue,
		Reason:             "Healthy",
		Message:            "agent responding",
		ObservedGeneration: 2,
		LastTransitionTime: t2,
	}) {
		t.Fatalf("expected status transition to return true")
	}
	if !conds[0].LastTransitionTime.Equal(t2) {
		t.Fatalf("LastTransitionTime did not update on transition: got %v, want %v", conds[0].LastTransitionTime, t2)
	}

	// Default timestamp is populated when LastTransitionTime is zero.
	if !SetCondition(&conds, Condition{Type: "NetworkReady", Status: ConditionTrue}) {
		t.Fatalf("expected second condition insert to return true")
	}
	if conds[1].LastTransitionTime.IsZero() {
		t.Fatalf("expected non-zero default LastTransitionTime")
	}

	if SetCondition(nil, Condition{Type: "Ignored", Status: ConditionUnknown}) {
		t.Fatalf("expected nil slice pointer to return false")
	}
	if SetCondition(&conds, Condition{Type: "", Status: ConditionTrue}) {
		t.Fatalf("expected empty condition Type to return false")
	}
	if SetCondition(&conds, Condition{Type: "   ", Status: ConditionTrue}) {
		t.Fatalf("expected whitespace condition Type to return false")
	}
}

func TestResourceVectorFitsInNegativeAndWatchEventClosed(t *testing.T) {
	avail := ResourceVector{MilliVCPU: 2000, MemoryMB: 4096, DiskMB: 10240}
	negReq := ResourceVector{MilliVCPU: -100, MemoryMB: 512, DiskMB: 1024}
	if negReq.FitsIn(avail) {
		t.Fatal("negative request must not fit in avail")
	}
	negAvail := ResourceVector{MilliVCPU: 2000, MemoryMB: -1, DiskMB: 10240}
	if (ResourceVector{MilliVCPU: 100}).FitsIn(negAvail) {
		t.Fatal("request must not fit in negative avail")
	}

	ev := WatchEvent{Type: WatchEventClosed, Kind: KindSandbox, ResourceVersion: 99}
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal WatchEventClosed: %v", err)
	}
	var got WatchEvent
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal WatchEventClosed: %v", err)
	}
	if got.Type != WatchEventClosed || got.ResourceVersion != 99 {
		t.Fatalf("unexpected decoded WatchEventClosed: %+v", got)
	}
}

func TestAllObjectsJSONRoundTrip(t *testing.T) {
	now := time.Date(2026, 12, 23, 19, 0, 0, 0, time.UTC)
	del := now.Add(time.Hour)
	exitCode := 0
	meta := func(id, name string) ObjectMeta {
		return ObjectMeta{
			ID:              id,
			Name:            name,
			TenantID:        "ten_1",
			Labels:          map[string]string{"env": "test"},
			Annotations:     map[string]string{"note": "roundtrip"},
			Generation:      3,
			ResourceVersion: 42,
			Finalizers:      []string{FinalizerSandboxCleanup},
			DeletionTime:    &del,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
	}
	conds := []Condition{{
		Type:               "Ready",
		Status:             ConditionTrue,
		Reason:             "OK",
		Message:            "ready",
		ObservedGeneration: 3,
		LastTransitionTime: now,
	}}
	caps := ResourceVector{MilliVCPU: 4000, MemoryMB: 8192, DiskMB: 102400, IOPS: 2000, NetMbps: 1000, GPUs: 1}
	sbSpec := SandboxSpec{
		DesiredState: DesiredStateRunning,
		Runtime:      RuntimeFirecracker,
		ImageRef:     "ubuntu-24.04",
		Resources:    ResourceRequirements{Requests: caps, Limits: caps},
		Networks: []SandboxNetworkRef{{
			NetworkID:   "net_1",
			StaticIP:    "10.200.0.10",
			ExposePorts: []PortSpec{{Name: "http", ContainerPort: 8080, HostPort: 18080, Protocol: "tcp"}},
		}},
		Volumes:       []SandboxVolumeRef{{VolumeID: "vol_1", MountPath: "/data", ReadOnly: false}},
		SSHKeyVersion: 2,
		EnvSecretRef:  "sec_1",
		StartupScript: "#!/bin/sh\necho hi",
		Placement: PlacementSpec{
			PoolID:             "pool_default",
			NodeID:             "nod_1",
			NodeSelector:       map[string]string{"arch": "amd64"},
			Tolerations:        []Toleration{{Key: "gpu", Operator: "Exists", Effect: TaintEffectNoSchedule}},
			AntiAffinityLabels: map[string]string{"app": "web"},
		},
		RestartPolicy: "Always",
		TTLSeconds:    3600,
		Protected:     true,
	}

	cases := []struct {
		name string
		obj  any
		newT func() any
	}{
		{
			name: string(KindNode),
			obj: &Node{
				ObjectMeta: meta("nod_1", "worker-1"),
				Spec: NodeSpec{
					PoolID:          "pool_default",
					Labels:          map[string]string{"zone": "lab"},
					Taints:          []Taint{{Key: "dedicated", Value: "gpu", Effect: TaintEffectNoSchedule}},
					Unschedulable:   false,
					DesiredRuntimes: []RuntimeKind{RuntimeFirecracker, RuntimePodman},
					ResourceCaps:    &caps,
				},
				Status: NodeStatus{
					Phase:             "Ready",
					Conditions:        conds,
					Capacity:          caps,
					Allocatable:       caps,
					Allocated:         ResourceVector{MilliVCPU: 1000, MemoryMB: 1024, DiskMB: 10240},
					ActualUsage:       ResourceVector{MilliVCPU: 500, MemoryMB: 512, DiskMB: 2048},
					Runtimes:          []RuntimeCapability{{Name: RuntimeFirecracker, Available: true, Version: "1.10.0", SupportsPause: true, SupportsHibernate: true, SupportsSnapshots: true}},
					WireGuardPubKey:   "pub",
					WireGuardEndpoint: "192.0.2.1:51820",
					Arch:              "amd64",
					OS:                "linux",
					KernelVersion:     "6.8.0",
					AgentVersion:      "2.0.0",
					Hostname:          "worker-1",
					IPAddress:         "192.0.2.1",
				},
			},
			newT: func() any { return &Node{} },
		},
		{
			name: string(KindNodeLease),
			obj: &NodeLease{
				ObjectMeta: meta("nle_1", "worker-1"),
				Spec: NodeLeaseSpec{
					NodeID:           "nod_1",
					HolderID:         "agent-1",
					LeaseDurationSec: 5,
					RenewTime:        now,
					Transitions:      2,
				},
			},
			newT: func() any { return &NodeLease{} },
		},
		{
			name: string(KindSandbox),
			obj: &Sandbox{
				ObjectMeta: meta("sbx_1", "dev-box"),
				Spec:       sbSpec,
				Binding:    &SandboxBinding{NodeID: "nod_1", BoundAt: now, Epoch: 1},
				Status: SandboxStatus{
					Phase:              "Running",
					ObservedGeneration: 3,
					Conditions:         conds,
					Endpoints:          SandboxEndpoints{OverlayIP: "10.200.0.10", MAC: "02:00:00:00:00:10", Gateway: "10.200.0.1", SSHHost: "dev-box.alice.local", SSHPort: 22, IngressURLs: []string{"https://dev-box.alice.local"}},
					Reason:             "Started",
					Message:            "running",
					StartedAt:          &now,
					StoppedAt:          &del,
				},
			},
			newT: func() any { return &Sandbox{} },
		},
		{
			name: string(KindJob),
			obj: &Job{
				ObjectMeta: meta("job_1", "build-img"),
				Spec: JobSpec{
					Template:       sbSpec,
					Command:        []string{"/bin/sh", "-c", "make"},
					Env:            map[string]string{"FOO": "bar"},
					Retries:        2,
					TimeoutSec:     600,
					OutputArtifact: &ArtifactBuildSpec{Name: "custom", Kind: ArtifactKindRootFSExt4, Arch: "amd64", Visibility: "tenant"},
				},
				Status: JobStatus{
					Phase:           "Succeeded",
					Attempts:        1,
					ActiveSandboxID: "sbx_1",
					ExitCode:        &exitCode,
					ArtifactID:      "art_1",
					Conditions:      conds,
					StartedAt:       &now,
					FinishedAt:      &del,
				},
			},
			newT: func() any { return &Job{} },
		},
		{
			name: string(KindNetwork),
			obj: &Network{
				ObjectMeta: meta("net_1", "shared-lan"),
				Spec: NetworkSpec{
					CIDR:         "10.200.0.0/24",
					Gateway:      "10.200.0.1",
					VNI:          1001,
					Mode:         NetworkModeOverlay,
					EgressPolicy: EgressPolicy{AllowInternet: true, AllowLAN: false, AllowIMDS: false, AllowedCIDRs: []string{"1.1.1.1/32"}},
					DNSZone:      "internal",
					MTU:          1420,
				},
				Status: NetworkStatus{Phase: "Active", AllocatedIPs: 3, PeerCount: 2, Conditions: conds},
			},
			newT: func() any { return &Network{} },
		},
		{
			name: string(KindNetworkEndpoint),
			obj: &NetworkEndpoint{
				ObjectMeta: meta("nep_1", "sbx-1-eth0"),
				Spec: NetworkEndpointSpec{
					SandboxID: "sbx_1",
					NetworkID: "net_1",
					NodeID:    "nod_1",
					IP:        "10.200.0.10",
					MAC:       "02:00:00:00:00:10",
					Gateway:   "10.200.0.1",
					VNI:       1001,
				},
				Status: NetworkEndpointStatus{Phase: "Bound", HostInterface: "cmptap-1", Conditions: conds},
			},
			newT: func() any { return &NetworkEndpoint{} },
		},
		{
			name: string(KindVolume),
			obj: &Volume{
				ObjectMeta: meta("vol_1", "data-disk"),
				Spec: VolumeSpec{
					StorageClass:     "local-ext4",
					SizeMB:           10240,
					NodeAffinity:     "nod_1",
					SourceSnapshotID: "snp_0",
					SourceArtifactID: "art_0",
					ReadOnly:         false,
				},
				Binding: &VolumeBinding{NodeID: "nod_1", Driver: "local-ext4", DevicePath: "/var/lib/compute/vols/vol_1.ext4", BoundAt: now},
				Status:  VolumeStatus{Phase: "Bound", ActualSizeMB: 10240, ObservedGeneration: 3, Conditions: conds},
			},
			newT: func() any { return &Volume{} },
		},
		{
			name: string(KindVolumeAttachment),
			obj: &VolumeAttachment{
				ObjectMeta: meta("vat_1", "att-1"),
				Spec:       VolumeAttachmentSpec{VolumeID: "vol_1", SandboxID: "sbx_1", NodeID: "nod_1", MountPath: "/data", ReadOnly: false},
				Status:     VolumeAttachmentStatus{Attached: true, Conditions: conds},
			},
			newT: func() any { return &VolumeAttachment{} },
		},
		{
			name: string(KindVolumeSnapshot),
			obj: &VolumeSnapshot{
				ObjectMeta: meta("snp_1", "snap-1"),
				Spec:       VolumeSnapshotSpec{VolumeID: "vol_1", NodeID: "nod_1", Description: "before upgrade"},
				Status:     VolumeSnapshotStatus{Phase: "Ready", SizeMB: 2048, Digest: "sha256:abc", ArtifactID: "art_2", Conditions: conds},
			},
			newT: func() any { return &VolumeSnapshot{} },
		},
		{
			name: string(KindArtifact),
			obj: &Artifact{
				ObjectMeta: meta("art_1", "ubuntu-24.04"),
				Spec: ArtifactSpec{
					Digest:      "sha256:deadbeef",
					Kind:        ArtifactKindRootFSExt4,
					Arch:        "amd64",
					SizeBytes:   1073741824,
					ChunkSize:   4194304,
					ChunkHashes: []string{"sha256:c1", "sha256:c2"},
					Visibility:  "public",
					SourceURL:   "https://example.invalid/ubuntu.ext4",
					BuildJobID:  "job_1",
				},
				Status: ArtifactStatus{Phase: "Ready", CachedNodes: []string{"nod_1"}, Conditions: conds},
			},
			newT: func() any { return &Artifact{} },
		},
		{
			name: string(KindMigration),
			obj: &Migration{
				ObjectMeta: meta("mig_1", "move-sbx-1"),
				Spec: MigrationSpec{
					SandboxID:    "sbx_1",
					TargetNodeID: "nod_2",
					TargetPoolID: "pool_default",
					Strategy:     MigrationStrategyPreCopy,
					StartAfter:   &now,
				},
				Status: MigrationStatus{
					Phase:              "Succeeded",
					SourceNodeID:       "nod_1",
					TargetNodeID:       "nod_2",
					TargetClaimID:      "clm_1",
					BytesTransferred:   1024,
					TotalBytes:         1024,
					ObservedGeneration: 3,
					Conditions:         conds,
					StartedAt:          &now,
					FinishedAt:         &del,
				},
			},
			newT: func() any { return &Migration{} },
		},
		{
			name: string(KindIngressRoute),
			obj: &IngressRoute{
				ObjectMeta: meta("ing_1", "web"),
				Spec: IngressRouteSpec{
					SandboxID:      "sbx_1",
					Hostname:       "web.alice.local",
					PathPrefix:     "/api",
					TargetPort:     8080,
					TLS:            true,
					Public:         true,
					AuthMode:       "none",
					TailscaleServe: false,
				},
				Status: IngressRouteStatus{Phase: "Active", URL: "https://web.alice.local/api", Conditions: conds},
			},
			newT: func() any { return &IngressRoute{} },
		},
		{
			name: string(KindPortForward),
			obj: &PortForward{
				ObjectMeta: meta("pfd_1", "ssh-fwd"),
				Spec: PortForwardSpec{
					SandboxID:  "sbx_1",
					NodeID:     "nod_1",
					Protocol:   "tcp",
					ListenPort: 2222,
					TargetPort: 22,
					Public:     false,
				},
				Status: PortForwardStatus{Phase: "Active", BoundAddress: "127.0.0.1:2222", Conditions: conds},
			},
			newT: func() any { return &PortForward{} },
		},
		{
			name: string(KindTenant),
			obj: &Tenant{
				ObjectMeta: meta("ten_1", "default"),
				Spec:       TenantSpec{Quota: caps, MaxSandboxes: 10, MaxNetworks: 5, MaxVolumes: 20, Weight: 100},
				Status:     TenantStatus{Usage: ResourceVector{MilliVCPU: 500}, SandboxCount: 1},
			},
			newT: func() any { return &Tenant{} },
		},
		{
			name: string(KindUser),
			obj: &User{
				ObjectMeta:   meta("usr_1", "alice"),
				Email:        "alice@example.invalid",
				Username:     "alice",
				PasswordHash: "hash",
				Role:         "admin",
				Disabled:     false,
			},
			newT: func() any { return &User{} },
		},
		{
			name: string(KindAPIKey),
			obj: &APIKey{
				ObjectMeta: meta("key_1", "ci"),
				UserID:     "usr_1",
				KeyHash:    "hash",
				Prefix:     "cmp_live_",
				Scopes:     []string{"sandboxes:write"},
				ExpiresAt:  &del,
				LastUsedAt: &now,
			},
			newT: func() any { return &APIKey{} },
		},
		{
			name: string(KindNodeToken),
			obj: &NodeToken{
				ObjectMeta:   meta("ntk_1", "join-lab"),
				TokenHash:    "hash",
				PoolID:       "pool_default",
				Labels:       map[string]string{"role": "worker"},
				SingleUse:    true,
				ExpiresAt:    del,
				UsedByNodeID: "nod_1",
			},
			newT: func() any { return &NodeToken{} },
		},
		{
			name: string(KindAuditEvent),
			obj: &AuditEvent{
				ID:           "aud_1",
				TenantID:     "ten_1",
				ActorID:      "usr_1",
				Action:       "sandbox.create",
				ResourceKind: KindSandbox,
				ResourceID:   "sbx_1",
				Result:       "allow",
				Details:      map[string]any{"runtime": "firecracker"},
				RemoteAddr:   "127.0.0.1",
				CreatedAt:    now,
			},
			newT: func() any { return &AuditEvent{} },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(tc.obj)
			if err != nil {
				t.Fatalf("marshal %s: %v", tc.name, err)
			}
			got := tc.newT()
			if err := json.Unmarshal(data, got); err != nil {
				t.Fatalf("unmarshal %s: %v", tc.name, err)
			}
			if !reflect.DeepEqual(got, tc.obj) {
				t.Fatalf("round-trip mismatch for %s:\ngot:  %+v\nwant: %+v", tc.name, got, tc.obj)
			}
		})
	}
}
