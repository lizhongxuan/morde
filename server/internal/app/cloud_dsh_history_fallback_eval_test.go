package app

import (
	"strings"
	"testing"
)

const (
	historyFallbackMaxCandidates = 20
	historyFallbackMaxLexical    = 2
	historyFallbackMinLead       = 4
)

// The fallback offers at most one promotion. It leaves empty, large, ambiguous
// or already strong result sets untouched. Weak lexical evidence is not itself
// grounds to promote; we require two concepts OR one concept with at least two
// whole Latin-word anchors (overlapping Han bigrams cannot satisfy that route).
// The boolean reports an intervention; false means "use lexical unchanged."
func historyFallbackEvalWinner(query string, candidates []string) (int, bool) {
	trimmed := strings.ToLower(strings.TrimSpace(query))
	if trimmed == "" || len(trimmed) > historyConservativeMaxQueryBytes || len(candidates) > historyFallbackMaxCandidates {
		return -1, false
	}
	for _, content := range candidates {
		if len(content) > historyConservativeMaxContentBytes ||
			strings.Contains(strings.ToLower(content), trimmed) ||
			cloudDSHHistoryMatchScore(query, content) > historyFallbackMaxLexical {
			return -1, false
		}
	}
	best, runner, winner := 0, 0, -1
	for i, content := range candidates {
		ev := historyConservativeMeasureEvidence(query, content)
		if ev.concepts == 0 || (ev.concepts < 2 && ev.latinAnchors < 2) {
			continue
		}
		score := 12*ev.concepts + 2*min(ev.anchors, 4)
		switch {
		case score > best:
			best, runner, winner = score, best, i
		case score > runner:
			runner = score
		}
	}
	if best-runner < historyFallbackMinLead {
		return -1, false
	}
	return winner, true
}

func TestCloudDSHHistoryFallbackEvalThresholds(t *testing.T) {
	for _, fixture := range []struct {
		name, query string
		candidates  []string
		winner      int
	}{
		{name: "two concepts", query: "notify before deadline", candidates: []string{"send a heads up before the due date", "send an alert"}, winner: 0},
		{name: "one concept and two anchors", query: "verify plumbing permit", candidates: []string{"double check the plumbing permit", "the plumbing fixtures arrived"}, winner: 0},
		{name: "one concept and one anchor", query: "verify plumbing permit", candidates: []string{"double check the permit"}, winner: -1},
		{name: "overlapping Han bigrams are not independent", query: "核验交通卡", candidates: []string{"复核交通卡"}, winner: -1},
		{name: "exact hit overrides expansion", query: "billing 核验", candidates: []string{"发票复核", "billing 核验入口"}, winner: -1},
		{name: "strong lexical hit blocks rescue", query: "verify orange plumbing permit", candidates: []string{"double check plumbing permit", "The orange plumbing permit arrived."}, winner: -1},
		{name: "tie means abstain", query: "billing 核验", candidates: []string{"发票复核", "复核账单"}, winner: -1},
		{name: "near tie means abstain", query: "billing 核验 violet", candidates: []string{"violet 发票复核", "复核账单"}, winner: -1},
		{name: "over budget means abstain", query: "billing 核验", candidates: make([]string, historyFallbackMaxCandidates+1), winner: -1},
		{name: "large input is not partly ranked", query: "billing 核验", candidates: []string{"发票复核", strings.Repeat("x", historyConservativeMaxContentBytes+1)}, winner: -1},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			winner, promoted := historyFallbackEvalWinner(fixture.query, fixture.candidates)
			if winner != fixture.winner || promoted != (fixture.winner >= 0) {
				t.Errorf("winner=%d promoted=%t want winner=%d", winner, promoted, fixture.winner)
			}
		})
	}
}

func TestCloudDSHHistoryFallbackEval(t *testing.T) {
	for _, suite := range []struct {
		name  string
		cases []historyHybridEvalCase
	}{
		{"previous", historyHybridEvalCases},
		{"independent", historyConservativeIndependentCases},
		{"additional-negatives", historyFallbackIndependentNegatives},
	} {
		t.Run(suite.name, func(t *testing.T) {
			type counts struct{ total, lexical, fallback int }
			results := make(map[string]counts)
			promotions, correctPromotions := 0, 0
			for _, fixture := range suite.cases {
				baseline := historyHybridEvalStrictHit(fixture, cloudDSHHistoryMatchScore)
				correct := baseline
				if winner, promoted := historyFallbackEvalWinner(fixture.query, fixture.candidates); promoted {
					promotions++
					correct = fixture.relevant >= 0 && winner == fixture.relevant
					if correct {
						correctPromotions++
					}
					if fixture.relevant < 0 {
						t.Errorf("fallback promoted an unanswerable query: %s", fixture.name)
					}
					t.Logf("promotion %s: correct=%t", fixture.name, correct)
				}
				result := results[fixture.kind]
				result.total++
				if baseline {
					result.lexical++
				}
				if correct {
					result.fallback++
				}
				results[fixture.kind] = result
			}
			for _, kind := range []string{"exact", "paraphrase", "no-answer"} {
				result := results[kind]
				if result.total > 0 {
					t.Logf("%s: lexical=%d/%d fallback=%d/%d", kind, result.lexical, result.total, result.fallback, result.total)
				}
			}
			t.Logf("promotions correct=%d/%d", correctPromotions, promotions)
		})
	}
}
