package app

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
)

// HarnessCapabilityVersion is the version of the authorized capability
// projection (design section 5). Bump it only when the projection rules
// change; the DSH start/resume frame carries it so a stale catalog can be
// told apart from a current one.
const HarnessCapabilityVersion = 1

// HarnessAuthorizedCatalog is the per-revision projection of the tool
// definitions a delivery may actually use: only the capabilities the
// binding authorizes for this revision. Dropped names why a capability the
// model might expect is absent.
type HarnessAuthorizedCatalog struct {
	BindingDigest     string
	CapabilityVersion int
	PolicyVersion     int
	Definitions       []AgentToolDefinition
	Dropped           []string
	CatalogDigest     string
}

// HarnessBindingAllowsWrite reports whether the binding authorizes write
// effects for its revision. Anything else is a read-only revision: the
// model may gather evidence but must not dispatch new writes.
func HarnessBindingAllowsWrite(binding HarnessBindingResolution) bool {
	if binding.Binding.State != HarnessBindingStateBound {
		return false
	}
	for _, effect := range binding.Binding.AllowedEffects {
		if effect == "write" {
			return true
		}
	}
	return false
}

// harnessWriteToolNamePatterns are the name fragments that mark a tool as
// a write. Unknown names default to kept: the Broker admission check
// remains the enforcement point for any tool the projection shows, so a
// name the projection does not recognise must not silently hide a needed
// read capability. Clarification and discovery tools are never writes.
var harnessWriteToolNamePatterns = []string{
	"_write", "_update", "_create", "_delete", "_put", "_execute",
	"_publish", "_generate", "file_write", "shell_exec",
}

// HarnessWriteToolName reports whether a tool name denotes a write effect.
func HarnessWriteToolName(name string) bool {
	if IsCloudDSHClarificationToolName(name) || name == cloudDSHMCPDiscoverToolName {
		return false
	}
	if name == cloudDSHMCPCallToolName {
		return true
	}
	if strings.HasPrefix(name, "desktop_") &&
		!strings.Contains(name, "screenshot") && !strings.Contains(name, "observe") {
		return true
	}
	for _, pattern := range harnessWriteToolNamePatterns {
		if strings.Contains(name, pattern) {
			return true
		}
	}
	return false
}

// FilterHarnessReadOnlyDefinitions splits definitions into the ones a
// read-only revision may show and the write tools that must be hidden.
// The split is stable and keeps the original order.
func FilterHarnessReadOnlyDefinitions(definitions []AgentToolDefinition) (kept, dropped []AgentToolDefinition) {
	kept = make([]AgentToolDefinition, 0, len(definitions))
	dropped = make([]AgentToolDefinition, 0)
	for _, definition := range definitions {
		if HarnessWriteToolName(definition.Name) {
			dropped = append(dropped, definition)
		} else {
			kept = append(kept, definition)
		}
	}
	return kept, dropped
}

// HarnessCatalogDigest binds a catalog to its binding and its exact tool
// set: the same binding with a different projected set is a different
// catalog.
func HarnessCatalogDigest(bindingDigest string, definitions []AgentToolDefinition) string {
	names := make([]string, 0, len(definitions))
	for _, definition := range definitions {
		names = append(names, definition.Name)
	}
	sort.Strings(names)
	payload := bindingDigest + "\n" + strings.Join(names, "\n")
	digest := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(digest[:])
}

// BuildAuthorizedCatalog projects definitions down to the capabilities the
// binding authorizes. A bound write binding keeps everything; a bound or
// blocked read-only binding drops write tools. A pending or superseded
// binding is not projected: its authorization is not settled yet, so the
// caller keeps the Broker definitions unchanged.
func BuildAuthorizedCatalog(definitions []AgentToolDefinition, binding HarnessBindingResolution) (HarnessAuthorizedCatalog, error) {
	if err := binding.Validate(); err != nil {
		return HarnessAuthorizedCatalog{}, err
	}
	catalog := HarnessAuthorizedCatalog{
		BindingDigest:     binding.Binding.BindingDigest,
		CapabilityVersion: HarnessCapabilityVersion,
		PolicyVersion:     binding.Binding.PolicyVersion,
		Definitions:       append([]AgentToolDefinition(nil), definitions...),
	}
	switch binding.Binding.State {
	case HarnessBindingStateBound:
		if HarnessBindingAllowsWrite(binding) {
			break
		}
		kept, dropped := FilterHarnessReadOnlyDefinitions(definitions)
		catalog.Definitions = kept
		for _, definition := range dropped {
			catalog.Dropped = append(catalog.Dropped, definition.Name)
		}
	case HarnessBindingStateBlocked:
		kept, dropped := FilterHarnessReadOnlyDefinitions(definitions)
		catalog.Definitions = kept
		for _, definition := range dropped {
			catalog.Dropped = append(catalog.Dropped, definition.Name)
		}
	case HarnessBindingStatePending, HarnessBindingStateSuperseded:
	default:
		return HarnessAuthorizedCatalog{}, errors.New("harness binding state is invalid")
	}
	catalog.CatalogDigest = HarnessCatalogDigest(catalog.BindingDigest, catalog.Definitions)
	return catalog, nil
}

// HarnessCapabilitySelectionLimits bounds one step's capability selection.
// A zero MaxDefinitions leaves room for the clarification tool the
// Definitions call appends after selection.
type HarnessCapabilitySelectionLimits struct {
	MaxDefinitions int
}

// HarnessCapabilitySelection is the result of selecting capabilities for
// one step: the definitions the model may see, what was left out, and
// whether the cap forced a non-required capability out.
type HarnessCapabilitySelection struct {
	Definitions     []AgentToolDefinition
	Dropped         []string
	CapacityBlocked bool
}

// harnessCapabilityRequiredName reports whether a tool is a control entry
// the model must always be able to find: discovery and clarification.
func harnessCapabilityRequiredName(name string) bool {
	return name == cloudDSHMCPDiscoverToolName || IsCloudDSHClarificationToolName(name)
}

// SelectCapabilitiesForStep selects the capabilities for one step from an
// authorized catalog: required control entries first, then tools whose name
// or description matches the open requirement or its expected observation,
// then the rest in stable catalog order. Ties break on the stable tool
// name. The selection never exceeds the limit and never invents a tool.
func SelectCapabilitiesForStep(catalog HarnessAuthorizedCatalog, openRequirementID, expectedObservation string, limits HarnessCapabilitySelectionLimits) HarnessCapabilitySelection {
	max := limits.MaxDefinitions
	if max <= 0 {
		max = maxCloudDSHToolDefinitions - 1
	}
	keywords := harnessCapabilityKeywords(openRequirementID + " " + expectedObservation)
	var required, matched, rest []AgentToolDefinition
	for _, definition := range catalog.Definitions {
		switch {
		case harnessCapabilityRequiredName(definition.Name):
			required = append(required, definition)
		case harnessCapabilityMatches(definition, keywords):
			matched = append(matched, definition)
		default:
			rest = append(rest, definition)
		}
	}
	sort.SliceStable(matched, func(i, j int) bool { return matched[i].Name < matched[j].Name })
	sort.SliceStable(rest, func(i, j int) bool { return rest[i].Name < rest[j].Name })
	ordered := append(append(append([]AgentToolDefinition{}, required...), matched...), rest...)
	selection := HarnessCapabilitySelection{}
	for index, definition := range ordered {
		if index < max {
			selection.Definitions = append(selection.Definitions, definition)
			continue
		}
		selection.Dropped = append(selection.Dropped, definition.Name)
		if !harnessCapabilityRequiredName(definition.Name) {
			selection.CapacityBlocked = true
		}
	}
	if len(selection.Definitions) == 0 {
		selection.Definitions = []AgentToolDefinition{}
	}
	return selection
}

func harnessCapabilityKeywords(text string) []string {
	lower := strings.ToLower(text)
	fields := strings.FieldsFunc(lower, func(r rune) bool {
		return r < 'a' || r > 'z'
	})
	seen := make(map[string]struct{})
	keywords := []string{}
	for _, field := range fields {
		if len(field) < 3 {
			continue
		}
		switch field {
		case "the", "for", "and", "with", "from", "that", "this", "are", "you":
			continue
		}
		if _, exists := seen[field]; exists {
			continue
		}
		seen[field] = struct{}{}
		keywords = append(keywords, field)
	}
	return keywords
}

func harnessCapabilityMatches(definition AgentToolDefinition, keywords []string) bool {
	if len(keywords) == 0 {
		return false
	}
	haystack := strings.ToLower(definition.Name + " " + definition.Description)
	for _, keyword := range keywords {
		if strings.Contains(haystack, keyword) {
			return true
		}
	}
	return false
}
