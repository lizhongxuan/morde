package app

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

const MainConversationCreateTaskToolName = "create_task"

const mainConversationCreateTaskParameters = `{
  "type":"object",
  "properties":{
    "snapshot_id":{"type":"string","pattern":"^cands_[a-f0-9]{32}$"},
    "candidate_call_id":{"type":"string","minLength":1,"maxLength":128},
    "title":{"type":"string","minLength":1,"maxLength":80},
    "objective":{"type":"string","minLength":1,"maxLength":32768},
    "done_when":{"type":"string","minLength":1,"maxLength":200},
    "file_delivery_intent":{"type":"string","enum":["none","required","unclear"]},
    "dependency_task_ids":{"type":"array","maxItems":4,"uniqueItems":true,"items":{"type":"string","pattern":"^q[a-z0-9]{7}$"}}
  },
  "required":["snapshot_id","candidate_call_id","title","objective","done_when"],
  "additionalProperties":false
}`

type mainConversationCreateTaskArguments struct {
	SnapshotID         string                  `json:"snapshot_id"`
	CandidateCallID    string                  `json:"candidate_call_id"`
	Title              string                  `json:"title"`
	Objective          string                  `json:"objective"`
	DoneWhen           string                  `json:"done_when"`
	FileDeliveryIntent task.FileDeliveryIntent `json:"file_delivery_intent,omitempty"`
	DependencyTaskIDs  []string                `json:"dependency_task_ids,omitempty"`
}

// ConversationTaskHandoffCommand carries the original accepted Turn and
// model-issued call. The store rechecks the durable call and authorization;
// neither Task ownership nor a lease is accepted from model arguments.
type ConversationTaskHandoffCommand struct {
	Claim              ConversationRouteClaim
	Call               ModelToolCall
	SnapshotID         string
	CandidateCallID    string
	Title              string
	Objective          string
	DoneWhen           string
	FileDeliveryIntent task.FileDeliveryIntent
	DependencyTaskIDs  []string
}

type ConversationTaskHandoffResult struct {
	TaskID string `json:"task_id"`
	Status string `json:"handoff"`
}

type ConversationTaskHandoffStore interface {
	CreateConversationTaskHandoff(context.Context, ConversationTaskHandoffCommand) (ConversationTaskHandoffResult, error)
	RecoverConversationTaskHandoff(context.Context, ConversationTaskHandoffCommand) (ConversationTaskHandoffResult, bool, error)
}

type MainConversationCreateTask struct {
	store ConversationTaskHandoffStore
}

func NewMainConversationCreateTask(store ConversationTaskHandoffStore) (*MainConversationCreateTask, error) {
	if store == nil {
		return nil, errors.New("conversation Task handoff storage is required")
	}
	return &MainConversationCreateTask{store: store}, nil
}

func (*MainConversationCreateTask) Definition() AgentToolDefinition {
	return AgentToolDefinition{ModelTool: ModelTool{Name: MainConversationCreateTaskToolName,
		Description: "Create a durable Task only after checking the complete current candidate snapshot. " +
			"Provide the candidate tool call ID and snapshot it returned. Choose whether work is independent; " +
			"if the candidate set changes, inspect it again. " +
			"Provide a concrete objective and completion conditions. The Task waits for a safe handoff.",
		Parameters: json.RawMessage(mainConversationCreateTaskParameters), Strict: true}, RequiredScope: identity.ScopeTaskSubmit,
		WriteScope: AgentToolWriteScopeControl}
}

// ParseMainConversationCreateTaskCommand parses the model-issued arguments
// again at the storage boundary; callers cannot replace their contents.
func ParseMainConversationCreateTaskCommand(claim ConversationRouteClaim, call ModelToolCall) (ConversationTaskHandoffCommand, error) {
	if call.Name != MainConversationCreateTaskToolName || !ValidDSHModelToolCallID(call.CallID) {
		return ConversationTaskHandoffCommand{}, domain.InvalidArgument("tool_call", "Task creation call is invalid")
	}
	var value mainConversationCreateTaskArguments
	if decodeStrictRuntimeResult([]byte(call.Arguments), &value) != nil ||
		!strings.HasPrefix(value.SnapshotID, "cands_") || len(value.SnapshotID) != len("cands_")+32 ||
		!ValidDSHModelToolCallID(value.CandidateCallID) || value.CandidateCallID == call.CallID ||
		!ValidConversationRouteTaskTitle(value.Title) || !ValidConversationRouteAcceptancePlan(value.DoneWhen) ||
		value.Objective != strings.TrimSpace(value.Objective) || value.Objective == "" ||
		len(value.Objective) > 32768 || !utf8.ValidString(value.Objective) || strings.ContainsRune(value.Objective, '\x00') ||
		!ValidConversationRouteFileDeliveryIntent(ConversationRouteNew, value.FileDeliveryIntent) ||
		len(value.DependencyTaskIDs) > MaxConversationRouteDependencies {
		return ConversationTaskHandoffCommand{}, domain.InvalidArgument("tool_call.arguments", "Task creation arguments are invalid")
	}
	seen := make(map[string]struct{}, len(value.DependencyTaskIDs))
	for _, id := range value.DependencyTaskIDs {
		if !domain.ValidTaskID(id) {
			return ConversationTaskHandoffCommand{}, domain.InvalidArgument("tool_call.arguments", "Task dependency is invalid")
		}
		if _, exists := seen[id]; exists {
			return ConversationTaskHandoffCommand{}, domain.InvalidArgument("tool_call.arguments", "Task dependency is repeated")
		}
		seen[id] = struct{}{}
	}
	return ConversationTaskHandoffCommand{Claim: claim, Call: call, SnapshotID: value.SnapshotID, CandidateCallID: value.CandidateCallID,
		Title: value.Title, Objective: value.Objective, DoneWhen: value.DoneWhen,
		FileDeliveryIntent: value.FileDeliveryIntent, DependencyTaskIDs: append([]string(nil), value.DependencyTaskIDs...)}, nil
}

func conversationTaskHandoffToolResult(value ConversationTaskHandoffResult) (AgentToolResult, error) {
	if !domain.ValidTaskID(value.TaskID) || value.Status != "waiting" {
		return AgentToolResult{}, errors.New("Task handoff result is invalid")
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return AgentToolResult{}, err
	}
	return AgentToolResult{Status: AgentToolSucceeded, Output: string(encoded)}, nil
}

func (*MainConversationCreateTask) failure(err error) (AgentToolResult, error) {
	switch domain.CodeOf(err) {
	case domain.CodeConflict, domain.CodeIdempotencyConflict:
		return AgentToolResult{Status: AgentToolFailed, Output: "Task candidates or permissions changed. Check the current work again before deciding."}, nil
	case domain.CodeInvalidArgument:
		return AgentToolResult{Status: AgentToolFailed, Output: "The Task request is incomplete or invalid. Correct it before trying again."}, nil
	case domain.CodeForbidden, domain.CodeUnauthenticated, domain.CodeNotFound:
		return AgentToolResult{Status: AgentToolFailed, Output: "The Task cannot be created with the current authorization."}, nil
	default:
		return AgentToolResult{}, err
	}
}

func (tool *MainConversationCreateTask) Execute(ctx context.Context, claim ConversationRouteClaim, call ModelToolCall) (AgentToolResult, error) {
	command, err := ParseMainConversationCreateTaskCommand(claim, call)
	if err != nil {
		return tool.failure(err)
	}
	result, err := tool.store.CreateConversationTaskHandoff(ctx, command)
	if err != nil {
		return tool.failure(err)
	}
	return conversationTaskHandoffToolResult(result)
}

// Recover reads the original committed handoff by call identity; it never
// creates a second Task after a crash between commit and tool settlement.
func (tool *MainConversationCreateTask) Recover(ctx context.Context, claim ConversationRouteClaim, call ModelToolCall) (AgentToolResult, bool, error) {
	command, err := ParseMainConversationCreateTaskCommand(claim, call)
	if err != nil {
		return AgentToolResult{}, false, err
	}
	result, found, err := tool.store.RecoverConversationTaskHandoff(ctx, command)
	if err != nil || !found {
		return AgentToolResult{}, found, err
	}
	output, err := conversationTaskHandoffToolResult(result)
	return output, err == nil, err
}
