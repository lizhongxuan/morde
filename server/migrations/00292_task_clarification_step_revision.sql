-- +goose Up
-- Clarification source and waiting steps can belong to a Task revision without
-- claiming an Agent tool call. Keep the existing complete tool identity branch.
ALTER TABLE task_steps
  DROP CONSTRAINT task_steps_tool_call_identity_check,
  ADD CONSTRAINT task_steps_tool_call_identity_check CHECK (
    (agent_session_id IS NULL AND tool_call_key IS NULL AND tool_name IS NULL AND request_digest IS NULL
      AND (task_revision IS NULL OR kind IN ('model', 'verification', 'clarification')))
    OR (agent_session_id IS NOT NULL AND task_revision IS NOT NULL AND tool_call_key IS NOT NULL AND tool_name IS NOT NULL AND request_digest IS NOT NULL)
  );

-- +goose Down
-- Fail if revision-bound neutral steps exist rather than erasing their revision.
ALTER TABLE task_steps
  DROP CONSTRAINT task_steps_tool_call_identity_check,
  ADD CONSTRAINT task_steps_tool_call_identity_check CHECK (
    (agent_session_id IS NULL AND task_revision IS NULL AND tool_call_key IS NULL AND tool_name IS NULL AND request_digest IS NULL)
    OR (agent_session_id IS NOT NULL AND task_revision IS NOT NULL AND tool_call_key IS NOT NULL AND tool_name IS NOT NULL AND request_digest IS NOT NULL)
  );
