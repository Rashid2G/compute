-- +goose Up
ALTER TABLE vms ADD COLUMN pending_migration_worker_id TEXT NOT NULL DEFAULT '';
ALTER TABLE vms ADD COLUMN pending_migration_pool_id TEXT NOT NULL DEFAULT '';
ALTER TABLE vms ADD COLUMN pending_migration_requested_at TIMESTAMP;

-- +goose Down
ALTER TABLE vms DROP COLUMN pending_migration_requested_at;
ALTER TABLE vms DROP COLUMN pending_migration_pool_id;
ALTER TABLE vms DROP COLUMN pending_migration_worker_id;
