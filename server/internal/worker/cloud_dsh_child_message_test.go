package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"morde/server/internal/app"
)

func TestDecodeCloudDSHChildMessageAckRequiresCheckpointProof(t *testing.T) {
	valid := fmt.Sprintf(`{"type":"child_message_ack","id":"delivery_1","task_id":"q1234567","owner_id":"u1234567","agent_id":"agent_1","generation":2,"authorization_version":3,"session_id":"child_1","parent_session_id":"parent_1","task_revision":4,"call_id":"call_1","message_id":"m1234567","operation_key":"agent:%s","content_sha256":"%s","message_seq":7,"from_seq":6,"through_seq":8,"checkpoint_digest":"%s"}`,
		strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64))
	frame, err := decodeCloudDSHFrame([]byte(valid))
	if err != nil || frame.Type != "child_message_ack" || frame.MessageSequence == nil || *frame.MessageSequence != 7 ||
		frame.From == nil || *frame.From != 6 || frame.Through == nil || *frame.Through != 8 || frame.SessionID != "child_1" ||
		frame.ParentSessionID != "parent_1" {
		t.Fatalf("valid child message checkpoint acknowledgment was rejected: frame=%+v err=%v", frame, err)
	}

	invalid := []string{
		strings.Replace(valid, `"message_seq":7`, `"message_seq":9`, 1),
		strings.Replace(valid, `"parent_session_id":"parent_1"`, `"parent_session_id":"child_1"`, 1),
		strings.Replace(valid, `"checkpoint_digest":"`+strings.Repeat("c", 64)+`"`, `"checkpoint_digest":"short"`, 1),
		strings.Replace(valid, `"checkpoint_digest":"`+strings.Repeat("c", 64)+`"`, `"checkpoint_digest":"`+strings.Repeat("c", 64)+`","content":"must not echo"`, 1),
	}
	for _, raw := range invalid {
		if _, err := decodeCloudDSHFrame([]byte(raw)); err == nil {
			t.Fatalf("invalid child message acknowledgment was accepted: %s", raw)
		}
	}
}

func TestCloudDSHChildMessageCheckpointReceiptBindsExactEvent(t *testing.T) {
	content := "Recheck this child result against the source."
	contentDigest := sha256.Sum256([]byte(content))
	message := app.AgentChildSessionMessage{TaskID: "q1234567", TaskRevision: 4, ParentSessionID: "parent_1",
		ChildSessionID: "child_1", OperationKey: "agent:" + strings.Repeat("a", 64), MessageID: "m1234567",
		Content: content, ContentSHA256: contentDigest[:]}
	messageData, err := json.Marshal(map[string]any{
		"id": message.MessageID, "role": "user", "content": []map[string]string{{"type": "text", "text": content}},
		"source": map[string]any{"kind": "plugin", "plugin": "morde-child-message", "operation_key": message.OperationKey,
			"content_sha256": hex.EncodeToString(message.ContentSHA256), "task_revision": message.TaskRevision},
	})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"header": map[string]string{"id": message.ChildSessionID}, "from_seq": 0,
		"events": []map[string]any{{"seq": 0, "type": "user/message", "data": json.RawMessage(messageData)}}})
	if err != nil {
		t.Fatal(err)
	}
	checkpointDigest := sha256.Sum256(payload)
	checkpoints := &cloudDSHTestCheckpoints{}
	if _, err := checkpoints.Save(context.Background(), app.AgentCheckpointCommand{
		Fence: app.AgentCheckpointFence{AgentSessionID: message.ChildSessionID}, From: 0, Through: 0,
		Digest: checkpointDigest[:], Payload: payload,
	}); err != nil {
		t.Fatal(err)
	}
	child := app.AgentChildSession{TaskID: message.TaskID, TaskRevision: message.TaskRevision,
		ParentSessionID: message.ParentSessionID, SessionID: message.ChildSessionID,
		CheckpointThrough: 0, CheckpointDigest: checkpointDigest[:]}
	executor := &CloudDSHExecutor{options: CloudDSHExecutorOptions{Checkpoints: checkpoints}}
	receipt, found, err := executor.readCloudDSHChildMessageCheckpoint(context.Background(), app.AgentInstanceFence{}, child, message)
	if err != nil || !found || receipt == nil || receipt.Sequence != 0 || receipt.From != 0 || receipt.Through != 0 ||
		!strings.EqualFold(hex.EncodeToString(receipt.Digest), hex.EncodeToString(checkpointDigest[:])) {
		t.Fatalf("exact child checkpoint message was not reconciled: receipt=%+v found=%t err=%v", receipt, found, err)
	}
	message.OperationKey = "agent:" + strings.Repeat("b", 64)
	if _, found, err := executor.readCloudDSHChildMessageCheckpoint(context.Background(), app.AgentInstanceFence{}, child, message); err == nil || found {
		t.Fatalf("checkpoint receipt accepted a different durable operation key: found=%t err=%v", found, err)
	}
}
