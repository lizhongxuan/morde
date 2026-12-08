package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/identity"
)

func TestPostgresTaskSubmissionSourceEnforcesToolAndResourceCeilingAtAdmission(t *testing.T) {
	requireLocalEventTriggerTestDatabase(t)
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "task-source-tool-ceiling", false)
	ctx := context.Background()
	store := fixture.route.store
	triggerID := "e9876543"
	receiptID := "o9876543"
	allowedTools := []string{"web_search"}
	resourceIDs := []string{}
	secretCipher := bytes.Repeat([]byte{0x39}, 60)
	if _, err := store.pool.Exec(ctx, `INSERT INTO event_triggers
(id,owner_id,idempotency_key,name,target_conversation_id,event_types,action,instruction,allowed_tools,resource_ids,
 enabled,revision,webhook_protocol,secret_cipher,secret_version)
VALUES($1,$2,'o9876543','Task source ceiling',$3,ARRAY['build.completed']::text[],'create_task','Review this event',
 $4,$5,true,2,'generic',$6,1)`, triggerID, fixture.task.OwnerID, fixture.task.ConversationID,
		allowedTools, resourceIDs, secretCipher); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO task_wait_event_sources
(owner_id,source_kind,source_id,authorization_version,enabled) VALUES($1,'webhook',$2,2,true)`, fixture.task.OwnerID, triggerID); err != nil {
		t.Fatal(err)
	}
	var messageID string
	if err := store.pool.QueryRow(ctx, `SELECT id FROM conversation_messages WHERE task_id=$1 AND owner_id=$2 AND role='user' ORDER BY sequence LIMIT 1`,
		fixture.task.ID, fixture.task.OwnerID).Scan(&messageID); err != nil {
		t.Fatal(err)
	}
	requestHash := sha256.Sum256([]byte("task source tool ceiling request"))
	payloadHash := sha256.Sum256([]byte("task source tool ceiling event"))
	source := app.TaskSubmissionSource{
		OwnerID: fixture.task.OwnerID, Kind: app.EventTriggerTaskSubmissionSource, SourceID: triggerID, ReceiptID: receiptID,
		SourceRevision: 2, SecretVersion: 1, Protocol: eventtrigger.WebhookProtocolGeneric,
		EventType: "build.completed", PayloadSHA256: payloadHash[:], RequestSHA256: requestHash[:],
		TargetConversationID: fixture.task.ConversationID, TargetHostID: fixture.task.HostID,
		TargetModelID: fixture.task.ModelID, AllowedTools: allowedTools, ResourceIDs: resourceIDs,
		PermissionSHA256: taskSubmissionSourcePermissionsHash(t, fixture.task.ConversationID, fixture.task.HostID,
			fixture.task.ModelID, allowedTools, resourceIDs),
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO idempotency_keys
(owner_id,operation,key,request_hash,resource_id,related_id) VALUES($1,'task.submit',$2,$3,$4,$5)`,
		fixture.task.OwnerID, source.IdempotencyKey(), requestHash[:], fixture.task.ID, messageID); err != nil {
		t.Fatal(err)
	}
	if err := store.WithTx(ctx, func(tx pgx.Tx) error {
		return insertTaskSubmissionSource(ctx, tx, source, fixture.task.ID, messageID)
	}); err != nil {
		t.Fatal(err)
	}
	loaded, found, err := store.GetTaskSubmissionSourceByTask(ctx, fixture.task.OwnerID, fixture.task.ID)
	if err != nil || !found || loaded.SourceID != triggerID {
		t.Fatalf("load Task source authorization = %#v, found=%t, err=%v", loaded, found, err)
	}

	allowedCall := fixture.call("call_source_allowed", "web_search", `{"query":"build result"}`)
	if admission, err := store.AdmitAgentToolCall(ctx, allowedCall, false); err != nil || admission.Status != app.AgentToolCallAdmitted {
		t.Fatalf("listed tool admission = %+v, err=%v", admission, err)
	}
	if err := store.RecordAgentToolCallUsage(ctx, allowedCall, app.AgentToolCallUsageDispatched, app.AgentToolUsageEvidenceWorkerDispatch); err != nil {
		t.Fatalf("record allowed call dispatch: %v", err)
	}
	if _, err := store.AdmitAgentToolCall(ctx, fixture.call("call_source_denied_tool", "shell_exec", `{"command":"pwd"}`), false); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("unlisted tool admission error = %v, code %q", err, domain.CodeOf(err))
	}
	if _, err := store.AdmitAgentToolCall(ctx, fixture.call("call_source_denied_resource", "web_search", `{"query":"x","connector_id":"k1234567"}`), false); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("unlisted resource admission error = %v, code %q", err, domain.CodeOf(err))
	}

	if _, err := store.SetEventTriggerEnabled(ctx, fixture.task.OwnerID, triggerID, false, 2, testSessionTokenID(fixture.task.OwnerID)); err != nil {
		t.Fatalf("disable Task source trigger: %v", err)
	}
	if _, err := store.AdmitAgentToolCall(ctx, fixture.call("call_source_after_revoke", "web_search", `{"query":"new call"}`), false); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("new call after trigger revocation error = %v, code %q", err, domain.CodeOf(err))
	}
	if admission, err := store.AdmitAgentToolCall(ctx, allowedCall, true); err != nil || admission.Status != app.AgentToolCallAdmitted {
		t.Fatalf("exact dispatched call recovery after revocation = %+v, err=%v", admission, err)
	}
	changedReplay := fixture.call(allowedCall.CallID, allowedCall.Name, `{"query":"changed request"}`)
	if _, err := store.AdmitAgentToolCall(ctx, changedReplay, true); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("changed replay after trigger revocation error = %v, code %q", err, domain.CodeOf(err))
	}
}

func TestPostgresTaskSubmissionSourceDeduplicatesAndResolvesExactReceipt(t *testing.T) {
	requireLocalEventTriggerTestDatabase(t)
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createTestUser(t, store, 4, 20_000, 40_000)
	conversationValue := createMainConversationForTest(t, store, owner.ID)
	if _, err := store.pool.Exec(ctx, `UPDATE conversations SET model_id='model-test' WHERE id=$1 AND owner_id=$2`,
		conversationValue.ID, owner.ID); err != nil {
		t.Fatal(err)
	}
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x35}, 32))
	if err != nil {
		t.Fatal(err)
	}
	triggerService, err := app.NewEventTriggerService(store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{UserID: owner.ID, Role: owner.Role, Kind: identity.KindSession,
		TokenID: testSessionTokenID(owner.ID)}
	created, err := triggerService.Create(ctx, principal, app.CreateEventTriggerCommand{
		IdempotencyKey: "o5134567", Name: "Build task source", TargetConversationID: conversationValue.ID,
		Protocol: eventtrigger.EventTriggerProtocolGeneric, EventTypes: []string{"build.completed"},
		Action: eventtrigger.ActionCreateTask, Instruction: "Review the build event",
		AllowedTools: []string{"morde_web_search"}, ResourceIDs: []string{"workspace:project-a"},
	})
	if err != nil {
		t.Fatal(err)
	}
	enabled, err := triggerService.SetEnabled(ctx, principal, created.Trigger.ID, true,
		app.EventTriggerRevisionCommand{ExpectedRevision: 1})
	if err != nil || !enabled.Enabled || enabled.Revision != 2 {
		t.Fatalf("enable trigger = %#v, %v", enabled, err)
	}
	secret, err := base64.RawURLEncoding.DecodeString(created.Secret)
	if err != nil {
		t.Fatal(err)
	}
	deliveryService, err := app.NewEventTriggerDeliveryService(store, sealer, app.DefaultEventTriggerDeliveryPolicy())
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"build_id":"build-19","result":"failed"}`)
	accepted, err := deliveryService.Accept(ctx, created.Trigger.ID,
		signEventDeliveryForTest(t, secret, time.Now().UTC(), "build-19", "build.completed", payload))
	if err != nil || accepted.Status != eventtrigger.DeliveryPending {
		t.Fatalf("accept delivery = %+v, %v", accepted, err)
	}
	claims, err := deliveryService.Claim(ctx, "task-source-worker", 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim delivery = %d, %v", len(claims), err)
	}
	claim := claims[0].Delivery
	requestHash := sha256.Sum256([]byte("canonical event-trigger task request for build-19"))
	permissionsHash := taskSubmissionSourcePermissionsHash(t, conversationValue.ID, "", "model-test",
		[]string{"morde_web_search"}, []string{"workspace:project-a"})
	source := app.TaskSubmissionSource{
		OwnerID: owner.ID, Kind: app.EventTriggerTaskSubmissionSource, SourceID: created.Trigger.ID,
		ReceiptID: claim.ReceiptID, SourceRevision: claim.TriggerRevision, SecretVersion: claim.SecretVersion,
		Protocol: claim.Protocol, EventType: claim.EventType, PayloadSHA256: append([]byte(nil), claim.PayloadSHA256...),
		RequestSHA256: requestHash[:], TargetConversationID: conversationValue.ID, TargetModelID: "model-test",
		AllowedTools: []string{"morde_web_search"}, ResourceIDs: []string{"workspace:project-a"},
		PermissionSHA256: permissionsHash, WorkerID: claim.LeaseOwner, LeaseVersion: claim.LeaseVersion,
	}
	first := taskSubmissionForSource(t, owner.ID, source, "Review build-19")

	const submitters = 6
	var wg sync.WaitGroup
	results := make([]app.TaskSubmissionResult, submitters)
	errs := make([]error, submitters)
	for index := range results {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			results[index], errs[index] = store.SubmitTask(ctx, first)
		}(index)
	}
	wg.Wait()
	for index, err := range errs {
		if err != nil {
			t.Fatalf("concurrent source submit %d: %v", index, err)
		}
		if results[index].Task.ID != results[0].Task.ID || results[index].Message.ID != results[0].Message.ID {
			t.Fatalf("concurrent source submit %d created Task/message %s/%s; want %s/%s", index,
				results[index].Task.ID, results[index].Message.ID, results[0].Task.ID, results[0].Message.ID)
		}
	}
	createdCount := 0
	for _, result := range results {
		if !result.Replayed {
			createdCount++
		}
	}
	if createdCount != 1 {
		t.Fatalf("concurrent source submit created %d new Tasks, want exactly one", createdCount)
	}
	var sourceCount int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM task_submission_sources WHERE owner_id=$1 AND source_id=$2 AND source_receipt_id=$3`,
		owner.ID, created.Trigger.ID, claim.ReceiptID).Scan(&sourceCount); err != nil || sourceCount != 1 {
		t.Fatalf("source mapping count = %d, err=%v", sourceCount, err)
	}

	storedSource, resolved, found, err := store.GetTaskSubmissionSource(ctx, owner.ID, created.Trigger.ID, claim.ReceiptID)
	if err != nil || !found || resolved.Task.ID != results[0].Task.ID || storedSource.RequestSHA256 == nil ||
		!bytes.Equal(storedSource.PayloadSHA256, claim.PayloadSHA256) {
		t.Fatalf("source result lookup = found %v, source=%#v, Task=%s, err=%v", found, storedSource, resolved.Task.ID, err)
	}

	changed := taskSubmissionForSource(t, owner.ID, source, "Changed brief")
	if _, err := store.SubmitTask(ctx, changed); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("changed source request error = %v, code %q", err, domain.CodeOf(err))
	}

	changedPolicy := taskSubmissionForSource(t, owner.ID, source, "Review build-19")
	changedPolicy.Source.AllowedTools = []string{"workspace_read"}
	changedPolicy.Source.PermissionSHA256 = taskSubmissionSourcePermissionsHash(t, conversationValue.ID, "", "model-test",
		changedPolicy.Source.AllowedTools, changedPolicy.Source.ResourceIDs)
	refreshTaskSubmissionSourceHash(t, &changedPolicy)
	if _, err := store.SubmitTask(ctx, changedPolicy); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("changed source policy error = %v, code %q", err, domain.CodeOf(err))
	}
}

func TestPostgresTaskSubmissionSourceRechecksTriggerReceiptAndAuthorization(t *testing.T) {
	requireLocalEventTriggerTestDatabase(t)
	store, _ := newTemporaryStore(t)
	ctx := context.Background()
	owner := createTestUser(t, store, 4, 20_000, 40_000)
	conversationValue := createMainConversationForTest(t, store, owner.ID)
	if _, err := store.pool.Exec(ctx, `UPDATE conversations SET model_id='model-test' WHERE id=$1 AND owner_id=$2`,
		conversationValue.ID, owner.ID); err != nil {
		t.Fatal(err)
	}
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x47}, 32))
	if err != nil {
		t.Fatal(err)
	}
	triggerService, err := app.NewEventTriggerService(store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{UserID: owner.ID, Role: owner.Role, Kind: identity.KindSession,
		TokenID: testSessionTokenID(owner.ID)}
	created, err := triggerService.Create(ctx, principal, app.CreateEventTriggerCommand{
		IdempotencyKey: "o6134567", Name: "Version-bound source", TargetConversationID: conversationValue.ID,
		Protocol: eventtrigger.EventTriggerProtocolGeneric, EventTypes: []string{"build.completed"},
		Action: eventtrigger.ActionCreateTask, Instruction: "Review the build event",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := triggerService.SetEnabled(ctx, principal, created.Trigger.ID, true,
		app.EventTriggerRevisionCommand{ExpectedRevision: 1}); err != nil {
		t.Fatal(err)
	}
	secret, _ := base64.RawURLEncoding.DecodeString(created.Secret)
	deliveryService, err := app.NewEventTriggerDeliveryService(store, sealer, app.DefaultEventTriggerDeliveryPolicy())
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"build_id":"build-20"}`)
	if _, err := deliveryService.Accept(ctx, created.Trigger.ID,
		signEventDeliveryForTest(t, secret, time.Now().UTC(), "build-20", "build.completed", payload)); err != nil {
		t.Fatal(err)
	}
	claims, err := deliveryService.Claim(ctx, "task-source-worker", 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim delivery = %d, %v", len(claims), err)
	}
	claim := claims[0].Delivery
	source := testTaskSubmissionSource(t, owner.ID, created.Trigger.ID, claim, conversationValue.ID,
		[]string{}, []string{}, "Review build-20")

	if _, err := triggerService.SetEnabled(ctx, principal, created.Trigger.ID, false,
		app.EventTriggerRevisionCommand{ExpectedRevision: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SubmitTask(ctx, taskSubmissionForSource(t, owner.ID, source, "Review build-20")); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("revoked trigger submit error = %v, code %q", err, domain.CodeOf(err))
	}
	var taskCount int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE owner_id=$1`, owner.ID).Scan(&taskCount); err != nil || taskCount != 0 {
		t.Fatalf("tasks after revoked source submit = %d, err=%v", taskCount, err)
	}
}

func taskSubmissionForSource(t *testing.T, ownerID string, source app.TaskSubmissionSource, objective string) app.TaskSubmission {
	t.Helper()
	submission := newTestTaskSubmission(t, ownerID, source.TargetHostID, source.IdempotencyKey(), objective)
	submission.Task.ConversationID = source.TargetConversationID
	submission.Message.ConversationID = source.TargetConversationID
	source.RequestSHA256 = append([]byte(nil), source.RequestSHA256...)
	source.PayloadSHA256 = append([]byte(nil), source.PayloadSHA256...)
	source.PermissionSHA256 = append([]byte(nil), source.PermissionSHA256...)
	source.AllowedTools = append([]string(nil), source.AllowedTools...)
	source.ResourceIDs = append([]string(nil), source.ResourceIDs...)
	submission.Source = &source
	refreshTaskSubmissionSourceHash(t, &submission)
	return submission
}

func refreshTaskSubmissionSourceHash(t *testing.T, submission *app.TaskSubmission) {
	t.Helper()
	if submission.Source == nil {
		t.Fatal("Task submission source is required")
	}
	hash, err := submission.Source.CanonicalRequestSHA256(*submission)
	if err != nil {
		t.Fatal(err)
	}
	submission.Source.RequestSHA256 = append([]byte(nil), hash...)
	submission.Idempotency = app.IdempotencyRecord{OwnerID: submission.Source.OwnerID, Operation: "task.submit",
		Key: submission.Source.IdempotencyKey(), RequestHash: append([]byte(nil), hash...)}
}

func testTaskSubmissionSource(t *testing.T, ownerID, triggerID string, claim eventtrigger.Delivery,
	conversationID string, allowedTools, resourceIDs []string, request string) app.TaskSubmissionSource {
	t.Helper()
	requestHash := sha256.Sum256([]byte(request))
	permissionHash := taskSubmissionSourcePermissionsHash(t, conversationID, "", "model-test", allowedTools, resourceIDs)
	return app.TaskSubmissionSource{
		OwnerID: ownerID, Kind: app.EventTriggerTaskSubmissionSource, SourceID: triggerID, ReceiptID: claim.ReceiptID,
		SourceRevision: claim.TriggerRevision, SecretVersion: claim.SecretVersion, Protocol: claim.Protocol,
		EventType: claim.EventType, PayloadSHA256: append([]byte(nil), claim.PayloadSHA256...),
		RequestSHA256: requestHash[:], TargetConversationID: conversationID, TargetModelID: "model-test",
		AllowedTools: append([]string(nil), allowedTools...), ResourceIDs: append([]string(nil), resourceIDs...),
		PermissionSHA256: permissionHash, WorkerID: claim.LeaseOwner, LeaseVersion: claim.LeaseVersion,
	}
}

func taskSubmissionSourcePermissionsHash(t *testing.T, conversationID, hostID, modelID string, allowedTools, resourceIDs []string) []byte {
	t.Helper()
	encoded, err := json.Marshal(struct {
		ConversationID string   `json:"conversation_id"`
		HostID         string   `json:"host_id"`
		ModelID        string   `json:"model_id"`
		AllowedTools   []string `json:"allowed_tools"`
		ResourceIDs    []string `json:"resource_ids"`
	}{conversationID, hostID, modelID, append([]string(nil), allowedTools...), append([]string(nil), resourceIDs...)})
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(encoded)
	return digest[:]
}
