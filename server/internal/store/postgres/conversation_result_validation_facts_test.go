package postgres

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

func TestConversationResultValidationFactsBindRequirementsAndChecksWithoutOverstatingPass(t *testing.T) {
	revision := int64(12)
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRequired,
		Command: "go test ./...", ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"server"},
		RequirementIDs: []task.PlanVerificationRequirementID{"req-test"}}
	plan := &task.Plan{TaskRevision: 4, Revision: 7, FixPlan: &task.FixPlan{},
		RequirementManifest: &task.PlanVerificationRequirementManifest{Version: 1,
			Obligations: []task.PlanVerificationObligation{{ID: "req-test", Source: task.PlanVerificationRequirementSource{
				Kind: task.PlanVerificationRequirementProjectFile, WorkspacePath: "AGENTS.md", WorkspaceRevision: &revision}}}},
		Steps: []task.PlanStep{
			{ID: "required-suite", VerificationCheck: &check},
			{ID: "risk-check", VerificationCheck: &task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest,
				Basis: task.PlanVerificationCheckRiskSelected, Command: "go test -run=^TestFocused$ ./server",
				ScopeMode: task.PlanVerificationScopeTargeted, CoveragePaths: []string{"server"}, Selectors: []string{"TestFocused"}}},
			{ID: "unresolved-step"},
		}}
	replay := &app.TaskValidationReplayEvidence{State: app.TaskValidationReplayPending,
		RequirementSetVerified: false, FinalWorkspaceSnapshotVerified: false,
		Checks: []app.TaskValidationReplayCheckEvidence{
			{CheckID: "required-suite", Status: app.TaskValidationReplayPass, OperationID: "op1234567", RunSequence: 9,
				ExitCode: 0, Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRequired,
				ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"server"},
				RequirementIDs: []task.PlanVerificationRequirementID{"req-test"}, RequirementSourceVerified: true},
			{CheckID: "risk-check", Status: app.TaskValidationReplayPending, Kind: task.PlanVerificationCheckTest,
				Basis: task.PlanVerificationCheckRiskSelected, ScopeMode: task.PlanVerificationScopeTargeted,
				CoveragePaths: []string{"server"}, Selectors: []string{"TestFocused"}},
		}, PlanStepsWithoutChecks: []string{"unresolved-step"}}
	facts := conversationResultDeliveryFacts{validationPlan: plan, validationReplay: replay}
	sources := []app.ConversationTaskResultSource{{TaskID: "q1234567", TaskRevision: 4}}
	receipt := conversationTaskResultReceiptWithDeliveryFacts("已运行针对性检查。", sources,
		[]app.TaskValidationState{app.TaskValidationPending}, []conversationResultDeliveryFacts{facts})
	if !strings.Contains(receipt, "检查是否覆盖全部要求尚未核实") {
		t.Fatalf("partial check must not be overstated as complete: %q", receipt)
	}
	if strings.Contains(receipt, "通过记录") {
		t.Fatalf("an unverified runner result was described as a passing run: %q", receipt)
	}
	replay.Checks[0].ActualCoverageVerified = true
	receipt = conversationTaskResultReceiptWithDeliveryFacts("已运行针对性检查。", sources,
		[]app.TaskValidationState{app.TaskValidationPending}, []conversationResultDeliveryFacts{facts})
	if !strings.Contains(receipt, "有 1 项检查的通过记录") || !strings.Contains(receipt, "尚未核对这些记录是否对应最终成果") ||
		!strings.Contains(receipt, "检查是否覆盖全部要求尚未核实") {
		t.Fatalf("the verified run and its outstanding limitations should be reported together: %q", receipt)
	}
	for _, internal := range []string{"q1234567", "op1234567", "req-test", "AGENTS.md", "H07", "pending"} {
		if strings.Contains(receipt, internal) {
			t.Errorf("summary exposed internal verification detail %q: %q", internal, receipt)
		}
	}
	replay.State = app.TaskValidationReplayFail
	failure := conversationTaskResultReceiptWithDeliveryFacts("已运行针对性检查。", sources,
		[]app.TaskValidationState{app.TaskValidationPending}, []conversationResultDeliveryFacts{facts})
	if !strings.Contains(failure, "有检查未通过") {
		t.Fatalf("known check failure was hidden: %q", failure)
	}
}

func TestConversationResultReceiptLoadsCurrentFixPlanReplay(t *testing.T) {
	testConversationResultReceiptLoadsPlanChecks(t, true, true)
}

func TestConversationResultReceiptLabelsUnverifiedProductChangeChecks(t *testing.T) {
	testConversationResultReceiptLoadsPlanChecks(t, false, true)
}

func TestConversationResultReceiptDoesNotRequireChecksForOrdinaryPlan(t *testing.T) {
	testConversationResultReceiptLoadsPlanChecks(t, false, false)
}

func testConversationResultReceiptLoadsPlanChecks(t *testing.T, fix, checkDeclared bool) {
	t.Helper()
	fixture := newResultAggregationFixture(t)
	value := fixture.createTask(t, fixture.ownerID, "prepare a reviewable change for the empty list")
	ctx := context.Background()
	plan := task.Plan{TaskRevision: 0, Revision: 1, Goal: "Prepare a reviewable change", CostEstimateState: "unknown",
		RequirementManifest: &task.PlanVerificationRequirementManifest{Version: 1, Obligations: []task.PlanVerificationObligation{}},
		Steps: []task.PlanStep{{ID: "focused-check", Title: "Run focused check", Status: task.PlanStepPending,
			CompletionCriteria: []string{"check completes"}, VerificationApplicability: task.PlanVerificationApplicabilityCheck,
			VerificationCheck: &task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest,
				Basis: task.PlanVerificationCheckRiskSelected, Command: "go test -run=^TestFocused$ ./server",
				ScopeMode: task.PlanVerificationScopeTargeted, CoveragePaths: []string{"server"},
				Selectors: []string{"TestFocused"}}}}}
	if !checkDeclared {
		plan.Steps[0].VerificationCheck = nil
		plan.Steps[0].VerificationApplicability = task.PlanVerificationApplicabilityNotApplicable
	}
	if fix {
		plan.FixPlan = &task.FixPlan{ChangedFiles: []string{"server/example.go"}, Risks: []string{"regression"}, Alternatives: []string{"revert"}}
	}
	digest, err := plan.RequirementManifestDigest()
	if err != nil {
		t.Fatalf("digest empty requirement manifest: %v", err)
	}
	plan.RequirementManifest.Digest = digest
	if err := plan.Validate(); err != nil {
		t.Fatalf("validate synthetic fix plan: %v", err)
	}
	tx, err := fixture.store.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var sequence int64
	if err := tx.QueryRow(ctx, `UPDATE tasks SET event_seq=event_seq+1 WHERE id=$1 RETURNING event_seq`, value.ID).Scan(&sequence); err != nil {
		t.Fatalf("advance Task event sequence for plan: %v", err)
	}
	planEvent, err := json.Marshal(appTaskPlanEvent{StepID: "focused-check", Sequence: sequence,
		TaskRevision: plan.TaskRevision, PlanRevision: plan.Revision, Plan: plan})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO task_events(task_id,sequence,event_type,payload,task_revision)
VALUES ($1,$2,'task.plan',$3::jsonb,$4)`, value.ID, sequence, string(planEvent), plan.TaskRevision); err != nil {
		t.Fatalf("insert current fix plan: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if !fixture.complete(t, &value, "fixed the synthetic issue") {
		t.Fatal("completed fix result was not queued")
	}
	fixture.runNextReview(t)
	var receipt string
	if err := fixture.store.pool.QueryRow(ctx, `SELECT message.content
FROM conversation_result_batches batch JOIN conversation_messages message ON message.id=batch.published_message_id
JOIN conversation_result_sources source ON source.batch_message_id=batch.message_id
WHERE batch.owner_id=$1 AND batch.state='published' AND source.task_id=$2 AND message.role='assistant'`,
		fixture.ownerID, value.ID).Scan(&receipt); err != nil {
		t.Fatalf("read published fix result receipt: %v", err)
	}
	if got := strings.Contains(receipt, "检查是否覆盖全部要求尚未核实"); got != checkDeclared {
		t.Fatalf("coverage notice=%t want=%t in published receipt %q", got, checkDeclared, receipt)
	}
	if strings.Contains(receipt, value.ID) || strings.Contains(receipt, "focused-check") ||
		strings.Contains(receipt, "TestFocused") {
		t.Fatalf("the published reply exposed internal plan details: %q", receipt)
	}
}
