package app

import (
	"strings"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestTaskToolEvidencePreservesModelReferenceOnRecoveredStep(t *testing.T) {
	sealer, err := NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	const ownerID, taskID, stepID = "u1234567", "q1234567", "s1234567"
	revision := int64(1)
	value := task.Task{ID: taskID, OwnerID: ownerID, InitiatorID: ownerID, CurrentRevision: &revision,
		AgentInstanceID: "agent_1", AgentGeneration: 2, Lease: task.Lease{Owner: "worker", Version: 2},
		Authorization: task.Authorization{Version: 1}}
	call := ModelToolCall{CallID: "recovered-call", Name: cloudDSHWebSearchToolName, Arguments: `{"query":"evidence"}`,
		TaskFence: &ModelTaskFence{TaskID: taskID, OwnerID: ownerID, AgentSessionID: "session_1",
			AgentInstanceID: "agent_1", AgentGeneration: 2, AuthorizationVersion: 1, LeaseOwner: "worker", LeaseVersion: 2}}
	ctx := withCloudDSHToolActivity(t.Context(), value, call, sealer)
	activity, ok := cloudDSHToolActivityFromContext(ctx)
	if !ok {
		t.Fatal("missing fenced activity")
	}
	ref := TaskToolModelReference{LedgerCallID: "model-ledger-id", TaskRevision: revision, ResponseSHA256: strings.Repeat("a", 64)}
	ciphertext, digest, size, err := sealTaskStepDetail(sealer, ownerID, taskID, stepID, revision,
		TaskStepDetailDocument{Input: "original request", ModelReference: &ref})
	if err != nil {
		t.Fatal(err)
	}
	store := &taskStepDetailStoreStub{
		record: TaskStepDetailRecord{TaskID: taskID, OwnerID: ownerID, StepID: stepID, TaskRevision: revision,
			Ciphertext: ciphertext, SHA256: digest, SizeBytes: size},
		details: TaskDetails{Task: value, Steps: []task.Step{{ID: stepID, Sequence: 1, TaskRevision: &revision,
			AgentSessionID: call.TaskFence.AgentSessionID, ToolCallKey: call.CallID, ToolName: call.Name,
			RequestDigest: activity.digest, Status: task.StepWaitingUser, DetailState: "available"}}},
	}
	broker := &CloudDSHToolBroker{store: store, stepDetailSealer: sealer}
	step, progress, err := broker.prepareTaskToolStep(ctx, value, task.Step{ID: "s2345678", Status: task.StepSucceeded})
	if err != nil || progress == nil || step.ID != stepID {
		t.Fatalf("recover original step: id=%v, err=%v", step.ID, err)
	}
	record := store.record
	record.Ciphertext, record.SHA256, record.SizeBytes = progress.DetailCiphertext, progress.DetailSHA256, progress.DetailSizeBytes
	document, err := openTaskStepDetail(sealer, record)
	if err != nil || document.ModelReference == nil || *document.ModelReference != ref {
		t.Fatalf("model provenance did not survive the recovered tool result: %v", err)
	}
	store.details.Steps[0].RequestDigest = make([]byte, 32)
	if _, _, err := broker.prepareTaskToolStep(ctx, value, step); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("changed request retained the original reference: %v", err)
	}
}
