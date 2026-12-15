-- +goose Up
-- One signed webhook receipt can wake several steps of the same Task. Each
-- step therefore needs its own stable event identity, persisted atomically
-- with the event, instead of truncating a hash into the short operation ID.
CREATE TABLE task_plan_step_wait_delivery_receipts (
  receipt_id     text NOT NULL REFERENCES event_trigger_delivery_outbox(receipt_id) ON DELETE CASCADE,
  task_id        text NOT NULL,
  task_revision  bigint NOT NULL,
  wait_seq       bigint NOT NULL,
  event_id       text NOT NULL CHECK (event_id ~ '^o[a-z0-9]{7}$'),
  created_at     timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (receipt_id,task_id,task_revision,wait_seq),
  UNIQUE (task_id,event_id),
  FOREIGN KEY (task_id,task_revision,wait_seq)
    REFERENCES task_plan_step_waits(task_id,task_revision,wait_seq) ON DELETE CASCADE,
  FOREIGN KEY (task_id,event_id) REFERENCES task_plan_step_wait_events(task_id,event_id) ON DELETE CASCADE
);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
  IF EXISTS (SELECT 1 FROM task_plan_step_wait_delivery_receipts) THEN
    RAISE EXCEPTION 'cannot discard durable step wait delivery receipts';
  END IF;
END $$;
-- +goose StatementEnd
DROP TABLE task_plan_step_wait_delivery_receipts;
