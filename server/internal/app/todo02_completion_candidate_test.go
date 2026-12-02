package app

import (
	"strings"
	"testing"

	"morde/server/internal/domain/task"
)

func TestCompletionArtifactsKeepSeparateTaskRevisionCandidates(t *testing.T) {
	revision := int64(2)
	current := task.Task{ID: "q1234567", WorkspaceID: "w1234567", CurrentRevision: &revision}
	step := task.Step{ID: "s1234567", TaskID: current.ID}
	old := task.Artifact{
		ID: "a1234567", TaskID: current.ID, TaskRevision: 1, StepID: "s7654321",
		Label: "main.go", Path: "main.go", MediaType: "text/plain", WorkspaceID: current.WorkspaceID,
		Revision: 10, SizeBytes: 1, SHA256: strings.Repeat("a", 64),
	}
	verified := AgentVerifiedArtifact{
		Label: "main.go", Path: "main.go", MediaType: "text/plain", WorkspaceID: current.WorkspaceID,
		Revision: 11, SizeBytes: 2, SHA256: strings.Repeat("b", 64),
	}
	details := TaskDetails{Task: current, Artifacts: []task.Artifact{old}}
	prepared, err := prepareCloudDSHVerifiedArtifacts(details, step, []AgentVerifiedArtifact{verified})
	if err != nil || len(prepared) != 1 {
		t.Fatalf("new candidate after old revision = %#v, %v", prepared, err)
	}
	if prepared[0].ID == old.ID || prepared[0].Revision != verified.Revision || prepared[0].SHA256 != verified.SHA256 {
		t.Fatalf("new candidate reused historical artifact: %#v", prepared[0])
	}

	stored := prepared[0]
	stored.TaskRevision = revision
	details.Artifacts = append(details.Artifacts, stored)
	recovered, err := prepareCloudDSHVerifiedArtifacts(details, step, []AgentVerifiedArtifact{verified})
	if err != nil || len(recovered) != 1 || recovered[0].ID != stored.ID {
		t.Fatalf("same revision recovery = %#v, %v", recovered, err)
	}

	verified.SHA256 = strings.Repeat("c", 64)
	if _, err := prepareCloudDSHVerifiedArtifacts(details, step, []AgentVerifiedArtifact{verified}); err == nil {
		t.Fatal("same revision accepted different candidate bytes during recovery")
	}
}
