-- +goose Up
ALTER TABLE worker_nodes ADD COLUMN desired_runtimes_json TEXT NOT NULL DEFAULT '[]';
ALTER TABLE worker_nodes ADD COLUMN auto_provision INTEGER NOT NULL DEFAULT 0;
ALTER TABLE node_invites ADD COLUMN auto_provision INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE node_invites DROP COLUMN auto_provision;
ALTER TABLE worker_nodes DROP COLUMN auto_provision;
ALTER TABLE worker_nodes DROP COLUMN desired_runtimes_json;
