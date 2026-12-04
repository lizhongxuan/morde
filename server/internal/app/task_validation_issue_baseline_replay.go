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
	State                   TaskValidationIssueBaselineReplayState `json:"state"`
	StoreCurrent            bool                                   `json:"store_current"`
	SourceContentVerified   bool                                   `json:"source_content_verified"`
	ReceiptCount            int                                    `json:"receipt_count"`
	BaselineViewPinned      bool                                   `json:"baseline_view_pinned"`
	BaselineSourceViewID    string                                 `json:"baseline_source_view_id,omitempty"`
	BaselineSourceSHA256    string                                 `json:"baseline_source_snapshot_sha256,omitempty"`
	BaselineViewID          string                                 `json:"baseline_view_id,omitempty"`
	BaselineViewSHA256      string                                 `json:"baseline_view_snapshot_sha256,omitempty"`
	PairingReceiptSHA256    string                                 `json:"pairing_receipt_sha256,omitempty"`
	IssueURL                string                                 `json:"issue_url,omitempty"`
	IssueNumber             int64                                  `json:"issue_number,omitempty"`
	Repository              string                                 `json:"repository,omitempty"`
	CommitSHA               string                                 `json:"commit_sha,omitempty"`
	RootTreeSHA             string                                 `json:"root_tree_sha,omitempty"`
	ReceiptSHA256           string                                 `json:"receipt_sha256,omitempty"`
	WorkspaceID             string                                 `json:"workspace_id,omitempty"`
	WorkspaceBindingVersion int64                                  `json:"workspace_binding_version,omitempty"`
	InputRevision           int64                                  `json:"input_revision,omitempty"`
	InputManifestSHA256     string                                 `json:"input_manifest_sha256,omitempty"`
	CheckpointRevision      int64                                  `json:"checkpoint_revision,omitempty"`
}
