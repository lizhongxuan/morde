package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"unicode/utf8"

	"morde/server/internal/domain"
)

// MainAgentReplyStage is an internal, checkpoint-bound staging identity. It
// does not by itself authorize publication or prove a complete model answer.
type MainAgentReplyStage struct {
	ID       string
	Claim    ConversationRouteClaim
	Identity ConversationMainAgentIdentity
	Head     ConversationMainAgentCheckpointHead
	Source   MainAgentReplySource
}

// Source is the reported raw model output identity. It is an untrusted
// proposal until separately matched to the settled model/checkpoint evidence.
type MainAgentReplySource struct {
	Bytes  int64
	Digest []byte
}

type MainAgentReplyStageChunk struct {
	Index      int64
	Bytes      int
	Digest     []byte
	Ciphertext []byte
}

type MainAgentReplyStageState struct {
	State         string
	NextChunk     int64
	TotalBytes    int64
	ChunkChain    []byte
	NextEvidence  int64
	FinalObserved bool
}

type MainAgentReplyVerification struct {
	StageID       string `json:"stage_id"`
	ChunkCount    int64  `json:"chunk_count"`
	TotalBytes    int64  `json:"total_bytes"`
	ChunkChain    []byte `json:"chunk_chain"`
	EvidenceCount int64  `json:"evidence_count"`
	ReplyDigest   []byte `json:"reply_digest"`
}

type MainAgentReplyStageStore interface {
	BeginMainAgentReplyStage(context.Context, MainAgentReplyStage) error
	AppendMainAgentReplyStageChunk(context.Context, MainAgentReplyStage, MainAgentReplyStageChunk) (bool, error)
	ReadMainAgentReplyStageChunk(context.Context, MainAgentReplyStage, int64) (MainAgentReplyStageChunk, error)
	AppendMainAgentReplyStageEvidence(context.Context, MainAgentReplyStage, ConversationRouteContext,
		int64, MainConversationModelSegmentEvidence) (bool, error)
	ReadMainAgentReplyStageEvidence(context.Context, MainAgentReplyStage, ConversationRouteContext, int64) (MainAgentVerifiedReplySegment, error)
	ReadMainAgentReplyStageState(context.Context, MainAgentReplyStage) (MainAgentReplyStageState, error)
	CommitMainAgentReplyVerification(context.Context, MainAgentReplyStage, MainAgentReplyVerification, []byte) error
}

func MainAgentReplyChunkChain(previous []byte, index int64, size int, digest []byte) ([sha256.Size]byte, error) {
	if len(previous) != sha256.Size || index < 0 || size < 1 || size > mainAgentReplyChunkBytes || len(digest) != sha256.Size {
		return [sha256.Size]byte{}, domain.InvalidArgument("main_agent_reply", "reply chunk chain is invalid")
	}
	hash := sha256.New()
	_, _ = hash.Write([]byte("main-agent-reply-chunk-chain-v1"))
	_, _ = hash.Write(previous)
	var numbers [16]byte
	binary.BigEndian.PutUint64(numbers[:8], uint64(index))
	binary.BigEndian.PutUint64(numbers[8:], uint64(size))
	_, _ = hash.Write(numbers[:])
	_, _ = hash.Write(digest)
	var result [sha256.Size]byte
	copy(result[:], hash.Sum(nil))
	return result, nil
}

func mainAgentReplyVerificationAAD(stage MainAgentReplyStage) ([]byte, error) {
	if ValidateMainAgentReplyStage(stage) != nil {
		return nil, domain.InvalidArgument("main_agent_reply", "reply verification identity is invalid")
	}
	return json.Marshal(struct{ Purpose, Stage string }{"main-agent-reply-verification-v1", stage.ID})
}

func OpenMainAgentReplyVerification(sealer *Sealer, stage MainAgentReplyStage, ciphertext []byte) (MainAgentReplyVerification, error) {
	var receipt MainAgentReplyVerification
	if sealer == nil || len(ciphertext) < 29 || len(ciphertext) > 4096 {
		return receipt, domain.NewError(domain.CodeInvalidState, "reply verification receipt is unavailable")
	}
	aad, err := mainAgentReplyVerificationAAD(stage)
	if err != nil {
		return receipt, err
	}
	plain, err := sealer.OpenWithAAD(ciphertext, aad)
	if err != nil || decodeStrictRuntimeResult(plain, &receipt) != nil || receipt.StageID != stage.ID ||
		receipt.ChunkCount < 1 || receipt.TotalBytes < 1 || len(receipt.ChunkChain) != sha256.Size ||
		receipt.EvidenceCount < 1 || len(receipt.ReplyDigest) != sha256.Size {
		return MainAgentReplyVerification{}, domain.NewError(domain.CodeInvalidState, "reply verification receipt is invalid")
	}
	return receipt, nil
}

func ValidMainAgentReplyStageContext(stage MainAgentReplyStage, value ConversationRouteContext) bool {
	return ValidateMainAgentReplyStage(stage) == nil && conversationRouteContextMatchesClaim(value, stage.Claim) &&
		value.ActorID == stage.Claim.Message.ActorID && value.ReferenceTaskID == stage.Claim.Input.ReferenceTaskID &&
		domain.ValidModelConnectionID(value.ModelID)
}

// RecordEvidence records one ordered model observation only after the Store
// opens both its checkpoint page and settled model receipt under the live
// route, session, credential, model and project fences. It is not publication.
func (s *MainAgentReplyStageService) RecordEvidence(ctx context.Context, stage MainAgentReplyStage,
	value ConversationRouteContext, index int64, evidence MainConversationModelSegmentEvidence) (bool, error) {
	if s == nil || ctx == nil || !ValidMainAgentReplyStageContext(stage, value) || index < 0 ||
		!ValidDSHModelToolCallID(evidence.CallID) || evidence.ThroughSequence < 0 ||
		evidence.EventSequence <= evidence.ThroughSequence || evidence.EventSequence > stage.Head.Through ||
		len(evidence.ResponseDigest) != sha256.Size || len(evidence.CheckpointDigest) != sha256.Size {
		return false, domain.InvalidArgument("main_agent_reply", "reply source evidence is invalid")
	}
	return s.store.AppendMainAgentReplyStageEvidence(ctx, stage, value, index, evidence)
}

type MainAgentReplyStageService struct {
	store  MainAgentReplyStageStore
	sealer *Sealer
}

func NewMainAgentReplyStageService(store MainAgentReplyStageStore, sealer *Sealer) (*MainAgentReplyStageService, error) {
	if store == nil || sealer == nil {
		return nil, domain.InvalidArgument("main_agent_reply", "reply staging dependencies are unavailable")
	}
	return &MainAgentReplyStageService{store: store, sealer: sealer}, nil
}

func (s *MainAgentReplyStageService) Block(ctx context.Context, claim ConversationRouteClaim, stageID string,
	reason MainAgentReplyBlockReason) (bool, error) {
	if s == nil {
		return false, domain.InvalidArgument("main_agent_reply", "reply staging is unavailable")
	}
	delivery, ok := s.store.(MainAgentReplyDelivery)
	if !ok {
		return false, domain.NewError(domain.CodeUnsupported, "reply interruption is unavailable")
	}
	return delivery.BlockMainAgentReplyDelivery(ctx, claim, stageID, reason)
}

func NewMainAgentReplyStage(claim ConversationRouteClaim, identity ConversationMainAgentIdentity,
	head ConversationMainAgentCheckpointHead, source MainAgentReplySource) (MainAgentReplyStage, error) {
	if claim.ProgressContractVersion != 1 || !claim.MainAgentToolsEnabled || claim.Authorization.Version < 1 ||
		ValidateConversationMainAgentIdentity(claim, identity) != nil || head.Through < 0 ||
		head.Through > 1<<53-1 || len(head.Digest) != sha256.Size || source.Bytes < 1 || len(source.Digest) != sha256.Size {
		return MainAgentReplyStage{}, domain.InvalidArgument("main_agent_reply", "reply staging identity is invalid")
	}
	encoded, err := json.Marshal(struct {
		Purpose, Service, Owner, Actor, Conversation, Message, Project, Session, Agent string
		Generation, Authorization, Through, SourceBytes                                int64
		Checkpoint, SourceDigest                                                       string
	}{"main-agent-reply-stage-v1", identity.ServiceInstanceID, identity.OwnerID, identity.ActorID,
		identity.ConversationID, claim.Message.ID, claim.Input.ProjectID, identity.SessionID, identity.AgentID,
		identity.Generation, claim.Authorization.Version, head.Through, source.Bytes, hex.EncodeToString(head.Digest),
		hex.EncodeToString(source.Digest)})
	if err != nil {
		return MainAgentReplyStage{}, err
	}
	digest := sha256.Sum256(encoded)
	head.Digest = append([]byte(nil), head.Digest...)
	source.Digest = append([]byte(nil), source.Digest...)
	return MainAgentReplyStage{ID: "reply_" + hex.EncodeToString(digest[:]), Claim: claim, Identity: identity, Head: head, Source: source}, nil
}

func ValidateMainAgentReplyStage(stage MainAgentReplyStage) error {
	expected, err := NewMainAgentReplyStage(stage.Claim, stage.Identity, stage.Head, stage.Source)
	if err != nil || expected.ID != stage.ID {
		return domain.InvalidArgument("main_agent_reply", "reply staging identity changed")
	}
	return nil
}

func mainAgentReplyChunkAAD(stage MainAgentReplyStage, index int64, size int, digest []byte) ([]byte, error) {
	if ValidateMainAgentReplyStage(stage) != nil || index < 0 || size < 1 || size > mainAgentReplyChunkBytes || len(digest) != sha256.Size {
		return nil, domain.InvalidArgument("main_agent_reply", "reply chunk identity is invalid")
	}
	return json.Marshal(struct {
		Purpose, Stage, Digest string
		Index                  int64
		Bytes                  int
	}{"main-agent-reply-chunk-v1", stage.ID, hex.EncodeToString(digest), index, size})
}

func (s *MainAgentReplyStageService) Begin(ctx context.Context, claim ConversationRouteClaim,
	identity ConversationMainAgentIdentity, head ConversationMainAgentCheckpointHead, source MainAgentReplySource) (MainAgentReplyStage, error) {
	if s == nil || ctx == nil {
		return MainAgentReplyStage{}, domain.InvalidArgument("main_agent_reply", "reply staging is unavailable")
	}
	stage, err := NewMainAgentReplyStage(claim, identity, head, source)
	if err != nil {
		return MainAgentReplyStage{}, err
	}
	if err := s.store.BeginMainAgentReplyStage(ctx, stage); err != nil {
		return stage, err
	}
	return stage, nil
}

func (s *MainAgentReplyStageService) Append(ctx context.Context, stage MainAgentReplyStage, index int64,
	content []byte) (bool, error) {
	if s == nil || ctx == nil || ValidateMainAgentReplyStage(stage) != nil || index < 0 ||
		len(content) < 1 || len(content) > mainAgentReplyChunkBytes || !utf8.Valid(content) || bytes.IndexByte(content, 0) >= 0 {
		return false, domain.InvalidArgument("main_agent_reply", "reply chunk is invalid")
	}
	digest := sha256.Sum256(content)
	aad, err := mainAgentReplyChunkAAD(stage, index, len(content), digest[:])
	if err != nil {
		return false, err
	}
	ciphertext, err := s.sealer.SealWithAAD(content, aad)
	if err != nil {
		return false, errors.New("reply chunk encryption is unavailable")
	}
	return s.store.AppendMainAgentReplyStageChunk(ctx, stage, MainAgentReplyStageChunk{
		Index: index, Bytes: len(content), Digest: digest[:], Ciphertext: ciphertext,
	})
}

func OpenMainAgentReplyStageChunk(sealer *Sealer, stage MainAgentReplyStage, chunk MainAgentReplyStageChunk) ([]byte, error) {
	if sealer == nil || chunk.Index < 0 || len(chunk.Ciphertext) != chunk.Bytes+28 {
		return nil, domain.NewError(domain.CodeInvalidState, "reply chunk is unavailable")
	}
	aad, err := mainAgentReplyChunkAAD(stage, chunk.Index, chunk.Bytes, chunk.Digest)
	if err != nil {
		return nil, err
	}
	plain, err := sealer.OpenWithAAD(chunk.Ciphertext, aad)
	if err != nil || len(plain) != chunk.Bytes || !utf8.Valid(plain) || bytes.IndexByte(plain, 0) >= 0 {
		return nil, domain.NewError(domain.CodeInvalidState, "reply chunk cannot be verified")
	}
	digest := sha256.Sum256(plain)
	if !bytes.Equal(digest[:], chunk.Digest) {
		return nil, domain.NewError(domain.CodeInvalidState, "reply chunk digest changed")
	}
	return plain, nil
}

func (s *MainAgentReplyStageService) Read(ctx context.Context, stage MainAgentReplyStage, index int64) ([]byte, error) {
	if s == nil || ctx == nil || ValidateMainAgentReplyStage(stage) != nil || index < 0 {
		return nil, domain.InvalidArgument("main_agent_reply", "reply chunk read identity is invalid")
	}
	chunk, err := s.store.ReadMainAgentReplyStageChunk(ctx, stage, index)
	if err != nil {
		return nil, err
	}
	if chunk.Index != index {
		return nil, domain.NewError(domain.CodeInvalidState, "reply chunk index changed")
	}
	return OpenMainAgentReplyStageChunk(s.sealer, stage, chunk)
}
