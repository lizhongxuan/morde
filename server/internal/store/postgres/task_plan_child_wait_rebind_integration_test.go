package postgres

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

func readyPlanChildWaitForRebind(t *testing.T) (taskPlanStepWaitFixture, app.TaskPlanStepWait) {
	t.Helper()
	f := newTaskPlanStepWaitFixture(t)
	wait, _ := f.register(t, "a", time.Now().UTC().Truncate(time.Microsecond))
	f.bind(t, wait, "rebind-source")
	f.activate(t, wait)
	ingress, err := app.NewTaskWaitEventIngress(f.agent.route.store, f.agent.route.store)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := ingress.Record(context.Background(), taskPlanWaitEvent(t, wait, "rebind-source")); err != nil || !ok {
		t.Fatalf("make wait ready: accepted=%t err=%v", ok, err)
	}
	return f, wait
}

func TestTaskPlanChildWaitRebindRetainsSameAttemptAndRejectsPendingCalls(t *testing.T) {
	f, wait := readyPlanChildWaitForRebind(t)
	ctx := context.Background()
	request := app.TaskPlanChildWaitRebind{Fence: f.agent.fence, AttemptID: wait.AttemptID, WaitSequence: wait.WaitSequence}
	replayed, err := f.agent.route.store.RebindTaskPlanChildWait(ctx, request)
	if err != nil || replayed {
		t.Fatalf("initial same-instance wake: replay=%t err=%v", replayed, err)
	}
	replayed, err = f.agent.route.store.RebindTaskPlanChildWait(ctx, request)
	if err != nil || !replayed {
		t.Fatalf("same wake replay: replay=%t err=%v", replayed, err)
	}
	var state, child, attempt string
	var count int
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT w.state,w.child_session_id,w.attempt_id,
(SELECT count(*) FROM task_plan_node_attempts WHERE task_id=w.task_id AND plan_step_id=w.plan_step_id)
FROM task_plan_step_waits w WHERE w.task_id=$1 AND w.wait_seq=$2`, wait.TaskID, wait.WaitSequence).
		Scan(&state, &child, &attempt, &count); err != nil || state != "ready" || child != wait.ChildSessionID || attempt != wait.AttemptID || count != 1 {
		t.Fatalf("wake lost original identity: state=%q count=%d err=%v", state, count, err)
	}
	call := f.agent.call("other-child-pending-call", "unsettled_tool", `{}`)
	callFence := *call.TaskFence
	callFence.AgentSessionID, callFence.AgentRootSessionID, callFence.ThroughSequence = wait.ChildSessionID, f.agent.fence.AgentSessionID, 0
	call.TaskFence = &callFence
	if admitted, err := f.agent.route.store.AdmitAgentToolCall(ctx, call, false); err != nil || admitted.Status != app.AgentToolCallAdmitted {
		t.Fatalf("admit separate child call: status=%q err=%v", admitted.Status, err)
	}
	if _, err := f.agent.route.store.RebindTaskPlanChildWait(ctx, request); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("wake accepted another unconfirmed child call: %v", err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_agent_tool_call_usage SET state='not_dispatched',
not_dispatched_at=clock_timestamp() WHERE task_id=$1 AND operation_key=$2`, wait.TaskID, app.AgentOperationKey(call.CallID)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_steps SET status='unknown' WHERE task_id=$1 AND id=(
SELECT step_id FROM task_agent_sessions WHERE task_id=$1 AND session_id=$2)`, wait.TaskID, wait.ChildSessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.agent.route.store.RebindTaskPlanChildWait(ctx, request); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("wake accepted an unknown child: %v", err)
	}
}

func TestTaskPlanChildWaitRebindRequiresStoppedPriorInstance(t *testing.T) {
	f, wait := readyPlanChildWaitForRebind(t)
	ctx := context.Background()
	// The root checkpoint and a signed stop receipt are required by the real
	// Agent instance lifecycle before the new lease may restart the session.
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
	oldNonce := make([]byte, 32)
	oldNonce[0] = 0x39
	if _, err := instances.ConfirmStopped(ctx, signAgentLifecycleReceipt(t, key, f.agent.fence, oldNonce)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE tasks SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, wait.TaskID); err != nil {
		t.Fatal(err)
	}
	reclaimed, found, err := f.agent.route.store.ClaimNextTask(ctx, "step-wait-recovery-worker", time.Minute)
	if err != nil || !found || reclaimed.ID != wait.TaskID {
		t.Fatalf("reclaim waiting Task: found=%t err=%v", found, err)
	}
	newFence := f.agent.fence
	newFence.AgentInstanceID, newFence.AgentGeneration = "step-wait-recovery-instance", 0
	newFence.LeaseOwner, newFence.LeaseVersion = reclaimed.Lease.Owner, reclaimed.Lease.Version
	newNonce := make([]byte, 32)
	newNonce[0] = 0x61
	lease, _, err := instances.Start(ctx, app.AgentInstanceStart{Fence: newFence, SupervisorNonce: newNonce, LeaseDuration: app.MaxAgentLease})
	if err != nil {
		t.Fatalf("start replacement Agent: %v", err)
	}
	request := app.TaskPlanChildWaitRebind{Fence: lease.Fence, AttemptID: wait.AttemptID, WaitSequence: wait.WaitSequence}
	var stopReceipt []byte
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT stop_receipt FROM task_agent_instances WHERE task_id=$1 AND agent_generation=$2`,
		wait.TaskID, f.agent.fence.AgentGeneration).Scan(&stopReceipt); err != nil {
		t.Fatal(err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_agent_instances SET stop_receipt='tampered' WHERE task_id=$1 AND agent_generation=$2`,
		wait.TaskID, f.agent.fence.AgentGeneration); err != nil {
		t.Fatal(err)
	}
	if _, err := f.agent.route.store.RebindTaskPlanChildWait(ctx, request); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("wake accepted invalid old stop proof: %v", err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_agent_instances SET stop_receipt=$3 WHERE task_id=$1 AND agent_generation=$2`,
		wait.TaskID, f.agent.fence.AgentGeneration, stopReceipt); err != nil {
		t.Fatal(err)
	}
	oldCall := f.agent.call(wait.CallID, app.CloudDSHTaskWaitToolName, `{"blocked_requirement_ids":["req"],"wake_event_types":["resource_changed"],"expires_after_seconds":172800,"expiry_action":"pause"}`)
	oldCallFence := *oldCall.TaskFence
	oldCallFence.AgentSessionID, oldCallFence.AgentRootSessionID, oldCallFence.ThroughSequence = wait.ChildSessionID, f.agent.fence.AgentSessionID, 0
	oldCall.TaskFence = &oldCallFence
	if err := f.agent.route.store.RecordAgentToolCallUsage(ctx, oldCall, app.AgentToolCallUsageSettled, app.AgentToolUsageEvidenceWorkerResult); err != nil {
		t.Fatal(err)
	}
	if _, err := f.agent.route.store.RebindTaskPlanChildWait(ctx, request); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("prior unverified result was adopted for new wake: %v", err)
	}
	// Restore the pre-result fixture after asserting the late-result boundary.
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_agent_tool_call_usage SET state='reserved',settled_at=NULL
WHERE task_id=$1 AND operation_key=$2`, wait.TaskID, app.AgentOperationKey(wait.CallID)); err != nil {
		t.Fatal(err)
	}
	if replayed, err := f.agent.route.store.RebindTaskPlanChildWait(ctx, request); err != nil || replayed {
		t.Fatalf("rebind original Attempt to replacement: replay=%t err=%v", replayed, err)
	}
	if replayed, err := f.agent.route.store.RebindTaskPlanChildWait(ctx, request); err != nil || !replayed {
		t.Fatalf("replacement rebind replay: replay=%t err=%v", replayed, err)
	}
	if err := f.agent.route.store.RecordAgentToolCallUsage(ctx, oldCall, app.AgentToolCallUsageSettled, app.AgentToolUsageEvidenceWorkerResult); domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("old Agent settled call after rebind: %v", err)
	}
	newCall := oldCall
	newCallFence := oldCallFence
	newCallFence.AgentInstanceID, newCallFence.AgentGeneration = lease.Fence.AgentInstanceID, lease.Fence.AgentGeneration
	newCallFence.LeaseOwner, newCallFence.LeaseVersion = lease.Fence.LeaseOwner, lease.Fence.LeaseVersion
	newCall.TaskFence = &newCallFence
	if err := f.agent.route.store.RecordAgentToolCallUsage(ctx, newCall, app.AgentToolCallUsageSettled, app.AgentToolUsageEvidenceWorkerResult); err != nil {
		t.Fatalf("replacement could not settle same waiting call: %v", err)
	}
	var state, attempt, child, instance string
	var version int64
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT w.state,w.attempt_id,w.child_session_id,a.agent_instance_id,a.lease_version
FROM task_plan_step_waits w JOIN task_plan_node_attempts a ON a.attempt_id=w.attempt_id WHERE w.task_id=$1 AND w.wait_seq=$2`,
		wait.TaskID, wait.WaitSequence).Scan(&state, &attempt, &child, &instance, &version); err != nil || state != "ready" ||
		attempt != wait.AttemptID || child != wait.ChildSessionID || instance != lease.Fence.AgentInstanceID || version != lease.Fence.LeaseVersion {
		t.Fatalf("replacement changed wait identity: state=%q instance=%q lease=%d err=%v", state, instance, version, err)
	}
	var eventID string
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT event_id FROM task_plan_step_wait_events
WHERE task_id=$1 AND wait_seq=$2`, wait.TaskID, wait.WaitSequence).Scan(&eventID); err != nil {
		t.Fatal(err)
	}
	resultText := `{"status":"ready"}`
	resultDigest := sha256.Sum256([]byte(resultText))
	payload := []byte(fmt.Sprintf(`{"header":{"id":%q},"from_seq":1,"events":[{"seq":1,"type":"tool/result","data":{"text":%q}}]}`,
		wait.ChildSessionID, resultText))
	checkpointDigest := sha256.Sum256(payload)
	consume := app.TaskPlanStepWaitConsumption{Fence: lease.Fence, TaskRevision: wait.TaskRevision, AttemptID: wait.AttemptID,
		WaitSequence: wait.WaitSequence, ChildSessionID: wait.ChildSessionID, EventID: eventID,
		CheckpointThrough: 1, CheckpointDigest: checkpointDigest[:], ResultDigest: resultDigest[:]}
	if _, err := f.agent.route.store.ConsumeTaskPlanStepWait(ctx, consume); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("wait consumed before new child checkpoint: %v", err)
	}
	checkpointFence := app.AgentCheckpointFence{TaskID: lease.Fence.TaskID, OwnerID: lease.Fence.OwnerID, InitiatorID: lease.Fence.InitiatorID,
		AgentInstanceID: lease.Fence.AgentInstanceID, AgentGeneration: lease.Fence.AgentGeneration,
		AgentSessionID: wait.ChildSessionID, AgentRootSessionID: lease.Fence.AgentSessionID,
		AuthorizationVersion: lease.Fence.AuthorizationVersion, LeaseOwner: lease.Fence.LeaseOwner,
		LeaseVersion: lease.Fence.LeaseVersion, EngineVersion: lease.Fence.EngineVersion, ProfileVersion: lease.Fence.ProfileVersion}
	if _, err := f.checkpoints.Save(ctx, app.AgentCheckpointCommand{Fence: checkpointFence, From: 1, Through: 1,
		Digest: checkpointDigest[:], Payload: payload}); err != nil {
		t.Fatalf("save post-wake child checkpoint: %v", err)
	}
	wrongEvent := consume
	wrongEvent.EventID = mustID(t, domain.NewOperationID)
	if _, err := f.agent.route.store.ConsumeTaskPlanStepWait(ctx, wrongEvent); err == nil {
		t.Fatal("wait consumed a different event")
	}
	wrongCheckpoint := consume
	wrongCheckpoint.CheckpointDigest = make([]byte, 32)
	if _, err := f.agent.route.store.ConsumeTaskPlanStepWait(ctx, wrongCheckpoint); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("wait consumed an invalid checkpoint: %v", err)
	}
	// Simulates the receipt passed by a trusted Worker after it has decoded and
	// checked the result in the new checkpoint. Worker wiring has its own test.
	if replayed, err := f.agent.route.store.ConsumeTaskPlanStepWait(ctx, consume); err != nil || replayed {
		t.Fatalf("consume checkpointed wake: replay=%t err=%v", replayed, err)
	}
	if replayed, err := f.agent.route.store.ConsumeTaskPlanStepWait(ctx, consume); err != nil || !replayed {
		t.Fatalf("replay checkpointed wake: replay=%t err=%v", replayed, err)
	}
	changed := consume
	changed.ResultDigest = make([]byte, 32)
	if _, err := f.agent.route.store.ConsumeTaskPlanStepWait(ctx, changed); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("changed wake result accepted on replay: %v", err)
	}
}

func TestTaskPlanChildWaitRebindBeforeWakePreservesWaitIdentity(t *testing.T) {
	for _, wantState := range []string{"prepared", "active"} {
		t.Run(wantState, func(t *testing.T) {
			f := newTaskPlanStepWaitFixture(t)
			ctx := context.Background()
			wait, _ := f.register(t, "a", time.Now().UTC().Truncate(time.Microsecond))
			if wantState == "active" {
				f.bind(t, wait, "pending-recovery-source")
				f.activate(t, wait)
			}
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
			reclaimed, found, err := f.agent.route.store.ClaimNextTask(ctx, "pending-wait-recovery-worker", time.Minute)
			if err != nil || !found {
				t.Fatalf("reclaim pending wait Task: %v", err)
			}
			newFence := f.agent.fence
			newFence.AgentInstanceID, newFence.AgentGeneration = "pending-wait-recovery-instance", 0
			newFence.LeaseOwner, newFence.LeaseVersion = reclaimed.Lease.Owner, reclaimed.Lease.Version
			newNonce := make([]byte, 32)
			newNonce[0] = 0x64
			lease, _, err := instances.Start(ctx, app.AgentInstanceStart{Fence: newFence, SupervisorNonce: newNonce, LeaseDuration: app.MaxAgentLease})
			if err != nil {
				t.Fatal(err)
			}
			request := app.TaskPlanChildWaitRebind{Fence: lease.Fence, AttemptID: wait.AttemptID, WaitSequence: wait.WaitSequence}
			if replayed, err := f.agent.route.store.RebindTaskPlanChildWait(ctx, request); err != nil || replayed {
				t.Fatalf("rebind %s wait: replay=%t err=%v", wantState, replayed, err)
			}
			var state, attempt, child, instance string
			if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT w.state,w.attempt_id,w.child_session_id,a.agent_instance_id
FROM task_plan_step_waits w JOIN task_plan_node_attempts a ON a.attempt_id=w.attempt_id WHERE w.task_id=$1 AND w.wait_seq=$2`,
				wait.TaskID, wait.WaitSequence).Scan(&state, &attempt, &child, &instance); err != nil || state != wantState ||
				attempt != wait.AttemptID || child != wait.ChildSessionID || instance != lease.Fence.AgentInstanceID {
				t.Fatalf("rebound wait state=%q attempt=%q child=%q instance=%q err=%v", state, attempt, child, instance, err)
			}
			if wantState == "prepared" {
				activated, err := f.agent.route.store.ActivateTaskPlanStepWait(ctx, app.TaskPlanStepWaitActivation{
					Fence: lease.Fence, TaskRevision: wait.TaskRevision, AttemptID: wait.AttemptID, WaitSequence: wait.WaitSequence})
				if err != nil || string(activated.State) != "active" {
					t.Fatalf("activate recovered prepared wait: %+v err=%v", activated, err)
				}
			}
		})
	}
}
