package app

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/monitor"
	"morde/server/internal/domain/task"
)

func cloudDSHMonitorFixture(t *testing.T) (*CloudDSHToolBroker, *cloudDSHBrokerTaskStore, task.Task, *monitorStoreStub) {
	t.Helper()
	broker, store, claimed, _, _ := cloudDSHGoalScheduleTaskFixture(t)
	revision := int64(1)
	claimed.CurrentRevision, claimed.DesiredRevision = &revision, &revision
	store.details.Task.CurrentRevision, store.details.Task.DesiredRevision = &revision, &revision
	claimed.AgentInstanceID, claimed.AgentGeneration = "agent_monitor_test", 1
	store.details.Task.AgentInstanceID, store.details.Task.AgentGeneration = claimed.AgentInstanceID, claimed.AgentGeneration
	monitorStore := &monitorStoreStub{}
	service, err := NewMonitorService(monitorStore, &monitorAuthorizationStub{version: 1}, MonitorOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.SetMonitorService(service); err != nil {
		t.Fatal(err)
	}
	return broker, store, claimed, monitorStore
}

func cloudDSHMonitorFence(value task.Task) *ModelTaskFence {
	return &ModelTaskFence{TaskID: value.ID, OwnerID: value.OwnerID, InitiatorID: value.InitiatorID,
		TaskRevision: *value.CurrentRevision, LeaseOwner: value.Lease.Owner, LeaseVersion: value.Lease.Version,
		AgentInstanceID: value.AgentInstanceID, AgentGeneration: value.AgentGeneration,
		AgentSessionID: value.AgentSessionID, AgentRootSessionID: value.AgentSessionID,
		AuthorizationVersion: value.Authorization.Version}
}

func TestCloudDSHMonitorToolsAreBoundedAndAvailableToPersonalRootTasks(t *testing.T) {
	broker, _, claimed, _ := cloudDSHMonitorFixture(t)
	definitions, err := broker.Definitions(context.Background(), claimed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := validateAgentTools(definitions); err != nil {
		t.Fatalf("monitor tool definitions are invalid: %v", err)
	}
	seen := map[string]identity.Scope{}
	for _, definition := range definitions {
		seen[definition.Name] = definition.RequiredScope
	}
	if seen[cloudDSHMonitorCreateToolName] != identity.ScopeTaskSubmit ||
		seen[cloudDSHMonitorListToolName] != identity.ScopeTaskRead ||
		seen[cloudDSHMonitorStopToolName] != identity.ScopeTaskSubmit {
		t.Fatalf("monitor tool scopes = %#v", seen)
	}
	for _, unsupported := range []string{"morde_monitor_web", "morde_monitor_process", "morde_monitor_create_task"} {
		if seen[unsupported] != "" {
			t.Fatalf("unsupported monitor tool %q was exposed", unsupported)
		}
	}
}

func TestCloudDSHMonitorCreateUsesCurrentConversationAndStableReplay(t *testing.T) {
	broker, _, claimed, monitorStore := cloudDSHMonitorFixture(t)
	expires := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	call := ModelToolCall{CallID: "monitor-create-call-01", Name: cloudDSHMonitorCreateToolName,
		TaskFence: cloudDSHMonitorFence(claimed),
		Arguments: fmt.Sprintf(`{"condition":{"kind":"workspace_file","file":{"root_id":"w1234567","path":"reports/status.txt","predicate":"appears"},"task":null},"policy":{"mode":"once","check_interval_seconds":0,"expires_at":%q},"action":{"kind":"notify","task_id":"","task_revision":0,"wait_sequence":0,"event_type":""}}`, expires.Format(time.RFC3339Nano))}
	first, err := broker.execute(context.Background(), claimed, call, false, nil)
	if err != nil || first.Status != AgentToolSucceeded || monitorStore.createCalls != 1 ||
		monitorStore.created.OwnerID != claimed.OwnerID || monitorStore.created.ConversationID != claimed.ConversationID ||
		monitorStore.created.Condition.File == nil || monitorStore.created.Action.ConversationID != claimed.ConversationID {
		t.Fatalf("monitor create = %#v err=%v calls=%d record=%#v", first, err, monitorStore.createCalls, monitorStore.created)
	}
	var response struct {
		Monitor map[string]any `json:"monitor"`
	}
	if err := json.Unmarshal([]byte(first.Output), &response); err != nil {
		t.Fatal(err)
	}
	if response.Monitor["id"] != monitorStore.created.ID {
		t.Fatalf("monitor output = %s", first.Output)
	}
	if _, hasBaseline := response.Monitor["baseline"]; hasBaseline {
		t.Fatal("monitor output exposed a file baseline")
	}
	monitorStore.replay, monitorStore.replayFound = monitorStore.created, true
	replayed, err := broker.execute(context.Background(), claimed, call, true, &first.Output)
	if err != nil || replayed.Output != first.Output || monitorStore.createCalls != 1 {
		t.Fatalf("monitor replay = %#v err=%v create calls=%d", replayed, err, monitorStore.createCalls)
	}
}

func TestCloudDSHMonitorRejectsChildTasksAndUnsupportedActions(t *testing.T) {
	broker, _, claimed, monitorStore := cloudDSHMonitorFixture(t)
	call := ModelToolCall{CallID: "monitor-child-call", Name: cloudDSHMonitorCreateToolName,
		TaskFence: cloudDSHMonitorFence(claimed), Arguments: `{}`}
	call.TaskFence.AgentSessionID = "child_session_1"
	if _, err := broker.execute(context.Background(), claimed, call, false, nil); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("child monitor creation error = %v, want forbidden", err)
	}
	if monitorStore.createCalls != 0 {
		t.Fatal("child Task reached monitor service")
	}
	call = ModelToolCall{CallID: "monitor-create-task-call", Name: cloudDSHMonitorCreateToolName,
		TaskFence: cloudDSHMonitorFence(claimed),
		Arguments: `{"condition":{"kind":"task","file":null,"task":{"task_id":"q1234567","task_revision":1,"subject":"task","agent_session_id":"","expected_task_state":"completed","expected_agent_state":""}},"policy":{"mode":"once","check_interval_seconds":0,"expires_at":"2026-12-09T00:00:00Z"},"action":{"kind":"create_task","task_id":"","task_revision":0,"wait_sequence":0,"event_type":""}}`}
	if _, err := broker.execute(context.Background(), claimed, call, false, nil); domain.CodeOf(err) == "" {
		t.Fatal("unsupported create_task action was accepted")
	}
	if monitorStore.createCalls != 0 {
		t.Fatal("unsupported action reached monitor service")
	}
	call = ModelToolCall{CallID: "monitor-resume-revision-zero", Name: cloudDSHMonitorCreateToolName,
		TaskFence: cloudDSHMonitorFence(claimed),
		Arguments: fmt.Sprintf(`{"condition":{"kind":"task","file":null,"task":{"task_id":"q1234567","task_revision":0,"subject":"task","agent_session_id":"","expected_task_state":"queued","expected_agent_state":""}},"policy":{"mode":"once","check_interval_seconds":0,"expires_at":%q},"action":{"kind":"resume_wait","task_id":"q1234567","task_revision":0,"wait_sequence":1,"event_type":"workspace_changed"}}`, time.Now().UTC().Add(time.Hour).Format(time.RFC3339))}
	if _, err := broker.execute(context.Background(), claimed, call, false, nil); err != nil || monitorStore.createCalls != 1 ||
		monitorStore.created.Action.TaskRevision != 0 || monitorStore.created.Condition.Task.TaskRevision != 0 {
		t.Fatalf("revision zero exact wait monitor err=%v calls=%d record=%#v", err, monitorStore.createCalls, monitorStore.created)
	}
}

func TestCloudDSHMonitorListAndStopUseOwnerService(t *testing.T) {
	broker, _, claimed, monitorStore := cloudDSHMonitorFixture(t)
	monitorStore.list = MonitorPage{Items: []monitor.Record{{Monitor: monitor.Monitor{OwnerID: claimed.OwnerID,
		ConversationID: claimed.ConversationID, Status: monitor.StatusEnabled, Version: 2,
		Condition: monitor.Condition{Kind: monitor.ConditionTask, Task: &monitor.TaskCondition{TaskID: "q1234567",
			TaskRevision: 1, Subject: monitor.TaskSubjectTask, ExpectedTaskState: task.StatusCompleted}},
		Policy: monitor.Policy{Mode: monitor.ModeOnce, ExpiresAt: time.Now().Add(time.Hour)},
		Action: monitor.Action{Kind: monitor.ActionNotify, ConversationID: claimed.ConversationID}},
		ID: "n1234567", Generation: 1}}}
	list := ModelToolCall{CallID: "monitor-list-call", Name: cloudDSHMonitorListToolName,
		TaskFence: cloudDSHMonitorFence(claimed), Arguments: `{"status":"enabled","limit":10,"cursor":""}`}
	if _, err := broker.execute(context.Background(), claimed, list, false, nil); err != nil || monitorStore.listCalls != 1 || monitorStore.requestedOwner != claimed.OwnerID {
		t.Fatalf("monitor list err=%v calls=%d owner=%q", err, monitorStore.listCalls, monitorStore.requestedOwner)
	}
	monitorStore.control = monitorStore.list.Items[0]
	stop := ModelToolCall{CallID: "monitor-stop-call", Name: cloudDSHMonitorStopToolName,
		TaskFence: cloudDSHMonitorFence(claimed),
		Arguments: `{"monitor_id":"n1234567","expected_version":2}`}
	if _, err := broker.execute(context.Background(), claimed, stop, false, nil); err != nil || monitorStore.controlCalls != 1 ||
		monitorStore.requestedOwner != claimed.OwnerID || monitorStore.requestedID != "n1234567" ||
		monitorStore.requestedControl != monitor.ControlStop || monitorStore.requestedExpectedVer != 2 {
		t.Fatalf("monitor stop err=%v calls=%d owner=%q id=%q action=%q version=%d", err,
			monitorStore.controlCalls, monitorStore.requestedOwner, monitorStore.requestedID,
			monitorStore.requestedControl, monitorStore.requestedExpectedVer)
	}
}

func TestCloudDSHMonitorUnavailableOnProjectTasks(t *testing.T) {
	broker, store, claimed, monitorStore := cloudDSHMonitorFixture(t)
	claimed.ProjectID = "p1234567"
	store.details.Task.ProjectID = claimed.ProjectID
	store.details.Task.ConversationContext.ProjectID = claimed.ProjectID
	definitions, err := broker.Definitions(context.Background(), claimed)
	if err != nil {
		t.Fatal(err)
	}
	for _, definition := range definitions {
		if cloudDSHMonitorToolName(definition.Name) {
			t.Fatalf("project-scoped Task exposed monitor tool %q", definition.Name)
		}
	}
	call := ModelToolCall{CallID: "monitor-project-call", Name: cloudDSHMonitorListToolName,
		TaskFence: cloudDSHMonitorFence(claimed), Arguments: `{"status":"","limit":10,"cursor":""}`}
	if _, err := broker.execute(context.Background(), claimed, call, false, nil); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("project monitor error=%v, want forbidden", err)
	}
	if monitorStore.listCalls != 0 {
		t.Fatal("project Task reached monitor service")
	}
}
