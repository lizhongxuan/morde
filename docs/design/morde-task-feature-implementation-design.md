# Morde 任务功能与任务动态侧栏设计

在 PC 对话右侧，用户先看到哪件事需要自己处理、哪件事正在进行。打开任务看当前进展或结果，再打开工作项看依据。列表、任务详情和工作项详情共用一个栏位。 [可点击的侧栏设计稿](Morde-任务动态设计稿.html) · [分阶段实施清单](morde-task-feature-implementation-todo.md)

## 一、目标与现状

| 用户要做的事 | 当前仓库已有 | 此次设计补齐 |
|---|---|---|
| 找到任务 | 账号和会话任务列表、状态筛选、分页、PC 任务动态入口 | 首屏优先待处理和进行中，保证较早创建的活动任务也能排到前面 |
| 了解进度 | 任务快照内含步骤、执行者树和当前用户可用的操作，PC 已按主助手、协作助手展示活动 | 精简每行文字，稳定按钮位置，保留归属、等待原因及明确的返回路径 |
| 核验工作 | 工具步骤已有调用标识、加密详情、部分命令输出分页。活动记录有独立的分页接口 | 对实际缺失的调用补记脱敏摘要和失败阶段，按已有来源打开 |
| 跟进变化 | 单任务有 SSE，服务端每秒查库。PC 还定时刷新账号列表、待处理任务、会话任务和活动记录 | 账号变更可续传，提交后推送，健康连接下停掉已被覆盖的列表轮询 |
| 作出决定 | 审批按请求版本与任务授权提交，已有到期处理路径 | 新卡统一设期限、手机到点交回 PC，高风险操作先审阅再确认 |

核对基线为 2026-12-02 本地 release 工作树，基线提交 `7fe822d7f`。上述“已有”指可在代码或接口契约中定位，实际客户端验收逐项记入 TODO。PC 入口为 `morde-pc` 对话工作区，iOS 使用原生任务界面，服务端继续使用 DSH。原会话保留交付结果、核验依据和必要的审批或追问，过程记录由侧栏承载。 [任务 API](../../server/openapi/portal.yaml) · [PC 内嵌任务面板](../../web/portal/src/routes/Assistant.tsx) · [iOS 客户端](../../clients/nanoMuse/android/src/ios/Morde/MordeApp.swift)

## 二、Muse 对照依据

原作者 2026-12-01 的只读查询记录了 739 条展示任务、37,986 条展示步骤和 28,089 条执行工作项。仓库内另一份导出分别有 529、23,730 和 20,352 条。下列明细沿用原查询的统计口径。展示线程、执行工作项和定时定义之间的区分，用于解释页面层级。 [仓库内的对照数据](../muse-data/README.md)

<details>
<summary>展开历史查询记录与可见范围</summary>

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

部署样例的旧笔记记为 30 步，分项却记为 11、12、9 步，合计 32。仓库导出中没有该线程，无法复算。可保留的观察是同一深度出现了不同的 agent，且样例未使用 sections。以下设计按执行者身份分组。

**`report` 字段是步骤点开后的详情文本**（必填 text）。截图里点开步骤看到的描述，来源就是 `title` + `subtitle` + `report` 这一组字段——这是可观察到的对应关系；`report` 是否还承载工具调用的原始输出，本次没有取内容核实，写为推断。

原记录中有 415 条失败的 action。步骤失败和整项任务的终态可以分别记录。

### 2.4 工作项表：`runtime.work_items`

字段（schema 文档原文）：`work_id`（主键）、`root_work_id`、`parent_work_id`、`request_id`、`root_session_id`、`session_id`、`agent_id`、`root_message_id`、`stream_owner_message_id`、`source`、`request_origin`、`work_class`、`transcript_surface`、`state`、`phase`、`subphase`、`priority`（默认 0）、`preemptibility`、`deadline_at`、`heartbeat_at`、`lease_owner`、`retry_policy_json`、`metadata_json`、`terminal_reason`、`terminal_detail`、`diagnostic_json`、`created_at`、`updated_at`、`terminalized_at`。

实测状态分布（28,089 条）：completed 27,512、failed 240、cancelled 208、queued 54、timed_out 36、merged 32、interrupted 4、running 2、waiting_for_tool_dispatch 1。

工作项中与 Morde 对照的三个字段组合如下。

- `parent_work_id` / `root_work_id` 提供工作项层级。Morde 的子任务和任务内执行者在不同维度表达。
- `lease_owner` / `heartbeat_at` 描述认领与心跳。Morde 已有任务租约。
- `terminal_reason` / `terminal_detail` 将终态与原因分开。Morde 展示可用的失败阶段和受权摘要，见 §4.6。

### 2.5 待办快照：`runtime.agent_todo_snapshots`

字段：`conversation_id` + `agent_identity`（联合主键）、`items_json` text（必填，默认 `'[]'`）、`revision` bigint、`updated_at_ms` bigint、`continuation_key` text（可空）、`continuation_generation` bigint、`continuation_reminders` smallint。

实测：**全表只有 4 行**。主 agent `983318bc-…` 有一条，`revision` 421，`continuation_generation` 414。`items_json` 是 JSON 数组，形如：

```json
[{"text": "查 Muse 真实数据（muse_db）：任务/执行/工具调用/消息/定时任务的表和字段", "status": "in_progress"},
 {"text": "复用对比文档结论，缺失处用 OpenBot/OpenClaw 机制补齐", "status": "pending"}]
```

这四行能证明当时存在当前待办快照。其生命周期、任务结束后的删除时机，以及完整步骤历史能否从快照恢复，都无法由单次计数确定。

### 2.6 定时任务：`scheduler.jobs` + `scheduler.job_runs`

`scheduler.jobs` 字段：`job_id`（主键）、`is_heartbeat`、`source_path`、`source_hash`、`schedule_kind`、`enabled`、`schedule_expr`、`timezone`（默认 UTC）、`retry_on_failure`、`max_retries`、`delivery_targets_json`、`next_run_at`、`next_run_at_utc`、`last_run_at_utc`、`last_success_at_utc`、`last_status`、`consecutive_failures`、`updated_at_utc`、`created_at`、`updated_at`、`blocked_reason`、`blocked_dependency`、`blocked_at_utc`、`next_blocked_probe_at_utc`、`device_authority_hash`、`device_read_checkpoints_json`、`public_ref`。

实测（用户面前的三条，都是 enabled 且 `last_status = succeeded`）：

- `morde-daily-check`：`daily@09:39:00`，时区 `@user.current`
- `expression-daily-topic`：`daily@09:39:00`，时区 `@user.current`
- `shengyi-600183-price-watch`：`daily@15:39:00`，时区 `Asia/Shanghai`

另外 `feed-pulse-00`～`feed-pulse-17` 是每小时的内部任务。截图里“3项预定任务”的“3”，对应的是用户面前的定时任务数（推断：morde-daily-check、expression-daily-topic、生益盯盘这三条；feed-pulse 是内部任务，不计入）。

`scheduler.job_runs` 字段：`run_id`（主键）、`job_id`、`job_definition_id`、`request_id`、`scheduled_for`、`scheduled_for_utc`、`trigger_reason`、`started_at`、`finished_at`、`status`、`result_summary`、`error_text`、`attempt`、`worker_phase`、`worker_phase_attempt`、`worker_agent_id`、`worker_boot_generation`、`worker_claimed_at_utc`、`worker_execution_timed_out`、`worker_history_agent_id`、`product_endpoint_deadline_at_ms`、`presentation_locale`、`onboarding_tour_body`、`pending_terminal_result_json`、`worker_approval_wait_json`、`device_read_state_json`、`device_snapshot_hash`、`device_authority_hash`、`worker_timeouts_json`、`connection_origin_json`、`recovery_not_before_utc`、`recovery_backoff_secs`、`notification_policy_json`。

定时定义与每次运行分别存储。Morde 的可跳转依据是运行返回的 task_id，见 §4.1。

### 2.7 派生与 handoff：`agent.subagent_spawns` + `agent.agents`

`agent.subagent_spawns` 字段：`spawn_id`、`parent_agent_id`、`child_agent_id`、`parent_message_id`、`parent_request_id`、`root_request_id`、`root_message_execution_id`、`request_id`、`created_at`、`status`、`deferred_terminal_status`、`final_response`、`completed_at`、`prompt`、`requester_source`、`requester_chat_context_json`、`seen_at`、`child_depth`、`agent_type`、`metadata_json`、`spawn_call_id`、`handoff_state_json`（jsonb）、`public_forget_confirmed_at`。

实测：主 agent 最近 8 条 spawn，7 条 completed、1 条 running（就是写本方案的这个子 agent）。`handoff_state_json` 是结构化的 handoff 状态——子 agent 跑完，结果以 handoff 推回父 agent，不是子 agent 直接给父 agent 发消息（见对比文档 §1.4 的会话行为验证）。

`agent.agents` 字段：`agent_id`（主键）、`id`、`session_id`、`kind`（默认 `'root'`）、`parent_id`、`parent_agent_id`、`root_session_id`、`request_id`、`model`、`status`、`depth`、`created_at`、`updated_at`、`last_assistant_message`、`seen_at_ms`、`prompt_floor_seq`、`ephemeral`、`last_assistant_resources`、`agent_type`、`presentation_root_session_id`、`spawn_metadata_json`、`originating_location_context_json`、`handoff_context_high_water_seq`。

### 2.8 事件总账：`runtime.events`

字段：`event_seq`（主键，自增）、`event_id` uuid、`event_kind`、`event_name`、`request_id`、`root_request_id`、`parent_request_id`、`transcript_surface`、`visibility`、`source`、`role`、`chat_kind`、`stream_lane`、`message_id`、`parent_message_id`、`reply_to_message_id`、`reply_target_message_id`、`parent_agent_id`、`agent_id`、`idempotency_key`、`display_text_ready`、`created_at`、`payload_json`、`chat_context_json`。

实测：检查角色下只看到两种 `event_kind`——`message`（8,432 条）和 `internal`（46 条）。工具调用事件不在这张检查视图里（见 2.9）。

设计上值得抄的两点：

- 原笔记记录了事件顺序及幂等键。Morde 单任务使用任务内 sequence，账号列表使用独立游标，见 §4.2。

### 2.9 查不到的东西（未找到 / 不可见）

下列内容记录的是当时检查角色的可见范围。

- `runtime.tool_calls`、`runtime.tool_outputs` 在当次查询均为 0 行。schema 记录了调用 ID、工具名、入参、状态、输出与错误等字段。空视图无法证明 Muse 钻取页面的取数路径。
- 当时未观察到通用任务审批卡表。检查范围包含支付审批 `runtime.checkout_spend_operations`。Morde 沿用自己的 PendingRequest。
- `agent.subagent_progress` 在 gate 子助手样例上为 0 行。成本金额字段和内部推送协议均未核实。

</details>

## 三、记录与权限

### 3.1 工具调用与输出

一次已记录的工具调用已有一个工具步骤。`task_steps` 的唯一键是 `(task_id, agent_session_id, tool_call_key)`，`task_step_details` 以任务和步骤作主键，加密内容绑定 owner、任务、步骤和修订。P0 在现有 Broker 记录路径补缺，不另建平行的 `task_tool_calls` 总账。重复回报更新同一调用，服务端许可的重试保留独立 attempt 及来源步骤。审批阻拦、已派发、已成功、执行结果未知分别保存各自已知的事实。 [现有表和约束](../../server/migrations/00194_task_execution_activity.sql) · [工具步骤摘要和加密](../../server/internal/app/task_step_detail.go)

入参摘要最多 4 KiB，出参预览最多 8 KiB。先按工具允许展示的字段生成摘要并脱敏，再按 UTF-8 字节截断。标记 `…[已截断 X 字符]…` 计入上限，剩余预算平分给头尾，切在完整字符边界，X 为实际省略的字符数。既有命令输出分页只提供完整采集并授权的 stdout/stderr，当前保留 24 小时。其他记录按各自的内容接口和可用状态读取。 [命令输出契约与保留期](../../server/internal/app/task_step_output_capture.go)

### 3.2 步骤与执行者

任务快照已有 `steps[].agent_id`、`agents[].id/parent_id`、`phase`、`summary`、`detail_state`。复用执行者树与稳定标识，保留同层多个助手、嵌套助手以及“归属未确认”。服务端有依据时才附用时、失败阶段和脱敏原因。已保存的步骤、计划、对话与回传各自保持来源内的顺序，跨来源用保存时间近似排列。有 `step_id` 的同一工具记录仅出现一次。 [活动读取](../../server/internal/api/task_activity_records.go) · [步骤与执行者契约](../../server/openapi/portal.yaml)

### 3.3 详情可用性与保留期

| 服务端事实 | 展示与读取 |
|---|---|
| `available` | 只呈现可读字段。有完整捕获凭据时才给“查看完整输出” |
| `not_recorded` | “这一步没有保存详情”。单凭空值无法判断发生年代 |
| `expired` | “详情已过期”。仍有权限且未过期的摘要可单独查看 |
| `restricted` 或权限撤销 | 按既有权限投影显示不可用状态或移除条目，清除已失权的内容和在途响应 |
| 加载中、断线或分页不完整 | 保留仍获授权的上次状态并提示更新时间，给出重连或重试入口 |

新记录从完成时间起计，未终结步骤的保留时钟从终结时启动。出参预览在第 30 天到期，脱敏错误及摘要指纹在第 90 天到期。以读时校验保证到点即不可读，后台分批清理密文及冗余投影，保留任务、步骤状态和既有验证凭据。两个期限只适用于此次新增的内容，命令输出捕获、审计及原会话各自沿用已有保留期。

### 3.4 费用与模型正文

P1 沿用项目费率快照及模型账本，记录供应商、模型版本、币种、每百万 token 的命中输入价、未命中输入价、输出价，以及峰时倍率、窗口、取价及生效时间。用调用发生时的价格和已结算用量估算，每个账本调用仅计一次。费用不可归属时留空，审批卡需要表达费用风险时写“费用暂无法估算”。估算金额与可操作审批的授权分别判断。 [项目费率模型](../../server/internal/domain/project/budget.go) · [服务端费率来源](../../server/internal/app/project_budget_rates.go)

模型网关现有账本只记录用量等元数据。P1 的“查看明文”依赖合法留存、可定位到该调用的用户可见输入和回复。本人每次主动揭示都须通过 owner 及当前资源授权核验，并先成功记录谁查看了哪次调用。仅有指纹时显示“未保存可查看的正文”。管理员常规视图只见脱敏摘要。工具参数、原始错误、凭据以及模型私有内容不进入列表事件、Trace 或原始日志。 [模型接口与公开事件字段](../../server/openapi/portal.yaml) · [遥测约束](../../server/AGENTS.md)

## 四、后端契约

### 4.1 页面取数

以下路径均含真实的 `/api` 前缀。拟改字段保持可选，原有调用方可继续使用原响应。

| 用途 | 现有或拟改接口 | 约定 |
|---|---|---|
| 账号列表 | 已有 `GET /api/tasks` 支持 `status` 与游标，拟增 `view=activity` | 新视图在服务端按 §5.1 分组排序后分页，返回动作提示、单句安全摘要、任务内事件序号及首屏列表水位 `event_cursor`。分页游标与实时水位各自使用 |
| 会话、详情 | 已有 `GET /api/conversations/:id/tasks`、`GET /api/tasks/:id` | 任务快照提供 steps、agents、attention 等详情，无需单独请求步骤列表。跨会话入口沿用原任务上下文 |
| 步骤、过程记录 | 已有 `GET /api/tasks/:id/steps/:step_id`、`GET /api/tasks/:id/activity` 和 `GET /api/tasks/:id/activity/:record_id` | 工作项按来源选择接口。活动列表传 `agent_id` 或 `scope=unassigned`，历史分页和增量游标互斥。步骤详情拟补可选的脱敏失败说明 |
| 完整命令输出 | 已有 `GET /api/tasks/:id/steps/:step_id/output?stream=stdout&offset=0` | 支持 stdout/stderr，后续用 `next_offset`，每页重验任务及工作区权限 |
| 实时动态 | 已有 `GET /api/tasks/:id/events`，拟新增 `GET /api/tasks/events` | 前者沿用任务内整数序号，后者按账号游标订阅，见 §4.2 |
| 审批与重试 | 已有 `GET /api/me/task-approvals`、`POST /api/tasks/:id/approvals/:approval_id/responses`、`POST /api/tasks/:id/steps/:step_id/retries` | 保留版本、幂等键、任务修订和授权校验。高风险审批再绑定审阅确认，见 §4.5 |
| 预定任务（P1） | 已有 `GET /api/schedules` 与 `GET /api/schedules/:id/runs` | 显示 `next_run_at`，有可读 `last_run.task_id` 时才跳转。未运行、已暂停、没有下次时间分别显示实际状态 |
| 模型正文（P1，拟新增） | `POST /api/tasks/:id/model-calls/:call_id/reveal` | 绑定 owner、任务与调用、审计后返回可揭示内容，响应 `private, no-store`，每次重新打开都重新授权 |

资源范围复用现有任务列表及详情授权。个人任务看 owner，共享项目看当前成员资格，设备令牌还受主机范围约束；读取步骤正文和控制任务分别校验。项目里的 `owner_id` 和实际发起人的 `initiator_id` 可以不同。 [任务查询条件](../../server/internal/store/postgres/queries/tasks.sql) · [日程接口](../../server/internal/api/schedules.go)

### 4.2 推送、重连和分页

1. **先取快照。** 新列表视图在一致的数据库快照中读首屏和账号水位。客户端带此水位建立列表 SSE，切换账号、服务或撤销权限时取消旧流并清除相应缓存。单任务详情仍以 `event_sequence` 起读，支持既有 `after` 和 `Last-Event-ID`。
2. **提交后可见。** 列表字段发生变化时，同一事务记录受影响的任务和账号顺序，并通过事务性 `pg_notify` 唤醒已监听的读取者。回滚不发出变更。每个 Portal 进程先建立监听，再按持久水位分批补读，读尽后继续监听。沿用仓库对每个账号加锁、按提交顺序递增的做法，避免并发事务逆序提交导致漏读。 [账号游标的现有实现](../../server/internal/store/postgres/notification.go)
3. **按账号授权。** 个人列表事件只推当前 owner 的任务标识与变更版本。共享项目中 owner 不等于订阅者的任务用该成员的无正文“列表已变化”信号触发授权快照更新。成员资格、主机授权变化也触发重新对账，已不可读的条目移除。每次补读、推送都重新检查范围；过滤可推进扫描水位。详情的连续序号校验只用于单任务流。
4. **续读与兜底。** 列表 `id` 为绑定账号的不透明游标，`after` 和 `Last-Event-ID` 采用同一优先规则。客户端按任务 ID 和版本去重，只重取受影响的行；跨分组或分页边界变动时重新核对相关页。读完所有积压页，慢消费者断开续读。游标超过留存窗口时发 `task.snapshot_required`，以新快照及其水位恢复，跨账号游标拒绝。保持 15 秒心跳和服务端 30 秒对账，前台健康时无列表周期请求。断线期间按退避重连，必要时临时 30 秒读快照，恢复即停。
5. **可观察结果。** 在已连接的本地验收环境，从事务提交到当前可见行更新目标为 1 秒内。账号列表流涵盖新建、状态、当前步骤、可处理请求、评审和交付摘要变化。单任务终态先送完待回放事件；仅在终态且已追平时才可在新连接返回 204。账号流继续接收其他任务和后续交付变化。 [单任务 SSE 契约](../../server/internal/api/task_events.go)

### 4.3 状态与交付

沿用任务九态及步骤七态 `queued / running / waiting_user / succeeded / failed / cancelled / unknown`。审批等待由步骤状态、请求和 `attention.action` 共同确定。九类 E08 事件是读取时的语义投影；执行完毕、验证通过、结果已发布分别依赖对应事实。终态后仍可能到达验证结论或交付回执。 [步骤状态](../../server/internal/domain/task/types.go) · [E08 投影](../../server/internal/domain/task/event_kind.go)

### 4.4 协作与唤醒

委派、助手处理、已回传分别显示对应活动记录。回传关联父任务、执行者、修订和实际结果；同一结果只消费一次。使用已有 DSH 执行者树、等待登记及恢复路径，独立任务允许并行，停止或修改只作用到指定任务。超时以当前等待记录的到期动作为准。

### 4.5 审批与交回

发卡时由服务端写入 24 小时总期限。对发送给手机处理的请求记录 10 分钟交回期限。手机到点后该请求在 PC 仍可处理，迟到的手机响应返回 409 和 `handed_back: true`，客户端刷新同一张卡。总期限到达时按既有过期拒绝路径继续，受保护操作不执行。重启和离线均以服务端时钟为准。

高风险动作先展示对象、影响和拒绝后果，再由用户明确提交本次决定。服务端签发并校验与操作者、审批版本、任务修订和具体操作绑定的短期审阅凭据。普通表单、MCP Apps 卡和原生端使用相同的提交规则。处理、过期与两端并发响应共享单次决议，过期或已处理时刷新可读结果。 [审批入口](../../server/internal/api/tasks.go) · [发卡路径](../../server/internal/app/task_execution_helpers.go)

### 4.6 失败与重试

列表用一句话说清影响，工作项先给已知失败阶段和可执行的下一步，再按权限展开脱敏细节。无进一步证据时写“未能确认执行结果”。仅在服务端确认 `retryable`、等待期结束并通过既有重试绑定后展示“重试这一步”。可能已产生部分结果的操作先核对结果。交付失败与工具执行失败分别显示。

### 4.7 消息队列

侧栏依赖任务的已提交状态。原方案的收件防抖和队列优化单列在 P2-6。保留 350 ms 聚合窗口，500 ms 是拟议收件防抖；只合并同任务、同意图的追问。容量 20，满时保留原消息、以摘要衔接后续工作并记录队列深度。审批、停止以及独立请求按各自的流程处理。

## 五、PC 侧栏交互

### 5.1 列表

右侧工作区仍有任务、文件和云端电脑入口。打开任务动态默认显示列表。状态分组按下面的顺序排列，空组不占高度，每个任务只出现一次。 [侧栏设计稿](Morde-任务动态设计稿.html)

| 分组 | 进入条件 | 行内显示 |
|---|---|---|
| 需要你处理 | 当前用户有未处理且可执行的审批、补充或恢复动作，可包含仍在运行的任务 | 任务标题、一句需要做的决定、时间。整行进入详情 |
| 进行中 | 其余 queued、running、waiting_user、pausing、paused、cancelling | 当前步骤或状态原因，如“已暂停”“正在等待其他人确认”。只对实际执行中的任务使用动态提示 |
| 今天、更早 | completed、failed、cancelled，继续区分待核验、待交付及结果未知 | 一句结果或失败原因。按用户时区和最新确认更新时间归日，更早日期可折叠 |
| 预定（P1） | 可读的日程定义，独立于任务实例 | 标题、下次运行时间或暂停状态。单次运行按真实任务状态列入上面的分组 |

每组按更新时间倒序，相同时间按稳定 ID 排序。“更多任务”读取服务端下一页。优先 `display_title`，没有时取业务目标。副文案只补充标题以外的信息。任务行不放批准、取消或逐行的详情按钮。

### 5.2 任务详情与按钮

固定栏头左侧在详情层显示“返回上一级”，右侧始终是关闭侧栏。任务名在内容区独占行，完整换行。首屏给出确认的状态、更新时间和有数据的步骤进度。需要用户操作时，唯一强调的按钮紧贴问题，例如“查看请求”。已交付时把已验证成果放在相同位置；执行中且无需决定时直接显示工作记录。审批的“拒绝本次”和“允许本次”仅在审阅页、说明下方出现，关闭与返回都不改变任务。

工作记录按主助手、协作助手及必要的“归属未确认”分组。每行显示动作标题和状态，辅助说明只在能增加信息时显示。分组可折叠。工作项整行可点，默认留出更多空间给标题。返回时恢复原列表或分组的滚动位置、展开状态和键盘焦点。实时更新不强制滚动。

### 5.3 工作项详情

按来源展示计划、已保存的活动摘要、对话、委派回传或工具结果。工具工作项先展示执行结果或失败原因，输入、输出和授权诊断按需展开；已保存的单次调用直接打开，多个调用才列清单。原始技术标识、哈希、日志不占首屏。已授权的受限内容走专用接口。没有记录、读取失败、权限受限采用 §3.3 的不同反馈。

### 5.4 空间与可访问性

沿用冰淇淋蓝的品牌色、浅蓝边线、石板色正文及状态色。列表和详情在同栏切换，延用真实 PC 的可调宽度，按 350 px 窄栏至 560 px 常用宽度验收。左右内边距常规 20 px、窄栏 16 px，行内间距 8–12 px，分组间距 20–24 px。标题 17–21 px，行标题 15 px，辅助正文 13 px。图标按钮 40 × 40 px，任务整行可点击，焦点可见。状态同时有文字或可读标签。 [PC 主题](../../web/portal/src/ice-cream-blue.css)

仅内容区独立纵向滚动。窄窗采用右侧覆盖层，关闭后回到打开入口。标题和长文件名可换行，次要元数据让位；放大文字时按钮可以换行。加载、空、断线与撤权各有短提示，错误重试靠近出错的区域。iOS 共用状态和数据语义，以原生单列导航分别验收。

## 六、实施顺序

P0-1/2/6 先补步骤证据、归属和失败表达，P0-3 接通可回放的推送，P0-5 补审批时限。P0-4 用现有数据先接侧栏布局，待上述能力接通后再关闭相应轮询。P1 接成本、模型正文揭示、可见性、诊断、评审和预定任务。P2 补恢复审计、裁剪、交接包、过期清理、筛选和队列。主状态置顶属于 P0，额外筛选属于 P2。每项依赖、验收及状态只在 [实施 TODO](morde-task-feature-implementation-todo.md) 维护。

## 七、迁移与验证

保留已有步骤、审计、执行者和游标语义。新列表变更记录及后续费率等迁移按对应阶段独立发布，实施时从当前迁移目录取号。旧任务按真实可用内容读取。新写入的到期规则从首次上线即生效，P2 补物理清理。现有加密详情采用严格解码，新增载荷字段须先部署可兼容的读取端，再开启写入。上线首周保留恢复列表轮询的配置开关，默认关闭。

客户端验收从实际 `make pc` 启动的 `morde-pc` 进入。验证长标题、窄栏、滚动后返回、键盘焦点和单次审批，再验证断线回放、分页、跨账号及项目撤权。iOS 在原生端复核自身入口。HTML 稿仅使用示例数据，用于核对设计。

## 八、沿用的七项决定

| 原决定（2026-12-01） | 当前实施口径 |
|---|---|
| 入参 4 KiB、出参 8 KiB，头尾保留 | 脱敏后按字节预算截断，包含标记，见 §3.1 |
| 30 天正文、90 天摘要与错误 | 分别作用于新增预览、摘要指纹及脱敏错误，既有 Shell 捕获仍为 24 小时 |
| 费率区分缓存与峰谷，每月复核 | 原稿例值为每百万 token 的 USD 0.003 / 0.15 / 0.60（命中输入 / 未命中输入 / 输出），峰时倍数 2，工作日 01:00–04:00、06:00–10:00 UTC，排除中国法定节假日。仅作为历史算例，生产价须以有来源及生效日期的版本入账 |
| 本人主动揭示，每次审计 | 当前身份同时具备资源权限，有合法留存的正文，见 §3.4 |
| 个人列表流按 owner | 每个账号独立订阅，复用既有项目成员和设备授权，见 §4.2 |
| 审批总期限 24 小时，手机 10 分钟交回 | 手机交回后 PC 可继续处理，总期限到期走拒绝路径 |
| 合并队列容量 20，满时摘要化 | 保留原消息并记录深度，达到 20 告警，见 §4.7 |

历史决策名称来自原稿引用的 `morde-task-feature-7-decisions.md`。该文件及原对比稿不在本次工作树中。Muse 的可见样例、原作者的推断与 Morde 的接口合同分别见 §2、§3–4。
