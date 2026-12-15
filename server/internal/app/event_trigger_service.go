package app

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"math"
	"strings"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

const eventTriggerSecretBytes = 32

type EventTriggerRecord struct {
	Config         eventtrigger.Trigger
	IdempotencyKey string
	SecretCipher   []byte
}

type EventTriggerStore interface {
	CreateEventTrigger(context.Context, EventTriggerRecord) (EventTriggerRecord, bool, error)
	ListEventTriggers(context.Context, string) ([]EventTriggerRecord, error)
	GetEventTrigger(context.Context, string, string) (EventTriggerRecord, error)
	GetEventTriggerForVerification(context.Context, string) (EventTriggerRecord, error)
	UpdateEventTrigger(context.Context, string, eventtrigger.Trigger, int64) (eventtrigger.Trigger, error)
	SetEventTriggerEnabled(context.Context, string, string, bool, int64, string) (eventtrigger.Trigger, error)
	RotateEventTriggerSecret(context.Context, string, string, int64, []byte, int64, string) (eventtrigger.Trigger, error)
	DeleteEventTrigger(context.Context, string, string, int64) error
	AuthorizeEventTriggerWait(context.Context, TaskWaitEventIngressRequest) (int64, error)
}

type EventTriggerView struct {
	ID                   string
	Name                 string
	TargetConversationID string
	Protocol             eventtrigger.EventTriggerProtocol
	EventTypes           []string
	Action               eventtrigger.Action
	ActionEventType      string
	Instruction          string
	AllowedTools         []string
	ResourceIDs          []string
	Enabled              bool
	Revision             int64
	SecretVersion        int64
	HasSecret            bool
	ExpiresAt            *time.Time
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

type CreateEventTriggerCommand struct {
	IdempotencyKey       string
	Name                 string
	TargetConversationID string
	Protocol             eventtrigger.EventTriggerProtocol
	EventTypes           []string
	Action               eventtrigger.Action
	ActionEventType      string
	Instruction          string
	AllowedTools         []string
	ResourceIDs          []string
	ExpiresAt            *time.Time
}

type UpdateEventTriggerCommand struct {
	ExpectedRevision     int64
	Name                 string
	TargetConversationID string
	Protocol             eventtrigger.EventTriggerProtocol
	EventTypes           []string
	Action               eventtrigger.Action
	ActionEventType      string
	Instruction          string
	AllowedTools         []string
	ResourceIDs          []string
	ExpiresAt            *time.Time
}

type EventTriggerRevisionCommand struct {
	ExpectedRevision int64
}

type CreateEventTriggerResult struct {
	Trigger EventTriggerView
	Secret  string
}

type EventTriggerService struct {
	store  EventTriggerStore
	sealer *Sealer
	now    func() time.Time
}

func NewEventTriggerService(store EventTriggerStore, sealer *Sealer) (*EventTriggerService, error) {
	if store == nil || sealer == nil {
		return nil, domain.NewError(domain.CodeInvalidArgument, "event trigger dependencies are required")
	}
	return &EventTriggerService{store: store, sealer: sealer, now: time.Now}, nil
}

func (s *EventTriggerService) List(ctx context.Context, principal identity.Principal) ([]EventTriggerView, error) {
	if err := validateEventTriggerPrincipal(principal); err != nil {
		return nil, err
	}
	records, err := s.store.ListEventTriggers(ctx, principal.UserID)
	if err != nil {
		return nil, err
	}
	views := make([]EventTriggerView, 0, len(records))
	for _, record := range records {
		views = append(views, eventTriggerView(record.Config))
	}
	return views, nil
}

func (s *EventTriggerService) Get(ctx context.Context, principal identity.Principal, id string) (EventTriggerView, error) {
	if err := validateEventTriggerPrincipal(principal); err != nil {
		return EventTriggerView{}, err
	}
	if !eventtrigger.ValidID(id) {
		return EventTriggerView{}, domain.NewError(domain.CodeNotFound, "event trigger not found")
	}
	record, err := s.store.GetEventTrigger(ctx, principal.UserID, id)
	if err != nil {
		return EventTriggerView{}, err
	}
	return eventTriggerView(record.Config), nil
}

func (s *EventTriggerService) Create(ctx context.Context, principal identity.Principal, command CreateEventTriggerCommand) (CreateEventTriggerResult, error) {
	if err := validateEventTriggerPrincipal(principal); err != nil {
		return CreateEventTriggerResult{}, err
	}
	if !domain.ValidOperationID(command.IdempotencyKey) {
		return CreateEventTriggerResult{}, domain.InvalidArgument("idempotency_key", "a valid event trigger idempotency key is required")
	}
	id, err := eventtrigger.NewID()
	if err != nil {
		return CreateEventTriggerResult{}, fmt.Errorf("generate event trigger ID: %w", err)
	}
	secret := make([]byte, eventTriggerSecretBytes)
	if _, err := rand.Read(secret); err != nil {
		return CreateEventTriggerResult{}, fmt.Errorf("generate event trigger secret: %w", err)
	}
	defer clear(secret)
	config, err := (eventtrigger.Trigger{
		ID: id, OwnerID: principal.UserID, Name: command.Name, TargetConversationID: command.TargetConversationID,
		Protocol:   command.Protocol,
		EventTypes: command.EventTypes, Action: command.Action, ActionEventType: command.ActionEventType,
		Instruction: command.Instruction, AllowedTools: command.AllowedTools, ResourceIDs: command.ResourceIDs,
		AuthorizationTokenID: principal.TokenID,
		Revision:             1, SecretVersion: 1, HasSecret: true, ExpiresAt: command.ExpiresAt,
	}).Normalize()
	if err != nil {
		return CreateEventTriggerResult{}, domain.InvalidArgument("event_trigger", "event trigger configuration is invalid")
	}
	ciphertext, err := s.sealer.SealWithAAD(secret, eventTriggerSecretAAD(config.OwnerID, string(config.ID), config.SecretVersion))
	if err != nil {
		return CreateEventTriggerResult{}, fmt.Errorf("encrypt event trigger secret: %w", err)
	}
	created, inserted, err := s.store.CreateEventTrigger(ctx, EventTriggerRecord{
		Config: config, IdempotencyKey: command.IdempotencyKey, SecretCipher: ciphertext,
	})
	if err != nil {
		return CreateEventTriggerResult{}, err
	}
	if !inserted {
		return CreateEventTriggerResult{}, domain.NewError(domain.CodeIdempotencyConflict, "event trigger creation was already accepted; inspect the trigger or rotate its secret")
	}
	return CreateEventTriggerResult{
		Trigger: eventTriggerView(created.Config), Secret: base64.RawURLEncoding.EncodeToString(secret),
	}, nil
}

func (s *EventTriggerService) Update(ctx context.Context, principal identity.Principal, id string, command UpdateEventTriggerCommand) (EventTriggerView, error) {
	if err := validateEventTriggerPrincipal(principal); err != nil {
		return EventTriggerView{}, err
	}
	if !eventtrigger.ValidID(id) {
		return EventTriggerView{}, domain.NewError(domain.CodeNotFound, "event trigger not found")
	}
	if command.ExpectedRevision < 1 {
		return EventTriggerView{}, domain.InvalidArgument("expected_revision", "a positive event trigger revision is required")
	}
	current, err := s.store.GetEventTrigger(ctx, principal.UserID, id)
	if err != nil {
		return EventTriggerView{}, err
	}
	if current.Config.Revision != command.ExpectedRevision {
		return EventTriggerView{}, domain.NewError(domain.CodeConflict, "event trigger changed during update")
	}
	if current.Config.Revision == math.MaxInt64 {
		return EventTriggerView{}, domain.NewError(domain.CodeConflict, "event trigger revision is exhausted")
	}
	if !command.Protocol.Valid() || current.Config.Protocol.Valid() && command.Protocol != current.Config.Protocol ||
		current.Config.Protocol == eventtrigger.EventTriggerProtocolUnconfigured && current.Config.HasSecret {
		return EventTriggerView{}, domain.InvalidArgument("protocol", "event trigger protocol cannot change after secret issuance")
	}
	config := current.Config
	config.Name, config.TargetConversationID = command.Name, command.TargetConversationID
	config.Protocol = command.Protocol
	config.EventTypes, config.Action, config.ActionEventType = command.EventTypes, command.Action, command.ActionEventType
	config.Instruction, config.AllowedTools, config.ResourceIDs = command.Instruction, command.AllowedTools, command.ResourceIDs
	config.AuthorizationTokenID = principal.TokenID
	config.ExpiresAt = command.ExpiresAt
	config.Revision++
	config, err = config.Normalize()
	if err != nil {
		return EventTriggerView{}, domain.InvalidArgument("event_trigger", "event trigger configuration is invalid")
	}
	updated, err := s.store.UpdateEventTrigger(ctx, principal.UserID, config, command.ExpectedRevision)
	if err != nil {
		return EventTriggerView{}, err
	}
	return eventTriggerView(updated), nil
}

func (s *EventTriggerService) SetEnabled(ctx context.Context, principal identity.Principal, id string, enabled bool, command EventTriggerRevisionCommand) (EventTriggerView, error) {
	if err := validateEventTriggerPrincipal(principal); err != nil {
		return EventTriggerView{}, err
	}
	if !eventtrigger.ValidID(id) {
		return EventTriggerView{}, domain.NewError(domain.CodeNotFound, "event trigger not found")
	}
	if command.ExpectedRevision < 1 {
		return EventTriggerView{}, domain.InvalidArgument("expected_revision", "a positive event trigger revision is required")
	}
	current, err := s.store.GetEventTrigger(ctx, principal.UserID, id)
	if err != nil {
		return EventTriggerView{}, err
	}
	if current.Config.Revision != command.ExpectedRevision {
		return EventTriggerView{}, domain.NewError(domain.CodeConflict, "event trigger changed during update")
	}
	if current.Config.Revision == math.MaxInt64 {
		return EventTriggerView{}, domain.NewError(domain.CodeConflict, "event trigger revision is exhausted")
	}
	if enabled && (!current.Config.Protocol.Valid() || !current.Config.HasSecret || current.Config.ExpiresAt != nil && !current.Config.ExpiresAt.After(s.now())) {
		return EventTriggerView{}, domain.NewError(domain.CodeInvalidState, "event trigger has no usable secret or has expired")
	}
	updated, err := s.store.SetEventTriggerEnabled(ctx, principal.UserID, id, enabled, command.ExpectedRevision, principal.TokenID)
	if err != nil {
		return EventTriggerView{}, err
	}
	return eventTriggerView(updated), nil
}

func (s *EventTriggerService) RotateSecret(ctx context.Context, principal identity.Principal, id string, command EventTriggerRevisionCommand) (CreateEventTriggerResult, error) {
	if err := validateEventTriggerPrincipal(principal); err != nil {
		return CreateEventTriggerResult{}, err
	}
	if !eventtrigger.ValidID(id) {
		return CreateEventTriggerResult{}, domain.NewError(domain.CodeNotFound, "event trigger not found")
	}
	if command.ExpectedRevision < 1 {
		return CreateEventTriggerResult{}, domain.InvalidArgument("expected_revision", "a positive event trigger revision is required")
	}
	current, err := s.store.GetEventTrigger(ctx, principal.UserID, id)
	if err != nil {
		return CreateEventTriggerResult{}, err
	}
	if current.Config.Revision != command.ExpectedRevision {
		return CreateEventTriggerResult{}, domain.NewError(domain.CodeConflict, "event trigger changed during secret rotation")
	}
	if !current.Config.Protocol.Valid() {
		return CreateEventTriggerResult{}, domain.NewError(domain.CodeInvalidState, "event trigger protocol must be configured before rotating its secret")
	}
	if current.Config.Revision == math.MaxInt64 || current.Config.SecretVersion == math.MaxInt64 {
		return CreateEventTriggerResult{}, domain.NewError(domain.CodeConflict, "event trigger secret version is exhausted")
	}
	secret := make([]byte, eventTriggerSecretBytes)
	if _, err := rand.Read(secret); err != nil {
		return CreateEventTriggerResult{}, fmt.Errorf("generate event trigger secret: %w", err)
	}
	defer clear(secret)
	secretVersion := current.Config.SecretVersion + 1
	ciphertext, err := s.sealer.SealWithAAD(secret, eventTriggerSecretAAD(principal.UserID, id, secretVersion))
	if err != nil {
		return CreateEventTriggerResult{}, fmt.Errorf("encrypt event trigger secret: %w", err)
	}
	updated, err := s.store.RotateEventTriggerSecret(ctx, principal.UserID, id, command.ExpectedRevision, ciphertext, secretVersion, principal.TokenID)
	if err != nil {
		return CreateEventTriggerResult{}, err
	}
	return CreateEventTriggerResult{Trigger: eventTriggerView(updated), Secret: base64.RawURLEncoding.EncodeToString(secret)}, nil
}

func (s *EventTriggerService) Delete(ctx context.Context, principal identity.Principal, id string, command EventTriggerRevisionCommand) error {
	if err := validateEventTriggerPrincipal(principal); err != nil {
		return err
	}
	if !eventtrigger.ValidID(id) {
		return domain.NewError(domain.CodeNotFound, "event trigger not found")
	}
	if command.ExpectedRevision < 1 {
		return domain.InvalidArgument("expected_revision", "a positive event trigger revision is required")
	}
	if command.ExpectedRevision == math.MaxInt64 {
		return domain.NewError(domain.CodeConflict, "event trigger revision is exhausted")
	}
	return s.store.DeleteEventTrigger(ctx, principal.UserID, id, command.ExpectedRevision)
}

// VerifyWebhook resolves the active secret without ever returning it to the caller.
func (s *EventTriggerService) VerifyWebhook(ctx context.Context, id string, input EventTriggerWebhookVerificationInput) error {
	if s == nil || s.store == nil || s.sealer == nil {
		return domain.NewError(domain.CodeUnsupported, "event trigger verification is unavailable")
	}
	if !eventtrigger.ValidID(id) {
		return domain.NewError(domain.CodeUnauthenticated, "webhook authentication failed")
	}
	record, err := s.store.GetEventTriggerForVerification(ctx, id)
	if err != nil {
		if domain.CodeOf(err) == domain.CodeNotFound {
			return domain.NewError(domain.CodeUnauthenticated, "webhook authentication failed")
		}
		return err
	}
	if !record.Config.Enabled || record.Config.DeletedAt != nil || record.Config.Protocol != eventtrigger.EventTriggerProtocolGeneric || !record.Config.HasSecret ||
		record.Config.ExpiresAt != nil && !record.Config.ExpiresAt.After(s.now()) {
		return domain.NewError(domain.CodeUnauthenticated, "webhook authentication failed")
	}
	secret, err := s.sealer.OpenWithAAD(record.SecretCipher, eventTriggerSecretAAD(record.Config.OwnerID, id, record.Config.SecretVersion))
	if err != nil {
		return domain.NewError(domain.CodeInvalidState, "event trigger secret integrity check failed")
	}
	defer clear(secret)
	input.Secret = secret
	return VerifyEventTriggerWebhook(input)
}

// AuthorizeTaskWaitEvent implements the trusted-source authorization port.
func (s *EventTriggerService) AuthorizeTaskWaitEvent(ctx context.Context, request TaskWaitEventIngressRequest) (int64, error) {
	if request.SourceKind != task.TaskWaitEventSourceWebhook || !eventtrigger.ValidID(request.SourceID) ||
		!domain.ValidUserID(request.OwnerID) || !domain.ValidTaskID(request.TaskID) || request.TaskRevision < 0 ||
		request.WaitSequence < 1 || request.SourceAuthorizationVersion < 1 || request.EventType == "" ||
		strings.TrimSpace(request.EventType) != request.EventType {
		return 0, domain.NewError(domain.CodeForbidden, "webhook source is not authorized for this Task wait")
	}
	taskAuthorizationVersion, err := s.store.AuthorizeEventTriggerWait(ctx, request)
	if err != nil {
		return 0, err
	}
	if taskAuthorizationVersion < 1 {
		return 0, domain.NewError(domain.CodeForbidden, "webhook source is not authorized for this Task wait")
	}
	return taskAuthorizationVersion, nil
}

func validateEventTriggerPrincipal(principal identity.Principal) error {
	if principal.Kind != identity.KindSession || !domain.ValidUserID(principal.UserID) || !domain.ValidTokenID(principal.TokenID) ||
		(principal.Role != identity.RoleUser && !principal.Role.IsAdmin()) || principal.HostScope != "" ||
		principal.ReplicaWorkspaceID != "" || len(principal.HostIDs) != 0 || len(principal.WorkspaceIDs) != 0 || len(principal.Scopes) != 0 {
		return domain.NewError(domain.CodeForbidden, "portal session required")
	}
	return nil
}

func eventTriggerSecretAAD(ownerID, id string, version int64) []byte {
	return []byte("morde:event-trigger-webhook-secret:v1\x00" + ownerID + "\x00" + id + "\x00" + fmt.Sprint(version))
}

func eventTriggerView(value eventtrigger.Trigger) EventTriggerView {
	return EventTriggerView{
		ID: string(value.ID), Name: value.Name, TargetConversationID: value.TargetConversationID,
		Protocol:   value.Protocol,
		EventTypes: append([]string{}, value.EventTypes...), Action: value.Action, ActionEventType: value.ActionEventType,
		Instruction: value.Instruction, AllowedTools: append([]string{}, value.AllowedTools...),
		ResourceIDs: append([]string{}, value.ResourceIDs...), Enabled: value.Enabled, Revision: value.Revision,
		SecretVersion: value.SecretVersion, HasSecret: value.HasSecret, ExpiresAt: cloneTriggerTime(value.ExpiresAt),
		CreatedAt: value.CreatedAt, UpdatedAt: value.UpdatedAt,
	}
}

func cloneTriggerTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	copy := value.UTC()
	return &copy
}
