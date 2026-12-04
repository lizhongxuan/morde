package app

import (
	"strings"
	"testing"
	"time"
)

func validTaskHarnessWaitSpec() TaskHarnessWaitSpec {
	return TaskHarnessWaitSpec{
		TaskID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567", TaskRevision: 0,
		Reason: "waiting for the external report job to finish", ExternalRef: "job-1",
		NextCheckAt: time.Now().Add(15 * time.Minute), OnExpiry: TaskHarnessWaitOnExpiryDeliverPartial,
		CheckpointRef: "through:0", LeaseOwner: "worker-1", LeaseVersion: 1,
	}
}

func TestTaskHarnessWaitSpecValidation(t *testing.T) {
	for name, mutate := range map[string]func(*TaskHarnessWaitSpec){
		"valid":                       nil,
		"empty task id":               func(s *TaskHarnessWaitSpec) { s.TaskID = "" },
		"malformed task id":           func(s *TaskHarnessWaitSpec) { s.TaskID = "task-1" },
		"empty owner id":              func(s *TaskHarnessWaitSpec) { s.OwnerID = "" },
		"empty initiator id":          func(s *TaskHarnessWaitSpec) { s.InitiatorID = "" },
		"negative revision":           func(s *TaskHarnessWaitSpec) { s.TaskRevision = -1 },
		"empty reason":                func(s *TaskHarnessWaitSpec) { s.Reason = "  " },
		"reason too long":             func(s *TaskHarnessWaitSpec) { s.Reason = strings.Repeat("r", 257) },
		"external ref too long":       func(s *TaskHarnessWaitSpec) { s.ExternalRef = strings.Repeat("e", 513) },
		"wake event kind too long":    func(s *TaskHarnessWaitSpec) { s.WakeEventKind = strings.Repeat("k", 129) },
		"missing next check":          func(s *TaskHarnessWaitSpec) { s.NextCheckAt = time.Time{} },
		"deadline at next check":      func(s *TaskHarnessWaitSpec) { deadline := s.NextCheckAt; s.DeadlineAt = &deadline },
		"deadline before next check":  func(s *TaskHarnessWaitSpec) { deadline := s.NextCheckAt.Add(-time.Minute); s.DeadlineAt = &deadline },
		"invalid on expiry":           func(s *TaskHarnessWaitSpec) { s.OnExpiry = "retry_forever" },
		"empty checkpoint ref":        func(s *TaskHarnessWaitSpec) { s.CheckpointRef = "" },
		"binding digest wrong length": func(s *TaskHarnessWaitSpec) { s.BindingDigest = make([]byte, 16) },
		"empty lease owner":           func(s *TaskHarnessWaitSpec) { s.LeaseOwner = "" },
		"lease owner too long":        func(s *TaskHarnessWaitSpec) { s.LeaseOwner = strings.Repeat("w", 129) },
		"lease version zero":          func(s *TaskHarnessWaitSpec) { s.LeaseVersion = 0 },
	} {
		spec := validTaskHarnessWaitSpec()
		if mutate != nil {
			mutate(&spec)
		}
		err := spec.Validate()
		if name == "valid" {
			if err != nil {
				t.Errorf("valid spec rejected: %v", err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: invalid spec accepted", name)
		}
	}
}

func TestTaskHarnessWaitSpecAcceptsBindingDigestAndDeadline(t *testing.T) {
	spec := validTaskHarnessWaitSpec()
	spec.BindingDigest = make([]byte, 32)
	deadline := spec.NextCheckAt.Add(time.Hour)
	spec.DeadlineAt = &deadline
	if err := spec.Validate(); err != nil {
		t.Fatalf("spec with binding digest and deadline rejected: %v", err)
	}
}

func TestTaskHarnessWaitEventValidation(t *testing.T) {
	valid := TaskHarnessWaitEvent{TaskID: "q1234567", TaskRevision: 0, WaitSeq: 1, EventID: "evt-1"}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid wait event rejected: %v", err)
	}
	for name, event := range map[string]TaskHarnessWaitEvent{
		"empty task id":     {TaskRevision: 0, WaitSeq: 1, EventID: "evt-1"},
		"negative revision": {TaskID: "q1234567", TaskRevision: -1, WaitSeq: 1, EventID: "evt-1"},
		"zero wait seq":     {TaskID: "q1234567", TaskRevision: 0, WaitSeq: 0, EventID: "evt-1"},
		"empty event id":    {TaskID: "q1234567", TaskRevision: 0, WaitSeq: 1, EventID: ""},
		"event id too long": {TaskID: "q1234567", TaskRevision: 0, WaitSeq: 1, EventID: strings.Repeat("e", 257)},
	} {
		if err := event.Validate(); err == nil {
			t.Errorf("%s: invalid wait event accepted", name)
		}
	}
}

func TestTaskHarnessWaitClaimRequestValidation(t *testing.T) {
	valid := TaskHarnessWaitClaimRequest{Worker: "worker-1", LeaseDuration: time.Minute}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid wait claim request rejected: %v", err)
	}
	for name, request := range map[string]TaskHarnessWaitClaimRequest{
		"empty worker":    {Worker: "", LeaseDuration: time.Minute},
		"worker too long": {Worker: strings.Repeat("w", 256), LeaseDuration: time.Minute},
		"zero lease":      {Worker: "worker-1", LeaseDuration: 0},
		"invalid event": {Worker: "worker-1", LeaseDuration: time.Minute,
			Event: &TaskHarnessWaitEvent{TaskID: "q1234567", TaskRevision: 0, WaitSeq: 0, EventID: "evt-1"}},
	} {
		if err := request.Validate(); err == nil {
			t.Errorf("%s: invalid wait claim request accepted", name)
		}
	}
}
