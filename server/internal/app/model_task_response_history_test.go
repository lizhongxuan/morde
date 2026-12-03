package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func historicalTaskModelIdentity(request ModelCallReservation) HistoricalTaskModelResponseIdentity {
	return HistoricalTaskModelResponseIdentity{
		Fence: *request.Task, OwnerID: request.OwnerID, ProjectID: request.ProjectID,
		PersonalModel: request.PersonalModel, ModelID: request.ModelID, ProviderModel: request.ProviderModel,
		ConnectionVersion: request.ConnectionVersion, CallID: request.CallID, RequestDigest: request.RequestDigest,
		Usage: ModelUsage{Known: true, InputTokens: 4, OutputTokens: 2},
	}
}

// This format is from the first persisted-response implementation (631771512),
// before the endpoint and reported-model columns and fields existed.
func sealOldTaskModelResponse(t *testing.T, sealer *Sealer, request ModelCallReservation) TaskModelResponseRecord {
	t.Helper()
	identity := struct {
		Version              int    `json:"version"`
		OwnerID              string `json:"owner_id"`
		TaskOwnerID          string `json:"task_owner_id"`
		TaskID               string `json:"task_id"`
		CallID               string `json:"call_id"`
		DSHCallID            string `json:"dsh_call_id,omitempty"`
		TaskRevision         int64  `json:"task_revision,omitempty"`
		RequestDigest        string `json:"request_digest"`
		ModelID              string `json:"model_id"`
		ProviderModel        string `json:"provider_model"`
		ConnectionVersion    string `json:"connection_version"`
		ProjectID            string `json:"project_id"`
		PersonalModel        bool   `json:"personal_model"`
		AgentSessionID       string `json:"agent_session_id"`
		AgentRootSessionID   string `json:"agent_root_session_id"`
		AuthorizationVersion int64  `json:"authorization_version"`
		ThroughSequence      int64  `json:"through_sequence"`
		EngineVersion        string `json:"engine_version"`
		ProfileVersion       string `json:"profile_version"`
	}{Version: 1, OwnerID: request.OwnerID, TaskOwnerID: request.Task.OwnerID, TaskID: request.Task.TaskID,
		CallID: request.CallID, RequestDigest: fmt.Sprintf("%x", request.RequestDigest), ModelID: request.ModelID,
		ProviderModel: request.ProviderModel, ConnectionVersion: request.ConnectionVersion.UTC().Format(time.RFC3339Nano),
		ProjectID: request.ProjectID, PersonalModel: request.PersonalModel, AgentSessionID: request.Task.AgentSessionID,
		AgentRootSessionID: request.Task.AgentRootSessionID, AuthorizationVersion: request.Task.AuthorizationVersion,
		ThroughSequence: request.Task.ThroughSequence, EngineVersion: request.Task.EngineVersion, ProfileVersion: request.Task.ProfileVersion}
	if request.Task.RecoveryCallID != "" {
		identity.DSHCallID, identity.TaskRevision = request.DSHCallID, request.Task.TaskRevision
	}
	endpoint := ""
	if request.Task.RecoveryCallID != "" {
		endpoint = request.ProviderEndpoint
	}
	identityJSON, err := json.Marshal(identity)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := json.Marshal(struct {
		Identity        any    `json:"identity"`
		AgentInstanceID string `json:"agent_instance_id"`
		AgentGeneration int64  `json:"agent_generation"`
		Response        struct {
			Reasoning  string          `json:"reasoning"`
			Text       string          `json:"text"`
			ToolCalls  []taskModelCall `json:"tool_calls"`
			Usage      ModelUsage      `json:"usage"`
			StopReason string          `json:"stop_reason"`
			Endpoint   string          `json:"provider_endpoint,omitempty"`
		} `json:"response"`
	}{Identity: identity, AgentInstanceID: request.Task.AgentInstanceID, AgentGeneration: request.Task.AgentGeneration,
		Response: struct {
			Reasoning  string          `json:"reasoning"`
			Text       string          `json:"text"`
			ToolCalls  []taskModelCall `json:"tool_calls"`
			Usage      ModelUsage      `json:"usage"`
			StopReason string          `json:"stop_reason"`
			Endpoint   string          `json:"provider_endpoint,omitempty"`
		}{Text: "historical response", Usage: ModelUsage{Known: true, InputTokens: 4, OutputTokens: 2}, StopReason: "stop", Endpoint: endpoint}})
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := sealer.SealWithAAD(plain, append([]byte("morde-task-model-response-v1\n"), identityJSON...))
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(plain)
	return TaskModelResponseRecord{AgentInstanceID: request.Task.AgentInstanceID, AgentGeneration: request.Task.AgentGeneration,
		ProviderEndpoint: endpoint, Ciphertext: ciphertext, Digest: digest[:]}
}

func TestHistoricalTaskModelResponseBeforeRecoveryDSHMigration(t *testing.T) {
	sealer, request := taskModelResponseFixture(t)
	request.Task.AgentRootSessionID = request.Task.AgentSessionID
	request.Task.TaskRevision = 9
	canonicalDSH := request.CallID
	ledgerID, migratedDSH, err := TaskModelRecoveryAttemptIDs(request.Task.TaskID, request.Task.TaskRevision,
		canonicalDSH, request.Task.ThroughSequence, 1)
	if err != nil {
		t.Fatal(err)
	}
	request.CallID, request.Task.RecoveryCallID = ledgerID, ledgerID
	request.DSHCallID, request.Task.RecoveryDSHCallID = canonicalDSH, migratedDSH
	old := sealOldTaskModelResponse(t, sealer, request)
	identity := historicalTaskModelIdentity(request)
	identity.Recovery = &HistoricalTaskModelRecoveryIdentity{TaskRevision: request.Task.TaskRevision, Attempt: 1, DSHCallID: migratedDSH}
	if err := VerifyHistoricalTaskModelResponseKey(sealer, old, identity); err != nil {
		t.Fatalf("verify response made before recovery DSH identity migration: %v", err)
	}
	request.DSHCallID = migratedDSH
	if _, err := OpenTaskModelResponse(sealer, old, request); err == nil {
		t.Fatal("online Open accepted a response with the obsolete recovery DSH identity")
	}
	current, err := SealTaskModelResponse(sealer, request, ModelResponse{Text: "current recovery", StopReason: "stop",
		Usage: ModelUsage{Known: true, InputTokens: 4, OutputTokens: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyHistoricalTaskModelResponseKey(sealer, current, identity); err != nil {
		t.Fatalf("verify response made after recovery DSH identity migration: %v", err)
	}
	wrongSealer, err := NewSealer(bytes.Repeat([]byte{0x27}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyHistoricalTaskModelResponseKey(wrongSealer, old, identity); err == nil {
		t.Fatal("recovery was accepted when neither candidate matched the key")
	}
	forged := identity
	forged.Fence.AuthorizationVersion++
	if err := VerifyHistoricalTaskModelResponseKey(sealer, old, forged); err == nil {
		t.Fatal("recovery was accepted for a forged authenticated identity")
	}
	forged = identity
	forged.Usage.OutputTokens++
	if err := VerifyHistoricalTaskModelResponseKey(sealer, old, forged); err == nil {
		t.Fatal("recovery was accepted with changed ledger usage")
	}
	forged = identity
	forged.Budget = &HistoricalTaskModelBudgetIdentity{PlanID: "budget-plan-123", BudgetCallID: "budget-call-123",
		DSHCallID: migratedDSH, ThroughSequence: request.Task.ThroughSequence, RequestDigest: request.RequestDigest}
	if err := VerifyHistoricalTaskModelResponseKey(sealer, old, forged); err == nil {
		t.Fatal("obsolete recovery AAD was accepted as a budget preparation")
	}
}

func TestHistoricalTaskModelResponseOldAndCurrent(t *testing.T) {
	sealer, request := taskModelResponseFixture(t)
	old := sealOldTaskModelResponse(t, sealer, request)
	identity := historicalTaskModelIdentity(request)
	if err := VerifyHistoricalTaskModelResponseKey(sealer, old, identity); err != nil {
		t.Fatalf("verify old response with unrecorded endpoint: %v", err)
	}
	request.ProviderEndpoint = ""
	if _, err := OpenTaskModelResponse(sealer, old, request); err == nil {
		t.Fatal("online Open accepted an absent endpoint")
	}
	request.ProviderEndpoint = "https://api.example.test/v1"
	response := ModelResponse{Text: "current response", Usage: ModelUsage{Known: true, InputTokens: 4, OutputTokens: 2}, StopReason: "stop",
		ProviderReportedModel: "provider-snapshot-3"}
	current, err := SealTaskModelResponse(sealer, request, response)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyHistoricalTaskModelResponseKey(sealer, current, identity); err != nil {
		t.Fatalf("verify current response: %v", err)
	}

	wrongSealer, err := NewSealer(bytes.Repeat([]byte{0x27}, 32))
	if err != nil {
		t.Fatal(err)
	}
	changedCipher := current
	changedCipher.Ciphertext = append([]byte(nil), current.Ciphertext...)
	changedCipher.Ciphertext[len(changedCipher.Ciphertext)-1] ^= 1
	changedDigest := current
	changedDigest.Digest = append([]byte(nil), current.Digest...)
	changedDigest.Digest[0] ^= 1
	changedAgent := current
	changedAgent.AgentInstanceID = "another-agent"
	changedGeneration := current
	changedGeneration.AgentGeneration++
	changedEndpoint := current
	changedEndpoint.ProviderEndpoint = "https://another.example.test/v1"
	changedReported := current
	changedReported.ProviderReportedModel = "another-model"
	for name, tc := range map[string]struct {
		sealer *Sealer
		record TaskModelResponseRecord
	}{
		"wrong key": {wrongSealer, current}, "nil key": {nil, current}, "ciphertext": {sealer, changedCipher},
		"digest": {sealer, changedDigest}, "agent": {sealer, changedAgent}, "generation": {sealer, changedGeneration},
		"endpoint": {sealer, changedEndpoint}, "reported model": {sealer, changedReported},
	} {
		t.Run(name, func(t *testing.T) {
			if err := VerifyHistoricalTaskModelResponseKey(tc.sealer, tc.record, identity); err == nil {
				t.Fatal("changed response was accepted")
			}
		})
	}
	changedIdentity := identity
	changedIdentity.Fence = identity.Fence
	changedIdentity.Fence.AgentRootSessionID = "another-root"
	if err := VerifyHistoricalTaskModelResponseKey(sealer, current, changedIdentity); err == nil {
		t.Fatal("changed authenticated identity was accepted")
	}
	missingFence := identity
	missingFence.Fence.LeaseOwner = ""
	if err := VerifyHistoricalTaskModelResponseKey(sealer, current, missingFence); err == nil {
		t.Fatal("missing historical fence was accepted")
	}
	wrongUsage := identity
	wrongUsage.Usage.InputTokens++
	if err := VerifyHistoricalTaskModelResponseKey(sealer, current, wrongUsage); err == nil {
		t.Fatal("changed ledger usage was accepted")
	}
	missingUsage := identity
	missingUsage.Usage.Known = false
	if err := VerifyHistoricalTaskModelResponseKey(sealer, current, missingUsage); err == nil {
		t.Fatal("missing ledger usage was accepted")
	}
}

func TestHistoricalTaskModelResponseRejectsAuthenticatedBadEnvelope(t *testing.T) {
	sealer, request := taskModelResponseFixture(t)
	identity, aad, err := taskModelResponseAAD(request)
	if err != nil {
		t.Fatal(err)
	}
	base := taskModelResponseEnvelope{Identity: identity, AgentInstanceID: request.Task.AgentInstanceID,
		AgentGeneration: request.Task.AgentGeneration,
		Response:        taskModelResponseBody{Text: "response", Usage: ModelUsage{Known: true, InputTokens: 4, OutputTokens: 2}, StopReason: "stop"}}
	changedIdentity := base
	changedIdentity.Identity.OwnerID = "u7654321"
	changedAgent := base
	changedAgent.AgentGeneration++
	for name, tc := range map[string]struct {
		value    taskModelResponseEnvelope
		trailing bool
		unknown  bool
	}{
		"envelope identity": {value: changedIdentity},
		"envelope agent":    {value: changedAgent},
		"trailing data":     {value: base, trailing: true},
		"unknown field":     {value: base, unknown: true},
	} {
		t.Run(name, func(t *testing.T) {
			plain, err := json.Marshal(tc.value)
			if err != nil {
				t.Fatal(err)
			}
			if tc.trailing {
				plain = append(plain, []byte(`{}`)...)
			}
			if tc.unknown {
				plain = append(plain[:len(plain)-1], []byte(`,"unexpected":true}`)...)
			}
			ciphertext, err := sealer.SealWithAAD(plain, aad)
			if err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256(plain)
			record := TaskModelResponseRecord{AgentInstanceID: request.Task.AgentInstanceID,
				AgentGeneration: request.Task.AgentGeneration, Ciphertext: ciphertext, Digest: digest[:]}
			if err := VerifyHistoricalTaskModelResponseKey(sealer, record, historicalTaskModelIdentity(request)); err == nil {
				t.Fatal("authenticated invalid envelope was accepted")
			}
		})
	}
}

func TestHistoricalTaskModelResponseBudgetAndRecovery(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		budget, advance, recovery bool
		attempt                   int
	}{
		{name: "budget same frame", budget: true}, {name: "budget different frame", budget: true, advance: true},
		{name: "recovery first", recovery: true, attempt: 1}, {name: "recovery second", recovery: true, attempt: 2},
		{name: "budget recovery", budget: true, recovery: true, attempt: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sealer, request := taskModelResponseFixture(t)
			preparedThrough := request.Task.ThroughSequence
			if tc.advance || tc.recovery {
				request.Task.ThroughSequence = 7
			}
			frame, err := DSHModelCallID(request.Task.TaskID, request.Task.AgentSessionID, request.Task.ThroughSequence)
			if err != nil {
				t.Fatal(err)
			}
			var recovery *HistoricalTaskModelRecoveryIdentity
			if tc.recovery {
				request.Task.AgentRootSessionID = request.Task.AgentSessionID
				request.Task.TaskRevision = 9
				ledger, dsh, err := TaskModelRecoveryAttemptIDs(request.Task.TaskID, request.Task.TaskRevision, frame, request.Task.ThroughSequence, tc.attempt)
				if err != nil {
					t.Fatal(err)
				}
				request.CallID, request.Task.RecoveryCallID = ledger, ledger
				request.DSHCallID, request.Task.RecoveryDSHCallID = dsh, dsh
				recovery = &HistoricalTaskModelRecoveryIdentity{TaskRevision: request.Task.TaskRevision, Attempt: tc.attempt, DSHCallID: dsh}
				preparedThrough = request.Task.ThroughSequence
			} else {
				request.DSHCallID = frame
			}
			identity := historicalTaskModelIdentity(request)
			identity.Recovery = recovery
			if tc.budget {
				request.BudgetPlanID, request.BudgetCallID, request.BudgetRequestDigest = "budget-plan-123", "budget-call-123", strings.Repeat("a", 64)
				preparedDSH := request.CallID
				if tc.recovery {
					preparedDSH = request.DSHCallID
				}
				identity.Budget = &HistoricalTaskModelBudgetIdentity{PlanID: request.BudgetPlanID, BudgetCallID: request.BudgetCallID,
					DSHCallID: preparedDSH, ThroughSequence: preparedThrough, RequestDigest: append([]byte(nil), request.RequestDigest...)}
			}
			response := ModelResponse{Text: "response", Usage: ModelUsage{Known: true, InputTokens: 4, OutputTokens: 2}, StopReason: "stop"}
			record, err := SealTaskModelResponse(sealer, request, response)
			if err != nil {
				t.Fatal(err)
			}
			if err := VerifyHistoricalTaskModelResponseKey(sealer, record, identity); err != nil {
				t.Fatalf("verify: %v", err)
			}
			if tc.recovery {
				missing := identity
				missing.Recovery = nil
				if err := VerifyHistoricalTaskModelResponseKey(sealer, record, missing); err == nil {
					t.Fatal("missing recovery identity accepted")
				}
				changed := identity
				value := *identity.Recovery
				value.TaskRevision++
				changed.Recovery = &value
				if err := VerifyHistoricalTaskModelResponseKey(sealer, record, changed); err == nil {
					t.Fatal("changed recovery revision accepted")
				}
			}
			if tc.budget {
				changed := identity
				value := *identity.Budget
				value.RequestDigest = make([]byte, 32)
				changed.Budget = &value
				if err := VerifyHistoricalTaskModelResponseKey(sealer, record, changed); err == nil {
					t.Fatal("changed budget digest accepted")
				}
				changed = identity
				value = *identity.Budget
				value.DSHCallID = "mdl_wrong_dsh_identity"
				changed.Budget = &value
				if err := VerifyHistoricalTaskModelResponseKey(sealer, record, changed); err == nil {
					t.Fatal("changed prepared frame accepted")
				}
				if tc.advance {
					missing := identity
					missing.Budget = nil
					if err := VerifyHistoricalTaskModelResponseKey(sealer, record, missing); err == nil {
						t.Fatal("missing adaptive identity accepted")
					}
				}
			}
		})
	}
}
