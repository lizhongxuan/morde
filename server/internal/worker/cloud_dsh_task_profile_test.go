package worker

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

func TestCloudDSHTaskLegacyModelOutputTokens(t *testing.T) {
	for _, test := range []struct {
		name           string
		budget         int64
		window, output int
		want           int64
	}{
		{"unknown model keeps conservative cap", 50_000, 0, 0, 8192},
		{"known deepseek window and output", 50_000, 1_048_576, 393_216, 50_000},
		{"large models still bounded", 200_000, 1_048_576, 393_216, 200_000},
		{"small context keeps room for input", 50_000, 4096, 393_216, 4095},
		{"verified provider limit wins", 50_000, 1_048_576, 768, 768},
		{"verified model with unknown context honors its cap", 50_000, 0, 32_768, 32_768},
		{"small task budget remains authoritative", 512, 4096, 768, 512},
	} {
		t.Run(test.name, func(t *testing.T) {
			value := task.Task{Budget: task.Budget{ModelTokens: test.budget}, ConversationContext: &task.ConversationContext{
				AgentToolProfile: task.AgentToolProfileWebResearch}}
			if got := cloudDSHTaskLegacyModelOutputTokens(value, test.window, test.output); got != test.want {
				t.Fatalf("legacy output cap = %d, want %d", got, test.want)
			}
		})
	}
	ordinary := task.Task{Budget: task.Budget{ModelTokens: 50_000}}
	if got := cloudDSHTaskLegacyModelOutputTokens(ordinary, 1_048_576, 393_216); got != 50_000 {
		t.Fatalf("ordinary tasks should use the same capability policy: %d", got)
	}
}

func TestCloudDSHTaskProfileToolDefinitionsFiltersWebResearchTools(t *testing.T) {
	definitions := []app.AgentToolDefinition{
		profileTestTool("file_read"),
		profileTestTool("morde_personal_object_update"),
		profileTestTool(cloudDSHWebResearchSearchToolName),
		profileTestTool("ask_user"),
		profileTestTool(cloudDSHWebResearchReadToolName),
		profileTestTool("ask_user_question"),
		profileTestTool("dsh_delegate"),
	}
	value := task.Task{ConversationContext: &task.ConversationContext{
		AgentToolProfile: task.AgentToolProfileWebResearch,
	}}

	got, allowChildren, err := cloudDSHTaskProfileToolDefinitions(value, definitions)
	if err != nil {
		t.Fatalf("apply web research profile: %v", err)
	}
	if allowChildren {
		t.Fatal("web research profile must disable delegation and background child Agents")
	}
	wantNames := []string{
		cloudDSHWebResearchSearchToolName,
		"ask_user",
		cloudDSHWebResearchReadToolName,
		"ask_user_question",
	}
	if gotNames := profileToolNames(got); !reflect.DeepEqual(gotNames, wantNames) {
		t.Fatalf("filtered tool names = %v, want %v", gotNames, wantNames)
	}
	if !reflect.DeepEqual(got[0], definitions[2]) || !reflect.DeepEqual(got[2], definitions[4]) {
		t.Fatal("profile must retain the exact Broker-authorized search and read definitions")
	}
}

func TestCloudDSHTaskProfileToolDefinitionsAllowsBoundedParallelNewsResearch(t *testing.T) {
	definitions := []app.AgentToolDefinition{
		profileTestTool("file_read"),
		profileTestTool(cloudDSHWebResearchSearchToolName),
		profileTestTool("ask_user_question"),
		profileTestTool(cloudDSHWebResearchReadToolName),
		profileTestTool("dsh_delegate"),
		profileTestTool("dsh_job_list"),
	}
	value := task.Task{ConversationContext: &task.ConversationContext{
		AgentToolProfile: task.AgentToolProfileWebResearchParallel,
	}}

	got, allowChildren, err := cloudDSHTaskProfileToolDefinitions(value, definitions)
	if err != nil {
		t.Fatalf("apply parallel web research profile: %v", err)
	}
	if !allowChildren {
		t.Fatal("parallel web research profile must expose the existing DSH child-agent path")
	}
	wantNames := []string{
		cloudDSHWebResearchSearchToolName,
		"ask_user_question",
		cloudDSHWebResearchReadToolName,
	}
	if gotNames := profileToolNames(got); !reflect.DeepEqual(gotNames, wantNames) {
		t.Fatalf("filtered base tools = %v, want %v", gotNames, wantNames)
	}
}

func TestCloudDSHTaskProfileToolDefinitionsRequiresBothAuthorizedWebTools(t *testing.T) {
	tests := []struct {
		name        string
		definitions []app.AgentToolDefinition
	}{
		{
			name: "missing search",
			definitions: []app.AgentToolDefinition{
				profileTestTool(cloudDSHWebResearchReadToolName),
			},
		},
		{
			name: "missing read",
			definitions: []app.AgentToolDefinition{
				profileTestTool(cloudDSHWebResearchSearchToolName),
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			value := task.Task{ConversationContext: &task.ConversationContext{
				AgentToolProfile: task.AgentToolProfileWebResearch,
			}}
			got, allowChildren, err := cloudDSHTaskProfileToolDefinitions(value, test.definitions)
			if !errors.Is(err, errCloudDSHWebResearchToolUnavailable) {
				t.Fatalf("error = %v, want required web research tool unavailable", err)
			}
			if got != nil || allowChildren {
				t.Fatalf("missing required tool returned definitions=%v allowChildren=%t", profileToolNames(got), allowChildren)
			}
		})
	}
}

func TestCloudDSHTaskProfileToolDefinitionsLeavesLaterRevisionUnchanged(t *testing.T) {
	revision := int64(1)
	definitions := []app.AgentToolDefinition{
		profileTestTool("file_read"),
		profileTestTool(cloudDSHWebResearchSearchToolName),
		profileTestTool(cloudDSHWebResearchReadToolName),
		profileTestTool("dsh_delegate"),
	}
	value := task.Task{
		CurrentRevision: &revision,
		ConversationContext: &task.ConversationContext{
			AgentToolProfile: task.AgentToolProfileWebResearch,
		},
	}

	got, allowChildren, err := cloudDSHTaskProfileToolDefinitions(value, definitions)
	if err != nil {
		t.Fatalf("later revision must retain the original tools: %v", err)
	}
	if !allowChildren {
		t.Fatal("later revisions must not inherit the initial web research child restriction")
	}
	if !reflect.DeepEqual(got, definitions) {
		t.Fatalf("later revision tool definitions changed: got %v, want %v", profileToolNames(got), profileToolNames(definitions))
	}
}

func TestCloudDSHTaskProfileToolDefinitionsLeavesOrdinaryTasksUnchanged(t *testing.T) {
	definitions := []app.AgentToolDefinition{
		profileTestTool("file_read"),
		profileTestTool(cloudDSHWebResearchSearchToolName),
		profileTestTool("dsh_delegate"),
	}

	for _, value := range []task.Task{
		{},
		{ConversationContext: &task.ConversationContext{}},
	} {
		got, allowChildren, err := cloudDSHTaskProfileToolDefinitions(value, definitions)
		if err != nil {
			t.Fatalf("ordinary task tool definitions: %v", err)
		}
		if !allowChildren {
			t.Fatal("ordinary tasks must retain delegation and background child policy")
		}
		if !reflect.DeepEqual(got, definitions) {
			t.Fatalf("ordinary task tool definitions changed: got %v, want %v", profileToolNames(got), profileToolNames(definitions))
		}
	}
}

func TestCloudDSHTaskProfileToolDefinitionsAppliesAtExplicitZeroRevision(t *testing.T) {
	zero := int64(0)
	definitions := []app.AgentToolDefinition{
		profileTestTool("file_read"),
		profileTestTool(cloudDSHWebResearchSearchToolName),
		profileTestTool(cloudDSHWebResearchReadToolName),
	}
	value := task.Task{
		CurrentRevision: &zero,
		ConversationContext: &task.ConversationContext{
			AgentToolProfile: task.AgentToolProfileWebResearch,
		},
	}

	got, allowChildren, err := cloudDSHTaskProfileToolDefinitions(value, definitions)
	if err != nil || allowChildren || !reflect.DeepEqual(profileToolNames(got), []string{
		cloudDSHWebResearchSearchToolName, cloudDSHWebResearchReadToolName,
	}) {
		t.Fatalf("explicit zero revision profile result: tools=%v allowChildren=%t err=%v", profileToolNames(got), allowChildren, err)
	}
}

func TestCloudDSHTaskProfileSkipsPersonalContextOnlyForInitialWebResearch(t *testing.T) {
	revision := int64(1)
	for _, test := range []struct {
		name  string
		value task.Task
		want  bool
	}{
		{
			name: "initial web research",
			value: task.Task{ConversationContext: &task.ConversationContext{
				Scope:            "personal",
				AgentToolProfile: task.AgentToolProfileWebResearch,
			}},
			want: true,
		},
		{
			name: "initial parallel web research",
			value: task.Task{ConversationContext: &task.ConversationContext{
				Scope:            "personal",
				AgentToolProfile: task.AgentToolProfileWebResearchParallel,
			}},
			want: true,
		},
		{
			name: "followup uses normal personal context",
			value: task.Task{CurrentRevision: &revision, ConversationContext: &task.ConversationContext{
				Scope:            "personal",
				AgentToolProfile: task.AgentToolProfileWebResearch,
			}},
		},
		{
			name: "project context remains available",
			value: task.Task{ConversationContext: &task.ConversationContext{
				Scope:            "project",
				AgentToolProfile: task.AgentToolProfileWebResearch,
			}},
		},
		{
			name:  "ordinary task uses normal personal context",
			value: task.Task{ConversationContext: &task.ConversationContext{}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := cloudDSHTaskProfileSkipsInitialPersonalContext(test.value); got != test.want {
				t.Fatalf("skip initial personal context = %t, want %t", got, test.want)
			}
		})
	}
}

func TestCloudDSHTaskProfileToolDefinitionsRejectsUnknownInitialProfile(t *testing.T) {
	value := task.Task{ConversationContext: &task.ConversationContext{AgentToolProfile: "unknown"}}
	got, allowChildren, err := cloudDSHTaskProfileToolDefinitions(value, []app.AgentToolDefinition{
		profileTestTool(cloudDSHWebResearchSearchToolName),
		profileTestTool(cloudDSHWebResearchReadToolName),
	})
	if err == nil || got != nil || allowChildren {
		t.Fatalf("unknown profile returned definitions=%v allowChildren=%t err=%v", profileToolNames(got), allowChildren, err)
	}
	revision := int64(1)
	value.CurrentRevision = &revision
	if got, allowChildren, err := cloudDSHTaskProfileToolDefinitions(value, []app.AgentToolDefinition{
		profileTestTool(cloudDSHWebResearchSearchToolName),
		profileTestTool(cloudDSHWebResearchReadToolName),
	}); err == nil || got != nil || allowChildren {
		t.Fatalf("unknown later-revision profile returned definitions=%v allowChildren=%t err=%v", profileToolNames(got), allowChildren, err)
	}
}

func TestCloudDSHTaskProfileToolDefinitionsForBindingProjectsEveryRevision(t *testing.T) {
	revision := int64(3)
	definitions := []app.AgentToolDefinition{
		profileTestTool("morde_workspace_read"),
		profileTestTool("morde_workspace_write"),
		profileTestTool("mcp_discover"),
		profileTestTool("mcp_call"),
		profileTestTool("ask_user"),
		profileTestTool("dsh_delegate"),
	}
	readOnly := app.HarnessBindingResolution{
		Binding:       app.HarnessBinding{TaskID: "task_1234567890abcdef", TaskRevision: revision, ContractVersion: 1, PolicyVersion: 1, AuthorizationVersion: 2, State: app.HarnessBindingStateBound, BindingDigest: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", AllowedEffects: []string{"read"}},
		EvidenceState: app.HarnessBindingEvidencePending,
	}
	value := task.Task{CurrentRevision: &revision}
	got, allowChildren, err := cloudDSHTaskProfileToolDefinitionsForBinding(value, definitions, readOnly)
	if err != nil {
		t.Fatalf("binding profile: %v", err)
	}
	if !allowChildren {
		t.Fatal("binding projection must not change the delegation policy")
	}
	wantNames := []string{"morde_workspace_read", "mcp_discover", "ask_user", "dsh_delegate"}
	if gotNames := profileToolNames(got); !reflect.DeepEqual(gotNames, wantNames) {
		t.Fatalf("later-revision read-only projection = %v, want %v", gotNames, wantNames)
	}
	writeBinding := readOnly
	writeBinding.Binding.AllowedEffects = []string{"read", "write"}
	got, _, err = cloudDSHTaskProfileToolDefinitionsForBinding(value, definitions, writeBinding)
	if err != nil {
		t.Fatalf("write binding profile: %v", err)
	}
	if gotNames := profileToolNames(got); !reflect.DeepEqual(gotNames, profileToolNames(definitions)) {
		t.Fatalf("write binding projection = %v, want all definitions kept", gotNames)
	}
	pending := readOnly
	pending.Binding.State = app.HarnessBindingStatePending
	got, _, err = cloudDSHTaskProfileToolDefinitionsForBinding(value, definitions, pending)
	if err != nil {
		t.Fatalf("pending binding profile: %v", err)
	}
	if gotNames := profileToolNames(got); !reflect.DeepEqual(gotNames, profileToolNames(definitions)) {
		t.Fatalf("pending binding must not project: got %v", gotNames)
	}
}

func TestCloudDSHShouldContinueAfterCompletionGuardsNoProgressResume(t *testing.T) {
	decision := app.HarnessNextActionDecision{Kind: app.HarnessNextActionContinue, RequirementID: "req-1", Reason: "gap", ObservedThrough: "w", AttemptCount: 1}
	if !cloudDSHShouldContinueAfterCompletion(false, -1, 0, decision) {
		t.Fatal("a fresh attempt may continue after completion")
	}
	if !cloudDSHShouldContinueAfterCompletion(true, 5, 9, decision) {
		t.Fatal("a resume that made progress may continue after completion")
	}
	if cloudDSHShouldContinueAfterCompletion(true, 5, 5, decision) {
		t.Fatal("a resume with no new checkpoint progress must not loop on the same gap")
	}
	deliver := decision
	deliver.Kind = app.HarnessNextActionDeliver
	if cloudDSHShouldContinueAfterCompletion(true, 5, 5, deliver) {
		t.Fatal("a deliver decision must never continue")
	}
}

func TestCloudDSHNextActionContinuationPromptListsGapsWithoutPrefillingAction(t *testing.T) {
	prompt := cloudDSHNextActionContinuationPrompt([]app.HarnessNextActionPendingItem{
		{RequirementID: "req-open", ExpectedObservation: "verifiable evidence for requirement req-open"},
	})
	if !strings.Contains(prompt, "req-open") || !strings.Contains(prompt, "verifiable evidence") {
		t.Fatalf("continuation prompt does not name the gap: %q", prompt)
	}
	if strings.Contains(strings.ToLower(prompt), "next action is") || strings.Contains(strings.ToLower(prompt), "you must call") {
		t.Fatalf("continuation prompt must not pre-fill a next action: %q", prompt)
	}
	if prompt := cloudDSHNextActionContinuationPrompt(nil); prompt != "" {
		t.Fatalf("no pending items must produce no prompt: %q", prompt)
	}
}

func TestCloudDSHHarnessBindingFrameCarriesDigestAndPendingItems(t *testing.T) {
	resolution := app.HarnessBindingResolution{
		Binding: app.HarnessBinding{TaskID: "task_1234567890abcdef", TaskRevision: 2, ContractVersion: 1, PolicyVersion: 1, AuthorizationVersion: 3, State: app.HarnessBindingStateBound, BindingDigest: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", AllowedEffects: []string{"read"}},
		Requirements: []app.HarnessBindingRequirement{
			{RequirementID: "req-open", CoverageState: app.HarnessBindingRequirementPending, Statement: "needs evidence"},
			{RequirementID: "req-done", CoverageState: app.HarnessBindingRequirementCovered, Statement: "done", AcceptanceCheckID: "check-1"},
		},
		EvidenceState: app.HarnessBindingEvidencePending,
	}
	frame := cloudDSHHarnessBindingFrame(resolution, "catalog-digest")
	if frame["binding_digest"] != resolution.Binding.BindingDigest {
		t.Fatalf("binding digest = %v", frame["binding_digest"])
	}
	if frame["capability_version"] != app.HarnessCapabilityVersion || frame["policy_version"] != 1 || frame["authorization_version"] != int64(3) {
		t.Fatalf("frame versions are wrong: %+v", frame)
	}
	if frame["catalog_digest"] != "catalog-digest" {
		t.Fatalf("catalog digest = %v", frame["catalog_digest"])
	}
	items, ok := frame["pending_verification"].([]map[string]any)
	if !ok || len(items) != 1 || items[0]["requirement_id"] != "req-open" {
		t.Fatalf("pending verification = %+v, want only req-open", frame["pending_verification"])
	}
}
func profileTestTool(name string) app.AgentToolDefinition {
	return app.AgentToolDefinition{ModelTool: app.ModelTool{
		Name:        name,
		Description: "authorized test tool " + name,
		Parameters:  []byte(`{"type":"object","properties":{},"additionalProperties":false}`),
	}}
}

func profileToolNames(definitions []app.AgentToolDefinition) []string {
	names := make([]string, 0, len(definitions))
	for _, definition := range definitions {
		names = append(names, definition.Name)
	}
	return names
}

type cloudDSHProfileNoChildStore struct{ listCalls int }

func (*cloudDSHProfileNoChildStore) Create(context.Context, app.AgentChildSessionCommand) (app.AgentChildSession, bool, error) {
	return app.AgentChildSession{}, false, errors.New("unexpected child creation")
}

func (store *cloudDSHProfileNoChildStore) List(context.Context, app.AgentInstanceFence, string) ([]app.AgentChildSession, error) {
	store.listCalls++
	return nil, nil
}

func (*cloudDSHProfileNoChildStore) Get(context.Context, app.AgentInstanceFence, string, string) (app.AgentChildSession, error) {
	return app.AgentChildSession{}, errors.New("unexpected child lookup")
}

func (*cloudDSHProfileNoChildStore) RequestCancel(context.Context, app.AgentChildSessionCancelCommand) (app.AgentChildSession, bool, error) {
	return app.AgentChildSession{}, false, errors.New("unexpected child cancellation")
}

func (*cloudDSHProfileNoChildStore) Settle(context.Context, app.AgentChildSessionSettleCommand) (app.AgentChildSession, bool, error) {
	return app.AgentChildSession{}, false, errors.New("unexpected child settlement")
}
