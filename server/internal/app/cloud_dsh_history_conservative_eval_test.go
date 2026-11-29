package app

import (
	"slices"
	"strings"
	"testing"
)

const (
	historyConservativeMaxQueryBytes   = 256
	historyConservativeMaxContentBytes = 8 * 1024
	historyConservativeExpansionBoost  = 40 // greater than maximal baseline lexical score (34)
	historyConservativeLiteralBoost    = 1000
)

// The candidate only boosts documents with two distinct pieces of evidence:
// two different concept rewrites, or a single rewrite independently anchored
// by a non-alias search term. Without corroboration it returns the lexical
// score unchanged. This function is test-only and does not retrieve anything.
func historyConservativeEvalScore(query, content string) int {
	base := cloudDSHHistoryMatchScore(query, content)
	trimmed := strings.ToLower(strings.TrimSpace(query))
	if trimmed == "" || len(trimmed) > historyConservativeMaxQueryBytes || len(content) > historyConservativeMaxContentBytes {
		return base
	}
	if strings.Contains(strings.ToLower(content), trimmed) {
		return historyConservativeLiteralBoost + base
	}

	evidence := historyConservativeMeasureEvidence(trimmed, content)
	if evidence.concepts == 0 || (evidence.concepts < 2 && evidence.anchors == 0) {
		return base
	}
	// If several candidates qualify, prefer the one supporting more concept
	// rewrites, then independently grounded terms, then ordinary text overlap.
	return historyConservativeExpansionBoost + 12*evidence.concepts + min(evidence.anchors, 4)*2 + min(base, 4)
}

type historyConservativeEvidence struct {
	concepts, anchors, latinAnchors int
}

func historyConservativeMeasureEvidence(query, content string) historyConservativeEvidence {
	normalizedQuery, normalizedContent := historyHybridEvalNormalize(query), historyHybridEvalNormalize(content)
	remainder := normalizedQuery
	corroboratedConcepts := 0
	for _, concept := range historyHybridEvalConcepts {
		present := func(alias string) bool { return historyHybridEvalMentions(normalizedQuery, alias) }
		if !slices.ContainsFunc(concept, present) {
			continue
		}
		// Remove every query alias from anchor consideration even when this
		// concept is not supported in the candidate document.
		for _, alias := range concept {
			if present(alias) {
				remainder = historyConservativeRemoveAlias(remainder, alias)
			}
		}
		// A repeated query alias is lexical evidence, not a rewrite. Count
		// at most one alternate form per concept.
		if slices.ContainsFunc(concept, func(alias string) bool {
			return !present(alias) && historyHybridEvalMentions(normalizedContent, alias)
		}) {
			corroboratedConcepts++
		}
	}
	if corroboratedConcepts == 0 {
		return historyConservativeEvidence{}
	}
	evidence := historyConservativeEvidence{concepts: corroboratedConcepts}
	for _, term := range cloudDSHHistoryQueryTerms(remainder) {
		if !historyConservativeGenericTerm(term) && historyHybridEvalMentions(normalizedContent, term) {
			evidence.anchors++
			if strings.IndexFunc(term, func(r rune) bool { return r > 127 }) == -1 {
				evidence.latinAnchors++
			}
		}
	}
	return evidence
}

func historyConservativeRemoveAlias(normalized, alias string) string {
	pattern := historyHybridEvalNormalize(alias)
	for strings.Contains(normalized, pattern) {
		normalized = strings.ReplaceAll(normalized, pattern, " ")
	}
	// A Han phrase can abut the remaining words (e.g. 发票核验).
	for _, r := range alias {
		if r > 127 {
			return strings.ReplaceAll(normalized, alias, " ")
		}
	}
	return normalized
}

func historyConservativeGenericTerm(term string) bool {
	switch term {
	case "about", "after", "and", "before", "details", "did", "for", "how", "our", "please", "remember", "should",
		"this", "when", "where", "which", "why", "would", "you", "your", "一下", "之前", "以后", "之后", "以前",
		"关于", "告诉", "怎么", "怎样", "是否", "有没有", "请问", "需要", "安排":
		return true
	default:
		return false
	}
}

func TestCloudDSHHistoryConservativeEval(t *testing.T) {
	for _, suite := range []struct {
		name  string
		cases []historyHybridEvalCase
	}{
		{"previous", historyHybridEvalCases},
		{"independent", historyConservativeIndependentCases},
	} {
		t.Run(suite.name, func(t *testing.T) {
			type counts struct{ total, baseline, candidate int }
			results := make(map[string]counts)
			for _, fixture := range suite.cases {
				baseline := historyHybridEvalStrictHit(fixture, cloudDSHHistoryMatchScore)
				candidate := historyHybridEvalStrictHit(fixture, historyConservativeEvalScore)
				result := results[fixture.kind]
				result.total++
				if baseline {
					result.baseline++
				}
				if candidate {
					result.candidate++
				}
				results[fixture.kind] = result
				if (fixture.kind == "exact" || fixture.kind == "no-answer") && baseline && !candidate {
					t.Errorf("candidate regressed the baseline on %s", fixture.name)
				}
				t.Logf("%s: baseline=%t candidate=%t", fixture.name, baseline, candidate)
			}
			if paraphrases := results["paraphrase"]; paraphrases.candidate <= paraphrases.baseline {
				t.Error("candidate did not improve over the baseline on paraphrases")
			}
			for _, kind := range []string{"exact", "paraphrase", "no-answer"} {
				result := results[kind]
				t.Logf("%s: baseline=%d/%d candidate=%d/%d", kind, result.baseline, result.total, result.candidate, result.total)
			}
		})
	}
}

func TestCloudDSHHistoryConservativeEvalBoundaries(t *testing.T) {
	for _, trial := range []struct{ query, content string }{
		{strings.Repeat("x", historyConservativeMaxQueryBytes) + "billing 核验", "发票复核"},
		{"billing 核验", strings.Repeat("x", historyConservativeMaxContentBytes) + "发票复核"},
		{"通知门票", "请提醒同事关灯。"}, // one concept without an anchor
		{"notify before deadline", "Please send a notification before any design starts."},
	} {
		if base, candidate := cloudDSHHistoryMatchScore(trial.query, trial.content), historyConservativeEvalScore(trial.query, trial.content); base != candidate {
			t.Errorf("candidate scored beyond lexical without bounded corroboration: baseline=%d candidate=%d", base, candidate)
		}
	}
}
