package app

import (
	"context"
	"errors"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

type taskBudgetDecisionStoreStub struct {
	reservationResult TaskBudgetDecisionReservationResult
	reservationRead   TaskBudgetDecisionReservationSnapshot
	triggerResult     TaskBudgetDecisionTriggerResult
	pendingResults    []TaskBudgetDecisionTriggerResult
	err               error
	initCalls         int
	readCalls         int
	triggerCalls      int
	pendingCalls      int
	initCommand       TaskBudgetDecisionReservationCommand
	triggerCommand    TaskBudgetDecisionTriggerCommand
	pendingRequest    TaskBudgetDecisionPendingRequest
}

func (s *taskBudgetDecisionStoreStub) InitializeTaskBudgetDecisionReservation(_ context.Context,
	command TaskBudgetDecisionReservationCommand) (TaskBudgetDecisionReservationResult, error) {
	s.initCalls++
	s.initCommand = command
	return s.reservationResult, s.err
}

func (s *taskBudgetDecisionStoreStub) ReadTaskBudgetDecisionReservation(_ context.Context,
	_ TaskBudgetDecisionReservationReadRequest) (TaskBudgetDecisionReservationSnapshot, error) {
	s.readCalls++
	return s.reservationRead, s.err
}

func (s *taskBudgetDecisionStoreStub) CreateTaskBudgetDecisionTrigger(_ context.Context,
	command TaskBudgetDecisionTriggerCommand) (TaskBudgetDecisionTriggerResult, error) {
	s.triggerCalls++
	s.triggerCommand = command
	return s.triggerResult, s.err
}

func (s *taskBudgetDecisionStoreStub) PendingTaskBudgetDecisionTriggers(_ context.Context,
	request TaskBudgetDecisionPendingRequest) ([]TaskBudgetDecisionTriggerResult, error) {
	s.pendingCalls++
	s.pendingRequest = request
	return s.pendingResults, s.err
}

func TestTaskBudgetDecisionReservationValidatesAndBindsV1Task(t *testing.T) {
	command := validTaskBudgetDecisionReservationCommand()
	store := &taskBudgetDecisionStoreStub{}
	service, err := NewTaskBudgetDecisionService(store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.InitializeReservation(context.Background(), command); domain.CodeOf(err) != domain.CodeInternal || store.initCalls != 1 {
		t.Fatalf("missing Store result was not rejected: err=%v calls=%d", err, store.initCalls)
	}

	normalized, err := normalizeTaskBudgetDecisionReservationCommand(command)
	if err != nil {
		t.Fatal(err)
	}
	store.reservationResult = TaskBudgetDecisionReservationResult{
		Snapshot:       validTaskBudgetDecisionSnapshot(command.Fence, command.TaskRevision, command.ExpectedBudgetVersion, command.Resources),
		IdempotencyKey: command.IdempotencyKey,
		RequestDigest:  normalized.RequestDigest,
	}
	result, err := service.InitializeReservation(context.Background(), command)
	if err != nil {
		t.Fatal(err)
	}
	if store.initCalls != 2 || result.Snapshot.Binding.ContractVersion != TaskBudgetDecisionTaskContractVersion ||
		result.Snapshot.Binding.PolicyVersion != TaskBudgetDecisionPolicyVersion ||
		store.initCommand.Resources != command.Resources || len(store.initCommand.RequestDigest) != 32 {
		t.Fatalf("reservation contract was not forwarded and bound: result=%+v command=%+v calls=%d", result, store.initCommand, store.initCalls)
	}
}

func TestTaskBudgetDecisionReservationAllowsZeroDimensionsButRequiresOneResource(t *testing.T) {
	for _, resources := range []TaskBudgetDecisionResources{
		{ModelTokens: 100},
		{ActiveSeconds: 20, ToolCalls: 0, ModelTokens: 0},
		{ActiveSeconds: 0, ToolCalls: 2, ModelTokens: 0},
	} {
		command := validTaskBudgetDecisionReservationCommand()
		command.Resources = resources
		if _, err := normalizeTaskBudgetDecisionReservationCommand(command); err != nil {
			t.Errorf("valid resource vector %+v rejected: %v", resources, err)
		}
	}
	command := validTaskBudgetDecisionReservationCommand()
	command.Resources = TaskBudgetDecisionResources{}
	if _, err := normalizeTaskBudgetDecisionReservationCommand(command); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("empty resource vector error = %v", err)
	}
}

func TestTaskBudgetDecisionReadsBoundReservationSnapshot(t *testing.T) {
	request := TaskBudgetDecisionReservationReadRequest{Fence: validTaskBudgetDecisionFence(), TaskRevision: 2, ExpectedBudgetVersion: 3}
	resources := TaskBudgetDecisionResources{ModelTokens: 2_000}
	store := &taskBudgetDecisionStoreStub{reservationRead: validTaskBudgetDecisionSnapshot(request.Fence, request.TaskRevision,
		request.ExpectedBudgetVersion, resources)}
	service, err := NewTaskBudgetDecisionService(store)
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.ReadReservation(context.Background(), request)
	if err != nil || store.readCalls != 1 || result.Resources != resources {
		t.Fatalf("read reservation = %+v err=%v calls=%d", result, err, store.readCalls)
	}
	store.reservationRead.Binding.BudgetVersion++
	if _, err := service.ReadReservation(context.Background(), request); domain.CodeOf(err) != domain.CodeInternal {
		t.Fatalf("stale reservation version error = %v", err)
	}
}

func TestTaskBudgetDecisionRejectsChildAndInvalidIdentityBeforeStore(t *testing.T) {
	store := &taskBudgetDecisionStoreStub{}
	service, err := NewTaskBudgetDecisionService(store)
	if err != nil {
		t.Fatal(err)
	}
	childFence := validTaskBudgetDecisionFence()
	childFence.AgentSessionID = "child-session"
	if _, err := service.InitializeReservation(context.Background(), TaskBudgetDecisionReservationCommand{
		Fence: childFence, TaskRevision: 1, ExpectedBudgetVersion: 1,
		Resources: TaskBudgetDecisionResources{ModelTokens: 100}, IdempotencyKey: "reserve-key-001",
	}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("child reservation error = %v", err)
	}
	if _, err := service.CreateTrigger(context.Background(), validTaskBudgetDecisionTriggerCommandWithFence(childFence)); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("child trigger error = %v", err)
	}
	if _, err := service.ReadReservation(context.Background(), TaskBudgetDecisionReservationReadRequest{
		Fence: childFence, TaskRevision: 1, ExpectedBudgetVersion: 1,
	}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("child read error = %v", err)
	}
	if _, err := service.PendingTriggers(context.Background(), TaskBudgetDecisionPendingRequest{
		Fence: childFence, TaskRevision: 1, ExpectedBudgetVersion: 1,
	}); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("child pending read error = %v", err)
	}
	if store.initCalls+store.readCalls+store.triggerCalls+store.pendingCalls != 0 {
		t.Fatalf("Store called for invalid child fence: %+v", store)
	}
}

func TestTaskBudgetDecisionRejectsInvalidTriggerReasonAndCheckpoint(t *testing.T) {
	for _, mutate := range []func(*TaskBudgetDecisionTriggerCommand){
		func(c *TaskBudgetDecisionTriggerCommand) { c.Cause = "model says continue" },
		func(c *TaskBudgetDecisionTriggerCommand) { c.CheckpointThroughSequence = -1 },
		func(c *TaskBudgetDecisionTriggerCommand) { c.CheckpointDigest = []byte{1} },
		func(c *TaskBudgetDecisionTriggerCommand) {
			c.Cause = TaskBudgetDecisionCauseModelTokens
			c.AdmissionDimension = TaskBudgetDecisionAdmissionToolCalls
		},
		func(c *TaskBudgetDecisionTriggerCommand) { c.AdmissionDimension = "" },
	} {
		command := validTaskBudgetDecisionTriggerCommand()
		mutate(&command)
		if _, err := normalizeTaskBudgetDecisionTriggerCommand(command); domain.CodeOf(err) != domain.CodeInvalidArgument {
			t.Errorf("invalid trigger accepted: %+v err=%v", command, err)
		}
	}
}

func TestTaskBudgetDecisionTriggerBindsDurableRootCheckpointAndReplaysIdempotently(t *testing.T) {
	command := validTaskBudgetDecisionTriggerCommand()
	normalized, err := normalizeTaskBudgetDecisionTriggerCommand(command)
	if err != nil {
		t.Fatal(err)
	}
	store := &taskBudgetDecisionStoreStub{triggerResult: validTaskBudgetDecisionTriggerResultFor(command, normalized.RequestDigest)}
	service, err := NewTaskBudgetDecisionService(store)
	if err != nil {
		t.Fatal(err)
	}
	first, err := service.CreateTrigger(context.Background(), command)
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.CreateTrigger(context.Background(), command)
	if err != nil {
		t.Fatal(err)
	}
	if store.triggerCalls != 2 || first.TriggerID != second.TriggerID || first.Sequence != second.Sequence ||
		first.Binding.BudgetVersion != command.ExpectedBudgetVersion ||
		first.CheckpointThroughSequence != command.CheckpointThroughSequence ||
		!bytesEqualTest(first.CheckpointDigest, command.CheckpointDigest) ||
		len(store.triggerCommand.RequestDigest) != 32 {
		t.Fatalf("trigger replay or checkpoint binding failed: first=%+v second=%+v", first, second)
	}
}

func TestTaskBudgetDecisionIdempotencyMismatchConflicts(t *testing.T) {
	command := validTaskBudgetDecisionTriggerCommand()
	normalized, err := normalizeTaskBudgetDecisionTriggerCommand(command)
	if err != nil {
		t.Fatal(err)
	}
	result := validTaskBudgetDecisionTriggerResultFor(command, normalized.RequestDigest)
	result.RequestDigest = make([]byte, 32)
	store := &taskBudgetDecisionStoreStub{triggerResult: result}
	service, err := NewTaskBudgetDecisionService(store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateTrigger(context.Background(), command); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("digest mismatch error = %v", err)
	}

	reservation := validTaskBudgetDecisionReservationCommand()
	reservationNormalized, err := normalizeTaskBudgetDecisionReservationCommand(reservation)
	if err != nil {
		t.Fatal(err)
	}
	store.reservationResult = TaskBudgetDecisionReservationResult{
		Snapshot:       validTaskBudgetDecisionSnapshot(reservation.Fence, reservation.TaskRevision, reservation.ExpectedBudgetVersion, reservation.Resources),
		IdempotencyKey: reservation.IdempotencyKey,
		RequestDigest:  make([]byte, len(reservationNormalized.RequestDigest)),
	}
	if _, err := service.InitializeReservation(context.Background(), reservation); domain.CodeOf(err) != domain.CodeIdempotencyConflict {
		t.Fatalf("reservation digest mismatch error = %v", err)
	}
}

func TestTaskBudgetDecisionRejectsV0WrongVersionAndOverspentStoreResults(t *testing.T) {
	command := validTaskBudgetDecisionReservationCommand()
	normalized, err := normalizeTaskBudgetDecisionReservationCommand(command)
	if err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*TaskBudgetDecisionReservationSnapshot){
		func(snapshot *TaskBudgetDecisionReservationSnapshot) { snapshot.Binding.ContractVersion = 0 },
		func(snapshot *TaskBudgetDecisionReservationSnapshot) { snapshot.Binding.BudgetVersion++ },
		func(snapshot *TaskBudgetDecisionReservationSnapshot) { snapshot.Remaining.ModelTokens++ },
		func(snapshot *TaskBudgetDecisionReservationSnapshot) { snapshot.TaskAllocation.ModelTokens = 50 },
	} {
		snapshot := validTaskBudgetDecisionSnapshot(command.Fence, command.TaskRevision, command.ExpectedBudgetVersion, command.Resources)
		mutate(&snapshot)
		store := &taskBudgetDecisionStoreStub{reservationResult: TaskBudgetDecisionReservationResult{
			Snapshot: snapshot, IdempotencyKey: command.IdempotencyKey, RequestDigest: normalized.RequestDigest,
		}}
		service, err := NewTaskBudgetDecisionService(store)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := service.InitializeReservation(context.Background(), command); domain.CodeOf(err) != domain.CodeInternal {
			t.Errorf("invalid Store reservation accepted: snapshot=%+v err=%v", snapshot, err)
		}
	}
}

func TestTaskBudgetDecisionPendingTriggersValidateFenceOrderingAndState(t *testing.T) {
	request := TaskBudgetDecisionPendingRequest{Fence: validTaskBudgetDecisionFence(), TaskRevision: 2, ExpectedBudgetVersion: 3}
	command := validTaskBudgetDecisionTriggerCommand()
	command.TaskRevision = request.TaskRevision
	command.ExpectedBudgetVersion = request.ExpectedBudgetVersion
	command.TriggerID = "trigger-0002"
	command.CheckpointThroughSequence = 4
	command.CheckpointDigest = bytesOf(32, 2)
	first := validTaskBudgetDecisionTriggerResultFor(command, make([]byte, 32))
	first.Sequence = 4
	secondCommand := command
	secondCommand.TriggerID = "trigger-0003"
	secondCommand.IdempotencyKey = "decision-key-002"
	secondCommand.CheckpointThroughSequence = 5
	secondCommand.CheckpointDigest = bytesOf(32, 3)
	second := validTaskBudgetDecisionTriggerResultFor(secondCommand, bytesOf(32, 4))
	second.Sequence = 5
	store := &taskBudgetDecisionStoreStub{pendingResults: []TaskBudgetDecisionTriggerResult{first, second}}
	service, err := NewTaskBudgetDecisionService(store)
	if err != nil {
		t.Fatal(err)
	}
	results, err := service.PendingTriggers(context.Background(), request)
	if err != nil || len(results) != 2 || store.pendingCalls != 1 || store.pendingRequest != request {
		t.Fatalf("pending trigger read results=%+v err=%v calls=%d", results, err, store.pendingCalls)
	}

	duplicateKeySecond := second
	duplicateKeySecond.IdempotencyKey = first.IdempotencyKey
	consumed := first
	consumed.State = TaskBudgetDecisionTriggerConsumed
	wrongFence := first
	wrongFence.Binding.Fence.AgentGeneration++
	for _, invalid := range [][]TaskBudgetDecisionTriggerResult{
		{second, first},
		{first, first},
		{first, duplicateKeySecond},
		{consumed},
		{wrongFence},
	} {
		store.pendingResults = invalid
		if _, err := service.PendingTriggers(context.Background(), request); domain.CodeOf(err) != domain.CodeInternal {
			t.Errorf("invalid pending result accepted: %+v err=%v", invalid, err)
		}
	}
}

func TestTaskBudgetDecisionPropagatesStoreFailuresAndRequiresDependencies(t *testing.T) {
	if _, err := NewTaskBudgetDecisionService(nil); domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("nil Store error = %v", err)
	}
	storeFailure := errors.New("store unavailable")
	store := &taskBudgetDecisionStoreStub{err: storeFailure}
	service, err := NewTaskBudgetDecisionService(store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateTrigger(context.Background(), validTaskBudgetDecisionTriggerCommand()); !errors.Is(err, storeFailure) {
		t.Fatalf("Store error not preserved: %v", err)
	}
	if _, err := service.CreateTrigger(nil, validTaskBudgetDecisionTriggerCommand()); domain.CodeOf(err) != domain.CodeInvalidArgument { //nolint:staticcheck // Verify that the boundary rejects a nil context.
		t.Fatalf("nil context error = %v", err)
	}
}

func validTaskBudgetDecisionFence() AgentCheckpointFence {
	return AgentCheckpointFence{
		TaskID: "q1234567", OwnerID: "u1234567", InitiatorID: "u1234567",
		AgentInstanceID: "agent-instance", AgentGeneration: 1, AgentSessionID: "root-session",
		AgentRootSessionID: "root-session", AuthorizationVersion: 1,
		LeaseOwner: "worker-1", LeaseVersion: 1, EngineVersion: "dsh-v1", ProfileVersion: "profile-v1",
	}
}

func validTaskBudgetDecisionReservationCommand() TaskBudgetDecisionReservationCommand {
	return TaskBudgetDecisionReservationCommand{
		Fence: validTaskBudgetDecisionFence(), TaskRevision: 2, ExpectedBudgetVersion: 3,
		Resources:      TaskBudgetDecisionResources{ActiveSeconds: 30, ToolCalls: 2, ModelTokens: 2_000},
		IdempotencyKey: "reserve-key-001",
	}
}

func validTaskBudgetDecisionTriggerCommand() TaskBudgetDecisionTriggerCommand {
	return TaskBudgetDecisionTriggerCommand{
		Fence: validTaskBudgetDecisionFence(), TaskRevision: 2, ExpectedBudgetVersion: 3,
		CheckpointThroughSequence: 7, CheckpointDigest: bytesOf(32, 7),
		Cause: TaskBudgetDecisionCauseNextRequestAdmission, AdmissionDimension: TaskBudgetDecisionAdmissionModelTokens,
		TriggerID: "trigger-0001", IdempotencyKey: "decision-key-001",
	}
}

func validTaskBudgetDecisionTriggerCommandWithFence(fence AgentCheckpointFence) TaskBudgetDecisionTriggerCommand {
	command := validTaskBudgetDecisionTriggerCommand()
	command.Fence = fence
	return command
}

func validTaskBudgetDecisionSnapshot(fence AgentCheckpointFence, revision, version int64,
	resources TaskBudgetDecisionResources) TaskBudgetDecisionReservationSnapshot {
	return TaskBudgetDecisionReservationSnapshot{
		Binding: TaskBudgetDecisionBinding{Fence: fence, TaskRevision: revision,
			ContractVersion: TaskBudgetDecisionTaskContractVersion, PolicyVersion: TaskBudgetDecisionPolicyVersion,
			BudgetVersion: version},
		TaskAllocation: task.Budget{ActiveSeconds: 1_800, ToolCalls: 100, ModelTokens: 50_000},
		Resources:      resources, Remaining: resources,
	}
}

func validTaskBudgetDecisionTriggerResultFor(command TaskBudgetDecisionTriggerCommand, digest []byte) TaskBudgetDecisionTriggerResult {
	return TaskBudgetDecisionTriggerResult{
		Binding: TaskBudgetDecisionBinding{Fence: command.Fence, TaskRevision: command.TaskRevision,
			ContractVersion: TaskBudgetDecisionTaskContractVersion, PolicyVersion: TaskBudgetDecisionPolicyVersion,
			BudgetVersion: command.ExpectedBudgetVersion},
		TaskAllocation: task.Budget{ActiveSeconds: 1_800, ToolCalls: 100, ModelTokens: 50_000},
		TriggerID:      command.TriggerID, Sequence: 1,
		CheckpointThroughSequence: command.CheckpointThroughSequence, CheckpointDigest: append([]byte(nil), command.CheckpointDigest...),
		Cause: command.Cause, AdmissionDimension: command.AdmissionDimension, State: TaskBudgetDecisionTriggerPending,
		Resources:      TaskBudgetDecisionResources{ActiveSeconds: 30, ToolCalls: 2, ModelTokens: 2_000},
		Remaining:      TaskBudgetDecisionResources{ActiveSeconds: 30, ToolCalls: 2, ModelTokens: 2_000},
		IdempotencyKey: command.IdempotencyKey, RequestDigest: append([]byte(nil), digest...),
	}
}

func bytesOf(length int, value byte) []byte {
	result := make([]byte, length)
	for i := range result {
		result[i] = value
	}
	return result
}

func bytesEqualTest(left, right []byte) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}
