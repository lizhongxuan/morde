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
	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/personal"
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
	if err := seedTaskExperiencePassReview(t, store, details, result, "synthetic-method"); err != nil {
		t.Fatal(err)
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
	skillEvidence := evidence
	skillEvidence.ClaimID = "skill-source"
	skillEntry := entry
	skillEntry.Evidence = skillEvidence
	if saved, err := store.SaveTaskExperienceShadow(ctx, skillEntry); !saved || err != nil {
		t.Fatalf("save second validated Skill source: saved=%t err=%v", saved, err)
	}
	testPostgresTaskExperienceSkillMutation(t, store, owner.ID, skillEntry)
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

func seedTaskExperiencePassReview(t *testing.T, store *Store, details app.TaskDetails, result, claimID string) error {
	t.Helper()
	if details.Task.CurrentRevision == nil || details.AssistantMessage == nil || details.AssistantMessage.ResultEventSequence == nil {
		t.Fatal("Task result identity is unavailable")
	}
	revision, sequence := *details.Task.CurrentRevision, *details.AssistantMessage.ResultEventSequence
	digest := sha256.Sum256([]byte(result))
	ref := app.TaskValidationEvidenceRefRecord{Kind: app.TaskValidationEvidenceSource, ID: "synthetic-source",
		TaskRevision: revision, Sequence: 1}
	claimIDs := []string{claimID}
	for _, candidate := range []string{"synthetic-method", "skill-source"} {
		if candidate != claimID {
			claimIDs = append(claimIDs, candidate)
		}
	}
	claims := make([]app.TaskValidationEvidenceClaimRecord, 0, len(claimIDs))
	for _, id := range claimIDs {
		claims = append(claims, app.TaskValidationEvidenceClaimRecord{
			ID: id, StartByte: 0, EndByte: int32(len(result)), EvidenceRefs: []app.TaskValidationEvidenceRefRecord{ref},
			SourceLocationState: app.TaskValidationSourceLocationsMapped, SourceLocationIDs: []string{"synthetic-location"},
		})
	}
	evidence := app.TaskValidationEvidenceRecord{TaskRevision: revision, EventSequence: sequence,
		ResultSHA256: hex.EncodeToString(digest[:]), Claims: claims}
	encoded, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	ctx := context.Background()
	if _, err := store.pool.Exec(ctx, `UPDATE task_events SET payload=payload||jsonb_build_object('validation_evidence',$3::jsonb)
WHERE task_id=$1 AND sequence=$2 AND event_type='task.result'`, details.Task.ID, sequence, string(encoded)); err != nil {
		return err
	}
	_, err = store.pool.Exec(ctx, `UPDATE task_validation_reviews
SET state='reviewed',validation_state='PASS',execution_model_call_id=$2,
    reviewer_session_id='experience_reviewer',execution_model_id='paaaaaaa',execution_connection_version=clock_timestamp(),
    execution_endpoint='http://fixture',execution_configured_model='fixture-execution',execution_reported_model='fixture-execution',
    execution_model_family='fixture-execution-family',execution_catalog_version='fixture-v1',
    reviewer_model_id='pbbbbbbb',reviewer_connection_version=clock_timestamp(),reviewer_endpoint='http://fixture',
    reviewer_configured_model='fixture-reviewer',reviewer_reported_model='fixture-reviewer',
    reviewer_model_family='fixture-reviewer-family',reviewer_catalog_version='fixture-v1',review_report='{}'::jsonb,
    reviewed_at=clock_timestamp()
WHERE task_id=$1 AND task_revision=$3 AND result_event_sequence=$4 AND result_sha256=$5`, details.Task.ID,
		"fixture-experience-"+details.Task.ID, revision, sequence, digest[:])
	return err
}

func testPostgresTaskExperienceSkillMutation(t *testing.T, store *Store, ownerID string, entry app.TaskExperienceRecord) {
	t.Helper()
	ctx := context.Background()
	principal := identity.Principal{UserID: ownerID, Role: identity.RoleUser, Kind: identity.KindSession, TokenID: testSessionTokenID(ownerID)}
	source := personal.SkillCandidateSource{Kind: personal.SkillCandidateSourceTaskValidationResult,
		TaskID: entry.Evidence.TaskID, ConversationID: entry.Scope.ConversationID, TaskRevision: entry.Evidence.TaskRevision,
		ResultSequence: entry.Evidence.ResultSequence, ResultSHA256: entry.Evidence.ResultSHA256,
		MessageID: entry.Evidence.MessageID, ClaimID: entry.Evidence.ClaimID, ShadowVersion: entry.Version}
	body := personal.SkillCandidateBody{Scope: "personal", Status: personal.SkillCandidatePending, Name: "Task method",
		Description: "Review the verified method", Content: "Compare the original event dates.", Source: &source}
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	candidate := personal.Object{ObjectType: personal.ObjectTypeSkillCandidate, ObjectID: "sk_abcdef09", Body: encoded}
	mutation := personalContentMutationForTest(t, ownerID, 8001, candidate, 0)
	if _, err := store.ApplyPersonalMutation(ctx, principal, mutation); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("direct source candidate write error = %v, want forbidden", err)
	}
	mutation.TaskExperienceSourceVerified = true
	if _, err := store.ApplyPersonalMutation(ctx, principal, mutation); err != nil {
		t.Fatalf("trusted source candidate create failed: %v", err)
	}

	validatedBody := body
	validatedBody.Status = personal.SkillCandidateValidated
	encoded, _ = json.Marshal(validatedBody)
	updated := personal.Object{ObjectType: candidate.ObjectType, ObjectID: candidate.ObjectID, Body: encoded}
	mutation = personalContentMutationForTest(t, ownerID, 8002, updated, 1)
	mutation.TaskExperienceSourceVerified = true
	if _, err := store.ApplyPersonalMutation(ctx, principal, mutation); err != nil {
		t.Fatalf("trusted source validation failed: %v", err)
	}
	validatedBody.Status = personal.SkillCandidateActive
	encoded, _ = json.Marshal(validatedBody)
	updated.Body = encoded
	mutation = personalContentMutationForTest(t, ownerID, 8003, updated, 2)
	mutation.TaskExperienceSourceVerified = true
	if _, err := store.ApplyPersonalMutation(ctx, principal, mutation); err != nil {
		t.Fatalf("trusted source activation failed: %v", err)
	}
	if _, err := store.ApplyPersonalMutation(ctx, principal, personalContentMutationForTest(t, ownerID, 8004,
		personal.Object{ObjectType: candidate.ObjectType, ObjectID: candidate.ObjectID, Body: []byte(`{"scope":"personal","status":"candidate","name":"Task method","description":"Review the verified method","content":"Compare the original event dates."}`)}, 3)); domain.CodeOf(err) != domain.CodeForbidden {
		t.Fatalf("source stripping error = %v, want forbidden", err)
	}
	deletion := personalContentMutationForTest(t, ownerID, 8005, candidate, 3)
	deletion.Delete, deletion.Body = true, nil
	deletion.RequestHash, err = personal.HashMutationContent(deletion)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyPersonalMutation(ctx, principal, deletion); err != nil {
		t.Fatalf("delete source-bound candidate: %v", err)
	}
	if _, exists, err := store.LoadTaskExperienceShadow(ctx, entry.Scope, entry.Evidence); err != nil || exists {
		t.Fatalf("deleted candidate left a reusable source: exists=%t err=%v", exists, err)
	}
}
