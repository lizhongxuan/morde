# Morde 任务详情数据获取缺口：实施任务 TODO

来源：[修复方案](Morde_任务详情数据获取缺口修复方案.md)、[任务动态设计稿](Morde-任务动态设计稿.html)。开始实施基线：本地 `release@d3f4e0ed`；设计核对基线：`f028a1f8`。各项以实际实现和验收记录为准。

范围：修复子 Agent 回传及任务详情的数据获取，在现有工作项中展示实际记录的计划、思考、对话和工具调用；PC 与 iOS 使用同一服务端数据。保留原会话的交付和权限入口、任务列表和工作项入口；不增加独立过程列表，不恢复已删除的“工作记录”标题或 Agent 名称后缀。PC 侧栏与 MCP 错误提示遵守[最新交互约束](<Muse Desktop PC交互移植实施任务TODO（Morde审查修订版）.md#pc-interaction-contract>)，与旧设计稿冲突时以该约束为准。继续使用 DSH；仅在本地修改和验证，使用合成数据。

状态：`[ ]` 表示未完成，括号注明进行中或待验证；完成实现且通过该项验收后标记 `[x]`。依赖不表示可跳过对应验收。

## 接口变化

| 接口 / 模块 | 变化及调用方 |
|---|---|
| 已有 `GET /api/tasks/{id}`、`GET /api/tasks/{id}/steps/{step_id}` | 为可确认的 Agent 提供稳定展示名称，并为可关联的工具步骤提供过程记录关联；保留已有字段。PC、iOS 读取新增字段，关联不明时按未知处理。 |
| 拟新增 `GET /api/tasks/{id}/activity` | 使用 `agent_id` 分页读取指定 Agent，或使用 `scope=unassigned` 读取属于该任务但归属未确认的记录。返回稳定 ID、类型、可确认的任务版本、内容预览、状态、各来源已提交水位和游标；包含有记录的计划版本。游标绑定对应查询范围，每次校验任务、Agent 和资源权限。 |
| 拟新增 `GET /api/tasks/{id}/activity/{record_id}` | 分页读取已保存的计划、思考、对话或工具内容；返回内容来源、完整性和下一页游标。无权或跨任务访问不得返回内容；响应 `no-store`。 |
| 已有子 Agent 结算 / `dsh_job_output` | 结算分开保存短摘要与经 checkpoint 校验的完整结果引用；长输出游标增加事件内字节偏移，保留旧 `after_seq` 请求语义。同步委派补齐等价读取能力。 |
| 已有模型响应与 DSH 适配 | 传递并持久关联思考文本、思考摘要或来源未知的类型；仅在模型与配置支持时请求摘要。历史记录来源不明时保持未知。 |

现有任务 SSE 继续作为刷新信号；过程内容通过上述只读接口获取。实施时同步更新 `server/openapi/portal.yaml`、PC/iOS 客户端类型；不开放管理员接口或原始 checkpoint。

## 实施任务

- [x] **T01 · 修复子 Agent 长结果回传**
  - 修改：`runtime/morde-cloud-runtime/src/engine.mjs`、`server/internal/worker/cloud_dsh_{session_tree,jobs,checkpoint_history}.go`、`server/internal/app/agent_sessions.go` 和相关存储 / 迁移。短摘要对齐 `project/openclaw/packages/agent-core/src/harness/compaction/compaction-summary-budget.ts` 的持久摘要默认上限 16,000 个 UTF-16 代码单元；安全截断时附标记。另设 64 KiB UTF-8 字节防线，独立于字符上限，未引入 token 限制。旧记录校验保留 2,048 字节兼容边界，但不限制新摘要。完整结果绑定会话、调用、checkpoint 水位及校验值，调整原有“摘要等于完整结果”的成功校验。
  - 实现：同步和后台委派均能读取实际结果；分页支持单条消息超过 32 KiB，单页不超过 32 KiB、单份已提交结果不超过 1 MiB；恢复、重复结算和旧 `after_seq` 不丢结果、不重复执行。未记录、超过上限或校验失败时不报成功。
  - 验收：隔离环境覆盖 16,000 UTF-16 代码单元边界、中文和 emoji 安全截断、超过 32 KiB 的分页、超限、同步 / 后台、断点恢复及重复结算；完整结果与 checkpoint 一致。
  - 验证（2026-11-29）：Node 摘要边界测试确认 2,049 字节新摘要有效、16,000 UTF-16 代码单元边界及安全截断；`go test ./internal/worker -run 'TestCloudDSHChildSummary' -count=1` 通过，覆盖新摘要超过旧记录 2,048 字节兼容边界；完整 `go test ./internal/worker -count=1` 通过，包含长消息 UTF-8 分页、结果引用校验、后台恢复和重复结算。
  - 本轮补充：一次性本地 Postgres 中，`TestStep5*`、`TestPostgresAgentCheckpoint*`、`TestPostgresBackgroundAgentJobsListAndCancelFence`、`TestPostgresTaskTool*`、`TestNested*` 和 `TestPostgresTaskValidationEvidenceResolvesFinalResultAndDelegatedStep` 均通过。初次运行发现旧集成测试成功结算仍未提供必需的结果字节数与 SHA-256；已更新合成夹具，让检查能到达计划依赖、撤销/取消栅栏和 checkpoint 断点断言。只改测试夹具，未改生产逻辑；临时 Postgres 容器已停止并删除。

- [x] **T02 · 固定 Agent 名称和记录归属**
  - 修改：`server/internal/app`、`server/internal/store/postgres/agent_sessions.go`、任务查询和必要迁移。子会话创建时在任务内按父子关系稳定分配名称；历史会话仅按已有可靠身份和顺序关联，无法确认的归属或任务版本标为未知。
  - 验收：并发创建、刷新、恢复和跨端读取时同一会话名称不变；旧记录缺少依据时不猜测，不把并行事件排序为因果关系。
  - 验证（2026-11-29）：本机 `morde-local-postgres` 临时测试库中，迁移下探 / 重放后的历史名称回填、并发创建、重放和查询稳定性集成测试通过。

- [x] **T03 · 接入可用的模型思考摘要**
  - 修改：`server/internal/model/responses.go`、Model Gateway、DSH Worker 及必要的持久化合同。对支持且已配置的模型请求并解析摘要；保留现有智谱思考文本，确保重启后仍能区分原文、摘要和 Agent 发言。摘要仅按实际来源投影，不能当作模型原始思考回放。
  - 验收：用可控响应覆盖原文、摘要、模型未提供、中断已保存部分和中断未保存；不生成虚构思考，不把摘要冒充原文。
  - 验证（2026-11-29）：Responses 适配、流式中断、加密响应重放和 Worker checkpoint 分类定向测试通过；模型未提供时不合成摘要。

- [x] **T04 · 提供授权后的过程记录**
  - 修改：`server/internal/api`、`server/internal/app`、`server/internal/store/postgres`、`server/openapi/portal.yaml` 和客户端 API 类型。读取已提交 checkpoint、已有任务计划和工具详情，提供上述活动及内容分页接口；提供实际存在的历史计划版本。
  - 实现：以任务、Agent、事件及调用身份去重；委派和回传分别保留。支持已记录、未记录、截断、过期、受限和读取失败；文件正文只展示当时保存且仍获授权的结果。每页重新鉴权，限制并发、扫描量和大小；不返回系统提示、凭据或无法确认权限的内容。
  - 验收：检查跨用户、跨任务、撤权、游标越权及脱敏；分页中新增事件、缺失历史和关联不明均如实返回，读取过程不执行工具。
  - 验证（2026-11-29）：app 活动记录权限 / 游标 / UTF-8 内容分页定向测试、API 全套测试通过；覆盖跨范围游标、只读 no-store 路由及撤权后拒绝读取。

- [ ] **T05 · 接入 PC 任务详情**（代码与 DTO 已接入；实际隔离客户端已覆盖基础任务和流式独立任务；完整交互验收待完成）
  - 修改：`web/portal/src/routes/Assistant.tsx` 及对应 API / 测试。现有 `MAIN / SUBAGENT` 分组展示真实计划、思考、委派、回传和工具工作项；Agent 发言以“对话”工作项与步骤排列，点击后才读取详情，长内容可滚动。侧栏不恢复“结果整理”“验证依据”模块或技术验收表单；结果依据及必要确认从原会话按需查看。
  - 实现：复用任务 SSE，页面可见且任务运行时有界补读各 Agent 水位，结束后补读；刷新、重连按记录 ID 去重，旧版本不覆盖新状态。
  - 验收：在实际 `morde-pc` 中操作任务详情，验证对话和步骤按已知顺序排列、点击详情、长内容滚动与返回列表，以及子 Agent、分页、无内容、刷新重连、撤权和返回位置。不同来源没有统一因果序号时按保存时间近似合并并说明，不把它当作精确执行顺序；原会话仍可打开结果、依据和必要确认。
  - 验证（2026-11-29）：在独立 bundle ID 和临时用户数据目录运行的本地 `morde-pc` 中，用合成账号从对话发起任务、打开任务列表和详情，并查看 MAIN 工作项及恢复状态；同一任务 `q2bcb038` 显示已确认工作和“待核对”步骤，活动记录正常加载。`Assistant.test.tsx` 组件回归覆盖 MAIN / SUBAGENT 分组、计划版本、Agent 回传、活动及正文分页、返回位置、显式未记录状态、增量刷新按 ID 去重和拒绝旧 `task_version`；新增计划版本、子 Agent 回传、增量去重 3 个回归用例。整份 Assistant 路由测试 357/357 通过，Portal `npm run typecheck` 通过。组件测试不能替代实际客户端的多 Agent、分页、断线重连和返回位置验收，故 T05 保持未完成。
  - 补充复验（2026-11-29）：按用户选择重新绑定隔离 PC 窗口；`make pc` 的 Portal 与 Workbench 构建通过，但目标 bundle 的 CUA 无障碍绑定返回 `AXError.cannotComplete`，未能在该窗口继续执行交互验收。未查看或操作常规 Electron 用户会话，也未输入账号凭据；此次失败不改变此前 `q2bcb038` 基础场景通过的记录，T05 仍未完成。
  - 补充验证（2026-11-30）：本地 `release` 快进至 `1e70f77e` 后，以独立 `MORDE_TEST_USER_DATA` 运行 `make pc` 并从实际 PC 客户端登录本地合成夹具。任务 `qyfedn0h` 的详情显示 MAIN 工作项；流式首段可见，随后独立任务 `qt17f9a1` 的回复单独显示，未与前一任务合并；夹具 `/verify/stream` 返回 200。夹具自动停服后 PC 显示网络不可用，最终流式尾段未能在 UI 中刷新确认，因此 T05 仍未完成。
  - 补充验证（2026-12-01）：`Assistant.test.tsx` 396/396 和类型检查通过；使用 `make pc` 构建的隔离实际客户端与本地合成任务，验证两条“对话”与步骤混排、长对话滚动及返回列表，且侧栏无结果整理、验证依据和技术表单。真实多 Agent、分页、撤权和重连组合仍待验，T05 保持未完成。[执行记录](../验证记录/Morde-Harness-首批两条交付流程执行记录.md)

- [x] **T06 · 接入 iOS 任务详情**（同一活动 / 内容接口已接入；实际 PC 与 iOS 共享任务对照通过）
  - 修改：`clients/nanoMuse/android/src/ios/NanoMuse/MIFTaskViews.swift`、`clients/nanoMuse/android/src/ios/Morde/MordeApp.swift`、`MordeCredentialExpiry.swift` 及相关测试。接入同一活动 / 内容接口和稳定名称；前台补读、后台停止轮询，切换账号或撤权清除旧内容。
  - 验收：在 iOS 原生客户端查看同一测试任务，工作项、名称、状态和缺失提示与 PC 一致；详情分页、返回位置及账号切换正常。
  - 验证（2026-11-29）：MordeTaskEventIsolationTests 21 项通过；本地合成数据模拟器 UI 用例 `testMordeTaskDetailShowsMainAndSubagentActivitySeparateFromApproval` 1/1 通过，覆盖 Agent 分组、未知归属、详情分页和返回位置；`testMordeTaskDetailDropsLateResponseAfterAccountSwitch` 1/1 通过，确认账号切换后晚到的旧账号任务详情不会覆盖新账号页面。在独立数据目录的本地 `morde-pc` 中实际打开 Task `q2bcb038` 后，iOS 原生 UI 用例 `testRecoveryUnknownFromSharedLocalPortalIsVisibleOnNativeIOS` 登录同一合成账号查看同一 Task；两端显示一致的原始目标、已确认工作项及 `waiting_user` / 结果待核对状态，夹具跨端断言通过。
  - 补充验证（2026-11-30）：本地模拟器 XCTest `testTaskActivitySSEReconnectsWithoutLosingHistoryOrRegressingCursor` 1/1 通过；与 PC 同一合成任务断线重连，`/verify/reconnect` 返回 200，确认游标未回退且旧、新工作项仍可见。

- [ ] **T07 · 综合验收并同步文档**（文档已同步；恢复未知场景的实际 PC / iOS 共享任务验收通过，完整综合场景待完成）
  - 修改：[需求文档](Morde_任务详情运行过程展示需求文档.md)、[可观测设计](Morde-Harness可观测系统设计方案.md)、[Harness 总流程](../Morde%20复刻%20Muse%20最终流程与开发设计.md)和实际验证记录；同步已删除标题等最新设计，记录用户侧投影权限与实现状态。
  - 验收：用本地隔离环境与合成数据，执行并发子 Agent、计划变更、工具失败 / 未知、权限失效、断网恢复及无重复执行；使用 `make pc` 启动实际 `morde-pc`，并在 iOS 原生客户端验证同一任务。环境或客户端不可用时记录未覆盖项，不能将单元测试或设计稿视为实机验收通过。
  - 验证（2026-11-29）：新增 stream 场景 iOS XCTest `testTaskActivitySSEReconnectsWithoutLosingHistoryOrRegressingCursor`，要求 Portal fixture 中 browser / iOS 两端同时订阅同一 Task，断开后由 fixture 校验双端续连及游标不回退，再确认旧记录仍在 iOS 详情中；Swift 语法解析通过。Xcode `test` 与 `build-for-testing` 均在 app / test runner 编译阶段以 exit 75 中断，没有测试结果；此用例仍待本地 Postgres、实际 PC watcher 和 XCTest fixture 参数齐备后运行。新增 `TestBrowserActivitySelectionSupportsRecoveryFailureComposite` 并通过，仅验证失败、恢复未知、stream、MCP 重试与完成竞争可编排及 reconnect 校验要求，不代表这些场景已运行或跨端验收通过。子 Agent 结算、checkpoint 恢复、取消栅栏和工具失败的 PostgreSQL 分层测试通过，但不等于并发 Agent 的跨端综合验收。
  - 补充验证（2026-11-30）：本地 PostgreSQL 合成 fixture 的 `TestConversationBrowserAcceptance` 通过（719.36 秒）；stream 与 stream-other 两个 Task 分别完成，`/verify/reconnect` 与 `/verify/stream` 均返回 200。iOS 重连 XCTest 1/1 通过；更新后的 `make pc` 实际 UI 可见流式首段与独立任务回复。该轮只覆盖流式/重连及任务隔离，不代表并发子 Agent、计划变更、权限撤销、失败/未知工具和副作用去重的完整矩阵已通过。

执行顺序：T01 → T02 → T03 → T04 → T05 / T06 → T07。实施时优先复用当前 DSH 会话、checkpoint 与工具机制；若需新增或升级插件，先核对兼容性和许可证。

## 综合验证记录（2026-11-30）

- 通过：`go test ./internal/worker -count=1`（79.525 秒）；`go test ./internal/app -run 'TestTaskActivity|TestTaskTerminalDelivery' -count=1`（0.664 秒）。
- 通过：`web/portal` 中 `npm test -- src/routes/Assistant.test.tsx`，366/366；`make pc` 在最新本地 `release@1e70f77e` 上构建 Portal、Workbench、语音辅助和桌面端并启动实际 PC 客户端。
- 通过：本地 PostgreSQL 合成活动夹具 `TestConversationBrowserAcceptance`（719.36 秒）；`/verify/reconnect` 和 `/verify/stream` 均返回 200。此夹具进程在分支快进前启动；PC UI 则在快进后的 release 代码构建上验收。
- 通过：模拟器 `testTaskActivitySSEReconnectsWithoutLosingHistoryOrRegressingCursor` 1/1；同一任务中双端断线重连后，旧记录和新进度仍可见，游标不回退。
- PC UI 观察：隔离账号从对话打开 Task 详情，看到 MAIN 工作项；收到流式首段后发起另一个独立任务，两条消息分别显示，独立任务返回实际合成结果。夹具自动停服后 PC 出现网络错误提示，最终流式尾段未能在 UI 刷新确认；不将这项记为通过。
- 尚未覆盖：T05 的真实 PC 多 Agent、长内容分页、空内容、刷新/重连去重和返回位置组合；T07 的并发子 Agent、计划更新、失败/未知工具、权限撤销、完整 UI 断网恢复以及已完成副作用不重复执行。两项继续保持未完成。

## 综合验证记录（2026-11-29）

- 通过：`go test ./internal/app -run 'TestTaskActivity|TestAgentChildSession|TestTaskModelResponse|TestTaskModelGatewayReturnsSignedPureTextTruncationForBoundedContinuation' -count=1`；`go test ./internal/api -count=1`；完整 `go test ./internal/worker -count=1`；Node 子 Agent 摘要边界测试。
- 通过（本轮）：`go test ./internal/app -run '^TestTaskActivity' -count=1`；`go test ./internal/store/postgres -run '^TestBrowserActivitySelectionSupportsRecoveryFailureComposite$' -count=1`；前者覆盖 Task 活动权限/分页用例，后者只验证合成场景选择与 reconnect 预期。
- 通过：`web/portal` 的 `npm run typecheck` 和 `npm test -- src/app/api.test.ts src/routes/Assistant.test.tsx`（2 个测试文件、430 项）；Assistant 路由单文件 357/357；旧 `task_version`、空内容 2 个回归用例以及计划版本、子 Agent 回传、稳定 ID 增量去重 3 个新用例均通过；OpenAPI 类型生成和 `git diff --check`。
- Lint：新增的 `Assistant.test.tsx` 定向 ESLint 检查通过。对 `Assistant.tsx` 与测试文件执行严格 ESLint 时报告一项已有警告：`Assistant.tsx:3063` 的 `localFinalDeliveries` 令 `useEffect` 依赖变化；该代码不在本次差异中，未在本任务内调整。
- 通过：iOS `MordeTaskEventIsolationTests` 21 项；`IOS03SimulatorAcceptanceUITests.testMordeTaskDetailShowsMainAndSubagentActivitySeparateFromApproval`、`testMordeTaskDetailDropsLateResponseAfterAccountSwitch`、`testRecoveryUnknownFromSharedLocalPortalIsVisibleOnNativeIOS`（本地合成数据，分别 1/1、1/1、1/1）。`go test ./internal/store/postgres -run '^TestConversationBrowserAcceptance$' -count=1` 使用本机 PostgreSQL 临时测试库通过（432.509 秒）；实际隔离 `morde-pc` UI 与 iOS 原生客户端都读取并展示同一 Task。为使夹具活动接口与生产配置一致，本次为其 `TaskService` 接上步骤详情和 Agent 活动记录密封器。
- PC UI 验证使用独立 bundle ID 和临时用户数据目录，没有操作含个人会话的 Electron 窗口；本机 PostgreSQL 测试库由 helper 创建并清理，没有访问测试服务器或修改已有业务数据。
- 追加 PC 复验：在相同隔离用户数据目录重启 `make pc` 时 Portal / Workbench 构建成功；CUA 绑定隔离 bundle 返回 `AXError.cannotComplete`，没有完成额外页面交互。常规 Electron 窗口未被检查或操作；T05 仍按未完成处理。
- 未覆盖：T05 尚未在实际 PC 客户端操作多 Agent 活动、多页历史、空内容、刷新 / 重连和返回位置的完整组合；组件测试覆盖不等于实机验收。T07 尚未执行一个综合跨端套件验证同一任务内并发子 Agent、计划修改、失败 / 未知工具、任务读取权限撤销、PC+iOS UI 断网恢复及已确认副作用不重复执行。app 级本轮新增测试证明撤权后活动续页和内容续页均会重新鉴权；新 iOS stream 用例尚未能在真机夹具运行。现有 `recovery-unknown` 只证明单场景跨端读取；其他服务端 / 组件测试是分层证据，不能替代综合闭环。因此 T05、T07 保持未完成。
- 额外回归结果：完整 `go test ./internal/app -count=1` 有一项已有路由测试 `TestConversationRouteGatewayJoinsFollowupToSameDeliverable` 失败，断言的路由决策缺少 Task ID；本次活动记录、模型摘要定向测试通过。此项不属于任务详情改动范围，保留为待单独排查项。
