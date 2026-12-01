package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

const (
	TaskGitHubIssueBaselineReadIssue  = "issue"
	TaskGitHubIssueBaselineReadCommit = "commit"
	TaskGitHubIssueBaselineReadTree   = "tree"
	TaskGitHubIssueBaselineReadSource = "source"
	MaxTaskGitHubIssueBaselineReads   = 35
)

// TaskGitHubIssueBaselineOperation binds one already-approved read to its
// durable Task MCP operation. It never represents a new provider request.
type TaskGitHubIssueBaselineOperation struct {
	Kind                  string
	Path                  string
	OperationID           string
	CallID                string
	ToolName              string
	RequestSHA256         []byte
	ApprovalID            string
	ApprovalVersion       int64
	ApprovalRequestSHA256 []byte
	ResultSHA256          []byte
	Result                []byte
}

// TaskGitHubIssueBaselineWorkspaceView identifies the Runtime's private view
// that was pinned from the source-identical Task input. PairingReceiptSHA256
// is the stable pre-pin receipt identity used for Runtime idempotency; the
// final B01 receipt includes these Runtime-returned view facts.
type TaskGitHubIssueBaselineWorkspaceView struct {
	PairingReceiptSHA256 string `json:"pairing_receipt_sha256"`
	SourceViewID         string `json:"source_view_id"`
	SourceSnapshotSHA256 string `json:"source_snapshot_sha256"`
	ViewID               string `json:"view_id"`
	SnapshotSHA256       string `json:"snapshot_sha256"`
	ReadOnly             bool   `json:"read_only"`
}

// TaskGitHubIssueBaselineEvidence is the immutable, re-readable proof envelope
// for the selected Issue, exact source tree, approved MCP reads, and Task
// Workspace snapshot. MatchesSourceContent is meaningful only when the full
// source tree and complete current Workspace copy were compared.
type TaskGitHubIssueBaselineEvidence struct {
	TaskID                          string
	OwnerID                         string
	InitiatorID                     string
	ConversationID                  string
	TaskRevision                    int64
	TaskAuthorizationVersion        int64
	ConnectorOwnerID                string
	ProjectID                       string
	ProjectGrantVersion             int64
	ConnectorID                     string
	ConnectorRevision               int64
	CredentialVersion               int64
	GrantVersion                    int64
	ToolSchemaSHA256                []byte
	Repository                      string
	IssueNumber                     int64
	IssueURL                        string
	CommitSHA                       string
	RootTreeSHA                     string
	WorkspaceID                     string
	WorkspaceOwnerID                string
	WorkspaceProjectResourceVersion int64
	BindingVersion                  int64
	InputRevision                   int64
	CheckpointRevision              int64
	WorkspaceInputSHA256            []byte
	WorkspaceCopySHA256             []byte
	WorkspaceCopyRevision           int64
	WorkspaceCopyObserved           bool
	MatchesSourceContent            bool
	BaselineView                    *TaskGitHubIssueBaselineWorkspaceView
	Receipt                         []byte
	ReceiptSHA256                   []byte
	Operations                      []TaskGitHubIssueBaselineOperation
}

type StoredTaskGitHubIssueBaseline struct {
	Evidence TaskGitHubIssueBaselineEvidence
	Current  bool
}

// TaskGitHubIssueBaselineStore records and re-reads append-only B01 evidence.
type TaskGitHubIssueBaselineStore interface {
	RecordTaskGitHubIssueBaseline(context.Context, TaskGitHubIssueBaselineEvidence) (StoredTaskGitHubIssueBaseline, bool, error)
	GetTaskGitHubIssueBaseline(context.Context, string, string, int64, []byte) (StoredTaskGitHubIssueBaseline, error)
}

// TaskGitHubIssueBaselineCurrentReader returns the unique current authorized
// receipt for a running Task. Runtime uses the pinned read-only view for the
// first typed regression test and for a later candidate overlay pair after the
// candidate advances.
type TaskGitHubIssueBaselineCurrentReader interface {
	ReadCurrentTaskGitHubIssueBaseline(context.Context, string, string, int64) (StoredTaskGitHubIssueBaseline, error)
}

func ValidateTaskGitHubIssueBaselineEvidence(value TaskGitHubIssueBaselineEvidence) error {
	if !domain.ValidTaskID(value.TaskID) || !domain.ValidUserID(value.OwnerID) || !domain.ValidUserID(value.InitiatorID) ||
		!domain.ValidConversationID(value.ConversationID) || value.TaskRevision < 0 || value.TaskAuthorizationVersion < 1 ||
		!domain.ValidMCPConnectorID(value.ConnectorID) || !domain.ValidUserID(value.ConnectorOwnerID) ||
		value.ConnectorRevision < 1 || value.CredentialVersion < 0 || value.GrantVersion < 1 ||
		(value.ProjectID == "") != (value.ProjectGrantVersion == 0) || value.ProjectGrantVersion < 0 ||
		(value.ProjectID == "") != (value.WorkspaceProjectResourceVersion == 0) || value.WorkspaceProjectResourceVersion < 0 ||
		len(value.ToolSchemaSHA256) != sha256.Size || !githubMCPRepositoryPattern.MatchString(value.Repository) ||
		value.Repository != strings.ToLower(value.Repository) || value.IssueNumber < 1 ||
		!githubIssueURLMatches(value.IssueURL, value.Repository, value.IssueNumber) || len(value.IssueURL) > 2048 ||
		!validGitHubIssueBaselineSHA(value.CommitSHA) || !validGitHubIssueBaselineSHA(value.RootTreeSHA) ||
		!domain.ValidWorkspaceID(value.WorkspaceID) || !domain.ValidUserID(value.WorkspaceOwnerID) || value.BindingVersion < 0 || value.InputRevision < 0 ||
		value.CheckpointRevision != value.InputRevision ||
		len(value.WorkspaceInputSHA256) != sha256.Size ||
		len(value.Receipt) == 0 || len(value.Receipt) > 1<<20 || !json.Valid(value.Receipt) ||
		len(value.ReceiptSHA256) != sha256.Size || len(value.Operations) < 3 || len(value.Operations) > MaxTaskGitHubIssueBaselineReads {
		return domain.InvalidArgument("github_issue_baseline", "Issue baseline evidence identity is invalid")
	}
	if value.WorkspaceCopyObserved && (value.WorkspaceCopyRevision != value.CheckpointRevision || len(value.WorkspaceCopySHA256) != sha256.Size ||
		!bytes.Equal(value.WorkspaceInputSHA256, value.WorkspaceCopySHA256)) ||
		!value.WorkspaceCopyObserved && (value.WorkspaceCopyRevision != -1 || len(value.WorkspaceCopySHA256) != 0) {
		return domain.InvalidArgument("github_issue_baseline", "Workspace copy observation is invalid")
	}
	if value.MatchesSourceContent && !value.WorkspaceCopyObserved {
		return domain.InvalidArgument("github_issue_baseline", "a matching Workspace copy must equal its pinned input manifest")
	}
	var receipt githubIssueBaselineReceipt
	if json.Unmarshal(value.Receipt, &receipt) != nil {
		return domain.InvalidArgument("github_issue_baseline", "Issue baseline receipt is invalid")
	}
	if receipt.WorkspaceCopy.ComparisonMethod != "" &&
		(receipt.WorkspaceCopy.ComparisonMethod != "git_tree_sha1_v1" || !value.MatchesSourceContent) {
		return domain.InvalidArgument("github_issue_baseline", "Issue baseline comparison method is invalid")
	}
	expectedReceiptSHA, err := githubIssueBaselineReceiptSHA256(receipt)
	decodedReceiptSHA, decodeErr := hex.DecodeString(receipt.ReceiptSHA256)
	if err != nil || decodeErr != nil || len(value.ReceiptSHA256) != sha256.Size ||
		expectedReceiptSHA != receipt.ReceiptSHA256 || !bytes.Equal(decodedReceiptSHA, value.ReceiptSHA256) {
		return domain.InvalidArgument("github_issue_baseline", "Issue baseline receipt digest does not match its content")
	}
	if receipt.Version != "morde.github.issue-baseline.v1" || receipt.TaskID != value.TaskID ||
		receipt.TaskOwnerID != value.OwnerID || receipt.InitiatorID != value.InitiatorID || receipt.ConversationID != value.ConversationID ||
		receipt.TaskRevision != value.TaskRevision || receipt.TaskAuthorizationVersion != value.TaskAuthorizationVersion ||
		receipt.ConnectorID != value.ConnectorID || receipt.Repository != value.Repository ||
		receipt.Authorization.ConnectorOwnerID != value.ConnectorOwnerID || receipt.Authorization.ProjectID != value.ProjectID ||
		receipt.Authorization.ProjectGrantVersion != value.ProjectGrantVersion ||
		receipt.Authorization.ConnectorRevision != value.ConnectorRevision ||
		receipt.Authorization.CredentialVersion != value.CredentialVersion || receipt.Authorization.GrantVersion != value.GrantVersion ||
		receipt.Authorization.ToolSchemaSHA256 != hexLower(value.ToolSchemaSHA256) ||
		receipt.Issue.Number != value.IssueNumber || receipt.Issue.URL != value.IssueURL ||
		receipt.Source.CommitSHA != value.CommitSHA || receipt.Source.RootTreeSHA != value.RootTreeSHA ||
		receipt.WorkspaceCopy.Kind != "task_workspace_input_snapshot" || receipt.WorkspaceCopy.WorkspaceID != value.WorkspaceID ||
		receipt.WorkspaceCopy.WorkspaceOwnerID != value.WorkspaceOwnerID ||
		receipt.WorkspaceCopy.ProjectResourceVersion != value.WorkspaceProjectResourceVersion ||
		receipt.WorkspaceCopy.BindingVersion != value.BindingVersion || receipt.WorkspaceCopy.InputRevision != value.InputRevision ||
		receipt.WorkspaceCopy.CheckpointRevision != value.CheckpointRevision ||
		receipt.WorkspaceCopy.InputContextSHA256 != hexLower(value.WorkspaceInputSHA256) ||
		receipt.WorkspaceCopy.MatchesSourceContent != value.MatchesSourceContent ||
		receipt.WorkspaceCopy.ComparisonState != map[bool]string{true: "observed", false: "pending"}[value.WorkspaceCopyObserved] ||
		value.WorkspaceCopyObserved && (receipt.WorkspaceCopy.CopyRevision != value.WorkspaceCopyRevision ||
			receipt.WorkspaceCopy.CopyManifestSHA256 != hexLower(value.WorkspaceCopySHA256)) ||
		!value.WorkspaceCopyObserved && (receipt.WorkspaceCopy.CopyRevision != -1 || receipt.WorkspaceCopy.CopyManifestSHA256 != "") {
		return domain.InvalidArgument("github_issue_baseline", "Issue baseline receipt does not bind its evidence identity")
	}
	if !sameTaskGitHubIssueBaselineWorkspaceView(receipt.WorkspaceCopy.BaselineView, value.BaselineView) {
		return domain.InvalidArgument("github_issue_baseline", "Issue baseline Runtime view does not match its receipt")
	}
	if value.BaselineView != nil {
		view := value.BaselineView
		if !value.MatchesSourceContent || !value.WorkspaceCopyObserved || !view.ReadOnly ||
			!taskWorkspaceViewIDPattern.MatchString(view.SourceViewID) || !taskWorkspaceViewIDPattern.MatchString(view.ViewID) ||
			view.SourceViewID == view.ViewID || !validSyncDigest(view.SourceSnapshotSHA256) ||
			!validSyncDigest(view.SnapshotSHA256) ||
			!validSyncDigest(view.PairingReceiptSHA256) {
			return domain.InvalidArgument("github_issue_baseline", "Issue baseline Runtime view identity is invalid")
		}
		draft := receipt
		draft.ReceiptSHA256 = ""
		draft.WorkspaceCopy.BaselineView = nil
		draftDigest, err := githubIssueBaselineReceiptSHA256(draft)
		if err != nil || draftDigest != view.PairingReceiptSHA256 {
			return domain.InvalidArgument("github_issue_baseline", "Runtime baseline pin does not bind the pre-pin Issue receipt")
		}
	}
	byKind := make(map[string]TaskGitHubIssueBaselineOperation, len(value.Operations))
	byPath := make(map[string]TaskGitHubIssueBaselineOperation, len(value.Operations))
	seen := make(map[string]struct{}, len(value.Operations))
	seenCalls := make(map[string]struct{}, len(value.Operations))
	kinds := map[string]int{}
	for _, operation := range value.Operations {
		if operation.Kind != TaskGitHubIssueBaselineReadIssue && operation.Kind != TaskGitHubIssueBaselineReadCommit &&
			operation.Kind != TaskGitHubIssueBaselineReadTree && operation.Kind != TaskGitHubIssueBaselineReadSource ||
			!domain.ValidOperationID(operation.OperationID) || operation.CallID == "" ||
			len(operation.CallID) > 256 || !utf8.ValidString(operation.CallID) || strings.ContainsRune(operation.CallID, '\x00') ||
			operation.ToolName == "" || operation.ApprovalID == "" || operation.ApprovalVersion < 1 ||
			len(operation.RequestSHA256) != sha256.Size || len(operation.ApprovalRequestSHA256) != sha256.Size ||
			len(operation.ResultSHA256) != sha256.Size || len(operation.Result) == 0 || len(operation.Result) > 65536 ||
			(operation.Kind == TaskGitHubIssueBaselineReadSource && !safeTaskGitHubIssueBaselinePath(operation.Path)) ||
			(operation.Kind != TaskGitHubIssueBaselineReadSource && operation.Path != "") {
			return domain.InvalidArgument("github_issue_baseline", "Issue baseline operation evidence is invalid")
		}
		resultDigest := sha256.Sum256(operation.Result)
		if !bytes.Equal(resultDigest[:], operation.ResultSHA256) {
			return domain.InvalidArgument("github_issue_baseline", "Issue baseline MCP operation result digest is invalid")
		}
		if _, exists := seen[operation.OperationID]; exists {
			return domain.InvalidArgument("github_issue_baseline", "Issue baseline operations must be unique")
		}
		if _, exists := seenCalls[operation.CallID]; exists {
			return domain.InvalidArgument("github_issue_baseline", "Issue baseline call IDs must be unique")
		}
		seen[operation.OperationID] = struct{}{}
		seenCalls[operation.CallID] = struct{}{}
		if operation.Kind == TaskGitHubIssueBaselineReadSource {
			if _, exists := byPath[operation.Path]; exists {
				return domain.InvalidArgument("github_issue_baseline", "Issue baseline source paths must be unique")
			}
			byPath[operation.Path] = operation
		} else {
			byKind[operation.Kind] = operation
		}
		remoteTool := map[string]string{
			TaskGitHubIssueBaselineReadIssue:  "issue_read",
			TaskGitHubIssueBaselineReadCommit: "get_commit",
			TaskGitHubIssueBaselineReadTree:   "get_repository_tree",
			TaskGitHubIssueBaselineReadSource: "get_file_contents",
		}[operation.Kind]
		if operation.ToolName != cloudDSHMCPToolName(value.ConnectorID, remoteTool) {
			return domain.InvalidArgument("github_issue_baseline", "Issue baseline operation tool is not an approved read")
		}
		kinds[operation.Kind]++
	}
	if kinds[TaskGitHubIssueBaselineReadIssue] != 1 || kinds[TaskGitHubIssueBaselineReadCommit] != 1 ||
		kinds[TaskGitHubIssueBaselineReadTree] != 1 || kinds[TaskGitHubIssueBaselineReadSource] == 0 {
		return domain.InvalidArgument("github_issue_baseline", "Issue baseline requires one Issue, commit, tree, and at least one source read")
	}
	if !baselineReadEvidenceMatches(receipt.Issue.Evidence, byKind[TaskGitHubIssueBaselineReadIssue], "issue_read") ||
		!baselineReadEvidenceMatches(receipt.Source.CommitEvidence, byKind[TaskGitHubIssueBaselineReadCommit], "get_commit") ||
		!baselineReadEvidenceMatches(receipt.Source.TreeEvidence, byKind[TaskGitHubIssueBaselineReadTree], "get_repository_tree") ||
		len(receipt.Source.Reads) != kinds[TaskGitHubIssueBaselineReadSource] {
		return domain.InvalidArgument("github_issue_baseline", "Issue baseline receipt does not bind its approved operations")
	}
	for _, source := range receipt.Source.Reads {
		operation, exists := byPath[source.Path]
		if !exists || source.Commit != value.CommitSHA || !baselineReadEvidenceMatches(source.Evidence, operation, "get_file_contents") {
			return domain.InvalidArgument("github_issue_baseline", "Issue baseline source receipt is incomplete")
		}
		delete(byPath, source.Path)
	}
	if len(byPath) != 0 {
		return domain.InvalidArgument("github_issue_baseline", "Issue baseline source reads are missing from the receipt")
	}
	return nil
}

func sameTaskGitHubIssueBaselineWorkspaceView(left, right *TaskGitHubIssueBaselineWorkspaceView) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// GitHubIssueBaselineReceiptDigest returns the SHA-256 digest of the canonical
// typed receipt with receipt_sha256 blanked. It lets Store adapters and
// consumers independently verify a persisted JSON receipt.
func GitHubIssueBaselineReceiptDigest(raw []byte) ([]byte, error) {
	var receipt githubIssueBaselineReceipt
	if len(raw) == 0 || !json.Valid(raw) || json.Unmarshal(raw, &receipt) != nil {
		return nil, domain.InvalidArgument("github_issue_baseline_receipt", "Issue baseline receipt is invalid")
	}
	digest, err := githubIssueBaselineReceiptSHA256(receipt)
	if err != nil {
		return nil, err
	}
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(decoded) != sha256.Size {
		return nil, domain.InvalidArgument("github_issue_baseline_receipt", "Issue baseline receipt digest is invalid")
	}
	return decoded, nil
}

func baselineReadEvidenceMatches(receipt githubIssueBaselineReadEvidence, operation TaskGitHubIssueBaselineOperation, remoteTool string) bool {
	return receipt.OperationID == operation.OperationID && receipt.CallID == operation.CallID && receipt.Tool == remoteTool &&
		receipt.ApprovalID == operation.ApprovalID && receipt.ApprovalVersion == operation.ApprovalVersion &&
		receipt.RequestSHA256 == hexLower(operation.RequestSHA256) &&
		receipt.ApprovalRequestSHA256 == hexLower(operation.ApprovalRequestSHA256) &&
		receipt.ResultSHA256 == hexLower(operation.ResultSHA256)
}

func validGitHubIssueBaselineSHA(value string) bool {
	if len(value) != 40 {
		return false
	}
	for _, char := range value {
		if !(char >= '0' && char <= '9' || char >= 'a' && char <= 'f') {
			return false
		}
	}
	return true
}

func safeTaskGitHubIssueBaselinePath(value string) bool {
	if value == "" || strings.HasPrefix(value, "/") || strings.ContainsAny(value, "\\\x00") || strings.TrimSpace(value) != value {
		return false
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

func taskWorkspaceResourceVersion(value task.Task) int64 {
	if value.WorkspaceProjectResourceVersion == nil {
		return 0
	}
	return *value.WorkspaceProjectResourceVersion
}

func hexLower(value []byte) string {
	const digits = "0123456789abcdef"
	result := make([]byte, len(value)*2)
	for index, item := range value {
		result[index*2] = digits[item>>4]
		result[index*2+1] = digits[item&0x0f]
	}
	return string(result)
}
