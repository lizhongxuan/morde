package contract

import (
	"bytes"
	"encoding/json"
	"io"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	mordesync "morde-sync"
)

// MaxProjectGateDefinitionBytes bounds the untrusted project file parsed by
// ValidateProjectGateDefinition. Callers must enforce this bound before reading.
const MaxProjectGateDefinitionBytes = 1 << 20

// ValidateProjectGateDefinition checks the small set of project gate formats
// understood by the trusted runners. cwd and filePath are canonical, portable
// Workspace-relative paths; "." denotes the Workspace root. This function
// interprets bytes only: callers must independently authenticate the file,
// bind it to the candidate and plan, and verify the runner and dependencies.
// Unsupported or ambiguous definitions deliberately return false.
func ValidateProjectGateDefinition(kind, cwd, command, filePath string, content []byte) bool {
	if len(content) == 0 || len(content) > MaxProjectGateDefinitionBytes || !utf8.Valid(content) ||
		bytes.IndexByte(content, 0) >= 0 || !validProjectGatePath(cwd, true) || !validProjectGatePath(filePath, false) {
		return false
	}

	switch kind {
	case "build":
		return command == "go build ./..." && filePath == path.Join(cwd, "Makefile") && validProjectBuildMakefile(content)
	case "typecheck":
		return command == "npm run typecheck" && filePath == path.Join(cwd, "package.json") && validProjectTypecheckPackage(content)
	case "lint":
		return command == "make lint" && filePath == path.Join(cwd, "Makefile") && validProjectLintMakefile(content)
	default:
		return false
	}
}

func validProjectGatePath(value string, allowRoot bool) bool {
	if allowRoot && value == "." {
		return true
	}
	if mordesync.ValidateRelativePath(value) != nil {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// We accept only independent named rules, one optional .PHONY declaration,
// and an exact single-command build recipe. This avoids Make's includes,
// conditionals, variables, pattern rules, target dependencies, and duplicate
// definitions. Escaped dollars in other recipes are shell syntax; their
// recipes are never used to establish the build definition.
func validProjectBuildMakefile(content []byte) bool {
	text := strings.ReplaceAll(string(content), "\r\n", "\n")
	if strings.ContainsRune(text, '\r') {
		return false
	}
	seen := make(map[string]bool)
	current := ""
	buildRecipes := 0
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(line, "\t") && strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(line, "\t") {
			if current == "" || current == ".PHONY" {
				return false
			}
			if current == "build" {
				buildRecipes++
				if buildRecipes != 1 || containsMakeExpansion(line) || trimmed != "go build ./..." {
					return false
				}
			}
			continue
		}

		if strings.HasPrefix(trimmed, ".PHONY:") {
			if seen[".PHONY"] {
				return false
			}
			seen[".PHONY"] = true
			for _, name := range strings.Fields(strings.TrimPrefix(trimmed, ".PHONY:")) {
				if !validMakeTargetName(name) {
					return false
				}
			}
			current = ".PHONY"
			continue
		}

		if !strings.HasSuffix(trimmed, ":") {
			return false
		}
		name := strings.TrimSpace(strings.TrimSuffix(trimmed, ":"))
		if !validMakeTargetName(name) || seen[name] {
			return false
		}
		seen[name] = true
		current = name
	}
	return seen["build"] && buildRecipes == 1
}

// validProjectLintMakefile authenticates only the exact, phony lint target.
// Other recipes may be arbitrary shell; they are never executed by this gate.
// Top-level includes, variables, conditionals, target prerequisites, and
// duplicate rules are rejected because they can alter make's selected recipe.
func validProjectLintMakefile(content []byte) bool {
	text := strings.ReplaceAll(string(content), "\r\n", "\n")
	if strings.ContainsRune(text, '\r') {
		return false
	}
	seen := make(map[string]bool)
	phony := make(map[string]bool)
	current := ""
	lintRecipes := 0
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(line, "\t") && strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(line, "\t") {
			if current == "" || current == ".PHONY" {
				return false
			}
			if current == "lint" {
				lintRecipes++
				if lintRecipes != 1 || containsMakeExpansion(line) ||
					trimmed != "go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./cmd/... ./internal/... ./migrations" {
					return false
				}
			}
			continue
		}
		if strings.HasPrefix(trimmed, ".PHONY:") {
			if seen[".PHONY"] || containsMakeExpansion(line) {
				return false
			}
			seen[".PHONY"] = true
			for _, name := range strings.Fields(strings.TrimPrefix(trimmed, ".PHONY:")) {
				if !validMakeTargetName(name) || phony[name] {
					return false
				}
				phony[name] = true
			}
			current = ".PHONY"
			continue
		}
		if !strings.HasSuffix(trimmed, ":") || containsMakeExpansion(line) {
			return false
		}
		name := strings.TrimSpace(strings.TrimSuffix(trimmed, ":"))
		if !validMakeTargetName(name) || seen[name] {
			return false
		}
		seen[name] = true
		current = name
	}
	return seen["lint"] && phony["lint"] && lintRecipes == 1
}

func validMakeTargetName(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' ||
			i > 0 && (c == '-' || c == '.') {
			continue
		}
		return false
	}
	return true
}

func containsMakeExpansion(line string) bool {
	for i := 0; i < len(line); i++ {
		if line[i] == '$' {
			if i+1 >= len(line) || line[i+1] != '$' {
				return true
			}
			i++
		}
	}
	return false
}

func validProjectTypecheckPackage(content []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(content))
	decoder.UseNumber()
	if !readUniqueJSONValue(decoder, 0) {
		return false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return false
	}
	var project map[string]json.RawMessage
	if err := json.Unmarshal(content, &project); err != nil || project == nil {
		return false
	}
	var scripts map[string]json.RawMessage
	if err := json.Unmarshal(project["scripts"], &scripts); err != nil || scripts == nil {
		return false
	}
	if _, found := scripts["pretypecheck"]; found {
		return false
	}
	if _, found := scripts["posttypecheck"]; found {
		return false
	}
	var script string
	return json.Unmarshal(scripts["typecheck"], &script) == nil && script == "tsc -b --pretty false"
}

// readUniqueJSONValue rejects duplicate keys at every nesting level, including
// escaped aliases, and limits nesting to keep untrusted inputs bounded.
func readUniqueJSONValue(decoder *json.Decoder, depth int) bool {
	if depth > 128 {
		return false
	}
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	delim, isDelim := token.(json.Delim)
	if !isDelim {
		return true
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			key, ok := keyToken.(string)
			if err != nil || !ok {
				return false
			}
			if _, exists := seen[key]; exists {
				return false
			}
			seen[key] = struct{}{}
			if !readUniqueJSONValue(decoder, depth+1) {
				return false
			}
		}
		end, err := decoder.Token()
		return err == nil && end == json.Delim('}')
	case '[':
		for decoder.More() {
			if !readUniqueJSONValue(decoder, depth+1) {
				return false
			}
		}
		end, err := decoder.Token()
		return err == nil && end == json.Delim(']')
	default:
		return false
	}
}
