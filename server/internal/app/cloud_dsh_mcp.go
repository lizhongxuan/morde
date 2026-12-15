package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

const (
	cloudDSHMCPToolPrefix                = "mcp_"
	maxCloudDSHToolDefinitions           = 64
	maxCloudDSHMCPImageBytes             = 36 << 10
	maxCloudDSHMCPImageWidth             = 1280
	maxCloudDSHMCPImageHeight            = 720
	maxCloudDSHTerminalRetryAfterSeconds = 24 * 60 * 60
)

type cloudDSHMCPPlanStepMetadataKey struct{}

func withCloudDSHMCPPlanStepMetadata(ctx context.Context, metadata cloudDSHPlanStepArguments) context.Context {
	return context.WithValue(ctx, cloudDSHMCPPlanStepMetadataKey{}, metadata)
}

func cloudDSHMCPPlanStepMetadataFromContext(ctx context.Context) (cloudDSHPlanStepArguments, bool) {
	if ctx == nil {
		return cloudDSHPlanStepArguments{}, false
	}
	metadata, ok := ctx.Value(cloudDSHMCPPlanStepMetadataKey{}).(cloudDSHPlanStepArguments)
	return metadata, ok && metadata.HasStepID
}

type cloudDSHMCPOutput struct {
	IsError            bool                        `json:"is_error"`
	UnsupportedContent bool                        `json:"unsupported_content,omitempty"`
	StructuredContent  json.RawMessage             `json:"structured_content,omitempty"`
	Text               []string                    `json:"text"`
	Images             []cloudDSHMCPStoredImage    `json:"images,omitempty"`
	Resources          []cloudDSHMCPStoredResource `json:"resources,omitempty"`
}

type cloudDSHMCPStoredImage struct {
	MediaType  string `json:"media_type"`
	DataBase64 string `json:"data_base64"`
}

type cloudDSHMCPStoredResource struct {
	URI        string `json:"uri"`
	MediaType  string `json:"media_type,omitempty"`
	Text       string `json:"text,omitempty"`
	BlobBase64 string `json:"blob_base64,omitempty"`
	IsBlob     bool   `json:"is_blob,omitempty"`
}

type cloudDSHMCPExecutionSource struct {
	connectorOwnerID    string
	connectorID         string
	connectorName       string
	connectorRevision   int64
	credentialVersion   int64
	grantVersion        int64
	projectID           string
	projectGrantVersion int64
	scope               identity.Scope
	endpoint            string
	remoteTool          string
	githubRepository    string
	taskContextLimit    int
	client              MCPConnectorToolClient
	headers             func(context.Context) (http.Header, error)
}

func (b *CloudDSHToolBroker) currentServerTask(ctx context.Context, claimed task.Task) (TaskDetails, error) {
	details, err := b.currentTaskDetails(ctx, claimed)
	if err != nil {
		return TaskDetails{}, err
	}
	if details.Task.ExecutionLocation != "server" || details.Task.Status != task.StatusRunning {
		return TaskDetails{}, domain.NewError(domain.CodeInvalidState, "MCP connector tools require a running server task")
	}
	return details, nil
}

func newMCPToolTaskStep(details TaskDetails, call ModelToolCall, status task.StepStatus, title, summary string) (task.Step, error) {
	if currentStepID := details.Task.CurrentStep; currentStepID != "" {
		arguments, err := validateAgentToolArguments(call.Arguments)
		if err == nil {
			digest, digestErr := agentOperationHash(call.Name, arguments)
			if digestErr == nil {
				for _, existing := range details.Steps {
					if existing.ID != currentStepID || existing.Kind != "tool" || existing.RetryOfStepID == "" ||
						existing.ToolCallKey != call.CallID || existing.ToolName != call.Name || !bytes.Equal(existing.RequestDigest, digest[:]) {
						continue
					}
					existing.Status, existing.Title, existing.Summary = status, title, safeStepSummary(summary, "")
					existing.Phase, existing.FailureReason, existing.Retryable = "", "", false
					return existing, nil
				}
			}
		}
	}
	return newAgentStep(details.Task.ID, maxStepSequence(details.Steps)+1, "tool", status, title, summary)
}

func canonicalMCPToolSchema(tools []MCPConnectorToolDefinition) ([]byte, []byte, error) {
	if len(tools) > 256 {
		return nil, nil, errors.New("MCP tool catalog exceeds its limit")
	}
	tools = append([]MCPConnectorToolDefinition(nil), tools...)
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	for index := range tools {
		tool := &tools[index]
		if tool.Name == "" || len(tool.Name) > 128 || !validUTF8(tool.Name) || strings.IndexFunc(tool.Name, unicode.IsControl) >= 0 || len(tool.Description) > 4096 || !validUTF8(tool.Description) ||
			!validAgentJSONObject(tool.InputSchema, 64<<10) || index > 0 && tools[index-1].Name == tool.Name {
			return nil, nil, errors.New("MCP tool definition is invalid")
		}
		decoder := json.NewDecoder(bytes.NewReader(tool.InputSchema))
		decoder.UseNumber()
		var schema any
		if decoder.Decode(&schema) != nil {
			return nil, nil, errors.New("MCP tool schema is invalid")
		}
		if object, ok := schema.(map[string]any); ok && object["type"] == "object" {
			if _, declared := object["additionalProperties"]; !declared {
				object["additionalProperties"] = false
			}
		}
		canonical, err := json.Marshal(schema)
		if err != nil {
			return nil, nil, err
		}
		tool.InputSchema = canonical
	}
	encoded, err := json.Marshal(tools)
	if err != nil || len(encoded) == 0 || len(encoded) > maxTaskMCPConnectorToolSchema {
		return nil, nil, errors.New("MCP tool catalog exceeds its storage limit")
	}
	digest := sha256.Sum256(encoded)
	return encoded, digest[:], nil
}

func cloudDSHMCPToolName(connectorID, remoteName string) string {
	digest := sha256.Sum256([]byte(remoteName))
	return cloudDSHMCPToolPrefix + connectorID + "_" + hex.EncodeToString(digest[:6])
}

// IsMCPConnectorOperationToolName validates the connector-specific alias
// stored in the MCP operation ledger and in plan-bound TaskStep evidence.
func IsMCPConnectorOperationToolName(name, connectorID string) bool {
	if !domain.ValidMCPConnectorID(connectorID) {
		return false
	}
	prefix := cloudDSHMCPToolPrefix + connectorID + "_"
	if !strings.HasPrefix(name, prefix) || len(name) != len(prefix)+12 {
		return false
	}
	for _, char := range name[len(prefix):] {
		isDigit := char >= '0' && char <= '9'
		isLowerHex := char >= 'a' && char <= 'f'
		if !isDigit && !isLowerHex {
			return false
		}
	}
	return true
}

func (b *CloudDSHToolBroker) executeMCP(ctx context.Context, details TaskDetails, call ModelToolCall, arguments json.RawMessage,
	definition AgentToolDefinition, recovering bool, checkpointOutput *string) (AgentToolResult, error) {
	current := details.Task
	grantStore, grantsOK := b.store.(TaskMCPConnectorGrantStore)
	connectorStore, connectorsOK := b.store.(MCPConnectorStore)
	if !grantsOK || !connectorsOK {
		return AgentToolResult{}, domain.NewError(domain.CodeUnsupported, "MCP connector execution storage is unavailable")
	}
	principal := identity.Principal{Kind: identity.Kind(current.Authorization.Kind), Scopes: agentScopeSnapshot(current.Authorization.Scopes)}
	if !principal.HasScope(identity.ScopeMCPControl) || definition.RequiredScope != identity.ScopeMCPControl ||
		!domain.ValidMCPConnectorID(definition.MCPConnectorID) || definition.MCPRemoteToolName == "" {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "task authorization does not allow this MCP connector tool")
	}
	grants, err := grantStore.ListTaskMCPConnectorGrants(ctx, current.OwnerID, current.ID)
	if err != nil {
		return AgentToolResult{}, err
	}
	var grant *TaskMCPConnectorGrant
	for index := range grants {
		if grants[index].ConnectorID == definition.MCPConnectorID && grants[index].RevokedAt == nil {
			grant = &grants[index]
			break
		}
	}
	if grant == nil || grant.TaskID != current.ID || grant.OwnerID != current.OwnerID || !domain.ValidUserID(grant.ConnectorOwnerID) || grant.GrantVersion < 1 ||
		!bytes.Equal(grant.ToolSchemaSHA256, sha256Bytes(grant.ToolSchema)) {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "MCP connector was not granted to this task")
	}
	if err := authorizeTaskMCPProjectConnector(ctx, b.store, current, *grant); err != nil {
		return AgentToolResult{}, err
	}
	connector, err := connectorStore.GetMCPConnector(ctx, grant.ConnectorOwnerID, grant.ConnectorID)
	if err != nil {
		return AgentToolResult{}, err
	}
	if !connector.Enabled || connector.Revision != grant.ConnectorRevision || connector.CredentialVersion != grant.CredentialVersion {
		return AgentToolResult{}, domain.NewError(domain.CodeConflict, "MCP connector changed after this task was authorized")
	}
	if err := authorizeGitHubMCPRepository(connector, definition.MCPRemoteToolName, arguments); err != nil {
		return AgentToolResult{}, err
	}
	if _, err := definitionForPinnedMCPTool(grant.ToolSchema, grant.ConnectorID, call.Name, definition.MCPRemoteToolName); err != nil {
		return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "MCP connector tool is not in this task's authorized catalog")
	}
	source := cloudDSHMCPExecutionSource{
		connectorOwnerID: grant.ConnectorOwnerID, connectorID: grant.ConnectorID, connectorName: connector.Name,
		connectorRevision: grant.ConnectorRevision, credentialVersion: grant.CredentialVersion,
		grantVersion: grant.GrantVersion, projectID: grant.ProjectID, projectGrantVersion: grant.ProjectGrantVersion,
		scope: identity.ScopeMCPControl, endpoint: connector.EndpointURL,
		remoteTool: definition.MCPRemoteToolName, client: b.mcpClient, githubRepository: connector.GitHubRepository,
		headers: func(ctx context.Context) (http.Header, error) {
			headers, err := b.mcpCredentials.CredentialHeaders(ctx, connector)
			if err != nil {
				return nil, err
			}
			return githubMCPConnectorHeaders(connector, headers), nil
		},
	}
	_, planBound := cloudDSHMCPPlanStepMetadataFromContext(ctx)
	activity, hasActivity := cloudDSHToolActivityFromContext(ctx)
	if planBound {
		call.Arguments = string(arguments)
		ctx = withCloudDSHToolActivity(ctx, current, call, b.stepDetailSealer)
		activity, hasActivity = cloudDSHToolActivityFromContext(ctx)
	} else if !hasActivity || activity.call.CallID != call.CallID || activity.current.ID != current.ID || activity.call.TaskFence == nil {
		ctx = withCloudDSHToolActivity(ctx, current, call, b.stepDetailSealer)
		activity, hasActivity = cloudDSHToolActivityFromContext(ctx)
	}
	if hasActivity {
		activity.displayObject = source.connectorName
		ctx = context.WithValue(ctx, cloudDSHToolActivityKey{}, activity)
	}
	approval, result, handled, err := b.authorizeMCPCall(ctx, details, call, arguments, source, recovering, checkpointOutput)
	if handled || err != nil {
		return result, err
	}
	return b.executeMCPSourceWithApproval(ctx, details, call, arguments, source, approval, recovering, checkpointOutput)
}

func (b *CloudDSHToolBroker) authorizeMCPCall(ctx context.Context, details TaskDetails, call ModelToolCall,
	arguments json.RawMessage, source cloudDSHMCPExecutionSource, recovering bool, checkpointOutput *string) (*task.PendingRequest, AgentToolResult, bool, error) {
	current := details.Task
	taskRevision, err := currentMCPTaskRevision(current)
	if err != nil {
		return nil, AgentToolResult{}, true, err
	}
	hash, err := cloudDSHMCPApprovalHash(current, *taskRevision, call, arguments, source)
	if err != nil {
		return nil, AgentToolResult{}, true, err
	}
	fence := cloudDSHMCPApprovalFence(source)
	request := AgentToolRequest{
		Task: current, Call: call, Arguments: arguments, OperationKey: agentOperationKey(call.CallID),
		RequiredScope: source.scope, Fence: fence,
	}
	pending := details.PendingRequest
	sameApproval := sameMCPConnectorApproval(pending, current, call, hash, fence)
	if pending != nil && pending.Status == task.PendingRequestPending {
		if pending.WaitScope == task.WaitScopeStep && !sameApproval {
			return nil, AgentToolResult{}, true, domain.NewError(domain.CodeConflict, "pending MCP approval does not match this call")
		}
		result, err := b.pauseForExistingMCPApproval(ctx, details, call, pending, source.remoteTool)
		return nil, result, true, err
	}
	if sameApproval {
		switch pending.Status {
		case task.PendingRequestApproved:
			if pending.Decision != task.PendingDecisionApprove {
				result, err := b.failMCPApprovalMismatch(ctx, details, call)
				return nil, result, true, err
			}
			return pending, AgentToolResult{}, false, nil
		case task.PendingRequestRejected:
			if pending.Decision != task.PendingDecisionReject {
				result, err := b.failMCPApprovalMismatch(ctx, details, call)
				return nil, result, true, err
			}
			step, err := newMCPToolTaskStep(details, call, task.StepRunning,
				"Run cloud dsh MCP tool: "+source.remoteTool, "The connected service was not called.")
			if err != nil {
				return nil, AgentToolResult{}, true, err
			}
			result, err := b.rejectApprovedToolCall(ctx, current, step, cloneTaskUsage(current.Usage), request)
			return nil, result, true, err
		case task.PendingRequestExpired:
			if pending.Decision != task.PendingDecisionReject || pending.ExpiresAt == nil || pending.RespondedAt == nil ||
				pending.RespondedAt.Before(*pending.ExpiresAt) {
				result, err := b.failMCPApprovalMismatch(ctx, details, call)
				return nil, result, true, err
			}
			operationKey := agentOperationKey(call.CallID)
			operationStore, ok := b.store.(MCPConnectorOperationStore)
			if !ok {
				return nil, AgentToolResult{}, true, domain.NewError(domain.CodeUnsupported, "MCP connector operation storage is unavailable")
			}
			_, lookupErr := operationStore.GetMCPConnectorOperation(ctx, current.OwnerID, current.ID, source.connectorID, operationKey)
			if lookupErr == nil || (domain.CodeOf(lookupErr) != domain.CodeNotFound) || checkpointOutput != nil {
				step, err := newMCPToolTaskStep(details, call, task.StepUnknown,
					"Review expired MCP approval", "The expired action has a prior result that must be reconciled safely.")
				if err != nil {
					return nil, AgentToolResult{}, true, err
				}
				result, err := b.pauseMCPUnknown(ctx, current, step, cloneTaskUsage(current.Usage), operationKey,
					"The expired MCP approval has a prior or checkpointed result that cannot be replayed safely.")
				return nil, result, true, err
			}
			step, err := newMCPToolTaskStep(details, call, task.StepRunning,
				"Run cloud dsh MCP tool: "+source.remoteTool, "The approval expired before the connected service was called.")
			if err != nil {
				return nil, AgentToolResult{}, true, err
			}
			result, err := b.expireApprovedToolCall(ctx, current, step, cloneTaskUsage(current.Usage), request)
			return nil, result, true, err
		default:
			result, err := b.failMCPApprovalMismatch(ctx, details, call)
			return nil, result, true, err
		}
	}
	step, err := newMCPToolTaskStep(details, call, task.StepRunning,
		"Run cloud dsh MCP tool: "+source.remoteTool, "Waiting for approval before calling the connected service.")
	if err != nil {
		return nil, AgentToolResult{}, true, err
	}
	preparation := AgentToolPreparation{
		Status: AgentToolApprovalRequired, Approval: cloudDSHMCPApprovalRequest(source, arguments, hash), Fence: fence,
		TriggerRule: task.ApprovalTriggerExternalMCPTool,
	}
	result, err := b.pauseForApproval(ctx, current, step, cloneTaskUsage(current.Usage), request, hash, preparation, pending, TaskBillingTotalActualMicros(details.Billing))
	return nil, result, true, err
}

func (b *CloudDSHToolBroker) pauseForExistingMCPApproval(ctx context.Context, details TaskDetails, call ModelToolCall, pending *task.PendingRequest,
	remoteTool string) (AgentToolResult, error) {
	current := details.Task
	if pending.WaitScope == task.WaitScopeStep {
		activity, ok := cloudDSHToolActivityFromContext(ctx)
		if !ok || pending.TaskRevision == nil || current.CurrentRevision == nil || *pending.TaskRevision != *current.CurrentRevision ||
			activity.call.CallID != call.CallID || len(activity.digest) != sha256.Size {
			return AgentToolResult{}, domain.NewError(domain.CodeConflict, "pending MCP approval has no matching model call")
		}
		matched := false
		for _, step := range details.Steps {
			if step.ID == pending.BlockedStepID && step.ToolCallKey == activity.call.CallID && step.ToolName == activity.call.Name &&
				step.TaskRevision != nil && *step.TaskRevision == *pending.TaskRevision && bytes.Equal(step.RequestDigest, activity.digest) &&
				step.Status == task.StepWaitingUser {
				matched = true
			}
		}
		if !matched {
			return AgentToolResult{}, domain.NewError(domain.CodeConflict, "pending MCP approval has no matching blocked step")
		}
		return AgentToolResult{Status: AgentToolNeedsUser,
			Output: "This exact operation is waiting for approval and has not been dispatched. Continue only with independent authorized work.",
			DeferredGate: &AgentToolDeferredGate{RequestID: pending.ID, RequestVersion: pending.Version, RequestKind: "approval",
				TaskRevision: *pending.TaskRevision, StepID: pending.BlockedStepID, CallID: activity.call.CallID,
				ToolName: activity.call.Name, RequestHash: append([]byte(nil), activity.digest...),
				OperationKey: pending.OperationKey, OperationID: pending.OperationID}}, nil
	}
	step, err := newMCPToolTaskStep(details, call, task.StepWaitingUser,
		"Run cloud dsh MCP tool: "+remoteTool, pending.Content)
	if err != nil {
		return AgentToolResult{}, err
	}
	if err := b.commitProgress(ctx, current, step, cloneTaskUsage(current.Usage), task.StatusWaitingUser,
		"approval_required", "task.waiting_user", AgentApprovalRequest{Object: pending.Object, Content: pending.Content, Impact: pending.Impact, RejectionConsequence: pending.RejectionConsequence}); err != nil {
		return AgentToolResult{}, err
	}
	return AgentToolResult{Status: AgentToolNeedsUser}, nil
}

func currentMCPTaskRevision(current task.Task) (*int64, error) {
	// A hidden direct-route tool Task has no user-editable revisions or plan.
	// Its persisted creation fence is revision 0, which is still a valid value
	// for the MCP operation ledger and must not block the one Broker call.
	if current.InternalTool && current.CurrentRevision == nil && current.DesiredRevision == nil {
		revision := int64(0)
		return &revision, nil
	}
	if current.CurrentRevision == nil || current.DesiredRevision == nil || *current.CurrentRevision < 0 ||
		*current.CurrentRevision != *current.DesiredRevision {
		return nil, domain.NewError(domain.CodeConflict, "MCP Task revision is unavailable or changing")
	}
	revision := *current.CurrentRevision
	return &revision, nil
}

func cloudDSHMCPApprovalHash(current task.Task, taskRevision int64, call ModelToolCall, arguments json.RawMessage, source cloudDSHMCPExecutionSource) ([]byte, error) {
	encoded, err := json.Marshal(struct {
		TaskID              string          `json:"task_id"`
		OwnerID             string          `json:"owner_id"`
		TaskRevision        int64           `json:"task_revision"`
		CallID              string          `json:"call_id"`
		ToolAlias           string          `json:"tool_alias"`
		ConnectorOwnerID    string          `json:"connector_owner_id"`
		ConnectorID         string          `json:"connector_id"`
		ConnectorRevision   int64           `json:"connector_revision"`
		CredentialVersion   int64           `json:"credential_version"`
		GrantVersion        int64           `json:"grant_version"`
		ProjectID           string          `json:"project_id"`
		ProjectGrantVersion int64           `json:"project_grant_version"`
		RemoteTool          string          `json:"remote_tool"`
		Arguments           json.RawMessage `json:"arguments"`
	}{
		TaskID: current.ID, OwnerID: current.OwnerID, TaskRevision: taskRevision, CallID: call.CallID, ToolAlias: call.Name,
		ConnectorOwnerID: source.connectorOwnerID, ConnectorID: source.connectorID,
		ConnectorRevision: source.connectorRevision, CredentialVersion: source.credentialVersion,
		GrantVersion: source.grantVersion, ProjectID: source.projectID, ProjectGrantVersion: source.projectGrantVersion,
		RemoteTool: source.remoteTool, Arguments: arguments,
	})
	if err != nil {
		return nil, fmt.Errorf("encode exact MCP approval request: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return digest[:], nil
}

func cloudDSHMCPApprovalFence(source cloudDSHMCPExecutionSource) AgentHostFence {
	// Reuse the pending-request fence slots for the connector revision and task grant version.
	// The approval hash also binds connector ownership, credential/project grants, tool, and arguments.
	return AgentHostFence{
		RuntimeGeneration: source.connectorRevision, RuntimeInstanceID: "mcp-connector:" + source.connectorID,
		ControlVersion: source.grantVersion, AIAllowed: true,
	}
}

func cloudDSHMCPApprovalRequest(source cloudDSHMCPExecutionSource, arguments json.RawMessage, requestHash []byte) AgentApprovalRequest {
	argumentPreview := cloudDSHMCPApprovalArgumentPreview(arguments)
	impact := "This may read or change data in the connected external service. Approval is limited to this task, connector version, tool, and exact arguments."
	if source.githubRepository != "" {
		impact = "Read release or pull request data from " + source.githubRepository + " on GitHub. No changes will be made. Approval applies only to this exact request."
	}
	return AgentApprovalRequest{
		Object:               fmt.Sprintf("External MCP connector %s (%s)", source.connectorName, source.connectorID),
		Content:              fmt.Sprintf("Run tool %q with arguments %s? Request fingerprint: %s", source.remoteTool, argumentPreview, hex.EncodeToString(requestHash)),
		Impact:               impact,
		RejectionConsequence: "If you reject, the connected service is not called and the task stops at this step.",
	}
}

func cloudDSHMCPApprovalArgumentPreview(arguments json.RawMessage) string {
	decoder := json.NewDecoder(bytes.NewReader(arguments))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return "unavailable"
	}
	hasRedactions := redactMCPApprovalArguments(value)
	if object, ok := value.(map[string]any); ok {
		return cloudDSHMCPApprovalObjectPreview(object, hasRedactions)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return "unavailable"
	}
	const previewLimit = 240
	preview := string(encoded)
	if hasRedactions {
		preview = "Sensitive values: [redacted]; arguments: " + preview
	}
	if utf8.RuneCountInString(preview) > previewLimit {
		return truncateAgentRunes(preview, previewLimit-1) + "…"
	}
	return preview
}

func cloudDSHMCPApprovalObjectPreview(value map[string]any, hasRedactions bool) string {
	const (
		previewLimit    = 240
		fieldValueLimit = 32
	)
	keyFieldsLimit := 190
	if hasRedactions {
		keyFieldsLimit = 165
	}
	keys := make([]string, 0, len(value))
	for key := range value {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	type keyField struct {
		name     string
		value    any
		priority int
	}
	fields := make([]keyField, 0, len(keys))
	other := make(map[string]any, len(value))
	for _, key := range keys {
		if priority, ok := cloudDSHMCPApprovalFieldPriority(key); ok {
			fields = append(fields, keyField{name: key, value: value[key], priority: priority})
			continue
		}
		other[key] = value[key]
	}
	if len(fields) == 0 {
		encoded, err := json.Marshal(value)
		if err != nil {
			return "unavailable"
		}
		if hasRedactions {
			encoded = append([]byte("Sensitive values: [redacted]; arguments: "), encoded...)
		}
		if utf8.RuneCount(encoded) > previewLimit {
			return truncateAgentRunes(string(encoded), previewLimit-1) + "…"
		}
		return string(encoded)
	}
	sort.SliceStable(fields, func(i, j int) bool { return fields[i].priority < fields[j].priority })

	var summary strings.Builder
	summary.WriteString("Key fields: {")
	for _, field := range fields {
		encodedValue, err := json.Marshal(field.value)
		if err != nil {
			continue
		}
		valuePreview := string(encodedValue)
		if utf8.RuneCount(encodedValue) > fieldValueLimit {
			if text, ok := field.value.(string); ok {
				text = truncateAgentRunes(text, fieldValueLimit-3) + "…"
				encodedValue, _ = json.Marshal(text)
				valuePreview = string(encodedValue)
			} else {
				valuePreview = `"` + truncateAgentRunes(valuePreview, fieldValueLimit-2) + "…\""
			}
		}
		separator := ""
		if summary.Len() > len("Key fields: {") {
			separator = ", "
		}
		entry := separator + `"` + field.name + `":` + valuePreview
		remaining := keyFieldsLimit - utf8.RuneCountInString(summary.String()) - 1
		if utf8.RuneCountInString(entry) > remaining {
			valueBudget := remaining - utf8.RuneCountInString(separator) - utf8.RuneCountInString(field.name) - 3
			if valueBudget < 2 {
				break
			}
			valuePreview = `"` + truncateAgentRunes(valuePreview, valueBudget-1) + "…\""
			entry = separator + `"` + field.name + `":` + valuePreview
		}
		if utf8.RuneCountInString(entry) > remaining {
			break
		}
		summary.WriteString(entry)
	}
	summary.WriteByte('}')
	preview := summary.String()
	if hasRedactions {
		preview += "; sensitive values: [redacted]"
	}
	if len(other) > 0 {
		encodedOther, err := json.Marshal(other)
		if err == nil {
			const otherArgsLabel = "; other arguments: "
			remaining := previewLimit - utf8.RuneCountInString(preview) - utf8.RuneCountInString(otherArgsLabel)
			if remaining > 0 {
				preview += otherArgsLabel + truncateAgentRunes(string(encodedOther), remaining)
			}
		}
	}
	if utf8.RuneCountInString(preview) > previewLimit {
		return truncateAgentRunes(preview, previewLimit-1) + "…"
	}
	return preview
}

func cloudDSHMCPApprovalFieldPriority(key string) (int, bool) {
	key = strings.ToLower(strings.NewReplacer("_", "", "-", "", " ", "").Replace(key))
	switch {
	case strings.Contains(key, "amount"):
		return 0, true
	case strings.Contains(key, "currency"):
		return 1, true
	case strings.Contains(key, "project"):
		return 2, true
	case strings.Contains(key, "item") || strings.Contains(key, "product"):
		return 3, true
	case strings.Contains(key, "merchant") || strings.Contains(key, "vendor") || strings.Contains(key, "seller"):
		return 4, true
	case strings.Contains(key, "quantity") || key == "qty":
		return 5, true
	case strings.Contains(key, "total") || strings.Contains(key, "price"):
		return 6, true
	case strings.Contains(key, "booking") || strings.Contains(key, "reservation") || strings.Contains(key, "order"):
		return 7, true
	case strings.Contains(key, "checkin") || strings.Contains(key, "checkout") || strings.Contains(key, "date") || strings.Contains(key, "time"):
		return 8, true
	case key == "to" || strings.Contains(key, "recipient"):
		return 9, true
	case strings.Contains(key, "subject") || key == "title":
		return 10, true
	default:
		return 0, false
	}
}

func redactMCPApprovalArguments(value any) bool {
	redacted := false
	switch item := value.(type) {
	case map[string]any:
		for key, nested := range item {
			if sensitiveMCPApprovalKey(key) {
				item[key] = "[redacted]"
				redacted = true
				continue
			}
			redacted = redactMCPApprovalArguments(nested) || redacted
		}
	case []any:
		for _, nested := range item {
			redacted = redactMCPApprovalArguments(nested) || redacted
		}
	}
	return redacted
}

func sensitiveMCPApprovalKey(key string) bool {
	key = strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(key))
	return strings.Contains(key, "token") || strings.Contains(key, "secret") || strings.Contains(key, "password") ||
		strings.Contains(key, "authorization") || strings.Contains(key, "apikey") || key == "cookie" ||
		key == "card" || key == "creditcard" || key == "debitcard" || key == "pan" || key == "ccnumber" ||
		strings.Contains(key, "cardnumber") || strings.Contains(key, "carddetails") || strings.Contains(key, "cardinfo") ||
		strings.Contains(key, "cardcvv") || strings.Contains(key, "cardcvc") ||
		strings.Contains(key, "cvv") || strings.Contains(key, "cvc") || strings.Contains(key, "securitycode") ||
		strings.Contains(key, "cardverification") || strings.Contains(key, "paymentmethod") ||
		strings.Contains(key, "paymentcredential")
}

func sameMCPConnectorApproval(pending *task.PendingRequest, current task.Task, call ModelToolCall, requestHash []byte, fence AgentHostFence) bool {
	return pending != nil && domain.ValidPendingRequestID(pending.ID) && pending.Version > 0 &&
		pending.TaskID == current.ID && pending.Kind == "approval" && pending.CallID == call.CallID &&
		pending.ToolName == call.Name && bytes.Equal(pending.RequestHash, requestHash) && samePendingApprovalFence(pending, fence)
}

func (b *CloudDSHToolBroker) failMCPApprovalMismatch(ctx context.Context, details TaskDetails, call ModelToolCall) (AgentToolResult, error) {
	current := details.Task
	step, err := newMCPToolTaskStep(details, call, task.StepFailed,
		"MCP approval no longer matches", "The external connector call changed after approval; it was not executed.")
	if err != nil {
		return AgentToolResult{}, err
	}
	result := AgentToolResult{Status: AgentToolFailed, Output: "The saved approval does not match this exact external MCP action. It was not executed."}
	if err := b.commitProgress(ctx, current, step, cloneTaskUsage(current.Usage), task.StatusRunning, "", "task.step", map[string]any{
		"tool": call.Name, "operation_status": result.Status, "approval_decision": "mismatch",
	}); err != nil {
		return AgentToolResult{}, err
	}
	return result, nil
}

func (b *CloudDSHToolBroker) executeMCPSource(ctx context.Context, details TaskDetails, call ModelToolCall, arguments json.RawMessage,
	source cloudDSHMCPExecutionSource, recovering bool, checkpointOutput *string) (AgentToolResult, error) {
	return b.executeMCPSourceWithApproval(ctx, details, call, arguments, source, nil, recovering, checkpointOutput)
}

func (b *CloudDSHToolBroker) executeMCPSourceWithApproval(ctx context.Context, details TaskDetails, call ModelToolCall, arguments json.RawMessage,
	source cloudDSHMCPExecutionSource, approval *task.PendingRequest, recovering bool, checkpointOutput *string) (AgentToolResult, error) {
	current := details.Task
	operationStore, ok := b.store.(MCPConnectorOperationStore)
	if !ok || source.client == nil || source.headers == nil {
		return AgentToolResult{}, domain.NewError(domain.CodeUnsupported, "MCP connector execution storage is unavailable")
	}
	var err error
	arguments, err = validateAgentToolArguments(string(arguments))
	if err != nil {
		return AgentToolResult{}, domain.InvalidArgument("tool_call.arguments", "dsh tool arguments are invalid")
	}
	taskRevision, err := currentMCPTaskRevision(current)
	if err != nil {
		return AgentToolResult{}, err
	}
	planStepMetadata, _ := cloudDSHMCPPlanStepMetadataFromContext(ctx)
	if _, err := validateCloudDSHPlanStepSelection(details, planStepMetadata, "MCP operation"); err != nil {
		return AgentToolResult{}, err
	}
	approvalID, approvalVersion := "", int64(0)
	var approvalRequestHash []byte
	if source.connectorID == BuiltinSearchMCPConnectorID {
		if approval != nil || (call.Name != cloudDSHWebSearchToolName && call.Name != cloudDSHWebReadToolName) {
			return AgentToolResult{}, domain.NewError(domain.CodeForbidden, "built-in MCP source is not an approved read-only search tool")
		}
	} else {
		approvalRequestHash, err = cloudDSHMCPApprovalHash(current, *taskRevision, call, arguments, source)
		if err != nil {
			return AgentToolResult{}, err
		}
		if !sameMCPConnectorApproval(approval, current, call, approvalRequestHash, cloudDSHMCPApprovalFence(source)) ||
			approval.Status != task.PendingRequestApproved || approval.Decision != task.PendingDecisionApprove {
			return b.failMCPApprovalMismatch(ctx, details, call)
		}
		approvalID, approvalVersion = approval.ID, approval.Version
	}
	hash, err := agentOperationHash(call.Name, arguments)
	if err != nil {
		return AgentToolResult{}, err
	}
	key := agentOperationKey(call.CallID)
	operation, lookupErr := operationStore.GetMCPConnectorOperation(ctx, current.OwnerID, current.ID, source.connectorID, key)
	hasOperation := lookupErr == nil
	if lookupErr != nil && domain.CodeOf(lookupErr) != domain.CodeNotFound {
		return AgentToolResult{}, lookupErr
	}
	if hasOperation && (operation.TaskID != current.ID || operation.OwnerID != current.OwnerID || operation.ConnectorID != source.connectorID ||
		operation.Key != key || operation.ToolName != call.Name || !bytes.Equal(operation.RequestHash, hash[:]) ||
		operation.ConnectorRevision != source.connectorRevision || operation.CredentialVersion != source.credentialVersion || operation.GrantVersion != source.grantVersion ||
		!sameMCPTaskRevision(operation.TaskRevision, taskRevision) || operation.CallID != call.CallID ||
		operation.ApprovalID != approvalID || operation.ApprovalVersion != approvalVersion ||
		!bytes.Equal(operation.ApprovalRequestHash, approvalRequestHash) ||
		!sameMCPConnectorOperationTaskSnapshot(operation, current)) {
		step, stepErr := newMCPToolTaskStep(details, call, task.StepUnknown,
			"Review MCP connector recovery", "The prior MCP connector operation does not match this exact request.")
		if stepErr != nil {
			return AgentToolResult{}, stepErr
		}
		return b.pauseMCPUnknown(ctx, current, step, current.Usage, key, "The prior MCP connector operation does not match this exact request.")
	}
	if !hasOperation && recovering && checkpointOutput != nil {
		step, stepErr := newMCPToolTaskStep(details, call, task.StepUnknown,
			"Review MCP connector recovery", "A checkpointed MCP result has no matching operation ledger entry.")
		if stepErr != nil {
			return AgentToolResult{}, stepErr
		}
		return b.pauseMCPUnknown(ctx, current, step, current.Usage, key, "A checkpointed MCP result has no matching operation ledger entry.")
	}
	usage := cloneTaskUsage(current.Usage)
	if err := checkRuntimeNonToolBudget(current); err != nil {
		return AgentToolResult{}, err
	}
	if usage.ToolCalls < 0 || usage.ToolCalls > current.Budget.ToolCalls {
		return AgentToolResult{}, domain.NewError(domain.CodeQuotaExceeded, "task execution budget is exhausted")
	}
	step, err := newMCPToolTaskStep(details, call, task.StepRunning,
		"Run cloud dsh MCP tool: "+source.remoteTool, "Checking the task grant, connector version, and call ledger.")
	if err != nil {
		return AgentToolResult{}, err
	}
	if !hasOperation && !recovering {
		if usage.ToolCalls >= current.Budget.ToolCalls {
			step.Status, step.Summary = task.StepWaitingUser, "The task tool call budget is exhausted."
			if err := b.commitProgress(ctx, current, step, usage, task.StatusWaitingUser, "tool_call_budget", "task.waiting_user", nil); err != nil {
				return AgentToolResult{}, err
			}
			return AgentToolResult{Status: AgentToolNeedsUser}, nil
		}
		usage.ToolCalls++
		if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", map[string]any{
			"tool": call.Name, "operation_key": key, "phase": "prepare", "scope": source.scope,
		}); err != nil {
			return AgentToolResult{}, err
		}
		current.Usage = usage
	}
	operationID, err := domain.NewOperationID()
	if err != nil {
		return AgentToolResult{}, fmt.Errorf("generate MCP connector operation ID: %w", err)
	}
	preparedFence := MCPConnectorOperation{
		ID: operationID, TaskID: current.ID, OwnerID: current.OwnerID, ConnectorID: source.connectorID, Key: key,
		TaskRevision: taskRevision, CallID: call.CallID, ApprovalID: approvalID, ApprovalVersion: approvalVersion,
		ApprovalRequestHash: approvalRequestHash,
		ToolName:            call.Name, ConnectorRevision: source.connectorRevision, CredentialVersion: source.credentialVersion,
		GrantVersion: source.grantVersion, LeaseVersion: current.Lease.Version, HostID: current.HostID,
		WorkspaceID: current.WorkspaceID, InputRevision: current.InputRevision,
		WorkspaceCheckpointRevision: current.WorkspaceCheckpointRevision,
		RequestHash:                 hash[:], Status: task.OperationPrepared,
	}
	if hasOperation {
		// A replay keeps the checkpoint captured by the original operation. The
		// store compares it with the current Task and never refreshes this fence.
		preparedFence.BindingVersion = operation.BindingVersion
	} else if current.WorkspaceID != "" {
		binding, err := operationStore.GetWorkspaceBinding(ctx, current.HostID, current.WorkspaceID)
		if err != nil {
			return AgentToolResult{}, err
		}
		if binding.OwnerID != taskWorkspaceOwner(current) || binding.HostID != current.HostID || binding.Workspace.ID != current.WorkspaceID || binding.BindingVersion <= 0 {
			return AgentToolResult{}, domain.NewError(domain.CodeWorkspaceConflict, "Host Workspace binding changed before MCP operation preparation")
		}
		preparedFence.BindingVersion = binding.BindingVersion
	}
	operation, replayed, err := operationStore.PrepareMCPConnectorOperation(ctx, preparedFence, current.Lease.Owner)
	if err != nil {
		if domain.CodeOf(err) == domain.CodeWorkspaceConflict {
			return b.pauseMCPWorkspaceInputChange(ctx, current, step, usage, call.Name)
		}
		return AgentToolResult{}, err
	}
	if recovering && hasOperation && !replayed {
		return b.pauseMCPUnknown(ctx, current, step, usage, key, "The MCP connector operation disappeared during recovery.")
	}
	if operation.ID == "" || operation.TaskID != current.ID || operation.ConnectorID != source.connectorID || operation.Key != key ||
		operation.Status == task.OperationPrepared && operation.LeaseVersion != current.Lease.Version || !bytes.Equal(operation.RequestHash, hash[:]) ||
		!sameMCPConnectorOperationTaskSnapshot(operation, current) || operation.BindingVersion != preparedFence.BindingVersion {
		return b.pauseMCPUnknown(ctx, current, step, usage, key, "The stored MCP connector operation does not match this request.")
	}
	if replayed {
		switch operation.Status {
		case task.OperationSucceeded, task.OperationFailed:
			result, err := cloudDSHMCPResult(operation.Status, operation.Result)
			if err != nil {
				return b.pauseMCPUnknown(ctx, current, step, usage, key, "The stored MCP connector result is invalid.")
			}
			if recovering && checkpointOutput != nil && *checkpointOutput != dshToolResultText(result) {
				return b.pauseMCPUnknown(ctx, current, step, usage, key, "The checkpointed MCP result differs from the exact ledger result.")
			}
			if result.Status == AgentToolNeedsUser {
				return b.pauseMCPUnsupportedResult(ctx, current, step, usage, key, operation.Status)
			}
			return b.commitMCPResult(withReconciledTaskToolActivity(ctx), current, step, usage, call.Name, result)
		case task.OperationUnknown, task.OperationCancelled:
			return b.pauseMCPUnknown(ctx, current, step, usage, key, "The MCP connector operation cannot be replayed safely.")
		case task.OperationDispatched:
			if err := b.markMCPUnknown(ctx, current, operation, "MCP call was interrupted before its result was committed."); err != nil {
				return AgentToolResult{}, err
			}
			return b.pauseMCPUnknown(ctx, current, step, usage, key, "The MCP connector result is unknown; the action will not be replayed.")
		case task.OperationPrepared:
		default:
			return b.pauseMCPUnknown(ctx, current, step, usage, key, "The MCP connector operation has an unsupported ledger state.")
		}
	}
	if recovering && checkpointOutput != nil {
		return b.pauseMCPUnknown(ctx, current, step, usage, key, "The checkpointed MCP result is not backed by a terminal ledger entry.")
	}
	if operation.Status != task.OperationPrepared {
		return b.pauseMCPUnknown(ctx, current, step, usage, key, "The MCP connector operation is not safe to dispatch.")
	}
	headers, err := source.headers(ctx)
	if err != nil {
		return AgentToolResult{}, err
	}
	if metadata, planBound := cloudDSHMCPPlanStepMetadataFromContext(ctx); planBound {
		operation.PlanRevision, operation.PlanStepID = metadata.PlanRevision, metadata.StepID
	}
	if _, err := operationStore.MarkMCPConnectorOperationDispatched(ctx, operation, current.Lease.Owner); err != nil {
		if latest, getErr := operationStore.GetMCPConnectorOperation(ctx, current.OwnerID, current.ID, source.connectorID, key); getErr == nil &&
			(latest.Status == task.OperationCancelled || latest.Status == task.OperationUnknown) {
			return b.pauseMCPNeedsUser(ctx, current, step, usage, key, "The connector grant changed before dispatch.", latest.Status)
		}
		if domain.CodeOf(err) == domain.CodeWorkspaceConflict {
			return b.pauseMCPWorkspaceInputChange(ctx, current, step, usage, call.Name)
		}
		return AgentToolResult{}, err
	}
	ctx = withTaskToolExecutionStart(ctx)
	remoteResult, callErr := source.client.CallTool(ctx, source.endpoint, headers, source.remoteTool, arguments)
	ctx = withTaskToolExecutionEnd(ctx)
	if callErr != nil {
		if latest, getErr := operationStore.GetMCPConnectorOperation(context.WithoutCancel(ctx), current.OwnerID, current.ID, source.connectorID, key); getErr == nil &&
			latest.CancelRequested {
			if markErr := b.markMCPUnknown(ctx, current, operation, "MCP call ended after connector revocation."); markErr != nil {
				return AgentToolResult{}, markErr
			}
			return b.pauseMCPNeedsUser(ctx, current, step, usage, key, "The connector grant or task was revoked while the MCP call was running.", task.OperationUnknown)
		}
		unknownReason := "MCP call outcome could not be confirmed."
		unknownSummary := "The MCP connector result is unknown; the action will not be replayed."
		builtinErrorCategory := ""
		if source.connectorID == BuiltinSearchMCPConnectorID {
			builtinErrorCategory = cloudDSHBuiltinSearchErrorCategory(ctx, callErr)
			unknownReason = "MCP call outcome could not be confirmed (" + builtinErrorCategory + ")."
			unknownSummary = "The MCP connector result is unknown (" + builtinErrorCategory + "); the action will not be replayed."
		}
		if markErr := b.markMCPUnknown(ctx, current, operation, unknownReason); markErr != nil {
			if source.connectorID == BuiltinSearchMCPConnectorID {
				return AgentToolResult{}, fmt.Errorf("built-in web tool outcome could not be recorded (%s): %w", builtinErrorCategory, markErr)
			}
			return AgentToolResult{}, errors.Join(callErr, markErr)
		}
		return b.pauseMCPUnknown(ctx, current, step, usage, key, unknownSummary)
	}
	if source.connectorID == BuiltinSearchMCPConnectorID && remoteResult.IsError {
		remoteResult = cloudDSHBuiltinSearchSafeErrorResult(cloudDSHBuiltinSearchErrorCategoryFromToolResult(remoteResult))
	}
	if source.githubRepository != "" && remoteResult.IsError {
		// Provider error text is not source evidence and may contain sensitive
		// diagnostics. Never add it to the checkpoint, model context or thread.
		remoteResult = MCPConnectorToolResult{IsError: true, Text: []string{
			"GitHub 未返回可核实的结果。请检查当前仓库访问、连接凭据和 GitHub 服务状态。",
		}}
	}
	output, err := encodeCloudDSHMCPOutput(remoteResult)
	if err != nil {
		if markErr := b.markMCPUnknown(ctx, current, operation, "MCP result exceeded the durable output limit."); markErr != nil {
			return AgentToolResult{}, errors.Join(err, markErr)
		}
		return b.pauseMCPUnknown(ctx, current, step, usage, key, "The MCP connector result exceeded its durable output limit.")
	}
	if source.taskContextLimit > 0 {
		output, err = boundCloudDSHMCPContextOutput(output, source.taskContextLimit)
		if err != nil {
			if markErr := b.markMCPUnknown(ctx, current, operation, "MCP result could not be bounded for task context."); markErr != nil {
				return AgentToolResult{}, errors.Join(err, markErr)
			}
			return b.pauseMCPUnknown(ctx, current, step, usage, key, "The MCP connector result could not be bounded for task context.")
		}
	}
	operationStatus := task.OperationSucceeded
	resultStatus := AgentToolSucceeded
	if remoteResult.IsError {
		operationStatus, resultStatus = task.OperationFailed, AgentToolFailed
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentPersistenceTimeout)
	completed, completeErr := operationStore.CompleteMCPConnectorOperation(persistCtx, operation, current.Lease.Owner, operationStatus, output)
	cancel()
	if completeErr != nil {
		latest, getErr := operationStore.GetMCPConnectorOperation(context.WithoutCancel(ctx), current.OwnerID, current.ID, source.connectorID, key)
		if getErr == nil && latest.Status == operationStatus && latest.Result == output {
			// The commit may have succeeded even if its confirmation was lost.
			completed = latest
		} else {
			if getErr == nil && latest.Status == task.OperationDispatched {
				unknownReason := "MCP result could not be committed after the connector returned."
				if latest.CancelRequested {
					unknownReason = "MCP result was discarded after connector authorization was revoked."
				}
				if markErr := b.markMCPUnknown(ctx, current, operation, unknownReason); markErr != nil {
					return AgentToolResult{}, errors.Join(completeErr, markErr)
				}
				if latest.CancelRequested {
					return b.pauseMCPNeedsUser(ctx, current, step, usage, key, "The connector grant or task was revoked while the MCP call was running.", task.OperationUnknown)
				}
			}
			return b.pauseMCPUnknown(ctx, current, step, usage, key, "The MCP call returned, but its result could not be committed safely.")
		}
	}
	if completed.Status != operationStatus || completed.Result != output {
		return b.pauseMCPUnknown(ctx, current, step, usage, key, "The MCP connector result could not be verified in the operation ledger.")
	}
	if remoteResult.UnsupportedContent {
		return b.pauseMCPUnsupportedResult(ctx, current, step, usage, key, operationStatus)
	}
	if ctx.Err() != nil {
		return AgentToolResult{Status: AgentToolUnknown}, ctx.Err()
	}
	completedResult, err := cloudDSHMCPResult(operationStatus, completed.Result)
	if err != nil || completedResult.Status != resultStatus {
		return b.pauseMCPUnknown(ctx, current, step, usage, key, "The MCP connector result could not be reconstructed safely.")
	}
	return b.commitMCPResult(ctx, current, step, usage, call.Name, completedResult)
}

func boundCloudDSHMCPContextOutput(output string, limit int) (string, error) {
	if !utf8.ValidString(output) || limit < 256 {
		return "", errors.New("MCP task context limit is invalid")
	}
	if len(output) <= limit {
		return output, nil
	}
	var value cloudDSHMCPOutput
	if json.Unmarshal([]byte(output), &value) != nil || len(value.Text) > 256 {
		return "", errors.New("MCP task context output is invalid")
	}
	var content strings.Builder
	for _, text := range value.Text {
		if !utf8.ValidString(text) {
			return "", errors.New("MCP task context text is invalid")
		}
		if content.Len() > 0 {
			content.WriteByte('\n')
		}
		content.WriteString(text)
	}
	if len(value.StructuredContent) > 0 {
		if content.Len() > 0 {
			content.WriteByte('\n')
		}
		content.Write(value.StructuredContent)
	}
	for _, resource := range value.Resources {
		if !validCloudDSHMCPStoredResource(resource) {
			return "", errors.New("MCP task context resource is invalid")
		}
		if content.Len() > 0 {
			content.WriteByte('\n')
		}
		content.WriteString("[embedded resource: ")
		content.WriteString(resource.URI)
		content.WriteString("]\n")
		if resource.IsBlob {
			content.WriteString("[binary content omitted from shortened task context]")
		} else {
			content.WriteString(resource.Text)
		}
	}
	body := content.String()
	runes := []rune(body)
	const marker = "\n[page content truncated for task context]"
	low, high := 0, len(runes)
	best := ""
	for low <= high {
		mid := (low + high) / 2
		candidate, err := json.Marshal(cloudDSHMCPOutput{IsError: value.IsError, UnsupportedContent: value.UnsupportedContent,
			Text: []string{string(runes[:mid]) + marker}, Images: value.Images})
		if err != nil {
			return "", errors.New("MCP task context output cannot be encoded")
		}
		if len(candidate) <= limit {
			best = string(candidate)
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	if best == "" {
		return "", errors.New("MCP task context limit is too small")
	}
	return best, nil
}

func taskActorID(value task.Task) string {
	if value.InitiatorID != "" {
		return value.InitiatorID
	}
	return value.OwnerID
}

func authorizeTaskMCPProjectConnector(ctx context.Context, store any, current task.Task, grant TaskMCPConnectorGrant) error {
	if current.ProjectID == "" {
		if grant.ProjectID != "" || grant.ProjectGrantVersion != 0 || grant.ConnectorOwnerID != grant.OwnerID {
			return domain.NewError(domain.CodeForbidden, "personal MCP connector grant has an invalid project scope")
		}
		return nil
	}
	if grant.ProjectID != current.ProjectID || grant.ProjectGrantVersion < 1 {
		return domain.NewError(domain.CodeForbidden, "MCP connector was not granted to this project")
	}
	authorizer, ok := store.(ProjectMCPConnectorAuthorizationStore)
	if !ok {
		return domain.NewError(domain.CodeUnsupported, "project MCP connector authorization is unavailable")
	}
	return authorizer.AuthorizeProjectMCPConnector(ctx, current.ProjectID, taskActorID(current), grant.ConnectorOwnerID,
		grant.ConnectorID, grant.ProjectGrantVersion)
}

func sameMCPConnectorOperationTaskSnapshot(operation MCPConnectorOperation, current task.Task) bool {
	return operation.HostID == current.HostID && operation.WorkspaceID == current.WorkspaceID &&
		sameTaskInputRevision(operation.InputRevision, current.InputRevision) &&
		sameTaskInputRevision(operation.WorkspaceCheckpointRevision, current.WorkspaceCheckpointRevision)
}

func sameMCPTaskRevision(left, right *int64) bool {
	return left == nil && right == nil || left != nil && right != nil && *left == *right
}

func definitionForPinnedMCPTool(raw []byte, connectorID, alias, remoteName string) (MCPConnectorToolDefinition, error) {
	if len(raw) == 0 || len(raw) > maxTaskMCPConnectorToolSchema {
		return MCPConnectorToolDefinition{}, errors.New("MCP tool catalog is missing")
	}
	var tools []MCPConnectorToolDefinition
	if err := json.Unmarshal(raw, &tools); err != nil {
		return MCPConnectorToolDefinition{}, errors.New("MCP tool catalog is invalid")
	}
	for _, tool := range tools {
		if cloudDSHMCPToolName(connectorID, tool.Name) == alias && tool.Name == remoteName {
			return tool, nil
		}
	}
	return MCPConnectorToolDefinition{}, errors.New("MCP tool is not pinned")
}

func sha256Bytes(value []byte) []byte {
	digest := sha256.Sum256(value)
	return digest[:]
}

func encodeCloudDSHMCPOutput(result MCPConnectorToolResult) (string, error) {
	if result.IsError {
		if len(result.Images) != 0 || len(result.Resources) != 0 {
			return "", errors.New("MCP tool output is invalid")
		}
		allowTerminal := len(result.StructuredContent) <= 64<<10
		result = safeCloudDSHMCPToolFailure(result, allowTerminal)
	}
	if len(result.StructuredContent) > 64<<10 || len(result.StructuredContent) != 0 && !validCloudDSHMCPJSON(result.StructuredContent) ||
		len(result.Text) > 256 || len(result.Images) > 1 || len(result.Resources) > 1 ||
		result.UnsupportedContent && (len(result.Images) != 0 || len(result.Resources) != 0) ||
		result.IsError && len(result.Images) != 0 {
		return "", errors.New("MCP tool output is invalid")
	}
	total := 0
	for _, text := range result.Text {
		if len(text) > 64<<10 || !validUTF8(text) {
			return "", errors.New("MCP tool text output is invalid")
		}
		total += len(text)
	}
	total += len(result.StructuredContent)
	images := make([]cloudDSHMCPStoredImage, 0, len(result.Images))
	for _, image := range result.Images {
		if !validCloudDSHMCPImage(image.MediaType, image.Data) {
			return "", errors.New("MCP tool image output is invalid")
		}
		encoded := base64.StdEncoding.EncodeToString(image.Data)
		total += len(encoded)
		images = append(images, cloudDSHMCPStoredImage{MediaType: image.MediaType, DataBase64: encoded})
	}
	resources := make([]cloudDSHMCPStoredResource, 0, len(result.Resources))
	for _, resource := range result.Resources {
		if resource.IsBlob && resource.Text != "" || !resource.IsBlob && len(resource.Blob) != 0 {
			return "", errors.New("MCP embedded resource has ambiguous content")
		}
		stored := cloudDSHMCPStoredResource{URI: resource.URI, MediaType: resource.MediaType, Text: resource.Text, IsBlob: resource.IsBlob}
		if resource.IsBlob {
			stored.BlobBase64 = base64.StdEncoding.EncodeToString(resource.Blob)
		}
		if !validCloudDSHMCPStoredResource(stored) {
			return "", errors.New("MCP embedded resource is invalid")
		}
		total += len(stored.URI) + len(stored.MediaType) + len(stored.Text) + len(stored.BlobBase64)
		resources = append(resources, stored)
	}
	if total > maxAgentToolOutputBytes-1024 {
		return "", errors.New("MCP tool output exceeds its durable limit")
	}
	encoded, err := json.Marshal(cloudDSHMCPOutput{
		IsError: result.IsError, UnsupportedContent: result.UnsupportedContent,
		StructuredContent: append(json.RawMessage(nil), result.StructuredContent...), Text: append([]string(nil), result.Text...), Images: images,
		Resources: resources,
	})
	if err != nil || len(encoded) > maxAgentToolOutputBytes {
		return "", errors.New("MCP tool output exceeds its durable limit")
	}
	return string(encoded), nil
}

func validCloudDSHMCPStoredResource(resource cloudDSHMCPStoredResource) bool {
	if resource.URI == "" || len(resource.URI) > 2048 || !validUTF8(resource.URI) || strings.ContainsAny(resource.URI, "\x00\r\n") ||
		len(resource.MediaType) > 256 || !validUTF8(resource.MediaType) || strings.ContainsAny(resource.MediaType, "\x00\r\n") ||
		len(resource.Text) > 64<<10 || !validUTF8(resource.Text) || len(resource.BlobBase64) > 64<<10 {
		return false
	}
	if !resource.IsBlob {
		return resource.BlobBase64 == ""
	}
	if resource.Text != "" {
		return false
	}
	data, err := base64.StdEncoding.Strict().DecodeString(resource.BlobBase64)
	return err == nil && base64.StdEncoding.EncodeToString(data) == resource.BlobBase64
}

func cloudDSHMCPResult(status task.OperationStatus, output string) (AgentToolResult, error) {
	if (status != task.OperationSucceeded && status != task.OperationFailed) || len(output) == 0 || len(output) > maxAgentToolOutputBytes {
		return AgentToolResult{}, errors.New("MCP operation result is not terminal")
	}
	var value cloudDSHMCPOutput
	if err := json.Unmarshal([]byte(output), &value); err != nil || len(value.Text) > 256 ||
		len(value.StructuredContent) > 64<<10 || len(value.StructuredContent) != 0 && !validCloudDSHMCPJSON(value.StructuredContent) ||
		len(value.Images) > 1 || len(value.Resources) > 1 ||
		value.UnsupportedContent && (len(value.Images) != 0 || len(value.Resources) != 0) ||
		value.IsError && (len(value.Images) != 0 || len(value.Resources) != 0) {
		return AgentToolResult{}, errors.New("MCP operation result is invalid")
	}
	for _, text := range value.Text {
		if len(text) > 64<<10 || !validUTF8(text) {
			return AgentToolResult{}, errors.New("MCP operation result is invalid")
		}
	}
	for _, resource := range value.Resources {
		if !validCloudDSHMCPStoredResource(resource) {
			return AgentToolResult{}, errors.New("MCP operation embedded resource is invalid")
		}
	}
	if (status == task.OperationFailed) != value.IsError {
		return AgentToolResult{}, errors.New("MCP operation result status is inconsistent")
	}
	if status == task.OperationFailed {
		value = safeCloudDSHMCPStoredFailure(value)
		canonical, err := json.Marshal(value)
		if err != nil || len(canonical) > maxAgentToolOutputBytes {
			return AgentToolResult{}, errors.New("MCP operation model output is invalid")
		}
		output = string(canonical)
	}
	images := make([]ModelImage, 0, len(value.Images))
	for _, image := range value.Images {
		data, err := base64.StdEncoding.Strict().DecodeString(image.DataBase64)
		if err != nil || base64.StdEncoding.EncodeToString(data) != image.DataBase64 || !validCloudDSHMCPImage(image.MediaType, data) {
			return AgentToolResult{}, errors.New("MCP operation image result is invalid")
		}
		images = append(images, ModelImage{MediaType: image.MediaType, Data: data})
	}
	if value.UnsupportedContent {
		return AgentToolResult{Status: AgentToolNeedsUser, Output: output}, nil
	}
	toolStatus := AgentToolSucceeded
	if status == task.OperationFailed {
		toolStatus = AgentToolFailed
	}
	if len(images) > 0 {
		value.Images = nil
		value.Text = append(value.Text, "[The connector returned 1 verified image for visual analysis.]")
	}
	modelOutput, err := json.Marshal(value)
	if err != nil || len(modelOutput) > maxAgentToolOutputBytes {
		return AgentToolResult{}, errors.New("MCP operation model output is invalid")
	}
	return AgentToolResult{Status: toolStatus, TerminalForAttempt: cloudDSHMCPTerminalForAttempt(value), Output: string(modelOutput), Images: images}, nil
}

func cloudDSHMCPTerminalForAttempt(value cloudDSHMCPOutput) bool {
	if !value.IsError || value.UnsupportedContent || len(value.StructuredContent) == 0 {
		return false
	}
	var signal struct {
		Code               string `json:"code"`
		TerminalForAttempt bool   `json:"terminal_for_attempt"`
		RetryAfterSeconds  int64  `json:"retry_after_seconds"`
	}
	if json.Unmarshal(value.StructuredContent, &signal) != nil {
		return false
	}
	return signal.Code == "connector_rate_limited" && signal.TerminalForAttempt && signal.RetryAfterSeconds > 0 &&
		signal.RetryAfterSeconds <= maxCloudDSHTerminalRetryAfterSeconds
}

func safeCloudDSHMCPToolFailure(result MCPConnectorToolResult, allowTerminal bool) MCPConnectorToolResult {
	if !result.IsError {
		return result
	}
	safe := MCPConnectorToolResult{IsError: true, UnsupportedContent: result.UnsupportedContent}
	if allowTerminal && cloudDSHMCPTerminalForAttempt(cloudDSHMCPOutput{
		IsError: true, UnsupportedContent: result.UnsupportedContent, StructuredContent: result.StructuredContent,
	}) {
		var signal struct {
			Code               string `json:"code"`
			TerminalForAttempt bool   `json:"terminal_for_attempt"`
			RetryAfterSeconds  int64  `json:"retry_after_seconds"`
		}
		if json.Unmarshal(result.StructuredContent, &signal) == nil {
			safe.StructuredContent, _ = json.Marshal(signal)
			return safe
		}
	}
	for _, category := range []string{
		cloudDSHBuiltinSearchErrorUpstream, cloudDSHBuiltinSearchErrorTimeout,
		cloudDSHBuiltinSearchErrorCanceled, cloudDSHBuiltinSearchErrorTransport,
		cloudDSHBuiltinSearchErrorPolicy, cloudDSHBuiltinSearchErrorTLS,
		cloudDSHBuiltinSearchErrorInvalidURL, cloudDSHBuiltinSearchErrorContent,
		cloudDSHBuiltinSearchErrorConversion, cloudDSHBuiltinSearchErrorHTTP,
		cloudDSHBuiltinSearchErrorDegraded,
	} {
		if len(result.Text) == 1 && result.Text[0] == "error_category: "+category {
			safe.Text = []string{result.Text[0]}
			return safe
		}
	}
	safe.Text = []string{"error_category: connector_tool_error"}
	return safe
}

// MCPConnectorToolFailureCode returns only bounded, server-defined categories
// from a sanitized failed web tool result. It never exposes upstream text.
func MCPConnectorToolFailureCode(toolName, output string) string {
	if toolName != cloudDSHWebSearchToolName && toolName != cloudDSHWebReadToolName {
		return ""
	}
	var result cloudDSHMCPOutput
	if json.Unmarshal([]byte(output), &result) != nil || !result.IsError || len(result.Text) != 1 {
		return ""
	}
	category := strings.TrimPrefix(result.Text[0], "error_category: ")
	if !validCloudDSHBuiltinSearchErrorCategory(category) || result.Text[0] != "error_category: "+category {
		return ""
	}
	return "web_" + category
}

func safeCloudDSHMCPStoredFailure(value cloudDSHMCPOutput) cloudDSHMCPOutput {
	result := safeCloudDSHMCPToolFailure(MCPConnectorToolResult{
		IsError: value.IsError, UnsupportedContent: value.UnsupportedContent,
		StructuredContent: value.StructuredContent, Text: value.Text,
	}, true)
	return cloudDSHMCPOutput{
		IsError: result.IsError, UnsupportedContent: result.UnsupportedContent,
		StructuredContent: append(json.RawMessage(nil), result.StructuredContent...), Text: append([]string(nil), result.Text...),
	}
}

func safeCloudDSHMCPFailureResult(result AgentToolResult) AgentToolResult {
	if result.Status != AgentToolFailed {
		return result
	}
	var value cloudDSHMCPOutput
	if json.Unmarshal([]byte(result.Output), &value) == nil && value.IsError && len(value.Images) == 0 {
		remote := MCPConnectorToolResult{
			IsError: value.IsError, UnsupportedContent: value.UnsupportedContent,
			StructuredContent: value.StructuredContent, Text: value.Text,
		}
		safe := safeCloudDSHMCPToolFailure(remote, result.TerminalForAttempt)
		canonical, err := json.Marshal(cloudDSHMCPOutput{
			IsError: safe.IsError, UnsupportedContent: safe.UnsupportedContent,
			StructuredContent: append(json.RawMessage(nil), safe.StructuredContent...), Text: append([]string(nil), safe.Text...),
		})
		if err == nil {
			result.Output = string(canonical)
			result.TerminalForAttempt = result.TerminalForAttempt && cloudDSHMCPTerminalForAttempt(cloudDSHMCPOutput{
				IsError: safe.IsError, UnsupportedContent: safe.UnsupportedContent, StructuredContent: safe.StructuredContent,
			})
			return result
		}
	}
	result.Output = `{"is_error":true,"text":["error_category: connector_tool_error"]}`
	result.TerminalForAttempt = false
	return result
}

// MCPConnectorTerminalRetryAfterSeconds validates the durable MCP result before
// the Store exposes a safe retry time or admits a retry intent. The task step's
// retry flag alone is never evidence that a connector operation is replayable.
func MCPConnectorTerminalRetryAfterSeconds(encoded string) (int64, bool) {
	if encoded == "" || len(encoded) > maxAgentToolOutputBytes {
		return 0, false
	}
	var value cloudDSHMCPOutput
	if json.Unmarshal([]byte(encoded), &value) != nil || !cloudDSHMCPTerminalForAttempt(value) {
		return 0, false
	}
	var signal struct {
		RetryAfterSeconds int64 `json:"retry_after_seconds"`
	}
	if json.Unmarshal(value.StructuredContent, &signal) != nil || signal.RetryAfterSeconds < 1 ||
		signal.RetryAfterSeconds > maxCloudDSHTerminalRetryAfterSeconds {
		return 0, false
	}
	return signal.RetryAfterSeconds, true
}

func validCloudDSHMCPImage(mediaType string, data []byte) bool {
	if len(data) < 4 || len(data) > maxCloudDSHMCPImageBytes {
		return false
	}
	var width, height int
	switch mediaType {
	case "image/jpeg":
		config, err := jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return false
		}
		width, height = config.Width, config.Height
		if _, err := jpeg.Decode(bytes.NewReader(data)); err != nil {
			return false
		}
	case "image/png":
		config, err := png.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return false
		}
		width, height = config.Width, config.Height
		if _, err := png.Decode(bytes.NewReader(data)); err != nil {
			return false
		}
	default:
		return false
	}
	return width > 0 && width <= maxCloudDSHMCPImageWidth && height > 0 && height <= maxCloudDSHMCPImageHeight
}

func (b *CloudDSHToolBroker) pauseMCPUnsupportedResult(ctx context.Context, current task.Task, step task.Step, usage task.Usage,
	key string, operationStatus task.OperationStatus) (AgentToolResult, error) {
	step.Status, step.Summary = task.StepWaitingUser, "The MCP call completed, but its result contains content this task cannot safely process."
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentPersistenceTimeout)
	defer cancel()
	err := b.commitProgress(persistCtx, current, step, usage, task.StatusWaitingUser, "mcp_result_unsupported", "task.waiting_user", map[string]any{
		"operation_key": key, "operation_status": operationStatus,
	})
	return AgentToolResult{Status: AgentToolNeedsUser}, err
}

func validCloudDSHMCPJSON(raw []byte) bool {
	if len(raw) == 0 || len(raw) > 64<<10 || !validUTF8(string(raw)) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	tokens := 0
	if err := scanAgentJSONValue(decoder, 0, &tokens); err != nil {
		return false
	}
	_, err := decoder.Token()
	return errors.Is(err, io.EOF)
}

func (b *CloudDSHToolBroker) commitMCPResult(ctx context.Context, current task.Task, step task.Step, usage task.Usage, name string, result AgentToolResult) (AgentToolResult, error) {
	if result.Status == AgentToolFailed {
		result = safeCloudDSHMCPFailureResult(result)
	}
	ctx = withTaskToolContentEvidence(ctx, name, result)
	if result.TerminalForAttempt {
		ctx = withTaskToolResultEvidence(ctx, "execute", "connector_rate_limited")
		step.Status, step.Summary = task.StepFailed, "The connector rate limited this attempt; it was not retried."
		metadata := map[string]any{
			"tool": name, "operation_status": result.Status, "reason": "connector_rate_limited",
		}
		if retryAfterSeconds, ok := MCPConnectorTerminalRetryAfterSeconds(result.Output); ok {
			metadata["retry_after_seconds"] = retryAfterSeconds
		}
		if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", metadata); err != nil {
			return AgentToolResult{}, err
		}
		return result, nil
	}
	ctx = withTaskToolResultEvidence(ctx, "execute", "")
	step.Status, step.Summary = task.StepSucceeded, "The cloud dsh MCP tool completed and its result was saved."
	eventDetail := map[string]any{"tool": name, "operation_status": result.Status}
	if result.Status == AgentToolFailed {
		step.Status, step.Summary = task.StepFailed, "The MCP connector reported a definitive tool error."
		ctx = withTaskToolResultEvidence(ctx, "execute", taskToolExecutionFailureReason)
		eventDetail["failure_reason"] = taskToolExecutionFailureReason
	}
	if err := b.commitProgress(ctx, current, step, usage, task.StatusRunning, "", "task.step", eventDetail); err != nil {
		return AgentToolResult{}, err
	}
	return result, nil
}

// FailTerminalToolAttempt records a Task-level failure when the durable DSH
// attempt cannot continue after a connector rate limit. The normal worker
// path now returns the safe failure to the same DSH session so it can choose
// authorized alternatives first; this remains available for an explicitly
// finalized attempt and its user-initiated retry path.
func (b *CloudDSHToolBroker) FailTerminalToolAttempt(ctx context.Context, claimed task.Task, call ModelToolCall) error {
	if call.Name != cloudDSHMCPCallToolName || call.TaskFence == nil {
		return domain.InvalidArgument("terminal_tool_attempt", "terminal MCP result is not bound to a DSH tool call")
	}
	details, err := b.currentTaskDetails(ctx, claimed)
	if err != nil {
		return err
	}
	current, fence := details.Task, call.TaskFence
	if current.Status == task.StatusFailed && current.Result == "The selected connector rate limited this attempt." {
		return nil
	}
	if current.Status != task.StatusRunning || fence.TaskID != current.ID || fence.OwnerID != current.OwnerID ||
		fence.InitiatorID != current.InitiatorID || fence.LeaseOwner != current.Lease.Owner || fence.LeaseVersion != current.Lease.Version ||
		fence.AgentInstanceID != current.AgentInstanceID || fence.AgentGeneration != current.AgentGeneration ||
		fence.AgentRootSessionID != current.AgentSessionID || fence.AuthorizationVersion != current.Authorization.Version {
		return domain.NewError(domain.CodeInvalidState, "terminal MCP result no longer matches the active Task fence")
	}
	var failedStep *task.Step
	for i := range details.Steps {
		step := &details.Steps[i]
		if step.AgentSessionID == fence.AgentSessionID && step.ToolCallKey == call.CallID &&
			step.Status == task.StepFailed && step.TaskRevision != nil && current.CurrentRevision != nil &&
			*step.TaskRevision == *current.CurrentRevision && step.Summary == "The connector rate limited this attempt; it was not retried." &&
			step.FailureReason == "connector_rate_limited" && step.Phase == "execute" &&
			IsMCPConnectorStepRetryTool(step.ToolName) && len(step.RequestDigest) == sha256.Size {
			failedStep = step
			break
		}
	}
	if failedStep == nil {
		return domain.NewError(domain.CodeInvalidState, "terminal MCP result has no matching failed Task step")
	}
	failedStep.Retryable = true
	payload, err := json.Marshal(map[string]any{"status": task.StatusFailed, "reason": "connector_rate_limited"})
	if err != nil {
		return err
	}
	usage := taskUsageForCommit(current.Usage)
	_, err = b.store.CommitTaskProgress(ctx, TaskProgress{
		TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		Status: task.StatusFailed, CurrentStep: failedStep.ID, Result: "The selected connector rate limited this attempt.",
		Usage: usage, Steps: []task.Step{*failedStep},
		Event: task.Event{TaskID: current.ID, Type: "task.result", Payload: payload},
	})
	return err
}

func (b *CloudDSHToolBroker) pauseMCPUnknown(ctx context.Context, current task.Task, step task.Step, usage task.Usage, key, summary string) (AgentToolResult, error) {
	step.Status, step.Summary = task.StepUnknown, summary
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentPersistenceTimeout)
	defer cancel()
	err := b.commitProgress(persistCtx, current, step, usage, task.StatusWaitingUser, "mcp_result_unknown", "task.waiting_user", map[string]any{
		"operation_key": key, "operation_status": task.OperationUnknown,
	})
	return AgentToolResult{Status: AgentToolUnknown}, err
}

func (b *CloudDSHToolBroker) pauseMCPNeedsUser(ctx context.Context, current task.Task, step task.Step, usage task.Usage, key, summary string,
	operationStatus task.OperationStatus) (AgentToolResult, error) {
	step.Status, step.Summary = task.StepUnknown, summary
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentPersistenceTimeout)
	defer cancel()
	err := b.commitProgress(persistCtx, current, step, usage, task.StatusWaitingUser, "mcp_connector_revoked", "task.waiting_user", map[string]any{
		"operation_key": key, "operation_status": operationStatus,
	})
	return AgentToolResult{Status: AgentToolNeedsUser}, err
}

func (b *CloudDSHToolBroker) pauseMCPWorkspaceInputChange(ctx context.Context, current task.Task, step task.Step, usage task.Usage, tool string) (AgentToolResult, error) {
	message := "Workspace changed after this task was submitted. Submit a new task to use the updated files."
	step.Status, step.Summary = task.StepWaitingUser, message
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentPersistenceTimeout)
	defer cancel()
	err := b.commitProgress(persistCtx, current, step, usage, task.StatusWaitingUser, "workspace_input_changed", "task.waiting_user", map[string]any{
		"tool": tool, "message": message,
	})
	return AgentToolResult{Status: AgentToolNeedsUser, WaitingReason: "workspace_input_changed", Output: message}, err
}

func (b *CloudDSHToolBroker) markMCPUnknown(ctx context.Context, current task.Task, operation MCPConnectorOperation, reason string) error {
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentPersistenceTimeout)
	defer cancel()
	store, ok := b.store.(MCPConnectorOperationStore)
	if !ok {
		return domain.NewError(domain.CodeUnsupported, "MCP connector operation storage is unavailable")
	}
	latest, err := store.GetMCPConnectorOperation(persistCtx, current.OwnerID, current.ID, operation.ConnectorID, operation.Key)
	if err == nil && (latest.Status == task.OperationUnknown || latest.Status == task.OperationCancelled) {
		return nil
	}
	if err != nil && domain.CodeOf(err) != domain.CodeNotFound {
		return err
	}
	return store.MarkMCPConnectorOperationUnknown(persistCtx, operation, current.Lease.Owner, reason)
}
