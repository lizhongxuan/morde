package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

type taskStepRetentionTestStore struct {
	TaskStore
	record  TaskStepDetailRecord
	payload TaskStepDetailRetentionPayload
}

func TestExpiredStepMetadataKeepsWorkspaceRestriction(t *testing.T) {
	sealer, err := NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	const ownerID, taskID, stepID, workspaceID = "u1234567", "q1234567", "s1234567", "w1234567"
	revision, duration := int64(1), int64(235)
	document := TaskStepDetailDocument{ExecutionWorkspaceID: workspaceID, OriginalDetailSHA256: string(bytes.Repeat([]byte{'a'}, 64)),
		Execution: &TaskStepExecution{DurationMS: &duration}}
	ciphertext, digest, size, err := sealTaskStepDetail(sealer, ownerID, taskID, stepID, revision, document)
	if err != nil {
		t.Fatal(err)
	}
	store := &taskStepDetailStoreStub{details: TaskDetails{Task: task.Task{ID: taskID, OwnerID: ownerID, InitiatorID: ownerID,
		WorkspaceID: workspaceID, WorkspaceOwnerID: ownerID}, Steps: []task.Step{{ID: stepID, ToolName: cloudDSHWorkspaceReadToolName,
		Status: task.StepSucceeded, TaskRevision: &revision, ToolCallKey: "expired-workspace-call", Attempt: 1,
		RequestDigest: bytes.Repeat([]byte{1}, sha256.Size), DetailState: "expired"}}},
		record: TaskStepDetailRecord{TaskID: taskID, OwnerID: ownerID, StepID: stepID, TaskRevision: revision,
			Ciphertext: ciphertext, SHA256: digest, SizeBytes: size},
		workspace: workspace.Workspace{ID: workspaceID, OwnerID: ownerID, State: workspace.StateReady}}
	authorizer := &taskAuthorizerStub{}
	service := &TaskService{store: store, authorizer: authorizer, executionAuthorizer: authorizer, stepDetailSealer: sealer}
	detail, err := service.GetStepDetail(t.Context(), taskTestPrincipal(), taskID, stepID)
	if err != nil || detail.DetailState != "expired" || detail.Execution == nil || detail.Execution.DurationMS == nil ||
		*detail.Execution.DurationMS != duration || detail.ToolEvidence == nil {
		t.Fatalf("authorized expired evidence unavailable: state=%s err=%v", detail.DetailState, err)
	}
	store.workspace.OwnerID = "u7654321"
	detail, err = service.GetStepDetail(t.Context(), taskTestPrincipal(), taskID, stepID)
	if err != nil || detail.DetailState != "restricted" || detail.Execution != nil || detail.ToolEvidence != nil {
		t.Fatalf("expired evidence escaped Workspace restriction: state=%s err=%v", detail.DetailState, err)
	}
}

func (s *taskStepRetentionTestStore) ExpireTaskStepDetails(_ context.Context, _ int32,
	rewrite func(TaskStepDetailRecord) (TaskStepDetailRetentionPayload, error)) (TaskStepDetailRetentionResult, error) {
	payload, err := rewrite(s.record)
	if err != nil {
		return TaskStepDetailRetentionResult{}, err
	}
	s.payload = payload
	return TaskStepDetailRetentionResult{Expired: 1}, nil
}

func TestTaskStepRetentionPreservesWorkspaceSourceAuthorization(t *testing.T) {
	sealer, err := NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	const ownerID, taskID, stepID, workspaceID, callID = "u1234567", "q1234567", "s1234567", "w1234567", "call-retention-source"
	revision := int64(4)
	contentDigest := sha256.Sum256([]byte("private workspace source"))
	location := TaskStepSourceLocation{Kind: taskStepSourceLocationKindWorkspaceFile, WorkspaceID: workspaceID,
		Revision: &revision, Path: "private.txt", State: taskStepSourceLocationStateWorkspaceLive,
		ContentSHA256: hex.EncodeToString(contentDigest[:])}
	location.ID = taskStepSourceLocationID(ownerID, taskID, stepID, revision, callID, location)
	document := TaskStepDetailDocument{Object: "private.txt", Input: "private request", Result: "private result",
		SourceLocations: []TaskStepSourceLocation{location}}
	ciphertext, digest, size, err := sealTaskStepDetail(sealer, ownerID, taskID, stepID, revision, document)
	if err != nil {
		t.Fatal(err)
	}
	store := &taskStepRetentionTestStore{record: TaskStepDetailRecord{OwnerID: ownerID, TaskID: taskID, StepID: stepID,
		TaskRevision: revision, Ciphertext: ciphertext, SHA256: digest, SizeBytes: size, ToolName: cloudDSHWorkspaceReadToolName,
		ToolCallKey: callID, TaskWorkspaceID: workspaceID}}
	service := &TaskService{store: store, stepDetailSealer: sealer}
	if result, err := service.CleanupExpiredTaskStepDetails(t.Context(), 1); err != nil || result.Expired != 1 {
		t.Fatalf("minimize workspace detail: result=%+v err=%v", result, err)
	}
	store.record.Ciphertext, store.record.SHA256, store.record.SizeBytes = store.payload.Ciphertext, store.payload.SHA256, store.payload.SizeBytes
	metadata, err := openTaskStepDetail(sealer, store.record)
	if err != nil || metadata.ExecutionWorkspaceID != workspaceID || len(metadata.SourceLocations) != 0 ||
		metadata.Input != "" || metadata.Result != "" || metadata.Object != "" || metadata.OriginalDetailSHA256 != hex.EncodeToString(digest) {
		t.Fatalf("workspace restriction or expired content changed: err=%v", err)
	}
	if bytes.Contains(store.payload.Ciphertext, []byte("private")) {
		t.Fatal("encrypted metadata contained a plaintext workspace fixture")
	}
}
