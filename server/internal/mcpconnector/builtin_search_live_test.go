package mcpconnector

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuiltinSearchReadsPublicNewsPage(t *testing.T) {
	script := strings.TrimSpace(os.Getenv("CH_TEST_BUILTIN_SEARCH_SCRIPT"))
	url := strings.TrimSpace(os.Getenv("CH_TEST_NEWS_SOURCE_URL"))
	title := strings.TrimSpace(os.Getenv("CH_TEST_NEWS_SOURCE_TITLE"))
	date := strings.TrimSpace(os.Getenv("CH_TEST_NEWS_SOURCE_DATE"))
	body := strings.TrimSpace(os.Getenv("CH_TEST_NEWS_SOURCE_BODY"))
	if script == "" || url == "" || title == "" || date == "" || body == "" {
		t.Skip("set the local search script and public news URL, title, date, and body text for a live page-read check")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	node, err = filepath.Abs(node)
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewBuiltinSearchClient(node, script, "http://127.0.0.1:8189", 1)
	if err != nil {
		t.Fatal(err)
	}
	var pages []string
	for page := 0; page < 5; page++ {
		arguments, err := json.Marshal(map[string]any{"url": url, "startChar": page * 1200, "maxLength": 1200})
		if err != nil {
			t.Fatal(err)
		}
		result, err := client.CallTool(context.Background(), "web_url_read", arguments)
		if err != nil || result.IsError || result.UnsupportedContent {
			t.Fatalf("public news page read failed at character %d: err=%v isError=%t unsupported=%t", page*1200, err, result.IsError, result.UnsupportedContent)
		}
		pages = append(pages, result.Text...)
		text := strings.Join(pages, "\n")
		if strings.Contains(text, title) && strings.Contains(text, date) && strings.Contains(text, body) {
			break
		}
	}
	text := strings.Join(pages, "\n")
	hasTitle, hasDate, hasBody := strings.Contains(text, title), strings.Contains(text, date), strings.Contains(text, body)
	hasReplacementRune := strings.ContainsRune(text, '\uFFFD')
	if !hasTitle || !hasDate || !hasBody || hasReplacementRune {
		t.Fatalf("public news page did not return readable title, date, and body: title=%t date=%t body=%t replacementRune=%t chars=%d",
			hasTitle, hasDate, hasBody, hasReplacementRune, len([]rune(text)))
	}
}
