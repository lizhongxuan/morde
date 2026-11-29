package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain"
	"morde/server/internal/domain/task"
)

func TestDSHRepeatedSearchLeavesBudgetForThreeEvidenceReads(t *testing.T) {
	const (
		first     = "https://w01.example.test/original"
		old       = "https://w01.example.test/reprint"
		commit    = "https://w01.example.test/commit/pinned"
		query     = `{"query":"Harness task recovery","time_range":"week"}`
		duplicate = "w01-duplicate-search"
		answer    = "First published 2026-11-24; the pinned commit confirms the checkpoint fence. The other article was first published 2026-11-10."
	)
	var seen []string
	var mu sync.Mutex
	adapter := searchDSHRepeatAdapter(func(_ context.Context, _ string, _ http.Header, tool string, raw json.RawMessage) (app.MCPConnectorToolResult, error) {
		mu.Lock()
		defer mu.Unlock()
		switch tool {
		case "searxng_web_search":
			seen = append(seen, "search")
			return app.MCPConnectorToolResult{Text: []string{`{"candidates":["` + first + `","` + old + `"]}`}}, nil
		case "web_url_read":
			var args struct {
				URL string `json:"url"`
			}
			if err := json.Unmarshal(raw, &args); err != nil {
				return app.MCPConnectorToolResult{}, err
			}
			fact, ok := map[string]string{first: "First published 2026-11-24", old: "First published 2026-11-10, republished 2026-11-27", commit: "Add the checkpoint sequence fence"}[args.URL]
			if !ok {
				return app.MCPConnectorToolResult{}, errors.New("unknown fixture URL")
			}
			seen = append(seen, args.URL)
			return app.MCPConnectorToolResult{Text: []string{fact}}, nil
		default:
			return app.MCPConnectorToolResult{}, errors.New("unknown fixture tool")
		}
	})
	var rounds int
	var guardSeen bool
	var modelMu sync.Mutex
	run := runSearchDSHWorkerTask(t, "Verify the original and repost, then check the pinned commit.", "w01-search-repeat-budget", "w01-search-repeat-worker", adapter, nil, nil,
		func(taskID string) CloudDSHModels {
			return searchDSHRepeatModel(func(_ context.Context, call app.ModelCall) (app.ModelResponse, error) {
				modelMu.Lock()
				defer modelMu.Unlock()
				if call.Task == nil || call.Task.TaskID != taskID {
					return app.ModelResponse{}, errors.New("wrong task fence")
				}
				var request struct {
					Messages []struct {
						Role       string `json:"role"`
						ToolCallID string `json:"toolCallId"`
						Content    []struct {
							Text string `json:"text"`
						} `json:"content"`
					} `json:"messages"`
				}
				if err := json.Unmarshal(call.RawRequest, &request); err != nil {
					return app.ModelResponse{}, err
				}
				rounds++
				response := app.ModelResponse{StopReason: "tool_calls", Usage: app.ModelUsage{Known: true, InputTokens: 8, OutputTokens: 3}}
				read := func(id, url string) app.ModelToolCall {
					return app.ModelToolCall{CallID: id, Name: "morde_web_read", Arguments: `{"url":"` + url + `"}`}
				}
				switch rounds {
				case 1:
					response.ToolCalls = []app.ModelToolCall{
						{CallID: "w01-first-search", Name: "morde_web_search", Arguments: query},
						{CallID: duplicate, Name: "morde_web_search", Arguments: `{"time_range":"week","query":"Harness task recovery"}`},
					}
				case 2:
					for _, m := range request.Messages {
						for _, c := range m.Content {
							guardSeen = guardSeen || m.Role == "tool" && m.ToolCallID == duplicate && strings.Contains(c.Text, "already succeeded or is in progress")
						}
					}
					response.ToolCalls = []app.ModelToolCall{read("w01-read-first", first), read("w01-read-old", old)}
				case 3:
					response.ToolCalls = []app.ModelToolCall{read("w01-read-commit", commit)}
				case 4:
					proven := map[string]string{"w01-read-first": "2026-11-24", "w01-read-old": "2026-11-10", "w01-read-commit": "checkpoint sequence fence"}
					for _, m := range request.Messages {
						for _, c := range m.Content {
							if fact := proven[m.ToolCallID]; m.Role == "tool" && fact != "" && strings.Contains(c.Text, fact) {
								delete(proven, m.ToolCallID)
							}
						}
					}
					if len(proven) != 0 {
						return app.ModelResponse{}, errors.New("missing required evidence")
					}
					response.StopReason, response.Text = "stop", answer
				default:
					return app.ModelResponse{}, fmt.Errorf("unexpected model round %d", rounds)
				}
				return response, nil
			})
		})
	if run.details.Task.Status != task.StatusCompleted || run.details.Task.Result != answer {
		t.Fatalf("expected proved completion at the original tool cap, got status=%q reason=%q usage=%d", run.details.Task.Status,
			run.details.Task.WaitingReason, run.details.Task.Usage.ToolCalls)
	}
	modelMu.Lock()
	redirected := guardSeen
	modelMu.Unlock()
	if run.details.Task.Usage.ToolCalls != 4 || !redirected {
		t.Fatalf("expected four real tools and redirection; usage=%d guard=%v", run.details.Task.Usage.ToolCalls, redirected)
	}
	mu.Lock()
	got := append([]string(nil), seen...)
	mu.Unlock()
	if len(got) != 4 || got[0] != "search" || got[3] != commit ||
		!((got[1] == first && got[2] == old) || (got[1] == old && got[2] == first)) {
		t.Fatalf("unexpected connector calls: %v", got)
	}
	if _, err := run.store.GetMCPConnectorOperation(context.Background(), run.ownerID, run.taskID, app.BuiltinSearchMCPConnectorID, app.AgentOperationKey(duplicate)); domain.CodeOf(err) != domain.CodeNotFound {
		t.Fatalf("duplicate should never reach operation ledger: %v", err)
	}
}

type searchDSHRepeatModel func(context.Context, app.ModelCall) (app.ModelResponse, error)

func (m searchDSHRepeatModel) Complete(ctx context.Context, call app.ModelCall) (app.ModelResponse, error) {
	return m(ctx, call)
}

type searchDSHRepeatAdapter func(context.Context, string, http.Header, string, json.RawMessage) (app.MCPConnectorToolResult, error)

func (a searchDSHRepeatAdapter) ListTools(context.Context, string, http.Header) ([]app.MCPConnectorToolDefinition, error) {
	return nil, errors.New("fixture uses preinstalled tool definitions")
}

func (a searchDSHRepeatAdapter) CallTool(ctx context.Context, endpoint string, headers http.Header, name string, raw json.RawMessage) (app.MCPConnectorToolResult, error) {
	return a(ctx, endpoint, headers, name, raw)
}
