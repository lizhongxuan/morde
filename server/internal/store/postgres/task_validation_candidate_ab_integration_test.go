package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

// The Workspace publications use PostgreSQL and WorkspaceSyncService; task
// result events, runner receipts and the Host materialization acknowledgment
// are fixtures and do not constitute a real Runtime end-to-end test.
func TestPostgresTaskValidationCandidateSwitchKeepsChecksBound(t *testing.T) {
	ctx := context.Background()
	fixture := createS03RunningAgentTask(t, newRouteActionsTestFixture(t), "gate-ab-two-checks", true)
	store := fixture.route.store
	var workspaceID string
	var bindingVersion int64
	if err := store.pool.QueryRow(ctx, `SELECT workspace_id,binding_version FROM workspace_bindings WHERE host_id=$1 AND owner_id=$2 ORDER BY created_at DESC LIMIT 1`, fixture.host.ID, fixture.task.OwnerID).Scan(&workspaceID, &bindingVersion); err != nil {
		t.Fatal(err)
	}
	w, err := store.GetWorkspace(ctx, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := store.GetWorkspaceBinding(ctx, fixture.host.ID, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	if binding.State == workspace.BindingPreparing {
		binding, err = store.TransitionWorkspaceBinding(ctx, fixture.host.ID, workspaceID, binding.BindingVersion, workspace.BindingPreparing, workspace.BindingActive, w.Revision, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	bindingVersion = binding.BindingVersion
	inputRevision := w.Revision
	if _, err = store.pool.Exec(ctx, `UPDATE tasks SET budget_tool_calls=100,workspace_id=$2,workspace_owner_id=$3,input_revision=$4,workspace_checkpoint_revision=$4,context_digest=$5 WHERE id=$1`, fixture.task.ID, workspaceID, fixture.task.OwnerID, inputRevision, hashBytes("initial source")); err != nil {
		t.Fatal(err)
	}
	inputDigest := setTaskGitHubBaselineInputDigest(t, ctx, store.pool, fixture.task.ID, workspaceID)
	currentDetails, err := store.GetTask(ctx, fixture.task.ID, fixture.task.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	current := currentDetails.Task
	var sourceID, sourceContent string
	if err = store.pool.QueryRow(ctx, `SELECT id,content FROM conversation_messages WHERE task_id=$1 AND role='user' ORDER BY sequence LIMIT 1`, current.ID).Scan(&sourceID, &sourceContent); err != nil {
		t.Fatal(err)
	}
	sourceSHA := sha256.Sum256([]byte(sourceContent))
	obligation := task.PlanVerificationObligation{Statement: "Run the required Go suite", Kind: task.PlanVerificationCheckTest, ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"."}, Source: task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage, MessageID: sourceID, ContentSHA256: hex.EncodeToString(sourceSHA[:])}}
	id, err := obligation.CanonicalID()
	if err != nil {
		t.Fatal(err)
	}
	obligation.ID = task.PlanVerificationRequirementID(id)
	secondObligation := obligation
	secondObligation.Statement = "Run the second required Go suite"
	secondID, err := secondObligation.CanonicalID()
	if err != nil {
		t.Fatal(err)
	}
	secondObligation.ID = task.PlanVerificationRequirementID(secondID)
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRequired, Command: "go test ./...", ScopeMode: task.PlanVerificationScopeFullSuite, CoveragePaths: []string{"."}, RequirementIDs: []task.PlanVerificationRequirementID{obligation.ID}}
	secondCheck := check
	secondCheck.RequirementIDs = []task.PlanVerificationRequirementID{secondObligation.ID}
	plan := task.Plan{TaskRevision: *current.CurrentRevision, Revision: 1, Goal: "Fix requested work", Scope: "test candidate binding", VerificationMethod: "run two Go checks", CostEstimateState: "unknown", FixPlan: &task.FixPlan{ChangedFiles: []string{"report.txt"}, Risks: []string{"regression"}, Alternatives: []string{"revert"}}, RequirementManifest: &task.PlanVerificationRequirementManifest{Version: 1, Obligations: []task.PlanVerificationObligation{obligation, secondObligation}}, Steps: []task.PlanStep{
		{ID: "verify_one", Title: "first check", Status: task.PlanStepPending, CompletionCriteria: []string{"first check passed"}, VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check},
		{ID: "verify_two", Title: "second check", Status: task.PlanStepPending, CompletionCriteria: []string{"second check passed"}, VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &secondCheck},
	}}
	plan.RequirementManifest.Digest, err = plan.RequirementManifestDigest()
	if err != nil {
		t.Fatal(err)
	}
	if err = plan.Validate(); err != nil {
		t.Fatalf("validate two-check plan: %v", err)
	}
	current = commitTaskPlanForStepBinding(t, fixture, plan, "call_ab_plan")
	var planSequence int64
	if err = store.pool.QueryRow(ctx, `SELECT sequence FROM task_events WHERE task_id=$1 AND event_type='task.plan' ORDER BY sequence DESC LIMIT 1`, current.ID).Scan(&planSequence); err != nil {
		t.Fatal(err)
	}
	if _, err = store.ConfirmTaskRequirementManifest(ctx, app.TaskRequirementManifestConfirmationCommand{TaskID: current.ID, ActorUserID: current.OwnerID, ActorPrincipalKind: "session", TaskRevision: plan.TaskRevision, PlanRevision: plan.Revision, PlanEventSequence: planSequence, ManifestDigest: plan.RequirementManifest.Digest, IdempotencyKey: "ab-confirm", RequirementsCompleteAttested: true}); err != nil {
		t.Fatal(err)
	}
	requestDigest := taskPlanStepTestDigest("shell_exec:ab-go-test")
	viewID := "v" + strings.Repeat("0", 64)
	type candidateData struct {
		files              []workspace.File
		dirs               []workspace.Directory
		manifest, snapshot string
		body               []byte
	}
	makeCandidate := func(body string) candidateData {
		sum := sha256.Sum256([]byte(body))
		digest := hex.EncodeToString(sum[:])
		files, dirs, manifest := taskWorkspacePublishSnapshot(t, []workspace.File{{Path: "report.txt", SizeBytes: int64(len(body)), SHA256: digest, Mode: 420, Chunks: []workspace.Chunk{{SHA256: digest, SizeBytes: int64(len(body))}}}}, nil)
		snapshot, err := taskValidationWorkspaceSnapshotSHA256(files, nil, dirs)
		if err != nil {
			t.Fatal(err)
		}
		return candidateData{files: files, dirs: dirs, manifest: manifest, snapshot: snapshot, body: []byte(body)}
	}
	a, b := makeCandidate("candidate A\n"), makeCandidate("candidate B\n")
	service, _ := taskWorkspacePublishTestService(t, store)
	publish := func(c candidateData, base int64, stepID string) app.TaskWorkspacePublishReceipt {
		cmd := app.TaskWorkspacePublishCommand{OwnerID: current.OwnerID, TaskID: current.ID, WorkspaceID: workspaceID, HostID: fixture.host.ID, LeaseOwner: current.Lease.Owner, LeaseVersion: current.Lease.Version, BindingVersion: bindingVersion, InputRevision: inputRevision, BaseRevision: base, InputManifestSHA256: hex.EncodeToString(inputDigest), ViewID: viewID, HostFence: app.AgentHostFence{RuntimeGeneration: fixture.host.RuntimeGeneration, RuntimeInstanceID: fixture.host.RuntimeInstanceID, ControlVersion: fixture.host.ControlVersion, AIAllowed: true}, OperationKey: "task-workspace-publish:" + stepID + ":" + workspaceID, RequestHash: hashBytes("publish-" + stepID)}
		if _, err := service.ReserveTaskWorkspacePublish(ctx, cmd); err != nil {
			t.Fatalf("reserve %s: %v", stepID, err)
		}
		receipt, err := service.CommitTaskWorkspacePublish(ctx, cmd, c.files, nil, c.dirs, c.manifest, func(_ context.Context, digest string) ([]byte, error) {
			if digest != c.files[0].SHA256 {
				return nil, errors.New("wrong block")
			}
			return append([]byte(nil), c.body...), nil
		})
		if err != nil || receipt.State != app.TaskWorkspacePublishSucceeded || receipt.BaseRevision != base || receipt.PublishedRevision != base+1 || receipt.ManifestSHA256 != c.manifest {
			t.Fatalf("actual publish %s: %+v err=%v", stepID, receipt, err)
		}
		return receipt
	}
	type run struct {
		id     string
		result []byte
	}
	createRun := func(label, checkID string, checkpoint int64, snapshot string) run {
		details, err := store.GetTask(ctx, current.ID, current.OwnerID)
		if err != nil {
			t.Fatal(err)
		}
		current = details.Task
		call, op := taskPlanStepOperationFixture(t, fixture, current, "call_ab_"+label, "shell_exec", requestDigest)
		op.WorkspaceID, op.BindingVersion = workspaceID, bindingVersion
		op.InputRevision = current.InputRevision
		op.WorkspaceCheckpointRevision = &checkpoint
		created, replayed, err := store.CreateOperation(ctx, op, current.Lease.Owner)
		if err != nil || replayed {
			t.Fatalf("create %s: replay=%v err=%v", label, replayed, err)
		}
		commitToolCallStepForPlanBinding(t, fixture, current, call, "ab-"+label)
		if _, err = store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, created, plan.Revision, checkID, task.OperationDispatched)); err != nil {
			t.Fatalf("dispatch %s: %v", label, err)
		}
		if _, err = store.UpdateOperation(ctx, taskPlanOperationUpdate(current, fixture.host, created, 0, "", task.OperationSucceeded)); err != nil {
			t.Fatalf("settle %s: %v", label, err)
		}
		actualCheck := check
		if checkID == "verify_two" {
			actualCheck = secondCheck
		}
		raw := taskValidationPlanRunnerResult(t, actualCheck, plan, current, created.ID, requestDigest, viewID, bindingVersion, checkpoint, snapshot, 0, "")
		var obj map[string]json.RawMessage
		if err = json.Unmarshal(raw, &obj); err != nil {
			t.Fatal(err)
		}
		var receipt app.TaskValidationCheckExecutionReceipt
		if err = json.Unmarshal(obj["verification_check"], &receipt); err != nil {
			t.Fatal(err)
		}
		receipt.CheckID = checkID
		obj["verification_check"], err = json.Marshal(receipt)
		if err != nil {
			t.Fatal(err)
		}
		raw, err = json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		return run{id: created.ID, result: raw}
	}
	deliver := func(r run) {
		if err := storeTaskValidationReplayTestHostResult(ctx, store, r.id, string(r.result)); err != nil {
			t.Fatal(err)
		}
	}
	claim := app.TaskValidationReviewClaim{TaskID: current.ID, OwnerID: current.OwnerID, InitiatorID: current.InitiatorID, ConversationID: current.ConversationID, TaskRevision: plan.TaskRevision, ResultSHA256: hashBytes("ab review result"), ClaimGeneration: 1, LeaseOwner: "ab-test-review"}
	seed := func(c candidateData, receipt app.TaskWorkspacePublishReceipt, step string) {
		if err := store.pool.QueryRow(ctx, `UPDATE tasks SET current_step=$2,event_seq=event_seq+1 WHERE id=$1 RETURNING event_seq`, claim.TaskID, step).Scan(&claim.ResultEventSequence); err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal(map[string]any{"detail": map[string]any{"workspace_candidate_state": "fixed", "workspace_candidate": map[string]any{"task_revision": claim.TaskRevision, "agent_generation": current.AgentGeneration, "workspace_id": workspaceID, "input_revision": inputRevision, "input_manifest_sha256": hex.EncodeToString(inputDigest), "base_revision": receipt.BaseRevision, "workspace_revision": receipt.PublishedRevision, "manifest_sha256": c.manifest}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = store.pool.Exec(ctx, `INSERT INTO task_events(task_id,sequence,event_type,payload,task_revision,result_content_sha256) VALUES ($1,$2,'task.result',$3::jsonb,$4,$5)`, claim.TaskID, claim.ResultEventSequence, payload, claim.TaskRevision, claim.ResultSHA256); err != nil {
			t.Fatal(err)
		}
	}
	proof := func(c candidateData, receipt app.TaskWorkspacePublishReceipt) *app.TaskValidationFinalWorkspaceSnapshotProof {
		return &app.TaskValidationFinalWorkspaceSnapshotProof{Claim: claim, TaskID: claim.TaskID, TaskRevision: claim.TaskRevision, HostID: fixture.host.ID, RuntimeGeneration: fixture.host.RuntimeGeneration, RuntimeInstanceID: fixture.host.RuntimeInstanceID, ControlVersion: fixture.host.ControlVersion, WorkspaceID: workspaceID, BindingVersion: bindingVersion, InputRevision: inputRevision, WorkspaceCheckpointRevision: receipt.PublishedRevision, InputManifestSHA256: hex.EncodeToString(inputDigest), ViewID: viewID, SnapshotSHA256: c.snapshot}
	}
	replay := func(p *app.TaskValidationFinalWorkspaceSnapshotProof) *app.TaskValidationReplayEvidence {
		tx, err := store.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		facts, err := readTaskValidationReplayTask(ctx, tx, claim)
		if err != nil {
			t.Fatal(err)
		}
		result, err := store.loadTaskValidationPlanCheckReplay(ctx, tx, claim, plan, facts, p)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	a1 := createRun("a1", "verify_one", inputRevision, a.snapshot)
	a2 := createRun("a2", "verify_two", inputRevision, a.snapshot)
	deliver(a1)
	deliver(a2)
	pa := publish(a, inputRevision, "s1234567")
	seed(a, pa, "s1234567")
	ga := replay(proof(a, pa))
	if ga.State != app.TaskValidationReplayPass || len(ga.Checks) != 2 || ga.Checks[0].OperationID != a1.id || ga.Checks[1].OperationID != a2.id {
		t.Fatalf("A two checks not green: %+v", ga)
	}
	t.Log("A: two fixture Go receipts pass against actual publication")
	// No Host replica runs in this isolated test. Simulate its applied-revision
	// acknowledgment explicitly so the second real publish can be exercised.
	if _, err := store.pool.Exec(ctx, `UPDATE workspace_bindings SET applied_revision=$3 WHERE host_id=$1 AND workspace_id=$2 AND desired_revision=$3`,
		fixture.host.ID, workspaceID, pa.PublishedRevision); err != nil {
		t.Fatal(err)
	}
	t.Log("Host applied-revision acknowledgement is fixture-generated; no Runtime materialization was executed")
	b1 := createRun("b1", "verify_one", pa.PublishedRevision, b.snapshot)
	b2 := createRun("b2", "verify_two", pa.PublishedRevision, b.snapshot)
	lateA := createRun("late_a", "verify_one", pa.PublishedRevision, a.snapshot)
	pb := publish(b, pa.PublishedRevision, "s2345678")
	seed(b, pb, "s2345678")
	gp := proof(b, pb)
	switched := replay(gp)
	if switched.State != app.TaskValidationReplayPending {
		t.Fatalf("B without results did not stay pending: %+v", switched)
	}
	t.Log("B: switched after actual second publication, before new receipts pending")
	deliver(lateA)
	late := replay(gp)
	if late.State != app.TaskValidationReplayPending {
		t.Fatalf("late A result made B pass: %+v", late)
	}
	t.Log("late A: fixture PASS received after B, B remains pending")
	deliver(b1)
	partial := replay(gp)
	if partial.State != app.TaskValidationReplayPending || len(partial.Checks) != 2 || partial.Checks[0].OperationID != b1.id || partial.Checks[0].Status != app.TaskValidationReplayPass || partial.Checks[1].Status != app.TaskValidationReplayPending {
		t.Fatalf("B partial result incorrect: %+v", partial)
	}
	t.Log("B: first current receipt passes; second missing, gate pending")
	deliver(b2)
	complete := replay(gp)
	if complete.State != app.TaskValidationReplayPass || len(complete.Checks) != 2 || complete.Checks[0].OperationID != b1.id || complete.Checks[1].OperationID != b2.id {
		t.Fatalf("B fully checked did not pass: %+v", complete)
	}
	t.Log("B: both current receipts pass; gate passes")
	deliver(lateA)
	deliver(b2)
	duplicate := replay(gp)
	if duplicate.State != app.TaskValidationReplayPass || duplicate.Checks[0].OperationID != b1.id || duplicate.Checks[1].OperationID != b2.id {
		t.Fatalf("duplicate/late receipts changed B: %+v", duplicate)
	}
	t.Log("A and B fixture receipts redelivered; B remains bound and passes")
}
