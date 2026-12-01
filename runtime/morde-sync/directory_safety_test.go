package mordesync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDirectoryScopeIncludesAncestorsAndDescendantsOnly(t *testing.T) {
	scope := []string{"Project/Feature"}
	for _, test := range []struct {
		path string
		want bool
	}{
		{"project", true},
		{"PROJECT/feature", true},
		{"project/feature/notes.txt", true},
		{"project/features", false},
		{"other/project/feature", false},
	} {
		if got := InDirectoryScope(test.path, scope); got != test.want {
			t.Errorf("InDirectoryScope(%q) = %t, want %t", test.path, got, test.want)
		}
	}
}

func TestValidateDirectoryPathListRejectsUnsafeAndConflictingPaths(t *testing.T) {
	if err := ValidateDirectoryPathList([]string{"src/one", "src/two", "docs"}); err != nil {
		t.Fatalf("valid directory list: %v", err)
	}
	for _, paths := range [][]string{
		{"../outside"}, {"/absolute"}, {"CON"}, {"src/a", "src/A"},
		{"src", "src/child"}, {"src/child", "src"},
	} {
		if err := ValidateDirectoryPathList(paths); !errors.Is(err, ErrInvalidManifest) {
			t.Errorf("ValidateDirectoryPathList(%q) = %v, want invalid manifest", paths, err)
		}
	}
	for _, path := range []string{"../outside", "dir\\file", "COM1.txt", "folder/ending."} {
		if err := ValidateRelativePath(path); !errors.Is(err, ErrUnsafePath) {
			t.Errorf("ValidateRelativePath(%q) = %v, want unsafe path", path, err)
		}
	}
}

func TestScanOpenedRootStaysBoundToAuthorizedDirectory(t *testing.T) {
	parent := t.TempDir()
	selected := filepath.Join(parent, "selected")
	if err := os.Mkdir(selected, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(selected, "authorized.txt"), []byte("authorized"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(selected)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.Rename(selected, filepath.Join(parent, "original")); err != nil {
		t.Skipf("cannot rename an open directory on this platform: %v", err)
	}
	if err := os.Mkdir(selected, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(selected, "replacement.txt"), []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest, err := ScanOpenedRoot(context.Background(), root, nil)
	if err != nil || len(manifest.Files) != 1 || manifest.Files[0].Path != "authorized.txt" || manifest.Files[0].SHA256 != digest([]byte("authorized")) {
		t.Fatalf("scan of opened root = %#v, %v", manifest.Files, err)
	}
	if _, err := root.Stat("authorized.txt"); err != nil {
		t.Fatalf("ScanOpenedRoot closed the caller's root: %v", err)
	}
	if _, err := ScanOpenedRoot(nil, root, nil); err == nil {
		t.Fatal("scan accepted a nil context")
	}
	if _, err := ScanOpenedRoot(context.Background(), nil, nil); err == nil {
		t.Fatal("scan accepted a nil root")
	}
}

func TestVerifyExistingSymlinkDoesNotFollowOrReplaceTarget(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	target := "../missing.txt"
	link := filepath.Join(root, "nested", "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	modified := time.Date(2024, 3, 2, 1, 0, 0, 0, time.UTC)
	file := File{Path: "nested/link", Kind: FileKindSymlink, SymlinkTarget: target,
		Size: int64(len(target)), SHA256: digest([]byte(target)), ModTimeKnown: true, ModTimeNS: modified.UnixNano()}
	if err := VerifyExistingSymlink(context.Background(), root, file); err != nil {
		t.Fatalf("verify dangling symlink: %v", err)
	}
	info, err := os.Lstat(link)
	if err != nil || info.ModTime().UnixNano() != modified.UnixNano() {
		t.Fatalf("symlink timestamp = %v, %v", info, err)
	}
	changed := file
	changed.SymlinkTarget = "../different.txt"
	changed.Size = int64(len(changed.SymlinkTarget))
	changed.SHA256 = digest([]byte(changed.SymlinkTarget))
	if err := VerifyExistingSymlink(context.Background(), root, changed); !errors.Is(err, ErrDestinationChange) {
		t.Fatalf("changed symlink target error = %v", err)
	}
	if actual, err := os.Readlink(link); err != nil || actual != target {
		t.Fatalf("symlink changed during verification: %q, %v", actual, err)
	}
	if err := VerifyExistingSymlink(nil, root, file); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("nil context error = %v", err)
	}
	file.Path = "nested/missing"
	if err := VerifyExistingSymlink(context.Background(), root, file); !errors.Is(err, ErrDestinationChange) {
		t.Fatalf("missing symlink error = %v", err)
	}
}

func TestDirectoryMetadataMapUsesCaseInsensitiveKeys(t *testing.T) {
	values := []Directory{{Path: "Src", Mode: 0o750}, {Path: "docs", Mode: 0o700}}
	got := DirectoryMetadataMap(values)
	if len(got) != 2 || got["src"].Path != "Src" || got["src"].Mode != 0o750 || got["docs"].Mode != 0o700 {
		t.Fatalf("directory metadata map = %#v", got)
	}
}
