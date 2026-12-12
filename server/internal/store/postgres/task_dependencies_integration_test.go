package postgres

import (
	"context"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

func createDependencyCycleTestTask(t *testing.T, f routeActionsTestFixture, clientID, content string) string {
	t.Helper()
	ctx := context.Background()
	claim := f.receive(t, clientID, content, app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = "p1234567"
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, app.ConversationRouteDecision{
		Action: app.ConversationRouteNew,
	}); err != nil {
		t.Fatal(err)
	}
	var taskID string
	if err := f.store.pool.QueryRow(ctx, `SELECT task_id FROM conversation_messages WHERE id=$1`, claim.Message.ID).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	return taskID
}

func TestPostgresAddTaskDependenciesRejectsSelfTwoHopThreeHopAndAcceptsDiamond(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	taskA := createDependencyCycleTestTask(t, f, "dep-cycle-a", "Task A")
	taskB := createDependencyCycleTestTask(t, f, "dep-cycle-b", "Task B")
	taskC := createDependencyCycleTestTask(t, f, "dep-cycle-c", "Task C")
	taskD := createDependencyCycleTestTask(t, f, "dep-cycle-d", "Task D")

	addDeps := func(taskID string, deps []string) error {
		return f.store.WithTx(ctx, func(tx pgx.Tx) error {
			return AddTaskDependenciesInTx(ctx, tx, f.ownerID, taskID, deps)
		})
	}

	// Self-loop: A -> A rejected.
	if err := addDeps(taskA, []string{taskA}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("self-loop A->A error = %v, want conflict", err)
	}

	// Valid edge: B depends on A (B -> A).
	if err := addDeps(taskB, []string{taskA}); err != nil {
		t.Fatalf("add B->A: %v", err)
	}
	// 2-hop cycle: A -> B rejected.
	if err := addDeps(taskA, []string{taskB}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("2-hop cycle A->B error = %v, want conflict", err)
	}

	// Extend chain: C depends on B (C -> B -> A).
	if err := addDeps(taskC, []string{taskB}); err != nil {
		t.Fatalf("add C->B: %v", err)
	}
	// 3-hop cycle: A -> C rejected (A -> C -> B -> A).
	if err := addDeps(taskA, []string{taskC}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("3-hop cycle A->C error = %v, want conflict", err)
	}

	// Valid diamond DAG in separate nodes: E <- F, E <- G, F <- H, G <- H.
	taskE := createDependencyCycleTestTask(t, f, "dep-diamond-e", "Task E")
	taskF := createDependencyCycleTestTask(t, f, "dep-diamond-f", "Task F")
	taskG := createDependencyCycleTestTask(t, f, "dep-diamond-g", "Task G")
	taskH := createDependencyCycleTestTask(t, f, "dep-diamond-h", "Task H")

	if err := addDeps(taskF, []string{taskE}); err != nil {
		t.Fatalf("diamond F->E: %v", err)
	}
	if err := addDeps(taskG, []string{taskE}); err != nil {
		t.Fatalf("diamond G->E: %v", err)
	}
	if err := addDeps(taskH, []string{taskF, taskG}); err != nil {
		t.Fatalf("diamond H->[F,G]: %v", err)
	}
	// Closing diamond into a cycle E -> H must be rejected.
	if err := addDeps(taskE, []string{taskH}); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("diamond cycle E->H error = %v, want conflict", err)
	}

	// Also verify D can join C & B cleanly as a valid DAG.
	if err := addDeps(taskD, []string{taskB, taskC}); err != nil {
		t.Fatalf("add valid D->[B,C]: %v", err)
	}
	var edgeCount int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_dependencies WHERE task_id=$1 AND owner_id=$2`,
		taskH, f.ownerID).Scan(&edgeCount); err != nil || edgeCount != 2 {
		t.Fatalf("diamond join dependency count = %d err=%v; want 2", edgeCount, err)
	}
}

func TestPostgresAddTaskDependenciesConcurrentReverseEdgeAllowsOnlyOne(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	taskA := createDependencyCycleTestTask(t, f, "dep-race-a", "Race Task A")
	taskB := createDependencyCycleTestTask(t, f, "dep-race-b", "Race Task B")

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		errs[0] = f.store.WithTx(ctx, func(tx pgx.Tx) error {
			return AddTaskDependenciesInTx(ctx, tx, f.ownerID, taskA, []string{taskB})
		})
	}()
	go func() {
		defer wg.Done()
		<-start
		errs[1] = f.store.WithTx(ctx, func(tx pgx.Tx) error {
			return AddTaskDependenciesInTx(ctx, tx, f.ownerID, taskB, []string{taskA})
		})
	}()
	close(start)
	wg.Wait()

	var succeeded, conflicted int
	for _, err := range errs {
		if err == nil {
			succeeded++
		} else if domain.CodeOf(err) == domain.CodeConflict {
			conflicted++
		} else {
			t.Fatalf("unexpected concurrent dependency error: %v", err)
		}
	}
	if succeeded != 1 || conflicted != 1 {
		t.Fatalf("concurrent reverse edges: succeeded=%d conflicted=%d errs=%v", succeeded, conflicted, errs)
	}
}
