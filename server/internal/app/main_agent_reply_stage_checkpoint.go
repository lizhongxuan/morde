package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"math"

	"morde/server/internal/domain"
)

type mainAgentReplyModelReader interface {
	ReadMainConversationModelSegment(context.Context, ConversationRouteClaim, ConversationRouteContext,
		ConversationMainAgentIdentity, string) (MainConversationModelRecord, error)
}

// StageFromCheckpoint reconstructs a plain reply from bounded encrypted DSH
// pages and settled model receipts. It stages only private chunks; publication
// is a separate, resumable operation after Verify succeeds.
func (s *MainAgentReplyStageService) StageFromCheckpoint(ctx context.Context, claim ConversationRouteClaim,
	value ConversationRouteContext, identity ConversationMainAgentIdentity, head ConversationMainAgentCheckpointHead,
	source MainAgentReplySource, checkpoints *ConversationMainAgentCheckpointService) (MainAgentReplyStage, MainAgentReplyVerification, error) {
	var emptyStage MainAgentReplyStage
	var emptyReceipt MainAgentReplyVerification
	if s == nil || ctx == nil || checkpoints == nil || !conversationRouteContextMatchesClaim(value, claim) ||
		value.ActorID != claim.Message.ActorID || value.ReferenceTaskID != claim.Input.ReferenceTaskID ||
		!domain.ValidModelConnectionID(value.ModelID) {
		return emptyStage, emptyReceipt, domain.InvalidArgument("main_agent_reply", "reply source context is invalid")
	}
	models, ok := s.store.(mainAgentReplyModelReader)
	if !ok {
		return emptyStage, emptyReceipt, domain.NewError(domain.CodeUnsupported, "reply model receipts are unavailable")
	}
	stage, err := s.Begin(ctx, claim, identity, head, source)
	if err != nil {
		return stage, emptyReceipt, err
	}
	foundUser, foundFinal := false, false
	var count, total int64
	var previousCall string
	hash := sha256.New()
	for from := int64(0); from <= head.Through; {
		page, err := checkpoints.ReadPage(ctx, ConversationMainAgentCheckpointPageRequest{
			Claim: claim, Identity: identity, From: from, Through: head.Through, ThroughDigest: head.Digest,
		})
		if err != nil {
			return stage, emptyReceipt, err
		}
		if !uniqueMainAgentCheckpointJSON(page.Payload) {
			return stage, emptyReceipt, errors.Join(ErrMainAgentReplyIntegrityInvalid, domain.NewError(domain.CodeInvalidState, "reply source checkpoint is invalid"))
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
			return stage, emptyReceipt, errors.Join(ErrMainAgentReplyIntegrityInvalid, domain.NewError(domain.CodeInvalidState, "reply source page is invalid"))
		}
		for index, event := range payload.Events {
			if event.Seq == nil || *event.Seq != from+int64(index) {
				return stage, emptyReceipt, errors.Join(ErrMainAgentReplyIntegrityInvalid, domain.NewError(domain.CodeInvalidState, "reply source sequence is invalid"))
			}
			if event.Type == "user/message" && event.Data.ID == claim.Message.ID {
				if foundUser {
					return stage, emptyReceipt, errors.Join(ErrMainAgentReplyIntegrityInvalid, domain.NewError(domain.CodeConflict, "main Agent message was repeated"))
				}
				foundUser = true
				continue
			}
			if foundFinal && (event.Type == "user/message" || event.Type == "assistant/message") {
				return stage, emptyReceipt, errors.Join(ErrMainAgentReplyIntegrityInvalid, domain.NewError(domain.CodeConflict, "main Agent output has subsequent activity"))
			}
			if foundUser && !foundFinal && event.Type == "user/message" {
				origin := event.Data.Source
				if origin.Kind != "plugin" || (origin.Plugin != "morde-progress-continuation" && origin.Plugin != "morde-main-conversation-recovery") ||
					(origin.Plugin == "morde-progress-continuation" && (previousCall == "" || origin.CallID != previousCall)) ||
					(origin.Plugin == "morde-main-conversation-recovery" &&
						(len(event.Data.Content) != 1 || event.Data.Content[0].Type != "text" ||
							event.Data.Content[0].Text != "Continue this user message from the last verified checkpoint. Use the recorded tool results and do not repeat completed actions.")) {
					return stage, emptyReceipt, errors.Join(ErrMainAgentReplyIntegrityInvalid, domain.NewError(domain.CodeConflict, "main Agent continuation is not bound to the message"))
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
						return stage, emptyReceipt, errors.Join(ErrMainAgentReplyIntegrityInvalid, domain.NewError(domain.CodeInvalidState, "main Agent model marker is invalid"))
					}
				}
				continue
			}
			record, err := models.ReadMainConversationModelSegment(ctx, claim, value, identity, callID)
			if err != nil {
				return stage, emptyReceipt, err
			}
			segment, err := VerifyMainAgentReplySegment(s.sealer, identity, claim.Message.ID, record, page, *event.Seq)
			if err != nil || segment.Kind != kind || total > math.MaxInt64-int64(len(segment.Text)) {
				return stage, emptyReceipt, errors.Join(ErrMainAgentReplyIntegrityInvalid, domain.NewError(domain.CodeConflict, "main Agent source observation cannot be verified"))
			}
			if _, err := s.RecordEvidence(ctx, stage, value, count, segment.Evidence); err != nil {
				return stage, emptyReceipt, err
			}
			count++
			total += int64(len(segment.Text))
			_, _ = hash.Write([]byte(segment.Text))
			previousCall, foundFinal = callID, kind == "final"
		}
		from = page.Through + 1
	}
	if !foundUser || !foundFinal || count == 0 || total != source.Bytes || !bytes.Equal(hash.Sum(nil), source.Digest) {
		return stage, emptyReceipt, errors.Join(ErrMainAgentReplyIntegrityInvalid, domain.NewError(domain.CodeConflict, "main Agent source does not match the accepted message"))
	}
	state, err := s.store.ReadMainAgentReplyStageState(ctx, stage)
	if err != nil || !state.FinalObserved || state.NextEvidence != count {
		return stage, emptyReceipt, errors.Join(ErrMainAgentReplyIntegrityInvalid, domain.NewError(domain.CodeConflict, "main Agent source evidence changed"))
	}
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	reader, writer := io.Pipe()
	producerDone := make(chan error, 1)
	go func() {
		var producerErr error
		defer func() {
			_ = writer.CloseWithError(producerErr)
			producerDone <- producerErr
		}()
		for index := int64(0); index < count; index++ {
			segment, err := s.store.ReadMainAgentReplyStageEvidence(streamCtx, stage, value, index)
			if err != nil {
				producerErr = err
				return
			}
			if _, err := io.WriteString(writer, segment.Text); err != nil {
				producerErr = err
				return
			}
		}
	}()
	var chunkIndex int64
	_, parseErr := StreamMainAgentLongReply(reader, func(chunk []byte) error {
		_, err := s.Append(streamCtx, stage, chunkIndex, chunk)
		chunkIndex++
		return err
	})
	_ = reader.CloseWithError(parseErr)
	if parseErr != nil {
		cancel()
	}
	producerErr := <-producerDone
	if parseErr != nil || producerErr != nil {
		return stage, emptyReceipt, errors.New("main Agent reply could not be staged")
	}
	receipt, err := s.Verify(ctx, stage, value)
	if err != nil {
		return stage, emptyReceipt, err
	}
	return stage, receipt, nil
}
