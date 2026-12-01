package runtimecore

import (
	"errors"
	"testing"

	"morde-runtime/contract"
)

func TestRegisterHandlersRejectsInvalidBatchWithoutPartialRegistration(t *testing.T) {
	for _, invalid := range []struct {
		name     string
		handlers []ActionHandler
	}{
		{name: "nil handler", handlers: []ActionHandler{capabilityHandler{capability: "custom.read", action: "read"}, nil}},
		{name: "empty action", handlers: []ActionHandler{capabilityHandler{capability: "custom.read", action: "read"}, capabilityHandler{capability: "invalid", action: " "}}},
		{name: "duplicate in batch", handlers: []ActionHandler{capabilityHandler{capability: "custom.read", action: "read"}, capabilityHandler{capability: "custom.read", action: "read"}}},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			manager, fence := openManager(t, 1)
			if err := manager.RegisterHandlers(invalid.handlers); !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("invalid batch returned %v", err)
			}
			capabilities, err := manager.Capabilities(capabilityRequest(fence))
			if err != nil || contains(capabilities.Capabilities, "custom.read") {
				t.Fatalf("rejected batch changed capabilities: %v, %v", capabilities.Capabilities, err)
			}
			if err := manager.RegisterHandlers([]ActionHandler{capabilityHandler{capability: "custom.read", action: "read"}}); err != nil {
				t.Fatalf("rejected batch left a registered handler: %v", err)
			}
		})
	}
}

func TestRunIfCurrentFenceValidatesBeforeRunningAction(t *testing.T) {
	manager, fence := openManager(t, 1)
	calls := 0
	action := func() error { calls++; return nil }
	stale := fence
	stale.ControlVersion++
	if _, err := manager.RunIfCurrentFence(contract.ProtocolVersion, stale, action); !errors.Is(err, ErrFenceRejected) {
		t.Fatalf("stale fence returned %v", err)
	}
	if _, err := manager.RunIfCurrentFence("invalid", fence, action); !errors.Is(err, ErrProtocolIncompatible) {
		t.Fatalf("invalid protocol returned %v", err)
	}
	if _, err := manager.RunIfCurrentFence(contract.ProtocolVersion, fence, nil); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("nil action returned %v", err)
	}
	if calls != 0 {
		t.Fatal("a rejected fence ran the action")
	}
	got, err := manager.RunIfCurrentFence(contract.ProtocolVersion, fence, action)
	if err != nil || got != fence || calls != 1 {
		t.Fatalf("current fence action: got=%+v calls=%d err=%v", got, calls, err)
	}
	callbackErr := errors.New("commit failed")
	if _, err := manager.RunIfCurrentFence(contract.ProtocolVersion, fence, func() error { return callbackErr }); !errors.Is(err, callbackErr) {
		t.Fatalf("action failure returned %v", err)
	}
}
