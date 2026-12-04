-- +goose Up
ALTER TABLE task_model_recovery_schedules
  ADD COLUMN attempt integer NOT NULL DEFAULT 1 CHECK (attempt BETWEEN 1 AND 2),
  ADD COLUMN failed_ledger_call_id text,
  ADD COLUMN resume_checkpoint_through_seq bigint,
  ADD COLUMN resume_checkpoint_digest bytea;
UPDATE task_model_recovery_schedules SET failed_ledger_call_id=failed_call_id,
  resume_checkpoint_through_seq=checkpoint_through_seq,resume_checkpoint_digest=checkpoint_digest;
ALTER TABLE task_model_recovery_schedules
  ALTER COLUMN failed_ledger_call_id SET NOT NULL,
  ALTER COLUMN resume_checkpoint_through_seq SET NOT NULL,
  ALTER COLUMN resume_checkpoint_digest SET NOT NULL,
  ADD CONSTRAINT task_model_recovery_failed_ledger_id_check CHECK (char_length(failed_ledger_call_id) BETWEEN 8 AND 128),
  ADD CONSTRAINT task_model_recovery_resume_checkpoint_check CHECK (
    resume_checkpoint_through_seq >= checkpoint_through_seq AND octet_length(resume_checkpoint_digest) = 32
    AND (resume_checkpoint_through_seq > checkpoint_through_seq OR resume_checkpoint_digest=checkpoint_digest)
    AND (attempt=2 OR resume_checkpoint_through_seq=checkpoint_through_seq)),
  DROP CONSTRAINT task_model_recovery_schedules_pkey,
  ADD PRIMARY KEY (task_id, task_revision, attempt);
CREATE UNIQUE INDEX task_model_recovery_one_active
  ON task_model_recovery_schedules(task_id,task_revision)
  WHERE state IN ('retry_available','scheduled','attempting');

-- +goose Down
DROP INDEX task_model_recovery_one_active;
-- Reject a rollback that would require losing recorded retry attempts.
ALTER TABLE task_model_recovery_schedules
  DROP CONSTRAINT task_model_recovery_schedules_pkey,
  ADD PRIMARY KEY (task_id,task_revision),
  DROP COLUMN attempt,
  DROP COLUMN resume_checkpoint_through_seq,
  DROP COLUMN resume_checkpoint_digest,
  DROP COLUMN failed_ledger_call_id;
