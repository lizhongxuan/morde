package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"morde/server/internal/domain"
)

// StoredConversationMainAgentTurnInput is an encrypted, immutable first Turn
// envelope. The two digests bind it to the accepted message and authorization.
type StoredConversationMainAgentTurnInput struct {
	Identity            ConversationMainAgentIdentity
	MessageID           string
	InputDigest         []byte
	AuthorizationDigest []byte
	EnvelopeDigest      []byte
	Ciphertext          []byte
}

type ConversationMainAgentTurnInputStore interface {
	BindConversationMainAgentTurnInput(context.Context, ConversationRouteClaim, StoredConversationMainAgentTurnInput) (StoredConversationMainAgentTurnInput, error)
}

func mainAgentTurnInputAAD(value StoredConversationMainAgentTurnInput) ([]byte, error) {
	return json.Marshal(struct {
		Purpose                          string
		Identity                         ConversationMainAgentIdentity
		MessageID                        string
		InputDigest, AuthorizationDigest []byte
	}{"main-agent-turn-input-v1", value.Identity, value.MessageID, value.InputDigest, value.AuthorizationDigest})
}

// BindTurnInput fixes the first authorized envelope for one message/session.
// Later starts reuse it, even if today's history projection differs; a changed
// accepted message or authorization can never inherit the original envelope.
func (s *ConversationMainAgentCheckpointService) BindTurnInput(ctx context.Context, claim ConversationRouteClaim,
	identity ConversationMainAgentIdentity, candidate []byte) ([]byte, error) {
	if s == nil || s.sealer == nil {
		return nil, domain.NewError(domain.CodeUnsupported, "main Agent Turn input storage is unavailable")
	}
	store, ok := s.store.(ConversationMainAgentTurnInputStore)
	if !ok {
		return nil, domain.NewError(domain.CodeUnsupported, "main Agent Turn input storage is unavailable")
	}
	if ctx == nil || !claim.MainAgentToolsEnabled || ValidateConversationMainAgentIdentity(claim, identity) != nil ||
		len(candidate) == 0 || len(candidate) > maxConversationMainAgentCheckpointBytes || !utf8.Valid(candidate) ||
		!uniqueMainAgentCheckpointJSON(candidate) {
		return nil, domain.InvalidArgument("main_agent_input", "main Agent Turn input is invalid")
	}
	source, err := json.Marshal(struct {
		MessageID, OwnerID, ActorID, ConversationID, Content string
		Sequence                                             int64
		Input                                                ConversationRoutingInput
	}{claim.Message.ID, claim.Message.OwnerID, claim.Message.ActorID, claim.Message.ConversationID,
		claim.Message.Content, claim.Message.Sequence, claim.Input})
	if err != nil {
		return nil, fmt.Errorf("encode main Agent input identity: %w", err)
	}
	authorization, err := json.Marshal(claim.Authorization)
	if err != nil {
		return nil, fmt.Errorf("encode main Agent input authorization: %w", err)
	}
	inputDigest, authDigest, envelopeDigest := sha256.Sum256(source), sha256.Sum256(authorization), sha256.Sum256(candidate)
	value := StoredConversationMainAgentTurnInput{Identity: identity, MessageID: claim.Message.ID,
		InputDigest: inputDigest[:], AuthorizationDigest: authDigest[:], EnvelopeDigest: envelopeDigest[:]}
	aad, err := mainAgentTurnInputAAD(value)
	if err != nil {
		return nil, err
	}
	value.Ciphertext, err = s.sealer.SealWithAAD(candidate, aad)
	if err != nil {
		return nil, errors.New("main Agent Turn input could not be encrypted")
	}
	stored, err := store.BindConversationMainAgentTurnInput(ctx, claim, value)
	if err != nil {
		return nil, err
	}
	if stored.Identity != identity || stored.MessageID != claim.Message.ID || !bytes.Equal(stored.InputDigest, value.InputDigest) ||
		!bytes.Equal(stored.AuthorizationDigest, value.AuthorizationDigest) || len(stored.EnvelopeDigest) != sha256.Size || len(stored.Ciphertext) == 0 {
		return nil, domain.NewError(domain.CodeConflict, "main Agent Turn input identity changed")
	}
	aad, err = mainAgentTurnInputAAD(stored)
	if err != nil {
		return nil, err
	}
	plain, err := s.sealer.OpenWithAAD(stored.Ciphertext, aad)
	if err != nil {
		return nil, domain.NewError(domain.CodeInvalidState, "main Agent Turn input cannot be decrypted")
	}
	actual := sha256.Sum256(plain)
	if !bytes.Equal(actual[:], stored.EnvelopeDigest) || len(plain) == 0 || len(plain) > maxConversationMainAgentCheckpointBytes ||
		!utf8.Valid(plain) || !uniqueMainAgentCheckpointJSON(plain) {
		return nil, domain.NewError(domain.CodeInvalidState, "main Agent Turn input is invalid")
	}
	return plain, nil
}
