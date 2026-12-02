package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/host"
	"morde/server/internal/domain/task"
)

func TestPostgresRunningStepClarificationStaysLeasedUntilCheckpointAck(t *testing.T) {
	fixture := newAgentMessageReceiptFixture(t)
	ctx := context.Background()
	details, err := fixture.store.GetTask(ctx, fixture.taskID, fixture.ownerID)
	if err != nil || details.Task.CurrentRevision == nil {
		t.Fatalf("load current Task revision: revision=%v err=%v", details.Task.CurrentRevision, err)
	}
	current := details.Task
	if _, err := saveTaskGateCheckpoint(t, fixture.service, fixture.fence, 0); err != nil {
		t.Fatalf("save initial Agent checkpoint: %v", err)
	}
	request, progress := stepClarificationProgress(t, current, fixture.fence, 1)
	if _, err := fixture.store.CommitTaskProgress(ctx, progress); err != nil {
		t.Fatalf("commit running step clarification: %v", err)
	}
	before, err := fixture.store.GetTask(ctx, fixture.taskID, fixture.ownerID)
	if err != nil || before.Task.Status != task.StatusRunning || before.Task.Lease.Owner != current.Lease.Owner ||
		before.Task.Lease.Version != current.Lease.Version || len(before.ClarificationRequests) != 1 ||
		before.ClarificationRequests[0].WaitScope != task.WaitScopeStep {
		t.Fatalf("step clarification changed Task lease/state: task=%#v requests=%#v err=%v", before.Task, before.ClarificationRequests, err)
	}

	answers := []task.ClarificationAnswer{{QuestionID: "environment", OptionIDs: []string{"staging"}}}
	answersJSON, err := json.Marshal(answers)
	if err != nil {
		t.Fatal(err)
	}
	record := app.IdempotencyRecord{OwnerID: fixture.ownerID, Operation: "task.clarification.structured_answer", Key: "deferred-gate-answer",
		RequestHash: hashBytes(string(answersJSON)), ResourceID: fixture.taskID, RelatedID: request.ID}
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE tasks SET current_revision=current_revision+1,desired_revision=desired_revision+1 WHERE id=$1`, fixture.taskID); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.AnswerStructuredClarificationRequest(ctx, record, fixture.taskID, request.ID, request.Version, answers); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("answer after Task revision change = %v; want conflict", err)
	}
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE tasks SET current_revision=$2,desired_revision=$2 WHERE id=$1`, fixture.taskID, *current.CurrentRevision); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE tasks SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, fixture.taskID); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.AnswerStructuredClarificationRequest(ctx, record, fixture.taskID, request.ID, request.Version, answers); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("answer after lease expiry = %v; want conflict", err)
	}
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE tasks SET lease_expires_at=clock_timestamp()+interval '1 hour' WHERE id=$1`, fixture.taskID); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.AnswerStructuredClarificationRequest(ctx, record, fixture.taskID, request.ID, request.Version, answers); err != nil {
		t.Fatalf("answer running step clarification: %v", err)
	}
	if err := fixture.store.AnswerStructuredClarificationRequest(ctx, record, fixture.taskID, request.ID, request.Version, answers); err != nil {
		t.Fatalf("idempotent answer replay: %v", err)
	}
	after, err := fixture.store.GetTask(ctx, fixture.taskID, fixture.ownerID)
	if err != nil || after.Task.Status != task.StatusRunning || after.Task.Lease.Owner != current.Lease.Owner ||
		after.Task.Lease.Version != current.Lease.Version || len(after.ClarificationRequests) != 1 ||
		after.ClarificationRequests[0].Status != task.ClarificationAnswered || after.ClarificationRequests[0].AnswerFormat != task.ClarificationAnswerStructured {
		t.Fatalf("answer changed running Task lease or duplicated request: task=%#v requests=%#v err=%v", after.Task, after.ClarificationRequests, err)
	}
	var answerEvents int
	if err := fixture.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_events WHERE task_id=$1 AND payload->>'clarification_id'=$2`,
		fixture.taskID, request.ID).Scan(&answerEvents); err != nil || answerEvents != 1 {
		t.Fatalf("clarification answer events=%d err=%v; want one", answerEvents, err)
	}

	outbox, err := fixture.service.PendingTaskGateResolutions(ctx, fixture.fence)
	if err != nil || len(outbox) != 1 || outbox[0].RequestID != request.ID || outbox[0].RequestVersion != request.Version ||
		outbox[0].TaskRevision != *current.CurrentRevision || outbox[0].Kind != "clarification" || outbox[0].Decision != "answered" ||
		outbox[0].StepID != request.BlockedStepID || outbox[0].CallID != request.CallID || outbox[0].ToolName != request.ToolName ||
		!bytes.Equal(outbox[0].RequestHash, request.RequestHash) || outbox[0].OperationKey != request.OperationKey ||
		outbox[0].OperationID != "" || outbox[0].Answer != after.ClarificationRequests[0].Answer ||
		!json.Valid(outbox[0].StructuredAnswer) || string(outbox[0].StructuredAnswer) != outbox[0].Answer {
		t.Fatalf("pending gate resolution=%#v err=%v", outbox, err)
	}
	replayedOutbox, err := fixture.service.PendingTaskGateResolutions(ctx, fixture.fence)
	if err != nil || len(replayedOutbox) != 1 || replayedOutbox[0].RequestID != outbox[0].RequestID ||
		!bytes.Equal(replayedOutbox[0].RequestHash, outbox[0].RequestHash) || replayedOutbox[0].Answer != outbox[0].Answer {
		t.Fatalf("unacknowledged gate resolution was not durably reread: %#v err=%v", replayedOutbox, err)
	}
	checkpointDigest, err := saveTaskGateCheckpoint(t, fixture.service, fixture.fence, 1)
	if err != nil {
		t.Fatalf("save followup checkpoint: %v", err)
	}
	ack := app.AgentTaskGateResolutionAck{TaskID: fixture.taskID, RequestID: request.ID, RequestVersion: request.Version,
		TaskRevision: *current.CurrentRevision, CheckpointThrough: 1, CheckpointDigest: checkpointDigest}
	if err := fixture.service.AcknowledgeTaskGateResolution(ctx, fixture.fence, ack); err != nil {
		t.Fatalf("acknowledge step clarification resolution: %v", err)
	}
	if err := fixture.service.AcknowledgeTaskGateResolution(ctx, fixture.fence, ack); err != nil {
		t.Fatalf("idempotent resolution acknowledgement: %v", err)
	}
	outbox, err = fixture.service.PendingTaskGateResolutions(ctx, fixture.fence)
	if err != nil || len(outbox) != 0 {
		t.Fatalf("acknowledged resolution remained in outbox: %#v err=%v", outbox, err)
	}
	after, err = fixture.store.GetTask(ctx, fixture.taskID, fixture.ownerID)
	if err != nil || len(after.ClarificationRequests) != 1 || after.ClarificationRequests[0].ResolutionAckAt == nil {
		t.Fatalf("resolution acknowledgement was not projected: requests=%#v err=%v", after.ClarificationRequests, err)
	}
}

func TestPostgresRunningStepApprovalResolvesWithoutQueueOrOperationFabrication(t *testing.T) {
	fixture := newRunningStepApprovalFixture(t)
	ctx := context.Background()
	current, request, requestHash := commitRunningStepApprovalGate(t, fixture)
	revision := *current.CurrentRevision
	modelFence := app.ModelTaskFence{TaskID: current.ID, OwnerID: current.OwnerID, InitiatorID: current.InitiatorID,
		TaskRevision: revision, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		AgentInstanceID: fixture.fence.AgentInstanceID, AgentGeneration: fixture.fence.AgentGeneration,
		AgentSessionID: fixture.fence.AgentSessionID, AgentRootSessionID: fixture.fence.AgentSessionID,
		AuthorizationVersion: fixture.fence.AuthorizationVersion, EngineVersion: fixture.fence.EngineVersion,
		ProfileVersion: fixture.fence.ProfileVersion, ThroughSequence: 0}
	call := app.ModelToolCall{CallID: request.CallID, Name: request.ToolName, Arguments: request.Content, TaskFence: &modelFence}
	if admission, err := fixture.store.AdmitAgentToolCall(ctx, call, false); err != nil || admission.Status != app.AgentToolCallAdmitted {
		t.Fatalf("admit original tool call: admission=%+v err=%v", admission, err)
	}
	before, err := fixture.store.GetTask(ctx, current.ID, fixture.ownerID)
	if err != nil || before.Task.Status != task.StatusRunning || before.Task.Lease.Owner != current.Lease.Owner ||
		before.Task.Lease.Version != current.Lease.Version || before.PendingRequest == nil || before.PendingRequest.WaitScope != task.WaitScopeStep {
		t.Fatalf("approval gate changed Task lease/state: task=%#v pending=%#v err=%v", before.Task, before.PendingRequest, err)
	}
	record := app.IdempotencyRecord{OwnerID: fixture.ownerID, Operation: "task.pending.respond", Key: "step-approval-answer",
		RequestHash: hashBytes("approve exact command"), ResourceID: current.ID, RelatedID: request.ID}
	if err := fixture.store.RespondToPendingRequest(ctx, record, current.ID, request.ID, request.Version, task.PendingDecisionApprove); err != nil {
		t.Fatalf("approve running step gate: %v", err)
	}
	if err := fixture.store.RespondToPendingRequest(ctx, record, current.ID, request.ID, request.Version, task.PendingDecisionApprove); err != nil {
		t.Fatalf("idempotent approval replay: %v", err)
	}
	after, err := fixture.store.GetTask(ctx, current.ID, fixture.ownerID)
	if err != nil || after.Task.Status != task.StatusRunning || after.Task.Lease.Owner != current.Lease.Owner ||
		after.Task.Lease.Version != current.Lease.Version || after.PendingRequest == nil ||
		after.PendingRequest.Status != task.PendingRequestApproved || after.PendingRequest.Decision != task.PendingDecisionApprove {
		t.Fatalf("approval changed running Task lease or decision: task=%#v pending=%#v err=%v", after.Task, after.PendingRequest, err)
	}
	var approvalEvents, operationRows int
	if err := fixture.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_events WHERE task_id=$1 AND payload->>'pending_id'=$2`,
		current.ID, request.ID).Scan(&approvalEvents); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_operations WHERE task_id=$1 AND operation_key=$2`,
		current.ID, request.OperationKey).Scan(&operationRows); err != nil {
		t.Fatal(err)
	}
	if approvalEvents != 1 || operationRows != 0 {
		t.Fatalf("approval events=%d operation rows=%d; want one event and no fabricated operation", approvalEvents, operationRows)
	}
	outbox, err := fixture.service.PendingTaskGateResolutions(ctx, fixture.fence)
	if err != nil || len(outbox) != 1 || outbox[0].Kind != "approval" || outbox[0].Decision != string(task.PendingDecisionApprove) ||
		outbox[0].OperationID != "" || !bytes.Equal(outbox[0].RequestHash, requestHash) {
		t.Fatalf("approved gate resolution=%#v err=%v", outbox, err)
	}
	checkpointDigest, err := saveTaskGateCheckpoint(t, fixture.service, fixture.fence, 1)
	if err != nil {
		t.Fatalf("save approval followup checkpoint: %v", err)
	}
	modelFence.ThroughSequence = 1
	if _, err := fixture.store.AdmitAgentToolCall(ctx, call, true); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("advance a call without the exact gate decision: %v", err)
	}
	call.GateResolution = &app.AgentToolDeferredGate{RequestID: request.ID, RequestVersion: request.Version,
		RequestKind: "approval", TaskRevision: revision, StepID: request.BlockedStepID, CallID: request.CallID, ToolName: request.ToolName,
		RequestHash: requestHash, OperationKey: request.OperationKey}
	stale := *call.GateResolution
	stale.RequestVersion++
	staleCall := call
	staleCall.GateResolution = &stale
	if _, err := fixture.store.AdmitAgentToolCall(ctx, staleCall, true); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("advance a call using a stale approval version: %v", err)
	}
	changedCall := call
	changedCall.Arguments = `{"command":"echo changed"}`
	if _, err := fixture.store.AdmitAgentToolCall(ctx, changedCall, true); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("advance a call using a different request digest: %v", err)
	}
	if admission, err := fixture.store.AdmitAgentToolCall(ctx, call, true); err != nil || admission.Status != app.AgentToolCallAdmitted {
		t.Fatalf("resume exact approval under the still-running lease: admission=%+v err=%v", admission, err)
	}
	ack := app.AgentTaskGateResolutionAck{TaskID: current.ID, RequestID: request.ID, RequestVersion: request.Version,
		TaskRevision: revision, CheckpointThrough: 1, CheckpointDigest: checkpointDigest}
	if err := fixture.service.AcknowledgeTaskGateResolution(ctx, fixture.fence, ack); err != nil {
		t.Fatalf("acknowledge approval: %v", err)
	}
	outbox, err = fixture.service.PendingTaskGateResolutions(ctx, fixture.fence)
	if err != nil || len(outbox) != 0 {
		t.Fatalf("acknowledged approval remained in outbox: %#v err=%v", outbox, err)
	}
}

func TestPostgresExpiredRunningStepApprovalDoesNotRequeueOrBumpLease(t *testing.T) {
	fixture := newRunningStepApprovalFixture(t)
	ctx := context.Background()
	current, request, requestHash := commitRunningStepApprovalGate(t, fixture)
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE task_pending_requests SET created_at=clock_timestamp()-interval '1 hour',
  expires_at=clock_timestamp()-interval '1 second'
WHERE task_id=$1 AND id=$2 AND version=$3`, current.ID, request.ID, request.Version); err != nil {
		t.Fatal(err)
	}
	expired, err := fixture.store.ExpireNextPendingRequest(ctx)
	if err != nil || !expired {
		t.Fatalf("expire due running approval: expired=%t err=%v", expired, err)
	}
	after, err := fixture.store.GetTask(ctx, current.ID, fixture.ownerID)
	if err != nil || after.Task.Status != task.StatusRunning || after.Task.Lease.Owner != current.Lease.Owner ||
		after.Task.Lease.Version != current.Lease.Version || after.PendingRequest == nil ||
		after.PendingRequest.Status != task.PendingRequestExpired || after.PendingRequest.Decision != task.PendingDecisionReject {
		t.Fatalf("expired running gate requeued or bumped its lease: task=%#v pending=%#v err=%v", after.Task, after.PendingRequest, err)
	}
	outbox, err := fixture.service.PendingTaskGateResolutions(ctx, fixture.fence)
	if err != nil || len(outbox) != 1 || outbox[0].RequestID != request.ID ||
		outbox[0].Decision != string(task.PendingDecisionReject) || !bytes.Equal(outbox[0].RequestHash, requestHash) {
		t.Fatalf("expired gate resolution=%#v err=%v", outbox, err)
	}
	checkpointDigest, err := saveTaskGateCheckpoint(t, fixture.service, fixture.fence, 1)
	if err != nil {
		t.Fatalf("save expiration followup checkpoint: %v", err)
	}
	ack := app.AgentTaskGateResolutionAck{TaskID: current.ID, RequestID: request.ID, RequestVersion: request.Version,
		TaskRevision: *current.CurrentRevision, CheckpointThrough: 1, CheckpointDigest: checkpointDigest}
	if err := fixture.service.AcknowledgeTaskGateResolution(ctx, fixture.fence, ack); err != nil {
		t.Fatalf("acknowledge expired approval: %v", err)
	}
}

func TestPostgresRenewedApprovalParksFromOriginalCheckpoint(t *testing.T) {
	fixture := newRunningStepApprovalFixture(t)
	current, original, renewed := commitRenewedStepApproval(t, fixture)
	ctx := context.Background()
	outbox, err := fixture.service.PendingTaskGateResolutions(ctx, fixture.fence)
	if err != nil || len(outbox) != 0 {
		t.Fatalf("old approval escaped while its renewal was pending: %+v, %v", outbox, err)
	}
	if err := fixture.store.ParkTaskForPendingGate(ctx, current, original.ID, original.Version); err != nil {
		t.Fatalf("park renewed approval after restoring its original checkpoint: %v", err)
	}
	parked, err := fixture.store.GetTask(ctx, current.ID, fixture.ownerID)
	if err != nil || parked.Task.Status != task.StatusWaitingUser || parked.Task.Lease.Owner != "" ||
		parked.PendingRequest == nil || parked.PendingRequest.ID != renewed.ID || parked.PendingRequest.Status != task.PendingRequestPending {
		t.Fatalf("Task did not wait for the renewed approval: task=%+v, pending=%+v, err=%v", parked.Task, parked.PendingRequest, err)
	}
	if err := fixture.store.ParkTaskForPendingGate(ctx, current, original.ID, original.Version); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("stale Worker parked the Task twice: %v", err)
	}
}

func TestPostgresRenewedApprovalAcknowledgesOneCheckpointedCall(t *testing.T) {
	for _, decision := range []task.PendingDecision{task.PendingDecisionApprove, task.PendingDecisionReject} {
		t.Run(string(decision), func(t *testing.T) {
			fixture := newRunningStepApprovalFixture(t)
			current, original, renewed := commitRenewedStepApproval(t, fixture)
			ctx := context.Background()
			checkpointDigest, err := saveTaskGateCheckpoint(t, fixture.service, fixture.fence, 1)
			if err != nil {
				t.Fatal(err)
			}
			ack := app.AgentTaskGateResolutionAck{TaskID: current.ID, RequestID: original.ID, RequestVersion: original.Version,
				TaskRevision: *current.CurrentRevision, CheckpointThrough: 1, CheckpointDigest: checkpointDigest}
			if err := fixture.service.AcknowledgeTaskGateResolution(ctx, fixture.fence, ack); domain.CodeOf(err) != domain.CodeConflict {
				t.Fatalf("acknowledged an unresolved renewed approval: %v", err)
			}
			record := app.IdempotencyRecord{OwnerID: fixture.ownerID, Operation: "task.pending.respond", Key: "renewed-step-response",
				RequestHash: hashBytes(string(decision)), ResourceID: current.ID, RelatedID: renewed.ID}
			if err := fixture.store.RespondToPendingRequest(ctx, record, current.ID, renewed.ID, renewed.Version, decision); err != nil {
				t.Fatalf("answer renewed approval: %v", err)
			}
			outbox, err := fixture.service.PendingTaskGateResolutions(ctx, fixture.fence)
			if err != nil || len(outbox) != 1 || outbox[0].RequestID != original.ID ||
				outbox[0].RequestVersion != original.Version || outbox[0].Decision != string(decision) {
				t.Fatalf("renewed decision lost its original checkpoint binding: %+v, %v", outbox, err)
			}
			checkpointDigest, err = saveTaskGateCheckpoint(t, fixture.service, fixture.fence, 2)
			if err != nil {
				t.Fatal(err)
			}
			ack.CheckpointThrough, ack.CheckpointDigest = 2, checkpointDigest
			if err := fixture.service.AcknowledgeTaskGateResolution(ctx, fixture.fence, ack); err != nil {
				t.Fatalf("acknowledge renewed decision: %v", err)
			}
			if err := fixture.service.AcknowledgeTaskGateResolution(ctx, fixture.fence, ack); err != nil {
				t.Fatalf("replay renewed decision acknowledgement: %v", err)
			}
			var acknowledged int
			if err := fixture.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_pending_requests
WHERE task_id=$1 AND id IN ($2,$3) AND resolution_ack_at IS NOT NULL`, current.ID, original.ID, renewed.ID).Scan(&acknowledged); err != nil || acknowledged != 2 {
				t.Fatalf("acknowledged %d matching approval decisions: %v", acknowledged, err)
			}
			outbox, err = fixture.service.PendingTaskGateResolutions(ctx, fixture.fence)
			if err != nil || len(outbox) != 0 {
				t.Fatalf("acknowledged renewed decision remained in outbox: %+v, %v", outbox, err)
			}
		})
	}
}

func TestPostgresRenewedApprovalResponseAndParkRace(t *testing.T) {
	fixture := newRunningStepApprovalFixture(t)
	current, original, renewed := commitRenewedStepApproval(t, fixture)
	ctx := context.Background()
	record := app.IdempotencyRecord{OwnerID: fixture.ownerID, Operation: "task.pending.respond", Key: "renewed-step-race",
		RequestHash: hashBytes("approve during park"), ResourceID: current.ID, RelatedID: renewed.ID}
	start := make(chan struct{})
	var parkErr, responseErr error
	var group sync.WaitGroup
	group.Add(2)
	go func() {
		defer group.Done()
		<-start
		parkErr = fixture.store.ParkTaskForPendingGate(ctx, current, original.ID, original.Version)
	}()
	go func() {
		defer group.Done()
		<-start
		responseErr = fixture.store.RespondToPendingRequest(ctx, record, current.ID, renewed.ID, renewed.Version, task.PendingDecisionApprove)
	}()
	close(start)
	group.Wait()
	if responseErr != nil || parkErr != nil && domain.CodeOf(parkErr) != domain.CodeConflict {
		t.Fatalf("approval/park race failed: response=%v, park=%v", responseErr, parkErr)
	}
	details, err := fixture.store.GetTask(ctx, current.ID, fixture.ownerID)
	if err != nil || details.PendingRequest == nil || details.PendingRequest.ID != renewed.ID ||
		details.PendingRequest.Status != task.PendingRequestApproved {
		t.Fatalf("approval/park race lost its decision: pending=%+v, err=%v", details.PendingRequest, err)
	}
	if parkErr == nil && details.Task.Status != task.StatusQueued ||
		parkErr != nil && details.Task.Status != task.StatusRunning {
		t.Fatalf("approval/park race left Task in %q with park error %v", details.Task.Status, parkErr)
	}
}

func commitRenewedStepApproval(t *testing.T, fixture runningStepApprovalFixture) (task.Task, *task.PendingRequest, *task.PendingRequest) {
	t.Helper()
	ctx := context.Background()
	current, original, requestHash := commitRunningStepApprovalGate(t, fixture)
	record := app.IdempotencyRecord{OwnerID: fixture.ownerID, Operation: "task.pending.respond", Key: "original-step-response",
		RequestHash: hashBytes("approve original"), ResourceID: current.ID, RelatedID: original.ID}
	if err := fixture.store.RespondToPendingRequest(ctx, record, current.ID, original.ID, original.Version, task.PendingDecisionApprove); err != nil {
		t.Fatalf("answer original approval: %v", err)
	}
	details, err := fixture.store.GetTask(ctx, current.ID, fixture.ownerID)
	if err != nil {
		t.Fatalf("read original approval step: %+v, %v", details.Steps, err)
	}
	var step task.Step
	for _, item := range details.Steps {
		if item.ID == original.BlockedStepID {
			step = item
			break
		}
	}
	if step.ID == "" {
		t.Fatalf("original approval step is missing: %+v", details.Steps)
	}
	id, err := domain.NewPendingRequestID()
	if err != nil {
		t.Fatal(err)
	}
	renewed := *original
	renewed.ID, renewed.Version = id, original.Version+1
	payload, err := json.Marshal(map[string]any{"step_id": step.ID, "sequence": step.Sequence, "kind": step.Kind,
		"status": step.Status, "title": step.Title, "summary": step.Summary, "usage_tool_calls": details.Task.Usage.ToolCalls,
		"usage_active_seconds": details.Task.Usage.ActiveSeconds, "usage_model_tokens_known": false,
		"detail": map[string]any{"pending_id": renewed.ID, "pending_version": renewed.Version, "call_id": renewed.CallID}})
	if err != nil {
		t.Fatal(err)
	}
	progress := app.TaskProgress{TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		Status: task.StatusRunning, CurrentStep: step.ID, Usage: details.Task.Usage, Steps: []task.Step{step},
		Event: task.Event{TaskID: current.ID, Type: "task.step", Payload: payload}, PendingRequest: &renewed,
		ToolCall: &app.TaskToolCallProgress{AgentSessionID: fixture.fence.AgentSessionID, AgentInstanceID: fixture.fence.AgentInstanceID,
			AgentGeneration: fixture.fence.AgentGeneration, AuthorizationVersion: fixture.fence.AuthorizationVersion,
			TaskRevision: *current.CurrentRevision, CallKey: renewed.CallID, ToolName: renewed.ToolName, RequestDigest: requestHash,
			Phase: "prepare", DetailState: "not_recorded"}}
	if _, err := fixture.store.CommitTaskProgress(ctx, progress); err != nil {
		t.Fatalf("create renewed approval on the original step: %v", err)
	}
	return current, original, &renewed
}

func commitRunningStepApprovalGate(t *testing.T, fixture runningStepApprovalFixture) (task.Task, *task.PendingRequest, []byte) {
	t.Helper()
	ctx := context.Background()
	details, err := fixture.store.GetTask(ctx, fixture.task.ID, fixture.ownerID)
	if err != nil || details.Task.CurrentRevision == nil {
		t.Fatalf("load Task: task=%#v err=%v", details.Task, err)
	}
	current := details.Task
	if _, err := saveTaskGateCheckpoint(t, fixture.service, fixture.fence, 0); err != nil {
		t.Fatalf("save initial Agent checkpoint: %v", err)
	}
	stepID, err := domain.NewStepID()
	if err != nil {
		t.Fatal(err)
	}
	requestID, err := domain.NewPendingRequestID()
	if err != nil {
		t.Fatal(err)
	}
	callID := "call-step-approval"
	toolName := "shell.exec"
	requestHash, err := app.AgentToolCallRequestDigest(app.ModelToolCall{Name: toolName, Arguments: `{"command":"echo ready"}`})
	if err != nil {
		t.Fatal(err)
	}
	revision := *current.CurrentRevision
	request := &task.PendingRequest{ID: requestID, TaskID: current.ID, Version: 1, WaitScope: task.WaitScopeStep,
		BlockedStepID: stepID, OperationKey: app.AgentOperationKey(callID), TaskRevision: &revision, Kind: "approval",
		Title: "Approve exact command", Object: "workspace command", Content: `{"command":"echo ready"}`,
		Impact: "Runs one command in the authorized workspace.", CallID: callID, ToolName: toolName,
		RequestHash: requestHash[:], RuntimeGeneration: fixture.host.RuntimeGeneration, RuntimeInstanceID: fixture.host.RuntimeInstanceID,
		ControlVersion: fixture.host.ControlVersion, Status: task.PendingRequestPending}
	usage := current.Usage
	usage.ToolCalls++
	step := task.Step{ID: stepID, TaskID: current.ID, Sequence: 1, Kind: "tool", Status: task.StepWaitingUser,
		Title: "Approval required: shell.exec", Summary: request.Content, TaskRevision: &revision}
	payload, err := json.Marshal(map[string]any{"step_id": step.ID, "sequence": step.Sequence, "kind": step.Kind,
		"status": step.Status, "title": step.Title, "summary": step.Summary, "usage_tool_calls": usage.ToolCalls,
		"usage_active_seconds": usage.ActiveSeconds, "usage_model_tokens_known": false,
		"detail": map[string]any{"pending_id": request.ID, "pending_version": request.Version, "call_id": callID}})
	if err != nil {
		t.Fatal(err)
	}
	progress := app.TaskProgress{TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		Status: task.StatusRunning, CurrentStep: stepID, Usage: usage, Steps: []task.Step{step},
		Event: task.Event{TaskID: current.ID, Type: "task.step", Payload: payload}, PendingRequest: request,
		ToolCall: &app.TaskToolCallProgress{AgentSessionID: fixture.fence.AgentSessionID, AgentInstanceID: fixture.fence.AgentInstanceID,
			AgentGeneration: fixture.fence.AgentGeneration, AuthorizationVersion: fixture.fence.AuthorizationVersion,
			TaskRevision: revision, CallKey: callID, ToolName: toolName, RequestDigest: requestHash[:],
			Phase: "prepare", DetailState: "not_recorded"}}
	if _, err := fixture.store.CommitTaskProgress(ctx, progress); err != nil {
		t.Fatalf("commit running approval gate: %v", err)
	}
	return current, request, append([]byte(nil), requestHash[:]...)
}

func TestPostgresParkTaskForPendingGateReleasesOnlyMatchingLease(t *testing.T) {
	fixture := newAgentMessageReceiptFixture(t)
	ctx := context.Background()
	details, err := fixture.store.GetTask(ctx, fixture.taskID, fixture.ownerID)
	if err != nil || details.Task.CurrentRevision == nil {
		t.Fatalf("load Task: task=%#v err=%v", details.Task, err)
	}
	request, progress := stepClarificationProgress(t, details.Task, fixture.fence, 1)
	if _, err := fixture.store.CommitTaskProgress(ctx, progress); err != nil {
		t.Fatalf("commit step gate: %v", err)
	}
	stale := details.Task
	stale.Lease.Version++
	if err := fixture.store.ParkTaskForPendingGate(ctx, stale, request.ID, request.Version); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("park with stale lease fence = %v; want conflict", err)
	}
	stillRunning, err := fixture.store.GetTask(ctx, fixture.taskID, fixture.ownerID)
	if err != nil || stillRunning.Task.Status != task.StatusRunning || stillRunning.Task.Lease.Owner != details.Task.Lease.Owner ||
		stillRunning.Task.Lease.Version != details.Task.Lease.Version {
		t.Fatalf("stale park changed Task lease: task=%#v err=%v", stillRunning.Task, err)
	}
	if err := fixture.store.ParkTaskForPendingGate(ctx, stillRunning.Task, request.ID, request.Version); err != nil {
		t.Fatalf("park matching pending gate: %v", err)
	}
	parked, err := fixture.store.GetTask(ctx, fixture.taskID, fixture.ownerID)
	if err != nil || parked.Task.Status != task.StatusWaitingUser || parked.Task.Lease.Owner != "" ||
		parked.Task.Lease.Version != details.Task.Lease.Version {
		t.Fatalf("matching gate was not atomically parked: task=%#v err=%v", parked.Task, err)
	}
	if err := fixture.store.ParkTaskForPendingGate(ctx, stillRunning.Task, request.ID, request.Version); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("repeat park with old fence = %v; want conflict", err)
	}
	parkedAgain, err := fixture.store.GetTask(ctx, fixture.taskID, fixture.ownerID)
	if err != nil || parkedAgain.Task.Lease.Version != parked.Task.Lease.Version || parkedAgain.Task.Lease.Owner != "" {
		t.Fatalf("stale repeat park released another lease: task=%#v err=%v", parkedAgain.Task, err)
	}
	answers := []task.ClarificationAnswer{{QuestionID: "environment", OptionIDs: []string{"staging"}}}
	answersJSON, err := json.Marshal(answers)
	if err != nil {
		t.Fatal(err)
	}
	record := app.IdempotencyRecord{OwnerID: fixture.ownerID, Operation: "task.clarification.structured_answer", Key: "parked-step-answer",
		RequestHash: hashBytes(string(answersJSON)), ResourceID: fixture.taskID, RelatedID: request.ID}
	if err := fixture.store.AnswerStructuredClarificationRequest(ctx, record, fixture.taskID, request.ID, request.Version, answers); err != nil {
		t.Fatalf("answer parked step clarification: %v", err)
	}
	if err := fixture.store.AnswerStructuredClarificationRequest(ctx, record, fixture.taskID, request.ID, request.Version, answers); err != nil {
		t.Fatalf("replay parked step clarification answer: %v", err)
	}
	resumed, err := fixture.store.GetTask(ctx, fixture.taskID, fixture.ownerID)
	if err != nil || resumed.Task.Status != task.StatusQueued || resumed.Task.WaitingReason != "" ||
		resumed.Task.Lease.Version != parked.Task.Lease.Version+1 || len(resumed.ClarificationRequests) != 1 ||
		resumed.ClarificationRequests[0].Status != task.ClarificationAnswered {
		t.Fatalf("parked clarification did not resume exactly once: task=%#v requests=%#v err=%v", resumed.Task, resumed.ClarificationRequests, err)
	}
}

func TestPostgresParkedStepApprovalResponseQueuesTask(t *testing.T) {
	fixture := newRunningStepApprovalFixture(t)
	ctx := context.Background()
	current, request, _ := commitRunningStepApprovalGate(t, fixture)
	if err := fixture.store.ParkTaskForPendingGate(ctx, current, request.ID, request.Version); err != nil {
		t.Fatalf("park step approval: %v", err)
	}
	parked, err := fixture.store.GetTask(ctx, current.ID, fixture.ownerID)
	if err != nil || parked.Task.Status != task.StatusWaitingUser || parked.Task.Lease.Owner != "" {
		t.Fatalf("step approval was not parked: task=%#v err=%v", parked.Task, err)
	}
	record := app.IdempotencyRecord{OwnerID: fixture.ownerID, Operation: "task.pending.respond", Key: "parked-step-approval-answer",
		RequestHash: hashBytes("approve parked command"), ResourceID: current.ID, RelatedID: request.ID}
	if err := fixture.store.RespondToPendingRequest(ctx, record, current.ID, request.ID, request.Version, task.PendingDecisionApprove); err != nil {
		t.Fatalf("approve parked step gate: %v", err)
	}
	after, err := fixture.store.GetTask(ctx, current.ID, fixture.ownerID)
	if err != nil || after.Task.Status != task.StatusQueued || after.Task.WaitingReason != "" ||
		after.Task.Lease.Version != parked.Task.Lease.Version+1 || after.PendingRequest == nil ||
		after.PendingRequest.Status != task.PendingRequestApproved || after.PendingRequest.Decision != task.PendingDecisionApprove {
		t.Fatalf("parked approval did not resume with the exact decision: task=%#v pending=%#v err=%v", after.Task, after.PendingRequest, err)
	}
}

func TestPostgresParkedStepApprovalExpiryQueuesTask(t *testing.T) {
	fixture := newRunningStepApprovalFixture(t)
	ctx := context.Background()
	current, request, _ := commitRunningStepApprovalGate(t, fixture)
	if err := fixture.store.ParkTaskForPendingGate(ctx, current, request.ID, request.Version); err != nil {
		t.Fatalf("park expiring step approval: %v", err)
	}
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE task_pending_requests SET created_at=clock_timestamp()-interval '1 hour',
  expires_at=clock_timestamp()-interval '1 second' WHERE task_id=$1 AND id=$2 AND version=$3`, current.ID, request.ID, request.Version); err != nil {
		t.Fatal(err)
	}
	expired, err := fixture.store.ExpireNextPendingRequest(ctx)
	if err != nil || !expired {
		t.Fatalf("expire parked step approval: expired=%t err=%v", expired, err)
	}
	after, err := fixture.store.GetTask(ctx, current.ID, fixture.ownerID)
	if err != nil || after.Task.Status != task.StatusQueued || after.Task.WaitingReason != "" ||
		after.PendingRequest == nil || after.PendingRequest.Status != task.PendingRequestExpired ||
		after.PendingRequest.Decision != task.PendingDecisionReject {
		t.Fatalf("expired parked approval did not resume safely: task=%#v pending=%#v err=%v", after.Task, after.PendingRequest, err)
	}
}

func TestPostgresWholeTaskClarificationStillQueuesAfterAnswer(t *testing.T) {
	fixture := newAgentMessageReceiptFixture(t)
	ctx := context.Background()
	details, err := fixture.store.GetTask(ctx, fixture.taskID, fixture.ownerID)
	if err != nil || details.Task.CurrentRevision == nil {
		t.Fatalf("load Task: task=%#v err=%v", details.Task, err)
	}
	modelStepID, stepID, requestID := mustID(t, domain.NewStepID), mustID(t, domain.NewStepID), mustID(t, domain.NewPendingRequestID)
	request := &task.ClarificationRequest{ID: requestID, TaskID: fixture.taskID, Version: 1, ModelStepID: modelStepID,
		CallID: "legacy-whole-clarification", Question: "Which environment?", AnswerFormat: task.ClarificationAnswerFreeText,
		Status: task.ClarificationPending}
	progress := app.TaskProgress{TaskID: fixture.taskID, LeaseOwner: details.Task.Lease.Owner, LeaseVersion: details.Task.Lease.Version,
		Status: task.StatusWaitingUser, CurrentStep: stepID, WaitingReason: "clarification_required", Usage: task.Usage{ToolCalls: 1},
		Steps: []task.Step{
			{ID: modelStepID, TaskID: fixture.taskID, Sequence: 1, Kind: "model", Status: task.StepSucceeded, Title: "Model question", Summary: "Asked the user."},
			{ID: stepID, TaskID: fixture.taskID, Sequence: 2, Kind: "clarification", Status: task.StepWaitingUser, Title: "Clarification", Summary: request.Question},
		},
		Event:                task.Event{TaskID: fixture.taskID, Type: "task.waiting_user", Payload: []byte(`{"reason":"clarification_required"}`)},
		ClarificationRequest: request}
	if _, err := fixture.store.CommitTaskProgress(ctx, progress); err != nil {
		t.Fatalf("commit legacy whole-task clarification: %v", err)
	}
	waiting, err := fixture.store.GetTask(ctx, fixture.taskID, fixture.ownerID)
	if err != nil || waiting.Task.Status != task.StatusWaitingUser || waiting.Task.Lease.Owner != "" {
		t.Fatalf("whole-task clarification did not park Task: task=%#v err=%v", waiting.Task, err)
	}
	record := app.IdempotencyRecord{OwnerID: fixture.ownerID, Operation: "task.clarification.answer", Key: "legacy-whole-answer",
		RequestHash: hashBytes("staging"), ResourceID: fixture.taskID, RelatedID: requestID}
	if err := fixture.store.AnswerClarificationRequest(ctx, record, fixture.taskID, requestID, 1, "staging", "", ""); err != nil {
		t.Fatalf("answer whole-task clarification: %v", err)
	}
	resumed, err := fixture.store.GetTask(ctx, fixture.taskID, fixture.ownerID)
	if err != nil || resumed.Task.Status != task.StatusQueued || resumed.Task.WaitingReason != "" ||
		resumed.Task.Lease.Version != waiting.Task.Lease.Version+1 {
		t.Fatalf("whole-task answer did not use legacy queue resume: task=%#v err=%v", resumed.Task, err)
	}
}

func stepClarificationProgress(t *testing.T, current task.Task, fence app.AgentCheckpointFence, startSequence int64) (*task.ClarificationRequest, app.TaskProgress) {
	t.Helper()
	if current.CurrentRevision == nil || current.AgentSessionID != fence.AgentSessionID || current.Status != task.StatusRunning {
		t.Fatalf("Task is not attached to the live root Agent: task=%#v", current)
	}
	modelStepID, err := domain.NewStepID()
	if err != nil {
		t.Fatal(err)
	}
	stepID, err := domain.NewStepID()
	if err != nil {
		t.Fatal(err)
	}
	requestID, err := domain.NewPendingRequestID()
	if err != nil {
		t.Fatal(err)
	}
	callID := "call-deferred-clarification"
	requestHash := sha256.Sum256([]byte(`{"question":"Which environment?"}`))
	revision := *current.CurrentRevision
	request := &task.ClarificationRequest{ID: requestID, TaskID: current.ID, Version: 1, ModelStepID: modelStepID,
		WaitScope: task.WaitScopeStep, BlockedStepID: stepID, TaskRevision: &revision, CallID: callID, ToolName: "ask_user",
		RequestHash: requestHash[:], OperationKey: app.AgentOperationKey(callID), Question: "Which environment?",
		Questions: []task.ClarificationQuestion{{ID: "environment", Prompt: "Which environment?", Type: task.ClarificationSingleChoice,
			Required: true, Options: []task.ClarificationQuestionOption{{ID: "staging", Label: "Staging"}, {ID: "production", Label: "Production"}}}},
		AnswerFormat: task.ClarificationAnswerStructured, Status: task.ClarificationPending}
	usage := current.Usage
	usage.ToolCalls++
	modelStep := task.Step{ID: modelStepID, TaskID: current.ID, Sequence: startSequence, Kind: "model", Status: task.StepSucceeded,
		Title: "Model asked for clarification", Summary: "The model paused before continuing the task.", TaskRevision: &revision}
	blockedStep := task.Step{ID: stepID, TaskID: current.ID, Sequence: startSequence + 1, Kind: "clarification", Status: task.StepWaitingUser,
		Title: "The Agent needs clarification", Summary: request.Question, TaskRevision: &revision}
	payload, err := json.Marshal(map[string]any{"step_id": blockedStep.ID, "sequence": blockedStep.Sequence, "kind": blockedStep.Kind,
		"status": blockedStep.Status, "title": blockedStep.Title, "summary": blockedStep.Summary,
		"usage_tool_calls": usage.ToolCalls, "usage_active_seconds": usage.ActiveSeconds, "usage_model_tokens_known": false,
		"detail": map[string]any{"clarification_id": request.ID, "clarification_version": request.Version,
			"call_id": callID, "source": "integration_test"}})
	if err != nil {
		t.Fatal(err)
	}
	return request, app.TaskProgress{TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		Status: task.StatusRunning, CurrentStep: stepID, Result: current.Result, Usage: usage, Steps: []task.Step{modelStep, blockedStep},
		Event: task.Event{TaskID: current.ID, Type: "task.step", Payload: payload}, ClarificationRequest: request}
}

func saveTaskGateCheckpoint(t *testing.T, service *app.AgentCheckpointService, fence app.AgentCheckpointFence, sequence int64) ([]byte, error) {
	t.Helper()
	from := sequence
	payload, err := json.Marshal(map[string]any{"header": map[string]string{"id": fence.AgentSessionID}, "from_seq": from,
		"events": []any{map[string]any{"seq": sequence, "type": "turn/start", "data": map[string]int64{"turn": sequence + 1}}}})
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(payload)
	command := app.AgentCheckpointCommand{Fence: fence, From: from, Through: sequence, Digest: digest[:], Payload: payload}
	if _, err := service.Save(context.Background(), command); err != nil {
		return nil, err
	}
	return append([]byte(nil), digest[:]...), nil
}

type runningStepApprovalFixture struct {
	store   *Store
	ownerID string
	host    host.Host
	task    task.Task
	service *app.AgentCheckpointService
	fence   app.AgentCheckpointFence
}

func newRunningStepApprovalFixture(t *testing.T) runningStepApprovalFixture {
	t.Helper()
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 4, 8_000, 16_000)
	hostValue := createRunningControlHost(t, ctx, store, owner.ID, host.ControlAI, 0)
	hostValue = setAgentTestHostRuntime(t, store, hostValue, "ri_deferred_gate")
	created, err := store.SubmitTask(ctx, newTestTaskSubmission(t, owner.ID, hostValue.ID, "deferred-approval-submit", "approve exact command"))
	if err != nil {
		t.Fatal(err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "deferred-approval-worker", time.Minute)
	if err != nil || !found || claimed.ID != created.Task.ID {
		t.Fatalf("claim deferred approval Task: found=%t task=%q err=%v", found, claimed.ID, err)
	}
	claimed = startTaskRevisionForApprovalBinding(t, store, owner.ID, claimed.ID)
	key := make([]byte, 32)
	key[0] = 11
	authenticator, err := app.NewAgentStopAuthenticator("deferred-gate-supervisor", key)
	if err != nil {
		t.Fatal(err)
	}
	instances, err := app.NewAgentInstanceService(store, authenticator)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 32)
	nonce[0] = 13
	started, replayed, err := instances.Start(ctx, app.AgentInstanceStart{Fence: app.AgentInstanceFence{
		TaskID: claimed.ID, OwnerID: owner.ID, InitiatorID: claimed.InitiatorID, AgentInstanceID: "deferred_gate_agent",
		AgentSessionID: "deferred_gate_session", SupervisorID: "deferred-gate-supervisor", LeaseOwner: claimed.Lease.Owner,
		LeaseVersion: claimed.Lease.Version, AuthorizationVersion: claimed.Authorization.Version,
		EngineVersion: "0.2.0-rc.2", ProfileVersion: "v1",
	}, SupervisorNonce: nonce, LeaseDuration: app.MaxAgentLease})
	if err != nil || replayed {
		t.Fatalf("start deferred approval Agent: replayed=%t err=%v", replayed, err)
	}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewAgentCheckpointService(store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	fence := app.AgentCheckpointFence{TaskID: claimed.ID, OwnerID: owner.ID, InitiatorID: claimed.InitiatorID,
		AgentInstanceID: started.Fence.AgentInstanceID, AgentGeneration: started.Fence.AgentGeneration,
		AgentSessionID: started.Fence.AgentSessionID, AgentRootSessionID: started.Fence.AgentSessionID,
		AuthorizationVersion: started.Fence.AuthorizationVersion, LeaseOwner: started.Fence.LeaseOwner,
		LeaseVersion: started.Fence.LeaseVersion, EngineVersion: started.Fence.EngineVersion,
		ProfileVersion: started.Fence.ProfileVersion}
	return runningStepApprovalFixture{store: store, ownerID: owner.ID, host: hostValue, task: claimed, service: service, fence: fence}
}
