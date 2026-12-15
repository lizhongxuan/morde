package worker

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"morde/server/internal/app"
)

type childWaitReleaseTestStore struct {
	calls int
	err   error
}

func (s *childWaitReleaseTestStore) ReleasePlanChildWaits(context.Context, app.TaskPlanStepWaitRelease) error {
	s.calls++
	return s.err
}

func TestPlanChildWaitReleaseRequiresStoreConfirmation(t *testing.T) {
	pending := cloudDSHPlanStepWaitReleasePending{}
	store := &childWaitReleaseTestStore{}
	if err := releaseCloudDSHPlanStepWaitsAfterStop(context.Background(), store, pending); err != nil || store.calls != 1 {
		t.Fatalf("confirmed release failed: calls=%d err=%v", store.calls, err)
	}
	store.err = errors.New("independent work remains")
	if err := releaseCloudDSHPlanStepWaitsAfterStop(context.Background(), store, pending); !errors.Is(err, errCloudDSHBackgroundResultPending) {
		t.Fatalf("unconfirmed release did not remain recoverable: %v", err)
	}
	if err := releaseCloudDSHPlanStepWaitsAfterStop(context.Background(), nil, pending); !errors.Is(err, errCloudDSHBackgroundResultPending) {
		t.Fatalf("missing release service did not remain recoverable: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before := store.calls
	if err := releaseCloudDSHPlanStepWaitsAfterStop(ctx, store, pending); !errors.Is(err, context.Canceled) || store.calls != before {
		t.Fatalf("cancelled Task was parked: calls=%d err=%v", store.calls, err)
	}
}

func TestChildWaitDelegateSchemaPreservesLegacyAndRequiresStrictPlan(t *testing.T) {
	wait := app.CloudDSHTaskWaitDefinition()
	strict := app.AgentToolDefinition{ModelTool: app.ModelTool{Name: "morde_task_plan_step_complete"}}
	withoutStrict := []app.AgentToolDefinition{wait}
	withStrict := []app.AgentToolDefinition{wait, strict}
	if bytes.Contains(cloudDSHDelegateTool(withStrict).Parameters, []byte(wait.Name)) ||
		bytes.Contains(cloudDSHDelegateToolWithChildWait(withoutStrict).Parameters, []byte(wait.Name)) {
		t.Fatal("historical or non-DAG delegate exposed the child wait")
	}
	if !bytes.Contains(cloudDSHDelegateToolWithChildWait(withStrict).Parameters, []byte(wait.Name)) {
		t.Fatal("strict DAG child-wait schema lacks the wait tool")
	}
}

func TestChildWaitDelegateRequiresBackgroundWorkAndCurrentPlan(t *testing.T) {
	wait := app.CloudDSHTaskWaitDefinition()
	strict := app.AgentToolDefinition{ModelTool: app.ModelTool{Name: "morde_task_plan_step_complete"}}
	withStrict := []app.AgentToolDefinition{wait, strict}
	for _, test := range []struct {
		name  string
		raw   string
		tools []app.AgentToolDefinition
		valid bool
	}{
		{"background work", `{"title":"Work","objective":"Wait","tool_names":["morde_task_wait"],"run_in_background":true}`, withStrict, true},
		{"foreground work", `{"title":"Work","objective":"Wait","tool_names":["morde_task_wait"]}`, withStrict, false},
		{"consult", `{"title":"[consult] Work","objective":"Wait","tool_names":["morde_task_wait"],"run_in_background":true}`, withStrict, false},
		{"old plan", `{"title":"Work","objective":"Wait","tool_names":["morde_task_wait"],"run_in_background":true}`, []app.AgentToolDefinition{wait}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, definitions, err := validateCloudDSHDelegateArguments([]byte(test.raw), test.tools)
			if test.valid && (err != nil || len(definitions) != 1 || definitions[0].Name != wait.Name) {
				t.Fatalf("authorized wait rejected: %+v err=%v", definitions, err)
			}
			if !test.valid && err == nil {
				t.Fatal("unauthorized child wait was accepted")
			}
		})
	}
}
