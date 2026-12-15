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

// Verify compares the staged decoded chunks with the full raw output streamed
// from individually reauthenticated DSH/model receipts. It seals a private
// verification receipt only after the entire JSON, source digest and chunk
// chain agree. This method does not publish user-visible messages.
func (s *MainAgentReplyStageService) Verify(ctx context.Context, stage MainAgentReplyStage,
	value ConversationRouteContext) (MainAgentReplyVerification, error) {
	var empty MainAgentReplyVerification
	if s == nil || ctx == nil || !ValidMainAgentReplyStageContext(stage, value) {
		return empty, domain.InvalidArgument("main_agent_reply", "reply verification identity is invalid")
	}
	state, err := s.store.ReadMainAgentReplyStageState(ctx, stage)
	if err != nil {
		return empty, err
	}
	if (state.State != "staging" && state.State != "verified") || !state.FinalObserved ||
		state.NextChunk < 1 || state.TotalBytes < 1 || state.NextEvidence < 1 || len(state.ChunkChain) != sha256.Size {
		return empty, domain.NewError(domain.CodeInvalidState, "reply verification evidence is incomplete")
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
		hash := sha256.New()
		var total int64
		for index := int64(0); index < state.NextEvidence; index++ {
			segment, err := s.store.ReadMainAgentReplyStageEvidence(streamCtx, stage, value, index)
			if err != nil {
				producerErr = err
				return
			}
			if (index == state.NextEvidence-1) != (segment.Kind == "final") ||
				total > math.MaxInt64-int64(len(segment.Text)) {
				producerErr = errors.Join(ErrMainAgentReplyIntegrityInvalid, errors.New("reply source segment sequence is invalid"))
				return
			}
			total += int64(len(segment.Text))
			_, _ = hash.Write([]byte(segment.Text))
			if _, err := io.WriteString(writer, segment.Text); err != nil {
				producerErr = err
				return
			}
		}
		if total != stage.Source.Bytes || !bytes.Equal(hash.Sum(nil), stage.Source.Digest) {
			producerErr = errors.Join(ErrMainAgentReplyIntegrityInvalid, errors.New("reply source digest or length differs from the verified model output"))
		}
	}()
	var index int64
	chain := make([]byte, sha256.Size)
	manifest, parseErr := StreamMainAgentLongReply(reader, func(chunk []byte) error {
		if index >= state.NextChunk {
			return errors.Join(ErrMainAgentReplyIntegrityInvalid, errors.New("verified reply has additional chunks"))
		}
		stored, err := s.Read(streamCtx, stage, index)
		if err != nil {
			return err
		}
		if !bytes.Equal(stored, chunk) {
			return errors.Join(ErrMainAgentReplyIntegrityInvalid, errors.New("staged reply chunk differs from the model output"))
		}
		digest := sha256.Sum256(chunk)
		next, err := MainAgentReplyChunkChain(chain, index, len(chunk), digest[:])
		if err != nil {
			return err
		}
		chain = append(chain[:0], next[:]...)
		index++
		return nil
	})
	_ = reader.CloseWithError(parseErr)
	if parseErr != nil {
		cancel()
	}
	producerErr := <-producerDone
	if parseErr != nil || producerErr != nil || index != state.NextChunk || manifest.Bytes != state.TotalBytes ||
		!bytes.Equal(chain, state.ChunkChain) {
		for _, cause := range []error{parseErr, producerErr} {
			if errors.Is(cause, ErrMainAgentReplyPrivacyChanged) || errors.Is(cause, ErrMainAgentReplyAuthorizationChanged) {
				return empty, cause
			}
		}
		if errors.Is(parseErr, ErrMainAgentReplyIntegrityInvalid) || errors.Is(producerErr, ErrMainAgentReplyIntegrityInvalid) ||
			(parseErr == nil && producerErr == nil) {
			return empty, errors.Join(ErrMainAgentReplyIntegrityInvalid, domain.NewError(domain.CodeConflict, "staged reply evidence does not match"))
		}
		return empty, domain.NewError(domain.CodeConflict, "staged reply does not match the complete model output")
	}
	receipt := MainAgentReplyVerification{StageID: stage.ID, ChunkCount: state.NextChunk, TotalBytes: state.TotalBytes,
		ChunkChain: append([]byte(nil), state.ChunkChain...), EvidenceCount: state.NextEvidence, ReplyDigest: append([]byte(nil), manifest.SHA256[:]...)}
	aad, err := mainAgentReplyVerificationAAD(stage)
	if err != nil {
		return empty, err
	}
	plain, err := json.Marshal(receipt)
	if err != nil {
		return empty, err
	}
	ciphertext, err := s.sealer.SealWithAAD(plain, aad)
	if err != nil {
		return empty, errors.New("reply verification receipt could not be encrypted")
	}
	if err := s.store.CommitMainAgentReplyVerification(ctx, stage, receipt, ciphertext); err != nil {
		return empty, err
	}
	return receipt, nil
}
