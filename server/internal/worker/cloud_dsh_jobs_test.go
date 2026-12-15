package worker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

func TestCloudDSHJobOutputReadsCheckpointWhileChildHistoryIsRestoring(t *testing.T) {
	const childSessionID = "child_test"
	payload := cloudDSHCheckpointPayload(childSessionID, 0, checkpointAssistantText(0, "Recovered output."))
	digest := sha256.Sum256(payload)
	checkpoints := &cloudDSHTestCheckpoints{commands: []app.AgentCheckpointCommand{{
		Fence: app.AgentCheckpointFence{AgentSessionID: childSessionID}, From: 0, Through: 0,
		Digest: digest[:], Payload: payload,
	}}}
	executor := &CloudDSHExecutor{options: CloudDSHExecutorOptions{Checkpoints: checkpoints}}
	state := &cloudDSHSessionState{through: 0, restoreThrough: 0, readThrough: -1,
		history: newCloudDSHCheckpointHistory(childSessionID)}
	state.history.beginRestore()
	child := app.AgentChildSession{SessionID: childSessionID, CheckpointThrough: 0, CheckpointDigest: digest[:]}

	output, cursor, nextOffset, err := executor.cloudDSHJobOutput(context.Background(), cloudDSHFence("root_session"), child, state, -1, 0)
	if err != nil || output != "Recovered output." || cursor != 0 || nextOffset != 0 || len(checkpoints.reads) != 1 {
		t.Fatalf("job output = %q, cursor = %d, offset = %d, reads = %d, error = %v", output, cursor, nextOffset, len(checkpoints.reads), err)
	}
}

func TestCloudDSHJobOutputPagesLongUTF8AssistantMessage(t *testing.T) {
	const childSessionID = "child_long"
	complete := strings.Repeat("中😀", 10_000)
	payload := cloudDSHCheckpointPayload(childSessionID, 0, checkpointAssistantText(0, complete))
	history := newCloudDSHCheckpointHistory(childSessionID)
	if err := history.append(payload, 0, 0); err != nil {
		t.Fatalf("append long assistant message: %v", err)
	}
	if len(payload) <= 32<<10 {
		t.Fatalf("long-message checkpoint payload is %d bytes, want over 32 KiB", len(payload))
	}

	var output strings.Builder
	after, offset := int64(-1), 0
	for pageNumber := 0; pageNumber < 8; pageNumber++ {
		page, nextAfter, nextOffset, err := history.outputAfter(after, offset, cloudDSHJobOutputMaxBytes)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) > cloudDSHJobOutputMaxBytes || !utf8.ValidString(page) {
			t.Fatalf("page %d is not bounded valid UTF-8: bytes=%d", pageNumber, len(page))
		}
		output.WriteString(page)
		after, offset = nextAfter, nextOffset
		if after == 0 && offset == 0 {
			break
		}
	}
	if output.String() != complete || after != 0 || offset != 0 {
		t.Fatalf("reassembled child output differs: got=%d bytes want=%d bytes cursor=%d offset=%d",
			output.Len(), len(complete), after, offset)
	}
}

func TestCloudDSHJobGetProjectsOnlyVerifiedStructuredResult(t *testing.T) {
	child, output := cloudDSHJobStructuredResultFixture(t)
	encoded := cloudDSHJobResultWithOutput(child, output, nil, true)
	var view cloudDSHJobResultEnvelope
	if err := json.Unmarshal([]byte(encoded), &view); err != nil {
		t.Fatal(err)
	}
	if !view.ResultAvailable || !view.ResultSchemaValid || view.BusinessClaimsVerified || !view.SourceIdentityBound ||
		!view.ChildReportedSourcesComplete || view.SourceReferencesResolved ||
		!view.NeedsParentVerification || view.Truncated || view.Status != "succeeded" ||
		view.TaskID != child.TaskID || view.TaskRevision != child.TaskRevision || view.SessionID != child.SessionID ||
		view.ParentSessionID != child.ParentSessionID || view.StepID != child.Step.ID || view.Result == nil ||
		view.Result.Outcome != "complete" || view.Result.Conclusion != "Source checks passed." ||
		len(view.Result.Artifacts) != 1 || view.Result.Artifacts[0].ID != "a1234567" ||
		len(view.Result.VerificationEvidence) != 1 || view.Result.VerificationEvidence[0].ID != "evidence" {
		t.Fatalf("verified result projection = %+v", view)
	}
	if strings.Contains(encoded, "Step summary") || len(encoded) > cloudDSHMaxText {
		t.Fatalf("job_get included summary/process text or exceeded output limit: bytes=%d", len(encoded))
	}
}

func TestCloudDSHJobGetAcceptsInitialTaskRevisionZero(t *testing.T) {
	child, document := cloudDSHJobStructuredResultFixtureDocument()
	child.TaskRevision = 0
	output := cloudDSHEncodeChildResult(t, &child, document)
	var view cloudDSHJobResultEnvelope
	if err := json.Unmarshal([]byte(cloudDSHJobResultWithOutput(child, output, nil, true)), &view); err != nil ||
		!view.ResultAvailable || view.TaskRevision != 0 || !view.SourceIdentityBound {
		t.Fatalf("revision zero result = %+v err=%v", view, err)
	}
}

func TestCloudDSHJobGetIncludesOnlyBoundedReportedFailureReason(t *testing.T) {
	child, output := cloudDSHJobStructuredResultFixture(t)
	child.Step.Status = task.StepFailed
	child.Step.Summary = "MODEL_PROVIDER_ERROR\nprovider response included private request details"
	child.ResultBytes, child.ResultSHA256 = 0, nil
	encoded := cloudDSHJobResultWithOutput(child, output, nil, true)
	var view cloudDSHJobResultEnvelope
	if err := json.Unmarshal([]byte(encoded), &view); err != nil {
		t.Fatal(err)
	}
	want := cloudDSHModelFailureSummary("MODEL_PROVIDER_ERROR")
	if view.Status != "failed" || view.FailureSummary != want || view.ResultAvailable || view.ResultSchemaValid ||
		view.BusinessClaimsVerified || !view.NeedsParentVerification || len(view.Gaps) == 0 ||
		strings.Contains(encoded, "private request details") {
		t.Fatalf("failed child projection = %+v, encoded=%s", view, encoded)
	}

	child.Step.Summary = "A worker reported a different, unclassified failure."
	if view := cloudDSHJobResultWithOutputView(t, child, output); view.FailureSummary != "" {
		t.Fatalf("unclassified child failure was promoted as a status reason: %+v", view)
	}
	child.CancelRequested = true
	child.Step.Summary = "MODEL_PROVIDER_ERROR"
	if view := cloudDSHJobResultWithOutputView(t, child, output); view.FailureSummary != "" || view.Status != "cancelled" {
		t.Fatalf("cancelled child was assigned a provider failure reason: %+v", view)
	}
}

func cloudDSHJobResultWithOutputView(t *testing.T, child app.AgentChildSession, output string) cloudDSHJobResultEnvelope {
	t.Helper()
	var view cloudDSHJobResultEnvelope
	if err := json.Unmarshal([]byte(cloudDSHJobResultWithOutput(child, output, nil, true)), &view); err != nil {
		t.Fatal(err)
	}
	return view
}

func TestCloudDSHJobGetPreservesPartialFailedWaitingCancelledAndUnknownStatuses(t *testing.T) {
	tests := []struct {
		name          string
		status        task.StepStatus
		cancel        bool
		outcome       string
		gaps          []string
		wantStatus    string
		wantAvailable bool
	}{
		{name: "partial", status: task.StepSucceeded, outcome: "partial", gaps: []string{"one check is missing"},
			wantStatus: "succeeded", wantAvailable: true},
		{name: "failed", status: task.StepFailed, outcome: "failed", gaps: []string{"child operation failed"},
			wantStatus: "failed", wantAvailable: true},
		{name: "waiting", status: task.StepWaitingUser, outcome: "partial", gaps: []string{"approval is pending"},
			wantStatus: "waiting_user"},
		{name: "cancelled", status: task.StepFailed, cancel: true, outcome: "cancelled", gaps: []string{"cancel requested"},
			wantStatus: "cancelled", wantAvailable: true},
		{name: "unknown", status: task.StepUnknown, outcome: "unknown", gaps: []string{"completion could not be confirmed"},
			wantStatus: "unknown", wantAvailable: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			child, document := cloudDSHJobStructuredResultFixtureDocument()
			child.Step.Status, child.CancelRequested = test.status, test.cancel
			document.Outcome, document.Gaps = test.outcome, test.gaps
			output := cloudDSHEncodeChildResult(t, &child, document)
			encoded := cloudDSHJobResultWithOutput(child, output, nil, true)
			var view cloudDSHJobResultEnvelope
			if err := json.Unmarshal([]byte(encoded), &view); err != nil {
				t.Fatal(err)
			}
			if view.Status != test.wantStatus || view.ResultAvailable != test.wantAvailable {
				t.Fatalf("status/result availability = %q/%t, want %q/%t; view=%+v", view.Status, view.ResultAvailable, test.wantStatus, test.wantAvailable, view)
			}
			if view.BusinessClaimsVerified || (test.wantAvailable &&
				(!view.ResultSchemaValid || !view.NeedsParentVerification || view.SourceReferencesResolved)) {
				t.Fatalf("job_get overstated child evidence verification: %+v", view)
			}
			if !test.wantAvailable && (view.Result != nil || len(view.Gaps) == 0) {
				t.Fatalf("waiting result was not marked unavailable: %+v", view)
			}
		})
	}
}

func TestCloudDSHJobGetRejectsMissingTruncatedOversizedAndNonJSONResults(t *testing.T) {
	tests := []struct {
		name       string
		makeOutput func(*testing.T, *app.AgentChildSession) string
		wantGap    string
		wantTrunc  bool
		wantBound  bool
	}{
		{name: "no committed result reference", makeOutput: func(t *testing.T, child *app.AgentChildSession) string {
			_, output := cloudDSHJobStructuredResultFixture(t)
			child.ResultBytes, child.ResultSHA256 = 0, nil
			return output
		}, wantGap: "committed_result_reference_unavailable"},
		{name: "truncated schema", makeOutput: func(t *testing.T, child *app.AgentChildSession) string {
			childCopy, document := cloudDSHJobStructuredResultFixtureDocument()
			*child = childCopy
			document.Truncated = true
			return cloudDSHEncodeChildResult(t, child, document)
		}, wantGap: "structured_result_truncated_or_over_limit", wantTrunc: true, wantBound: true},
		{name: "oversized", makeOutput: func(t *testing.T, child *app.AgentChildSession) string {
			output := strings.Repeat("x", cloudDSHChildResultMaxBytes+1)
			cloudDSHSetResultReference(child, output)
			return output
		}, wantGap: "structured_result_exceeds_limit", wantTrunc: true, wantBound: true},
		{name: "plain text", makeOutput: func(t *testing.T, child *app.AgentChildSession) string {
			output := "Completed successfully."
			cloudDSHSetResultReference(child, output)
			return output
		}, wantGap: "structured_result_invalid", wantBound: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			child, _ := cloudDSHJobStructuredResultFixture(t)
			output := test.makeOutput(t, &child)
			var view cloudDSHJobResultEnvelope
			if err := json.Unmarshal([]byte(cloudDSHJobResultWithOutput(child, output, nil, true)), &view); err != nil {
				t.Fatal(err)
			}
			if view.ResultAvailable || view.ResultSchemaValid || view.SourceIdentityBound != test.wantBound ||
				view.SourceReferencesResolved || view.BusinessClaimsVerified || view.Result != nil || view.Truncated != test.wantTrunc ||
				len(view.Gaps) != 1 || view.Gaps[0] != test.wantGap {
				t.Fatalf("invalid result projection = %+v; want gap=%q truncated=%t", view, test.wantGap, test.wantTrunc)
			}
		})
	}
}

func TestCloudDSHJobGetRejectsInvalidReferenceAndSummaryMismatches(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*app.AgentChildSession, *cloudDSHChildResultDocument)
		wantGap string
	}{
		{name: "artifact locator", mutate: func(_ *app.AgentChildSession, doc *cloudDSHChildResultDocument) {
			doc.Artifacts[0].ID = "../../private"
		},
			wantGap: "structured_result_reference_invalid"},
		{name: "evidence locator", mutate: func(_ *app.AgentChildSession, doc *cloudDSHChildResultDocument) {
			doc.VerificationEvidence[0].ID = "https://example.invalid/evidence"
		},
			wantGap: "structured_result_reference_invalid"},
		{name: "incomplete claim without explicit gap", mutate: func(_ *app.AgentChildSession, doc *cloudDSHChildResultDocument) {
			doc.Outcome, doc.SourcesComplete, doc.Gaps = "partial", false, []string{}
		},
			wantGap: "structured_result_outcome_or_completeness_mismatch"},
		{name: "summary mismatch", mutate: func(child *app.AgentChildSession, _ *cloudDSHChildResultDocument) {
			child.Step.Summary = "unrelated summary"
		},
			wantGap: "committed_result_digest_or_summary_mismatch"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			child, document := cloudDSHJobStructuredResultFixtureDocument()
			test.mutate(&child, &document)
			output := cloudDSHEncodeChildResult(t, &child, document)
			if test.name == "summary mismatch" {
				child.Step.Summary = "unrelated summary"
			}
			var view cloudDSHJobResultEnvelope
			if err := json.Unmarshal([]byte(cloudDSHJobResultWithOutput(child, output, nil, true)), &view); err != nil {
				t.Fatal(err)
			}
			if view.ResultAvailable || view.Result != nil || len(view.Gaps) != 1 || view.Gaps[0] != test.wantGap {
				t.Fatalf("mismatch result projection = %+v; want gap=%q", view, test.wantGap)
			}
		})
	}
}

func TestCloudDSHJobGetBindsServerIdentityAndTaskRevision(t *testing.T) {
	child, output := cloudDSHJobStructuredResultFixture(t)
	fence := app.AgentInstanceFence{TaskID: child.TaskID}
	if !cloudDSHJobChildMatchesIdentity(child, fence, child.ParentSessionID, child.SessionID) {
		t.Fatal("authorized child identity was rejected")
	}
	for _, mutate := range []func(*app.AgentChildSession, *app.AgentInstanceFence, *string, *string){
		func(child *app.AgentChildSession, fence *app.AgentInstanceFence, _ *string, _ *string) {
			child.TaskID = "q7654321"
		},
		func(child *app.AgentChildSession, _ *app.AgentInstanceFence, _ *string, _ *string) {
			child.ParentSessionID = "other001"
		},
		func(_ *app.AgentChildSession, _ *app.AgentInstanceFence, _ *string, jobID *string) {
			*jobID = "other001"
		},
	} {
		candidate, candidateFence := child, fence
		actor, jobID := child.ParentSessionID, child.SessionID
		mutate(&candidate, &candidateFence, &actor, &jobID)
		if cloudDSHJobChildMatchesIdentity(candidate, candidateFence, actor, jobID) {
			t.Fatalf("mismatched server identity was accepted: child=%+v fence=%+v actor=%q job=%q", candidate, candidateFence, actor, jobID)
		}
	}
	revision := int64(4)
	currentTask := task.Task{CurrentRevision: &revision}
	if !cloudDSHJobTaskRevisionMatches(child, currentTask) {
		t.Fatal("matching task revision was rejected")
	}
	revision++
	if cloudDSHJobTaskRevisionMatches(child, currentTask) {
		t.Fatal("child result from a different task revision was accepted")
	}
	revision = 0
	child.TaskRevision = 0
	if !cloudDSHJobTaskRevisionMatches(child, currentTask) {
		t.Fatal("initial task revision zero was rejected")
	}
	var view cloudDSHJobResultEnvelope
	if err := json.Unmarshal([]byte(cloudDSHJobResultWithOutput(child, output, nil, false)), &view); err != nil ||
		view.ResultAvailable || view.TaskRevisionCurrent == nil || *view.TaskRevisionCurrent ||
		len(view.Gaps) != 1 || view.Gaps[0] != "child_task_revision_mismatch" {
		t.Fatalf("stale revision result was not withheld: %+v err=%v", view, err)
	}
}

func TestCloudDSHJobGetUsesCommittedCheckpointOutputValidator(t *testing.T) {
	child, output := cloudDSHJobStructuredResultFixture(t)
	child.CheckpointThrough = 0
	payload := cloudDSHCheckpointPayload(child.SessionID, 0, checkpointAssistantText(0, output))
	checkpointDigest := sha256.Sum256(payload)
	child.CheckpointDigest = checkpointDigest[:]
	checkpoints := &cloudDSHTestCheckpoints{commands: []app.AgentCheckpointCommand{{
		Fence: app.AgentCheckpointFence{AgentSessionID: child.SessionID}, From: 0, Through: 0,
		Digest: checkpointDigest[:], Payload: payload,
	}}}
	executor := &CloudDSHExecutor{options: CloudDSHExecutorOptions{Checkpoints: checkpoints}}
	complete, err := executor.cloudDSHJobCompleteOutput(context.Background(), cloudDSHFence("root_session"), child, nil)
	if err != nil || complete != output || len(checkpoints.reads) != 1 {
		t.Fatalf("verified child output = %q reads=%d err=%v", complete, len(checkpoints.reads), err)
	}
	var view cloudDSHJobResultEnvelope
	if err := json.Unmarshal([]byte(cloudDSHJobResultWithOutput(child, complete, nil, true)), &view); err != nil || !view.ResultAvailable {
		t.Fatalf("job_get result = %+v err=%v", view, err)
	}
	wrongDigest := sha256.Sum256([]byte("wrong checkpoint"))
	child.CheckpointDigest = wrongDigest[:]
	if _, err := executor.cloudDSHJobCompleteOutput(context.Background(), cloudDSHFence("root_session"), child, nil); err == nil {
		t.Fatal("mismatched committed checkpoint digest was accepted")
	}
}

func TestCloudDSHChildDelegationToolDocumentsResultContract(t *testing.T) {
	definitions, err := cloudDSHChildDelegationTools(nil, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, definition := range definitions {
		if definition.Name == cloudDSHDelegateToolName {
			if !strings.Contains(definition.Description, `"sources_complete":true`) ||
				!strings.Contains(definition.Description, `"verification_evidence"`) {
				t.Fatalf("delegation tool omitted child result contract: %q", definition.Description)
			}
			return
		}
	}
	t.Fatal("delegation tool definition is missing")
}

func cloudDSHJobStructuredResultFixtureDocument() (app.AgentChildSession, cloudDSHChildResultDocument) {
	checkpointDigest := sha256.Sum256([]byte("checkpoint"))
	child := app.AgentChildSession{TaskID: "q1234567", TaskRevision: 4, SessionID: "child_01", ParentSessionID: "parent01",
		SpawnKey: "spawn001", Background: true, CheckpointThrough: 0, CheckpointDigest: checkpointDigest[:]}
	child.Step = task.Step{ID: "s1234567", TaskID: child.TaskID, Status: task.StepSucceeded}
	document := cloudDSHChildResultDocument{Version: 1, Outcome: "complete",
		Conclusion: "Source checks passed.", Artifacts: []cloudDSHChildResultReference{{ID: "a1234567", Label: "Output file"}},
		VerificationEvidence: []cloudDSHChildResultReference{{ID: "evidence", Label: "Test evidence"}},
		Gaps:                 []string{}, Truncated: false, SourcesComplete: true}
	return child, document
}

func cloudDSHJobStructuredResultFixture(t *testing.T) (app.AgentChildSession, string) {
	t.Helper()
	child, document := cloudDSHJobStructuredResultFixtureDocument()
	output := cloudDSHEncodeChildResult(t, &child, document)
	return child, output
}

func cloudDSHEncodeChildResult(t *testing.T, child *app.AgentChildSession, document cloudDSHChildResultDocument) string {
	t.Helper()
	output, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	cloudDSHSetResultReference(child, string(output))
	return string(output)
}

func cloudDSHSetResultReference(child *app.AgentChildSession, output string) {
	child.ResultBytes = int64(len(output))
	resultDigest := sha256.Sum256([]byte(output))
	child.ResultSHA256 = resultDigest[:]
	child.Step.Summary, child.Step.SummaryTruncated = cloudDSHShortChildSummary(output)
}
