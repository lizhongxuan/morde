package app

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	"morde/server/internal/domain"
)

// MainConversationModelSegmentEvidence identifies one settled model response
// and the exact encrypted DSH page that observed it.
type MainConversationModelSegmentEvidence struct {
	CallID           string
	ThroughSequence  int64
	EventSequence    int64
	ResponseDigest   []byte
	CheckpointDigest []byte
}

type MainConversationModelOutputStore interface {
	ReadMainConversationModelSegment(context.Context, ConversationRouteClaim, ConversationRouteContext,
		ConversationMainAgentIdentity, string) (MainConversationModelRecord, error)
	CommitMainConversationModelOutput(context.Context, ConversationRouteClaim, ConversationRouteContext,
		ConversationMainAgentIdentity, ConversationMainAgentCheckpointHead, []MainConversationModelSegmentEvidence,
		ConversationRouteDecision) error
}

type mainConversationCheckpointEvent struct {
	Type string `json:"type"`
	Seq  *int64 `json:"seq"`
	Data struct {
		ID      string `json:"id"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Source struct {
			Kind   string `json:"kind"`
			Plugin string `json:"plugin"`
			CallID string `json:"call_id"`
		} `json:"source"`
		Message struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Source struct {
				Kind        string `json:"kind"`
				Provider    string `json:"provider"`
				ReplayState struct {
					Response map[string]json.RawMessage `json:"response"`
				} `json:"replayState"`
			} `json:"source"`
		} `json:"message"`
		Stream []struct {
			Type  string `json:"type"`
			Chunk struct {
				Type   string `json:"type"`
				Reason struct {
					Kind string `json:"kind"`
				} `json:"reason"`
				ReplayState struct {
					Response map[string]json.RawMessage `json:"response"`
				} `json:"replayState"`
			} `json:"chunk"`
		} `json:"stream"`
	} `json:"data"`
}

func mainConversationModelEventMarker(event mainConversationCheckpointEvent) (string, string, bool) {
	if event.Type != "assistant/message" || event.Data.Message.Role != "assistant" ||
		event.Data.Message.Source.Kind != "model" || event.Data.Message.Source.Provider != "morde" {
		return "", "", false
	}
	marker := event.Data.Message.Source.ReplayState.Response
	var callID, kind string
	if len(marker) == 1 && json.Unmarshal(marker["morde_main_conversation_call_id"], &callID) == nil {
		kind = "final"
	} else if len(marker) == 2 && json.Unmarshal(marker["morde_task_call_id"], &callID) == nil {
		for _, key := range []string{"morde_task_text_truncated", "morde_task_tool_truncated", "morde_task_empty_output_limit"} {
			var yes bool
			if json.Unmarshal(marker[key], &yes) == nil && yes {
				kind = key
			}
		}
	}
	if kind == "" || !ValidDSHModelToolCallID(callID) {
		return "", "", false
	}
	finishCount := 0
	for _, item := range event.Data.Stream {
		if item.Type != "chunk" || item.Chunk.Type != "finish" {
			continue
		}
		finishCount++
		want := "max-tokens"
		if kind == "final" {
			want = "stop"
		}
		if item.Chunk.Reason.Kind != want || len(item.Chunk.ReplayState.Response) != len(marker) {
			return "", "", false
		}
		for key, value := range marker {
			if !bytes.Equal(bytes.TrimSpace(value), bytes.TrimSpace(item.Chunk.ReplayState.Response[key])) {
				return "", "", false
			}
		}
	}
	return callID, kind, finishCount == 1
}

// FinalizeMainConversationModelOutput accepts the runtime's assembled answer
// only after every segment is matched to a settled model receipt and a page in
// the current authorized DSH checkpoint. The Store rechecks all receipts and
// page digests under the route lock when it commits the complete decision.
func (s *ModelGatewayService) FinalizeMainConversationModelOutput(ctx context.Context, claim ConversationRouteClaim,
	value ConversationRouteContext, identity ConversationMainAgentIdentity, through int64, expected string,
	checkpoints *ConversationMainAgentCheckpointService) (ConversationRouteDecision, error) {
	if s == nil || ctx == nil {
		return ConversationRouteDecision{}, domain.InvalidArgument("main_agent_output", "main Agent output evidence is unavailable")
	}
	store, ok := s.store.(MainConversationModelOutputStore)
	if !ok || s.responseSealer == nil || checkpoints == nil || claim.ProgressContractVersion != 1 ||
		!claim.MainAgentToolsEnabled || ValidateConversationMainAgentIdentity(claim, identity) != nil ||
		!conversationRouteContextMatchesClaim(value, claim) || !ValidConversationRouteModelOutput(expected) || strings.TrimSpace(expected) == "" {
		return ConversationRouteDecision{}, domain.InvalidArgument("main_agent_output", "main Agent output evidence is unavailable")
	}
	head, err := checkpoints.Head(ctx, claim, identity)
	if err != nil {
		return ConversationRouteDecision{}, err
	}
	if through < 0 || head.Through != through {
		return ConversationRouteDecision{}, domain.NewError(domain.CodeConflict, "main Agent checkpoint head changed")
	}
	var evidence []MainConversationModelSegmentEvidence
	var output strings.Builder
	foundUser, foundFinal := false, false
	seen := map[string]bool{}
	total := 0
	for from := int64(0); from <= through; {
		page, err := checkpoints.ReadPage(ctx, ConversationMainAgentCheckpointPageRequest{Claim: claim, Identity: identity,
			From: from, Through: through, ThroughDigest: head.Digest})
		if err != nil {
			return ConversationRouteDecision{}, err
		}
		total += len(page.Payload)
		if total > 8<<20 || !uniqueMainAgentCheckpointJSON(page.Payload) {
			return ConversationRouteDecision{}, domain.NewError(domain.CodeInvalidState, "main Agent checkpoint evidence is invalid")
		}
		var payload struct {
			Header struct {
				ID string `json:"id"`
			} `json:"header"`
			From   *int64                            `json:"from_seq"`
			Events []mainConversationCheckpointEvent `json:"events"`
		}
		if json.Unmarshal(page.Payload, &payload) != nil || payload.Header.ID != identity.SessionID || payload.From == nil ||
			*payload.From != from || int64(len(payload.Events)) != page.Through-from+1 {
			return ConversationRouteDecision{}, domain.NewError(domain.CodeInvalidState, "main Agent checkpoint page is invalid")
		}
		for index, event := range payload.Events {
			if event.Seq == nil || *event.Seq != from+int64(index) {
				return ConversationRouteDecision{}, domain.NewError(domain.CodeInvalidState, "main Agent checkpoint sequence is invalid")
			}
			if event.Type == "user/message" && event.Data.ID == claim.Message.ID {
				if foundUser {
					return ConversationRouteDecision{}, domain.NewError(domain.CodeConflict, "main Agent message was repeated")
				}
				foundUser = true
				continue
			}
			if foundFinal && (event.Type == "user/message" || event.Type == "assistant/message") {
				return ConversationRouteDecision{}, domain.NewError(domain.CodeConflict, "main Agent output has subsequent activity")
			}
			if foundUser && !foundFinal && event.Type == "user/message" {
				source := event.Data.Source
				if source.Kind != "plugin" || (source.Plugin != "morde-progress-continuation" && source.Plugin != "morde-main-conversation-recovery") {
					return ConversationRouteDecision{}, domain.NewError(domain.CodeConflict, "main Agent continuation contains an unrelated message")
				}
				if source.Plugin == "morde-progress-continuation" && (len(evidence) == 0 || source.CallID != evidence[len(evidence)-1].CallID) {
					return ConversationRouteDecision{}, domain.NewError(domain.CodeConflict, "main Agent continuation is not bound to its model segment")
				}
				if source.Plugin == "morde-main-conversation-recovery" &&
					(len(event.Data.Content) != 1 || event.Data.Content[0].Type != "text" ||
						event.Data.Content[0].Text != "Continue this user message from the last verified checkpoint. Use the recorded tool results and do not repeat completed actions.") {
					return ConversationRouteDecision{}, domain.NewError(domain.CodeConflict, "main Agent recovery instruction changed")
				}
			}
			if !foundUser || foundFinal {
				continue
			}
			callID, kind, marked := mainConversationModelEventMarker(event)
			if !marked {
				marker := event.Data.Message.Source.ReplayState.Response
				for _, key := range []string{"morde_main_conversation_call_id", "morde_task_call_id", "morde_task_text_truncated", "morde_task_tool_truncated", "morde_task_empty_output_limit"} {
					if _, exists := marker[key]; exists {
						return ConversationRouteDecision{}, domain.NewError(domain.CodeInvalidState, "main Agent checkpoint model marker is invalid")
					}
				}
				continue
			}
			if seen[callID] {
				return ConversationRouteDecision{}, domain.NewError(domain.CodeConflict, "main Agent model segment was repeated")
			}
			seen[callID] = true
			record, err := store.ReadMainConversationModelSegment(ctx, claim, value, identity, callID)
			if err != nil {
				return ConversationRouteDecision{}, err
			}
			segment, err := VerifyMainAgentReplySegment(s.responseSealer, identity, claim.Message.ID, record, page, *event.Seq)
			if err != nil || segment.Kind != kind {
				return ConversationRouteDecision{}, domain.NewError(domain.CodeConflict, "main Agent model segment cannot be verified")
			}
			output.WriteString(segment.Text)
			evidence = append(evidence, segment.Evidence)
			foundFinal = kind == "final"
		}
		from = page.Through + 1
	}
	if !foundUser || !foundFinal || len(evidence) == 0 || output.String() != expected {
		return ConversationRouteDecision{}, domain.NewError(domain.CodeConflict, "main Agent assembled output does not match verified segments")
	}
	decision := ParseMainConversationRouteDecisionForContext(expected, value)
	if !decision.InvalidOutput {
		decision.ModelOutput = expected
	}
	if err := store.CommitMainConversationModelOutput(ctx, claim, value, identity, head, evidence, decision); err != nil {
		return ConversationRouteDecision{}, err
	}
	return decision, nil
}
