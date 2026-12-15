package postgres

import (
	"context"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
)

func TestTaskAgentToolCallUsageAdmissionIsAtomicAndIdempotent(t *testing.T) {
	t.Run("concurrent unique calls cannot exceed fixed Task budget", func(t *testing.T) {
		fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "tool-usage-concurrent-budget", false)
		ctx := context.Background()
		if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks SET budget_tool_calls=2 WHERE id=$1`, fixture.task.ID); err != nil {
			t.Fatal(err)
		}
		const requests = 8
		var wg sync.WaitGroup
		var mu sync.Mutex
		admitted, exhausted := 0, 0
		unexpected := make([]error, 0)
		for index := 0; index < requests; index++ {
			index := index
			wg.Add(1)
			go func() {
				defer wg.Done()
				call := fixture.call("call_tool_usage_parallel_"+string(rune('a'+index)), "read_only", `{"index":`+string(rune('0'+index))+`}`)
				admission, err := fixture.route.store.AdmitAgentToolCall(ctx, call, false)
				mu.Lock()
				defer mu.Unlock()
				if err == nil && admission.Status == app.AgentToolCallAdmitted {
					admitted++
				} else if domain.CodeOf(err) == domain.CodeQuotaExceeded {
					exhausted++
				} else {
					unexpected = append(unexpected, err)
				}
			}()
		}
		wg.Wait()
		if admitted != 2 || exhausted != requests-2 || len(unexpected) != 0 {
			t.Fatalf("admission results admitted=%d exhausted=%d unexpected=%v", admitted, exhausted, unexpected)
		}
		var reservations int
		if err := fixture.route.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_agent_tool_call_usage
WHERE task_id=$1 AND state='reserved'`, fixture.task.ID).Scan(&reservations); err != nil || reservations != 2 {
			t.Fatalf("reserved tool calls=%d err=%v; want exactly two", reservations, err)
		}
	})

	t.Run("same call replay does not reserve twice and changed arguments conflict", func(t *testing.T) {
		fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "tool-usage-replay", false)
		ctx := context.Background()
		call := fixture.call("call_tool_usage_replay", "read_only", `{"path":"README.md"}`)
		for index, recovering := range []bool{false, true} {
			admission, err := fixture.route.store.AdmitAgentToolCall(ctx, call, recovering)
			if err != nil || admission.Status != app.AgentToolCallAdmitted {
				t.Fatalf("admission %d = %+v err=%v", index, admission, err)
			}
		}
		changed := fixture.call(call.CallID, call.Name, `{"path":"AGENTS.md"}`)
		if _, err := fixture.route.store.AdmitAgentToolCall(ctx, changed, true); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
			t.Fatalf("changed request replay error=%v; want idempotency conflict", err)
		}
		var reservations, usage int
		if err := fixture.route.store.pool.QueryRow(ctx, `SELECT count(*),(SELECT usage_tool_calls FROM tasks WHERE id=$1)
FROM task_agent_tool_call_usage WHERE task_id=$1 AND state<>'not_dispatched'`, fixture.task.ID).Scan(&reservations, &usage); err != nil {
			t.Fatal(err)
		}
		if reservations != 1 || usage != 0 {
			t.Fatalf("reservation/projection after replay = %d/%d; want one ledger row and unchanged Task projection", reservations, usage)
		}
	})
}

func TestTaskAgentToolCallUsageReleasesOnlyKnownUndispatchedAndKeepsUnknown(t *testing.T) {
	t.Run("known pre-dispatch guard releases capacity", func(t *testing.T) {
		fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "tool-usage-release", false)
		ctx := context.Background()
		if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks SET budget_tool_calls=1 WHERE id=$1`, fixture.task.ID); err != nil {
			t.Fatal(err)
		}
		first := fixture.call("call_tool_usage_guard", "read_only", `{}`)
		if admission, err := fixture.route.store.AdmitAgentToolCall(ctx, first, false); err != nil || admission.Status != app.AgentToolCallAdmitted {
			t.Fatalf("first admission=%+v err=%v", admission, err)
		}
		if err := fixture.route.store.RecordAgentToolCallUsage(ctx, first, app.AgentToolCallUsageNotDispatched,
			app.AgentToolUsageEvidenceWorkerGuard); err != nil {
			t.Fatalf("release known pre-dispatch call: %v", err)
		}
		second := fixture.call("call_tool_usage_after_guard", "read_only", `{}`)
		if admission, err := fixture.route.store.AdmitAgentToolCall(ctx, second, false); err != nil || admission.Status != app.AgentToolCallAdmitted {
			t.Fatalf("admission after released call=%+v err=%v", admission, err)
		}
		var released, reserved, projected int
		if err := fixture.route.store.pool.QueryRow(ctx, `SELECT
count(*) FILTER (WHERE state='not_dispatched'),count(*) FILTER (WHERE state='reserved'),
(SELECT usage_tool_calls FROM tasks WHERE id=$1)
FROM task_agent_tool_call_usage WHERE task_id=$1`, fixture.task.ID).Scan(&released, &reserved, &projected); err != nil {
			t.Fatal(err)
		}
		if released != 1 || reserved != 1 || projected != 0 {
			t.Fatalf("release/reservation/projection=%d/%d/%d", released, reserved, projected)
		}
	})

	t.Run("unknown recovery reuses the original reservation", func(t *testing.T) {
		fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "tool-usage-unknown", false)
		ctx := context.Background()
		if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks SET budget_tool_calls=1 WHERE id=$1`, fixture.task.ID); err != nil {
			t.Fatal(err)
		}
		call := fixture.call("call_tool_usage_unknown", "write_once", `{"value":"x"}`)
		if admission, err := fixture.route.store.AdmitAgentToolCall(ctx, call, false); err != nil || admission.Status != app.AgentToolCallAdmitted {
			t.Fatalf("initial admission=%+v err=%v", admission, err)
		}
		if err := fixture.route.store.RecordAgentToolCallUsage(ctx, call, app.AgentToolCallUsageDispatched,
			app.AgentToolUsageEvidenceWorkerDispatch); err != nil {
			t.Fatalf("mark dispatched: %v", err)
		}
		if err := fixture.route.store.RecordAgentToolCallUsage(ctx, call, app.AgentToolCallUsageUnknown,
			app.AgentToolUsageEvidenceOutcomeUnknown); err != nil {
			t.Fatalf("mark unknown: %v", err)
		}
		if admission, err := fixture.route.store.AdmitAgentToolCall(ctx, call, true); err != nil || admission.Status != app.AgentToolCallAdmitted {
			t.Fatalf("recovery admission=%+v err=%v", admission, err)
		}
		if err := fixture.route.store.RecordAgentToolCallUsage(ctx, call, app.AgentToolCallUsageDispatched,
			app.AgentToolUsageEvidenceWorkerDispatch); err != nil {
			t.Fatalf("recovery dispatch fence: %v", err)
		}
		if err := fixture.route.store.RecordAgentToolCallUsage(ctx, call, app.AgentToolCallUsageNotDispatched,
			app.AgentToolUsageEvidenceWorkerGuard); domain.CodeOf(err) != domain.CodeForbidden {
			t.Fatalf("worker guard cannot release an unknown dispatched operation: %v", err)
		}
		if err := fixture.route.store.RecordAgentToolCallUsage(ctx, call, app.AgentToolCallUsageNotDispatched,
			app.AgentToolUsageEvidenceBrokerNotDispatched); err != nil {
			t.Fatalf("release after Broker confirms no external dispatch: %v", err)
		}
		second := fixture.call("call_tool_usage_unknown_second", "read_only", `{}`)
		if admission, err := fixture.route.store.AdmitAgentToolCall(ctx, second, false); err != nil || admission.Status != app.AgentToolCallAdmitted {
			t.Fatalf("second call after Broker-proven no-dispatch=%+v err=%v; want capacity released", admission, err)
		}
		var released, reserved, unknown int
		if err := fixture.route.store.pool.QueryRow(ctx, `SELECT
count(*) FILTER (WHERE state='not_dispatched'),count(*) FILTER (WHERE state='reserved'),
count(*) FILTER (WHERE state='unknown') FROM task_agent_tool_call_usage WHERE task_id=$1`, fixture.task.ID).
			Scan(&released, &reserved, &unknown); err != nil {
			t.Fatal(err)
		}
		if released != 1 || reserved != 1 || unknown != 0 {
			t.Fatalf("released/reserved/unknown calls=%d/%d/%d; want 1/1/0", released, reserved, unknown)
		}
	})
}

func TestTaskAgentToolCallUsageAggregatesFullUsageForEveryBoundWorkItem(t *testing.T) {
	base := newProjectAttachmentFixture(t)
	ctx := context.Background()
	if _, err := base.store.pool.Exec(ctx, `INSERT INTO model_connections
(id,owner_id,name,base_url,model_name,api_key_cipher,capability_text,checked_at)
VALUES ('p1234567',$1,'tool usage test','http://127.0.0.1','test',decode(repeat('01',29),'hex'),true,clock_timestamp())`, base.owner.UserID); err != nil {
		t.Fatal(err)
	}
	token, err := base.store.GetTokenByID(ctx, testSessionTokenID(base.owner.UserID))
	if err != nil {
		t.Fatal(err)
	}
	route := routeActionsTestFixture{store: base.store, ownerID: base.owner.UserID, projectID: base.projectID,
		conversation: conversation.Conversation{ID: base.conversationID, OwnerID: base.owner.UserID, ProjectID: base.projectID},
		instanceID:   base.instanceID, authorization: taskAuthorizationForToolUsage(token)}
	first := createS03RunningAgentTask(t, route, "tool-usage-work-item-first", false)
	projects, err := app.NewProjectService(base.store)
	if err != nil {
		t.Fatal(err)
	}
	authorization := projectConversationTestAuthorization{}
	tasks, err := app.NewTaskService(base.store, authorization, authorization, projects)
	if err != nil {
		t.Fatal(err)
	}
	conversations, err := app.NewProjectConversationService(base.store, projects, tasks)
	if err != nil {
		t.Fatal(err)
	}
	secondConversation, _, err := conversations.Create(ctx, base.owner, base.projectID,
		app.CreateProjectConversationCommand{Title: "Second tool usage task", IdempotencyKey: "tool-usage-second-conversation"})
	if err != nil {
		t.Fatal(err)
	}
	secondRoute := route
	secondRoute.conversation = secondConversation
	second := createS03RunningAgentTaskForRequestWithAgentIdentity(t, secondRoute, "tool-usage-work-item-second", false,
		"Prepare the requested work", "", "s03-agent-instance-usage-second", "s03-agent-session-usage-second",
		"s03-agent-supervisor-usage-second", 0x3a)
	itemID, err := project.NewID()
	if err != nil {
		t.Fatal(err)
	}
	item := project.WorkItem{ID: itemID, ProjectID: base.projectID, Title: "Count tool usage",
		AcceptanceCriteria: []string{"calls counted once"}, AssigneeID: base.owner.UserID, State: project.WorkItemOpen, Version: 1}
	if _, replay, err := base.store.CreateProjectWorkItem(ctx, base.owner.UserID, item, "tool-usage-work-item-create"); err != nil || replay {
		t.Fatalf("create work item replay=%v err=%v", replay, err)
	}
	for _, current := range []s03AgentTaskFixture{first, second} {
		if err := base.store.WithTx(ctx, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO project_work_item_tasks(project_id,work_item_id,task_id,linked_by)
VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`, base.projectID, itemID, current.task.ID, base.owner.UserID); err != nil {
				return err
			}
			return bindTaskBudgetWorkItem(ctx, tx, base.projectID, itemID, current.task.ID)
		}); err != nil {
			t.Fatalf("bind Task %s to work item: %v", current.task.ID, err)
		}
	}
	calls := []app.ModelToolCall{
		first.call("call_tool_usage_work_item_first", "read_only", `{"path":"a"}`),
		second.call("call_tool_usage_work_item_second", "read_only", `{"path":"b"}`),
	}
	var wg sync.WaitGroup
	for index := range calls {
		index := index
		wg.Add(1)
		go func() {
			defer wg.Done()
			admission, err := base.store.AdmitAgentToolCall(ctx, calls[index], false)
			if err != nil || admission.Status != app.AgentToolCallAdmitted {
				t.Errorf("concurrent work-item admission %d=%+v err=%v", index, admission, err)
				return
			}
			if err := base.store.RecordAgentToolCallUsage(ctx, calls[index], app.AgentToolCallUsageDispatched,
				app.AgentToolUsageEvidenceWorkerDispatch); err != nil {
				t.Errorf("dispatch work-item call %d: %v", index, err)
				return
			}
			if err := base.store.RecordAgentToolCallUsage(ctx, calls[index], app.AgentToolCallUsageSettled,
				app.AgentToolUsageEvidenceWorkerResult); err != nil {
				t.Errorf("settle work-item call %d: %v", index, err)
			}
		}()
	}
	wg.Wait()
	// Simulate the existing Broker Task projection for one of the two calls.
	if _, err := base.store.pool.Exec(ctx, `UPDATE tasks SET usage_tool_calls=1 WHERE id=$1`, second.task.ID); err != nil {
		t.Fatal(err)
	}
	usage, err := base.store.GetTaskWorkItemToolCallUsage(ctx, base.owner.UserID, base.projectID, itemID)
	if err != nil {
		t.Fatal(err)
	}
	if usage.Total != 2 || usage.Settled != 2 || usage.Reserved != 0 || usage.Dispatched != 0 || usage.Unknown != 0 {
		t.Fatalf("work-item tool usage=%+v; want two full Task calls, counted once despite projection", usage)
	}
}

func taskAuthorizationForToolUsage(token identity.Token) task.Authorization {
	expiresAt := token.ExpiresAt
	return task.Authorization{Kind: string(identity.KindSession), TokenID: token.ID, Version: 1, ExpiresAt: &expiresAt}
}

func TestTaskAgentToolCallUsageBrokerWaitCanReReserveAndSettledIsTerminal(t *testing.T) {
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "tool-usage-broker-wait", false)
	ctx := context.Background()
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks SET budget_tool_calls=1 WHERE id=$1`, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	call := fixture.call("call_tool_usage_broker_wait", "write_once", `{"value":"x"}`)
	if admission, err := fixture.route.store.AdmitAgentToolCall(ctx, call, false); err != nil || admission.Status != app.AgentToolCallAdmitted {
		t.Fatalf("initial admission=%+v err=%v", admission, err)
	}
	if err := fixture.route.store.RecordAgentToolCallUsage(ctx, call, app.AgentToolCallUsageDispatched,
		app.AgentToolUsageEvidenceWorkerDispatch); err != nil {
		t.Fatal(err)
	}
	if err := fixture.route.store.RecordAgentToolCallUsage(ctx, call, app.AgentToolCallUsageNotDispatched,
		app.AgentToolUsageEvidenceBrokerNotDispatched); err != nil {
		t.Fatalf("record Broker-confirmed wait: %v", err)
	}
	if admission, err := fixture.route.store.AdmitAgentToolCall(ctx, call, true); err != nil || admission.Status != app.AgentToolCallAdmitted {
		t.Fatalf("same call admission after user wait=%+v err=%v", admission, err)
	}
	if err := fixture.route.store.RecordAgentToolCallUsage(ctx, call, app.AgentToolCallUsageDispatched,
		app.AgentToolUsageEvidenceWorkerDispatch); err != nil {
		t.Fatal(err)
	}
	if err := fixture.route.store.RecordAgentToolCallUsage(ctx, call, app.AgentToolCallUsageSettled,
		app.AgentToolUsageEvidenceWorkerResult); err != nil {
		t.Fatal(err)
	}
	if err := fixture.route.store.RecordAgentToolCallUsage(ctx, call, app.AgentToolCallUsageDispatched,
		app.AgentToolUsageEvidenceWorkerDispatch); err != nil {
		t.Fatalf("settled dispatch replay should be a no-op: %v", err)
	}
	var state string
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT state FROM task_agent_tool_call_usage WHERE task_id=$1 AND operation_key=$2`,
		fixture.task.ID, app.AgentOperationKey(call.CallID)).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != string(app.AgentToolCallUsageSettled) {
		t.Fatalf("settled call replay state=%s; want settled", state)
	}
}
