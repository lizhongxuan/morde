package postgres

import (
	"context"
	"crypto/sha256"
	"sync"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
)

func taskBudgetRevisionPolicy(maxIncrease int64) app.TaskBudgetRevisionPolicy {
	exploration := task.Budget{ActiveSeconds: 30, ToolCalls: 3, ModelTokens: 1_000}
	return app.TaskBudgetRevisionPolicy{
		Enabled: true, Version: app.TaskBudgetRevisionPolicyVersionV1, SafetyMarginBasisPoints: 1_000,
		MaxSingleIncrease: task.Budget{ActiveSeconds: 3_600, ToolCalls: 1_000, ModelTokens: maxIncrease},
		ExplorationBudget: &exploration,
	}
}

func configureTaskBudgetRevisionScope(t *testing.T, fixture routeActionsTestFixture, fence app.ModelTaskFence,
	allocation task.Budget, tokenHardLimit *int64) {
	t.Helper()
	var hardLimit any
	if tokenHardLimit != nil {
		hardLimit = *tokenHardLimit
	}
	if _, err := fixture.store.pool.Exec(context.Background(), `UPDATE tasks
SET budget_active_seconds=$2,budget_tool_calls=$3,budget_model_tokens=$4
WHERE id=$1 AND owner_id=$5`, fence.TaskID, allocation.ActiveSeconds, allocation.ToolCalls,
		allocation.ModelTokens, fixture.ownerID); err != nil {
		t.Fatalf("set Task revision test allocation: %v", err)
	}
	if _, err := fixture.store.pool.Exec(context.Background(), `UPDATE task_budget_scopes
SET contract_version=1,policy_version='morde.auto_renew.v1',budget_version=1,
 initial_budget_active_seconds=$2,initial_budget_tool_calls=$3,initial_budget_model_tokens=$4,
 hard_limit_model_tokens=$5
WHERE task_id=$1 AND owner_id=$6`, fence.TaskID, allocation.ActiveSeconds, allocation.ToolCalls,
		allocation.ModelTokens, hardLimit, fixture.ownerID); err != nil {
		t.Fatalf("enable Task automatic budget revision: %v", err)
	}
}

func taskBudgetRevisionCommand(t *testing.T, fixture routeActionsTestFixture, fence app.ModelTaskFence,
	tag string, expectedVersion int64, nextStepTokens int64, workItemVersions ...app.TaskBudgetRevisionWorkItemVersion) app.TaskBudgetRevisionCommand {
	t.Helper()
	// New routed Tasks in the shared fixture start at revision zero. The
	// revision contract under test is positive, so seed the matching Task and
	// root-session revision before constructing a valid command.
	if _, err := fixture.store.pool.Exec(context.Background(), `UPDATE tasks SET current_revision=1,desired_revision=1 WHERE id=$1`, fence.TaskID); err != nil {
		t.Fatalf("seed Task revision fence: %v", err)
	}
	if _, err := fixture.store.pool.Exec(context.Background(), `UPDATE task_agent_sessions SET task_revision=1
WHERE task_id=$1 AND owner_id=$2 AND session_id=$3`, fence.TaskID, fence.OwnerID, fence.AgentSessionID); err != nil {
		t.Fatalf("seed root Agent session revision fence: %v", err)
	}
	rootSessionID := fence.AgentRootSessionID
	if rootSessionID == "" {
		rootSessionID = fence.AgentSessionID
	}
	var digest []byte
	if err := fixture.store.pool.QueryRow(context.Background(), `SELECT digest FROM task_agent_checkpoints
WHERE task_id=$1 AND owner_id=$2 AND agent_session_id=$3 AND through_seq=$4`,
		fence.TaskID, fence.OwnerID, rootSessionID, fence.ThroughSequence).Scan(&digest); err != nil {
		t.Fatalf("read Task root checkpoint digest: %v", err)
	}
	checkpointDigest := append([]byte(nil), digest...)
	command := app.TaskBudgetRevisionCommand{
		Fence: app.AgentCheckpointFence{
			TaskID: fence.TaskID, OwnerID: fence.OwnerID, InitiatorID: fence.InitiatorID,
			AgentInstanceID: fence.AgentInstanceID, AgentGeneration: fence.AgentGeneration,
			AgentSessionID: fence.AgentSessionID, AgentRootSessionID: rootSessionID,
			AuthorizationVersion: fence.AuthorizationVersion, LeaseOwner: fence.LeaseOwner,
			LeaseVersion: fence.LeaseVersion, EngineVersion: fence.EngineVersion, ProfileVersion: fence.ProfileVersion,
		},
		TaskRevision: maxInt64(fence.TaskRevision, 1), ExpectedBudgetVersion: expectedVersion,
		CheckpointThroughSequence: fence.ThroughSequence, CheckpointDigest: checkpointDigest,
		TriggerID:      "revision-trigger-" + tag,
		IdempotencyKey: "revision-idempotency-" + tag + "-" + fence.TaskID,
		Decision:       app.TaskBudgetRevisionContinue, Reason: app.TaskBudgetRevisionReasonProgress,
		NextStepMinimum: &task.Budget{ActiveSeconds: 1, ToolCalls: 1, ModelTokens: nextStepTokens},
		Evidence: []app.TaskBudgetEvidenceReference{{Kind: app.TaskBudgetEvidenceCheckpoint,
			ID: rootSessionID, SHA256: checkpointDigest}},
		WorkItemBudgetVersions: append([]app.TaskBudgetRevisionWorkItemVersion(nil), workItemVersions...),
	}
	if !validTaskBudgetRevisionStoreCommand(command) {
		t.Fatalf("built invalid Task budget revision command: task=%q task_revision=%d expected_version=%d lease=%q/%d agent=%q generation=%d session=%q root=%q auth=%d engine=%q profile=%q checkpoint=%d digest=%d evidence=%d",
			command.Fence.TaskID, command.TaskRevision, command.ExpectedBudgetVersion, command.Fence.LeaseOwner,
			command.Fence.LeaseVersion, command.Fence.AgentInstanceID, command.Fence.AgentGeneration,
			command.Fence.AgentSessionID, command.Fence.AgentRootSessionID, command.Fence.AuthorizationVersion,
			command.Fence.EngineVersion, command.Fence.ProfileVersion, command.CheckpointThroughSequence,
			len(command.CheckpointDigest), len(command.Evidence))
	}
	return command
}

func createRevisionTaskFence(t *testing.T, fixture routeActionsTestFixture, projectID, tag string) app.ModelTaskFence {
	t.Helper()
	store, ctx := fixture.store, context.Background()
	conversation := createMainConversationForTest(t, store, fixture.ownerID)
	if _, err := store.pool.Exec(ctx, `UPDATE conversations SET project_id=$2 WHERE id=$1`, conversation.ID, projectID); err != nil {
		t.Fatalf("attach revision Task conversation to project: %v", err)
	}
	claim := fixture.receiveInConversation(t, conversation.ID, "revision-task-client-"+tag,
		"start budget revision fixture Task "+tag, app.ConversationRoutingInput{ProjectID: projectID})
	snapshot, err := store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatalf("load revision Task route: %v", err)
	}
	snapshot.Context.ModelID = "p1234567"
	if err := store.ApplyConversationRoute(ctx, claim, snapshot, app.ConversationRouteDecision{Action: app.ConversationRouteNew}); err != nil {
		t.Fatalf("route revision fixture Task: %v", err)
	}
	var taskID string
	if err := store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, claim.Message.ID).Scan(&taskID); err != nil {
		t.Fatalf("read revision fixture Task ID: %v", err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "revision-worker-"+tag, time.Minute)
	if err != nil || !found || claimed.ID != taskID || claimed.CurrentRevision == nil {
		t.Fatalf("claim revision fixture Task %q: id=%q found=%t err=%v", tag, claimed.ID, found, err)
	}
	agentID, sessionID := "revision-agent-"+tag, "revision-session-"+tag
	digest := sha256.Sum256([]byte("revision checkpoint " + tag))
	if _, err := store.pool.Exec(ctx, `UPDATE tasks SET project_id=$2,budget_model_tokens=50000,
agent_instance_id=$3,agent_generation=1,agent_session_id=$4,agent_engine_version='engine',
agent_profile_version='profile',checkpoint_through_seq=0,checkpoint_digest=$5 WHERE id=$1`,
		taskID, projectID, agentID, sessionID, digest[:]); err != nil {
		t.Fatalf("initialize revision fixture Task checkpoint: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO task_agent_sessions
(task_id,owner_id,session_id,checkpoint_through_seq,checkpoint_digest)
VALUES ($1,$2,$3,0,$4)`, taskID, fixture.ownerID, sessionID, digest[:]); err != nil {
		t.Fatalf("create revision fixture Agent session: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO task_agent_instances
(task_id,owner_id,agent_instance_id,agent_generation,agent_session_id,engine_version,profile_version,supervisor_id,
 stop_nonce_digest,lease_owner,lease_version,auth_version,initial_lease_ms,lease_expires_at,state)
VALUES ($1,$2,$3,1,$4,'engine','profile',$5,$6,$7,$8,1,30000,clock_timestamp()+interval '30 seconds','active')`,
		taskID, fixture.ownerID, agentID, sessionID, "revision-supervisor-"+tag, make([]byte, 32), claimed.Lease.Owner,
		claimed.Lease.Version); err != nil {
		t.Fatalf("create revision fixture Agent instance: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO task_agent_checkpoints
(task_id,owner_id,agent_instance_id,agent_generation,agent_session_id,agent_root_session_id,
 from_seq,through_seq,digest,ciphertext,engine_version,profile_version,auth_version,lease_version)
VALUES ($1,$2,$3,1,$4,$4,0,0,$5,decode('01','hex'),'engine','profile',1,$6)`,
		taskID, fixture.ownerID, agentID, sessionID, digest[:], claimed.Lease.Version); err != nil {
		t.Fatalf("persist revision fixture checkpoint: %v", err)
	}
	return app.ModelTaskFence{TaskID: taskID, OwnerID: fixture.ownerID, InitiatorID: fixture.ownerID,
		TaskRevision: *claimed.CurrentRevision, LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version,
		AgentInstanceID: agentID, AgentGeneration: 1, AgentSessionID: sessionID, AgentRootSessionID: sessionID,
		AuthorizationVersion: 1, ThroughSequence: 0, EngineVersion: "engine", ProfileVersion: "profile"}
}

func taskBudgetRevisionState(t *testing.T, fixture routeActionsTestFixture, taskID string) (task.Budget, int64, int) {
	t.Helper()
	var allocation task.Budget
	var version int64
	var revisions int
	err := fixture.store.pool.QueryRow(context.Background(), `SELECT t.budget_active_seconds,t.budget_tool_calls,
t.budget_model_tokens,scope.budget_version,
(SELECT count(*) FROM task_budget_revisions revision WHERE revision.task_id=t.id)
FROM tasks t JOIN task_budget_scopes scope ON scope.task_id=t.id AND scope.owner_id=t.owner_id
WHERE t.id=$1`, taskID).Scan(&allocation.ActiveSeconds, &allocation.ToolCalls, &allocation.ModelTokens,
		&version, &revisions)
	if err != nil {
		t.Fatalf("read Task budget revision state: %v", err)
	}
	return allocation, version, revisions
}

func TestPostgresTaskBudgetRevisionPersistsReplayAndProjectEvidence(t *testing.T) {
	fixture, projectID, fence := newProjectBudgetTaskFixture(t, "task budget revision apply", 100_000_000, 100_000_000)
	configureTaskBudgetRevisionScope(t, fixture, fence, task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 1_000}, nil)
	command := taskBudgetRevisionCommand(t, fixture, fence, "apply", 1, 1_000)
	decisionReserve := app.TaskBudgetDecisionResources{ActiveSeconds: 20, ToolCalls: 2, ModelTokens: 100}
	decisionReserveDigest := sha256.Sum256([]byte("initial Task decision reserve"))
	if _, err := fixture.store.pool.Exec(context.Background(), `INSERT INTO task_budget_decision_reservations
(task_id,owner_id,work_chain_id,task_revision,contract_version,policy_version,budget_version,
 reserved_active_seconds,reserved_tool_calls,reserved_model_tokens,idempotency_key,request_digest)
VALUES ($1,$2,'task:'||$1,$3,1,'morde.auto_renew.v1',1,$4,$5,$6,'budget-reserve-v1-1',$7)`,
		fence.TaskID, fence.OwnerID, command.TaskRevision, decisionReserve.ActiveSeconds, decisionReserve.ToolCalls,
		decisionReserve.ModelTokens, decisionReserveDigest[:]); err != nil {
		t.Fatalf("seed Task decision reserve: %v", err)
	}
	policy := taskBudgetRevisionPolicy(100_000)

	result, err := fixture.store.ApplyTaskBudgetRevision(context.Background(), command, policy)
	if err != nil {
		t.Fatalf("apply Task budget revision: %v", err)
	}
	if !result.Applied || result.NeedsReplan || result.BudgetVersion != 2 || result.Increase.ModelTokens <= 0 {
		t.Fatalf("revision result = %+v; want applied token increase at version 2", result)
	}
	allocation, version, revisions := taskBudgetRevisionState(t, fixture, fence.TaskID)
	if allocation != result.Allocation || version != 2 || revisions != 1 {
		t.Fatalf("persisted Task budget allocation/version/revisions = %+v/%d/%d, result=%+v",
			allocation, version, revisions, result)
	}
	var reserveActive, reserveTools, reserveTokens int64
	var reserveVersion int64
	if err := fixture.store.pool.QueryRow(context.Background(), `SELECT reserved_active_seconds,reserved_tool_calls,
reserved_model_tokens,budget_version FROM task_budget_decision_reservations WHERE task_id=$1 AND budget_version=2`,
		fence.TaskID).Scan(&reserveActive, &reserveTools, &reserveTokens, &reserveVersion); err != nil {
		t.Fatalf("read carried decision reserve: %v", err)
	}
	if reserveVersion != 2 || (app.TaskBudgetDecisionResources{ActiveSeconds: reserveActive, ToolCalls: reserveTools,
		ModelTokens: reserveTokens}) != decisionReserve {
		t.Fatalf("decision reserve did not carry into version 2: active=%d tools=%d tokens=%d version=%d",
			reserveActive, reserveTools, reserveTokens, reserveVersion)
	}
	var evidenceRows, projectRows int
	if err := fixture.store.pool.QueryRow(context.Background(), `SELECT count(*) FROM task_budget_revision_evidence
WHERE task_id=$1 AND budget_version_after=2`, fence.TaskID).Scan(&evidenceRows); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.pool.QueryRow(context.Background(), `SELECT count(*) FROM task_budget_revision_projects
WHERE task_id=$1 AND budget_version_after=2 AND project_id=$2 AND project_budget_version IS NOT NULL
AND currency='USD' AND available_micros>0`, fence.TaskID, projectID).Scan(&projectRows); err != nil {
		t.Fatal(err)
	}
	if evidenceRows != 1 || projectRows != 1 {
		t.Fatalf("persisted revision evidence/project snapshots = %d/%d; want 1/1", evidenceRows, projectRows)
	}
	if _, err := fixture.store.pool.Exec(context.Background(), `UPDATE tasks
SET usage_model_tokens=1500,updated_at=clock_timestamp() WHERE id=$1`, fence.TaskID); err != nil {
		t.Fatalf("record post-revision Task token consumption: %v", err)
	}
	secondCommand := taskBudgetRevisionCommand(t, fixture, fence, "second", 2, 1_000)
	secondResult, err := fixture.store.ApplyTaskBudgetRevision(context.Background(), secondCommand, policy)
	if err != nil || !secondResult.Applied || secondResult.BudgetVersion != 3 ||
		secondResult.Allocation.ModelTokens <= result.Allocation.ModelTokens {
		t.Fatalf("second Task renewal = %+v err=%v; want version 3 and increased allocation", secondResult, err)
	}
	if err := fixture.store.pool.QueryRow(context.Background(), `SELECT reserved_active_seconds,reserved_tool_calls,
reserved_model_tokens,budget_version FROM task_budget_decision_reservations WHERE task_id=$1 AND budget_version=3`,
		fence.TaskID).Scan(&reserveActive, &reserveTools, &reserveTokens, &reserveVersion); err != nil {
		t.Fatalf("read second carried decision reserve: %v", err)
	}
	if reserveVersion != 3 || (app.TaskBudgetDecisionResources{ActiveSeconds: reserveActive, ToolCalls: reserveTools,
		ModelTokens: reserveTokens}) != decisionReserve {
		t.Fatalf("decision reserve did not carry into version 3: active=%d tools=%d tokens=%d version=%d",
			reserveActive, reserveTools, reserveTokens, reserveVersion)
	}
	var recentTokens, usedTokens int64
	if err := fixture.store.pool.QueryRow(context.Background(), `SELECT recent_model_tokens,used_model_tokens
FROM task_budget_revisions WHERE task_id=$1 AND budget_version_after=3`, fence.TaskID).Scan(&recentTokens, &usedTokens); err != nil {
		t.Fatal(err)
	}
	if recentTokens != 1_500 || usedTokens != 1_500 {
		t.Fatalf("second revision did not use post-prior-revision consumption: recent/used=%d/%d", recentTokens, usedTokens)
	}

	replayed, err := fixture.store.ApplyTaskBudgetRevision(context.Background(), command, policy)
	if err != nil || !replayed.Applied || replayed.BudgetVersion != result.BudgetVersion ||
		replayed.Allocation != result.Allocation || replayed.Increase != result.Increase {
		t.Fatalf("same-digest replay = %+v err=%v; want original result %+v", replayed, err, result)
	}
	changed := command
	changed.Reason = app.TaskBudgetRevisionReasonNewEvidence
	if _, err := fixture.store.ApplyTaskBudgetRevision(context.Background(), changed, policy); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("changed digest reused idempotency key: %v; want conflict", err)
	}
	reusedTrigger := command
	reusedTrigger.IdempotencyKey += "-different"
	if _, err := fixture.store.ApplyTaskBudgetRevision(context.Background(), reusedTrigger, policy); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("reused trigger with a new key: %v; want conflict", err)
	}
	var tokenID string
	if err := fixture.store.pool.QueryRow(context.Background(), `SELECT auth_token_id FROM tasks WHERE id=$1`, fence.TaskID).Scan(&tokenID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.store.pool.Exec(context.Background(), `UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`, tokenID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.store.ApplyTaskBudgetRevision(context.Background(), command, policy); err == nil {
		t.Fatal("revoked Task credential allowed a previously successful command to replay")
	}
	if _, currentVersion, currentRevisions := taskBudgetRevisionState(t, fixture, fence.TaskID); currentVersion != 3 || currentRevisions != 2 {
		t.Fatalf("idempotent/conflicting calls changed budget version/revisions: %d/%d", currentVersion, currentRevisions)
	}
}

func TestPostgresTaskBudgetRevisionFailsClosedWithoutMutation(t *testing.T) {
	fixture, projectID, _ := newProjectBudgetTaskFixture(t, "task budget revision fences", 100_000_000, 100_000_000)
	store := fixture.store
	makeTask := func(name string, configure bool) app.ModelTaskFence {
		fence := createRevisionTaskFence(t, fixture, projectID, name)
		if configure {
			configureTaskBudgetRevisionScope(t, fixture, fence, task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 1_000}, nil)
		}
		return fence
	}
	policy := taskBudgetRevisionPolicy(100_000)

	assertRejectedWithoutMutation := func(name string, fence app.ModelTaskFence, mutate func(*testing.T)) {
		t.Run(name, func(t *testing.T) {
			if mutate != nil {
				mutate(t)
			}
			command := taskBudgetRevisionCommand(t, fixture, fence, name, 1, 1_000)
			beforeAllocation, beforeVersion, beforeRows := taskBudgetRevisionState(t, fixture, fence.TaskID)
			if _, err := store.ApplyTaskBudgetRevision(context.Background(), command, policy); err == nil {
				t.Fatal("invalid Task budget revision was accepted")
			}
			afterAllocation, afterVersion, afterRows := taskBudgetRevisionState(t, fixture, fence.TaskID)
			if afterAllocation != beforeAllocation || afterVersion != beforeVersion || afterRows != beforeRows {
				t.Fatalf("rejected revision mutated allocation/version/audit rows: before=%+v/%d/%d after=%+v/%d/%d",
					beforeAllocation, beforeVersion, beforeRows, afterAllocation, afterVersion, afterRows)
			}
		})
	}
	assertStateUnchanged := func(name, taskID string, beforeAllocation task.Budget, beforeVersion int64, beforeRows int) {
		t.Helper()
		afterAllocation, afterVersion, afterRows := taskBudgetRevisionState(t, fixture, taskID)
		if afterAllocation != beforeAllocation || afterVersion != beforeVersion || afterRows != beforeRows {
			t.Fatalf("%s replan mutated budget: before=%+v/%d/%d after=%+v/%d/%d",
				name, beforeAllocation, beforeVersion, beforeRows, afterAllocation, afterVersion, afterRows)
		}
	}

	v0Fence := makeTask("v0", false)
	assertRejectedWithoutMutation("contract_v0", v0Fence, nil)

	terminalFence := makeTask("terminal", true)
	assertRejectedWithoutMutation("terminal_task", terminalFence, func(t *testing.T) {
		if _, err := store.pool.Exec(context.Background(), `UPDATE tasks SET status='completed' WHERE id=$1`, terminalFence.TaskID); err != nil {
			t.Fatal(err)
		}
	})

	expiredFence := makeTask("expired", true)
	expiredReplayFence := makeTask("expired_replay", true)
	expiredReplayCommand := taskBudgetRevisionCommand(t, fixture, expiredReplayFence, "expired-replay", 1, 1_000)
	if result, err := store.ApplyTaskBudgetRevision(context.Background(), expiredReplayCommand, policy); err != nil || !result.Applied {
		t.Fatalf("prepare expired-lease replay result = %+v err=%v", result, err)
	}

	staleFence := makeTask("stale", true)
	staleDigest := sha256.Sum256([]byte("stale"))
	assertRejectedWithoutMutation("stale_root_checkpoint", staleFence, func(t *testing.T) {
		if _, err := store.pool.Exec(context.Background(), `UPDATE task_agent_sessions SET checkpoint_digest=$3
WHERE task_id=$1 AND session_id=$2`, staleFence.TaskID, staleFence.AgentRootSessionID, staleDigest[:]); err != nil {
			t.Fatal(err)
		}
	})

	maxFence := makeTask("system_max", true)
	if _, err := store.pool.Exec(context.Background(), `UPDATE tasks SET budget_model_tokens=$2::integer,usage_model_tokens=$3::bigint WHERE id=$1`,
		maxFence.TaskID, task.MaxModelTokens, task.MaxModelTokens); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(context.Background(), `UPDATE task_budget_scopes SET initial_budget_model_tokens=$2 WHERE task_id=$1`,
		maxFence.TaskID, task.MaxModelTokens); err != nil {
		t.Fatal(err)
	}
	maxCommand := taskBudgetRevisionCommand(t, fixture, maxFence, "system-max", 1, 1_000)
	beforeAllocation, beforeVersion, beforeRows := taskBudgetRevisionState(t, fixture, maxFence.TaskID)
	maxResult, err := store.ApplyTaskBudgetRevision(context.Background(), maxCommand, policy)
	if err != nil || !maxResult.NeedsReplan || maxResult.ReasonCode != app.TaskBudgetRevisionReasonSystemLimitInsufficient {
		t.Fatalf("system maximum decision = %+v err=%v; want system-limit replan", maxResult, err)
	}
	assertStateUnchanged("system maximum", maxFence.TaskID, beforeAllocation, beforeVersion, beforeRows)

	limitFence := makeTask("hard_limit", true)
	if _, err := store.pool.Exec(context.Background(), `UPDATE task_budget_scopes SET hard_limit_model_tokens=1000 WHERE task_id=$1`, limitFence.TaskID); err != nil {
		t.Fatal(err)
	}
	limitCommand := taskBudgetRevisionCommand(t, fixture, limitFence, "hard-limit", 1, 1_000)
	limitResult, err := store.ApplyTaskBudgetRevision(context.Background(), limitCommand, policy)
	if err != nil || !limitResult.NeedsReplan || limitResult.ReasonCode != app.TaskBudgetRevisionReasonHardLimitInsufficient {
		t.Fatalf("hard limit decision = %+v err=%v; want hard-limit replan", limitResult, err)
	}
	limitAllocation, limitVersion, limitRows := taskBudgetRevisionState(t, fixture, limitFence.TaskID)
	assertStateUnchanged("hard limit", limitFence.TaskID, limitAllocation, limitVersion, limitRows)

	maxIncreaseFence := makeTask("max_increase", true)
	maxIncreaseCommand := taskBudgetRevisionCommand(t, fixture, maxIncreaseFence, "max-increase", 1, 1_000)
	maxIncreaseResult, err := store.ApplyTaskBudgetRevision(context.Background(), maxIncreaseCommand, taskBudgetRevisionPolicy(1))
	if err != nil || !maxIncreaseResult.NeedsReplan || maxIncreaseResult.ReasonCode != app.TaskBudgetRevisionReasonSingleIncreaseInsufficient {
		t.Fatalf("single-increase decision = %+v err=%v; want max-increase replan", maxIncreaseResult, err)
	}
	maxIncreaseAllocation, maxIncreaseVersion, maxIncreaseRows := taskBudgetRevisionState(t, fixture, maxIncreaseFence.TaskID)
	assertStateUnchanged("single-increase maximum", maxIncreaseFence.TaskID,
		maxIncreaseAllocation, maxIncreaseVersion, maxIncreaseRows)

	nullFence := makeTask("null_tokens", true)
	if _, err := store.pool.Exec(context.Background(), `UPDATE tasks SET usage_model_tokens=NULL WHERE id=$1`, nullFence.TaskID); err != nil {
		t.Fatal(err)
	}
	nullCommand := taskBudgetRevisionCommand(t, fixture, nullFence, "null-tokens", 1, 1_000)
	if _, err := store.ApplyTaskBudgetRevision(context.Background(), nullCommand, policy); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("NULL model-token projection returned %v; want fail-closed invalid state", err)
	}

	unknownFence := makeTask("unknown_tokens", true)
	if err := insertTaskBudgetLedgerCall(context.Background(), store.pool, fixture.ownerID, unknownFence.TaskID,
		"revision-unknown-usage", "unknown", 100, 0, 0, nil); err != nil {
		t.Fatalf("seed unknown Task model use: %v", err)
	}
	unknownCommand := taskBudgetRevisionCommand(t, fixture, unknownFence, "unknown-tokens", 1, 1_000)
	if _, err := store.ApplyTaskBudgetRevision(context.Background(), unknownCommand, policy); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("unknown model-token ledger returned %v; want fail-closed invalid state", err)
	}
	revokedFence := makeTask("revoked", true)

	assertRejectedWithoutMutation("expired_root_lease", expiredFence, func(t *testing.T) {
		if _, err := store.pool.Exec(context.Background(), `UPDATE tasks SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, expiredFence.TaskID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.pool.Exec(context.Background(), `UPDATE task_agent_instances SET lease_expires_at=clock_timestamp()-interval '1 second'
WHERE task_id=$1 AND agent_instance_id=$2`, expiredFence.TaskID, expiredFence.AgentInstanceID); err != nil {
			t.Fatal(err)
		}
	})
	if _, err := store.pool.Exec(context.Background(), `UPDATE tasks SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, expiredReplayFence.TaskID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.pool.Exec(context.Background(), `UPDATE task_agent_instances SET lease_expires_at=clock_timestamp()-interval '1 second'
WHERE task_id=$1 AND agent_instance_id=$2`, expiredReplayFence.TaskID, expiredReplayFence.AgentInstanceID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyTaskBudgetRevision(context.Background(), expiredReplayCommand, policy); err == nil {
		t.Fatal("expired root lease allowed a previously successful command to replay")
	}

	assertRejectedWithoutMutation("revoked_task_credential", revokedFence, func(t *testing.T) {
		var tokenID string
		if err := store.pool.QueryRow(context.Background(), `SELECT auth_token_id FROM tasks WHERE id=$1`, revokedFence.TaskID).Scan(&tokenID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.pool.Exec(context.Background(), `UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`, tokenID); err != nil {
			t.Fatal(err)
		}
	})
}

func TestPostgresTaskBudgetRevisionRejectsExhaustedAccountAndProjectWithoutMutation(t *testing.T) {
	fixture, projectID, fence := newProjectBudgetTaskFixture(t, "task budget revision capacity", 100_000_000, 100_000_000)
	configureTaskBudgetRevisionScope(t, fixture, fence, task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 1_000}, nil)
	policy := taskBudgetRevisionPolicy(100_000)
	assertUnchanged := func(name string) {
		t.Helper()
		allocation, version, revisions := taskBudgetRevisionState(t, fixture, fence.TaskID)
		if allocation != (task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 1_000}) || version != 1 || revisions != 0 {
			t.Fatalf("%s capacity rejection mutated Task allocation/version/revisions: %+v/%d/%d", name, allocation, version, revisions)
		}
	}

	t.Run("account", func(t *testing.T) {
		t.Cleanup(func() {
			if _, err := fixture.store.pool.Exec(context.Background(), `UPDATE model_account_budgets
SET token_limit=100000000 WHERE owner_id=$1`, fixture.ownerID); err != nil {
				t.Errorf("restore model account capacity: %v", err)
			}
		})
		if _, err := fixture.store.pool.Exec(context.Background(), `UPDATE model_account_budgets
SET token_limit=1 WHERE owner_id=$1`, fixture.ownerID); err != nil {
			t.Fatal(err)
		}
		command := taskBudgetRevisionCommand(t, fixture, fence, "account-capacity", 1, 1_000)
		result, err := fixture.store.ApplyTaskBudgetRevision(context.Background(), command, policy)
		if err != nil || !result.NeedsReplan || result.ReasonCode != "account_capacity_insufficient" {
			t.Fatalf("account capacity result = %+v err=%v; want account_capacity_insufficient", result, err)
		}
		assertUnchanged("account")
	})

	t.Run("project", func(t *testing.T) {
		if _, err := fixture.store.pool.Exec(context.Background(), `UPDATE project_budgets SET limit_micros=1
WHERE project_id=$1 AND version=1`, projectID); err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256([]byte("reserved project budget capacity"))
		if _, err := fixture.store.pool.Exec(context.Background(), `INSERT INTO project_budget_ledger
(project_id,source,call_id,actor_id,task_id,model_id,rate_provider,rate_model,rate_version,currency,
 input_micros_per_million,output_micros_per_million,reserved_input_tokens,reserved_output_tokens,
 reserved_micros,status,request_digest)
VALUES ($1,'task','revision-project-reserved',$2,$3,'p1234567','test','test-model',1,'USD',
 1000000,1,1,0,1,'reserved',$4)`, projectID, fixture.ownerID, fence.TaskID, digest[:]); err != nil {
			t.Fatalf("seed fully reserved project capacity: %v", err)
		}
		command := taskBudgetRevisionCommand(t, fixture, fence, "project-capacity", 1, 1_000)
		result, err := fixture.store.ApplyTaskBudgetRevision(context.Background(), command, policy)
		if err != nil || !result.NeedsReplan || result.ReasonCode != "project_capacity_insufficient" {
			t.Fatalf("project capacity result = %+v err=%v; want project_capacity_insufficient", result, err)
		}
		assertUnchanged("project")
	})
}

func TestPostgresTaskBudgetRevisionAggregatesSharedWorkItemBeyondTaskMaximum(t *testing.T) {
	fixture, projectID, fence := newProjectBudgetTaskFixture(t, "shared work-item revision", 100_000_000, 100_000_000)
	second := createRevisionTaskFence(t, fixture, projectID, "aggregate-second")
	itemID := createBudgetedWorkItemBindings(t, fixture.store, fixture.ownerID, projectID,
		[]string{fence.TaskID, second.TaskID}, 1_900_000_000)
	if _, err := fixture.store.pool.Exec(context.Background(), `UPDATE project_work_item_model_budgets
SET hard_limit_model_tokens=3800000000 WHERE project_id=$1 AND work_item_id=$2`, projectID, itemID); err != nil {
		t.Fatal(err)
	}
	configureTaskBudgetRevisionScope(t, fixture, fence, task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 1_000}, nil)
	if _, err := fixture.store.pool.Exec(context.Background(), `UPDATE tasks SET usage_model_tokens=$2 WHERE id=$1`, fence.TaskID, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.store.pool.Exec(context.Background(), `UPDATE tasks SET usage_model_tokens=$2 WHERE id=$1`, second.TaskID, task.MaxModelTokens); err != nil {
		t.Fatal(err)
	}
	command := taskBudgetRevisionCommand(t, fixture, fence, "shared-aggregate", 1, 1_000,
		app.TaskBudgetRevisionWorkItemVersion{ProjectID: projectID, WorkItemID: itemID, ExpectedVersion: 1})
	result, err := fixture.store.ApplyTaskBudgetRevision(context.Background(), command, taskBudgetRevisionPolicy(task.MaxModelTokens))
	if err != nil {
		t.Fatalf("revise Task and shared work-item budgets: %v", err)
	}
	if !result.Applied || result.NeedsReplan || len(result.WorkItems) != 1 || result.WorkItems[0].AllocatedTokensAfter <= task.MaxModelTokens {
		t.Fatalf("shared work-item revision = %+v; expected allocation above per-Task ceiling %d", result, task.MaxModelTokens)
	}
	if result.WorkItems[0].AllocatedTokensBefore != 1_900_000_000 || result.WorkItems[0].IncreaseTokens <= 0 ||
		result.WorkItems[0].BudgetVersionBefore != 1 || result.WorkItems[0].BudgetVersionAfter != 2 {
		t.Fatalf("shared work-item revision details = %+v", result.WorkItems[0])
	}
	var used, reserved, allocated int64
	var version int64
	if err := fixture.store.pool.QueryRow(context.Background(), `SELECT work_item_used_tokens,work_item_reserved_tokens,
allocated_model_tokens_after FROM task_budget_revision_work_items WHERE task_id=$1 AND budget_version_after=2`,
		fence.TaskID).Scan(&used, &reserved, &allocated); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.pool.QueryRow(context.Background(), `SELECT allocated_model_tokens,version
FROM project_work_item_model_budgets WHERE project_id=$1 AND work_item_id=$2`, projectID, itemID).Scan(&allocated, &version); err != nil {
		t.Fatal(err)
	}
	if used != task.MaxModelTokens+100 || reserved != 0 || allocated <= task.MaxModelTokens || version != 2 {
		t.Fatalf("shared work-item persisted aggregate/allocation/version = %d/%d/%d/%d", used, reserved, allocated, version)
	}
}

func TestPostgresTaskBudgetRevisionSupportsWorkItemOnlyIncrease(t *testing.T) {
	fixture, projectID, fence := newProjectBudgetTaskFixture(t, "work-item only revision", 100_000_000, 100_000_000)
	second := createRevisionTaskFence(t, fixture, projectID, "work-item-only-second")
	itemID := createBudgetedWorkItemBindings(t, fixture.store, fixture.ownerID, projectID,
		[]string{fence.TaskID, second.TaskID}, 1_000)
	if _, err := fixture.store.pool.Exec(context.Background(), `UPDATE project_work_item_model_budgets
SET hard_limit_model_tokens=10000 WHERE project_id=$1 AND work_item_id=$2`, projectID, itemID); err != nil {
		t.Fatal(err)
	}
	configureTaskBudgetRevisionScope(t, fixture, fence, task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 50_000}, nil)
	if _, err := fixture.store.pool.Exec(context.Background(), `UPDATE tasks SET usage_model_tokens=$2 WHERE id=$1`, fence.TaskID, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.store.pool.Exec(context.Background(), `UPDATE tasks SET usage_model_tokens=$2 WHERE id=$1`, second.TaskID, 5_000); err != nil {
		t.Fatal(err)
	}
	command := taskBudgetRevisionCommand(t, fixture, fence, "work-item-only", 1, 1_000,
		app.TaskBudgetRevisionWorkItemVersion{ProjectID: projectID, WorkItemID: itemID, ExpectedVersion: 1})
	beforeAllocation, _, _ := taskBudgetRevisionState(t, fixture, fence.TaskID)
	result, err := fixture.store.ApplyTaskBudgetRevision(context.Background(), command, taskBudgetRevisionPolicy(20_000))
	if err != nil {
		t.Fatalf("apply work-item-only renewal: %v", err)
	}
	if !result.Applied || result.NeedsReplan || result.Increase != (task.Budget{}) || len(result.WorkItems) != 1 || result.WorkItems[0].IncreaseTokens <= 0 {
		t.Fatalf("work-item-only revision result = %+v", result)
	}
	allocation, version, revisions := taskBudgetRevisionState(t, fixture, fence.TaskID)
	var workAllocation, workVersion int64
	var taskIncrease, taskBefore, taskAfter int64
	if err := fixture.store.pool.QueryRow(context.Background(), `SELECT allocated_model_tokens,version
FROM project_work_item_model_budgets WHERE project_id=$1 AND work_item_id=$2`, projectID, itemID).Scan(&workAllocation, &workVersion); err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.pool.QueryRow(context.Background(), `SELECT increase_model_tokens,
allocated_model_tokens_before,allocated_model_tokens_after FROM task_budget_revisions
WHERE task_id=$1 AND budget_version_after=2`, fence.TaskID).Scan(&taskIncrease, &taskBefore, &taskAfter); err != nil {
		t.Fatal(err)
	}
	if allocation != beforeAllocation || version != 2 || revisions != 1 || workVersion != 2 ||
		workAllocation != result.WorkItems[0].AllocatedTokensAfter || taskIncrease != 0 || taskBefore != taskAfter {
		t.Fatalf("work-item-only persisted state = Task %+v/%d/%d, item %d/%d, audit %d/%d/%d",
			allocation, version, revisions, workAllocation, workVersion, taskIncrease, taskBefore, taskAfter)
	}
}

func TestPostgresTaskBudgetRevisionSerializesConcurrentBudgetCAS(t *testing.T) {
	fixture, _, fence := newProjectBudgetTaskFixture(t, "task budget revision concurrency", 100_000_000, 100_000_000)
	configureTaskBudgetRevisionScope(t, fixture, fence, task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 1_000}, nil)
	first := taskBudgetRevisionCommand(t, fixture, fence, "concurrent-a", 1, 1_000)
	second := taskBudgetRevisionCommand(t, fixture, fence, "concurrent-b", 1, 1_000)
	start := make(chan struct{})
	type outcome struct {
		result app.TaskBudgetRevisionResult
		err    error
	}
	results := make(chan outcome, 2)
	var wait sync.WaitGroup
	for _, command := range []app.TaskBudgetRevisionCommand{first, second} {
		wait.Add(1)
		go func(command app.TaskBudgetRevisionCommand) {
			defer wait.Done()
			<-start
			result, err := fixture.store.ApplyTaskBudgetRevision(context.Background(), command, taskBudgetRevisionPolicy(100_000))
			results <- outcome{result: result, err: err}
		}(command)
	}
	close(start)
	wait.Wait()
	close(results)
	var applied, conflicts int
	for got := range results {
		if got.err == nil && got.result.Applied {
			applied++
		} else if domain.CodeOf(got.err) == domain.CodeConflict {
			conflicts++
		} else {
			t.Fatalf("unexpected concurrent Task budget result: %+v err=%v", got.result, got.err)
		}
	}
	_, version, revisions := taskBudgetRevisionState(t, fixture, fence.TaskID)
	if applied != 1 || conflicts != 1 || version != 2 || revisions != 1 {
		t.Fatalf("concurrent budget CAS applied/conflicts/version/revisions = %d/%d/%d/%d", applied, conflicts, version, revisions)
	}
}

func createRevisionProjectWithBudget(t *testing.T, fixture routeActionsTestFixture, name string) (string, string) {
	t.Helper()
	ctx, store := context.Background(), fixture.store
	projectID, err := project.NewID()
	if err != nil {
		t.Fatal(err)
	}
	projectValue, err := project.New(projectID, fixture.ownerID, name, "additional project snapshot fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.CreateProject(ctx, fixture.ownerID, projectValue, "revision-project-create-"+projectID); err != nil {
		t.Fatalf("create second revision project: %v", err)
	}
	if _, err := store.SetProjectBudget(ctx, fixture.ownerID, projectID,
		project.Budget{Currency: "USD", LimitMicros: 100_000_000, Version: 1}, 0, "revision-project-budget-"+projectID); err != nil {
		t.Fatalf("set second revision project budget: %v", err)
	}
	workItemID, err := project.NewID()
	if err != nil {
		t.Fatal(err)
	}
	workItem := project.WorkItem{ID: workItemID, ProjectID: projectID, Title: "Second project budget item",
		Description: "snapshot project with a separately bound work item", AcceptanceCriteria: []string{"snapshot stored"},
		AssigneeID: fixture.ownerID, State: project.WorkItemOpen, Version: 1}
	if _, replay, err := store.CreateProjectWorkItem(ctx, fixture.ownerID, workItem, "revision-work-item-create-"+workItemID); err != nil || replay {
		t.Fatalf("create second-project work item: replay=%t err=%v", replay, err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO project_work_item_model_budgets
(project_id,work_item_id,policy_version,initial_model_tokens,allocated_model_tokens,hard_limit_model_tokens)
VALUES ($1,$2,'morde.auto_renew.v1',1000,1000,10000)`, projectID, workItemID); err != nil {
		t.Fatalf("create second-project work-item allocation: %v", err)
	}
	return projectID, workItemID
}

func TestPostgresTaskBudgetRevisionSnapshotsEachBoundProject(t *testing.T) {
	fixture, taskProjectID, fence := newProjectBudgetTaskFixture(t, "task budget revision project snapshots", 100_000_000, 100_000_000)
	otherProjectID, workItemID := createRevisionProjectWithBudget(t, fixture, "second revision project")
	if _, err := fixture.store.pool.Exec(context.Background(), `INSERT INTO task_budget_work_item_bindings
(task_id,owner_id,project_id,work_item_id,bound_at,baseline_active_seconds,baseline_tool_calls,baseline_model_tokens)
VALUES ($1,$2,$3,$4,clock_timestamp(),0,0,0)`, fence.TaskID, fixture.ownerID, otherProjectID, workItemID); err != nil {
		t.Fatalf("bind Task to second project's budget: %v", err)
	}
	configureTaskBudgetRevisionScope(t, fixture, fence, task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 1_000}, nil)
	command := taskBudgetRevisionCommand(t, fixture, fence, "multi-project-snapshot", 1, 1_000,
		app.TaskBudgetRevisionWorkItemVersion{ProjectID: otherProjectID, WorkItemID: workItemID, ExpectedVersion: 1})
	result, err := fixture.store.ApplyTaskBudgetRevision(context.Background(), command, taskBudgetRevisionPolicy(100_000))
	if err != nil || !result.Applied {
		t.Fatalf("apply multi-project Task budget revision = %+v err=%v", result, err)
	}
	var projectCount int
	var taskProjectFound, otherProjectFound bool
	if err := fixture.store.pool.QueryRow(context.Background(), `SELECT count(*),
bool_or(project_id=$2),bool_or(project_id=$3) FROM task_budget_revision_projects
WHERE task_id=$1 AND budget_version_after=2`, fence.TaskID, taskProjectID, otherProjectID).
		Scan(&projectCount, &taskProjectFound, &otherProjectFound); err != nil {
		t.Fatal(err)
	}
	if projectCount != 2 || !taskProjectFound || !otherProjectFound {
		t.Fatalf("revision project snapshots count/task/other = %d/%t/%t", projectCount, taskProjectFound, otherProjectFound)
	}
}

func TestPostgresTaskBudgetRevisionEvidenceDigestIsStable(t *testing.T) {
	fixture, _, fence := newProjectBudgetTaskFixture(t, "task budget revision evidence", 100_000_000, 100_000_000)
	configureTaskBudgetRevisionScope(t, fixture, fence, task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 1_000}, nil)
	command := taskBudgetRevisionCommand(t, fixture, fence, "evidence-hash", 1, 1_000)
	// Evidence is a structured reference plus digest only. Ensure the persisted
	// audit row contains the digest, not the checkpoint payload or private text.
	if _, err := fixture.store.ApplyTaskBudgetRevision(context.Background(), command, taskBudgetRevisionPolicy(100_000)); err != nil {
		t.Fatalf("apply evidence revision: %v", err)
	}
	var evidenceDigest []byte
	if err := fixture.store.pool.QueryRow(context.Background(), `SELECT reference_sha256 FROM task_budget_revision_evidence
WHERE task_id=$1 AND budget_version_after=2 AND reference_kind='checkpoint'`, fence.TaskID).Scan(&evidenceDigest); err != nil {
		t.Fatal(err)
	}
	if len(evidenceDigest) != sha256.Size || string(evidenceDigest) != string(command.CheckpointDigest) {
		t.Fatalf("checkpoint evidence digest mismatch: got %x want %x", evidenceDigest, command.CheckpointDigest)
	}
}

func TestPostgresTaskBudgetRevisionUsesDistinctRequestDigestPerEvidence(t *testing.T) {
	fixture, _, fence := newProjectBudgetTaskFixture(t, "task budget revision idempotency", 100_000_000, 100_000_000)
	configureTaskBudgetRevisionScope(t, fixture, fence, task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 1_000}, nil)
	command := taskBudgetRevisionCommand(t, fixture, fence, "digest", 1, 1_000)
	policy := taskBudgetRevisionPolicy(100_000)
	if _, err := fixture.store.ApplyTaskBudgetRevision(context.Background(), command, policy); err != nil {
		t.Fatal(err)
	}
	changed := command
	changed.Evidence = append([]app.TaskBudgetEvidenceReference(nil), command.Evidence...)
	differentDigest := sha256.Sum256([]byte("different evidence"))
	changed.Evidence[0].SHA256 = differentDigest[:]
	if _, err := fixture.store.ApplyTaskBudgetRevision(context.Background(), changed, policy); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("changed evidence digest reused same key = %v; want idempotency conflict", err)
	}
}
