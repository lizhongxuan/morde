package vault

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestScopeAllowsOnlyKnownTargetCapabilityPurposePairs(t *testing.T) {
	valid := []Scope{
		{TargetKind: TargetHost, TargetID: "h1234567", Capability: CapabilityHostCommand, Purpose: PurposeAPIKey},
		{TargetKind: TargetDevice, TargetID: "i1234567", Capability: CapabilityComputerOperate, Purpose: PurposeAccessToken},
		{TargetKind: TargetWorkspace, TargetID: "w1234567", Capability: CapabilityWorkspaceRestore, Purpose: PurposeSSHPrivateKey},
	}
	for _, scope := range valid {
		if err := scope.Validate(); err != nil {
			t.Errorf("scope %#v rejected: %v", scope, err)
		}
	}
	invalid := []Scope{
		{TargetKind: "unknown", TargetID: "x1234567", Capability: CapabilityComputerOperate, Purpose: PurposeAPIKey},
		{TargetKind: TargetHost, TargetID: "i1234567", Capability: CapabilityHostCommand, Purpose: PurposeAPIKey},
		{TargetKind: TargetDevice, TargetID: "i1234567", Capability: CapabilityHostCommand, Purpose: PurposeAPIKey},
		{TargetKind: TargetWorkspace, TargetID: "w1234567", Capability: CapabilityComputerOperate, Purpose: PurposeAPIKey},
		{TargetKind: TargetWorkspace, TargetID: "w1234567", Capability: CapabilityWorkspaceRead, Purpose: "arbitrary"},
	}
	for _, scope := range invalid {
		if err := scope.Validate(); err == nil {
			t.Errorf("invalid scope %#v accepted", scope)
		}
	}
}

func TestSecretIDAndNameValidation(t *testing.T) {
	id, err := NewID()
	if err != nil || !ValidID(id) {
		t.Fatalf("NewID() = %q, %v", id, err)
	}
	for _, invalid := range []string{"", "v123456", "x1234567", "v123456_", "v12345678"} {
		if ValidID(invalid) {
			t.Errorf("ValidID(%q) = true", invalid)
		}
	}
	for _, name := range []string{"Auth token", "SSH key"} {
		if err := ValidateName(name); err != nil {
			t.Errorf("ValidateName(%q): %v", name, err)
		}
	}
	for _, name := range []string{"", " padded ", "line\nbreak", strings.Repeat("n", MaxNameBytes+1), string([]byte{0xff})} {
		if err := ValidateName(name); err == nil {
			t.Errorf("ValidateName(%q) accepted", name)
		}
	}
	if utf8.ValidString(string([]byte{0xff})) {
		t.Fatal("test input unexpectedly valid UTF-8")
	}
}

func TestSecretValueSizeBounds(t *testing.T) {
	if err := ValidateValue([]byte("secret")); err != nil {
		t.Fatal(err)
	}
	for _, value := range [][]byte{nil, {}, make([]byte, MaxSecretBytes+1)} {
		if err := ValidateValue(value); err == nil {
			t.Errorf("ValidateValue length %d accepted", len(value))
		}
	}
}
