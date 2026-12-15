-- +goose Up
ALTER TABLE event_triggers
  ADD COLUMN webhook_protocol text NOT NULL DEFAULT 'unconfigured',
  ADD CONSTRAINT event_triggers_webhook_protocol_check
    CHECK (webhook_protocol IN ('unconfigured', 'generic', 'github')),
  ADD CONSTRAINT event_triggers_github_repository_dispatch_only_check
    CHECK (webhook_protocol <> 'github' OR event_types = ARRAY['repository_dispatch']::text[]);

WITH invalidated AS (
  UPDATE event_triggers
  SET webhook_protocol = 'unconfigured',
      enabled = false,
      secret_cipher = NULL,
      secret_version = 0,
      revision = CASE WHEN revision < 9223372036854775807 THEN revision + 1 ELSE revision END,
      updated_at = clock_timestamp()
  RETURNING owner_id, id, revision
)
UPDATE task_wait_event_sources source
SET authorization_version = invalidated.revision,
    enabled = false,
    updated_at = clock_timestamp()
FROM invalidated
WHERE source.owner_id = invalidated.owner_id
  AND source.source_kind = 'webhook'
  AND source.source_id = invalidated.id;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM event_triggers) THEN
    RAISE EXCEPTION 'cannot remove event trigger protocol bindings or revoked secret state';
  END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE event_triggers
  DROP CONSTRAINT event_triggers_github_repository_dispatch_only_check,
  DROP CONSTRAINT event_triggers_webhook_protocol_check,
  DROP COLUMN webhook_protocol;
