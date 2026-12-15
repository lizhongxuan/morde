package postgres

import (
	"sync"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/schedule"
	"morde/server/internal/domain/task"
)

func TestPostgresScheduleFollowupOccurrenceCreatesOneStableReceiptAndWakesExactWait(t *testing.T) {
	fixture := newTaskExternalWaitFixture(t)
	store, ctx := fixture.store, fixture.ctx
	waitExpiry := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Microsecond)
	operationKey, err := domain.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	wait, err := store.RegisterTaskWait(ctx, fixture.registration(t, operationKey, waitExpiry))
	if err != nil {
		t.Fatalf("register target Task wait: %v", err)
	}
	commitTaskExternalWait(t, fixture, wait)
	if fixture.taskValue.CurrentRevision == nil {
		t.Fatal("target Task has no current revision")
	}
	followup := schedule.FollowupSpec{ConversationID: fixture.taskValue.ConversationID, TaskID: fixture.taskValue.ID,
		TaskRevision: *fixture.taskValue.CurrentRevision, WaitSequence: wait.WaitSequence, EventType: "workspace_changed"}
	scheduledAt := time.Now().UTC().Add(-2 * time.Second).Truncate(time.Second)
	timing := schedule.Timing{Kind: schedule.TimingOnce, RunAt: scheduledAt.Format(time.RFC3339), TimeZone: "UTC"}
	occurrence, err := schedule.FirstOccurrence(timing, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	ownerID := fixture.taskValue.OwnerID
	newSchedule := func(spec schedule.FollowupSpec) (schedule.Schedule, app.IdempotencyRecord) {
		t.Helper()
		id := mustID(t, schedule.NewID)
		value := schedule.Schedule{
			ID: id, OwnerID: ownerID, Version: 1, Status: schedule.StatusEnabled, ExecutionEpoch: 1,
			ModelID: "model-test", Title: "Resume blocked work", Objective: "continue the exact waiting task",
			FileDeliveryIntent: task.FileDeliveryNone, Timing: timing, Budget: task.Budget{ActiveSeconds: 300, ToolCalls: 10, ModelTokens: 5000},
			Authorization: task.Authorization{Kind: string(identity.KindSession), TokenID: testSessionTokenID(ownerID)},
			MisfirePolicy: schedule.MisfireRunOnce, NotificationEvents: []schedule.NotificationEvent{schedule.NotifyCompleted},
			NextOccurrenceKey: occurrence.Key, NextRunAt: occurrence.ScheduledAt, NextCheckAt: &occurrence.CheckAt,
			Followup: &schedule.Followup{FollowupSpec: spec},
		}
		record := testIdempotency(ownerID, "schedule.create", "schedule-followup-"+id)
		record.ResourceID = id
		return value, record
	}
	staleSpec := followup
	staleSpec.WaitSequence++
	staleValue, staleRecord := newSchedule(staleSpec)
	if _, _, err := store.CreateSchedule(ctx, staleValue, staleRecord); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("create Schedule for a different wait = %v, want conflict", err)
	}
	value, record := newSchedule(followup)
	created, replayed, err := store.CreateSchedule(ctx, value, record)
	if err != nil || replayed || created.Followup == nil || !created.Followup.Enabled || created.Followup.AuthorizationVersion != 1 ||
		created.OriginConversationID != "" {
		t.Fatalf("create exact-wait Schedule = %#v replayed=%t err=%v", created.Followup, replayed, err)
	}
	var tasksBefore int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE owner_id=$1`, ownerID).Scan(&tasksBefore); err != nil {
		t.Fatal(err)
	}
	commit := app.ScheduleOccurrenceCommit{ScheduleID: created.ID, OwnerID: ownerID, ExpectedVersion: created.Version,
		ExpectedEpoch: created.ExecutionEpoch, Occurrence: schedule.Occurrence{Key: occurrence.Key, ScheduledAt: occurrence.ScheduledAt,
			CheckAt: occurrence.CheckAt, Status: schedule.RunQueued}, NotificationEvents: created.NotificationEvents}
	start := make(chan struct{})
	type outcome struct {
		run       schedule.Run
		committed bool
		err       error
	}
	results := make(chan outcome, 2)
	var group sync.WaitGroup
	for range 2 {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			run, committed, err := store.CommitScheduleOccurrence(ctx, commit)
			results <- outcome{run: run, committed: committed, err: err}
		}()
	}
	close(start)
	group.Wait()
	close(results)
	var run schedule.Run
	committedCount := 0
	for result := range results {
		if result.err != nil {
			t.Fatalf("commit follow-up occurrence: %v", result.err)
		}
		if result.committed {
			committedCount++
			run = result.run
		}
	}
	if committedCount != 1 || run.TaskID != nil || run.Status != schedule.RunFollowupPending ||
		!domain.ValidOperationID(run.FollowupReceiptID) || run.FollowupStatus != schedule.FollowupReceiptPending {
		t.Fatalf("concurrent follow-up commit = committed %d times, run=%#v", committedCount, run)
	}
	var tasksAfter, receipts int
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE owner_id=$1`, ownerID).Scan(&tasksAfter); err != nil {
		t.Fatal(err)
	}
	if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM schedule_followup_receipts WHERE schedule_id=$1`, created.ID).Scan(&receipts); err != nil {
		t.Fatal(err)
	}
	if tasksAfter != tasksBefore || receipts != 1 {
		t.Fatalf("follow-up created task or duplicate receipt: tasks %d -> %d, receipts %d", tasksBefore, tasksAfter, receipts)
	}
	leaseOwner, err := domain.NewOperationID()
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimDueScheduleFollowupReceipts(ctx, leaseOwner, time.Now().UTC().Add(time.Second), 10)
	if err != nil || len(claimed) != 1 || claimed[0].ID != run.FollowupReceiptID || !claimed[0].ConfigurationCurrent || claimed[0].Attempt != 1 {
		t.Fatalf("claim follow-up receipt = %#v err=%v", claimed, err)
	}
	ingress, err := app.NewTaskWaitEventIngress(store, store)
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := ingress.Record(ctx, app.TaskWaitEventIngressRequest{TaskID: claimed[0].TaskID, OwnerID: ownerID,
		TaskRevision: claimed[0].TaskRevision, WaitSequence: claimed[0].WaitSequence, EventID: claimed[0].ID,
		EventType: claimed[0].EventType, SourceKind: task.TaskWaitEventSourceSchedule, SourceID: claimed[0].ScheduleID,
		SourceAuthorizationVersion: claimed[0].SourceAuthorizationVersion})
	if err != nil || !accepted {
		t.Fatalf("record exact Task wait event = accepted %t err=%v", accepted, err)
	}
	if err := store.CompleteScheduleFollowupReceipt(ctx, claimed[0].ID, leaseOwner,
		app.ScheduleFollowupReceiptResult{Status: schedule.FollowupReceiptDispatched}); err != nil {
		t.Fatalf("complete follow-up receipt: %v", err)
	}
	loaded, err := store.GetSchedule(ctx, ownerID, created.ID)
	if err != nil || loaded.LastRun == nil || loaded.LastRun.FollowupStatus != schedule.FollowupReceiptDispatched ||
		loaded.LastRun.FollowupReceiptID != run.FollowupReceiptID || loaded.Followup == nil || loaded.Followup.Enabled {
		t.Fatalf("completed follow-up Schedule = %#v err=%v", loaded, err)
	}
	var waitState task.WaitState
	if err := store.pool.QueryRow(ctx, `SELECT state FROM task_external_waits WHERE task_id=$1 AND task_revision=$2 AND wait_seq=$3`,
		followup.TaskID, followup.TaskRevision, followup.WaitSequence).Scan(&waitState); err != nil || waitState != task.WaitStateReady {
		t.Fatalf("target Task wait state = %s err=%v, want ready", waitState, err)
	}
}
