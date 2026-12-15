package mcpconnector

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const builtinSearchTimeout = 25 * time.Second

// BuiltinSearchClient runs the fixed search MCP executable in a fresh process
// per call, so its search and page caches never cross task boundaries.
type BuiltinSearchClient struct {
	nodePath    string
	scriptPath  string
	searxngURL  string
	concurrency chan struct{}
	readerError error
}

func NewBuiltinSearchClient(nodePath, scriptPath, searxngURL string, maxConcurrent int) (*BuiltinSearchClient, error) {
	if !filepath.IsAbs(nodePath) || filepath.Clean(nodePath) != nodePath || !filepath.IsAbs(scriptPath) ||
		filepath.Clean(scriptPath) != scriptPath || maxConcurrent < 1 || maxConcurrent > 16 || !validBuiltinSearxngURL(searxngURL) {
		return nil, errors.New("built-in search configuration is invalid")
	}
	for _, file := range []string{nodePath, scriptPath} {
		info, err := os.Stat(file)
		if err != nil || !info.Mode().IsRegular() {
			return nil, errors.New("built-in search executable is unavailable")
		}
	}
	if info, _ := os.Stat(nodePath); info.Mode()&0111 == 0 {
		return nil, errors.New("built-in search executable is not executable")
	}
	metadata, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(scriptPath)), "package.json"))
	var pkg struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err != nil || len(metadata) > 64<<10 || json.Unmarshal(metadata, &pkg) != nil || pkg.Name != "mcp-searxng" || pkg.Version != "2.10.0" {
		return nil, errors.New("built-in search package must be mcp-searxng 2.10.0")
	}
	readerPatch, err := os.ReadFile(filepath.Join(filepath.Dir(scriptPath), "url-reader.js"))
	if err != nil || len(readerPatch) > 1<<20 || !strings.Contains(string(readerPatch), "MORDE_PAGE_DATE_METADATA_PATCH_V1") ||
		!strings.Contains(string(readerPatch), `import { extractPageDateMetadata } from "../../../patches/page-date.mjs";`) ||
		!strings.Contains(string(readerPatch), "extractPageDateMetadata(read.text)") ||
		!strings.Contains(string(readerPatch), "MORDE_HTTPS_REDIRECT_POLICY_V1") ||
		!strings.Contains(string(readerPatch), `next.protocol !== "https:"`) {
		return nil, errors.New("built-in search requires the Morde page-date patch")
	}
	var readerError error
	if !strings.Contains(string(readerPatch), "MORDE_ARTICLE_CONTENT_V1") ||
		!strings.Contains(string(readerPatch), `import { extractArticleHTML } from "../../../patches/article-content.mjs";`) ||
		!strings.Contains(string(readerPatch), "extractArticleHTML(read.text)") ||
		!strings.Contains(string(readerPatch), "MORDE_PAGE_ENCODING_V1") ||
		!strings.Contains(string(readerPatch), `import { decodePageText } from "../../../patches/page-encoding.mjs";`) ||
		!strings.Contains(string(readerPatch), `decodePageText(result.bytes, response.headers.get("content-type"))`) {
		readerError = errors.New("built-in search requires the Morde article and encoding patches")
	}
	helperPath := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(scriptPath)))), "patches", "page-date.mjs")
	helper, err := os.ReadFile(helperPath)
	if err != nil || len(helper) > 64<<10 || !strings.Contains(string(helper), "export function extractPageDateMetadata") {
		return nil, errors.New("built-in search page-date helper is unavailable")
	}
	if readerError == nil {
		article, err := os.ReadFile(filepath.Join(filepath.Dir(helperPath), "article-content.mjs"))
		if err != nil || len(article) > 64<<10 || !strings.Contains(string(article), "export function extractArticleHTML") ||
			!strings.Contains(string(article), "MORDE_DATED_NEWS_CONTENT_V1") {
			readerError = errors.New("built-in search article helper is unavailable or outdated")
		} else {
			encoding, err := os.ReadFile(filepath.Join(filepath.Dir(helperPath), "page-encoding.mjs"))
			if err != nil || len(encoding) > 64<<10 || !strings.Contains(string(encoding), "export function decodePageText") {
				readerError = errors.New("built-in search encoding helper is unavailable")
			}
		}
	}
	if readerError == nil && !strings.Contains(string(readerPatch), "MORDE_URL_READ_CONTENT_FAILURE_V1") {
		readerError = errors.New("built-in search requires the Morde unreadable-page patch")
	}
	return &BuiltinSearchClient{nodePath: nodePath, scriptPath: scriptPath, searxngURL: searxngURL,
		concurrency: make(chan struct{}, maxConcurrent), readerError: readerError}, nil
}

func validBuiltinSearxngURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "http" || parsed.Hostname() != "127.0.0.1" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" || parsed.Path != "" || parsed.Port() == "" {
		return false
	}
	port, err := strconv.Atoi(parsed.Port())
	return err == nil && port > 0 && port <= 65535 && parsed.Host == net.JoinHostPort("127.0.0.1", parsed.Port())
}

func (c *BuiltinSearchClient) CallTool(ctx context.Context, name string, arguments json.RawMessage) (result ConnectorToolResult, callErr error) {
	totalStarted := time.Now()
	toolName := builtinSearchTraceToolName(name)
	defer func() {
		status := "ok"
		if callErr != nil || result.IsError {
			status = "failed"
		}
		addBuiltinSearchStageEvent(ctx, toolName, "total", status, totalStarted)
	}()
	if c == nil || ctx == nil || !validBuiltinSearchArguments(name, arguments) {
		return ConnectorToolResult{}, errors.New("built-in search tool call is invalid")
	}
	if err := ctx.Err(); err != nil {
		return ConnectorToolResult{}, err
	}
	if name == "web_url_read" && c.readerError != nil {
		return ConnectorToolResult{}, c.readerError
	}
	callCtx, cancel := context.WithTimeout(ctx, builtinSearchTimeout)
	defer cancel()
	queueStarted := time.Now()
	select {
	case c.concurrency <- struct{}{}:
		defer func() { <-c.concurrency }()
		addBuiltinSearchStageEvent(ctx, toolName, "capacity_wait", "ok", queueStarted)
	case <-callCtx.Done():
		addBuiltinSearchStageEvent(ctx, toolName, "capacity_wait", "failed", queueStarted)
		return ConnectorToolResult{}, callCtx.Err()
	}
	command := exec.CommandContext(callCtx, c.nodePath, c.scriptPath)
	command.Env = []string{
		"PATH=/usr/bin:/bin", "HOME=/nonexistent", "NODE_ENV=production", "SEARXNG_URL=" + c.searxngURL,
		"SEARXNG_LITE_TOOLS=true", "MCP_HTTP_ALLOW_PRIVATE_URLS=false",
		"SEARXNG_TIMEOUT_MS=10000", "FETCH_TIMEOUT_MS=10000", "SEARXNG_MAX_RESULTS=10", "SEARXNG_MAX_RESULT_CHARS=500",
		"URL_READ_MAX_CHARS=24000", "SEARXNG_MAX_RESPONSE_BYTES=1048576", "URL_READ_MAX_CONTENT_LENGTH_BYTES=1048576",
	}
	command.Stderr = io.Discard
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		if command.Process == nil {
			return nil
		}
		return syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
	}
	command.WaitDelay = 2 * time.Second
	client := sdk.NewClient(&sdk.Implementation{Name: "morde-builtin-search", Version: "1"}, &sdk.ClientOptions{})
	connectStarted := time.Now()
	session, err := client.Connect(callCtx, &sdk.CommandTransport{Command: command, TerminateDuration: time.Second}, nil)
	if err != nil {
		addBuiltinSearchStageEvent(ctx, toolName, "mcp_connect", "failed", connectStarted)
		if callCtx.Err() != nil {
			return ConnectorToolResult{}, callCtx.Err()
		}
		return ConnectorToolResult{}, errors.New("built-in search service is unavailable")
	}
	addBuiltinSearchStageEvent(ctx, toolName, "mcp_connect", "ok", connectStarted)
	defer func() { _ = session.Close() }()
	var input map[string]any
	if json.Unmarshal(arguments, &input) != nil {
		return ConnectorToolResult{}, errors.New("built-in search arguments are invalid")
	}
	toolStarted := time.Now()
	remote, err := session.CallTool(callCtx, &sdk.CallToolParams{Name: name, Arguments: input})
	if err != nil || remote == nil {
		addBuiltinSearchStageEvent(ctx, toolName, "upstream_call", "failed", toolStarted)
		if callCtx.Err() != nil {
			return ConnectorToolResult{}, callCtx.Err()
		}
		return ConnectorToolResult{}, errors.New("built-in search returned no confirmed result")
	}
	decoded := decodeConnectorToolResult(remote)
	status := "ok"
	if decoded.IsError {
		status = "failed"
	}
	addBuiltinSearchStageEvent(ctx, toolName, "upstream_call", status, toolStarted)
	return decoded, nil
}

func builtinSearchTraceToolName(name string) string {
	switch name {
	case "searxng_web_search":
		return "morde_web_search"
	case "web_url_read":
		return "morde_web_read"
	default:
		return "morde_web_unknown"
	}
}

func addBuiltinSearchStageEvent(ctx context.Context, toolName, stage, status string, started time.Time) {
	if ctx == nil {
		return
	}
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() {
		return
	}
	span.AddEvent("builtin_web_tool_stage", trace.WithAttributes(
		attribute.String("morde.phase", stage),
		attribute.String("morde.tool_name", toolName),
		attribute.String("morde.status", status),
		attribute.Int64("morde.web.duration_ms", time.Since(started).Milliseconds()),
	))
}

func validBuiltinSearchArguments(name string, arguments json.RawMessage) bool {
	if len(arguments) == 0 || len(arguments) > 4096 || !utf8.Valid(arguments) {
		return false
	}
	var input map[string]json.RawMessage
	if json.Unmarshal(arguments, &input) != nil {
		return false
	}
	key := "query"
	if name == "web_url_read" {
		key = "url"
	} else if name != "searxng_web_search" {
		return false
	}
	if key == "url" {
		if len(input) < 1 || len(input) > 3 {
			return false
		}
		for argument := range input {
			if argument != "url" && argument != "startChar" && argument != "maxLength" {
				return false
			}
		}
		if rawStartChar, ok := input["startChar"]; ok {
			var startChar int
			if json.Unmarshal(rawStartChar, &startChar) != nil || startChar < 0 || startChar > 100000 {
				return false
			}
		}
		if rawMaxLength, ok := input["maxLength"]; ok {
			var maxLength int
			if json.Unmarshal(rawMaxLength, &maxLength) != nil || maxLength < 1 || maxLength > 2400 {
				return false
			}
		}
	} else {
		if len(input) < 1 || len(input) > 4 {
			return false
		}
		for argument := range input {
			if argument != "query" && argument != "time_range" && argument != "categories" && argument != "num_results" {
				return false
			}
		}
		if rawCount, ok := input["num_results"]; ok {
			var count int
			if json.Unmarshal(rawCount, &count) != nil || count < 1 || count > 10 {
				return false
			}
		}
		if rawTimeRange, ok := input["time_range"]; ok {
			var timeRange string
			if json.Unmarshal(rawTimeRange, &timeRange) != nil || (timeRange != "day" && timeRange != "week" && timeRange != "month" && timeRange != "year") {
				return false
			}
		}
		if rawCategories, ok := input["categories"]; ok {
			var categories string
			if json.Unmarshal(rawCategories, &categories) != nil || categories != "news" {
				return false
			}
		}
	}
	var value string
	if json.Unmarshal(input[key], &value) != nil || strings.TrimSpace(value) == "" || len(value) > 2048 || strings.ContainsRune(value, '\x00') {
		return false
	}
	if key == "url" {
		parsed, err := url.Parse(value)
		return err == nil && parsed.Scheme == "https" && parsed.Hostname() != "" &&
			parsed.User == nil && parsed.Fragment == "" && parsed.Opaque == ""
	}
	return len(value) <= 512
}
