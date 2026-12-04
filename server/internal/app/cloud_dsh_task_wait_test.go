package app

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain/task"
)

func TestCloudDSHTaskWaitDefinitionIsExplicitlyWaitCapable(t *testing.T) {
	definition := CloudDSHTaskWaitDefinition()
	if definition.Name != CloudDSHTaskWaitToolName || !definition.WaitCapable || len(definition.Parameters) == 0 {
		t.Fatalf("unexpected wait tool definition: %+v", definition)
	}
	var schema map[string]any
	if err := json.Unmarshal(definition.Parameters, &schema); err != nil || schema["type"] != "object" || schema["additionalProperties"] != false {
		t.Fatalf("wait tool has invalid strict schema: %s (%v)", definition.Parameters, err)
	}
}

func TestParseCloudDSHTaskWaitArgumentsBoundsAndAllowlistedEvents(t *testing.T) {
	valid := `{"blocked_requirement_ids":["req_123456"],"resource_ids":["workspace:docs"],"wake_event_types":["resource_changed","workspace_changed"],"recheck_after_seconds":300,"expires_after_seconds":3600,"expiry_action":"resume"}`
	parsed, err := parseCloudDSHTaskWaitArguments(valid)
	if err != nil || parsed.ExpiresAfterSeconds != 3600 || parsed.RecheckAfterSeconds == nil || *parsed.RecheckAfterSeconds != 300 {
		t.Fatalf("valid wait arguments failed: %+v, %v", parsed, err)
	}
	for _, invalid := range []string{
		`{"blocked_requirement_ids":["req_123456"],"wake_event_types":["arbitrary_event"],"expires_after_seconds":3600,"expiry_action":"resume"}`,
		`{"blocked_requirement_ids":["req_123456"],"wake_event_types":["resource_changed"],"expires_after_seconds":0,"expiry_action":"resume"}`,
		`{"blocked_requirement_ids":["req_123456"],"wake_event_types":["resource_changed"],"expires_after_seconds":3600,"expiry_action":"ignore"}`,
		`{"blocked_requirement_ids":["req_123456"],"wake_event_types":["resource_changed"],"expires_after_seconds":3600,"expiry_action":"resume","unknown":true}`,
	} {
		if _, err := parseCloudDSHTaskWaitArguments(invalid); err == nil {
			t.Fatalf("invalid wait arguments were accepted: %s", invalid)
		}
	}
}

func TestCloudDSHTaskWaitNeedsBlockedCurrentRequirementsAndNoIndependentPlanWork(t *testing.T) {
	plan := harnessBindingPlan(t)
	known := string(plan.RequirementManifest.Obligations[0].ID)
	if CloudDSHTaskWaitPlanBlocksRequirements(&plan, []string{known}) {
		t.Fatal("outstanding plan work was treated as externally blocked")
	}
	plan.Steps[0].Status, plan.Steps[1].Status = task.PlanStepCompleted, task.PlanStepBlocked
	if !CloudDSHTaskWaitPlanBlocksRequirements(&plan, []string{known}) {
		t.Fatal("a blocked current requirement must be eligible without a user declaration")
	}
	if CloudDSHTaskWaitPlanBlocksRequirements(&plan, []string{"req_unknown"}) {
		t.Fatal("unknown requirement was accepted")
	}
	plan.Steps[1].Status = task.PlanStepCompleted
	if CloudDSHTaskWaitPlanBlocksRequirements(&plan, []string{known}) {
		t.Fatal("completed check was treated as an external dependency")
	}
}

func TestCloudDSHTaskWaitRefusesWhileIndependentChildWorkRemains(t *testing.T) {
	children := []ChildJob{{Status: task.StepRunning}}
	if !cloudDSHTaskWaitHasIndependentChildWork(children) {
		t.Fatal("running child Agent was ignored before releasing the Task lease")
	}
	children[0].Status = task.StepSucceeded
	if cloudDSHTaskWaitHasIndependentChildWork(children) {
		t.Fatal("settled child Agent was treated as remaining independent work")
	}
}

func TestCloudDSHTaskWaitOutputUsesPersistedWakeTime(t *testing.T) {
	ready := time.Now().Add(-2 * time.Hour)
	wait := task.TaskWait{TaskWaitRegistration: task.TaskWaitRegistration{ExpiresAt: ready.Add(time.Hour)}, ReadyAt: &ready}
	if output := cloudDSHTaskWaitOutput(wait, nil); !strings.Contains(output, "scheduled recheck") {
		t.Fatalf("replaying a timely wake after expiry changed its meaning: %s", output)
	}
	ready = wait.ExpiresAt
	if output := cloudDSHTaskWaitOutput(wait, nil); !strings.Contains(output, "wait expired") {
		t.Fatalf("expected an expiry wake, got: %s", output)
	}
}
