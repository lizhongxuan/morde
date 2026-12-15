package app

import (
	"bytes"
	"crypto/sha256"
	"strings"
	"testing"
)

func TestMainAgentCheckpointToolResultRequiresUnambiguousDSHEvent(t *testing.T) {
	raw := `{"header":{"id":"main-session"},"from_seq":4,"events":[{"type":"tool/result","seq":4,"surfaceOp":"append","sourceEventSeqs":[3],"data":{"message":{"role":"tool","toolCallId":"call_1","isError":false,"source":{"kind":"tool","callId":"call_1"},"content":[{"type":"text","text":"confirmed output"}]}}}]}`
	digest := sha256.Sum256([]byte("confirmed output"))
	observed := mainAgentCheckpointToolResults([]byte(raw), "main-session", 4, 4)
	if len(observed) != 1 || observed[0].CallID != "call_1" || observed[0].EventSequence != 4 || !bytes.Equal(observed[0].ResultDigest, digest[:]) {
		t.Fatalf("valid checkpoint evidence = %+v", observed)
	}
	for _, test := range []struct {
		name, page, session string
		from, through       int64
	}{
		{"wrong session", raw, "other-session", 4, 4},
		{"wrong sequence", raw, "main-session", 3, 4},
		{"missing explicit error flag", strings.Replace(raw, `"isError":false,`, "", 1), "main-session", 4, 4},
		{"error event", strings.Replace(raw, `"isError":false`, `"isError":true`, 1), "main-session", 4, 4},
		{"changed call identity", strings.Replace(raw, `"callId":"call_1"`, `"callId":"call_2"`, 1), "main-session", 4, 4},
		{"duplicate output field", strings.Replace(raw, `"text":"confirmed output"`, `"text":"confirmed output","text":"tampered"`, 1), "main-session", 4, 4},
		{"future source event", strings.Replace(raw, `"sourceEventSeqs":[3]`, `"sourceEventSeqs":[4]`, 1), "main-session", 4, 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := mainAgentCheckpointToolResults([]byte(test.page), test.session, test.from, test.through); len(got) != 0 {
				t.Fatalf("invalid checkpoint created evidence: %+v", got)
			}
		})
	}
}
