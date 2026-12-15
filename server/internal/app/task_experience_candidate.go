package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
	"morde/server/internal/domain/project"
	"morde/server/internal/domain/task"
)

const taskExperienceMaxAge = 30 * 24 * time.Hour
const taskExperienceMaxMethodBytes = 1200

var taskExperienceOneTimeExceptionPhrases = []string{
	"仅此一次", "只此一次", "只允许这一次", "只允许本次", "仅适用于本次任务", "仅适用于当前任务",
	"仅限本次使用", "本次例外", "这次例外", "这次破例", "此次破例", "临时例外", "一次性例外", "本次特殊处理",
	"only this time", "just this once", "one-time exception", "one time exception", "one-off exception",
	"temporary exception", "exception for this task", "for this task only", "for this run only", "not a general rule",
}

type TaskExperienceSkillCandidateService struct {
	tasks    taskExperienceCandidateTaskReader
	shadow   taskExperienceCandidateShadow
	personal *PersonalMutationService
}

type taskExperienceCandidateTaskReader interface {
	Get(context.Context, identity.Principal, string) (TaskDetails, error)
}

type taskExperienceCandidateShadow interface {
	CaptureVerified(context.Context, identity.Principal, TaskExperienceScope, string, string) (TaskExperienceRecord, string, bool, error)
}

func NewTaskExperienceSkillCandidateService(tasks taskExperienceCandidateTaskReader, shadow taskExperienceCandidateShadow,
	personalData *PersonalMutationService) (*TaskExperienceSkillCandidateService, error) {
	if tasks == nil || shadow == nil || personalData == nil {
		return nil, domain.NewError(domain.CodeInvalidArgument, "task experience candidate dependencies are required")
	}
	return &TaskExperienceSkillCandidateService{tasks: tasks, shadow: shadow, personal: personalData}, nil
}

// CreateCandidate is called only by the user's explicit action on a completed
// Task. The client selects a verified claim; all identity and text are derived
// again from the authorized, currently published Task result.
func (s *TaskExperienceSkillCandidateService) CreateCandidate(ctx context.Context, principal identity.Principal,
	taskID, claimID, mutationID string) (personal.Object, error) {
	if s == nil || ctx == nil || ctx.Err() != nil || !domain.ValidTaskID(taskID) {
		return personal.Object{}, domain.NewError(domain.CodeNotFound, "task not found")
	}
	details, err := s.tasks.Get(ctx, principal, taskID)
	if err != nil {
		return personal.Object{}, err
	}
	value := details.Task
	if details.ReadRestricted || value.InternalTool || value.ProjectID != "" || value.OwnerID != principal.UserID ||
		value.InitiatorID != principal.UserID || !domain.ValidConversationID(value.ConversationID) {
		return personal.Object{}, domain.NewError(domain.CodeForbidden, "only a personal Task result can create a Skill candidate")
	}
	scope := TaskExperienceScope{AccountID: principal.UserID, ConversationID: value.ConversationID}
	entry, method, ok, err := s.shadow.CaptureVerified(ctx, principal, scope, taskID, claimID)
	if err != nil {
		return personal.Object{}, err
	}
	if !ok {
		return personal.Object{}, domain.NewError(domain.CodeConflict, "Task result is not a current published validation source")
	}
	source := personal.SkillCandidateSource{
		Kind: personal.SkillCandidateSourceTaskValidationResult, TaskID: entry.Evidence.TaskID,
		ConversationID: entry.Scope.ConversationID, TaskRevision: entry.Evidence.TaskRevision,
		ResultSequence: entry.Evidence.ResultSequence, ResultSHA256: entry.Evidence.ResultSHA256,
		MessageID: entry.Evidence.MessageID, ClaimID: entry.Evidence.ClaimID, ShadowVersion: entry.Version,
	}
	if !personal.ValidSkillCandidateSource(source) {
		return personal.Object{}, domain.NewError(domain.CodeInternal, "verified Task source identity is invalid")
	}
	objectID := taskExperienceSkillCandidateID(principal.UserID, source)
	body := personal.SkillCandidateBody{
		Scope: "personal", Status: personal.SkillCandidatePending,
		Name: "已验证任务方法", Description: "来自已完成且通过核验的任务结果；审阅后才会启用。",
		Content: method, Source: &source,
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return personal.Object{}, fmt.Errorf("encode task experience candidate: %w", err)
	}
	if existing, readErr := s.personal.GetPersonalObject(ctx, principal, personal.ObjectTypeSkillCandidate, objectID); readErr == nil {
		var previous personal.SkillCandidateBody
		if existing.ObjectType != personal.ObjectTypeSkillCandidate || existing.ObjectID != objectID ||
			personal.ValidateObjectBody(existing.ObjectType, existing.ObjectID, existing.Body) != nil || json.Unmarshal(existing.Body, &previous) != nil ||
			previous.Source == nil || *previous.Source != source {
			return personal.Object{}, domain.NewError(domain.CodeConflict, "Task source already has a different Skill candidate")
		}
		return existing, nil
	} else if domain.CodeOf(readErr) != domain.CodeNotFound {
		return personal.Object{}, readErr
	}
	return s.personal.createTaskExperienceSkillCandidate(ctx, principal, PersonalMutationCommand{
		MutationID: mutationID, ObjectType: personal.ObjectTypeSkillCandidate, ObjectID: objectID,
		BaseRevision: 0, Body: encoded,
	})
}

func taskExperienceSkillCandidateID(ownerID string, source personal.SkillCandidateSource) string {
	identity := fmt.Sprintf("%s\x00%s\x00%d\x00%d\x00%s", ownerID, source.TaskID, source.TaskRevision,
		source.ResultSequence, source.ClaimID)
	digest := sha256.Sum256([]byte(identity))
	return "sk_" + hex.EncodeToString(digest[:4])
}

// This row stores only the source reference, not method or result content.
// It does not auto-recall or inject Task process into DSH. The separate
// PersonalData Skill candidate is created only by explicit user action; only
// an explicitly activated Skill is served by the existing Skill read tool,
// which revalidates this reference before returning the method.
type taskExperienceCandidate struct {
	Scope      taskExperienceScope
	Evidence   taskExperienceEvidence
	Version    int64
	ExpiresAt  time.Time
	Revoked    bool
	Superseded bool
}

type taskExperienceScope struct {
	AccountID      string
	ProjectID      string
	ConversationID string
}

type taskExperienceEvidence struct {
	TaskID         string
	TaskRevision   int64
	ResultSequence int64
	ResultSHA256   string
	MessageID      string
	ClaimID        string
}

// The caller supplies an explicit semantic selection of one previously
// verified method, not a search keyword or a routing trigger. Candidate
// objects must be built from the authorized Task read, never a model payload.
func newTaskExperienceCandidate(details TaskDetails, scope taskExperienceScope, claimID string, now time.Time) (taskExperienceCandidate, bool) {
	source, _, ok := taskExperienceSource(details, scope, claimID, now)
	if !ok {
		return taskExperienceCandidate{}, false
	}
	return taskExperienceCandidate{
		Scope: scope, Evidence: source, Version: 1,
		ExpiresAt: details.Task.FinishedAt.Add(taskExperienceMaxAge),
	}, true
}

type taskExperienceTaskReader interface {
	readTaskExperienceDetails(context.Context, identity.Principal, string, taskExperienceScope) (TaskDetails, error)
}

var _ taskExperienceTaskReader = (*TaskService)(nil)

// Task's assistant snapshot is not proof that a chat message was published.
// Resolve the exact message via the existing permission-aware chat store.
func (s *TaskService) readTaskExperienceDetails(ctx context.Context, principal identity.Principal,
	taskID string, scope taskExperienceScope) (TaskDetails, error) {
	details, err := s.Get(ctx, principal, taskID)
	if err != nil {
		return TaskDetails{}, err
	}
	return resolveTaskExperiencePublishedMessage(ctx, s.store, principal, scope, details)
}

func resolveTaskExperiencePublishedMessage(ctx context.Context, store TaskConversationMessageStore, principal identity.Principal,
	scope taskExperienceScope, details TaskDetails) (TaskDetails, error) {
	value := details.Task
	if details.ReadRestricted || scope.AccountID != principal.UserID || value.OwnerID != scope.AccountID ||
		value.InitiatorID != scope.AccountID || value.ProjectID != scope.ProjectID || value.ConversationID != scope.ConversationID {
		return TaskDetails{}, nil
	}
	snapshot := details.AssistantMessage
	messageID := ""
	if outcome := details.Outcome; outcome != nil && details.ResultMessagePublished && outcome.Kind == TaskOutcomeKindFinal &&
		value.CurrentRevision != nil && value.DesiredRevision != nil && *value.CurrentRevision == *value.DesiredRevision &&
		outcome.TaskRevision == *value.CurrentRevision && details.ValidationEvidence != nil &&
		details.ValidationEvidence.TaskRevision == outcome.TaskRevision && details.ValidationEvidence.EventSequence > 0 &&
		domain.ValidMessageID(outcome.MessageID) {
		// Routed Task results are published through the formal outcome slot. That
		// message can differ from the streamed Task snapshot (or the Task may have
		// no streamed snapshot), so bind the source to the exact published outcome
		// while keeping claim offsets and the result digest tied to Task.Result.
		revision, sequence := outcome.TaskRevision, details.ValidationEvidence.EventSequence
		snapshot = &AssistantMessageSnapshot{Status: AssistantMessageCompleted,
			TaskRevision: &revision, ResultEventSequence: &sequence}
		messageID = outcome.MessageID
	} else if snapshot != nil && domain.ValidMessageID(snapshot.Message.ID) {
		messageID = snapshot.Message.ID
	}
	if snapshot == nil || !domain.ValidMessageID(messageID) {
		return TaskDetails{}, nil
	}
	cursor := ""
	for i := 0; i < 4; i++ {
		var messages MessagePage
		var err error
		request := PageRequest{Limit: 25, Cursor: cursor}
		if scope.ProjectID == "" {
			messages, err = store.ListMessages(ctx, scope.AccountID, scope.ConversationID, request)
		} else {
			messages, err = store.ListProjectConversationMessages(ctx, scope.AccountID, scope.ProjectID, scope.ConversationID, request)
		}
		if err != nil {
			return TaskDetails{}, err
		}
		for _, message := range messages.Items {
			if message.ID == messageID {
				resolved := *snapshot
				resolved.Message = message
				details.AssistantMessage = &resolved
				return details, nil
			}
		}
		if messages.NextCursor == "" || messages.NextCursor == cursor {
			break
		}
		cursor = messages.NextCursor
	}
	return TaskDetails{}, nil
}

// readTaskExperienceCandidate verifies the current catalogue version and then
// reads the original task again through the existing authorization boundary.
// Any missing/removed/unavailable source, stale version, or conflict abstains.
func readTaskExperienceCandidate(ctx context.Context, reader taskExperienceTaskReader, principal identity.Principal,
	candidates []taskExperienceCandidate, scope taskExperienceScope, candidateVersion int64, now time.Time) (string, bool) {
	if ctx == nil || reader == nil || len(candidates) != 1 || now.IsZero() || principal.UserID != scope.AccountID ||
		!domain.ValidTokenID(principal.TokenID) || (principal.Kind != identity.KindClient && principal.Kind != identity.KindSession) {
		return "", false
	}
	entry := candidates[0]
	if entry.Scope != scope || candidateVersion < 1 || entry.Version != candidateVersion ||
		entry.Revoked || entry.Superseded || !now.Before(entry.ExpiresAt) || !domain.ValidTaskID(entry.Evidence.TaskID) {
		return "", false
	}
	details, err := reader.readTaskExperienceDetails(ctx, principal, entry.Evidence.TaskID, scope)
	if err != nil || ctx.Err() != nil {
		return "", false
	}
	actual, method, ok := taskExperienceSource(details, scope, entry.Evidence.ClaimID, now)
	if !ok || actual != entry.Evidence || entry.ExpiresAt.After(details.Task.FinishedAt.Add(taskExperienceMaxAge)) {
		return "", false
	}
	return method, true
}

func taskExperienceSource(details TaskDetails, scope taskExperienceScope, claimID string, now time.Time) (taskExperienceEvidence, string, bool) {
	value, evidence, snapshot := details.Task, details.ValidationEvidence, details.AssistantMessage
	if details.ReadRestricted || value.InternalTool || value.Status != task.StatusCompleted ||
		value.OwnerID != scope.AccountID || value.InitiatorID != scope.AccountID ||
		value.ProjectID != scope.ProjectID || value.ConversationID != scope.ConversationID ||
		!domain.ValidUserID(scope.AccountID) || !domain.ValidConversationID(scope.ConversationID) ||
		(scope.ProjectID != "" && !project.ValidID(scope.ProjectID)) || !domain.ValidTaskID(value.ID) ||
		value.FinishedAt == nil || value.FinishedAt.IsZero() || now.IsZero() || value.FinishedAt.After(now) ||
		!now.Before(value.FinishedAt.Add(taskExperienceMaxAge)) || len(claimID) == 0 || len(claimID) > 120 ||
		details.Validation.State != TaskValidationPass ||
		value.CurrentRevision == nil || value.DesiredRevision == nil ||
		*value.CurrentRevision < 0 || *value.CurrentRevision != *value.DesiredRevision ||
		evidence == nil || evidence.TaskRevision != *value.CurrentRevision || evidence.EventSequence < 1 ||
		snapshot == nil || snapshot.Status != AssistantMessageCompleted || snapshot.TaskRevision == nil ||
		*snapshot.TaskRevision != evidence.TaskRevision || snapshot.ResultEventSequence == nil ||
		*snapshot.ResultEventSequence != evidence.EventSequence {
		return taskExperienceEvidence{}, "", false
	}
	msg := snapshot.Message
	formalOutcomeMessage := details.ResultMessagePublished && details.Outcome != nil &&
		details.Outcome.Kind == TaskOutcomeKindFinal && details.Outcome.MessageID == msg.ID &&
		details.Outcome.TaskRevision == evidence.TaskRevision && value.CurrentRevision != nil &&
		value.DesiredRevision != nil && *value.CurrentRevision == *value.DesiredRevision
	digest := sha256.Sum256([]byte(value.Result))
	if msg.Role != conversation.RoleAssistant || msg.OwnerID != scope.AccountID || msg.ActorID != scope.AccountID ||
		(msg.TaskID != value.ID && (!formalOutcomeMessage || msg.TaskID != "")) ||
		msg.ConversationID != scope.ConversationID || !domain.ValidMessageID(msg.ID) ||
		(msg.Content != value.Result && !formalOutcomeMessage) ||
		msg.DeliveryStatus != conversation.DeliveryApplied || !taskExperienceOutputMatches(msg, evidence) ||
		hex.EncodeToString(digest[:]) != evidence.ResultSHA256 {
		return taskExperienceEvidence{}, "", false
	}
	var method string
	for _, claim := range evidence.Claims {
		if claim.ID != claimID {
			continue
		}
		// The method must be a bounded passage of the already verified source,
		// not a paraphrase by the proposing model, and must have non-restricted provenance.
		if method != "" || claim.SourceLocationState != TaskValidationSourceLocationsMapped || len(claim.SourceLocationIDs) == 0 ||
			len(claim.EvidenceRefs) == 0 || claim.StartByte < 0 || claim.EndByte <= claim.StartByte ||
			int(claim.EndByte) > len(value.Result) || claim.EndByte-claim.StartByte > taskExperienceMaxMethodBytes {
			return taskExperienceEvidence{}, "", false
		}
		for _, ref := range claim.EvidenceRefs {
			if ref.TaskRevision != evidence.TaskRevision || ref.Sequence < 1 || ref.ID == "" {
				return taskExperienceEvidence{}, "", false
			}
		}
		method = strings.TrimSpace(value.Result[claim.StartByte:claim.EndByte])
		if method == "" || !utf8.ValidString(method) || cloudDSHHistoryCredentialPattern.MatchString(method) ||
			taskExperienceContainsOneTimeException(method) {
			return taskExperienceEvidence{}, "", false
		}
	}
	if method == "" {
		return taskExperienceEvidence{}, "", false
	}
	return taskExperienceEvidence{
		TaskID: value.ID, TaskRevision: evidence.TaskRevision, ResultSequence: evidence.EventSequence,
		ResultSHA256: evidence.ResultSHA256, MessageID: msg.ID, ClaimID: claimID,
	}, method, true
}

func taskExperienceContainsOneTimeException(method string) bool {
	normalized := strings.ToLower(method)
	for _, phrase := range taskExperienceOneTimeExceptionPhrases {
		if strings.Contains(normalized, phrase) {
			return true
		}
	}
	return false
}

// Older non-streaming final rows have no output fields. Only an exact
// completed snapshot can bind those rows; partially populated or interrupted
// rows never qualify.
func taskExperienceOutputMatches(message conversation.Message, evidence *TaskValidationEvidenceRecord) bool {
	if message.OutputStatus == "" && message.OutputTaskRevision == nil && message.OutputResultEventSequence == nil {
		return true
	}
	return message.OutputStatus == conversation.OutputCompleted &&
		message.OutputTaskRevision != nil && *message.OutputTaskRevision == evidence.TaskRevision &&
		message.OutputResultEventSequence != nil && *message.OutputResultEventSequence == evidence.EventSequence
}
