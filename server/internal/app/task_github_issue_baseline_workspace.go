package app

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"sort"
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
	Path       string
	Repository string
	Operation  TaskGitHubIssueBaselineOperation
	Result     cloudDSHMCPOutput
}

type githubIssueBaselineWorkspaceComparison struct {
	Matches     bool
	ManifestSHA []byte
	Revision    int64
	Observed    bool
	Reason      string
	Method      string
}

// compareGitHubIssueBaselineWorkspace is deliberately fail-closed. It proves
// equality only for an untruncated complete tree and the whole current
// Workspace copy at the pinned checkpoint. It also reconstructs the Git tree
// object and checks its root, even when every file has a source read.
func compareGitHubIssueBaselineWorkspace(ctx context.Context, syncService *WorkspaceSyncService, current task.Task,
	commitSHA, rootTreeSHA string, treeResult cloudDSHMCPOutput, sourceReads []githubIssueBaselineObservedSource) githubIssueBaselineWorkspaceComparison {
	result := githubIssueBaselineWorkspaceComparison{Revision: -1, Reason: "full_workspace_comparison_unavailable"}
	if ctx == nil || syncService == nil || syncService.store == nil || syncService.currentDirectory == nil || syncService.currentRevision == nil ||
		syncService.verifyCurrent == nil || current.WorkspaceID == "" || current.InputRevision == nil ||
		current.WorkspaceCheckpointRevision == nil || *current.InputRevision != *current.WorkspaceCheckpointRevision ||
		len(current.ContextDigest) != 32 || !validGitHubIssueBaselineSHA(commitSHA) || !validGitHubIssueBaselineSHA(rootTreeSHA) {
		return result
	}
	var tree githubIssueBaselineTree
	treeObject, treeValid := githubBaselineResultObject(treeResult)
	if !treeValid || json.Unmarshal(treeObject, &tree) != nil ||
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
	manifest, err := syncService.readWorkspaceCurrentManifest(ctx, ownerID, current.WorkspaceID, beforeRevision)
	if err != nil || manifest.totalBytes > syncService.maxOwnerBytes {
		result.Reason = "workspace_input_manifest_could_not_be_read_completely"
		return result
	}
	manifestSHA, err := workspace.ManifestTreeWithMetadataSHA256(manifest.files, manifest.emptyDirectories, manifest.directories)
	if err != nil {
		result.Reason = "workspace_input_manifest_is_invalid"
		return result
	}
	live := workspaceLiveSnapshot{files: manifest.files, emptyDirectories: manifest.emptyDirectories,
		directories: manifest.directories, manifestSHA256: manifestSHA, blocks: make(map[string]workspaceLiveBlockSource)}
	for _, file := range live.files {
		var offset int64
		for _, chunk := range file.Chunks {
			if _, exists := live.blocks[chunk.SHA256]; !exists {
				live.blocks[chunk.SHA256] = workspaceLiveBlockSource{path: file.Path, offset: offset, size: chunk.SizeBytes}
			}
			offset += chunk.SizeBytes
		}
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
	partialReads := len(localFiles) != len(readByPath)
	objectIDs, treeErr := workspaceGitTreeObjectIDs(syncService.currentDirectory, ownerID, current.WorkspaceID, live)
	if treeErr != nil || objectIDs["."] != rootTreeSHA {
		result.Reason = "workspace_git_tree_does_not_match_pinned_root"
		return result
	}
	for directoryPath := range localDirectories {
		entry, exists := remote[directoryPath]
		if !exists || entry.Type != "tree" || objectIDs[directoryPath] != entry.SHA {
			result.Reason = "workspace_git_subtree_does_not_match_source"
			return result
		}
	}
	for path, file := range localFiles {
		entry, exists := remote[path]
		read, readExists := readByPath[path]
		if !exists || entry.Type != "blob" || !partialReads && !readExists || entry.Size == nil ||
			file.SizeBytes != *entry.Size || !githubBaselineFileModeMatches(file, entry.Mode) {
			result.Reason = "source_file_manifest_does_not_match_workspace"
			return result
		}
		if readExists {
			remoteContent, complete := githubBaselineSourceFileBytes(read.Result, path, entry, read.Repository, commitSHA)
			if !complete || githubBlobSHA1(remoteContent) != entry.SHA {
				result.Reason = "approved_source_file_content_is_incomplete"
				return result
			}
		}
		if objectIDs[path] != entry.SHA {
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
	for readPath := range readByPath {
		if _, exists := localFiles[readPath]; !exists {
			result.Reason = "approved_source_file_is_not_in_workspace"
			return result
		}
	}
	matched, err = syncService.verifyCurrent(ctx, ownerID, current.WorkspaceID, live.files, live.emptyDirectories, live.directories)
	finalRevision, finalFound, revisionErr := syncService.currentRevision(ownerID, current.WorkspaceID)
	if err != nil || !matched || revisionErr != nil || !finalFound || finalRevision != beforeRevision {
		result.Reason = "workspace_copy_changed_during_source_comparison"
		return result
	}
	result.Matches, result.Reason = true, ""
	result.Method = "git_tree_sha1_v1"
	return result
}

// workspaceGitTreeObjectIDs hashes the exact current Workspace as Git blobs
// and tree objects. It never invokes Git or follows links. Entries are ordered
// by Git's byte ordering, which compares a directory as if its name ended in '/'.
func workspaceGitTreeObjectIDs(directory WorkspaceCurrentDirectory, ownerID, workspaceID string,
	snapshot workspaceLiveSnapshot) (map[string]string, error) {
	type child struct {
		name, mode, sha string
		directory       bool
	}
	children := map[string][]child{".": nil}
	ids := make(map[string]string, len(snapshot.files)+len(snapshot.directories))
	for _, item := range snapshot.directories {
		if item.Path == "." {
			continue
		}
		if !safeTaskGitHubIssueBaselinePath(item.Path) {
			return nil, fmt.Errorf("workspace directory cannot be represented as a Git tree")
		}
		if _, exists := children[item.Path]; exists {
			return nil, fmt.Errorf("workspace directory is duplicated")
		}
		children[item.Path] = nil
	}
	for _, file := range snapshot.files {
		if !safeTaskGitHubIssueBaselinePath(file.Path) {
			return nil, fmt.Errorf("workspace file cannot be represented as a Git tree")
		}
		parent := path.Dir(file.Path)
		if _, exists := children[parent]; !exists {
			return nil, fmt.Errorf("workspace file parent is missing")
		}
		mode := ""
		switch file.Kind {
		case workspace.FileKindRegular:
			switch file.Mode {
			case 0644:
				mode = "100644"
			case 0755:
				mode = "100755"
			}
		case workspace.FileKindSymlink:
			if file.Mode == 0 {
				mode = "120000"
			}
		}
		if mode == "" {
			return nil, fmt.Errorf("workspace file mode cannot be represented as a Git blob")
		}
		sha, err := workspaceFileGitBlobSHA1(directory, ownerID, workspaceID, snapshot, file)
		if err != nil {
			return nil, err
		}
		ids[file.Path] = sha
		children[parent] = append(children[parent], child{name: path.Base(file.Path), mode: mode, sha: sha})
	}
	paths := make([]string, 0, len(children))
	for directoryPath := range children {
		paths = append(paths, directoryPath)
	}
	sort.Slice(paths, func(i, j int) bool {
		depth := func(value string) int {
			if value == "." {
				return 0
			}
			return strings.Count(value, "/") + 1
		}
		if depth(paths[i]) != depth(paths[j]) {
			return depth(paths[i]) > depth(paths[j])
		}
		return paths[i] < paths[j]
	})
	for _, directoryPath := range paths {
		entries := children[directoryPath]
		if directoryPath != "." && len(entries) == 0 {
			return nil, fmt.Errorf("empty directories are not represented by Git")
		}
		sort.Slice(entries, func(i, j int) bool {
			left, right := entries[i].name, entries[j].name
			if entries[i].directory {
				left += "/"
			}
			if entries[j].directory {
				right += "/"
			}
			return left < right
		})
		var body bytes.Buffer
		seenNames := make(map[string]struct{}, len(entries))
		for _, entry := range entries {
			if _, exists := seenNames[entry.name]; exists {
				return nil, fmt.Errorf("workspace tree entry is duplicated")
			}
			seenNames[entry.name] = struct{}{}
			objectID, err := hex.DecodeString(entry.sha)
			if err != nil || len(objectID) != sha1.Size {
				return nil, fmt.Errorf("workspace tree object identity is invalid")
			}
			_, _ = fmt.Fprintf(&body, "%s %s\x00", entry.mode, entry.name)
			_, _ = body.Write(objectID)
		}
		hasher := sha1.New()
		_, _ = fmt.Fprintf(hasher, "tree %d\x00", body.Len())
		_, _ = hasher.Write(body.Bytes())
		ids[directoryPath] = hex.EncodeToString(hasher.Sum(nil))
		if directoryPath != "." {
			parent := path.Dir(directoryPath)
			if _, exists := children[parent]; !exists {
				return nil, fmt.Errorf("workspace directory parent is missing")
			}
			children[parent] = append(children[parent], child{name: path.Base(directoryPath), mode: "40000", sha: ids[directoryPath], directory: true})
		}
	}
	return ids, nil
}

func validateGitHubBaselineWorkspaceMetadata(snapshot workspaceLiveSnapshot) error {
	for _, file := range snapshot.files {
		if !file.MetadataKnown || len(file.Xattrs) != 0 || file.ACL != nil || file.HardlinkTo != "" {
			return fmt.Errorf("workspace file metadata is not represented by Git")
		}
		if file.Kind == workspace.FileKindRegular && file.Mode != 0644 && file.Mode != 0755 {
			return fmt.Errorf("workspace file mode is not a Git file mode")
		}
		if file.Kind == workspace.FileKindSymlink && file.Mode != 0 {
			return fmt.Errorf("workspace symlink mode is invalid")
		}
	}
	rootKnown := false
	for _, directory := range snapshot.directories {
		if !directory.MetadataKnown || len(directory.Xattrs) != 0 || directory.ACL != nil {
			return fmt.Errorf("workspace directory metadata is not represented by Git")
		}
		rootKnown = rootKnown || directory.Path == "."
	}
	if !rootKnown {
		return fmt.Errorf("workspace root metadata is not available")
	}
	return nil
}

func githubBaselineFileModeMatches(file workspace.File, gitMode string) bool {
	switch file.Kind {
	case workspace.FileKindRegular:
		return gitMode == "100644" && file.Mode == 0644 || gitMode == "100755" && file.Mode == 0755
	case workspace.FileKindSymlink:
		return gitMode == "120000" && file.Mode == 0
	default:
		return false
	}
}

func githubBaselineSourceFileBytes(result cloudDSHMCPOutput, path string, entry githubIssueBaselineTreeNode, repository, commitSHA string) ([]byte, bool) {
	if result.IsError || result.UnsupportedContent || entry.Size == nil {
		return nil, false
	}
	if len(result.Resources) == 1 {
		resource := result.Resources[0]
		if !validCloudDSHMCPStoredResource(resource) || !githubBaselineResourceMatches(resource.URI, repository, commitSHA, path) {
			return nil, false
		}
		// The SDK decodes an absent text field and an explicitly empty text
		// field identically. Do not claim a source read from that ambiguity.
		if !resource.IsBlob && resource.Text == "" {
			return nil, false
		}
		content := []byte(resource.Text)
		if resource.IsBlob {
			var err error
			content, err = base64.StdEncoding.Strict().DecodeString(resource.BlobBase64)
			if err != nil {
				return nil, false
			}
		}
		return content, int64(len(content)) == *entry.Size
	}
	if len(result.Resources) != 0 {
		return nil, false
	}
	var file githubIssueBaselineFileContent
	object, valid := githubBaselineResultObject(result)
	if !valid || json.Unmarshal(object, &file) != nil || file.Path != path || file.SHA != entry.SHA ||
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

func githubBaselineResourceMatches(rawURI, repository, commitSHA, filePath string) bool {
	parsed, err := url.Parse(rawURI)
	if err != nil || parsed.Scheme != "repo" || parsed.User != nil || parsed.Host == "" || parsed.Opaque != "" ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || !validGitHubIssueBaselineSHA(commitSHA) {
		return false
	}
	encodedParts := strings.Split(strings.TrimPrefix(parsed.EscapedPath(), "/"), "/")
	if len(encodedParts) < 5 {
		return false
	}
	parts := make([]string, len(encodedParts))
	for index, part := range encodedParts {
		decoded, decodeErr := url.PathUnescape(part)
		if decodeErr != nil || decoded == "" || strings.ContainsAny(decoded, "/\x00") {
			return false
		}
		parts[index] = decoded
	}
	return strings.ToLower(parsed.Host+"/"+parts[0]) == repository && parts[1] == "sha" && parts[2] == commitSHA &&
		parts[3] == "contents" && strings.Join(parts[4:], "/") == filePath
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
		return "", fmt.Errorf("expected a Git file in the Workspace")
	}
	var total int64
	for _, chunk := range file.Chunks {
		data, err := snapshot.readBlock(directory, ownerID, workspaceID, chunk.SHA256)
		if err != nil || int64(len(data)) != chunk.SizeBytes {
			return "", fmt.Errorf("local Workspace file content changed while comparing its source")
		}
		_, _ = hasher.Write(data)
		total += int64(len(data))
	}
	if total != file.SizeBytes {
		return "", fmt.Errorf("incomplete Workspace file content")
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}
