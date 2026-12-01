package app

import (
	"context"
	"errors"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

type recordingTaskWorkspacePort struct {
	TaskWorkspaceAccess
	taskID    string
	revision  int64
	snapshot  TaskWorkspaceSnapshot
	quotaErr  error
	quotaSeen bool
}

type deniedTaskWorkspaceStore struct{ *syncServiceStore }

func (deniedTaskWorkspaceStore) WithProjectTaskWorkspaceAccess(context.Context, task.Task, bool, func(context.Context) error) error {
	return domain.NewError(domain.CodeForbidden, "project Workspace access was revoked")
}

func (p *recordingTaskWorkspacePort) ReadTaskWorkspaceRevision(_ context.Context, current task.Task, revision int64) (TaskWorkspaceSnapshot, error) {
	p.taskID, p.revision = current.ID, revision
	return p.snapshot, nil
}

func (p *recordingTaskWorkspacePort) ValidateTaskWorkspaceArtifactBytes(_, _ int64) error {
	p.quotaSeen = true
	return p.quotaErr
}

func TestRuntimeWorkspacePortReadsFixedRevisionAndEnforcesPublisherQuota(t *testing.T) {
	const contentSHA = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
	port := &recordingTaskWorkspacePort{snapshot: TaskWorkspaceSnapshot{ManifestSHA256: "fixed-base"},
		quotaErr: errors.New("synthetic owner quota rejection")}
	executor := &RuntimeToolExecutor{workspaces: port}
	current := task.Task{ID: "q1234567", WorkspaceID: "w1234567"}
	base, err := executor.readTaskWorkspaceRevisionManifest(context.Background(), current, 17)
	if err != nil || base.manifestSHA256 != "fixed-base" || port.taskID != current.ID || port.revision != 17 {
		t.Fatalf("fixed revision read = %+v, task=%q revision=%d err=%v", base, port.taskID, port.revision, err)
	}
	output := []workspace.File{{Path: "result.txt", SizeBytes: 5, SHA256: contentSHA, Mode: 0o644,
		Chunks: []workspace.Chunk{{SHA256: contentSHA, SizeBytes: 5}}}}
	artifacts, err := executor.workspaceOutputDeltaArtifacts(context.Background(), current, 17, output, nil)
	if !port.quotaSeen || !errors.Is(err, port.quotaErr) || len(artifacts) != 0 {
		t.Fatalf("publisher quota did not reject the candidate: artifacts=%+v err=%v", artifacts, err)
	}
}

func TestRuntimeWorkspacePortRejectsTypedNilService(t *testing.T) {
	var missing *WorkspaceSyncService
	_, err := NewRuntimeToolExecutor(&runtimeToolTaskStore{}, &runtimeToolAuthorizer{}, &runtimeToolFenceReader{},
		&RuntimeControl{}, missing)
	if err == nil {
		t.Fatal("executor accepted a nil Workspace service through its interface")
	}
}

func TestTaskWorkspaceRevisionReadRejectsRevokedProjectAccess(t *testing.T) {
	service, store, _, proof := proofFixture(t)
	service.store = deniedTaskWorkspaceStore{store}
	current := task.Task{ID: "q1234567", OwnerID: proof.OwnerID, InitiatorID: proof.OwnerID,
		ProjectID: "p1234567", WorkspaceID: proof.WorkspaceID}
	if _, err := service.ReadTaskWorkspaceRevision(context.Background(), current, proof.Revision); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("revoked project Workspace read was not rejected: %v", err)
	}
}
