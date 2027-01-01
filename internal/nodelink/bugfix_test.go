package nodelink

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/model"
)

func TestWatchEmitsDeletedWhenSandboxMigratesAway(t *testing.T) {
	h := newTestHarness(t, testModePipe)
	node1 := store.NewNodeID()
	node2 := store.NewNodeID()
	client1 := h.connectNode(t, testModePipe, node1, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Create sandbox initially bound to node1.
	sbx := model.Sandbox{
		ObjectMeta: model.ObjectMeta{ID: "sbx_watch_mig", Name: "watch-mig", TenantID: "ten_1"},
		Spec:       model.SandboxSpec{Runtime: model.RuntimeFirecracker},
		Binding:    &model.SandboxBinding{NodeID: node1, BoundAt: time.Now().UTC(), Epoch: 1},
	}
	if err := h.store.Create(ctx, model.KindSandbox, &sbx); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	evCh, err := client1.Watch(ctx, []model.ObjectKind{model.KindSandbox}, sbx.ResourceVersion)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	// Switch binding from node1 to node2.
	if _, err := h.store.UpdateBinding(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, &model.SandboxBinding{
		NodeID:  node2,
		BoundAt: time.Now().UTC(),
		Epoch:   2,
	}); err != nil {
		t.Fatalf("UpdateBinding: %v", err)
	}

	select {
	case ev := <-evCh:
		if ev.Type != model.WatchEventDeleted || ev.ObjectID != sbx.ID {
			t.Fatalf("got watch event (%s, %s), want (DELETED, %s)", ev.Type, ev.ObjectID, sbx.ID)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for synthetic DELETED event on node1")
	}
}

func TestRegisterMergesLabelsOnReRegistration(t *testing.T) {
	h := newTestHarness(t, testModePipe)
	nodeID := store.NewNodeID()
	client := h.connectNode(t, testModePipe, nodeID, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Initial registration with one label.
	_, err := client.Register(ctx, model.Node{
		ObjectMeta: model.ObjectMeta{
			ID:     nodeID,
			Name:   "worker-1",
			Labels: map[string]string{"zone": "us-central1-a"},
		},
		Spec: model.NodeSpec{
			Labels: map[string]string{"zone": "us-central1-a"},
		},
		Status: model.NodeStatus{Phase: "Ready"},
	})
	if err != nil {
		t.Fatalf("first Register: %v", err)
	}

	// Re-register with additional worker labels (simulating COMPUTE_NODE_LABELS).
	resp, err := client.Register(ctx, model.Node{
		ObjectMeta: model.ObjectMeta{
			ID:     nodeID,
			Name:   "worker-1",
			Labels: map[string]string{"tier": "gpu", "role": "compute"},
		},
		Spec: model.NodeSpec{
			Labels: map[string]string{"tier": "gpu", "role": "compute"},
		},
		Status: model.NodeStatus{Phase: "Ready"},
	})
	if err != nil {
		t.Fatalf("second Register: %v", err)
	}

	if resp.Node.Labels["zone"] != "us-central1-a" || resp.Node.Labels["tier"] != "gpu" || resp.Node.Labels["role"] != "compute" {
		t.Fatalf("unexpected merged Node.Labels: %v", resp.Node.Labels)
	}
	if resp.Node.Spec.Labels["zone"] != "us-central1-a" || resp.Node.Spec.Labels["tier"] != "gpu" || resp.Node.Spec.Labels["role"] != "compute" {
		t.Fatalf("unexpected merged Node.Spec.Labels: %v", resp.Node.Spec.Labels)
	}
}

func TestAuthorizeNodeMutation_FailClosedAndNilBindings(t *testing.T) {
	h := newTestHarness(t, testModePipe)
	nodeID := store.NewNodeID()
	client := h.connectNode(t, testModePipe, nodeID, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Create objects that a worker must NOT be allowed to mutate.
	nw := model.Network{ObjectMeta: model.ObjectMeta{ID: "net_auth_1", Name: "n1", TenantID: "t1"}}
	if err := h.store.Create(ctx, model.KindNetwork, &nw); err != nil {
		t.Fatalf("create network: %v", err)
	}
	vol := model.Volume{ObjectMeta: model.ObjectMeta{ID: "vol_unbound_1", Name: "v1", TenantID: "t1"}}
	if err := h.store.Create(ctx, model.KindVolume, &vol); err != nil {
		t.Fatalf("create volume: %v", err)
	}
	snap := model.VolumeSnapshot{ObjectMeta: model.ObjectMeta{ID: "vsn_nonode_1", Name: "s1", TenantID: "t1"}}
	if err := h.store.Create(ctx, model.KindVolumeSnapshot, &snap); err != nil {
		t.Fatalf("create snapshot: %v", err)
	}

	if _, err := client.ReportStatus(ctx, model.KindNetwork, nw.ID, nw.ResourceVersion, model.NetworkStatus{}, "Active"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("KindNetwork ReportStatus err = %v, want ErrUnauthorized", err)
	}
	if _, err := client.ReportStatus(ctx, model.KindVolume, vol.ID, vol.ResourceVersion, model.VolumeStatus{Phase: "Bound"}, "Bound"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unbound KindVolume ReportStatus err = %v, want ErrUnauthorized", err)
	}
	if _, err := client.ReportStatus(ctx, model.KindVolumeSnapshot, snap.ID, snap.ResourceVersion, model.VolumeSnapshotStatus{Phase: "Ready"}, "Ready"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("empty-node KindVolumeSnapshot ReportStatus err = %v, want ErrUnauthorized", err)
	}
}

func TestRegisterPreservesAllocatedAndConditions(t *testing.T) {
	h := newTestHarness(t, testModePipe)
	nodeID := store.NewNodeID()
	client := h.connectNode(t, testModePipe, nodeID, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Seed node with scheduler-owned Allocated and controller-owned Conditions.
	seed := model.Node{
		ObjectMeta: model.ObjectMeta{ID: nodeID, Name: "worker-alloc"},
		Status: model.NodeStatus{
			Phase:     "Ready",
			Allocated: model.ResourceVector{MilliVCPU: 2000, MemoryMB: 4096, DiskMB: 10240},
			Conditions: []model.Condition{
				{Type: "Ready", Status: model.ConditionTrue, Reason: "LeaseValid"},
			},
		},
	}
	if err := h.store.Create(ctx, model.KindNode, &seed); err != nil {
		t.Fatalf("seed node: %v", err)
	}

	// Re-register with zero Allocated and nil Conditions (as a reconnecting worker does).
	resp, err := client.Register(ctx, model.Node{
		ObjectMeta: model.ObjectMeta{ID: nodeID, Name: "worker-alloc"},
		Status: model.NodeStatus{
			Phase:       "Ready",
			Allocatable: model.ResourceVector{MilliVCPU: 8000, MemoryMB: 16384, DiskMB: 100000},
		},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if resp.Node.Status.Allocated.MilliVCPU != 2000 || resp.Node.Status.Allocated.MemoryMB != 4096 {
		t.Fatalf("Allocated wiped on reconnect: got %+v", resp.Node.Status.Allocated)
	}
	if len(resp.Node.Status.Conditions) != 1 || resp.Node.Status.Conditions[0].Type != "Ready" {
		t.Fatalf("Conditions wiped on reconnect: got %+v", resp.Node.Status.Conditions)
	}
}

func TestSingleUseNodeTokenAtomicClaimRaceAndDurableMint(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	hub := NewHub(HubConfig{Store: st})
	defer hub.Close()

	srv := httptest.NewServer(hub.HTTPHandler())
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	bootstrapPlain, bootstrapHash, err := GenerateToken()
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	tok := model.NodeToken{
		ObjectMeta: model.ObjectMeta{ID: "ntk_single_race", Name: "single-race"},
		TokenHash:  bootstrapHash,
		SingleUse:  true,
		ExpiresAt:  time.Now().UTC().Add(time.Hour),
	}
	if err := st.Create(ctx, model.KindNodeToken, &tok); err != nil {
		t.Fatalf("create token: %v", err)
	}

	// Race 6 distinct workers against the same single-use token.
	const workers = 6
	var succeeded atomic.Int32
	var winnerClient *Client
	var winnerNodeID string
	var winMu sync.Mutex
	var wg sync.WaitGroup
	start := make(chan struct{})

	for i := 0; i < workers; i++ {
		wg.Add(1)
		nid := store.NewNodeID()
		go func(nodeID string) {
			defer wg.Done()
			c := NewClient(ClientConfig{NodeID: nodeID, InitialBackoff: 5 * time.Millisecond})
			<-start
			if dErr := c.DialWebSocket(ctx, wsURL, bootstrapPlain, nil); dErr == nil {
				succeeded.Add(1)
				winMu.Lock()
				winnerClient = c
				winnerNodeID = nodeID
				winMu.Unlock()
			} else {
				_ = c.Close()
			}
		}(nid)
	}
	close(start)
	wg.Wait()

	if got := succeeded.Load(); got != 1 {
		t.Fatalf("expected exactly 1 worker to claim single-use token, got %d", got)
	}
	defer winnerClient.Close()

	// Winner registers and receives a durable per-node credential token.
	regResp, err := winnerClient.Register(ctx, model.Node{
		ObjectMeta: model.ObjectMeta{ID: winnerNodeID, Name: "winner"},
		Status:     model.NodeStatus{Phase: "Ready"},
	})
	if err != nil {
		t.Fatalf("winner Register: %v", err)
	}
	if regResp.NodeToken == "" {
		t.Fatal("expected durable NodeToken to be minted on Register")
	}

	// Expire the bootstrap token and verify the durable token still authenticates!
	var curTok model.NodeToken
	if err := st.Get(ctx, model.KindNodeToken, tok.ID, &curTok); err != nil {
		t.Fatalf("get bootstrap token: %v", err)
	}
	_, err = st.UpdateSpec(ctx, model.KindNodeToken, tok.ID, curTok.ResourceVersion, func(_ json.RawMessage) (any, error) {
		return map[string]any{
			"token_hash":      bootstrapHash,
			"single_use":      true,
			"used_by_node_id": winnerNodeID,
			"expires_at":      time.Now().UTC().Add(-time.Minute),
		}, nil
	})
	if err != nil {
		t.Fatalf("expire bootstrap token: %v", err)
	}

	// Reconnect using durable token must succeed.
	reconn := NewClient(ClientConfig{NodeID: winnerNodeID})
	defer reconn.Close()
	if err := reconn.DialWebSocket(ctx, wsURL, regResp.NodeToken, nil); err != nil {
		t.Fatalf("reconnect with durable token failed: %v", err)
	}
	// Verify an unrelated node cannot use the durable token.
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	req.Header.Set("Authorization", "Bearer "+regResp.NodeToken)
	req.Header.Set(HeaderNodeID, "nod_imposter")
	if _, _, authErr := hub.authenticateRequest(ctx, req); !errors.Is(authErr, ErrUnauthorized) {
		t.Fatalf("imposter auth err = %v, want ErrUnauthorized", authErr)
	}
}
