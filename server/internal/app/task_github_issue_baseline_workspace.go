package app

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

type githubIssueBaselineTree struct {
	SHA       string                        `json:"sha"`
	TreeSHA   string                        `json:"tree_sha"`
	Truncated *bool                         `json:"truncated"`
	Tree      []githubIssueBaselineTreeNode `json:"tree"`
}

type githubIssueBaselineTreeNode struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
	Size *int64 `json:"size"`
}

type githubIssueBaselineFileContent struct {
	Path     string `json:"path"`
	SHA      string `json:"sha"`
	Size     *int64 `json:"size"`
	Content  string `json:"content"`
	Encoding string `json:"encoding"`
}

type githubIssueBaselineObservedSource struct {
	Path      string
	Operation TaskGitHubIssueBaselineOperation
	Result    cloudDSHMCPOutput
}

type githubIssueBaselineWorkspaceComparison struct {
	Matches     bool
	ManifestSHA []byte
	Revision    int64
	Observed    bool
	Reason      string
}

// compareGitHubIssueBaselineWorkspace is deliberately fail-closed. It proves
// equality only for an untruncated complete tree, a matching read for every
// Git blob, and the whole current Workspace copy at the pinned checkpoint.
func compareGitHubIssueBaselineWorkspace(ctx context.Context, syncService *WorkspaceSyncService, current task.Task,
	commitSHA, rootTreeSHA string, treeResult cloudDSHMCPOutput, sourceReads []githubIssueBaselineObservedSource) githubIssueBaselineWorkspaceComparison {
	result := githubIssueBaselineWorkspaceComparison{Revision: -1, Reason: "full_workspace_comparison_unavailable"}
	if ctx == nil || syncService == nil || syncService.currentDirectory == nil || syncService.currentRevision == nil ||
		syncService.verifyCurrent == nil || current.WorkspaceID == "" || current.InputRevision == nil ||
		current.WorkspaceCheckpointRevision == nil || *current.InputRevision != *current.WorkspaceCheckpointRevision ||
		len(current.ContextDigest) != 32 || !validGitHubIssueBaselineSHA(commitSHA) || !validGitHubIssueBaselineSHA(rootTreeSHA) {
		return result
	}
	var tree githubIssueBaselineTree
	if len(treeResult.StructuredContent) == 0 || json.Unmarshal(treeResult.StructuredContent, &tree) != nil ||
		tree.Truncated == nil || *tree.Truncated || len(tree.Tree) == 0 ||
		(tree.SHA != rootTreeSHA && tree.TreeSHA != rootTreeSHA) || tree.SHA != "" && tree.TreeSHA != "" && tree.SHA != tree.TreeSHA {
		result.Reason = "source_tree_is_not_complete"
		return result
	}
	remote := make(map[string]githubIssueBaselineTreeNode, len(tree.Tree))
	for _, item := range tree.Tree {
		if !safeTaskGitHubIssueBaselinePath(item.Path) || !validGitHubIssueBaselineSHA(item.SHA) {
			result.Reason = "source_tree_entry_is_invalid"
			return result
		}
		if _, exists := remote[item.Path]; exists {
			result.Reason = "source_tree_contains_duplicate_paths"
			return result
		}
		if item.Type == "blob" {
			if item.Size == nil || *item.Size < 0 || item.Mode != "100644" && item.Mode != "100755" && item.Mode != "120000" {
				result.Reason = "source_tree_file_identity_is_incomplete"
				return result
			}
		} else if item.Type != "tree" || item.Mode != "040000" {
			// Submodules and other Git object types have no exact Workspace copy
			// representation in this proof.
			result.Reason = "source_tree_contains_an_unsupported_object"
			return result
		}
		remote[item.Path] = item
	}
	if len(sourceReads) == 0 || len(sourceReads) > MaxTaskGitHubIssueBaselineReads-3 {
		result.Reason = "source_file_coverage_is_incomplete"
		return result
	}
	readByPath := make(map[string]githubIssueBaselineObservedSource, len(sourceReads))
	for _, source := range sourceReads {
		if !safeTaskGitHubIssueBaselinePath(source.Path) || source.Operation.Kind != TaskGitHubIssueBaselineReadSource ||
			source.Operation.Path != source.Path {
			result.Reason = "source_file_read_identity_is_invalid"
			return result
		}
		if _, exists := readByPath[source.Path]; exists {
			result.Reason = "source_file_read_paths_are_ambiguous"
			return result
		}
		readByPath[source.Path] = source
	}

	ownerID := taskWorkspaceOwner(current)
	beforeRevision, beforeFound, err := syncService.currentRevision(ownerID, current.WorkspaceID)
	if err != nil || !beforeFound || beforeRevision != *current.WorkspaceCheckpointRevision {
		result.Reason = "workspace_checkpoint_copy_is_unavailable"
		return result
	}
	live, err := readWorkspaceLiveSnapshot(ctx, syncService.currentDirectory, ownerID, current.WorkspaceID, syncService.maxOwnerBytes)
	if err != nil || len(live.blockedPaths) != 0 {
		result.Reason = "workspace_checkpoint_copy_could_not_be_read_completely"
		return result
	}
	if err := validateGitHubBaselineWorkspaceMetadata(live); err != nil {
		result.Reason = "workspace_copy_has_metadata_outside_git_identity"
		return result
	}
	if !strings.EqualFold(live.manifestSHA256, hex.EncodeToString(current.ContextDigest)) {
		result.Reason = "workspace_copy_does_not_match_task_input_snapshot"
		return result
	}
	matched, err := syncService.verifyCurrent(ctx, ownerID, current.WorkspaceID, live.files, live.emptyDirectories, live.directories)
	if err != nil || !matched {
		result.Reason = "workspace_copy_changed_during_comparison"
		return result
	}
	afterRevision, afterFound, err := syncService.currentRevision(ownerID, current.WorkspaceID)
	if err != nil || !afterFound || afterRevision != beforeRevision {
		result.Reason = "workspace_checkpoint_changed_during_comparison"
		return result
	}
	result.Observed, result.Revision = true, afterRevision
	result.ManifestSHA, _ = hex.DecodeString(live.manifestSHA256)

	if len(live.emptyDirectories) != 0 {
		result.Reason = "workspace_contains_directories_not_representable_in_git"
		return result
	}
	localFiles := make(map[string]workspace.File, len(live.files))
	for _, file := range live.files {
		if _, exists := localFiles[file.Path]; exists {
			result.Reason = "workspace_copy_contains_duplicate_files"
			return result
		}
		localFiles[file.Path] = file
	}
	localDirectories := make(map[string]struct{}, len(live.directories))
	for _, directory := range live.directories {
		if directory.Path != "." {
			localDirectories[directory.Path] = struct{}{}
		}
	}
	if len(localFiles) != len(readByPath) {
		result.Reason = "source_file_coverage_does_not_match_workspace"
		return result
	}
	for path, file := range localFiles {
		entry, exists := remote[path]
		read, readExists := readByPath[path]
		if !exists || entry.Type != "blob" || !readExists || entry.Size == nil ||
			file.SizeBytes != *entry.Size || !githubBaselineFileModeMatches(file, entry.Mode) {
			result.Reason = "source_file_manifest_does_not_match_workspace"
			return result
		}
		remoteContent, complete := githubBaselineSourceFileBytes(read.Result, path, entry)
		if !complete || githubBlobSHA1(remoteContent) != entry.SHA {
			result.Reason = "approved_source_file_content_is_incomplete"
			return result
		}
		localBlobSHA, err := workspaceFileGitBlobSHA1(syncService.currentDirectory, ownerID, current.WorkspaceID, live, file)
		if err != nil || localBlobSHA != entry.SHA {
			result.Reason = "workspace_file_content_does_not_match_source"
			return result
		}
	}
	for path, entry := range remote {
		if entry.Type == "blob" {
			if _, exists := localFiles[path]; !exists {
				result.Reason = "source_tree_has_files_missing_from_workspace"
				return result
			}
			continue
		}
		if _, exists := localDirectories[path]; !exists {
			result.Reason = "source_tree_has_directories_missing_from_workspace"
			return result
		}
	}
	for path := range localDirectories {
		if item, exists := remote[path]; !exists || item.Type != "tree" {
			result.Reason = "workspace_has_directories_missing_from_source_tree"
			return result
		}
	}
	result.Matches, result.Reason = true, ""
	return result
}

func validateGitHubBaselineWorkspaceMetadata(snapshot workspaceLiveSnapshot) error {
	for _, file := range snapshot.files {
		if len(file.Xattrs) != 0 || file.ACL != nil || file.HardlinkTo != "" {
			return fmt.Errorf("Workspace file metadata is not represented by Git")
		}
		if file.Kind == workspace.FileKindRegular && file.Mode != 0644 && file.Mode != 0755 {
			return fmt.Errorf("Workspace file mode is not a Git file mode")
		}
		if file.Kind == workspace.FileKindSymlink && file.Mode != 0777 {
			return fmt.Errorf("Workspace symlink mode is invalid")
		}
	}
	for _, directory := range snapshot.directories {
		if len(directory.Xattrs) != 0 || directory.ACL != nil {
			return fmt.Errorf("Workspace directory metadata is not represented by Git")
		}
	}
	return nil
}

func githubBaselineFileModeMatches(file workspace.File, gitMode string) bool {
	switch file.Kind {
	case workspace.FileKindRegular:
		return gitMode == "100644" && file.Mode == 0644 || gitMode == "100755" && file.Mode == 0755
	case workspace.FileKindSymlink:
		return gitMode == "120000" && file.Mode == 0777
	default:
		return false
	}
}

func githubBaselineSourceFileBytes(result cloudDSHMCPOutput, path string, entry githubIssueBaselineTreeNode) ([]byte, bool) {
	if result.IsError || result.UnsupportedContent || len(result.StructuredContent) == 0 {
		return nil, false
	}
	var file githubIssueBaselineFileContent
	if json.Unmarshal(result.StructuredContent, &file) != nil || file.Path != path || file.SHA != entry.SHA ||
		file.Size == nil || *file.Size != *entry.Size {
		return nil, false
	}
	var content []byte
	switch strings.ToLower(file.Encoding) {
	case "base64":
		decoded, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(file.Content), ""))
		if err != nil {
			return nil, false
		}
		content = decoded
	case "", "utf-8", "utf8":
		content = []byte(file.Content)
	default:
		return nil, false
	}
	if int64(len(content)) != *entry.Size {
		return nil, false
	}
	return content, true
}

func githubBlobSHA1(content []byte) string {
	hasher := sha1.New()
	_, _ = fmt.Fprintf(hasher, "blob %d\x00", len(content))
	_, _ = hasher.Write(content)
	return hex.EncodeToString(hasher.Sum(nil))
}

func workspaceFileGitBlobSHA1(directory WorkspaceCurrentDirectory, ownerID, workspaceID string,
	snapshot workspaceLiveSnapshot, file workspace.File) (string, error) {
	hasher := sha1.New()
	_, _ = fmt.Fprintf(hasher, "blob %d\x00", file.SizeBytes)
	if file.Kind == workspace.FileKindSymlink {
		_, _ = hasher.Write([]byte(file.SymlinkTarget))
		return hex.EncodeToString(hasher.Sum(nil)), nil
	}
	if file.Kind != workspace.FileKindRegular {
		return "", fmt.Errorf("Workspace entry is not a Git file")
	}
	var total int64
	for _, chunk := range file.Chunks {
		data, err := snapshot.readBlock(directory, ownerID, workspaceID, chunk.SHA256)
		if err != nil || int64(len(data)) != chunk.SizeBytes {
			return "", fmt.Errorf("Workspace file content changed while comparing its source")
		}
		_, _ = hasher.Write(data)
		total += int64(len(data))
	}
	if total != file.SizeBytes {
		return "", fmt.Errorf("Workspace file content is incomplete")
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}
