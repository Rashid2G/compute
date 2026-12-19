package db

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

const projectEnvSelectColumns = `id, owner_id, project_name, env_hash, runtime, arch, artifact_ref, spec_json, size_bytes, status, last_used_at, created_at`

func scanProjectEnvironment(scanner interface{ Scan(dest ...any) error }) (*ProjectEnvironment, error) {
	env := new(ProjectEnvironment)
	var rawLastUsed, rawCreated any
	if err := scanner.Scan(
		&env.ID, &env.OwnerID, &env.ProjectName, &env.EnvHash,
		&env.Runtime, &env.Arch, &env.ArtifactRef, &env.SpecJSON,
		&env.SizeBytes, &env.Status, &rawLastUsed, &rawCreated,
	); err != nil {
		return nil, err
	}
	env.LastUsedAt = parseDBTime(rawLastUsed)
	env.CreatedAt = parseDBTime(rawCreated)
	return env, nil
}

// SaveProjectEnvironment inserts or updates a ProjectEnvironment record.
// If an explicit ID matches an existing row, that row is updated in place;
// otherwise an upsert is performed on (owner_id, env_hash, arch), preserving
// the existing row's id and created_at and syncing them back onto env.
func (s *Store) SaveProjectEnvironment(ctx context.Context, env *ProjectEnvironment) error {
	if env == nil {
		return fmt.Errorf("project environment cannot be nil")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	explicitID := strings.TrimSpace(env.ID) != ""
	if !explicitID {
		cleanU := strings.ReplaceAll(uuid.New().String(), "-", "")
		env.ID = fmt.Sprintf("penv_%s", cleanU[:16])
	}
	env.OwnerID = strings.TrimSpace(env.OwnerID)
	env.ProjectName = strings.TrimSpace(env.ProjectName)
	env.EnvHash = strings.TrimSpace(env.EnvHash)
	if strings.TrimSpace(env.Runtime) == "" {
		env.Runtime = "firecracker"
	} else {
		env.Runtime = strings.TrimSpace(env.Runtime)
	}
	if strings.TrimSpace(env.Arch) == "" {
		env.Arch = "amd64"
	} else {
		env.Arch = strings.TrimSpace(env.Arch)
	}
	if strings.TrimSpace(env.SpecJSON) == "" {
		env.SpecJSON = "{}"
	}
	if strings.TrimSpace(env.Status) == "" {
		env.Status = "building"
	} else {
		env.Status = strings.TrimSpace(env.Status)
	}
	if env.CreatedAt.IsZero() {
		env.CreatedAt = now
	} else {
		env.CreatedAt = env.CreatedAt.UTC()
	}
	if env.LastUsedAt.IsZero() {
		env.LastUsedAt = now
	} else {
		env.LastUsedAt = env.LastUsedAt.UTC()
	}

	if explicitID {
		res, err := s.writer().ExecContext(ctx, `
			UPDATE project_environments
			SET owner_id = ?, project_name = ?, env_hash = ?, runtime = ?, arch = ?,
			    artifact_ref = ?, spec_json = ?, size_bytes = ?, status = ?, last_used_at = ?
			WHERE id = ?
		`,
			env.OwnerID, env.ProjectName, env.EnvHash, env.Runtime, env.Arch,
			env.ArtifactRef, env.SpecJSON, env.SizeBytes, env.Status, env.LastUsedAt,
			env.ID,
		)
		if err != nil {
			return err
		}
		if affected, err := res.RowsAffected(); err == nil && affected > 0 {
			return nil
		}
	}

	var storedID string
	var rawCreated any
	err := s.writer().QueryRowContext(ctx, `
		INSERT INTO project_environments (
			id, owner_id, project_name, env_hash, runtime, arch,
			artifact_ref, spec_json, size_bytes, status, last_used_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(owner_id, env_hash, arch) DO UPDATE SET
			project_name = excluded.project_name,
			runtime = excluded.runtime,
			artifact_ref = excluded.artifact_ref,
			spec_json = excluded.spec_json,
			size_bytes = excluded.size_bytes,
			status = excluded.status,
			last_used_at = excluded.last_used_at
		RETURNING id, created_at
	`,
		env.ID, env.OwnerID, env.ProjectName, env.EnvHash, env.Runtime, env.Arch,
		env.ArtifactRef, env.SpecJSON, env.SizeBytes, env.Status, env.LastUsedAt, env.CreatedAt,
	).Scan(&storedID, &rawCreated)
	if err != nil {
		return err
	}
	env.ID = storedID
	if parsed := parseDBTime(rawCreated); !parsed.IsZero() {
		env.CreatedAt = parsed
	}
	return nil
}

// GetProjectEnvironment retrieves a project environment by ID scoped to ownerID
// (empty ownerID matches any owner). Returns nil, nil when not found.
func (s *Store) GetProjectEnvironment(ctx context.Context, ownerID, id string) (*ProjectEnvironment, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	row := s.reader().QueryRowContext(ctx, `
		SELECT `+projectEnvSelectColumns+`
		FROM project_environments
		WHERE id = ? AND (? = '' OR owner_id = ?)
		LIMIT 1
	`, id, ownerID, ownerID)
	env, err := scanProjectEnvironment(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return env, nil
}

// GetProjectEnvironmentByHash retrieves a project environment by (owner_id, env_hash, arch).
// Returns nil, nil when not found.
func (s *Store) GetProjectEnvironmentByHash(ctx context.Context, ownerID, envHash, arch string) (*ProjectEnvironment, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if strings.TrimSpace(arch) == "" {
		arch = "amd64"
	}
	row := s.reader().QueryRowContext(ctx, `
		SELECT `+projectEnvSelectColumns+`
		FROM project_environments
		WHERE owner_id = ? AND env_hash = ? AND arch = ?
		LIMIT 1
	`, strings.TrimSpace(ownerID), strings.TrimSpace(envHash), strings.TrimSpace(arch))
	env, err := scanProjectEnvironment(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return env, nil
}

// ListProjectEnvironments returns project environments ordered by most recently used.
// An empty ownerID returns environments across all owners.
func (s *Store) ListProjectEnvironments(ctx context.Context, ownerID string) ([]*ProjectEnvironment, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.reader().QueryContext(ctx, `
		SELECT `+projectEnvSelectColumns+`
		FROM project_environments
		WHERE (? = '' OR owner_id = ?)
		ORDER BY last_used_at DESC, created_at DESC
	`, ownerID, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []*ProjectEnvironment{}
	for rows.Next() {
		env, err := scanProjectEnvironment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, env)
	}
	return out, rows.Err()
}

// TouchProjectEnvironment updates last_used_at to the current UTC time.
func (s *Store) TouchProjectEnvironment(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.writer().ExecContext(ctx, `
		UPDATE project_environments
		SET last_used_at = ?
		WHERE id = ?
	`, time.Now().UTC(), id)
	return err
}

// DeleteProjectEnvironment deletes a project environment by ID scoped to ownerID
// (empty ownerID matches any owner).
func (s *Store) DeleteProjectEnvironment(ctx context.Context, ownerID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.writer().ExecContext(ctx, `
		DELETE FROM project_environments
		WHERE id = ? AND (? = '' OR owner_id = ?)
	`, id, ownerID, ownerID)
	return err
}

// PruneProjectEnvironmentsLRU deletes project environments that exceed ttl (when ttl > 0),
// and then evicts least-recently-used environments (last_used_at ASC) while total remaining
// size_bytes exceeds maxBytes (when maxBytes > 0). Returns the evicted records with status "pruned".
func (s *Store) PruneProjectEnvironmentsLRU(ctx context.Context, maxBytes int64, ttl time.Duration) ([]*ProjectEnvironment, error) {
	if maxBytes <= 0 && ttl <= 0 {
		return nil, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.writer().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT `+projectEnvSelectColumns+`
		FROM project_environments
		WHERE status != 'pruned'
	`)
	if err != nil {
		return nil, err
	}

	var all []*ProjectEnvironment
	for rows.Next() {
		env, err := scanProjectEnvironment(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		all = append(all, env)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	// Sort oldest last_used_at first (tie-break deterministically by created_at, then id).
	sort.Slice(all, func(i, j int) bool {
		if !all[i].LastUsedAt.Equal(all[j].LastUsedAt) {
			return all[i].LastUsedAt.Before(all[j].LastUsedAt)
		}
		if !all[i].CreatedAt.Equal(all[j].CreatedAt) {
			return all[i].CreatedAt.Before(all[j].CreatedAt)
		}
		return all[i].ID < all[j].ID
	})

	now := time.Now().UTC()
	var evicted []*ProjectEnvironment
	var remaining []*ProjectEnvironment
	var totalBytes int64

	// 1. Evict environments older than TTL (when ttl > 0).
	for _, env := range all {
		if ttl > 0 && !env.LastUsedAt.IsZero() && now.Sub(env.LastUsedAt) > ttl {
			evicted = append(evicted, env)
			continue
		}
		remaining = append(remaining, env)
		totalBytes += env.SizeBytes
	}

	// 2. Evict least-recently-used environments until total size_bytes <= maxBytes.
	if maxBytes > 0 {
		for _, env := range remaining {
			if totalBytes <= maxBytes {
				break
			}
			evicted = append(evicted, env)
			totalBytes -= env.SizeBytes
		}
	}

	if len(evicted) == 0 {
		return nil, nil
	}

	for _, env := range evicted {
		if _, err := tx.ExecContext(ctx, `DELETE FROM project_environments WHERE id = ?`, env.ID); err != nil {
			return nil, err
		}
		env.Status = "pruned"
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return evicted, nil
}

// FindWarmProjectVM returns a non-deleted, non-failed VM matching (owner_id, project_key, env_hash),
// ordered by running first and then most recently updated. Returns nil, nil when none match.
func (s *Store) FindWarmProjectVM(ctx context.Context, ownerID, projectKey, envHash string) (*VM, error) {
	projectKey = strings.TrimSpace(projectKey)
	envHash = strings.TrimSpace(envHash)
	if projectKey == "" || envHash == "" {
		return nil, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	row := s.reader().QueryRowContext(ctx, `
		SELECT `+vmSelectColumns+`
		FROM vms
		WHERE (? = '' OR owner_id = ?)
		  AND project_key = ?
		  AND env_hash = ?
		  AND status NOT IN ('failed', 'deleted')
		ORDER BY CASE
			WHEN status = 'running' THEN 0
			WHEN status IN ('running_startup_script', 'running_build_script', 'booting') THEN 1
			WHEN status = 'paused' THEN 2
			WHEN status = 'stopped' THEN 3
			ELSE 4
		END, updated_at DESC
		LIMIT 1
	`, ownerID, ownerID, projectKey, envHash)
	vm, err := scanVM(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return vm, nil
}
