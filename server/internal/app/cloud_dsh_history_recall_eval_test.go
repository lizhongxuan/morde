package app

import "testing"

type historyRecallEvalCase struct {
	name       string
	query      string
	relevant   string
	distractor string
	lexical    bool
}

// Synthetic inputs only. This evaluates the current lexical scorer, not the
// retrieval permissions or the model's ability to rewrite a search query.
var historyRecallEvalCases = []historyRecallEvalCase{
	{"exact-config-key", "max_open_files", "Set max_open_files to 512 on the test runner.", "Set max_buffer_size to 512 on the test runner.", true},
	{"exact-error-id", "E417", "The sample E417 error means that the sample manifest expired.", "The sample E418 error means that the sample mask expired.", true},
	{"exact-zh", "茶叶产地", "我们记录了茶叶产地和批次。", "我们记录了咖啡产地和批次。", true},
	{"paraphrase-zh", "轮值怎么排", "每周五更换值班人。", "把轮值排版调整成竖向。", false},
	{"paraphrase-en", "disaster recovery", "Restore the application from its backup after an outage.", "The disaster recovery tabletop card uses teal ink.", false},
	{"paraphrase-en-no-distractor-match", "readable return itinerary", "Make the trip home easy for a new traveler to follow.", "The weather station emits hourly records.", false},
	{"mixed-cjk-exact-product", "Morde 端侧显示", "Morde 端侧显示必须与会话一致。", "Morde 工具缓存只在当前任务可用。", true},
}

// TestCloudDSHHistoryRecallEvalBaseline is an offline baseline, not a gate for
// current semantic quality. A subsequent ranker should beat these cases without
// regressing exact identifiers. End-to-end privacy and source correctness
// remain covered by the separate history broker tests.
func TestCloudDSHHistoryRecallEvalBaseline(t *testing.T) {
	hits := map[bool]int{}
	totals := map[bool]int{}
	for _, example := range historyRecallEvalCases {
		relevant := cloudDSHHistoryMatchScore(example.query, example.relevant)
		distractor := cloudDSHHistoryMatchScore(example.query, example.distractor)
		// A lexical hit must outrank the distractor; zero scores and ties are
		// not successes. This avoids awarding credit based on fixture ordering.
		topHit := relevant > 0 && relevant > distractor
		totals[example.lexical]++
		if topHit {
			hits[example.lexical]++
		}
		t.Logf("%s: relevant=%d distractor=%d strict_hit_at_1=%t", example.name, relevant, distractor, topHit)
		if example.lexical && !topHit {
			t.Errorf("%s exact-identifier/text fixture regressed", example.name)
		}
	}
	t.Logf("lexical strict hits@1 %d/%d; paraphrase strict hits@1 %d/%d",
		hits[true], totals[true], hits[false], totals[false])
}

var historyRecallEvalScoreSink int

func BenchmarkCloudDSHHistoryRecallEvalBaseline(b *testing.B) {
	for _, fixture := range historyRecallEvalCases {
		b.Run(fixture.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				historyRecallEvalScoreSink = cloudDSHHistoryMatchScore(fixture.query, fixture.relevant) +
					cloudDSHHistoryMatchScore(fixture.query, fixture.distractor)
			}
		})
	}
}
