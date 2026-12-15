package app

import (
	"context"
	"crypto/sha256"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/identity"
)

func TestSubmitEventTriggerTaskBindsReceiptAndAuthorizationCeiling(t *testing.T) {
	payload := []byte(`{"branch":"release","result":"failed"}`)
	payloadDigest := sha256.Sum256(payload)
	trigger := eventtrigger.Trigger{
		ID: "e1234567", OwnerID: "u1234567", Name: "Build review", TargetConversationID: "c1234567",
		Protocol: eventtrigger.EventTriggerProtocolGeneric, EventTypes: []string{"build.completed"},
		Action: eventtrigger.ActionCreateTask, Instruction: "Review the build result.",
		AllowedTools: []string{"morde_web_search"}, ResourceIDs: []string{"connector:k1234567", "workspace:w1234567"},
		AuthorizationTokenID: "t1234567", Enabled: true, Revision: 2, SecretVersion: 1, HasSecret: true,
	}
	leaseUntil := time.Now().UTC().Add(time.Minute)
	payloadExpiresAt := time.Now().UTC().Add(24 * time.Hour)
	delivery := eventtrigger.Delivery{
		ReceiptID: "o1234567", OwnerID: trigger.OwnerID, TriggerID: trigger.ID, ExternalDeliveryID: "build-19",
		Protocol: eventtrigger.WebhookProtocolGeneric, PayloadSHA256: payloadDigest[:], TriggerRevision: trigger.Revision,
		SecretVersion: trigger.SecretVersion, EventType: "build.completed", Status: eventtrigger.DeliveryProcessing,
		Attempts: 1, LeaseOwner: "worker-a", LeaseVersion: 1, LeaseUntil: &leaseUntil,
		AvailableAt: time.Now().UTC(), PayloadExpiresAt: &payloadExpiresAt,
	}
	store := &taskStoreStub{conversations: map[string]conversation.Conversation{
		trigger.TargetConversationID: {ID: trigger.TargetConversationID, OwnerID: trigger.OwnerID, ModelID: "model-test"},
	}}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.SubmitEventTriggerTask(context.Background(), trigger, delivery, payload); err != nil {
		t.Fatal(err)
	}
	if len(store.submissions) != 1 {
		t.Fatalf("Task submissions = %d, want 1", len(store.submissions))
	}
	submission := store.submissions[0]
	if submission.Source == nil || submission.Source.SourceID != string(trigger.ID) || submission.Source.ReceiptID != delivery.ReceiptID ||
		submission.Source.SourceRevision != trigger.Revision || submission.Source.SecretVersion != trigger.SecretVersion ||
		submission.Source.WorkerID != delivery.LeaseOwner || submission.Source.LeaseVersion != delivery.LeaseVersion ||
		submission.Idempotency.Key != "event_trigger.e1234567.o1234567" {
		t.Fatalf("Task source receipt binding = %#v; idempotency=%#v", submission.Source, submission.Idempotency)
	}
	if submission.Task.Authorization.Kind != string(identity.KindSession) || submission.Task.Authorization.TokenID != trigger.AuthorizationTokenID {
		t.Fatalf("Task authorization = %#v", submission.Task.Authorization)
	}
	if !strings.Contains(submission.Task.Objective, trigger.Instruction) ||
		!strings.Contains(submission.Task.Objective, "<untrusted_event_payload") ||
		!strings.Contains(submission.Task.Objective, `{"branch":"release","result":"failed"}`) {
		t.Fatalf("Task objective lost configured instruction or tagged payload: %s", submission.Task.Objective)
	}
	if len(submission.MCPConnectorIDs) != 1 || submission.MCPConnectorIDs[0] != "k1234567" ||
		len(submission.Source.AllowedTools) != 1 || submission.Source.AllowedTools[0] != "morde_web_search" ||
		len(submission.Source.ResourceIDs) != 2 {
		t.Fatalf("Task tool/resource ceiling = %#v, connectors=%#v", submission.Source, submission.MCPConnectorIDs)
	}
}

func TestSubmitEventTriggerTaskRejectsUnboundPayloadAndSession(t *testing.T) {
	payload := []byte(`{"result":"failed"}`)
	payloadDigest := sha256.Sum256(payload)
	trigger := eventtrigger.Trigger{
		ID: "e1234567", OwnerID: "u1234567", Name: "Build review", TargetConversationID: "c1234567",
		Protocol: eventtrigger.EventTriggerProtocolGeneric, EventTypes: []string{"build.completed"},
		Action: eventtrigger.ActionCreateTask, Instruction: "Review the build result.", AuthorizationTokenID: "t1234567",
		Enabled: true, Revision: 2, SecretVersion: 1, HasSecret: true,
	}
	leaseUntil := time.Now().UTC().Add(time.Minute)
	payloadExpiresAt := time.Now().UTC().Add(24 * time.Hour)
	delivery := eventtrigger.Delivery{
		ReceiptID: "o1234567", OwnerID: trigger.OwnerID, TriggerID: trigger.ID, ExternalDeliveryID: "build-19",
		Protocol: eventtrigger.WebhookProtocolGeneric, PayloadSHA256: payloadDigest[:], TriggerRevision: trigger.Revision,
		SecretVersion: trigger.SecretVersion, EventType: "build.completed", Status: eventtrigger.DeliveryProcessing,
		Attempts: 1, LeaseOwner: "worker-a", LeaseVersion: 1, LeaseUntil: &leaseUntil,
		AvailableAt: time.Now().UTC(), PayloadExpiresAt: &payloadExpiresAt,
	}
	store := &taskStoreStub{conversations: map[string]conversation.Conversation{
		trigger.TargetConversationID: {ID: trigger.TargetConversationID, OwnerID: trigger.OwnerID, ModelID: "model-test"},
	}}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.SubmitEventTriggerTask(context.Background(), trigger, delivery, append(payload, ' ')); err == nil || len(store.submissions) != 0 {
		t.Fatalf("payload mismatch error = %v, submissions=%d", err, len(store.submissions))
	}

	trigger.AuthorizationTokenID = ""
	if _, err := service.SubmitEventTriggerTask(context.Background(), trigger, delivery, payload); err == nil || len(store.submissions) != 0 {
		t.Fatalf("missing persisted session error = %v, submissions=%d", err, len(store.submissions))
	}
}
