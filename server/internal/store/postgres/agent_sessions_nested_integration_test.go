package postgres

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

func TestNestedAgentSessionsEnforceDepthSubtreeAndCancellation(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "nested-agent-subtree", false)
	service, err := app.NewAgentChildSessionService(fixture.route.store)
	if err != nil {
		t.Fatal(err)
	}
	root := fixture.fence.AgentSessionID
	baseline := rootAgentCheckpointBaselineForTest(t, fixture.route.store, fixture.task.ID, fixture.task.OwnerID, root)
	create := func(parent, key string, tools []string) app.AgentChildSession {
		t.Helper()
		child, replayed, err := service.Create(ctx, app.AgentChildSessionCommand{Fence: fixture.fence,
			ParentSessionID: parent, SpawnKey: key, RootCheckpointThroughSequence: baseline,
			Arguments: []byte(`{"objective":"inspect safely"}`), Title: "Inspect", AllowedTools: tools, Background: true})
		if err != nil || replayed || child.ParentSessionID != parent || child.RootCheckpointThroughSequence != baseline {
			t.Fatalf("create child of %q: child=%+v replayed=%t err=%v", parent, child, replayed, err)
		}
		return child
	}
	first := create(root, "first_parent", []string{"workspace_read", "workspace_search"})
	other := create(root, "other_parent", []string{"workspace_read"})
	grandchild := create(first.SessionID, "shared_spawn", []string{"workspace_read"})
	otherGrandchild := create(other.SessionID, "shared_spawn", []string{"workspace_read"})
	firstCancelTarget := create(first.SessionID, "first_cancel_target", []string{"workspace_read"})
	otherCancelTarget := create(other.SessionID, "other_cancel_target", []string{"workspace_read"})
	for _, actorAndJob := range []struct{ actor, job string }{
		{first.SessionID, firstCancelTarget.SessionID}, {other.SessionID, otherCancelTarget.SessionID},
	} {
		if _, _, err := service.RequestCancel(ctx, app.AgentChildSessionCancelCommand{Fence: fixture.fence,
			ActorSessionID: actorAndJob.actor, SessionID: actorAndJob.job, CallID: "same_cancel_call"}); err != nil {
			t.Fatalf("same cancellation call from separate coordinators collided: actor=%q err=%v", actorAndJob.actor, err)
		}
	}
	if grandchild.SessionID == otherGrandchild.SessionID {
		t.Fatal("different parents sharing a spawn key created the same child")
	}
	replayed, duplicate, err := service.Create(ctx, app.AgentChildSessionCommand{Fence: fixture.fence,
		ParentSessionID: first.SessionID, SpawnKey: "shared_spawn", RootCheckpointThroughSequence: baseline,
		Arguments: []byte(`{"objective":"inspect safely"}`), Title: "Inspect", AllowedTools: []string{"workspace_read"}, Background: true})
	if err != nil || !duplicate || replayed.SessionID != grandchild.SessionID {
		t.Fatalf("replay nested spawn: child=%+v replayed=%t err=%v", replayed, duplicate, err)
	}
	_, _, err = service.Create(ctx, app.AgentChildSessionCommand{Fence: fixture.fence,
		ParentSessionID: first.SessionID, SpawnKey: "shared_spawn", RootCheckpointThroughSequence: baseline,
		Arguments: []byte(`{"objective":"different work"}`), Title: "Inspect", AllowedTools: []string{"workspace_read"}, Background: true})
	if domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("nested spawn key accepted changed arguments: %v", err)
	}
	_, _, err = service.Create(ctx, app.AgentChildSessionCommand{Fence: fixture.fence,
		ParentSessionID: first.SessionID, SpawnKey: "stale_root_baseline", RootCheckpointThroughSequence: baseline + 1,
		Arguments: []byte(`{"objective":"inspect safely"}`), Title: "Inspect", AllowedTools: []string{"workspace_read"}})
	if domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("nested spawn accepted a mismatched root checkpoint baseline: %v", err)
	}
	_, _, err = service.Create(ctx, app.AgentChildSessionCommand{Fence: fixture.fence,
		ParentSessionID: first.SessionID, SpawnKey: "extra_tool", RootCheckpointThroughSequence: baseline,
		Arguments: []byte(`{"objective":"inspect safely"}`), Title: "Inspect", AllowedTools: []string{"shell_execute"}})
	if domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("nested child exceeded its parent's tool allowlist: %v", err)
	}
	_, _, err = service.Create(ctx, app.AgentChildSessionCommand{Fence: fixture.fence,
		ParentSessionID: grandchild.SessionID, SpawnKey: "too_deep", RootCheckpointThroughSequence: baseline,
		Arguments: []byte(`{"objective":"inspect safely"}`), Title: "Inspect", AllowedTools: []string{"workspace_read"}})
	if domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("third-level delegation was not rejected: %v", err)
	}
	rootChildren, err := service.List(ctx, fixture.fence, root)
	if err != nil || len(rootChildren) != 2 || rootChildren[0].SessionID != first.SessionID || rootChildren[1].SessionID != other.SessionID {
		t.Fatalf("root child list = %+v err=%v", rootChildren, err)
	}
	firstChildren, err := service.List(ctx, fixture.fence, first.SessionID)
	if err != nil || len(firstChildren) != 2 || firstChildren[0].SessionID != grandchild.SessionID || firstChildren[1].SessionID != firstCancelTarget.SessionID {
		t.Fatalf("coordinator child list = %+v err=%v", firstChildren, err)
	}
	if child, err := service.Get(ctx, fixture.fence, root, grandchild.SessionID); err != nil || child.SessionID != grandchild.SessionID {
		t.Fatalf("root cannot inspect its descendant: child=%+v err=%v", child, err)
	}
	if _, err := service.Get(ctx, fixture.fence, other.SessionID, grandchild.SessionID); domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("sibling coordinator accessed another subtree: %v", err)
	}
	if _, _, err := service.RequestCancel(ctx, app.AgentChildSessionCancelCommand{Fence: fixture.fence,
		ActorSessionID: other.SessionID, SessionID: grandchild.SessionID, CallID: "cancel_shared"}); domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("sibling coordinator cancelled another subtree: %v", err)
	}
	cancelled, duplicate, err := service.RequestCancel(ctx, app.AgentChildSessionCancelCommand{Fence: fixture.fence,
		ActorSessionID: root, SessionID: first.SessionID, CallID: "cancel_parent"})
	if err != nil || duplicate || !cancelled.CancelRequested {
		t.Fatalf("cancel parent: child=%+v replayed=%t err=%v", cancelled, duplicate, err)
	}
	for _, want := range []struct {
		id        string
		cancelled bool
	}{{grandchild.SessionID, true}, {other.SessionID, false}, {otherGrandchild.SessionID, false}} {
		child, err := service.Get(ctx, fixture.fence, root, want.id)
		if err != nil || child.CancelRequested != want.cancelled {
			t.Fatalf("cancellation state for %q: child=%+v err=%v", want.id, child, err)
		}
	}
	_, _, err = service.Create(ctx, app.AgentChildSessionCommand{Fence: fixture.fence,
		ParentSessionID: first.SessionID, SpawnKey: "new_after_cancel", RootCheckpointThroughSequence: baseline,
		Arguments: []byte(`{"objective":"inspect safely"}`), Title: "Inspect", AllowedTools: []string{"workspace_read"}})
	if domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("cancelled parent spawned a new child: %v", err)
	}
	if _, replayed, err := service.RequestCancel(ctx, app.AgentChildSessionCancelCommand{Fence: fixture.fence,
		ActorSessionID: first.SessionID, SessionID: firstCancelTarget.SessionID, CallID: "same_cancel_call"}); err != nil || !replayed {
		t.Fatalf("cancelled actor could not reconcile its previously persisted cancellation: replayed=%t err=%v", replayed, err)
	}
	if _, _, err := service.RequestCancel(ctx, app.AgentChildSessionCancelCommand{Fence: fixture.fence,
		ActorSessionID: first.SessionID, SessionID: grandchild.SessionID, CallID: "new_cancel_call"}); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("cancelled actor created a new cancellation operation: %v", err)
	}
	wrongOwner := fixture.fence
	wrongOwner.OwnerID = "u7654321"
	if _, err := service.Get(ctx, wrongOwner, root, grandchild.SessionID); domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("other owner accessed nested child: %v", err)
	}
	wrongTask := fixture.fence
	wrongTask.TaskID = "q7654321"
	if _, err := service.Get(ctx, wrongTask, root, grandchild.SessionID); domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("other task accessed nested child: %v", err)
	}
}

func TestAgentChildSessionSiblingLimitIsDurableAndIdempotent(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "agent-child-sibling-limit", false)
	service, err := app.NewAgentChildSessionService(fixture.route.store)
	if err != nil {
		t.Fatal(err)
	}
	root := fixture.fence.AgentSessionID
	baseline := rootAgentCheckpointBaselineForTest(t, fixture.route.store, fixture.task.ID, fixture.task.OwnerID, root)
	create := func(spawnKey string, maxChildren int) (app.AgentChildSession, bool, error) {
		return service.Create(ctx, app.AgentChildSessionCommand{Fence: fixture.fence, ParentSessionID: root,
			SpawnKey: spawnKey, RootCheckpointThroughSequence: baseline,
			Arguments: []byte(`{"objective":"inspect a public news source"}`), Title: "Inspect source",
			AllowedTools: []string{"workspace_read"}, Background: true, MaxChildren: maxChildren})
	}
	first, replayed, err := create("news_source_one", 3)
	if err != nil || replayed {
		t.Fatalf("create first news child: replayed=%t err=%v", replayed, err)
	}
	second, replayed, err := create("news_source_two", 3)
	if err != nil || replayed {
		t.Fatalf("create second news child: replayed=%t err=%v", replayed, err)
	}
	third, replayed, err := create("news_source_three", 3)
	if err != nil || replayed {
		t.Fatalf("create third news child: replayed=%t err=%v", replayed, err)
	}
	if first.SessionID == second.SessionID || second.SessionID == third.SessionID || first.SessionID == third.SessionID {
		t.Fatal("distinct news sources shared a child session")
	}
	if replay, duplicate, err := create("news_source_one", 3); err != nil || !duplicate || replay.SessionID != first.SessionID {
		t.Fatalf("same spawn replay failed at sibling cap: child=%+v replayed=%t err=%v", replay, duplicate, err)
	}
	if _, _, err := create("news_source_four", 3); domain.CodeOf(err) != domain.CodeQuotaExceeded {
		t.Fatalf("fourth sibling exceeded durable parallel research cap: %v", err)
	}
	children, err := service.List(ctx, fixture.fence, root)
	if err != nil || len(children) != 3 {
		t.Fatalf("root children after capped creation = %d, err=%v", len(children), err)
	}
}

func TestAgentChildSessionSiblingLimitHoldsUnderConcurrentCreates(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "agent-child-sibling-limit-concurrent", false)
	service, err := app.NewAgentChildSessionService(fixture.route.store)
	if err != nil {
		t.Fatal(err)
	}
	root := fixture.fence.AgentSessionID
	baseline := rootAgentCheckpointBaselineForTest(t, fixture.route.store, fixture.task.ID, fixture.task.OwnerID, root)
	type createResult struct {
		child    app.AgentChildSession
		err      error
		replayed bool
	}
	const callers = 6
	results := make(chan createResult, callers)
	var start sync.WaitGroup
	var workers sync.WaitGroup
	start.Add(1)
	workers.Add(callers)
	for index := 0; index < callers; index++ {
		go func(index int) {
			defer workers.Done()
			start.Wait()
			child, replayed, err := service.Create(ctx, app.AgentChildSessionCommand{Fence: fixture.fence,
				ParentSessionID: root, SpawnKey: fmt.Sprintf("news_source_%d", index),
				RootCheckpointThroughSequence: baseline, Arguments: []byte(fmt.Sprintf(`{"objective":"inspect source %d"}`, index)),
				Title: "Inspect source", AllowedTools: []string{"workspace_read"}, Background: true, MaxChildren: 3})
			results <- createResult{child: child, err: err, replayed: replayed}
		}(index)
	}
	start.Done()
	workers.Wait()
	close(results)
	succeeded, rejected := 0, 0
	seen := make(map[string]struct{}, 3)
	for result := range results {
		if result.err == nil && !result.replayed {
			succeeded++
			seen[result.child.SessionID] = struct{}{}
			continue
		}
		if domain.CodeOf(result.err) != domain.CodeQuotaExceeded {
			t.Fatalf("concurrent child create returned unexpected result: replayed=%t child=%+v err=%v", result.replayed, result.child, result.err)
		}
		rejected++
	}
	children, err := service.List(ctx, fixture.fence, root)
	if err != nil || succeeded != 3 || rejected != callers-3 || len(seen) != 3 || len(children) != 3 {
		t.Fatalf("concurrent sibling cap: succeeded=%d rejected=%d unique=%d stored=%d err=%v; want exactly 3 accepted",
			succeeded, rejected, len(seen), len(children), err)
	}
}
