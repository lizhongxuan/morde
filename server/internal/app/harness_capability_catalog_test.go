package app

import (
	"fmt"
	"strings"
	"testing"
)

func harnessCatalogTestTool(name string) AgentToolDefinition {
	return AgentToolDefinition{ModelTool: ModelTool{Name: name, Description: "test tool " + name,
		Parameters: []byte("{}")}}
}

func harnessCatalogTestBinding(effects []string) HarnessBindingResolution {
	return HarnessBindingResolution{
		Binding: HarnessBinding{TaskID: "task_1234567890abcdef", TaskRevision: 0, ContractVersion: 1, PolicyVersion: 1, AuthorizationVersion: 2, State: HarnessBindingStateBound, BindingDigest: strings.Repeat("b", 64), AllowedEffects: effects}, EvidenceState: HarnessBindingEvidencePending,
	}
}

func TestBuildAuthorizedCatalogReadOnlyBindingDropsWriteTools(t *testing.T) {
	definitions := []AgentToolDefinition{
		harnessCatalogTestTool("morde_workspace_read"),
		harnessCatalogTestTool("morde_workspace_write"),
		harnessCatalogTestTool("morde_web_search"),
		harnessCatalogTestTool("morde_personal_object_update"),
		harnessCatalogTestTool("morde_hub_file_put_i7654321_v1"),
		harnessCatalogTestTool(cloudDSHMCPDiscoverToolName),
		harnessCatalogTestTool(cloudDSHMCPCallToolName),
		harnessCatalogTestTool("ask_user"),
	}
	catalog, err := BuildAuthorizedCatalog(definitions, harnessCatalogTestBinding([]string{"read"}))
	if err != nil {
		t.Fatalf("BuildAuthorizedCatalog: %v", err)
	}
	names := []string{}
	for _, definition := range catalog.Definitions {
		names = append(names, definition.Name)
	}
	for _, dropped := range []string{"morde_workspace_write", "morde_personal_object_update", "morde_hub_file_put_i7654321_v1", cloudDSHMCPCallToolName} {
		for _, name := range names {
			if name == dropped {
				t.Fatalf("read-only catalog still projects write tool %q: %v", dropped, names)
			}
		}
	}
	for _, kept := range []string{"morde_workspace_read", "morde_web_search", cloudDSHMCPDiscoverToolName, "ask_user"} {
		found := false
		for _, name := range names {
			if name == kept {
				found = true
			}
		}
		if !found {
			t.Fatalf("read-only catalog dropped required read/discovery tool %q: %v", kept, names)
		}
	}
	if len(catalog.Dropped) == 0 {
		t.Fatal("catalog must record which capabilities were dropped")
	}
	if catalog.BindingDigest != strings.Repeat("b", 64) || catalog.CapabilityVersion != HarnessCapabilityVersion || catalog.CatalogDigest == "" {
		t.Fatalf("catalog identity is incomplete: %+v", catalog)
	}
}

func TestBuildAuthorizedCatalogWriteBindingKeepsAllTools(t *testing.T) {
	definitions := []AgentToolDefinition{
		harnessCatalogTestTool("morde_workspace_read"),
		harnessCatalogTestTool("morde_workspace_write"),
		harnessCatalogTestTool(cloudDSHMCPCallToolName),
	}
	catalog, err := BuildAuthorizedCatalog(definitions, harnessCatalogTestBinding([]string{"read", "write"}))
	if err != nil {
		t.Fatalf("BuildAuthorizedCatalog: %v", err)
	}
	if len(catalog.Definitions) != len(definitions) || len(catalog.Dropped) != 0 {
		t.Fatalf("write binding changed the catalog: kept=%d dropped=%v", len(catalog.Definitions), catalog.Dropped)
	}
}

func TestBuildAuthorizedCatalogDigestChangesWithBinding(t *testing.T) {
	definitions := []AgentToolDefinition{harnessCatalogTestTool("morde_workspace_read")}
	first, err := BuildAuthorizedCatalog(definitions, harnessCatalogTestBinding([]string{"read"}))
	if err != nil {
		t.Fatalf("BuildAuthorizedCatalog: %v", err)
	}
	other := harnessCatalogTestBinding([]string{"read"})
	other.Binding.BindingDigest = strings.Repeat("c", 64)
	second, err := BuildAuthorizedCatalog(definitions, other)
	if err != nil {
		t.Fatalf("BuildAuthorizedCatalog: %v", err)
	}
	if first.CatalogDigest == second.CatalogDigest {
		t.Fatal("catalog digest must change when the binding digest changes")
	}
}

func TestSelectCapabilitiesForStepKeepsRequiredEntryWithinCap(t *testing.T) {
	definitions := []AgentToolDefinition{harnessCatalogTestTool(cloudDSHMCPDiscoverToolName)}
	for index := 0; index < 70; index++ {
		definitions = append(definitions, harnessCatalogTestTool(fmt.Sprintf("optional_%02d", index)))
	}
	catalog, err := BuildAuthorizedCatalog(definitions, harnessCatalogTestBinding([]string{"read", "write"}))
	if err != nil {
		t.Fatalf("BuildAuthorizedCatalog: %v", err)
	}
	selected := SelectCapabilitiesForStep(catalog, "req-evidence", "discover the regression tool", HarnessCapabilitySelectionLimits{})
	if len(selected.Definitions) > maxCloudDSHToolDefinitions-1 {
		t.Fatalf("selected %d definitions, want at most %d", len(selected.Definitions), maxCloudDSHToolDefinitions-1)
	}
	found := false
	for _, definition := range selected.Definitions {
		if definition.Name == cloudDSHMCPDiscoverToolName {
			found = true
		}
	}
	if !found {
		t.Fatal("required discovery entry was dropped at capacity")
	}
	if !selected.CapacityBlocked {
		t.Fatal("selection at capacity must report capacity blocked")
	}
}

func TestSelectCapabilitiesForStepPrefersToolsMatchingTheGap(t *testing.T) {
	definitions := []AgentToolDefinition{
		harnessCatalogTestTool(cloudDSHMCPDiscoverToolName),
		harnessCatalogTestTool("morde_workspace_read"),
		harnessCatalogTestTool("morde_web_search"),
	}
	catalog, err := BuildAuthorizedCatalog(definitions, harnessCatalogTestBinding([]string{"read", "write"}))
	if err != nil {
		t.Fatalf("BuildAuthorizedCatalog: %v", err)
	}
	selected := SelectCapabilitiesForStep(catalog, "req-web", "search the web for the release date", HarnessCapabilitySelectionLimits{MaxDefinitions: 2})
	if len(selected.Definitions) != 2 {
		t.Fatalf("selected %d definitions, want 2", len(selected.Definitions))
	}
	if selected.Definitions[0].Name != cloudDSHMCPDiscoverToolName || selected.Definitions[1].Name != "morde_web_search" {
		t.Fatalf("selection order = %v, want discover then the gap-matching web search", selected.Definitions)
	}
}
