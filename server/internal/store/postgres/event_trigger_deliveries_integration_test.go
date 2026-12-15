package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/identity"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestEventTriggerDeliveryPersistenceConcurrencyAndLeaseCAS(t *testing.T) {
	requireLocalEventTriggerTestDatabase(t)
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createTestUser(t, store, 4, 20_000, 40_000)
	conversationValue := createMainConversationForTest(t, store, owner.ID)
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x64}, 32))
	if err != nil {
		t.Fatal(err)
	}
	triggerService, err := app.NewEventTriggerService(store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{
		UserID: owner.ID, Role: owner.Role, Kind: identity.KindSession, TokenID: testSessionTokenID(owner.ID),
	}
	created, err := triggerService.Create(ctx, principal, app.CreateEventTriggerCommand{
		IdempotencyKey: "o3234567", Name: "Delivery integration", TargetConversationID: conversationValue.ID,
		Protocol:   eventtrigger.EventTriggerProtocolGeneric,
		EventTypes: []string{"build.completed"}, Action: eventtrigger.ActionCreateTask,
		Instruction: "Review the build event",
	})
	if err != nil {
		t.Fatal(err)
	}
	enabled, err := triggerService.SetEnabled(ctx, principal, created.Trigger.ID, true, app.EventTriggerRevisionCommand{ExpectedRevision: 1})
	if err != nil || !enabled.Enabled || enabled.Revision != 2 {
		t.Fatalf("enable event trigger = %#v, %v", enabled, err)
	}
	secret, err := base64.RawURLEncoding.DecodeString(created.Secret)
	if err != nil {
		t.Fatal(err)
	}
	deliveryService, err := app.NewEventTriggerDeliveryService(store, sealer, app.DefaultEventTriggerDeliveryPolicy())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	body := []byte(`{"event":"build.completed","build":19}`)
	command := signEventDeliveryForTest(t, secret, now, "stable-build-19", "build.completed", body)

	const senders = 8
	var wg sync.WaitGroup
	receipts := make([]app.EventTriggerDeliveryReceipt, senders)
	errs := make([]error, senders)
	for index := 0; index < senders; index++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			receipts[index], errs[index] = deliveryService.Accept(ctx, created.Trigger.ID, command)
		}(index)
	}
	wg.Wait()
	insertedCount := 0
	for index := range receipts {
		if errs[index] != nil {
			t.Fatalf("concurrent receipt %d: %v", index, errs[index])
		}
		if !receipts[index].Duplicate {
			insertedCount++
		}
		if receipts[index].ReceiptID != receipts[0].ReceiptID {
			t.Fatalf("concurrent replay changed receipt ID: %q vs %q", receipts[index].ReceiptID, receipts[0].ReceiptID)
		}
	}
	if insertedCount != 1 {
		t.Fatalf("concurrent first accepts = %d, want exactly one", insertedCount)
	}
	var identityCount, outboxCount int
	var storedHash, payloadCipher []byte
	var receivedAt, retainUntil, payloadExpiry time.Time
	var status string
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM event_trigger_delivery_identities
WHERE trigger_id=$1 AND external_delivery_id=$2`, created.Trigger.ID, command.DeliveryID).Scan(&identityCount); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT payload_sha256,received_at,retain_until FROM event_trigger_delivery_identities
WHERE trigger_id=$1 AND external_delivery_id=$2`, created.Trigger.ID, command.DeliveryID).Scan(&storedHash, &receivedAt, &retainUntil); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM event_trigger_delivery_outbox WHERE receipt_id=$1`, receipts[0].ReceiptID).Scan(&outboxCount); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT payload_ciphertext,payload_expires_at,status
FROM event_trigger_delivery_outbox WHERE receipt_id=$1`, receipts[0].ReceiptID).
		Scan(&payloadCipher, &payloadExpiry, &status); err != nil {
		t.Fatal(err)
	}
	expectedHash := sha256.Sum256(body)
	if identityCount != 1 || outboxCount != 1 || status != string(eventtrigger.DeliveryPending) ||
		!bytes.Equal(storedHash, expectedHash[:]) || bytes.Contains(payloadCipher, body) ||
		retainUntil.Before(receivedAt.Add(7*24*time.Hour)) || payloadExpiry.Before(receivedAt.Add(23*time.Hour)) || payloadExpiry.After(receivedAt.Add(25*time.Hour)) {
		t.Fatalf("persisted identity/outbox violated retention or encryption: identities=%d outbox=%d status=%s cipher=%d", identityCount, outboxCount, status, len(payloadCipher))
	}

	// Same body under a different external ID is held for review instead of auto-dispatched.
	duplicateFingerprint := signEventDeliveryForTest(t, secret, now, "stable-build-19-copy", "build.completed", body)
	reviewReceipt, err := deliveryService.Accept(ctx, created.Trigger.ID, duplicateFingerprint)
	if err != nil || reviewReceipt.Status != eventtrigger.DeliveryPendingReview {
		t.Fatalf("repeated payload fingerprint receipt = %#v, %v", reviewReceipt, err)
	}
	filtered := signEventDeliveryForTest(t, secret, now, "filtered-event-20", "pull_request.opened", []byte(`{"action":"opened"}`))
	ignoredReceipt, err := deliveryService.Accept(ctx, created.Trigger.ID, filtered)
	if err != nil || ignoredReceipt.Status != eventtrigger.DeliveryIgnored {
		t.Fatalf("filtered event receipt = %#v, %v", ignoredReceipt, err)
	}
	var ignoredCipher []byte
	if err := pool.QueryRow(ctx, `SELECT payload_ciphertext FROM event_trigger_delivery_outbox WHERE receipt_id=$1`, ignoredReceipt.ReceiptID).Scan(&ignoredCipher); err != nil || len(ignoredCipher) != 0 {
		t.Fatalf("filtered event retained payload: %d bytes, %v", len(ignoredCipher), err)
	}

	fullQueuePolicy := app.DefaultEventTriggerDeliveryPolicy()
	fullQueuePolicy.MaxPendingTotal = 1
	fullQueuePolicy.MaxPendingPerTrigger = 1
	fullQueuePolicy.MaxDeliveriesPerTriggerMinute = 1_000
	fullQueueService, err := app.NewEventTriggerDeliveryService(store, sealer, fullQueuePolicy)
	if err != nil {
		t.Fatal(err)
	}
	fullQueueCommand := signEventDeliveryForTest(t, secret, now, "queue-overflow-21", "build.completed", []byte(`{"build":21}`))
	if _, err := fullQueueService.Accept(ctx, created.Trigger.ID, fullQueueCommand); domain.CodeOf(err) != domain.CodeRateLimited {
		t.Fatalf("full pending queue accepted a delivery: %v", err)
	}

	claimed, err := deliveryService.Claim(ctx, "delivery-worker-1", 10)
	if err != nil || len(claimed) != 1 || claimed[0].Delivery.ReceiptID != receipts[0].ReceiptID || claimed[0].Delivery.Status != eventtrigger.DeliveryProcessing || claimed[0].Delivery.Attempts != 1 {
		t.Fatalf("claim pending delivery = %#v, %v", claimed, err)
	}
	opened, err := deliveryService.OpenPayload(claimed[0])
	if err != nil || !bytes.Equal(opened, body) {
		t.Fatalf("claimed payload decryption = %q, %v", opened, err)
	}
	completed, err := deliveryService.Complete(ctx, app.EventTriggerDeliveryCompletion{
		ReceiptID: receipts[0].ReceiptID, WorkerID: "delivery-worker-1", LeaseVersion: claimed[0].Delivery.LeaseVersion,
		Status: eventtrigger.DeliveryDispatched,
	})
	if err != nil || completed.Status != eventtrigger.DeliveryDispatched || completed.DispatchedAt == nil {
		t.Fatalf("complete delivery = %#v, %v", completed, err)
	}
	deliveryViews, err := deliveryService.List(ctx, principal, created.Trigger.ID, 10)
	if err != nil || len(deliveryViews) != 3 {
		t.Fatalf("list owner-scoped webhook deliveries = %#v, %v", deliveryViews, err)
	}
	foundDispatched := false
	for _, view := range deliveryViews {
		if view.ReceiptID == receipts[0].ReceiptID {
			foundDispatched = view.Status == eventtrigger.DeliveryDispatched && view.DispatchedAt != nil
		}
	}
	if !foundDispatched {
		t.Fatalf("delivery list did not include dispatched receipt metadata: %#v", deliveryViews)
	}
	if _, err := deliveryService.Complete(ctx, app.EventTriggerDeliveryCompletion{
		ReceiptID: receipts[0].ReceiptID, WorkerID: "delivery-worker-1", LeaseVersion: claimed[0].Delivery.LeaseVersion,
		Status: eventtrigger.DeliveryDispatched,
	}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("stale lease completion = %v, want conflict", err)
	}

	// Expired body retention removes ciphertext while keeping the identity/hash for deduplication.
	if _, err := pool.Exec(ctx, `UPDATE event_trigger_delivery_outbox SET payload_expires_at=clock_timestamp()-interval '1 second'
WHERE receipt_id=$1`, reviewReceipt.ReceiptID); err != nil {
		t.Fatal(err)
	}
	if purged, err := deliveryService.PurgeExpiredPayloads(ctx, 100); err != nil || purged != 1 {
		t.Fatalf("purge expired payloads = %d, %v", purged, err)
	}
	var cipherNull bool
	var retainedHash []byte
	if err := pool.QueryRow(ctx, `SELECT d.payload_ciphertext IS NULL,i.payload_sha256
FROM event_trigger_delivery_outbox d JOIN event_trigger_delivery_identities i USING (receipt_id)
WHERE d.receipt_id=$1`, reviewReceipt.ReceiptID).Scan(&cipherNull, &retainedHash); err != nil || !cipherNull || len(retainedHash) != sha256.Size {
		t.Fatalf("expired payload cleanup lost identity or retained ciphertext: null=%t hash=%d err=%v", cipherNull, len(retainedHash), err)
	}

	rotated, err := triggerService.RotateSecret(ctx, principal, created.Trigger.ID, app.EventTriggerRevisionCommand{ExpectedRevision: 2})
	if err != nil || rotated.Trigger.Revision != 3 {
		t.Fatalf("rotate trigger before stale receipt check = %#v, %v", rotated, err)
	}
	staleReceiptID, err := domain.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	stale := eventtrigger.Delivery{
		ReceiptID: staleReceiptID, OwnerID: owner.ID, TriggerID: eventtrigger.ID(created.Trigger.ID),
		Protocol:           eventtrigger.WebhookProtocolGeneric,
		ExternalDeliveryID: "stale-config-version", PayloadSHA256: expectedHash[:],
		TriggerRevision: enabled.Revision, SecretVersion: enabled.SecretVersion, EventType: "build.completed",
		Status: eventtrigger.DeliveryPending, AvailableAt: time.Now().UTC(),
	}
	if _, _, err := store.AcceptEventTriggerDelivery(ctx, app.AcceptEventTriggerDeliveryParams{
		Record: app.EventTriggerDeliveryRecord{Delivery: stale, PayloadCipher: payloadCipher},
		Policy: app.DefaultEventTriggerDeliveryPolicy(),
	}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("store accepted stale trigger revision/secret version: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE event_trigger_delivery_identities
SET received_at=clock_timestamp()-interval '8 days',retain_until=clock_timestamp()-interval '1 second'
WHERE receipt_id=$1`, receipts[0].ReceiptID); err != nil {
		t.Fatal(err)
	}
	if purged, err := deliveryService.PurgeExpiredIdentities(ctx, 100); err != nil || purged != 1 {
		t.Fatalf("purge terminal delivery identity = %d, %v", purged, err)
	}
	var identityExists, outboxExists bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM event_trigger_delivery_identities WHERE receipt_id=$1),
EXISTS(SELECT 1 FROM event_trigger_delivery_outbox WHERE receipt_id=$1)`, receipts[0].ReceiptID).Scan(&identityExists, &outboxExists); err != nil {
		t.Fatal(err)
	}
	if identityExists || outboxExists {
		t.Fatalf("expired receipt cleanup left data: identity=%t outbox=%t", identityExists, outboxExists)
	}
}

func TestPostgresGitHubRepositoryDispatchStoresProtocolAndKeepsFingerprintReview(t *testing.T) {
	requireLocalEventTriggerTestDatabase(t)
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createTestUser(t, store, 4, 20_000, 40_000)
	conversationValue := createMainConversationForTest(t, store, owner.ID)
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x67}, 32))
	if err != nil {
		t.Fatal(err)
	}
	triggerService, err := app.NewEventTriggerService(store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{
		UserID: owner.ID, Role: owner.Role, Kind: identity.KindSession, TokenID: testSessionTokenID(owner.ID),
	}
	created, err := triggerService.Create(ctx, principal, app.CreateEventTriggerCommand{
		IdempotencyKey: "o4234567", Name: "GitHub repository dispatch", TargetConversationID: conversationValue.ID,
		Protocol:   eventtrigger.EventTriggerProtocolGitHub,
		EventTypes: []string{"repository_dispatch"}, Action: eventtrigger.ActionWakeWait, ActionEventType: "external_event",
		Instruction: "Continue the matching Task wait",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := triggerService.SetEnabled(ctx, principal, created.Trigger.ID, true, app.EventTriggerRevisionCommand{ExpectedRevision: 1}); err != nil {
		t.Fatal(err)
	}
	deliveryService, err := app.NewEventTriggerDeliveryService(store, sealer, app.DefaultEventTriggerDeliveryPolicy())
	if err != nil {
		t.Fatal(err)
	}
	secret := []byte(created.Secret)
	body := []byte(`{"action":"ci-passed","client_payload":{"task_id":"q1234567","task_revision":6,"wait_sequence":3}}`)
	now := time.Now().UTC()
	makeCommand := func(deliveryID string) app.ReceiveEventTriggerDeliveryCommand {
		t.Helper()
		signature, signErr := app.SignGitHubWebhookPayload(secret, body)
		if signErr != nil {
			t.Fatal(signErr)
		}
		return app.ReceiveEventTriggerDeliveryCommand{
			Protocol: eventtrigger.WebhookProtocolGitHub, EventType: "repository_dispatch", DeliveryID: deliveryID,
			Signature: signature, Body: append([]byte(nil), body...), Now: now,
		}
	}
	firstCommand := makeCommand("72d3162e-cc78-11e3-81ab-4c9367dc0958")
	first, err := deliveryService.Accept(ctx, created.Trigger.ID, firstCommand)
	if err != nil || first.Status != eventtrigger.DeliveryPending || first.Duplicate {
		t.Fatalf("GitHub delivery receipt = %#v, %v", first, err)
	}
	second, err := deliveryService.Accept(ctx, created.Trigger.ID, makeCommand("72d3162e-cc78-11e3-81ab-4c9367dc0959"))
	if err != nil || second.Status != eventtrigger.DeliveryPendingReview || second.Duplicate {
		t.Fatalf("duplicate GitHub payload receipt = %#v, %v", second, err)
	}
	expectedHash := sha256.Sum256(body)
	var protocol, status string
	var payloadHash, payloadCipher []byte
	if err := pool.QueryRow(ctx, `SELECT d.webhook_protocol,d.status,i.payload_sha256,d.payload_ciphertext
FROM event_trigger_delivery_outbox d JOIN event_trigger_delivery_identities i USING (receipt_id)
WHERE d.receipt_id=$1`, first.ReceiptID).Scan(&protocol, &status, &payloadHash, &payloadCipher); err != nil {
		t.Fatal(err)
	}
	if protocol != string(eventtrigger.WebhookProtocolGitHub) || status != string(eventtrigger.DeliveryPending) ||
		!bytes.Equal(payloadHash, expectedHash[:]) || bytes.Contains(payloadCipher, body) {
		t.Fatalf("GitHub protocol/fingerprint/encryption mismatch: protocol=%q status=%q hash=%x cipher_bytes=%d", protocol, status, payloadHash, len(payloadCipher))
	}
}

func requireLocalEventTriggerTestDatabase(t *testing.T) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("CH_TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("CH_TEST_DATABASE_URL is unset; webhook delivery PostgreSQL integration test was not run")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse CH_TEST_DATABASE_URL: %v", err)
	}
	host := strings.TrimSpace(config.ConnConfig.Host)
	ip := net.ParseIP(host)
	isLoopback := ip != nil && ip.IsLoopback()
	isUnixSocket := strings.HasPrefix(host, "/")
	if host == "" || strings.EqualFold(host, "localhost") || isLoopback || isUnixSocket {
		return
	}
	t.Fatalf("refusing webhook delivery integration test against non-local PostgreSQL host %q", host)
}

func signEventDeliveryForTest(t *testing.T, secret []byte, now time.Time, deliveryID, eventType string, body []byte) app.ReceiveEventTriggerDeliveryCommand {
	t.Helper()
	timestamp := strconv.FormatInt(now.Unix(), 10)
	signature, err := app.SignEventTriggerWebhook(app.EventTriggerWebhookSigningInput{
		Secret: secret, Timestamp: timestamp, DeliveryID: deliveryID, Body: body,
	})
	if err != nil {
		t.Fatal(err)
	}
	return app.ReceiveEventTriggerDeliveryCommand{
		Protocol:  eventtrigger.WebhookProtocolGeneric,
		EventType: eventType, Timestamp: timestamp, DeliveryID: deliveryID, Signature: signature,
		Body: append([]byte(nil), body...), Now: now,
	}
}
