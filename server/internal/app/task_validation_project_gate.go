package app

import (
	"context"
	"encoding/hex"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/runtimeclient"
)

// projectGatePlanScope only selects the supported, whole-directory checks.
// Other checks retain ordinary shell behavior and cannot produce this receipt.
func projectGatePlanScope(check *task.PlanVerificationCheck) (kind, cwd string, ok bool) {
	if check == nil || check.ScopeMode != task.PlanVerificationScopeFullSuite || len(check.Selectors) != 0 || len(check.CoveragePaths) != 1 {
		return "", "", false
	}
	cwd = check.WorkingDirectory
	if cwd == "" {
		cwd = "."
	}
	if check.CoveragePaths[0] != cwd {
		return "", "", false
	}
	switch {
	case check.Kind == task.PlanVerificationCheckBuild && check.Command == "go build ./...":
		return "build", cwd, true
	case check.Kind == task.PlanVerificationCheckTypecheck && check.Command == "npm run typecheck":
		return "typecheck", cwd, true
	case check.Kind == task.PlanVerificationCheckLint && cwd == "server" && check.Command == "make lint":
		return "lint", cwd, true
	default:
		return "", "", false
	}
}

func projectGateSelected(ctx context.Context, toolName, taskID string) bool {
	activity, ok := cloudDSHToolActivityFromContext(ctx)
	if !ok || toolName != runtimeToolShellExec || activity.current.ID != taskID {
		return false
	}
	_, _, selected := projectGatePlanScope(activity.verificationCheck)
	return selected
}

// candidateProjectGateCheckRequest fixes the authorized Runtime view before
// dispatch. A missing or changed view cannot be replaced with an ordinary
// shell exit code as gate evidence.
func candidateProjectGateCheckRequest(ctx context.Context, current task.Task, preparation AgentToolPreparation,
	session *RuntimeSession, viewID string, checkpoint int64, parentOperationID, kind, cwd string) *runtimeclient.ProjectGateCheck {
	if session == nil || current.CurrentRevision == nil || current.InputRevision == nil || current.WorkspaceCheckpointRevision == nil ||
		len(current.ContextDigest) != 32 || current.WorkspaceID == "" || preparation.WorkspaceID != current.WorkspaceID ||
		preparation.BindingVersion < 1 || checkpoint != *current.WorkspaceCheckpointRevision || !taskWorkspaceViewIDPattern.MatchString(viewID) ||
		!domain.ValidOperationID(parentOperationID) {
		return nil
	}
	page, err := session.taskWorkspaceGateSnapshot(ctx, current, preparation.BindingVersion, viewID)
	if err != nil || page.HostFence != session.Fence || page.TaskID != current.ID || page.WorkspaceID != current.WorkspaceID ||
		page.BindingVersion != preparation.BindingVersion || page.InputRevision != *current.InputRevision ||
		page.WorkspaceCheckpointRevision != checkpoint || page.InputManifestSHA256 != hex.EncodeToString(current.ContextDigest) ||
		page.ViewID != viewID || !validSyncDigest(page.WorkspaceSnapshotSHA256) {
		return nil
	}
	return &runtimeclient.ProjectGateCheck{Version: 2, Kind: kind, Phase: "preflight",
		ParentOperationID: parentOperationID, WorkingDirectory: cwd,
		WorkspaceSnapshotSHA256: page.WorkspaceSnapshotSHA256}
}
