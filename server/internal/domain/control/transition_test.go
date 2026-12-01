package control

import (
	"math"
	"strings"
	"testing"

	"morde/server/internal/domain"
)

func TestBeginRequestRequiresValidHandoffIdentityAndVersion(t *testing.T) {
	valid := BeginRequest{HostID: "h1234567", OwnerID: "u1234567", ActorUserID: "u7654321", RequestID: "request-1", Action: ActionTakeOver, ExpectedControlVersion: 1}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid request rejected: %v", err)
	}
	valid.Action = ActionRelease
	valid.ExpectedControlVersion = math.MaxInt64 - 2
	if err := valid.Validate(); err != nil {
		t.Fatalf("release at the highest safe version rejected: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*BeginRequest)
	}{
		{"invalid host", func(r *BeginRequest) { r.HostID = "hbad" }},
		{"invalid owner", func(r *BeginRequest) { r.OwnerID = "uBAD" }},
		{"invalid actor", func(r *BeginRequest) { r.ActorUserID = "u123456/" }},
		{"invalid idempotency key", func(r *BeginRequest) { r.RequestID = "../unsafe" }},
		{"unknown action", func(r *BeginRequest) { r.Action = "unknown" }},
		{"negative version", func(r *BeginRequest) { r.ExpectedControlVersion = -1 }},
		{"version would overflow", func(r *BeginRequest) { r.ExpectedControlVersion = math.MaxInt64 - 1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			candidate := valid
			tc.mutate(&candidate)
			if err := candidate.Validate(); err == nil || domain.CodeOf(err) != domain.CodeInvalidArgument {
				t.Fatalf("validation error = %v, want invalid argument", err)
			}
		})
	}
	if !ValidRequestID(strings.Repeat("a", 128)) || ValidRequestID(strings.Repeat("a", 129)) || ValidRequestID("has space") {
		t.Fatal("request ID boundary was not enforced")
	}
}

func TestValidHandoffPhase(t *testing.T) {
	for _, phase := range []Phase{PhaseBlocking, PhaseDraining, PhaseDrained, PhaseCompleted} {
		if !ValidPhase(phase) {
			t.Errorf("valid phase %q rejected", phase)
		}
	}
	for _, phase := range []Phase{"", "failed", "completed "} {
		if ValidPhase(phase) {
			t.Errorf("invalid phase %q accepted", phase)
		}
	}
}
