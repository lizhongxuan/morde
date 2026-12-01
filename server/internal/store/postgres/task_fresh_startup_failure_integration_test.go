package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/worker"
)

func TestPostgresFreshStartupFailureRequiresStopAndNoDispatch(t *testing.T) {
	for _, scenario := range []string{"before_agent", "stopped_agent", "model_dispatched"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAgentLifecycleFixture(t)
			ctx := context.Background()
			if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET model_id='p1234567' WHERE id=$1`, f.request.Fence.TaskID); err != nil {
				t.Fatal(err)
			}
			broker, err := app.NewCloudDSHToolBroker(f.store, &app.RuntimeToolExecutor{}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if scenario != "before_agent" {
				lease, replayed, err := f.service.Start(ctx, f.request)
				if err != nil || replayed {
					t.Fatalf("start agent: replayed=%t err=%v", replayed, err)
				}
				current, err := f.store.GetTask(ctx, f.request.Fence.TaskID, f.request.Fence.OwnerID)
				if err != nil {
					t.Fatal(err)
				}
				if err := broker.PauseRecoveryDiagnostic(ctx, current.Task, app.AgentRecoveryDiagnostic{
					Stage: app.AgentRecoveryStageCloudDSHStartup, ReasonCode: app.AgentRecoveryReasonFreshRuntimeStartInvalid,
				}); domain.CodeOf(err) != domain.CodeConflict {
					t.Fatalf("active agent was treated as stopped: %v", err)
				}
				receipt := signAgentLifecycleReceipt(t, f.key, lease.Fence, f.request.SupervisorNonce)
				if _, err := f.service.ConfirmStopped(ctx, receipt); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "model_dispatched" {
				if _, err := f.store.pool.Exec(ctx, `INSERT INTO model_call_ledger
(owner_id,source,call_id,request_digest,model_id,provider_model,task_id,reserved_tokens,state)
VALUES ($1,'task','startup-test-model',decode(repeat('01',32),'hex'),'p1234567','test',$2,10,'dispatched')`,
					f.request.Fence.InitiatorID, f.request.Fence.TaskID); err != nil {
					t.Fatal(err)
				}
			}
			current, err := f.store.GetTask(ctx, f.request.Fence.TaskID, f.request.Fence.OwnerID)
			if err != nil {
				t.Fatal(err)
			}
			err = broker.PauseRecoveryDiagnostic(ctx, current.Task, app.AgentRecoveryDiagnostic{
				Stage: app.AgentRecoveryStageCloudDSHStartup, ReasonCode: app.AgentRecoveryReasonFreshRuntimeStartInvalid,
				FailureStage: "task_protocol_start_invalid",
			})
			if scenario == "model_dispatched" {
				if domain.CodeOf(err) != domain.CodeConflict {
					t.Fatalf("model dispatch was treated as definitely absent: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			details, err := f.store.GetTask(ctx, current.Task.ID, current.Task.OwnerID)
			if err != nil || details.Task.Status != task.StatusFailed || len(details.Steps) != 1 || details.Steps[0].Status != task.StepFailed {
				t.Fatalf("startup failure not persisted: task=%+v steps=%+v err=%v", details.Task, details.Steps, err)
			}
			claims, err := f.store.ClaimTaskTerminalDeliverySources(ctx, "startup-delivery-test", 30*time.Second, 1)
			if err != nil || len(claims) != 1 {
				t.Fatalf("terminal delivery claim: count=%d err=%v", len(claims), err)
			}
			facts, found, err := f.store.ReadTaskTerminalDeliverySourceFacts(ctx, claims[0])
			if err != nil || !found || facts.FailureCode != app.AgentRecoveryReasonFreshRuntimeStartInvalid {
				t.Fatalf("terminal source lost safe failure reason: found=%t facts=%+v err=%v", found, facts, err)
			}
			var payload map[string]any
			if err := f.store.pool.QueryRow(ctx, `SELECT payload FROM task_events WHERE task_id=$1 AND sequence=$2`,
				current.Task.ID, claims[0].SourceEventSequence).Scan(&payload); err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(payload)
			if err != nil || !json.Valid(encoded) || !containsJSONValue(payload, "startup_stage", "task_protocol_start_invalid") {
				t.Fatalf("internal startup stage was not stored: payload=%s err=%v", encoded, err)
			}
		})
	}
}

func containsJSONValue(payload map[string]any, key, expected string) bool {
	detail, ok := payload["detail"].(map[string]any)
	return ok && detail[key] == expected
}

func TestPostgresFreshProtocolMismatchReachesOriginalConversationWithoutModel(t *testing.T) {
	assertFreshStartupDeliveryWithoutModel(t, app.AgentRecoveryReasonFreshRuntimeProtocolMismatch, "runtime_protocol_mismatch", "版本不匹配")
}

func TestPostgresFreshSelectedMCPToolCapacityReachesOriginalConversationWithoutModel(t *testing.T) {
	assertFreshStartupDeliveryWithoutModel(t, app.AgentRecoveryReasonFreshSelectedMCPToolCapacity, "pre_model_tool_setup", "所选连接器")
}

// Fresh startup failures reach the original conversation once even if the model gateway is unavailable.
func assertFreshStartupDeliveryWithoutModel(t *testing.T, reason, stage, expectedText string) {
	t.Helper()
	f := newAgentLifecycleFixture(t)
	ctx := context.Background()
	if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET model_id='p1234567' WHERE id=$1`, f.request.Fence.TaskID); err != nil {
		t.Fatal(err)
	}
	current, err := f.store.GetTask(ctx, f.request.Fence.TaskID, f.request.Fence.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	broker, err := app.NewCloudDSHToolBroker(f.store, &app.RuntimeToolExecutor{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.PauseRecoveryDiagnostic(ctx, current.Task, app.AgentRecoveryDiagnostic{
		Stage: app.AgentRecoveryStageCloudDSHStartup, ReasonCode: reason, FailureStage: stage,
	}); err != nil {
		t.Fatal(err)
	}
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x4d}, 32))
	if err != nil {
		t.Fatal(err)
	}
	model := &startupUnavailableModel{}
	delivery, err := worker.NewTaskTerminalDeliveryWorker(worker.TaskTerminalDeliveryWorkerOptions{
		Store: f.store, Models: model, ReplySealer: sealer, WorkerID: "fresh-startup-test",
		LeaseDuration: 30 * time.Second, PollInterval: time.Second, Logger: zap.NewNop(),
	})
	if err != nil {
		t.Fatal(err)
	}
	worked, err := delivery.RunOnce(ctx)
	if err != nil || !worked || model.calls != 0 {
		t.Fatalf("delivery worked=%t model_calls=%d err=%v", worked, model.calls, err)
	}
	var conversationID, expectedConversationID, content string
	var replies int
	if err := f.store.pool.QueryRow(ctx, `SELECT m.conversation_id,t.conversation_id,m.content
FROM conversation_messages m JOIN tasks t ON t.id=m.task_id
WHERE m.task_id=$1 AND m.role='assistant' AND m.delivery_status='applied'`, current.Task.ID).
		Scan(&conversationID, &expectedConversationID, &content); err != nil {
		t.Fatal(err)
	}
	if conversationID != expectedConversationID || !strings.Contains(content, expectedText) ||
		strings.Contains(content, reason) || strings.Contains(content, stage) {
		t.Fatalf("incorrect user-visible delivery: same_conversation=%t content=%q", conversationID == expectedConversationID, content)
	}
	worked, err = delivery.RunOnce(ctx)
	if err != nil || worked || model.calls != 0 {
		t.Fatalf("replay worked=%t model_calls=%d err=%v", worked, model.calls, err)
	}
	if err := f.store.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_messages
WHERE task_id=$1 AND conversation_id=$2 AND role='assistant' AND delivery_status='applied'`,
		current.Task.ID, expectedConversationID).Scan(&replies); err != nil || replies != 1 {
		t.Fatalf("original conversation replies=%d err=%v", replies, err)
	}
}

func TestPostgresStoppedRecoveryProtocolMismatchRequiresReceiptAndKeepsEarlierOutcomeUnknown(t *testing.T) {
	for _, scenario := range []string{"active", "tampered_receipt", "stopped_after_reclaim"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAgentLifecycleFixture(t)
			ctx := context.Background()
			if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET model_id='p1234567' WHERE id=$1`, f.request.Fence.TaskID); err != nil {
				t.Fatal(err)
			}
			lease, replayed, err := f.service.Start(ctx, f.request)
			if err != nil || replayed {
				t.Fatalf("start previous Agent: replayed=%t err=%v", replayed, err)
			}
			if scenario != "active" {
				receipt := signAgentLifecycleReceipt(t, f.key, lease.Fence, f.request.SupervisorNonce)
				if _, err := f.service.ConfirmStopped(ctx, receipt); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "tampered_receipt" {
				if _, err := f.store.pool.Exec(ctx, `UPDATE task_agent_instances SET stop_receipt_digest=decode(repeat('02',32),'hex')
WHERE task_id=$1 AND agent_generation=$2`, lease.Fence.TaskID, lease.Fence.AgentGeneration); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "stopped_after_reclaim" {
				if _, err := f.store.pool.Exec(ctx, `INSERT INTO model_call_ledger
(owner_id,source,call_id,request_digest,model_id,provider_model,task_id,reserved_tokens,state)
VALUES ($1,'task','previous-model',decode(repeat('01',32),'hex'),'p1234567','test',$2,10,'dispatched')`,
					f.request.Fence.InitiatorID, lease.Fence.TaskID); err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.pool.Exec(ctx, `UPDATE tasks SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, lease.Fence.TaskID); err != nil {
					t.Fatal(err)
				}
				reclaimed, found, err := f.store.ClaimNextTask(ctx, "recovery-protocol-test", 25*time.Second)
				if err != nil || !found || reclaimed.ID != lease.Fence.TaskID || reclaimed.Lease.Version == lease.Fence.LeaseVersion {
					t.Fatalf("reclaim previous Task: found=%t task=%q err=%v", found, reclaimed.ID, err)
				}
			}
			current, err := f.store.GetTask(ctx, lease.Fence.TaskID, lease.Fence.OwnerID)
			if err != nil {
				t.Fatal(err)
			}
			broker, err := app.NewCloudDSHToolBroker(f.store, &app.RuntimeToolExecutor{}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			err = broker.PauseStoppedRecoveryDiagnostic(ctx, current.Task, app.AgentRecoveryDiagnostic{
				Stage: app.AgentRecoveryStageCloudDSHRun, ReasonCode: app.AgentRecoveryReasonRuntimeProtocolMismatch,
			})
			if scenario != "stopped_after_reclaim" {
				if domain.CodeOf(err) != domain.CodeConflict {
					t.Fatalf("unconfirmed stop permitted a recovery report: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			sealer, err := app.NewSealer(bytes.Repeat([]byte{0x4e}, 32))
			if err != nil {
				t.Fatal(err)
			}
			model := &startupUnavailableModel{}
			delivery, err := worker.NewTaskTerminalDeliveryWorker(worker.TaskTerminalDeliveryWorkerOptions{
				Store: f.store, Models: model, ReplySealer: sealer, WorkerID: "stopped-recovery-test",
				LeaseDuration: 30 * time.Second, PollInterval: time.Second, Logger: zap.NewNop(),
			})
			if err != nil {
				t.Fatal(err)
			}
			worked, err := delivery.RunOnce(ctx)
			if err != nil || !worked || model.calls != 0 {
				t.Fatalf("waiting delivery worked=%t model_calls=%d err=%v", worked, model.calls, err)
			}
			var content, status, ledgerState string
			err = f.store.pool.QueryRow(ctx, `SELECT m.content,t.status,l.state FROM conversation_messages m
JOIN tasks t ON t.id=m.task_id JOIN model_call_ledger l ON l.task_id=t.id AND l.call_id='previous-model'
WHERE t.id=$1 AND m.conversation_id=t.conversation_id AND m.role='assistant' AND m.delivery_status='applied'`,
				lease.Fence.TaskID).Scan(&content, &status, &ledgerState)
			if err != nil || status != "waiting_user" || ledgerState != "dispatched" ||
				!strings.Contains(content, "版本不匹配") || !strings.Contains(content, "先前操作是否完成仍需核对") {
				t.Fatalf("earlier outcome changed or report missing: status=%q ledger=%q content=%q err=%v", status, ledgerState, content, err)
			}
			worked, err = delivery.RunOnce(ctx)
			if err != nil || worked || model.calls != 0 {
				t.Fatalf("replayed waiting delivery: worked=%t model_calls=%d err=%v", worked, model.calls, err)
			}
		})
	}
}

type startupUnavailableModel struct{ calls int }

func (m *startupUnavailableModel) ResolveTaskTerminalDeliveryModel(context.Context, app.TaskTerminalDeliveryModelFence) (string, error) {
	m.calls++
	return "", errors.New("unexpected model call")
}
func (m *startupUnavailableModel) CompleteTaskTerminalDeliveryDSHModel(context.Context, app.TaskTerminalDeliveryModelFence, string, json.RawMessage) (app.ModelResponse, app.TaskTerminalDeliveryModelCallDisposition, error) {
	m.calls++
	return app.ModelResponse{}, "", errors.New("unexpected model call")
}
func (m *startupUnavailableModel) RecoverTaskTerminalDeliveryDSHModelResponse(context.Context, app.TaskTerminalDeliveryModelFence, json.RawMessage) (app.ModelResponse, bool, error) {
	m.calls++
	return app.ModelResponse{}, false, errors.New("unexpected model call")
}
