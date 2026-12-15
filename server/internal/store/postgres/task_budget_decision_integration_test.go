package postgres

import (
	"context"
	"crypto/sha256"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func newTaskBudgetDecisionFixture(t *testing.T, tag string, allocation task.Budget) (routeActionsTestFixture, app.ModelTaskFence, app.AgentCheckpointFence) {
	t.Helper()
	fixture, _, fence := newProjectBudgetTaskFixture(t, "Task budget decision "+tag, 100_000_000, 100_000_000)
	fence, rootFence := prepareTaskBudgetDecisionFence(t, fixture, fence, allocation)
	return fixture, fence, rootFence
}

func prepareTaskBudgetDecisionFence(t *testing.T, fixture routeActionsTestFixture, fence app.ModelTaskFence,
	allocation task.Budget) (app.ModelTaskFence, app.AgentCheckpointFence) {
	t.Helper()
	configureTaskBudgetRevisionScope(t, fixture, fence, allocation, nil)
	ctx := context.Background()
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE tasks SET current_revision=$2,desired_revision=$2,
lease_expires_at=clock_timestamp()+interval '5 minutes',updated_at=clock_timestamp() WHERE id=$1`,
		fence.TaskID, fence.TaskRevision); err != nil {
		t.Fatalf("seed Task budget decision revision and lease: %v", err)
	}
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE task_agent_sessions SET task_revision=$2
WHERE task_id=$1 AND owner_id=$3 AND session_id=$4`, fence.TaskID, fence.TaskRevision,
		fence.OwnerID, fence.AgentSessionID); err != nil {
		t.Fatalf("seed Task budget decision root-session revision: %v", err)
	}
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE task_agent_instances SET lease_expires_at=clock_timestamp()+interval '5 minutes'
WHERE task_id=$1 AND owner_id=$2 AND agent_instance_id=$3 AND agent_generation=$4`,
		fence.TaskID, fence.OwnerID, fence.AgentInstanceID, fence.AgentGeneration); err != nil {
		t.Fatalf("extend Task budget decision Agent lease: %v", err)
	}
	var checkpointDigest []byte
	if err := fixture.store.pool.QueryRow(ctx, `SELECT checkpoint_digest FROM tasks WHERE id=$1 AND owner_id=$2`,
		fence.TaskID, fence.OwnerID).Scan(&checkpointDigest); err != nil {
		t.Fatalf("read Task budget decision checkpoint: %v", err)
	}
	if len(checkpointDigest) != sha256.Size {
		t.Fatalf("Task budget decision checkpoint digest length = %d; want %d", len(checkpointDigest), sha256.Size)
	}
	rootFence := app.AgentCheckpointFence{TaskID: fence.TaskID, OwnerID: fence.OwnerID,
		InitiatorID: fence.InitiatorID, AgentInstanceID: fence.AgentInstanceID,
		AgentGeneration: fence.AgentGeneration, AgentSessionID: fence.AgentSessionID,
		AgentRootSessionID: fence.AgentSessionID, AuthorizationVersion: fence.AuthorizationVersion,
		LeaseOwner: fence.LeaseOwner, LeaseVersion: fence.LeaseVersion,
		EngineVersion: fence.EngineVersion, ProfileVersion: fence.ProfileVersion}
	fence.AgentRootSessionID = fence.AgentSessionID
	return fence, rootFence
}

func taskBudgetDecisionTriggerCommand(fence app.ModelTaskFence, root app.AgentCheckpointFence,
	checkpointDigest []byte, tag string) app.TaskBudgetDecisionTriggerCommand {
	return app.TaskBudgetDecisionTriggerCommand{Fence: root, TaskRevision: fence.TaskRevision,
		ExpectedBudgetVersion: 1, CheckpointThroughSequence: fence.ThroughSequence,
		CheckpointDigest: append([]byte(nil), checkpointDigest...),
		Cause:            app.TaskBudgetDecisionCauseModelTokens, TriggerID: "decision-trigger-" + tag,
		IdempotencyKey: "decision-trigger-key-" + tag}
}

func TestPostgresTaskBudgetDecisionReservationAndTriggerFences(t *testing.T) {
	allocation := task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 1_000}
	fixture, modelFence, rootFence := newTaskBudgetDecisionFixture(t, "reservation-trigger", allocation)
	ctx := context.Background()
	service, err := app.NewTaskBudgetDecisionService(fixture.store)
	if err != nil {
		t.Fatal(err)
	}
	resources := app.TaskBudgetDecisionResources{ActiveSeconds: 30, ToolCalls: 2, ModelTokens: 300}
	command := app.TaskBudgetDecisionReservationCommand{Fence: rootFence, TaskRevision: modelFence.TaskRevision,
		ExpectedBudgetVersion: 1, Resources: resources, IdempotencyKey: "decision-reserve-key-1"}
	initialized, err := service.InitializeReservation(ctx, command)
	if err != nil {
		t.Fatalf("initialize decision reservation: %v", err)
	}
	if initialized.Snapshot.Binding.BudgetVersion != 1 || initialized.Snapshot.Resources != resources ||
		initialized.Snapshot.Remaining != resources || initialized.Snapshot.TaskAllocation != allocation {
		t.Fatalf("initial decision reservation = %+v; want v1, exact earmark and allocation", initialized.Snapshot)
	}
	var taskAllocation task.Budget
	if err := fixture.store.pool.QueryRow(ctx, `SELECT budget_active_seconds,budget_tool_calls,budget_model_tokens
FROM tasks WHERE id=$1`, modelFence.TaskID).Scan(&taskAllocation.ActiveSeconds,
		&taskAllocation.ToolCalls, &taskAllocation.ModelTokens); err != nil {
		t.Fatal(err)
	}
	if taskAllocation != allocation {
		t.Fatalf("decision reservation changed Task allocation to %+v; want %+v", taskAllocation, allocation)
	}
	if _, err := service.InitializeReservation(ctx, command); err != nil {
		t.Fatalf("same-key reservation replay: %v", err)
	}
	changed := command
	changed.Resources.ModelTokens--
	if _, err := service.InitializeReservation(ctx, changed); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("changed reservation reused idempotency key: %v; want idempotency conflict", err)
	}
	if _, err := service.ReadReservation(ctx, app.TaskBudgetDecisionReservationReadRequest{
		Fence: rootFence, TaskRevision: modelFence.TaskRevision, ExpectedBudgetVersion: 2,
	}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("stale reservation budget version read: %v; want conflict", err)
	}

	// Existing projections and prepared reservations are the only usage inputs;
	// the decision earmark itself is not a second billing ledger.
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE tasks SET usage_active_seconds=95,usage_tool_calls=9,
usage_model_tokens=700,updated_at=clock_timestamp() WHERE id=$1`, modelFence.TaskID); err != nil {
		t.Fatalf("set Task usage projections: %v", err)
	}
	ledgerDigest := sha256.Sum256([]byte("prepared budget decision test call"))
	if _, err := fixture.store.pool.Exec(ctx, `INSERT INTO model_call_ledger
(owner_id,source,call_id,request_digest,model_id,provider_model,task_id,reserved_tokens,state,personal_model)
VALUES ($1,'task','decision-ledger-call-0001',$2,'p1234567','test-model',$3,250,'prepared',false)`,
		modelFence.InitiatorID, ledgerDigest[:], modelFence.TaskID); err != nil {
		t.Fatalf("insert prepared model ledger row: %v", err)
	}
	snapshot, err := service.ReadReservation(ctx, app.TaskBudgetDecisionReservationReadRequest{
		Fence: rootFence, TaskRevision: modelFence.TaskRevision, ExpectedBudgetVersion: 1,
	})
	if err != nil {
		t.Fatalf("read decision reserve after Task use: %v", err)
	}
	wantRemaining := app.TaskBudgetDecisionResources{ActiveSeconds: 25, ToolCalls: 1, ModelTokens: 50}
	if snapshot.Remaining != wantRemaining {
		t.Fatalf("decision reserve remaining = %+v; want %+v", snapshot.Remaining, wantRemaining)
	}

	var checkpointDigest []byte
	if err := fixture.store.pool.QueryRow(ctx, `SELECT checkpoint_digest FROM tasks WHERE id=$1`, modelFence.TaskID).Scan(&checkpointDigest); err != nil {
		t.Fatal(err)
	}
	trigger := taskBudgetDecisionTriggerCommand(modelFence, rootFence, checkpointDigest, "one")
	created, err := service.CreateTrigger(ctx, trigger)
	if err != nil {
		t.Fatalf("create root decision trigger: %v", err)
	}
	if created.Sequence != 1 || created.State != app.TaskBudgetDecisionTriggerPending || created.Binding.BudgetVersion != 1 {
		t.Fatalf("created Task decision trigger = %+v; want pending sequence 1/version 1", created)
	}
	replayed, err := service.CreateTrigger(ctx, trigger)
	if err != nil || replayed.Sequence != created.Sequence || replayed.TriggerID != created.TriggerID {
		t.Fatalf("same-trigger replay = %+v, %v; want original sequence %d", replayed, err, created.Sequence)
	}
	changedTrigger := trigger
	changedTrigger.Cause = app.TaskBudgetDecisionCauseToolCalls
	if _, err := service.CreateTrigger(ctx, changedTrigger); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("changed trigger reused identity: %v; want idempotency conflict", err)
	}
	childTrigger := trigger
	childTrigger.TriggerID = "decision-trigger-child"
	childTrigger.IdempotencyKey = "decision-trigger-child-key"
	childTrigger.Fence.AgentSessionID = "child-session-1"
	if _, err := service.CreateTrigger(ctx, childTrigger); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("child Agent decision trigger: %v; want root-only invalid argument", err)
	}
	pending, err := service.PendingTriggers(ctx, app.TaskBudgetDecisionPendingRequest{
		Fence: rootFence, TaskRevision: modelFence.TaskRevision, ExpectedBudgetVersion: 1,
	})
	if err != nil || len(pending) != 1 || pending[0].Sequence != 1 || pending[0].TriggerID != trigger.TriggerID {
		t.Fatalf("pending decision triggers = %+v, %v; want the one persisted root trigger", pending, err)
	}

	// A different trigger cannot race past the one-pending-trigger constraint.
	concurrentTrigger := trigger
	concurrentTrigger.TriggerID = "decision-trigger-racer"
	concurrentTrigger.IdempotencyKey = "decision-trigger-racer-key"
	if _, err := service.CreateTrigger(ctx, concurrentTrigger); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("second pending trigger: %v; want conflict", err)
	}

	// A trigger bound to an older root checkpoint cannot be returned as current.
	newCheckpointDigest := sha256.Sum256([]byte("advanced root checkpoint"))
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE tasks SET checkpoint_through_seq=1,checkpoint_digest=$2,
updated_at=clock_timestamp() WHERE id=$1`, modelFence.TaskID, newCheckpointDigest[:]); err != nil {
		t.Fatalf("advance Task checkpoint: %v", err)
	}
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE task_agent_sessions SET checkpoint_through_seq=1,checkpoint_digest=$3
WHERE task_id=$1 AND owner_id=$2 AND session_id=$4`, modelFence.TaskID, modelFence.OwnerID,
		newCheckpointDigest[:], modelFence.AgentSessionID); err != nil {
		t.Fatalf("advance root Agent checkpoint: %v", err)
	}
	if _, err := fixture.store.pool.Exec(ctx, `INSERT INTO task_agent_checkpoints
(task_id,owner_id,agent_instance_id,agent_generation,agent_session_id,agent_root_session_id,
from_seq,through_seq,digest,ciphertext,engine_version,profile_version,auth_version,lease_version)
VALUES ($1,$2,$3,$4,$5,$5,1,1,$6,decode('02','hex'),$7,$8,$9,$10)`, modelFence.TaskID,
		modelFence.OwnerID, modelFence.AgentInstanceID, modelFence.AgentGeneration, modelFence.AgentSessionID,
		newCheckpointDigest[:], modelFence.EngineVersion, modelFence.ProfileVersion,
		modelFence.AuthorizationVersion, modelFence.LeaseVersion); err != nil {
		t.Fatalf("persist advanced root checkpoint: %v", err)
	}
	if _, err := service.PendingTriggers(ctx, app.TaskBudgetDecisionPendingRequest{
		Fence: rootFence, TaskRevision: modelFence.TaskRevision, ExpectedBudgetVersion: 1,
	}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("return old-checkpoint pending trigger: %v; want stale-checkpoint conflict", err)
	}

	// Revoke the Task credential and expire its lease; neither may authorize a
	// reservation read, even though the trigger row still exists.
	var tokenID string
	if err := fixture.store.pool.QueryRow(ctx, `SELECT auth_token_id FROM tasks WHERE id=$1`, modelFence.TaskID).Scan(&tokenID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.store.pool.Exec(ctx, `UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`, tokenID); err != nil {
		t.Fatalf("revoke Task authorization token: %v", err)
	}
	if _, err := service.ReadReservation(ctx, app.TaskBudgetDecisionReservationReadRequest{
		Fence: rootFence, TaskRevision: modelFence.TaskRevision, ExpectedBudgetVersion: 1,
	}); err == nil {
		t.Fatal("revoked Task credential authorized decision reservation read")
	}

	provider, closeProvider, err := newMigrationProvider(fixture.store.pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 323); err == nil || !strings.Contains(strings.ToLower(err.Error()), "cannot roll back task budget decision") {
		closeProvider()
		t.Fatalf("migration rollback with decision facts = %v; want rollback guard", err)
	}
	closeProvider()
}

func TestPostgresTaskBudgetDecisionRejectsLegacyUnknownAndExpiredFences(t *testing.T) {
	t.Run("legacy contract v0", func(t *testing.T) {
		fixture, fence, root := newTaskBudgetDecisionFixture(t, "legacy", task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 1_000})
		if _, err := fixture.store.pool.Exec(context.Background(), `UPDATE task_budget_scopes
SET contract_version=0,policy_version='legacy.fixed.v0' WHERE task_id=$1`, fence.TaskID); err != nil {
			t.Fatal(err)
		}
		service, _ := app.NewTaskBudgetDecisionService(fixture.store)
		_, err := service.InitializeReservation(context.Background(), app.TaskBudgetDecisionReservationCommand{
			Fence: root, TaskRevision: fence.TaskRevision, ExpectedBudgetVersion: 1,
			Resources: app.TaskBudgetDecisionResources{ModelTokens: 300}, IdempotencyKey: "legacy-reserve-key",
		})
		if domain.CodeOf(err) != domain.CodeInvalidState {
			t.Fatalf("legacy Task initialization = %v; want invalid state", err)
		}
	})

	t.Run("unknown ledger", func(t *testing.T) {
		fixture, fence, root := newTaskBudgetDecisionFixture(t, "unknown", task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 1_000})
		service, _ := app.NewTaskBudgetDecisionService(fixture.store)
		if _, err := service.InitializeReservation(context.Background(), app.TaskBudgetDecisionReservationCommand{
			Fence: root, TaskRevision: fence.TaskRevision, ExpectedBudgetVersion: 1,
			Resources: app.TaskBudgetDecisionResources{ModelTokens: 300}, IdempotencyKey: "unknown-reserve-key",
		}); err != nil {
			t.Fatal(err)
		}
		unknownDigest := sha256.Sum256([]byte("unknown request digest"))
		if _, err := fixture.store.pool.Exec(context.Background(), `INSERT INTO model_call_ledger
(owner_id,source,call_id,request_digest,model_id,provider_model,task_id,reserved_tokens,state,settled_at,personal_model)
VALUES ($1,'task','decision-unknown-call',$2,'p1234567','test-model',$3,100,'unknown',clock_timestamp(),false)`,
			fence.InitiatorID, unknownDigest[:], fence.TaskID); err != nil {
			t.Fatalf("insert unknown model ledger: %v", err)
		}
		if _, err := service.ReadReservation(context.Background(), app.TaskBudgetDecisionReservationReadRequest{
			Fence: root, TaskRevision: fence.TaskRevision, ExpectedBudgetVersion: 1,
		}); domain.CodeOf(err) != domain.CodeInvalidState {
			t.Fatalf("read with unknown model ledger = %v; want fail-closed invalid state", err)
		}
	})

	t.Run("null usage projection", func(t *testing.T) {
		fixture, fence, root := newTaskBudgetDecisionFixture(t, "null-usage", task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 1_000})
		service, _ := app.NewTaskBudgetDecisionService(fixture.store)
		if _, err := service.InitializeReservation(context.Background(), app.TaskBudgetDecisionReservationCommand{
			Fence: root, TaskRevision: fence.TaskRevision, ExpectedBudgetVersion: 1,
			Resources: app.TaskBudgetDecisionResources{ModelTokens: 300}, IdempotencyKey: "null-reserve-key",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.store.pool.Exec(context.Background(), `UPDATE tasks SET usage_model_tokens=NULL WHERE id=$1`, fence.TaskID); err != nil {
			t.Fatal(err)
		}
		if _, err := service.ReadReservation(context.Background(), app.TaskBudgetDecisionReservationReadRequest{
			Fence: root, TaskRevision: fence.TaskRevision, ExpectedBudgetVersion: 1,
		}); domain.CodeOf(err) != domain.CodeInvalidState {
			t.Fatalf("read with NULL usage projection = %v; want fail-closed invalid state", err)
		}
	})

	t.Run("expired lease", func(t *testing.T) {
		fixture, fence, root := newTaskBudgetDecisionFixture(t, "expired-lease", task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 1_000})
		service, _ := app.NewTaskBudgetDecisionService(fixture.store)
		if _, err := service.InitializeReservation(context.Background(), app.TaskBudgetDecisionReservationCommand{
			Fence: root, TaskRevision: fence.TaskRevision, ExpectedBudgetVersion: 1,
			Resources: app.TaskBudgetDecisionResources{ModelTokens: 300}, IdempotencyKey: "lease-reserve-key",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.store.pool.Exec(context.Background(), `UPDATE tasks SET lease_expires_at=clock_timestamp()-interval '1 second'
WHERE id=$1`, fence.TaskID); err != nil {
			t.Fatal(err)
		}
		if _, err := service.ReadReservation(context.Background(), app.TaskBudgetDecisionReservationReadRequest{
			Fence: root, TaskRevision: fence.TaskRevision, ExpectedBudgetVersion: 1,
		}); err == nil {
			t.Fatal("expired Task lease authorized decision reservation read")
		}
	})
}

func TestPostgresTaskBudgetDecisionConcurrentTriggersAllowOnePending(t *testing.T) {
	fixture, fence, root := newTaskBudgetDecisionFixture(t, "concurrent", task.Budget{ActiveSeconds: 120, ToolCalls: 10, ModelTokens: 1_000})
	ctx := context.Background()
	service, _ := app.NewTaskBudgetDecisionService(fixture.store)
	if _, err := service.InitializeReservation(ctx, app.TaskBudgetDecisionReservationCommand{
		Fence: root, TaskRevision: fence.TaskRevision, ExpectedBudgetVersion: 1,
		Resources: app.TaskBudgetDecisionResources{ModelTokens: 300}, IdempotencyKey: "concurrent-reserve-key",
	}); err != nil {
		t.Fatal(err)
	}
	var checkpointDigest []byte
	if err := fixture.store.pool.QueryRow(ctx, `SELECT checkpoint_digest FROM tasks WHERE id=$1`, fence.TaskID).Scan(&checkpointDigest); err != nil {
		t.Fatal(err)
	}
	commands := []app.TaskBudgetDecisionTriggerCommand{
		taskBudgetDecisionTriggerCommand(fence, root, checkpointDigest, "race-a"),
		taskBudgetDecisionTriggerCommand(fence, root, checkpointDigest, "race-b"),
	}
	type result struct {
		err error
	}
	results := make(chan result, len(commands))
	var workers sync.WaitGroup
	for _, command := range commands {
		workers.Add(1)
		go func(command app.TaskBudgetDecisionTriggerCommand) {
			defer workers.Done()
			_, err := service.CreateTrigger(ctx, command)
			results <- result{err: err}
		}(command)
	}
	workers.Wait()
	close(results)
	succeeded, conflicted := 0, 0
	for result := range results {
		if result.err == nil {
			succeeded++
			continue
		}
		switch domain.CodeOf(result.err) {
		case domain.CodeConflict:
			conflicted++
		default:
			t.Fatalf("concurrent trigger result error: %v", result.err)
		}
	}
	var pendingCount int
	if err := fixture.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_budget_decision_triggers
WHERE task_id=$1 AND budget_version=1 AND state='pending'`, fence.TaskID).Scan(&pendingCount); err != nil {
		t.Fatal(err)
	}
	if succeeded != 1 || conflicted != 1 || pendingCount != 1 {
		t.Fatalf("concurrent trigger outcomes success/conflict/pending=%d/%d/%d; want 1/1/1", succeeded, conflicted, pendingCount)
	}
}

func TestPostgresTaskBudgetDecisionMigrationRollbackGuard(t *testing.T) {
	store, pool := newTemporaryStore(t)
	ctx := context.Background()
	provider, closeProvider, err := newMigrationProvider(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 323); err != nil {
		closeProvider()
		t.Fatalf("rollback empty decision migration: %v", err)
	}
	closeProvider()
	var tableExists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('task_budget_decision_triggers') IS NOT NULL`).Scan(&tableExists); err != nil {
		t.Fatal(err)
	}
	if tableExists {
		t.Fatal("empty rollback retained Task decision trigger table")
	}
	_ = store
}

func TestPostgresTaskBudgetDecisionMigrationAndBindingColumnsExist(t *testing.T) {
	_, pool := newTemporaryStore(t)
	var columnCount int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM information_schema.columns
WHERE table_schema=current_schema() AND table_name='task_budget_decision_triggers'
AND column_name IN ('decision_call_id','decision_budget_call_id','decision_request_digest','decision_consumed_at')`).
		Scan(&columnCount); err != nil {
		t.Fatal(err)
	}
	if columnCount != 4 {
		t.Fatalf("decision trigger call-binding columns = %d; want 4", columnCount)
	}
}

func TestPostgresTaskBudgetDecisionBindsOnePreparedModelCall(t *testing.T) {
	fixture, preparation := taskModelBudgetPreparationFixture(t)
	modelFence := *preparation.Reservation.Task
	modelFence, rootFence := prepareTaskBudgetDecisionFence(t, fixture, modelFence,
		task.Budget{ActiveSeconds: 300, ToolCalls: 100, ModelTokens: 50_000})
	preparation.Reservation.Task = &modelFence
	ctx := context.Background()
	service, err := app.NewTaskBudgetDecisionService(fixture.store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.InitializeReservation(ctx, app.TaskBudgetDecisionReservationCommand{
		Fence: rootFence, TaskRevision: modelFence.TaskRevision, ExpectedBudgetVersion: 1,
		Resources: app.TaskBudgetDecisionResources{ModelTokens: 300}, IdempotencyKey: "binding-reserve-key",
	}); err != nil {
		t.Fatalf("initialize decision reserve for model binding: %v", err)
	}
	var checkpointDigest []byte
	if err := fixture.store.pool.QueryRow(ctx, `SELECT checkpoint_digest FROM tasks WHERE id=$1`, modelFence.TaskID).Scan(&checkpointDigest); err != nil {
		t.Fatal(err)
	}
	firstTrigger := taskBudgetDecisionTriggerCommand(modelFence, rootFence, checkpointDigest, "binding-one")
	if _, err := service.CreateTrigger(ctx, firstTrigger); err != nil {
		t.Fatalf("create model-call decision trigger: %v", err)
	}
	plan, err := fixture.store.PrepareTaskModelBudget(ctx, preparation)
	if err != nil {
		t.Fatalf("prepare normal model-call ledger reservation: %v", err)
	}
	requestDigest, err := app.ModelBudgetFinalRequestDigest(preparation.ProviderRequestDigest, plan.MaxOutputTokens)
	if err != nil {
		t.Fatal(err)
	}
	bind := func(triggerID string) error {
		return fixture.store.WithTx(ctx, func(tx pgx.Tx) error {
			return bindTaskBudgetDecisionModelCallInTx(ctx, tx, modelFence, 1, triggerID,
				preparation.Reservation.CallID, preparation.BudgetCallID, requestDigest)
		})
	}
	if err := bind(firstTrigger.TriggerID); err != nil {
		t.Fatalf("bind prepared model call to decision trigger: %v", err)
	}
	if err := bind(firstTrigger.TriggerID); err != nil {
		t.Fatalf("replay exact decision call binding: %v", err)
	}
	var state, storedCallID, storedBudgetCallID string
	var storedDigest []byte
	if err := fixture.store.pool.QueryRow(ctx, `SELECT state,decision_call_id,decision_budget_call_id,decision_request_digest
FROM task_budget_decision_triggers WHERE task_id=$1 AND budget_version=1 AND trigger_id=$2`,
		modelFence.TaskID, firstTrigger.TriggerID).Scan(&state, &storedCallID, &storedBudgetCallID, &storedDigest); err != nil {
		t.Fatal(err)
	}
	if state != "consumed" || storedCallID != preparation.Reservation.CallID ||
		storedBudgetCallID != preparation.BudgetCallID || string(storedDigest) != string(requestDigest) {
		t.Fatalf("persisted decision call binding = %q/%q/%q/%x; want consumed exact model call", state,
			storedCallID, storedBudgetCallID, storedDigest)
	}
	secondTrigger := taskBudgetDecisionTriggerCommand(modelFence, rootFence, checkpointDigest, "binding-two")
	if _, err := service.CreateTrigger(ctx, secondTrigger); err != nil {
		t.Fatalf("create second trigger after first consumption: %v", err)
	}
	if err := bind(secondTrigger.TriggerID); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("consume second trigger with an already bound model call: %v; want idempotency conflict", err)
	}
}
