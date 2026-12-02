package app

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
	"morde/server/internal/domain/workspace"
)

func TestCloudDSHWorkspaceRangeRepeatConfirmsRealBrokerResultsWithoutReadingFile(t *testing.T) {
	ctx := context.Background()
	fixture, store, broker, workspaceStore, current := newCloudDSHT08WorkspaceBroker(t)
	content := []byte("verified range")
	file := syncServiceFile("evidence.txt", content)
	workspaceStore.snapshots[0] = []workspace.File{file}
	manifest, err := workspace.ManifestSHA256([]workspace.File{file})
	if err != nil {
		t.Fatal(err)
	}
	current.ContextDigest, err = hex.DecodeString(manifest)
	if err != nil {
		t.Fatal(err)
	}
	current.Authorization = task.Authorization{Kind: "session", Version: 1, TokenID: "t1234567", ExpiresAt: current.Lease.ExpiresAt}
	revision := int64(0)
	current.CurrentRevision, current.DesiredRevision = &revision, &revision
	args := map[string]any{"expected_revision": 0, "path": file.Path, "start_byte": 0, "max_bytes": 16}
	next := workspaceToolCall(t, cloudDSHWorkspaceRangeToolName, "next-range", args)
	bindCloudDSHStepGateTestCall(&current, &next)
	store.details.Task = current
	authorizer := &cloudDSHRevokingTaskAuthorizer{authorization: current.Authorization, validCalls: 50}
	fixture.executor.authorizer = authorizer
	blocks := broker.workspaceTools.workspaces.blocks.(*syncBlockMemory)
	blocks.data[file.SHA256] = content
	normalized, ok := ParseWorkspaceRangeRepeatArguments(next.Arguments)
	if !ok {
		t.Fatal("normal range arguments were rejected")
	}
	var proof WorkspaceRangeRepeatResult
	var originalOutput string
	var successful []ModelToolCall
	for i := 0; i < WorkspaceRangeRepeatMinSuccesses; i++ {
		call := workspaceToolCall(t, next.Name, fmt.Sprintf("actual_read_%d", i), args)
		call.TaskFence = next.TaskFence
		result, err := broker.Execute(ctx, store.details.Task, call)
		if err != nil || result.Status != AgentToolSucceeded {
			t.Fatalf("executed read %d = %+v, %v", i, result, err)
		}
		var valid bool
		proof, valid = normalized.Result(result.Output)
		originalOutput = result.Output
		_, live := normalized.Result(strings.Replace(result.Output, `"immutable_revision"`, `"live_directory"`, 1))
		if !valid || live {
			t.Fatalf("invalid authorized result %s", result.Output)
		}
		successful = append(successful, call)
	}
	// The next admission must succeed without the block being available.
	// An accidental content read or Broker dispatch would return a failure.
	delete(blocks.data, file.SHA256)
	if confirmed, err := broker.ConfirmWorkspaceRangeRepeat(ctx, store.details.Task, next, proof, successful, false); err != nil || !confirmed ||
		store.details.Task.Usage.ToolCalls != WorkspaceRangeRepeatMinSuccesses {
		t.Fatalf("repeat confirmation touched file bytes or consumed a tool call: confirmed=%v usage=%v error=%v",
			confirmed, store.details.Task.Usage.ToolCalls, err)
	}
	var first *task.Step
	for i := range store.details.Steps {
		if store.details.Steps[i].ToolCallKey == successful[0].CallID {
			first = &store.details.Steps[i]
			break
		}
	}
	if first == nil {
		t.Fatal("first read did not persist a Task Step")
	}
	staleRevision := int64(2)
	first.TaskRevision = &staleRevision
	if confirmed, err := broker.ConfirmWorkspaceRangeRepeat(ctx, store.details.Task, next, proof, successful, true); err != nil || confirmed {
		t.Fatalf("repeat confirmation accepted a successful step from another revision: confirmed=%v error=%v", confirmed, err)
	}
	first.TaskRevision = &revision
	nextRevision := int64(1)
	store.details.Task.CurrentRevision, store.details.Task.DesiredRevision = &nextRevision, &nextRevision
	revisedFence := *next.TaskFence
	revisedFence.TaskRevision = nextRevision
	revised := next
	revised.TaskFence = &revisedFence
	stepCount := len(store.details.Steps)
	if confirmed, err := broker.ConfirmWorkspaceRangeRepeat(ctx, store.details.Task, revised, proof, successful, true); err != nil || !confirmed ||
		len(store.details.Steps) != stepCount {
		t.Fatalf("exact historical denial changed after Task revision: confirmed=%v err=%v", confirmed, err)
	}
	previous := successful[0]
	previous.TaskFence = &revisedFence
	blocks.data[file.SHA256] = content
	if restored, err := broker.Reconcile(ctx, store.details.Task, previous, &originalOutput); err != nil ||
		restored.Status != AgentToolSucceeded || restored.Output != originalOutput || len(store.details.Steps) != stepCount {
		t.Fatalf("verified historical read was changed or written into the new Task revision: result=%+v err=%v", restored, err)
	}
	revised.CallID = "new-revision-read"
	if confirmed, err := broker.ConfirmWorkspaceRangeRepeat(ctx, store.details.Task, revised, proof, successful, false); err != nil || confirmed {
		t.Fatalf("new Task revision inherited the old range count: confirmed=%v err=%v", confirmed, err)
	}
	if read, err := broker.Execute(ctx, store.details.Task, revised); err != nil || read.Status != AgentToolSucceeded ||
		store.details.Task.Usage.ToolCalls != WorkspaceRangeRepeatMinSuccesses+1 {
		t.Fatalf("new Task revision could not read the requested range: result=%+v err=%v", read, err)
	}
	revised.CallID = next.CallID
	authorizer.validCalls = 0
	if confirmed, err := broker.ConfirmWorkspaceRangeRepeat(ctx, store.details.Task, revised, proof, successful, true); domain.CodeOf(err) != domain.CodeUnauthenticated || confirmed {
		t.Fatalf("repeat confirmation reused a result after permission withdrawal: confirmed=%v error=%v", confirmed, err)
	}
	if restored, err := broker.Reconcile(ctx, store.details.Task, previous, &originalOutput); domain.CodeOf(err) != domain.CodeUnauthenticated ||
		restored.Status == AgentToolSucceeded {
		t.Fatalf("historical read reused stale authorization: result=%+v err=%v", restored, err)
	}
}
