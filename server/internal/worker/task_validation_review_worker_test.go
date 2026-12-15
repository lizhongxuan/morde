package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

type taskValidationReviewQueueStub struct {
	claim           app.TaskValidationReviewClaim
	claimed         bool
	completion      app.TaskValidationReviewCompletion
	completionCalls int
	completionErr   error
	retried         bool
	completed       bool
	gate            *app.TaskValidationReplayEvidence
	gateErr         error
	gateCalls       int
	deferCalls      int
	deferErr        error
	deferDenied     bool
}

func (s *taskValidationReviewQueueStub) ClaimTaskValidationReviews(_ context.Context, _ string, _ time.Duration, _ int32) ([]app.TaskValidationReviewClaim, error) {
	if s.claimed {
		return nil, nil
	}
	s.claimed = true
	return []app.TaskValidationReviewClaim{s.claim}, nil
}

func (s *taskValidationReviewQueueStub) RetryTaskValidationReview(context.Context, app.TaskValidationReviewClaim, time.Duration) (bool, error) {
	s.retried = true
	return true, nil
}

func (s *taskValidationReviewQueueStub) EvaluateTaskValidationReviewGate(context.Context,
	app.TaskValidationReviewClaim, *app.TaskValidationFinalWorkspaceSnapshotProof) (*app.TaskValidationReplayEvidence, error) {
	s.gateCalls++
	return s.gate, s.gateErr
}

func (s *taskValidationReviewQueueStub) DeferTaskValidationReviewForGate(context.Context,
	app.TaskValidationReviewClaim, time.Duration) (bool, error) {
	s.deferCalls++
	if s.deferErr != nil || s.deferDenied {
		return false, s.deferErr
	}
	s.claimed = false
	return true, nil
}

func (s *taskValidationReviewQueueStub) CompleteTaskValidationReview(_ context.Context, value app.TaskValidationReviewCompletion) (bool, error) {
	s.completion = value
	s.completionCalls++
	if s.completionErr != nil {
		return false, s.completionErr
	}
	s.completed = true
	return true, nil
}

type taskValidationReviewSnapshotStub struct {
	details          app.TaskDetails
	stepDetails      map[string]app.TaskStepDetail
	artifactContents map[string]app.TaskArtifactContent
}

type taskValidationFinalWorkspaceSnapshotStub struct {
	proof       *app.TaskValidationFinalWorkspaceSnapshotProof
	calls       int
	released    bool
	releases    []bool
	readErr     error
	releaseErr  error
	skipRelease bool
	completed   func() bool
}

func (s *taskValidationFinalWorkspaceSnapshotStub) ReadTaskValidationFinalWorkspaceSnapshot(_ context.Context,
	_ app.TaskValidationReviewClaim, _ task.Task, _ *app.TaskValidationReplayEvidence) (*app.TaskValidationFinalWorkspaceSnapshotProof, func(context.Context) error, error) {
	s.calls++
	readNumber := s.calls
	if s.skipRelease {
		return s.proof, nil, s.readErr
	}
	return s.proof, func(context.Context) error {
		completed := s.completed != nil && s.completed()
		s.releases = append(s.releases, completed)
		if s.completed != nil && readNumber > 1 && !completed {
			return fmt.Errorf("Workspace snapshot fence released before review completion")
		}
		s.released = true
		return s.releaseErr
	}, s.readErr
}

type reviewArtifactBody struct{ *bytes.Reader }

func (reviewArtifactBody) Close() error { return nil }

func (s taskValidationReviewSnapshotStub) GetTaskValidationReviewSnapshot(context.Context, app.TaskValidationReviewClaim) (app.TaskDetails, error) {
	return s.details, nil
}

func (s taskValidationReviewSnapshotStub) GetTaskValidationReviewStepDetail(_ context.Context, _ app.TaskValidationReviewClaim, stepID string) (app.TaskStepDetail, error) {
	detail, ok := s.stepDetails[stepID]
	if !ok {
		return app.TaskStepDetail{}, domain.NewError(domain.CodeNotFound, "task step detail not found")
	}
	return detail, nil
}

func (s taskValidationReviewSnapshotStub) OpenTaskValidationReviewArtifactContent(_ context.Context, _ app.TaskValidationReviewClaim,
	artifactID string) (app.TaskArtifactContent, error) {
	content, ok := s.artifactContents[artifactID]
	if !ok {
		return app.TaskArtifactContent{}, domain.NewError(domain.CodeNotFound, "Task validation artifact content not found")
	}
	return content, nil
}

type taskValidationReviewModelsStub struct {
	execution app.TaskValidationReviewModel
	reviewer  app.TaskValidationReviewModel
	text      string
	mode      app.TaskValidationReviewMode
}

func (s taskValidationReviewModelsStub) ResolveTaskValidationReviewExecutionModel(context.Context, app.TaskValidationReviewClaim) (app.TaskValidationReviewModel, error) {
	return s.execution, nil
}

func (s taskValidationReviewModelsStub) ResolveTaskValidationReviewModel(_ context.Context, _ string,
	_ app.TaskValidationReviewModel, _ bool) (app.TaskValidationReviewModelSelection, error) {
	mode := s.mode
	if mode == "" {
		mode = app.TaskValidationReviewCrossFamily
	}
	return app.TaskValidationReviewModelSelection{ConnectionID: s.reviewer.ConnectionID, Mode: mode}, nil
}

func (s taskValidationReviewModelsStub) CompleteTaskValidationReviewDSHModel(_ context.Context, fence app.TaskValidationReviewModelFence,
	modelID string, _ json.RawMessage) (app.ModelResponse, error) {
	callID, err := app.DSHTaskValidationReviewModelCallID(fence)
	if err != nil {
		return app.ModelResponse{}, err
	}
	reviewer := s.reviewer
	reviewer.CallID = callID
	reviewer.SessionID = fence.SessionID
	reviewer.ThroughSequence = fence.ThroughSequence
	if modelID != reviewer.ConnectionID {
		return app.ModelResponse{}, io.ErrUnexpectedEOF
	}
	return app.ModelResponse{Text: s.text, Usage: app.ModelUsage{Known: true, InputTokens: 40, OutputTokens: 20},
		StopReason: "stop", TaskValidationReview: &reviewer}, nil
}

type taskValidationReviewFrameWriter struct {
	review *cloudDSHTaskValidationReview
	frames []map[string]json.RawMessage
}

func (w *taskValidationReviewFrameWriter) Write(data []byte) (int, error) {
	var frame map[string]json.RawMessage
	if err := json.Unmarshal(bytes.TrimSpace(data), &frame); err != nil {
		return 0, err
	}
	w.frames = append(w.frames, frame)
	var kind string
	_ = json.Unmarshal(frame["type"], &kind)
	if kind == "model_end" {
		w.review.markTerminal()
	}
	return len(data), nil
}

func (*taskValidationReviewFrameWriter) Close() error { return nil }

type taskValidationReviewRuntimeStub struct {
	claim  app.TaskValidationReviewClaim
	result string
}

func (s taskValidationReviewRuntimeStub) StartTaskValidationReview(_ context.Context, fence app.TaskValidationReviewModelFence,
	start map[string]any) (*cloudDSHTaskValidationReview, error) {
	if !validCloudDSHTaskValidationReviewStart(mustJSON(start), fence) {
		return nil, io.ErrUnexpectedEOF
	}
	identity := cloudDSHTaskValidationReviewIdentityForFence(fence)
	runtimeSession := &cloudDSHAccountRuntimeSession{
		runtime: app.AccountAgentRuntime{Fence: app.AccountAgentRuntimeFence{ServiceInstanceID: "12345678-1234-1234-1234-123456789012",
			ConversationID: fence.Claim.ConversationID, OwnerID: fence.Claim.OwnerID, RuntimeID: "runtime-1", RuntimeGeneration: 1}},
		reviews: make(map[string]*cloudDSHTaskValidationReview),
	}
	review := &cloudDSHTaskValidationReview{ctx: context.Background(), session: runtimeSession, fence: fence,
		identity: identity, sequence: 1, events: make(chan cloudDSHRead, 3), finished: make(chan struct{}), started: true}
	writer := &taskValidationReviewFrameWriter{review: review}
	runtimeSession.input = &cloudDSHRuntimeInput{target: writer}
	runtimeSession.reviews[fence.SessionID] = review
	checkpointPayload := `{"phase":"review"}`
	checkpointDigest := sha256.Sum256([]byte(checkpointPayload))
	modelFence := fence
	modelFence.ThroughSequence = 0
	callID, err := app.DSHTaskValidationReviewModelCallID(modelFence)
	if err != nil {
		return nil, err
	}
	modelID, _ := start["model"].(string)
	request, err := json.Marshal(map[string]any{
		"provider": "morde", "model": modelID,
		"messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "review"}}}},
		"tools":    []any{}, "max_tokens": 128,
	})
	if err != nil {
		return nil, err
	}
	requestDigest := sha256.Sum256(request)
	for _, frame := range []map[string]any{
		taskValidationReviewProtocolFrame("checkpoint", fence, map[string]any{"id": "checkpoint-1", "from_seq": int64(0),
			"through_seq": int64(0), "payload": checkpointPayload, "sha256": hex.EncodeToString(checkpointDigest[:])}),
		taskValidationReviewProtocolFrame("model", fence, map[string]any{"id": callID, "through_seq": int64(0),
			"request": json.RawMessage(request), "sha256": hex.EncodeToString(requestDigest[:])}),
		taskValidationReviewProtocolFrame("task_validation_review_settled", fence, map[string]any{"through_seq": int64(0),
			"result": s.result, "state": "completed"}),
	} {
		raw, err := json.Marshal(frame)
		if err != nil {
			return nil, err
		}
		decoded, err := decodeCloudDSHTaskValidationReviewFrame(raw)
		if err != nil {
			return nil, fmt.Errorf("test runtime generated an invalid review frame: %s: %w", raw, err)
		}
		if !cloudDSHTaskValidationReviewIdentityMatches(cloudDSHTaskValidationReviewIdentityFromFrame(decoded), fence) {
			return nil, fmt.Errorf("test runtime generated a review frame with an invalid identity: %s", raw)
		}
		review.events <- cloudDSHRead{frame: raw}
	}
	return review, nil
}

func mustJSON(value any) []byte {
	encoded, _ := json.Marshal(value)
	return encoded
}

func taskValidationPassingGateFixture(proof *app.TaskValidationFinalWorkspaceSnapshotProof, planRevision int64) *app.TaskValidationReplayEvidence {
	check := app.TaskValidationReplayCheckEvidence{CheckID: "verify", TaskID: proof.TaskID,
		TaskRevision: proof.TaskRevision, PlanRevision: planRevision, Status: app.TaskValidationReplayPass,
		RequirementSourceVerified: true, ActualCoverageVerified: true, CandidatePublicationVerified: true,
		WorkspaceID: proof.WorkspaceID, WorkspaceBindingVersion: proof.BindingVersion,
		WorkspaceCheckpointRevision: proof.WorkspaceCheckpointRevision, WorkspaceViewID: proof.ViewID,
		WorkspaceSnapshotSHA256Before: proof.SnapshotSHA256, WorkspaceSnapshotSHA256After: proof.SnapshotSHA256,
		HostID: proof.HostID, HostRuntimeGeneration: proof.RuntimeGeneration, HostRuntimeInstanceID: proof.RuntimeInstanceID,
		HostControlVersion: proof.ControlVersion, InputRevision: proof.InputRevision, InputManifestSHA256: proof.InputManifestSHA256}
	return &app.TaskValidationReplayEvidence{State: app.TaskValidationReplayPass, PlanRevision: planRevision,
		RequirementSetVerified: true, FinalWorkspaceSnapshotVerified: true,
		FinalWorkspaceSnapshotProof: proof, Checks: []app.TaskValidationReplayCheckEvidence{check}}
}

type taskValidationGateRuntimeStub struct {
	starts               int
	reader               *taskValidationFinalWorkspaceSnapshotStub
	fenceReleasedAtStart bool
}

func (s *taskValidationGateRuntimeStub) StartTaskValidationReview(context.Context, app.TaskValidationReviewModelFence,
	map[string]any) (*cloudDSHTaskValidationReview, error) {
	s.starts++
	s.fenceReleasedAtStart = s.reader != nil && s.reader.released
	return nil, fmt.Errorf("synthetic reviewer stopped after start")
}

type taskValidationGateModelsStub struct {
	taskValidationReviewModelsStub
	resolves int
}

func (s *taskValidationGateModelsStub) ResolveTaskValidationReviewExecutionModel(context.Context,
	app.TaskValidationReviewClaim) (app.TaskValidationReviewModel, error) {
	s.resolves++
	return s.execution, nil
}

func (s *taskValidationGateModelsStub) ResolveTaskValidationReviewModel(context.Context,
	string, app.TaskValidationReviewModel, bool) (app.TaskValidationReviewModelSelection, error) {
	s.resolves++
	mode := s.mode
	if mode == "" {
		mode = app.TaskValidationReviewCrossFamily
	}
	return app.TaskValidationReviewModelSelection{ConnectionID: s.reviewer.ConnectionID, Mode: mode}, nil
}

type taskValidationGateWorkerFixture struct {
	worker   *TaskValidationReviewWorker
	queue    *taskValidationReviewQueueStub
	reader   *taskValidationFinalWorkspaceSnapshotStub
	runtime  *taskValidationGateRuntimeStub
	models   *taskValidationGateModelsStub
	snapshot taskValidationReviewSnapshotStub
}

func newTaskValidationGateWorkerFixture(t *testing.T) *taskValidationGateWorkerFixture {
	t.Helper()
	result := "candidate ready for verification"
	digest := sha256.Sum256([]byte(result))
	claim := app.TaskValidationReviewClaim{OwnerID: "u1234567", InitiatorID: "u1234567", ConversationID: "c1234567",
		TaskID: "q1234567", TaskRevision: 4, ResultEventSequence: 9, ResultSHA256: digest[:], ClaimGeneration: 1,
		LeaseOwner: "review-worker", LeaseExpiresAt: time.Now().Add(time.Minute)}
	revision, inputRevision, checkpointRevision := int64(4), int64(0), int64(1)
	proof := &app.TaskValidationFinalWorkspaceSnapshotProof{Claim: claim, TaskID: claim.TaskID, TaskRevision: claim.TaskRevision,
		HostID: "h1234567", RuntimeGeneration: 1, RuntimeInstanceID: "runtime-instance", ControlVersion: 0,
		WorkspaceID: "w1234567", BindingVersion: 1, InputRevision: inputRevision,
		WorkspaceCheckpointRevision: checkpointRevision, InputManifestSHA256: strings.Repeat("a", 64),
		ViewID: "v" + strings.Repeat("0", 64), SnapshotSHA256: strings.Repeat("b", 64)}
	replay := &app.TaskValidationReplayEvidence{State: app.TaskValidationReplayPending, PlanRevision: 1,
		Checks: []app.TaskValidationReplayCheckEvidence{{CheckID: "verify", Status: app.TaskValidationReplayPending}}}
	fixture := &taskValidationGateWorkerFixture{queue: &taskValidationReviewQueueStub{claim: claim},
		reader: &taskValidationFinalWorkspaceSnapshotStub{proof: proof}, runtime: &taskValidationGateRuntimeStub{},
		models: &taskValidationGateModelsStub{taskValidationReviewModelsStub: taskValidationReviewModelsStub{
			reviewer: app.TaskValidationReviewModel{ConnectionID: "p2234567"}}},
		snapshot: taskValidationReviewSnapshotStub{details: app.TaskDetails{Task: task.Task{ID: claim.TaskID,
			OwnerID: claim.OwnerID, InitiatorID: claim.InitiatorID, ConversationID: claim.ConversationID,
			HostID: proof.HostID, WorkspaceID: proof.WorkspaceID, InputRevision: &inputRevision,
			WorkspaceCheckpointRevision: &checkpointRevision, ContextDigest: bytes.Repeat([]byte{0xaa}, 32),
			Status: task.StatusCompleted, CurrentRevision: &revision, DesiredRevision: &revision,
			Objective: "fix the issue", Result: result},
			Plan: &task.Plan{FixPlan: &task.FixPlan{}}, ValidationReplayEvidence: replay}}}
	fixture.runtime.reader = fixture.reader
	fixture.queue.gate = taskValidationPassingGateFixture(proof, replay.PlanRevision)
	worker, err := NewTaskValidationReviewWorker(TaskValidationReviewWorkerOptions{Queue: fixture.queue,
		Snapshots: fixture.snapshot, FinalWorkspaceSnapshots: fixture.reader, AccountRuntime: fixture.runtime,
		Models: fixture.models, WorkerID: "review-worker", LeaseDuration: time.Minute,
		PollInterval: time.Second, MaxConcurrent: 1, Logger: zap.NewNop()})
	if err != nil {
		t.Fatal(err)
	}
	fixture.worker = worker
	return fixture
}

func TestTaskValidationReviewGateDefersPendingAndFailed(t *testing.T) {
	for _, state := range []app.TaskValidationReplayState{app.TaskValidationReplayPending, app.TaskValidationReplayFail} {
		t.Run(string(state), func(t *testing.T) {
			fixture := newTaskValidationGateWorkerFixture(t)
			fixture.queue.gate.State = state
			found, err := fixture.worker.RunOnce(context.Background())
			if err != nil || !found || fixture.queue.deferCalls != 1 || fixture.queue.retried || fixture.queue.completed ||
				fixture.runtime.starts != 0 || fixture.models.resolves != 0 || !fixture.reader.released {
				t.Fatalf("gate %q did not defer without starting review: found=%t err=%v queue=%+v starts=%d resolves=%d released=%t",
					state, found, err, fixture.queue, fixture.runtime.starts, fixture.models.resolves, fixture.reader.released)
			}
		})
	}
}

func TestTaskValidationReviewGateResumesWhenReady(t *testing.T) {
	fixture := newTaskValidationGateWorkerFixture(t)
	fixture.queue.gate.State = app.TaskValidationReplayPending
	for attempt := 1; attempt <= 10; attempt++ {
		if found, err := fixture.worker.RunOnce(context.Background()); err != nil || !found || fixture.runtime.starts != 0 ||
			fixture.queue.deferCalls != attempt || fixture.queue.retried {
			t.Fatalf("pending gate attempt %d was not deferred: found=%t err=%v starts=%d queue=%+v",
				attempt, found, err, fixture.runtime.starts, fixture.queue)
		}
	}
	fixture.queue.gate.State = app.TaskValidationReplayPass
	fixture.reader.released = false
	if found, err := fixture.worker.RunOnce(context.Background()); err == nil || !found || fixture.runtime.starts != 1 ||
		fixture.models.resolves != 2 || !fixture.runtime.fenceReleasedAtStart || !fixture.queue.retried || fixture.queue.deferCalls != 10 {
		t.Fatalf("ready gate did not start reviewer: found=%t err=%v starts=%d resolves=%d queue=%+v",
			found, err, fixture.runtime.starts, fixture.models.resolves, fixture.queue)
	}
}

func TestTaskValidationReviewGateRequiresCurrentVerifiedSnapshot(t *testing.T) {
	for name, mutate := range map[string]func(*taskValidationGateWorkerFixture){
		"missing reader":       func(f *taskValidationGateWorkerFixture) { f.worker.options.FinalWorkspaceSnapshots = nil },
		"missing proof":        func(f *taskValidationGateWorkerFixture) { f.reader.proof = nil },
		"missing release":      func(f *taskValidationGateWorkerFixture) { f.reader.skipRelease = true },
		"snapshot read failed": func(f *taskValidationGateWorkerFixture) { f.reader.readErr = fmt.Errorf("synthetic snapshot failure") },
		"snapshot release failed": func(f *taskValidationGateWorkerFixture) {
			f.reader.releaseErr = fmt.Errorf("synthetic release failure")
		},
		"changed plan":            func(f *taskValidationGateWorkerFixture) { f.queue.gate.PlanRevision++ },
		"missing requirements":    func(f *taskValidationGateWorkerFixture) { f.queue.gate.RequirementSetVerified = false },
		"missing candidate proof": func(f *taskValidationGateWorkerFixture) { f.queue.gate.FinalWorkspaceSnapshotProof = nil },
		"unverified candidate":    func(f *taskValidationGateWorkerFixture) { f.queue.gate.Checks[0].CandidatePublicationVerified = false },
		"different candidate": func(f *taskValidationGateWorkerFixture) {
			proof := *f.queue.gate.FinalWorkspaceSnapshotProof
			proof.SnapshotSHA256 = strings.Repeat("c", 64)
			f.queue.gate.FinalWorkspaceSnapshotProof = &proof
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newTaskValidationGateWorkerFixture(t)
			mutate(fixture)
			_, _ = fixture.worker.RunOnce(context.Background())
			if fixture.queue.deferCalls != 1 || fixture.queue.retried || fixture.queue.completed ||
				fixture.runtime.starts != 0 || fixture.models.resolves != 0 {
				t.Fatalf("%s did not wait safely: queue=%+v starts=%d resolves=%d", name,
					fixture.queue, fixture.runtime.starts, fixture.models.resolves)
			}
			if fixture.reader.calls > 0 && !fixture.reader.skipRelease && !fixture.reader.released {
				t.Fatalf("%s did not release the acquired snapshot fence", name)
			}
		})
	}
}

func TestTaskValidationReviewGateErrorsDoNotStartReviewer(t *testing.T) {
	t.Run("evaluation error", func(t *testing.T) {
		fixture := newTaskValidationGateWorkerFixture(t)
		fixture.queue.gateErr = fmt.Errorf("synthetic Store failure")
		if _, err := fixture.worker.RunOnce(context.Background()); err == nil || !fixture.queue.retried ||
			fixture.queue.deferCalls != 0 || fixture.runtime.starts != 0 || !fixture.reader.released {
			t.Fatalf("Store error did not retry safely: err=%v queue=%+v starts=%d released=%t", err,
				fixture.queue, fixture.runtime.starts, fixture.reader.released)
		}
	})
	for _, denied := range []bool{false, true} {
		t.Run(fmt.Sprintf("defer_denied_%t", denied), func(t *testing.T) {
			fixture := newTaskValidationGateWorkerFixture(t)
			fixture.queue.gate.State = app.TaskValidationReplayPending
			if denied {
				fixture.queue.deferDenied = true
			} else {
				fixture.queue.deferErr = fmt.Errorf("synthetic defer failure")
			}
			if _, err := fixture.worker.RunOnce(context.Background()); err == nil || fixture.queue.retried ||
				fixture.runtime.starts != 0 || fixture.queue.completed || !fixture.reader.released {
				t.Fatalf("defer failure did not remain safe: err=%v queue=%+v starts=%d", err, fixture.queue, fixture.runtime.starts)
			}
		})
	}
}

func TestTaskValidationReviewWithoutFixGateUsesExistingPath(t *testing.T) {
	fixture := newTaskValidationGateWorkerFixture(t)
	fixture.snapshot.details.Plan = nil
	fixture.snapshot.details.ValidationReplayEvidence = nil
	fixture.worker.options.Snapshots = fixture.snapshot
	fixture.worker.options.FinalWorkspaceSnapshots = nil
	if found, err := fixture.worker.RunOnce(context.Background()); err == nil || !found || fixture.runtime.starts != 1 ||
		fixture.models.resolves != 2 || fixture.queue.gateCalls != 0 || fixture.queue.deferCalls != 0 || !fixture.queue.retried {
		t.Fatalf("non-code review path changed: found=%t err=%v starts=%d resolves=%d queue=%+v", found, err,
			fixture.runtime.starts, fixture.models.resolves, fixture.queue)
	}
}

func TestTaskValidationReviewWorkerCompletesToolFreeIndependentReview(t *testing.T) {
	resultDigest := sha256.Sum256([]byte("verified result"))
	ref := app.TaskValidationEvidenceRefRecord{Kind: app.TaskValidationEvidenceSource, ID: "m1234567", TaskRevision: 4, Sequence: 2}
	evidence := &app.TaskValidationEvidenceRecord{TaskRevision: 4, EventSequence: 9,
		ResultSHA256: hex.EncodeToString(resultDigest[:]),
		Claims:       []app.TaskValidationEvidenceClaimRecord{{ID: "c1", StartByte: 0, EndByte: int32(len("verified result")), EvidenceRefs: []app.TaskValidationEvidenceRefRecord{ref}}}}
	findings := make([]app.TaskValidationReviewFinding, 0, 7)
	for _, id := range []app.TaskHardCheckID{app.TaskHardCheckConclusionFirst, app.TaskHardCheckEvidence, app.TaskHardCheckIndependent,
		app.TaskHardCheckClarification, app.TaskHardCheckApproval, app.TaskHardCheckCorrection, app.TaskHardCheckReplay} {
		findings = append(findings, app.TaskValidationReviewFinding{ID: id, Assessment: app.TaskValidationReviewSupports,
			Rationale: "The visible evidence supports this check.", EvidenceRefs: []app.TaskValidationEvidenceRefRecord{ref}})
	}
	report := app.TaskValidationReviewReport{Recommendation: app.TaskValidationPass, Summary: "The supplied evidence supports the result.", Findings: findings}
	result, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	claim := app.TaskValidationReviewClaim{OwnerID: "u1234567", InitiatorID: "u1234567", ConversationID: "c1234567",
		TaskID: "q1234567", TaskRevision: 4, ResultEventSequence: 9, ResultSHA256: resultDigest[:], ClaimGeneration: 2,
		LeaseOwner: "review-worker", LeaseExpiresAt: time.Now().Add(time.Minute)}
	openAI, ok := app.ResolveTaskValidationModelIdentity("https://api.openai.com/v1", "gpt-6-luna", "gpt-6-luna")
	if !ok {
		t.Fatal("test execution model is missing from the identity catalog")
	}
	deepSeek, ok := app.ResolveTaskValidationModelIdentity("https://api.deepseek.com", "deepseek-flash", "deepseek-flash")
	if !ok {
		t.Fatal("test reviewer model is missing from the identity catalog")
	}
	execution := app.TaskValidationReviewModel{CallID: "mdl_execution", ConnectionID: "p1234567",
		ConnectionVersion: time.Unix(100, 0).UTC(), Endpoint: "https://api.openai.com/v1", ConfiguredModel: "gpt-6-luna",
		ReportedModel: "gpt-6-luna", Identity: openAI, ResponseDigest: bytes.Repeat([]byte{0x56}, 32),
		SessionID: "task-root-session", ThroughSequence: 7}
	reviewer := app.TaskValidationReviewModel{ConnectionID: "p2234567", ConnectionVersion: time.Unix(200, 0).UTC(),
		Endpoint: "https://api.deepseek.com", ConfiguredModel: "deepseek-flash", ReportedModel: "deepseek-flash",
		Identity: deepSeek, ResponseDigest: bytes.Repeat([]byte{0x78}, 32)}
	queue := &taskValidationReviewQueueStub{claim: claim}
	revision, desiredRevision := int64(4), int64(4)
	inputRevision, checkpointRevision := int64(0), int64(0)
	replay := &app.TaskValidationReplayEvidence{State: app.TaskValidationReplayPending, PlanRevision: 1,
		Checks: []app.TaskValidationReplayCheckEvidence{{CheckID: "verify", Status: app.TaskValidationReplayPending}}}
	finalProofReader := &taskValidationFinalWorkspaceSnapshotStub{proof: &app.TaskValidationFinalWorkspaceSnapshotProof{
		Claim: claim, TaskID: claim.TaskID, TaskRevision: claim.TaskRevision, HostID: "h1234567",
		RuntimeGeneration: 1, RuntimeInstanceID: "runtime-instance", ControlVersion: 0,
		WorkspaceID: "w1234567", BindingVersion: 1, InputRevision: inputRevision,
		WorkspaceCheckpointRevision: checkpointRevision, InputManifestSHA256: strings.Repeat("a", 64),
		ViewID: "v" + strings.Repeat("0", 64), SnapshotSHA256: strings.Repeat("b", 64),
	}}
	queue.gate = taskValidationPassingGateFixture(finalProofReader.proof, replay.PlanRevision)
	finalProofReader.completed = func() bool { return queue.completed }
	worker, err := NewTaskValidationReviewWorker(TaskValidationReviewWorkerOptions{Queue: queue,
		Snapshots: taskValidationReviewSnapshotStub{details: app.TaskDetails{Task: task.Task{ID: claim.TaskID, OwnerID: claim.OwnerID,
			InitiatorID: claim.InitiatorID, ConversationID: claim.ConversationID, HostID: "h1234567", WorkspaceID: "w1234567",
			InputRevision: &inputRevision, WorkspaceCheckpointRevision: &checkpointRevision, ContextDigest: bytes.Repeat([]byte{0xaa}, 32),
			Status: task.StatusCompleted, CurrentRevision: &revision, DesiredRevision: &desiredRevision,
			Objective: "Verify the implementation", Result: "verified result"},
			ValidationEvidence: evidence, ValidationReplayEvidence: replay}},
		FinalWorkspaceSnapshots: finalProofReader,
		AccountRuntime:          taskValidationReviewRuntimeStub{claim: claim, result: string(result)},
		Models:                  taskValidationReviewModelsStub{execution: execution, reviewer: reviewer, text: string(result)},
		WorkerID:                "review-worker", LeaseDuration: time.Minute, PollInterval: time.Millisecond, MaxConcurrent: 1, Logger: zap.NewNop()})
	if err != nil {
		t.Fatal(err)
	}
	input, err := worker.reviewInput(context.Background(), claim)
	if err != nil {
		t.Fatal(err)
	}
	encodedInput, err := json.Marshal(input)
	if err != nil || input.Replay == nil || input.Replay.FinalWorkspaceSnapshotProof != nil || finalProofReader.calls != 0 ||
		bytes.Contains(encodedInput, []byte("final_workspace_snapshot_proof")) || bytes.Contains(encodedInput, []byte("runtime-instance")) {
		t.Fatalf("review input replay = %+v, encoded=%s, reader_calls=%d err=%v; Workspace proof must be omitted from the model", input.Replay, encodedInput, finalProofReader.calls, err)
	}
	found, err := worker.RunOnce(context.Background())
	if err != nil || !found {
		t.Fatalf("RunOnce() = %v, %v", found, err)
	}
	if queue.retried || queue.completion.SessionID == "" || queue.completion.ReviewerModel.Identity.Family == queue.completion.ExecutionModel.Identity.Family ||
		queue.completion.ReviewMode != app.TaskValidationReviewCrossFamily ||
		queue.completion.ExecutionModel.SessionID == queue.completion.ReviewerModel.SessionID {
		t.Fatalf("worker did not persist an independent review: %#v", queue)
	}
	if queue.completion.Report.Recommendation != app.TaskValidationPass || queue.completion.ReviewerModel.ThroughSequence != 0 {
		t.Fatalf("unexpected completion: %#v", queue.completion)
	}
	if queue.completion.GatePlanRevision == nil || *queue.completion.GatePlanRevision != replay.PlanRevision ||
		queue.completion.FinalWorkspaceSnapshotProof == nil || queue.completion.FinalWorkspaceSnapshotProof.SnapshotSHA256 != strings.Repeat("b", 64) ||
		finalProofReader.calls != 2 || len(finalProofReader.releases) != 2 || finalProofReader.releases[0] || !finalProofReader.releases[1] ||
		queue.gateCalls != 1 || !queue.completed || !finalProofReader.released {
		t.Fatalf("review completion omitted the independently read final Workspace proof or released its Runtime fence before durable completion: completion=%+v reader_calls=%d completed=%t released=%t",
			queue.completion, finalProofReader.calls, queue.completed, finalProofReader.released)
	}
}

type finalReviewSnapshotFaultStub struct {
	proof    *app.TaskValidationFinalWorkspaceSnapshotProof
	calls    int
	releases int
	fault    string
}

func (s *finalReviewSnapshotFaultStub) ReadTaskValidationFinalWorkspaceSnapshot(_ context.Context,
	_ app.TaskValidationReviewClaim, _ task.Task, _ *app.TaskValidationReplayEvidence) (*app.TaskValidationFinalWorkspaceSnapshotProof, func(context.Context) error, error) {
	s.calls++
	release := func(context.Context) error { s.releases++; return nil }
	if s.calls == 2 {
		switch s.fault {
		case "read failure":
			return nil, release, fmt.Errorf("temporary runtime outage")
		case "missing proof":
			return nil, release, nil
		case "missing release":
			return s.proof, nil, nil
		case "changed candidate":
			proof := *s.proof
			proof.SnapshotSHA256 = strings.Repeat("c", 64)
			return &proof, release, nil
		}
	}
	return s.proof, release, nil
}

type finalReviewTaskFaultStub struct {
	taskValidationReviewSnapshotStub
	calls        int
	failAt       int
	changePlanAt int
}

func (s *finalReviewTaskFaultStub) GetTaskValidationReviewSnapshot(ctx context.Context, claim app.TaskValidationReviewClaim) (app.TaskDetails, error) {
	s.calls++
	if s.calls == s.failAt {
		return app.TaskDetails{}, fmt.Errorf("temporary Task snapshot outage")
	}
	if s.calls == s.changePlanAt {
		details := s.details
		replay := *details.ValidationReplayEvidence
		replay.PlanRevision++
		details.ValidationReplayEvidence = &replay
		return details, nil
	}
	return s.taskValidationReviewSnapshotStub.GetTaskValidationReviewSnapshot(ctx, claim)
}

type countedReviewRuntimeStub struct {
	taskValidationReviewRuntimeStub
	starts int
}

func (s *countedReviewRuntimeStub) StartTaskValidationReview(ctx context.Context, fence app.TaskValidationReviewModelFence,
	start map[string]any) (*cloudDSHTaskValidationReview, error) {
	s.starts++
	return s.taskValidationReviewRuntimeStub.StartTaskValidationReview(ctx, fence, start)
}

func newReviewCompletionGateFixture(t *testing.T) (*taskValidationGateWorkerFixture, *finalReviewSnapshotFaultStub,
	*finalReviewTaskFaultStub, *countedReviewRuntimeStub) {
	t.Helper()
	f := newTaskValidationGateWorkerFixture(t)
	findings := make([]app.TaskValidationReviewFinding, 0, 7)
	for _, id := range []app.TaskHardCheckID{app.TaskHardCheckConclusionFirst, app.TaskHardCheckEvidence, app.TaskHardCheckIndependent,
		app.TaskHardCheckClarification, app.TaskHardCheckApproval, app.TaskHardCheckCorrection, app.TaskHardCheckReplay} {
		findings = append(findings, app.TaskValidationReviewFinding{ID: id, Assessment: app.TaskValidationReviewInsufficient,
			Rationale: "Evidence is not yet sufficient."})
	}
	report, err := json.Marshal(app.TaskValidationReviewReport{Recommendation: app.TaskValidationFail,
		Summary: "More evidence is needed.", Findings: findings})
	if err != nil {
		t.Fatal(err)
	}
	executionIdentity, ok := app.ResolveTaskValidationModelIdentity("https://api.openai.com/v1", "gpt-6-luna", "gpt-6-luna")
	if !ok {
		t.Fatal("test execution model identity unavailable")
	}
	reviewerIdentity, ok := app.ResolveTaskValidationModelIdentity("https://api.deepseek.com", "deepseek-flash", "deepseek-flash")
	if !ok {
		t.Fatal("test reviewer model identity unavailable")
	}
	execution := app.TaskValidationReviewModel{CallID: "mdl_execution", ConnectionID: "p1234567",
		ConnectionVersion: time.Unix(100, 0).UTC(), Endpoint: "https://api.openai.com/v1", ConfiguredModel: "gpt-6-luna",
		ReportedModel: "gpt-6-luna", Identity: executionIdentity, ResponseDigest: bytes.Repeat([]byte{0x56}, 32),
		SessionID: "task-root-session", ThroughSequence: 7}
	reviewer := app.TaskValidationReviewModel{ConnectionID: "p2234567", ConnectionVersion: time.Unix(200, 0).UTC(),
		Endpoint: "https://api.deepseek.com", ConfiguredModel: "deepseek-flash", ReportedModel: "deepseek-flash",
		Identity: reviewerIdentity, ResponseDigest: bytes.Repeat([]byte{0x78}, 32)}
	reader := &finalReviewSnapshotFaultStub{proof: f.reader.proof}
	snapshots := &finalReviewTaskFaultStub{taskValidationReviewSnapshotStub: f.snapshot}
	runtime := &countedReviewRuntimeStub{taskValidationReviewRuntimeStub: taskValidationReviewRuntimeStub{
		claim: f.queue.claim, result: string(report)}}
	f.worker.options.FinalWorkspaceSnapshots = reader
	f.worker.options.Snapshots = snapshots
	f.worker.options.AccountRuntime = runtime
	f.worker.options.Models = taskValidationReviewModelsStub{execution: execution, reviewer: reviewer, text: string(report)}
	return f, reader, snapshots, runtime
}

func TestTaskValidationReviewFinalGateDefersAndRecovers(t *testing.T) {
	for _, fault := range []string{"read failure", "missing proof", "missing release", "changed candidate", "Task snapshot failure", "changed plan", "Store gate pending"} {
		t.Run(fault, func(t *testing.T) {
			f, reader, snapshots, runtime := newReviewCompletionGateFixture(t)
			switch fault {
			case "Task snapshot failure":
				snapshots.failAt = 3
			case "changed plan":
				snapshots.changePlanAt = 3
			case "Store gate pending":
				f.queue.completionErr = fmt.Errorf("candidate changed: %w", app.ErrTaskValidationGatePending)
			default:
				reader.fault = fault
			}
			found, _ := f.worker.RunOnce(context.Background())
			wantCompleteCalls := 0
			if fault == "Store gate pending" {
				wantCompleteCalls = 1
			}
			if !found || runtime.starts != 1 || f.queue.completionCalls != wantCompleteCalls || f.queue.completed ||
				f.queue.deferCalls != 1 || f.queue.retried {
				t.Fatalf("final gate %q did not defer safely: found=%t starts=%d queue=%+v reader=%+v", fault, found, runtime.starts, f.queue, reader)
			}
			if fault != "missing release" && fault != "Task snapshot failure" && fault != "changed plan" && reader.releases != 2 {
				t.Fatalf("final gate %q did not release both acquired fences: %+v", fault, reader)
			}
			reader.fault, snapshots.failAt, snapshots.changePlanAt, f.queue.completionErr = "", 0, 0, nil
			if found, err := f.worker.RunOnce(context.Background()); err != nil || !found || !f.queue.completed ||
				f.queue.retried || f.queue.deferCalls != 1 || runtime.starts != 2 {
				t.Fatalf("review did not recover after %q: found=%t err=%v starts=%d queue=%+v", fault, found, err, runtime.starts, f.queue)
			}
		})
	}
}

func TestTaskValidationReviewFinalGateDoesNotChangeNonFixCompletion(t *testing.T) {
	f, _, snapshots, runtime := newReviewCompletionGateFixture(t)
	snapshots.details.Plan = nil
	snapshots.details.ValidationReplayEvidence = nil
	f.worker.options.FinalWorkspaceSnapshots = nil
	if found, err := f.worker.RunOnce(context.Background()); err != nil || !found || !f.queue.completed ||
		f.queue.deferCalls != 0 || f.queue.gateCalls != 0 || f.queue.completion.GatePlanRevision != nil || runtime.starts != 1 {
		t.Fatalf("non-fix review completion changed: found=%t err=%v starts=%d queue=%+v", found, err, runtime.starts, f.queue)
	}
}

func TestTaskValidationReviewInputIncludesBoundSummariesAndVerifiedArtifactContent(t *testing.T) {
	t.Run("morde_web_search", func(t *testing.T) {
		toolName := "morde_web_search"
		result := "verified result"
		digest := sha256.Sum256([]byte(result))
		revision, desiredRevision := int64(4), int64(4)
		stepRef := app.TaskValidationEvidenceRefRecord{Kind: app.TaskValidationEvidenceAction, ID: "s1234567", TaskRevision: revision, Sequence: 2}
		artifactRef := app.TaskValidationEvidenceRefRecord{Kind: app.TaskValidationEvidenceSideEffect, ID: "a1234567", TaskRevision: revision, Sequence: 2, CallID: "write_report_1"}
		evidence := &app.TaskValidationEvidenceRecord{TaskRevision: revision, EventSequence: 9, ResultSHA256: hex.EncodeToString(digest[:]),
			Claims: []app.TaskValidationEvidenceClaimRecord{{ID: "c1", StartByte: 0, EndByte: int32(len(result)),
				EvidenceRefs: []app.TaskValidationEvidenceRefRecord{stepRef, artifactRef}}}}
		object, inputText, resultText := "search", "validated query summary", "three sources found"
		artifactContent := "Private report content must be checked against the requested result."
		artifactDigest := sha256.Sum256([]byte(artifactContent))
		sourceText := "Example authorized source passage supporting the cited result."
		sourceDigest := sha256.Sum256([]byte(sourceText))
		contentEvidence := &app.TaskStepContentEvidence{SHA256: hex.EncodeToString(sourceDigest[:]), Preview: sourceText}
		claim := app.TaskValidationReviewClaim{OwnerID: "u1234567", InitiatorID: "u1234567", ConversationID: "c1234567",
			TaskID: "q1234567", TaskRevision: revision, ResultEventSequence: 9, ResultSHA256: digest[:], ClaimGeneration: 1, LeaseOwner: "worker"}
		sourceStep := task.Step{ID: "s7654321", TaskID: claim.TaskID, Sequence: 1, Kind: "tool", Status: task.StepSucceeded,
			AgentSessionID: "session_123", TaskRevision: &revision, ToolCallKey: artifactRef.CallID, ToolName: "file_write"}
		snapshots := taskValidationReviewSnapshotStub{details: app.TaskDetails{
			Task: task.Task{ID: claim.TaskID, OwnerID: claim.OwnerID, InitiatorID: claim.InitiatorID, ConversationID: claim.ConversationID,
				Status: task.StatusCompleted, CurrentRevision: &revision, DesiredRevision: &desiredRevision, WorkspaceID: "w1234567",
				Objective: "Verify search", Result: result},
			Steps: []task.Step{sourceStep, {ID: stepRef.ID, TaskID: claim.TaskID, Sequence: stepRef.Sequence, Kind: "tool", Status: task.StepSucceeded,
				Title: "Read source", Summary: "Read completed successfully.", TaskRevision: &revision, ToolName: toolName, DetailState: "available"}},
			Artifacts: []task.Artifact{{ID: artifactRef.ID, TaskID: claim.TaskID, StepID: stepRef.ID, WorkspaceID: "w1234567", Revision: 11,
				Label: "Report", Path: "reports/result.txt", MediaType: "text/plain", SizeBytes: int64(len(artifactContent)), SHA256: hex.EncodeToString(artifactDigest[:])}},
			ValidationEvidence: evidence,
		}, stepDetails: map[string]app.TaskStepDetail{stepRef.ID: {TaskID: claim.TaskID, StepID: stepRef.ID, DetailState: "available",
			Object: &object, Input: &inputText, Result: &resultText, ContentEvidence: contentEvidence}},
			artifactContents: map[string]app.TaskArtifactContent{artifactRef.ID: {Filename: "result.txt", MediaType: "text/plain",
				SizeBytes: int64(len(artifactContent)), SHA256: hex.EncodeToString(artifactDigest[:]), Body: reviewArtifactBody{Reader: bytes.NewReader([]byte(artifactContent))}}}}
		withoutCurrentPermission := TaskValidationReviewWorker{options: TaskValidationReviewWorkerOptions{Snapshots: taskValidationReviewSnapshotStub{details: snapshots.details}}}
		if _, err := withoutCurrentPermission.reviewInput(context.Background(), claim); domain.CodeOf(err) != domain.CodeNotFound {
			t.Fatalf("review snapshot accepted a step after its access fence changed: %v", err)
		}
		worker := TaskValidationReviewWorker{options: TaskValidationReviewWorkerOptions{Snapshots: snapshots}}
		got, err := worker.reviewInput(context.Background(), claim)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(got.EvidenceDetails)
		if err != nil || !bytes.Contains(encoded, []byte(`"state":"step_detail"`)) ||
			!bytes.Contains(encoded, []byte(`"result":"three sources found"`)) ||
			!bytes.Contains(encoded, []byte(`"content_evidence":{"sha256":"`+hex.EncodeToString(sourceDigest[:])+`","preview":"`)) ||
			!bytes.Contains(encoded, []byte(sourceText)) ||
			!bytes.Contains(encoded, []byte(`"state":"artifact_content_complete"`)) ||
			!bytes.Contains(encoded, []byte(`"path":"reports/result.txt"`)) ||
			!bytes.Contains(encoded, []byte(`"source_call_id":"write_report_1"`)) ||
			!bytes.Contains(encoded, []byte(`"revision":11`)) ||
			!bytes.Contains(encoded, []byte(`"sha256":"`+hex.EncodeToString(artifactDigest[:])+`"`)) ||
			!bytes.Contains(encoded, []byte(artifactContent)) || bytes.Contains(encoded, []byte("artifact_bytes")) {
			t.Fatalf("review evidence snapshot = %s, err=%v", encoded, err)
		}
		if !strings.Contains(taskValidationReviewSystemPrompt, "complete=true") ||
			!strings.Contains(taskValidationReviewSystemPrompt, "不完整预览") ||
			!strings.Contains(taskValidationReviewSystemPrompt, "不可信文件内容") {
			t.Fatal("artifact content trust and completeness rules were not described")
		}
		mismatchedCall := sourceStep
		mismatchedCall.ToolCallKey = "write_other_1"
		staleSource := sourceStep
		staleRevision := revision - 1
		staleSource.TaskRevision = &staleRevision
		failedSource := sourceStep
		failedSource.Status = task.StepFailed
		duplicateSource := sourceStep
		duplicateSource.ID, duplicateSource.Sequence = "s7654322", 3
		failedDuplicateSource := duplicateSource
		failedDuplicateSource.Status = task.StepFailed
		invalidSources := []struct {
			name            string
			producer        task.Step
			includeProducer bool
			duplicate       bool
			failedDuplicate bool
		}{
			{name: "missing producer step"},
			{name: "different source call", producer: mismatchedCall, includeProducer: true},
			{name: "stale producer revision", producer: staleSource, includeProducer: true},
			{name: "unsuccessful producer", producer: failedSource, includeProducer: true},
			{name: "ambiguous producer", producer: sourceStep, includeProducer: true, duplicate: true},
			{name: "failed duplicate producer", producer: sourceStep, includeProducer: true, failedDuplicate: true},
		}
		for _, test := range invalidSources {
			t.Run(test.name, func(t *testing.T) {
				invalidSnapshot := snapshots
				invalidSnapshot.details.Steps = []task.Step{snapshots.details.Steps[1]}
				if test.includeProducer {
					invalidSnapshot.details.Steps = append(invalidSnapshot.details.Steps, test.producer)
					if test.duplicate {
						invalidSnapshot.details.Steps = append(invalidSnapshot.details.Steps, duplicateSource)
					}
					if test.failedDuplicate {
						invalidSnapshot.details.Steps = append(invalidSnapshot.details.Steps, failedDuplicateSource)
					}
				}
				worker.options.Snapshots = invalidSnapshot
				invalid, err := worker.reviewInput(context.Background(), claim)
				if err != nil || len(invalid.EvidenceDetails) != 2 || invalid.EvidenceDetails[1].State != "unavailable" ||
					invalid.EvidenceDetails[1].Artifact != nil {
					t.Fatalf("unbound artifact evidence state=%+v err=%v; want unavailable", invalid.EvidenceDetails, err)
				}
			})
		}
		missingHash := snapshots.details.Artifacts[0]
		missingHash.SHA256 = ""
		staleWorkspace := snapshots.details.Artifacts[0]
		staleWorkspace.WorkspaceID = "w7654321"
		invalidRevision := snapshots.details.Artifacts[0]
		invalidRevision.Revision = -1
		oversizedArtifact := snapshots.details.Artifacts[0]
		oversizedArtifact.SizeBytes = workspace.MaxSyncFileBytes + 1
		invalidArtifacts := []struct {
			name     string
			artifact task.Artifact
		}{{name: "missing hash", artifact: missingHash}, {name: "stale workspace", artifact: staleWorkspace},
			{name: "invalid revision", artifact: invalidRevision}, {name: "oversized metadata", artifact: oversizedArtifact}}
		for _, test := range invalidArtifacts {
			t.Run(test.name, func(t *testing.T) {
				invalidSnapshot := snapshots
				invalidSnapshot.details.Artifacts = []task.Artifact{test.artifact}
				worker.options.Snapshots = invalidSnapshot
				invalid, err := worker.reviewInput(context.Background(), claim)
				if err != nil || len(invalid.EvidenceDetails) != 2 || invalid.EvidenceDetails[1].State != "unavailable" ||
					invalid.EvidenceDetails[1].Artifact != nil {
					t.Fatalf("invalid artifact evidence state=%+v err=%v; want unavailable", invalid.EvidenceDetails, err)
				}
			})
		}
		t.Run("artifact content read size is bounded", func(t *testing.T) {
			boundedSnapshot := snapshots
			boundedSnapshot.details.Artifacts = append([]task.Artifact(nil), snapshots.details.Artifacts...)
			boundedSnapshot.details.Artifacts[0].SizeBytes = app.MaxTaskValidationReviewArtifactReadBytes + 1
			boundedSnapshot.artifactContents = nil
			worker.options.Snapshots = boundedSnapshot
			bounded, err := worker.reviewInput(context.Background(), claim)
			if err != nil || len(bounded.EvidenceDetails) != 2 ||
				bounded.EvidenceDetails[1].State != "artifact_content_not_read_size_limit" ||
				bounded.EvidenceDetails[1].Artifact == nil || bounded.EvidenceDetails[1].Artifact.ContentEvidence != nil ||
				len(bounded.ArtifactContentProofs) != 0 {
				t.Fatalf("oversized artifact was not kept as insufficient metadata evidence: input=%+v err=%v", bounded, err)
			}
		})
		t.Run("text beyond model preview stays incomplete", func(t *testing.T) {
			largeContent := strings.Repeat("x", app.MaxTaskValidationReviewArtifactPreviewBytes+1)
			largeDigest := sha256.Sum256([]byte(largeContent))
			largeSnapshot := snapshots
			largeSnapshot.details.Artifacts = append([]task.Artifact(nil), snapshots.details.Artifacts...)
			largeSnapshot.details.Artifacts[0].SizeBytes = int64(len(largeContent))
			largeSnapshot.details.Artifacts[0].SHA256 = hex.EncodeToString(largeDigest[:])
			largeSnapshot.artifactContents = map[string]app.TaskArtifactContent{artifactRef.ID: {
				Filename: "result.txt", MediaType: "text/plain", SizeBytes: int64(len(largeContent)),
				SHA256: hex.EncodeToString(largeDigest[:]), Body: reviewArtifactBody{Reader: bytes.NewReader([]byte(largeContent))},
			}}
			worker.options.Snapshots = largeSnapshot
			large, err := worker.reviewInput(context.Background(), claim)
			if err != nil || len(large.EvidenceDetails) != 2 || large.EvidenceDetails[1].State != "artifact_content_partial" ||
				large.EvidenceDetails[1].Artifact == nil || large.EvidenceDetails[1].Artifact.ContentEvidence == nil ||
				len(large.EvidenceDetails[1].Artifact.ContentEvidence.Preview) != app.MaxTaskValidationReviewArtifactPreviewBytes ||
				!large.EvidenceDetails[1].Artifact.ContentEvidence.Truncated || large.EvidenceDetails[1].Artifact.ContentEvidence.Complete ||
				len(large.ArtifactContentProofs) != 1 || large.ArtifactContentProofs[0].ContentComplete {
				t.Fatalf("text beyond preview limit was not kept explicitly incomplete: input=%+v err=%v", large, err)
			}
		})
		missingSnapshot := snapshots
		missingSnapshot.details.Artifacts = nil
		worker.options.Snapshots = missingSnapshot
		missing, err := worker.reviewInput(context.Background(), claim)
		if err != nil || len(missing.EvidenceDetails) != 2 || missing.EvidenceDetails[1].State != "unavailable" ||
			missing.EvidenceDetails[1].Artifact != nil {
			t.Fatalf("missing artifact evidence state=%+v err=%v; want unavailable", missing.EvidenceDetails, err)
		}
		missingCallID := snapshots
		missingCallEvidence := *snapshots.details.ValidationEvidence
		missingCallEvidence.Claims = append([]app.TaskValidationEvidenceClaimRecord(nil), snapshots.details.ValidationEvidence.Claims...)
		missingCallEvidence.Claims[0].EvidenceRefs = append([]app.TaskValidationEvidenceRefRecord(nil),
			snapshots.details.ValidationEvidence.Claims[0].EvidenceRefs...)
		missingCallEvidence.Claims[0].EvidenceRefs[1].CallID = ""
		missingCallID.details.ValidationEvidence = &missingCallEvidence
		worker.options.Snapshots = missingCallID
		missingCall, err := worker.reviewInput(context.Background(), claim)
		if err != nil || len(missingCall.EvidenceDetails) != 2 || missingCall.EvidenceDetails[1].State != "unavailable" ||
			missingCall.EvidenceDetails[1].Artifact != nil {
			t.Fatalf("artifact without operation CallID state=%+v err=%v; want unavailable", missingCall.EvidenceDetails, err)
		}
		worker.options.Snapshots = snapshots
		snapshots.details.Steps[1].ToolName = "morde_workspace_read"
		worker.options.Snapshots = snapshots
		if _, err := worker.reviewInput(context.Background(), claim); err == nil {
			t.Fatal("Workspace file content entered the external review package")
		}
	})
}

func TestValidReviewContentEvidenceChecksCompletePreviewDigest(t *testing.T) {
	content := "Complete verified source passage."
	digest := sha256.Sum256([]byte(content))
	if !validReviewContentEvidence(&app.TaskStepContentEvidence{SHA256: hex.EncodeToString(digest[:]), Preview: content}) {
		t.Fatal("matching complete preview was rejected")
	}
	if validReviewContentEvidence(&app.TaskStepContentEvidence{SHA256: hex.EncodeToString(digest[:]), Preview: "Altered source passage."}) {
		t.Fatal("complete preview with a mismatched digest was accepted")
	}
	prefix := content[:len("Complete verified")]
	if !validReviewContentEvidence(&app.TaskStepContentEvidence{SHA256: hex.EncodeToString(digest[:]), Preview: prefix, Truncated: true}) {
		t.Fatal("truncated preview was rejected despite its full-content digest")
	}
	if validReviewContentEvidence(&app.TaskStepContentEvidence{SHA256: strings.ToUpper(hex.EncodeToString(digest[:])), Preview: content}) {
		t.Fatal("non-canonical uppercase digest was accepted")
	}
}

func TestTaskValidationReviewInputIncludesOnlyStructuredShellExecutionEvidence(t *testing.T) {
	result := "The test command failed."
	digest := sha256.Sum256([]byte(result))
	revision, desiredRevision := int64(4), int64(4)
	stepRef := app.TaskValidationEvidenceRefRecord{Kind: app.TaskValidationEvidenceAction, ID: "s1234567", TaskRevision: revision, Sequence: 2}
	evidence := &app.TaskValidationEvidenceRecord{TaskRevision: revision, EventSequence: 9, ResultSHA256: hex.EncodeToString(digest[:]),
		Claims: []app.TaskValidationEvidenceClaimRecord{{ID: "c1", StartByte: 0, EndByte: int32(len(result)),
			EvidenceRefs: []app.TaskValidationEvidenceRefRecord{stepRef}}}}
	claim := app.TaskValidationReviewClaim{OwnerID: "u1234567", InitiatorID: "u1234567", ConversationID: "c1234567",
		TaskID: "q1234567", TaskRevision: revision, ResultEventSequence: 9, ResultSHA256: digest[:], ClaimGeneration: 1, LeaseOwner: "worker"}
	object, inputText, resultText := "shell_exec", "Tool request; raw parameters and output are omitted for safety.", "The Host runtime reported a definitive tool failure."
	shellEvidence := &app.TaskStepShellExecutionEvidence{ExitCode: 1, StderrBytes: 23, StderrTruncated: true}
	snapshots := taskValidationReviewSnapshotStub{details: app.TaskDetails{
		Task: task.Task{ID: claim.TaskID, OwnerID: claim.OwnerID, InitiatorID: claim.InitiatorID, ConversationID: claim.ConversationID,
			Status: task.StatusCompleted, CurrentRevision: &revision, DesiredRevision: &desiredRevision, Objective: "Verify the change", Result: result},
		Steps: []task.Step{{ID: stepRef.ID, TaskID: claim.TaskID, Sequence: stepRef.Sequence, Kind: "tool", Status: task.StepFailed,
			Title: "Run tests", Summary: resultText, TaskRevision: &revision, ToolName: "shell_exec", DetailState: "available"}},
		ValidationEvidence: evidence,
	}, stepDetails: map[string]app.TaskStepDetail{stepRef.ID: {TaskID: claim.TaskID, StepID: stepRef.ID, DetailState: "available",
		Object: &object, Input: &inputText, Result: &resultText, ShellExecution: shellEvidence}}}
	worker := TaskValidationReviewWorker{options: TaskValidationReviewWorkerOptions{Snapshots: snapshots}}
	got, err := worker.reviewInput(context.Background(), claim)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(got.EvidenceDetails)
	if err != nil || !bytes.Contains(encoded, []byte(`"shell_execution":{"exit_code":1`)) ||
		!bytes.Contains(encoded, []byte(`"stderr_bytes":23`)) || bytes.Contains(encoded, []byte("private-stderr-value")) ||
		bytes.Contains(encoded, []byte("command")) {
		t.Fatalf("review packet shell evidence = %s, err=%v", encoded, err)
	}
}

// TestTaskValidationReviewPromptIncludesReplaySection covers the typed H07
// packet: applicable check identities and their state ride with the review
// packet, while tasks without a fix plan omit the section.
func TestTaskValidationReviewPromptIncludesReplaySection(t *testing.T) {
	replay := &app.TaskValidationReplayEvidence{State: app.TaskValidationReplayPending, PlanRevision: 1,
		Checks: []app.TaskValidationReplayCheckEvidence{{CheckID: "verify", Kind: task.PlanVerificationCheckTest,
			Basis: task.PlanVerificationCheckRiskSelected, CoveragePaths: []string{"server"}, Status: app.TaskValidationReplayPending}}}
	prompt, err := taskValidationReviewPrompt(app.TaskValidationReviewInput{
		Objective: "Fix the bug", Result: "private executor self assessment", Replay: replay,
		LockedAcceptance: &app.TaskValidationReviewAcceptance{PlanRevision: 1, Goal: "Fix the bug", Scope: "server/app",
			AcceptanceCriteria: []string{"the empty literal is preserved"}, VerificationMethod: "run the regression test"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, `"locked_acceptance":{"plan_revision":1,"goal":"Fix the bug","scope":"server/app","acceptance_criteria":["the empty literal is preserved"],"verification_method":"run the regression test"}`) ||
		!strings.Contains(prompt, `"replay":{"state":"pending","requirement_set_verified":false,"final_workspace_snapshot_verified":false,"plan_revision":1,"checks":[{"check_id":"verify","kind":"test","basis":"risk_selected","coverage_paths":["server"],"requirement_source_verified":false,"actual_coverage_verified":false,"status":"pending"}]}`) {
		t.Fatalf("review prompt missing typed replay facts = %s", prompt)
	}
	if strings.Contains(prompt, "private executor self assessment") || strings.Contains(prompt, `"result"`) {
		t.Fatalf("review prompt exposed the executor's final self-assessment: %s", prompt)
	}
	for _, expected := range []string{"actual_coverage_verified=true", "发现与执行的测试包/测试根清单",
		"普通 shell 退出码或 parser 布尔字段本身不够", "若用户/项目明确要求全量测试而计划只声明定向检查"} {
		if !strings.Contains(taskValidationReviewSystemPrompt+taskValidationReviewCoverageSupplement, expected) {
			t.Fatalf("review system prompt omitted runner coverage guidance %q", expected)
		}
	}
	prompt, err = taskValidationReviewPrompt(app.TaskValidationReviewInput{Objective: "Fix the bug", Result: "Fixed"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, `"replay"`) {
		t.Fatalf("review prompt without replay must omit the section, got %s", prompt)
	}
}

func TestTaskValidationReviewAllowsSameModelOnlyWithLockedCandidateAndRunEvidence(t *testing.T) {
	input := app.TaskValidationReviewInput{LockedAcceptance: &app.TaskValidationReviewAcceptance{PlanRevision: 3},
		Replay: &app.TaskValidationReplayEvidence{State: app.TaskValidationReplayPass, RequirementSetVerified: true,
			FinalWorkspaceSnapshotVerified: true, PlanRevision: 3, Checks: []app.TaskValidationReplayCheckEvidence{{
				CheckID: "g13", Status: app.TaskValidationReplayPass, ActualCoverageVerified: true,
				RegressionRunnerEvidence: &app.TaskValidationRegressionRunnerEvidence{FinalCandidateSnapshotVerified: true},
			}}}}
	if !taskValidationReviewAllowsSameModel(input) {
		t.Fatal("same-model review was denied despite locked acceptance, candidate and trusted run evidence")
	}
	input.LockedAcceptance = nil
	if taskValidationReviewAllowsSameModel(input) {
		t.Fatal("same-model review was allowed without locked acceptance")
	}
	input.LockedAcceptance = &app.TaskValidationReviewAcceptance{PlanRevision: 3}
	input.Replay.Checks[0].ActualCoverageVerified = false
	if taskValidationReviewAllowsSameModel(input) {
		t.Fatal("same-model review was allowed without a trusted run receipt")
	}
	input.Replay.Checks[0].ActualCoverageVerified = true
	input.Replay.Checks[0].RegressionRunnerEvidence.FinalCandidateSnapshotVerified = false
	if taskValidationReviewAllowsSameModel(input) {
		t.Fatal("same-model review was allowed without a receipt bound to the final candidate")
	}
}

func TestTaskValidationReviewInputCarriesPlanAcceptanceButHidesExecutorResult(t *testing.T) {
	result := "executor says the fix is complete"
	digest := sha256.Sum256([]byte(result))
	claim := app.TaskValidationReviewClaim{OwnerID: "u1234567", InitiatorID: "u1234567", ConversationID: "c1234567",
		TaskID: "q1234567", TaskRevision: 4, ResultEventSequence: 9, ResultSHA256: digest[:], ClaimGeneration: 1, LeaseOwner: "worker"}
	revision := int64(4)
	plan := &task.Plan{TaskRevision: revision, Revision: 7, Goal: "Fix the value regression", Scope: "server/internal/app",
		VerificationMethod: "run the focused regression", CostEstimateState: "unknown", Steps: []task.PlanStep{{
			ID: "s1234567", Title: "Preserve the value", Description: "", Outputs: []string{}, CompletionCriteria: []string{"the literal brackets are preserved"},
			Status: task.PlanStepPending,
		}}}
	if err := plan.Validate(); err != nil {
		t.Fatalf("locked acceptance plan is invalid: %v", err)
	}
	worker := TaskValidationReviewWorker{options: TaskValidationReviewWorkerOptions{Snapshots: taskValidationReviewSnapshotStub{details: app.TaskDetails{
		Task: task.Task{ID: claim.TaskID, OwnerID: claim.OwnerID, InitiatorID: claim.InitiatorID, ConversationID: claim.ConversationID,
			Status: task.StatusCompleted, CurrentRevision: &revision, DesiredRevision: &revision, Objective: "Fix the value regression", Result: result},
		Plan: plan,
	}}}}
	input, err := worker.reviewInput(context.Background(), claim)
	if err != nil || input.LockedAcceptance == nil || input.LockedAcceptance.PlanRevision != plan.Revision ||
		len(input.LockedAcceptance.AcceptanceCriteria) != 1 || input.LockedAcceptance.AcceptanceCriteria[0] != "the literal brackets are preserved" {
		t.Fatalf("review input acceptance=%+v err=%v", input.LockedAcceptance, err)
	}
	prompt, err := taskValidationReviewPrompt(input)
	if err != nil || !strings.Contains(prompt, "the literal brackets are preserved") || strings.Contains(prompt, result) || strings.Contains(prompt, `"result"`) {
		t.Fatalf("review prompt did not bind acceptance without exposing executor result: prompt=%s err=%v", prompt, err)
	}
}

// TestTaskValidationReviewInputSetsReplayForFixTask covers the H07 wiring
// in reviewInput: it forwards server-read typed evidence, and missing facts
// stay explicitly pending regardless of legacy step stamps.
func TestTaskValidationReviewInputSetsReplayForFixTask(t *testing.T) {
	result := "Fixed the login bug and the suite passes."
	digest := sha256.Sum256([]byte(result))
	revision, desiredRevision := int64(4), int64(4)
	claim := app.TaskValidationReviewClaim{OwnerID: "u1234567", InitiatorID: "u1234567", ConversationID: "c1234567",
		TaskID: "q1234567", TaskRevision: revision, ResultEventSequence: 9, ResultSHA256: digest[:], ClaimGeneration: 1, LeaseOwner: "worker"}
	// The failure-reason stamps are the persisted ledger values; they
	// must match the E03/E07 stamps in internal/app.
	fixSteps := []task.Step{
		{ID: "s1111111", TaskID: claim.TaskID, Sequence: 1, Kind: "tool", Status: task.StepFailed,
			ToolName: "shell_exec", FailureReason: "test_failed", RequestDigest: digest[:], TaskRevision: &revision, Summary: "The test command ran; its exit status was recorded."},
		{ID: "s2222222", TaskID: claim.TaskID, Sequence: 2, Kind: "tool", Status: task.StepSucceeded,
			ToolName: "shell_exec", FailureReason: "test_suite_passed", RequestDigest: digest[:], TaskRevision: &revision, Summary: "The test command ran; its exit status was recorded."},
	}
	plan := &task.Plan{TaskRevision: revision, Revision: 1, FixPlan: &task.FixPlan{}}
	snapshots := taskValidationReviewSnapshotStub{details: app.TaskDetails{
		Task: task.Task{ID: claim.TaskID, OwnerID: claim.OwnerID, InitiatorID: claim.InitiatorID, ConversationID: claim.ConversationID,
			Status: task.StatusCompleted, CurrentRevision: &revision, DesiredRevision: &desiredRevision, Objective: "Fix the bug", Result: result},
		Steps: fixSteps, Plan: plan,
	}}
	worker := TaskValidationReviewWorker{options: TaskValidationReviewWorkerOptions{Snapshots: snapshots}}
	got, err := worker.reviewInput(context.Background(), claim)
	if err != nil {
		t.Fatal(err)
	}
	if got.Replay == nil || got.Replay.State != app.TaskValidationReplayPending || got.Replay.PlanRevision != 1 ||
		len(got.Replay.Checks) != 0 || len(got.Replay.PlanStepsWithoutChecks) != 0 {
		t.Fatalf("review input replay = %+v, want explicit pending evidence for an undeclared check", got.Replay)
	}

	snapshots.details.ValidationReplayEvidence = &app.TaskValidationReplayEvidence{State: app.TaskValidationReplayPass,
		RequirementSetVerified: true, FinalWorkspaceSnapshotVerified: true,
		PlanRevision: 1, Checks: []app.TaskValidationReplayCheckEvidence{{CheckID: "verify", Status: app.TaskValidationReplayPass}}}
	worker = TaskValidationReviewWorker{options: TaskValidationReviewWorkerOptions{Snapshots: snapshots}}
	got, err = worker.reviewInput(context.Background(), claim)
	if err != nil || got.Replay == nil || got.Replay.State != app.TaskValidationReplayPass ||
		len(got.Replay.Checks) != 1 || got.Replay.Checks[0].CheckID != "verify" {
		t.Fatalf("review input did not preserve the server replay snapshot: replay=%+v err=%v", got.Replay, err)
	}

	snapshots.details.ValidationReplayEvidence.RequirementSetVerified = false
	worker = TaskValidationReviewWorker{options: TaskValidationReviewWorkerOptions{Snapshots: snapshots}}
	got, err = worker.reviewInput(context.Background(), claim)
	if err != nil || got.Replay == nil || got.Replay.State != app.TaskValidationReplayPending {
		t.Fatalf("review input exposed pass without a verified complete requirement set: replay=%+v err=%v", got.Replay, err)
	}

	snapshots.details.Plan = nil
	snapshots.details.ValidationReplayEvidence = nil
	worker = TaskValidationReviewWorker{options: TaskValidationReviewWorkerOptions{Snapshots: snapshots}}
	got, err = worker.reviewInput(context.Background(), claim)
	if err != nil {
		t.Fatal(err)
	}
	if got.Replay != nil {
		t.Fatalf("review input replay without a fix plan = %+v, want nil", got.Replay)
	}
}
