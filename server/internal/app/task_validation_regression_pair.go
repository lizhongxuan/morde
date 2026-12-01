package app

import (
	"context"
	"encoding/hex"
	"strings"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/runtimeclient"
)

// candidateRegressionTestPairRequest authorizes a paired trusted Go run only
// after the candidate has advanced beyond the B01 input. The model supplies a
// command already bound to the current required plan check; this method adds
// the current Store-verified B01 pin and Runtime-measured candidate snapshot.
func (e *RuntimeToolExecutor) candidateRegressionTestPairRequest(ctx context.Context, current task.Task,
	request AgentToolRequest, preparation AgentToolPreparation, session *RuntimeSession, candidateViewID string,
	candidateCheckpoint int64) *runtimeclient.RegressionTestPairRequest {
	activity, hasActivity := cloudDSHToolActivityFromContext(ctx)
	testName, packageSelector, validTarget := ParseTaskValidationRegressionGoTestCommand(
		activity.verificationCheckCommand())
	if e == nil || e.store == nil || !hasActivity || activity.current.ID != current.ID ||
		activity.verificationCheck == nil || activity.verificationCheck.Kind != task.PlanVerificationCheckTest ||
		activity.verificationCheck.Basis != task.PlanVerificationCheckRequired ||
		activity.verificationCheck.ScopeMode != task.PlanVerificationScopeTargeted || !validTarget ||
		len(activity.verificationCheck.Selectors) != 1 || activity.verificationCheck.Selectors[0] != testName ||
		len(activity.verificationCheck.CoveragePaths) != 1 ||
		(activity.verificationCheck.CoveragePaths[0] != packageSelector && activity.verificationCheck.CoveragePaths[0] != strings.TrimPrefix(packageSelector, "./")) ||
		len(activity.verificationCheck.RequirementIDs) != 1 || activity.verificationPlanRevision < 1 ||
		activity.verificationStepID == "" || request.Call.Name != runtimeToolShellExec || session == nil ||
		preparation.WorkspaceID == "" || preparation.BindingVersion < 1 || current.CurrentRevision == nil ||
		current.InputRevision == nil || current.WorkspaceCheckpointRevision == nil || current.WorkspaceID != preparation.WorkspaceID ||
		candidateCheckpoint != *current.WorkspaceCheckpointRevision || candidateCheckpoint <= *current.InputRevision ||
		len(current.ContextDigest) != 32 ||
		!taskWorkspaceViewIDPattern.MatchString(candidateViewID) {
		return nil
	}
	var shell struct {
		WorkspaceID string `json:"workspace_id"`
		Command     string `json:"command"`
		CWD         string `json:"cwd"`
		Timeout     int64  `json:"timeout"`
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
	_, _, ok := ParseTaskValidationRegressionGoTestCommand(command)
	return ok
}

// ParseTaskValidationRegressionGoTestCommand accepts one literal Go test and
// one local package, with only options that preserve the test's identity.
// The runner always uses -count=1 for both sides even when it was omitted.
func ParseTaskValidationRegressionGoTestCommand(command string) (testName, packageSelector string, ok bool) {
	fields := strings.Fields(command)
	if len(fields) < 3 || len(fields) > 10 || strings.Join(fields, " ") != command || fields[0] != "go" || fields[1] != "test" {
		return "", "", false
	}
	var selector string
	var haveRun, havePackage, haveCount, haveVet, haveVerbose bool
	packageSelector = "."
	for i := 2; i < len(fields); i++ {
		field := fields[i]
		switch {
		case field == "-run" || strings.HasPrefix(field, "-run="):
			if haveRun {
				return "", "", false
			}
			haveRun = true
			if field == "-run" {
				i++
				if i >= len(fields) {
					return "", "", false
				}
				selector = fields[i]
			} else {
				selector = strings.TrimPrefix(field, "-run=")
			}
		case field == "-count=1" || field == "-count":
			if haveCount {
				return "", "", false
			}
			haveCount = true
			if field == "-count" {
				i++
				if i >= len(fields) || fields[i] != "1" {
					return "", "", false
				}
			}
		case field == "-vet=off":
			if haveVet {
				return "", "", false
			}
			haveVet = true
		case field == "-v":
			if haveVerbose {
				return "", "", false
			}
			haveVerbose = true
		case !strings.HasPrefix(field, "-") && !havePackage:
			if !validTaskValidationGoPackageSelector(field) {
				return "", "", false
			}
			packageSelector, havePackage = field, true
		default:
			return "", "", false
		}
	}
	if !haveRun {
		return "", "", false
	}
	if len(selector) >= 2 && (selector[0] == '\'' && selector[len(selector)-1] == '\'' ||
		selector[0] == '"' && selector[len(selector)-1] == '"') {
		selector = selector[1 : len(selector)-1]
	}
	if strings.HasPrefix(selector, "^") && strings.HasSuffix(selector, "$") {
		selector = strings.TrimSuffix(strings.TrimPrefix(selector, "^"), "$")
	}
	if len(selector) > 256 || !validTaskValidationGoTestName(selector) {
		return "", "", false
	}
	return selector, packageSelector, true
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
	if !strings.HasPrefix(selector, "./") || strings.HasSuffix(selector, "/") || strings.Contains(selector, "...") {
		return false
	}
	for _, component := range strings.Split(strings.TrimPrefix(selector, "./"), "/") {
		if component == "" || component == "." || component == ".." {
			return false
		}
		for _, character := range component {
			if (character < 'a' || character > 'z') && (character < 'A' || character > 'Z') &&
				(character < '0' || character > '9') && character != '_' && character != '-' && character != '.' {
				return false
			}
		}
	}
	return true
}
