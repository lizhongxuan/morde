package mcpconnector

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestBuiltinSearchStageEventsContainOnlyBoundedTimingMetadata(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	ctx, span := provider.Tracer("mcpconnector-test").Start(context.Background(), "web_read")
	addBuiltinSearchStageEvent(ctx, "morde_web_read", "upstream_call", "failed", time.Now().Add(-1500*time.Millisecond))
	span.End()
	if err := provider.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	ended := recorder.Ended()
	if len(ended) != 1 {
		t.Fatalf("recorded spans = %d, want 1", len(ended))
	}
	events := ended[0].Events()
	if len(events) != 1 || events[0].Name != "builtin_web_tool_stage" {
		t.Fatalf("web stage events = %#v", events)
	}
	attributes := map[string]attribute.Value{}
	for _, item := range events[0].Attributes {
		attributes[string(item.Key)] = item.Value
	}
	if attributes["morde.phase"].AsString() != "upstream_call" ||
		attributes["morde.tool_name"].AsString() != "morde_web_read" ||
		attributes["morde.status"].AsString() != "failed" || attributes["morde.web.duration_ms"].AsInt64() < 1000 {
		t.Fatalf("unexpected bounded stage attributes: %#v", events[0].Attributes)
	}
	for _, item := range events[0].Attributes {
		if item.Key == attribute.Key("url.full") || item.Key == attribute.Key("morde.query") {
			t.Fatalf("sensitive web request data was added to stage event: %#v", events[0].Attributes)
		}
	}
}

func TestBuiltinSearchRejectsUnsafeConfigurationAndArguments(t *testing.T) {
	for _, endpoint := range []string{"http://localhost:8189", "http://192.168.1.1:8189", "https://127.0.0.1:8189", "http://127.0.0.1:8189/path", "http://user@127.0.0.1:8189", "http://127.0.0.1:0"} {
		if validBuiltinSearxngURL(endpoint) {
			t.Errorf("accepted invalid internal endpoint %q", endpoint)
		}
	}
	if !validBuiltinSearxngURL("http://127.0.0.1:8189") {
		t.Fatal("rejected fixed loopback endpoint")
	}
	if !validBuiltinSearchArguments("searxng_web_search", json.RawMessage(`{"query":"!mgn news","time_range":"week"}`)) {
		t.Fatal("rejected the bounded Morde news engine query")
	}
	if !validBuiltinSearchArguments("searxng_web_search", json.RawMessage(`{"query":"news","num_results":5}`)) {
		t.Fatal("rejected the bounded research result count")
	}
	if !validBuiltinSearchArguments("web_url_read", json.RawMessage(`{"url":"https://example.com/news","startChar":4800,"maxLength":2000}`)) {
		t.Fatal("rejected a bounded public page window")
	}
	for _, input := range []struct{ name, args string }{
		{"other", `{"query":"news"}`},
		{"searxng_web_search", `{"query":"news","url":"http://127.0.0.1"}`},
		{"searxng_web_search", `{"query":"news","time_range":"forever"}`},
		{"searxng_web_search", `{"query":"news","time_range":null}`},
		{"searxng_web_search", `{"query":"news","categories":"general"}`},
		{"searxng_web_search", `{"query":"news","num_results":0}`},
		{"searxng_web_search", `{"query":"news","num_results":11}`},
		{"searxng_web_search", `{"query":"news","num_results":1.5}`},
		{"searxng_web_search", `{"query":""}`},
		{"web_url_read", `{"url":"file:///etc/passwd"}`},
		{"web_url_read", `{"url":"http://example.com/news"}`},
		{"web_url_read", `{"url":"https://user:password@example.com"}`},
		{"web_url_read", `{"url":"https://example.com","startChar":-1}`},
		{"web_url_read", `{"url":"https://example.com","startChar":100001}`},
		{"web_url_read", `{"url":"https://example.com","maxLength":2401}`},
		{"web_url_read", `{"url":"https://example.com","unexpected":true}`},
	} {
		if validBuiltinSearchArguments(input.name, json.RawMessage(input.args)) {
			t.Errorf("accepted unsupported arguments for %s", input.name)
		}
	}
}

func TestBuiltinSearchUsesFreshProcessesAndDropsHostEnvironment(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is needed for the local MCP subprocess test")
	}
	node, err = filepath.Abs(node)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	packageRoot := filepath.Join(root, "node_modules", "mcp-searxng")
	dist := filepath.Join(packageRoot, "dist")
	if err := os.MkdirAll(dist, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packageRoot, "package.json"), []byte(`{"name":"mcp-searxng","version":"2.10.0"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "patches"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "patches", "page-date.mjs"), []byte("export function extractPageDateMetadata() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dist, "cli.js")
	readerPath := filepath.Join(dist, "url-reader.js")
	if err := os.WriteFile(readerPath, []byte("// upstream URL reader without the required Morde patch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	program := `const readline = require('readline');
let calls = 0;
readline.createInterface({input:process.stdin}).on('line', line => {
  const request = JSON.parse(line);
  if (request.id === undefined) return;
  let result;
  if (request.method === 'initialize') result = {protocolVersion:request.params.protocolVersion,capabilities:{tools:{}},serverInfo:{name:'fixture',version:'1'}};
	else if (request.method === 'tools/call') { calls++; result = {content:[{type:'text',text:JSON.stringify({calls,query:request.params.arguments.query,time_range:request.params.arguments.time_range,categories:request.params.arguments.categories,leaked:!!process.env.MORDE_SEARCH_PRIVATE_TEST})}]}; }
  else result = {};
  process.stdout.write(JSON.stringify({jsonrpc:'2.0',id:request.id,result})+'\n');
});`
	if err := os.WriteFile(script, []byte(program), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewBuiltinSearchClient(node, script, "http://127.0.0.1:8189", 1); err == nil || !strings.Contains(err.Error(), "requires the Morde page-date patch") {
		t.Fatalf("unpatched mcp-searxng package was accepted: %v", err)
	}
	if err := os.WriteFile(readerPath, []byte("// MORDE_PAGE_DATE_METADATA_PATCH_V1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewBuiltinSearchClient(node, script, "http://127.0.0.1:8189", 1); err == nil || !strings.Contains(err.Error(), "requires the Morde page-date patch") {
		t.Fatalf("incomplete Morde page-date patch was accepted: %v", err)
	}
	dateOnlyPatch := "import { extractPageDateMetadata } from \"../../../patches/page-date.mjs\"; // MORDE_PAGE_DATE_METADATA_PATCH_V1\n" +
		"extractPageDateMetadata(read.text)\n" +
		"if (next.protocol !== \"https:\") throw createContentError(\"Insecure URL redirect blocked.\", next.href); // MORDE_HTTPS_REDIRECT_POLICY_V1\n"
	if err := os.WriteFile(readerPath, []byte(dateOnlyPatch), 0o600); err != nil {
		t.Fatal(err)
	}
	legacy, err := NewBuiltinSearchClient(node, script, "http://127.0.0.1:8189", 1)
	if err != nil {
		t.Fatalf("old reader patch should not prevent search or service startup: %v", err)
	}
	if _, err := legacy.CallTool(context.Background(), "web_url_read", json.RawMessage(`{"url":"https://example.org"}`)); err == nil || !strings.Contains(err.Error(), "article and encoding patches") {
		t.Fatalf("old reader patch was allowed to read a page: %v", err)
	}
	if result, err := legacy.CallTool(context.Background(), "searxng_web_search", json.RawMessage(`{"query":"synthetic"}`)); err != nil || result.IsError {
		t.Fatalf("old reader patch prevented search: result=%#v err=%v", result, err)
	}
	readerPatchWithoutContentFailure := dateOnlyPatch +
		"import { extractArticleHTML } from \"../../../patches/article-content.mjs\"; // MORDE_ARTICLE_CONTENT_V1\n" +
		"extractArticleHTML(read.text)\n" +
		"import { decodePageText } from \"../../../patches/page-encoding.mjs\"; // MORDE_PAGE_ENCODING_V1\n" +
		"decodePageText(result.bytes, response.headers.get(\"content-type\"))\n"
	validReaderPatch := readerPatchWithoutContentFailure +
		"if (converted.kind === \"message\") { // MORDE_URL_READ_CONTENT_FAILURE_V1\n" +
		"throw createContentError(\"Website content is not readable text.\", attempt.url);\n}\n" +
		"throw createContentError(\"Website returned no readable text after conversion.\", attempt.url);\n"
	if err := os.WriteFile(readerPath, []byte(validReaderPatch), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "patches", "page-date.mjs"), []byte("// broken helper\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewBuiltinSearchClient(node, script, "http://127.0.0.1:8189", 1); err == nil || !strings.Contains(err.Error(), "helper is unavailable") {
		t.Fatalf("missing Morde page-date helper was accepted: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "patches", "page-date.mjs"), []byte("export function extractPageDateMetadata() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	missingArticle, err := NewBuiltinSearchClient(node, script, "http://127.0.0.1:8189", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := missingArticle.CallTool(context.Background(), "web_url_read", json.RawMessage(`{"url":"https://example.org"}`)); err == nil || !strings.Contains(err.Error(), "article helper is unavailable") {
		t.Fatalf("missing article helper was accepted: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "patches", "article-content.mjs"), []byte("export function extractArticleHTML() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	staleArticle, err := NewBuiltinSearchClient(node, script, "http://127.0.0.1:8189", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := staleArticle.CallTool(context.Background(), "web_url_read", json.RawMessage(`{"url":"https://example.org"}`)); err == nil || !strings.Contains(err.Error(), "article helper is unavailable or outdated") {
		t.Fatalf("outdated article helper was accepted: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "patches", "article-content.mjs"), []byte("// MORDE_DATED_NEWS_CONTENT_V1\nexport function extractArticleHTML() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	missingEncoding, err := NewBuiltinSearchClient(node, script, "http://127.0.0.1:8189", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := missingEncoding.CallTool(context.Background(), "web_url_read", json.RawMessage(`{"url":"https://example.org"}`)); err == nil || !strings.Contains(err.Error(), "encoding helper is unavailable") {
		t.Fatalf("missing encoding helper was accepted: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "patches", "page-encoding.mjs"), []byte("export function decodePageText() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(readerPath, []byte(readerPatchWithoutContentFailure), 0o600); err != nil {
		t.Fatal(err)
	}
	oldContentSemantics, err := NewBuiltinSearchClient(node, script, "http://127.0.0.1:8189", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := oldContentSemantics.CallTool(context.Background(), "web_url_read", json.RawMessage(`{"url":"https://example.org"}`));
		err == nil || !strings.Contains(err.Error(), "unreadable-page patch") {
		t.Fatalf("old success-on-empty reader semantics were allowed: %v", err)
	}
	if err := os.WriteFile(readerPath, []byte(validReaderPatch), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MORDE_SEARCH_PRIVATE_TEST", "private")
	client, err := NewBuiltinSearchClient(node, script, "http://127.0.0.1:8189", 1)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		result, err := client.CallTool(context.Background(), "searxng_web_search", json.RawMessage(`{"query":"synthetic","time_range":"week","categories":"news"}`))
		if err != nil || result.IsError || result.UnsupportedContent || len(result.Text) != 1 {
			t.Fatalf("call result = %#v, err = %v", result, err)
		}
		var reply struct {
			Calls      int    `json:"calls"`
			Query      string `json:"query"`
			TimeRange  string `json:"time_range"`
			Categories string `json:"categories"`
			Leaked     bool   `json:"leaked"`
		}
		if json.Unmarshal([]byte(result.Text[0]), &reply) != nil || reply.Calls != 1 || reply.Query != "synthetic" || reply.TimeRange != "week" || reply.Categories != "news" || reply.Leaked {
			t.Fatalf("unexpected isolated response: %#v", reply)
		}
	}
	canceledCtx, cancelBeforeCall := context.WithCancel(context.Background())
	cancelBeforeCall()
	if _, err := client.CallTool(canceledCtx, "searxng_web_search", json.RawMessage(`{"query":"synthetic"}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled request returned %v, want context.Canceled", err)
	}
	if err := os.WriteFile(script, []byte(`setInterval(() => {}, 1000)`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := client.CallTool(ctx, "searxng_web_search", json.RawMessage(`{"query":"synthetic"}`)); !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 3*time.Second {
		t.Fatalf("cancellation did not stop search process promptly: %v", err)
	}
	if _, err := NewBuiltinSearchClient(node, script, "http://127.0.0.1:8189", 0); err == nil || !strings.Contains(err.Error(), "configuration") {
		t.Fatalf("invalid concurrency was not rejected: %v", err)
	}
}

func TestBuiltinSearchPreservesCancellationWhileWaitingForCapacity(t *testing.T) {
	client := &BuiltinSearchClient{concurrency: make(chan struct{}, 1)}
	client.concurrency <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, err := client.CallTool(ctx, "searxng_web_search", json.RawMessage(`{"query":"synthetic"}`))
		finished <- err
	}()
	time.AfterFunc(10*time.Millisecond, cancel)
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("capacity wait returned %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("capacity wait did not stop after cancellation")
	}
}

func TestBuiltinSearchWithLocalSearxng(t *testing.T) {
	script := strings.TrimSpace(os.Getenv("CH_TEST_BUILTIN_SEARCH_SCRIPT"))
	if script == "" {
		t.Skip("CH_TEST_BUILTIN_SEARCH_SCRIPT is unset; real local search was not run")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	node, err = filepath.Abs(node)
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewBuiltinSearchClient(node, script, "http://127.0.0.1:8189", 2)
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.CallTool(context.Background(), "searxng_web_search", json.RawMessage(`{"query":"!mgn artificial intelligence news","time_range":"week"}`))
	if err != nil || result.IsError || result.UnsupportedContent || len(result.Text) == 0 || !strings.Contains(strings.Join(result.Text, "\n"), "https://") {
		t.Fatalf("public news search failed or returned no source links: err=%v isError=%t unsupported=%t text=%q", err, result.IsError, result.UnsupportedContent, strings.Join(result.Text, "\n"))
	}
	blocked, err := client.CallTool(context.Background(), "web_url_read", json.RawMessage(`{"url":"http://127.0.0.1:8189/"}`))
	if err == nil && !blocked.IsError {
		t.Fatalf("private URL was not blocked by the fixed MCP server: err=%v isError=%t", err, blocked.IsError)
	}
}

// Check the 2.10.0 transport contract used by the DSH discovery quota without
// depending on a real search engine or making a public request.
func TestBuiltinSearchCleanEmptyWireContract(t *testing.T) {
	script := strings.TrimSpace(os.Getenv("CH_TEST_BUILTIN_SEARCH_SCRIPT"))
	if script == "" {
		t.Skip("CH_TEST_BUILTIN_SEARCH_SCRIPT is unset")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	const query = "synthetic missing release notes"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" || r.URL.Query().Get("q") != query {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"query":"synthetic missing release notes","number_of_results":0,"results":[],"answers":[],"corrections":[],"suggestions":[],"infoboxes":[],"unresponsive_engines":[]}`))
	}))
	defer server.Close()
	client, err := NewBuiltinSearchClient(node, script, server.URL, 1)
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.CallTool(context.Background(), "searxng_web_search", json.RawMessage(`{"query":"synthetic missing release notes"}`))
	const expected = `🔍 No results found for "synthetic missing release notes". Try different search terms or check if SearXNG search engines are working.`
	if err != nil || result.IsError || result.UnsupportedContent || len(result.StructuredContent) != 0 ||
		len(result.Text) != 1 || result.Text[0] != expected {
		t.Fatalf("unexpected clean empty search result: %#v, err=%v", result, err)
	}
}
