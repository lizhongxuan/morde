-- +goose Up
ALTER TABLE event_trigger_delivery_outbox
  ADD COLUMN webhook_protocol text NOT NULL DEFAULT 'generic';

ALTER TABLE event_trigger_delivery_outbox
  ADD CONSTRAINT event_trigger_delivery_outbox_webhook_protocol_check
  CHECK (webhook_protocol IN ('generic', 'github'));

-- +goose Down
ALTER TABLE event_trigger_delivery_outbox
  DROP CONSTRAINT event_trigger_delivery_outbox_webhook_protocol_check;

ALTER TABLE event_trigger_delivery_outbox
  DROP COLUMN webhook_protocol;
