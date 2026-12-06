# Morde 消息处理与长任务能力优化实施 TODO

依据：[Morde-Hermes 消息处理与长任务能力优化最终设计方案](Morde-Hermes消息处理与长任务能力优化最终设计方案.md)。本清单按该方案拆解实施；T00–T06 是此前[精简方案](Morde-Hermes对话与复杂任务能力优化方案-精简版.md)的历史任务，保留原编号、状态和验证记录，不能因历史项完成就把 T07 起的新能力或真实客户端验收标为完成。

本轮开工基线：2026-12-06，`release@95543b00a`。工作区原有未跟踪 `plugin/` 目录须保留。下方历史验证只描述当时的候选，不自动证明当前版本；各项只有实现及本项验收都完成才勾选 `[x]`。状态使用未开始、进行中、待验证、完成、阻塞，并写明未完成项所缺的证据或前置条件。

## 边界与接口

- 保留 DSH 作为唯一 Agent Runtime，沿用模型网关、工具代理、Task、会话、权限与审批。按需参考 Hermes 源码；适合服务端的逻辑可翻译为 Go。
- **主 Agent** 持续承接用户消息，负责意图、上下文、澄清、任务关联与最终答复；普通对话不为委派而委派。**子 Agent** 承担明确的调查、实现或验证工作，默认把有界处理结果、产物/依据和未完成项交回主 Agent。服务端把过程记录绑定 Task、修订、Agent 和工作项；主 Agent 只在用户追问细节或交付核验缺证时，按需读取相关任务动态，不默认装入全部过程。
- **负载与交接边界**：主 Agent 主要处理用户消息和交付决策，不轮询子 Agent 的心跳、不逐条消费过程事件，也不把多个子任务的原始上下文长期留在主上下文。子 Agent 交付精简结构化结果（状态、结论、产物/证据引用、验证和缺口）；不能证明的结论标明未核实。过程记录按 Task、修订、Agent、工作项及来源序号关联。只有用户问“具体怎么做的”或核验需要时，主 Agent 按工作项/来源分页读取最小相关片段，再用用户易懂的语言解释。只有实质结果、阻塞或用户决定需要打断时才通知主 Agent；通知不替代持久结果及消费回执。
- 服务端负责持久收件、路由和并发、Task/修订、授权与审批、预算、执行恢复、结果发布及任务动态。PC 和 iOS 只消费同一服务端事实；PC 实际验收通过 `make pc`，不能用独立普通用户 Web 代测。
- 实施与常规验证以本地源码、隔离数据库和合成材料为主。真实模型或客户端验证只使用授权测试环境和不含项目文件/真实用户材料的输入；缺少模型额度、候选部署或客户端条件时保留“待验证”，不以 mock、组件测试或服务健康状态替代端到端验收。凭据不得写入文档、源码、日志或提交。
- 保留现有会话路由的结构化动作、消息、短计划和 Task 修订接口；用户看到的是自然语言。上下文、工具和交付优先通过现有接口适配，不预设新增公共 HTTP 接口。
- 网页研究的受限工具目录目前只作用于首轮修订；检查点会固定已使用的工具定义。需要增加能力时先重验用户目标和已有授权，优先复用现有修订与恢复机制；不得直接改写旧检查点或重复执行操作。

## 接口变化与落点

本表描述目标合同及其当前边界；“拟新增”表示尚未落地，已实现状态以各任务状态和验证记录为准。涉及 HTTP、数据库、状态机或跨层合同的变更，在同一实施变更中同步 `server/openapi/portal.yaml`、相关设计/TODO、实现和测试。原契约与当前代码冲突时，先按 `server/AGENTS.md` 在所属实施文档的问题记录中登记归属，再统一修正。

| 接口或数据 | 现有行为 → 要求 | 实现及调用方 |
| --- | --- | --- |
| `ConversationRouteContext` 和路由提交 | 已有消息、摘要版本、历史和候选 Task；补充本轮相关的要求、纠正、任务结果及来源覆盖标记。提交回复或动作时重验会话、目标修订和授权；快照过期则重读重判 | `server/internal/app/conversation_route_decision.go`、`server/internal/worker/conversation_route_worker.go`、现有路由 Store；调用方是路由和原会话交付，见 T08–T10 |
| `dsh_job_get(job_id)`、子会话结算和父会话继续执行 | 已验证并投影子结果；父 checkpoint 已作为唯一消费回执，按需读取过程仍走 `dsh_job_output`。剩余是细粒度故障注入和真实父上下文 token 对照，不再新增第二套回执 | `server/internal/app/agent_sessions.go`、`server/internal/store/postgres/agent_sessions.go`、`server/internal/worker/cloud_dsh_jobs.go` 与 `cloud_dsh_session_tree.go`；调用方是同一 DSH 父会话，见 T13–T14 |
| `GET /api/tasks/{id}/activity` 与 `/api/tasks/{id}/activity/{record_id}` | 已有按 Agent 或未归属范围分页、游标和逐页授权；复用现有记录及来源水位，补齐必要的结果、工作项与证据定位。仅在现有字段无法定位时最小扩展返回结构并同步 OpenAPI、PC 和 iOS | `server/internal/app/task_activity_records.go`、`server/internal/api/task_activity_records.go`、`web/portal/src/app/api.ts`、`clients/nanoMuse/android/src/ios/Morde/MordeCredentialExpiry.swift`；见 T11–T12、T17–T18 |
| Task `outcome` 与原会话正式消息 | 现有 `outcome` 已按 `message_id`、`task_revision` 和 `stage/final` 绑定；个人/项目消息读模型仅在唯一匹配当前稳定修订的发布 outcome 时填现有 `related_task_id`。数据库没有 outcome→单条活动记录的可靠外键，客户端只提供精确 Task 级入口，不猜工作项 ID | `server/internal/worker/task_terminal_delivery_worker.go`、`server/internal/store/postgres/task_outcome_publication.go`、`task_conversation.go` 和 Task 详情调用方；见 T16–T18 |
| `morde_task_activity`（现有 DSH 只读工具） | 已支持同一会话内候选 Task 消歧；候选只提供有界的当前修订 main/subagent 内部 locator；工具 schema 要求显式 scope；活动页按 Agent/未归属范围读取并校验记录身份；单条记录分页、加密游标与逐页授权/修订复核。待验的是正式结果发布、真实消息路由和客户端追问的完整闭环 | `server/internal/app/cloud_dsh_tool_broker.go`、`cloud_dsh_task_activity_tool.go` 和活动服务；调用方是主 Agent 或获授权调查子 Agent，见 T15 |
| Task `Budget.ActiveSeconds` / `Usage.ActiveSeconds` | HTTP 字段形状已存在；目标是把 `Usage.ActiveSeconds` 变为跨 Worker lease 可恢复、受 lease/version 栅栏保护的累计执行用量，并将剩余额度传给 DSH。排队及用户/外部等待不计入执行；无公共 API 形状变化时不改 OpenAPI | `server/internal/domain/task`、Task progress Store、`server/internal/worker/cloud_dsh_executor.go` 和相关 app helper；仅更新现有字段语义，必要的最小内部持久状态由 T27 决定 |
| 定向子 Agent 消息（拟新增） | 向同一任务树内指定子会话投递持久补充，返回已受理、已应用、拒绝或未知；重试幂等，不能替代 Task 修订及审批 | 先评估 DSH 上游 `sendMessage`，再由现有子会话、Broker 和 Worker 适配；调用方是任务主 Agent，见 T22 |
| 跨阶段预算（拟新增内部合同） | 阶段引用显式、不可变的 `work_chain_id` 和当前修订；在途预留、结算、释放、未知、截止及停止均有可恢复事实。没有链路身份或总账时保持关闭 | 现有 Task 创建/阶段转换、预算 Store 和 Worker；依赖 T27 的活动用量合同，完成总账与恢复验收后才启用，见 T23 |

除非任务明确列出接口变化，优先复用当前服务端接口和数据事实；需要新增 HTTP、数据库或跨层合同的任务须在同一改动中更新 OpenAPI、实现、调用方、测试和本清单。

## 最终设计新增任务

**推荐实施顺序。** 已完成项按其验证记录复用，不重新打开；剩余项按依赖推进。

1. **收口结果与端侧入口**：T14 补齐父会话恢复和真实 provider 用量对照；T16 保持正式结果身份与跨 Task 隔离；T17 完成 PC 的独立 Task、旧修订、分页、重连、撤权和返回导航验收；T18 完成 iOS 同账号接续、分页、重连和撤权验收。T14 的真实 provider 阻塞须保留为明确缺口，不能用合成 token 或单项模拟替代。
2. **完成真实闭环**：上述前置满足后执行 T19，覆盖长会话、并发消息、并行子 Agent、重启恢复、双端接续和真实交付。合成 fixture、单项组件测试和 smoke 不替代端到端验收。
3. **独立完成授权经验生命周期**：T24 可在不改 T17/T18 文件边界的前提下并行推进；需验收候选生成、审阅、启用、撤回和删除。合成 PASS 只能证明 UI/API 生命周期，真实 DSH 使用及质量提升须单独记录。
4. **预算扩展前置**：T27 已完成；T23 仍须等 T14 的前置证据补齐，再实现并验证链路总账、恢复和停止。T23 完成前跨阶段工作保持关闭。
5. **Hermes 对照**：T26 可先固定可重复的样例和采集格式，正式对比须等 T19 代表性闭环、Hermes 基线版本可信且双方环境/预算一致。

**写入与并行边界。** 同一文件同一时间只交给一个实现者；并行只用于互不重叠的目录，统一集成后再运行组合验收。

- T08–T10 共用会话路由、Worker、配置和模型容量代码，按序串行；T10 的纯数据采集可以并行，但不得修改这些文件。
- T11/T12 共用活动投影和 Store，按序串行；T15 在 T12 完成后才写 `cloud_dsh_tool_broker.go` 和新增只读工具文件。
- T13/T14 共用 DSH 子会话、作业和恢复边界，按序串行；已完成的 T22 不重复实现。
- T16 固定服务端正式结果合同后，T17 仅写 PC/Portal 客户端边界，T18 仅写 iOS 客户端边界；二者可并行，T19 负责真实跨端集成验收。
- T27 只写 Task 运行计时及其持久进度边界；T23 必须等 T27 合入和验收后，独占 Task 创建、链路身份、预算总账和相关迁移，避免两项同时改 Task/Store。

- [x] **T07（完成）对齐现存流程、接口约定和当前基线**
  - 修改：本清单的问题记录；开工前确定项目约定要求的 `docs/Morde 复刻 Muse 最终流程与开发设计.md`、`docs/design/Morde-Harness-首批两条交付流程实施TODO.md` 及服务端引用的 `docs/实施/00-总览与公共约定.md` 的现行位置与维护方式，读取并与本方案对齐。当前工作区均未找到；前两份可在 `ef9c6ad3c` 删除前的 Git 历史中查阅，历史版本不能自动视为现行文件，也不擅自恢复。记录实施候选、已有未提交改动、现有会话/子 Agent/活动测试及符合上述边界的可用模型。
  - 验收：确认现行权威流程和公共约定，明确需要同步的流程、TODO、OpenAPI 与验证记录；能复跑既有定向基线。未确认前，相关 Harness 代码修改保持阻塞；与之无关的本地文档整理和只读分析不受影响。

- [x] **T08（完成，依赖 T07）让主 Agent 按相关对话理解当前请求**
  - 修改：`server/internal/app/conversation_route_decision.go`、`server/internal/worker/conversation_route_worker.go`、摘要提示与相关测试。复用现有消息、摘要和历史搜索，组装当前消息、直接相关对话、用户纠正、未决决定和相关任务结果；把摘要来源校验与有界来源引用及不完整标记交给路由，提示词区分用户明确要求、可核实事实、推断、已被新要求覆盖的旧要求。当前消息和必要上下文不得静默截断，过长时分段回读或如实反馈；子 Agent 过程不进入默认对话上下文。对话主动承接可做事项，只为缺少必要决定或授权而询问，保留既有审批边界。
  - 验收：固定本地会话样例覆盖指代、改口、两个任务、旧摘要与新要求冲突及非必要追问；按需搜索历史且能定位来源。上下文超过模型窗口、来源缺页或撤权时不编造；自包含问答无需电脑或无关 Task。运行相关 app/worker 定向测试并记录结果。
  - 验证：`cd server && go test ./internal/app -run '^(TestConversationRoute|TestConversationResultReview|TestConversationSummary)' -count=1`、`go test ./internal/worker -run '^(TestConversationRoute|TestConversationSummarySystemPrompt)' -count=1` 通过。摘要来源投影只带有界引用及不完整标记；解封或来源核验失败时退回已授权历史，不把缺失来源说成完整。补齐手工构造 summary 上下文时遗漏的生产来源引用后，`TestConversationRouteSelectsOlderCausallyValidSummaryAndRejectsStaleDispatch` 与 `TestConversationRouteRetainsPendingOriginalWhenSummaryOmitsIt` 隔离 PostgreSQL 回归通过。真实模型自然度和超窗口跨轮效果留待 T19/T26 同条件验收。

- [x] **T09（完成，依赖 T08）按依赖处理并发消息和任务修订**
  - 修改：`server/internal/app/conversation_message_routing.go`、`conversation_route_decision.go`、`server/internal/worker/conversation_route_worker.go` 与 `server/internal/store/postgres/` 中现有会话路由、消息队列、修订和结果发布实现。收件继续幂等持久化；独立消息允许并行，相关前序、同一 Task 的修改/停止按依赖顺序提交。回复、修改、最终回告提交前重新核验会话快照、任务修订及授权，冲突时重读重判。
  - 验收：在隔离 PostgreSQL 中竞争执行重复消息、关联追问、独立提问、同任务补充/停止及子结果；每条只受理一次，目标及回复不串线，旧快照不能覆盖新修订，未知操作不重复派发。自然语言“引用停止/否定停止”不得误取消；含糊目标需澄清。
  - 验证：隔离 PostgreSQL 定向运行 `TestPostgresConversationConcurrentTasksAndRevisionReceipts`、`TestPostgresTaskServiceReplaysTerminalConversationMessage`、`TestPostgresConcurrentNewConversationMessageReplay`、`TestConcurrentConversationRouteJoinsReclassifyAndPreserveBothRevisions`、`TestConversationRouteConcurrentNewDecisionReclassifiesAgainstCreatedTask`、`TestConversationRouteConcurrentIdenticalNewDecisionsCreateSingleTask`、`TestConversationRouteNeverAppliesRevisionsOutOfMessageOrder`、`TestConversationRouteStaleDecisionReclassifiesWithoutStoppingTask`、`TestConversationRouteStopIsAuthorizedAndLeavesSiblingAlone`、`TestConversationRouteBindsInitialRequestAndReplayToOneTask` 通过。修复小窗口上下文压缩会丢弃仍可安全 Join 的聚合根候选问题；`TestPostgresConversationRouteAggregationWaitsForSlowClassifiersButNotIndependentWork` 连同两个摘要来源栅栏用例在隔离 PostgreSQL 下通过，覆盖慢分类期间保留可 Join 根消息并排除迟到/独立消息。覆盖重复受理、乱序修订、停止授权和任务隔离；真实客户端并发链路留待 T19。

- [x] **T10（完成：混合负载隔离验收通过；真实客户端/生产延迟仍归 T19；依赖 T09）为对话和控制保留可用容量**
  - 修改：`server/internal/config/config.go`、`server/internal/worker/conversation_route_worker.go`、现有模型网关、account capacity reservation/FIFO waiter 和额度模块。对话、Task、子 Agent 和模型调用保持有界；在共享平台模型 account 的并发硬上限内为路由、上下文压缩和终态回告共用一组可配置份额，Task/Review/Client/Chat/Probe 及 Task FIFO waiter 使用扣除该份额后的有效上限。容量为 1 时份额自动归零；路由只在明确的本地 account reservation concurrency-limit 错误时持久短延迟重排，不重试 provider 429，不抢占已派发请求，也不绕过账号、项目或 token 限额。个人模型目前没有权威 provider 并发上限字段，因此本预留不为其虚构容量上限；Worker 配置槽仍只是本地调度界限。
  - 验收：固定 account 模型并发容量为 4，长任务和子 Agent 运行时并发发送 16 条消息，路由能够使用预留槽，指定停止保持独立可处理；超出可用路由槽的消息持久排队并在额度释放后恢复，不重复模型调用。另验证容量为 1 时任务仍可运行，路由如实等待，不声称预留成功。记录受理、排队、路由开始、回复及主/子 Agent 模型调用、token 和 p50/p95；不以配置默认值冒充实测容量。
  - 验证：app/config/Portal 定向测试、Route/Compaction/TerminalDelivery/Task FIFO/容量为 1/Probe reserve 的隔离 PostgreSQL 回归均通过。Route PG 测试以 account capacity=4、reserve=1 验证后台并发受限、路由可使用保留槽及额外路由受硬上限拒绝；capacity=4/reserve=0 的 app 与 PG waiter 重排回归也通过；Task stop 控制 Worker 定向测试通过。只读集成审查未发现容量或计费逻辑缺陷。早期 16 条消息/4 个 route worker 的构造样本 queue histogram count=16、sum=102.014s、mean=6.376s；其 p50/p95 与模型 usage 只是合成/构造数据，不能证明实际容量。最终隔离 PostgreSQL/Worker 测试 `TestConversationRouteMixedCapacityE2E`、`TestConversationRouteWorkerDefersModelConcurrencyReservationWait` 通过，场景使用 capacity=4/reserve=1、长 DSH Task、两个实际 child agent 调用及 16 条总路由消息（selected-stop 1 条占保留槽，另外 15 条并发提交并持久等待）。活动峰值 4；16 条最终均 routed，provider dispatch/call ID 唯一；Task settled calls=9、input tokens=72、output tokens=27。数据库消息 `created_at` 到路由 `updated_at` 的 accepted-to-routed p50=2,498ms、p95=4,531ms。capacity=1/reserve=0 也通过，路由在 Task settle 后才 dispatch。完整命令为 `CH_TEST_DATABASE_URL=<isolated PostgreSQL URL> go test -v ./internal/worker -run '^(TestConversationRouteMixedCapacityE2E|TestConversationRouteWorkerDefersModelConcurrencyReservationWait)$' -count=1`；`goimports -d` 无差异。以上是本地隔离环境与合成模型样本，不代表真实用户请求 SLA 或任意 provider 的线上容量；个人模型仍无权威并发上限字段，不纳入平台 reserve 结论。

- [x] **T11（完成，依赖 T07）限制任务动态中的私有信息**
  - 修改：`server/internal/app/task_activity_records.go` 及其测试、`server/internal/api/task_activity_records.go`；PC/iOS 仅按服务端允许的记录展示。未标记的 `reasoning` 当前仍可形成内容记录，服务端默认不将它投影为可见内容；仅允许有明确公开标记的摘要和其他经授权可展示的工作事实、证据，不开放凭据或未经授权的工具原始输出。旧记录读取同样执行过滤。
  - 验收：活动列表、预览、内容分页和 Agent 后续读取均不暴露私有推理和无权数据；公开摘要、实际工作记录仍可读。测试跨用户/任务、记录 ID 篡改、撤权及分页重放；不能以客户端隐藏代替服务端过滤。

- [x] **T12（完成，依赖 T11）补齐任务动态的可追溯工作事实**
  - 修改：现有任务步骤/输出事实、`server/internal/store/postgres/task_agent_activity.go`、`server/internal/app/task_activity_records.go` 与相应 API/OpenAPI/测试。复用现有操作身份、任务事件、步骤、Agent 和授权存储，为需解释的工作记录动作、对象、实际状态/失败、产物与可授权依据，绑定 Task、修订、Agent、工作项及来源；不另建平行过程状态。Agent 按需读取动态的工具接入留给 T15。
  - 验收：一次真实工具操作在任务动态可定位到相应工作项和结果；工具未执行、失败、未知、输出过期或现有受限采集未开启时，如实显示状态或不可用，不凭模型推测补全。多来源序号分别排序、去重和分页，不伪造跨来源因果；重连、撤权、旧修订和内容截断均不串线。
  - 验证：`go test ./internal/app -run '^TestTaskActivity' -count=1`、`go test ./internal/api -run '^TestTaskActivity' -count=1` 通过；隔离 PostgreSQL 验证加密步骤详情读取、输出分页及授权重验、Agent 活动顺序/修订栅栏、保留期替换正文。活动只包含静态动作名、真实 Step 状态和授权的结果定位；原始参数、私有推理和未采集输出不会从活动接口补造。PC/iOS 的真实用户链路在 T17/T18 验收。

- [x] **T13（完成，依赖 T07）保存子 Agent 的有界处理结果**
  - 修改：`server/internal/app/agent_sessions.go`、`server/internal/store/postgres/agent_sessions.go`、必要的 `server/migrations/`、`server/internal/worker/cloud_dsh_jobs.go`、子 Agent 委派上下文及合同测试。向子 Agent 明确结果格式，定义并校验结论与状态、产物引用、必要验证及证据、缺口、Task/修订/Agent 和来源完整性；状态沿用现有 Task/Step 事实，不能把当前可能截断的 `Step.Summary` 当作已验证的完整结果。扩展已存在的 `dsh_job_get` 返回已提交的有界结果，长正文或依据通过受权来源引用。
  - 验收：成功、部分完成、失败、等待、取消、未知、截断和超限样例均保留真实状态及缺口；结果与已提交子检查点、身份、当前修订及来源不匹配时不能当成功。服务端验证来源身份，业务结论仍须依据必要证据判断。
  - 验证：`go test ./internal/app -run '^TestAgentChildSession' -count=1`、`go test ./internal/worker -run '^TestCloudDSHJob' -count=1` 及隔离 PostgreSQL `TestStep5IndependentAgentChildSpawnsPersistDistinctSessionsStepsAndEvents` 通过。结果身份来自授权 Child Store、当前 Task 修订与已提交 checkpoint；校验 through、摘要、结果字节/哈希和严格 JSON。`result_available`/`result_schema_valid` 仅表示有界结果结构及其来源身份检查通过；引用尚未解析，子 Agent 的来源完整性是自报，业务结论仍需主 Agent 核验。对已确认失败、未取消且带已知失败类别的子 Agent，`dsh_job_get` 另投影固定 allowlist 的 `failure_summary`；它不改变结果可用性，也不包含模型原始错误详情。`TestCloudDSHJobGetIncludesOnlyBoundedReportedFailureReason` 和 nested worker failure 集成回归通过。没有新增 migration。

- [ ] **T14（进行中：恢复/回执故障注入与 lease reclaim 通过；真实 DeepSeek DSH 父请求返回 `invalid_request_error`、没有 usage；同一真实 Task 的前后候选对照仍待验；依赖 T13）让主 Agent 默认只接收结果，并安全恢复**
  - 补充证据（2026-12-06）：provider 错误现仅记录 allowlist 过滤后的参数路径 `ProviderParameter`，并以定向测试验证不可信错误内容会被丢弃；真实 DeepSeek 响应没有提供参数路径，故仍不知道拒绝字段。`TestProviderErrorsAreClassifiedAndDoNotExposeCredentialsOrBody`、`TestEncodeRequestPreservesTwoRoundDSHFunctionCallHistory` 通过，后者只验证真实 `encodeRequest` 的两轮 DSH call/output 顺序与 call_id 配对，不发请求。没有新增 provider usage，也没有同一 Task 的前后 token 对照；T14 保持未完成。
  - 修改：`server/internal/worker/cloud_dsh_session_tree.go`、`cloud_dsh_jobs.go`、`cloud_dsh_executor.go` 及相应恢复测试。先持久提交子检查点，再核验来源；以 `(Task、修订、父子会话、检查点范围与摘要)` 绑定结果。优先评估父会话的已提交 checkpoint 能否作为唯一消费回执：只有其中包含并验证了对应 `dsh_job_get` 的有界结果，才认定已消费；通知发送或工具调用开始不能代替已提交回执。崩溃重放按同一来源身份去重；如果已有 checkpoint 不足以安全确认消费，再提出最小持久状态，不维护长期双实现。父会话默认只接收 T13 的有界结果；心跳和普通过程不逐条唤醒，有实质结果、阻塞或用户决定才通知。需要核查时仍可按授权读原过程。
  - 验收：分别在检查点提交后、结果保存后、通知前后和父会话恢复时注入中断/重放；不漏结果、不重复结案或动作，旧修订迟到结果不覆盖当前结果。已有检查点在统一回收边界经过校验后接续；若无法安全转换，先按 `server/AGENTS.md` 登记兼容冲突，再确定有限期处理方式，不静默改写检查点或长期维护两套状态。使用同一固定 Task/模型/权限/预算，记录父会话每次模型请求的 provider input tokens、结果读取次数及过程字节，与实施前候选比较默认过程注入量。
  - 验证：父会话已提交 checkpoint 作为唯一消费回执；回执逐项绑定 Task、修订、父子会话、checkpoint through/digest 和已验证的 `dsh_job_get` 结果。无效或不可用结果只记录状态/gap，不算结果已消费，也不会自动分页读取过程；失败原因被标记为子 Agent 上报，不能冒充已验证结果。Worker 定向结果、重复回收、修订不匹配及 Runtime 重启恢复测试通过；隔离 PostgreSQL `TestCloudDSHBackgroundResultContinuationAfterLeaseReclaim` 通过；`gofmt -d`、`git diff --check` 通过。另新增合成故障点回归 `TestCloudDSHChildResultRecoverySurvivesCommitAndNotificationFaults`、`TestCloudDSHChildResultFailureReceiptDoesNotConsumeAnOldRevision`，对应 `go test -race ./internal/worker -run 'TestCloudDSHChildResult(RecoverySurvivesCommitAndNotificationFaults|FailureReceiptDoesNotConsumeAnOldRevision)$' -count=1` 通过，覆盖 checkpoint/result 保存、通知边界重放和旧修订回执。2026-12-06 本轮另以实际本地 DSH 子进程和隔离 PostgreSQL 运行 `CH_TEST_DATABASE_URL=<isolated PostgreSQL URL> go test -race -count=1 ./internal/worker -run '^TestCloudDSHBackgroundResultContinuationAfterLeaseReclaim$'`，通过（8.122s）；这只确认 lease 回收后父 checkpoint 的有界结果续接，不提供 provider token 或过程读取量对照。新增环境门控用例 `TestCloudDSHDeepSeekParentReadsBoundedChildResultAfterCheckpoint` 已构造真实 Task、持久化 child checkpoint/result，并观察到父请求含 878 bytes 的有界结果、未读 `dsh_job_output`，但真实 DeepSeek 请求返回 `provider_invalid_request` / `invalid_request_error`，无 provider usage；同一输入去掉 tools 再请求仍为相同拒绝，不能据此判断是工具 schema 导致。该用例未产生可比较的 token 数据，且当前缺少固定的实施前 DSH 候选，因此不作为 T14 前后对照。当前没有独立 child→parent 通知投递端口，故 lease reclaim 测试以父会话 continuation 和已提交回执作为边界；没有独立通知服务/PostgreSQL 故障注入。未增加表或 migration。真实同一 Task 的 DSH 前后候选对照仍未完成；合成 token、单侧失败探针和整个 Task token 总量均不能替代该证据。

- [x] **T15（完成：正式结果发布→ConversationRouteWorker→TaskWorker/本地 DSH→Broker 精确读取链路通过；活动事实为合成夹具，未运行真实搜索或 provider 答复；依赖 T08、T12、T14 已实现的结果回收合同，T14 token 对照不阻塞本项独立验收）按需读取相关任务动态**
  - 修改：复用已在 `server/internal/app/cloud_dsh_tool_broker.go` 注册的 `morde_task_activity` 和 `cloud_dsh_task_activity_tool.go`，不新增 HTTP API 或平行过程存储。先实测普通结果交付后的追问是否进入可调用该工具的现有 DSH Task 路径；若未接通，只补这条入口与必要的模型工具选择，不重写活动读取实现、不另造 Runtime。候选 Task 只带最多 16 个当前修订 main/subagent locator，旧修订、无效 locator 和超限明确标缺口；`task_id` schema 与领域 `q` 前缀一致；工具 schema 显式要求 `scope`，候选和内容读取用 `not_applicable`，活动读取必须指定 `agent` 或 `unassigned`；活动记录校验编码的 Task、Agent、类型和修订身份，且 Agent 与未归属范围隔离。保留同会话候选 Task 消歧、Task/修订/Agent/未归属范围分页、加密游标、逐页授权及来源缺口规则。
  - 验收：先正常交付结果，再问“具体核对了哪些数据”，主 Agent 只查相关工作项并依据记录回答；只问结论时不自动查完整过程。错误 Task、其他用户、旧/非法游标、撤权、内容过期及截断均被拒绝或明确标记；用户无法确认指代时先澄清。
  - 验证：app 覆盖候选消歧、当前修订 main/subagent locator、locator 上限和旧修订缺口、Task/修订/会话绑定、显式 scope 合同、非法游标、逐页授权、截断续页及安全 `tool_operation` 投影；`TestT15RoutedFollowupReadsExactPublishedTaskActivity` 以隔离 PostgreSQL 串起正式结果发布、后续用户消息入队、真实 `ConversationRouteWorker` 路由、真实 `TaskWorker` 与本地 DSH Node/Broker，并通过实际任务活动 reader 读取指定已发布 Task 的一条记录。断言普通结果发布前无活动读取、追问只读所指 Task 一次、活动证据进入后续模型输入并据此生成回复；隔离 PG 下与 lease reclaim 回归合跑的 `go test -race -count=1 -timeout=5m ./internal/worker -run '^(TestCloudDSHBackgroundResultContinuationAfterLeaseReclaim|TestT15RoutedFollowupReadsExactPublishedTaskActivity)$'` 通过（15.011s）。此前真实 DeepSeek 单轮探针使用非法 Task ID `t1234567`，不再作为证据；修正 schema 后的 DeepSeek 单轮 `action=activities` 参数探针（695 input tokens）仍只证明 provider 工具选择，不代替此 Worker 路由闭环。本用例的上一任务活动记录是合成的 `morde_web_search` 事实，未真的执行公开搜索，模型也是脚本模型；真实 provider 基于真实活动的回答及 PC/iOS 用户端链路另由 T19 验收。

- [ ] **T16（进行中：服务端关联/跨 Task 隔离和 PC 合成场景入口已通过；iOS 原生真实接续仍待验收；依赖 T12–T14）绑定正式结果和任务动态定位**
  - 补充证据（2026-12-06）：隔离 PostgreSQL 下 `TestPostgresTaskOutcomePublicationCrossTaskIsolation` 的 `-race` 回归通过。两个不同 owner/conversation 的 terminal-delivery outcome 并发发布、重放后保持各自 slot/message/sealed output 身份；结构有效的跨 Task source claim 被持久身份栅栏拒绝，错误 message ID 被入参校验拒绝，跨 Task 回复正文命中幂等冲突；Store 的 `GetTask`/`ListMessages` 不允许跨 owner/conversation 读取。该测试只覆盖 terminal-delivery source 与 Store 层，不代表其他 source 类型、HTTP API、客户端或吞吐已验收。
  - 修改：`server/internal/app/task_terminal_delivery.go`、`server/internal/worker/task_terminal_delivery_worker.go`、`server/internal/store/postgres/task_outcome_publication.go`、`task_conversation.go` 及 Task 详情、消息投影和对应测试。复用已有 `Task.outcome` 的 `message_id`、`task_revision` 和 `stage/final` 关联；个人与项目消息读取按唯一、当前且已发布的 outcome slot 投影到已有 `related_task_id`，让重开会话也能定位 Task，不新增 HTTP 字段或 migration。为已验证的结果、产物和工作项提供当前任务/修订下可定位的引用；缺少对应工作项时只提供有权访问的任务级入口或明确不可用，不猜测记录 ID；发布仍经现有结果槽仲裁与授权。
  - 验收：两个并发 Task 和多个修订的正式消息各自关联正确任务、结果和活动；重读个人/项目会话消息时，只有 owner、conversation、message actor、稳定当前修订均匹配且唯一的发布结果才填 `related_task_id`。重复 outcome 声称同一消息、旧修订迟到、授权撤回和记录过期时不产生重复回复、不指向错误 Task/工作项。服务端回归覆盖结果槽、消息读模型及任务动态引用；与 T17、T18 的客户端验收联合确认。
  - 验证：现有 `Task.outcome` 的 `message_id`/revision/kind 足以把正式回复绑定到唯一 Task；数据库回归验证结果槽对应的 applied conversation message 与 sealed assistant output 具有相同的 Task、owner、conversation、initiator、message 和 revision，覆盖 stage/final、迟到 stage 与并发发布。当前数据合同没有 outcome→单条 activity/work item 的精确引用，因此 PC/iOS 只提供精确 Task 级入口，不猜记录 ID、不扩展 OpenAPI。隔离 PostgreSQL `TestPostgresTaskOutcomePublicationSlot`、`TestPostgresTaskValidationLateConclusionOutboxIsTransactional`（4 个子测）和 `TestTODO02PostgresUnfixedResultProjectionPreservesStream`（9 个子测）通过；晚到来源明确绑定已密封结果，旧 revision/篡改结果 fail-closed 时事件流与步骤事实保持不变。T17 的当前 PC 本地合成入口已由实际客户端验证；iOS 原生真实账号接续、撤权及分页仍待 T18。
  - 补充读模型修复（2026-12-07）：个人及项目消息查询只在当前消息页内按 outcome `message_id` 索引查找；owner、conversation、message actor、稳定 current/desired revision 均匹配且唯一时填现有 `related_task_id`。隔离 PostgreSQL `-race` 定向三项通过，覆盖个人/项目重读、无 outcome、旧修订和同一消息多 Task 歧义；无 N+1 查询、未新增 API 字段或 migration。重开实际 PC 的端到端复验正在 T17 进行。

- [ ] **T17（进行中：outcome 精确映射已实现；实际 PC 单任务合成场景的结果入口和动态点击已通过；旧修订、分页、重连/撤权等验收仍待完成；依赖 T12–T16）接入实际 PC 会话和任务动态**
  - 修改：`web/portal/src/routes/Assistant.tsx`、`web/portal/src/app/api.ts` 及其测试；若客户端容器需要配合，仅改 `clients/desktop/harness/desktop` 对应入口。原会话结果提供关联任务动态和具体工作项的入口，展示进行中、等待、失败、已完成、历史修订和不可用状态；不展示内部身份或未授权内容，不复制整份过程到对话。
  - 验收：使用 `make pc` 启动并操作实际 `morde-pc`，从原会话进入正确 Task、Agent、工作项和证据，再返回对话；覆盖独立任务、旧修订、分页、断线重连与撤权。组件测试不能代替实际 PC 验收，不使用独立普通用户 Web 验收。
  - 本地缺陷复现（2026-12-06）：隔离 PostgreSQL 的本地 UI 夹具与 `MORDE_TEST_USER_DATA` 下的实际 `make pc` 登录成功；在原主会话提交固定本地搜索任务后，正式回复正确显示，数据库 `Task.outcome.message_id` 精确关联该回复，但对应 `conversation_messages.task_id` 为空，旧实现因此没有显示“查看任务动态”入口。首次 fixture 的 `verify/search` 只校验合成结果，不单独算客户端验收。
  - 修复及实际客户端复验（2026-12-07）：新增按当前用户、当前会话、稳定 current/desired revision 和 published outcome 的 `message_id` 唯一反查 Task；存在 `sources` 时还核对 Task/revision，关联缺失、冲突或多 Task 声称同一消息时不显示入口。目标组件回归 9/9 通过，Portal TypeScript 类型检查通过。随后用独立 profile、仅 loopback 的 Portal 和隔离 PostgreSQL 再跑 `make pc`：固定本地搜索任务的正式回复在原主会话出现；助手消息无 `task_id`/`related_task_id` 时仍显示入口；点击后打开对应目标的 Task 动态，实际请求 `GET /api/tasks/{task_id}` 返回 completed，并读取 `/activity`；fixture `verify/search` 和 `TestConversationBrowserAcceptance` 通过（108.62s）。这是实际 PC UI/API 链路的合成材料验收，不是实际模型搜索或 Hermes 对照。
  - 未覆盖：本次只覆盖一个 PC Task 的正式结果→任务级动态入口；独立任务混排、旧修订显示、分页后续、断线重连、撤权及从任务返回对话尚未按本项完整验收。此前 Assistant 全文件回归 514 项通过、17 项失败，涉及 Task event/workspace 请求与既有 event snapshot 断言；本轮目标用例和类型检查通过，未重跑全文件套件。
  - 质量检查：`npx eslint src/routes/Assistant.tsx src/routes/Assistant.test.tsx` 无错误，`Assistant.tsx:3907` 有既有 `react-hooks/exhaustive-deps` 警告；Portal 全量 `npm run lint` 未通过，因未修改的 `src/routes/AccountSettings.tsx:38` 触发 `react-hooks/set-state-in-effect` 错误，且全量规则将上述既有警告视作失败。本次不把全量 lint 记为通过。

- [ ] **T18（待验证，依赖 T12–T16）接入 iOS 同一任务结果和动态**
  - 修改：`clients/nanoMuse/android/src/ios/Morde/MordeCredentialExpiry.swift`、`MordeApp.swift` 与实际任务详情视图及测试；用户可见文字同步现有 `Localizable.xcstrings`。复用服务端同一结果与活动接口，按本端原生交互打开任务和工作项。
  - 验收：同一账号在 iOS 接续 PC 的会话，查看相同 Task、正确修订、结果和可访问工作项；验证重连、分页、不同账号及撤权。实际原生客户端验收与组件测试分开记录。
  - 验证：个人及项目会话中的入口只在正式结果消息与当前发布 outcome 的 message ID、Task、conversation 和 revision 唯一匹配时显示，并沿用原任务详情授权读取；对应原生模拟器 UI 回归 `testPublishedAssistantResultOpensItsTaskActivity` 通过（1/1），验证同会话其他 Task 不会获得入口。中文本地化已存在。真实账号跨 PC/iOS 接续、重连、撤权及分页仍未完成，故本项保持待验。

- [ ] **T19（进行中，依赖 T08–T18）完成长任务与双端闭环验收**
  - 修改：本地隔离测试材料与项目指定验证记录；固定候选代码、模型、权限、预算与样例，运行普通对话、超窗口追问、两子 Agent 并行、结果交付、过程追问、指定修改/停止、客户端关闭重连、Worker 重启和未知操作对账。检查两条真实交付：含糊需求到可评审成果、缺陷先复现再修复及回归。
  - 验收：`make pc` 的实际客户端和 iOS 原生客户端分别完成各自流程；同一会话可查看成果、依据及缺口。测试副作用只发生在本机隔离夹具或用户指定测试机上的隔离测试账号/数据；不操作生产数据。服务端按 `server/AGENTS.md` 运行 `make lint`、`make test race cover`、`make generate`，涉及数据库/迁移使用隔离 PostgreSQL 执行 `make it`；Runtime、PC 和 iOS 运行相应测试并记录实际结果。
  - 验证：本轮完成普通回复与单个只读 Task 的实际 PC 探索，以及独立子系统的合成回归；真实双子 Agent 并行、跨端接续、长会话召回、关闭客户端/Worker 重启与两条真实交付尚未完成。远端 Task 的模型调用因测试服务器预算前置检查失败，未重试；不以本地 fixture 或定向测试替代整体验收。测试机 `remote-release.sh pull` 在先前两次 fetch 失败后重试成功，源码已到 `release@6ef6bb69`。候选 Runtime 在宿主 Docker 构建并通过本机 registry 导入专用 DSH Engine；镜像 RepoDigest 为 `sha256:ba4fc85d25d16ff7dcb1bef17657f2cbb70a0b63d7fc5ab2dd8683ccb64a5cb1`，Runtime `npm test` 为 362 通过、1 跳过、0 失败，`verify()` 源码摘要校验及专用 Engine Runtime smoke 通过。官方 `remote-release.sh build --no-fetch --jobs 2` dry-run 仍因活动环境 pin 的 DSH Runtime 镜像与候选源码不匹配而 fail-closed；未改活动配置、未替换 Portal 二进制、未执行迁移或重启。活动 Portal 仍 `active`、health `ok`、readiness `200`，数据库迁移为 `313/313`；服务器已有未跟踪缓存和异常命名文件均保留。测试机 P0 smoke 记录 `/tmp/morde-smoke-6ef6bb69.json`：5 pass、0 fail、5 exception。这里的 P0 case 名只代表门禁子测，不等于同编号 TODO 完成。T04/T06/T13/T19/T22 的可运行子测通过，但其中 PostgreSQL 子测跳过；T01/T26/T36 因未设置 `CH_TEST_DATABASE_URL` 全部跳过，T10/T43 因需真实客户端/DSH 环境而未运行。此 smoke 不是双端长任务验收。

- [x] **T20（完成，依赖 T08）让普通对话使用受权个人偏好**
  - 修改：`server/internal/app/cloud_dsh_personal_data.go`、路由上下文及其授权校验；从现有个人数据来源提供绑定账号、版本、开关和授权的有界快照，不新建独立个人资料副本。只将用户明确要求记住的内容写入个人记忆。
  - 验收：普通回复和任务在相同授权下使用相同偏好；更新、关闭、删除或撤权后旧快照不可继续使用，项目会话及不同账号不泄露；当前明确要求优先于旧偏好。
  - 验证：`go test ./internal/app ./internal/worker -run '^TestConversationRoute' -count=1` 通过；仅使用本机隔离 PostgreSQL 的 `TestPostgresConversationRoutePersonalPreferencesUseCurrentAuthorizedVersions`、`TestPostgresConversationRouteApplyRejectsChangedPersonalPreference`、`TestPostgresConversationRouteApplyRejectsMemorySettingOffOn` 均通过，覆盖缺省策略、偏好更新、显式关闭、删除、token 撤权，以及模型请求后、回复事务前的并发偏好更新和设置关闭后重新开启。路由事务共享锁定个人账户版本行并比较设置与记忆版本：并发修改先提交则拒绝旧回复，路由先提交则修改等待；未改变个人记忆的既有默认开启策略。偏好为不可信输入，只影响表达，不覆盖当前要求或授权。

- [x] **T21（完成；运行中批量消息注入另记待审，依赖 T08）测量并校准长会话压缩**
  - 修改：`runtime/morde-cloud-runtime/src/hermes-compaction-window.mjs` 和中英压缩/恢复测试。固定四种超窗口规模，记录首、中、尾要求、改口、更正、压缩次数、模型请求、延迟及 token；保留工具调用配对和授权来源回读。
  - 验收：定向运行现有 `hermes-compaction-window`、`hermes-compaction-runtime` 和 `compaction-recovery` 测试；压缩阈值调整前后同条件对照并验证缺失/过期来源不编造。若未证明调整有收益，记录测量结果，不为任务完成而改阈值。
  - 验证：将小窗口阈值上限从输入容量 85% 调为 75%，同条件四种规模均未超过输入+输出预留预算；8K 的压缩事件从 3 降至 2，其余样例不增加压缩次数。4K/8K/100K/200K 的最大输入+输出分别从 4,052/7,996/57,301/102,625 降至 3,548/7,085/52,265/102,625，窗口分别为 4,096/8,192/65,536/131,072。首中尾要求与中途更正均保留。`MORDE_COMPACTION_MEASURE=1 node --test --test-concurrency=1 test/hermes-compaction-window.test.mjs test/compaction-recovery.test.mjs test/hermes-compaction-runtime.test.mjs` 通过 23/23；本地模拟运行约 0.24–0.40 秒，不代表 provider 延迟。

- [x] **T22（完成，依赖 T14）支持定向纠偏子 Agent**
  - 修改：先核对 `runtime/morde-cloud-runtime/package.json`、锁文件与 DSH 上游 `@deepseek-ai/dsh-subagent` 的 `sendMessage`、版本和许可证；可复用时通过现有子会话、Broker、Worker 适配持久投递和回执，不能复用时记录原因并采用最小实现。消息绑定父任务、当前修订、目标子会话、授权和幂等身份。
  - 验收：两个子 Agent 并行时仅指定目标收到并应用补充；重复投递不重复应用。目标结束、修订变化、撤权、恢复或送达未知时不虚报生效；影响资源、交付对象或审批的变化先走现有 Task 修订。
  - 验证：沿用锁定的 DSH `0.2.2-rc.1` Runtime 和现有子会话，不增加依赖或第二套 Agent Runtime。上游 `sendMessage` 不提供本任务所需的持久收件与应用回执，故以 PostgreSQL 保存密封消息、目标/修订/授权栅栏和幂等状态，由 Worker 定向投递；Runtime 仅在指定 background child 的消息进入 checkpoint 后 ACK，正文不随 ACK 回传。结果未知时不自动重投。定向验证通过：app 消息服务测试；隔离 PostgreSQL `TestPostgresDirectedChildMessagesPersistAndFenceTargets`（包括服务重建后的 delivering 对账、兄弟 child 隔离和 revision fence）；Worker ACK/checkpoint 证明及相关 job/executor 测试；Runtime 目标隔离与 ACK 测试 3/3、恢复工具目录测试、JS 语法检查；Go app/store/worker 编译检查和 `git diff --check`。未覆盖完整 Go/npm 套件及真实 Worker 进程强杀端到端恢复；数据库重建服务测试验证持久状态与保守对账。

- [ ] **T23（未开始；依赖 T09、T14、T27；T27 已通过，T14 的真实 provider token 对照仍待验）为超单 Task 工作建立跨阶段总预算**
  - 修改：先定义服务端允许的长任务总预算上限和预算修订规则；未配置时跨阶段功能关闭。T27 先证明 Task 活动秒的持久计量和剩余额度恢复。本任务再分三步实施：①初始 Task 创建事务写入不可变 `work_chain_id`，后续阶段只能由受信任阶段转换显式继承，并绑定 owner、conversation、initiator 和适用修订；不以 conversation、owner 或时间邻近推断链路，历史 Task 不自动归并。②把每 Task 的活动秒、工具调用和模型 token 扩展为链路总账及在途预留；复用已有模型调用账本与工具副作用账本，统一定义 `prepared/dispatched/unknown/settled` 的额度占用、释放和对账，结果未知时不释放可能已消耗的额度。③额度增加只能由用户批准并生成审计预算修订，子 Agent、重试和阶段转换不能自动扩额。修改现有 Task/预算合同、`server/internal/app/task_service.go`、PostgreSQL Store、必要迁移及 Worker；跨阶段功能只有在身份、总账、恢复、停止和截止条件全部验收后才启用。
  - 验收：证明独立 Task 不共享额度，明确关联的阶段确实共享额度；并发阶段不会超额。覆盖预留后崩溃、完成后重放、用户批准增额、撤权、停止、到期、旧修订迟到结果和链路身份不匹配，均能对账且不重复结算或发布。缺少稳定 `work_chain_id` 时不得仅为 T23 推断既有 Task 关联；总账、恢复和停止未全部通过前保持跨阶段功能关闭。

- [ ] **T24（待验证：当前服务组合已接入候选及 DSH 读取；隔离服务层生命周期通过；实际 PC 生命周期和真实模型使用仍待验；依赖 T08、T11）按用户授权复用经验与 Skill**
  - 修改：优先复用当前 `server/cmd/portal/main.go` 已接入的候选服务、`server/internal/app/task_experience_shadow.go`、`cloud_dsh_skills.go`、PersonalData 审核入口和 Broker `nanomuse_skill_read`；不重写已通过的服务层生命周期。若继续实测，先给本地 browser acceptance fixture 接入现有候选服务，并提供有合法来源的已发布 PASS Task；只改测试夹具与对应验证，不能通过直接伪造生产状态绕过来源验证。真实 DSH provider/版本和 Skill provider 行为按授权测试环境核验。
  - 验收：授权用户可审查并启用候选；停用、来源删除或撤权后不召回；跨用户/项目隔离。先补一条隔离 PostgreSQL 组合用例，沿真实服务层串起“已发布且验证通过的 Task → 候选生成 → 用户启用/撤回 → Broker `nanomuse_skill_read` → 来源修订变化后拒绝读取”；再在实际 PC 和可用服务版本上验候选 UI。固定同类任务对照是否真正读取、使用及改善结果；shadow 存在或分项测试通过都不等于生产接通。
  - 验证：服务端仅允许从当前已发布、验证通过的个人 Task 结果显式生成 `candidate`，来源绑定 Task、会话、修订、结果序号/摘要、消息、结论及 shadow 版本；PersonalData 普通写入不能伪造、剥离或更换来源，启用和每次 `nanomuse_skill_read` 使用都会重验；没有新增 DSH 插件或 migration。定向 Go/domain/API 测试通过；隔离 PostgreSQL `TestPostgresTaskExperienceShadowScopeAndRetirement` 通过；本轮新增隔离组合用例 `TestTaskExperienceCandidateLifecyclePostgresIntegration` 将已发布 Task、候选创建、用户验证/启用/撤回、`nanomuse_skill_read`、来源修订失效拒读和跨账号隔离串成一条服务层链路，定向 app 与 PostgreSQL 回归通过。追加的安全回归通过：`TestTaskExperienceSourceRejectsOneTimeExceptions` 拒绝中英文一次性例外作为可复用 Skill 来源；同一隔离 PostgreSQL 生命周期用例删除候选后验证 Broker 读拒绝且 shadow 原子转为 `revoked`、版本递增。PASS review 事实在该组合用例中由隔离数据库 SQL 合成，未运行独立审核工作流。Portal typecheck、API 生成及 3 项候选入口/来源保留/停用 UI 用例通过。2026-12-07 实际 `make pc` 登录隔离本地 browser fixture 并打开“设置 > 技能”成功；但 fixture 的 `api.Deps.TaskExperienceCandidates` 为空，候选 POST 返回 HTTP 404，且 fixture 没有已发布且 PASS 的 Task，因此 PC 无生成入口。未创建或修改候选；验收进程因未发对话消息以 `browser messages=0 replies=0` 退出失败。生产服务组合代码已接入候选服务，但本次未部署或访问真实服务。PC 候选生成、审阅、启用、撤回、删除、真实 DSH 读取及同类任务效果对照仍待验。Assistant 全文件回归有 17 项既有 Task event stream/MSW 未匹配失败；新增定向用例通过。`gofmt -d`、`git diff --check` 通过。

- [x] **T25（完成；合成目录实现和定向验收通过，真实连接器目录分布及 tokenizer 对照待验）为所选 MCP 工具目录增加检索和分页**
  - 修改：保持仅列出当前 Task 已选择且当前仍授权的连接器；`mcp_discover` 新 schema 要求 `query`，无 `connector_id` 时用空查询列出已选连接器，有 `connector_id` 时按工具名和上游公开描述搜索并读取有界页。默认 16 项、单次最多 32 项、偏移最多 256；后续页须带前页的完整目录 SHA-256。中文查询只在上游公开名称/描述含有相应词语时命中；没有标准别名字段时不自行编造别名。旧 checkpoint 恢复旧 `mcp_discover` 定义，缺少 `query` 时按旧行为返回完整目录。每次发现仍验证连接器/凭据修订、先固定完整规范化目录及摘要，再从该固定版本筛选分页；`mcp_call` 仍只可调用固定目录内的精确工具名，审批、撤权、Task 修订和工具参数 schema 校验不变。不要新增连接器授权、动作权限或为此建立第二套目录存储。
  - 验收：合成 65/256 工具目录覆盖名称/中文描述检索、无匹配、第一页/后续页、越界 offset、非法 limit、超大页裁剪到 64 KiB 响应上限、完整目录摘要、旧 checkpoint 定义恢复、目录变化和撤权；获检索工具仍经原有参数校验及审批后才调用。独立比较完整目录与默认页的 DSH 工具结果字节数；token 仅按 4 bytes/token 粗估，不是目标模型 tokenizer 计量。真实连接器目录分布尚无样本，模型 tokenizer 对照待 T26。
  - 验证：T25 实施候选的 `server/internal/app` 定向测试 `TestSelectedMCPDiscoveryPagesSearchAndRejectsChangedCatalog`、`TestSelectedMCPDiscoveryReducesLargeDirectoryToolResultBytes`、`TestSelectedMCPDiscoveryShrinksOversizedPageToOutputLimit`、`TestSelectedMCPDiscoveryQueryLengthUsesUnicodeCharacters`、`TestSelectedMCPDiscoveryIsLazyAndChecksToolSchema` 通过，覆盖合成 65/256 项、完整目录固定、摘要续页/变化检测、中文描述、空查询、无匹配、越界/非法分页、64 KiB 页面裁剪、Unicode 查询长度及审批。`server/internal/worker/TestCloudDSHMCPDiscoverRestoresLegacyFullCatalogSchema` 通过；撤权与 connector/credential revision 变化定向测试通过。256 项完整响应 47,553 bytes；默认 16 项页在回归中至少缩小 4 倍。token 仅粗按 4 bytes/token 估算。没有接入真实连接器，也没有模型 tokenizer 实测。该候选记录了 `cd server && make lint`、`make test race cover`（总 statement coverage 45.4%）及 `make generate` 通过；其他候选和后续全量回归以本节末尾验证记录为准。

- [ ] **T26（未开始；实际配对运行依赖 T19；T20–T25 有已实施项时一并对照）进行 Hermes 同条件对照**
  - 修改：先冻结匿名样例、逐次日志格式、模型/材料/预算/权限和本地代码摘要；核实 Hermes 参考快照的版本完整性、依赖和可运行入口，再分别运行 Morde 与 Hermes。每个核心样例至少三次，记录完成率、上下文召回、错误理解/停止、等待和完成耗时、调用数、token 与结果依据；分别记录主 Agent 默认注入的过程量和按需查询次数。
  - 验收：普通对话、长上下文、任务执行中追问和并行子任务均有逐次结果；自然度由不了解来源的评审者盲评。条件无法对齐，或没有符合授权边界的模型及可运行的 Hermes 参考版本时标待验，不合并排名、不输出虚假比较结果；不把项目文件或真实用户材料用于对照。

- [x] **T27（完成；依赖 T04；T23 的强制前置已满足）可靠累计 Task 活动时间并恢复剩余额度**
  - 修改：`server/internal/domain/task/types.go` 中现有 `Budget.ActiveSeconds` / `Usage.ActiveSeconds`、`server/internal/app/task_execution_helpers.go` 的预算约束、`server/internal/worker/cloud_dsh_executor.go` 的 DSH attempt 时限，以及现有 Task progress Store/SQL。优先复用 `usage_active_seconds`；仅当 lease/attempt 计量无法安全持久时增加最小内部字段或迁移，不新增公共 HTTP 字段、不复制第二份 Task 用量。
  - 合同：活动用量只从 Worker 持有有效 Task lease 且开始执行时累计，排队、用户等待和外部条件等待不计；客户端断开不暂停云端运行。Task claim 先建立不超过 lease 有效期及 Task 剩余额度的时间预留，并将内部 `active_time_attempt_started_at` 留空；`TaskWorker` 将任务交给普通或内部执行器前，以 owner/lease version 栅栏持久写入启动时间。过期 lease 的启动标记为空时，确认执行器未开始，释放该预留；标记非空或历史状态未知时，只把未结算预留计到旧 lease 到期时间并按已消耗处理。普通 claim 与 HarnessWait 恢复使用同一启动标记。每个已接受的 heartbeat 用同一事务把上个心跳以来的时间结算到 `Usage.ActiveSeconds` 并按剩余额度续订时间片。heartbeat 之间保留不足一秒的余数；一次运行结束并清除计量边界时向上取整到整秒，避免多次等待/暂停累计低估；等待时不再继续计时。最大保守误差不超过一个时间片，且必须在配置和测试中可见。所有写入由 lease version/execution epoch fencing，重复 heartbeat/重放只结算一次；恢复时只向 DSH 传 `max(0, Budget.ActiveSeconds - Usage.ActiveSeconds - 未结算预留)`，不得重新发完整预算。
  - 验收：以可控时钟/隔离 PostgreSQL 覆盖正常运行、Task 排队、用户/外部等待、客户端断开、执行中 checkpoint、worker 崩溃和 lease reclaim。示例：执行 4 秒、等待 30 秒、恢复执行 3 秒，最终活动用量应为 7 秒；正常停止误差不超过一个 heartbeat 间隔，lease 丢失时误差不超过一个已保留时间片。重复 heartbeat、旧 lease 写入和恢复重放不重复结算；未启动的时间片可释放，已派发但结果未知的时间片不得重发或释放；预算耗尽后不再启动新的 DSH attempt。确认对 Task 单次运行时限与累计活动预算的错误状态及用户可见反馈沿用现有终态/等待合同。
  - 接口：维持现有 Task/HTTP 的 `budget.active_seconds`、`usage.active_seconds` 形状；若内部持久合同变化，在本任务同步迁移、SQLC 生成、Task progress Store 与 Worker 调用方。不存在必要的公共 API 变化时不改 OpenAPI。
  - 发布边界：迁移和新 Worker 必须作为同一版本协调上线；迁移后不得与不写 `active_time_attempt_started_at` 的旧 Worker 混跑。代码已推送到 `release`。测试机已拉取候选 `4db7c509`，但 `remote-release.sh build` 的 dry-run 在 P0/Portal 构建前因专用 Cloud DSH Engine 中的固定镜像与候选 Runtime 源码不匹配而停止。按文档尝试构建匹配镜像时，专用 Engine 只有 `host`/`none` 网络、没有 `bridge`；`npm ci` 因 `network bridge not found` 失败，没有生成或推送镜像，也未改环境文件。未运行迁移、替换 Portal 二进制或重启服务。完整部署未执行；需先提供允许用于镜像依赖下载的受控构建网络或已核验的匹配镜像，以及有效离线备份，再按同版本协调上线并确认旧 Worker 已退出。
  - 验证：最终集成候选 `CH_TEST_DATABASE_URL=<isolated PostgreSQL URL> go test -json -count=1 -timeout=45m ./internal/store/postgres` 通过，0 失败，耗时 781.914 秒；套件结束后隔离 PostgreSQL 中没有残留 `morde_test_*` 数据库。此前该套件暴露的模板库实例身份继承、未启动 HarnessWait 计时、路由聚合候选丢失、重试遗留结果、历史 operation-key 夹具、late-validation outbox 与 TODO02 受保护结果断言均已修复或校正，并由全量套件复验。另有 `make generate`、`make lint`（0 issues）、`go test -run '^$' ./internal/worker ./internal/store/postgres ./internal/app`、Worker 定向 race、`gofmt -d` 和 `git diff --check` 通过；`GOOS=linux GOARCH=amd64 go build -o /tmp/morde-portal-4db7c509 ./cmd/portal` 生成 ELF x86-64 二进制通过。测试机源代码已核对到 `4db7c5093217b5890d96caf564c5e1f297ec3c7b`，数据库迁移状态为 `313/313`；本地和服务器构建前检查均未改变运行中的服务。当前 T27 代码和隔离数据库验收通过，远端运行时及新旧 Worker 协同仍待上述门禁通过后验收。

## 问题记录

- 2026-12-06 对话延迟排查：线上一条短消息的路由输入约 81 KB，其中约 55 KB 为 51 条历史请求候选；该次候选均不可合并。已实现仅压缩与当前授权不一致、较长、非明确前序消息、非选中 Task 的旧请求预览，并标记历史不完整、要求 Task 搜索授权历史；保留候选身份和服务端授权校验。路由 checkpoint 与模型输入摘要绑定，已验证旧摘要继续按原投影恢复，新摘要按精简投影恢复，新 checkpoint 使用精简投影；上下文不匹配仍冲突而不重复调用模型。app/Worker 定向回归通过；线上同条件复验待部署候选并重放该请求。

- T07 对齐结果：`AGENTS.md` 已将本专项设计/TODO 指为当前消息处理和长任务依据，总体架构继续由现存的 Harness 设计与开工评审维护；删除的总流程和首批 TODO 仅作历史参考，不恢复。`server/AGENTS.md` 已改用当前 OpenAPI、迁移、`go.mod` 和 Go 类型作为接口/数据/依赖事实来源，移除对已删除 `docs/实施/00-总览与公共约定.md` 的强制引用。T07 当时的实施基线是 `release@0e23274b9`；本清单当前状态快照见文首。
- T09 已有隔离 PostgreSQL 并发、幂等、修订顺序和停止授权回归，不再列为待复跑的实现任务；真实客户端并发仍归 T19。T10 的 account capacity reservation、FIFO waiter、capacity=1/reserve=0 和“长 Task + 两个 child agents + 16 条路由消息”隔离混合负载均已通过；合成模型的 p50/p95 不能外推为生产 SLA。
- 子 Agent 结果和恢复需要同时满足最终方案的旧检查点处理要求及 `server/AGENTS.md` 的单一来源约束。T14 统一回收边界；如无法在不保留长期双实现的情况下安全接续旧数据，实施前在所属权威文档登记并解决，不自行选择方便的解释。T14 的合成故障点已覆盖提交、回执及旧修订重放；真实 provider token 对照仍需 T19 的固定候选和条件。
- T21 顺序会话校准通过；另一次运行中批量注入 40 条消息的临时实验出现 `52,952/4,096` token 的出站估算且只触发一次压缩。该实验未成为正式用例，当前不能确认是输入队列、注入时机还是压缩调度问题。T10/T19 后续并发验收须观测每次出站模型请求的输入估算与输出预留；只有复现后再改运行时调度，不把阈值校准当作此边界的修复。
- T23 尚无可复用的跨 Task 阶段链路身份；现有对话允许多个独立 Task，不能以 `conversation_id` 合并预算。实现时先新增显式、持久且不可变的 `work_chain_id` 和额度修订/审计规则，再接入共享总账；迁移前后不自动把既有 Task 归并。
- T23 只读实现审计补充（T27 完成前的基线）：当时 `Task` 只有单任务 `Budget/Usage`，没有跨阶段链路身份或共享额度总账；`task_followup_links` 不是预算继承合同。`Usage.ActiveSeconds` 虽已存在，但生产执行路径尚无可靠累计写入，DSH 恢复时可能重新拿到完整 Task 活动时限；工具调用的预留、未知结果和结算也没有所有执行入口共用的链路账本。T27 已完成可靠活动计时；T23 仍须等待依赖 T14 的真实 provider 父上下文 token 对照完成，之后才设计不可变 `work_chain_id`、阶段继承与共享总账。历史 Task 不自动合并，跨阶段执行继续关闭。
- T14 的 lease-reclaim 整链测试使用本地 DSH 与合成模型/工具，能证明恢复和结果回执，但不能证明真实 provider 的父上下文 token 节省；checkpoint/result/回执边界的合成故障注入已通过，真实 token 对照仍待验。T15 的工具与授权分页实现和正式交付后的隔离 PostgreSQL 路由闭环均已验证；真实 provider/外部活动数据及 PC/iOS 用户端链路仍留待 T19。T24 的候选生成→用户启用/撤回→DSH Skill 读取组合服务层用例已通过；PASS review 由 SQL 合成，真实客户端候选生命周期仍待验。T26 参考目录不是完整 Hermes Git 仓库；先核实快照版本和可运行性，不得把源码阅读或复用经验评分器当作 Hermes 对照。
- T25 测量：合成的 65 个工具目录序列化约 12,062 bytes，256 个约 47,553 bytes（粗按 4 bytes/token 分别约 3,016/11,889 tokens；不是目标模型 tokenizer 实测）。当前端到端测试证明第 65 个工具可以发现并调用，故模型定义数限制不是漏选原因；但把整份 256 工具目录放进一次 `mcp_discover` 输出会消耗 8K 上下文约 12K token 的量级，并占 64 KiB 工具响应上限约 73%，按需检索和分页有可量化价值，进入实施。测量不证明真实连接器的实际目录分布，候选实现仍须以合成大目录和授权边界测试验收。

## 历史任务 T00–T06

- [x] **T00（完成；本地模型对照待验）固定基线并复现**
  - 修改：本地测试材料和本清单的验证记录。固定当前 Morde 代码、相关 Hermes 参考文件及摘要、工具权限和预算，准备普通对话、追问、工具使用和复杂任务样例。
  - 验收：本地样例和代码基线可复跑；有可用本机模型时记录请求、实际回复、工具行为、完成情况及失败原因。Morde 与 Hermes 的模型和工具条件不一致时标明差异；没有可用模型时继续处理可独立复现的代码缺口，真实模型对照保持待验。
  - 基线证据：源码基线 `9e5e9d0e8`；`go test ./internal/app -run '^TestConversationRoute' -count=1` 与 worker 路由/上下文定向测试通过。本机未检出 Ollama，LM Studio 的 `127.0.0.1:1234` 未运行；其他本机模型尚未确认，真实模型对照待验。

- [x] **T01（代码实现及真实模型链路检查完成；实际客户端交互待 T06，依赖 T00）改善接话和任务承接**
  - 修改：`server/internal/app/conversation_route_decision.go`、`server/internal/app/model_gateway_route.go`、`server/internal/app/conversation_long_reply.go` 及对应测试。为普通回复、长答、结果复核明确统一的简洁表达要求，并优化任务启动短计划；不增加路由模型调用，保留现有意图、修订和停止校验。
  - 验收：普通问题直接回复，不额外创建 Task 或增加模型调用；长任务只在真实接管后显示已接下和有效计划。追问、范围修改、停止及独立任务归属正确；引用或否定“停止”不误取消。

- [x] **T02（现有上下文与记忆边界复核完成；跨端验收待 T06，依赖 T01）补齐上下文与记忆**
  - 修改：会话路由上下文、`server/internal/worker/cloud_dsh_session_tree.go`、现有历史读取、个人数据与 DSH 压缩适配。为确有需要的回复提供当前会话历史、已授权偏好、任务状态及可回读的摘要；如增加路由偏好快照，同步绑定来源版本和检查点摘要。
  - 验收：长对话能找回之前的关键要求；摘要或原文不可用时不猜。记忆关闭、跨账号/项目、撤权和来源改变时不泄露旧内容；只保存用户明确要求记住的信息。

- [x] **T03（修复并通过服务端回归；实际客户端混合任务待 T06，依赖 T02）让工具选择符合实际任务**
  - 修改：`server/internal/worker/cloud_dsh_task_profile.go`、会话路由、`server/internal/app/cloud_dsh_tool_broker.go` 和 DSH 执行适配。复现混合任务被误选为纯网页研究的情况，按原请求、目标资源和现有授权选择工具；用户改要求时复用现有 Task 修订重新核对。
  - 验收：纯网页任务维持必要的受限工具；包含工作区或其他已授权能力的任务能使用对应工具。执行中发现遗漏能力时，服务端重新核对原目标及授权后在安全边界生效；权限不足时明确说明。旧检查点不被静默改写，已完成或结果未知的操作不重放。
  - 接口：先使用现有工具目录和修订机制。若复现证明运行中申请能力确需新接口，只接收必要的能力类别，由服务端绑定 Task、修订和授权并返回可用、待授权或不可用；同时覆盖撤权、重复请求和恢复。

- [x] **T04（续跑与交付决策修复并通过服务端回归；端到端待 T06，依赖 T03）持续执行并交付结果**
  - 修改：`server/internal/worker/cloud_dsh_harness_next_action.go`、`runtime/morde-cloud-runtime/src/plan-verification-handoff.mjs`、现有结果整理和原会话交付路径。根据实际工具结果、当前要求和验证缺口决定继续、等待或交付；在现有额度内保留验证和答复空间。
  - 验收：确定失败时可继续独立工作或使用已授权替代方式；未知操作先对账。原会话能看到实际进展和最终结果，旧修订迟到结果、撤权、重连和重启均不导致重复执行或错误交付。

- [x] **T05（现有 Skills 与子 Agent 机制审查完成；真实并行验收待 T06，依赖 T04）接通 Skills 和子 Agent**
  - 修改：`server/internal/app/cloud_dsh_skills.go`、`server/internal/worker/cloud_dsh_jobs.go`、DSH 子任务与结果回收。对照 Hermes 的按需加载和委派行为，复用现有 Skill 和 `dsh_delegate` / `dsh_job_*`。
  - 验收：主 Agent 并行协调两个互不冲突的子任务，读取并汇总实际结果；失败、截断和未知结果不冒充成功。子任务权限与预算不超出父任务，停止一个不误停其他任务；Skill 不扩大权限。

- [ ] **T06（本地 PC/iOS 组件及登录页回归已完成；消息读取修复已进入 release；测试机发布预检因 SSH/TLS 无响应中断，尚未部署；iOS 跨端与 Hermes 对照待验，依赖 T01–T05）实际客户端与对照验收**
  - 修改：隔离测试材料和本清单的验证记录。用 `make pc` 启动实际 `morde-pc`，连接回环服务或用户指定测试服务，并使用本机真实模型或本轮已授权的 DeepSeek 模型，验证普通对话、追问/纠正、工具失败、本地需求改动、缺陷修复和两个子 Agent 协作；另验证同账号 iOS 接续。
  - 验收：核心场景在同一候选上各运行三次，逐次记录自然度盲评、非必要追问、要求覆盖、真实完成情况、耗时和成本；核对产物及独立验证。C07/G13 本地素材可用时可作为样例；不能执行的项目如实记待验，整体验收保持待验，已完成的独立项照实记录。
  - 回归：运行 Runtime `npm test`；服务端运行 `make lint`、`make test race cover`、`make generate`，涉及 PostgreSQL 的改动另跑隔离数据库 `make it`；PC 和 iOS 分别运行对应测试。组件测试不替代真实客户端验收。

## 验证记录

实施时在这里登记候选版本、实际操作、结果和未覆盖项；未执行不标为通过。

- 2026-12-06 T27 最终候选全量 Store 回归：`CH_TEST_DATABASE_URL=<isolated PostgreSQL URL> go test -count=1 -timeout=30m ./internal/store/postgres` 在 30 分钟超时退出；超时栈落在 `TestTaskStepDetailHTTPReadsAuthorizedEncryptedPostgresRecord` 的 `newTemporaryStore`/`clientLoginFixture` 数据库迁移初始化。随后单独运行该用例和 `TestPostgresRunningStepClarificationStaysLeasedUntilCheckpointAck` 均通过（4.214s）。因此两个用例各自可通过，但无法据此把全量 Store 回归标为通过；T27 保持待验证，T23 继续关闭。最终候选的 7 项 T27 定向 PostgreSQL 用例、Worker race、跨包编译、`make generate`、`make lint`（0 issues）、`gofmt -d` 和 `git diff --check` 均通过。部署未执行；迁移与新 Worker 上线须避免旧 Worker 混跑。
- 2026-12-06 本轮 app/Worker 全量：`env -u CH_TEST_DATABASE_URL go test -count=1 ./internal/app` 通过（36.761s）；`env -u CH_TEST_DATABASE_URL go test -json -count=1 -timeout=10m ./internal/worker` 通过（88.64s）。启用隔离 PostgreSQL 的 Worker 全量命令 `CH_TEST_DATABASE_URL=<isolated PostgreSQL URL> go test -count=1 -timeout=20m ./internal/worker` 失败退出（616.880s），大体量输出未保留失败用例名；其中 `TestCloudTaskSurvivesClientDisconnectAndPublishesItsPrivateWorkspaceView` 单独重跑通过（8.268s）。此单项结果不代表带数据库的 Worker 全量通过。
- 2026-12-06 对话路由候选压缩：`TestCompactPriorRequestPreviewsPreserveRelevantRoutingEvidence` 和 `TestCompactPriorRequestPreviewsReduceLargeSyntheticCandidateSet` 通过，验证精简范围、预览标记、历史不完整提示、短请求阈值、前序消息/选中 Task/同授权候选保留，以及 51 条候选合成输入显著缩减；Worker `TestCoordinatorPreviewProjectionPreservesCheckpointRecovery` 覆盖新、旧、精简 checkpoint、上下文冲突和存储故障；隔离 PostgreSQL `TestCoordinatorCompactPriorRequestsKeepAuthorizationAndIdempotency` 验证授权复核、调用幂等和来源变更不重放 provider。相关 `gofmt -d`、`git diff --check` 和 `make lint`（0 issues）通过。线上约 81 KB 请求的复测未执行，不能据此声称线上延迟已改善。
- 补充验证：上述 51 项合成数据的模型输入由 62,399 bytes 降至 29,258 bytes。真实 PC 连接隔离 PostgreSQL 与合成模型后，澄清和普通短回复均实际显示；此夹具不运行 DSH 模型路径。另用实际 DSH 子进程与隔离数据库完成长会话重启回归，含 `-race`；首次 `-race` 暴露测试替身的数据竞争，在未修改基线上复现后已为替身加锁并复验通过。真实模型、线上部署和线上同条件延迟仍未验证。
- 2026-12-06 T24 安全补充：隔离 PostgreSQL 下 `go test ./internal/app -run '^(TestCompactPriorRequestPreviews|TestTaskExperience)' -count=1`、`go test ./internal/store/postgres -run '^(TestPostgresTaskExperienceShadowScopeAndRetirement|TestCoordinatorCompactPriorRequestsKeepAuthorizationAndIdempotency)$' -count=1` 及 Worker `go test ./internal/worker -run '^TestCoordinatorPreviewProjectionPreservesCheckpointRecovery$' -count=1` 通过。组合用例验证候选永久删除后 Broker 拒绝 Skill 读取，shadow 状态原子转为 `revoked` 且版本递增；单元用例拒绝中英文一次性例外作为可复用 Skill 来源。隔离数据库测试结束后没有残留 `morde_test_*` 数据库并已删除临时容器；`make lint`（0 issues）通过。实际 PC 与已部署 API 生命周期仍待验。
- 2026-12-06 T15 真实 provider 单轮探针（历史记录，后续审计判为无效证据）：当时以环境门控测试 `go test -v ./internal/worker -run '^TestCloudDSHDeepSeekChoosesTaskActivityForDetailFollowup$' -count=1` 调用 DeepSeek `deepseek-flash`，返回 `morde_task_activity`，action=`activities`，usage 已知且 input tokens=669。目标使用合成 Task `t1234567`，与 Morde `q` 前缀 Task ID 不符，且当时工具 schema 本身也写错为 `t` 前缀；该调用只证明模型对错误 schema 的工具选择行为，不再作为生产工具选择证据，也没有连接 Worker、Broker、DB 或用户活动。
- 2026-12-06 T15 合同修正与回归：修复 DSH schema 将 Task ID 错写为 `t` 前缀的问题，并在候选中返回同一会话 Task 的有界当前修订 main/subagent locator；旧 revision、无效 locator、重复 locator或超过 16 个 locator 时提供缺口。读取活动页时核验 page 与记录编码的 Task/Agent/scope/类型/revision 身份，防止 Agent 归属记录进入 `unassigned` 结果。初次真实 DeepSeek provider 探针选对 Task 和 Agent ID 但漏掉 `scope`，因此 schema 将其改为必填：`activities` 显式选 `agent`/`unassigned`，`candidates`/`content` 用 `not_applicable`；Broker 仍接受旧 checkpoint 中这两类操作省略 scope 的请求。修正后 DeepSeek `deepseek-flash` 实测返回 `action=activities, task_id=q1234567, scope=agent, agent_id=main-session-q1`，usage 已知且 input tokens=695。该调用仅证明 provider 单轮工具参数选择，不等于真实 DSH/Broker/消息路由闭环。`cd server && go test ./internal/app -run '^(TestCompactPriorRequestPreviews|TestTaskExperience|TestCloudDSHTaskActivity|TestTaskActivityProjectsBoundedToolStepAndRechecksSavedDetail)$' -count=1` 通过；隔离 PostgreSQL 下 `CH_TEST_DATABASE_URL=<isolated PostgreSQL URL> go test -race -count=1 -timeout=10m ./internal/worker -run '^(TestCloudDSHBackgroundResultContinuationAfterLeaseReclaim|TestCloudDSHChildResultRecoverySurvivesCommitAndNotificationFaults|TestCloudDSHChildResultFailureReceiptDoesNotConsumeAnOldRevision|TestCloudDSHReadsPriorTaskActivityOnlyAfterFollowupAsksForDetails|TestCloudDSHDeepSeekChoosesTaskActivityForDetailFollowup|TestCloudDSHDeepSeekParentInputTokensBoundedResultVsVerboseProcess)$'` 通过；该隔离组合运行时 provider key 未设置，live tests 被环境门控跳过；另单独注入临时环境变量运行修正后的 provider 工具选择用例，通过。首次组合运行发现 Worker fixture 使用非生产格式的伪活动 ID，按 `act1_` 编码合同修正为带 Task/source/sequence/type/revision 的合成记录 ID 后，闭环及完整选定 Worker 回归通过。`make lint`（0 issues）、`gofmt -d`、`git diff --check` 通过。截至该次合同回归，正式消息发布和真实路由追问尚未覆盖；随后由 2026-12-06 的 `TestT15RoutedFollowupReadsExactPublishedTaskActivity` 隔离 PostgreSQL 测试补齐服务端路由闭环，合成活动数据与脚本答复的边界记在 T15 当前验证。
- 2026-12-06 T14 provider 上下文级配对探针：`TestCloudDSHDeepSeekParentInputTokensBoundedResultVsVerboseProcess` 用同一 DeepSeek 模型、任务标签、指令及输出额度，仅改变是否附带 4,263 bytes 的合成子任务过程文本。真实 provider 回报 bounded-result 输入 97 tokens、verbose-process 输入 952 tokens。该配对是合成模型请求的 tokenization/用量证据，不是实施前 Morde DSH 候选，不含真实 Task、父子会话、恢复或 `dsh_job_output` 读取，故 T14 的正式前后对照仍待做。

- 2026-12-06 T07：在 `release@0e23274b9` 对齐现行流程及接口权威后，`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^TestConversationRoute' -count=1`、`go test ./internal/worker -run '^TestConversationRoute' -count=1`、`go test ./internal/app -run '^TestTaskActivity' -count=1`、`go test ./internal/api -run '^TestTaskActivity' -count=1` 均通过。链接/契约改动仅限根 `AGENTS.md`、`server/AGENTS.md` 与本 TODO；不恢复已删除文档。链接路径和其余基线继续随功能任务核验。

- 2026-12-06 T11：服务端活动投影现丢弃没有明确 Morde 摘要标记的 DSH `reasoning` block；显式摘要仍以 `reasoning_summary` 提供。旧式私有 `reasoning` 记录 ID 在详情读取时重新投影后返回 `unavailable`。`TestTaskActivityProjectsOnlyCommittedAssistantContent` 覆盖列表/JSON 不含私有内容、摘要可读和旧 ID 不可读；`TestTaskActivityRejectsReadRestrictedTasks` 覆盖授权失效及续页在读存储前拒绝。服务端 app、API 的 `TestTaskActivity` 定向测试均通过，gofmt 无差异；API 层复用服务端过滤，无需改 HTTP 合同。

- 现状复核：T02–T05 的主要执行机制已存在于当前代码中，不重复实现第二套。路由快照与 DSH 会话已处理授权历史、摘要和历史检索；DSH 任务按权限加载个人上下文并校验记忆版本。网页研究首轮工具限制与 Harness 逐修订能力投影已存在。任务续跑、验证缺口决策、持久化子 Agent 作业、分页回收结果也已有实现及服务端测试。下一步应补 T06 本地候选端到端验收；新增个人偏好进入路由提示前，需先有绑定撤权/版本校验的安全快照接口。

- T01：普通回复、长答、结果复核与旧路由适配共用简洁表达约束；任务启动短计划限定为自然的一步说明，不声称结果已完成或验证。扩大风格提示曾触发 4K 路由上下文下的前置证据预算回归，已恢复为精简版本。Model Gateway 的 DeepSeek Flash 真实对话用例通过（41.920s），覆盖中文事实问答、长回答、多轮追问和历史归档输入。该结果验证链路可运行，不代表主观自然度或 Hermes 对照已通过。
- T02：复核确认路由请求已有当前会话历史/摘要，DSH 任务按授权读取个人上下文并在恢复时校验记忆版本；本轮没有新增未经版本与撤权绑定的个人偏好快照。现有 app、worker 全量测试通过。PC、iOS 跨端接续、跨账号隔离等客户端验收仍待 T06。
- T03：修复 Task 后续修订沿用旧检查点时无法使用新授权工具的问题。首次修订继续固定检查点工具集；后续修订重新按当前 Broker 授权目录验证历史工具定义，并让 Runtime 接收新修订的当前目录。历史工具被撤权、定义变化或当前目录缺少时仍 fail-closed；不改写旧检查点。新增混合任务修订回归与检查点兼容回归均通过。真实工作区工具调用待 T06。
- T04：外部等待只检查未完成要求，等待时返回真实阻塞要求 ID 和观察条件；有独立可做要求时继续执行。续跑预算判断改为使用当前任务已结算的模型 token 累计值，未知用量或额度耗尽时不继续；计数覆盖本次 run 内根会话及子会话的成功模型响应，网关仍对每次调用做权威预算准入。相关 app/worker 回归通过。实际重启恢复和原会话交付待 T06。
- T05：审查确认 Skills 加载仍受 Task 的授权工具目录约束；子 Agent/持久任务有父任务边界、持久状态及结果回收。未重复实现已有能力。服务端 `make test` / `make race` / `make cover` 全量通过，真实 PC 上两个子 Agent 并行协作与产物核验待 T06。
- 服务端验证：`cd server && make lint` 通过（0 issues）；`make test` 全量通过（app 37.358s、worker 88.439s）；`make race` 全量通过（app 71.368s、worker 100.695s）；`make cover` 通过（全仓 45.3%、app 71.5%、worker 75.1%）；`make build`、`make generate` 通过，SQLC 生成未产生额外差异。
- Runtime 验证：`cd runtime/morde-cloud-runtime && npm test` 通过（360 项，0 失败）。
- PC 本地回归：`cd clients/desktop/harness/desktop && npm test` 通过（319 项，0 失败；包含 PC 核心与代理配置测试）。另行聚焦运行 `morde-core` / HTTP trace 28 项及会话续期恢复 6 项，均通过。用例采用 mock，不代表真实 Portal/代理网络已连通。
- iOS 本地 UI 回归：使用隔离的 iPhone 17e / iOS 27.2 模拟器运行 Morde scheme 的 4 项 `IOS03SimulatorAcceptanceUITests`，全部通过（追问进入活动任务、重复开始提示、失败路由原位重试、主 Agent 与子 Agent 活动区分）。这些用例只使用本地合成夹具，不是实际账号登录或跨端接续验收。
- 部署验证：`release` 候选 `b1c0825d703c999c0b8ecfdff5e35e0f831c1355` 部署成功，Portal active，`/healthz=ok`、`/readyz=200`，数据库迁移从 307 到 313。服务器原 DSH 镜像的 `src/SOUL.md` 与 `src/engine.mjs` 含仓库外差异，部署校验因此先 fail-closed；按发布源码构建新镜像 `localhost:5000/morde-cloud-runtime@sha256:0333402b7c10d2468baa189b218fa4d9d719da7c26cba237ab1b6651bcc00046`，在宿主 Docker 与专用 DSH Engine 均通过 Runtime smoke，并保留 root-only 环境文件回滚副本。直接在专用 DSH Engine 构建因无 bridge 网络而失败；改用宿主 Docker 构建后通过本机 `localhost:5000` 注册表导入，未改 DSH 网络隔离。P0 部署门禁 10 项中 5 项通过、0 项失败、5 项按环境记 exception：T01/T26/T36 缺隔离测试库，T10 缺真实 PC 与模型，T43 缺真实 PC/DSH/隔离环境。
- PC 客户端现状：以 `make pc` 重建并重启实际 `morde-pc` 后，客户端仍显示会话无法续期；本次点击“重试连接”后状态未变。未退出登录、未发送对话消息。
- PC 网络诊断：`morde-main.ts` 使用 Electron `net.fetch`，其官方文档说明该 Chromium 网络栈会自动管理系统代理（[Electron net](https://www.electronjs.org/docs/latest/api/net/)）；`morde-core.ts` 的续期请求为 `POST /api/auth/client-web-session`。macOS HTTP/HTTPS/SOCKS 系统代理均指向 `127.0.0.1:7897`，代理例外不含 Portal；本机 Clash Verge/Mihomo 正在该端口监听。直连 Portal `/api/capabilities` 返回 HTTP 200；经该代理则 `CONNECT` 返回 200，但 TLS ClientHello 后连接关闭，curl 报 `SSL_ERROR_SYSCALL`、HTTP 000。Portal 最近 10 分钟的服务日志只记录到本次能力探测，没有 PC 的 `client-web-session` 请求。Chromium 将 `net_error -100` 定义为 `ERR_CONNECTION_CLOSED`（TCP FIN），这本身不等同于 TLS 错误（[Chromium 网络错误码](https://chromium.googlesource.com/chromium/src/+/main/net/base/net_error_list.h)）。因此当前直接故障在系统代理转发路径；具体上游规则/节点尚未确认。服务端尚未返回续期结果，账号凭据有效性仍未验证。没有更改系统代理、绕过代理或忽略证书校验；真实 PC 端到端验收待网络路径恢复后继续。
- 未覆盖项：iOS 实际账号登录及与 PC 同账号接续尚未验收；PostgreSQL 全量集成套件未运行（此前未配置 `CH_TEST_DATABASE_URL`，本轮只跑两项定向回归）；本地 Hermes 同条件对照未运行；PC 普通对话、跨端接续、工具失败反馈、三次稳定性和真实双子 Agent 协作均未验收。不得将这些项目标为通过。

- 2026-12-05 对“消息已受理但没有回复 / 当前状态不允许此操作”的后续修复：实际 PC 请求已到达 Portal，`GET /api/conversations/:id/messages` 返回 409。只读数据库核对发现一条旧 `task_start_plan` 助手消息缺少受保护输出记录。`release@57a8acdb` 在同一写事务中保护并保存新计划；缺记录时只返回安全的暂不可用提示，不回显旧版未保护正文。另修复 `model_budget_below_stage_minimum` 被终止处理的问题，让 DSH 可压缩上下文后重新申请预算，不提高预算上限。
  - 本地：Worker 定向测试通过；消息保护单测通过；首次新增的消息读取集成测试因夹具漏填流状态而违反数据库约束，已修正夹具；使用仅绑定 `127.0.0.1` 的临时 PostgreSQL 16 数据库运行 `TestListMessagesDoesNotFailWhenProtectedAssistantOutputIsMissing` 与 `TestTaskStartPlanAppearsOnlyAtInitialDurableTaskStart`，2/2 通过。Runtime 定向测试 4/4 通过；完整 Runtime 测试 360 通过、0 失败、1 跳过。
  - 测试服务器：Runtime 候选镜像在专用 DSH Engine 通过源码一致性核验；缓存预热后的 P0 smoke 为 5 通过、0 失败、5 环境例外；Linux Portal 候选构建、二进制校验及只读迁移检查通过（迁移 `313/313`）。
  - 再次复现：`make pc` 构建通过；实际 PC 右侧任务栏显示 DeepSeek Harness 查询“未能确认结果”，工作项“任务恢复”显示“模型服务未返回可确认的结果”，并持续显示“连接中断，正在重连…”。截图中的请求在服务端日志对应 `GET /api/conversations/:id/messages`、HTTP 409。服务端源码虽在 `57a8acdb`，运行中的 Portal 尚未包含该修复，因此用户当前会话仍会失败。
  - 部署前置核查：Portal 当前为 `active/ready=200`，但 `/etc/cloudhost/cloudhost.env` 缺少 Compose、备份和 Portal 配置要求的 `CH_POSTGRES_WAL_ARCHIVE_DIR`、`CH_WORKSPACE_SYNC_CURRENT_FILES_DIR`、`CH_WORKSPACE_SYNC_DATA_ROOT_DIR` 及 Workspace sync 的节点/中继镜像、地址、token、状态目录等配置；`portal.yaml` 当前将 `workspace_sync_node.enabled` 设为 `true`。因此无法按当前配置安全启动候选或生成受支持的 v4 备份包。根盘约有 20 GiB 可用空间；`/var/backups/morde` 与系统目录同属 `/dev/vda3`，`/srv/morde-acceptance` 是文件支撑的 `/dev/loop0`。仓库允许在本机创建离线备份包，同盘会失去整盘故障保护，但不是 `remote-release.sh` 的单独拒绝条件。
  - 最新发布预检：`release@43b83552` 已通过 `remote-release.sh pull` 同步到测试机；`remote-release.sh build --no-fetch --jobs 2` 只读核对到运行二进制哈希和迁移状态 `313/313`，随后仍因环境 pin 的 Cloud DSH 镜像源码不匹配而 fail-closed（`Runtime image src does not match candidate source`）。没有构建或替换二进制，没有执行迁移或重启服务。
  - 后续只读核验：在专用 DSH Engine 中逐文件比对所有缓存镜像的 Runtime `src`、入口、package 清单及锁文件；发现 `sha256:af8d346c9d59ba91fe448d3efa45de53f87c391528bcc5afc4301d49f9ca3d9f` 与 release Runtime 源码匹配，当前环境仍指向不匹配的 `sha256:0333402b7c10d2468baa189b218fa4d9d719da7c26cba237ab1b6651bcc00046`。测试机环境文件还缺少 10 个 `CH_WORKSPACE_SYNC_*` / `CH_POSTGRES_WAL_ARCHIVE_DIR` 必需参数；现有挂载和目录只证明存储路径存在，不能替代 Relay 镜像、token、地址及状态目录配置。没有改环境文件或重启服务。
  - 当前请求复核：用户截图的 request/trace 对应 Portal 日志仍是 `GET /api/conversations/:id/messages` HTTP 409。只读 `systemctl` 显示 Portal 进程自 2026-12-04 19:57 CST 起未重启；源码工作区已在 `release@ecc6c983`（包含 `57a8acdb` 修复），但运行进程仍是旧二进制，因此用户端实际 bug 尚未修好。
  - 未部署：未替换二进制、未执行迁移或重启，也未绕过备份门禁；T06 的真实 PC 复验仍待补齐受支持的 Portal/Workspace sync 环境配置、让 DSH 镜像与候选 Runtime 源码一致、创建并验证本地离线备份包，再完成部署后复验。不能把“release 已有修复”表述为“用户端已修复”。
  - 2026-12-05 最新截图复核：request ID `2b515666-3735-4205-b015-27cf8a4de20e` / trace ID `f00981e26ab18e2d2bef709d5da30154` 对应的仍是消息列表 `GET /api/conversations/:id/messages` HTTP 409；没有重放用户的 GitHub 周报任务。
  - 2026-12-05 发布预检：测试机 `/opt/morde-src` 已是 `release@38196a84`。把 `/etc/cloudhost/cloudhost.env` 中的 `CH_CLOUD_DSH_IMAGE` 调整为与候选 Runtime 源码一致的镜像摘要，兼容性检查通过；旧环境文件保存在服务器 root-only 备份目录。只读候选预检读到迁移 `313/313` 并进入 P0 smoke，但随后服务器 SSH banner 和 Portal TLS 握手均超时，远程命令以连接超时结束。`build --dry-run` 不含服务重启步骤；连接中断后无法确认远端 smoke 是否自行结束或当前服务状态，故未运行部署命令，也未宣称已修复。
  - 备份前置复核：活动配置明确 `workspace_sync_node.enabled=false`，保留关闭状态，不配置中继。PostgreSQL 当前 `archive_mode=off` 且 WAL 归档目录缺失；已有文件是逻辑 dump 和旧部署归档，没有可验证的离线备份清单。Docker v4 备份还检测到两个 Caddy 命名卷仍挂在运行中的 Caddy 容器上；当前没有停止服务、删除容器或创建备份包。线上端点 TCP 可连接但 SSH 无 banner、HTTPS TLS 握手超时，待服务器恢复响应后再继续安全备份与部署。
- 2026-12-05 并发输入补充：Portal 的 POST 消息接收路径无全局串行锁；同一会话只在短事务内按序分配消息号，已受理消息写入 PostgreSQL 持久队列。不同用户有独立的变更序号锁。发现项目收消息曾对整个项目/成员/用户行取排他锁，现改用共享授权锁：仍阻止并发撤权，同时允许同项目不同成员/会话一起进入接收流程。新增 16 用户、每会话 4 条消息、64 条并发输入的 PostgreSQL 回归，检查全部收据、消息和连续序号；另验证不同项目会话能同时持有授权锁。隔离 PostgreSQL 上新增回归与“缺少旧助手保护输出仍可读消息”回归通过，64 输入与项目锁回归重复 5 次通过，新增 PostgreSQL 回归在 `-race` 下通过；同会话 4 个 Task 并行 worker E2E 通过。Portal 默认最多 16 个路由 worker、4 个 Task worker、数据库池 16 个连接；Task 执行槽满后消息/任务继续在持久队列排队，不能理解为无限并行执行或容量压测结论。远端仍未完成部署与实际 PC 复验，T06 保持未完成。
- 2026-12-05 本轮复验：`make pc` 构建并启动源码客户端成功；隔离用户目录下实际窗口到达登录页，尚未接通对话服务。通过授权 DeepSeek 凭据运行 `cd server && go test -v ./internal/app -run '^TestDeepSeekFlashDialogueThroughMordeModelGateway$' -count=1`，用例结果通过（29.070s）：覆盖中文事实问答、3,566 输出 token 长答、格式遵循、多轮上下文、约 18.5k 输入 token 的长历史与追问、流式输出和工具结果续答。此结果确认模型网关能力，不等于主观自然度或真实客户端对话验收。Portal HTTPS 请求仍 SSL 握手超时，SSH 状态检查仍在 banner 阶段超时；不能部署或确认线上进程已更新，T06 继续未完成。

- 2026-12-06 对话延迟专项（本地完成，未部署）：澄清动作忽略格式合法但无实际作用的消息引用，避免重复模型调用；在现有任务长连接复用无正文的会话变更提示，补齐读取进行中收到通知时的追赶刷新。保留活动消息的定期读取作为断线与跨进程兜底。
  - 验证：本地 PostgreSQL 与模拟模型链路、实际 morde-pc 连续对话和断线禁发通过；延迟 2 秒的模拟回复在客户端可见，每条消息的数据库记录均只有一次模型调用。路由、通知隔离和竞态定向测试及 Go race 通过，PC 类型检查和构建通过。
  - 限制：未用真实模型或线上服务器复验；通知为进程内提示，多进程场景依赖现有兜底读取。全量前端用例及服务端 Worker 存在可在原始 HEAD 复现的失败，T06 不因此标为完成。

- 2026-12-06 T14/T16：T14 用父 DSH checkpoint 作为唯一结果消费回执，T16 用已有 `Task.outcome` 精确绑定正式回复与 Task/revision；数据库没有 outcome→具体活动记录的可靠外键，客户端因此提供任务级入口。Worker 结构化结果、身份/修订栅栏、崩溃恢复与隔离 PG 的 lease reclaim 回归通过；`TestPostgresTaskOutcomePublicationSlot` 覆盖 applied message 与 sealed output 的发布身份，均通过。未新增 migration。
- 2026-12-06 T17/T18/T19：PC 组件定向回归 3/3、Portal TypeScript 类型检查、iOS 新增原生 UI 回归 1/1 通过。PC `make pc` 的隔离 profile 构建和登录成功，但测试服务只读 Task 在模型预算前置检查失败，未运行所需子 Agent；线上旧候选不能验收当前回复入口。Portal Assistant 全文件回归 514 通过、17 失败，失败涉及未匹配的 Task event/workspace 网络请求及现有 event snapshot 测试；定向结果入口测试通过。iOS 真实账号/跨端续接与 T19 长任务场景仍待验。
- 2026-12-06 T21：同一顺序中英会话在 4K/8K/100K/200K 窗口下比较 85% 与 75% 小窗口阈值；候选最大输入+输出均在窗口内，8K 少一次压缩，其余不增压缩，首中尾和更正召回保持。23 项压缩、恢复定向回归通过。另有一次模型调用期间批量注入 40 条消息的临时实验触发一次压缩并测得 52,952/4,096 token；它不是顺序对话校准样例，尚未定位调度原因，不能由本次阈值校准覆盖，后续并发/运行中消息测试须核对每次出站请求预算。
- 2026-12-06 T20：普通会话只加载账户本人明确标为 `preference` 的有界个人记忆，模型提示把它作为不可信的表达偏好；上下文紧张时先舍弃偏好。PostgreSQL 当前版本/设置/撤权测试和 route apply 原子版本栅栏测试通过；`ConversationRoute` app/worker 定向测试通过。结果应用事务与个人数据更新共享账户版本行锁，旧结果不能在更新/删除/关闭已提交后交付。
- 2026-12-06 对话/子 Agent 回归补充：修复有摘要的后续消息被路由上下文比较误拒绝的问题。Worker 解封摘要后会把已校验来源集合投影为有界 `summary_source_refs`；模型调用存储栅栏现从当前持久来源证明重建并比较相同引用，再准许分类，因此不会因摘要存在而不断以 `authorized route context changed` 重排。隔离 PostgreSQL 的 `TestConversationSummaryDSHMainAndSideChatsContinueAfterLongHistoryRestart` 单独通过，并在 Worker 全套中通过（50s）；全套中的并发 coordinator 与失败回告场景也通过。子 Agent 失败结果只将可识别失败类别作为有界上报原因，成功结果仍须从结构化 JSON 提交，`dsh_job_output` 仍按需读取。Worker 全套命令运行 636s 后退出 1：`TestCloudTaskSurvivesClientDisconnectAndPublishesItsPrivateWorkspaceView` 一次超时至 `waiting_user/output_verification_pending`；该用例随后单独再跑一次及 `-count=3` 均通过（4/4，`-count=3` 用时 25.817s），故记录为未复现的全套运行失败，不能标记全套通过。该失败与本轮所改摘要校验/子 Agent 失败摘要路径没有直接代码关联，是否受全套次序或时序影响尚未确认。
