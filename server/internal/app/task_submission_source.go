package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"morde/server/internal/domain"
	"morde/server/internal/domain/eventtrigger"
	"morde/server/internal/domain/task"
	"morde/server/internal/runtimeclient"
)

var taskSubmissionSourceResourceFields = map[string]string{
	"account_id": "account", "application_id": "application", "attachment_id": "attachment",
	"connector_id": "connector", "goal_id": "goal", "host_id": "host", "initiator_id": "account",
	"installation_id": "installation", "member_id": "member", "mcp_connector_id": "connector",
	"monitor_id": "monitor", "project_id": "project", "resource_id": "resource", "root_id": "workspace",
	"schedule_id": "schedule", "secret_id": "vault_secret", "skill_id": "skill", "target_conversation_id": "conversation",
	"target_host_id": "host", "target_workspace_id": "workspace", "trigger_id": "event_trigger",
	"user_id": "account", "workspace_id": "workspace", "workspace_owner_id": "account",
}

// EventTriggerTaskSubmissionSource is the only source kind currently backed by
// the Task submission source ledger.
const EventTriggerTaskSubmissionSource = "event_trigger"

// IdempotencyKey returns the stable Task submit key for this source receipt.
func (source TaskSubmissionSource) IdempotencyKey() string {
	if source.Kind != EventTriggerTaskSubmissionSource || !eventtrigger.ValidID(source.SourceID) ||
		!domain.ValidOperationID(source.ReceiptID) {
		return ""
	}
	return "event_trigger." + source.SourceID + "." + source.ReceiptID
}

// Validate binds the source occurrence to the exact Task target and canonical
// submit request. The stored allowlists are policy evidence, not execution
// authority.
func (source TaskSubmissionSource) Validate(submission TaskSubmission) error {
	value := submission.Task
	idempotency := submission.Idempotency
	if err := source.ValidateStored(value); err != nil {
		return err
	}
	if source.Kind != EventTriggerTaskSubmissionSource || !domain.ValidUserID(source.OwnerID) ||
		!eventtrigger.ValidID(source.SourceID) || !domain.ValidOperationID(source.ReceiptID) ||
		source.SourceRevision < 1 || source.SecretVersion < 1 || !eventtrigger.ValidEventType(source.EventType) ||
		!source.Protocol.Valid() || !validTaskSourceWorkerID(source.WorkerID) || source.LeaseVersion < 1 ||
		idempotency.OwnerID != source.OwnerID || idempotency.Operation != "task.submit" ||
		idempotency.Key != source.IdempotencyKey() || !bytes.Equal(idempotency.RequestHash, source.RequestSHA256) ||
		len(source.RequestSHA256) != sha256.Size {
		return domain.InvalidArgument("task_submission_source", "Task source identity or target policy is invalid")
	}
	requestHash, err := source.CanonicalRequestSHA256(submission)
	if err != nil {
		return fmt.Errorf("hash canonical Task source request: %w", err)
	}
	if !bytes.Equal(requestHash, source.RequestSHA256) {
		return domain.NewError(domain.CodeIdempotencyConflict, "Task source request fingerprint does not match")
	}
	permissionHash, err := taskSubmissionSourcePermissionSHA256(source)
	if err != nil {
		return fmt.Errorf("hash Task source policy: %w", err)
	}
	if !bytes.Equal(permissionHash, source.PermissionSHA256) {
		return domain.NewError(domain.CodeIdempotencyConflict, "Task source target policy fingerprint does not match")
	}
	return nil
}

func taskSubmissionSourcePermissionSHA256(source TaskSubmissionSource) ([]byte, error) {
	return hashIdempotencyRequest(struct {
		ConversationID string   `json:"conversation_id"`
		HostID         string   `json:"host_id"`
		ModelID        string   `json:"model_id"`
		AllowedTools   []string `json:"allowed_tools"`
		ResourceIDs    []string `json:"resource_ids"`
	}{source.TargetConversationID, source.TargetHostID, source.TargetModelID,
		append([]string(nil), source.AllowedTools...), append([]string(nil), source.ResourceIDs...)})
}

// CanonicalRequestSHA256 returns the normalized Task submission fingerprint
// for this source receipt. Callers set this value on both Source and the
// idempotency record before SubmitTask.
func (source TaskSubmissionSource) CanonicalRequestSHA256(submission TaskSubmission) ([]byte, error) {
	return source.canonicalRequestSHA256(submission)
}

// AuthorizeToolCall applies the persisted source ceiling to one DSH tool
// call. The underlying Task authorization remains authoritative; this policy
// can only further restrict tools and resource targets.
func (source TaskSubmissionSource) AuthorizeToolCall(value task.Task, call ModelToolCall) error {
	if err := source.ValidateStored(value); err != nil {
		return err
	}
	if !containsTaskSourcePolicyValue(source.AllowedTools, call.Name) {
		return domain.NewError(domain.CodeForbidden, "tool is outside the Task source allowlist")
	}
	resources, err := taskSubmissionSourceCallResources(value, call)
	if err != nil {
		return err
	}
	for _, resourceID := range resources {
		if !containsTaskSourcePolicyValue(source.ResourceIDs, resourceID) {
			return domain.NewError(domain.CodeForbidden, "resource is outside the Task source allowlist")
		}
	}
	return nil
}

func containsTaskSourcePolicyValue(values []string, expected string) bool {
	index := sort.SearchStrings(values, expected)
	return index < len(values) && values[index] == expected
}

func (source TaskSubmissionSource) AllowsToolDefinition(value task.Task, name string) bool {
	if source.ValidateStored(value) != nil || !containsTaskSourcePolicyValue(source.AllowedTools, name) {
		return false
	}
	resources, err := taskSubmissionSourceStaticToolResources(value, name)
	if err != nil {
		return false
	}
	for _, resourceID := range resources {
		if !containsTaskSourcePolicyValue(source.ResourceIDs, resourceID) {
			return false
		}
	}
	switch name {
	case cloudDSHTaskAttachmentReadToolName:
		return taskSubmissionSourceHasResourceKind(source.ResourceIDs, "attachment")
	case cloudDSHSkillReadToolName:
		return taskSubmissionSourceHasResourceKind(source.ResourceIDs, "skill")
	case cloudDSHGoalUpdateToolName, cloudDSHGoalDeleteToolName:
		return taskSubmissionSourceHasResourceKind(source.ResourceIDs, "goal")
	case cloudDSHScheduleUpdateToolName, cloudDSHScheduleActionToolName, cloudDSHScheduleRunsToolName:
		return taskSubmissionSourceHasResourceKind(source.ResourceIDs, "schedule")
	case cloudDSHMonitorStopToolName:
		return taskSubmissionSourceHasResourceKind(source.ResourceIDs, "monitor")
	case cloudDSHPersonalUpdateToolName:
		return taskSubmissionSourceHasResourceKind(source.ResourceIDs, "personal_object")
	default:
		return true
	}
}

func taskSubmissionSourceHasResourceKind(resources []string, kind string) bool {
	prefix := kind + ":"
	for _, resourceID := range resources {
		if strings.HasPrefix(resourceID, prefix) {
			return true
		}
	}
	return false
}

func taskSubmissionSourceStaticToolResources(value task.Task, name string) ([]string, error) {
	resources := make(map[string]struct{})
	add := func(kind, id string) error {
		if id == "" {
			return domain.NewError(domain.CodeForbidden, "Task source tool target is missing")
		}
		resourceID := kind + ":" + id
		if len(resourceID) > 128 || strings.TrimSpace(resourceID) != resourceID || strings.ContainsAny(resourceID, "\x00\r\n") {
			return domain.NewError(domain.CodeForbidden, "Task source tool target is invalid")
		}
		resources[resourceID] = struct{}{}
		return nil
	}
	if mapping, runtimeTool := runtimeToolMappingByName(name); runtimeTool {
		if value.HostID == "" {
			return nil, domain.NewError(domain.CodeForbidden, "Task source Host tool has no authorized Host")
		}
		if err := add("host", value.HostID); err != nil {
			return nil, err
		}
		if runtimeclient.WorkspaceScopedCapability(mapping.capability) && value.WorkspaceID != "" {
			if err := add("workspace", value.WorkspaceID); err != nil {
				return nil, err
			}
		}
	}
	if cloudDSHWorkspaceToolName(name) || name == cloudDSHImpactMapToolName {
		if value.WorkspaceID == "" {
			return nil, domain.NewError(domain.CodeForbidden, "Task source Workspace tool has no authorized Workspace")
		}
		if err := add("workspace", value.WorkspaceID); err != nil {
			return nil, err
		}
	}
	if strings.HasPrefix(name, "morde_hub_") {
		if value.HostID == "" {
			return nil, domain.NewError(domain.CodeForbidden, "Task source Hub tool has no authorized Host")
		}
		if err := add("host", value.HostID); err != nil {
			return nil, err
		}
	}
	if _, installationID, _, ok := parseHubTaskToolName(name); ok {
		if err := add("installation", installationID); err != nil {
			return nil, err
		}
	}
	if strings.HasPrefix(name, cloudDSHMCPToolPrefix) {
		rest := strings.TrimPrefix(name, cloudDSHMCPToolPrefix)
		connectorID, _, ok := strings.Cut(rest, "_")
		if !ok || !domain.ValidMCPConnectorID(connectorID) {
			return nil, domain.NewError(domain.CodeForbidden, "Task source MCP connector target is invalid")
		}
		if err := add("connector", connectorID); err != nil {
			return nil, err
		}
	}
	if taskSubmissionSourcePersonalTool(name) {
		if err := add("account", value.InitiatorID); err != nil {
			return nil, err
		}
	}
	result := make([]string, 0, len(resources))
	for resourceID := range resources {
		result = append(result, resourceID)
	}
	sort.Strings(result)
	return result, nil
}

func taskSubmissionSourceCallResources(value task.Task, call ModelToolCall) ([]string, error) {
	resources := make(map[string]struct{})
	add := func(kind, id string) error {
		if id == "" {
			return domain.NewError(domain.CodeForbidden, "Task source tool target is missing")
		}
		resourceID := kind + ":" + id
		if len(resourceID) > 128 || strings.TrimSpace(resourceID) != resourceID || strings.ContainsAny(resourceID, "\x00\r\n") {
			return domain.NewError(domain.CodeForbidden, "Task source tool target is invalid")
		}
		resources[resourceID] = struct{}{}
		return nil
	}

	validatedArguments, err := validateAgentToolArguments(call.Arguments)
	if err != nil {
		return nil, domain.NewError(domain.CodeForbidden, "Task source tool arguments cannot be checked")
	}
	var arguments any
	decoder := json.NewDecoder(bytes.NewReader(validatedArguments))
	decoder.UseNumber()
	if decoder.Decode(&arguments) != nil {
		return nil, domain.NewError(domain.CodeForbidden, "Task source tool arguments cannot be checked")
	}
	if err := collectTaskSubmissionSourceArgumentResources(arguments, value, add); err != nil {
		return nil, err
	}

	if mapping, runtimeTool := runtimeToolMappingByName(call.Name); runtimeTool {
		if value.HostID == "" {
			return nil, domain.NewError(domain.CodeForbidden, "Task source Host tool has no authorized Host")
		}
		if err := add("host", value.HostID); err != nil {
			return nil, err
		}
		if runtimeclient.WorkspaceScopedCapability(mapping.capability) {
			workspaceID := runtimeToolWorkspaceID(mapping, json.RawMessage(call.Arguments))
			if workspaceID == "" || value.WorkspaceID != "" && workspaceID != value.WorkspaceID {
				return nil, domain.NewError(domain.CodeForbidden, "Task source Workspace target is outside the Task")
			}
			if err := add("workspace", workspaceID); err != nil {
				return nil, err
			}
		}
	}
	if cloudDSHWorkspaceToolName(call.Name) || call.Name == cloudDSHImpactMapToolName {
		if value.WorkspaceID == "" {
			return nil, domain.NewError(domain.CodeForbidden, "Task source Workspace tool has no authorized Workspace")
		}
		if err := add("workspace", value.WorkspaceID); err != nil {
			return nil, err
		}
	}
	if strings.HasPrefix(call.Name, "morde_hub_") {
		if value.HostID == "" {
			return nil, domain.NewError(domain.CodeForbidden, "Task source Hub tool has no authorized Host")
		}
		if err := add("host", value.HostID); err != nil {
			return nil, err
		}
	}
	if strings.HasPrefix(call.Name, cloudDSHMCPToolPrefix) {
		rest := strings.TrimPrefix(call.Name, cloudDSHMCPToolPrefix)
		connectorID, _, ok := strings.Cut(rest, "_")
		if !ok || !domain.ValidMCPConnectorID(connectorID) {
			return nil, domain.NewError(domain.CodeForbidden, "Task source MCP connector target is invalid")
		}
		if err := add("connector", connectorID); err != nil {
			return nil, err
		}
	}
	if _, installationID, _, ok := parseHubTaskToolName(call.Name); ok {
		if err := add("installation", installationID); err != nil {
			return nil, err
		}
	}
	if taskSubmissionSourcePersonalTool(call.Name) {
		if err := add("account", value.InitiatorID); err != nil {
			return nil, err
		}
	}

	result := make([]string, 0, len(resources))
	for resourceID := range resources {
		result = append(result, resourceID)
	}
	sort.Strings(result)
	return result, nil
}

func collectTaskSubmissionSourceArgumentResources(value any, taskValue task.Task, add func(string, string) error) error {
	switch current := value.(type) {
	case map[string]any:
		for key, nested := range current {
			if kind, ok := taskSubmissionSourceResourceFields[key]; ok {
				id, isString := nested.(string)
				if !isString {
					return domain.NewError(domain.CodeForbidden, "Task source resource identifier is invalid")
				}
				switch key {
				case "host_id", "target_host_id":
					if id != taskValue.HostID {
						return domain.NewError(domain.CodeForbidden, "Task source Host target differs from the Task")
					}
				case "workspace_id", "target_workspace_id":
					if id != taskValue.WorkspaceID {
						return domain.NewError(domain.CodeForbidden, "Task source Workspace target differs from the Task")
					}
				case "project_id":
					if id != taskValue.ProjectID {
						return domain.NewError(domain.CodeForbidden, "Task source Project target differs from the Task")
					}
				case "target_conversation_id":
					if id != taskValue.ConversationID {
						return domain.NewError(domain.CodeForbidden, "Task source conversation target differs from the Task")
					}
					continue
				}
				if err := add(kind, id); err != nil {
					return err
				}
			}
			if key == "conversation_id" || key == "task_id" {
				id, isString := nested.(string)
				if isString {
					if key == "conversation_id" && id != taskValue.ConversationID {
						if err := add("conversation", id); err != nil {
							return err
						}
					}
					if key == "task_id" && id != taskValue.ID {
						if err := add("task", id); err != nil {
							return err
						}
					}
				}
			}
			if key == "object_id" {
				id, isString := nested.(string)
				if !isString {
					return domain.NewError(domain.CodeForbidden, "Task source personal object is invalid")
				}
				if err := add("personal_object", id); err != nil {
					return err
				}
			}
			if key == "resource_ids" {
				values, ok := nested.([]any)
				if !ok {
					return domain.NewError(domain.CodeForbidden, "Task source resource list is invalid")
				}
				for _, item := range values {
					id, ok := item.(string)
					if !ok || id == "" {
						return domain.NewError(domain.CodeForbidden, "Task source resource list is invalid")
					}
					if strings.Contains(id, ":") {
						kind, target, _ := strings.Cut(id, ":")
						if err := add(kind, target); err != nil {
							return err
						}
					} else if err := add("resource", id); err != nil {
						return err
					}
				}
			}
			if strings.HasSuffix(key, "_id") && nested != nil {
				if _, known := taskSubmissionSourceResourceFields[key]; !known && key != "conversation_id" && key != "task_id" && key != "object_id" &&
					key != "plan_step_id" && key != "morde_plan_step_id" && key != "step_id" &&
					key != "operation_id" && key != "call_id" && key != "message_id" && key != "request_id" &&
					key != "pending_request_id" && key != "approval_id" && key != "wait_id" && key != "target_id" &&
					key != "run_id" && key != "schedule_run_id" && key != "session_id" && key != "agent_session_id" &&
					key != "agent_instance_id" && key != "tool_id" && key != "plan_id" {
					return domain.NewError(domain.CodeForbidden, "Task source tool uses an unsupported resource identifier")
				}
			}
			if err := collectTaskSubmissionSourceArgumentResources(nested, taskValue, add); err != nil {
				return err
			}
		}
	case []any:
		for _, nested := range current {
			if err := collectTaskSubmissionSourceArgumentResources(nested, taskValue, add); err != nil {
				return err
			}
		}
	}
	return nil
}

func taskSubmissionSourcePersonalTool(name string) bool {
	if name == cloudDSHPersonalUpdateToolName || name == cloudDSHConversationHistorySearchToolName ||
		name == cloudDSHRecentHistorySummaryToolName || cloudDSHGoalScheduleToolName(name) || cloudDSHMonitorToolName(name) {
		return true
	}
	return false
}

// ValidateStored checks the durable identity and target policy without
// reconstructing the original submission payload, which may have been purged.
func (source TaskSubmissionSource) ValidateStored(value task.Task) error {
	if source.Kind != EventTriggerTaskSubmissionSource || !domain.ValidUserID(source.OwnerID) ||
		!eventtrigger.ValidID(source.SourceID) || !domain.ValidOperationID(source.ReceiptID) ||
		source.SourceRevision < 1 || source.SecretVersion < 1 || !eventtrigger.ValidEventType(source.EventType) ||
		!source.Protocol.Valid() || len(source.PayloadSHA256) != sha256.Size || len(source.RequestSHA256) != sha256.Size ||
		len(source.PermissionSHA256) != sha256.Size ||
		value.OwnerID != source.OwnerID || value.ConversationID != source.TargetConversationID ||
		value.HostID != source.TargetHostID || value.ModelID != source.TargetModelID ||
		!domain.ValidConversationID(source.TargetConversationID) ||
		(source.TargetHostID != "" && !domain.ValidHostID(source.TargetHostID)) ||
		strings.TrimSpace(source.TargetModelID) == "" || len(source.TargetModelID) > 256 ||
		!validTaskSourcePolicySet(source.AllowedTools) || !validTaskSourcePolicySet(source.ResourceIDs) {
		return domain.InvalidArgument("task_submission_source", "stored Task source identity or target policy is invalid")
	}
	permissionHash, err := hashIdempotencyRequest(struct {
		ConversationID string   `json:"conversation_id"`
		HostID         string   `json:"host_id"`
		ModelID        string   `json:"model_id"`
		AllowedTools   []string `json:"allowed_tools"`
		ResourceIDs    []string `json:"resource_ids"`
	}{source.TargetConversationID, source.TargetHostID, source.TargetModelID,
		append([]string(nil), source.AllowedTools...), append([]string(nil), source.ResourceIDs...)})
	if err != nil {
		return fmt.Errorf("hash stored Task source policy: %w", err)
	}
	if !bytes.Equal(permissionHash, source.PermissionSHA256) {
		return domain.NewError(domain.CodeIdempotencyConflict, "Task source target policy fingerprint does not match")
	}
	return nil
}

func (source TaskSubmissionSource) canonicalRequestSHA256(submission TaskSubmission) ([]byte, error) {
	value := submission.Task
	fileDeliveryIntent := value.FileDeliveryIntent
	if fileDeliveryIntent == "" {
		fileDeliveryIntent = task.FileDeliveryNone
	}
	type batchItemRequest struct {
		Key                string                  `json:"key"`
		Input              string                  `json:"input"`
		FileDeliveryIntent task.FileDeliveryIntent `json:"file_delivery_intent"`
	}
	batchItems := make([]batchItemRequest, len(submission.BatchItems))
	for index, item := range submission.BatchItems {
		intent := item.FileDeliveryIntent
		if intent == "" {
			intent = task.FileDeliveryNone
		}
		batchItems[index] = batchItemRequest{Key: item.Key, Input: item.Input, FileDeliveryIntent: intent}
	}
	return hashIdempotencyRequest(struct {
		OwnerID              string                  `json:"owner_id"`
		SourceID             string                  `json:"source_id"`
		ReceiptID            string                  `json:"receipt_id"`
		SourceRevision       int64                   `json:"source_revision"`
		SecretVersion        int64                   `json:"secret_version"`
		Protocol             string                  `json:"protocol"`
		EventType            string                  `json:"event_type"`
		PayloadSHA256        []byte                  `json:"payload_sha256"`
		PermissionSHA256     []byte                  `json:"permission_sha256"`
		TargetConversationID string                  `json:"target_conversation_id"`
		TargetHostID         string                  `json:"target_host_id"`
		TargetModelID        string                  `json:"target_model_id"`
		AllowedTools         []string                `json:"allowed_tools"`
		ResourceIDs          []string                `json:"resource_ids"`
		WorkspaceID          string                  `json:"workspace_id,omitempty"`
		InputRevision        *int64                  `json:"input_revision,omitempty"`
		ContextDigest        []byte                  `json:"context_digest,omitempty"`
		ApplicationID        string                  `json:"application_id,omitempty"`
		Objective            string                  `json:"objective"`
		MessageContent       string                  `json:"message_content"`
		FileDeliveryIntent   task.FileDeliveryIntent `json:"file_delivery_intent,omitempty"`
		AttachmentIDs        []string                `json:"attachment_ids,omitempty"`
		Budget               task.Budget             `json:"budget"`
		BatchItems           []batchItemRequest      `json:"batch_items"`
		MCPConnectorIDs      []string                `json:"mcp_connector_ids"`
	}{
		OwnerID: source.OwnerID, SourceID: source.SourceID, ReceiptID: source.ReceiptID,
		SourceRevision: source.SourceRevision, SecretVersion: source.SecretVersion,
		Protocol: string(source.Protocol), EventType: source.EventType,
		PayloadSHA256: append([]byte(nil), source.PayloadSHA256...), PermissionSHA256: append([]byte(nil), source.PermissionSHA256...),
		TargetConversationID: source.TargetConversationID, TargetHostID: source.TargetHostID, TargetModelID: source.TargetModelID,
		AllowedTools: append([]string(nil), source.AllowedTools...), ResourceIDs: append([]string(nil), source.ResourceIDs...),
		WorkspaceID: value.WorkspaceID, InputRevision: value.InputRevision, ContextDigest: append([]byte(nil), value.ContextDigest...),
		ApplicationID: value.ApplicationID, Objective: value.Objective, MessageContent: submission.Message.Content,
		FileDeliveryIntent: fileDeliveryIntent, AttachmentIDs: append([]string(nil), submission.Message.AttachmentIDs...),
		Budget: value.Budget, BatchItems: batchItems,
		MCPConnectorIDs: append([]string(nil), submission.MCPConnectorIDs...),
	})
}

func validTaskSourceWorkerID(value string) bool {
	return len(value) > 0 && len(value) <= 128 && strings.TrimSpace(value) == value &&
		!strings.ContainsAny(value, "\x00\r\n")
}

func validTaskSourcePolicySet(values []string) bool {
	if len(values) > 64 {
		return false
	}
	previous := ""
	for _, value := range values {
		if value == "" || len(value) > 128 || strings.TrimSpace(value) != value || value <= previous {
			return false
		}
		for index, char := range value {
			valid := char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' ||
				(index > 0 && (char == '_' || char == '.' || char == ':' || char == '-'))
			if !valid || index == 0 && (char < 'A' || char > 'Z') && (char < 'a' || char > 'z') {
				return false
			}
		}
		previous = value
	}
	return true
}
