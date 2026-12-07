package monitor

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strings"
	"time"

	"morde/server/internal/domain"
)

const (
	MaxEvidenceStateBytes = 64
	MaxProbeReasonBytes   = 64
	MaxProbeDuration      = 2 * time.Minute
)

var (
	monitorIDAlphabet   = "abcdefghijklmnopqrstuvwxyz0123456789"
	monitorIDPattern    = regexp.MustCompile(`^n[a-z0-9]{7}$`)
	probeCodePattern    = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)
	evidenceCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)
)

// Record is the durable monitor definition and its latest scheduling state.
// It holds only bounded evidence codes; probe response bodies and file content
// are never placed in a Record.
type Record struct {
	Monitor
	ID              string
	Generation      int64
	LeaseVersion    int64 `json:"-"`
	NextCheckAt     *time.Time
	LastObservation *Observation
	Lease           *Lease
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// Lease fences work that was claimed before a pause, stop, expiry, or later
// claim. Generation changes on control actions; Version tracks user-visible
// configuration/state changes; Lease.Version distinguishes claims within a
// generation.
type Lease struct {
	Owner                string
	Version              int64
	Generation           int64
	AuthorizationVersion int64
	ExpiresAt            time.Time
}

type Evidence struct {
	// StateCode is a low-cardinality state token such as "completed" or
	// "unmatched". It must never contain raw page text, command output, or paths.
	StateCode         string
	TargetRevision    int64
	ElapsedMillis     int64
	ResponseTruncated bool
}

type Observation struct {
	Outcome   ProbeOutcome
	Reason    string
	Evidence  Evidence
	CheckedAt time.Time
}

func (observation Observation) Normalize() Observation {
	observation.CheckedAt = normalizeMonitorTime(observation.CheckedAt)
	return observation
}

type ControlAction string

const (
	ControlPause  ControlAction = "pause"
	ControlResume ControlAction = "resume"
	ControlStop   ControlAction = "stop"
)

func NewID() (string, error) {
	var result [8]byte
	result[0] = 'n'
	max := big.NewInt(int64(len(monitorIDAlphabet)))
	for i := 1; i < len(result); i++ {
		value, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", fmt.Errorf("generate monitor id: %w", err)
		}
		result[i] = monitorIDAlphabet[value.Int64()]
	}
	return string(result[:]), nil
}

func ValidID(value string) bool { return monitorIDPattern.MatchString(value) }

func (record Record) Validate() error {
	if !ValidID(record.ID) || record.Generation < 1 || record.LeaseVersion < 0 ||
		record.Version < 1 || record.AuthorizationVersion < 1 ||
		record.CreatedAt.IsZero() || record.UpdatedAt.IsZero() || record.UpdatedAt.Before(record.CreatedAt) {
		return errors.New("monitor record identity or timestamps are invalid")
	}
	if err := record.Monitor.Validate(); err != nil {
		return err
	}
	if !record.Policy.ExpiresAt.After(record.CreatedAt) {
		return errors.New("monitor expiry must follow its creation time")
	}
	if record.Status == StatusEnabled {
		if record.NextCheckAt == nil || record.NextCheckAt.IsZero() {
			return errors.New("enabled monitor requires a next check time")
		}
	} else if record.NextCheckAt != nil {
		return errors.New("inactive monitor cannot have a next check time")
	}
	if record.LastObservation != nil {
		if err := record.LastObservation.Validate(); err != nil {
			return err
		}
	}
	if record.Lease != nil {
		if record.Status != StatusEnabled || record.Lease.Owner == "" || strings.TrimSpace(record.Lease.Owner) != record.Lease.Owner ||
			len(record.Lease.Owner) > 255 || strings.ContainsAny(record.Lease.Owner, "\x00\r\n") ||
			record.Lease.Version < 1 || record.Lease.Version != record.LeaseVersion || record.Lease.Generation != record.Generation ||
			record.Lease.AuthorizationVersion != record.AuthorizationVersion || record.Lease.ExpiresAt.IsZero() {
			return errors.New("monitor lease is invalid")
		}
	}
	return nil
}

func (evidence Evidence) Validate() error {
	if len(evidence.StateCode) > MaxEvidenceStateBytes ||
		(evidence.StateCode != "" && !evidenceCodePattern.MatchString(evidence.StateCode)) ||
		evidence.TargetRevision < 0 || evidence.ElapsedMillis < 0 || evidence.ElapsedMillis > MaxProbeDuration.Milliseconds() {
		return errors.New("monitor evidence is invalid")
	}
	return nil
}

func (observation Observation) Validate() error {
	if !observation.Outcome.Valid() || observation.CheckedAt.IsZero() || len(observation.Reason) > MaxProbeReasonBytes ||
		(observation.Reason != "" && !probeCodePattern.MatchString(observation.Reason)) {
		return errors.New("monitor observation is invalid")
	}
	return observation.Evidence.Validate()
}

// Normalize puts persisted timestamps on PostgreSQL's microsecond precision.
func (record Record) Normalize() Record {
	record.Policy.ExpiresAt = normalizeMonitorTime(record.Policy.ExpiresAt)
	if record.NextCheckAt != nil {
		next := normalizeMonitorTime(*record.NextCheckAt)
		record.NextCheckAt = &next
	}
	if record.LastObservation != nil {
		observation := *record.LastObservation
		observation.CheckedAt = normalizeMonitorTime(observation.CheckedAt)
		record.LastObservation = &observation
	}
	if record.Lease != nil {
		lease := *record.Lease
		lease.ExpiresAt = normalizeMonitorTime(lease.ExpiresAt)
		record.Lease = &lease
	}
	record.CreatedAt = normalizeMonitorTime(record.CreatedAt)
	record.UpdatedAt = normalizeMonitorTime(record.UpdatedAt)
	return record
}

func normalizeMonitorTime(value time.Time) time.Time {
	if value.IsZero() {
		return value
	}
	return value.UTC().Truncate(time.Microsecond)
}

// ApplyObservation accepts a result only for the exact live lease and returns
// a new immutable value. A stale worker result cannot revive a paused/stopped
// monitor or overwrite a later generation's status.
func (record Record) ApplyObservation(observation Observation, expected Lease, now time.Time, defaultInterval time.Duration) (Record, error) {
	record = record.Normalize()
	observation.CheckedAt = normalizeMonitorTime(observation.CheckedAt)
	expected.ExpiresAt = normalizeMonitorTime(expected.ExpiresAt)
	now = normalizeMonitorTime(now)
	if err := record.Validate(); err != nil {
		return Record{}, err
	}
	if err := observation.Validate(); err != nil {
		return Record{}, err
	}
	if now.IsZero() || defaultInterval <= 0 || record.Lease == nil || record.Status != StatusEnabled ||
		record.Generation != expected.Generation || record.Lease.Generation != expected.Generation ||
		record.Lease.Version != expected.Version || record.Lease.Owner != expected.Owner ||
		record.AuthorizationVersion != expected.AuthorizationVersion ||
		!record.Lease.ExpiresAt.Equal(expected.ExpiresAt) || !record.Lease.ExpiresAt.After(now) {
		return Record{}, domain.NewError(domain.CodeConflict, "monitor lease is stale")
	}
	if observation.CheckedAt.After(now.Add(5*time.Second)) || observation.CheckedAt.Before(record.CreatedAt) {
		return Record{}, domain.InvalidArgument("observation", "monitor observation time is invalid")
	}
	record.LastObservation = cloneObservation(&observation)
	record.Lease = nil
	record.UpdatedAt = now.UTC()
	if !now.Before(record.Policy.ExpiresAt) {
		record.Status = StatusExpired
		record.NextCheckAt = nil
		return record, nil
	}
	if observation.Outcome == OutcomeSatisfied && record.Policy.Mode == ModeOnce {
		record.Status = StatusSatisfied
		record.NextCheckAt = nil
		return record, nil
	}
	interval := record.Policy.CheckInterval
	if record.Policy.Mode == ModeOnce {
		interval = defaultInterval
	}
	next := now.Add(interval).UTC()
	if next.After(record.Policy.ExpiresAt) {
		next = record.Policy.ExpiresAt.UTC()
	}
	record.NextCheckAt = &next
	return record, nil
}

func (record Record) ApplyControl(action ControlAction, expectedVersion int64, now time.Time) (Record, error) {
	record = record.Normalize()
	now = normalizeMonitorTime(now)
	if err := record.Validate(); err != nil {
		return Record{}, err
	}
	if expectedVersion < 1 || record.Version != expectedVersion || now.IsZero() {
		return Record{}, domain.NewError(domain.CodeConflict, "monitor version changed")
	}
	if record.Version == math.MaxInt64 || record.Generation == math.MaxInt64 {
		return Record{}, domain.NewError(domain.CodeInvalidState, "monitor version is exhausted")
	}
	switch action {
	case ControlPause:
		if record.Status != StatusEnabled {
			return Record{}, domain.NewError(domain.CodeInvalidState, "monitor cannot be paused in its current state")
		}
		record.Status = StatusPaused
	case ControlResume:
		if record.Status != StatusPaused || !now.Before(record.Policy.ExpiresAt) {
			return Record{}, domain.NewError(domain.CodeInvalidState, "monitor cannot be resumed in its current state")
		}
		record.Status = StatusEnabled
		next := now.UTC()
		record.NextCheckAt = &next
	case ControlStop:
		if record.Status != StatusEnabled && record.Status != StatusPaused {
			return Record{}, domain.NewError(domain.CodeInvalidState, "monitor cannot be stopped in its current state")
		}
		record.Status = StatusStopped
	default:
		return Record{}, domain.InvalidArgument("action", "monitor action is invalid")
	}
	record.Version++
	record.Generation++
	record.Lease = nil
	if record.Status != StatusEnabled {
		record.NextCheckAt = nil
	}
	record.UpdatedAt = now.UTC()
	return record, nil
}

func cloneObservation(observation *Observation) *Observation {
	if observation == nil {
		return nil
	}
	cloned := *observation
	return &cloned
}
