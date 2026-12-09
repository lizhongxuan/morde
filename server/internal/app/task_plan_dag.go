package app

import (
	"context"

	"morde/server/internal/domain/task"
)

// TaskPlanNodeSettlement is an internal request produced from a fenced DSH
// call. ReceiptDigest is computed by the Broker from that call's validated
// arguments. ArtifactIDs are in the same order as the step's declared outputs.
type TaskPlanNodeSettlement struct {
	Task             task.Task
	PlanRevision     int64
	PlanStepID       string
	ReceiptID        string
	ReceiptDigest    []byte
	ArtifactIDs      []string
	OutputReferences []TaskPlanOutputReference
}

type TaskPlanOutputReference struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

type TaskPlanNodeSettlementResult struct {
	AttemptID  string   `json:"attempt_id"`
	State      string   `json:"state"`
	ReadySteps []string `json:"ready_steps"`
	Replayed   bool     `json:"replayed"`
}

// TaskPlanNodeSettlementStore checks current Task/Agent fences, bound source
// receipts, required verification and current artifact evidence in one
// transaction. An evidence rejection is itself persisted and returned as
// State "rejected"; authorization or fence failures remain errors. A
// successful receipt is not a final Task review.
type TaskPlanNodeSettlementStore interface {
	SettleTaskPlanNode(context.Context, TaskPlanNodeSettlement) (TaskPlanNodeSettlementResult, error)
}

// TaskPlanDAGContractReader distinguishes new Tasks that selected the strict
// DAG contract from historical Tasks that continue their original behavior.
type TaskPlanDAGContractReader interface {
	ReadTaskPlanDAGContract(context.Context, task.Task) (int16, error)
}
