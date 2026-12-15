package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"morde/server/internal/api"
	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
)

type taskRevocationSessionVerifier struct {
	k4FixtureVerifier
	principal identity.Principal
}

func (v taskRevocationSessionVerifier) VerifySession(context.Context, string) (identity.Principal, error) {
	return v.principal, nil
}

func insertActiveTaskPrivacyFence(t *testing.T, ctx context.Context, tx pgx.Tx, route routeActionsTestFixture, conversationID string) {
	t.Helper()
	var messageID string
	if err := tx.QueryRow(ctx, `SELECT id FROM conversation_messages WHERE conversation_id=$1 AND owner_id=$2 AND actor_id=$2
ORDER BY sequence LIMIT 1`, conversationID, route.ownerID).Scan(&messageID); err != nil {
		t.Fatal(err)
	}
	insertActiveTaskPrivacyFenceForMessage(t, ctx, tx, route, conversationID, messageID)
}

func insertActiveTaskPrivacyFenceForMessage(t *testing.T, ctx context.Context, tx pgx.Tx, route routeActionsTestFixture, conversationID, messageID string) {
	t.Helper()
	if _, err := tx.Exec(ctx, `INSERT INTO main_agent_turn_privacy_fences(message_id,service_instance_id,owner_id,actor_id,conversation_id,
session_id,agent_id,agent_generation,authorization_version,authorization_digest,authorization_token_id,preferences,state)
VALUES($1,$2::uuid,$3,$3,$4,'privacy-session','privacy-agent',1,1,decode(repeat('34',32),'hex'),'privacy-test-token',
       '{"items":[{"id":"global"}]}'::jsonb,'active')`, messageID, route.instanceID, route.ownerID, conversationID); err != nil {
		t.Fatalf("insert active privacy fence: %v", err)
	}
}

func insertUnrelatedTaskPrivacyFence(t *testing.T, ctx context.Context, tx pgx.Tx, route routeActionsTestFixture, conversationID string) {
	t.Helper()
	message := conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: route.ownerID, ActorID: route.ownerID,
		ConversationID: conversationID, Role: conversation.RoleUser, Content: "An unrelated prior request.",
		ModelID: "p1234567", SourceKind: "conversation", DeliveryStatus: conversation.DeliveryApplied}
	if err := insertMessage(ctx, tx, message); err != nil {
		t.Fatal(err)
	}
	// The independent request precedes any Task completion event, so it does
	// not constitute new user input that would supersede a pending delivery.
	if _, err := tx.Exec(ctx, `UPDATE conversation_messages SET created_at=clock_timestamp()-interval '1 hour' WHERE id=$1`, message.ID); err != nil {
		t.Fatal(err)
	}
	insertActiveTaskPrivacyFenceForMessage(t, ctx, tx, route, conversationID, message.ID)
}

func bindActiveTaskPrivacyFixture(t *testing.T, ctx context.Context, tx pgx.Tx, route routeActionsTestFixture, conversationID string) {
	t.Helper()
	var messageID string
	if err := tx.QueryRow(ctx, `SELECT id FROM conversation_messages WHERE conversation_id=$1 AND owner_id=$2 AND actor_id=$2
ORDER BY sequence LIMIT 1`, conversationID, route.ownerID).Scan(&messageID); err != nil {
		t.Fatal(err)
	}
	attachTaskPrivacyFixtureContext(t, ctx, tx, route.ownerID, conversationID, messageID)
}

func changeTaskPrivacyPreference(t *testing.T, store *Store, principal identity.Principal, sequence int, revision int64, value string) error {
	t.Helper()
	body, err := json.Marshal(map[string]string{"content": value, "category": "preference"})
	if err != nil {
		t.Fatal(err)
	}
	mutation := personalContentMutationForTest(t, principal.UserID, sequence,
		personal.Object{ObjectType: personal.ObjectTypeMemory, ObjectID: "global", Body: body}, revision)
	_, err = store.ApplyPersonalMutation(context.Background(), principal, mutation)
	return err
}

func TestTaskToolDispatchSerializesWithPreferenceRevocation(t *testing.T) {
	ctx := context.Background()
	f := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "privacy-revocation-task", true)
	saveS03RootCheckpoint(t, f, 0, 0, nil)
	principal := identity.Principal{UserID: f.task.OwnerID, Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: f.route.authorization.TokenID}
	if err := changeTaskPrivacyPreference(t, f.route.store, principal, 981, 0, "original preference"); err != nil {
		t.Fatal(err)
	}
	if err := f.route.store.WithTx(ctx, func(tx pgx.Tx) error {
		insertActiveTaskPrivacyFence(t, ctx, tx, f.route, f.task.ConversationID)
		bindActiveTaskPrivacyFixture(t, ctx, tx, f.route, f.task.ConversationID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Pause the real tool admission at its durable insert, after it has taken
	// its conversation privacy lock. The lock is held through the commit.
	if _, err := f.route.store.pool.Exec(ctx, `CREATE FUNCTION test_pause_task_privacy_admission() RETURNS trigger
LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_advisory_xact_lock(1357911); RETURN NEW; END $$;
CREATE TRIGGER test_pause_task_privacy_admission BEFORE INSERT ON task_agent_tool_call_admissions
FOR EACH ROW EXECUTE FUNCTION test_pause_task_privacy_admission()`); err != nil {
		t.Fatal(err)
	}
	stopTx, err := f.route.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stopTx.Rollback(ctx) }()
	if _, err := stopTx.Exec(ctx, `SELECT pg_advisory_xact_lock(1357911)`); err != nil {
		t.Fatal(err)
	}
	type admissionResult struct {
		admission app.AgentToolCallAdmission
		err       error
	}
	done := make(chan admissionResult, 1)
	go func() {
		admission, err := f.route.store.AdmitAgentToolCall(ctx, f.call("privacy-race-call", "terminal_exec", `{}`), false)
		done <- admissionResult{admission, err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting bool
		if err := f.route.store.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks
WHERE locktype='advisory' AND objid=1357911 AND NOT granted)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case result := <-done:
			t.Fatalf("tool admission did not pause in its transaction: %+v", result)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("tool admission did not reach its transaction barrier")
		}
		time.Sleep(10 * time.Millisecond)
	}
	changePreference := func() error {
		return changeTaskPrivacyPreference(t, f.route.store, principal, 982, 1, "updated preference")
	}
	err = changePreference()
	var lockError *pgconn.PgError
	if !errors.As(err, &lockError) || lockError.Code != "55P03" {
		t.Fatalf("preference revocation raced an open Task dispatch: %v", err)
	}
	before, err := f.route.store.GetPersonalObject(ctx, principal, personal.ObjectTypeMemory, "global")
	if err != nil || !strings.Contains(string(before.Body), "original preference") || before.Revision != 1 {
		t.Fatalf("failed preference update changed its content: revision=%d err=%v", before.Revision, err)
	}
	if err := stopTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		if result.err != nil || result.admission.Status != app.AgentToolCallAdmitted {
			t.Fatalf("tool admission did not complete after releasing barrier: %+v", result)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("tool admission did not complete")
	}
	if err := changePreference(); err != nil {
		t.Fatalf("retry preference change after dispatch committed: %v", err)
	}
	after, err := f.route.store.GetPersonalObject(ctx, principal, personal.ObjectTypeMemory, "global")
	if err != nil || !strings.Contains(string(after.Body), "updated preference") || after.Revision != 2 {
		t.Fatalf("retried preference update was not persisted: revision=%d err=%v", after.Revision, err)
	}
	var active, revoked bool
	if err := f.route.store.pool.QueryRow(ctx, `SELECT
EXISTS (SELECT 1 FROM main_agent_turn_privacy_fences WHERE conversation_id=$1 AND state='active'),
EXISTS (SELECT 1 FROM main_agent_turn_privacy_revocations WHERE conversation_id=$1 AND kind='preference_changed')`,
		f.task.ConversationID).Scan(&active, &revoked); err != nil || !active || !revoked {
		t.Fatalf("preference mutation did not persist the active-fence revocation: active=%t revoked=%t err=%v", active, revoked, err)
	}
	if _, err := f.route.store.AdmitAgentToolCall(ctx, f.call("privacy-after-revoke", "terminal_exec", `{}`), false); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("Task dispatched a new call after preference revocation: %v", err)
	}
}

func TestTaskStreamStopsWhenActiveFenceWasRevoked(t *testing.T) {
	ctx := context.Background()
	f := newCloudDSHStreamFixture(t)
	principal := identity.Principal{UserID: f.task.OwnerID, Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: f.route.authorization.TokenID}
	if err := changeTaskPrivacyPreference(t, f.route.store, principal, 991, 0, "original preference"); err != nil {
		t.Fatal(err)
	}
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta); err != nil || !appended {
		t.Fatalf("initial stream: appended=%t err=%v", appended, err)
	}
	if err := f.route.store.WithTx(ctx, func(tx pgx.Tx) error {
		insertActiveTaskPrivacyFence(t, ctx, tx, f.route, f.conversationID)
		bindActiveTaskPrivacyFixture(t, ctx, tx, f.route, f.conversationID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := changeTaskPrivacyPreference(t, f.route.store, principal, 992, 1, "updated preference"); err != nil {
		t.Fatal(err)
	}
	continued := f.delta
	continued.Text = "must not publish after revocation"
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, continued); err != nil || appended {
		t.Fatalf("revoked active fence allowed stream: appended=%t err=%v", appended, err)
	}
	var status string
	var reason *string
	if err := f.route.store.pool.QueryRow(ctx, `SELECT m.output_status,t.conversation_delivery_blocked_reason
FROM conversation_messages m JOIN tasks t ON t.id=m.task_id WHERE m.id=$1`, f.delta.MessageID).
		Scan(&status, &reason); err != nil || status != "interrupted" || reason == nil || *reason != "privacy_context_blocked" {
		t.Fatalf("revoked stream was not recorded: status=%q reason=%v err=%v", status, reason, err)
	}
}

func TestTaskToolDispatchIgnoresUnrelatedSameConversationRevocation(t *testing.T) {
	ctx := context.Background()
	f := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "privacy-independent-task", true)
	saveS03RootCheckpoint(t, f, 0, 0, nil)
	principal := identity.Principal{UserID: f.task.OwnerID, Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: f.route.authorization.TokenID}
	if err := changeTaskPrivacyPreference(t, f.route.store, principal, 1001, 0, "original preference"); err != nil {
		t.Fatal(err)
	}
	if err := f.route.store.WithTx(ctx, func(tx pgx.Tx) error {
		insertUnrelatedTaskPrivacyFence(t, ctx, tx, f.route, f.task.ConversationID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := changeTaskPrivacyPreference(t, f.route.store, principal, 1002, 1, "updated preference"); err != nil {
		t.Fatal(err)
	}
	call := f.call("unrelated-same-conversation-call", "terminal_exec", `{}`)
	if admission, err := f.route.store.AdmitAgentToolCall(ctx, call, false); err != nil || admission.Status != app.AgentToolCallAdmitted {
		t.Fatalf("unrelated revoked Turn blocked Task admission: status=%q err=%v", admission.Status, err)
	}
	if err := f.route.store.RecordAgentToolCallUsage(ctx, call, app.AgentToolCallUsageDispatched, app.AgentToolUsageEvidenceWorkerDispatch); err != nil {
		t.Fatalf("unrelated revoked Turn blocked Task dispatch: %v", err)
	}
}

func TestTaskModelDispatchIgnoresUnrelatedSameConversationRevocation(t *testing.T) {
	f, _, _, fence, modelCall := revisionGatewayFixture(t)
	ctx := context.Background()
	principal := identity.Principal{UserID: f.ownerID, Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: f.authorization.TokenID}
	if err := changeTaskPrivacyPreference(t, f.store, principal, 1005, 0, "original preference"); err != nil {
		t.Fatal(err)
	}
	var conversationID, modelName string
	var updated time.Time
	if err := f.store.pool.QueryRow(ctx, `SELECT conversation_id FROM tasks WHERE id=$1`, fence.TaskID).Scan(&conversationID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.pool.QueryRow(ctx, `SELECT model_name,updated_at FROM model_connections WHERE id='p1234567'`).Scan(&modelName, &updated); err != nil {
		t.Fatal(err)
	}
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		insertUnrelatedTaskPrivacyFence(t, ctx, tx, f, conversationID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := changeTaskPrivacyPreference(t, f.store, principal, 1006, 1, "updated preference"); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("independent conversation model call"))
	reservation := app.ModelCallReservation{Source: app.ModelCallTask, Task: &fence, OwnerID: f.ownerID, ModelID: "p1234567",
		PersonalModel: true, ProviderEndpoint: "https://model.example/v1", ProviderModel: modelName,
		ConnectionVersion: updated, CallID: modelCall.CallID, RequestDigest: digest[:], ReservedTokens: 16}
	if err := f.store.ReserveModelCall(ctx, reservation); err != nil {
		t.Fatalf("unrelated revoked Turn blocked model reservation: %v", err)
	}
	if err := f.store.BeginModelCallDispatch(ctx, reservation); err != nil {
		t.Fatalf("unrelated revoked Turn blocked model dispatch: %v", err)
	}
}

func TestTaskStreamIgnoresUnrelatedSameConversationRevocation(t *testing.T) {
	ctx := context.Background()
	f := newCloudDSHStreamFixture(t)
	principal := identity.Principal{UserID: f.task.OwnerID, Role: identity.RoleUser, Kind: identity.KindSession,
		TokenID: f.route.authorization.TokenID}
	if err := changeTaskPrivacyPreference(t, f.route.store, principal, 1003, 0, "original preference"); err != nil {
		t.Fatal(err)
	}
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta); err != nil || !appended {
		t.Fatalf("initial stream: appended=%t err=%v", appended, err)
	}
	if err := f.route.store.WithTx(ctx, func(tx pgx.Tx) error {
		insertUnrelatedTaskPrivacyFence(t, ctx, tx, f.route, f.conversationID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := changeTaskPrivacyPreference(t, f.route.store, principal, 1004, 1, "updated preference"); err != nil {
		t.Fatal(err)
	}
	continued := f.delta
	continued.Text = " independent continuation"
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, continued); err != nil || !appended {
		t.Fatalf("unrelated revoked Turn blocked Task stream: appended=%t err=%v", appended, err)
	}
}

func TestTaskStepDetailRejectsRevocationBeforeTaskBlockMaterializes(t *testing.T) {
	ctx := context.Background()
	f := newRetentionFixture(t)
	if err := changeTaskPrivacyPreference(t, f.store, f.principal, 993, 0, "original preference"); err != nil {
		t.Fatal(err)
	}
	record, err := f.store.GetTaskStepDetail(ctx, f.fence.OwnerID, f.fence.TaskID, f.stepID)
	if err != nil || len(record.Ciphertext) == 0 {
		t.Fatalf("initial detail unavailable: %v", err)
	}
	var instanceID, conversationID, sourceMessageID string
	if err := f.store.pool.QueryRow(ctx, `SELECT i.instance_id::text,t.conversation_id FROM tasks t
CROSS JOIN service_identity i WHERE t.id=$1 AND i.singleton=true`, f.fence.TaskID).Scan(&instanceID, &conversationID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.pool.QueryRow(ctx, `SELECT id FROM conversation_messages WHERE conversation_id=$1 AND owner_id=$2 AND actor_id=$2
ORDER BY sequence LIMIT 1`, conversationID, f.fence.OwnerID).Scan(&sourceMessageID); err != nil {
		t.Fatal(err)
	}
	// This completed Task has a fixed context referencing the revoked Turn;
	// terminal Tasks do not get a materialized block by the mutation path.
	result, err := f.store.pool.Exec(ctx, `UPDATE task_events SET payload=jsonb_set(payload,'{conversation_context}',
jsonb_build_object('message_ids',jsonb_build_array($2::text)),true) WHERE task_id=$1 AND sequence=1`, f.fence.TaskID, sourceMessageID)
	if err != nil || result.RowsAffected() != 1 {
		t.Fatalf("record exact Task context fixture: updated=%d err=%v", result.RowsAffected(), err)
	}
	route := routeActionsTestFixture{store: f.store, ownerID: f.fence.OwnerID, instanceID: instanceID}
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		insertActiveTaskPrivacyFence(t, ctx, tx, route, conversationID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := changeTaskPrivacyPreference(t, f.store, f.principal, 994, 1, "updated preference"); err != nil {
		t.Fatal(err)
	}
	var reason *string
	if err := f.store.pool.QueryRow(ctx, `SELECT conversation_delivery_blocked_reason FROM tasks WHERE id=$1`, f.fence.TaskID).Scan(&reason); err != nil || reason != nil {
		t.Fatalf("test requires an unmaterialized Task block: reason=%v err=%v", reason, err)
	}
	details, err := f.store.GetTask(ctx, f.fence.TaskID, f.fence.OwnerID)
	if err != nil || details.ConversationDeliveryBlockedReason != "privacy_context_blocked" ||
		details.Task.Result != "" || len(details.Steps) != 0 || len(details.Artifacts) != 0 {
		t.Fatalf("unmaterialized revocation exposed Task content or omitted its state: reason=%q steps=%d artifacts=%d err=%v",
			details.ConversationDeliveryBlockedReason, len(details.Steps), len(details.Artifacts), err)
	}
	if blocked, err := f.store.GetTaskStepDetail(ctx, f.fence.OwnerID, f.fence.TaskID, f.stepID); domain.CodeOf(err) != domain.CodeForbidden || len(blocked.Ciphertext) != 0 {
		t.Fatalf("revocation without Task block exposed detail: err=%v", err)
	}
	if confirmed, err := f.store.ConfirmTaskStepDetailRead(ctx, f.principal, f.fence.TaskID, f.stepID, record.SHA256, ""); domain.CodeOf(err) != domain.CodeForbidden || confirmed {
		t.Fatalf("revocation without Task block confirmed disclosure: confirmed=%t err=%v", confirmed, err)
	}
	router, err := api.New(api.Deps{Hosts: k4FixtureHostService{}, TLSAuthorizer: k4FixtureHostService{},
		Verifier: taskRevocationSessionVerifier{k4FixtureVerifier{ownerID: f.fence.OwnerID}, f.principal}, Auth: k4FixtureAuth{}, Tasks: f.service,
	}, api.Options{Logger: zap.NewNop(), Metrics: prometheus.NewRegistry(), APIMaxBodyBytes: 1 << 20,
		MCPMaxBodyBytes: 1 << 20, SessionTTL: time.Hour, HostScheme: "http", PortalDomain: "morde.test",
		HostSuffix: "hosts.invalid", PreviewPortMin: 1024})
	if err != nil {
		t.Fatal(err)
	}
	credential, _, err := identity.NewCredential(identity.KindSession, testSessionTokenID(f.fence.OwnerID))
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/api/tasks/"+f.fence.TaskID+"/steps/"+f.stepID, nil)
	request.AddCookie(&http.Cookie{Name: "ch_portal", Value: credential})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden || !strings.Contains(response.Body.String(), `"reason":"privacy_context_blocked"`) ||
		strings.Contains(response.Body.String(), "private result") {
		t.Fatalf("unmaterialized revocation HTTP detail status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestTaskStepDetailIgnoresUnrelatedSameConversationRevocation(t *testing.T) {
	ctx := context.Background()
	f := newRetentionFixture(t)
	if err := changeTaskPrivacyPreference(t, f.store, f.principal, 995, 0, "original preference"); err != nil {
		t.Fatal(err)
	}
	var instanceID, conversationID string
	if err := f.store.pool.QueryRow(ctx, `SELECT i.instance_id::text,t.conversation_id FROM tasks t
CROSS JOIN service_identity i WHERE t.id=$1 AND i.singleton=true`, f.fence.TaskID).Scan(&instanceID, &conversationID); err != nil {
		t.Fatal(err)
	}
	route := routeActionsTestFixture{store: f.store, ownerID: f.fence.OwnerID, instanceID: instanceID}
	if err := f.store.WithTx(ctx, func(tx pgx.Tx) error {
		insertActiveTaskPrivacyFence(t, ctx, tx, route, conversationID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := changeTaskPrivacyPreference(t, f.store, f.principal, 996, 1, "updated preference"); err != nil {
		t.Fatal(err)
	}
	details, err := f.store.GetTask(ctx, f.fence.TaskID, f.fence.OwnerID)
	if err != nil || details.ConversationDeliveryBlockedReason != "" {
		t.Fatalf("unrelated Task was projected as blocked: reason=%q err=%v", details.ConversationDeliveryBlockedReason, err)
	}
	record, err := f.store.GetTaskStepDetail(ctx, f.fence.OwnerID, f.fence.TaskID, f.stepID)
	if err != nil || len(record.Ciphertext) == 0 {
		t.Fatalf("unrelated Task detail became unavailable: %v", err)
	}
	if confirmed, err := f.store.ConfirmTaskStepDetailRead(ctx, f.principal, f.fence.TaskID, f.stepID, record.SHA256, ""); err != nil || !confirmed {
		t.Fatalf("unrelated Task detail confirmation failed: confirmed=%t err=%v", confirmed, err)
	}
}
