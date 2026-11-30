package app

import (
	"testing"
	"time"

	"morde/server/internal/domain/task"
)

func TestProjectTaskExternalWaitOutcomeUsesCurrentPlanTextAndStatus(t *testing.T) {
	revision := int64(2)
	current := task.Task{ID: "q1234567", OwnerID: "u1234567", CurrentRevision: &revision, DesiredRevision: &revision,
		Status: task.StatusQueued, WaitingReason: task.WaitingReasonExternalConditions}
	plan := &task.Plan{TaskRevision: revision, RequirementManifest: &task.PlanVerificationRequirementManifest{
		Obligations: []task.PlanVerificationObligation{{ID: "rq_1234567890abcdef", Statement: "Confirm the updated preview loads."}},
	}}
	recheckAt := time.Now().UTC().Add(30 * time.Minute)
	wait := &task.TaskWait{TaskWaitRegistration: task.TaskWaitRegistration{
		TaskID: current.ID, OwnerID: current.OwnerID, TaskRevision: revision, CallID: "internal_call_1", OperationKey: "internal_operation_1",
		BlockedRequirementIDs: []string{"rq_1234567890abcdef"}, ResourceIDs: []string{"workspace/private"},
		WakeEventTypes: []string{"workspace_changed"}, RecheckAt: &recheckAt, ExpiresAt: recheckAt.Add(time.Hour), ExpiryAction: task.WaitExpiryResume,
	}, WaitSequence: 1, State: task.WaitStateActive}

	got, err := ProjectTaskExternalWaitOutcome(current, plan, wait)
	if err != nil || got == nil || len(got.Requirements) != 1 || got.Requirements[0] != "Confirm the updated preview loads." ||
		got.TaskRevision != revision || got.State != task.WaitStateActive || got.WakeEventTypes[0] != "workspace_changed" {
		t.Fatalf("external wait projection = %#v, err=%v", got, err)
	}

	current.Status = task.StatusPaused
	current.WaitingReason = task.WaitingReasonExternalConditionsExpired
	wait.State = task.WaitStateExpired
	wait.ExpiryAction = task.WaitExpiryPause
	if got, err := ProjectTaskExternalWaitOutcome(current, plan, wait); err != nil || got == nil || got.State != task.WaitStateExpired {
		t.Fatalf("expired external wait projection = %#v, err=%v", got, err)
	}
}

func TestProjectTaskExternalWaitOutcomeRejectsStaleOrUnmappedFacts(t *testing.T) {
	revision := int64(2)
	current := task.Task{ID: "q1234567", OwnerID: "u1234567", CurrentRevision: &revision, DesiredRevision: &revision,
		Status: task.StatusQueued, WaitingReason: task.WaitingReasonExternalConditions}
	plan := &task.Plan{TaskRevision: revision, RequirementManifest: &task.PlanVerificationRequirementManifest{
		Obligations: []task.PlanVerificationObligation{{ID: "rq_current", Statement: "Current requirement."}},
	}}
	expiresAt := time.Now().UTC().Add(time.Hour)
	base := task.TaskWait{TaskWaitRegistration: task.TaskWaitRegistration{
		TaskID: current.ID, OwnerID: current.OwnerID, TaskRevision: revision, BlockedRequirementIDs: []string{"rq_current"},
		WakeEventTypes: []string{"device_online"}, ExpiresAt: expiresAt, ExpiryAction: task.WaitExpiryResume,
	}, WaitSequence: 1, State: task.WaitStateActive}
	for name, mutate := range map[string]func(*task.Task, *task.Plan, *task.TaskWait){
		"stale revision":              func(current *task.Task, _ *task.Plan, wait *task.TaskWait) { wait.TaskRevision++ },
		"unconfirmed plan generation": func(current *task.Task, plan *task.Plan, _ *task.TaskWait) { plan.TaskRevision++ },
		"unmapped requirement": func(_ *task.Task, _ *task.Plan, wait *task.TaskWait) {
			wait.BlockedRequirementIDs = []string{"rq_unknown"}
		},
		"unknown wake event": func(_ *task.Task, _ *task.Plan, wait *task.TaskWait) { wait.WakeEventTypes = []string{"unknown_event"} },
		"status mismatch":    func(current *task.Task, _ *task.Plan, _ *task.TaskWait) { current.Status = task.StatusRunning },
	} {
		t.Run(name, func(t *testing.T) {
			currentValue := current
			planValue := *plan
			planValue.RequirementManifest = &task.PlanVerificationRequirementManifest{Obligations: append([]task.PlanVerificationObligation(nil), plan.RequirementManifest.Obligations...)}
			waitValue := base
			waitValue.TaskWaitRegistration = base.TaskWaitRegistration
			waitValue.BlockedRequirementIDs = append([]string(nil), base.BlockedRequirementIDs...)
			waitValue.WakeEventTypes = append([]string(nil), base.WakeEventTypes...)
			mutate(&currentValue, &planValue, &waitValue)
			if _, err := ProjectTaskExternalWaitOutcome(currentValue, &planValue, &waitValue); err == nil {
				t.Fatal("invalid external wait facts were projected")
			}
		})
	}
}
