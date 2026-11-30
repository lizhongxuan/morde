# Morde 与 OpenBot Harness 对比及改造方案

> 状态：研究和实施建议，尚未实施或验收。研究日期：2026-11-30。范围为 Morde 与本机 `project/openbot`；DSH 作为 Morde 的现有 Runtime 一并分析。

## 1. 结论与决策

Morde 需要保留服务端 DSH、工具 Broker、任务持久化和跨端交付，优先修复“能拿到足够证据、能继续执行、能把真实结果送回原会话”这条主链。当前差距不适合归结为模型不聪明，也不能靠增加一段提示词或统一调大 token 解决：路由可能把复杂任务收进只允许两条来源的网页研究配置；工具结果、两层守卫、输出预算和结果整理又分别存在边界，任何一层都可能让原本可完成的工作过早结束。

OpenBot 值得借鉴的是工作方式：给每个任务可用的工作环境，按需发现工具，支持中途输入、队列和可恢复状态，完成前检查用户真正要求的工作，以及把进展投影到对话。它并不是一个可直接替换 DSH 的单一 Harness：它是桌面工作台，具体 Agent 循环分别由 Codex App Server、Claude Code 等外部 Runtime 执行。Morde 的产品和授权边界不同，不能照搬本机完全访问模式，也不能增加第二套 Agent 循环。

建议以现有 [完整测评与发布验收](Morde-Harness-完整测评与发布验收.md) 作为唯一发布门禁，先用同版本真实 PC 路径复现和量化，再按本文依赖顺序改造；完成一个模块或测试替身通过不等于整个 Harness 完成。首期范围包括 PC、iOS、服务端、授权云端电脑、手动单向文件夹同步，以及主子 Agent 的真实闭环。

## 2. 比较基线和证据边界

| 对象 | 本次核对的基线 | 可据此确认什么 |
| --- | --- | --- |
| Morde | 工作区 `release`，HEAD `f5d2e93960a8a1ef8568c607101854b59404566e`，开始研究时工作区干净 | 源码和锁文件的行为；不能据此推断截图时线上运行的是同一版本 |
| OpenBot | `project/openbot` 本地快照，`package.json` 版本 `0.81.2`，该目录没有独立 `.git`；`package.json` SHA-256 `f9e22d98e98112eb410def75f609bfdfe0bfb5701b7c8a079fc0c5be49274c45` | 快照内实现；不能给它捏造 Git commit 或声称与截图所用版本一致 |
| DSH | Morde 直接依赖 `0.2.2-rc.1`，Cordis `4.1.0`；上游本地 checkout `fcc0ad462172522aaf5c93a7b2e01f6b9f0b0159`，与 [上游记录](../../runtime/morde-cloud-runtime/vendor/deepseek-harness/UPSTREAM.md) 对应 | Morde 已安装组件、实际挂载和可研究的同版本插件，不能把“存在/安装”当“已接通” |

第一张截图中的 OpenBot 回复**声称**识别了本机 `/Users/zhongxuan_li/Desktop/morde` 并阅读项目；没有提供其工具调用记录，不能仅凭最终文本断定每个事实都已核验。第二张是 Morde 对公开 GitHub 仓库的回复，明确说 README 和代码没有读成，右侧显示两次网页读取失败以及结果整理失败。两次输入、可访问的本地目录、授权、所处环境未对齐；模型名称在截图中也都被截断，不能证明模型实际版本、推理配置、预算或底层 Runtime 相同。截图说明用户感受到的结果差距，不能单独确定根因。

Morde 旧验证记录曾报告：一次仓库任务停在 `pre_model_start_frame`，没有 Task 模型和 MCP 派发；另一个真实 DeepSeek/隔离 PostgreSQL 试验成功读取 GitHub 首页和固定 README 后，先遇到任务输出截断，后又遇到结果整理输出截断，随后实现了单来源受限兜底。该记录也注明这些结果不代表真实 PC、生产搜索服务或已部署版本通过。见 [原话复测记录](Morde_个人Agent对话_实施TODO_精简版.md)。不能把这些历史事件直接认定为本截图的原因。

研究时，`AGENTS.md` 指向的 `docs/muse_docs/muse_steps/...` 与 `docs/实施任务TODO/00-总大纲.md` 在本工作区不存在；实际能读到的总流程是 [docs/Morde 复刻 Muse 最终流程与开发设计.md](../Morde%20复刻%20Muse%20最终流程与开发设计.md)，其中部分历史链接同样指向缺失目录。本文不假装替代它们。实施前应先确认文档迁移后的权威 TODO 位置，修复失效链接，并在实际修改时同步总流程、对应 TODO 和验证记录。

## 3. 两种实际执行链

```mermaid
flowchart LR
  subgraph O[OpenBot 本地优先]
    OUI[桌面对话] --> OIPC[IPC sendMessage]
    OIPC --> OQ[Mailbox 本地队列]
    OQ --> OD[DrainScheduler]
    OD --> OP[Provider thread/start 与 turn/start]
    OP --> OR[Codex Claude 等各自的 Agent Runtime]
    OR --> OT[Provider 自带工具和 OpenBot 工具]
    OT --> OE[事件与会话快照]
    OE --> OUI
  end
  subgraph M[Morde 服务端]
    PC[PC 或 iOS 对话] --> API[Portal 接收并持久化消息]
    API --> Route[路由 Worker]
    Route --> Task[Task Worker 和租约]
    Task --> DSH[Node DSH Agent Loop]
    DSH --> GW[模型网关与账本]
    DSH --> Broker[授权 Tool Broker]
    Broker --> Sources[网页 Workspace MCP 云端电脑]
    DSH --> CP[事件与检查点]
    CP --> Delivery[结果整理及持久回告]
    Delivery --> PC
  end
```

### 3.1 OpenBot：桌面队列包裹外部 Runtime

1. 对话输入由 [`submitMessage`](../../project/openbot/src/renderer/src/features/conversation/stores/composer-actions.ts) 发起，IPC 的 [`sendMessage`](../../project/openbot/src/main/ipc/agent-handlers.ts) 转给 [`AgentService.sendMessage`](../../project/openbot/src/backend/agent-service.ts)。后者按 `clientMessageId` 查询持久回执，并通过 [`MailboxStore.enqueue`](../../project/openbot/src/backend/mailbox-store.ts) 产生待投递消息。
2. [`DrainScheduler`](../../project/openbot/src/backend/agent/drain-scheduler.ts) 按 agent/task lane 选择队列、运行槽和 provider，向对应客户端发送 `turn/start`，同时提供 `cwd: agent.workspacePath`、模型、推理配置及沙箱/审批参数。`ThreadLifecycle` 负责启动或恢复 provider thread 并组合工作区说明，见 [`thread-lifecycle.ts`](../../project/openbot/src/backend/agent/thread-lifecycle.ts)。实际文件/命令能力取决于所选 provider 和工作区配置。
3. [`ProviderRuntime`](../../project/openbot/src/backend/agent/provider-runtime.ts) 管理进程与客户端；[`CodexAppServerClient`](../../project/openbot/src/backend/app-server-client.ts)、[`ClaudeAgentClient`](../../project/openbot/src/backend/claude-client.ts) 和 [`AcpAgentClient`](../../project/openbot/src/backend/acp-client.ts) 等适配不同协议。模型推理、循环与部分原生工具属于这些实际 Runtime，不能算作 OpenBot 自己实现了同一种循环。
4. [`TurnLifecycle`](../../project/openbot/src/backend/agent/turn-lifecycle.ts) 处理 turn/item/delta 和完成事件；[`ConversationRuntime`](../../project/openbot/src/backend/agent/conversation-runtime.ts) 维护快照和持久化读取；UI 的 [`WorkspaceConversation`](../../project/openbot/src/renderer/src/features/conversation/WorkspaceConversation.tsx) 显示正文、活动、队列和中断。部分路径使用 [`finish-check.ts`](../../project/openbot/src/backend/agent/finish-check.ts)，依据请求、工具步骤和回答判断 `done/continue/user/blocked/waiting`；其判断仍是模型判断，不能代替真实执行证据。

OpenBot 的 README 将其标为 local-first，并说明默认全权限运行和首次授权；不同 provider/配置仍有差异，见 [OpenBot README](../../project/openbot/README.md)。本机可访问不等于云端服务可以直接读取 PC 文件。其许可证为 PolyForm Noncommercial 1.0.0，见 [LICENSE](../../project/openbot/LICENSE)；商业使用、改编和移植须先核实授权。本文建议独立实现机制，不将参考目录作为 Morde 的运行依赖或直接复制代码。

### 3.2 Morde：服务端持久化任务包裹 DSH

1. PC 以 Electron 承载助手界面：[`morde-main.ts`](../../clients/desktop/harness/desktop/src/morde-main.ts) 加载客户端内的助手界面，[`Assistant.tsx`](../../web/portal/src/routes/Assistant.tsx) 和 [`message-outbox.ts`](../../web/portal/src/app/message-outbox.ts) 管理输入、展示和待发送消息。这里的前端代码是 PC 内部实现；不能据此把普通用户独立 Web 端作为产品交付或测试入口。
2. [`conversations.go`](../../server/internal/api/conversations.go) 的 `POST /conversations/:id/messages` 调用 [`TaskService.AcceptConversationMessage`](../../server/internal/app/conversation_message_routing.go)。`AcceptConversationMessageCommand` 携带消息 ID、模型、工作区/主机、选中 MCP、附件和预算；服务端校验调用者及幂等键后持久化。消息接收、路由、Agent 接活和结果交付是不同状态。
3. [`ConversationRouteWorker.RunOnce`](../../server/internal/worker/conversation_route_worker.go) 领取路由，加载当前消息、近期历史、摘要和活动任务候选；[`ConversationRouteDecision`](../../server/internal/app/conversation_route_decision.go) 表示回复、新任务、修改、停止、澄清等决定。无可用摘要且历史超过近期窗口时，代码会标记历史不完整。路由是业务编排，不是第二个 Agent Loop。
4. [`TaskWorker.runClaimed`](../../server/internal/worker/task_worker.go) 领取并续租 Task；[`CloudDSHExecutor.ExecuteTask`](../../server/internal/worker/cloud_dsh_executor.go) 启动或恢复 Node DSH、传递身份和工具定义。Node [`engine.mjs`](../../runtime/morde-cloud-runtime/src/engine.mjs) 实际挂载 DSH Agent Loop、会话、checkpoint、投影、LLM、工具、压缩、token meter 等插件；它通过 IPC 请求服务端模型和工具，而不是直接取得用户机器的权限。
5. [`CloudDSHToolBroker.Definitions/Execute`](../../server/internal/app/cloud_dsh_tool_broker.go) 是工具能力、授权和执行的边界。内置网页通过 [`executeBuiltinSearch`](../../server/internal/app/cloud_dsh_mcp_builtin.go) 转固定搜索 MCP；已选连接器通过 [`executeSelectedMCP`](../../server/internal/app/cloud_dsh_mcp_selected.go) 发现并调用；Workspace 工具在 [`cloud_dsh_workspace_tools.go`](../../server/internal/app/cloud_dsh_workspace_tools.go)。模型通过 [`model_gateway_dsh.go`](../../server/internal/app/model_gateway_dsh.go) 和现有账本调用。
6. Agent 输出、子任务、检查点和工具操作按 Task/Session/调用身份保存。结果合并及原会话回告由 [`ConversationResultReviewWorker`](../../server/internal/worker/conversation_result_aggregation.go)、[`TaskTerminalDeliveryWorker`](../../server/internal/worker/task_terminal_delivery_worker.go) 和相关 Store 执行；具体路径依任务和失败类型而不同，不是每个 Task 都依次经过所有 Worker。原会话的正式消息才是用户交付，事件、计划或 Task 终态不能替代它。

## 4. 模块、数据结构和工具对照

| 方面 | OpenBot 快照 | Morde 当前源码 | 改造方向 |
| --- | --- | --- | --- |
| 消息与队列 | [`QueueDelivery`](../../project/openbot/packages/contracts/src/ipc-queue.ts)：message、recipient、turn、status、position、error；支持 `queue/steer` | [`conversation.Message`](../../server/internal/domain/conversation/types.go) 有 routing、delivery、output、task/revision、sources；消息输入有幂等键 | 保留 Morde 的持久事实源；PC 同时清楚呈现接收、排队、执行、等待、交付，不再从单个状态猜全过程 |
| 会话 | [`ConversationSnapshot`](../../project/openbot/packages/contracts/src/ipc-conversations.ts) 含 agentId、threadId、activeTurnId、revision、messages；SQLite 事件和投影见 [`0008-baseline.ts`](../../project/openbot/src/backend/migrations/0008-baseline.ts) | Conversation、Task、Agent session、DSH checkpoint 分层；事件、检查点、摘要及原消息分别持久化 | 保持两者对应关系可追溯；消息与 Task 是业务概念，DSH Session 是执行上下文，不能互相冒充 |
| 任务 | OpenBot 将任务作为 Agent 的另一 thread；当前迁移状态应以 [`0047-agent-threads.ts`](../../project/openbot/src/backend/migrations/0047-agent-threads.ts) 为准，旧 `projection_agent_tasks` 已迁移 | [`task.Task`](../../server/internal/domain/task/types.go) 含 owner、initiator、conversation、host/workspace、model、预算、授权、lease、revision 等 | 避免再造平行 Task 表或第二套状态机；增强已有投影、版本 fence 和用户可读状态 |
| 模型 | Provider 选择不同 CLI/ACP，提供 `model` 与 `effort`；具体行为随 provider 变 | [`ModelCall`](../../server/internal/app/model_gateway.go)、[`ModelResponse`](../../server/internal/app/model_client.go) 与预算/用量账本 | 对每个阶段记录实际模型、上下文窗、cap、完成原因与计费事实；能力未知不猜 |
| 工具 | [`tool-catalog.ts`](../../project/openbot/src/backend/agent/tool-catalog.ts) 将一部分工具直接展示，其余按需搜索/描述/调用；部分搜索能力属于外部 provider | [`AgentToolDefinition/AgentToolResult`](../../server/internal/app/agent_tools.go)；Broker 暴露 `morde_web_search/read`、`morde_workspace_list/read/search/write`、`mcp_discover/call`、历史和澄清等；可用集取决于 Task 授权和配置 | 利用已有 discovery 和 Broker；让模型知道当前确实可用的能力及失败语义，不虚构本地目录权限 |
| 上下文 | Provider thread、工作区指令、压缩与可控记忆；见 [`context-compaction.ts`](../../project/openbot/src/backend/agent/context-compaction.ts) | DSH checkpoint/压缩，路由摘要和 [`cloud_dsh_history_tools.go`](../../server/internal/app/cloud_dsh_history_tools.go) 的受权历史读取 | 原文可追溯；摘要含覆盖范围/来源，读取不全要显式报告，跨会话记忆遵循授权 |
| 多 Agent | Agent/task/thread 与消息队列；不同 provider 的实际子 Agent 能力不同 | `dsh_delegate`、`dsh_job_*`、子 Session、checkpoint 和回收逻辑见 [`engine.mjs`](../../runtime/morde-cloud-runtime/src/engine.mjs) 与 [`cloud_dsh_session_tree.go`](../../server/internal/worker/cloud_dsh_session_tree.go) | 复用现有 DSH 子上下文；验证独立并发、父任务汇总、失败传播、取消和恢复 |
| 结果 | 活动事件和最终消息直接关联 provider turn，部分路径有完成检查 | 独立的 Task 完成、结果整理、验证和原会话消息可能依次推进 | 将执行、交付、核验分开展示，但同一结果必须有一致的版本和消息关联 |
| 用户环境 | 本地工作区/持久浏览器/可选 Computer Use | 授权的云端电脑、Workspace、MCP、PC 手动文件夹同步 | 公共仓库可走公共只读；私有仓库走用户选中的连接器；本地文件只有在明确选择并授权同步后才能进入云端 |

### 4.1 关键身份和持久化事实

| 事实 | OpenBot 快照 | Morde 源码 | 不能混淆的含义 |
| --- | --- | --- | --- |
| 用户消息和一次路由 | `QueueDelivery.id/messageId/recipientAgentId/turnId`；`AgentService.sendMessage` 以用户、agent 和 clientMessageId 做幂等 | [`conversation_message_routes`](../../server/migrations/00144_conversation_message_routing.sql) 保存 service instance、owner/actor、conversation/message/clientMessage、request hash、授权快照、lease 与状态 | 收到消息不等于 Agent 已开始；同一 clientMessageId 重试与用户主动新发不同 |
| 运行与修改 | `threadId`、`activeTurnId`、provider session；task lane 对应另一 thread | `task.Task.ID`、`current_revision/desired_revision`、Agent instance/generation、lease | 同一个 Task 的新修订与新的独立 Task 不同；旧修订不能发布为新要求的结果 |
| 父子执行上下文 | `agentId/threadId/turnId` 与投影关联，provider 的实际能力决定执行方式 | [`task_agent_sessions`](../../server/migrations/00067_task_agent_sessions.sql) 保存 `session_id/parent_session_id/spawn_key/checkpoint_through_seq/checkpoint_digest` | 子 Session 的产生不代表工作成功；恢复需原身份和实际 checkpoint，不能只看 UI 标题 |
| 模型调用 | provider、model、turn 与用量记录 | `ModelCall` 中的 task fence、`CallID`、可选 `LedgerCallID/BudgetPlanID/BudgetCallID`、请求及响应 | 计费计划、已派发、已结算和响应已持久化是不同事实；未知派发不能当未发生 |
| 工具调用 | provider item、工具事件和 turn 投影 | `AgentToolDefinition` 的 scope/connector；`AgentToolResult` 的 `succeeded/failed/unknown/needs_user/not_found`；Broker 操作记录 | 工具可见不等于调用被派发；派发成功不等于读取到完整有用内容；unknown 不可推测成功或失败 |
| 回告 | `ConversationSnapshot.messages` 和 turn 完成事件 | `conversation.Message.OutputStatus/Sources/OutputTaskRevision`，结果来源与终态 outbox；[`task_terminal_delivery_outbox`](../../server/migrations/00240_task_terminal_delivery_outbox.sql) 有 source event、authorization version、revision 和 published message | 终态 outbox 主要用于失败、取消、未知与迟到核验等指定来源；不能把它误认为所有正常结果的唯一路径 |

排查一次回复时，应顺序关联 `clientMessageId → messageId → route claim/action → taskId/revision → agent session/checkpoint → model/tool call → result source → final messageId`，再核对 PC 当前投影。如果任一环缺证据，就在该环报告未知；不要从最后一张界面反推上游成功或失败。

### 4.2 功能页面与具体入口

| 用户看到的部分 | OpenBot 入口 | Morde PC/iOS 入口 | 需要核实或调整的行为 |
| --- | --- | --- | --- |
| 对话输入和流式回复 | [`WorkspaceConversation.tsx`](../../project/openbot/src/renderer/src/features/conversation/WorkspaceConversation.tsx) 及 `stores/composer-actions.ts` 的 `submitMessage` | PC [`Assistant.tsx`](../../web/portal/src/routes/Assistant.tsx) 的 `sendMessage`、outbox；iOS [`MordeApp.swift`](../../clients/nanoMuse/android/src/ios/Morde/MordeApp.swift) | 发送中、已接收、Agent 接活及最终回复分开；关闭客户端不取消已受理云端任务 |
| 排队、追问、停止 | [`ipc-queue.ts`](../../project/openbot/packages/contracts/src/ipc-queue.ts) 的 queue/steer、状态与位置；UI 暴露取消排队 | PC 的澄清、任务操作和服务端路由；iOS `actOnTaskPage`、`answerTaskPageClarification` | 新输入与正确 Task 关联；不可用的停止/重试按钮不显示成可执行；旧 revision 不得覆盖新回复 |
| 活动和任务详情 | OpenBot 的 `turnProgress`、消息时间线及对话侧栏 | PC `TaskAgentActivityScope`、`completedTaskPresentation`、`resultReviewStatusText`；iOS 的 `MordeTaskTimelineEvent` 和 Task 页面 | 从同一持久事件展示进展；区分执行、结果交付和独立核验；不把先后关系未证实的事件画成已确认依赖 |
| 工作区及文件 | `thread-lifecycle.ts` 将工作目录传给 provider；OpenBot 有独立文件/浏览器面板 | PC `管理本机项目` 入口、[`morde-sync.ts`](../../clients/desktop/harness/desktop/src/morde-sync.ts)、[`runtime/morde-sync`](../../runtime/morde-sync/sync.go) | `SyncCheckpoint` 包含范围、身份、项目名、会话和目标应用状态。该类还列有 `live_sync/bidirectional` 等其他模式，不证明首期项目同步可使用它们；首期按 `project_upload` 手动单向规则验收 |
| 工具、浏览器和审批 | OpenBot 的 `tool-catalog.ts`、browser 视图和 provider 工具；实际 availability 按 provider | Morde Broker、所选 MCP、云端电脑工作台及 PC/iOS 现有审批/澄清 | 工具只展示当前授权且真正可用的能力；浏览器/电脑目标不可用时明确失败，不改用其他主机 |

这些是代码落点，不代表当前界面从真实 PC/iOS 到服务端已全部接通；页面验收必须沿项目规定的实际客户端路径进行。

## 5. 已确认的具体问题及影响

### P0-1 网页研究配置与仓库深度分析不匹配

[`cloudDSHTaskProfileToolDefinitions`](../../server/internal/worker/cloud_dsh_task_profile.go) 对初始 `web_research` Task 只留下搜索、读取和澄清，并返回 `false` 关闭子 Agent；[`engine.mjs`](../../runtime/morde-cloud-runtime/src/engine.mjs) 和 [`cloud_dsh_web_research_guard.go`](../../server/internal/worker/cloud_dsh_web_research_guard.go) 分别限制最多两次搜索尝试、一次有结果的成功搜索、三次网页读取、两个 URL、同一 URL 两个窗口。Worker 侧统计先前已记录的读取调用，已失败读取也可能消耗次数。每个 `morde_web_read` 窗口最多 1,200 字符，见 [`cloud_dsh_mcp_builtin.go`](../../server/internal/app/cloud_dsh_mcp_builtin.go)。

这适合受限的单一事实查询，却可能不够支撑“先看仓库入口、再读 README、再检查源码/测试”的要求：入口和 README 已使用两个 URL 后，第三个源码 URL 会被当前配置拒绝。是否实际选择此 profile 由路由输出和服务端校验决定；不能据此断言截图中的 Task 一定进入了该分支。后续修订是否继续受限也必须按现有代码核验，不能简单声称所有任务都永久只有这些工具。

### P0-2 空搜索结果在 Node 与 Worker 被不同地计数

Node 的 `webResearchCleanEmptySearch` 对固定连接器的精确空结果特殊处理，[现有测试](../../runtime/morde-cloud-runtime/test/web-research-guard.test.mjs) 确认可用不同关键词再搜索一次；Worker 的 `cloudDSHWebResearchToolDenial` 对 `AgentToolSucceeded` 直接累计成功搜索次数，没有同等空结果判断。研究时运行了现有 Node 单测，并用只存在于临时 Go overlay 的检查点夹具调用 Worker 守卫：Node 放行、Worker 拒绝，二者测试均通过，证明两个局部规则不一致。它还不是完整真实搜索/PC 端到端复现，也不能认定与截图事故有关。

需要明确公共语义：传输成功但候选为空，不应等同于已有可用候选；同一查询的成功或未决结果仍不能无意义重复。只在可信固定连接器的严格结构可证明空结果时允许一次不同查询，未知格式、带候选、权限失败和未知执行结果分别处理。

### P0-3 工具可用性、内容质量和失败原因必须分开

现有只读 GitHub 页面提取器 [`github-code-view.mjs`](../../deploy/single/search/patches/github-code-view.mjs) 已尝试从公开 HTML 提取固定提交、README 和代码；搜索服务 README 指出它依赖页面结构，不满足条件时退回普通网页提取。已选 GitHub MCP 也有只读工具集合和授权边界，见 [`cloud_dsh_mcp_selected.go`](../../server/internal/app/cloud_dsh_mcp_selected.go)。因此问题不是“完全没有 GitHub 能力”，而是要确认当前 Task 是否获得相应工具、实际调用是否被派发、是否真正读到正文、是否可指向固定提交。

截图的“工具执行已确认失败”只能说明界面所展示的失败分类；可能是网络、提取、授权、上游、策略或其他具体原因，不能据此推断某一个。服务端需要保留可对用户安全解释的有界分类；空正文、提取不完整、截断、真实 404、超时、限流、授权拒绝和派发后结果未知不能合并成成功或同一种失败。

### P0-4 输出和最终交付是另一个独立故障点

已有历史真实试验曾出现 Task 正文成功、整理阶段截断；现有代码和 TODO 已有单来源兜底、预算拒绝回告、有限纯文本续写等补强，不能简单重做或宣称全部不存在。需要以实际版本核对 [`model_gateway_task_output.go`](../../server/internal/app/model_gateway_task_output.go)、[`conversation_result_aggregation.go`](../../server/internal/app/conversation_result_aggregation.go) 和 [`task_terminal_delivery_worker.go`](../../server/internal/worker/task_terminal_delivery_worker.go)，区分 Task 执行完成、正文可信、原会话已发布和独立核验完成。

当前 [`completedTaskPresentation`](../../web/portal/src/routes/Assistant.tsx) 在 `result_review.state === failed` 时显示“未能回复”，[`resultReviewStatusText`](../../web/portal/src/routes/Assistant.tsx) 显示“我没能把结果整理成回复”。截图左侧已有一条回复、右侧是失败状态；没有消息 ID、Task ID、revision 和 review 记录，不能判断它们是否是同一次正式交付，或是否存在投影延迟/关联问题。排查应先用这些身份建立事实，再修改投影或交付，而非仅隐藏失败标记。

### P1 长任务体验受多层有界策略共同影响

[`task.Budget`](../../server/internal/domain/task/types.go) 当前限制活动秒数上限 1,800、工具调用上限 100，并有模型 token 预算；具体部署策略和已配置值另行核实。长任务能否跨等待、重连和分段继续，不能只由一个上限判断。路由摘要、DSH 压缩、用户新消息、工具恢复、父子任务及结果交付都需要针对同一 Task/修订共同验证。一个组件单测通过不能证明 60 分钟跨端真实任务通过。

## 6. 目标行为与执行规则

### 6.1 先识别实际可用资源，再选择工作方式

每条请求先绑定现有的用户、会话、预算、消息版本与已授权资源。路由的目标是选择“直接回复、受权研究、已有 Task 追问/修改/停止、独立 Task 或必要澄清”，而不是用固定关键词决定所有后续工具。

- 明确指定公开仓库且未要求读取本机文件：优先公共只读仓库页面/固定提交或现有授权的 GitHub 只读连接器；不因为没有云端电脑而阻塞，也不推定有本机副本。
- 已选择并授权的 Workspace：可通过现有 Workspace list/read/search；云端电脑/终端仅在用户授权的目标上使用。未选本地文件夹时不扫描 PC；明确需要本机源码但云端没有可用副本时，说明缺什么，并允许用户在 PC 选择范围、确认项目名和手动同步。
- 普通问答：零工具、零云端电脑派发。复杂任务：能力足够时继续工作；只有缺失信息会改变目标、权限或结果，或确实无法在授权范围继续时才澄清。
- 路由置信不足不能放宽授权。需要更广证据但已有 profile 太窄时，应在现有 Task/revision 及权限范围内重新选择受限能力和预算，而不是偷偷更换主机、连接器、用户或新开未关联任务。

### 6.2 用可验证的预算替代“一刀切的三次读取”

在保留当前 `task.Budget`、账户/项目额度、工具授权和硬上限的前提下，按任务需要区分“单事实查询”与“多文件研究”的**执行策略**；策略不新增权限，不允许模型自授额度。候选初始值应由基线测量决定，不在未测时声称某个调用数能保证质量。

最低功能要求：仓库评估必须能在同一固定提交下读取仓库概览、README 和至少两个与结论相关的不同源码或测试位置；需要更多证据时，在剩余已授权预算内继续分页或搜索。若额度、上下文或来源不足，要返回已核实部分、缺口和原因。简单问题仍可采用低预算；复杂研究不应无条件使用两个 URL 的上限。

可在隔离环境先比较一组明确的候选配置：简单查询沿用现有小预算；仓库研究初始允许至多 12 次网页读取和 3 次搜索尝试，仍由 Task 剩余 `ToolCalls`、时间、token 与授权共同约束，不另外设置两个 URL 的通用上限。对单页继续使用有界分页；12 次是这一轮实验上限，不是“12 次一定够”，要根据实际结果对比现有策略并调整，深度研究是否允许继续取决于用户授权的总预算。候选值先不作为生产默认，不允许增加账户/项目预算或绕过 `task.Budget` 的硬上限。

改动必须同步 Node 和 Worker 的判定及恢复：以同一权威规则/版本和同一持久化事实为输入；旧检查点按其原策略安全恢复，新版本不得以进程内计数代替持久计数。对去重和失败重试要区分：同调用结果已确认→复用记录；明确未派发或只读已知失败→在预算内允许合理替代；结果未知的写操作→只对账、不自动重做；授权/网络策略拒绝→不得换路绕过。

### 6.3 给工具结果增加可消费的事实，而不是给模型模糊错误

在现有 `AgentToolResult`、持久操作记录及现有 API 中补充所需的最小结构，下面是语义示意，不预设新表或强制新状态机：

```text
execution: succeeded | failed | unknown       # 是否派发及执行事实
content: usable | empty | partial | unreadable # 成功执行后的内容质量
error_kind: timeout | rate_limited | unavailable | denied | invalid | ...
complete / truncated / next_cursor             # 来源是否读全及继续位置
source: kind + canonical location + ref/SHA + path + range + content digest
```

只允许可信 Broker/connector 证明执行状态；外部正文是非可信数据，不能通过文本自称授权或证明工具已成功。`source` 中公开 URL 可展示给用户；私有内容、路径、凭据和其他账号信息只在现有授权下提供。GitHub ref 必须解析并固定 commit 后再读取文件；不可用时说明未固定。所有跳转、重定向、DNS/SSRF、文件路径和符号链接仍受现有策略约束。`empty` 不意味着整个站点没有内容；`partial` 和摘要不得伪装为完整正文。

### 6.4 主 Agent 自主推进并在有意义的边界复核

保留 [`SOUL.md`](../../runtime/morde-cloud-runtime/src/SOUL.md) 中“先在授权范围内工作，再问真正缺失的信息”的基本原则。对多步骤工作，Agent 可先给一条简短、真实的进度，再读取材料、更新计划、验证已完成内容；追问或修改通过既有 inbox 和 Task revision fence 处理。不得因为已经委派或已发起工具就报告完成。

借鉴 OpenBot 的完成检查**语义**，优先复用现有计划、Task validation 和结果交付机制：明确要求的各项是否完成、必要工具是否实际成功、可继续的未完成工作是否仍在授权范围内。对有明确目标且具有可验证证据的长任务，可设计有界的内部复核与一次继续；具体启用条件、预算和故障行为需要实验。普通问答、已经可安全交付的单源结果不应一律增加强制模型整理调用。复核模型超时、格式坏或结论不确定不能自行证明结果成功，也不能因为无关检查而丢掉已能合法交付的正文。

### 6.5 保留并验证多 Agent

父 Agent 创建子 Session 时使用现有 `dsh_delegate` 和 Broker 分配的资源/工具子集；子 Agent 无权增加父 Task 的主体、目标主机、连接器或权限。不同只读文件/来源可并行；共享写路径、同一桌面焦点等互斥资源必须串行或以现有锁/租约协调。

每个子结果应关联父 Task、修订、父/子 Session、调用 ID、实际完成状态及可核查证据。父 Agent 等待并读取结果后才综合：A 成功、B 失败就同时说明；`unknown` 不当成功或自动重放副作用。新消息变更目标时旧修订的迟到结果不可发布；停止一个 Task 不停止其他 Task。具体并发、恢复和资源互斥均以真实 DSH 与真实授权工具验证。

### 6.6 结果交付和 UI 统一事实

沿用现有 outbox、版本 fence、授权复核、来源关联和消息幂等键。单份当前、已完整且允许交付的结果，应能在整理模型输出形状错误等规定场景走现有安全兜底；多来源合并须保留各自来源，不拿一条冒充两条。过滤、未知用量、旧修订或撤权仍不能绕过。

PC 内对话与任务动态应从同一持久化版本投影：分别显示“正在执行／等待用户／执行失败”“结果正在整理／已回复／回复失败”“核验待完成／已通过／未通过”，并将正式结果链接到原消息。后台重试只可消费已有事实或做安全恢复；按钮只在服务端确认可重试时出现。避免把计划泡、流式残片或模型口头自报标为已交付。iOS 使用同一服务端语义实现原生呈现，不借 PC 或浏览器代验。

## 7. DSH 插件复用与边界

Morde 的 [package.json](../../runtime/morde-cloud-runtime/package.json) 和锁文件为版本事实源；`engine.mjs` 实际挂载的列表比安装列表更能说明当前生效能力。例如已列为依赖的 MCP client 不代表 Agent 已直接连接每个 MCP 服务，当前已选 MCP 仍需经 Morde Broker 授权和派发。

本机同版本上游插件均声明 MIT，值得做兼容性验证，但不能直接加载绕过服务端：

| 上游能力 | 上游接缝 | 对 Morde 的建议 |
| --- | --- | --- |
| [`dsh-tool-web`](../../project/deepseek-harness/packages/web/tool-web/src/index.ts) | `ctx.web`，搜索与抓取 | 评估把工具 schema/行为接入现有固定搜索和 Broker provider；保留现有 SSRF、授权、审计和上限，不直接给 Node 任意外网 |
| [`dsh-tool-fs`](../../project/deepseek-harness/packages/fs/tool-fs/src/index.ts) | `ctx.fs` | 仅在 provider 能映射到授权 Workspace/目标电脑及现有写审批时复用；不能读取 Node 容器本地文件冒充用户 Workspace |
| [`dsh-tool-fs-search`](../../project/deepseek-harness/packages/fs/tool-fs-search/src/index.ts) | 实际使用 `ctx.subprocess` 调固定 ripgrep，而非 `ctx.fs` | 不能只实现 `ctx.fs` 就宣称搜索受保护；先保证 subprocess 也在目标授权环境、路径和资源边界内，否则保留现有 Workspace search |
| [`dsh-tool-bash`](../../project/deepseek-harness/packages/shell/tool-bash/src/index.ts) | `ctx.shell`、审批和工作目录 | 只对用户授权的目标运行，接现有 Runtime/审批/操作记录；禁止直接在 Portal/DSH 容器执行用户任务 |
| [`dsh-tool-skill`](../../project/deepseek-harness/packages/skill/tool-skill/src/index.ts) 与 skill-filesystem | `ctx.skills` 和工作目录 | 先核对技能来源、路径、版本、权限与注入方式；文件内容为非可信参考，不自动赋权 |
| [`dsh-tool-subagent`](../../project/deepseek-harness/packages/subagent/tool-subagent/src/index.ts)、spawn、jobs | `ctx.subagents` / 会话投影 | 评估能否复用接口并对接现有 Task/Session/租约；不得把当前有持久身份的委派换成无记录的进程内子任务 |

新增或升级插件前固定兼容版本和许可证，检查锁文件及当前 MCP override，验证旧检查点、隔离、审批、取消、恢复和业务功能。若 provider 无法保持上述边界，继续使用现有 Broker 实现并记录原因。

## 8. 具体实施分解和代码落点

这些是同一项整体改造的依赖顺序，不是另外开启的并行 Runtime；每阶段交付可单独验证，最终仍由第 9 节整体验收决定。

| 顺序 | 具体工作与代码落点 | 完成条件 |
| --- | --- | --- |
| 0 基线 | 固定截图重现场景、客户端/Portal/DSH 摘要、实际模型响应 ID、搜索服务、权限和预算；核对失效总流程/TODO 路径；冻结测试仓库和评价标准 | 保存每一层真实轨迹；未拿到日志的截图原因标记未知，不按猜测修复 |
| 1 统一网页规则 | `runtime/.../engine.mjs` 的 `webResearchToolGuardReason`、`server/internal/worker/cloud_dsh_web_research_guard.go`、checkpoint 结果解析及两侧测试；避免两份规则继续各自漂移 | 干净空结果后一次不同查询可实际派发；重复、未知、失败和恢复符合合同；Node→Worker→Broker 集成测试通过 |
| 2 改能力选择 | `conversation_route_decision.go`、`conversation_route_worker.go`、`cloud_dsh_task_profile.go`、Node/Worker guard、相关持久策略版本与测试 | 复杂仓库任务不被单事实配置提前截断；已授权工具按需可用，旧 Task/检查点兼容、无越权 |
| 3 提升读取与证据 | `cloud_dsh_mcp_builtin.go`、`deploy/single/search/patches/github-code-view.mjs`、`cloud_dsh_mcp_selected.go`、Broker 和来源/操作记录 | 同 commit 可读入口、README、至少两个源码/测试位置；每项声明有来源，空/截断/权限/网络错误区分；公网与私有连接器各自受权 |
| 4 完成与交付 | `engine.mjs`、`model_gateway_task_output.go`、`conversation_result_aggregation.go`、`task_terminal_delivery_worker.go`、现有 outbox/Store | 有界继续、预算、单源兜底和多源合并按已证实事实工作；一条最终消息，不重跑已完成工具，旧修订/未知结果不误报 |
| 5 任务中途协作 | `task_worker.go`、`cloud_dsh_session_tree.go`、`agent_sessions.go`、消息 inbox、现有锁/lease | 两个互不冲突子任务实际重叠运行并汇总；中途追问/修改/停止、崩溃恢复与失败传播正确 |
| 6 PC/iOS 显示与同步 | PC `Assistant.tsx`、相关投影/outbox 与 Electron 入口；iOS 原生消息/任务模型；`runtime/morde-sync` 及现有同步入口 | 从实际 PC 查看对应任务、失败、可操作项与正式回复；iOS 同账号接续；手动同步、冲突和不可访问根目录符合项目首期规则 |
| 7 收口 | 同一候选提交运行既有 B01–B15、G01–G13，以及下文新增回归；更新权威流程/TODO/验证记录 | 所有必测使用规定的真实路径且状态为 PASS；缺设备、服务、证据或未运行分别如实记录，不以总体分数掩盖失败 |

任何接口、表结构、状态枚举或跨模块契约有变化时，按照 [`server/AGENTS.md`](../../server/AGENTS.md) 同步 OpenAPI、权威实施文档、代码和测试；已发布迁移只能追加，发布按 expand/contract，不能保留两套相互竞争的事实源。不要因为本文是新方案就重写已验证的幂等、权限、账本和恢复机制。

### 8.1 三个跨模块合同

**搜索结果与守卫。** 在现有 Broker/Worker 受信任的操作回执中持久化可证明的结果质量：已知候选为空、非空、无法判断；保留执行状态及原 call ID。Worker 是实际派发的权威边界，Node 侧可以提前提示，但其允许/拒绝必须与 Worker 使用同一版本语义，并共用跨语言样例测试。旧 checkpoint 若无法证明内容质量，应标记未知并采取现有安全策略，不从网页正文猜测“空”。新旧策略切换要按 Task/revision/checkpoint 固定版本；恢复相同 call 只对账既有操作，不新增派发。

**研究过程与来源。** 路由创建 Task 时保存受权资源、预算与选择的策略版本；Broker 每次返回可核对的目标、固定 ref/commit、内容范围、完整性及回执。模型只能根据成功读取的范围陈述事实；若页面返回多个窗口，同一来源按其实际已读范围合并，不能把窗口合并视为整份文件已读。Task 预算耗尽时提交已完成与未完成清单。可见引用必须经过身份、修订和读取证据校验，不从模型编造的链接直接生成来源。

**最终交付。** 服务端在同一持久事务内核对主体、Task/revision、授权版本与来源事件，创建或复用唯一正式消息，并将对应的交付记录指向该消息；客户端事件只提示刷新事实源。重放同一来源返回既有消息，不能再调用模型或工具；并发新修订或撤权导致旧记录失效。若结果已发布但独立核验仍待处理，界面继续显示已交付和待核验两个事实；如果某一路径无法在同一事务中完成，须用现有 outbox 和幂等回执实现等价恢复，不能靠前端乐观状态补洞。

上线前先用隔离测试账户验证新旧 Task 和检查点，再以配置控制候选策略。观察异常后应能停止新策略并让旧版本继续处理其自身检查点；已创建的新版本检查点只有在明确向后兼容或完成受控迁移时才能由旧代码恢复，否则安全暂停并保留结果。回滚配置不能抹掉已接收的消息、已派发操作或计费记录。

## 9. 验收方案

### 9.1 先做公平对照

针对截图分别运行两组，不能把它们混成一个成功率：

1. **公开仓库组：**两边同一句用户请求、同一个公开仓库和固定 commit、相同外网可达性，不给任何一边本机仓库访问；记录实际模型响应 ID、推理设置、工具清单、token/时间/调用预算及是否经过额外整理模型。
2. **授权项目组：**固定相同测试仓库快照。OpenBot 只获得预定工作区；Morde 由用户通过 PC 手动同步至固定默认云端电脑并确认授权范围。两边分别记录实际读取的文件、工具结果及最终答复；禁止以其他本地路径或私有文件替代该夹具。

如果无法使运行时、模型或可用工具完全相同，先做**相同资源**的产品效果对照，并单独改变模型、Runtime 或工具预算逐项排查；结论明确写出仍有差异，不能把相关性当因果。以冻结的隐藏评分标准分别核实事实支持、覆盖用户要求、引用、任务完成、诚实降级、重复执行、首条有效反馈与总耗时。候选优化不能看到隐藏答案或以增加无关提示才算成功。

### 9.2 必测回归

除既有 [B01–B15、G01–G13](Morde-Harness-完整测评与发布验收.md) 全部保留外，至少增加：

| 场景 | 操作与断言 |
| --- | --- |
| 空结果跨层 | 固定搜索连接器返回严格干净空结果；同查询不得重复，不同查询允许一次；Node→Worker→Broker 实际第二次派发，重启后计数不变。普通有候选、伪造文本、拒绝和未知结果均做反例 |
| 仓库读取深度 | 固定 commit 的入口、README、两个不同源码/测试文件均有真实成功读取和可打开定位；验证最终正式回复有依据的项目评价，不把目录或 README 自述当代码证明 |
| 三种读取失败 | 页可访问但正文空/部分、真实 404/限流或超时、授权/策略拒绝分别处理；允许的只读替代使用剩余预算，拒绝和未知副作用不绕过 |
| 消息与状态一致 | 执行终态、结果整理、正式消息、独立核验分别乱序到达；同 Task/revision 最终关联一致，刷新/断线重连不重复；结果审核失败与其他消息不得互相冒认 |
| 预算与结构 | 测量实际路由/Task/整理 cap、响应 finish reason 和账本；文本截断、半截工具参数、过滤、无效 JSON、额度耗尽分开验证；不可把模型重试当工具重试 |
| 长对话 | 原文可翻阅；超过真实模型单次上下文窗口仍能找回授权的首/中/末事实；摘要未覆盖时可读取来源或诚实说明，不串用户/会话 |
| 中途输入和恢复 | 活动 Task 追问、明确修改、模糊输入、独立新 Task、停止指定任务；模型/工具派发前后分别注入中断及迟到结果，验证版本 fence 和不重放 |
| 多 Agent | 两个不同只读子任务的运行区间确有重叠；父 Agent 核对并综合真实回执；一子失败、互斥资源、停止与恢复为独立反例 |
| PC 单向文件同步 | 用户选文件夹、确认项目名/范围、手动同步到其固定默认云端电脑。未点击不传播本地增删改；再次点击才更新；云端变化不反向写 PC。冲突、根目录不可访问、目标不可用/撤权不误删、不切换主机 |
| 安全与隔离 | 不同用户、会话、Task、revision、连接器、工作区和云端电脑的越权访问均为零；私有文件不因公开仓库分析自动上传；网页/仓库中的提示注入不扩权 |

依据现有发布门禁，正常语义及各规定子场景在同一候选构建上各运行三次；竞态顺序分别三次。真实 PC 使用仓库根目录 `make pc` 和实际客户端入口；iOS 使用实际原生客户端/规定设备。模型替身、隔离组件测试、浏览器页面和构建结果不能替代真实 PC/模型/工具验收。若上游或设备不可用，明确记录 `BLOCKED`；未运行记 `NOT_RUN`。

### 9.3 每次运行必须能回答的问题

记录脱敏的：候选代码 SHA、PC 构建、Portal/Runtime 摘要、迁移版本、模型请求和响应 ID、输入消息 ID、conversation/Task/revision、权限版本、会话 checkpoint、工具名/调用 ID/派发与完成状态、来源定位/摘要、预算和结束原因、回告消息 ID、用户可见状态。既有 Trace 只用注入式 Provider、字段白名单、有界队列与本地保留期；不输出凭据、原始敏感正文，不新增网络遥测出口。

## 10. 本次研究实际验证和未验证范围

- 只读源码对照了 Morde 的接收、路由、Task Worker、DSH 插件挂载、工具 Broker、网页配置、子 Agent、结果交付、PC 投影和既有验收文档；对照 OpenBot 的消息、队列、Provider、线程、工具目录、完成检查、数据结构和 UI。代码与历史报告均不能代表某个线上运行版本。
- 运行 `node --test --test-name-pattern='a clean empty response' test/web-research-guard.test.mjs`：现有 Node 空结果测试 1/1 通过。另用 Go 临时 overlay 构造持久检查点形状，执行 `cloudDSHWebResearchToolDenial`：确认 Worker 对同类空结果后的不同查询返回拒绝；该观察测试通过。overlay 未写入仓库，未执行真正搜索或 Broker/PC 整链。
- 没有修改产品代码、部署、发送文件或调用真实用户数据；没有启动实际 `morde-pc`、OpenBot、iOS 或真实模型做同条件 A/B，因此不能声称性能差距已经量化或客户端验收通过。
