package app

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
	"morde/server/internal/runtimeclient"
)

// initialIssueBaselineGoTestView returns the current pinned source view only
// for the first-checkpoint typed Go test path. A later candidate run uses the
// normal mutable Workspace view, so the two receipts retain distinct roles.
func (e *RuntimeToolExecutor) initialIssueBaselineGoTestView(ctx context.Context, current task.Task,
	request AgentToolRequest, workspaceID string) (*TaskGitHubIssueBaselineWorkspaceView, error) {
	activity, hasActivity := cloudDSHToolActivityFromContext(ctx)
	if e == nil || e.store == nil || !hasActivity || activity.current.ID != current.ID || activity.verificationCheck == nil ||
		activity.verificationPlanRevision < 1 || activity.verificationStepID == "" || request.Call.Name != runtimeToolShellExec ||
		activity.verificationCheck.Kind != task.PlanVerificationCheckTest || current.CurrentRevision == nil ||
		current.InputRevision == nil || current.WorkspaceCheckpointRevision == nil ||
		*current.InputRevision != *current.WorkspaceCheckpointRevision || current.WorkspaceID != workspaceID ||
		len(current.ContextDigest) != 32 {
		return nil, nil
	}
	var shell struct {
		WorkspaceID string `json:"workspace_id"`
		Command     string `json:"command"`
		CWD         string `json:"cwd"`
		Timeout     int64  `json:"timeout"`
	}
	if decodeStrictRuntimeResult([]byte(request.Arguments), &shell) != nil || shell.WorkspaceID != workspaceID ||
		shell.Command != activity.verificationCheck.Command || shell.CWD != "" || !taskValidationGoRunnerCommand(shell.Command) {
		return nil, nil
	}
	reader, ok := e.store.(TaskGitHubIssueBaselineCurrentReader)
	if !ok {
		return nil, nil
	}
	stored, err := reader.ReadCurrentTaskGitHubIssueBaseline(ctx, current.OwnerID, current.ID, *current.CurrentRevision)
	if err != nil {
		if domain.CodeOf(err) == domain.CodeNotFound {
			return nil, nil
		}
		return nil, err
	}
	evidence := stored.Evidence
	view := evidence.BaselineView
	if !stored.Current || !evidence.MatchesSourceContent || !evidence.WorkspaceCopyObserved || view == nil || !view.ReadOnly ||
		evidence.TaskID != current.ID || evidence.OwnerID != current.OwnerID || evidence.TaskRevision != *current.CurrentRevision ||
		evidence.WorkspaceID != current.WorkspaceID || evidence.InputRevision != *current.InputRevision ||
		evidence.CheckpointRevision != *current.InputRevision || evidence.WorkspaceCopyRevision != *current.InputRevision ||
		len(evidence.WorkspaceInputSHA256) != 32 || hex.EncodeToString(evidence.WorkspaceInputSHA256) != hex.EncodeToString(current.ContextDigest) ||
		!taskWorkspaceViewIDPattern.MatchString(view.SourceViewID) || !taskWorkspaceViewIDPattern.MatchString(view.ViewID) ||
		view.SourceViewID == view.ViewID || !validSyncDigest(view.SourceSnapshotSHA256) || !validSyncDigest(view.SnapshotSHA256) ||
		!validSyncDigest(view.PairingReceiptSHA256) || len(evidence.ReceiptSHA256) != 32 {
		return nil, nil
	}
	return view, nil
}

func taskValidationGoRunnerCommand(command string) bool {
	if command == "go test ./..." {
		return true
	}
	if _, _, ok := taskValidationTargetedGoTestCommandIdentity(command); ok {
		return true
	}
	fields := strings.Fields(command)
	if len(fields) != 4 || strings.Join(fields, " ") != command || fields[0] != "go" || fields[1] != "test" ||
		!strings.HasPrefix(fields[2], "-run=^") || !strings.HasSuffix(fields[2], "$") || !isDirectTestCommand(command) {
		return false
	}
	return true
}

// PinTaskWorkspaceBaselineView creates a Runtime-owned, read-only copy of the
// Task's exact initial private view. It is used only after the B01 comparator
// proves that this input snapshot matches the fixed Git source.
func (e *RuntimeToolExecutor) PinTaskWorkspaceBaselineView(ctx context.Context, claimed task.Task,
	inputManifestSHA256, pairingReceiptSHA256 string) (runtimeclient.PinTaskWorkspaceBaselineViewResponse, error) {
	if ctx == nil || e == nil || !domain.ValidTaskID(claimed.ID) || !domain.ValidWorkspaceID(claimed.WorkspaceID) ||
		!validSyncDigest(inputManifestSHA256) || !validSyncDigest(pairingReceiptSHA256) {
		return runtimeclient.PinTaskWorkspaceBaselineViewResponse{}, domain.InvalidArgument("task_workspace_baseline", "Task baseline view identity is invalid")
	}
	current, err := e.currentTask(ctx, claimed)
	if err != nil {
		return runtimeclient.PinTaskWorkspaceBaselineViewResponse{}, err
	}
	if current.Status != task.StatusRunning || current.HostID == "" || current.WorkspaceID != claimed.WorkspaceID ||
		current.InputRevision == nil || current.WorkspaceCheckpointRevision == nil ||
		*current.InputRevision < 0 || *current.WorkspaceCheckpointRevision != *current.InputRevision ||
		len(current.ContextDigest) != 32 || hex.EncodeToString(current.ContextDigest) != inputManifestSHA256 {
		return runtimeclient.PinTaskWorkspaceBaselineViewResponse{}, domain.NewError(domain.CodeWorkspaceConflict,
			"Task Workspace is no longer at its verified Issue baseline input")
	}
	if err := e.authorize(ctx, current, identity.ScopeComputerObserve); err != nil {
		return runtimeclient.PinTaskWorkspaceBaselineViewResponse{}, err
	}
	fence, err := e.readFence(ctx, current, nil)
	if err != nil {
		return runtimeclient.PinTaskWorkspaceBaselineViewResponse{}, err
	}
	session, err := e.connect(ctx, current, fence)
	if err != nil {
		return runtimeclient.PinTaskWorkspaceBaselineViewResponse{}, err
	}
	defer session.Close()

	bindingVersion, sourceViewID, err := session.SetTaskWorkspaceView(ctx, current, current.WorkspaceID, 0)
	if err != nil {
		return runtimeclient.PinTaskWorkspaceBaselineViewResponse{}, fmt.Errorf("prepare Task source view for Issue baseline pin: %w", err)
	}
	page, err := session.TaskWorkspaceManifestPage(ctx, current, bindingVersion, sourceViewID, "", "", 1)
	if err != nil {
		return runtimeclient.PinTaskWorkspaceBaselineViewResponse{}, fmt.Errorf("read Task source view before Issue baseline pin: %w", err)
	}
	if page.HostID != session.Fence.HostID || page.RuntimeGeneration != session.Fence.RuntimeGeneration ||
		page.RuntimeInstanceID != session.Fence.RuntimeInstanceID || page.ControlVersion != session.Fence.ControlVersion ||
		page.TaskID != current.ID || page.WorkspaceID != current.WorkspaceID || page.BindingVersion != bindingVersion ||
		page.InputRevision != *current.InputRevision || page.WorkspaceCheckpointRevision != *current.WorkspaceCheckpointRevision ||
		page.InputManifestSHA256 != inputManifestSHA256 || page.ManifestSHA256 != inputManifestSHA256 ||
		page.ViewID != sourceViewID || !validSyncDigest(page.WorkspaceSnapshotSHA256) {
		return runtimeclient.PinTaskWorkspaceBaselineViewResponse{}, domain.NewError(domain.CodeWorkspaceConflict,
			"Task source view no longer matches the verified Issue baseline input")
	}
	return session.PinTaskWorkspaceBaselineView(ctx, current, bindingVersion, sourceViewID,
		page.WorkspaceSnapshotSHA256, pairingReceiptSHA256)
}

// PinTaskWorkspaceBaselineView asks the current fenced Runtime to snapshot the
// exact candidate view under a separate, read-only view identity.
func (s *RuntimeSession) PinTaskWorkspaceBaselineView(ctx context.Context, current task.Task, bindingVersion int64,
	sourceViewID, sourceSnapshotSHA256, pairingReceiptSHA256 string) (runtimeclient.PinTaskWorkspaceBaselineViewResponse, error) {
	if ctx == nil || s == nil || s.client == nil || !s.Supports("workspace.task_view") ||
		!domain.ValidTaskID(current.ID) || current.HostID != s.Fence.HostID || !domain.ValidWorkspaceID(current.WorkspaceID) ||
		bindingVersion < 1 || current.InputRevision == nil || current.WorkspaceCheckpointRevision == nil ||
		*current.InputRevision < 0 || *current.WorkspaceCheckpointRevision != *current.InputRevision ||
		len(current.ContextDigest) != 32 || !taskWorkspaceViewIDPattern.MatchString(sourceViewID) ||
		!validSyncDigest(sourceSnapshotSHA256) || !validSyncDigest(pairingReceiptSHA256) {
		return runtimeclient.PinTaskWorkspaceBaselineViewResponse{}, domain.NewError(domain.CodeWorkspaceConflict,
			"Task Workspace baseline pin request is invalid")
	}
	inputManifestSHA256 := hex.EncodeToString(current.ContextDigest)
	response, err := s.client.PinTaskWorkspaceBaselineView(ctx, current.ID, runtimeclient.PinTaskWorkspaceBaselineViewRequest{
		HostFence: s.Fence, TaskID: current.ID, WorkspaceID: current.WorkspaceID, BindingVersion: bindingVersion,
		InputRevision: *current.InputRevision, WorkspaceCheckpointRevision: *current.WorkspaceCheckpointRevision,
		InputManifestSHA256: inputManifestSHA256, SourceViewID: sourceViewID,
		SourceSnapshotSHA256: sourceSnapshotSHA256, PairingReceiptSHA256: pairingReceiptSHA256,
	})
	if err != nil {
		return runtimeclient.PinTaskWorkspaceBaselineViewResponse{}, err
	}
	if response.HostFence != s.Fence || response.TaskID != current.ID || response.WorkspaceID != current.WorkspaceID ||
		response.BindingVersion != bindingVersion || response.InputRevision != *current.InputRevision ||
		response.WorkspaceCheckpointRevision != *current.WorkspaceCheckpointRevision ||
		response.InputManifestSHA256 != inputManifestSHA256 || response.SourceViewID != sourceViewID ||
		response.SourceSnapshotSHA256 != sourceSnapshotSHA256 || response.PairingReceiptSHA256 != pairingReceiptSHA256 ||
		response.BaselineViewID == sourceViewID || !taskWorkspaceViewIDPattern.MatchString(response.BaselineViewID) ||
		!validSyncDigest(response.BaselineSnapshotSHA256) || !response.ReadOnly {
		return runtimeclient.PinTaskWorkspaceBaselineViewResponse{}, domain.NewError(domain.CodeWorkspaceConflict,
			"Runtime did not confirm the exact read-only Issue baseline view")
	}
	return response, nil
}
