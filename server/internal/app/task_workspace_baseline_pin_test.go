package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"morde/server/internal/domain/task"
)

type taskBaselineReaderFixture struct {
	TaskStore
	baseline StoredTaskGitHubIssueBaseline
	err      error
}

func (f taskBaselineReaderFixture) ReadCurrentTaskGitHubIssueBaseline(context.Context, string, string, int64) (StoredTaskGitHubIssueBaseline, error) {
	return f.baseline, f.err
}

func TestInitialIssueBaselineGoTestViewRequiresExactCurrentPinnedSource(t *testing.T) {
	inputDigest := sha256.Sum256([]byte("initial task workspace manifest"))
	currentRevision, inputRevision, checkpointRevision := int64(4), int64(2), int64(2)
	current := task.Task{ID: "q1234567", OwnerID: "u1234567", WorkspaceID: "w1234567", CurrentRevision: &currentRevision,
		InputRevision: &inputRevision, WorkspaceCheckpointRevision: &checkpointRevision, ContextDigest: inputDigest[:]}
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Command: "go test ./..."}
	call := ModelToolCall{Name: runtimeToolShellExec, Arguments: `{"workspace_id":"w1234567","command":"go test ./..."}`}
	activity := cloudDSHToolActivity{call: call, current: current, verificationCheck: &check,
		verificationPlanRevision: 2, verificationStepID: "verify-regression"}
	ctx := context.WithValue(context.Background(), cloudDSHToolActivityKey{}, activity)
	evidence := TaskGitHubIssueBaselineEvidence{TaskID: current.ID, OwnerID: current.OwnerID, TaskRevision: currentRevision,
		WorkspaceID: current.WorkspaceID, InputRevision: inputRevision, CheckpointRevision: inputRevision,
		WorkspaceInputSHA256: inputDigest[:], WorkspaceCopyRevision: inputRevision, WorkspaceCopyObserved: true, MatchesSourceContent: true,
		ReceiptSHA256: testDigest("issue baseline receipt"),
		BaselineView: &TaskGitHubIssueBaselineWorkspaceView{PairingReceiptSHA256: testDigestHex("pairing"),
			SourceViewID: "v" + stringOf('a', 64), SourceSnapshotSHA256: stringOf('b', 64),
			ViewID: "v" + stringOf('c', 64), SnapshotSHA256: stringOf('d', 64), ReadOnly: true}}
	reader := taskBaselineReaderFixture{baseline: StoredTaskGitHubIssueBaseline{Evidence: evidence, Current: true}}
	executor := &RuntimeToolExecutor{store: reader}

	view, err := executor.initialIssueBaselineGoTestView(ctx, current, AgentToolRequest{Call: call, Arguments: json.RawMessage(call.Arguments)}, current.WorkspaceID)
	if err != nil || view == nil || view.ViewID != evidence.BaselineView.ViewID {
		t.Fatalf("verified initial Go test did not select its pinned baseline: view=%+v err=%v", view, err)
	}
	timedCall := call
	timedCall.Arguments = `{"workspace_id":"w1234567","command":"go test ./...","timeout":120}`
	timedView, err := executor.initialIssueBaselineGoTestView(ctx, current,
		AgentToolRequest{Call: timedCall, Arguments: json.RawMessage(timedCall.Arguments)}, current.WorkspaceID)
	if err != nil || timedView == nil || timedView.ViewID != evidence.BaselineView.ViewID {
		t.Fatalf("valid shell timeout prevented the pinned baseline selection: view=%+v err=%v", timedView, err)
	}

	for name, mutate := range map[string]func(*task.Task, *TaskGitHubIssueBaselineEvidence, *ModelToolCall){
		"candidate checkpoint advanced": func(value *task.Task, _ *TaskGitHubIssueBaselineEvidence, _ *ModelToolCall) {
			advanced := int64(3)
			value.WorkspaceCheckpointRevision = &advanced
		},
		"source comparison incomplete": func(_ *task.Task, value *TaskGitHubIssueBaselineEvidence, _ *ModelToolCall) {
			value.MatchesSourceContent = false
		},
		"view writable": func(_ *task.Task, value *TaskGitHubIssueBaselineEvidence, _ *ModelToolCall) {
			value.BaselineView.ReadOnly = false
		},
		"untyped command": func(_ *task.Task, _ *TaskGitHubIssueBaselineEvidence, call *ModelToolCall) {
			call.Arguments = `{"workspace_id":"w1234567","command":"go test ./...; touch marker"}`
		},
	} {
		t.Run(name, func(t *testing.T) {
			changedTask, changedEvidence, changedCall := current, evidence, call
			changedView := *evidence.BaselineView
			changedEvidence.BaselineView = &changedView
			mutate(&changedTask, &changedEvidence, &changedCall)
			changedActivity := activity
			changedActivity.current, changedActivity.call = changedTask, changedCall
			changedContext := context.WithValue(context.Background(), cloudDSHToolActivityKey{}, changedActivity)
			changedExecutor := &RuntimeToolExecutor{store: taskBaselineReaderFixture{
				baseline: StoredTaskGitHubIssueBaseline{Evidence: changedEvidence, Current: true}}}
			got, err := changedExecutor.initialIssueBaselineGoTestView(changedContext, changedTask,
				AgentToolRequest{Call: changedCall, Arguments: json.RawMessage(changedCall.Arguments)}, changedTask.WorkspaceID)
			if err != nil || got != nil {
				t.Fatalf("unverified input selected a baseline view: view=%+v err=%v", got, err)
			}
		})
	}
}

func stringOf(character byte, count int) string {
	result := make([]byte, count)
	for index := range result {
		result[index] = character
	}
	return string(result)
}

func testDigest(value string) []byte {
	digest := sha256.Sum256([]byte(value))
	return append([]byte(nil), digest[:]...)
}

func testDigestHex(value string) string {
	return hex.EncodeToString(testDigest(value))
}
