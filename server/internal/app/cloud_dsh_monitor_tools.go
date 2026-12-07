package app

import (
	"context"
	"encoding/json"
	"time"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/monitor"
	"morde/server/internal/domain/task"
)

const (
	cloudDSHMonitorCreateToolName = "morde_monitor_create"
	cloudDSHMonitorListToolName   = "morde_monitor_list"
	cloudDSHMonitorStopToolName   = "morde_monitor_stop"
	cloudDSHMonitorListLimit      = int32(20)
)

type cloudDSHMonitorFileArguments struct {
	RootID    string `json:"root_id"`
	Path      string `json:"path"`
	Predicate string `json:"predicate"`
}

type cloudDSHMonitorTaskArguments struct {
	TaskID             string `json:"task_id"`
	TaskRevision       int64  `json:"task_revision"`
	Subject            string `json:"subject"`
	AgentSessionID     string `json:"agent_session_id"`
	ExpectedTaskState  string `json:"expected_task_state"`
	ExpectedAgentState string `json:"expected_agent_state"`
}

type cloudDSHMonitorConditionArguments struct {
	Kind string                        `json:"kind"`
	File *cloudDSHMonitorFileArguments `json:"file"`
	Task *cloudDSHMonitorTaskArguments `json:"task"`
}

type cloudDSHMonitorPolicyArguments struct {
	Mode                 string    `json:"mode"`
	CheckIntervalSeconds int64     `json:"check_interval_seconds"`
	ExpiresAt            time.Time `json:"expires_at"`
}

type cloudDSHMonitorActionArguments struct {
	Kind         string `json:"kind"`
	TaskID       string `json:"task_id"`
	TaskRevision int64  `json:"task_revision"`
	WaitSequence int64  `json:"wait_sequence"`
	EventType    string `json:"event_type"`
}

type cloudDSHMonitorCreateArguments struct {
	Condition cloudDSHMonitorConditionArguments `json:"condition"`
	Policy    cloudDSHMonitorPolicyArguments    `json:"policy"`
	Action    cloudDSHMonitorActionArguments    `json:"action"`
}

type cloudDSHMonitorListArguments struct {
	Status string `json:"status"`
	Limit  int32  `json:"limit"`
	Cursor string `json:"cursor"`
}

type cloudDSHMonitorStopArguments struct {
	MonitorID       string `json:"monitor_id"`
	ExpectedVersion int64  `json:"expected_version"`
}

func cloudDSHMonitorToolDefinitions() []AgentToolDefinition {
	return []AgentToolDefinition{
		cloudDSHGoalTool(cloudDSHMonitorCreateToolName,
			"Create a monitor bound to this private conversation. Supported targets are an authorized Workspace file or a Task/Agent in this conversation. File baselines are captured by Morde. Choose one action: notify in this conversation or resume one exact active Task wait. Web, process, device, VM, and create-task actions are not available unless the service explicitly supports them. Always use an explicit expiry; repeat monitors also need a check interval.",
			`{"type":"object","properties":{"condition":{"type":"object","properties":{"kind":{"type":"string","enum":["workspace_file","task"]},"file":{"type":["object","null"],"properties":{"root_id":{"type":"string","minLength":8,"maxLength":8},"path":{"type":"string","minLength":1,"maxLength":4096},"predicate":{"type":"string","enum":["appears","disappears","changes"]}},"required":["root_id","path","predicate"],"additionalProperties":false},"task":{"type":["object","null"],"properties":{"task_id":{"type":"string","minLength":8,"maxLength":8},"task_revision":{"type":"integer","minimum":0},"subject":{"type":"string","enum":["task","agent"]},"agent_session_id":{"type":"string","maxLength":128},"expected_task_state":{"type":"string","enum":["","queued","running","waiting_user","pausing","paused","cancelling","completed","failed","cancelled"]},"expected_agent_state":{"type":"string","enum":["","queued","running","waiting_user","succeeded","failed","cancelled"]}},"required":["task_id","task_revision","subject","agent_session_id","expected_task_state","expected_agent_state"],"additionalProperties":false}},"required":["kind","file","task"],"additionalProperties":false},"policy":{"type":"object","properties":{"mode":{"type":"string","enum":["once","repeat"]},"check_interval_seconds":{"type":"integer","minimum":0,"maximum":86400},"expires_at":{"type":"string","format":"date-time"}},"required":["mode","check_interval_seconds","expires_at"],"additionalProperties":false},"action":{"type":"object","properties":{"kind":{"type":"string","enum":["notify","resume_wait"]},"task_id":{"type":"string","maxLength":8},"task_revision":{"type":"integer","minimum":0},"wait_sequence":{"type":"integer","minimum":0},"event_type":{"type":"string","enum":["","connector_state_changed","device_online","external_confirmation","resource_changed","workspace_changed"]}},"required":["kind","task_id","task_revision","wait_sequence","event_type"],"additionalProperties":false}},"required":["condition","policy","action"],"additionalProperties":false}`,
			identity.ScopeTaskSubmit),
		cloudDSHGoalTool(cloudDSHMonitorListToolName,
			"List this account's authorized monitors and their latest bounded status. Use an empty status to list all.",
			`{"type":"object","properties":{"status":{"type":"string","enum":["","enabled","paused","satisfied","expired","stopped"]},"limit":{"type":"integer","minimum":1,"maximum":20},"cursor":{"type":"string","maxLength":1024}},"required":["status","limit","cursor"],"additionalProperties":false}`,
			identity.ScopeTaskRead),
		cloudDSHGoalTool(cloudDSHMonitorStopToolName,
			"Stop a monitor using its current version. Read the latest version first when it is unknown; stopping is owner-scoped and cannot be undone.",
			`{"type":"object","properties":{"monitor_id":{"type":"string","minLength":8,"maxLength":8},"expected_version":{"type":"integer","minimum":1}},"required":["monitor_id","expected_version"],"additionalProperties":false}`,
			identity.ScopeTaskSubmit),
	}
}

func cloudDSHMonitorToolName(name string) bool {
	switch name {
	case cloudDSHMonitorCreateToolName, cloudDSHMonitorListToolName, cloudDSHMonitorStopToolName:
		return true
	default:
		return false
	}
}

// SetMonitorService attaches the existing owner-scoped Monitor service to the
// DSH tool broker. Without it, monitor tools stay absent from the catalog.
func (b *CloudDSHToolBroker) SetMonitorService(service *MonitorService) error {
	if b == nil || service == nil {
		return domain.NewError(domain.CodeInvalidArgument, "monitor service is required")
	}
	if b.monitors != nil {
		return domain.NewError(domain.CodeConflict, "monitor service is already configured")
	}
	b.monitors = service
	return nil
}

func (b *CloudDSHToolBroker) executeMonitorTool(ctx context.Context, claimed task.Task, call ModelToolCall,
	recovering bool, checkpointOutput *string) (AgentToolResult, error) {
	if ctx == nil || !cloudDSHMonitorToolName(call.Name) {
		return AgentToolResult{}, domain.InvalidArgument("tool_call", "monitor tool call is invalid")
	}
	arguments, err := validateAgentToolArguments(call.Arguments)
	if err != nil {
		return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "monitor tool arguments are invalid")
	}
	if b.monitors == nil || !cloudDSHPersonalContextEligible(claimed) {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "monitor tools are unavailable for this Task")
	}
	if _, ok := cloudDSHPersonalPrincipal(claimed); !ok {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "monitor tools are unavailable for this Task")
	}
	fence := call.TaskFence
	if !cloudDSHRootTaskFenceMatches(claimed, fence) {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "only the current root Task Agent may manage monitors")
	}
	details, err := b.currentServerTask(ctx, claimed)
	if err != nil {
		return AgentToolResult{}, err
	}
	current := details.Task
	if !sameCloudDSHAuthorization(current.Authorization, claimed.Authorization) || current.ID != fence.TaskID ||
		!cloudDSHRootTaskFenceMatches(current, fence) || !cloudDSHPersonalContextEligible(current) ||
		current.ConversationID != claimed.ConversationID {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "monitor Task identity or authorization changed")
	}
	if current.Usage.ToolCalls >= current.Budget.ToolCalls {
		return AgentToolResult{}, domain.NewError(domain.CodeQuotaExceeded, "Task tool-call budget is exhausted")
	}
	key := cloudDSHPersonalMutationID(current.ID, current.AgentSessionID, call.CallID)
	var result any
	var stepTitle string
	switch call.Name {
	case cloudDSHMonitorCreateToolName:
		var args cloudDSHMonitorCreateArguments
		if decodeStrictRuntimeResult(arguments, &args) != nil {
			return AgentToolResult{}, domain.InvalidArgument("monitor_create", "monitor creation arguments are invalid")
		}
		condition, err := cloudDSHMonitorCondition(args.Condition)
		if err != nil {
			return AgentToolResult{}, err
		}
		policy, err := cloudDSHMonitorPolicy(args.Policy)
		if err != nil {
			return AgentToolResult{}, err
		}
		var action monitor.Action
		switch monitor.ActionKind(args.Action.Kind) {
		case monitor.ActionNotify:
			if args.Action.TaskID != "" || args.Action.TaskRevision != 0 || args.Action.WaitSequence != 0 || args.Action.EventType != "" {
				return AgentToolResult{}, domain.InvalidArgument("monitor_action", "notify action contains unrelated wait fields")
			}
			action = monitor.Action{Kind: monitor.ActionNotify, ConversationID: current.ConversationID}
		case monitor.ActionResume:
			if args.Action.TaskID == "" || args.Action.TaskRevision < 0 || args.Action.WaitSequence < 1 || args.Action.EventType == "" {
				return AgentToolResult{}, domain.InvalidArgument("monitor_action", "resume_wait action requires an exact Task wait")
			}
			action = monitor.Action{Kind: monitor.ActionResume, TaskID: args.Action.TaskID,
				TaskRevision: args.Action.TaskRevision, WaitSequence: args.Action.WaitSequence, EventType: args.Action.EventType}
		default:
			return AgentToolResult{}, domain.InvalidArgument("monitor_action", "monitor action is unsupported")
		}
		value, _, err := b.monitors.Create(ctx, current.OwnerID, CreateMonitorCommand{
			ConversationID: current.ConversationID, Condition: condition, Policy: policy, Action: action,
		}, key)
		if err != nil {
			return AgentToolResult{}, err
		}
		result = map[string]any{"monitor": cloudDSHMonitorSummary(value)}
		stepTitle = "Create monitor"
	case cloudDSHMonitorListToolName:
		var args cloudDSHMonitorListArguments
		if decodeStrictRuntimeResult(arguments, &args) != nil || args.Limit < 1 || args.Limit > cloudDSHMonitorListLimit || len(args.Cursor) > 1024 {
			return AgentToolResult{}, domain.InvalidArgument("monitor_list", "monitor list arguments are invalid")
		}
		status := monitor.Status(args.Status)
		if args.Status == "" {
			status = ""
		}
		page, err := b.monitors.List(ctx, current.OwnerID, status, PageRequest{Limit: args.Limit, Cursor: args.Cursor})
		if err != nil {
			return AgentToolResult{}, err
		}
		items := make([]map[string]any, 0, len(page.Items))
		for _, value := range page.Items {
			items = append(items, cloudDSHMonitorSummary(value))
		}
		result = map[string]any{"monitors": items, "next_cursor": page.NextCursor}
		stepTitle = "List monitors"
	case cloudDSHMonitorStopToolName:
		var args cloudDSHMonitorStopArguments
		if decodeStrictRuntimeResult(arguments, &args) != nil || !monitor.ValidID(args.MonitorID) || args.ExpectedVersion < 1 {
			return AgentToolResult{}, domain.InvalidArgument("monitor_stop", "monitor stop arguments are invalid")
		}
		value, err := b.monitors.Control(ctx, current.OwnerID, args.MonitorID, monitor.ControlStop, args.ExpectedVersion, key)
		if err != nil {
			return AgentToolResult{}, err
		}
		result = map[string]any{"monitor": cloudDSHMonitorSummary(value)}
		stepTitle = "Stop monitor"
	default:
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "monitor tool is unavailable")
	}
	outputBytes, err := json.Marshal(result)
	if err != nil || len(outputBytes) > maxAgentToolOutputBytes || !utf8.Valid(outputBytes) {
		return AgentToolResult{}, domain.NewError(domain.CodeResultTooLarge, "monitor tool result exceeds its limit")
	}
	output := string(outputBytes)
	if recovering && checkpointOutput != nil && *checkpointOutput != output {
		return AgentToolResult{}, domain.NewError(domain.CodeInvalidState, "checkpointed monitor result changed")
	}
	usage := cloneTaskUsage(current.Usage)
	usage.ToolCalls++
	step, err := newAgentStep(current.ID, maxStepSequence(details.Steps)+1, "tool", task.StepSucceeded,
		stepTitle, "Used the current account-scoped Monitor service.")
	if err != nil {
		return AgentToolResult{}, err
	}
	if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", map[string]any{
		"tool": call.Name, "call_id": call.CallID, "authorization_version": current.Authorization.Version,
	}); err != nil {
		return AgentToolResult{}, err
	}
	return AgentToolResult{Status: AgentToolSucceeded, Output: output}, nil
}

func cloudDSHRootTaskFenceMatches(current task.Task, fence *ModelTaskFence) bool {
	return fence != nil && fence.TaskID == current.ID && fence.OwnerID == current.OwnerID &&
		fence.InitiatorID == current.InitiatorID && fence.TaskRevision >= 1 && current.CurrentRevision != nil &&
		fence.TaskRevision == *current.CurrentRevision && fence.LeaseOwner == current.Lease.Owner &&
		fence.LeaseVersion == current.Lease.Version && fence.AgentInstanceID == current.AgentInstanceID &&
		fence.AgentGeneration == current.AgentGeneration && fence.AgentSessionID == current.AgentSessionID &&
		fence.AgentRootSessionID == current.AgentSessionID && fence.AuthorizationVersion == current.Authorization.Version
}

func cloudDSHMonitorCondition(args cloudDSHMonitorConditionArguments) (monitor.Condition, error) {
	switch args.Kind {
	case "workspace_file":
		if args.File == nil || args.Task != nil {
			return monitor.Condition{}, domain.InvalidArgument("condition", "Workspace file condition is invalid")
		}
		value := monitor.Condition{Kind: monitor.ConditionFile, File: &monitor.FileCondition{
			Root: monitor.ResourceTarget{Kind: monitor.ResourceWorkspace, ID: args.File.RootID},
			Path: args.File.Path, Predicate: monitor.FilePredicate(args.File.Predicate),
		}}
		if err := value.Validate(); err != nil {
			return monitor.Condition{}, domain.InvalidArgument("condition", "Workspace file condition is invalid")
		}
		return value, nil
	case "task":
		if args.Task == nil || args.File != nil {
			return monitor.Condition{}, domain.InvalidArgument("condition", "Task condition is invalid")
		}
		value := monitor.Condition{Kind: monitor.ConditionTask, Task: &monitor.TaskCondition{
			TaskID: args.Task.TaskID, TaskRevision: args.Task.TaskRevision, Subject: monitor.TaskSubject(args.Task.Subject),
			AgentSessionID: args.Task.AgentSessionID, ExpectedTaskState: task.Status(args.Task.ExpectedTaskState),
			ExpectedAgentState: task.StepStatus(args.Task.ExpectedAgentState),
		}}
		if err := value.Validate(); err != nil {
			return monitor.Condition{}, domain.InvalidArgument("condition", "Task condition is invalid")
		}
		return value, nil
	default:
		return monitor.Condition{}, domain.InvalidArgument("condition", "monitor condition kind is unsupported")
	}
}

func cloudDSHMonitorPolicy(args cloudDSHMonitorPolicyArguments) (monitor.Policy, error) {
	policy := monitor.Policy{Mode: monitor.Mode(args.Mode), CheckInterval: time.Duration(args.CheckIntervalSeconds) * time.Second,
		ExpiresAt: args.ExpiresAt}
	if args.CheckIntervalSeconds < 0 || args.CheckIntervalSeconds > int64((24*time.Hour)/time.Second) ||
		policy.Validate() != nil || (policy.Mode == monitor.ModeOnce && args.CheckIntervalSeconds != 0) ||
		(policy.Mode == monitor.ModeRepeat && args.CheckIntervalSeconds < int64((10*time.Second)/time.Second)) {
		return monitor.Policy{}, domain.InvalidArgument("policy", "monitor policy is invalid")
	}
	return policy, nil
}

func cloudDSHMonitorSummary(value monitor.Record) map[string]any {
	condition := map[string]any{"kind": string(value.Condition.Kind)}
	if file := value.Condition.File; file != nil {
		condition["root"] = map[string]string{"kind": string(file.Root.Kind), "id": file.Root.ID}
		condition["path"] = file.Path
		condition["predicate"] = string(file.Predicate)
	}
	if target := value.Condition.Task; target != nil {
		condition["task_id"] = target.TaskID
		condition["task_revision"] = target.TaskRevision
		condition["subject"] = string(target.Subject)
		condition["expected_task_state"] = string(target.ExpectedTaskState)
		condition["expected_agent_state"] = string(target.ExpectedAgentState)
	}
	action := map[string]any{"kind": string(value.Action.Kind)}
	if value.Action.Kind == monitor.ActionResume {
		action["task_id"] = value.Action.TaskID
		action["task_revision"] = value.Action.TaskRevision
		action["wait_sequence"] = value.Action.WaitSequence
		action["event_type"] = value.Action.EventType
	}
	result := map[string]any{
		"id": value.ID, "status": string(value.Status), "version": value.Version, "generation": value.Generation,
		"condition": condition, "policy": map[string]any{"mode": string(value.Policy.Mode),
			"check_interval_seconds": int64(value.Policy.CheckInterval / time.Second), "expires_at": value.Policy.ExpiresAt},
		"action": action, "next_check_at": value.NextCheckAt,
	}
	if value.LastObservation != nil {
		observation := value.LastObservation
		result["last_observation"] = map[string]any{"outcome": string(observation.Outcome), "reason": observation.Reason,
			"checked_at": observation.CheckedAt, "state_code": observation.Evidence.StateCode,
			"target_revision": observation.Evidence.TargetRevision, "elapsed_millis": observation.Evidence.ElapsedMillis,
			"response_truncated": observation.Evidence.ResponseTruncated}
	}
	return result
}
