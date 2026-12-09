package postgres

import (
	"context"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/schedule"
	"morde/server/internal/domain/task"
)

func TestTaskPlanStepWaitScheduleBindsAndKeepsDeliveredReceiptAuthorized(t *testing.T) {
	f := newTaskPlanStepWaitFixtureWithSteps(t, []task.PlanStep{{ID: "a", Title: "Wait for follow-up", Status: task.PlanStepPending}})
	ctx := context.Background()
	wait, _ := f.register(t, "a", time.Now().UTC().Truncate(time.Microsecond))
	f.activate(t, wait)
	scheduledAt := time.Now().UTC().Add(-2 * time.Second).Truncate(time.Second)
	timing := schedule.Timing{Kind: schedule.TimingOnce, RunAt: scheduledAt.Format(time.RFC3339), TimeZone: "UTC"}
	occurrence, err := schedule.FirstOccurrence(timing, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	newSchedule := func(spec schedule.FollowupSpec) (schedule.Schedule, app.IdempotencyRecord) {
		id := mustID(t, schedule.NewID)
		value := schedule.Schedule{ID: id, OwnerID: wait.OwnerID, Version: 1, Status: schedule.StatusEnabled,
			ExecutionEpoch: 1, ModelID: "model-test", Title: "Recheck step", Objective: "check the waiting step",
			FileDeliveryIntent: task.FileDeliveryNone, Timing: timing, Budget: task.Budget{ActiveSeconds: 300, ToolCalls: 10, ModelTokens: 5000},
			Authorization: task.Authorization{Kind: string(identity.KindSession), TokenID: testSessionTokenID(wait.OwnerID)},
			MisfirePolicy: schedule.MisfireRunOnce, NextOccurrenceKey: occurrence.Key, NextRunAt: occurrence.ScheduledAt,
			NextCheckAt: &occurrence.CheckAt, Followup: &schedule.Followup{FollowupSpec: spec}}
		record := testIdempotency(wait.OwnerID, "schedule.create", "step-followup-"+id)
		record.ResourceID = id
		return value, record
	}
	spec := schedule.FollowupSpec{ConversationID: f.current.ConversationID, TaskID: wait.TaskID,
		TaskRevision: wait.TaskRevision, WaitSequence: wait.WaitSequence, EventType: "resource_changed"}
	wrong := spec
	wrong.EventType = "device_online"
	wrongSchedule, wrongRecord := newSchedule(wrong)
	if _, _, err := f.agent.route.store.CreateSchedule(ctx, wrongSchedule, wrongRecord); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("Schedule bound unregistered event: %v", err)
	}
	value, record := newSchedule(spec)
	created, replayed, err := f.agent.route.store.CreateSchedule(ctx, value, record)
	if err != nil || replayed || created.Followup == nil {
		t.Fatalf("create Schedule follow-up: replay=%t err=%v", replayed, err)
	}
	var bindings int
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_plan_step_wait_sources
WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3 AND source_kind='schedule' AND source_id=$4
 AND source_authorization_version=1 AND event_type='resource_changed'`, wait.TaskID, wait.TaskRevision,
		wait.WaitSequence, value.ID).Scan(&bindings); err != nil || bindings != 1 {
		t.Fatalf("Schedule binding was not atomic: count=%d err=%v", bindings, err)
	}
	saveS03RootCheckpoint(t, f.agent, 0, 0, nil)
	stopTaskPlanStepWaitAgent(t, f)
	if err := f.agent.route.store.ReleaseTaskPlanStepWaits(ctx, taskPlanStepWaitReleaseCommand(t, f)); err != nil {
		t.Fatal(err)
	}
	commit := app.ScheduleOccurrenceCommit{ScheduleID: created.ID, OwnerID: wait.OwnerID,
		ExpectedVersion: created.Version, ExpectedEpoch: created.ExecutionEpoch,
		Occurrence: schedule.Occurrence{Key: occurrence.Key, ScheduledAt: occurrence.ScheduledAt, CheckAt: occurrence.CheckAt, Status: schedule.RunQueued}}
	run, committed, err := f.agent.route.store.CommitScheduleOccurrence(ctx, commit)
	if err != nil || !committed || run.FollowupReceiptID == "" {
		t.Fatalf("commit Schedule occurrence: committed=%t run=%+v err=%v", committed, run, err)
	}
	leaseOwner := mustID(t, domain.NewOperationID)
	receipts, err := f.agent.route.store.ClaimDueScheduleFollowupReceipts(ctx, leaseOwner, time.Now().UTC().Add(time.Second), 1)
	if err != nil || len(receipts) != 1 || !receipts[0].ConfigurationCurrent {
		t.Fatalf("claim Schedule receipt: %+v %v", receipts, err)
	}
	ingress, err := app.NewTaskWaitEventIngress(f.agent.route.store, f.agent.route.store)
	if err != nil {
		t.Fatal(err)
	}
	event := taskPlanWaitEvent(t, wait, value.ID)
	event.SourceKind, event.SourceAuthorizationVersion, event.EventID = task.TaskWaitEventSourceSchedule, 1, mustID(t, domain.NewOperationID)
	if accepted, err := ingress.Record(ctx, event); accepted {
		t.Fatalf("invented Schedule receipt woke wait: accepted=%t err=%v", accepted, err)
	}
	event.EventID = receipts[0].ID
	if accepted, err := ingress.Record(ctx, event); err != nil || !accepted {
		t.Fatalf("record Schedule receipt: accepted=%t err=%v", accepted, err)
	}
	if err := f.agent.route.store.CompleteScheduleFollowupReceipt(ctx, receipts[0].ID, leaseOwner,
		app.ScheduleFollowupReceiptResult{Status: schedule.FollowupReceiptDispatched}); err != nil {
		t.Fatalf("complete Schedule receipt: %v", err)
	}
	var sourceEnabled, followupEnabled bool
	if err := f.agent.route.store.pool.QueryRow(ctx, `SELECT source.enabled,followup.enabled FROM schedule_followups followup
JOIN task_wait_event_sources source ON source.owner_id=followup.owner_id AND source.source_kind='schedule' AND source.source_id=followup.schedule_id
WHERE followup.schedule_id=$1 AND followup.owner_id=$2`, created.ID, wait.OwnerID).Scan(&sourceEnabled, &followupEnabled); err != nil || !sourceEnabled || followupEnabled {
		t.Fatalf("completed Schedule lost wake authorization or remained enabled: source=%t followup=%t err=%v", sourceEnabled, followupEnabled, err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_wait_event_sources SET enabled=false
WHERE owner_id=$1 AND source_kind='schedule' AND source_id=$2`, wait.OwnerID, created.ID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := f.agent.route.store.ClaimNextTask(ctx, "revoked-schedule-step-wait", time.Minute); err != nil || found {
		t.Fatalf("revoked Schedule allowed claim: found=%t err=%v", found, err)
	}
	if _, err := f.agent.route.store.pool.Exec(ctx, `UPDATE task_wait_event_sources SET enabled=true
WHERE owner_id=$1 AND source_kind='schedule' AND source_id=$2`, wait.OwnerID, created.ID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := f.agent.route.store.ClaimNextTask(ctx, "schedule-step-wait-worker", time.Minute); err != nil || !found {
		t.Fatalf("delivered Schedule event did not allow claim: found=%t err=%v", found, err)
	}
}
