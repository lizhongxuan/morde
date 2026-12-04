package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"morde/server/internal/app"
)

// harnessLocalModelClient is test-only. It uses a fixed literal loopback
// endpoint and local model directory; production provider policy is unchanged.
// The model process must itself be run offline. This client does not attest a
// model family, production transport, streaming support, or vision capability.
type harnessLocalModelClient struct {
	endpoint string
	baseURL  string
	model    string
	client   *http.Client
}

var harnessLocalToolName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

const harnessLocalModelMaxBody = 16 << 20

func newHarnessLocalModelClient(endpoint, localModelPath string) (*harnessLocalModelClient, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed == nil || parsed.Scheme != "http" || parsed.Hostname() != "127.0.0.1" ||
		parsed.User != nil || parsed.Opaque != "" || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" ||
		parsed.Path != "/v1/chat/completions" || parsed.RawPath != "" || strings.Contains(endpoint, "#") {
		return nil, errors.New("local model endpoint must be literal IPv4 loopback with the fixed chat path")
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil || port < 1 || port > 65535 || parsed.Host != net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) {
		return nil, errors.New("local model endpoint must have an explicit valid port")
	}
	if !filepath.IsAbs(localModelPath) || filepath.Clean(localModelPath) != localModelPath ||
		!app.ValidProviderReportedModel(localModelPath) || len(localModelPath) == 0 {
		return nil, errors.New("local model must be a fixed absolute directory")
	}
	info, err := os.Stat(localModelPath)
	if err != nil || !info.IsDir() {
		return nil, errors.New("local model directory is unavailable")
	}
	target := parsed.Host
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != target || (network != "tcp" && network != "tcp4") {
				return nil, errors.New("local model transport rejected a non-loopback destination")
			}
			return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp4", target)
		},
	}
	return &harnessLocalModelClient{
		endpoint: endpoint, baseURL: "http://" + target + "/v1", model: localModelPath,
		client: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

type harnessLocalChatFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type harnessLocalChatToolCall struct {
	ID       string                   `json:"id"`
	Type     string                   `json:"type"`
	Function harnessLocalChatFunction `json:"function"`
}

type harnessLocalChatMessage struct {
	Role       string                     `json:"role"`
	Content    string                     `json:"content"`
	ToolCalls  []harnessLocalChatToolCall `json:"tool_calls,omitempty"`
	ToolCallID string                     `json:"tool_call_id,omitempty"`
}

func harnessLocalJSONObject(value []byte) bool {
	var decoded map[string]json.RawMessage
	return len(value) != 0 && json.Unmarshal(value, &decoded) == nil && decoded != nil
}

func harnessLocalModelMessages(request app.ModelRequest) ([]harnessLocalChatMessage, error) {
	messages := make([]harnessLocalChatMessage, 0, len(request.Input)+1)
	if request.Instructions != "" {
		if !utf8.ValidString(request.Instructions) {
			return nil, errors.New("invalid model instructions")
		}
		messages = append(messages, harnessLocalChatMessage{Role: "system", Content: request.Instructions})
	}
	pending := make(map[string]struct{})
	lastWasTool := false
	for _, item := range request.Input {
		switch item.Type {
		case "message":
			if len(pending) != 0 || len(item.Images) != 0 || (item.Text != "" && len(item.Parts) != 0) {
				return nil, errors.New("local text model cannot accept this message")
			}
			role := item.Role
			if role == "developer" {
				role = "system"
			}
			if role != "user" && role != "assistant" && role != "system" {
				return nil, errors.New("invalid model message role")
			}
			var content strings.Builder
			content.WriteString(item.Text)
			for _, part := range item.Parts {
				// Reject images and private reasoning rather than silently dropping
				// them or exposing reasoning as visible assistant text.
				if part.Type != "text" || part.Image != nil {
					return nil, errors.New("local text model cannot accept this content")
				}
				content.WriteString(part.Text)
			}
			text := content.String()
			if text == "" || !utf8.ValidString(text) {
				return nil, errors.New("invalid model message content")
			}
			messages = append(messages, harnessLocalChatMessage{Role: role, Content: text})
			lastWasTool = false
		case "function_call":
			if item.CallID == "" || len(item.CallID) > 256 || !harnessLocalToolName.MatchString(item.Name) ||
				!harnessLocalJSONObject([]byte(item.Arguments)) {
				return nil, errors.New("invalid model function call")
			}
			if _, exists := pending[item.CallID]; exists {
				return nil, errors.New("duplicate model function call")
			}
			if len(messages) == 0 || messages[len(messages)-1].Role != "assistant" || lastWasTool {
				if len(pending) != 0 {
					return nil, errors.New("model function outputs are incomplete")
				}
				messages = append(messages, harnessLocalChatMessage{Role: "assistant"})
			}
			last := &messages[len(messages)-1]
			last.ToolCalls = append(last.ToolCalls, harnessLocalChatToolCall{
				ID: item.CallID, Type: "function", Function: harnessLocalChatFunction{Name: item.Name, Arguments: item.Arguments},
			})
			pending[item.CallID] = struct{}{}
			lastWasTool = false
		case "function_call_output":
			if _, exists := pending[item.CallID]; !exists || !utf8.ValidString(item.Output) {
				return nil, errors.New("invalid model function output")
			}
			messages = append(messages, harnessLocalChatMessage{Role: "tool", Content: item.Output, ToolCallID: item.CallID})
			delete(pending, item.CallID)
			lastWasTool = true
		default:
			return nil, errors.New("unsupported model input")
		}
	}
	if len(messages) == 0 || len(pending) != 0 {
		return nil, errors.New("model conversation is empty or incomplete")
	}
	return messages, nil
}

func (c *harnessLocalModelClient) Complete(ctx context.Context, request app.ModelRequest) (app.ModelResponse, error) {
	invalid := func() (app.ModelResponse, error) {
		return app.ModelResponse{}, &app.ModelClientError{Kind: app.ModelErrorInvalidRequest, Stage: "local_test_validation"}
	}
	badResponse := func() (app.ModelResponse, error) {
		return app.ModelResponse{}, &app.ModelClientError{Kind: app.ModelErrorInvalidResponse, Stage: "local_test_response"}
	}
	if c == nil || ctx == nil || request.Endpoint.BaseURL != c.baseURL || request.Endpoint.ModelID != c.model ||
		request.MaxOutputTokens < 1 || request.MaxOutputTokens > app.MaxModelOutputTokens ||
		(request.Temperature != nil && (math.IsNaN(*request.Temperature) || *request.Temperature < 0 || *request.Temperature > 2)) {
		return invalid()
	}
	messages, err := harnessLocalModelMessages(request)
	if err != nil {
		return invalid()
	}
	tools := make([]map[string]any, 0, len(request.Tools))
	toolNames := make(map[string]struct{}, len(request.Tools))
	for _, tool := range request.Tools {
		if !harnessLocalToolName.MatchString(tool.Name) || !utf8.ValidString(tool.Description) ||
			!harnessLocalJSONObject(tool.Parameters) {
			return invalid()
		}
		if _, exists := toolNames[tool.Name]; exists {
			return invalid()
		}
		toolNames[tool.Name] = struct{}{}
		tools = append(tools, map[string]any{"type": "function", "function": map[string]any{
			"name": tool.Name, "description": tool.Description, "parameters": tool.Parameters,
		}})
	}
	payload := map[string]any{"model": c.model, "messages": messages, "max_tokens": request.MaxOutputTokens, "stream": false}
	if len(tools) != 0 {
		payload["tools"] = tools
		payload["tool_choice"] = "auto"
	}
	if request.RequiredTool != "" {
		if _, exists := toolNames[request.RequiredTool]; !exists {
			return invalid()
		}
		payload["tool_choice"] = map[string]any{"type": "function", "function": map[string]string{"name": request.RequiredTool}}
	}
	if request.JSONMode {
		// Some local servers ignore this option. The completed answer is also
		// checked below, so non-JSON can never be represented as JSON success.
		payload["response_format"] = map[string]string{"type": "json_object"}
	}
	if request.Temperature != nil {
		payload["temperature"] = *request.Temperature
	}
	encoded, err := json.Marshal(payload)
	if err != nil || len(encoded) > harnessLocalModelMaxBody {
		return invalid()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(encoded))
	if err != nil {
		return invalid()
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return app.ModelResponse{}, ctx.Err()
		}
		return app.ModelResponse{}, &app.ModelClientError{Kind: app.ModelErrorTransport, Stage: "local_test_transport"}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return app.ModelResponse{}, &app.ModelClientError{Kind: app.ModelErrorUnavailable, Stage: "local_test_status"}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, harnessLocalModelMaxBody+1))
	if err != nil || len(body) > harnessLocalModelMaxBody || !utf8.Valid(body) {
		return badResponse()
	}
	var wire struct {
		Model   string `json:"model"`
		Choices []struct {
			Index   int `json:"index"`
			Message struct {
				Role      string `json:"role"`
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string          `json:"name"`
						Arguments json.RawMessage `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     *int64 `json:"prompt_tokens"`
			CompletionTokens *int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &wire) != nil || len(wire.Choices) != 1 || wire.Choices[0].Index != 0 ||
		wire.Choices[0].Message.Role != "assistant" || wire.Model == "" || !app.ValidProviderReportedModel(wire.Model) {
		return badResponse()
	}
	choice := wire.Choices[0]
	result := app.ModelResponse{Text: choice.Message.Content, StopReason: choice.FinishReason, ProviderReportedModel: wire.Model}
	if wire.Usage != nil {
		if wire.Usage.PromptTokens == nil || wire.Usage.CompletionTokens == nil ||
			*wire.Usage.PromptTokens < 0 || *wire.Usage.CompletionTokens < 0 ||
			*wire.Usage.PromptTokens > 1<<53-1 || *wire.Usage.CompletionTokens > 1<<53-1 {
			return badResponse()
		}
		result.Usage = app.ModelUsage{Known: true, InputTokens: *wire.Usage.PromptTokens, OutputTokens: *wire.Usage.CompletionTokens}
	}
	if choice.FinishReason == "length" && len(choice.Message.ToolCalls) > 0 {
		result.Text = ""
		result.TruncatedToolCall = true
		return result, nil
	}
	seen := make(map[string]struct{}, len(choice.Message.ToolCalls))
	for _, call := range choice.Message.ToolCalls {
		if call.Type != "function" || call.ID == "" || len(call.ID) > 256 || !harnessLocalToolName.MatchString(call.Function.Name) {
			return badResponse()
		}
		if _, exists := toolNames[call.Function.Name]; !exists {
			return badResponse()
		}
		if _, exists := seen[call.ID]; exists {
			return badResponse()
		}
		seen[call.ID] = struct{}{}
		var arguments string
		if len(call.Function.Arguments) > 0 && call.Function.Arguments[0] == '"' {
			if json.Unmarshal(call.Function.Arguments, &arguments) != nil {
				return badResponse()
			}
		} else {
			arguments = string(call.Function.Arguments)
		}
		if !harnessLocalJSONObject([]byte(arguments)) {
			return badResponse()
		}
		result.ToolCalls = append(result.ToolCalls, app.ModelToolCall{CallID: call.ID, Name: call.Function.Name, Arguments: arguments})
	}
	switch choice.FinishReason {
	case "stop":
		if len(result.ToolCalls) != 0 || (request.RequiredTool != "") || (request.JSONMode && !harnessLocalJSONObject([]byte(result.Text))) {
			return badResponse()
		}
	case "tool_calls":
		if len(result.ToolCalls) == 0 {
			return badResponse()
		}
		if request.RequiredTool != "" {
			for _, call := range result.ToolCalls {
				if call.Name != request.RequiredTool {
					return badResponse()
				}
			}
		}
	case "length":
	case "content_filter":
	default:
		return badResponse()
	}
	if request.OnTextDelta != nil && result.Text != "" {
		// This adapter deliberately requests a non-streaming response; deliver
		// one complete delta only after receiving and validating that response.
		if err := request.OnTextDelta(result.Text); err != nil {
			return app.ModelResponse{}, err
		}
	}
	return result, nil
}

func (*harnessLocalModelClient) Check(context.Context, app.ModelEndpoint) (app.ModelCapabilities, error) {
	return app.ModelCapabilities{}, errors.New("local model capabilities require an actual probe")
}

func TestHarnessLocalModelClientToolRoundTrip(t *testing.T) {
	model := t.TempDir()
	count := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected local model request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var body struct {
			Model    string                    `json:"model"`
			Messages []harnessLocalChatMessage `json:"messages"`
			Tools    []map[string]any          `json:"tools"`
			Stream   bool                      `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if body.Model != model || body.Stream || len(body.Tools) != 1 {
			t.Errorf("request lost local model, tools or non-streaming mode")
		}
		w.Header().Set("Content-Type", "application/json")
		switch count {
		case 0:
			if len(body.Messages) != 2 || body.Messages[0].Role != "system" || body.Messages[1].Content != "inspect" {
				t.Errorf("initial conversation was not preserved: %#v", body.Messages)
			}
			_, _ = fmt.Fprintf(w, `{"model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"query\":\"fixture\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":21,"completion_tokens":7}}`, model)
		case 1:
			if len(body.Messages) != 4 || len(body.Messages[2].ToolCalls) != 1 || body.Messages[2].ToolCalls[0].ID != "call_1" ||
				body.Messages[3].Role != "tool" || body.Messages[3].ToolCallID != "call_1" || body.Messages[3].Content != "local result" {
				t.Errorf("tool history was not preserved: %#v", body.Messages)
			}
			_, _ = fmt.Fprintf(w, `{"model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"{\"answer\":\"done\"}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":30,"completion_tokens":8}}`, model)
		default:
			t.Error("unexpected extra model call")
		}
		count++
	}))
	defer server.Close()
	client, err := newHarnessLocalModelClient(server.URL+"/v1/chat/completions", model)
	if err != nil {
		t.Fatal(err)
	}
	request := app.ModelRequest{Endpoint: app.ModelEndpoint{BaseURL: server.URL + "/v1", ModelID: model, APIKey: "do-not-send"},
		Instructions: "use the tool", Input: []app.ModelInput{{Type: "message", Role: "user", Text: "inspect"}},
		Tools: []app.ModelTool{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}, MaxOutputTokens: 128}
	first, err := client.Complete(context.Background(), request)
	if err != nil || first.ProviderReportedModel != model || !first.Usage.Known || first.Usage.InputTokens != 21 ||
		first.Usage.OutputTokens != 7 || first.StopReason != "tool_calls" || len(first.ToolCalls) != 1 ||
		first.ToolCalls[0].CallID != "call_1" || first.ToolCalls[0].Arguments != `{"query":"fixture"}` {
		t.Fatalf("tool response = %#v, err = %v", first, err)
	}
	request.Input = append(request.Input,
		app.ModelInput{Type: "function_call", CallID: first.ToolCalls[0].CallID, Name: first.ToolCalls[0].Name, Arguments: first.ToolCalls[0].Arguments},
		app.ModelInput{Type: "function_call_output", CallID: first.ToolCalls[0].CallID, Output: "local result"})
	request.JSONMode = true
	var delta string
	request.OnTextDelta = func(value string) error { delta += value; return nil }
	second, err := client.Complete(context.Background(), request)
	if err != nil || second.Text != `{"answer":"done"}` || second.StopReason != "stop" ||
		!second.Usage.Known || second.Usage.InputTokens != 30 || second.Usage.OutputTokens != 8 || delta != second.Text {
		t.Fatalf("completed response = %#v, err = %v, delta = %q", second, err, delta)
	}
}

func TestHarnessLocalModelClientRejectsRemoteAndRedirect(t *testing.T) {
	model := t.TempDir()
	for _, endpoint := range []string{
		"http://localhost:1234/v1/chat/completions", "http://127.0.0.2:1234/v1/chat/completions",
		"https://127.0.0.1:1234/v1/chat/completions", "http://u:p@127.0.0.1:1234/v1/chat/completions",
		"http://127.0.0.1:1234/v1/chat/completions?x=1", "http://127.0.0.1:1234/other",
	} {
		if _, err := newHarnessLocalModelClient(endpoint, model); err == nil {
			t.Fatalf("accepted non-local or non-fixed endpoint %q", endpoint)
		}
	}
	redirected := false
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected = true }))
	defer target.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	client, err := newHarnessLocalModelClient(server.URL+"/v1/chat/completions", model)
	if err != nil {
		t.Fatal(err)
	}
	request := app.ModelRequest{Endpoint: app.ModelEndpoint{BaseURL: server.URL + "/v1", ModelID: model},
		Input: []app.ModelInput{{Type: "message", Role: "user", Text: "local only"}}, MaxOutputTokens: 16}
	if _, err := client.Complete(context.Background(), request); err == nil || redirected {
		t.Fatal("redirect was followed or reported as success")
	}
	request.Endpoint.BaseURL = "https://unrelated.example/v1"
	if _, err := client.Complete(context.Background(), request); err == nil {
		t.Fatal("accepted mismatched model endpoint identity")
	}
}

func TestHarnessLocalModelClientRejectsFalseEvidence(t *testing.T) {
	model := t.TempDir()
	response := `{"model":"local","choices":[{"index":0,"message":{"role":"assistant","content":"not json"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, response) }))
	defer server.Close()
	client, err := newHarnessLocalModelClient(server.URL+"/v1/chat/completions", model)
	if err != nil {
		t.Fatal(err)
	}
	request := app.ModelRequest{Endpoint: app.ModelEndpoint{BaseURL: server.URL + "/v1", ModelID: model},
		Input: []app.ModelInput{{Type: "message", Role: "user", Text: "output JSON"}}, MaxOutputTokens: 16, JSONMode: true}
	if _, err := client.Complete(context.Background(), request); err == nil {
		t.Fatal("accepted non-JSON as a JSON-mode answer")
	}
	response = `{"model":"local","choices":[{"index":0,"message":{"role":"assistant","content":"partial","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{"}}]},"finish_reason":"length"}],"usage":{"prompt_tokens":3,"completion_tokens":16}}`
	request.JSONMode = false
	request.Tools = []app.ModelTool{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}
	got, err := client.Complete(context.Background(), request)
	if err != nil || !got.TruncatedToolCall || got.Text != "" || len(got.ToolCalls) != 0 || got.StopReason != "length" {
		t.Fatalf("truncated tool output was not discarded: %#v, %v", got, err)
	}
	request.Input[0].Images = []app.ModelImage{{MediaType: "image/png", Data: []byte("x")}}
	if _, err := client.Complete(context.Background(), request); err == nil {
		t.Fatal("local text model accepted an image it cannot inspect")
	}
}

// This opt-in smoke is only a local model/tool protocol probe. It is not a
// C07/G13 run, a production transport check, or an independent model Review.
// The operator must start the model offline and bind it only to 127.0.0.1.
func TestHarnessLocalModelRealToolRoundTrip(t *testing.T) {
	if os.Getenv("MORDE_HARNESS_LOCAL_MODEL_SMOKE") != "1" {
		t.Skip("set MORDE_HARNESS_LOCAL_MODEL_SMOKE=1 to probe the offline local model")
	}
	endpoint := os.Getenv("MORDE_HARNESS_LOCAL_MODEL_ENDPOINT")
	model := os.Getenv("MORDE_HARNESS_LOCAL_MODEL_DIR")
	client, err := newHarnessLocalModelClient(endpoint, model)
	if err != nil {
		t.Fatalf("local model configuration: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	request := app.ModelRequest{
		Endpoint:     app.ModelEndpoint{BaseURL: client.baseURL, ModelID: model},
		Instructions: "This is an offline tool-use check. Use the supplied tool to obtain the answer; do not guess the tool result.",
		Input:        []app.ModelInput{{Type: "message", Role: "user", Text: "Call local_lookup with key probe. Once it returns, reply with the value from its result."}},
		Tools: []app.ModelTool{{Name: "local_lookup", Description: "Look up the synthetic value for a key.",
			Parameters: json.RawMessage(`{"type":"object","properties":{"key":{"type":"string"}},"required":["key"],"additionalProperties":false}`)}},
		MaxOutputTokens: 512,
	}
	first, err := client.Complete(ctx, request)
	if err != nil {
		t.Fatalf("local model tool call: %v", err)
	}
	if first.StopReason != "tool_calls" || len(first.ToolCalls) != 1 || first.ToolCalls[0].Name != "local_lookup" ||
		!first.Usage.Known || first.Usage.InputTokens <= 0 || first.Usage.OutputTokens <= 0 || first.ProviderReportedModel == "" {
		t.Fatalf("local model did not return one usable tool call and real usage: stop=%q calls=%d usage_known=%t", first.StopReason, len(first.ToolCalls), first.Usage.Known)
	}
	var args struct {
		Key string `json:"key"`
	}
	if json.Unmarshal([]byte(first.ToolCalls[0].Arguments), &args) != nil || args.Key != "probe" {
		t.Fatalf("local model supplied the wrong synthetic key")
	}
	const marker = "BLUE-PLUM-7621"
	request.Input = append(request.Input,
		app.ModelInput{Type: "function_call", CallID: first.ToolCalls[0].CallID, Name: first.ToolCalls[0].Name, Arguments: first.ToolCalls[0].Arguments},
		app.ModelInput{Type: "function_call_output", CallID: first.ToolCalls[0].CallID, Output: `{"value":"` + marker + `"}`})
	second, err := client.Complete(ctx, request)
	if err != nil {
		t.Fatalf("local model tool-result reply: %v", err)
	}
	if second.StopReason != "stop" || !strings.Contains(second.Text, marker) || !second.Usage.Known ||
		second.Usage.InputTokens <= 0 || second.Usage.OutputTokens <= 0 || second.ProviderReportedModel == "" {
		t.Fatalf("local model did not use the synthetic result with real usage: stop=%q usage_known=%t", second.StopReason, second.Usage.Known)
	}
	t.Logf("local model tool round trip: first model=%q input=%d output=%d; second model=%q input=%d output=%d",
		first.ProviderReportedModel, first.Usage.InputTokens, first.Usage.OutputTokens,
		second.ProviderReportedModel, second.Usage.InputTokens, second.Usage.OutputTokens)
}
