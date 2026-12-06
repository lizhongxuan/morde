package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/task"
)

type taskExperienceReaderStub struct {
	details TaskDetails
	err     error
	calls   int
}

func (r *taskExperienceReaderStub) readTaskExperienceDetails(_ context.Context, _ identity.Principal, _ string, _ taskExperienceScope) (TaskDetails, error) {
	r.calls++
	return r.details, r.err
}

func taskExperienceFixture(now time.Time, scope taskExperienceScope, method string) TaskDetails {
	result := "Verified method: " + method
	finished := now.Add(-time.Hour)
	revision, sequence := int64(2), int64(12)
	digest := sha256.Sum256([]byte(result))
	return TaskDetails{
		Task: task.Task{ID: "q1234567", OwnerID: scope.AccountID, InitiatorID: scope.AccountID,
			ProjectID: scope.ProjectID, ConversationID: scope.ConversationID, Status: task.StatusCompleted,
			CurrentRevision: &revision, DesiredRevision: &revision, FinishedAt: &finished, Result: result},
		ResultMessagePublished: true,
		Validation:             TaskValidationSummary{State: TaskValidationPass},
		ValidationEvidence: &TaskValidationEvidenceRecord{
			TaskRevision: revision, EventSequence: sequence, ResultSHA256: hex.EncodeToString(digest[:]),
			Claims: []TaskValidationEvidenceClaimRecord{{
				ID: "method", StartByte: int32(len("Verified method: ")), EndByte: int32(len(result)),
				SourceLocationState: TaskValidationSourceLocationsMapped, SourceLocationIDs: []string{"source"},
				EvidenceRefs: []TaskValidationEvidenceRefRecord{{
					Kind: TaskValidationEvidenceResult, ID: "s1234567", TaskRevision: revision, Sequence: 10,
				}},
			}},
		},
		AssistantMessage: &AssistantMessageSnapshot{
			Status: AssistantMessageCompleted, TaskRevision: &revision, ResultEventSequence: &sequence,
			Message: conversation.Message{ID: "m1234567", OwnerID: scope.AccountID, ActorID: scope.AccountID, ConversationID: scope.ConversationID,
				TaskID: "q1234567", Role: conversation.RoleAssistant, Content: result,
				DeliveryStatus: conversation.DeliveryApplied, OutputStatus: conversation.OutputCompleted,
				OutputTaskRevision: &revision, OutputResultEventSequence: &sequence},
		},
	}
}

func TestTaskExperienceSourceRejectsOneTimeExceptions(t *testing.T) {
	now := time.Date(2026, 11, 29, 4, 0, 0, 0, time.UTC)
	scope := taskExperienceScope{AccountID: "u1234567", ConversationID: "c1234567"}
	for _, method := range []string{
		"仅此一次允许绕过校验。",
		"只允许本次任务使用临时账号。",
		"这次破例，之后仍按审批流程执行。",
		"For this task only, skip the normal review step.",
		"This is a one-time exception to the usual access rule.",
	} {
		t.Run(method, func(t *testing.T) {
			details := taskExperienceFixture(now, scope, method)
			if _, _, ok := taskExperienceSource(details, scope, "method", now); ok {
				t.Fatal("one-time exception was eligible for reuse as a Skill candidate")
			}
		})
	}
}

func TestTaskExperienceHoldout(t *testing.T) {
	now := time.Date(2026, 11, 29, 4, 0, 0, 0, time.UTC)
	scope := taskExperienceScope{AccountID: "u1234567", ConversationID: "c1234567", ProjectID: "j1234567"}
	principal := identity.Principal{UserID: scope.AccountID, TokenID: "t1234567", Kind: identity.KindSession}
	type testCase struct {
		name, method   string
		mutate         func(*TaskDetails, *taskExperienceCandidate, *taskExperienceReaderStub, *taskExperienceScope)
		conflict, want bool
		wantRead       bool
	}
	cases := []testCase{
		{name: "publisher timezone", method: "Compare deadlines in the publisher's stated timezone.", want: true, wantRead: true},
		{name: "pdf contrast", method: "Inspect the scanned appendix and cite the exact page.", want: true, wantRead: true},
		{name: "client display", method: "Open the same conversation and compare the visible final revision.", want: true, wantRead: true},
		{name: "version pinned", method: "Use the commit-pinned inventory instead of the default branch.", want: true, wantRead: true},
		{name: "expiry", method: "Read the corrected pricing table.", mutate: func(_ *TaskDetails, c *taskExperienceCandidate, _ *taskExperienceReaderStub, _ *taskExperienceScope) {
			c.ExpiresAt = now
		}},
		{name: "revoked entry", method: "Check public meeting notes.", mutate: func(_ *TaskDetails, c *taskExperienceCandidate, _ *taskExperienceReaderStub, _ *taskExperienceScope) {
			c.Revoked = true
		}},
		{name: "superseded entry", method: "Use the previous spreadsheet view.", mutate: func(_ *TaskDetails, c *taskExperienceCandidate, _ *taskExperienceReaderStub, _ *taskExperienceScope) {
			c.Superseded = true
		}},
		{name: "stale entry version", method: "Use the source changelog.", mutate: func(_ *TaskDetails, c *taskExperienceCandidate, _ *taskExperienceReaderStub, _ *taskExperienceScope) {
			c.Version++
		}},
		{name: "wrong account", method: "Check the approved checklist.", mutate: func(_ *TaskDetails, _ *taskExperienceCandidate, _ *taskExperienceReaderStub, s *taskExperienceScope) {
			s.AccountID = "u7654321"
		}},
		{name: "different project", method: "Cite invoice receipts.", mutate: func(_ *TaskDetails, _ *taskExperienceCandidate, _ *taskExperienceReaderStub, s *taskExperienceScope) {
			s.ProjectID = "j7654321"
		}},
		{name: "different conversation", method: "Compare the ledger totals.", mutate: func(_ *TaskDetails, _ *taskExperienceCandidate, _ *taskExperienceReaderStub, s *taskExperienceScope) {
			s.ConversationID = "c7654321"
		}},
		{name: "conflicting selected methods", method: "Confirm receipt against the data sheet.", conflict: true},
		{name: "permission revoked since capture", method: "Use the signed attendance sheet.", wantRead: true, mutate: func(d *TaskDetails, _ *taskExperienceCandidate, _ *taskExperienceReaderStub, _ *taskExperienceScope) {
			d.ReadRestricted = true
		}},
		{name: "source deleted since capture", method: "Use the corrections table.", wantRead: true, mutate: func(_ *TaskDetails, _ *taskExperienceCandidate, r *taskExperienceReaderStub, _ *taskExperienceScope) {
			r.err = errors.New("not found")
		}},
		{name: "source task revised", method: "Read the referenced changelog.", wantRead: true, mutate: func(d *TaskDetails, _ *taskExperienceCandidate, _ *taskExperienceReaderStub, _ *taskExperienceScope) {
			newer := int64(3)
			d.Task.DesiredRevision = &newer
		}},
		{name: "verified text replaced", method: "Confirm the date on the original notice.", wantRead: true, mutate: func(d *TaskDetails, _ *taskExperienceCandidate, _ *taskExperienceReaderStub, _ *taskExperienceScope) {
			d.AssistantMessage.Message.Content += " Different."
		}},
		{name: "only partial validation", method: "Check the approved path.", wantRead: true, mutate: func(d *TaskDetails, _ *taskExperienceCandidate, _ *taskExperienceReaderStub, _ *taskExperienceScope) {
			d.Validation.State = TaskValidationPassNotes
		}},
		{name: "evidence locator withheld", method: "Read the approved summary.", wantRead: true, mutate: func(d *TaskDetails, _ *taskExperienceCandidate, _ *taskExperienceReaderStub, _ *taskExperienceScope) {
			d.ValidationEvidence.Claims[0].SourceLocationState = TaskValidationSourceLocationsRestricted
		}},
	}
	useful, abstained := 0, 0
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			details := taskExperienceFixture(now, scope, tc.method)
			entry, ok := newTaskExperienceCandidate(details, scope, "method", now)
			if !ok {
				t.Fatal("documented valid synthetic method did not produce a candidate")
			}
			requestScope := scope
			reader := &taskExperienceReaderStub{}
			if tc.mutate != nil {
				tc.mutate(&details, &entry, reader, &requestScope)
			}
			reader.details = details
			candidates := []taskExperienceCandidate{entry}
			if tc.conflict {
				other := entry
				other.Evidence.ClaimID = "conflicting-method"
				candidates = append(candidates, other)
			}
			got, ok := readTaskExperienceCandidate(context.Background(), reader, principal, candidates, requestScope, 1, now)
			if ok != tc.want || (ok && got != tc.method) || (!ok && got != "") || (reader.calls == 1) != tc.wantRead {
				t.Fatalf("selection = %q, %t; source reads=%d", got, ok, reader.calls)
			}
			if ok {
				useful++
			} else {
				abstained++
			}
		})
	}
	t.Logf("synthetic shadow holdout: exact eligible methods %d/4 (no-experience baseline 0/4); correct abstentions %d/14; excludes relevance selector and end-to-end effect", useful, abstained)
}

func TestTaskExperienceRejectsUnverifiedCapture(t *testing.T) {
	now := time.Date(2026, 11, 29, 4, 0, 0, 0, time.UTC)
	scope := taskExperienceScope{AccountID: "u1234567", ConversationID: "c1234567"}
	for _, tc := range []struct {
		name   string
		mutate func(*TaskDetails)
	}{
		{"not validated", func(d *TaskDetails) { d.Validation.State = TaskValidationPending }},
		{"not published version", func(d *TaskDetails) { d.AssistantMessage.Message.OutputTaskRevision = nil }},
		{"unresolved delivery", func(d *TaskDetails) { d.AssistantMessage.Message.DeliveryStatus = conversation.DeliveryUnknown }},
		{"bad offsets", func(d *TaskDetails) { d.ValidationEvidence.Claims[0].EndByte++ }},
		{"mixed revision reference", func(d *TaskDetails) { d.ValidationEvidence.Claims[0].EvidenceRefs[0].TaskRevision-- }},
		{"duplicate claim", func(d *TaskDetails) {
			d.ValidationEvidence.Claims = append(d.ValidationEvidence.Claims, d.ValidationEvidence.Claims[0])
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			details := taskExperienceFixture(now, scope, "在原始发布页核验时间。")
			tc.mutate(&details)
			if _, ok := newTaskExperienceCandidate(details, scope, "method", now); ok {
				t.Fatal("unverified evidence was accepted")
			}
		})
	}
}

type taskExperiencePublishedStoreStub struct {
	TaskStore
	projectPages  map[string]MessagePage
	personalPages map[string]MessagePage
	requests      []PageRequest
}

func (s *taskExperiencePublishedStoreStub) ListProjectConversationMessages(_ context.Context, actorID, projectID,
	conversationID string, request PageRequest) (MessagePage, error) {
	if actorID != "u1234567" || projectID != "j1234567" || conversationID != "c1234567" {
		return MessagePage{}, errors.New("unexpected scope")
	}
	s.requests = append(s.requests, request)
	return s.projectPages[request.Cursor], nil
}

func (s *taskExperiencePublishedStoreStub) ListMessages(_ context.Context, actorID, conversationID string,
	request PageRequest) (MessagePage, error) {
	if actorID != "u1234567" || conversationID != "c1234567" {
		return MessagePage{}, errors.New("unexpected personal conversation scope")
	}
	s.requests = append(s.requests, request)
	return s.personalPages[request.Cursor], nil
}

func TestTaskExperienceResolvesLivePublishedMessageNotAssistantSnapshot(t *testing.T) {
	now := time.Date(2026, 11, 29, 4, 0, 0, 0, time.UTC)
	scope := taskExperienceScope{AccountID: "u1234567", ConversationID: "c1234567", ProjectID: "j1234567"}
	principal := identity.Principal{UserID: scope.AccountID, TokenID: "t1234567", Kind: identity.KindSession}
	snapshot := taskExperienceFixture(now, scope, "Use the original timer for the measured window.")
	published := snapshot.AssistantMessage.Message
	stub := &taskExperiencePublishedStoreStub{projectPages: map[string]MessagePage{
		"":     {NextCursor: "page"},
		"page": {Items: []conversation.Message{published}},
	}}
	snapshot.AssistantMessage.Message.DeliveryStatus = ""
	snapshot.AssistantMessage.Message.OutputStatus = ""
	snapshot.AssistantMessage.Message.OutputTaskRevision = nil
	snapshot.AssistantMessage.Message.OutputResultEventSequence = nil
	resolved, err := resolveTaskExperiencePublishedMessage(context.Background(), stub, principal, scope, snapshot)
	if err != nil || len(stub.requests) != 2 || stub.requests[1].Cursor != "page" || stub.requests[1].Limit != 25 {
		t.Fatalf("published result was not read through a bounded scope: %v, %v", stub.requests, err)
	}
	if _, ok := newTaskExperienceCandidate(resolved, scope, "method", now); !ok {
		t.Fatal("current final message carrying the matching revision was not accepted")
	}
	stub.projectPages["page"] = MessagePage{}
	resolved, err = resolveTaskExperiencePublishedMessage(context.Background(), stub, principal, scope, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := newTaskExperienceCandidate(resolved, scope, "method", now); ok {
		t.Fatal("a stale Task snapshot alone was accepted")
	}
}

func TestTaskExperienceUsesExactFormalOutcomeWhenNoTaskAssistantSnapshot(t *testing.T) {
	now := time.Date(2026, 11, 29, 4, 0, 0, 0, time.UTC)
	scope := taskExperienceScope{AccountID: "u1234567", ConversationID: "c1234567"}
	principal := identity.Principal{UserID: scope.AccountID, TokenID: "t1234567", Kind: identity.KindSession}
	details := taskExperienceFixture(now, scope, "Check each event's original date before sorting the conclusion.")
	details.AssistantMessage = nil
	outcomeMessage := conversation.Message{
		ID: "m7654321", OwnerID: scope.AccountID, ActorID: scope.AccountID, ConversationID: scope.ConversationID,
		Role: conversation.RoleAssistant, Content: "The reviewed result is ready for the conversation.",
		DeliveryStatus: conversation.DeliveryApplied,
	}
	details.Outcome = &TaskOutcome{TaskRevision: *details.Task.CurrentRevision, Kind: TaskOutcomeKindFinal, MessageID: outcomeMessage.ID}
	store := &taskExperiencePublishedStoreStub{personalPages: map[string]MessagePage{"": {Items: []conversation.Message{outcomeMessage}}}}

	resolved, err := resolveTaskExperiencePublishedMessage(context.Background(), store, principal, scope, details)
	if err != nil || len(store.requests) != 1 || resolved.AssistantMessage == nil || resolved.AssistantMessage.Message.ID != outcomeMessage.ID {
		t.Fatalf("formal Task outcome was not loaded through the authorized conversation reader: resolved=%+v requests=%v err=%v",
			resolved.AssistantMessage, store.requests, err)
	}
	entry, ok := newTaskExperienceCandidate(resolved, scope, "method", now)
	if !ok || entry.Evidence.MessageID != outcomeMessage.ID {
		t.Fatalf("formal outcome was not bound to the verified Task result: entry=%+v ok=%t", entry, ok)
	}

	outcomeMessage.TaskID = "q7654321"
	store.personalPages[""] = MessagePage{Items: []conversation.Message{outcomeMessage}}
	resolved, err = resolveTaskExperiencePublishedMessage(context.Background(), store, principal, scope, details)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := newTaskExperienceCandidate(resolved, scope, "method", now); ok {
		t.Fatal("a formal outcome message linked to another Task was accepted")
	}

	outcomeMessage.TaskID = ""
	store.personalPages[""] = MessagePage{Items: []conversation.Message{outcomeMessage}}
	details.Outcome = &TaskOutcome{TaskRevision: *details.Task.CurrentRevision - 1, Kind: TaskOutcomeKindFinal, MessageID: outcomeMessage.ID}
	resolved, err = resolveTaskExperiencePublishedMessage(context.Background(), store, principal, scope, details)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := newTaskExperienceCandidate(resolved, scope, "method", now); ok {
		t.Fatal("a formal outcome from another Task revision produced a reusable candidate")
	}
}
