package app

import (
	"context"
	"errors"
	"fmt"

	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/host"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/monitor"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

const monitorResourceAuthorizationVersion int64 = 1

// monitorConversationReader is the owner-scoped read capability needed from
// ConversationService. ConversationService.Get satisfies this interface.
type monitorConversationReader interface {
	Get(context.Context, identity.Principal, string) (conversation.Conversation, error)
}

// monitorWorkspaceReader is the owner-scoped read capability needed from
// WorkspaceService. WorkspaceService.GetWorkspace satisfies this interface.
type monitorWorkspaceReader interface {
	GetWorkspace(context.Context, identity.Principal, string) (workspace.Workspace, error)
}

// The optional capability resolves a step wait from the server's persisted
// Task/plan/Attempt identity and revalidates its authorization.
type monitorStepWaitTargetReader interface {
	ValidateMonitorStepWaitTarget(context.Context, string, string, monitor.Action) (bool, error)
}

// MonitorAuthorizationService revalidates a monitor's owner-bound targets
// before creation, control and every observation commit.
type MonitorAuthorizationService struct {
	conversations monitorConversationReader
	tasks         TaskReader
	hosts         HostService
	workspaces    monitorWorkspaceReader
}

func NewMonitorAuthorizationService(conversations monitorConversationReader, tasks TaskReader,
	hosts HostService, workspaces monitorWorkspaceReader) (*MonitorAuthorizationService, error) {
	if conversations == nil || tasks == nil || hosts == nil || workspaces == nil {
		return nil, errors.New("monitor authorization dependencies are required")
	}
	return &MonitorAuthorizationService{
		conversations: conversations, tasks: tasks, hosts: hosts, workspaces: workspaces,
	}, nil
}

var _ MonitorAuthorizationValidator = (*MonitorAuthorizationService)(nil)

// AuthorizeMonitor checks current owner/read access to every resource named by
// the monitor and returns the Task authorization version or the stable version
// for an owner-only immutable resource identity. It intentionally does not
// use Workspace content revisions as authorization versions.
func (service *MonitorAuthorizationService) AuthorizeMonitor(ctx context.Context, ownerID string,
	value monitor.Monitor) (int64, error) {
	if service == nil || service.conversations == nil || service.tasks == nil || service.hosts == nil || service.workspaces == nil {
		return 0, domain.NewError(domain.CodeUnsupported, "monitor authorization is unavailable")
	}
	if ctx == nil || !domain.ValidUserID(ownerID) || value.OwnerID != ownerID ||
		!domain.ValidConversationID(value.ConversationID) {
		return 0, domain.NewError(domain.CodeForbidden, "monitor owner authorization is invalid")
	}
	if err := value.Condition.Validate(); err != nil {
		return 0, domain.InvalidArgument("condition", "monitor condition is invalid")
	}
	if err := value.Action.Validate(); err != nil {
		return 0, domain.InvalidArgument("action", "monitor action is invalid")
	}

	principal := monitorOwnerSessionPrincipal(ownerID)
	boundConversation, err := service.conversations.Get(ctx, principal, value.ConversationID)
	if err != nil {
		return 0, monitorAuthorizationReadError("conversation", err)
	}
	if boundConversation.ID != value.ConversationID || boundConversation.OwnerID != ownerID {
		return 0, monitorTargetNotFound("conversation")
	}
	if (value.Action.Kind == monitor.ActionNotify || value.Action.Kind == monitor.ActionCreateTask) &&
		value.Action.ConversationID != value.ConversationID {
		return 0, domain.NewError(domain.CodeForbidden, "monitor action must use its bound conversation")
	}

	var version int64
	var conditionTask *TaskDetails
	switch value.Condition.Kind {
	case monitor.ConditionTask:
		details, taskVersion, err := service.authorizeTask(ctx, ownerID, value.ConversationID,
			value.Condition.Task.TaskID, value.Condition.Task.TaskRevision)
		if err != nil {
			return 0, err
		}
		if value.Condition.Task.Subject == monitor.TaskSubjectAgent && !monitorAgentBelongsToRevision(details,
			value.Condition.Task.AgentSessionID, value.Condition.Task.TaskRevision) {
			return 0, domain.NewError(domain.CodeNotFound, "monitor Agent target not found")
		}
		conditionTask = &details
		version = taskVersion
	case monitor.ConditionFile:
		version, err = service.authorizeResourceTarget(ctx, principal, value.Condition.File.Root)
		if err != nil {
			return 0, err
		}
	case monitor.ConditionProcess:
		version, err = service.authorizeResourceTarget(ctx, principal, value.Condition.Process.Target)
		if err != nil {
			return 0, err
		}
	case monitor.ConditionWeb:
		// The public HTTPS URL is not an owner resource. Its authorization is
		// the owner-bound conversation plus the monitor's immutable URL; the
		// fixed reader enforces public-network and redirect policy at probe time.
		version = monitorResourceAuthorizationVersion
	default:
		return 0, domain.InvalidArgument("condition.kind", "monitor condition kind is invalid")
	}

	if value.Action.Kind == monitor.ActionResume {
		var details TaskDetails
		if conditionTask != nil {
			if value.Condition.Task.TaskID != value.Action.TaskID {
				return 0, monitorTargetUnsupported("a monitor can bind only one Task authorization version")
			}
			details = *conditionTask
			if value.Condition.Task.TaskRevision != value.Action.TaskRevision {
				return 0, domain.NewError(domain.CodeConflict, "monitor Task revision is no longer current")
			}
		} else {
			var taskVersion int64
			var err error
			details, taskVersion, err = service.authorizeTask(ctx, ownerID, value.ConversationID,
				value.Action.TaskID, value.Action.TaskRevision)
			if err != nil {
				return 0, err
			}
			version = taskVersion
		}
		wait := details.ExternalWait
		if wait == nil || details.Task.Status != task.StatusQueued ||
			details.Task.WaitingReason != task.WaitingReasonExternalConditions ||
			(wait.State != task.WaitStateActive && wait.State != task.WaitStateReady) ||
			wait.TaskRevision != value.Action.TaskRevision || wait.WaitSequence != value.Action.WaitSequence ||
			!monitorWaitAllowsEvent(wait, value.Action.EventType) {
			reader, ok := service.tasks.(monitorStepWaitTargetReader)
			if !ok {
				return 0, domain.NewError(domain.CodeConflict, "monitor external wait target is no longer current")
			}
			current, err := reader.ValidateMonitorStepWaitTarget(ctx, ownerID, value.ConversationID, value.Action)
			if err != nil {
				return 0, err
			}
			if !current {
				return 0, domain.NewError(domain.CodeConflict, "monitor step wait target is no longer current")
			}
		}
	}
	return version, nil
}

func monitorOwnerSessionPrincipal(ownerID string) identity.Principal {
	// The fixed token identity is a local read-only principal-shape placeholder:
	// the session service requires a syntactically valid token ID, while all
	// ownership decisions still use the real ownerID and the Portal services.
	return identity.Principal{
		UserID: ownerID, Role: identity.RoleUser, Kind: identity.KindSession, TokenID: "t0000000",
	}
}

func (service *MonitorAuthorizationService) authorizeResourceTarget(ctx context.Context,
	principal identity.Principal, target monitor.ResourceTarget) (int64, error) {
	switch target.Kind {
	case monitor.ResourceHost:
		value, err := service.hosts.Get(ctx, principal, target.ID)
		if err != nil {
			return 0, monitorAuthorizationReadError("Host", err)
		}
		if value.ID != target.ID || value.OwnerID != principal.UserID || value.DeletedAt != nil || !monitorHostReadable(value.State) {
			return 0, monitorTargetNotFound("Host")
		}
		return monitorResourceAuthorizationVersion, nil
	case monitor.ResourceWorkspace:
		value, err := service.workspaces.GetWorkspace(ctx, principal, target.ID)
		if err != nil {
			return 0, monitorAuthorizationReadError("Workspace", err)
		}
		if value.ID != target.ID || value.OwnerID != principal.UserID || value.State != workspace.StateReady || value.DeletedAt != nil {
			return 0, monitorTargetNotFound("Workspace")
		}
		return monitorResourceAuthorizationVersion, nil
	case monitor.ResourceDevice, monitor.ResourceVM:
		return 0, monitorTargetUnsupported(fmt.Sprintf("monitor target kind %q is not supported", target.Kind))
	default:
		return 0, domain.InvalidArgument("target.kind", "monitor target kind is invalid")
	}
}

func monitorHostReadable(state host.State) bool {
	return state == host.StateRunning
}

func (service *MonitorAuthorizationService) authorizeTask(ctx context.Context, ownerID, conversationID,
	taskID string, revision int64) (TaskDetails, int64, error) {
	if !domain.ValidTaskID(taskID) || revision < 0 {
		return TaskDetails{}, 0, domain.InvalidArgument("task_revision", "monitor Task revision must be nonnegative")
	}
	details, err := service.tasks.GetTask(ctx, taskID, ownerID)
	if err != nil {
		return TaskDetails{}, 0, monitorAuthorizationReadError("Task", err)
	}
	current := details.Task
	if current.ID != taskID || current.OwnerID != ownerID || current.ConversationID != conversationID {
		return TaskDetails{}, 0, monitorTargetNotFound("Task")
	}
	if current.CurrentRevision == nil || current.DesiredRevision == nil || *current.CurrentRevision < 0 ||
		*current.CurrentRevision != revision || *current.DesiredRevision != revision {
		return TaskDetails{}, 0, domain.NewError(domain.CodeConflict, "monitor Task revision is no longer current")
	}
	if current.Authorization.Version < 1 {
		return TaskDetails{}, 0, domain.NewError(domain.CodeConflict, "monitor Task authorization is unavailable")
	}
	return details, current.Authorization.Version, nil
}

func monitorAgentBelongsToRevision(details TaskDetails, sessionID string, revision int64) bool {
	if sessionID == "" || revision < 1 || details.Task.CurrentRevision == nil || *details.Task.CurrentRevision != revision {
		return false
	}
	if details.Task.AgentSessionID == sessionID {
		return true
	}
	for _, step := range details.Steps {
		if step.AgentSessionID == sessionID && step.TaskRevision != nil && *step.TaskRevision == revision {
			return true
		}
	}
	return false
}

func monitorWaitAllowsEvent(wait *TaskExternalWaitOutcome, eventType string) bool {
	for _, candidate := range wait.WakeEventTypes {
		if candidate == eventType {
			return true
		}
	}
	return false
}

func monitorTargetUnsupported(message string) error {
	return domain.NewError(domain.CodeUnsupported, message)
}

func monitorTargetNotFound(kind string) error {
	return domain.NewError(domain.CodeNotFound, fmt.Sprintf("monitor %s target not found", kind))
}

func monitorAuthorizationReadError(kind string, err error) error {
	switch domain.CodeOf(err) {
	case domain.CodeForbidden, domain.CodeNotFound, domain.CodeUnauthenticated,
		domain.CodeAccountDisabled, domain.CodeAccountPending, domain.CodeAccountRejected:
		return monitorTargetNotFound(kind)
	default:
		return fmt.Errorf("read monitor %s authorization target: %w", kind, err)
	}
}
