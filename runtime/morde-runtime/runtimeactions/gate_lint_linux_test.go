//go:build linux

package runtimeactions

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGateGoLintPackageInventoryIncludesSelectedSourcesAndTests(t *testing.T) {
	workspace := t.TempDir()
	for name, content := range map[string]string{
		"server/cmd/tool/main.go":      "package main\nfunc main() {}\n",
		"server/cmd/tool/main_test.go": "package main\nimport \"testing\"\nfunc TestMain(t *testing.T) {}\n",
	} {
		path := filepath.Join(workspace, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	const workspaceJail = "/home/gem/workspace/task/view"
	const packageDir = workspaceJail + "/server/cmd/tool"
	output := `{"Dir":"` + packageDir + `","ImportPath":"example.com/server/cmd/tool","Name":"main","GoFiles":["main.go"],"TestGoFiles":["main_test.go"]}`
	got, err := buildGateGoLintPackageInventory(root, output, "server", workspaceJail,
		workspaceJail+"/server", []string{"server/cmd/tool"})
	if err != nil {
		t.Fatalf("inventory selected package: %v", err)
	}
	if got.Packages != 1 || got.Files != 2 || !strings.Contains(strings.Join(got.Paths, "\n"), "server/cmd/tool/main_test.go:") {
		t.Fatalf("inventory omitted test source: %#v", got)
	}
}

func TestGateGoLintConfigRejectsScopeChangingOptions(t *testing.T) {
	cases := map[string]string{
		"build tags":          "run:\n  build-tags:\n    - integration\n",
		"disabled tests":      "run:\n  tests: false\n",
		"skipped directories": "linters:\n  exclusions:\n    paths:\n      - internal/generated\n",
		"new files only":      "issues:\n  new-from-rev: main\n",
		"yaml merge":          "defaults: &defaults\n  tests: false\nrun:\n  <<: *defaults\n",
	}
	for name, config := range cases {
		t.Run(name, func(t *testing.T) {
			if gateGoLintValidConfig([]byte(config)) {
				t.Fatal("scope-changing lint configuration was accepted")
			}
		})
	}
}

func TestGateGoLintConfigAcceptsPublishedServerConfiguration(t *testing.T) {
	config, err := os.ReadFile(filepath.Join("..", "..", "..", "server", ".golangci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !gateGoLintValidConfig(config) {
		t.Fatal("current server lint configuration was rejected")
	}
}

func TestGateGoLintRuntimeFailureRejectsExitZeroDiagnostics(t *testing.T) {
	for _, test := range []struct {
		name   string
		stdout string
		stderr string
		code   int
		want   bool
	}{
		{name: "empty success", code: 0, want: false},
		{name: "clean summary", stdout: "0 issues.\n", code: 0, want: false},
		{name: "error with zero", stdout: "failed to load packages", code: 0, want: true},
		{name: "warning with zero", stderr: "warning: check incomplete", code: 0, want: true},
		{name: "lint diagnostic", stdout: "server/internal/x.go:1:1: bad style (errorlint)\n", code: 1, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := gateGoLintRuntimeFailure(test.stdout, test.stderr, test.code); got != test.want {
				t.Fatalf("gateGoLintRuntimeFailure() = %t, want %t", got, test.want)
			}
		})
	}
}
