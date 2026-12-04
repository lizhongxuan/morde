-- +goose Up
ALTER TABLE task_pending_requests
  ADD COLUMN wait_scope text NOT NULL DEFAULT 'whole',
  ADD COLUMN blocked_step_id text,
  ADD COLUMN operation_key text NOT NULL DEFAULT '' CHECK (char_length(operation_key) <= 512),
  ADD COLUMN operation_id text NOT NULL DEFAULT '' CHECK (char_length(operation_id) <= 128),
  ADD COLUMN resolution_ack_at timestamptz,
  ADD COLUMN resolution_checkpoint_through bigint,
  ADD COLUMN resolution_checkpoint_digest bytea,
  ADD CONSTRAINT task_pending_requests_blocked_step_fkey
    FOREIGN KEY (task_id, blocked_step_id) REFERENCES task_steps(task_id, id) ON DELETE CASCADE,
  ADD CONSTRAINT task_pending_requests_wait_scope_check CHECK (
    (wait_scope = 'whole' AND blocked_step_id IS NULL)
    OR (wait_scope = 'step' AND blocked_step_id IS NOT NULL AND task_revision IS NOT NULL
      AND operation_key <> '' AND char_length(operation_key) <= 512)
  ),
  ADD CONSTRAINT task_pending_requests_resolution_ack_check CHECK (
    (resolution_ack_at IS NULL AND resolution_checkpoint_through IS NULL AND resolution_checkpoint_digest IS NULL)
    OR (resolution_ack_at IS NOT NULL AND resolution_checkpoint_through >= 0
      AND octet_length(resolution_checkpoint_digest) = 32)
  );

CREATE INDEX task_pending_requests_resolution_outbox
  ON task_pending_requests(task_id, task_revision, version)
  WHERE wait_scope = 'step' AND resolution_ack_at IS NULL AND status IN ('approved', 'rejected', 'expired');

ALTER TABLE task_clarification_requests
  ADD COLUMN wait_scope text NOT NULL DEFAULT 'whole',
  ADD COLUMN task_revision bigint CHECK (task_revision IS NULL OR task_revision >= 0),
  ADD COLUMN blocked_step_id text,
  ADD COLUMN tool_name text NOT NULL DEFAULT '' CHECK (char_length(tool_name) <= 128),
  ADD COLUMN request_hash bytea NOT NULL DEFAULT ''::bytea CHECK (octet_length(request_hash) IN (0, 32)),
  ADD COLUMN operation_key text NOT NULL DEFAULT '' CHECK (char_length(operation_key) <= 512),
  ADD COLUMN operation_id text NOT NULL DEFAULT '' CHECK (char_length(operation_id) <= 128),
  ADD COLUMN resolution_ack_at timestamptz,
  ADD COLUMN resolution_checkpoint_through bigint,
  ADD COLUMN resolution_checkpoint_digest bytea,
  ADD CONSTRAINT task_clarification_requests_blocked_step_fkey
    FOREIGN KEY (task_id, blocked_step_id) REFERENCES task_steps(task_id, id) ON DELETE CASCADE,
  ADD CONSTRAINT task_clarification_requests_wait_scope_check CHECK (
    (wait_scope = 'whole' AND blocked_step_id IS NULL)
    OR (wait_scope = 'step' AND blocked_step_id IS NOT NULL AND task_revision IS NOT NULL
      AND tool_name <> '' AND request_hash IS NOT NULL AND octet_length(request_hash) = 32
      AND operation_key <> '')
  ),
  ADD CONSTRAINT task_clarification_requests_resolution_ack_check CHECK (
    (resolution_ack_at IS NULL AND resolution_checkpoint_through IS NULL AND resolution_checkpoint_digest IS NULL)
    OR (resolution_ack_at IS NOT NULL AND resolution_checkpoint_through >= 0
      AND octet_length(resolution_checkpoint_digest) = 32)
  );

CREATE INDEX task_clarification_requests_resolution_outbox
  ON task_clarification_requests(task_id, task_revision, version)
  WHERE wait_scope = 'step' AND resolution_ack_at IS NULL AND status = 'answered';

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM task_pending_requests WHERE wait_scope = 'step' OR resolution_ack_at IS NOT NULL)
     OR EXISTS (SELECT 1 FROM task_clarification_requests WHERE wait_scope = 'step' OR resolution_ack_at IS NOT NULL) THEN
    RAISE EXCEPTION 'cannot remove persisted deferred Task user gates or their resolution receipts';
  END IF;
END
$$;
-- +goose StatementEnd

DROP INDEX task_clarification_requests_resolution_outbox;
ALTER TABLE task_clarification_requests
  DROP CONSTRAINT task_clarification_requests_resolution_ack_check,
  DROP CONSTRAINT task_clarification_requests_wait_scope_check,
  DROP CONSTRAINT task_clarification_requests_blocked_step_fkey,
  DROP COLUMN resolution_checkpoint_digest,
  DROP COLUMN resolution_checkpoint_through,
  DROP COLUMN resolution_ack_at,
  DROP COLUMN operation_id,
  DROP COLUMN operation_key,
  DROP COLUMN request_hash,
  DROP COLUMN tool_name,
  DROP COLUMN blocked_step_id,
  DROP COLUMN task_revision,
  DROP COLUMN wait_scope;

DROP INDEX task_pending_requests_resolution_outbox;
ALTER TABLE task_pending_requests
  DROP CONSTRAINT task_pending_requests_resolution_ack_check,
  DROP CONSTRAINT task_pending_requests_wait_scope_check,
  DROP CONSTRAINT task_pending_requests_blocked_step_fkey,
  DROP COLUMN resolution_checkpoint_digest,
  DROP COLUMN resolution_checkpoint_through,
  DROP COLUMN resolution_ack_at,
  DROP COLUMN operation_id,
  DROP COLUMN operation_key,
  DROP COLUMN blocked_step_id,
  DROP COLUMN wait_scope;
