package skillimport

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestNormalizeBundleCanonicalizesPathsAndDigest(t *testing.T) {
	first := []FileInput{
		{Path: "./assets//notes.txt", Content: []byte("notes")},
		{Path: "SKILL.md", Content: []byte("---\nname: Weekly review\ndescription: Review weekly work\n---\nSee [notes](assets/notes.txt).")},
	}
	second := []FileInput{first[1], first[0]}
	bundleA, infoA, digestA, totalA, err := NormalizeBundle(first)
	if err != nil {
		t.Fatalf("NormalizeBundle() error = %v", err)
	}
	bundleB, infoB, digestB, totalB, err := NormalizeBundle(second)
	if err != nil {
		t.Fatalf("NormalizeBundle() reordered error = %v", err)
	}
	if digestA != digestB || totalA != totalB || len(infoA) != 2 || len(infoB) != 2 ||
		bundleA.Name != "Weekly review" || bundleA.Description != "Review weekly work" ||
		bundleB.Files[0].Path != "SKILL.md" || bundleA.Files[1].Path != "assets/notes.txt" {
		t.Fatalf("normalized bundles differ: %+v %+v %s %s", bundleA, bundleB, digestA, digestB)
	}
	encoded, err := json.Marshal(bundleA.Files)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeBundle(encoded, digestA)
	if err != nil || decoded.Name != bundleA.Name || !bytes.Equal(decoded.Files[0].Content, bundleA.Files[0].Content) {
		t.Fatalf("DecodeBundle() = %+v, %v", decoded, err)
	}
	if _, err := DecodeBundle(encoded, strings.Repeat("0", 64)); err == nil {
		t.Fatal("DecodeBundle accepted a different manifest digest")
	}
}

func TestNormalizeBundleRejectsUnsafePathsAndDuplicates(t *testing.T) {
	valid := func(path string) []FileInput {
		return []FileInput{{Path: "SKILL.md", Content: []byte("# Skill")}, {Path: path, Content: []byte("resource")}}
	}
	tests := []struct {
		name  string
		files []FileInput
	}{
		{name: "absolute", files: valid("/tmp/notes.txt")},
		{name: "traversal", files: valid("../notes.txt")},
		{name: "windows separator", files: valid(`assets\\notes.txt`)},
		{name: "drive path", files: valid("C:/notes.txt")},
		{name: "empty normalized", files: valid("././")},
		{name: "duplicate after normalization", files: []FileInput{
			{Path: "SKILL.md", Content: []byte("# Skill")},
			{Path: "./assets//readme.txt", Content: []byte("one")},
			{Path: "assets/readme.txt", Content: []byte("two")},
		}},
		{name: "case collision", files: []FileInput{
			{Path: "SKILL.md", Content: []byte("# Skill")},
			{Path: "Assets/readme.txt", Content: []byte("one")},
			{Path: "assets/readme.txt", Content: []byte("two")},
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, _, _, _, err := NormalizeBundle(test.files); err == nil {
				t.Fatal("NormalizeBundle() accepted unsafe input")
			}
		})
	}
}

func TestNormalizeBundleEnforcesFileAndByteLimits(t *testing.T) {
	tooMany := make([]FileInput, 0, MaxFiles+1)
	tooMany = append(tooMany, FileInput{Path: "SKILL.md", Content: []byte("# Skill")})
	for i := 1; i < MaxFiles+1; i++ {
		tooMany = append(tooMany, FileInput{Path: "assets/file" + string(rune('a'+i)) + ".txt", Content: []byte("x")})
	}
	if _, _, _, _, err := NormalizeBundle(tooMany); err == nil {
		t.Fatal("NormalizeBundle accepted too many files")
	}
	if _, _, _, _, err := NormalizeBundle([]FileInput{{Path: "SKILL.md", Content: bytes.Repeat([]byte("x"), int(MaxSkillFileBytes+1))}}); err == nil {
		t.Fatal("NormalizeBundle accepted an oversized SKILL.md")
	}
	if _, _, _, _, err := NormalizeBundle([]FileInput{
		{Path: "SKILL.md", Content: []byte("# Skill")},
		{Path: "assets/a.txt", Content: bytes.Repeat([]byte("a"), int(MaxFileBytes+1))},
	}); err == nil {
		t.Fatal("NormalizeBundle accepted an oversized file")
	}
	if _, _, _, _, err := NormalizeBundle([]FileInput{
		{Path: "SKILL.md", Content: []byte("# Skill")},
		{Path: "assets/a.bin", Content: bytes.Repeat([]byte("a"), int(MaxBundleBytes))},
	}); err == nil {
		t.Fatal("NormalizeBundle accepted an oversized package")
	}
}

func TestNormalizeBundleRequiresExactlyOneRootSkillFile(t *testing.T) {
	for _, files := range [][]FileInput{
		{{Path: "README.md", Content: []byte("# Readme")}},
		{{Path: "skills/SKILL.md", Content: []byte("# Nested")}},
		{{Path: "SKILL.md", Content: []byte("# One")}, {Path: "skills/SKILL.md", Content: []byte("# Two")}},
	} {
		if _, _, _, _, err := NormalizeBundle(files); err == nil {
			t.Fatalf("NormalizeBundle accepted manifest without exactly one root SKILL.md: %+v", files)
		}
	}
}

func TestNormalizeBundleRejectsExternalAndDangerousResourceReferences(t *testing.T) {
	tests := []string{
		"[remote](https://example.test/script.md)",
		"![remote](//example.test/image.png)",
		"[unsafe](javascript:alert(1))",
		"<img src=\"data:image/svg+xml,bad\">",
		"<img srcset=\"https://example.test/image.png 2x\">",
		"<img style=\"background:url(https://example.test/image.png)\">",
		"<img onerror=\"alert(1)\">",
		"<script src=\"assets/local.js\"></script>",
		"<iframe src=\"https://example.test\"></iframe>",
		"<style>@import url(https://example.test/style.css);</style>",
	}
	for _, content := range tests {
		t.Run(content, func(t *testing.T) {
			if _, _, _, _, err := NormalizeBundle([]FileInput{{Path: "SKILL.md", Content: []byte(content)}}); err == nil {
				t.Fatal("NormalizeBundle accepted an external or active reference")
			}
		})
	}
	for _, content := range []string{"[missing](assets/missing.txt)", "[escape](../outside.txt)"} {
		if _, _, _, _, err := NormalizeBundle([]FileInput{{Path: "SKILL.md", Content: []byte(content)}}); err == nil {
			t.Fatalf("NormalizeBundle accepted a broken local resource %q", content)
		}
	}
}

func TestNormalizeBundleAllowsBundledLocalResources(t *testing.T) {
	files := []FileInput{
		{Path: "SKILL.md", Content: []byte("![diagram](assets/diagram.svg)\nSee [notes](assets/notes.md#overview).")},
		{Path: "assets/diagram.svg", Content: []byte(`<svg><image href="diagram.png"/></svg>`)},
		{Path: "assets/diagram.png", Content: []byte("image bytes")},
		{Path: "assets/notes.md", Content: []byte("# Notes")},
	}
	if _, _, _, _, err := NormalizeBundle(files); err != nil {
		t.Fatalf("NormalizeBundle rejected bundled local resources: %v", err)
	}
}

func TestPreviewAndSkillValidation(t *testing.T) {
	now := time.Date(2026, time.December, 8, 1, 0, 0, 0, time.UTC)
	preview := Preview{ID: "o1234567", OwnerID: "u1234567", IdempotencyKey: "o2345678", ManifestSHA256: strings.Repeat("a", 64),
		Files:     []FileInfo{{Path: "SKILL.md", Size: 20, SHA256: strings.Repeat("b", 64)}},
		FileCount: 1, TotalBytes: 20, Ciphertext: bytes.Repeat([]byte("x"), 28), State: PreviewPending,
		CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(PreviewTTL)}
	if err := ValidatePreview(preview); err != nil {
		t.Fatalf("ValidatePreview() error = %v", err)
	}
	confirmed := preview
	confirmed.State, confirmed.Ciphertext, confirmed.ConfirmKey, confirmed.SkillID, confirmed.SkillVersion = PreviewConfirmed, nil, "o3456789", "si_abc1234", 1
	if err := ValidatePreview(confirmed); err != nil {
		t.Fatalf("ValidatePreview(confirmed) error = %v", err)
	}
	confirmed.Ciphertext = []byte("must be scrubbed")
	if err := ValidatePreview(confirmed); err == nil {
		t.Fatal("ValidatePreview accepted a confirmed preview retaining package content")
	}
	skill := Skill{ID: "si_abc1234", OwnerID: "u1234567", Version: 1, Digest: strings.Repeat("a", 64),
		Name: "Skill", Description: "", Enabled: false, Revision: 1, CreatedAt: now, UpdatedAt: now}
	if err := ValidateSkill(skill); err != nil {
		t.Fatalf("ValidateSkill() error = %v", err)
	}
}
