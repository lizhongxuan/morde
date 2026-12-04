package app

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"morde/server/internal/domain"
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
	plan := briefPlan(1, true)
	plan.FixPlan = &task.FixPlan{ChangedFiles: []string{"obsolete.txt"}}
	fixture.store.details.Plan = plan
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
	if verified.WorkspaceReceipt == nil || verified.WorkspaceReceipt.WorkspaceID != receipt.WorkspaceID ||
		verified.WorkspaceReceipt.PublishedRevision != receipt.PublishedRevision || verified.WorkspaceReceipt.ManifestSHA256 != receipt.ManifestSHA256 ||
		len(verified.Artifacts) != 0 {
		t.Fatalf("verified deletion result did not retain its durable receipt without fabricating an artifact: %+v", verified)
	}
	snapshot, err := fixture.executor.workspaces.ReadTaskWorkspaceRevision(ctx, fixture.store.details.Task, receipt.PublishedRevision)
	if err != nil || len(snapshot.Files) != 0 || snapshot.ManifestSHA256 != receipt.ManifestSHA256 {
		t.Fatalf("deletion-only candidate could not be recovered from its fixed revision: snapshot=%+v err=%v", snapshot, err)
	}
	if err := os.WriteFile(filepath.Join(privateView, "later.txt"), []byte("later edit"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A real publish advances the stored Task checkpoint before a retry.
	publishedRevision := receipt.PublishedRevision
	fixture.store.details.Task.WorkspaceCheckpointRevision = &publishedRevision
	replayed, err := fixture.executor.VerifyTaskWorkspaceOutput(ctx, fixture.store.details.Task, "s1234567", inputs, request.Fence)
	if err != nil || replayed.Status != AgentVerified || replayed.WorkspaceReceipt == nil ||
		replayed.WorkspaceReceipt.ManifestSHA256 != receipt.ManifestSHA256 || replayed.WorkspaceReceipt.PublishedRevision != receipt.PublishedRevision {
		t.Fatalf("receipt replay did not recover the original fixed candidate after a live edit: %+v err=%v", replayed, err)
	}
	store.snapshots[receipt.PublishedRevision] = []workspace.File{syncServiceFile("unexpected.txt", []byte("changed"))}
	replayed, err = fixture.executor.VerifyTaskWorkspaceOutput(ctx, fixture.store.details.Task, "s1234567", inputs, request.Fence)
	if err != nil || replayed.Status == AgentVerified || replayed.WorkspaceReceipt != nil {
		t.Fatalf("receipt replay accepted a modified committed manifest: %+v err=%v", replayed, err)
	}
	store.snapshots[receipt.PublishedRevision] = []workspace.File{}
	fence, err := fixture.executor.readFence(ctx, request.Task, nil)
	if err != nil {
		t.Fatal(err)
	}
	session, err := fixture.executor.connect(ctx, request.Task, fence)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	unavailable := &todo02UnavailableOutputAfterPublish{TaskWorkspaceAccess: fixture.executor.workspaces}
	fixture.executor.workspaces = unavailable
	group := runtimeFileEvidenceGroup{workspaceID: request.WorkspaceID, bindingVersion: preparation.BindingVersion,
		viewID: testTaskWorkspaceViewID(request.Task, request.WorkspaceID, preparation.BindingVersion)}
	recovered, err := fixture.executor.publishWorkspaceArtifacts(ctx, session, request.Task, fence, "s1234567", group,
		AgentVerificationResult{Status: AgentVerified})
	if err != nil || recovered.Status != AgentVerified || recovered.WorkspaceReceipt == nil ||
		recovered.WorkspaceReceipt.ManifestSHA256 != receipt.ManifestSHA256 || unavailable.findCalls < 2 {
		t.Fatalf("racing completed receipt was lost when the private output disappeared: result=%+v findCalls=%d err=%v",
			recovered, unavailable.findCalls, err)
	}

	// A Task that published with the previous version can restart with a running
	// verification step that predates revision-bound neutral steps. Its
	// successful receipt is keyed by that original step ID.
	fixture.executor.workspaces = unavailable.TaskWorkspaceAccess
	current := fixture.store.details.Task
	setCloudDSHCompletionFence(&current)
	current.FileDeliveryIntent = task.FileDeliveryRequired
	fixture.store.details.Task = current
	fixture.store.details.Steps = []task.Step{{ID: "s1234567", TaskID: current.ID, Sequence: 1,
		Kind: "verification", Status: task.StepRunning, Title: "Verify cloud task output"}}
	brokerStore := &cloudDSHBrokerTaskStore{runtimeToolTaskStore: fixture.store}
	fixture.executor.store = brokerStore
	broker, err := NewCloudDSHToolBroker(brokerStore, fixture.executor, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.Complete(ctx, current, cloudDSHCompletionFor(current, "已删除旧文件。", inputs)); err != nil {
		t.Fatalf("recover pre-upgrade verification: %v", err)
	}
	if brokerStore.details.Task.Status != task.StatusCompleted || brokerStore.details.Task.CurrentStep != "s1234567" {
		t.Fatalf("legacy verification did not recover its successful publication receipt: task=%+v steps=%+v",
			brokerStore.details.Task, brokerStore.details.Steps)
	}
	if len(brokerStore.details.Steps) != 1 || brokerStore.details.Steps[0].TaskRevision == nil ||
		*brokerStore.details.Steps[0].TaskRevision != *current.CurrentRevision {
		t.Fatalf("recovered legacy verification was not bound to the initial revision: %+v", brokerStore.details.Steps)
	}
}

func TestTODO02LegacyVerificationCannotCrossTaskRevisions(t *testing.T) {
	revision := int64(1)
	current := task.Task{ID: "q1234567", CurrentRevision: &revision}
	legacy := task.Step{ID: "s1234567", TaskID: current.ID, Sequence: 1, Kind: "verification",
		Status: task.StepRunning, Title: "Verify cloud task output"}
	step, err := cloudDSHCompletionVerificationStep(current, []task.Step{legacy})
	if err != nil || step.ID == legacy.ID || step.TaskRevision == nil || *step.TaskRevision != revision {
		t.Fatalf("a revision-unbound legacy step was reused after revision 0: %+v err=%v", step, err)
	}
}

type todo02UnavailableOutputAfterPublish struct {
	TaskWorkspaceAccess
	findCalls int
}

func (s *todo02UnavailableOutputAfterPublish) FindTaskWorkspacePublishReceipt(ctx context.Context, ownerID, taskID, workspaceID, operationKey string) (TaskWorkspacePublishReceipt, error) {
	s.findCalls++
	if s.findCalls == 1 {
		return TaskWorkspacePublishReceipt{}, domain.NewError(domain.CodeNotFound, "receipt was not yet visible")
	}
	return s.TaskWorkspaceAccess.FindTaskWorkspacePublishReceipt(ctx, ownerID, taskID, workspaceID, operationKey)
}

func (s *todo02UnavailableOutputAfterPublish) ReadTaskWorkspaceOutput(context.Context, TaskWorkspaceRuntimeSource, task.Task, int64, string) (TaskWorkspaceSnapshot, error) {
	return TaskWorkspaceSnapshot{}, errors.New("the temporary Task output is unavailable")
}

func TestTODO02RuntimeRejectsUnchangedCandidate(t *testing.T) {
	ctx := context.Background()
	fixture := newRuntimeToolExecutorFixture(t, []runtimeToolHandlerSpec{{
		capability: "shell.exec", action: "run",
		result: `{"exit_code":0,"stdout":"done","stderr":"","stdout_truncated":false,"stderr_truncated":false,"timed_out":false}`,
	}})
	request, preparation := fixture.prepared(runtimeToolShellExec, `{"command":"true"}`, identity.ScopeComputerOperate)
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
	operation.Result = `{"exit_code":0,"stdout":"done","stderr":"","stdout_truncated":false,"stderr_truncated":false,"timed_out":false}`
	fixture.store.operations[request.OperationKey], fixture.store.operation = operation, operation
	fixture.store.mu.Unlock()
	inputs := []ModelInput{
		{Type: "function_call", CallID: request.Call.CallID, Name: request.Call.Name, Arguments: string(request.Arguments)},
		{Type: "function_call_output", CallID: request.Call.CallID, Output: shellResult.Output},
	}
	result, err := fixture.executor.VerifyTaskWorkspaceOutput(ctx, fixture.store.details.Task, "s1234567", inputs, request.Fence)
	if err != nil || result.Status != AgentNotVerified || result.WorkspaceReceipt != nil {
		t.Fatalf("unchanged Task Workspace was accepted as a new candidate: %+v err=%v", result, err)
	}
	store := fixture.executor.workspaces.(*WorkspaceSyncService).store.(*syncServiceStore)
	if len(store.taskWorkspacePublishReceipts) != 0 {
		t.Fatal("unchanged Task Workspace reserved a publication")
	}
}

func TestTODO02WorkspaceDeletionChecksPathsAndDirectoryExistence(t *testing.T) {
	file := syncServiceFile("dir/result.txt", []byte("result"))
	secret := syncServiceFile("private/.env", []byte("secret"))
	tests := []struct {
		name      string
		base      TaskWorkspaceSnapshot
		output    runtimeTaskWorkspaceOutput
		deleted   bool
		wantError bool
	}{
		{name: "unchanged file", base: TaskWorkspaceSnapshot{Files: []workspace.File{file}},
			output: runtimeTaskWorkspaceOutput{files: []workspace.File{file}}},
		{name: "removed file", base: TaskWorkspaceSnapshot{Files: []workspace.File{file}}, deleted: true},
		{name: "removed empty directory", base: TaskWorkspaceSnapshot{EmptyDirectories: []string{"dir"}}, deleted: true},
		{name: "empty directory now contains a file", base: TaskWorkspaceSnapshot{EmptyDirectories: []string{"dir"}},
			output: runtimeTaskWorkspaceOutput{files: []workspace.File{file}}},
		{name: "sensitive file deletion", base: TaskWorkspaceSnapshot{Files: []workspace.File{secret}}, wantError: true},
		{name: "sensitive directory deletion", base: TaskWorkspaceSnapshot{EmptyDirectories: []string{".ssh"}}, wantError: true},
		{name: "untouched sensitive file", base: TaskWorkspaceSnapshot{Files: []workspace.File{secret}},
			output: runtimeTaskWorkspaceOutput{files: []workspace.File{secret}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			port := &recordingTaskWorkspacePort{snapshot: test.base}
			executor := &RuntimeToolExecutor{workspaces: port}
			current := task.Task{ID: "q1234567", WorkspaceID: "w1234567"}
			deleted, err := executor.workspaceOutputHasDeletions(context.Background(), current, 0, test.output)
			if deleted != test.deleted || (err != nil) != test.wantError {
				t.Fatalf("deletion check = %t, %v; want deleted=%t error=%t", deleted, err, test.deleted, test.wantError)
			}
		})
	}
}

// The hostless Workspace patch already commits its complete revision. Task
// completion must retain that real deletion result without inventing a file.
func TestTODO02HostlessCompletionAcceptsCommittedDeletionOnlyCandidate(t *testing.T) {
	ctx := context.Background()
	_, store, broker, workspaceStore, current := newCloudDSHT08WorkspaceBroker(t)
	removed := syncServiceFile("obsolete.txt", []byte("obsolete"))
	workspaceStore.snapshots[0] = []workspace.File{removed}
	baseManifest, err := workspace.ManifestTreeWithMetadataSHA256([]workspace.File{removed}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	current.ContextDigest, err = hex.DecodeString(baseManifest)
	if err != nil {
		t.Fatal(err)
	}
	broker.workspaceTools.workspaces.blocks.(*syncBlockMemory).data[removed.SHA256] = []byte("obsolete")
	current.FileDeliveryIntent = task.FileDeliveryRequired
	setCloudDSHCompletionFence(&current)
	store.details.Task = current

	call := workspaceToolCall(t, cloudDSHWorkspaceWriteToolName, "delete-obsolete", cloudDSHWorkspaceWriteArguments{
		ExpectedRevision: 0,
		Operations:       []cloudDSHWorkspacePatchOperation{{Action: "delete", Path: removed.Path, ExpectedSHA256: removed.SHA256}},
	})
	result, err := broker.workspaceTools.execute(ctx, current, call, approvedWorkspaceWriteForTest(t, current, call), false, nil)
	if err != nil || result.Status != AgentToolSucceeded || workspaceStore.workspace.Revision != 1 ||
		workspaceStore.commits != 1 || len(workspaceStore.snapshots[1]) != 0 {
		t.Fatalf("approved delete did not commit the exact candidate: result=%+v revision=%d commits=%d err=%v",
			result, workspaceStore.workspace.Revision, workspaceStore.commits, err)
	}
	checkpoint := int64(1)
	current.WorkspaceCheckpointRevision = &checkpoint
	store.details.Task = current
	inputs := []ModelInput{
		{Type: "function_call", CallID: call.CallID, Name: call.Name, Arguments: call.Arguments},
		{Type: "function_call_output", CallID: call.CallID, Output: result.Output},
	}
	capture := &cloudDSHArtifactCaptureStore{cloudDSHBrokerTaskStore: store}
	broker.store = capture
	if err := broker.Complete(ctx, current, cloudDSHCompletionFor(current, "已删除旧文件。", inputs)); err != nil {
		t.Fatalf("complete deletion-only Task: %v", err)
	}
	if capture.progress.Status != task.StatusCompleted || len(capture.progress.Artifacts) != 0 {
		t.Fatalf("deletion-only candidate not completed, or invented a file artifact: status=%s artifacts=%+v",
			capture.progress.Status, capture.progress.Artifacts)
	}
}

func TestTODO02RuntimeBlocksOutOfScopeSnapshotBeforePublish(t *testing.T) {
	for _, change := range []string{"delete", "add", "modify"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			fixture := newRuntimeToolExecutorFixture(t, []runtimeToolHandlerSpec{{
				capability: "shell.exec", action: "run",
				result: `{"exit_code":0,"stdout":"done","stderr":"","stdout_truncated":false,"stderr_truncated":false,"timed_out":false}`,
			}})
			root := filepath.Join(fixture.workspaceRoot, fixture.store.details.Task.WorkspaceID)
			content := []byte("original")
			filePath := filepath.Join(root, "outside.txt")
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
			file := syncServiceFile("outside.txt", content)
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
			plan := briefPlan(1, true)
			plan.FixPlan = &task.FixPlan{ChangedFiles: []string{"in-scope.txt"}}
			fixture.store.details.Plan = plan
			store := fixture.executor.workspaces.(*WorkspaceSyncService).store.(*syncServiceStore)
			store.snapshots[0], store.directorySnapshots[0] = []workspace.File{file}, directories
			fixture.workspaceBlocks.data[file.SHA256] = content
			request, preparation := fixture.prepared(runtimeToolShellExec, `{"command":"change output"}`, identity.ScopeComputerOperate)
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
			operation.Result = `{"exit_code":0,"stdout":"done","stderr":"","stdout_truncated":false,"stderr_truncated":false,"timed_out":false}`
			fixture.store.operations[request.OperationKey], fixture.store.operation = operation, operation
			fixture.store.mu.Unlock()
			privateView := filepath.Join(fixture.workspaceRoot, ".morde-task-views", request.Task.ID,
				testTaskWorkspaceViewID(request.Task, request.WorkspaceID, preparation.BindingVersion), "workspace")
			switch change {
			case "delete":
				err = os.Remove(filepath.Join(privateView, "outside.txt"))
			case "add":
				err = os.WriteFile(filepath.Join(privateView, "added-outside.txt"), []byte("added"), 0o600)
			case "modify":
				err = os.WriteFile(filepath.Join(privateView, "outside.txt"), []byte("changed"), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			inputs := []ModelInput{
				{Type: "function_call", CallID: request.Call.CallID, Name: request.Call.Name, Arguments: string(request.Arguments)},
				{Type: "function_call_output", CallID: request.Call.CallID, Output: shellResult.Output},
			}
			verified, err := fixture.executor.VerifyTaskWorkspaceOutput(ctx, fixture.store.details.Task, "s1234567", inputs, request.Fence)
			if err != nil || verified.Status == AgentVerified || verified.WaitingReason != "minimal_diff_violation" ||
				store.workspace.Revision != 0 || len(store.taskWorkspacePublishReceipts) != 0 {
				t.Fatalf("out-of-scope %s was not blocked before publication: result=%+v revision=%d receipts=%d err=%v",
					change, verified, store.workspace.Revision, len(store.taskWorkspacePublishReceipts), err)
			}
			if !strings.Contains(verified.Summary, "计划范围") || strings.Contains(verified.Summary, "fix_plan") {
				t.Fatalf("scope explanation is not understandable to the user: %q", verified.Summary)
			}
		})
	}
}

func TestTODO02RuntimeScopeComparesOriginalInputAfterEarlierPublish(t *testing.T) {
	fixture := newRuntimeToolExecutorFixture(t, nil)
	store := fixture.executor.workspaces.(*WorkspaceSyncService).store.(*syncServiceStore)
	removed := syncServiceFile("outside.txt", []byte("original"))
	store.snapshots[0], store.snapshots[1] = []workspace.File{removed}, []workspace.File{}
	store.directorySnapshots[0], store.emptyDirectorySnapshots[0] = nil, nil
	manifest, err := workspace.ManifestTreeWithMetadataSHA256([]workspace.File{removed}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	fixture.store.details.Task.ContextDigest, err = hex.DecodeString(manifest)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := int64(1)
	fixture.store.details.Task.WorkspaceCheckpointRevision = &checkpoint
	plan := briefPlan(1, true)
	plan.FixPlan = &task.FixPlan{ChangedFiles: []string{"in-scope.txt"}}
	fixture.store.details.Plan = plan
	output := runtimeTaskWorkspaceOutput{files: []workspace.File{syncServiceFile("in-scope.txt", []byte("allowed"))}}
	result := fixture.executor.verifyWorkspaceOutputScope(context.Background(), fixture.store.details.Task, output)
	if result.Status != AgentVerifyUnknown || result.WaitingReason != "minimal_diff_violation" {
		t.Fatalf("scope ignored a deletion before the latest checkpoint: %+v", result)
	}
}

func TestTODO02HostlessCompletionBlocksDeletionOutsideUpdatedPlan(t *testing.T) {
	ctx := context.Background()
	_, store, broker, workspaceStore, current := newCloudDSHT08WorkspaceBroker(t)
	removed := syncServiceFile("outside.txt", []byte("obsolete"))
	workspaceStore.snapshots[0] = []workspace.File{removed}
	manifest, err := workspace.ManifestTreeWithMetadataSHA256([]workspace.File{removed}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	current.ContextDigest, err = hex.DecodeString(manifest)
	if err != nil {
		t.Fatal(err)
	}
	broker.workspaceTools.workspaces.blocks.(*syncBlockMemory).data[removed.SHA256] = []byte("obsolete")
	current.FileDeliveryIntent = task.FileDeliveryRequired
	setCloudDSHCompletionFence(&current)
	store.details.Task = current
	call := workspaceToolCall(t, cloudDSHWorkspaceWriteToolName, "delete-outside", cloudDSHWorkspaceWriteArguments{
		ExpectedRevision: 0, Operations: []cloudDSHWorkspacePatchOperation{{Action: "delete", Path: removed.Path, ExpectedSHA256: removed.SHA256}},
	})
	result, err := broker.workspaceTools.execute(ctx, current, call, approvedWorkspaceWriteForTest(t, current, call), false, nil)
	if err != nil || result.Status != AgentToolSucceeded {
		t.Fatalf("delete before plan update = %#v, %v", result, err)
	}
	checkpoint := int64(1)
	current.WorkspaceCheckpointRevision = &checkpoint
	store.details.Task = current
	plan := briefPlan(1, true)
	plan.FixPlan = &task.FixPlan{ChangedFiles: []string{"in-scope.txt"}}
	store.details.Plan = plan
	inputs := []ModelInput{
		{Type: "function_call", CallID: call.CallID, Name: call.Name, Arguments: call.Arguments},
		{Type: "function_call_output", CallID: call.CallID, Output: result.Output},
	}
	capture := &cloudDSHArtifactCaptureStore{cloudDSHBrokerTaskStore: store}
	broker.store = capture
	if err := broker.Complete(ctx, current, cloudDSHCompletionFor(current, "已删除旧文件。", inputs)); err != nil {
		t.Fatal(err)
	}
	if capture.progress.Status != task.StatusWaitingUser || capture.progress.WaitingReason != "minimal_diff_violation" || len(capture.progress.Artifacts) != 0 {
		t.Fatalf("out-of-scope deletion delivered after plan update: status=%s reason=%s artifacts=%+v",
			capture.progress.Status, capture.progress.WaitingReason, capture.progress.Artifacts)
	}
	if len(capture.progress.Steps) != 1 || !strings.Contains(capture.progress.Steps[0].Summary, "outside.txt") ||
		strings.Contains(capture.progress.Steps[0].Summary, "fix_plan") {
		t.Fatalf("scope explanation did not show a readable affected path: %+v", capture.progress.Steps)
	}
	step := capture.progress.Steps[0]
	if step.Kind != "verification" || current.CurrentRevision == nil || step.TaskRevision == nil || *step.TaskRevision != *current.CurrentRevision ||
		capture.progress.CurrentStep != step.ID {
		t.Fatalf("scope wait is not a verification step bound to its current Task revision: %+v", capture.progress)
	}
}

func TestTODO02HostlessCompletionBlocksEarlierOutOfScopeDeletion(t *testing.T) {
	ctx := context.Background()
	_, store, broker, workspaceStore, current := newCloudDSHT08WorkspaceBroker(t)
	removed := syncServiceFile("outside.txt", []byte("obsolete"))
	workspaceStore.snapshots[0] = []workspace.File{removed}
	manifest, err := workspace.ManifestTreeWithMetadataSHA256([]workspace.File{removed}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	current.ContextDigest, err = hex.DecodeString(manifest)
	if err != nil {
		t.Fatal(err)
	}
	broker.workspaceTools.workspaces.blocks.(*syncBlockMemory).data[removed.SHA256] = []byte("obsolete")
	current.FileDeliveryIntent = task.FileDeliveryRequired
	setCloudDSHCompletionFence(&current)
	store.details.Task = current
	first := workspaceToolCall(t, cloudDSHWorkspaceWriteToolName, "delete-before-plan", cloudDSHWorkspaceWriteArguments{
		ExpectedRevision: 0, Operations: []cloudDSHWorkspacePatchOperation{{Action: "delete", Path: removed.Path, ExpectedSHA256: removed.SHA256}},
	})
	firstResult, err := broker.workspaceTools.execute(ctx, current, first, approvedWorkspaceWriteForTest(t, current, first), false, nil)
	if err != nil || firstResult.Status != AgentToolSucceeded {
		t.Fatalf("first delete = %#v, %v", firstResult, err)
	}
	checkpoint := int64(1)
	current.WorkspaceCheckpointRevision = &checkpoint
	store.details.Task = current
	second := workspaceToolCall(t, cloudDSHWorkspaceWriteToolName, "allowed-after-delete", cloudDSHWorkspaceWriteArguments{
		ExpectedRevision: 1, Path: "in-scope.txt", Content: "allowed",
	})
	secondResult, err := broker.workspaceTools.execute(ctx, current, second, approvedWorkspaceWriteForTest(t, current, second), false, nil)
	if err != nil || secondResult.Status != AgentToolSucceeded {
		t.Fatalf("second write = %#v, %v", secondResult, err)
	}
	checkpoint = 2
	current.WorkspaceCheckpointRevision = &checkpoint
	store.details.Task = current
	plan := briefPlan(1, true)
	plan.FixPlan = &task.FixPlan{ChangedFiles: []string{"in-scope.txt"}}
	store.details.Plan = plan
	inputs := []ModelInput{
		{Type: "function_call", CallID: first.CallID, Name: first.Name, Arguments: first.Arguments},
		{Type: "function_call_output", CallID: first.CallID, Output: firstResult.Output},
		{Type: "function_call", CallID: second.CallID, Name: second.Name, Arguments: second.Arguments},
		{Type: "function_call_output", CallID: second.CallID, Output: secondResult.Output},
	}
	capture := &cloudDSHArtifactCaptureStore{cloudDSHBrokerTaskStore: store}
	broker.store = capture
	if err := broker.Complete(ctx, current, cloudDSHCompletionFor(current, "完成。", inputs)); err != nil {
		t.Fatal(err)
	}
	if capture.progress.Status != task.StatusWaitingUser || capture.progress.WaitingReason != "minimal_diff_violation" {
		t.Fatalf("earlier out-of-scope deletion was ignored after another publish: status=%s reason=%s",
			capture.progress.Status, capture.progress.WaitingReason)
	}
}
