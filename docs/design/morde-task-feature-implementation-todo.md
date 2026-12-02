# Morde 任务功能实施 TODO（按设计方案）

> 基线：设计方案 `morde-task-feature-implementation-design.md`（已按 2026-12-01 七项拍板修改）+ 拍板依据 `morde-task-feature-7-decisions.md` + 对比文档 `muse-task-feature-vs-morde-sidebar.md`。代码基线 5790c9e4（2026-12-01 18:21 已部署，数据库 302）。
> 规则：这是 TODO 文档，不是代码改动本身；Morde 本体动手开发需用户点名（本 TODO 不等于开工令）。开发时小步提交，每次改动后写 `docs/muse-replication-gapfix-notes.md` 说明文档；不要给旧任务造假数据；不要改 DSH 执行层、任务九态、E08 九种事件本体。

## 已拍板的数值（实施时直接用，不用再问）

1. **截断**：入参 4 KiB / 出参 8 KiB；超了按头尾对半切（入参前 2 KiB + 后 2 KiB，出参前 4 KiB + 后 4 KiB），中间接 `…[已截断 X 字符]…`；全文走步骤输出分页接口按需取回。
2. **保留期**：出参正文热存 30 天，摘要（`output_digest`）+ 错误原文（`error_text`）留到 90 天。
3. **单价**：`model_price` 表 6 个价目字段 + `retrieved_at` / `effective_from`；初始值 deepseek-flash（V4.1-Flash-1017）非峰时：输入命中 $0.003 / 未命中 $0.15，输出 $0.60，每 1M tokens；峰时翻倍（周一至周五 01:00–04:00、06:00–10:00 UTC，不含中国法定节假日）；**每月复核一次官网价目**。
4. **明文查看**：仅任务 owner，页面默认只显示脱敏摘要，点“查看明文”才解密显示，每一次揭示写一条审计日志；管理员也只能看摘要；`task_tool_calls` 落库前先脱敏。
5. **列表事件流**：按 owner（`Task.OwnerID`）过滤，不按全局、也不按会话。
6. **审批超时**：`expires_at` 24h + `mobile_expires_at` **10 分钟**；超时按拒绝（fail-closed）。
7. **合并队列 cap**：20 不变，drop=summarize 不变；加队列深度指标，深度到过 20 就告警。

---

## P0：任务详情能看到完整过程 + 列表实时动起来

### P0-1 工具调用落库

- [ ] 新表 `task_tool_calls`（14 个字段，见设计方案 §3.1）；`cloud_dsh_executor.go` 执行完成路径写盘（完成、失败、被审批拦下都写）；`cloud_dsh_observability.go` 的 `startToolCallTrace`（:229）与 `startModelCallTrace`（:207）加参数/结果摘要。
- [ ] 截断按已拍板规则：入参 4 KiB / 出参 8 KiB，头尾对半切 + 截断标记；全文走步骤输出分页接口。
- [ ] 验收：任务详情里点开任意一个工具步骤，能看到工具名、入参摘要、出参摘要；失败步骤能看到错误原文。
- [ ] 验证记录：

### P0-2 步骤加执行者归属与摘要

- [ ] `types.go:519` 的 `Step` 加 `AgentID` / `AgentDepth` / `AgentLabel` / `InputSummary` / `ResultSummary` / `ErrorText` / `ErrorStage` / `StartedAt` / `FinishedAt` / `DurationMs` / `CostMicros`；`detail_state` 为 available 的步骤占比可度量。
- [ ] 验收：抽查最近 10 个已完成任务，`available` 的步骤占比可度量且逐周上升。
- [ ] 验证记录：

### P0-3 事件流改真推送

- [ ] `server/internal/api/task_events.go`：内存扇出中心 + `global_seq` 全局游标 + 新接口 `GET /tasks/events`（列表流）；30 秒对账 ticker；断线重连按 `after` 游标回放，游标过期发 `snapshot_required`。
- [ ] 列表流只推 `task.status_changed` / `task.created` / `task.completed` / `task.failed` 四种，**且只推当前登录用户自己的任务**（按 owner 过滤）。
- [ ] 验收：任务状态变化 1 秒内出现在列表里；列表页无定时轮询请求（网络面板验证）。
- [ ] 验证记录：

### P0-4 列表停轮询、详情按执行者分组

- [ ] `Assistant.tsx` 任务面板按 `AgentLabel` 分组渲染（MAIN / SUBAGENT 01 / SUBAGENT 02）；`assistant-task-refresh.ts` 停掉列表 5s/30s 轮询，详情轮询只留断线兜底。
- [ ] 验收：列表无定时请求；含子 agent 的任务详情里步骤按执行者分组显示。
- [ ] 验证记录：

### P0-5 审批卡超时生效

- [ ] 按 `morde-approval-one-time-design.md`（已同步改成 10 分钟）：`newPendingApproval`（`task_execution_helpers.go:105`）设 `expires_at` 24h + `mobile_expires_at` 10 分钟；`RespondToPendingRequest` 手机过期返回 CodeConflict + `handed_back: true`。
- [ ] 验收：造一张测试审批卡，短超时后自动变 expired、任务重排队；手机端超时后卡片灰化、PC 端置顶。
- [ ] 验证记录：

### P0-6 失败带错误详情

- [ ] `cloud_dsh_executor.go` 与 `task_terminal_delivery.go`：失败事件 payload 写错误原文 + `ErrorStage`；`task_tool_calls.error_text` 与 `Step.ErrorText` 同源。
- [ ] 验收：任务详情里失败步骤点开能看到错误原文与阶段；不再出现只有 `category: unknown` 的失败。
- [ ] 验证记录：

---
## P1：成本、可见性、评审、日志

### P1-1 成本金额

- [ ] 新表 `model_price`（6 个价目字段 + `retrieved_at` / `effective_from`，见上文已拍板数值）；`admin_console.go:113-176` 的 ledger 查询加金额计算（按峰时/非峰时、缓存命中与否取价；先把缓存命中 token 数记进 `model_call_ledger`）；`Task.Usage` 加金额字段；`task_tool_calls.cost_micros` 求和。
- [ ] 验收：任务详情显示累计成本（标“估算”）；审批卡不再渲染 unknown（有价目时）。
- [ ] 验证记录：

### P1-2 模型输出明文（或解密查看）

- [ ] `conversation_summaries.go`、`model_usage_terminal_delivery.go`：解密查看接口——仅任务 owner，默认脱敏摘要，点“查看明文”揭示，每次揭示写审计日志；管理员只看摘要；落库前脱敏。
- [ ] 验收：任务 owner 点开一次模型调用，能看到 prompt 与回复明文；审计日志里能查到每一次揭示；含密钥的工具调用在任务表里存的是脱敏后的版本。
- [ ] 验证记录：

### P1-3 事件可见性

- [ ] 事件 payload 加 `visibility`（chat / task / hidden）；前端按 visibility 决定进不进对话流。
- [ ] 验收：审批卡事件 visibility=chat，其余任务事件 visibility=task；对话流里不再出现任务卡。
- [ ] 验证记录：

### P1-4 任务链接日志

- [ ] 日志写出时带 `task_id` 字段并建索引；任务详情页加“日志” tab，按 task_id 查。
- [ ] 验收：任一任务详情里能看到该任务的日志行。
- [ ] 验证记录：

### P1-5 验证评审跑起来

- [ ] 独立验证者（E09 已实现）接线到任务终态：任务完成即触发一次评审，结论写回 `result_review`，失败评审写错误细节（与 P0-6 同一机制）。
- [ ] 验收：出现第一条状态不是 pending 的评审。
- [ ] 验证记录：

### P1-6 预定任务进列表

- [ ] `Assistant.tsx` 任务面板加“预定”分组；`GET /tasks/scheduled` 聚合 `GoalsAndSchedules` 的定时任务。
- [ ] 验收：定时任务出现在任务列表的“预定”分组里，带下次触发时间。
- [ ] 验证记录：

---

## P2：恢复审计、裁剪、清理

### P2-1 任务恢复路径审计

- [ ] `cloud_dsh_executor.go` 的恢复路径 + `RespondToPendingRequest`：恢复后重新校验审批绑定（TaskRevision + OperationKey），未批的不执行（Mastra 1.85.0 同类漏洞，2026-12-01 日报灵感）。
- [ ] 验收：构造一个“任务等待唤醒后恢复”的用例，确认未批的工具调用不会被执行。
- [ ] 验证记录：

### P2-2 上下文裁剪两档

- [ ] 参考 OpenClaw 会话裁剪：soft-trim（留头尾、中间 `...`）再 hard-clear（占位符）；最近 3 轮工具结果不动；裁剪只在内存里做，不改数据库原文。
- [ ] 验收：压缩后任务详情仍能点开看到最近 3 轮工具结果；数据库原文未被改写。
- [ ] 验证记录：

### P2-3 交接包预算

- [ ] 参考 OpenBot 交接包预算：32,000 字符固定切分（24,000 最近消息 / 4,000 旧摘录 / 2,000 工作步骤 / 2,000 指令引用）；被砍原文用按需取回。
- [ ] 验收：子 agent 交回的包超过预算时自动切分，缺的部分能按需取回。
- [ ] 验证记录：

### P2-4 摘要过期清理

- [ ] `DetailState.expired` 的清理策略（已拍板，分两档）：出参正文热存 30 天，到期清理；摘要 + 错误原文留到 90 天。
- [ ] 验收：30 天前的任务详情出参正文显示“已过期清理”；90 天前的任务详情仍能看到工具名与错误原文。
- [ ] 验证记录：

### P2-5 列表筛选与置顶

- [ ] `Assistant.tsx` 任务面板：状态筛选 + 进行中置顶。
- [ ] 验收：列表可按状态过滤，进行中的任务排在前面。
- [ ] 验证记录：

---

## 迁移与发布

- [ ] 新表 `task_tool_calls`、`model_price` 用一个新 migration；**号段实施时按最新已应用号顺延，不要写死**——注意首批两条的孤儿工作重合时预留了 00303/00304，实施前先核对最新号，别撞号。`Step` 加字段若是 Go struct 扩展、不动表结构，则不需要 migration；若步骤详情存在独立表，加字段要 migration。
- [ ] 旧任务不造假数据；新表空上线；旧步骤的 `DetailState` 已是 `not_recorded` 的保持不变。
- [ ] 上线第一周保留“列表轮询兜底开关”（配置项，默认关，出问题 1 分钟能开回来）。
- [ ] 部署前跑完整 smoke gate；部署用 update.sh；注意 update.sh 不重建 web 资产，web 改动要单独重建。

## 状态总览

| 阶段 | 项数 | 完成 | 进行中 | 未开始 |
|---|---|---|---|---|
| P0 | 6 | 0 | 0 | 6 |
| P1 | 6 | 0 | 0 | 6 |
| P2 | 5 | 0 | 0 | 5 |
| 迁移与发布 | 4 | 0 | 0 | 4 |
