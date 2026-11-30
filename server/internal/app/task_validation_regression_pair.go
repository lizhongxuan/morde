package app

import (
	"context"
	"encoding/hex"
	"strings"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/runtimeclient"
)

const TaskValidationRegressionPairG13Command = "go test -vet=off -run '^TestG13PublicLiteralBracketValue$' -count=1 -v ."

// candidateRegressionTestPairRequest authorizes a paired trusted Go run only
// after the candidate has advanced beyond the B01 input. The model supplies a
// command already bound to the current required plan check; this method adds
// the current Store-verified B01 pin and Runtime-measured candidate snapshot.
func (e *RuntimeToolExecutor) candidateRegressionTestPairRequest(ctx context.Context, current task.Task,
	request AgentToolRequest, preparation AgentToolPreparation, session *RuntimeSession, candidateViewID string,
	candidateCheckpoint int64) *runtimeclient.RegressionTestPairRequest {
	activity, hasActivity := cloudDSHToolActivityFromContext(ctx)
	testName, packageSelector, validTarget := taskValidationTargetedGoTestCommandIdentity(
		activity.verificationCheckCommand())
	if e == nil || e.store == nil || !hasActivity || activity.current.ID != current.ID ||
		activity.verificationCheck == nil || activity.verificationCheck.Kind != task.PlanVerificationCheckTest ||
		activity.verificationCheck.Basis != task.PlanVerificationCheckRequired ||
		activity.verificationCheck.Command != TaskValidationRegressionPairG13Command ||
		activity.verificationCheck.ScopeMode != task.PlanVerificationScopeTargeted || !validTarget ||
		len(activity.verificationCheck.Selectors) != 1 || activity.verificationCheck.Selectors[0] != testName ||
		len(activity.verificationCheck.CoveragePaths) != 1 || activity.verificationCheck.CoveragePaths[0] != strings.TrimPrefix(packageSelector, "./") ||
		len(activity.verificationCheck.RequirementIDs) != 1 || activity.verificationPlanRevision < 1 ||
		activity.verificationStepID == "" || request.Call.Name != runtimeToolShellExec || session == nil ||
		preparation.WorkspaceID == "" || preparation.BindingVersion < 1 || current.CurrentRevision == nil ||
		current.InputRevision == nil || current.WorkspaceCheckpointRevision == nil || current.WorkspaceID != preparation.WorkspaceID ||
		candidateCheckpoint != *current.WorkspaceCheckpointRevision || candidateCheckpoint <= *current.InputRevision ||
		!taskValidationTargetedGoTestCommand(activity.verificationCheck.Command) || len(current.ContextDigest) != 32 ||
		!taskWorkspaceViewIDPattern.MatchString(candidateViewID) {
		return nil
	}
	var shell struct {
		WorkspaceID string `json:"workspace_id"`
		Command     string `json:"command"`
		CWD         string `json:"cwd"`
	}
	if decodeStrictRuntimeResult([]byte(request.Arguments), &shell) != nil || shell.WorkspaceID != current.WorkspaceID ||
		shell.Command != activity.verificationCheck.Command || shell.CWD != "" {
		return nil
	}
	reader, ok := e.store.(TaskGitHubIssueBaselineCurrentReader)
	if !ok {
		return nil
	}
	stored, err := reader.ReadCurrentTaskGitHubIssueBaseline(ctx, current.OwnerID, current.ID, *current.CurrentRevision)
	if err != nil {
		if domain.CodeOf(err) != domain.CodeNotFound {
			// A source revalidation error disables pairing without blocking the
			// ordinary candidate test.
		}
		return nil
	}
	evidence := stored.Evidence
	view := evidence.BaselineView
	if !stored.Current || !evidence.MatchesSourceContent || !evidence.WorkspaceCopyObserved || view == nil || !view.ReadOnly ||
		evidence.TaskID != current.ID || evidence.OwnerID != current.OwnerID || evidence.TaskRevision != *current.CurrentRevision ||
		evidence.TaskAuthorizationVersion != current.Authorization.Version || evidence.WorkspaceID != current.WorkspaceID ||
		evidence.InputRevision != *current.InputRevision || evidence.CheckpointRevision != *current.InputRevision ||
		evidence.WorkspaceCopyRevision != *current.InputRevision || len(evidence.WorkspaceInputSHA256) != 32 ||
		hex.EncodeToString(evidence.WorkspaceInputSHA256) != hex.EncodeToString(current.ContextDigest) ||
		!taskWorkspaceViewIDPattern.MatchString(view.ViewID) || !validSyncDigest(view.SnapshotSHA256) ||
		!validSyncDigest(view.PairingReceiptSHA256) || len(evidence.ReceiptSHA256) != 32 {
		return nil
	}
	page, err := session.TaskWorkspaceManifestPage(ctx, current, preparation.BindingVersion, candidateViewID, "", "", 1)
	if err != nil || page.HostFence != session.Fence || page.TaskID != current.ID || page.WorkspaceID != current.WorkspaceID ||
		page.BindingVersion != preparation.BindingVersion || page.InputRevision != *current.InputRevision ||
		page.WorkspaceCheckpointRevision != candidateCheckpoint || page.InputManifestSHA256 != hex.EncodeToString(current.ContextDigest) ||
		page.ViewID != candidateViewID || !validSyncDigest(page.WorkspaceSnapshotSHA256) {
		return nil
	}
	return &runtimeclient.RegressionTestPairRequest{
		BaselineViewID: view.ViewID, BaselineSnapshotSHA256: view.SnapshotSHA256,
		PairingReceiptSHA256: view.PairingReceiptSHA256, CandidateViewID: candidateViewID,
		CandidateCheckpointRevision: candidateCheckpoint, CandidateSnapshotSHA256: page.WorkspaceSnapshotSHA256,
	}
}

func taskValidationTargetedGoTestCommand(command string) bool {
	if !taskValidationGoRunnerCommand(command) {
		return false
	}
	_, _, ok := taskValidationTargetedGoTestCommandIdentity(command)
	return ok
}

func (activity cloudDSHToolActivity) verificationCheckCommand() string {
	if activity.verificationCheck == nil {
		return ""
	}
	return activity.verificationCheck.Command
}

func taskValidationTargetedGoTestCommandIdentity(command string) (testName, packageSelector string, ok bool) {
	fields := strings.Fields(command)
	if len(fields) == 4 && strings.Join(fields, " ") == command && fields[0] == "go" && fields[1] == "test" &&
		strings.HasPrefix(fields[2], "-run=^") && strings.HasSuffix(fields[2], "$") {
		testName = strings.TrimSuffix(strings.TrimPrefix(fields[2], "-run=^"), "$")
		packageSelector = fields[3]
	} else if len(fields) == 8 && fields[0] == "go" && fields[1] == "test" && fields[2] == "-vet=off" &&
		fields[3] == "-run" && strings.HasPrefix(fields[4], "'^Test") && strings.HasSuffix(fields[4], "$'") &&
		fields[5] == "-count=1" && fields[6] == "-v" && fields[7] == "." && strings.Join(fields, " ") == command {
		testName = strings.TrimSuffix(strings.TrimPrefix(fields[4], "'^"), "$'")
		packageSelector = fields[7]
	} else {
		return "", "", false
	}
	if !validTaskValidationGoTestName(testName) || !validTaskValidationGoPackageSelector(packageSelector) {
		return "", "", false
	}
	return testName, packageSelector, true
}

func validTaskValidationGoTestName(testName string) bool {
	if len(testName) <= len("Test") || !strings.HasPrefix(testName, "Test") ||
		testName[len("Test")] < 'A' || testName[len("Test")] > 'Z' {
		return false
	}
	for _, character := range testName {
		if (character < 'a' || character > 'z') && (character < 'A' || character > 'Z') &&
			(character < '0' || character > '9') && character != '_' {
			return false
		}
	}
	return true
}

func validTaskValidationGoPackageSelector(selector string) bool {
	if selector == "." {
		return true
	}
	return strings.HasPrefix(selector, "./") && selector != "./" && !strings.Contains(selector, "..") &&
		!strings.ContainsAny(selector, "\\*?[]")
}
