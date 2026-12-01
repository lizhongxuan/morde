package contract

import (
	"context"
	"strings"
	"testing"
	"time"
)

func validCaptureIdentity() SupplementalOutputCaptureIdentity {
	return SupplementalOutputCaptureIdentity{
		OwnerID: "uabc1234", TaskID: "qabc1234", AuthorizationVersion: 1, TaskRevision: 0,
		WorkspaceID: "wabc1234", WorkspaceAuthorizationVersion: 0, WorkspaceBindingVersion: 1,
		WorkspaceViewID: "v" + strings.Repeat("a", 64), WorkspaceCheckpointRevision: 0,
		StepID: "sabc1234", CallID: "call-1",
	}
}

func TestSupplementalOutputCaptureRequiresScopedIdentity(t *testing.T) {
	valid := validCaptureIdentity()
	if !ValidSupplementalOutputCaptureIdentity(valid) {
		t.Fatal("valid capture identity rejected")
	}
	cases := []struct {
		name   string
		mutate func(*SupplementalOutputCaptureIdentity)
	}{
		{"owner from different identifier type", func(v *SupplementalOutputCaptureIdentity) { v.OwnerID = "qabc1234" }},
		{"invalid task characters", func(v *SupplementalOutputCaptureIdentity) { v.TaskID = "qAbc1234" }},
		{"missing authorization", func(v *SupplementalOutputCaptureIdentity) { v.AuthorizationVersion = 0 }},
		{"negative task revision", func(v *SupplementalOutputCaptureIdentity) { v.TaskRevision = -1 }},
		{"invalid workspace", func(v *SupplementalOutputCaptureIdentity) { v.WorkspaceID = "wshort" }},
		{"negative workspace authorization", func(v *SupplementalOutputCaptureIdentity) { v.WorkspaceAuthorizationVersion = -1 }},
		{"missing binding", func(v *SupplementalOutputCaptureIdentity) { v.WorkspaceBindingVersion = 0 }},
		{"uppercase view digest", func(v *SupplementalOutputCaptureIdentity) { v.WorkspaceViewID = "v" + strings.Repeat("A", 64) }},
		{"non-hex view digest", func(v *SupplementalOutputCaptureIdentity) { v.WorkspaceViewID = "v" + strings.Repeat("g", 64) }},
		{"short view digest", func(v *SupplementalOutputCaptureIdentity) { v.WorkspaceViewID = "v123" }},
		{"negative checkpoint", func(v *SupplementalOutputCaptureIdentity) { v.WorkspaceCheckpointRevision = -1 }},
		{"invalid step", func(v *SupplementalOutputCaptureIdentity) { v.StepID = "sabc123/" }},
		{"empty call", func(v *SupplementalOutputCaptureIdentity) { v.CallID = "" }},
		{"oversized call", func(v *SupplementalOutputCaptureIdentity) { v.CallID = strings.Repeat("a", 257) }},
		{"call with whitespace", func(v *SupplementalOutputCaptureIdentity) { v.CallID = "call 1" }},
		{"call with control character", func(v *SupplementalOutputCaptureIdentity) { v.CallID = "call\x7f1" }},
		{"call with invalid utf8", func(v *SupplementalOutputCaptureIdentity) { v.CallID = "\xff" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			candidate := valid
			tc.mutate(&candidate)
			if ValidSupplementalOutputCaptureIdentity(candidate) {
				t.Fatalf("accepted invalid capture identity: %+v", candidate)
			}
		})
	}
	valid.CallID = strings.Repeat("a", 256)
	if !ValidSupplementalOutputCaptureIdentity(valid) {
		t.Fatal("call identity at the length limit rejected")
	}
}

type captureTestSink struct{}

func (*captureTestSink) WriteSupplementalOutput(SupplementalOutputCaptureStream, []byte) bool {
	return true
}
func (*captureTestSink) MarkSupplementalOutputIncomplete(string)  {}
func (*captureTestSink) MarkSupplementalOutputUnsupported(string) {}

func TestSupplementalOutputSinkIsScopedToContext(t *testing.T) {
	sink := &captureTestSink{}
	if SupplementalOutputSinkFromContext(nil) != nil || SupplementalOutputSinkFromContext(context.Background()) != nil {
		t.Fatal("an unrelated context has an output sink")
	}
	ctx := WithSupplementalOutputSink(nil, sink)
	if SupplementalOutputSinkFromContext(ctx) != sink {
		t.Fatal("sink was not recovered from its context")
	}
	if WithSupplementalOutputSink(ctx, nil) != ctx {
		t.Fatal("nil sink unexpectedly replaced the context")
	}
	if !ValidSupplementalOutputCaptureStream(SupplementalOutputCaptureStdout) ||
		!ValidSupplementalOutputCaptureStream(SupplementalOutputCaptureStderr) ||
		ValidSupplementalOutputCaptureStream("other") {
		t.Fatal("capture stream validation accepted an unexpected stream")
	}
}

func TestWorkspaceDeletionValidatesIdentityAndUniqueness(t *testing.T) {
	fence := HostFence{HostID: "habc1234", RuntimeGeneration: 2, RuntimeInstanceID: "runtime-2", ControlVersion: 1}
	request := DeleteTaskWorkspaceViewRequest{ProtocolVersion: ProtocolVersion, HostFence: fence, TaskID: "qabc1234", RequestID: "zabc1234"}
	if !ValidDeleteTaskWorkspaceViewRequest(request, request.TaskID) {
		t.Fatal("valid deletion request rejected")
	}
	if ValidDeleteTaskWorkspaceViewRequest(request, "qabc1235") {
		t.Fatal("deletion request accepted for another task")
	}
	request.RequestID = "zinvalid!"
	if ValidDeleteTaskWorkspaceViewRequest(request, request.TaskID) {
		t.Fatal("deletion request accepted an invalid idempotency key")
	}

	first := PendingTaskWorkspaceViewDeletion{RequestID: "zabc1234", TaskID: "qabc1234"}
	second := PendingTaskWorkspaceViewDeletion{RequestID: "zabc1235", TaskID: "qabc1235"}
	cases := []struct {
		name       string
		snapshot   TaskWorkspaceViewDeletionSnapshot
		generation int64
		want       bool
	}{
		{"valid empty", TaskWorkspaceViewDeletionSnapshot{RuntimeGeneration: 2, Items: []PendingTaskWorkspaceViewDeletion{}}, 2, true},
		{"valid distinct tasks", TaskWorkspaceViewDeletionSnapshot{RuntimeGeneration: 2, Items: []PendingTaskWorkspaceViewDeletion{first, second}}, 2, true},
		{"nil items", TaskWorkspaceViewDeletionSnapshot{RuntimeGeneration: 2}, 2, false},
		{"wrong generation", TaskWorkspaceViewDeletionSnapshot{RuntimeGeneration: 2, Items: []PendingTaskWorkspaceViewDeletion{}}, 3, false},
		{"invalid generation", TaskWorkspaceViewDeletionSnapshot{RuntimeGeneration: 0, Items: []PendingTaskWorkspaceViewDeletion{}}, 0, false},
		{"duplicate request", TaskWorkspaceViewDeletionSnapshot{RuntimeGeneration: 2, Items: []PendingTaskWorkspaceViewDeletion{first, {RequestID: first.RequestID, TaskID: second.TaskID}}}, 2, false},
		{"duplicate task", TaskWorkspaceViewDeletionSnapshot{RuntimeGeneration: 2, Items: []PendingTaskWorkspaceViewDeletion{first, {RequestID: second.RequestID, TaskID: first.TaskID}}}, 2, false},
		{"invalid task", TaskWorkspaceViewDeletionSnapshot{RuntimeGeneration: 2, Items: []PendingTaskWorkspaceViewDeletion{{RequestID: first.RequestID, TaskID: "bad"}}}, 2, false},
		{"oversized snapshot", TaskWorkspaceViewDeletionSnapshot{RuntimeGeneration: 2, Items: make([]PendingTaskWorkspaceViewDeletion, 10001)}, 2, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidTaskWorkspaceViewDeletionSnapshot(tc.snapshot, tc.generation); got != tc.want {
				t.Fatalf("validation = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRegressionPairRequiresDifferentViewsAndValidEvidence(t *testing.T) {
	valid := RegressionTestPairRequest{
		BaselineViewID: "v" + strings.Repeat("a", 64), CandidateViewID: "v" + strings.Repeat("b", 64),
		BaselineSnapshotSHA256: strings.Repeat("c", 64), PairingReceiptSHA256: strings.Repeat("d", 64),
		CandidateCheckpointRevision: 1, CandidateSnapshotSHA256: strings.Repeat("e", 64),
	}
	if !ValidRegressionTestPairRequest(valid) {
		t.Fatal("valid regression pair rejected")
	}
	cases := []struct {
		name   string
		mutate func(*RegressionTestPairRequest)
	}{
		{"same baseline and candidate", func(v *RegressionTestPairRequest) { v.CandidateViewID = v.BaselineViewID }},
		{"invalid baseline view", func(v *RegressionTestPairRequest) { v.BaselineViewID = "bad" }},
		{"invalid candidate view", func(v *RegressionTestPairRequest) { v.CandidateViewID = "v" + strings.Repeat("G", 64) }},
		{"invalid baseline digest", func(v *RegressionTestPairRequest) { v.BaselineSnapshotSHA256 = strings.Repeat("C", 64) }},
		{"missing receipt", func(v *RegressionTestPairRequest) { v.PairingReceiptSHA256 = "" }},
		{"missing candidate checkpoint", func(v *RegressionTestPairRequest) { v.CandidateCheckpointRevision = 0 }},
		{"invalid candidate digest", func(v *RegressionTestPairRequest) { v.CandidateSnapshotSHA256 = "../bad" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			candidate := valid
			tc.mutate(&candidate)
			if ValidRegressionTestPairRequest(candidate) {
				t.Fatal("accepted an invalid regression pair")
			}
		})
	}
}

func TestApplicationInstallWireContract(t *testing.T) {
	fence := HostFence{HostID: "habc1234", RuntimeGeneration: 2, RuntimeInstanceID: "runtime-2", ControlVersion: 1}
	request := ApplicationInstallRequest{ProtocolVersion: ProtocolVersion, HostFence: fence, RequestID: "request-1"}
	if !ValidApplicationInstallRequest(request) {
		t.Fatal("valid install request rejected")
	}
	request.RequestID = " ../unsafe"
	if ValidApplicationInstallRequest(request) {
		t.Fatal("invalid install request accepted")
	}
	now := time.Now()
	response := ApplicationInstallResponse{ProtocolVersion: ProtocolVersion, HostFence: fence, Operation: ApplicationInstallOperation{
		ID: "app_1", ApplicationID: "wechat", Status: OperationFailed, ErrorCode: "digest_mismatch", CreatedAt: now, UpdatedAt: now,
	}}
	if !ValidApplicationInstallResponse(response) {
		t.Fatal("valid failed install response rejected")
	}
	response.Operation.ErrorCode = "unknown_failure"
	if ValidApplicationInstallResponse(response) {
		t.Fatal("response accepted an unknown failure reason")
	}
	for _, tc := range []struct {
		capability string
		want       bool
	}{{"file.read", true}, {"file.write", true}, {"shell.exec", true}, {"shell.output_capture", false}, {"browser.navigate", false}, {"", false}} {
		if got := WorkspaceScopedCapability(tc.capability); got != tc.want {
			t.Errorf("workspace scope for %q = %v, want %v", tc.capability, got, tc.want)
		}
	}
}
