package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
)

func TestCloudDSHReviewableProductChangeSkillUsesExistingReadAuthority(t *testing.T) {
	testCloudDSHFixedSkillUsesExistingReadAuthority(t, "reviewable-product-change")
}

func TestCloudDSHVerifiedBugFixSkillUsesExistingReadAuthority(t *testing.T) {
	testCloudDSHFixedSkillUsesExistingReadAuthority(t, "verified-bug-fix")
}

func testCloudDSHFixedSkillUsesExistingReadAuthority(t *testing.T, skillID string) {
	t.Helper()
	resource := "cloud_dsh_skills/" + skillID + ".md"

	fixture := newRuntimeToolExecutorFixture(t, nil)
	store := &cloudDSHBrokerTaskStore{runtimeToolTaskStore: fixture.store}
	fixture.executor.store = store
	current := &store.details.Task
	current.HostID = ""
	current.ExecutionLocation = "server"
	current.AgentInstanceID = "agent_fixed_skill"
	current.AgentGeneration = 1
	current.AgentSessionID = "session_fixed_skill"
	current.Authorization.TokenID = "t1234567"
	current.Authorization.Version = 1
	expires := time.Now().Add(time.Hour).UTC()
	current.Authorization.ExpiresAt = &expires

	broker, err := NewCloudDSHToolBroker(store, fixture.executor, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	claimed := *current
	definitions, err := broker.Definitions(ctx, claimed)
	if err != nil {
		t.Fatal(err)
	}
	if len(store.events) != 0 || store.details.Task.Usage.ToolCalls != 0 {
		t.Fatal("discovery must not invoke or charge the skill")
	}
	var found bool
	for _, definition := range definitions {
		if definition.Name != cloudDSHSkillReadToolName {
			continue
		}
		found = true
		if definition.RequiredScope != identity.ScopeTaskRead || !strings.Contains(definition.Description, skillID+":") {
			t.Fatalf("skill not exposed by existing read scope: %#v", definition)
		}
		var schema struct {
			Properties map[string]struct {
				Pattern string `json:"pattern"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(definition.Parameters, &schema); err != nil {
			t.Fatal(err)
		}
		pattern, err := regexp.Compile(schema.Properties["skill_id"].Pattern)
		if err != nil || !pattern.MatchString(skillID) || pattern.MatchString("../"+skillID) {
			t.Fatalf("invalid fixed skill schema: %v", err)
		}
	}
	if !found {
		t.Fatal("hostless server task has no existing read tool")
	}

	arguments, err := json.Marshal(map[string]string{"skill_id": skillID})
	if err != nil {
		t.Fatal(err)
	}
	call := ModelToolCall{CallID: "call_fixed_skill", Name: cloudDSHSkillReadToolName, Arguments: string(arguments)}
	result, err := broker.Execute(ctx, claimed, call)
	if err != nil || result.Status != AgentToolSucceeded {
		t.Fatalf("read skill = %#v, %v", result, err)
	}
	body, err := cloudDSHSkillBundle.ReadFile(resource)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	wantHash := hex.EncodeToString(sum[:])
	var output cloudDSHSkillReadOutput
	if err := json.Unmarshal([]byte(result.Output), &output); err != nil || output.SkillID != skillID ||
		output.Version != "1" || output.SourceRef != "server/internal/app/"+resource ||
		output.Content != string(body) || output.ContentSHA256 != wantHash {
		t.Fatalf("incorrect fixed skill output metadata: %#v, %v", output, err)
	}
	if len(store.events) != 1 || store.details.Task.Usage.ToolCalls != 1 || !strings.Contains(string(store.events[0].Payload), wantHash) {
		t.Fatal("expected only the existing audited read and charge")
	}
	after, err := broker.Definitions(ctx, store.details.Task)
	if err != nil || !reflect.DeepEqual(after, definitions) {
		t.Fatalf("loading the skill must not change tool access: %v", err)
	}

	stale := claimed
	stale.Authorization.Version++
	call.CallID = "call_fixed_skill_stale"
	if _, err := broker.Execute(ctx, stale, call); domain.CodeOf(err) != domain.CodeInvalidState ||
		len(store.events) != 1 || store.details.Task.Usage.ToolCalls != 1 {
		t.Fatalf("stale authorization loaded or charged: %v", err)
	}
}
