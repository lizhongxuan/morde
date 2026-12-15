package postgres

import (
	"context"
	"errors"
	"fmt"

	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/task"

	"github.com/jackc/pgx/v5"
)

type stepWaitWebhookTarget struct {
	taskID        string
	taskRevision  int64
	waitSequence  int64
	authorization int64
	eventType     string
}

// DispatchEventTriggerStepWaits ignores payload task identities. A persisted
// signed receipt selects only server-bound waits created no later than the
// receipt timestamp. Equal database timestamps are conservatively rechecked.
// Each target is committed independently so a crash can replay the receipt;
// its event and receipt mapping are written together under the Task lock.
func (s *Store) DispatchEventTriggerStepWaits(ctx context.Context, delivery eventtrigger.Delivery) (bool, error) {
	if delivery.Validate() != nil || delivery.Status != eventtrigger.DeliveryProcessing {
		return false, domain.InvalidArgument("delivery", "webhook delivery lease is invalid")
	}
	var current, delivered bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM event_trigger_delivery_outbox outbox
JOIN event_trigger_delivery_identities identity ON identity.receipt_id=outbox.receipt_id
JOIN event_triggers trigger ON trigger.id=outbox.trigger_id AND trigger.owner_id=outbox.owner_id
WHERE outbox.receipt_id=$1 AND outbox.owner_id=$2 AND outbox.trigger_id=$3
 AND outbox.trigger_revision=$4 AND outbox.secret_version=$5 AND outbox.event_type=$6
 AND outbox.status='processing' AND outbox.lease_owner=$7 AND outbox.lease_version=$8
 AND outbox.lease_until>clock_timestamp() AND identity.payload_sha256=$9
 AND trigger.webhook_protocol=$10), EXISTS(SELECT 1 FROM task_plan_step_wait_delivery_receipts WHERE receipt_id=$1)`,
		delivery.ReceiptID, delivery.OwnerID, delivery.TriggerID, delivery.TriggerRevision, delivery.SecretVersion,
		delivery.EventType, delivery.LeaseOwner, delivery.LeaseVersion, delivery.PayloadSHA256, string(delivery.Protocol)).Scan(&current, &delivered)
	if err != nil {
		return false, err
	}
	if !current {
		return false, domain.NewError(domain.CodeConflict, "webhook delivery lease changed")
	}
	rows, err := s.pool.Query(ctx, `SELECT binding.task_id,binding.task_revision,binding.wait_seq,wait.authorization_version,binding.event_type
FROM event_trigger_delivery_outbox outbox
JOIN event_triggers trigger ON trigger.id=outbox.trigger_id AND trigger.owner_id=outbox.owner_id
JOIN task_plan_step_wait_sources binding ON binding.owner_id=outbox.owner_id AND binding.source_kind='webhook'
 AND binding.source_id=outbox.trigger_id AND binding.source_authorization_version=outbox.trigger_revision
 AND binding.event_type=trigger.action_event_type AND binding.created_at<=outbox.created_at
JOIN task_plan_step_waits wait ON wait.task_id=binding.task_id AND wait.owner_id=binding.owner_id
 AND wait.task_revision=binding.task_revision AND wait.wait_seq=binding.wait_seq
WHERE outbox.receipt_id=$1 AND outbox.owner_id=$2 AND wait.state IN ('prepared','active','ready')
ORDER BY binding.task_id,binding.task_revision,binding.wait_seq`, delivery.ReceiptID, delivery.OwnerID)
	if err != nil {
		return false, err
	}
	var targets []stepWaitWebhookTarget
	for rows.Next() {
		var target stepWaitWebhookTarget
		if err := rows.Scan(&target.taskID, &target.taskRevision, &target.waitSequence, &target.authorization, &target.eventType); err != nil {
			rows.Close()
			return false, err
		}
		targets = append(targets, target)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, err
	}
	rows.Close()
	for _, target := range targets {
		accepted, err := s.dispatchStepWaitWebhookTarget(ctx, delivery, target)
		if err != nil {
			switch domain.CodeOf(err) {
			case domain.CodeConflict, domain.CodeForbidden, domain.CodeUnauthenticated, domain.CodeNotFound:
				// A concurrently changed target is never awakened. Other still
				// authorized bindings may consume the same receipt.
				continue
			default:
				return delivered, err
			}
		}
		delivered = delivered || accepted
	}
	return delivered, nil
}

func (s *Store) dispatchStepWaitWebhookTarget(ctx context.Context, delivery eventtrigger.Delivery, target stepWaitWebhookTarget) (bool, error) {
	var accepted bool
	err := s.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockCurrentTaskPlanStepWait(ctx, tx, target.taskID, delivery.OwnerID, target.taskRevision, target.waitSequence); err != nil {
			return err
		}
		var existing string
		err := tx.QueryRow(ctx, `SELECT event_id FROM task_plan_step_wait_delivery_receipts
WHERE receipt_id=$1 AND task_id=$2 AND task_revision=$3 AND wait_seq=$4`,
			delivery.ReceiptID, target.taskID, target.taskRevision, target.waitSequence).Scan(&existing)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			if err := lockCurrentTaskPlanStepWaitWakeSource(ctx, tx, target.taskID, delivery.OwnerID,
				target.taskRevision, target.waitSequence, target.authorization, existing); err != nil {
				return err
			}
			accepted = true
			return nil
		}
		var eventID string
		for attempt := 0; attempt < 8; attempt++ {
			eventID, err = domain.NewOperationID()
			if err != nil {
				return err
			}
			var used bool
			err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_plan_step_wait_events WHERE task_id=$1 AND event_id=$2)
OR EXISTS(SELECT 1 FROM task_external_wait_events WHERE task_id=$1 AND event_id=$2)`, target.taskID, eventID).Scan(&used)
			if err != nil {
				return err
			}
			if !used {
				break
			}
			eventID = ""
		}
		if eventID == "" {
			return domain.ErrIDAttemptsExhausted
		}
		event := task.TaskWaitEvent{TaskID: target.taskID, OwnerID: delivery.OwnerID, TaskRevision: target.taskRevision,
			TaskAuthorizationVersion: target.authorization, WaitSequence: target.waitSequence, EventID: eventID,
			EventType: target.eventType, SourceKind: task.TaskWaitEventSourceWebhook, SourceID: string(delivery.TriggerID),
			SourceAuthorizationVersion: delivery.TriggerRevision}
		accepted, err = recordTaskPlanStepWaitEventInTx(ctx, tx, event)
		if err != nil || !accepted {
			return err
		}
		// Recheck the exact receipt and its current lease after source locks.
		var receipt string
		err = tx.QueryRow(ctx, `SELECT outbox.receipt_id FROM event_trigger_delivery_outbox outbox
JOIN event_trigger_delivery_identities identity ON identity.receipt_id=outbox.receipt_id
JOIN task_plan_step_wait_sources binding ON binding.task_id=$1 AND binding.owner_id=$2
 AND binding.task_revision=$3 AND binding.wait_seq=$4 AND binding.source_kind='webhook'
 AND binding.source_id=outbox.trigger_id AND binding.source_authorization_version=outbox.trigger_revision
 AND binding.event_type=$5 AND binding.created_at<=outbox.created_at
WHERE outbox.receipt_id=$6 AND outbox.owner_id=$2 AND outbox.trigger_id=$7 AND outbox.trigger_revision=$8
 AND outbox.secret_version=$9 AND outbox.event_type=$10 AND outbox.status='processing'
 AND outbox.lease_owner=$11 AND outbox.lease_version=$12 AND outbox.lease_until>clock_timestamp()
 AND identity.payload_sha256=$13 FOR SHARE OF outbox`, target.taskID, delivery.OwnerID, target.taskRevision,
			target.waitSequence, target.eventType, delivery.ReceiptID, delivery.TriggerID, delivery.TriggerRevision,
			delivery.SecretVersion, delivery.EventType, delivery.LeaseOwner, delivery.LeaseVersion, delivery.PayloadSHA256).Scan(&receipt)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.NewError(domain.CodeConflict, "webhook receipt or wait binding changed")
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO task_plan_step_wait_delivery_receipts(receipt_id,task_id,task_revision,wait_seq,event_id)
VALUES($1,$2,$3,$4,$5)`, receipt, target.taskID, target.taskRevision, target.waitSequence, eventID)
		if err != nil {
			return fmt.Errorf("persist step wait webhook receipt: %w", err)
		}
		return nil
	})
	return accepted, err
}
