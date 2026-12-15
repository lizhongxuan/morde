package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

func TestBuildCloudDSHHarnessBindingProjectsExactCurrentCapabilities(t *testing.T) {
	current := task.Task{ID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567", ConversationID: "c1234567",
		CurrentRevision: harnessBindingInt64(3), DesiredRevision: harnessBindingInt64(3), Objective: "Fix the filtered empty state",
		HostID: "h1234567", WorkspaceID: "w1234567", InputRevision: harnessBindingInt64(8), WorkspaceCheckpointRevision: harnessBindingInt64(8),
		Authorization: task.Authorization{Kind: string(identity.KindSession), Version: 5,
			Scopes: []string{string(identity.ScopeTaskSubmit), string(identity.ScopeTaskRead)}}}
	current.ConversationContext = &task.ConversationContext{OriginMessageID: "m1234567"}
	definition := AgentToolDefinition{ModelTool: ModelTool{Name: "morde_task_plan_update", Description: "Update the advisory plan.",
		Parameters: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)}, RequiredScope: identity.ScopeTaskRead}
	binding, err := BuildCloudDSHHarnessBinding(current, []AgentToolDefinition{definition})
	if err != nil {
		t.Fatalf("BuildCloudDSHHarnessBinding: %v", err)
	}
	objectiveDigest := sha256.Sum256([]byte(current.Objective))
	if binding.Version != CloudDSHHarnessBindingVersion || binding.TaskRevision != 3 || binding.OriginMessageID != "m1234567" ||
		binding.ObjectiveSHA256 != hex.EncodeToString(objectiveDigest[:]) || binding.AuthorizationVersion != 5 ||
		binding.HostID != current.HostID || binding.WorkspaceID != current.WorkspaceID || binding.WorkspaceRevision == nil || *binding.WorkspaceRevision != 8 ||
		binding.WorkspaceCheckpointRevision == nil || *binding.WorkspaceCheckpointRevision != 8 || binding.RequirementManifestState != "unavailable" ||
		len(binding.Capabilities) != 1 || binding.Capabilities[0].Name != definition.Name ||
		binding.Capabilities[0].RequiredScope != string(identity.ScopeTaskRead) || len(binding.AuthorizationScopes) != 2 {
		t.Fatalf("binding did not preserve the current execution boundary: %+v", binding)
	}
	changed := definition
	changed.Parameters = json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"additionalProperties":false}`)
	changedBinding, err := BuildCloudDSHHarnessBinding(current, []AgentToolDefinition{changed})
	if err != nil || changedBinding.CapabilityCatalogSHA256 == binding.CapabilityCatalogSHA256 {
		t.Fatalf("capability schema change was not reflected in the catalog digest: old=%q new=%q err=%v",
			binding.CapabilityCatalogSHA256, changedBinding.CapabilityCatalogSHA256, err)
	}
}

func TestResolveHarnessBindingIncludesOnlyCurrentPlanAndConfirmation(t *testing.T) {
	store, broker, current := newBriefPlanBroker(t)
	current.ConversationID = "c1234567"
	current.Objective = "Create a verified change"
	store.details.Task.ConversationID = current.ConversationID
	store.details.Task.Objective = current.Objective
	plan := harnessBindingPlan(t)
	store.details.Plan = &plan
	definitions := []AgentToolDefinition{cloudDSHTaskPlanDefinition()}
	binding, err := broker.ResolveHarnessBinding(t.Context(), current, definitions)
	if err != nil || binding.RequirementManifestState != "candidate" || binding.PlanRevision != plan.Revision ||
		binding.RequirementManifestDigest != plan.RequirementManifest.Digest || len(binding.EvidenceRequirements) != 1 ||
		binding.EvidenceRequirements[0].Statement != "The required regression test passes." {
		t.Fatalf("candidate binding = %+v, err=%v", binding, err)
	}
	store.details.RequirementManifestConfirmation = &TaskRequirementManifestConfirmation{
		TaskID: current.ID, TaskRevision: 0, PlanRevision: plan.Revision, ManifestDigest: plan.RequirementManifest.Digest,
		TaskAuthorizationVersion: current.Authorization.Version, RequirementsCompleteAttested: true,
	}
	binding, err = broker.ResolveHarnessBinding(t.Context(), current, definitions)
	if err != nil || binding.RequirementManifestState != "confirmed" {
		t.Fatalf("confirmed binding = %+v, err=%v", binding, err)
	}
	stale := plan
	stale.TaskRevision = 1
	store.details.Plan = &stale
	binding, err = broker.ResolveHarnessBinding(t.Context(), current, definitions)
	if err != nil || binding.RequirementManifestState != "unavailable" || len(binding.EvidenceRequirements) != 0 {
		t.Fatalf("stale plan leaked into current revision binding = %+v, err=%v", binding, err)
	}
}

func TestResolveHarnessBindingEncodesEmptyManifestAsArray(t *testing.T) {
	store, broker, current := newBriefPlanBroker(t)
	current.ConversationID, current.Objective = "c1234567", "Continue a task without explicit checks"
	store.details.Task.ConversationID, store.details.Task.Objective = current.ConversationID, current.Objective
	plan := task.Plan{TaskRevision: 0, Revision: 1, Goal: "Continue the task", Scope: "Authorized scope",
		VerificationMethod: "Review the result", CostEstimateState: "unknown",
		Steps: []task.PlanStep{{ID: "work", Title: "Complete the work", Status: task.PlanStepPending}}}
	plan.RequirementManifest = &task.PlanVerificationRequirementManifest{Version: 1, Obligations: []task.PlanVerificationObligation{}}
	digest, err := plan.RequirementManifestDigest()
	if err != nil {
		t.Fatal(err)
	}
	plan.RequirementManifest.Digest = digest
	if err := plan.Validate(); err != nil {
		t.Fatal(err)
	}
	store.details.Plan = &plan
	binding, err := broker.ResolveHarnessBinding(t.Context(), current, []AgentToolDefinition{cloudDSHTaskPlanDefinition()})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(binding)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(encoded, &result) != nil || string(result["evidence_requirements"]) != "[]" {
		t.Fatalf("empty current evidence requirements must be an array: %s", result["evidence_requirements"])
	}
	current.CurrentRevision, current.DesiredRevision = harnessBindingInt64(1), harnessBindingInt64(1)
	store.details.Task = current
	store.details.Plan, store.details.PreviousRevisionPlan = nil, &plan
	binding, err = broker.ResolveHarnessBinding(t.Context(), current, []AgentToolDefinition{cloudDSHTaskPlanDefinition()})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err = json.Marshal(binding.PriorRequirementSet)
	if err != nil {
		t.Fatal(err)
	}
	if json.Unmarshal(encoded, &result) != nil || string(result["requirements"]) != "[]" {
		t.Fatalf("empty prior requirements must be an array: %s", result["requirements"])
	}
}

func TestResolveHarnessBindingProjectsPriorRequirementsAsHistoricalContext(t *testing.T) {
	store, broker, current := newBriefPlanBroker(t)
	current.CurrentRevision = harnessBindingInt64(2)
	current.DesiredRevision = harnessBindingInt64(2)
	current.Objective = "Rebase prior evidence requirements"
	current.ConversationID = "c1234567"
	store.details.Task = current
	prior := harnessBindingPlan(t)
	prior.TaskRevision = 0
	prior.RequirementManifest.Digest = ""
	digest, err := prior.RequirementManifestDigest()
	if err != nil {
		t.Fatal(err)
	}
	prior.RequirementManifest.Digest = digest
	if err := prior.Validate(); err != nil {
		t.Fatalf("prior plan is invalid: %v", err)
	}
	store.details.PreviousRevisionPlan = &prior

	binding, err := broker.ResolveHarnessBinding(t.Context(), current, []AgentToolDefinition{cloudDSHTaskPlanDefinition()})
	if err != nil || binding.Version != 2 || binding.PriorRequirementSet == nil ||
		binding.PriorRequirementSet.TaskRevision != 0 || binding.PriorRequirementSet.PlanRevision != prior.Revision ||
		binding.PriorRequirementSet.State != "candidate" || binding.PriorRequirementSet.ManifestSHA256 != digest ||
		len(binding.PriorRequirementSet.Requirements) != 1 || binding.PriorRequirementSet.Requirements[0].Statement != "The required regression test passes." {
		t.Fatalf("prior requirements were not projected as historical context: %+v err=%v", binding.PriorRequirementSet, err)
	}
}

func TestBuildCloudDSHHarnessBindingFailsClosedOnExpiredOrInvalidCatalog(t *testing.T) {
	expires := time.Now().Add(-time.Minute)
	current := task.Task{ID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567", ConversationID: "c1234567",
		CurrentRevision: harnessBindingInt64(0), DesiredRevision: harnessBindingInt64(0), Objective: "Read the selected source",
		Authorization: task.Authorization{Version: 1, ExpiresAt: &expires}}
	definition := AgentToolDefinition{ModelTool: ModelTool{Name: "morde_read", Description: "Read.",
		Parameters: json.RawMessage(`{"type":"object"}`)}, RequiredScope: identity.ScopeTaskRead}
	if _, err := BuildCloudDSHHarnessBinding(current, []AgentToolDefinition{definition}); err == nil {
		t.Fatal("expired authorization was accepted")
	}
	expires = time.Now().Add(time.Hour)
	definition.RequiredScope = "not-a-scope"
	if _, err := BuildCloudDSHHarnessBinding(current, []AgentToolDefinition{definition}); err == nil {
		t.Fatal("invalid capability scope was accepted")
	}
	definition.RequiredScope = identity.ScopeTaskRead
	if _, err := BuildCloudDSHHarnessBinding(current, []AgentToolDefinition{definition, definition}); err == nil {
		t.Fatal("duplicate capability was accepted")
	}
}

func harnessBindingPlan(t *testing.T) task.Plan {
	t.Helper()
	contentDigest := sha256.Sum256([]byte("the user's explicit regression requirement"))
	obligation := task.PlanVerificationObligation{Statement: "The required regression test passes.",
		Kind: task.PlanVerificationCheckTest, ScopeMode: task.PlanVerificationScopeTargeted,
		CoveragePaths: []string{"server"}, Selectors: []string{"TestRegression"},
		Source: task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage,
			MessageID: "m1234567", ContentSHA256: hex.EncodeToString(contentDigest[:])}}
	id, err := obligation.CanonicalID()
	if err != nil {
		t.Fatalf("canonical requirement id: %v", err)
	}
	obligation.ID = task.PlanVerificationRequirementID(id)
	plan := *briefPlan(1, true)
	plan.Steps[1].VerificationApplicability = task.PlanVerificationApplicabilityCheck
	plan.Steps[1].VerificationCheck = &task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest,
		Basis: task.PlanVerificationCheckRequired, Command: "go test ./server", ScopeMode: task.PlanVerificationScopeTargeted,
		CoveragePaths: []string{"server"}, Selectors: []string{"TestRegression"}, RequirementIDs: []task.PlanVerificationRequirementID{obligation.ID}}
	plan.RequirementManifest = &task.PlanVerificationRequirementManifest{Version: 1, Obligations: []task.PlanVerificationObligation{obligation}}
	digest, err := plan.RequirementManifestDigest()
	if err != nil {
		t.Fatalf("requirement manifest digest: %v", err)
	}
	plan.RequirementManifest.Digest = digest
	if err := plan.Validate(); err != nil {
		t.Fatalf("test plan is invalid: %v", err)
	}
	return plan
}

func harnessBindingInt64(value int64) *int64 { return &value }
