# Morde 个人 Agent 对话：实施 TODO（精简版）

**依据：**[对话体验设计方案](Morde_对话体验设计方案_精简版.md) 和[任务中断与对话体验实施 TODO](Morde_任务中断与对话体验_实施任务TODO.md) 的 T07/T08。本文件是它们的执行子清单，不替代原清单；本轮各项保持未完成，只有实现并通过对应验收才勾选。

**核对基线：**2026-11-28 初始检查时本地 `release` HEAD 为 `efb05629`，路由、PC 等相关文件有未提交改动；旧清单中的 `a706cf3` 本地不可解析。对话计划功能代码基线为 `release@db4d6a6b`；文档复核时 HEAD 为 `84f1d4b0`，工作树还含未提交改动。以上提交和静态记录都不是部署或实机验收证据。先读现存[总流程](<../Morde 复刻 Muse 最终流程与开发设计.md>)，其中部分旧相对路径已失效，以当前代码位置为准。

**最新续验基线（2026-11-29）：**本次 PC 构建使用源码 `release@16e9643e`；过期 PostgreSQL 语义断言已在 `release@793d7e31` 修正。测试服务仍运行 `release@9c0ec23a` 并已完成 migration `00283`，所以源码验证与部署版本需分别记录。本清单下方记录了部署、PC 和 iOS 的实际验证范围；未勾选项仍表示验收未完成。

项目约定中的步骤总大纲已由提交 `936389c2` 删除，历史版可用 `git show '936389c2^:docs/muse_docs/muse_steps/实施任务TODO/00-总大纲.md'` 只读查阅；它是历史状态，不代表本轮已验收，开始修改对应 Harness 流程前须确认步骤 TODO 的现行维护位置。UI 规范原路径也已删除，本机[备份](../../../morde-docs-bak/ice-cream-blue/morde-icecream-blue-ui-spec.html)与删除提交 `e11fa6e8` 之前的版本 SHA-256 一致，可按此查阅；涉及界面改动前仍应确认规范的项目内维护位置。

**边界：**复用 DSH、授权 Broker、现有路由、任务修订、终态 outbox 和 PC 消息读取；不另建 Agent Runtime 或队列，不改硬预算，不打开生产自动恢复。`project/` 仅供本地参考，生产代码不能引用其路径；可按设计方案列出的候选局部移植，检查许可证并保留相应声明。首轮验收从 `make pc` 构建的实际 `morde-pc` 入口操作；同账号 iOS 接续属于第一里程碑独立验收，不因 PC 通过而默认完成。

## `project/` 参考与任务对应

候选函数、许可证和移植边界详见[对话体验设计方案「本地项目怎么参考和移植」](Morde_对话体验设计方案_精简版.md)。实施顺序是先读 Morde 当前路径，再看参考项目的函数和相邻测试，确认缺口后才移植最小代码；新代码归入 Morde 模块，不能从生产构建引用 `project/`。

- **01、04、05 接管/修订/取消：**对照 OpenClaw `Agent.steer`、`followUp`、`cancelSteeringMessage` 及 ingress adoption 生命周期；复用其语义区分和测试思路。任务身份、授权、幂等与取消/派发竞争仍由 Morde PostgreSQL 路由和持久围栏实现。
- **02、03 进度/失败回告：**对照 `readChannelToolProgress`、`recordGatewaySessionRunFailure` 和失败回告测试；只移植安全过滤、裁剪或文案测试，不替换 Morde 终态 outbox，也不能信任工具自行声明的公开标记。
- **02 PC 消息可见性：**先验 Morde `Assistant.tsx` 的补读和滚动保持；只有实机复现位置跳动时，再考虑移植 t3code 的 `isTimelineScrollTarget`、`createUpwardScrollDetector` 及测试。
- **会话持久化/恢复：**复用 `runtime/morde-cloud-runtime` 已锁定的 DSH `0.2.2-rc.1` 插件及当前 Morde 持久化合同；不复制参考仓库源码或引入第二套 Runtime。

> **语义和事实约束：**验收使用真实 DSH 基于上下文作出决策；示例文案不能作为关键词、正则、整句匹配或场景模板。权限、审批、预算、状态、去重和按钮由程序保证。真实的确定性系统状态兜底可由已确认的结构化事实生成，但不能冒充 Agent 已执行或编造原因。

## 现有合同与剩余验收

- **现有路由字段（`release@16e9643e`）：**`acceptance_plan` 是本轮路由模型可选的用户可见短计划，表达将要做什么及交付什么，只供首次需要后台接管的 `new` 使用；公开网页研究允许在 `tool` 标记被服务端验证并提升为 DSH Task 后携带该计划。当前解析器使用 `DisallowUnknownFields`，且 `tool` 输入的 `acknowledge` 必须为 `false`、提升后服务端才置为 `true`；后续若改合同，须同步提示、解析、校验、提升和持久传递。[现有决策和解析](../../server/internal/app/conversation_route_decision.go)
- **受限网页研究 profile（路由、持久化、最小上下文提示和自动化测试已在 `release@9c0ec23a`）：**路由模型可在 `new` 决策中结构化选择 `agent_tool_profile:"web_research"`，仅用于完整工作只需公开网页搜索/读取和综合的请求；模型也可用经服务端校验的 `tool` 标记触发同一受限 Task，不能绕过 Task 结果核验直接交付网页结论。服务端拒绝未知 profile、非接管、带附件/截断上下文、依赖或合并请求中的 profile，并将有效值写入 Task 上下文；首轮仅开放网页搜索、读取和澄清，跳过个人初始上下文。此 profile 不扩权，也不解决需要个人上下文或其他工具的普通 Task 预算超限；不能按关键词、URL 或固定示例自动选它。
- **短计划约束（已实现，仍需覆盖验收）：**只接受非空、合法 UTF-8、无 NUL 且不超过 200 个 Unicode 字符的文本；计划仅描述未来打算，不能作为授权或执行证据。回传模型上下文时须保持其计划身份，不能将它当成工具结果、已核实事实或最终答复。字段缺失、空值、类型或内容无效时丢弃计划，保留原本有效的路由和真实确认；无效 JSON 或无效路由仍按现有规则处理。快答、状态、澄清、取消及未被提升的工具动作不显示计划；不为计划单独调用模型。
- **消息区分（`task_start_plan` 已实现）：**短计划通过可持久、可跨端识别的结构化类型返回；领域类型、存储、[消息 API](../../server/internal/api/conversations.go)、[OpenAPI](../../server/openapi/portal.yaml) 和 PC 生成类型已同步。个人会话 `GET /api/conversations/{id}/messages` 与项目会话 `GET /api/projects/{id}/conversations/{conversation_id}/messages` 共用消息基类；没有该标记的既有消息保持原语义。计划不能当成最终回复或终态解释：[Assistant.tsx](../../web/portal/src/routes/Assistant.tsx) 对终态补读和状态展示已区分计划与终态；iOS 的[消息解码和合并](../../clients/nanoMuse/android/src/ios/Morde/MordeCredentialExpiry.swift)及[项目会话投影](../../clients/nanoMuse/android/src/ios/Morde/MordeApp.swift)保留该标记。剩余工作是用真实 PC/iOS 验证显示与消息顺序，不重复新增类型。
- **接管与投递（服务端持久路径已实现）：**路由阶段保存候选计划及原消息身份；实际接管时按既有 `task_revision_starts` 和 `agent_acknowledged` 锚点，校验账号、会话、任务、原请求、当前修订与授权，将确认和有效计划以原子方式落库，保证相同来源重复应用只产生一次计划。合并请求沿用已有唯一锚点，不给每条合并消息重复发计划；取消、授权失效、修订过期或任务已结束后不补发旧计划。计划先于最终消息进入会话顺序；无计划时不阻塞执行和交付。后续改动不得改写已发布迁移；剩余工作按下方真实 DSH 和客户端场景验收。
- **现有消息/任务读取（补读路径已实现）：**复用现有消息 API、终态 outbox 和更新通知；PC 在当前消息读取完成后安排补读。仍需验收晚到回告、读取失败、事件丢失、重连和会话切换后重新查询；展示去重按消息 ID 和任务/修订/来源事件，不按文本去重。不得通过刷新来重派模型或工具。
- **跨版本发布（兼容投影已实现，混合版本待验）：**消息 API 默认不向未选择加入的客户端返回计划，新 PC/iOS 可通过类型支持请求读取；需实测旧客户端不会把计划误当终态或停掉补读。项目会话分别按实际 owner、消息 actor 和成员授权处理，不能把会话 owner 当成操作发起人。

## P0 · 接活和原会话交付

- [ ] **01 接活说明｜进行中：隔离 PC 已显示真实接管、计划和 Task 失败回告；测试服 API 已复现接管和计划；真实工具成功与 PC 闭环待验 · T08。** 路由解析、首次 Task 启动持久化、消息 API 兼容投影和 PC/iOS 计划识别已实现；隔离 PC 的实际 Task 在首个模型派发前被预算预留拦截，不能据此认定搜索或 Task 工具已运行。当前工作树补上了受上下文约束的 `web_research` 结构化选择，但须在测试服务器与真实 PC 复验。仍须按下方验收覆盖普通 `new`、公开搜索 `tool → Task`、profile 路径、真实确认时序、取消/过期修订及真实客户端展示。计划是模型的打算，不表示工具已派发；如果没有有效计划，只展示服务端真实的 👌🏻 确认。
  **验收：**普通 `new`、公开搜索 `tool → Task` 和纯网页研究 `new` + `agent_tool_profile:"web_research"` 都能在真实接管后显示有效计划；排队时没有 👌🏻 和计划；无计划或非法计划不影响任务接管；重复消息、合并、重连和 Worker 重启不重复，已取消或过期修订不出现迟到计划。DNS 快答无任务、工具、👌🏻 或计划；有计划时它在最终结果之前。新旧服务端/客户端混用时旧端不会因计划隐藏终态或停掉补读。

- [ ] **02 原聊天真实交付｜进行中：隔离 PC 已在原聊天显示一次真实快答和一次 Task 失败终态；补齐旧修订迟到回告回归；成功工具结果与真机晚到/重连待验 · T07/T08。** 已修正计划消息不得充当最终回复，并在当前消息读取结束后安排补读；仍须分别定位并验收工具派发、DSH 综合、原会话落库和当前窗口显示。复用 [终态 Worker](../../server/internal/worker/task_terminal_delivery_worker.go) 及 [outbox 发布事务](../../server/internal/store/postgres/task_terminal_delivery_delivery.go)。处理终态事件早于回复、超过现有有限补读时间才发布、重复/乱序事件、网络恢复和切换会话。用户停在底部时自动看到新消息，翻看历史时保持位置并可跳到最新。
  **验收：**① 新闻候选一新一旧，模型只交付有来源证据的一条并说明区别；② 隔离副本中对照两份在执行的文档和固定提交，仅修改指定精简版、保留原文。两例都在原会话自动显示一次最终交付，来源或文件可打开。另延迟终态写入至现有补读窗口之后，确认当前窗口仍能显示；关闭 PC 再重开后结果仍在，工具派发数不增加。

- [ ] **03 失败也要解释｜进行中：首个 Task 模型请求在派发前因预算预留被拒绝，PC 原聊天已收到一次真实解释；“搜索成功后最终整理失败”的隔离 outbox 通过，真实 PC 联验待做 · T07/T08 · Worker、PC。** 复用白名单事实、来源事件及原会话回告；只说明已确认做了什么、哪一步停住、是否需要用户行动。只有服务端返回当前有效且本用户可操作的批准、澄清或安全重试才展示入口；原因或操作结果未知时如实说明，不自动重派。
  **验收：**分别覆盖“首个 Task 模型请求在 provider/工具派发前被预算拒绝”和“搜索已结算、最终整理请求在派发前被预算拒绝”两种位置，断开 PC 再重连；记录各阶段的 provider/工具调用数，第一种不得伪称搜过，第二种不得重跑已完成搜索，同一来源只出现一条说明。若事件没有细分输入预留与输出上限的数据，不据错误类别推断具体预算分量。另测真实澄清可继续、过期或撤权入口不可用；计划气泡不能使失败说明消失。

## P1 · 对话能改、能停

- [ ] **04 中途纠正｜进行中：真实 Node DSH + 隔离 PG 修订/迟到回告回归通过，指定语义和实机待验 · T08 · 路由、Worker。** 复用 [补充与修订](../../server/internal/store/postgres/conversation_route_actions.go)：安全补充送入原任务；改变目标、交付物或范围使用同一任务的新修订。只有新要求被受理才确认，复用仍适用的已验证事实；在执行和交付前重验任务、修订和授权。用户未明确指代时先澄清，不影响其他任务。
  **验收：**执行中由「检查项目」改为「只看 Harness、跳过模型预算、再给一张图」，记录原 Task ID、新 revision 和实际输入；最终只交付新范围的审查与可打开的图。注入旧修订迟到结果，不能覆盖或作为新终态；另一独立任务继续运行，已发生的旧操作按事实说明。

- [ ] **05 询问和取消｜进行中：PG/Worker 取消与派发围栏通过，真实会话取消入口待验 · T07 · 路由、Worker、PC。** 仅在缺必要决定或目标不明确时提出具体问题，使用现有澄清、审批与停止入口；关联任务及版本，在批准后和每次新派发前重验状态和授权。取消/修订与派发资格的状态检查和操作账本登记应有同一事务或等价的持久围栏，避免检查后才收到取消仍按旧状态发出新操作。取消阻止后续派发；已取得派发资格或已发出的操作按账本核对成功、失败或结果未知，不承诺撤销。
  **验收：**隔离环境下「部署 release」缺目标时允许只读准备，远端派发为 0；取消后过期确认和迟到 Worker 结果不能启动部署。再测取消与派发竞争、两个活动任务只停止指定任务，以及讨论「不搞了」这句文案时不触发取消。

## 联合验收和收口

- **顺序：**先在当前版本定位并修 02/03 的成功与失败交付，再完成 01；04 可在不与上述任务写入相同文件的条件下验证，05 验证取消与澄清。01 的消息标记必须与 02/03 的终态识别一并联调，不得单独宣称闭环。
- **真实语义：**五个场景各加两种未写进提示词的等义表达、一条同词异意反例；同一句追问配不同任务上下文，核对 DSH 决策、任务与修订、授权、工具实际派发数和最终消息来源。模型输出正确但实际没执行或交付，不算通过。
- **身份和持久性：**用同一账号的两个会话及第二个账号验证隔离；测试重复提交、重连、关窗、Worker 重启、旧事件晚到、撤权和消息分页，不重复执行、不跨会话显示。实际 iOS 用同账号打开同一会话核对已保存的确认、计划及最终结果；未能实测就记录未覆盖范围。
- **记录：**每例保存实际服务端提交、PC 构建来源、原会话及 Task/revision、接管/计划/终态的消息或事件身份、工具派发次数、来源和可打开的产物，以及失败或未覆盖原因。同步 [T07/T08](Morde_任务中断与对话体验_实施任务TODO.md)、总流程及相关验证记录；没有真实 PC 证据就保持未完成。

### 2026-11-29 本轮代码与验证记录

- **基线与范围：**本地 `release@db4d6a6b` 含本轮代码，未推送、未部署；工作区另有未提交的语音输入改动（`AssistantVoiceInput.tsx`、对应测试及语音按钮文案断言），与本任务无关，本轮未纳入。对话体验设计方案的五个场景、真实 DSH 语义和 PC 验收边界仍适用，无需更改其目标定义。
- **已实现：**路由可选 `acceptance_plan` 及长度/内容校验；普通 `new` 与符合条件的公开工具提升路径保留计划；计划在首次 Task revision 启动事务中按 owner、会话、发起人及原用户消息关联校验并只落一次。新增 `task_start_plan` 消息类型和 migration `00283`；消息 API 对旧客户端默认隐藏计划，新客户端通过类型支持请求头选择加入。PC 不再把计划当终态助手回复，并在消息刷新完成后安排补读；iOS 解码、合并和项目会话投影保留计划标记。
- **自动化通过：**`go test ./internal/app -count=1`、`go test ./internal/api -count=1`；本地 PostgreSQL 定向用例 `TestTaskStartPlanAppearsOnlyAtInitialDurableTaskStart`；Worker 路由 4K 最小上下文及相关上下文收缩定向用例；Portal `npm run typecheck`、`npx vitest run src/app/api.test.ts src/routes/Assistant.test.tsx`（407/407）；`npm run generate:api`；`git diff --check`。完整 Worker 包未记录为通过，不能据定向用例推定整包通过。
- **PC 构建与实机：**在本地工作树运行 `make pc`，Portal、Workbench、Electron 构建完成并启动了隔离 profile 的 `morde-pc`。桌面自动化无法区分该实例与已有同 bundle 窗口，因此未发送测试消息或操作已有会话；清理隔离实例时对已启动 Electron 发送 SIGINT，顶层 `make pc` 因此返回 130。PC 真实交互验收未通过也未完成。
- **未覆盖：**未用真实 DSH Provider 验证路由、搜索或最终回复；未在测试服务器登录或部署；未运行 iOS 原生客户端；未验真实回复晚到、断网重连、切换会话、滚动保持、Worker 重启、旧端与新端混用。01/02 的验收框保持未勾选；03–05 的联合语义场景和真实 PC/DSH 验收仍未完成，T07/T08 继续进行中。

### 2026-11-29 补充定向验证记录

- **03 失败回告：**当前工作树加入预算预留在模型派发前失败时的结构化事实识别及确定性回告，说明没有可核验结论、无需用户补充或批准、不会自动重试。`go test ./internal/app -run '^TestTaskTerminalDelivery(BudgetRefusalWasNotDispatchedRequiresVerifiedReservationFailure|ExplainsTaskBudgetReservationFailure)$' -count=1` 与 `go test ./internal/worker -run '^TestTerminalDeliveryBudgetFallbackStatesNoUserInputOrApprovalNeeded$' -count=1` 均通过。尚无“搜索已成功、最终整理预算拒绝、Worker 投递原会话、断网后 PC 重连”的联合 PG/Worker/客户端验收。
- **04 修订：**既有安全补充、新修订、顺序和版本围栏用例通过：`go test ./internal/store/postgres -run '^(TestConversationRouteCreatesOneHostlessTaskAndRecordsRevisionIntent|TestConversationRouteSteersOnlySafeRunningTaskSupplement|TestConversationRouteNeverAppliesRevisionsOutOfMessageOrder|TestConversationRouteUpdateOnlyAdjustsReferencedRunningTask|TestConversationTaskRevisionFenceBlocksProgressAndStreaming)$' -count=1`；Worker 恢复用例 `go test ./internal/worker -run '^TestCloudDSHCompletionRaceRecoversPendingSteerOnSameSession$' -count=1` 通过。它们未覆盖本清单指定的真实 DSH 语义和 PC 产物展示。
- **05 取消/派发竞争：**新增 `TestTaskCancellationSerializesWithMCPConnectorDispatch`，用本地 PostgreSQL 验证取消先提交时派发被拒绝、派发先提交时任务记录 `cancel_requested`；`go test ./internal/store/postgres -run '^TestTaskCancellationSerializesWithMCPConnectorDispatch$' -count=1` 通过。该用例验证存储竞争边界，使用模拟连接器，不代表真实远端部署或外部调用已验。
- 以上新增验证基于当前未提交工作树，不是 `release@84f1d4b0` 提交内容，也不构成 PC/真实 DSH 验收；03–05 继续保留未勾选。

### 2026-11-29 续验记录（`release@93a09731`）

- **分支与部署：**本地分支和测试服务器均为 `release@93a09731`。服务器数据库从 migration 280 升到 283；部署后服务、`/healthz`、`/readyz` 均正常。部署脚本 P0 smoke 为 5 pass、0 fail、5 exception；5 项 exception 是缺少测试数据库 DSN 或必须用真实 PC/DSH 才能运行，不是通过项。脚本不部署 `web/portal`；PC 应用仍须按本清单单独验收。
- **本地后端验证：**`go test ./internal/app ./internal/api -count=1` 通过；PostgreSQL 定向用例 `go test ./internal/store/postgres -run '^TestTaskCancellationSerializesWithMCPConnectorDispatch$' -count=1` 通过。Worker 两个真实 PG 集成用例 `go test ./internal/worker -run '^TestTaskTerminalDeliveryBudgetOutboxPublishesOneWhitelistReply$' -count=1` 与 `go test ./internal/worker -run '^TestCloudTaskMCPTerminalDeliveryCancelDispatchFence$' -count=1` 均通过；完整 `internal/worker` 包未作为整体通过记录。
- **iOS：**`MordeConversationMessageTests` 26/26 通过，iOS Simulator Debug 构建成功。未登录真实账号发送消息，也未从 iOS 打开 PC 所用的同一会话，因此不能算跨端接续验收。
- **PC 实机：**使用隔离 profile 的实际 `morde-pc` 连接测试服务器。简短 DNS 问答收到真实 DeepSeek 回复，符合无 Task 快答。随后只读查询 DeepSeek Harness README：PC 原聊天显示接管确认与计划，并收到一次终态失败解释。Task ID `qixl7cnq`、会话 ID `cx3uix02`；服务端事件显示 `model_call_reservation / task_budget_exhausted`，Task provider 调用和工具调用均为 0，终态消息投递已应用。故障发生在首个 Task 模型调用预算预留阶段，不是“已搜索、最终整理失败”；没有取得 README 链接或要点。用于本次操作的隔离 PC 构建来自此前 `db4d6a6b` 时代的本地构建，未针对 `93a09731` 重新运行 `make pc`，所以不能据此验收最新 PC 源码。
- **Worker 测试夹具：**当前工作树对预算/outbox 和取消/派发 Worker 集成测试作了隔离数据库及模型连接夹具修正；两条定向测试均通过。相应 Worker 测试文件仍未提交，不能记作 `release@93a09731` 已包含。
- **参考项目：**复核采用 Muse Desktop `874f98e49853`、t3code `445d32c2c3ab`、DeepSeek Harness `fcc0ad462172`；OpenClaw 快照包含在根仓库，不含独立 upstream Git 元数据，见[对话体验设计方案](Morde_对话体验设计方案_精简版.md)。
- **仍未验收：**真实公开搜索与成功交付、搜索后摘要预算失败、关窗/断网后重连、晚到消息、切换会话、滚动位置、Worker 重启、旧新客户端混用、真实澄清/取消入口、跨 iOS 同会话接续及两个 Task 并行修订场景。01–05 保持未勾选，T07/T08 不可标完成。

### 2026-11-29 预算拒绝定位与网页路由补强（`release@441cde63` 基线上）

- **故障证据：**测试服务上的隔离 PC Task `qixl7cnq` / 会话 `cx3uix02` 在模型派发前停止。结构化日志记录 Task 预算 50,000、输入预留 50,930、输出上限 2,048、总预留 52,978；provider 与工具调用数均为 0。只读 Task 上下文中没有 `web_research` profile。该计数只说明整份首轮请求估算超限，未拆分 prompt、消息与工具定义，不能断言哪一部分占主因。
- **代码补强：**在完整、无附件、无依赖和非聚合的路由上下文中，路由模型可明确选择 `new` + `agent_tool_profile:"web_research"`；服务端只接受已知 profile 和真实接管，Store 保留其 Task 上下文，Worker 继续应用网页工具 allowlist 和原授权。兼容原有经过校验的 `tool → Task` 路径；没有新增关键词/URL 路由。4K 最小上下文请求不全局携带 profile 字段，profile 指引仅在允许的上下文出现。没有改 50k 硬预算；该机制只适合纯网页研究，不能修复需个人上下文、桌面、文件、写入或委派的普通 Task 超限。DSH 目前不接受 `deferLoading`，本轮未改其固定工具定义/恢复合同。
- **本地自动化：**`go test ./internal/app -count=1` 通过；`go test ./internal/worker -count=1` 首跑暴露 4K 路由上下文余量问题，修正后重跑通过（95.433s）；`TestConversationRouteActiveTaskControlEvidenceFitsMinimumWindow` 通过；PostgreSQL profile 定向用例通过；新增 Worker profile 路由定向用例通过；`git diff --check` 通过。后续提示调整已进入 `release@9c0ec23a` 并部署到测试服务，真实客户端续验见下方记录。
- **验收状态：**该记录时 profile 路由、网页搜索与原会话结果交付仍未由真实 PC 证明；不把先前预算失败改写成“已搜索”。后续续验只确认 profile 路由，网页读取仍失败。01–05 继续保持未勾选。

### 2026-11-29 release PC 构建与网页研究续验

- **源码与测试服务：**本地 `release@16e9643e` 上执行 `MORDE_TEST_USER_DATA=/tmp/morde-pc-personal-agent-release-16e9643e make pc`，Portal、Workbench、语音 helper 静态探测及 TypeScript 构建成功。测试服务实际仍运行 `release@9c0ec23a`，不是当前 `16e9643e`。
- **PC 验收限制：**系统里同时运行着此前的打包 `morde-pc`、旧 Electron 窗口和此次 `make pc` Electron 进程。桌面自动化按应用名绑定到旧窗口，无法安全地选中此次 `make pc` 进程；因此没有通过该开发实例发送消息，不能把其他窗口里的操作记成当前源码的 PC 验收。
- **独立服务端路由探测（不计入 PC 验收）：**此前打包客户端里的新旁聊请求读取公开 GitHub README；数据库记录路由选择 `action=new`、`agent_tool_profile=web_research`。Task `qtklfnlo` 完成了终态投递，但 `morde_web_read` 两次均以 `tool_execution_failed` 结束，未成功读取任何来源；回复如实说明未读到内容，且没有编造 HTTP 状态或重定向原因。此结果只证明该次请求确实选择了受限 profile 并交付了失败说明，不证明网页读取、公开搜索或 PC 源码验收通过。
- **后端自动化：**`go test ./internal/app -count=1` 与 `go test ./internal/worker -count=1` 通过。完整 PostgreSQL 包首次发现旧语义用例仍期待网页工具直接执行；已把断言更新为网页工具必须经 Task 核验，随后 `go test ./internal/store/postgres -count=1` 通过。测试断言修正已提交于 `release@793d7e31`；本次客户端与服务端结果记在本条续验记录。
- **剩余状态：**网页搜索与读取成功、同一会话成功结果交付、断网/关窗重连、真实 `make pc` 路径、iOS 接续和并发场景均未验收；01–05 继续保持未勾选，T07/T08 仍未完成。

### 本轮续验：已知公开仓库优先直读、旧修订不能结束补读

- **基线：**从远端 `release@d237928a` 在同一工作树开发。测试服 HTTPS 能登录，无需重置管理员密码；不修改配置或数据库。测试服部署 SHA 无法由公共接口确认，执行机无法连接该主机的 SSH。
- **真实服务复现（API，不等同 PC）：**独立旁聊 `cevvl4qd`。DNS 请求 `mycgfbsr` 在原会话得到一条实际回复，没有 Task。原样请求「你看看github lizhongxuan/morde 项目」`m285u3t8` 创建 Task `qxub4bc4`、带真实接管和一个计划，最终 `m9x4h8a2` 也回到原会话，但明确称网页搜索报错、只看了首页、未读 README，并有旧版正文回执。这是已复现的读取失败，不是成功交付；不能据通用错误反推搜索上游 HTTP 状态。通过 API 退出隔离测试安装会话。
- **已证实的代码冲突与改动：**路由/工具提示说可直读已知来源，DSH 的受限网页研究系统提示却明确要求先做一次搜索。统一为已知来源先直读、仅在需要发现信息时搜索、证据足够就停止；保留授权、次数、去重和出站限制，不按用户输入关键字分流。已应用的消息若带 Task/修订证据，必须匹配当前修订才算当前交付；只有旧版未携带此证据时沿用兼容判断。
- **读取器独立实测：**当前锁定 `mcp-searxng` 切换到仓库补丁版本后，实际访问 GitHub 的 `release` 目录，拿到固定提交 d237928a，随后读出了该提交的 [README 正文](https://github.com/lizhongxuan/morde/blob/d237928ad00baf03d97357985a1fcd41d3ee8238/README.md)，不是页面导航或候选片段。这证明当前读取器路径可用，不证明测试服已安装此版本或 SearXNG 一般搜索已恢复。
- **自动化：**Runtime 网页研究规则 11/11、PC 聊天组件 344/344 通过。隔离 PostgreSQL + Worker 9 个顶层定向用例通过，含初次接管计划、单次终态发布、旧输入失效、真实 Node DSH 修订、备用读取、预算失败回告与取消/派发竞争。PC 新增用例使开始计划、后到的旧修订回告不停止补读，直到匹配当前修订的真实消息出现一次；补读不重新提交用户消息。
- **参考：**[Muse 正常对话与后台活动分离](https://muse.ai/blog/how-we-designed-muse)、[Grok Bot 有结果/需要操作的区分](https://docs.x.ai/grok-bot/settings-and-notifications#understand-attention-states)。参照 OpenClaw 的持久接管/回告与 Hermes 的有界失败恢复，不移植上游引擎。仅按上述证据更新 01–05 进度，不把 API、模拟模型、组件用例或读取器验证涂成真机验收。新提交联机整链、真实 Mac/PC、iOS 接续、实际断网与重连仍待验。

- **任务命名：**路由的同一次模型调用可返回短 `task_title`，描述动作与对象。新任务的 `display_title` 单独持久化和通过 API 投影，原始 objective 不改；无有效标题的新对话任务显示「后台任务」，旧任务兼容显示。不额外调用模型，不把标题当作授权、终态信息或执行输入。新增 migration 284；测试环境部署需先迁移再上线依赖该列的后端。
- **避免分支假通过：**同一 README 在 `main` 和当前 `release` 内容相同。追加包含 `release` 的等义说法，验收必须引用 release 独有文件。候选读取器已独立实读 d237928a 的本清单标题和正文；不把单独的读取器调用算作模型/PC 整链。网页 profile 仍最多读两个不同 URL，用于分支目录与固定提交目标文件，不在读满后另行绕过限制。
- **命名回归：**普通新任务、公开直读提升为 Task、无效标题不影响接管均有解析用例；隔离 PostgreSQL 已验证新增列和持久读取，标题未改动 objective；PC 定向用例验证列表和详情使用模型标题。真实模型在新版服务生成标题仍待部署后实测。

### 跨端续验：同一任务在 PC 与 iOS 使用同一个名称

- **缺口与修复：**`release@87347a7` 已提供 `display_title`，但 iOS 原先没有解码，任务列表、关联选择、停止菜单和详情仍用原目标作名称。iOS 现在复用服务端标题；旧记录缺值时保留原样。标题是创建时标签，不随修订自动改名；当前修订和原始目标仍可区分，操作继续使用 Task ID，不按标题关联，不新增模型调用。
- **已验：**在 Linux 编译实际 Swift 解码与标题展示逻辑的最小测试，旧版行为 3 条断言失败、修复后通过；五个改动的 Swift 文件通过语法解析。新增原生 XCUITest 覆盖有名和旧任务共存的列表，但未运行 iOS 模拟器或真机。
- **待真机验：**同账号 PC 发起一项有明确名称的只读任务，iOS 打开同会话，核对名称和 Task ID；再添加一个近似名称的任务，纠正或停止其中一个，确认操作没有错串且修订后仍是原 Task ID。切到旧任务验证兼容。要求原会话成功结果与实机验收的项目仍不勾选。

### 续验：流到一半的消息不算最终答复

- **缺口：**服务端的 `applied` 表示这条流式消息已经入库，并不表示整项任务已经交付。PC 原先只看 `applied` 和当前修订，会把 `streaming` / `interrupted` 片段当作最终答复，关闭原聊天补读，并可能提前隐藏失败说明。任务状态事件比正式结果先到时，用户可能只看到半句话。
- **修复：**当前修订的流式或中断片段继续显示在历史中，但不会终止补读或替代失败说明；正式回告仍按已入库消息的 Task、修订和结果事件判断。旧服务的无 `output_status` 正式回告仍兼容，不新增模型调用或重复派发。
- **验收范围：**新增两个 PC 聊天组件回归，分别模拟流式和中断片段，同时让即时刷新仍只能读到片段、下一次才读到正式回告。基线 2/2 复现，修复后定向 5/5 通过（含旧修订和在途刷新），Assistant 组件全量 347/347 通过，PC 渲染器构建成功。真正的 PC 原会话、断网和重连联验仍保留；不勾选 02 或 03。

### iOS 项目会话：先显示最新结果，再按需读历史

- **缺口：**iOS 项目会话的打开和轮询原先都遍历历史。最新回告已在第一页时也要等待旧页；超过 100 页的会话可能不显示第一页。
- **修复：**打开、刷新和轮询只读取最新页，旧消息由「加载更早消息」逐页读取。已加载且与最新窗口连续的历史保留；一旦新增消息多到没有重叠，从最新页的边界重新回读，不跳过中间消息。换项目、会话、账号或读取被拒绝时旧请求失效。旧页超时不会抹掉已显示的回告。
- **验证：**Linux Swift 隔离编译实际应用加载函数，替换网络为合成页。基线在超过 100 页时发起旧页读取且没有展示第一页，修复后第一页一次请求即显示；挂起旧页仍能显示最新回告，后续加载不覆盖结果。临时错误、403、切换会话和 3 条分页状态测试通过。未运行 iOS 原生应用，长会话滚动位置、项目附件/审批与真实跨端接续仍待验，02 保持未完成。

### iOS 通知：打开真正的原会话

- **缺口：**「设置 → 通知」以前是占位页；已有列表的任务点击逻辑也只会走个人会话接口，不能正确打开项目消息。
- **修复：**接通设置内的通知列表，复用授权后的 Task 详情返回明确的个人或项目目标；点击时再核对当前会话读取权限，根据类型走原来的加载器。真正读到原聊天才标为已读；权限撤销、账号切换或消息没读到时不误跳。旧服务仅在个人会话接口确认可读时走兼容路径。
- **验证：**Go API 测试覆盖个人、项目、受限状态、权限失效；隔离 Swift 编译实际通知处理函数，用合成网络验证正确入口、两类消息、旧服务、权限撤销、账号切换以及消息读取失败。新增了设置入口的原生烟测用例，未运行原生 iPhone，也没修改桌面系统通知；T08 保持进行中。

### OpenClaw 工具对照：网页、追问、PDF、记忆与交付

- **网页读证据（已实现，真实 Morde 会话待验）：**在已有 mcp-searxng 读取链路优先提取唯一且有正文的语义文章，保留日期候选和代码，解析不足回退原整页。GitHub 的固定分支/提交与原权限、取消、输出上限不变。补丁回归 14/14；实际读取器在公共 GitHub 直读 release 目录和该提交 README 成功，未调用搜索。未验证真实 Morde 对话在搜索故障时模型一定选择直读，继续保留 T08。
- **原聊天待答（PC 渲染器已实现，原生跨端待验）：**来源消息在旧页时，也在原聊天发送栏附近显示当前用户可回答的问题，去重且不清草稿；复用现有请求 ID、版本及回应入口。基线复现卡片缺失，修复后 Assistant 组件 349/349，PC 渲染器构建通过。原生 iOS 仍要接结构化问题与版本化回答，实际 PC 接活 → iPhone 回答 → 同一任务恢复尚未验收。
- **PDF（本地提取已实施，聊天选页未贯通）：**PDF.js/Tesseract 按页决定是否 OCR，记录实读范围和漏页。真实合成混合 PDF：数字封面加第 7 页扫描字，基线第 7 页无正文，修复后可读；本地提取器能独立选第 7 页。13 项定向测试、类型检查与 lint 通过；服务端只定位到原 PDF 时不标内容已读，附件 Go 回归通过。模型按所问页面调用选页参数以及原生入口仍未接通。
- **记忆（离线评分基线，未改线上算法）：**合成精确表达 4/4 命中首位，同义改写 0/3；这是评分器结果，不是模型整链成功率。现有授权、退出记忆与删除过滤回归通过。下一步：固定这七例并扩充留出集，比较纯关键词与本地混合排序；召回提高且权限用例全部通过才接入。
- **定时与子任务（已验已有机制，不新增一套运行时）：**隔离 PostgreSQL 5/5 验证定时并发/重启去重、无变化不发与原聊天失败回送重放；Go Worker 结合实际 Node 4/4，独立 Node 6/6。运行仍用独立调度会话；新增将结果送回原聊的选项未实现。后续若接回投，应显式选择个人原会话、发送前复核权限、按运行和目标去重。

### 2026-11-29 · 对话目标首轮：原聊天回告与指定任务停用

- **02/03 原聊天回告。** 基线 `933c23e` 上，第一项任务的失败说明已持久化但尚未发布；后来一条消息在同一会话已受理成另一项独立任务，也会导致旧代码把第一项的说明作废。现仅在服务端已确认这条消息是另一项任务的起始请求时，才不挡第一项的回告。仍不放行未解析输入、明确指向旧任务的修改、过期版本或已失效授权。隔离 PostgreSQL 用真实路由写入第二项任务；基线发布 0 条，候选版在原会话只发布 1 条，重放返回同一消息 ID。此修复不负责把已因未解析输入作废的旧回告重新发布。
- **05 停用目标回归。** 隔离 PostgreSQL 同时跑两条相似任务：引用「不搞了」不停止任一任务；没有明确目标的停止决定降为澄清；有明确目标时只提交该任务的一条持久停止请求，另一个继续执行。既有旧版本重新分类、修订隔离、原聊天取消回告与派发竞态用例一起验证。使用替身结构化决策，不代表真实模型能正确理解这些说法。
- **01 网页研究的测试夹具。** 两个 PostgreSQL 用例补齐真实 Worker 会在应用路由前填入的模型标识；验证 `tool → Task` 与显式 `new` profile 两条路径复用同一授权，均不修改产品逻辑或预算。
- **02/03 原生 PC 双 PDF 失败证据。** 原生 Linux PC 使用 `release@933c23e`，测试服运行二进制的嵌入修订同为 `933c23e`（构建标记显示工作树曾修改，不能证明逐字节一致）。测试请求在北京时间 21:23–21:24 绑定两份附件并启动 Task，两个 DSH 尝试均进入会话阶段，但这条 Task 无持久检查点、无模型调用账本记录、无附件读取事件；另有独立终态说明回到原聊天。首个错误只记录类型，不能据此断定是 PDF、预算、模型拒绝或某个具体 Runtime 故障。该案仍未交付日期页码。
- **边界。** 没有重启/改动测试服、配置或数据库。01–05 的真实模型、原生客户端/重连及完整联合验收仍未完成；本轮只记录已验证的增量，不勾选五个总项。
