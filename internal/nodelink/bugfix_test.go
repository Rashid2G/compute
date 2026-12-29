package nodelink

import (
	"context"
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
