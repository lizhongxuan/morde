package runtimecore

import (
	"context"

	"morde-runtime/contract"
)

// taskWorkspaceGateSnapshot scans a fresh view without borrowing a publish
// fence. An existing publisher or operation wins; this short-lived guard never
// releases or overwrites another caller's publication state.
func (m *Manager) taskWorkspaceGateSnapshot(ctx context.Context, taskID string, request contract.TaskWorkspaceManifestRequest) (contract.TaskWorkspaceManifestResponse, error) {
	if request.ManifestSHA256 != "" || request.AfterPath != "" || request.Limit != 1 {
		return contract.TaskWorkspaceManifestResponse{}, ErrInvalidRequest
	}
	m.workspaceBindingMu.Lock()
	defer m.workspaceBindingMu.Unlock()
	m.mu.Lock()
	if err := m.readyLocked(); err != nil {
		m.mu.Unlock()
		return contract.TaskWorkspaceManifestResponse{}, err
	}
	binding, bindingOK := m.workspaceBindings[request.WorkspaceID]
	view, viewOK := m.taskWorkspaceViews[taskID]
	if !m.matchesCurrentFenceLocked(request.HostFence) || m.state.Mode != contract.ModeAI || m.workspaceBindingsUpdating ||
		m.taskWorkspaceAdvancing[taskID] || m.taskWorkspaceBaselinePinning[taskID] ||
		m.taskWorkspacePublishing[taskID].viewID != "" || m.taskWorkspaceDeleting[taskID] != "" || m.taskWorkspaceDeleted[taskID] != "" ||
		m.hasPendingTaskOperationLocked(taskID) || !bindingOK || binding.BindingVersion != request.BindingVersion ||
		binding.Directory != request.WorkspaceID || !viewOK || view.workspaceID != request.WorkspaceID ||
		view.bindingVersion != request.BindingVersion || view.inputRevision != request.InputRevision ||
		view.checkpointRevision != request.WorkspaceCheckpointRevision || view.manifestSHA256 != request.InputManifestSHA256 ||
		view.viewID != request.ViewID {
		m.mu.Unlock()
		return contract.TaskWorkspaceManifestResponse{}, ErrFenceRejected
	}
	m.taskWorkspaceAdvancing[taskID] = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.taskWorkspaceAdvancing, taskID)
		m.mu.Unlock()
	}()
	page, err := m.taskWorkspaceViewStore.ExportTaskWorkspaceManifestPage(ctx, request)
	if err != nil || page.TaskID != taskID || page.WorkspaceID != request.WorkspaceID ||
		page.BindingVersion != request.BindingVersion || page.InputRevision != request.InputRevision ||
		page.WorkspaceCheckpointRevision != request.WorkspaceCheckpointRevision || page.InputManifestSHA256 != request.InputManifestSHA256 ||
		page.ViewID != request.ViewID || !validLowerSHA256(page.ManifestSHA256) || !validLowerSHA256(page.WorkspaceSnapshotSHA256) ||
		len(page.Files) > request.Limit || len(page.NextCursor) > 4096 {
		return contract.TaskWorkspaceManifestResponse{}, ErrRuntimeStateUnavailable
	}
	m.mu.Lock()
	current := m.matchesCurrentFenceLocked(request.HostFence) && m.state.Mode == contract.ModeAI &&
		m.taskWorkspaceAdvancing[taskID] && !m.workspaceBindingsUpdating
	m.mu.Unlock()
	if !current {
		return contract.TaskWorkspaceManifestResponse{}, ErrFenceRejected
	}
	page.ProtocolVersion, page.HostFence = m.protocol, request.HostFence
	return page, nil
}
