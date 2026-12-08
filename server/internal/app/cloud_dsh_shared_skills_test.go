package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/skillimport"
	"morde/server/internal/domain/task"
)

func TestCloudDSHReadsOnlyCurrentProjectSharedFixedSkillGrant(t *testing.T) {
	fixture := newRuntimeToolExecutorFixture(t, nil)
	ownerID, memberID := "u1234567", "u7654321"
	const skillID = "si_1234567"
	const shareID = "ss_1234567"
	contentText := []byte("---\nname: Project release\ndescription: Shared release checks\n---\nCheck the exact project release requirements.")
	bundle, _, digest, _, err := skillimport.NormalizeBundle([]skillimport.FileInput{{Path: "SKILL.md", Content: contentText}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	base := newFakeSkillImportStore()
	base.skills[skillID] = skillimport.Skill{ID: skillID, OwnerID: ownerID, Version: 5, Digest: digest,
		Name: bundle.Name, Description: bundle.Description, Enabled: true, Revision: 1, CreatedAt: now, UpdatedAt: now}
	service := newSkillImportServiceForTest(t, base, newSkillImportAttachmentReader(ownerID))
	encoded, err := json.Marshal(bundle.Files)
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := service.sealer.SealWithAAD(encoded, skillImportVersionAAD(ownerID, skillID, 5, digest))
	clear(encoded)
	if err != nil {
		t.Fatal(err)
	}
	now = service.now().UTC()
	ownerJoined := now.Add(-2 * time.Hour)
	share := skillimport.Share{
		ID: shareID, OwnerID: ownerID, SkillID: skillID, SkillVersion: 5, Digest: digest,
		ProjectID: "j1234567", OwnerJoinedAt: &ownerJoined, Name: bundle.Name, Description: bundle.Description,
		State: skillimport.ShareActive, Revision: 1, IdempotencyKey: "o1234567", RequestDigest: make([]byte, 32),
		CreatedAt: now, UpdatedAt: now, SkillEnabled: true, OwnerStillCurrent: true,
	}
	// This task initiator is an eligible project member. The grant is project-wide,
	// so no member ID alias is needed to prove authorization.
	shareStore := &fakeSkillShareStore{
		fakeSkillImportStore: base, shares: map[string]skillimport.Share{shareID: share},
		sharedContent: map[string]skillimport.VersionContent{shareID: {
			OwnerID: ownerID, SkillID: skillID, Version: 5, Digest: digest,
			Ciphertext: ciphertext, Name: bundle.Name, Description: bundle.Description, CreatedAt: now,
		}},
		memberJoinedAt: now.Add(-3 * time.Hour), ownerJoinedAt: ownerJoined, now: now,
	}
	service.store = shareStore

	expires := time.Now().UTC().Add(time.Hour)
	current := fixture.store.details.Task
	current.OwnerID, current.InitiatorID, current.ProjectID, current.ConversationID = ownerID, memberID, "j1234567", "c1234567"
	current.HostID, current.WorkspaceID, current.ApplicationID, current.ExecutionLocation = "", "", "", "server"
	current.AgentSessionID = "session-project-shared-skill"
	current.Authorization = task.Authorization{Kind: string(identity.KindSession), TokenID: "t1234567", Version: 1,
		ExpiresAt: &expires, Scopes: []string{string(identity.ScopeTaskRead), string(identity.ScopeTaskSubmit)}}
	current.ConversationContext = &task.ConversationContext{OwnerID: ownerID, InitiatorID: memberID, ProjectID: current.ProjectID,
		ConversationID: current.ConversationID, Scope: "project"}
	fixture.store.details.Task = current
	claimed := current
	brokerStore := &cloudDSHBrokerTaskStore{runtimeToolTaskStore: fixture.store}
	fixture.executor.store = brokerStore
	broker, err := NewCloudDSHToolBroker(brokerStore, fixture.executor, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.SetPersonalSkillImportService(service); err != nil {
		t.Fatal(err)
	}
	definitions, err := broker.Definitions(context.Background(), claimed)
	if err != nil {
		t.Fatalf("build shared skill tool definition: %v", err)
	}
	var skillDefinition *AgentToolDefinition
	for index := range definitions {
		if definitions[index].Name == cloudDSHSkillReadToolName {
			skillDefinition = &definitions[index]
			break
		}
	}
	if skillDefinition == nil || !strings.Contains(skillDefinition.Description, shareID) ||
		!strings.Contains(skillDefinition.Description, bundle.Name) {
		t.Fatalf("active project Skill grant was not discoverable: %+v", skillDefinition)
	}

	call := ModelToolCall{CallID: "call-project-shared-skill", Name: cloudDSHSkillReadToolName,
		Arguments: `{"skill_id":"` + shareID + `"}`}
	result, err := broker.Execute(context.Background(), claimed, call)
	if err != nil || result.Status != AgentToolSucceeded {
		t.Fatalf("read current project shared Skill: result=%+v err=%v", result, err)
	}
	var output cloudDSHSkillReadOutput
	if json.Unmarshal([]byte(result.Output), &output) != nil || output.SkillID != skillID || output.Version != "5" ||
		output.BundleVersion != cloudDSHSharedSkillBundleVersion || !strings.Contains(output.SourceRef, shareID) ||
		!strings.Contains(output.SourceRef, "&project=j1234567&member="+memberID) || !strings.Contains(output.Content, string(contentText)) {
		t.Fatalf("shared Skill output did not bind its exact source: %+v", output)
	}
	if len(brokerStore.committedTaskProgress) != 1 || brokerStore.committedTaskProgress[0].CloudDSHSkillRead == nil {
		t.Fatalf("shared Skill read was not durably committed: %+v", brokerStore.committedTaskProgress)
	}
	read := brokerStore.committedTaskProgress[0].CloudDSHSkillRead
	if read.SkillSource != "project_share" || read.SkillOwnerID != ownerID || read.SkillImportVersion != 5 ||
		read.SkillDigest != digest || read.SkillShareID != shareID || read.ProjectID != current.ProjectID || read.InitiatorID != memberID ||
		read.SkillID != skillID || strings.Contains(string(brokerStore.events[0].Payload), string(contentText)) {
		t.Fatalf("shared Skill commit lost its grant identity or persisted package content: commit=%+v event=%s", read, brokerStore.events[0].Payload)
	}
	outputHash := sha256.Sum256([]byte(result.Output))
	if read.OutputSHA256 != hex.EncodeToString(outputHash[:]) {
		t.Fatalf("shared Skill output hash = %q, want %x", read.OutputSHA256, outputHash)
	}
}
