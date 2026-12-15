package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"strconv"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

func TestEventTriggerCreateStoresOnlyCipherAndNeverReplaysSecret(t *testing.T) {
	ctx := context.Background()
	store := newFakeEventTriggerStore()
	service, sealer := newTestEventTriggerService(t, store)
	created, err := service.Create(ctx, eventTriggerPrincipal(), validCreateEventTriggerCommand())
	if err != nil {
		t.Fatal(err)
	}
	if created.Secret == "" || created.Trigger.ID == "" || created.Trigger.Enabled || !created.Trigger.HasSecret || created.Trigger.Revision != 1 {
		t.Fatalf("Create() = %#v", created)
	}
	secret, err := base64.RawURLEncoding.DecodeString(created.Secret)
	if err != nil || len(secret) != eventTriggerSecretBytes {
		t.Fatalf("created secret invalid: length=%d err=%v", len(secret), err)
	}
	record := store.records[created.Trigger.ID]
	if bytes.Contains(record.SecretCipher, []byte(created.Secret)) || bytes.Contains(record.SecretCipher, secret) {
		t.Fatal("plaintext event trigger secret was stored")
	}
	opened, err := sealer.OpenWithAAD(record.SecretCipher, eventTriggerSecretAAD(record.Config.OwnerID, created.Trigger.ID, record.Config.SecretVersion))
	if err != nil || !bytes.Equal(opened, secret) {
		t.Fatalf("stored event trigger secret could not be verified: err=%v", err)
	}
	view, err := service.Get(ctx, eventTriggerPrincipal(), created.Trigger.ID)
	if err != nil || view.ID != created.Trigger.ID || view.HasSecret != true {
		t.Fatalf("Get() = %#v, %v", view, err)
	}
	if _, err := service.Create(ctx, eventTriggerPrincipal(), validCreateEventTriggerCommand()); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("duplicate create did not require secret rotation: %v", err)
	}
}

func TestEventTriggerCreateRequiresAnExplicitProtocol(t *testing.T) {
	command := validCreateEventTriggerCommand()
	command.Protocol = ""
	store := newFakeEventTriggerStore()
	service, _ := newTestEventTriggerService(t, store)
	if _, err := service.Create(context.Background(), eventTriggerPrincipal(), command); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("create without protocol = %v, want invalid argument", err)
	}
}

func TestEventTriggerGitHubRequiresRepositoryDispatchOnly(t *testing.T) {
	store := newFakeEventTriggerStore()
	service, _ := newTestEventTriggerService(t, store)
	command := validCreateEventTriggerCommand()
	command.Protocol = eventtrigger.EventTriggerProtocolGitHub
	command.EventTypes = []string{"push"}
	if _, err := service.Create(context.Background(), eventTriggerPrincipal(), command); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("GitHub create with unsupported event = %v, want invalid argument", err)
	}
	if len(store.records) != 0 {
		t.Fatal("invalid GitHub event config was persisted")
	}

	command.EventTypes = []string{"repository_dispatch"}
	created, err := service.Create(context.Background(), eventTriggerPrincipal(), command)
	if err != nil || created.Trigger.Protocol != eventtrigger.EventTriggerProtocolGitHub {
		t.Fatalf("valid GitHub trigger create = %#v, %v", created, err)
	}
	update := validUpdateEventTriggerCommand(created.Trigger.Revision, eventtrigger.EventTriggerProtocolGitHub)
	update.EventTypes = []string{"push", "repository_dispatch"}
	if _, err := service.Update(context.Background(), eventTriggerPrincipal(), created.Trigger.ID, update); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("GitHub update with multiple events = %v, want invalid argument", err)
	}
}

func TestEventTriggerProtocolIsImmutableAfterSecretIssuance(t *testing.T) {
	store := newFakeEventTriggerStore()
	service, _ := newTestEventTriggerService(t, store)
	created, err := service.Create(context.Background(), eventTriggerPrincipal(), validCreateEventTriggerCommand())
	if err != nil {
		t.Fatal(err)
	}
	command := validUpdateEventTriggerCommand(created.Trigger.Revision, eventtrigger.EventTriggerProtocolGitHub)
	command.EventTypes = []string{"repository_dispatch"}
	if _, err := service.Update(context.Background(), eventTriggerPrincipal(), created.Trigger.ID, command); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("protocol change after issuing a secret = %v, want invalid argument", err)
	}
	command.Protocol = eventtrigger.EventTriggerProtocolGeneric
	updated, err := service.Update(context.Background(), eventTriggerPrincipal(), created.Trigger.ID, command)
	if err != nil || updated.Protocol != eventtrigger.EventTriggerProtocolGeneric {
		t.Fatalf("same protocol update = %#v, %v", updated, err)
	}
}

func TestLegacyEventTriggerMustBindProtocolAndRotateBeforeEnable(t *testing.T) {
	store := newFakeEventTriggerStore()
	service, _ := newTestEventTriggerService(t, store)
	created, err := service.Create(context.Background(), eventTriggerPrincipal(), validCreateEventTriggerCommand())
	if err != nil {
		t.Fatal(err)
	}
	legacy := store.records[created.Trigger.ID]
	legacy.Config.Protocol = eventtrigger.EventTriggerProtocolUnconfigured
	legacy.Config.Enabled = false
	legacy.Config.HasSecret = false
	legacy.Config.SecretVersion = 0
	legacy.Config.Revision = 4
	legacy.SecretCipher = nil
	store.records[created.Trigger.ID] = legacy

	view, err := service.Get(context.Background(), eventTriggerPrincipal(), created.Trigger.ID)
	if err != nil || view.Protocol != eventtrigger.EventTriggerProtocolUnconfigured || view.HasSecret {
		t.Fatalf("migrated trigger view = %#v, %v", view, err)
	}
	if _, err := service.SetEnabled(context.Background(), eventTriggerPrincipal(), created.Trigger.ID, true, EventTriggerRevisionCommand{ExpectedRevision: 4}); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("unconfigured legacy trigger enabled = %v", err)
	}
	if _, err := service.RotateSecret(context.Background(), eventTriggerPrincipal(), created.Trigger.ID, EventTriggerRevisionCommand{ExpectedRevision: 4}); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("legacy trigger rotated before binding = %v", err)
	}
	update := validUpdateEventTriggerCommand(4, eventtrigger.EventTriggerProtocolGitHub)
	update.EventTypes = []string{"repository_dispatch"}
	updated, err := service.Update(context.Background(), eventTriggerPrincipal(), created.Trigger.ID, update)
	if err != nil || updated.Protocol != eventtrigger.EventTriggerProtocolGitHub || updated.HasSecret || updated.Enabled || updated.Revision != 5 {
		t.Fatalf("legacy trigger protocol binding = %#v, %v", updated, err)
	}
	rotated, err := service.RotateSecret(context.Background(), eventTriggerPrincipal(), created.Trigger.ID, EventTriggerRevisionCommand{ExpectedRevision: 5})
	if err != nil || rotated.Secret == "" || rotated.Trigger.Protocol != eventtrigger.EventTriggerProtocolGitHub ||
		rotated.Trigger.SecretVersion != 1 || rotated.Trigger.Revision != 6 || rotated.Trigger.Enabled {
		t.Fatalf("legacy trigger secret rotation = %#v, %v", rotated, err)
	}
	enabled, err := service.SetEnabled(context.Background(), eventTriggerPrincipal(), created.Trigger.ID, true, EventTriggerRevisionCommand{ExpectedRevision: 6})
	if err != nil || !enabled.Enabled || enabled.Revision != 7 {
		t.Fatalf("bound legacy trigger enable = %#v, %v", enabled, err)
	}
}

func TestEventTriggerEnableVerifyRotateAndRevoke(t *testing.T) {
	ctx := context.Background()
	store := newFakeEventTriggerStore()
	service, _ := newTestEventTriggerService(t, store)
	now := time.Date(2026, 12, 7, 8, 9, 10, 0, time.UTC)
	service.now = func() time.Time { return now }
	created, err := service.Create(ctx, eventTriggerPrincipal(), validCreateEventTriggerCommand())
	if err != nil {
		t.Fatal(err)
	}
	input := eventTriggerSignatureInput(t, created.Secret, now, []byte(`{"type":"build.completed"}`))
	if err := service.VerifyWebhook(ctx, created.Trigger.ID, input); domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("disabled trigger verification = %v", err)
	}
	enabled, err := service.SetEnabled(ctx, eventTriggerPrincipal(), created.Trigger.ID, true, EventTriggerRevisionCommand{ExpectedRevision: 1})
	if err != nil || !enabled.Enabled || enabled.Revision != 2 {
		t.Fatalf("SetEnabled() = %#v, %v", enabled, err)
	}
	if err := service.VerifyWebhook(ctx, created.Trigger.ID, input); err != nil {
		t.Fatalf("VerifyWebhook() rejected a valid signature: %v", err)
	}
	input.Signature = "sha256=" + string(bytes.Repeat([]byte{'0'}, 64))
	if err := service.VerifyWebhook(ctx, created.Trigger.ID, input); err == nil {
		t.Fatal("VerifyWebhook() accepted a changed signature")
	}
	rotated, err := service.RotateSecret(ctx, eventTriggerPrincipal(), created.Trigger.ID, EventTriggerRevisionCommand{ExpectedRevision: 2})
	if err != nil || rotated.Secret == created.Secret || rotated.Trigger.Revision != 3 || rotated.Trigger.SecretVersion != 2 || !rotated.Trigger.Enabled {
		t.Fatalf("RotateSecret() = %#v, %v", rotated, err)
	}
	if err := service.VerifyWebhook(ctx, created.Trigger.ID, eventTriggerSignatureInput(t, created.Secret, now, []byte(`{"type":"build.completed"}`))); err == nil {
		t.Fatal("old secret remained active after rotation")
	}
	newInput := eventTriggerSignatureInput(t, rotated.Secret, now, []byte(`{"type":"build.completed"}`))
	if err := service.VerifyWebhook(ctx, created.Trigger.ID, newInput); err != nil {
		t.Fatalf("VerifyWebhook() rejected the rotated secret: %v", err)
	}
	if _, err := service.SetEnabled(ctx, eventTriggerPrincipal(), created.Trigger.ID, false, EventTriggerRevisionCommand{ExpectedRevision: 3}); err != nil {
		t.Fatal(err)
	}
	if err := service.VerifyWebhook(ctx, created.Trigger.ID, newInput); domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("disabled trigger still verified: %v", err)
	}
	if err := service.Delete(ctx, eventTriggerPrincipal(), created.Trigger.ID, EventTriggerRevisionCommand{ExpectedRevision: 4}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Get(ctx, eventTriggerPrincipal(), created.Trigger.ID); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("deleted trigger remains visible: %v", err)
	}
}

func TestEventTriggerWaitAuthorizationRequiresExactWebhookConfiguration(t *testing.T) {
	ctx := context.Background()
	store := newFakeEventTriggerStore()
	service, _ := newTestEventTriggerService(t, store)
	created, err := service.Create(ctx, eventTriggerPrincipal(), validCreateEventTriggerCommand())
	if err != nil {
		t.Fatal(err)
	}
	trigger := store.records[created.Trigger.ID]
	trigger.Config.Action = eventtrigger.ActionWakeWait
	trigger.Config.ActionEventType = "external_event"
	trigger.Config.Enabled = true
	trigger.Config.Revision = 4
	store.records[created.Trigger.ID] = trigger
	request := TaskWaitEventIngressRequest{
		TaskID: "q1234567", OwnerID: "u1234567", TaskRevision: 2, WaitSequence: 1, EventID: "o1234567",
		EventType: "external_event", SourceKind: task.TaskWaitEventSourceWebhook, SourceID: created.Trigger.ID,
		SourceAuthorizationVersion: 4,
	}
	if version, err := service.AuthorizeTaskWaitEvent(ctx, request); err != nil || version != 5 {
		t.Fatalf("AuthorizeTaskWaitEvent() = %d, %v", version, err)
	}
	request.SourceAuthorizationVersion++
	if _, err := service.AuthorizeTaskWaitEvent(ctx, request); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("stale source version was authorized: %v", err)
	}
	request.SourceAuthorizationVersion = 4
	request.SourceKind = task.TaskWaitEventSourceMonitor
	if _, err := service.AuthorizeTaskWaitEvent(ctx, request); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("non-webhook source was authorized: %v", err)
	}
}

func TestEventTriggerEnableRejectsExpiredAndNonPortalPrincipals(t *testing.T) {
	ctx := context.Background()
	store := newFakeEventTriggerStore()
	service, _ := newTestEventTriggerService(t, store)
	now := time.Date(2026, 12, 7, 8, 9, 10, 0, time.UTC)
	service.now = func() time.Time { return now }
	command := validCreateEventTriggerCommand()
	command.ExpiresAt = eventTriggerPtrTime(now.Add(-time.Second))
	created, err := service.Create(ctx, eventTriggerPrincipal(), command)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetEnabled(ctx, eventTriggerPrincipal(), created.Trigger.ID, true, EventTriggerRevisionCommand{ExpectedRevision: 1}); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("expired trigger was enabled: %v", err)
	}
	if _, err := service.List(ctx, identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindAPIKey}); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("non-portal principal was allowed: %v", err)
	}
}

func TestNewEventTriggerServiceRequiresStoreAndSealer(t *testing.T) {
	sealer, _ := NewSealer(bytes.Repeat([]byte{0x7a}, 32))
	if _, err := NewEventTriggerService(nil, sealer); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("nil store constructor error = %v", err)
	}
	if _, err := NewEventTriggerService(newFakeEventTriggerStore(), nil); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("nil sealer constructor error = %v", err)
	}
}

func eventTriggerSignatureInput(t *testing.T, encodedSecret string, now time.Time, body []byte) EventTriggerWebhookVerificationInput {
	t.Helper()
	secret, err := base64.RawURLEncoding.DecodeString(encodedSecret)
	if err != nil {
		t.Fatal(err)
	}
	timestamp := fmtUnix(now)
	signature, err := SignEventTriggerWebhook(EventTriggerWebhookSigningInput{Secret: secret, Timestamp: timestamp, DeliveryID: "delivery-123", Body: body})
	if err != nil {
		t.Fatal(err)
	}
	return EventTriggerWebhookVerificationInput{
		EventTriggerWebhookSigningInput: EventTriggerWebhookSigningInput{Timestamp: timestamp, DeliveryID: "delivery-123", Body: body},
		Signature:                       signature, Now: now,
	}
}

func fmtUnix(value time.Time) string { return strconv.FormatInt(value.Unix(), 10) }

func validCreateEventTriggerCommand() CreateEventTriggerCommand {
	return CreateEventTriggerCommand{
		IdempotencyKey: "o1234567", Name: "Build signal", TargetConversationID: "c1234567",
		Protocol:   eventtrigger.EventTriggerProtocolGeneric,
		EventTypes: []string{"build.completed"}, Action: eventtrigger.ActionCreateTask,
		Instruction: "Review this build result", AllowedTools: []string{"morde_web_search"},
		ResourceIDs: []string{"workspace:project-a"},
	}
}

func validUpdateEventTriggerCommand(revision int64, protocol eventtrigger.EventTriggerProtocol) UpdateEventTriggerCommand {
	return UpdateEventTriggerCommand{
		ExpectedRevision: revision, Name: "Build signal", TargetConversationID: "c1234567", Protocol: protocol,
		EventTypes: []string{"build.completed"}, Action: eventtrigger.ActionCreateTask,
		Instruction: "Review this build result", AllowedTools: []string{"morde_web_search"},
		ResourceIDs: []string{"workspace:project-a"},
	}
}

func eventTriggerPrincipal() identity.Principal {
	return identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession, TokenID: "t1234567"}
}

func newTestEventTriggerService(t *testing.T, store *fakeEventTriggerStore) (*EventTriggerService, *Sealer) {
	t.Helper()
	sealer, err := NewSealer(bytes.Repeat([]byte{0x29}, 32))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewEventTriggerService(store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	return service, sealer
}

func eventTriggerPtrTime(value time.Time) *time.Time { return &value }

type fakeEventTriggerStore struct {
	EventTriggerStore
	records         map[string]EventTriggerRecord
	idempotency     map[string]string
	taskAuthVersion int64
}

func newFakeEventTriggerStore() *fakeEventTriggerStore {
	return &fakeEventTriggerStore{records: map[string]EventTriggerRecord{}, idempotency: map[string]string{}, taskAuthVersion: 5}
}

func (s *fakeEventTriggerStore) CreateEventTrigger(_ context.Context, record EventTriggerRecord) (EventTriggerRecord, bool, error) {
	key := record.Config.OwnerID + ":" + record.IdempotencyKey
	if id := s.idempotency[key]; id != "" {
		return cloneEventTriggerRecord(s.records[id]), false, nil
	}
	s.idempotency[key] = string(record.Config.ID)
	s.records[string(record.Config.ID)] = cloneEventTriggerRecord(record)
	return cloneEventTriggerRecord(record), true, nil
}

func (s *fakeEventTriggerStore) ListEventTriggers(_ context.Context, ownerID string) ([]EventTriggerRecord, error) {
	items := make([]EventTriggerRecord, 0)
	for _, record := range s.records {
		if record.Config.OwnerID == ownerID && record.Config.DeletedAt == nil {
			items = append(items, cloneEventTriggerRecord(record))
		}
	}
	return items, nil
}

func (s *fakeEventTriggerStore) GetEventTrigger(_ context.Context, ownerID, id string) (EventTriggerRecord, error) {
	record, ok := s.records[id]
	if !ok || record.Config.OwnerID != ownerID || record.Config.DeletedAt != nil {
		return EventTriggerRecord{}, domain.NewError(domain.CodeNotFound, "event trigger not found")
	}
	record.SecretCipher = nil
	return cloneEventTriggerRecord(record), nil
}

func (s *fakeEventTriggerStore) GetEventTriggerForVerification(_ context.Context, id string) (EventTriggerRecord, error) {
	record, ok := s.records[id]
	if !ok || record.Config.DeletedAt != nil || !record.Config.Enabled ||
		record.Config.ExpiresAt != nil && !record.Config.ExpiresAt.After(time.Now()) {
		return EventTriggerRecord{}, domain.NewError(domain.CodeNotFound, "event trigger not found")
	}
	return cloneEventTriggerRecord(record), nil
}

func (s *fakeEventTriggerStore) UpdateEventTrigger(_ context.Context, ownerID string, config eventtrigger.Trigger, expected int64) (eventtrigger.Trigger, error) {
	record, ok := s.records[string(config.ID)]
	if !ok || record.Config.OwnerID != ownerID || record.Config.Revision != expected || record.Config.DeletedAt != nil {
		return eventtrigger.Trigger{}, domain.NewError(domain.CodeConflict, "event trigger changed")
	}
	record.Config = cloneEventTriggerConfig(config)
	s.records[string(config.ID)] = record
	return cloneEventTriggerConfig(config), nil
}

func (s *fakeEventTriggerStore) SetEventTriggerEnabled(_ context.Context, ownerID, id string, enabled bool, expected int64, authorizationTokenID string) (eventtrigger.Trigger, error) {
	record, ok := s.records[id]
	if !ok || record.Config.OwnerID != ownerID || record.Config.Revision != expected || record.Config.DeletedAt != nil {
		return eventtrigger.Trigger{}, domain.NewError(domain.CodeConflict, "event trigger changed")
	}
	record.Config.Enabled, record.Config.Revision = enabled, expected+1
	record.Config.AuthorizationTokenID = authorizationTokenID
	s.records[id] = record
	return cloneEventTriggerConfig(record.Config), nil
}

func (s *fakeEventTriggerStore) RotateEventTriggerSecret(_ context.Context, ownerID, id string, expected int64, cipher []byte, secretVersion int64, authorizationTokenID string) (eventtrigger.Trigger, error) {
	record, ok := s.records[id]
	if !ok || record.Config.OwnerID != ownerID || record.Config.Revision != expected || record.Config.DeletedAt != nil {
		return eventtrigger.Trigger{}, domain.NewError(domain.CodeConflict, "event trigger changed")
	}
	record.Config.SecretVersion, record.Config.Revision, record.Config.HasSecret = secretVersion, expected+1, true
	record.Config.AuthorizationTokenID = authorizationTokenID
	record.SecretCipher = append([]byte(nil), cipher...)
	s.records[id] = record
	return cloneEventTriggerConfig(record.Config), nil
}

func (s *fakeEventTriggerStore) DeleteEventTrigger(_ context.Context, ownerID, id string, expected int64) error {
	record, ok := s.records[id]
	if !ok || record.Config.OwnerID != ownerID || record.Config.Revision != expected || record.Config.DeletedAt != nil {
		return domain.NewError(domain.CodeConflict, "event trigger changed")
	}
	now := time.Now()
	record.Config.Enabled, record.Config.HasSecret, record.Config.SecretVersion = false, false, 0
	record.Config.Revision, record.Config.DeletedAt, record.SecretCipher = expected+1, &now, nil
	s.records[id] = record
	return nil
}

func (s *fakeEventTriggerStore) AuthorizeEventTriggerWait(_ context.Context, request TaskWaitEventIngressRequest) (int64, error) {
	record, ok := s.records[request.SourceID]
	if !ok || record.Config.OwnerID != request.OwnerID || !record.Config.Enabled ||
		record.Config.Revision != request.SourceAuthorizationVersion || record.Config.Action != eventtrigger.ActionWakeWait ||
		record.Config.ActionEventType != request.EventType {
		return 0, domain.NewError(domain.CodeForbidden, "webhook source is not authorized for this Task wait")
	}
	return s.taskAuthVersion, nil
}

func cloneEventTriggerConfig(value eventtrigger.Trigger) eventtrigger.Trigger {
	value.EventTypes = append([]string{}, value.EventTypes...)
	value.AllowedTools = append([]string{}, value.AllowedTools...)
	value.ResourceIDs = append([]string{}, value.ResourceIDs...)
	value.ExpiresAt = cloneTriggerTime(value.ExpiresAt)
	value.DeletedAt = cloneTriggerTime(value.DeletedAt)
	return value
}

func cloneEventTriggerRecord(value EventTriggerRecord) EventTriggerRecord {
	value.Config = cloneEventTriggerConfig(value.Config)
	value.SecretCipher = append([]byte(nil), value.SecretCipher...)
	return value
}
