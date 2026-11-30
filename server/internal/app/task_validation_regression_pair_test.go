package app

import (
	"testing"

	"morde/server/internal/domain/task"
)

func TestTaskValidationTargetedGoTestCommand(t *testing.T) {
	tests := []struct {
		name    string
		command string
		want    bool
	}{
		{name: "one targeted root test", command: "go test -run=^TestLiteralBracketValue$ ./pkg", want: true},
		{name: "G13 literal test command", command: "go test -vet=off -run '^TestG13PublicLiteralBracketValue$' -count=1 -v .", want: true},
		{name: "full suite cannot produce a regression pair", command: "go test ./...", want: false},
		{name: "multiple selectors are not accepted", command: "go test -run=^TestA|TestB$ ./pkg", want: false},
		{name: "arbitrary vet selector is not accepted", command: "go test -vet=off -run=^TestLiteralBracketValue$ ./pkg", want: false},
		{name: "custom working directory is not a pair command", command: "go test -run=^TestLiteralBracketValue$ ./pkg -count=1", want: false},
		{name: "G13 selector cannot inject shell syntax", command: "go test -vet=off -run '^TestG13$|id$' -count=1 -v .", want: false},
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
	raw := []byte(`{"exit_code":0,"regression_test_pair_receipt":{"version":1,"pairing_receipt_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","package_selector":".","test_selector":"^TestG13PublicLiteralBracketValue$","target_test_name":"TestG13PublicLiteralBracketValue","test_definition_sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","overlay_sha256":"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc","overlay_files":[],"baseline_view_id":"view-baseline","baseline_checkpoint_revision":1,"baseline_snapshot_sha256":"dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd","candidate_view_id":"view-candidate","candidate_checkpoint_revision":2,"candidate_snapshot_sha256":"eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"}}`)
	var shell taskStepShellOutput
	if err := decodeStrictRuntimeResult(raw, &shell); err != nil {
		t.Fatalf("decode composite regression pair receipt: %v", err)
	}
	if shell.RegressionTestPairReceipt == nil || shell.RegressionTestPairReceipt.TargetTestName != "TestG13PublicLiteralBracketValue" {
		t.Fatalf("composite receipt was not preserved: %#v", shell.RegressionTestPairReceipt)
	}
}
