package model

import (
	"encoding/json"
	"testing"

	"morde/server/internal/app"
)

// TestEncodeRequestPreservesTwoRoundDSHFunctionCallHistory covers the exact
// Responses API serialization used when a DSH parent has completed two tool
// calls and their results. It exercises the production encoder only; it does
// not send an HTTP request or contact a provider.
func TestEncodeRequestPreservesTwoRoundDSHFunctionCallHistory(t *testing.T) {
	const (
		delegateCallID = "t14_live_delegate"
		jobGetCallID   = "f07_get_background_result"
		delegateArgs   = `{"title":"T14 persisted result","objective":"Return the bounded result required by the parent.","tool_names":[],"run_in_background":true}`
		delegateOutput = `{"status":"accepted","job_id":"child-session-01"}`
		jobGetArgs     = `{"job_id":"child-session-01"}`
		jobGetOutput   = `{"status":"succeeded","result_available":true,"conclusion":"The bounded result is persisted."}`
	)

	request := app.ModelRequest{
		Endpoint: app.ModelEndpoint{
			BaseURL:                 "https://api.deepseek.com/v1",
			ModelID:                 "deepseek-flash",
			VerifiedMaxOutputTokens: 8_192,
		},
		Instructions:    "Use the persisted child result to answer the parent task.",
		MaxOutputTokens: 8_192,
		Input: []app.ModelInput{
			{Type: "message", Role: "user", Text: "Start the child task and return its persisted result."},
			{Type: "message", Role: "assistant", Text: "The child task has been started."},
			{Type: "function_call", CallID: delegateCallID, Name: "dsh_delegate", Arguments: delegateArgs},
			{Type: "function_call_output", CallID: delegateCallID, Output: delegateOutput},
			{Type: "function_call", CallID: jobGetCallID, Name: "dsh_job_get", Arguments: jobGetArgs},
			{Type: "function_call_output", CallID: jobGetCallID, Output: jobGetOutput},
		},
		Tools: []app.ModelTool{
			{Name: "dsh_delegate", Parameters: json.RawMessage(`{"type":"object","properties":{"objective":{"type":"string"}},"required":["objective"],"additionalProperties":false}`)},
			{Name: "dsh_job_get", Parameters: json.RawMessage(`{"type":"object","properties":{"job_id":{"type":"string"}},"required":["job_id"],"additionalProperties":false}`)},
		},
	}

	encoded, err := encodeRequest(request, nil)
	if err != nil {
		t.Fatalf("encode two-round DSH call history: %v", err)
	}
	var body struct {
		Model string `json:"model"`
		Input []struct {
			Type      string `json:"type"`
			Role      string `json:"role"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Output    string `json:"output"`
			Content   []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"input"`
	}
	if err := json.Unmarshal(encoded, &body); err != nil {
		t.Fatalf("decode encoded Responses request: %v", err)
	}
	if body.Model != "deepseek-flash" {
		t.Fatalf("serialized model = %q, want deepseek-flash", body.Model)
	}
	if len(body.Input) != len(request.Input) {
		t.Fatalf("serialized input item count = %d, want %d", len(body.Input), len(request.Input))
	}
	if body.Input[0].Type != "message" || body.Input[0].Role != "user" || len(body.Input[0].Content) != 1 ||
		body.Input[0].Content[0].Type != "input_text" || body.Input[0].Content[0].Text != request.Input[0].Text {
		t.Fatalf("first DSH message was not preserved: %+v", body.Input[0])
	}
	if body.Input[1].Type != "message" || body.Input[1].Role != "assistant" || len(body.Input[1].Content) != 1 ||
		body.Input[1].Content[0].Type != "input_text" || body.Input[1].Content[0].Text != request.Input[1].Text {
		t.Fatalf("second DSH message was not preserved: %+v", body.Input[1])
	}

	type callRecord struct {
		name      string
		arguments string
		outputs   int
	}
	calls := make(map[string]*callRecord, 2)
	for index, item := range body.Input[2:] {
		position := index + 2
		switch item.Type {
		case "function_call":
			if item.CallID == "" {
				t.Fatalf("input[%d] has an empty call_id", position)
			}
			if _, exists := calls[item.CallID]; exists {
				t.Fatalf("input[%d] repeats call_id %q", position, item.CallID)
			}
			calls[item.CallID] = &callRecord{name: item.Name, arguments: item.Arguments}
		case "function_call_output":
			call, exists := calls[item.CallID]
			if !exists {
				t.Fatalf("input[%d] has an output without a preceding function_call: call_id=%q", position, item.CallID)
			}
			call.outputs++
			if call.outputs != 1 {
				t.Fatalf("input[%d] consumes call_id %q more than once", position, item.CallID)
			}
		default:
			t.Fatalf("input[%d] has unexpected item type %q after the DSH messages", position, item.Type)
		}
	}
	if len(calls) != 2 {
		t.Fatalf("serialized function call count = %d, want 2", len(calls))
	}
	for callID, call := range calls {
		if call.outputs != 1 {
			t.Fatalf("call_id %q has %d outputs, want exactly one", callID, call.outputs)
		}
	}

	want := map[string]struct {
		name      string
		arguments string
		output    string
	}{
		delegateCallID: {name: "dsh_delegate", arguments: delegateArgs, output: delegateOutput},
		jobGetCallID:   {name: "dsh_job_get", arguments: jobGetArgs, output: jobGetOutput},
	}
	for callID, expected := range want {
		call, exists := calls[callID]
		if !exists {
			t.Fatalf("serialized history is missing call_id %q", callID)
		}
		if call.name != expected.name || call.arguments != expected.arguments {
			t.Fatalf("call_id %q changed name or arguments: name=%q arguments=%q", callID, call.name, call.arguments)
		}
		var output string
		for _, item := range body.Input[2:] {
			if item.Type == "function_call_output" && item.CallID == callID {
				output = item.Output
			}
		}
		if output != expected.output {
			t.Fatalf("call_id %q output = %q, want original output %q", callID, output, expected.output)
		}
	}
	if len(calls) != len(want) {
		t.Fatalf("serialized call history contains unexpected IDs: got %d, want %d", len(calls), len(want))
	}
	if body.Input[2].CallID != delegateCallID || body.Input[3].CallID != delegateCallID ||
		body.Input[4].CallID != jobGetCallID || body.Input[5].CallID != jobGetCallID {
		t.Fatalf("serialized call/output order changed: got %q/%q/%q/%q",
			body.Input[2].CallID, body.Input[3].CallID, body.Input[4].CallID, body.Input[5].CallID)
	}
}
