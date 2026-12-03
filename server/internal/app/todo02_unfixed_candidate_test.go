package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"testing"

	"morde/server/internal/domain/conversation"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

func TestTODO02UnfixedCandidatePreservesResultAndMarksCurrentStep(t *testing.T) {
	for _, test := range []struct {
		name   string
		bound  bool
		stream bool
	}{
		{name: "legacy receipt"},
		{name: "legacy receipt with existing stream", stream: true},
		{name: "fixed receipt with existing stream", bound: true, stream: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, store, broker, workspaceStore, current := newCloudDSHT08WorkspaceBroker(t)
			revision := int64(1)
			current.WorkspaceCheckpointRevision = &revision
			setCloudDSHCompletionFence(&current)
			store.details.Task = current
			content := []byte("saved candidate content")
			file := syncServiceFile("candidate.txt", content)
			workspaceStore.workspace.Revision = revision
			workspaceStore.snapshots[revision] = []workspace.File{file}
			fixture.workspaceBlocks = &proofBlocks{syncBlockMemory: newSyncBlockMemory()}
			fixture.workspaceBlocks.data[file.SHA256] = content
			fixture.executor.workspaces.(*WorkspaceSyncService).blocks = fixture.workspaceBlocks
			call := workspaceToolCall(t, cloudDSHWorkspaceWriteToolName, "candidate-write", cloudDSHWorkspaceWriteArguments{
				ExpectedRevision: 0, Path: file.Path, Content: string(content),
			})
			requestHash, err := agentOperationHash(call.Name, json.RawMessage(call.Arguments))
			if err != nil {
				t.Fatal(err)
			}
			manifest, err := workspace.ManifestTreeWithMetadataSHA256([]workspace.File{file}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			operationKey := agentOperationKey(call.CallID)
			receipt := TaskWorkspacePublishReceipt{State: TaskWorkspacePublishSucceeded, WorkspaceID: current.WorkspaceID,
				BaseRevision: 0, PublishedRevision: revision, ManifestSHA256: manifest,
				RequestHash: hex.EncodeToString(requestHash[:]), TaskRevision: *current.CurrentRevision, CallID: call.CallID, ToolName: call.Name}
			command := TaskWorkspacePublishCommand{OwnerID: current.OwnerID, TaskID: current.ID, WorkspaceID: current.WorkspaceID,
				BaseRevision: 0, RequestHash: requestHash[:], TaskRevision: receipt.TaskRevision, CallID: receipt.CallID, ToolName: receipt.ToolName}
			if test.bound {
				receipt.ApprovalID, receipt.ApprovalVersion, receipt.ApprovalRequestHash = "r1234567", 1, hex.EncodeToString(requestHash[:])
				command.ApprovalID, command.ApprovalVersion, command.ApprovalRequestHash = receipt.ApprovalID, receipt.ApprovalVersion, requestHash[:]
			}
			key := taskWorkspacePublishReceiptKey(current.ID, operationKey)
			workspaceStore.taskWorkspacePublishReceipts[key] = receipt
			workspaceStore.taskWorkspacePublishCommands[key] = command
			inputs := []ModelInput{{Type: "function_call", CallID: call.CallID, Name: call.Name, Arguments: call.Arguments},
				{Type: "function_call_output", CallID: call.CallID, Output: cloudDSHWorkspaceReceiptResult(receipt, operationKey).Output}}
			completion := cloudDSHCompletionFor(current, "Candidate ready.", inputs)
			if test.stream {
				completion.StreamMessageID, completion.StreamTurnID = "m1234567", "s1234567"
				store.details.AssistantMessage = &AssistantMessageSnapshot{Message: conversation.Message{ID: completion.StreamMessageID, Content: "Candidate "},
					Status: AssistantMessageStreaming, TaskRevision: current.CurrentRevision}
				store.details.Steps = []task.Step{{ID: completion.StreamTurnID, TaskID: current.ID, Sequence: 1, Kind: "result", Status: task.StepRunning}}
			}
			capture := &cloudDSHArtifactCaptureStore{cloudDSHBrokerTaskStore: store}
			broker.store = capture
			if err := broker.Complete(context.Background(), current, completion); err != nil {
				t.Fatal(err)
			}
			var event struct {
				Detail struct {
					CandidateState string `json:"workspace_candidate_state"`
				} `json:"detail"`
			}
			if err := json.Unmarshal(capture.progress.Event.Payload, &event); err != nil {
				t.Fatal(err)
			}
			if capture.progress.Status != task.StatusCompleted || !capture.progress.PublishResultMessage ||
				capture.progress.Result != completion.Result || len(capture.progress.Artifacts) != 1 || len(capture.progress.Steps) != 1 {
				t.Fatalf("completion changed verified result or artifact: %+v", capture.progress)
			}
			step := capture.progress.Steps[0]
			if step.ID != capture.progress.CurrentStep || capture.progress.Artifacts[0].StepID != step.ID ||
				(test.stream && step.ID != completion.StreamTurnID) {
				t.Fatalf("completion changed result or stream identity: step=%+v artifacts=%+v", step, capture.progress.Artifacts)
			}
			const unfixed = "文件已保存，但尚不能确认它们属于本次任务的最终交付版本。"
			if test.bound {
				if event.Detail.CandidateState != "fixed" || step.Summary == unfixed {
					t.Fatalf("fixed candidate retained an unfixed notice: state=%s summary=%q", event.Detail.CandidateState, step.Summary)
				}
			} else if event.Detail.CandidateState != "unfixed" || step.Summary != unfixed {
				t.Fatalf("unfixed candidate lacks current result notice: state=%s summary=%q", event.Detail.CandidateState, step.Summary)
			}
		})
	}
}

func TestTODO02UnfixedHostCandidateMarksCurrentVerificationStep(t *testing.T) {
	_, store, broker, _, current := newCloudDSHT08WorkspaceBroker(t)
	current.HostID = "h1234567"
	setCloudDSHCompletionFence(&current)
	capture := &cloudDSHArtifactCaptureStore{cloudDSHBrokerTaskStore: store}
	broker.store = capture
	step := task.Step{ID: "s1234567", TaskID: current.ID, Sequence: 1, Kind: "verification", Status: task.StepSucceeded,
		Title: "Verify cloud task output", TaskRevision: current.CurrentRevision}
	detail := cloudDSHWorkspaceCompletionDetail(current, nil, true, "verified file")
	if err := broker.completeWithRecordCapture(context.Background(), current, step, current.Usage, "Saved.", nil,
		detail, "", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if capture.progress.Status != task.StatusCompleted || capture.progress.CurrentStep != step.ID ||
		len(capture.progress.Steps) != 1 || capture.progress.Steps[0].Kind != "verification" ||
		capture.progress.Steps[0].TaskRevision == nil || *capture.progress.Steps[0].TaskRevision != *current.CurrentRevision ||
		capture.progress.Steps[0].Summary != "文件已保存，但尚不能确认它们属于本次任务的最终交付版本。" {
		t.Fatalf("unfixed Host candidate did not retain its current verification step: %+v", capture.progress)
	}
}
