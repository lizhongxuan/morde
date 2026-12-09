package worker

import (
	"context"
	"crypto/sha256"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

type cloudDSHPlanChildResultTestRecorder struct {
	*cloudDSHTestChildSessions
	needed bool
	result string
	called int
}

func (r *cloudDSHPlanChildResultTestRecorder) NeedsVerifiedTaskPlanChildResult(context.Context, app.AgentInstanceFence, app.AgentChildSession) (bool, error) {
	return r.needed, nil
}

func (r *cloudDSHPlanChildResultTestRecorder) RecordVerifiedTaskPlanChildResult(_ context.Context, _ app.AgentInstanceFence,
	_ app.AgentChildSession, result string) (bool, error) {
	r.called++
	r.result = result
	return true, nil
}

func TestCloudDSHPlanChildResultIsReadFromPinnedCheckpoint(t *testing.T) {
	result := "A real child result."
	payload := cloudDSHCheckpointPayload("child_test", 0,
		checkpointTurnStart(0, "turn/start", map[string]any{"turn": 1}),
		checkpointTurnStart(1, "step/start", map[string]any{"turn": 1, "step": 1}),
		checkpointAssistantText(2, result),
		checkpointTurnEnd(3, "step/end", map[string]any{"turn": 1, "step": 1}),
		checkpointTurnEnd(4, "turn/end", map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}}))
	checkpointDigest := sha256.Sum256(payload)
	resultDigest := sha256.Sum256([]byte(result))
	child := app.AgentChildSession{SessionID: "child_test", ParentSessionID: "root_test", CheckpointThrough: 4,
		CheckpointDigest: checkpointDigest[:], ResultBytes: int64(len(result)), ResultSHA256: resultDigest[:],
		Step: task.Step{Status: task.StepSucceeded, Summary: result}}
	fence := app.AgentInstanceFence{AgentSessionID: "root_test"}
	for _, tc := range []struct {
		name                            string
		needed, available, matching     bool
		wantRead, wantRecord, wantError bool
	}{
		{"verified result", true, true, true, true, true, false},
		{"missing checkpoint", true, false, true, true, false, true},
		{"wrong result digest", true, true, false, true, false, true},
		{"legacy child", false, false, true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &cloudDSHPlanChildResultTestRecorder{cloudDSHTestChildSessions: &cloudDSHTestChildSessions{}, needed: tc.needed}
			checkpoints := &cloudDSHTestCheckpoints{}
			if tc.available {
				checkpoints.commands = []app.AgentCheckpointCommand{{Fence: app.AgentCheckpointFence{AgentSessionID: child.SessionID},
					From: 0, Through: 4, Payload: payload, Digest: checkpointDigest[:]}}
			}
			candidate := child
			if !tc.matching {
				candidate.ResultSHA256 = make([]byte, sha256.Size)
			}
			executor := &CloudDSHExecutor{options: CloudDSHExecutorOptions{Children: recorder, Checkpoints: checkpoints}}
			recorded, err := executor.recordCloudDSHPlanChildResult(context.Background(), fence, candidate)
			if (err != nil) != tc.wantError || recorded != tc.wantRecord || (recorder.called > 0) != tc.wantRecord ||
				(len(checkpoints.reads) > 0) != tc.wantRead {
				t.Fatalf("recorded=%v err=%v reads=%d receipts=%d", recorded, err, len(checkpoints.reads), recorder.called)
			}
			if tc.wantRecord && recorder.result != result {
				t.Fatal("recorded output did not match persisted checkpoint")
			}
		})
	}
}
