package app

import (
	"context"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/host"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/monitor"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

type monitorConversationReaderStub struct {
	value     conversation.Conversation
	err       error
	principal identity.Principal
	id        string
	calls     int
}

func (stub *monitorConversationReaderStub) Get(_ context.Context, principal identity.Principal, id string) (conversation.Conversation, error) {
	stub.calls++
	stub.principal, stub.id = principal, id
	return stub.value, stub.err
}

type monitorAuthorizationTaskReaderStub struct {
	details TaskDetails
	err     error
	taskID  string
	ownerID string
	calls   int
}

type monitorAuthorizationStepWaitReaderStub struct {
	*monitorAuthorizationTaskReaderStub
	current bool
	err     error
	action  monitor.Action
}

func (stub *monitorAuthorizationStepWaitReaderStub) ValidateMonitorStepWaitTarget(_ context.Context, ownerID, conversationID string, action monitor.Action) (bool, error) {
	if ownerID != "u1234567" || conversationID != "c1234567" {
		return false, domain.NewError(domain.CodeForbidden, "wrong scope")
	}
	stub.action = action
	return stub.current, stub.err
}

func (stub *monitorAuthorizationTaskReaderStub) GetTask(_ context.Context, taskID, ownerID string) (TaskDetails, error) {
	stub.calls++
	stub.taskID, stub.ownerID = taskID, ownerID
	return stub.details, stub.err
}

type monitorHostServiceStub struct {
	HostService
	value     host.Host
	err       error
	principal identity.Principal
	id        string
	calls     int
}

func (stub *monitorHostServiceStub) Get(_ context.Context, principal identity.Principal, id string) (host.Host, error) {
	stub.calls++
	stub.principal, stub.id = principal, id
	return stub.value, stub.err
}

type monitorWorkspaceReaderStub struct {
	value     workspace.Workspace
	err       error
	principal identity.Principal
	id        string
	calls     int
}

func (stub *monitorWorkspaceReaderStub) GetWorkspace(_ context.Context, principal identity.Principal, id string) (workspace.Workspace, error) {
	stub.calls++
	stub.principal, stub.id = principal, id
	return stub.value, stub.err
}

type monitorAuthorizationFixture struct {
	service      *MonitorAuthorizationService
	conversation *monitorConversationReaderStub
	tasks        *monitorAuthorizationTaskReaderStub
	hosts        *monitorHostServiceStub
	workspaces   *monitorWorkspaceReaderStub
}

func newMonitorAuthorizationFixture(t *testing.T) monitorAuthorizationFixture {
	t.Helper()
	fixture := monitorAuthorizationFixture{
		conversation: &monitorConversationReaderStub{value: conversation.Conversation{ID: "c1234567", OwnerID: "u1234567"}},
		tasks:        &monitorAuthorizationTaskReaderStub{},
		hosts:        &monitorHostServiceStub{value: host.Host{ID: "h1234567", OwnerID: "u1234567", State: host.StateRunning}},
		workspaces:   &monitorWorkspaceReaderStub{value: workspace.Workspace{ID: "w1234567", OwnerID: "u1234567", State: workspace.StateReady, Revision: 99}},
	}
	service, err := NewMonitorAuthorizationService(fixture.conversation, fixture.tasks, fixture.hosts, fixture.workspaces)
	if err != nil {
		t.Fatalf("NewMonitorAuthorizationService() error = %v", err)
	}
	fixture.service = service
	return fixture
}

func monitorAuthorizationBase() monitor.Monitor {
	return monitor.Monitor{
		OwnerID: "u1234567", ConversationID: "c1234567", Status: monitor.StatusEnabled, Version: 1,
		Condition: monitor.Condition{Kind: monitor.ConditionTask, Task: &monitor.TaskCondition{
			TaskID: "q1234567", TaskRevision: 3, Subject: monitor.TaskSubjectTask, ExpectedTaskState: task.StatusCompleted,
		}},
		Policy: monitor.Policy{Mode: monitor.ModeOnce, ExpiresAt: time.Now().UTC().Add(time.Hour)},
		Action: monitor.Action{Kind: monitor.ActionNotify, ConversationID: "c1234567"},
	}
}

func monitorAuthorizationTaskDetails(ownerID, conversationID string, revision, authVersion int64) TaskDetails {
	return TaskDetails{Task: task.Task{
		ID: "q1234567", OwnerID: ownerID, ConversationID: conversationID,
		CurrentRevision: &revision, DesiredRevision: &revision,
		Authorization: task.Authorization{Version: authVersion},
	}}
}

func TestMonitorAuthorizationTaskUsesExactOwnerRevisionAndTaskAuthorizationVersion(t *testing.T) {
	fixture := newMonitorAuthorizationFixture(t)
	fixture.tasks.details = monitorAuthorizationTaskDetails("u1234567", "c1234567", 3, 8)
	value := monitorAuthorizationBase()

	version, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", value)
	if err != nil || version != 8 {
		t.Fatalf("AuthorizeMonitor() = (%d, %v), want (8, nil)", version, err)
	}
	if fixture.tasks.taskID != "q1234567" || fixture.tasks.ownerID != "u1234567" || fixture.tasks.calls != 1 {
		t.Fatalf("TaskReader call = (%q, %q, %d)", fixture.tasks.taskID, fixture.tasks.ownerID, fixture.tasks.calls)
	}
	assertMonitorOwnerSession(t, fixture.conversation.principal)
	if fixture.conversation.id != "c1234567" || fixture.conversation.calls != 1 {
		t.Fatalf("ConversationService.Get call = (%q, %d)", fixture.conversation.id, fixture.conversation.calls)
	}
}

func TestMonitorAuthorizationRejectsMissingForeignAndMismatchedTasks(t *testing.T) {
	tests := []struct {
		name    string
		details TaskDetails
		err     error
		want    domain.ErrorCode
	}{
		{name: "missing", err: domain.NewError(domain.CodeNotFound, "not found"), want: domain.CodeNotFound},
		{name: "foreign owner", details: monitorAuthorizationTaskDetails("u7654321", "c1234567", 3, 8), want: domain.CodeNotFound},
		{name: "other conversation", details: monitorAuthorizationTaskDetails("u1234567", "c7654321", 3, 8), want: domain.CodeNotFound},
		{name: "stale revision", details: monitorAuthorizationTaskDetails("u1234567", "c1234567", 2, 8), want: domain.CodeConflict},
		{name: "desired revision differs", details: func() TaskDetails {
			value := monitorAuthorizationTaskDetails("u1234567", "c1234567", 3, 8)
			desired := int64(4)
			value.Task.DesiredRevision = &desired
			return value
		}(), want: domain.CodeConflict},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newMonitorAuthorizationFixture(t)
			fixture.tasks.details, fixture.tasks.err = test.details, test.err
			_, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", monitorAuthorizationBase())
			if err == nil || domain.CodeOf(err) != test.want {
				t.Fatalf("AuthorizeMonitor() error = %v, want code %q", err, test.want)
			}
		})
	}
}

func TestMonitorAuthorizationRejectsNegativeRevision(t *testing.T) {
	fixture := newMonitorAuthorizationFixture(t)
	fixture.tasks.details = monitorAuthorizationTaskDetails("u1234567", "c1234567", 3, 8)
	value := monitorAuthorizationBase()
	value.Condition.Task.TaskRevision = -1
	if _, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", value); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("negative revision error = %v, want invalid argument", err)
	}
	if fixture.tasks.calls != 0 {
		t.Fatalf("TaskReader called %d times for negative revision", fixture.tasks.calls)
	}
}

func TestMonitorAuthorizationAllowsInitialTaskWaitRevisionZero(t *testing.T) {
	fixture := newMonitorAuthorizationFixture(t)
	fixture.tasks.details = monitorAuthorizationTaskDetails("u1234567", "c1234567", 0, 12)
	fixture.tasks.details.Task.Status = task.StatusQueued
	fixture.tasks.details.Task.WaitingReason = task.WaitingReasonExternalConditions
	fixture.tasks.details.ExternalWait = &TaskExternalWaitOutcome{
		TaskRevision: 0, WaitSequence: 1, State: task.WaitStateActive, WakeEventTypes: []string{"workspace_changed"},
	}
	value := monitorAuthorizationBase()
	value.Condition.Task.TaskRevision = 0
	value.Condition.Task.ExpectedTaskState = task.StatusQueued
	value.Action = monitor.Action{Kind: monitor.ActionResume, TaskID: "q1234567", TaskRevision: 0,
		WaitSequence: 1, EventType: "workspace_changed"}
	if version, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", value); err != nil || version != 12 {
		t.Fatalf("initial Task wait authorization = (%d, %v), want (12, nil)", version, err)
	}
}

func TestMonitorAuthorizationBindsAgentSessionToExactRevision(t *testing.T) {
	fixture := newMonitorAuthorizationFixture(t)
	fixture.tasks.details = monitorAuthorizationTaskDetails("u1234567", "c1234567", 3, 8)
	fixture.tasks.details.Steps = []task.Step{{AgentSessionID: "agent.child.1", TaskRevision: monitorAuthorizationInt64Pointer(3)}}
	value := monitorAuthorizationBase()
	value.Condition.Task.Subject = monitor.TaskSubjectAgent
	value.Condition.Task.AgentSessionID = "agent.child.1"
	value.Condition.Task.ExpectedTaskState = ""
	value.Condition.Task.ExpectedAgentState = task.StepRunning
	if version, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", value); err != nil || version != 8 {
		t.Fatalf("revision-bound Agent authorization = (%d, %v)", version, err)
	}

	fixture.tasks.details.Steps[0].TaskRevision = monitorAuthorizationInt64Pointer(2)
	if _, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", value); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("stale Agent revision error = %v, want not found", err)
	}
}

func TestMonitorAuthorizationResumeWaitChecksStateRevisionSequenceAndEvent(t *testing.T) {
	fixture := newMonitorAuthorizationFixture(t)
	fixture.tasks.details = monitorAuthorizationTaskDetails("u1234567", "c1234567", 3, 12)
	fixture.tasks.details.Task.Status = task.StatusQueued
	fixture.tasks.details.Task.WaitingReason = task.WaitingReasonExternalConditions
	fixture.tasks.details.ExternalWait = &TaskExternalWaitOutcome{
		TaskRevision: 3, WaitSequence: 7, State: task.WaitStateActive,
		WakeEventTypes: []string{"workspace_changed", "approval_resolved"},
	}
	value := monitorAuthorizationBase()
	value.Action = monitor.Action{Kind: monitor.ActionResume, TaskID: "q1234567", TaskRevision: 3,
		WaitSequence: 7, EventType: "approval_resolved"}
	if version, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", value); err != nil || version != 12 {
		t.Fatalf("active wait authorization = (%d, %v), want (12, nil)", version, err)
	}

	tests := []struct {
		name   string
		mutate func(*TaskDetails, *monitor.Action)
	}{
		{name: "consumed state", mutate: func(details *TaskDetails, _ *monitor.Action) { details.ExternalWait.State = task.WaitStateConsumed }},
		{name: "wait revision", mutate: func(details *TaskDetails, _ *monitor.Action) { details.ExternalWait.TaskRevision++ }},
		{name: "wait sequence", mutate: func(details *TaskDetails, _ *monitor.Action) { details.ExternalWait.WaitSequence++ }},
		{name: "event type", mutate: func(_ *TaskDetails, action *monitor.Action) { action.EventType = "task_completed" }},
		{name: "task status", mutate: func(details *TaskDetails, _ *monitor.Action) { details.Task.Status = task.StatusRunning }},
		{name: "waiting reason", mutate: func(details *TaskDetails, _ *monitor.Action) { details.Task.WaitingReason = "user_input" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newMonitorAuthorizationFixture(t)
			fixture.tasks.details = monitorAuthorizationTaskDetails("u1234567", "c1234567", 3, 12)
			fixture.tasks.details.Task.Status = task.StatusQueued
			fixture.tasks.details.Task.WaitingReason = task.WaitingReasonExternalConditions
			fixture.tasks.details.ExternalWait = &TaskExternalWaitOutcome{
				TaskRevision: 3, WaitSequence: 7, State: task.WaitStateReady, WakeEventTypes: []string{"approval_resolved"},
			}
			candidate := monitorAuthorizationBase()
			candidate.Action = monitor.Action{Kind: monitor.ActionResume, TaskID: "q1234567", TaskRevision: 3,
				WaitSequence: 7, EventType: "approval_resolved"}
			test.mutate(&fixture.tasks.details, &candidate.Action)
			if _, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", candidate); domain.CodeOf(err) != domain.CodeConflict {
				t.Fatalf("invalid external wait error = %v, want conflict", err)
			}
		})
	}
}

func TestMonitorAuthorizationUsesPersistedStepWaitTarget(t *testing.T) {
	fixture := newMonitorAuthorizationFixture(t)
	fixture.tasks.details = monitorAuthorizationTaskDetails("u1234567", "c1234567", 3, 12)
	fixture.tasks.details.Task.Status = task.StatusRunning
	reader := &monitorAuthorizationStepWaitReaderStub{monitorAuthorizationTaskReaderStub: fixture.tasks, current: true}
	fixture.service.tasks = reader
	value := monitorAuthorizationBase()
	value.Action = monitor.Action{Kind: monitor.ActionResume, TaskID: "q1234567", TaskRevision: 3,
		WaitSequence: 7, EventType: "workspace_changed"}
	if version, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", value); err != nil || version != 12 || reader.action != value.Action {
		t.Fatalf("authorized persisted step wait = (%d, %v), action=%+v", version, err, reader.action)
	}
	reader.current = false
	if _, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", value); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("unmatched step wait was authorized: %v", err)
	}
}

func TestMonitorAuthorizationRestrictsNotifyAndCreateTaskToBoundConversation(t *testing.T) {
	fixture := newMonitorAuthorizationFixture(t)
	fixture.tasks.details = monitorAuthorizationTaskDetails("u1234567", "c1234567", 3, 8)
	tests := []monitor.Action{
		{Kind: monitor.ActionNotify, ConversationID: "c7654321"},
		{Kind: monitor.ActionCreateTask, ConversationID: "c7654321", Objective: "follow up"},
	}
	for _, action := range tests {
		value := monitorAuthorizationBase()
		value.Action = action
		if _, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", value); domain.CodeOf(err) != domain.CodeForbidden {
			t.Fatalf("action %q error = %v, want forbidden", action.Kind, err)
		}
	}
}

func TestMonitorAuthorizationRevalidatesOwnerReadableWorkspaceAndStableVersion(t *testing.T) {
	fixture := newMonitorAuthorizationFixture(t)
	value := monitorAuthorizationBase()
	value.Condition = monitor.Condition{Kind: monitor.ConditionFile, File: &monitor.FileCondition{
		Root: monitor.ResourceTarget{Kind: monitor.ResourceWorkspace, ID: "w1234567"}, Path: "reports/state.json", Predicate: monitor.FileAppears,
	}}
	if version, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", value); err != nil || version != 1 {
		t.Fatalf("workspace authorization = (%d, %v), want stable version 1", version, err)
	}
	assertMonitorOwnerSession(t, fixture.workspaces.principal)
	if fixture.workspaces.id != "w1234567" {
		t.Fatalf("WorkspaceService.GetWorkspace id = %q", fixture.workspaces.id)
	}

	fixture.workspaces.value.OwnerID = "u7654321"
	if _, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", value); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("revoked Workspace owner error = %v, want not found", err)
	}
	fixture.workspaces.value.OwnerID = "u1234567"
	fixture.workspaces.value.State = workspace.StateDeleting
	if _, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", value); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("unreadable Workspace error = %v, want not found", err)
	}
}

func TestMonitorAuthorizationRevalidatesOwnerHostAndAllowsProcessChecks(t *testing.T) {
	fixture := newMonitorAuthorizationFixture(t)
	value := monitorAuthorizationBase()
	value.Condition = monitor.Condition{Kind: monitor.ConditionProcess, Process: &monitor.ProcessCondition{
		Target: monitor.ResourceTarget{Kind: monitor.ResourceHost, ID: "h1234567"}, PID: 123, StartIdentity: "start-token-1", Predicate: monitor.ProcessRuns,
	}}
	if version, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", value); err != nil || version != 1 {
		t.Fatalf("Host process authorization = (%d, %v), want stable version 1", version, err)
	}
	assertMonitorOwnerSession(t, fixture.hosts.principal)

	fixture.hosts.value.OwnerID = "u7654321"
	if _, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", value); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("revoked Host owner error = %v, want not found", err)
	}
	fixture.hosts.value.OwnerID = "u1234567"
	fixture.hosts.value.State = host.StateStopped
	if _, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", value); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("unreadable Host state error = %v, want not found", err)
	}
	fixture.hosts.value.State = host.StateRunning
	fixture.hosts.value.State = host.StateDeleted
	if _, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", value); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("deleted Host error = %v, want not found", err)
	}
}

func TestMonitorAuthorizationExplicitlyRejectsUnsupportedTargetKinds(t *testing.T) {
	tests := []struct {
		name string
		root monitor.ResourceTarget
	}{
		{name: "device", root: monitor.ResourceTarget{Kind: monitor.ResourceDevice, ID: "i1234567"}},
		{name: "vm", root: monitor.ResourceTarget{Kind: monitor.ResourceVM, ID: "vm-01"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newMonitorAuthorizationFixture(t)
			value := monitorAuthorizationBase()
			value.Condition = monitor.Condition{Kind: monitor.ConditionFile, File: &monitor.FileCondition{
				Root: test.root, Path: "state.json", Predicate: monitor.FileAppears,
			}}
			if _, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", value); domain.CodeOf(err) != domain.CodeUnsupported {
				t.Fatalf("unsupported target error = %v, want unsupported", err)
			}
		})
	}
}

func TestMonitorAuthorizationAllowsOwnerBoundPublicWebCondition(t *testing.T) {
	fixture := newMonitorAuthorizationFixture(t)
	value := monitorAuthorizationBase()
	value.Condition = monitor.Condition{Kind: monitor.ConditionWeb, Web: &monitor.WebCondition{
		URL: "https://example.com/status", Text: "ready", Predicate: monitor.WebContains,
	}}
	if version, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", value); err != nil || version != monitorResourceAuthorizationVersion {
		t.Fatalf("public web authorization = (%d, %v), want stable version %d", version, err, monitorResourceAuthorizationVersion)
	}
	if fixture.conversation.calls != 1 || fixture.conversation.id != value.ConversationID {
		t.Fatalf("web monitor conversation authorization = %d calls for %q", fixture.conversation.calls, fixture.conversation.id)
	}
}

func TestMonitorAuthorizationRejectsConversationOwnerMismatchAndUnavailableReads(t *testing.T) {
	tests := []struct {
		name string
		set  func(*monitorAuthorizationFixture)
	}{
		{name: "owner mismatch", set: func(f *monitorAuthorizationFixture) { f.conversation.value.OwnerID = "u7654321" }},
		{name: "missing conversation", set: func(f *monitorAuthorizationFixture) {
			f.conversation.err = domain.NewError(domain.CodeNotFound, "not found")
		}},
		{name: "revoked host read", set: func(f *monitorAuthorizationFixture) { f.hosts.err = domain.NewError(domain.CodeForbidden, "revoked") }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newMonitorAuthorizationFixture(t)
			test.set(&fixture)
			if test.name == "revoked host read" {
				value := monitorAuthorizationBase()
				value.Condition = monitor.Condition{Kind: monitor.ConditionFile, File: &monitor.FileCondition{
					Root: monitor.ResourceTarget{Kind: monitor.ResourceHost, ID: "h1234567"}, Path: "state.json", Predicate: monitor.FileAppears,
				}}
				if _, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", value); domain.CodeOf(err) != domain.CodeNotFound {
					t.Fatalf("revoked Host read error = %v, want not found", err)
				}
				return
			}
			if _, err := fixture.service.AuthorizeMonitor(context.Background(), "u1234567", monitorAuthorizationBase()); domain.CodeOf(err) != domain.CodeNotFound {
				t.Fatalf("conversation authorization error = %v, want not found", err)
			}
		})
	}
}

func TestMonitorAuthorizationRejectsOwnerArgumentMismatch(t *testing.T) {
	fixture := newMonitorAuthorizationFixture(t)
	if _, err := fixture.service.AuthorizeMonitor(context.Background(), "u7654321", monitorAuthorizationBase()); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("owner mismatch error = %v, want forbidden", err)
	}
	if fixture.conversation.calls != 0 {
		t.Fatalf("ConversationService called %d times for mismatched owner", fixture.conversation.calls)
	}
}

func TestNewMonitorAuthorizationServiceRequiresDependencies(t *testing.T) {
	fixture := newMonitorAuthorizationFixture(t)
	if _, err := NewMonitorAuthorizationService(nil, fixture.tasks, fixture.hosts, fixture.workspaces); err == nil {
		t.Fatal("NewMonitorAuthorizationService accepted nil ConversationService")
	}
}

func assertMonitorOwnerSession(t *testing.T, principal identity.Principal) {
	t.Helper()
	if principal.UserID != "u1234567" || principal.Role != identity.RoleUser || principal.Kind != identity.KindSession ||
		principal.TokenID != "t0000000" || principal.ClientInstallationID != "" || principal.HostScope != "" ||
		principal.HostGeneration != 0 || principal.ReplicaWorkspaceID != "" || principal.BindingVersion != 0 ||
		len(principal.HostIDs) != 0 || len(principal.WorkspaceIDs) != 0 || len(principal.Scopes) != 0 {
		t.Fatalf("Portal owner principal has extra authority: %#v", principal)
	}
}

func monitorAuthorizationInt64Pointer(value int64) *int64 { return &value }
