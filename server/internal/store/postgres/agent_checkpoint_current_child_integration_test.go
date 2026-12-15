package postgres

import (
	"context"
	"testing"
	"time"

	"morde/server/internal/app"
)

func TestPostgresCheckpointCurrentDirectChildReadIsFenced(t *testing.T) {
	ctx := context.Background()
	route := newRouteActionsTestFixture(t)
	root := createS03RunningAgentTask(t, route, "current-child-checkpoint", false)
	children, err := app.NewAgentChildSessionService(route.store)
	if err != nil {
		t.Fatal(err)
	}
	checkpoints, err := app.NewAgentCheckpointService(route.store, step5AgentCheckpointSealer(t))
	if err != nil {
		t.Fatal(err)
	}
	create := func(parent, name string) app.AgentChildSession {
		t.Helper()
		child, _, err := children.Create(ctx, app.AgentChildSessionCommand{Fence: root.fence, ParentSessionID: parent,
			SpawnKey: name, Title: name, Arguments: []byte(`{"objective":"local test"}`), AllowedTools: []string{},
			RootCheckpointThroughSequence: rootAgentCheckpointBaselineForTest(t, route.store, root.task.ID, root.task.OwnerID, root.fence.AgentSessionID)})
		if err != nil {
			t.Fatalf("create test child: %v", err)
		}
		return child
	}
	direct := create(root.fence.AgentSessionID, "direct")
	directDigest := saveStep5AgentChildCheckpoint(t, ctx, checkpoints, root, direct)
	nested := create(direct.SessionID, "nested")
	nestedDigest := saveStep5AgentChildCheckpoint(t, ctx, checkpoints, root, nested)
	request := app.AgentCheckpointPageRequest{Fence: root.fence, SessionID: direct.SessionID, From: 0, Through: 0, ThroughDigest: directDigest}
	page, err := checkpoints.ReadPage(ctx, request)
	if err != nil || page.From != 0 || page.Through != 0 || len(page.Payload) == 0 {
		t.Fatalf("read current direct child checkpoint: %v", err)
	}
	wrongDigest := request
	wrongDigest.ThroughDigest = make([]byte, 32)
	if _, err := checkpoints.ReadPage(ctx, wrongDigest); err == nil {
		t.Fatal("changed pinned child head was accepted")
	}
	wrongRoot := request
	wrongRoot.Fence.AgentSessionID = direct.SessionID
	if _, err := checkpoints.ReadPage(ctx, wrongRoot); err == nil {
		t.Fatal("child identity was accepted as the Task root")
	}
	wrongNested := request
	wrongNested.SessionID, wrongNested.ThroughDigest = nested.SessionID, nestedDigest
	if _, err := checkpoints.ReadPage(ctx, wrongNested); err == nil {
		t.Fatal("current nested child bypassed the direct-parent boundary")
	}
	saveS03RootCheckpoint(t, root, 0, 0, nil)
	var rootDigest []byte
	if err := route.store.pool.QueryRow(ctx, `SELECT checkpoint_digest FROM tasks WHERE id=$1`, root.task.ID).Scan(&rootDigest); err != nil {
		t.Fatal(err)
	}
	rootRead := request
	rootRead.SessionID, rootRead.ThroughDigest = root.fence.AgentSessionID, rootDigest
	if _, err := checkpoints.ReadPage(ctx, rootRead); err == nil {
		t.Fatal("active root checkpoint was opened as recovery history")
	}
	other := createS03RunningAgentTaskForRequestWithAgentIdentity(t, route, "other-checkpoint-task", false, "Other task", "",
		"other-agent-instance", "other-agent-session", "other-agent-supervisor", 0x50)
	otherChild, _, err := children.Create(ctx, app.AgentChildSessionCommand{Fence: other.fence, ParentSessionID: other.fence.AgentSessionID,
		SpawnKey: "other-child", Title: "other", Arguments: []byte(`{"objective":"other"}`), AllowedTools: []string{},
		RootCheckpointThroughSequence: rootAgentCheckpointBaselineForTest(t, route.store, other.task.ID, other.task.OwnerID, other.fence.AgentSessionID)})
	if err != nil {
		t.Fatal(err)
	}
	otherDigest := saveStep5AgentChildCheckpoint(t, ctx, checkpoints, other, otherChild)
	otherRequest := request
	otherRequest.SessionID, otherRequest.ThroughDigest = otherChild.SessionID, otherDigest
	if _, err := checkpoints.ReadPage(ctx, otherRequest); err == nil {
		t.Fatal("another Task child checkpoint was accepted")
	}
	if _, err := route.store.pool.Exec(ctx, `UPDATE tasks SET auth_version=auth_version+1 WHERE id=$1`, root.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := checkpoints.ReadPage(ctx, request); err == nil {
		t.Fatal("revoked Task authorization was accepted")
	}
	if _, err := route.store.pool.Exec(ctx, `UPDATE tasks SET auth_version=auth_version-1,lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, root.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := checkpoints.ReadPage(ctx, request); err == nil {
		t.Fatal("expired Task lease was accepted")
	}
}

func TestPostgresCheckpointOldChildReadRequiresValidStopProof(t *testing.T) {
	f, wait := readyPlanChildWaitForRebind(t)
	ctx := context.Background()
	saveS03RootCheckpoint(t, f.agent, 0, 0, nil)
	key := make([]byte, 32)
	key[0] = 0x53
	authenticator, err := app.NewAgentStopAuthenticator(f.agent.fence.SupervisorID, key)
	if err != nil {
		t.Fatal(err)
	}
	instances, err := app.NewAgentInstanceService(f.agent.route.store, authenticator)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 32)
	nonce[0] = 0x39
	if _, err := instances.ConfirmStopped(ctx, signAgentLifecycleReceipt(t, key, f.agent.fence, nonce)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE tasks SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, wait.TaskID); err != nil {
		t.Fatal(err)
	}
	reclaimed, found, err := f.agent.route.store.ClaimNextTask(ctx, "checkpoint-recovery-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("reclaim Task: %v", err)
	}
	newFence := f.agent.fence
	newFence.AgentInstanceID, newFence.AgentGeneration = "checkpoint-recovery-instance", 0
	newFence.LeaseOwner, newFence.LeaseVersion = reclaimed.Lease.Owner, reclaimed.Lease.Version
	newNonce := make([]byte, 32)
	newNonce[0] = 0x62
	lease, _, err := instances.Start(ctx, app.AgentInstanceStart{Fence: newFence, SupervisorNonce: newNonce, LeaseDuration: app.MaxAgentLease})
	if err != nil {
		t.Fatal(err)
	}
	request := app.AgentCheckpointPageRequest{Fence: lease.Fence, SessionID: wait.ChildSessionID,
		From: 0, Through: wait.CheckpointThroughSequence, ThroughDigest: wait.CheckpointDigest}
	if _, err := f.checkpoints.ReadPage(ctx, request); err != nil {
		t.Fatalf("read stopped prior child checkpoint: %v", err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_agent_instances SET stop_receipt='tampered'
WHERE task_id=$1 AND agent_generation=$2`, wait.TaskID, f.agent.fence.AgentGeneration); err != nil {
		t.Fatal(err)
	}
	if _, err := f.checkpoints.ReadPage(ctx, request); err == nil {
		t.Fatal("old checkpoint accepted a corrupted stop proof")
	}
}
