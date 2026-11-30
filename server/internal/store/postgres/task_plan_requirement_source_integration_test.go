package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"

	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/task"

	"github.com/jackc/pgx/v5"
)

func TestPostgresCloudDSHTaskPlanRequirementSourceResolution(t *testing.T) {
	fixture := newAgentLifecycleFixture(t)
	ctx := context.Background()
	lease, _, err := fixture.service.Start(ctx, fixture.request)
	if err != nil {
		t.Fatalf("start Task Agent: %v", err)
	}
	details, err := fixture.store.GetTask(ctx, lease.Fence.TaskID, lease.Fence.OwnerID)
	if err != nil || details.Task.CurrentRevision == nil || details.Task.AgentSessionID == "" {
		t.Fatalf("load running Task: task=%+v err=%v", details.Task, err)
	}
	current := details.Task

	var originalID, originalContent, originalSourceKind string
	if err := fixture.store.pool.QueryRow(ctx, `SELECT id,content,source_kind FROM conversation_messages
WHERE task_id=$1 AND owner_id=$2 AND conversation_id=$3 AND role='user' AND delivery_status='applied'
ORDER BY sequence ASC,id ASC LIMIT 1`, current.ID, current.OwnerID, current.ConversationID).
		Scan(&originalID, &originalContent, &originalSourceKind); err != nil {
		t.Fatalf("read original Task input: %v", err)
	}
	if originalSourceKind != "task" {
		t.Fatalf("initial Task input source_kind = %q; want legitimate direct Task input kind task", originalSourceKind)
	}
	resolve := func(source task.PlanVerificationRequirementSource) task.PlanVerificationRequirementSource {
		t.Helper()
		resolved, err := fixture.store.ResolveCloudDSHTaskPlanRequirementSource(ctx, current, source)
		if err != nil {
			t.Fatalf("resolve source %+v: %v", source, err)
		}
		want := sha256.Sum256([]byte(originalContent))
		if resolved.Kind != task.PlanVerificationRequirementUserMessage || resolved.Locator != "" || resolved.MessageID != originalID ||
			resolved.ContentSHA256 != hex.EncodeToString(want[:]) {
			t.Fatalf("resolved source = %+v; want original message ID and server-computed digest", resolved)
		}
		return resolved
	}
	first := resolve(task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage,
		Locator: task.PlanVerificationRequirementCurrentTaskInputLocator})
	// A bogus but syntactically valid caller digest is ignored; only the
	// database message body determines the canonical digest.
	second := resolve(task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage,
		MessageID: originalID, ContentSHA256: strings.Repeat("0", 64)})
	if first != second {
		t.Fatalf("repeated source resolution changed: first=%+v second=%+v", first, second)
	}

	followup := conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: current.OwnerID, ActorID: current.InitiatorID,
		ConversationID: current.ConversationID, TaskID: current.ID, Role: conversation.RoleUser,
		Content: "A later follow-up with another verification requirement.", SourceKind: "conversation", DeliveryStatus: conversation.DeliveryApplied}
	if err := fixture.store.WithTx(ctx, func(tx pgx.Tx) error { return insertMessage(ctx, tx, followup) }); err != nil {
		t.Fatalf("insert later Task follow-up: %v", err)
	}
	stable, err := fixture.store.ResolveCloudDSHTaskPlanRequirementSource(ctx, current,
		task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage,
			Locator: task.PlanVerificationRequirementCurrentTaskInputLocator})
	if err != nil || stable.MessageID != first.MessageID || stable.ContentSHA256 != first.ContentSHA256 {
		t.Fatalf("current_task_input changed after a follow-up: source=%+v err=%v", stable, err)
	}
	followupDigest := sha256.Sum256([]byte(followup.Content))
	byExactID, err := fixture.store.ResolveCloudDSHTaskPlanRequirementSource(ctx, current,
		task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage, MessageID: followup.ID})
	if err != nil || byExactID.MessageID != followup.ID || byExactID.ContentSHA256 != hex.EncodeToString(followupDigest[:]) {
		t.Fatalf("exact follow-up source = %+v err=%v", byExactID, err)
	}

	variant := conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: current.OwnerID, ActorID: current.InitiatorID,
		ConversationID: current.ConversationID, TaskID: current.ID, Role: conversation.RoleUser,
		Content: originalContent, SourceKind: "conversation_variant_input", DeliveryStatus: conversation.DeliveryApplied}
	if err := fixture.store.WithTx(ctx, func(tx pgx.Tx) error { return insertMessage(ctx, tx, variant) }); err != nil {
		t.Fatalf("insert applied same-Task synthetic variant input: %v", err)
	}
	if _, err := fixture.store.ResolveCloudDSHTaskPlanRequirementSource(ctx, current,
		task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage, MessageID: variant.ID}); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("same-Task applied conversation_variant_input resolution error = %v; want not found", err)
	}

	other := newTestTaskSubmission(t, current.OwnerID, "", "foreign-source-task", "another task input")
	created, err := fixture.store.SubmitTask(ctx, other)
	if err != nil {
		t.Fatalf("create foreign source Task: %v", err)
	}
	var foreignMessageID string
	if err := fixture.store.pool.QueryRow(ctx, `SELECT id FROM conversation_messages WHERE task_id=$1 AND role='user' ORDER BY sequence LIMIT 1`,
		created.Task.ID).Scan(&foreignMessageID); err != nil {
		t.Fatalf("read foreign Task message ID: %v", err)
	}
	if _, err := fixture.store.ResolveCloudDSHTaskPlanRequirementSource(ctx, current,
		task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage, MessageID: foreignMessageID}); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("cross-Task source resolution error = %v; want not found", err)
	}

	revision := int64(0)
	if _, err := fixture.store.ResolveCloudDSHTaskPlanRequirementSource(ctx, current,
		task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementProjectFile,
			WorkspacePath: "AGENTS.md", WorkspaceRevision: &revision, ContentSHA256: strings.Repeat("1", 64)}); domain.CodeOf(err) != domain.CodeUnsupported {
		t.Fatalf("unreadable immutable project source error = %v; want unsupported/fail-closed", err)
	}
}

// The formal plan resolver must agree with the persisted initial receipt, not
// silently infer a different source when the routed receipt cannot be verified.
func TestRoutedTaskPlanRequiresCanonicalInitialReceipt(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	const content = "Verify the project list restores after clearing the filter."
	claim := f.receive(t, "plan-source-original-receipt", content, app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = claim.Input.ModelID
	if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, app.ConversationRouteDecision{
		Action: app.ConversationRouteNew, ExplicitNew: true,
		AcceptancePlan: "Check the empty state first.",
	}); err != nil {
		t.Fatal(err)
	}
	current, found, err := f.store.ClaimNextTask(ctx, "plan-source-worker", 25*time.Second)
	if err != nil || !found {
		t.Fatalf("claim task: found=%t err=%v", found, err)
	}
	nonce := make([]byte, 32)
	nonce[0] = 1
	lease, _, err := f.store.StartAgentInstance(ctx, app.AgentInstanceStart{
		Fence: app.AgentInstanceFence{TaskID: current.ID, OwnerID: current.OwnerID, InitiatorID: current.InitiatorID,
			AgentInstanceID: "plan-source-agent", AgentSessionID: "plan-source-session", SupervisorID: "plan-source-supervisor",
			LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version, AuthorizationVersion: current.Authorization.Version,
			EngineVersion: "0.2.0-rc.2", ProfileVersion: "v1"}, SupervisorNonce: nonce, LeaseDuration: 25 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	details, err := f.store.GetTask(ctx, lease.Fence.TaskID, lease.Fence.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	locator := task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage,
		Locator: task.PlanVerificationRequirementCurrentTaskInputLocator}
	got, err := f.store.ResolveCloudDSHTaskPlanRequirementSource(ctx, details.Task, locator)
	digest := sha256.Sum256([]byte(content))
	if err != nil || got.MessageID != claim.Message.ID || got.ContentSHA256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("resolve canonical request: source=%+v err=%v", got, err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE task_events SET payload=jsonb_set(payload,
'{conversation_context,origin_message_id}',to_jsonb($2::text)) WHERE task_id=$1 AND sequence=1`,
		current.ID, mustID(t, domain.NewMessageID)); err != nil {
		t.Fatal(err)
	}
	if got, err := f.store.ResolveCloudDSHTaskPlanRequirementSource(ctx, details.Task, locator); err == nil {
		t.Fatalf("formal plan accepted an origin that disagrees with the stored receipt: %+v", got)
	}
}

func TestPostgresTaskPlanRequirementSourceRequiresSuccessfulCurrentTaskAttachmentRead(t *testing.T) {
	fixture := newAgentLifecycleFixture(t)
	ctx := context.Background()
	lease, _, err := fixture.service.Start(ctx, fixture.request)
	if err != nil {
		t.Fatalf("start Task Agent: %v", err)
	}
	details, err := fixture.store.GetTask(ctx, lease.Fence.TaskID, lease.Fence.OwnerID)
	if err != nil || details.Task.CurrentRevision == nil || details.Task.AgentSessionID == "" {
		t.Fatalf("load running Task: task=%+v err=%v", details.Task, err)
	}
	current := details.Task
	attachmentID := "pa_0123456789abcdef0123456789abcdef"
	page := 3
	input := task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementTaskAttachment,
		Locator: task.PlanVerificationRequirementCurrentTaskAttachmentReadLocator, AttachmentID: attachmentID, AttachmentPage: &page}
	if _, err := fixture.store.ResolveCloudDSHTaskPlanRequirementSource(ctx, current, input); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("attachment source without a successful read receipt resolved: %v", err)
	}

	const callID = "read-design-page-3"
	const toolName = "morde_read_task_attachment"
	contentDigest := sha256.Sum256([]byte("validated design page bytes"))
	requestDigest := sha256.Sum256([]byte(`{"attachment_id":"` + attachmentID + `","page":3}`))
	stepID := mustID(t, domain.NewStepID)
	sequence := int64(1)
	for _, step := range details.Steps {
		if step.Sequence >= sequence {
			sequence = step.Sequence + 1
		}
	}
	step := task.Step{ID: stepID, TaskID: current.ID, Sequence: sequence, Kind: "tool", Status: task.StepSucceeded,
		Title: "Read design attachment", Summary: "Read an authorized design page."}
	usage := current.Usage
	usage.ToolCalls++
	payload, err := json.Marshal(map[string]any{
		"step_id": step.ID, "sequence": step.Sequence, "kind": step.Kind, "status": step.Status,
		"title": step.Title, "summary": step.Summary, "usage_tool_calls": usage.ToolCalls,
		"detail": map[string]any{"tool": toolName, "call_id": callID, "task_revision": *current.CurrentRevision,
			"attachment_id": attachmentID, "media_type": "image/png", "pdf_page": page, "read_status": "succeeded",
			"attachment_sha256": hex.EncodeToString(contentDigest[:])},
	})
	if err != nil {
		t.Fatal(err)
	}
	progress := app.TaskProgress{TaskID: current.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version,
		Status: task.StatusRunning, CurrentStep: step.ID, Usage: usage, Steps: []task.Step{step},
		ToolCall: &app.TaskToolCallProgress{AgentSessionID: current.AgentSessionID, AgentInstanceID: current.AgentInstanceID,
			AgentGeneration: current.AgentGeneration, AuthorizationVersion: current.Authorization.Version, TaskRevision: *current.CurrentRevision,
			CallKey: callID, ToolName: toolName, RequestDigest: requestDigest[:], Phase: "execute", DetailState: "not_recorded"},
		Event: task.Event{TaskID: current.ID, Type: "task.step", Payload: payload}}
	if _, err := fixture.store.CommitTaskProgress(ctx, progress); err != nil {
		t.Fatalf("persist successful attachment read receipt: %v", err)
	}
	resolved, err := fixture.store.ResolveCloudDSHTaskPlanRequirementSource(ctx, current, input)
	if err != nil || resolved.Kind != task.PlanVerificationRequirementTaskAttachment || resolved.Locator != "" ||
		resolved.AttachmentID != attachmentID || resolved.AttachmentPage == nil || *resolved.AttachmentPage != page ||
		resolved.ReadCallID != callID || resolved.ContentSHA256 != hex.EncodeToString(contentDigest[:]) {
		t.Fatalf("resolved attachment source = %+v err=%v", resolved, err)
	}

	wrongPage := page + 1
	input.AttachmentPage = &wrongPage
	if _, err := fixture.store.ResolveCloudDSHTaskPlanRequirementSource(ctx, current, input); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("different attachment page reused an unrelated read receipt: %v", err)
	}
}
