package worker

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"morde/server/internal/app"
)

type stagedReplyRouteStub struct {
	*routeWorkerStub
	active   bool
	complete bool
	starts   int
	batches  int
}

func (s *stagedReplyRouteStub) BeginMainAgentTurnPrivacyFence(context.Context, app.ConversationRouteClaim,
	*app.ConversationRoutePersonalPreferenceSnapshot) error {
	return nil
}

func (s *stagedReplyRouteStub) CheckExistingMainAgentTurnPrivacyFence(context.Context, app.ConversationRouteClaim) (bool, error) {
	return false, nil
}

func (s *stagedReplyRouteStub) BeginMainAgentReplyDelivery(context.Context, app.ConversationRouteClaim,
	app.ConversationRouteSnapshot, string) error {
	s.starts++
	s.active = true
	return nil
}

func (s *stagedReplyRouteStub) DeliverNextMainAgentReply(context.Context, app.ConversationRouteClaim) (bool, bool, error) {
	if !s.active {
		return false, false, nil
	}
	s.batches++
	return true, s.complete, nil
}

func (s *stagedReplyRouteStub) BlockMainAgentReplyDelivery(context.Context, app.ConversationRouteClaim, string,
	app.MainAgentReplyBlockReason) (bool, error) {
	if !s.active {
		return false, nil
	}
	s.active = false
	return true, nil
}

func TestConversationRouteResumesStagedReplyBeforeModel(t *testing.T) {
	worker, base := newRouteWorkerTest(t)
	base.claim.ExecutionVersion = app.ConversationRouteExecutionVersionMainAgent
	base.claim.MainAgentToolsEnabled = true
	base.claim.ProgressContractVersion = 1
	store := &stagedReplyRouteStub{routeWorkerStub: base, active: true}
	worker.options.Actions = store
	if found, err := worker.RunOnce(context.Background()); err != nil || !found {
		t.Fatalf("resume: found=%t err=%v", found, err)
	}
	if store.batches != 1 || base.resolves != 0 || base.classifies != 0 || base.deferred != 1 {
		t.Fatalf("resumption dispatched model work: batches=%d resolves=%d classifies=%d deferred=%d",
			store.batches, base.resolves, base.classifies, base.deferred)
	}
	store.complete = true
	if found, err := worker.RunOnce(context.Background()); err != nil || !found || store.batches != 2 || base.deferred != 1 {
		t.Fatalf("finish: found=%t err=%v batches=%d deferred=%d", found, err, store.batches, base.deferred)
	}
}

func TestConversationRouteStartsOnlyInternalStagedReplyDecision(t *testing.T) {
	worker, base := newRouteWorkerTest(t)
	base.claim.ExecutionVersion = app.ConversationRouteExecutionVersionMainAgent
	base.claim.MainAgentToolsEnabled = true
	base.claim.ProgressContractVersion = 1
	base.decision = app.ConversationRouteDecision{Action: app.ConversationRouteReply, ReplyStageID: "reply_" + strings.Repeat("a", 64)}
	store := &stagedReplyRouteStub{routeWorkerStub: base, complete: true}
	worker.options.Actions = store
	if found, err := worker.RunOnce(context.Background()); err != nil || !found || store.starts != 1 || store.batches != 1 {
		t.Fatalf("start: found=%t err=%v starts=%d batches=%d", found, err, store.starts, store.batches)
	}
	encoded, err := json.Marshal(base.decision)
	if err != nil || strings.Contains(string(encoded), "reply_") || strings.Contains(string(encoded), "ReplyStageID") {
		t.Fatalf("internal stage leaked into serialized decision: %s err=%v", encoded, err)
	}
	parsed := app.ParseMainConversationRouteDecisionForContext(`{"action":"reply","reply":"ok","ReplyStageID":"reply_forged"}`,
		app.ConversationRouteContext{})
	if parsed.ReplyStageID != "" || !parsed.InvalidOutput {
		t.Fatalf("model set an internal reply stage: %+v", parsed)
	}
}
