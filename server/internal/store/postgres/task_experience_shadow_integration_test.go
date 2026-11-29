package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
	"morde/server/migrations"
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

	// Exercise the actual migration SQL against this disposable database
	// without moving the Goose version or rolling back unrelated migrations.
	sql, err := migrations.FS.ReadFile("00287_task_experience_shadow.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, down, found := strings.Cut(string(sql), "-- +goose Down")
	if !found {
		t.Fatal("experience migration is missing its rollback")
	}
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, down); err != nil {
		t.Fatalf("rehearse experience schema rollback: %v", err)
	}
	var removed bool
	var originalResult string
	if err := tx.QueryRow(ctx, `SELECT to_regclass('task_experience_shadow') IS NULL,
  coalesce((SELECT content FROM conversation_messages WHERE id=$1),'')`, evidence.MessageID).Scan(&removed, &originalResult); err != nil || !removed || originalResult != result {
		t.Fatalf("rollback must remove only shadow references: removed=%t source_same=%t err=%v", removed, originalResult == result, err)
	}
	if _, err := tx.Exec(ctx, up); err != nil {
		t.Fatalf("rehearse clean shadow schema restoration: %v", err)
	}
	var remaining int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM task_experience_shadow`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("restoration must not recapture retired experience: count=%d err=%v", remaining, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("discard shadow schema rehearsal: %v", err)
	}
	var state string
	if err := store.pool.QueryRow(ctx, `SELECT state FROM task_experience_shadow WHERE task_id=$1 AND claim_id=$2`,
		evidence.TaskID, evidence.ClaimID).Scan(&state); err != nil || state != "revoked" {
		t.Fatalf("schema rehearsal escaped its transaction: state=%q err=%v", state, err)
	}

}
