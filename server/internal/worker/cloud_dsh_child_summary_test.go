package worker

import (
	"strings"
	"testing"
	"unicode/utf16"

	"morde/server/internal/app"
)

func TestCloudDSHChildSummaryUsesOpenClawPersistedSummaryLimit(t *testing.T) {
	overLegacyByteLimit := strings.Repeat("界", 683)
	if summary, truncated := cloudDSHShortChildSummary(overLegacyByteLimit); truncated || summary != overLegacyByteLimit ||
		len(summary) <= legacyChildSummaryCompatibilityBytes || !app.ValidAgentChildSummary(summary) {
		t.Fatalf("new summary above the legacy byte limit was rejected: truncated=%t bytes=%d", truncated, len(summary))
	}

	shortInput := strings.Repeat("界", app.AgentChildSummaryMaxUTF16Units)
	short, truncated := cloudDSHShortChildSummary(shortInput)
	if truncated || short != shortInput || !app.ValidAgentChildSummary(short) {
		t.Fatalf("summary at the 16,000-unit boundary changed: truncated=%t units=%d", truncated, len(utf16.Encode([]rune(short))))
	}

	longInput := strings.Repeat("😀", 9_000)
	long, truncated := cloudDSHShortChildSummary(longInput)
	if !truncated || !strings.Contains(long, "[摘要已截断") || !app.ValidAgentChildSummary(long) ||
		len(utf16.Encode([]rune(long))) > app.AgentChildSummaryMaxUTF16Units {
		t.Fatalf("long summary was not safely capped: truncated=%t bytes=%d units=%d", truncated, len(long), len(utf16.Encode([]rune(long))))
	}
	if cloudDSHChildSummaryMatchesResult(longInput, long, truncated) != true {
		t.Fatal("committed result did not reproduce the stored child summary")
	}
}

func TestCloudDSHChildSummaryMatchesLegacyRowsDuringResultRecovery(t *testing.T) {
	output := strings.Repeat("界", 1_000)
	legacy := cloudDSHLegacyChildSummary(output)
	if !cloudDSHChildSummaryMatchesResult(output, legacy, false) {
		t.Fatal("legacy truncated child summary should remain verifiable against its checkpoint")
	}
}
