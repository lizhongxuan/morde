package worker

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"

	"morde/server/internal/app"
)

type cloudDSHToolModelCall struct {
	name      string
	arguments [sha256.Size]byte
}

// Only the response just delivered to this DSH session can issue its next
// assistant message. Keep the gateway receipt and bounded argument fingerprints.
type cloudDSHToolModelBatch struct {
	reference    app.TaskToolModelReference
	assistantSeq int64
	calls        map[string]cloudDSHToolModelCall
}

func (state *cloudDSHSessionState) rememberToolModelEvidence(model app.ModelCall, response app.ModelResponse) {
	state.toolModelEvidence = nil
	ref, fence := response.TaskModelEvidence, model.Task
	if ref == nil || fence == nil || model.Source != app.ModelCallTask || fence.TaskID != state.identity.TaskID ||
		fence.OwnerID != state.identity.OwnerID || fence.AgentSessionID != state.identity.SessionID ||
		ref.TaskRevision != fence.TaskRevision || ref.LedgerCallID == "" ||
		ref.LedgerCallID != cmp.Or(fence.RecoveryCallID, model.LedgerCallID, model.CallID) ||
		len(response.ToolCalls) == 0 || len(response.ToolCalls) > app.MaxDSHModelResponseToolCalls {
		return
	}
	calls := make(map[string]cloudDSHToolModelCall, len(response.ToolCalls))
	for _, call := range response.ToolCalls {
		args, valid := canonicalCloudDSHJSON([]byte(call.Arguments))
		if _, duplicate := calls[call.CallID]; duplicate || !valid {
			return
		}
		calls[call.CallID] = cloudDSHToolModelCall{name: call.Name, arguments: sha256.Sum256(args)}
	}
	state.toolModelEvidence = &cloudDSHToolModelBatch{reference: *ref, assistantSeq: -1, calls: calls}
}

// Bind once to the first committed assistant message after the response. A
// missing ID or tool IDs split across messages leave the provenance unknown.
func (state *cloudDSHSessionState) bindToolModelCheckpoint(payload string) {
	batch := state.toolModelEvidence
	if batch == nil || batch.assistantSeq >= 0 {
		return
	}
	var page struct {
		Events []struct {
			Sequence int64  `json:"seq"`
			Type     string `json:"type"`
		} `json:"events"`
	}
	if json.Unmarshal([]byte(payload), &page) != nil {
		state.toolModelEvidence = nil
		return
	}
	for _, event := range page.Events {
		if event.Type == "assistant/message" {
			batch.assistantSeq = event.Sequence
			break
		}
	}
	for id := range batch.calls {
		call := state.history.calls[id]
		if batch.assistantSeq < 0 || call == nil || call.historical || call.assistantSeq != batch.assistantSeq {
			state.toolModelEvidence = nil
			return
		}
	}
}

func (state *cloudDSHSessionState) takeToolModelEvidence(rawID string, revision int64) *app.TaskToolModelReference {
	batch := state.toolModelEvidence
	if batch == nil {
		return nil
	}
	expected, found := batch.calls[rawID]
	if !found {
		return nil
	}
	delete(batch.calls, rawID)
	if len(batch.calls) == 0 {
		state.toolModelEvidence = nil
	}
	call := state.history.calls[rawID]
	if batch.reference.TaskRevision != revision || batch.assistantSeq < 0 || call == nil ||
		call.historical || !call.callSeen || call.resultSeen || call.status != "" ||
		call.assistantSeq != batch.assistantSeq || call.callSeq <= call.assistantSeq || call.callSeq > state.through ||
		call.name != expected.name || sha256.Sum256(call.arguments) != expected.arguments {
		return nil
	}
	reference := batch.reference
	return &reference
}
