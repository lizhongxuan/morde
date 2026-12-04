package app

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"morde/server/internal/domain/task"
)

func TestFreshStartupDiagnosticPersistsAnExplainedFailure(t *testing.T) {
	for _, reason := range []string{
		"fresh_web_model_tools_unsupported", "fresh_web_tools_disabled", "fresh_web_tools_unavailable",
		"fresh_web_capability_unavailable", "fresh_runtime_start_failed", "fresh_runtime_start_invalid", "fresh_runtime_protocol_mismatch",
	} {
		t.Run(reason, func(t *testing.T) {
			fixture := newRuntimeToolExecutorFixture(t, nil)
			store := &cloudDSHBrokerTaskStore{runtimeToolTaskStore: fixture.store}
			fixture.executor.store = store
			store.details.Task.CheckpointThroughSequence = -1
			store.details.Task.Authorization.Version = 1
			broker, err := NewCloudDSHToolBroker(store, fixture.executor, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := broker.PauseRecoveryDiagnostic(context.Background(), store.details.Task,
				AgentRecoveryDiagnostic{Stage: "cloud_dsh_startup", ReasonCode: reason, FailureStage: "task_protocol_start_invalid"}); err != nil {
				t.Fatal(err)
			}
			if store.details.Task.Status != task.StatusFailed || len(store.details.Steps) != 1 ||
				store.details.Steps[0].Status != task.StepFailed || len(store.committedTaskProgress) != 1 ||
				store.committedTaskProgress[0].Event.Type != "task.result" {
				t.Fatalf("startup failure was not durably failed: task=%+v steps=%+v", store.details.Task, store.details.Steps)
			}
			var payload struct {
				Detail struct {
					Phase        string `json:"phase"`
					Stage        string `json:"recovery_stage"`
					Reason       string `json:"recovery_reason"`
					StartupStage string `json:"startup_stage"`
				} `json:"detail"`
			}
			if err := json.Unmarshal(store.committedTaskProgress[0].Event.Payload, &payload); err != nil ||
				payload.Detail.Phase != "startup" || payload.Detail.Stage != "cloud_dsh_startup" || payload.Detail.Reason != reason ||
				payload.Detail.StartupStage != "task_protocol_start_invalid" {
				t.Fatalf("startup failure lacks its bounded diagnostic: payload=%+v err=%v", payload, err)
			}
			explanation := TaskTerminalDeliveryFailureExplanation(reason)
			if explanation == "" || strings.Contains(explanation, reason) || strings.Contains(explanation, "无法确认具体原因") {
				t.Fatalf("startup failure lacks a user explanation: %q", explanation)
			}
		})
	}
}

func TestFreshStartupDiagnosticNeverEndsARecoveredTaskAsDefinitelyNotDispatched(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*task.Task)
	}{
		{name: "prior agent generation", mutate: func(value *task.Task) {
			value.AgentGeneration, value.AgentInstanceID, value.AgentSessionID = 2, "agent_old", "session_old"
		}},
		{name: "saved checkpoint", mutate: func(value *task.Task) { value.CheckpointThroughSequence = 0 }},
		{name: "changed revision", mutate: func(value *task.Task) { next := int64(1); value.DesiredRevision = &next }},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRuntimeToolExecutorFixture(t, nil)
			store := &cloudDSHBrokerTaskStore{runtimeToolTaskStore: fixture.store}
			fixture.executor.store = store
			store.details.Task.CheckpointThroughSequence = -1
			store.details.Task.Authorization.Version = 1
			test.mutate(&store.details.Task)
			broker, err := NewCloudDSHToolBroker(store, fixture.executor, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := broker.PauseRecoveryDiagnostic(context.Background(), store.details.Task,
				AgentRecoveryDiagnostic{Stage: "cloud_dsh_startup", ReasonCode: "fresh_runtime_start_invalid"}); err != nil {
				t.Fatal(err)
			}
			if store.details.Task.Status != task.StatusWaitingUser || strings.Contains(string(store.committedTaskProgress[0].Event.Payload), "fresh_runtime_start_invalid") {
				t.Fatalf("recovered task was treated as a fresh no-dispatch failure: %+v", store.details.Task)
			}
		})
	}
}

func TestFreshStartupDiagnosticRejectsUnknownReason(t *testing.T) {
	fixture := newRuntimeToolExecutorFixture(t, nil)
	store := &cloudDSHBrokerTaskStore{runtimeToolTaskStore: fixture.store}
	fixture.executor.store = store
	broker, err := NewCloudDSHToolBroker(store, fixture.executor, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.PauseRecoveryDiagnostic(context.Background(), store.details.Task,
		AgentRecoveryDiagnostic{Stage: "cloud_dsh_startup", ReasonCode: "private unknown reason"}); err != nil {
		t.Fatal(err)
	}
	if store.details.Task.Status != task.StatusWaitingUser || strings.Contains(string(store.committedTaskProgress[0].Event.Payload), "private unknown reason") {
		t.Fatalf("unrecognized startup cause was treated as a verified failure: %+v", store.details.Task)
	}
}

func TestRecoveryStartRejectionKeepsPriorOutcomeUnknownAndExplainsTheStage(t *testing.T) {
	fixture := newRuntimeToolExecutorFixture(t, nil)
	store := &cloudDSHBrokerTaskStore{runtimeToolTaskStore: fixture.store}
	fixture.executor.store = store
	broker, err := NewCloudDSHToolBroker(store, fixture.executor, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.PauseRecoveryDiagnostic(context.Background(), store.details.Task,
		AgentRecoveryDiagnostic{Stage: AgentRecoveryStageCloudDSHRun, ReasonCode: AgentRecoveryReasonRuntimeStartInvalid}); err != nil {
		t.Fatal(err)
	}
	if store.details.Task.Status != task.StatusWaitingUser || store.details.Steps[0].Status != task.StepUnknown {
		t.Fatalf("recovery rejection lost its unknown status: %+v", store.details.Task)
	}
	diagnosis := TaskTerminalDeliveryRecoveryDiagnosisFromEvent(store.committedTaskProgress[0].Event.Payload, TaskTerminalDeliveryReadOnlyToolExecution{})
	if !strings.Contains(diagnosis, "先前操作是否完成仍需核对") || strings.Contains(diagnosis, "未发送模型或工具") ||
		!validTerminalDeliveryRecoveryDiagnosis(diagnosis) {
		t.Fatalf("recovery rejection was not explained conservatively: %q", diagnosis)
	}
}
