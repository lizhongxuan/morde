package client

import (
	"slices"
	"testing"

	mordesync "morde-sync"
)

func TestFilterManifestKeepsSelectedFilesAndDirectoryAncestors(t *testing.T) {
	manifest := mordesync.Manifest{
		FileCount: 3, TotalBytes: 12,
		Files: []mordesync.File{
			{Path: "Project/Feature/a.txt", Size: 3},
			{Path: "Project/Feature/nested/b.txt", Size: 4},
			{Path: "Project/Features/other.txt", Size: 5},
		},
		EmptyDirectories: []string{"Project/Feature/empty", "Project/Features/empty"},
		Directories: []mordesync.Directory{
			{Path: "Project"}, {Path: "Project/Feature"}, {Path: "Project/Feature/nested"}, {Path: "Project/Features"},
		},
	}
	filtered := filterManifest(manifest, []string{"project/feature"})
	if filtered.FileCount != 2 || filtered.TotalBytes != 7 || len(filtered.Files) != 2 ||
		filtered.Files[0].Path != "Project/Feature/a.txt" || filtered.Files[1].Path != "Project/Feature/nested/b.txt" {
		t.Fatalf("filtered file inventory = %#v", filtered)
	}
	if !slices.Equal(filtered.EmptyDirectories, []string{"Project/Feature/empty"}) {
		t.Fatalf("filtered empty directories = %#v", filtered.EmptyDirectories)
	}
	var directories []string
	for _, directory := range filtered.Directories {
		directories = append(directories, directory.Path)
	}
	if !slices.Equal(directories, []string{"Project", "Project/Feature", "Project/Feature/nested"}) {
		t.Fatalf("filtered directory metadata = %#v", directories)
	}
}

func TestMissingBaselineDirectoriesKeepsDirectoriesWithNewChildren(t *testing.T) {
	baseline := mordesync.Manifest{EmptyDirectories: []string{"project/was-empty", "project/deleted", "other/untouched"}}
	local := mordesync.Manifest{Files: []mordesync.File{{Path: "Project/was-empty/new.txt"}}}
	deleted := missingBaselineDirectories(baseline, local, []string{"project"})
	if !slices.Equal(deleted, []string{"project/deleted"}) {
		t.Fatalf("deleted directories = %#v, want only the removed in-scope directory", deleted)
	}
}

func TestCompareManifestConflictsIdentifiesMissingFilesAndDirectoryCaseChanges(t *testing.T) {
	local := mordesync.Manifest{
		Files:            []mordesync.File{makeFile("local.txt", []byte("local")), makeFile("same.txt", []byte("same"))},
		EmptyDirectories: []string{"Docs"},
	}
	remote := mordesync.Manifest{
		Files:            []mordesync.File{makeFile("remote.txt", []byte("remote")), makeFile("same.txt", []byte("same"))},
		EmptyDirectories: []string{"docs"},
	}
	conflicts := compareManifestConflicts(local, remote)
	if len(conflicts) != 3 {
		t.Fatalf("conflicts = %#v", conflicts)
	}
	if conflicts[0].Path != "local.txt" || conflicts[0].Reason != "content_changed" || conflicts[0].LocalSHA256 == nil || conflicts[0].RemoteSHA256 != nil {
		t.Errorf("local-only conflict = %#v", conflicts[0])
	}
	if conflicts[1].Path != "remote.txt" || conflicts[1].Reason != "content_changed" || conflicts[1].LocalSHA256 != nil || conflicts[1].RemoteSHA256 == nil {
		t.Errorf("remote-only conflict = %#v", conflicts[1])
	}
	if conflicts[2].Path != "docs" || conflicts[2].Reason != "case_collision" {
		t.Errorf("directory case conflict = %#v", conflicts[2])
	}
}
