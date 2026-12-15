package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

func TestMainConversationTaskReadGuardChecksLeaseAndCredential(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	claim := f.receiveMainAgent(t, "main-task-read-guard-001", "show my tasks", app.ConversationRoutingInput{})
	if err := f.store.AuthorizeMainConversationTaskRead(ctx, claim); err != nil {
		t.Fatalf("authorized main turn was rejected: %v", err)
	}
	stale := claim
	stale.MainAgentSessionLeaseVersion++
	if err := f.store.AuthorizeMainConversationTaskRead(ctx, stale); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("stale main session lease was accepted: %v", err)
	}
	otherProject := claim
	otherProject.Input.ProjectID = "j1234567"
	if err := f.store.AuthorizeMainConversationTaskRead(ctx, otherProject); err == nil {
		t.Fatal("changed project scope was accepted")
	}
	otherActor := claim
	otherActor.Message.ActorID = "u7654321"
	if err := f.store.AuthorizeMainConversationTaskRead(ctx, otherActor); err == nil {
		t.Fatal("changed actor was accepted")
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`, claim.Authorization.TokenID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.AuthorizeMainConversationTaskRead(ctx, claim); domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("revoked credential was accepted: %v", err)
	}
}

func TestMainConversationRejectsLegacyToolTaskPromotion(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	claim := f.receiveMainAgent(t, "main-task-no-promotion-001", "find public information", app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	var before int
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE conversation_id=$1`, f.conversation.ID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	err = f.store.ApplyConversationRoute(ctx, claim, snapshot, app.ConversationRouteDecision{Action: app.ConversationRouteTool})
	if domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("legacy tool marker was accepted for main Agent: %v", err)
	}
	var after int
	var state string
	if err := f.store.pool.QueryRow(ctx, `SELECT
(SELECT count(*) FROM tasks WHERE conversation_id=$1),
(SELECT state FROM conversation_message_routes WHERE message_id=$2)`, f.conversation.ID, claim.Message.ID).Scan(&after, &state); err != nil ||
		after != before || state != "processing" {
		t.Fatalf("legacy tool marker changed Task or route: before=%d after=%d state=%q err=%v", before, after, state, err)
	}
}

func TestMainConversationResumeIsAtomicAndIdempotent(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	taskID := createConversationRouteActionTask(t, f, "main-resume-original-001", "prepare the release report")
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='paused' WHERE id=$1`, taskID); err != nil {
		t.Fatal(err)
	}
	claim := f.receiveMainAgent(t, "main-resume-request-001", "继续这个任务", app.ConversationRoutingInput{ReferenceTaskID: taskID})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	decision := app.ParseConversationRouteDecisionForContext(fmt.Sprintf(`{"action":"resume","task_id":%q}`, taskID), snapshot.Context)
	if decision.Action != app.ConversationRouteResume {
		t.Fatalf("explicit resume was not selected: %+v", decision)
	}
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, decision); err != nil {
		t.Fatal(err)
	}
	var status, route, delivery, messageTask string
	var events, idempotency, replies int
	err = f.store.pool.QueryRow(ctx, `SELECT
(SELECT status FROM tasks WHERE id=$1),
(SELECT state FROM conversation_message_routes WHERE message_id=$2),
(SELECT delivery_status FROM conversation_messages WHERE id=$2),
(SELECT COALESCE(task_id,'') FROM conversation_messages WHERE id=$2),
(SELECT count(*) FROM task_events WHERE task_id=$1 AND payload->>'action'='resume'),
(SELECT count(*) FROM idempotency_keys WHERE owner_id=$3 AND operation='task.action.resume' AND key=$4),
(SELECT count(*) FROM conversation_messages WHERE conversation_id=$5 AND role='assistant' AND content='已恢复任务，接下来会继续执行。')`,
		taskID, claim.Message.ID, f.ownerID, "conversation-resume-"+claim.Message.ID, f.conversation.ID).
		Scan(&status, &route, &delivery, &messageTask, &events, &idempotency, &replies)
	if err != nil || status != "queued" || route != "routed" || delivery != "applied" || messageTask != taskID ||
		events != 1 || idempotency != 1 || replies != 1 {
		t.Fatalf("resume outcome status=%q route=%q delivery=%q task=%q events=%d idempotency=%d replies=%d err=%v",
			status, route, delivery, messageTask, events, idempotency, replies, err)
	}
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, decision); err == nil {
		t.Fatal("stale route claim repeated a committed resume")
	}
}

func TestMainConversationResumeClarifiesAmbiguousTarget(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	first := createConversationRouteActionTask(t, f, "main-resume-ambiguous-a-001", "准备发布报告")
	second := createConversationRouteActionTask(t, f, "main-resume-ambiguous-b-001", "整理产品测试")
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='paused' WHERE id=ANY($1::text[])`, []string{first, second}); err != nil {
		t.Fatal(err)
	}
	claim := f.receiveMainAgent(t, "main-resume-ambiguous-001", "继续", app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	decision := app.ParseConversationRouteDecisionForContext(fmt.Sprintf(`{"action":"resume","task_id":%q}`, first), snapshot.Context)
	if decision.Action != app.ConversationRouteClarify {
		t.Fatalf("ambiguous resume was not clarified: %+v", decision)
	}
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, decision); err != nil {
		t.Fatal(err)
	}
	var paused int
	var route string
	if err := f.store.pool.QueryRow(ctx, `SELECT
(SELECT count(*) FROM tasks WHERE id=ANY($1::text[]) AND status='paused'),
(SELECT state FROM conversation_message_routes WHERE message_id=$2)`, []string{first, second}, claim.Message.ID).
		Scan(&paused, &route); err != nil || paused != 2 || route != "waiting_user" {
		t.Fatalf("ambiguous resume changed tasks: paused=%d route=%q err=%v", paused, route, err)
	}
}

func TestMainConversationResumeRollsBackWhenReplyFails(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	taskID := createConversationRouteActionTask(t, f, "main-resume-rollback-original", "rollback task")
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='paused' WHERE id=$1`, taskID); err != nil {
		t.Fatal(err)
	}
	claim := f.receiveMainAgent(t, "main-resume-rollback-001", "继续这个任务", app.ConversationRoutingInput{ReferenceTaskID: taskID})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	decision := app.ParseConversationRouteDecisionForContext(fmt.Sprintf(`{"action":"resume","task_id":%q}`, taskID), snapshot.Context)
	if _, err := f.store.pool.Exec(ctx, `CREATE FUNCTION test_resume_reject_reply() RETURNS trigger
LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'simulated reply failure'; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `CREATE TRIGGER test_resume_reject_reply BEFORE INSERT ON conversation_messages
FOR EACH ROW WHEN (NEW.role='assistant') EXECUTE FUNCTION test_resume_reject_reply()`); err != nil {
		t.Fatal(err)
	}
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, decision); err == nil {
		t.Fatal("simulated reply failure was ignored")
	}
	var status, route string
	var actions, events int
	if err := f.store.pool.QueryRow(ctx, `SELECT (SELECT status FROM tasks WHERE id=$1),
(SELECT state FROM conversation_message_routes WHERE message_id=$2),
(SELECT count(*) FROM idempotency_keys WHERE owner_id=$3 AND operation='task.action.resume' AND key=$4),
(SELECT count(*) FROM task_events WHERE task_id=$1 AND payload->>'action'='resume')`,
		taskID, claim.Message.ID, f.ownerID, "conversation-resume-"+claim.Message.ID).
		Scan(&status, &route, &actions, &events); err != nil || status != "paused" || route != "processing" || actions != 0 || events != 0 {
		t.Fatalf("failed reply left partial resume: status=%q route=%q actions=%d events=%d err=%v", status, route, actions, events, err)
	}
	if _, err := f.store.pool.Exec(ctx, `DROP TRIGGER test_resume_reject_reply ON conversation_messages`); err != nil {
		t.Fatal(err)
	}
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, decision); err != nil {
		t.Fatalf("resume could not be retried after rollback: %v", err)
	}
}

func TestMainConversationResumeRechecksConcurrentRevisionAndRevocation(t *testing.T) {
	t.Run("revision change", func(t *testing.T) {
		f := newRouteActionsTestFixture(t)
		ctx := context.Background()
		taskID := createConversationRouteActionTask(t, f, "main-resume-revision-original", "revision task")
		if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='paused' WHERE id=$1`, taskID); err != nil {
			t.Fatal(err)
		}
		claim := f.receiveMainAgent(t, "main-resume-revision-001", "继续这个任务", app.ConversationRoutingInput{ReferenceTaskID: taskID})
		snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
		if err != nil {
			t.Fatal(err)
		}
		decision := app.ParseConversationRouteDecisionForContext(fmt.Sprintf(`{"action":"resume","task_id":%q}`, taskID), snapshot.Context)
		tx, err := f.store.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `UPDATE tasks SET desired_revision=desired_revision+1 WHERE id=$1`, taskID); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- f.store.ApplyConversationRoute(ctx, claim, snapshot, decision) }()
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != nil && domain.CodeOf(err) != domain.CodeConflict {
				t.Fatalf("concurrent stale resume: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("concurrent resume did not complete")
		}
		var status string
		if err := f.store.pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id=$1`, taskID).Scan(&status); err != nil || status != "paused" {
			t.Fatalf("stale resume modified task: status=%q err=%v", status, err)
		}
	})
	t.Run("revoked token", func(t *testing.T) {
		f := newRouteActionsTestFixture(t)
		ctx := context.Background()
		taskID := createConversationRouteActionTask(t, f, "main-resume-revoke-original", "revoked task")
		if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET status='paused' WHERE id=$1`, taskID); err != nil {
			t.Fatal(err)
		}
		claim := f.receiveMainAgent(t, "main-resume-revoke-001", "继续这个任务", app.ConversationRoutingInput{ReferenceTaskID: taskID})
		snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
		if err != nil {
			t.Fatal(err)
		}
		decision := app.ParseConversationRouteDecisionForContext(fmt.Sprintf(`{"action":"resume","task_id":%q}`, taskID), snapshot.Context)
		if _, err := f.store.pool.Exec(ctx, `UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`, claim.Authorization.TokenID); err != nil {
			t.Fatal(err)
		}
		if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, decision); domain.CodeOf(err) != domain.CodeUnauthenticated {
			t.Fatalf("revoked resume was allowed: %v", err)
		}
		var status string
		if err := f.store.pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id=$1`, taskID).Scan(&status); err != nil || status != "paused" {
			t.Fatalf("revoked resume modified task: status=%q err=%v", status, err)
		}
	})
}

func TestMainConversationResumeRejectsOtherAccountTask(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	other := createPreRetirementTestUser(t, f.store, 2, 2000, 4096)
	otherConversation := createMainConversationForTest(t, f.store, other.ID)
	otherTaskID := mustID(t, domain.NewTaskID)
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO tasks
(id,owner_id,conversation_id,initiator_id,model_id,objective,status,auth_kind,auth_token_id,
budget_active_seconds,budget_tool_calls,budget_model_tokens,usage_model_tokens,execution_location)
VALUES ($1,$2,$3,$2,'p1234567','other account task','paused','session',$4,600,10,1000,0,'server')`,
		otherTaskID, other.ID, otherConversation.ID, testSessionTokenID(other.ID)); err != nil {
		t.Fatal(err)
	}
	claim := f.receiveMainAgent(t, "main-resume-other-account-001", "继续任务", app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	decision := app.ConversationRouteDecision{Action: app.ConversationRouteResume, TaskID: otherTaskID,
		ModelOutput: fmt.Sprintf(`{"action":"resume","task_id":%q}`, otherTaskID)}
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, decision); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("other account Task was accepted: %v", err)
	}
	var status string
	if err := f.store.pool.QueryRow(ctx, `SELECT status FROM tasks WHERE id=$1`, otherTaskID).Scan(&status); err != nil || status != "paused" {
		t.Fatalf("other account Task changed: status=%q err=%v", status, err)
	}
}
