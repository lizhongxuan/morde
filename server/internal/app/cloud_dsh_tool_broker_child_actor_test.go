package app

import (
	"context"
	"testing"

	"morde/server/internal/domain"
)

func TestCloudDSHToolCallProgressPreservesValidatedChildActor(t *testing.T) {
	_, _, current, _, original := newCloudDSHPlanStepReadFixture(t)
	for _, test := range []struct {
		name, actor, root string
		wantOK            bool
	}{
		{"legacy root", current.AgentSessionID, "", true},
		{"explicit root", current.AgentSessionID, current.AgentSessionID, true},
		{"child of root", "child_session_1", current.AgentSessionID, true},
		{"child without root", "child_session_1", "", false},
		{"child with wrong root", "child_session_1", "other_session", false},
		{"missing actor", "", current.AgentSessionID, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			call := original
			fence := *original.TaskFence
			fence.AgentSessionID = test.actor
			fence.AgentRootSessionID = test.root
			call.TaskFence = &fence
			ctx := withCloudDSHToolActivity(context.Background(), current, call, nil)
			progress, err := cloudDSHToolCallProgress(ctx, current, call)
			if test.wantOK && (err != nil || progress.AgentSessionID != test.actor) {
				t.Fatalf("actor progress=%+v err=%v", progress, err)
			}
			if !test.wantOK && domain.CodeOf(err) != domain.CodeInvalidState {
				t.Fatalf("untrusted actor accepted: %+v err=%v", progress, err)
			}
		})
	}
}
