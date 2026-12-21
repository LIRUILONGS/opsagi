-- +goose Up
ALTER TABLE flows ADD COLUMN alert_context JSONB NOT NULL DEFAULT '{}'::jsonb;

CREATE INDEX flows_alert_context_incident_idx ON flows ((alert_context->>'incident_id'))
    WHERE alert_context <> '{}'::jsonb;

-- +goose Down
DROP INDEX flows_alert_context_incident_idx;
ALTER TABLE flows DROP COLUMN alert_context;
