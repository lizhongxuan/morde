package app

import (
	"slices"
	"strings"
	"testing"
	"unicode"
)

// Test-only dictionary, deliberately small and frozen separately from the
// evaluation fixtures. This simulates local query expansion, not embeddings.
// Neither the package's runtime nor the history broker calls this scorer.
var historyHybridEvalConcepts = [][]string{
	{"轮值", "值班", "rota", "on call", "duty roster"},
	{"disaster recovery", "restore", "backup", "恢复", "备份"},
	{"return itinerary", "trip home", "return journey", "返程"},
	{"invoice", "billing", "账单", "发票"},
	{"retention", "keep logs", "保留期限", "留存"},
	{"cancel", "abort", "停止", "取消"},
	{"notify", "alert", "heads up", "提醒", "通知"},
	{"deadline", "due date", "最后期限", "截止"},
	{"verify", "double check", "核验", "复核"},
}

func historyHybridEvalNormalize(input string) string {
	text := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return ' '
	}, input)
	return " " + strings.Join(strings.Fields(text), " ") + " "
}

func historyHybridEvalMentions(normalized, alias string) bool {
	if strings.IndexFunc(alias, func(r rune) bool { return unicode.Is(unicode.Han, r) }) >= 0 {
		return strings.Contains(normalized, alias)
	}
	return strings.Contains(normalized, historyHybridEvalNormalize(alias))
}

func historyHybridEvalScore(query, content string) int {
	lexical := cloudDSHHistoryMatchScore(query, content)
	// Preserve literal-query priority, even where synonym expansion finds an
	// apparently stronger candidate. This also limits gains on hard negatives.
	if trimmed := strings.TrimSpace(strings.ToLower(query)); trimmed != "" && strings.Contains(strings.ToLower(content), trimmed) {
		return 1000 + lexical
	}
	q, c := historyHybridEvalNormalize(query), historyHybridEvalNormalize(content)
	shared := 0
	for _, concept := range historyHybridEvalConcepts {
		queryHas := slices.ContainsFunc(concept, func(alias string) bool { return historyHybridEvalMentions(q, alias) })
		contentHas := slices.ContainsFunc(concept, func(alias string) bool { return historyHybridEvalMentions(c, alias) })
		if queryHas && contentHas {
			shared++
		}
	}
	return lexical + 3*shared
}

type historyHybridEvalCase struct {
	name       string
	kind       string
	query      string
	candidates []string
	relevant   int // -1 denotes no correct candidate.
}

// Synthetic held-out scenarios relative to the original seven-case benchmark.
// These were authored in the same change as the candidate: they are not a blind
// independent holdout, and dictionary coverage is intentionally mixed. All
// candidates model an already-authorized, in-scope history. Broker permissions,
// windowing, pagination, snippets and source proofs are outside this comparison.
var historyHybridEvalCases = []historyHybridEvalCase{
	{name: "exact-config", kind: "exact", query: "batch_v17", candidates: []string{"The runner label is batch_v71.", "The runner label is batch_v17.", "Verify the runner label first."}, relevant: 1},
	{name: "exact-error", kind: "exact", query: "PRX-803", candidates: []string{"PRX-803 means the response missed the cache.", "The PRX-830 alert indicates a timeout.", "We saw error PX-803 in an old build."}, relevant: 0},
	{name: "exact-zh", kind: "exact", query: "雪松样品", candidates: []string{"对照松木样品放到二号柜。", "雪松样品放到一号柜。", "样品需要复核。"}, relevant: 1},
	{name: "exact-mixed", kind: "exact", query: "Atlas 截止", candidates: []string{"Orion 截止是周一。", "Atlas 发票已经核验。", "Atlas 截止是周四。"}, relevant: 2},
	{name: "covered-en-deadline", kind: "paraphrase", query: "deadline for permit", candidates: []string{"The permit board is in the hallway.", "The due date for the parking permit is Thursday.", "The billing dashboard deadline icon is purple."}, relevant: 1},
	{name: "covered-zh-alert", kind: "paraphrase", query: "提醒文件副本", candidates: []string{"文件副本有四份。", "复制完成后应发通知。", "出门提醒便签放在门边。"}, relevant: 1},
	{name: "covered-mixed-rota", kind: "paraphrase", query: "rota 周末安排", candidates: []string{"排班海报用 rota 字体。", "周六由小林值班，周日由小孟值班。", "周末展览改在大厅。"}, relevant: 1},
	{name: "covered-mixed-invoice", kind: "paraphrase", query: "billing 核验", candidates: []string{"这张发票由财务复核。", "The billing screen has a new background.", "核验样品后放回柜子。"}, relevant: 0},
	{name: "uncovered-en", kind: "paraphrase", query: "reserve a quiet booth", candidates: []string{"The library set aside a private study carrel for us.", "The quiet booth signage was reprinted.", "Take the stairs to the second floor."}, relevant: 0},
	{name: "uncovered-zh", kind: "paraphrase", query: "会议改成远程", candidates: []string{"这次不用到场，大家在视频里碰头。", "会议室的远程空调开关坏了。", "请把白板移到窗口。"}, relevant: 0},
	{name: "ambiguous-cancel", kind: "paraphrase", query: "abort deployment", candidates: []string{"The deployment dashboard has a Cancel filter.", "Stop the rollout before traffic moves.", "The branch name has changed."}, relevant: 1},
	{name: "two-concepts", kind: "paraphrase", query: "notify before deadline", candidates: []string{"Please send a heads up ahead of the due date.", "The deadline badge contains a clock.", "The alert preview is empty."}, relevant: 0},
	{name: "no-answer-empty-overlap", kind: "no-answer", query: "badge expiration", candidates: []string{"The library opens at eight.", "Please wash the coffee cups.", "蓝莓放冰箱。"}, relevant: -1},
	{name: "no-answer-shared-concept", kind: "no-answer", query: "cancel taxi", candidates: []string{"Cancel the slide animation after the demo.", "The hotel is five blocks away.", "The train arrives at noon."}, relevant: -1},
	{name: "no-answer-ambiguous", kind: "no-answer", query: "retention for chat uploads", candidates: []string{"The retention rate for subscribers rose this month.", "The chat sidebar uses a light theme.", "The upload wizard was redesigned."}, relevant: -1},
	{name: "no-answer-expansion-only", kind: "no-answer", query: "通知门票", candidates: []string{"请提醒同事关灯。", "过桥后往右转。", "周六有小雨。"}, relevant: -1},
}

func historyHybridEvalStrictHit(fixture historyHybridEvalCase, score func(string, string) int) bool {
	best, winner := 0, -1
	unique := false
	for index, candidate := range fixture.candidates {
		value := score(fixture.query, candidate)
		switch {
		case value > best:
			best, winner, unique = value, index, true
		case value > 0 && value == best:
			unique = false
		}
	}
	if fixture.relevant < 0 {
		// Production can return multiple candidates; a tie with positive
		// scores is still a false positive on an unanswerable query.
		return best == 0
	}
	return unique && winner == fixture.relevant
}

func TestCloudDSHHistoryHybridEvalHoldout(t *testing.T) {
	type counts struct{ total, baseline, hybrid int }
	results := make(map[string]counts)
	for _, fixture := range historyHybridEvalCases {
		baseline := historyHybridEvalStrictHit(fixture, cloudDSHHistoryMatchScore)
		hybrid := historyHybridEvalStrictHit(fixture, historyHybridEvalScore)
		result := results[fixture.kind]
		result.total++
		if baseline {
			result.baseline++
		}
		if hybrid {
			result.hybrid++
		}
		results[fixture.kind] = result
		if fixture.kind == "exact" && baseline && !hybrid {
			t.Errorf("%s regressed exact retrieval", fixture.name)
		}
		t.Logf("%s: baseline=%t hybrid=%t", fixture.name, baseline, hybrid)
	}
	for _, kind := range []string{"exact", "paraphrase", "no-answer"} {
		result := results[kind]
		t.Logf("%s: lexical=%d/%d hybrid=%d/%d", kind, result.baseline, result.total, result.hybrid, result.total)
	}
}
