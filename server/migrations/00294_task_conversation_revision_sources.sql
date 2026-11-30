-- Bind every accepted conversation Task revision to the exact stored user
-- message that caused it. The digest is checked again before delivery and
-- before a stop can be attributed to this revision.
-- +goose Up
ALTER TABLE task_revision_intents
  ADD COLUMN source_content_sha256 bytea;

UPDATE task_revision_intents intent
SET source_content_sha256=sha256(convert_to(message.content,'UTF8'))
FROM conversation_messages message
WHERE message.id=intent.message_id;

ALTER TABLE task_revision_intents
  ALTER COLUMN source_content_sha256 SET NOT NULL,
  ADD CONSTRAINT task_revision_intents_source_content_sha256_check
    CHECK (octet_length(source_content_sha256)=32),
  ADD CONSTRAINT task_revision_intents_task_revision_unique
    UNIQUE (task_id,expected_revision),
  ADD CONSTRAINT task_revision_intents_source_message_scope_fk
    FOREIGN KEY (message_id,owner_id,conversation_id,initiator_id)
    REFERENCES conversation_messages(id,owner_id,conversation_id,actor_id) ON DELETE RESTRICT;

-- Accept legacy INSERTs from migration-era internal callers by deriving the
-- digest in the database. Current route code supplies the digest explicitly;
-- both paths must match the persisted message and Task/session scope.
-- +goose StatementBegin
CREATE FUNCTION bind_task_revision_source() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
  message_role text;
  message_owner_id text;
  message_actor_id text;
  message_conversation_id text;
  message_task_id text;
  message_sequence bigint;
  message_content text;
  message_digest bytea;
BEGIN
  IF TG_OP='UPDATE' THEN
    IF ROW(NEW.message_id,NEW.task_id,NEW.owner_id,NEW.initiator_id,NEW.conversation_id,
           NEW.message_sequence,NEW.expected_revision,NEW.source_content_sha256)
       IS DISTINCT FROM
       ROW(OLD.message_id,OLD.task_id,OLD.owner_id,OLD.initiator_id,OLD.conversation_id,
           OLD.message_sequence,OLD.expected_revision,OLD.source_content_sha256) THEN
      RAISE EXCEPTION 'Task revision source binding is immutable' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
  END IF;

  SELECT role,owner_id,actor_id,conversation_id,task_id,sequence,content
    INTO message_role,message_owner_id,message_actor_id,message_conversation_id,
         message_task_id,message_sequence,message_content
  FROM conversation_messages WHERE id=NEW.message_id FOR SHARE;
  IF NOT FOUND OR message_role<>'user' OR message_owner_id<>NEW.owner_id
     OR message_actor_id<>NEW.initiator_id OR message_conversation_id<>NEW.conversation_id
     OR message_sequence<>NEW.message_sequence
     OR (message_task_id IS NOT NULL AND message_task_id<>NEW.task_id)
     OR NOT EXISTS (
       SELECT 1 FROM tasks task
       WHERE task.id=NEW.task_id AND task.owner_id=NEW.owner_id
         AND task.initiator_id=NEW.initiator_id AND task.conversation_id=NEW.conversation_id
     ) THEN
    RAISE EXCEPTION 'Task revision source does not match its message and Task scope' USING ERRCODE='23514';
  END IF;

  message_digest:=sha256(convert_to(message_content,'UTF8'));
  IF NEW.source_content_sha256 IS NOT NULL AND NEW.source_content_sha256<>message_digest THEN
    RAISE EXCEPTION 'Task revision source digest does not match its message' USING ERRCODE='23514';
  END IF;
  NEW.source_content_sha256:=message_digest;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER task_revision_intents_bind_source
BEFORE INSERT OR UPDATE ON task_revision_intents
FOR EACH ROW EXECUTE FUNCTION bind_task_revision_source();

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM task_revision_intents) THEN
    RAISE EXCEPTION 'cannot remove persisted Task revision source bindings';
  END IF;
END;
$$;
-- +goose StatementEnd

DROP TRIGGER task_revision_intents_bind_source ON task_revision_intents;
DROP FUNCTION bind_task_revision_source();
ALTER TABLE task_revision_intents
  DROP CONSTRAINT task_revision_intents_source_message_scope_fk,
  DROP CONSTRAINT task_revision_intents_task_revision_unique,
  DROP CONSTRAINT task_revision_intents_source_content_sha256_check,
  DROP COLUMN source_content_sha256;
