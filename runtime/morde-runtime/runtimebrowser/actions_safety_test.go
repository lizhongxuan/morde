package runtimebrowser

import (
	"context"
	"errors"
	"testing"

	"morde-runtime/runtimecore"
)

type actionProbe struct {
	matchCount int
	box        []float64
	events     []map[string]any
	failEvent  string
}

func (p *actionProbe) Call(_ context.Context, method string, params any, result any) error {
	args := params.(map[string]any)
	switch method {
	case "Runtime.evaluate":
		return assignFakeResult(result, map[string]any{"result": map[string]any{"objectId": "query"}})
	case "Runtime.getProperties":
		return assignFakeResult(result, map[string]any{"result": []any{
			map[string]any{"name": "count", "value": map[string]any{"value": p.matchCount}},
			map[string]any{"name": "element", "value": map[string]any{"objectId": "element"}},
		}})
	case "Runtime.releaseObject", "Runtime.callFunctionOn":
		return nil
	case "DOM.requestNode":
		return assignFakeResult(result, map[string]any{"nodeId": 1})
	case "DOM.getBoxModel":
		return assignFakeResult(result, map[string]any{"model": map[string]any{"content": p.box}})
	case "Input.dispatchMouseEvent", "Input.dispatchKeyEvent":
		p.events = append(p.events, args)
		if args["type"] == p.failEvent {
			return errors.New("synthetic dispatch failure")
		}
		return nil
	default:
		return errors.New("unexpected probe request")
	}
}

func (*actionProbe) Close() error { return nil }

func TestClickDispatchRequiresOneVisibleElementAndFence(t *testing.T) {
	box := []float64{10, 20, 30, 20, 30, 40, 10, 40}
	probe := &actionProbe{matchCount: 1, box: box}
	fenced := false
	if err := clickElement(context.Background(), probe, "button", "Save", func() error {
		fenced = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !fenced || len(probe.events) != 3 {
		t.Fatalf("fence=%v events=%v", fenced, probe.events)
	}
	for i, expected := range []string{"mouseMoved", "mousePressed", "mouseReleased"} {
		if probe.events[i]["type"] != expected || probe.events[i]["x"] != float64(20) || probe.events[i]["y"] != float64(30) {
			t.Errorf("event %d = %v", i, probe.events[i])
		}
	}

	for _, tc := range []struct {
		name   string
		count  int
		box    []float64
		fence  error
		called bool
	}{
		{"ambiguous element", 2, box, nil, false},
		{"missing box", 1, []float64{1, 2}, nil, false},
		{"negative coordinates", 1, []float64{-10, 20, -30, 20, -30, 40, -10, 40}, nil, false},
		{"rejected fence", 1, box, errors.New("stale operation"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := &actionProbe{matchCount: tc.count, box: tc.box}
			called := false
			err := clickElement(context.Background(), candidate, "button", "Save", func() error {
				called = true
				return tc.fence
			})
			if err == nil || called != tc.called || len(candidate.events) != 0 {
				t.Fatalf("error=%v fence called=%v events=%v", err, called, candidate.events)
			}
		})
	}
	probe = &actionProbe{matchCount: 1, box: box, failEvent: "mouseReleased"}
	if err := clickElement(context.Background(), probe, "button", "Save", func() error { return nil }); !errors.Is(err, runtimecore.ErrOperationUncertain) {
		t.Fatalf("failure after click press must be uncertain, got %v", err)
	}
}

func TestKeyDispatchRejectsUnknownKeysAndReportsUncertainRelease(t *testing.T) {
	probe := &actionProbe{}
	if err := pressKey(context.Background(), probe, "Enter", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(probe.events) != 2 || probe.events[0]["type"] != "keyDown" || probe.events[1]["type"] != "keyUp" ||
		probe.events[0]["key"] != "Enter" || probe.events[0]["text"] != "\r" {
		t.Fatalf("key events = %v", probe.events)
	}
	probe.events = nil
	if err := pressKey(context.Background(), probe, "Ctrl+Alt+Delete", func() error { return nil }); !errors.Is(err, runtimecore.ErrInvalidRequest) || len(probe.events) != 0 {
		t.Fatalf("unknown key error=%v events=%v", err, probe.events)
	}
	probe.failEvent = "keyUp"
	if err := pressKey(context.Background(), probe, "Tab", func() error { return nil }); !errors.Is(err, runtimecore.ErrOperationUncertain) {
		t.Fatalf("failed release should be uncertain, got %v", err)
	}
}

func TestBrowserArgumentsRejectUnsafeOrAmbiguousInputs(t *testing.T) {
	cases := []struct {
		name, action, body string
		valid              bool
	}{
		{"click accessible button", "click", `{"target_id":"tab-1","role":"button","name":"Save"}`, true},
		{"unknown role", "click", `{"target_id":"tab-1","role":"script","name":"Save"}`, false},
		{"extra field", "click", `{"target_id":"tab-1","role":"button","name":"Save","extra":true}`, false},
		{"type editable field", "type", `{"target_id":"tab-1","role":"textbox","name":"Name","text":"hello"}`, true},
		{"type into button", "type", `{"target_id":"tab-1","role":"button","name":"Save","text":"hello"}`, false},
		{"allowed key", "press_key", `{"target_id":"tab-1","key":"Enter"}`, true},
		{"unsupported key", "press_key", `{"target_id":"tab-1","key":"Ctrl+Alt+Delete"}`, false},
		{"navigate to http", "navigate", `{"target_id":"tab-1","url":"https://example.test/"}`, true},
		{"navigate to script", "navigate", `{"target_id":"tab-1","url":"javascript:alert(1)"}`, false},
		{"multiple json values", "snapshot", `{"target_id":"tab-1"} {}`, false},
		{"invalid target", "screenshot", `{"target_id":"../tab"}`, false},
		{"unknown action", "execute_arbitrary_js", `{}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := decodeArguments([]byte(tc.body), tc.action)
			if (err == nil) != tc.valid {
				t.Fatalf("result=%v error=%v want valid=%v", result, err, tc.valid)
			}
		})
	}
	if got := boundedString("hello世界", 7); got != "hello" {
		t.Fatalf("bounded UTF-8 string = %q", got)
	}
}
