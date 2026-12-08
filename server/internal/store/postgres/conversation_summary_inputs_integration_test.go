package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

func TestConversationSummaryInputPagesKeepLongSourcesAndExcludeSuppressedDescendants(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	routeAsNew := func(clientID, content string) app.ConversationRouteClaim {
		claim := f.receive(t, clientID, content, app.ConversationRoutingInput{})
		snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, claim)
		if err != nil {
			t.Fatal(err)
		}
		snapshot.Context.ModelID = "p1234567"
		if err := f.store.ApplyConversationRoute(ctx, claim, snapshot, app.ConversationRouteDecision{
			Action: app.ConversationRouteReply, Reply: "历史回应：" + clientID,
		}); err != nil {
			t.Fatal(err)
		}
		return claim
	}
	allowed := routeAsNew("summary-input-old-1", "保留这条历史消息。")
	suppressed := routeAsNew("summary-input-old-2", "这条已抑制消息不得进入摘要。")
	longText := strings.Repeat("中文历史内容。", 1500)
	longSource := routeAsNew("summary-input-old-3", longText)
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO personal_history_suppressions(service_instance_id,owner_id,message_id)
VALUES ($1::uuid,$2,$3)`, f.instanceID, f.ownerID, suppressed.Message.ID); err != nil {
		t.Fatal(err)
	}
	results := resultAggregationFixture{store: f.store, ownerID: f.ownerID, conversation: f.conversation}
	firstResult, secondResult := results.createTask(t, f.ownerID, "first summary task"), results.createTask(t, f.ownerID, "second summary task")
	if !results.complete(t, &firstResult, "first confirmed task result") || !results.complete(t, &secondResult, "second confirmed task result") {
		t.Fatal("confirmed task results were not queued")
	}
	results.runNextReview(t)

	childClientID, currentClientID := "summary-input-child", "summary-input-current"
	childHash := sha256.Sum256([]byte(childClientID))
	child, _, err := f.store.AcceptConversationMessage(ctx, app.ConversationMessageReceipt{
		Message: conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: f.ownerID, ActorID: f.ownerID,
			ConversationID: f.conversation.ID, Role: conversation.RoleUser, Content: "因果后代不能仅按较小序号纳入摘要。"},
		ServiceInstanceID: f.instanceID, ClientID: childClientID, RequestHash: childHash[:],
		Input: app.ConversationRoutingInput{PreviousClientMessageID: currentClientID}, Authorization: f.authorization,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.pool.Exec(ctx, `UPDATE conversation_message_routes SET execution_version=1 WHERE message_id=$1`, child.ID); err != nil {
		t.Fatalf("prepare summary descendant on the legacy route handler: %v", err)
	}
	if _, found, err := f.store.ClaimConversationRoute(ctx, "summary-child-held", time.Minute); err != nil || !found {
		t.Fatalf("claim early-sequence descendant: found=%t err=%v", found, err)
	}
	current := f.receive(t, currentClientID, "继续处理。", app.ConversationRoutingInput{})

	var cursor *app.ConversationSummaryInputCursor
	parts := make(map[string][]string)
	taskResultIDs := make(map[string]bool)
	assistantReplies := 0
	for pageIndex := 0; pageIndex < 16; pageIndex++ {
		page, err := f.store.LoadConversationSummaryInputPage(ctx, app.ConversationSummaryInputPageRequest{
			Claim: current, ContextWindowTokens: 4096, Cursor: cursor,
		})
		if err != nil {
			t.Fatal(err)
		}
		if page.Identity.ConversationID != current.Message.ConversationID || page.BoundarySequence != current.Message.Sequence-1 || page.Head.Version != 0 {
			t.Fatalf("summary page fence = %+v", page)
		}
		for _, source := range page.Sources {
			parts[source.Source.ID] = append(parts[source.Source.ID], source.Content)
			if source.Role == string(conversation.RoleAssistant) && strings.HasPrefix(source.Content, "历史回应：") {
				assistantReplies++
			}
			if source.Source.Kind == app.ConversationSummarySourceTask {
				taskResultIDs[source.Source.ID] = true
			}
			if source.Source.ID == longSource.Message.ID {
				want := sha256.Sum256([]byte(longText))
				if !bytes.Equal(source.Source.SHA256, want[:]) {
					t.Fatalf("long source proof changed: %x", source.Source.SHA256)
				}
			}
		}
		if page.Next == nil {
			break
		}
		cursor = page.Next
		if pageIndex == 15 {
			t.Fatal("summary input pagination did not terminate")
		}
	}
	if strings.Join(parts[longSource.Message.ID], "") != longText {
		t.Fatal("long conversation message was truncated or reordered across summary pages")
	}
	if len(parts[allowed.Message.ID]) == 0 || len(parts[suppressed.Message.ID]) != 0 || len(parts[child.ID]) != 0 {
		t.Fatalf("summary source visibility: allowed=%t suppressed=%t descendant=%t", len(parts[allowed.Message.ID]) > 0,
			len(parts[suppressed.Message.ID]) > 0, len(parts[child.ID]) > 0)
	}
	if !taskResultIDs[firstResult.ID] || !taskResultIDs[secondResult.ID] {
		t.Fatalf("published task result sources were omitted: %v", taskResultIDs)
	}
	if assistantReplies < 3 {
		t.Fatalf("ordinary assistant route replies were omitted: included=%d", assistantReplies)
	}
}

func TestConversationSummaryInputIncludesUnresolvedPredecessorWithoutMarkingItComplete(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	const predecessorClientID = "summary-pending-predecessor"
	predecessor := f.receive(t, predecessorClientID, "整理这份材料并说明风险。", app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, predecessor)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = "p1234567"
	if err := f.store.ApplyConversationRoute(ctx, predecessor, snapshot, app.ConversationRouteDecision{
		Action: app.ConversationRouteClarify, Question: "请确认你需要的风险分析范围。",
	}); err != nil {
		t.Fatal(err)
	}
	current := f.receive(t, "summary-pending-current", "先继续处理其他部分。", app.ConversationRoutingInput{
		PreviousClientMessageID: predecessorClientID,
	})
	page, err := f.store.LoadConversationSummaryInputPage(ctx, app.ConversationSummaryInputPageRequest{
		Claim: current, ContextWindowTokens: 4096,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !page.PendingPredecessor {
		t.Fatal("summary input did not retain the unresolved predecessor state")
	}
	userRequest, assistantClarification := false, false
	for _, source := range page.Sources {
		userRequest = userRequest || source.Source.ID == predecessor.Message.ID && source.Role == string(conversation.RoleUser) &&
			source.Content == predecessor.Message.Content
		assistantClarification = assistantClarification || source.Role == string(conversation.RoleAssistant) &&
			source.Content == "请确认你需要的风险分析范围。"
	}
	if !userRequest || !assistantClarification {
		t.Fatalf("summary input lost the unresolved request or its clarification: pending=%t sources=%+v",
			page.PendingPredecessor, page.Sources)
	}
	proofs, err := app.ConversationSummaryPromptProofs(page.Sources)
	if err != nil {
		t.Fatal(err)
	}
	commitRouteTestSummary(t, f, current, page.Head.Version, "材料请求仍待用户确认。", proofs, page.PendingPredecessor)
}

func TestConversationRouteRetainsPendingOriginalWhenSummaryOmitsIt(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	const previousClient = "summary-original-predecessor"
	const requirement = "提交之前必须由蓝组复核。"
	const summary = "材料请求仍待用户确认。"
	original := strings.Repeat("历史内容。", 2601) + requirement + strings.Repeat("继续处理。", 2600)
	previous := f.receive(t, previousClient, original, app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, previous)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.ApplyConversationRoute(ctx, previous, snapshot, app.ConversationRouteDecision{
		Action: app.ConversationRouteClarify, Question: "请确认处理范围。",
	}); err != nil {
		t.Fatal(err)
	}
	current := f.receive(t, "summary-original-current", "继续处理，保留原先的提交限制。", app.ConversationRoutingInput{
		PreviousClientMessageID: previousClient,
	})
	page, err := f.store.LoadConversationSummaryInputPage(ctx, app.ConversationSummaryInputPageRequest{
		Claim: current, ContextWindowTokens: 32_768,
	})
	if err != nil {
		t.Fatal(err)
	}
	quote := page.Predecessor
	digest := sha256.Sum256([]byte(original))
	if !page.PendingPredecessor || quote == nil || quote.MessageID != previous.Message.ID ||
		quote.Sequence != previous.Message.Sequence || quote.SHA256 != hex.EncodeToString(digest[:]) ||
		quote.ContentBytes != int64(len(original)) || !quote.Truncated || quote.StartByte <= 0 ||
		quote.EndByte >= quote.ContentBytes || quote.EndByte <= quote.StartByte ||
		len(quote.Quote) > app.MaxConversationPredecessorQuoteBytes || !utf8.ValidString(quote.Quote) ||
		original[quote.StartByte:quote.EndByte] != quote.Quote || !strings.Contains(quote.Quote, requirement) {
		t.Fatalf("pending original does not match its bounded UTF-8 range: %+v", quote)
	}
	baseline := page.Head.Version
	sources := page.Sources
	for page.Next != nil {
		page, err = f.store.LoadConversationSummaryInputPage(ctx, app.ConversationSummaryInputPageRequest{
			Claim: current, ContextWindowTokens: 32_768, Cursor: page.Next,
		})
		if err != nil || page.Predecessor == nil || *page.Predecessor != *quote {
			t.Fatalf("original changed across pages: err=%v", err)
		}
		sources = append(sources, page.Sources...)
	}
	proofs, err := app.ConversationSummaryPromptProofs(sources)
	if err != nil || len(proofs) < 2 || proofs[0].ID != quote.MessageID {
		t.Fatalf("long original and its following clarification need separate input proofs: count=%d err=%v", len(proofs), err)
	}
	commitRouteTestSummary(t, f, current, baseline, summary, proofs[:1], page.PendingPredecessor)
	snapshot, err = f.store.LoadConversationRouteSnapshot(ctx, current)
	if err != nil || snapshot.Summary == nil {
		t.Fatalf("load committed summary: present=%t err=%v", snapshot.Summary != nil, err)
	}
	document, err := app.OpenConversationSummary(testConversationSummarySealer(t), *snapshot.Summary)
	if err != nil || document.Text != summary || document.Predecessor == nil || *document.Predecessor != *quote ||
		bytes.Contains(snapshot.Summary.Ciphertext, []byte(requirement)) {
		t.Fatalf("summary did not retain the independently sealed original: has original=%t err=%v", document.Predecessor != nil, err)
	}
	page, err = f.store.LoadConversationSummaryInputPage(ctx, app.ConversationSummaryInputPageRequest{
		Claim: current, ContextWindowTokens: 32_768,
	})
	if err != nil || page.Head.Version != 1 || page.Predecessor == nil || *page.Predecessor != *quote || len(page.Sources) == 0 {
		t.Fatalf("subsequent compaction pages changed the original after its covered rows were removed: version=%d sources=%d err=%v",
			page.Head.Version, len(page.Sources), err)
	}
	for _, source := range page.Sources {
		if source.Source.ID == quote.MessageID {
			t.Fatal("covered original should not be sent to the model again as a summary input")
		}
	}
	value := snapshot.Context
	value.SummaryText = document.Text
	value.History = app.ConversationRouteHistoryWithoutSummarySources(value.History, snapshot.Summary.Sources)
	value.SummarySourceRefs, value.SummarySourceRefsCount, value.SummarySourceRefsIncomplete, err =
		app.ProjectConversationRouteSummarySourceReferences(snapshot.Summary.Sources, snapshot.Summary.SourcesSHA256)
	if err != nil {
		t.Fatalf("project summary source references: %v", err)
	}
	request, err := app.ConversationRouteModelRequest(value)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(request.Input[0].Text, requirement) || !strings.Contains(request.Input[0].Text, `"history_incomplete":true`) ||
		!strings.Contains(request.Instructions, "morde_current_conversation_history_search") {
		t.Fatalf("routing lost the middle constraint from %s after the summary omitted it", previous.Message.ID)
	}
	value.HistoryIncomplete, value.ModelID = true, current.Input.ModelID
	metadata := value.PendingPredecessor.WithoutQuote()
	value.PendingPredecessor = &metadata
	checkFence := func() error {
		return f.store.WithTx(ctx, func(tx pgx.Tx) error {
			return checkConversationRouteModelFence(ctx, tx, app.ConversationRouteModelFence{Claim: current, Context: value}, value.ModelID, f.store.operationResultSealer.Load())
		})
	}
	if err := checkFence(); err != nil {
		t.Fatalf("verified metadata-only projection rejected: %v", err)
	}
	metadata.SHA256 = strings.Repeat("a", 64)
	if err := checkFence(); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("tampered original proof did not fail authorization: %v", err)
	}
	metadata = quote.WithoutQuote()
	const nextSummary = "前序要求仍待确认，澄清已发送。"
	commitRouteTestSummary(t, f, current, page.Head.Version, nextSummary, proofs, page.PendingPredecessor)
	newSnapshot, err := f.store.LoadConversationRouteSnapshot(ctx, current)
	if err != nil || newSnapshot.Summary == nil || newSnapshot.Summary.Version != 2 {
		t.Fatalf("repeated compaction did not advance the summary: err=%v", err)
	}
	document, err = app.OpenConversationSummary(testConversationSummarySealer(t), *newSnapshot.Summary)
	if err != nil || document.Text != nextSummary || document.Predecessor == nil || *document.Predecessor != *quote {
		t.Fatalf("repeated compaction changed the original: err=%v", err)
	}
	if err := checkFence(); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("prior summary version remained dispatchable: %v", err)
	}
	value = newSnapshot.Context
	value.HistoryIncomplete, value.ModelID, value.SummaryText = true, current.Input.ModelID, document.Text
	value.History = app.ConversationRouteHistoryWithoutSummarySources(value.History, newSnapshot.Summary.Sources)
	value.SummarySourceRefs, value.SummarySourceRefsCount, value.SummarySourceRefsIncomplete, err =
		app.ProjectConversationRouteSummarySourceReferences(newSnapshot.Summary.Sources, newSnapshot.Summary.SourcesSHA256)
	if err != nil {
		t.Fatalf("project updated summary source references: %v", err)
	}
	value.PendingPredecessor = &metadata
	if err := checkFence(); err != nil {
		t.Fatalf("updated summary version did not authorize the unchanged proof: %v", err)
	}
	failed := prepareRouteTestSummaryCommit(t, f, current, newSnapshot.Summary.Version, "不应发布的摘要。", proofs, true)
	if failed.Predecessor == nil {
		t.Fatal("replacement summary did not obtain its original source proof")
	}
	failed.Predecessor.SHA256 = strings.Repeat("a", 64)
	if err := f.store.CommitConversationSummary(ctx, failed); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("summary with changed predecessor proof should be rejected: %v", err)
	}
	if err := f.store.ReleaseConversationSummaryOperation(ctx, app.ConversationSummaryOperationRelease{
		Claim: current, OperationID: failed.OperationID, LeaseOwner: failed.LeaseOwner, LeaseVersion: failed.LeaseVersion, State: "failed",
	}); err != nil {
		t.Fatal(err)
	}
	if err := checkFence(); err != nil {
		t.Fatalf("failed compaction changed the prior valid summary: %v", err)
	}
	if _, err := f.store.pool.Exec(ctx, `INSERT INTO personal_history_suppressions(service_instance_id,owner_id,message_id)
 VALUES ($1::uuid,$2,$3)`, f.instanceID, f.ownerID, previous.Message.ID); err != nil {
		t.Fatal(err)
	}
	snapshot, err = f.store.LoadConversationRouteSnapshot(ctx, current)
	if err != nil || snapshot.Summary != nil || snapshot.Context.PendingPredecessor != nil || !snapshot.Context.PendingPredecessorUnavailable {
		t.Fatalf("suppressed predecessor survived the authorization reread: summary=%t quote=%t unavailable=%t err=%v", snapshot.Summary != nil,
			snapshot.Context.PendingPredecessor != nil, snapshot.Context.PendingPredecessorUnavailable, err)
	}
	if err := checkFence(); domain.CodeOf(err) != domain.CodeConflict {
		t.Fatalf("pre-suppression route evidence remained dispatchable: %v", err)
	}
	request, err = app.ConversationRouteModelRequest(snapshot.Context)
	if err != nil || !strings.Contains(request.Input[0].Text, `"pending_predecessor_unavailable":true`) ||
		strings.Contains(request.Input[0].Text, "历史内容。") || strings.Contains(request.Input[0].Text, requirement) {
		t.Fatalf("suppressed predecessor was projected through another route field or lacked the missing-evidence signal: err=%v", err)
	}
	var persisted string
	if err := f.store.pool.QueryRow(ctx, `SELECT content FROM conversation_messages WHERE id=$1`, previous.Message.ID).Scan(&persisted); err != nil || persisted != original {
		t.Fatalf("summary changed the original message: err=%v", err)
	}
}

func TestConversationRoutePendingOriginalFollowsTaskRevision(t *testing.T) {
	f := newRouteActionsTestFixture(t)
	ctx := context.Background()
	const oldRequest = "报告完成后提交给蓝组。"
	const newRequest = "改成提交给红组。"
	root := f.receive(t, "pending-original-root", oldRequest, app.ConversationRoutingInput{})
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Context.ModelID = root.Input.ModelID
	if err := f.store.ApplyConversationRoute(ctx, root, snapshot, app.ConversationRouteDecision{Action: app.ConversationRouteNew}); err != nil {
		t.Fatal(err)
	}
	claimed, found, err := f.store.ClaimNextTask(ctx, "pending-original-task", time.Minute)
	if err != nil || !found || claimed.Status != task.StatusRunning {
		t.Fatalf("claim predecessor Task: found=%t status=%s err=%v", found, claimed.Status, err)
	}
	follow := f.receive(t, "pending-original-old-follow", "这份报告继续处理。", app.ConversationRoutingInput{
		PreviousClientMessageID: root.Message.ClientMessageID,
	})
	snapshot, err = f.store.LoadConversationRouteSnapshot(ctx, follow)
	if err != nil || snapshot.Context.PendingPredecessor == nil || snapshot.Context.PendingPredecessor.Quote != oldRequest ||
		snapshot.Context.PendingPredecessor.TaskID != claimed.ID || snapshot.Context.PendingPredecessor.TaskRevision != 0 {
		t.Fatalf("current Task did not expose its original request: predecessor=%+v err=%v", snapshot.Context.PendingPredecessor, err)
	}
	update := f.receive(t, "pending-original-change", newRequest, app.ConversationRoutingInput{ReferenceTaskID: claimed.ID})
	change, err := f.store.LoadConversationRouteSnapshot(ctx, update)
	if err != nil {
		t.Fatal(err)
	}
	change.Context.ModelID = update.Input.ModelID
	if err := f.store.ApplyConversationRoute(ctx, update, change, app.ConversationRouteDecision{
		Action: app.ConversationRouteUpdate, TaskID: claimed.ID, ExpectedRevision: 0,
	}); err != nil {
		t.Fatal(err)
	}
	stale, err := f.store.LoadConversationRouteSnapshot(ctx, follow)
	if err != nil || stale.Context.PendingPredecessor != nil || !stale.Context.PendingPredecessorUnavailable {
		t.Fatalf("superseded Task revision supplied a live quote: predecessor=%+v unavailable=%t err=%v",
			stale.Context.PendingPredecessor, stale.Context.PendingPredecessorUnavailable, err)
	}
	request, err := app.ConversationRouteModelRequest(stale.Context)
	if err != nil || strings.Contains(request.Input[0].Text, oldRequest) {
		t.Fatalf("stale original remained in the pending route prompt: err=%v", err)
	}
	follow = f.receive(t, "pending-original-new-follow", "按修改继续。", app.ConversationRoutingInput{
		PreviousClientMessageID: update.Message.ClientMessageID,
	})
	snapshot, err = f.store.LoadConversationRouteSnapshot(ctx, follow)
	quote := snapshot.Context.PendingPredecessor
	if err != nil || quote == nil || quote.MessageID != update.Message.ID || quote.Quote != newRequest ||
		quote.TaskID != claimed.ID || quote.TaskRevision != 1 {
		t.Fatalf("revised request was not available from its active intent: quote=%+v err=%v", quote, err)
	}
}

func TestProjectConversationPendingOriginalRejectsOtherActor(t *testing.T) {
	f := newProjectAttachmentFixture(t)
	ctx := context.Background()
	const secret = "仅发给项目所有者的待确认要求"
	issue := func(actor identity.Principal, clientID, previousClientID, content string) app.ConversationRouteClaim {
		t.Helper()
		token, err := f.store.GetTokenByID(ctx, actor.TokenID)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256([]byte(clientID))
		message, _, err := f.store.AcceptConversationMessage(ctx, app.ConversationMessageReceipt{
			Message: conversation.Message{ID: mustID(t, domain.NewMessageID), OwnerID: f.owner.UserID, ActorID: actor.UserID,
				ConversationID: f.conversationID, Role: conversation.RoleUser, Content: content},
			ServiceInstanceID: f.instanceID, ClientID: clientID, RequestHash: digest[:],
			Input:         app.ConversationRoutingInput{ProjectID: f.projectID, PreviousClientMessageID: previousClientID},
			Authorization: task.Authorization{Kind: string(identity.KindSession), TokenID: token.ID, Version: 1, ExpiresAt: &token.ExpiresAt},
		})
		if err != nil {
			t.Fatal(err)
		}
		return claimCausalMessage(t, f.store, message.ID)
	}
	previous := issue(f.owner, "other-actor-pending-original", "", secret)
	snapshot, err := f.store.LoadConversationRouteSnapshot(ctx, previous)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.ApplyConversationRoute(ctx, previous, snapshot, app.ConversationRouteDecision{
		Action: app.ConversationRouteClarify, Question: "请确认交付范围。",
	}); err != nil {
		t.Fatal(err)
	}
	current := issue(f.member, "other-actor-pending-follow", previous.Message.ClientMessageID, "按之前的要求继续。")
	snapshot, err = f.store.LoadConversationRouteSnapshot(ctx, current)
	if err != nil || !snapshot.PreviousMissing || snapshot.Context.PendingPredecessor != nil {
		t.Fatalf("pending original crossed actor scope: missing=%t quote=%t err=%v",
			snapshot.PreviousMissing, snapshot.Context.PendingPredecessor != nil, err)
	}
	request, err := app.ConversationRouteModelRequest(snapshot.Context)
	if err != nil || strings.Contains(request.Input[0].Text, secret) || strings.Contains(request.Input[0].Text, previous.Message.ID) {
		t.Fatalf("routing exposed the original or its identity to a different actor: err=%v", err)
	}
	page, err := f.store.LoadConversationSummaryInputPage(ctx, app.ConversationSummaryInputPageRequest{Claim: current, ContextWindowTokens: 4096})
	if domain.CodeOf(err) != domain.CodeConflict || page.Predecessor != nil {
		t.Fatalf("summary read did not fail closed for the other actor: quote=%t err=%v", page.Predecessor != nil, err)
	}
}

func TestProjectConversationSummaryInputSharesOnlyProvenMemberHistory(t *testing.T) {
	f := newProjectAttachmentFixture(t)
	ctx := context.Background()
	results := resultAggregationFixture{store: f.store, ownerID: f.owner.UserID,
		conversation: conversation.Conversation{ID: f.conversationID, OwnerID: f.owner.UserID, ProjectID: f.projectID}}
	first, second := results.createTask(t, f.owner.UserID, "first shared summary task"),
		results.createTask(t, f.owner.UserID, "second shared summary task")
	if !results.complete(t, &first, "first shared confirmed result") || !results.complete(t, &second, "second shared confirmed result") {
		t.Fatal("shared task results were not queued")
	}
	results.runNextReview(t)
	pendingTask := results.createTask(t, f.owner.UserID, "unpublished owner task")
	claim := projectHistoryClaim(t, f, "project-summary-input-current")
	page, err := f.store.LoadConversationSummaryInputPage(ctx, app.ConversationSummaryInputPageRequest{
		Claim: claim, ContextWindowTokens: 4096,
	})
	if err != nil {
		t.Fatal(err)
	}
	if page.Identity.ScopeKind != app.ConversationSummaryProjectScope || page.Identity.ActorID != f.member.UserID {
		t.Fatalf("project summary scope = %+v", page.Identity)
	}
	sharedResults := make(map[string]bool)
	for _, source := range page.Sources {
		if source.Source.Kind == app.ConversationSummarySourceTask {
			sharedResults[source.Source.ID] = true
		}
		if source.Source.ID == pendingTask.UserMessageID {
			t.Fatal("unpublished project task history entered shared summary input")
		}
	}
	if !sharedResults[first.ID] || !sharedResults[second.ID] {
		t.Fatalf("proven project task results were omitted: %v", sharedResults)
	}
}
