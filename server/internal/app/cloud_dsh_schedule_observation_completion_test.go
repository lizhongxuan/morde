package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"morde/server/internal/domain/identity"
	"morde/server/internal/domain/schedule"
	"morde/server/internal/domain/task"
)

func TestCloudDSHCompletionSamplesOnlyPersistedScheduleObservation(t *testing.T) {
	const validResult = `{"fingerprint":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","origin":"https://example.test","match_count":1}`
	const isoDate = "2028-02-29"
	digest := sha256.Sum256([]byte(isoDate))
	dateHash := hex.EncodeToString(digest[:])
	dateResult := func(date, origin string) string {
		payload, _ := json.Marshal(runtimeBrowserObservationResult{Fingerprint: dateHash, Origin: origin, MatchCount: 1, ISODate: date})
		return string(payload)
	}
	for _, check := range []struct {
		name            string
		isScheduled     bool
		handlerErr      error
		field           schedule.ObservationField
		hostResult      string
		wantFingerprint string
		wantDate        string
		wantCalls       int32
	}{
		{"trusted run observation", true, nil, schedule.ObservationText, validResult, strings.Repeat("a", 64), "", 1},
		{"ordinary conversation ignores observation", false, nil, schedule.ObservationText, validResult, "", "", 0},
		{"read failure is not a measured outcome", true, errors.New("synthetic fetch failed"), schedule.ObservationText, validResult, "", "", 1},
		{"verified ISO date", true, nil, schedule.ObservationISODate, dateResult(isoDate, "https://example.test"), dateHash, isoDate, 1},
		{"legacy Host date missing", true, nil, schedule.ObservationISODate, validResult, "", "", 1},
		{"bad date digest", true, nil, schedule.ObservationISODate, dateResult("2028-03-01", "https://example.test"), "", "", 1},
		{"cross origin", true, nil, schedule.ObservationISODate, dateResult(isoDate, "https://wrong.example.test"), "", "", 1},
	} {
		t.Run(check.name, func(t *testing.T) {
			handler := &runtimeToolTestHandler{capability: "browser.observe", action: "field", result: check.hostResult, err: check.handlerErr}
			fixture := newRuntimeToolExecutorFixture(t, []runtimeToolHandlerSpec{{handler: handler}})
			store := &cloudDSHBrokerTaskStore{runtimeToolTaskStore: fixture.store}
			fixture.executor.store = store
			store.details.ScheduleObservation = &schedule.ObservationSpec{
				URL: "https://example.test/weekly", Selector: "#release", Field: check.field,
			}
			setCloudDSHCompletionFence(&store.details.Task)
			store.details.Task.FileDeliveryIntent = task.FileDeliveryNone
			store.details.Task.WorkspaceID = ""
			store.details.Task.InputRevision = nil
			store.details.Task.WorkspaceCheckpointRevision = nil
			if check.isScheduled {
				store.details.Task.Authorization.Kind = string(identity.KindScheduleTask)
			}
			args, err := json.Marshal(store.details.ScheduleObservation)
			if err != nil {
				t.Fatal(err)
			}
			// Production ReadTaskFence knows the instance from Host registration.
			prepared, err := fixture.executor.Prepare(context.Background(), AgentToolRequest{
				Task: store.details.Task, Call: ModelToolCall{CallID: "fixture-prepare", Name: runtimeToolBrowserObserveField},
				Arguments: args, OperationKey: "fixture-prepare", RequiredScope: identity.ScopeComputerObserve, Fence: fixture.fence,
			})
			if err != nil || prepared.Status != AgentToolReady {
				t.Fatalf("prepare observation fixture: %#v err=%v", prepared, err)
			}
			fixture.fences.fence = prepared.Fence
			broker, err := NewCloudDSHToolBroker(store, fixture.executor, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			claimed := store.details.Task
			if err := broker.Complete(context.Background(), claimed, cloudDSHCompletionFor(claimed, "Checked the weekly page.", nil)); err != nil {
				t.Fatal(err)
			}
			final := store.committedTaskProgress[len(store.committedTaskProgress)-1]
			if final.Status != task.StatusCompleted || final.ObservationFingerprint != check.wantFingerprint || final.ObservationISODate != check.wantDate || handler.calls.Load() != check.wantCalls {
				t.Fatalf("final status=%s fingerprint=%q date=%q calls=%d; want completed/%q/%q/%d; steps=%#v",
					final.Status, final.ObservationFingerprint, final.ObservationISODate, handler.calls.Load(), check.wantFingerprint, check.wantDate, check.wantCalls, store.details.Steps)
			}
		})
	}
}
