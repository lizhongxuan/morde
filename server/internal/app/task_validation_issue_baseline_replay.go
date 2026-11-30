package app

// TaskValidationIssueBaselineReplayState describes the state of the pinned
// GitHub Issue baseline projected into Review Replay. It is descriptive input
// only and never changes the typed-check H07 verdict.
type TaskValidationIssueBaselineReplayState string

const (
	TaskValidationIssueBaselineReplayPending    TaskValidationIssueBaselineReplayState = "pending"
	TaskValidationIssueBaselineReplayIncomplete TaskValidationIssueBaselineReplayState = "incomplete"
	TaskValidationIssueBaselineReplayCurrent    TaskValidationIssueBaselineReplayState = "current"
)

// TaskValidationIssueBaselineReplayEvidence is Store-owned summary evidence
// for the single current B01 Issue receipt. StoreCurrent means its immutable
// receipt and current authorization were revalidated. SourceContentVerified
// separately says whether the full Workspace input was proven to match the
// exact Git tree.
type TaskValidationIssueBaselineReplayEvidence struct {
	State                 TaskValidationIssueBaselineReplayState `json:"state"`
	StoreCurrent          bool                                   `json:"store_current"`
	SourceContentVerified bool                                   `json:"source_content_verified"`
	ReceiptCount          int                                    `json:"receipt_count"`
	IssueURL              string                                 `json:"issue_url,omitempty"`
	IssueNumber           int64                                  `json:"issue_number,omitempty"`
	Repository            string                                 `json:"repository,omitempty"`
	CommitSHA             string                                 `json:"commit_sha,omitempty"`
	RootTreeSHA           string                                 `json:"root_tree_sha,omitempty"`
	ReceiptSHA256         string                                 `json:"receipt_sha256,omitempty"`
	WorkspaceID           string                                 `json:"workspace_id,omitempty"`
	InputRevision         int64                                  `json:"input_revision,omitempty"`
	InputManifestSHA256   string                                 `json:"input_manifest_sha256,omitempty"`
	CheckpointRevision    int64                                  `json:"checkpoint_revision,omitempty"`
}
