-- +goose Up

CREATE TABLE IF NOT EXISTS rv_sequence (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    value INTEGER NOT NULL DEFAULT 0
);

INSERT OR IGNORE INTO rv_sequence (id, value) VALUES (1, 0);

CREATE TABLE IF NOT EXISTS resources (
    kind TEXT NOT NULL,
    id TEXT NOT NULL,
    tenant_id TEXT NOT NULL,
    name TEXT NOT NULL,
    node_id TEXT NOT NULL DEFAULT '',
    phase TEXT NOT NULL DEFAULT '',
    generation INTEGER NOT NULL DEFAULT 1,
    resource_version INTEGER NOT NULL,
    labels_json TEXT NOT NULL DEFAULT '{}',
    annotations_json TEXT NOT NULL DEFAULT '{}',
    finalizers_json TEXT NOT NULL DEFAULT '[]',
    deletion_time TEXT,
    spec_json TEXT NOT NULL DEFAULT '{}',
    binding_json TEXT,
    status_json TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (kind, id)
);

CREATE INDEX IF NOT EXISTS idx_resources_kind_tenant
    ON resources(kind, tenant_id);

CREATE INDEX IF NOT EXISTS idx_resources_kind_node
    ON resources(kind, node_id);

CREATE UNIQUE INDEX IF NOT EXISTS idx_resources_kind_tenant_name_active
    ON resources(kind, tenant_id, name)
    WHERE deletion_time IS NULL AND name != '';

CREATE INDEX IF NOT EXISTS idx_resources_kind_rv
    ON resources(kind, resource_version);

CREATE TABLE IF NOT EXISTS resource_events (
    rv INTEGER PRIMARY KEY,
    event_type TEXT NOT NULL,
    kind TEXT NOT NULL,
    object_id TEXT NOT NULL,
    tenant_id TEXT NOT NULL,
    node_id TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_resource_events_kind_rv
    ON resource_events(kind, rv);

CREATE INDEX IF NOT EXISTS idx_resource_events_node_rv
    ON resource_events(node_id, rv);

CREATE TABLE IF NOT EXISTS audit_events (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    action TEXT NOT NULL,
    resource_kind TEXT NOT NULL,
    resource_id TEXT NOT NULL,
    result TEXT NOT NULL,
    details_json TEXT NOT NULL DEFAULT '{}',
    remote_addr TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_audit_events_tenant_created
    ON audit_events(tenant_id, created_at DESC);

CREATE TABLE IF NOT EXISTS auth_sessions (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL,
    tenant_id TEXT NOT NULL,
    token_hash TEXT NOT NULL UNIQUE,
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_auth_sessions_user
    ON auth_sessions(user_id);

CREATE TABLE IF NOT EXISTS revoked_tokens (
    token_hash TEXT PRIMARY KEY,
    expires_at TEXT NOT NULL,
    revoked_at TEXT NOT NULL
);

-- +goose Down

DROP TABLE IF EXISTS revoked_tokens;
DROP TABLE IF EXISTS auth_sessions;
DROP TABLE IF EXISTS audit_events;
DROP TABLE IF EXISTS resource_events;
DROP TABLE IF EXISTS resources;
DROP TABLE IF EXISTS rv_sequence;
