package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

func TestParseCloudDSHTerminalOutcomeReport(t *testing.T) {
	if _, matched, err := ParseCloudDSHTerminalOutcomeReport("Normal completed answer."); matched || err != nil {
		t.Fatalf("plain prose matched=%v err=%v; want false, nil", matched, err)
	}
	if _, matched, err := ParseCloudDSHTerminalOutcomeReport(`{"schema":"other.v1","ok":true}`); matched || err != nil {
		t.Fatalf("unrelated schema matched=%v err=%v; want false, nil", matched, err)
	}

	raw := `{"schema":"morde.task_terminal_outcome.v1","outcome":"partial","failure_reason":"downstream dependency build failed","summary":"Step alpha succeeded and produced draft.md; downstream step deploy is blocked.","completed_step_ids":["alpha","alpha"],"blocked_step_ids":["deploy"],"artifact_ids":["a1234567"]}`
	report, matched, err := ParseCloudDSHTerminalOutcomeReport(raw)
	if !matched || err != nil {
		t.Fatalf("valid partial report matched=%v err=%v", matched, err)
	}
	if report.Outcome != CloudDSHTaskOutcomePartial ||
		report.FailureReason != "downstream dependency build failed" ||
		!reflect.DeepEqual(report.CompletedStepIDs, []string{"alpha"}) ||
		!reflect.DeepEqual(report.BlockedStepIDs, []string{"deploy"}) ||
		!reflect.DeepEqual(report.ArtifactIDs, []string{"a1234567"}) {
		t.Fatalf("parsed report = %+v", report)
	}

	minimalFailed := `{"schema":"morde.task_terminal_outcome.v1","outcome":"failed","failure_reason":"unrecoverable timeout","summary":"Task failed before producing outputs."}`
	failedReport, matched, err := ParseCloudDSHTerminalOutcomeReport(minimalFailed)
	if !matched || err != nil {
		t.Fatalf("minimal failed report matched=%v err=%v", matched, err)
	}
	if failedReport.Outcome != CloudDSHTaskOutcomeFailed ||
		failedReport.CompletedStepIDs == nil || failedReport.BlockedStepIDs == nil || failedReport.ArtifactIDs == nil {
		t.Fatalf("minimal failed report slices must be non-nil: %+v", failedReport)
	}

	invalidCases := []struct {
		name string
		raw  string
	}{
		{name: "completed forbidden", raw: `{"schema":"morde.task_terminal_outcome.v1","outcome":"completed","failure_reason":"none","summary":"done"}`},
		{name: "missing failure reason", raw: `{"schema":"morde.task_terminal_outcome.v1","outcome":"partial","failure_reason":"   ","summary":"partial"}`},
		{name: "missing summary", raw: `{"schema":"morde.task_terminal_outcome.v1","outcome":"failed","failure_reason":"boom","summary":""}`},
		{name: "overlapping steps", raw: `{"schema":"morde.task_terminal_outcome.v1","outcome":"partial","failure_reason":"boom","summary":"partial","completed_step_ids":["s1"],"blocked_step_ids":["s1"]}`},
		{name: "invalid artifact id", raw: `{"schema":"morde.task_terminal_outcome.v1","outcome":"partial","failure_reason":"boom","summary":"partial","artifact_ids":["not-an-artifact"]}`},
		{name: "unknown field", raw: `{"schema":"morde.task_terminal_outcome.v1","outcome":"failed","failure_reason":"boom","summary":"partial","extra":true}`},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, matched, err := ParseCloudDSHTerminalOutcomeReport(tc.raw); !matched || domain.CodeOf(err) != domain.CodeInvalidArgument {
				t.Fatalf("invalid case %s: matched=%v err=%v; want true, invalid_argument", tc.name, matched, err)
			}
		})
	}
}

func TestCloudDSHCompletePublishesPartialOutcomeAsFailedWithPreservedEvidence(t *testing.T) {
	store, broker, current := newBriefPlanBroker(t)
	digest := sha256.Sum256([]byte("checkpoint-partial-1"))
	current.CheckpointThroughSequence = 4
	current.CheckpointDigest = digest[:]
	current.FileDeliveryIntent = task.FileDeliveryRequired
	store.details.Task = current
	store.details.Steps = []task.Step{
		{ID: "s1111111", TaskID: current.ID, Sequence: 1, Kind: "tool", Status: task.StepSucceeded, Title: "alpha"},
		{ID: "s2222222", TaskID: current.ID, Sequence: 2, Kind: "tool", Status: task.StepFailed, Title: "beta"},
	}
	store.details.Artifacts = []task.Artifact{
		{ID: "a1234567", TaskID: current.ID, StepID: "s1111111", Label: "report.md", Path: "report.md"},
	}

	rawJSON := `{"schema":"morde.task_terminal_outcome.v1","outcome":"partial","failure_reason":"downstream beta failed required check","summary":"Alpha finished and preserved report.md; beta is blocked due to failing check.","completed_step_ids":["alpha"],"blocked_step_ids":["beta"],"artifact_ids":["a1234567"]}`
	err := broker.Complete(context.Background(), current, CloudDSHTaskCompletion{
		AgentInstanceID:           current.AgentInstanceID,
		AgentGeneration:           current.AgentGeneration,
		AuthorizationVersion:      current.Authorization.Version,
		AgentSessionID:            current.AgentSessionID,
		CheckpointThroughSequence: current.CheckpointThroughSequence,
		CheckpointDigest:          append([]byte(nil), digest[:]...),
		Result:                    rawJSON,
	})
	if err != nil {
		t.Fatalf("Complete(partial JSON report) error = %v", err)
	}
	if len(store.committedTaskProgress) != 1 {
		t.Fatalf("committed progress count = %d; want 1", len(store.committedTaskProgress))
	}
	committed := store.committedTaskProgress[0]
	if committed.Status != task.StatusFailed {
		t.Fatalf("committed status = %s; want failed (never completed)", committed.Status)
	}
	if !committed.PublishResultMessage || committed.Event.Type != "task.result" || committed.AgentCompletionFence == nil {
		t.Fatalf("committed publication fields = publish:%v type:%s fence:%v", committed.PublishResultMessage, committed.Event.Type, committed.AgentCompletionFence != nil)
	}
	if committed.Result != "Alpha finished and preserved report.md; beta is blocked due to failing check." {
		t.Fatalf("committed result = %q", committed.Result)
	}
	if len(committed.Steps) != 1 || committed.Steps[0].Status != task.StepFailed {
		t.Fatalf("committed result step = %+v; want 1 failed step", committed.Steps)
	}
	var payload struct {
		Detail struct {
			OutcomeKind          string   `json:"outcome_kind"`
			FailureReason        string   `json:"failure_reason"`
			CompletedStepIDs     []string `json:"completed_step_ids"`
			BlockedStepIDs       []string `json:"blocked_step_ids"`
			PreservedStepIDs     []string `json:"preserved_step_ids"`
			PreservedArtifactIDs []string `json:"preserved_artifact_ids"`
		} `json:"detail"`
	}
	if err := json.Unmarshal(committed.Event.Payload, &payload); err != nil {
		t.Fatalf("unmarshal committed event payload: %v", err)
	}
	if payload.Detail.OutcomeKind != "partial" ||
		payload.Detail.FailureReason != "downstream beta failed required check" ||
		!reflect.DeepEqual(payload.Detail.CompletedStepIDs, []string{"alpha"}) ||
		!reflect.DeepEqual(payload.Detail.BlockedStepIDs, []string{"beta"}) ||
		!reflect.DeepEqual(payload.Detail.PreservedStepIDs, []string{"s1111111"}) ||
		!reflect.DeepEqual(payload.Detail.PreservedArtifactIDs, []string{"a1234567"}) {
		t.Fatalf("committed detail = %+v", payload.Detail)
	}
	if strings.Contains(string(committed.Event.Payload), ":null") {
		t.Fatalf("committed payload must not encode null slices: %s", string(committed.Event.Payload))
	}
}

func TestCloudDSHCompleteRejectsPartialOrFailedOutcomeAsCompleted(t *testing.T) {
	store, broker, current := newBriefPlanBroker(t)
	digest := sha256.Sum256([]byte("checkpoint-partial-reject"))
	current.CheckpointThroughSequence = 2
	current.CheckpointDigest = digest[:]
	store.details.Task = current

	base := CloudDSHTaskCompletion{
		AgentInstanceID:           current.AgentInstanceID,
		AgentGeneration:           current.AgentGeneration,
		AuthorizationVersion:      current.Authorization.Version,
		AgentSessionID:            current.AgentSessionID,
		CheckpointThroughSequence: current.CheckpointThroughSequence,
		CheckpointDigest:          append([]byte(nil), digest[:]...),
		Result:                    "done",
	}

	cases := []struct {
		name   string
		mutate func(*CloudDSHTaskCompletion)
	}{
		{name: "completed with failure reason", mutate: func(c *CloudDSHTaskCompletion) {
			c.OutcomeKind = CloudDSHTaskOutcomeCompleted
			c.FailureReason = "step failed"
		}},
		{name: "completed with blocked steps", mutate: func(c *CloudDSHTaskCompletion) {
			c.OutcomeKind = CloudDSHTaskOutcomeCompleted
			c.BlockedStepIDs = []string{"join"}
		}},
		{name: "completed with partial report body", mutate: func(c *CloudDSHTaskCompletion) {
			c.OutcomeKind = CloudDSHTaskOutcomeCompleted
			c.Result = `{"schema":"morde.task_terminal_outcome.v1","outcome":"partial","failure_reason":"blocked","summary":"partial"}`
		}},
		{name: "malformed terminal report must not fall through to completed", mutate: func(c *CloudDSHTaskCompletion) {
			c.Result = `{"schema":"morde.task_terminal_outcome.v1","outcome":"completed","failure_reason":"none","summary":"fake"}`
		}},
		{name: "failed without failure reason", mutate: func(c *CloudDSHTaskCompletion) {
			c.OutcomeKind = CloudDSHTaskOutcomeFailed
			c.FailureReason = "   "
		}},
		{name: "unknown outcome kind", mutate: func(c *CloudDSHTaskCompletion) {
			c.OutcomeKind = "cancelled"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			completion := base
			tc.mutate(&completion)
			err := broker.Complete(context.Background(), current, completion)
			if domain.CodeOf(err) != domain.CodeInvalidArgument {
				t.Fatalf("case %s error = %v; want invalid_argument", tc.name, err)
			}
			if len(store.committedTaskProgress) != 0 {
				t.Fatalf("case %s committed %d progress updates; want 0", tc.name, len(store.committedTaskProgress))
			}
		})
	}
}

func TestCloudDSHCompleteHostlessPartialOutcomePreservesVerifiedArtifact(t *testing.T) {
	_, store, broker, workspaceStore, current := newCloudDSHT08WorkspaceBroker(t)
	digest := sha256.Sum256([]byte("checkpoint-hostless-partial"))
	current.AgentInstanceID, current.AgentGeneration, current.AgentSessionID = "agent-partial", 1, "session-partial"
	current.Authorization.Version = 1
	current.CheckpointThroughSequence = 3
	current.CheckpointDigest = digest[:]
	current.FileDeliveryIntent = task.FileDeliveryRequired
	store.details.Task = current

	writeCall := workspaceToolCall(t, cloudDSHWorkspaceWriteToolName, "partial-write-1", cloudDSHWorkspaceWriteArguments{
		ExpectedRevision: 0, Path: "reports/alpha.md", Content: "verified alpha draft",
	})
	first, err := broker.Execute(context.Background(), current, writeCall)
	if err != nil || first.Status != AgentToolNeedsUser {
		t.Fatalf("request workspace write approval = %#v, err=%v", first, err)
	}
	current = resumeCloudDSHT08WorkspaceApproval(store, task.PendingRequestApproved, task.PendingDecisionApprove)
	writeResult, err := broker.Execute(context.Background(), current, writeCall)
	if err != nil || writeResult.Status != AgentToolSucceeded || workspaceStore.workspace.Revision != 1 {
		t.Fatalf("approved workspace write = %#v, err=%v rev=%d", writeResult, err, workspaceStore.workspace.Revision)
	}
	current.WorkspaceCheckpointRevision = int64PointerForWorkspaceTools(1)
	store.details.Task = current
	beforeCount := len(store.committedTaskProgress)

	err = broker.Complete(context.Background(), current, CloudDSHTaskCompletion{
		AgentInstanceID:           current.AgentInstanceID,
		AgentGeneration:           current.AgentGeneration,
		AuthorizationVersion:      current.Authorization.Version,
		AgentSessionID:            current.AgentSessionID,
		CheckpointThroughSequence: current.CheckpointThroughSequence,
		CheckpointDigest:          append([]byte(nil), digest[:]...),
		OutcomeKind:               CloudDSHTaskOutcomePartial,
		FailureReason:             "downstream review could not complete",
		Result:                    "Saved reports/alpha.md before downstream review failed.",
		CompletedStepIDs:          []string{"alpha"},
		BlockedStepIDs:            []string{"review"},
		Inputs: []ModelInput{
			{Type: "function_call", CallID: writeCall.CallID, Name: writeCall.Name, Arguments: writeCall.Arguments},
			{Type: "function_call_output", CallID: writeCall.CallID, Output: writeResult.Output},
		},
	})
	if err != nil {
		t.Fatalf("Complete(hostless partial) error = %v", err)
	}
	if len(store.committedTaskProgress) != beforeCount+1 {
		t.Fatalf("expected 1 new committed progress, got %d -> %d", beforeCount, len(store.committedTaskProgress))
	}
	committed := store.committedTaskProgress[len(store.committedTaskProgress)-1]
	if committed.Status != task.StatusFailed || !committed.PublishResultMessage {
		t.Fatalf("hostless partial committed status=%s publish=%v; want failed, true", committed.Status, committed.PublishResultMessage)
	}
	if len(committed.Artifacts) != 1 || committed.Artifacts[0].Path != "reports/alpha.md" {
		t.Fatalf("preserved hostless artifacts = %+v; want reports/alpha.md", committed.Artifacts)
	}
}

type refreshingCloudDSHWorkspaceBrokerStore struct {
	*cloudDSHBrokerTaskStore
	workspaceStore *cloudDSHT08WorkspaceStore
	refreshCalls   int
}

func (s *refreshingCloudDSHWorkspaceBrokerStore) RefreshTaskWorkspaceCheckpoint(_ context.Context, ownerID, taskID, leaseOwner string, leaseVersion int64) (int64, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refreshCalls++
	if s.details.Task.ID != taskID || s.details.Task.OwnerID != ownerID ||
		s.details.Task.Lease.Owner != leaseOwner || s.details.Task.Lease.Version != leaseVersion {
		return 0, false, domain.NewError(domain.CodeConflict, "stale lease during refresh")
	}
	latest := s.workspaceStore.workspace.Revision
	if s.details.Task.WorkspaceCheckpointRevision != nil && *s.details.Task.WorkspaceCheckpointRevision >= latest {
		return *s.details.Task.WorkspaceCheckpointRevision, false, nil
	}
	updated := latest
	s.details.Task.WorkspaceCheckpointRevision = &updated
	return latest, true, nil
}

func TestCloudDSHWorkspaceCrossTaskOverwriteRefreshesCheckpointAndAllowsRebasedWrite(t *testing.T) {
	fixture, baseStore, _, workspaceStore, current := newCloudDSHT08WorkspaceBroker(t)
	store := &refreshingCloudDSHWorkspaceBrokerStore{
		cloudDSHBrokerTaskStore: baseStore,
		workspaceStore:          workspaceStore,
	}
	broker, err := NewCloudDSHToolBroker(store, fixture.executor, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate independent Task A advancing the Workspace from rev 0 -> rev 1.
	rev1Content := []byte("written by independent task A")
	rev1Digest := sha256.Sum256(rev1Content)
	rev1SHA := hex.EncodeToString(rev1Digest[:])
	rev1File := workspace.File{
		Path: "app.txt", SizeBytes: int64(len(rev1Content)), SHA256: rev1SHA, Mode: 0o644,
		MetadataKnown: true, Chunks: []workspace.Chunk{{SHA256: rev1SHA, SizeBytes: int64(len(rev1Content))}},
	}
	mode, modTime := uint32(0o755), int64(1)
	workspaceStore.workspace.Revision = 1
	workspaceStore.snapshots[1] = []workspace.File{rev1File}
	workspaceStore.directorySnapshots[1] = []workspace.Directory{{Path: ".", Mode: &mode, ModTimeNS: &modTime, MetadataKnown: true}}
	broker.workspaceTools.workspaces.blocks.(*syncBlockMemory).data[rev1SHA] = append([]byte(nil), rev1Content...)

	// Task B (still holding rev 0 checkpoint) reads with expected_revision=-1 and observes rev 1.
	readCall := workspaceToolCall(t, cloudDSHWorkspaceReadToolName, "task-b-read-latest", cloudDSHWorkspaceReadArguments{
		ExpectedRevision: cloudDSHWorkspaceLatestRevision, Path: "app.txt",
	})
	readResult, err := broker.Execute(context.Background(), current, readCall)
	var readOutput cloudDSHWorkspaceReadOutput
	if err != nil || readResult.Status != AgentToolSucceeded || decodeStrictRuntimeResult([]byte(readResult.Output), &readOutput) != nil {
		t.Fatalf("cross-task latest read = %#v, err=%v", readResult, err)
	}
	if store.refreshCalls != 1 || readOutput.Revision != 1 || readOutput.Content != string(rev1Content) {
		t.Fatalf("latest read after cross-task overwrite = output:%+v refreshCalls:%d; want rev 1", readOutput, store.refreshCalls)
	}

	// Task B now overwrites app.txt on top of rev 1 -> commits rev 2 cleanly.
	current = store.details.Task
	writeCall := workspaceToolCall(t, cloudDSHWorkspaceWriteToolName, "task-b-overwrite-rev2", cloudDSHWorkspaceWriteArguments{
		ExpectedRevision: 1, Path: "app.txt", Content: "overwritten by independent task B",
	})
	approvalResult, err := broker.Execute(context.Background(), current, writeCall)
	if err != nil || approvalResult.Status != AgentToolNeedsUser {
		t.Fatalf("Task B write approval = %#v, err=%v", approvalResult, err)
	}
	current = resumeCloudDSHT08WorkspaceApproval(baseStore, task.PendingRequestApproved, task.PendingDecisionApprove)
	writeResult, err := broker.Execute(context.Background(), current, writeCall)
	var writeReceipt cloudDSHWorkspaceWriteReceiptOutput
	if err != nil || writeResult.Status != AgentToolSucceeded || decodeStrictRuntimeResult([]byte(writeResult.Output), &writeReceipt) != nil {
		t.Fatalf("Task B rebased overwrite = %#v, err=%v", writeResult, err)
	}
	if writeReceipt.BaseRevision != 1 || writeReceipt.PublishedRevision != 2 || workspaceStore.workspace.Revision != 2 {
		t.Fatalf("Task B overwrite receipt = %+v workspaceRev=%d; want 1->2", writeReceipt, workspaceStore.workspace.Revision)
	}
}
