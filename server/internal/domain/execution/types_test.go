package execution

import "testing"

func TestRuntimeStateRequiresConsistentIdentityAndFailureReason(t *testing.T) {
	validRunning := Runtime{State: RuntimeStateRunning, RuntimeID: "runtime-1", RuntimeGeneration: 1, MaxConcurrentTasks: 4, ActiveTaskCount: 2}
	cases := []struct {
		name  string
		value Runtime
		want  bool
	}{
		{"not started", Runtime{State: RuntimeStateNotStarted}, true},
		{"not started with id", Runtime{State: RuntimeStateNotStarted, RuntimeID: "runtime-1"}, false},
		{"running", validRunning, true},
		{"starting", Runtime{State: RuntimeStateStarting, RuntimeID: "runtime-1", RuntimeGeneration: 1, MaxConcurrentTasks: 1}, true},
		{"stopping", Runtime{State: RuntimeStateStopping, RuntimeID: "runtime-1", RuntimeGeneration: 1, MaxConcurrentTasks: 1}, true},
		{"stopped", Runtime{State: RuntimeStateStopped, RuntimeID: "runtime-1", RuntimeGeneration: 1, MaxConcurrentTasks: 1}, true},
		{"failure reason present", Runtime{State: RuntimeStateFailed, RuntimeID: "runtime-1", RuntimeGeneration: 1, MaxConcurrentTasks: 1, FailureReason: RuntimeFailureStartup}, true},
		{"failure reason missing", Runtime{State: RuntimeStateFailed, RuntimeID: "runtime-1", RuntimeGeneration: 1, MaxConcurrentTasks: 1}, false},
		{"failure reason on running", Runtime{State: RuntimeStateRunning, RuntimeID: "runtime-1", RuntimeGeneration: 1, MaxConcurrentTasks: 1, FailureReason: RuntimeFailureRuntime}, false},
		{"invalid state", Runtime{State: "unknown"}, false},
		{"negative active tasks", Runtime{State: RuntimeStateRunning, RuntimeID: "runtime-1", RuntimeGeneration: 1, MaxConcurrentTasks: 1, ActiveTaskCount: -1}, false},
		{"too many allowed tasks", Runtime{State: RuntimeStateRunning, RuntimeID: "runtime-1", RuntimeGeneration: 1, MaxConcurrentTasks: 17}, false},
		{"missing generation", Runtime{State: RuntimeStateRunning, RuntimeID: "runtime-1", MaxConcurrentTasks: 1}, false},
		{"missing runtime id", Runtime{State: RuntimeStateRunning, RuntimeGeneration: 1, MaxConcurrentTasks: 1}, false},
		{"missing concurrency", Runtime{State: RuntimeStateRunning, RuntimeID: "runtime-1", RuntimeGeneration: 1}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.value.Valid(); got != tc.want {
				t.Fatalf("valid = %v, want %v for %+v", got, tc.want, tc.value)
			}
		})
	}
	if !RuntimeFailureRuntime.Valid() || RuntimeFailureReason("other").Valid() {
		t.Fatal("runtime failure reason validation failed")
	}
}

func TestExecutionControlStates(t *testing.T) {
	for _, state := range []State{StateEnabled, StateStopping, StateDisabled} {
		if !state.Valid() {
			t.Errorf("valid control state %q rejected", state)
		}
	}
	if State("").Valid() || State("unknown").Valid() {
		t.Fatal("invalid execution control state accepted")
	}
}
