package app

import (
	"bytes"
	"crypto/sha256"
	"strings"
	"testing"
	"time"
)

func taskModelResponseFixture(t *testing.T) (*Sealer, ModelCallReservation) {
	t.Helper()
	fence := &ModelTaskFence{TaskID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567", LeaseOwner: "worker-1", LeaseVersion: 1,
		AgentInstanceID: "agent-1", AgentGeneration: 1, AgentSessionID: "session-1", AgentRootSessionID: "root-session-1",
		AuthorizationVersion: 1, ThroughSequence: 0, EngineVersion: "dsh-1", ProfileVersion: "v1"}
	callID, err := DSHModelCallID(fence.TaskID, fence.AgentSessionID, fence.ThroughSequence)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("request"))
	reservation := ModelCallReservation{Source: ModelCallTask, Task: fence, OwnerID: fence.InitiatorID, ModelID: "p1234567",
		ProviderEndpoint: "https://api.example.test/v1", ProviderModel: "test-model", ConnectionVersion: time.Unix(1, 0), CallID: callID, RequestDigest: digest[:]}
	sealer, err := NewSealer(bytes.Repeat([]byte{0x5a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return sealer, reservation
}

func TestTaskModelResponseSealOpenAndRejectsChangedFence(t *testing.T) {
	sealer, reservation := taskModelResponseFixture(t)
	want := ModelResponse{Reasoning: "private reasoning", ReasoningSummary: "Supported summary only", ToolCalls: []ModelToolCall{{CallID: "tool-1", Name: "lookup", Arguments: `{"query":"x"}`}},
		Usage: ModelUsage{Known: true, InputTokens: 4, OutputTokens: 2}, StopReason: "tool_calls", ProviderReportedModel: "provider-snapshot-3"}
	record, err := SealTaskModelResponse(sealer, reservation, want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := OpenTaskModelResponse(sealer, record, reservation)
	if err != nil || got.Reasoning != want.Reasoning || got.ReasoningSummary != want.ReasoningSummary || got.Text != want.Text || got.StopReason != want.StopReason ||
		got.Usage != want.Usage || got.ProviderReportedModel != want.ProviderReportedModel || len(got.ToolCalls) != 1 || got.ToolCalls[0] != want.ToolCalls[0] {
		t.Fatalf("response round trip = %#v, err=%v", got, err)
	}
	invalidReportedModel := want
	invalidReportedModel.ProviderReportedModel = "provider-model\nspoof"
	if ValidDSHModelResponse(invalidReportedModel) {
		t.Fatal("invalid provider-reported model identity crossed the Task response boundary")
	}

	changed := reservation
	changed.Task = normalizedModelTaskFence(reservation.Task)
	changed.Task.ThroughSequence++
	changed.CallID, err = DSHModelCallID(changed.Task.TaskID, changed.Task.AgentSessionID, changed.Task.ThroughSequence)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenTaskModelResponse(sealer, record, changed); err == nil {
		t.Fatal("response opened for a different checkpoint")
	}
	wrongSource := reservation
	wrongSource.Source = ModelCallClient
	if _, err := SealTaskModelResponse(sealer, wrongSource, want); err == nil {
		t.Fatal("Task response was sealed for a non-Task source")
	}
	oversized := ModelResponse{Text: strings.Repeat("x", MaxDSHModelResponseTextBytes+1), StopReason: "stop",
		Usage: ModelUsage{Known: true, InputTokens: 1, OutputTokens: 1}}
	if _, err := SealTaskModelResponse(sealer, reservation, oversized); err == nil {
		t.Fatal("oversized response was sealed")
	}
	invalidSummary := ModelResponse{ReasoningSummary: strings.Repeat("x", MaxDSHModelResponseTextBytes+1), Text: "answer", StopReason: "stop",
		Usage: ModelUsage{Known: true, InputTokens: 1, OutputTokens: 1}}
	if _, err := SealTaskModelResponse(sealer, reservation, invalidSummary); err == nil {
		t.Fatal("oversized reasoning summary was sealed")
	}

	tampered := record
	tampered.Ciphertext = append([]byte(nil), record.Ciphertext...)
	tampered.Ciphertext[len(tampered.Ciphertext)-1] ^= 1
	if _, err := OpenTaskModelResponse(sealer, tampered, reservation); err == nil {
		t.Fatal("tampered response opened")
	}

	changedGeneration := reservation
	changedGeneration.Task = normalizedModelTaskFence(reservation.Task)
	changedGeneration.Task.AgentInstanceID = "agent-2"
	changedGeneration.Task.AgentGeneration = 2
	if _, err := OpenTaskModelResponse(sealer, record, changedGeneration); err != nil {
		t.Fatalf("valid successor generation could not open prior response: %v", err)
	}
}

func TestTaskModelResponseSealOpenKnownTextTruncationWithoutReasoning(t *testing.T) {
	sealer, reservation := taskModelResponseFixture(t)
	response := ModelResponse{Reasoning: "private reasoning", ReasoningSummary: "Supported partial summary", Text: "saved visible prefix",
		Usage: ModelUsage{Known: true, InputTokens: 6, OutputTokens: 3}, StopReason: "length", ProviderReportedModel: "provider-snapshot-3"}
	partial := response
	partial.Reasoning = ""
	if !validTaskModelTruncatedTextResponse(partial) {
		t.Fatal("valid known text truncation was rejected")
	}
	record, err := SealTaskModelResponse(sealer, reservation, partial)
	if err != nil {
		t.Fatal(err)
	}
	got, err := OpenTaskModelResponse(sealer, record, reservation)
	if err != nil || got.StopReason != "length" || got.Text != response.Text || got.Reasoning != "" ||
		got.ReasoningSummary != response.ReasoningSummary || got.Usage != response.Usage {
		t.Fatalf("partial response round trip = %#v, err=%v", got, err)
	}
	for name, invalid := range map[string]ModelResponse{
		"content filter": {Text: "filtered", Usage: response.Usage, StopReason: "content_filter", ProviderReportedModel: response.ProviderReportedModel},
		"unknown usage":  {Text: "partial", StopReason: "length", ProviderReportedModel: response.ProviderReportedModel},
		"empty prefix":   {StopReason: "length", Usage: response.Usage, ProviderReportedModel: response.ProviderReportedModel},
		"tool call": {Text: "partial", ToolCalls: []ModelToolCall{{CallID: "call-1", Name: "lookup", Arguments: `{}`}},
			Usage: response.Usage, StopReason: "length", ProviderReportedModel: response.ProviderReportedModel},
	} {
		t.Run(name, func(t *testing.T) {
			if validTaskModelTruncatedTextResponse(invalid) {
				t.Fatal("invalid partial response was accepted")
			}
			if _, err := SealTaskModelResponse(sealer, reservation, invalid); err == nil {
				t.Fatal("invalid partial response was sealed")
			}
		})
	}
}

func TestTaskModelResponseBindsAdaptiveLedgerAndFinalDSHCallIDsSeparately(t *testing.T) {
	sealer, reservation := taskModelResponseFixture(t)
	reservation.Task = normalizedModelTaskFence(reservation.Task)
	reservation.Task.ThroughSequence = 7
	ledgerCallID, err := DSHModelCallID(reservation.Task.TaskID, reservation.Task.AgentSessionID, 5)
	if err != nil {
		t.Fatal(err)
	}
	dshCallID, err := DSHModelCallID(reservation.Task.TaskID, reservation.Task.AgentSessionID, reservation.Task.ThroughSequence)
	if err != nil {
		t.Fatal(err)
	}
	if ledgerCallID == dshCallID {
		t.Fatal("fixture must keep prepare ledger and final DSH call identities distinct")
	}
	reservation.CallID, reservation.DSHCallID = ledgerCallID, dshCallID
	reservation.BudgetPlanID, reservation.BudgetCallID, reservation.BudgetRequestDigest =
		"budget-plan-123", "budget-call-123", strings.Repeat("a", 64)
	response := ModelResponse{Text: "budgeted response", Usage: ModelUsage{Known: true, InputTokens: 4, OutputTokens: 2},
		StopReason: "stop", ProviderReportedModel: "provider-snapshot-3"}
	record, err := SealTaskModelResponse(sealer, reservation, response)
	if err != nil {
		t.Fatalf("seal budgeted response with separate ledger and DSH identities: %v", err)
	}
	if got, err := OpenTaskModelResponse(sealer, record, reservation); err != nil || got.Text != response.Text {
		t.Fatalf("budgeted response did not round trip with separate IDs: response=%+v err=%v", got, err)
	}

	changedFrame := reservation
	changedFrame.DSHCallID, _ = DSHModelCallID(reservation.Task.TaskID, reservation.Task.AgentSessionID, 6)
	if _, err := OpenTaskModelResponse(sealer, record, changedFrame); err == nil {
		t.Fatal("adaptive response opened for a different final DSH frame")
	}
	changedLedger := reservation
	changedLedger.CallID, _ = DSHModelCallID(reservation.Task.TaskID, reservation.Task.AgentSessionID, 4)
	if _, err := OpenTaskModelResponse(sealer, record, changedLedger); err == nil {
		t.Fatal("adaptive response opened for a different ledger call")
	}

	sameID := reservation
	sameID.CallID = dshCallID
	sameRecord, err := SealTaskModelResponse(sealer, sameID, response)
	if err != nil {
		t.Fatalf("seal budgeted response when prepare and final IDs are equal: %v", err)
	}
	if got, err := OpenTaskModelResponse(sealer, sameRecord, sameID); err != nil || got.Text != response.Text {
		t.Fatalf("budgeted response with equal ledger and DSH IDs did not round trip: response=%+v err=%v", got, err)
	}
	wrongSameID := sameID
	wrongSameID.CallID = ledgerCallID
	if _, err := OpenTaskModelResponse(sealer, sameRecord, wrongSameID); err == nil {
		t.Fatal("adaptive response with equal IDs opened for a different ledger call")
	}

	partialBudget := reservation
	partialBudget.BudgetRequestDigest = ""
	if _, err := SealTaskModelResponse(sealer, partialBudget, response); err == nil {
		t.Fatal("response with a partial adaptive budget identity was sealed")
	}
	missingFrameID := reservation
	missingFrameID.DSHCallID = ""
	if _, err := SealTaskModelResponse(sealer, missingFrameID, response); err == nil {
		t.Fatal("response with a missing adaptive DSH frame ID was sealed")
	}
}

func TestTaskModelResponseBindsRecoveryLedgerAndDSHFrameSeparately(t *testing.T) {
	sealer, reservation := taskModelResponseFixture(t)
	failedCallID := reservation.CallID
	parentSessionID := reservation.Task.AgentRootSessionID
	reservation.Task.AgentRootSessionID = reservation.Task.AgentSessionID
	reservation.Task.TaskRevision = 9
	ledgerID, frameID, err := TaskModelRecoveryAttemptIDs(reservation.Task.TaskID, reservation.Task.TaskRevision,
		failedCallID, reservation.Task.ThroughSequence, 1)
	if err != nil {
		t.Fatal(err)
	}
	reservation.CallID, reservation.Task.RecoveryCallID = ledgerID, ledgerID
	reservation.DSHCallID, reservation.Task.RecoveryDSHCallID = frameID, frameID
	if ledgerID == frameID || ledgerID == failedCallID || frameID == failedCallID {
		t.Fatal("recovery ledger, recovery frame and failed call must have distinct identities")
	}
	response := ModelResponse{Text: "recovered", Usage: ModelUsage{Known: true, InputTokens: 2, OutputTokens: 1},
		StopReason: "stop", ProviderReportedModel: "provider-snapshot-3"}
	record, err := SealTaskModelResponse(sealer, reservation, response)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := OpenTaskModelResponse(sealer, record, reservation); err != nil || got.Text != response.Text {
		t.Fatalf("recovery response did not round trip with separate frame and ledger IDs: response=%+v err=%v", got, err)
	}
	changedFrame := reservation
	changedFrame.DSHCallID = failedCallID
	if _, err := OpenTaskModelResponse(sealer, record, changedFrame); err == nil {
		t.Fatal("recovery response opened for a different DSH frame")
	}
	changedLedger := reservation
	changedLedger.CallID = failedCallID
	if _, err := OpenTaskModelResponse(sealer, record, changedLedger); err == nil {
		t.Fatal("recovery response opened for a different ledger call")
	}
	changedRevision := reservation
	changedRevision.Task = normalizedModelTaskFence(reservation.Task)
	changedRevision.Task.TaskRevision++
	if _, err := OpenTaskModelResponse(sealer, record, changedRevision); err == nil {
		t.Fatal("recovery response opened for a different Task revision")
	}
	child := reservation
	child.Task = normalizedModelTaskFence(reservation.Task)
	child.Task.AgentRootSessionID = parentSessionID
	if _, err := SealTaskModelResponse(sealer, child, response); err == nil {
		t.Fatal("recovery response was sealed for a child session")
	}
}
