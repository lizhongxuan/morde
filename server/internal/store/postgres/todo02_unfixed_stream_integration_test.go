package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestTODO02PostgresUnfixedResultProjectionPreservesStream(t *testing.T) {
	const (
		legacySummary = "The cloud dsh session completed and its process tree stopped."
		unfixedNotice = "文件已保存，但尚不能确认它们属于本次任务的最终交付版本。"
	)
	for _, test := range []struct {
		name                  string
		storedSummary         string
		mutation              string
		wantSummary           string
		rejectProtectedResult bool
	}{
		{name: "new unfixed result", storedSummary: unfixedNotice, wantSummary: unfixedNotice},
		{name: "legacy unfixed result", storedSummary: legacySummary, wantSummary: unfixedNotice},
		{name: "fixed result", storedSummary: legacySummary, mutation: "fixed", wantSummary: legacySummary},
		{name: "different result step", storedSummary: legacySummary, mutation: "other-step", wantSummary: legacySummary},
		{name: "older task revision", storedSummary: legacySummary, mutation: "older-revision", wantSummary: legacySummary, rejectProtectedResult: true},
		{name: "pending desired revision", storedSummary: legacySummary, mutation: "pending-revision", wantSummary: legacySummary},
		{name: "different result content", storedSummary: legacySummary, mutation: "changed-result", wantSummary: legacySummary, rejectProtectedResult: true},
		{name: "different result digest", storedSummary: legacySummary, mutation: "changed-digest", wantSummary: legacySummary},
		{name: "later fixed result", storedSummary: legacySummary, mutation: "later-fixed", wantSummary: legacySummary},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			f := newCloudDSHStreamFixture(t)
			store := f.route.store
			before, err := store.GetTask(ctx, f.task.ID, f.task.OwnerID)
			if err != nil || before.Task.CurrentRevision == nil {
				t.Fatalf("load current Task: revision=%v err=%v", before.Task.CurrentRevision, err)
			}
			sequence := int64(1)
			for _, existing := range before.Steps {
				if existing.Sequence >= sequence {
					sequence = existing.Sequence + 1
				}
			}
			step := task.Step{ID: f.delta.TurnID, TaskID: f.task.ID, Sequence: sequence, Kind: "result",
				Status: task.StepRunning, Title: "Complete cloud task", Summary: "Streaming reply"}
			if _, err := store.CommitTaskProgress(ctx, app.TaskProgress{TaskID: f.task.ID, LeaseOwner: f.task.Lease.Owner,
				LeaseVersion: f.task.Lease.Version, Status: task.StatusRunning, CurrentStep: step.ID, Steps: []task.Step{step},
				Event: task.Event{Type: "task.step", Payload: []byte(`{"source":"test"}`)}}); err != nil {
				t.Fatalf("persist existing result step: %v", err)
			}
			if appended, err := store.AppendCloudDSHTextDelta(ctx, f.delta); err != nil || !appended {
				t.Fatalf("persist original stream: appended=%t err=%v", appended, err)
			}
			step.Status, step.Summary = task.StepSucceeded, test.storedSummary
			// Existing streamed steps keep their persisted sequence when completion
			// proposes a new sequence for the same identity.
			step.Sequence = sequence + 1
			payload, err := json.Marshal(map[string]any{"step_id": step.ID, "sequence": step.Sequence, "kind": step.Kind,
				"status": string(step.Status), "title": step.Title, "summary": step.Summary,
				"detail": map[string]any{"source": "cloud_dsh", "workspace_candidate_state": "unfixed"}})
			if err != nil {
				t.Fatal(err)
			}
			result := f.delta.Text + "world"
			event, err := store.CommitTaskProgress(ctx, app.TaskProgress{TaskID: f.task.ID, LeaseOwner: f.task.Lease.Owner,
				LeaseVersion: f.task.Lease.Version, Status: task.StatusCompleted, CurrentStep: step.ID, Result: result,
				Steps: []task.Step{step}, PublishResultMessage: true, Event: task.Event{Type: "task.result", Payload: payload}})
			if err != nil || event.Type != "task.result" {
				t.Fatalf("commit unfixed completion: event=%s err=%v", event.Type, err)
			}
			baselineEvents, err := store.ListTaskEvents(ctx, f.task.OwnerID, f.task.ID, 0, 100)
			if err != nil {
				t.Fatalf("read Task events before projection mutation: %v", err)
			}
			var baselineResultEventPayload []byte
			for _, item := range baselineEvents {
				if item.Sequence == event.Sequence && item.Type == "task.result" {
					baselineResultEventPayload = append([]byte(nil), item.Payload...)
					break
				}
			}
			if len(baselineResultEventPayload) == 0 {
				t.Fatal("Task result event was not readable before projection mutation")
			}
			wantTaskResult, wantResultEvents := result, 1
			// These database mutations set up historical or superseded rows; they
			// do not stand in for a verified fixed-candidate publish.
			switch test.mutation {
			case "fixed":
				_, err = store.pool.Exec(ctx, `UPDATE task_events SET payload=jsonb_set(payload,'{detail,workspace_candidate_state}', '"fixed"'::jsonb) WHERE task_id=$1 AND sequence=$2`, f.task.ID, event.Sequence)
			case "other-step":
				_, err = store.pool.Exec(ctx, `UPDATE task_events SET payload=jsonb_set(payload,'{step_id}',to_jsonb($3::text)) WHERE task_id=$1 AND sequence=$2`, f.task.ID, event.Sequence, mustID(t, domain.NewStepID))
			case "older-revision":
				_, err = store.pool.Exec(ctx, `UPDATE tasks SET current_revision=current_revision+1,desired_revision=desired_revision+1 WHERE id=$1`, f.task.ID)
			case "pending-revision":
				_, err = store.pool.Exec(ctx, `UPDATE tasks SET desired_revision=desired_revision+1 WHERE id=$1`, f.task.ID)
			case "changed-result":
				wantTaskResult = "A different Task result"
				_, err = store.pool.Exec(ctx, `UPDATE tasks SET result=$2 WHERE id=$1`, f.task.ID, wantTaskResult)
			case "changed-digest":
				_, err = store.pool.Exec(ctx, `UPDATE task_events SET result_content_sha256=decode(repeat('ab',32),'hex') WHERE task_id=$1 AND sequence=$2`, f.task.ID, event.Sequence)
			case "later-fixed":
				later, marshalErr := json.Marshal(map[string]any{"step_id": step.ID,
					"detail": map[string]any{"workspace_candidate_state": "fixed"}})
				if marshalErr != nil {
					t.Fatal(marshalErr)
				}
				_, err = store.pool.Exec(ctx, `INSERT INTO task_events(task_id,sequence,event_type,payload,task_revision)
VALUES ($1,$2,'task.result',$3,$4)`, f.task.ID, event.Sequence+1, later, *before.Task.CurrentRevision)
				if err == nil {
					_, err = store.pool.Exec(ctx, `UPDATE tasks SET event_seq=$2 WHERE id=$1`, f.task.ID, event.Sequence+1)
					wantResultEvents = 2
				}
			}
			if err != nil {
				t.Fatalf("prepare %s projection fixture: %v", test.mutation, err)
			}
			for attempt := 0; attempt < 2; attempt++ {
				details, err := store.GetTask(ctx, f.task.ID, f.task.OwnerID)
				if test.rejectProtectedResult {
					if domain.CodeOf(err) != domain.CodeInvalidState {
						t.Fatalf("read tampered Task result = %v, want fail-closed invalid state", err)
					}
					eventPage, eventErr := store.GetTaskEventPage(ctx, f.task.OwnerID, f.task.ID, 0, 100)
					if eventErr != nil {
						t.Fatalf("read event stream after rejecting tampered Task result: %v", eventErr)
					}
					foundResultEvent := false
					for _, item := range eventPage.Items {
						if item.Sequence == event.Sequence && item.Type == "task.result" {
							foundResultEvent = bytes.Equal(item.Payload, baselineResultEventPayload)
						}
					}
					if !foundResultEvent {
						t.Fatal("Task result event changed or disappeared after rejecting the tampered projection")
					}
					var persistedSequence int64
					var persistedKind, persistedStatus, persistedSummary string
					if err := store.pool.QueryRow(ctx, `SELECT sequence,kind,status,summary FROM task_steps WHERE task_id=$1 AND id=$2`,
						f.task.ID, step.ID).Scan(&persistedSequence, &persistedKind, &persistedStatus, &persistedSummary); err != nil ||
						persistedSequence != sequence || persistedKind != "result" || persistedStatus != string(task.StepSucceeded) ||
						persistedSummary != test.storedSummary {
						t.Fatalf("Task step changed or became unreadable after rejecting tampered result: seq=%d kind=%q status=%q summary=%q err=%v",
							persistedSequence, persistedKind, persistedStatus, persistedSummary, err)
					}
					continue
				}
				if err != nil || details.Task.Status != task.StatusCompleted || details.Task.CurrentStep != step.ID || details.Task.Result != wantTaskResult {
					t.Fatalf("read completed Task: %+v err=%v", details.Task, err)
				}
				matches := 0
				for _, got := range details.Steps {
					if got.ID == step.ID {
						matches++
						if got.Sequence != sequence || got.Kind != "result" || got.Status != task.StepSucceeded || got.Summary != test.wantSummary {
							t.Fatalf("current result step = %+v, want seq=%d summary=%q", got, sequence, test.wantSummary)
						}
					}
				}
				if matches != 1 {
					t.Fatalf("current result step count = %d, want 1", matches)
				}
			}
			var storedSummary, messageID, turnID, messageStatus, messageContent string
			if err := store.pool.QueryRow(ctx, `SELECT summary FROM task_steps WHERE task_id=$1 AND id=$2`, f.task.ID, step.ID).Scan(&storedSummary); err != nil || storedSummary != test.storedSummary {
				t.Fatalf("persisted step summary changed: summary=%q err=%v", storedSummary, err)
			}
			var resultEvents int
			if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM task_events WHERE task_id=$1 AND event_type='task.result'`, f.task.ID).Scan(&resultEvents); err != nil || resultEvents != wantResultEvents {
				t.Fatalf("result events changed: count=%d want=%d err=%v", resultEvents, wantResultEvents, err)
			}
			if err := store.pool.QueryRow(ctx, `SELECT message_id,turn_id,status,content FROM task_assistant_message_snapshots WHERE task_id=$1`, f.task.ID).
				Scan(&messageID, &turnID, &messageStatus, &messageContent); err != nil || messageID != f.delta.MessageID ||
				turnID != step.ID || messageStatus != "completed" || messageContent != result {
				t.Fatalf("completed stream changed: id=%s turn=%s status=%s content=%q err=%v", messageID, turnID, messageStatus, messageContent, err)
			}
			var messages int
			if err := store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages WHERE task_id=$1 AND role='assistant'`, f.task.ID).Scan(&messages); err != nil || messages != 1 {
				t.Fatalf("assistant result duplicated: messages=%d err=%v", messages, err)
			}
		})
	}
}

func TestTODO02PostgresHostSyncWaitReplacesUnfixedCompletionNotice(t *testing.T) {
	ctx := context.Background()
	store, _ := newTemporaryStore(t)
	_, _, _, claimed, _ := newTaskWorkspacePublishTask(t, ctx, store, "unfixed-host-sync")
	if claimed.CurrentRevision == nil {
		t.Fatal("claimed Task has no current revision")
	}
	step := task.Step{ID: mustID(t, domain.NewStepID), TaskID: claimed.ID, Sequence: 1, Kind: "verification",
		Status: task.StepSucceeded, Title: "Verify cloud task output", TaskRevision: claimed.CurrentRevision,
		Summary: "文件已保存，但尚不能确认它们属于本次任务的最终交付版本。"}
	payload, err := json.Marshal(map[string]any{"step_id": step.ID, "sequence": step.Sequence,
		"detail": map[string]any{"workspace_candidate_state": "unfixed"}})
	if err != nil {
		t.Fatal(err)
	}
	event, err := store.CommitTaskProgress(ctx, app.TaskProgress{TaskID: claimed.ID, LeaseOwner: claimed.Lease.Owner,
		LeaseVersion: claimed.Lease.Version, Status: task.StatusCompleted, CurrentStep: step.ID, Result: "Saved",
		Steps: []task.Step{step}, PublishResultMessage: true, Event: task.Event{Type: "task.result", Payload: payload}})
	if err != nil || event.Type != "task.waiting_user" {
		t.Fatalf("Host sync did not defer completion: event=%+v err=%v", event, err)
	}
	details, err := store.GetTask(ctx, claimed.ID, claimed.OwnerID)
	if err != nil || details.Task.Status != task.StatusWaitingUser || details.Task.WaitingReason != task.WaitingReasonWorkspaceHostSync || details.Task.Result != "" {
		t.Fatalf("unexpected deferred Task: %+v err=%v", details.Task, err)
	}
	for _, got := range details.Steps {
		if got.ID == step.ID {
			if got.Status != task.StepWaitingUser || got.Summary != "Waiting for the target Host to apply the saved Workspace revision." {
				t.Fatalf("Host sync wait did not replace completion notice: %+v", got)
			}
			return
		}
	}
	t.Fatal("Host sync waiting step missing")
}
