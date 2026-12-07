package app

import (
	"context"
	"errors"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/monitor"
)

const (
	defaultMonitorPageSize int32 = 50
	maxMonitorPageSize     int32 = 100
	defaultMonitorBatch    int32 = 50
	maxMonitorBatch        int32 = 100
	defaultMonitorInterval       = 30 * time.Second
	minMonitorInterval           = 10 * time.Second
	maxMonitorInterval           = 24 * time.Hour
	maxMonitorLifetime           = 90 * 24 * time.Hour
	defaultMonitorLease          = 2 * time.Minute
)

type MonitorAuthorizationValidator interface {
	AuthorizeMonitor(context.Context, string, monitor.Monitor) (int64, error)
}

type MonitorPage struct {
	Items      []monitor.Record
	NextCursor string
}

type CreateMonitorCommand struct {
	ConversationID string
	Condition      monitor.Condition
	Policy         monitor.Policy
	Action         monitor.Action
}

type MonitorStore interface {
	FindMonitorCreateReplay(context.Context, IdempotencyRecord) (monitor.Record, bool, error)
	CreateMonitor(context.Context, monitor.Record, IdempotencyRecord) (monitor.Record, bool, error)
	GetMonitor(context.Context, string, string) (monitor.Record, error)
	ListMonitors(context.Context, string, monitor.Status, PageRequest) (MonitorPage, error)
	ControlMonitor(context.Context, string, string, monitor.ControlAction, int64, IdempotencyRecord) (monitor.Record, error)
	ClaimDueMonitors(context.Context, int32, string, time.Duration) ([]monitor.Record, error)
	CommitMonitorObservation(context.Context, string, string, monitor.Lease, monitor.Observation, time.Duration) (monitor.Record, bool, error)
}

// MonitorFileBaselineProvider captures the current server-observed state of a
// file before a monitor is persisted. Client supplied hashes are never treated
// as evidence of the initial state.
type MonitorFileBaselineProvider interface {
	CaptureFileBaseline(context.Context, string, monitor.FileCondition) (monitor.FileBaseline, error)
}

type MonitorOptions struct {
	DefaultInterval time.Duration
	LeaseDuration   time.Duration
	MaxLifetime     time.Duration
	Now             func() time.Time
}

type MonitorService struct {
	store            MonitorStore
	authorizer       MonitorAuthorizationValidator
	baselineProvider MonitorFileBaselineProvider
	options          MonitorOptions
}

func NewMonitorService(store MonitorStore, authorizer MonitorAuthorizationValidator, options MonitorOptions) (*MonitorService, error) {
	if store == nil || authorizer == nil {
		return nil, errors.New("monitor service dependencies are required")
	}
	if options.DefaultInterval == 0 {
		options.DefaultInterval = defaultMonitorInterval
	}
	if options.LeaseDuration == 0 {
		options.LeaseDuration = defaultMonitorLease
	}
	if options.MaxLifetime == 0 {
		options.MaxLifetime = maxMonitorLifetime
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.DefaultInterval < minMonitorInterval || options.DefaultInterval > maxMonitorInterval ||
		options.LeaseDuration < options.DefaultInterval || options.LeaseDuration > 10*time.Minute ||
		options.MaxLifetime <= 0 || options.MaxLifetime > maxMonitorLifetime {
		return nil, domain.InvalidArgument("monitor_options", "monitor service limits are invalid")
	}
	return &MonitorService{store: store, authorizer: authorizer, options: options}, nil
}

func (service *MonitorService) SetFileBaselineProvider(provider MonitorFileBaselineProvider) error {
	if service == nil || provider == nil {
		return domain.NewError(domain.CodeInvalidArgument, "monitor file baseline provider is required")
	}
	service.baselineProvider = provider
	return nil
}

func (service *MonitorService) Create(ctx context.Context, ownerID string, command CreateMonitorCommand, idempotencyKey string) (monitor.Record, bool, error) {
	if service == nil || service.store == nil || service.authorizer == nil {
		return monitor.Record{}, false, domain.NewError(domain.CodeUnsupported, "monitor service is unavailable")
	}
	if !domain.ValidUserID(ownerID) || !domain.ValidConversationID(command.ConversationID) {
		return monitor.Record{}, false, domain.InvalidArgument("monitor", "monitor identity is invalid")
	}
	if err := validateIdempotencyKey(idempotencyKey); err != nil {
		return monitor.Record{}, false, err
	}
	if command.Policy.Mode == "" {
		command.Policy.Mode = monitor.ModeOnce
	}
	now := service.options.Now().UTC().Truncate(time.Microsecond)
	command.Policy.ExpiresAt = command.Policy.ExpiresAt.UTC().Truncate(time.Microsecond)
	if now.IsZero() || !command.Policy.ExpiresAt.After(now) || command.Policy.ExpiresAt.After(now.Add(service.options.MaxLifetime)) {
		return monitor.Record{}, false, domain.InvalidArgument("expires_at", "monitor expiry is outside the allowed range")
	}
	if command.Policy.Mode == monitor.ModeRepeat &&
		(command.Policy.CheckInterval < minMonitorInterval || command.Policy.CheckInterval > maxMonitorInterval) {
		return monitor.Record{}, false, domain.InvalidArgument("check_interval", "monitor check interval is outside the allowed range")
	}
	if err := command.Policy.Validate(); err != nil {
		return monitor.Record{}, false, domain.InvalidArgument("policy", err.Error())
	}
	requestCondition, authorizationCondition, needsFileBaseline, err := monitorCreateCondition(command.Condition)
	if err != nil {
		return monitor.Record{}, false, err
	}
	if err := command.Action.Validate(); err != nil {
		return monitor.Record{}, false, domain.InvalidArgument("action", err.Error())
	}
	requestHash, err := hashIdempotencyRequest(struct {
		ConversationID string
		Condition      monitor.Condition
		Policy         monitor.Policy
		Action         monitor.Action
	}{command.ConversationID, requestCondition, command.Policy, command.Action})
	if err != nil {
		return monitor.Record{}, false, err
	}
	idempotency := IdempotencyRecord{OwnerID: ownerID, Operation: "monitor.create", Key: idempotencyKey,
		RequestHash: requestHash}
	if existing, found, err := service.store.FindMonitorCreateReplay(ctx, idempotency); err != nil {
		return monitor.Record{}, false, err
	} else if found {
		return existing, true, nil
	}
	id, err := monitor.NewID()
	if err != nil {
		return monitor.Record{}, false, err
	}
	value := monitor.Record{
		Monitor: monitor.Monitor{
			OwnerID: ownerID, ConversationID: command.ConversationID, Status: monitor.StatusEnabled,
			Condition: authorizationCondition, Policy: command.Policy, Action: command.Action,
			Version: 1,
		},
		ID: id, Generation: 1, CreatedAt: now, UpdatedAt: now,
	}
	version, err := service.authorizer.AuthorizeMonitor(ctx, ownerID, value.Monitor)
	if err != nil {
		return monitor.Record{}, false, err
	}
	if version < 1 {
		return monitor.Record{}, false, domain.NewError(domain.CodeConflict, "monitor authorization is no longer current")
	}
	if needsFileBaseline {
		if service.baselineProvider == nil || requestCondition.File == nil {
			return monitor.Record{}, false, domain.NewError(domain.CodeUnsupported, "server-observed Workspace file baselines are unavailable")
		}
		baseline, err := service.baselineProvider.CaptureFileBaseline(ctx, ownerID, *requestCondition.File)
		if err != nil {
			return monitor.Record{}, false, err
		}
		if !baseline.Exists || !baseline.ServerObserved || baseline.Validate() != nil {
			return monitor.Record{}, false, domain.NewError(domain.CodeInvalidState, "server could not capture a stable existing file baseline")
		}
		file := *value.Condition.File
		file.Baseline = &baseline
		value.Condition.File = &file
		confirmedVersion, err := service.authorizer.AuthorizeMonitor(ctx, ownerID, value.Monitor)
		if err != nil {
			return monitor.Record{}, false, err
		}
		if confirmedVersion != version {
			return monitor.Record{}, false, domain.NewError(domain.CodeForbidden, "monitor target authorization changed during baseline capture")
		}
	}
	value.AuthorizationVersion = version
	next := now
	value.NextCheckAt = &next
	if err := value.Validate(); err != nil {
		return monitor.Record{}, false, domain.InvalidArgument("monitor", err.Error())
	}
	idempotency.ResourceID = id
	created, replayed, err := service.store.CreateMonitor(ctx, value, idempotency)
	if err != nil {
		return monitor.Record{}, false, err
	}
	return created, replayed, nil
}

func monitorCreateCondition(condition monitor.Condition) (request, authorization monitor.Condition, needsFileBaseline bool, err error) {
	request = condition
	if condition.Kind == monitor.ConditionFile && condition.File != nil {
		file := *condition.File
		if file.Baseline != nil {
			return monitor.Condition{}, monitor.Condition{}, false,
				domain.InvalidArgument("condition.file.baseline", "file baselines are captured by the server and cannot be supplied by the caller")
		}
		if file.Predicate == monitor.FileChanges || file.Predicate == monitor.FileDisappears {
			authorizationFile := file
			// AuthorizeMonitor validates the persisted condition shape. This
			// placeholder is used only for target authorization and is replaced
			// by a server-captured digest before persistence.
			authorizationFile.Baseline = &monitor.FileBaseline{Exists: true,
				SHA256Hex: "0000000000000000000000000000000000000000000000000000000000000000"}
			authorization.File = &authorizationFile
			authorization.Kind = condition.Kind
			return request, authorization, true, nil
		}
	}
	if err := condition.Validate(); err != nil {
		return monitor.Condition{}, monitor.Condition{}, false, domain.InvalidArgument("condition", err.Error())
	}
	return request, condition, false, nil
}

func (service *MonitorService) Get(ctx context.Context, ownerID, id string) (monitor.Record, error) {
	if service == nil || service.store == nil {
		return monitor.Record{}, domain.NewError(domain.CodeUnsupported, "monitor service is unavailable")
	}
	if !domain.ValidUserID(ownerID) || !monitor.ValidID(id) {
		return monitor.Record{}, domain.NewError(domain.CodeNotFound, "monitor not found")
	}
	return service.store.GetMonitor(ctx, ownerID, id)
}

func (service *MonitorService) List(ctx context.Context, ownerID string, status monitor.Status, page PageRequest) (MonitorPage, error) {
	if service == nil || service.store == nil {
		return MonitorPage{}, domain.NewError(domain.CodeUnsupported, "monitor service is unavailable")
	}
	if !domain.ValidUserID(ownerID) || (status != "" && !status.Valid()) {
		return MonitorPage{}, domain.InvalidArgument("monitor_filter", "monitor filter is invalid")
	}
	if page.Search != "" {
		return MonitorPage{}, domain.InvalidArgument("search", "monitor search is unavailable")
	}
	if page.Limit == 0 {
		page.Limit = defaultMonitorPageSize
	}
	if page.Limit < 1 || page.Limit > maxMonitorPageSize || len(page.Cursor) > 1024 {
		return MonitorPage{}, domain.InvalidArgument("page", "monitor page request is out of range")
	}
	result, err := service.store.ListMonitors(ctx, ownerID, status, page)
	if err != nil {
		return MonitorPage{}, err
	}
	if result.Items == nil {
		result.Items = []monitor.Record{}
	}
	return result, nil
}

func (service *MonitorService) Control(ctx context.Context, ownerID, id string, action monitor.ControlAction,
	expectedVersion int64, idempotencyKey string) (monitor.Record, error) {
	if service == nil || service.store == nil || service.authorizer == nil {
		return monitor.Record{}, domain.NewError(domain.CodeUnsupported, "monitor service is unavailable")
	}
	if !domain.ValidUserID(ownerID) || !monitor.ValidID(id) || expectedVersion < 1 ||
		(action != monitor.ControlPause && action != monitor.ControlResume && action != monitor.ControlStop) {
		return monitor.Record{}, domain.InvalidArgument("monitor_action", "monitor action is invalid")
	}
	if err := validateIdempotencyKey(idempotencyKey); err != nil {
		return monitor.Record{}, err
	}
	if action == monitor.ControlResume {
		current, err := service.store.GetMonitor(ctx, ownerID, id)
		if err != nil {
			return monitor.Record{}, err
		}
		version, err := service.authorizer.AuthorizeMonitor(ctx, ownerID, current.Monitor)
		if err != nil {
			return monitor.Record{}, err
		}
		if version != current.AuthorizationVersion {
			return monitor.Record{}, domain.NewError(domain.CodeForbidden, "monitor target authorization has changed")
		}
	}
	requestHash, err := hashIdempotencyRequest(struct {
		MonitorID       string
		Action          monitor.ControlAction
		ExpectedVersion int64
	}{id, action, expectedVersion})
	if err != nil {
		return monitor.Record{}, err
	}
	idem := IdempotencyRecord{OwnerID: ownerID, Operation: "monitor." + string(action), Key: idempotencyKey,
		RequestHash: requestHash, ResourceID: id}
	return service.store.ControlMonitor(ctx, ownerID, id, action, expectedVersion, idem)
}

// AuthorizeProbe must be called immediately before probing. On failure the
// worker records an uncheckable observation; it must never treat an old grant
// as evidence that a target still exists or matches.
func (service *MonitorService) AuthorizeProbe(ctx context.Context, value monitor.Record) error {
	if service == nil || service.authorizer == nil {
		return domain.NewError(domain.CodeUnsupported, "monitor authorization is unavailable")
	}
	if err := value.Validate(); err != nil {
		return domain.InvalidArgument("monitor", err.Error())
	}
	if value.Lease == nil {
		return domain.NewError(domain.CodeConflict, "monitor has no active worker lease")
	}
	version, err := service.authorizer.AuthorizeMonitor(ctx, value.OwnerID, value.Monitor)
	if err != nil {
		return err
	}
	if version != value.AuthorizationVersion {
		return domain.NewError(domain.CodeForbidden, "monitor target authorization has changed")
	}
	return nil
}

func (service *MonitorService) ClaimDue(ctx context.Context, workerID string, limit int32) ([]monitor.Record, error) {
	if service == nil || service.store == nil {
		return nil, domain.NewError(domain.CodeUnsupported, "monitor service is unavailable")
	}
	if workerID == "" || len(workerID) > 255 || limit < 0 || limit > maxMonitorBatch {
		return nil, domain.InvalidArgument("claim", "monitor claim request is invalid")
	}
	if limit == 0 {
		limit = defaultMonitorBatch
	}
	values, err := service.store.ClaimDueMonitors(ctx, limit, workerID, service.options.LeaseDuration)
	if err != nil {
		return nil, err
	}
	if values == nil {
		values = []monitor.Record{}
	}
	return values, nil
}

func (service *MonitorService) CommitObservation(ctx context.Context, id, ownerID string, lease monitor.Lease,
	observation monitor.Observation) (monitor.Record, bool, error) {
	if service == nil || service.store == nil {
		return monitor.Record{}, false, domain.NewError(domain.CodeUnsupported, "monitor service is unavailable")
	}
	if !monitor.ValidID(id) || !domain.ValidUserID(ownerID) || observation.Validate() != nil {
		return monitor.Record{}, false, domain.InvalidArgument("observation", "monitor observation request is invalid")
	}
	observation = observation.Normalize()
	current, err := service.store.GetMonitor(ctx, ownerID, id)
	if err != nil {
		return monitor.Record{}, false, err
	}
	if current.Lease == nil || current.Lease.Owner != lease.Owner || current.Lease.Version != lease.Version ||
		current.Lease.Generation != lease.Generation || current.AuthorizationVersion != lease.AuthorizationVersion {
		return monitor.Record{}, false, domain.NewError(domain.CodeConflict, "monitor lease is stale")
	}
	// Resource authorization is rechecked immediately before the DB commit.
	// Host/Workspace/Task permission stores are independent transactions, so
	// this narrows the revoke race but cannot make it globally atomic.
	version, authErr := service.authorizer.AuthorizeMonitor(ctx, ownerID, current.Monitor)
	if authErr != nil || version != current.AuthorizationVersion {
		reason := "authorization_unavailable"
		if authErr == nil {
			reason = "authorization_changed"
		}
		observation = monitor.Observation{Outcome: monitor.OutcomeUncheckable, Reason: reason,
			CheckedAt: observation.CheckedAt}
	}
	return service.store.CommitMonitorObservation(ctx, id, ownerID, lease, observation,
		service.options.DefaultInterval)
}
