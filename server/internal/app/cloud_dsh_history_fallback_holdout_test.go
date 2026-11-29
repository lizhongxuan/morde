package app

// Independently authored ambiguity challenge. No candidate establishes the
// requested detail, although several contain plausible retrieval signals.
var historyFallbackIndependentNegatives = []historyHybridEvalCase{
	{
		name: "fallback-none-en-not-approved", kind: "no-answer", query: "approved due date for the reservoir inspection",
		candidates: []string{"The reservoir inspection deadline proposed by the vendor was rejected; no replacement date was set.", "The approved date for the reservoir cleanup is Thursday.", "The inspection report for the main bridge is complete."}, relevant: -1,
	},
	{
		name: "fallback-none-en-negation", kind: "no-answer", query: "notify the conservator when the terrarium heater fails",
		candidates: []string{"Do not alert the conservator if the terrarium heater shuts down for cleaning.", "Notify the facilities team if the terrarium light fails.", "The conservator is taking notes from the annual inventory."}, relevant: -1,
	},
	{
		name: "fallback-none-en-cross-entity", kind: "no-answer", query: "restore the Saffron ledger after a power cut",
		candidates: []string{"After a power cut, restore the Juniper ledger from its daily backup.", "The Saffron ledger's balance column uses a new format.", "There was a power cut in the Saffron studio."}, relevant: -1,
	},
	{
		name: "fallback-none-en-conflicting-drafts", kind: "no-answer", query: "final deadline for renewing the courtyard lease",
		candidates: []string{"Draft A proposes June as the courtyard lease renewal due date; not approved.", "Draft B proposes July as the courtyard lease renewal due date; not approved.", "The courtyard lease terms are still being negotiated."}, relevant: -1,
	},
	{
		name: "fallback-none-en-wrong-audience", kind: "no-answer", query: "cancel the lantern workshop for junior volunteers",
		candidates: []string{"Abort the lantern workshop for adult volunteers if the supplier pulls out.", "Junior volunteers will handle check-in at the lantern workshop.", "The junior pottery workshop has been canceled."}, relevant: -1,
	},
	{
		name: "fallback-none-zh-date", kind: "no-answer", query: "玻璃工坊审核截止",
		candidates: []string{"玻璃工坊材料提交的最后期限是下周一。", "木工工坊的审核截止是本周四。", "玻璃工坊审核由社区中心负责，日期另行公布。"}, relevant: -1,
	},
	{
		name: "fallback-none-zh-negation", kind: "no-answer", query: "通知领队修改观鸟集合地点",
		candidates: []string{"请勿提醒领队修改观鸟集合地点，现有地点照旧。", "通知摄影组修改拍照集合地点。", "领队会在入口发放观鸟手册。"}, relevant: -1,
	},
	{
		name: "fallback-none-zh-cross-entity", kind: "no-answer", query: "核验桦木桌发票税率",
		candidates: []string{"复核橡木桌发票的税率。", "桦木桌发票已经发送给客户，但未确认税率。", "会议桌的新尺寸已经登记。"}, relevant: -1,
	},
	{
		name: "fallback-none-mixed-nonbinding", kind: "no-answer", query: "Mica billing 复核通过了吗",
		candidates: []string{"Mica 的发票还没核验，旧版流程文档不能作为结果。", "Mica billing 的新图标已经通过设计审查。", "Opal 的账单通过财务复核。"}, relevant: -1,
	},
	{
		name: "fallback-none-zh-wrong-stage", kind: "no-answer", query: "周末温室夜班轮值表",
		candidates: []string{"周末温室白天的值班表已经公开。", "温室夜班轮值周末尚未安排。", "门卫的周末夜班名单贴在值班室。"}, relevant: -1,
	},
}
