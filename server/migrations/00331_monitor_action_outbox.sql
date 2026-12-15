-- +goose Up
CREATE TABLE monitor_action_outbox (
  id                       text PRIMARY KEY CHECK (id ~ '^o[a-z0-9]{7}$'),
  monitor_id               text NOT NULL,
  owner_id                 text NOT NULL,
  generation               bigint NOT NULL CHECK (generation > 0),
  monitor_version          bigint NOT NULL CHECK (monitor_version > 0),
  authorization_version    bigint NOT NULL CHECK (authorization_version > 0),
  observation_lease        bigint NOT NULL CHECK (observation_lease > 0),
  action_kind              text NOT NULL CHECK (action_kind IN ('notify', 'resume_wait', 'create_task')),
  target_task_id           text,
  target_task_revision     bigint,
  target_wait_sequence     bigint,
  target_event_type        text,
  config_digest            bytea NOT NULL CHECK (octet_length(config_digest) = 32),
  status                   text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'dispatched', 'cancelled')),
  attempts                 integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  next_attempt_at          timestamptz NOT NULL DEFAULT clock_timestamp(),
  claim_owner              text,
  claim_version            bigint NOT NULL DEFAULT 0 CHECK (claim_version >= 0),
  claim_expires_at         timestamptz,
  last_error_code          text CHECK (last_error_code IS NULL OR last_error_code ~ '^[a-z][a-z0-9_]{0,63}$'),
  created_at               timestamptz NOT NULL DEFAULT clock_timestamp(),
  completed_at             timestamptz,
  UNIQUE (monitor_id, generation, observation_lease),
  FOREIGN KEY (monitor_id, owner_id) REFERENCES monitors(id, owner_id) ON DELETE CASCADE,
  CHECK (
    (action_kind = 'resume_wait' AND target_task_id IS NOT NULL AND target_task_id ~ '^q[a-z0-9]{7}$' AND
      target_task_revision IS NOT NULL AND target_task_revision >= 0 AND target_wait_sequence IS NOT NULL AND
      target_wait_sequence > 0 AND target_event_type IS NOT NULL AND target_event_type ~ '^[a-z][a-z0-9_]{0,63}$') OR
    (action_kind IN ('notify', 'create_task') AND target_task_id IS NULL AND target_task_revision IS NULL AND
      target_wait_sequence IS NULL AND target_event_type IS NULL)
  ),
  CHECK ((claim_owner IS NULL AND claim_expires_at IS NULL) OR
    (claim_owner IS NOT NULL AND length(claim_owner) BETWEEN 1 AND 255 AND claim_expires_at IS NOT NULL)),
  CHECK ((status = 'pending' AND completed_at IS NULL) OR
    (status IN ('dispatched', 'cancelled') AND completed_at IS NOT NULL AND claim_owner IS NULL AND claim_expires_at IS NULL))
);

CREATE INDEX monitor_action_outbox_due
  ON monitor_action_outbox(next_attempt_at, created_at, id)
  WHERE status = 'pending';

-- Resume actions need a grant that can be revoked atomically with Monitor controls.
INSERT INTO task_wait_event_sources(owner_id, source_kind, source_id, authorization_version, enabled)
SELECT owner_id, 'monitor', id, generation, status IN ('enabled', 'satisfied')
FROM monitors
WHERE action_json->>'Kind' = 'resume_wait'
ON CONFLICT (owner_id, source_kind, source_id) DO UPDATE
SET authorization_version = EXCLUDED.authorization_version,
    enabled = EXCLUDED.enabled,
    updated_at = clock_timestamp();

ALTER TABLE notification_source_events
  DROP CONSTRAINT notification_source_events_source_kind_check,
  DROP CONSTRAINT notification_source_events_event_kind_check,
  DROP CONSTRAINT notification_source_events_check;

ALTER TABLE notification_source_events
  ADD CONSTRAINT notification_source_events_source_kind_check
    CHECK (source_kind IN ('goal', 'project_work_item', 'monitor')),
  ADD CONSTRAINT notification_source_events_event_kind_check
    CHECK (event_kind IN (
      'goal_step_blocked', 'goal_completed', 'project_work_item_blocked', 'project_work_item_delivered',
      'monitor_satisfied'
    )),
  ADD CONSTRAINT notification_source_events_check CHECK (
    (source_kind = 'goal' AND project_id IS NULL AND event_kind IN ('goal_step_blocked', 'goal_completed')) OR
    (source_kind = 'project_work_item' AND project_id IS NOT NULL AND source_id ~ '^j[a-z0-9]{7}$' AND
      event_kind IN ('project_work_item_blocked', 'project_work_item_delivered')) OR
    (source_kind = 'monitor' AND project_id IS NULL AND source_id ~ '^n[a-z0-9]{7}$' AND
      event_kind = 'monitor_satisfied')
  );

CREATE UNIQUE INDEX notification_source_events_monitor_recipient_unique
  ON notification_source_events(source_id, source_version, event_kind, recipient_id)
  WHERE source_kind = 'monitor';

ALTER TABLE notifications DROP CONSTRAINT notifications_kind_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_kind_check CHECK (kind IN (
  'completed', 'failed', 'approval_required', 'clarification_required', 'attention_required',
  'goal_step_blocked', 'goal_completed', 'project_work_item_blocked', 'project_work_item_delivered',
  'monitor_satisfied'
));
ALTER TABLE notifications DROP CONSTRAINT notifications_summary_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_summary_check CHECK (summary IN (
  '任务已完成', '任务执行失败', '任务等待审批', '任务等待补充信息', '任务需要你处理',
  '目标步骤遇到阻塞', '目标已完成', '项目工作项遇到阻塞', '项目工作项已交付', '条件监控已满足'
));
ALTER TABLE notifications DROP CONSTRAINT notifications_kind_summary_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_kind_summary_check CHECK (
  (kind = 'completed' AND summary = '任务已完成') OR
  (kind = 'failed' AND summary = '任务执行失败') OR
  (kind = 'approval_required' AND summary = '任务等待审批') OR
  (kind = 'clarification_required' AND summary = '任务等待补充信息') OR
  (kind = 'attention_required' AND summary = '任务需要你处理') OR
  (kind = 'goal_step_blocked' AND summary = '目标步骤遇到阻塞') OR
  (kind = 'goal_completed' AND summary = '目标已完成') OR
  (kind = 'project_work_item_blocked' AND summary = '项目工作项遇到阻塞') OR
  (kind = 'project_work_item_delivered' AND summary = '项目工作项已交付') OR
  (kind = 'monitor_satisfied' AND summary = '条件监控已满足')
);

ALTER TABLE notifications DROP CONSTRAINT notifications_source_kind_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_source_kind_check
  CHECK (source_kind IS NULL OR source_kind IN ('goal', 'project_work_item', 'monitor'));
ALTER TABLE notifications DROP CONSTRAINT notifications_source_identity_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_source_identity_check CHECK (
  (task_id IS NOT NULL AND event_sequence IS NOT NULL AND source_event_id IS NULL AND
    source_kind IS NULL AND source_id IS NULL AND source_version IS NULL AND project_id IS NULL) OR
  (task_id IS NULL AND event_sequence IS NULL AND source_event_id IS NOT NULL AND
    source_kind IS NOT NULL AND source_id IS NOT NULL AND source_version IS NOT NULL AND source_version > 0 AND
    ((source_kind = 'goal' AND project_id IS NULL) OR
     (source_kind = 'project_work_item' AND project_id IS NOT NULL) OR
     (source_kind = 'monitor' AND project_id IS NULL)))
);

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM monitor_action_outbox)
     OR EXISTS (SELECT 1 FROM notification_source_events WHERE source_kind = 'monitor')
     OR EXISTS (SELECT 1 FROM task_external_wait_events WHERE source_kind = 'monitor')
     OR EXISTS (SELECT 1 FROM monitors WHERE action_json->>'Kind' = 'resume_wait') THEN
    RAISE EXCEPTION 'cannot roll back monitor action receipts or delivery history';
  END IF;
END
$$;
-- +goose StatementEnd

DELETE FROM task_wait_event_sources WHERE source_kind = 'monitor';
DROP INDEX notification_source_events_monitor_recipient_unique;

ALTER TABLE notifications DROP CONSTRAINT notifications_source_identity_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_source_identity_check CHECK (
  (task_id IS NOT NULL AND event_sequence IS NOT NULL AND source_event_id IS NULL AND
    source_kind IS NULL AND source_id IS NULL AND source_version IS NULL AND project_id IS NULL) OR
  (task_id IS NULL AND event_sequence IS NULL AND source_event_id IS NOT NULL AND
    source_kind IS NOT NULL AND source_id IS NOT NULL AND source_version IS NOT NULL AND source_version > 0 AND
    ((source_kind = 'goal' AND project_id IS NULL) OR
     (source_kind = 'project_work_item' AND project_id IS NOT NULL)))
);
ALTER TABLE notifications DROP CONSTRAINT notifications_source_kind_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_source_kind_check
  CHECK (source_kind IS NULL OR source_kind IN ('goal', 'project_work_item'));
ALTER TABLE notifications DROP CONSTRAINT notifications_kind_summary_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_kind_summary_check CHECK (
  (kind = 'completed' AND summary = '任务已完成') OR
  (kind = 'failed' AND summary = '任务执行失败') OR
  (kind = 'approval_required' AND summary = '任务等待审批') OR
  (kind = 'clarification_required' AND summary = '任务等待补充信息') OR
  (kind = 'attention_required' AND summary = '任务需要你处理') OR
  (kind = 'goal_step_blocked' AND summary = '目标步骤遇到阻塞') OR
  (kind = 'goal_completed' AND summary = '目标已完成') OR
  (kind = 'project_work_item_blocked' AND summary = '项目工作项遇到阻塞') OR
  (kind = 'project_work_item_delivered' AND summary = '项目工作项已交付')
);
ALTER TABLE notifications DROP CONSTRAINT notifications_summary_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_summary_check CHECK (summary IN (
  '任务已完成', '任务执行失败', '任务等待审批', '任务等待补充信息', '任务需要你处理',
  '目标步骤遇到阻塞', '目标已完成', '项目工作项遇到阻塞', '项目工作项已交付'
));
ALTER TABLE notifications DROP CONSTRAINT notifications_kind_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_kind_check CHECK (kind IN (
  'completed', 'failed', 'approval_required', 'clarification_required', 'attention_required',
  'goal_step_blocked', 'goal_completed', 'project_work_item_blocked', 'project_work_item_delivered'
));

ALTER TABLE notification_source_events
  DROP CONSTRAINT notification_source_events_check,
  DROP CONSTRAINT notification_source_events_event_kind_check,
  DROP CONSTRAINT notification_source_events_source_kind_check;
ALTER TABLE notification_source_events
  ADD CONSTRAINT notification_source_events_source_kind_check
    CHECK (source_kind IN ('goal', 'project_work_item')),
  ADD CONSTRAINT notification_source_events_event_kind_check CHECK (event_kind IN (
    'goal_step_blocked', 'goal_completed', 'project_work_item_blocked', 'project_work_item_delivered'
  )),
  ADD CONSTRAINT notification_source_events_check CHECK (
    (source_kind = 'goal' AND project_id IS NULL AND event_kind IN ('goal_step_blocked', 'goal_completed')) OR
    (source_kind = 'project_work_item' AND project_id IS NOT NULL AND source_id ~ '^j[a-z0-9]{7}$' AND
      event_kind IN ('project_work_item_blocked', 'project_work_item_delivered'))
  );

DROP TABLE monitor_action_outbox;
