package postgres

import (
	"context"
	"testing"

	"morde/server/internal/app"
)

func TestPlanChildWaitTargetRequiresCurrentBackgroundDelegation(t *testing.T) {
	f := newTaskPlanStepWaitFixture(t)
	ctx := context.Background()
	create := func(step string, background bool, allowed []string) app.AgentChildSession {
		t.Helper()
		child, _, err := f.children.Create(ctx, app.AgentChildSessionCommand{Fence: f.agent.fence,
			ParentSessionID: f.agent.fence.AgentSessionID, SpawnKey: "target-" + step, PlanStepID: step, PlanRevision: 1,
			RootCheckpointThroughSequence: rootAgentCheckpointBaselineForTest(t, f.agent.route.store, f.current.ID, f.current.OwnerID, f.agent.fence.AgentSessionID),
			Arguments:                     []byte(`{"objective":"local test"}`), Title: step, Background: background, AllowedTools: allowed})
		if err != nil {
			t.Fatal(err)
		}
		saveStep5AgentChildCheckpoint(t, ctx, f.checkpoints, f.agent, child)
		return child
	}
	child := create("a", true, []string{app.CloudDSHTaskWaitToolName})
	target, err := f.agent.route.store.ResolveTaskPlanChildWaitTarget(ctx, f.agent.fence, child.SessionID)
	if err != nil || target.TaskRevision != *f.current.CurrentRevision || target.PlanRevision != 1 || target.PlanStepID != "a" ||
		target.ChildSessionID != child.SessionID || target.AttemptID == "" || target.CheckpointThroughSequence != 0 || len(target.CheckpointDigest) != 32 {
		t.Fatalf("resolve valid delegated child: %+v err=%v", target, err)
	}
	foreground := create("b", false, []string{app.CloudDSHTaskWaitToolName})
	if _, err := f.agent.route.store.ResolveTaskPlanChildWaitTarget(ctx, f.agent.fence, foreground.SessionID); err == nil {
		t.Fatal("foreground child could suspend its parent")
	}
	otherTool := create("c", true, []string{"workspace_read"})
	if _, err := f.agent.route.store.ResolveTaskPlanChildWaitTarget(ctx, f.agent.fence, otherTool.SessionID); err == nil {
		t.Fatal("child without delegated wait authority was accepted")
	}
	stale := f.agent.fence
	stale.LeaseVersion++
	if _, err := f.agent.route.store.ResolveTaskPlanChildWaitTarget(ctx, stale, child.SessionID); err == nil {
		t.Fatal("stale Task lease accepted")
	}
	if _, err := f.agent.route.store.ResolveTaskPlanChildWaitTarget(ctx, f.agent.fence, "other-task-child"); err == nil {
		t.Fatal("unbound child accepted")
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE tasks SET auth_version=auth_version+1 WHERE id=$1`, f.current.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.agent.route.store.ResolveTaskPlanChildWaitTarget(ctx, f.agent.fence, child.SessionID); err == nil {
		t.Fatal("revoked Task authorization accepted")
	}
}
