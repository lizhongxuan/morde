package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
)

const maxConversationMainAgentCheckpointBytes = 1 << 20

var conversationMainAgentIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// ConversationMainAgentIdentityForClaim returns the stable DSH session
// assigned to an authorized conversation. Message IDs are excluded so later
// turns resume the same durable session.
func ConversationMainAgentIdentityForClaim(claim ConversationRouteClaim) ConversationMainAgentIdentity {
	seed := strings.Join([]string{"morde-dsh-main-agent-session-v1", claim.ServiceInstanceID, claim.Message.OwnerID,
		claim.Message.ActorID, claim.Message.ConversationID}, "\n")
	identityDigest := sha256.Sum256([]byte(seed))
	generation := claim.MainAgentSessionGeneration
	if generation < 1 {
		generation = 1
	}
	sessionDigest := identityDigest
	if generation > 1 {
		sessionDigest = sha256.Sum256([]byte(seed + "\nprivacy-generation:" + strconv.FormatInt(generation, 10)))
	}
	agentValue := hex.EncodeToString(identityDigest[:])
	sessionValue := hex.EncodeToString(sessionDigest[:])
	return ConversationMainAgentIdentity{ServiceInstanceID: claim.ServiceInstanceID, OwnerID: claim.Message.OwnerID,
		ActorID: claim.Message.ActorID, ConversationID: claim.Message.ConversationID,
		AgentID: "main_" + agentValue[:32], Generation: generation, SessionID: "main_session_" + sessionValue[:40]}
}

// ConversationMainAgentIdentity is stable for one authorized conversation.
// Message identity and authorization are checked on each route claim instead
// of being pinned to this durable DSH session identity.
type ConversationMainAgentIdentity struct {
	ServiceInstanceID string
	OwnerID           string
	ActorID           string
	ConversationID    string
	AgentID           string
	Generation        int64
	SessionID         string
}

type ConversationMainAgentCheckpointCommand struct {
	Claim    ConversationRouteClaim
	Identity ConversationMainAgentIdentity
	From     int64
	Through  int64
	Digest   []byte
	Payload  []byte
}

type ConversationMainAgentCheckpointHead struct {
	Through int64
	Digest  []byte
}

type ConversationMainAgentCheckpointPageRequest struct {
	Claim         ConversationRouteClaim
	Identity      ConversationMainAgentIdentity
	From          int64
	Through       int64
	ThroughDigest []byte
}

type StoredConversationMainAgentCheckpoint struct {
	Identity    ConversationMainAgentIdentity
	From        int64
	Through     int64
	Digest      []byte
	Ciphertext  []byte
	ToolResults []ConversationMainAgentCheckpointToolResult
}

// ConversationMainAgentCheckpointToolResult is a digest-only observation from
// the encrypted DSH checkpoint page, not a claim that dispatch succeeded.
type ConversationMainAgentCheckpointToolResult struct {
	CallID        string
	EventSequence int64
	ResultDigest  []byte
}

type ConversationMainAgentCheckpointStore interface {
	SaveConversationMainAgentCheckpoint(context.Context, ConversationRouteClaim, StoredConversationMainAgentCheckpoint) (bool, error)
	ReadConversationMainAgentCheckpointHead(context.Context, ConversationRouteClaim, ConversationMainAgentIdentity) (ConversationMainAgentCheckpointHead, error)
	ReadConversationMainAgentCheckpointPage(context.Context, ConversationRouteClaim, ConversationMainAgentIdentity, int64, int64, []byte) (StoredConversationMainAgentCheckpoint, error)
}

type ConversationMainAgentCheckpointPage struct {
	From    int64
	Through int64
	Digest  []byte
	Payload []byte
}

type ConversationMainAgentCheckpointService struct {
	store  ConversationMainAgentCheckpointStore
	sealer *Sealer
}

func NewConversationMainAgentCheckpointService(store ConversationMainAgentCheckpointStore, sealer *Sealer) (*ConversationMainAgentCheckpointService, error) {
	if store == nil || sealer == nil {
		return nil, domain.NewError(domain.CodeInvalidArgument, "main Agent checkpoint dependencies are required")
	}
	return &ConversationMainAgentCheckpointService{store: store, sealer: sealer}, nil
}

func ValidateConversationMainAgentIdentity(claim ConversationRouteClaim, identity ConversationMainAgentIdentity) error {
	if claim.Message.Role != conversation.RoleUser || claim.Message.Sequence < 1 || claim.LeaseOwner == "" || claim.LeaseVersion < 1 ||
		claim.MainAgentSessionLeaseVersion < 1 || claim.ExecutionVersion != ConversationRouteExecutionVersionMainAgent ||
		!domain.ValidServiceInstanceID(claim.ServiceInstanceID) || !domain.ValidUserID(claim.Message.OwnerID) ||
		!domain.ValidUserID(claim.Message.ActorID) || !domain.ValidConversationID(claim.Message.ConversationID) ||
		!domain.ValidMessageID(claim.Message.ID) || !conversationMainAgentIDPattern.MatchString(identity.AgentID) ||
		!conversationMainAgentIDPattern.MatchString(identity.SessionID) || identity.Generation < 1 ||
		identity.ServiceInstanceID != claim.ServiceInstanceID || identity.OwnerID != claim.Message.OwnerID ||
		identity.ActorID != claim.Message.ActorID || identity.ConversationID != claim.Message.ConversationID {
		return domain.InvalidArgument("main_agent_identity", "main Agent identity does not match the authorized route claim")
	}
	expected := ConversationMainAgentIdentityForClaim(claim)
	if identity.AgentID != expected.AgentID || identity.Generation != expected.Generation || identity.SessionID != expected.SessionID {
		return domain.InvalidArgument("main_agent_identity", "main Agent session generation does not match the route claim")
	}
	return nil
}

func (s *ConversationMainAgentCheckpointService) Head(ctx context.Context, claim ConversationRouteClaim,
	identity ConversationMainAgentIdentity) (ConversationMainAgentCheckpointHead, error) {
	if ctx == nil || ValidateConversationMainAgentIdentity(claim, identity) != nil {
		return ConversationMainAgentCheckpointHead{}, domain.InvalidArgument("main_agent_checkpoint", "main Agent checkpoint identity is invalid")
	}
	head, err := s.store.ReadConversationMainAgentCheckpointHead(ctx, claim, identity)
	if err != nil {
		return ConversationMainAgentCheckpointHead{}, err
	}
	if head.Through < -1 || head.Through == -1 && len(head.Digest) != 0 ||
		head.Through >= 0 && len(head.Digest) != sha256.Size {
		return ConversationMainAgentCheckpointHead{}, domain.NewError(domain.CodeInvalidState, "main Agent checkpoint head is invalid")
	}
	head.Digest = append([]byte(nil), head.Digest...)
	return head, nil
}

func (s *ConversationMainAgentCheckpointService) Save(ctx context.Context, command ConversationMainAgentCheckpointCommand) (bool, error) {
	if ctx == nil || ValidateConversationMainAgentIdentity(command.Claim, command.Identity) != nil || command.From < 0 ||
		command.Through < command.From || command.Through > 1<<53-1 || len(command.Payload) == 0 ||
		len(command.Payload) > maxConversationMainAgentCheckpointBytes || !utf8.Valid(command.Payload) || !json.Valid(command.Payload) ||
		len(command.Digest) != sha256.Size {
		return false, domain.InvalidArgument("main_agent_checkpoint", "main Agent checkpoint is invalid")
	}
	digest := sha256.Sum256(command.Payload)
	if !bytes.Equal(digest[:], command.Digest) {
		return false, domain.InvalidArgument("main_agent_checkpoint", "main Agent checkpoint digest is invalid")
	}
	envelope, err := json.Marshal(struct {
		Identity ConversationMainAgentIdentity `json:"identity"`
		From     int64                         `json:"from"`
		Through  int64                         `json:"through"`
		Digest   []byte                        `json:"digest"`
		Payload  []byte                        `json:"payload"`
	}{command.Identity, command.From, command.Through, command.Digest, command.Payload})
	if err != nil {
		return false, fmt.Errorf("encode main Agent checkpoint: %w", err)
	}
	ciphertext, err := s.sealer.Seal(envelope)
	if err != nil {
		return false, fmt.Errorf("seal main Agent checkpoint: %w", err)
	}
	return s.store.SaveConversationMainAgentCheckpoint(ctx, command.Claim, StoredConversationMainAgentCheckpoint{
		Identity: command.Identity, From: command.From, Through: command.Through,
		Digest: append([]byte(nil), command.Digest...), Ciphertext: ciphertext,
		ToolResults: mainAgentCheckpointToolResults(command.Payload, command.Identity.SessionID, command.From, command.Through),
	})
}

// Only a structurally valid DSH page can create evidence. Pages using older
// formats remain readable, but do not imply that a particular tool result was
// checkpointed. The store binds observations to its own call and settlement.
func mainAgentCheckpointToolResults(payload []byte, sessionID string, from, through int64) []ConversationMainAgentCheckpointToolResult {
	var page struct {
		Header struct {
			ID string `json:"id"`
		} `json:"header"`
		From   *int64 `json:"from_seq"`
		Events []struct {
			Type            string  `json:"type"`
			Sequence        *int64  `json:"seq"`
			SurfaceOp       string  `json:"surfaceOp"`
			SourceEventSeqs []int64 `json:"sourceEventSeqs"`
			Data            struct {
				Message struct {
					Role       string `json:"role"`
					ToolCallID string `json:"toolCallId"`
					IsError    *bool  `json:"isError"`
					Source     struct {
						Kind   string `json:"kind"`
						CallID string `json:"callId"`
					} `json:"source"`
					Content []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"content"`
				} `json:"message"`
			} `json:"data"`
		} `json:"events"`
	}
	if !uniqueMainAgentCheckpointJSON(payload) || json.Unmarshal(payload, &page) != nil || page.Header.ID != sessionID || page.From == nil || *page.From != from ||
		through < from || int64(len(page.Events)) != through-from+1 {
		return nil
	}
	for index, event := range page.Events {
		if event.Sequence == nil || *event.Sequence != from+int64(index) {
			return nil
		}
	}
	var observations []ConversationMainAgentCheckpointToolResult
	seen := make(map[string]bool)
	for _, event := range page.Events {
		message := event.Data.Message
		if event.Type != "tool/result" || event.SurfaceOp != "append" || len(event.SourceEventSeqs) != 1 ||
			event.SourceEventSeqs[0] < 0 || event.SourceEventSeqs[0] >= *event.Sequence ||
			message.Role != "tool" || message.IsError == nil || *message.IsError || message.Source.Kind != "tool" ||
			message.Source.CallID != message.ToolCallID || !ValidDSHModelToolCallID(message.ToolCallID) ||
			len(message.Content) != 1 || message.Content[0].Type != "text" ||
			!utf8.ValidString(message.Content[0].Text) || strings.ContainsRune(message.Content[0].Text, '\x00') {
			continue
		}
		if seen[message.ToolCallID] {
			return nil
		}
		seen[message.ToolCallID] = true
		digest := sha256.Sum256([]byte(message.Content[0].Text))
		observations = append(observations, ConversationMainAgentCheckpointToolResult{
			CallID: message.ToolCallID, EventSequence: *event.Sequence, ResultDigest: digest[:],
		})
	}
	return observations
}

// A page is parsed by both the checkpoint Runtime and this service. Reject
// duplicate object keys at every level so their interpretations cannot differ.
func uniqueMainAgentCheckpointJSON(payload []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var value func(int) bool
	value = func(depth int) bool {
		if depth > 64 {
			return false
		}
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return true
		}
		switch delim {
		case '{':
			keys := make(map[string]bool)
			for decoder.More() {
				key, err := decoder.Token()
				name, ok := key.(string)
				if err != nil || !ok || keys[name] || !value(depth+1) {
					return false
				}
				keys[name] = true
			}
			end, err := decoder.Token()
			return err == nil && end == json.Delim('}')
		case '[':
			for decoder.More() {
				if !value(depth + 1) {
					return false
				}
			}
			end, err := decoder.Token()
			return err == nil && end == json.Delim(']')
		}
		return false
	}
	return value(0) && decoder.Decode(new(any)) == io.EOF
}

func (s *ConversationMainAgentCheckpointService) ReadPage(ctx context.Context, request ConversationMainAgentCheckpointPageRequest) (ConversationMainAgentCheckpointPage, error) {
	if ctx == nil || ValidateConversationMainAgentIdentity(request.Claim, request.Identity) != nil || request.From < 0 ||
		request.Through < request.From || request.Through > 1<<53-1 || len(request.ThroughDigest) != sha256.Size {
		return ConversationMainAgentCheckpointPage{}, domain.InvalidArgument("main_agent_checkpoint", "main Agent checkpoint page request is invalid")
	}
	stored, err := s.store.ReadConversationMainAgentCheckpointPage(ctx, request.Claim, request.Identity,
		request.From, request.Through, request.ThroughDigest)
	if err != nil {
		return ConversationMainAgentCheckpointPage{}, err
	}
	return OpenConversationMainAgentCheckpointPage(s.sealer, request, stored)
}

// OpenConversationMainAgentCheckpointPage verifies an already authorized,
// encrypted page. The Store must independently hold the current claim fence.
func OpenConversationMainAgentCheckpointPage(sealer *Sealer, request ConversationMainAgentCheckpointPageRequest,
	stored StoredConversationMainAgentCheckpoint) (ConversationMainAgentCheckpointPage, error) {
	if sealer == nil || ValidateConversationMainAgentIdentity(request.Claim, request.Identity) != nil || request.From < 0 ||
		request.Through < request.From || request.Through > 1<<53-1 || len(request.ThroughDigest) != sha256.Size {
		return ConversationMainAgentCheckpointPage{}, domain.InvalidArgument("main_agent_checkpoint", "main Agent checkpoint page request is invalid")
	}
	if stored.Identity != request.Identity || stored.From != request.From || stored.Through < stored.From ||
		stored.Through > request.Through || len(stored.Digest) != sha256.Size || len(stored.Ciphertext) == 0 {
		return ConversationMainAgentCheckpointPage{}, domain.NewError(domain.CodeInvalidState, "main Agent checkpoint page is invalid")
	}
	plain, err := sealer.Open(stored.Ciphertext)
	if err != nil {
		return ConversationMainAgentCheckpointPage{}, errors.New("main Agent checkpoint page could not be opened")
	}
	var envelope struct {
		Identity ConversationMainAgentIdentity `json:"identity"`
		From     int64                         `json:"from"`
		Through  int64                         `json:"through"`
		Digest   []byte                        `json:"digest"`
		Payload  []byte                        `json:"payload"`
	}
	decoder := json.NewDecoder(bytes.NewReader(plain))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&envelope) != nil || decoder.Decode(new(any)) != io.EOF || envelope.Identity != stored.Identity ||
		envelope.From != stored.From || envelope.Through != stored.Through || !bytes.Equal(envelope.Digest, stored.Digest) ||
		len(envelope.Payload) == 0 || len(envelope.Payload) > maxConversationMainAgentCheckpointBytes ||
		!utf8.Valid(envelope.Payload) || !json.Valid(envelope.Payload) {
		return ConversationMainAgentCheckpointPage{}, domain.NewError(domain.CodeInvalidState, "main Agent checkpoint plaintext does not match its identity")
	}
	digest := sha256.Sum256(envelope.Payload)
	if !bytes.Equal(digest[:], stored.Digest) || stored.Through == request.Through && !bytes.Equal(stored.Digest, request.ThroughDigest) {
		return ConversationMainAgentCheckpointPage{}, domain.NewError(domain.CodeInvalidState, "main Agent checkpoint digest chain is invalid")
	}
	return ConversationMainAgentCheckpointPage{From: stored.From, Through: stored.Through,
		Digest: append([]byte(nil), stored.Digest...), Payload: append([]byte(nil), envelope.Payload...)}, nil
}
