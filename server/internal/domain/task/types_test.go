package task

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestBudgetValidate(t *testing.T) {
	if err := (Budget{ActiveSeconds: 1800, ToolCalls: 100, ModelTokens: DefaultModelTokens}).Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (Budget{ActiveSeconds: MaxCumulativeActiveSeconds, ToolCalls: MaxCumulativeToolCalls, ModelTokens: MaxModelTokens}).Validate(); err != nil {
		t.Fatalf("valid renewed Task allocation rejected: %v", err)
	}
	for _, modelTokens := range []int64{50001, MaxModelTokens} {
		if err := (Budget{ActiveSeconds: 1800, ToolCalls: 100, ModelTokens: modelTokens}).Validate(); err != nil {
			t.Errorf("valid Task model token budget %d rejected: %v", modelTokens, err)
		}
	}
	for _, budget := range []Budget{
		{ActiveSeconds: MaxCumulativeActiveSeconds + 1, ToolCalls: 100, ModelTokens: DefaultModelTokens},
		{ActiveSeconds: 1, ToolCalls: MaxCumulativeToolCalls + 1, ModelTokens: DefaultModelTokens},
		{ActiveSeconds: 1, ToolCalls: 1, ModelTokens: MaxModelTokens + 1},
		{ActiveSeconds: 0, ToolCalls: 1, ModelTokens: 1},
	} {
		if err := budget.Validate(); err == nil {
			t.Errorf("budget %#v accepted", budget)
		}
	}
}

func TestInitialTaskBudgetRetainsLegacyCaps(t *testing.T) {
	for _, budget := range []Budget{
		{ActiveSeconds: 1800, ToolCalls: 100, ModelTokens: DefaultModelTokens},
		{ActiveSeconds: 1, ToolCalls: 1, ModelTokens: MaxModelTokens},
	} {
		if err := budget.ValidateInitial(); err != nil {
			t.Errorf("valid initial Task budget rejected: %v", err)
		}
	}
	for _, budget := range []Budget{
		{ActiveSeconds: 1801, ToolCalls: 100, ModelTokens: DefaultModelTokens},
		{ActiveSeconds: 1, ToolCalls: 101, ModelTokens: DefaultModelTokens},
	} {
		if err := budget.ValidateInitial(); err == nil {
			t.Errorf("legacy initial Task budget %#v accepted above its cap", budget)
		}
	}
}

func TestScheduleBudgetRemainsLimitedTo50000(t *testing.T) {
	for _, modelTokens := range []int64{1, 50000} {
		if err := (Budget{ActiveSeconds: 1, ToolCalls: 1, ModelTokens: modelTokens}).ValidateSchedule(); err != nil {
			t.Errorf("valid Schedule model token budget %d rejected: %v", modelTokens, err)
		}
	}
	if err := (Budget{ActiveSeconds: 1, ToolCalls: 1, ModelTokens: 50001}).ValidateSchedule(); err == nil {
		t.Fatal("Schedule model token budget above 50,000 was accepted")
	}
}

func TestTaskTransitions(t *testing.T) {
	for _, tc := range []struct {
		from, to Status
		want     bool
	}{
		{StatusQueued, StatusRunning, true},
		{StatusRunning, StatusPausing, true},
		{StatusPausing, StatusPaused, true},
		{StatusCancelling, StatusCancelled, true},
		{StatusCompleted, StatusRunning, false},
	} {
		if got := CanTransition(tc.from, tc.to); got != tc.want {
			t.Errorf("CanTransition(%q, %q) = %t, want %t", tc.from, tc.to, got, tc.want)
		}
	}
}

func TestTaskTransitionsWithReasonReleasesHarnessWaits(t *testing.T) {
	for _, tc := range []struct {
		from, to Status
		reason   string
		want     bool
	}{
		{StatusRunning, StatusQueued, "harness_wait", true},
		{StatusRunning, StatusQueued, "approval_required", false},
		{StatusRunning, StatusQueued, "model_budget_capacity", false},
		{StatusRunning, StatusQueued, "", false},
		{StatusWaitingUser, StatusQueued, "harness_wait", false},
		{StatusQueued, StatusRunning, "harness_wait", true},
	} {
		if got := CanTransitionWithReason(tc.from, tc.to, tc.reason); got != tc.want {
			t.Errorf("CanTransitionWithReason(%q, %q, %q) = %t, want %t", tc.from, tc.to, tc.reason, got, tc.want)
		}
	}
}

func TestTaskTransitionsWithReasonOnlyRequeuesOrPausesCapacityWaits(t *testing.T) {
	for _, tc := range []struct {
		from, to Status
		reason   string
		want     bool
	}{
		{StatusWaitingUser, StatusQueued, "model_budget_capacity", true},
		{StatusWaitingUser, StatusPaused, "model_budget_capacity", true},
		{StatusWaitingUser, StatusQueued, "approval_required", false},
		{StatusWaitingUser, StatusPaused, "clarification_required", false},
		{StatusWaitingUser, StatusQueued, "", false},
		{StatusRunning, StatusQueued, WaitingReasonExternalConditions, true},
		{StatusRunning, StatusQueued, "", false},
		{StatusWaitingUser, StatusQueued, WaitingReasonExternalConditions, false},
	} {
		if got := CanTransitionWithReason(tc.from, tc.to, tc.reason); got != tc.want {
			t.Errorf("CanTransitionWithReason(%q, %q, %q) = %t, want %t", tc.from, tc.to, tc.reason, got, tc.want)
		}
	}
}

func TestTaskTransitionsWithReasonRequireWorkflowSpecificEdges(t *testing.T) {
	for _, tc := range []struct {
		from, to Status
		reason   string
		want     bool
	}{
		{StatusWaitingUser, StatusQueued, "model_budget_capacity", true},
		{StatusWaitingUser, StatusPaused, "model_budget_capacity", true},
		{StatusWaitingUser, StatusQueued, "approval_required", false},
		{StatusWaitingUser, StatusPaused, "clarification_required", false},
		{StatusWaitingUser, StatusQueued, "", false},
		{StatusRunning, StatusQueued, WaitingReasonExternalConditions, true},
		{StatusRunning, StatusQueued, "", false},
		{StatusWaitingUser, StatusQueued, WaitingReasonExternalConditions, false},
	} {
		if got := CanTransitionWithReason(tc.from, tc.to, tc.reason); got != tc.want {
			t.Errorf("CanTransitionWithReason(%q, %q, %q) = %t, want %t", tc.from, tc.to, tc.reason, got, tc.want)
		}
	}
}

func TestTaskWaitRegistrationNormalizeCanonicalizesAndCopiesInputs(t *testing.T) {
	checkpoint := bytes.Repeat([]byte{7}, 32)
	recheckAt := time.Date(2026, 11, 30, 8, 0, 0, 0, time.FixedZone("UTC+8", 8*60*60))
	registration := TaskWaitRegistration{
		TaskID: "q1234567", OwnerID: "u1234567", TaskRevision: 3, CallID: "wake_01", OperationKey: "o1234567",
		LeaseOwner: "worker-1", LeaseVersion: 8, AuthorizationVersion: 2, AgentInstanceID: "agent_2",
		AgentGeneration: 4, AgentSessionID: "session_4", CheckpointThroughSequence: 21,
		CheckpointDigest: checkpoint, BlockedRequirementIDs: []string{"req_b", "req_a"},
		ResourceIDs: []string{"repo/example", "project/ui"}, WakeEventTypes: []string{"workspace_changed", "approval_resolved"},
		RecheckAt: &recheckAt, ExpiresAt: recheckAt.Add(2 * time.Hour), ExpiryAction: WaitExpiryPause,
	}
	normalized, err := registration.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if normalized.BlockedRequirementIDs[0] != "req_a" || normalized.ResourceIDs[0] != "project/ui" ||
		normalized.WakeEventTypes[0] != "approval_resolved" || normalized.RecheckAt.Location() != time.UTC {
		t.Fatalf("registration was not canonicalized: %#v", normalized)
	}
	maximumCallID := registration
	maximumCallID.CallID = strings.Repeat("A", 256)
	if _, err := maximumCallID.Normalize(); err != nil {
		t.Fatalf("256-character ASCII CallID rejected: %v", err)
	}
	checkpoint[0] = 1
	if normalized.CheckpointDigest[0] != 7 {
		t.Fatal("normalized registration retained caller-owned checkpoint bytes")
	}
	if registration.BlockedRequirementIDs[0] != "req_b" || registration.WakeEventTypes[0] != "workspace_changed" {
		t.Fatal("normalization mutated caller-owned slices")
	}
}

func TestTaskWaitRegistrationNormalizeRejectsUnsafeOrAmbiguousInputs(t *testing.T) {
	base := TaskWaitRegistration{
		TaskID: "q1234567", OwnerID: "u1234567", TaskRevision: 1, CallID: "wake_01", OperationKey: "o1234567",
		LeaseOwner: "worker-1", LeaseVersion: 1, AuthorizationVersion: 1, AgentInstanceID: "agent_1",
		AgentGeneration: 1, AgentSessionID: "session_1", CheckpointThroughSequence: 1,
		CheckpointDigest: bytes.Repeat([]byte{1}, 32), BlockedRequirementIDs: []string{"req_a"},
		ResourceIDs: []string{"repo/example"}, WakeEventTypes: []string{"source_ready"},
		ExpiresAt: time.Now().Add(time.Hour), ExpiryAction: WaitExpiryResume,
	}
	for name, mutate := range map[string]func(*TaskWaitRegistration){
		"missing call ID":        func(value *TaskWaitRegistration) { value.CallID = "" },
		"invalid call ID":        func(value *TaskWaitRegistration) { value.CallID = "wake/01" },
		"unicode call ID":        func(value *TaskWaitRegistration) { value.CallID = "wake_é" },
		"overlong call ID":       func(value *TaskWaitRegistration) { value.CallID = strings.Repeat("a", 257) },
		"missing wake events":    func(value *TaskWaitRegistration) { value.WakeEventTypes = nil },
		"duplicate requirements": func(value *TaskWaitRegistration) { value.BlockedRequirementIDs = []string{"req_a", "req_a"} },
		"unsafe resource":        func(value *TaskWaitRegistration) { value.ResourceIDs = []string{"../outside"} },
		"unknown expiry action":  func(value *TaskWaitRegistration) { value.ExpiryAction = "ignore" },
		"recheck after expiry": func(value *TaskWaitRegistration) {
			later := value.ExpiresAt.Add(time.Second)
			value.RecheckAt = &later
		},
		"bad checkpoint": func(value *TaskWaitRegistration) { value.CheckpointDigest = []byte{1} },
	} {
		t.Run(name, func(t *testing.T) {
			value := base
			value.CheckpointDigest = append([]byte(nil), base.CheckpointDigest...)
			value.WakeEventTypes = append([]string(nil), base.WakeEventTypes...)
			value.BlockedRequirementIDs = append([]string(nil), base.BlockedRequirementIDs...)
			value.ResourceIDs = append([]string(nil), base.ResourceIDs...)
			mutate(&value)
			if _, err := value.Normalize(); err == nil {
				t.Fatal("invalid wait registration was accepted")
			}
		})
	}
}

func TestTaskWaitConsumptionValidatesStableIdentityAndFence(t *testing.T) {
	valid := TaskWaitConsumption{
		TaskID: "q1234567", OwnerID: "u1234567", TaskRevision: 2, CallID: "wait_01",
		LeaseOwner: "worker-1", LeaseVersion: 4, AuthorizationVersion: 3,
		RootSessionID: "session_1", CheckpointThroughSequence: 12, CheckpointDigest: bytes.Repeat([]byte{9}, 32),
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid consumption rejected: %v", err)
	}
	for name, mutate := range map[string]func(*TaskWaitConsumption){
		"empty call ID":             func(value *TaskWaitConsumption) { value.CallID = "" },
		"invalid call ID":           func(value *TaskWaitConsumption) { value.CallID = "call/1" },
		"invalid root session":      func(value *TaskWaitConsumption) { value.RootSessionID = "session/1" },
		"missing checkpoint digest": func(value *TaskWaitConsumption) { value.CheckpointDigest = nil },
		"invalid lease version":     func(value *TaskWaitConsumption) { value.LeaseVersion = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			value := valid
			value.CheckpointDigest = append([]byte(nil), valid.CheckpointDigest...)
			mutate(&value)
			if err := value.Validate(); err == nil {
				t.Fatal("invalid consumption was accepted")
			}
		})
	}
}

func TestTaskWaitEventValidate(t *testing.T) {
	valid := TaskWaitEvent{TaskID: "q1234567", OwnerID: "u1234567", TaskRevision: 0, TaskAuthorizationVersion: 1,
		WaitSequence: 2, EventID: "o1234567", EventType: "resource_ready", SourceKind: TaskWaitEventSourceWebhook,
		SourceID: "e1234567", SourceAuthorizationVersion: 1}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*TaskWaitEvent){
		"owner":               func(value *TaskWaitEvent) { value.OwnerID = "" },
		"task auth version":   func(value *TaskWaitEvent) { value.TaskAuthorizationVersion = 0 },
		"source kind":         func(value *TaskWaitEvent) { value.SourceKind = "untrusted" },
		"source id":           func(value *TaskWaitEvent) { value.SourceID = "../other" },
		"source auth version": func(value *TaskWaitEvent) { value.SourceAuthorizationVersion = 0 },
		"event type":          func(value *TaskWaitEvent) { value.EventType = "ResourceReady" },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := valid
			mutate(&invalid)
			if err := invalid.Validate(); err == nil {
				t.Fatal("invalid Task wait event was accepted")
			}
		})
	}
}

func TestStepCountsExcludeBudgetSteps(t *testing.T) {
	total, completed := StepCounts([]Step{
		{Kind: "plan", Status: StepSucceeded},
		{Kind: "budget", Status: StepSucceeded},
		{Kind: "model", Status: StepRunning},
		{Kind: "tool", Status: StepFailed},
	})
	if total != 3 || completed != 1 {
		t.Fatalf("StepCounts = (%d, %d), want (3, 1)", total, completed)
	}
}

func TestUnknownOperationMustBeReconciled(t *testing.T) {
	if !CanTransitionOperation(OperationDispatched, OperationUnknown) ||
		!CanTransitionOperation(OperationUnknown, OperationSucceeded) ||
		CanTransitionOperation(OperationUnknown, OperationDispatched) {
		t.Fatal("unknown external operation may be replayed without reconciliation")
	}
}

func TestStructuredClarificationValidatesStableQuestionAndAnswerIDs(t *testing.T) {
	questions := []ClarificationQuestion{
		{ID: "environment", Prompt: "Where should this run?", Type: ClarificationSingleChoice, Required: true,
			Options: []ClarificationQuestionOption{{ID: "staging", Label: "Staging"}, {ID: "production", Label: "Production"}}},
		{ID: "channels", Prompt: "Which channels?", Type: ClarificationMultiChoice,
			Options: []ClarificationQuestionOption{{ID: "web", Label: "Web"}, {ID: "mobile", Label: "Mobile"}}},
		{ID: "notes", Prompt: "Additional notes", Type: ClarificationFreeText, AllowSkip: true, Options: []ClarificationQuestionOption{}},
	}
	if err := ValidateClarificationQuestions(questions); err != nil {
		t.Fatalf("valid question group rejected: %v", err)
	}
	answers := []ClarificationAnswer{
		{QuestionID: "environment", OptionIDs: []string{"staging"}},
		{QuestionID: "channels", OptionIDs: []string{"web", "mobile"}},
		{QuestionID: "notes", Skipped: true, OptionIDs: []string{}},
	}
	if err := ValidateClarificationAnswers(questions, answers); err != nil {
		t.Fatalf("valid answer group rejected: %v", err)
	}
	invalidAnswers := []ClarificationAnswer{answers[0], answers[1]}
	if err := ValidateClarificationAnswers(questions, invalidAnswers); err == nil {
		t.Fatal("missing explicit answer or skip was accepted")
	}
	unknownOption := []ClarificationAnswer{
		{QuestionID: "environment", OptionIDs: []string{"live"}}, answers[1], answers[2],
	}
	if err := ValidateClarificationAnswers(questions, unknownOption); err == nil {
		t.Fatal("unknown choice was accepted")
	}
	requiredSkip := []ClarificationAnswer{
		{QuestionID: "environment", Skipped: true, OptionIDs: []string{}}, answers[1], answers[2],
	}
	if err := ValidateClarificationAnswers(questions, requiredSkip); err == nil {
		t.Fatal("required clarification question was skipped")
	}
	implicitSkip := []ClarificationAnswer{answers[0], answers[1], {QuestionID: "notes"}}
	if err := ValidateClarificationAnswers(questions, implicitSkip); err == nil {
		t.Fatal("empty non-skip answer was accepted")
	}
}

func TestStructuredClarificationRejectsAmbiguousQuestionGroups(t *testing.T) {
	for _, questions := range [][]ClarificationQuestion{
		{},
		{{ID: "environment", Prompt: "Where?", Type: ClarificationSingleChoice,
			Options: []ClarificationQuestionOption{{ID: "same", Label: "A"}, {ID: "same", Label: "B"}}}},
		{{ID: "bad id", Prompt: "Where?", Type: ClarificationFreeText}},
		{{ID: "required", Prompt: "Required", Type: ClarificationFreeText, Required: true, AllowSkip: true}},
		{{ID: "notes", Prompt: "Notes", Type: ClarificationFreeText,
			Options: []ClarificationQuestionOption{{ID: "unused", Label: "Unused"}}}},
	} {
		if err := ValidateClarificationQuestions(questions); err == nil {
			t.Errorf("invalid question group accepted: %#v", questions)
		}
	}
}
