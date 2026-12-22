-- +goose Up
CREATE INDEX IF NOT EXISTS idx_vms_worker_id ON vms(worker_id);
CREATE INDEX IF NOT EXISTS idx_vms_worker_status ON vms(worker_id, status);

-- +goose Down
DROP INDEX IF EXISTS idx_vms_worker_status;
DROP INDEX IF EXISTS idx_vms_worker_id;
