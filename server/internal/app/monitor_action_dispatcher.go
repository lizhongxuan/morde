package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/monitor"
	"morde/server/internal/domain/task"
)

const (
	defaultMonitorActionLease = 2 * time.Minute
	maxMonitorActionLease     = 10 * time.Minute
	maxMonitorActionBatch     = int32(100)
)

// MonitorActionClaim is a leased, durable action occurrence created in the
// same transaction as its satisfying observation. ID is also the stable
// TaskWaitEventIngress event ID for resume_wait actions.
type MonitorActionClaim struct {
	ID                   string
	OwnerID              string
	MonitorID            string
	Generation           int64
	MonitorVersion       int64
	AuthorizationVersion int64
	ObservationLease     int64
	ActionKind           monitor.ActionKind
	TaskID               string
	TaskRevision         int64
	WaitSequence         int64
	EventType            string
	ConfigDigest         []byte
	ClaimOwner           string
	ClaimVersion         int64
	Attempts             int32
	ClaimExpiresAt       time.Time
}

func (claim MonitorActionClaim) Validate() error {
	if !domain.ValidOperationID(claim.ID) || !domain.ValidUserID(claim.OwnerID) || !monitor.ValidID(claim.MonitorID) ||
		claim.Generation < 1 || claim.MonitorVersion < 1 || claim.AuthorizationVersion < 1 || claim.ObservationLease < 1 ||
		claim.ClaimOwner == "" || claim.ClaimVersion < 1 || claim.Attempts < 1 || claim.ClaimExpiresAt.IsZero() ||
		len(claim.ConfigDigest) != sha256.Size {
		return errors.New("monitor action claim identity is invalid")
	}
	switch claim.ActionKind {
	case monitor.ActionNotify:
		if claim.TaskID != "" || claim.TaskRevision != 0 || claim.WaitSequence != 0 || claim.EventType != "" {
			return errors.New("monitor notification claim target is invalid")
		}
	case monitor.ActionResume:
		if !domain.ValidTaskID(claim.TaskID) || claim.TaskRevision < 0 || claim.WaitSequence < 1 || claim.EventType == "" {
			return errors.New("monitor wait claim target is invalid")
		}
	case monitor.ActionCreateTask:
		if claim.TaskID != "" || claim.TaskRevision != 0 || claim.WaitSequence != 0 || claim.EventType != "" {
			return errors.New("monitor follow-up claim target is invalid")
		}
	default:
		return errors.New("monitor action claim kind is invalid")
	}
	return nil
}

// MonitorActionReceiptStore owns the database leases and terminal receipts.
// EnqueueMonitorNotification must verify the claim and current monitor in the
// same transaction that inserts the owner-scoped notification source event.
type MonitorActionReceiptStore interface {
	ClaimMonitorActions(context.Context, string, int32, time.Duration) ([]MonitorActionClaim, error)
	IsCurrentMonitorAction(context.Context, MonitorActionClaim) (bool, error)
	HasAcceptedMonitorWaitEvent(context.Context, MonitorActionClaim) (bool, error)
	EnqueueMonitorNotification(context.Context, MonitorActionClaim) error
	CompleteMonitorAction(context.Context, MonitorActionClaim) error
	CancelMonitorAction(context.Context, MonitorActionClaim, string) error
	RetryMonitorAction(context.Context, MonitorActionClaim, string, time.Duration) error
}

type MonitorActionDispatcherOptions struct {
	Monitors    MonitorReader
	Store       MonitorActionReceiptStore
	Authorizer  MonitorAuthorizationValidator
	WaitIngress *TaskWaitEventIngress
	Lease       time.Duration
}

type MonitorReader interface {
	Get(context.Context, string, string) (monitor.Record, error)
}

type MonitorActionDispatcher struct {
	monitors    MonitorReader
	store       MonitorActionReceiptStore
	authorizer  MonitorAuthorizationValidator
	waitIngress *TaskWaitEventIngress
	lease       time.Duration
}

func NewMonitorActionDispatcher(options MonitorActionDispatcherOptions) (*MonitorActionDispatcher, error) {
	lease := options.Lease
	if lease == 0 {
		lease = defaultMonitorActionLease
	}
	if options.Monitors == nil || options.Store == nil || options.Authorizer == nil || options.WaitIngress == nil ||
		lease < 10*time.Second || lease > maxMonitorActionLease {
		return nil, errors.New("monitor action dispatcher requires monitor reads, receipts, authorization, wait ingress and a bounded lease")
	}
	return &MonitorActionDispatcher{
		monitors: options.Monitors, store: options.Store, authorizer: options.Authorizer,
		waitIngress: options.WaitIngress, lease: lease,
	}, nil
}

// ProcessPending claims a bounded batch, rechecks current owner and source
// configuration, and either dispatches, cancels a stale action, or schedules
// a bounded retry. External actions are idempotent by the durable receipt ID.
func (dispatcher *MonitorActionDispatcher) ProcessPending(ctx context.Context, workerID string, limit int32) (int, error) {
	if dispatcher == nil || ctx == nil || workerID == "" || limit < 1 || limit > maxMonitorActionBatch {
		return 0, domain.InvalidArgument("monitor_action_batch", "monitor action processing request is invalid")
	}
	claims, err := dispatcher.store.ClaimMonitorActions(ctx, workerID, limit, dispatcher.lease)
	if err != nil {
		return 0, fmt.Errorf("claim monitor action receipts: %w", err)
	}
	processed := 0
	var failures []error
	for _, claim := range claims {
		if err := ctx.Err(); err != nil {
			break // The lease expires and the stable receipt is reclaimed after restart.
		}
		if err := dispatcher.processClaim(ctx, claim); err != nil {
			failures = append(failures, err)
			continue
		}
		processed++
	}
	return processed, errors.Join(failures...)
}

func (dispatcher *MonitorActionDispatcher) processClaim(ctx context.Context, claim MonitorActionClaim) error {
	if err := claim.Validate(); err != nil {
		return dispatcher.cancel(ctx, claim, "receipt_invalid")
	}
	if claim.ActionKind == monitor.ActionResume {
		// An exact event already persisted by ingress proves the side effect
		// happened before any later pause or authorization change. Repair only
		// its receipt; do not attempt to wake the wait again.
		accepted, err := dispatcher.store.HasAcceptedMonitorWaitEvent(ctx, claim)
		if err != nil {
			return dispatcher.retry(ctx, claim, "receipt_read_failed")
		}
		if accepted {
			return dispatcher.store.CompleteMonitorAction(ctx, claim)
		}
	}
	currentOccurrence, err := dispatcher.store.IsCurrentMonitorAction(ctx, claim)
	if err != nil {
		return dispatcher.retry(ctx, claim, "receipt_validation_failed")
	}
	if !currentOccurrence {
		return dispatcher.cancel(ctx, claim, "observation_superseded")
	}

	current, err := dispatcher.monitors.Get(ctx, claim.OwnerID, claim.MonitorID)
	if err != nil {
		if domain.CodeOf(err) == domain.CodeNotFound || domain.CodeOf(err) == domain.CodeForbidden {
			return dispatcher.cancel(ctx, claim, "monitor_unavailable")
		}
		return dispatcher.retry(ctx, claim, "monitor_read_failed")
	}
	if !monitorActionMatchesClaim(current, claim) {
		return dispatcher.cancel(ctx, claim, "monitor_changed")
	}
	authorizedVersion, err := dispatcher.authorizer.AuthorizeMonitor(ctx, claim.OwnerID, current.Monitor)
	if err != nil {
		if isMonitorActionAuthorizationFailure(err) {
			return dispatcher.cancel(ctx, claim, "authorization_changed")
		}
		return dispatcher.retry(ctx, claim, "authorization_check_failed")
	}
	if authorizedVersion != claim.AuthorizationVersion {
		return dispatcher.cancel(ctx, claim, "authorization_changed")
	}

	switch claim.ActionKind {
	case monitor.ActionNotify:
		if err := dispatcher.store.EnqueueMonitorNotification(ctx, claim); err != nil {
			if isMonitorActionAuthorizationFailure(err) {
				return dispatcher.cancel(ctx, claim, "monitor_changed")
			}
			return dispatcher.retry(ctx, claim, "notification_enqueue_failed")
		}
		return nil
	case monitor.ActionResume:
		action := current.Action
		accepted, err := dispatcher.waitIngress.Record(ctx, TaskWaitEventIngressRequest{
			TaskID: action.TaskID, OwnerID: claim.OwnerID, TaskRevision: action.TaskRevision,
			WaitSequence: action.WaitSequence, EventID: claim.ID, EventType: action.EventType,
			SourceKind: task.TaskWaitEventSourceMonitor, SourceID: claim.MonitorID,
			SourceAuthorizationVersion: claim.Generation,
		})
		if err != nil {
			if isMonitorActionAuthorizationFailure(err) {
				return dispatcher.cancel(ctx, claim, "wait_not_current")
			}
			return dispatcher.retry(ctx, claim, "wait_ingress_failed")
		}
		if !accepted {
			return dispatcher.cancel(ctx, claim, "wait_not_current")
		}
		return dispatcher.store.CompleteMonitorAction(ctx, claim)
	case monitor.ActionCreateTask:
		// OM01 has not yet defined a stable monitor source identity plus
		// idempotent Task creation receipt. Never start a Task without it.
		return dispatcher.cancel(ctx, claim, "create_task_contract_missing")
	default:
		return dispatcher.cancel(ctx, claim, "action_not_supported")
	}
}

func (dispatcher *MonitorActionDispatcher) cancel(ctx context.Context, claim MonitorActionClaim, code string) error {
	if err := dispatcher.store.CancelMonitorAction(ctx, claim, code); err != nil {
		return fmt.Errorf("cancel stale monitor action receipt: %w", err)
	}
	return nil
}

func (dispatcher *MonitorActionDispatcher) retry(ctx context.Context, claim MonitorActionClaim, code string) error {
	delay := monitorActionRetryDelay(claim.Attempts)
	if err := dispatcher.store.RetryMonitorAction(ctx, claim, code, delay); err != nil {
		return fmt.Errorf("schedule monitor action retry after %s: %w", code, err)
	}
	return nil
}

func monitorActionMatchesClaim(record monitor.Record, claim MonitorActionClaim) bool {
	if record.ID != claim.MonitorID || record.OwnerID != claim.OwnerID || record.Generation != claim.Generation ||
		record.Version != claim.MonitorVersion || record.AuthorizationVersion != claim.AuthorizationVersion ||
		record.LeaseVersion < claim.ObservationLease || record.Action.Kind != claim.ActionKind ||
		!record.Policy.ExpiresAt.After(time.Now()) || !bytes.Equal(MonitorActionConfigDigest(record.Monitor), claim.ConfigDigest) {
		return false
	}
	if record.Status != monitor.StatusEnabled && record.Status != monitor.StatusSatisfied {
		return false
	}
	if record.LastObservation == nil || record.LastObservation.Outcome != monitor.OutcomeSatisfied {
		return false
	}
	if claim.ActionKind == monitor.ActionResume {
		action := record.Action
		return action.TaskID == claim.TaskID && action.TaskRevision == claim.TaskRevision &&
			action.WaitSequence == claim.WaitSequence && action.EventType == claim.EventType
	}
	return true
}

func isMonitorActionAuthorizationFailure(err error) bool {
	switch domain.CodeOf(err) {
	case domain.CodeForbidden, domain.CodeNotFound, domain.CodeConflict, domain.CodeInvalidState, domain.CodeInvalidArgument:
		return true
	default:
		return false
	}
}

func monitorActionRetryDelay(attempt int32) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	shift := attempt - 1
	if shift > 8 {
		shift = 8
	}
	delay := time.Second * time.Duration(math.Pow(2, float64(shift)))
	if delay > 5*time.Minute {
		return 5 * time.Minute
	}
	return delay
}

// MonitorActionConfigDigest binds an occurrence to the exact source target,
// policy, and action configuration without copying their contents into logs.
func MonitorActionConfigDigest(value monitor.Monitor) []byte {
	data, err := json.Marshal(struct {
		OwnerID        string
		ConversationID string
		Condition      monitor.Condition
		Policy         monitor.Policy
		Action         monitor.Action
	}{value.OwnerID, value.ConversationID, value.Condition, value.Policy, value.Action})
	if err != nil {
		return nil
	}
	digest := sha256.Sum256(data)
	return digest[:]
}
