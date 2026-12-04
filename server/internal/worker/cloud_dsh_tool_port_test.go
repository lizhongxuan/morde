package worker

import (
	"context"
	"errors"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
	storepostgres "morde/server/internal/store/postgres"
)

var _ CloudDSHTools = (*app.CloudDSHToolBroker)(nil)

type incompleteToolBroker struct{}

func (incompleteToolBroker) Definitions(context.Context, task.Task) ([]app.AgentToolDefinition, error) {
	return nil, nil
}

func (incompleteToolBroker) Execute(context.Context, task.Task, app.ModelToolCall) (app.AgentToolResult, error) {
	return app.AgentToolResult{}, nil
}

type admissionOnlyToolBroker struct{ incompleteToolBroker }

func (admissionOnlyToolBroker) AdmitToolCall(ctx context.Context, _ task.Task, _ app.ModelToolCall, _ bool) (app.AgentToolCallAdmission, error) {
	return admitSyntheticToolCall(ctx)
}

func TestCloudDSHToolsRejectsIncompleteBrokers(t *testing.T) {
	if _, ok := any(incompleteToolBroker{}).(CloudDSHTools); ok {
		t.Fatal("broker without admission or reconciliation implements CloudDSHTools")
	}
	if _, ok := any(admissionOnlyToolBroker{}).(CloudDSHTools); ok {
		t.Fatal("broker without reconciliation implements CloudDSHTools")
	}
}

func TestCloudDSHExecutorRejectsTypedNilToolBroker(t *testing.T) {
	executor, _, _, _, _, _ := cloudDSHFixture(t)
	options := executor.options
	var missing *cloudDSHTestTools
	options.Tools = missing
	if _, err := NewCloudDSHExecutor(options); err == nil {
		t.Fatal("executor accepted a nil configured tool broker")
	}
	options.Tools = nil
	if _, err := NewCloudDSHExecutor(options); err != nil {
		t.Fatalf("executor rejected a tool-free configuration: %v", err)
	}
}

// These test-only brokers simulate already-admitted calls. Tests of admission
// races use the real PostgreSQL store and must not use this helper.
func admitSyntheticToolCall(ctx context.Context) (app.AgentToolCallAdmission, error) {
	if err := ctx.Err(); err != nil {
		return app.AgentToolCallAdmission{}, err
	}
	return app.AgentToolCallAdmission{Status: app.AgentToolCallAdmitted}, nil
}

func unavailableSyntheticReconcile() (app.AgentToolResult, error) {
	return app.AgentToolResult{}, errors.New("synthetic broker has no recovery receipt")
}

func (*cloudDSHRecoveryPauseTaskStore) AdmitAgentToolCall(ctx context.Context, _ app.ModelToolCall, _ bool) (app.AgentToolCallAdmission, error) {
	return admitSyntheticToolCall(ctx)
}

func (*browserHandoffBrokerStub) AdmitToolCall(ctx context.Context, _ task.Task, _ app.ModelToolCall, _ bool) (app.AgentToolCallAdmission, error) {
	return admitSyntheticToolCall(ctx)
}

func (*browserChainBrokerStub) AdmitToolCall(ctx context.Context, _ task.Task, _ app.ModelToolCall, _ bool) (app.AgentToolCallAdmission, error) {
	return admitSyntheticToolCall(ctx)
}

func (*browserConcurrentBrokerStub) AdmitToolCall(ctx context.Context, _ task.Task, _ app.ModelToolCall, _ bool) (app.AgentToolCallAdmission, error) {
	return admitSyntheticToolCall(ctx)
}

func (*cancelRestartTools) AdmitToolCall(ctx context.Context, _ task.Task, _ app.ModelToolCall, _ bool) (app.AgentToolCallAdmission, error) {
	return admitSyntheticToolCall(ctx)
}

func (*f07SyntheticTool) AdmitToolCall(ctx context.Context, _ task.Task, _ app.ModelToolCall, _ bool) (app.AgentToolCallAdmission, error) {
	return admitSyntheticToolCall(ctx)
}

func (*nestedE2ETools) AdmitToolCall(ctx context.Context, _ task.Task, _ app.ModelToolCall, _ bool) (app.AgentToolCallAdmission, error) {
	return admitSyntheticToolCall(ctx)
}

func (*desktopChainBrokerStub) AdmitToolCall(ctx context.Context, _ task.Task, _ app.ModelToolCall, _ bool) (app.AgentToolCallAdmission, error) {
	return admitSyntheticToolCall(ctx)
}

func (*mcpImageWorkerBrokerStub) AdmitToolCall(ctx context.Context, _ task.Task, _ app.ModelToolCall, _ bool) (app.AgentToolCallAdmission, error) {
	return admitSyntheticToolCall(ctx)
}

func (*boundedSearchReadWorkerBrokerStub) AdmitToolCall(ctx context.Context, _ task.Task, _ app.ModelToolCall, _ bool) (app.AgentToolCallAdmission, error) {
	return admitSyntheticToolCall(ctx)
}

func (*searchReadWorkerBrokerStub) AdmitToolCall(ctx context.Context, _ task.Task, _ app.ModelToolCall, _ bool) (app.AgentToolCallAdmission, error) {
	return admitSyntheticToolCall(ctx)
}

func (*taskAttachmentImageWorkerTools) AdmitToolCall(ctx context.Context, _ task.Task, _ app.ModelToolCall, _ bool) (app.AgentToolCallAdmission, error) {
	return admitSyntheticToolCall(ctx)
}

func (*browserChainBrokerStub) Reconcile(context.Context, task.Task, app.ModelToolCall, *string) (app.AgentToolResult, error) {
	return unavailableSyntheticReconcile()
}

func (*browserConcurrentBrokerStub) Reconcile(context.Context, task.Task, app.ModelToolCall, *string) (app.AgentToolResult, error) {
	return unavailableSyntheticReconcile()
}

func (*cancelRestartTools) Reconcile(context.Context, task.Task, app.ModelToolCall, *string) (app.AgentToolResult, error) {
	return unavailableSyntheticReconcile()
}

func (*f07SyntheticTool) Reconcile(context.Context, task.Task, app.ModelToolCall, *string) (app.AgentToolResult, error) {
	return unavailableSyntheticReconcile()
}

func (*nestedE2ETools) Reconcile(context.Context, task.Task, app.ModelToolCall, *string) (app.AgentToolResult, error) {
	return unavailableSyntheticReconcile()
}

func (*desktopChainBrokerStub) Reconcile(context.Context, task.Task, app.ModelToolCall, *string) (app.AgentToolResult, error) {
	return unavailableSyntheticReconcile()
}

func (*mcpImageWorkerBrokerStub) Reconcile(context.Context, task.Task, app.ModelToolCall, *string) (app.AgentToolResult, error) {
	return unavailableSyntheticReconcile()
}

func (*boundedSearchReadWorkerBrokerStub) Reconcile(context.Context, task.Task, app.ModelToolCall, *string) (app.AgentToolResult, error) {
	return unavailableSyntheticReconcile()
}

func (*searchReadWorkerBrokerStub) Reconcile(context.Context, task.Task, app.ModelToolCall, *string) (app.AgentToolResult, error) {
	return unavailableSyntheticReconcile()
}

func (*taskAttachmentImageWorkerTools) Reconcile(context.Context, task.Task, app.ModelToolCall, *string) (app.AgentToolResult, error) {
	return unavailableSyntheticReconcile()
}

func (t *nestedRecoveryTools) AdmitToolCall(ctx context.Context, claimed task.Task, call app.ModelToolCall, recovering bool) (app.AgentToolCallAdmission, error) {
	if recovering && call.Name == "nested_effect_write" {
		// This fake tool records its effect in its own test table.
		var committed bool
		err := t.pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM nested_test_effects WHERE task_id=$1 AND call_id=$2)", claimed.ID, call.CallID).Scan(&committed)
		if err != nil {
			return app.AgentToolCallAdmission{}, err
		}
		if committed {
			return admitSyntheticToolCall(ctx)
		}
	}
	return storepostgres.New(t.pool).AdmitAgentToolCall(ctx, call, recovering)
}

func (t *f01InterruptAfterMCPDispatch) AdmitToolCall(ctx context.Context, value task.Task, call app.ModelToolCall, recovering bool) (app.AgentToolCallAdmission, error) {
	return t.inner.AdmitToolCall(ctx, value, call, recovering)
}

func (t *scheduleChainTools) AdmitToolCall(ctx context.Context, value task.Task, call app.ModelToolCall, recovering bool) (app.AgentToolCallAdmission, error) {
	return t.broker.AdmitToolCall(ctx, value, call, recovering)
}

func (t *scheduleChainTools) Reconcile(ctx context.Context, value task.Task, call app.ModelToolCall, expected *string) (app.AgentToolResult, error) {
	return t.broker.Reconcile(ctx, value, call, expected)
}
