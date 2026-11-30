package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

func TestCompareGitHubIssueBaselineWorkspaceRequiresAndAcceptsCompleteSourceCopy(t *testing.T) {
	const (
		ownerID     = "u1234567"
		workspaceID = "w1234567"
		commitSHA   = "2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab"
		rootTreeSHA = "aa9d26c8c37aae03e3f9d4e90b7116f5accb7cab"
	)

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"README.md":   []byte("# frozen source\n"),
		"pkg/math.go": []byte("package pkg\n\nfunc Sum(a, b int) int { return a + b }\n"),
	}
	for relative, content := range files {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(relative)), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	const checkpoint = int64(7)
	directory := cloudDSHLiveWorkspaceDirectory{root: root}
	syncService := &WorkspaceSyncService{currentDirectory: directory, maxOwnerBytes: 1 << 20}
	syncService.currentRevision = func(gotOwner, gotWorkspace string) (int64, bool, error) {
		if gotOwner != ownerID || gotWorkspace != workspaceID {
			t.Fatalf("currentRevision identity = %s/%s", gotOwner, gotWorkspace)
		}
		return checkpoint, true, nil
	}
	syncService.verifyCurrent = func(_ context.Context, gotOwner, gotWorkspace string, _ []workspace.File, _ []string,
		_ []workspace.Directory) (bool, error) {
		if gotOwner != ownerID || gotWorkspace != workspaceID {
			t.Fatalf("verifyCurrent identity = %s/%s", gotOwner, gotWorkspace)
		}
		return true, nil
	}

	initial, err := readWorkspaceLiveSnapshot(context.Background(), directory, ownerID, workspaceID, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	inputDigest, err := hex.DecodeString(initial.manifestSHA256)
	if err != nil {
		t.Fatal(err)
	}
	current := task.Task{OwnerID: ownerID, WorkspaceID: workspaceID, InputRevision: baselineTestInt64Pointer(checkpoint),
		WorkspaceCheckpointRevision: baselineTestInt64Pointer(checkpoint), ContextDigest: inputDigest}

	remoteFiles := make([]githubIssueBaselineTreeNode, 0, len(files))
	reads := make([]githubIssueBaselineObservedSource, 0, len(files))
	for relative, content := range files {
		blobSHA := githubBlobSHA1(content)
		size := int64(len(content))
		remoteFiles = append(remoteFiles, githubIssueBaselineTreeNode{Path: relative, Mode: "100644", Type: "blob", SHA: blobSHA, Size: &size})
		encoded, err := json.Marshal(githubIssueBaselineFileContent{Path: relative, SHA: blobSHA, Size: &size,
			Content: string(content), Encoding: "utf-8"})
		if err != nil {
			t.Fatal(err)
		}
		reads = append(reads, githubIssueBaselineObservedSource{Path: relative,
			Operation: TaskGitHubIssueBaselineOperation{Kind: TaskGitHubIssueBaselineReadSource, Path: relative},
			Result:    cloudDSHMCPOutput{StructuredContent: encoded}})
	}
	remoteTree := githubIssueBaselineTreeNode{Path: "pkg", Mode: "040000", Type: "tree", SHA: "bb9d26c8c37aae03e3f9d4e90b7116f5accb7cab"}
	remoteFiles = append(remoteFiles, remoteTree)
	truncated := false
	treePayload, err := json.Marshal(githubIssueBaselineTree{SHA: rootTreeSHA, Truncated: &truncated, Tree: remoteFiles})
	if err != nil {
		t.Fatal(err)
	}
	treeResult := cloudDSHMCPOutput{StructuredContent: treePayload}

	matched := compareGitHubIssueBaselineWorkspace(context.Background(), syncService, current, commitSHA, rootTreeSHA, treeResult, reads)
	if !matched.Observed || !matched.Matches || matched.Reason != "" || matched.Revision != checkpoint ||
		hex.EncodeToString(matched.ManifestSHA) != initial.manifestSHA256 {
		t.Fatalf("complete source tree and Workspace copy comparison = %+v, want observed exact match", matched)
	}

	remoteTreePayload, err := json.Marshal(githubIssueBaselineTree{SHA: rootTreeSHA, Truncated: boolPointer(true), Tree: remoteFiles})
	if err != nil {
		t.Fatal(err)
	}
	truncatedResult := compareGitHubIssueBaselineWorkspace(context.Background(), syncService, current, commitSHA, rootTreeSHA,
		cloudDSHMCPOutput{StructuredContent: remoteTreePayload}, reads)
	if truncatedResult.Matches || truncatedResult.Observed || truncatedResult.Reason != "source_tree_is_not_complete" {
		t.Fatalf("truncated source tree comparison = %+v, want fail-closed incomplete result", truncatedResult)
	}
}

func baselineTestInt64Pointer(value int64) *int64 { return &value }

func boolPointer(value bool) *bool { return &value }
