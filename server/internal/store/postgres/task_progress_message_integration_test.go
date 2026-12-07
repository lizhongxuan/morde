package postgres

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
)

func TestPostgresTaskProgressMessageCommitIsAtomicAndIdempotent(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "task-progress-message-store", false)
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	const sourceCallID = "call_progress_source_read_01"
	sourceCall := app.ModelToolCall{CallID: sourceCallID, Name: "morde_web_read", Arguments: `{"url":"https://example.org/news"}`}
	stepID, _ := commitToolEvidenceReadFixture(t, fixture.route.store, sealer, fixture.modelFence, sourceCall,
		app.TaskStepDetailDocument{Object: "https://example.org/news", Input: "Read the article.", Result: "The article was read."})
	var sourceSequence int64
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT sequence FROM task_events
WHERE task_id=$1 AND event_type='task.step' AND payload->>'step_id'=$2 ORDER BY sequence DESC LIMIT 1`,
		fixture.task.ID, stepID).Scan(&sourceSequence); err != nil {
		t.Fatalf("read committed source event sequence: %v", err)
	}
	revision := fixture.modelFence.TaskRevision
	sourceRecordID := testTaskProgressRecordID(t, fixture.task.ID, fixture.modelFence.AgentRootSessionID,
		sourceSequence, stepID, sourceCallID, revision)

	makeCall := func(callID string) app.ModelToolCall {
		t.Helper()
		return fixture.call(callID, "morde_report_progress", `{"summary":"我已经读完这篇文章，正在核对关键信息。","fact_refs":["`+sourceRecordID+`"]}`)
	}
	admit := func(callID string) {
		t.Helper()
		call := makeCall(callID)
		admission, err := fixture.route.store.AdmitAgentToolCall(ctx, call, false)
		if err != nil || admission.Status != app.AgentToolCallAdmitted {
			t.Fatalf("admit progress call %q: admission=%+v err=%v", callID, admission, err)
		}
	}
	commit := func(callID, summary string, refs []app.TaskProgressMessageFactReference) (app.TaskProgressMessageResult, error) {
		return fixture.route.store.CommitTaskProgressMessage(ctx, app.TaskProgressMessageCommit{
			Fence: fixture.modelFence, CallID: callID, Summary: summary, FactRefs: refs,
		})
	}
	ref := app.TaskProgressMessageFactReference{RecordID: sourceRecordID, TaskID: fixture.task.ID,
		AgentSessionID: fixture.modelFence.AgentRootSessionID, EventSequence: sourceSequence, StepID: stepID,
		CallID: sourceCallID, TaskRevision: revision}
	const summary = "我已经读完这篇文章，正在核对关键信息。"

	firstCallID := "call_progress_publish_01"
	admit(firstCallID)
	first, err := commit(firstCallID, summary, []app.TaskProgressMessageFactReference{ref})
	if err != nil || first.MessageID == "" || first.Replayed {
		t.Fatalf("commit first progress message: result=%+v err=%v", first, err)
	}

	assertPersisted := func(wantMessages, wantEvents, wantUsage int) {
		t.Helper()
		var messages, events, usage int
		if err := fixture.route.store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages
WHERE task_id=$1 AND message_kind=$2`, fixture.task.ID, conversation.MessageKindTaskProgress).Scan(&messages); err != nil {
			t.Fatal(err)
		}
		if err := fixture.route.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_events
WHERE task_id=$1 AND event_type='task.message' AND payload->>'message_id' IN
(SELECT id FROM conversation_messages WHERE task_id=$1 AND message_kind=$2)`,
			fixture.task.ID, conversation.MessageKindTaskProgress).Scan(&events); err != nil {
			t.Fatal(err)
		}
		if err := fixture.route.store.pool.QueryRow(ctx, `SELECT usage_tool_calls FROM tasks WHERE id=$1`, fixture.task.ID).Scan(&usage); err != nil {
			t.Fatal(err)
		}
		if messages != wantMessages || events != wantEvents || usage != wantUsage {
			t.Fatalf("persisted progress state messages/events/usage=%d/%d/%d, want %d/%d/%d",
				messages, events, usage, wantMessages, wantEvents, wantUsage)
		}
	}
	assertPersisted(1, 1, int(fixture.task.Usage.ToolCalls)+2)

	// A retry with the same root call identity must return the original message
	// without charging usage or creating another chat/event row.
	replayed, err := commit(firstCallID, summary, []app.TaskProgressMessageFactReference{ref})
	if err != nil || !replayed.Replayed || replayed.MessageID != first.MessageID {
		t.Fatalf("replay progress call: result=%+v err=%v", replayed, err)
	}
	assertPersisted(1, 1, int(fixture.task.Usage.ToolCalls)+2)
	if _, err := commit(firstCallID, "内容发生变化", []app.TaskProgressMessageFactReference{ref}); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("changed same-call progress message error=%v, want idempotency_conflict", err)
	}
	assertPersisted(1, 1, int(fixture.task.Usage.ToolCalls)+2)

	// Different tool calls may cite the same source set. They should share one
	// durable user-facing message while each accepted tool call is billed once.
	secondCallID := "call_progress_publish_02"
	admit(secondCallID)
	duplicateSource, err := commit(secondCallID, summary, []app.TaskProgressMessageFactReference{ref})
	if err != nil || !duplicateSource.Replayed || duplicateSource.MessageID != first.MessageID {
		t.Fatalf("duplicate source set result=%+v err=%v", duplicateSource, err)
	}
	assertPersisted(1, 1, int(fixture.task.Usage.ToolCalls)+3)

	// A source sequence that does not resolve to the committed task step must
	// fail closed and leave all durable outputs and usage untouched.
	badCallID := "call_progress_publish_bad"
	admit(badCallID)
	badRef := ref
	badRef.EventSequence++
	badRef.RecordID = testTaskProgressRecordID(t, fixture.task.ID, badRef.AgentSessionID,
		badRef.EventSequence, stepID, sourceCallID, revision)
	if _, err := commit(badCallID, "我正在核对关键信息。", []app.TaskProgressMessageFactReference{badRef}); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("uncommitted source reference error=%v, want forbidden", err)
	}
	assertPersisted(1, 1, int(fixture.task.Usage.ToolCalls)+3)

	// Force the last write in the transaction to fail. The preceding assistant
	// message, source set, receipt and usage debit must all roll back with it.
	const secondSourceCallID = "call_progress_source_read_02"
	secondSourceCall := app.ModelToolCall{CallID: secondSourceCallID, Name: "morde_web_read", Arguments: `{"url":"https://example.org/second"}`}
	secondStepID, _ := commitToolEvidenceReadFixture(t, fixture.route.store, sealer, fixture.modelFence, secondSourceCall,
		app.TaskStepDetailDocument{Object: "https://example.org/second", Input: "Read another article.", Result: "A second source was read."})
	var secondSourceSequence int64
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT sequence FROM task_events
WHERE task_id=$1 AND event_type='task.step' AND payload->>'step_id'=$2`, fixture.task.ID, secondStepID).Scan(&secondSourceSequence); err != nil {
		t.Fatal(err)
	}
	secondSourceRecordID := testTaskProgressRecordID(t, fixture.task.ID, fixture.modelFence.AgentRootSessionID,
		secondSourceSequence, secondStepID, secondSourceCallID, revision)
	rollbackCallID := "call_progress_publish_rollback"
	rollbackCall := fixture.call(rollbackCallID, "morde_report_progress", `{"summary":"我也核对了另一篇文章。","fact_refs":["`+secondSourceRecordID+`"]}`)
	if admission, err := fixture.route.store.AdmitAgentToolCall(ctx, rollbackCall, false); err != nil || admission.Status != app.AgentToolCallAdmitted {
		t.Fatalf("admit forced-rollback progress call: %+v err=%v", admission, err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `CREATE FUNCTION fail_task_progress_event_for_test() RETURNS trigger
LANGUAGE plpgsql AS $$ BEGIN
  IF NEW.event_type='task.message' THEN RAISE EXCEPTION 'forced task progress event failure'; END IF;
  RETURN NEW;

END $$`); err != nil {
		t.Fatalf("install forced transaction failure: %v", err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `CREATE TRIGGER fail_task_progress_event_for_test BEFORE INSERT ON task_events
FOR EACH ROW EXECUTE FUNCTION fail_task_progress_event_for_test()`); err != nil {
		t.Fatalf("install forced transaction trigger: %v", err)
	}
	if _, err := commit(rollbackCallID, "我也核对了另一篇文章。", []app.TaskProgressMessageFactReference{{
		RecordID: secondSourceRecordID, TaskID: fixture.task.ID, AgentSessionID: fixture.modelFence.AgentRootSessionID,
		EventSequence: secondSourceSequence, StepID: secondStepID, CallID: secondSourceCallID, TaskRevision: revision,
	}}); err == nil {
		t.Fatal("forced task.message event failure unexpectedly committed")
	}
	var messages, events, sourceSets, receipts, usage int
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT
(SELECT count(*) FROM conversation_messages WHERE task_id=$1 AND message_kind=$2),
(SELECT count(*) FROM task_events WHERE task_id=$1 AND event_type='task.message'),
(SELECT count(*) FROM task_progress_message_source_sets WHERE task_id=$1),
(SELECT count(*) FROM task_progress_message_receipts WHERE task_id=$1),
(SELECT usage_tool_calls FROM tasks WHERE id=$1)`, fixture.task.ID, conversation.MessageKindTaskProgress).
		Scan(&messages, &events, &sourceSets, &receipts, &usage); err != nil {
		t.Fatal(err)
	}
	if messages != 1 || events != 1 || sourceSets != 1 || receipts != 2 || usage != int(fixture.task.Usage.ToolCalls)+4 {
		t.Fatalf("failed progress transaction left partial state: messages=%d events=%d sources=%d receipts=%d usage=%d",
			messages, events, sourceSets, receipts, usage)
	}
}

func testTaskProgressRecordID(t *testing.T, taskID, agentID string, eventSequence int64, stepID, callID string, revision int64) string {
	t.Helper()
	revisionValue := revision
	identity := struct {
		Version      int    `json:"v"`
		TaskID       string `json:"task_id"`
		Source       string `json:"source"`
		AgentID      string `json:"agent_id,omitempty"`
		Sequence     int64  `json:"sequence"`
		Index        int    `json:"index"`
		Type         string `json:"type"`
		StepID       string `json:"step_id,omitempty"`
		CallID       string `json:"call_id,omitempty"`
		TaskRevision *int64 `json:"task_revision,omitempty"`
	}{1, taskID, "task-step", agentID, eventSequence, 0, "tool_operation", stepID, callID, &revisionValue}
	encoded, err := json.Marshal(identity)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > 1024 {
		t.Fatalf("encoded Task activity fixture identity is unexpectedly large: %d", len(encoded))
	}
	return "act1_" + base64.RawURLEncoding.EncodeToString(encoded)
}

func TestPostgresTaskProgressMessageRejectsUnadmittedToolCall(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "task-progress-message-admission", false)
	ref := app.TaskProgressMessageFactReference{RecordID: "act1_invalid_source", TaskID: fixture.task.ID,
		AgentSessionID: fixture.modelFence.AgentRootSessionID, EventSequence: 1, StepID: "s1234567",
		CallID: "call_source_step_1", TaskRevision: fixture.modelFence.TaskRevision}
	_, err := fixture.route.store.CommitTaskProgressMessage(ctx, app.TaskProgressMessageCommit{
		Fence: fixture.modelFence, CallID: "call_progress_without_admission", Summary: "尚在准备中。", FactRefs: []app.TaskProgressMessageFactReference{ref},
	})
	if domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("unadmitted progress call error=%v, want unauthenticated", err)
	}
	var messageCount int
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages
WHERE task_id=$1 AND message_kind=$2`, fixture.task.ID, conversation.MessageKindTaskProgress).Scan(&messageCount); err != nil {
		t.Fatal(err)
	}
	if messageCount != 0 {
		t.Fatalf("unadmitted tool call persisted %d progress messages", messageCount)
	}
}

func TestPostgresTaskProgressMessageFactIdentityIsBoundToCommittedStep(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "task-progress-message-fact-fence", false)
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	const sourceCallID = "call_progress_fact_source"
	sourceCall := app.ModelToolCall{CallID: sourceCallID, Name: "morde_web_read", Arguments: `{"url":"https://example.org/fact"}`}
	stepID, _ := commitToolEvidenceReadFixture(t, fixture.route.store, sealer, fixture.modelFence, sourceCall,
		app.TaskStepDetailDocument{Object: "https://example.org/fact", Input: "Read the page.", Result: "A verified source passage."})
	var sequence int64
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT sequence FROM task_events
WHERE task_id=$1 AND event_type='task.step' AND payload->>'step_id'=$2`, fixture.task.ID, stepID).Scan(&sequence); err != nil {
		t.Fatal(err)
	}
	callID := "call_progress_fact_publish"
	toolCall := fixture.call(callID, "morde_report_progress", `{}`)
	if admission, err := fixture.route.store.AdmitAgentToolCall(ctx, toolCall, false); err != nil || admission.Status != app.AgentToolCallAdmitted {
		t.Fatalf("admit fact-fence test call: %+v err=%v", admission, err)
	}
	valid := app.TaskProgressMessageFactReference{RecordID: testTaskProgressRecordID(t, fixture.task.ID,
		fixture.modelFence.AgentRootSessionID, sequence, stepID, sourceCallID, fixture.modelFence.TaskRevision),
		TaskID: fixture.task.ID, AgentSessionID: fixture.modelFence.AgentRootSessionID, EventSequence: sequence,
		StepID: stepID, CallID: sourceCallID, TaskRevision: fixture.modelFence.TaskRevision}
	wrongCall := valid
	wrongCall.CallID = "call_progress_unrelated_source"
	_, err = fixture.route.store.CommitTaskProgressMessage(ctx, app.TaskProgressMessageCommit{Fence: fixture.modelFence,
		CallID: callID, Summary: "我已经核对了来源。", FactRefs: []app.TaskProgressMessageFactReference{wrongCall}})
	if domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("mismatched step call identity error=%v, want forbidden", err)
	}
	if _, err := fixture.route.store.CommitTaskProgressMessage(ctx, app.TaskProgressMessageCommit{Fence: fixture.modelFence,
		CallID: callID, Summary: "我已经核对了来源。", FactRefs: []app.TaskProgressMessageFactReference{valid}}); err != nil {
		t.Fatalf("commit valid source after rejected identity: %v", err)
	}
	var messages, events int
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages
WHERE task_id=$1 AND message_kind=$2`, fixture.task.ID, conversation.MessageKindTaskProgress).Scan(&messages); err != nil {
		t.Fatal(err)
	}
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_events
WHERE task_id=$1 AND event_type='task.message'`, fixture.task.ID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if messages != 1 || events != 1 {
		t.Fatalf("valid current source persisted messages=%d progress-events=%d, want one each", messages, events)
	}
}
