package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

// DefaultMaxSubagentDepth allows root → coordinator → worker delegation.
// Depth counts delegation hops from the root, which has depth zero.
const DefaultMaxSubagentDepth = 2

// AgentChildSessionMaxPerParentLimit bounds caller-selected sibling limits. A
// zero MaxChildren retains the task-wide default enforced by the store.
const AgentChildSessionMaxPerParentLimit = 16

// Agent child summaries follow OpenClaw's 16,000 UTF-16 code-unit persisted
// summary default. The byte ceiling is a transport/storage guard, not a token
// budget; the complete child result is persisted separately.
const (
	AgentChildSummaryMaxUTF16Units = 16_000
	AgentChildSummaryMaxBytes      = 64 << 10
)

func ValidAgentChildSummary(summary string) bool {
	return utf8.ValidString(summary) && len(summary) <= AgentChildSummaryMaxBytes &&
		len(utf16.Encode([]rune(summary))) <= AgentChildSummaryMaxUTF16Units
}

type AgentChildSession struct {
	TaskID                        string
	TaskRevision                  int64
	SessionID                     string
	ParentSessionID               string
	SpawnKey                      string
	DisplayName                   string
	Step                          task.Step
	CheckpointThrough             int64
	RootCheckpointThroughSequence int64
	CheckpointDigest              []byte
	ResultBytes                   int64
	ResultSHA256                  []byte
	AllowedTools                  []string
	Background                    bool
	CancelRequested               bool
}

// AgentToolResourceClaim is a server-derived exclusive-write scope held from
// tool admission until its durable outcome is known. File paths are represented
// by a hash so claim records never persist user-supplied paths or file content.
type AgentToolResourceClaim struct {
	Kind              string
	ResourceID        string
	SubresourceSHA256 string
}

const AgentToolResourceClaimMaxPerCall = 64

// CanonicalAgentToolResourceClaims validates, sorts, and de-duplicates claims
// before persistence. A nil slice has a distinct meaning to callers: unknown
// tools must be treated as Task-wide writers by the Store.
func CanonicalAgentToolResourceClaims(taskID string, claims []AgentToolResourceClaim) ([]AgentToolResourceClaim, error) {
	if !domain.ValidTaskID(taskID) || len(claims) > AgentToolResourceClaimMaxPerCall {
		return nil, domain.InvalidArgument("resource_claims", "tool resource claims are invalid")
	}
	if claims == nil {
		return nil, nil
	}
	values := make([]AgentToolResourceClaim, len(claims))
	copy(values, claims)
	for _, claim := range values {
		valid := false
		switch claim.Kind {
		case "task":
			valid = claim.ResourceID == taskID && claim.SubresourceSHA256 == ""
		case "workspace":
			valid = domain.ValidWorkspaceID(claim.ResourceID) && claim.SubresourceSHA256 == ""
		case "workspace_path":
			valid = domain.ValidWorkspaceID(claim.ResourceID) && validResourceClaimDigest(claim.SubresourceSHA256)
		case "host":
			valid = domain.ValidHostID(claim.ResourceID) && claim.SubresourceSHA256 == ""
		case "device":
			valid = domain.ValidClientInstallationID(claim.ResourceID) && claim.SubresourceSHA256 == ""
		case "connector":
			valid = domain.ValidMCPConnectorID(claim.ResourceID) && claim.SubresourceSHA256 == ""
		}
		if !valid {
			return nil, domain.InvalidArgument("resource_claims", "tool resource claim is invalid")
		}
	}
	sort.Slice(values, func(i, j int) bool {
		if values[i].Kind != values[j].Kind {
			return values[i].Kind < values[j].Kind
		}
		if values[i].ResourceID != values[j].ResourceID {
			return values[i].ResourceID < values[j].ResourceID
		}
		return values[i].SubresourceSHA256 < values[j].SubresourceSHA256
	})
	result := values[:0]
	for _, value := range values {
		if len(result) == 0 || result[len(result)-1] != value {
			result = append(result, value)
		}
	}
	return result, nil
}

func validResourceClaimDigest(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && hex.EncodeToString(decoded) == value
}

// AgentToolResourceClaimsConflict reports whether two exclusive scopes refer
// to the same writable resource. Task-wide and Workspace-wide claims overlap
// all narrower scopes in their respective boundary.
func AgentToolResourceClaimsConflict(left, right AgentToolResourceClaim) bool {
	if left.Kind == "task" || right.Kind == "task" {
		return left.Kind == "task" && right.Kind == "task" && left.ResourceID == right.ResourceID ||
			left.Kind == "task" || right.Kind == "task"
	}
	if left.Kind == "workspace" && (right.Kind == "workspace" || right.Kind == "workspace_path") {
		return left.ResourceID == right.ResourceID
	}
	if right.Kind == "workspace" && left.Kind == "workspace_path" {
		return left.ResourceID == right.ResourceID
	}
	return left.Kind == right.Kind && left.ResourceID == right.ResourceID &&
		(left.SubresourceSHA256 == "" || right.SubresourceSHA256 == "" || left.SubresourceSHA256 == right.SubresourceSHA256)
}

// AgentToolDefinitionResourceClaims derives write scopes only from a server
// owned tool definition and its validated arguments. Unknown definitions fail
// closed to a Task-wide claim. It never trusts a child Agent's claimed scope.
func AgentToolDefinitionResourceClaims(value task.Task, definition AgentToolDefinition, rawArguments []byte) ([]AgentToolResourceClaim, error) {
	taskClaim := func() []AgentToolResourceClaim {
		return []AgentToolResourceClaim{{Kind: "task", ResourceID: value.ID}}
	}
	if !domain.ValidTaskID(value.ID) {
		return nil, domain.InvalidArgument("resource_claims", "Task identity is invalid")
	}
	if definition.MCPConnectorID != "" && definition.WriteScope != AgentToolWriteScopeReadOnly {
		if domain.ValidMCPConnectorID(definition.MCPConnectorID) {
			return []AgentToolResourceClaim{{Kind: "connector", ResourceID: definition.MCPConnectorID}}, nil
		}
		return taskClaim(), nil
	}
	switch definition.WriteScope {
	case AgentToolWriteScopeReadOnly, AgentToolWriteScopeControl:
		return []AgentToolResourceClaim{}, nil
	case AgentToolWriteScopeWorkspace, AgentToolWriteScopeWorkspaceFile:
		workspaceID := value.WorkspaceID
		if !domain.ValidWorkspaceID(workspaceID) {
			return taskClaim(), nil
		}
		var workspaceArgument struct {
			WorkspaceID string `json:"workspace_id"`
		}
		if json.Unmarshal(rawArguments, &workspaceArgument) != nil ||
			workspaceArgument.WorkspaceID != "" && workspaceArgument.WorkspaceID != workspaceID {
			return taskClaim(), nil
		}
		if definition.WriteScope == AgentToolWriteScopeWorkspace {
			return []AgentToolResourceClaim{{Kind: "workspace", ResourceID: workspaceID}}, nil
		}
		var arguments struct {
			Path       string `json:"path"`
			Workspace  string `json:"workspace_id"`
			Operations []struct {
				Path string `json:"path"`
			} `json:"operations"`
		}
		if json.Unmarshal(rawArguments, &arguments) != nil || arguments.Workspace != "" && arguments.Workspace != workspaceID {
			return taskClaim(), nil
		}
		paths := make([]string, 0, len(arguments.Operations)+1)
		if arguments.Path != "" {
			paths = append(paths, arguments.Path)
		}
		for _, operation := range arguments.Operations {
			paths = append(paths, operation.Path)
		}
		if len(paths) == 0 || len(paths) > AgentToolResourceClaimMaxPerCall {
			return taskClaim(), nil
		}
		claims := make([]AgentToolResourceClaim, 0, len(paths))
		for _, rawPath := range paths {
			if !utf8.ValidString(rawPath) || rawPath == "" || strings.ContainsRune(rawPath, '\x00') ||
				strings.Contains(rawPath, "\\") || path.IsAbs(rawPath) {
				return taskClaim(), nil
			}
			cleanPath := path.Clean(rawPath)
			if cleanPath == "." || cleanPath == ".." || strings.HasPrefix(cleanPath, "../") {
				return taskClaim(), nil
			}
			digest := sha256.Sum256([]byte(cleanPath))
			claims = append(claims, AgentToolResourceClaim{Kind: "workspace_path", ResourceID: workspaceID,
				SubresourceSHA256: hex.EncodeToString(digest[:])})
		}
		canonical, err := CanonicalAgentToolResourceClaims(value.ID, claims)
		if err != nil {
			return taskClaim(), nil
		}
		return canonical, nil
	case AgentToolWriteScopeHost:
		if domain.ValidHostID(value.HostID) {
			return []AgentToolResourceClaim{{Kind: "host", ResourceID: value.HostID}}, nil
		}
		return taskClaim(), nil
	case AgentToolWriteScopeDevice:
		if domain.ValidClientInstallationID(definition.ResourceID) {
			return []AgentToolResourceClaim{{Kind: "device", ResourceID: definition.ResourceID}}, nil
		}
		return taskClaim(), nil
	case AgentToolWriteScopeConnector:
		if domain.ValidMCPConnectorID(definition.ResourceID) {
			return []AgentToolResourceClaim{{Kind: "connector", ResourceID: definition.ResourceID}}, nil
		}
		return taskClaim(), nil
	default:
		return taskClaim(), nil
	}
}

type AgentChildSessionCreate struct {
	Fence                         AgentInstanceFence
	ParentSessionID               string
	SpawnKey                      string
	RequestHash                   []byte
	PlanStepID                    string
	PlanRevision                  int64
	StepID                        string
	SessionID                     string
	RootCheckpointThroughSequence int64
	Title                         string
	Summary                       string
	AllowedTools                  []string
	Background                    bool
	MaxChildren                   int
}

type AgentChildSessionStore interface {
	CreateAgentChildSession(context.Context, AgentChildSessionCreate) (AgentChildSession, bool, error)
	GetAgentChildSession(context.Context, AgentInstanceFence, string, string) (AgentChildSession, error)
	ListAgentChildSessions(context.Context, AgentInstanceFence, string) ([]AgentChildSession, error)
	RequestAgentChildSessionCancel(context.Context, AgentInstanceFence, string, string, string) (AgentChildSession, bool, error)
	SettleAgentChildSession(context.Context, AgentInstanceFence, string, string, task.StepStatus, int64, []byte, string, bool, int64, []byte) (AgentChildSession, bool, error)
}

type AgentChildSessionMessageStatus string

const (
	AgentChildSessionMessagePending    AgentChildSessionMessageStatus = "pending"
	AgentChildSessionMessageDelivering AgentChildSessionMessageStatus = "delivering"
	AgentChildSessionMessageApplied    AgentChildSessionMessageStatus = "applied"
	AgentChildSessionMessageUnknown    AgentChildSessionMessageStatus = "unknown"
)

const AgentChildSessionMessageMaxBytes = 32 << 10

// AgentChildSessionMessage is a durable, explicitly addressed supplement for
// one child session. Content is decrypted only after the Store returns a row
// whose task revision and authorization still match the active Task.
type AgentChildSessionMessage struct {
	TaskID               string
	TaskRevision         int64
	OwnerID              string
	ConversationID       string
	AgentInstanceID      string
	AgentGeneration      int64
	AuthorizationVersion int64
	ParentSessionID      string
	ChildSessionID       string
	OperationKey         string
	MessageID            string
	Content              string
	ContentSHA256        []byte
	Status               AgentChildSessionMessageStatus
	ClaimAgentGeneration int64
	ClaimLeaseVersion    int64
	CheckpointSequence   int64
	CheckpointThrough    int64
	CheckpointDigest     []byte
}

// StoredAgentChildSessionMessage keeps message text encrypted at rest.
type StoredAgentChildSessionMessage struct {
	TaskID               string
	TaskRevision         int64
	OwnerID              string
	ConversationID       string
	AgentInstanceID      string
	AgentGeneration      int64
	AuthorizationVersion int64
	ParentSessionID      string
	ChildSessionID       string
	OperationKey         string
	MessageID            string
	Ciphertext           []byte
	ContentSHA256        []byte
	Status               AgentChildSessionMessageStatus
	ClaimAgentGeneration int64
	ClaimLeaseVersion    int64
	CheckpointSequence   int64
	CheckpointThrough    int64
	CheckpointDigest     []byte
}

type AgentChildSessionMessageStore interface {
	CreateAgentChildSessionMessage(context.Context, AgentInstanceFence, StoredAgentChildSessionMessage) (StoredAgentChildSessionMessage, bool, error)
	ListAgentChildSessionMessages(context.Context, AgentInstanceFence, string) ([]StoredAgentChildSessionMessage, error)
	ClaimAgentChildSessionMessage(context.Context, AgentInstanceFence, string, string, string) (StoredAgentChildSessionMessage, bool, error)
	SettleAgentChildSessionMessage(context.Context, AgentInstanceFence, string, string, string, string, []byte,
		AgentChildSessionMessageStatus, int64, int64, []byte) (StoredAgentChildSessionMessage, bool, error)
}

type AgentChildSessionMessageCommand struct {
	Fence           AgentInstanceFence
	TaskRevision    int64
	ConversationID  string
	ParentSessionID string
	ChildSessionID  string
	CallID          string
	Content         string
}

type AgentChildSessionMessageSettlement struct {
	Fence              AgentInstanceFence
	ParentSessionID    string
	ChildSessionID     string
	OperationKey       string
	MessageID          string
	ContentSHA256      []byte
	Status             AgentChildSessionMessageStatus
	CheckpointSequence int64
	CheckpointThrough  int64
	CheckpointDigest   []byte
}

type AgentChildSessionCommand struct {
	Fence                         AgentInstanceFence
	ParentSessionID               string
	SpawnKey                      string
	PlanStepID                    string
	PlanRevision                  int64
	RootCheckpointThroughSequence int64
	Arguments                     []byte
	Title                         string
	Summary                       string
	AllowedTools                  []string
	Background                    bool
	MaxChildren                   int
}

type AgentChildSessionCancelCommand struct {
	Fence          AgentInstanceFence
	ActorSessionID string
	SessionID      string
	CallID         string
}

type AgentChildSessionSettleCommand struct {
	Fence             AgentInstanceFence
	ActorSessionID    string
	SessionID         string
	Status            task.StepStatus
	CheckpointThrough int64
	CheckpointDigest  []byte
	Summary           string
	SummaryTruncated  bool
	ResultBytes       int64
	ResultSHA256      []byte
}

type AgentChildSessionService struct {
	store       AgentChildSessionStore
	messageMu   sync.RWMutex
	messageSeal *Sealer
}

func NewAgentChildSessionService(store AgentChildSessionStore) (*AgentChildSessionService, error) {
	if store == nil {
		return nil, domain.InvalidArgument("dependencies", "child session store is required")
	}
	return &AgentChildSessionService{store: store}, nil
}

// SetMessageSealer installs the existing application data sealer used for
// durable child message contents. It may be set once during Worker assembly.
func (s *AgentChildSessionService) SetMessageSealer(sealer *Sealer) error {
	if s == nil || sealer == nil {
		return domain.NewError(domain.CodeInvalidArgument, "child message sealer is required")
	}
	s.messageMu.Lock()
	defer s.messageMu.Unlock()
	if s.messageSeal != nil && s.messageSeal != sealer {
		return domain.NewError(domain.CodeInvalidState, "child message sealer is already configured")
	}
	s.messageSeal = sealer
	return nil
}

func (s *AgentChildSessionService) childMessageSealer() (*Sealer, error) {
	s.messageMu.RLock()
	defer s.messageMu.RUnlock()
	if s.messageSeal == nil {
		return nil, domain.NewError(domain.CodeInvalidState, "child message sealer is unavailable")
	}
	return s.messageSeal, nil
}

func validAgentChildSessionMessageIdentity(fence AgentInstanceFence, actorSessionID, childSessionID string) bool {
	return fence.Validate() == nil && agentCheckpointIDPattern.MatchString(actorSessionID) &&
		agentCheckpointIDPattern.MatchString(childSessionID) && actorSessionID != childSessionID
}

func agentChildSessionMessageAAD(value StoredAgentChildSessionMessage) []byte {
	return []byte(fmt.Sprintf("morde-agent-child-message-v1\n%s\n%d\n%s\n%s\n%s\n%d\n%d\n%s\n%s\n%s\n%s\n%x",
		value.TaskID, value.TaskRevision, value.OwnerID, value.ConversationID, value.AgentInstanceID,
		value.AgentGeneration, value.AuthorizationVersion, value.ParentSessionID, value.ChildSessionID,
		value.OperationKey, value.MessageID, value.ContentSHA256))
}

func (s *AgentChildSessionService) openChildMessage(value StoredAgentChildSessionMessage) (AgentChildSessionMessage, error) {
	sealer, err := s.childMessageSealer()
	if err != nil {
		return AgentChildSessionMessage{}, err
	}
	plain, err := sealer.openWithAAD(value.Ciphertext, agentChildSessionMessageAAD(value))
	if err != nil {
		return AgentChildSessionMessage{}, domain.NewError(domain.CodeInvalidState, "child message ciphertext is unavailable")
	}
	digest := sha256.Sum256(plain)
	if !bytes.Equal(digest[:], value.ContentSHA256) || !utf8.Valid(plain) || strings.ContainsRune(string(plain), '\x00') {
		return AgentChildSessionMessage{}, domain.NewError(domain.CodeInvalidState, "child message ciphertext does not match its receipt")
	}
	return AgentChildSessionMessage{TaskID: value.TaskID, TaskRevision: value.TaskRevision, OwnerID: value.OwnerID,
		ConversationID: value.ConversationID, AgentInstanceID: value.AgentInstanceID, AgentGeneration: value.AgentGeneration,
		AuthorizationVersion: value.AuthorizationVersion, ParentSessionID: value.ParentSessionID,
		ChildSessionID: value.ChildSessionID, OperationKey: value.OperationKey, MessageID: value.MessageID,
		Content: string(plain), ContentSHA256: append([]byte(nil), value.ContentSHA256...), Status: value.Status,
		ClaimAgentGeneration: value.ClaimAgentGeneration, ClaimLeaseVersion: value.ClaimLeaseVersion,
		CheckpointSequence: value.CheckpointSequence, CheckpointThrough: value.CheckpointThrough,
		CheckpointDigest: append([]byte(nil), value.CheckpointDigest...)}, nil
}

func (s *AgentChildSessionService) CreateMessage(ctx context.Context, command AgentChildSessionMessageCommand) (AgentChildSessionMessage, bool, error) {
	if command.Fence.Validate() != nil || command.TaskRevision < 0 || !domain.ValidConversationID(command.ConversationID) ||
		!validAgentChildSessionMessageIdentity(command.Fence, command.ParentSessionID, command.ChildSessionID) ||
		!agentCheckpointIDPattern.MatchString(command.CallID) || !utf8.ValidString(command.Content) ||
		strings.TrimSpace(command.Content) == "" || strings.ContainsRune(command.Content, '\x00') ||
		len(command.Content) > AgentChildSessionMessageMaxBytes {
		return AgentChildSessionMessage{}, false, domain.InvalidArgument("child_message", "child message fields are invalid")
	}
	store, ok := s.store.(AgentChildSessionMessageStore)
	if !ok {
		return AgentChildSessionMessage{}, false, domain.NewError(domain.CodeInvalidState, "child message storage is unavailable")
	}
	sealer, err := s.childMessageSealer()
	if err != nil {
		return AgentChildSessionMessage{}, false, err
	}
	messageID, err := domain.NewMessageID()
	if err != nil {
		return AgentChildSessionMessage{}, false, fmt.Errorf("generate child message id: %w", err)
	}
	content := []byte(command.Content)
	digest := sha256.Sum256(content)
	value := StoredAgentChildSessionMessage{TaskID: command.Fence.TaskID, TaskRevision: command.TaskRevision,
		OwnerID: command.Fence.OwnerID, ConversationID: command.ConversationID, AgentInstanceID: command.Fence.AgentInstanceID,
		AgentGeneration: command.Fence.AgentGeneration, AuthorizationVersion: command.Fence.AuthorizationVersion,
		ParentSessionID: command.ParentSessionID, ChildSessionID: command.ChildSessionID,
		OperationKey: AgentOperationKey(AgentSessionToolCallID(command.Fence.TaskID, command.ParentSessionID, command.CallID)),
		MessageID:    messageID, ContentSHA256: digest[:], Status: AgentChildSessionMessagePending,
		CheckpointSequence: -1, CheckpointThrough: -1}
	ciphertext, err := sealer.sealWithAAD(content, agentChildSessionMessageAAD(value))
	if err != nil {
		return AgentChildSessionMessage{}, false, fmt.Errorf("seal child message: %w", err)
	}
	value.Ciphertext = ciphertext
	stored, replayed, err := store.CreateAgentChildSessionMessage(ctx, command.Fence, value)
	if err != nil {
		return AgentChildSessionMessage{}, false, err
	}
	result, err := s.openChildMessage(stored)
	if err != nil {
		return AgentChildSessionMessage{}, false, err
	}
	if result.TaskID != command.Fence.TaskID || result.OwnerID != command.Fence.OwnerID ||
		result.ConversationID != command.ConversationID || result.TaskRevision != command.TaskRevision ||
		result.AgentInstanceID != command.Fence.AgentInstanceID || result.AuthorizationVersion != command.Fence.AuthorizationVersion ||
		result.ParentSessionID != command.ParentSessionID || result.ChildSessionID != command.ChildSessionID ||
		result.Content != command.Content || !bytes.Equal(result.ContentSHA256, digest[:]) {
		return AgentChildSessionMessage{}, false, domain.NewError(domain.CodeIdempotencyConflict, "child message identity was reused with different content")
	}
	return result, replayed, nil
}

func (s *AgentChildSessionService) ListMessages(ctx context.Context, fence AgentInstanceFence, actorSessionID string) ([]AgentChildSessionMessage, error) {
	if fence.Validate() != nil || !agentCheckpointIDPattern.MatchString(actorSessionID) {
		return nil, domain.InvalidArgument("child_message", "child message list identity is invalid")
	}
	store, ok := s.store.(AgentChildSessionMessageStore)
	if !ok {
		return nil, domain.NewError(domain.CodeInvalidState, "child message storage is unavailable")
	}
	stored, err := store.ListAgentChildSessionMessages(ctx, fence, actorSessionID)
	if err != nil {
		return nil, err
	}
	result := make([]AgentChildSessionMessage, 0, len(stored))
	for _, value := range stored {
		if value.Status != AgentChildSessionMessagePending && value.Status != AgentChildSessionMessageDelivering {
			continue
		}
		message, err := s.openChildMessage(value)
		if err != nil {
			return nil, err
		}
		result = append(result, message)
	}
	return result, nil
}

func (s *AgentChildSessionService) ClaimMessage(ctx context.Context, fence AgentInstanceFence, actorSessionID, childSessionID, operationKey string) (AgentChildSessionMessage, bool, error) {
	if !validAgentChildSessionMessageIdentity(fence, actorSessionID, childSessionID) || len(operationKey) < 1 || len(operationKey) > 512 {
		return AgentChildSessionMessage{}, false, domain.InvalidArgument("child_message", "child message claim identity is invalid")
	}
	store, ok := s.store.(AgentChildSessionMessageStore)
	if !ok {
		return AgentChildSessionMessage{}, false, domain.NewError(domain.CodeInvalidState, "child message storage is unavailable")
	}
	stored, replayed, err := store.ClaimAgentChildSessionMessage(ctx, fence, actorSessionID, childSessionID, operationKey)
	if err != nil {
		return AgentChildSessionMessage{}, false, err
	}
	result, err := s.openChildMessage(stored)
	return result, replayed, err
}

func (s *AgentChildSessionService) SettleMessage(ctx context.Context, command AgentChildSessionMessageSettlement) (AgentChildSessionMessage, bool, error) {
	if !validAgentChildSessionMessageIdentity(command.Fence, command.ParentSessionID, command.ChildSessionID) ||
		len(command.OperationKey) < 1 || len(command.OperationKey) > 512 || !domain.ValidMessageID(command.MessageID) ||
		len(command.ContentSHA256) != sha256.Size ||
		(command.Status != AgentChildSessionMessageApplied && command.Status != AgentChildSessionMessageUnknown) ||
		(command.Status == AgentChildSessionMessageApplied && (command.CheckpointSequence < 0 || command.CheckpointThrough < command.CheckpointSequence ||
			len(command.CheckpointDigest) != sha256.Size)) ||
		(command.Status == AgentChildSessionMessageUnknown && (command.CheckpointSequence != -1 || command.CheckpointThrough != -1 || len(command.CheckpointDigest) != 0)) {
		return AgentChildSessionMessage{}, false, domain.InvalidArgument("child_message", "child message settlement is invalid")
	}
	store, ok := s.store.(AgentChildSessionMessageStore)
	if !ok {
		return AgentChildSessionMessage{}, false, domain.NewError(domain.CodeInvalidState, "child message storage is unavailable")
	}
	stored, replayed, err := store.SettleAgentChildSessionMessage(ctx, command.Fence, command.ParentSessionID, command.ChildSessionID,
		command.OperationKey, command.MessageID, command.ContentSHA256, command.Status, command.CheckpointSequence,
		command.CheckpointThrough, command.CheckpointDigest)
	if err != nil {
		return AgentChildSessionMessage{}, false, err
	}
	result, err := s.openChildMessage(stored)
	return result, replayed, err
}

func (s *AgentChildSessionService) Create(ctx context.Context, command AgentChildSessionCommand) (AgentChildSession, bool, error) {
	var arguments map[string]json.RawMessage
	argumentsValid := len(command.Arguments) > 0 && len(command.Arguments) <= 64*1024 &&
		json.Unmarshal(command.Arguments, &arguments) == nil && arguments != nil
	if err := command.Fence.Validate(); err != nil ||
		!agentCheckpointIDPattern.MatchString(command.ParentSessionID) ||
		!agentCheckpointIDPattern.MatchString(command.SpawnKey) ||
		!validAgentChildPlanStepSelection(command.PlanStepID, command.PlanRevision) ||
		command.RootCheckpointThroughSequence < -1 ||
		len(command.Arguments) == 0 || len(command.Arguments) > 64*1024 || !argumentsValid ||
		invalidCheckpointLabel(strings.TrimSpace(command.Title), 120) || !ValidAgentChildSummary(command.Summary) ||
		!validAgentChildToolNames(command.AllowedTools) || command.MaxChildren < 0 ||
		command.MaxChildren > AgentChildSessionMaxPerParentLimit {
		return AgentChildSession{}, false, domain.InvalidArgument("child_session", "child session fields are invalid")
	}
	allowedTools := append([]string{}, command.AllowedTools...)
	sort.Strings(allowedTools)
	stepID, err := domain.NewStepID()
	if err != nil {
		return AgentChildSession{}, false, fmt.Errorf("generate child TaskStep id: %w", err)
	}
	requestHash := sha256.Sum256(command.Arguments)
	if command.PlanStepID != "" {
		requestIdentity, err := json.Marshal(struct {
			Arguments    json.RawMessage `json:"arguments"`
			PlanStepID   string          `json:"morde_plan_step_id"`
			PlanRevision int64           `json:"morde_plan_revision"`
		}{Arguments: append(json.RawMessage(nil), command.Arguments...), PlanStepID: command.PlanStepID,
			PlanRevision: command.PlanRevision})
		if err != nil {
			return AgentChildSession{}, false, fmt.Errorf("encode child plan binding request identity: %w", err)
		}
		requestHash = sha256.Sum256(requestIdentity)
	}
	return s.store.CreateAgentChildSession(ctx, AgentChildSessionCreate{
		Fence: command.Fence, ParentSessionID: command.ParentSessionID, SpawnKey: command.SpawnKey,
		RequestHash: requestHash[:], PlanStepID: command.PlanStepID, PlanRevision: command.PlanRevision,
		StepID: stepID, SessionID: "child_" + stepID,
		RootCheckpointThroughSequence: command.RootCheckpointThroughSequence,
		Title:                         strings.TrimSpace(command.Title), Summary: strings.TrimSpace(command.Summary), AllowedTools: allowedTools,
		Background: command.Background, MaxChildren: command.MaxChildren,
	})
}

func validAgentChildPlanStepSelection(stepID string, planRevision int64) bool {
	if stepID == "" {
		return planRevision == 0
	}
	if planRevision < 1 || len(stepID) > 40 {
		return false
	}
	for index, char := range stepID {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') ||
			(index > 0 && (char == '-' || char == '_')) {
			continue
		}
		return false
	}
	return true
}

func (s *AgentChildSessionService) List(ctx context.Context, fence AgentInstanceFence, actorSessionID string) ([]AgentChildSession, error) {
	if err := fence.Validate(); err != nil || !agentCheckpointIDPattern.MatchString(actorSessionID) {
		return nil, domain.InvalidArgument("child_session", "child session actor is invalid")
	}
	return s.store.ListAgentChildSessions(ctx, fence, actorSessionID)
}

func (s *AgentChildSessionService) RequestCancel(ctx context.Context, command AgentChildSessionCancelCommand) (AgentChildSession, bool, error) {
	if err := command.Fence.Validate(); err != nil || !agentCheckpointIDPattern.MatchString(command.ActorSessionID) ||
		!agentCheckpointIDPattern.MatchString(command.SessionID) || command.SessionID == command.Fence.AgentSessionID ||
		command.SessionID == command.ActorSessionID || command.CallID != "" && !agentCheckpointIDPattern.MatchString(command.CallID) {
		return AgentChildSession{}, false, domain.InvalidArgument("child_session", "background job cancellation is invalid")
	}
	callID := command.CallID
	if callID == "" {
		callID = "dsh_job_cancel:" + command.SessionID
	}
	if command.ActorSessionID != command.Fence.AgentSessionID {
		callID = AgentSessionToolCallID(command.Fence.TaskID, command.ActorSessionID, callID)
	}
	return s.store.RequestAgentChildSessionCancel(ctx, command.Fence, command.ActorSessionID, command.SessionID, AgentOperationKey(callID))
}

// AgentSessionToolCallID binds a child session's tool call identity to its Task.
func AgentSessionToolCallID(taskID, sessionID, callID string) string {
	digest := sha256.Sum256([]byte("morde-dsh-tool-v1\n" + taskID + "\n" + sessionID + "\n" + callID))
	return "dsh_" + hex.EncodeToString(digest[:])
}

func validAgentChildToolNames(names []string) bool {
	if len(names) > 64 {
		return false
	}
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if !agentCheckpointIDPattern.MatchString(name) {
			return false
		}
		if _, exists := seen[name]; exists {
			return false
		}
		seen[name] = struct{}{}
	}
	return true
}

func (s *AgentChildSessionService) Get(ctx context.Context, fence AgentInstanceFence, actorSessionID, sessionID string) (AgentChildSession, error) {
	if err := fence.Validate(); err != nil || !agentCheckpointIDPattern.MatchString(actorSessionID) ||
		!agentCheckpointIDPattern.MatchString(sessionID) || sessionID == fence.AgentSessionID || actorSessionID == sessionID {
		return AgentChildSession{}, domain.InvalidArgument("child_session", "child session identity is invalid")
	}
	return s.store.GetAgentChildSession(ctx, fence, actorSessionID, sessionID)
}

func (s *AgentChildSessionService) Settle(ctx context.Context, command AgentChildSessionSettleCommand) (AgentChildSession, bool, error) {
	if err := command.Fence.Validate(); err != nil || !agentCheckpointIDPattern.MatchString(command.ActorSessionID) ||
		!agentCheckpointIDPattern.MatchString(command.SessionID) || command.SessionID == command.Fence.AgentSessionID ||
		command.ActorSessionID == command.SessionID || command.CheckpointThrough < -1 || command.CheckpointThrough > 1<<53-1 ||
		(command.CheckpointThrough == -1 && len(command.CheckpointDigest) != 0) ||
		(command.CheckpointThrough >= 0 && len(command.CheckpointDigest) != sha256.Size) ||
		(command.Status == task.StepSucceeded && command.CheckpointThrough < 0) ||
		(command.Status != task.StepSucceeded && command.Status != task.StepFailed && command.Status != task.StepUnknown) ||
		!ValidAgentChildSummary(command.Summary) || command.ResultBytes < 0 ||
		command.ResultBytes > 1<<20 || (command.ResultBytes == 0) != (len(command.ResultSHA256) == 0) ||
		(command.ResultBytes > 0 && len(command.ResultSHA256) != sha256.Size) ||
		(command.Status == task.StepSucceeded && command.ResultBytes == 0) {
		return AgentChildSession{}, false, domain.InvalidArgument("child_session", "child session settlement is invalid")
	}
	return s.store.SettleAgentChildSession(ctx, command.Fence, command.ActorSessionID, command.SessionID,
		command.Status, command.CheckpointThrough, command.CheckpointDigest, strings.TrimSpace(command.Summary),
		command.SummaryTruncated, command.ResultBytes, command.ResultSHA256)
}
