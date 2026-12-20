package db

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

var (
	ErrInviteNotFound    = errors.New("node invite not found")
	ErrInviteExpired     = errors.New("node invite expired")
	ErrInviteRevoked     = errors.New("node invite revoked")
	ErrInviteExhausted   = errors.New("node invite exhausted")
	ErrNodeRevoked       = errors.New("worker node revoked")
	ErrInvalidCredential = errors.New("invalid worker node credential")
)

const nodeInviteSelectColumns = `id, token_hash, token_prefix, name, pool_id, labels_json, runtimes_json, auto_provision, reusable, max_uses, use_count, created_by, expires_at, revoked_at, created_at`

// HashNodeSecret returns the lowercase SHA-256 hex digest of strings.TrimSpace(raw).
func HashNodeSecret(raw string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(raw)))
	return hex.EncodeToString(sum[:])
}

func scanNodeInvite(scanner interface{ Scan(dest ...any) error }) (*NodeInvite, error) {
	inv := new(NodeInvite)
	var autoProvInt, reusableInt int
	var rawExpires, rawRevoked, rawCreated any
	if err := scanner.Scan(
		&inv.ID, &inv.TokenHash, &inv.TokenPrefix, &inv.Name, &inv.PoolID,
		&inv.LabelsJSON, &inv.RuntimesJSON, &autoProvInt, &reusableInt, &inv.MaxUses,
		&inv.UseCount, &inv.CreatedBy, &rawExpires, &rawRevoked, &rawCreated,
	); err != nil {
		return nil, err
	}
	inv.AutoProvision = autoProvInt != 0
	inv.Reusable = reusableInt != 0
	inv.ExpiresAt = parseDBTime(rawExpires)
	if rawRevoked != nil {
		if t := parseDBTime(rawRevoked); !t.IsZero() {
			inv.RevokedAt = &t
		}
	}
	inv.CreatedAt = parseDBTime(rawCreated)
	return inv, nil
}

// CreateNodeInvite persists a new node enrollment invite.
func (s *Store) CreateNodeInvite(ctx context.Context, inv *NodeInvite) error {
	if inv == nil {
		return fmt.Errorf("node invite cannot be nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if strings.TrimSpace(inv.ID) == "" {
		cleanU := strings.ReplaceAll(uuid.New().String(), "-", "")
		inv.ID = fmt.Sprintf("inv_%s", cleanU[:16])
	}
	if strings.TrimSpace(inv.PoolID) == "" {
		inv.PoolID = "default"
	}
	if strings.TrimSpace(inv.LabelsJSON) == "" {
		inv.LabelsJSON = "{}"
	}
	if strings.TrimSpace(inv.RuntimesJSON) == "" {
		inv.RuntimesJSON = `["auto"]`
	}
	if !inv.Reusable && inv.MaxUses <= 0 {
		inv.MaxUses = 1
	}
	if inv.Reusable && inv.MaxUses < 0 {
		inv.MaxUses = 0
	}
	if inv.CreatedAt.IsZero() {
		inv.CreatedAt = time.Now().UTC()
	} else {
		inv.CreatedAt = inv.CreatedAt.UTC()
	}
	inv.ExpiresAt = inv.ExpiresAt.UTC()

	_, err := s.writer().ExecContext(ctx, `
		INSERT INTO node_invites (
			id, token_hash, token_prefix, name, pool_id, labels_json, runtimes_json,
			auto_provision, reusable, max_uses, use_count, created_by, expires_at, revoked_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		inv.ID, inv.TokenHash, inv.TokenPrefix, inv.Name, inv.PoolID,
		inv.LabelsJSON, inv.RuntimesJSON, boolInt(inv.AutoProvision), boolInt(inv.Reusable), inv.MaxUses,
		inv.UseCount, inv.CreatedBy, inv.ExpiresAt, inv.RevokedAt, inv.CreatedAt,
	)
	return err
}

// ListNodeInvites returns all node invites ordered by creation time descending.
func (s *Store) ListNodeInvites(ctx context.Context) ([]*NodeInvite, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.reader().QueryContext(ctx, `SELECT `+nodeInviteSelectColumns+` FROM node_invites ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []*NodeInvite{}
	for rows.Next() {
		inv, err := scanNodeInvite(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

// GetNodeInvite retrieves a node invite by ID.
func (s *Store) GetNodeInvite(ctx context.Context, id string) (*NodeInvite, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	row := s.reader().QueryRowContext(ctx, `SELECT `+nodeInviteSelectColumns+` FROM node_invites WHERE id = ?`, id)
	inv, err := scanNodeInvite(row)
	if err == sql.ErrNoRows {
		return nil, ErrInviteNotFound
	}
	if err != nil {
		return nil, err
	}
	return inv, nil
}

// RevokeNodeInvite marks an invite as revoked.
func (s *Store) RevokeNodeInvite(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	res, err := s.writer().ExecContext(ctx, `UPDATE node_invites SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?`, now, id)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrInviteNotFound
	}
	return nil
}

// ConsumeNodeInviteByToken validates and consumes a raw invite token atomically
// inside a transaction. Single-use invites are revoked upon consumption.
func (s *Store) ConsumeNodeInviteByToken(ctx context.Context, rawToken string) (*NodeInvite, error) {
	if strings.TrimSpace(rawToken) == "" {
		return nil, ErrInviteNotFound
	}
	hash := HashNodeSecret(rawToken)

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.writer().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx, `SELECT `+nodeInviteSelectColumns+` FROM node_invites WHERE token_hash = ?`, hash)
	inv, err := scanNodeInvite(row)
	if err == sql.ErrNoRows {
		return nil, ErrInviteNotFound
	}
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(inv.TokenHash), []byte(hash)) != 1 {
		return nil, ErrInviteNotFound
	}
	if inv.RevokedAt != nil {
		return nil, ErrInviteRevoked
	}
	now := time.Now().UTC()
	if now.After(inv.ExpiresAt) {
		return nil, ErrInviteExpired
	}
	if (!inv.Reusable && inv.UseCount >= 1) || (inv.MaxUses > 0 && inv.UseCount >= inv.MaxUses) {
		return nil, ErrInviteExhausted
	}

	var res sql.Result
	if !inv.Reusable {
		res, err = tx.ExecContext(ctx, `
			UPDATE node_invites
			SET use_count = use_count + 1, revoked_at = ?
			WHERE id = ? AND revoked_at IS NULL AND use_count = ?
		`, now, inv.ID, inv.UseCount)
	} else {
		res, err = tx.ExecContext(ctx, `
			UPDATE node_invites
			SET use_count = use_count + 1
			WHERE id = ? AND revoked_at IS NULL AND use_count = ?
		`, inv.ID, inv.UseCount)
	}
	if err != nil {
		return nil, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if affected == 0 {
		return nil, ErrInviteExhausted
	}

	inv.UseCount++
	if !inv.Reusable {
		inv.RevokedAt = &now
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return inv, nil
}

// SetWorkerCredentialHash updates the stored credential hash for a worker node.
func (s *Store) SetWorkerCredentialHash(ctx context.Context, nodeID, credHash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	res, err := s.writer().ExecContext(ctx, `
		UPDATE worker_nodes
		SET credential_hash = ?, updated_at = ?
		WHERE id = ? OR name = ?
	`, strings.TrimSpace(credHash), time.Now().UTC(), nodeID, nodeID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// VerifyNodeCredential verifies a raw per-node credential against worker_nodes.credential_hash.
func (s *Store) VerifyNodeCredential(ctx context.Context, rawCredential string) (*WorkerNode, error) {
	if strings.TrimSpace(rawCredential) == "" {
		return nil, ErrInvalidCredential
	}
	hash := HashNodeSecret(rawCredential)

	s.mu.RLock()
	defer s.mu.RUnlock()

	row := s.reader().QueryRowContext(ctx, `SELECT `+workerNodeSelectColumns+` FROM worker_nodes WHERE credential_hash = ? LIMIT 1`, hash)
	n, err := scanWorkerNode(row)
	if err == sql.ErrNoRows {
		return nil, ErrInvalidCredential
	}
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(n.CredentialHash), []byte(hash)) != 1 {
		return nil, ErrInvalidCredential
	}
	if n.RevokedAt != nil || strings.EqualFold(n.Status, "revoked") {
		return nil, ErrNodeRevoked
	}
	return n, nil
}

// RevokeWorkerNode revokes a worker node, clearing its credential hash and marking status as revoked.
func (s *Store) RevokeWorkerNode(ctx context.Context, nodeID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	res, err := s.writer().ExecContext(ctx, `
		UPDATE worker_nodes
		SET revoked_at = ?, credential_hash = '', status = 'revoked', updated_at = ?
		WHERE id = ? OR name = ?
	`, now, now, nodeID, nodeID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return sql.ErrNoRows
	}
	return nil
}
