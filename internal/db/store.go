package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Rashid2G/compute/internal/master/pki"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func parseDBTime(v any) time.Time {
	switch t := v.(type) {
	case time.Time:
		return t
	case *time.Time:
		if t != nil {
			return *t
		}
	case int64:
		return time.Unix(t, 0).UTC()
	case float64:
		return time.Unix(int64(t), 0).UTC()
	case string:
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02 15:04:05.999999999", "2006-01-02T15:04:05"} {
			if pt, err := time.Parse(layout, t); err == nil {
				return pt.UTC()
			}
		}
	case []byte:
		return parseDBTime(string(t))
	}
	return time.Time{}
}

type execContext interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Store handles persistence of VM metadata
type Store struct {
	db          *sql.DB      // writerDB
	readerDB    *sql.DB      // readerDB
	unified     *store.Store // unified store
	ownsUnified bool
	dbPath      string
	masterKey   *pki.MasterKey
	mu          sync.RWMutex
}

func (s *Store) reader() *sql.DB {
	if s.readerDB != nil {
		return s.readerDB
	}
	return s.db
}

func (s *Store) writer() *sql.DB {
	return s.db
}

// UnifiedStore returns the underlying unified store, if any.
func (s *Store) UnifiedStore() *store.Store {
	return s.unified
}

// DB returns the writer *sql.DB handle.
func (s *Store) DB() *sql.DB {
	return s.db
}

// ReaderDB returns the reader *sql.DB handle.
func (s *Store) ReaderDB() *sql.DB {
	return s.reader()
}

// NewStoreFromUnified creates a Store backed by an existing unified *store.Store.
func NewStoreFromUnified(unifiedStore *store.Store, masterKeyDir string) (*Store, error) {
	if unifiedStore == nil {
		return nil, fmt.Errorf("unified store cannot be nil")
	}

	var mk *pki.MasterKey
	var err error
	if masterKeyDir != "" {
		masterKeyPath := filepath.Join(masterKeyDir, "master.key")
		mk, err = pki.LoadOrCreateMasterKey(masterKeyPath)
		if err != nil {
			mk, _ = resolveMasterKey(unifiedStore.Path())
		}
	} else {
		mk, err = resolveMasterKey(unifiedStore.Path())
	}
	if err != nil && mk == nil {
		return nil, fmt.Errorf("failed to resolve master key: %w", err)
	}

	s := &Store{
		db:          unifiedStore.Writer(),
		readerDB:    unifiedStore.Reader(),
		unified:     unifiedStore,
		ownsUnified: false,
		dbPath:      unifiedStore.Path(),
		masterKey:   mk,
	}

	if err := s.migrateSecretsAndTokens(context.Background()); err != nil {
		return nil, fmt.Errorf("failed to migrate secrets and tokens: %w", err)
	}

	return s, nil
}

// NewStore opens or creates the SQLite database at dbPath backed by a unified *store.Store.
func NewStore(dbPath string) (*Store, error) {
	unifiedStore, err := store.Open(dbPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open unified store: %w", err)
	}

	masterDir := filepath.Dir(dbPath)
	if isMemoryDB(dbPath) {
		masterDir = ""
	}
	s, err := NewStoreFromUnified(unifiedStore, masterDir)
	if err != nil {
		_ = unifiedStore.Close()
		return nil, err
	}
	s.ownsUnified = true
	return s, nil
}

// Close closes the database handle.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ownsUnified && s.unified != nil {
		return s.unified.Close()
	}
	if s.db != nil && s.unified == nil {
		return s.db.Close()
	}
	return nil
}

// WithTx executes fn inside an immediate writer transaction.
func (s *Store) WithTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if s.unified != nil {
		return s.unified.WithTx(ctx, fn)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// SaveWorkerPool persists a pool.
func (s *Store) SaveWorkerPool(ctx context.Context, p *WorkerPool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	if p.ID == "" {
		p.ID = uuid.NewString()
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	p.UpdatedAt = now
	_, e := s.db.ExecContext(ctx, `INSERT INTO worker_pools (id,name,labels_json,policy_json,created_at,updated_at) VALUES(?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET name=excluded.name,labels_json=excluded.labels_json,policy_json=excluded.policy_json,updated_at=excluded.updated_at`, p.ID, p.Name, p.LabelsJSON, p.PolicyJSON, p.CreatedAt, p.UpdatedAt)
	return e
}

// EnsureDefaultWorkerPool guarantees a single canonical "default" pool row
// exists and consolidates legacy migration seed "pool_default" (and any
// duplicate "default"-named rows) into it without violating foreign keys.
func (s *Store) EnsureDefaultWorkerPool(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT id, labels_json, policy_json, created_at
		FROM worker_pools
		WHERE id IN ('default', 'pool_default') OR LOWER(TRIM(name)) = 'default'
	`)
	if err != nil {
		return err
	}

	labelsJSON := `{"tier":"kvm-baremetal","region":"local"}`
	policyJSON := `{}`
	now := time.Now().UTC()
	var createdAt time.Time
	hasCanonicalLabels := false
	hasCanonicalPolicy := false
	dupSet := map[string]struct{}{
		"pool_default": {},
	}

	for rows.Next() {
		var id, labels, policy string
		var rawCreated any
		if scanErr := rows.Scan(&id, &labels, &policy, &rawCreated); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		parsedCreated := parseDBTime(rawCreated)
		if id == "default" {
			if strings.TrimSpace(labels) != "" {
				labelsJSON = labels
				hasCanonicalLabels = true
			}
			if strings.TrimSpace(policy) != "" {
				policyJSON = policy
				hasCanonicalPolicy = true
			}
			if !parsedCreated.IsZero() {
				createdAt = parsedCreated
			}
			continue
		}
		dupSet[id] = struct{}{}
		if !hasCanonicalLabels && strings.TrimSpace(labels) != "" && strings.TrimSpace(labels) != "{}" {
			labelsJSON = labels
		}
		if !hasCanonicalPolicy && strings.TrimSpace(policy) != "" && strings.TrimSpace(policy) != "{}" {
			policyJSON = policy
		}
		if createdAt.IsZero() && !parsedCreated.IsZero() {
			createdAt = parsedCreated
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		_ = rows.Close()
		return rowsErr
	}
	_ = rows.Close()

	if createdAt.IsZero() {
		createdAt = now
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO worker_pools (id, name, labels_json, policy_json, created_at, updated_at)
		VALUES ('default', 'default', ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = 'default',
			labels_json = excluded.labels_json,
			policy_json = excluded.policy_json,
			updated_at = excluded.updated_at
	`, labelsJSON, policyJSON, createdAt, now); err != nil {
		return err
	}

	repointQueries := []string{
		`UPDATE nodes SET pool_id = 'default' WHERE pool_id = ?`,
		`UPDATE worker_nodes SET pool_id = 'default' WHERE pool_id = ?`,
		`UPDATE vms SET pool_id = 'default' WHERE pool_id = ?`,
		`UPDATE vms SET pending_migration_pool_id = 'default' WHERE pending_migration_pool_id = ?`,
		`UPDATE worker_tokens SET pool_id = 'default' WHERE pool_id = ?`,
		`UPDATE jobs SET pool_id = 'default' WHERE pool_id = ?`,
	}
	for dupID := range dupSet {
		if dupID == "" || dupID == "default" {
			continue
		}
		for _, q := range repointQueries {
			if _, err := tx.ExecContext(ctx, q, dupID); err != nil {
				msg := strings.ToLower(err.Error())
				if strings.Contains(msg, "no such table") || strings.Contains(msg, "no such column") {
					continue
				}
				return err
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM worker_pools
		WHERE id != 'default' AND (id = 'pool_default' OR LOWER(TRIM(name)) = 'default')
	`); err != nil {
		return err
	}

	return tx.Commit()
}
func (s *Store) ListWorkerPools(ctx context.Context) ([]*WorkerPool, error) {
	rows, e := s.reader().QueryContext(ctx, `SELECT id,name,labels_json,policy_json,created_at,updated_at FROM worker_pools ORDER BY name`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []*WorkerPool{}
	for rows.Next() {
		p := new(WorkerPool)
		var rawCreated, rawUpdated any
		if e = rows.Scan(&p.ID, &p.Name, &p.LabelsJSON, &p.PolicyJSON, &rawCreated, &rawUpdated); e != nil {
			return nil, e
		}
		p.CreatedAt = parseDBTime(rawCreated)
		p.UpdatedAt = parseDBTime(rawUpdated)
		out = append(out, p)
	}
	return out, rows.Err()
}
func (s *Store) SaveWorkerToken(ctx context.Context, t *WorkerToken) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	tokenToStore := HashToken(t.Token)
	_, e := s.db.ExecContext(ctx, `INSERT INTO worker_tokens(token,name,pool_id,labels_json,expires_at,used_at,created_at) VALUES(?,?,?,?,?,?,?) ON CONFLICT(token) DO UPDATE SET name=excluded.name,pool_id=excluded.pool_id,labels_json=excluded.labels_json,expires_at=excluded.expires_at,used_at=excluded.used_at`, tokenToStore, t.Name, t.PoolID, t.LabelsJSON, t.ExpiresAt, t.UsedAt, t.CreatedAt)
	return e
}
func (s *Store) ConsumeWorkerToken(ctx context.Context, token string) (*WorkerToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	hashed := HashToken(token)
	t := new(WorkerToken)
	e = tx.QueryRowContext(ctx, `SELECT token,name,pool_id,labels_json,expires_at,used_at,created_at FROM worker_tokens WHERE token=? OR token=?`, hashed, token).Scan(&t.Token, &t.Name, &t.PoolID, &t.LabelsJSON, &t.ExpiresAt, &t.UsedAt, &t.CreatedAt)
	if e != nil {
		return nil, e
	}
	if !CompareTokenConstantTime(t.Token, token) {
		return nil, fmt.Errorf("token invalid or expired")
	}
	if t.UsedAt != nil || time.Now().After(t.ExpiresAt) {
		return nil, fmt.Errorf("token invalid or expired")
	}
	now := time.Now().UTC()
	if _, e = tx.ExecContext(ctx, `UPDATE worker_tokens SET used_at=? WHERE token=? AND used_at IS NULL`, now, t.Token); e != nil {
		return nil, e
	}
	return t, tx.Commit()
}

// ConsumeWorkerTokenAtomic atomically marks a worker token as consumed if it is valid, unconsumed, and not expired.
func (s *Store) ConsumeWorkerTokenAtomic(ctx context.Context, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	hashed := HashToken(token)
	res, err := s.db.ExecContext(ctx, `UPDATE worker_tokens SET used_at = CURRENT_TIMESTAMP WHERE (token = ? OR token = ?) AND used_at IS NULL AND (expires_at > CURRENT_TIMESTAMP OR datetime(expires_at) > datetime('now'))`, hashed, token)
	if err != nil {
		return err
	}
	rowsAffected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return fmt.Errorf("worker token already consumed or expired")
	}
	return nil
}

// legacyUnboundTokenName is the placeholder name written by older token
// creation paths when the caller did not choose a name. It is treated as
// unbound so those tokens can still bind to their first worker.
const legacyUnboundTokenName = "worker-token"

// AuthorizeWorkerToken validates a worker enrollment token and allows a
// worker with the same name to reconnect with it. The first connection marks
// the token as used and binds it to the connecting worker name; subsequent
// connections are accepted only when the X-Worker-Name header matches that
// bound name. This keeps single-use enrollment while making worker restarts
// reconnect-safe, including after the enrollment token's expiry (expiry gates
// enrollment, not an already enrolled worker's identity).
func (s *Store) AuthorizeWorkerToken(ctx context.Context, token, workerName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	hashed := HashToken(token)
	t := new(WorkerToken)
	err = tx.QueryRowContext(ctx, `SELECT token,name,pool_id,labels_json,expires_at,used_at,created_at FROM worker_tokens WHERE token=? OR token=?`, hashed, token).
		Scan(&t.Token, &t.Name, &t.PoolID, &t.LabelsJSON, &t.ExpiresAt, &t.UsedAt, &t.CreatedAt)
	if err != nil {
		return fmt.Errorf("invalid worker token")
	}
	if !CompareTokenConstantTime(t.Token, token) {
		return fmt.Errorf("invalid worker token")
	}
	boundName := strings.TrimSpace(t.Name)
	if boundName == legacyUnboundTokenName || boundName == "worker-enroll" || boundName == "cluster-enroll" {
		boundName = ""
	}
	workerName = strings.TrimSpace(workerName)

	if t.UsedAt != nil {
		// Reconnect: allow only the worker this token was bound to. An
		// unbound token (created without --name, or by an older release)
		// binds to the first worker that reconnects so restarts keep
		// working without inventing a new identity.
		if boundName == "" {
			if workerName == "" {
				return fmt.Errorf("worker token already consumed; worker name required to reconnect")
			}
			if _, err := tx.ExecContext(ctx, `UPDATE worker_tokens SET name=? WHERE token=?`, workerName, t.Token); err != nil {
				return err
			}
			return tx.Commit()
		}
		if workerName == "" || !strings.EqualFold(boundName, workerName) {
			return fmt.Errorf("worker token already consumed by another worker")
		}
		return nil
	}
	if time.Now().After(t.ExpiresAt) {
		return fmt.Errorf("worker token expired")
	}
	bindName := boundName
	if workerName != "" {
		bindName = workerName
	}
	now := time.Now().UTC()
	res, err := tx.ExecContext(ctx, `UPDATE worker_tokens SET used_at=?, name=? WHERE token=? AND used_at IS NULL`, now, bindName, t.Token)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return fmt.Errorf("worker token already consumed by another worker")
	}
	return tx.Commit()
}

// GetWorkerToken retrieves an enrollment token by token value.
func (s *Store) GetWorkerToken(ctx context.Context, token string) (*WorkerToken, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	hashed := HashToken(token)
	t := new(WorkerToken)
	err := s.reader().QueryRowContext(ctx, `SELECT token,name,pool_id,labels_json,expires_at,used_at,created_at FROM worker_tokens WHERE token=? OR token=?`, hashed, token).
		Scan(&t.Token, &t.Name, &t.PoolID, &t.LabelsJSON, &t.ExpiresAt, &t.UsedAt, &t.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !CompareTokenConstantTime(t.Token, token) {
		return nil, nil
	}
	return t, nil
}

// ListWorkerTokens returns all enrollment tokens.
func (s *Store) ListWorkerTokens(ctx context.Context) ([]*WorkerToken, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, e := s.reader().QueryContext(ctx, `SELECT token,name,pool_id,labels_json,expires_at,used_at,created_at FROM worker_tokens ORDER BY created_at DESC`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []*WorkerToken{}
	for rows.Next() {
		t := new(WorkerToken)
		if e = rows.Scan(&t.Token, &t.Name, &t.PoolID, &t.LabelsJSON, &t.ExpiresAt, &t.UsedAt, &t.CreatedAt); e != nil {
			return nil, e
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
func (s *Store) DeleteWorkerToken(ctx context.Context, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	hashed := HashToken(token)
	_, e := s.db.ExecContext(ctx, `DELETE FROM worker_tokens WHERE token=? OR token=?`, hashed, token)
	return e
}
func (s *Store) SaveJob(ctx context.Context, j *Job) error {
	now := time.Now().UTC()
	if j.ID == "" {
		j.ID = uuid.NewString()
	}
	if j.CreatedAt.IsZero() {
		j.CreatedAt = now
	}
	if j.QueuedAt.IsZero() {
		j.QueuedAt = now
	}
	if j.Source == "" {
		j.Source = "cli"
	}
	j.UpdatedAt = now
	_, e := s.db.ExecContext(ctx, `INSERT INTO jobs (
		id,owner_id,pool_id,type,state,priority,spec_json,result_json,
		repo_id,repo_url,repo_name,branch,commit_sha,source,vm_id,worker_id,
		environment_json,base_image,template_id,env_setup_duration_ms,execution_duration_ms,failure_phase,
		queued_at,started_at,finished_at,deadline_at,created_at,updated_at
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET
		state=excluded.state,
		result_json=excluded.result_json,
		repo_id=excluded.repo_id,
		repo_url=excluded.repo_url,
		repo_name=excluded.repo_name,
		branch=excluded.branch,
		commit_sha=excluded.commit_sha,
		source=excluded.source,
		vm_id=excluded.vm_id,
		worker_id=excluded.worker_id,
		environment_json=excluded.environment_json,
		base_image=excluded.base_image,
		template_id=excluded.template_id,
		env_setup_duration_ms=excluded.env_setup_duration_ms,
		execution_duration_ms=excluded.execution_duration_ms,
		failure_phase=excluded.failure_phase,
		started_at=excluded.started_at,
		finished_at=excluded.finished_at,
		updated_at=excluded.updated_at`,
		j.ID, j.OwnerID, j.PoolID, j.Type, j.State, j.Priority, j.SpecJSON, j.ResultJSON,
		j.RepoID, j.RepoURL, j.RepoName, j.Branch, j.CommitSHA, j.Source, j.VMID, j.WorkerID,
		j.EnvironmentJSON, j.BaseImage, j.TemplateID, j.EnvSetupDurationMs, j.ExecutionDurationMs, j.FailurePhase,
		j.QueuedAt, j.StartedAt, j.FinishedAt, j.DeadlineAt, j.CreatedAt, j.UpdatedAt)
	return e
}
func (s *Store) ListQueuedJobs(ctx context.Context) ([]*Job, error) {
	rows, e := s.reader().QueryContext(ctx, `SELECT id,owner_id,pool_id,type,state,priority,spec_json,result_json,repo_id,repo_url,repo_name,branch,commit_sha,source,vm_id,worker_id,environment_json,base_image,template_id,env_setup_duration_ms,execution_duration_ms,failure_phase,queued_at,started_at,finished_at,deadline_at,created_at,updated_at FROM jobs WHERE state='queued' ORDER BY priority DESC,queued_at`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []*Job{}
	for rows.Next() {
		j := new(Job)
		if e = rows.Scan(&j.ID, &j.OwnerID, &j.PoolID, &j.Type, &j.State, &j.Priority, &j.SpecJSON, &j.ResultJSON, &j.RepoID, &j.RepoURL, &j.RepoName, &j.Branch, &j.CommitSHA, &j.Source, &j.VMID, &j.WorkerID, &j.EnvironmentJSON, &j.BaseImage, &j.TemplateID, &j.EnvSetupDurationMs, &j.ExecutionDurationMs, &j.FailurePhase, &j.QueuedAt, &j.StartedAt, &j.FinishedAt, &j.DeadlineAt, &j.CreatedAt, &j.UpdatedAt); e != nil {
			return nil, e
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// CreateVMWithQuotaCheck atomically checks quota limits and persists a new VM in a single writer transaction.
func (s *Store) CreateVMWithQuotaCheck(ctx context.Context, vm *VM, limits QuotaLimits) error {
	return s.WithTx(ctx, func(tx *sql.Tx) error {
		ownerID := vm.OwnerID
		if ownerID == "" {
			ownerID = "default"
		}
		if ownerID != "" && (limits.Instances > 0 || limits.VCPUs > 0 || limits.MemoryMB > 0 || limits.DiskGB > 0) {
			var currentInstances, currentVCPUs, currentMem, currentDiskMB int
			err := tx.QueryRowContext(ctx, `
				SELECT
					COUNT(*),
					COALESCE(SUM(vcpus), 0),
					COALESCE(SUM(memory_mb), 0),
					COALESCE(SUM(disk_mb), 0)
				FROM vms
				WHERE owner_id = ?
			`, ownerID).Scan(&currentInstances, &currentVCPUs, &currentMem, &currentDiskMB)
			if err != nil {
				return fmt.Errorf("failed to check tenant VM usage: %w", err)
			}

			var currentVolDiskMB int
			_ = tx.QueryRowContext(ctx, `
				SELECT COALESCE(SUM(size_gb * 1024), 0)
				FROM volumes
				WHERE owner_id = ? AND id NOT LIKE 'vol_root_%'
			`, ownerID).Scan(&currentVolDiskMB)
			totalDiskMB := currentDiskMB + currentVolDiskMB

			if limits.Instances > 0 && currentInstances+1 > limits.Instances {
				return &ErrQuotaExceeded{
					Resource:  "instance",
					Limit:     int64(limits.Instances),
					Current:   int64(currentInstances),
					Requested: 1,
					Message:   fmt.Sprintf("quota exceeded: instance limit is %d (currently %d)", limits.Instances, currentInstances),
				}
			}
			if limits.VCPUs > 0 && currentVCPUs+vm.VCPUs > limits.VCPUs {
				return &ErrQuotaExceeded{
					Resource:  "vcpu",
					Limit:     int64(limits.VCPUs),
					Current:   int64(currentVCPUs),
					Requested: int64(vm.VCPUs),
					Message:   fmt.Sprintf("quota exceeded: vcpu limit is %d (currently %d, requested %d)", limits.VCPUs, currentVCPUs, vm.VCPUs),
				}
			}
			if limits.MemoryMB > 0 && currentMem+vm.MemoryMB > limits.MemoryMB {
				return &ErrQuotaExceeded{
					Resource:  "memory",
					Limit:     int64(limits.MemoryMB),
					Current:   int64(currentMem),
					Requested: int64(vm.MemoryMB),
					Message:   fmt.Sprintf("quota exceeded: memory limit is %d MB (currently %d MB, requested %d MB)", limits.MemoryMB, currentMem, vm.MemoryMB),
				}
			}
			if limits.DiskGB > 0 && totalDiskMB+vm.DiskMB > limits.DiskGB*1024 {
				return &ErrQuotaExceeded{
					Resource:  "disk",
					Limit:     int64(limits.DiskGB),
					Current:   int64(totalDiskMB),
					Requested: int64(vm.DiskMB),
					Message:   fmt.Sprintf("quota exceeded: disk limit is %d GB (currently %d MB, requested %d MB)", limits.DiskGB, totalDiskMB, vm.DiskMB),
				}
			}
		}

		return s.saveVMWithExecutor(ctx, tx, vm)
	})
}

// SaveVM inserts or updates a VM record
func (s *Store) SaveVM(ctx context.Context, vm *VM) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveVMWithExecutor(ctx, s.writer(), vm)
}

func (s *Store) saveVMWithExecutor(ctx context.Context, exec execContext, vm *VM) error {
	now := time.Now().UTC()
	if vm.CreatedAt.IsZero() {
		vm.CreatedAt = now
	}
	vm.UpdatedAt = now

	if vm.InternalID == "" {
		if vm.ID != "" && strings.HasPrefix(vm.ID, "ins_") {
			vm.InternalID = vm.ID
		} else {
			uid := uuid.New().String()
			cleanU := strings.ReplaceAll(uid, "-", "")
			vm.InternalID = fmt.Sprintf("ins_%s", cleanU[:16])
		}
	}
	if vm.ID == "" {
		if vm.Name != "" {
			vm.ID = vm.Name
		} else {
			vm.ID = vm.InternalID
		}
	}
	if vm.Name == "" {
		vm.Name = vm.ID
	}
	if vm.OwnerID == "" {
		vm.OwnerID = "default"
	}

	pubEnabledInt := 0
	if vm.PublicIPEnabled {
		pubEnabledInt = 1
	}
	netIsolation, ok := NormalizeNetworkIsolation(vm.NetworkIsolation)
	if !ok {
		netIsolation = NetworkIsolationIsolated
	}
	vm.NetworkIsolation = netIsolation

	if vm.Runtime == "" {
		vm.Runtime = "firecracker"
	}
	if vm.RuntimeConfigJSON == "" {
		vm.RuntimeConfigJSON = "{}"
	}

	updateQuery := `
	UPDATE vms SET
		id = ?, name = ?, status = ?, desired_running = ?, vcpus = ?, memory_mb = ?, disk_mb = ?,
		ip_address = ?, public_ip = ?, public_ip_enabled = ?, network_isolation = ?,
		mac_address = ?, tap_device = ?, tailscale_enabled = ?, tailnet_ip = ?, tailnet_dns = ?, tailscale_device_id = ?,
		rootfs_path = ?,
		kernel_path = ?, disk_path = ?, snapshot_path = ?, mem_file_path = ?,
		ssh_key_path = ?, ssh_key_name = ?, ssh_public_key = ?, ssh_password_enabled = ?, pid = ?, socket_path = ?, protected = ?, description = ?, startup_script = ?,
		pool_id = ?, worker_id = ?, last_activity_at = ?, auto_hibernated = ?, hibernate_reason = ?,
		pending_migration_worker_id = ?, pending_migration_pool_id = ?, pending_migration_requested_at = ?,
		runtime = ?, runtime_config_json = ?, network_id = ?, project_key = ?, env_hash = ?,
		owner_id = ?, updated_at = ?
	WHERE internal_id = ? OR (owner_id = ? AND (id = ? OR name = ?));
	`
	res, err := exec.ExecContext(ctx, updateQuery,
		vm.ID, vm.Name, string(vm.Status), boolInt(vm.DesiredRunning), vm.VCPUs, vm.MemoryMB, vm.DiskMB,
		vm.IPAddress, vm.PublicIP, pubEnabledInt, netIsolation,
		vm.MACAddress, vm.TAPDevice, boolInt(vm.TailscaleEnabled), vm.TailnetIP, vm.TailnetDNS, vm.TailscaleDeviceID,
		vm.RootfsPath,
		vm.KernelPath, vm.DiskPath, vm.SnapshotPath, vm.MemFilePath,
		vm.SSHKeyPath, vm.SSHKeyName, vm.SSHPublicKey, boolInt(vm.SSHPasswordEnabled), vm.PID, vm.SocketPath, boolInt(vm.Protected), vm.Description, vm.StartupScript,
		vm.PoolID, vm.WorkerID, vm.LastActivityAt, boolInt(vm.AutoHibernated), vm.HibernateReason,
		vm.PendingMigrationWorkerID, vm.PendingMigrationPoolID, vm.PendingMigrationRequestedAt,
		vm.Runtime, vm.RuntimeConfigJSON, vm.NetworkID, vm.ProjectKey, vm.EnvHash,
		vm.OwnerID, vm.UpdatedAt,
		vm.InternalID, vm.OwnerID, vm.ID, vm.Name,
	)
	if err != nil {
		return err
	}
	rowsAffected, _ := res.RowsAffected()
	if rowsAffected > 0 {
		return nil
	}

	insertQuery := `
	INSERT INTO vms (
		id, internal_id, owner_id, name, status, desired_running, vcpus, memory_mb, disk_mb,
		ip_address, public_ip, public_ip_enabled, network_isolation, mac_address, tap_device,
		tailscale_enabled, tailnet_ip, tailnet_dns, tailscale_device_id,
		rootfs_path, kernel_path,
		disk_path, snapshot_path, mem_file_path, ssh_key_path, ssh_key_name, ssh_public_key, ssh_password_enabled,
		pid, socket_path, protected, description, startup_script, pool_id, worker_id, last_activity_at, auto_hibernated, hibernate_reason,
		pending_migration_worker_id, pending_migration_pool_id, pending_migration_requested_at,
		runtime, runtime_config_json, network_id, project_key, env_hash, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`
	_, err = exec.ExecContext(ctx, insertQuery,
		vm.ID, vm.InternalID, vm.OwnerID, vm.Name, string(vm.Status), boolInt(vm.DesiredRunning), vm.VCPUs, vm.MemoryMB, vm.DiskMB,
		vm.IPAddress, vm.PublicIP, pubEnabledInt, netIsolation, vm.MACAddress, vm.TAPDevice,
		boolInt(vm.TailscaleEnabled), vm.TailnetIP, vm.TailnetDNS, vm.TailscaleDeviceID,
		vm.RootfsPath,
		vm.KernelPath, vm.DiskPath, vm.SnapshotPath, vm.MemFilePath,
		vm.SSHKeyPath, vm.SSHKeyName, vm.SSHPublicKey, boolInt(vm.SSHPasswordEnabled), vm.PID, vm.SocketPath, boolInt(vm.Protected), vm.Description, vm.StartupScript,
		vm.PoolID, vm.WorkerID, vm.LastActivityAt, boolInt(vm.AutoHibernated), vm.HibernateReason,
		vm.PendingMigrationWorkerID, vm.PendingMigrationPoolID, vm.PendingMigrationRequestedAt,
		vm.Runtime, vm.RuntimeConfigJSON, vm.NetworkID, vm.ProjectKey, vm.EnvHash, vm.CreatedAt, vm.UpdatedAt,
	)
	return err
}

// TouchVMActivity updates last_activity_at for an active VM.
func (s *Store) TouchVMActivity(ctx context.Context, idOrInternalID string) error {
	if strings.TrimSpace(idOrInternalID) == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `UPDATE vms SET last_activity_at = ?, updated_at = ? WHERE internal_id = ? OR id = ? OR name = ?`, now, now, idOrInternalID, idOrInternalID, idOrInternalID)
	return err
}

const vmSelectColumns = `id, internal_id, owner_id, name, status, desired_running, vcpus, memory_mb, disk_mb, ip_address, public_ip, public_ip_enabled, network_isolation, mac_address, tap_device, tailscale_enabled, tailnet_ip, tailnet_dns, tailscale_device_id,
	       rootfs_path, kernel_path, disk_path, snapshot_path, mem_file_path, ssh_key_path, ssh_key_name, ssh_public_key, ssh_password_enabled,
	       pid, socket_path, protected, description, startup_script, pool_id, worker_id, last_activity_at, auto_hibernated, hibernate_reason,
	       pending_migration_worker_id, pending_migration_pool_id, pending_migration_requested_at,
	       runtime, runtime_config_json, network_id, project_key, env_hash, created_at, updated_at`

func scanVM(scanner interface{ Scan(dest ...any) error }) (*VM, error) {
	vm := &VM{}
	var status string
	var pubEnabledInt int
	var desiredRunning int
	var protectedInt int
	var tsEnabledInt int
	var sshPasswordEnabledInt int
	var autoHibernatedInt int
	err := scanner.Scan(
		&vm.ID, &vm.InternalID, &vm.OwnerID, &vm.Name, &status, &desiredRunning, &vm.VCPUs, &vm.MemoryMB, &vm.DiskMB,
		&vm.IPAddress, &vm.PublicIP, &pubEnabledInt, &vm.NetworkIsolation, &vm.MACAddress, &vm.TAPDevice,
		&tsEnabledInt, &vm.TailnetIP, &vm.TailnetDNS, &vm.TailscaleDeviceID, &vm.RootfsPath,
		&vm.KernelPath, &vm.DiskPath, &vm.SnapshotPath, &vm.MemFilePath,
		&vm.SSHKeyPath, &vm.SSHKeyName, &vm.SSHPublicKey, &sshPasswordEnabledInt, &vm.PID, &vm.SocketPath, &protectedInt, &vm.Description, &vm.StartupScript,
		&vm.PoolID, &vm.WorkerID, &vm.LastActivityAt, &autoHibernatedInt, &vm.HibernateReason,
		&vm.PendingMigrationWorkerID, &vm.PendingMigrationPoolID, &vm.PendingMigrationRequestedAt,
		&vm.Runtime, &vm.RuntimeConfigJSON, &vm.NetworkID, &vm.ProjectKey, &vm.EnvHash, &vm.CreatedAt, &vm.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	vm.Status = VMStatus(status)
	vm.DesiredRunning = desiredRunning != 0
	vm.PublicIPEnabled = pubEnabledInt != 0
	if norm, ok := NormalizeNetworkIsolation(vm.NetworkIsolation); ok {
		vm.NetworkIsolation = norm
	} else {
		vm.NetworkIsolation = NetworkIsolationIsolated
	}
	vm.Protected = protectedInt != 0
	vm.TailscaleEnabled = tsEnabledInt != 0
	vm.SSHPasswordEnabled = sshPasswordEnabledInt != 0
	vm.AutoHibernated = autoHibernatedInt != 0
	if vm.Runtime == "" {
		vm.Runtime = "firecracker"
	}
	if vm.RuntimeConfigJSON == "" {
		vm.RuntimeConfigJSON = "{}"
	}
	if vm.PublicIPEnabled && vm.PublicIP == "" && vm.IPAddress != "" {
		vm.PublicIP = vm.IPAddress
	}
	return vm, nil
}

// GetVM retrieves a single VM by internal ID, external ID, or Name
func (s *Store) GetVM(ctx context.Context, idOrName string) (*VM, error) {
	return s.GetVMByOwner(ctx, "", idOrName)
}

// GetVMByOwner retrieves a single VM for a specific owner by internal ID, external ID, Name, IPAddress, or PublicIP
func (s *Store) GetVMByOwner(ctx context.Context, ownerID, idOrName string) (*VM, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
	SELECT ` + vmSelectColumns + `
	FROM vms
	WHERE (internal_id = ? OR id = ? OR name = ? OR ip_address = ? OR public_ip = ?)
	  AND (? = '' OR owner_id = ? OR owner_id = '')
	ORDER BY CASE
		WHEN internal_id = ? THEN 1
		WHEN id = ? THEN 2
		WHEN name = ? THEN 3
		WHEN public_ip = ? AND status = 'running' THEN 4
		WHEN ip_address = ? AND status = 'running' THEN 5
		WHEN public_ip = ? THEN 6
		WHEN ip_address = ? THEN 7
		ELSE 8
	END, updated_at DESC
	LIMIT 1;
	`

	row := s.reader().QueryRowContext(ctx, query, idOrName, idOrName, idOrName, idOrName, idOrName, ownerID, ownerID, idOrName, idOrName, idOrName, idOrName, idOrName, idOrName, idOrName)
	vm, err := scanVM(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return vm, nil
}

// ListVMs returns all stored VMs
func (s *Store) ListVMs(ctx context.Context) ([]*VM, error) {
	return s.ListVMsByOwner(ctx, "")
}

// ListVMsByOwner returns all stored VMs for a given owner
func (s *Store) ListVMsByOwner(ctx context.Context, ownerID string) ([]*VM, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
	SELECT ` + vmSelectColumns + `
	FROM vms
	WHERE (? = '' OR owner_id = ?)
	ORDER BY created_at DESC;
	`

	rows, err := s.reader().QueryContext(ctx, query, ownerID, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var vms []*VM
	for rows.Next() {
		vm, err := scanVM(rows)
		if err != nil {
			return nil, err
		}
		vms = append(vms, vm)
	}
	return vms, rows.Err()
}

// ListVMsByWorker returns all stored VMs assigned to workerID using the worker_id index.
func (s *Store) ListVMsByWorker(ctx context.Context, workerID string) ([]*VM, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
	SELECT ` + vmSelectColumns + `
	FROM vms
	WHERE worker_id = ?
	ORDER BY created_at DESC;
	`

	rows, err := s.reader().QueryContext(ctx, query, workerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var vms []*VM
	for rows.Next() {
		vm, err := scanVM(rows)
		if err != nil {
			return nil, err
		}
		vms = append(vms, vm)
	}
	return vms, rows.Err()
}

// ListActiveVMsWithWorker returns VMs assigned to a remote worker that are in an
// active/non-terminal execution state (booting, running*, paused). This avoids
// scanning stopped/created/failed VMs during periodic dangling-VM sweeps.
func (s *Store) ListActiveVMsWithWorker(ctx context.Context) ([]*VM, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
	SELECT ` + vmSelectColumns + `
	FROM vms
	WHERE worker_id != ''
	  AND worker_id != 'nod_host_local'
	  AND status IN (?, ?, ?, ?, ?)
	ORDER BY worker_id, updated_at ASC;
	`

	rows, err := s.reader().QueryContext(
		ctx,
		query,
		string(StatusBooting),
		string(StatusRunningStartupScript),
		string(StatusRunningBuildScript),
		string(StatusRunning),
		string(StatusPaused),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var vms []*VM
	for rows.Next() {
		vm, err := scanVM(rows)
		if err != nil {
			return nil, err
		}
		vms = append(vms, vm)
	}
	return vms, rows.Err()
}

// DeleteVM removes a VM record by internal ID, external ID, or Name
func (s *Store) DeleteVM(ctx context.Context, idOrName string) error {
	return s.DeleteVMByOwner(ctx, "", idOrName)
}

// DeleteVMByOwner removes a VM record for a specific owner by internal ID, external ID, or Name.
// If the VM has deletion protection enabled, it is never removable.
func (s *Store) DeleteVMByOwner(ctx context.Context, ownerID, idOrName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	var name string
	var protected int
	checkQuery := `SELECT name, protected FROM vms WHERE (internal_id = ? OR id = ? OR name = ?) AND (? = '' OR owner_id = ?) LIMIT 1;`
	if err := s.reader().QueryRowContext(ctx, checkQuery, idOrName, idOrName, idOrName, ownerID, ownerID).Scan(&name, &protected); err == nil && protected != 0 {
		displayName := name
		if displayName == "" {
			displayName = idOrName
		}
		return fmt.Errorf("item %s is protected against deletion", displayName)
	}

	query := `DELETE FROM vms WHERE (internal_id = ? OR id = ? OR name = ?) AND (? = '' OR owner_id = ?);`
	_, err := s.db.ExecContext(ctx, query, idOrName, idOrName, idOrName, ownerID, ownerID)
	return err
}

// DeleteVMByInternalID removes exactly one VM row by its globally unique internal ID.
// If the VM has deletion protection enabled, it is never removable.
func (s *Store) DeleteVMByInternalID(ctx context.Context, internalID string) error {
	if strings.TrimSpace(internalID) == "" {
		return fmt.Errorf("internal vm id is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var name string
	var protected int
	checkQuery := `SELECT name, protected FROM vms WHERE internal_id = ? LIMIT 1;`
	if err := s.reader().QueryRowContext(ctx, checkQuery, internalID).Scan(&name, &protected); err == nil && protected != 0 {
		displayName := name
		if displayName == "" {
			displayName = internalID
		}
		return fmt.Errorf("item %s is protected against deletion", displayName)
	}

	_, err := s.db.ExecContext(ctx, `DELETE FROM vms WHERE internal_id = ?;`, internalID)
	return err
}

// GetAllocatedIPs returns a set of all currently assigned IPs
func (s *Store) GetAllocatedIPs(ctx context.Context) (map[string]bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.reader().QueryContext(ctx, "SELECT ip_address FROM vms WHERE ip_address != ''")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	allocated := make(map[string]bool)
	for rows.Next() {
		var ip string
		if err := rows.Scan(&ip); err == nil && ip != "" {
			allocated[ip] = true
		}
	}
	return allocated, rows.Err()
}

// GetNetworkAllocations returns structured allocation information for all VMs with an IP
func (s *Store) GetNetworkAllocations(ctx context.Context) ([]*NetworkAllocation, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
	SELECT id, name, owner_id, status, ip_address, public_ip, public_ip_enabled, network_isolation, mac_address, tap_device, updated_at
	FROM vms WHERE ip_address != '' ORDER BY ip_address ASC;
	`
	rows, err := s.reader().QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var allocs []*NetworkAllocation
	for rows.Next() {
		var a NetworkAllocation
		var status string
		var pubEnabledInt int
		if err := rows.Scan(&a.VMID, &a.VMName, &a.OwnerID, &status, &a.IPAddress, &a.PublicIP, &pubEnabledInt, &a.NetworkIsolation, &a.MACAddress, &a.TAPDevice, &a.UpdatedAt); err == nil {
			a.Status = VMStatus(status)
			a.PublicIPEnabled = pubEnabledInt != 0
			if norm, ok := NormalizeNetworkIsolation(a.NetworkIsolation); ok {
				a.NetworkIsolation = norm
			} else {
				a.NetworkIsolation = NetworkIsolationIsolated
			}
			if a.PublicIPEnabled && a.PublicIP == "" && a.IPAddress != "" {
				a.PublicIP = a.IPAddress
			}
			allocs = append(allocs, &a)
		}
	}
	return allocs, rows.Err()
}

// GetNetworkAllocation returns structured allocation information for a specific VM by TAP device, ID, or name
func (s *Store) GetNetworkAllocation(ctx context.Context, tapOrID string) (*NetworkAllocation, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
	SELECT id, name, owner_id, status, ip_address, public_ip, public_ip_enabled, network_isolation, mac_address, tap_device, updated_at
	FROM vms WHERE tap_device = ? OR id = ? OR name = ? LIMIT 1;
	`
	row := s.reader().QueryRowContext(ctx, query, tapOrID, tapOrID, tapOrID)
	var a NetworkAllocation
	var status string
	var pubEnabledInt int
	err := row.Scan(&a.VMID, &a.VMName, &a.OwnerID, &status, &a.IPAddress, &a.PublicIP, &pubEnabledInt, &a.NetworkIsolation, &a.MACAddress, &a.TAPDevice, &a.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a.Status = VMStatus(status)
	a.PublicIPEnabled = pubEnabledInt != 0
	if norm, ok := NormalizeNetworkIsolation(a.NetworkIsolation); ok {
		a.NetworkIsolation = norm
	} else {
		a.NetworkIsolation = NetworkIsolationIsolated
	}
	if a.PublicIPEnabled && a.PublicIP == "" && a.IPAddress != "" {
		a.PublicIP = a.IPAddress
	}
	return &a, nil
}

// SaveImage inserts or updates a CustomImage record
func (s *Store) SaveImage(ctx context.Context, img *CustomImage) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	if img.CreatedAt.IsZero() {
		img.CreatedAt = now
	}
	img.UpdatedAt = now

	if img.InternalID == "" {
		cleanU := strings.ReplaceAll(uuid.New().String(), "-", "")
		img.InternalID = fmt.Sprintf("img_%s", cleanU[:16])
	}
	if img.ID == "" {
		if img.Name != "" {
			img.ID = img.Name
		} else {
			img.ID = img.InternalID
		}
	}
	if img.Name == "" {
		img.Name = img.ID
	}
	if img.OwnerID == "" {
		img.OwnerID = "default"
	}
	if img.Runtime == "" {
		img.Runtime = "firecracker"
	}
	if img.Format == "" {
		img.Format = "ext4"
	}

	pkgsJSON, err := json.Marshal(img.Packages)
	if err != nil {
		pkgsJSON = []byte("[]")
	}

	updateQuery := `
	UPDATE images SET
		id = ?, name = ?, description = ?, base_image = ?, packages = ?,
		rootfs_path = ?, kernel_path = ?, size_mb = ?, status = ?,
		error_message = ?, owner_id = ?, runtime = ?, source_uri = ?, format = ?, updated_at = ?
	WHERE internal_id = ? OR (owner_id = ? AND (id = ? OR name = ?));
	`
	res, err := s.db.ExecContext(ctx, updateQuery,
		img.ID, img.Name, img.Description, img.BaseImage, string(pkgsJSON),
		img.RootfsPath, img.KernelPath, img.SizeMB, string(img.Status),
		img.ErrorMessage, img.OwnerID, img.Runtime, img.SourceURI, img.Format, img.UpdatedAt,
		img.InternalID, img.OwnerID, img.ID, img.Name,
	)
	if err != nil {
		return err
	}
	rowsAffected, _ := res.RowsAffected()
	if rowsAffected > 0 {
		return nil
	}

	insertQuery := `
	INSERT INTO images (
		id, internal_id, owner_id, name, description, base_image, packages,
		rootfs_path, kernel_path, size_mb, status, error_message, runtime, source_uri, format, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`
	_, err = s.db.ExecContext(ctx, insertQuery,
		img.ID, img.InternalID, img.OwnerID, img.Name, img.Description, img.BaseImage, string(pkgsJSON),
		img.RootfsPath, img.KernelPath, img.SizeMB, string(img.Status),
		img.ErrorMessage, img.Runtime, img.SourceURI, img.Format, img.CreatedAt, img.UpdatedAt,
	)
	return err
}

// GetImage retrieves a custom image by internal ID, external ID, or Name
func (s *Store) GetImage(ctx context.Context, idOrName string) (*CustomImage, error) {
	return s.GetImageByOwner(ctx, "", idOrName)
}

// GetImageByOwner retrieves a custom image scoped to an owner. Duplicate image
// names are allowed across tenants, so owner-scoped lookups are required.
func (s *Store) GetImageByOwner(ctx context.Context, ownerID, idOrName string) (*CustomImage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
	SELECT id, internal_id, owner_id, name, description, base_image, packages, rootfs_path, kernel_path,
	       size_mb, status, error_message, runtime, source_uri, format, created_at, updated_at
	FROM images
	WHERE (internal_id = ? OR id = ? OR name = ?)
	  AND (? = '' OR owner_id = ? OR owner_id = '')
	ORDER BY CASE WHEN internal_id = ? THEN 1 WHEN id = ? THEN 2 ELSE 3 END
	LIMIT 1;
	`

	row := s.reader().QueryRowContext(ctx, query, idOrName, idOrName, idOrName, ownerID, ownerID, idOrName, idOrName)
	img := &CustomImage{}
	var pkgsStr, statusStr string
	err := row.Scan(
		&img.ID, &img.InternalID, &img.OwnerID, &img.Name, &img.Description, &img.BaseImage, &pkgsStr,
		&img.RootfsPath, &img.KernelPath, &img.SizeMB, &statusStr,
		&img.ErrorMessage, &img.Runtime, &img.SourceURI, &img.Format, &img.CreatedAt, &img.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	img.Status = ImageStatus(statusStr)
	if img.Runtime == "" {
		img.Runtime = "firecracker"
	}
	if img.Format == "" {
		img.Format = "ext4"
	}
	_ = json.Unmarshal([]byte(pkgsStr), &img.Packages)
	if img.Packages == nil {
		img.Packages = []string{}
	}
	return img, nil
}

// ListImages returns all custom images
func (s *Store) ListImages(ctx context.Context) ([]*CustomImage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
	SELECT id, internal_id, owner_id, name, description, base_image, packages, rootfs_path, kernel_path,
	       size_mb, status, error_message, runtime, source_uri, format, created_at, updated_at
	FROM images ORDER BY created_at DESC;
	`

	rows, err := s.reader().QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var images []*CustomImage
	for rows.Next() {
		img := &CustomImage{}
		var pkgsStr, statusStr string
		err := rows.Scan(
			&img.ID, &img.InternalID, &img.OwnerID, &img.Name, &img.Description, &img.BaseImage, &pkgsStr,
			&img.RootfsPath, &img.KernelPath, &img.SizeMB, &statusStr,
			&img.ErrorMessage, &img.Runtime, &img.SourceURI, &img.Format, &img.CreatedAt, &img.UpdatedAt,
		)
		if err != nil {
			return nil, err
		}
		img.Status = ImageStatus(statusStr)
		if img.Runtime == "" {
			img.Runtime = "firecracker"
		}
		if img.Format == "" {
			img.Format = "ext4"
		}
		_ = json.Unmarshal([]byte(pkgsStr), &img.Packages)
		if img.Packages == nil {
			img.Packages = []string{}
		}
		images = append(images, img)
	}
	return images, rows.Err()
}

// DeleteImage removes an image record by internal ID, external ID, or Name
func (s *Store) DeleteImage(ctx context.Context, idOrName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.db.ExecContext(ctx, "DELETE FROM images WHERE internal_id = ? OR id = ? OR name = ?", idOrName, idOrName, idOrName)
	return err
}

// SaveTemplate inserts or updates a Template record
func (s *Store) SaveTemplate(ctx context.Context, tpl *Template) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	if tpl.CreatedAt.IsZero() {
		tpl.CreatedAt = now
	}
	tpl.UpdatedAt = now

	if tpl.InternalID == "" {
		cleanU := strings.ReplaceAll(uuid.New().String(), "-", "")
		tpl.InternalID = fmt.Sprintf("tpl_%s", cleanU[:16])
	}
	if tpl.ID == "" {
		if tpl.Name != "" {
			tpl.ID = tpl.Name
		} else {
			tpl.ID = tpl.InternalID
		}
	}
	if tpl.Name == "" {
		tpl.Name = tpl.ID
	}
	if tpl.OwnerID == "" {
		tpl.OwnerID = "default"
	}

	updateQuery := `
	UPDATE templates SET
		id = ?, name = ?, description = ?, source_vm_id = ?, disk_path = ?,
		kernel_path = ?, vcpus = ?, memory_mb = ?, disk_mb = ?, owner_id = ?, updated_at = ?
	WHERE internal_id = ? OR (owner_id = ? AND (id = ? OR name = ?));
	`
	res, err := s.db.ExecContext(ctx, updateQuery,
		tpl.ID, tpl.Name, tpl.Description, tpl.SourceVMID, tpl.DiskPath,
		tpl.KernelPath, tpl.VCPUs, tpl.MemoryMB, tpl.DiskMB, tpl.OwnerID, tpl.UpdatedAt,
		tpl.InternalID, tpl.OwnerID, tpl.ID, tpl.Name,
	)
	if err != nil {
		return err
	}
	rowsAffected, _ := res.RowsAffected()
	if rowsAffected > 0 {
		return nil
	}

	insertQuery := `
	INSERT INTO templates (
		id, internal_id, owner_id, name, description, source_vm_id, disk_path, kernel_path,
		vcpus, memory_mb, disk_mb, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);
	`
	_, err = s.db.ExecContext(ctx, insertQuery,
		tpl.ID, tpl.InternalID, tpl.OwnerID, tpl.Name, tpl.Description, tpl.SourceVMID, tpl.DiskPath, tpl.KernelPath,
		tpl.VCPUs, tpl.MemoryMB, tpl.DiskMB, tpl.CreatedAt, tpl.UpdatedAt,
	)
	return err
}

// GetTemplate retrieves a template by internal ID, external ID, or Name
func (s *Store) GetTemplate(ctx context.Context, idOrName string) (*Template, error) {
	return s.GetTemplateByOwner(ctx, "", idOrName)
}

// GetTemplateByOwner retrieves a template scoped to an owner. Duplicate
// template names are allowed across tenants.
func (s *Store) GetTemplateByOwner(ctx context.Context, ownerID, idOrName string) (*Template, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
	SELECT id, internal_id, owner_id, name, description, source_vm_id, disk_path, kernel_path,
	       vcpus, memory_mb, disk_mb, created_at, updated_at
	FROM templates
	WHERE (internal_id = ? OR id = ? OR name = ?)
	  AND (? = '' OR owner_id = ? OR owner_id = '')
	ORDER BY CASE WHEN internal_id = ? THEN 1 WHEN id = ? THEN 2 ELSE 3 END
	LIMIT 1;
	`

	row := s.reader().QueryRowContext(ctx, query, idOrName, idOrName, idOrName, ownerID, ownerID, idOrName, idOrName)
	tpl := &Template{}
	err := row.Scan(
		&tpl.ID, &tpl.InternalID, &tpl.OwnerID, &tpl.Name, &tpl.Description, &tpl.SourceVMID, &tpl.DiskPath,
		&tpl.KernelPath, &tpl.VCPUs, &tpl.MemoryMB, &tpl.DiskMB, &tpl.CreatedAt, &tpl.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return tpl, nil
}

// ListTemplates returns all templates
func (s *Store) ListTemplates(ctx context.Context) ([]*Template, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
	SELECT id, internal_id, owner_id, name, description, source_vm_id, disk_path, kernel_path,
	       vcpus, memory_mb, disk_mb, created_at, updated_at
	FROM templates ORDER BY created_at DESC;
	`

	rows, err := s.reader().QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var templates []*Template
	for rows.Next() {
		tpl := &Template{}
		err := rows.Scan(
			&tpl.ID, &tpl.InternalID, &tpl.OwnerID, &tpl.Name, &tpl.Description, &tpl.SourceVMID, &tpl.DiskPath,
			&tpl.KernelPath, &tpl.VCPUs, &tpl.MemoryMB, &tpl.DiskMB, &tpl.CreatedAt, &tpl.UpdatedAt,
		)
		if err != nil {
			return nil, err
		}
		templates = append(templates, tpl)
	}
	return templates, rows.Err()
}

// DeleteTemplate removes a template record by internal ID, external ID, or Name
func (s *Store) DeleteTemplate(ctx context.Context, idOrName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.db.ExecContext(ctx, "DELETE FROM templates WHERE internal_id = ? OR id = ? OR name = ?", idOrName, idOrName, idOrName)
	return err
}

// SaveSSHKey saves or updates an SSH public key
func (s *Store) SaveSSHKey(ctx context.Context, key *SSHKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if key.OwnerID == "" {
		key.OwnerID = "default"
	}
	if key.CreatedAt.IsZero() {
		key.CreatedAt = time.Now().UTC()
	}

	query := `
	INSERT INTO ssh_keys (id, owner_id, name, public_key, fingerprint, all_sandboxes, is_default, created_at)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(id) DO UPDATE SET
		name = excluded.name,
		public_key = excluded.public_key,
		fingerprint = excluded.fingerprint,
		all_sandboxes = excluded.all_sandboxes,
		is_default = excluded.is_default;
	`
	_, err := s.db.ExecContext(ctx, query,
		key.ID, key.OwnerID, key.Name, key.PublicKey, key.Fingerprint, boolInt(key.AllSandboxes), boolInt(key.IsDefault), key.CreatedAt,
	)
	return err
}

// ListSSHKeys returns all stored SSH public keys for an owner
func (s *Store) ListSSHKeys(ctx context.Context, ownerID string) ([]*SSHKey, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
	SELECT id, owner_id, name, public_key, fingerprint, all_sandboxes, is_default, created_at
	FROM ssh_keys
	WHERE (? = "" OR owner_id = ?)
	ORDER BY created_at DESC;
	`
	rows, err := s.reader().QueryContext(ctx, query, ownerID, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var keys []*SSHKey
	for rows.Next() {
		k := &SSHKey{}
		var allSandboxes, isDefault int
		if err := rows.Scan(&k.ID, &k.OwnerID, &k.Name, &k.PublicKey, &k.Fingerprint, &allSandboxes, &isDefault, &k.CreatedAt); err != nil {
			return nil, err
		}
		k.AllSandboxes = allSandboxes != 0
		k.IsDefault = isDefault != 0
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// GetSSHKey retrieves an SSH key by ID or Name
func (s *Store) GetSSHKey(ctx context.Context, idOrName string) (*SSHKey, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
	SELECT id, owner_id, name, public_key, fingerprint, all_sandboxes, is_default, created_at
	FROM ssh_keys
	WHERE id = ? OR name = ?
	ORDER BY CASE WHEN id = ? THEN 1 ELSE 2 END
	LIMIT 1;
	`
	row := s.reader().QueryRowContext(ctx, query, idOrName, idOrName, idOrName)
	k := &SSHKey{}
	var allSandboxes, isDefault int
	err := row.Scan(&k.ID, &k.OwnerID, &k.Name, &k.PublicKey, &k.Fingerprint, &allSandboxes, &isDefault, &k.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	k.AllSandboxes = allSandboxes != 0
	k.IsDefault = isDefault != 0
	return k, nil
}

// GetSSHKeyByOwner retrieves an SSH key belonging to ownerID by ID or name. An
// empty ownerID keeps the global (administrator or legacy) lookup. Owner
// scoping prevents duplicate key names across tenants from colliding.
func (s *Store) GetSSHKeyByOwner(ctx context.Context, ownerID, idOrName string) (*SSHKey, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
	SELECT id, owner_id, name, public_key, fingerprint, all_sandboxes, is_default, created_at
	FROM ssh_keys
	WHERE (id = ? OR name = ?) AND (? = '' OR owner_id = ?)
	ORDER BY CASE WHEN id = ? THEN 1 ELSE 2 END, created_at DESC
	LIMIT 1;
	`
	row := s.reader().QueryRowContext(ctx, query, idOrName, idOrName, ownerID, ownerID, idOrName)
	k := &SSHKey{}
	var allSandboxes, isDefault int
	err := row.Scan(&k.ID, &k.OwnerID, &k.Name, &k.PublicKey, &k.Fingerprint, &allSandboxes, &isDefault, &k.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	k.AllSandboxes = allSandboxes != 0
	k.IsDefault = isDefault != 0
	return k, nil
}

// GetDefaultSSHKey returns the key flagged as ownerID's default, or nil when
// the owner has not chosen one. The default key is embedded into every new
// sandbox the owner creates unless the request picks another key explicitly.
func (s *Store) GetDefaultSSHKey(ctx context.Context, ownerID string) (*SSHKey, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	query := `
	SELECT id, owner_id, name, public_key, fingerprint, all_sandboxes, is_default, created_at
	FROM ssh_keys
	WHERE owner_id = ? AND is_default = 1
	ORDER BY created_at DESC
	LIMIT 1;
	`
	row := s.reader().QueryRowContext(ctx, query, ownerID)
	k := &SSHKey{}
	var allSandboxes, isDefault int
	err := row.Scan(&k.ID, &k.OwnerID, &k.Name, &k.PublicKey, &k.Fingerprint, &allSandboxes, &isDefault, &k.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	k.AllSandboxes = allSandboxes != 0
	k.IsDefault = isDefault != 0
	return k, nil
}

// SetDefaultSSHKey flags keyID as ownerID's single default key, clearing the
// flag from every other key the owner holds. The key must belong to ownerID.
func (s *Store) SetDefaultSSHKey(ctx context.Context, ownerID, keyID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, "UPDATE ssh_keys SET is_default = 0 WHERE owner_id = ?", ownerID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, "UPDATE ssh_keys SET is_default = 1 WHERE id = ? AND owner_id = ?", keyID, ownerID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("ssh key %s not found for owner %s", keyID, ownerID)
	}
	return tx.Commit()
}

// ClearDefaultSSHKey removes the default flag from keyID when it is ownerID's
// default key. Other keys are left untouched.
func (s *Store) ClearDefaultSSHKey(ctx context.Context, ownerID, keyID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.db.ExecContext(ctx, "UPDATE ssh_keys SET is_default = 0 WHERE id = ? AND owner_id = ?", keyID, ownerID)
	return err
}

// DeleteSSHKey removes an SSH key by ID or Name
func (s *Store) DeleteSSHKey(ctx context.Context, idOrName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	query := `DELETE FROM ssh_keys WHERE id = ? OR name = ?;`
	_, err := s.db.ExecContext(ctx, query, idOrName, idOrName)
	return err
}

// GetWorkerPool retrieves a pool by ID or case-insensitive name.
func (s *Store) GetWorkerPool(ctx context.Context, id string) (*WorkerPool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p := new(WorkerPool)
	var rawCreated, rawUpdated any
	err := s.reader().QueryRowContext(ctx, `
		SELECT id, name, labels_json, policy_json, created_at, updated_at
		FROM worker_pools
		WHERE id = ? OR LOWER(TRIM(name)) = LOWER(TRIM(?))
		ORDER BY CASE WHEN id = ? THEN 0 ELSE 1 END
		LIMIT 1
	`, id, id, id).Scan(
		&p.ID, &p.Name, &p.LabelsJSON, &p.PolicyJSON, &rawCreated, &rawUpdated,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p.CreatedAt = parseDBTime(rawCreated)
	p.UpdatedAt = parseDBTime(rawUpdated)
	return p, nil
}

// DeleteWorkerPool deletes a worker pool by ID or name
func (s *Store) DeleteWorkerPool(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM worker_pools WHERE id = ? OR name = ?`, id, id)
	return err
}

const workerNodeSelectColumns = `id, name, pool_id, role, status, underlay_ip, arch, total_vcpus, total_mem_mb, total_disk_mb, allocated_vcpus, allocated_mem_mb, allocated_disk_mb, physical_vcpus, physical_mem_mb, physical_disk_mb, used_vcpus, used_mem_mb, used_disk_mb, running_vms, labels_json, capabilities_json, runtimes_json, desired_runtimes_json, auto_provision, protocol_version, features_json, credential_hash, wg_public_key, wg_endpoint, wg_mesh_ip, agent_version, fc_version, last_heartbeat, revoked_at, created_at, updated_at`

func scanWorkerNode(scanner interface{ Scan(dest ...any) error }) (*WorkerNode, error) {
	n := new(WorkerNode)
	var autoProvInt int
	var rawLastHeartbeat, rawRevokedAt, rawCreated, rawUpdated any
	if err := scanner.Scan(
		&n.ID, &n.Name, &n.PoolID, &n.Role, &n.Status, &n.UnderlayIP, &n.Arch,
		&n.TotalVCPUs, &n.TotalMemMB, &n.TotalDiskMB,
		&n.AllocatedVCPUs, &n.AllocatedMemMB, &n.AllocatedDiskMB,
		&n.PhysicalVCPUs, &n.PhysicalMemMB, &n.PhysicalDiskMB,
		&n.UsedVCPUs, &n.UsedMemMB, &n.UsedDiskMB, &n.RunningVMs,
		&n.LabelsJSON, &n.CapabilitiesJSON,
		&n.RuntimesJSON, &n.DesiredRuntimesJSON, &autoProvInt,
		&n.ProtocolVersion, &n.FeaturesJSON, &n.CredentialHash,
		&n.WGPublicKey, &n.WGEndpoint, &n.WGMeshIP,
		&n.AgentVersion, &n.FCVersion, &rawLastHeartbeat, &rawRevokedAt, &rawCreated, &rawUpdated,
	); err != nil {
		return nil, err
	}
	n.AutoProvision = autoProvInt != 0
	if strings.TrimSpace(n.RuntimesJSON) == "" {
		n.RuntimesJSON = "{}"
	}
	if strings.TrimSpace(n.DesiredRuntimesJSON) == "" {
		n.DesiredRuntimesJSON = "[]"
	}
	if strings.TrimSpace(n.FeaturesJSON) == "" {
		n.FeaturesJSON = "[]"
	}
	if n.ProtocolVersion <= 0 {
		n.ProtocolVersion = 1
	}
	if rawLastHeartbeat != nil {
		if t := parseDBTime(rawLastHeartbeat); !t.IsZero() {
			n.LastHeartbeat = &t
		}
	}
	if rawRevokedAt != nil {
		if t := parseDBTime(rawRevokedAt); !t.IsZero() {
			n.RevokedAt = &t
		}
	}
	n.CreatedAt = parseDBTime(rawCreated)
	n.UpdatedAt = parseDBTime(rawUpdated)
	return n, nil
}

// SaveWorkerNode inserts or updates a worker node
func (s *Store) SaveWorkerNode(ctx context.Context, n *WorkerNode) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	if n.CreatedAt.IsZero() {
		n.CreatedAt = now
	}
	n.UpdatedAt = now
	if strings.TrimSpace(n.RuntimesJSON) == "" {
		n.RuntimesJSON = "{}"
	}
	if strings.TrimSpace(n.FeaturesJSON) == "" {
		n.FeaturesJSON = "[]"
	}
	if n.ProtocolVersion <= 0 {
		n.ProtocolVersion = 1
	}
	desiredForInsert := strings.TrimSpace(n.DesiredRuntimesJSON)
	if desiredForInsert == "" {
		desiredForInsert = "[]"
	}
	desiredRaw := strings.TrimSpace(n.DesiredRuntimesJSON)
	query := `INSERT INTO worker_nodes (
		id, name, pool_id, role, status, underlay_ip, arch,
		total_vcpus, total_mem_mb, total_disk_mb,
		allocated_vcpus, allocated_mem_mb, allocated_disk_mb,
		physical_vcpus, physical_mem_mb, physical_disk_mb,
		used_vcpus, used_mem_mb, used_disk_mb, running_vms,
		labels_json, capabilities_json,
		runtimes_json, desired_runtimes_json, auto_provision, protocol_version, features_json, credential_hash,
		wg_public_key, wg_endpoint, wg_mesh_ip,
		agent_version, fc_version, last_heartbeat, revoked_at, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(id) DO UPDATE SET
		name = excluded.name,
		pool_id = excluded.pool_id,
		role = excluded.role,
		status = excluded.status,
		underlay_ip = excluded.underlay_ip,
		arch = excluded.arch,
		total_vcpus = excluded.total_vcpus,
		total_mem_mb = excluded.total_mem_mb,
		total_disk_mb = excluded.total_disk_mb,
		allocated_vcpus = excluded.allocated_vcpus,
		allocated_mem_mb = excluded.allocated_mem_mb,
		allocated_disk_mb = excluded.allocated_disk_mb,
		physical_vcpus = excluded.physical_vcpus,
		physical_mem_mb = excluded.physical_mem_mb,
		physical_disk_mb = excluded.physical_disk_mb,
		used_vcpus = excluded.used_vcpus,
		used_mem_mb = excluded.used_mem_mb,
		used_disk_mb = excluded.used_disk_mb,
		running_vms = excluded.running_vms,
		labels_json = excluded.labels_json,
		capabilities_json = excluded.capabilities_json,
		runtimes_json = excluded.runtimes_json,
		desired_runtimes_json = CASE WHEN ? != '' THEN ? ELSE worker_nodes.desired_runtimes_json END,
		auto_provision = CASE WHEN excluded.auto_provision != 0 THEN excluded.auto_provision ELSE worker_nodes.auto_provision END,
		protocol_version = excluded.protocol_version,
		features_json = excluded.features_json,
		credential_hash = CASE WHEN excluded.credential_hash != '' THEN excluded.credential_hash ELSE worker_nodes.credential_hash END,
		wg_public_key = excluded.wg_public_key,
		wg_endpoint = excluded.wg_endpoint,
		wg_mesh_ip = excluded.wg_mesh_ip,
		agent_version = excluded.agent_version,
		fc_version = excluded.fc_version,
		last_heartbeat = excluded.last_heartbeat,
		revoked_at = COALESCE(excluded.revoked_at, worker_nodes.revoked_at),
		updated_at = excluded.updated_at`
	_, err := s.db.ExecContext(ctx, query,
		n.ID, n.Name, n.PoolID, n.Role, n.Status, n.UnderlayIP, n.Arch,
		n.TotalVCPUs, n.TotalMemMB, n.TotalDiskMB,
		n.AllocatedVCPUs, n.AllocatedMemMB, n.AllocatedDiskMB,
		n.PhysicalVCPUs, n.PhysicalMemMB, n.PhysicalDiskMB,
		n.UsedVCPUs, n.UsedMemMB, n.UsedDiskMB, n.RunningVMs,
		n.LabelsJSON, n.CapabilitiesJSON,
		n.RuntimesJSON, desiredForInsert, boolInt(n.AutoProvision), n.ProtocolVersion, n.FeaturesJSON, n.CredentialHash,
		n.WGPublicKey, n.WGEndpoint, n.WGMeshIP,
		n.AgentVersion, n.FCVersion, n.LastHeartbeat, n.RevokedAt, n.CreatedAt, n.UpdatedAt,
		desiredRaw, desiredRaw,
	)
	return err
}

// UpdateWorkerNodeProfile updates the desired-state runtimes and auto_provision flag for a worker node.
func (s *Store) UpdateWorkerNodeProfile(ctx context.Context, id, desiredRuntimesJSON string, autoProvision bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(desiredRuntimesJSON) == "" {
		desiredRuntimesJSON = "[]"
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE worker_nodes SET desired_runtimes_json = ?, auto_provision = ?, updated_at = ? WHERE id = ? OR name = ?`,
		desiredRuntimesJSON, boolInt(autoProvision), time.Now().UTC(), id, id,
	)
	return err
}

// GetWorkerNode retrieves a worker node by ID
func (s *Store) GetWorkerNode(ctx context.Context, id string) (*WorkerNode, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	row := s.reader().QueryRowContext(ctx, `SELECT `+workerNodeSelectColumns+` FROM worker_nodes WHERE id = ? OR name = ? LIMIT 1`, id, id)
	n, err := scanWorkerNode(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return n, nil
}

// ListWorkerNodes returns all worker nodes
func (s *Store) ListWorkerNodes(ctx context.Context) ([]*WorkerNode, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.reader().QueryContext(ctx, `SELECT `+workerNodeSelectColumns+` FROM worker_nodes ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*WorkerNode
	for rows.Next() {
		n, err := scanWorkerNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// UpdateWorkerNodeStatus updates worker status
func (s *Store) UpdateWorkerNodeStatus(ctx context.Context, id, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `UPDATE worker_nodes SET status = ?, updated_at = ? WHERE id = ? OR name = ?`, status, time.Now().UTC(), id, id)
	return err
}

// DeleteWorkerNode removes a worker node
func (s *Store) DeleteWorkerNode(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM worker_nodes WHERE id = ? OR name = ?`, id, id)
	return err
}

// GetJob retrieves a job by ID
func (s *Store) GetJob(ctx context.Context, id string) (*Job, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	j := new(Job)
	err := s.reader().QueryRowContext(ctx, `SELECT id, owner_id, pool_id, type, state, priority, spec_json, result_json, repo_id, repo_url, repo_name, branch, commit_sha, source, vm_id, worker_id, environment_json, base_image, template_id, env_setup_duration_ms, execution_duration_ms, failure_phase, queued_at, started_at, finished_at, deadline_at, created_at, updated_at FROM jobs WHERE id = ?`, id).Scan(
		&j.ID, &j.OwnerID, &j.PoolID, &j.Type, &j.State, &j.Priority, &j.SpecJSON, &j.ResultJSON, &j.RepoID, &j.RepoURL, &j.RepoName, &j.Branch, &j.CommitSHA, &j.Source, &j.VMID, &j.WorkerID, &j.EnvironmentJSON, &j.BaseImage, &j.TemplateID, &j.EnvSetupDurationMs, &j.ExecutionDurationMs, &j.FailurePhase, &j.QueuedAt, &j.StartedAt, &j.FinishedAt, &j.DeadlineAt, &j.CreatedAt, &j.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return j, nil
}

// ListJobs retrieves jobs, optionally filtered by owner
func (s *Store) ListJobs(ctx context.Context, ownerID string) ([]*Job, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	const selectCols = `SELECT id, owner_id, pool_id, type, state, priority, spec_json, result_json, repo_id, repo_url, repo_name, branch, commit_sha, source, vm_id, worker_id, environment_json, base_image, template_id, env_setup_duration_ms, execution_duration_ms, failure_phase, queued_at, started_at, finished_at, deadline_at, created_at, updated_at FROM jobs`
	var (
		rows *sql.Rows
		err  error
	)
	if ownerID == "" {
		rows, err = s.reader().QueryContext(ctx, selectCols+` ORDER BY queued_at DESC`)
	} else {
		// A specific owner sees strictly their own jobs; the legacy "default"
		// owner is not shared with authenticated tenants.
		rows, err = s.reader().QueryContext(ctx, selectCols+` WHERE owner_id = ? ORDER BY queued_at DESC`, ownerID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		j := new(Job)
		if err := rows.Scan(&j.ID, &j.OwnerID, &j.PoolID, &j.Type, &j.State, &j.Priority, &j.SpecJSON, &j.ResultJSON, &j.RepoID, &j.RepoURL, &j.RepoName, &j.Branch, &j.CommitSHA, &j.Source, &j.VMID, &j.WorkerID, &j.EnvironmentJSON, &j.BaseImage, &j.TemplateID, &j.EnvSetupDurationMs, &j.ExecutionDurationMs, &j.FailurePhase, &j.QueuedAt, &j.StartedAt, &j.FinishedAt, &j.DeadlineAt, &j.CreatedAt, &j.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// UpdateJobExecution updates the ephemeral sandbox VM ID and worker ID assigned to a job.
func (s *Store) UpdateJobExecution(ctx context.Context, id, vmID, workerID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET vm_id = CASE WHEN ? != '' THEN ? ELSE vm_id END, worker_id = CASE WHEN ? != '' THEN ? ELSE worker_id END, updated_at = ? WHERE id = ?`,
		vmID, vmID, workerID, workerID, now, id)
	return err
}

// UpdateJobState updates state, result, and completion times
func (s *Store) UpdateJobState(ctx context.Context, id, state, resultJSON string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	if state == "running" {
		_, err := s.db.ExecContext(ctx, `UPDATE jobs SET state = ?, started_at = coalesce(started_at, ?), updated_at = ? WHERE id = ?`, state, now, now, id)
		return err
	}
	if state == "canceled" {
		_, err := s.db.ExecContext(ctx, `UPDATE jobs SET state = ?, result_json = ?, failure_phase = '', finished_at = coalesce(finished_at, ?), updated_at = ? WHERE id = ?`, state, resultJSON, now, now, id)
		return err
	}
	if state == "succeeded" || state == "failed" || state == "lost" {
		_, err := s.db.ExecContext(ctx, `UPDATE jobs SET state = ?, result_json = ?, finished_at = coalesce(finished_at, ?), updated_at = ? WHERE id = ?`, state, resultJSON, now, now, id)
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET state = ?, updated_at = ? WHERE id = ?`, state, now, id)
	return err
}

// UpdateJobMetrics records granular phase breakdown durations and failure phase.
func (s *Store) UpdateJobMetrics(ctx context.Context, id string, envSetupDurationMs, executionDurationMs int64, failurePhase string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET env_setup_duration_ms = ?, execution_duration_ms = ?, failure_phase = ?, updated_at = ? WHERE id = ?`,
		envSetupDurationMs, executionDurationMs, failurePhase, now, id)
	return err
}

// CreateJobPhase inserts a new job phase record.
func (s *Store) CreateJobPhase(ctx context.Context, phase *JobPhase) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if phase.ID == "" {
		phase.ID = "ph_" + uuid.NewString()[:8]
	}
	if phase.CreatedAt.IsZero() {
		phase.CreatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO job_phases (
		id, job_id, phase, step_index, status, exit_code, duration_ms, error, created_at, completed_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		phase.ID, phase.JobID, phase.Phase, phase.StepIndex, phase.Status, phase.ExitCode, phase.DurationMs, phase.Error, phase.CreatedAt, phase.CompletedAt)
	return err
}

// UpdateJobPhase updates status, exit code, duration, and error message of a phase.
func (s *Store) UpdateJobPhase(ctx context.Context, id, status string, exitCode int, durationMs int64, errMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `UPDATE job_phases SET status = ?, exit_code = ?, duration_ms = ?, error = ?, completed_at = ? WHERE id = ?`,
		status, exitCode, durationMs, errMsg, now, id)
	return err
}

// ListJobPhasesByJob retrieves all recorded phases for a specific job, ordered by step_index and created_at.
func (s *Store) ListJobPhasesByJob(ctx context.Context, jobID string) ([]*JobPhase, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.QueryContext(ctx, `SELECT id, job_id, phase, step_index, status, exit_code, duration_ms, error, created_at, completed_at FROM job_phases WHERE job_id = ? ORDER BY step_index ASC, created_at ASC`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*JobPhase
	for rows.Next() {
		p := new(JobPhase)
		if err := rows.Scan(&p.ID, &p.JobID, &p.Phase, &p.StepIndex, &p.Status, &p.ExitCode, &p.DurationMs, &p.Error, &p.CreatedAt, &p.CompletedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// FailStaleJobs marks jobs left in a running state by a previous daemon
// process as failed, so they do not stay stuck forever after a restart.
func (s *Store) FailStaleJobs(ctx context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx, `UPDATE jobs SET state = 'failed', result_json = ?, finished_at = coalesce(finished_at, ?), updated_at = ? WHERE state IN ('running', 'assigned')`,
		`{"error":"daemon restarted before the job finished"}`, now, now)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// SaveJobAttempt records an attempt
func (s *Store) SaveJobAttempt(ctx context.Context, a *JobAttempt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.ID == "" {
		a.ID = uuid.NewString()
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO job_attempts (id, job_id, worker_id, state, created_at) VALUES (?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET state = excluded.state`, a.ID, a.JobID, a.WorkerID, a.State, a.CreatedAt)
	return err
}

// SaveWorkerLease records a lease
func (s *Store) SaveWorkerLease(ctx context.Context, l *WorkerLease) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l.ID == "" {
		l.ID = uuid.NewString()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO worker_leases (id, job_id, attempt_id, worker_id, expires_at, state) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET expires_at = excluded.expires_at, state = excluded.state`, l.ID, l.JobID, l.AttemptID, l.WorkerID, l.ExpiresAt, l.State)
	return err
}

// AppendJobLog appends a log entry
func (s *Store) AppendJobLog(ctx context.Context, l *JobLog) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l.ID == "" {
		l.ID = uuid.NewString()
	}
	if l.CreatedAt.IsZero() {
		l.CreatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO job_logs (id, job_id, attempt_id, stream, seq, data, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`, l.ID, l.JobID, l.AttemptID, l.Stream, l.Seq, l.Data, l.CreatedAt)
	return err
}

// GetJobLogs retrieves all logs for a job
func (s *Store) GetJobLogs(ctx context.Context, jobID string) ([]*JobLog, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.reader().QueryContext(ctx, `SELECT id, job_id, attempt_id, stream, seq, data, created_at FROM job_logs WHERE job_id = ? ORDER BY seq ASC, created_at ASC`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*JobLog
	for rows.Next() {
		l := new(JobLog)
		if err := rows.Scan(&l.ID, &l.JobID, &l.AttemptID, &l.Stream, &l.Seq, &l.Data, &l.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// SaveVolume inserts or updates a volume
func (s *Store) SaveVolume(ctx context.Context, v *Volume) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	if v.ID == "" {
		v.ID = "vol_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	}
	if v.CreatedAt.IsZero() {
		v.CreatedAt = now
	}
	v.UpdatedAt = now
	if v.Pool == "" {
		v.Pool = "default"
	}
	if v.Status == "" {
		v.Status = "available"
	}
	if v.Filesystem == "" {
		v.Filesystem = "ext4"
	}
	if v.OwnerID == "" {
		v.OwnerID = "default"
	}
	query := `INSERT INTO volumes (
		id, owner_id, name, pool, size_gb, used_gb, status, attached_vm,
		device_path, mount_point, filesystem, path, iops, throughput, snapshots, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(id) DO UPDATE SET
		owner_id = excluded.owner_id,
		name = excluded.name,
		pool = excluded.pool,
		size_gb = excluded.size_gb,
		used_gb = excluded.used_gb,
		status = excluded.status,
		attached_vm = excluded.attached_vm,
		device_path = excluded.device_path,
		mount_point = excluded.mount_point,
		filesystem = excluded.filesystem,
		path = excluded.path,
		iops = excluded.iops,
		throughput = excluded.throughput,
		snapshots = excluded.snapshots,
		updated_at = excluded.updated_at`
	_, err := s.db.ExecContext(ctx, query,
		v.ID, v.OwnerID, v.Name, v.Pool, v.SizeGB, v.UsedGB, v.Status, v.AttachedVM,
		v.DevicePath, v.MountPoint, v.Filesystem, v.Path, v.IOPS, v.Throughput, v.Snapshots, v.CreatedAt, v.UpdatedAt,
	)
	return err
}

// GetVolume retrieves a volume by ID or name using the legacy global lookup.
// Callers serving tenant requests should prefer GetVolumeByOwner so duplicate
// names across owners cannot resolve to another tenant's volume.
func (s *Store) GetVolume(ctx context.Context, id string) (*Volume, error) {
	return s.GetVolumeByOwner(ctx, "", id)
}

// GetVolumeByOwner retrieves a volume belonging to ownerID by internal ID,
// external ID, or name. An empty ownerID keeps the global (administrator or
// legacy) lookup. Volume IDs are globally unique, but the owner predicate still
// applies to ID lookups so a caller cannot reach a foreign volume by ID.
func (s *Store) GetVolumeByOwner(ctx context.Context, ownerID, idOrName string) (*Volume, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v := new(Volume)
	err := s.reader().QueryRowContext(ctx, `SELECT id, owner_id, name, pool, size_gb, used_gb, status, attached_vm, device_path, mount_point, filesystem, path, iops, throughput, snapshots, created_at, updated_at FROM volumes WHERE (id = ? OR name = ?) AND (? = '' OR owner_id = ?) ORDER BY CASE WHEN id = ? THEN 1 ELSE 2 END LIMIT 1`, idOrName, idOrName, ownerID, ownerID, idOrName).Scan(
		&v.ID, &v.OwnerID, &v.Name, &v.Pool, &v.SizeGB, &v.UsedGB, &v.Status, &v.AttachedVM,
		&v.DevicePath, &v.MountPoint, &v.Filesystem, &v.Path, &v.IOPS, &v.Throughput, &v.Snapshots, &v.CreatedAt, &v.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return v, nil
}

// ListVolumes returns all persistent volumes
func (s *Store) ListVolumes(ctx context.Context) ([]*Volume, error) {
	return s.ListVolumesByOwner(ctx, "")
}

// ListVolumesByOwner returns volumes owned by ownerID, or every volume when ownerID is empty.
func (s *Store) ListVolumesByOwner(ctx context.Context, ownerID string) ([]*Volume, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.reader().QueryContext(ctx, `SELECT id, owner_id, name, pool, size_gb, used_gb, status, attached_vm, device_path, mount_point, filesystem, path, iops, throughput, snapshots, created_at, updated_at FROM volumes WHERE (? = '' OR owner_id = ?) ORDER BY created_at DESC`, ownerID, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Volume
	for rows.Next() {
		v := new(Volume)
		if err := rows.Scan(
			&v.ID, &v.OwnerID, &v.Name, &v.Pool, &v.SizeGB, &v.UsedGB, &v.Status, &v.AttachedVM,
			&v.DevicePath, &v.MountPoint, &v.Filesystem, &v.Path, &v.IOPS, &v.Throughput, &v.Snapshots, &v.CreatedAt, &v.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// DeleteVolume deletes a volume by its exact ID. Names are not globally
// unique, so name-based deletion would be able to cross tenant boundaries.
func (s *Store) DeleteVolume(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM volumes WHERE id = ?`, id)
	return err
}

// DeleteVolumeByID deletes a volume by its exact ID, optionally constrained to
// ownerID. Passing an empty ownerID performs an administrator/legacy delete.
func (s *Store) DeleteVolumeByID(ctx context.Context, id, ownerID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ownerID == "" {
		_, err := s.db.ExecContext(ctx, `DELETE FROM volumes WHERE id = ?`, id)
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM volumes WHERE id = ? AND owner_id = ?`, id, ownerID)
	return err
}

// SaveWebhook inserts or updates a webhook endpoint
func (s *Store) SaveWebhook(ctx context.Context, w *WebhookEndpoint) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	if w.ID == "" {
		w.ID = "whk_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	}
	if w.CreatedAt.IsZero() {
		w.CreatedAt = now
	}
	w.UpdatedAt = now
	if w.Events == nil {
		w.Events = []string{}
	}
	eventsJSON, _ := json.Marshal(w.Events)
	encSecret, err := s.encryptSecret(w.Secret)
	if err != nil {
		return fmt.Errorf("failed to encrypt webhook secret: %w", err)
	}
	query := `INSERT INTO webhooks (
		id, url, description, secret, events, active, last_delivery, success_rate, deliveries_count, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(id) DO UPDATE SET
		url = excluded.url,
		description = excluded.description,
		secret = excluded.secret,
		events = excluded.events,
		active = excluded.active,
		last_delivery = excluded.last_delivery,
		success_rate = excluded.success_rate,
		deliveries_count = excluded.deliveries_count,
		updated_at = excluded.updated_at`
	activeInt := 0
	if w.Active {
		activeInt = 1
	}
	_, err = s.db.ExecContext(ctx, query,
		w.ID, w.URL, w.Description, encSecret, string(eventsJSON), activeInt, w.LastDelivery, w.SuccessRate, w.DeliveriesCount, w.CreatedAt, w.UpdatedAt,
	)
	return err
}

// GetWebhook retrieves a webhook by ID
func (s *Store) GetWebhook(ctx context.Context, id string) (*WebhookEndpoint, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	w := new(WebhookEndpoint)
	var eventsJSON string
	var activeInt int
	err := s.reader().QueryRowContext(ctx, `SELECT id, url, description, secret, events, active, last_delivery, success_rate, deliveries_count, created_at, updated_at FROM webhooks WHERE id = ? LIMIT 1`, id).Scan(
		&w.ID, &w.URL, &w.Description, &w.Secret, &eventsJSON, &activeInt, &w.LastDelivery, &w.SuccessRate, &w.DeliveriesCount, &w.CreatedAt, &w.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	w.Active = activeInt == 1
	_ = json.Unmarshal([]byte(eventsJSON), &w.Events)
	if w.Events == nil {
		w.Events = []string{}
	}
	dec, err := s.decryptSecret(w.Secret)
	if err == nil {
		w.Secret = dec
	}
	return w, nil
}

// ListWebhooks returns all registered webhooks
func (s *Store) ListWebhooks(ctx context.Context) ([]*WebhookEndpoint, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.reader().QueryContext(ctx, `SELECT id, url, description, secret, events, active, last_delivery, success_rate, deliveries_count, created_at, updated_at FROM webhooks ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*WebhookEndpoint
	for rows.Next() {
		w := new(WebhookEndpoint)
		var eventsJSON string
		var activeInt int
		if err := rows.Scan(
			&w.ID, &w.URL, &w.Description, &w.Secret, &eventsJSON, &activeInt, &w.LastDelivery, &w.SuccessRate, &w.DeliveriesCount, &w.CreatedAt, &w.UpdatedAt,
		); err != nil {
			return nil, err
		}
		w.Active = activeInt == 1
		_ = json.Unmarshal([]byte(eventsJSON), &w.Events)
		if w.Events == nil {
			w.Events = []string{}
		}
		dec, err := s.decryptSecret(w.Secret)
		if err == nil {
			w.Secret = dec
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// DeleteWebhook removes a webhook by ID
func (s *Store) DeleteWebhook(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM webhooks WHERE id = ?`, id)
	return err
}

// GetOTelConfig retrieves the global OpenTelemetry configuration
func (s *Store) GetOTelConfig(ctx context.Context) (*OTelConfig, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c := new(OTelConfig)
	var enabledInt, metricsInt, tracesInt, logsInt int
	err := s.reader().QueryRowContext(ctx, `SELECT enabled, endpoint, protocol, auth_header, service_name, sample_rate, export_interval, metrics_enabled, traces_enabled, logs_enabled, spans_exported, last_export_at FROM otel_config WHERE id = 1 LIMIT 1`).Scan(
		&enabledInt, &c.Endpoint, &c.Protocol, &c.AuthHeader, &c.ServiceName, &c.SampleRate, &c.ExportInterval, &metricsInt, &tracesInt, &logsInt, &c.SpansExported, &c.LastExportAt,
	)
	if err == sql.ErrNoRows {
		return &OTelConfig{
			Enabled:        false,
			Endpoint:       "http://localhost:4318",
			Protocol:       "http/protobuf",
			ServiceName:    "on-demand-vms",
			SampleRate:     "1.0",
			ExportInterval: "10s",
			MetricsEnabled: true,
			TracesEnabled:  true,
			LogsEnabled:    true,
			SpansExported:  0,
			LastExportAt:   "Never",
		}, nil
	}
	if err != nil {
		return nil, err
	}
	c.Enabled = enabledInt == 1
	c.MetricsEnabled = metricsInt == 1
	c.TracesEnabled = tracesInt == 1
	c.LogsEnabled = logsInt == 1
	return c, nil
}

// SaveOTelConfig saves or updates the singleton OpenTelemetry configuration
func (s *Store) SaveOTelConfig(ctx context.Context, c *OTelConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	enabledInt, metricsInt, tracesInt, logsInt := 0, 0, 0, 0
	if c.Enabled {
		enabledInt = 1
	}
	if c.MetricsEnabled {
		metricsInt = 1
	}
	if c.TracesEnabled {
		tracesInt = 1
	}
	if c.LogsEnabled {
		logsInt = 1
	}
	query := `INSERT INTO otel_config (
		id, enabled, endpoint, protocol, auth_header, service_name, sample_rate,
		export_interval, metrics_enabled, traces_enabled, logs_enabled, spans_exported, last_export_at
	) VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(id) DO UPDATE SET
		enabled = excluded.enabled,
		endpoint = excluded.endpoint,
		protocol = excluded.protocol,
		auth_header = excluded.auth_header,
		service_name = excluded.service_name,
		sample_rate = excluded.sample_rate,
		export_interval = excluded.export_interval,
		metrics_enabled = excluded.metrics_enabled,
		traces_enabled = excluded.traces_enabled,
		logs_enabled = excluded.logs_enabled,
		spans_exported = excluded.spans_exported,
		last_export_at = excluded.last_export_at`
	_, err := s.db.ExecContext(ctx, query,
		enabledInt, c.Endpoint, c.Protocol, c.AuthHeader, c.ServiceName, c.SampleRate,
		c.ExportInterval, metricsInt, tracesInt, logsInt, c.SpansExported, c.LastExportAt,
	)
	return err
}

// SaveAuditEvent records an auditable event
func (s *Store) SaveAuditEvent(ctx context.Context, e *AuditEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.ID == "" {
		e.ID = "evt_" + strings.ReplaceAll(uuid.NewString()[:12], "-", "")
	}
	if e.Timestamp.IsZero() {
		e.Timestamp = time.Now().UTC()
	}
	if e.Payload == "" {
		e.Payload = "{}"
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO audit_events (
		id, timestamp, event, actor, target, status, duration_ms, payload
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		e.ID, e.Timestamp, e.Event, e.Actor, e.Target, e.Status, e.DurationMs, e.Payload,
	)
	return err
}

// ListAuditEvents retrieves audit events ordered by timestamp descending
func (s *Store) ListAuditEvents(ctx context.Context, limit int) ([]*AuditEvent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.reader().QueryContext(ctx, `SELECT id, timestamp, event, actor, target, status, duration_ms, payload FROM audit_events ORDER BY timestamp DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*AuditEvent
	for rows.Next() {
		e := new(AuditEvent)
		if err := rows.Scan(&e.ID, &e.Timestamp, &e.Event, &e.Actor, &e.Target, &e.Status, &e.DurationMs, &e.Payload); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SaveAccessAPIKey persists a scoped API access key
func (s *Store) SaveAccessAPIKey(ctx context.Context, k *AccessAPIKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if k.ID == "" {
		k.ID = "key_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	}
	if k.CreatedAt.IsZero() {
		k.CreatedAt = time.Now().UTC()
	}
	if k.LastUsed == "" {
		k.LastUsed = "Never"
	}
	if k.CreatedBy == "" {
		k.CreatedBy = "admin"
	}
	tokenToStore := HashToken(k.Token)
	query := `INSERT INTO access_api_keys (
		id, name, prefix, token, scope, last_used, expires_at, created_by, created_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(id) DO UPDATE SET
		name = excluded.name,
		prefix = excluded.prefix,
		token = excluded.token,
		scope = excluded.scope,
		last_used = excluded.last_used,
		expires_at = excluded.expires_at,
		created_by = excluded.created_by`
	_, err := s.db.ExecContext(ctx, query,
		k.ID, k.Name, k.Prefix, tokenToStore, k.Scope, k.LastUsed, k.ExpiresAt, k.CreatedBy, k.CreatedAt,
	)
	return err
}

// GetAccessAPIKey retrieves an API access key by ID
func (s *Store) GetAccessAPIKey(ctx context.Context, id string) (*AccessAPIKey, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	k := new(AccessAPIKey)
	err := s.reader().QueryRowContext(ctx, `SELECT id, name, prefix, token, scope, last_used, expires_at, created_by, created_at FROM access_api_keys WHERE id = ? LIMIT 1`, id).Scan(
		&k.ID, &k.Name, &k.Prefix, &k.Token, &k.Scope, &k.LastUsed, &k.ExpiresAt, &k.CreatedBy, &k.CreatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return k, nil
}

// GetAccessAPIKeyByToken retrieves an API access key by its full secret token
func (s *Store) GetAccessAPIKeyByToken(ctx context.Context, token string) (*AccessAPIKey, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	hashed := HashToken(token)
	k := new(AccessAPIKey)
	err := s.reader().QueryRowContext(ctx, `SELECT id, name, prefix, token, scope, last_used, expires_at, created_by, created_at FROM access_api_keys WHERE token = ? OR token = ? LIMIT 1`, hashed, token).Scan(
		&k.ID, &k.Name, &k.Prefix, &k.Token, &k.Scope, &k.LastUsed, &k.ExpiresAt, &k.CreatedBy, &k.CreatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !CompareTokenConstantTime(k.Token, token) {
		return nil, nil
	}
	return k, nil
}

// ListAccessAPIKeysByCreator lists API access keys created by a specific actor.
func (s *Store) ListAccessAPIKeysByCreator(ctx context.Context, createdBy string) ([]*AccessAPIKey, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.reader().QueryContext(ctx, `SELECT id, name, prefix, token, scope, last_used, expires_at, created_by, created_at FROM access_api_keys WHERE created_by = ? ORDER BY created_at DESC`, createdBy)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*AccessAPIKey
	for rows.Next() {
		k := new(AccessAPIKey)
		if err := rows.Scan(&k.ID, &k.Name, &k.Prefix, &k.Token, &k.Scope, &k.LastUsed, &k.ExpiresAt, &k.CreatedBy, &k.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// ListAccessAPIKeys lists all API access keys
func (s *Store) ListAccessAPIKeys(ctx context.Context) ([]*AccessAPIKey, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.reader().QueryContext(ctx, `SELECT id, name, prefix, token, scope, last_used, expires_at, created_by, created_at FROM access_api_keys ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*AccessAPIKey
	for rows.Next() {
		k := new(AccessAPIKey)
		if err := rows.Scan(&k.ID, &k.Name, &k.Prefix, &k.Token, &k.Scope, &k.LastUsed, &k.ExpiresAt, &k.CreatedBy, &k.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// DeleteAccessAPIKey deletes an API key by ID
func (s *Store) DeleteAccessAPIKey(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM access_api_keys WHERE id = ?`, id)
	return err
}

// SaveEnvironment persists an environment profile scoped to its owner.
func (s *Store) SaveEnvironment(ctx context.Context, e *EnvironmentProfile) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e.UpdatedAt = time.Now().UTC()
	if e.Version == 0 {
		e.Version = 1
	}
	if e.GitHubRepos == nil {
		e.GitHubRepos = []string{}
	}
	e.OwnerID = strings.TrimSpace(e.OwnerID)
	reposJSON, _ := json.Marshal(e.GitHubRepos)
	if e.IsDefault {
		_, _ = s.db.ExecContext(ctx, `UPDATE environments SET is_default = 0 WHERE owner_id = ? AND name != ?`, e.OwnerID, e.Name)
	}
	isDefInt, safeInt, ghInt, secInt, boatInt, agInt := 0, 0, 0, 0, 0, 0
	if e.IsDefault {
		isDefInt = 1
	}
	if e.SafeForThirdParty {
		safeInt = 1
	}
	if e.GitHubReposEnabled {
		ghInt = 1
	}
	if e.SecretsEnabled {
		secInt = 1
	}
	if e.ComputeCredsEnabled || e.BoatCredsEnabled {
		boatInt = 1
	}
	if e.AgentCredsEnabled {
		agInt = 1
	}

	encSecrets, err := s.encryptSecret(e.Secrets)
	if err != nil {
		return fmt.Errorf("failed to encrypt environment secrets: %w", err)
	}

	query := `INSERT INTO environments (
		owner_id, name, is_default, safe_for_third_party, github_repos_enabled, github_repos,
		secrets_enabled, secrets, boat_creds_enabled, agent_creds_enabled, credential_profile, version, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(owner_id, name) DO UPDATE SET
		is_default = excluded.is_default,
		safe_for_third_party = excluded.safe_for_third_party,
		github_repos_enabled = excluded.github_repos_enabled,
		github_repos = excluded.github_repos,
		secrets_enabled = excluded.secrets_enabled,
		secrets = excluded.secrets,
		boat_creds_enabled = excluded.boat_creds_enabled,
		agent_creds_enabled = excluded.agent_creds_enabled,
		credential_profile = excluded.credential_profile,
		version = excluded.version,
		updated_at = excluded.updated_at`
	_, err = s.db.ExecContext(ctx, query,
		e.OwnerID, e.Name, isDefInt, safeInt, ghInt, string(reposJSON),
		secInt, encSecrets, boatInt, agInt, e.CredentialProfile, e.Version, e.UpdatedAt,
	)
	return err
}

// GetEnvironmentByOwner retrieves an environment profile by ownerID and name.
func (s *Store) GetEnvironmentByOwner(ctx context.Context, ownerID, name string) (*EnvironmentProfile, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ownerID = strings.TrimSpace(ownerID)
	name = strings.TrimSpace(name)
	e := new(EnvironmentProfile)
	var reposJSON string
	var isDefInt, safeInt, ghInt, secInt, boatInt, agInt int
	query := `SELECT owner_id, name, is_default, safe_for_third_party, github_repos_enabled, github_repos, secrets_enabled, secrets, boat_creds_enabled, agent_creds_enabled, credential_profile, version, updated_at FROM environments WHERE owner_id = ? AND name = ? LIMIT 1`
	err := s.reader().QueryRowContext(ctx, query, ownerID, name).Scan(
		&e.OwnerID, &e.Name, &isDefInt, &safeInt, &ghInt, &reposJSON, &secInt, &e.Secrets, &boatInt, &agInt, &e.CredentialProfile, &e.Version, &e.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	e.IsDefault = isDefInt == 1
	e.SafeForThirdParty = safeInt == 1
	e.GitHubReposEnabled = ghInt == 1
	e.SecretsEnabled = secInt == 1
	e.ComputeCredsEnabled = boatInt == 1
	e.BoatCredsEnabled = boatInt == 1
	e.AgentCredsEnabled = agInt == 1
	_ = json.Unmarshal([]byte(reposJSON), &e.GitHubRepos)
	if e.GitHubRepos == nil {
		e.GitHubRepos = []string{}
	}
	dec, err := s.decryptSecret(e.Secrets)
	if err == nil {
		e.Secrets = dec
	}
	return e, nil
}

// GetEnvironment retrieves an environment profile by name (for backward compatibility).
func (s *Store) GetEnvironment(ctx context.Context, name string) (*EnvironmentProfile, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	name = strings.TrimSpace(name)
	e := new(EnvironmentProfile)
	var reposJSON string
	var isDefInt, safeInt, ghInt, secInt, boatInt, agInt int
	query := `SELECT owner_id, name, is_default, safe_for_third_party, github_repos_enabled, github_repos, secrets_enabled, secrets, boat_creds_enabled, agent_creds_enabled, credential_profile, version, updated_at FROM environments WHERE name = ? ORDER BY CASE WHEN owner_id = '' OR owner_id = 'default' THEN 0 ELSE 1 END LIMIT 1`
	err := s.reader().QueryRowContext(ctx, query, name).Scan(
		&e.OwnerID, &e.Name, &isDefInt, &safeInt, &ghInt, &reposJSON, &secInt, &e.Secrets, &boatInt, &agInt, &e.CredentialProfile, &e.Version, &e.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	e.IsDefault = isDefInt == 1
	e.SafeForThirdParty = safeInt == 1
	e.GitHubReposEnabled = ghInt == 1
	e.SecretsEnabled = secInt == 1
	e.ComputeCredsEnabled = boatInt == 1
	e.BoatCredsEnabled = boatInt == 1
	e.AgentCredsEnabled = agInt == 1
	_ = json.Unmarshal([]byte(reposJSON), &e.GitHubRepos)
	if e.GitHubRepos == nil {
		e.GitHubRepos = []string{}
	}
	dec, err := s.decryptSecret(e.Secrets)
	if err == nil {
		e.Secrets = dec
	}
	return e, nil
}

// ListEnvironmentsByOwner returns environment profiles for a given owner. If ownerID is empty, it returns all profiles.
func (s *Store) ListEnvironmentsByOwner(ctx context.Context, ownerID string) ([]*EnvironmentProfile, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ownerID = strings.TrimSpace(ownerID)
	var rows *sql.Rows
	var err error
	const selectCols = `SELECT owner_id, name, is_default, safe_for_third_party, github_repos_enabled, github_repos, secrets_enabled, secrets, boat_creds_enabled, agent_creds_enabled, credential_profile, version, updated_at FROM environments`
	if ownerID == "" {
		rows, err = s.reader().QueryContext(ctx, selectCols+` ORDER BY is_default DESC, name ASC`)
	} else {
		rows, err = s.reader().QueryContext(ctx, selectCols+` WHERE owner_id = ? ORDER BY is_default DESC, name ASC`, ownerID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*EnvironmentProfile
	for rows.Next() {
		e := new(EnvironmentProfile)
		var reposJSON string
		var isDefInt, safeInt, ghInt, secInt, boatInt, agInt int
		if err := rows.Scan(
			&e.OwnerID, &e.Name, &isDefInt, &safeInt, &ghInt, &reposJSON, &secInt, &e.Secrets, &boatInt, &agInt, &e.CredentialProfile, &e.Version, &e.UpdatedAt,
		); err != nil {
			return nil, err
		}
		e.IsDefault = isDefInt == 1
		e.SafeForThirdParty = safeInt == 1
		e.GitHubReposEnabled = ghInt == 1
		e.SecretsEnabled = secInt == 1
		e.ComputeCredsEnabled = boatInt == 1
		e.BoatCredsEnabled = boatInt == 1
		e.AgentCredsEnabled = agInt == 1
		_ = json.Unmarshal([]byte(reposJSON), &e.GitHubRepos)
		if e.GitHubRepos == nil {
			e.GitHubRepos = []string{}
		}
		dec, err := s.decryptSecret(e.Secrets)
		if err == nil {
			e.Secrets = dec
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListEnvironments returns all environment profiles across all owners.
func (s *Store) ListEnvironments(ctx context.Context) ([]*EnvironmentProfile, error) {
	return s.ListEnvironmentsByOwner(ctx, "")
}

// DeleteEnvironmentByOwner deletes an environment profile by owner and name.
func (s *Store) DeleteEnvironmentByOwner(ctx context.Context, ownerID, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ownerID = strings.TrimSpace(ownerID)
	name = strings.TrimSpace(name)
	if ownerID == "" {
		_, err := s.db.ExecContext(ctx, `DELETE FROM environments WHERE name = ?`, name)
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM environments WHERE owner_id = ? AND name = ?`, ownerID, name)
	return err
}

// DeleteEnvironment deletes an environment profile by name.
func (s *Store) DeleteEnvironment(ctx context.Context, name string) error {
	return s.DeleteEnvironmentByOwner(ctx, "", name)
}

// SavePortForward persists a port forwarding record
func (s *Store) SavePortForward(ctx context.Context, pf *PortForward) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if pf.ID == "" {
		pf.ID = "pf_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	}
	if pf.CreatedAt.IsZero() {
		pf.CreatedAt = time.Now().UTC()
	}
	if pf.Protocol == "" {
		pf.Protocol = "tcp"
	}
	if pf.Status == "" {
		pf.Status = "active"
	}
	if pf.OwnerID == "" {
		pf.OwnerID = "default"
	}
	publicInt := 0
	if pf.Public {
		publicInt = 1
	}
	query := `INSERT INTO port_forwards (
		id, owner_id, host_port, vm_id, vm_name, guest_port, protocol, subdomain, public_url, status, public, created_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(id) DO UPDATE SET
		owner_id = excluded.owner_id,
		host_port = excluded.host_port,
		vm_id = excluded.vm_id,
		vm_name = excluded.vm_name,
		guest_port = excluded.guest_port,
		protocol = excluded.protocol,
		subdomain = excluded.subdomain,
		public_url = excluded.public_url,
		status = excluded.status,
		public = excluded.public`
	_, err := s.db.ExecContext(ctx, query,
		pf.ID, pf.OwnerID, pf.HostPort, pf.VMID, pf.VMName, pf.GuestPort, pf.Protocol, pf.Subdomain, pf.PublicURL, pf.Status, publicInt, pf.CreatedAt,
	)
	return err
}

// GetPortForwardBySubdomain resolves an exposure by its serve slug. Slugs are
// assigned globally unique at exposure time, so this is safe across tenants.
func (s *Store) GetPortForwardBySubdomain(ctx context.Context, subdomain string) (*PortForward, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	subdomain = strings.ToLower(strings.TrimSpace(subdomain))
	if subdomain == "" {
		return nil, nil
	}
	pf := new(PortForward)
	var publicInt int
	err := s.reader().QueryRowContext(ctx, `SELECT id, owner_id, host_port, vm_id, vm_name, guest_port, protocol, subdomain, public_url, status, public, created_at FROM port_forwards WHERE lower(subdomain) = ? LIMIT 1`, subdomain).Scan(
		&pf.ID, &pf.OwnerID, &pf.HostPort, &pf.VMID, &pf.VMName, &pf.GuestPort, &pf.Protocol, &pf.Subdomain, &pf.PublicURL, &pf.Status, &publicInt, &pf.CreatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	pf.Public = publicInt == 1
	return pf, nil
}

// GetPortForward retrieves a port forward by ID
func (s *Store) GetPortForward(ctx context.Context, id string) (*PortForward, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	pf := new(PortForward)
	var publicInt int
	err := s.reader().QueryRowContext(ctx, `SELECT id, owner_id, host_port, vm_id, vm_name, guest_port, protocol, subdomain, public_url, status, public, created_at FROM port_forwards WHERE id = ? LIMIT 1`, id).Scan(
		&pf.ID, &pf.OwnerID, &pf.HostPort, &pf.VMID, &pf.VMName, &pf.GuestPort, &pf.Protocol, &pf.Subdomain, &pf.PublicURL, &pf.Status, &publicInt, &pf.CreatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	pf.Public = publicInt == 1
	return pf, nil
}

// ListPortForwards returns all port forwarding mappings
func (s *Store) ListPortForwards(ctx context.Context) ([]*PortForward, error) {
	return s.ListPortForwardsByOwner(ctx, "")
}

// ListPortForwardsByOwner returns port forwards owned by ownerID, or every mapping when ownerID is empty.
func (s *Store) ListPortForwardsByOwner(ctx context.Context, ownerID string) ([]*PortForward, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.reader().QueryContext(ctx, `SELECT id, owner_id, host_port, vm_id, vm_name, guest_port, protocol, subdomain, public_url, status, public, created_at FROM port_forwards WHERE (? = '' OR owner_id = ?) ORDER BY created_at DESC`, ownerID, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*PortForward
	for rows.Next() {
		pf := new(PortForward)
		var publicInt int
		if err := rows.Scan(
			&pf.ID, &pf.OwnerID, &pf.HostPort, &pf.VMID, &pf.VMName, &pf.GuestPort, &pf.Protocol, &pf.Subdomain, &pf.PublicURL, &pf.Status, &publicInt, &pf.CreatedAt,
		); err != nil {
			return nil, err
		}
		pf.Public = publicInt == 1
		out = append(out, pf)
	}
	return out, rows.Err()
}

// IsPortForwardPublic checks whether a given guest port on a VM is exposed as public.
func (s *Store) IsPortForwardPublic(ctx context.Context, vmIDOrName string, guestPort int) bool {
	return s.IsPortForwardPublicForOwner(ctx, "", vmIDOrName, guestPort)
}

// IsPortForwardPublicForOwner checks whether a given guest port on a VM owned by ownerID
// (or any owner when ownerID is empty) is exposed as public.
func (s *Store) IsPortForwardPublicForOwner(ctx context.Context, ownerID, vmIDOrName string, guestPort int) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var count int
	_ = s.reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM port_forwards WHERE (? = '' OR owner_id = ?) AND (vm_id = ? OR vm_name = ?) AND guest_port = ? AND public = 1`, ownerID, ownerID, vmIDOrName, vmIDOrName, guestPort).Scan(&count)
	return count > 0
}

// ListPortForwardsForVM returns all port forwarding/exposure mappings for a VM owned by ownerID.
func (s *Store) ListPortForwardsForVM(ctx context.Context, ownerID, vmID, vmName string) ([]*PortForward, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.reader().QueryContext(ctx, `SELECT id, owner_id, host_port, vm_id, vm_name, guest_port, protocol, subdomain, public_url, status, public, created_at FROM port_forwards WHERE (? = '' OR owner_id = ?) AND (vm_id = ? OR (? != '' AND vm_name = ?)) ORDER BY guest_port ASC, created_at DESC`, ownerID, ownerID, vmID, vmName, vmName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*PortForward
	for rows.Next() {
		pf := new(PortForward)
		var publicInt int
		if err := rows.Scan(
			&pf.ID, &pf.OwnerID, &pf.HostPort, &pf.VMID, &pf.VMName, &pf.GuestPort, &pf.Protocol, &pf.Subdomain, &pf.PublicURL, &pf.Status, &publicInt, &pf.CreatedAt,
		); err != nil {
			return nil, err
		}
		pf.Public = publicInt == 1
		out = append(out, pf)
	}
	return out, rows.Err()
}

// DeletePortForward deletes a port forward mapping by ID
func (s *Store) DeletePortForward(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM port_forwards WHERE id = ?`, id)
	return err
}

// ===== GitHub Connections (CI Repositories) =====

// SaveGitHubConnection inserts or updates a connected GitHub repository.
func (s *Store) SaveGitHubConnection(ctx context.Context, c *GitHubConnection) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.ID == "" {
		c.ID = "gh_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	}
	if c.OwnerID == "" {
		c.OwnerID = "default"
	}
	if c.DefaultBranch == "" {
		c.DefaultBranch = "main"
	}
	if c.VCPUs <= 0 {
		c.VCPUs = 2
	}
	if c.MemoryMB <= 0 {
		c.MemoryMB = 2048
	}
	if c.TimeoutSec <= 0 {
		c.TimeoutSec = 600
	}
	if c.Status == "" {
		c.Status = "connected"
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now().UTC()
	}
	encToken, err := s.encryptSecret(c.GitHubToken)
	if err != nil {
		return fmt.Errorf("failed to encrypt github token: %w", err)
	}
	encSecret, err := s.encryptSecret(c.WebhookSecret)
	if err != nil {
		return fmt.Errorf("failed to encrypt webhook secret: %w", err)
	}
	query := `INSERT INTO github_connections (
		id, owner_id, name, repo_url, default_branch, github_token, webhook_secret,
		default_command, vcpus, memory_mb, timeout_sec, status, last_triggered_at, created_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(id) DO UPDATE SET
		name = excluded.name,
		repo_url = excluded.repo_url,
		default_branch = excluded.default_branch,
		github_token = CASE WHEN excluded.github_token != '' THEN excluded.github_token ELSE github_connections.github_token END,
		webhook_secret = CASE WHEN excluded.webhook_secret != '' THEN excluded.webhook_secret ELSE github_connections.webhook_secret END,
		default_command = excluded.default_command,
		vcpus = excluded.vcpus,
		memory_mb = excluded.memory_mb,
		timeout_sec = excluded.timeout_sec,
		status = excluded.status,
		last_triggered_at = COALESCE(excluded.last_triggered_at, github_connections.last_triggered_at)`
	_, err = s.db.ExecContext(ctx, query,
		c.ID, c.OwnerID, c.Name, c.RepoURL, c.DefaultBranch, encToken, encSecret,
		c.DefaultCommand, c.VCPUs, c.MemoryMB, c.TimeoutSec, c.Status, c.LastTriggeredAt, c.CreatedAt,
	)
	if err == nil {
		c.PopulateMask()
	}
	return err
}

// GetGitHubConnection retrieves a GitHub connection by ID.
func (s *Store) GetGitHubConnection(ctx context.Context, id string) (*GitHubConnection, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c := new(GitHubConnection)
	err := s.reader().QueryRowContext(ctx, `SELECT id, owner_id, name, repo_url, default_branch, github_token, webhook_secret, default_command, vcpus, memory_mb, timeout_sec, status, last_triggered_at, created_at FROM github_connections WHERE id = ? LIMIT 1`, id).Scan(
		&c.ID, &c.OwnerID, &c.Name, &c.RepoURL, &c.DefaultBranch, &c.GitHubToken, &c.WebhookSecret,
		&c.DefaultCommand, &c.VCPUs, &c.MemoryMB, &c.TimeoutSec, &c.Status, &c.LastTriggeredAt, &c.CreatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if dec, err := s.decryptSecret(c.GitHubToken); err == nil {
		c.GitHubToken = dec
	}
	if dec, err := s.decryptSecret(c.WebhookSecret); err == nil {
		c.WebhookSecret = dec
	}
	c.PopulateMask()
	return c, nil
}

// ListGitHubConnections returns connected GitHub repositories, optionally filtered by ownerID.
func (s *Store) ListGitHubConnections(ctx context.Context, ownerID string) ([]*GitHubConnection, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	const selectCols = `SELECT id, owner_id, name, repo_url, default_branch, github_token, webhook_secret, default_command, vcpus, memory_mb, timeout_sec, status, last_triggered_at, created_at FROM github_connections`
	var (
		rows *sql.Rows
		err  error
	)
	if ownerID == "" {
		rows, err = s.reader().QueryContext(ctx, selectCols+` ORDER BY created_at DESC`)
	} else {
		rows, err = s.reader().QueryContext(ctx, selectCols+` WHERE owner_id = ? ORDER BY created_at DESC`, ownerID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*GitHubConnection{}
	for rows.Next() {
		c := new(GitHubConnection)
		if err := rows.Scan(
			&c.ID, &c.OwnerID, &c.Name, &c.RepoURL, &c.DefaultBranch, &c.GitHubToken, &c.WebhookSecret,
			&c.DefaultCommand, &c.VCPUs, &c.MemoryMB, &c.TimeoutSec, &c.Status, &c.LastTriggeredAt, &c.CreatedAt,
		); err != nil {
			return nil, err
		}
		if dec, err := s.decryptSecret(c.GitHubToken); err == nil {
			c.GitHubToken = dec
		}
		if dec, err := s.decryptSecret(c.WebhookSecret); err == nil {
			c.WebhookSecret = dec
		}
		c.PopulateMask()
		out = append(out, c)
	}
	return out, rows.Err()
}

// FindGitHubConnectionsByRepo finds connected repositories matching either repoURL or fullName.
func (s *Store) FindGitHubConnectionsByRepo(ctx context.Context, repoURL, fullName string) ([]*GitHubConnection, error) {
	all, err := s.ListGitHubConnections(ctx, "")
	if err != nil {
		return nil, err
	}
	norm := func(u string) string {
		u = strings.TrimSpace(strings.ToLower(u))
		u = strings.TrimSuffix(u, ".git")
		u = strings.TrimSuffix(u, "/")
		return u
	}
	wantURL := norm(repoURL)
	wantName := norm(fullName)
	var matched []*GitHubConnection
	for _, c := range all {
		if c == nil {
			continue
		}
		if (wantURL != "" && norm(c.RepoURL) == wantURL) ||
			(wantName != "" && (norm(c.Name) == wantName || strings.HasSuffix(norm(c.RepoURL), "/"+wantName))) {
			matched = append(matched, c)
		}
	}
	return matched, nil
}

// UpdateGitHubConnectionTriggered updates last_triggered_at on a GitHub connection.
func (s *Store) UpdateGitHubConnectionTriggered(ctx context.Context, id string, ts time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `UPDATE github_connections SET last_triggered_at = ? WHERE id = ?`, ts.UTC(), id)
	return err
}

// DeleteGitHubConnection deletes a connected GitHub repository by ID.
func (s *Store) DeleteGitHubConnection(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM github_connections WHERE id = ?`, id)
	return err
}

const schedulingPolicySettingKey = "scheduling_policy"

// GetSchedulingPolicy loads the cluster-wide scheduling policy, falling back to DefaultSchedulingPolicy.
func (s *Store) GetSchedulingPolicy(ctx context.Context) (ClusterSchedulingPolicy, error) {
	policy := DefaultSchedulingPolicy()
	s.mu.RLock()
	defer s.mu.RUnlock()

	var valueJSON string
	err := s.reader().QueryRowContext(ctx, `SELECT value_json FROM cluster_settings WHERE key = ? LIMIT 1`, schedulingPolicySettingKey).Scan(&valueJSON)
	if err == sql.ErrNoRows {
		return policy, nil
	}
	if err != nil {
		return policy, err
	}
	if strings.TrimSpace(valueJSON) != "" {
		if err := json.Unmarshal([]byte(valueJSON), &policy); err != nil {
			return DefaultSchedulingPolicy(), err
		}
	}
	return policy, nil
}

// SaveSchedulingPolicy persists the cluster-wide scheduling policy.
func (s *Store) SaveSchedulingPolicy(ctx context.Context, policy ClusterSchedulingPolicy) error {
	data, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO cluster_settings (key, value_json, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value_json = excluded.value_json,
			updated_at = excluded.updated_at
	`, schedulingPolicySettingKey, string(data), now)
	return err
}
