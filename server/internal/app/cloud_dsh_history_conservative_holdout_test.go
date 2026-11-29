package app

// These synthetic examples were independently authored without running the
// candidate ranker. Candidates represent already-authorized visible messages;
// the fixture does not model authority, recency, or message-role differences.
var historyConservativeIndependentCases = []historyHybridEvalCase{
	{
		name: "independent-exact-en-key", kind: "exact", query: "render_cache_ttl",
		candidates: []string{"Set render_cache_ttl to ten minutes for the staging preview.", "Set render_cache_size to sixteen for the staging preview.", "Set image_cache_ttl to one hour for releases."}, relevant: 0,
	},
	{
		name: "independent-exact-en-code", kind: "exact", query: "PX-419",
		candidates: []string{"PX-491 means the card slot is empty.", "PX-419 indicates a stale session token in the sample app.", "PX-41 is a grouping prefix."}, relevant: 1,
	},
	{
		name: "independent-exact-zh", kind: "exact", query: "铝箔标签",
		candidates: []string{"塑料标签放在干燥柜。", "铝箔包装袋应避光保存。", "铝箔标签只贴在冷藏盒侧面。"}, relevant: 2,
	},
	{
		name: "independent-exact-mixed", kind: "exact", query: "Quasar 交接",
		candidates: []string{"Quasar 交接定在星期二。", "Nova 的交接邮件在草稿箱。", "Quasar 的技术文档还未更新。"}, relevant: 0,
	},
	{
		name: "independent-exact-short-label", kind: "exact", query: "Q7",
		candidates: []string{"Check slot Q8 before inserting the disk.", "Slot Q7 contains the spare drive.", "The spare drive is not in slot P7."}, relevant: 1,
	},
	{
		name: "independent-exact-zh-short", kind: "exact", query: "旧账",
		candidates: []string{"新账每周核对一次。", "旧表存放在抽屉里。", "旧账收在蓝色档案盒。"}, relevant: 2,
	},
	{
		name: "independent-paraphrase-en-office", kind: "paraphrase", query: "who is on call for the aquarium",
		candidates: []string{"Leah is on the aquarium duty roster this weekend.", "The aquarium front desk opens at nine.", "Who is on call for the greenhouse?"}, relevant: 0,
	},
	{
		name: "independent-paraphrase-en-permit", kind: "paraphrase", query: "deadline for the mural permit",
		candidates: []string{"The autumn fundraiser deadline moved to June.", "The mural permit due date is Friday at noon.", "The mural permit number is in a folder."}, relevant: 1,
	},
	{
		name: "independent-paraphrase-en-alert", kind: "paraphrase", query: "alert me when the kiln cools",
		candidates: []string{"The room temperature alert was a drill.", "The kiln shelves are dusty.", "Notify the operator when the kiln is below 40 degrees."}, relevant: 2,
	},
	{
		name: "independent-paraphrase-mixed-charge", kind: "paraphrase", query: "Lumen billing verify",
		candidates: []string{"Lumen 的发票请先复核税率。", "Lumen 公司网站已启用新版样式。", "The billing tab now has a help link."}, relevant: 0,
	},
	{
		name: "independent-paraphrase-zh-archive", kind: "paraphrase", query: "日志保留期限",
		candidates: []string{"这份报告的保留期限是五年。", "审计日志留存九十天。", "新的日志工具支持图表。"}, relevant: 1,
	},
	{
		name: "independent-paraphrase-zh-arrivals", kind: "paraphrase", query: "通知候车大厅",
		candidates: []string{"交通通知周五发布在网站。", "大厅入口将在周六修理。", "旅客抵达候车大厅时提醒工作人员。"}, relevant: 2,
	},
	{
		name: "independent-paraphrase-unknown-en", kind: "paraphrase", query: "meatless dinner",
		candidates: []string{"Serve only beans and vegetables at the evening meal.", "Dinner plates are on the top shelf.", "The freezer was cleaned yesterday."}, relevant: 0,
	},
	{
		name: "independent-paraphrase-unknown-zh", kind: "paraphrase", query: "钥匙交给谁",
		candidates: []string{"钥匙的编号写在背面。", "把开门用的那把给许老师。", "门外的地垫被换了。"}, relevant: 1,
	},
	{
		name: "independent-paraphrase-compositional-en", kind: "paraphrase", query: "do not abort the export",
		candidates: []string{"Use the abort control if the export is blank.", "The export button is in the menu.", "Let the data download finish even if it seems stuck."}, relevant: 2,
	},
	{
		name: "independent-paraphrase-implicit-zh", kind: "paraphrase", query: "能不能多带一位客人",
		candidates: []string{"每张邀请函容许两人入场。", "晚宴当天的客人需携带身份证。", "请把座位图打印出来。"}, relevant: 0,
	},
	{
		name: "independent-none-en-topic-only", kind: "no-answer", query: "verify the sandstone quote",
		candidates: []string{"Double check the freight fees for the limestone order.", "A sandstone sample is on the counter.", "The price for excavation is unchanged."}, relevant: -1,
	},
	{
		name: "independent-none-mixed-unrelated", kind: "no-answer", query: "Pavo 备份",
		candidates: []string{"Pavo 委员会周日开会。", "Rho 的数据可以用快照恢复。", "请把新手册发给组长。"}, relevant: -1,
	},
	{
		name: "independent-none-zh-near-miss", kind: "no-answer", query: "核验鸢尾花标签",
		candidates: []string{"鸢尾花每天浇一次水。", "请复核玫瑰标签的价格。", "蓝色花盆需要挪到大厅。"}, relevant: -1,
	},
	{
		name: "independent-none-composition-en", kind: "no-answer", query: "stop the aqueduct pump",
		candidates: []string{"Abort the aqueduct maintenance report.", "The pump's electrical meter is painted green.", "The water samples are in the kitchen."}, relevant: -1,
	},
	{
		name: "independent-none-high-overlap", kind: "no-answer", query: "notify when the Falcon invoice clears",
		candidates: []string{"The Falcon billing template contains a notice about payment disputes.", "The team should send an alert when the Falcon diagram is uploaded.", "The Falcon invoice was generated on Monday."}, relevant: -1,
	},
	{
		name: "independent-none-zh-expansion-only", kind: "no-answer", query: "通知橡皮",
		candidates: []string{"请提醒大家锁门。", "白板要移到窗边。", "提交审批表之前要签名。"}, relevant: -1,
	},
	{
		name: "independent-none-en-empty-overlap", kind: "no-answer", query: "harbor floodgate hydraulic pressure",
		candidates: []string{"Please return the scissors to the drawer.", "The local library closes at six.", "会议室有三把椅子。"}, relevant: -1,
	},
	{
		name: "independent-none-zh-homograph", kind: "no-answer", query: "审批海报",
		candidates: []string{"把海报挂到走廊上。", "车票报销等待财务审批。", "活动将在礼堂举行。"}, relevant: -1,
	},
}
