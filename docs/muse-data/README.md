# Muse 全量数据导出 — README

## 导出信息

- **导出日期：2026-11-25**（北京时间，UTC+8）
- **计数基准：** 2026-11-25 约 11:54（全库 194 张表、413,892 行的计数查询时刻）
- **导出执行：** 2026-11-25 11:54 至约 18:52，边导边取；各表完成时间不同，见下文冻结时间
- **来源：** Muse 内置数据库（muse.db，只读 SELECT 查询）+ 本地文档
- **目标文件：** `muse-full-export-2026-11-25.zip`

## 总数

- **表数：194 张，全部有文件，缺失 0 张**
- **真实行：478,633 行**（JSON 文件里的完整行对象）
- **超大行标记：2,318 个**（见“超大行标记”一节；内容未取到，只留标记）
- **条目总数：480,951**（真实行 + 标记）
- **合并去重：** 83 个重复主键行被去掉（分页漂移造成的边界重复，不是真实行）
- **合并状态：** 150 张表 complete，44 张表 partial（见下文说明——44 张里 42 张的条目数 ≥ 计数基准，只有 2 张各少 1–2 行且已核实原因），0 张 missing

> 注意：478,633 大于计数基准 413,892，因为导出期间活表一直在长——尤其是导出本身会往 `activity_monitor_thread_actions`、`agent.subagent_progress_tool_events`、`agent.subagent_monitor_decisions` 里写行（见“不是原子快照”）。

## zip 结构

```
muse-full-export-2026-11-25.zip
├── README.md                      ← 本文件
├── merge_report.json              ← 合并报告：每表的预期行数、实际行数、标记数、去重数、状态
├── db/
│   ├── <schema>.<table>.json      ← 每张表一个 JSON 文件，共 194 个
│   └── ...
├── docs/
│   └── muse-all-materials/        ← Muse 系统提示词、56 个 skill、79 个 connector、表说明（726 个文件）
└── research/
    ├── *.md                       ← Muse 逆向工程、设计方案、测试用例、总计划等研究文档
    ├── morde-ai-dui-hua-you-hua-zui-zhong-fang-an/
    └── muse-dev-agent-package/
```

## JSON 文件怎么读

- 每个 `db/<schema>.<table>.json` 是一个 **JSON 数组**，一个元素 = 表里的一行（一个 JSON 对象，键 = 列名）。
- 行按主键（PK）顺序排列；复合主键按主键列依次排序。
- 空表对应空数组 `[]`（例如 `self_improvement.leases.json`——那张表导出时已空，见下文）。
- 每个元素就是数据库里那一行的全部列；没有做字段截断、没有省略列。
- 用 Python 读取示例：

```python
import json
rows = json.load(open('db/agent.context_items.json', encoding='utf-8'))
print(len(rows))          # 条目数（含超大行标记）
real = [r for r in rows if not r.get('_hatch_db_row_omitted')]
print(len(real))          # 真实行数
```

## 超大行标记（内容取不到的行）

- muse.db 单行序列化超过 64KB 时不返回内容，只返回标记：
  `{"_hatch_db_row_omitted": true, "serialized_bytes": N}`。
- 这类行在 JSON 文件里**保留了标记**（含原始字节数 `serialized_bytes`），并单独计数，不算真实行。
- 全库共 **2,318 个标记**，主要集中在 `agent.context_items`（1,330）、`runtime.events`（305）、`runtime.event_payload_fields`（238）、`runtime.messages`（233）、`agent.agent_compactions`（99）等表。
- 标记行的内容本次没有取到；`small` 组里 7 行超大行曾用 `substr()` 分段取回并经 md5 核对（`spaces.spaces` 7 行、`device.nodes` 1 行），其余标记未做分段取回。

## 包含清单

| 内容 | 位置 | 说明 |
|---|---|---|
| muse_db 全库 194 张表 | `db/` | 每表一个 JSON 文件；2026-11-25 实时导出 |
| Muse 文档 | `docs/muse-all-materials/` | 系统提示词、56 个 skill、79 个 connector、muse_db 表说明；与 `~/workspace/your_files/muse-all-materials/` 逐字节一致（SHA-256 核对） |
| Muse 研究与设计文档 | `research/` | 逆向工程、Harness 设计方案、测试用例主卷 139 条 + 补充卷 75 条、复刻总计划、缺口补充、流程图 spec v1/v2、用户服务设计、昨夜开发逆向分析、sit 核查报告、灵感报告（Omnigent/AutoSwarm）、hermes 复制需求与设计等；另含 `~/workspace/hermes-context-research.md` 与 `~/workspace/research_notes/muse-vs-morde-harness-flow/report.md` |

## 排除清单（及原因）

| 排除内容 | 原因 |
|---|---|
| `~/workspace/muse-db-export/`（2026-11-09 旧快照，648MB，375,207 行） | 已被本次实时导出取代；旧快照仍保留在原地，未删除 |
| `~/workspace/research_notes/` 里的仓库克隆（hermes/openmuse 等代码库） | 那不是 Muse 数据，是第三方开源代码，体积大 |
| 11 月 9 日的 4 个旧 zip（`muse-db-export.zip` 等） | 保留在 `~/workspace/goals/muse-db-full-data-export/files/` 原地，未覆盖、未删除 |

## 每表行数

下表按表名排序。`预期` = 2026-11-25 约 11:54 的计数基准；`真实行` = 文件里的完整行对象数；`标记` = 超大行标记数；`条目` = 真实行 + 标记；`状态` = 合并脚本的判定（complete = 真实行数恰好等于预期；partial = 不等，原因见“不是原子快照”与“已知缺口”）。

| 表 | 预期 | 真实行 | 标记 | 条目 | 状态 |
|---|---|---|---|---|---|
| activity.activity_monitor_agent_threads | 4 | 21 | 0 | 21 | partial |
| activity.activity_monitor_carrier_user_messages | 1032 | 1046 | 0 | 1046 | partial |
| activity.activity_monitor_message_threads | 1090 | 6997 | 0 | 6997 | partial |
| activity.activity_monitor_runtime_work_threads | 0 | 0 | 0 | 0 | complete |
| activity.activity_monitor_thread_actions | 19941 | 23730 | 0 | 23730 | partial |
| activity.activity_monitor_thread_sections | 0 | 0 | 0 | 0 | complete |
| activity.activity_monitor_threads | 529 | 529 | 0 | 529 | complete |
| activity.feed_entries | 826 | 826 | 0 | 826 | complete |
| agent.agent_ancestors | 1783 | 1822 | 0 | 1822 | partial |
| agent.agent_compactions | 291 | 330 | 99 | 429 | partial |
| agent.agent_message_token_usage | 2219 | 2275 | 0 | 2275 | partial |
| agent.agents | 1400 | 1386 | 14 | 1400 | partial |
| agent.chat_preferences | 1 | 1 | 0 | 1 | complete |
| agent.compactions | 0 | 0 | 0 | 0 | complete |
| agent.context_item_derived_write_backlog | 0 | 0 | 0 | 0 | complete |
| agent.context_item_fields | 0 | 0 | 0 | 0 | complete |
| agent.context_item_resume_projection | 34743 | 35558 | 0 | 35558 | partial |
| agent.context_items | 33710 | 32709 | 1330 | 34039 | partial |
| agent.context_text_segments | 0 | 0 | 0 | 0 | complete |
| agent.message_mailbox | 1428 | 1425 | 24 | 1449 | partial |
| agent.recovery_owner_terminal_events | 0 | 0 | 0 | 0 | complete |
| agent.recovery_owners | 9 | 9 | 0 | 9 | complete |
| agent.runtime_restart_checkpoints | 1 | 8 | 0 | 8 | partial |
| agent.runtime_state | 0 | 0 | 0 | 0 | complete |
| agent.session_memory_capture_deadlines | 0 | 0 | 0 | 0 | complete |
| agent.sessions | 0 | 0 | 0 | 0 | complete |
| agent.subagent_monitor_decisions | 26159 | 52505 | 0 | 52505 | partial |
| agent.subagent_progress | 0 | 0 | 0 | 0 | complete |
| agent.subagent_progress_message_events | 276 | 315 | 3 | 318 | partial |
| agent.subagent_progress_tool_events | 31678 | 60200 | 8 | 60208 | partial |
| agent.subagent_spawns | 280 | 249 | 55 | 304 | partial |
| agent.token_usage | 0 | 0 | 0 | 0 | complete |
| agent.volatile_context_pins | 1377 | 1375 | 0 | 1375 | partial |
| chat.chats | 6 | 6 | 0 | 6 | complete |
| chat.event_transports | 6724 | 6754 | 0 | 6754 | partial |
| chat.message_bindings | 0 | 0 | 0 | 0 | complete |
| device.calendar_events | 2 | 2 | 0 | 2 | complete |
| device.call_log | 0 | 0 | 0 | 0 | complete |
| device.client_contexts | 0 | 0 | 0 | 0 | complete |
| device.contact_addresses | 0 | 0 | 0 | 0 | complete |
| device.contact_emails | 0 | 0 | 0 | 0 | complete |
| device.contact_phones | 0 | 0 | 0 | 0 | complete |
| device.contacts | 0 | 0 | 0 | 0 | complete |
| device.data_sync_state | 1 | 1 | 0 | 1 | complete |
| device.media_upload_batches | 0 | 0 | 0 | 0 | complete |
| device.media_upload_events | 0 | 0 | 0 | 0 | complete |
| device.nodes | 1 | 1 | 0 | 1 | complete |
| device.upload_chunks | 0 | 0 | 0 | 0 | complete |
| device.upload_sessions | 0 | 0 | 0 | 0 | complete |
| feed.fleet_engagement_contributions | 0 | 0 | 0 | 0 | complete |
| feed.fleet_engagement_outbox | 0 | 0 | 0 | 0 | complete |
| feed.fleet_fetch_receipts | 0 | 0 | 0 | 0 | complete |
| feed.fleet_publish_state | 0 | 0 | 0 | 0 | complete |
| feed.fleet_reaction_outbox | 0 | 0 | 0 | 0 | complete |
| feed.interactions | 40 | 40 | 0 | 40 | complete |
| feed.null_state_seed | 1 | 1 | 0 | 1 | complete |
| feed.preferences_projection | 0 | 0 | 0 | 0 | complete |
| feed.prompt_scope_verdict | 1 | 1 | 0 | 1 | complete |
| feed.prompt_seed | 1 | 1 | 0 | 1 | complete |
| feed.promptless_unit_orders | 0 | 0 | 0 | 0 | complete |
| feed.prompts | 1 | 1 | 0 | 1 | complete |
| feed.run_steps | 573 | 574 | 0 | 574 | partial |
| feed.runs | 289 | 291 | 0 | 291 | partial |
| feed.surface_state | 0 | 0 | 0 | 0 | complete |
| feed.units | 295 | 296 | 0 | 296 | partial |
| goals.actions | 0 | 0 | 0 | 0 | complete |
| goals.associations | 0 | 0 | 0 | 0 | complete |
| goals.briefings | 0 | 0 | 0 | 0 | complete |
| goals.engagement_events | 28 | 28 | 0 | 28 | complete |
| goals.goals | 15 | 15 | 0 | 15 | complete |
| goals.learning_state | 0 | 0 | 0 | 0 | complete |
| goals.momentum_history | 0 | 0 | 0 | 0 | complete |
| goals.sessions | 0 | 0 | 0 | 0 | complete |
| goals.suggestions | 0 | 0 | 0 | 0 | complete |
| goals.thread_actions | 0 | 0 | 0 | 0 | complete |
| goals.threads | 0 | 0 | 0 | 0 | complete |
| goals.updates | 242 | 252 | 0 | 252 | partial |
| health.aggregates | 0 | 0 | 0 | 0 | complete |
| health.events | 0 | 0 | 0 | 0 | complete |
| health.record_values | 0 | 0 | 0 | 0 | complete |
| health.sample_values | 0 | 0 | 0 | 0 | complete |
| health.samples | 0 | 0 | 0 | 0 | complete |
| health.sleep_sessions | 0 | 0 | 0 | 0 | complete |
| health.synced_ranges | 0 | 0 | 0 | 0 | complete |
| health.workouts | 0 | 0 | 0 | 0 | complete |
| ideas.bandit_arm_state | 14 | 16 | 0 | 16 | partial |
| ideas.bandit_fold_state | 1 | 1 | 0 | 1 | complete |
| ideas.bandit_folded_events | 1356 | 1519 | 0 | 1519 | partial |
| ideas.discovery_pool_history | 0 | 0 | 0 | 0 | complete |
| ideas.discovery_pool_meta | 6 | 6 | 0 | 6 | complete |
| ideas.explore_policy | 1 | 1 | 0 | 1 | complete |
| ideas.feed_snapshot_cards | 1936 | 1936 | 0 | 1936 | complete |
| ideas.feed_snapshot_sections | 274 | 280 | 0 | 280 | partial |
| ideas.feed_snapshots | 40 | 41 | 0 | 41 | partial |
| ideas.icon_embeddings | 949 | 949 | 0 | 949 | complete |
| ideas.idea_anchors | 1 | 2 | 0 | 2 | partial |
| ideas.idea_build_status | 1 | 1 | 0 | 1 | complete |
| ideas.idea_card_feeds | 1 | 1 | 0 | 1 | complete |
| ideas.idea_dedup | 116 | 116 | 0 | 116 | complete |
| ideas.idea_events | 7356 | 7356 | 0 | 7356 | complete |
| ideas.idea_feedback_state | 0 | 0 | 0 | 0 | complete |
| ideas.idea_install_assets | 0 | 0 | 0 | 0 | complete |
| ideas.idea_items | 161 | 161 | 0 | 161 | complete |
| ideas.idea_quality | 17 | 20 | 0 | 20 | partial |
| ideas.idea_sources | 74 | 74 | 0 | 74 | complete |
| ideas.idea_tags | 641 | 647 | 0 | 647 | partial |
| ideas.ideas | 116 | 116 | 0 | 116 | complete |
| ingest.data_source_events | 439 | 439 | 0 | 439 | complete |
| media.descriptions | 0 | 0 | 0 | 0 | complete |
| media.exif_values | 0 | 0 | 0 | 0 | complete |
| media.items | 0 | 0 | 0 | 0 | complete |
| media.locations | 0 | 0 | 0 | 0 | complete |
| memory.claims | 334 | 341 | 0 | 341 | partial |
| memory.embedding_models | 1 | 1 | 0 | 1 | complete |
| memory.embeddings | 2036 | 2063 | 0 | 2063 | partial |
| memory.entries | 2036 | 2063 | 0 | 2063 | partial |
| memory.entry_attributes | 4046 | 4115 | 0 | 4115 | partial |
| memory.metadata | 3 | 3 | 0 | 3 | complete |
| podcasts.episodes | 0 | 0 | 0 | 0 | complete |
| podcasts.feed | 0 | 0 | 0 | 0 | complete |
| podcasts.feeds | 0 | 0 | 0 | 0 | complete |
| runtime.agent_todo_snapshots | 4 | 4 | 0 | 4 | complete |
| runtime.avatar_state | 1 | 1 | 0 | 1 | complete |
| runtime.browser_tasks | 16 | 16 | 0 | 16 | complete |
| runtime.chat_event_derived_write_backlog | 0 | 0 | 0 | 0 | complete |
| runtime.checkout_spend_checkpoints | 0 | 0 | 0 | 0 | complete |
| runtime.checkout_spend_operations | 0 | 0 | 0 | 0 | complete |
| runtime.client_rendering_capabilities | 1 | 1 | 0 | 1 | complete |
| runtime.context_snapshots | 39 | 39 | 0 | 39 | complete |
| runtime.dev_notice_watermark | 1 | 1 | 0 | 1 | complete |
| runtime.event_hook_space_owners | 0 | 0 | 0 | 0 | complete |
| runtime.event_payload_fields | 112152 | 111914 | 238 | 112152 | partial |
| runtime.events | 6724 | 6612 | 305 | 6917 | partial |
| runtime.execute_resolve_runs | 1 | 1 | 0 | 1 | complete |
| runtime.idea_execution_pending | 0 | 0 | 0 | 0 | complete |
| runtime.invite_badge_seen_state | 1 | 1 | 0 | 1 | complete |
| runtime.maintenance_markers | 280 | 280 | 0 | 280 | complete |
| runtime.message_attachments | 0 | 0 | 0 | 0 | complete |
| runtime.message_reactions | 240 | 240 | 0 | 240 | complete |
| runtime.messages | 6682 | 6593 | 233 | 6826 | partial |
| runtime.product_improvements_preference | 1 | 1 | 0 | 1 | complete |
| runtime.raw_signal_collections | 0 | 0 | 0 | 0 | complete |
| runtime.raw_signal_entries | 0 | 0 | 0 | 0 | complete |
| runtime.requests | 69517 | 69543 | 0 | 69543 | partial |
| runtime.resources | 694 | 694 | 0 | 694 | complete |
| runtime.search_documents | 3473 | 3499 | 1 | 3500 | partial |
| runtime.skill_invalidation_state | 14 | 14 | 0 | 14 | complete |
| runtime.stripe_link_spend_requests | 0 | 0 | 0 | 0 | complete |
| runtime.summaries | 0 | 0 | 0 | 0 | complete |
| runtime.tool_calls | 0 | 0 | 0 | 0 | complete |
| runtime.tool_outputs | 0 | 0 | 0 | 0 | complete |
| runtime.widgets | 279 | 279 | 0 | 279 | complete |
| runtime.work_items | 20132 | 20352 | 0 | 20352 | partial |
| runtime.workflow_agent_calls | 0 | 0 | 0 | 0 | complete |
| runtime.workflow_launch_occurrence_aliases | 0 | 0 | 0 | 0 | complete |
| runtime.workflow_legacy_launch_occurrence_blocks | 0 | 0 | 0 | 0 | complete |
| runtime.workflow_phase_runs | 0 | 0 | 0 | 0 | complete |
| runtime.workflow_runs | 0 | 0 | 0 | 0 | complete |
| runtime.writer_epoch | 1 | 1 | 0 | 1 | complete |
| scheduler.cron_mutations | 10 | 10 | 0 | 10 | complete |
| scheduler.delivery_outbox | 14 | 14 | 0 | 14 | complete |
| scheduler.doctor_run_plans | 0 | 0 | 0 | 0 | complete |
| scheduler.doctor_task_state | 0 | 0 | 0 | 0 | complete |
| scheduler.events | 1616 | 1616 | 0 | 1616 | complete |
| scheduler.job_definitions | 0 | 0 | 0 | 0 | complete |
| scheduler.job_idea_scope | 0 | 0 | 0 | 0 | complete |
| scheduler.job_runs | 547 | 547 | 0 | 547 | complete |
| scheduler.jobs | 34 | 34 | 0 | 34 | complete |
| scheduler.scheduled_resume_registrations | 1 | 2 | 0 | 2 | partial |
| scheduler.scheduled_resume_state | 1 | 1 | 0 | 1 | complete |
| scheduler.terminal_signals | 21 | 21 | 0 | 21 | complete |
| self_improvement.backfill_day_runs | 0 | 0 | 0 | 0 | complete |
| self_improvement.calculation_records | 518 | 519 | 8 | 527 | partial |
| self_improvement.calibration_records | 518 | 527 | 0 | 527 | partial |
| self_improvement.connector_read_audit | 47 | 47 | 0 | 47 | complete |
| self_improvement.conversation_follow_up_attempts | 0 | 0 | 0 | 0 | complete |
| self_improvement.handoff_dedupe | 0 | 0 | 0 | 0 | complete |
| self_improvement.learning_adoption_events | 0 | 0 | 0 | 0 | complete |
| self_improvement.leases | 1 | 0 | 0 | 0 | partial |
| self_improvement.objective_markers | 4 | 4 | 0 | 4 | complete |
| self_improvement.objective_state | 9 | 9 | 0 | 9 | complete |
| self_improvement.proactivity_changes | 30 | 30 | 0 | 30 | complete |
| self_improvement.relationship_briefs | 0 | 0 | 0 | 0 | complete |
| self_improvement.runs | 874 | 877 | 0 | 877 | partial |
| shell.user_state | 105 | 105 | 0 | 105 | complete |
| spaces.action_arguments | 0 | 0 | 0 | 0 | complete |
| spaces.action_invocations | 271 | 271 | 0 | 271 | complete |
| spaces.action_results | 0 | 0 | 0 | 0 | complete |
| spaces.backfill_markers | 1 | 1 | 0 | 1 | complete |
| spaces.file_artifact_identities | 16 | 16 | 0 | 16 | complete |
| spaces.proposals | 0 | 0 | 0 | 0 | complete |
| spaces.shares | 0 | 0 | 0 | 0 | complete |
| spaces.spaces | 23 | 23 | 0 | 23 | complete |
| spaces.user_state | 25 | 25 | 0 | 25 | complete |

## 已知缺口与限制（请先读这节再用数据）

### 1. 不是原子快照

- 本次导出**不是**某一时刻的冻结快照：194 张表的计数基准是约 11:54，但各表是随后数小时内陆续导出的，导出期间表一直在变（新增、删除）。
- 因此“真实行 ≠ 预期”大多不是漏导，而是活表漂移：44 张 partial 表里 42 张的条目数 ≥ 预期；最大的几处增长都发生在导出本身会写行的表上。
- 导出本身会产生新行：每一次查询都会在 `activity.activity_monitor_thread_actions` 里记一行，也会在 `agent.subagent_progress_tool_events` 和 `agent.subagent_monitor_decisions` 里记行。所以这三张表在导出期间长得最快：
  - `agent.subagent_monitor_decisions`：26,159（基准）→ 冻结时 52,505
  - `agent.subagent_progress_tool_events`：31,678（基准）→ 冻结时 60,208
  - `activity.activity_monitor_message_threads`：1,090 → 6,997；`activity.activity_monitor_thread_actions`：19,941 → 23,730
- 这两张 ctx-b 表做了**补抓**（snapshot 之后续取活表尾巴），冻结核对时盘上总数与活表 `COUNT(*)`/`MAX(id)` 精确一致；冻结之后新增的行是导出完成后的增长，不是漏导。

### 2. 冻结核对（两张补抓表与 ctx-a 的做法）

- `agent.subagent_monitor_decisions`：冻结 2026-11-25 16:42:31（CST），活表 `COUNT(*) = MAX(decision_id) = 52,505`，盘上 52,505 行，精确一致。
- `agent.subagent_progress_tool_events`：冻结 2026-11-25 18:49:48（CST），活表 `COUNT(*) = MAX(event_id) = 60,208`，盘上 60,200 真实行 + 8 标记 = 60,208 条目，精确一致；全链 1–60,208 连续。
- `agent.context_item_resume_projection`：完成时活表 `COUNT(*) = 35,555`，盘上 35,558 行（多 3 行是导出后被删的 agent 的行）；走表期间已走过的 agent 又插入新行，曾用 `updated_at DESC` 扫描定位并补了 238 行（页 178–180）。
- 上述表在 agent 活动时永远取不到“0 行返回”，因为每次查询本身就记新行；所以完成标准是“盘上总数 = 冻结时刻的活表总数”，不是“取到空结果”。

### 3. 53 行没导出来（context_items，被风控拦住）

- `agent.context_items` 有 **53 行未导出**：OFFSET 45–59（页 2，15 行）和 OFFSET 740–777（页 52–54，38 行）。
- 原因：这两次查询的结果触发了系统执行风险检查而失败；按要求**没有重试**，重试需用户批准。
- 其中约 11 行可能已被该表的清理删除；其余幸存行仍未导出。`agent.context_items` 文件共 820 页：32,709 真实行 + 1,330 标记 = 34,039 条目（活表完成时 `COUNT(*) = 34,004`，MAX(id) = 84,170）。

### 4. 分页漂移与补丁

- 导出用的是有界 `SELECT`（每 call 最多 200 行）；活表在取数时增删会导致 OFFSET 窗口漂移。已验证的漂移事故：
  - `runtime.event_payload_fields` 在 2026-11-25 约 04:46 UTC 被删 685 行，导致 epf-b 段跳过 54 行（id 119,954–120,007）；已用补丁文件找回 54 行并按主键顺序合并进文件（合并报告里 `patched_rows = 54`）。
  - `agent.context_items` 在改用主键 keyset 分页之前，OFFSET 时代漏了 20 行；终局全量扫描发现后已找回并插回原页（3 个整行 + 17 个标记）。
- 合并时按主键去重：83 个重复主键行被去掉，都是分页边界重复，不是真实行丢失。

### 5. 两处已核实的“少行”，不是漏导

- `self_improvement.leases`：基准 1 行，文件 0 行。该行在导出前已过期释放，取数时 `SELECT *` 返回 0 行且 `COUNT(*)` 确认表已空；文件为空数组 `[]`。
- `agent.volatile_context_pins`：基准 1,377 行，文件 1,375 行。导出时活表只剩 1,375 行，已按全量主键单核对：遗漏 0、重复 0；少的 2 行是在计数后、导出前被删的。

### 6. 其他注意事项

- `runtime.event_payload_fields`：文件条目 112,152，恰好等于基准；其中 238 个标记、54 行补丁、54 个边界重复已去重。
- `runtime.requests`：69,543 行（含导出期间新增 26 行，24 个边界重复已去重）。
- `agent.agents`：1,400 条目（1,386 真实行 + 14 标记），恰好等于基准。
- 88 张表在基准时刻是空表（0 行），文件为空数组 `[]`；其余 106 张非空。
- 导出期间 `activity.activity_monitor_thread_actions` 的增长（19,941 → 23,730）大部分是导出查询自身的记录；该表文件只含导出早期取到的 23,730 行，之后新增的未补抓。
- 合并脚本 `merge.py` 的判定口径：`status = complete` 当且仅当真实行数恰好等于 11:54 基准；活表长了或含标记的表会被判 partial，但这不代表漏导——请以“条目 vs 预期”和本节说明为准，不要只看 status 列。
- 本 README 与 `merge_report.json` 的数字以合并后的 `db_final/` 文件为准；各组原始页文件与过程清单保留在 staging 目录，未放进 zip。
