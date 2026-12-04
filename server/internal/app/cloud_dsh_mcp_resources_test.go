package app

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"morde/server/internal/domain/task"
)

func TestMCPEmbeddedResourceSurvivesReceiptAndReplay(t *testing.T) {
	uri := "repo://acme/demo/sha/2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab/contents/pkg/a.go"
	for _, resource := range []MCPConnectorToolResource{
		{URI: uri, MediaType: "text/plain", Text: "package a\n"},
		{URI: uri, MediaType: "text/plain", Text: ""},
		{URI: uri, MediaType: "application/octet-stream", IsBlob: true, Blob: []byte{0, 1, 255}},
	} {
		encoded, err := encodeCloudDSHMCPOutput(MCPConnectorToolResult{Text: []string{"downloaded"}, Resources: []MCPConnectorToolResource{resource}})
		if err != nil {
			t.Fatal(err)
		}
		replayed, err := cloudDSHMCPResult(task.OperationSucceeded, encoded)
		if err != nil || replayed.Status != AgentToolSucceeded {
			t.Fatalf("replay embedded resource: %+v, %v", replayed, err)
		}
		var output cloudDSHMCPOutput
		if err := json.Unmarshal([]byte(replayed.Output), &output); err != nil || len(output.Resources) != 1 {
			t.Fatalf("decode embedded resource: %+v, %v", output, err)
		}
		got := output.Resources[0]
		if got.URI != resource.URI || got.MediaType != resource.MediaType || got.Text != resource.Text ||
			got.IsBlob != resource.IsBlob || got.BlobBase64 != base64.StdEncoding.EncodeToString(resource.Blob) {
			t.Fatalf("embedded resource changed during replay: %+v", got)
		}
	}
}

func TestMCPEmbeddedResourceRejectsAmbiguousAndOversizedContent(t *testing.T) {
	for name, result := range map[string]MCPConnectorToolResult{
		"empty URI":             {Resources: []MCPConnectorToolResource{{Text: "x"}}},
		"ambiguous":             {Resources: []MCPConnectorToolResource{{URI: "repo://owner/repo", Text: "x", IsBlob: true, Blob: []byte("x")}}},
		"binary without marker": {Resources: []MCPConnectorToolResource{{URI: "repo://owner/repo", Blob: []byte("x")}}},
		"too large":             {Resources: []MCPConnectorToolResource{{URI: "repo://owner/repo", Text: strings.Repeat("x", 64<<10)}}},
		"unsupported":           {UnsupportedContent: true, Resources: []MCPConnectorToolResource{{URI: "repo://owner/repo"}}},
		"failed":                {IsError: true, Resources: []MCPConnectorToolResource{{URI: "repo://owner/repo"}}},
	} {
		if _, err := encodeCloudDSHMCPOutput(result); err == nil {
			t.Errorf("accepted %s resource result", name)
		}
	}
	if _, err := cloudDSHMCPResult(task.OperationSucceeded, `{"is_error":false,"text":[],"resources":[{"uri":"repo://owner/repo","is_blob":true,"blob_base64":"!!!"}]}`); err == nil {
		t.Fatal("replay accepted a corrupted embedded blob")
	}
}

func TestMCPEmbeddedTextIsIncludedInShortenedContext(t *testing.T) {
	encoded, err := encodeCloudDSHMCPOutput(MCPConnectorToolResult{Resources: []MCPConnectorToolResource{{
		URI: "repo://acme/demo/contents/a.txt", Text: "source starts here " + strings.Repeat("x", 1024),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	shortened, err := boundCloudDSHMCPContextOutput(encoded, 400)
	if err != nil || len(shortened) > 400 || !strings.Contains(shortened, "source starts here") || !strings.Contains(shortened, "truncated") {
		t.Fatalf("shortened resource context = %q, %v", shortened, err)
	}
}

func TestGitHubBaselineEmbeddedResourceBindsRepositoryCommitPathAndBlob(t *testing.T) {
	const commit = "2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab"
	content := "package a\n"
	size := int64(len(content))
	entry := githubIssueBaselineTreeNode{Path: "pkg/a.go", SHA: githubBlobSHA1([]byte(content)), Size: &size}
	resource := cloudDSHMCPStoredResource{URI: "repo://acme/demo/sha/" + commit + "/contents/pkg/a.go", Text: content}
	result := cloudDSHMCPOutput{Resources: []cloudDSHMCPStoredResource{resource}}
	got, ok := githubBaselineSourceFileBytes(result, entry.Path, entry, "acme/demo", commit)
	if !ok || string(got) != content || githubBlobSHA1(got) != entry.SHA {
		t.Fatalf("verified resource content = %q, %v", got, ok)
	}
	for name, wrong := range map[string]string{
		"repository":    "repo://acme/other/sha/" + commit + "/contents/pkg/a.go",
		"commit":        "repo://acme/demo/sha/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/contents/pkg/a.go",
		"path":          "repo://acme/demo/sha/" + commit + "/contents/pkg/b.go",
		"encoded slash": "repo://acme/demo/sha/" + commit + "/contents/pkg%2Fa.go",
		"query":         resource.URI + "?ref=main",
	} {
		changed := result
		changed.Resources = []cloudDSHMCPStoredResource{{URI: wrong, Text: content}}
		if _, valid := githubBaselineSourceFileBytes(changed, entry.Path, entry, "acme/demo", commit); valid {
			t.Errorf("accepted resource with wrong %s", name)
		}
	}
	result.Resources[0].Text = "wrong bytes\n"
	got, ok = githubBaselineSourceFileBytes(result, entry.Path, entry, "acme/demo", commit)
	if ok && githubBlobSHA1(got) == entry.SHA {
		t.Fatal("changed resource content matched the source blob")
	}
	// The SDK represents a missing text field and empty text the same way.
	// Neither can establish that an empty file's bytes were actually returned.
	emptySize := int64(0)
	empty := githubIssueBaselineTreeNode{Path: "empty", SHA: githubBlobSHA1(nil), Size: &emptySize}
	emptyResult := cloudDSHMCPOutput{Resources: []cloudDSHMCPStoredResource{{URI: "repo://acme/demo/sha/" + commit + "/contents/empty"}}}
	if _, valid := githubBaselineSourceFileBytes(emptyResult, empty.Path, empty, "acme/demo", commit); valid {
		t.Fatal("ambiguous empty resource was accepted as a source read")
	}
}

func TestGitHubBaselineMetadataAcceptsOnlyUnambiguousJSONOutput(t *testing.T) {
	for name, tc := range map[string]struct {
		output cloudDSHMCPOutput
		valid  bool
	}{
		"structured":         {output: cloudDSHMCPOutput{StructuredContent: json.RawMessage(`{"sha":"abc"}`), Text: []string{"ignored"}}, valid: true},
		"legacy text":        {output: cloudDSHMCPOutput{Text: []string{`{"sha":"abc"}`}}, valid: true},
		"duplicate keys":     {output: cloudDSHMCPOutput{Text: []string{`{"sha":"abc","sha":"other"}`}}},
		"case alias":         {output: cloudDSHMCPOutput{Text: []string{`{"sha":"abc","SHA":"other"}`}}},
		"nested case alias":  {output: cloudDSHMCPOutput{Text: []string{`{"commit":{"tree":{"sha":"abc","SHA":"other"}}}`}}},
		"multiple blocks":    {output: cloudDSHMCPOutput{Text: []string{`{"sha":"abc"}`, `{"sha":"other"}`}}},
		"non-JSON text":      {output: cloudDSHMCPOutput{Text: []string{"not a metadata object"}}},
		"invalid structured": {output: cloudDSHMCPOutput{StructuredContent: json.RawMessage(`[]`), Text: []string{`{"sha":"abc"}`}}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, valid := githubBaselineResultObject(tc.output); valid != tc.valid {
				t.Fatalf("valid = %t, want %t", valid, tc.valid)
			}
		})
	}
}

func TestGitHubBaselineCommitRejectsConflictingOrMissingRoot(t *testing.T) {
	const commit = "2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab"
	const root = "76f05cac3356f2da61d62d3e0b1a48814b0cf1ab"
	for name, tc := range map[string]struct {
		payload string
		valid   bool
	}{
		"nested tree": {payload: `{"sha":"` + commit + `","commit":{"tree":{"sha":"` + root + `"}}}`, valid: true},
		"same trees":  {payload: `{"sha":"` + commit + `","tree":{"sha":"` + root + `"},"commit":{"tree":{"sha":"` + root + `"}}}`, valid: true},
		"conflicting": {payload: `{"sha":"` + commit + `","tree":{"sha":"` + commit + `"},"commit":{"tree":{"sha":"` + root + `"}}}`},
		"missing":     {payload: `{"sha":"` + commit + `"}`},
	} {
		t.Run(name, func(t *testing.T) {
			actual, valid := githubBaselineCommitRoot(cloudDSHMCPOutput{StructuredContent: json.RawMessage(tc.payload)}, commit)
			if valid != tc.valid || valid && actual != root {
				t.Fatalf("commit root = %q, valid=%t, want valid=%t", actual, valid, tc.valid)
			}
		})
	}
	result := cloudDSHMCPOutput{StructuredContent: json.RawMessage(`{"sha":"` + commit + `","tree":{"sha":"` + root + `"}}`),
		Text: []string{`{"sha":"` + commit + `","tree":{"sha":"` + commit + `"}}`}}
	if _, valid := githubBaselineCommitRoot(result, commit); valid {
		t.Fatal("structured and legacy text outputs with conflicting root trees were accepted")
	}
}
