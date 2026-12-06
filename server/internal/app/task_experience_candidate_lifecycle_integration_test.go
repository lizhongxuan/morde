package app_test

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/host"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
	"morde/server/internal/domain/task"
	"morde/server/internal/store/postgres"
)

const t24SkillContent = "Compare the original event dates before summarizing the result."
const t24SourceContent = "Synthetic public source passage for T24."

func TestTaskExperienceCandidateLifecyclePostgresIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	store, pool := newT24IsolatedStore(t)

	owner, ownerPrincipal := createT24Account(t, ctx, store, "owner")
	other, otherPrincipal := createT24Account(t, ctx, store, "other")
	authorizer, err := newT24TaskAuthorizer(store)
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := app.NewTaskService(store, authorizer, t24ConfiguredModels{})
	if err != nil {
		t.Fatal(err)
	}
	shadow := app.NewTaskExperienceShadow(tasks, store, true)
	taskStepSealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.SetTaskStepDetailSealer(taskStepSealer); err != nil {
		t.Fatal(err)
	}
	personalData, err := app.NewPersonalMutationService(store)
	if err != nil {
		t.Fatal(err)
	}
	if err := personalData.SetTaskExperienceSkillSourceVerifier(shadow); err != nil {
		t.Fatal(err)
	}
	candidates, err := app.NewTaskExperienceSkillCandidateService(tasks, shadow, personalData)
	if err != nil {
		t.Fatal(err)
	}
	broker := newT24SkillReadBroker(t, store, personalData)

	const result = "Synthetic verified method: " + t24SkillContent
	sourceTask := submitT24Task(t, ctx, store, owner.ID, ownerPrincipal, "source", "server")
	claimedSource := claimT24Task(t, ctx, store, sourceTask.Task.ID, "t24-source-worker")
	sourceLease := startT24Agent(t, ctx, store, claimedSource, "t24-source-agent", "t24-source-session")
	seedT24ModelConnection(t, ctx, pool)
	executionModel, checkpointDigest := seedT24ExecutionModelResponse(t, ctx, store, pool, sourceLease.Fence)
	sourceStepID, sourceLocationID := finishT24Task(t, ctx, store, pool, taskStepSealer, claimedSource,
		sourceLease.Fence, checkpointDigest, result)
	currentSource, err := tasks.Get(ctx, ownerPrincipal, sourceTask.Task.ID)
	if err != nil || currentSource.Task.FinishedAt == nil || currentSource.AssistantMessage == nil ||
		currentSource.Validation.State != app.TaskValidationPending {
		t.Fatalf("read just-published source Task before synthetic review: details=%+v err=%v", currentSource, err)
	}
	seedT24PassReview(t, ctx, pool, currentSource, sourceStepID, sourceLocationID, executionModel.CallID, result)
	currentSource, err = tasks.Get(ctx, ownerPrincipal, sourceTask.Task.ID)
	if err != nil || currentSource.Validation.State != app.TaskValidationPass {
		t.Fatalf("source Task validation state=%q err=%v; want PASS", currentSource.Validation.State, err)
	}

	candidate, err := candidates.CreateCandidate(ctx, ownerPrincipal, sourceTask.Task.ID, "c1", "t24-candidate-create-1")
	if err != nil {
		t.Fatalf("create candidate from published verified Task: %v", err)
	}
	candidateBody := decodeT24SkillCandidate(t, candidate)
	if candidate.Revision != 1 || candidateBody.Status != personal.SkillCandidatePending || candidateBody.Source == nil ||
		candidateBody.Content != t24SkillContent || candidateBody.Source.TaskID != sourceTask.Task.ID {
		t.Fatalf("candidate was not created pending from the verified source: object=%+v body=%+v", candidate, candidateBody)
	}

	if _, err := personalData.GetPersonalObject(ctx, otherPrincipal, personal.ObjectTypeSkillCandidate, candidate.ObjectID); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("foreign account read of owner candidate = %v, want not found", err)
	}
	if _, err := candidates.CreateCandidate(ctx, otherPrincipal, sourceTask.Task.ID, "c1", "t24-foreign-candidate"); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("foreign account candidate creation from owner Task = %v, want not found", err)
	}
	foreignScope := app.TaskExperienceScope{AccountID: other.ID, ConversationID: currentSource.Task.ConversationID}
	if _, ok, err := shadow.Recall(ctx, otherPrincipal, foreignScope, []app.TaskExperienceEvidence{{
		TaskID: sourceTask.Task.ID, TaskRevision: *currentSource.Task.CurrentRevision,
		ResultSequence: *currentSource.AssistantMessage.ResultEventSequence,
		ResultSHA256:   t24ResultSHA256(result),
		MessageID:      currentSource.AssistantMessage.Message.ID,
		ClaimID:        "c1",
	}}, 1); err != nil || ok {
		t.Fatalf("foreign account shadow recall = ok:%t err:%v; want no result", ok, err)
	}

	validated := candidateBody
	validated.Status = personal.SkillCandidateValidated
	if receipt := applyT24CandidateMutation(t, ctx, personalData, ownerPrincipal, candidate, 1, "t24-candidate-validate-1", validated); receipt != 2 {
		t.Fatalf("validated candidate revision=%d, want 2", receipt)
	}
	active := validated
	active.Status = personal.SkillCandidateActive
	if receipt := applyT24CandidateMutation(t, ctx, personalData, ownerPrincipal, candidate, 2, "t24-candidate-enable-1", active); receipt != 3 {
		t.Fatalf("active candidate revision=%d, want 3", receipt)
	}

	ownerReadTask := submitT24Task(t, ctx, store, owner.ID, ownerPrincipal, "owner-skill-read", "server")
	otherReadTask := submitT24Task(t, ctx, store, other.ID, otherPrincipal, "foreign-skill-read", "server")
	ownerClaim := claimT24Task(t, ctx, store, ownerReadTask.Task.ID, "t24-owner-read-worker")
	ownerLease := startT24Agent(t, ctx, store, ownerClaim, "t24-owner-read-agent", "t24-owner-read-session")
	if ownerClaim.ConversationContext == nil || ownerClaim.ConversationContext.Scope != "personal" {
		t.Fatalf("owner claimed task is missing its authorized personal conversation snapshot: %+v", ownerClaim.ConversationContext)
	}
	ownerClaim.AgentInstanceID, ownerClaim.AgentGeneration = ownerLease.Fence.AgentInstanceID, ownerLease.Fence.AgentGeneration
	ownerClaim.AgentSessionID, ownerClaim.AgentEngineVersion = ownerLease.Fence.AgentSessionID, ownerLease.Fence.EngineVersion
	ownerClaim.AgentProfileVersion = ownerLease.Fence.ProfileVersion
	otherClaim := claimT24Task(t, ctx, store, otherReadTask.Task.ID, "t24-other-read-worker")
	otherLease := startT24Agent(t, ctx, store, otherClaim, "t24-other-read-agent", "t24-other-read-session")
	if otherClaim.ConversationContext == nil || otherClaim.ConversationContext.Scope != "personal" {
		t.Fatalf("foreign claimed task is missing its authorized personal conversation snapshot: %+v", otherClaim.ConversationContext)
	}
	otherClaim.AgentInstanceID, otherClaim.AgentGeneration = otherLease.Fence.AgentInstanceID, otherLease.Fence.AgentGeneration
	otherClaim.AgentSessionID, otherClaim.AgentEngineVersion = otherLease.Fence.AgentSessionID, otherLease.Fence.EngineVersion
	otherClaim.AgentProfileVersion = otherLease.Fence.ProfileVersion

	readT24Skill(t, ctx, broker, ownerClaim, candidate.ObjectID, "call_t24_owner_skill_1", true)
	readT24Skill(t, ctx, broker, otherClaim, candidate.ObjectID, "call_t24_foreign_skill", false)

	pending := active
	pending.Status = personal.SkillCandidatePending
	if receipt := applyT24CandidateMutation(t, ctx, personalData, ownerPrincipal, candidate, 3, "t24-candidate-withdraw-1", pending); receipt != 4 {
		t.Fatalf("withdrawn candidate revision=%d, want 4", receipt)
	}
	readT24Skill(t, ctx, broker, ownerClaim, candidate.ObjectID, "call_t24_withdrawn_skill", false)

	validated.Status = personal.SkillCandidateValidated
	if receipt := applyT24CandidateMutation(t, ctx, personalData, ownerPrincipal, candidate, 4, "t24-candidate-revalidate-1", validated); receipt != 5 {
		t.Fatalf("revalidated candidate revision=%d, want 5", receipt)
	}
	active.Status = personal.SkillCandidateActive
	if receipt := applyT24CandidateMutation(t, ctx, personalData, ownerPrincipal, candidate, 5, "t24-candidate-reenable-1", active); receipt != 6 {
		t.Fatalf("reenabled candidate revision=%d, want 6", receipt)
	}
	readT24Skill(t, ctx, broker, ownerClaim, candidate.ObjectID, "call_t24_owner_skill_2", true)

	if _, err := pool.Exec(ctx, `UPDATE tasks SET current_revision=current_revision+1,desired_revision=desired_revision+1 WHERE id=$1`, sourceTask.Task.ID); err != nil {
		t.Fatalf("advance the source Task revision in the isolated fixture: %v", err)
	}
	readT24Skill(t, ctx, broker, ownerClaim, candidate.ObjectID, "call_t24_stale_source_skill", false)

	pending.Status = personal.SkillCandidatePending
	if receipt := applyT24CandidateMutation(t, ctx, personalData, ownerPrincipal, candidate, 6, "t24-candidate-withdraw-stale-1", pending); receipt != 7 {
		t.Fatalf("withdrawal after source invalidation revision=%d, want 7", receipt)
	}
	stored, err := personalData.GetPersonalObject(ctx, ownerPrincipal, personal.ObjectTypeSkillCandidate, candidate.ObjectID)
	if err != nil || stored.Revision != 7 || decodeT24SkillCandidate(t, stored).Status != personal.SkillCandidatePending {
		t.Fatalf("final candidate state=%+v err=%v; want user-withdrawn revision 7", stored, err)
	}
	if _, err := personalData.ApplyPersonalMutation(ctx, ownerPrincipal, app.PersonalMutationCommand{
		MutationID: "t24-candidate-delete-withdrawal-1", ObjectType: personal.ObjectTypeSkillCandidate,
		ObjectID: candidate.ObjectID, BaseRevision: 7, Delete: true,
	}); err != nil {
		t.Fatalf("permanently withdraw candidate: %v", err)
	}
	readT24Skill(t, ctx, broker, ownerClaim, candidate.ObjectID, "call_t24_deleted_skill", false)
	var shadowState string
	var shadowVersion int64
	if err := pool.QueryRow(ctx, `SELECT state,version FROM task_experience_shadow WHERE task_id=$1 AND claim_id='c1'`,
		sourceTask.Task.ID).Scan(&shadowState, &shadowVersion); err != nil || shadowState != "revoked" || shadowVersion != 2 {
		t.Fatalf("deleted candidate shadow state=%q version=%d err=%v; want permanent revocation", shadowState, shadowVersion, err)
	}
}

func newT24IsolatedStore(t *testing.T) (*postgres.Store, *pgxpool.Pool) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("CH_TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("CH_TEST_DATABASE_URL is unset; T24 PostgreSQL integration test was not run")
	}
	baseConfig, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse CH_TEST_DATABASE_URL: %v", err)
	}
	hostname := strings.Trim(strings.TrimSpace(baseConfig.ConnConfig.Host), "[]")
	if hostname != "" && hostname != "localhost" && !net.ParseIP(hostname).IsLoopback() {
		t.Skipf("T24 requires local PostgreSQL; configured host %q is not loopback", hostname)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	adminPool, err := pgxpool.NewWithConfig(ctx, baseConfig.Copy())
	if err != nil {
		t.Fatalf("connect to local PostgreSQL test server: %v", err)
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		adminPool.Close()
		t.Fatal(err)
	}
	databaseName := "morde_test_t24_" + hex.EncodeToString(random[:])
	if _, err := adminPool.Exec(ctx, fmt.Sprintf(`CREATE DATABASE "%s"`, databaseName)); err != nil {
		adminPool.Close()
		t.Fatalf("create isolated T24 database: %v", err)
	}
	testConfig := baseConfig.Copy()
	testConfig.ConnConfig.Database = databaseName
	testPool, err := pgxpool.NewWithConfig(ctx, testConfig)
	if err != nil {
		_, _ = adminPool.Exec(ctx, fmt.Sprintf(`DROP DATABASE "%s" WITH (FORCE)`, databaseName))
		adminPool.Close()
		t.Fatalf("connect to isolated T24 database: %v", err)
	}
	cleanupDatabase := func() {
		testPool.Close()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		if _, err := adminPool.Exec(cleanupCtx, fmt.Sprintf(`DROP DATABASE "%s" WITH (FORCE)`, databaseName)); err != nil {
			t.Errorf("drop isolated T24 database: %v", err)
		}
		adminPool.Close()
	}
	if err := postgres.Migrate(ctx, testPool); err != nil {
		cleanupDatabase()
		t.Fatalf("migrate isolated T24 database: %v", err)
	}
	store := postgres.New(testPool)
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		cleanupDatabase()
		t.Fatalf("initialize isolated test sealer: %v", err)
	}
	if err := store.SetOperationResultSealer(sealer); err != nil {
		cleanupDatabase()
		t.Fatalf("configure isolated store sealer: %v", err)
	}
	if err := store.EnsureOperationResultSealerIdentity(ctx); err != nil {
		cleanupDatabase()
		t.Fatalf("verify isolated store sealer: %v", err)
	}
	t.Cleanup(cleanupDatabase)
	return store, testPool
}

func createT24Account(t *testing.T, ctx context.Context, store *postgres.Store, label string) (identity.User, identity.Principal) {
	t.Helper()
	userID := mustT24ID(t, domain.NewUserID)
	user, err := store.CreateUser(ctx, identity.User{
		ID: userID, Name: "t24-" + label + "-" + userID, PasswordHash: "synthetic-test-hash", Role: identity.RoleUser,
		Status: identity.StatusPending, QuotaHosts: 8, QuotaCPUMilli: 20_000, QuotaMemMiB: 40_000,
		DefaultHostCPUMilli: 1000, DefaultHostMemMiB: 2048,
	})
	if err != nil {
		t.Fatalf("create synthetic ordinary account: %v", err)
	}
	user.Status = identity.StatusApproved
	user, err = store.UpdateUser(ctx, "system", identity.StatusPending, user)
	if err != nil {
		t.Fatalf("approve synthetic ordinary account: %v", err)
	}
	tokenID := mustT24ID(t, domain.NewTokenID)
	expiresAt := time.Now().UTC().Add(2 * time.Hour)
	secretHash := sha256.Sum256([]byte("synthetic-t24-session-" + tokenID))
	if _, err := store.CreateToken(ctx, identity.Token{
		ID: tokenID, OwnerID: user.ID, Kind: identity.KindSession, SecretHash: secretHash[:], ExpiresAt: expiresAt,
	}); err != nil {
		t.Fatalf("create synthetic user session token: %v", err)
	}
	principal := identity.Principal{UserID: user.ID, Role: identity.RoleUser, Kind: identity.KindSession, TokenID: tokenID}
	return user, principal
}

func newT24TaskAuthorizer(store *postgres.Store) (*app.CredentialService, error) {
	audit, err := app.NewAuditService(store)
	if err != nil {
		return nil, err
	}
	return app.NewCredentialService(store, store, store, audit, app.CredentialOptions{
		SessionTTL: time.Hour, TicketTTL: time.Minute, LoginLimit: 2, LoginWindow: time.Minute,
	}, t24DefaultHostStub{})
}

func submitT24Task(t *testing.T, ctx context.Context, store *postgres.Store, ownerID string,
	principal identity.Principal, purpose, executionLocation string) app.TaskSubmissionResult {
	t.Helper()
	taskID := mustT24ID(t, domain.NewTaskID)
	messageID := mustT24ID(t, domain.NewMessageID)
	objective := "Synthetic T24 " + purpose
	expiresAt := time.Now().UTC().Add(2 * time.Hour)
	key := "t24-submit-" + purpose + "-" + taskID
	requestHash := sha256.Sum256([]byte(key))
	created, err := store.SubmitTask(ctx, app.TaskSubmission{
		Task: task.Task{ID: taskID, OwnerID: ownerID, InitiatorID: ownerID, ModelID: "t24-synthetic-model",
			ExecutionLocation: executionLocation, Objective: objective, Status: task.StatusQueued,
			Authorization: task.Authorization{Kind: string(identity.KindSession), TokenID: principal.TokenID, Version: 1,
				Scopes: []string{string(identity.ScopeTaskRead), string(identity.ScopeTaskSubmit)}, ExpiresAt: &expiresAt},
			Budget: task.Budget{ActiveSeconds: 1800, ToolCalls: 100, ModelTokens: 50_000}},
		Message:      conversationMessageForT24(messageID, ownerID, objective),
		InitialEvent: task.Event{Type: "task.status", Payload: []byte(`{"status":"queued"}`)},
		Idempotency:  app.IdempotencyRecord{OwnerID: ownerID, Operation: "submit-task", Key: key, RequestHash: requestHash[:]},
	})
	if err != nil {
		t.Fatalf("submit synthetic %s Task: %v", purpose, err)
	}
	return created
}

func conversationMessageForT24(id, ownerID, content string) conversation.Message {
	return conversation.Message{ID: id, OwnerID: ownerID, ActorID: ownerID, Role: conversation.RoleUser, Content: content}
}

func claimT24Task(t *testing.T, ctx context.Context, store *postgres.Store, taskID, worker string) task.Task {
	t.Helper()
	claimed, found, err := store.ClaimNextTask(ctx, worker, time.Minute)
	if err != nil || !found || claimed.ID != taskID {
		t.Fatalf("claim Task %s: claimed=%t task=%s err=%v", taskID, found, claimed.ID, err)
	}
	return claimed
}

func startT24Agent(t *testing.T, ctx context.Context, store *postgres.Store, claimed task.Task, agentID, sessionID string) app.AgentInstanceLease {
	t.Helper()
	key := make([]byte, 32)
	key[0] = 1
	authenticator, err := app.NewAgentStopAuthenticator("t24-agent-supervisor", key)
	if err != nil {
		t.Fatal(err)
	}
	service, err := app.NewAgentInstanceService(store, authenticator)
	if err != nil {
		t.Fatal(err)
	}
	nonceDigest := sha256.Sum256([]byte("T24 supervisor nonce\x00" + claimed.ID + "\x00" + agentID))
	nonce := append([]byte(nil), nonceDigest[:]...)
	lease, _, err := service.Start(ctx, app.AgentInstanceStart{
		Fence: app.AgentInstanceFence{TaskID: claimed.ID, OwnerID: claimed.OwnerID, InitiatorID: claimed.InitiatorID,
			AgentInstanceID: agentID, AgentSessionID: sessionID, SupervisorID: "t24-agent-supervisor",
			LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
			AuthorizationVersion: claimed.Authorization.Version, EngineVersion: "0.2.0-rc.2", ProfileVersion: "v1"},
		SupervisorNonce: nonce, LeaseDuration: 20 * time.Second,
	})
	if err != nil {
		t.Fatalf("start synthetic Agent instance through service: %v", err)
	}
	return lease
}

func seedT24ModelConnection(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO model_connections
(id,owner_id,name,base_url,model_name,api_key_cipher,checked_at,capability_text)
VALUES ('p1234567',NULL,'T24 synthetic execution','https://api.openai.com/v1','gpt-6-luna',
        decode(repeat('00',29),'hex'),clock_timestamp(),true)`); err != nil {
		t.Fatalf("create synthetic execution model connection: %v", err)
	}
}

func seedT24ExecutionModelResponse(t *testing.T, ctx context.Context, store *postgres.Store, pool *pgxpool.Pool,
	lease app.AgentInstanceFence) (app.TaskValidationReviewModel, []byte) {
	t.Helper()
	const connectionID, endpoint, configuredModel = "p1234567", "https://api.openai.com/v1", "gpt-6-luna"
	var connectionVersion time.Time
	if err := pool.QueryRow(ctx, `SELECT updated_at FROM model_connections WHERE id=$1`, connectionID).Scan(&connectionVersion); err != nil {
		t.Fatal(err)
	}
	checkpointDigest := sha256.Sum256([]byte("T24 synthetic execution checkpoint"))
	if _, err := pool.Exec(ctx, `UPDATE tasks SET model_id=$2,checkpoint_through_seq=0,checkpoint_digest=$3 WHERE id=$1`,
		lease.TaskID, connectionID, checkpointDigest[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_agent_sessions SET checkpoint_through_seq=0,checkpoint_digest=$3
WHERE task_id=$1 AND session_id=$2`, lease.TaskID, lease.AgentSessionID, checkpointDigest[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO task_agent_checkpoints
(task_id,owner_id,agent_instance_id,agent_generation,agent_session_id,agent_root_session_id,from_seq,through_seq,digest,ciphertext,
 engine_version,profile_version,auth_version,lease_version)
VALUES ($1,$2,$3,$4,$5,$5,0,0,$6,decode('01','hex'),$7,$8,$9,$10)`, lease.TaskID, lease.OwnerID,
		lease.AgentInstanceID, lease.AgentGeneration, lease.AgentSessionID, checkpointDigest[:],
		lease.EngineVersion, lease.ProfileVersion, lease.AuthorizationVersion, lease.LeaseVersion); err != nil {
		t.Fatal(err)
	}
	fence := app.ModelTaskFence{TaskID: lease.TaskID, OwnerID: lease.OwnerID, InitiatorID: lease.InitiatorID,
		LeaseOwner: lease.LeaseOwner, LeaseVersion: lease.LeaseVersion, AgentInstanceID: lease.AgentInstanceID,
		AgentGeneration: lease.AgentGeneration, AgentSessionID: lease.AgentSessionID, AgentRootSessionID: lease.AgentSessionID,
		AuthorizationVersion: lease.AuthorizationVersion, ThroughSequence: 0, EngineVersion: lease.EngineVersion,
		ProfileVersion: lease.ProfileVersion}
	callID, err := app.DSHModelCallID(fence.TaskID, fence.AgentSessionID, fence.ThroughSequence)
	if err != nil {
		t.Fatal(err)
	}
	requestDigest := sha256.Sum256([]byte("T24 synthetic execution model request"))
	reservation := app.ModelCallReservation{Source: app.ModelCallTask, Task: &fence, OwnerID: fence.InitiatorID,
		ModelID: connectionID, ProviderEndpoint: endpoint, ProviderModel: configuredModel, ConnectionVersion: connectionVersion,
		CallID: callID, RequestDigest: requestDigest[:], ReservedTokens: 128}
	if _, err := pool.Exec(ctx, `INSERT INTO model_account_budgets(owner_id,token_limit,max_concurrent) VALUES ($1,1000,3)
ON CONFLICT (owner_id) DO UPDATE SET token_limit=EXCLUDED.token_limit,max_concurrent=EXCLUDED.max_concurrent`, fence.InitiatorID); err != nil {
		t.Fatal(err)
	}
	if err := store.ReserveModelCall(ctx, reservation); err != nil {
		t.Fatalf("reserve synthetic execution model response: %v", err)
	}
	if err := store.BeginModelCallDispatch(ctx, reservation); err != nil {
		t.Fatalf("dispatch synthetic execution model response: %v", err)
	}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	response := app.ModelResponse{Text: "The synthetic main execution completed the verified result.", StopReason: "stop",
		Usage: app.ModelUsage{InputTokens: 8, OutputTokens: 5, Known: true}, ProviderReportedModel: configuredModel}
	stored, err := app.SealTaskModelResponse(sealer, reservation, response)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SettleModelCall(ctx, app.ModelCallSettlement{Source: app.ModelCallTask, OwnerID: reservation.OwnerID,
		CallID: reservation.CallID, Usage: response.Usage, ProviderReportedModel: response.ProviderReportedModel,
		TaskCall: &reservation, ResponseCiphertext: stored.Ciphertext, ResponseDigest: stored.Digest}); err != nil {
		t.Fatalf("settle synthetic execution model response: %v", err)
	}
	identity, ok := app.ResolveTaskValidationModelIdentity(endpoint, configuredModel, response.ProviderReportedModel)
	if !ok {
		t.Fatal("synthetic execution model is absent from the validation catalog")
	}
	return app.TaskValidationReviewModel{CallID: callID, ConnectionID: connectionID, ConnectionVersion: connectionVersion,
		Endpoint: endpoint, ConfiguredModel: configuredModel, ReportedModel: response.ProviderReportedModel, Identity: identity,
		ResponseDigest: stored.Digest, SessionID: fence.AgentSessionID, ThroughSequence: fence.ThroughSequence}, checkpointDigest[:]
}

func finishT24Task(t *testing.T, ctx context.Context, store *postgres.Store, pool *pgxpool.Pool, stepSealer *app.Sealer,
	claimed task.Task, lease app.AgentInstanceFence, checkpointDigest []byte, result string) (string, string) {
	t.Helper()
	stepID := mustT24ID(t, domain.NewStepID)
	stepRevision := int64(0)
	if claimed.CurrentRevision != nil {
		stepRevision = *claimed.CurrentRevision
	}
	stepCallID := "call_t24_source_web_read"
	requestDigest := sha256.Sum256([]byte("synthetic source read request"))
	contentDigest := sha256.Sum256([]byte(t24SourceContent))
	contentEvidence := &app.TaskStepContentEvidence{SHA256: hex.EncodeToString(contentDigest[:]), Preview: t24SourceContent}
	sourceLocation := app.TaskStepSourceLocation{Kind: "public_web_page", URI: "https://example.com/",
		State: "requested_uri_only", ContentSHA256: contentEvidence.SHA256}
	document := app.TaskStepDetailDocument{Object: "morde_web_read", Input: "Read a synthetic public source.",
		Result: "The synthetic page was read.", ContentEvidence: contentEvidence, SourceLocations: []app.TaskStepSourceLocation{sourceLocation}}
	plain, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	aad, err := json.Marshal(struct {
		OwnerID  string `json:"owner_id"`
		TaskID   string `json:"task_id"`
		StepID   string `json:"step_id"`
		Revision int64  `json:"task_revision"`
	}{claimed.OwnerID, claimed.ID, stepID, stepRevision})
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := stepSealer.SealWithAAD(plain, aad)
	if err != nil {
		t.Fatal(err)
	}
	detailDigest := sha256.Sum256(plain)
	sourceLocationID := t24TaskStepSourceLocationID(claimed.OwnerID, claimed.ID, stepID, stepRevision, stepCallID, sourceLocation)
	payload, err := json.Marshal(map[string]string{"status": string(task.StatusCompleted), "result": result})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.CommitTaskProgress(ctx, app.TaskProgress{
		TaskID: claimed.ID, LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
		Status: task.StatusCompleted, CurrentStep: stepID, Result: result, Usage: task.Usage{ActiveSeconds: 1, ToolCalls: 1},
		AgentCompletionFence: &app.TaskAgentCompletionFence{AgentSessionID: lease.AgentSessionID, AgentInstanceID: lease.AgentInstanceID,
			AgentGeneration: lease.AgentGeneration, AuthorizationVersion: lease.AuthorizationVersion,
			CheckpointThroughSequence: 0, CheckpointDigest: append([]byte(nil), checkpointDigest...)},
		Steps: []task.Step{{ID: stepID, TaskID: claimed.ID, Sequence: 1, Kind: "tool", Status: task.StepSucceeded,
			Title: "Read synthetic source", Summary: "The synthetic source was read.", AgentSessionID: lease.AgentSessionID,
			TaskRevision: &stepRevision, ToolCallKey: stepCallID, ToolName: "morde_web_read", RequestDigest: requestDigest[:],
			Phase: "succeeded", DetailState: "available"}},
		PublishResultMessage: true, Event: task.Event{TaskID: claimed.ID, Type: "task.result", Payload: payload},
	})
	if err != nil {
		t.Fatalf("complete and publish synthetic source Task: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO task_step_details
(task_id,owner_id,step_id,task_revision,payload_ciphertext,payload_sha256,payload_size_bytes,content_evidence_sha256)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, claimed.ID, claimed.OwnerID, stepID, stepRevision,
		ciphertext, detailDigest[:], int32(len(plain)), contentDigest[:]); err != nil {
		t.Fatalf("persist encrypted synthetic source step detail: %v", err)
	}
	return stepID, sourceLocationID
}

func seedT24PassReview(t *testing.T, ctx context.Context, pool *pgxpool.Pool, details app.TaskDetails,
	sourceStepID, sourceLocationID, executionModelCallID, result string) {
	t.Helper()
	if details.Task.CurrentRevision == nil || details.AssistantMessage == nil || details.AssistantMessage.ResultEventSequence == nil {
		t.Fatal("published source Task is missing its revision or result message identity")
	}
	revision, sequence := *details.Task.CurrentRevision, *details.AssistantMessage.ResultEventSequence
	digest := sha256.Sum256([]byte(result))
	sourceContentDigest := sha256.Sum256([]byte(t24SourceContent))
	encoded, err := json.Marshal(app.TaskValidationEvidenceRecord{
		TaskRevision: revision, EventSequence: sequence, ResultSHA256: hex.EncodeToString(digest[:]),
		SourceLocations: []app.TaskStepSourceLocation{{
			ID: sourceLocationID, Kind: "public_web_page", URI: "https://example.com/",
			State: "requested_uri_only", ContentSHA256: hex.EncodeToString(sourceContentDigest[:]),
		}},
		Claims: []app.TaskValidationEvidenceClaimRecord{{
			ID: "c1", StartByte: int32(len("Synthetic verified method: ")), EndByte: int32(len(result)),
			EvidenceRefs: []app.TaskValidationEvidenceRefRecord{{Kind: app.TaskValidationEvidenceAction,
				ID: sourceStepID, TaskRevision: revision, Sequence: 1}},
			SourceLocationState: app.TaskValidationSourceLocationsMapped, SourceLocationIDs: []string{sourceLocationID},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_events SET payload=payload||jsonb_build_object('validation_evidence',$3::jsonb)
WHERE task_id=$1 AND sequence=$2 AND event_type='task.result'`, details.Task.ID, sequence, string(encoded)); err != nil {
		t.Fatalf("attach synthetic validation evidence: %v", err)
	}
	command, err := pool.Exec(ctx, `UPDATE task_validation_reviews
SET state='reviewed',validation_state='PASS',execution_model_call_id=$2,
    reviewer_session_id='t24_synthetic_reviewer',execution_model_id='paaaaaaa',execution_connection_version=clock_timestamp(),
    execution_endpoint='http://fixture',execution_configured_model='t24-execution',execution_reported_model='t24-execution',
    execution_model_family='t24-execution-family',execution_catalog_version='t24-v1',
    reviewer_model_id='pbbbbbbb',reviewer_connection_version=clock_timestamp(),reviewer_endpoint='http://fixture',
    reviewer_configured_model='t24-reviewer',reviewer_reported_model='t24-reviewer',
    reviewer_model_family='t24-reviewer-family',reviewer_catalog_version='t24-v1',review_report='{}'::jsonb,
    reviewed_at=clock_timestamp()
WHERE task_id=$1 AND task_revision=$3 AND result_event_sequence=$4 AND result_sha256=$5`, details.Task.ID,
		executionModelCallID, revision, sequence, digest[:])
	if err != nil || command.RowsAffected() != 1 {
		t.Fatalf("mark only the synthetic source result PASS: affected=%d err=%v", command.RowsAffected(), err)
	}
}

func newT24SkillReadBroker(t *testing.T, store *postgres.Store, personalData *app.PersonalMutationService) *app.CloudDSHToolBroker {
	t.Helper()
	personalSync, err := app.NewPersonalSyncService(store, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	goals, err := app.NewGoalService(personalData, store)
	if err != nil {
		t.Fatal(err)
	}
	quota, err := app.NewPersonalDataQuotaService(store)
	if err != nil {
		t.Fatal(err)
	}
	attachments, err := app.NewPersonalAttachmentService(store, quota)
	if err != nil {
		t.Fatal(err)
	}
	capture, err := app.NewRecordCaptureService(store)
	if err != nil {
		t.Fatal(err)
	}
	broker, err := app.NewCloudDSHToolBrokerWithPersonalData(store, &app.RuntimeToolExecutor{}, nil, nil,
		capture, personalData, personalSync, goals, attachments, nil)
	if err != nil {
		t.Fatalf("create real DSH tool broker with isolated services: %v", err)
	}
	return broker
}

func applyT24CandidateMutation(t *testing.T, ctx context.Context, service *app.PersonalMutationService,
	principal identity.Principal, candidate personal.Object, baseRevision int64, mutationID string,
	body personal.SkillCandidateBody) int64 {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := service.ApplyPersonalMutation(ctx, principal, app.PersonalMutationCommand{
		MutationID: mutationID, ObjectType: personal.ObjectTypeSkillCandidate, ObjectID: candidate.ObjectID,
		BaseRevision: baseRevision, Body: encoded,
	})
	if err != nil {
		t.Fatalf("apply user Skill candidate mutation %s: %v", mutationID, err)
	}
	return receipt.ResultRevision
}

func readT24Skill(t *testing.T, ctx context.Context, broker *app.CloudDSHToolBroker, claimed task.Task,
	skillID, callID string, wantSuccess bool) {
	t.Helper()
	result, err := broker.Execute(ctx, claimed, app.ModelToolCall{CallID: callID, Name: "nanomuse_skill_read",
		Arguments: `{"skill_id":"` + skillID + `"}`})
	if wantSuccess {
		if err != nil || result.Status != app.AgentToolSucceeded {
			t.Fatalf("Broker nanomuse_skill_read for %s: result=%+v err=%v", skillID, result, err)
		}
		var output struct {
			SkillID string `json:"skill_id"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal([]byte(result.Output), &output); err != nil || output.SkillID != skillID || output.Content != t24SkillContent {
			t.Fatalf("Broker returned unexpected personal Skill: output=%+v err=%v", output, err)
		}
		return
	}
	if domain.CodeOf(err) != domain.CodeForbidden || result.Status == app.AgentToolSucceeded {
		t.Fatalf("Broker nanomuse_skill_read after access/source loss: result=%+v err=%v; want forbidden", result, err)
	}
}

func decodeT24SkillCandidate(t *testing.T, value personal.Object) personal.SkillCandidateBody {
	t.Helper()
	var body personal.SkillCandidateBody
	if err := json.Unmarshal(value.Body, &body); err != nil {
		t.Fatalf("decode stored Skill candidate: %v", err)
	}
	return body
}

func t24ResultSHA256(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func t24TaskStepSourceLocationID(ownerID, taskID, stepID string, revision int64, callID string,
	source app.TaskStepSourceLocation) string {
	source.ID = ""
	encoded, err := json.Marshal(struct {
		OwnerID  string                     `json:"owner_id"`
		TaskID   string                     `json:"task_id"`
		StepID   string                     `json:"step_id"`
		Revision int64                      `json:"task_revision"`
		CallID   string                     `json:"call_id"`
		Source   app.TaskStepSourceLocation `json:"source"`
	}{ownerID, taskID, stepID, revision, callID, source})
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(append([]byte("morde-task-step-source-location-v1\x00"), encoded...))
	return "src_" + hex.EncodeToString(digest[:16])
}

func mustT24ID(t *testing.T, generate func() (string, error)) string {
	t.Helper()
	value, err := generate()
	if err != nil {
		t.Fatal(err)
	}
	return value
}

type t24ConfiguredModels struct{}

func (t24ConfiguredModels) IsConfiguredModel(context.Context, string, string) (bool, error) {
	return true, nil
}

type t24DefaultHostStub struct{}

func (t24DefaultHostStub) EnsureDefaultStopped(context.Context, identity.User) (host.Host, bool, error) {
	return host.Host{}, false, nil
}
