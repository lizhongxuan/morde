package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/schedule"
	"morde/server/internal/domain/task"
)

func TestPostgresScheduleOriginDeliveryUsesOnlyOptedInPrivateChat(t *testing.T) {
	ctx := context.Background()
	store, _ := newTemporaryStore(t)
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	other := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	originID := makeScheduleDeliveryChat(t, store, owner.ID)
	sideID := makeScheduleDeliveryChat(t, store, owner.ID)
	foreignID := makeScheduleDeliveryChat(t, store, other.ID)
	deletedID := makeScheduleDeliveryChat(t, store, owner.ID)
	var bound schedule.Schedule
	for _, test := range []struct {
		name, address, result string
		wantCopied            bool
	}{
		{"unbound", "", "Default isolated result", false},
		{"bound", originID, "Verified result from isolated run", true},
		{"unchanged", originID, "Identical field", false},
		{"deleted", deletedID, "Result after deleting the origin", false},
		{"revoked", originID, "Result after revocation", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			value, record := scheduleOriginDeliveryValues(t, owner.ID, test.address, test.name)
			created, replay, err := store.CreateSchedule(ctx, value, record)
			if err != nil || replay || created.OriginConversationID != test.address {
				t.Fatalf("schedule binding = %q replay=%t err=%v", created.OriginConversationID, replay, err)
			}
			if test.name == "bound" {
				bound = created
			}
			run, claimed := startScheduleDeliveryRun(t, store, created)
			if claimed.ConversationID == originID || claimed.ConversationID == sideID || claimed.ConversationID == foreignID {
				t.Fatalf("run inherited an existing conversation: %q", claimed.ConversationID)
			}
			if input := claimed.ConversationContext; input == nil || input.ConversationID != claimed.ConversationID ||
				input.Scope != "personal" || input.ThroughSequence != 0 || len(input.Messages) != 0 {
				t.Fatalf("schedule run context not isolated: %#v", input)
			}
			finishScheduleDeliveryRun(t, store, claimed, test.result, task.StatusCompleted)
			if test.name == "unchanged" {
				// An existing observation integration test exercises the real
				// computation; here pin the durable outcome to test projection.
				if _, err := store.pool.Exec(ctx, `UPDATE schedule_runs SET observation_spec='{"url":"https://example.test/status","selector":"#status","field":"text"}',
observation_outcome='no_change',observation_config_hash=$2,observation_fingerprint=$2 WHERE id=$1`,
					run.ID, strings.Repeat("b", 64)); err != nil {
					t.Fatal(err)
				}
			}
			if test.name == "deleted" {
				if _, err := store.pool.Exec(ctx, `DELETE FROM conversations WHERE id=$1 AND owner_id=$2`, deletedID, owner.ID); err != nil {
					t.Fatal(err)
				}
			}
			if test.name == "revoked" {
				if _, err := store.pool.Exec(ctx, `UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`,
					created.Authorization.TokenID); err != nil {
					t.Fatal(err)
				}
			}
			var wg sync.WaitGroup
			for range 2 {
				wg.Go(func() {
					if err := store.DeliverScheduleOriginResults(ctx, 10); err != nil {
						t.Errorf("project schedule result: %v", err)
					}
				})
			}
			wg.Wait()
			if err := store.DeliverScheduleOriginResults(ctx, 10); err != nil {
				t.Fatal(err)
			}
			var inOrigin, inRun, elsewhere int
			if err := store.pool.QueryRow(ctx, `SELECT
 count(*) FILTER (WHERE conversation_id=$1 AND task_id IS NULL),
 count(*) FILTER (WHERE conversation_id=$2 AND task_id=$3),
 count(*) FILTER (WHERE conversation_id<>$1 AND conversation_id<>$2)
FROM conversation_messages WHERE role='assistant' AND content=$4`, originID, claimed.ConversationID, claimed.ID, test.result).
				Scan(&inOrigin, &inRun, &elsewhere); err != nil {
				t.Fatal(err)
			}
			if (test.wantCopied && inOrigin != 1) || (!test.wantCopied && inOrigin != 0) || inRun != 1 || elsewhere != 0 {
				t.Fatalf("result counts: origin=%d isolated=%d other=%d allow=%t", inOrigin, inRun, elsewhere, test.wantCopied)
			}
		})
	}
	loaded, err := store.GetSchedule(ctx, owner.ID, bound.ID)
	if err != nil || loaded.OriginConversationID != originID {
		t.Fatalf("bound schedule lost its delivery address: %v", err)
	}
	// Use a fresh other-account credential: this must fail for the chat
	// itself, not because the previous case revoked its owner's token.
	value, record := scheduleOriginDeliveryValues(t, other.ID, originID, "foreign")
	if _, _, err := store.CreateSchedule(ctx, value, record); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("foreign destination accepted: %v", err)
	}
	projectID := createProjectScopeFixture(t, ctx, store.pool, other.ID)
	projectConversationID := mustID(t, domain.NewConversationID)
	if _, err := store.pool.Exec(ctx, `INSERT INTO conversations (id,owner_id,title,project_id) VALUES ($1,$2,'Project chat',$3)`,
		projectConversationID, other.ID, projectID); err != nil {
		t.Fatal(err)
	}
	value, record = scheduleOriginDeliveryValues(t, other.ID, projectConversationID, "project")
	if _, _, err := store.CreateSchedule(ctx, value, record); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("private result schedule accepted an owned project's shared chat: %v", err)
	}
}

func TestPostgresWeeklyObservationOriginOnlyDeliversVerifiedChanges(t *testing.T) {
	ctx := context.Background()
	store, _ := newTemporaryStore(t)
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	host := createRunningControlHost(t, ctx, store, owner.ID, "ai", 0)
	originID := makeScheduleDeliveryChat(t, store, owner.ID)
	value, record := scheduleOriginDeliveryValues(t, owner.ID, originID, "weekly-observation")
	value.HostID = host.ID
	value.Observation = &schedule.ObservationSpec{
		URL: "https://example.test/weekly", Selector: "#release-date", Field: schedule.ObservationText,
	}
	value.ObservationConfigHash = value.Observation.ConfigHash()
	firstDate := time.Now().UTC().AddDate(0, 0, -56)
	value.Timing = schedule.Timing{Kind: schedule.TimingWeekly, TimeZone: "UTC",
		StartsOn: firstDate.Format("2006-01-02"), LocalTime: "08:00", Weekdays: []int{(int(firstDate.Weekday())+6)%7 + 1}}
	first, err := schedule.FirstOccurrence(value.Timing, firstDate.AddDate(0, 0, -1))
	if err != nil {
		t.Fatal(err)
	}
	value.NextOccurrenceKey, value.NextRunAt, value.NextCheckAt = first.Key, first.ScheduledAt, &first.CheckAt
	value, _, err = store.CreateSchedule(ctx, value, record)
	if err != nil {
		t.Fatal(err)
	}
	firstFingerprint := strings.Repeat("a", 64)
	newFingerprint := strings.Repeat("b", 64)
	for _, test := range []struct {
		name, fingerprint, content, wantReply string
		outcome                               schedule.ObservationOutcome
		disableBeforeDelivery                 bool
	}{
		{"baseline", firstFingerprint, "initial read", "", schedule.ObservationBaseline, false},
		{"unchanged", firstFingerprint, "second read", "", schedule.ObservationNoChange, false},
		{"unknown", "", "Unverified claim: dates changed", "这次定时检查未能核实所跟踪的字段，暂时无法判断是否有变化。上次核实的基线没有更新。", schedule.ObservationUnknown, false},
		{"repeated unknown", "", "Second unverified model statement", "", schedule.ObservationUnknown, false},
		{"changed", newFingerprint, "Fixture: weekly release changed from 6 June to 13 June.", "定时检查确认所跟踪的字段有变化。可在定时任务的执行记录中查看这次检查。", schedule.ObservationChanged, false},
		{"unknown after recovery", "", "URL temporarily unavailable", "这次定时检查未能核实所跟踪的字段，暂时无法判断是否有变化。上次核实的基线没有更新。", schedule.ObservationUnknown, false},
		{"disabled", firstFingerprint, "do not deliver after stop", "", schedule.ObservationChanged, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			run, claimed := startScheduleDeliveryRun(t, store, value)
			if claimed.ConversationID == originID {
				t.Fatal("weekly observation used the delivery chat as execution context")
			}
			finishScheduleDeliveryRunWithObservation(t, store, claimed, test.content, task.StatusCompleted, test.fingerprint)
			var outcome string
			if err := store.pool.QueryRow(ctx, `SELECT observation_outcome FROM schedule_runs WHERE id=$1`, run.ID).Scan(&outcome); err != nil || outcome != string(test.outcome) {
				t.Fatalf("outcome = %q want=%q err=%v", outcome, test.outcome, err)
			}
			if test.disableBeforeDelivery {
				if _, err := store.pool.Exec(ctx, `UPDATE schedules SET status='disabled',version=version+1,
next_occurrence_key='',next_run_at=NULL,next_check_at=NULL WHERE id=$1`, value.ID); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := store.DeliverScheduleOriginResults(ctx, 10); err != nil {
					t.Fatal(err)
				}
			}
			events, err := store.ListUnprocessedNotificationEvents(ctx, 10)
			if err != nil {
				t.Fatal(err)
			}
			foundEvent := false
			for _, event := range events {
				if event.TaskID != claimed.ID || event.Type != "task.result" {
					continue
				}
				foundEvent = true
				if event.NotificationEnabled {
					t.Fatal("origin-bound watch also emitted a legacy task notification")
				}
			}
			if !foundEvent {
				t.Fatal("expected completed run to retain its notification evidence even when silent")
			}
			var count int
			var reply string
			if err := store.pool.QueryRow(ctx, `SELECT count(*),COALESCE(max(m.content),'')
FROM schedule_origin_delivery_receipts d LEFT JOIN conversation_messages m
  ON m.id=d.origin_message_id AND m.conversation_id=$2 WHERE d.run_id=$1 AND m.id IS NOT NULL`,
				run.ID, originID).Scan(&count, &reply); err != nil {
				t.Fatal(err)
			}
			wantCount := 0
			if test.wantReply != "" {
				wantCount = 1
			}
			wantReply := test.wantReply
			if wantCount == 1 {
				wantReply += "\n\n[查看定时计划](" + app.ScheduleDetailPath(value.ID) + ")"
			}
			if count != wantCount || reply != wantReply {
				t.Fatalf("original chat count=%d reply=%q, want %d %q", count, reply, wantCount, wantReply)
			}
			value, err = store.GetSchedule(ctx, owner.ID, value.ID)
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPostgresWeeklyISODateObservationDeliversOnlyVerifiedDates(t *testing.T) {
	ctx := context.Background()
	store, _ := newTemporaryStore(t)
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	host := createRunningControlHost(t, ctx, store, owner.ID, "ai", 0)
	originID := makeScheduleDeliveryChat(t, store, owner.ID)
	value, record := scheduleOriginDeliveryValues(t, owner.ID, originID, "weekly-iso-observation")
	value.HostID = host.ID
	value.Observation = &schedule.ObservationSpec{
		URL: "https://example.test:443/weekly/private-route-marker", Selector: "#release-date", Field: schedule.ObservationISODate,
	}
	value.ObservationConfigHash = value.Observation.ConfigHash()
	firstDate := time.Now().UTC().AddDate(0, 0, -84)
	value.Timing = schedule.Timing{Kind: schedule.TimingWeekly, TimeZone: "UTC",
		StartsOn: firstDate.Format("2006-01-02"), LocalTime: "08:00", Weekdays: []int{(int(firstDate.Weekday())+6)%7 + 1}}
	first, err := schedule.FirstOccurrence(value.Timing, firstDate.AddDate(0, 0, -1))
	if err != nil {
		t.Fatal(err)
	}
	value.NextOccurrenceKey, value.NextRunAt, value.NextCheckAt = first.Key, first.ScheduledAt, &first.CheckAt
	value, _, err = store.CreateSchedule(ctx, value, record)
	if err != nil {
		t.Fatal(err)
	}
	dateFingerprint := func(date string) string {
		digest := sha256.Sum256([]byte(date))
		return hex.EncodeToString(digest[:])
	}
	// A hash alone can never turn into an old date in the notice.
	if _, err := store.pool.Exec(ctx, `UPDATE schedules SET baseline_fingerprint=$2 WHERE id=$1`,
		value.ID, dateFingerprint("2027-01-01")); err != nil {
		t.Fatal(err)
	}
	const unavailable = "这次定时检查未能核实所跟踪的字段，暂时无法判断是否有变化。上次核实的基线没有更新。"
	for _, check := range []struct {
		name, isoDate, fingerprint, previous, storedDate, reply string
		outcome                                                 schedule.ObservationOutcome
		revoked, bumpVersion                                    bool
	}{
		{"first typed baseline", "2027-01-02", dateFingerprint("2027-01-02"), "", "2027-01-02", "", schedule.ObservationBaseline, false, false},
		{"typed unchanged", "2027-01-02", dateFingerprint("2027-01-02"), "2027-01-02", "2027-01-02", "", schedule.ObservationNoChange, false, false},
		{"legacy Host supplies only hash", "", dateFingerprint("2027-01-15"), "", "", unavailable, schedule.ObservationUnknown, false, false},
		{"forged typed value", "2028-03-02", dateFingerprint("2027-01-15"), "", "", "", schedule.ObservationUnknown, false, false},
		{"typed change", "2027-01-15", dateFingerprint("2027-01-15"), "2027-01-02", "2027-01-15",
			"定时检查确认日期从 2027-01-02 改为 2027-01-15。核实来源：https://example.test", schedule.ObservationChanged, false, false},
		{"version change requires new baseline", "2027-01-16", dateFingerprint("2027-01-16"), "", "2027-01-16", "", schedule.ObservationBaseline, false, true},
		{"fresh authorization required", "2027-01-22", dateFingerprint("2027-01-22"), "2027-01-16", "2027-01-22", "", schedule.ObservationChanged, true, false},
	} {
		t.Run(check.name, func(t *testing.T) {
			if check.bumpVersion {
				if _, err := store.pool.Exec(ctx, `UPDATE schedules SET version=version+1 WHERE id=$1`, value.ID); err != nil {
					t.Fatal(err)
				}
				value, err = store.GetSchedule(ctx, owner.ID, value.ID)
				if err != nil {
					t.Fatal(err)
				}
			}
			run, claimed := startScheduleDeliveryRun(t, store, value)
			finishScheduleDeliveryRunWithISODate(t, store, claimed, "MODEL CLAIM: date changed from 2099-01-01 to 2099-02-02.",
				task.StatusCompleted, check.fingerprint, check.isoDate)
			var outcome, previous, current string
			if err := store.pool.QueryRow(ctx, `SELECT observation_outcome,observation_previous_iso_date,observation_iso_date
FROM schedule_runs WHERE id=$1`, run.ID).Scan(&outcome, &previous, &current); err != nil ||
				outcome != string(check.outcome) || previous != check.previous || current != check.storedDate {
				t.Fatalf("stored: %q %q %q want %q %q %q err=%v", outcome, previous, current, check.outcome, check.previous, check.storedDate, err)
			}
			if check.revoked {
				if _, err := store.pool.Exec(ctx, `UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`,
					value.Authorization.TokenID); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := store.DeliverScheduleOriginResults(ctx, 10); err != nil {
					t.Fatal(err)
				}
			}
			var count int
			var reply string
			if err := store.pool.QueryRow(ctx, `SELECT count(*),COALESCE(max(m.content),'')
FROM schedule_origin_delivery_receipts d JOIN conversation_messages m
  ON m.id=d.origin_message_id AND m.conversation_id=$2 WHERE d.run_id=$1`,
				run.ID, originID).Scan(&count, &reply); err != nil {
				t.Fatal(err)
			}
			wantCount := 0
			if check.reply != "" {
				wantCount = 1
			}
			wantReply := check.reply
			if wantCount == 1 {
				wantReply += "\n\n[查看定时计划](" + app.ScheduleDetailPath(value.ID) + ")"
			}
			if count != wantCount || reply != wantReply || strings.Contains(reply, "private-route-marker") || strings.Contains(reply, "2099") {
				t.Fatalf("origin count=%d reply=%q, want %d %q", count, reply, wantCount, wantReply)
			}
			value, err = store.GetSchedule(ctx, owner.ID, value.ID)
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPostgresScheduleOriginFailureWaitsForPublishedExplanation(t *testing.T) {
	ctx := context.Background()
	store, _ := newTemporaryStore(t)
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	originID := makeScheduleDeliveryChat(t, store, owner.ID)
	value, record := scheduleOriginDeliveryValues(t, owner.ID, originID, "failure")
	created, _, err := store.CreateSchedule(ctx, value, record)
	if err != nil {
		t.Fatal(err)
	}
	_, claimed := startScheduleDeliveryRun(t, store, created)
	finishScheduleDeliveryRun(t, store, claimed, "", task.StatusFailed)
	if err := store.DeliverScheduleOriginResults(ctx, 10); err != nil {
		t.Fatal(err)
	}
	assertMessageCount := func(want int) {
		t.Helper()
		var count int
		if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages WHERE conversation_id=$1`, originID).Scan(&count); err != nil || count != want {
			t.Fatalf("origin replies=%d want=%d err=%v", count, want, err)
		}
	}
	assertMessageCount(0)
	claims, err := store.ClaimTaskTerminalDeliverySources(ctx, "schedule-origin-explanation", 30*time.Second, 1)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim failure explanation: %d, %v", len(claims), err)
	}
	const reply = "定时检查没能完成：来源暂时无法读取。"
	sealer, err := app.NewSealer(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := app.SealTaskTerminalDeliveryReply(sealer, claims[0],
		app.TaskTerminalDeliveryReply{Kind: app.TaskTerminalDeliveryReplySystemState, Text: reply})
	if err != nil {
		t.Fatal(err)
	}
	ready, changed, err := store.PersistTaskTerminalDeliveryReplyReady(ctx, claims[0], ciphertext)
	if err != nil || !changed {
		t.Fatalf("persist explanation: changed=%t err=%v", changed, err)
	}
	if published, _, err := store.PublishTaskTerminalDeliveryReply(ctx, ready, reply); err != nil || !published {
		t.Fatalf("publish explanation: published=%t err=%v", published, err)
	}
	for range 2 {
		if err := store.DeliverScheduleOriginResults(ctx, 10); err != nil {
			t.Fatal(err)
		}
	}
	assertMessageCount(1)
	var received string
	if err := store.pool.QueryRow(ctx, `SELECT content FROM conversation_messages WHERE conversation_id=$1`, originID).Scan(&received); err != nil || received != reply {
		t.Fatalf("projected explanation = %q err=%v", received, err)
	}
}

func makeScheduleDeliveryChat(t *testing.T, store *Store, owner string) string {
	t.Helper()
	id := mustID(t, domain.NewConversationID)
	if _, err := store.pool.Exec(context.Background(), `INSERT INTO conversations (id,owner_id,title) VALUES ($1,$2,'Existing personal chat')`, id, owner); err != nil {
		t.Fatal(err)
	}
	return id
}

func scheduleOriginDeliveryValues(t *testing.T, ownerID, address, name string) (schedule.Schedule, app.IdempotencyRecord) {
	t.Helper()
	runAt := time.Now().UTC().Add(-2 * time.Second).Truncate(time.Second)
	timing := schedule.Timing{Kind: schedule.TimingOnce, RunAt: runAt.Format(time.RFC3339), TimeZone: "UTC"}
	occurrence, err := schedule.FirstOccurrence(timing, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	id := mustID(t, schedule.NewID)
	value := schedule.Schedule{ID: id, OwnerID: ownerID, Version: 1, Status: schedule.StatusEnabled, ExecutionEpoch: 1,
		ModelID: "model-test", Title: "Schedule delivery check", Objective: "Run privately",
		Timing: timing, Budget: task.Budget{ActiveSeconds: 60, ToolCalls: 10, ModelTokens: 100},
		Authorization: task.Authorization{Kind: string(identity.KindSession), TokenID: testSessionTokenID(ownerID)},
		MisfirePolicy: schedule.MisfireRunOnce, NotificationEvents: []schedule.NotificationEvent{schedule.NotifyCompleted, schedule.NotifyFailed},
		NextOccurrenceKey: occurrence.Key, NextRunAt: occurrence.ScheduledAt, NextCheckAt: &occurrence.CheckAt, OriginConversationID: address}
	record := testIdempotency(ownerID, "schedule.create", "origin-delivery-"+name)
	record.ResourceID = id
	return value, record
}

func startScheduleDeliveryRun(t *testing.T, store *Store, value schedule.Schedule) (schedule.Run, task.Task) {
	t.Helper()
	ctx := context.Background()
	var nextOccurrence *schedule.Occurrence
	if value.Timing.Kind != schedule.TimingOnce {
		next, err := schedule.NextOccurrence(value.Timing, value.NextOccurrenceKey)
		if err != nil {
			t.Fatal(err)
		}
		nextOccurrence = &next
	}
	run, committed, err := store.CommitScheduleOccurrence(ctx, app.ScheduleOccurrenceCommit{
		ScheduleID: value.ID, OwnerID: value.OwnerID, ExpectedVersion: value.Version, ExpectedEpoch: value.ExecutionEpoch,
		Occurrence:         schedule.Occurrence{Key: value.NextOccurrenceKey, ScheduledAt: value.NextRunAt, CheckAt: *value.NextCheckAt, Status: schedule.RunQueued},
		NotificationEvents: value.NotificationEvents, NextOccurrence: nextOccurrence,
	})
	if err != nil || !committed || run.TaskID == nil {
		t.Fatalf("create run: %#v committed=%t err=%v", run, committed, err)
	}
	claimed, found, err := store.ClaimNextTask(ctx, "schedule-origin-worker", time.Minute)
	if err != nil || !found || claimed.ID != *run.TaskID {
		t.Fatalf("claim run: %q found=%t err=%v", claimed.ID, found, err)
	}
	return run, claimed
}

func finishScheduleDeliveryRun(t *testing.T, store *Store, claimed task.Task, result string, status task.Status) {
	t.Helper()
	finishScheduleDeliveryRunWithObservation(t, store, claimed, result, status, "")
}

func finishScheduleDeliveryRunWithObservation(t *testing.T, store *Store, claimed task.Task, result string, status task.Status, fingerprint string) {
	t.Helper()
	finishScheduleDeliveryRunWithISODate(t, store, claimed, result, status, fingerprint, "")
}

func finishScheduleDeliveryRunWithISODate(t *testing.T, store *Store, claimed task.Task, result string, status task.Status, fingerprint, isoDate string) {
	t.Helper()
	var body []byte
	var err error
	var stepStatus = task.StepSucceeded
	if status == task.StatusFailed {
		stepStatus = task.StepFailed
		body = []byte(`{"status":"failed","reason":"provider_unavailable"}`)
	} else {
		body, err = json.Marshal(map[string]any{"status": status, "result": result})
		if err != nil {
			t.Fatal(err)
		}
	}
	stepID := mustID(t, domain.NewStepID)
	_, err = store.CommitTaskProgress(context.Background(), app.TaskProgress{
		TaskID: claimed.ID, LeaseOwner: claimed.Lease.Owner, LeaseVersion: claimed.Lease.Version, CurrentStep: stepID,
		Status: status, Result: result, PublishResultMessage: status == task.StatusCompleted, ObservationFingerprint: fingerprint, ObservationISODate: isoDate,
		Usage: task.Usage{ActiveSeconds: 1, ToolCalls: 1},
		Steps: []task.Step{{ID: stepID, TaskID: claimed.ID, Sequence: 1, Kind: "verification", Status: stepStatus, Title: "Check schedule", Summary: "Verified fixture"}},
		Event: task.Event{Type: "task.result", Payload: body},
	})
	if err != nil {
		t.Fatal(err)
	}
}
