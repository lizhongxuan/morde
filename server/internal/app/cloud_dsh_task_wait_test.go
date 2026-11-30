package app

import (
	"encoding/json"
	"testing"

	"morde/server/internal/domain/task"
)

func TestCloudDSHTaskWaitDefinitionIsExplicitlyWaitCapable(t *testing.T) {
	definition := cloudDSHTaskWaitDefinition()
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

func TestCloudDSHTaskWaitRequiresCurrentCompleteConfirmation(t *testing.T) {
	plan := harnessBindingPlan(t)
	revision := int64(0)
	planEvent := int64(41)
	details := TaskDetails{
		Task: task.Task{ID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567", Authorization: task.Authorization{Version: 5},
			CurrentRevision: &revision, DesiredRevision: &revision},
		Plan: &plan, PlanEventSequence: &planEvent,
		RequirementManifestConfirmation: &TaskRequirementManifestConfirmation{
			TaskID: "q1234567", TaskRevision: revision, PlanRevision: plan.Revision, PlanEventSequence: planEvent,
			ManifestDigest: plan.RequirementManifest.Digest, ConfirmedByUserID: "u1234567",
			TaskAuthorizationVersion: 5, RequirementsCompleteAttested: true,
		},
	}
	if !cloudDSHTaskWaitPlanConfirmed(details) {
		t.Fatal("matching complete requirement confirmation was rejected")
	}
	details.RequirementManifestConfirmation.RequirementsCompleteAttested = false
	if cloudDSHTaskWaitPlanConfirmed(details) {
		t.Fatal("incomplete requirements were accepted for an external wait")
	}
	details.RequirementManifestConfirmation.RequirementsCompleteAttested = true
	details.RequirementManifestConfirmation.TaskAuthorizationVersion++
	if cloudDSHTaskWaitPlanConfirmed(details) {
		t.Fatal("confirmation from another authorization version was accepted")
	}
	details.RequirementManifestConfirmation.TaskAuthorizationVersion--
	newRevision := int64(1)
	details.Task.DesiredRevision = &newRevision
	if cloudDSHTaskWaitPlanConfirmed(details) {
		t.Fatal("confirmation for a superseded Task revision was accepted")
	}
}

func TestCloudDSHTaskWaitRequirementsMustBelongToCurrentPlan(t *testing.T) {
	plan := harnessBindingPlan(t)
	known := string(plan.RequirementManifest.Obligations[0].ID)
	if !cloudDSHTaskWaitRequirementsExist(&plan, []string{known}) {
		t.Fatal("current requirement was rejected")
	}
	if cloudDSHTaskWaitRequirementsExist(&plan, []string{"req_unknown"}) {
		t.Fatal("unknown requirement was accepted")
	}
}

func TestCloudDSHTaskWaitRefusesWhileIndependentPlanOrChildWorkRemains(t *testing.T) {
	plan := harnessBindingPlan(t)
	details := TaskDetails{Plan: &plan}
	if !cloudDSHTaskWaitHasIndependentWork(details) {
		t.Fatal("pending plan steps were treated as externally blocked")
	}
	for index := range plan.Steps {
		plan.Steps[index].Status = task.PlanStepBlocked
	}
	details.Plan = &plan
	if cloudDSHTaskWaitHasIndependentWork(details) {
		t.Fatal("fully blocked plan steps were treated as independent work")
	}
	details.ChildJobs = []ChildJob{{Status: task.StepRunning}}
	if !cloudDSHTaskWaitHasIndependentWork(details) {
		t.Fatal("running child Agent was ignored before releasing the Task lease")
	}
	details.ChildJobs[0].Status = task.StepSucceeded
	if cloudDSHTaskWaitHasIndependentWork(details) {
		t.Fatal("settled child Agent was treated as remaining independent work")
	}
}
