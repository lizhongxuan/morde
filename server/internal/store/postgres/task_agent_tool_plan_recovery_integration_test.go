package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestAgentDelegateRequestHashBindsPlanAndBusinessArguments(t *testing.T) {
	const request = `{"morde_plan_revision":1,"morde_plan_step_id":"work","objective":"review","tool_names":["morde_task_wait"]}`
	want := sha256.Sum256([]byte(`{"arguments":{"objective":"review","tool_names":["morde_task_wait"]},"morde_plan_step_id":"work","morde_plan_revision":1}`))
	actual, err := agentDelegateRequestHash(request)
	if err != nil || actual != want {
		t.Fatalf("delegate identity does not match stored child hash: %v", err)
	}
	for _, changed := range []string{
		`{"morde_plan_revision":2,"morde_plan_step_id":"work","objective":"review","tool_names":["morde_task_wait"]}`,
		`{"morde_plan_revision":1,"morde_plan_step_id":"other","objective":"review","tool_names":["morde_task_wait"]}`,
		`{"morde_plan_revision":1,"morde_plan_step_id":"work","objective":"modify","tool_names":["morde_task_wait"]}`,
	} {
		if hash, err := agentDelegateRequestHash(changed); err != nil || hash == want {
			t.Fatalf("changed delegate identity was accepted: %v", err)
		}
	}
	if _, err := agentDelegateRequestHash(`{"morde_plan_step_id":"work"}`); err == nil {
		t.Fatal("incomplete delegate plan selection was accepted")
	}
	const legacy = `{"objective":"review"}`
	if hash, err := agentDelegateRequestHash(legacy); err != nil || hash != sha256.Sum256([]byte(legacy)) {
		t.Fatalf("legacy delegate identity changed: %v", err)
	}
}

func TestTaskPlanUpdateRecoveryRequiresExactPersistedReceipt(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "plan-update-recovery-receipt", false)
	saveS03RootCheckpoint(t, fixture, 0, 0, nil)
	call := fixture.call("plan-recovery-call", "morde_task_plan_update", `{"goal":"complete authorized work"}`)
	if admission, err := fixture.route.store.AdmitAgentToolCall(ctx, call, false); err != nil || admission.Status != app.AgentToolCallAdmitted {
		t.Fatalf("initial plan admission: status=%q err=%v", admission.Status, err)
	}
	plan := task.Plan{TaskRevision: *fixture.task.CurrentRevision, Revision: 1, Goal: "Complete authorized work",
		Scope: "Authorized scope", VerificationMethod: "Review output", CostEstimateState: "unknown",
		Steps: []task.PlanStep{{ID: "work", Title: "Perform work", Status: task.PlanStepPending}}}
	var stepSequence int64
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT COALESCE(MAX(sequence),0)+1 FROM task_steps WHERE task_id=$1`, fixture.task.ID).Scan(&stepSequence); err != nil {
		t.Fatal(err)
	}
	progress := postgresCloudDSHTaskPlanProgress(t, fixture.task, fixture.fence, plan, call.CallID, mustID(t, domain.NewStepID), stepSequence)
	digest, err := app.AgentToolCallRequestDigest(call)
	if err != nil {
		t.Fatal(err)
	}
	progress.ToolCall.RequestDigest = digest[:]
	if _, err := fixture.route.store.CommitTaskProgress(ctx, progress); err != nil {
		t.Fatalf("commit exact plan: %v", err)
	}
	if err := fixture.route.store.RecordAgentToolCallUsage(ctx, call, app.AgentToolCallUsageSettled, app.AgentToolUsageEvidenceWorkerResult); err != nil {
		t.Fatalf("settle plan call: %v", err)
	}
	saveS03RootCheckpoint(t, fixture, 1, 1, nil)
	key := make([]byte, 32)
	key[0] = 0x53
	authenticator, err := app.NewAgentStopAuthenticator(fixture.fence.SupervisorID, key)
	if err != nil {
		t.Fatal(err)
	}
	instances, err := app.NewAgentInstanceService(fixture.route.store, authenticator)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 32)
	nonce[0] = 0x39
	if _, err := instances.ConfirmStopped(ctx, signAgentLifecycleReceipt(t, key, fixture.fence, nonce)); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	reclaimed, found, err := fixture.route.store.ClaimNextTask(ctx, "plan-recovery-worker", time.Minute)
	if err != nil || !found || reclaimed.ID != fixture.task.ID {
		t.Fatalf("claim recovery: found=%t err=%v", found, err)
	}
	newFence := fixture.fence
	newFence.AgentInstanceID, newFence.AgentGeneration = "plan-recovery-instance", 0
	newFence.LeaseOwner, newFence.LeaseVersion = reclaimed.Lease.Owner, reclaimed.Lease.Version
	newNonce := make([]byte, 32)
	newNonce[0] = 0x61
	lease, _, err := instances.Start(ctx, app.AgentInstanceStart{Fence: newFence, SupervisorNonce: newNonce, LeaseDuration: app.MaxAgentLease})
	if err != nil {
		t.Fatal(err)
	}
	newCall := call
	newModelFence := *call.TaskFence
	newModelFence.AgentInstanceID, newModelFence.AgentGeneration = lease.Fence.AgentInstanceID, lease.Fence.AgentGeneration
	newModelFence.LeaseOwner, newModelFence.LeaseVersion, newModelFence.ThroughSequence = lease.Fence.LeaseOwner, lease.Fence.LeaseVersion, 1
	newCall.TaskFence = &newModelFence
	check := func(candidate app.ModelToolCall, want bool) {
		t.Helper()
		err := fixture.route.store.WithTx(ctx, func(tx pgx.Tx) error {
			value := *candidate.TaskFence
			got, err := taskPlanUpdateCallWasSettled(ctx, tx, value, value.AgentRootSessionID, app.AgentOperationKey(candidate.CallID), candidate)
			if err != nil || got != want {
				t.Fatalf("plan receipt match=%t want=%t err=%v", got, want, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	check(newCall, true)
	changed := newCall
	changed.Arguments = `{"goal":"different work"}`
	check(changed, false)
	changed = newCall
	changed.CallID = "different-call"
	check(changed, false)
	changed = newCall
	oldCheckpoint := *newCall.TaskFence
	oldCheckpoint.ThroughSequence = 0
	changed.TaskFence = &oldCheckpoint
	check(changed, false)
	changed = newCall
	wrongSession := *newCall.TaskFence
	wrongSession.AgentRootSessionID, wrongSession.AgentSessionID = "different-root", "different-root"
	changed.TaskFence = &wrongSession
	check(changed, false)
	for _, mutate := range []func(*app.ModelTaskFence){
		func(f *app.ModelTaskFence) { f.AuthorizationVersion++ },
		func(f *app.ModelTaskFence) { f.LeaseOwner = "stale-worker" },
	} {
		changed = newCall
		incorrect := *newCall.TaskFence
		mutate(&incorrect)
		changed.TaskFence = &incorrect
		if _, err := fixture.route.store.AdmitAgentToolCall(ctx, changed, true); err == nil {
			t.Fatal("recovery admitted a revoked authorization or stale lease")
		}
	}
	rollback := errors.New("roll back test event")
	err = fixture.route.store.WithTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE task_agent_instances SET stop_receipt='tampered' WHERE task_id=$1 AND agent_generation=$2`, fixture.task.ID, fixture.fence.AgentGeneration); err != nil {
			return err
		}
		matched, err := taskPlanUpdateCallWasSettled(ctx, tx, newModelFence, newModelFence.AgentRootSessionID, app.AgentOperationKey(newCall.CallID), newCall)
		if err != nil || matched {
			t.Fatalf("invalid old stop proof was accepted: matched=%t err=%v", matched, err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("stop-proof test transaction: %v", err)
	}
	err = fixture.route.store.WithTx(ctx, func(tx pgx.Tx) error {
		newer := plan
		newer.Revision = 2
		newer.Goal = "A different current plan"
		other := postgresCloudDSHTaskPlanProgress(t, fixture.task, fixture.fence, newer, "other-plan", mustID(t, domain.NewStepID), stepSequence+1)
		if _, err := tx.Exec(ctx, `INSERT INTO task_events(task_id,sequence,event_type,payload)
SELECT $1,COALESCE(MAX(sequence),0)+1,'task.plan',$2 FROM task_events WHERE task_id=$1`, fixture.task.ID, other.Event.Payload); err != nil {
			return err
		}
		matched, err := taskPlanUpdateCallWasSettled(ctx, tx, newModelFence, newModelFence.AgentRootSessionID, app.AgentOperationKey(newCall.CallID), newCall)
		if err != nil || matched {
			t.Fatalf("old receipt accepted after plan changed: matched=%t err=%v", matched, err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("changed-plan test transaction: %v", err)
	}
	if admission, err := fixture.route.store.AdmitAgentToolCall(ctx, newCall, true); err != nil || admission.Status != app.AgentToolCallAdmitted {
		t.Fatalf("exact completed plan could not be re-admitted: status=%q err=%v", admission.Status, err)
	}
}
