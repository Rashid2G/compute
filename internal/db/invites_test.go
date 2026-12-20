package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openInvitesTestStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "invites_test.db")
	s, err := NewStore(dbPath)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestHashNodeSecret(t *testing.T) {
	h1 := HashNodeSecret("secret-token")
	h2 := HashNodeSecret("  secret-token \n")
	if h1 != h2 {
		t.Fatalf("expected trimmed secrets to hash identically: %q != %q", h1, h2)
	}
	if len(h1) != 64 {
		t.Fatalf("expected 64-char SHA-256 hex digest, got len=%d (%q)", len(h1), h1)
	}
	if strings.HasPrefix(h1, "sha256:") {
		t.Fatalf("expected raw SHA-256 hex without prefix, got %q", h1)
	}
}

func TestNodeInvite_SingleUseConsumption(t *testing.T) {
	s := openInvitesTestStore(t)
	ctx := context.Background()

	rawToken := "cmp_inv_single_use_secret"
	inv := &NodeInvite{
		TokenHash:   HashNodeSecret(rawToken),
		TokenPrefix: "cmp_inv_sing",
		Name:        "worker-east-1",
		PoolID:      "gpu-pool",
		LabelsJSON:  `{"tier":"gpu"}`,
		CreatedBy:   "admin",
		ExpiresAt:   time.Now().UTC().Add(time.Hour),
	}
	if err := s.CreateNodeInvite(ctx, inv); err != nil {
		t.Fatalf("CreateNodeInvite: %v", err)
	}
	if inv.ID == "" {
		t.Fatal("expected generated invite ID")
	}
	if inv.MaxUses != 1 || inv.RuntimesJSON != `["auto"]` {
		t.Fatalf("unexpected defaults: max_uses=%d runtimes_json=%q", inv.MaxUses, inv.RuntimesJSON)
	}

	got, err := s.GetNodeInvite(ctx, inv.ID)
	if err != nil {
		t.Fatalf("GetNodeInvite: %v", err)
	}
	if got.TokenHash != inv.TokenHash || got.Name != "worker-east-1" || got.PoolID != "gpu-pool" {
		t.Fatalf("unexpected invite fetched: %+v", got)
	}

	list, err := s.ListNodeInvites(ctx)
	if err != nil {
		t.Fatalf("ListNodeInvites: %v", err)
	}
	if len(list) != 1 || list[0].ID != inv.ID {
		t.Fatalf("unexpected ListNodeInvites result: %+v", list)
	}

	consumed, err := s.ConsumeNodeInviteByToken(ctx, "  "+rawToken+" ")
	if err != nil {
		t.Fatalf("first ConsumeNodeInviteByToken failed: %v", err)
	}
	if consumed.UseCount != 1 {
		t.Fatalf("expected use_count=1, got %d", consumed.UseCount)
	}
	if consumed.RevokedAt == nil {
		t.Fatal("expected single-use invite to set revoked_at on consumption")
	}

	if _, err := s.ConsumeNodeInviteByToken(ctx, rawToken); !errors.Is(err, ErrInviteRevoked) {
		t.Fatalf("expected ErrInviteRevoked on second use, got %v", err)
	}
}

func TestNodeInvite_ReusableMaxUses(t *testing.T) {
	s := openInvitesTestStore(t)
	ctx := context.Background()

	rawToken := "cmp_inv_reusable_max3"
	inv := &NodeInvite{
		TokenHash:   HashNodeSecret(rawToken),
		TokenPrefix: "cmp_inv_reus",
		Name:        "autoscaler-pool",
		PoolID:      "default",
		Reusable:    true,
		MaxUses:     3,
		ExpiresAt:   time.Now().UTC().Add(time.Hour),
	}
	if err := s.CreateNodeInvite(ctx, inv); err != nil {
		t.Fatalf("CreateNodeInvite: %v", err)
	}

	for i := 1; i <= 3; i++ {
		consumed, err := s.ConsumeNodeInviteByToken(ctx, rawToken)
		if err != nil {
			t.Fatalf("use %d failed: %v", i, err)
		}
		if consumed.UseCount != i {
			t.Fatalf("expected use_count=%d, got %d", i, consumed.UseCount)
		}
		if consumed.RevokedAt != nil {
			t.Fatalf("reusable invite should not be revoked on use %d", i)
		}
	}

	if _, err := s.ConsumeNodeInviteByToken(ctx, rawToken); !errors.Is(err, ErrInviteExhausted) {
		t.Fatalf("expected ErrInviteExhausted on 4th use, got %v", err)
	}
}

func TestNodeInvite_ReusableUnlimited(t *testing.T) {
	s := openInvitesTestStore(t)
	ctx := context.Background()

	rawToken := "cmp_inv_reusable_unlimited"
	inv := &NodeInvite{
		TokenHash:   HashNodeSecret(rawToken),
		TokenPrefix: "cmp_inv_unli",
		Reusable:    true,
		MaxUses:     0,
		ExpiresAt:   time.Now().UTC().Add(time.Hour),
	}
	if err := s.CreateNodeInvite(ctx, inv); err != nil {
		t.Fatalf("CreateNodeInvite: %v", err)
	}

	for i := 1; i <= 5; i++ {
		consumed, err := s.ConsumeNodeInviteByToken(ctx, rawToken)
		if err != nil {
			t.Fatalf("use %d failed: %v", i, err)
		}
		if consumed.UseCount != i {
			t.Fatalf("expected use_count=%d, got %d", i, consumed.UseCount)
		}
	}
}

func TestNodeInvite_ExpiryRevocationAndNotFound(t *testing.T) {
	s := openInvitesTestStore(t)
	ctx := context.Background()

	if _, err := s.ConsumeNodeInviteByToken(ctx, ""); !errors.Is(err, ErrInviteNotFound) {
		t.Fatalf("expected ErrInviteNotFound for empty token, got %v", err)
	}
	if _, err := s.ConsumeNodeInviteByToken(ctx, "does-not-exist"); !errors.Is(err, ErrInviteNotFound) {
		t.Fatalf("expected ErrInviteNotFound for unknown token, got %v", err)
	}
	if _, err := s.GetNodeInvite(ctx, "inv_missing"); !errors.Is(err, ErrInviteNotFound) {
		t.Fatalf("expected ErrInviteNotFound for missing ID, got %v", err)
	}
	if err := s.RevokeNodeInvite(ctx, "inv_missing"); !errors.Is(err, ErrInviteNotFound) {
		t.Fatalf("expected ErrInviteNotFound revoking missing ID, got %v", err)
	}

	// Expired invite
	expiredRaw := "cmp_inv_expired_token"
	expiredInv := &NodeInvite{
		TokenHash:   HashNodeSecret(expiredRaw),
		TokenPrefix: "cmp_inv_expi",
		ExpiresAt:   time.Now().UTC().Add(-time.Minute),
	}
	if err := s.CreateNodeInvite(ctx, expiredInv); err != nil {
		t.Fatalf("CreateNodeInvite expired: %v", err)
	}
	if _, err := s.ConsumeNodeInviteByToken(ctx, expiredRaw); !errors.Is(err, ErrInviteExpired) {
		t.Fatalf("expected ErrInviteExpired, got %v", err)
	}

	// Manually revoked invite
	revokedRaw := "cmp_inv_manual_revoke"
	revokedInv := &NodeInvite{
		TokenHash:   HashNodeSecret(revokedRaw),
		TokenPrefix: "cmp_inv_manu",
		Reusable:    true,
		MaxUses:     10,
		ExpiresAt:   time.Now().UTC().Add(time.Hour),
	}
	if err := s.CreateNodeInvite(ctx, revokedInv); err != nil {
		t.Fatalf("CreateNodeInvite revoked: %v", err)
	}
	if err := s.RevokeNodeInvite(ctx, revokedInv.ID); err != nil {
		t.Fatalf("RevokeNodeInvite: %v", err)
	}
	// Idempotent revoke
	if err := s.RevokeNodeInvite(ctx, revokedInv.ID); err != nil {
		t.Fatalf("second RevokeNodeInvite should be idempotent, got %v", err)
	}
	if _, err := s.ConsumeNodeInviteByToken(ctx, revokedRaw); !errors.Is(err, ErrInviteRevoked) {
		t.Fatalf("expected ErrInviteRevoked, got %v", err)
	}
}

func TestJSONSerializationOmitsHashes(t *testing.T) {
	now := time.Now().UTC()
	inv := &NodeInvite{
		ID:          "inv_123",
		TokenHash:   "super_secret_token_hash_value",
		TokenPrefix: "cmp_inv_1234",
		Name:        "n1",
		PoolID:      "default",
		ExpiresAt:   now.Add(time.Hour),
		CreatedAt:   now,
	}
	invJSON, err := json.Marshal(inv)
	if err != nil {
		t.Fatalf("json.Marshal(NodeInvite): %v", err)
	}
	if strings.Contains(string(invJSON), "token_hash") || strings.Contains(string(invJSON), inv.TokenHash) {
		t.Fatalf("NodeInvite JSON leaked token_hash: %s", invJSON)
	}

	node := &WorkerNode{
		ID:             "nod_123",
		Name:           "node-1",
		PoolID:         "default",
		Status:         "ready",
		CredentialHash: "super_secret_credential_hash_value",
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	nodeJSON, err := json.Marshal(node)
	if err != nil {
		t.Fatalf("json.Marshal(WorkerNode): %v", err)
	}
	if strings.Contains(string(nodeJSON), "credential_hash") || strings.Contains(string(nodeJSON), node.CredentialHash) {
		t.Fatalf("WorkerNode JSON leaked credential_hash: %s", nodeJSON)
	}
}

func TestWorkerNode_CredentialVerifyRotateRevokeAndHeartbeatPreserve(t *testing.T) {
	s := openInvitesTestStore(t)
	ctx := context.Background()

	cred1 := "ncred_initial_secret_1"
	cred2 := "ncred_rotated_secret_2"
	hb := time.Now().UTC().Truncate(time.Second)

	node := &WorkerNode{
		ID:               "nod_mesh_1",
		Name:             "mesh-worker-1",
		PoolID:           "default",
		Role:             "worker",
		Status:           "ready",
		UnderlayIP:       "10.0.0.10",
		Arch:             "amd64",
		LabelsJSON:       `{}`,
		CapabilitiesJSON: `{}`,
		RuntimesJSON:     `{"firecracker":true,"kata":false}`,
		ProtocolVersion:  2,
		FeaturesJSON:     `["wg-mesh","vxlan"]`,
		CredentialHash:   HashNodeSecret(cred1),
		WGPublicKey:      "pubkey-abc=",
		WGEndpoint:       "203.0.113.10:51820",
		WGMeshIP:         "10.99.0.2",
		LastHeartbeat:    &hb,
	}
	if err := s.SaveWorkerNode(ctx, node); err != nil {
		t.Fatalf("SaveWorkerNode: %v", err)
	}

	// Verify new columns round-trip via GetWorkerNode and ListWorkerNodes
	got, err := s.GetWorkerNode(ctx, node.ID)
	if err != nil || got == nil {
		t.Fatalf("GetWorkerNode: node=%+v err=%v", got, err)
	}
	if got.RuntimesJSON != node.RuntimesJSON || got.ProtocolVersion != 2 || got.FeaturesJSON != node.FeaturesJSON ||
		got.CredentialHash != node.CredentialHash || got.WGPublicKey != node.WGPublicKey ||
		got.WGEndpoint != node.WGEndpoint || got.WGMeshIP != node.WGMeshIP {
		t.Fatalf("GetWorkerNode new fields mismatch: got=%+v want=%+v", got, node)
	}

	nodes, err := s.ListWorkerNodes(ctx)
	if err != nil || len(nodes) != 1 {
		t.Fatalf("ListWorkerNodes: len=%d err=%v", len(nodes), err)
	}
	if nodes[0].WGMeshIP != "10.99.0.2" || nodes[0].ProtocolVersion != 2 {
		t.Fatalf("ListWorkerNodes mismatch: %+v", nodes[0])
	}

	// Verify credential
	if _, err := s.VerifyNodeCredential(ctx, ""); !errors.Is(err, ErrInvalidCredential) {
		t.Fatalf("expected ErrInvalidCredential for empty credential, got %v", err)
	}
	if _, err := s.VerifyNodeCredential(ctx, "wrong-cred"); !errors.Is(err, ErrInvalidCredential) {
		t.Fatalf("expected ErrInvalidCredential for wrong credential, got %v", err)
	}
	verified, err := s.VerifyNodeCredential(ctx, " "+cred1+"\n")
	if err != nil {
		t.Fatalf("VerifyNodeCredential(cred1): %v", err)
	}
	if verified.ID != node.ID {
		t.Fatalf("expected node %s, got %s", node.ID, verified.ID)
	}

	// Duplicate credential_hash rejected by partial unique index
	dupNode := &WorkerNode{
		ID:             "nod_mesh_2",
		Name:           "mesh-worker-2",
		PoolID:         "default",
		Status:         "ready",
		CredentialHash: HashNodeSecret(cred1),
	}
	if err := s.SaveWorkerNode(ctx, dupNode); err == nil {
		t.Fatal("expected unique index violation for duplicate credential_hash")
	}

	// Heartbeat SaveWorkerNode with empty CredentialHash must preserve existing hash
	heartbeatNode := *node
	heartbeatNode.CredentialHash = ""
	heartbeatNode.RunningVMs = 4
	heartbeatNode.RevokedAt = nil
	if err := s.SaveWorkerNode(ctx, &heartbeatNode); err != nil {
		t.Fatalf("heartbeat SaveWorkerNode: %v", err)
	}
	afterHB, err := s.GetWorkerNode(ctx, node.ID)
	if err != nil {
		t.Fatalf("GetWorkerNode after heartbeat: %v", err)
	}
	if afterHB.RunningVMs != 4 {
		t.Fatalf("expected running_vms=4, got %d", afterHB.RunningVMs)
	}
	if afterHB.CredentialHash != HashNodeSecret(cred1) {
		t.Fatalf("heartbeat SaveWorkerNode cleared credential_hash: got %q", afterHB.CredentialHash)
	}
	if _, err := s.VerifyNodeCredential(ctx, cred1); err != nil {
		t.Fatalf("credential should still verify after heartbeat: %v", err)
	}

	// Rotate credential via SetWorkerCredentialHash
	if err := s.SetWorkerCredentialHash(ctx, node.ID, HashNodeSecret(cred2)); err != nil {
		t.Fatalf("SetWorkerCredentialHash: %v", err)
	}
	if err := s.SetWorkerCredentialHash(ctx, "nod_missing", HashNodeSecret("x")); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows for missing node, got %v", err)
	}
	if _, err := s.VerifyNodeCredential(ctx, cred1); !errors.Is(err, ErrInvalidCredential) {
		t.Fatalf("old credential should fail after rotation, got %v", err)
	}
	if _, err := s.VerifyNodeCredential(ctx, cred2); err != nil {
		t.Fatalf("new credential should verify after rotation: %v", err)
	}

	// Directly marked revoked with credential still present returns ErrNodeRevoked
	revokedTime := time.Now().UTC().Truncate(time.Second)
	revokedUpdate := *afterHB
	revokedUpdate.CredentialHash = ""
	revokedUpdate.RevokedAt = &revokedTime
	if err := s.SaveWorkerNode(ctx, &revokedUpdate); err != nil {
		t.Fatalf("SaveWorkerNode set revoked_at: %v", err)
	}
	if _, err := s.VerifyNodeCredential(ctx, cred2); !errors.Is(err, ErrNodeRevoked) {
		t.Fatalf("expected ErrNodeRevoked when revoked_at is set, got %v", err)
	}

	// Subsequent heartbeat with nil RevokedAt must preserve revoked_at
	hbAfterRevoke := *afterHB
	hbAfterRevoke.CredentialHash = ""
	hbAfterRevoke.RevokedAt = nil
	if err := s.SaveWorkerNode(ctx, &hbAfterRevoke); err != nil {
		t.Fatalf("SaveWorkerNode after revoke: %v", err)
	}
	stillRevoked, err := s.GetWorkerNode(ctx, node.ID)
	if err != nil {
		t.Fatalf("GetWorkerNode stillRevoked: %v", err)
	}
	if stillRevoked.RevokedAt == nil {
		t.Fatal("heartbeat SaveWorkerNode cleared revoked_at")
	}

	// RevokeWorkerNode clears credential_hash and marks status='revoked'
	if err := s.RevokeWorkerNode(ctx, "nod_missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected sql.ErrNoRows revoking missing node, got %v", err)
	}
	if err := s.RevokeWorkerNode(ctx, node.ID); err != nil {
		t.Fatalf("RevokeWorkerNode: %v", err)
	}
	revoked, err := s.GetWorkerNode(ctx, node.ID)
	if err != nil {
		t.Fatalf("GetWorkerNode revoked: %v", err)
	}
	if revoked.RevokedAt == nil || revoked.CredentialHash != "" || revoked.Status != "revoked" {
		t.Fatalf("unexpected revoked node state: %+v", revoked)
	}
	if _, err := s.VerifyNodeCredential(ctx, cred2); !errors.Is(err, ErrInvalidCredential) {
		t.Fatalf("expected ErrInvalidCredential after RevokeWorkerNode clears hash, got %v", err)
	}

	// Defaults when inserting with empty RuntimesJSON / FeaturesJSON / zero ProtocolVersion
	defaultNode := &WorkerNode{
		ID:     "nod_defaults",
		Name:   "defaults-worker",
		PoolID: "default",
		Status: "ready",
	}
	if err := s.SaveWorkerNode(ctx, defaultNode); err != nil {
		t.Fatalf("SaveWorkerNode defaults: %v", err)
	}
	gotDef, err := s.GetWorkerNode(ctx, "nod_defaults")
	if err != nil {
		t.Fatalf("GetWorkerNode defaults: %v", err)
	}
	if gotDef.RuntimesJSON != "{}" || gotDef.FeaturesJSON != "[]" || gotDef.ProtocolVersion != 1 {
		t.Fatalf("unexpected worker node defaults: %+v", gotDef)
	}
}
