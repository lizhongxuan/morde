package contract

import (
	"os"
	"strings"
	"testing"
)

func TestProjectGateDefinitionAcceptsRestrictedForms(t *testing.T) {
	cases := []struct {
		name, kind, cwd, command, path, content string
	}{
		{"build", "build", "server", "go build ./...", "server/Makefile", ".PHONY: build test\n\nbuild:\n\tgo build ./...\n\ntest:\n\tgo test ./...\n"},
		{"root build", "build", ".", "go build ./...", "Makefile", "build:\r\n\tgo build ./...\r\n"},
		{"typecheck", "typecheck", "web/portal", "npm run typecheck", "web/portal/package.json", `{"scripts":{"typecheck":"tsc -b --pretty false","test":"other"},"dependencies":{"a":"1"}}`},
		{"root typecheck", "typecheck", ".", "npm run typecheck", "package.json", `{"scripts":{"typecheck":"tsc -b --pretty false"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !ValidateProjectGateDefinition(tc.kind, tc.cwd, tc.command, tc.path, []byte(tc.content)) {
				t.Fatal("valid restricted project definition rejected")
			}
		})
	}
}

func TestProjectGateDefinitionAcceptsActualRepositoryDefinitions(t *testing.T) {
	cases := []struct {
		name, filename, kind, cwd, command, path string
	}{
		{"server build", "../../../server/Makefile", "build", "server", "go build ./...", "server/Makefile"},
		{"portal typecheck", "../../../web/portal/package.json", "typecheck", "web/portal", "npm run typecheck", "web/portal/package.json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			content, err := os.ReadFile(tc.filename)
			if os.IsNotExist(err) {
				t.Skip("repository project file is unavailable in this module-only environment")
			}
			if err != nil {
				t.Fatal(err)
			}
			if !ValidateProjectGateDefinition(tc.kind, tc.cwd, tc.command, tc.path, content) {
				t.Fatal("actual repository project definition rejected")
			}
		})
	}
}

func TestProjectBuildDefinitionRejectsAmbiguityAndSubstitution(t *testing.T) {
	cases := []struct{ name, content string }{
		{"missing build", "test:\n\tgo test ./...\n"},
		{"empty build", "build:\n"},
		{"duplicate build", "build:\n\tgo build ./...\nbuild:\n\ttrue\n"},
		{"duplicate unrelated target", "build:\n\tgo build ./...\ntest:\n\ttrue\ntest:\n\ttrue\n"},
		{"duplicate phony", ".PHONY: build\n.PHONY: test\nbuild:\n\tgo build ./...\n"},
		{"multiple targets", "build other:\n\tgo build ./...\n"},
		{"target dependency", "build: prepare\n\tgo build ./...\n"},
		{"extra recipe", "build:\n\tgo build ./...\n\ttrue\n"},
		{"extra shell command", "build:\n\tgo build ./... || true\n"},
		{"empty successful command", "build:\n\ttrue\n"},
		{"variable in recipe", "build:\n\t$(GO) build ./...\n"},
		{"variable in targets", "$(TARGET):\n\tgo build ./...\n"},
		{"include", "include other.mk\nbuild:\n\tgo build ./...\n"},
		{"optional include", "-include other.mk\nbuild:\n\tgo build ./...\n"},
		{"phony with variable", ".PHONY: $(TARGET)\nbuild:\n\tgo build ./...\n"},
		{"recipe prefix", ".RECIPEPREFIX := >\nbuild:\n>go build ./...\n"},
		{"one shell", ".ONESHELL:\nbuild:\n\tgo build ./...\n"},
		{"double colon", "build::\n\tgo build ./...\n"},
		{"inline recipe", "build: ; go build ./...\n"},
		{"pattern target", "%:\n\ttrue\nbuild:\n\tgo build ./...\n"},
		{"comment spoof", "# build:\n#\tgo build ./...\n"},
		{"orphan recipe", "\ttrue\nbuild:\n\tgo build ./...\n"},
		{"lone carriage return", "build:\r\tgo build ./...\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if ValidateProjectGateDefinition("build", "server", "go build ./...", "server/Makefile", []byte(tc.content)) {
				t.Fatal("ambiguous or unrelated build definition accepted")
			}
		})
	}
}

func TestProjectLintDefinitionRejectsAmbiguousRecipeAndAcceptsActualMakefile(t *testing.T) {
	cases := []struct{ name, content string }{
		{"missing lint", "build:\n\tgo build ./...\n"},
		{"not phony", "lint:\n\tgo run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./cmd/... ./internal/... ./migrations\n"},
		{"duplicate lint", ".PHONY: lint\nlint:\n\tgo run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./cmd/... ./internal/... ./migrations\nlint:\n\ttrue\n"},
		{"empty lint", ".PHONY: lint\nlint:\n"},
		{"recipe substitution", ".PHONY: lint\nlint:\n\t$(LINTER) run ./cmd/... ./internal/... ./migrations\n"},
		{"wrong version", ".PHONY: lint\nlint:\n\tgo run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0 run ./cmd/... ./internal/... ./migrations\n"},
		{"scope changed", ".PHONY: lint\nlint:\n\tgo run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./...\n"},
		{"prerequisite", ".PHONY: lint\nlint: prepare\n\tgo run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./cmd/... ./internal/... ./migrations\n"},
		{"include", "include extra.mk\n.PHONY: lint\nlint:\n\tgo run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./cmd/... ./internal/... ./migrations\n"},
		{"duplicate phony", ".PHONY: lint\n.PHONY: lint\nlint:\n\tgo run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./cmd/... ./internal/... ./migrations\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if validProjectLintMakefile([]byte(tc.content)) {
				t.Fatal("ambiguous or unrelated lint definition accepted")
			}
		})
	}

	content, err := os.ReadFile("../../../server/Makefile")
	if err != nil {
		t.Skip("repository project file is unavailable in this module-only environment")
	}
	if !ValidateProjectGateDefinition("lint", "server", "make lint", "server/Makefile", content) {
		t.Fatal("actual server lint target rejected")
	}
	if !ValidateProjectGateDefinition("build", "server", "go build ./...", "server/Makefile", content) {
		t.Fatal("actual server build target rejected because of unrelated recipes")
	}

	otherRecipe := ".PHONY: lint\nother:\n\t@echo $$HOME\nlint:\n\tgo run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./cmd/... ./internal/... ./migrations\n"
	if !validProjectLintMakefile([]byte(otherRecipe)) {
		t.Fatal("unselected unrelated recipe should not affect the authenticated lint target")
	}
}

func TestProjectTypecheckDefinitionRejectsSpoofsAndDuplicateKeys(t *testing.T) {
	cases := []struct{ name, content string }{
		{"missing script", `{"scripts":{"test":"tsc -b --pretty false"}}`},
		{"successful no-op", `{"scripts":{"typecheck":"node -e 'process.exit(0)'"}}`},
		{"swallowed failure", `{"scripts":{"typecheck":"tsc -b --pretty false || true"}}`},
		{"extra command", `{"scripts":{"typecheck":"tsc -b --pretty false && true"}}`},
		{"pre lifecycle", `{"scripts":{"pretypecheck":"true","typecheck":"tsc -b --pretty false"}}`},
		{"empty post lifecycle", `{"scripts":{"posttypecheck":"","typecheck":"tsc -b --pretty false"}}`},
		{"duplicate script", `{"scripts":{"typecheck":"true","typecheck":"tsc -b --pretty false"}}`},
		{"escaped duplicate script", `{"scripts":{"typecheck":"true","\u0074ypecheck":"tsc -b --pretty false"}}`},
		{"duplicate scripts object", `{"scripts":{},"scripts":{"typecheck":"tsc -b --pretty false"}}`},
		{"duplicate unrelated nested key", `{"scripts":{"typecheck":"tsc -b --pretty false"},"other":{"a":1,"a":2}}`},
		{"wrong case scripts", `{"SCRIPTS":{"typecheck":"tsc -b --pretty false"}}`},
		{"case spoof after scripts", `{"scripts":{},"SCRIPTS":{"typecheck":"tsc -b --pretty false"}}`},
		{"scripts array", `{"scripts":["tsc -b --pretty false"]}`},
		{"script not string", `{"scripts":{"typecheck":true}}`},
		{"not json", `{"scripts":{"typecheck":"tsc -b --pretty false"}`},
		{"trailing value", `{"scripts":{"typecheck":"tsc -b --pretty false"}} {}`},
		{"excessive nesting", `{"scripts":{"typecheck":"tsc -b --pretty false"},"other":` + strings.Repeat("[", 130) + `0` + strings.Repeat("]", 130) + `}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if ValidateProjectGateDefinition("typecheck", "web/portal", "npm run typecheck", "web/portal/package.json", []byte(tc.content)) {
				t.Fatal("ambiguous or unrelated typecheck definition accepted")
			}
		})
	}
}

func TestProjectGateDefinitionRejectsUntrustedPathAndInput(t *testing.T) {
	const makefile = "build:\n\tgo build ./...\n"
	cases := []struct {
		name, kind, cwd, command, path string
		content                        []byte
	}{
		{"wrong kind", "test", "server", "go build ./...", "server/Makefile", []byte(makefile)},
		{"wrong command", "build", "server", "true", "server/Makefile", []byte(makefile)},
		{"wrong definition file", "build", "server", "go build ./...", "other/Makefile", []byte(makefile)},
		{"path escape", "build", "server", "go build ./...", "server/../server/Makefile", []byte(makefile)},
		{"cwd escape", "build", "../server", "go build ./...", "server/Makefile", []byte(makefile)},
		{"absolute cwd", "build", "/server", "go build ./...", "server/Makefile", []byte(makefile)},
		{"windows path", "build", `server\nested`, "go build ./...", "server/nested/Makefile", []byte(makefile)},
		{"control path", "build", "server\n", "go build ./...", "server\n/Makefile", []byte(makefile)},
		{"empty source", "build", "server", "go build ./...", "server/Makefile", nil},
		{"oversized source", "build", "server", "go build ./...", "server/Makefile", []byte(strings.Repeat(" ", MaxProjectGateDefinitionBytes+1))},
		{"invalid utf8", "build", "server", "go build ./...", "server/Makefile", []byte{'b', 0xff}},
		{"nul", "build", "server", "go build ./...", "server/Makefile", []byte("build:\n\tgo build ./...\x00")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if ValidateProjectGateDefinition(tc.kind, tc.cwd, tc.command, tc.path, tc.content) {
				t.Fatal("untrusted project definition accepted")
			}
		})
	}
}
