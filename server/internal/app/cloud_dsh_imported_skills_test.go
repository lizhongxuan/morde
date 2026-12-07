package app

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/skillimport"
	"morde/server/internal/domain/task"
)

func TestCloudDSHSkillDefinitionExposesOnlyActiveImportedSkillMetadata(t *testing.T) {
	definition := cloudDSHSkillReadDefinitionWithPersonal(false, []SkillImportView{{
		SkillID: "si_1234567", Version: 2, Digest: strings.Repeat("a", 64), Name: "Local review",
		Enabled: true, Revision: 4,
	}})
	var schema struct {
		Properties map[string]struct {
			Pattern string `json:"pattern"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(definition.Parameters, &schema); err != nil {
		t.Fatal(err)
	}
	pattern, err := regexp.Compile(schema.Properties["skill_id"].Pattern)
	if err != nil {
		t.Fatalf("compile skill ID pattern: %v", err)
	}
	if !pattern.MatchString("si_1234567") || !pattern.MatchString("task-management") || pattern.MatchString("si_7654321") {
		t.Fatalf("skill ID allowlist pattern did not expose the expected active skill: %q", schema.Properties["skill_id"].Pattern)
	}
	if !strings.Contains(definition.Description, "si_1234567") || !strings.Contains(definition.Description, `"Local review"`) ||
		strings.Contains(definition.Description, "disabled") {
		t.Fatalf("active skill metadata missing or unsafe in tool description: %s", definition.Description)
	}
}

func TestCloudDSHReadsOnlyOwnerActiveExactImportedSkillVersion(t *testing.T) {
	_, broker, claimed, imported, store := newCloudDSHImportedSkillFixture(t, []byte("---\nname: Local review\ndescription: Review changes\n---\nUse this guidance. See [checks](references/checks.md).\n"), []byte("Check the requested acceptance criteria."))
	definitions, err := broker.Definitions(context.Background(), claimed)
	if err != nil {
		t.Fatalf("Definitions(): %v", err)
	}
	found := false
	for _, definition := range definitions {
		if definition.Name == cloudDSHSkillReadToolName {
			found = strings.Contains(definition.Description, imported.SkillID) && strings.Contains(definition.Description, imported.Name)
		}
	}
	if !found {
		t.Fatalf("active imported skill was not listed in DSH tool definitions: %+v", definitions)
	}

	call := ModelToolCall{CallID: "call_imported_skill_1", Name: cloudDSHSkillReadToolName,
		Arguments: `{"skill_id":"` + imported.SkillID + `"}`}
	result, err := broker.Execute(context.Background(), claimed, call)
	if err != nil || result.Status != AgentToolSucceeded {
		t.Fatalf("read active imported skill: result=%+v err=%v", result, err)
	}
	var output cloudDSHSkillReadOutput
	if err := json.Unmarshal([]byte(result.Output), &output); err != nil {
		t.Fatalf("decode imported skill result: %v", err)
	}
	if output.SkillID != imported.SkillID || output.Version != "1" || output.BundleVersion != cloudDSHImportedSkillBundleVersion ||
		!strings.Contains(output.SourceRef, "/version/1?sha256="+imported.Digest) ||
		!strings.Contains(output.Content, "Use this guidance.") || !strings.Contains(output.Content, "Check the requested acceptance criteria.") {
		t.Fatalf("imported skill output did not contain the exact package: %+v", output)
	}
	if len(store.committedTaskProgress) != 1 || store.committedTaskProgress[0].CloudDSHSkillRead == nil ||
		store.committedTaskProgress[0].CloudDSHSkillRead.SkillVersion != "1" ||
		store.committedTaskProgress[0].CloudDSHSkillRead.PersonalSkillRevision != 0 ||
		strings.Contains(string(store.events[0].Payload), output.Content) {
		t.Fatalf("imported skill content or version was not safely recorded: progress=%+v events=%s",
			store.committedTaskProgress, store.events[0].Payload)
	}

	if _, err := imported.Service.SetEnabled(context.Background(), imported.Owner, imported.SkillID, imported.Revision, false); err != nil {
		t.Fatalf("disable imported skill: %v", err)
	}
	call.CallID = "call_imported_skill_disabled"
	if _, err := broker.Execute(context.Background(), claimed, call); domain.CodeOf(err) != domain.CodeForbidden ||
		len(store.committedTaskProgress) != 1 {
		t.Fatalf("disabled imported skill was read or durably charged: err=%v progress=%d", err, len(store.committedTaskProgress))
	}
}

func TestCloudDSHImportedSkillOutputLimitRejectsWithoutTruncating(t *testing.T) {
	largeSkill := []byte("---\nname: Large notes\ndescription: Large imported skill\n---\n" + strings.Repeat("x", maxAgentToolOutputBytes))
	_, broker, claimed, _, store := newCloudDSHImportedSkillFixture(t, largeSkill, nil)
	call := ModelToolCall{CallID: "call_imported_skill_large", Name: cloudDSHSkillReadToolName,
		Arguments: `{"skill_id":"si_1234567"}`}
	if _, err := broker.Execute(context.Background(), claimed, call); domain.CodeOf(err) != domain.CodeResultTooLarge || len(store.committedTaskProgress) != 0 {
		t.Fatalf("oversized imported skill was truncated or committed: err=%v progress=%d", err, len(store.committedTaskProgress))
	}
}

func TestRenderImportedSkillBundleAllowsEmptyResourcesButRequiresRootSkillText(t *testing.T) {
	content, err := renderImportedSkillBundle(skillimport.Bundle{Name: "Empty resource", Files: []skillimport.File{
		{Path: "SKILL.md", Content: []byte("Root skill instructions.")},
		{Path: "references/optional.md", Content: nil},
	}})
	if err != nil || !strings.Contains(string(content), "file: references/optional.md") {
		t.Fatalf("render empty optional resource: err=%v content=%q", err, content)
	}
	if _, err := renderImportedSkillBundle(skillimport.Bundle{Name: "Empty root", Files: []skillimport.File{{Path: "SKILL.md"}}}); domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("empty root SKILL.md was accepted: %v", err)
	}
}

type cloudDSHImportedSkillFixture struct {
	Service  *SkillImportService
	Owner    identity.Principal
	SkillID  string
	Digest   string
	Name     string
	Revision int64
}

func newCloudDSHImportedSkillFixture(t *testing.T, skillText, resource []byte) (*runtimeToolExecutorFixture, *CloudDSHToolBroker, task.Task, cloudDSHImportedSkillFixture, *cloudDSHBrokerTaskStore) {
	t.Helper()
	owner := identity.Principal{UserID: "u1234567", Role: identity.RoleUser, Kind: identity.KindSession}
	store := newFakeSkillImportStore()
	service := newSkillImportServiceForTest(t, store, newSkillImportAttachmentReader(owner.UserID))
	files := []skillimport.FileInput{{Path: "SKILL.md", Content: skillText}}
	if len(resource) > 0 {
		files = append(files, skillimport.FileInput{Path: "references/checks.md", Content: resource})
	}
	bundle, _, digest, _, err := skillimport.NormalizeBundle(files)
	if err != nil {
		t.Fatalf("normalize test skill bundle: %v", err)
	}
	const skillID = "si_1234567"
	encoded, err := json.Marshal(bundle.Files)
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := service.sealer.SealWithAAD(encoded, skillImportVersionAAD(owner.UserID, skillID, 1, digest))
	if err != nil {
		t.Fatal(err)
	}
	now := service.now().UTC()
	store.skills[skillID] = skillimport.Skill{
		ID: skillimport.SkillID(skillID), OwnerID: owner.UserID, Version: 1, Digest: digest,
		Name: bundle.Name, Description: bundle.Description, Enabled: true, Revision: 4,
		CreatedAt: now, UpdatedAt: now,
	}
	store.versions[skillID] = map[int64]skillimport.VersionContent{
		1: {OwnerID: owner.UserID, SkillID: skillimport.SkillID(skillID), Version: 1, Digest: digest,
			Ciphertext: ciphertext, Name: bundle.Name, Description: bundle.Description, CreatedAt: now},
	}
	imported := cloudDSHImportedSkillFixture{Service: service, Owner: owner, SkillID: skillID, Digest: digest, Name: bundle.Name, Revision: 4}

	fixture := newRuntimeToolExecutorFixture(t, nil)
	taskStore := &cloudDSHBrokerTaskStore{runtimeToolTaskStore: fixture.store}
	fixture.executor.store = taskStore
	taskStore.details.Task.ExecutionLocation = "server"
	taskStore.details.Task.AgentInstanceID = "agent_imported_skill"
	taskStore.details.Task.AgentGeneration = 1
	taskStore.details.Task.AgentSessionID = "session_imported_skill"
	taskStore.details.Task.ConversationID = "c1234567"
	taskStore.details.Task.Authorization = task.Authorization{
		Kind: string(identity.KindSession), TokenID: "t1234567", Version: 1,
		Scopes: []string{string(identity.ScopeTaskRead), string(identity.ScopeTaskSubmit)},
	}
	expires := time.Now().Add(time.Hour).UTC()
	taskStore.details.Task.Authorization.ExpiresAt = &expires
	taskStore.details.Task.ConversationContext = &task.ConversationContext{
		OwnerID: taskStore.details.Task.OwnerID, InitiatorID: taskStore.details.Task.OwnerID,
		ConversationID: taskStore.details.Task.ConversationID, Scope: "personal",
	}
	broker, err := NewCloudDSHToolBroker(taskStore, fixture.executor, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.SetPersonalSkillImportService(service); err != nil {
		t.Fatal(err)
	}
	return fixture, broker, taskStore.details.Task, imported, taskStore
}
