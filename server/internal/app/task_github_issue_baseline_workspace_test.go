package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
	"morde/server/internal/storage/workspacecurrent"
)

type githubBaselineTestBlocks map[string][]byte

// The synthetic directory adapter cannot inspect native metadata. These
// fixtures explicitly assume empty metadata and use a verifier stub; only the
// separate Linux test exercises the real current-directory verifier.
func githubBaselineAssumeEmptyMetadataForFixture(t *testing.T, snapshot *workspaceLiveSnapshot) {
	t.Helper()
	for index := range snapshot.files {
		snapshot.files[index].MetadataKnown = true
	}
	for index := range snapshot.directories {
		snapshot.directories[index].MetadataKnown = true
	}
	digest, err := workspace.ManifestTreeWithMetadataSHA256(snapshot.files, snapshot.emptyDirectories, snapshot.directories)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.manifestSHA256 = digest
}

func TestGitHubBaselineRejectsUnknownNativeMetadata(t *testing.T) {
	base := workspaceLiveSnapshot{files: []workspace.File{{Path: "a", Kind: workspace.FileKindRegular, Mode: 0o644, MetadataKnown: true}},
		directories: []workspace.Directory{{Path: ".", MetadataKnown: true}}}
	if err := validateGitHubBaselineWorkspaceMetadata(base); err != nil {
		t.Fatal(err)
	}
	unknownFile := base
	unknownFile.files = append([]workspace.File(nil), base.files...)
	unknownFile.files[0].MetadataKnown = false
	unknownRoot := base
	unknownRoot.directories = []workspace.Directory{{Path: "."}}
	missingRoot := base
	missingRoot.directories = nil
	for name, snapshot := range map[string]workspaceLiveSnapshot{"file": unknownFile, "root": unknownRoot, "absent root": missingRoot} {
		if err := validateGitHubBaselineWorkspaceMetadata(snapshot); err == nil {
			t.Errorf("accepted %s with unknown native metadata", name)
		}
	}
}

func (blocks githubBaselineTestBlocks) Open(_ string, digest string) (io.ReadCloser, error) {
	content, exists := blocks[digest]
	if !exists {
		return nil, os.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(content)), nil
}

func TestCompareGitHubIssueBaselineWorkspaceRequiresAndAcceptsCompleteSourceCopy(t *testing.T) {
	const (
		ownerID     = "u1234567"
		workspaceID = "w1234567"
		commitSHA   = "2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab"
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
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("Git is required as an independent tree object oracle")
	}
	gitDir := filepath.Join(t.TempDir(), "repo.git")
	runGit := func(args ...string) string {
		t.Helper()
		command := exec.Command(git, args...)
		command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
		output, runErr := command.CombinedOutput()
		if runErr != nil {
			t.Fatalf("git %v: %v: %s", args, runErr, output)
		}
		return strings.TrimSpace(string(output))
	}
	runGit("init", "--bare", "--quiet", gitDir)
	gitArgs := []string{"-c", "core.autocrlf=false", "--git-dir", gitDir, "--work-tree", root}
	runGit(append(gitArgs, "add", "--all")...)
	rootTreeSHA := runGit(append(gitArgs, "write-tree")...)
	pkgTreeSHA := runGit(append(gitArgs, "rev-parse", rootTreeSHA+":pkg")...)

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
	githubBaselineAssumeEmptyMetadataForFixture(t, &initial)
	syncService.store = &syncServiceStore{workspace: workspace.Workspace{ID: workspaceID},
		snapshots:               map[int64][]workspace.File{checkpoint: initial.files},
		emptyDirectorySnapshots: map[int64][]string{checkpoint: initial.emptyDirectories},
		directorySnapshots:      map[int64][]workspace.Directory{checkpoint: initial.directories}}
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
	remoteTree := githubIssueBaselineTreeNode{Path: "pkg", Mode: "040000", Type: "tree", SHA: pkgTreeSHA}
	remoteFiles = append(remoteFiles, remoteTree)
	truncated := false
	treePayload, err := json.Marshal(githubIssueBaselineTree{SHA: rootTreeSHA, Truncated: &truncated, Tree: remoteFiles})
	if err != nil {
		t.Fatal(err)
	}
	treeResult := cloudDSHMCPOutput{StructuredContent: treePayload}

	matched := compareGitHubIssueBaselineWorkspace(context.Background(), syncService, current, commitSHA, rootTreeSHA, treeResult, reads)
	if !matched.Observed || !matched.Matches || matched.Method != "git_tree_sha1_v1" || matched.Reason != "" || matched.Revision != checkpoint ||
		hex.EncodeToString(matched.ManifestSHA) != initial.manifestSHA256 {
		t.Fatalf("complete source tree and Workspace copy comparison = %+v, want observed exact match", matched)
	}
	// Even complete individual source reads do not justify an inconsistent
	// root SHA supplied by a connector.
	fakeRoot := "aa9d26c8c37aae03e3f9d4e90b7116f5accb7cab"
	fakeRootPayload, err := json.Marshal(githubIssueBaselineTree{SHA: fakeRoot, Truncated: boolPointer(false), Tree: remoteFiles})
	if err != nil {
		t.Fatal(err)
	}
	if got := compareGitHubIssueBaselineWorkspace(context.Background(), syncService, current, commitSHA, fakeRoot,
		cloudDSHMCPOutput{StructuredContent: fakeRootPayload}, reads); got.Matches || got.Reason != "workspace_git_tree_does_not_match_pinned_root" {
		t.Fatalf("individual source reads accepted a false root SHA: %+v", got)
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

func TestCompareGitHubIssueBaselineWorkspaceUsesGitTreeForUnfetchedFiles(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("Git is required as an independent tree object oracle")
	}
	root := t.TempDir()
	gitDir := filepath.Join(t.TempDir(), "repo.git")
	runGit := func(args ...string) string {
		t.Helper()
		command := exec.Command(git, args...)
		command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
		output, runErr := command.CombinedOutput()
		if runErr != nil {
			t.Fatalf("git %v: %v: %s", args, runErr, output)
		}
		return strings.TrimSpace(string(output))
	}
	runGit("init", "--bare", "--quiet", gitDir)
	readme := []byte("# independently checked baseline\n")
	if err := os.WriteFile(filepath.Join(root, "README.md"), readme, 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 69; i++ {
		relative := fmt.Sprintf("a/sub%d/file%03d.go", i%3, i)
		absolute := filepath.Join(root, filepath.FromSlash(relative))
		if err := os.MkdirAll(filepath.Dir(absolute), 0o755); err != nil {
			t.Fatal(err)
		}
		mode := os.FileMode(0o644)
		if i == 0 {
			mode = 0o755
		}
		if err := os.WriteFile(absolute, []byte(fmt.Sprintf("package sub%d // %d\n", i%3, i)), mode); err != nil {
			t.Fatal(err)
		}
	}
	// Git sorts a directory using a trailing slash, which differs from sorting
	// its bare name against these regular files.
	for _, name := range []string{"a.c", "a0"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitArgs := []string{"-c", "core.autocrlf=false", "--git-dir", gitDir, "--work-tree", root}
	runGit(append(gitArgs, "add", "--all")...)
	rootTreeSHA := runGit(append(gitArgs, "write-tree")...)
	listing := runGit(append(gitArgs, "ls-tree", "-r", "-t", "-l", rootTreeSHA)...)
	var nodes []githubIssueBaselineTreeNode
	for _, line := range strings.Split(listing, "\n") {
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			t.Fatalf("invalid Git tree row: %q", line)
		}
		fields := strings.Fields(parts[0])
		if len(fields) != 4 {
			t.Fatalf("invalid Git tree metadata: %q", line)
		}
		node := githubIssueBaselineTreeNode{Path: parts[1], Mode: fields[0], Type: fields[1], SHA: fields[2]}
		if fields[3] != "-" {
			size, parseErr := strconv.ParseInt(fields[3], 10, 64)
			if parseErr != nil {
				t.Fatal(parseErr)
			}
			node.Size = &size
		}
		nodes = append(nodes, node)
	}
	const ownerID, workspaceID, commitSHA = "u1234567", "w1234567", "2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab"
	const checkpoint = int64(7)
	directory := cloudDSHLiveWorkspaceDirectory{root: root}
	store := &syncServiceStore{workspace: workspace.Workspace{ID: workspaceID},
		snapshots: make(map[int64][]workspace.File), emptyDirectorySnapshots: make(map[int64][]string),
		directorySnapshots: make(map[int64][]workspace.Directory)}
	syncService := &WorkspaceSyncService{store: store, currentDirectory: directory, maxOwnerBytes: 1 << 20}
	syncService.currentRevision = func(string, string) (int64, bool, error) { return checkpoint, true, nil }
	syncService.verifyCurrent = func(context.Context, string, string, []workspace.File, []string, []workspace.Directory) (bool, error) {
		return true, nil
	}
	makeTask := func() task.Task {
		t.Helper()
		snapshot, snapshotErr := readWorkspaceLiveSnapshot(context.Background(), directory, ownerID, workspaceID, 1<<20)
		if snapshotErr != nil {
			t.Fatal(snapshotErr)
		}
		githubBaselineAssumeEmptyMetadataForFixture(t, &snapshot)
		store.snapshots[checkpoint] = snapshot.files
		store.emptyDirectorySnapshots[checkpoint] = snapshot.emptyDirectories
		store.directorySnapshots[checkpoint] = snapshot.directories
		digest, decodeErr := hex.DecodeString(snapshot.manifestSHA256)
		if decodeErr != nil {
			t.Fatal(decodeErr)
		}
		return task.Task{OwnerID: ownerID, WorkspaceID: workspaceID, InputRevision: baselineTestInt64Pointer(checkpoint),
			WorkspaceCheckpointRevision: baselineTestInt64Pointer(checkpoint), ContextDigest: digest}
	}
	contentSize := int64(len(readme))
	readContent, err := json.Marshal(githubIssueBaselineFileContent{Path: "README.md", SHA: githubBlobSHA1(readme),
		Size: &contentSize, Content: string(readme), Encoding: "utf-8"})
	if err != nil {
		t.Fatal(err)
	}
	reads := []githubIssueBaselineObservedSource{{Path: "README.md",
		Operation: TaskGitHubIssueBaselineOperation{Kind: TaskGitHubIssueBaselineReadSource, Path: "README.md"},
		Result:    cloudDSHMCPOutput{StructuredContent: readContent}}}
	compare := func(taskValue task.Task, treeSHA string, treeNodes []githubIssueBaselineTreeNode, sourceReads []githubIssueBaselineObservedSource) githubIssueBaselineWorkspaceComparison {
		t.Helper()
		payload, marshalErr := json.Marshal(githubIssueBaselineTree{SHA: treeSHA, Truncated: boolPointer(false), Tree: treeNodes})
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		return compareGitHubIssueBaselineWorkspace(context.Background(), syncService, taskValue, commitSHA, treeSHA,
			cloudDSHMCPOutput{StructuredContent: payload}, sourceReads)
	}
	current := makeTask()
	matched := compare(current, rootTreeSHA, nodes, reads)
	if !matched.Observed || !matched.Matches || matched.Method != "git_tree_sha1_v1" {
		t.Fatalf("complete Git tree with one approved source read = %+v", matched)
	}
	missingTruncatedFlag, err := json.Marshal(githubIssueBaselineTree{SHA: rootTreeSHA, Tree: nodes})
	if err != nil {
		t.Fatal(err)
	}
	if got := compareGitHubIssueBaselineWorkspace(context.Background(), syncService, current, commitSHA, rootTreeSHA,
		cloudDSHMCPOutput{StructuredContent: missingTruncatedFlag}, reads); got.Matches || got.Reason != "source_tree_is_not_complete" {
		t.Fatalf("source tree without completeness flag was accepted: %+v", got)
	}
	changedTree := append([]githubIssueBaselineTreeNode(nil), nodes...)
	for index := range changedTree {
		if changedTree[index].Type == "tree" {
			changedTree[index].SHA = strings.Repeat("0", 40)
			break
		}
	}
	if got := compare(current, rootTreeSHA, changedTree, reads); got.Matches {
		t.Fatalf("mismatched source subtree was accepted: %+v", got)
	}
	if got := compare(current, rootTreeSHA, nodes[1:], reads); got.Matches {
		t.Fatalf("missing source tree entry was accepted: %+v", got)
	}
	changedMode := append([]githubIssueBaselineTreeNode(nil), nodes...)
	for index := range changedMode {
		if changedMode[index].Type == "blob" {
			changedMode[index].Mode = "100755"
			if nodes[index].Mode == "100755" {
				changedMode[index].Mode = "100644"
			}
			break
		}
	}
	if got := compare(current, rootTreeSHA, changedMode, reads); got.Matches {
		t.Fatalf("changed source file mode was accepted: %+v", got)
	}
	badReads := append([]githubIssueBaselineObservedSource(nil), reads...)
	badReads[0].Result.StructuredContent = []byte(`{"path":"README.md","sha":"bad","size":1,"content":"x"}`)
	if got := compare(current, rootTreeSHA, nodes, badReads); got.Matches {
		t.Fatalf("mismatched approved source read was accepted: %+v", got)
	}
	extraReads := append(append([]githubIssueBaselineObservedSource(nil), reads...), githubIssueBaselineObservedSource{
		Path: "missing.go", Operation: TaskGitHubIssueBaselineOperation{Kind: TaskGitHubIssueBaselineReadSource, Path: "missing.go"}})
	if got := compare(current, rootTreeSHA, nodes, extraReads); got.Matches {
		t.Fatalf("source read outside the snapshot was accepted: %+v", got)
	}
	checks := 0
	syncService.verifyCurrent = func(context.Context, string, string, []workspace.File, []string, []workspace.Directory) (bool, error) {
		checks++
		return checks == 1, nil
	}
	if got := compare(current, rootTreeSHA, nodes, reads); got.Matches || got.Reason != "workspace_copy_changed_during_source_comparison" {
		t.Fatalf("Workspace change during comparison was accepted: %+v", got)
	}
	syncService.verifyCurrent = func(context.Context, string, string, []workspace.File, []string, []workspace.Directory) (bool, error) {
		return true, nil
	}
	if err := os.WriteFile(filepath.Join(root, "a", "sub0", "file000.go"), []byte("changed\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := compare(makeTask(), rootTreeSHA, nodes, reads); got.Matches || got.Reason != "workspace_git_tree_does_not_match_pinned_root" {
		t.Fatalf("changed Workspace was accepted at old Git root: %+v", got)
	}
}

func TestCompareGitHubIssueBaselineWorkspaceUsesActualCurrentVerifier(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the Workspace current store requires Linux safe file reads")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("Git is required as an independent tree object oracle")
	}
	const ownerID, workspaceID, commitSHA = "u1234567", "w1234567", "2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab"
	const checkpoint = int64(7)
	contents := map[string][]byte{"README.md": []byte("first\n"), "main.go": []byte("package main\n")}
	blocks := githubBaselineTestBlocks{}
	files := make([]workspace.File, 0, len(contents))
	nodes := make([]githubIssueBaselineTreeNode, 0, len(contents))
	gitRoot := t.TempDir()
	for name, content := range contents {
		if err := os.WriteFile(filepath.Join(gitRoot, name), content, 0o644); err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(content)
		sha := hex.EncodeToString(digest[:])
		blocks[sha] = content
		files = append(files, workspace.File{Path: name, Kind: workspace.FileKindRegular, SizeBytes: int64(len(content)),
			SHA256: sha, Mode: 0o644, MetadataKnown: true, Chunks: []workspace.Chunk{{SHA256: sha, SizeBytes: int64(len(content))}}})
		size := int64(len(content))
		nodes = append(nodes, githubIssueBaselineTreeNode{Path: name, Mode: "100644", Type: "blob", SHA: githubBlobSHA1(content), Size: &size})
	}
	const linkPath, linkTarget = "readme-link", "README.md"
	if err := os.Symlink(linkTarget, filepath.Join(gitRoot, linkPath)); err != nil {
		t.Fatal(err)
	}
	linkDigest := sha256.Sum256([]byte(linkTarget))
	linkSize := int64(len(linkTarget))
	files = append(files, workspace.File{Path: linkPath, Kind: workspace.FileKindSymlink, SymlinkTarget: linkTarget,
		SizeBytes: linkSize, SHA256: hex.EncodeToString(linkDigest[:]), Mode: 0, MetadataKnown: true, Chunks: []workspace.Chunk{}})
	nodes = append(nodes, githubIssueBaselineTreeNode{Path: linkPath, Mode: "120000", Type: "blob", SHA: githubBlobSHA1([]byte(linkTarget)), Size: &linkSize})
	gitDir := filepath.Join(t.TempDir(), "repo.git")
	runGit := func(args ...string) string {
		t.Helper()
		command := exec.Command(git, args...)
		command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
		output, runErr := command.CombinedOutput()
		if runErr != nil {
			t.Fatalf("git %v: %v: %s", args, runErr, output)
		}
		return strings.TrimSpace(string(output))
	}
	runGit("init", "--bare", "--quiet", gitDir)
	gitArgs := []string{"-c", "core.autocrlf=false", "--git-dir", gitDir, "--work-tree", gitRoot}
	runGit(append(gitArgs, "add", "--all")...)
	rootTreeSHA := runGit(append(gitArgs, "write-tree")...)
	rootMetadata := []workspace.Directory{{Path: ".", MetadataKnown: true}}
	currentRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	currentStore, err := workspacecurrent.Open(filepath.Join(currentRoot, "current"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = currentStore.Close() })
	if err := currentStore.Materialize(context.Background(), ownerID, workspaceID, checkpoint, files, nil, rootMetadata, blocks); err != nil {
		t.Fatal(err)
	}
	manifestSHA, err := workspace.ManifestTreeWithMetadataSHA256(files, nil, rootMetadata)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := hex.DecodeString(manifestSHA)
	if err != nil {
		t.Fatal(err)
	}
	store := &syncServiceStore{workspace: workspace.Workspace{ID: workspaceID}, snapshots: map[int64][]workspace.File{checkpoint: files},
		directorySnapshots: map[int64][]workspace.Directory{checkpoint: rootMetadata}}
	syncService := &WorkspaceSyncService{store: store, currentDirectory: currentStore, currentRevision: currentStore.CurrentRevision,
		verifyCurrent: currentStore.MatchesManifest, maxOwnerBytes: 1 << 20}
	current := task.Task{OwnerID: ownerID, WorkspaceID: workspaceID, InputRevision: baselineTestInt64Pointer(checkpoint),
		WorkspaceCheckpointRevision: baselineTestInt64Pointer(checkpoint), ContextDigest: digest}
	treePayload, err := json.Marshal(githubIssueBaselineTree{SHA: rootTreeSHA, Truncated: boolPointer(false), Tree: nodes})
	if err != nil {
		t.Fatal(err)
	}
	size := int64(len(contents["README.md"]))
	readContent, err := json.Marshal(githubIssueBaselineFileContent{Path: "README.md", SHA: githubBlobSHA1(contents["README.md"]),
		Size: &size, Content: string(contents["README.md"]), Encoding: "utf-8"})
	if err != nil {
		t.Fatal(err)
	}
	reads := []githubIssueBaselineObservedSource{{Path: "README.md",
		Operation: TaskGitHubIssueBaselineOperation{Kind: TaskGitHubIssueBaselineReadSource, Path: "README.md"},
		Result:    cloudDSHMCPOutput{StructuredContent: readContent}}}
	compare := func() githubIssueBaselineWorkspaceComparison {
		return compareGitHubIssueBaselineWorkspace(context.Background(), syncService, current, commitSHA, rootTreeSHA,
			cloudDSHMCPOutput{StructuredContent: treePayload}, reads)
	}
	if got := compare(); !got.Observed || !got.Matches || got.Method != "git_tree_sha1_v1" {
		t.Fatalf("real Workspace verifier rejected its own immutable input: %+v", got)
	}
	ownerDigest := sha256.Sum256([]byte(ownerID))
	workspaceRoot := filepath.Join(currentRoot, "current", hex.EncodeToString(ownerDigest[:]), workspaceID)
	if err := os.Remove(filepath.Join(workspaceRoot, linkPath)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("main.go", filepath.Join(workspaceRoot, linkPath)); err != nil {
		t.Fatal(err)
	}
	if got := compare(); got.Matches || got.Reason != "workspace_copy_changed_during_comparison" {
		t.Fatalf("real Workspace verifier accepted a changed link target: %+v", got)
	}
	if err := os.Remove(filepath.Join(workspaceRoot, linkPath)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(linkTarget, filepath.Join(workspaceRoot, linkPath)); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(workspaceRoot, "main.go")
	if err := os.WriteFile(target, []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := compare(); got.Matches || got.Reason != "workspace_copy_changed_during_comparison" {
		t.Fatalf("real Workspace verifier accepted a changed projection: %+v", got)
	}
}

// This optional operator-side probe checks a public frozen tree and local
// archive. It does not create approved MCP operations or an end-to-end Task.
func TestCompareGitHubIssueBaselineLocalFrozenTree(t *testing.T) {
	root, treePath, commitSHA := os.Getenv("MORDE_B01_FROZEN_WORKTREE"), os.Getenv("MORDE_B01_FROZEN_TREE_JSON"), os.Getenv("MORDE_B01_FROZEN_COMMIT")
	if root == "" || treePath == "" || commitSHA == "" {
		t.Skip("set the local frozen worktree, tree JSON, and commit to run the operator-side probe")
	}
	const ownerID, workspaceID = "u1234567", "w1234567"
	const checkpoint = int64(7)
	treeBytes, err := os.ReadFile(treePath)
	if err != nil {
		t.Fatal(err)
	}
	var tree githubIssueBaselineTree
	if err := json.Unmarshal(treeBytes, &tree); err != nil || !validGitHubIssueBaselineSHA(tree.SHA) {
		t.Fatalf("invalid frozen tree: %v", err)
	}
	directory := cloudDSHLiveWorkspaceDirectory{root: root}
	snapshot, err := readWorkspaceLiveSnapshot(context.Background(), directory, ownerID, workspaceID, 1<<30)
	if err != nil || len(snapshot.blockedPaths) != 0 || len(snapshot.files) < 2 {
		t.Fatalf("frozen Workspace scan unavailable or incomplete: %v", err)
	}
	githubBaselineAssumeEmptyMetadataForFixture(t, &snapshot)
	inputDigest, err := hex.DecodeString(snapshot.manifestSHA256)
	if err != nil {
		t.Fatal(err)
	}
	store := &syncServiceStore{workspace: workspace.Workspace{ID: workspaceID},
		snapshots:               map[int64][]workspace.File{checkpoint: snapshot.files},
		emptyDirectorySnapshots: map[int64][]string{checkpoint: snapshot.emptyDirectories},
		directorySnapshots:      map[int64][]workspace.Directory{checkpoint: snapshot.directories}}
	syncService := &WorkspaceSyncService{store: store, currentDirectory: directory, maxOwnerBytes: 1 << 30,
		currentRevision: func(string, string) (int64, bool, error) { return checkpoint, true, nil },
		verifyCurrent: func(context.Context, string, string, []workspace.File, []string, []workspace.Directory) (bool, error) {
			return true, nil
		}}
	file := snapshot.files[0]
	content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file.Path)))
	if err != nil {
		t.Fatal(err)
	}
	size := int64(len(content))
	source, err := json.Marshal(githubIssueBaselineFileContent{Path: file.Path, SHA: githubBlobSHA1(content), Size: &size,
		Content: base64.StdEncoding.EncodeToString(content), Encoding: "base64"})
	if err != nil {
		t.Fatal(err)
	}
	reads := []githubIssueBaselineObservedSource{{Path: file.Path,
		Operation: TaskGitHubIssueBaselineOperation{Kind: TaskGitHubIssueBaselineReadSource, Path: file.Path},
		Result:    cloudDSHMCPOutput{StructuredContent: source}}}
	current := task.Task{OwnerID: ownerID, WorkspaceID: workspaceID, InputRevision: baselineTestInt64Pointer(checkpoint),
		WorkspaceCheckpointRevision: baselineTestInt64Pointer(checkpoint), ContextDigest: inputDigest}
	got := compareGitHubIssueBaselineWorkspace(context.Background(), syncService, current, commitSHA, tree.SHA,
		cloudDSHMCPOutput{StructuredContent: treeBytes}, reads)
	if !got.Observed || !got.Matches || got.Method != "git_tree_sha1_v1" {
		t.Fatalf("frozen local Git tree comparison = %+v", got)
	}
	t.Logf("matched %d frozen files and %d directories to tree %s; one source read was synthesized locally",
		len(snapshot.files), len(snapshot.directories), tree.SHA)
}

func baselineTestInt64Pointer(value int64) *int64 { return &value }

func boolPointer(value bool) *bool { return &value }
