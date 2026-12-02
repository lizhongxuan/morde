package app

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

// A completed repair may consist solely of removing a bad file. Its full
// candidate must still be fixed as a revision that can be read later.
func TestTODO02RuntimePublishesDeletionOnlyCandidate(t *testing.T) {
	ctx := context.Background()
	fixture := newRuntimeToolExecutorFixture(t, []runtimeToolHandlerSpec{{
		capability: "shell.exec", action: "run",
		result: `{"exit_code":0,"stdout":"removed","stderr":"","stdout_truncated":false,"stderr_truncated":false,"timed_out":false}`,
	}})
	root := filepath.Join(fixture.workspaceRoot, fixture.store.details.Task.WorkspaceID)
	filePath := filepath.Join(root, "obsolete.txt")
	content := []byte("obsolete")
	if err := os.WriteFile(filePath, content, 0o600); err != nil {
		t.Fatal(err)
	}
	fileInfo, err := os.Stat(filePath)
	if err != nil {
		t.Fatal(err)
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	file := syncServiceFile("obsolete.txt", content)
	file.Mode = uint32(fileInfo.Mode().Perm())
	fileTime := fileInfo.ModTime().UnixNano()
	file.ModTimeNS, file.MetadataKnown = &fileTime, true
	rootMode, rootTime := uint32(rootInfo.Mode().Perm()), rootInfo.ModTime().UnixNano()
	directories := []workspace.Directory{{Path: ".", Mode: &rootMode, ModTimeNS: &rootTime, MetadataKnown: true}}
	manifest, err := workspace.ManifestTreeWithMetadataSHA256([]workspace.File{file}, nil, directories)
	if err != nil {
		t.Fatal(err)
	}
	fixture.store.details.Task.ContextDigest, err = hex.DecodeString(manifest)
	if err != nil {
		t.Fatal(err)
	}
	store := fixture.executor.workspaces.(*WorkspaceSyncService).store.(*syncServiceStore)
	store.snapshots[0] = []workspace.File{file}
	store.directorySnapshots[0] = directories
	fixture.workspaceBlocks.data[file.SHA256] = content

	request, preparation := fixture.prepared(runtimeToolShellExec, `{"command":"rm obsolete.txt"}`, identity.ScopeComputerOperate)
	request.OperationKey = agentOperationKey(request.Call.CallID)
	preparation.Token = runtimeToolPreparationToken(request, preparation.Fence, preparation.BindingVersion)
	fixture.persistOperation(request)
	shellResult, err := fixture.executor.Execute(ctx, request, preparation)
	if err != nil || shellResult.Status != AgentToolSucceeded {
		t.Fatalf("prepare durable shell result = %#v, %v", shellResult, err)
	}
	fixture.store.mu.Lock()
	operation := fixture.store.operations[request.OperationKey]
	operation.Status, operation.ExternalID = task.OperationSucceeded, request.OperationID
	operation.Result = `{"exit_code":0,"stdout":"removed","stderr":"","stdout_truncated":false,"stderr_truncated":false,"timed_out":false}`
	fixture.store.operations[request.OperationKey], fixture.store.operation = operation, operation
	fixture.store.mu.Unlock()

	privateView := filepath.Join(fixture.workspaceRoot, ".morde-task-views", request.Task.ID,
		testTaskWorkspaceViewID(request.Task, request.WorkspaceID, preparation.BindingVersion), "workspace")
	if err := os.Remove(filepath.Join(privateView, "obsolete.txt")); err != nil {
		t.Fatalf("remove file in the executing Task view: %v", err)
	}
	inputs := []ModelInput{
		{Type: "function_call", CallID: request.Call.CallID, Name: request.Call.Name, Arguments: string(request.Arguments)},
		{Type: "function_call_output", CallID: request.Call.CallID, Output: shellResult.Output},
	}
	verified, err := fixture.executor.VerifyTaskWorkspaceOutput(ctx, fixture.store.details.Task, "s1234567", inputs, request.Fence)
	if err != nil || verified.Status != AgentVerified {
		t.Fatalf("deletion-only Task candidate was not fixed: status=%s summary=%q err=%v", verified.Status, verified.Summary, err)
	}
	receipt, err := fixture.executor.workspaces.FindTaskWorkspacePublishReceipt(ctx, fixture.store.details.Task.OwnerID,
		fixture.store.details.Task.ID, fixture.store.details.Task.WorkspaceID, taskWorkspacePublishOperationKey("s1234567", "w1234567"))
	if err != nil || receipt.State != TaskWorkspacePublishSucceeded || receipt.PublishedRevision <= receipt.BaseRevision {
		t.Fatalf("deletion-only candidate has no durable Workspace revision: receipt=%+v err=%v", receipt, err)
	}
	snapshot, err := fixture.executor.workspaces.ReadTaskWorkspaceRevision(ctx, fixture.store.details.Task, receipt.PublishedRevision)
	if err != nil || len(snapshot.Files) != 0 {
		t.Fatalf("deletion-only candidate could not be recovered from its fixed revision: snapshot=%+v err=%v", snapshot, err)
	}
}
