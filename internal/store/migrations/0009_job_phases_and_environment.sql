-- +goose Up
ALTER TABLE jobs ADD COLUMN environment_json TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN base_image TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN template_id TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN env_setup_duration_ms INTEGER NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN execution_duration_ms INTEGER NOT NULL DEFAULT 0;
ALTER TABLE jobs ADD COLUMN failure_phase TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS job_phases (
    id TEXT PRIMARY KEY,
    job_id TEXT NOT NULL,
    phase TEXT NOT NULL,
    step_index INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL,
    exit_code INTEGER NOT NULL DEFAULT 0,
    duration_ms INTEGER NOT NULL DEFAULT 0,
    error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL,
    completed_at TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_job_phases_job_id ON job_phases(job_id, step_index);

-- +goose Down
DROP INDEX IF EXISTS idx_job_phases_job_id;
DROP TABLE IF EXISTS job_phases;
ALTER TABLE jobs DROP COLUMN failure_phase;
ALTER TABLE jobs DROP COLUMN execution_duration_ms;
ALTER TABLE jobs DROP COLUMN env_setup_duration_ms;
ALTER TABLE jobs DROP COLUMN template_id;
ALTER TABLE jobs DROP COLUMN base_image;
ALTER TABLE jobs DROP COLUMN environment_json;
