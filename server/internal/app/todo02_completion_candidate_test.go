package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

func TestCompletionArtifactsKeepSeparateTaskRevisionCandidates(t *testing.T) {
	revision := int64(2)
	current := task.Task{ID: "q1234567", WorkspaceID: "w1234567", CurrentRevision: &revision}
	step := task.Step{ID: "s1234567", TaskID: current.ID}
	old := task.Artifact{
		ID: "a1234567", TaskID: current.ID, TaskRevision: 1, StepID: "s7654321",
		Label: "main.go", Path: "main.go", MediaType: "text/plain", WorkspaceID: current.WorkspaceID,
		Revision: 10, SizeBytes: 1, SHA256: strings.Repeat("a", 64),
	}
	verified := AgentVerifiedArtifact{
		Label: "main.go", Path: "main.go", MediaType: "text/plain", WorkspaceID: current.WorkspaceID,
		Revision: 11, SizeBytes: 2, SHA256: strings.Repeat("b", 64),
	}
	details := TaskDetails{Task: current, Artifacts: []task.Artifact{old}}
	prepared, err := prepareCloudDSHVerifiedArtifacts(details, step, []AgentVerifiedArtifact{verified})
	if err != nil || len(prepared) != 1 {
		t.Fatalf("new candidate after old revision = %#v, %v", prepared, err)
	}
	if prepared[0].ID == old.ID || prepared[0].Revision != verified.Revision || prepared[0].SHA256 != verified.SHA256 {
		t.Fatalf("new candidate reused historical artifact: %#v", prepared[0])
	}

	stored := prepared[0]
	stored.TaskRevision = revision
	details.Artifacts = append(details.Artifacts, stored)
	recovered, err := prepareCloudDSHVerifiedArtifacts(details, step, []AgentVerifiedArtifact{verified})
	if err != nil || len(recovered) != 1 || recovered[0].ID != stored.ID {
		t.Fatalf("same revision recovery = %#v, %v", recovered, err)
	}

	verified.SHA256 = strings.Repeat("c", 64)
	if _, err := prepareCloudDSHVerifiedArtifacts(details, step, []AgentVerifiedArtifact{verified}); err == nil {
		t.Fatal("same revision accepted different candidate bytes during recovery")
	}
}

func TestCompletionArtifactsUseFinalWorkspaceCandidate(t *testing.T) {
	fixture, store, broker, workspaceStore, current := newCloudDSHT08WorkspaceBroker(t)
	workspaceRevision := int64(2)
	current.WorkspaceCheckpointRevision = &workspaceRevision
	setCloudDSHCompletionFence(&current)
	store.details.Task = current

	firstContent := []byte("first change")
	secondContent := []byte("second change")
	first := syncServiceFile("first.txt", firstContent)
	second := syncServiceFile("second.txt", secondContent)
	workspaceStore.workspace.Revision = workspaceRevision
	workspaceStore.snapshots[1] = []workspace.File{first}
	workspaceStore.snapshots[2] = []workspace.File{first, second}
	fixture.workspaceBlocks = &proofBlocks{syncBlockMemory: newSyncBlockMemory()}
	fixture.workspaceBlocks.data[first.SHA256] = firstContent
	fixture.workspaceBlocks.data[second.SHA256] = secondContent
	fixture.executor.workspaces.(*WorkspaceSyncService).blocks = fixture.workspaceBlocks

	var inputs []ModelInput
	for _, item := range []struct {
		callID, path, content string
		base, published       int64
		files                 []workspace.File
	}{
		{"first-write", first.Path, string(firstContent), 0, 1, []workspace.File{first}},
		{"second-write", second.Path, string(secondContent), 1, 2, []workspace.File{first, second}},
	} {
		call := workspaceToolCall(t, cloudDSHWorkspaceWriteToolName, item.callID,
			cloudDSHWorkspaceWriteArguments{ExpectedRevision: item.base, Path: item.path, Content: item.content})
		requestHash, err := agentOperationHash(call.Name, json.RawMessage(call.Arguments))
		if err != nil {
			t.Fatal(err)
		}
		manifest, err := workspace.ManifestTreeWithMetadataSHA256(item.files, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		operationKey := agentOperationKey(call.CallID)
		receipt := TaskWorkspacePublishReceipt{State: TaskWorkspacePublishSucceeded, WorkspaceID: current.WorkspaceID,
			BaseRevision: item.base, PublishedRevision: item.published, ManifestSHA256: manifest,
			TaskRevision: *current.CurrentRevision, CallID: call.CallID, ToolName: call.Name,
			ApprovalID: "r1234567", ApprovalVersion: 1, ApprovalRequestHash: hex.EncodeToString(requestHash[:]),
			RequestHash: hex.EncodeToString(requestHash[:])}
		key := taskWorkspacePublishReceiptKey(current.ID, operationKey)
		workspaceStore.taskWorkspacePublishReceipts[key] = receipt
		workspaceStore.taskWorkspacePublishCommands[key] = TaskWorkspacePublishCommand{
			OwnerID: current.OwnerID, TaskID: current.ID, WorkspaceID: current.WorkspaceID,
			BaseRevision: item.base, RequestHash: requestHash[:], TaskRevision: receipt.TaskRevision,
			CallID: receipt.CallID, ToolName: receipt.ToolName, ApprovalID: receipt.ApprovalID,
			ApprovalVersion: receipt.ApprovalVersion, ApprovalRequestHash: requestHash[:],
		}
		inputs = append(inputs, ModelInput{Type: "function_call", CallID: call.CallID, Name: call.Name, Arguments: call.Arguments},
			ModelInput{Type: "function_call_output", CallID: call.CallID, Output: cloudDSHWorkspaceReceiptResult(receipt, operationKey).Output})
	}
	capture := &cloudDSHArtifactCaptureStore{cloudDSHBrokerTaskStore: store}
	broker.store = capture
	// A later committed revision must not substitute new bytes for an earlier
	// write whose result is still attributed to the task.
	changedFirst := syncServiceFile(first.Path, []byte("changed after first write"))
	workspaceStore.snapshots[2] = []workspace.File{changedFirst, second}
	changedManifest, err := workspace.ManifestTreeWithMetadataSHA256(workspaceStore.snapshots[2], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	secondKey := taskWorkspacePublishReceiptKey(current.ID, agentOperationKey("second-write"))
	originalReceipt := workspaceStore.taskWorkspacePublishReceipts[secondKey]
	changedReceipt := originalReceipt
	changedReceipt.ManifestSHA256 = changedManifest
	workspaceStore.taskWorkspacePublishReceipts[secondKey] = changedReceipt
	inputs[3].Output = cloudDSHWorkspaceReceiptResult(changedReceipt, agentOperationKey("second-write")).Output
	if err := broker.Complete(context.Background(), current, cloudDSHCompletionFor(current, "Two files are ready.", inputs)); domain.CodeOf(err) != domain.CodeWorkspaceConflict {
		t.Fatalf("completion accepted substituted content: %v", err)
	}
	workspaceStore.snapshots[2] = []workspace.File{first, second}
	workspaceStore.taskWorkspacePublishReceipts[secondKey] = originalReceipt
	inputs[3].Output = cloudDSHWorkspaceReceiptResult(originalReceipt, agentOperationKey("second-write")).Output
	if err := broker.Complete(context.Background(), current, cloudDSHCompletionFor(current, "Two files are ready.", inputs)); err != nil {
		t.Fatalf("complete Task after two Workspace writes: %v", err)
	}
	if len(capture.progress.Artifacts) != 2 {
		t.Fatalf("completed artifacts = %#v", capture.progress.Artifacts)
	}
	for _, artifact := range capture.progress.Artifacts {
		if artifact.Revision != workspaceRevision {
			t.Fatalf("artifact %s belongs to revision %d, final candidate is %d", artifact.Path, artifact.Revision, workspaceRevision)
		}
	}
	var event struct {
		Detail struct {
			CandidateState string `json:"workspace_candidate_state"`
			Candidate      struct {
				TaskRevision      int64  `json:"task_revision"`
				WorkspaceID       string `json:"workspace_id"`
				InputRevision     int64  `json:"input_revision"`
				InputManifest     string `json:"input_manifest_sha256"`
				BaseRevision      int64  `json:"base_revision"`
				WorkspaceRevision int64  `json:"workspace_revision"`
				ManifestSHA256    string `json:"manifest_sha256"`
			} `json:"workspace_candidate"`
		} `json:"detail"`
	}
	if err := json.Unmarshal(capture.progress.Event.Payload, &event); err != nil {
		t.Fatal(err)
	}
	if event.Detail.CandidateState != "fixed" || event.Detail.Candidate.TaskRevision != *current.CurrentRevision ||
		event.Detail.Candidate.WorkspaceID != current.WorkspaceID || event.Detail.Candidate.InputRevision != *current.InputRevision ||
		event.Detail.Candidate.InputManifest != hex.EncodeToString(current.ContextDigest) || event.Detail.Candidate.BaseRevision != originalReceipt.BaseRevision ||
		event.Detail.Candidate.WorkspaceRevision != workspaceRevision || event.Detail.Candidate.ManifestSHA256 != originalReceipt.ManifestSHA256 {
		t.Fatalf("completion did not record the final candidate identity: %+v", event.Detail)
	}

	// Older receipts can contain an output revision without proving which task
	// revision authorized it. They remain usable as legacy artifacts, but cannot
	// be presented as a fixed execution candidate.
	for _, test := range []struct {
		name   string
		mutate func(*TaskWorkspacePublishReceipt)
	}{
		{"missing approval", func(receipt *TaskWorkspacePublishReceipt) { receipt.ApprovalID = "" }},
		{"wrong call", func(receipt *TaskWorkspacePublishReceipt) { receipt.CallID = "other-call" }},
		{"wrong tool", func(receipt *TaskWorkspacePublishReceipt) { receipt.ToolName = "other-tool" }},
		{"missing approval version", func(receipt *TaskWorkspacePublishReceipt) { receipt.ApprovalVersion = 0 }},
		{"wrong approval request", func(receipt *TaskWorkspacePublishReceipt) { receipt.ApprovalRequestHash = strings.Repeat("a", 64) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			unbound := originalReceipt
			test.mutate(&unbound)
			workspaceStore.taskWorkspacePublishReceipts[secondKey] = unbound
			command := workspaceStore.taskWorkspacePublishCommands[secondKey]
			command.CallID, command.ToolName, command.ApprovalID = unbound.CallID, unbound.ToolName, unbound.ApprovalID
			command.ApprovalVersion = unbound.ApprovalVersion
			command.ApprovalRequestHash, _ = hex.DecodeString(unbound.ApprovalRequestHash)
			workspaceStore.taskWorkspacePublishCommands[secondKey] = command
			artifacts, candidate, _, err := broker.verifyHostlessWorkspaceToolHistory(context.Background(), current, inputs)
			if err != nil || len(artifacts) != 2 || candidate != nil {
				t.Fatalf("unbound receipt = artifacts %#v, candidate %#v, err %v", artifacts, candidate, err)
			}
		})
	}
}
