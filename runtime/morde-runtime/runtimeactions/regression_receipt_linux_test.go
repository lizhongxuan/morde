//go:build linux

package runtimeactions

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"morde-runtime/contract"
)

func TestRegressionPairIdentityRequiresMatchingWorkspaceEvidence(t *testing.T) {
	valid := func() contract.ExecuteRequest {
		pair := &contract.RegressionTestPairRequest{
			BaselineViewID: "v" + strings.Repeat("a", 64), CandidateViewID: "v" + strings.Repeat("b", 64),
			BaselineSnapshotSHA256: strings.Repeat("c", 64), PairingReceiptSHA256: strings.Repeat("d", 64),
			CandidateCheckpointRevision: 2, CandidateSnapshotSHA256: strings.Repeat("e", 64),
		}
		identity := &contract.RegressionTestPairIdentity{
			BaselineViewID: pair.BaselineViewID, BaselineSnapshotSHA256: pair.BaselineSnapshotSHA256,
			PairingReceiptSHA256: pair.PairingReceiptSHA256, BaselineCheckpointRevision: 1,
			CandidateViewID: pair.CandidateViewID, CandidateCheckpointRevision: pair.CandidateCheckpointRevision,
			CandidateSnapshotSHA256: pair.CandidateSnapshotSHA256,
		}
		return contract.ExecuteRequest{RegressionTestPair: pair, RegressionTestPairIdentity: identity,
			WorkspaceViewID: pair.CandidateViewID, WorkspaceCheckpointRevision: pair.CandidateCheckpointRevision,
			WorkspaceViewSnapshotSHA256: pair.CandidateSnapshotSHA256}
	}
	if !validRegressionTestPairRequestIdentity(valid()) {
		t.Fatal("valid regression identity was rejected")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*contract.ExecuteRequest)
	}{
		{"missing pair", func(r *contract.ExecuteRequest) { r.RegressionTestPair = nil }},
		{"missing validated identity", func(r *contract.ExecuteRequest) { r.RegressionTestPairIdentity = nil }},
		{"wrong baseline", func(r *contract.ExecuteRequest) { r.RegressionTestPairIdentity.BaselineViewID = r.WorkspaceViewID }},
		{"wrong pairing receipt", func(r *contract.ExecuteRequest) {
			r.RegressionTestPairIdentity.PairingReceiptSHA256 = strings.Repeat("f", 64)
		}},
		{"baseline is not older", func(r *contract.ExecuteRequest) { r.RegressionTestPairIdentity.BaselineCheckpointRevision = 2 }},
		{"negative baseline revision", func(r *contract.ExecuteRequest) { r.RegressionTestPairIdentity.BaselineCheckpointRevision = -1 }},
		{"wrong candidate view", func(r *contract.ExecuteRequest) { r.WorkspaceViewID = r.RegressionTestPair.BaselineViewID }},
		{"wrong candidate revision", func(r *contract.ExecuteRequest) { r.WorkspaceCheckpointRevision++ }},
		{"wrong candidate snapshot", func(r *contract.ExecuteRequest) { r.WorkspaceViewSnapshotSHA256 = strings.Repeat("f", 64) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := valid()
			tc.mutate(&request)
			if validRegressionTestPairRequestIdentity(request) {
				t.Fatal("mismatched identity was accepted")
			}
		})
	}
}

func TestRegressionPairReceiptRequiresOneExecutedUnchangedTest(t *testing.T) {
	digest := strings.Repeat("a", 64)
	spec := shellGoTestSpec{ScopeMode: "targeted", PackageSelector: "./example", TestSelector: "^TestExample$"}
	testID := "example\x00TestExample"
	inventory := hashStringInventory([]string{testID})
	valid := shellRunnerCoverageReceipt{Version: 1, Runner: "go", ScopeMode: "targeted", PackageSelector: spec.PackageSelector,
		TestSelector: spec.TestSelector, TestDefinitionSHA256: digest, ParserComplete: true,
		WorkspaceSnapshotSHA256Before: digest, WorkspaceSnapshotSHA256After: digest,
		DiscoveredTestInventoryCount: 1, ExecutedTestInventoryCount: 1,
		DiscoveredTestInventorySHA256: inventory, ExecutedTestInventorySHA256: inventory,
		PassedTestRootCount: 1, EnvironmentSHA256: digest, ToolchainSHA256: digest, ExactCommandSHA256: digest}
	if !validRegressionTestPairRunnerReceipt(&valid, spec, testID, digest) {
		t.Fatal("valid test runner receipt was rejected")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*shellRunnerCoverageReceipt)
	}{
		{"different test", func(r *shellRunnerCoverageReceipt) { r.TestSelector = "^TestOther$" }},
		{"different test definition", func(r *shellRunnerCoverageReceipt) { r.TestDefinitionSHA256 = strings.Repeat("b", 64) }},
		{"incomplete parser", func(r *shellRunnerCoverageReceipt) { r.ParserComplete = false }},
		{"workspace changed", func(r *shellRunnerCoverageReceipt) { r.WorkspaceSnapshotSHA256After = strings.Repeat("b", 64) }},
		{"different executed test", func(r *shellRunnerCoverageReceipt) { r.ExecutedTestInventorySHA256 = strings.Repeat("b", 64) }},
		{"extra executed test", func(r *shellRunnerCoverageReceipt) { r.ExecutedTestInventoryCount++ }},
		{"skipped subtest", func(r *shellRunnerCoverageReceipt) { r.SkippedTestCount = 1 }},
		{"no passed or failed test", func(r *shellRunnerCoverageReceipt) { r.PassedTestRootCount = 0 }},
		{"invalid environment digest", func(r *shellRunnerCoverageReceipt) { r.EnvironmentSHA256 = "unknown" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipt := valid
			tc.mutate(&receipt)
			if validRegressionTestPairRunnerReceipt(&receipt, spec, testID, digest) {
				t.Fatal("invalid test runner receipt was accepted")
			}
		})
	}
	if validRegressionTestPairRunnerReceipt(nil, spec, testID, digest) {
		t.Fatal("missing receipt was accepted")
	}
}

func TestRegressionInventoryRejectsChangedTestFilesAndAmbiguousPackage(t *testing.T) {
	packageA := goPackageInventory{relativeDir: "example", testGoFiles: []string{"example_test.go"}}
	first := goSourceInventory{all: map[string]goPackageInventory{"example": packageA}, testBearing: map[string]bool{"example": true}}
	if got := onlyInventoryTestID(first, "TestExample"); got != "example\x00TestExample" {
		t.Fatalf("single test ID = %q", got)
	}
	if !sameGoTestFileInventory(first, first) {
		t.Fatal("identical inventory was rejected")
	}
	changed := goSourceInventory{all: map[string]goPackageInventory{"example": {relativeDir: "example", testGoFiles: []string{"other_test.go"}}}, testBearing: map[string]bool{"example": true}}
	if sameGoTestFileInventory(first, changed) {
		t.Fatal("changed regression test files were accepted")
	}
	changed.testBearing["other"] = true
	if got := onlyInventoryTestID(changed, "TestExample"); got != "" {
		t.Fatalf("ambiguous packages produced test ID %q", got)
	}
}

func TestShellTimeoutResultDistinguishesDeadlineFromCancellation(t *testing.T) {
	deadline, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	data, err := shellResultIfTimedOut(deadline)
	var result shellResult
	if err != nil || json.Unmarshal(data, &result) != nil || !result.TimedOut || result.ExitCode != -1 {
		t.Fatalf("deadline result = %s, %v", data, err)
	}
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	if _, err := shellResultIfTimedOut(cancelled); !errors.Is(err, ErrShellOperationCancelled) {
		t.Fatalf("cancelled operation error = %v", err)
	}
}
