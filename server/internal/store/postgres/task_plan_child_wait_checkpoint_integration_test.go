package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

// The Worker independently verifies the exact call/result before constructing
// this internal receipt. This test exercises the DB atomicity and fences.
func TestPlanChildWaitCheckpointConsumptionIsAtomic(t *testing.T) {
	f, wait := readyPlanChildWaitForRebind(t)
	ctx := context.Background()
	request := app.TaskPlanChildWaitRebind{Fence: f.agent.fence, AttemptID: wait.AttemptID, WaitSequence: wait.WaitSequence}
	if _, err := f.agent.route.store.RebindTaskPlanChildWait(ctx, request); err != nil {
		t.Fatal(err)
	}
	var eventID string
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT event_id FROM task_plan_step_wait_events
WHERE task_id=$1 AND wait_seq=$2`, wait.TaskID, wait.WaitSequence).Scan(&eventID); err != nil {
		t.Fatal(err)
	}
	result := "A matching event arrived; re-check the condition."
	resultDigest := sha256.Sum256([]byte(result))
	payload := []byte(fmt.Sprintf(`{"header":{"id":%q},"from_seq":1,"events":[{"seq":1,"type":"tool/result","data":{"text":%q}}]}`, wait.ChildSessionID, result))
	digest := sha256.Sum256(payload)
	receipt := app.TaskPlanStepWaitConsumption{Fence: f.agent.fence, TaskRevision: wait.TaskRevision, AttemptID: wait.AttemptID,
		WaitSequence: wait.WaitSequence, ChildSessionID: wait.ChildSessionID, EventID: eventID, CheckpointThrough: 1,
		CheckpointDigest: digest[:], ResultDigest: resultDigest[:]}
	checkpointFence := app.AgentCheckpointFence{TaskID: f.agent.fence.TaskID, OwnerID: f.agent.fence.OwnerID,
		InitiatorID: f.agent.fence.InitiatorID, AgentInstanceID: f.agent.fence.AgentInstanceID, AgentGeneration: f.agent.fence.AgentGeneration,
		AgentSessionID: wait.ChildSessionID, AgentRootSessionID: f.agent.fence.AgentSessionID,
		AuthorizationVersion: f.agent.fence.AuthorizationVersion, LeaseOwner: f.agent.fence.LeaseOwner,
		LeaseVersion: f.agent.fence.LeaseVersion, EngineVersion: f.agent.fence.EngineVersion, ProfileVersion: f.agent.fence.ProfileVersion}
	command := app.AgentCheckpointCommand{Fence: checkpointFence, From: 1, Through: 1, Digest: digest[:], Payload: payload, PlanChildWait: &receipt}
	forged := command
	wrongReceipt := receipt
	wrongReceipt.EventID = mustID(t, domain.NewOperationID)
	forged.PlanChildWait = &wrongReceipt
	if _, err := f.checkpoints.Save(ctx, forged); err == nil {
		t.Fatal("checkpoint with wrong wake event committed")
	}
	var head int64
	var state, usage string
	var checkpoints int
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT child.checkpoint_through_seq,w.state,usage.state,
(SELECT count(*) FROM task_agent_checkpoints c WHERE c.task_id=w.task_id AND c.agent_session_id=w.child_session_id AND c.through_seq=1)
FROM task_plan_step_waits w JOIN task_agent_sessions child ON child.task_id=w.task_id AND child.session_id=w.child_session_id
JOIN task_agent_tool_call_usage usage ON usage.task_id=w.task_id AND usage.operation_key=$3
WHERE w.task_id=$1 AND w.wait_seq=$2`, wait.TaskID, wait.WaitSequence, app.AgentOperationKey(wait.CallID)).
		Scan(&head, &state, &usage, &checkpoints); err != nil || head != 0 || state != "ready" || usage != "reserved" || checkpoints != 0 {
		t.Fatalf("failed receipt leaked a partial write: head=%d wait=%q usage=%q checkpoints=%d err=%v", head, state, usage, checkpoints, err)
	}
	if replayed, err := f.checkpoints.Save(ctx, command); err != nil || replayed {
		t.Fatalf("commit checkpoint+wait: replay=%t err=%v", replayed, err)
	}
	if replayed, err := f.checkpoints.Save(ctx, command); err != nil || !replayed {
		t.Fatalf("replay checkpoint+wait: replay=%t err=%v", replayed, err)
	}
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT child.checkpoint_through_seq,w.state,usage.state,
(SELECT count(*) FROM task_agent_checkpoints c WHERE c.task_id=w.task_id AND c.agent_session_id=w.child_session_id AND c.through_seq=1)
FROM task_plan_step_waits w JOIN task_agent_sessions child ON child.task_id=w.task_id AND child.session_id=w.child_session_id
JOIN task_agent_tool_call_usage usage ON usage.task_id=w.task_id AND usage.operation_key=$3
WHERE w.task_id=$1 AND w.wait_seq=$2`, wait.TaskID, wait.WaitSequence, app.AgentOperationKey(wait.CallID)).
		Scan(&head, &state, &usage, &checkpoints); err != nil || head != 1 || state != "consumed" || usage != "settled" || checkpoints != 1 {
		t.Fatalf("checkpoint and consumption diverged: head=%d wait=%q usage=%q checkpoints=%d err=%v", head, state, usage, checkpoints, err)
	}
	changed := receipt
	changed.ResultDigest = make([]byte, 32)
	command.PlanChildWait = &changed
	if _, err := f.checkpoints.Save(ctx, command); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("changed receipt replay: %v", err)
	}
	// Receipt is internal-only: JSON from IPC or clients cannot set it.
	var decoded app.AgentCheckpointCommand
	if err := json.Unmarshal([]byte(`{"PlanChildWait":{"WaitSequence":99}}`), &decoded); err != nil || decoded.PlanChildWait != nil {
		t.Fatalf("external checkpoint JSON could set a verified receipt: %v", err)
	}
	// Simulate process stop after the transaction committed, then use the real
	// Agent lifecycle to read the exact persisted child checkpoint under a new fence.
	saveS03RootCheckpoint(t, f.agent, 0, 0, nil)
	key := make([]byte, 32)
	key[0] = 0x53
	auth, err := app.NewAgentStopAuthenticator(f.agent.fence.SupervisorID, key)
	if err != nil {
		t.Fatal(err)
	}
	instances, err := app.NewAgentInstanceService(f.agent.route.store, auth)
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
	reclaimed, found, err := f.agent.route.store.ClaimNextTask(ctx, "atomic-wait-recovery-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("reclaim committed wake Task: %v", err)
	}
	newFence := f.agent.fence
	newFence.AgentInstanceID, newFence.AgentGeneration = "atomic-wait-recovery-instance", 0
	newFence.LeaseOwner, newFence.LeaseVersion = reclaimed.Lease.Owner, reclaimed.Lease.Version
	newNonce := make([]byte, 32)
	newNonce[0] = 0x63
	lease, _, err := instances.Start(ctx, app.AgentInstanceStart{Fence: newFence, SupervisorNonce: newNonce, LeaseDuration: app.MaxAgentLease})
	if err != nil {
		t.Fatal(err)
	}
	page, err := f.checkpoints.ReadPage(ctx, app.AgentCheckpointPageRequest{Fence: lease.Fence, SessionID: wait.ChildSessionID,
		From: 1, Through: 1, ThroughDigest: digest[:]})
	if err != nil || string(page.Payload) != string(payload) {
		t.Fatalf("committed child checkpoint not recoverable: %v", err)
	}
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT state FROM task_plan_step_waits WHERE task_id=$1 AND wait_seq=$2`, wait.TaskID, wait.WaitSequence).
		Scan(&state); err != nil || state != "consumed" {
		t.Fatalf("committed wait not retained: %q err=%v", state, err)
	}
}
