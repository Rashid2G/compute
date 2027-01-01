-- +goose Up

ALTER TABLE resource_events ADD COLUMN prev_node_id TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_resource_events_prev_node_rv
    ON resource_events(prev_node_id, rv);

-- +goose Down

DROP INDEX IF EXISTS idx_resource_events_prev_node_rv;
