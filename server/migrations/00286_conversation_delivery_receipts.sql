-- +goose Up
-- Client application metadata, not read status. Keep at most one current
-- slot per Task and supported surface; expire it with observability retention.
CREATE TABLE conversation_delivery_receipts (
  task_id text NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
  surface text NOT NULL CHECK (surface IN ('pc', 'ios')),
  task_revision bigint NOT NULL CHECK (task_revision >= 0),
  message_id text NOT NULL REFERENCES conversation_messages(id) ON DELETE CASCADE,
  applied_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id, surface)
);
CREATE INDEX conversation_delivery_receipts_retention
  ON conversation_delivery_receipts (applied_at, task_id, surface);

-- +goose Down
DROP TABLE conversation_delivery_receipts;
