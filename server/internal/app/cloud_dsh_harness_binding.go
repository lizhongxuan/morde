package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

const CloudDSHHarnessBindingVersion = 2

// CloudDSHHarnessBinding is a server-built projection for one Task revision.
// It describes the current request boundary, exact capability catalog, and
// any prior obligations supplied only as historical rebase context; it does
// not grant authority or certify that requirements have been met.
type CloudDSHHarnessBinding struct {
	Version                     int                               `json:"version"`
	TaskID                      string                            `json:"task_id"`
	OwnerID                     string                            `json:"owner_id"`
	InitiatorID                 string                            `json:"initiator_id"`
	ProjectID                   string                            `json:"project_id,omitempty"`
	ConversationID              string                            `json:"conversation_id"`
	TaskRevision                int64                             `json:"task_revision"`
	OriginMessageID             string                            `json:"origin_message_id,omitempty"`
	ObjectiveSHA256             string                            `json:"objective_sha256"`
	AuthorizationVersion        int64                             `json:"authorization_version"`
	AuthorizationExpiresAt      string                            `json:"authorization_expires_at,omitempty"`
	AuthorizationScopes         []string                          `json:"authorization_scopes"`
	HostID                      string                            `json:"host_id,omitempty"`
	ApplicationID               string                            `json:"application_id,omitempty"`
	WorkspaceID                 string                            `json:"workspace_id,omitempty"`
	WorkspaceRevision           *int64                            `json:"workspace_revision,omitempty"`
	WorkspaceCheckpointRevision *int64                            `json:"workspace_checkpoint_revision,omitempty"`
	CapabilityCatalogSHA256     string                            `json:"capability_catalog_sha256"`
	Capabilities                []CloudDSHHarnessCapability       `json:"capabilities"`
	PlanRevision                int64                             `json:"plan_revision,omitempty"`
	RequirementManifestDigest   string                            `json:"requirement_manifest_digest,omitempty"`
	RequirementManifestState    string                            `json:"requirement_manifest_state"`
	EvidenceRequirements        []task.PlanVerificationObligation `json:"evidence_requirements"`
	PriorRequirementSet         *CloudDSHPriorRequirementSet      `json:"prior_requirement_set,omitempty"`
}

// CloudDSHPriorRequirementSet gives the current root Agent a bounded view of
// explicit obligations from the latest earlier Task plan. Its presence never
// makes old evidence current or confirms that the prior set was complete.
type CloudDSHPriorRequirementSet struct {
	TaskRevision   int64                             `json:"task_revision"`
	PlanRevision   int64                             `json:"plan_revision"`
	State          string                            `json:"state"`
	ManifestSHA256 string                            `json:"manifest_sha256,omitempty"`
	Requirements   []task.PlanVerificationObligation `json:"requirements"`
}

type CloudDSHHarnessCapability struct {
	Name          string `json:"name"`
	RequiredScope string `json:"required_scope,omitempty"`
}

// BuildCloudDSHHarnessBinding creates the minimum binding for Worker test
// executors which do not expose a store-backed Broker. Production Brokers use
// ResolveHarnessBinding below to add the current plan requirements.
func BuildCloudDSHHarnessBinding(value task.Task, capabilities []AgentToolDefinition) (CloudDSHHarnessBinding, error) {
	if !domain.ValidTaskID(value.ID) || !domain.ValidUserID(value.OwnerID) || !domain.ValidUserID(value.InitiatorID) ||
		!domain.ValidConversationID(value.ConversationID) || value.Authorization.Version < 1 ||
		(value.Authorization.ExpiresAt != nil && !value.Authorization.ExpiresAt.After(time.Now())) {
		return CloudDSHHarnessBinding{}, domain.NewError(domain.CodeInvalidState, "current Task binding is unavailable")
	}
	revision := int64(0)
	if value.CurrentRevision != nil {
		if *value.CurrentRevision < 0 {
			return CloudDSHHarnessBinding{}, domain.NewError(domain.CodeInvalidState, "current Task revision is invalid")
		}
		revision = *value.CurrentRevision
	}
	if value.DesiredRevision != nil && *value.DesiredRevision != revision {
		return CloudDSHHarnessBinding{}, domain.NewError(domain.CodeConflict, "current Task revision is changing")
	}
	if value.Objective == "" {
		return CloudDSHHarnessBinding{}, domain.NewError(domain.CodeInvalidState, "current Task request is unavailable")
	}

	capabilities = append([]AgentToolDefinition(nil), capabilities...)
	sort.Slice(capabilities, func(i, j int) bool { return capabilities[i].Name < capabilities[j].Name })
	bindingCapabilities := make([]CloudDSHHarnessCapability, 0, len(capabilities))
	catalog := make([]struct {
		Name          string          `json:"name"`
		Description   string          `json:"description"`
		Parameters    json.RawMessage `json:"parameters"`
		RequiredScope string          `json:"required_scope,omitempty"`
		ConnectorID   string          `json:"connector_id,omitempty"`
		RemoteTool    string          `json:"remote_tool,omitempty"`
	}, 0, len(capabilities))
	for index, definition := range capabilities {
		if !agentToolNamePattern.MatchString(definition.Name) || len(definition.Description) > 4096 ||
			!validAgentJSONObject(definition.Parameters, maxAgentToolSchemaBytes) ||
			(index > 0 && capabilities[index-1].Name == definition.Name) {
			return CloudDSHHarnessBinding{}, domain.NewError(domain.CodeInvalidState, "authorized Task capability catalog is invalid")
		}
		if definition.RequiredScope != "" && !identity.ValidScope(definition.RequiredScope) {
			return CloudDSHHarnessBinding{}, domain.NewError(domain.CodeInvalidState, "authorized Task capability scope is invalid")
		}
		requiredScope := string(definition.RequiredScope)
		bindingCapabilities = append(bindingCapabilities, CloudDSHHarnessCapability{Name: definition.Name, RequiredScope: requiredScope})
		catalog = append(catalog, struct {
			Name          string          `json:"name"`
			Description   string          `json:"description"`
			Parameters    json.RawMessage `json:"parameters"`
			RequiredScope string          `json:"required_scope,omitempty"`
			ConnectorID   string          `json:"connector_id,omitempty"`
			RemoteTool    string          `json:"remote_tool,omitempty"`
		}{Name: definition.Name, Description: definition.Description, Parameters: definition.Parameters,
			RequiredScope: requiredScope, ConnectorID: definition.MCPConnectorID, RemoteTool: definition.MCPRemoteToolName})
	}
	catalogJSON, err := json.Marshal(catalog)
	if err != nil {
		return CloudDSHHarnessBinding{}, domain.NewError(domain.CodeInvalidState, "authorized Task capability catalog could not be summarized")
	}
	catalogDigest := sha256.Sum256(catalogJSON)
	objectiveDigest := sha256.Sum256([]byte(value.Objective))
	scopes := append([]string{}, value.Authorization.Scopes...)
	sort.Strings(scopes)
	for index, scope := range scopes {
		if scope == "" || index > 0 && scopes[index-1] == scope {
			return CloudDSHHarnessBinding{}, domain.NewError(domain.CodeInvalidState, "current Task authorization scopes are invalid")
		}
	}
	binding := CloudDSHHarnessBinding{
		Version: CloudDSHHarnessBindingVersion, TaskID: value.ID, OwnerID: value.OwnerID,
		InitiatorID: value.InitiatorID, ProjectID: value.ProjectID, ConversationID: value.ConversationID,
		TaskRevision: revision, ObjectiveSHA256: hex.EncodeToString(objectiveDigest[:]),
		AuthorizationVersion: value.Authorization.Version, AuthorizationScopes: scopes,
		HostID: value.HostID, ApplicationID: value.ApplicationID, WorkspaceID: value.WorkspaceID,
		WorkspaceRevision: value.InputRevision, WorkspaceCheckpointRevision: value.WorkspaceCheckpointRevision,
		CapabilityCatalogSHA256: hex.EncodeToString(catalogDigest[:]), Capabilities: bindingCapabilities,
		RequirementManifestState: "unavailable", EvidenceRequirements: []task.PlanVerificationObligation{},
	}
	if value.Authorization.ExpiresAt != nil {
		binding.AuthorizationExpiresAt = value.Authorization.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	if value.ConversationContext != nil && domain.ValidMessageID(value.ConversationContext.OriginMessageID) {
		binding.OriginMessageID = value.ConversationContext.OriginMessageID
	}
	return binding, nil
}

type CloudDSHHarnessBindingResolver interface {
	ResolveHarnessBinding(context.Context, task.Task, []AgentToolDefinition) (CloudDSHHarnessBinding, error)
}

// ResolveHarnessBinding re-reads the current authorized Task snapshot before
// projecting its same-revision plan. A stale Task, stale plan, or changed
// authorization cannot be mixed into the DSH start/resume frame.
func (b *CloudDSHToolBroker) ResolveHarnessBinding(ctx context.Context, claimed task.Task,
	capabilities []AgentToolDefinition) (CloudDSHHarnessBinding, error) {
	details, err := b.currentServerTask(ctx, claimed)
	if err != nil {
		return CloudDSHHarnessBinding{}, err
	}
	current := details.Task
	if current.CurrentRevision == nil || claimed.CurrentRevision == nil || *current.CurrentRevision != *claimed.CurrentRevision ||
		current.DesiredRevision == nil || *current.DesiredRevision != *current.CurrentRevision ||
		!sameCloudDSHAuthorization(current.Authorization, claimed.Authorization) {
		return CloudDSHHarnessBinding{}, domain.NewError(domain.CodeConflict, "Task revision or authorization changed before DSH start")
	}
	binding, err := BuildCloudDSHHarnessBinding(current, capabilities)
	if err != nil {
		return CloudDSHHarnessBinding{}, err
	}
	if plan := details.Plan; plan != nil && plan.TaskRevision == *current.CurrentRevision {
		if err := plan.Validate(); err != nil {
			return CloudDSHHarnessBinding{}, domain.NewError(domain.CodeInvalidState, "current Task plan is invalid")
		}
		binding.PlanRevision = plan.Revision
		if manifest := plan.RequirementManifest; manifest != nil {
			digest, digestErr := plan.RequirementManifestDigest()
			if digestErr != nil || digest != manifest.Digest {
				return CloudDSHHarnessBinding{}, domain.NewError(domain.CodeInvalidState, "current Task requirement manifest is invalid")
			}
			binding.RequirementManifestDigest = digest
			binding.EvidenceRequirements = append([]task.PlanVerificationObligation(nil), manifest.Obligations...)
			binding.RequirementManifestState = "candidate"
			confirmation := details.RequirementManifestConfirmation
			if confirmation != nil && confirmation.TaskID == current.ID && confirmation.TaskRevision == plan.TaskRevision &&
				confirmation.PlanRevision == plan.Revision && confirmation.ManifestDigest == digest &&
				confirmation.TaskAuthorizationVersion == current.Authorization.Version && confirmation.RequirementsCompleteAttested {
				binding.RequirementManifestState = "confirmed"
			}
		}
	}
	if previous := details.PreviousRevisionPlan; previous != nil {
		if err := previous.Validate(); err != nil || previous.TaskRevision >= *current.CurrentRevision {
			return CloudDSHHarnessBinding{}, domain.NewError(domain.CodeInvalidState, "previous Task plan is invalid")
		}
		prior := &CloudDSHPriorRequirementSet{TaskRevision: previous.TaskRevision, PlanRevision: previous.Revision,
			State: "unavailable", Requirements: []task.PlanVerificationObligation{}}
		if manifest := previous.RequirementManifest; manifest != nil {
			digest, digestErr := previous.RequirementManifestDigest()
			if digestErr != nil || digest != manifest.Digest {
				return CloudDSHHarnessBinding{}, domain.NewError(domain.CodeInvalidState, "previous Task requirement manifest is invalid")
			}
			prior.State = "candidate"
			prior.ManifestSHA256 = digest
			prior.Requirements = append([]task.PlanVerificationObligation(nil), manifest.Obligations...)
		}
		binding.PriorRequirementSet = prior
	}
	return binding, nil
}
