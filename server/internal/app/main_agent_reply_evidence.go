package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"strings"

	"morde/server/internal/domain"
)

type MainAgentVerifiedReplySegment struct {
	Evidence MainConversationModelSegmentEvidence
	Kind     string
	Text     string
}

// VerifyMainAgentReplySegment matches one decrypted checkpoint observation to
// the separately settled, encrypted model receipt. It verifies a bounded page;
// the caller must also prove the page belongs to the current authorized head.
func VerifyMainAgentReplySegment(sealer *Sealer, identity ConversationMainAgentIdentity, messageID string,
	record MainConversationModelRecord, page ConversationMainAgentCheckpointPage, eventSequence int64) (MainAgentVerifiedReplySegment, error) {
	if sealer == nil || page.From < 0 || page.Through < page.From || eventSequence < page.From ||
		eventSequence > page.Through || len(page.Digest) != 32 || !uniqueMainAgentCheckpointJSON(page.Payload) {
		return MainAgentVerifiedReplySegment{}, domain.NewError(domain.CodeInvalidState, "main Agent reply checkpoint is invalid")
	}
	pageDigest := sha256.Sum256(page.Payload)
	if !bytes.Equal(pageDigest[:], page.Digest) {
		return MainAgentVerifiedReplySegment{}, domain.NewError(domain.CodeInvalidState, "main Agent reply checkpoint digest changed")
	}
	var payload struct {
		Header struct {
			ID string `json:"id"`
		} `json:"header"`
		From   *int64                            `json:"from_seq"`
		Events []mainConversationCheckpointEvent `json:"events"`
	}
	if json.Unmarshal(page.Payload, &payload) != nil || payload.Header.ID != identity.SessionID || payload.From == nil ||
		*payload.From != page.From || int64(len(payload.Events)) != page.Through-page.From+1 {
		return MainAgentVerifiedReplySegment{}, domain.NewError(domain.CodeInvalidState, "main Agent reply checkpoint page is invalid")
	}
	for index, event := range payload.Events {
		if event.Seq == nil || *event.Seq != page.From+int64(index) {
			return MainAgentVerifiedReplySegment{}, domain.NewError(domain.CodeInvalidState, "main Agent reply checkpoint sequence is invalid")
		}
	}
	event := payload.Events[eventSequence-page.From]
	callID, kind, valid := mainConversationModelEventMarker(event)
	if !valid || callID != record.CallID || record.ThroughSequence >= eventSequence {
		return MainAgentVerifiedReplySegment{}, domain.NewError(domain.CodeConflict, "main Agent reply observation changed")
	}
	response, err := openMainConversationModelResponse(sealer, identity, messageID, record)
	if err != nil {
		return MainAgentVerifiedReplySegment{}, err
	}
	var text strings.Builder
	for _, block := range event.Data.Message.Content {
		if block.Type != "text" {
			return MainAgentVerifiedReplySegment{}, domain.NewError(domain.CodeInvalidState, "main Agent model segment contains unsupported content")
		}
		text.WriteString(block.Text)
	}
	if text.String() != response.Text || kind == "final" && (response.StopReason != "stop" || len(response.ToolCalls) != 0) ||
		kind == "morde_task_text_truncated" && !ValidTaskModelTextTruncation(response) ||
		kind == "morde_task_tool_truncated" && (!ValidTaskModelOutputLimitContinuation(response) || !response.TruncatedToolCall) ||
		kind == "morde_task_empty_output_limit" && (!ValidTaskModelOutputLimitContinuation(response) || response.TruncatedToolCall) {
		return MainAgentVerifiedReplySegment{}, domain.NewError(domain.CodeConflict, "main Agent checkpoint and model segment differ")
	}
	return MainAgentVerifiedReplySegment{Kind: kind, Text: response.Text, Evidence: MainConversationModelSegmentEvidence{
		CallID: callID, ThroughSequence: record.ThroughSequence, EventSequence: eventSequence,
		ResponseDigest: append([]byte(nil), record.Digest...), CheckpointDigest: append([]byte(nil), page.Digest...),
	}}, nil
}
