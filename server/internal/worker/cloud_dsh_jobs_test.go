package worker

import (
	"context"
	"crypto/sha256"
	"strings"
	"testing"
	"unicode/utf8"

	"morde/server/internal/app"
)

func TestCloudDSHJobOutputReadsCheckpointWhileChildHistoryIsRestoring(t *testing.T) {
	const childSessionID = "child_test"
	payload := cloudDSHCheckpointPayload(childSessionID, 0, checkpointAssistantText(0, "Recovered output."))
	digest := sha256.Sum256(payload)
	checkpoints := &cloudDSHTestCheckpoints{commands: []app.AgentCheckpointCommand{{
		Fence: app.AgentCheckpointFence{AgentSessionID: childSessionID}, From: 0, Through: 0,
		Digest: digest[:], Payload: payload,
	}}}
	executor := &CloudDSHExecutor{options: CloudDSHExecutorOptions{Checkpoints: checkpoints}}
	state := &cloudDSHSessionState{through: 0, restoreThrough: 0, readThrough: -1,
		history: newCloudDSHCheckpointHistory(childSessionID)}
	state.history.beginRestore()
	child := app.AgentChildSession{SessionID: childSessionID, CheckpointThrough: 0, CheckpointDigest: digest[:]}

	output, cursor, nextOffset, err := executor.cloudDSHJobOutput(context.Background(), cloudDSHFence("root_session"), child, state, -1, 0)
	if err != nil || output != "Recovered output." || cursor != 0 || nextOffset != 0 || len(checkpoints.reads) != 1 {
		t.Fatalf("job output = %q, cursor = %d, offset = %d, reads = %d, error = %v", output, cursor, nextOffset, len(checkpoints.reads), err)
	}
}

func TestCloudDSHJobOutputPagesLongUTF8AssistantMessage(t *testing.T) {
	const childSessionID = "child_long"
	complete := strings.Repeat("中😀", 10_000)
	payload := cloudDSHCheckpointPayload(childSessionID, 0, checkpointAssistantText(0, complete))
	history := newCloudDSHCheckpointHistory(childSessionID)
	if err := history.append(payload, 0, 0); err != nil {
		t.Fatalf("append long assistant message: %v", err)
	}
	if len(payload) <= 32<<10 {
		t.Fatalf("long-message checkpoint payload is %d bytes, want over 32 KiB", len(payload))
	}

	var output strings.Builder
	after, offset := int64(-1), 0
	for pageNumber := 0; pageNumber < 8; pageNumber++ {
		page, nextAfter, nextOffset, err := history.outputAfter(after, offset, cloudDSHJobOutputMaxBytes)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) > cloudDSHJobOutputMaxBytes || !utf8.ValidString(page) {
			t.Fatalf("page %d is not bounded valid UTF-8: bytes=%d", pageNumber, len(page))
		}
		output.WriteString(page)
		after, offset = nextAfter, nextOffset
		if after == 0 && offset == 0 {
			break
		}
	}
	if output.String() != complete || after != 0 || offset != 0 {
		t.Fatalf("reassembled child output differs: got=%d bytes want=%d bytes cursor=%d offset=%d",
			output.Len(), len(complete), after, offset)
	}
}
