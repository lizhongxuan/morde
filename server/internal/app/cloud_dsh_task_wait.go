package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

const CloudDSHTaskWaitToolName = "morde_task_wait"

var cloudDSHTaskWaitEventTypes = map[string]struct{}{
	"connector_state_changed": {},
	"device_online":           {},
	"external_confirmation":   {},
	"resource_changed":        {},
	"workspace_changed":       {},
}

// TaskExternalWaitPublicConditions omits provider-specific labels from the Task read model.
func TaskExternalWaitPublicConditions(eventTypes []string) []string {
	conditions := make([]string, 0, len(eventTypes))
	for _, eventType := range eventTypes {
		if _, ok := cloudDSHTaskWaitEventTypes[eventType]; ok {
			conditions = append(conditions, eventType)
		}
	}
	return conditions
}

// CloudDSHTaskWaitStore is the durable store contract used only by the
// checkpointed root-session wait tool. Child Agents cannot release the Task.
type CloudDSHTaskWaitStore interface {
	RegisterTaskWait(context.Context, task.TaskWaitRegistration) (task.TaskWait, error)
	GetTaskWaitByCall(context.Context, string, string, int64, string) (task.TaskWait, []string, bool, error)
	ConsumeTaskWait(context.Context, task.TaskWaitConsumption) (task.TaskWait, []string, error)
}

type cloudDSHTaskWaitArguments struct {
	BlockedRequirementIDs []string `json:"blocked_requirement_ids"`
	ResourceIDs           []string `json:"resource_ids,omitempty"`
	WakeEventTypes        []string `json:"wake_event_types"`
	RecheckAfterSeconds   *int64   `json:"recheck_after_seconds,omitempty"`
	ExpiresAfterSeconds   int64    `json:"expires_after_seconds"`
	ExpiryAction          string   `json:"expiry_action"`
}

func cloudDSHTaskWaitDefinition() AgentToolDefinition {
	parameters := json.RawMessage(`{"type":"object","properties":{"blocked_requirement_ids":{"type":"array","minItems":1,"maxItems":64,"items":{"type":"string","minLength":1,"maxLength":128},"uniqueItems":true},"resource_ids":{"type":"array","maxItems":64,"items":{"type":"string","minLength":1,"maxLength":128},"uniqueItems":true},"wake_event_types":{"type":"array","minItems":1,"maxItems":5,"items":{"type":"string","enum":["connector_state_changed","device_online","external_confirmation","resource_changed","workspace_changed"]},"uniqueItems":true},"recheck_after_seconds":{"type":"integer","minimum":0,"maximum":604800},"expires_after_seconds":{"type":"integer","minimum":60,"maximum":604800},"expiry_action":{"type":"string","enum":["resume","pause"]}},"required":["blocked_requirement_ids","wake_event_types","expires_after_seconds","expiry_action"],"additionalProperties":false}`)
	return AgentToolDefinition{ModelTool: ModelTool{
		Name:        CloudDSHTaskWaitToolName,
		Description: "Wait only when every remaining requirement is blocked by an external condition and no independent work can continue. Bind the wait to the exact blocked requirement IDs and relevant resources. The task resumes on a matching event or scheduled recheck; it never runs while the user is offline.",
		Parameters:  parameters,
	}, WaitCapable: true}
}

func parseCloudDSHTaskWaitArguments(raw string) (cloudDSHTaskWaitArguments, error) {
	validated, err := validateAgentToolArguments(raw)
	if err != nil {
		return cloudDSHTaskWaitArguments{}, domain.InvalidArgument("tool_call.arguments", "Task wait arguments are invalid")
	}
	decoder := json.NewDecoder(strings.NewReader(string(validated)))
	decoder.DisallowUnknownFields()
	var result cloudDSHTaskWaitArguments
	if err := decoder.Decode(&result); err != nil {
		return cloudDSHTaskWaitArguments{}, domain.InvalidArgument("tool_call.arguments", "Task wait arguments are invalid")
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return cloudDSHTaskWaitArguments{}, domain.InvalidArgument("tool_call.arguments", "Task wait arguments are invalid")
	}
	if len(result.BlockedRequirementIDs) == 0 || len(result.BlockedRequirementIDs) > 64 || len(result.ResourceIDs) > 64 ||
		len(result.WakeEventTypes) == 0 || len(result.WakeEventTypes) > len(cloudDSHTaskWaitEventTypes) ||
		result.ExpiresAfterSeconds < 60 || result.ExpiresAfterSeconds > int64((7*24*time.Hour).Seconds()) ||
		(result.RecheckAfterSeconds != nil && (*result.RecheckAfterSeconds < 0 || *result.RecheckAfterSeconds > result.ExpiresAfterSeconds)) ||
		(result.ExpiryAction != string(task.WaitExpiryResume) && result.ExpiryAction != string(task.WaitExpiryPause)) {
		return cloudDSHTaskWaitArguments{}, domain.InvalidArgument("tool_call.arguments", "Task wait conditions are invalid")
	}
	if len(result.BlockedRequirementIDs) == 0 && len(result.ResourceIDs) == 0 {
		return cloudDSHTaskWaitArguments{}, domain.InvalidArgument("tool_call.arguments", "Task wait must identify a blocked requirement or resource")
	}
	for _, value := range append(append([]string(nil), result.BlockedRequirementIDs...), result.ResourceIDs...) {
		if value == "" || strings.TrimSpace(value) != value || len(value) > 128 || !utf8.ValidString(value) || strings.ContainsRune(value, '\x00') {
			return cloudDSHTaskWaitArguments{}, domain.InvalidArgument("tool_call.arguments", "Task wait identifiers are invalid")
		}
	}
	for _, eventType := range result.WakeEventTypes {
		if _, allowed := cloudDSHTaskWaitEventTypes[eventType]; !allowed {
			return cloudDSHTaskWaitArguments{}, domain.InvalidArgument("tool_call.arguments", "Task wait event type is invalid")
		}
	}
	return result, nil
}

func cloudDSHTaskWaitRequirementsExist(plan *task.Plan, requirementIDs []string) bool {
	if plan == nil || plan.RequirementManifest == nil || len(plan.RequirementManifest.Obligations) == 0 {
		return false
	}
	known := make(map[string]struct{}, len(plan.RequirementManifest.Obligations))
	for _, obligation := range plan.RequirementManifest.Obligations {
		known[string(obligation.ID)] = struct{}{}
	}
	for _, requirementID := range requirementIDs {
		if _, ok := known[requirementID]; !ok {
			return false
		}
	}
	return true
}

func cloudDSHTaskWaitPlanConfirmed(details TaskDetails) bool {
	plan, confirmation := details.Plan, details.RequirementManifestConfirmation
	if plan == nil || plan.RequirementManifest == nil || confirmation == nil || details.Task.CurrentRevision == nil ||
		details.Task.DesiredRevision == nil || *details.Task.CurrentRevision != *details.Task.DesiredRevision ||
		confirmation.TaskID != details.Task.ID || confirmation.TaskRevision != *details.Task.CurrentRevision ||
		confirmation.PlanRevision != plan.Revision || confirmation.TaskAuthorizationVersion != details.Task.Authorization.Version ||
		!confirmation.RequirementsCompleteAttested || confirmation.ConfirmedByUserID == "" ||
		details.PlanEventSequence == nil || confirmation.PlanEventSequence != *details.PlanEventSequence {
		return false
	}
	digest, err := plan.RequirementManifestDigest()
	return err == nil && confirmation.ManifestDigest == digest
}

func cloudDSHTaskWaitHasIndependentWork(details TaskDetails) bool {
	if details.Plan != nil {
		for _, step := range details.Plan.Steps {
			if step.Status != task.PlanStepCompleted && step.Status != task.PlanStepBlocked {
				return true
			}
		}
	}
	for _, child := range details.ChildJobs {
		if child.Status != task.StepSucceeded {
			return true
		}
	}
	return false
}

func cloudDSHTaskWaitCheckpointMatches(current task.Task, fence *ModelTaskFence) bool {
	return fence != nil && current.CurrentRevision != nil && current.DesiredRevision != nil &&
		fence.TaskRevision == *current.CurrentRevision && *current.DesiredRevision == *current.CurrentRevision &&
		fence.TaskID == current.ID && fence.OwnerID == current.OwnerID && fence.InitiatorID == current.InitiatorID &&
		fence.AgentSessionID == current.AgentSessionID && fence.AgentRootSessionID == current.AgentSessionID &&
		fence.AgentInstanceID == current.AgentInstanceID && fence.AgentGeneration == current.AgentGeneration &&
		fence.AuthorizationVersion == current.Authorization.Version && fence.LeaseOwner == current.Lease.Owner &&
		fence.LeaseVersion == current.Lease.Version && fence.ThroughSequence == current.CheckpointThroughSequence &&
		len(current.CheckpointDigest) == 32
}

func cloudDSHTaskWaitOperationKey() (string, error) {
	operationKey, err := domain.NewOperationID()
	if err != nil || !domain.ValidOperationID(operationKey) {
		return "", errors.New("Task wait operation identity is unavailable")
	}
	return operationKey, nil
}

func cloudDSHTaskWaitExpiry(now time.Time, args cloudDSHTaskWaitArguments) (recheckAt *time.Time, expiresAt time.Time) {
	expiresAt = now.Add(time.Duration(args.ExpiresAfterSeconds) * time.Second)
	if args.RecheckAfterSeconds != nil && *args.RecheckAfterSeconds > 0 {
		recheck := now.Add(time.Duration(*args.RecheckAfterSeconds) * time.Second)
		recheckAt = &recheck
	}
	return recheckAt, expiresAt
}

func validCloudDSHTaskWaitReceipt(wait task.TaskWait, eventTypes []string, callID string) error {
	if wait.CallID != callID || !wait.State.Valid() || wait.TaskID == "" || wait.OwnerID == "" || wait.TaskRevision < 0 ||
		wait.WaitSequence < 1 || !domain.ValidOperationID(wait.OperationKey) || len(wait.CheckpointDigest) != 32 {
		return fmt.Errorf("Task wait receipt is invalid")
	}
	for _, eventType := range eventTypes {
		if _, allowed := cloudDSHTaskWaitEventTypes[eventType]; !allowed {
			return fmt.Errorf("Task wait receipt event type is invalid")
		}
	}
	return nil
}

func (b *CloudDSHToolBroker) executeTaskWait(ctx context.Context, claimed task.Task, call ModelToolCall) (AgentToolResult, error) {
	args, err := parseCloudDSHTaskWaitArguments(call.Arguments)
	if err != nil {
		return AgentToolResult{}, err
	}
	store, ok := b.store.(CloudDSHTaskWaitStore)
	if !ok {
		return AgentToolResult{}, domain.NewError(domain.CodeUnsupported, "durable Task wait storage is unavailable")
	}
	if call.TaskFence == nil || call.TaskFence.AgentSessionID != call.TaskFence.AgentRootSessionID {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "only the root Task Agent may wait for external conditions")
	}
	details, err := b.currentServerTask(ctx, claimed)
	if err != nil {
		return AgentToolResult{}, err
	}
	current := details.Task
	if !cloudDSHTaskWaitCheckpointMatches(current, call.TaskFence) || current.Status != task.StatusRunning ||
		current.Lease.Owner == "" || current.Lease.Version < 1 || !cloudDSHTaskWaitPlanConfirmed(details) ||
		!cloudDSHTaskWaitRequirementsExist(details.Plan, args.BlockedRequirementIDs) || cloudDSHTaskWaitHasIndependentWork(details) {
		return AgentToolResult{}, domain.NewError(domain.CodeConflict, "Task wait does not match the current revision, plan, Agent, or checkpoint")
	}
	wait, eventTypes, found, err := store.GetTaskWaitByCall(ctx, current.ID, current.OwnerID, call.TaskFence.TaskRevision, call.CallID)
	if err != nil {
		return AgentToolResult{}, err
	}
	if found {
		if err := validCloudDSHTaskWaitReceipt(wait, eventTypes, call.CallID); err != nil ||
			wait.TaskID != current.ID || wait.OwnerID != current.OwnerID || wait.TaskRevision != call.TaskFence.TaskRevision ||
			wait.AgentSessionID != current.AgentSessionID || wait.CheckpointThroughSequence != current.CheckpointThroughSequence ||
			!bytes.Equal(wait.CheckpointDigest, current.CheckpointDigest) ||
			!sameCloudDSHTaskWaitStrings(wait.BlockedRequirementIDs, args.BlockedRequirementIDs) ||
			!sameCloudDSHTaskWaitStrings(wait.ResourceIDs, args.ResourceIDs) ||
			!sameCloudDSHTaskWaitStrings(wait.WakeEventTypes, args.WakeEventTypes) || string(wait.ExpiryAction) != args.ExpiryAction {
			return AgentToolResult{}, domain.NewError(domain.CodeIdempotencyConflict, "Task wait call does not match its pinned receipt")
		}
		if wait.State == task.WaitStateReady || wait.State == task.WaitStateConsumed {
			consumed, observed, err := store.ConsumeTaskWait(ctx, task.TaskWaitConsumption{
				TaskID: current.ID, OwnerID: current.OwnerID, TaskRevision: call.TaskFence.TaskRevision,
				CallID: call.CallID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
				AuthorizationVersion: current.Authorization.Version, RootSessionID: current.AgentSessionID,
				CheckpointThroughSequence: current.CheckpointThroughSequence, CheckpointDigest: append([]byte(nil), current.CheckpointDigest...),
			})
			if err != nil {
				return AgentToolResult{}, err
			}
			if err := validCloudDSHTaskWaitReceipt(consumed, observed, call.CallID); err != nil || consumed.State != task.WaitStateConsumed {
				return AgentToolResult{}, domain.NewError(domain.CodeConflict, "Task wait result could not be durably consumed")
			}
			return AgentToolResult{Status: AgentToolSucceeded, Output: cloudDSHTaskWaitOutput(consumed, observed)}, nil
		}
		if wait.State != task.WaitStatePrepared {
			return AgentToolResult{}, domain.NewError(domain.CodeConflict, "Task wait is not eligible for this call")
		}
		registration := wait.TaskWaitRegistration
		registration.LeaseOwner, registration.LeaseVersion = current.Lease.Owner, current.Lease.Version
		registration.AuthorizationVersion = current.Authorization.Version
		registration.AgentInstanceID, registration.AgentGeneration = current.AgentInstanceID, current.AgentGeneration
		registration.AgentSessionID = current.AgentSessionID
		registration.CheckpointThroughSequence = current.CheckpointThroughSequence
		registration.CheckpointDigest = append([]byte(nil), current.CheckpointDigest...)
		wait, err = store.RegisterTaskWait(ctx, registration)
		if err != nil {
			return AgentToolResult{}, err
		}
	} else {
		operationKey, err := cloudDSHTaskWaitOperationKey()
		if err != nil {
			return AgentToolResult{}, err
		}
		now := time.Now().UTC()
		recheckAt, expiresAt := cloudDSHTaskWaitExpiry(now, args)
		wait, err = store.RegisterTaskWait(ctx, task.TaskWaitRegistration{
			TaskID: current.ID, OwnerID: current.OwnerID, TaskRevision: call.TaskFence.TaskRevision,
			CallID: call.CallID, OperationKey: operationKey, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
			AuthorizationVersion: current.Authorization.Version, AgentInstanceID: current.AgentInstanceID,
			AgentGeneration: current.AgentGeneration, AgentSessionID: current.AgentSessionID,
			CheckpointThroughSequence: current.CheckpointThroughSequence, CheckpointDigest: append([]byte(nil), current.CheckpointDigest...),
			BlockedRequirementIDs: append([]string(nil), args.BlockedRequirementIDs...), ResourceIDs: append([]string(nil), args.ResourceIDs...),
			WakeEventTypes: append([]string(nil), args.WakeEventTypes...), RecheckAt: recheckAt,
			ExpiresAt: expiresAt, ExpiryAction: task.WaitExpiryAction(args.ExpiryAction),
		})
		if err != nil {
			return AgentToolResult{}, err
		}
	}
	if wait.State != task.WaitStatePrepared {
		return AgentToolResult{}, domain.NewError(domain.CodeConflict, "Task wait registration is not prepared")
	}
	waitEvent, err := json.Marshal(map[string]any{
		"status": string(task.StatusQueued), "reason": task.WaitingReasonExternalConditions,
		"task_revision": call.TaskFence.TaskRevision, "wait_seq": wait.WaitSequence, "operation_key": wait.OperationKey,
		"blocked_requirement_ids": wait.BlockedRequirementIDs, "resource_ids": wait.ResourceIDs,
		"wake_event_types": wait.WakeEventTypes, "recheck_at": wait.RecheckAt, "expires_at": wait.ExpiresAt,
		"expiry_action": wait.ExpiryAction,
	})
	if err != nil {
		return AgentToolResult{}, errors.New("Task wait event could not be encoded")
	}
	if _, err := b.store.CommitTaskProgress(ctx, TaskProgress{
		TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		Status: task.StatusQueued, CurrentStep: current.CurrentStep, Result: current.Result,
		WaitingReason: task.WaitingReasonExternalConditions, Usage: cloneTaskUsage(current.Usage),
		Event: task.Event{TaskID: current.ID, Type: "task.status", Payload: waitEvent},
	}); err != nil {
		return AgentToolResult{}, err
	}
	return AgentToolResult{Status: AgentToolNeedsUser, WaitingReason: task.WaitingReasonExternalConditions,
		Output: "The Task is waiting for a matching external event or scheduled recheck."}, nil
}

func sameCloudDSHTaskWaitStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	left = append([]string(nil), left...)
	right = append([]string(nil), right...)
	sort.Strings(left)
	sort.Strings(right)
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func cloudDSHTaskWaitOutput(wait task.TaskWait, eventTypes []string) string {
	message := "The scheduled recheck is due. Re-check the listed requirements before reporting; the wait itself is not evidence."
	if len(eventTypes) > 0 {
		eventTypes = append([]string(nil), eventTypes...)
		sort.Strings(eventTypes)
		message = "External condition event(s) arrived: " + strings.Join(eventTypes, ", ") + ". Re-check the listed requirements before reporting; the event itself is not evidence."
	} else if !wait.ExpiresAt.After(time.Now()) {
		message = "The external wait expired. Re-check the listed requirements and report any condition that remains blocked; expiry is not evidence."
	}
	return message + " Blocked requirement IDs: " + strings.Join(wait.BlockedRequirementIDs, ", ") + "."
}
