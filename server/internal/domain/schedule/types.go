package schedule

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

type Status string

const (
	StatusEnabled   Status = "enabled"
	StatusDisabled  Status = "disabled"
	StatusCompleted Status = "completed"
)

func (s Status) Valid() bool {
	return s == StatusEnabled || s == StatusDisabled || s == StatusCompleted
}

type TimingKind string

const (
	TimingOnce        TimingKind = "once"
	TimingDaily       TimingKind = "daily"
	TimingWeekly      TimingKind = "weekly"
	TimingEveryNHours TimingKind = "every_n_hours"
)

const (
	MinIntervalHours = 1
	MaxIntervalHours = 168
)

type Timing struct {
	Kind          TimingKind `json:"kind"`
	RunAt         string     `json:"run_at,omitempty"`
	StartsOn      string     `json:"starts_on,omitempty"`
	LocalTime     string     `json:"local_time,omitempty"`
	TimeZone      string     `json:"time_zone"`
	Weekdays      []int      `json:"weekdays,omitempty"`
	IntervalHours int        `json:"interval_hours,omitempty"`
	AnchorAt      string     `json:"anchor_at,omitempty"`
}

type MisfirePolicy string

// MisfireGrace is the normal polling tolerance before an occurrence is treated
// as missed. A poll observed at or before this duration remains on time.
const MisfireGrace = time.Minute

const (
	MisfireSkip    MisfirePolicy = "skip"
	MisfireRunOnce MisfirePolicy = "run_once"
)

func (p MisfirePolicy) Valid() bool { return p == MisfireSkip || p == MisfireRunOnce }

type NotificationEvent string

const (
	NotifyCompleted   NotificationEvent = "completed"
	NotifyFailed      NotificationEvent = "failed"
	NotifyWaitingUser NotificationEvent = "waiting_user"
)

func (e NotificationEvent) Valid() bool {
	return e == NotifyCompleted || e == NotifyFailed || e == NotifyWaitingUser
}

type ExecutionPolicy string

const (
	ExecutionPolicyStandard             ExecutionPolicy = "standard"
	ExecutionPolicyGoalFollowupReadOnly ExecutionPolicy = "goal_followup_read_only"
)

func (p ExecutionPolicy) Valid() bool {
	return p == "" || p == ExecutionPolicyStandard || p == ExecutionPolicyGoalFollowupReadOnly
}

type ObservationField string

const (
	ObservationText    ObservationField = "text"
	ObservationValue   ObservationField = "value"
	ObservationISODate ObservationField = "iso_date"
)

type ObservationOutcome string

const (
	ObservationUnknown  ObservationOutcome = "unknown"
	ObservationBaseline ObservationOutcome = "baseline"
	ObservationChanged  ObservationOutcome = "changed"
	ObservationNoChange ObservationOutcome = "no_change"
)

func (o ObservationOutcome) Valid() bool {
	return o == ObservationUnknown || o == ObservationBaseline || o == ObservationChanged || o == ObservationNoChange
}

// ObservationSpec is a user-selected web field sampled by the trusted runtime.
// The selector is passed to the browser's CSS querySelector API, never evaluated as script.
type ObservationSpec struct {
	URL      string           `json:"url"`
	Selector string           `json:"selector"`
	Field    ObservationField `json:"field"`
}

func (o ObservationSpec) Validate() error {
	if len(o.URL) > 2048 || strings.TrimSpace(o.URL) != o.URL || o.URL == "" || strings.ContainsAny(o.URL, "\r\n\t\x00") {
		return errors.New("observation url must be an absolute HTTP or HTTPS URL")
	}
	parsed, err := url.Parse(o.URL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" || parsed.Opaque != "" {
		return errors.New("observation url must be an absolute HTTP or HTTPS URL without credentials or a fragment")
	}
	if len(o.Selector) == 0 || len(o.Selector) > 1024 || strings.TrimSpace(o.Selector) != o.Selector || strings.ContainsRune(o.Selector, '\x00') {
		return errors.New("observation selector is required and must be at most 1024 bytes")
	}
	switch o.Field {
	case ObservationText, ObservationValue:
	case ObservationISODate:
		if ObservationHTTPSOrigin(o.URL) == "" || parsed.RawQuery != "" || parsed.ForceQuery {
			return errors.New("ISO date observation requires HTTPS without a query")
		}
	default:
		return errors.New("observation field must be text, value, or iso_date")
	}
	return nil
}

// ObservationHTTPSOrigin returns only the HTTPS origin, dropping path, query,
// and any fragment. The trusted Host verifies it acted on this same origin.
func ObservationHTTPSOrigin(raw string) string {
	value, err := url.Parse(raw)
	if err != nil || value.Scheme != "https" || value.Hostname() == "" || value.User != nil || value.Opaque != "" {
		return ""
	}
	return (&url.URL{Scheme: "https", Host: strings.ToLower(strings.TrimSuffix(value.Host, ":443"))}).String()
}

// ValidObservationISODate accepts one exact, bounded calendar date and no
// surrounding prose. Keep arbitrary browser text out of the schedule ledger.
func ValidObservationISODate(value string) bool {
	if len(value) != len("2006-01-02") || value[:4] == "0000" {
		return false
	}
	date, err := time.Parse("2006-01-02", value)
	return err == nil && date.Format("2006-01-02") == value
}

func (o ObservationSpec) ConfigHash() string {
	encoded, _ := json.Marshal(o)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

type RunStatus string

const (
	RunQueued             RunStatus = "queued"
	RunRunning            RunStatus = "running"
	RunWaitingUser        RunStatus = "waiting_user"
	RunPausing            RunStatus = "pausing"
	RunPaused             RunStatus = "paused"
	RunStopping           RunStatus = "stopping"
	RunCompleted          RunStatus = "completed"
	RunFailed             RunStatus = "failed"
	RunCancelled          RunStatus = "cancelled"
	RunSkipped            RunStatus = "skipped"
	RunMissed             RunStatus = "missed"
	RunFollowupPending    RunStatus = "followup_pending"
	RunFollowupDispatched RunStatus = "followup_dispatched"
	RunFollowupPaused     RunStatus = "followup_paused"
	RunFollowupUnknown    RunStatus = "followup_unknown"
)

func (s RunStatus) Valid() bool {
	switch s {
	case RunQueued, RunRunning, RunWaitingUser, RunPausing, RunPaused, RunStopping,
		RunCompleted, RunFailed, RunCancelled, RunSkipped, RunMissed, RunFollowupPending,
		RunFollowupDispatched, RunFollowupPaused, RunFollowupUnknown:
		return true
	default:
		return false
	}
}

func (s RunStatus) Active() bool {
	switch s {
	case RunQueued, RunRunning, RunWaitingUser, RunPausing, RunPaused, RunStopping, RunFollowupPending:
		return true
	default:
		return false
	}
}

type SkipReason string

const (
	SkipDSTGap              SkipReason = "dst_gap"
	SkipOverlap             SkipReason = "overlap"
	SkipAuthorizationEnded  SkipReason = "authorization_ended"
	SkipPersonalRuleRevoked SkipReason = "personal_rule_revoked"
	SkipBudgetProtection    SkipReason = "budget_protection"
)

func (r SkipReason) Valid() bool {
	switch r {
	case SkipDSTGap, SkipOverlap, SkipAuthorizationEnded, SkipPersonalRuleRevoked, SkipBudgetProtection:
		return true
	default:
		return false
	}
}

type BudgetPolicyVersion string

const (
	BudgetPolicyLegacyFixed BudgetPolicyVersion = "legacy.fixed.v0"
	BudgetPolicyAutoRenew   BudgetPolicyVersion = "morde.auto_renew.v1"
)

// BudgetProtection is an internal, versioned schedule snapshot. Public
// schedule APIs do not accept this policy until AR13 calibrates its limits.
type BudgetProtection struct {
	CalibrationVersion string `json:"-"`
	WindowSeconds      int64  `json:"-"`
	MaxActiveSeconds   int64  `json:"-"`
	MaxToolCalls       int64  `json:"-"`
	MaxModelTokens     int64  `json:"-"`
}

func (p *BudgetProtection) Validate(initial task.Budget) error {
	if p == nil || strings.TrimSpace(p.CalibrationVersion) == "" || len(p.CalibrationVersion) > 128 ||
		p.WindowSeconds < 1 || p.WindowSeconds > 31_536_000 ||
		p.MaxActiveSeconds < initial.ActiveSeconds || p.MaxActiveSeconds > 31_536_000 ||
		p.MaxToolCalls < initial.ToolCalls || p.MaxToolCalls > 1_000_000 ||
		p.MaxModelTokens < initial.ModelTokens || p.MaxModelTokens > 2_147_483_647 {
		return errors.New("schedule budget protection is invalid")
	}
	return nil
}

type Action string

const (
	ActionEnable  Action = "enable"
	ActionDisable Action = "disable"
)

type CurrentRunAction string

const (
	CurrentRunContinue CurrentRunAction = "continue"
	CurrentRunCancel   CurrentRunAction = "cancel"
)

// PersonalRuleBinding records explicit reuse of one active personal rule and
// the exact personal memory revision that authorized it. Source fields are
// derived by the server and are never accepted as authority from a caller.
type PersonalRuleBinding struct {
	CandidateID          string `json:"candidate_id"`
	CandidateRevision    int64  `json:"candidate_revision"`
	SourceMemoryID       string `json:"source_memory_id"`
	SourceMemoryRevision int64  `json:"source_memory_revision"`
}

// PersonalRuleSelection is the client-supplied portion of a binding. The
// store resolves and verifies the candidate's current source memory revision.
type PersonalRuleSelection struct {
	CandidateID       string `json:"candidate_id"`
	CandidateRevision int64  `json:"candidate_revision"`
}

// FollowupSpec binds a one-time Schedule to one exact Task external wait. It
// can only wake that existing Task; it never authorizes creating a replacement.
type FollowupSpec struct {
	ConversationID string `json:"conversation_id"`
	TaskID         string `json:"task_id"`
	TaskRevision   int64  `json:"task_revision"`
	WaitSequence   int64  `json:"wait_sequence"`
	EventType      string `json:"event_type"`
}

func (f FollowupSpec) Validate() error {
	if !domain.ValidConversationID(f.ConversationID) || !domain.ValidTaskID(f.TaskID) ||
		f.TaskRevision < 0 || f.WaitSequence < 1 {
		return errors.New("schedule follow-up target is invalid")
	}
	switch f.EventType {
	case "connector_state_changed", "device_online", "external_confirmation", "resource_changed", "workspace_changed":
		return nil
	default:
		return errors.New("schedule follow-up event type is invalid")
	}
}

type FollowupReceiptStatus string

const (
	FollowupReceiptPending    FollowupReceiptStatus = "pending"
	FollowupReceiptDispatched FollowupReceiptStatus = "dispatched"
	FollowupReceiptPaused     FollowupReceiptStatus = "paused"
	FollowupReceiptUnknown    FollowupReceiptStatus = "unknown"
)

func (s FollowupReceiptStatus) Valid() bool {
	return s == FollowupReceiptPending || s == FollowupReceiptDispatched ||
		s == FollowupReceiptPaused || s == FollowupReceiptUnknown
}

// FollowupReceipt is the durable handoff record for one Schedule occurrence.
// It contains identifiers only; the Task wait itself remains the authority.
type FollowupReceipt struct {
	ID                         string
	ScheduleID                 string
	OwnerID                    string
	ConversationID             string
	TaskID                     string
	TaskRevision               int64
	WaitSequence               int64
	EventType                  string
	SourceAuthorizationVersion int64
	ConfigurationCurrent       bool `json:"-"`
	OccurrenceKey              string
	Status                     FollowupReceiptStatus
	Attempt                    int
	FailureCode                string
	NextAttemptAt              *time.Time
	CreatedAt                  time.Time
	UpdatedAt                  time.Time
	DispatchedAt               *time.Time
}

// Followup is the server-owned authorization state for the client-supplied
// exact wait binding. LastReceipt is populated by read queries only.
type Followup struct {
	FollowupSpec
	AuthorizationVersion int64
	Enabled              bool
	LastReceipt          *FollowupReceipt
}

type PersonalRuleValidationStatus string

const (
	PersonalRuleNotBound  PersonalRuleValidationStatus = "not_bound"
	PersonalRuleValidated PersonalRuleValidationStatus = "validated"
	PersonalRuleRevoked   PersonalRuleValidationStatus = "revoked"
)

type Schedule struct {
	ID                    string
	OwnerID               string
	Version               int64
	Status                Status
	HostID                string
	ModelID               string
	Title                 string
	Objective             string
	FileDeliveryIntent    task.FileDeliveryIntent `json:"file_delivery_intent"`
	Timing                Timing
	Budget                task.Budget
	Authorization         task.Authorization
	MisfirePolicy         MisfirePolicy
	NotificationEvents    []NotificationEvent
	Observation           *ObservationSpec
	ObservationConfigHash string
	BaselineFingerprint   string
	PersonalRule          *PersonalRuleBinding
	Followup              *Followup `json:"-"`
	// OriginConversationID is an internal, explicit opt-in for result delivery only.
	OriginConversationID string `json:"-"`
	// ExecutionPolicy is an internal control-plane policy and is omitted from
	// public JSON responses. Blank values from legacy callers mean standard.
	ExecutionPolicy ExecutionPolicy `json:"-"`
	// Budget policy fields are server-only. Empty policy values are normalized
	// to the historical fixed-budget contract by the store.
	BudgetPolicyVersion BudgetPolicyVersion `json:"-"`
	BudgetProtection    *BudgetProtection   `json:"-"`
	NextOccurrenceKey   string
	NextRunAt           *time.Time
	NextCheckAt         *time.Time
	LastRun             *Run
	CurrentRun          *Run
	CreatedAt           time.Time
	UpdatedAt           time.Time
	ExecutionEpoch      int64
}

type Run struct {
	ID                           string
	ScheduleID                   string
	ScheduleVersion              int64
	OccurrenceKey                string
	ScheduledAt                  *time.Time
	CoalescedCount               int64
	Status                       RunStatus
	FollowupReceiptID            string
	FollowupStatus               FollowupReceiptStatus
	FollowupFailureCode          string
	FollowupAttempt              int
	FollowupNextAttemptAt        *time.Time
	SkipReason                   *SkipReason
	TaskID                       *string
	NotificationEvents           []NotificationEvent
	Observation                  *ObservationSpec
	PersonalRule                 *PersonalRuleBinding
	PersonalRuleValidationStatus PersonalRuleValidationStatus
	PersonalRuleValidatedAt      *time.Time
	PersonalRuleRevokedAt        *time.Time
	ObservationConfigHash        string
	ObservationOutcome           ObservationOutcome
	ObservationFingerprint       string
	CreatedAt                    time.Time
	UpdatedAt                    time.Time
	FinishedAt                   *time.Time
}

func IsMisfire(scheduledAt, observedAt time.Time) bool {
	return scheduledAt.Before(observedAt.Add(-MisfireGrace))
}

type Occurrence struct {
	Key            string
	ScheduledAt    *time.Time
	CheckAt        time.Time
	Status         RunStatus
	SkipReason     *SkipReason
	CoalescedCount int64
}

var (
	datePattern          = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	localTimePattern     = regexp.MustCompile(`^(?:[01][0-9]|2[0-3]):[0-5][0-9]$`)
	ruleCandidatePattern = regexp.MustCompile(`^r_[a-z0-9]{8}$`)
	idAlphabet           = "abcdefghijklmnopqrstuvwxyz0123456789"
)

func validRuleBindingID(value string) bool { return ruleCandidatePattern.MatchString(value) }

func NewID() (string, error)    { return newID('j') }
func NewRunID() (string, error) { return newID('y') }

func ValidID(value string) bool    { return validID(value, 'j') }
func ValidRunID(value string) bool { return validID(value, 'y') }

func newID(prefix byte) (string, error) {
	var value [8]byte
	value[0] = prefix
	max := big.NewInt(int64(len(idAlphabet)))
	for i := 1; i < len(value); i++ {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", fmt.Errorf("generate schedule id: %w", err)
		}
		value[i] = idAlphabet[n.Int64()]
	}
	return string(value[:]), nil
}

func validID(value string, prefix byte) bool {
	if len(value) != 8 || value[0] != prefix {
		return false
	}
	for i := 1; i < len(value); i++ {
		if !strings.ContainsRune(idAlphabet, rune(value[i])) {
			return false
		}
	}
	return true
}

func (t Timing) Validate() error {
	if t.TimeZone == "" || len(t.TimeZone) > 64 {
		return errors.New("time_zone is required")
	}
	location, err := time.LoadLocation(t.TimeZone)
	if err != nil {
		return errors.New("time_zone must be an IANA timezone")
	}
	switch t.Kind {
	case TimingOnce:
		if t.RunAt == "" || t.StartsOn != "" || t.LocalTime != "" || len(t.Weekdays) != 0 || t.IntervalHours != 0 || t.AnchorAt != "" || !hasRFC3339Offset(t.RunAt) {
			return errors.New("once timing requires run_at with an explicit RFC3339 offset and time_zone")
		}
		if _, err := time.Parse(time.RFC3339Nano, t.RunAt); err != nil {
			return errors.New("run_at must be RFC3339")
		}
	case TimingDaily, TimingWeekly:
		if t.RunAt != "" || t.IntervalHours != 0 || t.AnchorAt != "" || !datePattern.MatchString(t.StartsOn) || !validDate(t.StartsOn) || !localTimePattern.MatchString(t.LocalTime) {
			return errors.New("recurring timing requires starts_on and local_time")
		}
		if t.Kind == TimingDaily && len(t.Weekdays) != 0 {
			return errors.New("daily timing cannot specify weekdays")
		}
		if t.Kind == TimingWeekly {
			if len(t.Weekdays) < 1 || len(t.Weekdays) > 7 {
				return errors.New("weekly timing requires one to seven weekdays")
			}
			seen := make(map[int]struct{}, len(t.Weekdays))
			for _, day := range t.Weekdays {
				if day < 1 || day > 7 {
					return errors.New("weekday must use ISO weekday numbering")
				}
				if _, ok := seen[day]; ok {
					return errors.New("weekdays must be unique")
				}
				seen[day] = struct{}{}
			}
		}
	case TimingEveryNHours:
		if t.RunAt != "" || t.StartsOn != "" || t.LocalTime != "" || len(t.Weekdays) != 0 ||
			t.IntervalHours < MinIntervalHours || t.IntervalHours > MaxIntervalHours {
			return errors.New("every_n_hours timing requires interval_hours from 1 to 168")
		}
		if t.AnchorAt != "" {
			if !hasRFC3339Offset(t.AnchorAt) {
				return errors.New("anchor_at must be an RFC3339 instant with an explicit offset")
			}
			anchor, err := time.Parse(time.RFC3339Nano, t.AnchorAt)
			if err != nil {
				return errors.New("anchor_at must be RFC3339")
			}
			if anchor.Nanosecond()%int(time.Microsecond) != 0 {
				return errors.New("anchor_at cannot exceed PostgreSQL microsecond precision")
			}
		}
	default:
		return errors.New("timing kind is invalid")
	}
	_ = location
	return nil
}

func Validate(s Schedule) error {
	if !ValidID(s.ID) || s.OwnerID == "" || s.Version < 1 || !s.Status.Valid() ||
		(s.HostID != "" && !domain.ValidHostID(s.HostID)) || s.ModelID == "" ||
		strings.TrimSpace(s.Title) == "" || len(strings.TrimSpace(s.Title)) > 32768 ||
		strings.TrimSpace(s.Objective) == "" || len(strings.TrimSpace(s.Objective)) > 32768 || !s.ExecutionPolicy.Valid() ||
		!s.FileDeliveryIntent.Valid() ||
		s.Authorization.Kind == "" || !s.MisfirePolicy.Valid() || s.ExecutionEpoch < 1 {
		return errors.New("schedule fields are invalid")
	}
	if s.ExecutionPolicy == ExecutionPolicyGoalFollowupReadOnly && (s.HostID != "" || s.Observation != nil) {
		return errors.New("read-only Goal follow-up schedule must be hostless and cannot configure computer observation")
	}
	if s.HostID == "" && s.Observation != nil {
		return errors.New("hostless schedule cannot configure computer observation")
	}
	if err := s.Timing.Validate(); err != nil {
		return err
	}
	if err := s.Budget.ValidateSchedule(); err != nil {
		return err
	}
	if s.BudgetPolicyVersion != "" && s.BudgetPolicyVersion != BudgetPolicyLegacyFixed && s.BudgetPolicyVersion != BudgetPolicyAutoRenew {
		return errors.New("schedule budget policy version is invalid")
	}
	if s.BudgetPolicyVersion == BudgetPolicyAutoRenew {
		if err := s.BudgetProtection.Validate(s.Budget); err != nil {
			return err
		}
	} else if s.BudgetProtection != nil {
		return errors.New("legacy schedule cannot have budget protection")
	}
	if s.PersonalRule != nil {
		if !validRuleBindingID(s.PersonalRule.CandidateID) || s.PersonalRule.CandidateRevision < 1 ||
			(s.PersonalRule.SourceMemoryID == "") != (s.PersonalRule.SourceMemoryRevision == 0) ||
			(s.PersonalRule.SourceMemoryID != "" && s.PersonalRule.SourceMemoryRevision < 1) {
			return errors.New("schedule personal rule binding is invalid")
		}
	}
	if s.Followup != nil {
		if s.Timing.Kind != TimingOnce || s.Observation != nil || s.PersonalRule != nil ||
			s.OriginConversationID != "" || s.Followup.Validate() != nil || s.Followup.AuthorizationVersion < 0 {
			return errors.New("schedule follow-up binding is invalid")
		}
		if s.Followup.LastReceipt != nil && (!domain.ValidOperationID(s.Followup.LastReceipt.ID) ||
			!s.Followup.LastReceipt.Status.Valid() || s.Followup.LastReceipt.Attempt < 0) {
			return errors.New("schedule follow-up receipt is invalid")
		}
	}
	seen := make(map[NotificationEvent]struct{}, len(s.NotificationEvents))
	for _, event := range s.NotificationEvents {
		if !event.Valid() {
			return errors.New("notification event is invalid")
		}
		if _, ok := seen[event]; ok {
			return errors.New("notification events must be unique")
		}
		seen[event] = struct{}{}
	}
	if s.Observation == nil {
		if s.ObservationConfigHash != "" || s.BaselineFingerprint != "" {
			return errors.New("schedule without observation cannot have observation state")
		}
	} else if err := s.Observation.Validate(); err != nil {
		return err
	} else if s.ObservationConfigHash != s.Observation.ConfigHash() || (s.BaselineFingerprint != "" && !validFingerprint(s.BaselineFingerprint)) {
		return errors.New("schedule observation state is invalid")
	}
	if s.Status == StatusEnabled && (s.NextOccurrenceKey == "" || s.NextCheckAt == nil) {
		return errors.New("enabled schedule requires a next occurrence")
	}
	return nil
}

func validFingerprint(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil && strings.ToLower(value) == value
}

func FirstOccurrence(t Timing, now time.Time) (Occurrence, error) {
	if err := t.Validate(); err != nil {
		return Occurrence{}, err
	}
	if t.Kind == TimingOnce {
		runAt, _ := time.Parse(time.RFC3339Nano, t.RunAt)
		runAt = runAt.UTC()
		return Occurrence{Key: "once:" + runAt.Format(time.RFC3339Nano), ScheduledAt: &runAt, CheckAt: runAt, Status: RunQueued}, nil
	}
	if t.Kind == TimingEveryNHours {
		if t.AnchorAt != "" {
			return firstAnchoredIntervalOccurrence(t, now), nil
		}
		return intervalOccurrence(now.UTC().Truncate(time.Microsecond).Add(time.Minute)), nil
	}
	date, _ := time.Parse("2006-01-02", t.StartsOn)
	location, _ := time.LoadLocation(t.TimeZone)
	localNow := now.In(location)
	if today := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, time.UTC); today.After(date) {
		date = today
	}
	for tries := 0; tries < 370; tries++ {
		if t.Kind != TimingWeekly || containsWeekday(t.Weekdays, isoWeekday(date)) {
			occurrence, err := occurrenceOnDate(t, date)
			if err != nil {
				return Occurrence{}, err
			}
			if occurrence.CheckAt.After(now) || occurrence.CheckAt.Equal(now) {
				return occurrence, nil
			}
		}
		date = date.AddDate(0, 0, 1)
	}
	return Occurrence{}, errors.New("could not find next schedule occurrence")
}

func firstAnchoredIntervalOccurrence(t Timing, now time.Time) Occurrence {
	anchor, _ := time.Parse(time.RFC3339Nano, t.AnchorAt)
	// PostgreSQL stores occurrence timestamps at microsecond precision.
	anchor = anchor.UTC().Truncate(time.Microsecond)
	now = now.UTC().Truncate(time.Microsecond)
	if anchor.After(now) {
		return intervalOccurrence(anchor)
	}
	intervalSeconds := int64(t.IntervalHours * 60 * 60)
	intervalNanos := intervalSeconds * int64(time.Second)
	deltaSeconds := now.Unix() - anchor.Unix()
	deltaNanos := int64(now.Nanosecond() - anchor.Nanosecond())
	phaseNanos := ((deltaSeconds%intervalSeconds)*int64(time.Second) + deltaNanos) % intervalNanos
	if phaseNanos < 0 {
		phaseNanos += intervalNanos
	}
	return intervalOccurrence(now.Add(time.Duration(intervalNanos - phaseNanos)))
}

func NextOccurrence(t Timing, currentKey string) (Occurrence, error) {
	if err := t.Validate(); err != nil {
		return Occurrence{}, err
	}
	if t.Kind == TimingOnce {
		return Occurrence{}, nil
	}
	if t.Kind == TimingEveryNHours {
		current, err := instantFromIntervalKey(currentKey)
		if err != nil {
			return Occurrence{}, err
		}
		return intervalOccurrence(current.Add(time.Duration(t.IntervalHours) * time.Hour)), nil
	}
	date, err := dateFromOccurrenceKey(currentKey)
	if err != nil {
		return Occurrence{}, err
	}
	for tries := 0; tries < 370; tries++ {
		date = date.AddDate(0, 0, 1)
		if t.Kind != TimingWeekly || containsWeekday(t.Weekdays, isoWeekday(date)) {
			return occurrenceOnDate(t, date)
		}
	}
	return Occurrence{}, errors.New("could not find next schedule occurrence")
}

func intervalOccurrence(at time.Time) Occurrence {
	at = at.UTC()
	return Occurrence{Key: "every_n_hours:" + at.Format(time.RFC3339Nano), ScheduledAt: &at, CheckAt: at, Status: RunQueued}
}

func instantFromIntervalKey(key string) (time.Time, error) {
	const prefix = "every_n_hours:"
	if !strings.HasPrefix(key, prefix) {
		return time.Time{}, errors.New("occurrence key is invalid")
	}
	value, err := time.Parse(time.RFC3339Nano, strings.TrimPrefix(key, prefix))
	if err != nil || key != prefix+value.UTC().Format(time.RFC3339Nano) {
		return time.Time{}, errors.New("occurrence key is invalid")
	}
	return value.UTC(), nil
}

// LatestDue coalesces all elapsed occurrences into the latest elapsed local slot.
func LatestDue(t Timing, current Occurrence, now time.Time) (Occurrence, int64, error) {
	if t.Kind == TimingOnce || current.CheckAt.After(now) {
		return current, 0, nil
	}
	latest := current
	var count int64
	for count < 100000 {
		next, err := NextOccurrence(t, latest.Key)
		if err != nil {
			return Occurrence{}, 0, err
		}
		if next.CheckAt.After(now) {
			return latest, count, nil
		}
		latest = next
		count++
	}
	return Occurrence{}, 0, errors.New("too many missed schedule occurrences")
}

func occurrenceOnDate(t Timing, date time.Time) (Occurrence, error) {
	hour, minute, _ := timeFields(t.LocalTime)
	location, err := time.LoadLocation(t.TimeZone)
	if err != nil {
		return Occurrence{}, errors.New("time_zone must be an IANA timezone")
	}
	dateKey := date.Format("2006-01-02")
	key := dateKey + "T" + t.LocalTime
	scheduled, check, gap := resolveLocal(date.Year(), date.Month(), date.Day(), hour, minute, location)
	if gap {
		reason := SkipDSTGap
		return Occurrence{Key: key, CheckAt: check, Status: RunSkipped, SkipReason: &reason}, nil
	}
	return Occurrence{Key: key, ScheduledAt: &scheduled, CheckAt: scheduled, Status: RunQueued}, nil
}

func resolveLocal(year int, month time.Month, day, hour, minute int, location *time.Location) (time.Time, time.Time, bool) {
	civil := time.Date(year, month, day, hour, minute, 0, 0, time.UTC)
	offsets := make(map[int]struct{})
	for instant := civil.Add(-48 * time.Hour); !instant.After(civil.Add(48 * time.Hour)); instant = instant.Add(time.Hour) {
		_, offset := instant.In(location).Zone()
		offsets[offset] = struct{}{}
	}
	candidates := make([]time.Time, 0, 2)
	for offset := range offsets {
		instant := civil.Add(-time.Duration(offset) * time.Second)
		local := instant.In(location)
		if local.Year() == year && local.Month() == month && local.Day() == day && local.Hour() == hour && local.Minute() == minute {
			candidates = append(candidates, instant.UTC())
		}
	}
	if len(candidates) > 0 {
		sort.Slice(candidates, func(i, j int) bool { return candidates[i].Before(candidates[j]) })
		return candidates[0], candidates[0], false
	}
	// For a skipped wall time, schedule the ledger write at the transition's first valid local minute.
	wall := civil.Format("2006-01-02 15:04")
	for instant := civil.Add(-24 * time.Hour); !instant.After(civil.Add(48 * time.Hour)); instant = instant.Add(time.Minute) {
		local := instant.In(location)
		if local.Format("2006-01-02 15:04") > wall {
			return time.Time{}, instant.UTC(), true
		}
	}
	return time.Time{}, civil.Add(24 * time.Hour), true
}

func dateFromOccurrenceKey(key string) (time.Time, error) {
	if len(key) < 16 || key[10] != 'T' {
		return time.Time{}, errors.New("occurrence key is invalid")
	}
	date, err := time.Parse("2006-01-02", key[:10])
	if err != nil || !localTimePattern.MatchString(key[11:]) {
		return time.Time{}, errors.New("occurrence key is invalid")
	}
	return date, nil
}

func timeFields(value string) (int, int, int) {
	parsed, _ := time.Parse("15:04", value)
	return parsed.Hour(), parsed.Minute(), 0
}

func isoWeekday(date time.Time) int {
	day := int(date.Weekday())
	if day == 0 {
		return 7
	}
	return day
}

func containsWeekday(values []int, target int) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func validDate(value string) bool {
	_, err := time.Parse("2006-01-02", value)
	return err == nil
}

func hasRFC3339Offset(value string) bool {
	return strings.HasSuffix(value, "Z") || regexp.MustCompile(`[+-]\d{2}:\d{2}$`).MatchString(value)
}
