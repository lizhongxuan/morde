package postgres

import (
	"bytes"
	"context"
	"encoding/base64"
	"strconv"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

func TestEventTriggerPersistenceSecretVerificationAndWaitAuthorization(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createTestUser(t, store, 2, 10000, 20000)
	other := createTestUser(t, store, 2, 10000, 20000)
	conversationValue := createMainConversationForTest(t, store, owner.ID)
	wrongConversation := createMainConversationForTest(t, store, owner.ID)
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x39}, 32))
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewEventTriggerService(store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{UserID: owner.ID, Role: owner.Role, Kind: identity.KindSession, TokenID: testSessionTokenID(owner.ID)}
	created, err := service.Create(ctx, principal, app.CreateEventTriggerCommand{
		IdempotencyKey: "o1234567", Name: "Build wait", TargetConversationID: conversationValue.ID,
		EventTypes: []string{"build.completed"}, Action: eventtrigger.ActionWakeWait,
		ActionEventType: "external_event", Instruction: "Continue after the build event",
	})
	if err != nil {
		t.Fatal(err)
	}
	secret, err := base64.RawURLEncoding.DecodeString(created.Secret)
	if err != nil || len(secret) != 32 {
		t.Fatalf("created secret decode: length=%d err=%v", len(secret), err)
	}
	var storedCipher []byte
	if err := pool.QueryRow(ctx, `SELECT secret_cipher FROM event_triggers WHERE owner_id=$1 AND id=$2`, owner.ID, created.Trigger.ID).Scan(&storedCipher); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(storedCipher, secret) || len(storedCipher) != 60 {
		t.Fatal("event trigger secret was not stored as AES-GCM ciphertext")
	}
	opened, err := sealer.OpenWithAAD(storedCipher, []byte("morde:event-trigger-webhook-secret:v1\x00"+owner.ID+"\x00"+created.Trigger.ID+"\x001"))
	if err != nil || !bytes.Equal(opened, secret) {
		t.Fatalf("stored secret decryption: %v", err)
	}
	metadata, err := store.GetEventTrigger(ctx, owner.ID, created.Trigger.ID)
	if err != nil || len(metadata.SecretCipher) != 0 || !metadata.Config.HasSecret {
		t.Fatalf("GetEventTrigger() exposed ciphertext or lost secret metadata: %#v, %v", metadata, err)
	}
	if listed, err := service.List(ctx, principal); err != nil || len(listed) != 1 || listed[0].ID != created.Trigger.ID {
		t.Fatalf("List() = %#v, %v", listed, err)
	}
	otherPrincipal := identity.Principal{UserID: other.ID, Role: other.Role, Kind: identity.KindSession, TokenID: testSessionTokenID(other.ID)}
	if listed, err := service.List(ctx, otherPrincipal); err != nil || len(listed) != 0 {
		t.Fatalf("cross-owner List() = %#v, %v", listed, err)
	}
	if _, err := service.Get(ctx, otherPrincipal, created.Trigger.ID); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("cross-owner Get() = %v", err)
	}
	if _, err := service.Create(ctx, principal, app.CreateEventTriggerCommand{
		IdempotencyKey: "o1234567", Name: "Build wait", TargetConversationID: conversationValue.ID,
		EventTypes: []string{"build.completed"}, Action: eventtrigger.ActionWakeWait,
		ActionEventType: "external_event", Instruction: "Continue after the build event",
	}); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("idempotent replay returned the secret again: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_wait_event_sources SET authorization_version=77
WHERE owner_id=$1 AND source_kind='webhook' AND source_id=$2`, owner.ID, created.Trigger.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.SetEnabled(ctx, principal, created.Trigger.ID, true, app.EventTriggerRevisionCommand{ExpectedRevision: 1}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("enable with stale source registry = %v", err)
	}
	var triggerRevision int64
	var triggerEnabled bool
	if err := pool.QueryRow(ctx, `SELECT revision,enabled FROM event_triggers WHERE owner_id=$1 AND id=$2`, owner.ID, created.Trigger.ID).Scan(&triggerRevision, &triggerEnabled); err != nil || triggerRevision != 1 || triggerEnabled {
		t.Fatalf("failed registry update did not roll back trigger config: revision=%d enabled=%t err=%v", triggerRevision, triggerEnabled, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_wait_event_sources SET authorization_version=1 WHERE owner_id=$1 AND source_kind='webhook' AND source_id=$2`, owner.ID, created.Trigger.ID); err != nil {
		t.Fatal(err)
	}
	enabled, err := service.SetEnabled(ctx, principal, created.Trigger.ID, true, app.EventTriggerRevisionCommand{ExpectedRevision: 1})
	if err != nil || !enabled.Enabled || enabled.Revision != 2 {
		t.Fatalf("enable trigger = %#v, %v", enabled, err)
	}
	input := signEventTriggerForTest(t, secret, []byte(`{"type":"build.completed"}`))
	if err := service.VerifyWebhook(ctx, created.Trigger.ID, input); err != nil {
		t.Fatalf("valid webhook signature did not verify from persisted ciphertext: %v", err)
	}
	taskID := mustID(t, domain.NewTaskID)
	if _, err := pool.Exec(ctx, `INSERT INTO tasks
(id,owner_id,conversation_id,host_id,model_id,objective,status,auth_kind,budget_active_seconds,budget_tool_calls,budget_model_tokens)
	VALUES ($1,$2,$3,NULL,'test-model','wait test','queued','session',60,10,1000)`, taskID, owner.ID, conversationValue.ID); err != nil {
		t.Fatal(err)
	}
	request := app.TaskWaitEventIngressRequest{
		TaskID: taskID, OwnerID: owner.ID, TaskRevision: 0, WaitSequence: 1, EventID: "o2234567",
		EventType: "external_event", SourceKind: task.TaskWaitEventSourceWebhook, SourceID: created.Trigger.ID,
		SourceAuthorizationVersion: enabled.Revision,
	}
	if taskAuthVersion, err := service.AuthorizeTaskWaitEvent(ctx, request); err != nil || taskAuthVersion != 1 {
		t.Fatalf("authorized wait = %d, %v", taskAuthVersion, err)
	}
	stale := request
	stale.SourceAuthorizationVersion--
	if _, err := service.AuthorizeTaskWaitEvent(ctx, stale); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("stale trigger version was authorized: %v", err)
	}
	wrongConversationTaskID := mustID(t, domain.NewTaskID)
	if _, err := pool.Exec(ctx, `INSERT INTO tasks
(id,owner_id,conversation_id,host_id,model_id,objective,status,auth_kind,budget_active_seconds,budget_tool_calls,budget_model_tokens)
VALUES ($1,$2,$3,NULL,'test-model','wrong target','queued','session',60,10,1000)`,
		wrongConversationTaskID, owner.ID, wrongConversation.ID); err != nil {
		t.Fatal(err)
	}
	wrongTarget := request
	wrongTarget.TaskID = wrongConversationTaskID
	if _, err := service.AuthorizeTaskWaitEvent(ctx, wrongTarget); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("Task in a different conversation was authorized: %v", err)
	}
	updated, err := service.Update(ctx, principal, created.Trigger.ID, app.UpdateEventTriggerCommand{
		ExpectedRevision: 2, Name: "Build wait updated", TargetConversationID: conversationValue.ID,
		EventTypes: []string{"build.completed"}, Action: eventtrigger.ActionWakeWait,
		ActionEventType: "external_event", Instruction: "Continue after the checked build event",
	})
	if err != nil || updated.Revision != 3 || updated.Name != "Build wait updated" {
		t.Fatalf("Update() = %#v, %v", updated, err)
	}
	request.SourceAuthorizationVersion = updated.Revision
	if version, err := service.AuthorizeTaskWaitEvent(ctx, request); err != nil || version != 1 {
		t.Fatalf("updated trigger did not authorize the same target: task_auth=%d err=%v", version, err)
	}
	rotated, err := service.RotateSecret(ctx, principal, created.Trigger.ID, app.EventTriggerRevisionCommand{ExpectedRevision: 3})
	if err != nil || rotated.Trigger.Revision != 4 || rotated.Trigger.SecretVersion != 2 || !rotated.Trigger.Enabled {
		t.Fatalf("RotateSecret() = %#v, %v", rotated, err)
	}
	if err := service.VerifyWebhook(ctx, created.Trigger.ID, input); err == nil {
		t.Fatal("old secret verified after persisted rotation")
	}
	newSecret, err := base64.RawURLEncoding.DecodeString(rotated.Secret)
	if err != nil {
		t.Fatal(err)
	}
	rotatedInput := signEventTriggerForTest(t, newSecret, []byte(`{"type":"build.completed"}`))
	if err := service.VerifyWebhook(ctx, created.Trigger.ID, rotatedInput); err != nil {
		t.Fatalf("rotated webhook signature did not verify from persisted ciphertext: %v", err)
	}
	request.SourceAuthorizationVersion = rotated.Trigger.Revision
	if _, err := service.AuthorizeTaskWaitEvent(ctx, request); err != nil {
		t.Fatalf("rotated trigger did not authorize: %v", err)
	}
	disabled, err := service.SetEnabled(ctx, principal, created.Trigger.ID, false, app.EventTriggerRevisionCommand{ExpectedRevision: 4})
	if err != nil || disabled.Enabled || disabled.Revision != 5 {
		t.Fatalf("disable trigger = %#v, %v", disabled, err)
	}
	if _, err := service.AuthorizeTaskWaitEvent(ctx, request); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("disabled trigger remained authorized: %v", err)
	}
	if err := service.Delete(ctx, principal, created.Trigger.ID, app.EventTriggerRevisionCommand{ExpectedRevision: 5}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Get(ctx, principal, created.Trigger.ID); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("deleted event trigger remains visible: %v", err)
	}
	var sourceVersion int64
	var sourceEnabled bool
	if err := pool.QueryRow(ctx, `SELECT authorization_version,enabled FROM task_wait_event_sources
	WHERE owner_id=$1 AND source_kind='webhook' AND source_id=$2`, owner.ID, created.Trigger.ID).Scan(&sourceVersion, &sourceEnabled); err != nil || sourceVersion != disabled.Revision+1 || sourceEnabled {
		t.Fatalf("wait authorization source was not atomically disabled: version=%d enabled=%t err=%v", sourceVersion, sourceEnabled, err)
	}
}

func signEventTriggerForTest(t *testing.T, secret, body []byte) app.EventTriggerWebhookVerificationInput {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	timestamp := strconv.FormatInt(now.Unix(), 10)
	signature, err := app.SignEventTriggerWebhook(app.EventTriggerWebhookSigningInput{
		Secret: secret, Timestamp: timestamp, DeliveryID: "integration-delivery-1", Body: body,
	})
	if err != nil {
		t.Fatal(err)
	}
	return app.EventTriggerWebhookVerificationInput{
		EventTriggerWebhookSigningInput: app.EventTriggerWebhookSigningInput{Timestamp: timestamp, DeliveryID: "integration-delivery-1", Body: body},
		Signature:                       signature, Now: now,
	}
}
