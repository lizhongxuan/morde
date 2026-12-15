package monitor

import (
	"testing"
	"time"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestNewIDAndRecordValidation(t *testing.T) {
	id, err := NewID()
	if err != nil || !ValidID(id) {
		t.Fatalf("NewID() = %q, %v", id, err)
	}
	if ValidID("n123456") || ValidID("N1234567") || ValidID("n123456!") {
		t.Fatal("invalid monitor identity passed validation")
	}

	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	record := validMonitorRecord(now)
	if err := record.Validate(); err != nil {
		t.Fatalf("valid monitor record rejected: %v", err)
	}
	record.NextCheckAt = nil
	if err := record.Validate(); err == nil {
		t.Fatal("enabled monitor without a next check passed validation")
	}
	record = validMonitorRecord(now)
	record.Policy.ExpiresAt = record.CreatedAt
	if err := record.Validate(); err == nil {
		t.Fatal("monitor expiry at its creation time passed validation")
	}
	record = validMonitorRecord(now)
	record.Lease.Version++
	if err := record.Validate(); err == nil {
		t.Fatal("monitor lease version mismatch passed validation")
	}
}

func TestRecordNormalizeUsesUTCAndMicroseconds(t *testing.T) {
	zone := time.FixedZone("offset", 5*60*60+30*60)
	created := time.Date(2026, 12, 7, 18, 30, 0, 123456789, zone)
	updated := created.Add(2 * time.Second)
	expires := created.Add(time.Hour + 333*time.Nanosecond)
	next := created.Add(5 * time.Second)
	checked := created.Add(time.Minute)
	leaseExpiry := created.Add(2 * time.Minute)
	record := validMonitorRecord(created)
	record.CreatedAt = created
	record.UpdatedAt = updated
	record.Policy.ExpiresAt = expires
	record.NextCheckAt = &next
	record.LastObservation = &Observation{Outcome: OutcomeUncheckable, Reason: "target_unavailable", CheckedAt: checked}
	record.Lease.ExpiresAt = leaseExpiry

	normalized := record.Normalize()
	if !normalized.CreatedAt.Equal(created.UTC().Truncate(time.Microsecond)) ||
		!normalized.UpdatedAt.Equal(updated.UTC().Truncate(time.Microsecond)) ||
		!normalized.Policy.ExpiresAt.Equal(expires.UTC().Truncate(time.Microsecond)) ||
		normalized.NextCheckAt == nil || !normalized.NextCheckAt.Equal(next.UTC().Truncate(time.Microsecond)) ||
		normalized.LastObservation == nil || !normalized.LastObservation.CheckedAt.Equal(checked.UTC().Truncate(time.Microsecond)) ||
		normalized.Lease == nil || !normalized.Lease.ExpiresAt.Equal(leaseExpiry.UTC().Truncate(time.Microsecond)) {
		t.Fatalf("normalized monitor timestamps = %#v", normalized)
	}
}

func TestObservationNormalizeHandlesZeroAndOffsetTime(t *testing.T) {
	if !(Observation{}).Normalize().CheckedAt.IsZero() {
		t.Fatal("normalizing a zero observation time produced a nonzero value")
	}
	checkedAt := time.Date(2026, 12, 7, 18, 30, 0, 987654321, time.FixedZone("offset", 5*60*60+30*60))
	observation := (Observation{CheckedAt: checkedAt}).Normalize()
	if !observation.CheckedAt.Equal(checkedAt.UTC().Truncate(time.Microsecond)) {
		t.Fatalf("normalized observation time = %s", observation.CheckedAt)
	}
}

func TestApplyObservationSatisfiesOneTimeMonitorAndReschedulesMismatch(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	record := validMonitorRecord(now)
	lease := *record.Lease
	observation := Observation{Outcome: OutcomeSatisfied, Reason: "matched", Evidence: Evidence{StateCode: "completed", TargetRevision: 3}, CheckedAt: now}

	updated, err := record.ApplyObservation(observation, lease, now, 30*time.Second)
	if err != nil {
		t.Fatalf("ApplyObservation(satisfied) error = %v", err)
	}
	if updated.Status != StatusSatisfied || updated.NextCheckAt != nil || updated.Lease != nil ||
		updated.LastObservation == nil || updated.LastObservation.Outcome != OutcomeSatisfied {
		t.Fatalf("satisfied one-time monitor state = %#v", updated)
	}

	record = validMonitorRecord(now)
	lease = *record.Lease
	observation.Outcome = OutcomeUnsatisfied
	observation.Reason = "state_mismatch"
	updated, err = record.ApplyObservation(observation, lease, now, 30*time.Second)
	if err != nil {
		t.Fatalf("ApplyObservation(unsatisfied) error = %v", err)
	}
	if updated.Status != StatusEnabled || updated.NextCheckAt == nil || !updated.NextCheckAt.Equal(now.Add(30*time.Second)) || updated.Lease != nil {
		t.Fatalf("unsatisfied one-time monitor was not rescheduled: %#v", updated)
	}
}

func TestApplyObservationRejectsStaleLeaseAndExpiresMonitor(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	record := validMonitorRecord(now)
	lease := *record.Lease
	stale := lease
	stale.Generation++
	observation := Observation{Outcome: OutcomeUncheckable, Reason: "target_unavailable", CheckedAt: now}
	if _, err := record.ApplyObservation(observation, stale, now, 30*time.Second); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("stale lease error = %v, want conflict", err)
	}

	record.Lease.ExpiresAt = record.Policy.ExpiresAt.Add(time.Minute)
	lease = *record.Lease
	updated, err := record.ApplyObservation(observation, lease, record.Policy.ExpiresAt, 30*time.Second)
	if err != nil {
		t.Fatalf("ApplyObservation(expired) error = %v", err)
	}
	if updated.Status != StatusExpired || updated.NextCheckAt != nil || updated.Lease != nil {
		t.Fatalf("expired monitor state = %#v", updated)
	}
}

func TestApplyControlFencesOldWorkAcrossPauseResumeAndStop(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	record := validMonitorRecord(now)
	oldLease := *record.Lease

	paused, err := record.ApplyControl(ControlPause, 1, now.Add(time.Second))
	if err != nil || paused.Status != StatusPaused || paused.Lease != nil || paused.NextCheckAt != nil || paused.Generation != 2 {
		t.Fatalf("paused monitor = %#v, err=%v", paused, err)
	}
	observation := Observation{Outcome: OutcomeSatisfied, Reason: "matched", CheckedAt: now.Add(time.Second)}
	if _, err := paused.ApplyObservation(observation, oldLease, now.Add(2*time.Second), 30*time.Second); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("late observation after pause error = %v, want conflict", err)
	}

	resumed, err := paused.ApplyControl(ControlResume, paused.Version, now.Add(3*time.Second))
	if err != nil || resumed.Status != StatusEnabled || resumed.Lease != nil || resumed.NextCheckAt == nil ||
		!resumed.NextCheckAt.Equal(now.Add(3*time.Second)) || resumed.Generation != 3 {
		t.Fatalf("resumed monitor = %#v, err=%v", resumed, err)
	}
	stopped, err := resumed.ApplyControl(ControlStop, resumed.Version, now.Add(4*time.Second))
	if err != nil || stopped.Status != StatusStopped || stopped.NextCheckAt != nil || stopped.Generation != 4 {
		t.Fatalf("stopped monitor = %#v, err=%v", stopped, err)
	}
	if _, err := record.ApplyControl(ControlStop, 99, now); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("stale control version error = %v, want conflict", err)
	}
}

func TestObservationEvidenceRejectsRawFreeformText(t *testing.T) {
	observation := Observation{Outcome: OutcomeSatisfied, Reason: "matched", CheckedAt: time.Now().UTC(),
		Evidence: Evidence{StateCode: "the page says user@example.com"}}
	if err := observation.Validate(); err == nil {
		t.Fatal("freeform sensitive evidence passed validation")
	}
}

func validMonitorRecord(now time.Time) Record {
	next := now.UTC()
	expires := now.Add(time.Hour).UTC()
	return Record{
		Monitor: Monitor{
			OwnerID: "u1234567", ConversationID: "c1234567", Status: StatusEnabled,
			Condition: Condition{Kind: ConditionTask, Task: &TaskCondition{
				TaskID: "q1234567", TaskRevision: 3, Subject: TaskSubjectTask, ExpectedTaskState: task.StatusCompleted,
			}},
			Policy:  Policy{Mode: ModeOnce, ExpiresAt: expires},
			Action:  Action{Kind: ActionNotify, ConversationID: "c1234567"},
			Version: 1, AuthorizationVersion: 2,
		},
		ID: "n1234567", Generation: 1, LeaseVersion: 1, NextCheckAt: &next,
		Lease:     &Lease{Owner: "monitor-worker-1", Version: 1, Generation: 1, AuthorizationVersion: 2, ExpiresAt: now.Add(time.Minute).UTC()},
		CreatedAt: now.Add(-time.Minute).UTC(), UpdatedAt: now.Add(-time.Second).UTC(),
	}
}
