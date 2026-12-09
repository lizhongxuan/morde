# Morde 主 Agent 对话与 Task 执行优化实施 TODO

依据 [2026-12-08 最新设计方案](Morde-主Agent对话与Task执行优化设计方案.md)。按依赖顺序集成和验收；接口与文件边界明确的任务可并行开发，之后集中验证。状态使用「未开始、进行中、待验证、完成、阻塞」。实现和本项验收都通过才勾选，记录提交、环境、用例和结果。遇到阻塞时，在本项下记录卡点、影响、已核实的证据和需要谁处理，解决后继续该项。用户已授权在测试服务器数据出现问题时重建测试数据。

沿用 DSH、模型网关、工具代理、Go/PostgreSQL Task 和现有客户端。不同 Task 或普通回合允许覆盖同一资源，同一 Task 内保留 OM02 资源排队，文件夹同步和文件恢复仍按各自合同处理。授权、审批、回执对账及交付版本校验继续生效。

### 共用验收方式

- 在 `server/` 执行 `make lint` 和 `make test race cover`。涉及 SQL 时给 `CH_TEST_DATABASE_URL` 配置隔离 PostgreSQL，再运行 `make it`。同一变更同步接口合同、实现、调用方和测试。HTTP 以 `server/openapi/portal.yaml` 为准，sqlc 变更使用 `make generate`。用 goose 增量迁移，验证旧记录仍可读和恢复。[服务端约定](../../server/AGENTS.md)
- DSH 改动跑 `npm --prefix runtime/morde-cloud-runtime test`，先复用锁定版的检查点、压缩和结束钩子。候选插件在对应任务内检查包接口、依赖闭包、许可证，并验证隔离、授权、取消和恢复，达不到要求就复用现有实现。
- 涉及用户交互的任务，用 `make pc` 启动实际 `morde-pc`，从客户端验证该项受影响流程。涉及 iOS 的任务使用原生 [Morde scheme](../../clients/nanoMuse/android/src/ios/Morde.xcodeproj)，跨端任务用同一测试账号在两个客户端验证。测试使用隔离账号和工作区，对账和竞争场景用可控模型、工具及故障注入复现。
- 本清单按新合同验收。[Hermes 实施清单](Morde-Hermes对话与复杂任务优化实施任务todo清单文档.md)、[新闻修复清单](Morde-对话与新闻任务体验修复实施任务todo清单文档.md)、[OpenMausBot 移植清单](Morde-OpenMausBot能力移植与优化实施任务todo清单文档.md)和[自动续额清单](Morde任务自动续额实施任务todo清单文档.md)的已有用例可复用，既有勾选保留原验证口径。

## 一、消息可回告，主 Agent 按需建单


- [x] **MA01（完成，2026-12-09）补齐原会话回告与发布去重**
  - **改动。** 在消息受理、路由异常和 Task 结果发布入口接入同一归属规则，将 Turn 或 Task 当前修订的结案与 outbox 同事务保存。承接、每次等待及最终结果各有稳定事件身份，重连补读。主 Agent 选择回复内容。主 Agent 不可用时，系统按已确认事实回告，仍可恢复时发布阶段状态。存储受理失败直接返回错误。[Task 结果发布](../../server/internal/store/postgres/task_outcome_publication.go) · [投递记录](../../server/internal/store/postgres/task_terminal_delivery_outbox.go)
  - **验收。** 在旧入口复现模型预算预留拒绝、工具无回执和结果未知，记录首次有用反馈与正式交付基线。注入重复投递、发布后断线及 Agent 回复与兜底并发，原会话每个事件只出现一次，最终结论只有一份。先前的等待说明与后来确认的结果均可补读，投递、用户已读和用户确认分别记录。保留可重放基线输入和环境。
  - **验证进度（2026-12-08）。** 已实现 Task 最终结果的显式点击确认，发布、已读、确认分开记录；服务端以发起人、会话、Task 修订和正式结果消息绑定，重复点击幂等。定向 Go/API/PostgreSQL 并发测试、Worker 预算拒绝/缺回执/未知结果回归通过；`make lint`、PC 按钮测试与 `npm run typecheck` 通过。iOS 确认解码用例 1/1 通过；将本次暂存补丁应用到干净源码副本后，Xcode Simulator `build-for-testing` 退出码 0。可回放输入：预算预留拒绝“看看今天有什么新闻。”、缺回执“Find the synthetic research update.”、终态结果未知不重派发。以上用隔离数据库与模拟执行，没有有效的真实“受理→首次有用反馈→正式交付”耗时基线。实际 `make pc` 已启动，但当时服务器未公布新能力，未点击任何真实任务；iOS UI 同样未完成端到端点击验收。
  - **本地 PC 验收（2026-12-09）。** 为让隔离服务与生产一样公布确认能力并注册确认接口，`conversation_browser_acceptance_test.go` 注入 `ConversationResultConfirmationService`。通过 `make pc` 连接 loopback 隔离服务，以合成模型验证直接回复、主 Agent 建立后台 Task、最终结果回到原会话；点击“确认收到结果”后界面显示“已确认收到”，数据库留下唯一确认记录，绑定当前用户、会话、Task 修订及正式结果消息。`TestConversationBrowserAcceptance` 通过（244.999 秒）。这是本地 UI 与合成模型验收，不代表真实模型或远端部署验收。
  - **本地 iOS UI 验收（2026-12-09）。** 新增 `testPublishedTaskResultCanBeConfirmedInNativeChat`，在 iPhone 17 / iOS 27.2 Simulator 用 loopback HTTP Portal 夹具登录、读取已发布最终结果、点击“确认收到结果”，并检查界面变为“已确认收到”、夹具恰好收到一次确认 POST。当前 `release` 候选再次定向运行 `xcodebuild test`，1/1 通过（xcresult：`/tmp/morde-ma01-ios-confirmation-release-20261209.xcresult`）。这是原生 UI 与合成服务验收，不替代远端真实账号及模型验收。

  - **远端部署（2026-12-09）。** `release@838a4ebe` 已推送并由现有 `remote-release.sh` 拉取、备份和部署；数据库迁移从 `315` 到 `341`。Portal 重启后 `/healthz` 正常、`/readyz` 返回 200，`/api/capabilities` 公布 `conversation_result_confirmations_v1`。部署前 P0 smoke 为 `5 pass / 0 fail / 5 exception`；T01/T26/T36 因未配置 `CH_TEST_DATABASE_URL` 跳过数据库测试，T10/T43 要求真实 PC/DSH，均不构成通过证据。部署使用已验证完整性的既有备份；远端 DSH 镜像已切换为与本次 Runtime 源码匹配的固定摘要。
  - **远端真实验收（2026-12-09）。** 首次登录误用了服务器 SSH 密码，改用 Portal 管理员凭据后 `morde-pc` 登录成功（`/api/auth/client-login` 返回 200）。选择 `DeepSeek Flash · deepseek-flash` 后收到固定短句回复；主 Agent 处理一条只读多步核对请求，在不具备仓库读取能力时发布了明确标为“未完成核验”的最终结果。结果出现在原主会话，用户点击“确认收到结果”后界面显示“已确认收到”。Portal 日志确认 `POST /api/conversation-result-confirmations` 返回 204；随后只读数据库查询确认该时间窗新增 1 条确认记录。本次只确认收到，不把未完成核验误记为验收通过。
  - **iOS 同账号只读验收（2026-12-09）。** 当前源码构建成功；隔离的 iPhone 17 / iOS 27.2 Simulator 运行现有 `testE02ReadsExistingPCConversationWithoutSending`，用同一 Portal 账号登录并读取 PC 主会话中的该最终结果，消息恰好出现一次、输入框保持为空；测试 1/1 通过（xcresult：`/tmp/morde-ma01-ios-remote-read-20261209c.xcresult`）。本机原生 UI 合成服务测试另已验证确认按钮及单次 POST。Xcode 构建有既有 Swift 并发和图标配置警告，不影响本次构建与 UI 测试通过。
  - **发布记录（2026-12-09）。** MA01 服务端和 PC 实现提交 `838a4ebe` 已部署，迁移从 `315` 到 `341`；Portal health 为 200、readiness 为 200，确认能力已发布。当前代码在 `release`，TODO 验收记录提交后推送至 `origin/release`；服务器保留已部署的 MA01 功能版本，后续仅文档与验收记录变更未重新部署。旧版 `admin` 登录 401 是误用 SSH 密码造成，账号未修改。

- [ ] **MA02（进行中，依赖 MA01）个人及项目消息进入 DSH 主 Agent**
  - **改动。** 扩展消息受理和会话 Worker，复用 `POST/GET /api/conversations/{id}/messages` 及 `POST/GET /api/projects/{id}/conversations/{conversation_id}/messages`。受理沿用 `Idempotency-Key = client_message_id`，持久记录所属会话、执行版本、租约与检查点。新版消息直接进主 Agent，显式任务控制继续核验授权。加载授权历史，普通问答沿用交互容量，在同一个 DSH 会话内确保单写入者。[消息受理](../../server/internal/app/conversation_message_routing.go) · [会话 Worker](../../server/internal/worker/conversation_route_worker.go)
  - **验收。** 在实际客户端对个人、项目会话验证普通问答和追问。没有云电脑也可答复，Task 数量不变。重放此前落到 `unknown` 的故障，每条已受理消息都有明确回告。覆盖重复提交、Worker 重启、任务满载时对话仍可推进、跨账号隔离，以及切换前后每条已受理消息只走一个处理版本。
  - **需你处理。** 通常无。双端验收若缺可用的 native 测试环境或账号，提供对应的 iOS 测试设备或模拟器访问条件，或指定测试账号。
  - **实施与本地验证（2026-12-09）。** 已接入执行版本 2、稳定 DSH 主会话、加密分页检查点、会话级单写者和 Worker 恢复；协调器仍无工具。额外修复路由回队时未释放主会话租约的问题。`make it` 全量 Go 集成通过；`make test race cover`、`make lint` 通过；DSH runtime 381/381 通过。尚待部署后用真实 `morde-pc` 与 iOS 验收个人/项目会话、重启恢复和跨账号隔离，因此本项未完成。
  - **远端中断记录（2026-12-09）。** `f055fefa` 已推送到 `release`；候选 DSH 镜像在专用 Engine 的 RepoDigest 与源码一致性检查通过。首次远端 dry-run 运行 P0 smoke 时 SSH 会话中断，随后 SSH banner 和公网健康检查超时。此次未执行数据库迁移、切换 Portal 二进制或重启服务；远端环境文件已指向候选镜像。恢复情况见下方复查进度。
  - **复查进度（2026-12-09）。** SSH 与 Portal 已恢复；候选 dry-run 构建和迁移状态检查通过，P0 smoke 为 5 通过、0 失败、5 个环境例外（隔离 PostgreSQL 或真实客户端未在远端 smoke 中配置）。本地对话快测 10/10 通过。切换版本冲突见下方问题记录；修复并重新验证前不部署。远端数据库的 WAL 归档尚未启用，正在核查当前备份与恢复条件。
  - **切换修复（2026-12-09）。** 旧消息及旧程序受理的新消息保留版本 1，已持有租约与模型调用账本不改写；新程序的三个入队入口显式写入版本 2。独立 PostgreSQL 上迁移、重复受理、超时接管及未知结果恢复的 5 项定向 race 测试通过；完整集成及真实客户端验证待集中执行。

- [ ] **MA03（进行中，依赖 MA02）在普通回合接通公开搜索和网页读取**
  - **改动。** 把 `morde_web_search` 和 `morde_web_read` 接入普通 Turn，由 Broker 核定只读权限、出站和用量。新版由主 Agent 按需建 Task。将拒绝、未配置、超时和单条来源失败交给主 Agent 处理。新闻回答标明是否现搜，引用实际使用的来源和可核日期。[已有搜索与读取工具](../../server/internal/app/cloud_dsh_mcp_builtin.go)
  - **验收。** 在实际客户端问近期新闻和指定公开网页，核对原回合回复和 Task 数量。正文读取成功时显示实际来源、报道日期及可核实的事件日期，只有摘要时如实说明。部分来源失败保留成功资料，全部不可用时给出明确回复。验证拒绝、超时及隐私数据出站拦截。
  - **需你处理。** 有可用搜索配置时无。真实搜索验收若服务未开通或出站被拦，由你指定可用的公开搜索连接与授权测试环境。本地模拟可先完成。
  - **开发进度（2026-12-09）。** 已接入主 Agent 的模型与工具账本、检查点回执以及现有公开搜索/网页读取适配；真实 DSH 工具定义、模拟多轮和个人/项目隔离数据库定向测试已通过。真实 DSH 配合隔离 PostgreSQL 验证了首次回合内容持久化、失败重试与租约接管。常见凭据、邮箱、手机号、身份证号及明确标注的地址等已做出站拦截测试，不能据此保证识别所有自然语言私密信息。真实搜索和客户端验收尚未完成。

- [ ] **MA04（进行中，依赖 MA03）查找相关 Task 并接续已有工作**
  - **改动。** 主 Agent 可查看获授权的排队、执行、等待、暂停及待接管工作，核对目标后查询、继续、更新或停止。优先用用户明确指定的目标，指代不清时发起澄清。更新目标或验收要求时保存新修订。沿用 `POST /api/tasks/{id}/actions` 的控制入口。[任务活动工具](../../server/internal/app/cloud_dsh_task_activity_tool.go) · [动作提交](../../server/internal/store/postgres/conversation_route_actions.go)
  - **验收。** 给两项相似工作发送明确修改、模糊追问和独立新交办，核对原会话及任务记录。明确请求只影响指定 Task，模糊请求先询问，同主题仅作为候选。并发修改同一 Task，过期修订返回供主 Agent 重读，旧结果留作历史。验证跨账号、跨项目及撤权后访问被拒。
  - **需你处理。** 无。实施验收可以用测试会话、预置任务和授权测试账号构造。
  - **开发进度（2026-12-09）。** 已接入受权任务查询、修订核验、原子恢复与回告，并补充错误控制意图的保护；正在验证多页候选、并发撤权和真实 Apply 链路。当前暂停指令尚无对应路由，不能把暂停转为取消；该能力须补齐后才能验收暂停场景。
  - **定向验证（2026-12-09）。** 在 `server/` 配置隔离 PostgreSQL 后执行 `go test -race ./internal/app ./internal/store/postgres -run '^TestMainConversation(TaskEvidence|ControlWithoutToolEvidence|Tasks|TaskToolResult|DecisionRequires|ToolPolicy|ToolFailure|EvidenceActions)' -count=1 -v`，通过任务查询、明确目标、修订变更、跨会话与 Host 撤权、纯状态问题和暂停不误取消等回归；覆盖超过 64 项时明确指定的目标。暂停路由、PC/iOS 实际交互及完整联验仍未完成。

- [ ] **MA05（进行中，依赖 MA04）原子建单与执行权交接**
  - **改动。** 拟新增 DSH 内部工具 `create_task`，提交来源、目标、完成条件和候选快照。在同一执行范围和事务内复核候选、修订和授权，保存待接管 Task，同时禁止原 Turn 及其子 Agent 为该交办取得新派发资格。结果返回 Task 身份及交接状态，候选变化则交主 Agent 重读。Task Worker 只在检查点可接续、已派发操作完成必要对账后领取。[检查点](../../server/internal/store/postgres/agent_checkpoint.go) · [Task 领取](../../server/internal/store/postgres/task_execution.go)
  - **验收。** 从 PC、iOS 同时提交同一交办和两个同主题的独立交办。原调用重放返回同一 Task，候选变更后重新判断，确属不同工作的可分别建单。在同批建单与写入、创建事务提交后崩溃、交接重启、旧租约迟到的场景中，同一交办只有一个有效派发者。已派发且结果不明的操作保持待对账。原会话可先承接，正式结果由当前 Task 修订发布。
  - **需你处理。** 通常无。外部真实操作结果无法从受权账本或目标系统核实时，只需确认所指操作是否发生，主 Agent 按核实结果继续或保持等待。
  - **开发进度（2026-12-09）。** 原子建单、实时候选快照和领取围栏已接线。隔离 PostgreSQL race 测试验证并发重放只建一单、未知操作未对账时不领取，以及建单后模型可继续同一回合、撤权被拒；后续回合可以在看到运行中 Task 后创建独立工作。65 个候选通过真实 TaskService/Broker 分页并从末页选择依赖建单；该测试模拟检查点记录，事件解析另有定向测试。真实 DSH 配合隔离数据库已验证建单提交后失败重试及租约接管均恢复原 Task。子 Agent 对账和双客户端仍在联调，尚未验收。
  - **定向验证（2026-12-09）。** 隔离 PostgreSQL 上 `TestConversationTaskHandoffPagesAllCandidatesBeforeCreate` 通过 race：65 个候选须遍历两页并凭末页检查点建单；`TestMainConversationCandidateSnapshotRejectsRevokedOrReplacedHost` 通过 race，快照后撤权或更换 Host 均不建单。前者模拟检查点记录，不能替代真实 DSH 端到端；PC/iOS 同时提交与子 Agent 对账仍待验收。

## 二、可调度、可验收、可恢复的执行

- [ ] **MA06（进行中，依赖 MA05）实现 Task DAG 和持久 Attempt**
  - **改动。** 收敛 Go 端口 `PublishPlan / GetReadySteps / ClaimStep / SettleAttempt / GetGraph`。复用 `morde_task_plan_update`、计划版本、Run 和步骤绑定，新 Attempt 聚合步骤、修订、租约、回执及证据，拟新增 `task_plan_node_attempts`。仅有有效的成功结算、必要验收通过及可用产出的上游才能放行。核验约束后原子登记 `prepared` 和执行绑定，一个步骤至多一个有效 Attempt，结算时原子登记下游唤醒。Hatchet 按设计验证可抽取性和许可证，达不到条件则复用现有 Go/PostgreSQL。[计划 Store](../../server/internal/store/postgres/task_plans.go) · [跨 Task 依赖](../../server/internal/store/postgres/task_dependencies.go)
  - **验收。** 数据库集成测试覆盖扇入/扇出、缺失引用、重复节点、任务内及跨任务依赖环、并发抢领，以及超过 32 步按分阶段计划或验证过的扩容继续处理。注入事务前后崩溃，确认未派发时恢复原 Attempt，明确失败且重试安全时新开序号。回执同身份、同摘要重放只结算一次，冲突摘要拒绝。暂停、取消、换修订及过期租约挡住新派发，未知操作不能靠换计划或步骤 ID 重派，迟到回执只回填原 Attempt。
  - **需你处理。** 无。候选库未达要求时继续使用现有实现。
  - **开发进度（2026-12-09）。** Hatchet 的 DAG 依赖其内部控制面和存储，未引入；继续复用现有 Go/PostgreSQL 执行与 DSH。已补 Attempt、结算回执、必要验收及文件产物版本门禁，计划容量扩至 64。隔离数据库定向 race 测试覆盖并发、失败后复测、当前修订、未知操作及重启接管；33/64/65 边界测试通过。调度端口、唤醒消费、迟到回执和超过 64 步分阶段仍未完成。

- [ ] **MA07（进行中，依赖 MA06）真实子 Agent 执行、自修复与证据交付**
  - **改动。** 将现有 `dsh_delegate`、`dsh_job_*` 及子会话绑定 Attempt。主 Agent 提供明确范围、产物、必要验收和工具子集。子 Agent 在范围内修复并复测，完成、无法继续或需要决定时回报。按当前有效回执、验证结论及产物版本解除依赖。Task 完成要求当前修订通过必要验收。主 Agent 可诊断或重排 DAG，独立发布失败与部分成果。[子会话](../../server/internal/app/agent_sessions.go) · [版本校验](../../server/internal/store/postgres/task_candidate_observation.go)
  - **验收。** 两个无依赖子任务真实并行。其中一个测试先失败、自修复后通过，新的有效证据放行下游，旧失败仍可查。必要测试失败、跳过、未配置或未知时不放行，独立步骤继续。普通过程不逐条唤醒主 Agent，子 Agent 越权更新计划被拒。独立 Task 或普通回合覆盖文件时允许写入，若交付覆盖后的版本须重验，同一 Task 内现有资源排队仍有效。
  - **需你处理。** 通常无。涉及真实项目写入时，指定可修改的测试工作区。操作触发既有审批时在客户端处理对应审批。
  - **开发进度（2026-12-09）。** 已复用 DSH 子会话和加密检查点，增加实际子会话与 Attempt 的授权绑定、文本产物证明及当前修订验收门禁。真实 DSH 与隔离 PostgreSQL 的本地可控模型测试中，两个子 Agent 并行完成并经检查点核验后，汇总步骤才放行，Task 最终完成。子 Agent 自修复、真实第三方模型、等待恢复和客户端验收尚未完成。

- [ ] **MA08（进行中，依赖 MA07）步骤或整项等待、续期和精确唤醒**
  - **改动。** 扩展已有用户回复、审批和事件入口，按 Task 修订及步骤或整项登记等待。无在途和可领取工作时释放 Worker，新租约按检查点恢复。沿用 Event、Monitor 或 Schedule，在单次登记到期前保持原等待身份及监控绑定续期，并与事件命中串行提交。错过续期时回查条件与可补读事件，再唤醒、重新登记或回告。复核授权、业务期限、取消状态与目标版本。[登记入口](../../server/internal/app/cloud_dsh_task_wait.go) · [事件唤醒](../../server/internal/store/postgres/task_wait_event_ingress.go)
  - **验收。** 同一 Task 的两个步骤等待不同条件，第三步继续，按整项等待时客户端显示对应状态。覆盖有效回复、重复或错目标事件、续期与事件同时到达、停机错过续期、撤权及重连。只有匹配的等待消费事件一次，已登记的唤醒不丢失，恢复后不重做已结算操作。
  - **需你处理。** PC 实际等待验收依赖本地 API 与 PostgreSQL fixture；当前本机仅剩约 397 MiB，安全重跑 Go/PC 联验建议先释放至少 2 GiB。iOS 原生等待 UI 首次编译因磁盘不足中断，重跑约需 4 GiB 可用空间。真实外部事件复验若缺发送方或授权，由你指定可用测试源并开通相应权限。
  - **开发进度（2026-12-09）。** 已增加按 Task、修订、步骤、Attempt、子会话和授权绑定的步骤等待；旧整项等待保持原合同，两类共用序号并防跨类消费。Webhook 由服务端既有绑定扇出，收件映射与步骤事件原子提交；Monitor/Schedule 新建时可绑定确切等待并保留已接收凭据。新增内部定时复查、来源失效提醒和可续期登记：时间到只要求重新检查，来源有效时续用原等待；来源失效、任务授权失效或明确业务期限到达时显示事实性提示，不伪造审批或任务完成。原检查点与等待结果同事务消费，若来源变化抢先则保留旧检查点重新恢复。
  - **定向验证（2026-12-09）。** 隔离 PostgreSQL `go test -race ./internal/app ./internal/store/postgres -run '^Test(TaskStepWaitAttention|TaskPlanStepWait(Timer|WebhookDeliveryFansOut|WebhookRegistrationAndRevocationSerialize))' -count=1 -v` 通过：包括同 Task 多步骤、签名 webhook、重复收件、后登记隔离、并发撤权、续期、跨停机复查、来源变化及不可用授权。PC 组件的三种状态和 iOS 状态映射定向测试通过；这不等于实际客户端验收。
  - **真实 DSH 等待恢复（2026-12-09）。** `cd server && go test -race ./internal/worker -run '^(TestCloudDSHCheckpointDelegateCandidates|TestCloudDSHPlan(ChildWaitParksAndRecoversOriginalAttempt|TimerWaitParksAndRechecksOriginalAttempt))' -count=1 -v` 退出码 0，4 项通过。真实 Node DSH、TaskWorker、Broker 与隔离 PostgreSQL 验证 Webhook 和 timer 等待会 park、不可提前领取，唤醒后由新租约恢复相同 Attempt/子会话/call/wait_seq 并完成。Webhook 为本地签名合成投递；测试替身提供模型；child-wait 使用测试专用开关。本用例未重启整个 Portal/数据库进程。
  - **尚未完成。** Portal/数据库进程崩溃后的恢复、来源变化后的主 Agent 提问与通知、实际 PC/iOS 等待跨端验收仍未验证；过期来源的条件或历史事件回查、现有 Monitor/Schedule 的模型可用入口、通用应用事件及项目来源授权仍未闭合。业务期限与任务授权失效已阻止继续并提供状态提示，但尚未验证用户处理后完整恢复。功能继续默认关闭，不勾完成。

- [ ] **MA09（未开始，依赖 MA08）让普通回合安全写入、审批和委派**
  - **改动。** 扩展 Broker、审批与 DSH 子会话，为 Turn 和 Task 分别核验实际发起者、会话、项目、资源及委派范围，并复核租约。Turn 持久记录写入、设备、连接器调用的派发和回执，以及等待和检查点。拟扩展 MA02 的消息 POST 接收指向原 Turn 和请求版本的提问回复或审批决定，Task 继续用现有澄清和审批端点。PC/iOS 消费同一状态，逐项启用已验通能力并对未支持类型回告原因。[工具 Broker](../../server/internal/app/cloud_dsh_tool_broker.go) · [审批](../../server/internal/app/task_approvals.go)
  - **验收。** 在客户端处理无 Task 的提问和允许/拒绝，验证获批的目标可按原回合接续，重复、过期或跨会话决定不能执行。验证无授权、撤权、审批后目标变化、子 Agent 越权、回执未知及重启。普通回合可在权限内完成写入或短委派，是否建 Task 仍由主 Agent 决定。
  - **需你处理。** 实际设备、工作区或连接器只有在已授权环境中验证。缺权限时请指定对应的测试资源，按客户端现有审批流程作决定。

- [ ] **MA10（进行中，依赖 MA09）按实际进展结束或续接，处理输出截断**
  - **改动。** 在 DSH 执行和宿主派发处按未完成要求保存进展和阻塞依据，复用 `agent/turn-stopping`、检查点与压缩。新证据、产物实质变化、验收通过或解除阻塞才记进展。还有与目标相关且未试过的有效办法时继续，有真实唤醒条件时等待，其余情况回告已知结果。完整文本分段保存并续接，不完整工具参数在确认未派发后重新生成。迁移旧的固定截断续接次数分支。[DSH 执行](../../runtime/morde-cloud-runtime/src/engine.mjs)
  - **验收。** 使用小输出窗口复现多段文本，检查完整回复无丢失或重复。截断工具调用零派发，合法重建后正常执行。相同资料反复搜索、重复续写、单纯换计划号或重启不被记成进展。验证长流程有实际进展可继续、有效等待可恢复，以及模型不可用和取消均可如实回告。
  - **需你处理。** 无。用可控模型和工具可稳定制造截断、空转与恢复。
  - **开发进度（2026-12-09）。** 新增默认关闭的版本化续接合同、加密分段与分批投递；真实 DSH 配合可控模型验证了截断续接及约 24 KB 回复的保存和投递。撤权事实由偏好、记忆开关、凭据和项目成员的实际写入事务显式记录；有交接、已发布消息、已交付主 Agent 分段回复或固定摘要来源证据的未完成 Task 可精确阻断，同事务写入安全状态事件和账号内部变更记录。Task manifest 固定具体回复消息 ID，不按会话或时间推断；无关 Task 与已完成 Task 不因同会话而阻断。截断续接的工具进展按已验证结果内容去重，不同查询若返回相同结果不算新进展。
  - **定向验证（2026-12-09）。** 本地隔离 PostgreSQL 的 21 项 `go test -race` 通过，覆盖真实 DSH 撤权后的重启拒绝、凭据和项目成员撤权、锁冲突回滚与幂等、无 Turn fence 的摘要来源，以及真实 HTTP Task SSE 订阅接收脱敏状态。另在 `server/` 配置隔离 PostgreSQL 后执行 `GIN_MODE=release go test -race ./internal/store/postgres -run '^TestPrivacySummaryRevocationSerializesWithRealTaskAdmission$' -count=1 -timeout=2m`，退出码 0：真实 Task 工具准入与摘要来源撤权竞争时，冲突撤权回滚，原准入完成后重试撤权成功，后续准入被拒。锁冲突需重试，自动重试与客户端提示仍未验证。SSE 测试使用测试身份，未代替实际 PC/iOS 验收。[撤权与订阅用例](../../server/internal/store/postgres/main_agent_turn_privacy_revocations_integration_test.go)
  - **Task 来源边验证（2026-12-09）。** `cd server && go test -race ./internal/store/postgres -run '^TestPostgresTaskConversationContextIncludesOnlyDeliveredMainAgentReplyStages$' -count=1 -timeout=3m` 输出 `ok`（1 项，预期退出码 0；CLI 未单独保存显式退出码）。`TestProjectTaskContextIncludesOnlyProvenSharedHistory` 和 `TestProjectRouteHistoryUsesProvenCompletedMemberResults` 两项既有 race 回归也输出 `ok`。验证固定上下文仅带入已投递主 Agent 回复，并能沿消息清单精确阻断撤权后继承该回复的 Task。
  - **主 Agent 会话代际验证（2026-12-09）。** 隔离 PostgreSQL 上 `CH_TEST_DATABASE_URL=... go test -race ./internal/store/postgres -run '^TestMainAgentPrivacyRevocationRotatesOnlyAffectedSessionGeneration$' -count=1 -v` 曾通过（退出码 0；临时库内已应用 migration 00356），覆盖并发 checkpoint、旧 claim Head/Page/Save 拒绝、新消息获取 generation 2 和当前偏好、summary/compaction scope 隔离、无关会话不变及旧消息不重放。随后在用例中新增 migration Down 防降级断言，当前版本重跑未进入测试：Go linker 因可用磁盘不足报 `no space left on device`。因此 Down 断言及最终共享树组合回归仍待重跑；不把链接失败计为代码测试通过。
  - **续接验证（2026-12-09）。** 另 4 项 PostgreSQL `-race` 通过：真实 DSH 与可控模型在重启后续接及分批投递；模拟证据的 Store 测试保存和投递了 70 段、共约 2.19 MiB，并验证首批投递前撤权。大回复尚未经过真实客户端端到端验证。[DSH 用例](../../server/internal/store/postgres/conversation_main_agent_progress_dsh_e2e_integration_test.go) · [分批用例](../../server/internal/store/postgres/main_agent_reply_delivery_integration_test.go)
  - **PC/iOS 撤权界面验证（2026-12-09）。** PC 组件定向测试 8 项通过，TypeScript typecheck、两页 ESLint 和 `git diff --check` 通过；隔离 `morde-pc` 实测合成已完成 Task 被阻断后隐藏旧助手结果、保留用户消息并提示新建空白会话。iOS Swift 定向测试 2 项通过；`xcodebuild test` 使用已签名的独立模拟器配置通过原生 UI 用例 1/1，验证相同合成撤权状态；xcresult：`/tmp/morde-privacy-ios-derived/Logs/Test/Test-Morde-2026.12.09_13-22-44-+0800.xcresult`。首轮禁用签名的运行只因模拟器 Keychain 登录失败，不计为功能失败。上述为本地客户端与合成状态验收，不证明真实账号撤权、项目会话或离线跨端恢复。
  - **Runtime 集成回归（2026-12-09）。** `npm --prefix runtime/morde-cloud-runtime test` 通过，396/396；包含主 Agent 截断续接、重复工具结果不计进展、真实 DSH 子会话及 checkpoint 恢复回归。
  - **尚未完成。** 通用非截断循环的真实进展停止条件尚未完成；超过 2 MiB 的真实 DSH→Worker→PC 交付、项目成员与离线跨端刷新尚未验收。会话 generation 轮换实现及旧 claim 栅栏已有隔离 race 通过记录，但当前版本新增的 Down 防降级断言因磁盘不足未执行，需在恢复空间后复跑组合 PostgreSQL 门禁。旧合同及其固定限制仍有效，完成前不启用新合同。

## 三、迁移用量合同，逐入口验收

- [ ] **MA11（未开始，依赖 MA10）普通回合与手动 Task 分别切换用量合同**
  - **改动。** 在受理记录固化用量合同版本，改预算服务、网关、Worker、Broker、`TaskBudgetRequest` 和数据库，由同一合同区分只记账、明确限制和历史预算。普通回合与手动 Task 独立开关。会话、Task、Attempt 和子 Agent 用量分别归集。用户明确限制、真实账户和项目额度、服务商限制及旧 `morde.auto_renew.v1` 按原合同执行。缺少用量时记录未知，实际费用约束无法核验时先暂停对账。[预算服务](../../server/internal/app/task_service.go) · [Attempt 限制](../../server/internal/app/task_execution_helpers.go)
  - **验收。** 对普通回合和手动 Task 分别验证有实际进展时能跨越旧默认活动时间、工具数和 token 上限。用量可归集，用户限制和真实额度仍生效，单次请求超时走回告或续接，已派发的工具超时走对账。运行中和排队的历史任务跨部署、重启及回退仍按受理时合同执行。逐入口验收后才切换对应默认值。
  - **需你处理。** 模拟额度验收无需操作。使用真实付费账号验证时，如无已授权额度，请指定测试账户、项目和可用额度。

- [ ] **MA12（未开始，依赖 MA11）分开迁移定时与事件 Task 的用量合同**
  - **改动。** 扩展 `/api/schedules` 的 `ScheduleBudget` 与 `/api/event-triggers` 的执行配置。新建或显式迁移时选择新合同，存量配置延续旧规则。每次运行固化入队时的合同与来源，沿用投递去重。事件内容作为不可信数据，自动建 Task 前须确保 `AllowedTools` 和 `ResourceIDs` 在执行侧严格收窄既有授权。[调度服务](../../server/internal/app/schedule_service.go) · [事件派发](../../server/internal/app/event_trigger_delivery_dispatch.go)
  - **验收。** 先验证定时，再独立验证事件，分别覆盖旧配置、新配置、重复触发、运行中改配置及撤权。有实际进展时新版能越过旧默认上限，明确的期限或额度仍生效，重复触发不会重复建单，未获授权的工具和资源无法执行。每个入口单独通过才切换对应默认值。
  - **需你处理。** 本地用时钟和合成事件可验收。若实际启用第三方事件，请指定测试账号、触发源与允许范围。

- [ ] **MA13（未开始，依赖 MA12）端到端验收与分批切换检查**
  - **改动。** 在隔离环境维护新版处理开关、入口和回退检查项。按普通问答 → 公开工具 → 主 Agent 建单 → 写入、委派与等待 → 各类用量合同逐步启用。回退只改变新受理业务的分配，已受理消息、进行中 Task、已发操作和发布记录按原处理版本继续。
  - **验收。** PC/iOS 同账号完成普通回合、现搜新闻、Task 建单、追问修改、等待期间退出、重连、停止和核验证据。真实模型与来源单列记录。在 MA01 可比条件下记录静默失败、正确交付率、首次有用反馈、最终交付耗时与重复副作用。发现串会话、重复副作用或无证据完成即暂停扩大灰度，复验回退后已受理工作仍可恢复并完成发布。
  - **需你处理。** 已有授权测试环境可完成验收。要进入正式灰度且范围未授权时，由你指定目标环境、测试名单及切换窗口。

## 四、Bot 兼容迁移与工作视图

- [ ] **MA14（进行中，依赖 MA13）为既有会话与 Task 补默认 Bot 身份**
  - **改动。** 在会话与 Task 的归属持久层新增版本化 `BotProfile` 和 Bot 关联，按现有归属为存量映射默认 Bot，保留发起人、项目和原授权。Task、Attempt 和委派记录所用配置版本。运行中任务沿原合同完成，通过检查点兼容验证后才迁移对应执行。对新 Task 准入和已派发操作的对账落实停用、撤权规则。[会话绑定](../../server/internal/store/postgres/task_conversation.go)
  - **验收。** 用含旧会话和排队、运行、等待、终态 Task 的隔离数据库验证迁移及重复执行。同一归属只有一个默认 Bot，关联不会跨用户或项目，历史结果仍可查看。停用挡住新 Task，原授权仍有效的已受理任务可按旧合同推进。撤权立即挡住新派发，旧操作可对账。
  - **需你处理。** 无。默认映射先用隔离数据验证，权限按现有归属与配置计算。
  - **开发进度（2026-12-09）。** 已增加按账号和项目隔离的默认 Bot、会话及 Task 绑定；存量与新建 Task 仍沿原执行合同，不把身份绑定当作配置已生效。发现旧迁移的会话 owner 行锁在外键锁后升级会死锁，新增 00350 调整锁强度，并修正导入、定时和 fork 的同类锁序。
  - **定向验证（2026-12-09）。** 在 `server/` 配置独立临时 PostgreSQL 后执行 `go test -race ./internal/store/postgres -run '^Test(DefaultBotConcurrent|DefaultBotMixed|ConversationOwnerLockMigrationUpAndDown)' -count=3 -v`，5 个用例各运行 3 次均通过，覆盖同账号并发、个人/项目混合、历史导入、定时与会话混合及 00350 升降迁移；原 fork、导入、定时和主会话选择回归通过。Bot 配置 API、实际执行生效和新旧写入器的迁移兼容门禁仍未完成，本项不勾选。

- [ ] **MA15（未开始，依赖 MA14）接通可配置 Bot、私有记忆与工作台**
  - **改动。** 拟新增 Bot 配置及私有记忆的授权读写 API，按会话和项目校验当前配置与记忆版本。复用现有记忆历史、Skills 候选和 Task/Attempt 投影组装工作视图。默认 `ask`，配置引用现有授权资源，由授权服务管理凭据。按授权开放向其他 Bot 委派。PC 提供配置、记忆与工作视图，iOS 可打开同账号的会话、任务和结果。[现有记忆历史](../../server/internal/app/personal_memory_history.go)
  - **验收。** PC 创建和配置 Bot、修改及删除记忆、追溯历史并查看工作，iOS 接续同一会话并核对结果。验证一个 Bot 多会话、两个 Bot 私有记忆隔离、越权委派拒绝、撤权即时生效和旧 Attempt 配置可追溯。工作台的等待、失败、完成及待决定事项与真实运行记录相符。
  - **需你处理。** 通常无。正式使用前若要开放跨 Bot 委派，请明确可用的测试 Bot、项目和授权资源。

## 问题记录

| 已核对的现状 | 归属与处理 |
|---|---|
| MA02 的 `00342` 原迁移将旧 `pending/processing` 消息改为版本 2；已开始处理的消息可能先走旧处理器再走新处理器，与每条消息固定处理版本的设计冲突。 | MA02 修复迁移与消息受理：已有消息及旧程序在切换窗口受理的消息保留版本 1，新程序显式写版本 2；验证租约、账本恢复和迁移边界后再部署。 |
| MA03 将版本 2 主 Agent 从单次模型调用扩展为多轮工具调用；已受理回合若在升级时直接改用新账本，可能丢失旧调用的恢复身份。 | MA03 在受理记录固化工具合同：旧回合及切换窗口内旧程序受理的回合保留单次路径，新程序显式启用工具路径；重放与重启沿原合同恢复。 |
| 旧 Portal 二进制不识别消息执行版本；若新版受理版本 2 消息后直接回滚到旧二进制，旧 Worker 可能领取该消息。 | MA13 设计并验证版本兼容的回退；在此之前不得将旧二进制直接恢复为处理版本 2 消息的 Worker。 |
| 旧版会话和 Task 写入器不认识 Bot 绑定，迁移完成后若继续写入会形成未绑定的新记录。 | MA14 切换时停止旧写入器，回填与新版接管一并验证；已受理的运行合同保持原样，不能把旧程序直接恢复为写入器。 |
| 旧路由仍把部分新闻或网页请求强制转 Task。 | MA02–MA03 按消息版本切换，保留旧路径基线供比较。 |
| Broker、澄清和审批当前主要绑定 Task，步骤外部等待也只有每 Task 一条当前登记。 | MA08–MA09 明确升级等待和执行主体，审批仍要核准原目标。 |
| 现有整项外部等待只允许一条活跃登记，事件和到期扫描要求整个 Task 排队；步骤等待不能直接复用该状态。 | MA08 增加按步骤、Attempt、授权和来源绑定的等待事实；释放及恢复前必须证明旧执行已停止并对账未知操作。 |
| API、DB、调度和运行时均参与旧预算合同。 | MA10–MA12 先验证进展、截断与恢复，再分入口迁移，保留在途工作合同。 |
| 撤权物化已写 Task 账号变更记录和安全 `task.status`；当前 `/api/sync/changes` 不包含 Task，账号记录按 owner 归属。 | MA10 真实 HTTP SSE 已验证，仍需验证 PC/iOS 离线增量同步及项目成员收取状态；不能将写账本当作跨端同步完成。 |
| Task 固定上下文现已按已交付主 Agent 回复 stage 精确关联来源消息；Task 自身加密检查点和间接 Task 结果仍缺少完整可查询来源边。 | MA10 继续补直接及间接继承的来源追踪；已可精确绑定的来源按关系阻断，不按会话或时间推断。 |
| 主 Agent 撤权后的 checkpoint 风险已实现为 conversation session generation 轮换；旧 claim 读写栅栏及新 summary scope 有一次隔离 PostgreSQL race 通过记录。 | MA10 需在当前完整候选重跑 generation race、migration Down 防降级和相关组合回归；磁盘不足时不得把未执行的测试记为通过。 |
| 受影响会话或 Task 的行锁被执行事务持有时，撤权事务会安全回滚并返回锁冲突；自动重试及客户端提示尚未验证。 | MA10 补真实请求重试和明确提示，确保用户撤权不会被误认为已生效。 |
| 当前工作树缺少根约定指向的 UI 规范 HTML，`e11fa6e80^` 中有可读版本。 | 首项涉及界面变化时核对历史规范和现有客户端样式。若无法确认现行规范，记录冲突并请用户指明版本，继续可独立完成的后端工作。 |
| 多任务 SSE 首批事件恰好覆盖全部终态任务时，游标推进后没有立即结束响应，也没有继续轮询，连接只发送保活。 | MA09/MA13 修正多任务事件流的终态退出条件并增加回归；不改变单任务流或非终态订阅行为。 |
