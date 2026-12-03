package app

import (
	"context"
	"encoding/hex"
	"fmt"
	"time"

	"morde/server/internal/domain"
)

const (
	TaskStepDetailRetention       = 90 * 24 * time.Hour
	TaskStepDetailCleanupBatch    = 100
	TaskStepDetailCleanupInterval = time.Hour
)

// TaskStepDetailRetentionPayload contains only the encrypted metadata that
// remains after the bounded user-visible detail body has expired.
type TaskStepDetailRetentionPayload struct {
	Ciphertext []byte
	SHA256     []byte
	SizeBytes  int32
}

type TaskStepDetailRetentionResult struct {
	Expired int32
	Skipped int32
}

type taskStepDetailRetentionStore interface {
	ExpireTaskStepDetails(context.Context, int32, func(TaskStepDetailRecord) (TaskStepDetailRetentionPayload, error)) (TaskStepDetailRetentionResult, error)
}

// CleanupExpiredTaskStepDetails leaves unreadable legacy records untouched.
// The store holds the task and step locks while calling the local-only rewrite.
func (s *TaskService) CleanupExpiredTaskStepDetails(ctx context.Context, limit int32) (TaskStepDetailRetentionResult, error) {
	if s == nil || ctx == nil || s.stepDetailSealer == nil || limit < 1 || limit > TaskStepDetailCleanupBatch {
		return TaskStepDetailRetentionResult{}, domain.InvalidArgument("limit", "task step detail cleanup is invalid")
	}
	store, ok := s.store.(taskStepDetailRetentionStore)
	if !ok {
		return TaskStepDetailRetentionResult{}, domain.NewError(domain.CodeUnsupported, "task step detail cleanup is unavailable")
	}
	return store.ExpireTaskStepDetails(ctx, limit, func(record TaskStepDetailRecord) (TaskStepDetailRetentionPayload, error) {
		if !validTaskStepDetailRecord(record, record.OwnerID, record.TaskID, record.StepID, record.TaskRevision) {
			return TaskStepDetailRetentionPayload{}, fmt.Errorf("task step detail identity is invalid")
		}
		document, err := openTaskStepDetail(s.stepDetailSealer, record)
		if err != nil {
			return TaskStepDetailRetentionPayload{}, err
		}
		if document.OriginalDetailSHA256 != "" {
			return TaskStepDetailRetentionPayload{}, fmt.Errorf("task step detail is already minimized")
		}
		metadata := TaskStepDetailDocument{ModelReference: document.ModelReference,
			OriginalDetailSHA256: hex.EncodeToString(record.SHA256)}
		if document.Execution != nil && document.Execution.DurationMS != nil {
			value := *document.Execution.DurationMS
			metadata.Execution = &TaskStepExecution{DurationMS: &value}
		}
		if taskStepExecutionRequiresWorkspace(record.ToolName, document.Execution) {
			metadata.ExecutionWorkspaceID = document.ExecutionWorkspaceID
			if metadata.ExecutionWorkspaceID == "" || metadata.ExecutionWorkspaceID != record.TaskWorkspaceID {
				return TaskStepDetailRetentionPayload{}, fmt.Errorf("task step workspace identity is unavailable")
			}
		}
		for _, source := range document.SourceLocations {
			if source.ID != "" && source.ID != taskStepSourceLocationID(record.OwnerID, record.TaskID, record.StepID,
				record.TaskRevision, record.ToolCallKey, source) {
				return TaskStepDetailRetentionPayload{}, fmt.Errorf("task step source identity is invalid")
			}
			if source.Kind == taskStepSourceLocationKindPublicWebPage {
				continue
			}
			if source.WorkspaceID == "" || source.WorkspaceID != record.TaskWorkspaceID ||
				(metadata.ExecutionWorkspaceID != "" && metadata.ExecutionWorkspaceID != source.WorkspaceID) {
				return TaskStepDetailRetentionPayload{}, fmt.Errorf("task step workspace identity is invalid")
			}
			metadata.ExecutionWorkspaceID = source.WorkspaceID
		}
		ciphertext, digest, size, err := sealTaskStepDetail(s.stepDetailSealer, record.OwnerID, record.TaskID, record.StepID,
			record.TaskRevision, metadata)
		if err != nil {
			return TaskStepDetailRetentionPayload{}, err
		}
		return TaskStepDetailRetentionPayload{Ciphertext: ciphertext, SHA256: digest, SizeBytes: size}, nil
	})
}
