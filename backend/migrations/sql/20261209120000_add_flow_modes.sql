-- +goose Up
ALTER TABLE flows ADD COLUMN requested_mode TEXT NOT NULL DEFAULT 'hitl'
    CONSTRAINT flows_requested_mode_check CHECK (requested_mode IN ('hitl', 'autonomous'));
ALTER TABLE flows ADD COLUMN effective_mode TEXT NOT NULL DEFAULT 'hitl'
    CONSTRAINT flows_effective_mode_check CHECK (effective_mode IN ('hitl', 'autonomous'));
ALTER TABLE flows ADD COLUMN mode_reason TEXT NOT NULL DEFAULT '';

CREATE TABLE flow_mode_transitions (
    id         BIGSERIAL PRIMARY KEY,
    flow_id    BIGINT NOT NULL REFERENCES flows (id) ON DELETE CASCADE,
    from_mode  TEXT NOT NULL CHECK (from_mode IN ('hitl', 'autonomous')),
    to_mode    TEXT NOT NULL CHECK (to_mode IN ('hitl', 'autonomous')),
    reason     TEXT NOT NULL DEFAULT '',
    actor      TEXT NOT NULL DEFAULT 'system',
    evidence   JSONB NOT NULL DEFAULT '{}'::jsonb,
    budget     JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX flow_mode_transitions_flow_idx ON flow_mode_transitions (flow_id, created_at DESC);

-- +goose Down
DROP TABLE flow_mode_transitions;
ALTER TABLE flows DROP CONSTRAINT flows_effective_mode_check;
ALTER TABLE flows DROP CONSTRAINT flows_requested_mode_check;
ALTER TABLE flows DROP COLUMN mode_reason;
ALTER TABLE flows DROP COLUMN effective_mode;
ALTER TABLE flows DROP COLUMN requested_mode;