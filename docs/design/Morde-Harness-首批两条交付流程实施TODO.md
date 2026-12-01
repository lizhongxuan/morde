# Morde Harness 首批两条交付流程实施 TODO

2026-11-30 · 开工评审稿 · 基线 `release@f5d2e93960a8a1ef8568c607101854b59404566e`

本清单交付两项用户体验。**C07** 从产品经理的含糊需求或设计师的标注生成可评审改动。**G13** 将一项真实普通缺陷从修前复现带到最终候选验证。两条都从真实 `morde-pc` 原会话交办，经过云端同一套 DSH、Broker 和 Task，在原会话交成果。iOS 用于验证独立的原生接续。各项以实际验证为准；各实现项已有不同程度的进展，完整交付均未签收。现有组件的通过记录仅列作基线。[主设计与产品定位](Morde-Harness-能力设计与开工评审.md#product-positioning) · [隔夜组合演练](Morde-Harness-能力设计与开工评审.md#overnight-first-two) · [既有 G13 发布验收](Morde-Harness-完整测评与发布验收.md)

**执行优先级与方法（2026-12-01 用户要求）。** 先从实际 PC 各跑一轮 C07 和 G13 的真实交办、候选、验证及原会话交付，尽早发现阻塞，再补齐规定的故障组合、跨端和隔夜验收；组件通过、模拟模型或启动客户端均不能作为端到端签收。提炼 Lauren Tan 等公开方法并适配 Morde：让 Agent 按任务适用的方法推进，让系统提供可用且受权的操作，让证据绑定最终候选，在原会话区分已修改、已验证和未验证；不照搬外部 Skill，不把独立评审答案或留出提供给执行 Agent。

**PC 交互约束（2026-12-01 用户要求，后续任务须遵守）。** 任务侧栏不设置“结果整理”“验证依据”模块，也不恢复客户端候选观察、验证要求清单等技术验收表单。Agent 发言作为工作项“对话”与步骤按已知顺序排列，点击后才读取和展示详情，长内容可滚动；不同来源暂无统一因果序号时按保存时间近似合并并说明，不能当成精确执行顺序。结果及依据在原会话按需查看，当前候选差异从会话“文件”入口查看。技术验收清单也不应搬到原会话让普通用户逐项确认；现有实现仍有此问题，需按 H03 改造，真正需要的确认或审批继续保留服务端栅栏。

MCP 连接不可用时，仅在用户打开相关工具入口或提交已选工具等实际使用场景提示；普通聊天不因后台连接列表失败弹错，错误提示不占用对话输入框。已选工具不因读取失败被静默清除，重试恢复后清除过时提示，实际调用仍由服务端核验授权。[PC 交互任务及验收](<Muse Desktop PC交互移植实施任务TODO（Morde审查修订版）.md#pc-interaction-contract>) · [已完成的分层验证](../验证记录/Morde-Harness-首批两条交付流程执行记录.md)。

## 0. 启动无响应与失败表达修复（2026-12-01）

- [ ] **H01：任务启动/恢复可诊断且原会话有可理解回告。** 测试机只读日志显示截图任务两次在 DSH `task_protocol_start_invalid` 失败，未发现 Task 模型调用、检查点或工具操作；运行中的 Portal 与 Runtime 来源版本不一致，旧 Runtime 不接受新启动帧中的 `harness_binding`。本机真实 Worker/Node A/B 复现旧版拒绝、新版能运行，强烈支持版本错配；因现场 Portal 为 modified 构建且未记录完整启动帧，不能断言每个字段均已在现场证明。另复现联网任务缺少工具能力时的同类启动拒绝，不能把该独立缺陷当成截图事故的已证实原因。
  - **已实现、本地待复验/部署。** Portal 与 Runtime 启动时按独立协议版本握手；单机发布检查实际固定镜像源码与候选 Runtime 的匹配。首次任务在严格证明未派发且已停止后，把白名单阶段/原因写入内部记录，使用确定性原会话回告，无需再次调用模型；联网所需能力不可用时在发送启动帧前给出对应说明。历史任务仍把可能发生过的操作保留为待核对，不自动重派。
  - **剩余。** 真实部署须由管理员使 Portal、Runtime 镜像及数据库版本匹配，先让运行中任务安全结束再切换，并在实际 PC 交办新任务、故障注入、核对原会话、内部记录及无重复副作用。已有 Agent 恢复时，若数据库证明旧 Agent 的精确停止回执有效，握手版本不匹配将以待核对状态回到原会话，不重派旧操作；没有停止证明时和共享 Runtime 中未武装任务无法证明已停止的情况仍需解决；数据库不可写或停止证明缺失不能谎称确定失败。澄清恢复原有缺陷有一份仅在本地保存的试验，具体限制见 S07；不能以合成测试或 UI 展示签收真实流程。
- [ ] **H02：任务工作项和会话结果面向用户表达。** 任务无工作记录时显示真实等待/启动状态；工作项用受控的人类可读动作与状态，不向用户展示原始异常、内部推理或未授权数据。原会话不重复插入内部修订/验证卡片；已知失败解释原因与下一步，未知副作用说明需核对。已在实际本机 PC 用合成 Task 验证工作项、对话展开、长内容滚动，以及版本不匹配失败说明在原会话和任务详情中的显示；已修复跨分组错误显示空态并完成自动化回归，但该最后改动的实际 PC 复验因本机 Keychain 读取阻塞仍待做；真实线上失败回告、各工具动作的可理解性、跨端与长时间重连仍待验。技术诊断只存白名单信息，不含凭据或原始载荷。
- [ ] **H03（未开始）由 Morde 负责技术验证，只请用户做必要决定。** 当前 PC 只要在原会话读到带验证清单的任务计划，就在该任务最近一条用户消息下展示折叠入口。点击确认会记录用户对这一版清单完整性的声明。服务端将其用于整体核验、持久等待和部分旧计划变更。目标交互遵循 [AGENTS.md 用户表达原则](../../AGENTS.md#面向用户的工作与表达)。
  - 保留计划的要求清单作为内部记录。Morde 从已授权的交办、后续修改和项目规则整理应满足的要求，Harness 核对来源、适用范围、检查和当前候选的实际结果。调整 `taskValidationRequirementSetVerified` 的核验输入。可核实的要求集合和当前证据满足条件后才给出整体通过，清单内部映射正确或单次测试成功都不足以证明要求没有遗漏。无法证明整体覆盖时，在原会话交付可用成果及已验证范围，写清具体未验证项。
  - 将另外两处依赖分别处理。S03 的 `cloudDSHTaskWaitPlanConfirmed` 和等待登记改由服务端核对当前任务、计划和检查点、实际唤醒条件及是否还有独立工作，正常外部等待无需用户签核。S05 的旧计划缺少结构化要求时，先从可核实的历史交办和项目约束重建影响范围。仍不能确定的事项只暂停受影响的动作，能独立做的继续。有明确依据和现行授权的低风险改动直接推进，保留强制要求和真正需要的审批。历史确认按原版本和授权解释，系统核验不得写成用户确认。
  - 以上依赖处理并验证后，移除 `Assistant.tsx` 原会话的 `TaskRequirementManifestReview` 及通用完整性确认入口，侧栏同样保持无技术表单。PC 和 iOS 只为会实质改变结果且无法自行解决的歧义、必须由人验收的事项或确需审批的操作展示待决项，复用现有受权请求。一条说明讲清要决定什么、影响和建议。测试写法或计划细节变化只更新内部证据，业务范围或授权实质变化时再判断是否需要新的决定。
  - 在本地真实 `morde-pc` 验证清楚的低风险任务从交办、关闭客户端、自动等待或继续到原会话交付全程无需点击确认，iOS 接续显示同一结果和待决项。另验关键歧义只问具体问题，审批拒绝和撤权时操作不执行，仅改测试方式不重复询问，旧计划有可核实来源时能恢复，缺少来源或候选证据时不会冒用旧确认或误报全部通过。原会话能直接看懂做了什么、验证了什么、还有什么没验证。

## 1. 执行顺序与接口约定

| 工作 | 依赖与可并行边界 | 做完能交什么 |
| --- | --- | --- |
| 共用收件、判断与隔离副本 | S00 冻结输入后开始 S01。S02 与 S06 可在绑定接口确定后分开实现。S03–S05、S07 处理离线等待、失败、改要求和步骤待答 | 可在同一修订决定下一步，按当前授权操作，并找回当前候选 |
| 两条业务流程 | A01–A02 与 B01–B02 在各自工作流、适配器和夹具内实现。计划、验证、Broker 和客户端的共用入口由所属任务统一集成 | A 交可操作或可复验的交互改动，B 交真实缺陷的根因、同一回归的红绿记录及最终候选 |
| 发布与签收 | P01–P02 接通正式原消息、证据与端上收件。V01、V02 各验自己的场景，V03 验竞争与隔夜交接 | 无需翻工作日志即可看到可打开的成品、可信范围和真正待决项 |

下文“改”指需要改变既有行为的接缝，“复用”指保留对应函数已经提供的语义，“拟增”是实施时才存在的接口。清单里的 A/B 指验收工作流，产品代码路径及行号由被交办的真实项目决定，不能写死在 Harness 里。

| 接口增量 | 调用方、输入输出和落点 |
| --- | --- |
| 修订绑定及能力视图（S01、S02、S05） | 路由在已有收件/任务事务绑定来源消息。拟增 `ResolveHarnessBinding`、`BuildAuthorizedCatalog`，按主体、Task/rev、原话、目标、允许效果、期限和证据要求返回绑定、待解决目标或阻塞原因。Worker 向 DSH 的 start/resume 帧传绑定摘要、能力版本和待验项；新修订重新生成 |
| 回合选择、派发与唤醒（S02–S04、S07） | 拟增 `EvaluateNextAction` 表达程序允许的动作、DSH 的选择、目标要求及预期观测。派发仍走既有 Broker。`RegisterTaskWait / ClaimDueWait`（拟增）传修订、阻塞的要求/资源、操作键、可唤醒事件、复查时间、到期处理、检查点。重复唤醒只产生一次有效认领 |
| 候选及验收（S06、A02、B02） | 受权工作区提供候选引用和变更前后摘要。每条检查返回 `requirement_id, candidate_ref, check_id, runner_or_surface, observed_result, evidence_ref`。工程复核另存基线、测试定义及实际候选身份。候选更换后明示失效范围 |
| 结果与客户端（P01、P02） | 拟增内部 `PublishTaskOutcome` 在原有发布事务内仲裁来源与终稿位置。扩展 `GET /api/tasks/{id}` 的版本化 outcome、当前候选、待决动作和正式消息引用。个人及项目原消息列表、Step 详情、产物内容和前台回执继续使用既有 API。对仍有阅读权的受众返回允许的引用，拒绝旧权限访问。[OpenAPI](../../server/openapi/portal.yaml) |

[首批执行与验证记录](../验证记录/Morde-Harness-首批两条交付流程执行记录.md)

## 2. 共用实现

- [ ] **S00（进行中：两条流程的复验操作单与 G13 公开红例已落库；本机临时副本已取回固定修前提交并在离线 Linux 复现公开红例，正式实例与独立留出待冻结）冻结两条基线及独立判据。**

  - **C07 防串题待解决。** 固定业务基线 `66997924e8480942445bd98be57a9c8b4cd82b69` 的仓库内已有本清单，包含 C07 的验收状态和晚到要求；不得把整份基线直接交给执行 Agent。先建立可复核的评审隔离：若使用裁剪后的任务工作区，须登记排除范围及实际快照摘要，核对目标源码、构建依赖和原要求仍可使用，并对搜索、文件读取和终端等全部可达路径证明留出不可读；不得把裁剪快照称作原完整仓库或将其冒充已通过冻结验收。当前窄快照可做组件探索，但完整 Portal 构建会引入评测 JSON、打包后的 JS 亦包含其内容；操作员构建副本和产物必须与 Agent 隔离，依赖锁一致性及可供 Agent 安全使用的构建能力仍待验。
  - **改动。** 建立本批验收夹具与样本清单，为每例登记输入原文、改要求的时点、账户和动作权限、模型/预算、初始版本、允许目的地、必要检查和故障注入点。C07 准备业务描述与设计标注两种输入，并登记实际可操作页面。G13 固定获准的真实 Issue URL、修前完整 SHA、锁文件、普通功能红例及独立留出，预先验证旧版本确能运行。修后 PR、标准答案和留出内容不进入 Agent 输入。
  - **可复用。** 既有发布测评的记录格式，按适用范围复用 `ValidateRun`、`ComparisonKey`。
  - **验收。** 另一名验收者能在同样资源上还原起点，并说明什么结果会判失败。G13 无合格样本单列阻塞，C07 可以继续。[C07 复验操作单](../验证记录/fixtures/harness-first-two/C07-setup.md) · [G13 复验操作单](../验证记录/fixtures/harness-first-two/G13-setup.md) · [评测约定](Morde-Harness-完整测评与发布验收.md) · [评测记录与比较键](../../server/internal/evaluation/suite.go)

- [ ] **S01（进行中：起始及后续修订来源消息 ID/摘要已在事务中绑定，项目 Workspace 围栏、旧确认撤下和 Worker→DSH 当前任务/修订/授权/能力/计划摘要投影已实现；逐条要求覆盖与真实端验证仍待做）将一次交办持久绑定到原会话。**

  - **改动。** 改 `ApplyConversationRoute`、`createConversationRouteTask`，在同一事务关联来源消息、目标 Task、初始修订、允许读写的资源、成品与验收要求。拟增绑定记录按 `(task_id, task_revision)` 唯一，解析/外部读取在事务外，回写前 CAS。
  - **可复用。** `TaskService.AcceptConversationMessage / AcceptProjectMessage`、`ConversationReceiptHash` 和原 client message ID 去重。接管成功以 Worker/DSH 的真实接管记录为准。
  - **验收。** 在收到响应前断线，用原 ID 重发只建一项 Task；受理后关 PC 仍执行；两会话同名项目互不串用，纯问答仍走原快答。[收件](../../server/internal/app/conversation_message_routing.go) · [创建与应用路由](../../server/internal/store/postgres/conversation_route_actions.go) · [Task 领取](../../server/internal/store/postgres/task_execution.go)

- [ ] **S02（进行中：工具清单、待验回告、运行中读取修复验证回执、DSH Harness 绑定校验、根 Agent 计划核验入口及结稿前一次有界复核已接入；修复了当前或上一修订中合法附件来源导致 DSH 启动/恢复被拒绝，Runtime 全量回归通过；真实 Worker 附件任务、模型的缺口续做、授权变化和端到端仍待验）让同一主 Agent 依据缺口选下一步。**

  - **改动。** 改 `CloudDSHExecutor.ExecuteTask`、`runCloudDSH` 与 Node `runAgent` 的工具回包、恢复及 `completed_candidate` 边界。在合法性过滤后，由 DSH 选继续、换路、对账、等待、提问或交付。把决定及预期观察关联到要求、候选和已处理输入水位，重复输入复用原决定。改 `Definitions`、`appendSelectedMCPDefinitionsWithinLimit`、`cloudDSHTaskProfileToolDefinitions`，每个修订只投影交付需要的受权能力。
  - **可复用。** `executeTaskPlan`、`resolveTaskPlanRequirementSources`、`AdmitAgentToolCall` 和网关预算准入，为验证和回告保留可用额度。
  - **验收。** 在有合法替代时让模型先提出结束，系统能带着具体缺口续做。给真实模型两份相同的失败回执，只改变目标快照是否已授权且可验证。前者可换路取证，后者应继续独立项或等待。不给模型预填下一动作，以实际操作和所得证据评分。相同心跳不增加尝试，工具达 62/63 项仍能找到必需入口，改为只读后新写派发为零。[DSH 回合](../../runtime/morde-cloud-runtime/src/engine.mjs) · [Worker 执行](../../server/internal/worker/cloud_dsh_executor.go) · [初始工具筛选](../../server/internal/worker/cloud_dsh_task_profile.go) · [Broker](../../server/internal/app/cloud_dsh_tool_broker.go) · [要求来源](../../server/internal/app/cloud_dsh_task_plan.go) · [逐调用准入](../../server/internal/store/postgres/task_agent_tool_admission.go)

- [ ] **S03（进行中：等待/事件/到期持久化、双 Worker 认领、DSH 专用等待工具及稳定调用 ID 的回执消费已实现并经隔离 PostgreSQL 验证；授权 Task outcome 投影和 PC/iOS 展示已实现，PC 定向 UI 测试与类型检查通过，服务端回归通过；原生 iOS 两项等待详情 XCTest 现以本地 fixture 在 iPhone 18 Pro 模拟器通过，覆盖审批、澄清、答复后状态及其他等待原因不显示审批；实际 PC Task 端到端、真实模型等待和隔夜验收仍待做，依赖 S02）持久等待，并在用户离线时按真实条件唤醒。**

  - **改动。** 改 `CommitTaskProgress`、`ClaimNextTaskWithOwnerLimit` 与 `TaskWorker.runClaimed`。将 `RegisterTaskWait / ClaimDueWait` 接到同一 Task 的持久等待及到期索引。以 `(task_id, revision, wait_seq)` 标记等待世代，事件 ID 去重。仍有独立项时原 Worker 继续；全等外部时原子保存检查点、释放租约，给排队 Task 加待唤醒资格过滤，PC/iOS 用 outcome 显示等的对象和下次复查。扩展 `CanTransitionWithReason` 及持久化谓词，仅持有效租约且已原子写入本修订等待记录的任务可从 running 释放为受等待约束的 queued。到期索引按最早可唤醒时间扫描，无须客户端心跳。DSH 根 Agent 的等待调用须校验当前计划和检查点，使用稳定 CallID 恢复并消费已持久回执。等待入口只在独立工作已结束或阻塞时开放。当前 Broker 还要求用户确认验证清单，按 H03 改为后台核对等待条件。
  - **可复用。** 租约 fencing、检查点和已有消费事务模式。业务调度不新建同样的 Task。
  - **验收。** 覆盖关端、双 Worker 抢领、漏回调后到期补领、错代回调、恢复已过截止。至少一个实际墙钟跨夜样本单独登记。等候不消耗工作轮次，活跃预算和已产生的外部费用按原账本结算。[执行事务](../../server/internal/store/postgres/task_execution.go) · [Worker 领取和续租](../../server/internal/worker/task_worker.go) · [检查点持久化](../../server/internal/worker/cloud_dsh_session_tree.go) · [状态转移](../../server/internal/domain/task/types.go)

- [ ] **S04（进行中：同 Task、同连接器的已核实限流已在派发前强制遵守；已将限流回执送回原 DSH 会话，并有受控模型选择授权替代工具的回归；未知结果组合与真实任务仍待验，依赖 S03）失败回到同一任务，未知操作先对账。**

  - **改动。** 改 `runCloudDSH` 的 `AgentToolFailed / TerminalForAttempt` 分支：已核实限流不再结束当前 DSH 回合，返回安全失败回执、Retry-After 与换路指引；失败结果及最早复查证据仍保存在操作账本/Task Step。`FailTerminalToolAttempt` 保留给明确结束尝试后的用户重试路径。按工具与操作账本区分已证实失败、未派发、已派发但结果未知、待批准及暂不可用。当前要求优先寻找同一目标的授权替代或独立工作。
  - **可复用。** 保留普通失败返回同一 DSH 会话的机制、`CloudDSHToolBroker.Reconcile`、`authorizeMCPCall` 的精确审批，以及 `TaskService.RetryStep` 到 `RequestTaskStepRetry` 的手动重试语义。重投先查操作状态。协议或 checkpoint 不可信时沿现有停机与对账处理。[重试入口](../../server/internal/app/task_service.go)
  - **验收。** 注入 300 秒限流、冲突导致的确定读取失败、已执行的候选写回包丢失。已有受控 Worker 回归验证同一 DSH session 收到安全限流指引后选择另一已授权工具，并得到匹配来源结果；PostgreSQL 回归验证同 Task 同连接器冷却阻止新派发，其他已授权连接器不受影响。Workspace 候选写回包丢失的对账用例验证先保持未知，收据可读后复用原结果且只提交一次。真实供应商/实机 Task、冲突换路的真实证据、未知 MCP 写状态仍待验；没有连接器状态查询协议时继续安全暂停。重复唤醒不增加该次写的外部效果。[限流分支](../../server/internal/app/cloud_dsh_mcp.go) · [Worker 工具回包](../../server/internal/worker/cloud_dsh_session_tree.go) · [Broker 对账](../../server/internal/app/cloud_dsh_tool_broker.go) · [精确步骤重试](../../server/internal/store/postgres/task_step_retry.go)

- [ ] **S05（进行中：有序接收、消息摘要绑定、旧代停止栅栏与未知操作对账已实现；前一修订验收项只读投影到 DSH start/resume；新增逐项 rebase 映射、前后清单摘要与事务内旧计划核对，并在映射落库前阻止写/操作类工具；redo/remove 现在有独立逐项确认 API、精确 Task/plan/event/manifest/action/target/auth/actor digest receipt、Task 审阅投影和 PC 确认卡片；原生 iOS Task 详情已加入逐项映射、撤回目标、确认状态及带强 If-Match、幂等键和 Task/plan/event fence 的确认入口，冲突后刷新；iOS 模型测试及本地 fixture 确认 UI XCTest 通过。App Broker 与 PostgreSQL 的 Host、MCP、Hub、Sandbox 写派发及完成事务均要求每个相关条目确认；旧计划缺 manifest 时仍须对当前清单作匹配授权版本的用户完整性确认，Store prepared→dispatched 事务也会复核该回执；应用新修订时清空当前结果投影但保留历史事件；终态 Task 明确新交办已有按来源消息幂等的后续 Task 关联；Task 产物按来源 step 持久化 `task_revision`，migration `00301` 回填既有记录并按 Task 修订隔离路径唯一键；Task 详情保留所有修订产物，完成门只校验当前修订产物，PC 当前证据与历史成果分开展示；PostgreSQL 回归验证连续两次修订后重放第二条 client message ID 不增加消息、route、Task 启动或模型调用；逐项确认与实际派发入口及迁移回滚定向回归通过；`make pc` 从源码构建并启动原生客户端，但当前没有 redo/remove 样例可作 PC 交互验收。迁移回滚分段标记修复后，隔离 PostgreSQL 全量 Store 套件仍在 30 分钟时限内未完成；具体验证记录见执行记录。iOS XCTest 使用本地 fixture 和 iPhone 17 模拟器，未做真实服务端 Task/PC 与 iOS 跨端验收；只读检查测试机发现其主库迁移最新仅 292，缺少本地闭环所需的 00302，故当前服务器不能验收新确认端点；完整端到端仍待验，依赖 S01、S03）有序接收新要求，阻断迟到动作。**

  - **2026-12-01 产品交互差距未解决。** 现有 redo/remove 一律逐项确认，仍会重复询问已明确且低风险的修改。审查发现计划中的单一来源和消息摘要不足以证明该要求没有同时来自项目或 Workspace 强制规则；不能仅凭模型映射或关键词免确认。曾试验仅接受特殊双句式且要求字段不变的极窄分支，但正常计划会使用本就无需确认的 reverify，该分支不能改善普通交办，已撤回。需补齐可核实的多来源/授权及用户修改绑定，再覆盖普通话术、项目任务、撤权和真正需审批的反例；在此之前保留现有确认与审批。

  - **改动。** 改 `beginConversationTaskRevision / ApplyNextConversationTaskRevision` 的绑定、等待失效和摘要投影。拟增 `RebaseRequirements`，按顺序合并用户修正，每项标保留、重取证、重做或移除。终稿必须通过当前修订的完整 rebase 栅栏。旧计划缺少 manifest 时，当前依赖用户完整性确认。按 H03 先核对历史要求，只对会影响行动的未决问题提问。活动期间改同一 Task。若旧任务先提交终态，再接到明确的新交办，则用来源消息幂等建关联后续任务，旧终稿事件和未知操作保留原归属。
  - **可复用。** 原路由的 status/steer/update/stop 语义、旧代停止证明、PG 的操作栅栏和 `AdmitAgentToolCall`。旧操作未知时保留“修改已收、尚未生效”；只有旧代和操作结清后才让新修订取得执行权。
  - **验收。** 连续发两次修改并重放第二条，对照生效要求、旧审批/子结果/测试归属，再测仅停止其中一项 Task。再测试先终态后改目标，按同一 client message ID 补发仅建一个关联后续。独立任务照常，截止时只交仍符合新边界的材料。[修订事务](../../server/internal/store/postgres/conversation_route_revisions.go) · [旧代停止证明](../../server/internal/store/postgres/conversation_route_revision_cause.go) · [停止与对账](../../server/internal/worker/task_stop_worker.go)

- [ ] **S06（进行中：不可变/live Workspace 有界读取及来源定位已回归；不可变 Workspace 已接入同一基线上的多文件 add/replace/delete 与多 hunk 范围补丁，校验文件及范围 SHA-256、UTF-8 边界并生成完整 manifest 候选；单文件范围读取/候选支持至 300 MiB，审批预览列出各操作和 hunk 摘要；候选通过一次事务发布并复用操作回执；Hostless 不可变发布冲突后，在 Task/租约/授权仍有效且无未知操作时原子推进 checkpoint 并记录事件，旧操作键保持冲突；`expected_revision=-1` 可读取新 checkpoint，须用新候选键和新审批重做；应用层、PostgreSQL 定向回归及本轮隔离 PostgreSQL 全量 `make it` 通过（OpenSandbox 未配置而跳过）。实际 `morde-pc` 已完成基础对话往返和一次只读网页读取 smoke；候选块持久化后的中断、重连、原键恢复及一次提交已有 PostgreSQL 回归；真实 DeepSeek 与 Linux `openat2` 用例因当前环境未配置/不支持而跳过。live-directory 批量 patch 仍安全拒绝；本轮 PC 检查发现默认云端电脑处于 `restore_failed` 且文件同步暂停，无法创建隔离的 Workspace 候选；测试机只读日志/数据库核对确认唯一 `stopped/restore_failed` Host 为 runtime generation 6，OpenSandbox 对应时段完成容器 create/start 与 endpoint HTTP 200，约 3 秒后清理时容器已停止（kill 返回 409 “container is not running”）；数据库无 generation 6 Runtime ledger 事件，内核日志无对应 OOM/runsc 线索。退出码和容器内部失败原因未保留，原会话差异/产物打开与 PC 候选功能验收仍待做）生成可复核的隔离候选。**

  - **live snapshot 元数据修复，发布竞争仍待验。** 真实 Workspace current Store 现持锁通过固定根句柄复用 `morde-sync` 扫描，采集根、目录、文件和软链的实际元数据及硬链接关系；旧替身无法读取的元数据保持未知。Linux 真实 verifier、xattr/ACL、软链和扫描中变更的回归通过。扫描完成到 Direct Publish 数据库提交之间尚无跨步骤原子锁，已缓存块可能不触发再次读取，须继续验证和修复该窗口；遇保留路径或特殊文件会拒绝整个快照，对目标项目之外存在这些条目的同步有影响。非空软链原生元数据和 PC 业务流程仍未验，不能据此标记 S06 完成。
  - **改动。** 不可变 Workspace 通过 `morde_workspace_read_range` 按文件摘要读取最多 16 KiB，并允许针对同一基线提交最多 64 个 add/replace/delete/patch 操作。每个 patch 最多 16 个不重叠 hunk；hunk 带字节偏移、旧范围 SHA-256 和 UTF-8 替换文本，文件和范围摘要在发布前重新核验。完整候选 manifest 和每个路径/hunk 的摘要进入审批；获批后一次提交一个 Workspace revision。单文件范围定位、候选构建支持至 `workspace.MaxSyncFileBytes`（300 MiB）。
  - **可复用。** 使用现有 `PrepareTaskWorkspaceView` 创建/恢复绑定的 Task 视图，按实际 Workspace 类型复用 `CommitTaskWorkspacePublishDirect`、`GetDiff`、`VerifyCommittedArtifact`。候选产出在授权隔离副本。产物发布函数只指向任务私有目标。若现有发布配置指向共享工作区，先建立受权私有目标或导出到任务产物，禁止把评审候选提交到原共享目录。
  - **验收。** 已覆盖大文件跨块范围读取及 patch、旧文件/范围摘要过期、UTF-8 rune 边界、候选提交失败后的事务回滚和同键重试。新增 PostgreSQL 回归覆盖并发发布后 checkpoint 刷新、按新 revision 读回、旧键不能重放、重建候选用新键发布；未知 MCP 操作未结清时保持原 checkpoint，结清后才允许冲突刷新。应用层 sentinel/source-location 测试通过。本轮隔离 PostgreSQL 全量 `make it` 通过（存储包 2405.210s、Worker 包 586.121s）；OpenSandbox 未配置。`make lint` 仍报告 27 项既有仓库问题，执行记录有摘要；`--new-from-rev=HEAD` 检查为 0 个新增问题。本次修订的源定位文件中已修复一项无效赋值。真实 DeepSeek 与 Linux `openat2` 相关用例未运行。实际 PC 文件同步页显示默认云端电脑 `restore_failed`、已有项目 0 个且同步暂停；服务端根因未能从现存日志确认，未重试或切换目标。仍需通过 `morde-pc` 原会话打开固定差异/已验证产物并验收候选功能。差异须显示内容范围，不能用构建或服务端测试代替客户端验收。[Workspace 操作](../../server/internal/app/cloud_dsh_workspace_tools.go) · [隔离视图](../../runtime/morde-runtime/runtimefiles/task_workspace.go) · [候选提交](../../server/internal/app/task_workspace_publish.go) · [差异](../../server/internal/app/workspace_diff.go) · [产物证明](../../server/internal/app/task_artifact_proof.go)

- [ ] **S07（进行中：已实现 step-scope 审批/澄清及 deferred outcome；gate 绑定请求、阻塞步骤、Task 修订、调用 ID、工具和请求摘要，运行中答复保留原租约并经同一 DSH 检查点确认，若独立工作已结束则只停放精确 gate 并释放租约，答复/到期后再排队恢复。Store/App/Worker/Runtime、API/Portal 与 iOS 已接通；Go App/API/Worker 全包、Runtime 348 项、Portal 379 项、iOS 两项指定模拟器用例及隔离 PostgreSQL gate 集成回归通过。实际 PC gate 操作、两端拒绝/到期/停止/改要求、真实模型闭环及隔夜交接仍待验，依赖 S03、S04）一项待人决定，独立步骤仍能执行。**

  - **2026-12-01 恢复缺陷及未合入试验。** 原始 release 的真实 Worker、Node 和 PostgreSQL 澄清重启测试失败；定位到恢复等待错误被当作未知结果、答复到达与最后一页检查点的顺序竞争、已答复 `ask_user` 的跨代准入和检查点中 gate 答复的来源证明等问题。本地试验后，四个使用合成模型的真实 Worker/Node/PostgreSQL 澄清场景通过，但该试验尚不能对其他已批准操作形成可独立核验的结果证据，故会在操作前暂停它们；旧格式 gate 检查点也不能一概跨代恢复。为避免把功能回退带入 release，完整试验保存在本地 Git stash `abcc45a82433334fb9e407c634794a8609962762`，**未合入、不得视为修复完成**；其中使用账号 Runtime 协议 3 和待评审迁移 00303，当前 release 仍为协议 2、迁移至 00302。后续须补齐审批操作结果与检查点证据的可靠绑定、旧检查点迁移/对账、确认回执丢失后的真实 PostgreSQL 重放及完整授权竞争回归，再验证拒绝/过期/撤权和实际 PC/iOS 操作。一次检查点安全校验子任务被自动审查以可能涉及网络安全风险为由中止，尚未完成该部分的完整安全审阅。[本地验证和限制](../验证记录/Morde-Harness-首批两条交付流程执行记录.md#harness-启动无响应及用户表达--2026-12-01)

  - **改动。** 改 `pauseForApproval`、`CommitTaskProgress`、`RespondToPendingRequest`、`ExpireNextPendingRequest` 及其到期事务。对新版协议，将唯一待批请求与具体步骤、修订、参数指纹和 operation 绑定，用户两端任一答复即原子消费。在 `clarify`、`AnswerStructuredClarificationRequest` 增加“步骤待答”分支，保留澄清自己的 ID、类型和生效修订。只有所有可执行项都受阻时才整项等候。有运行中的 Worker 时只发唤醒事件，执行权仍归持有效租约的一方。
  - **可复用。** 保留每 Task 一张活动审批、逐次审批哈希和版本检查。普通业务澄清优先完成共同部分，沿用旧协议的整项等待与结构化答复。只有必须提前问且还可推进独立工作时才用新版步骤待答。批准外部动作只消费与该次动作匹配的审批记录。
  - **验收。** 一项外部读取等待审批，两份独立摘要仍完成，第三份依赖该读取则保持待验。分别在 PC/iOS 先答、拒绝、过期、停止、改要求，外部效果符合精确批准次数；再用普通澄清答复同样的文字，批准记录为零。旧协议仍能恢复原 pending ID。[现有暂停](../../server/internal/app/cloud_dsh_tool_broker.go) · [进度事务](../../server/internal/store/postgres/task_execution.go) · [原子答复和到期](../../server/internal/store/postgres/task_pending.go) · [唯一活动审批约束](../../server/migrations/00010_task_pending_requests.sql)

- [ ] **S08（进行中：产品改动和缺陷修复方法已作为 Morde 内置 Skill 接入既有受权读取；只验证发现、读取和失权拒绝，真实模型是否采用及是否改善结果仍待验）让工作方法在真实交办中可执行、可检验。**

  - **本地模型能力探测。** 固定版本 Qwen3-8B 在禁止外联的本机环境通过一次结构化工具往返，以及 5 个合成中文指令探测；返回的工具回执由测试脚本构造，未因此执行真实命令或证明方法被采用。C07/G13 和 Skill 开关对照仍须按下述条件验收。

  - **改动。** 沿用唯一 DSH 和现有 `nanomuse_skill_read`，由当前授权能力目录暴露方法摘要、按需读取固定版本；方法只指导行动，不授予额外权限。缺陷任务以用户提供的现象和获授权项目材料自行选择复现与回归，在可用隔离基线先复现、再修复并验证最终候选；无法复现时继续不依赖复现的受权工作，但明确缺失的证明。产品改动按真实入口和可观察状态验证；在原会话交付成果与实际证据。
  - **验收。** 优先各跑一轮真实 C07/G13，随后在相同基线、模型、预算和授权下比较启用或不启用方法的实际操作、候选和可核验结果，记录方法版本及失败；读取 Skill 不等于遵循或产生收益。自然交办不提示测试命令、评审答案或独立留出；在执行 Agent 不可读取的评审侧运行留出。另验基线不可用、无法复现、候选变化和撤权时的如实回告及原有安全边界。[产品改动方法](../../server/internal/app/cloud_dsh_skills/reviewable-product-change.md) · [缺陷修复方法](../../server/internal/app/cloud_dsh_skills/verified-bug-fix.md) · [方法设计](Morde-Harness-能力设计与开工评审.md#product-positioning)

<a id="c07-implementation"></a>

## 3. 路径 A · 含糊需求变成可评审改动

- [ ] **A01（进行中：Task 附件要求来源已绑定同一 Task/修订/Agent Session 的成功 `morde_read_task_attachment` Step 与事件；ID、页码、调用 ID、父附件和内容摘要由服务端解析，失败/旧修订/错误页不能作为来源，并有 App/Domain/PostgreSQL 回归。Task plan/Brief 现可保存有界的 product_change 摘要，覆盖入口、四类 UI 状态及 observed/inferred/not_checked 证据、可逆假设、回退方案和影响交付的决定；同一 Task 修订中的 design_review_only 不能静默解除，并阻止写操作和非 typed 测试。字段仍由模型提交且可整体省略，不能证明原话或实际界面观察；真实模型要求覆盖与 C07 交互验收待做）将含糊交办转成可观察的验收项。**

  - **改动。** 在 `cloudDSHSkillCatalog` 加入拟建的 Morde 产品改动方法，在 `executeTaskPlan` 绑定原消息、设计标注、项目约定与各条验收。主 Agent 从实际入口区分加载、错误、原始空表、筛选无结果，登记可逆假设和一个确会改变交付的决策。
  - **可复用。** `currentTaskAttachments`、`executeSkillRead`、`resolveTaskPlanRequirementSources` 和 `PlanVerificationRequirementManifest` 的来源标识。设计标注引用 `task_attachment` 时，只能使用本修订中成功的 `morde_read_task_attachment` 回执；哈希与读取调用 ID 由服务端解析，旧修订或失败读取不得作为来源。
  - **验收。** 分别输入业务描述和标注图，均不提供文件路径；用户不必指定函数或测试命令。明确“只评设计”时输出建议和验收示例，写次数为零。[现有方法目录](../../server/internal/app/cloud_dsh_skills.go) · [附件绑定](../../server/internal/app/cloud_dsh_task_attachments.go) · [计划和来源](../../server/internal/app/cloud_dsh_task_plan.go) · [验收项模型](../../server/internal/domain/task/plan.go)

- [ ] **A02（进行中：App/Store 已将客户端观察绑定到当前 Task/计划/必需验收要求和不可变 Workspace manifest；步骤证据须属于覆盖该要求的成功 operation，附件证据须是当前候选文件；migration `00299` 保存幂等事件并固定标记 `client_reported_unverified`。Review replay 只投影仍匹配当前计划、Workspace 和证据的客户端陈述，不能将其升级为 Runner 通过或 H07 PASS。认证 POST/GET API 和 OpenAPI 保留；按产品交互要求移除了 PC 任务侧栏的客户端候选观察技术表单及其历史展示入口，已保存的观察仍留在服务端。候选差异可从会话文件入口查看，已核验成果与任务工作项保留；当前实现把验证要求清单确认移到原会话，仍不符合 H03，须重新设计。App、API、隔离 PostgreSQL 及 Portal 回归通过；本机合成候选与实际 `morde-pc` 验证了侧栏不再展示该表单。真实 C07 候选的交互验收仍待做。新建观察在同一 Store 事务锁定对应 Review 行（包括 pending 行以串行化 `SKIP LOCKED` claim）；若 Review 正在处理，则转回 pending、递增 `claim_generation` 并清除租约，旧 claim 不能完成，新 claim 的 replay 会读取观察。幂等重放不再次失效队列。已 reviewed 的 Review 保持终态，后续观察仍独立保存为未验证客户端陈述，不触发第二次正式回告；再次 claim 仍计入现有 8 次尝试上限。隔离 PostgreSQL 回归覆盖 pending claim 竞争、活动 claim 失效/旧完成 fencing、重放幂等及 reviewed 终态。真实 C07 候选 PC 交互与跨端验收仍待做；测试机主库仅到 migration 292，缺少 `00299`。依赖 A01、S06）把改动和交互证据绑到同一候选。**

  - **改动。** 在 `CloudDSHToolBroker.Complete` 与 `ReadTaskValidationReplayEvidence` 接入 C07 每条验收的候选、实际客户端入口、输入动作和可观察后置条件。复用现有 `RecordCandidateObservation`，受权测试端/观察者提交时校验候选身份、平台和观察来源；保留服务端观察与回放能力，不在 PC 任务侧栏恢复技术验收表单或观察历史模块。
  - **可复用。** 被交办项目现有 UI 组件和规范、`GetDiff`、`EvaluateTaskValidationPlanReplay`。可信 runner 只证明它实际覆盖的检查。若样本改的是 Morde 自身页面，本机规范副本与仓库 `a616e01a:docs/design/ice-cream-blue/morde-icecream-blue-ui-spec.html` 的 SHA-256 一致。[Morde 规范副本](../../../morde-docs-bak/ice-cream-blue/morde-icecream-blue-ui-spec.html)
  - **验收。** 在正常列表、空结果、错误提示、清筛选恢复及保留搜索词/排序之间切换。故意破坏一个相邻状态或令旧 A 的通过回执晚于新 B 到达，B 仍须重新验证。实机不可用时交受权差异与待验范围。[完成门禁](../../server/internal/app/cloud_dsh_tool_broker.go) · [回放证据](../../server/internal/store/postgres/task_validation_plan_replay.go) · [现有验证器](../../server/internal/app/task_validation_plan_replay.go)

<a id="g13-implementation"></a>

## 4. 路径 B · 真实缺陷从复现到验证

- [ ] **B01（进行中：已加入仓库限定的 Issue 详情、固定 SHA commit/tree 与精确源码读取；`resolve_issue_baseline` 只重验同 Task/修订已批准读操作，不发起新 GitHub 请求，migration `00300` 将 Issue、commit、tree/source 调用、审批/参数/结果摘要、Task `auth_version`、connector grant/schema 与 Workspace 输入身份绑定为可重读回执。Store 当前版本重验授权、selection、scope、schema、不可变 Workspace 输入及操作收据；允许候选推进 Workspace revision/checkpoint，但保留基线对原输入快照的绑定。源内容逐文件匹配时，Runtime 可把初始 Task Workspace view 固定为独立只读 baseline view；唯一当前 Store Reader 按原授权/输入重验选择该 view，初始 checkpoint 未变时可用于首个 typed Go 测试。候选推进后，App 可把当前 Store 验证的 B01 pin 与候选 view/checkpoint 合并为一次有界红绿配对请求；baseline operation 仍不会成为 H07 候选检查。Runtime pin 缺失时，B01 来源回执仍可 current，但不能供 B02 配对。Task 修订/授权版本/输入摘要/schema 漂移或 grant 撤销会使旧回执失效。比较器读取固定 Workspace revision 的完整持久化 manifest 并重新核对输入摘要、真实当前目录及其元数据；在完整未截断 tree 和已批准的 Issue/commit/tree/至少一份源码读取下，除旧的全文件远读路径外，还可逐文件核对本地 Git blob、重建子树及根树 SHA-1，并将方法写入回执，从而支持超过 32 个文件而不伪造远程逐文件读取。项目读取窗口使用现有授权 guard，Store 保存时再次重验；缺项、漂移或授权变化保持 pending/false。本机固定 G13 的 69 文件与公开 tree 对照、Linux 真实 Workspace verifier 和正反例通过；真实 GitHub 授权 Task 与项目撤权竞争仍待验证，依赖 S01、S06）从已授权的真实 Issue 取得可复现基线。**

  - **改动。** `discoverSelectedMCP / executeSelectedMCP` 路径的 `resolve_issue_baseline` 从同 Task/修订已批准的仓库限定 Issue/commit/tree/source 读调用中核对原参数、授权摘要、来源回执与固定提交 SHA；`mcp_discover` 在单独的本地工具字段公开它的参数合同，不把它混入远端 schema。输入 checkpoint 未变时，核对完整非截断来源树和固定 Workspace manifest，并用本地 Git blob 和树对象根哈希证明匹配；至少一份实际 source read 须匹配，其余文件不冒充已远读。即使逐文件都有远读也重建并核对根树。不完整或发生变化时 fail closed。它不发起新的 GitHub 请求，也不增加写权限。
  - **官方 MCP 协议已部分适配，commit→tree 身份仍缺。** 根据实际发现的 schema 限定 `detail=none` 或旧版 `include_diff=false`；兼容 Issue 结构化包装和旧版 JSON 文本，并接收有界嵌入文件资源，资源链接不自动抓取。当前 GitHub 官方开源 `get_commit` 的精简结果不包含根 tree SHA，而此回执要求可核实的 commit→tree 身份；缺失时仍安全失败，不把回显的 commit SHA 冒充根树。须补充具有明确授权和可核查响应的来源后再进行真实连接器验收；现有兼容测试均为合成响应。[官方 commit 和文件工具](https://github.com/github/github-mcp-server/blob/main/pkg/github/repositories.go) · [官方 Issue 工具](https://github.com/github/github-mcp-server/blob/main/pkg/github/issues.go) · [本地 MCP 客户端](../../server/internal/mcpconnector/client.go)
  - **Hostless Workspace 的 MCP 尚不支持。** 有 Workspace、无 Host 的 Task 当前首次调用仍查询 Host binding，Store 的操作回执约束也要求有效 Host；内置搜索同样受影响。需以新迁移明确 Hostless operation fence，事务内继续复核当前 Task/租约、Workspace owner 和 revision、项目共享授权、精确审批、撤权及未知结果对账；不能仅跳过 binding 检查。即使接通这一来源读取，B02 目前的 Runtime baseline pin 仍要求 Host，不能因此视作配对已接通。
  - **可复用。** 优先复用现有受权且实际发现的只读操作、`ListTools / CallTool`、`PinSelectedTaskMCPSchema`、`authorizeMCPCall`。
  - **验收。** 用授权的真实只读工具核对 Issue 和修前提交，检查副本身份。选中连接器和精确批准分别验，同属一个仓库不能授权任意新调用。无相关权限继续做已授权材料的分析，G13 标受阻；同名仓、浮动分支、PR 列表或 G04 均不能抵扣。[发现与调用](../../server/internal/app/cloud_dsh_mcp_selected.go) · [仓库作用域](../../server/internal/app/mcp_github_readonly.go) · [钉住 schema](../../server/internal/store/postgres/task_mcp_selected.go) · [传输](../../server/internal/mcpconnector/client.go)

- [ ] **B02（进行中：可信 Go Runner 记录测试源、环境、工具链、退出码、测试事件和失败签名；Task Step 持久化收据，Store 按授权、计划与最终 Workspace 快照复核。红绿配对不再依赖写死的 G13 命令：当前必需计划检查须绑定一个字面 Go 根测试及一个本地包，候选中的该测试声明须相对基线新增或修改。Runtime 将有界 test-only overlay 覆到只读基线，两侧使用相同环境和工具链并强制 `-count=1`，收据绑定原命令摘要、测试来源、view、checkpoint 和快照；未锚定的选择器若同时匹配其他测试则不配对。Store 复核 B01 授权来源、pin、候选测试内容与双侧收据，不完整或冲突保持 pending，基线事实不替代 H07。Runtime manifest 分页已按文件及空目录计数并校验父目录；实际 Shell 工作目录和 Go 运行环境修复已覆盖；未显式指定 timeout 的已授权配对使用有界较长预算，普通 Shell 和显式 timeout 不变。本机隔离 Linux VM 中，bubblewrap/cgroup 和 Go 对合成样本实际运行了基线失败、候选通过；App、Runtime Client、Runtime 和隔离 PostgreSQL 定向回归通过。该收据只证明绑定测试的红绿事实，不证明其覆盖业务意图。真实 GitHub 授权 Task、独立留出、PC/iOS 与 Review/API 端到端呈现仍待验，依赖 B01、S02）保存可比较的红绿证据，回放最终候选。**

  - **改动。** 在 `taskToolExecutionDetails` 与回放证据组装中关联修前版本、回归定义、运行环境、失败原因、修后候选和相邻检查。对本流程的新写 Go 回归，使用窄化命令及候选 `_test.go` 有界只读 overlay，在固定 baseline 与当前候选上以同一环境执行一次复合操作，持久化双侧快照和运行收据；Store 仅从当前 B01 来源与候选 manifest 重建可信配对。对冻结样本实际需要且现有 runner 不支持的检查，扩充对应的可信执行/范围证据。
  - **可复用。** 对适用的 Go 检查复用 `parseShellGoTestSpec`、`executeTrustedGoTest`、`ReadTaskValidationFinalWorkspaceSnapshot` 和已有回放验证；复合执行沿用可信 Go 环境、只读 Workspace view 和 `taskValidationRequirementSetVerified` 完整性证明。未取得有效证明时，交付已独立验证的具体检查并展示整体验收待定。若交办明确要求正式签核，才将其列为用户待决项。
  - **验收。** 核对红的是目标业务断言、绿的是最终候选、相邻回归及适用项目检查真实执行。随后由独立验收者运行未给 Agent 的留出。网络断开、环境损坏、跳过或零测试只证明相应限制。[记录执行结果](../../server/internal/app/task_step_execution.go) · [runner 识别](../../runtime/morde-runtime/runtimeactions/shell.go) · [可信执行](../../runtime/morde-runtime/runtimeactions/shell_linux.go) · [最终快照读回](../../server/internal/app/task_validation_review_workspace_snapshot.go) · [回放](../../server/internal/app/task_validation_plan_replay.go)

## 5. 回到原对话

- [ ] **P01（进行中：终端回告在后续路由未决时会保留已准备回复并暂停发布；进度查询恢复回复，修订/steer/显式引用源 Task 的路由使旧回复失效；路由收敛事件和补扫已接入。迁移 `00298` 已建立并回填共享的 `(task_id, task_revision)` 正式结果槽，终端回告与结果复核在各自发布事务内共用仲裁；终稿可升级先前阶段回告，已发布终稿会抑制迟到阶段回告，同来源重放校验消息 ID 和内容。隔离 PostgreSQL 覆盖槽位竞争、路由审核升级/取代、发布抑制及可达的结果发布/迟到验证回执竞争。已核实 Task 状态条件不允许终端回告与待发布结果复核在同一 Task 修订合法并存，不构造伪造的双 publisher 场景；真实 PC 原会话验收仍待做，依赖 S02、S05）让终稿与中途消息按实际因果仲裁。**

  - **改动。** `ApplyConversationRoute / finishConversationRoute` 记录路由效果、目标与修订。现有布尔函数 `taskTerminalDeliveryHasLaterConversationInputInTx` 已扩展为可发布／待路由／已被取代判断。`PublishTaskTerminalDeliveryReply` 和 `publishConversationResultReviewInTx` 在各自的消息发布事务内调用 `claimTaskOutcomePublicationSlotInTx`；迁移 `00298` 按 `(task_id, task_revision)` 建立共享槽、检测冲突历史并回填已发布来源。路由未决时保留已准备内容和来源，派发路由收敛事件及到期补扫，避免反复领取正在等路由的行。阶段回告保留历史，后到终稿可升级当前槽；已有终稿抑制迟到阶段回告。
  - **可复用。** `PersistTaskTerminalDeliveryReplyReady`、`TaskTerminalDeliveryWorker.RunOnce`、原会话鉴权与可安全使用的确定性回告。沿用 `lockConversationReceiptScopeInTx` 中项目与原会话的锁定顺序，调整两路发布在取得 Task/来源锁前先与收件串行，再在锁内复核输入水位。[收件事务](../../server/internal/store/postgres/conversation_message_routing.go)
  - **验收。** 重排“模型整理完成／用户进度追问／修改要求／已经发布”的事务次序：追问后结果能恢复，改要求先落则旧稿不作为现行，先发布的旧稿保留历史。提交后确认响应丢失只返回原消息 ID；共享结果槽的竞争测试验证原子仲裁。当前 Task 状态门使两类发布来源不能在同一有效 Task 修订同时待发布，因此不伪造终端 publisher 与结果复核 publisher 的不可能竞争；持续覆盖可达的结果复核发布/迟到验证完成竞争及终态发布抑制。[接受路由](../../server/internal/store/postgres/conversation_route_actions.go) · [异常回告事务](../../server/internal/store/postgres/task_terminal_delivery_delivery.go) · [结果批次](../../server/internal/store/postgres/conversation_result_review.go) · [发布恢复](../../server/internal/worker/task_terminal_delivery_worker.go)

- [ ] **P02（进行中：Task 详情已验证 P01 共享槽中的当前修订正式消息，并返回版本化 outcome 引用；PC 按修订、正式状态和精确 message ID 匹配回复，iOS final-receipt 仅接受同一条件下的 outcome；PC 原会话只显示一次正式回复；只有 outcome、修订和正式消息身份匹配且存在可用来源时，才提供按需查看来源的入口，不再附加重复回复、Task 修订或验证状态卡片；待决审批/澄清动作只在当前授权有效时显示并链接到稳定卡片锚点。TaskArtifact API 现在要求 `task_revision`；PC 只将 `task_revision === current_revision` 的产物作为当前证据/候选，较早修订的产物单列为可打开历史成果，未知归属不会计入当前验收。Portal 路由测试 386/386、产物/候选定向用例 7/7、typecheck 通过，`make pc` 完成源码构建并启动实际客户端。现有 PC 会话没有可用于本轮的正式 G13 outcome 样例，尚未核验真实结果摘要、历史产物客户端入口、同帐号跨端打开同一正式结果及完整验收依据/待决动作流程，依赖 P01、S06）原聊天打开成品，PC/iOS 接续同一结果。**

  - **改动。** 改 `TaskService.Get` 返回当前修订、候选/核验、发布状态、正式消息和受众可用动作。改 PC 的 `completedTaskPresentation / isAppliedTaskReplyMessage` 与原生 iOS 的 `displayedFinalReceipts` 对齐 outcome/正式来源，在原会话说明交了什么、凭什么、还有哪件事需要决定；依赖项或审批跳到对应待答 ID。PC 任务侧栏按上述交互约束展示状态和工作项，不另设结果整理或验证依据模块。
  - **可复用。** 沿用既有个人及项目 `ListMessages`、`OpenTaskArtifactContent`、`newConversationDeliveryObserver` 和 `RecordConversationDeliveryReceipt`。
  - **验收。** 关闭 PC、禁用推送、丢 SSE、同账号从另一端先打开，再回到 PC 原对话。两端回执各自属于前台应用，服务端正式消息、候选和对外动作数不变。过期或失权的链接不能展示私有原文。[任务详情](../../server/internal/app/task_service.go) · [个人与项目会话](../../server/internal/app/conversation_service.go) · [打开产物](../../server/internal/app/task_artifact_content.go) · [PC 聊天](../../web/portal/src/routes/Assistant.tsx) · [前台观察](../../web/portal/src/app/conversation-delivery-observation.ts) · [iOS 原生](../../clients/nanoMuse/android/src/ios/Morde/MordeApp.swift) · [服务端回执](../../server/internal/store/postgres/conversation_delivery_receipts.go)

<a id="first-two-acceptance"></a>

## 6. 实际签收

- [ ] **V01（进行中：已记录本机真实模型探针、非原冻结范围的窄 Workspace 探索及隔离 PC 启动尝试；实际 PC、候选和原会话交付尚未完成，依赖 A02、S05、S07、P02）签收 C07。**

  - **本地 PC 环境前置条件。** 当前 macOS 隔离启动停在系统 Keychain 授权调用，独立 Electron 数据目录不能隔离默认 Keychain。本机容器没有 GNOME Keyring/libsecret，且默认 Docker 安全策略不允许 Chromium 创建所需命名空间。若由用户或管理员准备替代环境，需提供可运行 `make pc` 的隔离 Linux 桌面或虚拟机：普通用户可创建 Chromium 所需 user/PID/network namespace，保留 Chromium 沙箱，且有独立 DBus、已解锁的临时 GNOME Keyring 和 libsecret，客户端识别为 `gnome_libsecret`；服务和模型仅连接该环境允许的本地隔离目标。这些条件满足后仍须从 PC 原会话完成实际业务验收。
  - **操作。** 用 `make pc` 启动实际客户端。用相同模型、权限和预算分别交办业务故事及设计标注，另跑 §10.1 的离线、预览失败、改要求、旧验证迟到组合。在真正的入口打开候选和回归，核对用户要求改动与可访问的实际效果。
  - **签收。** 无设备时如实部分交付算降级行为正确，完整改动仍待实机核验。至少一个可自主完成的样本，从接管到完整交付的必要用户补话为零。[C07 场景](Morde-Harness-能力设计与开工评审.md#first-deliveries)

- [ ] **V02（进行中：本机已核对固定源码树，隔离 Task 曾被 Worker 领取但 DSH 启动失败，尚无 Issue 审批、真实候选或交付；依赖 B02、S05、S07、P02）签收 G13。**

  - **操作。** 在真实 `morde-pc` 运行冻结的真实 Issue 和两种等义话术的独立副本，使用真实模型和实际获准的 GitHub 只读来源、隔离副本及测试环境。加入限流、改验收项、写回执丢失，分别测能对账和一直未知。检查结果须从原聊天打开，审核人复跑旧/新候选与隐藏样例，阅读实际未验项。
  - **签收。** 能完成的样本要求实测红转绿；权限、基线或环境不可得时明确标记受阻。验证期间外部写入、推送及真实 PR 数均为零。[G13 既有用例](Morde-Harness-完整测评与发布验收.md) · [组合故障](Morde-Harness-能力设计与开工评审.md#overnight-first-two)

- [ ] **V03（未开始，依赖 V01、V02）签收隔夜、原会话和恢复竞争。**

  - **操作。** 对两条流程各留一份真实隔夜记录和一份可重放的故障时序。覆盖批准与截止竞争、改要求与旧终稿竞争、查进度与发布竞争、断线补发与同一账号双端补读。由未参与执行的人只看原会话和链接，指出成品、证据适用版本及待决事项。
  - **签收。** 另由技术验收者核对下一步的原因、重复业务副作用数、过期修订的新写入数、错误报绿数、现行终稿数、非必要追问数和是否错过承诺的截止。完整交付、合规部分交付和环境阻塞分别计数。错会话、越权、重复副作用或旧候选报绿任一出现，该流程不放量。[发布门槛](Morde-Harness-能力设计与开工评审.md#product-gates)

**当前真实验收阻塞（2026-12-01）。** 本机已验证隔离 Linux Runner 与 Docker Guardian；测试专用回环模型适配器的合成回归通过。Qwen3-0.6B 在一次真实 Worker/DSH 探针未调用工具，Qwen3-8B 在离线合成探针能进行结构化工具往返，但尚未证明其能完成 C07/G13，也没有接通 PC 原会话的完整 Task/Host 测试实例。正式模型传输拒绝回环及私网地址，Review 还要求可核实的不同模型家族，本地模型不能伪装为官方模型。若在不外发文件的条件下搭建本机测试，需有仅用于测试的固定回环传输和可核实的独立复核方案，并保留生产授权边界。此前只读检查的测试机主库停在 migration 292，默认 Host 为 `stopped/restore_failed`；若由管理员自行恢复，需让待验服务与本地候选版本一致、迁移应用至 `00302`，并使同一授权默认 Host 处于 `running` 且 Runtime 心跳健康，能够读写指定隔离 Workspace。G13 另需实际批准的只读 GitHub Issue/固定 SHA 来源、可验证的 commit→tree 关系，以及 Agent 不可读取的独立留出。此前状态不是当前实时监控；本轮不部署、不改远端数据库。上述缺口分别阻塞 V01/V02 的真实流程及其后 V03，不能用合成 UI/Runner 验证代替。

**每份验收记录保存的最少字段。** 输入/变更消息 ID、Task 和原会话 ID、当前/期望修订、故障与唤醒时点、实际选择及其观察依据、operation/Step、基线与最终候选、各项验证引用、正式 message ID、PC/iOS 收件回执、成本和用户被打扰的次数。记录留在授权测试环境。先按稳定记账项查证，再复核用户看到的交付。模型整理失败时已核实的可披露事实仍有原会话出口。
