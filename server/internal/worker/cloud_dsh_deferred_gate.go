package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"morde/server/internal/app"
	"morde/server/internal/domain"
)

const cloudDSHDeferredGateMarkerPrefix = "MORDE_TASK_GATE_DEFERRED_V1 "

var cloudDSHDeferredGateToolName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,127}$`)

type cloudDSHDeferredGateMarker struct {
	RequestID      string `json:"request_id"`
	RequestVersion int64  `json:"request_version"`
	RequestKind    string `json:"request_kind"`
	TaskRevision   int64  `json:"task_revision"`
	StepID         string `json:"step_id"`
	CallID         string `json:"call_id"`
	ToolName       string `json:"tool_name"`
	RequestHash    string `json:"request_hash"`
	OperationKey   string `json:"operation_key"`
	OperationID    string `json:"operation_id"`
}

func cloudDSHDeferredGateMarkerOutput(gate *app.AgentToolDeferredGate, output string) (string, error) {
	marker, err := cloudDSHDeferredGateMarkerFor(gate)
	if err != nil || !validCloudDSHDeferredGateHumanOutput(output) {
		return "", errors.New("dsh deferred gate result is invalid")
	}
	encoded, err := json.Marshal(marker)
	if err != nil {
		return "", errors.New("dsh deferred gate marker could not be encoded")
	}
	return cloudDSHDeferredGateMarkerPrefix + string(encoded) + "\n" + output, nil
}

func parseCloudDSHDeferredGateMarker(output string) (*app.AgentToolDeferredGate, string, error) {
	line, humanOutput, found := strings.Cut(output, "\n")
	if !found || !strings.HasPrefix(line, cloudDSHDeferredGateMarkerPrefix) ||
		!validCloudDSHDeferredGateHumanOutput(humanOutput) {
		return nil, "", errors.New("dsh deferred gate marker is missing")
	}
	raw := strings.TrimPrefix(line, cloudDSHDeferredGateMarkerPrefix)
	if !utf8.ValidString(raw) || !uniqueCloudDSHJSON([]byte(raw)) {
		return nil, "", errors.New("dsh deferred gate marker JSON is invalid")
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	var marker cloudDSHDeferredGateMarker
	if decoder.Decode(&marker) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, "", errors.New("dsh deferred gate marker fields are invalid")
	}
	canonical, err := json.Marshal(marker)
	if err != nil || string(canonical) != raw {
		return nil, "", errors.New("dsh deferred gate marker is not compact canonical JSON")
	}
	gate, err := cloudDSHDeferredGateFromMarker(marker)
	if err != nil {
		return nil, "", err
	}
	return gate, humanOutput, nil
}

func cloudDSHDeferredGateMarkerFor(gate *app.AgentToolDeferredGate) (cloudDSHDeferredGateMarker, error) {
	if gate == nil || len(gate.RequestHash) != sha256.Size {
		return cloudDSHDeferredGateMarker{}, errors.New("dsh deferred gate metadata is unavailable")
	}
	marker := cloudDSHDeferredGateMarker{
		RequestID: gate.RequestID, RequestVersion: gate.RequestVersion, RequestKind: gate.RequestKind,
		TaskRevision: gate.TaskRevision, StepID: gate.StepID, CallID: gate.CallID, ToolName: gate.ToolName,
		RequestHash: hex.EncodeToString(gate.RequestHash), OperationKey: gate.OperationKey, OperationID: gate.OperationID,
	}
	if _, err := cloudDSHDeferredGateFromMarker(marker); err != nil {
		return cloudDSHDeferredGateMarker{}, err
	}
	return marker, nil
}

func cloudDSHDeferredGateFromMarker(marker cloudDSHDeferredGateMarker) (*app.AgentToolDeferredGate, error) {
	requestHash, err := hex.DecodeString(marker.RequestHash)
	if err != nil || len(requestHash) != sha256.Size || hex.EncodeToString(requestHash) != marker.RequestHash ||
		!domain.ValidPendingRequestID(marker.RequestID) || marker.RequestVersion < 1 ||
		(marker.RequestKind != "approval" && marker.RequestKind != "clarification") || marker.TaskRevision < 0 ||
		!domain.ValidStepID(marker.StepID) || !cloudDSHID.MatchString(marker.CallID) ||
		!cloudDSHDeferredGateToolName.MatchString(marker.ToolName) || marker.OperationKey != app.AgentOperationKey(marker.CallID) ||
		(marker.OperationID != "" && !domain.ValidOperationID(marker.OperationID)) {
		return nil, errors.New("dsh deferred gate metadata is invalid")
	}
	return &app.AgentToolDeferredGate{RequestID: marker.RequestID, RequestVersion: marker.RequestVersion,
		RequestKind: marker.RequestKind, TaskRevision: marker.TaskRevision, StepID: marker.StepID,
		CallID: marker.CallID, ToolName: marker.ToolName, RequestHash: requestHash,
		OperationKey: marker.OperationKey, OperationID: marker.OperationID}, nil
}

func cloudDSHDeferredGateMarkerMatchesCall(gate *app.AgentToolDeferredGate, callID, toolName string, arguments []byte) bool {
	if gate == nil || gate.CallID != callID || gate.ToolName != toolName || !json.Valid(arguments) {
		return false
	}
	encoded, err := json.Marshal(struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}{Name: toolName, Arguments: arguments})
	if err != nil {
		return false
	}
	hash := sha256.Sum256(encoded)
	return hex.EncodeToString(hash[:]) == hex.EncodeToString(gate.RequestHash)
}

func cloudDSHGateDecision(value string) (string, bool) {
	switch value {
	case "approved", "approve":
		return "approved", true
	case "rejected", "reject":
		return "rejected", true
	case "expired":
		return "expired", true
	case "answered":
		return "answered", true
	default:
		return "", false
	}
}

func cloudDSHTaskGateNotPending(err error) bool {
	var domainErr *domain.Error
	return errors.As(err, &domainErr) && domainErr != nil && domainErr.Details["reason"] == "gate_not_pending"
}

func cloudDSHGateResolutionFrame(identity cloudDSHIdentity, resolution app.AgentTaskGateResolution,
	result app.AgentToolResult) (map[string]any, error) {
	decision, validDecision := cloudDSHGateDecision(resolution.Decision)
	if !validDecision || (result.Status != app.AgentToolSucceeded && result.Status != app.AgentToolFailed) ||
		!utf8.ValidString(result.Output) || len(result.Output) > cloudDSHMaxText || strings.ContainsRune(result.Output, '\x00') ||
		len(resolution.RequestHash) != sha256.Size {
		return nil, errors.New("dsh gate resolution result is invalid")
	}
	return map[string]any{
		"type": "tool_gate_resolution", "task_id": identity.TaskID, "owner_id": identity.OwnerID,
		"agent_id": identity.AgentID, "generation": identity.Generation,
		"authorization_version": identity.AuthorizationVersion, "session_id": identity.SessionID,
		"request_id": resolution.RequestID, "request_version": resolution.RequestVersion,
		"request_kind": resolution.Kind, "task_revision": resolution.TaskRevision,
		"step_id": resolution.StepID, "call_id": resolution.CallID, "tool_name": resolution.ToolName,
		"request_hash": hex.EncodeToString(resolution.RequestHash), "operation_key": resolution.OperationKey,
		"operation_id": resolution.OperationID, "decision": decision, "result_status": string(result.Status),
		"output": result.Output, "state_version": resolution.RequestVersion,
	}, nil
}

func validCloudDSHDeferredGateHumanOutput(output string) bool {
	return utf8.ValidString(output) && len(output) > 0 && len(output) <= 64<<10 &&
		!strings.ContainsAny(output, "\x00\r\n") && !strings.HasPrefix(output, cloudDSHDeferredGateMarkerPrefix)
}
