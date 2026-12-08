# Orca / OpenMausBot / KiroCrew bot：任务机制七问对照（精简版）

核查 2026-12-08。背景：Morde 2026-11-28 问 6 次新闻 0 回复，全是 `category: unknown`。本文答 7 问：消息生不生成 task、task 是什么、为什么要有、怎么保证能完成、怎么拆、task 与对话目标的区别、token/工具调用上限；另附新闻流、bot 结构与功能、Morde 借鉴。

版本：Orca HEAD `e4ac51d2`（schema v55，MIT）；OpenMausBot v0.1.198（Apache-2.0）；KiroCrew v0.12.2（Apache-2.0；上游 main 已到 v0.15.0-rc.6）。未注明"未核实"的均为源码/官方文档证实。

## §1 七问对照

**Q1 收到用户消息时，生成 task 吗？——三家答案都是：不生。**
- **Orca**：普通聊天/问新闻只进对话 journal；task 只在显式编排时出现（`run-create` 后 `task-create --spec`）；bot automation 是否写 tasks 表未核实。
- **OpenMausBot**：消息落入 bot 当前选中线程；新任务只由显式动作创建：POST tasks、客户端新建/fork、`start_thread`、routine、webhook/app-trigger（`outside: true` 隔离线程）。
- **KiroCrew bot**：bot thread 里普通对话直接回答；只有三类产生结构化工作：交给 worker（`session_create`）、`spawn_run` 扇出、`task_run` 的 spec 任务；cron 只触发一次计划回合，不产生 Task 对象。

**Q2 task 的核心内容（真实字段）**
- **Orca**：`tasks` 行：`id、run_id、parent_id、task_title、display_name、spec`（NOT NULL）、`status、deps`（JSON 数组，默认 `'[]'`）、`result、created_at、completed_at、created_by_*`；无 token/预算/优先级字段。另有 `dispatch_contexts、messages、decision_gates、coordinator_runs`（+ `runs` 表）。
- **OpenMausBot**：`WireTask`：`threadId、title、createdAt、modelSelection、approvalMode/autoApprove/alwaysAllow、usage{input,output,costUsd,turns,context}、activity`（working/waiting-on-you/idle/no-signal/dead/parked.computer）、`busy、turnStartedAt`（运行态不持久化）、`pinned/archivedAt/closedBy、routineRunId、outside、cwd、projectId`。
- **KiroCrew**：`Task`：`index/title/description/status/attempts/error/result/verification`（passed/failed/skipped/not_configured）、`resume_hint、superseded、requires_approval/force_approval、depends_on: list[int]、priority/story_points/task_type`；`Project`：`spec_path/tasks/status/tokens_used/replan_count/memory/task_id/agent/work_dir/branch_name/worktree_path/lessons_learned/mode`。

**Q3 为什么要有 task？**
- **Orca**：把目标变成可持久、可调度、可结算的对象：deps 满足→ready，coordinator 按 DAG 派发（默认 4 并发）；`worker_done` 恰好一次结算、启动失败 3 次熔断；跨会话/重启可续跑。
- **OpenMausBot**：注释原话："One task = one conversation with its own context, thread and provider session"。上下文/引擎会话隔离；usage 按任务记账；模型、审批、cwd 按任务继承固定；fork/归档/置顶可管理；外部触发强制隔离在 outside 线程。
- **KiroCrew**（动机为推断）：对话是易失的线性文本；Task 让工作可持久、可排序、可验收、可恢复：按 `depends_on` 执行、每步 `test_command` 判分、进度双写、崩溃可续跑、失败可重规划。没有 Task，多步/多天/多次崩溃的工作无法断点续作、也无法证明做完。

**Q4 怎么保证能完成？**
- **Orca**：验收 = worker 自报 `worker_done succeeded|failed`（"Finished work is succeeded even when results are bad"）；源码中未找到独立验证器。启动失败走 `failDispatch`，task 回 ready，第 3 次→`circuit_broken`；自报 failed 不计入熔断。沉默/超时不算完成也不算死亡。人工介入：decision gate（首个决议获胜、异议报 `answer_conflict`）、escalation（权限提示只人能批）、Needs you。
- **OpenMausBot**：无 done 字段；完成 = 引擎停调工具出最终文本 + activity 回 idle + usage 按回合结算。验证：`coordinate_bots` 的 `done_when`（必填验收文本）+ 返回后复核、`rework: true` 返工；burst merging 阶段合并回原会话复核。routine 最多自动重跑一次；失败发 turn-failed 通知，quota-switch 可换模型续跑。超时：room turn 默认 5 分钟、上限 1440 分钟；harness 预算 130s/120s；单 MCP 调用最长 60 分钟。人工介入：审批卡（五档）、burst 的 Run 卡。
- **KiroCrew**：验收：每步 `test_command` exit 0 才 passed；`require_verification=true` 时无命令首步前即失败。重试：MAX_RETRIES=3、崩溃恢复 2 次、重规划 2 次、总任务 ≤50。超时：STALL 60 分钟通知、2 小时 watchdog 重置、测试命令 90 分钟。人工介入：`requires_approval/force_approval`（后者连 YOLO 也拦）；交互弹卡，headless 默认拒绝；审批窗口默认 600s。

**Q5 怎么拆分？**
- **Orca**：coordinator 不自动拆（`decompose()` 只有注释"Tasks must be pre-created until decomposition is implemented"，0 个 task 抛错）。靠人或上层 agent 手工预建 `task-create --spec --deps '["task_…"]'`；`--parent` 仅 DB 层证实；源码无粒度规定。跟踪：worker 可再建子 Run/子任务，父 worker 须等 helper 全结算才报 `worker_done`；coordinator 每 2 秒 poll 派发 ready 任务。
- **OpenMausBot**：引擎模型自拆（TodoWrite/plan 映射为 checklist）。跟踪：`coordinate_bots` 每次 1–4 队友 + `done_when`；`start_thread` 每轮最多 5 个；burst 默认 10 并行、每 burst 最多 200 任务。Skill Burger 的 `run_workflow` 按保存步骤精确执行；"已做步骤不重做、单次 15 分钟"未核实。
- **KiroCrew**：模型分解 spec（LLM decomposer）；YAML 走确定性解析，不经 LLM。每步 `depends_on: list[int]`，按依赖排序，另有并行组（语义未核实）。粒度：只有总任务 ≤50 上限，粒度由 decomposer prompt 决定（未核实）。跟踪：`TASK_PROGRESS.md` + `runs.json` 双 checkpoint；`resume_hint` 强制先检查现状再补做，不重放已执行步骤。

**Q6 task 与对话目标的区别？**
- **Orca**：Task 是 DB 持久行（id、显式状态机、依赖、归属、可结算的 result）；对话只是 journal/消息流，无状态、无验收、无归属。同一目标在对话里说完即散，在 Task 里可派发、重试、熔断、跨会话续跑、审计。
- **OpenMausBot**：是同一回事：task 本身就是对话线程。缺三样：无正式状态机（只有 activity/busy 运行态 + archivedAt/closedBy）；无依赖图；无验收状态字段（靠 `done_when` 文本 + 人工复核）。
- **KiroCrew**：持久性：对话随 session 散；Task/Project 落盘，可暂停/取消/重启续跑。可验收性：对话只有文字回复；Task 每步有 verification verdict。状态：对话无显式状态机；Task 七态 + Project 级状态。归属：对话属于一次 session；Task 属于一个 Project/run，可跨 session 追踪。

**Q7 token 上限与工具调用次数？**
- **Orca**：Orca 层无内置限制（5 张表与 coordinator 均无 budget/token/maxTurns 字段；仅并发默认 4、嵌套深度默认 4、poll 2 秒）。限制在底层 agent CLI：Orca 只观测 provider 的 usage limit（turn-stop 对 usage-limit stall 暂停、限额重置后自动继续）。
- **OpenMausBot**：分层，无"每任务总 token 上限"：上下文窗口缺省 128000；compaction 约 80% 触发、上限 90%；每轮工具调用 `maxTurnToolCalls` 默认 200，可配 10–1000（仅 OpenAI 兼容引擎）；routine 默认 180 分钟、room goal 720 分钟，自设 5–1440 分钟；spend caps 默认无，超限 turn 拒 409 `spend_cap`。
- **KiroCrew**：TaskRunner token 预算 `DEFAULT_TOKEN_BUDGET = 0` 即无上限，只计数。每 spawn 工具调用 `DEFAULT_SUBAGENT_MAX_TURNS = 1000`，可覆盖，上限 1000，0 = 不设置。subagent 超时 3h（可配，钳制 60s–86400s）。turn ceiling 4h。审批窗口默认 600s。补充：blocking spawn 最多等 2h；并发上限 32。

## §2 新闻怎么处理

三家共识：都没有意图分类器、没有新闻专用链路——新闻全靠模型调用通用搜索工具现搜，失败是"答错/答旧"不是"静默丢弃"；Morde 的 `category: unknown` 丢弃路径是三家都不存在的故障模式。Orca：新闻是底层 agent 的能力（WebSearch/WebFetch、MCP/Composio、内置浏览器），24 个模板无新闻模板。OpenMausBot：引擎 WebSearch、treg `research_search`、MCP you-search（免费 100 次/天）、浏览器；无"无工具则报错"的守卫。KiroCrew bot：harness 内置 `web_search`/`web_fetch`（kiro-cli 实现，搜索引擎提供方未核实）；"Do NOT fake a view you did not get"只约束浏览器。

## §3 Bot 的数据结构与功能

**Orca**（源码核实）
- 结构：`Bot`（`id、name、folder、hostId、agent、permissionMode?、members、slack/linear/github/google、skillProjects、chatSessionId、lookAround?、tidyUp?…`）——bot 的全部记录；`bot.json` + `SOUL.md`/`MEMORY.md`（前者 Orca 生成的身份快照，改动会被重写；后者用户所有，一行一事实）——身份与记忆；`BotMemoryHistoryRow`（`id、at、by、change{added[],removed[]}、undoable`）——记忆改动审计，可 Undo；`items` + `BotItemStatus`（SQLite 任务清单，状态 planned/working/waiting/needs_you/done/canceled）——bot 的任务清单；`BotWorkRow`/`BotWorkWorker`（`dispatchId、taskId、agent、state、worktreeId、progressNote?`）——一次 bot 工作的行记录与 worker 实时状态；`Automation`（`id、name、prompt、precheck、agentId、bot?、on?、once?、rrule、dtstart、timezone、enabled、nextRunAt…`）——排期/事件触发器；权限模式 `'ask'|'accept-edits'|'auto'|'full-access'`，默认 Full access。
- 功能：接收（chat/Slack/Linear/GitHub/webhook/定时，经 Orca Cloud 转本机）；开 session/worktree（一个 turn 一个 Dispatch，`BotWorkRow` 跟踪）；委派（Dispatch 派 worker，`progressNote` 回报；跟进沿 `dispatchId` lineage）；跟进改方向（原对话追问续跑；任务可评论、改派、snooze）；汇报（提问处回覆；跨聊天以 mail 事件邮递）；Needs you（item 进 `needs_you` 挂建议回复，等主人回答；等外部条件进 `waiting`）；排期（RRULE/事件触发，可复用 session；一次性 wait 到期未跑发卡并删除）；Look around（工作日每 4 小时只读巡视，建议 ≤5 条/轮，不发帖不改文件）；Memory upkeep（每夜 03:00–08:00 Tidy-up 沉淀进 MEMORY.md）；学习沉淀：未核实显式"学成 Skill"机制（只证实 Tidy-up + journal）。

**OpenMausBot**（源码核实；BotRecord 字段级定义未核实——`server/store.ts` 本地为空）
- 结构：`BotRecord`（`bots.json`：`id、name、title、description、soul、modelSelection、approvalMode/autoApprove/alwaysAllow、computer、cwd、tasks[]`）——bot 的全部持久化身份与任务列表；`WireBot`（客户端可见版 + `threadId、mainThreadId、tasks?、projects、avatarUrl、voice、replyStyle、unread…`）；`WireTask`/`TaskUsage`（见 Q2）；`ApprovalMode`（`ask|edits|auto|full|custom`，默认 `full`）；`Routine`/`RoutineRun`（`schedule、timeoutMinutes、overlap: skip|queue、modelSelection、nextRunAt`；Run 状态 queued|running|waiting|completed|failed|cancelled|missed）——定时任务定义与每次执行记录；`AppTrigger`（`app/event`、Composio slug、`accountId、config、filter、remote{triggerId,state}、preferredThreadId`）——外部应用事件触发器；`BurstCardData`/`BurstChildRow`（`phase: preview|running|merging|done|cancelled`；子行 `seq/title/status/threadId/error`）——并行 burst 的卡片与子任务清单。
- 功能：接收（落入选中线程跑引擎 turn，流式回包）；开会话/子任务（`start_thread` ≤5/轮、fork、POST tasks）；委派 `coordinate_bots`（1–4 队友 + `done_when`，结果回流，复核后 rework）；并行 burst（拆 items 并行、合并回原会话，需人按 Run 卡）；跟进返工（`rework: true` 只修已完成/失败的工作）；汇报（done/turn-failed/incident 通知，routine 结果写回 resultsThreadId）；定时 routine（schedule + overlap skip/queue + 超时 + 最多一次自动重试）；事件 trigger（外部事件开 outside 隔离线程）；学习沉淀（Skill Burger 存成功 run 为可复现 workflow；`create-verification-skill` 内容未核实）；审批（五档 + alwaysAllow + 审批卡）；记账（TaskUsage 每回合结算 + usage caps + 失败换模型）。

**KiroCrew bot**（源码核实，v0.12.2）
- 结构：`agents` map 一项（`member_id、kiro_agent、workspace、memory_store、model、reasoning_effort、worker_model、acp_backend、approval_mode、display_name、description、triggers、session_color、avatar、dynamic_capabilities`）——Bot 的全部身份绑定；专属 memory store（SQLite，每 Bot 一个，建时分配、之后不可改指/共享）——Bot 的长期记忆；`member-goals/<slug>.json`（`goals[]`、`key_results[]`（readings 最多 200 条/保留 90 天）、`schedules`（4 个 check-in 开关）、`reports[]`（最多 12））——目标与里程碑；`CronJob`（`id、name、message、schedule、channel、thread_ts、enabled、user_paused、auto_paused、last_run_ts、last_status、delete_after_run`）——排期任务；`Task`/`Project`（见 Q2）；`SubagentInfo`（`id、task、started、done、queued、result、error、parent_session_key、depth、agent、turns、tool_count`）——一个 spawn 子 agent 的运行记录；`PendingApproval`（`session_key、request_id、future、tool_title、expired`；超时无答复即 DENY）——一次待人工批的工具审批。
- 功能：接收（同一置顶 thread，重启/隔周仍是同一对话）；自己做（简单活本 thread 直接做；长活才开 worker）；开 worker（`session_create`，跑在 Bot 自己的 memory+workspace 上）；委派 `spawn_run`（tasks 数组并行；`crew=<name>` 是唯一能切到该 Bot memory store 的参数）；跟进（`spawn_steer` interrupt/follow_up、`spawn_continue`、`spawn_status` 分页读 transcript）；汇报（`[Subagent completion event]` 注入父对话，多结果合成 wave digest；周报/月报存 artifacts）；排期 cron（CronJob 到时触发一次 Bot 回合；4 个 goal check-in 开关）；Heartbeat 巡视（须先设 goal；30/60/120/240 分钟；每次 wake 一轮 model turn 推进目标，无事静默，忙时跳过；单次 wake 超时 1800s）；目标里程碑（经确认卡写入，自记读数；月度复核提议换目标）；触发词路由（短语得分占比，最佳短语 <0.7 不匹配，`!` 否决，`=` 精确匹配；空 triggers 永不自动选中）；学习沉淀（spawn 默认继承 memory/lessons/project；`Project.lessons_learned`、notes/briefing 上限 4000 字）；自改身份与能力申请（`update_self` 改名/描述/头像，带 Undo；`set_model` 等发卡请批；workspace/memory store/模板无权碰；缺工具时查注册表后发卡问你要不要加，只进该 Bot 自身配置）。

三家 bot 数据结构最大差异：Orca 的任务（`items`）与执行（`BotWorkRow`/`Dispatch`）两层分离、用 `item_links(kind='dispatch')` 显式挂接；OpenMausBot 的任务就是对话线程，bot 与任务一对多、记在 `bots.json` 的 `tasks[]` 里；KiroCrew 的 Bot 是"配置绑定 + 专属 memory store + 常驻置顶 thread"三合一身份对象，任务/子 agent/cron 只是这个身份之下的执行手段。共性：三家都把 bot 身份/配置与执行记录分开存，记忆/经验都落在对话之外（MEMORY.md / memory store / lessons）。

## §4 Morde 能借什么

1. 删掉"分类先行"关卡，消息直达模型（P0）——三家共识；`category: unknown` 丢弃路径是 11-28 故障根因。
2. 默认配一条取网链路 + 拒绝显式回显（P0）——harness 内置 `web_search` / MCP you-search；工具被拒要显式回给模型与用户，会话必有兜底回复。
3. 新闻回答强制带来源、标明"现搜"还是"凭知识"（P1）。
4. Orca 编排数据模型 + 任务—执行显式链接（P0）：五张表 + `worker_done` 恰好一次 + 3 次熔断；`items` 与 `BotWorkRow` 用 `item_links` 挂接。
5. KiroCrew TaskRunner 验证 + 断点续跑（P1）：`test_command` exit 0 才 passed；双 checkpoint；`resume_hint` 不重放。
6. KiroCrew 自学习闭环 + bot 身份三合一（P1/P2）：consolidation→lessons→skills 候选队列（NightTrigger 的直接答案）；Bot = agents map 一行 + 专属记忆库 + 永不换的 thread。
不要抄：三家默认权限（Orca/OpenMausBot 默认 Full access）——Morde 必须 fail-closed 默认 ask；Orca Cloud 中继 / kiro-cli 封闭 harness、DSH 唯一执行器"冲突的部分不要抄。

## §5 未核实清单

- Orca：`tasks.result`/`messages.payload` 的 JSON 结构未逐行核对；"无内置新闻/RSS"是检索未见，非全仓穷尽证明；bot automation 是否写 tasks 表、`task-create --parent` CLI 旗标未核实；"独立验证器不存在"是源码中未找到；Orca Cloud 排队 1 天/webhook 保留 7 天、orcad `:6768` E2EE 只来自二级来源。
- OpenMausBot：本地浅克隆 826/4621 个 .ts 文件为空，BotRecord 字段级定义、两份 SKILL.md 原文未核实；`progress-gate.ts` 是否构成进度门、记忆落盘文件未核实；Skill Burger"已做步骤不重做、单次 15 分钟"、`create-verification-skill` 内容未核实。
- KiroCrew："Bots GA"措辞已修正（仓库内无"GA"字样，2026-11-05 是 v0.12.0 向所有人开放）；`web_search` 搜索引擎提供方、时效排序、断网报错在 kiro-cli 内，未核实；Lesson `source` 字段口径出入；history 索引落盘路径未确认；TaskRunner 并行组语义、decomposer 粒度、cron 回合是否经 worker 未核实。
- 三家共同短板：都没有新闻源质量/时效/去重机制，也都没有"搜索失败时不许编新闻"的专用 guard。
