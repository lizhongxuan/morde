package monitor

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

type Status string

const (
	StatusEnabled   Status = "enabled"
	StatusPaused    Status = "paused"
	StatusSatisfied Status = "satisfied"
	StatusExpired   Status = "expired"
	StatusStopped   Status = "stopped"
)

func (status Status) Valid() bool {
	switch status {
	case StatusEnabled, StatusPaused, StatusSatisfied, StatusExpired, StatusStopped:
		return true
	default:
		return false
	}
}

// ProbeOutcome keeps inability to inspect a target distinct from a condition
// that was checked and found to be satisfied.
type ProbeOutcome string

const (
	OutcomeUnknown     ProbeOutcome = "unknown"
	OutcomeUnsatisfied ProbeOutcome = "unsatisfied"
	OutcomeSatisfied   ProbeOutcome = "satisfied"
	OutcomeUncheckable ProbeOutcome = "uncheckable"
)

func (outcome ProbeOutcome) Valid() bool {
	switch outcome {
	case OutcomeUnknown, OutcomeUnsatisfied, OutcomeSatisfied, OutcomeUncheckable:
		return true
	default:
		return false
	}
}

type Mode string

const (
	ModeOnce   Mode = "once"
	ModeRepeat Mode = "repeat"
)

type Policy struct {
	Mode          Mode
	CheckInterval time.Duration
	ExpiresAt     time.Time
}

func (policy Policy) Validate() error {
	if policy.ExpiresAt.IsZero() {
		return errors.New("monitor expiry is required")
	}
	switch policy.Mode {
	case ModeOnce:
		if policy.CheckInterval != 0 {
			return errors.New("one-time monitor cannot set a repeat interval")
		}
	case ModeRepeat:
		if policy.CheckInterval <= 0 {
			return errors.New("repeating monitor requires a positive interval")
		}
	default:
		return errors.New("monitor mode is invalid")
	}
	return nil
}

type ResourceKind string

const (
	ResourceHost      ResourceKind = "host"
	ResourceWorkspace ResourceKind = "workspace"
	ResourceDevice    ResourceKind = "device"
	ResourceVM        ResourceKind = "vm"
)

type ResourceTarget struct {
	Kind ResourceKind
	ID   string
}

var opaqueTargetIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

func (target ResourceTarget) Validate() error {
	switch target.Kind {
	case ResourceHost:
		if !domain.ValidHostID(target.ID) {
			return errors.New("host target identity is invalid")
		}
	case ResourceWorkspace:
		if !domain.ValidWorkspaceID(target.ID) {
			return errors.New("workspace target identity is invalid")
		}
	case ResourceDevice:
		if !domain.ValidClientInstallationID(target.ID) {
			return errors.New("device target identity is invalid")
		}
	case ResourceVM:
		if !opaqueTargetIDPattern.MatchString(target.ID) {
			return errors.New("vm target identity is invalid")
		}
	default:
		return errors.New("resource target kind is invalid")
	}
	return nil
}

type ConditionKind string

const (
	ConditionFile    ConditionKind = "file"
	ConditionProcess ConditionKind = "process"
	ConditionWeb     ConditionKind = "web"
	ConditionTask    ConditionKind = "task"
)

// Condition is a tagged union. Exactly one member must match Kind.
type Condition struct {
	Kind    ConditionKind
	File    *FileCondition
	Process *ProcessCondition
	Web     *WebCondition
	Task    *TaskCondition
}

func (condition Condition) Validate() error {
	selected := 0
	if condition.File != nil {
		selected++
	}
	if condition.Process != nil {
		selected++
	}
	if condition.Web != nil {
		selected++
	}
	if condition.Task != nil {
		selected++
	}
	if selected != 1 {
		return errors.New("monitor condition must select exactly one condition type")
	}
	switch condition.Kind {
	case ConditionFile:
		if condition.File == nil || condition.Process != nil || condition.Web != nil || condition.Task != nil {
			return errors.New("file monitor condition does not match its kind")
		}
		return condition.File.Validate()
	case ConditionProcess:
		if condition.Process == nil || condition.File != nil || condition.Web != nil || condition.Task != nil {
			return errors.New("process monitor condition does not match its kind")
		}
		return condition.Process.Validate()
	case ConditionWeb:
		if condition.Web == nil || condition.File != nil || condition.Process != nil || condition.Task != nil {
			return errors.New("web monitor condition does not match its kind")
		}
		return condition.Web.Validate()
	case ConditionTask:
		if condition.Task == nil || condition.File != nil || condition.Process != nil || condition.Web != nil {
			return errors.New("task monitor condition does not match its kind")
		}
		return condition.Task.Validate()
	default:
		return errors.New("monitor condition kind is invalid")
	}
}

type FilePredicate string

const (
	FileAppears    FilePredicate = "appears"
	FileDisappears FilePredicate = "disappears"
	FileChanges    FilePredicate = "changes"
)

type FileBaseline struct {
	Exists         bool
	SHA256Hex      string
	ServerObserved bool `json:"server_observed,omitempty"`
}

var sha256HexPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

func (baseline FileBaseline) Validate() error {
	if baseline.Exists {
		if !sha256HexPattern.MatchString(baseline.SHA256Hex) {
			return errors.New("existing file baseline requires a lowercase SHA-256 digest")
		}
	} else if baseline.SHA256Hex != "" || baseline.ServerObserved {
		return errors.New("missing file baseline cannot have a digest")
	}
	return nil
}

type FileCondition struct {
	Root      ResourceTarget
	Path      string
	Predicate FilePredicate
	Baseline  *FileBaseline
}

func (condition FileCondition) Validate() error {
	if err := condition.Root.Validate(); err != nil {
		return err
	}
	if workspace.ValidateRelativePath(condition.Path) != nil {
		return errors.New("file monitor path must be normalized and relative to its selected root")
	}
	switch condition.Predicate {
	case FileAppears:
		if condition.Baseline != nil {
			return errors.New("file appearance monitor cannot include a change baseline")
		}
	case FileDisappears, FileChanges:
		if condition.Baseline == nil || !condition.Baseline.Exists {
			return errors.New("file disappearance and change monitors require an existing baseline")
		}
		if err := condition.Baseline.Validate(); err != nil {
			return err
		}
	default:
		return errors.New("file monitor predicate is invalid")
	}
	return nil
}

type ProcessPredicate string

const (
	ProcessRuns  ProcessPredicate = "runs"
	ProcessExits ProcessPredicate = "exits"
)

type ProcessCondition struct {
	Target        ResourceTarget
	PID           int64
	StartIdentity string
	Predicate     ProcessPredicate
}

func (condition ProcessCondition) Validate() error {
	if err := condition.Target.Validate(); err != nil {
		return err
	}
	if condition.Target.Kind == ResourceWorkspace || condition.PID <= 0 ||
		!opaqueTargetIDPattern.MatchString(condition.StartIdentity) {
		return errors.New("process monitor requires a computer target and stable process identity")
	}
	if condition.Predicate != ProcessRuns && condition.Predicate != ProcessExits {
		return errors.New("process monitor predicate is invalid")
	}
	return nil
}

type WebPredicate string

const (
	WebContains    WebPredicate = "contains"
	WebNotContains WebPredicate = "not_contains"
)

type WebCondition struct {
	URL       string
	Text      string
	Predicate WebPredicate
}

func (condition WebCondition) Validate() error {
	if condition.URL == "" || len(condition.URL) > 2048 || strings.TrimSpace(condition.URL) != condition.URL ||
		strings.ContainsAny(condition.URL, "\r\n\t\x00") {
		return errors.New("web monitor URL is invalid")
	}
	parsed, err := url.Parse(condition.URL)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" ||
		parsed.User != nil || parsed.Fragment != "" || parsed.Opaque != "" || webURLHasCredentialQuery(parsed) {
		return errors.New("web monitor URL must be a public HTTPS URL without credentials or a fragment")
	}
	if condition.Text == "" || len(condition.Text) > 2048 || !utf8.ValidString(condition.Text) ||
		strings.ContainsRune(condition.Text, '\x00') {
		return errors.New("web monitor text is required and must be at most 2048 bytes")
	}
	if condition.Predicate != WebContains && condition.Predicate != WebNotContains {
		return errors.New("web monitor predicate is invalid")
	}
	return nil
}

func webURLHasCredentialQuery(parsed *url.URL) bool {
	if parsed == nil {
		return true
	}
	for key := range parsed.Query() {
		normalized := strings.ToLower(strings.NewReplacer("-", "", "_", "", ".", "").Replace(key))
		if normalized == "apikey" || normalized == "token" || normalized == "password" || normalized == "passwd" ||
			normalized == "secret" || normalized == "authorization" || normalized == "signature" || normalized == "sig" ||
			strings.Contains(normalized, "credential") || strings.HasSuffix(normalized, "token") ||
			strings.HasSuffix(normalized, "signature") {
			return true
		}
	}
	return false
}

type TaskSubject string

const (
	TaskSubjectTask  TaskSubject = "task"
	TaskSubjectAgent TaskSubject = "agent"
)

type TaskCondition struct {
	TaskID             string
	TaskRevision       int64
	Subject            TaskSubject
	AgentSessionID     string
	ExpectedTaskState  task.Status
	ExpectedAgentState task.StepStatus
}

func (condition TaskCondition) Validate() error {
	if !domain.ValidTaskID(condition.TaskID) || condition.TaskRevision < 0 {
		return errors.New("task monitor target identity or revision is invalid")
	}
	switch condition.Subject {
	case TaskSubjectTask:
		if condition.AgentSessionID != "" || condition.ExpectedAgentState != "" || !validTaskStatus(condition.ExpectedTaskState) {
			return errors.New("task monitor requires one valid Task state")
		}
	case TaskSubjectAgent:
		if !opaqueTargetIDPattern.MatchString(condition.AgentSessionID) || condition.ExpectedTaskState != "" ||
			!validAgentState(condition.ExpectedAgentState) {
			return errors.New("agent monitor requires a session identity and one observable Agent state")
		}
	default:
		return errors.New("task monitor subject is invalid")
	}
	return nil
}

func validTaskStatus(status task.Status) bool {
	switch status {
	case task.StatusQueued, task.StatusRunning, task.StatusWaitingUser, task.StatusPausing,
		task.StatusPaused, task.StatusCancelling, task.StatusCompleted, task.StatusFailed, task.StatusCancelled:
		return true
	default:
		return false
	}
}

func validAgentState(status task.StepStatus) bool {
	switch status {
	case task.StepQueued, task.StepRunning, task.StepWaitingUser, task.StepSucceeded,
		task.StepFailed, task.StepCancelled:
		return true
	default:
		// An unknown Agent state is not a successful match.
		return false
	}
}

type ActionKind string

const (
	ActionNotify     ActionKind = "notify"
	ActionResume     ActionKind = "resume_wait"
	ActionCreateTask ActionKind = "create_task"
)

// Action describes the single effect a monitor may perform after a confirmed
// match. Irrelevant fields must be empty so one observation cannot fan out.
type Action struct {
	Kind           ActionKind
	ConversationID string
	TaskID         string
	TaskRevision   int64
	WaitSequence   int64
	EventType      string
	Objective      string
}

var eventTypePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func (action Action) Validate() error {
	switch action.Kind {
	case ActionNotify:
		if !domain.ValidConversationID(action.ConversationID) || action.TaskID != "" || action.TaskRevision != 0 ||
			action.WaitSequence != 0 || action.EventType != "" || action.Objective != "" {
			return errors.New("notification action is invalid")
		}
	case ActionResume:
		if !domain.ValidTaskID(action.TaskID) || action.TaskRevision < 0 || action.WaitSequence < 1 ||
			!eventTypePattern.MatchString(action.EventType) || action.ConversationID != "" || action.Objective != "" {
			return errors.New("wait resume action is invalid")
		}
	case ActionCreateTask:
		if !domain.ValidConversationID(action.ConversationID) || strings.TrimSpace(action.Objective) != action.Objective ||
			action.Objective == "" || len(action.Objective) > 16*1024 || !utf8.ValidString(action.Objective) ||
			strings.ContainsRune(action.Objective, '\x00') || action.TaskID != "" || action.TaskRevision != 0 ||
			action.WaitSequence != 0 || action.EventType != "" {
			return errors.New("follow-up Task action is invalid")
		}
	default:
		return errors.New("monitor action kind is invalid")
	}
	return nil
}

type Monitor struct {
	OwnerID              string
	ConversationID       string
	Status               Status
	Condition            Condition
	Policy               Policy
	Action               Action
	Version              int64
	AuthorizationVersion int64
}

func (monitor Monitor) Validate() error {
	if !domain.ValidUserID(monitor.OwnerID) || !domain.ValidConversationID(monitor.ConversationID) || !monitor.Status.Valid() ||
		monitor.Version < 1 || monitor.AuthorizationVersion < 1 {
		return errors.New("monitor identity or state is invalid")
	}
	if err := monitor.Condition.Validate(); err != nil {
		return err
	}
	if err := monitor.Policy.Validate(); err != nil {
		return err
	}
	if err := monitor.Action.Validate(); err != nil {
		return err
	}
	if monitor.Action.Kind == ActionNotify && monitor.Action.ConversationID != monitor.ConversationID {
		return errors.New("monitor notification must target its bound conversation")
	}
	if monitor.Status == StatusSatisfied && monitor.Policy.Mode != ModeOnce {
		return errors.New("repeating monitor cannot be terminally satisfied")
	}
	return nil
}
