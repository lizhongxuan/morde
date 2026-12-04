package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestPostgresRevisionClarificationBindsToolCallAndResumes(t *testing.T) {
	fixture := newAgentMessageReceiptFixture(t)
	ctx := context.Background()
	details, err := fixture.store.GetTask(ctx, fixture.taskID, fixture.ownerID)
	if err != nil || details.Task.CurrentRevision == nil {
		t.Fatalf("load current Task revision: task=%#v err=%v", details.Task, err)
	}
	current := details.Task
	if _, err := saveTaskGateCheckpoint(t, fixture.service, fixture.fence, 0); err != nil {
		t.Fatalf("save initial checkpoint: %v", err)
	}
	request, progress := stepClarificationProgress(t, current, fixture.fence, 1)
	progress.Event.Type = "task.step_waiting_user"
	progress.ToolCall = &app.TaskToolCallProgress{
		AgentSessionID: fixture.fence.AgentSessionID, AgentInstanceID: fixture.fence.AgentInstanceID,
		AgentGeneration: fixture.fence.AgentGeneration, AuthorizationVersion: fixture.fence.AuthorizationVersion,
		TaskRevision: *current.CurrentRevision, CallKey: request.CallID, ToolName: request.ToolName,
		RequestDigest: append([]byte(nil), request.RequestHash...), Phase: "prepare", DetailState: "not_recorded",
	}

	for _, test := range []struct {
		name   string
		change func(*app.TaskProgress)
		code   domain.ErrorCode
	}{
		{name: "wrong tool", code: domain.CodeInvalidArgument, change: func(p *app.TaskProgress) {
			p.ClarificationRequest.ToolName = "morde_workspace_write"
		}},
		{name: "wrong blocked step", code: domain.CodeInvalidArgument, change: func(p *app.TaskProgress) {
			p.ClarificationRequest.BlockedStepID = p.Steps[0].ID
		}},
		{name: "extra step", code: domain.CodeInvalidArgument, change: func(p *app.TaskProgress) {
			p.Steps = append(p.Steps, p.Steps[0])
		}},
		{name: "stale generation", code: domain.CodeUnauthenticated, change: func(p *app.TaskProgress) {
			p.ToolCall.AgentGeneration++
		}},
		{name: "stale authorization", code: domain.CodeUnauthenticated, change: func(p *app.TaskProgress) {
			p.ToolCall.AuthorizationVersion++
		}},
		{name: "stale session", code: domain.CodeUnauthenticated, change: func(p *app.TaskProgress) {
			p.ToolCall.AgentSessionID = "stale-session"
		}},
		{name: "stale lease", code: domain.CodeInvalidState, change: func(p *app.TaskProgress) {
			p.LeaseVersion++
		}},
		{name: "mismatched call digest", code: domain.CodeInvalidArgument, change: func(p *app.TaskProgress) {
			p.ToolCall.RequestDigest = bytes.Repeat([]byte{7}, 32)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := progress
			candidate.Steps = append([]task.Step(nil), progress.Steps...)
			candidateRequest := *request
			candidate.ClarificationRequest = &candidateRequest
			candidateCall := *progress.ToolCall
			candidate.ToolCall = &candidateCall
			test.change(&candidate)
			if _, err := fixture.store.CommitTaskProgress(ctx, candidate); domain.CodeOf(err) != test.code {
				t.Fatalf("commit rejected clarification = %v, want code %s", err, test.code)
			}
		})
	}
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE owner_execution_controls SET state='disabled' WHERE owner_id=$1`, fixture.ownerID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.store.CommitTaskProgress(ctx, progress); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("commit after execution revocation = %v; want invalid state", err)
	}
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE owner_execution_controls SET state='enabled' WHERE owner_id=$1`, fixture.ownerID); err != nil {
		t.Fatal(err)
	}
	before, err := fixture.store.GetTask(ctx, fixture.taskID, fixture.ownerID)
	if err != nil || len(before.ClarificationRequests) != 0 {
		t.Fatalf("rejected calls persisted a clarification: requests=%#v err=%v", before.ClarificationRequests, err)
	}

	if _, err := fixture.store.CommitTaskProgress(ctx, progress); err != nil {
		t.Fatalf("commit revision-scoped clarification with ToolCall: %v", err)
	}
	stored, err := fixture.store.GetTask(ctx, fixture.taskID, fixture.ownerID)
	if err != nil || stored.Task.Status != task.StatusRunning || len(stored.ClarificationRequests) != 1 {
		t.Fatalf("persisted clarification: task=%#v requests=%#v steps=%#v err=%v", stored.Task, stored.ClarificationRequests, stored.Steps, err)
	}
	var modelStep, blocked task.Step
	for _, step := range stored.Steps {
		if step.ID == request.ModelStepID {
			modelStep = step
		}
		if step.ID == request.BlockedStepID {
			blocked = step
		}
	}
	if modelStep.ID != request.ModelStepID || modelStep.ToolCallKey != "" || blocked.ID != request.BlockedStepID ||
		blocked.AgentSessionID != fixture.fence.AgentSessionID || blocked.ToolCallKey != request.CallID ||
		blocked.ToolName != "ask_user" || !bytes.Equal(blocked.RequestDigest, request.RequestHash) ||
		stored.ClarificationRequests[0].ToolName != "ask_user" || stored.ClarificationRequests[0].WaitScope != task.WaitScopeStep {
		t.Fatalf("clarification bound to the wrong step: request=%#v steps=%#v", stored.ClarificationRequests[0], stored.Steps)
	}

	answers := []task.ClarificationAnswer{{QuestionID: "environment", OptionIDs: []string{"staging"}}}
	encoded, err := json.Marshal(answers)
	if err != nil {
		t.Fatal(err)
	}
	record := app.IdempotencyRecord{OwnerID: fixture.ownerID, Operation: "task.clarification.structured_answer",
		Key: "revision-clarification-answer", RequestHash: hashBytes(string(encoded)), ResourceID: fixture.taskID, RelatedID: request.ID}
	for range 2 {
		if err := fixture.store.AnswerStructuredClarificationRequest(ctx, record, fixture.taskID, request.ID, request.Version, answers); err != nil {
			t.Fatalf("answer or replay clarification: %v", err)
		}
	}
	outbox, err := fixture.service.PendingTaskGateResolutions(ctx, fixture.fence)
	if err != nil || len(outbox) != 1 || outbox[0].RequestID != request.ID || outbox[0].StepID != blocked.ID ||
		outbox[0].CallID != request.CallID || outbox[0].ToolName != "ask_user" || !bytes.Equal(outbox[0].RequestHash, request.RequestHash) {
		t.Fatalf("clarification resume outbox=%#v err=%v", outbox, err)
	}
	checkpointDigest, err := saveTaskGateCheckpoint(t, fixture.service, fixture.fence, 1)
	if err != nil {
		t.Fatalf("save resumed checkpoint: %v", err)
	}
	ack := app.AgentTaskGateResolutionAck{TaskID: fixture.taskID, RequestID: request.ID, RequestVersion: request.Version,
		TaskRevision: *current.CurrentRevision, CheckpointThrough: 1, CheckpointDigest: checkpointDigest}
	for range 2 {
		if err := fixture.service.AcknowledgeTaskGateResolution(ctx, fixture.fence, ack); err != nil {
			t.Fatalf("acknowledge or replay resolution: %v", err)
		}
	}
	outbox, err = fixture.service.PendingTaskGateResolutions(ctx, fixture.fence)
	if err != nil || len(outbox) != 0 {
		t.Fatalf("acknowledged clarification remained pending: %#v err=%v", outbox, err)
	}
}

func TestPostgresBrokerRevisionClarificationReplayAndAnswer(t *testing.T) {
	fixture := newAgentMessageReceiptFixture(t)
	ctx := context.Background()
	details, err := fixture.store.GetTask(ctx, fixture.taskID, fixture.ownerID)
	if err != nil || details.Task.CurrentRevision == nil {
		t.Fatalf("load current Task revision: task=%#v err=%v", details.Task, err)
	}
	current := details.Task
	broker, err := app.NewCloudDSHToolBroker(fixture.store, &app.RuntimeToolExecutor{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	call := app.ModelToolCall{CallID: "revision-broker-clarification", Name: "ask_user",
		Arguments: `{"question":"Which environment?","questions":null}`,
		TaskFence: &app.ModelTaskFence{TaskID: current.ID, OwnerID: current.OwnerID, InitiatorID: current.InitiatorID,
			TaskRevision: *current.CurrentRevision, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
			AgentInstanceID: current.AgentInstanceID, AgentGeneration: current.AgentGeneration,
			AgentSessionID: current.AgentSessionID, AgentRootSessionID: current.AgentSessionID,
			AuthorizationVersion: current.Authorization.Version}}
	first, err := broker.Execute(ctx, current, call)
	if err != nil || first.Status != app.AgentToolNeedsUser || first.DeferredGate == nil {
		t.Fatalf("actual broker ask_user: result=%#v err=%v", first, err)
	}
	stored, err := fixture.store.GetTask(ctx, current.ID, current.OwnerID)
	if err != nil || len(stored.ClarificationRequests) != 1 {
		t.Fatalf("read pending clarification: requests=%#v err=%v", stored.ClarificationRequests, err)
	}
	request := stored.ClarificationRequests[0]
	initialStepCount := len(stored.Steps)
	for range 2 {
		replayed, err := broker.Reconcile(ctx, current, call, nil)
		if err != nil || replayed.Status != app.AgentToolNeedsUser || replayed.DeferredGate == nil ||
			replayed.DeferredGate.RequestID != request.ID {
			t.Fatalf("reconcile pending ask_user: result=%#v err=%v", replayed, err)
		}
	}
	changed := call
	changed.Arguments = `{"question":"A different question?","questions":null}`
	if result, err := broker.Reconcile(ctx, current, changed, nil); err != nil || result.Status != app.AgentToolUnknown {
		t.Fatalf("reject changed call replay: result=%#v err=%v", result, err)
	}
	stored, err = fixture.store.GetTask(ctx, current.ID, current.OwnerID)
	if err != nil || len(stored.ClarificationRequests) != 1 || len(stored.Steps) != initialStepCount || stored.Task.Usage.ToolCalls != 1 {
		t.Fatalf("replay duplicated persisted work: requests=%#v steps=%#v usage=%#v err=%v", stored.ClarificationRequests, stored.Steps, stored.Task.Usage, err)
	}
	record := app.IdempotencyRecord{OwnerID: fixture.ownerID, Operation: "task.clarification.answer", Key: "revision-broker-answer",
		RequestHash: hashBytes("staging"), ResourceID: current.ID, RelatedID: request.ID}
	for range 2 {
		if err := fixture.store.AnswerClarificationRequest(ctx, record, current.ID, request.ID, request.Version, "staging", "", ""); err != nil {
			t.Fatalf("answer or replay answer: %v", err)
		}
	}
	for range 2 {
		answer, err := broker.Reconcile(ctx, current, call, nil)
		if err != nil || answer.Status != app.AgentToolSucceeded || answer.Output != "staging" {
			t.Fatalf("resume original ask_user: result=%#v err=%v", answer, err)
		}
	}
	stored, err = fixture.store.GetTask(ctx, current.ID, current.OwnerID)
	if err != nil || len(stored.ClarificationRequests) != 1 || len(stored.Steps) != initialStepCount || stored.Task.Usage.ToolCalls != 1 {
		t.Fatalf("answer recovery duplicated persisted work: requests=%#v steps=%#v usage=%#v err=%v", stored.ClarificationRequests, stored.Steps, stored.Task.Usage, err)
	}
}

func TestPostgresBrokerRevisionClarificationRejectsRevokedInstallation(t *testing.T) {
	fixture := newAgentMessageReceiptFixture(t)
	ctx := context.Background()
	details, err := fixture.store.GetTask(ctx, fixture.taskID, fixture.ownerID)
	if err != nil || details.Task.CurrentRevision == nil {
		t.Fatalf("load current Task revision: task=%#v err=%v", details.Task, err)
	}
	current := details.Task
	broker, err := app.NewCloudDSHToolBroker(fixture.store, &app.RuntimeToolExecutor{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	call := app.ModelToolCall{CallID: "revoked-broker-clarification", Name: "ask_user",
		Arguments: `{"question":"Which environment?","questions":null}`,
		TaskFence: &app.ModelTaskFence{TaskID: current.ID, OwnerID: current.OwnerID, InitiatorID: current.InitiatorID,
			TaskRevision: *current.CurrentRevision, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
			AgentInstanceID: current.AgentInstanceID, AgentGeneration: current.AgentGeneration,
			AgentSessionID: current.AgentSessionID, AgentRootSessionID: current.AgentSessionID,
			AuthorizationVersion: current.Authorization.Version}}
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE client_installations SET revoked_at=clock_timestamp() WHERE id=$1`, current.Authorization.ClientInstallationID); err != nil {
		t.Fatal(err)
	}
	if _, err := broker.Execute(ctx, current, call); domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("revoked installation created clarification: %v", err)
	}
	stored, err := fixture.store.GetTask(ctx, current.ID, current.OwnerID)
	if err != nil || len(stored.ClarificationRequests) != 0 {
		t.Fatalf("revoked installation persisted clarification: requests=%#v err=%v", stored.ClarificationRequests, err)
	}
}
