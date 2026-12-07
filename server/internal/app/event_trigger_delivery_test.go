package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"
)

func TestEventTriggerDeliveryAcceptEncryptsAndReplaysStableReceipt(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 8, 9, 10, 0, time.UTC)
	body := []byte(`{"type":"build.completed","job":42}`)
	store, sealer, service, secret := newFakeEventTriggerDeliveryService(t, now)
	command := signedDeliveryCommand(t, secret, now, "delivery-1", "build.completed", body)

	first, err := service.Accept(ctx, string(store.trigger.Config.ID), command)
	if err != nil {
		t.Fatal(err)
	}
	if first.Duplicate || first.Status != eventtrigger.DeliveryPending || first.ReceiptID == "" || !first.ReceivedAt.Equal(now) {
		t.Fatalf("first receipt = %#v", first)
	}
	record := store.records["delivery-1"]
	if bytes.Contains(record.PayloadCipher, body) || len(record.PayloadCipher) < 28 {
		t.Fatal("delivery payload was not encrypted before persistence")
	}
	opened, err := sealer.OpenWithAAD(record.PayloadCipher, eventTriggerDeliveryPayloadAAD(
		record.Delivery.OwnerID, string(record.Delivery.TriggerID), record.Delivery.ReceiptID,
		record.Delivery.TriggerRevision, record.Delivery.SecretVersion,
	))
	if err != nil || !bytes.Equal(opened, body) {
		t.Fatalf("persisted delivery payload decryption: err=%v", err)
	}

	replayed, err := service.Accept(ctx, string(store.trigger.Config.ID), command)
	if err != nil || !replayed.Duplicate || replayed.ReceiptID != first.ReceiptID || replayed.Status != first.Status {
		t.Fatalf("delivery replay = %#v, %v; want original receipt %q", replayed, err, first.ReceiptID)
	}
	if store.accepts != 2 {
		t.Fatalf("store acceptance calls = %d, want 2 (including idempotent replay)", store.accepts)
	}

	changedBody := []byte(`{"type":"build.completed","job":43}`)
	changed := signedDeliveryCommand(t, secret, now, "delivery-1", "build.completed", changedBody)
	if _, err := service.Accept(ctx, string(store.trigger.Config.ID), changed); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("same delivery ID with a changed body = %v, want conflict", err)
	}
}

func TestEventTriggerDeliveryFilteredEventAndInvalidSignature(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 8, 9, 10, 0, time.UTC)
	store, _, service, secret := newFakeEventTriggerDeliveryService(t, now)
	body := []byte(`{"action":"opened"}`)
	filtered := signedDeliveryCommand(t, secret, now, "delivery-filtered", "pull_request.opened", body)
	receipt, err := service.Accept(ctx, string(store.trigger.Config.ID), filtered)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Status != eventtrigger.DeliveryIgnored || len(store.records["delivery-filtered"].PayloadCipher) != 0 {
		t.Fatalf("filtered delivery retained payload or was enqueued: receipt=%#v cipher_bytes=%d", receipt, len(store.records["delivery-filtered"].PayloadCipher))
	}

	invalid := signedDeliveryCommand(t, secret, now, "delivery-bad-signature", "build.completed", body)
	invalid.Signature = "sha256=" + hex.EncodeToString(bytes.Repeat([]byte{0}, 32))
	acceptedBefore := store.accepts
	if _, err := service.Accept(ctx, string(store.trigger.Config.ID), invalid); err == nil {
		t.Fatal("invalid webhook signature was accepted")
	}
	if store.accepts != acceptedBefore {
		t.Fatal("invalid signature reached the receipt store")
	}
}

func TestEventTriggerDeliveryGitHubUsesDisplayedSecretAndStoresProtocol(t *testing.T) {
	now := time.Date(2026, 12, 7, 8, 9, 10, 0, time.UTC)
	store, _, service, rawSecret := newFakeEventTriggerDeliveryService(t, now)
	store.trigger.Config.Protocol = eventtrigger.EventTriggerProtocolGitHub
	store.trigger.Config.EventTypes = []string{"repository_dispatch"}
	body := []byte(`{"action":"wake-task","client_payload":{"task_id":"q1234567","task_revision":4,"wait_sequence":2}}`)
	deliveryID := "72d3162e-cc78-11e3-81ab-4c9367dc0958"
	textSecret := base64.RawURLEncoding.EncodeToString(rawSecret)
	signature, err := SignGitHubWebhookPayload([]byte(textSecret), body)
	if err != nil {
		t.Fatal(err)
	}
	command := ReceiveEventTriggerDeliveryCommand{
		Protocol: eventtrigger.WebhookProtocolGitHub, EventType: "repository_dispatch", DeliveryID: deliveryID,
		Signature: signature, Body: body, Now: now,
	}
	receipt, err := service.Accept(context.Background(), string(store.trigger.Config.ID), command)
	if err != nil {
		t.Fatal(err)
	}
	record := store.records[deliveryID]
	expectedDigest := sha256.Sum256(body)
	if receipt.Status != eventtrigger.DeliveryPending || record.Delivery.Protocol != eventtrigger.WebhookProtocolGitHub ||
		!bytes.Equal(record.Delivery.PayloadSHA256, expectedDigest[:]) {
		t.Fatalf("GitHub delivery receipt/record = %#v / %#v", receipt, record.Delivery)
	}

	wrongKeySignature, err := SignGitHubWebhookPayload(rawSecret, body)
	if err != nil {
		t.Fatal(err)
	}
	wrongKey := command
	wrongKey.DeliveryID = "72d3162e-cc78-11e3-81ab-4c9367dc0959"
	wrongKey.Signature = wrongKeySignature
	if _, err := service.Accept(context.Background(), string(store.trigger.Config.ID), wrongKey); !hasSignatureErrorCode(err, EventTriggerWebhookSignatureMismatch) {
		t.Fatalf("raw secret bytes accepted instead of displayed GitHub key: %v", err)
	}
}

func TestEventTriggerDeliveryGitHubFiltersUsingProviderEventHeaderValue(t *testing.T) {
	now := time.Date(2026, 12, 7, 8, 9, 10, 0, time.UTC)
	store, _, service, rawSecret := newFakeEventTriggerDeliveryService(t, now)
	store.trigger.Config.Protocol = eventtrigger.EventTriggerProtocolGitHub
	store.trigger.Config.EventTypes = []string{"repository_dispatch"}
	body := []byte(`{"event_type":"repository_dispatch","action":"opened"}`)
	githubSecret := []byte(base64.RawURLEncoding.EncodeToString(rawSecret))
	signature, err := SignGitHubWebhookPayload(githubSecret, body)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := service.Accept(context.Background(), string(store.trigger.Config.ID), ReceiveEventTriggerDeliveryCommand{
		Protocol: eventtrigger.WebhookProtocolGitHub, EventType: "issues", DeliveryID: "72d3162e-cc78-11e3-81ab-4c9367dc0960",
		Signature: signature, Body: body, Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	stored := store.records["72d3162e-cc78-11e3-81ab-4c9367dc0960"]
	if receipt.Status != eventtrigger.DeliveryIgnored || stored.Delivery.EventType != "issues" || len(stored.PayloadCipher) != 0 {
		t.Fatalf("GitHub header event filter = %#v, stored event=%q ciphertext=%d", receipt, stored.Delivery.EventType, len(stored.PayloadCipher))
	}
}

func TestEventTriggerDeliveryRejectsUnboundOrMismatchedProtocolBeforeReceipt(t *testing.T) {
	now := time.Date(2026, 12, 7, 8, 9, 10, 0, time.UTC)
	store, _, service, secret := newFakeEventTriggerDeliveryService(t, now)
	body := []byte(`{"type":"build.completed"}`)

	genericCommand := signedDeliveryCommand(t, secret, now, "protocol-mismatch-generic", "build.completed", body)
	githubSignature, err := SignGitHubWebhookPayload([]byte(base64.RawURLEncoding.EncodeToString(secret)), body)
	if err != nil {
		t.Fatal(err)
	}
	githubCommand := ReceiveEventTriggerDeliveryCommand{
		Protocol: eventtrigger.WebhookProtocolGitHub, EventType: "repository_dispatch", DeliveryID: "protocol-mismatch-github",
		Signature: githubSignature, Body: body, Now: now,
	}

	for _, test := range []struct {
		name    string
		command ReceiveEventTriggerDeliveryCommand
	}{
		{name: "github signed request to generic trigger", command: githubCommand},
		{name: "generic signed request to github trigger", command: genericCommand},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.command.Protocol == eventtrigger.WebhookProtocolGitHub {
				store.trigger.Config.Protocol = eventtrigger.EventTriggerProtocolGeneric
			} else {
				store.trigger.Config.Protocol = eventtrigger.EventTriggerProtocolGitHub
				store.trigger.Config.EventTypes = []string{"repository_dispatch"}
			}
			acceptedBefore := store.accepts
			if _, err := service.Accept(context.Background(), string(store.trigger.Config.ID), test.command); domain.CodeOf(err) != domain.CodeUnauthenticated {
				t.Fatalf("mismatched protocol error = %v, want unauthenticated", err)
			}
			if store.accepts != acceptedBefore {
				t.Fatal("mismatched protocol reached the receipt store")
			}
		})
	}

	missingProtocol := genericCommand
	missingProtocol.Protocol = ""
	acceptedBefore := store.accepts
	if _, err := service.Accept(context.Background(), string(store.trigger.Config.ID), missingProtocol); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("missing request protocol = %v, want invalid argument", err)
	}
	if store.accepts != acceptedBefore {
		t.Fatal("missing request protocol reached the receipt store")
	}
}

func TestEventTriggerDeliveryPolicyAndPayloadOpen(t *testing.T) {
	policy := DefaultEventTriggerDeliveryPolicy()
	if err := policy.Validate(); err != nil {
		t.Fatalf("default policy rejected: %v", err)
	}
	policy.PayloadRetention--
	if err := policy.Validate(); err == nil {
		t.Fatal("non-24-hour payload retention accepted")
	}

	now := time.Date(2026, 12, 7, 8, 9, 10, 0, time.UTC)
	store, _, service, secret := newFakeEventTriggerDeliveryService(t, now)
	body := []byte("claimable payload")
	receipt, err := service.Accept(context.Background(), string(store.trigger.Config.ID),
		signedDeliveryCommand(t, secret, now, "delivery-open", "build.completed", body))
	if err != nil {
		t.Fatal(err)
	}
	record := store.records["delivery-open"]
	leaseUntil, payloadExpiry := now.Add(time.Minute), now.Add(24*time.Hour)
	record.Delivery.Status = eventtrigger.DeliveryProcessing
	record.Delivery.Attempts = 1
	record.Delivery.LeaseOwner = "worker-a"
	record.Delivery.LeaseVersion = 1
	record.Delivery.LeaseUntil = &leaseUntil
	record.Delivery.PayloadExpiresAt = &payloadExpiry
	opened, err := service.OpenPayload(record)
	if err != nil || !bytes.Equal(opened, body) {
		t.Fatalf("OpenPayload() = %q, %v (receipt %s)", opened, err, receipt.ReceiptID)
	}
	if _, err := service.OpenPayload(EventTriggerDeliveryRecord{Delivery: record.Delivery}); err == nil {
		t.Fatal("OpenPayload() accepted a record without ciphertext")
	}
}

func newFakeEventTriggerDeliveryService(t *testing.T, now time.Time) (*fakeEventTriggerDeliveryStore, *Sealer, *EventTriggerDeliveryService, []byte) {
	t.Helper()
	sealer, err := NewSealer(bytes.Repeat([]byte{0x37}, 32))
	if err != nil {
		t.Fatal(err)
	}
	secret := bytes.Repeat([]byte{0x5a}, EventTriggerWebhookMinSecretBytes)
	config := eventtrigger.Trigger{
		ID: "e1234567", OwnerID: "u1234567", Name: "Build events", TargetConversationID: "c1234567",
		Protocol:   eventtrigger.EventTriggerProtocolGeneric,
		EventTypes: []string{"build.completed"}, Action: eventtrigger.ActionCreateTask, Instruction: "Review the build",
		Enabled: true, Revision: 3, SecretVersion: 2, HasSecret: true,
	}
	ciphertext, err := sealer.SealWithAAD(secret, eventTriggerSecretAAD(config.OwnerID, string(config.ID), config.SecretVersion))
	if err != nil {
		t.Fatal(err)
	}
	store := &fakeEventTriggerDeliveryStore{
		trigger: EventTriggerRecord{Config: config, SecretCipher: ciphertext},
		records: make(map[string]EventTriggerDeliveryRecord), now: now,
	}
	service, err := NewEventTriggerDeliveryService(store, sealer, DefaultEventTriggerDeliveryPolicy())
	if err != nil {
		t.Fatal(err)
	}
	service.now = func() time.Time { return now }
	return store, sealer, service, secret
}

func signedDeliveryCommand(t *testing.T, secret []byte, now time.Time, deliveryID, eventType string, body []byte) ReceiveEventTriggerDeliveryCommand {
	t.Helper()
	timestamp := strconv.FormatInt(now.Unix(), 10)
	signature, err := SignEventTriggerWebhook(EventTriggerWebhookSigningInput{
		Secret: secret, Timestamp: timestamp, DeliveryID: deliveryID, Body: body,
	})
	if err != nil {
		t.Fatal(err)
	}
	return ReceiveEventTriggerDeliveryCommand{
		Protocol: eventtrigger.WebhookProtocolGeneric, EventType: eventType, Timestamp: timestamp, DeliveryID: deliveryID, Signature: signature,
		Body: append([]byte(nil), body...), Now: now,
	}
}

type fakeEventTriggerDeliveryStore struct {
	trigger EventTriggerRecord
	records map[string]EventTriggerDeliveryRecord
	accepts int
	now     time.Time
}

func (store *fakeEventTriggerDeliveryStore) GetEventTriggerForVerification(_ context.Context, triggerID string) (EventTriggerRecord, error) {
	if triggerID != string(store.trigger.Config.ID) {
		return EventTriggerRecord{}, domain.NewError(domain.CodeNotFound, "event trigger not found")
	}
	return store.trigger, nil
}

func (store *fakeEventTriggerDeliveryStore) GetEventTrigger(_ context.Context, ownerID, triggerID string) (EventTriggerRecord, error) {
	if ownerID != store.trigger.Config.OwnerID || triggerID != string(store.trigger.Config.ID) {
		return EventTriggerRecord{}, domain.NewError(domain.CodeNotFound, "event trigger not found")
	}
	return store.trigger, nil
}

func (store *fakeEventTriggerDeliveryStore) ListEventTriggerDeliveries(_ context.Context, ownerID, triggerID string, limit int) ([]eventtrigger.Delivery, error) {
	if ownerID != store.trigger.Config.OwnerID || triggerID != string(store.trigger.Config.ID) {
		return nil, domain.NewError(domain.CodeNotFound, "event trigger not found")
	}
	deliveries := make([]eventtrigger.Delivery, 0, len(store.records))
	for _, record := range store.records {
		deliveries = append(deliveries, record.Delivery)
	}
	if len(deliveries) > limit {
		deliveries = deliveries[:limit]
	}
	return deliveries, nil
}

func (store *fakeEventTriggerDeliveryStore) AcceptEventTriggerDelivery(_ context.Context, params AcceptEventTriggerDeliveryParams) (EventTriggerDeliveryRecord, bool, error) {
	store.accepts++
	delivery := params.Record.Delivery
	if existing, ok := store.records[delivery.ExternalDeliveryID]; ok {
		if !bytes.Equal(existing.Delivery.PayloadSHA256, delivery.PayloadSHA256) {
			return EventTriggerDeliveryRecord{}, false, domain.NewError(domain.CodeConflict, "delivery body changed")
		}
		return existing, false, nil
	}
	delivery.ReceivedAt = store.now
	delivery.CreatedAt = store.now
	delivery.UpdatedAt = store.now
	if delivery.Status == eventtrigger.DeliveryPending {
		expires := store.now.Add(params.Policy.PayloadRetention)
		delivery.PayloadExpiresAt = &expires
	}
	stored := EventTriggerDeliveryRecord{Delivery: delivery, PayloadCipher: append([]byte(nil), params.Record.PayloadCipher...)}
	store.records[delivery.ExternalDeliveryID] = stored
	return stored, true, nil
}

func (*fakeEventTriggerDeliveryStore) ClaimEventTriggerDeliveries(context.Context, EventTriggerDeliveryClaimParams) ([]EventTriggerDeliveryRecord, error) {
	return nil, nil
}

func (*fakeEventTriggerDeliveryStore) CompleteEventTriggerDelivery(_ context.Context, completion EventTriggerDeliveryCompletion, _ EventTriggerDeliveryPolicy) (eventtrigger.Delivery, error) {
	return eventtrigger.Delivery{ReceiptID: completion.ReceiptID}, nil
}

func (*fakeEventTriggerDeliveryStore) PurgeExpiredEventTriggerDeliveryPayloads(context.Context, int) (int64, error) {
	return 0, nil
}

func (*fakeEventTriggerDeliveryStore) PurgeExpiredEventTriggerDeliveryIdentities(context.Context, int) (int64, error) {
	return 0, nil
}
