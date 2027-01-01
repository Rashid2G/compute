package nodelink

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/internal/telemetry"
	"github.com/Rashid2G/compute/pkg/model"
)

type transportMode string

const (
	testModePipe      transportMode = "pipe"
	testModeWebSocket transportMode = "websocket"
)

type testHarness struct {
	store   *store.Store
	metrics *telemetry.ComputeMetrics
	hub     *Hub
	server  *httptest.Server
	wsURL   string
	token   string
}

func newTestHarness(t *testing.T, mode transportMode) *testHarness {
	t.Helper()

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	metrics := telemetry.NewComputeMetrics(nil)
	hub := NewHub(HubConfig{
		Store:   st,
		Metrics: metrics,
	})
	t.Cleanup(func() { _ = hub.Close() })

	h := &testHarness{
		store:   st,
		metrics: metrics,
		hub:     hub,
		token:   "test-node-secret-token-12345",
	}

	if mode == testModeWebSocket {
		// Create a valid NodeToken in store.
		nt := model.NodeToken{
			ObjectMeta: model.ObjectMeta{
				Name: "worker-enrollment",
			},
			TokenHash: HashToken(h.token),
			PoolID:    "default",
			Labels:    map[string]string{"env": "test"},
			ExpiresAt: time.Now().UTC().Add(time.Hour),
		}
		if err := st.Create(context.Background(), model.KindNodeToken, &nt); err != nil {
			t.Fatalf("create node token: %v", err)
		}

		srv := httptest.NewServer(hub.HTTPHandler())
		t.Cleanup(srv.Close)
		h.server = srv
		h.wsURL = "ws" + strings.TrimPrefix(srv.URL, "http")
	}

	return h
}

func (h *testHarness) connectNode(t *testing.T, mode transportMode, nodeID string, authz EndpointAuthorizer) *Client {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)

	client := NewClient(ClientConfig{
		NodeID:             nodeID,
		EndpointAuthorizer: authz,
		InitialBackoff:     20 * time.Millisecond,
		MaxBackoff:         100 * time.Millisecond,
	})
	t.Cleanup(func() { _ = client.Close() })

	switch mode {
	case testModePipe:
		hubConn, nodeConn := PipeTransport()
		if err := h.hub.AttachInProcess(context.Background(), nodeID, hubConn); err != nil {
			t.Fatalf("attach in-process %s: %v", nodeID, err)
		}
		if err := client.ConnectPipe(context.Background(), nodeConn); err != nil {
			t.Fatalf("connect pipe %s: %v", nodeID, err)
		}
	case testModeWebSocket:
		if err := client.DialWebSocket(ctx, h.wsURL, h.token, nil); err != nil {
			t.Fatalf("dial websocket %s: %v", nodeID, err)
		}
	default:
		t.Fatalf("unknown mode %q", mode)
	}

	// Wait until Hub registers the node as connected.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if h.hub.IsConnected(nodeID) {
			return client
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("node %s did not appear connected on hub", nodeID)
	return client
}

func TestNodeLinkEndToEnd_BothTransports(t *testing.T) {
	modes := []transportMode{testModePipe, testModeWebSocket}
	for _, mode := range modes {
		mode := mode
		t.Run(string(mode), func(t *testing.T) {
			t.Run("RegisterAndLeaseRenewal", func(t *testing.T) {
				testRegisterAndLeaseRenewal(t, mode)
			})
			t.Run("ScopedWatchAndSnapshot", func(t *testing.T) {
				testScopedWatchAndSnapshot(t, mode)
			})
			t.Run("ReportStatusAndRemoveFinalizer", func(t *testing.T) {
				testReportStatusAndRemoveFinalizer(t, mode)
			})
			t.Run("ExecRawBinaryLossless", func(t *testing.T) {
				testExecRawBinaryLossless(t, mode)
			})
			t.Run("ConsolePTYResize", func(t *testing.T) {
				testConsolePTYResize(t, mode)
			})
			t.Run("TunnelSSRFAndAuthorizedForward", func(t *testing.T) {
				testTunnelSSRFAndAuthorizedForward(t, mode)
			})
			t.Run("DiskTransferStream", func(t *testing.T) {
				testDiskTransferStream(t, mode)
			})
		})
	}
}

func testRegisterAndLeaseRenewal(t *testing.T, mode transportMode) {
	h := newTestHarness(t, mode)
	nodeID := store.NewNodeID()
	client := h.connectNode(t, mode, nodeID, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Verify connected nodes & metrics.
	if !h.hub.IsConnected(nodeID) {
		t.Fatalf("expected node %s to be connected", nodeID)
	}
	connected := h.hub.ConnectedNodes()
	if len(connected) != 1 || connected[0] != nodeID {
		t.Fatalf("ConnectedNodes() = %v, want [%s]", connected, nodeID)
	}
	if got := h.metrics.NodeLinkConnectedNodes.WithLabelValues(string(mode)).Value(); got != 1 {
		t.Fatalf("compute_nodelink_connected_nodes{mode=%q} = %v, want 1", mode, got)
	}

	// Register node.
	regResp, err := client.Register(ctx, model.Node{
		ObjectMeta: model.ObjectMeta{
			ID:   nodeID,
			Name: "worker-alpha",
		},
		Status: model.NodeStatus{
			Phase:    "Ready",
			Arch:     "amd64",
			OS:       "linux",
			Hostname: "worker-alpha",
			Capacity: model.ResourceVector{MilliVCPU: 8000, MemoryMB: 16384, DiskMB: 100000},
		},
	})
	if err != nil {
		t.Fatalf("Register failed: %v", err)
	}
	if regResp.Node.ID != nodeID {
		t.Fatalf("registered node ID = %q, want %q", regResp.Node.ID, nodeID)
	}

	// Verify Node persisted in store.
	var storedNode model.Node
	if err := h.store.Get(ctx, model.KindNode, nodeID, &storedNode); err != nil {
		t.Fatalf("store.Get(Node) failed: %v", err)
	}
	if storedNode.Status.Hostname != "worker-alpha" || storedNode.Status.Capacity.MilliVCPU != 8000 {
		t.Fatalf("unexpected stored node: %+v", storedNode)
	}

	// Renew lease twice and verify persistence + renew time progression.
	lease1, err := client.RenewLease(ctx, "holder-1", 10)
	if err != nil {
		t.Fatalf("RenewLease #1 failed: %v", err)
	}
	if lease1.Spec.NodeID != nodeID || lease1.Spec.HolderID != "holder-1" || lease1.Spec.Transitions != 1 {
		t.Fatalf("unexpected lease1: %+v", lease1)
	}

	time.Sleep(5 * time.Millisecond)
	lease2, err := client.RenewLease(ctx, "holder-2", 15)
	if err != nil {
		t.Fatalf("RenewLease #2 failed: %v", err)
	}
	if lease2.Spec.HolderID != "holder-2" || lease2.Spec.Transitions != 2 || lease2.Spec.LeaseDurationSec != 15 {
		t.Fatalf("unexpected lease2: %+v", lease2)
	}
	if !lease2.Spec.RenewTime.After(lease1.Spec.RenewTime) {
		t.Fatalf("expected lease2.RenewTime (%v) > lease1.RenewTime (%v)", lease2.Spec.RenewTime, lease1.Spec.RenewTime)
	}

	// Verify NodeLease persisted in store.
	var storedLease model.NodeLease
	if err := h.store.Get(ctx, model.KindNodeLease, "nls_"+nodeID, &storedLease); err != nil {
		t.Fatalf("store.Get(NodeLease) failed: %v", err)
	}
	if storedLease.Spec.Transitions != 2 || storedLease.Spec.HolderID != "holder-2" {
		t.Fatalf("unexpected stored lease: %+v", storedLease)
	}
}

func testScopedWatchAndSnapshot(t *testing.T, mode transportMode) {
	h := newTestHarness(t, mode)
	nodeA := store.NewNodeID()
	nodeB := store.NewNodeID()

	clientA := h.connectNode(t, mode, nodeA, nil)
	clientB := h.connectNode(t, mode, nodeB, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Seed a sandbox bound to nodeA before snapshot.
	sbxPre := model.Sandbox{
		ObjectMeta: model.ObjectMeta{Name: "pre-bound-a", TenantID: "tnt_1"},
		Spec:       model.SandboxSpec{DesiredState: model.DesiredStateRunning, Runtime: model.RuntimeFirecracker, ImageRef: "ubuntu:24.04"},
		Binding:    &model.SandboxBinding{NodeID: nodeA, BoundAt: time.Now().UTC(), Epoch: 1},
	}
	if err := h.store.Create(ctx, model.KindSandbox, &sbxPre); err != nil {
		t.Fatalf("create pre-bound sandbox: %v", err)
	}

	// Snapshot on nodeA should see sbxPre; snapshot on nodeB should NOT.
	snapA, err := clientA.ListSnapshot(ctx, []model.ObjectKind{model.KindSandbox}, false)
	if err != nil {
		t.Fatalf("ListSnapshot A failed: %v", err)
	}
	if len(snapA.Items[model.KindSandbox]) != 1 {
		t.Fatalf("nodeA snapshot sandboxes = %d, want 1", len(snapA.Items[model.KindSandbox]))
	}
	snapB, err := clientB.ListSnapshot(ctx, []model.ObjectKind{model.KindSandbox}, false)
	if err != nil {
		t.Fatalf("ListSnapshot B failed: %v", err)
	}
	if len(snapB.Items[model.KindSandbox]) != 0 {
		t.Fatalf("nodeB snapshot sandboxes = %d, want 0", len(snapB.Items[model.KindSandbox]))
	}

	// Start scoped watches on both nodes from snapA.ResourceVersion.
	watchCtxA, cancelA := context.WithCancel(ctx)
	defer cancelA()
	chA, err := clientA.Watch(watchCtxA, []model.ObjectKind{model.KindSandbox, model.KindNetwork}, snapA.ResourceVersion)
	if err != nil {
		t.Fatalf("Watch A failed: %v", err)
	}
	watchCtxB, cancelB := context.WithCancel(ctx)
	defer cancelB()
	chB, err := clientB.Watch(watchCtxB, []model.ObjectKind{model.KindSandbox, model.KindNetwork}, snapB.ResourceVersion)
	if err != nil {
		t.Fatalf("Watch B failed: %v", err)
	}

	// Create an unbound sandbox, then bind it to nodeA.
	sbxA := model.Sandbox{
		ObjectMeta: model.ObjectMeta{Name: "live-sbx-a", TenantID: "tnt_1"},
		Spec:       model.SandboxSpec{DesiredState: model.DesiredStateRunning, Runtime: model.RuntimeFirecracker, ImageRef: "ubuntu:24.04"},
	}
	if err := h.store.Create(ctx, model.KindSandbox, &sbxA); err != nil {
		t.Fatalf("create sbxA: %v", err)
	}
	if _, err := h.store.UpdateBinding(ctx, model.KindSandbox, sbxA.ID, sbxA.ResourceVersion, &model.SandboxBinding{
		NodeID:  nodeA,
		BoundAt: time.Now().UTC(),
		Epoch:   1,
	}); err != nil {
		t.Fatalf("bind sbxA to nodeA: %v", err)
	}

	// Also create a cluster-wide Network (both nodes should receive it).
	netObj := model.Network{
		ObjectMeta: model.ObjectMeta{Name: "shared-net", TenantID: "tnt_1"},
		Spec:       model.NetworkSpec{CIDR: "10.99.0.0/24", VNI: 100, Mode: model.NetworkModeShared},
	}
	if err := h.store.Create(ctx, model.KindNetwork, &netObj); err != nil {
		t.Fatalf("create network: %v", err)
	}

	// NodeA must receive the Sandbox binding event AND the Network event.
	gotSbxA := false
	gotNetA := false
	deadline := time.After(3 * time.Second)
	for !(gotSbxA && gotNetA) {
		select {
		case ev, ok := <-chA:
			if !ok {
				t.Fatalf("watch A closed unexpectedly")
			}
			if ev.Kind == model.KindSandbox && ev.ObjectID == sbxA.ID && ev.NodeID == nodeA {
				gotSbxA = true
			}
			if ev.Kind == model.KindNetwork && ev.ObjectID == netObj.ID {
				gotNetA = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for nodeA watch events (gotSbxA=%v, gotNetA=%v)", gotSbxA, gotNetA)
		}
	}

	// NodeB must receive the Network event and MUST NOT receive sbxA.
	gotNetB := false
	deadlineB := time.After(3 * time.Second)
	for !gotNetB {
		select {
		case ev, ok := <-chB:
			if !ok {
				t.Fatalf("watch B closed unexpectedly")
			}
			if ev.Kind == model.KindSandbox && ev.ObjectID == sbxA.ID {
				t.Fatalf("nodeB erroneously received sandbox event bound to nodeA: %+v", ev)
			}
			if ev.Kind == model.KindNetwork && ev.ObjectID == netObj.ID {
				gotNetB = true
			}
		case <-deadlineB:
			t.Fatalf("timed out waiting for nodeB network event")
		}
	}
}

func testReportStatusAndRemoveFinalizer(t *testing.T, mode transportMode) {
	h := newTestHarness(t, mode)
	nodeID := store.NewNodeID()
	client := h.connectNode(t, mode, nodeID, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Create a sandbox bound to nodeID with a cleanup finalizer.
	sbx := model.Sandbox{
		ObjectMeta: model.ObjectMeta{
			Name:       "status-test-sbx",
			TenantID:   "tnt_1",
			Finalizers: []string{model.FinalizerSandboxCleanup},
		},
		Spec:    model.SandboxSpec{DesiredState: model.DesiredStateRunning, Runtime: model.RuntimeFirecracker, ImageRef: "ubuntu:24.04"},
		Binding: &model.SandboxBinding{NodeID: nodeID, BoundAt: time.Now().UTC(), Epoch: 1},
	}
	if err := h.store.Create(ctx, model.KindSandbox, &sbx); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	// ReportStatus with wrong RV must return store.ErrConflict.
	if _, err := client.ReportStatus(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion+999, model.SandboxStatus{
		Phase: "Running",
	}, "Running"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("expected ErrConflict on stale RV, got: %v", err)
	}

	// ReportStatus with correct RV succeeds and persists Status + Conditions + ObservedGeneration.
	newStatus := model.SandboxStatus{
		Phase:              "Running",
		ObservedGeneration: sbx.Generation,
		Conditions: []model.Condition{
			{Type: "RuntimeReady", Status: model.ConditionTrue, ObservedGeneration: sbx.Generation, LastTransitionTime: time.Now().UTC()},
		},
		Endpoints: model.SandboxEndpoints{OverlayIP: "10.42.0.10"},
	}
	rvAfterStatus, err := client.ReportStatus(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, newStatus, "Running")
	if err != nil {
		t.Fatalf("ReportStatus failed: %v", err)
	}
	if rvAfterStatus <= sbx.ResourceVersion {
		t.Fatalf("expected rvAfterStatus (%d) > %d", rvAfterStatus, sbx.ResourceVersion)
	}

	var fetched model.Sandbox
	if err := h.store.Get(ctx, model.KindSandbox, sbx.ID, &fetched); err != nil {
		t.Fatalf("store.Get sandbox failed: %v", err)
	}
	if fetched.Status.Phase != "Running" || fetched.Status.ObservedGeneration != sbx.Generation || fetched.Status.Endpoints.OverlayIP != "10.42.0.10" {
		t.Fatalf("unexpected fetched sandbox status: %+v", fetched.Status)
	}

	// Mark sandbox for deletion (remains due to finalizer).
	rvDeleting, err := h.store.Delete(ctx, model.KindSandbox, sbx.ID)
	if err != nil {
		t.Fatalf("store.Delete sandbox failed: %v", err)
	}

	// Node removes finalizer -> sandbox is hard-deleted!
	if _, err := client.RemoveFinalizer(ctx, model.KindSandbox, sbx.ID, rvDeleting, model.FinalizerSandboxCleanup); err != nil {
		t.Fatalf("RemoveFinalizer failed: %v", err)
	}

	if err := h.store.Get(ctx, model.KindSandbox, sbx.ID, &fetched); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after removing last finalizer on deleting sandbox, got: %v", err)
	}
}

func testExecRawBinaryLossless(t *testing.T, mode transportMode) {
	h := newTestHarness(t, mode)
	nodeID := store.NewNodeID()
	client := h.connectNode(t, mode, nodeID, nil)

	// Build a binary payload containing all 256 byte values (0x00..0xff) including NULs and invalid UTF-8.
	rawPayload := make([]byte, 256*4)
	for i := range rawPayload {
		rawPayload[i] = byte(i % 256)
	}
	stderrPayload := []byte{0xff, 0xfe, 0x00, 0x80, 0x81, 0x01, 0x02}

	client.HandleStream(StreamExec, func(_ context.Context, hdr StreamHeader, stream net.Conn) {
		defer stream.Close()
		if hdr.SandboxID != "sbx_bin" || len(hdr.Command) != 2 || hdr.User != "root" {
			_ = WriteErrorFrame(stream, "unexpected exec header")
			return
		}
		typ, data, err := ReadFrame(stream)
		if err != nil || typ != FrameStdin {
			_ = WriteErrorFrame(stream, "expected stdin frame")
			return
		}
		// Echo stdin bytes back verbatim on stdout, send binary stderr, then exit code 42.
		_ = WriteFrame(stream, FrameStdout, data)
		_ = WriteFrame(stream, FrameStderr, stderrPayload)
		_ = WriteExitFrame(stream, 42)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	stream, err := h.hub.OpenExec(ctx, nodeID, StreamHeader{
		SandboxID: "sbx_bin",
		Command:   []string{"/bin/cat", "-"},
		User:      "root",
		WorkDir:   "/tmp",
	})
	if err != nil {
		t.Fatalf("OpenExec failed: %v", err)
	}

	if got := h.metrics.NodeLinkStreamsActive.WithLabelValues(string(StreamExec)).Value(); got != 1 {
		t.Fatalf("compute_nodelink_streams_active{stream_type=exec} = %v, want 1", got)
	}

	if err := WriteFrame(stream, FrameStdin, rawPayload); err != nil {
		t.Fatalf("WriteFrame(stdin) failed: %v", err)
	}

	typ, gotStdout, err := ReadFrame(stream)
	if err != nil || typ != FrameStdout {
		t.Fatalf("ReadFrame(stdout) = (%v, err=%v), want FrameStdout", typ, err)
	}
	if !bytes.Equal(gotStdout, rawPayload) {
		t.Fatalf("stdout binary payload corrupted (got %d bytes, want %d bytes)", len(gotStdout), len(rawPayload))
	}

	typ, gotStderr, err := ReadFrame(stream)
	if err != nil || typ != FrameStderr {
		t.Fatalf("ReadFrame(stderr) = (%v, err=%v), want FrameStderr", typ, err)
	}
	if !bytes.Equal(gotStderr, stderrPayload) {
		t.Fatalf("stderr binary payload corrupted: got %x, want %x", gotStderr, stderrPayload)
	}

	typ, exitBytes, err := ReadFrame(stream)
	if err != nil || typ != FrameExit {
		t.Fatalf("ReadFrame(exit) = (%v, err=%v), want FrameExit", typ, err)
	}
	code, err := DecodeExitPayload(exitBytes)
	if err != nil || code != 42 {
		t.Fatalf("exit code = (%d, err=%v), want 42", code, err)
	}

	_ = stream.Close()
	if got := h.metrics.NodeLinkStreamsActive.WithLabelValues(string(StreamExec)).Value(); got != 0 {
		t.Fatalf("compute_nodelink_streams_active{stream_type=exec} after close = %v, want 0", got)
	}
}

func testConsolePTYResize(t *testing.T, mode transportMode) {
	h := newTestHarness(t, mode)
	nodeID := store.NewNodeID()
	client := h.connectNode(t, mode, nodeID, nil)

	type dims struct{ rows, cols uint16 }
	resizedCh := make(chan dims, 1)

	client.HandleStream(StreamConsole, func(_ context.Context, hdr StreamHeader, stream net.Conn) {
		defer stream.Close()
		if !hdr.TTY || hdr.Rows != 24 || hdr.Cols != 80 {
			_ = WriteErrorFrame(stream, "unexpected initial PTY size")
			return
		}
		typ, payload, err := ReadFrame(stream)
		if err != nil || typ != FrameResize {
			_ = WriteErrorFrame(stream, "expected resize frame")
			return
		}
		r, c, err := DecodeResizePayload(payload)
		if err != nil {
			_ = WriteErrorFrame(stream, err.Error())
			return
		}
		resizedCh <- dims{rows: r, cols: c}

		// Read stdin byte and echo back + exit 0.
		typ, in, err := ReadFrame(stream)
		if err == nil && typ == FrameStdin {
			_ = WriteFrame(stream, FrameStdout, in)
		}
		_ = WriteExitFrame(stream, 0)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	stream, err := h.hub.OpenConsole(ctx, nodeID, StreamHeader{
		SandboxID: "sbx_pty",
		TTY:       true,
		Rows:      24,
		Cols:      80,
	})
	if err != nil {
		t.Fatalf("OpenConsole failed: %v", err)
	}
	defer stream.Close()

	if err := WriteResizeFrame(stream, 48, 132); err != nil {
		t.Fatalf("WriteResizeFrame failed: %v", err)
	}
	if err := WriteFrame(stream, FrameStdin, []byte{0x1b, '[', 'A'}); err != nil {
		t.Fatalf("WriteFrame(stdin) failed: %v", err)
	}

	select {
	case d := <-resizedCh:
		if d.rows != 48 || d.cols != 132 {
			t.Fatalf("received PTY resize (%d, %d), want (48, 132)", d.rows, d.cols)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for PTY resize")
	}

	typ, out, err := ReadFrame(stream)
	if err != nil || typ != FrameStdout || !bytes.Equal(out, []byte{0x1b, '[', 'A'}) {
		t.Fatalf("console echo = (%v, %x, err=%v)", typ, out, err)
	}
	typ, exitBytes, err := ReadFrame(stream)
	if err != nil || typ != FrameExit {
		t.Fatalf("console exit = (%v, err=%v)", typ, err)
	}
	if code, err := DecodeExitPayload(exitBytes); err != nil || code != 0 {
		t.Fatalf("console exit code = (%d, err=%v), want 0", code, err)
	}
}

func testTunnelSSRFAndAuthorizedForward(t *testing.T, mode transportMode) {
	h := newTestHarness(t, mode)
	nodeID := store.NewNodeID()
	sandboxID := store.NewSandboxID()
	authorizedIP := "10.200.0.15"

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Persist an authorized NetworkEndpoint for sandboxID on nodeID.
	ep := model.NetworkEndpoint{
		ObjectMeta: model.ObjectMeta{Name: "ep-1", TenantID: "tnt_1"},
		Spec: model.NetworkEndpointSpec{
			SandboxID: sandboxID,
			NetworkID: "net_1",
			NodeID:    nodeID,
			IP:        authorizedIP,
			MAC:       "02:00:00:00:00:15",
		},
	}
	if err := h.store.Create(ctx, model.KindNetworkEndpoint, &ep); err != nil {
		t.Fatalf("create network endpoint: %v", err)
	}

	var handlerCalls atomic.Int32
	var clientRejections atomic.Int32

	authz := func(_ context.Context, sbxID string) ([]string, error) {
		if sbxID == sandboxID {
			return []string{authorizedIP}, nil
		}
		return nil, nil
	}

	client := h.connectNode(t, mode, nodeID, authz)
	client.onTunnelRejected = func(_ StreamHeader, _ error) {
		clientRejections.Add(1)
	}
	client.HandleStream(StreamTunnel, func(_ context.Context, hdr StreamHeader, stream net.Conn) {
		handlerCalls.Add(1)
		defer stream.Close()
		// Echo back any raw TCP bytes received.
		_, _ = io.Copy(stream, stream)
	})

	// 1. Hub-side SSRF rejections.
	ssrfTargets := []string{
		"127.0.0.1",
		"127.0.0.53",
		"::1",
		"169.254.169.254",
		"fe80::1",
		"0.0.0.0",
		"10.0.0.1", // unowned host IP
	}
	for _, badIP := range ssrfTargets {
		conn, err := h.hub.OpenTunnel(ctx, nodeID, sandboxID, badIP, 80)
		if !errors.Is(err, ErrTunnelSSRF) {
			if conn != nil {
				_ = conn.Close()
			}
			t.Fatalf("Hub.OpenTunnel(%q) error = %v, want ErrTunnelSSRF", badIP, err)
		}
	}

	// 2. Client-side SSRF enforcement (defense-in-depth): bypass Hub's OpenTunnel check
	// via openStream directly and verify Client rejects 127.0.0.1 and 169.254.169.254
	// without invoking the StreamTunnel handler!
	for _, badIP := range []string{"127.0.0.1", "169.254.169.254"} {
		st, err := h.hub.openStream(ctx, nodeID, StreamHeader{
			Type:       StreamTunnel,
			SandboxID:  sandboxID,
			TargetIP:   badIP,
			TargetPort: 80,
		})
		if err != nil {
			t.Fatalf("direct openStream(%q) failed: %v", badIP, err)
		}
		buf := make([]byte, 16)
		_, readErr := st.Read(buf)
		_ = st.Close()
		if readErr == nil {
			t.Fatalf("expected client to close rejected SSRF tunnel stream for %q", badIP)
		}
	}
	if handlerCalls.Load() != 0 {
		t.Fatalf("tunnel handler was invoked %d times for SSRF targets, want 0", handlerCalls.Load())
	}
	if clientRejections.Load() != 2 {
		t.Fatalf("clientRejections = %d, want 2", clientRejections.Load())
	}

	// 3. Authorized sandbox IP succeeds and forwards raw bidirectional bytes.
	tunnel, err := h.hub.OpenTunnel(ctx, nodeID, sandboxID, authorizedIP, 8080)
	if err != nil {
		t.Fatalf("OpenTunnel(%s) failed: %v", authorizedIP, err)
	}
	defer tunnel.Close()

	msg := []byte("GET /health HTTP/1.1\r\nHost: sandbox\r\n\r\n")
	if _, err := tunnel.Write(msg); err != nil {
		t.Fatalf("tunnel write failed: %v", err)
	}
	reply := make([]byte, len(msg))
	if _, err := io.ReadFull(tunnel, reply); err != nil {
		t.Fatalf("tunnel read failed: %v", err)
	}
	if !bytes.Equal(reply, msg) {
		t.Fatalf("tunnel echo mismatch: got %q, want %q", reply, msg)
	}
	if handlerCalls.Load() != 1 {
		t.Fatalf("tunnel handler calls = %d, want 1", handlerCalls.Load())
	}
}

func testDiskTransferStream(t *testing.T, mode transportMode) {
	h := newTestHarness(t, mode)
	nodeID := store.NewNodeID()
	client := h.connectNode(t, mode, nodeID, nil)

	chunk := bytes.Repeat([]byte{0xde, 0xad, 0xbe, 0xef, 0x00, 0xff}, 1024)
	received := make(chan []byte, 1)

	client.HandleStream(StreamDiskTransfer, func(_ context.Context, hdr StreamHeader, stream net.Conn) {
		defer stream.Close()
		if hdr.MigrationID != "mig_1" || hdr.SandboxID != "sbx_1" {
			return
		}
		data, err := io.ReadAll(stream)
		if err == nil {
			received <- data
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	stream, err := h.hub.OpenDiskTransfer(ctx, nodeID, StreamHeader{
		MigrationID: "mig_1",
		SandboxID:   "sbx_1",
	})
	if err != nil {
		t.Fatalf("OpenDiskTransfer failed: %v", err)
	}
	if _, err := stream.Write(chunk); err != nil {
		t.Fatalf("disk transfer write failed: %v", err)
	}
	_ = stream.Close()

	select {
	case got := <-received:
		if !bytes.Equal(got, chunk) {
			t.Fatalf("disk transfer mismatch: got %d bytes, want %d bytes", len(got), len(chunk))
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for disk transfer")
	}
}

func TestWebSocketUnauthorizedRejected(t *testing.T) {
	h := newTestHarness(t, testModeWebSocket)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	client := NewClient(ClientConfig{
		NodeID:         store.NewNodeID(),
		InitialBackoff: 10 * time.Millisecond,
		MaxBackoff:     50 * time.Millisecond,
	})
	defer client.Close()

	err := client.DialWebSocket(ctx, h.wsURL, "wrong-token", nil)
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("DialWebSocket with wrong token = %v, want ErrUnauthorized", err)
	}
}
