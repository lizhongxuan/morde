-- A Task revision has one current formal outcome publication slot shared by
-- terminal delivery and grouped conversation result review.
-- +goose Up
-- Existing publishers had independent idempotency keys. Do not silently pick
-- a winner if both paths already published different messages for one revision.
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (
    WITH published_outcomes AS (
      SELECT delivery.task_id,delivery.task_revision,delivery.published_message_id AS message_id
      FROM task_terminal_delivery_outbox delivery
      WHERE delivery.state='published' AND delivery.published_message_id IS NOT NULL
      UNION ALL
      SELECT source.task_id,source.task_revision,batch.published_message_id AS message_id
      FROM conversation_result_sources source
      JOIN conversation_result_batches batch ON batch.message_id=source.batch_message_id
      WHERE source.state='published' AND batch.state='published' AND batch.published_message_id IS NOT NULL
    )
    SELECT 1 FROM published_outcomes
    GROUP BY task_id,task_revision
    HAVING count(DISTINCT message_id)>1
  ) THEN
    RAISE EXCEPTION 'conflicting published outcomes exist for the same Task revision';
  END IF;
END $$;
-- +goose StatementEnd

CREATE TABLE task_outcome_publication_slots (
  task_id          text NOT NULL,
  owner_id         text NOT NULL,
  conversation_id  text NOT NULL,
  initiator_id     text NOT NULL,
  task_revision    bigint NOT NULL CHECK (task_revision >= 0),
  publication_kind text NOT NULL CHECK (publication_kind IN ('stage','final')),
  source_type      text NOT NULL CHECK (length(source_type) BETWEEN 1 AND 64 AND btrim(source_type)=source_type),
  source_key       text NOT NULL CHECK (length(source_key) BETWEEN 1 AND 256 AND btrim(source_key)=source_key),
  message_id       text NOT NULL CHECK (message_id ~ '^m[a-z0-9]{7}$'),
  content_sha256   bytea NOT NULL CHECK (octet_length(content_sha256)=32),
  created_at       timestamptz NOT NULL DEFAULT clock_timestamp(),
  updated_at       timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (task_id,task_revision),
  FOREIGN KEY (task_id,owner_id,conversation_id)
    REFERENCES tasks(id,owner_id,conversation_id) ON DELETE RESTRICT,
  FOREIGN KEY (task_id,owner_id,initiator_id)
    REFERENCES tasks(id,owner_id,initiator_id) ON DELETE RESTRICT,
  FOREIGN KEY (message_id,owner_id,conversation_id,initiator_id)
    REFERENCES conversation_messages(id,owner_id,conversation_id,actor_id)
    ON DELETE RESTRICT DEFERRABLE INITIALLY DEFERRED
);

CREATE INDEX task_outcome_publication_slots_message
  ON task_outcome_publication_slots(message_id);

WITH published_outcomes AS (
  SELECT delivery.task_id,delivery.owner_id,delivery.conversation_id,delivery.initiator_id,
         delivery.task_revision,'stage'::text AS publication_kind,
         delivery.source_kind AS source_type,delivery.id::text AS source_key,
         delivery.published_message_id AS message_id
  FROM task_terminal_delivery_outbox delivery
  WHERE delivery.state='published' AND delivery.published_message_id IS NOT NULL
  UNION ALL
  SELECT source.task_id,source.owner_id,source.conversation_id,source.actor_id AS initiator_id,
         source.task_revision,'final'::text AS publication_kind,
         'conversation_result_review'::text AS source_type,batch.message_id AS source_key,
         batch.published_message_id AS message_id
  FROM conversation_result_sources source
  JOIN conversation_result_batches batch ON batch.message_id=source.batch_message_id
  WHERE source.state='published' AND batch.state='published' AND batch.published_message_id IS NOT NULL
), ranked_outcomes AS (
  SELECT outcome.*,message.content,
         row_number() OVER (
           PARTITION BY outcome.task_id,outcome.task_revision
           ORDER BY CASE outcome.publication_kind WHEN 'final' THEN 0 ELSE 1 END,
                    outcome.source_type,outcome.source_key
         ) AS position
  FROM published_outcomes outcome
  JOIN conversation_messages message
    ON message.id=outcome.message_id AND message.owner_id=outcome.owner_id
   AND message.conversation_id=outcome.conversation_id AND message.actor_id=outcome.initiator_id
)
INSERT INTO task_outcome_publication_slots
(task_id,owner_id,conversation_id,initiator_id,task_revision,publication_kind,
 source_type,source_key,message_id,content_sha256)
SELECT task_id,owner_id,conversation_id,initiator_id,task_revision,publication_kind,
       source_type,source_key,message_id,sha256(convert_to(content,'UTF8'))
FROM ranked_outcomes WHERE position=1;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM task_outcome_publication_slots) THEN
    RAISE EXCEPTION 'cannot remove Task outcome publication history';
  END IF;
END $$;
-- +goose StatementEnd
DROP INDEX task_outcome_publication_slots_message;
DROP TABLE task_outcome_publication_slots;
