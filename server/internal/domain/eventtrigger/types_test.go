package eventtrigger

import (
	"reflect"
	"testing"
	"time"
)

func TestNewID(t *testing.T) {
	id, err := NewID()
	if err != nil || !ValidID(string(id)) {
		t.Fatalf("NewID() = %q, %v", id, err)
	}
	if ValidID("e123456") || ValidID("E1234567") || ValidID("e123456!") {
		t.Fatal("ValidID accepted an invalid ID")
	}
}

func TestTriggerNormalizeSortsAndCopiesScopes(t *testing.T) {
	eventTypes := []string{"push", "pull_request"}
	tools := []string{"morde_web_search", "morde_file_read"}
	resources := []string{"workspace:abc", "host:xyz"}
	expires := time.Date(2026, 4, 5, 6, 7, 8, 0, time.FixedZone("local", 3600))
	value := validTrigger()
	value.EventTypes = eventTypes
	value.AllowedTools = tools
	value.ResourceIDs = resources
	value.ExpiresAt = &expires
	normalized, err := value.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(normalized.EventTypes, []string{"pull_request", "push"}) ||
		!reflect.DeepEqual(normalized.AllowedTools, []string{"morde_file_read", "morde_web_search"}) ||
		!reflect.DeepEqual(normalized.ResourceIDs, []string{"host:xyz", "workspace:abc"}) ||
		!normalized.ExpiresAt.Equal(expires.UTC()) {
		t.Fatalf("Normalize() did not canonicalize fields: %#v", normalized)
	}
	if &normalized.EventTypes[0] == &eventTypes[0] || &normalized.AllowedTools[0] == &tools[0] || &normalized.ResourceIDs[0] == &resources[0] {
		t.Fatal("Normalize() retained caller-owned slices")
	}
}

func TestTriggerNormalizeRejectsInvalidAuthorizationAndActions(t *testing.T) {
	cases := map[string]func(*Trigger){
		"invalid id":             func(value *Trigger) { value.ID = "bad" },
		"missing protocol":       func(value *Trigger) { value.Protocol = "" },
		"unknown protocol":       func(value *Trigger) { value.Protocol = "custom" },
		"missing conversation":   func(value *Trigger) { value.TargetConversationID = "" },
		"empty event filter":     func(value *Trigger) { value.EventTypes = nil },
		"duplicate event filter": func(value *Trigger) { value.EventTypes = []string{"push", "push"} },
		"malformed event filter": func(value *Trigger) { value.EventTypes = []string{"Push"} },
		"github event filter": func(value *Trigger) {
			value.Protocol = EventTriggerProtocolGitHub
			value.EventTypes = []string{"push"}
		},
		"multiple github event filters": func(value *Trigger) {
			value.Protocol = EventTriggerProtocolGitHub
			value.EventTypes = []string{"push", "repository_dispatch"}
		},
		"wake event missing":    func(value *Trigger) { value.ActionEventType = "" },
		"wake event invalid":    func(value *Trigger) { value.ActionEventType = "pull.request" },
		"unexpected wake event": func(value *Trigger) { value.Action = ActionPostOnly; value.ActionEventType = "external_event" },
		"invalid instruction":   func(value *Trigger) { value.Instruction = "" },
		"invalid tool":          func(value *Trigger) { value.AllowedTools = []string{"tool with spaces"} },
		"duplicate resource":    func(value *Trigger) { value.ResourceIDs = []string{"workspace:a", "workspace:a"} },
		"missing secret":        func(value *Trigger) { value.HasSecret = false },
		"nonpositive revision":  func(value *Trigger) { value.Revision = 0 },
		"invalid control":       func(value *Trigger) { value.Instruction = "unsafe\x00prompt" },
		"deleted with secret":   func(value *Trigger) { now := time.Now(); value.DeletedAt = &now },
		"deleted with enabled": func(value *Trigger) {
			now := time.Now()
			value.DeletedAt = &now
			value.HasSecret = false
			value.SecretVersion = 0
			value.Enabled = true
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			value := validTrigger()
			mutate(&value)
			if _, err := value.Normalize(); err == nil {
				t.Fatal("Normalize() succeeded for invalid trigger")
			}
		})
	}
}

func TestGitHubTriggerRequiresOnlyRepositoryDispatch(t *testing.T) {
	value := validTrigger()
	value.Protocol = EventTriggerProtocolGitHub
	value.EventTypes = []string{"repository_dispatch"}
	if normalized, err := value.Normalize(); err != nil || len(normalized.EventTypes) != 1 || normalized.EventTypes[0] != "repository_dispatch" {
		t.Fatalf("valid GitHub event trigger = %#v, %v", normalized, err)
	}
}

func TestTriggerProtocolMigrationStateMustBeDisabledAndSecretless(t *testing.T) {
	legacy := validTrigger()
	legacy.Protocol = EventTriggerProtocolUnconfigured
	legacy.Enabled = false
	legacy.HasSecret = false
	legacy.SecretVersion = 0
	if _, err := legacy.Normalize(); err != nil {
		t.Fatalf("valid migrated trigger rejected: %v", err)
	}

	for _, mutate := range []func(*Trigger){
		func(value *Trigger) { value.Enabled = true },
		func(value *Trigger) { value.HasSecret = true; value.SecretVersion = 1 },
	} {
		value := legacy
		mutate(&value)
		if _, err := value.Normalize(); err == nil {
			t.Fatalf("unsafe unconfigured trigger accepted: %#v", value)
		}
	}
}

func validTrigger() Trigger {
	return Trigger{
		ID: "e1234567", OwnerID: "u1234567", Name: "Build alert", TargetConversationID: "c1234567",
		Protocol:   EventTriggerProtocolGeneric,
		EventTypes: []string{"push"}, Action: ActionWakeWait, ActionEventType: "external_event",
		Instruction: "Review the build event", Revision: 1, SecretVersion: 1, HasSecret: true,
	}
}
