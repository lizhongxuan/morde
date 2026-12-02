# Morde 实现 Muse 任务功能与页面：设计方案

> 核查基线：Muse 数据模型来自 2026-12-01 对 muse.db 的实测查询（只读 SELECT，见 §2）；Morde 现状来自对比文档（5790c9e4，只读核实到文件 + 行号）；OpenBot / OpenClaw 机制来自 2026-11-26 移植研究与 2026-12-01 借鉴研究，凡未在本次重新核实的，注明来源研究。
> 2026-12-01：§8 七项待确认问题已拍板（依据见 morde-task-feature-7-decisions.md），正文已按拍板结果修改。
> 凡标“推断”的，都是没有直接证据的判断；凡写“未找到/不可见”的，都是查过但没查到的，不要当成不存在。

## 结论先行

Muse 的任务功能不是一个页面，而是一条从存储到推送的完整链：** durable 工作项（work_items）+ 展示层活动线程（activity_monitor_threads / actions）+ 待办快照（agent_todo_snapshots）+ 子 agent 派生（subagent_spawns）+ 定时任务（scheduler.jobs）**，五张表各管一层，页面只是把它们拼起来。Morde 的架子已经搭齐了四层（任务、步骤、事件、审批卡、交付 outbox 全都有），差的是两件事：**① 工具调用这一层没有落库（span 只有工具名，步骤详情经常 `not_recorded`）；② 列表没有真推送（服务端 SSE 是 1 秒轮询数据库，列表本身只靠 5s/30s 轮询）**。

所以本方案不推翻 Morde 现有结构，只做三件事：**补一张工具调用记录表 + 给步骤加执行者归属与摘要字段；把事件流改成写后即推，列表订阅同一通道；按 Muse 的样子重排三页的展示（分组、展开、钻取）**。DSH 执行层不动，任务九态状态机不动，E08 九种事件本体不动。

---

## 一、目标与范围

### 1.1 做到什么程度算完成

- 任务列表：打开就能看到全部任务（进行中置顶、按天分组、预定任务单独一组），状态变化 1 秒内出现在列表里，不靠轮询。
- 任务详情：点进一条任务，能看到按执行者分组的步骤时间线（MAIN / SUBAGENT 01 / SUBAGENT 02……），每步标题 + 描述 + 状态勾；点开一步，能看到它背后的工具调用列表；再点开一次工具调用，能看到工具名、入参摘要、出参摘要、耗时、成本、错误原文。
- 工作项详情：现有步骤输出分页（stdout / stderr）保留，新增“工具调用”一栏。
- 审批卡：超时真的生效（24h 自动过期 + 手机 10 分钟交回），高危操作两步确认。
- 失败：任务详情里失败步骤点开能看到错误原文与失败阶段，不再只有 `category: unknown`。

### 1.2 不在范围里

- **不改 DSH 执行层**：云电脑怎么跑任务、工具怎么执行，一行不动。
- **不改任务九态状态机**（queued / running / waiting_user / pausing / paused / cancelling / completed / failed / cancelled）：只在步骤与工具调用层加细状态。
- **不改 E08 九种事件本体**（created / split / dispatched / approval / execution / verification / delivery / failure / recovery）：新事件都映射进这九种。
- **不做对话内的任务卡片**：按 2026-11-21 展示规则，任务卡、状态条不进对话流；审批卡例外，可以进对话流。
- **不做“预定任务”的新建与编辑页面**：P0 只把已有定时任务列进任务列表；新建/编辑仍在目标/日程页。

---

## 二、Muse 数据模型（实测）

本节全部来自 2026-12-01 对 muse.db 的只读 SELECT 查询。表名与字段名以 `/opt/muse/skills/muse_db/references/` 的 schema 文档为准；行数与状态值是实测当时的数据。

### 2.1 五张核心表：各管一层

| 层 | Muse 的表 | 管什么 | 实测规模 |
|---|---|---|---|
| 任务（展示层） | `activity.activity_monitor_threads` | 任务在列表与详情页上长什么样 | 739 条：734 finished + 5 active |
| 步骤（展示层） | `activity.activity_monitor_thread_actions` | 任务详情里的每一步：标题、描述、状态、归属 | 37,986 条：37,571 success + 415 failed |
| 步骤分组 | `activity.activity_monitor_thread_sections` | 步骤的分组标题与顺序 | 部署任务上 0 行（见 2.3） |
| 工作（执行层） | `runtime.work_items` | durable 的工作项：状态、租约、重试、心跳 | 28,089 条（见 2.4） |
| 待办（执行层） | `runtime.agent_todo_snapshots` | agent 自己的执行清单快照 | 全表仅 4 行（见 2.5） |
| 派生（执行层） | `agent.subagent_spawns` | 子 agent 谁派的、什么状态、handoff 内容 | 主 agent 最近 8 条：7 completed + 1 running |
| 定时任务 | `scheduler.jobs` + `scheduler.job_runs` | 预定任务的定义与每次运行 | 见 2.6 |

关键设计结论：**Muse 把“展示用的任务”和“执行用的工作项”分成了两张表**——`activity_monitor_threads` 只管页面上怎么显示，`runtime.work_items` 只管执行状态与调度。两张表之间用 `activity_monitor_runtime_work_threads`（work_id → activity_thread_id）链接。本次实测里，部署任务在这张链接表上是 0 行——链接不是每条任务都有（见 2.3 的“未找到”说明）。

### 2.2 任务表：`activity.activity_monitor_threads`

字段（schema 文档原文）：

- `activity_thread_id` text，主键，形如 `activity_thread:<uuid>`
- `name` text（必填）：列表上显示的标题，如“部署 morde release 分支”
- `subtitle` text（必填）：一句话描述，如 "Deployed Morde release 5790c9e4 and verified"
- `status_title` text（可空）：详情页顶部的状态文案
- `icon` text（必填）、`emoji` text（可空）
- `activity_thread_kind` text（可空）、`space_slug` text（可空）：任务属于哪个空间
- `expected_finish_description` text（可空）
- `status` text（必填）：**实测只有两个值——`finished`（734）和 `active`（5）**
- `finish_status` text（可空）、`finish_status_reason` text（可空）
- `created_at` text（必填）、`finished_at` text（可空）、`finish_message` text（可空）
- `artifact_slug` text（可空）：任务产出的 artifact

实测最近 10 条与截图完全对得上（2026-12-01 当天：部署 morde release 分支、解释子 agent 上下文推送协议、解释完成等待机制等，含正在进行的“撰写 Muse 实现方案文档”，状态 active）。

**对应到 Morde**：Morde 的 `Task`（`server/internal/domain/task/types.go:344`）字段比这张表多得多（OwnerID、HostID、Budget、Lease、CheckpointDigest 等），因为 Morde 把展示与执行合在一张表里。本方案不拆 Morde 的 Task 表——只要求列表接口返回的 `TaskSummary` 补齐展示字段（见 §3.2）。

### 2.3 步骤表：`activity.activity_monitor_thread_actions`

字段（schema 文档原文）：

- `action_seq` bigint（自增）、`action_id` text（主键）
- `activity_thread_id` text：属于哪个任务
- `action_index` bigint：步骤顺序
- `agent_id` text（可空）→ `agent.agents.agent_id`
- **`agent_depth` integer（可空）：执行者归属——实测是分组的关键**
- `icon` text（必填）、`title` text（必填）、`subtitle` text（可空）、`report` text（必填）
- `status` text（必填）：**实测只有 `success`（37,571）和 `failed`（415）两个值**
- `created_at` text（必填）
- `section_key` / `section_title` / `section_order` / `section_depth` / `parent_section_key` / `ordinal_label`：分组成员字段

**实测：MAIN / SUBAGENT 分组靠 `agent_depth`，不靠 sections 表。** 以部署任务（`activity_thread:da2819ee-…`）为例，30 步里：

- `agent_depth = 0`（主 agent `983318bc-…`）：11 步，页面上显示为 MAIN 分组（SSH 检查、更新待办清单、启动子代理……）
- `agent_depth = 1`（子 agent `0f38911d-…` gate：12 步；`c7a4cdf9-…` 部署：9 步）：页面上显示为 SUBAGENT 01 分组
- `section_key` / `section_title` / `ordinal_label` **全部为空**；`activity_monitor_thread_sections` 表对这条任务 **0 行**

也就是说：**分组字段就是 `agent_depth` + `agent_id`**，depth 0 是 MAIN，depth 1 是 SUBAGENT 01，depth 2 会是 SUBAGENT 02（推断：编号按同一任务内首次出现的 agent 顺序排）。sections 表是另一套分组机制，本次实测的任务没用上（推断：用于目标/长周期线程的章节分组，任务详情不需要它）。

**`report` 字段是步骤点开后的详情文本**（必填 text）。截图里点开步骤看到的描述，来源就是 `title` + `subtitle` + `report` 这一组字段——这是可观察到的对应关系；`report` 是否还承载工具调用的原始输出，本次没有取内容核实，写为推断。

**失败的步骤也照常记录**：415 条 `failed` 的 action 存在于表里，任务本身照样可以 finish——这正是 Morde 现在缺的：失败步骤要点开能看到错误原文，而不是只剩一个类型名。

### 2.4 工作项表：`runtime.work_items`

字段（schema 文档原文）：`work_id`（主键）、`root_work_id`、`parent_work_id`、`request_id`、`root_session_id`、`session_id`、`agent_id`、`root_message_id`、`stream_owner_message_id`、`source`、`request_origin`、`work_class`、`transcript_surface`、`state`、`phase`、`subphase`、`priority`（默认 0）、`preemptibility`、`deadline_at`、`heartbeat_at`、`lease_owner`、`retry_policy_json`、`metadata_json`、`terminal_reason`、`terminal_detail`、`diagnostic_json`、`created_at`、`updated_at`、`terminalized_at`。

实测状态分布（28,089 条）：completed 27,512、failed 240、cancelled 208、queued 54、timed_out 36、merged 32、interrupted 4、running 2、waiting_for_tool_dispatch 1。

三个值得 Morde 抄的字段：

- **`parent_work_id` / `root_work_id` 自引用**：工作项天然成树，子 agent 的工作挂在父任务下——对应 Morde `Task` 的 `child_jobs`，但 Morde 的 child 是任务级，Muse 的是工作项级，更细。
- **`lease_owner` + `heartbeat_at`**：工作项被谁认领、心跳什么时候——对应 Morde `Task.Lease` 与 worker 认领，Morde 已有，不用新加。
- **`retry_policy_json` + `terminal_reason` / `terminal_detail`**：重试策略与终态原因都存在工作项上——Morde 的终态原因目前只有 `FailureReason` 一个字符串，见 §3.3 要补结构。

### 2.5 待办快照：`runtime.agent_todo_snapshots`

字段：`conversation_id` + `agent_identity`（联合主键）、`items_json` text（必填，默认 `'[]'`）、`revision` bigint、`updated_at_ms` bigint、`continuation_key` text（可空）、`continuation_generation` bigint、`continuation_reminders` smallint。

实测：**全表只有 4 行**。主 agent `983318bc-…` 有一条，`revision` 421，`continuation_generation` 414。`items_json` 是 JSON 数组，形如：

```json
[{"text": "查 Muse 真实数据（muse_db）：任务/执行/工具调用/消息/定时任务的表和字段", "status": "in_progress"},
 {"text": "复用对比文档结论，缺失处用 OpenBot/OpenClaw 机制补齐", "status": "pending"}]
```

结论：**待办清单是“当前 agent 的活快照”，不是历史档案**——只有正在跑的 agent 才有一行，跑完就没了（全表 4 行就是证据）。所以任务详情里的“步骤”不能只靠待办快照回放，必须另有一张持久的步骤表（Muse 是 actions 表，Morde 是 `Step` + `task_events`）。Morde 现有的 `CurrentStep` / `StepCount` / `CompletedStepCount` 是对的思路，但步骤的标题、描述、状态要持久化到步骤表里，而不是只留在内存快照里。

### 2.6 定时任务：`scheduler.jobs` + `scheduler.job_runs`

`scheduler.jobs` 字段：`job_id`（主键）、`is_heartbeat`、`source_path`、`source_hash`、`schedule_kind`、`enabled`、`schedule_expr`、`timezone`（默认 UTC）、`retry_on_failure`、`max_retries`、`delivery_targets_json`、`next_run_at`、`next_run_at_utc`、`last_run_at_utc`、`last_success_at_utc`、`last_status`、`consecutive_failures`、`updated_at_utc`、`created_at`、`updated_at`、`blocked_reason`、`blocked_dependency`、`blocked_at_utc`、`next_blocked_probe_at_utc`、`device_authority_hash`、`device_read_checkpoints_json`、`public_ref`。

实测（用户面前的三条，都是 enabled 且 `last_status = succeeded`）：

- `morde-daily-check`：`daily@09:39:00`，时区 `@user.current`
- `expression-daily-topic`：`daily@09:39:00`，时区 `@user.current`
- `shengyi-600183-price-watch`：`daily@15:39:00`，时区 `Asia/Shanghai`

另外 `feed-pulse-00`～`feed-pulse-17` 是每小时的内部任务。截图里“3项预定任务”的“3”，对应的是用户面前的定时任务数（推断：morde-daily-check、expression-daily-topic、生益盯盘这三条；feed-pulse 是内部任务，不计入）。

`scheduler.job_runs` 字段：`run_id`（主键）、`job_id`、`job_definition_id`、`request_id`、`scheduled_for`、`scheduled_for_utc`、`trigger_reason`、`started_at`、`finished_at`、`status`、`result_summary`、`error_text`、`attempt`、`worker_phase`、`worker_phase_attempt`、`worker_agent_id`、`worker_boot_generation`、`worker_claimed_at_utc`、`worker_execution_timed_out`、`worker_history_agent_id`、`product_endpoint_deadline_at_ms`、`presentation_locale`、`onboarding_tour_body`、`pending_terminal_result_json`、`worker_approval_wait_json`、`device_read_state_json`、`device_snapshot_hash`、`device_authority_hash`、`worker_timeouts_json`、`connection_origin_json`、`recovery_not_before_utc`、`recovery_backoff_secs`、`notification_policy_json`。

关键：**每次定时运行都是一次 `job_runs` 行，并且通过 `request_id` 挂到一次正常任务上**——定时任务不是特殊任务，它触发后走的和普通任务同一条链。Morde 照抄这一点：定时任务触发后产生普通 `Task`，列表里只是在展示上单独分一组（见 §5.1）。

### 2.7 派生与 handoff：`agent.subagent_spawns` + `agent.agents`

`agent.subagent_spawns` 字段：`spawn_id`、`parent_agent_id`、`child_agent_id`、`parent_message_id`、`parent_request_id`、`root_request_id`、`root_message_execution_id`、`request_id`、`created_at`、`status`、`deferred_terminal_status`、`final_response`、`completed_at`、`prompt`、`requester_source`、`requester_chat_context_json`、`seen_at`、`child_depth`、`agent_type`、`metadata_json`、`spawn_call_id`、`handoff_state_json`（jsonb）、`public_forget_confirmed_at`。

实测：主 agent 最近 8 条 spawn，7 条 completed、1 条 running（就是写本方案的这个子 agent）。`handoff_state_json` 是结构化的 handoff 状态——子 agent 跑完，结果以 handoff 推回父 agent，不是子 agent 直接给父 agent 发消息（见对比文档 §1.4 的会话行为验证）。

`agent.agents` 字段：`agent_id`（主键）、`id`、`session_id`、`kind`（默认 `'root'`）、`parent_id`、`parent_agent_id`、`root_session_id`、`request_id`、`model`、`status`、`depth`、`created_at`、`updated_at`、`last_assistant_message`、`seen_at_ms`、`prompt_floor_seq`、`ephemeral`、`last_assistant_resources`、`agent_type`、`presentation_root_session_id`、`spawn_metadata_json`、`originating_location_context_json`、`handoff_context_high_water_seq`。

**对应到 Morde**：Morde 有 `AgentInstanceID` / `AgentSessionID`（`Task` 上）与 `child_jobs`（`TaskSummary` 上），但没有一张独立的“派生记录”表。本方案不新建派生表——派生关系用 `Task` 的 `child_jobs` + 步骤的 `AgentID` 表达就够了（见 §3.2）；`handoff_state_json` 的等价物是 §4.4 的 handoff 事件。

### 2.8 事件总账：`runtime.events`

字段：`event_seq`（主键，自增）、`event_id` uuid、`event_kind`、`event_name`、`request_id`、`root_request_id`、`parent_request_id`、`transcript_surface`、`visibility`、`source`、`role`、`chat_kind`、`stream_lane`、`message_id`、`parent_message_id`、`reply_to_message_id`、`reply_target_message_id`、`parent_agent_id`、`agent_id`、`idempotency_key`、`display_text_ready`、`created_at`、`payload_json`、`chat_context_json`。

实测：检查角色下只看到两种 `event_kind`——`message`（8,432 条）和 `internal`（46 条）。工具调用事件不在这张检查视图里（见 2.9）。

设计上值得抄的两点：

- **`event_seq` 全局单调自增 + `idempotency_key` 唯一**：事件流的游标与去重就靠这两个字段。Morde 的 `task_events` 也有 `(task_id, sequence)`，但 sequence 是任务内自增；本方案的列表级订阅需要一个全局游标（见 §4.2）。
- **`visibility` + `transcript_surface` + `stream_lane`**：每条事件自带“能不能在对话流里显示、在哪个面上显示”——这正是 Morde 展示规则（任务卡不进对话流、审批卡可以进）的数据库版。Morde 的事件 payload 里没有 visibility 字段，P1 补（见 §3.3）。

### 2.9 查不到的东西（未找到 / 不可见）

以下都是查过但没查到的，写出来是为了防止后人误以为它们存在：

- **`runtime.tool_calls` 与 `runtime.tool_outputs` 在检查角色下是 0 行。** 两张表的字段是齐的（tool_calls：`tool_call_id`、`event_seq`、`call_id`、`tool_name`、`server_name`、`status`、`created_at`、`arguments_json`；tool_outputs：`tool_output_id`、`event_seq`、`call_id`、`status`、`created_at`、`output_text`、`error_text`），但 `count(*)` 都是 0，且按 agent 连 events 也是 0。可能的原因有两个：检查视图过滤了，或钻取数据根本不走这两张表、而是走 `context_items` / `events.payload_json`。**结论：不能把这两张表当成 Muse 钻取功能的存储证据。** 本方案给 Morde 设计的工具调用表（§3.1）是“按 Muse 的页面行为 + 这两张表的字段形状”反推的，不是“照抄 Muse 的表”——这一点要写清楚。
- **没有独立的“审批卡”表。** muse.db 里与审批相关的是 `runtime.checkout_spend_operations`（支付类审批）与权限审批存储（检查范围之外），没有一张“任务审批卡”表。Muse 的审批卡是对话内卡片 + 运行时 handoff，不是任务表里的一行。Morde 的 `PendingRequest` 表比 Muse 更结构化，保留它，不用学 Muse。
- **`agent.subagent_progress` 对 gate 子 agent 是 0 行**（字段：`progress_id`、`child_agent_id`、`event_seq`、`status`、`created_at`、`progress_text`）。进度更新不一定走这张表。Morde 不要照抄这张表——进度用步骤状态 + 事件流表达就够了。
- **成本金额字段未核实。** `agent.token_usage` 与 `agent.agent_message_token_usage` 两张表只读了 schema 索引里的简介，没有逐字段核实金额字段是否存在。本方案的成本设计（§3.4）按“token 数 × 单价”估算，不声称 Muse 是这么算的。
- **Muse 内部的推送协议（SSE / WebSocket / 长轮询）不可见。** muse.db 只能看到存储，看不到传输。本方案的 SSE 协议（§4.2）是给 Morde 新设计的，参考了 OpenClaw 的订阅机制（`Agent.subscribe(listener)`），不是从 Muse 数据库里查出来的。

### 2.10 Muse 概念模型四层 → Morde 的对应关系

| Muse 概念层 | Muse 的存储（实测） | Morde 的对应物 | 缺口 |
|---|---|---|---|
| 任务 | `activity_monitor_threads`（展示）+ `runtime.work_items`（执行） | `Task`（`types.go:344`，展示与执行合一） | 无缺口，Morde 字段更多 |
| 步骤 | `activity_monitor_thread_actions`（`agent_depth` 分组，`report` 为详情文本） | `Step`（`types.go:519`）+ 步骤详情接口 | 有缺口：步骤无执行者归属、无摘要字段、无起止时间（§3.2） |
| 工具调用 | 字段形状见 `runtime.tool_calls`，但实测 0 行，不可见 | **无表**：span 只有工具名，步骤详情经常 `not_recorded` | **最大缺口**：新建 `task_tool_calls` 表（§3.1） |
| 结果 | `runtime.tool_outputs`（字段形状）+ `actions.report` | 步骤详情 `input` / `result`（`schema.d.ts:10488`） | 有缺口：落盘率低，见 §3.2 |
| 待办 | `runtime.agent_todo_snapshots`（`items_json`，仅活 agent 有行） | `CurrentStep` / `StepCount` / `CompletedStepCount` | 无缺口，Morde 是任务内计数，够用 |
| 派生 | `agent.subagent_spawns`（`handoff_state_json`） | `child_jobs` + `AgentInstanceID` | 小缺口：handoff 结果要写成步骤事件（§4.4） |
| 定时任务 | `scheduler.jobs` + `scheduler.job_runs`（`request_id` 挂普通任务） | `GoalsAndSchedules` 的定时任务（不在任务列表） | 有缺口：列表加“预定”分组（§5.1） |

---

## 三、Morde 目标数据模型

设计原则：**只加一张新表（`task_tool_calls`），其余都是在现有结构上加字段**。Morde 已有的表不动结构、不改主键、不改现有字段的含义。

### 3.1 新表：`task_tool_calls`（工具调用记录）

一张任务的工具调用全记录。字段形状参考 Muse `runtime.tool_calls` + `runtime.tool_outputs`（两表合一，Morde 单表够用——一次调用一行，入参与出参同行，查详情不用 join）。

| 字段 | 类型 | 用途 |
|---|---|---|
| `id` | bigint，自增，主键 | 行号 |
| `task_id` | text，索引 | 属于哪个任务 |
| `step_id` | text，索引 | 属于哪个步骤 |
| `call_id` | text，唯一 | 工具调用的调用 id，与 span 的 `call_id` 一致 |
| `agent_id` | text | 哪个 agent 调的（主 agent / 子 agent 的 AgentInstanceID） |
| `agent_depth` | int | 0 = 主 agent，1 = 子 agent，照 Muse 的 `agent_depth` |
| `agent_label` | text | 展示用标签：MAIN / SUBAGENT 01 / SUBAGENT 02（按任务内首次出现顺序编） |
| `tool_name` | text，索引 | 工具名，如 `muse.exec`、`nanomuse_skill_read` |
| `server_name` | text，可空 | MCP server 名（Muse `tool_calls.server_name` 同款） |
| `status` | text | pending / running / success / failed / blocked（被审批拦下） |
| `arguments_json` | text | 入参 JSON，**脱敏后截断**：去密钥、去 token，最长 4 KiB；超了按头尾对半切（前 2 KiB + 后 2 KiB），中间接 `…[已截断 X 字符]…`（2026-12-01 拍板：数字不变，改切法） |
| `output_text` | text，可空 | 出参正文，截断到 8 KiB；超了按头尾对半切（前 4 KiB + 后 4 KiB），中间接 `…[已截断 X 字符]…`；全文走步骤输出分页接口按需取回，不在任务表里存全文（2026-12-01 拍板） |
| `output_digest` | text | 出参 sha256（全量出参的摘要，Muse `RequestDigest` 同款思路） |
| `error_text` | text，可空 | 失败时的错误原文（脱敏后），失败必填 |
| `error_stage` | text，可空 | 失败阶段，复用 `cloudDSHPreModelFailureStage` 那套阶段常量 |
| `started_at` / `finished_at` | timestamptz | 起止时间 |
| `duration_ms` | bigint | 耗时 |
| `cost_micros` | bigint，可空 | 本次调用成本（微单位），无可信来源时为空、页面渲染 unknown |
| `created_at` | timestamptz | 写入时间 |

**写盘点**：`server/internal/worker/cloud_dsh_executor.go`——工具执行完成（或失败、或被审批拦下）时写一行。**只写摘要，不写全量**：全量日志仍在日志系统里，任务详情只留能点开看的摘要。这是存储量与可钻取之间的取舍，也是 Muse `report` 字段的做法（短文本，不存全量输出）。

**迁移**：新表，空表上线，无历史数据迁移。旧任务的工具调用查不到——接受这个缺口，页面上对旧任务显示“该任务完成于记录上线前，无工具调用记录”（不要造假数据）。

### 3.2 `Step` 结构扩展（`server/internal/domain/task/types.go:519`）

现有 `Step` 有 ID、TaskID、Sequence、Attempt、Kind、Status、Title、Summary、FailureReason、Retryable、ToolCallKey、ToolName、RequestDigest、Phase、DetailState、CreatedAt。加：

| 新增字段 | 类型 | 用途 |
|---|---|---|
| `AgentID` | text | 这步是哪个 agent 做的（对应 Muse actions.`agent_id`） |
| `AgentDepth` | int | 0 / 1 / 2……（对应 Muse actions.`agent_depth`，分组就靠它） |
| `AgentLabel` | text | MAIN / SUBAGENT 01（展示用，后端算好，前端直接用） |
| `InputSummary` | text | 入参摘要（截断 2 KiB，头尾对半切 + 截断标记，见 §3.1），步骤详情 `input` 的轻量版 |
| `ResultSummary` | text | 出参摘要（截断 2 KiB，头尾对半切 + 截断标记，见 §3.1），步骤详情 `result` 的轻量版 |
| `ErrorText` | text，可空 | 失败原文（与 `task_tool_calls.error_text` 同源，步骤级冗余一份，列表不用 join 也能显示失败原因） |
| `ErrorStage` | text，可空 | 失败阶段 |
| `StartedAt` / `FinishedAt` | *time.Time | 起止时间（现在只有 CreatedAt，算不出耗时） |
| `DurationMs` | int64 | 耗时 |
| `CostMicros` | *int64 | 本步骤累计成本（子调用求和），空 = unknown |

**`DetailState` 的语义收紧**：现在是 available / not_recorded / expired / restricted，但 `not_recorded` 是默认值、出现得太多。改成：工具执行完成路径**必须**写 `InputSummary` / `ResultSummary`（§6 P0-1 的验收就是 `available` 覆盖率），`not_recorded` 只留给“执行器没走新路径”的旧步骤；`expired` 保留给摘要过期清理（P2 再做清理策略）。

### 3.3 `Task` 与事件的对照：哪些字段已有、哪些要加

| 需要的能力 | 现有字段 | 要加的 |
|---|---|---|
| 列表展示：标题、描述、状态、当前步骤、进度 x/y、时间 | `DisplayTitle`、`Objective`、`Status`、`CurrentStep`、`StepCount`、`CompletedStepCount`、`CreatedAt`、`UpdatedAt`（`types.go:344`） | 无。`TaskSummary`（`schema.d.ts:10126`）已全有 |
| 列表展示：执行者（谁在跑） | `AgentInstanceID`、`AgentSessionID` | 无 |
| 列表展示：子任务 | `child_jobs`（`TaskSummary` 上已有） | 无 |
| 步骤分组 | 无 | `Step.AgentID` / `AgentDepth` / `AgentLabel`（§3.2） |
| 工具调用钻取 | 无 | `task_tool_calls` 表（§3.1） |
| 失败详情 | `FailureReason`（一个字符串） | `Step.ErrorText` / `ErrorStage` + 失败事件 payload 写错误原文（§4.6） |
| 成本 | `Usage`（只有 token 数，无金额） | `model_price` 价格表 + `Usage` 加金额字段（§3.4） |
| 事件可见性 | 无（事件 payload 没有 visibility） | 事件 payload 加 `visibility`：`chat`（可进对话流，如审批卡）/ `task`（只在任务详情）/ `hidden`（仅内部）；P1 做 |
| 等待/唤醒 | `TaskWaitRegistration`（WakeEventTypes / RecheckAt / ExpiresAt）+ `WaitState` 六态 | 无结构新增；补 handoff 事件（§4.4） |
| 定时任务进列表 | 定时任务在 `GoalsAndSchedules` | 列表接口加“预定”分组聚合（§5.1），不新开表 |

### 3.4 成本：价格表 + 金额字段

Morde 现在无成本金额是结构性缺口（`ThisCostMicros` 注释已承认无可信来源）。本方案不发明“真实成本”，只做**估算成本**，页面上标“估算”：

- 新表 `model_price`（2026-12-01 拍板：从 2 个价目字段改成 6 个）：`model_id`、`input_price_hit`（命中缓存输入价）、`input_price_miss`（未命中缓存输入价）、`output_price`、`peak_multiplier`（峰时倍率）、`peak_window`（峰时窗口）、`retrieved_at`（取价日期）、`effective_from`（生效日期）、`currency`。初始值按 DeepSeek 官网 2026-12-01 的价目填（deepseek-flash V4.1-Flash-1017，非峰时：输入命中 $0.003 / 未命中 $0.15，输出 $0.60，每 1M tokens；峰时翻倍，峰时为周一至周五 01:00–04:00、06:00–10:00 UTC，不含中国法定节假日）。**每月复核一次官网价目**（DeepSeek 2026 年 8 月 16 日调过一次价，输出最多涨 371% 只提前 3 天通知；9 月 10 日 V4 Flash 退役）。没有价目时页面渲染 unknown。
- `model_call_ledger` 查询（`admin_console.go:113-176`）加金额计算：按调用时间判断峰时/非峰时、按缓存命中与否取价（输入命中价 / 未命中价分别算）；`model_call_ledger` 要先把缓存命中 token 数记下来，否则命中部分永远算贵。算出的金额写进 `Task.Usage` 的新增金额字段与 `task_tool_calls.cost_micros`。
- 审批卡 `ThisCostMicros` 从此取值；取不到时仍渲染 unknown（不要编一个数）。

---

## 四、后端设计

### 4.1 API 列表

现有接口（`server/internal/api/tasks.go:835-868`）保留，新增的标“新”：

| 接口 | 用途 | 备注 |
|---|---|---|
| `GET /tasks` | 任务列表 | 加 `?status=` 过滤与 `?group=scheduled` 预定分组（§5.1） |
| `GET /tasks/:id` | 任务详情头 | 已有 |
| `GET /tasks/:id/steps` | 步骤列表（含 `AgentDepth` / `AgentLabel` 分组字段） | 已有步骤详情接口，列表加分组字段 |
| `GET /tasks/:id/steps/:step_id` | 步骤详情 | 已有；`detail_state` 为 available 时返回 `InputSummary` / `ResultSummary` |
| `GET /tasks/:id/steps/:step_id/output` | 步骤输出分页（stdout / stderr，带 offset） | 已有，保留 |
| `GET /tasks/:id/tool-calls` | **新**：某任务的工具调用列表（按 step 分组，含状态、耗时、成本） | 分页，默认 100 条 |
| `GET /tasks/:id/tool-calls/:call_id` | **新**：单次工具调用钻取（入参、出参、错误原文） | 权限：仅任务 owner |
| `GET /tasks/:id/events` | 任务事件流（SSE） | 已有，改真推送（§4.2） |
| `GET /tasks/events` | **新**：列表级事件流（全部任务的状态变化，带全局游标） | 列表订阅用（§4.2） |
| `GET /tasks/scheduled` | **新**：预定任务列表（定时任务 + 下次触发时间） | 读 `GoalsAndSchedules` 的定时任务聚合 |
| `POST /tasks/:id/steps/:step_id/retries` | 步骤重试 | 已有 |
| `POST /tasks/:id/approvals/:approval_id/respond` | 审批响应 | 已有 `RespondToPendingRequest`；加超时与交回逻辑（§4.5） |

权限规则：所有任务接口只允许任务 owner（`Task.OwnerID`）访问；工具调用钻取（入参/出参含敏感内容）额外要求与任务同一会话；`output_text` 返回前脱敏（密钥、token 模式过滤）。

### 4.2 SSE 事件协议：从“每秒轮询数据库”改成“写后即推”

**现状**（对比文档 §2.3）：`streamTaskEvents`（`server/internal/api/task_events.go:20`）先 `ListEvents(after, 100)` 回放，再进循环——1 秒 ticker 轮询数据库 + 15 秒 keepalive。壳是 SSE，里子是轮询。

**目标协议**：

- **事件格式**：每条一行 `data: {json}`，JSON 字段：`event_id`（全局唯一）、`sequence`（任务内序号）、`global_seq`（全局单调序号，列表订阅的游标）、`task_id`、`type`（事件类型，见下）、`payload`、`created_at`。
- **事件类型**（都映射进 E08 九种本体，括号里是映射）：`task.created`（created）、`task.status_changed`（execution）、`task.step_started` / `task.step_finished`（execution）、`task.tool_call`（execution）、`task.approval_created` / `task.approval_responded`（approval）、`task.failed`（failure）、`task.completed`（delivery）、`task.recovered`（recovery）、`task.handoff`（execution，子 agent 结果回推，见 §4.4）。
- **推送时机**：事件写入 `task_events` 的同一事务里，把事件投进内存扇出中心（进程内 pub/sub）；订阅者立即收到，不等 ticker。**多副本部署时**：portal 只有一个实例跑（现状），进程内扇出够用；以后多实例再换成 Postgres `LISTEN/NOTIFY`（`NOTIFY task_events, '<global_seq>'`），接口不变。
- **断线重连**：客户端带 `?after=<global_seq>`；服务端先回放 `ListEvents(after, 100)`，再进实时流；游标过期（事件已被清理）发 `snapshot_required`，客户端重新拉全量快照。15 秒 keepalive 保留（`: ping`）。
- **列表级订阅**（`GET /tasks/events`）：同一协议，只推 `task.status_changed` / `task.created` / `task.completed` / `task.failed` 四种（步骤与工具调用事件不进列表流，省流量）；**只推当前登录用户（owner）自己的任务事件**（2026-12-01 拍板：不按全局推，也不按会话推——同一个人 PC + 手机两个会话都应实时更新；按 `Task.OwnerID` 过滤）；客户端收到后只刷新对应任务行。
- **兜底**：ticker 不删，改成 30 秒一次的“对账”——只检查“有没有漏推的事件”（比对 `global_seq` 连续性），有漏才补推。详情页现有的 1.5s/15s/5s/1s 轮询（`assistant-task-refresh.ts`）在 P0 之后只留断线兜底，正常不断线不轮询。

### 4.3 状态机

- **任务九态不动**：queued / running / waiting_user / pausing / paused / cancelling / completed / failed / cancelled（`types.go:14-27`）。
- **步骤状态**（新增，`Step.Status` 的取值收紧为）：pending / running / completed / failed / skipped / waiting_approval。原来 `Step.Status` 的取值没有明文收敛，本方案把它定死在这六个里。
- **工具调用状态**（`task_tool_calls.status`）：pending / running / success / failed / blocked（blocked = 被审批拦下未执行，与 failed 区分：blocked 不是错，是等批）。
- **终态规则**：任务终态（completed / failed / cancelled）后事件流返回 204 关闭（现状已有，保留）；终态任务的步骤与工具调用记录不再追加（写盘点在终态后拒绝写入，防脏数据）。

### 4.4 等待与唤醒：注册等待 + handoff 事件

Morde 已有 `TaskWaitRegistration`（WakeEventTypes / RecheckAt / ExpiresAt）与 `WaitState` 六态（prepared / active / ready / consumed / expired / superseded），机制与 Muse 的 handoff 同构。本方案只补三处：

1. **handoff 事件**：子 agent 跑完，父任务写一条 `task.handoff` 事件，payload 是结构化结果：`{child_agent_id, agent_label, status: completed/failed/interrupted, completed_at, result_summary, result_ref}`。父 agent 被唤醒后从这条事件读结果，而不是去翻子 agent 的全量日志。对应 Muse `subagent_spawns.handoff_state_json`。
2. **唤醒不轮询**：等待的任务由事件唤醒（`WakeEventTypes` 命中即 ready），`RecheckAt` 只作为“兜底闹钟”（到期还没等到事件才检查一次），不是主循环。现状的 `RecheckAt` 语义保留，但文档里写明它不是轮询间隔。
3. **超时处理**：`ExpiresAt` 到期按 `ExpiryAction`（resume / pause）执行，过期写一条 `task.recovered` 事件（recovery 本体），不要静默丢掉等待。

**并发上限**（参考 OpenClaw，不照搬数字）：OpenClaw `messages.queue` 是 lane-aware FIFO，每会话只允许一个活动 run，全局 main lane 受 `agents.defaults.maxConcurrent`（默认 `max(8, CPU×4)`）限流（移植研究报告 `report.md:123`）。Morde 的对应数是 2026-11-21 定好的 Broker“并行调度 max 10，有序补位”——**本方案取 Morde 自己的 10，不取 OpenClaw 的公式**；只抄“每会话一个活动 run”这一条：同一会话的新消息进合并队列，不另开 run（见 §4.7）。

### 4.5 审批卡：超时生效 + 分档

按已交付的设计文档实现，不再重新设计：`~/workspace/goals/morde-positioning-living-document/files/morde-approval-one-time-design.md`。

- **两档超时**（2026-12-01 拍板）：`newPendingApproval`（`task_execution_helpers.go:105`）与 workspace 写路径发卡点：`expires_at` 默认 24h；新增 `mobile_expires_at` 默认 **10 分钟**（原设计 120s；实测数据说人平均 3.5–7 分钟才看一条通知，120s 太短；10 分钟落在“几分钟内查看”区间，也对得上 approval-gate 插件“关键审批 10 分钟过期”的做法）。
- **手机交回**：手机端 10 分钟超时后，`RespondToPendingRequest` 对手机响应返回 CodeConflict 并标记 `handed_back: true`；手机 UI 灰化，PC 端置顶。
- **24h 超时**：到期走现有过期回路（status='expired'，decision='reject'，任务重排队，fail-closed）。
- **分档**（参考 OpenClaw，来源：2026-12-01 借鉴研究，OpenClaw `docs/tools/exec-approvals.md`）：审批分五档——deny（永远拒绝）/ allowlist（白名单直接放行）/ ask（要人批）/ auto（自动批，记账）/ full（全放行）。Morde 的 `TriggerRule`（host_sensitive_tool / external_mcp_tool / workspace_live_write / media_publish）映射到这五档：media_publish 固定 deny 档之外的最高档（要人批 + 两步确认）；其余三条默认 ask，allowlist 由用户逐条加。**无人应答 fallback deny**：超时未批 = 拒绝（与 24h 过期回路一致），永远不要默认放行。
- **高危两步确认**：服务端在发卡时算 `risk`（TriggerRule + 工具名对照高危清单）；高危卡片必须展开工具与理由才能确认（前端强制展开，不可一键过）。

### 4.6 失败处理：错误详情 + 重试梯子

- **错误详情**：`cloud_dsh_executor.go` 与交付失败路径（`task_terminal_delivery.go`）在失败事件 payload 里写错误原文（脱敏后）与失败阶段（`ErrorStage`）；`task_tool_calls.error_text` 与 `Step.ErrorText` 同源。验收：任务详情里失败步骤点开能看到错误原文与阶段。
- **重试梯子**（参考 OpenClaw，来源：已移植 Go 库 `morde-openclaw-go/attempt/attempt.go:28-29` 的五族决策表 + 每族计数器，以及 17 个冻结的 `FailoverReason` 拼写：timeout / overloaded / server_error / rate_limit / context_overflow / auth / auth_permanent / billing / format / model_not_found / route_unavailable / tls_certificate / session_expired / empty_response / no_error_details / unclassified / unknown）：
  - `rate_limit`：按服务商返回的 Retry-After 等，再试（Morde 已有重试梯子 E12，接入该分类）。
  - `context_overflow`：触发压缩（`CompactConversationSummary`），不直接重试。
  - `auth` / `auth_permanent` / `billing`：不重试，直接失败并写明原因（要用户处理：换 key / 充值）。
  - `timeout` / `overloaded` / `server_error`：指数退避重试，有上限（复用 E12 的梯子）。
  - `unknown` / `no_error_details`：先补错误详情（本节第一条），再按 `server_error` 处理——**不允许再出现只有 `category: unknown` 的失败**。
- **用户可见报错**：沿用 `muse-user-service-design.md` §4.3 的四种用户可见错误（用户可见报错率 ≤1% 的目标不变）；失败先写详情，再决定给用户看哪一句。

### 4.7 合并与队列：OpenClaw 三件套 + Morde 350ms 窗口

Morde 已有 350ms 聚合窗口（`ConversationRouteAggregationWindow = 350ms`，`conversation_route_worker.go:11`，2026-12-01 实测确认）。本方案不改窗口，只补窗口之外的两件（参考 OpenClaw `messages.queue`，来源：移植研究报告 `report.md:123`）：

- **collect 合并**：窗口内同话题消息合并为一次 follow-up turn（Morde 已有 `ValidConversationRouteAggregateIDs` 与模型侧 `aggregate_message_ids`，保留）。
- **debounce 500ms**：OpenClaw 默认 `messages.inbound.debounceMs = 500ms` 内批量。Morde 的 350ms 窗口是聚合窗口，500ms 是收件防抖——两者不是同一个东西：**本方案保留 350ms 聚合窗口，新增 500ms 收件防抖**（500ms 内到的消息先攒着，一起进聚合判断）。
- **队列满 `drop: summarize`**：OpenClaw `messages.queue.cap` 默认 20，满时 `drop: summarize`（丢最旧并以摘要注入一次合成 follow-up）。Morde 的合并队列加同样的 cap：20 条，满时丢最旧、把摘要作为一条合成消息注入（不要静默丢）。**cap 20 不变**（2026-12-01 拍板：OpenClaw 给这个形状的生产默认值，Morde 还有 350ms 聚合窗口先合并一轮，余量很足）；补一条指标：每次 drain 记队列深度，深度到过 20 就告警——一个月都没碰到 20，20 就是够的；碰到了先查堆积原因，不要直接调大。

---

## 五、前端设计

### 5.1 任务列表（三页之一）

**位置**：PC 端 Portal 侧边栏任务面板（`web/portal/src/routes/Assistant.tsx`，`taskPanelOpen` / `taskPanelTab`）；iOS 端任务 tab。两端同一份数据、同一份分组逻辑，只改排版（PC 侧边栏宽栏，iOS 全屏列表）。

**分组**（按顺序）：

1. **进行中**（置顶）：状态 running / waiting_user 的任务，按更新时间倒序。
2. **今天**：当天已完成 / 失败 / 取消的任务，按完成时间倒序。
3. **更早**：今天之前的，按天折叠。
4. **预定**：定时任务（`GET /tasks/scheduled`），每条显示标题 + 下次触发时间 + 启用状态；点进去看的是该定时任务最近一次运行的任务（通过 `job_runs.request_id` 跳转）。

**列表项字段**（`TaskSummary` 已有，直接用）：标题（`display_title` / `objective`）、一句话描述（`objective` 截断一行）、状态（status 文案 + 颜色）、当前步骤（`current_step`）、进度（`completed_step_count` / `step_count`，如 3/5 步）、时间（`updated_at`）、等待原因（`waiting_reason`，waiting_user 时显示）。

**实时更新**：列表订阅 `GET /tasks/events`（§4.2）；收到 `task.status_changed` 只刷新对应行，不整列表重拉。**停掉 `assistantTaskListInterval` 的 5s/30s 轮询**（`assistant-task-refresh.ts`）；断线时按 `after` 游标重连，重连失败才退回 30s 轮询兜底（兜底要有日志，方便发现推送坏了）。

### 5.2 任务详情（三页之二）

**位置**：同一任务面板内选中的任务（`taskDetailTaskID`，Assistant.tsx:2659）。PC 端在侧边栏内展开，iOS 端全屏。

**顶部**：状态（进行中 / 已完成 / 失败 / 等用户）+ 标题 + 一句话描述 + 时间 + 成本累计（有就显示，无就显示 unknown）+ 进度（x/y 步）。

**步骤时间线**（核心改动）：

- **按执行者分组**：MAIN 一组，SUBAGENT 01、SUBAGENT 02 各一组；组内按 `action_index` / `Sequence` 排序。分组字段用 `Step.AgentDepth` + `AgentLabel`（后端算好，前端直接按 `AgentLabel` 分组）。
- **每步一行**：标题 + 描述 + 状态勾（✓ 已完成 / ◌ 进行中 / ✗ 失败 / ⏸ 等审批）；失败的步标题后跟一句错误摘要（`ErrorText` 截断 60 字）。
- **点开一步**：展开后先看到该步的工具调用列表（工具名 + 状态 + 耗时 + 成本），再点开一次工具调用看到入参摘要、出参摘要、错误原文（失败时）。步骤输出（stdout / stderr）仍在现有的输出分页接口里，不挪位置。
- **审批中的步**：显示审批卡片（标题、操作、影响、成本、触发规则），高危卡片强制展开工具与理由（§4.5）。

**实时更新**：复用现有 `fetch(/api/tasks/{id}/events?after={cursor})` 流式读（Assistant.tsx:2527），收到事件后作废对应 react-query 缓存；断开后 1500ms 重连（`resync(1500)`，保留）。详情页的 1.5s/15s/5s/1s 轮询在 P0 之后只留断线兜底。

### 5.3 工作项详情（三页之三）

**位置**：任务详情内选中的步骤（`taskDetailStepID`，Assistant.tsx:2660；渲染组件 `TaskStepDetails`，Assistant.tsx:1591）。

- 现有内容保留：步骤基本信息、输出分页（stdout / stderr，带 offset）。
- 新增一栏“工具调用”：该步骤的 `task_tool_calls` 列表（`GET /tasks/:id/tool-calls?step_id=`），每行工具名 + 状态 + 耗时 + 成本；点开看入参/出参/错误原文（`GET /tasks/:id/tool-calls/:call_id`）。
- `detail_state` 为 `not_recorded` 的步骤显示“该步骤完成于记录上线前，无工具调用记录”，不要显示空白。

### 5.4 展示规则（2026-11-21 定稿，重申一遍）

- 主对话只出最终结果；任务卡、状态条、任务入口行不进对话流。
- 审批卡例外：MCP Apps 交互式审批卡同时进对话流和审批区（2026-11-25 R22 结论）。
- PC 与 iOS 同一份 agent 逻辑、同一份 API，只改显示（PC 侧边栏宽栏 + 详情并排，iOS 全屏单列）。

---

## 六、分阶段实施

### P0：任务详情能看到完整过程 + 列表实时动起来

| # | 做什么 | 改哪里 | 验收标准 |
|---|---|---|---|
| P0-1 | 工具调用落库 | 新表 `task_tool_calls`（§3.1）；`cloud_dsh_executor.go` 执行完成路径写盘；`cloud_dsh_observability.go` 的 `startToolCallTrace`（:229）与 `startModelCallTrace`（:207）加参数/结果摘要 | 任务详情里点开任意一个工具步骤，能看到工具名、入参摘要、出参摘要；失败步骤能看到错误原文 |
| P0-2 | 步骤加执行者归属与摘要 | `types.go:519` 的 `Step` 加 `AgentID` / `AgentDepth` / `AgentLabel` / `InputSummary` / `ResultSummary` / `ErrorText` / `ErrorStage` / `StartedAt` / `FinishedAt` / `DurationMs` / `CostMicros`；`detail_state` 为 available 的步骤占比可度量 | 抽查最近 10 个已完成任务，`available` 的步骤占比可度量且逐周上升 |
| P0-3 | 事件流改真推送 | `server/internal/api/task_events.go`：内存扇出中心 + `global_seq` 全局游标 + `GET /tasks/events` 列表流；30 秒对账 ticker | 任务状态变化 1 秒内出现在列表里；列表页无定时轮询请求（网络面板验证） |
| P0-4 | 列表停轮询、详情按执行者分组 | `Assistant.tsx` 任务面板按 `AgentLabel` 分组渲染；`assistant-task-refresh.ts` 停掉列表 5s/30s 轮询，详情轮询只留断线兜底 | 列表无定时请求；含子 agent 的任务详情里步骤按执行者分组显示 |
| P0-5 | 审批卡超时生效 | 按设计文档 `morde-approval-one-time-design.md`（2026-12-01 拍板：手机交回 120s 改成 10 分钟）：`newPendingApproval`（`task_execution_helpers.go:105`）设 `expires_at` 24h + `mobile_expires_at` 10 分钟；`RespondToPendingRequest` 手机过期返回 CodeConflict + `handed_back: true` | 造一张测试审批卡，短超时后自动变 expired、任务重排队；手机端超时后卡片灰化、PC 端置顶 |
| P0-6 | 失败带错误详情 | `cloud_dsh_executor.go` 与 `task_terminal_delivery.go`：失败事件 payload 写错误原文 + `ErrorStage` | 任务详情里失败步骤点开能看到错误原文与阶段；不再出现只有 `category: unknown` 的失败 |

### P1：成本、可见性、评审、日志

| # | 做什么 | 改哪里 | 验收标准 |
|---|---|---|---|
| P1-1 | 成本金额 | 新表 `model_price`；`admin_console.go:113-176` 的 ledger 查询加金额计算；`Task.Usage` 加金额字段；`task_tool_calls.cost_micros` 求和 | 任务详情显示累计成本（标“估算”）；审批卡不再渲染 unknown（有价目时） |
| P1-2 | 模型输出明文（或解密查看） | `conversation_summaries.go`、`model_usage_terminal_delivery.go`：给任务详情加一个需授权的解密查看接口——**仅任务 owner**，页面默认只显示脱敏摘要，点“查看明文”才解密显示，**每一次揭示写一条审计日志**（谁、什么时候、哪次调用）；管理员也只能看摘要；`task_tool_calls` 落库前先脱敏（2026-12-01 拍板） | 任务 owner 点开一次模型调用，能看到 prompt 与回复明文；审计日志里能查到每一次揭示；含密钥的工具调用在任务表里存的是脱敏后的版本 |
| P1-3 | 事件可见性 | 事件 payload 加 `visibility`（chat / task / hidden）；前端按 visibility 决定进不进对话流 | 审批卡事件 visibility=chat，其余任务事件 visibility=task；对话流里不再出现任务卡 |
| P1-4 | 任务链接日志 | 日志写出时带 `task_id` 字段并建索引；任务详情页加“日志” tab，按 task_id 查 | 任一任务详情里能看到该任务的日志行 |
| P1-5 | 验证评审跑起来 | 独立验证者（E09 已实现）接线到任务终态：任务完成即触发一次评审，结论写回 `result_review`，失败评审写错误细节（与 P0-6 同一机制） | 出现第一条状态不是 pending 的评审 |
| P1-6 | 预定任务进列表 | `Assistant.tsx` 任务面板加“预定”分组；`GET /tasks/scheduled` 聚合 `GoalsAndSchedules` 的定时任务 | 定时任务出现在任务列表的“预定”分组里，带下次触发时间 |

### P2：恢复审计、裁剪、清理

| # | 做什么 | 改哪里 | 验收标准 |
|---|---|---|---|
| P2-1 | 任务恢复路径审计 | `cloud_dsh_executor.go` 的恢复路径 + `RespondToPendingRequest`：恢复后重新校验审批绑定（TaskRevision + OperationKey），未批的不执行（Mastra 1.85.0 同类漏洞，2026-12-01 日报灵感） | 构造一个“任务等待唤醒后恢复”的用例，确认未批的工具调用不会被执行 |
| P2-2 | 上下文裁剪两档 | 参考 OpenClaw 会话裁剪（来源：2026-12-01 借鉴研究，`docs.openclaw.ai/concepts/session-pruning`）：soft-trim（留头尾、中间 `...`）再 hard-clear（占位符）；最近 3 轮工具结果不动；裁剪只在内存里做，不改数据库原文 | 压缩后任务详情仍能点开看到最近 3 轮工具结果；数据库原文未被改写 |
| P2-3 | 交接包预算 | 参考 OpenBot 交接包预算（来源：2026-12-01 借鉴研究，`docs.openclaw.ai` 体系内的 `providers.md`：32,000 字符固定切分 = 24,000 最近消息 / 4,000 旧摘录 / 2,000 工作步骤 / 2,000 指令引用；被砍原文用按需取回） | 子 agent 交回的包超过预算时自动切分，缺的部分能按需取回 |
| P2-4 | 摘要过期清理 | `DetailState.expired` 的清理策略（2026-12-01 拍板，分两档）：出参正文（`output_text`）热存 **30 天**，到期清理；摘要（`output_digest`）+ 错误原文（`error_text`）留到 **90 天** | 30 天前的任务详情出参正文显示“已过期清理”；90 天前的任务详情仍能看到工具名与错误原文 |
| P2-5 | 列表筛选与置顶 | `Assistant.tsx` 任务面板：状态筛选 + 进行中置顶 | 列表可按状态过滤，进行中的任务排在前面 |

---

## 七、迁移与风险

### 7.1 数据迁移

- **新表空上线**：`task_tool_calls`、`model_price` 都是新表，无历史数据要迁。
- **旧任务**：旧任务的步骤没有 `AgentDepth` / `InputSummary` 等新字段，读接口返回空值，前端显示“该任务完成于记录上线前，无工具调用记录”。**不要给旧任务造假数据**。
- **旧步骤的 `DetailState`**：已是 `not_recorded` 的保持不变；新路径写盘后新步骤才变 `available`。
- **迁移号**：新表用一个新 migration（号段按发布时的最新号顺延，不要复用对比文档里提过的旧号）；`Step` 加字段如果是 Go struct 扩展、不动表结构，则不需要 migration——以实际存储为准：步骤详情若存在独立表，加字段要 migration；若存在事件 payload 里，则不用。

### 7.2 最大的三个风险

1. **记录量暴涨**。每个工具调用多写一行 + 摘要，任务量上来后 `task_tool_calls` 会是增长最快的表。应对：入参 4 KiB / 出参 8 KiB 截断是硬上限；摘要 90 天过期清理（P2-4）；表按 `task_id` 分区留接口（先不做，真到量了再做）。
2. **真推送改坏，列表不同步**。内存扇出中心一旦丢事件，列表就停在旧状态，比轮询更难发现。应对：30 秒对账 ticker 保留（§4.2）；`global_seq` 连续性校验，断了就 `snapshot_required` 全量重拉；上线第一周保留“列表轮询兜底开关”（配置项，默认关，出问题 1 分钟能开回来）。
3. **成本是估算，不是实测**。`model_price` 靠人填单价，填错了成本就错了，审批卡上的金额会误导决策。应对：页面上所有成本都标“估算”；单价表改动记审计日志；审批卡金额旁边显示“按当前单价估算”。

---

## 八、已拍板的问题（2026-12-01，用户已同意）

以下七项原为待确认问题，2026-12-01 已按 `morde-task-feature-7-decisions.md` 拍板，正文已按拍板结果修改：

1. **截断长度**：入参 4 KiB / 出参 8 KiB 不变，改切法——头尾对半切 + `…[已截断 X 字符]…` 标记，全文走步骤输出分页接口按需取回。
2. **保留期**：总共 90 天不变，分两档——出参正文热存 30 天，摘要 + 错误原文留到 90 天。
3. **成本单价**：按 DeepSeek 官网 2026-12-01 现价填（deepseek-flash：输入命中 $0.003 / 未命中 $0.15，输出 $0.60，非峰时；峰时翻倍）；`model_price` 表 6 个价目字段 + 取价日期，每月复核一次。
4. **明文查看范围**：仅任务 owner，点“查看明文”才揭示，每次揭示写审计日志；管理员也只能看脱敏摘要；落库前先脱敏。
5. **列表事件流范围**：按 owner 过滤，不按全局、也不按会话。
6. **审批卡超时**：24h 总超时不变；手机交回 120s 改成 10 分钟（原审批设计文档 `morde-approval-one-time-design.md` 里的 120s 同步改成 10 分钟）。
7. **合并队列 cap**：20 不变，drop=summarize 不变；加队列深度指标，满过就告警。

---

## 来源清单

- **muse.db 实测（2026-12-01，只读 SELECT）**：`activity.activity_monitor_threads`（739 条：734 finished + 5 active）、`activity.activity_monitor_thread_actions`（37,986 条：37,571 success + 415 failed；部署任务 30 步，`agent_depth` 0/1 分组，`section_*` 全空）、`activity.activity_monitor_thread_sections`（部署任务 0 行）、`activity.activity_monitor_runtime_work_threads`（部署任务 0 行）、`runtime.work_items`（28,089 条，状态分布见 §2.4）、`runtime.agent_todo_snapshots`（全表 4 行；主 agent rev 421）、`agent.subagent_spawns`（主 agent 最近 8 条：7 completed + 1 running）、`scheduler.jobs`（morde-daily-check / expression-daily-topic / shengyi-600183-price-watch 三条已核实）、`runtime.events`（检查角色下仅 message 8,432 + internal 46）、`runtime.tool_calls` / `runtime.tool_outputs`（检查角色下 0 行）、`agent.subagent_progress`（gate 子 agent 0 行）。字段名以 `/opt/muse/skills/muse_db/references/` 的 schema 文档为准。
- **对比文档**：`~/workspace/goals/morde-positioning-living-document/files/muse-task-feature-vs-morde-sidebar.md`——Muse 页面行为（截图）、Morde 现状（5790c9e4：`types.go:344/519/653/888`、`event_kind.go:16-23`、`cloud_dsh_observability.go:207/229`、`tasks.go:835-868`、`task_events.go:20`、`Assistant.tsx` 任务面板、`assistant-task-refresh.ts`、`schema.d.ts:10126/10488`、`TaskObservation.tsx`）、P0/P1/P2 差距清单。
- **OpenClaw / OpenBot（2026-11-26 移植研究 + 2026-12-01 借鉴研究）**：`messages.queue`（steer/followup/collect/interrupt、debounceMs 500ms、cap 20、drop summarize/old/new；`report.md:123`）、`runPreparedEmbeddedLoop` / `runEmbeddedAttempt` / `runAgentLoop`（同报告）、`Agent` 方法（prompt/continue/steer/followUp/abort/waitForIdle/reset/subscribe；同报告 `report.md:138`）、审批五档 deny/allowlist/ask/auto/full + 无人应答 fallback deny（OpenClaw `docs/tools/exec-approvals.md`，2026-12-01 研究核实）、会话裁剪 soft-trim 再 hard-clear（`docs.openclaw.ai/concepts/session-pruning`，2026-12-01 研究核实）、交接包 32,000 字符切分（OpenBot `providers.md`，2026-12-01 研究核实）。
- **已移植 Go 库**：`~/workspace/morde-openclaw-go/`——`attempt/attempt.go:28-29`（五族决策表 + 每族计数器）、`attempt.go:72-102`（17 个冻结的 `FailoverReason` 拼写）、`policy/before_tool_call.go`（七步 before_tool_call 钩子：基线→派生参数→受信策略→普通钩子→审批决议）、`queue/queue.go`（SessionMailbox / lane admission）。
- **Morde 已交付的设计文档**：`~/workspace/goals/morde-positioning-living-document/files/morde-approval-one-time-design.md`（审批卡两档超时 + 高危两步确认 + 元数据审计）；`muse-user-service-design.md` §4.3（四种用户可见错误）。
