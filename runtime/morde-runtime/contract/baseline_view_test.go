package contract

import (
	"strings"
	"testing"
)

func TestPinTaskWorkspaceBaselineViewIdentityValidation(t *testing.T) {
	request := PinTaskWorkspaceBaselineViewRequest{
		ProtocolVersion: ProtocolVersion,
		HostFence:       HostFence{HostID: "habc1234", RuntimeGeneration: 2, RuntimeInstanceID: "runtime-2", ControlVersion: 3},
		TaskID:          "qabc1234", WorkspaceID: "wabc1234", BindingVersion: 4, InputRevision: 5,
		WorkspaceCheckpointRevision: 6, InputManifestSHA256: strings.Repeat("a", 64),
		SourceViewID: "v" + strings.Repeat("b", 64), SourceSnapshotSHA256: strings.Repeat("c", 64),
		PairingReceiptSHA256: strings.Repeat("d", 64),
	}
	if !ValidPinTaskWorkspaceBaselineViewRequest(request, request.TaskID) {
		t.Fatal("valid pin request was rejected")
	}
	response := PinTaskWorkspaceBaselineViewResponse{
		ProtocolVersion: request.ProtocolVersion, HostFence: request.HostFence, TaskID: request.TaskID,
		WorkspaceID: request.WorkspaceID, BindingVersion: request.BindingVersion, InputRevision: request.InputRevision,
		WorkspaceCheckpointRevision: request.WorkspaceCheckpointRevision, InputManifestSHA256: request.InputManifestSHA256,
		SourceViewID: request.SourceViewID, SourceSnapshotSHA256: request.SourceSnapshotSHA256,
		PairingReceiptSHA256: request.PairingReceiptSHA256, BaselineViewID: "v" + strings.Repeat("e", 64),
		BaselineSnapshotSHA256: strings.Repeat("f", 64), ReadOnly: true,
	}
	if !ValidPinTaskWorkspaceBaselineViewResponse(response, request) {
		t.Fatal("matching read-only response was rejected")
	}
	response.ReadOnly = false
	if ValidPinTaskWorkspaceBaselineViewResponse(response, request) {
		t.Fatal("writable baseline response was accepted")
	}
	response.ReadOnly = true
	response.PairingReceiptSHA256 = strings.Repeat("0", 64)
	if ValidPinTaskWorkspaceBaselineViewResponse(response, request) {
		t.Fatal("response with a different pairing receipt was accepted")
	}
	request.SourceSnapshotSHA256 = strings.Repeat("C", 64)
	if ValidPinTaskWorkspaceBaselineViewRequest(request, request.TaskID) {
		t.Fatal("uppercase source digest was accepted")
	}
}
