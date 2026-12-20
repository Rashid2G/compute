-- +goose Up
CREATE TABLE IF NOT EXISTS node_invites (
    id TEXT PRIMARY KEY,
    token_hash TEXT NOT NULL UNIQUE,
    token_prefix TEXT NOT NULL,
    name TEXT NOT NULL DEFAULT '',
    pool_id TEXT NOT NULL DEFAULT 'default',
    labels_json TEXT NOT NULL DEFAULT '{}',
    runtimes_json TEXT NOT NULL DEFAULT '["auto"]',
    reusable INTEGER NOT NULL DEFAULT 0,
    max_uses INTEGER NOT NULL DEFAULT 1,
    use_count INTEGER NOT NULL DEFAULT 0,
    created_by TEXT NOT NULL DEFAULT '',
    expires_at TIMESTAMP NOT NULL,
    revoked_at TIMESTAMP,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_node_invites_expires ON node_invites(expires_at);

ALTER TABLE worker_nodes ADD COLUMN runtimes_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE worker_nodes ADD COLUMN protocol_version INTEGER NOT NULL DEFAULT 1;
ALTER TABLE worker_nodes ADD COLUMN features_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE worker_nodes ADD COLUMN credential_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE worker_nodes ADD COLUMN wg_public_key TEXT NOT NULL DEFAULT '';
ALTER TABLE worker_nodes ADD COLUMN wg_endpoint TEXT NOT NULL DEFAULT '';
ALTER TABLE worker_nodes ADD COLUMN wg_mesh_ip TEXT NOT NULL DEFAULT '';
ALTER TABLE worker_nodes ADD COLUMN revoked_at TIMESTAMP;
CREATE UNIQUE INDEX IF NOT EXISTS idx_worker_nodes_credential_hash ON worker_nodes(credential_hash) WHERE credential_hash != '';

-- +goose Down
DROP INDEX IF EXISTS idx_worker_nodes_credential_hash;
ALTER TABLE worker_nodes DROP COLUMN revoked_at;
ALTER TABLE worker_nodes DROP COLUMN wg_mesh_ip;
ALTER TABLE worker_nodes DROP COLUMN wg_endpoint;
ALTER TABLE worker_nodes DROP COLUMN wg_public_key;
ALTER TABLE worker_nodes DROP COLUMN credential_hash;
ALTER TABLE worker_nodes DROP COLUMN features_json;
ALTER TABLE worker_nodes DROP COLUMN protocol_version;
ALTER TABLE worker_nodes DROP COLUMN runtimes_json;

DROP INDEX IF EXISTS idx_node_invites_expires;
DROP TABLE IF EXISTS node_invites;
