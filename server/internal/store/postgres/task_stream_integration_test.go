package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/host"
	"morde/server/internal/domain/personal"
	"morde/server/internal/domain/task"
)

type cloudDSHStreamFixture struct {
	route          routeActionsTestFixture
	task           task.Task
	delta          app.CloudDSHTextDelta
	agentFence     app.AgentInstanceFence
	instanceID     string
	conversationID string
}

func TestCloudDSHStreamRechecksSharedHostGrantWithoutRequiringHostOnline(t *testing.T) {
	f := newCloudDSHStreamFixture(t)
	ctx := context.Background()
	hostOwner := createPreRetirementTestUser(t, f.route.store, 4, 2000, 4096)
	computer := createRunningControlHost(t, ctx, f.route.store, hostOwner.ID, host.ControlAI, 0)
	computer = setAgentTestHostRuntime(t, f.route.store, computer, "stream-shared-host")
	grant := host.Member{HostID: computer.ID, OwnerID: hostOwner.ID, UserID: f.task.InitiatorID,
		Permissions: []host.Permission{host.PermissionDesktopControl}}
	if _, err := f.route.store.UpsertHostMember(ctx, grant); err != nil {
		t.Fatal(err)
	}
	// Model a Host selected after the Agent was started, using the same grant
	// capture as the production one-way binding transaction.
	if err := f.route.store.WithTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE tasks SET host_id=$2 WHERE id=$1`, f.task.ID, computer.ID); err != nil {
			return err
		}
		target, err := lockAgentHostTarget(ctx, tx, f.task.ID, f.task.OwnerID)
		if err != nil {
			return err
		}
		hostFence, err := captureAgentHostFence(ctx, tx, agentTaskLock{HostID: computer.ID, InitiatorID: f.task.InitiatorID}, target)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE task_agent_instances SET host_id=$3,host_owner_id=$4,host_actor_id=$5,
host_permission=$6,host_authorization_kind=$7,host_runtime_generation=$8,host_runtime_instance_id=$9,
host_control_version=$10,host_grant_fingerprint=$11 WHERE task_id=$1 AND agent_generation=$2`,
			f.task.ID, f.delta.Fence.AgentGeneration, hostFence.HostID, hostFence.OwnerID, hostFence.ActorID,
			hostFence.Permission, hostFence.AuthorizationKind, hostFence.RuntimeGeneration, hostFence.RuntimeInstanceID,
			hostFence.ControlVersion, hostFence.GrantFingerprint)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE hosts SET state='stopped' WHERE id=$1`, computer.ID); err != nil {
		t.Fatal(err)
	}
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta); err != nil || !appended {
		t.Fatalf("offline Host incorrectly blocked an authorized text delta: appended=%t err=%v", appended, err)
	}
	if err := f.route.store.RevokeHostMember(ctx, computer.ID, hostOwner.ID, f.task.InitiatorID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.route.store.UpsertHostMember(ctx, grant); err != nil {
		t.Fatal(err)
	}
	continued := f.delta
	continued.Text = "untrusted after regrant"
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, continued); err == nil || appended {
		t.Fatalf("regranted Host resumed an old stream: appended=%t err=%v", appended, err)
	}
	var content string
	if err := f.route.store.pool.QueryRow(ctx, `SELECT content FROM conversation_messages WHERE id=$1`, f.delta.MessageID).
		Scan(&content); err != nil || content != f.delta.Text {
		t.Fatalf("rejected stream changed the previously visible fragment: %q err=%v", content, err)
	}
}

func newCloudDSHStreamFixture(t *testing.T) cloudDSHStreamFixture {
	t.Helper()
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	initial := f.receive(t, "stream-original-message", "Explain this topic", app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, initial)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = "p1234567"
	if err := f.store.ApplyConversationRoute(ctx, initial, snapshot, app.ConversationRouteDecision{Action: app.ConversationRouteNew}); err != nil {
		t.Fatal(err)
	}
	claimed, found, err := f.store.ClaimNextTask(ctx, "stream-test-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim streaming task: found=%t err=%v", found, err)
	}
	key := make([]byte, 32)
	key[0] = 1
	authenticator, err := app.NewAgentStopAuthenticator("stream-test-supervisor", key)
	if err != nil {
		t.Fatal(err)
	}
	instances, err := app.NewAgentInstanceService(f.store, authenticator)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 32)
	nonce[0] = 1
	lease, _, err := instances.Start(ctx, app.AgentInstanceStart{Fence: app.AgentInstanceFence{
		TaskID: claimed.ID, OwnerID: claimed.OwnerID, InitiatorID: claimed.InitiatorID, AgentInstanceID: "stream_agent",
		AgentSessionID: "stream_session", SupervisorID: "stream-test-supervisor", LeaseOwner: claimed.Lease.Owner,
		LeaseVersion: claimed.Lease.Version, AuthorizationVersion: claimed.Authorization.Version, EngineVersion: "0.2.0-rc.2", ProfileVersion: "v1",
	}, SupervisorNonce: nonce, LeaseDuration: app.MaxAgentLease})
	if err != nil {
		t.Fatal(err)
	}
	checkpointFence := app.AgentCheckpointFence{TaskID: claimed.ID, OwnerID: claimed.OwnerID, InitiatorID: claimed.InitiatorID,
		AgentInstanceID: lease.Fence.AgentInstanceID, AgentGeneration: lease.Fence.AgentGeneration, AgentSessionID: lease.Fence.AgentSessionID,
		AuthorizationVersion: lease.Fence.AuthorizationVersion, LeaseOwner: lease.Fence.LeaseOwner, LeaseVersion: lease.Fence.LeaseVersion,
		EngineVersion: lease.Fence.EngineVersion, ProfileVersion: lease.Fence.ProfileVersion}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	checkpoints, err := app.NewAgentCheckpointService(f.store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"header": map[string]any{"id": lease.Fence.AgentSessionID}, "from_seq": 0, "events": []any{
		map[string]any{"seq": 0, "type": "user/message", "data": map[string]any{"id": initial.Message.ID, "role": "user",
			"content": []any{map[string]string{"type": "text", "text": initial.Message.Content}}}},
		map[string]any{"seq": 1, "type": "turn/start", "data": map[string]any{"turn": 1}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(payload)
	if _, err := checkpoints.Save(ctx, app.AgentCheckpointCommand{Fence: checkpointFence, From: 0, Through: 1, Digest: digest[:], Payload: payload}); err != nil {
		t.Fatal(err)
	}
	modelFence := app.ModelTaskFence{TaskID: claimed.ID, OwnerID: claimed.OwnerID, InitiatorID: claimed.InitiatorID,
		AgentInstanceID: lease.Fence.AgentInstanceID, AgentGeneration: lease.Fence.AgentGeneration,
		AgentSessionID: lease.Fence.AgentSessionID, AgentRootSessionID: lease.Fence.AgentSessionID,
		LeaseOwner: lease.Fence.LeaseOwner, LeaseVersion: lease.Fence.LeaseVersion, AuthorizationVersion: lease.Fence.AuthorizationVersion,
		ThroughSequence: 1, EngineVersion: lease.Fence.EngineVersion, ProfileVersion: lease.Fence.ProfileVersion}
	callID, err := app.DSHModelCallID(claimed.ID, lease.Fence.AgentSessionID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO model_call_ledger
(owner_id,source,call_id,request_digest,model_id,provider_model,task_id,reserved_tokens,state,personal_model)
VALUES ($1,'task',$2,$3,'p1234567','test',$4,100,'dispatched',true)`, claimed.InitiatorID, callID, make([]byte, 32), claimed.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO model_text_streaming_dispatches
(owner_id,source,call_id,task_id,task_owner_id,initiator_id,model_id,connection_version,task_revision,
 agent_instance_id,agent_generation,agent_session_id,agent_root_session_id,lease_owner,lease_version,authorization_version,through_sequence,engine_version,profile_version)
SELECT $1,'task',$2,$3,$4,$1,'p1234567',updated_at,0,$5,$6,$7,$7,$8,$9,$10,1,$11,$12 FROM model_connections WHERE id='p1234567'`,
		claimed.InitiatorID, callID, claimed.ID, claimed.OwnerID, lease.Fence.AgentInstanceID, lease.Fence.AgentGeneration,
		lease.Fence.AgentSessionID, lease.Fence.LeaseOwner, lease.Fence.LeaseVersion, lease.Fence.AuthorizationVersion,
		lease.Fence.EngineVersion, lease.Fence.ProfileVersion); err != nil {
		t.Fatal(err)
	}
	return cloudDSHStreamFixture{route: f, task: claimed, instanceID: f.instanceID, conversationID: f.conversation.ID,
		agentFence: lease.Fence, delta: app.CloudDSHTextDelta{Fence: modelFence, CallID: callID, MessageID: mustID(t, domain.NewMessageID),
			TurnID: mustID(t, domain.NewStepID), Text: "Hello "}}
}

func TestCloudDSHStreamReusesVisibleMessageForFinalResult(t *testing.T) {
	f := newCloudDSHStreamFixture(t)
	ctx := context.Background()
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta); err != nil || !appended {
		t.Fatalf("first stream delta: appended=%t err=%v", appended, err)
	}
	var firstSequence int64
	var firstStatus, firstContent string
	if err := f.route.store.pool.QueryRow(ctx, `SELECT sequence,output_status,content FROM conversation_messages WHERE id=$1`, f.delta.MessageID).
		Scan(&firstSequence, &firstStatus, &firstContent); err != nil || firstStatus != "streaming" || firstContent != f.delta.Text {
		t.Fatalf("first visible message: sequence=%d status=%s content=%q err=%v", firstSequence, firstStatus, firstContent, err)
	}
	// A later independent message may arrive after streaming became visible.
	// The established stream keeps its identity and is not merged retroactively.
	later := f.route.receive(t, "stream-later-message", "Another task", app.ConversationRoutingInput{})
	if later.Message.Sequence <= firstSequence {
		t.Fatalf("stream did not retain its order: stream=%d later=%d", firstSequence, later.Message.Sequence)
	}
	before, err := f.route.store.LoadConversationRouteSnapshot(ctx, later)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range before.Context.History {
		if item.MessageID == f.delta.MessageID {
			t.Fatal("an unfinished stream entered route model history")
		}
	}
	second := f.delta
	second.Text = "world"
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, second); err != nil || !appended {
		t.Fatalf("continued visible stream: appended=%t err=%v", appended, err)
	}
	step := task.Step{ID: f.delta.TurnID, TaskID: f.task.ID, Sequence: 2, Kind: "result", Status: task.StepSucceeded, Title: "Result"}
	if _, err := f.route.store.CommitTaskProgress(ctx, app.TaskProgress{TaskID: f.task.ID, LeaseOwner: f.task.Lease.Owner,
		LeaseVersion: f.task.Lease.Version, Status: task.StatusCompleted, CurrentStep: step.ID, Result: "Hello world",
		Steps: []task.Step{step}, PublishResultMessage: true, Event: task.Event{Type: "task.result", Payload: []byte(`{"result":"Hello world"}`)}}); err != nil {
		t.Fatal(err)
	}
	var messageID, status, content string
	if err := f.route.store.pool.QueryRow(ctx, `SELECT message_id,status,content FROM task_assistant_message_snapshots WHERE task_id=$1`, f.task.ID).
		Scan(&messageID, &status, &content); err != nil || messageID != f.delta.MessageID || status != "completed" || content != "Hello world" {
		t.Fatalf("final stream identity changed: message=%s status=%s content=%q err=%v", messageID, status, content, err)
	}
	var finalSequence, revision, eventSequence int64
	if err := f.route.store.pool.QueryRow(ctx, `SELECT sequence,output_status,content,output_task_revision,output_result_event_sequence
FROM conversation_messages WHERE task_id=$1 AND role='assistant' AND id=$2`, f.task.ID, f.delta.MessageID).
		Scan(&finalSequence, &status, &content, &revision, &eventSequence); err != nil || finalSequence != firstSequence || status != "completed" || content != "Hello world" || revision != 0 || eventSequence < 1 {
		t.Fatalf("final stream row: sequence=%d status=%s content=%q revision=%d event=%d err=%v", finalSequence, status, content, revision, eventSequence, err)
	}
	page, err := f.route.store.ListMessages(ctx, f.task.OwnerID, f.conversationID, app.PageRequest{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var listed *conversation.Message
	for i := range page.Items {
		if page.Items[i].ID == f.delta.MessageID {
			listed = &page.Items[i]
		}
	}
	if listed == nil || listed.OutputStatus != conversation.OutputCompleted || listed.OutputTaskRevision == nil || *listed.OutputTaskRevision != 0 ||
		listed.OutputResultEventSequence == nil || *listed.OutputResultEventSequence != eventSequence || listed.Sequence != firstSequence {
		t.Fatalf("list lost stream projection: %+v", listed)
	}
	// Later revisions may replace the current snapshot; the original completed
	// message remains valid only through its own matching result-event evidence.
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE task_assistant_message_snapshots SET message_id=$2,status='interrupted',message_sequence=NULL,result_event_sequence=NULL
WHERE task_id=$1`, f.task.ID, mustID(t, domain.NewMessageID)); err != nil {
		t.Fatal(err)
	}
	after, err := f.route.store.LoadConversationRouteSnapshot(ctx, later)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range after.Context.History {
		found = found || item.MessageID == f.delta.MessageID
	}
	if !found {
		t.Fatal("completed stream was lost when the current snapshot changed")
	}
	if err := f.route.store.WithTx(ctx, func(tx pgx.Tx) error {
		history, err := readTaskConversationContextMessages(ctx, tx, f.task.OwnerID, f.conversationID, later.Message.Sequence-1, nil, true)
		if err != nil {
			return err
		}
		for _, item := range history {
			if item.ID == f.delta.MessageID {
				return nil
			}
		}
		t.Error("completed stream was lost from Task context")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, tamper := range []struct {
		name, query string
	}{
		{"content", `UPDATE conversation_messages SET content='changed after completion' WHERE id=$1`},
		{"event type", `UPDATE task_events SET event_type='task.step' WHERE task_id=$1 AND sequence=$2`},
	} {
		t.Run(tamper.name, func(t *testing.T) {
			if tamper.name == "content" {
				if _, err := f.route.store.pool.Exec(ctx, tamper.query, f.delta.MessageID); err != nil {
					t.Fatal(err)
				}
				defer func() {
					_, _ = f.route.store.pool.Exec(ctx, `UPDATE conversation_messages SET content='Hello world' WHERE id=$1`, f.delta.MessageID)
				}()
			} else {
				if _, err := f.route.store.pool.Exec(ctx, tamper.query, f.task.ID, eventSequence); err != nil {
					t.Fatal(err)
				}
				defer func() {
					_, _ = f.route.store.pool.Exec(ctx, `UPDATE task_events SET event_type='task.result' WHERE task_id=$1 AND sequence=$2`, f.task.ID, eventSequence)
				}()
			}
			snapshot, err := f.route.store.LoadConversationRouteSnapshot(ctx, later)
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range snapshot.Context.History {
				if item.MessageID == f.delta.MessageID {
					t.Fatal("changed result was admitted to route history")
				}
			}
			err = f.route.store.WithTx(ctx, func(tx pgx.Tx) error {
				history, err := readTaskConversationContextMessages(ctx, tx, f.task.OwnerID, f.conversationID,
					later.Message.Sequence-1, nil, true, f.route.store.operationResultSealer.Load())
				if err != nil {
					return err
				}
				for _, item := range history {
					if item.ID == f.delta.MessageID {
						t.Error("changed result was admitted to Task history")
					}
				}
				return nil
			})
			if tamper.name == "content" {
				// A projection whose authenticated digest no longer matches is
				// omitted from history; it need not fail the entire snapshot read.
				if err != nil {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE task_events SET task_revision=1 WHERE task_id=$1 AND sequence=$2`, f.task.ID, eventSequence); err == nil {
		t.Fatal("completed output allowed its result revision to change")
	}
}

func TestCloudDSHStreamPersistsLargeReplyAsBoundedDeltas(t *testing.T) {
	f := newCloudDSHStreamFixture(t)
	ctx := context.Background()
	first := f.delta
	first.Text = "x"
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, first); err != nil || !appended {
		t.Fatalf("start large reply stream: appended=%t err=%v", appended, err)
	}
	second := first
	second.Text = strings.Repeat("y", app.MaxAssistantMessageBytes)
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, second); err != nil || !appended {
		t.Fatalf("append bounded large reply delta: appended=%t err=%v", appended, err)
	}
	var content, snapshot string
	if err := f.route.store.pool.QueryRow(ctx, `SELECT content FROM conversation_messages WHERE id=$1`, first.MessageID).Scan(&content); err != nil {
		t.Fatal(err)
	}
	if err := f.route.store.pool.QueryRow(ctx, `SELECT content FROM task_assistant_message_snapshots WHERE task_id=$1`, f.task.ID).Scan(&snapshot); err != nil {
		t.Fatal(err)
	}
	want := first.Text + second.Text
	if len(want) <= app.MaxAssistantMessageBytes || len(content) != len(want) || content != want || snapshot != want {
		t.Fatalf("durable stream content mismatch: want bytes=%d conversation=%d snapshot=%d", len(want), len(content), len(snapshot))
	}
	stopLeaseRenewal := keepCloudDSHStreamLeasesAlive(t, ctx, f)
	defer stopLeaseRenewal()
	nearLimit := strings.Repeat("z", app.MaxAssistantReplyBytes-1)
	var currentRevision int64
	if err := f.route.store.pool.QueryRow(ctx, `SELECT current_revision FROM tasks WHERE id=$1`, f.task.ID).Scan(&currentRevision); err != nil {
		t.Fatal(err)
	}
	messageIdentity := taskAssistantOutputIdentity(taskAssistantOutputKindMessage, f.task.OwnerID, f.task.ID,
		f.conversationID, first.MessageID, "", currentRevision)
	messageRecord, err := f.route.store.sealTaskAssistantOutput(messageIdentity, nearLimit)
	if err != nil {
		t.Fatal(err)
	}
	snapshotIdentity := taskAssistantOutputIdentity(taskAssistantOutputKindSnapshot, f.task.OwnerID, f.task.ID,
		f.conversationID, first.MessageID, first.TurnID, currentRevision)
	snapshotRecord, err := f.route.store.sealTaskAssistantOutput(snapshotIdentity, nearLimit)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.route.store.WithTx(ctx, func(tx pgx.Tx) error {
		if err := f.route.store.saveTaskAssistantOutput(ctx, tx, messageIdentity, messageRecord); err != nil {
			return err
		}
		if err := f.route.store.saveTaskAssistantOutput(ctx, tx, snapshotIdentity, snapshotRecord); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE conversation_messages SET content=$2 WHERE id=$1`, first.MessageID, messageRecord.Projection); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE task_assistant_message_snapshots SET content=$2 WHERE task_id=$1`, f.task.ID, snapshotRecord.Projection)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var eventCountBefore int
	if err := f.route.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_events WHERE task_id=$1`, f.task.ID).Scan(&eventCountBefore); err != nil {
		t.Fatal(err)
	}
	stopLeaseRenewal()
	// The near-limit payload and its two protected copies can take longer under
	// -race than the short Agent lease. Keep both leases alive as a live Worker
	// would; lease expiry is not the behavior this test covers.
	if _, err := f.route.store.RenewTaskLease(ctx, f.task.ID, f.task.Lease.Owner, f.task.Lease.Version, 10*time.Minute); err != nil {
		t.Fatalf("renew Task lease before overflow check: %v", err)
	}
	if _, err := f.route.store.RenewAgentInstance(ctx, f.agentFence, app.MaxAgentLease); err != nil {
		t.Fatalf("renew Agent lease before overflow check: %v", err)
	}
	overflow := first
	overflow.Text = "yy"
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, overflow); appended || domain.CodeOf(err) != domain.CodeInvalidArgument {
		t.Fatalf("reply overflow was not rejected before persistence: appended=%t err=%v", appended, err)
	}
	var conversationBytes, snapshotBytes int
	if err := f.route.store.pool.QueryRow(ctx, `SELECT octet_length(content) FROM conversation_messages WHERE id=$1`, first.MessageID).Scan(&conversationBytes); err != nil {
		t.Fatal(err)
	}
	if err := f.route.store.pool.QueryRow(ctx, `SELECT octet_length(content) FROM task_assistant_message_snapshots WHERE task_id=$1`, f.task.ID).Scan(&snapshotBytes); err != nil {
		t.Fatal(err)
	}
	if conversationBytes != app.MaxAssistantReplyBytes-1 || snapshotBytes != app.MaxAssistantReplyBytes-1 {
		t.Fatalf("overflow changed durable content: conversation=%d snapshot=%d", conversationBytes, snapshotBytes)
	}
	var eventCountAfter int
	if err := f.route.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_events WHERE task_id=$1`, f.task.ID).Scan(&eventCountAfter); err != nil {
		t.Fatal(err)
	}
	if eventCountAfter != eventCountBefore {
		t.Fatalf("overflow created a task event: before=%d after=%d", eventCountBefore, eventCountAfter)
	}
}

func keepCloudDSHStreamLeasesAlive(t *testing.T, ctx context.Context, f cloudDSHStreamFixture) func() {
	t.Helper()
	stop := make(chan struct{})
	done := make(chan struct{})
	errs := make(chan error, 1)
	var stopOnce sync.Once
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if _, err := f.route.store.RenewTaskLease(ctx, f.task.ID, f.task.Lease.Owner, f.task.Lease.Version, 10*time.Minute); err != nil {
					select {
					case errs <- err:
					default:
					}
					return
				}
				if _, err := f.route.store.RenewAgentInstance(ctx, f.agentFence, app.MaxAgentLease); err != nil {
					select {
					case errs <- err:
					default:
					}
					return
				}
			}
		}
	}()
	return func() {
		stopOnce.Do(func() {
			close(stop)
			<-done
			select {
			case err := <-errs:
				t.Errorf("Cloud DSH stream test lease renewal failed: %v", err)
			default:
			}
		})
	}
}

func TestContinueGenerationPersistsNewAssistantVariantWithoutChangingInterruptedVersion(t *testing.T) {
	f := newCloudDSHStreamFixture(t)
	ctx := context.Background()
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta); err != nil || !appended {
		t.Fatalf("initial assistant stream: appended=%t err=%v", appended, err)
	}
	var inputMessageID string
	if err := f.route.store.pool.QueryRow(ctx, `SELECT id FROM conversation_messages
WHERE task_id=$1 AND role='user' ORDER BY sequence LIMIT 1`, f.task.ID).Scan(&inputMessageID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE conversation_messages SET output_status='interrupted'
WHERE id=$1 AND task_id=$2 AND output_status='streaming'`, f.delta.MessageID, f.task.ID); err != nil {
		t.Fatalf("interrupt original assistant message: %v", err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE task_assistant_message_snapshots SET status='interrupted'
WHERE task_id=$1 AND message_id=$2 AND status='streaming'`, f.task.ID, f.delta.MessageID); err != nil {
		t.Fatalf("interrupt original assistant output: %v", err)
	}
	operationID := seedUnknownContinuationVariant(t, f, f.delta.MessageID, inputMessageID, "continue-stream-001")

	continued := f.delta
	continued.MessageID = mustID(t, domain.NewMessageID)
	continued.TurnID = mustID(t, domain.NewStepID)
	continued.Text = "Continued partial"
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, continued); err != nil || !appended {
		t.Fatalf("continued assistant stream: appended=%t err=%v", appended, err)
	}
	var oldContent, oldStatus, newContent, newStatus, newOperationID string
	var oldVersion, newVersion int64
	if err := f.route.store.pool.QueryRow(ctx, `SELECT content,output_status,variant_version FROM conversation_messages
WHERE id=$1`, f.delta.MessageID).Scan(&oldContent, &oldStatus, &oldVersion); err != nil {
		t.Fatal(err)
	}
	if err := f.route.store.pool.QueryRow(ctx, `SELECT content,output_status,variant_version,variant_operation_id
FROM conversation_messages WHERE id=$1`, continued.MessageID).Scan(&newContent, &newStatus, &newVersion, &newOperationID); err != nil {
		t.Fatal(err)
	}
	if oldContent != f.delta.Text || oldStatus != "interrupted" || oldVersion != 1 ||
		newContent != continued.Text || newStatus != "streaming" || newVersion != 2 || newOperationID != operationID {
		t.Fatalf("continuation projection changed the previous assistant version: old=%q/%s/v%d new=%q/%s/v%d/op=%s",
			oldContent, oldStatus, oldVersion, newContent, newStatus, newVersion, newOperationID)
	}

	step := task.Step{ID: continued.TurnID, TaskID: f.task.ID, Sequence: 2, Kind: "result", Status: task.StepSucceeded, Title: "Result"}
	result := "Continued partial answer"
	if _, err := f.route.store.CommitTaskProgress(ctx, app.TaskProgress{TaskID: f.task.ID, LeaseOwner: f.task.Lease.Owner,
		LeaseVersion: f.task.Lease.Version, Status: task.StatusCompleted, CurrentStep: step.ID, Result: result,
		Steps: []task.Step{step}, PublishResultMessage: true,
		Event: task.Event{Type: "task.result", Payload: []byte(`{"result":"Continued partial answer"}`)}}); err != nil {
		t.Fatalf("complete continuation: %v", err)
	}
	var finalMessageID, variantState string
	if err := f.route.store.pool.QueryRow(ctx, `SELECT assistant_message_id,state FROM conversation_message_variants WHERE operation_id=$1`, operationID).
		Scan(&finalMessageID, &variantState); err != nil {
		t.Fatal(err)
	}
	if finalMessageID != continued.MessageID || variantState != "completed" {
		t.Fatalf("completed continuation points to a different assistant version: message=%s state=%s", finalMessageID, variantState)
	}
	var finalContent, finalStatus string
	if err := f.route.store.pool.QueryRow(ctx, `SELECT content,output_status FROM conversation_messages WHERE id=$1`, continued.MessageID).
		Scan(&finalContent, &finalStatus); err != nil || finalContent != result || finalStatus != "completed" {
		t.Fatalf("continued assistant version did not complete in place: content=%q status=%s err=%v", finalContent, finalStatus, err)
	}
	page, err := f.route.store.ListMessages(ctx, f.task.OwnerID, f.conversationID, app.PageRequest{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var oldListed, newListed bool
	for _, message := range page.Items {
		if message.ID == f.delta.MessageID {
			oldListed = message.VariantGroupID == inputMessageID && message.VariantVersion == 1 && message.VariantAction == "original"
		}
		if message.ID == continued.MessageID {
			newListed = message.VariantGroupID == inputMessageID && message.VariantVersion == 2 && message.VariantAction == "continue_generation"
		}
	}
	if !oldListed || !newListed {
		t.Fatalf("message list lost immutable continuation projections: old=%t new=%t messages=%+v", oldListed, newListed, page.Items)
	}
}

func TestContinueGenerationWithoutNewStreamCreatesNewAssistantVersion(t *testing.T) {
	f := newCloudDSHStreamFixture(t)
	ctx := context.Background()
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta); err != nil || !appended {
		t.Fatalf("initial assistant stream: appended=%t err=%v", appended, err)
	}
	var inputMessageID string
	if err := f.route.store.pool.QueryRow(ctx, `SELECT id FROM conversation_messages
WHERE task_id=$1 AND role='user' ORDER BY sequence LIMIT 1`, f.task.ID).Scan(&inputMessageID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE conversation_messages SET output_status='interrupted'
WHERE id=$1 AND task_id=$2 AND output_status='streaming'`, f.delta.MessageID, f.task.ID); err != nil {
		t.Fatalf("interrupt original assistant message: %v", err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE task_assistant_message_snapshots SET status='interrupted'
WHERE task_id=$1 AND message_id=$2 AND status='streaming'`, f.task.ID, f.delta.MessageID); err != nil {
		t.Fatalf("interrupt original assistant output: %v", err)
	}
	operationID := seedUnknownContinuationVariant(t, f, f.delta.MessageID, inputMessageID, "continue-final-only-001")

	result := "Hello again after continue"
	step := task.Step{ID: f.delta.TurnID, TaskID: f.task.ID, Sequence: 2, Kind: "result", Status: task.StepSucceeded, Title: "Result"}
	if _, err := f.route.store.CommitTaskProgress(ctx, app.TaskProgress{TaskID: f.task.ID, LeaseOwner: f.task.Lease.Owner,
		LeaseVersion: f.task.Lease.Version, Status: task.StatusCompleted, CurrentStep: step.ID, Result: result,
		Steps: []task.Step{step}, PublishResultMessage: true,
		Event: task.Event{Type: "task.result", Payload: []byte(`{"result":"Hello again after continue"}`)}}); err != nil {
		t.Fatalf("complete final-only continuation: %v", err)
	}
	var finalMessageID, variantState string
	if err := f.route.store.pool.QueryRow(ctx, `SELECT assistant_message_id,state FROM conversation_message_variants WHERE operation_id=$1`, operationID).
		Scan(&finalMessageID, &variantState); err != nil {
		t.Fatal(err)
	}
	if finalMessageID == f.delta.MessageID || variantState != "completed" {
		t.Fatalf("final-only continuation did not create a distinct assistant version: message=%s state=%s", finalMessageID, variantState)
	}
	var oldContent, oldStatus, oldVariantAction string
	var oldVersion int64
	if err := f.route.store.pool.QueryRow(ctx, `SELECT content,output_status,variant_version,variant_action
FROM conversation_messages WHERE id=$1`, f.delta.MessageID).Scan(&oldContent, &oldStatus, &oldVersion, &oldVariantAction); err != nil {
		t.Fatal(err)
	}
	if oldContent != f.delta.Text || oldStatus != "interrupted" || oldVersion != 1 || oldVariantAction != "original" {
		t.Fatalf("final-only continuation modified source assistant version: content=%q status=%s version=%d action=%s",
			oldContent, oldStatus, oldVersion, oldVariantAction)
	}
	var newContent, newAction string
	var newVersion int64
	if err := f.route.store.pool.QueryRow(ctx, `SELECT content,variant_version,variant_action FROM conversation_messages WHERE id=$1`,
		finalMessageID).Scan(&newContent, &newVersion, &newAction); err != nil || newContent != result || newVersion != 2 || newAction != "continue_generation" {
		t.Fatalf("final-only assistant version projection is invalid: content=%q version=%d action=%s err=%v",
			newContent, newVersion, newAction, err)
	}
}

func seedUnknownContinuationVariant(t *testing.T, f cloudDSHStreamFixture, sourceMessageID, inputMessageID, idempotencyKey string) string {
	t.Helper()
	operationID := mustID(t, domain.NewOperationID)
	requestHash := sha256.Sum256([]byte(idempotencyKey))
	if _, err := f.route.store.pool.Exec(context.Background(), `INSERT INTO conversation_message_variants
(operation_id,service_instance_id,owner_id,actor_id,conversation_id,source_message_id,input_source_message_id,
 attachment_source_message_id,variant_group_id,expected_version,variant_version,action,state,idempotency_key,request_hash,task_id)
VALUES ($1,$2::uuid,$3,$4,$5,$6,$7,NULL,$7,1,2,'continue_generation','unknown',$8,$9,$10)`,
		operationID, f.instanceID, f.task.OwnerID, f.task.InitiatorID, f.conversationID, sourceMessageID,
		inputMessageID, idempotencyKey, requestHash[:], f.task.ID); err != nil {
		t.Fatalf("insert continuation operation: %v", err)
	}
	return operationID
}

func TestCloudDSHStreamFirstDeltaRejectsCompetingConversationWork(t *testing.T) {
	f := newCloudDSHStreamFixture(t)
	ctx := context.Background()
	f.route.receive(t, "stream-competing-message", "An unrelated task", app.ConversationRoutingInput{})
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta); err != nil || appended {
		t.Fatalf("competing work allowed first stream: appended=%t err=%v", appended, err)
	}
	var snapshots int
	if err := f.route.store.pool.QueryRow(ctx, `SELECT count(*) FROM task_assistant_message_snapshots WHERE task_id=$1`, f.task.ID).Scan(&snapshots); err != nil || snapshots != 0 {
		t.Fatalf("suppressed stream created a snapshot: count=%d err=%v", snapshots, err)
	}
}

func TestCloudDSHStreamFencesPersonalProofRevisionAndModelVersion(t *testing.T) {
	f := newCloudDSHStreamFixture(t)
	ctx := context.Background()
	if _, err := f.route.store.pool.Exec(ctx, `INSERT INTO personal_objects(service_instance_id,owner_id,object_type,object_id,body)
VALUES ($1::uuid,$2,$3,$4,'{"name":"Synthetic"}'::jsonb)`, f.instanceID, f.task.OwnerID, personal.ObjectTypeProfile, personal.ProfileObjectID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `INSERT INTO account_object_versions(service_instance_id,owner_id,object_type,object_id,revision,is_deleted)
VALUES ($1::uuid,$2,$3,$4,1,false)`, f.instanceID, f.task.OwnerID, personal.ObjectTypeProfile, personal.ProfileObjectID); err != nil {
		t.Fatal(err)
	}
	f.delta.PersonalProof = &app.CloudDSHStreamPersonalProof{Enabled: true, SettingRevision: 0, Objects: []app.CloudDSHMemoryVersion{
		{ObjectType: personal.ObjectTypeProfile, ID: personal.ProfileObjectID, Revision: 1},
	}}
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta); err != nil || !appended {
		t.Fatalf("valid personal proof rejected: appended=%t err=%v", appended, err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE account_object_versions SET revision=2 WHERE service_instance_id=$1::uuid AND owner_id=$2 AND object_type=$3 AND object_id=$4`,
		f.instanceID, f.task.OwnerID, personal.ObjectTypeProfile, personal.ProfileObjectID); err != nil {
		t.Fatal(err)
	}
	second := f.delta
	second.Text = "stale"
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, second); appended || domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("changed personal data allowed old text: appended=%t err=%v", appended, err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE account_object_versions SET revision=1 WHERE service_instance_id=$1::uuid AND owner_id=$2 AND object_type=$3 AND object_id=$4`,
		f.instanceID, f.task.OwnerID, personal.ObjectTypeProfile, personal.ProfileObjectID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE tasks SET desired_revision=1 WHERE id=$1`, f.task.ID); err != nil {
		t.Fatal(err)
	}
	page, err := f.route.store.ListMessages(ctx, f.task.OwnerID, f.conversationID, app.PageRequest{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var projected conversation.OutputStatus
	for _, message := range page.Items {
		if message.ID == f.delta.MessageID {
			projected = message.OutputStatus
		}
	}
	if projected != conversation.OutputInterrupted {
		t.Fatalf("stale revision appeared live: %s", projected)
	}
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, second); appended || domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("old revision allowed text: appended=%t err=%v", appended, err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE tasks SET desired_revision=0 WHERE id=$1`, f.task.ID); err != nil {
		t.Fatal(err)
	}
	forged := second
	forged.Fence.AgentGeneration++
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, forged); appended || domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("forged Agent allowed text: appended=%t err=%v", appended, err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE tokens SET revoked_at=clock_timestamp() WHERE id=$1`, f.route.authorization.TokenID); err != nil {
		t.Fatal(err)
	}
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, second); appended || domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("revoked task credential allowed text: appended=%t err=%v", appended, err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE tokens SET revoked_at=NULL WHERE id=$1`, f.route.authorization.TokenID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE model_connections SET updated_at=clock_timestamp() WHERE id='p1234567'`); err != nil {
		t.Fatal(err)
	}
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, second); appended || domain.CodeOf(err) != domain.CodeUnauthenticated {
		t.Fatalf("changed model connection allowed old text: appended=%t err=%v", appended, err)
	}
}

func TestCloudDSHStreamDefaultsPersonalMemoryOnAndFencesOptOut(t *testing.T) {
	f := newCloudDSHStreamFixture(t)
	ctx := context.Background()
	f.delta.PersonalProof = &app.CloudDSHStreamPersonalProof{Enabled: true, SettingRevision: 0, Objects: []app.CloudDSHMemoryVersion{}}
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta); err != nil || !appended {
		t.Fatalf("missing preference should use default-on personal memory: appended=%t err=%v", appended, err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `INSERT INTO personal_objects(service_instance_id,owner_id,object_type,object_id,body)
VALUES ($1::uuid,$2,$3,'builtin_memory','{"enabled":false}'::jsonb)`, f.instanceID, f.task.OwnerID, personal.ObjectTypeSkillSetting); err != nil {
		t.Fatal(err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `INSERT INTO account_object_versions(service_instance_id,owner_id,object_type,object_id,revision,is_deleted)
VALUES ($1::uuid,$2,$3,'builtin_memory',1,false)`, f.instanceID, f.task.OwnerID, personal.ObjectTypeSkillSetting); err != nil {
		t.Fatal(err)
	}
	second := f.delta
	second.Text = "should be rejected after memory opt-out"
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, second); appended || domain.CodeOf(err) != domain.CodeInvalidState {
		t.Fatalf("explicit memory opt-out did not fence the prior stream: appended=%t err=%v", appended, err)
	}
}

func TestCloudDSHStreamRevisionAndCancelKeepInterruptedText(t *testing.T) {
	for _, action := range []string{"revision", "cancel"} {
		t.Run(action, func(t *testing.T) {
			f := newCloudDSHStreamFixture(t)
			ctx := context.Background()
			if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta); err != nil || !appended {
				t.Fatalf("initial text: appended=%t err=%v", appended, err)
			}
			if action == "revision" {
				change := f.route.receive(t, "stream-revision-message", "Change the answer", app.ConversationRoutingInput{ReferenceTaskID: f.task.ID})
				snapshot, err := f.route.store.LoadConversationRouteSnapshot(ctx, change)
				if err != nil || len(snapshot.Context.Candidates) != 1 {
					t.Fatalf("revision candidate: %+v err=%v", snapshot.Context.Candidates, err)
				}
				snapshot.Context.ModelID = "p1234567"
				if err := f.route.store.ApplyConversationRoute(ctx, change, snapshot, app.ConversationRouteDecision{
					Action: app.ConversationRouteUpdate, TaskID: f.task.ID, ExpectedRevision: snapshot.Context.Candidates[0].Revision,
				}); err != nil {
					t.Fatal(err)
				}
			} else {
				requestID := mustID(t, domain.NewTaskActionID)
				record := taskActionIdempotency(f.task.InitiatorID, task.ActionCancel, "stream-cancel-action", f.task.ID, task.StatusRunning, requestID)
				if _, err := f.route.store.RequestTaskAction(ctx, record, f.task.ID, task.ActionCancel, task.StatusRunning, nil, requestID); err != nil {
					t.Fatal(err)
				}
			}
			var messageID, content, status string
			if err := f.route.store.pool.QueryRow(ctx, `SELECT message_id,content,status FROM task_assistant_message_snapshots WHERE task_id=$1`, f.task.ID).
				Scan(&messageID, &content, &status); err != nil || messageID != f.delta.MessageID || content != f.delta.Text || status != "interrupted" {
				t.Fatalf("stopped stream was not retained: id=%s content=%q status=%s err=%v", messageID, content, status, err)
			}
			if err := f.route.store.pool.QueryRow(ctx, `SELECT content,output_status FROM conversation_messages WHERE id=$1`, messageID).
				Scan(&content, &status); err != nil || content != f.delta.Text || status != "interrupted" {
				t.Fatalf("stopped conversation message was not retained: content=%q status=%s err=%v", content, status, err)
			}
			if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta); appended || err == nil {
				t.Fatalf("stopped execution accepted another delta: appended=%t err=%v", appended, err)
			}
		})
	}
}

func TestCloudDSHStreamStopsAndRetainsSnapshotWhileSameTaskSteerIsPending(t *testing.T) {
	f := newCloudDSHStreamFixture(t)
	ctx := context.Background()
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta); err != nil || !appended {
		t.Fatalf("initial stream: appended=%t err=%v", appended, err)
	}

	supplement := f.route.receive(t, "stream-pending-steer", "Also include a brief introduction", app.ConversationRoutingInput{
		ReferenceTaskID: f.task.ID,
	})
	route, err := f.route.store.LoadConversationRouteSnapshot(ctx, supplement)
	if err != nil || !app.ValidConversationRouteSteerTarget(f.task.ID, route.Context) {
		t.Fatalf("pending steer target: context=%+v err=%v", route.Context, err)
	}
	route.Context.ModelID = "p1234567"
	decision := app.ConversationRouteDecision{Action: app.ConversationRouteSteer, TaskID: f.task.ID,
		ExpectedRevision: route.Context.Candidates[0].Revision,
		ModelOutput:      `{"action":"steer","task_id":"` + f.task.ID + `","acknowledge":false}`}
	if !validStoredRouteDecision(decision, route.Context) {
		t.Fatal("same-Task steer was rejected as a stored route decision")
	}
	if err := f.route.store.ApplyConversationRoute(ctx, supplement, route, decision); err != nil {
		t.Fatal(err)
	}
	var deliveryStatus, deliveryMode string
	if err := f.route.store.pool.QueryRow(ctx, `SELECT delivery_status,delivery_mode FROM conversation_messages WHERE id=$1`, supplement.Message.ID).
		Scan(&deliveryStatus, &deliveryMode); err != nil || deliveryStatus != "pending" || deliveryMode != string(app.AgentMessageDeliverySteer) {
		t.Fatalf("steer was not persisted pending for the running Task: status=%q mode=%q err=%v", deliveryStatus, deliveryMode, err)
	}

	stale := f.delta
	stale.Text = "stale provider delta"
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, stale); err != nil || appended {
		t.Fatalf("pending same-Task steer did not stop old delta: appended=%t err=%v", appended, err)
	}
	var snapshotID, snapshotStatus, snapshotContent string
	if err := f.route.store.pool.QueryRow(ctx, `SELECT message_id,status,content FROM task_assistant_message_snapshots WHERE task_id=$1`, f.task.ID).
		Scan(&snapshotID, &snapshotStatus, &snapshotContent); err != nil || snapshotID != f.delta.MessageID ||
		snapshotStatus != "interrupted" || snapshotContent != f.delta.Text {
		t.Fatalf("stream snapshot was not retained as interrupted: id=%s status=%s content=%q err=%v", snapshotID, snapshotStatus, snapshotContent, err)
	}
	var messageStatus, messageContent string
	if err := f.route.store.pool.QueryRow(ctx, `SELECT output_status,content FROM conversation_messages WHERE id=$1`, f.delta.MessageID).
		Scan(&messageStatus, &messageContent); err != nil || messageStatus != "interrupted" || messageContent != f.delta.Text {
		t.Fatalf("visible stream message was not preserved: status=%s content=%q err=%v", messageStatus, messageContent, err)
	}
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, stale); err != nil || appended {
		t.Fatalf("repeated stale delta was accepted: appended=%t err=%v", appended, err)
	}
}

func TestCloudDSHStreamRejectsOldCheckpointAfterSteerClaimAndRetainsInterruptedSnapshot(t *testing.T) {
	f := newCloudDSHStreamFixture(t)
	ctx := context.Background()
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta); err != nil || !appended {
		t.Fatalf("initial stream: appended=%t err=%v", appended, err)
	}

	steer := f.route.receive(t, "stream-claimed-steer", "Also include a brief introduction", app.ConversationRoutingInput{
		ReferenceTaskID: f.task.ID,
	})
	route, err := f.route.store.LoadConversationRouteSnapshot(ctx, steer)
	if err != nil || !app.ValidConversationRouteSteerTarget(f.task.ID, route.Context) {
		t.Fatalf("steer target: context=%+v err=%v", route.Context, err)
	}
	route.Context.ModelID = "p1234567"
	decision := app.ConversationRouteDecision{Action: app.ConversationRouteSteer, TaskID: f.task.ID,
		ExpectedRevision: route.Context.Candidates[0].Revision,
		ModelOutput:      `{"action":"steer","task_id":"` + f.task.ID + `","acknowledge":false}`}
	if !validStoredRouteDecision(decision, route.Context) {
		t.Fatal("same-Task steer was rejected as a stored route decision")
	}
	if err := f.route.store.ApplyConversationRoute(ctx, steer, route, decision); err != nil {
		t.Fatalf("persist same-Task steer: %v", err)
	}

	fence := app.AgentCheckpointFence{TaskID: f.delta.Fence.TaskID, OwnerID: f.delta.Fence.OwnerID,
		InitiatorID: f.delta.Fence.InitiatorID, AgentInstanceID: f.delta.Fence.AgentInstanceID,
		AgentGeneration: f.delta.Fence.AgentGeneration, AgentSessionID: f.delta.Fence.AgentSessionID,
		AgentRootSessionID: f.delta.Fence.AgentRootSessionID, AuthorizationVersion: f.delta.Fence.AuthorizationVersion,
		LeaseOwner: f.delta.Fence.LeaseOwner, LeaseVersion: f.delta.Fence.LeaseVersion,
		EngineVersion: f.delta.Fence.EngineVersion, ProfileVersion: f.delta.Fence.ProfileVersion}
	sealer, err := app.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	checkpoints, err := app.NewAgentCheckpointService(f.route.store, sealer)
	if err != nil {
		t.Fatal(err)
	}
	saveCheckpoint := func(from, through int64, payload []byte) {
		t.Helper()
		digest := sha256.Sum256(payload)
		if _, err := checkpoints.Save(ctx, app.AgentCheckpointCommand{Fence: fence, From: from, Through: through,
			Digest: digest[:], Payload: payload}); err != nil {
			t.Fatalf("save root checkpoint [%d,%d]: %v", from, through, err)
		}
	}
	checkpointPayload := func(from int64, events ...any) []byte {
		t.Helper()
		payload, err := json.Marshal(map[string]any{
			"header": map[string]string{"id": fence.AgentSessionID}, "from_seq": from, "events": events,
		})
		if err != nil {
			t.Fatal(err)
		}
		return payload
	}
	spliced := map[string]any{"seq": 2, "type": "agent/inbox/spliced", "data": map[string]any{
		"target": "next-step", "start": 0, "inserted": []any{map[string]any{
			"id": steer.Message.ID, "role": "user", "content": steer.Message.Content,
			"source": map[string]string{"kind": "user"},
		}},
	}}
	saveCheckpoint(2, 2, checkpointPayload(2, spliced))
	claimed := map[string]any{"seq": 3, "type": "user/message", "data": map[string]any{
		"id": steer.Message.ID, "role": "user", "content": steer.Message.Content,
	}}
	saveCheckpoint(3, 3, checkpointPayload(3, claimed))
	var deliveryStatus string
	var checkpointThrough, claimedCheckpointThrough int64
	if err := f.route.store.pool.QueryRow(ctx, `SELECT message.delivery_status,t.checkpoint_through_seq,delivery.claimed_checkpoint_through_seq
FROM conversation_messages message
JOIN tasks t ON t.id=message.task_id
JOIN task_agent_message_deliveries delivery ON delivery.message_id=message.id
WHERE message.id=$1`, steer.Message.ID).Scan(&deliveryStatus, &checkpointThrough, &claimedCheckpointThrough); err != nil ||
		deliveryStatus != string(conversation.DeliveryApplied) || checkpointThrough != 3 || claimedCheckpointThrough != 3 {
		t.Fatalf("steer claim checkpoint = status %q task through %d claimed through %d err=%v; want applied at sequence 3",
			deliveryStatus, checkpointThrough, claimedCheckpointThrough, err)
	}

	stale := f.delta
	stale.Text = "stale provider delta after claimed steer"
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, stale); err != nil || appended {
		t.Fatalf("old stream fence appended after the steer claim: appended=%t err=%v", appended, err)
	}

	var snapshotID, snapshotStatus, snapshotContent string
	if err := f.route.store.pool.QueryRow(ctx, `SELECT message_id,status,content FROM task_assistant_message_snapshots WHERE task_id=$1`, f.task.ID).
		Scan(&snapshotID, &snapshotStatus, &snapshotContent); err != nil || snapshotID != f.delta.MessageID ||
		snapshotStatus != "interrupted" || snapshotContent != f.delta.Text {
		t.Fatalf("claimed steer did not retain interrupted stream snapshot: id=%s status=%s content=%q err=%v",
			snapshotID, snapshotStatus, snapshotContent, err)
	}
	var messageStatus, messageContent string
	if err := f.route.store.pool.QueryRow(ctx, `SELECT output_status,content FROM conversation_messages WHERE id=$1`, f.delta.MessageID).
		Scan(&messageStatus, &messageContent); err != nil || messageStatus != "interrupted" || messageContent != f.delta.Text {
		t.Fatalf("claimed steer did not retain interrupted conversation stream: status=%s content=%q err=%v",
			messageStatus, messageContent, err)
	}

	otherTurn := mustID(t, domain.NewStepID)
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE task_assistant_message_snapshots
SET turn_id=$2,status='streaming' WHERE task_id=$1`, f.task.ID, otherTurn); err != nil {
		t.Fatal(err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE conversation_messages SET output_status='streaming' WHERE id=$1`, f.delta.MessageID); err != nil {
		t.Fatal(err)
	}
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, stale); err != nil || appended {
		t.Fatalf("repeated stale stream delta was not rejected: appended=%t err=%v", appended, err)
	}
	if err := f.route.store.pool.QueryRow(ctx, `SELECT status FROM task_assistant_message_snapshots WHERE task_id=$1`, f.task.ID).
		Scan(&snapshotStatus); err != nil || snapshotStatus != "streaming" {
		t.Fatalf("stale stream for a different turn interrupted the current snapshot: status=%s err=%v", snapshotStatus, err)
	}
}

func TestCloudDSHStreamArchivesInterruptedPriorRevision(t *testing.T) {
	f := newCloudDSHStreamFixture(t)
	ctx := context.Background()
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta); err != nil || !appended {
		t.Fatalf("initial stream: appended=%t err=%v", appended, err)
	}
	if err := f.route.store.WithTx(ctx, func(tx pgx.Tx) error {
		return interruptAssistantMessageSnapshot(ctx, tx, f.task.ID, "", true)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE tasks SET current_revision=1,desired_revision=1 WHERE id=$1`, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE model_text_streaming_dispatches SET task_revision=1 WHERE owner_id=$1 AND source='task' AND call_id=$2`,
		f.task.InitiatorID, f.delta.CallID); err != nil {
		t.Fatal(err)
	}
	next := f.delta
	next.MessageID = mustID(t, domain.NewMessageID)
	next.TurnID = mustID(t, domain.NewStepID)
	next.Text = "New revision"
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, next); err != nil || !appended {
		t.Fatalf("new revision failed to stream: appended=%t err=%v", appended, err)
	}
	var id, status, content string
	if err := f.route.store.pool.QueryRow(ctx, `SELECT message_id,status,content FROM task_assistant_message_snapshots WHERE task_id=$1`, f.task.ID).
		Scan(&id, &status, &content); err != nil || id != next.MessageID || status != "streaming" || content != next.Text {
		t.Fatalf("new stream snapshot: id=%s status=%s content=%q err=%v", id, status, content, err)
	}
	var oldSequence, newSequence, oldRevision, newRevision int64
	if err := f.route.store.pool.QueryRow(ctx, `SELECT sequence,output_status,content,output_task_revision FROM conversation_messages WHERE id=$1`, f.delta.MessageID).
		Scan(&oldSequence, &status, &content, &oldRevision); err != nil || status != "interrupted" || content != f.delta.Text || oldRevision != 0 {
		t.Fatalf("old conversation stream changed: status=%s content=%q revision=%d err=%v", status, content, oldRevision, err)
	}
	if err := f.route.store.pool.QueryRow(ctx, `SELECT sequence,output_status,content,output_task_revision FROM conversation_messages WHERE id=$1`, next.MessageID).
		Scan(&newSequence, &status, &content, &newRevision); err != nil || status != "streaming" || content != next.Text || newRevision != 1 || newSequence <= oldSequence {
		t.Fatalf("new conversation stream: status=%s content=%q revision=%d oldSequence=%d newSequence=%d err=%v", status, content, newRevision, oldSequence, newSequence, err)
	}
}

func TestCloudDSHStreamDoesNotDiscardLegacyUnarchivedSnapshot(t *testing.T) {
	f := newCloudDSHStreamFixture(t)
	ctx := context.Background()
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta); err != nil || !appended {
		t.Fatalf("initial stream: appended=%t err=%v", appended, err)
	}
	if err := f.route.store.WithTx(ctx, func(tx pgx.Tx) error {
		if err := interruptAssistantMessageSnapshot(ctx, tx, f.task.ID, "", true); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM conversation_messages WHERE id=$1`, f.delta.MessageID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE tasks SET current_revision=1,desired_revision=1 WHERE id=$1`, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.route.store.pool.Exec(ctx, `UPDATE model_text_streaming_dispatches SET task_revision=1 WHERE owner_id=$1 AND source='task' AND call_id=$2`,
		f.task.InitiatorID, f.delta.CallID); err != nil {
		t.Fatal(err)
	}
	next := f.delta
	next.MessageID = mustID(t, domain.NewMessageID)
	next.TurnID = mustID(t, domain.NewStepID)
	if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, next); err != nil || appended {
		t.Fatalf("unarchived snapshot was replaced: appended=%t err=%v", appended, err)
	}
	var messageID, status, content string
	if err := f.route.store.pool.QueryRow(ctx, `SELECT message_id,status,content FROM task_assistant_message_snapshots WHERE task_id=$1`, f.task.ID).
		Scan(&messageID, &status, &content); err != nil || messageID != f.delta.MessageID || status != "interrupted" || content != f.delta.Text {
		t.Fatalf("legacy snapshot changed: id=%s status=%s content=%q err=%v", messageID, status, content, err)
	}
}

func TestCloudDSHStreamConcurrentMessageSettlementAndRevocation(t *testing.T) {
	for _, operation := range []string{"message", "settlement", "revocation"} {
		t.Run(operation, func(t *testing.T) {
			f := newCloudDSHStreamFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			type streamResult struct {
				appended bool
				err      error
			}
			start := make(chan struct{})
			streamDone := make(chan streamResult, 1)
			otherDone := make(chan error, 1)
			go func() {
				<-start
				appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta)
				streamDone <- streamResult{appended: appended, err: err}
			}()
			go func() {
				<-start
				switch operation {
				case "message":
					digest := sha256.Sum256([]byte("stream-concurrent-message"))
					messageID, err := domain.NewMessageID()
					if err == nil {
						_, _, err = f.route.store.AcceptConversationMessage(ctx, app.ConversationMessageReceipt{
							Message: conversation.Message{ID: messageID, OwnerID: f.task.OwnerID, ActorID: f.task.InitiatorID,
								ConversationID: f.conversationID, Role: conversation.RoleUser, Content: "New message"},
							ServiceInstanceID: f.instanceID, ClientID: "stream-concurrent-message", RequestHash: digest[:], Authorization: f.route.authorization,
							Input: app.ConversationRoutingInput{ModelID: "p1234567", Budget: f.task.Budget},
						})
					}
					otherDone <- err
				case "settlement":
					otherDone <- f.route.store.SettleModelCall(ctx, app.ModelCallSettlement{Source: app.ModelCallTask,
						OwnerID: f.task.InitiatorID, CallID: f.delta.CallID, Usage: app.ModelUsage{Known: true, InputTokens: 2, OutputTokens: 1}})
				case "revocation":
					otherDone <- f.route.store.RevokeToken(ctx, f.route.authorization.TokenID, f.task.InitiatorID)
				}
			}()
			close(start)
			var stream streamResult
			select {
			case stream = <-streamDone:
			case <-ctx.Done():
				t.Fatal("concurrent stream did not finish")
			}
			select {
			case err := <-otherDone:
				if err != nil {
					t.Fatalf("concurrent %s failed: %v", operation, err)
				}
			case <-ctx.Done():
				t.Fatalf("concurrent %s did not finish", operation)
			}
			if stream.err != nil && domain.CodeOf(stream.err) != domain.CodeUnauthenticated && domain.CodeOf(stream.err) != domain.CodeInvalidState {
				t.Fatalf("concurrent stream failed unexpectedly: %v", stream.err)
			}
			if operation != "message" {
				if appended, err := f.route.store.AppendCloudDSHTextDelta(ctx, f.delta); appended || err == nil {
					t.Fatalf("%s allowed a later delta: appended=%t err=%v", operation, appended, err)
				}
			}
			if stream.appended && operation == "revocation" {
				var status string
				if err := f.route.store.pool.QueryRow(ctx, `SELECT status FROM task_assistant_message_snapshots WHERE task_id=$1`, f.task.ID).
					Scan(&status); err != nil || status != "interrupted" {
					t.Fatalf("revocation did not retain interrupted text: status=%s err=%v", status, err)
				}
				if err := f.route.store.pool.QueryRow(ctx, `SELECT output_status FROM conversation_messages WHERE id=$1`, f.delta.MessageID).
					Scan(&status); err != nil || status != "interrupted" {
					t.Fatalf("revocation left visible message streaming: status=%s err=%v", status, err)
				}
			}
		})
	}
}
