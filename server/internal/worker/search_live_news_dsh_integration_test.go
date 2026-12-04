package worker

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
	"morde/server/internal/mcpconnector"
)

type searchDSHLiveNews struct {
	query string
	url   string
	title string
	date  string
	body  string
}

func (news searchDSHLiveNews) answer() string {
	return "Synthetic model observed " + news.title + " (" + news.date + "): " + news.url
}

// The provider model is a test double; the DSH runtime, broker, MCP process,
// search service and public page are real. No provider credentials are used.
func TestDSHLiveNewsSearchAndRead(t *testing.T) {
	script := strings.TrimSpace(os.Getenv("CH_TEST_BUILTIN_SEARCH_SCRIPT"))
	news := searchDSHLiveNews{
		query: strings.TrimSpace(os.Getenv("CH_TEST_LIVE_NEWS_QUERY")),
		url:   strings.TrimSpace(os.Getenv("CH_TEST_NEWS_SOURCE_URL")),
		title: strings.TrimSpace(os.Getenv("CH_TEST_NEWS_SOURCE_TITLE")),
		date:  strings.TrimSpace(os.Getenv("CH_TEST_NEWS_SOURCE_DATE")),
		body:  strings.TrimSpace(os.Getenv("CH_TEST_NEWS_SOURCE_BODY")),
	}
	if script == "" || news.query == "" || news.url == "" || news.title == "" || news.date == "" || news.body == "" {
		t.Skip("set the local search script and public news query, URL, title, date, and body to run live DSH news verification")
	}
	node, _ := f01NodeRuntimePaths(t)
	script, err := filepath.Abs(script)
	if err != nil {
		t.Fatal(err)
	}
	client, err := mcpconnector.NewBuiltinSearchClient(node, script, "http://127.0.0.1:8189", 1)
	if err != nil {
		t.Fatal(err)
	}
	adapter := &searchDSHBuiltinSearchAdapter{client: client}
	var model *searchDSHNewsModel
	run := runSearchDSHWorkerTask(t, "Find and read a recent public AI news article.",
		"morde-live-news-search-read-001", "morde-live-news-search-read", adapter, nil, nil,
		func(taskID string) CloudDSHModels {
			model = &searchDSHNewsModel{taskID: taskID, live: &news}
			return model
		})
	if run.details.Task.Status != task.StatusCompleted || run.details.Task.Result != news.answer() {
		t.Fatalf("live news Task status=%q result=%q calls=%d", run.details.Task.Status, run.details.Task.Result, model.callCount())
	}
	if calls, sawSearch, sawPage := model.observation(); calls != 3 || !sawSearch || !sawPage || adapter.callCount() != 2 {
		t.Fatalf("live news rounds=%d search=%t page=%t MCP calls=%d", calls, sawSearch, sawPage, adapter.callCount())
	}
	for _, expected := range []struct{ callID, tool, content string }{
		{searchDSHNewsSearchCallID, "morde_web_search", news.url},
		{searchDSHNewsReadCallID, "morde_web_read", news.body},
	} {
		operation, err := run.store.GetMCPConnectorOperation(context.Background(), run.ownerID, run.taskID,
			app.BuiltinSearchMCPConnectorID, app.AgentOperationKey(expected.callID))
		if err != nil || operation.Status != task.OperationSucceeded || operation.ToolName != expected.tool ||
			!strings.Contains(operation.Result, expected.content) {
			t.Fatalf("persisted %s operation status=%q err=%v", expected.tool, operation.Status, err)
		}
	}
}
