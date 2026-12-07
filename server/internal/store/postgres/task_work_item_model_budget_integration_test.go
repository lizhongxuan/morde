package postgres

import (
	"context"
	"crypto/sha256"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
)

func createBudgetedWorkItemBinding(t *testing.T, store *Store, ownerID, projectID, taskID string, allocated int64) string {
	t.Helper()
	return createBudgetedWorkItemBindings(t, store, ownerID, projectID, []string{taskID}, allocated)
}

func createBudgetedWorkItemBindings(t *testing.T, store *Store, ownerID, projectID string, taskIDs []string, allocated int64) string {
	t.Helper()
	ctx := context.Background()
	taskIDs = append([]string(nil), taskIDs...)
	sort.Strings(taskIDs)
	itemID := mustID(t, project.NewID)
	item := project.WorkItem{ID: itemID, ProjectID: projectID, Title: "Budgeted work item", Description: "",
		AcceptanceCriteria: []string{"work item budget is enforced"}, AssigneeID: ownerID, State: project.WorkItemOpen, Version: 1}
	if _, replay, err := store.CreateProjectWorkItem(ctx, ownerID, item, "work-budget-create-"+itemID); err != nil || replay {
		t.Fatalf("create budgeted project work item: replay=%t err=%v", replay, err)
	}
	linkedTaskIDs := make([]string, 0, len(taskIDs))
	version := int64(1)
	for _, taskID := range taskIDs {
		linkedTaskIDs = append(linkedTaskIDs, taskID)
		sort.Strings(linkedTaskIDs)
		item.TaskIDs, item.Version = append([]string(nil), linkedTaskIDs...), version+1
		digest := sha256.Sum256([]byte("link budget work item " + itemID + " " + taskID))
		mutation := app.ProjectWorkItemMutation{Operation: "update_work_item", WorkItemID: itemID,
			IdempotencyKey: "work-budget-link-" + itemID + "-" + taskID, RequestDigest: digest[:]}
		if _, err := store.UpdateProjectWorkItem(ctx, ownerID, item, version, mutation); err != nil {
			t.Fatalf("link Task %s to budgeted work item: %v", taskID, err)
		}
		version++
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO project_work_item_model_budgets
(project_id,work_item_id,policy_version,initial_model_tokens,allocated_model_tokens,hard_limit_model_tokens)
VALUES ($1,$2,'morde.auto_renew.v1',$3,$3,$4)`, projectID, itemID, allocated, allocated*2); err != nil {
		t.Fatalf("create work item model token allocation: %v", err)
	}
	return itemID
}

func insertTaskBudgetLedgerCall(ctx context.Context, tx interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, ownerID, taskID, callID, state string,
	reservedTokens, inputTokens, outputTokens int64, createdAt *time.Time) error {
	digest := sha256.Sum256([]byte(callID))
	_, err := tx.Exec(ctx, `INSERT INTO model_call_ledger
(owner_id,source,call_id,request_digest,model_id,provider_model,task_id,reserved_tokens,state,
 input_tokens,output_tokens,created_at,settled_at,personal_model)
VALUES ($1,'task',$2,$3,'p1234567','budget-test',$4,$5,$6,
 CASE WHEN $6='settled' THEN $7::bigint ELSE NULL END,
 CASE WHEN $6='settled' THEN $8::bigint ELSE NULL END,
 COALESCE($9::timestamptz,clock_timestamp()),
 CASE WHEN $6 IN ('prepared','dispatched') THEN NULL ELSE clock_timestamp() END,true)`,
		ownerID, callID, digest[:], taskID, reservedTokens, state, inputTokens, outputTokens, createdAt)
	return err
}

func checkAndReserveTaskWorkItemBudget(ctx context.Context, store *Store, ownerID, taskID, callID string, reserved int64) error {
	return store.WithTx(ctx, func(tx pgx.Tx) error {
		if err := lockAndCheckTaskWorkItemModelBudgets(ctx, tx, ownerID, taskID, reserved); err != nil {
			return err
		}
		return insertTaskBudgetLedgerCall(ctx, tx, ownerID, taskID, callID, "dispatched", reserved, 0, 0, nil)
	})
}

func TestTaskWorkItemModelBudgetAggregatesBoundCallsAndBlocksUnknown(t *testing.T) {
	fixture, projectID, fence := newProjectBudgetTaskFixture(t, "work item aggregate", 100_000, 100_000)
	store, ctx := fixture.store, context.Background()
	old := time.Now().UTC().Add(-time.Minute)
	if err := insertTaskBudgetLedgerCall(ctx, store.pool, fixture.ownerID, fence.TaskID,
		"work-item-before-binding", "settled", 200, 100, 100, &old); err != nil {
		t.Fatalf("seed model use before work item binding: %v", err)
	}
	secondFence := createSecondProjectBudgetTaskFence(t, fixture, projectID)
	if err := insertTaskBudgetLedgerCall(ctx, store.pool, fixture.ownerID, secondFence.TaskID,
		"work-item-before-binding-second", "settled", 200, 125, 75, &old); err != nil {
		t.Fatalf("seed second Task model use before work item binding: %v", err)
	}
	itemID := createBudgetedWorkItemBindings(t, store, fixture.ownerID, projectID,
		[]string{fence.TaskID, secondFence.TaskID}, 100)
	if err := insertTaskBudgetLedgerCall(ctx, store.pool, fixture.ownerID, fence.TaskID,
		"work-item-settled-after", "settled", 80, 30, 20, nil); err != nil {
		t.Fatalf("seed settled work item model use: %v", err)
	}
	if err := insertTaskBudgetLedgerCall(ctx, store.pool, fixture.ownerID, secondFence.TaskID,
		"work-item-prepared-after", "prepared", 20, 0, 0, nil); err != nil {
		t.Fatalf("seed prepared second Task work item model use: %v", err)
	}
	if err := insertTaskBudgetLedgerCall(ctx, store.pool, fixture.ownerID, fence.TaskID,
		"work-item-rejected-after", "rejected", 90, 0, 0, nil); err != nil {
		t.Fatalf("seed rejected work item model use: %v", err)
	}
	if err := store.WithTx(ctx, func(tx pgx.Tx) error {
		return lockAndCheckTaskWorkItemModelBudgets(ctx, tx, fixture.ownerID, fence.TaskID, 30)
	}); err != nil {
		t.Fatalf("exactly filling remaining work item allocation was rejected: %v", err)
	}
	if err := store.WithTx(ctx, func(tx pgx.Tx) error {
		return lockAndCheckTaskWorkItemModelBudgets(ctx, tx, fixture.ownerID, fence.TaskID, 31)
	}); domain.CodeOf(err) != domain.CodeQuotaExceeded {
		t.Fatalf("work item allocation overrun = %v, want quota exceeded", err)
	}
	if _, err := store.pool.Exec(ctx, `UPDATE model_call_ledger SET state='unknown',settled_at=clock_timestamp()
	WHERE owner_id=$1 AND source='task' AND call_id='work-item-prepared-after'`, fixture.ownerID); err != nil {
		t.Fatal(err)
	}
	if err := store.WithTx(ctx, func(tx pgx.Tx) error {
		return lockAndCheckTaskWorkItemModelBudgets(ctx, tx, fixture.ownerID, fence.TaskID, 1)
	}); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("unknown work item usage admission = %v, want reconciliation required", err)
	}
	var boundAt time.Time
	if err := store.pool.QueryRow(ctx, `SELECT bound_at FROM task_budget_work_item_bindings
WHERE task_id=$1 AND project_id=$2 AND work_item_id=$3`, fence.TaskID, projectID, itemID).Scan(&boundAt); err != nil || !boundAt.After(old) {
		t.Fatalf("work item binding timestamp %v does not exclude historical usage before %v: %v", boundAt, old, err)
	}
}

func TestTaskWorkItemModelBudgetSerializesConcurrentReservations(t *testing.T) {
	fixture, projectID, fence := newProjectBudgetTaskFixture(t, "work item concurrency", 100_000, 100_000)
	store, ctx := fixture.store, context.Background()
	createBudgetedWorkItemBinding(t, store, fixture.ownerID, projectID, fence.TaskID, 100)

	type attempt struct {
		callID string
		err    error
	}
	attempts := []*attempt{{callID: "work-item-concurrent-a"}, {callID: "work-item-concurrent-b"}}
	start := make(chan struct{})
	results := make(chan *attempt, len(attempts))
	var wg sync.WaitGroup
	for _, value := range attempts {
		wg.Add(1)
		go func(attempt *attempt) {
			defer wg.Done()
			<-start
			attempt.err = checkAndReserveTaskWorkItemBudget(ctx, store, fixture.ownerID, fence.TaskID,
				attempt.callID, 60)
			results <- attempt
		}(value)
	}
	close(start)
	wg.Wait()
	close(results)

	var admitted, rejected int
	for attempt := range results {
		if attempt.err == nil {
			admitted++
		} else if domain.CodeOf(attempt.err) == domain.CodeQuotaExceeded {
			rejected++
		} else {
			t.Fatalf("unexpected concurrent work item reservation error for %s: %v", attempt.callID, attempt.err)
		}
	}
	var calls int
	var reserved int64
	if err := store.pool.QueryRow(ctx, `SELECT count(*),COALESCE(sum(reserved_tokens),0) FROM model_call_ledger
WHERE owner_id=$1 AND source='task' AND task_id=$2 AND call_id IN ('work-item-concurrent-a','work-item-concurrent-b')
AND state IN ('prepared','dispatched','unknown')`, fixture.ownerID, fence.TaskID).Scan(&calls, &reserved); err != nil {
		t.Fatal(err)
	}
	if admitted != 1 || rejected != 1 || calls != 1 || reserved != 60 || reserved > 100 {
		t.Fatalf("concurrent work item admission admitted/rejected=%d/%d rows/reserved=%d/%d; want 1/1 and 1/60 <=100",
			admitted, rejected, calls, reserved)
	}
}

func createSharedProjectTaskForInitiator(t *testing.T, fixture projectAttachmentFixture, actorID, modelID, clientID string) string {
	t.Helper()
	ctx, store := context.Background(), fixture.store
	token, err := store.GetTokenByID(ctx, testSessionTokenID(actorID))
	if err != nil {
		t.Fatalf("load shared Task initiator token: %v", err)
	}
	digest := sha256.Sum256([]byte(clientID))
	message := conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: fixture.owner.UserID, ActorID: actorID,
		ConversationID: fixture.conversationID, Role: conversation.RoleUser, Content: "start a shared project Task"}
	if _, _, err := store.AcceptConversationMessage(ctx, app.ConversationMessageReceipt{Message: message,
		ServiceInstanceID: fixture.instanceID, ClientID: clientID, RequestHash: digest[:],
		Input: app.ConversationRoutingInput{ProjectID: fixture.projectID, ModelID: modelID,
			Budget: task.Budget{ActiveSeconds: 120, ToolCalls: 5, ModelTokens: 1000}},
		Authorization: task.Authorization{Kind: string(identity.KindSession), TokenID: token.ID, Version: 1, ExpiresAt: &token.ExpiresAt}}); err != nil {
		t.Fatalf("accept shared project Task message: %v", err)
	}
	claim, found, err := store.ClaimConversationRoute(ctx, "shared-work-item-router", time.Minute)
	if err != nil || !found || claim.Message.ID != message.ID {
		t.Fatalf("claim shared project Task message: found=%t err=%v", found, err)
	}
	snapshot, err := store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatalf("load shared project Task route: %v", err)
	}
	snapshot.Context.ModelID = modelID
	if err := store.ApplyConversationRoute(ctx, claim, snapshot, app.ConversationRouteDecision{Action: app.ConversationRouteNew}); err != nil {
		t.Fatalf("create shared project Task: %v", err)
	}
	var taskID string
	if err := store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, message.ID).Scan(&taskID); err != nil || !domain.ValidTaskID(taskID) {
		t.Fatalf("read shared project Task ID=%q err=%v", taskID, err)
	}
	return taskID
}

func TestTaskWorkItemModelBudgetSerializesDifferentInitiators(t *testing.T) {
	fixture := newProjectWorkspaceModelFixture(t, false)
	ctx, store := context.Background(), fixture.project.store
	firstActorID, firstTaskID := fixture.project.member.UserID, fixture.fence.TaskID
	if firstActorID == fixture.fence.OwnerID || firstActorID != fixture.fence.InitiatorID {
		t.Fatalf("fixture does not represent a shared-project Task owner/initiator split: owner=%s initiator=%s actor=%s",
			fixture.fence.OwnerID, fixture.fence.InitiatorID, firstActorID)
	}
	secondUser := createPreRetirementTestUser(t, store, 4, 2000, 4096)
	projectValue, err := store.GetProject(ctx, fixture.project.owner.UserID, fixture.project.projectID)
	if err != nil {
		t.Fatalf("load shared project before adding second Task initiator: %v", err)
	}
	if _, err := inviteAndAcceptProjectStoreMember(t, ctx, store, fixture.project.owner.UserID, secondUser.ID,
		projectValue, project.RoleMember, projectValue.Version, "shared-budget-invite-"+secondUser.ID, "shared-budget-accept-"+secondUser.ID); err != nil {
		t.Fatalf("add second shared Task initiator: %v", err)
	}
	secondModelID := "p7654321"
	if _, err := store.pool.Exec(ctx, `INSERT INTO model_connections
(id,owner_id,name,base_url,model_name,api_key_cipher,capability_text,checked_at)
VALUES ($1,$2,'synthetic second actor','https://model.example/v1','test',decode(repeat('02',29),'hex'),true,clock_timestamp())`,
		secondModelID, secondUser.ID); err != nil {
		t.Fatalf("add second initiator model connection: %v", err)
	}
	secondTaskID := createSharedProjectTaskForInitiator(t, fixture.project, secondUser.ID, secondModelID, "shared-budget-task-"+secondUser.ID)
	if secondTaskID == firstTaskID {
		t.Fatal("separate project initiators unexpectedly share a Task identity")
	}
	itemID := mustID(t, project.NewID)
	item := project.WorkItem{ID: itemID, ProjectID: fixture.project.projectID, Title: "Shared Task budget", Description: "",
		AcceptanceCriteria: []string{"different initiators share one work item token allocation"}, AssigneeID: firstActorID,
		State: project.WorkItemOpen, Version: 1}
	if _, replay, err := store.CreateProjectWorkItem(ctx, firstActorID, item, "shared-budget-create-"+itemID); err != nil || replay {
		t.Fatalf("create shared project work item: replay=%t err=%v", replay, err)
	}
	item.TaskIDs, item.Version = []string{firstTaskID}, 2
	digest := sha256.Sum256([]byte("link shared Task to work item " + itemID))
	if _, err := store.UpdateProjectWorkItem(ctx, firstActorID, item, 1, app.ProjectWorkItemMutation{Operation: "update_work_item",
		WorkItemID: itemID, IdempotencyKey: "shared-budget-link-" + itemID, RequestDigest: digest[:]}); err != nil {
		t.Fatalf("link shared project Task: %v", err)
	}
	if _, err := store.pool.Exec(ctx, `INSERT INTO project_work_item_model_budgets
(project_id,work_item_id,policy_version,initial_model_tokens,allocated_model_tokens,hard_limit_model_tokens)
		VALUES ($1,$2,'morde.auto_renew.v1',100,100,200)`, fixture.project.projectID, itemID); err != nil {
		t.Fatalf("configure shared work item token allocation: %v", err)
	}
	item.TaskIDs, item.Version = []string{firstTaskID, secondTaskID}, 3
	sort.Strings(item.TaskIDs)
	digest = sha256.Sum256([]byte("link second initiator Task to work item " + itemID))
	if _, err := store.UpdateProjectWorkItem(ctx, secondUser.ID, item, 2, app.ProjectWorkItemMutation{Operation: "update_work_item",
		WorkItemID: itemID, IdempotencyKey: "shared-budget-link-second-" + itemID, RequestDigest: digest[:]}); err != nil {
		t.Fatalf("link second initiator Task: %v", err)
	}
	type attempt struct {
		actorID string
		taskID  string
		callID  string
		err     error
	}
	attempts := []*attempt{{actorID: firstActorID, taskID: firstTaskID, callID: "shared-work-item-first-actor"},
		{actorID: secondUser.ID, taskID: secondTaskID, callID: "shared-work-item-second-actor"}}
	start, results := make(chan struct{}), make(chan *attempt, len(attempts))
	var wg sync.WaitGroup
	for _, value := range attempts {
		wg.Add(1)
		go func(attempt *attempt) {
			defer wg.Done()
			<-start
			attempt.err = checkAndReserveTaskWorkItemBudget(ctx, store, attempt.actorID, attempt.taskID, attempt.callID, 60)
			results <- attempt
		}(value)
	}
	close(start)
	wg.Wait()
	close(results)
	var admitted, rejected int
	for attempt := range results {
		if attempt.err == nil {
			admitted++
		} else if domain.CodeOf(attempt.err) == domain.CodeQuotaExceeded {
			rejected++
		} else {
			t.Fatalf("unexpected cross-initiator work item reservation error for %s: %v", attempt.callID, attempt.err)
		}
	}
	var calls int
	var reserved int64
	if err := store.pool.QueryRow(ctx, `SELECT count(*),COALESCE(sum(reserved_tokens),0) FROM model_call_ledger
WHERE task_id IN ($1,$2) AND call_id IN ('shared-work-item-first-actor','shared-work-item-second-actor')
AND state IN ('prepared','dispatched','unknown')`, firstTaskID, secondTaskID).Scan(&calls, &reserved); err != nil {
		t.Fatal(err)
	}
	if admitted != 1 || rejected != 1 || calls != 1 || reserved != 60 || reserved > 100 {
		t.Fatalf("cross-initiator admission admitted/rejected=%d/%d rows/reserved=%d/%d; want 1/1 and 1/60 <=100",
			admitted, rejected, calls, reserved)
	}
	call := fixture.reservation
	call.ReservedTokens = 50
	if err := store.ReserveModelCall(ctx, call); domain.CodeOf(err) != domain.CodeQuotaExceeded {
		t.Fatalf("shared Task model reservation bypassed work item allocation: %v", err)
	}
}

func TestTaskWorkItemModelBudgetCapsPreparedOutputBeforeReservation(t *testing.T) {
	fixture, projectID, fence := newProjectBudgetTaskFixture(t, "work item output cap", 100_000, 100_000)
	ctx := context.Background()
	createBudgetedWorkItemBinding(t, fixture.store, fixture.ownerID, projectID, fence.TaskID, 100)
	preparation, _ := projectBudgetPreparationForFence(t, fixture.store, fixture.ownerID, projectID, fence,
		"plan-work-item-output-cap", "budget-call-work-item-output-cap", project.RateSnapshot{
			Provider: "budget-test", ModelID: "p1234567", Model: "test", Currency: "USD", Version: 1,
			InputMicrosPerMillion: 1_000_000, OutputMicrosPerMillion: 1_000_000,
		})
	plan, err := fixture.store.PrepareTaskModelBudget(ctx, preparation)
	if err != nil || plan.MaxOutputTokens != 50 {
		t.Fatalf("work item remainder did not cap prepared output: plan=%+v err=%v; want 50 output tokens", plan, err)
	}
	reservation := finalizeTestModelBudgetReservation(t, preparation, plan)
	var state string
	var reserved int64
	if err := fixture.store.pool.QueryRow(ctx, `SELECT state,reserved_tokens FROM model_call_ledger
WHERE owner_id=$1 AND source='task' AND call_id=$2`, fixture.ownerID, reservation.CallID).Scan(&state, &reserved); err != nil ||
		state != "prepared" || reserved != 100 {
		t.Fatalf("work item prepared call state/tokens=%s/%d err=%v; want prepared/100", state, reserved, err)
	}
}

func TestProjectWorkItemModelBudgetMigrationDoesNotBackfillAndProtectsRollback(t *testing.T) {
	fixture, projectID, _ := newProjectBudgetTaskFixture(t, "work item migration", 100_000, 100_000)
	ctx := context.Background()
	itemID := mustID(t, project.NewID)
	item := project.WorkItem{ID: itemID, ProjectID: projectID, Title: "Legacy work item", Description: "",
		AcceptanceCriteria: []string{"legacy item remains unconfigured"}, AssigneeID: fixture.ownerID,
		State: project.WorkItemOpen, Version: 1}
	if _, replay, err := fixture.store.CreateProjectWorkItem(ctx, fixture.ownerID, item, "work-migration-item-"+itemID); err != nil || replay {
		t.Fatalf("create pre-existing work item fixture: replay=%t err=%v", replay, err)
	}
	var budgetRows int
	if err := fixture.store.pool.QueryRow(ctx, `SELECT count(*) FROM project_work_item_model_budgets WHERE project_id=$1`, projectID).Scan(&budgetRows); err != nil || budgetRows != 0 {
		t.Fatalf("legacy work item was backfilled with %d budget rows: %v", budgetRows, err)
	}
	if _, err := fixture.store.pool.Exec(ctx, `INSERT INTO project_work_item_model_budgets
(project_id,work_item_id,policy_version,initial_model_tokens,allocated_model_tokens,hard_limit_model_tokens)
VALUES ($1,$2,'morde.auto_renew.v1',100,100,200)`, projectID, itemID); err != nil {
		t.Fatalf("configure budget for rollback guard: %v", err)
	}
	provider, closeProvider, err := newMigrationProvider(fixture.store.pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 317); err == nil {
		closeProvider()
		t.Fatal("migration rolled back while configured work item budget data would be lost")
	}
	closeProvider()
	if err := fixture.store.pool.QueryRow(ctx, `SELECT count(*) FROM project_work_item_model_budgets WHERE project_id=$1 AND work_item_id=$2`,
		projectID, itemID).Scan(&budgetRows); err != nil || budgetRows != 1 {
		t.Fatalf("failed rollback damaged configured budget row count=%d err=%v", budgetRows, err)
	}
	if _, err := fixture.store.pool.Exec(ctx, `DELETE FROM project_work_item_model_budgets WHERE project_id=$1 AND work_item_id=$2`,
		projectID, itemID); err != nil {
		t.Fatal(err)
	}
	provider, closeProvider, err = newMigrationProvider(fixture.store.pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(ctx, 317); err != nil {
		closeProvider()
		t.Fatalf("roll back empty additive model budget migration: %v", err)
	}
	if _, err := provider.UpTo(ctx, 318); err != nil {
		closeProvider()
		t.Fatalf("reapply additive model budget migration: %v", err)
	}
	closeProvider()
}

func TestTaskModelV1IncludesAttributedReviewUsageAndKeepsLegacyScope(t *testing.T) {
	f, fence := completedReviewModelFence(t)
	ctx := context.Background()
	call := reviewModelReservation(t, f.store, fence, "")
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET usage_model_tokens=37,budget_model_tokens=1 WHERE id=$1`, fence.Claim.TaskID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.ReserveModelCall(ctx, call); err != nil {
		t.Fatalf("legacy review call was incorrectly charged to the fixed Task execution budget: %v", err)
	}
	legacyDetails, err := f.store.GetTask(ctx, fence.Claim.TaskID, call.OwnerID)
	if err != nil || legacyDetails.Billing == nil || legacyDetails.Billing.ModelCalls != 0 {
		t.Fatalf("legacy Task billing unexpectedly included review call: billing=%+v err=%v", legacyDetails.Billing, err)
	}
	if err := f.store.AbandonModelCallReservation(ctx, call); err != nil {
		t.Fatalf("release undispatched legacy review call: %v", err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_budget_scopes SET contract_version=1,
policy_version='morde.auto_renew.v1' WHERE task_id=$1`, fence.Claim.TaskID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET usage_model_tokens=37,budget_model_tokens=1 WHERE id=$1`, fence.Claim.TaskID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.ReserveModelCall(ctx, call); domain.CodeOf(err) != domain.CodeQuotaExceeded {
		t.Fatalf("new-contract review bypassed Task's shared model allocation: %v", err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET usage_model_tokens=0,budget_model_tokens=50000 WHERE id=$1`, fence.Claim.TaskID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.ReserveModelCall(ctx, call); err != nil {
		t.Fatalf("reserve review call under available new-contract allocation: %v", err)
	}
	if err := f.store.BeginModelCallDispatch(ctx, call); err != nil {
		t.Fatalf("dispatch review model call: %v", err)
	}
	if err := f.store.SettleModelCall(ctx, app.ModelCallSettlement{Source: app.ModelCallReview, OwnerID: call.OwnerID,
		CallID: call.CallID, Unknown: true}); err != nil {
		t.Fatalf("record unknown review model usage: %v", err)
	}
	var unknownUsage bool
	if err := f.store.pool.QueryRow(ctx, `SELECT usage_model_tokens IS NULL FROM tasks WHERE id=$1`, fence.Claim.TaskID).Scan(&unknownUsage); err != nil || !unknownUsage {
		t.Fatalf("new-contract Task usage did not remain unknown after unknown review: unknown=%t err=%v", unknownUsage, err)
	}
	admin := reviewUsageAdminPrincipal(t, f.store, f.principal.UserID)
	if _, err := f.store.ReconcileUnknownModelCall(ctx, admin, app.ModelUsageReconcileCommand{OwnerID: call.OwnerID,
		Source: app.ModelCallReview, CallID: call.CallID, InputTokens: 8, OutputTokens: 4,
		Evidence: "synthetic provider receipt", IP: "127.0.0.1"}); err != nil {
		t.Fatalf("reconcile unknown review usage: %v", err)
	}
	var usageTokens int64
	if err := f.store.pool.QueryRow(ctx, `SELECT usage_model_tokens FROM tasks WHERE id=$1`, fence.Claim.TaskID).Scan(&usageTokens); err != nil || usageTokens != 12 {
		t.Fatalf("new-contract Task usage after review reconciliation=%d err=%v", usageTokens, err)
	}
	details, err := f.store.GetTask(ctx, fence.Claim.TaskID, call.OwnerID)
	if err != nil || details.Billing == nil || details.Billing.ModelCalls != 1 {
		t.Fatalf("Task billing did not include attributed review call: billing=%+v err=%v", details.Billing, err)
	}
}
