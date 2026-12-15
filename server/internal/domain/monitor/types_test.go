package monitor

import (
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain/task"
)

func TestConditionRequiresOneMatchingVariant(t *testing.T) {
	file := &FileCondition{Root: ResourceTarget{Kind: ResourceHost, ID: "h1234567"}, Path: "report.txt", Predicate: FileAppears}
	if err := (Condition{Kind: ConditionFile, File: file}).Validate(); err != nil {
		t.Fatalf("valid file condition: %v", err)
	}
	for _, invalid := range []Condition{
		{},
		{Kind: ConditionFile},
		{Kind: ConditionProcess, File: file},
		{Kind: ConditionFile, File: file, Task: &TaskCondition{}},
	} {
		if err := invalid.Validate(); err == nil {
			t.Fatalf("invalid condition %#v was accepted", invalid)
		}
	}
}

func TestFileConditionsBindRootAndSafeRelativePath(t *testing.T) {
	valid := FileCondition{Root: ResourceTarget{Kind: ResourceVM, ID: "local-vm-1"}, Path: "workspace/project/result.txt", Predicate: FileAppears}
	if err := valid.Validate(); err != nil {
		t.Fatalf("VM file condition: %v", err)
	}
	for _, invalid := range []FileCondition{
		{Root: ResourceTarget{Kind: ResourceHost, ID: "h1234567"}, Path: "../secret", Predicate: FileAppears},
		{Root: ResourceTarget{Kind: ResourceDevice, ID: "unknown"}, Path: "result.txt", Predicate: FileAppears},
		{Root: ResourceTarget{Kind: ResourceWorkspace, ID: "w1234567"}, Path: "/etc/passwd", Predicate: FileAppears},
	} {
		if err := invalid.Validate(); err == nil {
			t.Fatalf("invalid file condition %#v was accepted", invalid)
		}
	}
}

func TestFileDisappearanceAndChangeRequireVerifiedBaseline(t *testing.T) {
	root := ResourceTarget{Kind: ResourceHost, ID: "h1234567"}
	goodBaseline := &FileBaseline{Exists: true, SHA256Hex: strings.Repeat("a", 64)}
	for _, valid := range []FileCondition{
		{Root: root, Path: "report.txt", Predicate: FileDisappears, Baseline: goodBaseline},
		{Root: root, Path: "report.txt", Predicate: FileChanges, Baseline: goodBaseline},
		{Root: root, Path: "report.txt", Predicate: FileAppears},
	} {
		if err := valid.Validate(); err != nil {
			t.Fatalf("valid file condition %#v: %v", valid, err)
		}
	}
	for _, invalid := range []FileCondition{
		{Root: root, Path: "report.txt", Predicate: FileDisappears},
		{Root: root, Path: "report.txt", Predicate: FileChanges, Baseline: &FileBaseline{Exists: true, SHA256Hex: "bad"}},
		{Root: root, Path: "report.txt", Predicate: FileDisappears, Baseline: &FileBaseline{Exists: false}},
		{Root: root, Path: "report.txt", Predicate: FileAppears, Baseline: goodBaseline},
	} {
		if err := invalid.Validate(); err == nil {
			t.Fatalf("invalid file baseline %#v was accepted", invalid)
		}
	}
}

func TestProcessConditionRequiresStableIdentityAndComputerTarget(t *testing.T) {
	valid := ProcessCondition{Target: ResourceTarget{Kind: ResourceDevice, ID: "i1234567"}, PID: 101,
		StartIdentity: "start-epoch-123", Predicate: ProcessExits}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid process condition: %v", err)
	}
	for _, invalid := range []ProcessCondition{
		{Target: valid.Target, PID: 0, StartIdentity: valid.StartIdentity, Predicate: ProcessExits},
		{Target: valid.Target, PID: 101, Predicate: ProcessExits},
		{Target: ResourceTarget{Kind: ResourceWorkspace, ID: "w1234567"}, PID: 101, StartIdentity: "start-1", Predicate: ProcessRuns},
		{Target: valid.Target, PID: 101, StartIdentity: "start-1", Predicate: "idle"},
	} {
		if err := invalid.Validate(); err == nil {
			t.Fatalf("invalid process condition %#v was accepted", invalid)
		}
	}
}

func TestWebConditionValidatesURLAndObservedText(t *testing.T) {
	valid := WebCondition{URL: "https://example.test/status", Text: "ready", Predicate: WebContains}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid web condition: %v", err)
	}
	for _, invalid := range []WebCondition{
		{URL: "file:///etc/passwd", Text: "ready", Predicate: WebContains},
		{URL: "http://example.test/status", Text: "ready", Predicate: WebContains},
		{URL: "https://user:secret@example.test", Text: "ready", Predicate: WebContains},
		{URL: "https://example.test/#fragment", Text: "ready", Predicate: WebContains},
		{URL: "https://example.test/status?access_token=secret", Text: "ready", Predicate: WebContains},
		{URL: "https://example.test", Predicate: WebContains},
		{URL: "https://example.test", Text: "ready", Predicate: "not_equal"},
	} {
		if err := invalid.Validate(); err == nil {
			t.Fatalf("invalid web condition %#v was accepted", invalid)
		}
	}
}

func TestTaskConditionUsesKnownTaskAndAgentStates(t *testing.T) {
	validTask := TaskCondition{TaskID: "q1234567", TaskRevision: 2, Subject: TaskSubjectTask, ExpectedTaskState: task.StatusFailed}
	if err := validTask.Validate(); err != nil {
		t.Fatalf("valid Task condition: %v", err)
	}
	validAgent := TaskCondition{TaskID: "q1234567", TaskRevision: 2, Subject: TaskSubjectAgent,
		AgentSessionID: "agent_session_1", ExpectedAgentState: task.StepSucceeded}
	if err := validAgent.Validate(); err != nil {
		t.Fatalf("valid Agent condition: %v", err)
	}
	for _, invalid := range []TaskCondition{
		{TaskID: "q1234567", TaskRevision: -1, Subject: TaskSubjectTask, ExpectedTaskState: task.StatusCompleted},
		{TaskID: "q1234567", Subject: TaskSubjectTask, ExpectedTaskState: task.Status("idle")},
		{TaskID: "q1234567", Subject: TaskSubjectTask, ExpectedTaskState: task.StatusCompleted, ExpectedAgentState: task.StepSucceeded},
		{TaskID: "q1234567", Subject: TaskSubjectAgent, AgentSessionID: "agent_1", ExpectedAgentState: task.StepUnknown},
		{TaskID: "q1234567", Subject: TaskSubjectAgent, ExpectedAgentState: task.StepSucceeded},
	} {
		if err := invalid.Validate(); err == nil {
			t.Fatalf("invalid Task condition %#v was accepted", invalid)
		}
	}
}

func TestPolicyAndActionAreSingleAndWellFormed(t *testing.T) {
	expires := time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC)
	if err := (Policy{Mode: ModeOnce, ExpiresAt: expires}).Validate(); err != nil {
		t.Fatalf("one-time policy: %v", err)
	}
	if err := (Policy{Mode: ModeRepeat, CheckInterval: time.Minute, ExpiresAt: expires}).Validate(); err != nil {
		t.Fatalf("repeating policy: %v", err)
	}
	for _, invalid := range []Policy{
		{Mode: ModeOnce, CheckInterval: time.Minute, ExpiresAt: expires},
		{Mode: ModeRepeat, ExpiresAt: expires},
		{Mode: ModeRepeat, CheckInterval: -time.Second, ExpiresAt: expires},
		{Mode: ModeOnce},
	} {
		if err := invalid.Validate(); err == nil {
			t.Fatalf("invalid policy %#v was accepted", invalid)
		}
	}
	for _, valid := range []Action{
		{Kind: ActionNotify, ConversationID: "c1234567"},
		{Kind: ActionResume, TaskID: "q1234567", TaskRevision: 0, WaitSequence: 1, EventType: "resource_changed"},
		{Kind: ActionCreateTask, ConversationID: "c1234567", Objective: "check the build"},
	} {
		if err := valid.Validate(); err != nil {
			t.Fatalf("valid action %#v: %v", valid, err)
		}
	}
	for _, invalid := range []Action{
		{Kind: ActionNotify, ConversationID: "c1234567", TaskID: "q1234567"},
		{Kind: ActionResume, TaskID: "q1234567", WaitSequence: 1, EventType: "resource_changed", Objective: "also start a task"},
		{Kind: ActionCreateTask, ConversationID: "c1234567"},
		{Kind: "notify_and_create", ConversationID: "c1234567"},
	} {
		if err := invalid.Validate(); err == nil {
			t.Fatalf("invalid action %#v was accepted", invalid)
		}
	}
}

func TestUncheckableProbeIsNotSatisfied(t *testing.T) {
	if !OutcomeSatisfied.Valid() || !OutcomeUncheckable.Valid() || OutcomeSatisfied == OutcomeUncheckable {
		t.Fatal("satisfied and uncheckable outcomes must be distinct valid states")
	}
	if ProbeOutcome("permission_denied").Valid() {
		t.Fatal("probe error detail must not be mistaken for an outcome")
	}
}

func TestMonitorStatusesAreClosed(t *testing.T) {
	for _, status := range []Status{StatusEnabled, StatusPaused, StatusSatisfied, StatusExpired, StatusStopped} {
		if !status.Valid() {
			t.Fatalf("known monitor status %q is invalid", status)
		}
	}
	if Status("running").Valid() {
		t.Fatal("unknown monitor status passed validation")
	}
}

func TestMonitorBindsNotificationAndRepeatTerminalState(t *testing.T) {
	monitor := Monitor{OwnerID: "u1234567", ConversationID: "c1234567", Status: StatusEnabled,
		Condition: Condition{Kind: ConditionTask, Task: &TaskCondition{TaskID: "q1234567", TaskRevision: 1,
			Subject: TaskSubjectTask, ExpectedTaskState: task.StatusCompleted}},
		Policy: Policy{Mode: ModeOnce, ExpiresAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
		Action: Action{Kind: ActionNotify, ConversationID: "c1234567"}, Version: 1, AuthorizationVersion: 2}
	if err := monitor.Validate(); err != nil {
		t.Fatalf("valid monitor: %v", err)
	}
	monitor.Action.ConversationID = "c7654321"
	if err := monitor.Validate(); err == nil {
		t.Fatal("monitor notification to an unrelated conversation was accepted")
	}
	monitor.Action.ConversationID = monitor.ConversationID
	monitor.Policy.Mode = ModeRepeat
	monitor.Policy.CheckInterval = time.Minute
	monitor.Status = StatusSatisfied
	if err := monitor.Validate(); err == nil {
		t.Fatal("repeating monitor cannot become terminally satisfied")
	}
}
