package worker

import (
	"bytes"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/text/unicode/norm"

	"morde/server/internal/app"
	"morde/server/internal/domain/task"
)

const cloudDSHWebResearchBudgetFeedback = "This request is invalid, already settled, or still unresolved. Do not repeat it; use recorded evidence or pursue a different authorized source when it can resolve a material gap."
const cloudDSHWebResearchMaxFailedRetries = 1

func cloudDSHWebResearchProfileActive(value task.Task) bool {
	return value.ConversationContext != nil && initialCloudDSHTaskRevision(value) &&
		value.ConversationContext.AgentToolProfile.IsWebResearch()
}

func cloudDSHWebResearchPriorBlocksDuplicate(call *cloudDSHToolCall) bool {
	if call == nil || call.resultGuardDenied {
		return false
	}
	if !call.resultSeen || call.resultUnknown || call.status == "" {
		return true
	}
	return call.status == app.AgentToolSucceeded
}

// cloudDSHWebResearchToolDenial is an authoritative Worker-side dispatch
// fence. It uses the DSH checkpoint history because that history is persisted
// before the Runtime emits a tool_call frame, so duplicate detection survives
// restart and includes calls whose operation result is not yet known.
// A matching recovery call is exempt from duplicate checks: it reconciles the
// original call identity and cannot create a second dispatch.
func cloudDSHWebResearchToolDenial(history *cloudDSHCheckpointHistory, currentCallID, toolName string,
	arguments []byte, recovering bool) string {
	if toolName != cloudDSHWebResearchSearchToolName && toolName != cloudDSHWebResearchReadToolName {
		return ""
	}
	if history == nil || currentCallID == "" {
		return cloudDSHWebResearchBudgetFeedback
	}
	currentCall := history.calls[currentCallID]
	if currentCall == nil || !currentCall.callSeen || currentCall.name != toolName || currentCall.callSeq < 1 {
		return cloudDSHWebResearchBudgetFeedback
	}
	if recovering {
		if bytes.Equal(currentCall.arguments, arguments) {
			return ""
		}
		return cloudDSHWebResearchBudgetFeedback
	}

	currentSignature, _, ok := cloudDSHWebResearchCallSignature(toolName, arguments)
	if !ok {
		return cloudDSHWebResearchBudgetFeedback
	}

	failedAttempts := 0
	for callID, call := range history.calls {
		if callID == currentCallID || call == nil || !call.callSeen || call.callSeq >= currentCall.callSeq {
			continue
		}
		if call.name != cloudDSHWebResearchSearchToolName && call.name != cloudDSHWebResearchReadToolName {
			continue
		}
		prior, _, valid := cloudDSHWebResearchCallSignature(call.name, call.arguments)
		if !valid {
			return cloudDSHWebResearchBudgetFeedback
		}
		if call.name != toolName || prior != currentSignature {
			continue
		}
		if call.resultGuardDenied || cloudDSHWebResearchPriorBlocksDuplicate(call) {
			return cloudDSHWebResearchBudgetFeedback
		}
		if call.resultSeen && call.status == app.AgentToolFailed {
			failedAttempts++
			if failedAttempts > cloudDSHWebResearchMaxFailedRetries {
				return cloudDSHWebResearchBudgetFeedback
			}
		}
	}
	return ""
}

func cloudDSHWebResearchCallSignature(toolName string, arguments []byte) (signature, pageURL string, ok bool) {
	if !json.Valid(arguments) {
		return "", "", false
	}
	switch toolName {
	case cloudDSHWebResearchSearchToolName:
		var values struct {
			Query         string `json:"query"`
			Category      string `json:"category"`
			TimeRange     string `json:"time_range"`
			LookupPurpose string `json:"lookup_purpose"`
		}
		decoder := json.NewDecoder(bytes.NewReader(arguments))
		if decoder.Decode(&values) != nil || strings.TrimSpace(values.Query) == "" {
			return "", "", false
		}
		query := strings.Join(strings.Fields(strings.ToLower(norm.NFKC.String(values.Query))), " ")
		encoded, err := json.Marshal([]string{query, values.Category, values.TimeRange, values.LookupPurpose})
		if err != nil {
			return "", "", false
		}
		return string(encoded), "", true
	case cloudDSHWebResearchReadToolName:
		var values struct {
			URL       string `json:"url"`
			StartChar *int   `json:"start_char"`
		}
		decoder := json.NewDecoder(bytes.NewReader(arguments))
		if decoder.Decode(&values) != nil || strings.TrimSpace(values.URL) == "" {
			return "", "", false
		}
		parsed, err := url.Parse(strings.TrimSpace(values.URL))
		if err != nil || strings.ToLower(parsed.Scheme) != "https" || parsed.Hostname() == "" || parsed.User != nil {
			return "", "", false
		}
		parsed.Scheme = "https"
		parsed.Host = strings.ToLower(parsed.Host)
		parsed.Fragment = ""
		canonicalURL := parsed.String()
		start := 0
		if values.StartChar != nil {
			start = *values.StartChar
		}
		if start < 0 {
			return "", "", false
		}
		return canonicalURL + "\x00" + strconv.Itoa(start), canonicalURL, true
	default:
		return "", "", false
	}
}
