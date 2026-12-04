package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/dshguardian"
)

type blockingTaskAdmissionGuardian struct {
	accountRuntimeGuardianStub
	armEntered chan struct{}
	armRelease chan struct{}
	renewed    chan dshguardian.TaskProcessGuard
}

func (g *blockingTaskAdmissionGuardian) ArmTaskProcess(ctx context.Context, guard dshguardian.TaskProcessGuard) error {
	if guard.TaskFence.TaskID != "q1234567" {
		return g.accountRuntimeGuardianStub.ArmTaskProcess(ctx, guard)
	}
	close(g.armEntered)
	select {
	case <-g.armRelease:
		return g.accountRuntimeGuardianStub.ArmTaskProcess(ctx, guard)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *blockingTaskAdmissionGuardian) RenewTaskProcess(_ context.Context, guard dshguardian.TaskProcessGuard) error {
	g.renewed <- guard
	return nil
}

type notifiedRuntimeRenewSupervisor struct {
	accountRuntimeSupervisorStub
	renewed chan struct{}
}

func (s *notifiedRuntimeRenewSupervisor) RenewAccountRuntime(ctx context.Context, fence app.AccountAgentRuntimeFence,
	nonceSHA256 string, expiresAt time.Time) error {
	err := s.accountRuntimeSupervisorStub.RenewAccountRuntime(ctx, fence, nonceSHA256, expiresAt)
	close(s.renewed)
	return err
}

type discardTaskAdmissionWriter struct{ io.Writer }

func (discardTaskAdmissionWriter) Close() error { return nil }

type blockedAdmissionPipe struct {
	entered chan struct{}
	release chan struct{}
	writes  chan []byte
	partial bool
	buffer  bytes.Buffer
}

func (p *blockedAdmissionPipe) Write(data []byte) (int, error) {
	if p.partial && p.buffer.Len() == 0 {
		n := min(7, len(data))
		_, _ = p.buffer.Write(data[:n])
		p.entered <- struct{}{}
		return n, nil
	}
	if !p.partial {
		p.entered <- struct{}{}
	}
	<-p.release
	_, _ = p.buffer.Write(data)
	p.writes <- append([]byte(nil), p.buffer.Bytes()...)
	return len(data), nil
}

func (*blockedAdmissionPipe) Close() error { return nil }

type capturedAdmissionPipe struct{ writes chan []byte }

func (p *capturedAdmissionPipe) Write(data []byte) (int, error) {
	p.writes <- append([]byte(nil), data...)
	return len(data), nil
}

func (*capturedAdmissionPipe) Close() error { return nil }

type notifyingAdmissionGuardian struct {
	accountRuntimeGuardianStub
	startedSignal chan struct{}
}

func (g *notifyingAdmissionGuardian) StartedTaskProcess(ctx context.Context, guard dshguardian.TaskProcessGuard) error {
	if err := g.accountRuntimeGuardianStub.StartedTaskProcess(ctx, guard); err != nil {
		return err
	}
	close(g.startedSignal)
	return nil
}

func newPendingAdmissionFixture(t *testing.T, target io.WriteCloser) (*cloudDSHAccountRuntimeSession, *cloudDSHAccountTask,
	*accountRuntimeTaskStopperStub, context.CancelFunc, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	guardian := &notifyingAdmissionGuardian{startedSignal: make(chan struct{})}
	stopper := &accountRuntimeTaskStopperStub{}
	runtimeIdentity := app.AccountAgentRuntime{Fence: app.AccountAgentRuntimeFence{
		ServiceInstanceID: "123e4567-e89b-12d3-a456-426614174000", OwnerID: "u1234567",
		RuntimeID: "runtime_1", RuntimeGeneration: 1}}
	fence := app.AgentInstanceFence{TaskID: "q1234567", OwnerID: "u1234567", AgentInstanceID: "agent-1",
		AgentSessionID: "session-1", AgentGeneration: 1, AuthorizationVersion: 1}
	siblingFence := app.AgentInstanceFence{TaskID: "q7654321", OwnerID: "u1234567"}
	task := &cloudDSHAccountTask{ctx: ctx, fence: fence, sequence: 1, nonceSHA256: strings.Repeat("b", 64),
		expiresAt: time.Now().Add(time.Minute), started: make(chan error, 1), failed: make(chan struct{})}
	session := &cloudDSHAccountRuntimeSession{manager: &CloudDSHAccountRuntimeManager{options: CloudDSHAccountRuntimeManagerOptions{
		Guardian: guardian, TaskStopper: stopper}}, runtime: runtimeIdentity,
		process: CloudDSHAccountRuntimeProcess{ContainerID: strings.Repeat("a", 64)}, input: &cloudDSHRuntimeInput{target: target},
		tasks:   map[app.AgentInstanceFence]*cloudDSHAccountTask{fence: task, siblingFence: {fence: siblingFence}},
		stopped: make(map[cloudDSHTaskRuntimeIdentity]struct{})}
	return session, task, stopper, cancel, guardian.startedSignal
}

func requirePendingAdmissionStopUnconfirmed(t *testing.T, session *cloudDSHAccountRuntimeSession,
	task *cloudDSHAccountTask, stopper *accountRuntimeTaskStopperStub) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := session.stopTask(ctx, task); !errors.Is(err, context.DeadlineExceeded) || len(stopper.confirmed) != 0 {
		t.Fatalf("pending admission stop must remain unconfirmed: %v", err)
	}
}

func requirePendingAdmissionStopRetried(t *testing.T, session *cloudDSHAccountRuntimeSession,
	task *cloudDSHAccountTask, stopper *accountRuntimeTaskStopperStub) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := session.stopTask(ctx, task); err != nil {
		t.Fatalf("retry stop after admission writer ended: %v", err)
	}
	if len(stopper.confirmed) != 1 || stopper.confirmed[0].TaskFence != task.fence {
		t.Fatal("retried stop did not confirm the exact task")
	}
	session.mu.Lock()
	remaining := len(session.tasks)
	session.mu.Unlock()
	if remaining != 1 {
		t.Fatalf("retried stop affected the sibling task: remaining=%d", remaining)
	}
}

func TestAccountRuntimeTaskCancelledAdmissionWaitsForInputLock(t *testing.T) {
	pipe := &capturedAdmissionPipe{writes: make(chan []byte, 1)}
	session, task, stopper, cancel, started := newPendingAdmissionFixture(t, pipe)
	defer cancel()
	session.input.mu.Lock()
	var releaseOnce sync.Once
	releaseInput := func() { releaseOnce.Do(session.input.mu.Unlock) }
	defer releaseInput()
	admitted := make(chan error, 1)
	go func() {
		admitted <- session.admitTaskProcess(task, map[string]json.RawMessage{
			"container_pid": json.RawMessage(`91`), "runtime_sequence": json.RawMessage(`1`)})
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("Guardian start did not complete")
	}
	deadline := time.Now().Add(2 * time.Second)
	blocked := false
	for time.Now().Before(deadline) {
		stack := make([]byte, 1<<20)
		stack = stack[:runtime.Stack(stack, true)]
		for _, goroutine := range strings.Split(string(stack), "\n\n") {
			if strings.Contains(goroutine, "[sync.Mutex.Lock]") && strings.Contains(goroutine, "(*cloudDSHRuntimeInput).writeTaskAdmission.func1") {
				blocked = true
				break
			}
		}
		if blocked {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !blocked {
		t.Fatal("admission writer was not observed waiting for the shared input lock")
	}
	cancel()
	select {
	case err := <-admitted:
		if err != nil || task.failureError() == nil {
			t.Fatalf("cancelled admission was not reported: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled admission blocked the account Runtime route")
	}
	requirePendingAdmissionStopUnconfirmed(t, session, task, stopper)
	releaseInput()
	requirePendingAdmissionStopRetried(t, session, task, stopper)
	select {
	case <-pipe.writes:
		t.Fatal("cancelled admission was written after waiting for the shared input lock")
	default:
	}
}

func TestAccountRuntimeTaskCancelledAdmissionBlockedWriteCompletesBeforeStop(t *testing.T) {
	for _, partial := range []bool{false, true} {
		name := "blocked"
		if partial {
			name = "partial"
		}
		t.Run(name, func(t *testing.T) {
			pipe := &blockedAdmissionPipe{entered: make(chan struct{}, 1), release: make(chan struct{}),
				writes: make(chan []byte, 1), partial: partial}
			var releaseOnce sync.Once
			releaseWrite := func() { releaseOnce.Do(func() { close(pipe.release) }) }
			defer releaseWrite()
			session, task, stopper, cancel, _ := newPendingAdmissionFixture(t, pipe)
			defer cancel()
			admitted := make(chan error, 1)
			go func() {
				admitted <- session.admitTaskProcess(task, map[string]json.RawMessage{
					"container_pid": json.RawMessage(`91`), "runtime_sequence": json.RawMessage(`1`)})
			}()
			select {
			case <-pipe.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("admission write did not reach the blocked pipe")
			}
			cancel()
			select {
			case err := <-admitted:
				if err != nil || task.failureError() == nil {
					t.Fatalf("cancelled admission was not reported: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("cancelled admission blocked the account Runtime route")
			}
			requirePendingAdmissionStopUnconfirmed(t, session, task, stopper)
			releaseWrite()
			select {
			case data := <-pipe.writes:
				var frame struct {
					Type            string `json:"type"`
					TaskID          string `json:"task_id"`
					AgentID         string `json:"agent_id"`
					SessionID       string `json:"session_id"`
					RuntimeSequence int64  `json:"runtime_sequence"`
				}
				if json.Unmarshal(data, &frame) != nil || !bytes.HasSuffix(data, []byte("\n")) ||
					frame.Type != "task_process_admit" || frame.TaskID != task.fence.TaskID || frame.AgentID != task.fence.AgentInstanceID ||
					frame.SessionID != task.fence.AgentSessionID || frame.RuntimeSequence != task.sequence {
					t.Fatal("already-started admission did not finish as the original complete frame")
				}
			case <-time.After(time.Second):
				t.Fatal("blocked admission did not finish after the pipe was released")
			}
			requirePendingAdmissionStopRetried(t, session, task, stopper)
		})
	}
}

type failingTaskAdmissionGuardian struct {
	accountRuntimeGuardianStub
	stage string
}

type retryTaskStopGuardian struct {
	accountRuntimeGuardianStub
	stopFails bool
}

func (g *retryTaskStopGuardian) StopTaskProcess(ctx context.Context, guard dshguardian.TaskProcessGuard) (app.AccountAgentTaskStopAttestation, error) {
	if g.stopFails {
		return app.AccountAgentTaskStopAttestation{}, errors.New("synthetic unconfirmed stop")
	}
	return g.accountRuntimeGuardianStub.StopTaskProcess(ctx, guard)
}

func (g *retryTaskStopGuardian) RecoverTaskProcessStopped(ctx context.Context, runtimeFence app.AccountAgentRuntimeFence,
	taskFence app.AgentInstanceFence, nonceSHA256 string) (app.AccountAgentTaskStopAttestation, error) {
	if g.stopFails {
		return app.AccountAgentTaskStopAttestation{}, errors.New("synthetic unconfirmed recovery")
	}
	return g.accountRuntimeGuardianStub.RecoverTaskProcessStopped(ctx, runtimeFence, taskFence, nonceSHA256)
}

func (g *failingTaskAdmissionGuardian) ArmTaskProcess(ctx context.Context, guard dshguardian.TaskProcessGuard) error {
	if g.stage == "arm" {
		return errors.New("synthetic arm failure")
	}
	return g.accountRuntimeGuardianStub.ArmTaskProcess(ctx, guard)
}

func (g *failingTaskAdmissionGuardian) StartedTaskProcess(ctx context.Context, guard dshguardian.TaskProcessGuard) error {
	if g.stage == "started" {
		return errors.New("synthetic started failure")
	}
	return g.accountRuntimeGuardianStub.StartedTaskProcess(ctx, guard)
}

// Renewal while Guardian is arming must be applied to the resulting process
// lease instead of being lost before the guard is registered.
func TestAccountRuntimeTaskRenewalDuringGuardianAdmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	guardian := &blockingTaskAdmissionGuardian{armEntered: make(chan struct{}), armRelease: make(chan struct{}),
		renewed: make(chan dshguardian.TaskProcessGuard, 1)}
	var releaseOnce sync.Once
	releaseArm := func() { releaseOnce.Do(func() { close(guardian.armRelease) }) }
	defer releaseArm()
	supervisor := &notifiedRuntimeRenewSupervisor{renewed: make(chan struct{})}
	runtime := app.AccountAgentRuntime{Fence: app.AccountAgentRuntimeFence{
		ServiceInstanceID: "123e4567-e89b-12d3-a456-426614174000", ConversationID: "c1234567", OwnerID: "u1234567",
		RuntimeID: "runtime_1", RuntimeGeneration: 1}, State: app.AccountAgentRuntimeRunning,
		NonceSHA256: strings.Repeat("a", 64)}
	control := &accountRuntimeControlStub{runtime: runtime}
	manager := &CloudDSHAccountRuntimeManager{options: CloudDSHAccountRuntimeManagerOptions{
		Control: control, Supervisor: supervisor, Guardian: guardian}}
	session := &cloudDSHAccountRuntimeSession{manager: manager, runtime: runtime,
		process: CloudDSHAccountRuntimeProcess{ContainerID: strings.Repeat("a", 64)},
		input:   &cloudDSHRuntimeInput{target: discardTaskAdmissionWriter{Writer: io.Discard}}}
	oldExpiry := time.Now().Add(10 * time.Second)
	newExpiry := oldExpiry.Add(10 * time.Second)
	task := &cloudDSHAccountTask{ctx: ctx, sequence: 1, expiresAt: oldExpiry, nonceSHA256: strings.Repeat("b", 64),
		fence: app.AgentInstanceFence{TaskID: "q1234567", OwnerID: "u1234567", AgentInstanceID: "agent-1",
			AgentSessionID: "session-1", AgentGeneration: 1, AuthorizationVersion: 1},
		started: make(chan error, 1), failed: make(chan struct{})}
	frame := map[string]json.RawMessage{"container_pid": json.RawMessage(`91`), "runtime_sequence": json.RawMessage(`1`)}
	admitted := make(chan error, 1)
	go func() { admitted <- session.admitTaskProcess(task, frame) }()
	select {
	case <-guardian.armEntered:
	case <-ctx.Done():
		t.Fatal("guardian arm did not start")
	}
	failureDone := make(chan struct{})
	go func() { task.fail(errors.New("synthetic task failure")); close(failureDone) }()
	select {
	case <-failureDone:
	case <-time.After(time.Second):
		t.Fatal("Guardian admission blocked task failure notification")
	}
	other := &cloudDSHAccountTask{ctx: ctx, sequence: 2, expiresAt: oldExpiry, nonceSHA256: strings.Repeat("c", 64),
		fence: app.AgentInstanceFence{TaskID: "q7654321", OwnerID: "u1234567", AgentInstanceID: "agent-2",
			AgentSessionID: "session-2", AgentGeneration: 1, AuthorizationVersion: 1},
		started: make(chan error, 1), failed: make(chan struct{})}
	otherDone := make(chan error, 1)
	go func() {
		otherDone <- session.admitTaskProcess(other, map[string]json.RawMessage{
			"container_pid": json.RawMessage(`91`), "runtime_sequence": json.RawMessage(`2`)})
	}()
	select {
	case err := <-otherDone:
		if err != nil || other.failureError() != nil {
			t.Fatalf("unrelated task admission failed: %v / %v", err, other.failureError())
		}
	case <-time.After(time.Second):
		t.Fatal("Guardian admission blocked an unrelated task")
	}
	renewDone := make(chan error, 1)
	go func() { renewDone <- session.renewTask(ctx, task, newExpiry) }()
	select {
	case <-supervisor.renewed:
	case <-ctx.Done():
		t.Fatal("account runtime renewal did not start")
	}
	// The old implementation completes renewal while the guard is absent;
	// the fixed implementation waits for Guardian admission to finish.
	var earlyRenew *error
	select {
	case err := <-renewDone:
		earlyRenew = &err
	case <-time.After(100 * time.Millisecond):
	}
	releaseArm()
	if err := <-admitted; err != nil {
		t.Fatalf("admit Task: %v", err)
	}
	if earlyRenew != nil {
		if *earlyRenew != nil {
			t.Fatalf("renew Task: %v", *earlyRenew)
		}
	} else if err := <-renewDone; err != nil {
		t.Fatalf("renew Task: %v", err)
	}
	task.mu.Lock()
	guard := task.guard
	currentExpiry := task.expiresAt
	task.mu.Unlock()
	if guard == nil || !guard.ExpiresAt.Equal(newExpiry) || !currentExpiry.Equal(newExpiry) {
		t.Fatal("Guardian admission lost the renewed Task lease")
	}
	select {
	case renewed := <-guardian.renewed:
		if !renewed.ExpiresAt.Equal(newExpiry) {
			t.Fatal("Guardian received an outdated Task lease")
		}
	default:
		t.Fatal("Guardian did not receive the renewed Task lease")
	}
}

func TestAccountRuntimeTaskStopWaitsForGuardianAdmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	guardian := &blockingTaskAdmissionGuardian{armEntered: make(chan struct{}), armRelease: make(chan struct{}),
		renewed: make(chan dshguardian.TaskProcessGuard, 1)}
	var releaseOnce sync.Once
	releaseArm := func() { releaseOnce.Do(func() { close(guardian.armRelease) }) }
	defer releaseArm()
	stopper := &accountRuntimeTaskStopperStub{}
	runtime := app.AccountAgentRuntime{Fence: app.AccountAgentRuntimeFence{OwnerID: "u1234567"}}
	manager := &CloudDSHAccountRuntimeManager{options: CloudDSHAccountRuntimeManagerOptions{Guardian: guardian, TaskStopper: stopper}}
	fence := app.AgentInstanceFence{TaskID: "q1234567", OwnerID: "u1234567", AgentInstanceID: "agent-1", AgentSessionID: "session-1"}
	task := &cloudDSHAccountTask{ctx: ctx, fence: fence, sequence: 1, expiresAt: time.Now().Add(time.Minute),
		nonceSHA256: strings.Repeat("b", 64), started: make(chan error, 1), failed: make(chan struct{})}
	otherFence := app.AgentInstanceFence{TaskID: "q7654321", OwnerID: "u1234567"}
	session := &cloudDSHAccountRuntimeSession{manager: manager, runtime: runtime,
		process: CloudDSHAccountRuntimeProcess{ContainerID: strings.Repeat("a", 64)},
		input:   &cloudDSHRuntimeInput{target: discardTaskAdmissionWriter{Writer: io.Discard}},
		tasks:   map[app.AgentInstanceFence]*cloudDSHAccountTask{fence: task, otherFence: {fence: otherFence}},
		stopped: make(map[cloudDSHTaskRuntimeIdentity]struct{})}
	admitted := make(chan error, 1)
	go func() {
		admitted <- session.admitTaskProcess(task, map[string]json.RawMessage{
			"container_pid": json.RawMessage(`91`), "runtime_sequence": json.RawMessage(`1`)})
	}()
	select {
	case <-guardian.armEntered:
	case <-ctx.Done():
		t.Fatal("guardian arm did not start")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- session.stopTask(ctx, task) }()
	select {
	case err := <-stopped:
		t.Fatalf("stop treated an in-flight Guardian admission as unarmed: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	releaseArm()
	if err := <-admitted; err != nil {
		t.Fatal(err)
	}
	if err := <-stopped; err != nil {
		t.Fatalf("stop registered Guardian task: %v", err)
	}
	if len(stopper.confirmed) != 1 || stopper.confirmed[0].TaskFence != fence {
		t.Fatal("stop did not persist proof for the exact admitted task")
	}
	session.mu.Lock()
	_, otherActive := session.tasks[otherFence]
	session.mu.Unlock()
	if !otherActive {
		t.Fatal("stop affected an unrelated task")
	}
}

func TestAccountRuntimeTaskStopBeforeAdmissionPreventsLateArm(t *testing.T) {
	ctx := context.Background()
	guardian := &accountRuntimeGuardianStub{}
	fence := app.AgentInstanceFence{TaskID: "q1234567", OwnerID: "u1234567"}
	otherFence := app.AgentInstanceFence{TaskID: "q7654321", OwnerID: "u1234567"}
	task := &cloudDSHAccountTask{ctx: ctx, fence: fence, sequence: 1, started: make(chan error, 1), failed: make(chan struct{})}
	session := &cloudDSHAccountRuntimeSession{manager: &CloudDSHAccountRuntimeManager{
		options: CloudDSHAccountRuntimeManagerOptions{Guardian: guardian}},
		process: CloudDSHAccountRuntimeProcess{ContainerID: strings.Repeat("a", 64)},
		input:   &cloudDSHRuntimeInput{target: discardTaskAdmissionWriter{Writer: io.Discard}},
		tasks:   map[app.AgentInstanceFence]*cloudDSHAccountTask{fence: task, otherFence: {fence: otherFence}}}
	if err := session.stopTask(ctx, task); err == nil {
		t.Fatal("unarmed stop with an active sibling must remain unconfirmed")
	}
	if err := session.admitTaskProcess(task, map[string]json.RawMessage{
		"container_pid": json.RawMessage(`91`), "runtime_sequence": json.RawMessage(`1`)}); err != nil {
		t.Fatal(err)
	}
	guardian.mu.Lock()
	armed := guardian.armed
	guardian.mu.Unlock()
	if armed || task.failureError() == nil {
		t.Fatal("stopped task was armed by a late admission frame")
	}
}

func TestAccountRuntimeTaskGuardianWaitRespectsContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	guardian := &blockingTaskAdmissionGuardian{armEntered: make(chan struct{}), armRelease: make(chan struct{}),
		renewed: make(chan dshguardian.TaskProcessGuard, 1)}
	var releaseOnce sync.Once
	releaseArm := func() { releaseOnce.Do(func() { close(guardian.armRelease) }) }
	defer releaseArm()
	runtime := app.AccountAgentRuntime{Fence: app.AccountAgentRuntimeFence{OwnerID: "u1234567"},
		State: app.AccountAgentRuntimeRunning, NonceSHA256: strings.Repeat("a", 64)}
	stopper := &accountRuntimeTaskStopperStub{}
	manager := &CloudDSHAccountRuntimeManager{options: CloudDSHAccountRuntimeManagerOptions{
		Guardian: guardian, TaskStopper: stopper, Control: &accountRuntimeControlStub{runtime: runtime},
		Supervisor: &accountRuntimeSupervisorStub{}}}
	var output bytes.Buffer
	oldExpiry := time.Now().Add(10 * time.Second)
	task := &cloudDSHAccountTask{ctx: ctx, sequence: 1, expiresAt: oldExpiry, nonceSHA256: strings.Repeat("b", 64),
		fence:   app.AgentInstanceFence{TaskID: "q1234567", OwnerID: "u1234567"},
		started: make(chan error, 1), failed: make(chan struct{})}
	session := &cloudDSHAccountRuntimeSession{manager: manager, runtime: runtime,
		process: CloudDSHAccountRuntimeProcess{ContainerID: strings.Repeat("a", 64)},
		input:   &cloudDSHRuntimeInput{target: discardTaskAdmissionWriter{Writer: &output}}}
	admitted := make(chan error, 1)
	go func() {
		admitted <- session.admitTaskProcess(task, map[string]json.RawMessage{
			"container_pid": json.RawMessage(`91`), "runtime_sequence": json.RawMessage(`1`)})
	}()
	select {
	case <-guardian.armEntered:
	case <-ctx.Done():
		t.Fatal("guardian arm did not start")
	}
	stopCtx, cancelStop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancelStop()
	renewCtx, cancelRenew := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancelRenew()
	stopped := make(chan error, 1)
	renewed := make(chan error, 1)
	go func() { stopped <- session.stopTask(stopCtx, task) }()
	go func() { renewed <- session.renewTask(renewCtx, task, oldExpiry.Add(time.Second)) }()
	for name, result := range map[string]<-chan error{"stop": stopped, "renew": renewed} {
		select {
		case err := <-result:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s wait returned %v", name, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("%s ignored its context while Guardian was busy", name)
		}
	}
	releaseArm()
	if err := <-admitted; err != nil {
		t.Fatal(err)
	}
	task.mu.Lock()
	guard := task.guard
	task.mu.Unlock()
	if guard == nil || !guard.ExpiresAt.Equal(oldExpiry) || len(stopper.confirmed) != 0 || output.Len() != 0 || task.failureError() == nil {
		t.Fatal("cancelled stop or renewal changed Guardian state")
	}
	select {
	case <-guardian.renewed:
		t.Fatal("cancelled renewal reached Guardian")
	default:
	}
}

func TestAccountRuntimeTaskUnconfirmedStopCanBeRetried(t *testing.T) {
	ctx := context.Background()
	guardian := &retryTaskStopGuardian{stopFails: true}
	stopper := &accountRuntimeTaskStopperStub{}
	runtime := app.AccountAgentRuntime{Fence: app.AccountAgentRuntimeFence{OwnerID: "u1234567"},
		State: app.AccountAgentRuntimeRunning, NonceSHA256: strings.Repeat("a", 64)}
	control := &accountRuntimeControlStub{runtime: runtime}
	manager := &CloudDSHAccountRuntimeManager{options: CloudDSHAccountRuntimeManagerOptions{Guardian: guardian, TaskStopper: stopper,
		Control: control, Supervisor: &accountRuntimeSupervisorStub{}}}
	fence := app.AgentInstanceFence{TaskID: "q1234567", OwnerID: "u1234567"}
	otherFence := app.AgentInstanceFence{TaskID: "q7654321", OwnerID: "u1234567"}
	oldExpiry := time.Now().Add(10 * time.Second)
	guard := dshguardian.TaskProcessGuard{RuntimeFence: runtime.Fence, TaskFence: fence,
		RuntimeContainerID: strings.Repeat("a", 64), ContainerPID: 91, NonceSHA256: strings.Repeat("b", 64), ExpiresAt: oldExpiry}
	task := &cloudDSHAccountTask{ctx: ctx, fence: fence, sequence: 1, guard: &guard, expiresAt: oldExpiry,
		started: make(chan error, 1), failed: make(chan struct{})}
	session := &cloudDSHAccountRuntimeSession{manager: manager, runtime: runtime,
		process: CloudDSHAccountRuntimeProcess{ContainerID: strings.Repeat("a", 64)},
		input:   &cloudDSHRuntimeInput{target: discardTaskAdmissionWriter{Writer: io.Discard}},
		tasks:   map[app.AgentInstanceFence]*cloudDSHAccountTask{fence: task, otherFence: {fence: otherFence}},
		stopped: make(map[cloudDSHTaskRuntimeIdentity]struct{})}
	if err := session.stopTask(ctx, task); err == nil {
		t.Fatal("unconfirmed Guardian stop was accepted")
	}
	if err := session.renewTask(ctx, task, oldExpiry.Add(time.Second)); err == nil {
		t.Fatal("unconfirmed stopped task was renewed")
	}
	if err := session.admitTaskProcess(task, map[string]json.RawMessage{
		"container_pid": json.RawMessage(`91`), "runtime_sequence": json.RawMessage(`1`)}); err != nil {
		t.Fatal(err)
	}
	guardian.mu.Lock()
	armed := guardian.armed
	guardian.mu.Unlock()
	if armed || task.failureError() == nil || !task.guard.ExpiresAt.Equal(oldExpiry) {
		t.Fatal("unconfirmed stop allowed a new arm or changed the prior Guardian lease")
	}
	guardian.stopFails = false
	if err := session.stopTask(ctx, task); err != nil {
		t.Fatalf("retrying the exact Guardian stop failed: %v", err)
	}
	if len(stopper.confirmed) != 1 || stopper.confirmed[0].TaskFence != fence {
		t.Fatal("retried stop did not persist proof for the original task")
	}
	session.mu.Lock()
	_, stillActive := session.tasks[fence]
	_, siblingActive := session.tasks[otherFence]
	session.mu.Unlock()
	if stillActive || !siblingActive {
		t.Fatal("retried stop failed to remove its task or affected its sibling")
	}
}

func TestAccountRuntimeTaskAdmissionFailureReleasesLeaseLock(t *testing.T) {
	for _, stage := range []string{"arm", "started"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			guardian := &failingTaskAdmissionGuardian{stage: stage}
			session := &cloudDSHAccountRuntimeSession{manager: &CloudDSHAccountRuntimeManager{
				options: CloudDSHAccountRuntimeManagerOptions{Guardian: guardian}},
				process: CloudDSHAccountRuntimeProcess{ContainerID: strings.Repeat("a", 64)}}
			task := &cloudDSHAccountTask{ctx: ctx, sequence: 1, expiresAt: time.Now().Add(time.Minute),
				started: make(chan error, 1), failed: make(chan struct{})}
			done := make(chan error, 1)
			go func() {
				done <- session.admitTaskProcess(task, map[string]json.RawMessage{
					"container_pid": json.RawMessage(`91`), "runtime_sequence": json.RawMessage(`1`)})
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("Guardian failure deadlocked task admission")
			}
			if task.failureError() == nil {
				t.Fatal("Guardian failure was not reported to the task")
			}
			task.mu.Lock()
			hasGuard := task.guard != nil
			task.mu.Unlock()
			if hasGuard != (stage == "started") {
				t.Fatalf("Guardian stage %s guard retained = %t", stage, hasGuard)
			}
		})
	}
}
