package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strings"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/identity"
)

type ModelConnectionRecord struct {
	ID                          string
	OwnerID                     string
	Name                        string
	BaseURL                     string
	ModelName                   string
	MaxOutputTokens             *int
	MaxOutputOverrideTokens     *int
	MaxOutputSource             ModelMaxOutputSource
	MaxOutputResolvedAt         *time.Time
	MaxOutputCatalogVersion     *string
	MaxOutputSourceURL          *string
	ContextWindowTokens         *int
	ContextWindowOverrideTokens *int
	ContextWindowSource         ModelContextWindowSource
	ContextWindowResolvedAt     *time.Time
	ContextWindowCatalogVersion *string
	APIKeyCipher                []byte
	Capabilities                ModelCapabilities
	CheckedAt                   *time.Time
	CreatedAt                   time.Time
	UpdatedAt                   time.Time
}

type ModelConnectionStore interface {
	CreateModelConnection(context.Context, ModelConnectionRecord) (ModelConnectionRecord, error)
	ListModelConnections(context.Context, string) ([]ModelConnectionRecord, error)
	GetModelConnection(context.Context, string) (ModelConnectionRecord, error)
	UpdateModelConnection(context.Context, ModelConnectionRecord) (ModelConnectionRecord, error)
	DeleteModelConnection(context.Context, string) error
}

type ModelDefaultReader interface {
	GetAdminModelDefault(context.Context) (AdminModelDefaultRecord, error)
}

type ModelConnectionView struct {
	ID                          string
	Name                        string
	BaseURL                     string
	ModelName                   string
	MaxOutputTokens             *int
	MaxOutputOverrideTokens     *int
	MaxOutputSource             ModelMaxOutputSource
	MaxOutputResolvedAt         *time.Time
	MaxOutputCatalogVersion     *string
	MaxOutputSourceURL          *string
	ContextWindowTokens         *int
	ContextWindowOverrideTokens *int
	ContextWindowSource         ModelContextWindowSource
	ContextWindowResolvedAt     *time.Time
	ContextWindowCatalogVersion *string
	Shared                      bool
	HasAPIKey                   bool
	Capabilities                ModelCapabilities
	CheckedAt                   *time.Time
	CreatedAt                   time.Time
	UpdatedAt                   time.Time
}

type ModelConfigurationStatus string

const (
	ModelConfigurationConfigured    ModelConfigurationStatus = "configured"
	ModelConfigurationNotConfigured ModelConfigurationStatus = "not_configured"
	ModelConfigurationUnknown       ModelConfigurationStatus = "unknown"
)

// ModelConnectionsConfigurationStatus reports saved configuration, independently of capability probes.
func ModelConnectionsConfigurationStatus(items []ModelConnectionView) ModelConfigurationStatus {
	if len(items) == 0 {
		return ModelConfigurationNotConfigured
	}
	for _, item := range items {
		if item.HasAPIKey {
			return ModelConfigurationConfigured
		}
	}
	return ModelConfigurationUnknown
}

type ModelConnectionCommand struct {
	Name                         string
	BaseURL                      string
	ModelName                    string
	MaxOutputOverrideTokens      *int
	MaxOutputOverridePresent     bool
	ContextWindowOverrideTokens  *int
	ContextWindowOverridePresent bool
	LegacyContextWindowTokens    *int
	LegacyContextWindowPresent   bool
	APIKey                       string
	Shared                       bool
}

type ModelContextWindowSource string

const MaxModelContextWindowTokens = 2_000_000

const (
	ModelContextWindowUnknown          ModelContextWindowSource = "unknown"
	ModelContextWindowOverride         ModelContextWindowSource = "override"
	ModelContextWindowLegacyManual     ModelContextWindowSource = "legacy_manual"
	ModelContextWindowProviderMetadata ModelContextWindowSource = "provider_metadata"
	ModelContextWindowModelCatalog     ModelContextWindowSource = "model_catalog"
	ModelContextWindowProviderError    ModelContextWindowSource = "provider_error"
)

type ModelConnectionService struct {
	store       ModelConnectionStore
	defaults    ModelDefaultReader
	sealer      *Sealer
	client      ModelClient
	allowedHost map[string]struct{}
}

func NewModelConnectionService(store ModelConnectionStore, sealer *Sealer, client ModelClient, allowedHosts []string) (*ModelConnectionService, error) {
	if store == nil || sealer == nil || client == nil || len(allowedHosts) == 0 {
		return nil, fmt.Errorf("model connection dependencies and allowed hosts are required")
	}
	defaults, ok := store.(ModelDefaultReader)
	if !ok {
		return nil, fmt.Errorf("admin default model storage is required")
	}
	allowed := make(map[string]struct{}, len(allowedHosts))
	for _, host := range allowedHosts {
		host = strings.ToLower(strings.TrimSpace(host))
		if !validAllowedModelHost(host) {
			return nil, fmt.Errorf("model outbound allowlist contains an invalid host")
		}
		allowed[host] = struct{}{}
	}
	return &ModelConnectionService{store: store, defaults: defaults, sealer: sealer, client: client, allowedHost: allowed}, nil
}

func (s *ModelConnectionService) List(ctx context.Context, principal identity.Principal) ([]ModelConnectionView, error) {
	if err := validateModelListPrincipal(principal); err != nil {
		return nil, err
	}
	records, err := s.store.ListModelConnections(ctx, principal.UserID)
	if err != nil {
		return nil, err
	}
	views := make([]ModelConnectionView, 0, len(records))
	for _, record := range records {
		if record.OwnerID != "" && record.OwnerID != principal.UserID {
			continue
		}
		views = append(views, modelConnectionView(record))
	}
	sort.Slice(views, func(i, j int) bool {
		if views[i].Shared != views[j].Shared {
			return views[i].Shared
		}
		return views[i].Name < views[j].Name
	})
	return views, nil
}

// SelectIndependentTaskValidationReviewModel prefers the Task's exact model
// when the caller has a locked acceptance, current candidate and verified run
// receipts. Otherwise it requires a different catalog-verified family.
func (s *ModelConnectionService) SelectIndependentTaskValidationReviewModel(ctx context.Context, ownerID string,
	execution TaskValidationReviewModel, allowSameModel bool) (TaskValidationReviewModelSelection, error) {
	if ctx == nil || !domain.ValidUserID(ownerID) || !validTaskValidationReviewModel(execution) {
		return TaskValidationReviewModelSelection{}, domain.InvalidArgument("task_validation_review_model", "Task validation review model selection is invalid")
	}
	records, err := s.store.ListModelConnections(ctx, ownerID)
	if err != nil {
		return TaskValidationReviewModelSelection{}, err
	}
	sort.Slice(records, func(i, j int) bool {
		if (records[i].OwnerID == "") != (records[j].OwnerID == "") {
			return records[i].OwnerID == ""
		}
		return records[i].ID < records[j].ID
	})
	var sameModel, crossFamily *TaskValidationReviewModelSelection
	for _, record := range records {
		if !canUseModelConnection(identity.Principal{UserID: ownerID}, record) || record.CheckedAt == nil || !record.Capabilities.Text {
			continue
		}
		modelIdentity, ok := ResolveTaskValidationModelIdentity(record.BaseURL, record.ModelName, record.ModelName)
		if !ok || modelIdentity.CatalogVersion != execution.Identity.CatalogVersion {
			continue
		}
		if allowSameModel && taskValidationModelIdentityRouteKey(record.BaseURL) == taskValidationModelIdentityRouteKey(execution.Endpoint) &&
			record.ModelName == execution.ConfiguredModel && record.ModelName == execution.ReportedModel && modelIdentity == execution.Identity {
			selection := TaskValidationReviewModelSelection{ConnectionID: record.ID, Mode: TaskValidationReviewSameModel}
			sameModel = &selection
			break
		}
		if modelIdentity.Family != execution.Identity.Family && crossFamily == nil {
			selection := TaskValidationReviewModelSelection{ConnectionID: record.ID, Mode: TaskValidationReviewCrossFamily}
			crossFamily = &selection
		}
	}
	if sameModel != nil {
		return *sameModel, nil
	}
	if crossFamily != nil {
		return *crossFamily, nil
	}
	return TaskValidationReviewModelSelection{}, domain.NewError(domain.CodeUnsupported, "no catalog-verified independent reviewer model is available")
}

func validateModelListPrincipal(principal identity.Principal) error {
	return validateModelAccountPrincipal(principal)
}

func (s *ModelConnectionService) Get(ctx context.Context, principal identity.Principal, id string) (ModelConnectionView, error) {
	if err := validateModelAccountPrincipal(principal); err != nil {
		return ModelConnectionView{}, err
	}
	if !domain.ValidModelConnectionID(id) {
		return ModelConnectionView{}, domain.NewError(domain.CodeNotFound, "model connection not found")
	}
	record, err := s.store.GetModelConnection(ctx, id)
	if err != nil {
		return ModelConnectionView{}, err
	}
	if !canUseModelConnection(principal, record) {
		return ModelConnectionView{}, domain.NewError(domain.CodeNotFound, "model connection not found")
	}
	return modelConnectionView(record), nil
}

func (s *ModelConnectionService) Create(ctx context.Context, principal identity.Principal, command ModelConnectionCommand) (ModelConnectionView, error) {
	if err := validateModelAccountPrincipal(principal); err != nil {
		return ModelConnectionView{}, err
	}
	if command.Shared && !principal.Role.IsAdmin() {
		return ModelConnectionView{}, domain.NewError(domain.CodeForbidden, "administrator role required for shared model connections")
	}
	if err := validateModelConnectionCommand(command, s.allowedHost, true); err != nil {
		return ModelConnectionView{}, err
	}
	override, source, err := explicitContextWindowOverride(command)
	if err != nil {
		return ModelConnectionView{}, err
	}
	baseURL := strings.TrimRight(strings.TrimSpace(command.BaseURL), "/")
	modelName := strings.TrimSpace(command.ModelName)
	if err := rejectDefaultModelContextOverride(baseURL, modelName, override); err != nil {
		return ModelConnectionView{}, err
	}
	maxOutputOverride, err := explicitModelMaxOutputOverride(command)
	if err != nil {
		return ModelConnectionView{}, err
	}
	if err := rejectSystemModelMaxOutputOverride(baseURL, modelName, maxOutputOverride); err != nil {
		return ModelConnectionView{}, err
	}
	id, err := domain.NewModelConnectionID()
	if err != nil {
		return ModelConnectionView{}, fmt.Errorf("generate model connection id: %w", err)
	}
	ciphertext, err := s.sealer.Seal([]byte(command.APIKey))
	if err != nil {
		return ModelConnectionView{}, fmt.Errorf("encrypt model API key: %w", err)
	}
	ownerID := principal.UserID
	if command.Shared {
		ownerID = ""
	}
	if ownerID == "" && maxOutputOverride != nil {
		return ModelConnectionView{}, domain.InvalidArgument("max_output_override_tokens", "max output override is only available for personal custom model connections")
	}
	record := ModelConnectionRecord{
		ID: id, OwnerID: ownerID, Name: strings.TrimSpace(command.Name), BaseURL: baseURL,
		ModelName: modelName, MaxOutputTokens: copyInt(maxOutputOverride), MaxOutputOverrideTokens: copyInt(maxOutputOverride),
		ContextWindowTokens:         copyInt(override),
		ContextWindowOverrideTokens: copyInt(override), ContextWindowSource: source, APIKeyCipher: ciphertext,
	}
	applyModelContextCapacity(&record, time.Now().UTC())
	applyModelMaxOutputCapacity(&record, time.Now().UTC())
	record, err = s.store.CreateModelConnection(ctx, record)
	if err != nil {
		return ModelConnectionView{}, err
	}
	return modelConnectionView(record), nil
}

func (s *ModelConnectionService) Update(ctx context.Context, principal identity.Principal, id string, command ModelConnectionCommand) (ModelConnectionView, error) {
	if err := validateModelAccountPrincipal(principal); err != nil {
		return ModelConnectionView{}, err
	}
	if !domain.ValidModelConnectionID(id) {
		return ModelConnectionView{}, domain.NewError(domain.CodeNotFound, "model connection not found")
	}
	current, err := s.store.GetModelConnection(ctx, id)
	if err != nil {
		return ModelConnectionView{}, err
	}
	if !canManageModelConnection(principal, current) {
		return ModelConnectionView{}, domain.NewError(domain.CodeNotFound, "model connection not found")
	}
	command.Shared = current.OwnerID == ""
	if err := validateModelConnectionCommand(command, s.allowedHost, false); err != nil {
		return ModelConnectionView{}, err
	}
	routeChanged := strings.TrimRight(strings.TrimSpace(command.BaseURL), "/") != current.BaseURL || strings.TrimSpace(command.ModelName) != current.ModelName
	keyChanged := command.APIKey != ""
	if command.APIKey != "" {
		if err := validateAPIKey(command.APIKey); err != nil {
			return ModelConnectionView{}, err
		}
		current.APIKeyCipher, err = s.sealer.Seal([]byte(command.APIKey))
		if err != nil {
			return ModelConnectionView{}, fmt.Errorf("encrypt model API key: %w", err)
		}
	}
	requestedOverride, requestedSource, err := explicitContextWindowOverride(command)
	if err != nil {
		return ModelConnectionView{}, err
	}
	requestedMaxOutputOverride, err := explicitModelMaxOutputOverride(command)
	if err != nil {
		return ModelConnectionView{}, err
	}
	if command.MaxOutputOverridePresent {
		if err := rejectSystemModelMaxOutputOverride(strings.TrimRight(strings.TrimSpace(command.BaseURL), "/"), strings.TrimSpace(command.ModelName), requestedMaxOutputOverride); err != nil {
			return ModelConnectionView{}, err
		}
		if current.OwnerID == "" && requestedMaxOutputOverride != nil {
			return ModelConnectionView{}, domain.InvalidArgument("max_output_override_tokens", "max output override is only available for personal custom model connections")
		}
	}
	if command.ContextWindowOverridePresent || command.LegacyContextWindowPresent {
		if err := rejectDefaultModelContextOverride(strings.TrimRight(strings.TrimSpace(command.BaseURL), "/"), strings.TrimSpace(command.ModelName), requestedOverride); err != nil {
			return ModelConnectionView{}, err
		}
	}
	current.Name = strings.TrimSpace(command.Name)
	current.BaseURL = strings.TrimRight(strings.TrimSpace(command.BaseURL), "/")
	current.ModelName = strings.TrimSpace(command.ModelName)
	switch {
	case command.ContextWindowOverridePresent || command.LegacyContextWindowPresent:
		current.ContextWindowOverrideTokens = copyInt(requestedOverride)
		current.ContextWindowTokens = copyInt(requestedOverride)
		current.ContextWindowSource = requestedSource
		current.ContextWindowResolvedAt = nil
		current.ContextWindowCatalogVersion = nil
	case routeChanged:
		current.ContextWindowOverrideTokens = nil
		current.ContextWindowTokens = nil
		current.ContextWindowSource = ModelContextWindowUnknown
		current.ContextWindowResolvedAt = nil
		current.ContextWindowCatalogVersion = nil
	case keyChanged && current.ContextWindowOverrideTokens == nil:
		current.ContextWindowTokens = nil
		current.ContextWindowSource = ModelContextWindowUnknown
		current.ContextWindowResolvedAt = nil
		current.ContextWindowCatalogVersion = nil
	}
	switch {
	case command.MaxOutputOverridePresent:
		current.MaxOutputOverrideTokens = copyInt(requestedMaxOutputOverride)
		current.MaxOutputTokens = copyInt(requestedMaxOutputOverride)
		current.MaxOutputSource = ModelMaxOutputOverride
		current.MaxOutputResolvedAt = nil
		current.MaxOutputCatalogVersion = nil
		current.MaxOutputSourceURL = nil
	case routeChanged:
		current.MaxOutputTokens = nil
		current.MaxOutputOverrideTokens = nil
		current.MaxOutputSource = ModelMaxOutputUnknown
		current.MaxOutputResolvedAt = nil
		current.MaxOutputCatalogVersion = nil
		current.MaxOutputSourceURL = nil
	}
	if routeChanged || keyChanged {
		current.Capabilities = ModelCapabilities{ModelID: current.ID}
		current.CheckedAt = nil
	}
	if routeChanged || keyChanged || command.ContextWindowOverridePresent || command.LegacyContextWindowPresent || modelContextWindowCapacityNeedsRefresh(current) {
		applyModelContextCapacity(&current, time.Now().UTC())
	}
	if routeChanged || keyChanged || command.MaxOutputOverridePresent || modelMaxOutputCapacityNeedsRefresh(current) {
		applyModelMaxOutputCapacity(&current, time.Now().UTC())
	}
	updated, err := s.store.UpdateModelConnection(ctx, current)
	if err != nil {
		return ModelConnectionView{}, err
	}
	return modelConnectionView(updated), nil
}

func (s *ModelConnectionService) Delete(ctx context.Context, principal identity.Principal, id string) error {
	if err := validateModelAccountPrincipal(principal); err != nil {
		return err
	}
	if !domain.ValidModelConnectionID(id) {
		return domain.NewError(domain.CodeNotFound, "model connection not found")
	}
	current, err := s.store.GetModelConnection(ctx, id)
	if err != nil {
		return err
	}
	if !canManageModelConnection(principal, current) {
		return domain.NewError(domain.CodeNotFound, "model connection not found")
	}
	return s.store.DeleteModelConnection(ctx, id)
}

func (s *ModelConnectionService) Check(ctx context.Context, principal identity.Principal, id string) (ModelCapabilities, error) {
	if err := validateModelAccountPrincipal(principal); err != nil {
		return ModelCapabilities{}, err
	}
	if !domain.ValidModelConnectionID(id) {
		return ModelCapabilities{}, domain.NewError(domain.CodeNotFound, "model connection not found")
	}
	return ModelCapabilities{}, domain.NewError(domain.CodeUnsupported, "model checks require the metered model gateway")
}

func modelConnectionCheckError(err error) error {
	var clientErr *ModelClientError
	if !errors.As(err, &clientErr) {
		return err
	}
	code := domain.CodeUpstreamError
	switch clientErr.Kind {
	case ModelErrorRateLimited:
		code = domain.CodeRateLimited
	case ModelErrorTimeout:
		code = domain.CodeUpstreamTimeout
	}
	result := domain.NewError(code, "model connection check failed")
	result.Details["reason"] = string(clientErr.Kind)
	if clientErr.Kind == ModelErrorRateLimited && clientErr.Stage == "provider_status" {
		if clientErr.RetryAfter > 0 {
			result.RetryAfter = clientErr.RetryAfter
		}
		if clientErr.RetryAfterExceedsDurableHorizon {
			result.Details["retry_after_exceeds_durable_horizon"] = "true"
		}
	}
	switch clientErr.Stage {
	case "client_validation", "provider_status":
		result.Details["stage"] = clientErr.Stage
	}
	switch clientErr.ProviderCode {
	case "insufficient_quota", "billing_hard_limit_reached", "invalid_api_key", "rate_limit_exceeded", "model_not_found",
		"invalid_request_error", "unsupported_parameter", "context_length_exceeded", "permission_denied", "server_error":
		result.Details["provider_code"] = clientErr.ProviderCode
	}
	return result
}

func (s *ModelConnectionService) IsConfiguredModel(ctx context.Context, ownerID, modelID string) (bool, error) {
	if !domain.ValidUserID(ownerID) || !domain.ValidModelConnectionID(modelID) {
		return false, nil
	}
	record, err := s.store.GetModelConnection(ctx, modelID)
	if domain.CodeOf(err) == domain.CodeNotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if record.OwnerID != "" && record.OwnerID != ownerID {
		return false, nil
	}
	return len(record.APIKeyCipher) > 0, nil
}

func (s *ModelConnectionService) ResolveEndpoint(ctx context.Context, ownerID, modelID string) (ModelEndpoint, error) {
	if !domain.ValidUserID(ownerID) || !domain.ValidModelConnectionID(modelID) {
		return ModelEndpoint{}, domain.NewError(domain.CodeNotFound, "model connection not found")
	}
	record, err := s.store.GetModelConnection(ctx, modelID)
	if err != nil {
		return ModelEndpoint{}, err
	}
	if (record.OwnerID != "" && record.OwnerID != ownerID) || record.CheckedAt == nil || !record.Capabilities.Text {
		return ModelEndpoint{}, domain.NewError(domain.CodeNotFound, "model connection not found")
	}
	key, err := s.sealer.Open(record.APIKeyCipher)
	if err != nil {
		return ModelEndpoint{}, fmt.Errorf("decrypt model API key: %w", err)
	}
	return ModelEndpoint{BaseURL: record.BaseURL, APIKey: string(key), ModelID: record.ModelName}, nil
}

func (s *ModelConnectionService) ResolveGatewayEndpoint(ctx context.Context, ownerID, modelID string, needsTools, needsVision bool) (ModelGatewayEndpoint, error) {
	if !domain.ValidUserID(ownerID) || !domain.ValidModelConnectionID(modelID) {
		return ModelGatewayEndpoint{}, domain.NewError(domain.CodeNotFound, "model connection not found")
	}
	record, err := s.store.GetModelConnection(ctx, modelID)
	if err != nil {
		return ModelGatewayEndpoint{}, err
	}
	if (record.OwnerID != "" && record.OwnerID != ownerID) || record.CheckedAt == nil || !record.Capabilities.Text {
		return ModelGatewayEndpoint{}, domain.NewError(domain.CodeNotFound, "model connection not found")
	}
	record = modelConnectionWithFreshCapacities(record)
	if needsTools && !record.Capabilities.Tools {
		return ModelGatewayEndpoint{}, domain.NewError(domain.CodeUnsupported, "selected model does not support tool calls")
	}
	if needsVision && !record.Capabilities.Vision {
		return ModelGatewayEndpoint{}, domain.NewError(domain.CodeUnsupported, "selected model does not support image input")
	}
	key, err := s.sealer.Open(record.APIKeyCipher)
	if err != nil {
		return ModelGatewayEndpoint{}, fmt.Errorf("decrypt model API key: %w", err)
	}
	return ModelGatewayEndpoint{Endpoint: ModelEndpoint{BaseURL: record.BaseURL, APIKey: string(key), ModelID: record.ModelName}, Version: record.UpdatedAt,
		Personal: record.OwnerID != "", ContextWindowTokens: copyInt(record.ContextWindowTokens), ContextWindowSource: record.ContextWindowSource,
		ContextWindowCatalogVersion: copyString(record.ContextWindowCatalogVersion),
		MaxOutputTokens:             copyInt(record.MaxOutputTokens), MaxOutputSource: record.MaxOutputSource,
		MaxOutputResolvedAt: copyTime(record.MaxOutputResolvedAt), MaxOutputCatalogVersion: copyString(record.MaxOutputCatalogVersion)}, nil
}

func (s *ModelConnectionService) ResolveProbeEndpoint(ctx context.Context, principal identity.Principal, id string) (ModelGatewayEndpoint, error) {
	if err := validateClientAccountPrincipal(principal); err != nil {
		return ModelGatewayEndpoint{}, err
	}
	if principal.ClientInstallationID != "" && principal.Role.IsAdmin() {
		return ModelGatewayEndpoint{}, domain.NewError(domain.CodeForbidden, "administrator portal session required")
	}
	if !domain.ValidModelConnectionID(id) {
		return ModelGatewayEndpoint{}, domain.NewError(domain.CodeNotFound, "model connection not found")
	}
	record, err := s.store.GetModelConnection(ctx, id)
	if err != nil {
		return ModelGatewayEndpoint{}, err
	}
	if !canManageModelConnection(principal, record) {
		return ModelGatewayEndpoint{}, domain.NewError(domain.CodeNotFound, "model connection not found")
	}
	record = modelConnectionWithFreshCapacities(record)
	key, err := s.sealer.Open(record.APIKeyCipher)
	if err != nil {
		return ModelGatewayEndpoint{}, fmt.Errorf("decrypt model API key: %w", err)
	}
	return ModelGatewayEndpoint{Endpoint: ModelEndpoint{BaseURL: record.BaseURL, APIKey: string(key), ModelID: record.ModelName}, Version: record.UpdatedAt,
		Personal: record.OwnerID != "", ContextWindowTokens: copyInt(record.ContextWindowTokens), ContextWindowSource: record.ContextWindowSource,
		ContextWindowCatalogVersion: copyString(record.ContextWindowCatalogVersion),
		MaxOutputTokens:             copyInt(record.MaxOutputTokens), MaxOutputSource: record.MaxOutputSource,
		MaxOutputResolvedAt: copyTime(record.MaxOutputResolvedAt), MaxOutputCatalogVersion: copyString(record.MaxOutputCatalogVersion)}, nil
}

func (s *ModelConnectionService) SaveProbeCapabilities(ctx context.Context, principal identity.Principal, id string, expected time.Time, capabilities ModelCapabilities) (ModelCapabilities, error) {
	if err := validateClientAccountPrincipal(principal); err != nil {
		return ModelCapabilities{}, err
	}
	record, err := s.store.GetModelConnection(ctx, id)
	if err != nil {
		return ModelCapabilities{}, err
	}
	if !canManageModelConnection(principal, record) || (principal.ClientInstallationID != "" && principal.Role.IsAdmin()) {
		return ModelCapabilities{}, domain.NewError(domain.CodeNotFound, "model connection not found")
	}
	if !record.UpdatedAt.Equal(expected) {
		return ModelCapabilities{}, domain.NewError(domain.CodeConflict, "model connection changed during check")
	}
	if record.CheckedAt != nil {
		capabilities.Text = capabilities.Text || record.Capabilities.Text
		capabilities.Tools = capabilities.Tools || record.Capabilities.Tools
		capabilities.Vision = capabilities.Vision || record.Capabilities.Vision
		capabilities.MediaGeneration.ImageGeneration = capabilities.MediaGeneration.ImageGeneration || record.Capabilities.MediaGeneration.ImageGeneration
		capabilities.MediaGeneration.VideoGeneration = capabilities.MediaGeneration.VideoGeneration || record.Capabilities.MediaGeneration.VideoGeneration
		capabilities.MediaGeneration.SpeechGeneration = capabilities.MediaGeneration.SpeechGeneration || record.Capabilities.MediaGeneration.SpeechGeneration
	}
	checkedAt := time.Now().UTC()
	capabilities.ModelID = id
	record.Capabilities, record.CheckedAt = capabilities, &checkedAt
	updated, err := s.store.UpdateModelConnection(ctx, record)
	if err != nil {
		return ModelCapabilities{}, err
	}
	if !modelCapabilitiesInclude(updated.Capabilities, capabilities) {
		return ModelCapabilities{}, domain.NewError(domain.CodeUnsupported, "model capability storage is unavailable")
	}
	return capabilities, nil
}

func modelCapabilitiesInclude(actual, expected ModelCapabilities) bool {
	return (!expected.Text || actual.Text) && (!expected.Tools || actual.Tools) && (!expected.Vision || actual.Vision) &&
		(!expected.MediaGeneration.ImageGeneration || actual.MediaGeneration.ImageGeneration) &&
		(!expected.MediaGeneration.VideoGeneration || actual.MediaGeneration.VideoGeneration) &&
		(!expected.MediaGeneration.SpeechGeneration || actual.MediaGeneration.SpeechGeneration)
}

func (s *ModelConnectionService) ResolveMediaGenerationEndpoint(ctx context.Context, ownerID, modelID, capability string) (ModelGatewayEndpoint, error) {
	if !domain.ValidUserID(ownerID) || !domain.ValidModelConnectionID(modelID) || !isModelMediaGenerationCapability(capability) {
		return ModelGatewayEndpoint{}, domain.NewError(domain.CodeNotFound, "model connection not found")
	}
	defaultAvailable, err := s.defaultModelAvailable(ctx)
	if err != nil {
		return ModelGatewayEndpoint{}, err
	}
	if !defaultAvailable {
		return ModelGatewayEndpoint{}, domain.NewError(domain.CodeUnsupported, "default model is not configured")
	}
	record, err := s.store.GetModelConnection(ctx, modelID)
	if err != nil {
		return ModelGatewayEndpoint{}, err
	}
	available := record.Capabilities.MediaGeneration.ImageGeneration && capability == "image_generation" ||
		record.Capabilities.MediaGeneration.VideoGeneration && capability == "video_generation" ||
		record.Capabilities.MediaGeneration.SpeechGeneration && capability == "speech_generation"
	if record.OwnerID != "" || record.CheckedAt == nil || !available {
		return ModelGatewayEndpoint{}, domain.NewError(domain.CodeNotFound, "model connection not found")
	}
	record = modelConnectionWithFreshCapacities(record)
	key, err := s.sealer.Open(record.APIKeyCipher)
	if err != nil {
		return ModelGatewayEndpoint{}, fmt.Errorf("decrypt model API key: %w", err)
	}
	return ModelGatewayEndpoint{Endpoint: ModelEndpoint{BaseURL: record.BaseURL, APIKey: string(key), ModelID: record.ModelName}, Version: record.UpdatedAt,
		ContextWindowTokens: copyInt(record.ContextWindowTokens)}, nil
}

func (s *ModelConnectionService) defaultModelAvailable(ctx context.Context) (bool, error) {
	value, err := s.defaults.GetAdminModelDefault(ctx)
	if err != nil {
		return false, err
	}
	return adminDefaultModelAvailable(ctx, s.store, value.ModelID)
}

func validateModelAccountPrincipal(principal identity.Principal) error {
	if err := validateClientAccountPrincipal(principal); err != nil {
		return err
	}
	if principal.ClientInstallationID != "" && principal.Role.IsAdmin() {
		return domain.NewError(domain.CodeForbidden, "administrator portal session required")
	}
	return nil
}

func canUseModelConnection(principal identity.Principal, record ModelConnectionRecord) bool {
	return record.OwnerID == "" || record.OwnerID == principal.UserID
}

func canManageModelConnection(principal identity.Principal, record ModelConnectionRecord) bool {
	if record.OwnerID == "" {
		return principal.Kind == identity.KindSession && principal.Role.IsAdmin()
	}
	return record.OwnerID == principal.UserID
}

func modelConnectionView(record ModelConnectionRecord) ModelConnectionView {
	record = modelConnectionWithFreshCapacities(record)
	source := record.ContextWindowSource
	if source == "" {
		source = ModelContextWindowUnknown
	}
	return ModelConnectionView{
		ID: record.ID, Name: record.Name, BaseURL: record.BaseURL, ModelName: record.ModelName,
		ContextWindowTokens: copyInt(record.ContextWindowTokens), ContextWindowOverrideTokens: copyInt(record.ContextWindowOverrideTokens),
		ContextWindowSource: source, ContextWindowResolvedAt: copyTime(record.ContextWindowResolvedAt),
		ContextWindowCatalogVersion: copyString(record.ContextWindowCatalogVersion),
		MaxOutputTokens:             copyInt(record.MaxOutputTokens), MaxOutputOverrideTokens: copyInt(record.MaxOutputOverrideTokens),
		MaxOutputSource: modelMaxOutputSource(record.MaxOutputSource), MaxOutputResolvedAt: copyTime(record.MaxOutputResolvedAt),
		MaxOutputCatalogVersion: copyString(record.MaxOutputCatalogVersion), MaxOutputSourceURL: copyString(record.MaxOutputSourceURL),
		Shared: record.OwnerID == "", HasAPIKey: len(record.APIKeyCipher) > 0,
		Capabilities: record.Capabilities, CheckedAt: record.CheckedAt, CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt,
	}
}

func modelConnectionWithFreshCapacities(record ModelConnectionRecord) ModelConnectionRecord {
	if modelMaxOutputCapacityNeedsRefresh(record) {
		// A read must never expose output capacity resolved for another catalog version or route.
		record.MaxOutputTokens = nil
		record.MaxOutputOverrideTokens = nil
		record.MaxOutputSource = ModelMaxOutputUnknown
		record.MaxOutputResolvedAt = nil
		record.MaxOutputCatalogVersion = nil
		record.MaxOutputSourceURL = nil
	}
	if modelContextWindowCapacityNeedsRefresh(record) {
		// Adaptive planning must not use a context size from another catalog version or route.
		record.ContextWindowTokens = nil
		record.ContextWindowOverrideTokens = nil
		record.ContextWindowSource = ModelContextWindowUnknown
		record.ContextWindowResolvedAt = nil
		record.ContextWindowCatalogVersion = nil
	}
	return record
}

func modelMaxOutputSource(value ModelMaxOutputSource) ModelMaxOutputSource {
	if value == "" {
		return ModelMaxOutputUnknown
	}
	return value
}

func copyInt(value *int) *int {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func copyString(value *string) *string {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func copyTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func (endpoint ModelGatewayEndpoint) MaxOutputCatalogVersionValue() string {
	if endpoint.MaxOutputCatalogVersion == nil {
		return ""
	}
	return *endpoint.MaxOutputCatalogVersion
}

func explicitContextWindowOverride(command ModelConnectionCommand) (*int, ModelContextWindowSource, error) {
	if command.ContextWindowOverridePresent && command.LegacyContextWindowPresent {
		return nil, ModelContextWindowUnknown, domain.InvalidArgument("context_window_override_tokens", "provide only one context window field")
	}
	if command.ContextWindowOverridePresent {
		if command.ContextWindowOverrideTokens != nil && (*command.ContextWindowOverrideTokens < 4096 || *command.ContextWindowOverrideTokens > MaxModelContextWindowTokens) {
			return nil, ModelContextWindowUnknown, domain.InvalidArgument("context_window_override_tokens", "context window must be between 4096 and 2000000 tokens")
		}
		if command.ContextWindowOverrideTokens == nil {
			return nil, ModelContextWindowUnknown, nil
		}
		return copyInt(command.ContextWindowOverrideTokens), ModelContextWindowOverride, nil
	}
	if command.LegacyContextWindowPresent {
		if command.LegacyContextWindowTokens != nil && (*command.LegacyContextWindowTokens < 4096 || *command.LegacyContextWindowTokens > MaxModelContextWindowTokens) {
			return nil, ModelContextWindowUnknown, domain.InvalidArgument("context_window_tokens", "context window must be between 4096 and 2000000 tokens")
		}
		if command.LegacyContextWindowTokens == nil {
			return nil, ModelContextWindowUnknown, nil
		}
		return copyInt(command.LegacyContextWindowTokens), ModelContextWindowLegacyManual, nil
	}
	return nil, ModelContextWindowUnknown, nil
}

func validateModelConnectionCommand(command ModelConnectionCommand, allowed map[string]struct{}, requireKey bool) error {
	if _, _, err := explicitContextWindowOverride(command); err != nil {
		return err
	}
	name := strings.TrimSpace(command.Name)
	modelName := strings.TrimSpace(command.ModelName)
	baseURL := strings.TrimSpace(command.BaseURL)
	if name == "" || len(name) > 80 || modelName == "" || len(modelName) > 256 {
		return domain.InvalidArgument("name", "model connection name and model are required and must be within limits")
	}
	if err := validateModelBaseURL(baseURL, allowed); err != nil {
		return domain.InvalidArgument("base_url", err.Error())
	}
	if requireKey || command.APIKey != "" {
		if err := validateAPIKey(command.APIKey); err != nil {
			return err
		}
	}
	return nil
}

func validateAPIKey(value string) error {
	if strings.TrimSpace(value) == "" || len(value) > 4096 || strings.TrimSpace(value) != value {
		return domain.InvalidArgument("api_key", "API key is required and must not contain surrounding whitespace")
	}
	return nil
}

func validateModelBaseURL(value string, allowed map[string]struct{}) error {
	parsed, err := url.Parse(value)
	if err != nil || parsed == nil || len(value) > 2048 || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.Opaque != "" ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.RawFragment != "" || strings.Contains(value, "#") {
		return fmt.Errorf("base URL must be HTTPS without credentials, query, or fragment")
	}
	port := parsed.Port()
	host := strings.ToLower(parsed.Hostname())
	if (port != "" && port != "443") || (!strings.EqualFold(parsed.Host, host) && !strings.EqualFold(parsed.Host, host+":443")) {
		return fmt.Errorf("base URL port must be 443")
	}
	if net.ParseIP(host) != nil {
		return fmt.Errorf("base URL host must be an allowlisted DNS name")
	}
	if _, ok := allowed[host]; !ok {
		return fmt.Errorf("base URL host is not allowed")
	}
	for _, segment := range strings.Split(parsed.Path, "/") {
		if segment == "." || segment == ".." {
			return fmt.Errorf("base URL path contains an invalid segment")
		}
	}
	return nil
}

func validAllowedModelHost(host string) bool {
	if host == "" || len(host) > 253 || !strings.Contains(host, ".") || net.ParseIP(host) != nil || strings.ContainsAny(host, ":/@?#*\\") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, char := range label {
			if (char < 'a' || char > 'z') && (char < '0' || char > '9') && char != '-' {
				return false
			}
		}
	}
	return true
}
