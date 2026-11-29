package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

// Exercise settlement with structured model decisions, not natural-language
// classification: quoted stop wording has no force, and a stop decision without
// a validated target cannot choose between two active tasks.
func TestPersonalAgentConversationStopRequiresSpecificTarget(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	target := createConversationRouteActionTask(t, f, "revision-matrix-first", "Review the release Harness changes")
	sibling := createConversationRouteActionTask(t, f, "revision-matrix-second", "Review the release model budget changes")
	claimConversationRouteActionTask(t, f, target, "revision-matrix-first-worker")
	claimConversationRouteActionTask(t, f, sibling, "revision-matrix-second-worker")

	route := func(clientID, content string, input app.ConversationRoutingInput,
		decision func(app.ConversationRouteContext) app.ConversationRouteDecision,
	) app.ConversationRouteClaim {
		t.Helper()
		claim := f.receive(t, clientID, content, input)
		snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
		if err != nil {
			t.Fatal(err)
		}
		candidates := make(map[string]bool)
		for _, candidate := range snapshot.Context.Candidates {
			candidates[candidate.TaskID] = true
		}
		if len(snapshot.Context.Candidates) != 2 || !candidates[target] || !candidates[sibling] {
			t.Fatalf("wanted both active Task candidates, got %+v", snapshot.Context.Candidates)
		}
		snapshot.Context.ModelID = "p1234567"
		if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, decision(snapshot.Context)); err != nil {
			t.Fatal(err)
		}
		return claim
	}

	assertUnchanged := func() {
		t.Helper()
		assertConversationRouteActionTaskState(t, f, target, task.StatusRunning, 0, 0)
		assertConversationRouteActionTaskState(t, f, sibling, task.StatusRunning, 0, 0)
		var stops int
		if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_stop_requests WHERE task_id IN ($1,$2)`,
			target, sibling).Scan(&stops); err != nil || stops != 0 {
			t.Fatalf("non-control message wrote stop requests: count=%d err=%v", stops, err)
		}
	}
	assertReply := func(claim app.ConversationRouteClaim, wantState, wantReply string) {
		t.Helper()
		var state, taskID string
		var replyCount int
		err := f.store.pool.QueryRow(ctx, `SELECT r.state,COALESCE(m.task_id,''),
(SELECT count(*) FROM conversation_messages replies WHERE replies.conversation_id=m.conversation_id
 AND replies.owner_id=m.owner_id AND replies.actor_id=m.actor_id AND replies.role='assistant'
 AND replies.variant_group_id=m.id AND replies.content=$2)
FROM conversation_message_routes r JOIN conversation_messages m ON m.id=r.message_id WHERE r.message_id=$1`,
			claim.Message.ID, wantReply).Scan(&state, &taskID, &replyCount)
		if err != nil || state != wantState || taskID != "" || replyCount != 1 {
			t.Fatalf("route response: state=%q task=%q replies=%d err=%v, want state=%q with one unbound reply",
				state, taskID, replyCount, err, wantState)
		}
	}

	quoted := route("revision-matrix-quoted", "「不搞了」这句文案听起来太随意吗？", app.ConversationRoutingInput{},
		func(value app.ConversationRouteContext) app.ConversationRouteDecision {
			return app.ParseConversationRouteDecisionForContext(`{"action":"reply","reply":"这句文案比较口语。"}`, value)
		})
	assertUnchanged()
	assertReply(quoted, "routed", "这句文案比较口语。")

	ambiguous := route("revision-matrix-ambiguous", "那项发布审查先停下来。", app.ConversationRoutingInput{},
		func(app.ConversationRouteContext) app.ConversationRouteDecision {
			// Simulate an invalid persisted classifier result reaching settlement.
			return app.ConversationRouteDecision{Action: app.ConversationRouteStop, ModelOutput: `{"action":"stop"}`}
		})
	assertUnchanged()
	assertReply(ambiguous, "waiting_user", "我无法安全确认要停止的任务，请重新说明停止范围。")

	route("revision-matrix-specific", "只停止 Harness 审查，预算审查继续。",
		app.ConversationRoutingInput{ReferenceTaskID: target},
		func(value app.ConversationRouteContext) app.ConversationRouteDecision {
			return app.ParseConversationRouteDecisionForContext(fmt.Sprintf(`{"action":"stop","task_id":%q}`, target), value)
		})
	assertConversationRouteActionTaskState(t, f, target, task.StatusCancelling, 0, 0)
	assertConversationRouteActionTaskState(t, f, sibling, task.StatusRunning, 0, 0)
	stop, found, err := f.store.ClaimNextTaskStop(ctx, "revision-matrix-stop-worker", time.Minute)
	if err != nil || !found || stop.Task.ID != target {
		t.Fatalf("claim stop for %s: task=%q found=%t err=%v", target, stop.Task.ID, found, err)
	}
	if _, found, err := f.store.ClaimNextTaskStop(ctx, "revision-matrix-other-stop-worker", time.Minute); err != nil || found {
		t.Fatalf("unexpected additional stop: found=%t err=%v", found, err)
	}
}
