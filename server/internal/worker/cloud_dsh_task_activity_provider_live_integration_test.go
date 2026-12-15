package worker

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"morde/server/internal/app"
	"morde/server/internal/model"
)

func TestCloudDSHDeepSeekChoosesTaskActivityForDetailFollowup(t *testing.T) {
	apiKey := strings.TrimSpace(os.Getenv("MORDE_TEST_DEEPSEEK_KEY"))
	if apiKey == "" {
		t.Skip("MORDE_TEST_DEEPSEEK_KEY is unset; live provider activity-tool choice was not run")
	}
	client, err := model.NewResponsesClient([]string{"api.deepseek.com"}, os.Getenv("MORDE_TEST_MODEL_PROXY"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	request := app.ModelRequest{
		Endpoint:     app.ModelEndpoint{BaseURL: "https://api.deepseek.com", APIKey: apiKey, ModelID: "deepseek-flash"},
		Instructions: `You are the main Task Agent continuing a completed task in the same conversation. The task's final answer was already delivered. Use morde_task_activity only when the user asks about progress details or supporting work records. A concrete question about what was checked requires reading the exact completed Task's activity before answering. The tool is read-only and does not grant other authority. If a detail is unavailable, report the gap instead of guessing.`,
		Input:        []app.ModelInput{{Type: "message", Role: "user", Text: `The completed Task q1234567 previously reported: "我核对了 3 条产品价格，全部匹配。" Its candidate summary lists the main Agent as main-session-q1. The user now asks: "具体核对了哪些数据？" Read the supporting activity for Task q1234567 from that Agent before answering.`}},
		// This mirrors the DSH activity tool's current schema. The production definition is intentionally unexported.
		Tools: []app.ModelTool{{Name: "morde_task_activity",
			Description: "Use only when the user asks for progress details or supporting work records. Use action=activities with the exact task_id to inspect its authorized activity projection. Results may include gaps and continuation cursors. This tool never exposes private reasoning or raw tool arguments.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"action":{"type":"string","enum":["candidates","activities","content"]},"task_id":{"type":"string","minLength":8,"maxLength":8,"pattern":"^q[a-z0-9]{7}$"},"task_revision":{"type":"integer","minimum":0},"scope":{"type":"string","enum":["agent","unassigned","not_applicable"]},"agent_id":{"type":"string","minLength":1,"maxLength":128},"keyword":{"type":"string","minLength":1,"maxLength":160},"activity_cursor":{"type":"string","maxLength":16384},"candidate_cursor":{"type":"string","maxLength":16384},"record_id":{"type":"string","minLength":1,"maxLength":2048},"content_cursor":{"type":"string","maxLength":16384}},"required":["action","scope"],"additionalProperties":false}`), Strict: true}},
		MaxOutputTokens: 160, DisableThinking: true,
	}

	response, err := client.Complete(ctx, request)
	if err != nil {
		t.Fatalf("live DeepSeek detail follow-up failed: %v", err)
	}
	if len(response.ToolCalls) != 1 || response.ToolCalls[0].Name != "morde_task_activity" {
		t.Fatalf("live DeepSeek did not select the activity tool: model=%q stop=%q usage_known=%t input_tokens=%d tool_calls=%d",
			response.ProviderReportedModel, response.StopReason, response.Usage.Known, response.Usage.InputTokens, len(response.ToolCalls))
	}
	var arguments struct {
		Action  string `json:"action"`
		TaskID  string `json:"task_id"`
		Scope   string `json:"scope"`
		AgentID string `json:"agent_id"`
	}
	if err := json.Unmarshal([]byte(response.ToolCalls[0].Arguments), &arguments); err != nil ||
		arguments.Action != "activities" || arguments.TaskID != "q1234567" || arguments.Scope != "agent" ||
		arguments.AgentID != "main-session-q1" {
		t.Fatalf("live DeepSeek selected an invalid activity target: action=%q task_id=%q scope=%q agent_id=%q err=%v",
			arguments.Action, arguments.TaskID, arguments.Scope, arguments.AgentID, err)
	}
	t.Logf("live provider activity-tool choice: model=%q usage_known=%t input_tokens=%d", response.ProviderReportedModel,
		response.Usage.Known, response.Usage.InputTokens)
}

func TestCloudDSHDeepSeekParentInputTokensBoundedResultVsVerboseProcess(t *testing.T) {
	apiKey := strings.TrimSpace(os.Getenv("MORDE_TEST_DEEPSEEK_KEY"))
	if apiKey == "" {
		t.Skip("MORDE_TEST_DEEPSEEK_KEY is unset; live parent-context token comparison was not run")
	}
	client, err := model.NewResponsesClient([]string{"api.deepseek.com"}, os.Getenv("MORDE_TEST_MODEL_PROXY"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	endpoint := app.ModelEndpoint{BaseURL: "https://api.deepseek.com", APIKey: apiKey, ModelID: "deepseek-flash"}
	result := `Task=q1234567 revision=4. Child result: completed. Verified summary: all 3 product prices matched their source rows. Evidence: source row count=3, matched row count=3, unresolved rows=0. This structured result is the only child context required for the parent to deliver the answer.`
	process := `\nVerbose child process transcript (synthetic baseline only):\n` + strings.Repeat(
		"step=inspect_source status=completed note=opened the authorized spreadsheet and checked the header; step=read_row status=completed note=read one product price and source citation; step=compare_value status=completed note=normalized currency and compared exact value; step=verify_row status=completed note=confirmed row identity and source reference; ",
		12)
	requests := []struct {
		name string
		text string
	}{
		{name: "bounded_result", text: result},
		{name: "synthetic_verbose_process", text: result + process},
	}
	usage := make(map[string]app.ModelUsage, len(requests))
	for _, candidate := range requests {
		request := app.ModelRequest{
			Endpoint:        endpoint,
			Instructions:    `You are the main Task Agent. Use the authorized child result to answer the user in Chinese. Do not repeat completed work or invent missing evidence.`,
			Input:           []app.ModelInput{{Type: "message", Role: "user", Text: candidate.text}},
			MaxOutputTokens: 32,
			DisableThinking: true,
		}
		response, err := client.Complete(ctx, request)
		if err != nil {
			t.Fatalf("live DeepSeek %s request failed: %v", candidate.name, err)
		}
		if !response.Usage.Known || response.Usage.InputTokens < 1 {
			t.Fatalf("live DeepSeek %s usage is unavailable: model=%q known=%t input_tokens=%d",
				candidate.name, response.ProviderReportedModel, response.Usage.Known, response.Usage.InputTokens)
		}
		usage[candidate.name] = response.Usage
	}
	compact := usage["bounded_result"].InputTokens
	verbose := usage["synthetic_verbose_process"].InputTokens
	if verbose <= compact {
		t.Fatalf("live provider did not report higher input usage for the verbose process context: bounded=%d verbose=%d",
			compact, verbose)
	}
	t.Logf("live provider context-level token comparison: bounded_result_input_tokens=%d synthetic_verbose_process_input_tokens=%d process_bytes=%d",
		compact, verbose, len(process))
}
