package app

import (
	"context"
	"io"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

type privacyArtifactBody struct {
	io.ReadSeekCloser
	closed bool
}

func (b *privacyArtifactBody) Close() error {
	b.closed = true
	return b.ReadSeekCloser.Close()
}

type privacyArtifactReader struct {
	delegate    TaskArtifactReader
	store       *taskArtifactContentStoreStub
	blockOnOpen bool
	opened      int
	body        *privacyArtifactBody
}

type privacyActivityStore struct {
	*taskActivityRecordsStore
	blockAfterRead bool
}

func (s *privacyActivityStore) ReadTaskAgentCheckpointPage(ctx context.Context, actorID, taskID, sessionID string,
	from int64) (StoredAgentCheckpointAdminPage, error) {
	page, err := s.taskActivityRecordsStore.ReadTaskAgentCheckpointPage(ctx, actorID, taskID, sessionID, from)
	if err == nil && s.blockAfterRead {
		s.details.ConversationDeliveryBlockedReason = "privacy_context_blocked"
	}
	return page, err
}

func (r *privacyArtifactReader) OpenCommittedArtifact(ctx context.Context, proof TaskArtifactProof) (io.ReadSeekCloser, error) {
	r.opened++
	body, err := r.delegate.OpenCommittedArtifact(ctx, proof)
	if err != nil {
		return nil, err
	}
	r.body = &privacyArtifactBody{ReadSeekCloser: body}
	if r.blockOnOpen {
		r.store.details.ConversationDeliveryBlockedReason = "privacy_context_blocked"
	}
	return r.body, nil
}

func TestTaskArtifactPrivacyBlockNeverReturnsBody(t *testing.T) {
	for _, when := range []string{"before_open", "during_open"} {
		t.Run(when, func(t *testing.T) {
			workspaces, workspaceStore, _, proof := proofFixture(t)
			artifact := task.Artifact{ID: "a1234567", TaskID: "q1234567", StepID: "s1234567", WorkspaceID: proof.WorkspaceID,
				Revision: proof.Revision, SizeBytes: proof.SizeBytes, SHA256: proof.SHA256, Path: proof.Path, MediaType: "text/plain"}
			store := &taskArtifactContentStoreStub{taskStoreStub: &taskStoreStub{details: TaskDetails{
				Task: task.Task{ID: artifact.TaskID, OwnerID: proof.OwnerID, InitiatorID: proof.OwnerID,
					HostID: "h1234567", WorkspaceID: proof.WorkspaceID, WorkspaceOwnerID: proof.OwnerID},
				Artifacts: []task.Artifact{artifact}}}, syncServiceStore: workspaceStore}
			reader := &privacyArtifactReader{delegate: workspaces, store: store, blockOnOpen: when == "during_open"}
			if when == "before_open" {
				store.details.ConversationDeliveryBlockedReason = "privacy_context_blocked"
			}
			service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
			if err != nil {
				t.Fatal(err)
			}
			if err := service.SetTaskArtifactReader(reader); err != nil {
				t.Fatal(err)
			}
			content, err := service.OpenTaskArtifactContent(context.Background(), taskTestPrincipal(), artifact.TaskID, artifact.ID)
			if domain.CodeOf(err) != domain.CodeForbidden || content.Body != nil {
				t.Fatalf("blocked artifact returned a body: err=%v has_body=%t", err, content.Body != nil)
			}
			if when == "before_open" && reader.opened != 0 || when == "during_open" && (reader.opened != 1 || reader.body == nil || !reader.body.closed) {
				t.Fatalf("artifact open/close was not fenced: opened=%d body=%v", reader.opened, reader.body)
			}
		})
	}
}

func TestTaskActivityContentPrivacyBlockDoesNotReadCheckpoint(t *testing.T) {
	details := taskActivityDetails("session_root")
	details.ConversationDeliveryBlockedReason = "privacy_context_blocked"
	service, store, _ := newTaskActivityRecordsService(t, details, nil, nil)
	page, err := service.GetTaskActivityContentPage(context.Background(), taskTestPrincipal(), details.Task.ID, "record", "")
	if domain.CodeOf(err) != domain.CodeForbidden || page.Content != nil || store.checkpointPageReadCalls != 0 || store.stepDetailReadCalls != 0 {
		t.Fatalf("blocked activity returned protected content: err=%v checkpoint_reads=%d detail_reads=%d", err,
			store.checkpointPageReadCalls, store.stepDetailReadCalls)
	}
	activity, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
		TaskActivityRequest{AgentID: "session_root"})
	if domain.CodeOf(err) != domain.CodeForbidden || len(activity.Items) != 0 || store.checkpointPageReadCalls != 0 {
		t.Fatalf("blocked activity metadata returned previews: err=%v reads=%d", err, store.checkpointPageReadCalls)
	}
}

func TestTaskStepContentPrivacyBlockReturnsReasonWithoutOpeningBody(t *testing.T) {
	details := taskActivityDetails("session_root")
	details.ConversationDeliveryBlockedReason = "privacy_context_blocked"
	service, store, _ := newTaskActivityRecordsService(t, details, nil, nil)
	detail, err := service.GetStepDetail(context.Background(), taskTestPrincipal(), details.Task.ID, "s1234567")
	if domain.CodeOf(err) != domain.CodeForbidden || detail.Input != nil || detail.Result != nil || store.stepDetailReadCalls != 0 {
		t.Fatalf("blocked step returned protected content: err=%v reads=%d", err, store.stepDetailReadCalls)
	}
	page, err := service.GetStepOutputCapturePage(context.Background(), taskTestPrincipal(), details.Task.ID, "s1234567", "stdout", 0)
	if domain.CodeOf(err) != domain.CodeForbidden || len(page.Data) != 0 {
		t.Fatalf("blocked output returned protected content: err=%v bytes=%d", err, len(page.Data))
	}
}

func TestTaskActivityContentRechecksPrivacyAfterCheckpointRead(t *testing.T) {
	const sessionID = "session_root"
	details := taskActivityDetails(sessionID)
	_, base, sealer := newTaskActivityRecordsService(t, details, nil, nil)
	events := []map[string]any{
		taskActivityMessageEvent(0, 1, []map[string]string{{"type": "text", "text": "private result"}}),
		{"seq": 1, "type": "turn/end", "data": map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}}},
	}
	saveTaskActivityCheckpoint(t, base, sealer, sessionID, taskActivityCheckpointPayload(t, sessionID, events))
	store := &privacyActivityStore{taskActivityRecordsStore: base}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.SetTaskAgentActivitySealer(sealer); err != nil {
		t.Fatal(err)
	}
	activity, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
		TaskActivityRequest{AgentID: sessionID})
	if err != nil || len(activity.Items) != 1 {
		t.Fatalf("initial activity metadata: count=%d err=%v", len(activity.Items), err)
	}
	store.blockAfterRead = true
	page, err := service.GetTaskActivityContentPage(context.Background(), taskTestPrincipal(), details.Task.ID, activity.Items[0].ID, "")
	if domain.CodeOf(err) != domain.CodeForbidden || page.Content != nil {
		t.Fatalf("activity returned content after concurrent privacy block: err=%v has_content=%t", err, page.Content != nil)
	}
}

func TestTaskActivityListRechecksPrivacyAfterCheckpointRead(t *testing.T) {
	const sessionID = "session_root"
	details := taskActivityDetails(sessionID)
	_, base, sealer := newTaskActivityRecordsService(t, details, nil, nil)
	events := []map[string]any{
		taskActivityMessageEvent(0, 1, []map[string]string{{"type": "text", "text": "private preview"}}),
		{"seq": 1, "type": "turn/end", "data": map[string]any{"turn": 1, "reason": map[string]any{"kind": "completed"}}},
	}
	saveTaskActivityCheckpoint(t, base, sealer, sessionID, taskActivityCheckpointPayload(t, sessionID, events))
	store := &privacyActivityStore{taskActivityRecordsStore: base, blockAfterRead: true}
	service, err := NewTaskService(store, &taskAuthorizerStub{}, &modelCatalogStub{configured: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.SetTaskAgentActivitySealer(sealer); err != nil {
		t.Fatal(err)
	}
	page, err := service.GetTaskActivityPage(context.Background(), taskTestPrincipal(), details.Task.ID,
		TaskActivityRequest{AgentID: sessionID})
	if domain.CodeOf(err) != domain.CodeForbidden || len(page.Items) != 0 {
		t.Fatalf("activity returned a preview after privacy block: err=%v items=%d", err, len(page.Items))
	}
}
