-- +goose Up
ALTER TABLE task_pending_requests
  ADD COLUMN blocked_step_tool_name text NOT NULL DEFAULT '',
  ADD COLUMN blocked_step_request_digest bytea NOT NULL DEFAULT ''::bytea;

UPDATE task_pending_requests
SET blocked_step_tool_name=tool_name, blocked_step_request_digest=request_hash
WHERE wait_scope='step';

ALTER TABLE task_pending_requests ADD CONSTRAINT task_pending_requests_step_call_identity_check CHECK (
  (wait_scope='whole' AND blocked_step_tool_name='' AND octet_length(blocked_step_request_digest)=0)
  OR (wait_scope='step' AND char_length(blocked_step_tool_name) BETWEEN 1 AND 128
    AND octet_length(blocked_step_request_digest)=32)
);

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM task_pending_requests WHERE wait_scope='step'
             AND (blocked_step_tool_name<>tool_name OR blocked_step_request_digest<>request_hash)) THEN
    RAISE EXCEPTION 'cannot discard distinct blocked Task call identities';
  END IF;
END
$$;
-- +goose StatementEnd
ALTER TABLE task_pending_requests
  DROP CONSTRAINT task_pending_requests_step_call_identity_check,
  DROP COLUMN blocked_step_tool_name,
  DROP COLUMN blocked_step_request_digest;
