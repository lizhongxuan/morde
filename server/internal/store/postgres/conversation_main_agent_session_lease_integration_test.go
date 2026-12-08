package postgres

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/task"
)

func TestMainAgentRoutesMessagesInConversationOrderWithOneWriter(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	first := f.receiveMainAgent(t, "main-agent-lease-first-001", "First user turn", app.ConversationRoutingInput{})
	secondClientID := "main-agent-lease-second-001"
	secondMessageID := mustID(t, domain.NewMessageID)
	secondHash := sha256.Sum256([]byte(secondClientID))
	secondMessage, _, err := f.store.AcceptConversationMessage(ctx, app.ConversationMessageReceipt{
		Message: conversation.Message{ID: secondMessageID, OwnerID: f.ownerID, ActorID: f.ownerID,
			ConversationID: f.conversation.ID, Role: conversation.RoleUser, Content: "Second user turn"},
		ServiceInstanceID: f.instanceID, ClientID: secondClientID, RequestHash: secondHash[:],
		Input:         app.ConversationRoutingInput{ModelID: "p1234567", Budget: task.Budget{ActiveSeconds: 120, ToolCalls: 5, ModelTokens: 1000}},
		Authorization: f.authorization,
	})
	if err != nil {
		t.Fatal(err)
	}
	if claim, found, err := f.store.ClaimConversationRoute(ctx, "parallel-route-worker", time.Minute); err != nil || found {
		t.Fatalf("claim second turn while the first turn owns the DSH session: claim=%+v found=%t err=%v", claim, found, err)
	}

	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = first.Input.ModelID
	decision := app.ParseConversationRouteDecisionForContext(`{"action":"reply","task_id":"","question":"","reply":"First response"}`, snapshot.Context)
	if decision.InvalidOutput || decision.Action != app.ConversationRouteReply {
		t.Fatalf("first turn decision = %+v", decision)
	}
	if err := f.store.ApplyConversationRoute(ctx, first, snapshot, decision); err != nil {
		t.Fatal(err)
	}

	second, found, err := f.store.ClaimConversationRoute(ctx, "parallel-route-worker", time.Minute)
	if err != nil || !found || second.Message.ID != secondMessage.ID {
		t.Fatalf("claim second turn after first settled: claim=%+v found=%t err=%v", second, found, err)
	}
	if second.ExecutionVersion != app.ConversationRouteExecutionVersionMainAgent || second.MainAgentSessionLeaseVersion != first.MainAgentSessionLeaseVersion+1 {
		t.Fatalf("second turn execution/session fence = version:%d session:%d; want version:%d session:%d",
			second.ExecutionVersion, second.MainAgentSessionLeaseVersion, app.ConversationRouteExecutionVersionMainAgent,
			first.MainAgentSessionLeaseVersion+1)
	}
	var activeMessage string
	var activeOwner string
	var activeLeaseVersion int64
	if err := f.store.pool.QueryRow(ctx, `SELECT active_message_id,lease_owner,lease_version
FROM conversation_main_agent_session_leases WHERE service_instance_id=$1::uuid AND owner_id=$2 AND actor_id=$3 AND conversation_id=$4`,
		second.ServiceInstanceID, second.Message.OwnerID, second.Message.ActorID, second.Message.ConversationID).
		Scan(&activeMessage, &activeOwner, &activeLeaseVersion); err != nil {
		t.Fatal(err)
	}
	if activeMessage != second.Message.ID || activeOwner != second.LeaseOwner || activeLeaseVersion != second.MainAgentSessionLeaseVersion {
		t.Fatalf("active main Agent lease = %q/%q/%d; want %q/%q/%d", activeMessage, activeOwner, activeLeaseVersion,
			second.Message.ID, second.LeaseOwner, second.MainAgentSessionLeaseVersion)
	}
}

func TestMainAgentSessionLeaseIsReleasedDuringAggregationWait(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	root := f.receiveMainAgent(t, "main-agent-lease-aggregation-001", "A request that may become a Task", app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = root.Input.ModelID
	started, err := f.store.BeginConversationRouteAggregation(ctx, root, snapshot,
		app.ConversationRouteDecision{Action: app.ConversationRouteNew})
	if err != nil || !started {
		t.Fatalf("begin aggregation wait: started=%t err=%v", started, err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_message_routes
SET aggregation_started_at=clock_timestamp()-interval '32 seconds',
    aggregation_deadline=clock_timestamp()-interval '31 seconds' WHERE message_id=$1`, root.Message.ID); err != nil {
		t.Fatal(err)
	}
	resumed, found, err := f.store.ClaimConversationRoute(ctx, "aggregate-resume-worker", time.Minute)
	if err != nil || !found || resumed.Message.ID != root.Message.ID ||
		resumed.MainAgentSessionLeaseVersion <= root.MainAgentSessionLeaseVersion {
		t.Fatalf("reclaim route after aggregation wait: claim=%+v found=%t err=%v", resumed, found, err)
	}
}
