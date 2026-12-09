package app

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestChildWaitDefinitionLeavesRootAndLegacyContractsUnchanged(t *testing.T) {
	root := CloudDSHTaskWaitDefinition()
	legacy := CloudDSHLegacyTaskWaitToolDefinition()
	child := CloudDSHTaskChildWaitDefinition()
	if bytes.Contains(root.Parameters, []byte("wake_sources")) || bytes.Contains(legacy.Parameters, []byte("wake_sources")) ||
		!bytes.Contains(child.Parameters, []byte("wake_sources")) || child.Name != root.Name || !child.WaitCapable ||
		!json.Valid(child.Parameters) || !strings.Contains(child.Description, "delegated child") {
		t.Fatal("child wait sources changed the root or historical tool contract")
	}
}

func TestParseChildWaitSourcesBindsOnlyExistingEventTypes(t *testing.T) {
	valid := `{"blocked_requirement_ids":["condition"],"wake_event_types":["resource_changed"],"wake_sources":[{"kind":"webhook","id":"e1234567","event_type":"resource_changed"}],"expires_after_seconds":3600,"expiry_action":"pause"}`
	args, err := parseCloudDSHTaskChildWaitArguments(valid)
	if err != nil || len(args.WakeSources) != 1 || args.WakeSources[0].ID != "e1234567" {
		t.Fatalf("valid source rejected: %+v err=%v", args, err)
	}
	if _, err := parseCloudDSHTaskWaitArguments(valid); err == nil {
		t.Fatal("root wait accepted child-only source arguments")
	}
	timerOnly := `{"blocked_requirement_ids":["condition"],"wake_event_types":["resource_changed"],"recheck_after_seconds":30,"expires_after_seconds":3600,"expiry_action":"pause"}`
	if parsed, err := parseCloudDSHTaskChildWaitArguments(timerOnly); err != nil ||
		parsed.Wait.RecheckAfterSeconds == nil || *parsed.Wait.RecheckAfterSeconds != 30 || len(parsed.WakeSources) != 0 {
		t.Fatalf("internal scheduled recheck was rejected: %+v err=%v", parsed, err)
	}
	sourceAndTimer := `{"blocked_requirement_ids":["condition"],"wake_event_types":["resource_changed"],"wake_sources":[{"kind":"webhook","id":"e1234567","event_type":"resource_changed"}],"recheck_after_seconds":30,"expires_after_seconds":3600,"expiry_action":"pause"}`
	if _, err := parseCloudDSHTaskChildWaitArguments(sourceAndTimer); err != nil {
		t.Fatalf("authorized source plus recheck was rejected: %v", err)
	}
	for _, raw := range []string{
		`{"blocked_requirement_ids":["condition"],"wake_event_types":["resource_changed"],"expires_after_seconds":3600,"expiry_action":"pause"}`,
		`{"blocked_requirement_ids":["condition"],"wake_event_types":["resource_changed"],"wake_sources":null,"expires_after_seconds":3600,"expiry_action":"pause"}`,
		`{"blocked_requirement_ids":["condition"],"wake_event_types":["resource_changed"],"wake_sources":[{"kind":"unknown","id":"a","event_type":"resource_changed"}],"expires_after_seconds":3600,"expiry_action":"pause"}`,
		`{"blocked_requirement_ids":["condition"],"wake_event_types":["resource_changed"],"wake_sources":[{"kind":"timer","id":"a","event_type":"resource_changed"}],"expires_after_seconds":3600,"expiry_action":"pause"}`,
		`{"blocked_requirement_ids":["condition"],"wake_event_types":["resource_changed"],"wake_sources":[{"kind":"app","id":"../a","event_type":"resource_changed"}],"expires_after_seconds":3600,"expiry_action":"pause"}`,
		`{"blocked_requirement_ids":["condition"],"wake_event_types":["resource_changed"],"wake_sources":[{"kind":"app","id":"a","event_type":"workspace_changed"}],"expires_after_seconds":3600,"expiry_action":"pause"}`,
		`{"blocked_requirement_ids":["condition"],"wake_event_types":["resource_changed"],"wake_sources":[{"kind":"app","id":"a","event_type":"resource_changed","authorization_version":7}],"expires_after_seconds":3600,"expiry_action":"pause"}`,
		`{"blocked_requirement_ids":["condition"],"wake_event_types":["resource_changed"],"wake_sources":[{"kind":"app","id":"a","event_type":"resource_changed"},{"kind":"app","id":"a","event_type":"resource_changed"}],"expires_after_seconds":3600,"expiry_action":"pause"}`,
		`{"blocked_requirement_ids":["condition"],"wake_event_types":["resource_changed","resource_changed"],"recheck_after_seconds":30,"expires_after_seconds":3600,"expiry_action":"pause"}`,
		`{"blocked_requirement_ids":["condition"],"wake_event_types":["resource_changed"],"wake_sources":[],"recheck_after_seconds":0,"expires_after_seconds":3600,"expiry_action":"pause"}`,
		`{"blocked_requirement_ids":["condition"],"wake_event_types":["resource_changed"],"wake_sources":[{"kind":"app","id":"a","id":"b","event_type":"resource_changed"}],"expires_after_seconds":3600,"expiry_action":"pause"}`,
	} {
		if _, err := parseCloudDSHTaskChildWaitArguments(raw); err == nil {
			t.Fatalf("invalid child source was accepted: %s", raw)
		}
	}
}
