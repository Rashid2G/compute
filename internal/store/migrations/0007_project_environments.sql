-- +goose Up
CREATE TABLE IF NOT EXISTS project_environments (
    id TEXT PRIMARY KEY,
    owner_id TEXT NOT NULL DEFAULT '',
    project_name TEXT NOT NULL,
    env_hash TEXT NOT NULL,
    runtime TEXT NOT NULL DEFAULT 'firecracker',
    arch TEXT NOT NULL DEFAULT 'amd64',
    artifact_ref TEXT NOT NULL DEFAULT '',
    spec_json TEXT NOT NULL DEFAULT '{}',
    size_bytes INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT 'building' CHECK (status IN ('building', 'ready', 'failed', 'pruned')),
    last_used_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (owner_id, env_hash, arch)
);
CREATE INDEX IF NOT EXISTS idx_project_envs_owner_used ON project_environments(owner_id, last_used_at DESC);
CREATE INDEX IF NOT EXISTS idx_project_envs_hash_arch ON project_environments(env_hash, arch);

ALTER TABLE vms ADD COLUMN project_key TEXT NOT NULL DEFAULT '';
ALTER TABLE vms ADD COLUMN env_hash TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_vms_project_key ON vms(owner_id, project_key) WHERE project_key != '';

-- +goose Down
DROP INDEX IF EXISTS idx_vms_project_key;
ALTER TABLE vms DROP COLUMN env_hash;
ALTER TABLE vms DROP COLUMN project_key;

DROP INDEX IF EXISTS idx_project_envs_hash_arch;
DROP INDEX IF EXISTS idx_project_envs_owner_used;
DROP TABLE IF EXISTS project_environments;
