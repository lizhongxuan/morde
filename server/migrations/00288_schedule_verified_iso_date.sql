-- +goose Up
-- Explicit typed date mode: retain only independently sampled ISO dates, not
-- source page text, attributes, URLs or query parameters, in the private run.
ALTER TABLE schedules DROP CONSTRAINT schedules_observation_state_check;
ALTER TABLE schedule_runs DROP CONSTRAINT schedule_runs_observation_state_check;
ALTER TABLE schedule_runs
  ADD COLUMN observation_iso_date text NOT NULL DEFAULT '',
  ADD COLUMN observation_previous_iso_date text NOT NULL DEFAULT '';

ALTER TABLE schedules ADD CONSTRAINT schedules_observation_state_check CHECK (
  (observation_spec IS NULL AND observation_config_hash = '' AND baseline_fingerprint = '')
  OR (observation_spec IS NOT NULL
      AND jsonb_typeof(observation_spec) = 'object'
      AND observation_spec ?& ARRAY['url', 'selector', 'field']
      AND (observation_spec - ARRAY['url', 'selector', 'field']) = '{}'::jsonb
      AND jsonb_typeof(observation_spec->'url') = 'string'
      AND octet_length(observation_spec->>'url') BETWEEN 1 AND 2048
      AND jsonb_typeof(observation_spec->'selector') = 'string'
      AND octet_length(observation_spec->>'selector') BETWEEN 1 AND 1024
      AND jsonb_typeof(observation_spec->'field') = 'string'
      AND observation_spec->>'field' IN ('text', 'value', 'iso_date')
      AND observation_config_hash ~ '^[0-9a-f]{64}$'
      AND (baseline_fingerprint = '' OR baseline_fingerprint ~ '^[0-9a-f]{64}$'))
);

ALTER TABLE schedule_runs ADD CONSTRAINT schedule_runs_observation_state_check CHECK (
  (observation_spec IS NULL AND observation_config_hash = '' AND observation_fingerprint = '' AND observation_outcome = 'unknown')
  OR (observation_spec IS NOT NULL
      AND jsonb_typeof(observation_spec) = 'object'
      AND observation_spec ?& ARRAY['url', 'selector', 'field']
      AND (observation_spec - ARRAY['url', 'selector', 'field']) = '{}'::jsonb
      AND jsonb_typeof(observation_spec->'url') = 'string'
      AND octet_length(observation_spec->>'url') BETWEEN 1 AND 2048
      AND jsonb_typeof(observation_spec->'selector') = 'string'
      AND octet_length(observation_spec->>'selector') BETWEEN 1 AND 1024
      AND jsonb_typeof(observation_spec->'field') = 'string'
      AND observation_spec->>'field' IN ('text', 'value', 'iso_date')
      AND observation_config_hash ~ '^[0-9a-f]{64}$'
      AND (observation_fingerprint = '' OR observation_fingerprint ~ '^[0-9a-f]{64}$'))
);

ALTER TABLE schedule_runs ADD CONSTRAINT schedule_runs_iso_date_evidence_check CHECK (
  (observation_iso_date = '' AND observation_previous_iso_date = '')
  OR (
    observation_spec IS NOT NULL AND observation_spec->>'field' = 'iso_date'
    AND observation_iso_date ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}$'
    AND (
      (observation_outcome = 'baseline' AND observation_previous_iso_date = '')
      OR (observation_outcome = 'no_change' AND observation_previous_iso_date = observation_iso_date)
      OR (observation_outcome = 'changed' AND observation_previous_iso_date ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}$'
          AND observation_previous_iso_date <> observation_iso_date)
    )
  )
);
CREATE INDEX schedule_runs_observation_iso_date_history
  ON schedule_runs(schedule_id, owner_id, observation_config_hash, scheduled_at DESC)
  WHERE observation_iso_date <> '';

-- +goose Down
-- The original field constraints prevent an unsafe downgrade with live ISO
-- date definitions/history rather than silently rewriting their semantics.
DROP INDEX schedule_runs_observation_iso_date_history;
ALTER TABLE schedule_runs DROP CONSTRAINT schedule_runs_iso_date_evidence_check;
ALTER TABLE schedule_runs DROP CONSTRAINT schedule_runs_observation_state_check;
ALTER TABLE schedules DROP CONSTRAINT schedules_observation_state_check;
ALTER TABLE schedule_runs DROP COLUMN observation_iso_date, DROP COLUMN observation_previous_iso_date;

ALTER TABLE schedules ADD CONSTRAINT schedules_observation_state_check CHECK (
  (observation_spec IS NULL AND observation_config_hash = '' AND baseline_fingerprint = '')
  OR (observation_spec IS NOT NULL
      AND jsonb_typeof(observation_spec) = 'object'
      AND observation_spec ?& ARRAY['url', 'selector', 'field']
      AND (observation_spec - ARRAY['url', 'selector', 'field']) = '{}'::jsonb
      AND jsonb_typeof(observation_spec->'url') = 'string'
      AND octet_length(observation_spec->>'url') BETWEEN 1 AND 2048
      AND jsonb_typeof(observation_spec->'selector') = 'string'
      AND octet_length(observation_spec->>'selector') BETWEEN 1 AND 1024
      AND jsonb_typeof(observation_spec->'field') = 'string'
      AND observation_spec->>'field' IN ('text', 'value')
      AND observation_config_hash ~ '^[0-9a-f]{64}$'
      AND (baseline_fingerprint = '' OR baseline_fingerprint ~ '^[0-9a-f]{64}$'))
);

ALTER TABLE schedule_runs ADD CONSTRAINT schedule_runs_observation_state_check CHECK (
  (observation_spec IS NULL AND observation_config_hash = '' AND observation_fingerprint = '' AND observation_outcome = 'unknown')
  OR (observation_spec IS NOT NULL
      AND jsonb_typeof(observation_spec) = 'object'
      AND observation_spec ?& ARRAY['url', 'selector', 'field']
      AND (observation_spec - ARRAY['url', 'selector', 'field']) = '{}'::jsonb
      AND jsonb_typeof(observation_spec->'url') = 'string'
      AND octet_length(observation_spec->>'url') BETWEEN 1 AND 2048
      AND jsonb_typeof(observation_spec->'selector') = 'string'
      AND octet_length(observation_spec->>'selector') BETWEEN 1 AND 1024
      AND jsonb_typeof(observation_spec->'field') = 'string'
      AND observation_spec->>'field' IN ('text', 'value')
      AND observation_config_hash ~ '^[0-9a-f]{64}$'
      AND (observation_fingerprint = '' OR observation_fingerprint ~ '^[0-9a-f]{64}$'))
);
