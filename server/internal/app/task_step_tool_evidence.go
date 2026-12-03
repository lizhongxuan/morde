package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

// TaskToolModelReference points to the original, sealed gateway response. It
// carries no model text, reasoning, or provider credentials.
type TaskToolModelReference struct {
	LedgerCallID   string `json:"ledger_call_id"`
	ResponseSHA256 string `json:"response_sha256"`
	TaskRevision   int64  `json:"task_revision"`
}

type TaskStepToolReceipt struct {
	Source       string `json:"source"`
	OperationID  string `json:"operation_id"`
	ResultSHA256 string `json:"result_sha256,omitempty"`
}

// TaskStepToolModelUsage attributes tokens to a model call. Multiple tools
// emitted by the same response reference the same usage, counted once.
type TaskStepToolModelUsage struct {
	TaskToolModelReference
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

type TaskStepToolEvidence struct {
	CallID               string                  `json:"call_id"`
	TaskRevision         int64                   `json:"task_revision"`
	Attempt              int64                   `json:"attempt"`
	Status               task.StepStatus         `json:"status"`
	RequestSHA256        string                  `json:"request_sha256"`
	Receipt              *TaskStepToolReceipt    `json:"receipt,omitempty"`
	ModelUsage           *TaskStepToolModelUsage `json:"model_usage"`
	OriginalDetailSHA256 string                  `json:"original_detail_sha256,omitempty"`
}

type taskStepToolModelUsageReader interface {
	GetTaskStepToolModelUsage(context.Context, string, string, string, TaskToolModelReference) (*TaskStepToolModelUsage, error)
}

func validTaskToolModelReference(value *TaskToolModelReference) bool {
	return value == nil || (value.TaskRevision >= 0 && len(value.LedgerCallID) >= 8 && ValidDSHModelToolCallID(value.LedgerCallID) &&
		!cloudDSHHistoryCredentialPattern.MatchString(value.LedgerCallID) && validSyncDigest(value.ResponseSHA256))
}

func attachTaskToolModelReference(response *ModelResponse, reservation ModelCallReservation, digest []byte) {
	if len(response.ToolCalls) == 0 || reservation.Task == nil || len(digest) != sha256.Size {
		return
	}
	ref := &TaskToolModelReference{LedgerCallID: reservation.CallID, ResponseSHA256: hex.EncodeToString(digest),
		TaskRevision: reservation.Task.TaskRevision}
	if validTaskToolModelReference(ref) {
		response.TaskModelEvidence = ref
	}
}

// A recovered call may outlive the Worker that associated it with a response.
// Read the prior reference only after the broker matched the exact stored step.
func (b *CloudDSHToolBroker) priorTaskStepModelReference(ctx context.Context, value task.Task, step task.Step) *TaskToolModelReference {
	reader, ok := b.store.(TaskStepDetailReader)
	if !ok || b.stepDetailSealer == nil || step.TaskRevision == nil {
		return nil
	}
	record, err := reader.GetTaskStepDetail(ctx, taskActorID(value), value.ID, step.ID)
	if err != nil || !validTaskStepDetailRecord(record, value.OwnerID, value.ID, step.ID, *step.TaskRevision) {
		return nil
	}
	document, err := openTaskStepDetail(b.stepDetailSealer, record)
	if err != nil {
		return nil
	}
	return document.ModelReference
}

func (s *TaskService) projectStepToolEvidence(ctx context.Context, principal identity.Principal, value task.Task,
	step task.Step, record TaskStepDetailRecord, ref *TaskToolModelReference) (*TaskStepToolEvidence, error) {
	if step.TaskRevision == nil || step.Attempt < 1 || len(step.RequestDigest) != sha256.Size ||
		(record.ToolStatus != "" && record.ToolStatus != step.Status) ||
		!ValidDSHModelToolCallID(step.ToolCallKey) || cloudDSHHistoryCredentialPattern.MatchString(step.ToolCallKey) {
		return nil, nil
	}
	evidence := &TaskStepToolEvidence{CallID: step.ToolCallKey, TaskRevision: *step.TaskRevision, Attempt: step.Attempt,
		Status: step.Status, RequestSHA256: hex.EncodeToString(step.RequestDigest), Receipt: record.ToolReceipt}
	reader, ok := s.store.(taskStepToolModelUsageReader)
	// A project reader can inspect the tool outcome. The Gateway ledger
	// belongs to the Task initiator, including when they used a personal model.
	if ok && ref != nil && ref.TaskRevision == *step.TaskRevision && value.InitiatorID == principal.UserID {
		usage, err := reader.GetTaskStepToolModelUsage(ctx, principal.UserID, value.ID, step.ID, *ref)
		if err != nil {
			return nil, err
		}
		if usage != nil && (usage.TaskToolModelReference != *ref || usage.InputTokens < 0 || usage.OutputTokens < 0) {
			return nil, domain.NewError(domain.CodeInvalidState, "task tool model usage identity is invalid")
		}
		evidence.ModelUsage = usage
	}
	return evidence, nil
}
