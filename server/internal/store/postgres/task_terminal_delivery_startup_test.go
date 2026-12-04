package postgres

import "testing"

func TestStartupTerminalFailureCodeRequiresTheExactDiagnosticEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name, payload, want string
	}{
		{"startup", `{"detail":{"phase":"startup","recovery_stage":"cloud_dsh_startup","recovery_reason":"fresh_runtime_start_invalid"}}`, "fresh_runtime_start_invalid"},
		{"recovery", `{"detail":{"phase":"recovery","recovery_stage":"cloud_dsh_startup","recovery_reason":"fresh_runtime_start_invalid"}}`, "unknown"},
		{"stage", `{"detail":{"phase":"startup","recovery_stage":"cloud_dsh_run","recovery_reason":"fresh_runtime_start_invalid"}}`, "unknown"},
		{"unknown", `{"detail":{"phase":"startup","recovery_stage":"cloud_dsh_startup","recovery_reason":"private secret"}}`, "unknown"},
		{"existing failure", `{"error_code":"provider_unavailable"}`, "provider_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := safeTaskTerminalFailureCode([]byte(tc.payload)); got != tc.want {
				t.Fatalf("safe failure code = %q, want %q", got, tc.want)
			}
		})
	}
}
