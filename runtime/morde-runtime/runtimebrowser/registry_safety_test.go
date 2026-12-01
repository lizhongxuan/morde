package runtimebrowser

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"morde-runtime/internal/operationstore"
)

func TestBrowserRegistryKeepsTaskOwnershipAndUncertainOperationsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	open := func() *registry {
		t.Helper()
		r, err := openRegistry(dir, uint32(os.Geteuid()), nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := open()
	binding := operationBinding{OperationID: "o1234567", TaskID: "q1234567", Action: "click"}
	if err := r.begin(binding); err != nil {
		t.Fatal(err)
	}
	if err := r.setTaskContext(binding.TaskID, "context-1"); err != nil {
		t.Fatal(err)
	}
	if err := r.bindOperation(binding.OperationID, "context-1", "target-1"); err != nil {
		t.Fatal(err)
	}
	if err := r.ownTarget(ownedTarget{TaskID: binding.TaskID, ContextID: "context-1", TargetID: "target-1"}); err != nil {
		t.Fatal(err)
	}
	if err := r.markEffectStarted(binding.OperationID); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := open()
	defer reopened.Close()
	if persisted, ok := reopened.operation(binding.OperationID); !ok || !persisted.EffectMayHaveRun || persisted.Completed {
		t.Fatalf("uncertain operation not preserved: %+v, found=%v", persisted, ok)
	}
	if !errors.Is(reopened.begin(binding), errRegistryConflict) {
		t.Fatal("reopening allowed an existing operation to be replayed")
	}
	if _, ok := reopened.target("q7654321", "target-1"); ok {
		t.Fatal("another task could claim the target")
	}
	if _, ok := reopened.target(binding.TaskID, "target-1"); !ok || !reopened.ownsContext(binding.TaskID, "context-1") {
		t.Fatal("task target ownership was lost after reopening")
	}
	if err := reopened.setTaskContext(binding.TaskID, "different-context"); !errors.Is(err, errRegistryConflict) {
		t.Fatalf("task context replacement error = %v", err)
	}
	if err := reopened.reconcileContexts([]string{"context-1"}); err == nil {
		t.Fatal("live context from a previous runtime was adopted")
	}
	if err := reopened.reconcileContexts(nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := reopened.target(binding.TaskID, "target-1"); ok {
		t.Fatal("closed context retained its target")
	}
	if persisted, ok := reopened.operation(binding.OperationID); !ok || !persisted.EffectMayHaveRun {
		t.Fatal("cleanup discarded an uncertain operation")
	}
}

func TestBrowserRegistryRejectsUnsafePathsAndCorruptJournalEvents(t *testing.T) {
	uid := uint32(os.Geteuid())
	if _, err := openRegistry("relative/path", uid, nil); err == nil {
		t.Fatal("relative registry path accepted")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := openRegistry(dir, uid, nil); err == nil {
		t.Fatal("non-private registry directory accepted")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := openRegistry(alias, uid, nil); err == nil {
		t.Fatal("symlink registry directory accepted")
	}
	r := &registry{tasks: map[string]taskContext{}, targets: map[string]ownedTarget{}, operations: map[string]operationBinding{}}
	cases := []struct{ kind, value string }{
		{"browser.operation", `{"operation_id":"bad","task_id":"q1234567","action":"click"}`},
		{"browser.operation", `{"operation_id":"o1234567","task_id":"q1234567","action":"click","context_id":"../unsafe"}`},
		{"browser.task_context", `{"task_id":"q1234567","context_id":"ctx-1","unexpected":true}`},
		{"browser.target_owned", `{"target_id":"tab-1","task_id":"bad","context_id":"ctx-1"}`},
		{"browser.context_closed", `{"task_id":"q1234567","context_id":"ctx-1"} {}`},
		{"browser.unknown", `{}`},
	}
	for _, tc := range cases {
		if err := r.apply(tc.kind, json.RawMessage(tc.value)); err == nil {
			t.Errorf("accepted corrupt event %s: %s", tc.kind, tc.value)
		}
	}
}

type failingBrowserLedger struct{}

func (failingBrowserLedger) Events() ([]operationstore.Event, error) { return nil, nil }
func (failingBrowserLedger) Append(string, any) error                { return errors.New("disk unavailable") }
func (failingBrowserLedger) Ready() bool                             { return false }
func (failingBrowserLedger) Close() error                            { return nil }

func TestBrowserRegistryDoesNotApplyUnjournaledChanges(t *testing.T) {
	r := &registry{store: failingBrowserLedger{}, tasks: map[string]taskContext{}, targets: map[string]ownedTarget{}, operations: map[string]operationBinding{}}
	binding := operationBinding{OperationID: "o1234567", TaskID: "q1234567", Action: "click"}
	if err := r.begin(binding); err == nil {
		t.Fatal("operation succeeded without a durable journal")
	}
	if _, ok := r.operation(binding.OperationID); ok {
		t.Fatal("failed journal write changed in-memory operations")
	}
	if err := r.setTaskContext(binding.TaskID, "context-1"); err == nil {
		t.Fatal("task context succeeded without a durable journal")
	}
	if _, ok := r.taskContext(binding.TaskID); ok || r.healthy() {
		t.Fatal("failed journal write changed state or left registry healthy")
	}
}
