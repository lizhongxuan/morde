package postgres

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

func storeTaskValidationReplayTestHostResult(ctx context.Context, store *Store, operationID, plaintext string) error {
	identity := operationResultIdentity{Kind: operationResultKindHost, OperationID: operationID}
	if err := store.pool.QueryRow(ctx, `SELECT op.task_id,task.owner_id,op.operation_key,op.request_hash
FROM task_operations op JOIN tasks task ON task.id=op.task_id WHERE op.id=$1`, operationID).
		Scan(&identity.TaskID, &identity.OwnerID, &identity.OperationKey, &identity.RequestHash); err != nil {
		return err
	}
	envelope, err := store.encodeOperationResult(identity, plaintext)
	if err != nil {
		return err
	}
	_, err = store.pool.Exec(ctx, `UPDATE task_operations SET result='',result_format=$2,result_ciphertext=$3,result_sha256=$4 WHERE id=$1`,
		operationID, envelope.Format, envelope.Ciphertext, envelope.SHA256)
	return err
}

func TestPostgresTaskValidationPlanCheckReplayVerifiesReceiptAndSources(t *testing.T) {
	route := newRouteActionsTestFixture(t)
	ctx := context.Background()
	connectorID := mustID(t, domain.NewMCPConnectorID)
	if _, err := route.store.pool.Exec(ctx, `INSERT INTO mcp_connectors
(id,owner_id,name,endpoint_url,enabled,credential_version,revision)
VALUES ($1,$2,'validation replay connector','https://connector.example.test/mcp',true,0,1)`, connectorID, route.ownerID); err != nil {
		t.Fatalf("create selected Issue baseline connector: %v", err)
	}
	fixture := createS03RunningAgentTask(t, route, "h07-plan-check-replay", true, connectorID)
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE mcp_connectors SET endpoint_url='https://api.githubcopilot.com/mcp/' WHERE id=$1`, connectorID); err != nil {
		t.Fatalf("set GitHub MCP endpoint for Issue baseline fixture: %v", err)
	}
	var workspaceID string
	var bindingVersion int64
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT workspace_id,binding_version FROM workspace_bindings
WHERE host_id=$1 AND owner_id=$2 ORDER BY created_at DESC LIMIT 1`, fixture.host.ID, fixture.task.OwnerID).
		Scan(&workspaceID, &bindingVersion); err != nil {
		t.Fatalf("read existing Host Workspace binding: %v", err)
	}
	workspaceValue, err := fixture.route.store.GetWorkspace(ctx, workspaceID)
	if err != nil {
		t.Fatalf("read existing Host Workspace: %v", err)
	}
	if workspaceValue.Revision != 0 {
		t.Fatalf("initial Task Workspace revision=%d; want 0 for the source-identical B01 fixture", workspaceValue.Revision)
	}
	readmeSHA256 := sha256.Sum256(nil)
	readmeChunks, err := json.Marshal([]workspace.Chunk{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `INSERT INTO workspace_revision_files
(workspace_id,valid_from_revision,file_path,folded_path,size_bytes,sha256,mode,chunks,metadata_known)
VALUES ($1,0,'README.md','readme.md',0,$2,420,$3::jsonb,true)`, workspaceValue.ID, hex.EncodeToString(readmeSHA256[:]), readmeChunks); err != nil {
		t.Fatalf("seed source-identical empty README: %v", err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE workspace_revisions SET file_count=1,total_bytes=0
WHERE workspace_id=$1 AND revision=0`, workspaceValue.ID); err != nil {
		t.Fatalf("update source-identical Workspace manifest counts: %v", err)
	}
	binding, err := fixture.route.store.GetWorkspaceBinding(ctx, fixture.host.ID, workspaceID)
	if err != nil {
		t.Fatalf("read existing Host Workspace binding: %v", err)
	}
	if binding.State == workspace.BindingPreparing {
		binding, err = fixture.route.store.TransitionWorkspaceBinding(ctx, fixture.host.ID, workspaceID, binding.BindingVersion,
			workspace.BindingPreparing, workspace.BindingActive, workspaceValue.Revision, 0)
		if err != nil {
			t.Fatalf("activate existing Host Workspace binding: %v", err)
		}
	}
	bindingVersion = binding.BindingVersion
	inputRevision := workspaceValue.Revision
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks
SET workspace_id=$2,workspace_owner_id=$3,input_revision=$4,workspace_checkpoint_revision=$4,context_digest=$5
WHERE id=$1`, fixture.task.ID, workspaceValue.ID, fixture.task.OwnerID, inputRevision, hashBytes("pending source digest")); err != nil {
		t.Fatalf("bind Task Workspace checkpoint: %v", err)
	}
	inputDigest := setTaskGitHubBaselineInputDigest(t, ctx, fixture.route.store.pool, fixture.task.ID, workspaceValue.ID)
	current, err := fixture.route.store.GetTask(ctx, fixture.task.ID, fixture.task.OwnerID)
	if err != nil || current.Task.WorkspaceID != workspaceValue.ID || current.Task.InputRevision == nil ||
		current.Task.WorkspaceCheckpointRevision == nil {
		t.Fatalf("load bound Task Workspace: task=%+v err=%v", current.Task, err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `INSERT INTO mcp_github_repository_scopes(connector_id,repository)
VALUES ($1,'acme/demo')`, connectorID); err != nil {
		t.Fatalf("authorize Issue baseline repository: %v", err)
	}
	grant, err := fixture.route.store.GrantSelectedTaskMCPConnector(ctx, current.Task, connectorID)
	if err != nil {
		t.Fatalf("grant selected Issue baseline connector: %v", err)
	}
	schema := []byte(`[ {"name":"issue_read"}, {"name":"get_commit"}, {"name":"get_repository_tree"}, {"name":"get_file_contents"} ]`)
	schemaSHA := sha256.Sum256(schema)
	grant, err = fixture.route.store.SetTaskMCPConnectorToolSchema(ctx, current.Task.OwnerID, current.Task.ID, connectorID, grant.GrantVersion, schema, schemaSHA[:])
	if err != nil {
		t.Fatalf("pin Issue baseline connector tool schema: %v", err)
	}
	mcpFixture := mcpConnectorOperationFixture{t: t, store: fixture.route.store, ownerID: current.Task.OwnerID,
		connectorID: connectorID, hostID: fixture.host.ID, hostGeneration: fixture.host.RuntimeGeneration,
		workspaceID: workspaceValue.ID, bindingVersion: bindingVersion, inputRevision: current.Task.InputRevision,
		workspaceCheckpointRevision: current.Task.WorkspaceCheckpointRevision, running: current.Task, leaseOwner: current.Task.Lease.Owner}
	issueBaseline := recordPinnedTaskValidationIssueBaseline(t, mcpFixture, current.Task, workspaceValue, grant, inputDigest)
	if stored, replayed, err := fixture.route.store.RecordTaskGitHubIssueBaseline(ctx, issueBaseline); err != nil || replayed || !stored.Current {
		t.Fatalf("record unique source-identical pinned B01 receipt: replay=%t current=%t err=%v", replayed, stored.Current, err)
	}
	storedBaseline, err := fixture.route.store.GetTaskGitHubIssueBaseline(ctx, current.Task.OwnerID, current.Task.ID,
		*current.Task.CurrentRevision, issueBaseline.ReceiptSHA256)
	if err != nil || !storedBaseline.Current {
		t.Fatalf("reload pinned B01 receipt: current=%t err=%v", storedBaseline.Current, err)
	}
	var storedReceipt struct {
		WorkspaceCopy struct {
			ComparisonMethod string `json:"comparison_method"`
		} `json:"workspace_copy"`
	}
	if err := json.Unmarshal(storedBaseline.Evidence.Receipt, &storedReceipt); err != nil || storedReceipt.WorkspaceCopy.ComparisonMethod != "git_tree_sha1_v1" {
		t.Fatalf("persisted B01 comparison method = %q, err=%v", storedReceipt.WorkspaceCopy.ComparisonMethod, err)
	}
	var sourceMessageID, sourceContent string
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT id,content FROM conversation_messages
WHERE task_id=$1 AND role='user' ORDER BY sequence LIMIT 1`, current.Task.ID).Scan(&sourceMessageID, &sourceContent); err != nil {
		t.Fatalf("read exact user requirement source: %v", err)
	}
	sourceDigest := sha256.Sum256([]byte(sourceContent))
	const testName = "TestAgentAuthoredRegression"
	const targetedCommand = "go test -run TestAgentAuthoredRegression ."
	obligation := task.PlanVerificationObligation{Statement: "Run the targeted regression test",
		Kind: task.PlanVerificationCheckTest, ScopeMode: task.PlanVerificationScopeTargeted,
		CoveragePaths: []string{"."}, Selectors: []string{testName}, Source: task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage,
			MessageID: sourceMessageID, ContentSHA256: hex.EncodeToString(sourceDigest[:])}}
	obligationID, err := obligation.CanonicalID()
	if err != nil {
		t.Fatalf("canonicalize required user test obligation: %v", err)
	}
	obligation.ID = task.PlanVerificationRequirementID(obligationID)
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRequired,
		Command: targetedCommand, ScopeMode: task.PlanVerificationScopeTargeted, CoveragePaths: []string{"."}, Selectors: []string{testName},
		RequirementIDs: []task.PlanVerificationRequirementID{obligation.ID}}
	plan := task.Plan{TaskRevision: *current.Task.CurrentRevision, Revision: 1, Goal: "Fix the requested issue",
		Scope: "server implementation", VerificationMethod: "run the declared test check", CostEstimateState: "unknown",
		FixPlan:             &task.FixPlan{ChangedFiles: []string{"server/internal/app/task.go"}, Risks: []string{"regression"}, Alternatives: []string{"revert"}},
		RequirementManifest: &task.PlanVerificationRequirementManifest{Version: 1, Obligations: []task.PlanVerificationObligation{obligation}},
		Steps: []task.PlanStep{{ID: "verify", Title: "Run the required tests", Status: task.PlanStepPending,
			CompletionCriteria:        []string{"the required test check passes"},
			VerificationApplicability: task.PlanVerificationApplicabilityCheck, VerificationCheck: &check}}}
	plan.RequirementManifest.Digest, err = plan.RequirementManifestDigest()
	if err != nil {
		t.Fatalf("digest required test manifest: %v", err)
	}
	current.Task = commitTaskPlanForStepBinding(t, fixture, plan, "call_h07_plan")
	before, err := fixture.route.store.ReadCloudDSHPlanVerification(ctx, current.Task)
	if err != nil || before == nil || before.TaskRevision != plan.TaskRevision || before.PlanRevision != plan.Revision ||
		before.PlanEventSequence < 1 || before.WorkspaceCheckpointRevision == nil || *before.WorkspaceCheckpointRevision != inputRevision ||
		before.RequirementSetConfirmed || len(before.Checks) != 1 || before.Checks[0].CheckID != "verify" ||
		before.Checks[0].Observation != app.TaskValidationReplayPending || before.Checks[0].RunnerScopeProven ||
		len(before.Checks[0].RequirementIDs) != 1 || before.Checks[0].RequirementIDs[0] != obligation.ID {
		t.Fatalf("read live plan evidence before execution: evidence=%+v err=%v", before, err)
	}

	shellArguments, err := json.Marshal(map[string]string{"command": targetedCommand})
	if err != nil {
		t.Fatal(err)
	}
	requestDigest := taskPlanStepTestDigest("shell_exec:" + string(shellArguments))
	baselineSnapshotSHA := hex.EncodeToString(inputDigest)
	baselineViewID := "v" + strings.Repeat("b", 64)
	baselineFailureSHA := hex.EncodeToString(hashBytes("baseline test failure signature"))
	baselineCallID := "call_h07_baseline_shell_check"
	baselineToolCall, baselineOperation := taskPlanStepOperationFixture(t, fixture, current.Task, baselineCallID, "shell_exec", requestDigest)
	baselineOperation.WorkspaceID, baselineOperation.BindingVersion = workspaceValue.ID, bindingVersion
	baselineOperation.InputRevision, baselineOperation.WorkspaceCheckpointRevision = current.Task.InputRevision, current.Task.WorkspaceCheckpointRevision
	baselineCreated, replayed, err := fixture.route.store.CreateOperation(ctx, baselineOperation, current.Task.Lease.Owner)
	if err != nil || replayed {
		t.Fatalf("create pinned baseline regression operation: operation=%+v replayed=%t err=%v", baselineCreated, replayed, err)
	}
	commitToolCallStepForPlanBindingWithStatus(t, fixture, current.Task, baselineToolCall, "h07-baseline-check-result", task.StepFailed, "")
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current.Task, fixture.host, baselineCreated,
		plan.Revision, "verify", task.OperationDispatched)); err != nil {
		t.Fatalf("bind pinned baseline regression operation: %v", err)
	}
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current.Task, fixture.host, baselineCreated,
		0, "", task.OperationFailed)); err != nil {
		t.Fatalf("settle pinned baseline regression operation: %v", err)
	}
	baselineResult := taskValidationPlanRunnerResult(t, check, plan, current.Task, baselineCreated.ID, requestDigest,
		baselineViewID, bindingVersion, inputRevision, baselineSnapshotSHA, 1, baselineFailureSHA)
	if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, baselineCreated.ID, string(baselineResult)); err != nil {
		t.Fatalf("store pinned baseline regression runner receipt: %v", err)
	}
	duplicateCallID := "call_h07_duplicate_baseline_shell_check"
	duplicateToolCall, duplicateOperation := taskPlanStepOperationFixture(t, fixture, current.Task, duplicateCallID, "shell_exec", requestDigest)
	duplicateOperation.WorkspaceID, duplicateOperation.BindingVersion = workspaceValue.ID, bindingVersion
	duplicateOperation.InputRevision, duplicateOperation.WorkspaceCheckpointRevision = current.Task.InputRevision, current.Task.WorkspaceCheckpointRevision
	duplicateCreated, replayed, err := fixture.route.store.CreateOperation(ctx, duplicateOperation, current.Task.Lease.Owner)
	if err != nil || replayed {
		t.Fatalf("create conflicting pinned baseline regression operation: operation=%+v replayed=%t err=%v", duplicateCreated, replayed, err)
	}
	commitToolCallStepForPlanBindingWithStatus(t, fixture, current.Task, duplicateToolCall, "h07-conflicting-baseline-check-result", task.StepFailed, "")
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current.Task, fixture.host, duplicateCreated,
		plan.Revision, "verify", task.OperationDispatched)); err != nil {
		t.Fatalf("bind conflicting pinned baseline regression operation: %v", err)
	}
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current.Task, fixture.host, duplicateCreated,
		0, "", task.OperationFailed)); err != nil {
		t.Fatalf("settle conflicting pinned baseline regression operation: %v", err)
	}
	conflictingBaselineResult := taskValidationPlanRunnerResult(t, check, plan, current.Task, duplicateCreated.ID, requestDigest,
		baselineViewID, bindingVersion, inputRevision, baselineSnapshotSHA, 1, hex.EncodeToString(hashBytes("different baseline failure signature")))
	if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, duplicateCreated.ID, string(conflictingBaselineResult)); err != nil {
		t.Fatalf("store conflicting baseline failure signature: %v", err)
	}
	appendGitHubBaselineWorkspaceRevision(t, ctx, fixture.route.store.pool, workspaceValue.ID, current.Task.ID, inputRevision)
	const overlayPath = "pair_test.go"
	overlaySource := []byte("package postgres\n\nimport \"testing\"\n\nfunc TestAgentAuthoredRegression(t *testing.T) {}\n")
	overlaySHA := sha256.Sum256(overlaySource)
	overlayChunk := workspace.Chunk{SHA256: hex.EncodeToString(overlaySHA[:]), SizeBytes: int64(len(overlaySource))}
	overlayChunks, err := json.Marshal([]workspace.Chunk{overlayChunk})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `INSERT INTO workspace_revision_files
(workspace_id,valid_from_revision,file_path,folded_path,size_bytes,sha256,mode,kind,chunks,metadata_known)
VALUES ($1,$2,$3,$3,$4,$5,420,'file',$6::jsonb,true)`, workspaceValue.ID, inputRevision+1,
		overlayPath, len(overlaySource), hex.EncodeToString(overlaySHA[:]), overlayChunks); err != nil {
		t.Fatalf("add one candidate-only Go test overlay source: %v", err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE workspace_revisions SET file_count=2,total_bytes=$3
WHERE workspace_id=$1 AND revision=$2`, workspaceValue.ID, inputRevision+1, len(overlaySource)); err != nil {
		t.Fatalf("update candidate Workspace revision totals for overlay source: %v", err)
	}
	currentDetails, err := fixture.route.store.GetTask(ctx, current.Task.ID, current.Task.OwnerID)
	if err != nil || currentDetails.Task.WorkspaceCheckpointRevision == nil || *currentDetails.Task.WorkspaceCheckpointRevision <= inputRevision {
		t.Fatalf("advance candidate checkpoint after B01 baseline test: task=%+v err=%v", currentDetails.Task, err)
	}
	current.Task = currentDetails.Task
	callID := "call_h07_shell_check"
	toolCall, operation := taskPlanStepOperationFixture(t, fixture, current.Task, callID, "shell_exec", requestDigest)
	operation.WorkspaceID, operation.BindingVersion = workspaceValue.ID, bindingVersion
	operation.InputRevision, operation.WorkspaceCheckpointRevision = current.Task.InputRevision, current.Task.WorkspaceCheckpointRevision
	created, replayed, err := fixture.route.store.CreateOperation(ctx, operation, current.Task.Lease.Owner)
	if err != nil || replayed {
		t.Fatalf("create typed test operation: operation=%+v replayed=%t err=%v", created, replayed, err)
	}
	commitToolCallStepForPlanBinding(t, fixture, current.Task, toolCall, "h07-check-result")
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current.Task, fixture.host, created,
		plan.Revision, "verify", task.OperationDispatched)); err != nil {
		t.Fatalf("bind typed test operation to plan step: %v", err)
	}
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current.Task, fixture.host, created,
		0, "", task.OperationSucceeded)); err != nil {
		t.Fatalf("settle typed test operation: %v", err)
	}
	commandSHA := sha256.Sum256([]byte(check.Command))
	checkBytes, err := json.Marshal(check)
	if err != nil {
		t.Fatal(err)
	}
	checkSHA := sha256.Sum256(checkBytes)
	coverageBytes, err := json.Marshal(check.CoveragePaths)
	if err != nil {
		t.Fatal(err)
	}
	coverageSHA := sha256.Sum256(coverageBytes)
	checkpointRevision := *current.Task.WorkspaceCheckpointRevision
	manifestDigest := taskValidationWorkspaceManifestSHA256(t, ctx, fixture.route.store.pool, workspaceValue.ID, checkpointRevision)
	viewID := "v" + strings.Repeat("0", 64)
	receipt := app.TaskValidationCheckExecutionReceipt{Version: 2, TaskRevision: plan.TaskRevision, PlanRevision: plan.Revision,
		CheckID: "verify", Kind: string(check.Kind), Basis: string(check.Basis),
		CommandSHA256: hex.EncodeToString(commandSHA[:]), CheckSHA256: hex.EncodeToString(checkSHA[:]),
		CoverageSHA256: hex.EncodeToString(coverageSHA[:]), RequestSHA256: hex.EncodeToString(requestDigest)}
	runtimeResult, err := json.Marshal(map[string]any{
		"exit_code": 0, "timed_out": false, "stdout": "", "stderr": "", "stdout_truncated": false, "stderr_truncated": false,
		"task_id": current.Task.ID, "workspace_id": workspaceValue.ID, "binding_version": bindingVersion,
		"workspace_view_id": viewID, "workspace_checkpoint_revision": checkpointRevision,
		"workspace_snapshot_sha256_before": manifestDigest, "workspace_snapshot_sha256_after": manifestDigest,
		"verification_check": receipt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, created.ID, string(runtimeResult)); err != nil {
		t.Fatalf("store typed test operation result: %v", err)
	}
	var storedResult, storedFormat string
	var storedCiphertext, storedDigest []byte
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT result,result_format,result_ciphertext,result_sha256
FROM task_operations WHERE id=$1`, created.ID).Scan(&storedResult, &storedFormat, &storedCiphertext, &storedDigest); err != nil {
		t.Fatalf("read stored H07 result envelope: %v", err)
	}
	if storedResult != "" || storedFormat != operationResultFormatSealedV1 || len(storedCiphertext) < 28 || len(storedDigest) != sha256.Size {
		t.Fatal("H07 result was not stored in an authenticated encrypted envelope")
	}
	expired, err := fixture.route.store.expireOperationResult(operationResultIdentity{Kind: operationResultKindHost,
		OwnerID: current.Task.OwnerID, TaskID: current.Task.ID, OperationID: created.ID, OperationKey: created.Key,
		RequestHash: created.RequestHash}, operationResultEnvelope{Format: storedFormat, Legacy: storedResult,
		Ciphertext: storedCiphertext, SHA256: storedDigest})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_operations
SET result='',result_format=$2,result_ciphertext=$3,result_sha256=$4 WHERE id=$1`,
		created.ID, expired.Format, expired.Ciphertext, expired.SHA256); err != nil {
		t.Fatal(err)
	}
	if got, err := fixture.route.store.ReadCloudDSHPlanVerification(ctx, current.Task); !taskReplayOperationResultExpired(err) || got != nil {
		t.Fatalf("H07 did not report that the required Host result expired: evidence=%+v err=%v", got, err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_operations
SET result_ciphertext=set_byte(result_ciphertext,0,get_byte(result_ciphertext,0) # 1) WHERE id=$1`, created.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := fixture.route.store.ReadCloudDSHPlanVerification(ctx, current.Task); err == nil || taskReplayOperationResultExpired(err) || got != nil {
		t.Fatalf("H07 accepted an unauthenticated expiry proof: evidence=%+v err=%v", got, err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_operations
SET result='',result_format=$2,result_ciphertext=$3,result_sha256=$4 WHERE id=$1`,
		created.ID, storedFormat, storedCiphertext, storedDigest); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_operations
SET result_ciphertext=set_byte(result_ciphertext,0,get_byte(result_ciphertext,0) # 1) WHERE id=$1`, created.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := fixture.route.store.ReadCloudDSHPlanVerification(ctx, current.Task); err == nil || got != nil {
		t.Fatalf("H07 accepted a modified Host result: evidence=%+v err=%v", got, err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_operations SET result_ciphertext=$2 WHERE id=$1`, created.ID, storedCiphertext); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_operations
SET result_sha256=set_byte(result_sha256,0,get_byte(result_sha256,0) # 1) WHERE id=$1`, created.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := fixture.route.store.ReadCloudDSHPlanVerification(ctx, current.Task); err == nil || got != nil {
		t.Fatalf("H07 accepted a modified Host digest: evidence=%+v err=%v", got, err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_operations
SET result=$2,result_format='legacy',result_ciphertext=NULL,result_sha256=NULL WHERE id=$1`, created.ID, string(runtimeResult)); err != nil {
		t.Fatal(err)
	}
	legacyObservation, err := fixture.route.store.ReadCloudDSHPlanVerification(ctx, current.Task)
	if err != nil || legacyObservation == nil || len(legacyObservation.Checks) != 1 || legacyObservation.Checks[0].Observation != app.TaskValidationReplayPass {
		t.Fatalf("H07 legacy plaintext result changed behavior: evidence=%+v err=%v", legacyObservation, err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_operations
SET result='',result_format='sealed_v1',result_ciphertext=$2,result_sha256=$3 WHERE id=$1`, created.ID, storedCiphertext, storedDigest); err != nil {
		t.Fatal(err)
	}
	after, err := fixture.route.store.ReadCloudDSHPlanVerification(ctx, current.Task)
	if err != nil || after == nil || after.RequirementSetConfirmed || len(after.Checks) != 1 ||
		after.Checks[0].Observation != app.TaskValidationReplayPass || after.Checks[0].RunnerScopeProven {
		t.Fatalf("live historical PASS must not claim full scope or final candidate verification: evidence=%+v err=%v", after, err)
	}
	staleAgent := current.Task
	staleAgent.AgentSessionID = "unrelated-session"
	if got, err := fixture.route.store.ReadCloudDSHPlanVerification(ctx, staleAgent); err == nil || got != nil {
		t.Fatalf("unexpected observations for another Agent session: evidence=%+v err=%v", got, err)
	}
	stale := current.Task
	next := plan.TaskRevision + 1
	stale.CurrentRevision, stale.DesiredRevision = &next, &next
	if got, err := fixture.route.store.ReadCloudDSHPlanVerification(ctx, stale); err == nil || got != nil {
		t.Fatalf("unexpected observation for a stale Task revision: evidence=%+v err=%v", got, err)
	}
	claim := app.TaskValidationReviewClaim{TaskID: current.Task.ID, OwnerID: current.Task.OwnerID,
		InitiatorID: current.Task.InitiatorID, ConversationID: current.Task.ConversationID,
		TaskRevision: plan.TaskRevision, ResultEventSequence: 1, ResultSHA256: hashBytes("review result"),
		ClaimGeneration: 1, LeaseOwner: "h07-review-worker"}
	loadReplay := func(proofs ...*app.TaskValidationFinalWorkspaceSnapshotProof) *app.TaskValidationReplayEvidence {
		t.Helper()
		tx, err := fixture.route.store.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		storedPlan, err := latestTaskPlan(ctx, tx, claim.TaskID, claim.TaskRevision)
		if err != nil || storedPlan == nil {
			t.Fatalf("read current typed verification plan: plan=%+v err=%v", storedPlan, err)
		}
		taskFacts, err := readTaskValidationReplayTask(ctx, tx, claim)
		if err != nil {
			t.Fatalf("read current Task Workspace facts: %v", err)
		}
		evidence, err := fixture.route.store.loadTaskValidationPlanCheckReplay(ctx, tx, claim, *storedPlan, taskFacts, proofs...)
		if err != nil {
			t.Fatalf("read typed verification replay: %v", err)
		}
		return evidence
	}
	if got := loadReplay(); got.State != app.TaskValidationReplayPending || got.RequirementSetVerified ||
		got.FinalWorkspaceSnapshotVerified || len(got.Checks) != 1 ||
		got.Checks[0].Status != app.TaskValidationReplayPass || !got.Checks[0].RequirementSourceVerified ||
		got.Checks[0].OperationID != created.ID || got.Checks[0].RunSequence < 1 {
		t.Fatalf("typed plan check replay = %+v; want a receipt bound to the exact message, operation, and step, with H07 pending until a current Workspace snapshot is independently verified", got)
	}
	legacyReceipt := receipt
	legacyReceipt.Version = 1
	legacyResult, err := json.Marshal(map[string]any{
		"exit_code": 0, "timed_out": false, "stdout": "", "stderr": "", "stdout_truncated": false, "stderr_truncated": false,
		"task_id": current.Task.ID, "workspace_id": workspaceValue.ID, "binding_version": bindingVersion,
		"workspace_view_id": viewID, "workspace_checkpoint_revision": checkpointRevision,
		"verification_check": legacyReceipt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, created.ID, string(legacyResult)); err != nil {
		t.Fatalf("store legacy typed test operation result: %v", err)
	}
	if got := loadReplay(); len(got.Checks) != 1 || got.Checks[0].Status != app.TaskValidationReplayPending || got.State != app.TaskValidationReplayPending {
		t.Fatalf("legacy check receipt without the shared snapshot digest = %+v; want pending", got)
	}
	if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, created.ID, string(runtimeResult)); err != nil {
		t.Fatalf("restore shared-digest typed test operation result: %v", err)
	}
	for _, deliveryStatus := range []string{"pending", "unknown"} {
		if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE conversation_messages SET delivery_status=$2 WHERE id=$1`, sourceMessageID, deliveryStatus); err != nil {
			t.Fatalf("set required user message delivery state %q: %v", deliveryStatus, err)
		}
		got := loadReplay()
		if got.RequirementSetVerified || len(got.Checks) != 1 || got.Checks[0].RequirementSourceVerified ||
			got.State != app.TaskValidationReplayPending {
			t.Fatalf("required message with delivery status %q verified a plan requirement: %+v; want source unverified and H07 pending",
				deliveryStatus, got)
		}
		if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE conversation_messages SET delivery_status='applied' WHERE id=$1`, sourceMessageID); err != nil {
			t.Fatalf("restore applied required user message: %v", err)
		}
		if got := loadReplay(); len(got.Checks) != 1 || !got.Checks[0].RequirementSourceVerified {
			t.Fatalf("restored applied user message did not restore source identity proof: %+v", got)
		}
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE conversation_messages SET source_kind='conversation_variant_input' WHERE id=$1`, sourceMessageID); err != nil {
		t.Fatalf("mark exact Task source as a synthetic variant input: %v", err)
	}
	if got := loadReplay(); got.State != app.TaskValidationReplayPending || len(got.Checks) != 1 ||
		got.Checks[0].Status != app.TaskValidationReplayPass || got.Checks[0].RequirementSourceVerified {
		t.Fatalf("applied same-Task conversation_variant_input replay = %+v; the check run may remain PASS, but its non-user source must be unverified and H07 pending", got)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE conversation_messages SET source_kind='task' WHERE id=$1`, sourceMessageID); err != nil {
		t.Fatalf("restore direct Task input source kind: %v", err)
	}
	if got := loadReplay(); got.State != app.TaskValidationReplayPending || len(got.Checks) != 1 || !got.Checks[0].RequirementSourceVerified {
		t.Fatalf("restored direct Task input source replay = %+v; want source identity verified", got)
	}
	checkFact := loadReplay().Checks[0]
	finalProof := &app.TaskValidationFinalWorkspaceSnapshotProof{Claim: claim,
		TaskID: claim.TaskID, TaskRevision: claim.TaskRevision,
		HostID: checkFact.HostID, RuntimeGeneration: checkFact.HostRuntimeGeneration,
		RuntimeInstanceID: checkFact.HostRuntimeInstanceID, ControlVersion: checkFact.HostControlVersion,
		WorkspaceID: checkFact.WorkspaceID, BindingVersion: checkFact.WorkspaceBindingVersion,
		InputRevision: checkFact.InputRevision, WorkspaceCheckpointRevision: checkFact.WorkspaceCheckpointRevision,
		InputManifestSHA256: checkFact.InputManifestSHA256, ViewID: checkFact.WorkspaceViewID,
		SnapshotSHA256: checkFact.WorkspaceSnapshotSHA256After}
	var planEventSequence int64
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT sequence FROM task_events
WHERE task_id=$1 AND event_type='task.plan' ORDER BY sequence DESC LIMIT 1`, current.Task.ID).Scan(&planEventSequence); err != nil {
		t.Fatalf("read plan event sequence for explicit requirement confirmation: %v", err)
	}
	if _, err := fixture.route.store.ConfirmTaskRequirementManifest(ctx, app.TaskRequirementManifestConfirmationCommand{
		TaskID: current.Task.ID, ActorUserID: current.Task.OwnerID, ActorPrincipalKind: "session",
		TaskRevision: plan.TaskRevision, PlanRevision: plan.Revision, PlanEventSequence: planEventSequence,
		ManifestDigest: plan.RequirementManifest.Digest, IdempotencyKey: "confirm-h07-plan-requirements",
		RequirementsCompleteAttested: true,
	}); err != nil {
		t.Fatalf("persist explicit requirement manifest confirmation: %v", err)
	}
	confirmed := loadReplay(finalProof)
	if confirmed.State != app.TaskValidationReplayPending || !confirmed.RequirementSetVerified ||
		!confirmed.FinalWorkspaceSnapshotVerified || confirmed.FinalWorkspaceSnapshotProof == nil || len(confirmed.Checks) != 1 ||
		confirmed.Checks[0].ScopeMode != task.PlanVerificationScopeTargeted || len(confirmed.Checks[0].RequirementIDs) != 1 ||
		confirmed.Checks[0].RequirementIDs[0] != obligation.ID || confirmed.Checks[0].ActualCoverageVerified {
		t.Fatalf("explicit requirement completeness attestation must verify the requirement set without proving runner coverage = %+v", confirmed)
	}
	coverageInventoryDigest := func(label string) string {
		return hex.EncodeToString(hashBytes(label))
	}
	coverageReceipt := app.TaskValidationRunnerCoverageReceipt{
		Version: 1, OperationID: created.ID, Runner: "go", RunnerVersion: "go version go1.25.3 linux/amd64",
		TestDefinitionSHA256: coverageInventoryDigest("go source inventory"),
		EnvironmentSHA256:    coverageInventoryDigest("fixed trusted Go runner environment"),
		ToolchainSHA256:      taskValidationGoToolchainSHA256("go version go1.25.3 linux/amd64"),
		ScopeMode:            string(task.PlanVerificationScopeTargeted), ScopeContract: taskValidationRunnerCoverageScopeContract,
		PackageSelector: ".", TestSelector: "^" + testName + "$", ExactCommandSHA256: hex.EncodeToString(commandSHA[:]),
		TaskID: current.Task.ID, WorkspaceID: workspaceValue.ID,
		WorkspaceDirectory: current.Task.ID + "/" + viewID, BindingVersion: bindingVersion,
		WorkspaceViewID: viewID, WorkspaceCheckpointRevision: &checkpointRevision, WorkspaceCWD: ".",
		WorkspaceSnapshotSHA256Before: manifestDigest, WorkspaceSnapshotSHA256After: manifestDigest,
		DiscoveredSourceInventorySHA256:  coverageInventoryDigest("go source inventory"),
		DiscoveredSourceInventoryCount:   1,
		DiscoveredPackageInventorySHA256: coverageInventoryDigest("discovered Go test packages"),
		DiscoveredPackageInventoryCount:  1,
		ExecutedPackageInventorySHA256:   coverageInventoryDigest("discovered Go test packages"),
		ExecutedPackageInventoryCount:    1,
		DiscoveredTestInventorySHA256:    coverageInventoryDigest("discovered Go test roots"),
		DiscoveredTestInventoryCount:     1,
		ExecutedTestInventorySHA256:      coverageInventoryDigest("discovered Go test roots"),
		ExecutedTestInventoryCount:       1, PassedTestCount: 1, PassedTestRootCount: 1, ParserComplete: true,
	}
	baselineRunner := coverageReceipt
	baselineCheckpoint := inputRevision
	baselineRunner.WorkspaceDirectory = current.Task.ID + "/" + baselineViewID
	baselineRunner.WorkspaceViewID = baselineViewID
	baselineRunner.WorkspaceCheckpointRevision = &baselineCheckpoint
	baselineRunner.WorkspaceSnapshotSHA256Before = baselineSnapshotSHA
	baselineRunner.WorkspaceSnapshotSHA256After = baselineSnapshotSHA
	baselineRunner.PassedTestCount, baselineRunner.PassedTestRootCount = 0, 0
	baselineRunner.FailedTestCount, baselineRunner.FailedTestRootCount = 1, 1
	baselineRunner.ExitCode = 1
	baselineRunner.FailureSignatureSHA256 = baselineFailureSHA
	overlayDigestFiles := []taskValidationRegressionOverlayDigestFile{{Path: overlayPath, Package: "postgres", Kind: "test",
		SizeBytes: int64(len(overlaySource)), Mode: 420, SHA256: hex.EncodeToString(overlaySHA[:])}}
	overlayDigestJSON, err := json.Marshal(overlayDigestFiles)
	if err != nil {
		t.Fatal(err)
	}
	overlayDigest := sha256.Sum256(overlayDigestJSON)
	pairReceipt := taskValidationRegressionTestPairReceipt{
		Version: 1, PairingReceiptSHA256: issueBaseline.BaselineView.PairingReceiptSHA256,
		PackageSelector: ".", TestSelector: "^" + testName + "$", TargetTestName: testName, TargetTestPath: overlayPath,
		TestDefinitionSHA256: hex.EncodeToString(overlayDigest[:]), OverlaySHA256: hex.EncodeToString(overlayDigest[:]),
		OverlayFiles: []taskValidationRegressionOverlayFile{{Path: overlayPath, Package: "postgres", Kind: "test",
			SizeBytes: int64(len(overlaySource)), Mode: 420, SHA256: hex.EncodeToString(overlaySHA[:]), Chunks: []workspace.Chunk{overlayChunk}}},
		BaselineViewID: baselineViewID, BaselineCheckpointRevision: inputRevision, BaselineSnapshotSHA256: baselineSnapshotSHA,
		BaselineRunner: &baselineRunner, CandidateViewID: viewID, CandidateCheckpointRevision: checkpointRevision,
		CandidateSnapshotSHA256: manifestDigest, CandidateRunner: &coverageReceipt,
	}
	var coverageResultFields map[string]json.RawMessage
	if err := json.Unmarshal(runtimeResult, &coverageResultFields); err != nil {
		t.Fatalf("decode passing operation result for coverage receipt: %v", err)
	}
	coverageReceiptJSON, err := json.Marshal(coverageReceipt)
	if err != nil {
		t.Fatalf("marshal runner coverage receipt: %v", err)
	}
	coverageResultFields["coverage_receipt"] = coverageReceiptJSON
	pairReceiptJSON, err := json.Marshal(pairReceipt)
	if err != nil {
		t.Fatalf("marshal composite regression pair receipt: %v", err)
	}
	coverageResultFields["regression_test_pair_receipt"] = pairReceiptJSON
	coverageResult, err := json.Marshal(coverageResultFields)
	if err != nil {
		t.Fatalf("marshal operation result with runner coverage: %v", err)
	}
	if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, created.ID, string(coverageResult)); err != nil {
		t.Fatalf("store independently verifiable Go runner coverage receipt: %v", err)
	}
	verifiedCoverage := loadReplay(finalProof)
	if verifiedCoverage.State != app.TaskValidationReplayPass || !verifiedCoverage.RequirementSetVerified ||
		!verifiedCoverage.FinalWorkspaceSnapshotVerified || len(verifiedCoverage.Checks) != 1 ||
		!verifiedCoverage.Checks[0].ActualCoverageVerified || verifiedCoverage.Checks[0].RegressionRunnerEvidence == nil ||
		!verifiedCoverage.Checks[0].RegressionRunnerEvidence.FinalCandidateSnapshotVerified ||
		verifiedCoverage.Checks[0].RegressionRunnerEvidence.TestDefinitionSHA256 != coverageReceipt.TestDefinitionSHA256 ||
		verifiedCoverage.Checks[0].RegressionRunnerEvidence.PassedTestEventCount != coverageReceipt.PassedTestCount ||
		verifiedCoverage.Checks[0].RegressionRunnerEvidence.PassedTestRootCount != coverageReceipt.PassedTestRootCount {
		t.Fatalf("explicit completeness attestation, valid runner receipt, and final snapshot should pass replay: %+v", verifiedCoverage)
	}
	if verifiedCoverage.Checks[0].RegressionPairState != app.TaskValidationRedGreenPairRedToGreen ||
		verifiedCoverage.Checks[0].RegressionBaselineRunnerEvidence == nil ||
		verifiedCoverage.Checks[0].RegressionBaselineRunnerEvidence.FailureSignatureSHA256 != baselineFailureSHA {
		t.Fatalf("one composite candidate operation should verify a red-to-green pair despite unrelated historical baseline operations: %+v", verifiedCoverage.Checks[0])
	}
	var sameCheckpointFields map[string]json.RawMessage
	if err := json.Unmarshal(coverageResult, &sameCheckpointFields); err != nil {
		t.Fatal(err)
	}
	var sameCheckpointCoverage app.TaskValidationRunnerCoverageReceipt
	if err := json.Unmarshal(sameCheckpointFields["coverage_receipt"], &sameCheckpointCoverage); err != nil {
		t.Fatal(err)
	}
	sameCheckpoint := inputRevision
	sameCheckpointCoverage.WorkspaceCheckpointRevision = &sameCheckpoint
	sameCheckpointFields["coverage_receipt"], err = json.Marshal(sameCheckpointCoverage)
	if err != nil {
		t.Fatal(err)
	}
	sameCheckpointFields["workspace_checkpoint_revision"], err = json.Marshal(sameCheckpoint)
	if err != nil {
		t.Fatal(err)
	}
	sameCheckpointResult, err := json.Marshal(sameCheckpointFields)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks SET workspace_checkpoint_revision=$2 WHERE id=$1`, current.Task.ID, sameCheckpoint); err != nil {
		t.Fatalf("temporarily set candidate Task to baseline checkpoint: %v", err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_operations SET workspace_checkpoint_revision=$2 WHERE id=$1`, created.ID, sameCheckpoint); err != nil {
		t.Fatalf("temporarily bind candidate runner to baseline checkpoint: %v", err)
	}
	if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, created.ID, string(sameCheckpointResult)); err != nil {
		t.Fatalf("temporarily bind candidate runner to baseline checkpoint: %v", err)
	}
	sameCheckpointProof := *finalProof
	sameCheckpointProof.WorkspaceCheckpointRevision = sameCheckpoint
	sameCheckpointReplay := loadReplay(&sameCheckpointProof)
	if !sameCheckpointReplay.FinalWorkspaceSnapshotVerified || sameCheckpointReplay.State != app.TaskValidationReplayPass ||
		len(sameCheckpointReplay.Checks) != 1 || sameCheckpointReplay.Checks[0].Status != app.TaskValidationReplayPass ||
		sameCheckpointReplay.Checks[0].RegressionPairState != app.TaskValidationRedGreenPairPending {
		t.Fatalf("same-checkpoint baseline and candidate must keep H07 proof but leave pair pending: %+v", sameCheckpointReplay)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE tasks SET workspace_checkpoint_revision=$2 WHERE id=$1`,
		current.Task.ID, checkpointRevision); err != nil {
		t.Fatalf("restore candidate Task checkpoint after same-checkpoint case: %v", err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_operations SET workspace_checkpoint_revision=$2 WHERE id=$1`, created.ID, checkpointRevision); err != nil {
		t.Fatalf("restore candidate runner result after same-checkpoint case: %v", err)
	}
	if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, created.ID, string(coverageResult)); err != nil {
		t.Fatalf("restore candidate runner result after same-checkpoint case: %v", err)
	}
	var wrongViewFields map[string]json.RawMessage
	if err := json.Unmarshal(coverageResult, &wrongViewFields); err != nil {
		t.Fatal(err)
	}
	var wrongViewPair taskValidationRegressionTestPairReceipt
	if err := json.Unmarshal(wrongViewFields["regression_test_pair_receipt"], &wrongViewPair); err != nil {
		t.Fatal(err)
	}
	wrongViewPair.BaselineViewID = "v" + strings.Repeat("c", 64)
	wrongViewPairJSON, err := json.Marshal(wrongViewPair)
	if err != nil {
		t.Fatal(err)
	}
	wrongViewFields["regression_test_pair_receipt"] = wrongViewPairJSON
	wrongViewJSON, err := json.Marshal(wrongViewFields)
	if err != nil {
		t.Fatal(err)
	}
	if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, created.ID, string(wrongViewJSON)); err != nil {
		t.Fatalf("set a non-pinned view on the composite pair receipt: %v", err)
	}
	wrongView := loadReplay(finalProof)
	if wrongView.State != app.TaskValidationReplayPass || len(wrongView.Checks) != 1 ||
		wrongView.Checks[0].RegressionPairState != app.TaskValidationRedGreenPairPending ||
		wrongView.Checks[0].Status != app.TaskValidationReplayPass {
		t.Fatalf("wrong baseline view must leave pair pending and preserve candidate H07 proof: %+v", wrongView)
	}
	if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, created.ID, string(coverageResult)); err != nil {
		t.Fatalf("restore valid composite pair receipt: %v", err)
	}
	for name, mutate := range map[string]func(*taskValidationRegressionTestPairReceipt){
		"baseline exit code must match its failed runner facts": func(pair *taskValidationRegressionTestPairReceipt) {
			pair.BaselineRunner.ExitCode = 0
		},
		"candidate exit code must match top-level operation": func(pair *taskValidationRegressionTestPairReceipt) {
			pair.CandidateRunner.ExitCode = 1
		},
		"selected test source must be part of the candidate overlay": func(pair *taskValidationRegressionTestPairReceipt) {
			pair.TargetTestPath = "another_test.go"
		},
	} {
		t.Run(name, func(t *testing.T) {
			var changedFields map[string]json.RawMessage
			if err := json.Unmarshal(coverageResult, &changedFields); err != nil {
				t.Fatal(err)
			}
			var changedPair taskValidationRegressionTestPairReceipt
			if err := json.Unmarshal(changedFields["regression_test_pair_receipt"], &changedPair); err != nil {
				t.Fatal(err)
			}
			mutate(&changedPair)
			changedPairJSON, err := json.Marshal(changedPair)
			if err != nil {
				t.Fatal(err)
			}
			changedFields["regression_test_pair_receipt"] = changedPairJSON
			changedResult, err := json.Marshal(changedFields)
			if err != nil {
				t.Fatal(err)
			}
			if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, created.ID, string(changedResult)); err != nil {
				t.Fatalf("store pair with changed exit code: %v", err)
			}
			got := loadReplay(finalProof)
			if got.State != app.TaskValidationReplayPass || len(got.Checks) != 1 ||
				got.Checks[0].RegressionPairState != app.TaskValidationRedGreenPairPending ||
				got.Checks[0].Status != app.TaskValidationReplayPass {
				t.Fatalf("changed %s must leave pair pending and preserve candidate H07 proof: %+v", name, got)
			}
		})
	}
	if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, created.ID, string(coverageResult)); err != nil {
		t.Fatalf("restore pair result after exit code mismatch cases: %v", err)
	}
	var baselineRowID int64
	var baselineReceiptBytes []byte
	if err := fixture.route.store.pool.QueryRow(ctx, `SELECT id,receipt FROM task_github_issue_baselines WHERE task_id=$1 AND task_revision=$2`,
		current.Task.ID, plan.TaskRevision).Scan(&baselineRowID, &baselineReceiptBytes); err != nil {
		t.Fatalf("read persisted pinned B01 receipt for unpinned replay case: %v", err)
	}
	var unpinnedReceipt map[string]any
	if err := json.Unmarshal(baselineReceiptBytes, &unpinnedReceipt); err != nil {
		t.Fatal(err)
	}
	workspaceCopy := unpinnedReceipt["workspace_copy"].(map[string]any)
	delete(workspaceCopy, "baseline_view")
	unpinnedReceipt["receipt_sha256"] = ""
	unpinnedRaw, err := json.Marshal(unpinnedReceipt)
	if err != nil {
		t.Fatal(err)
	}
	unpinnedDigest, err := app.GitHubIssueBaselineReceiptDigest(unpinnedRaw)
	if err != nil {
		t.Fatal(err)
	}
	unpinnedReceipt["receipt_sha256"] = hex.EncodeToString(unpinnedDigest)
	unpinnedRaw, err = json.Marshal(unpinnedReceipt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_github_issue_baselines SET receipt=$2::jsonb,receipt_sha256=$3 WHERE id=$1`,
		baselineRowID, string(unpinnedRaw), unpinnedDigest); err != nil {
		t.Fatalf("store valid but unpinned B01 receipt: %v", err)
	}
	unpinned := loadReplay(finalProof)
	if unpinned.State != app.TaskValidationReplayPass || len(unpinned.Checks) != 1 ||
		unpinned.Checks[0].RegressionPairState != app.TaskValidationRedGreenPairPending ||
		unpinned.Checks[0].RegressionBaselineRunnerEvidence != nil || unpinned.Checks[0].Status != app.TaskValidationReplayPass {
		t.Fatalf("unpinned B01 cannot pair and must not replace candidate proof: %+v", unpinned)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_github_issue_baselines SET receipt=$2::jsonb,receipt_sha256=$3 WHERE id=$1`,
		baselineRowID, string(issueBaseline.Receipt), issueBaseline.ReceiptSHA256); err != nil {
		t.Fatalf("restore pinned B01 receipt: %v", err)
	}
	if got := loadReplay(finalProof); got.Checks[0].RegressionPairState != app.TaskValidationRedGreenPairRedToGreen {
		t.Fatalf("restored unique pinned baseline did not restore pair: %+v", got.Checks[0])
	}
	lateBaselineCallID := "call_h07_late_baseline_shell_check"
	lateBaselineToolCall, lateBaselineOperation := taskPlanStepOperationFixture(t, fixture, current.Task,
		lateBaselineCallID, "shell_exec", requestDigest)
	lateBaselineOperation.WorkspaceID, lateBaselineOperation.BindingVersion = workspaceValue.ID, bindingVersion
	lateBaselineOperation.InputRevision = current.Task.InputRevision
	lateBaselineOperation.WorkspaceCheckpointRevision = current.Task.WorkspaceCheckpointRevision
	lateBaselineCreated, replayed, err := fixture.route.store.CreateOperation(ctx, lateBaselineOperation, current.Task.Lease.Owner)
	if err != nil || replayed {
		t.Fatalf("create later baseline-view operation: operation=%+v replayed=%t err=%v", lateBaselineCreated, replayed, err)
	}
	commitToolCallStepForPlanBindingWithStatus(t, fixture, current.Task, lateBaselineToolCall,
		"h07-late-baseline-check-result", task.StepFailed, "")
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current.Task, fixture.host, lateBaselineCreated,
		plan.Revision, "verify", task.OperationDispatched)); err != nil {
		t.Fatalf("bind later baseline-view operation: %v", err)
	}
	if _, err := fixture.route.store.UpdateOperation(ctx, taskPlanOperationUpdate(current.Task, fixture.host, lateBaselineCreated,
		0, "", task.OperationFailed)); err != nil {
		t.Fatalf("settle later baseline-view operation: %v", err)
	}
	lateBaselineResult := append([]byte(nil), baselineResult...)
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE task_operations SET workspace_checkpoint_revision=$2 WHERE id=$1`, lateBaselineCreated.ID, inputRevision); err != nil {
		t.Fatalf("persist later historical run on the pinned baseline checkpoint: %v", err)
	}
	if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, lateBaselineCreated.ID, string(lateBaselineResult)); err != nil {
		t.Fatalf("persist later historical run on the pinned baseline checkpoint: %v", err)
	}
	lateBaselineReplay := loadReplay(finalProof)
	if lateBaselineReplay.State != app.TaskValidationReplayPass || len(lateBaselineReplay.Checks) != 1 ||
		lateBaselineReplay.Checks[0].Status != app.TaskValidationReplayPass ||
		lateBaselineReplay.Checks[0].OperationID != created.ID ||
		lateBaselineReplay.Checks[0].RegressionPairState != app.TaskValidationRedGreenPairRedToGreen {
		t.Fatalf("later baseline-view operation must not replace current candidate H07 proof or composite pair: %+v", lateBaselineReplay)
	}
	for name, mutate := range map[string]func(*app.TaskValidationRunnerCoverageReceipt){
		"package inventory differs": func(receipt *app.TaskValidationRunnerCoverageReceipt) {
			receipt.ExecutedPackageInventorySHA256 = coverageInventoryDigest("different executed packages")
		},
		"test inventory differs": func(receipt *app.TaskValidationRunnerCoverageReceipt) {
			receipt.ExecutedTestInventoryCount++
		},
		"snapshot changed": func(receipt *app.TaskValidationRunnerCoverageReceipt) {
			receipt.WorkspaceSnapshotSHA256After = coverageInventoryDigest("changed workspace")
		},
		"parser incomplete": func(receipt *app.TaskValidationRunnerCoverageReceipt) {
			receipt.ParserComplete = false
		},
	} {
		t.Run(name, func(t *testing.T) {
			changedReceipt := coverageReceipt
			changedCheckpoint := checkpointRevision
			changedReceipt.WorkspaceCheckpointRevision = &changedCheckpoint
			mutate(&changedReceipt)
			changedJSON, err := json.Marshal(changedReceipt)
			if err != nil {
				t.Fatal(err)
			}
			changedFields := make(map[string]json.RawMessage, len(coverageResultFields))
			for key, value := range coverageResultFields {
				changedFields[key] = append(json.RawMessage(nil), value...)
			}
			changedFields["coverage_receipt"] = changedJSON
			changedResult, err := json.Marshal(changedFields)
			if err != nil {
				t.Fatal(err)
			}
			if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, created.ID, string(changedResult)); err != nil {
				t.Fatalf("store changed coverage receipt: %v", err)
			}
			got := loadReplay(finalProof)
			if got.State != app.TaskValidationReplayPending || len(got.Checks) != 1 || got.Checks[0].ActualCoverageVerified {
				t.Fatalf("tampered %s receipt = %+v; want actual coverage unverified and H07 pending", name, got)
			}
		})
	}
	if err := storeTaskValidationReplayTestHostResult(ctx, fixture.route.store, created.ID, string(coverageResult)); err != nil {
		t.Fatalf("restore trusted-shape runner coverage receipt after mismatch cases: %v", err)
	}
	changedManifest := *finalProof
	changedManifest.SnapshotSHA256 = hex.EncodeToString(hashBytes("changed final Workspace"))
	if got := loadReplay(&changedManifest); got.FinalWorkspaceSnapshotVerified || got.State != app.TaskValidationReplayPending {
		t.Fatalf("mismatched final manifest proof = %+v; want unverified and pending", got)
	}
	changedFence := *finalProof
	changedFence.RuntimeInstanceID = "runtime-replaced"
	if got := loadReplay(&changedFence); got.FinalWorkspaceSnapshotVerified || got.State != app.TaskValidationReplayPending {
		t.Fatalf("mismatched Host Runtime proof = %+v; want unverified and pending", got)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE hosts SET runtime_instance_id='runtime-replaced' WHERE id=$1`, fixture.host.ID); err != nil {
		t.Fatalf("change current Host Runtime fence: %v", err)
	}
	if got := loadReplay(finalProof); got.FinalWorkspaceSnapshotVerified || got.State != app.TaskValidationReplayPending {
		t.Fatalf("proof from prior Host Runtime instance = %+v; want unverified and pending", got)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE hosts SET runtime_instance_id=$2 WHERE id=$1`,
		fixture.host.ID, checkFact.HostRuntimeInstanceID); err != nil {
		t.Fatalf("restore Host Runtime fence: %v", err)
	}
	if _, err := fixture.route.store.pool.Exec(ctx, `UPDATE conversation_messages SET content=content||' changed'
WHERE id=$1`, sourceMessageID); err != nil {
		t.Fatal(err)
	}
	if got := loadReplay(); got.State != app.TaskValidationReplayPending || got.Checks[0].RequirementSourceVerified {
		t.Fatalf("changed required-message source replay = %+v; want pending", got)
	}
}

func TestTaskValidationReplaySkipsBaselineViewWhenPairTrustFails(t *testing.T) {
	taskID, err := domain.NewTaskID()
	if err != nil {
		t.Fatal(err)
	}
	workspaceID, err := domain.NewWorkspaceID()
	if err != nil {
		t.Fatal(err)
	}
	baselineViewID := "v" + strings.Repeat("b", 64)
	baseline := &app.TaskValidationIssueBaselineReplayEvidence{
		State: app.TaskValidationIssueBaselineReplayIncomplete, StoreCurrent: false,
		SourceContentVerified: false, BaselineViewPinned: false, ReceiptCount: 1,
		WorkspaceID: workspaceID, WorkspaceBindingVersion: 7, InputRevision: 3, CheckpointRevision: 3,
		BaselineViewID: baselineViewID,
	}
	current := taskValidationReplayTask{workspaceID: workspaceID, currentRevision: 9,
		inputRevision: pgtype.Int8{Int64: 3, Valid: true}, checkpointRevision: pgtype.Int8{Int64: 4, Valid: true}}
	identity, err := json.Marshal(map[string]any{
		"task_id": taskID, "workspace_id": workspaceID, "binding_version": int64(7),
		"workspace_view_id": baselineViewID, "workspace_checkpoint_revision": int64(3),
	})
	if err != nil {
		t.Fatal(err)
	}
	row := taskValidationReplayBinding{executionKind: "operation", operationTaskRevision: 9,
		operationWorkspaceID: workspaceID, operationBindingVersion: 7, operationInputRevision: 3,
		operationCheckpoint: 3, operationResult: string(identity)}
	if !taskValidationReplayResultIsPinnedBaselineView(row, baseline, current, taskID) {
		t.Fatal("baseline-view operation should stay excluded from H07 latest selection even when pair/source trust is incomplete")
	}
	row.operationBindingVersion++
	if taskValidationReplayResultIsPinnedBaselineView(row, baseline, current, taskID) {
		t.Fatal("operation with a different Workspace binding must not be treated as the pinned baseline operation")
	}
}

func recordPinnedTaskValidationIssueBaseline(t *testing.T, fixture mcpConnectorOperationFixture, current task.Task,
	workspaceValue workspace.Workspace, grant app.TaskMCPConnectorGrant, inputDigest []byte) app.TaskGitHubIssueBaselineEvidence {
	t.Helper()
	const commitSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const rootTreeSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	emptyBlobSHA := sha1.Sum([]byte("blob 0\x00"))
	outputs := []struct {
		kind, path, remote, key string
		structured              any
	}{
		{kind: app.TaskGitHubIssueBaselineReadIssue, remote: "issue_read", key: "pair-baseline-issue",
			structured: map[string]any{"number": int64(42), "html_url": "https://github.com/acme/demo/issues/42"}},
		{kind: app.TaskGitHubIssueBaselineReadCommit, remote: "get_commit", key: "pair-baseline-commit",
			structured: map[string]any{"sha": commitSHA, "tree": map[string]any{"sha": rootTreeSHA}}},
		{kind: app.TaskGitHubIssueBaselineReadTree, remote: "get_repository_tree", key: "pair-baseline-tree",
			structured: map[string]any{"sha": rootTreeSHA, "tree_sha": rootTreeSHA, "truncated": false,
				"tree": []any{map[string]any{"path": "README.md", "mode": "100644", "type": "blob",
					"sha": hex.EncodeToString(emptyBlobSHA[:]), "size": 0}}}},
		{kind: app.TaskGitHubIssueBaselineReadSource, path: "README.md", remote: "get_file_contents", key: "pair-baseline-source",
			structured: map[string]any{"path": "README.md", "sha": hex.EncodeToString(emptyBlobSHA[:]), "size": 0,
				"content": "", "encoding": "base64"}},
	}
	operations := make([]app.TaskGitHubIssueBaselineOperation, 0, len(outputs))
	for _, item := range outputs {
		toolName := githubBaselineMCPToolName(fixture.connectorID, item.remote)
		operation := fixture.operation(item.key, toolName)
		prepared, replayed, err := fixture.store.PrepareMCPConnectorOperation(context.Background(), operation, fixture.leaseOwner)
		if err != nil || replayed {
			t.Fatalf("prepare %s pairing MCP read: replay=%t err=%v", item.kind, replayed, err)
		}
		dispatched, err := fixture.store.MarkMCPConnectorOperationDispatched(context.Background(), prepared, fixture.leaseOwner)
		if err != nil {
			t.Fatalf("dispatch %s pairing MCP read: %v", item.kind, err)
		}
		structured, err := json.Marshal(item.structured)
		if err != nil {
			t.Fatal(err)
		}
		result, err := json.Marshal(map[string]any{"is_error": false, "structured_content": structured, "text": []string{}})
		if err != nil {
			t.Fatal(err)
		}
		completed, err := fixture.store.CompleteMCPConnectorOperation(context.Background(), dispatched, fixture.leaseOwner,
			task.OperationSucceeded, string(result))
		if err != nil {
			t.Fatalf("complete %s pairing MCP read: %v", item.kind, err)
		}
		resultSHA := sha256.Sum256([]byte(completed.Result))
		operations = append(operations, app.TaskGitHubIssueBaselineOperation{Kind: item.kind, Path: item.path,
			OperationID: completed.ID, CallID: completed.CallID, ToolName: completed.ToolName,
			RequestSHA256: completed.RequestHash, ApprovalID: completed.ApprovalID, ApprovalVersion: completed.ApprovalVersion,
			ApprovalRequestSHA256: completed.ApprovalRequestHash, ResultSHA256: resultSHA[:], Result: []byte(completed.Result)})
	}
	evidence := taskGitHubBaselineEvidence(t, current, workspaceValue, fixture.bindingVersion, grant, inputDigest,
		commitSHA, rootTreeSHA, operations)
	var receipt map[string]any
	if err := json.Unmarshal(evidence.Receipt, &receipt); err != nil {
		t.Fatal(err)
	}
	workspaceCopy := receipt["workspace_copy"].(map[string]any)
	workspaceCopy["comparison_state"] = "observed"
	workspaceCopy["matches_source_content"] = true
	workspaceCopy["comparison_method"] = "git_tree_sha1_v1"
	delete(workspaceCopy, "comparison_reason")
	receipt["receipt_sha256"] = ""
	draft, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	pairingSHA, err := app.GitHubIssueBaselineReceiptDigest(draft)
	if err != nil {
		t.Fatalf("compute pre-pin B01 receipt identity: %v", err)
	}
	view := &app.TaskGitHubIssueBaselineWorkspaceView{PairingReceiptSHA256: hex.EncodeToString(pairingSHA),
		SourceViewID: "v" + strings.Repeat("0", 64), SourceSnapshotSHA256: hex.EncodeToString(inputDigest),
		ViewID: "v" + strings.Repeat("b", 64), SnapshotSHA256: hex.EncodeToString(inputDigest), ReadOnly: true}
	workspaceCopy["baseline_view"] = view
	withView, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	finalSHA, err := app.GitHubIssueBaselineReceiptDigest(withView)
	if err != nil {
		t.Fatalf("compute pinned B01 receipt identity: %v", err)
	}
	receipt["receipt_sha256"] = hex.EncodeToString(finalSHA)
	evidence.Receipt, err = json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	evidence.ReceiptSHA256 = finalSHA
	evidence.MatchesSourceContent = true
	evidence.BaselineView = view
	return evidence
}

func taskValidationWorkspaceManifestSHA256(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	workspaceID string, revision int64) string {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin candidate Workspace manifest read: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	files, emptyDirectories, directories, err := loadWorkspaceRestoreSnapshot(ctx, tx, workspaceID, revision)
	if err != nil {
		t.Fatalf("load candidate Workspace manifest: %v", err)
	}
	digest, err := workspace.ManifestTreeWithMetadataSHA256(files, emptyDirectories, directories)
	if err != nil {
		t.Fatalf("hash candidate Workspace manifest: %v", err)
	}
	return digest
}

func taskValidationPlanRunnerResult(t *testing.T, check task.PlanVerificationCheck, plan task.Plan, current task.Task,
	operationID string, requestDigest []byte, viewID string, bindingVersion, checkpointRevision int64, snapshotSHA256 string,
	exitCode int, failureSignatureSHA256 string) []byte {
	t.Helper()
	commandSHA := sha256.Sum256([]byte(check.Command))
	checkBytes, err := json.Marshal(check)
	if err != nil {
		t.Fatal(err)
	}
	checkSHA := sha256.Sum256(checkBytes)
	coverageBytes, err := json.Marshal(check.CoveragePaths)
	if err != nil {
		t.Fatal(err)
	}
	coverageSHA := sha256.Sum256(coverageBytes)
	requestSHA := hex.EncodeToString(requestDigest)
	workspaceCheckpoint := checkpointRevision
	definitionSHA := hex.EncodeToString(hashBytes("go source inventory"))
	runnerVersion := "go version go1.25.3 linux/amd64"
	coverage := app.TaskValidationRunnerCoverageReceipt{
		Version: 1, OperationID: operationID, Runner: "go", RunnerVersion: runnerVersion,
		TestDefinitionSHA256: definitionSHA, EnvironmentSHA256: hex.EncodeToString(hashBytes("fixed trusted Go runner environment")),
		ToolchainSHA256: taskValidationGoToolchainSHA256(runnerVersion), ScopeMode: string(check.ScopeMode),
		ScopeContract: taskValidationRunnerCoverageScopeContract, PackageSelector: "./...",
		ExactCommandSHA256: hex.EncodeToString(commandSHA[:]), TaskID: current.ID,
		WorkspaceID: current.WorkspaceID, WorkspaceDirectory: current.ID + "/" + viewID,
		BindingVersion: bindingVersion, WorkspaceViewID: viewID, WorkspaceCheckpointRevision: &workspaceCheckpoint,
		WorkspaceCWD: ".", WorkspaceSnapshotSHA256Before: snapshotSHA256, WorkspaceSnapshotSHA256After: snapshotSHA256,
		DiscoveredSourceInventorySHA256: definitionSHA, DiscoveredSourceInventoryCount: 1,
		DiscoveredPackageInventorySHA256: hex.EncodeToString(hashBytes("discovered Go test packages")),
		DiscoveredPackageInventoryCount:  2,
		ExecutedPackageInventorySHA256:   hex.EncodeToString(hashBytes("discovered Go test packages")),
		ExecutedPackageInventoryCount:    2,
		DiscoveredTestInventorySHA256:    hex.EncodeToString(hashBytes("discovered Go test roots")),
		DiscoveredTestInventoryCount:     2,
		ExecutedTestInventorySHA256:      hex.EncodeToString(hashBytes("discovered Go test roots")),
		ExecutedTestInventoryCount:       2, ParserComplete: true, FailureSignatureSHA256: failureSignatureSHA256,
	}
	if exitCode == 0 {
		coverage.PassedTestRootCount, coverage.PassedTestCount = 2, 3
	} else {
		coverage.PassedTestRootCount, coverage.FailedTestRootCount = 1, 1
		coverage.PassedTestCount, coverage.FailedTestCount = 1, 1
	}
	checkReceipt := app.TaskValidationCheckExecutionReceipt{Version: 2, TaskRevision: plan.TaskRevision,
		PlanRevision: plan.Revision, CheckID: "verify", Kind: string(check.Kind), Basis: string(check.Basis),
		CommandSHA256: hex.EncodeToString(commandSHA[:]), CheckSHA256: hex.EncodeToString(checkSHA[:]),
		CoverageSHA256: hex.EncodeToString(coverageSHA[:]), RequestSHA256: requestSHA}
	result, err := json.Marshal(map[string]any{
		"exit_code": exitCode, "timed_out": false, "stdout": "", "stderr": "",
		"stdout_truncated": false, "stderr_truncated": false,
		"task_id": current.ID, "workspace_id": current.WorkspaceID, "binding_version": bindingVersion,
		"workspace_view_id": viewID, "workspace_checkpoint_revision": checkpointRevision,
		"workspace_snapshot_sha256_before": snapshotSHA256, "workspace_snapshot_sha256_after": snapshotSHA256,
		"verification_check": checkReceipt, "coverage_receipt": coverage,
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// Provenance authenticates the user message, not the model's interpretation of
// it. A newer candidate must not reuse an earlier candidate's attestation.
func TestPostgresTaskValidationRequirementSetUsesLatestPlanAttestation(t *testing.T) {
	ctx := context.Background()
	const genuineA = "Verify the list restores after clearing filters."
	const genuineB = "Verify the existing sort order is preserved."
	const advisory = "Verify the table loads in under one second."
	const request = genuineA + "\n" + genuineB
	fixture := createS03RunningAgentTaskForRequest(t, newRouteActionsTestFixture(t),
		"h07-acceptance-supersession", false, request, advisory)
	store := fixture.route.store
	locator := task.PlanVerificationRequirementSource{Kind: task.PlanVerificationRequirementUserMessage,
		Locator: task.PlanVerificationRequirementCurrentTaskInputLocator}
	source, err := store.ResolveCloudDSHTaskPlanRequirementSource(ctx, fixture.task, locator)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(request))
	if source.ContentSHA256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("requirement source did not resolve to the accepted user input: %+v", source)
	}
	build := func(revision int64, second string) task.Plan {
		t.Helper()
		plan := task.Plan{TaskRevision: *fixture.task.CurrentRevision, Revision: revision, Goal: "Fix the filter reset",
			CostEstimateState: "unknown", FixPlan: &task.FixPlan{ChangedFiles: []string{"project/table.go"}},
			RequirementManifest: &task.PlanVerificationRequirementManifest{Version: 1}}
		for i, statement := range []string{genuineA, second} {
			stepID := []string{"restore", "adjacent"}[i]
			obligation := task.PlanVerificationObligation{Statement: statement, Kind: task.PlanVerificationCheckTest,
				ScopeMode: task.PlanVerificationScopeTargeted, CoveragePaths: []string{"project"},
				Selectors: []string{stepID}, Source: source}
			id, err := obligation.CanonicalID()
			if err != nil {
				t.Fatal(err)
			}
			obligation.ID = task.PlanVerificationRequirementID(id)
			plan.RequirementManifest.Obligations = append(plan.RequirementManifest.Obligations, obligation)
			plan.Steps = append(plan.Steps, task.PlanStep{ID: stepID, Title: statement, Status: task.PlanStepPending,
				VerificationApplicability: task.PlanVerificationApplicabilityCheck,
				VerificationCheck: &task.PlanVerificationCheck{Kind: obligation.Kind, Basis: task.PlanVerificationCheckRequired,
					Command: "go test ./project", ScopeMode: obligation.ScopeMode, CoveragePaths: obligation.CoveragePaths,
					Selectors: obligation.Selectors, RequirementIDs: []task.PlanVerificationRequirementID{obligation.ID}}})
		}
		plan.RequirementManifest.Digest, err = plan.RequirementManifestDigest()
		if err != nil || plan.Validate() != nil {
			t.Fatalf("test requires a canonical plan: digest error=%v validation error=%v", err, plan.Validate())
		}
		return plan
	}
	good := build(1, genuineB)
	current := commitTaskPlanForStepBinding(t, fixture, good, "call_h07_confirmed_plan")
	claim := app.TaskValidationReviewClaim{TaskID: current.ID, OwnerID: current.OwnerID,
		InitiatorID: current.InitiatorID, ConversationID: current.ConversationID, TaskRevision: good.TaskRevision}
	read := func(plan task.Plan) *app.TaskValidationReplayEvidence {
		t.Helper()
		tx, err := store.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		taskFacts, err := readTaskValidationReplayTask(ctx, tx, claim)
		if err != nil {
			t.Fatal(err)
		}
		evidence, err := store.loadTaskValidationPlanCheckReplay(ctx, tx, claim, plan, taskFacts)
		if err != nil || evidence == nil {
			t.Fatalf("load requirement replay: evidence=%+v err=%v", evidence, err)
		}
		return evidence
	}
	if read(good).RequirementSetVerified {
		t.Fatal("source identity alone verified the requirement set")
	}
	var sequence int64
	if err := store.pool.QueryRow(ctx, `SELECT sequence FROM task_events
WHERE task_id=$1 AND event_type='task.plan' ORDER BY sequence DESC LIMIT 1`, current.ID).Scan(&sequence); err != nil {
		t.Fatal(err)
	}
	command := taskRequirementConfirmationCommand(current.ID, current.OwnerID, good.TaskRevision,
		good.Revision, sequence, good.RequirementManifest.Digest, "confirm-h07-correct-requirements")
	if _, err := store.ConfirmTaskRequirementManifest(ctx, command); err != nil {
		t.Fatal(err)
	}
	if got := read(good); !got.RequirementSetVerified || got.State != app.TaskValidationReplayPending {
		t.Fatalf("current user confirmation must cover requirements only, not passing tests: %+v", got)
	}
	bad := build(2, advisory)
	commitTaskPlanForStepBinding(t, fixture, bad, "call_h07_incomplete_plan")
	if got := read(bad); got.RequirementSetVerified || got.State != app.TaskValidationReplayPending {
		t.Fatalf("the new candidate omitted a real requirement and promoted a suggestion: %+v", got)
	}
	if got := read(good); got.RequirementSetVerified {
		t.Fatalf("a stale reviewer can still verify the superseded plan's requirement set: %+v", got)
	}
}
