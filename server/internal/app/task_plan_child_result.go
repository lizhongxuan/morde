package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

// TaskPlanChildResultReceipt identifies bytes that the Worker has already
// read from the child's authorized, encrypted checkpoint. It is not a claim
// that the child's conclusion or the Task's acceptance criteria are correct.
type TaskPlanChildResultReceipt struct {
	Fence             AgentInstanceFence
	ChildSessionID    string
	ParentSessionID   string
	TaskRevision      int64
	CheckpointThrough int64
	CheckpointDigest  []byte
	ResultBytes       int64
	ResultSHA256      []byte
}

type TaskPlanChildResultReceiptStore interface {
	NeedsTaskPlanChildResult(context.Context, AgentInstanceFence, string, int64) (bool, error)
	RecordTaskPlanChildResult(context.Context, TaskPlanChildResultReceipt) (bool, error)
}

func (s *AgentChildSessionService) NeedsVerifiedTaskPlanChildResult(ctx context.Context, fence AgentInstanceFence,
	child AgentChildSession) (bool, error) {
	if s == nil || ctx == nil || fence.Validate() != nil || child.TaskID != fence.TaskID ||
		child.ParentSessionID != fence.AgentSessionID || child.SessionID == "" || child.TaskRevision < 0 {
		return false, domain.InvalidArgument("task_plan_child_result", "child result identity is invalid")
	}
	store, ok := s.store.(TaskPlanChildResultReceiptStore)
	if !ok {
		return false, nil
	}
	return store.NeedsTaskPlanChildResult(ctx, fence, child.SessionID, child.TaskRevision)
}

// RecordVerifiedTaskPlanChildResult must be called by the trusted Worker only
// after it has decoded and authenticated the child's pinned checkpoint.
// No result body is copied into the plan ledger or exposed to another actor.
func (s *AgentChildSessionService) RecordVerifiedTaskPlanChildResult(ctx context.Context, fence AgentInstanceFence,
	child AgentChildSession, output string) (bool, error) {
	if s == nil || ctx == nil || fence.Validate() != nil || child.TaskID != fence.TaskID ||
		child.ParentSessionID != fence.AgentSessionID || child.SessionID == "" || child.SessionID == child.ParentSessionID ||
		child.TaskRevision < 0 || child.Step.Status != task.StepSucceeded || child.CancelRequested ||
		child.CheckpointThrough < 0 || len(child.CheckpointDigest) != sha256.Size || child.ResultBytes < 1 ||
		child.ResultBytes > 1<<20 || len(child.ResultSHA256) != sha256.Size || !utf8.ValidString(output) ||
		int64(len(output)) != child.ResultBytes {
		return false, domain.InvalidArgument("task_plan_child_result", "child result identity is invalid")
	}
	digest := sha256.Sum256([]byte(output))
	if !bytes.Equal(digest[:], child.ResultSHA256) {
		return false, domain.NewError(domain.CodeConflict, "child result does not match its checkpoint")
	}
	store, ok := s.store.(TaskPlanChildResultReceiptStore)
	if !ok {
		return false, nil
	}
	return store.RecordTaskPlanChildResult(ctx, TaskPlanChildResultReceipt{Fence: fence, ChildSessionID: child.SessionID,
		ParentSessionID: child.ParentSessionID, TaskRevision: child.TaskRevision, CheckpointThrough: child.CheckpointThrough,
		CheckpointDigest: append([]byte(nil), child.CheckpointDigest...), ResultBytes: child.ResultBytes,
		ResultSHA256: append([]byte(nil), child.ResultSHA256...)})
}
