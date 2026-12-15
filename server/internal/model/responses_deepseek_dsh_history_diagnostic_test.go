package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"morde/server/internal/app"
)

// TestDeepSeekResponsesDSHHistoryDiagnostic compares bounded synthetic request
// shapes only. It is opt-in because it calls the real DeepSeek provider. It
// never logs request content, credentials, or raw provider error bodies.
func TestDeepSeekResponsesDSHHistoryDiagnostic(t *testing.T) {
	apiKey := strings.TrimSpace(os.Getenv("MORDE_TEST_DEEPSEEK_KEY"))
	if apiKey == "" {
		t.Skip("MORDE_TEST_DEEPSEEK_KEY is unset; provider diagnostic was not run")
	}
	client, err := NewResponsesClient([]string{"api.deepseek.com"}, os.Getenv("MORDE_TEST_MODEL_PROXY"))
	if err != nil {
		t.Fatal("could not initialize the isolated DeepSeek Responses client")
	}
	observer := &deepSeekSafeResponseObserver{base: client.httpClient.Transport}
	client.httpClient.Transport = observer

	endpoint := app.ModelEndpoint{BaseURL: "https://api.deepseek.com/v1", APIKey: apiKey, ModelID: "deepseek-flash"}
	tools := deepSeekDiagnosticTools()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	call := func(label string, request app.ModelRequest) (app.ModelResponse, bool) {
		before := observer.count()
		response, callErr := client.Complete(ctx, request)
		observations := observer.since(before)
		observation := deepSeekSafeResponseObservation{}
		if len(observations) == 1 {
			observation = observations[0]
		}
		if callErr != nil {
			var modelErr *app.ModelClientError
			if !errors.As(callErr, &modelErr) {
				t.Fatalf("provider call returned an unexpected local error category: %T", callErr)
			}
			t.Logf("provider diagnostic: case=%s disable_thinking=%t observed_requests=%d status=%d transport_error=%t transport_category=%s category=%s stage=%s code=%s param=%s message_present=%t message_categories=%s request_bytes=%d input_items=%d tool_count=%d output_cap=%d",
				label, request.DisableThinking, len(observations), observation.status, observation.transportError, observation.transportCategory,
				modelErr.Kind, modelErr.Stage, modelErr.ProviderCode, modelErr.ProviderParameter,
				observation.messagePresent, strings.Join(observation.messageCategories, ","), observation.requestBytes,
				len(request.Input), len(request.Tools), request.MaxOutputTokens)
			if len(observations) != 1 {
				t.Fatalf("diagnostic request failed before observer: category=%s stage=%s", modelErr.Kind, safeDeepSeekLocalErrorStage(callErr))
			}
			if observation.transportError || observation.status == 0 {
				t.Fatalf("diagnostic transport failed before an HTTP response; provider result unavailable")
			}
			return app.ModelResponse{}, false
		}
		if len(observations) != 1 {
			t.Fatalf("successful request observation count = %d, want 1", len(observations))
		}
		if response.Usage.Known {
			t.Logf("provider accepted request: case=%s disable_thinking=%t status=%d model=%s input_tokens=%d output_tokens=%d input_items=%d tool_count=%d output_cap=%d",
				label, request.DisableThinking, observation.status, response.ProviderReportedModel,
				response.Usage.InputTokens, response.Usage.OutputTokens, len(request.Input), len(request.Tools), request.MaxOutputTokens)
		} else {
			t.Logf("provider accepted request without usage: case=%s disable_thinking=%t status=%d model=%s usage_known=false input_items=%d tool_count=%d output_cap=%d",
				label, request.DisableThinking, observation.status, response.ProviderReportedModel, len(request.Input), len(request.Tools), request.MaxOutputTokens)
		}
		return response, true
	}

	userText := "For this synthetic provider check, invoke dsh_delegate exactly once."
	_, _ = call("text_only_8192", app.ModelRequest{
		Endpoint: endpoint, Instructions: "Reply exactly OK. Do not call tools.",
		Input:           []app.ModelInput{{Type: "message", Role: "user", Text: "For this synthetic provider check, reply exactly OK."}},
		MaxOutputTokens: 8_192,
	})

	toolResponse, accepted := call("text_plus_9_tools_forced_call_8192", app.ModelRequest{
		Endpoint: endpoint, Instructions: "Make exactly one dsh_delegate call with the required value. Do not answer directly.",
		Input: []app.ModelInput{{Type: "message", Role: "user", Text: userText}},
		Tools: tools, RequiredTool: "dsh_delegate", MaxOutputTokens: 8_192,
	})
	if !accepted {
		t.Fatalf("provider did not accept the forced tool-call setup; no provider call ID is available for round-trip")
	}
	if len(toolResponse.ToolCalls) != 1 || toolResponse.ToolCalls[0].Name != "dsh_delegate" || toolResponse.ToolCalls[0].CallID == "" {
		t.Fatalf("provider returned no single usable forced tool call; returned_count=%d", len(toolResponse.ToolCalls))
	}
	providerCall := toolResponse.ToolCalls[0]
	callHistory := []app.ModelInput{
		{Type: "message", Role: "user", Text: userText},
		{Type: "function_call", CallID: providerCall.CallID, Name: providerCall.Name, Arguments: providerCall.Arguments},
		{Type: "function_call_output", CallID: providerCall.CallID, Output: `{"status":"succeeded","result":"synthetic child result"}`},
	}
	for _, candidate := range []struct {
		name            string
		disableThinking bool
	}{
		{name: "provider_call_id_history_without_tools_8192"},
		{name: "provider_call_id_history_disable_thinking_8192", disableThinking: true},
	} {
		_, _ = call(candidate.name, app.ModelRequest{
			Endpoint: endpoint, Instructions: "Use the synthetic tool result and reply exactly DONE. Do not call tools.",
			Input: callHistory, MaxOutputTokens: 8_192, DisableThinking: candidate.disableThinking,
		})
	}
}

func TestDeepSeekSafeResponseObserverObservesLocalTransport(t *testing.T) {
	base := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.String() != "https://api.deepseek.com/v1/responses" {
			t.Fatalf("request URL = %q", request.URL)
		}
		return jsonResponse(http.StatusOK, `{"status":"completed","model":"deepseek-flash","output":[{"type":"message","content":[{"type":"output_text","text":"OK"}]}],"usage":{"input_tokens":11,"output_tokens":1}}`), nil
	})
	observer := &deepSeekSafeResponseObserver{base: base}
	client, err := newResponsesClient([]string{"api.deepseek.com"}, observer)
	if err != nil {
		t.Fatal("could not initialize local diagnostic client")
	}
	response, err := client.Complete(context.Background(), app.ModelRequest{
		Endpoint:        app.ModelEndpoint{BaseURL: "https://api.deepseek.com/v1", APIKey: "synthetic-local-key", ModelID: "deepseek-flash"},
		Input:           []app.ModelInput{{Type: "message", Role: "user", Text: "Reply exactly OK."}},
		MaxOutputTokens: 8,
	})
	if err != nil {
		t.Fatalf("local diagnostic request failed: %s", safeDeepSeekLocalErrorStage(err))
	}
	observations := observer.since(0)
	if len(observations) != 1 || observations[0].status != http.StatusOK || observations[0].requestBytes == 0 {
		t.Fatalf("local observer result = %#v; want one observed successful request", observations)
	}
	if response.Text != "OK" || !response.Usage.Known || response.Usage.InputTokens != 11 || response.Usage.OutputTokens != 1 {
		t.Fatalf("local diagnostic response did not parse as expected")
	}
}

func TestDeepSeekDisableThinkingSerializesReasoningNone(t *testing.T) {
	var reasoning struct {
		Effort string `json:"effort"`
	}
	base := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		var body struct {
			Reasoning *struct {
				Effort string `json:"effort"`
			} `json:"reasoning"`
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Fatal("local serializer request body was not valid JSON")
		}
		if body.Reasoning != nil {
			reasoning.Effort = body.Reasoning.Effort
		}
		return jsonResponse(http.StatusOK, `{"status":"completed","model":"deepseek-flash","output":[{"type":"message","content":[{"type":"output_text","text":"OK"}]}],"usage":{"input_tokens":11,"output_tokens":1}}`), nil
	})
	client, err := newResponsesClient([]string{"api.deepseek.com"}, base)
	if err != nil {
		t.Fatal("could not initialize local diagnostic client")
	}
	_, err = client.Complete(context.Background(), app.ModelRequest{
		Endpoint:        app.ModelEndpoint{BaseURL: "https://api.deepseek.com/v1", APIKey: "synthetic-local-key", ModelID: "deepseek-flash"},
		Input:           []app.ModelInput{{Type: "message", Role: "user", Text: "Reply exactly OK."}},
		MaxOutputTokens: 8,
		DisableThinking: true,
	})
	if err != nil {
		t.Fatalf("local serializer request failed: %s", safeDeepSeekLocalErrorStage(err))
	}
	if reasoning.Effort != "none" {
		t.Fatalf("serialized reasoning effort = %q; want none", reasoning.Effort)
	}
}

func TestDeepSeekSafeResponseObserverRecordsLocalTransportFailure(t *testing.T) {
	base := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return nil, errors.New("synthetic local transport error")
	})
	observer := &deepSeekSafeResponseObserver{base: base}
	client, err := newResponsesClient([]string{"api.deepseek.com"}, observer)
	if err != nil {
		t.Fatal("could not initialize local diagnostic client")
	}
	_, callErr := client.Complete(context.Background(), app.ModelRequest{
		Endpoint:        app.ModelEndpoint{BaseURL: "https://api.deepseek.com/v1", APIKey: "synthetic-local-key", ModelID: "deepseek-flash"},
		Input:           []app.ModelInput{{Type: "message", Role: "user", Text: "Reply exactly OK."}},
		MaxOutputTokens: 8,
	})
	var modelErr *app.ModelClientError
	if !errors.As(callErr, &modelErr) || modelErr.Kind != app.ModelErrorTransport {
		t.Fatalf("local transport error was not classified as transport failure")
	}
	observations := observer.since(0)
	if len(observations) != 1 || observations[0].status != 0 || !observations[0].transportError || observations[0].requestBytes == 0 {
		t.Fatalf("local transport failure observation = %#v; want one attempted request without an HTTP response", observations)
	}
}

func safeDeepSeekLocalErrorStage(err error) string {
	var modelErr *app.ModelClientError
	if !errors.As(err, &modelErr) {
		return "unexpected_error_type"
	}
	switch modelErr.Stage {
	case "client_validation", "provider_status", "transport", "provider_response", "timeout":
		return modelErr.Stage
	default:
		return "other"
	}
}

func safeDeepSeekTransportError(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		var urlErr *url.Error
		if !errors.As(err, &urlErr) {
			return "other"
		}
		var dnsErr *net.DNSError
		if errors.As(urlErr.Err, &dnsErr) {
			return "dns"
		}
		var opErr *net.OpError
		if errors.As(urlErr.Err, &opErr) {
			switch opErr.Op {
			case "dial":
				return "dial"
			case "tls":
				return "tls"
			default:
				return "network"
			}
		}
		return "url_transport"
	}
}

func deepSeekDiagnosticTools() []app.ModelTool {
	const schema = `{"type":"object","properties":{"value":{"type":"string"}},"required":["value"],"additionalProperties":false}`
	names := []string{
		"dsh_delegate", "dsh_job_cancel", "dsh_job_get", "dsh_job_list", "dsh_job_message",
		"dsh_job_output", "f07_test_noop", "morde_read_task_attachment", "morde_task_result_evidence",
	}
	tools := make([]app.ModelTool, 0, len(names))
	for _, name := range names {
		tools = append(tools, app.ModelTool{Name: name, Description: "Synthetic diagnostic tool.", Parameters: json.RawMessage(schema)})
	}
	return tools
}

type deepSeekSafeResponseObservation struct {
	status            int
	code              string
	param             string
	transportError    bool
	transportCategory string
	messagePresent    bool
	messageCategories []string
	requestBytes      int
}

type deepSeekSafeResponseObserver struct {
	base http.RoundTripper
	mu   sync.Mutex
	seen []deepSeekSafeResponseObservation
}

func (observer *deepSeekSafeResponseObserver) RoundTrip(request *http.Request) (*http.Response, error) {
	requestBody, _ := io.ReadAll(io.LimitReader(request.Body, maxRequestBytes+1))
	_ = request.Body.Close()
	request.Body = io.NopCloser(bytes.NewReader(requestBody))
	observation := deepSeekSafeResponseObservation{requestBytes: len(requestBody)}
	response, err := observer.base.RoundTrip(request)
	if err != nil {
		observation.transportError = true
		observation.transportCategory = safeDeepSeekTransportError(err)
		observer.record(observation)
		return nil, err
	}
	responseBody, readErr := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	_ = response.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	response.Body = io.NopCloser(bytes.NewReader(responseBody))

	observation.status = response.StatusCode
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Type    string `json:"type"`
			Param   string `json:"param"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(responseBody, &body) == nil {
		observation.code = safeDeepSeekDiagnosticCode(body.Error.Code, body.Error.Type)
		observation.param = safeDeepSeekDiagnosticParam(body.Error.Param)
		observation.messagePresent = body.Error.Message != ""
		observation.messageCategories = deepSeekDiagnosticMessageCategories(body.Error.Message)
	}
	observer.record(observation)
	return response, nil
}

func (observer *deepSeekSafeResponseObserver) record(observation deepSeekSafeResponseObservation) {
	observer.mu.Lock()
	observer.seen = append(observer.seen, observation)
	observer.mu.Unlock()
}

func (observer *deepSeekSafeResponseObserver) count() int {
	observer.mu.Lock()
	defer observer.mu.Unlock()
	return len(observer.seen)
}

func (observer *deepSeekSafeResponseObserver) since(index int) []deepSeekSafeResponseObservation {
	observer.mu.Lock()
	defer observer.mu.Unlock()
	if index < 0 || index > len(observer.seen) {
		return nil
	}
	return append([]deepSeekSafeResponseObservation(nil), observer.seen[index:]...)
}

func safeDeepSeekDiagnosticCode(code, kind string) string {
	for _, candidate := range []string{code, kind} {
		switch candidate {
		case "invalid_request_error", "unsupported_parameter", "model_not_found", "permission_denied",
			"invalid_api_key", "insufficient_quota", "rate_limit_exceeded", "server_error":
			return candidate
		}
	}
	return "other"
}

var deepSeekDiagnosticIndexPattern = regexp.MustCompile(`\[[0-9]{1,4}\]`)

func safeDeepSeekDiagnosticParam(value string) string {
	value = deepSeekDiagnosticIndexPattern.ReplaceAllString(value, "[]")
	allowed := map[string]bool{
		"model": true, "input": true, "input[]": true, "input[].type": true, "input[].role": true,
		"input[].call_id": true, "input[].name": true, "input[].arguments": true, "input[].output": true,
		"instructions": true, "tools": true, "tools[].name": true, "tools[].parameters": true,
		"tool_choice": true, "max_output_tokens": true, "temperature": true, "reasoning": true,
	}
	if allowed[value] {
		return value
	}
	if value == "" {
		return ""
	}
	return "other"
}

func deepSeekDiagnosticMessageCategories(message string) []string {
	message = strings.ToLower(message)
	keywords := []string{
		"unsupported", "invalid", "required", "missing", "model", "input", "instructions", "tools",
		"parameters", "function_call", "function_call_output", "call_id", "max_output_tokens", "reasoning", "temperature",
	}
	var categories []string
	for _, keyword := range keywords {
		if strings.Contains(message, keyword) {
			categories = append(categories, keyword)
		}
	}
	return categories
}
