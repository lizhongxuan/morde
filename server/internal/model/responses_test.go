package model

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"morde/server/internal/app"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func newTestClient(t *testing.T, transport http.RoundTripper) *ResponsesClient {
	t.Helper()
	client, err := newResponsesClient([]string{"api.example.test"}, transport)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func newTestClientWithTimeouts(t *testing.T, transport http.RoundTripper, total, idle time.Duration) *ResponsesClient {
	t.Helper()
	client, err := newResponsesClientWithTimeouts([]string{"api.example.test"}, transport, total, idle)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func modelErrorKind(t *testing.T, err error) app.ModelClientErrorKind {
	t.Helper()
	var clientErr *app.ModelClientError
	if !errors.As(err, &clientErr) {
		t.Fatalf("error = %v, want *app.ModelClientError", err)
	}
	return clientErr.Kind
}

func testEndpoint() app.ModelEndpoint {
	return app.ModelEndpoint{BaseURL: "https://api.example.test/v1", APIKey: "test-secret-key", ModelID: "model-test"}
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    &http.Request{},
	}
}

func TestCompleteEncodesMessagesToolsAndImagesAndParsesCallsAndUsage(t *testing.T) {
	imageBytes := []byte{0x89, 'P', 'N', 'G', 1, 2, 3}
	var requestBody map[string]json.RawMessage
	client := newTestClient(t, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() != "https://api.example.test/v1/responses" {
			t.Fatalf("URL = %q", request.URL)
		}
		if got := request.Header.Get("Authorization"); got != "Bearer test-secret-key" {
			t.Fatalf("Authorization = %q", got)
		}
		if got := request.Header.Get("Content-Type"); got != "application/json" {
			t.Fatalf("Content-Type = %q", got)
		}
		if err := json.NewDecoder(request.Body).Decode(&requestBody); err != nil {
			t.Fatal(err)
		}
		if _, leaked := requestBody["api_key"]; leaked {
			t.Fatal("API key was included in the request body")
		}
		return jsonResponse(http.StatusOK, `{"status":"completed","model":"provider-model-v2","output":[{"type":"message","content":[{"type":"output_text","text":"Done"}]},{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{\"query\":\"weather\"}"}],"usage":{"input_tokens":21,"output_tokens":7}}`), nil
	}))
	request := app.ModelRequest{
		Endpoint:     testEndpoint(),
		Instructions: "be useful",
		Input: []app.ModelInput{
			{Type: "message", Role: "user", Text: "inspect", Images: []app.ModelImage{{MediaType: "image/png", Data: imageBytes}}},
			{Type: "function_call", CallID: "call_prior", Name: "lookup", Arguments: `{"query":"weather"}`},
			{Type: "function_call_output", CallID: "call_prior", Output: "sunny"},
		},
		Tools:           []app.ModelTool{{Name: "lookup", Description: "Find data", Parameters: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`), Strict: true}},
		MaxOutputTokens: 128,
	}
	got, err := client.Complete(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != "Done" || got.StopReason != "tool_calls" || !got.Usage.Known || got.Usage.InputTokens != 21 || got.Usage.OutputTokens != 7 ||
		got.ProviderReportedModel != "provider-model-v2" {
		t.Fatalf("response = %#v", got)
	}
	if len(got.ToolCalls) != 1 || got.ToolCalls[0] != (app.ModelToolCall{CallID: "call_1", Name: "lookup", Arguments: `{"query":"weather"}`}) {
		t.Fatalf("tool calls = %#v", got.ToolCalls)
	}
	var input []map[string]json.RawMessage
	if err := json.Unmarshal(requestBody["input"], &input); err != nil {
		t.Fatal(err)
	}
	if len(input) != 3 {
		t.Fatalf("input item count = %d", len(input))
	}
	var content []map[string]string
	if err := json.Unmarshal(input[0]["content"], &content); err != nil {
		t.Fatal(err)
	}
	if len(content) != 2 || content[0]["type"] != "input_text" || content[1]["type"] != "input_image" {
		t.Fatalf("first input content = %#v", content)
	}
	const prefix = "data:image/png;base64,"
	if !strings.HasPrefix(content[1]["image_url"], prefix) {
		t.Fatalf("image URL prefix = %q", content[1]["image_url"])
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(content[1]["image_url"], prefix))
	if err != nil || string(decoded) != string(imageBytes) {
		t.Fatalf("image bytes round trip = %v, %v", decoded, err)
	}
	if string(input[1]["type"]) != `"function_call"` || string(input[2]["type"]) != `"function_call_output"` {
		t.Fatalf("function history types = %s, %s", input[1]["type"], input[2]["type"])
	}
	var tools []map[string]json.RawMessage
	if err := json.Unmarshal(requestBody["tools"], &tools); err != nil {
		t.Fatal(err)
	}
	var strict bool
	if err := json.Unmarshal(tools[0]["strict"], &strict); err != nil || !strict {
		t.Fatalf("strict tool option = %v, err = %v", strict, err)
	}
}

func TestEncodeRequestDisablesReasoningOnlyForVerifiedGPT6Luna(t *testing.T) {
	input := []app.ModelInput{{Type: "message", Role: "user", Text: "probe"}}
	tests := []struct {
		name            string
		endpoint        app.ModelEndpoint
		disableThinking bool
		wantEffort      string
		wantSummary     string
	}{
		{
			name:            "GPT-6 Luna capability probe",
			endpoint:        app.ModelEndpoint{BaseURL: "https://api.openai.com/v1", ModelID: "gpt-6-luna"},
			disableThinking: true,
			wantEffort:      "none",
		},
		{
			name:        "ordinary GPT-6 Luna request",
			endpoint:    app.ModelEndpoint{BaseURL: "https://api.openai.com/v1", ModelID: "gpt-6-luna"},
			wantSummary: "auto",
		},
		{
			name:            "compatible endpoint",
			endpoint:        app.ModelEndpoint{BaseURL: "https://api.example.test/v1", ModelID: "gpt-6-luna"},
			disableThinking: true,
		},
		{
			name:     "compatible endpoint default",
			endpoint: app.ModelEndpoint{BaseURL: "https://api.example.test/v1", ModelID: "gpt-6-luna"},
		},
		{
			name:            "older OpenAI model",
			endpoint:        app.ModelEndpoint{BaseURL: "https://api.openai.com/v1", ModelID: "gpt-4o"},
			disableThinking: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			payload, err := encodeRequest(app.ModelRequest{
				Endpoint: test.endpoint, Input: input, MaxOutputTokens: 64,
				DisableThinking: test.disableThinking,
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]json.RawMessage
			if err := json.Unmarshal(payload, &got); err != nil {
				t.Fatal(err)
			}
			var reasoning struct {
				Effort  string `json:"effort"`
				Summary string `json:"summary"`
			}
			raw, present := got["reasoning"]
			if test.wantEffort == "" && test.wantSummary == "" {
				if present {
					t.Fatalf("unexpected reasoning field: %s", raw)
				}
				return
			}
			if !present || json.Unmarshal(raw, &reasoning) != nil || reasoning.Effort != test.wantEffort || reasoning.Summary != test.wantSummary {
				t.Fatalf("reasoning = %s, want effort %q and summary %q", raw, test.wantEffort, test.wantSummary)
			}
		})
	}
}

func TestEncodeRequestDisablesDeepSeekThinkingForNamedToolProbe(t *testing.T) {
	payload, err := encodeRequest(app.ModelRequest{
		Endpoint:        app.ModelEndpoint{BaseURL: "https://api.deepseek.com/v1", ModelID: "deepseek-flash"},
		Input:           []app.ModelInput{{Type: "message", Role: "user", Text: "probe"}},
		Tools:           []app.ModelTool{{Name: "probe", Parameters: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`)}},
		RequiredTool:    "probe",
		MaxOutputTokens: 64,
		DisableThinking: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Reasoning  responseReasoning `json:"reasoning"`
		ToolChoice toolChoice        `json:"tool_choice"`
	}
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatal(err)
	}
	if got.Reasoning.Effort != "none" || got.Reasoning.Summary != "" || got.ToolChoice.Type != "function" || got.ToolChoice.Name != "probe" {
		t.Fatalf("probe request = %s", payload)
	}
}

func TestEncodeRequestEnablesJSONModeOnlyForDeepSeek(t *testing.T) {
	for _, test := range []struct {
		name     string
		endpoint app.ModelEndpoint
		want     bool
	}{
		{"DeepSeek", app.ModelEndpoint{BaseURL: "https://api.deepseek.com/v1", ModelID: "deepseek-flash"}, true},
		{"other provider", testEndpoint(), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			payload, err := encodeRequest(app.ModelRequest{
				Endpoint: test.endpoint, Input: []app.ModelInput{{Type: "message", Role: "user", Text: "return json"}},
				MaxOutputTokens: 64, JSONMode: true,
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Text *struct {
					Format struct {
						Type string `json:"type"`
					} `json:"format"`
				} `json:"text"`
			}
			if err := json.Unmarshal(payload, &got); err != nil {
				t.Fatal(err)
			}
			if (got.Text != nil) != test.want || test.want && got.Text.Format.Type != "json_object" {
				t.Fatalf("text format = %+v; want JSON mode %t", got.Text, test.want)
			}
		})
	}
}

func TestEncodeRequestUsesMaxReasoningOnlyForFirstPartyGPT6Luna(t *testing.T) {
	payload, err := encodeRequest(app.ModelRequest{
		Endpoint: app.ModelEndpoint{BaseURL: "https://api.openai.com/v1", ModelID: "gpt-6-luna"},
		Input:    []app.ModelInput{{Type: "message", Role: "user", Text: "probe"}}, MaxOutputTokens: 25_000,
		ReasoningEffort: "max",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Reasoning responseReasoning `json:"reasoning"`
	}
	if err := json.Unmarshal(payload, &got); err != nil || got.Reasoning.Effort != "max" {
		t.Fatalf("reasoning payload = %s, error = %v", payload, err)
	}
	if got.Reasoning.Summary != "auto" {
		t.Fatalf("reasoning summary = %q, want auto", got.Reasoning.Summary)
	}
	if _, err := encodeRequest(app.ModelRequest{
		Endpoint: app.ModelEndpoint{BaseURL: "https://api.example.test/v1", ModelID: "gpt-6-luna"},
		Input:    []app.ModelInput{{Type: "message", Role: "user", Text: "probe"}}, MaxOutputTokens: 25_000,
		ReasoningEffort: "max",
	}, nil); err == nil {
		t.Fatal("max reasoning was accepted for an OpenAI-compatible endpoint")
	}
}

func TestCompleteHandlesUnknownUsageAndIncompleteStopReason(t *testing.T) {
	client := newTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"message","content":[{"type":"output_text","text":"partial"}]}]}`), nil
	}))
	got, err := client.Complete(context.Background(), app.ModelRequest{
		Endpoint: testEndpoint(), Input: []app.ModelInput{{Type: "message", Role: "user", Text: "hello"}}, MaxOutputTokens: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != "partial" || got.StopReason != "length" || got.Usage.Known {
		t.Fatalf("response = %#v", got)
	}
}

func TestCompleteStreamsOnlyUserVisibleTextDeltasAndReturnsFinalResponse(t *testing.T) {
	body := strings.Join([]string{
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"Hello "}`,
		"",
		"event: response.reasoning_summary_text.delta",
		`data: {"type":"response.reasoning_summary_text.delta","delta":"private reasoning"}`,
		"",
		"event: response.function_call_arguments.delta",
		`data: {"type":"response.function_call_arguments.delta","delta":"private tool args"}`,
		"",
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"world."}`,
		"",
		"event: response.completed",
		`data: {"type":"response.completed","response":{"status":"completed","model":"provider-stream-v3","output":[{"type":"message","content":[{"type":"output_text","text":"Hello world."}]},{"type":"function_call","call_id":"call_stream","name":"lookup","arguments":"{\"query\":\"provider-only\"}"}],"usage":{"input_tokens":3,"output_tokens":4}}}`,
		"",
	}, "\n")
	var requestPayload struct {
		Stream bool `json:"stream"`
	}
	var deltas []string
	client := newTestClient(t, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.Header.Get("Accept") != "text/event-stream" {
			t.Fatalf("Accept = %q, want text/event-stream", request.Header.Get("Accept"))
		}
		if err := json.NewDecoder(request.Body).Decode(&requestPayload); err != nil {
			t.Fatal(err)
		}
		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: &http.Request{},
		}, nil
	}))
	response, err := client.Complete(context.Background(), app.ModelRequest{
		Endpoint: testEndpoint(), Input: []app.ModelInput{{Type: "message", Role: "user", Text: "hello"}}, MaxOutputTokens: 10,
		OnTextDelta: func(delta string) error { deltas = append(deltas, delta); return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !requestPayload.Stream || response.Text != "Hello world." || response.StopReason != "tool_calls" || !response.Usage.Known || response.Usage.InputTokens != 3 ||
		response.ProviderReportedModel != "provider-stream-v3" {
		t.Fatalf("request stream=%t response=%#v", requestPayload.Stream, response)
	}
	if strings.Join(deltas, "") != response.Text || len(deltas) != 2 || deltas[0] != "Hello " || deltas[1] != "world." {
		t.Fatalf("user-visible deltas = %#v", deltas)
	}
	if len(response.ToolCalls) != 1 || response.ToolCalls[0].Arguments != `{"query":"provider-only"}` {
		t.Fatalf("full completed response tool call = %#v", response.ToolCalls)
	}
}

func TestCompleteStreamsLargeResponseAboveLegacyLimitWithoutLoss(t *testing.T) {
	const (
		largeTextBytes = 512 << 10
		maxDeltaBytes  = 64 << 10
	)
	fullText := strings.Repeat("x", largeTextBytes)
	var body strings.Builder
	for offset := 0; offset < len(fullText); offset += maxDeltaBytes {
		end := min(offset+maxDeltaBytes, len(fullText))
		event, err := json.Marshal(responseStreamEvent{Type: "response.output_text.delta", Delta: fullText[offset:end]})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&body, "event: response.output_text.delta\ndata: %s\n\n", event)
	}
	inputTokens, outputTokens := int64(8), int64(100_000)
	terminalResponse, err := json.Marshal(responseBodyJSON{
		Status: "completed",
		Model:  "provider-large-stream-v1",
		Output: []responseOutputItem{{Type: "message", Content: []responseContent{{Type: "output_text", Text: fullText}}}},
		Usage:  &responseUsage{InputTokens: &inputTokens, OutputTokens: &outputTokens},
	})
	if err != nil {
		t.Fatal(err)
	}
	terminalEvent, err := json.Marshal(responseStreamEvent{Type: "response.completed", Response: terminalResponse})
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(&body, "event: response.completed\ndata: %s\n\n", terminalEvent)

	client := newTestClient(t, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.Header.Get("Accept") != "text/event-stream" {
			t.Fatalf("Accept = %q, want text/event-stream", request.Header.Get("Accept"))
		}
		return &http.Response{StatusCode: http.StatusOK,
			Header: http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:   io.NopCloser(strings.NewReader(body.String())), Request: request}, nil
	}))
	var deltas []string
	response, err := client.Complete(context.Background(), app.ModelRequest{
		Endpoint: app.ModelEndpoint{
			BaseURL: "https://api.example.test/v1", APIKey: "test-secret-key", ModelID: "model-test", VerifiedMaxOutputTokens: 100_000,
		},
		Input: []app.ModelInput{{Type: "message", Role: "user", Text: "write a long answer"}}, MaxOutputTokens: 100_000,
		OnTextDelta: func(delta string) error {
			if len(delta) > maxDeltaBytes {
				t.Errorf("stream delta size = %d bytes, limit %d", len(delta), maxDeltaBytes)
			}
			deltas = append(deltas, delta)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(deltas) != largeTextBytes/maxDeltaBytes || strings.Join(deltas, "") != fullText || response.Text != fullText {
		t.Fatalf("large response was not delivered exactly: delta_count=%d streamed_bytes=%d response_bytes=%d want_bytes=%d",
			len(deltas), len(strings.Join(deltas, "")), len(response.Text), len(fullText))
	}
}

func TestCompleteReturnsIncompleteStreamAndRejectsMissingTerminalResponse(t *testing.T) {
	incomplete := strings.Join([]string{
		"event: response.output_text.delta", `data: {"type":"response.output_text.delta","delta":"Partial"}`, "",
		"event: response.incomplete", `data: {"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"message","content":[{"type":"output_text","text":"Partial"}]}]}}`, "",
	}, "\n")
	client := newTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader(incomplete)), Request: &http.Request{}}, nil
	}))
	response, err := client.Complete(context.Background(), app.ModelRequest{
		Endpoint: testEndpoint(), Input: []app.ModelInput{{Type: "message", Role: "user", Text: "hello"}}, MaxOutputTokens: 10,
		OnTextDelta: func(string) error { return nil },
	})
	if err != nil || response.StopReason != "length" || response.Text != "Partial" || response.ProviderReportedModel != "" {
		t.Fatalf("incomplete response = %#v, %v", response, err)
	}

	client = newTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Partial\"}\n\n")), Request: &http.Request{}}, nil
	}))
	_, err = client.Complete(context.Background(), app.ModelRequest{
		Endpoint: testEndpoint(), Input: []app.ModelInput{{Type: "message", Role: "user", Text: "hello"}}, MaxOutputTokens: 10,
		OnTextDelta: func(string) error { return nil },
	})
	if modelErrorKind(t, err) != app.ModelErrorInvalidResponse {
		t.Fatalf("unterminated stream error = %v, want invalid response", err)
	}
}

func TestCompleteAbortsStreamingWhenDeltaPersistenceCallbackFails(t *testing.T) {
	body := strings.Join([]string{
		"event: response.output_text.delta", `data: {"type":"response.output_text.delta","delta":"first"}`, "",
		"event: response.output_text.delta", `data: {"type":"response.output_text.delta","delta":"second"}`, "",
		"event: response.completed", `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"firstsecond"}]}]}}`, "",
	}, "\n")
	client := newTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: &http.Request{}}, nil
	}))
	failure := errors.New("synthetic persisted event failure")
	callbackCount := 0
	_, err := client.Complete(context.Background(), app.ModelRequest{
		Endpoint: testEndpoint(), Input: []app.ModelInput{{Type: "message", Role: "user", Text: "hello"}}, MaxOutputTokens: 10,
		OnTextDelta: func(string) error { callbackCount++; return failure },
	})
	if !errors.Is(err, failure) || callbackCount != 1 {
		t.Fatalf("Complete() error=%v callback_count=%d; want immediate callback failure", err, callbackCount)
	}
}

func TestParseResponseMapsRefusalAndRejectsInvalidProviderResults(t *testing.T) {
	for _, result := range []responseBodyJSON{
		{Status: "failed"},
		{Output: []responseOutputItem{{Type: "function_call", CallID: "c1", Name: "lookup", Arguments: "not-json"}}},
		{Status: "completed", Model: strings.Repeat("m", app.MaxProviderReportedModelBytes+1)},
		{Status: "completed", Model: "model\nname"},
	} {
		if _, err := parseResponse(result); err == nil {
			t.Fatalf("parseResponse(%#v) unexpectedly succeeded", result)
		}
	}
	refused, err := parseResponse(responseBodyJSON{Status: "completed", Output: []responseOutputItem{{Type: "message", Content: []responseContent{{Type: "refusal", Refusal: "cannot help"}}}}})
	if err != nil || refused.Text != "cannot help" || refused.StopReason != "refusal" {
		t.Fatalf("refusal response = %#v, %v", refused, err)
	}
	filtered, err := parseResponse(responseBodyJSON{Status: "incomplete", IncompleteDetails: &incompleteDetails{Reason: "content_filter"}})
	if err != nil || filtered.StopReason != "content_filter" {
		t.Fatalf("filtered response = %#v, %v", filtered, err)
	}
	unknown, err := parseResponse(responseBodyJSON{Status: "incomplete", IncompleteDetails: &incompleteDetails{Reason: "provider-secret"}, Usage: &responseUsage{InputTokens: int64Pointer(-1), OutputTokens: int64Pointer(0)}})
	if err != nil || unknown.StopReason != "incomplete" || unknown.Usage.Known || unknown.ProviderReportedModel != "" {
		t.Fatalf("unknown incomplete response = %#v, %v", unknown, err)
	}
}

func TestParseResponseKeepsSupportedReasoningSummaryDistinct(t *testing.T) {
	var result responseBodyJSON
	if err := json.Unmarshal([]byte(`{"status":"completed","model":"gpt-6-luna","output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"First summary."},{"type":"unsupported","text":"ignored"},{"type":"summary_text","text":"Second summary."}]},{"type":"message","content":[{"type":"output_text","text":"Visible answer."}]}]}`), &result); err != nil {
		t.Fatal(err)
	}

	got, err := parseResponseWithReasoningSummary(result, true)
	if err != nil {
		t.Fatal(err)
	}
	if got.ReasoningSummary != "First summary.\nSecond summary." || got.Reasoning != "" || got.Text != "Visible answer." {
		t.Fatalf("parsed response = %#v", got)
	}

	unchanged, err := parseResponseWithReasoningSummary(result, false)
	if err != nil || unchanged.ReasoningSummary != "" || unchanged.Reasoning != "" || unchanged.Text != "Visible answer." {
		t.Fatalf("non-enabled response = %#v, %v", unchanged, err)
	}
}

func TestStreamingResponsePreservesSupportedReasoningSummary(t *testing.T) {
	body := strings.Join([]string{
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"Answer."}`,
		"",
		"event: response.completed",
		`data: {"type":"response.completed","response":{"status":"completed","model":"gpt-6-luna","output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"Synthetic summary."}]},{"type":"message","content":[{"type":"output_text","text":"Answer."}]}]}}`,
		"",
	}, "\n")
	var deltas []string
	got, err := readStreamingResponse(strings.NewReader(body), func(delta string) error {
		deltas = append(deltas, delta)
		return nil
	}, true)
	if err != nil || got.ReasoningSummary != "Synthetic summary." || got.Reasoning != "" || got.Text != "Answer." {
		t.Fatalf("stream response = %#v, %v", got, err)
	}
	if strings.Join(deltas, "") != "Answer." {
		t.Fatalf("visible deltas = %#v", deltas)
	}
}

func TestStreamingResponseKeepsProviderSummaryOnIncompleteTerminal(t *testing.T) {
	body := strings.Join([]string{
		"event: response.incomplete",
		`data: {"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"model":"gpt-6-luna","output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"Saved partial summary."}]},{"type":"message","content":[{"type":"output_text","text":"Saved visible prefix."}]}],"usage":{"input_tokens":3,"output_tokens":4}}}`,
		"",
	}, "\n")
	got, err := readStreamingResponse(strings.NewReader(body), func(string) error { return nil }, true)
	if err != nil || got.StopReason != "length" || got.Text != "Saved visible prefix." ||
		got.ReasoningSummary != "Saved partial summary." || got.Reasoning != "" || !got.Usage.Known {
		t.Fatalf("incomplete stream response = %#v, %v", got, err)
	}
}

func TestCompleteLeavesReportedModelEmptyWhenProviderOmitsIt(t *testing.T) {
	client := newTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"Done"}]}]}`), nil
	}))
	response, err := client.Complete(context.Background(), app.ModelRequest{Endpoint: testEndpoint(), MaxOutputTokens: 32,
		Input: []app.ModelInput{{Type: "message", Role: "user", Text: "hello"}}})
	if err != nil || response.ProviderReportedModel != "" {
		t.Fatalf("reported model = %q, err = %v; want empty when provider omits it", response.ProviderReportedModel, err)
	}
}

func int64Pointer(value int64) *int64 { return &value }

func TestCheckProbesToolAndImageCapabilities(t *testing.T) {
	client := newTestClient(t, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		var payload struct {
			Input      []json.RawMessage `json:"input"`
			Tools      []json.RawMessage `json:"tools"`
			ToolChoice toolChoice        `json:"tool_choice"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Input) != 1 || len(payload.Tools) != 1 || payload.ToolChoice.Name != "morde_capability_probe" {
			t.Fatalf("probe payload = %#v", payload)
		}
		return jsonResponse(http.StatusOK, `{"status":"completed","output":[{"type":"function_call","call_id":"probe_1","name":"morde_capability_probe","arguments":"{\"color\":\"red\"}"}],"usage":{"input_tokens":4,"output_tokens":2}}`), nil
	}))
	got, err := client.Check(context.Background(), testEndpoint())
	if err != nil {
		t.Fatal(err)
	}
	if !got.Text || !got.Tools || !got.Vision || got.ModelID != "model-test" {
		t.Fatalf("capabilities = %#v", got)
	}
}

func TestCheckRejectsIncorrectImageProbeResult(t *testing.T) {
	client := newTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{"status":"completed","output":[{"type":"function_call","call_id":"probe_1","name":"morde_capability_probe","arguments":"{\"color\":\"blue\"}"}]}`), nil
	}))
	if _, err := client.Check(context.Background(), testEndpoint()); modelErrorKind(t, err) != app.ModelErrorInvalidResponse {
		t.Fatalf("Check error = %v", err)
	}
}

func TestCheckPreservesProviderErrorKindWithoutLeakingInput(t *testing.T) {
	client := newTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusUnauthorized, `{"error":{"message":"test-secret-key private request body"}}`), nil
	}))
	_, err := client.Check(context.Background(), testEndpoint())
	if got := modelErrorKind(t, err); got != app.ModelErrorAuthentication {
		t.Fatalf("Check error kind = %q", got)
	}
	if strings.Contains(err.Error(), "test-secret-key") || strings.Contains(err.Error(), "private request body") {
		t.Fatalf("Check error leaked provider details: %v", err)
	}
}

func TestEndpointValidationBlocksUnsafeURLsAndAllowlistMisses(t *testing.T) {
	client := newTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unsafe endpoint reached the transport")
		return nil, nil
	}))
	for _, baseURL := range []string{
		"http://api.example.test/v1",
		"https://user:pass@api.example.test/v1",
		"https://api.example.test/v1?query=1",
		"https://api.example.test/v1#fragment",
		"https://api.example.test/v1#",
		"https://other.example.test/v1",
		"https://api.example.test:8443/v1",
		"https://api.example.test:/v1",
		"https://127.0.0.1/v1",
		"https://api.example.test/a/../v1",
	} {
		t.Run(baseURL, func(t *testing.T) {
			endpoint := testEndpoint()
			endpoint.BaseURL = baseURL
			_, err := client.Complete(context.Background(), app.ModelRequest{Endpoint: endpoint, Input: []app.ModelInput{{Type: "message", Role: "user", Text: "hello"}}, MaxOutputTokens: 10})
			if modelErrorKind(t, err) != app.ModelErrorInvalidRequest {
				t.Fatalf("Complete(%q) unexpectedly succeeded", baseURL)
			}
		})
	}
	if _, err := newResponsesClient([]string{"api.example.test:443"}, roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, nil })); err == nil {
		t.Fatal("allowlist entry with a port was accepted")
	}
	if _, err := newResponsesClient(nil, roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, nil })); err == nil {
		t.Fatal("empty allowlist was accepted")
	}
	if _, err := newResponsesClient([]string{"api.example.test"}, nil); err == nil {
		t.Fatal("nil transport was accepted")
	}
	if _, err := newResponsesClient([]string{"api.example.test/evil"}, roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, nil })); err == nil {
		t.Fatal("invalid allowlist host was accepted")
	}
}

func TestProductionClientUsesTLSAndGuardedDialer(t *testing.T) {
	client, err := NewResponsesClient([]string{"api.example.test"}, "")
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := client.httpClient.Transport.(*http.Transport)
	if !ok || transport.Proxy != nil || transport.TLSClientConfig == nil || transport.TLSClientConfig.InsecureSkipVerify || transport.DialContext == nil {
		t.Fatalf("production transport is not guarded: %#v", client.httpClient.Transport)
	}
	if client.httpClient.Timeout != 10*time.Minute || client.totalTimeout != 10*time.Minute || client.bodyIdleTimeout != 60*time.Second ||
		transport.ResponseHeaderTimeout != 20*time.Second || transport.TLSHandshakeTimeout != 10*time.Second || providerDialTimeout != 10*time.Second {
		t.Fatalf("provider timeout policy is not bounded as intended: client=%s total=%s body_idle=%s headers=%s tls=%s dial=%s",
			client.httpClient.Timeout, client.totalTimeout, client.bodyIdleTimeout, transport.ResponseHeaderTimeout,
			transport.TLSHandshakeTimeout, providerDialTimeout)
	}
	if _, err := transport.DialContext(context.Background(), "tcp", "other.example.test:443"); err == nil || !strings.Contains(err.Error(), "allowlisted") {
		t.Fatalf("unlisted host dial error = %v", err)
	}
	if _, err := transport.DialContext(context.Background(), "tcp", "api.example.test:8443"); err == nil || !strings.Contains(err.Error(), "address is invalid") {
		t.Fatalf("non-HTTPS port dial error = %v", err)
	}
	if _, err := transport.DialContext(context.Background(), "tcp", "api.example.test:"); err == nil || !strings.Contains(err.Error(), "address is invalid") {
		t.Fatalf("empty port dial error = %v", err)
	}
}

type idleTestBody struct {
	ctx          context.Context
	data         []byte
	interval     time.Duration
	progress     bool
	eofAfterData bool
	started      chan struct{}
	startOnce    atomic.Bool
	closeCount   atomic.Int32
}

func (b *idleTestBody) Read(dst []byte) (int, error) {
	if b.startOnce.CompareAndSwap(false, true) && b.started != nil {
		close(b.started)
	}
	if len(b.data) > 0 {
		n := copy(dst, b.data)
		b.data = b.data[n:]
		return n, nil
	}
	if b.eofAfterData {
		return 0, io.EOF
	}
	if b.progress {
		timer := time.NewTimer(b.interval)
		defer timer.Stop()
		select {
		case <-b.ctx.Done():
			return 0, b.ctx.Err()
		case <-timer.C:
			return copy(dst, ":\n"), nil
		}
	}
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (b *idleTestBody) Close() error {
	b.closeCount.Add(1)
	return nil
}

func TestCompleteAppliesBodyIdleAndTotalTimeoutsAndClosesResponses(t *testing.T) {
	request := app.ModelRequest{Endpoint: testEndpoint(), Input: []app.ModelInput{{Type: "message", Role: "user", Text: "hello"}},
		MaxOutputTokens: 10, OnTextDelta: func(string) error { return nil }}
	newStreamResponse := func(request *http.Request, body *idleTestBody) *http.Response {
		body.ctx = request.Context()
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: body, Request: request}
	}

	t.Run("slow first body byte", func(t *testing.T) {
		body := &idleTestBody{started: make(chan struct{})}
		client := newTestClientWithTimeouts(t, roundTripFunc(func(request *http.Request) (*http.Response, error) {
			return newStreamResponse(request, body), nil
		}), time.Second, 20*time.Millisecond)
		_, err := client.Complete(context.Background(), request)
		if modelErrorKind(t, err) != app.ModelErrorTimeout || !body.startOnce.Load() || body.closeCount.Load() != 1 {
			t.Fatalf("slow initial body read: error=%v read_started=%t close_count=%d", err, body.startOnce.Load(), body.closeCount.Load())
		}
	})

	t.Run("long interval after visible chunk", func(t *testing.T) {
		prefix := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n"
		body := &idleTestBody{data: []byte(prefix), started: make(chan struct{})}
		client := newTestClientWithTimeouts(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return newStreamResponse(req, body), nil
		}), time.Second, 30*time.Millisecond)
		var visible strings.Builder
		request.OnTextDelta = func(delta string) error { _, _ = visible.WriteString(delta); return nil }
		_, err := client.Complete(context.Background(), request)
		if modelErrorKind(t, err) != app.ModelErrorTimeout || visible.String() != "partial" || body.closeCount.Load() != 1 {
			t.Fatalf("idle gap: visible=%q error=%v close_count=%d", visible.String(), err, body.closeCount.Load())
		}
	})

	t.Run("slow consumer does not trigger provider idle timeout", func(t *testing.T) {
		bodyText := strings.Join([]string{
			"event: response.output_text.delta", `data: {"type":"response.output_text.delta","delta":"done"}`, "",
			"event: response.completed", `data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"done"}]}]}}`, "",
		}, "\n")
		body := &idleTestBody{data: []byte(bodyText), eofAfterData: true}
		client := newTestClientWithTimeouts(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return newStreamResponse(req, body), nil
		}), time.Second, 20*time.Millisecond)
		streamRequest := request
		streamRequest.OnTextDelta = func(string) error {
			time.Sleep(50 * time.Millisecond)
			return nil
		}
		response, err := client.Complete(context.Background(), streamRequest)
		if err != nil || response.Text != "done" || body.closeCount.Load() != 1 {
			t.Fatalf("slow consumer: response=%#v error=%v close_count=%d", response, err, body.closeCount.Load())
		}
	})

	t.Run("non-stream body idle timeout", func(t *testing.T) {
		body := &idleTestBody{started: make(chan struct{})}
		client := newTestClientWithTimeouts(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body.ctx = req.Context()
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: body, Request: req}, nil
		}), time.Second, 20*time.Millisecond)
		nonStreamRequest := request
		nonStreamRequest.OnTextDelta = nil
		_, err := client.Complete(context.Background(), nonStreamRequest)
		if modelErrorKind(t, err) != app.ModelErrorTimeout || !body.startOnce.Load() || body.closeCount.Load() != 1 {
			t.Fatalf("non-stream idle: error=%v read_started=%t close_count=%d", err, body.startOnce.Load(), body.closeCount.Load())
		}
	})

	t.Run("total timeout despite periodic progress", func(t *testing.T) {
		body := &idleTestBody{progress: true, interval: 10 * time.Millisecond, started: make(chan struct{})}
		client := newTestClientWithTimeouts(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return newStreamResponse(req, body), nil
		}), 160*time.Millisecond, 80*time.Millisecond)
		_, err := client.Complete(context.Background(), request)
		if modelErrorKind(t, err) != app.ModelErrorTimeout || body.closeCount.Load() != 1 {
			t.Fatalf("total timeout: error=%v close_count=%d", err, body.closeCount.Load())
		}
	})
}

func TestModelProxyConnectsToValidatedIPWithoutForwardingCredentials(t *testing.T) {
	requests := make(chan *http.Request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests <- request
		conn, _, err := writer.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = fmt.Fprint(conn, "HTTP/1.1 200 Connection Established\r\n\r\nhello")
	}))
	defer server.Close()
	address, err := modelProxyAddress(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := dialModelProxy(context.Background(), &net.Dialer{Timeout: time.Second}, address, "1.1.1.1:443")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	buffer := make([]byte, 5)
	if _, err := io.ReadFull(conn, buffer); err != nil || string(buffer) != "hello" {
		t.Fatalf("proxy tunnel buffered data = %q, %v", buffer, err)
	}
	request := <-requests
	if request.Method != http.MethodConnect || request.Host != "1.1.1.1:443" || request.Header.Get("Authorization") != "" {
		t.Fatalf("unexpected proxy CONNECT: method=%s host=%s authorization-present=%t", request.Method, request.Host, request.Header.Get("Authorization") != "")
	}
	client, err := NewResponsesClient([]string{"api.example.test"}, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := client.httpClient.Transport.(*http.Transport)
	if _, err := transport.DialContext(context.Background(), "tcp", "unlisted.example.test:443"); err == nil {
		t.Fatal("proxy allowed an unlisted model host")
	}
	openAIClient, err := NewResponsesClient([]string{"api.openai.com"}, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	openAITransport := openAIClient.httpClient.Transport.(*http.Transport)
	conn, err = openAITransport.DialContext(context.Background(), "tcp", "api.openai.com:443")
	if err != nil {
		t.Fatalf("allowlisted OpenAI host could not use the configured proxy: %v", err)
	}
	_ = conn.Close()
	openAIRequest := <-requests
	if openAIRequest.Method != http.MethodConnect || openAIRequest.Host != "api.openai.com:443" {
		t.Fatalf("proxy did not receive the exact OpenAI host: method=%s host=%s", openAIRequest.Method, openAIRequest.Host)
	}
	deepSeekClient, err := NewResponsesClient([]string{"api.deepseek.com"}, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	deepSeekTransport := deepSeekClient.httpClient.Transport.(*http.Transport)
	conn, err = deepSeekTransport.DialContext(context.Background(), "tcp", "api.deepseek.com:443")
	if err != nil {
		t.Fatalf("allowlisted DeepSeek host could not use the configured proxy: %v", err)
	}
	_ = conn.Close()
	deepSeekRequest := <-requests
	if deepSeekRequest.Method != http.MethodConnect || deepSeekRequest.Host != "api.deepseek.com:443" {
		t.Fatalf("proxy did not receive the exact DeepSeek host: method=%s host=%s", deepSeekRequest.Method, deepSeekRequest.Host)
	}
	privateClient, err := NewResponsesClient([]string{"localhost"}, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	privateTransport := privateClient.httpClient.Transport.(*http.Transport)
	if _, err := privateTransport.DialContext(context.Background(), "tcp", "localhost:443"); err == nil {
		t.Fatal("proxy allowed a model host resolved to a private address")
	}
	select {
	case <-requests:
		t.Fatal("proxy received a request for a forbidden address")
	default:
	}
}

func TestModelProxyRejectsUnsafeURLs(t *testing.T) {
	for _, value := range []string{"https://proxy.example:443", "http://user:pass@proxy.example:8080", "http://proxy.example:8080/path", "http://proxy.example:0", "http://proxy.example:8080?token=secret"} {
		if _, err := NewResponsesClient([]string{"api.example.test"}, value); err == nil {
			t.Fatalf("unsafe proxy URL accepted: %s", value)
		}
	}
}

type staticResolver struct {
	addresses []net.IPAddr
	err       error
}

func (resolver staticResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return resolver.addresses, resolver.err
}

func TestResolvePublicAddressesRejectsPrivateOrMixedAnswers(t *testing.T) {
	for _, resolver := range []staticResolver{
		{},
		{err: errors.New("dns failed")},
		{addresses: []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}},
		{addresses: []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}, {IP: net.ParseIP("169.254.169.254")}}},
	} {
		if _, err := resolvePublicAddresses(context.Background(), resolver, "api.example.test"); err == nil {
			t.Errorf("resolvePublicAddresses(%#v) unexpectedly succeeded", resolver)
		}
	}
	addresses, err := resolvePublicAddresses(context.Background(), staticResolver{addresses: []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}, {IP: net.ParseIP("2001:4860:4860::8888")}}}, "api.example.test")
	if err != nil || len(addresses) != 2 {
		t.Fatalf("public DNS answers = %#v, %v", addresses, err)
	}
}

func TestIsPublicIPRejectsPrivateAndSpecialAddresses(t *testing.T) {
	for _, address := range []string{
		"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "168.63.129.16", "192.0.2.4", "198.18.0.1", "::1", "fd00::1", "fe80::1", "2001:db8::1", "2002::1",
	} {
		if isPublicIP(net.ParseIP(address)) {
			t.Errorf("isPublicIP(%s) = true, want false", address)
		}
	}
	for _, address := range []string{"8.8.8.8", "1.1.1.1", "2001:4860:4860::8888"} {
		if !isPublicIP(net.ParseIP(address)) {
			t.Errorf("isPublicIP(%s) = false, want true", address)
		}
	}
}

func TestProviderErrorsAreClassifiedAndDoNotExposeCredentialsOrBody(t *testing.T) {
	for _, test := range []struct {
		name             string
		status           int
		body             string
		want             app.ModelClientErrorKind
		wantStage        string
		wantProviderCode string
		wantParameter    string
		wantNoUsage      bool
	}{
		{name: "unauthorized", status: 401, body: `{"error":{"message":"test-secret-key user prompt"}}`, want: app.ModelErrorAuthentication},
		{name: "forbidden", status: 403, body: `{}`, want: app.ModelErrorAccess},
		{name: "rate limited", status: 429, body: `{"error":{"type":"rate_limit_exceeded"}}`, want: app.ModelErrorRateLimited, wantNoUsage: true},
		{name: "quota", status: 400, body: `{"error":{"code":"insufficient_quota","message":"test-secret-key"}}`, want: app.ModelErrorQuota},
		{name: "other client error", status: 400, body: `{"error":{"code":"invalid_request_error","param":"input[3].type","message":"test-secret-key user prompt"}}`, want: app.ModelErrorInvalidRequest, wantStage: "provider_status", wantProviderCode: "invalid_request_error", wantParameter: "input[3].type"},
		{name: "untrusted error parameter is discarded", status: 400, body: `{"error":{"code":"invalid_request_error","param":"test-secret-key user prompt"}}`, want: app.ModelErrorInvalidRequest, wantStage: "provider_status", wantProviderCode: "invalid_request_error"},
		{name: "server", status: 503, body: `{"error":{"message":"test-secret-key"}}`, want: app.ModelErrorUnavailable, wantNoUsage: true},
		{name: "untrusted response header", status: 401, body: `{}`, want: app.ModelErrorAuthentication},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := newTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
				response := jsonResponse(test.status, test.body)
				response.Header.Set("x-request-id", "private prompt test-secret-key")
				return response, nil
			}))
			_, err := client.Complete(context.Background(), app.ModelRequest{
				Endpoint: testEndpoint(), Input: []app.ModelInput{{Type: "message", Role: "user", Text: "private prompt"}}, MaxOutputTokens: 10,
			})
			if got := modelErrorKind(t, err); got != test.want {
				t.Fatalf("error kind = %q, want %q", got, test.want)
			}
			var classified *app.ModelClientError
			if !errors.As(err, &classified) || classified.ConfirmedNoUsage != test.wantNoUsage {
				t.Fatalf("confirmed no-usage evidence = %+v, want %t", classified, test.wantNoUsage)
			}
			if test.wantStage != "" {
				var clientErr *app.ModelClientError
				if !errors.As(err, &clientErr) || clientErr.Stage != test.wantStage || clientErr.ProviderCode != test.wantProviderCode ||
					clientErr.ProviderParameter != test.wantParameter {
					t.Fatalf("safe provider diagnostics = %#v, want stage=%q provider_code=%q parameter=%q",
						clientErr, test.wantStage, test.wantProviderCode, test.wantParameter)
				}
			}
			if strings.Contains(err.Error(), "test-secret-key") || strings.Contains(err.Error(), "private prompt") || strings.Contains(err.Error(), "user prompt") {
				t.Fatalf("error leaked sensitive data: %v", err)
			}
		})
	}
}

func TestProviderRateLimitCarriesBoundedRetryAfter(t *testing.T) {
	client := newTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		response := jsonResponse(http.StatusTooManyRequests, `{"error":{"type":"rate_limit_exceeded"}}`)
		response.Header.Set("Retry-After", "3")
		return response, nil
	}))
	_, err := client.Complete(context.Background(), app.ModelRequest{
		Endpoint: testEndpoint(), Input: []app.ModelInput{{Type: "message", Role: "user", Text: "hello"}}, MaxOutputTokens: 10,
	})
	var providerErr *app.ModelClientError
	if !errors.As(err, &providerErr) || providerErr.Kind != app.ModelErrorRateLimited || providerErr.RetryAfter != 3*time.Second {
		t.Fatalf("provider rate-limit retry hint = %#v, err=%v", providerErr, err)
	}
}

func TestProviderRateLimitCarriesRetryAfterMilliseconds(t *testing.T) {
	client := newTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		response := jsonResponse(http.StatusTooManyRequests, `{"error":{"type":"rate_limit_exceeded"}}`)
		response.Header.Set("Retry-After-Ms", "2500.1")
		return response, nil
	}))
	_, err := client.Complete(context.Background(), app.ModelRequest{
		Endpoint: testEndpoint(), Input: []app.ModelInput{{Type: "message", Role: "user", Text: "hello"}}, MaxOutputTokens: 10,
	})
	var providerErr *app.ModelClientError
	if !errors.As(err, &providerErr) || providerErr.Kind != app.ModelErrorRateLimited || providerErr.RetryAfter != 2501*time.Millisecond {
		t.Fatalf("provider rate-limit millisecond hint = %#v, err=%v", providerErr, err)
	}
}

func TestProviderRateLimitUsesExhaustedQuotaResetWhenNoExplicitHint(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name       string
		status     int
		headers    http.Header
		want       time.Duration
		wantOK     bool
		wantBeyond bool
	}{
		{
			name:   "OpenAI exhausted token bucket",
			status: http.StatusTooManyRequests,
			headers: http.Header{
				"x-ratelimit-remaining-tokens": {"0"},
				"x-ratelimit-reset-tokens":     {"1m2.5s"},
			},
			want:   62500 * time.Millisecond,
			wantOK: true,
		},
		{
			name:   "Anthropic exhausted input bucket",
			status: http.StatusTooManyRequests,
			headers: http.Header{
				"anthropic-ratelimit-input-tokens-remaining": {"0"},
				"anthropic-ratelimit-input-tokens-reset":     {now.Add(1500 * time.Millisecond).Format(time.RFC3339Nano)},
			},
			want:   1500 * time.Millisecond,
			wantOK: true,
		},
		{
			name:   "explicit hint takes precedence over reset",
			status: http.StatusTooManyRequests,
			headers: http.Header{
				"Retry-After":                  {"7"},
				"x-ratelimit-remaining-tokens": {"0"},
				"x-ratelimit-reset-tokens":     {"25h"},
			},
			want:   7 * time.Second,
			wantOK: true,
		},
		{
			name:   "millisecond header beyond horizon fails closed",
			status: http.StatusTooManyRequests,
			headers: http.Header{
				"Retry-After-Ms": {"86400001"},
			},
			wantBeyond: true,
			wantOK:     true,
		},
		{
			name:   "remaining quota ignores reset",
			status: http.StatusTooManyRequests,
			headers: http.Header{
				"x-ratelimit-remaining-tokens": {"1"},
				"x-ratelimit-reset-tokens":     {"9s"},
			},
		},
		{
			name:   "non-rate-limit status ignores reset",
			status: http.StatusServiceUnavailable,
			headers: http.Header{
				"x-ratelimit-remaining-tokens": {"0"},
				"x-ratelimit-reset-tokens":     {"9s"},
			},
		},
		{
			name:   "over-horizon reset fails closed",
			status: http.StatusTooManyRequests,
			headers: http.Header{
				"x-ratelimit-remaining-tokens": {"0"},
				"x-ratelimit-reset-tokens":     {"25h"},
			},
			wantBeyond: true,
			wantOK:     true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, gotOK, gotBeyond := parseProviderRetryAfterHeaders(test.status, test.headers, now)
			if got != test.want || gotOK != test.wantOK || gotBeyond != test.wantBeyond {
				t.Fatalf("parseProviderRetryAfterHeaders() = %s, %t, %t; want %s, %t, %t",
					got, gotOK, gotBeyond, test.want, test.wantOK, test.wantBeyond)
			}
		})
	}
}

func TestProviderRateLimitMarksRetryAfterBeyondDurableHorizon(t *testing.T) {
	client := newTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		response := jsonResponse(http.StatusTooManyRequests, `{"error":{"type":"rate_limit_exceeded"}}`)
		response.Header.Set("Retry-After", "172800")
		return response, nil
	}))
	_, err := client.Complete(context.Background(), app.ModelRequest{
		Endpoint: testEndpoint(), Input: []app.ModelInput{{Type: "message", Role: "user", Text: "hello"}}, MaxOutputTokens: 10,
	})
	var providerErr *app.ModelClientError
	if !errors.As(err, &providerErr) || providerErr.Kind != app.ModelErrorRateLimited ||
		providerErr.RetryAfter != 0 || !providerErr.RetryAfterExceedsDurableHorizon {
		t.Fatalf("over-horizon provider retry hint = %#v, err=%v", providerErr, err)
	}
}

func TestParseProviderRetryAfter(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		value         string
		want          time.Duration
		ok            bool
		beyondHorizon bool
	}{
		{value: "2", want: 2 * time.Second, ok: true},
		{value: "0", want: 0, ok: true},
		{value: "86400", want: 24 * time.Hour, ok: true},
		{value: "172800", ok: true, beyondHorizon: true},
		{value: now.Add(4 * time.Second).Format(http.TimeFormat), want: 4 * time.Second, ok: true},
		{value: now.Add(48 * time.Hour).Format(http.TimeFormat), ok: true, beyondHorizon: true},
		{value: now.Add(-time.Second).Format(http.TimeFormat), want: 0, ok: true},
		{value: "99999999", ok: true, beyondHorizon: true},
		{value: "18446744073709551616", ok: true, beyondHorizon: true},
		{value: "invalid", want: 0, ok: false},
		{value: "-2", want: 0, ok: false},
	} {
		got, ok, beyondHorizon := parseProviderRetryAfter(test.value, now)
		if got != test.want || ok != test.ok || beyondHorizon != test.beyondHorizon {
			t.Errorf("parseProviderRetryAfter(%q) = %s, %t, %t; want %s, %t, %t",
				test.value, got, ok, beyondHorizon, test.want, test.ok, test.beyondHorizon)
		}
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	calls := 0
	client := newTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		response := jsonResponse(http.StatusFound, `{}`)
		response.Header.Set("Location", "https://169.254.169.254/latest/meta-data/")
		return response, nil
	}))
	_, err := client.Complete(context.Background(), app.ModelRequest{
		Endpoint: testEndpoint(), Input: []app.ModelInput{{Type: "message", Role: "user", Text: "hello"}}, MaxOutputTokens: 10,
	})
	if got := modelErrorKind(t, err); got != app.ModelErrorInvalidResponse || calls != 1 {
		t.Fatalf("redirect result = %v, calls = %d", err, calls)
	}
}

func TestCompleteTimeoutAndResponseBounds(t *testing.T) {
	t.Run("context deadline", func(t *testing.T) {
		client := newTestClient(t, roundTripFunc(func(request *http.Request) (*http.Response, error) {
			<-request.Context().Done()
			return nil, request.Context().Err()
		}))
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		_, err := client.Complete(ctx, app.ModelRequest{
			Endpoint: testEndpoint(), Input: []app.ModelInput{{Type: "message", Role: "user", Text: "hello"}}, MaxOutputTokens: 10,
		})
		if got := modelErrorKind(t, err); got != app.ModelErrorTimeout || strings.Contains(err.Error(), "test-secret-key") {
			t.Fatalf("timeout error = %v", err)
		}
	})
	t.Run("transport error redaction", func(t *testing.T) {
		client := newTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("test-secret-key private request body")
		}))
		_, err := client.Complete(context.Background(), app.ModelRequest{
			Endpoint: testEndpoint(), Input: []app.ModelInput{{Type: "message", Role: "user", Text: "hello"}}, MaxOutputTokens: 10,
		})
		if got := modelErrorKind(t, err); got != app.ModelErrorTransport || strings.Contains(err.Error(), "test-secret-key") || strings.Contains(err.Error(), "private request body") {
			t.Fatalf("transport error = %v", err)
		}
	})
	t.Run("response too large", func(t *testing.T) {
		client := newTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(strings.Repeat("x", maxResponseBytes+1)))}, nil
		}))
		_, err := client.Complete(context.Background(), app.ModelRequest{
			Endpoint: testEndpoint(), Input: []app.ModelInput{{Type: "message", Role: "user", Text: "hello"}}, MaxOutputTokens: 10,
		})
		if got := modelErrorKind(t, err); got != app.ModelErrorInvalidResponse {
			t.Fatalf("oversize response error = %v", err)
		}
	})
}

func TestRequestInputAndOutputAreBoundedAndValidated(t *testing.T) {
	client := newTestClient(t, roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid request reached the transport")
		return nil, nil
	}))
	for _, test := range []struct {
		name string
		edit func(*app.ModelRequest)
	}{
		{name: "invalid role", edit: func(r *app.ModelRequest) { r.Input[0].Role = "tool" }},
		{name: "invalid function json", edit: func(r *app.ModelRequest) {
			r.Input[0] = app.ModelInput{Type: "function_call", CallID: "x", Name: "lookup", Arguments: "not-json"}
		}},
		{name: "invalid image media type", edit: func(r *app.ModelRequest) {
			r.Input[0].Images = []app.ModelImage{{MediaType: "text/html", Data: []byte("x")}}
		}},
		{name: "oversize request text", edit: func(r *app.ModelRequest) { r.Input[0].Text = strings.Repeat("x", maxRequestBytes) }},
		{name: "invalid tool schema", edit: func(r *app.ModelRequest) {
			r.Tools = []app.ModelTool{{Name: "lookup", Parameters: json.RawMessage(`[]`)}}
		}},
		{name: "invalid function output", edit: func(r *app.ModelRequest) {
			r.Input[0] = app.ModelInput{Type: "function_call_output", Output: "orphan"}
		}},
		{name: "invalid output token cap", edit: func(r *app.ModelRequest) { r.MaxOutputTokens = 0 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := app.ModelRequest{Endpoint: testEndpoint(), Input: []app.ModelInput{{Type: "message", Role: "user", Text: "hello"}}, MaxOutputTokens: 10}
			test.edit(&request)
			_, err := client.Complete(context.Background(), request)
			if got := modelErrorKind(t, err); got != app.ModelErrorInvalidRequest {
				t.Fatalf("Complete error kind = %q", got)
			}
		})
	}
	request := app.ModelRequest{Endpoint: testEndpoint(), Input: []app.ModelInput{{Type: "message", Role: "user", Text: "hello"}}, MaxOutputTokens: 10}
	request.Endpoint.APIKey = "bad\nsecret"
	_, err := client.Complete(context.Background(), request)
	if got := modelErrorKind(t, err); got != app.ModelErrorInvalidRequest {
		t.Fatalf("invalid API key error = %v", err)
	}
}

func TestEncodeRequestAllowsOnlyVerifiedModelOutputLimit(t *testing.T) {
	base := app.ModelRequest{
		Endpoint: testEndpoint(),
		Input:    []app.ModelInput{{Type: "message", Role: "user", Text: "write a detailed answer"}},
	}

	request := base
	request.Endpoint.VerifiedMaxOutputTokens = 64_000
	request.MaxOutputTokens = 40_000
	payload, err := encodeRequest(request, nil)
	if err != nil {
		t.Fatalf("encode verified high output cap: %v", err)
	}
	var encoded struct {
		MaxOutputTokens int `json:"max_output_tokens"`
	}
	if err := json.Unmarshal(payload, &encoded); err != nil {
		t.Fatal(err)
	}
	if encoded.MaxOutputTokens != request.MaxOutputTokens {
		t.Fatalf("encoded max_output_tokens = %d, want %d", encoded.MaxOutputTokens, request.MaxOutputTokens)
	}

	for _, test := range []struct {
		name                   string
		verifiedMax, requested int
	}{
		{name: "requested cap exceeds verified model limit", verifiedMax: 64_000, requested: 64_001},
		{name: "high cap has no verified model limit", requested: 40_000},
		{name: "verified limit exceeds supported capability range", verifiedMax: app.MaxModelOutputTokens + 1, requested: 40_000},
	} {
		t.Run(test.name, func(t *testing.T) {
			invalid := base
			invalid.Endpoint.VerifiedMaxOutputTokens = test.verifiedMax
			invalid.MaxOutputTokens = test.requested
			if _, err := encodeRequest(invalid, nil); err == nil {
				t.Fatalf("encodeRequest(%+v) succeeded, want rejection", test)
			}
		})
	}

	for _, test := range []struct {
		name      string
		requested int
	}{
		{name: "legacy limit", requested: 32_768},
		{name: "legacy request above limit", requested: 32_769},
	} {
		t.Run(test.name, func(t *testing.T) {
			legacy := base
			legacy.MaxOutputTokens = test.requested
			_, err := encodeRequest(legacy, nil)
			if (test.requested <= 32_768) != (err == nil) {
				t.Fatalf("encodeRequest legacy cap %d error = %v", test.requested, err)
			}
		})
	}
}

func TestEndpointHostMatchingIsCaseInsensitiveButExact(t *testing.T) {
	client := newTestClient(t, roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if got := request.URL.Hostname(); got != "api.example.test" && got != "API.EXAMPLE.TEST" {
			t.Fatalf("host = %q", got)
		}
		return jsonResponse(http.StatusOK, `{"status":"completed","output":[]}`), nil
	}))
	endpoint := testEndpoint()
	endpoint.BaseURL = "https://API.EXAMPLE.TEST/v1"
	if _, err := client.Complete(context.Background(), app.ModelRequest{Endpoint: endpoint, Input: []app.ModelInput{{Type: "message", Role: "user", Text: "hello"}}, MaxOutputTokens: 10}); err != nil {
		t.Fatal(err)
	}
	if isPublicIP(net.ParseIP("169.254.169.254")) {
		t.Fatal("link-local metadata IP unexpectedly passed public address check")
	}
}

func TestCompleteNeverReturnsToolsFromTokenTruncatedResponse(t *testing.T) {
	const body = `{"status":"incomplete","model":"deepseek-flash","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":127,"output_tokens":2048},"output":[{"type":"message","content":[{"type":"output_text","text":"Not a final answer"}]},{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{\"query\":\"complete\"}"},{"type":"function_call","call_id":"c2","name":"write","arguments":"{\"content\":\"unterminated"}]}`
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint("stream=", stream), func(t *testing.T) {
			client := newTestClient(t, roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				if !stream {
					return jsonResponse(http.StatusOK, body), nil
				}
				response := jsonResponse(http.StatusOK, "event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":"+body+"}\n\n")
				response.Header.Set("Content-Type", "text/event-stream")
				return response, nil
			}))
			request := app.ModelRequest{Endpoint: testEndpoint(), MaxOutputTokens: 2048,
				Input: []app.ModelInput{{Type: "message", Role: "user", Text: "Read the fixture"}}}
			if stream {
				request.OnTextDelta = func(string) error { return nil }
			}
			r, err := client.Complete(context.Background(), request)
			if err != nil || r.StopReason != "length" || !r.TruncatedToolCall || !r.Usage.Known ||
				r.Usage.InputTokens != 127 || r.Usage.OutputTokens != 2048 || r.ProviderReportedModel != "deepseek-flash" ||
				len(r.ToolCalls) != 0 || r.Text != "" || r.Reasoning != "" || r.ReasoningSummary != "" {
				t.Fatalf("truncated tool turn should preserve usage but no executable calls or result: got %#v err=%v", r, err)
			}
		})
	}
}

func TestResponsesOutputLimitDoesNotHideRefusalMarker(t *testing.T) {
	var raw responseBodyJSON
	if err := json.Unmarshal([]byte(`{"status":"incomplete","model":"deepseek-flash","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":17,"output_tokens":2048},"output":[{"type":"message","content":[{"type":"refusal","refusal":""}]}]}`), &raw); err != nil {
		t.Fatal(err)
	}
	response, err := parseResponse(raw)
	if err != nil || response.StopReason != "refusal" || !response.Usage.Known || response.Usage.OutputTokens != 2048 {
		t.Fatalf("lost safety or billing evidence: %#v, %v", response, err)
	}
}

func TestResponsesLengthContinuationRequiresProvenEmptyOrLocalTools(t *testing.T) {
	for _, tc := range []struct {
		name, output, details string
		clipped, allowed      bool
	}{
		{"known empty without reasoning", `[]`, `,"output_tokens_details":{"reasoning_tokens":0}`, false, true},
		{"all budget spent in reasoning", `[]`, `,"output_tokens_details":{"reasoning_tokens":8192}`, false, false},
		{"unknown reasoning", `[]`, "", false, false},
		{"reported reasoning item", `[{"type":"reasoning"}]`, `,"output_tokens_details":{"reasoning_tokens":0}`, false, false},
		{"local cutoff arguments are never decoded", `[{"type":"function_call","name":"read","arguments":"{\"path\""}]`, "", true, true},
		{"provider tool present", `[{"type":"web_search_call"},{"type":"function_call","name":"read","arguments":"{\"path\""}]`, "", true, false},
		{"visible text present", `[{"type":"message","content":[{"type":"output_text","text":"visible"}]},{"type":"function_call","name":"read","arguments":"{\"path\""}]`, "", true, false},
		{"refusal present", `[{"type":"message","content":[{"type":"refusal"}]},{"type":"function_call","name":"read","arguments":"{\"path\""}]`, "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r responseBodyJSON
			if err := json.Unmarshal([]byte(`{"status":"incomplete","model":"fixture","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":30,"output_tokens":8192`+tc.details+`},"output":`+tc.output+`}`), &r); err != nil {
				t.Fatal(err)
			}
			got, err := parseResponse(r)
			if err != nil || got.StopReason != "length" || got.TruncatedToolCall != tc.clipped ||
				got.OutputLimitWithoutSideEffects != tc.allowed || len(got.ToolCalls) != 0 {
				t.Fatalf("unexpected continuation evidence: %+v %v", got, err)
			}
		})
	}
}
