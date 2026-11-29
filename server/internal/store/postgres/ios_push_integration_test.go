package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/notification"
	"morde/server/internal/domain/task"
)

type testIOSPushProvider struct {
	envelopes []app.IOSPushEnvelope
	result    app.IOSPushDisposition
}

func (p *testIOSPushProvider) Send(_ context.Context, value app.IOSPushEnvelope) app.IOSPushDisposition {
	p.envelopes = append(p.envelopes, value)
	return p.result
}

func TestPostgresIOSPushFollowsDurableNoticesAndScopesInstallations(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	other := createTestUser(t, store, 8, 20_000, 40_000)
	iosID := createTestClientInstallation(t, pool, owner.ID, nil)
	desktopID := createTestClientInstallation(t, pool, owner.ID, nil)
	otherIOSID := createTestClientInstallation(t, pool, other.ID, nil)
	if _, err := pool.Exec(ctx, `UPDATE client_installations SET platform='ios' WHERE id IN ($1,$2)`, iosID, otherIOSID); err != nil {
		t.Fatal(err)
	}
	principal := identity.Principal{Kind: identity.KindClient, Role: identity.RoleUser, UserID: owner.ID, ClientInstallationID: iosID}
	desktop := identity.Principal{Kind: identity.KindClient, Role: identity.RoleUser, UserID: owner.ID, ClientInstallationID: desktopID}
	otherPrincipal := identity.Principal{Kind: identity.KindClient, Role: identity.RoleUser, UserID: other.ID, ClientInstallationID: otherIOSID}
	sealer, err := app.NewSealer(bytes.Repeat([]byte{41}, 32))
	if err != nil {
		t.Fatal(err)
	}
	provider := &testIOSPushProvider{result: app.IOSPushAccepted}
	instanceID, err := store.ServiceInstanceID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	newService := func() *app.IOSPushService {
		t.Helper()
		service, err := app.NewIOSPushService(store, sealer, provider, app.IOSPushSandbox, instanceID)
		if err != nil {
			t.Fatal(err)
		}
		return service
	}
	service := newService()
	token := strings.Repeat("ab", 32)
	if err := service.Register(ctx, desktop, token, app.IOSPushSandbox); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("desktop opt in = %v; want forbidden", err)
	}
	if err := service.Register(ctx, principal, token, app.IOSPushProduction); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("APNs environment mismatch = %v; want invalid argument", err)
	}

	hostValue := createRunningControlHost(t, ctx, store, owner.ID, "ai", 0)
	notices, err := app.NewNotificationService(store)
	if err != nil {
		t.Fatal(err)
	}
	complete := func(key string) notification.Notification {
		t.Helper()
		submission := newTestTaskSubmission(t, owner.ID, hostValue.ID, key, "isolated task")
		created, err := store.SubmitTask(ctx, submission)
		if err != nil {
			t.Fatal(err)
		}
		current, found, err := store.ClaimNextTask(ctx, "push-worker", time.Minute)
		if err != nil || !found || current.ID != created.Task.ID {
			t.Fatalf("claim test task = %+v, %v, %v", current, found, err)
		}
		stepID := mustID(t, domain.NewStepID)
		if _, err := store.CommitTaskProgress(ctx, app.TaskProgress{
			TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
			Status: task.StatusCompleted, CurrentStep: stepID, Result: "synthetic private result",
			Usage: task.Usage{ActiveSeconds: 1, ToolCalls: 1},
			Steps: []task.Step{{ID: stepID, TaskID: current.ID, Sequence: 1, Kind: "model", Status: task.StepSucceeded, Title: "Done"}},
			Event: task.Event{Type: "task.result", Payload: []byte(`{"status":"completed"}`)},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := notices.ProcessPending(ctx, 100); err != nil {
			t.Fatal(err)
		}
		page, err := notices.List(ctx, principal, false, app.PageRequest{Limit: 20})
		if err != nil {
			t.Fatalf("read durable notices: %v", err)
		}
		for _, n := range page.Items {
			if n.TaskID == current.ID {
				return n
			}
		}
		t.Fatal("missing durable test notice")
		return notification.Notification{}
	}
	mustNoWork := func() {
		t.Helper()
		if work, err := service.ProcessOne(ctx); err != nil || work {
			t.Fatalf("process unexpected notification = %t, %v", work, err)
		}
	}

	complete("push-legacy-before-registration")
	mustNoWork()
	if err := service.Register(ctx, principal, token, app.IOSPushSandbox); err != nil {
		t.Fatal(err)
	}
	if err := service.Register(ctx, otherPrincipal, token, app.IOSPushSandbox); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("second account takes a live registration = %v", err)
	}
	mustNoWork()
	first := complete("push-first-after-registration")
	if err := service.Register(ctx, principal, token, app.IOSPushSandbox); err != nil {
		t.Fatalf("same-token registration is idempotent: %v", err)
	}
	if err := service.Unregister(ctx, otherPrincipal); err != nil {
		t.Fatalf("other installation disable is idempotent: %v", err)
	}
	if _, _, err := service.Notification(ctx, otherPrincipal, first.ID); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("cross-account detail = %v; want not found", err)
	}
	if notice, revision, err := service.Notification(ctx, principal, first.ID); err != nil || notice.ID != first.ID || revision != 0 {
		t.Fatalf("notification detail = %+v, rev=%d, err=%v", notice, revision, err)
	}
	work, ok, err := store.ClaimIOSPush(ctx, app.IOSPushSandbox)
	if err != nil || !ok || work.NotificationID != first.ID || string(work.TokenCiphertext) == token {
		t.Fatalf("claim durable push=%t, err=%v", ok, err)
	}
	mustNoWork() // live lease protects against another process
	if err := store.FinishIOSPush(ctx, work, app.IOSPushRetry); err != nil {
		t.Fatal(err)
	}
	mustNoWork() // durable backoff, not a busy retry loop
	if _, err := pool.Exec(ctx, `UPDATE ios_push_devices SET next_attempt_at=clock_timestamp() WHERE installation_id=$1`, iosID); err != nil {
		t.Fatal(err)
	}

	service = newService() // recreate worker state and recover the persisted claim
	if worked, err := service.ProcessOne(ctx); err != nil || !worked {
		t.Fatalf("process after restart=%t err=%v", worked, err)
	}
	if len(provider.envelopes) != 1 || provider.envelopes[0].NotificationID != first.ID || provider.envelopes[0].Token != token {
		t.Fatal("provider did not get exactly one eligible notification")
	}
	mustNoWork()

	second := complete("push-stale-after-task-revision")
	work, ok, err = store.ClaimIOSPush(ctx, app.IOSPushSandbox)
	if err != nil || !ok || work.NotificationID != second.ID {
		t.Fatalf("next claim=%t err=%v", ok, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE tasks SET desired_revision=current_revision+1 WHERE id=$1`, second.TaskID); err != nil {
		t.Fatal(err)
	}
	if eligible, err := store.IOSPushStillEligible(ctx, work); err != nil || eligible {
		t.Fatalf("stale after revision = eligible:%t err:%v", eligible, err)
	}
	if _, _, err := service.Notification(ctx, principal, second.ID); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("stale detail = %v; want not found", err)
	}
	if err := store.FinishIOSPush(ctx, work, app.IOSPushDrop); err != nil {
		t.Fatal(err)
	}

	submission := newTestTaskSubmission(t, owner.ID, hostValue.ID, "push-approval-expiry", "isolated approval")
	created, err := store.SubmitTask(ctx, submission)
	if err != nil {
		t.Fatal(err)
	}
	approvalTask, found, err := store.ClaimNextTask(ctx, "push-worker", time.Minute)
	if err != nil || !found || approvalTask.ID != created.Task.ID {
		t.Fatalf("claim approval = %t, %v", found, err)
	}
	approvalID, stepID := mustID(t, domain.NewPendingRequestID), mustID(t, domain.NewStepID)
	approvalExpiry := time.Now().UTC().Add(20 * time.Minute).Round(time.Microsecond)
	request := &task.PendingRequest{
		ID: approvalID, TaskID: approvalTask.ID, Version: 1, Kind: "approval", Title: "isolated approval",
		Object: "fixture", Content: "fixture", Impact: "fixture",
		CallID: "push-approval-call", ToolName: "fixture-tool", RequestHash: hashBytes("push approval"),
		RuntimeGeneration: 2, RuntimeInstanceID: "runtime-test", ControlVersion: 3, Status: task.PendingRequestPending,
		ExpiresAt: &approvalExpiry,
	}
	waitingPayload, err := json.Marshal(map[string]any{"detail": map[string]any{
		"pending_request_id": approvalID, "pending_request_version": 1, "pending_request_kind": "approval",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: approvalTask.ID, LeaseOwner: approvalTask.Lease.Owner, LeaseVersion: approvalTask.Lease.Version,
		Status: task.StatusWaitingUser, CurrentStep: stepID, WaitingReason: "approval_required",
		Usage: task.Usage{ActiveSeconds: 1, ToolCalls: 1},
		Steps: []task.Step{{ID: stepID, TaskID: approvalTask.ID, Sequence: 1, Kind: "tool", Status: task.StepWaitingUser, Title: request.Title}},
		Event: task.Event{Type: "task.waiting_user", Payload: waitingPayload}, PendingRequest: request,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := notices.ProcessPending(ctx, 100); err != nil {
		t.Fatal(err)
	}
	work, ok, err = store.ClaimIOSPush(ctx, app.IOSPushSandbox)
	if err != nil || !ok || !work.ExpiresAt.Equal(approvalExpiry) {
		t.Fatalf("approval claim = %t, expiration=%v, want %v, err=%v", ok, work.ExpiresAt, approvalExpiry, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_pending_requests SET created_at=clock_timestamp()-interval '2 seconds',expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, approvalID); err != nil {
		t.Fatal(err)
	}
	if eligible, err := store.IOSPushStillEligible(ctx, work); err != nil || eligible {
		t.Fatalf("expired approval = eligible:%t err:%v", eligible, err)
	}
	if _, _, err := service.Notification(ctx, principal, work.NotificationID); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("expired approval detail = %v; want not found", err)
	}
	if err := store.FinishIOSPush(ctx, work, app.IOSPushDrop); err != nil {
		t.Fatal(err)
	}

	third := complete("push-revoked-installation")
	work, ok, err = store.ClaimIOSPush(ctx, app.IOSPushSandbox)
	if err != nil || !ok || work.NotificationID != third.ID {
		t.Fatalf("third claim=%t err=%v", ok, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE client_installations SET revoked_at=clock_timestamp() WHERE id=$1`, iosID); err != nil {
		t.Fatal(err)
	}
	if eligible, err := store.IOSPushStillEligible(ctx, work); err != nil || eligible {
		t.Fatalf("revoked installation = eligible:%t err:%v", eligible, err)
	}
	if err := service.Register(ctx, otherPrincipal, token, app.IOSPushSandbox); err != nil {
		t.Fatalf("legitimate re-claim after prior installation revocation: %v", err)
	}
	if _, _, err := service.Notification(ctx, otherPrincipal, third.ID); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("old account detail after re-claim = %v; want not found", err)
	}
	mustNoWork()
}
