package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"morde/server/internal/domain/task"
)

func TestCandidateRegressionPairUsesCurrentPlanAndAgentTestCommand(t *testing.T) {
	fixture := newRuntimeToolExecutorFixture(t, nil)
	ctx := context.Background()
	current := fixture.store.details.Task
	checkpoint := int64(1)
	current.WorkspaceCheckpointRevision = &checkpoint
	setRuntimeToolWorkspaceRevision(t, fixture, checkpoint)
	session, err := fixture.executor.runtime.Connect(ctx, current.HostID, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	bindingVersion, viewID, err := session.SetTaskWorkspaceView(ctx, current, current.WorkspaceID, 1)
	if err != nil {
		t.Fatalf("prepare candidate Workspace view: %v", err)
	}
	viewRoot := filepath.Join(fixture.workspaceRoot, ".morde-task-views", current.ID, viewID, "workspace")
	if err := os.MkdirAll(viewRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(viewRoot, "fix_test.go"), []byte("package fix\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	evidence := TaskGitHubIssueBaselineEvidence{TaskID: current.ID, OwnerID: current.OwnerID, TaskRevision: *current.CurrentRevision,
		TaskAuthorizationVersion: current.Authorization.Version, WorkspaceID: current.WorkspaceID, InputRevision: *current.InputRevision,
		CheckpointRevision: *current.InputRevision, WorkspaceCopyRevision: *current.InputRevision, WorkspaceInputSHA256: current.ContextDigest,
		WorkspaceCopyObserved: true, MatchesSourceContent: true, ReceiptSHA256: testDigest("baseline receipt"),
		BaselineView: &TaskGitHubIssueBaselineWorkspaceView{ViewID: "v" + stringOf('c', 64), SnapshotSHA256: stringOf('d', 64),
			PairingReceiptSHA256: testDigestHex("pairing"), ReadOnly: true}}
	fixture.executor.store = taskBaselineReaderFixture{TaskStore: fixture.store,
		baseline: StoredTaskGitHubIssueBaseline{Evidence: evidence, Current: true}}
	for _, entry := range []struct{ command, testName, coverage string }{
		{"go test ./pkg -run TestAgentFix", "TestAgentFix", "pkg"},
		{"go test -count=1 -run '^TestSecondFix$' .", "TestSecondFix", "."},
		{`go test -run "^TestThirdFix$"`, "TestThirdFix", "."},
	} {
		check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest, Basis: task.PlanVerificationCheckRequired,
			Command: entry.command, ScopeMode: task.PlanVerificationScopeTargeted, CoveragePaths: []string{entry.coverage},
			Selectors: []string{entry.testName}, RequirementIDs: []task.PlanVerificationRequirementID{"one-requirement"}}
		args, err := json.Marshal(map[string]any{"workspace_id": current.WorkspaceID, "command": entry.command, "timeout": 120})
		if err != nil {
			t.Fatal(err)
		}
		call := ModelToolCall{Name: runtimeToolShellExec, Arguments: string(args)}
		activity := cloudDSHToolActivity{call: call, current: current, verificationCheck: &check,
			verificationPlanRevision: 2, verificationStepID: "verify"}
		callContext := context.WithValue(ctx, cloudDSHToolActivityKey{}, activity)
		request := AgentToolRequest{Call: call, Arguments: args}
		preparation := AgentToolPreparation{WorkspaceID: current.WorkspaceID, BindingVersion: bindingVersion}
		paired := fixture.executor.candidateRegressionTestPairRequest(callContext, current, request, preparation, session, viewID, checkpoint)
		if paired == nil || paired.CandidateViewID != viewID || paired.BaselineViewID != evidence.BaselineView.ViewID {
			t.Fatalf("declared candidate regression %q did not bind its current baseline: %+v", entry.command, paired)
		}
		check.Selectors[0] = "TestAnother"
		if got := fixture.executor.candidateRegressionTestPairRequest(callContext, current, request, preparation, session, viewID, checkpoint); got != nil {
			t.Fatalf("mismatched selector was admitted for %q: %+v", entry.command, got)
		}
	}
}

func TestTaskValidationTargetedGoTestCommand(t *testing.T) {
	tests := []struct {
		name    string
		command string
		want    bool
	}{
		{name: "one targeted root test", command: "go test -run=^TestLiteralBracketValue$ ./pkg", want: true},
		{name: "G13 literal test command", command: "go test -vet=off -run '^TestG13PublicLiteralBracketValue$' -count=1 -v .", want: true},
		{name: "model-authored test", command: "go test ./pkg -run TestAgentFix", want: true},
		{name: "default package", command: "go test -run TestAgentFix", want: true},
		{name: "double quoted selector", command: `go test -run "^TestThirdFix$"`, want: true},
		{name: "reordered options", command: "go test -count 1 -run=TestOtherFix -v ./internal/app", want: true},
		{name: "full suite cannot produce a regression pair", command: "go test ./...", want: false},
		{name: "multiple selectors are not accepted", command: "go test -run=^TestA|TestB$ ./pkg", want: false},
		{name: "vet off targeted test", command: "go test -vet=off -run=^TestLiteralBracketValue$ ./pkg", want: true},
		{name: "package and count after selector", command: "go test -run=^TestLiteralBracketValue$ ./pkg -count=1", want: true},
		{name: "G13 selector cannot inject shell syntax", command: "go test -vet=off -run '^TestG13$|id$' -count=1 -v .", want: false},
		{name: "package cannot inject shell syntax", command: "go test -run TestFoo ./pkg;id", want: false},
		{name: "package cannot escape workspace", command: "go test -run TestFoo ./../outside", want: false},
		{name: "duplicate selectors rejected", command: "go test -run TestFoo -run TestBar .", want: false},
		{name: "cacheable repeated test count rejected", command: "go test -run TestFoo -count=2 .", want: false},
		{name: "unanchored metacharacter rejected", command: "go test -run 'TestFoo.*' .", want: false},
		{name: "double quoted selector cannot inject shell syntax", command: `go test -run "^TestFoo$|id$" .`, want: false},
	}
	for _, test := range []struct{ command, name, pkg string }{
		{"go test ./pkg -run TestAgentFix", "TestAgentFix", "./pkg"},
		{"go test -count 1 -run=TestOtherFix -v ./internal/app", "TestOtherFix", "./internal/app"},
		{"go test -run TestAgentFix", "TestAgentFix", "."},
	} {
		name, pkg, ok := ParseTaskValidationRegressionGoTestCommand(test.command)
		if !ok || name != test.name || pkg != test.pkg || !isDirectTestCommand(test.command) {
			t.Fatalf("parsed %q as %q %q valid=%t", test.command, name, pkg, ok)
		}
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := taskValidationTargetedGoTestCommand(test.command); got != test.want {
				t.Fatalf("taskValidationTargetedGoTestCommand(%q)=%t, want %t", test.command, got, test.want)
			}
		})
	}
	name, packageSelector, ok := taskValidationTargetedGoTestCommandIdentity("go test -vet=off -run '^TestG13PublicLiteralBracketValue$' -count=1 -v .")
	if !ok || name != "TestG13PublicLiteralBracketValue" || packageSelector != "." {
		t.Fatalf("unexpected G13 command identity: name=%q package=%q ok=%t", name, packageSelector, ok)
	}
	check := task.PlanVerificationCheck{Kind: task.PlanVerificationCheckTest,
		Command: "go test -vet=off -run '^TestG13PublicLiteralBracketValue$' -count=1 -v ."}
	if !validTaskPlanVerificationCommand(check) || !isDirectTestCommand(check.Command) {
		t.Fatal("the bounded G13 command must remain eligible for typed test evidence")
	}
	check.Command = "go test -vet=off -run '^TestG13$|id$' -count=1 -v ."
	if validTaskPlanVerificationCommand(check) || isDirectTestCommand(check.Command) {
		t.Fatal("a shell-injected G13 selector must not be treated as a direct test command")
	}
}

func TestTaskStepShellOutputDecodesCompositeRegressionPairReceipt(t *testing.T) {
	raw := []byte(`{"exit_code":0,"regression_test_pair_receipt":{"version":1,"pairing_receipt_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","package_selector":".","test_selector":"^TestG13PublicLiteralBracketValue$","target_test_name":"TestG13PublicLiteralBracketValue","target_test_path":"agent_test.go","test_definition_sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","overlay_sha256":"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc","overlay_files":[],"baseline_view_id":"view-baseline","baseline_checkpoint_revision":1,"baseline_snapshot_sha256":"dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd","candidate_view_id":"view-candidate","candidate_checkpoint_revision":2,"candidate_snapshot_sha256":"eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"}}`)
	var shell taskStepShellOutput
	if err := decodeStrictRuntimeResult(raw, &shell); err != nil {
		t.Fatalf("decode composite regression pair receipt: %v", err)
	}
	if shell.RegressionTestPairReceipt == nil || shell.RegressionTestPairReceipt.TargetTestName != "TestG13PublicLiteralBracketValue" ||
		shell.RegressionTestPairReceipt.TargetTestPath != "agent_test.go" {
		t.Fatalf("composite receipt was not preserved: %#v", shell.RegressionTestPairReceipt)
	}
}
