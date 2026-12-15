package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"morde/server/internal/app"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
	storepostgres "morde/server/internal/store/postgres"
)

type t10TaskModelCallContextKey struct{}
type t10RouteModelCallContextKey struct{}

type t10RouteModelCallContext struct {
	claim app.ConversationRouteClaim
	value app.ConversationRouteContext
}

type t10MixedCapacityFixture struct {
	store             *storepostgres.Store
	pool              *pgxpool.Pool
	owner             identity.User
	principal         identity.Principal
	tasks             *app.TaskService
	conversations     *app.ConversationService
	gateway           *app.ModelGatewayService
	sealer            *app.Sealer
	modelID           string
	serviceInstanceID string
	modelClient       *t10MixedCapacityModelClient
}

type t10MixedCapacityModelClient struct {
	script *nestedE2EModel

	stopRouteStarted     chan string
	stopRouteRelease     chan struct{}
	stopRouteReleaseOnce sync.Once
	holdStopRoute        atomic.Bool

	taskStarted     chan string
	taskRelease     chan struct{}
	taskReleaseOnce sync.Once

	mu              sync.Mutex
	taskDispatches  map[string]int
	routeDispatches map[string]int
	routeErrors     []string
}

type t10TaskModelGateway struct {
	*app.ModelGatewayService
}

type t10RouteModelGateway struct {
	gateway *app.ModelGatewayService
	client  *t10MixedCapacityModelClient
}

func TestConversationRouteMixedCapacityE2E(t *testing.T) {
	t.Run("capacity four reserves route capacity beside long DSH task and children", func(t *testing.T) {
		t10TestCapacityFourMixedLoad(t)
	})
	t.Run("capacity one has no reserve and resumes routing after Task release", func(t *testing.T) {
		t10TestCapacityOneMixedLoad(t)
	})
}

func t10TestCapacityFourMixedLoad(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client := newT10MixedCapacityModelClient()
	fixture := newT10MixedCapacityFixture(t, ctx, 4, 1, client)
	model := newNestedE2EModel(fixture.pool)
	client.script = model
	observer := newT10CapacityObserver(fixture.pool, fixture.owner.ID)
	defer observer.stop()

	submission, err := fixture.tasks.Submit(ctx, fixture.principal, app.SubmitTaskCommand{
		ModelID: fixture.modelID, Objective: "Coordinate two independent synthetic child agents and return both results.",
		Budget:         task.Budget{ActiveSeconds: 180, ToolCalls: 32, ModelTokens: 200_000},
		IdempotencyKey: "t10-mixed-capacity-long-task",
	})
	if err != nil {
		t.Fatalf("submit synthetic long Task: %v", err)
	}
	claimed := submission.Task

	node, script := f01NodeRuntimePaths(t)
	const supervisorID = "t10-mixed-capacity-supervisor"
	instances, runtimes, _ := newF01ConversationRuntime(t, fixture.store, node, script, supervisorID, bytes.Repeat([]byte{0x71}, 32))
	checkpoints, err := app.NewAgentCheckpointService(fixture.store, fixture.sealer)
	if err != nil {
		t.Fatalf("create DSH checkpoint service: %v", err)
	}
	children, err := app.NewAgentChildSessionService(fixture.store)
	if err != nil {
		t.Fatalf("create child session service: %v", err)
	}
	executor, err := NewCloudDSHExecutor(CloudDSHExecutorOptions{
		SupervisorID: supervisorID, AccountRuntimes: runtimes, Instances: instances, Checkpoints: checkpoints,
		Models:           &t10TaskModelGateway{ModelGatewayService: fixture.gateway},
		ToolCapabilities: cloudDSHTestToolCapability{allowed: true}, Tools: &nestedE2ETools{}, Children: children,
		SummarySealer: fixture.sealer, Completion: &parentSiblingCancelCompletion{store: fixture.store},
	})
	if err != nil {
		t.Fatalf("create DSH executor: %v", err)
	}
	trackedExecutor := &t10TaskExecutionRecorder{executor: executor, taskID: claimed.ID,
		started: make(chan struct{}, 1), finished: make(chan error, 1)}
	longTaskWorker, err := NewTaskWorker(TaskWorkerOptions{
		Store: fixture.store, Executor: trackedExecutor,
		WorkerID: "t10-mixed-capacity-long-task-worker", LeaseDuration: 3 * time.Second, PollInterval: 5 * time.Millisecond,
		MaxConcurrentTasks: 1, MaxConcurrentTasksPerOwner: 1, Logger: zap.NewNop(),
	})
	if err != nil {
		t.Fatalf("create long DSH TaskWorker: %v", err)
	}
	longTaskCtx, cancelLongTaskWorker := context.WithCancel(ctx)
	longTaskWorkerDone := make(chan error, 1)
	go func() { longTaskWorkerDone <- longTaskWorker.Run(longTaskCtx) }()
	stopTaskWorker, err := NewTaskStopWorker(TaskStopWorkerOptions{
		Store: fixture.store,
		Executor: taskStopExecutorFunc(func(context.Context, task.Task, task.Operation) (task.OperationStatus, string, bool, error) {
			return task.OperationCancelled, "stopped by isolated mixed-capacity test", false, nil
		}),
		WorkerID: "t10-mixed-capacity-stop-worker", LeaseDuration: time.Second, PollInterval: 5 * time.Millisecond,
		OperationTimeout: time.Second, RetryAfter: 100 * time.Millisecond, Logger: zap.NewNop(),
	})
	if err != nil {
		t.Fatalf("create TaskStopWorker: %v", err)
	}
	stopTaskCtx, cancelStopTaskWorker := context.WithCancel(ctx)
	stopTaskWorkerDone := make(chan error, 1)
	go func() { stopTaskWorkerDone <- stopTaskWorker.Run(stopTaskCtx) }()
	longTaskFinished := false
	defer func() {
		model.releaseWorkers()
		client.releaseTaskCall()
		client.releaseRouteCalls()
		cancelLongTaskWorker()
		cancelStopTaskWorker()
		select {
		case runErr := <-stopTaskWorkerDone:
			if runErr != nil && !errors.Is(runErr, context.Canceled) {
				t.Errorf("TaskStopWorker stopped during cleanup: %v", runErr)
			}
		case <-time.After(10 * time.Second):
			t.Error("TaskStopWorker did not stop during cleanup")
		}
		select {
		case runErr := <-longTaskWorkerDone:
			if runErr != nil && !errors.Is(runErr, context.Canceled) {
				t.Errorf("long DSH TaskWorker stopped during cleanup: %v", runErr)
			}
		case <-time.After(15 * time.Second):
			t.Error("long DSH TaskWorker did not stop during cleanup")
		}
		if !longTaskFinished {
			select {
			case runErr := <-trackedExecutor.finished:
				if runErr != nil && !errors.Is(runErr, context.Canceled) {
					t.Errorf("long DSH Task stopped during cleanup: %v", runErr)
				}
			case <-time.After(15 * time.Second):
				t.Error("long DSH Task did not stop during cleanup")
			}
		}
	}()
	select {
	case <-trackedExecutor.started:
	case runErr := <-trackedExecutor.finished:
		longTaskFinished = true
		t.Fatalf("long DSH Task ended before starting: %v", runErr)
	case <-ctx.Done():
		t.Fatalf("long DSH Task did not start: %v", ctx.Err())
	}

	entered := make(map[string]nestedWorkerStart, 2)
	for len(entered) < 2 {
		select {
		case child := <-model.started:
			entered[child.sessionID] = child
		case runErr := <-trackedExecutor.finished:
			longTaskFinished = true
			t.Fatalf("long DSH Task ended before both actual child agents ran: %v; calls=%v", runErr, model.snapshot())
		case <-ctx.Done():
			t.Fatalf("waiting for both actual DSH child agents: %v; calls=%v", ctx.Err(), model.snapshot())
		}
	}
	if err := t10Wait(ctx, func() (bool, error) {
		taskActive, allActive := t10ActiveReservations(t, ctx, fixture)
		return taskActive == 3 && allActive == 3, nil
	}); err != nil {
		t.Fatalf("the long DSH Task did not hold three background model reservations beside its running child agents: %v", err)
	}

	details, err := fixture.store.GetTask(ctx, claimed.ID, fixture.owner.ID)
	if err != nil || details.Task.Status != task.StatusRunning || details.Task.AgentSessionID == "" {
		t.Fatalf("read running long Task: status=%q err=%v", details.Task.Status, err)
	}
	rootID := details.Task.AgentSessionID
	coordinators, err := f07ReadPersistedChildren(ctx, fixture.pool, claimed.ID, fixture.owner.ID, rootID)
	if err != nil || len(coordinators) != 1 || coordinators[0].Step.Status != task.StepRunning {
		t.Fatalf("persisted DSH coordinator = %#v, err=%v", coordinators, err)
	}
	workers, err := f07ReadPersistedChildren(ctx, fixture.pool, claimed.ID, fixture.owner.ID, coordinators[0].SessionID)
	if err != nil || len(workers) != 2 {
		t.Fatalf("persisted DSH children = %#v, err=%v", workers, err)
	}
	for _, child := range workers {
		if _, ok := entered[child.SessionID]; !ok || child.Step.Status != task.StepRunning || !child.Background {
			t.Fatalf("child is not an actual running background DSH agent: %#v", child)
		}
	}

	stopTarget, err := fixture.tasks.Submit(ctx, fixture.principal, app.SubmitTaskCommand{
		ConversationID: submission.Conversation.ID, ModelID: fixture.modelID,
		Objective:      "Synthetic Task that exists only to verify selected stop handling.",
		Budget:         task.Budget{ActiveSeconds: 60, ToolCalls: 1, ModelTokens: 10_000},
		IdempotencyKey: "t10-mixed-capacity-stop-target",
	})
	if err != nil {
		t.Fatalf("submit synthetic stop target: %v", err)
	}
	stopTargetStarted := make(chan string, 1)
	stopTargetExecutionDone := make(chan error, 1)
	stopTargetExecutionFinished := false
	releaseStopTarget := make(chan struct{})
	stopTargetWorker, err := NewTaskWorker(TaskWorkerOptions{
		Store: fixture.store,
		Executor: taskExecutorFunc(func(execCtx context.Context, value task.Task) error {
			select {
			case stopTargetStarted <- value.ID:
			case <-execCtx.Done():
				return execCtx.Err()
			}
			var executionErr error
			select {
			case <-releaseStopTarget:
			case <-execCtx.Done():
				executionErr = execCtx.Err()
			}
			stopTargetExecutionDone <- executionErr
			return executionErr
		}),
		WorkerID: "t10-mixed-capacity-stop-target-worker", LeaseDuration: 3 * time.Second, PollInterval: 5 * time.Millisecond,
		MaxConcurrentTasks: 1, MaxConcurrentTasksPerOwner: 2, Logger: zap.NewNop(),
	})
	if err != nil {
		t.Fatalf("create stop target TaskWorker: %v", err)
	}
	stopTargetCtx, cancelStopTargetWorker := context.WithCancel(ctx)
	stopTargetWorkerDone := make(chan error, 1)
	go func() { stopTargetWorkerDone <- stopTargetWorker.Run(stopTargetCtx) }()
	defer func() {
		close(releaseStopTarget)
		cancelStopTargetWorker()
		select {
		case runErr := <-stopTargetWorkerDone:
			if runErr != nil && !errors.Is(runErr, context.Canceled) {
				t.Errorf("stop target TaskWorker stopped during cleanup: %v", runErr)
			}
		case <-time.After(10 * time.Second):
			t.Error("stop target TaskWorker did not stop during cleanup")
		}
		if !stopTargetExecutionFinished {
			select {
			case runErr := <-stopTargetExecutionDone:
				if runErr != nil && !errors.Is(runErr, context.Canceled) {
					t.Errorf("stop target Task stopped during cleanup: %v", runErr)
				}
			case <-time.After(10 * time.Second):
				t.Error("stop target Task executor did not stop during cleanup")
			}
		}
	}()
	select {
	case startedID := <-stopTargetStarted:
		if startedID != stopTarget.Task.ID {
			t.Fatalf("synthetic stop-target TaskWorker started %q; want %q", startedID, stopTarget.Task.ID)
		}
	case <-ctx.Done():
		t.Fatalf("synthetic stop target did not start: %v", ctx.Err())
	}

	stopMessage, err := fixture.acceptMessage(ctx, submission.Conversation.ID,
		"t10-stop-selected-synthetic-task", "停止我指定的合成任务", stopTarget.Task.ID)
	if err != nil {
		t.Fatalf("accept selected stop message: %v", err)
	}
	client.holdStopRoute.Store(true)
	routeWorker, cancelRouteWorker, routeDone := t10StartRouteWorker(t, ctx, fixture, 4)
	defer func() {
		cancelRouteWorker()
		client.releaseRouteCalls()
		select {
		case runErr := <-routeDone:
			if !errors.Is(runErr, context.Canceled) {
				t.Errorf("ConversationRouteWorker stopped during cleanup: %v", runErr)
			}
		case <-time.After(10 * time.Second):
			t.Error("ConversationRouteWorker did not stop during cleanup")
		}
	}()
	if routeWorker == nil {
		t.Fatal("ConversationRouteWorker was not created")
	}
	select {
	case messageID := <-client.stopRouteStarted:
		if messageID != stopMessage.ID {
			t.Fatalf("held selected-stop route message=%q; want %q", messageID, stopMessage.ID)
		}
	case <-ctx.Done():
		t.Fatalf("selected-stop route did not use the reserved slot: %v", ctx.Err())
	}
	routeTask, routeTotal := t10ActiveReservations(t, ctx, fixture)
	if routeTask != 3 || routeTotal != 4 {
		t.Fatalf("selected-stop route reservation at saturated Task load is task=%d all=%d; want 3 background plus 1 route within capacity=4", routeTask, routeTotal)
	}
	if dispatches := client.routeDispatchSnapshot(); len(dispatches) != 1 || dispatches[stopMessage.ID] != 1 {
		t.Fatalf("provider dispatches while selected-stop route is held=%v; want its single dispatch", dispatches)
	}
	messageIDs, err := t10AcceptFifteenConcurrentRouteMessages(ctx, t, fixture)
	if err != nil {
		t.Fatalf("accept fifteen concurrent route messages while the selected stop is held: %v", err)
	}
	routeWaitCtx, cancelRouteWait := context.WithTimeout(ctx, 20*time.Second)
	defer cancelRouteWait()
	if err := t10Wait(routeWaitCtx, func() (bool, error) {
		var pending int
		err := fixture.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_message_routes
WHERE message_id=ANY($1::text[]) AND state='pending' AND available_after>clock_timestamp()+interval '500 milliseconds'`, messageIDs).Scan(&pending)
		return err == nil && pending > 0, err
	}); err != nil {
		t.Fatalf("concurrent routes did not wait behind the saturated Task and selected-stop reservations: %v; gateway_errors=%v",
			err, client.routeErrorSnapshot())
	}
	client.releaseStopRouteCall()
	if err := t10Wait(ctx, func() (bool, error) {
		var routeState, taskStatus string
		err := fixture.pool.QueryRow(ctx, `SELECT r.state,t.status FROM conversation_message_routes r
JOIN tasks t ON t.id=$2 WHERE r.message_id=$1`, stopMessage.ID, stopTarget.Task.ID).Scan(&routeState, &taskStatus)
		return err == nil && routeState == "routed" && taskStatus == string(task.StatusCancelled), err
	}); err != nil {
		t.Fatalf("the selected stop was not routed and applied to its Task: %v", err)
	}
	select {
	case runErr := <-stopTargetExecutionDone:
		stopTargetExecutionFinished = true
		if runErr != nil && !errors.Is(runErr, context.Canceled) && runErr.Error() != "agent task authorization is unavailable" {
			t.Fatalf("selected-stop Task returned unexpected error: %v", runErr)
		}
	case <-ctx.Done():
		t.Fatalf("selected-stop Task executor did not stop: %v", ctx.Err())
	}
	if taskActive, allActive := t10ActiveReservations(t, ctx, fixture); taskActive != 3 || allActive < 3 || allActive > 4 {
		t.Fatalf("selected stop altered the long DSH Task reservations: task=%d all=%d; want 3 Task calls plus at most one reserved route call", taskActive, allActive)
	}
	longTaskStillRunning, err := fixture.store.GetTask(ctx, claimed.ID, fixture.owner.ID)
	if err != nil || longTaskStillRunning.Task.Status != task.StatusRunning {
		t.Fatalf("selected stop affected the independent long Task: status=%q err=%v", longTaskStillRunning.Task.Status, err)
	}
	stopTargetDetails, err := fixture.store.GetTask(ctx, stopTarget.Task.ID, fixture.owner.ID)
	if err != nil || stopTargetDetails.Task.Status != task.StatusCancelled {
		t.Fatalf("selected-stop target status=%q err=%v", stopTargetDetails.Task.Status, err)
	}

	model.releaseWorkers()
	select {
	case runErr := <-trackedExecutor.finished:
		longTaskFinished = true
		if runErr != nil {
			t.Fatalf("long DSH Task did not finish after releasing its child agents: %v; calls=%v", runErr, model.snapshot())
		}
	case <-ctx.Done():
		t.Fatalf("long DSH Task did not finish after releasing its child agents: %v", ctx.Err())
	}
	details, err = fixture.store.GetTask(ctx, claimed.ID, fixture.owner.ID)
	if err != nil || details.Task.Status != task.StatusCompleted || details.Task.Result != nestedRootResult {
		t.Fatalf("long DSH Task result after releasing the children: status=%q result=%q err=%v", details.Task.Status, details.Task.Result, err)
	}
	coordinators, err = f07ReadPersistedChildren(ctx, fixture.pool, claimed.ID, fixture.owner.ID, rootID)
	if err != nil || len(coordinators) != 1 || coordinators[0].Step.Status != task.StepSucceeded {
		t.Fatalf("settled DSH coordinator = %#v, err=%v", coordinators, err)
	}
	workers, err = f07ReadPersistedChildren(ctx, fixture.pool, claimed.ID, fixture.owner.ID, coordinators[0].SessionID)
	if err != nil || len(workers) != 2 || workers[0].Step.Status != task.StepSucceeded || workers[1].Step.Status != task.StepSucceeded {
		t.Fatalf("settled DSH child agents = %#v, err=%v", workers, err)
	}
	model.releaseWorkers()
	if err := t10Wait(ctx, func() (bool, error) {
		taskActive, _ := t10ActiveReservations(t, ctx, fixture)
		return taskActive == 0, nil
	}); err != nil {
		taskActive, allActive := t10ActiveReservations(t, ctx, fixture)
		t.Fatalf("Task reservations remained after settling the long Task: task=%d all=%d err=%v", taskActive, allActive, err)
	}
	allMessageIDs := append([]string{stopMessage.ID}, messageIDs...)
	if err := t10Wait(ctx, func() (bool, error) {
		var routed int
		err := fixture.pool.QueryRow(ctx, `SELECT count(*) FROM conversation_message_routes
WHERE message_id=ANY($1::text[]) AND state='routed'`, allMessageIDs).Scan(&routed)
		return err == nil && routed == len(allMessageIDs), err
	}); err != nil {
		t.Fatalf("deferred route messages did not resume after reservation release: %v", err)
	}

	if err := t10AssertOneProviderDispatchPerCall(ctx, fixture, client, allMessageIDs, false); err != nil {
		t.Fatal(err)
	}
	observer.stop()
	if err := observer.failure(); err != nil {
		t.Fatalf("observe account reservation capacity: %v", err)
	}
	if peak := observer.maximum.Load(); peak != 4 {
		t.Fatalf("observed active model reservation peak=%d; want exactly the hard capacity 4", peak)
	}
	var settledCalls, inputTokens, outputTokens int64
	if err := fixture.pool.QueryRow(ctx, `SELECT count(*),COALESCE(sum(input_tokens),0),COALESCE(sum(output_tokens),0)
FROM model_call_ledger WHERE owner_id=$1 AND source='task' AND state='settled'`, fixture.owner.ID).
		Scan(&settledCalls, &inputTokens, &outputTokens); err != nil {
		t.Fatalf("read settled DSH call usage: %v", err)
	}
	routeTimes, err := t10AcceptedToRoutedMillis(ctx, fixture.pool, allMessageIDs)
	if err != nil {
		t.Fatalf("read accepted-to-routed measurements: %v", err)
	}
	t.Logf("isolated synthetic mixed load: capacity=4 reserve=1; routes=%d; active peak=%d; DSH settled calls=%d input_tokens=%d output_tokens=%d; accepted-to-routed p50=%.1fms p95=%.1fms",
		len(allMessageIDs), observer.maximum.Load(), settledCalls, inputTokens, outputTokens,
		t10NearestRank(routeTimes, .50), t10NearestRank(routeTimes, .95))
}

func t10TestCapacityOneMixedLoad(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	client := newT10MixedCapacityModelClient()
	fixture := newT10MixedCapacityFixture(t, ctx, 1, 0, client)
	observer := newT10CapacityObserver(fixture.pool, fixture.owner.ID)
	defer observer.stop()

	submission, err := fixture.tasks.Submit(ctx, fixture.principal, app.SubmitTaskCommand{
		ModelID: fixture.modelID, Objective: "Finish one short synthetic Task while route capacity is unavailable.",
		Budget:         task.Budget{ActiveSeconds: 90, ToolCalls: 2, ModelTokens: 20_000},
		IdempotencyKey: "t10-capacity-one-task",
	})
	if err != nil {
		t.Fatalf("submit capacity-one Task: %v", err)
	}
	claimed, found, err := fixture.store.ClaimNextTask(ctx, "t10-capacity-one-task", 10*time.Minute)
	if err != nil || !found || claimed.ID != submission.Task.ID {
		t.Fatalf("claim capacity-one Task: found=%t task=%q err=%v", found, claimed.ID, err)
	}
	node, script := f01NodeRuntimePaths(t)
	const supervisorID = "t10-capacity-one-supervisor"
	instances, runtimes, _ := newF01ConversationRuntime(t, fixture.store, node, script, supervisorID, bytes.Repeat([]byte{0x72}, 32))
	checkpoints, err := app.NewAgentCheckpointService(fixture.store, fixture.sealer)
	if err != nil {
		t.Fatalf("create capacity-one checkpoint service: %v", err)
	}
	executor, err := NewCloudDSHExecutor(CloudDSHExecutorOptions{
		SupervisorID: supervisorID, AccountRuntimes: runtimes, Instances: instances, Checkpoints: checkpoints,
		Models:           &t10TaskModelGateway{ModelGatewayService: fixture.gateway},
		ToolCapabilities: cloudDSHTestToolCapability{allowed: false}, SummarySealer: fixture.sealer,
		Completion: &parentSiblingCancelCompletion{store: fixture.store},
	})
	if err != nil {
		t.Fatalf("create capacity-one DSH executor: %v", err)
	}
	taskCtx, cancelTask := context.WithCancel(ctx)
	taskDone := make(chan error, 1)
	go func() { taskDone <- executor.ExecuteTask(taskCtx, claimed) }()
	taskFinished := false
	defer func() {
		client.releaseTaskCall()
		cancelTask()
		if taskFinished {
			return
		}
		select {
		case runErr := <-taskDone:
			taskFinished = true
			if runErr != nil && !errors.Is(runErr, context.Canceled) {
				t.Errorf("capacity-one Task stopped during cleanup: %v", runErr)
			}
		case <-time.After(15 * time.Second):
			t.Error("capacity-one Task did not stop during cleanup")
		}
	}()
	select {
	case <-client.taskStarted:
	case <-ctx.Done():
		t.Fatalf("capacity-one Task did not reach its synthetic provider: %v", ctx.Err())
	}
	if taskActive, allActive := t10ActiveReservations(t, ctx, fixture); taskActive != 1 || allActive != 1 {
		t.Fatalf("capacity-one Task reservation is task=%d all=%d; want one active Task call", taskActive, allActive)
	}

	message, err := fixture.acceptMessage(ctx, submission.Conversation.ID,
		"t10-capacity-one-route", "请处理一条合成路由消息", "")
	if err != nil {
		t.Fatalf("accept capacity-one route message: %v", err)
	}
	_, cancelRouteWorker, routeDone := t10StartRouteWorker(t, ctx, fixture, 1)
	defer func() {
		cancelRouteWorker()
		client.releaseRouteCalls()
		select {
		case runErr := <-routeDone:
			if !errors.Is(runErr, context.Canceled) {
				t.Errorf("capacity-one ConversationRouteWorker stopped during cleanup: %v", runErr)
			}
		case <-time.After(10 * time.Second):
			t.Error("capacity-one ConversationRouteWorker did not stop")
		}
	}()
	if err := t10Wait(ctx, func() (bool, error) {
		var state string
		var availableAfter time.Time
		err := fixture.pool.QueryRow(ctx, `SELECT state,available_after FROM conversation_message_routes WHERE message_id=$1`,
			message.ID).Scan(&state, &availableAfter)
		return err == nil && state == "pending" && availableAfter.After(time.Now().Add(500*time.Millisecond)), err
	}); err != nil {
		t.Fatalf("route did not truthfully wait behind the sole Task slot: %v", err)
	}
	if dispatches := client.routeDispatchSnapshot(); len(dispatches) != 0 {
		t.Fatalf("capacity-one route provider dispatches before Task release=%d; want zero and a durable waiter", len(dispatches))
	}

	client.releaseTaskCall()
	select {
	case runErr := <-taskDone:
		taskFinished = true
		if runErr != nil {
			t.Fatalf("capacity-one DSH Task did not finish after its model slot was released: %v", runErr)
		}
	case <-ctx.Done():
		t.Fatalf("capacity-one DSH Task did not finish: %v", ctx.Err())
	}
	if err := t10Wait(ctx, func() (bool, error) {
		var state string
		err := fixture.pool.QueryRow(ctx, `SELECT state FROM conversation_message_routes WHERE message_id=$1`, message.ID).Scan(&state)
		return err == nil && state == "routed", err
	}); err != nil {
		t.Fatalf("capacity-one waiting route did not resume after Task settlement: %v", err)
	}
	details, err := fixture.store.GetTask(ctx, claimed.ID, fixture.owner.ID)
	if err != nil || details.Task.Status != task.StatusCompleted {
		t.Fatalf("capacity-one Task status=%q err=%v", details.Task.Status, err)
	}
	if err := t10AssertOneProviderDispatchPerCall(ctx, fixture, client, []string{message.ID}, true); err != nil {
		t.Fatal(err)
	}
	observer.stop()
	if err := observer.failure(); err != nil {
		t.Fatalf("observe capacity-one account reservation: %v", err)
	}
	if peak := observer.maximum.Load(); peak != 1 {
		t.Fatalf("capacity-one observed reservation peak=%d; want exactly 1", peak)
	}
	t.Logf("isolated synthetic capacity-one branch: account_capacity=1 route_reserve=0; Task completed; route provider dispatches=%d only after Task settlement",
		len(client.routeDispatchSnapshot()))
}

func newT10MixedCapacityModelClient() *t10MixedCapacityModelClient {
	return &t10MixedCapacityModelClient{
		stopRouteStarted: make(chan string, 1), stopRouteRelease: make(chan struct{}),
		taskStarted: make(chan string, 16), taskRelease: make(chan struct{}),
		taskDispatches: make(map[string]int), routeDispatches: make(map[string]int),
	}
}

func (client *t10MixedCapacityModelClient) Complete(ctx context.Context, _ app.ModelRequest) (app.ModelResponse, error) {
	if routeCall, ok := ctx.Value(t10RouteModelCallContextKey{}).(t10RouteModelCallContext); ok {
		return client.completeRouteCall(ctx, routeCall)
	}
	call, ok := ctx.Value(t10TaskModelCallContextKey{}).(app.ModelCall)
	if !ok {
		return app.ModelResponse{}, errors.New("synthetic model received an unbound dispatch")
	}
	client.mu.Lock()
	client.taskDispatches[call.CallID]++
	client.mu.Unlock()
	if client.script != nil {
		return client.script.Complete(ctx, call)
	}
	select {
	case client.taskStarted <- call.CallID:
	case <-ctx.Done():
		return app.ModelResponse{}, ctx.Err()
	}
	select {
	case <-client.taskRelease:
		return app.ModelResponse{Text: "Synthetic Task finished after releasing its model slot.", StopReason: "stop",
			Usage: app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 3}}, nil
	case <-ctx.Done():
		return app.ModelResponse{}, ctx.Err()
	}
}

func (client *t10MixedCapacityModelClient) completeRouteCall(ctx context.Context,
	call t10RouteModelCallContext) (app.ModelResponse, error) {
	messageID := call.claim.Message.ID
	client.mu.Lock()
	client.routeDispatches[messageID]++
	client.mu.Unlock()
	if call.value.Content == "停止我指定的合成任务" {
		if call.value.ReferenceTaskID == "" {
			return app.ModelResponse{}, errors.New("synthetic stop route omitted its selected Task")
		}
		targetFound := false
		for _, candidate := range call.value.Candidates {
			if candidate.TaskID == call.value.ReferenceTaskID {
				targetFound = true
				break
			}
		}
		if !targetFound {
			return app.ModelResponse{}, errors.New("synthetic stop route did not receive its selected active Task")
		}
		if client.holdStopRoute.Swap(false) {
			select {
			case client.stopRouteStarted <- messageID:
			case <-ctx.Done():
				return app.ModelResponse{}, ctx.Err()
			}
			select {
			case <-client.stopRouteRelease:
			case <-ctx.Done():
				return app.ModelResponse{}, ctx.Err()
			}
		}
		output := fmt.Sprintf(`{"action":"stop","task_id":%q}`, call.value.ReferenceTaskID)
		return app.ModelResponse{Text: output, StopReason: "stop", Usage: app.ModelUsage{Known: true, InputTokens: 5, OutputTokens: 2}}, nil
	}
	return app.ModelResponse{Text: `{"action":"reply","reply":"Synthetic route reply settled."}`, StopReason: "stop",
		Usage: app.ModelUsage{Known: true, InputTokens: 5, OutputTokens: 2}}, nil
}

func (*t10MixedCapacityModelClient) Check(context.Context, app.ModelEndpoint) (app.ModelCapabilities, error) {
	return app.ModelCapabilities{Text: true, Tools: true}, nil
}

func (client *t10MixedCapacityModelClient) releaseRouteCalls() {
	client.releaseStopRouteCall()
}

func (client *t10MixedCapacityModelClient) releaseStopRouteCall() {
	client.stopRouteReleaseOnce.Do(func() { close(client.stopRouteRelease) })
}

func (client *t10MixedCapacityModelClient) releaseTaskCall() {
	client.taskReleaseOnce.Do(func() { close(client.taskRelease) })
}

func (client *t10MixedCapacityModelClient) routeDispatchSnapshot() map[string]int {
	client.mu.Lock()
	defer client.mu.Unlock()
	result := make(map[string]int, len(client.routeDispatches))
	for messageID, count := range client.routeDispatches {
		result[messageID] = count
	}
	return result
}

func (client *t10MixedCapacityModelClient) recordRouteError(stage string, err error) {
	if err == nil {
		return
	}
	client.mu.Lock()
	client.routeErrors = append(client.routeErrors, fmt.Sprintf("%s: %T %#v", stage, err, err))
	client.mu.Unlock()
}

func (client *t10MixedCapacityModelClient) routeErrorSnapshot() []string {
	client.mu.Lock()
	defer client.mu.Unlock()
	return append([]string(nil), client.routeErrors...)
}

func (client *t10MixedCapacityModelClient) taskDispatchSnapshot() map[string]int {
	client.mu.Lock()
	defer client.mu.Unlock()
	result := make(map[string]int, len(client.taskDispatches))
	for callID, count := range client.taskDispatches {
		result[callID] = count
	}
	return result
}

func (models *t10TaskModelGateway) Complete(ctx context.Context, call app.ModelCall) (app.ModelResponse, error) {
	ctx = context.WithValue(ctx, t10TaskModelCallContextKey{}, call)
	return models.ModelGatewayService.Complete(ctx, call)
}

func (models t10RouteModelGateway) ResolveConversationRouteModel(ctx context.Context,
	claim app.ConversationRouteClaim) (string, error) {
	modelID, err := models.gateway.ResolveConversationRouteModel(ctx, claim)
	models.client.recordRouteError("resolve model", err)
	return modelID, err
}

func (models t10RouteModelGateway) ResolveConversationRouteContextWindow(ctx context.Context,
	claim app.ConversationRouteClaim, modelID string) (int, bool, error) {
	window, known, err := models.gateway.ResolveConversationRouteContextWindow(ctx, claim, modelID)
	models.client.recordRouteError("resolve context window", err)
	return window, known, err
}

func (models t10RouteModelGateway) ClassifyConversationRoute(ctx context.Context, claim app.ConversationRouteClaim,
	value app.ConversationRouteContext) (app.ConversationRouteDecision, error) {
	ctx = context.WithValue(ctx, t10RouteModelCallContextKey{}, t10RouteModelCallContext{claim: claim, value: value})
	decision, err := models.gateway.ClassifyConversationRoute(ctx, claim, value)
	models.client.recordRouteError("classify", err)
	return decision, err
}

type t10TaskExecutionRecorder struct {
	executor *CloudDSHExecutor
	taskID   string
	started  chan struct{}
	finished chan error
}

func (recorder *t10TaskExecutionRecorder) ExecuteTask(ctx context.Context, value task.Task) error {
	if value.ID == recorder.taskID {
		select {
		case recorder.started <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	err := recorder.executor.ExecuteTask(ctx, value)
	if value.ID == recorder.taskID {
		recorder.finished <- err
	}
	return err
}

func newT10MixedCapacityFixture(t *testing.T, ctx context.Context, capacity, reserve int32,
	client *t10MixedCapacityModelClient) t10MixedCapacityFixture {
	t.Helper()
	store, pool := newF01TemporaryStore(t)
	owner := createF01User(t, ctx, store)
	if _, err := pool.Exec(ctx, `UPDATE owner_execution_controls SET state='enabled' WHERE owner_id=$1`, owner.ID); err != nil {
		t.Fatalf("enable synthetic owner Task execution: %v", err)
	}
	audit, err := app.NewAuditService(store)
	if err != nil {
		t.Fatalf("create synthetic audit service: %v", err)
	}
	credentials, err := app.NewCredentialService(store, store, store, audit, app.CredentialOptions{
		SessionTTL: time.Hour, TicketTTL: time.Minute, LoginLimit: 5, LoginWindow: time.Minute,
	}, f01DefaultHosts{})
	if err != nil {
		t.Fatalf("create synthetic credential service: %v", err)
	}
	principal, err := credentials.VerifySession(ctx, createF01Session(t, ctx, store, owner.ID))
	if err != nil || principal.Kind != identity.KindSession || principal.UserID != owner.ID {
		t.Fatalf("verify synthetic session: principal=%#v err=%v", principal, err)
	}
	sealer, err := app.NewSealer(bytes.Repeat([]byte{0x73}, 32))
	if err != nil {
		t.Fatalf("create synthetic model sealer: %v", err)
	}
	connections, err := app.NewModelConnectionService(store, sealer, client, []string{"models.example.test"})
	if err != nil {
		t.Fatalf("create synthetic model connection service: %v", err)
	}
	contextWindow, maxOutput := 32_768, 4_096
	connection, err := connections.Create(ctx, principal, app.ModelConnectionCommand{
		Name: "T10 isolated mixed capacity model", BaseURL: "https://models.example.test/v1",
		ModelName: "t10-synthetic-capacity-model", APIKey: "t10-synthetic-test-key",
		ContextWindowOverrideTokens: &contextWindow, ContextWindowOverridePresent: true,
		MaxOutputOverrideTokens: &maxOutput, MaxOutputOverridePresent: true,
	})
	if err != nil {
		t.Fatalf("create synthetic shared model account: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE model_connections SET owner_id=NULL,checked_at=clock_timestamp(),
capability_text=true,capability_tools=true,capability_vision=false,updated_at=clock_timestamp() WHERE id=$1`, connection.ID); err != nil {
		t.Fatalf("mark synthetic model account shared and verified: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO model_account_budgets(owner_id,token_limit,max_concurrent)
VALUES ($1,1000000,$2) ON CONFLICT (owner_id) DO UPDATE SET token_limit=EXCLUDED.token_limit,max_concurrent=EXCLUDED.max_concurrent`,
		owner.ID, capacity); err != nil {
		t.Fatalf("configure isolated shared model account capacity: %v", err)
	}
	gateway, err := app.NewModelGatewayService(store, connections, client)
	if err != nil {
		t.Fatalf("create synthetic model gateway: %v", err)
	}
	if err := gateway.SetModelResponseSealer(sealer); err != nil {
		t.Fatalf("configure model response sealer: %v", err)
	}
	if err := gateway.SetInteractiveModelCallReserve(reserve); err != nil {
		t.Fatalf("configure route reserve: %v", err)
	}
	tasks, err := app.NewTaskService(store, credentials, f01ConfiguredModels{})
	if err != nil {
		t.Fatalf("create synthetic Task service: %v", err)
	}
	conversations, err := app.NewConversationService(store, credentials)
	if err != nil {
		t.Fatalf("create synthetic conversation service: %v", err)
	}
	serviceInstanceID, err := store.ServiceInstanceID(ctx)
	if err != nil {
		t.Fatalf("read synthetic service instance: %v", err)
	}
	return t10MixedCapacityFixture{
		store: store, pool: pool, owner: owner, principal: principal, tasks: tasks, conversations: conversations,
		gateway: gateway, sealer: sealer, modelID: connection.ID, serviceInstanceID: serviceInstanceID, modelClient: client,
	}
}

func (fixture t10MixedCapacityFixture) acceptMessage(ctx context.Context, conversationID, key, content, referenceTaskID string) (
	message struct{ ID string }, err error) {
	accepted, _, err := fixture.tasks.AcceptConversationMessage(ctx, fixture.principal, conversationID, app.AcceptConversationMessageCommand{
		ServiceInstanceID: fixture.serviceInstanceID, ClientMessageID: key, IdempotencyKey: key,
		ReferenceTaskID: referenceTaskID, Content: content, ModelID: fixture.modelID,
		Budget: task.Budget{ActiveSeconds: 90, ToolCalls: 1, ModelTokens: 20_000},
	})
	if err != nil {
		return message, err
	}
	message.ID = accepted.ID
	return message, nil
}

func t10AcceptFifteenConcurrentRouteMessages(ctx context.Context, t *testing.T, fixture t10MixedCapacityFixture) ([]string, error) {
	t.Helper()
	conversationIDs := make([]string, 15)
	for index := range conversationIDs {
		conversation, _, err := fixture.conversations.Create(ctx, fixture.principal, app.CreateConversationCommand{
			Title: fmt.Sprintf("T10 synthetic route %02d", index+1), IdempotencyKey: fmt.Sprintf("t10-route-conversation-%02d", index+1),
			ServiceInstanceID: fixture.serviceInstanceID,
		})
		if err != nil {
			return nil, fmt.Errorf("create isolated route conversation %d: %w", index+1, err)
		}
		conversationIDs[index] = conversation.ID
	}
	type routeSubmission struct {
		conversationID string
		key            string
		content        string
		referenceTask  string
	}
	submissions := make([]routeSubmission, 15)
	for index, conversationID := range conversationIDs {
		submissions[index] = routeSubmission{
			conversationID: conversationID, key: fmt.Sprintf("t10-route-message-%02d", index+1),
			content: fmt.Sprintf("Synthetic independent route request %02d", index+1),
		}
	}
	type acceptedMessage struct {
		index int
		id    string
		err   error
	}
	results := make(chan acceptedMessage, len(submissions))
	for index, submission := range submissions {
		go func(index int, submission routeSubmission) {
			message, err := fixture.acceptMessage(ctx, submission.conversationID, submission.key,
				submission.content, submission.referenceTask)
			results <- acceptedMessage{index: index, id: message.ID, err: err}
		}(index, submission)
	}
	messageIDs := make([]string, len(conversationIDs))
	for range submissions {
		result := <-results
		if result.err != nil {
			return nil, fmt.Errorf("accept concurrent route message %d: %w", result.index+1, result.err)
		}
		messageIDs[result.index] = result.id
	}
	return messageIDs, nil
}

func t10StartRouteWorker(t *testing.T, ctx context.Context, fixture t10MixedCapacityFixture,
	maxConcurrent int) (*ConversationRouteWorker, context.CancelFunc, <-chan error) {
	t.Helper()
	routeWorker, err := NewConversationRouteWorker(ConversationRouteWorkerOptions{
		Queue: fixture.store, Actions: fixture.store, Models: t10RouteModelGateway{gateway: fixture.gateway, client: fixture.modelClient},
		WorkerID: "t10-mixed-capacity-route-worker", LeaseDuration: time.Minute,
		PollInterval: 5 * time.Millisecond, MaxConcurrent: maxConcurrent, Logger: zap.NewNop(),
	})
	if err != nil {
		t.Fatalf("create mixed capacity ConversationRouteWorker: %v", err)
	}
	workerCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- routeWorker.Run(workerCtx) }()
	return routeWorker, cancel, done
}

func t10ActiveReservations(t *testing.T, ctx context.Context, fixture t10MixedCapacityFixture) (taskActive, allActive int) {
	t.Helper()
	if err := fixture.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE source='task'),count(*)
FROM model_call_ledger WHERE owner_id=$1 AND state IN ('prepared','dispatched')`, fixture.owner.ID).
		Scan(&taskActive, &allActive); err != nil {
		t.Fatalf("read active mixed load reservations: %v", err)
	}
	return taskActive, allActive
}

func t10AssertOneProviderDispatchPerCall(ctx context.Context, fixture t10MixedCapacityFixture,
	client *t10MixedCapacityModelClient, routeMessageIDs []string, requireSettledTaskCalls bool) error {
	routeDispatches := client.routeDispatchSnapshot()
	if len(routeDispatches) != len(routeMessageIDs) {
		return fmt.Errorf("synthetic route provider dispatches=%d for %d messages", len(routeDispatches), len(routeMessageIDs))
	}
	for _, messageID := range routeMessageIDs {
		if routeDispatches[messageID] != 1 {
			return fmt.Errorf("route message provider dispatch count=%d; want exactly one", routeDispatches[messageID])
		}
		var calls, settled, distinctCallIDs int
		if err := fixture.pool.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE state='settled'),count(DISTINCT call_id)
FROM conversation_route_model_calls WHERE message_id=$1 AND phase='normal'`, messageID).
			Scan(&calls, &settled, &distinctCallIDs); err != nil {
			return fmt.Errorf("read route call receipts: %w", err)
		}
		if calls != 1 || settled != 1 || distinctCallIDs != 1 {
			return fmt.Errorf("route message has calls=%d settled=%d distinct_call_ids=%d; want one settled provider call", calls, settled, distinctCallIDs)
		}
	}
	taskDispatches := client.taskDispatchSnapshot()
	for callID, count := range taskDispatches {
		if callID == "" || count != 1 {
			return fmt.Errorf("Task model call %q was dispatched %d times or has no call_id", callID, count)
		}
	}
	var ledgerCalls, settledLedgerCalls int
	if err := fixture.pool.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE state='settled')
FROM model_call_ledger WHERE owner_id=$1 AND source='route'`, fixture.owner.ID).Scan(&ledgerCalls, &settledLedgerCalls); err != nil {
		return fmt.Errorf("read route model-call ledger: %w", err)
	}
	if ledgerCalls != len(routeMessageIDs) || settledLedgerCalls != len(routeMessageIDs) {
		return fmt.Errorf("route ledger has calls=%d settled=%d for %d messages", ledgerCalls, settledLedgerCalls, len(routeMessageIDs))
	}
	var routeCalls, distinctRouteCallIDs int
	if err := fixture.pool.QueryRow(ctx, `SELECT count(*),count(DISTINCT call_id) FROM conversation_route_model_calls
WHERE message_id=ANY($1::text[]) AND phase='normal'`, routeMessageIDs).Scan(&routeCalls, &distinctRouteCallIDs); err != nil {
		return fmt.Errorf("read distinct route call IDs: %w", err)
	}
	if routeCalls != len(routeMessageIDs) || distinctRouteCallIDs != routeCalls {
		return fmt.Errorf("route call rows=%d distinct_call_ids=%d for %d messages", routeCalls, distinctRouteCallIDs, len(routeMessageIDs))
	}
	var taskLedgerCalls, settledTaskCalls, distinctTaskCallIDs int
	if err := fixture.pool.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE state='settled'),count(DISTINCT call_id)
FROM model_call_ledger WHERE owner_id=$1 AND source='task'`, fixture.owner.ID).
		Scan(&taskLedgerCalls, &settledTaskCalls, &distinctTaskCallIDs); err != nil {
		return fmt.Errorf("read Task call IDs: %w", err)
	}
	if taskLedgerCalls != len(taskDispatches) || distinctTaskCallIDs != taskLedgerCalls {
		return fmt.Errorf("Task ledger rows=%d fake provider call IDs=%d distinct_call_ids=%d",
			taskLedgerCalls, len(taskDispatches), distinctTaskCallIDs)
	}
	if requireSettledTaskCalls && settledTaskCalls != taskLedgerCalls {
		return fmt.Errorf("settled Task calls=%d of %d; all must settle in this branch", settledTaskCalls, taskLedgerCalls)
	}
	return nil
}

func t10AcceptedToRoutedMillis(ctx context.Context, pool *pgxpool.Pool, messageIDs []string) ([]float64, error) {
	rows, err := pool.Query(ctx, `SELECT EXTRACT(EPOCH FROM (r.updated_at-m.created_at))*1000
FROM conversation_messages m JOIN conversation_message_routes r ON r.message_id=m.id
WHERE m.id=ANY($1::text[]) AND r.state='routed'`, messageIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make([]float64, 0, len(messageIDs))
	for rows.Next() {
		var milliseconds float64
		if err := rows.Scan(&milliseconds); err != nil {
			return nil, err
		}
		values = append(values, milliseconds)
	}
	return values, rows.Err()
}

func t10NearestRank(values []float64, percentile float64) float64 {
	if len(values) == 0 {
		return 0
	}
	ordered := append([]float64(nil), values...)
	sort.Float64s(ordered)
	index := max(0, int(math.Ceil(percentile*float64(len(ordered))))-1)
	return ordered[index]
}

func t10Wait(ctx context.Context, predicate func() (bool, error)) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		done, err := predicate()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

type t10CapacityObserver struct {
	pool    *pgxpool.Pool
	ownerID string
	maximum atomic.Int64
	stopCh  chan struct{}
	done    chan struct{}
	once    sync.Once
	err     chan error
}

func newT10CapacityObserver(pool *pgxpool.Pool, ownerID string) *t10CapacityObserver {
	observer := &t10CapacityObserver{
		pool: pool, ownerID: ownerID, stopCh: make(chan struct{}), done: make(chan struct{}), err: make(chan error, 1),
	}
	go observer.run()
	return observer
}

func (observer *t10CapacityObserver) run() {
	defer close(observer.done)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-observer.stopCh:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			var active int64
			err := observer.pool.QueryRow(ctx, `SELECT count(*) FROM model_call_ledger
WHERE owner_id=$1 AND state IN ('prepared','dispatched')`, observer.ownerID).Scan(&active)
			cancel()
			if err != nil {
				select {
				case observer.err <- err:
				default:
				}
				return
			}
			for previous := observer.maximum.Load(); active > previous; previous = observer.maximum.Load() {
				if observer.maximum.CompareAndSwap(previous, active) {
					break
				}
			}
		}
	}
}

func (observer *t10CapacityObserver) stop() {
	observer.once.Do(func() { close(observer.stopCh) })
	<-observer.done
}

func (observer *t10CapacityObserver) failure() error {
	select {
	case err := <-observer.err:
		return err
	default:
		return nil
	}
}
