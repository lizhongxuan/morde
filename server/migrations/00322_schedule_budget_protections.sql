-- +goose Up
ALTER TABLE schedules
  ADD COLUMN budget_policy_version text NOT NULL DEFAULT 'legacy.fixed.v0',
  ADD COLUMN budget_protection_calibration_version text,
  ADD COLUMN budget_protection_window_seconds bigint,
  ADD COLUMN budget_protection_max_active_seconds bigint,
  ADD COLUMN budget_protection_max_tool_calls bigint,
  ADD COLUMN budget_protection_max_model_tokens bigint,
  ADD CONSTRAINT schedules_budget_policy_version_check
    CHECK (budget_policy_version IN ('legacy.fixed.v0', 'morde.auto_renew.v1')),
  ADD CONSTRAINT schedules_budget_protection_check
    CHECK (
      (budget_policy_version = 'legacy.fixed.v0' AND
       budget_protection_calibration_version IS NULL AND budget_protection_window_seconds IS NULL AND
       budget_protection_max_active_seconds IS NULL AND budget_protection_max_tool_calls IS NULL AND
       budget_protection_max_model_tokens IS NULL) OR
      (budget_policy_version = 'morde.auto_renew.v1' AND
       budget_protection_calibration_version IS NOT NULL AND
       budget_protection_window_seconds IS NOT NULL AND
       budget_protection_max_active_seconds IS NOT NULL AND
       budget_protection_max_tool_calls IS NOT NULL AND
       budget_protection_max_model_tokens IS NOT NULL AND
       length(btrim(budget_protection_calibration_version)) BETWEEN 1 AND 128 AND
       budget_protection_window_seconds BETWEEN 1 AND 31536000 AND
       budget_protection_max_active_seconds BETWEEN budget_active_seconds AND 31536000 AND
       budget_protection_max_tool_calls BETWEEN budget_tool_calls AND 1000000 AND
       budget_protection_max_model_tokens BETWEEN budget_model_tokens AND 2147483647)
    );

ALTER TABLE schedule_runs
  ADD COLUMN budget_policy_version text NOT NULL DEFAULT 'legacy.fixed.v0',
  ADD COLUMN budget_protection_calibration_version text,
  ADD COLUMN budget_protection_window_seconds bigint,
  ADD COLUMN budget_protection_max_active_seconds bigint,
  ADD COLUMN budget_protection_max_tool_calls bigint,
  ADD COLUMN budget_protection_max_model_tokens bigint,
  ADD CONSTRAINT schedule_runs_budget_policy_version_check
    CHECK (budget_policy_version IN ('legacy.fixed.v0', 'morde.auto_renew.v1')),
  ADD CONSTRAINT schedule_runs_budget_protection_check
    CHECK (
      (budget_policy_version = 'legacy.fixed.v0' AND
       budget_protection_calibration_version IS NULL AND budget_protection_window_seconds IS NULL AND
       budget_protection_max_active_seconds IS NULL AND budget_protection_max_tool_calls IS NULL AND
       budget_protection_max_model_tokens IS NULL) OR
      (budget_policy_version = 'morde.auto_renew.v1' AND
       budget_protection_calibration_version IS NOT NULL AND
       budget_protection_window_seconds IS NOT NULL AND
       budget_protection_max_active_seconds IS NOT NULL AND
       budget_protection_max_tool_calls IS NOT NULL AND
       budget_protection_max_model_tokens IS NOT NULL AND
       length(btrim(budget_protection_calibration_version)) BETWEEN 1 AND 128 AND
       budget_protection_window_seconds BETWEEN 1 AND 31536000 AND
       budget_protection_max_active_seconds > 0 AND budget_protection_max_active_seconds <= 31536000 AND
       budget_protection_max_tool_calls > 0 AND budget_protection_max_tool_calls <= 1000000 AND
       budget_protection_max_model_tokens > 0 AND budget_protection_max_model_tokens <= 2147483647)
    ),
  DROP CONSTRAINT schedule_runs_skip_reason_check,
  ADD CONSTRAINT schedule_runs_skip_reason_check
    CHECK (skip_reason IS NULL OR skip_reason IN ('dst_gap', 'overlap', 'authorization_ended', 'personal_rule_revoked', 'budget_protection'));

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM schedules WHERE budget_policy_version <> 'legacy.fixed.v0') OR
     EXISTS (SELECT 1 FROM schedule_runs WHERE budget_policy_version <> 'legacy.fixed.v0' OR skip_reason='budget_protection') THEN
    RAISE EXCEPTION 'cannot roll back schedule budget protection facts';
  END IF;
END $$;
-- +goose StatementEnd

ALTER TABLE schedule_runs DROP CONSTRAINT schedule_runs_skip_reason_check;
ALTER TABLE schedule_runs ADD CONSTRAINT schedule_runs_skip_reason_check
  CHECK (skip_reason IS NULL OR skip_reason IN ('dst_gap', 'overlap', 'authorization_ended', 'personal_rule_revoked'));
ALTER TABLE schedule_runs
  DROP CONSTRAINT schedule_runs_budget_protection_check,
  DROP CONSTRAINT schedule_runs_budget_policy_version_check,
  DROP COLUMN budget_protection_max_model_tokens,
  DROP COLUMN budget_protection_max_tool_calls,
  DROP COLUMN budget_protection_max_active_seconds,
  DROP COLUMN budget_protection_window_seconds,
  DROP COLUMN budget_protection_calibration_version,
  DROP COLUMN budget_policy_version;
ALTER TABLE schedules
  DROP CONSTRAINT schedules_budget_protection_check,
  DROP CONSTRAINT schedules_budget_policy_version_check,
  DROP COLUMN budget_protection_max_model_tokens,
  DROP COLUMN budget_protection_max_tool_calls,
  DROP COLUMN budget_protection_max_active_seconds,
  DROP COLUMN budget_protection_window_seconds,
  DROP COLUMN budget_protection_calibration_version,
  DROP COLUMN budget_policy_version;
