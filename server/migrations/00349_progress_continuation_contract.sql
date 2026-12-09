-- +goose Up
-- The continuation contract belongs to the accepted work, not the current
-- binary or a mutable feature flag. Existing work keeps its old contract.
ALTER TABLE tasks ADD COLUMN progress_contract_version smallint NOT NULL DEFAULT 0
  CHECK (progress_contract_version IN (0,1));
ALTER TABLE conversation_message_routes ADD COLUMN progress_contract_version smallint NOT NULL DEFAULT 0
  CHECK (progress_contract_version IN (0,1));

-- +goose StatementBegin
CREATE FUNCTION reject_progress_contract_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.progress_contract_version IS DISTINCT FROM OLD.progress_contract_version THEN
    RAISE EXCEPTION 'accepted work progress contract cannot change';
  END IF;
  RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER task_progress_contract_immutable BEFORE UPDATE OF progress_contract_version ON tasks
  FOR EACH ROW EXECUTE FUNCTION reject_progress_contract_change();
CREATE TRIGGER route_progress_contract_immutable BEFORE UPDATE OF progress_contract_version ON conversation_message_routes
  FOR EACH ROW EXECUTE FUNCTION reject_progress_contract_change();

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM tasks WHERE progress_contract_version <> 0) OR
     EXISTS (SELECT 1 FROM conversation_message_routes WHERE progress_contract_version <> 0) THEN
    RAISE EXCEPTION 'cannot remove the progress contract of accepted work';
  END IF;
END $$;
-- +goose StatementEnd
DROP TRIGGER task_progress_contract_immutable ON tasks;
DROP TRIGGER route_progress_contract_immutable ON conversation_message_routes;
DROP FUNCTION reject_progress_contract_change();
ALTER TABLE conversation_message_routes DROP COLUMN progress_contract_version;
ALTER TABLE tasks DROP COLUMN progress_contract_version;
