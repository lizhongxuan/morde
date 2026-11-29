package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

func TestPostgresTaskExperienceShadowScopeAndRetirement(t *testing.T) {
	ctx := context.Background()
	store, _ := newTemporaryStore(t)
	owner := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	other := createPreRetirementTestUser(t, store, 8, 20_000, 40_000)
	value, record := scheduleOriginDeliveryValues(t, owner.ID, "", "experience-shadow")
	created, replay, err := store.CreateSchedule(ctx, value, record)
	if err != nil || replay {
		t.Fatalf("create source task schedule: replay=%t err=%v", replay, err)
	}
	_, claimed := startScheduleDeliveryRun(t, store, created)
	const result = "Synthetic verified method: compare the original event dates."
	finishScheduleDeliveryRun(t, store, claimed, result, task.StatusCompleted)
	details, err := store.GetTask(ctx, claimed.ID, owner.ID)
	if err != nil || details.Task.FinishedAt == nil || details.AssistantMessage == nil ||
		details.AssistantMessage.TaskRevision == nil || details.AssistantMessage.ResultEventSequence == nil {
		t.Fatalf("read published synthetic source: snapshot=%#v err=%v", details.AssistantMessage, err)
	}
	digest := sha256.Sum256([]byte(result))
	scope := app.TaskExperienceScope{AccountID: owner.ID, ConversationID: claimed.ConversationID}
	evidence := app.TaskExperienceEvidence{TaskID: claimed.ID, TaskRevision: *details.AssistantMessage.TaskRevision,
		ResultSequence: *details.AssistantMessage.ResultEventSequence, ResultSHA256: hex.EncodeToString(digest[:]),
		MessageID: details.AssistantMessage.Message.ID, ClaimID: "synthetic-method"}
	entry := app.TaskExperienceRecord{Scope: scope, Evidence: evidence, ExpiresAt: details.Task.FinishedAt.Add(time.Hour), Version: 1}
	if didSave, err := store.SaveTaskExperienceShadow(ctx, entry); !didSave || err != nil {
		t.Fatalf("save exact published reference: saved=%t err=%v", didSave, err)
	}
	if didSave, err := store.SaveTaskExperienceShadow(ctx, entry); didSave || err != nil {
		t.Fatalf("duplicate capture should not change the row version: saved=%t err=%v", didSave, err)
	}
	if read, exists, err := store.LoadTaskExperienceShadow(ctx, scope, evidence); !exists || err != nil || read.Version != 1 ||
		read.Scope != scope || read.Evidence != evidence {
		t.Fatalf("load scoped reference: exists=%t value=%#v err=%v", exists, read, err)
	}
	foreign := scope
	foreign.AccountID = other.ID
	if _, exists, err := store.LoadTaskExperienceShadow(ctx, foreign, evidence); exists || err != nil {
		t.Fatalf("foreign account should not read: exists=%t err=%v", exists, err)
	}
	if retired, err := store.RetireTaskExperienceShadow(ctx, foreign, evidence, 1, false); retired || err != nil {
		t.Fatalf("foreign account should not revoke: retired=%t err=%v", retired, err)
	}
	if retired, err := store.RetireTaskExperienceShadow(ctx, scope, evidence, 2, false); retired || err != nil {
		t.Fatalf("unexpected version changed a record: retired=%t err=%v", retired, err)
	}
	if retired, err := store.RetireTaskExperienceShadow(ctx, scope, evidence, 1, false); !retired || err != nil {
		t.Fatalf("retire scoped reference: retired=%t err=%v", retired, err)
	}
	if _, exists, err := store.LoadTaskExperienceShadow(ctx, scope, evidence); exists || err != nil {
		t.Fatalf("revoked reference must abstain: exists=%t err=%v", exists, err)
	}
	if didSave, err := store.SaveTaskExperienceShadow(ctx, entry); didSave || err != nil {
		t.Fatalf("revoked reference cannot be recaptured: saved=%t err=%v", didSave, err)
	}
}
