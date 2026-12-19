-- +goose NO TRANSACTION
-- +goose Up
-- Migration 0005: Consolidate schema onto Goose, add VM runtimes and networks, retire unused 0001 shadow tables

PRAGMA foreign_keys = OFF;
BEGIN TRANSACTION;

-- ===== 1. Retire Unused 0001 Shadow Tables =====
DROP TABLE IF EXISTS ip_allocations;
DROP TABLE IF EXISTS instance_secrets;
DROP TABLE IF EXISTS snapshots;
DROP TABLE IF EXISTS instances;
DROP TABLE IF EXISTS vpcs;
DROP TABLE IF EXISTS node_join_tokens;

-- ===== 2. Extend vms with Runtime and Network Columns =====
ALTER TABLE vms ADD COLUMN runtime TEXT NOT NULL DEFAULT 'firecracker';
ALTER TABLE vms ADD COLUMN runtime_config_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE vms ADD COLUMN network_id TEXT NOT NULL DEFAULT '';

-- Backfill empty internal_id values before enforcing partial uniqueness.
UPDATE vms SET internal_id = id WHERE internal_id = '';

CREATE UNIQUE INDEX IF NOT EXISTS idx_vms_internal_id_unique ON vms(internal_id) WHERE internal_id != '';
CREATE INDEX IF NOT EXISTS idx_vms_runtime ON vms(runtime);
CREATE INDEX IF NOT EXISTS idx_vms_network_id ON vms(network_id);

-- ===== 3. Ensure All Indexes and Triggers Previously in internal/db/store.go:initSchema() =====
CREATE INDEX IF NOT EXISTS idx_vms_internal_id ON vms(internal_id);
CREATE INDEX IF NOT EXISTS idx_vms_id ON vms(id);
CREATE INDEX IF NOT EXISTS idx_vms_name ON vms(name);
CREATE INDEX IF NOT EXISTS idx_vms_owner ON vms(owner_id);
CREATE INDEX IF NOT EXISTS idx_vms_owner_name ON vms(owner_id, name);
CREATE INDEX IF NOT EXISTS idx_vms_status ON vms(status);
CREATE INDEX IF NOT EXISTS idx_vms_ip ON vms(ip_address);
CREATE INDEX IF NOT EXISTS idx_vms_public_ip ON vms(public_ip);
CREATE INDEX IF NOT EXISTS idx_vms_protected ON vms(protected);

-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS trg_prevent_protected_vm_delete
BEFORE DELETE ON vms
FOR EACH ROW
WHEN OLD.protected = 1
BEGIN
  SELECT RAISE(ABORT, 'item is protected against deletion');
END;
-- +goose StatementEnd

CREATE INDEX IF NOT EXISTS idx_templates_internal_id ON templates(internal_id);
CREATE INDEX IF NOT EXISTS idx_templates_id ON templates(id);
CREATE INDEX IF NOT EXISTS idx_templates_name ON templates(name);
CREATE INDEX IF NOT EXISTS idx_templates_owner ON templates(owner_id);

CREATE INDEX IF NOT EXISTS idx_jobs_queue ON jobs(state, priority, queued_at);
CREATE INDEX IF NOT EXISTS idx_github_connections_owner ON github_connections(owner_id);
CREATE INDEX IF NOT EXISTS idx_github_connections_repo_url ON github_connections(repo_url);
CREATE INDEX IF NOT EXISTS idx_workers_pool_status ON worker_nodes(pool_id, status);
CREATE INDEX IF NOT EXISTS idx_job_logs_job_seq ON job_logs(job_id, seq);
CREATE INDEX IF NOT EXISTS idx_volumes_status ON volumes(status);
CREATE INDEX IF NOT EXISTS idx_volumes_owner ON volumes(owner_id);
CREATE INDEX IF NOT EXISTS idx_audit_events_ts ON audit_events(timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_operations_owner_created ON operations(owner_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_operations_status ON operations(status);
CREATE INDEX IF NOT EXISTS idx_operations_task ON operations(task_id);
CREATE INDEX IF NOT EXISTS idx_operations_target ON operations(target_id);
CREATE INDEX IF NOT EXISTS idx_task_records_owner ON task_records(owner_id, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_port_forwards_vm ON port_forwards(vm_id);
CREATE INDEX IF NOT EXISTS idx_port_forwards_owner ON port_forwards(owner_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_port_forwards_host_port ON port_forwards(host_port) WHERE host_port > 0;
CREATE INDEX IF NOT EXISTS idx_environments_owner ON environments(owner_id);
CREATE INDEX IF NOT EXISTS idx_environments_owner_name ON environments(owner_id, name);

-- ===== 4. Create Networks and IP Allocations Tables =====
CREATE TABLE IF NOT EXISTS networks (
  id          TEXT PRIMARY KEY,
  owner_id    TEXT NOT NULL DEFAULT '',
  name        TEXT NOT NULL,
  cidr        TEXT NOT NULL UNIQUE,
  gateway_ip  TEXT NOT NULL,
  vni         INTEGER NOT NULL UNIQUE,
  egress_mode TEXT NOT NULL DEFAULT 'nat' CHECK (egress_mode IN ('nat', 'none')),
  dns_enabled INTEGER NOT NULL DEFAULT 1,
  created_at  TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at  TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  UNIQUE (owner_id, name)
);
CREATE INDEX IF NOT EXISTS idx_networks_owner ON networks(owner_id);

CREATE TABLE IF NOT EXISTS network_ip_allocations (
  id         TEXT PRIMARY KEY,
  network_id TEXT NOT NULL REFERENCES networks(id) ON DELETE CASCADE,
  ip         TEXT NOT NULL,
  vm_id      TEXT NOT NULL UNIQUE,
  mac        TEXT NOT NULL UNIQUE,
  node_id    TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  UNIQUE (network_id, ip)
);
CREATE INDEX IF NOT EXISTS idx_network_ip_allocations_network ON network_ip_allocations(network_id);
CREATE INDEX IF NOT EXISTS idx_network_ip_allocations_node ON network_ip_allocations(node_id);

-- ===== 5. Recreate images with microvm kind, runtime, source_uri, and format =====
CREATE TABLE images_v3 (
  id              TEXT PRIMARY KEY,
  internal_id     TEXT NOT NULL DEFAULT '',
  owner_id        TEXT DEFAULT 'default',
  kind            TEXT NOT NULL DEFAULT 'vm' CHECK (kind IN ('microvm', 'vm', 'oci')),
  name            TEXT NOT NULL,
  os_family       TEXT DEFAULT 'unknown',
  arch            TEXT NOT NULL DEFAULT 'amd64',
  kernel_id       TEXT DEFAULT '',
  rootfs_sha256   TEXT DEFAULT '',
  oci_digest      TEXT DEFAULT '',
  oci_config_json TEXT DEFAULT '',
  size_bytes      INTEGER NOT NULL DEFAULT 0,
  min_disk_mb     INTEGER NOT NULL DEFAULT 1024,
  status          TEXT NOT NULL DEFAULT 'ready',
  description     TEXT NOT NULL DEFAULT '',
  base_image      TEXT NOT NULL DEFAULT '',
  packages        TEXT NOT NULL DEFAULT '[]',
  rootfs_path     TEXT NOT NULL DEFAULT '',
  kernel_path     TEXT NOT NULL DEFAULT '',
  size_mb         INTEGER NOT NULL DEFAULT 0,
  error_message   TEXT DEFAULT '',
  runtime         TEXT NOT NULL DEFAULT 'firecracker',
  source_uri      TEXT NOT NULL DEFAULT '',
  format          TEXT NOT NULL DEFAULT 'ext4',
  created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

INSERT INTO images_v3 (
  id, internal_id, owner_id, kind, name, os_family, arch, kernel_id,
  rootfs_sha256, oci_digest, oci_config_json, size_bytes, min_disk_mb,
  status, description, base_image, packages, rootfs_path, kernel_path,
  size_mb, error_message, created_at, updated_at
)
SELECT
  id, internal_id, owner_id, kind, name, os_family, arch, kernel_id,
  rootfs_sha256, oci_digest, oci_config_json, size_bytes, min_disk_mb,
  status, description, base_image, packages, rootfs_path, kernel_path,
  size_mb, error_message, created_at, updated_at
FROM images;

DROP TABLE images;
ALTER TABLE images_v3 RENAME TO images;

CREATE INDEX IF NOT EXISTS idx_images_internal_id ON images(internal_id);
CREATE INDEX IF NOT EXISTS idx_images_id ON images(id);
CREATE INDEX IF NOT EXISTS idx_images_name ON images(name);
CREATE INDEX IF NOT EXISTS idx_images_owner ON images(owner_id);
CREATE INDEX IF NOT EXISTS idx_images_runtime ON images(runtime);

COMMIT;
PRAGMA foreign_keys = ON;

-- +goose Down
PRAGMA foreign_keys = OFF;
BEGIN TRANSACTION;

-- Revert images table to 0003 shape
CREATE TABLE images_v2 (
  id              TEXT PRIMARY KEY,
  internal_id     TEXT NOT NULL DEFAULT '',
  owner_id        TEXT DEFAULT 'default',
  kind            TEXT NOT NULL DEFAULT 'vm' CHECK (kind IN ('vm', 'oci')),
  name            TEXT NOT NULL,
  os_family       TEXT DEFAULT 'unknown',
  arch            TEXT NOT NULL DEFAULT 'amd64',
  kernel_id       TEXT DEFAULT '',
  rootfs_sha256   TEXT DEFAULT '',
  oci_digest      TEXT DEFAULT '',
  oci_config_json TEXT DEFAULT '',
  size_bytes      INTEGER NOT NULL DEFAULT 0,
  min_disk_mb     INTEGER NOT NULL DEFAULT 1024,
  status          TEXT NOT NULL DEFAULT 'ready',
  description     TEXT NOT NULL DEFAULT '',
  base_image      TEXT NOT NULL DEFAULT '',
  packages        TEXT NOT NULL DEFAULT '[]',
  rootfs_path     TEXT NOT NULL DEFAULT '',
  kernel_path     TEXT NOT NULL DEFAULT '',
  size_mb         INTEGER NOT NULL DEFAULT 0,
  error_message   TEXT DEFAULT '',
  created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

INSERT INTO images_v2 (
  id, internal_id, owner_id, kind, name, os_family, arch, kernel_id,
  rootfs_sha256, oci_digest, oci_config_json, size_bytes, min_disk_mb,
  status, description, base_image, packages, rootfs_path, kernel_path,
  size_mb, error_message, created_at, updated_at
)
SELECT
  id, internal_id, owner_id,
  CASE WHEN kind = 'microvm' THEN 'vm' ELSE kind END,
  name, os_family, arch, kernel_id,
  rootfs_sha256, oci_digest, oci_config_json, size_bytes, min_disk_mb,
  status, description, base_image, packages, rootfs_path, kernel_path,
  size_mb, error_message, created_at, updated_at
FROM images;

DROP TABLE images;
ALTER TABLE images_v2 RENAME TO images;

CREATE INDEX IF NOT EXISTS idx_images_internal_id ON images(internal_id);
CREATE INDEX IF NOT EXISTS idx_images_id ON images(id);
CREATE INDEX IF NOT EXISTS idx_images_name ON images(name);
CREATE INDEX IF NOT EXISTS idx_images_owner ON images(owner_id);

-- Drop networks tables
DROP TABLE IF EXISTS network_ip_allocations;
DROP TABLE IF EXISTS networks;

-- Drop new vms indexes and columns
DROP INDEX IF EXISTS idx_vms_network_id;
DROP INDEX IF EXISTS idx_vms_runtime;
DROP INDEX IF EXISTS idx_vms_internal_id_unique;
ALTER TABLE vms DROP COLUMN network_id;
ALTER TABLE vms DROP COLUMN runtime_config_json;
ALTER TABLE vms DROP COLUMN runtime;

-- Recreate retired 0001 tables (empty)
CREATE TABLE IF NOT EXISTS node_join_tokens (
  id           TEXT PRIMARY KEY,
  token_hash   BLOB NOT NULL UNIQUE,
  created_by   TEXT NOT NULL REFERENCES users(id),
  expires_at   INTEGER NOT NULL,
  used_at      INTEGER,
  used_by_node TEXT
);

CREATE TABLE IF NOT EXISTS vpcs (
  id         TEXT PRIMARY KEY,
  owner_id   TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  name       TEXT NOT NULL,
  cidr       TEXT NOT NULL,
  vni        INTEGER NOT NULL UNIQUE,
  is_default INTEGER NOT NULL DEFAULT 0,
  egress     TEXT NOT NULL DEFAULT 'nat' CHECK (egress IN ('nat','none')),
  created_at INTEGER NOT NULL,
  revision   INTEGER NOT NULL DEFAULT 1,
  UNIQUE (owner_id, name)
);

CREATE TABLE IF NOT EXISTS instances (
  id               TEXT PRIMARY KEY,
  owner_id         TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  name             TEXT NOT NULL,
  kind             TEXT NOT NULL CHECK (kind IN ('vm','container')),
  image_id         TEXT NOT NULL REFERENCES images(id),
  template_id      TEXT REFERENCES templates(id) ON DELETE SET NULL,
  vcpus            INTEGER NOT NULL,
  memory_mb        INTEGER NOT NULL,
  node_id          TEXT REFERENCES nodes(id),
  vpc_id           TEXT NOT NULL REFERENCES vpcs(id),
  desired_state    TEXT NOT NULL CHECK (desired_state IN ('running','stopped','suspended','deleted')),
  state            TEXT NOT NULL,
  state_reason     TEXT NOT NULL DEFAULT '',
  idle_policy_json TEXT NOT NULL DEFAULT '{"mode":"none"}',
  ports_json       TEXT NOT NULL DEFAULT '[]',
  env_json         TEXT NOT NULL DEFAULT '{}',
  cmd_json         TEXT,
  restart_policy   TEXT NOT NULL DEFAULT 'no' CHECK (restart_policy IN ('no','on-failure','always')),
  last_active_at   INTEGER,
  started_at       INTEGER,
  created_at       INTEGER NOT NULL,
  updated_at       INTEGER NOT NULL,
  revision         INTEGER NOT NULL DEFAULT 1,
  UNIQUE (owner_id, name)
);
CREATE INDEX IF NOT EXISTS idx_instances_owner_state ON instances(owner_id, state);
CREATE INDEX IF NOT EXISTS idx_instances_node ON instances(node_id);

CREATE TABLE IF NOT EXISTS ip_allocations (
  vpc_id      TEXT NOT NULL REFERENCES vpcs(id) ON DELETE CASCADE,
  ip          TEXT NOT NULL,
  instance_id TEXT UNIQUE REFERENCES instances(id) ON DELETE CASCADE,
  mac         TEXT NOT NULL UNIQUE,
  PRIMARY KEY (vpc_id, ip)
);

CREATE TABLE IF NOT EXISTS instance_secrets (
  id          TEXT PRIMARY KEY,
  instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
  name        TEXT NOT NULL,
  kind        TEXT NOT NULL CHECK (kind IN ('env','file')),
  value_enc   BLOB NOT NULL,
  UNIQUE (instance_id, name)
);

CREATE TABLE IF NOT EXISTS snapshots (
  id          TEXT PRIMARY KEY,
  owner_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  instance_id TEXT REFERENCES instances(id) ON DELETE CASCADE,
  node_id     TEXT NOT NULL REFERENCES nodes(id),
  kind        TEXT NOT NULL CHECK (kind IN ('suspend','disk')),
  name        TEXT NOT NULL DEFAULT '',
  mem_bytes   INTEGER NOT NULL DEFAULT 0,
  disk_bytes  INTEGER NOT NULL DEFAULT 0,
  status      TEXT NOT NULL CHECK (status IN ('creating','ready','failed')),
  created_at  INTEGER NOT NULL
);

COMMIT;
PRAGMA foreign_keys = ON;
