-- +goose Up
-- Old Portal instances must be stopped before this migration. The locks also
-- wait for any prior writers while the initial installation state is recorded.
LOCK TABLE users, tasks, hosts, model_connections, mcp_connectors,
  mcp_connector_oauth_flows, task_agent_checkpoints, task_step_details,
  task_model_call_responses, task_validation_review_model_responses,
  task_terminal_delivery_outbox, task_step_output_capture_pages,
  ios_push_devices, conversation_coordinator_checkpoint_pages,
  conversation_summary_versions, conversation_compaction_operations,
  task_operations, task_mcp_connector_operations, task_operation_result_key_guard
  IN SHARE MODE;

CREATE TABLE task_operation_result_key_bootstrap (
  singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
  state text NOT NULL CHECK (state IN ('fresh', 'unverified', 'verified')),
  verification_ciphertext bytea,
  CHECK ((state = 'verified' AND verification_ciphertext IS NOT NULL
          AND octet_length(verification_ciphertext) = 28)
      OR (state <> 'verified' AND verification_ciphertext IS NULL))
);

-- This records an empty installation, not proof that a prior key is correct.
INSERT INTO task_operation_result_key_bootstrap(singleton, state)
SELECT true, CASE WHEN
  NOT EXISTS (SELECT 1 FROM users)
  AND NOT EXISTS (SELECT 1 FROM tasks)
  AND NOT EXISTS (SELECT 1 FROM hosts)
  AND NOT EXISTS (SELECT 1 FROM model_connections)
  AND NOT EXISTS (SELECT 1 FROM mcp_connectors WHERE credential_cipher IS NOT NULL)
  AND NOT EXISTS (SELECT 1 FROM mcp_connector_oauth_flows)
  AND NOT EXISTS (SELECT 1 FROM task_agent_checkpoints)
  AND NOT EXISTS (SELECT 1 FROM task_step_details)
  AND NOT EXISTS (SELECT 1 FROM task_model_call_responses)
  AND NOT EXISTS (SELECT 1 FROM task_validation_review_model_responses)
  AND NOT EXISTS (SELECT 1 FROM task_terminal_delivery_outbox WHERE response_ciphertext IS NOT NULL)
  AND NOT EXISTS (SELECT 1 FROM task_step_output_capture_pages)
  AND NOT EXISTS (SELECT 1 FROM ios_push_devices)
  AND NOT EXISTS (SELECT 1 FROM conversation_coordinator_checkpoint_pages)
  AND NOT EXISTS (SELECT 1 FROM conversation_summary_versions)
  AND NOT EXISTS (SELECT 1 FROM conversation_compaction_operations WHERE octet_length(response_ciphertext) > 0)
  AND NOT EXISTS (SELECT 1 FROM task_operations)
  AND NOT EXISTS (SELECT 1 FROM task_mcp_connector_operations)
  AND NOT EXISTS (SELECT 1 FROM task_operation_result_key_guard)
THEN 'fresh' ELSE 'unverified' END;

-- +goose Down
DROP TABLE task_operation_result_key_bootstrap;
