package runtimecore

import (
	"encoding/json"
	"strings"
	"testing"

	"morde-runtime/contract"
)

func TestProjectGateRequestBindsSnapshotAndCannotShareAnotherMode(t *testing.T) {
	request := contract.ExecuteRequest{Capability: "shell.exec", Action: "run", WorkspaceViewID: "v" + strings.Repeat("b", 64),
		Arguments:        json.RawMessage(`{"command":"go build ./..."}`),
		ProjectGateCheck: &contract.ProjectGateCheck{Version: 1, Kind: "build", WorkingDirectory: "server", WorkspaceSnapshotSHA256: strings.Repeat("a", 64)}}
	_, original, err := normalizedRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	clone := cloneRequest(&request)
	clone.ProjectGateCheck.WorkspaceSnapshotSHA256 = strings.Repeat("c", 64)
	if request.ProjectGateCheck.WorkspaceSnapshotSHA256 != strings.Repeat("a", 64) {
		t.Fatal("cloning a gate request retained a mutable pointer")
	}
	_, changed, err := normalizedRequest(*clone)
	if err != nil || changed == original {
		t.Fatal("changed candidate was not bound to the Runtime operation")
	}
	for name, mutate := range map[string]func(*contract.ExecuteRequest){
		"invalid kind":       func(r *contract.ExecuteRequest) { r.ProjectGateCheck.Kind = "test" },
		"escaping directory": func(r *contract.ExecuteRequest) { r.ProjectGateCheck.WorkingDirectory = "../server" },
		"missing snapshot":   func(r *contract.ExecuteRequest) { r.ProjectGateCheck.WorkspaceSnapshotSHA256 = "" },
		"missing view":       func(r *contract.ExecuteRequest) { r.WorkspaceViewID = "" },
		"other capability":   func(r *contract.ExecuteRequest) { r.Capability = "file.read" },
		"capture also set":   func(r *contract.ExecuteRequest) { r.OutputCapture = &contract.SupplementalOutputCaptureIdentity{} },
		"pair also set":      func(r *contract.ExecuteRequest) { r.RegressionTestPair = &contract.RegressionTestPairRequest{} },
	} {
		t.Run(name, func(t *testing.T) {
			value := cloneRequest(&request)
			mutate(value)
			if _, _, err := normalizedRequest(*value); err == nil {
				t.Fatal("invalid project gate request accepted")
			}
		})
	}
}
