package worker

import (
	"strconv"
	"testing"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

func TestCloudDSHWebResearchContinuesWhenMoreEvidenceIsNeeded(t *testing.T) {
	history := newCloudDSHCheckpointHistory("session_1")
	for i, query := range []string{"first topic", "second topic"} {
		call := webResearchSearchCheckpoint(int64(i+1), query)
		call.resultSeen, call.status = true, app.AgentToolSucceeded
		history.calls[strconv.Itoa(i+1)] = call
	}
	for i, page := range []string{"a", "b", "c"} {
		call := webResearchReadCheckpoint(int64(i+3), `{"url":"https://example.test/`+page+`"}`)
		call.resultSeen, call.status = true, app.AgentToolSucceeded
		history.calls[page] = call
	}
	history.calls["new_search"] = webResearchSearchCheckpoint(6, "third topic")
	if denial := cloudDSHWebResearchToolDenial(history, "new_search", cloudDSHWebResearchSearchToolName, []byte(`{"query":"third topic"}`), false); denial != "" {
		t.Fatalf("new discovery was denied: %s", denial)
	}
	history.calls["new_read"] = webResearchReadCheckpoint(7, `{"url":"https://example.test/d"}`)
	if denial := cloudDSHWebResearchToolDenial(history, "new_read", cloudDSHWebResearchReadToolName, []byte(`{"url":"https://example.test/d"}`), false); denial != "" {
		t.Fatalf("new source was denied: %s", denial)
	}
}

func TestCloudDSHWebResearchToolDenialKeepsDuplicateAndRecoveryProtection(t *testing.T) {
	t.Run("blocks duplicate normalized search or unresolved read", func(t *testing.T) {
		history := newCloudDSHCheckpointHistory("session_1")
		history.calls["search_1"] = webResearchSearchCheckpoint(1, "Today   Technology News")
		history.calls["search_2"] = webResearchSearchCheckpoint(2, " today technology news ")
		if denial := cloudDSHWebResearchToolDenial(history, "search_2", cloudDSHWebResearchSearchToolName,
			[]byte(`{"query":" today technology news "}`), false); denial == "" {
			t.Fatal("an unresolved normalized search must not be repeated")
		}
		history.calls["search_1"].resultSeen, history.calls["search_1"].status = true, app.AgentToolSucceeded
		if denial := cloudDSHWebResearchToolDenial(history, "search_2", cloudDSHWebResearchSearchToolName,
			[]byte(`{"query":" today technology news "}`), false); denial == "" {
			t.Fatal("a successful normalized search must not be repeated")
		}
		reads := newCloudDSHCheckpointHistory("session_2")
		reads.calls["first"] = webResearchReadCheckpoint(1, `{"url":"https://example.test/a"}`)
		reads.calls["same"] = webResearchReadCheckpoint(2, `{"url":"https://example.test/a#part"}`)
		if denial := cloudDSHWebResearchToolDenial(reads, "same", cloudDSHWebResearchReadToolName,
			[]byte(`{"url":"https://example.test/a#part"}`), false); denial == "" {
			t.Fatal("an unresolved URL window must not be repeated")
		}
	})
	t.Run("allows retry of a confirmed failed call", func(t *testing.T) {
		history := newCloudDSHCheckpointHistory("session_1")
		history.calls["failed"] = webResearchSearchCheckpoint(1, "same query")
		history.calls["failed"].resultSeen, history.calls["failed"].status = true, app.AgentToolFailed
		history.calls["retry"] = webResearchSearchCheckpoint(2, "same query")
		if denial := cloudDSHWebResearchToolDenial(history, "retry", cloudDSHWebResearchSearchToolName,
			[]byte(`{"query":"same query"}`), false); denial != "" {
			t.Fatalf("confirmed failure should permit a retry: %s", denial)
		}
	})
	t.Run("bounds identical failed retries and repeated guard denials", func(t *testing.T) {
		history := newCloudDSHCheckpointHistory("session_1")
		history.calls["failed"] = webResearchReadCheckpoint(1, `{"url":"https://example.test/article"}`)
		history.calls["failed"].resultSeen, history.calls["failed"].status = true, app.AgentToolFailed
		history.calls["retry"] = webResearchReadCheckpoint(2, `{"url":"https://example.test/article"}`)
		history.calls["retry"].resultSeen, history.calls["retry"].status = true, app.AgentToolFailed
		history.calls["repeat"] = webResearchReadCheckpoint(3, `{"url":"https://example.test/article"}`)
		if denial := cloudDSHWebResearchToolDenial(history, "repeat", cloudDSHWebResearchReadToolName,
			[]byte(`{"url":"https://example.test/article"}`), false); denial == "" {
			t.Fatal("a second retry after two confirmed failures must be denied")
		}
		history.calls["repeat"].resultSeen, history.calls["repeat"].resultGuardDenied = true, true
		history.calls["repeat"].resultText = "Error: web_research guard: duplicate read"
		history.calls["again"] = webResearchReadCheckpoint(4, `{"url":"https://example.test/article"}`)
		if denial := cloudDSHWebResearchToolDenial(history, "again", cloudDSHWebResearchReadToolName,
			[]byte(`{"url":"https://example.test/article"}`), false); denial == "" {
			t.Fatal("a prior guard denial must not be retried indefinitely")
		}
	})
	t.Run("fails closed on malformed history and matches recovery identity", func(t *testing.T) {
		history := newCloudDSHCheckpointHistory("session_1")
		history.calls["bad_history"] = &cloudDSHToolCall{name: cloudDSHWebResearchSearchToolName,
			arguments: []byte(`not-json`), callSeq: 1, callSeen: true}
		history.calls["search_new"] = webResearchSearchCheckpoint(2, "new query")
		if denial := cloudDSHWebResearchToolDenial(history, "search_new", cloudDSHWebResearchSearchToolName,
			[]byte(`{"query":"new query"}`), false); denial == "" {
			t.Fatal("malformed checkpoint history must fail closed")
		}
		if denial := cloudDSHWebResearchToolDenial(history, "bad_history", cloudDSHWebResearchSearchToolName,
			[]byte(`not-json`), true); denial != "" {
			t.Fatalf("same recovery identity must reach reconciliation: %s", denial)
		}
		if denial := cloudDSHWebResearchToolDenial(history, "missing_call", cloudDSHWebResearchSearchToolName,
			[]byte(`{"query":"new query"}`), true); denial == "" {
			t.Fatal("unmatched recovery identity must be denied")
		}
	})
}

func TestCloudDSHWebResearchProfileIsPersistedAndRevisionScoped(t *testing.T) {
	value := task.Task{ConversationContext: &task.ConversationContext{AgentToolProfile: task.AgentToolProfileWebResearch}}
	if !cloudDSHWebResearchProfileActive(value) {
		t.Fatal("initial persisted web_research profile was not active")
	}
	revision := int64(1)
	value.CurrentRevision = &revision
	if cloudDSHWebResearchProfileActive(value) {
		t.Fatal("profile must not constrain a later user revision")
	}
	value.CurrentRevision = nil
	value.ConversationContext.AgentToolProfile = ""
	if cloudDSHWebResearchProfileActive(value) {
		t.Fatal("ordinary Task must not inherit the web research guard")
	}
}

func webResearchSearchCheckpoint(sequence int64, query string) *cloudDSHToolCall {
	return &cloudDSHToolCall{name: cloudDSHWebResearchSearchToolName,
		arguments: []byte(`{"query":"` + query + `"}`), callSeq: sequence, callSeen: true}
}

func webResearchReadCheckpoint(sequence int64, arguments string) *cloudDSHToolCall {
	return &cloudDSHToolCall{name: cloudDSHWebResearchReadToolName,
		arguments: []byte(arguments), callSeq: sequence, callSeen: true}
}
