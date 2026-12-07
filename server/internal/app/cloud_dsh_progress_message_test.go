package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type cloudDSHProgressMessageStoreStub struct {
	*cloudDSHBrokerTaskStore
	commits []TaskProgressMessageCommit
	err     error
}

func (s *cloudDSHProgressMessageStoreStub) CommitTaskProgressMessage(_ context.Context, value TaskProgressMessageCommit) (TaskProgressMessageResult, error) {
	s.commits = append(s.commits, value)
	if s.err != nil {
		return TaskProgressMessageResult{}, s.err
	}
	return TaskProgressMessageResult{MessageID: "m1234567"}, nil
}

func TestCloudDSHReportProgressToolDefinitionAndSummaryBounds(t *testing.T) {
	definition := cloudDSHReportProgressToolDefinition()
	if definition.Name != cloudDSHReportProgressToolName || !definition.Strict || definition.RequiredScope != identity.ScopeTaskRead {
		t.Fatalf("progress tool definition identity or scope is wrong: %+v", definition)
	}
	var schema struct {
		Required   []string `json:"required"`
		Properties map[string]struct {
			MaxLength int `json:"maxLength"`
			MaxItems  int `json:"maxItems"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(definition.Parameters, &schema); err != nil {
		t.Fatal(err)
	}
	if len(schema.Required) != 2 || schema.Properties["summary"].MaxLength != 200 || schema.Properties["fact_refs"].MaxItems != 3 {
		t.Fatalf("unexpected progress tool schema: %+v", schema)
	}
	if !validCloudDSHProgressSummary(strings.Repeat("进", 200)) || validCloudDSHProgressSummary(strings.Repeat("进", 201)) ||
		validCloudDSHProgressSummary(" 有前后空格 ") || validCloudDSHProgressSummary("token: sk-123456789012345678901234567890") ||
		validCloudDSHProgressSummary("line1\nline2") {
		t.Fatal("progress summary bounds accepted invalid content or rejected the 200-character boundary")
	}
}

func TestCloudDSHReportProgressBindsCurrentRootAndCommittedFact(t *testing.T) {
	revision := int64(4)
	expires := time.Now().Add(time.Hour)
	current := task.Task{ID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567", ConversationID: "c1234567",
		ModelID: "model-1", Status: task.StatusRunning, ExecutionLocation: "server", CurrentRevision: &revision,
		AgentInstanceID: "agent_root_1", AgentGeneration: 1, AgentSessionID: "session_root_1",
		AgentEngineVersion: "engine-v1", AgentProfileVersion: "profile-v1",
		Authorization: task.Authorization{Kind: string(identity.KindSession), TokenID: "t7654321", Version: 3},
		Lease:         task.Lease{Owner: "worker-1", Version: 2, ExpiresAt: &expires}}
	identityValue := taskActivityRecordIdentity{Version: 1, TaskID: current.ID, Source: "task-step", AgentID: current.AgentSessionID,
		Sequence: 11, Type: "tool_operation", StepID: "s1234567", CallID: "call_fact_01", TaskRevision: &revision}
	recordID := cloudDSHActivityRecordID(t, identityValue)
	content, err := json.Marshal(cloudDSHProgressFactContent{TaskID: current.ID, TaskRevision: revision, AgentID: current.AgentSessionID,
		StepID: identityValue.StepID, CallID: identityValue.CallID, Status: string(task.StepSucceeded), EvidenceState: "available"})
	if err != nil {
		t.Fatal(err)
	}
	reader := &cloudDSHTaskActivityReaderFake{details: map[string]TaskDetails{current.ID: {Task: current}}}
	reader.contentPage = TaskActivityContentPage{ID: recordID, Source: "task_events", Completeness: "complete", Content: stringPointer(string(content))}
	sealer, err := NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	base := &cloudDSHBrokerTaskStore{runtimeToolTaskStore: &runtimeToolTaskStore{details: TaskDetails{Task: current}}}
	store := &cloudDSHProgressMessageStoreStub{cloudDSHBrokerTaskStore: base}
	broker := &CloudDSHToolBroker{store: store, taskActivityReader: reader, stepDetailSealer: sealer}
	fence := &ModelTaskFence{TaskID: current.ID, OwnerID: current.OwnerID, InitiatorID: current.InitiatorID,
		TaskRevision: revision, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		AgentInstanceID: current.AgentInstanceID, AgentGeneration: current.AgentGeneration,
		AgentSessionID: current.AgentSessionID, AgentRootSessionID: current.AgentSessionID,
		AuthorizationVersion: current.Authorization.Version, ThroughSequence: 0,
		EngineVersion: current.AgentEngineVersion, ProfileVersion: current.AgentProfileVersion}
	call := ModelToolCall{CallID: "call_progress_01", Name: cloudDSHReportProgressToolName, TaskFence: fence,
		Arguments: `{"summary":"我已经确认当前实现存在一个可复现的问题，接下来会核对修复范围。","fact_refs":["` + recordID + `"]}`}
	result, err := broker.Execute(context.Background(), current, call)
	if err != nil || result.Status != AgentToolSucceeded || result.Output != `{"status":"saved"}` || len(store.commits) != 1 {
		t.Fatalf("progress execution result=%+v err=%v commits=%d", result, err, len(store.commits))
	}
	commit := store.commits[0]
	if commit.Fence.AgentSessionID != commit.Fence.AgentRootSessionID || len(commit.FactRefs) != 1 ||
		commit.FactRefs[0].RecordID != recordID || commit.FactRefs[0].TaskRevision != revision {
		t.Fatalf("progress commit was not bound to the current root and fact: %+v", commit)
	}
}

func TestCloudDSHReportProgressRejectsChildAgentAndInaccessibleFact(t *testing.T) {
	revision := int64(1)
	expires := time.Now().Add(time.Hour)
	current := task.Task{ID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567", ConversationID: "c1234567",
		Status: task.StatusRunning, ExecutionLocation: "server", CurrentRevision: &revision,
		AgentInstanceID: "agent_root_1", AgentGeneration: 1, AgentSessionID: "session_root_1",
		AgentEngineVersion: "engine-v1", AgentProfileVersion: "profile-v1",
		Authorization: task.Authorization{Kind: string(identity.KindSession), TokenID: "t7654321", Version: 1},
		Lease:         task.Lease{Owner: "worker-1", Version: 1, ExpiresAt: &expires}}
	sealer, err := NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	base := &cloudDSHBrokerTaskStore{runtimeToolTaskStore: &runtimeToolTaskStore{details: TaskDetails{Task: current}}}
	store := &cloudDSHProgressMessageStoreStub{cloudDSHBrokerTaskStore: base}
	reader := &cloudDSHTaskActivityReaderFake{details: map[string]TaskDetails{current.ID: {Task: current}}}
	broker := &CloudDSHToolBroker{store: store, taskActivityReader: reader, stepDetailSealer: sealer}
	fence := &ModelTaskFence{TaskID: current.ID, OwnerID: current.OwnerID, InitiatorID: current.InitiatorID,
		TaskRevision: revision, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		AgentInstanceID: current.AgentInstanceID, AgentGeneration: current.AgentGeneration,
		AgentSessionID: "session_child_1", AgentRootSessionID: current.AgentSessionID,
		AuthorizationVersion: current.Authorization.Version, ThroughSequence: 0,
		EngineVersion: current.AgentEngineVersion, ProfileVersion: current.AgentProfileVersion}
	call := ModelToolCall{CallID: "call_progress_02", Name: cloudDSHReportProgressToolName, TaskFence: fence,
		Arguments: `{"summary":"阶段更新","fact_refs":["act1_bad"]}`}
	_, err = broker.Execute(context.Background(), current, call)
	if domain.CodeOf(err) != domain.CodeForbidden || len(store.commits) != 0 || reader.contentCalls != 0 {
		t.Fatalf("child Agent progress call was not rejected before source access: err=%v commits=%d content_reads=%d",
			err, len(store.commits), reader.contentCalls)
	}
}
