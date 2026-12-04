# Morde Harness 首批两条交付流程执行记录

2026-11-30 · 初始行为基线 `release@66997924e8480942445bd98be57a9c8b4cd82b69` · [实施 TODO](../design/Morde-Harness-首批两条交付流程实施TODO.md)

## S00 · 首批样本

| 样本 | 冻结项 | 现版结果与待验 |
| --- | --- | --- |
| C07 · 筛选空状态 | 原生 PC「头像 → 项目 → 项目 Todo 与工作项」，启用测试项目的 `project_work_items_v2`；分别发送[产品叙述和设计标注](fixtures/harness-first-two/C07-agent-inputs.md)。三条合成工作项，筛选目标分类为零；项目原始为空与请求失败分开。隔离副本、仅改工作项区、不合并、不发布、不改共享项目。 | 同 SHA 实际 Portal 组件渲染的发布版原断言与现状观察通过，两处空态未区分；要求结果区可点「清除筛选」的合同按预期失败。该观察不等同原生 PC。UI 规范的仓库外副本仍待同授权版本核对；测试版项目、模型与原生入口、隔夜和双端尚未签收。 |
| G13 · 值的序列化错误 | [spf13/pflag #413](https://github.com/spf13/pflag/issues/413) 是普通数据正确性问题。修前 [v1.0.5 固定提交](https://github.com/spf13/pflag/tree/2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab)，源码独立解包，不以当前分支替代；只读公开 Issue，写授权隔离副本。对外推送、PR、合并为零；不向 Agent 提供后来的修复或留出。 | Issue 与完整 SHA 已核对。Go 1.24.11、无网络运行，公开测试在目标断言报告旧值为空；移除附加断言后既有测试通过。两个命令均用 `-vet=off` 单独测业务功能；默认 Go 1.27.1 运行先遇到上游既有 `flag_test.go:1221` 的 vet 告警，不得计作缺陷红例。实际 Morde 只读来源/工作区的授权，以及 Agent 自己从红转绿、独立留出、原生 PC 原会话交付尚未验。G04 合成项不替代此样本。 |

独立验收者使用候选之外的留出用例，输入给 Agent 仅用上表的公开现象和约束。C07 分别核查原始空列表、筛选无结果、错误、恢复、相邻的查询与排序；被变更验收项必须用新候选重新核验，不复制旧绿灯。G13 比较同一测试定义在修前与最终候选的实际结果，只有业务断言失败可计红。故障控制包括候选 A 的迟到回执、限流、已执行写回执丢失和重新启动；最终由独立验收者从原会话实际点击成品。记录工作区、模型实际 ID 与额度、正式消息和端上回执后才可冻结正式端到端运行。

指定测试服务无凭据探测：`/healthz`、`/api/capabilities` 为 HTTP 200，只确认服务可达，未获得候选版本；没有登录、部署或改数据库，不能用该探测作为通过证据。

### S00 冻结（2026-11-30）

- 冻结清单：`fixtures/harness-first-two/FREEZE.md`。基线 `release@a31e8a3c016e1f122b705b8d87a8335f4ef04d3e`；基线构建 `go build ./...` + `go vet`（app/worker/store/postgres）通过，结论 `BASELINE-BUILD-OK`。
- C07 三文件 sha256 已登记（inputs `7aa631e6…`、png `55934043…`、svg `83583858…`）；G13 #413 / v1.0.5 / 固定提交 `2e9d26c8…`；正式端到端配置与 Holdout 边界一并冻结。
- 注意：仓库内 pflag 只在 `clients/nanoMuse/android/deps/rclone-mobile/go.sum`（v1.0.10，间接依赖），与 G13 复现无关；B01 按记录 SHA 独立取源码。

## S01a · 初始交办来源

路由创建普通 Task 时，在同一事务的初始事件上下文固定起始用户消息 ID；恢复重读时核对同一账号、发起者、会话、Task、边界序列、主路由和长消息源。不复制消息正文或扩大权限；既有无标签记录仍按原边界读取，内部直接工具路线不变。本项只提供初始交办来源，不包括后续修订绑定、验收项、候选及资源解析的合同，也不改变实际接管确认。

- 基线红例：断线重发返回原消息且只创建一个 Task，但初始事件没有来源引用；新集成测试在此断言上失败。
- 候选实测：隔离 PostgreSQL 16 中，新的断线重投与来源篡改用例和相邻 9 组路由/上下文回归各通过 3 轮（30 个顶层执行）；另有 4 组项目成员/Workspace/修订隔离用例通过，均未跳过。不以此勾选 S01 全项、PC、iOS 或真实模型。


## S01b · 初始验收建议

已有路由结果可以生成有界验收建议，但普通 Task 的初始上下文原先不带它。现在建议与固定起始消息在同一事务持久化，首修订进入 DSH 时作为不可信建议并将用户原话保留为唯一当前请求。没有来源引用或格式不合法则拒绝恢复；后续修订不能继承为当前建议。它不变更授权、资源、Objective 或正式验收结果。真实项目资源解析和要求清单仍未完成。

- 对照基线：隔离 PG 新回归在 `initial_acceptance_proposal` 为空处失败；不能用路由模型历史或接管消息补写已经存在的旧 Task。
- 候选：Worker 六组初始上下文测试各通过三轮；核对建议标签、当前原话及后续修订不继承。隔离 PostgreSQL 16 五组（原消息和验收建议绑定、长消息、项目 Workspace 和发起人）各通过三轮，共 15 次顶层执行，未跳过。无真实模型或实际客户端通过结论。

## A01a · C07 可评审改动方法

新增 `reviewable-product-change@1`，复用既有 Task 技能目录与只读读取工具。模型只在需要时读取；读不到时不猜路径或执行命令。流程区分真实入口与演示，明确需求改动、相邻状态、最终候选与核验层次；纯设计评审仍保持只读。App 六组定向技能测试各通过三轮，覆盖 hostless 按需读、现有授权收窄、内容摘要、原有目录和恢复，未增加工具或权限。待接入 S02 能力选择、附件/项目约定与正式验收项，待真实 PC 和模型流程。


## S01c · 延迟绑定项目工作区的原选择围栏

普通路由创建 Task 时仍不因为工作区选择而授予能力。延迟首次绑定工作区时，从原 Task 事件确认哪条请求是起点，显式改目标时以当前已生效修订为准；比较接受时保留的项目工作区所有者、资源版本、输入修订和清单摘要。资源变化后按冲突拒绝，既不把新版本悄悄当作旧输入，也不保存授权围栏。主机入口共用该检查，个人和未携带快照的历史任务保留原规则，原有逐次授权、租约和已绑定候选的恢复规则不变。

- 红例：在已有真实 PostgreSQL 路由、项目成员权限及 Runtime/Agent 租约下，旧实现接受与原收件摘要不符的输入，也接受已改变的项目资源版本。当前未改变的正对照能完成绑定。
- 隔离 PostgreSQL 16 主组 11 项各跑 3 轮、补充授权与快照组 5 项，App 测试另 7 项，合计 45 次顶层执行通过且无跳过。没有用真实模型调用、PC/iOS 原生或部署环境验证该增量，未勾选 S01 或任一用户侧签收。

## S01d · 正式计划核对起始消息来源

正式验收计划的 `current_task_input` 来源以前只按已应用用户消息的先后选择，没有核对任务创建时固定的起始回执。现在在读取当前运行的 Task 及其修订、会话和 Agent 身份的同一事务里，已有路由回执的任务还须核对消息 ID、所有者、发起者、会话、边界序号和非重复主路由。正式计划仍使用数据库原消息的摘要，不引用路由建议；直接和旧 Task 保留已有路径。未改变工具权限、后续消息来源或验收项含义。

- 红例（`3098cb66`）：真实测试数据库创建普通路由 Task、领取并启动 Agent。未损坏记录的正对照返回原消息 ID 与摘要；测试故意把小范围的起始回执换成另一 ID 后，旧实现仍接受并返回按顺序选出的来源，触发失败断言。
- 候选：隔离 PostgreSQL 16 的起始回执、旧 Task/确切消息、断线幂等、初始建议和工作区围栏共五组，各三轮；应用层计划要求清单/schema 四组，各三轮。共 27 次顶层执行通过、无跳过。逐条实际覆盖、后续修订和真实 PC/iOS 端到端仍未验收，不勾选 S01。

## S01e · 确认必须匹配最新计划

隔离 PostgreSQL 夹具从真实收件路径提交两条用户明确要求，单独给路由第三条建议。原请求 ID 与摘要相同的两个候选分别覆盖真实要求，以及漏掉一条并将建议写成必做。正确候选在用户确认前不是完整证据，用户确认后只能证明要求清单已确认，不能证明执行结果。替换后的候选保持待验：合法描述、来源摘要和内部映射都不能代替用户确认。

- 红例（`f0ae16b7`）：已有用户确认的候选被另一计划替换后，持有旧计划的复核器仍能按旧计划版本取回旧确认，并错误地将旧要求集标记为当前已确认。新回放先读取当前 Task 修订中的最新计划，再匹配计划版本、清单摘要和原有确认围栏，失配不使用旧确认。
- 这里测的是同一 Task 修订中的**计划换版**，不是新用户消息触发的完整 Task 修订、恢复或原生客户端交付。替换候选在服务端可登记为草案；系统不会自动把自然语言需求与测试判据视为完全等价。后续还要验证真实会话修订、结果失效与用户实际确认入口。

- 回归：隔离 PostgreSQL 16 五组、应用层回放七组、确认 API 三组各跑三轮，合计 45 次顶层执行通过、无跳过。覆盖同一修订内新旧计划的确认隔离、未确认候选待验、当前确认正常以及已有最终候选与 runner 门禁。

## S01f · 会话修订受理时撤下旧要求确认

正式走原会话收件、路由、创建 Task、落计划、用户确认，再走原会话的 `update` 路由。旧执行进入安全停止、Task 的目标修订先于当前执行修订生效时，详情端点仍可供查旧计划，但不投影旧计划的要求确认。任务历史、实际停止与重启机制没有改变。

- 红例（`4dffe6cb`）：在同一持久 Task 已经转为 `pausing`（当前修订 0、目标修订 1）时，写端已经拒绝再次确认旧计划；但重连读取 Task 详情还返回旧计划“要求已确认”。新读端在同一 Task 快照检查两个修订一致才投影确认。
- 范围：这是服务端 Task 详情读写一致性验证，不是实际客户端断网重连或任务修订后的每一条测试证据都已验收。S01 保持进行中。

- 回归：隔离 PostgreSQL 16 六组各跑三轮，18 次顶层执行通过、无跳过；包含 6 次真实本地 DSH 子进程、受控模型替身的修订停止与重新领取，验证新输入进入重启后的会话且独立任务不受影响。不是厂商模型或原生客户端验收。

## S01g · 要求覆盖、修订后验证证据与其他资源

新增每修订绑定记录 `task_harness_bindings`（迁移 00304）及要求与资源子表：路由建 Task 的同一事务落初始绑定（来源消息、初始验收建议、允许效果、项目 Workspace/附件资源）；`ResolveHarnessBinding` 每次按最新计划重验要求来源与验收映射，未覆盖的要求与改动后的资源均以阻塞原因返回，不静默采用。用户改要求受理时旧绑定随即失效，生效的新修订重得待定绑定，旧要求与旧证据不带入新修订。验证裁决的审批与重复错误事实只用本修订的步骤重算，旧修订步骤不再计入。

- 红例：无绑定时解析返回缺失阻塞；来源摘要被篡改的计划解析为阻塞且要求记为未覆盖；改要求受理后旧绑定解析为已失效；项目 Workspace 资源版本加一后解析为阻塞且存储版本仍为 1；旧修订两次失败加新修订一次成功不再算作已纠正。
- 范围：这是服务端绑定与裁决事实的修订隔离验证。`ResolveHarnessBinding` 尚未接入 Worker/DSH 派发（S02 的能力目录仍待做），绑定状态也不改变现有工具授权与租约；真实 PC/iOS/模型端到端仍待 V01–V03。

- 回归：隔离 PostgreSQL 16 五组新用例各跑三轮，15 次顶层执行通过、无跳过；相邻 21 组（要求确认、回放、裁决事实、路由修订、项目 Workspace）三轮共 62 次通过，另有 1 次仅临时库清理失败（`permission denied to terminate process`，两子断言均通过，单独重跑通过）；应用层整包通过。没有用真实模型调用、PC/iOS 原生或部署环境验证该增量。S01 服务端绑定至此完整。

## S02a · 工具接近上限时保全主 Agent 的验证入口

主 Agent 在 Broker 已授权的工具之外，还会加入验证证据和可选的子任务工具。旧逻辑先无条件加入四个子任务工具，目录过满时整项工作无法开始；在略低的上限也会把结果证据工具挤掉。现在保留 Broker 清单，目录还有空间时先为主 Agent 的结果证据留一位，再按剩余量容纳完整子任务管理工具组和可选委派。既有检查点按原来钉住的工具名、参数与当前授权恢复，不增加工具权限。

- 红例（`a31e8a3c`，将旧计算原样提取供测试）：给 Worker 有效的 57/58 项清单可启动；59/60 项没有结果证据工具；62/63 项有子任务能力时目录超长，整个启动失败。新场景核对原 Broker 的计划、MCP 发现/调用和提问仍可见，证据可用，子任务工具不会暴露一个残缺的组。
- 边界：此检查针对传给主会话工具组装器的清单；若 Broker 或附件增补已经占完 64 个席位，不会擅删已授权入口。还未验证真实模型能根据失败和授权变化选择可行的下一步，也不是最终 C07/G13 验收。

- Worker 回归：14 组各三轮，共 42 次顶层执行全部通过且未跳过。覆盖新旧目录、原检查点与权限撤回、既有附件与首轮工具配置、子任务运行及恢复不重放。

## S02b · 非缺陷改动的原会话回告保留待验状态

原会话结果领取一直对缺陷修复计划重放持久检查；没有 FixPlan 的产品/设计改动虽能保存验证步骤，却可能在回告里丢失这些步骤尚未核验这一事实。现在当前普通计划只要确实声明了验证步骤，原会话就保留覆盖待验提示；未声明测试的普通计划仍无该提示。已有修复计划的检查回放、正文发布和证据归属机制不变。

- 红例（`b9d2148a`）：隔离 PostgreSQL 走任务结果聚合、复核领取并发布普通产品改动，计划已保存待执行定向检查；原会话仅收到完成摘要，没有待验提示。修复后必须附上待验提示，不泄露 Task、检查 ID 或命令；已完成的普通无检查任务作为反向对照。
- 边界：这是回告分辨候选与已验收的保底行为，并非 DSH 已证明能在同一回合按具体缺口续做。产品交互观察仍待绑定最终候选，实机客户端与真实模型尚未运行。

- 回归：八组结果发布、修复/普通计划、审批与覆盖提示的隔离 PostgreSQL 测试各跑三轮，共 24 次顶层执行通过、无跳过。

## S00b · 双流程复验操作单与公开红例

- [C07 操作单](fixtures/harness-first-two/C07-setup.md) 与机器可读设置，明确 PC 真实产品入口、两种独立交办、种子、账号/权限、候选和晚到要求场景。独立核对依赖锁及输入/标注共四份 SHA-256；实际原生执行、正式预算/提供商与封存留出未登记。
- [G13 操作单](fixtures/harness-first-two/G13-setup.md) 新增两种等义交办、固定 `go.mod`/`go.sum` 的公开回放脚本。Linux Go 1.27.1 关网络依赖解析，原有测试通过，新断言确实在固定的修前提交报告 `got "", want "[]"`；同一未修版本作为候选会拒绝。被测 checkout 保持干净。公开断言不充当独立留出，未跑实际客户端、真实模型或上游写入。

## S06a · 发布成功必须对应同一候选清单

- 工作区发布服务原先收到相同操作键但不同、各自合法的输出清单时，能直接返回另一候选的成功回执；竞态下另一提交先完成也有同样风险。两条路径现在均以持久结果的清单摘要绑定本次候选，精确相同才复用原修订，不重读并写入另一套块。
- 无主机的已批准写入在响应丢失后也会查询回执。红例注入已产生一次效果后丢失响应、返回同操作键同请求而不同清单的回执，旧 Broker 错误返回成功；新 Broker 使用当前已重建的目标清单核对，冲突保持结果未知，走既有对账，未重派发。已存在、可证明的普通回执回放保持通过。
- 应用层 34 组定向检查各跑三轮，共 102 次顶层执行通过、无跳过。含两个关键红转绿、授权、正常重放、结果未知、文件/目录及产物验证。这里未证明所有后续恢复都能从历史记录重建完整候选，范围补丁、多文件原子发布及真实客户端打开差异仍待验。

## S02c · 交付前读取已观察的修复验证

新增内部只读接口，供后续主 Agent 的交付前决策使用。它从同一套持久验证回放取数，不借用结果审查领取权，不造最终工作区证明；核对当前 Task/目标修订、授权、Agent 会话与租约，在同一事务取得当前计划事件、可见的 Workspace 检查点和逐项观察。结果只包含检查和要求引用及回执/覆盖状态，不包含原始命令、日志或下一步执行权限。

- 隔离数据库场景：同一真实运行中 Task 启动前置检查时为待验；准确落库单项执行的成功回执后，仅返回该项已观察到成功，不能据此认定包含全部要求、覆盖 runner 范围或最终候选已验；错修订或错会话不给结果。
- 暂只接现有缺陷修复计划的绑定读取，尚未将它交给运行中的模型选择下一步，未引入自动重派发。另外两条流程的只读授权、原生观察、真实模型以及已知/未知失败的续做规则仍待完成。

- 回归：隔离 PostgreSQL 16 六组各跑三轮，18 次顶层执行通过、无跳过；同时保留旧确认失效、来源核对和最终结果回放的已有行为。

## S06b · 不可变工作区的大文件范围读取

此前整文件读取超过上限后，已绑定的无主机不可变 Workspace 没有能读取局部文本的入口。新增独立的只读工具，不变更已保存会话中的旧工具定义。合法窗口最多 4 KiB，验证涉及的内容块，输出所读字节范围、UTF-8 对齐的续读位置、文件与范围摘要和工作区修订。过期修订、授权失效、敏感和链接路径不附内容；观察摘要不代表整文件通过验收。

- 原测试的大文件取不到相应读取工具；候选从两个相邻块读出有目标的短文本，不依赖无关前缀，验证返回范围和续读，检查重放一致。动态目录与普通 Host 路径不增加这个工具。
- Broker 将新增读取工具放在原有 Host/Hub/MCP 能力之后，仅在可保留澄清和结果证据席位时加入；不挤掉已可用的工具。范围补丁、Host/live 路径、多文件交付和实际 PC 差异打开仍待完成。

- 回归：应用层 27 组、Worker 3 组各三轮，90 次顶层执行全部通过，无跳过。覆盖授权、快照、旧会话重放、工具容量和相邻读工具。未做部署、真实模型或实际客户端验收。

## S06d · 同一基线上的多文件候选补丁

- `morde_workspace_write` 在 immutable revision source 下接受最多 64 项 add/replace/delete，所有路径共享一个 `expected_revision`；replace/delete 还必须提供该基线文件的 `expected_sha256`。服务器重建完整候选 manifest，拒绝重复/重叠/敏感/越界路径及旧摘要不符，并在批准内容中列出每项动作、路径、旧摘要和候选清单 SHA-256。
- 批次复用既有 Task Workspace publish operation key 和 receipt；完整候选通过一次 `CommitTaskWorkspacePublish` 发布为单一 revision。E06 对每个路径执行 allowlist 检查，结果恢复从 receipt 为新增/替换文件登记 artifact、删除对应旧路径。live-directory 多文件调用明确拒绝，不会逐项部分执行。
- 定向验证：`cd server && go test ./internal/app -run '^(TestCloudDSHWorkspace|TestPendingTaskPlanRequirementRebase)' -count=1` 通过，包含 add/replace/delete 单 revision、逐项审批预览、旧摘要错配、无效/重叠路径、operation key 重放与提交失败后的同键重试；`cd server && go test ./internal/store/postgres -run '^(TestPostgresTaskCompletionRequiresAttestationAfterLegacyPlan|TestPostgresCloudDSHTaskPlanPersistsAndReplaysRequirementRebase|TestConversationRouteCreatesOneHostlessTaskAndRecordsRevisionIntent|TestTaskWorkspacePublish)' -count=1` 通过，覆盖 PostgreSQL rebase 及既有持久发布收据/提交回归。`cd server && go test ./... -count=1` 全量通过；`git diff --check` 通过。
- 尚未把新 patch App 路径直接跑进真实 PostgreSQL、未做分块 hunk 写入/大文件候选，也未从原生 PC 打开候选差异。没有调用真实模型、Portal 或部署服务。

## S06e · 大文件范围补丁与候选发布回滚

- `morde_workspace_read_range` 现在允许定位至 300 MiB 文件中的最多 16 KiB 范围。不可变 Workspace 的 `morde_workspace_write` 增加 `patch` 操作；最多 16 个不重叠 hunk，各自绑定旧范围 SHA-256，文件还绑定原始 SHA-256。服务端逐块校验原文件与 UTF-8 边界，重建完整候选 manifest；审批预览列出变更路径、文件摘要、范围偏移及替换内容摘要。多文件/多 hunk 获批后仍只发布一个修订，live-directory 批量 patch 明确拒绝。
- `cd server && go test ./internal/app -run '^TestCloudDSHWorkspace' -count=1` 通过；`cd server && go test ./internal/app -count=1` 通过。覆盖大于 2 MiB 文件跨块范围读取与 patch、文件和范围摘要失配、UTF-8 rune 边界、候选审批/提交和原有 Workspace 写入行为。
- 使用本地临时 PostgreSQL 16 执行 `cd server && go test ./internal/store/postgres -run '^TestTaskWorkspacePublish' -count=1` 通过；其中注入 `workspace_changes` 约束失败后确认事务完整回滚，同一操作键重试后成功发布分块候选。`git diff --check` 通过。
- Goose 首轮测试发现既有迁移 `00296_task_followup_links.sql` 缺少 `-- +goose Up` 标记，迁移加载器无法解析。补入该解析标记，SQL 正文及 schema 语义未改。
- 本轮随后运行 `CH_TEST_DATABASE_URL=<本地隔离 PostgreSQL 16> go test ./... -count=1`；应用包及已完成的其他包通过，但全量命令以 `internal/worker` 失败退出（包耗时 505.503 秒）。该次工具输出在 3,331 行日志截断，未保留具体失败用例；目前不能记为全量通过，需在最终集成后单独重跑并捕获失败详情。
- PC 用 `make pc` 成功构建并启动实际 `morde-pc`，从原生窗口观察到对话入口和输入框；没有提交消息、运行 Task 或打开候选，因此这只证明客户端可启动，不计作 S06 功能验收。差异/产物从原会话打开、PC 实机功能验收、基线并发冲突和崩溃恢复仍待完成；没有调用真实模型、Portal、部署服务或外部数据库。

## S01g · 当前 Harness 绑定进入 DSH Task 会话

服务端从当前运行的 Task、授权、目标和同修订计划构造 `harness_binding`，不把它当授权或验证证据。Worker 仅在使用服务端 Broker 解析器时，将该绑定放进 DSH Task start 帧，并校验 Task/所有者/发起者/修订/授权版本、精确能力名和帧大小。Node Account Runtime 对身份、权限范围、能力名、清单状态和大小再次校验；system prompt 明确要求把绑定数据视为不可信内容，不得从绑定本身宣称操作或验证已完成。

- 这次解决的是现有 Task/修订/权限/能力目录的可信投影与运行时边界；尚无按条目的 requirement receipt、Issue 到 Task 的固定基线记录、新修订绑定流水、结果发布仲裁或 PC/iOS 真实 Task 端到端。使用不含绑定解析器的测试适配器仍沿用原协议。
- 回归：`server` 全量 `go test ./internal/app -count=1` 与 `go test ./internal/worker -count=1` 通过；Node `test/runtime.test.mjs` 全量 243 项通过（0 失败、0 跳过）。PC 用 `make pc` 本地构建并启动，辅助树显示 Morde PC 对话入口和输入框；未发送消息或写入测试服务器，不计作 Harness 功能验收。

## S01h · 后续会话修订绑定原始消息

对原会话中的 update 路由，在创建修订意图的事务内固定来源消息 ID、会话、序号和正文 SHA-256。应用修订前重新校验来源身份与摘要；来源被篡改时，旧修订进入安全停止，更新保持待处理，不写入新修订。数据库约束阻止跨会话来源和已保存摘要变更，并发重复应用只允许一个路由获胜。

- 隔离 PostgreSQL 16 的 `TestConversationTaskRevisionBindsImmutableSourceAndFailsClosedOnTampering` 通过，覆盖两个并发应用、正确来源、跨会话来源拒绝、摘要不可变及正文篡改后的停止/不应用。
- `go test ./internal/app -count=1` 通过。该增量只固定后续修订的来源；逐条要求、候选与证据绑定以及真实 PC/iOS 验收仍未完成。

## S03a · 持久等待和唤醒底层契约

新增 Task 等待记录和去重事件模型、PostgreSQL migration `00293_task_external_waits.sql`、在当前租约/检查点下登记等待、随进度事务原子释放到 external-wait 队列、记录并去重外部事件，以及独立 Worker 对到期/复查/超时项的认领。双 Worker 竞争、修订和租约栅栏、checkpoint 匹配均有持久层覆盖。

- 回归：`go test ./internal/domain/task ./internal/worker -run 'TestTaskWait|TestTaskWorkerSchedulesDueWaits' -count=1 -v` 通过；隔离 PostgreSQL 16 的 `TestPostgresTaskWait` 集成组通过。正式 DSH 回合尚未按当前要求产生/提交等待，应用层无 wait outcome 读取，PC/iOS 和跨夜实测仍待做，因此 S03 只标进行中。

## S03b · 根 Agent 持久等待调用接入

增加仅根 Agent 可见的 `morde_task_wait`。它要求当前修订的计划与用户确认有效、等待项属于已确认要求清单、没有可继续的独立步骤，并校验租约、授权和根会话 checkpoint。DSH 先把打开的等待调用连同 checkpoint 写入并收到 ACK，再派发给 Broker；持久 CallID 关联预登记、等待释放及唤醒后的原结果消费，恢复不会重新执行等待前的外部操作。等待注册与 Task 转入 external-wait 队列仍在同一持久进度事务完成。

- 应用、Worker 与 Node 回归覆盖确认/范围门禁、子 Agent 不得等待、CallID/Task 修订栅栏，以及 checkpoint ACK 前不派发、ACK 失败时 fail closed。服务端全量 `go test ./... -count=1` 通过；数据库启用的来源绑定和 `TestPostgresTaskWait` 组另在隔离 PostgreSQL 16 上通过。Node 全量 `npm test` 为 340/340，通过且无跳过。
- 仍缺 PC/iOS 可见的等待对象和复查时间、真实 DSH/模型产生等待、跨夜恢复及用户端验收，因此不勾选 S03。

## S03c · 授权等待 outcome 与 PC/iOS 展示

- Task 详情现在投影当前修订的外部等待 outcome：active、ready 或 expired 状态、当前已确认计划中的要求文本、允许公开的唤醒事件、复查/到期时间及到期动作。投影要求当前/期望修订一致、等待归属当前 Task、当前授权快照仍有效且计划要求已经用户确认；受限详情省略该字段。CallID、OperationKey、要求内部 ID 和资源 ID 不进入响应。
- PC Assistant 显示等待要求、唤醒条件、复查时间与到期动作；隐藏旧修订详情。`npm test -- src/routes/Assistant.test.tsx --reporter=dot` 通过，371/371；`npm run typecheck` 通过。测试日志有既有 MSW unhandled-request 警告。
- iOS 对话/项目 Task 状态卡已接入同一 `external_wait` 字段和修订检查；客户端现在要求 current/desired revision 都存在且一致，并校验状态与等待原因。Requirements 数量/文本长度与 OpenAPI 的 64/2048 上限一致。最新合并后的原生 Debug simulator build 通过。模拟器 UI 验收未通过：iPhone 18 Pro 上两条用例失败，专用 `Morde C20 T3 Local UI` simulator 上复跑中文单测 1 条失败；均在 `launchLocalChat` 登录 fixture 阶段报 `NSURLErrorDomain -3003`、未进入已认证路由，因此没有执行新等待卡片断言。该失败定位为 UI 测试 fixture/登录前置，不能记作卡片通过，也不能据此判定卡片断言本身失败。
- 验证：合并后的 `go test ./... -count=1` 通过；隔离 PostgreSQL 16 下等待及连接器限流/重试组 `go test ./internal/store/postgres -run 'TestPostgresTaskWait|TestPostgresMCPConnector.*|TestPostgresConnector.*' -count=1` 通过；API/App 等待投影定向测试通过。`Assistant.test.tsx` 定向测试 371/371、类型检查与 portal build 通过；合并提交记录的 PC 对话/任务刷新回归为 375/375，4 个等待专项也通过。`make pc` 成功启动 `morde-pc`，已在实际客户端打开现有对话并查看任务状态；当前连接的会话没有返回 `external_wait` 数据，因此无法在 PC 内观察新等待卡片及其重连刷新。本次没有部署服务端，也未运行真实供应商模型等待或墙钟跨夜恢复。
- 因 iOS 卡片 UI 断言、真实 Task 从 PC 发起后的等待卡片/重连端到端、模型产生等待和跨夜恢复未验收，S03 保持进行中。

- 定时复查同样会使等待进入 `ready`，它不证明外部条件已满足。PC/iOS 对该状态提示等待服务端复查；PC 还覆盖等待更新到运行后移除等待卡片，以及该状态不要求审批/重试。与上游同步后的 PC 对话/任务刷新回归为 375/375，4 个等待专项通过，PC Web bundle 构建通过。首次实现的本地 PC 定向用例另为 371/371，`npm run typecheck` 通过。
- 授权读取复查还发现：若没有当前确认计划，等待 outcome 必须省略，但 Task 状态本身仍应可读；当前查询按授权版本过滤等待记录，避免因旧等待数据让整条 Task 详情读取失败。该路径和当前状态/复查语义的隔离 PostgreSQL、App 投影及 API 定向回归通过。

## S03d · 原生等待卡片 XCTest 对齐 · 2026-12-01

- 修正 iOS 模拟器测试对任务详情状态 accessibility ID 的查询，答复后的状态等待器也读取同一 ID。测试保留审批/拒绝按钮、澄清问题与文本提交、答复后完成状态，以及其他等待原因不显示审批/澄清控件的断言；移除动态详情模式未提供的任务取消页脚断言和错误地把 `current_step` 当作状态标签的断言。未改生产 UI。
- 验证：iPhone 18 Pro iOS 27.2 Simulator 上 `xcodebuild test -quiet -project clients/nanoMuse/android/src/ios/Morde.xcodeproj -scheme Morde-C20 -destination 'platform=iOS Simulator,id=ED1D3DA1-5FCE-4B3B-9589-551F3A7DDE06' -derivedDataPath /tmp/morde-ios03-wait-fixture-derived -resultBundlePath /tmp/morde-ios03-wait-fixture-verified.xcresult -only-testing:MordeUITests/IOS03SimulatorAcceptanceUITests/testMordeTaskWaitingDetailsShowApprovalAndClarificationControls -only-testing:MordeUITests/IOS03SimulatorAcceptanceUITests/testMordeTaskWaitingOtherReasonDoesNotShowApprovalControls` 通过，xcresult 为 2 passed、0 failed、0 skipped；`git diff --check` 通过。运行日志有既有 `MordeStandaloneApp.swift` invalid frame runtime warning。用例走本地 URLProtocol fixture，未验证真实服务端等待数据、模型等待或 PC/iOS 跨端任务。

## S06c · 合并范围读取并持久化源码位置

基于 S06b 的只读范围工具统一快照与 live Workspace 行为，最多单次 16 KiB、文件 2 MiB，按工具预期修订和可选全文件摘要读取；快照只验证所需及 UTF-8 边界附近的内容块，回执携带文件摘要、范围摘要和准确偏移。成功的 Task Workspace 读/搜索步骤可持久化来源位置；授权读者在 Task Step 详情看位置与摘要，不向普通结果页泄露源码正文。

- 回归：`go test ./internal/app -run 'TestCloudDSHWorkspace(Range|ReadRange)|TestOptionalWorkspaceRangeDoesNotDisplaceExistingCatalog|TestTaskToolWorkspaceSourceLocations' -count=1` 和 App 包全量通过。未实现局部候选补丁、写操作账本、多文件原子提交、重启找回候选以及原会话打开差异。

## B01a · 仓库限定的 GitHub 只读材料

现有已选仓库 MCP 目录增加 Issue 详情、精确 commit 元数据、指定完整 SHA 的目录树与文件读取。每次调用核对被选仓库、固定 SHA/路径和当前 Task scope；不增加写入、跨仓库、浮动引用或差异工具，不改变 Release/PR 原有授权。

- 回归：`go test ./internal/app -run 'TestGitHubScoped' -count=1` 定向组通过，之后 App 包全量通过。只读材料能力已接入；尚未把 Issue/commit/tree/source SHA 事务化绑定为 G13 baseline receipt，也未验证真实账号授权、工作区 checkout 身份或缺权回告，所以 B01 仍进行中。

## B01b · 将已批准的只读 Issue 材料绑定为基线回执

- 选中 MCP 的本地 `resolve_issue_baseline` 只处理同一 Task/修订内已有的 Issue、固定 commit、精确 SHA tree 和 source 文件只读调用。它重新核对每个 CallID 对应的原请求参数、请求哈希和批准摘要，并要求 Task revision、Workspace ID、输入/检查点 revision 与 ContextDigest 保持一致；输出包含输入与证据完整性摘要的回执。该工具本身不发起新 GitHub 请求、不新增写操作授权，也不宣称 GitHub 源码内容已与 Workspace 副本逐字相同（`matches_source_content=false`）。
- 回归：`cd server && go test ./internal/app -run '^(TestGitHub|TestSelectedMCP)' -count=1` 通过；同时运行的 App 定向回归通过。回执只由本地受控 fixture 验证；没有真实 GitHub 授权调用、真实 Workspace checkout 身份或真实 DeepSeek 运行，因此 B01 仍进行中。

## S02d · 根 Agent 可按计划版本主动查询验证缺口

在现有 Broker 只读工具目录加入 `morde_task_plan_verification`，供有 Host 的已授权根 Agent 交稿前查看实际落库检查。目前只读取带缺陷修复说明的当前计划。绑定任务修订、根会话、租约、计划版本和计划事件；读到待验项不是重试授权，观察成功也不代表最终候选完成覆盖。该工具不加入子 Agent 的可委派清单，在容量不足时不挤掉既有权限和结果证据。

- 应用测试确认：模型侧可以发现工具并读取待验；旧计划号不泄露当前结果；子会话不能读取；检查点只复用内容一致的观察，不重复写进度，当前观察已变时拒绝把新结果当成旧回执。
- 边界：新增可供模型主动使用的查询，没有自动重开完成回合。还未验证真实模型选择、同一候选可执行的替代路线或改只读后真实写派发为零。

- 回归：应用层三组、Worker 六组、隔离 PostgreSQL 16 三组各三轮，36 次顶层执行通过、无跳过。涵盖目录容量、根/子工具边界、历史检查点及近邻持久检查。

## S02e · 结稿前一次有界复核

实际 DSH 根进程输出可交付候选之前，如果已落库的当前修复计划包含必做检查，但它还没有当前计划下完整且已确认的观察，运行时可指示**同一会话**增加一次复核回合。只有已公布相应 Broker 只读能力、无新输入待处理、旧观察无未知操作且运行状态仍允许时才询问。模型决定报告已有证据还是在已有权限内继续独立工作，不提供预选命令或猜测权限。复核提示随会话持久保存，不把其内容当证明，也不因相同恢复路径重复打开。已有纯对话、单步重试、协调器和独立复核不启用。

- 真实本地 DSH 子进程、受控模型及 Broker 回执替身：旧版在「初稿说已经完成」后只调用模型两次直接准备结稿；候选四次调用，恰好新增一个复核回合，只有一次原计划调用和一次只读核验，最终答复承认待验。按保存检查点重启只对账，不增加模型回合。纯函数同时覆盖已确验、旧计划、持久标记和未知操作。
- 未在真实 PC/iOS、真实供应商模型或实际获准的替代目标上跑过；不等同完整 S02 签收，也没有扩大模型任何工具权限。

- 运行时全量 `npm test`：340/340 通过，零跳过，包含已有恢复、取消、预算、工具权限与子任务路径；通过的是本地 DSH 测试，不是发布验收。

## S04a · 尊重已核实的连接器复查时间

- 已落库的限流结果以该次失败的保存时间和经过验证的 Retry-After 计算最早派发时间。数据库仍在原 Task 租约锁内，并复验既有批准、授权和 Workspace 后才检查：同一任务修订及同一连接器授权在期限内换新调用键也不能派发；没有取消标记或伪造成功。其他已经受权的连接器不受该条记录影响，过期后仍走原授权与派发检查。
- 独立 PostgreSQL 复现 300 秒红例：旧版允许第二次操作越过派发边界；新版返回剩余等待和最早时间，操作仍为 prepared。单测夹具推进账本时钟后可正常派发，独立且受权的连接器可以继续。操作/限流隔离 PostgreSQL 7 个顶层用例及邻近重试/停止 3 个顶层用例通过（1 项重叠），无跳过。未启用自动重试，不改变不确定结果的对账和人工审批。
- 本增量只保护下一次派发；首个限流结果回到同一 DSH 会话选择替代，以及与真实客户端、未知写回和隔夜回放的联合验收仍未完成。S04 保持进行中。
- 合并后的复验：服务端 `go test ./... -count=1` 通过；隔离 PostgreSQL 16 下 `go test ./internal/store/postgres -run 'TestPostgresTaskWait|TestPostgresMCPConnector.*|TestPostgresConnector.*' -count=1` 通过。

## S04b · 限流后在同一 DSH 会话换路

- 已核实的 MCP Retry-After 仍以失败 operation 和 Task Step 元数据持久保存；正常 Worker 不再因此直接结束当前 DSH 回合。它把固定的安全失败说明、经验证的 Retry-After 秒数和换路指引回传同一会话，不含连接器响应体或内部字段。模型可在原授权目录中选择其他连接器或继续独立工作；冷却时间内再次调用同一 Task/连接器仍由 PostgreSQL 派发栅栏拒绝。明确结束尝试后的 Task 级失败/用户重试入口保留。
- 新 Worker 回归使用受控模型脚本：第一调用收到 300 秒限流，下一回合调用另一已授权连接器并得到与 `target-123` 对应的来源结果，最终回执来自同一 Agent Session。断言第二回合只收到安全指引，没有结构化内部响应。定向 Worker/App 用例通过；本次修改后服务端全量 `go test ./... -count=1` 通过。
- 候选 Workspace 写入失去回包仍走既有对账：`TestCloudDSHWorkspaceWriteCommitResponseAndReceiptLookupFailureStaysUnknown` 验证收据读取暂不可用时维持 unknown，恢复后复用原回执且提交次数仍为 1。若连接器本身没有 operation-status 查询协议，未知 MCP 写不能被证明完成，仍暂停而不重放。真实供应商模型、实机端到端和隔夜组合未做，本项不代表 S04 签收。

## S05a · 把前一修订验收项投影为历史上下文

Task 详情现在只在内部执行上下文中读取当前修订之前最近一份有效计划。DSH Harness binding 升为 v2，在有前序计划时附带验收清单状态、修订/计划版本、清单摘要和条目；清单缺失时明确标为 unavailable。Runtime 严格校验这一新增字段，并提示主 Agent 对照当前修订重新评估；旧修订的验证、审批均不能满足新修订。此投影不修改 Task 公共响应，不增加任何能力或复用旧 evidence。

- 定向回归：Harness binding 投影及前序计划读取/验证通过；Runtime 单项新增协议用例通过。
- 全量验证：`cd server && go test ./... -count=1` 通过；`cd runtime/morde-cloud-runtime && node --test --test-concurrency=1 test/*.test.mjs` 通过，341/341，0 失败、0 跳过；`git diff --check` 通过。
- S05 仍进行中：逐项保留/重取证/重做/移除的持久处置、派生证据与审批失效映射、终态后续 Task 及端到端交付尚未实现或验收。本次没有启动 PC 测试 Task、调用真实模型或部署服务。

## S05b · 持久化逐项要求处置并在执行前设栅栏

- 修订计划现在必须按前一修订的完整 manifest 摘要，为每个旧要求记录 `preserve`、`reverify`、`redo` 或 `remove`，并将保留项映射到当前要求引用。服务端将引用解析为 canonical ID；`preserve`/`reverify` 必须保留定义，变更项须标为 `redo`。计划事件保存该映射，PostgreSQL 在同一提交事务中重新读取前一修订计划并核对摘要与完整覆盖。新修订的映射尚未落库时，写入及副作用未知的工具调用被拒绝；只读观察仍可运行。
- 定向回归：`cd server && go test ./internal/domain/task -count=1`、计划工具/修订处置/副作用栅栏 App 用例、PostgreSQL 计划 rebase 持久化和完整覆盖用例通过。PostgreSQL 用例验证先保存旧修订候选清单、推进 Task 修订，再保存并重新读取 canonical 处置记录。
- 全量回归：`cd server && go test ./... -count=1` 通过；`git diff --check` 通过。S05 尚未完成：旧计划没有结构化清单时的要求恢复、证据/审批及派生物失效映射、先终态后建立关联后续 Task、连续改要求重放与 PC/iOS 原会话端到端仍待实现或验收。没有调用真实模型、登录生产/测试 Portal 或部署服务。

## S05c · 为终态 Task 的明确新交办持久化后续关系

- 路由应用事务仅在新消息明确选择新 Task、其紧邻前序消息已成功路由且对应 Task 在锁内确认已终态时创建 `task_followup_links`；来源消息是主键，且复合外键约束来源消息、用户、会话、父 Task 和新 Task 的一致性。活动任务、非显式新交办和没有 Task 的前序消息不会建立关系。
- 后续 Task 使用自身新 ID 和输入。旧 Task 的终态结果及 `unknown` 连接器操作不迁移、不重置、不重放。原客户端消息 ID 重放返回原消息，唯一来源约束保持一条关系。
- PostgreSQL 定向回归 `cd server && go test ./internal/store/postgres -run 'TestConversationRoute(CreatesIdempotentFollowupForTerminalTask|DoesNotLinkActiveOrNonExplicitNewTask)$' -count=1` 通过，覆盖上述正反条件、消息重放和旧 Task unknown 保留。完整服务端回归 `cd server && go test ./... -count=1` 通过；新增迁移在集成测试数据库启动并应用成功。尚未验证 PC/iOS 展示或完整端到端；S05 的证据/审批失效映射、无旧清单恢复、连续改要求重放仍待实现，S05 保持进行中。本次没有调用真实模型、登录 Portal 或部署服务。

## S05d · 终稿要求门与旧清单恢复确认

- DSH 结稿前先经 App 检查当前修订的 rebase；未完成时保持同一会话可恢复。PostgreSQL 在提交完成结果的事务中再次读取当前与前一修订计划，核对完整旧 manifest rebase；它拒绝 App 之外或并发绕过的早结稿。
- 前一计划存在但没有结构化 manifest 时，不把它当成“没有旧要求”：只有当前修订计划和清单摘要与现行 Task 授权版本、计划事件完全匹配的用户完整性确认，才能解除写入和结稿栅栏。修订应用还清空 Task 当前结果投影；历史 `task.result` 事件保留。
- 定向回归：App `TestPendingTaskPlanRequirementRebaseBlocksSideEffectsAndAllowsReads`、`TestPendingTaskPlanRequirementRebaseRequiresAttestationForLegacyPlan` 通过；隔离 PostgreSQL `TestPostgresTaskCompletionRequiresAttestationAfterLegacyPlan`、`TestPostgresCloudDSHTaskPlanPersistsAndReplaysRequirementRebase` 与 `TestConversationRouteCreatesOneHostlessTaskAndRecordsRevisionIntent` 通过。`go test ./internal/worker -run '^$' -count=1` 编译通过，`git diff --check` 通过。
- 仍未完成逐项 `redo/remove` 的执行/撤回确认、旧派生产物历史投影、连续修订/重放与 PC/iOS 原会话端到端。合并 S06 后 `cd server && go test ./... -count=1` 全量通过；首轮曾发现旧单文件 `./path` 审批被过早规范化，已修复并由定向及重跑全量回归通过。没有调用真实模型、登录 Portal 或部署服务。

## S06f · 路由门禁与全量集成复核

- 新的路由决策不再允许 `morde_web_search` / `morde_web_read` 以隐藏内部工具 Task 直接执行；必须提升为 DSH `web_research` Task。已保存的历史内部工具记录仍按固定只读工具结构读取。PostgreSQL 旧消息活动投影用例改为明确种入历史记录，另由新路由回归确认原始直调被拒绝且不创建隐藏 Task。
- 修正四组测试夹具：旧计划移除其新格式验收引用以真实模拟历史计划；迁移 249 测试在降级到 248 前创建 Task 锚点，避免现代 `SubmitTask` 写入后续迁移才有的 `message_kind`；项目 Workspace 成员授权在收件快照捕获前存在，并在测试中撤销/重授；陈旧模型账本的两个额度账本同时越过同一回收阈值。模型回归 fixture 对齐对应 Gateway endpoint。`make generate` 同步了 sqlc 生成模型和 Task step scanner。
- 定向 PostgreSQL 回归 21 项通过，覆盖路由直调门禁、历史活动投影、迁移修复、旧计划结稿门、Workspace 权限钉住、模型账本与 DSH 修订/流式路径。`go test -json ./internal/worker -count=1` 全量通过（475.654s）；真实 DeepSeek 测试因 `MORDE_TEST_DEEPSEEK_KEY` 未设置而跳过。
- 最终 `CH_TEST_DATABASE_URL=<本地隔离 PostgreSQL 16> make it` 通过；`internal/app` 35.356s、`internal/store/postgres` 1194.178s，Worker 全量结果命中刚通过的缓存。`make it` 未运行 OpenSandbox（未配置 `CH_OSB_URL` / `CH_OSB_API_KEY`）；需要 Linux `openat2` 的 Worker 集成在 macOS 被跳过。`golangci-lint --new-from-rev=HEAD` 为 0 issues；`make generate`、`git diff --check` 通过。
- S06 仍进行中：live-directory 批量 patch 继续安全拒绝；尚未完成基线并发冲突与原键崩溃恢复、从原会话打开固定差异/已验证产物的实际 morde-pc 功能验收。先前 `make pc` 只验证了本机客户端能启动并显示对话入口，没有发送消息或运行 Task，不能抵扣这些验收。

## S06g · 实际 PC 对话与只读网页读取 smoke

- 使用 `make pc` 启动的本地 `morde-pc` 原生客户端，在现有会话中发送“请只回复：测试通过”，观察到客户端收到“测试通过。”，证明本轮实际客户端消息/回复往返可用。一个使用键盘模拟输入的尝试只发出了“PC ”并触发了澄清；随后通过客户端粘贴完整请求完成对话。该误发内容属于本地测试会话记录。
- 随后从同一实际客户端发起对 `https://example.org/` 的只读读取请求。原生窗口显示回复说明示例页面正文不含标题、`Example Domain` 仅见于元数据，附有页面正文摘录和 `https://example.org/` 来源链接，并说明本次未做写操作。
- 这两项仅是客户端基础对话和只读网页读取 smoke；未观察或核实对应的服务端 Task、工具调用 ID、候选修订、验证回执，也没有从原会话打开 Workspace 差异或产物。它们不抵扣 S06 的候选交付验收，S06 仍进行中。

## S06h · Workspace 发布中断后的同键恢复

- 新增 PostgreSQL 集成回归 `TestTaskWorkspacePublishPendingReceiptRecoversAfterPostgresConnectionRestart`。它预留候选回执，在内容块已写入持久块存储后取消提交上下文，确认 Workspace 仍在基线修订、回执仍为 pending；随后关闭并重建 PostgreSQL 连接池与发布服务，用原操作键完成发布。重放成功回执时不再读取候选块，Workspace 修订保持只前进一步，Task checkpoint 与成功回执一致。
- 定向验证：`cd server && CH_TEST_DATABASE_URL=<本地隔离 PostgreSQL 16> go test ./internal/store/postgres -run '^TestTaskWorkspacePublishPendingReceiptRecoversAfterPostgresConnectionRestart$' -count=1` 通过（2.598s）；`gofmt` 已执行。
- 该测试模拟了应用连接中断和服务重建，没有杀死独立进程或重启 PostgreSQL 服务。基线并发变化后的重新读取仍未接通；PC 上的候选差异/产物打开也仍待实际验收，S06 不签收。

## S06i · Hostless 并发发布冲突后重读当前 checkpoint

- 当 Hostless immutable Workspace 已被并发发布推进、当前 Task 仍运行且租约/授权/项目 Workspace 围栏仍有效时，旧候选提交事务会把 checkpoint 原子推进到当前 Workspace revision，并写入 `task.workspace_checkpoint_refreshed` 事件；旧 publish receipt 仍记为 conflict，不复用旧候选或旧审批。只读/list/search/range 工具接受 `expected_revision=-1` 表示读取 Task 当前 checkpoint，回执及来源定位记录实际观测 revision。DSH 冲突回执要求重新读取、重建候选，并使用新 operation key 与新审批。Host/live-directory 路径不套用此自动刷新。
- PostgreSQL 回归 `TestHostlessWorkspaceTaskSubmitPublishReceiptAndRecovery` 验证并发普通/直接发布后 checkpoint 指向最新 revision、读取完整 manifest、旧键无法重放、新候选以新键成功发布；另验证未知 MCP 操作未结清时发布保持 busy 且 checkpoint/event 不前进，操作对账后同键冲突才推进 checkpoint 并记录一次事件。`TestTaskWorkspacePublishPendingReceiptRecoversAfterPostgresConnectionRestart` 同批通过。
- 应用层 `TestCloudDSHWorkspaceReadUsesCurrentCheckpointSentinelAfterConflict` 与 `TestWorkspaceReadLatestCheckpointRecordsObservedRevision` 通过。定向命令：`cd server && go test ./internal/app -run 'TestCloudDSHWorkspaceReadUsesCurrentCheckpointSentinelAfterConflict|TestWorkspaceReadLatestCheckpointRecordsObservedRevision' -count=1`；隔离 PostgreSQL 命令：`CH_TEST_DATABASE_URL=<本地隔离 PostgreSQL 16> go test ./internal/store/postgres -run '^(TestHostlessWorkspaceTaskSubmitPublishReceiptAndRecovery|TestTaskWorkspacePublishPendingReceiptRecoversAfterPostgresConnectionRestart)$' -count=1`；`gofmt -d` 与 `git diff --check` 无差异/错误。
- 这是服务端受控 fixture 结果，不是实际 DSH 或 PC 任务验收；未使用真实模型。真实 PC 从原会话打开候选差异/已验证产物、确认候选绑定和实际验证回执仍待完成，S06 不签收。

## S06j · 全量服务端集成回归与 lint 基线

- 本轮以隔离 PostgreSQL 16 执行 `cd server && CH_TEST_DATABASE_URL=<本地隔离 PostgreSQL 16> make it`，全量 `go test -timeout=45m ./...` 通过；`internal/store/postgres` 用时 2405.210s，`internal/worker` 用时 586.121s。OpenSandbox 环境变量未配置，Makefile 明确报告该组跳过；因此该通过不包含真实 OpenSandbox 服务验证。编译器另外提示若干依赖对象面向较新 macOS SDK 的链接警告，未影响测试结果。
- `go test ./internal/app -run '^(TestCloudDSHWorkspaceReadUsesCurrentCheckpointSentinelAfterConflict|TestWorkspaceReadLatestCheckpointRecordsObservedRevision)$' -count=1` 在本轮小型赋值清理后通过。`git diff --check` 与 `gofmt -d server/internal/app/task_step_detail.go` 无差异。
- `make lint` 当前仍因 27 项既有仓库诊断退出非零，涉及 `internal/model/responses.go`、`internal/push/apns.go`、既有 App/Store/Worker 文件中的 body close/errcheck、errorlint、gofmt、ineffassign、staticcheck 和 unused 问题；这些报告不在本轮新增逻辑中。首次 lint 还指向 `task_step_detail.go` 的旧参数赋值，本轮改为仅校验输入、使用 plan business arguments，定向回归通过，复跑后剩余 27 项。`golangci-lint run --new-from-rev=HEAD ./cmd/... ./internal/... ./migrations` 通过，0 个新增问题。
- 这是服务端回归，不等于用户侧候选交付验收。S06 仍需在实际 `morde-pc` 的原会话中打开候选差异/已验证产物；真实模型、OpenSandbox 与 Linux `openat2` 仍未覆盖。

## S06k · 实际 PC 候选验收受默认云端电脑恢复失败阻塞

- `make pc` 成功构建并启动本地 `morde-pc`。从 PC 的“文件与产物”页进入文件同步管理，界面显示默认云端电脑已停止、上次恢复失败、现有项目为 0，文件同步暂停且不会自动重试或切换电脑；因此本轮无法从 PC 创建隔离项目来产生 Workspace-bound Task 候选。
- 按用户授权只读检查测试机：默认 Host 数据记录为 `stopped / restore_failed`、runtime generation 6、当前无 sandbox，最后状态更新时间为 2026-11-25 13:05 UTC；generation 5 最后心跳为 08:22 UTC。OpenSandbox 在 13:05:34–13:05:39 UTC 为该 Host 检查镜像、创建并启动 sandbox，返回 8080 endpoint；随后清理时报告目标容器已不在运行，并删除 sandbox。该记录只能确认恢复后容器已退出，现存日志未保留 Host readiness/Runtime handshake 的确切失败原因。
- 只读检查未修改数据库、Host、容器或服务配置；未重试恢复、未切换电脑、未提交真实模型任务。S06 的实际 PC 原会话差异/产物打开验收仍待默认云端电脑由管理员核实原因并恢复后进行。

## S06l · Docker 与系统日志补充核查

- 第二轮只读复查 sandbox `70062cf7-3ce2-494b-879b-ef8ff26c2348` 对应的容器和同一时间窗日志。Docker/systemd 记录 secure-container scope 启动约 1 秒后结束、峰值内存约 76.7 MiB；containerd 仅记录 shim 断开和 task-delete，没有 exit code 或运行时错误，未找到 `runsc` 日志。该证据不能区分应用启动失败、运行时退出或外部停止。
- 本轮没有改数据库、恢复 Host、重启/创建/删除容器或调整配置，也没有提交模型任务。默认云端电脑 `restore_failed` 的根因仍未确认，PC 候选验收仍受阻。

## S07a · 部分等待协议基线审计

- Store/App/Worker/Runtime 只读审计确认：审批和澄清写入时把 Task 置为 `waiting_user` 并释放租约；回答与到期会把 Task 转为 queued 并推进 lease version。DSH 对 `AgentToolNeedsUser` 不写工具结果，保留未完成的调用 checkpoint 后干净退出。现协议没有在活租约下消费用户答复并精确恢复该步骤的运行时消息，也没有能让同一模型回合跳过该阻塞步骤继续独立工作的延迟调用结果。
- 扩展 `TestCloudDSHExecutorStopsCleanlyAfterDurableUserWait`，检查干净停止时 checkpoint 仍包含未决澄清调用、没有结果、DSH 回合未完成。验证：`cd server && go test ./internal/worker -run '^TestCloudDSHExecutorStopsCleanlyAfterDurableUserWait$' -count=1` 通过。
- 因为单独保留 Task 的 running 状态会在现 Worker 已退出时造成无执行者持租约，且当前 Runtime 工具结果协议只接受 succeeded/failed，本次不改变审批/回答状态行为。S07 后续实现必须贯通带请求 ID、步骤/修订/参数指纹的持久 deferred outcome、活动租约内的幂等答复/到期唤醒、DSH 的部分回合续跑及崩溃恢复，再覆盖拒绝/过期/停止/改要求和 PC/iOS。当前只有基线回归通过，不代表部分等待功能已实现。

## S07b · 步骤级 deferred gate 与停放恢复

- 实现了步骤级审批与澄清请求绑定：Task 修订、阻塞步骤、调用 ID、工具名、操作键和请求摘要共同标识一次 gate。运行中的步骤 gate 可在同一有效 Worker 租约内被答复；决定保存在原请求行，Worker 通过持久 resolution outbox 消费，并在同一 DSH 会话写入跟进检查点后确认。若 DSH 回合结束时仍有未决 gate，Store 只在完整 Task/Agent/授权租约栅栏匹配时停放该 Task 并释放租约；答复或审批到期后队列恢复。普通整 Task 审批/澄清沿用旧协议。
- App 对 running 与 parked gate 只在当前修订、步骤、状态和请求绑定均一致时投影可操作 attention。API、Portal 与 iOS 原生入口使用相同的当前 gate 条件；停放步骤请求必须匹配 `current_step` 和对应 `waiting_reason`，运行中没有当前 gate 证据时仍不可操作。
- 回归通过：`cd server && go test ./internal/app ./internal/api ./internal/worker -count=1`；`cd server && go test ./internal/domain/task ./internal/domain/notification ./internal/store/postgres -count=1`；`runtime/morde-cloud-runtime` 的 `npm test -- --run`（348/348）；`web/portal` 的 `npm run typecheck` 与 `npm test -- --run src/routes/Assistant.test.tsx`（379/379）；iOS Simulator `MIFApprovalViewsTests.testStepScopedApprovalAppearsInInboxOnlyWithCurrentGateEvidence` 和 `MIFTaskViewsTests.testParkedStepClarificationRequiresTheExactCurrentGate`（2/2）。`npx eslint src/routes/Assistant.tsx src/routes/Assistant.test.tsx` 无错误，报一条未改动的 `localFinalDeliveries` useEffect 依赖警告。
- 在本地隔离 PostgreSQL 16 上应用迁移并通过 gate 集成组：`CH_TEST_DATABASE_URL=<隔离实例> go test -timeout=15m ./internal/store/postgres -run '^TestPostgres(RunningStep|ExpiredRunningStep|ParkTaskForPendingGate|ParkedStep|WholeTaskClarification)' -count=1`。覆盖运行中审批/澄清保留租约、审批到期写入拒绝回执、运行中回答经检查点确认、停放时只释放匹配租约、停放后的结构化澄清答复和审批答复只恢复一次，以及停放审批到期后恢复队列。迁移和测试只作用于本机一次性数据库，没有改测试服务器。
- `make pc` 曾从源码构建并启动实际 `morde-pc`，随后在客户端查看现有会话与 Task 卡片；这些卡片不是可归因于 S07 的 gate 样例，故不记作 PC 步骤批准/澄清验收通过。未对测试服务器部署本次修改，未提交真实 DeepSeek 请求，也没有在实际 PC/iOS 会话中分别执行批准、拒绝、到期、停止和改要求组合；真实模型、跨端实操及隔夜交接仍待完成，S07 保持进行中。

## A01a · 将成功读取的 Task 附件绑定到验收要求 · 2026-12-01

- 计划来源增加 `task_attachment`。提交时仅接受 `locator=current_task_attachment_read` 与当前 Task 的附件 ID/可选页码；模型提供的 SHA、读取调用 ID 或父附件 ID 都会被拒绝。服务端从同一 Task、同一修订、同一 Agent Session 下已成功完成的 `morde_read_task_attachment` Step 和事件重读调用 ID、附件/页码、父附件和服务端计算的内容 SHA-256，并生成计划内 canonical source。失败读取、其他修订、其他 Task、页码不符或缺少 Step 回执均不能绑定。
- 成功读取步骤事件现在保存 Task 修订、工具调用 ID、成功状态和实际读取字节摘要；失败读取不写入可绑定的内容摘要。附件计划要求的 OpenAPI 与 Portal/Workbench 类型已重生成；Portal 清单对附件来源显示附件 ID、页码和读取调用 ID。
- 验证通过：`cd server && go test ./internal/domain/task ./internal/app -run 'Plan.*(Attachment|Source)|CloudDSH.*Attachment' -count=1`；本机隔离 PostgreSQL 16 下 `go test ./internal/store/postgres -run '^TestPostgresTaskPlanRequirementSourceRequiresSuccessfulCurrentTaskAttachmentRead$' -count=1`；`web/portal` 和 `web/workbench` 的 `npm run typecheck`；`web/portal` 的 `npm test -- --run src/routes/Assistant.test.tsx`（379/379）。两个前端均通过 `npm run generate:api`。
- `make pc` 从源码构建并启动本地客户端，AX 状态确认运行的是本次源码构建。当前历史会话没有可核验的附件计划来源样例；未发送新任务或上传附件，因此这只记录为客户端启动检查，不计作 A01 功能验收。
- 此增量打通了附件到计划来源的证据链，未验证真实模型是否完整提取业务要求。未在 `make pc` 源码客户端中打开 C07 附件并核验计划清单，也未做实际页面交互与后置条件观察；A01/A02、PC 与真实模型签收仍待完成。

## P01a · 未分类路由期间保留终稿来源 · 2026-12-01

- 终端回告遇到后续未分类用户路由时会将已准备回复移出 reply-ready 扫描队列并保持加密响应和来源；路由收敛后按结果恢复 reply-ready 或使旧来源失效。进度查询允许终稿继续发布；改要求、steer 或明确引用原 Task 的新 Task 使旧终稿失效。终端发布先取原会话收件锁，再复核 Task/来源，降低与路由提交的交错窗口。独立新 Task（含同会话并存任务）仍允许旧 Task 终稿发布。
- 本机隔离 PostgreSQL 16 下 `go test ./internal/store/postgres -run 'TestPostgresTaskTerminalDelivery' -count=1` 通过；覆盖等待路由分类、进度查询恢复、修订失效、独立新 Task、显式引用原 Task 的路由。
- 仍没有让 `PublishTaskTerminalDeliveryReply` 和 `publishConversationResultReviewInTx` 争领同一个 `(task_id, task_revision)` 正式结果位置，也未覆盖两个 publisher 的并发竞态和响应丢失后共用消息 ID。P01 只完成路由等待/终端回复一侧，继续标记进行中。

## P01b · 终端回告与结果复核共用正式结果槽 · 2026-12-01

- 新迁移 `00298_task_outcome_publication_slots.sql` 按 `(task_id, task_revision)` 建立唯一正式结果槽。迁移前若两条历史发布路径为同一修订写出了不同消息，迁移显式失败，不猜测赢家；无冲突历史按“结果复核终稿优先、终端阶段回告次之”回填，并从已发布消息计算内容摘要。
- 终端回告与会话结果复核已在各自原发布事务内共用槽位仲裁。终稿可以升级阶段回告，历史阶段消息仍留在原会话；终稿先发布时，待处理的结果复核来源会标记为 superseded，迟到阶段回告会失效且不插入重复助手消息。同一来源重放须匹配原消息 ID 与内容摘要；不同的同级来源冲突。槽位、助手消息和发布源状态在同一事务内提交。
- 本机隔离 PostgreSQL 16 验证通过：`go test ./internal/store/postgres -run '^(TestPostgresTaskOutcomePublicationSlot|TestPostgresTaskTerminalDeliveryCannotPublishAfterFinalOutcome|TestConversationResultReviewUpgradesEarlierTaskOutcomeStage|TestConversationResultReviewSupersedesAlreadyPublishedFinalSource|TestPostgresTaskTerminalDelivery.*|TestConversationResultAggregationQueuesHiddenReviewAndReplaysOnce)$' -count=1`；共享槽测试包含阶段/终稿并发争抢、同源重放、内容或消息 ID 改变冲突；发布路径测试覆盖终稿升级阶段、现存终稿抑制迟到阶段、复核路径遇到旧终稿后不调用模型。`cd server && go test ./internal/worker -run 'TaskTerminalDelivery' -count=1` 通过。`gofmt` 与 `git diff --check` 通过。
- 这验证的是 Store/Worker 的本地 PostgreSQL 事务与受控模型 fixture，没有部署或触碰测试服务器，也没有在真实 `morde-pc` 中产生/打开这两种竞争结果。缺少真实客户端联合竞争和实际会话验收，P01 与 P02 仍未签收。

## P01c · 发布来源的有效状态互斥 · 2026-12-01

- 只读核对两个真实 Store 发布入口及其源记录条件后，确认 `terminal_failure`、`terminal_cancellation` 与 `waiting_unknown` 要求 Task 为对应终态/等待状态；结果复核只能对 `completed` Task 发布。唯一可关联已完成 Task 的 `late_validation`，其插入条件要求结果复核 source/batch 已发布。因此，当前合法流程不能让终端回告和待发布结果复核在同 Task、同修订发布前同时有效；不伪造数据库状态来制造双 publisher 竞争。
- 隔离 PostgreSQL 回归通过：`go test ./internal/store/postgres -run 'TestPostgresTaskValidationLateConclusionOutbox|TestPostgresTaskTerminalDeliveryCannotPublishAfterFinalOutcome' -count=1`；`go test ./internal/store/postgres -run 'TestPostgresTaskTerminalDeliveryMessageAndPublishedMarkerAreAtomicAndIdempotent|TestConversationResultReviewUpgradesEarlierTaskOutcomeStage|TestPostgresTaskValidationLateConclusionOutbox' -count=1`。前者覆盖可达的结果复核发布与迟到验证完成事务竞争及终稿对终端回告的抑制；P01b 已覆盖共享槽 stage/final 竞争与同源重放。
- P01 的存储仲裁已按合法状态转移验证；实际 PC 原会话回执与结果打开验收仍未做。若今后业务状态允许两种来源同修订并存，再增加真实双 publisher 竞争场景。

## B02a · 红绿运行收据配对规则 · 2026-12-01

- App 层新增红绿配对收据与确定性评估。每份运行收据摘要绑定 Task/修订、计划/检查/要求、Issue 基线收据、精确测试定义、环境、工具链、来源身份、退出码及发现/执行/通过/失败/跳过计数和失败签名。只有两份收据匹配同一修订和检查、测试定义/环境/工具链一致，基线是内容已验证的固定 Git commit/tree、候选是内容已验证的最终 Workspace 快照，且基线目标断言按预期失败、候选无跳过完整通过时返回 `red_to_green`；可复验的失败返回 `still_failing`，其余均为 `pending`。
- 定向验证通过：`cd server && go test ./internal/app -run 'TaskValidationRedGreenPair|TaskValidationRegressionRunReceipt|TaskValidationPlanReplay' -count=1`；`git diff --check` 无错误。
- 本次只加入 App 评估类型与单元用例；未加入能够产生这些运行收据的可信 Runner，也未增加 Store 持久化、授权校验或 Review/API 展示。收据 SHA-256 是完整性自检，不是来源认证；`ContentMatchesSource` 目前没有 Store 证据来源，不能当作已验证输入。B01 的精确 checkout、C07/G13 客户端流程及真实模型仍待接通，B02 保持进行中。

## B02b · Trusted Go Runner 失败事实的授权回放 · 2026-12-01

- Trusted Go Runner 现在只在完整、无截断的 `go test -json` 事件流中生成结构化收据。测试定义摘要取选中包中 Go 测试源的内容；环境摘要覆盖 Runner 的固定清空后环境契约，工具链摘要绑定 Go 版本/平台文本。记录 discovered/executed 测试和事件级及 root/subtest pass/fail/skip 数；仅当目标测试确实执行失败、捕获完整且失败事件有输出时产生失败签名。超时、截断、构建失败、零测试、skip 及事件计数矛盾均不给可信失败收据。
- App 将 Runner 收据嵌入已绑定的 Task Step 执行记录；失败结果脱敏保留该结构化收据而不把日志正文冒充事实。PostgreSQL Store 从已授权 operation、plan/check binding、当前 Task 修订和同一 Workspace snapshot 重新核验，在 Review replay 中仅给受限 Runner facts；通过最终快照证明后才标记候选快照已验证。App 红绿 evaluator 要求不随 JSON 序列化的 Store 标记，模型自建字段和自哈希 round-trip 会回到 pending。Runner 当前只能执行 Task Workspace 的 view；配对身份要求同 Workspace、相同绑定/checkpoint、不同不可变 view 与 snapshot。
- 验证通过：`cd server && go test ./internal/app -run 'TaskValidation|Attest' -count=1`；`cd server && go test ./internal/store/postgres -run '^(TestTaskValidationRegressionRunnerReceiptVerifiesBoundFailureFacts|TestTaskValidationReplayCoverageReceiptAcceptsOnlyAnUnambiguousSource)$' -count=1`；`cd server && CH_TEST_DATABASE_URL=<本机 loopback PostgreSQL 16> go test ./internal/store/postgres -run '^TestPostgresTaskValidationPlanCheckReplayVerifiesReceiptAndSources$' -count=1`；Runtime 在 macOS 无法直接执行 Linux-tagged tests，`cd runtime/morde-runtime && GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -c -o /tmp/morde-runtimeactions-linux-amd64.test ./runtimeactions` 交叉编译通过。`gofmt -d` 与 `git diff --check` 通过。
- 这是可信单次运行 facts，不是 G13 red/green 签收。尚无 B01 的持久可信 Issue/commit/tree 收据和 Workspace 全量内容身份核验，也未接通基线/候选角色与配对持久回放；App evaluator 因此不会从这些 facts 判定 red_to_green。真实模型、Linux runner 执行、独立留出、PC/iOS 和 Review/API 的配对呈现均未验证，B02 保持进行中。

## P02a · 当前修订正式结果引用与两端匹配 · 2026-12-01

- `GET /api/tasks/{id}` 的 Task 详情现在从 P01 共享正式结果槽读取当前修订 outcome。Store 只在正式助手消息属于当前 owner/会话/initiator、已应用且内容摘要仍匹配槽位时投影；访问降级的 Task 状态响应清除 outcome。API 返回版本 1 的 `published` 引用、修订、stage/final 类型和精确 `message_id`。Portal 只有精确消息匹配当前 outcome 才认定为正式回复；iOS final-receipt 投影使用同样的当前修订、消息 ID、状态和类型约束。
- 服务端定向验证通过：`cd server && go test ./internal/api ./internal/app -run '^(TestTaskResponseIncludesVersionedFormalOutcomeReference|TestTaskServicePreservesInitiatorTaskReadAfterHostAccessLoss)$' -count=1`；本机 loopback PostgreSQL 16 下 `CH_TEST_DATABASE_URL=<本机 loopback PostgreSQL 16> go test ./internal/store/postgres -run '^(TestConversationResultReviewUpgradesEarlierTaskOutcomeStage|TestConversationResultReviewSupersedesAlreadyPublishedFinalSource)$' -count=1`。此前同批 Portal 正式回复用例及 `src/routes/Assistant.test.tsx` 380 项通过；`web/portal`、`web/workbench` 的 `npm run typecheck` 与 API 类型生成通过。iOS 的 `MordeConversationMessageTests.testVersionedFormalOutcomeRestrictsReceiptToItsCurrentMessage` 通过，Xcode `Morde` Simulator scheme build 退出码 0。
- `npx eslint src/routes/Assistant.tsx src/routes/Assistant.test.tsx` 无错误，只有既有 `localFinalDeliveries` effect 依赖警告。`make pc` 从源码构建并启动原生客户端，Portal 与 Workbench 生产构建成功；本轮只查看现有原会话，没有 outcome 样例可供归因检查，未发送 Task、未登录服务器或提交外部写操作。
- 已完成的是正式结果引用 API 与两端精确匹配入口，不是整项 P02 签收。仍需让首屏清楚呈现成品、验证依据和待决动作/链接，并用同账号实际 Task 在 PC 与 iOS 依次打开同一正式结果、核对前台收件回执；当前测试机默认云端电脑恢复失败，无法创建隔离候选 Task。P02 继续进行中。

## A02a · 当前候选的客户端观察与 Review 回放 · 2026-12-01

- App/Store 与 migration `00299` 持久化了桌面客户端观察。服务端事务重新读取当前 Task/修订、计划与要求清单、Workspace revision/完整 manifest，并校验用户对 Task 的访问权及当前客户端安装/会话。步骤证据必须是当前计划检查映射的成功 operation；产物证据必须是当前候选 Workspace 中摘要匹配的文件。稳定 `client_event_id` 只允许原样重放，复用为不同陈述或候选会冲突。
- 认证 API 和 OpenAPI 提供 POST/GET；GET 只返回当前候选，并在超过 100 条时截断且标明。PC 内 Portal 的 Task 候选观察界面按当前必需验收要求录入页面/入口、输入动作、预期后置条件、观察结果与证据引用，可跳转到证据。候选身份由服务端解析，客户端构建标识明确为 `client_reported_unverified`。Review replay 仅将仍匹配当前要求、Workspace manifest 和成功证据的客户端陈述作为描述性事实；即使用户观察为 pass，整体仍保持 pending，不能代替可信 Runner 或得到 H07 PASS。
- 定向验证通过：`cd server && go test ./internal/app -run '^(TestEvaluateTaskValidationPlanReplay|TestTaskValidationPlanReplay)' -count=1`；`GIN_MODE=release go test ./internal/api -run 'TaskCandidateObservationAPI' -count=1`；`go test ./cmd/portal -run '^$'`；本机 loopback PostgreSQL 16 上 `go test ./internal/store/postgres -run '^TestPostgresTaskCandidateObservationBindsCurrentCandidateAndInstallation$' -count=1`。Portal 观察组件与 API 测试 78 项、类型检查、改动文件 ESLint、Assistant 候选差异定向用例 1 项通过；Portal/Workbench `npm run generate:api` 与 `git diff --check` 通过。
- `make pc` 从源码构建并启动实际 `morde-pc`；本轮查看了一个既有 Task 详情。该 Task 没有当前计划绑定的 Workspace 候选，因此界面没有有效观察可录入，未发送新消息或提交伪造结果。这只验证本地源码客户端启动和详情入口，不计作 PC 候选观察实机验收。真实 C07 候选、CloudDSHToolBroker.Complete 关联的实际会话流程，以及 iOS/PC 跨端签收仍待完成；A02 继续进行中。

## A02b · 候选观察与 Review 队列竞态审计 · 2026-12-01

- 只读检查确认：候选观察 POST 和 Task 完成各自在 Store 事务中锁定同一 Task 行。观察先提交时，完成事务随后入队 Review，Review 可读到该观察；完成先提交后，观察仍可在 Review 处理或已完成时写入。Review Worker claim 后读取 replay 快照，而 `RecordCandidateObservation` 不锁定或更新 `task_validation_reviews`，因此 replay 读取之后到达的观察不会使当前 claim 失效，正在运行的 Review 仍可完成旧摘要。当前实现始终将该观察标为 `client_reported_unverified`，不会变成 Runner receipt 或 H07 PASS。
- 未自动重置 `reviewed` 行：数据库结果字段有状态约束，且 late-validation delivery 绑定 claim generation。已发布消息无法撤回；重开并重新 Review 可能产生第二条正式回告，需先明确历史报告保留与重复投递语义。活动 Review 重排也需处理 pending 行与 `SKIP LOCKED` claim 的锁竞争、generation 栅栏及重排不耗尽失败次数。审计未改代码、未运行测试；这些竞态用例与最终观察/Review 产品语义仍待实现/验收，A02 保持进行中。

## A02c · 活动 Review 失效与候选观察重放 · 2026-12-01

- 在 `RecordCandidateObservation` 的 PostgreSQL 事务中，只有新插入的观察才会锁定对应的 `task_validation_reviews` 行；幂等重放直接返回原观察，不改变 Review generation。即使 Review 仍为 pending 也会取得行锁，使 POST 与使用 `SKIP LOCKED` 的 claim 串行化。Review 为 processing 时，事务将其退回 pending、递增 `claim_generation`、清除 lease 并立即可重领；旧 claim 的完成栅栏失效。`attempts` 不在失效时额外递增，后续真实 claim 仍按现有 8 次上限计数。
- 只对活动 Review 重新排队。已 reviewed 的结果和正式回告保持终态；之后到达的候选观察仍可读取，但保持独立的 `client_reported_unverified` 陈述，不改写历史报告、不创建第二条正式回告。Review 模型调用若已派发，失效不会撤销上游调用或其费用；旧 generation 的响应不能完成 Review。
- PostgreSQL 集成测试扩展 `TestPostgresTaskCandidateObservationBindsCurrentCandidateAndInstallation`：锁住 pending Review 行，确认观察 POST 在数据库中等待而 claim 因 `SKIP LOCKED` 返回 0；释放后成功 claim 且 replay 含观察。另覆盖 processing→pending、generation/lease 与 attempts、旧 completion 被拒、相同 client event 重放不再次失效，以及 reviewed 终态后仍可保留独立未验证观察。验证通过：在本机临时 PostgreSQL 16（loopback 端口 65108）执行 `CH_TEST_DATABASE_URL=<本机临时 PostgreSQL 16> go test ./internal/store/postgres -run '^TestPostgresTaskCandidateObservationBindsCurrentCandidateAndInstallation$' -count=5`；`gofmt -d` 与 `git diff --check` 通过。
- 这是隔离数据库的队列与 fencing 回归，不代表真实模型 Review、有效候选 PC 交互、C07 完整流程或 PC/iOS 同账号验收。测试机只读核对显示主库迁移最新为 292，缺少本地观察 API 所需 migration `00299`；未迁移、改库或部署。A02 继续进行中。

## 测试机 · 只读服务状态核对 · 2026-12-01

- SSH 只读检查确认 `morde-portal` 服务运行中，主数据库 `cloudhost` 的 Goose 迁移最新为 `292`。`task_validation_reviews` 表存在，但 `task_candidate_observations`、逐项 rebase migration `00302` 对应表均不存在；该测试机不能验证本地 A02/S05 新端点。没有迁移、改库、部署或上传文件。
- 主库有 11 条 Task validation review 处于 `failed`，最大 `attempts=8`、最大 `claim_generation=8`；未发现 `model_call_ledger.source='review'` 的计费调用记录。过去 24 小时日志包含 8 次 `Task validation review iteration failed` 告警，但该日志只写 job 名，没有错误细节，故无法从现有记录判定失败根因。

## B01c · 已批准 GitHub 读取的持久 Issue 基线回执 · 2026-12-01

- `resolve_issue_baseline` 从同 Task/修订下已批准成功的 `issue_read`、固定 SHA `get_commit`、该 commit root `get_repository_tree` 与逐文件 `get_file_contents` operation 重建回执，不创建新连接器调用或写权限。回执持久绑定 Task 身份/修订/`auth_version`、连接器 owner、当前选中状态、项目授权版本、connector/credential/grant/schema 版本与 SHA、固定仓库/Issue/commit/tree、Workspace owner/resource/binding 版本、未修改输入 revision/context digest，以及每个 MCP operation 的精确参数、审批和结果摘要。
- `Record` 与 `Get` 在事务内重读当前 Task、Workspace、项目/连接器授权及持久 operation/approval 行。新增回执要求 Task 正在当前租约运行，且初始 checkpoint 等于输入 revision；之后候选可推进 Workspace revision/checkpoint，基线仍按不可变输入 revision/context digest 与原始 operation fence 重验。Task 修订、`auth_version`、输入快照、connector schema 漂移或 grant 撤销会阻止新增或使旧回执 `Current=false`。Store/应用层验证回执 JSON 和 digest，并从来源调用结果核对 Issue 号/仓库 URL、commit SHA/root tree、文件路径/固定 ref。
- Workspace 比较器仅在 recursive tree 完整未截断、所有对象类型与模式受支持、Workspace 不含 Git 无法表示的额外元数据、每个远端文件都有完整精确 SHA 内容读取、且完整本机 Workspace 副本在比较前后仍匹配同一 Task 输入 manifest 时置 `matches_source_content=true`。未覆盖条件均保留 pending/false。本轮集成 fixture 用截断 tree 验证安全 pending 路径，未运行真实 GitHub 授权调用或完整大仓逐文件匹配。
- 定向验证通过：`cd server && go test ./internal/app -run 'TestGitHubIssueBaseline' -count=1`；本机 loopback PostgreSQL 16 上 `CH_TEST_DATABASE_URL=<本机 loopback PostgreSQL 16> go test ./internal/store/postgres -run 'B01|GitHubIssueBaseline' -count=1`。PG 测试应用新迁移，并覆盖新增、同回执重放、重读、跨 owner 拒绝、baseline 后 Workspace/checkpoint 前进仍可重读，以及 Task revision/auth_version/input digest/schema drift/grant revoke 失效；B01 Go 文件 `gofmt -d` 无差异，`git diff --check` 通过。
- 没有调用测试服务器的真实 GitHub 连接器、模型或 Workspace；没有部署或远端写操作。B01 继续进行中，真实授权链、非截断完整源码树与 Workspace 副本的逐文件全量比较及实际 G13 Task 仍待验。

## B02c · B01 基线回执投影到 Review Replay · 2026-12-01

- `ReadTaskValidationReplayEvidence` 现在在同一 PostgreSQL 事务内读取唯一当前修订的 B01 Issue baseline 回执。Store 锁定并复核 Task owner/initiator/conversation/revision、授权版本、Workspace、原始输入 revision 与 checkpoint，再调用 B01 现有回执与授权校验，重读当前 connector selection/grant/schema 和全部已批准 operation/result。零回执保持 `pending`；多个回执不择优，或唯一回执失效时标为 `incomplete`。
- 回放摘要将回执 SHA、Issue/repository、固定 commit 与 root tree、Workspace 原输入 revision/manifest SHA 和基线 checkpoint 投影给 Review。`StoreCurrent` 与 `SourceContentVerified` 分开表达；测试中的 tree 截断 fixture 保留 `StoreCurrent=true`、`SourceContentVerified=false` 与 baseline `incomplete`，H07 typed-check replay 仍为 `pending`。本次没有把 B01 回执摘要接入 red/green evaluator 的通过条件。
- 独立复验通过：`cd server && go test ./internal/app -count=1`；`cd server && go test ./internal/api ./cmd/portal -run '^$'` 编译通过；本机 loopback PostgreSQL 16 下 `CH_TEST_DATABASE_URL=<本机 loopback PostgreSQL 16> go test ./internal/store/postgres -run 'TestPostgresTaskValidationReplayProjectsCurrentIssueBaseline|TestPostgresTaskValidationPlanCheckReplayVerifiesReceiptAndSources|TestPostgresTaskGitHubIssueBaselineAppendReplayAndRevalidate' -count=1`；`gofmt -d` 覆盖新增/修改 Go 文件无差异，`git diff --check` 通过。PG 用例通过公开 Reader 验证候选 checkpoint 前进后仍可读，并覆盖 Task auth/input、schema、grant revoke、approved source result 漂移及两个完整回执导致的歧义。
- Fixture 的 Workspace 全量内容不匹配 Git tree；本次没有完整源码一致性的正例，也没有真实 GitHub 调用、真实 Runner、红绿角色绑定/配对、Linux 实际执行或 PC/iOS 交互验收。B02 继续进行中，H07 不会由此投影判为通过。

## A01b · 结构化产品改动摘要与只读设计门 · 2026-12-01

- Task plan/Brief 增加有界 `product_change`，要求记录入口、loading/error/original-empty/filtered-no-match 四态、每项 observed/inferred/not_checked 证据、可逆假设及回退方案，并写明会影响交付的决定与后果。其字段随计划事件持久化并参与检查点恢复比较。计划使用 `design_review_only=true` 时，Broker 只放行已知读取、设计分析和当前 typed test；会拒绝项目写入、写工具及等待等状态操作。同一 Task 修订中的后续计划必须保留该标记和摘要，新修订则重新评估。
- 定向验证通过：`cd server && go test ./internal/domain/task -count=1`；`cd server && go test ./internal/app -run '^(TestTaskPlanProductChangePersistsAndRecoveryUsesExactMode|TestDesignReviewOnlyPlanBlocksWritesKeepsReadsAndUsesCurrentRevision|TestDesignReviewOnlyAllowsOnlyCurrentTypedTestCheckForShell|TestDesignReviewOnlyRejectsExternalWriteToolsAndKeepsReadAllowlist|TestTaskPlanRequirementSourceToolSchemaUsesServerResolvedDigest)$' -count=1`。集成后 `cd server && go test ./internal/app -count=1` 全包通过。第二轮测试发现计划工具说明超过 Worker 的 2048 字节限制，已压缩说明并复验；Runtime Store 测试替身也已按无 baseline 恢复契约修正。
- `product_change` 仍是模型提交的可选字段；目前不能证明用户原话、实际页面状态或完整要求覆盖。读写分类未知的 MCP 工具一律未放行。真实产品故事、真实模型与 `morde-pc` C07 流程未验，A01 保持进行中。

## B01d · 当前 Issue 基线的只读 Runtime view · 2026-12-01

- 在 B01 完整 Workspace/Git 内容比较匹配时，App 请求 Runtime 以 HostFence、Task/Workspace、binding、输入/checkpoint、manifest、source view/snapshot 与配对摘要固定一份独立只读 baseline view。Runtime 将其按 Task 持久保存；后续 Workspace view 恢复时重新核对 view 身份。服务端唯一当前 B01 Reader 会复核原授权/来源并返回 baseline；只有初始 checkpoint 未变且当前计划含精确 typed Go test 时，App 才将首次运行路由到 pinned view。后续候选检查继续在当前 Workspace view 运行，并须通过更高 checkpoint 的最终快照证明。没有成功 pin 的来源回执不能用于红绿配对。
- 定向验证通过：`cd server && go test ./internal/app -run '^(TestInitialIssueBaselineGoTestViewRequiresExactCurrentPinnedSource|TestGitHubIssueBaseline.*)$' -count=1`；本机 loopback PostgreSQL 16 下 `CH_TEST_DATABASE_URL=<本机 loopback PostgreSQL 16> go test ./internal/store/postgres -run '^TestPostgresTaskGitHubIssueBaselineAppendReplayAndRevalidate$' -count=1`，覆盖唯一 current Reader、checkpoint 前进后的原来源读取及授权漂移撤销选择；`cd runtime/morde-runtime && go test -count=1 ./...` 通过（macOS arm64）。Linux tagged runner/files 用例在本机只交叉编译，没有 Linux/root/bubblewrap 实际执行。
- Runtime 不可用或 pin 失败时，B01 的源码/授权回执仍可独立有效；`StoreCurrent` 只描述该回执，不代表 pinned view 可运行。没有完整未截断 Git tree 与 Workspace 内容相等的正例、真实 GitHub 权限/Task 或 Linux red/green 运行，B01/B02 均保持进行中。本轮未登录测试服务器、未部署、未对远端作写入。

## B02d · B01 pin 到 Store 红绿回放 · 2026-12-01

- Store 的 Review replay 现在只在存在唯一当前 B01 Issue 回执、唯一固定 baseline view 失败收据、唯一必需 typed-test check 与最终候选快照成功收据时评估 `red_to_green`。baseline runner facts 不参与 H07 最新检查选择；候选 H07 通过仍独立展示。重复 baseline/冲突失败签名、错误 view、缺少 pin 或来源失效均保持 `pending`。
- App evaluator 要求进程内 Store 信任标记、同一 Task/修订/plan/check/requirement/B01 receipt、相同 test definition/environment/toolchain，以及已验证 Git commit/tree 与最终 Workspace snapshot 身份；基线断言必须确实失败，候选完整执行且无 skip。Runtime Trusted Go 检查现始终以只读 Workspace mount 执行，运行前后仍核对 snapshot，避免候选测试改写证据源。
- 按项目 Runtime 约定核对 `runtime/morde-cloud-runtime/package.json` 的 DSH `0.2.2-rc.1` 依赖和官方 [DSH 上游](https://github.com/deepseek-ai/deepseek-harness) 插件/包文档。上游提供的 shell、MCP、session、sandbox 等基础工具不负责 Morde 的 Task/Workspace 授权、B01 来源回执和证据配对门禁；本轮继续复用现有 DSH 与 Morde Broker/Runtime 适配，没有增加第二套 Agent Runtime 或变更依赖。
- 验证通过：`cd server && go test ./internal/app -count=1`；本机 loopback PostgreSQL 16 上 `CH_TEST_DATABASE_URL=<本机 loopback PostgreSQL 16> go test -timeout=15m ./internal/store/postgres -run '^(TestPostgresTaskValidationPlanCheckReplayVerifiesReceiptAndSources|TestPostgresTaskGitHubIssueBaselineAppendReplayAndRevalidate|TestPostgresTaskValidationReplayProjectsCurrentIssueBaseline)$' -count=1`（含 Store 配对与 B01 回执漂移/歧义用例）；Store 包编译 `go test ./internal/store/postgres -run '^$'`；`cd runtime/morde-runtime && go test -count=1 ./...`；Linux tagged tests 交叉编译 `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -c -o /tmp/morde-runtimeactions-linux-amd64.test ./runtimeactions`。`git diff --check` 最终复验通过。
- 配对集成 fixture 人工构造并持久化了操作/runner 结果，且为测试准备固定 B01 identity；它验证 Store 的唯一选择、回放与 fail-closed 规则，不是 Git tree 与 Workspace 全量内容比较的真实正例，也不是实际 Runtime red/green 执行。当前 Runtime baseline 选择要求 Task checkpoint 仍等于初始输入；旧 pin 没有候选中新写的 `_test.go`。Trusted Go Runner 的 `TestDefinitionSHA256` 绑定选中包完整测试源码 inventory，因而不能把新增测试同一份定义用于旧版和候选版并配对。仍需实现 Store 授权的有界 test-only overlay、candidate/baseline 双视图绑定与 overlay 来源重验，并用真实 Linux Runtime 验证。真实 GitHub 授权 Task、完整源码匹配正例、独立留出、PC/iOS 与 Review/API 呈现未验；B02 与 B01 均保持进行中。未访问测试服务器、未部署或作远端写入。

## B02e · 有界 G13 test-only overlay 与复合 runner 回执 · 2026-12-01

- App 现只对精确 G13 命令、当前必需 typed Go test、唯一 requirement、精确 package/test selector、已推进的候选 checkpoint 和唯一当前 Store 验证的 B01 pin 请求复合运行；其他 targeted Go test 仍走原 runner。Runtime 复合解析器拒绝不带 `-count=1` 的命令，避免测试缓存结果被当成实际重跑。新增窄化 G13 命令 `go test -vet=off -run '^TestG13PublicLiteralBracketValue$' -count=1 -v .`。配对不由模型提供 baseline 身份，也不使用候选 H07 以外的普通 shell 执行路径。
- Runtime 按候选 package inventory 收集 `_test.go` 文件，以有界只读 overlay 覆盖 baseline 中同路径测试；baseline-only 测试文件不进入 overlay。两个只读 Workspace view 使用相同 Go 工具链、固定环境与测试命令运行，运行前后均核对 snapshot。复合收据绑定 pair 摘要、两侧 view/checkpoint/snapshot、selector、overlay 文件及 chunk 内容摘要、独立退出码、runner inventory 和根/子测试结果；仅一个有实际失败断言的完整 baseline 失败及完整候选通过才可形成红绿事实。Portal 默认 supplemental capture 与此结构化 runner 不兼容时，配对执行优先，capture 明确标记 `not_recorded`。
- Store 从当前 B01 回执重新核验授权、固定 baseline view 和 Git 源读取；再对照候选 Workspace manifest 重算 overlay 元数据/摘要，并核对两侧 runner 与 operation/check 身份。缺文件、冲突、错误 view、checkpoint 不匹配或来源失效时，配对仍 pending。baseline 失败事实不替换 H07 当前候选检查状态。
- 再将复合入口收窄到精确 G13 命令并拒绝无 `-count=1` 的缓存路径后，验证通过：`cd server && go test ./internal/app -count=1`（39.128 秒）；本机 loopback PostgreSQL 16 下 `CH_TEST_DATABASE_URL=<本机 loopback PostgreSQL 16> go test -timeout=15m ./internal/store/postgres -run '^(TestPostgresTaskValidationPlanCheckReplayVerifiesReceiptAndSources|TestTaskValidationReplaySkipsBaselineViewWhenPairTrustFails)$' -count=1`（4.100 秒，覆盖 G13 配对、两侧退出码和 H07 隔离）；`cd runtime/morde-runtime && go test -count=1 ./...`（macOS arm64）。Linux Docker Runtime 全包用例通过，仅跳过既有 `TestValidXAuthorityAcceptsGemOwned0664FileAndRejectsUnsafePath`：该测试夹具的 `filepath.Join(root, "child", "..", "Xauthority")` 会先规范化为与有效路径相同的字符串，无法构造预期的非规范路径；本次未改该用例。Linux G13 配对解析、overlay 构建/拒绝冲突及双侧 post-snapshot helper 用例通过。`gofmt -d` 和 `git diff --check` 通过。
- PostgreSQL 16 仅为本机 loopback 临时容器，集成 fixture 人工持久化 pair operation/runner 和 B01 identity；这验证 Store 重验与 fail-closed 规则，不代表真实 Git tree/Workspace 完整内容一致的正例或实际 G13 Task。Linux Docker 测试没有执行需要 delegated cgroup 与 bubblewrap 的真实 Trusted Go 配对操作。真实 GitHub grant/Issue、真实模型、独立留出、`morde-pc` / iOS、Review/API 双端呈现仍未验，B01 与 B02 继续进行中。本次未访问测试服务器、未部署或作远端写入；本机 PostgreSQL 容器在验证后已清理。
- `make pc` 从源码完成 Portal/Workbench/Electron 构建并启动实际 `morde-pc`；AX 状态显示客户端已打开。现有会话中没有本轮 G13 Task，故这只记为客户端构建/启动 smoke，不计 PC 红绿流程验收；没有发送新消息或改动客户端数据。

## B01e · 完整 Git tree 与 Workspace 内容比较正例 · 2026-12-01

- 新增 App 层比较器回归：临时 Workspace 同时包含根文件和嵌套目录/文件；fixture 提供完整、非截断的 Git tree、每个 blob 的固定 SHA/长度/模式以及逐文件读取结果。比较器确认 Workspace 全文件与目录对应到同一完整来源，回传当前 manifest/revision。
- 同一用例将 tree 标为 truncated，确认比较结果保持未观察/不匹配并返回 `source_tree_is_not_complete`。
- 验证通过：`cd server && go test ./internal/app -run '^TestCompareGitHubIssueBaselineWorkspaceRequiresAndAcceptsCompleteSourceCopy$' -count=1`；`gofmt` 已应用。该测试使用本地临时文件与合成来源回执，不代表用户授权的 GitHub MCP 读取或真实 Task；真实连接器 grant、实际仓库全量比对和 PC/iOS 流程仍待验。

## S06 · 测试机 Host restore_failed 只读诊断 · 2026-12-01

- 通过已配置 SSH 公钥只读检查测试机；Portal、PostgreSQL 和 OpenSandbox 服务当前均在运行，数据库健康。数据库有一个 `stopped/restore_failed` Host（runtime generation 6，最后更新于 2026-11-25 13:05 UTC）；generation 6 没有 Host Runtime ledger 事件。
- OpenSandbox 在相同时间窗的日志记录了 sandbox 容器创建、启动及两次 endpoint HTTP 200；约 3 秒后清理时容器已经停止，kill 返回 409 `container is not running`，随后被删除。对应内核日志窗口没有 OOM、runsc 或拒绝访问记录。该时间窗的 exit code 与容器内部错误日志不可用，因此能确认故障发生在容器启动后很快退出，但不能确定退出根因。日志使用的 Host 镜像标记为 `morde-20261120-runtimefix3-amd64`。
- 本次仅查询服务状态、日志和数据库；没有改数据库、启动/停止容器、重启服务或部署。Host 恢复、隔离 Workspace 候选及原会话 PC 验收仍未完成。

## P02 · 正式交付摘要与待决动作入口 · 2026-12-01

- PC Portal 的原会话现在会在唯一匹配的已发布 outcome 消息下显示正式回复预览、Task 修订和服务端 `Task.validation` 状态，并提供打开任务详情验证依据/候选的入口。摘要要求 outcome 仍属于当前稳定修订、消息 ID 精确匹配、消息已 applied 且 stream/snapshot 已完成；验证来源只取当前 Task 详情，不把客户端自述观察升级为 PASS。有效审批/澄清请求使用 task/request/version 稳定锚点，摘要仅在当前用户授权及 Task 状态仍允许动作时提供跳转。
- Portal 验证通过：`Assistant.test.tsx` 386/386，新增摘要/锚点及候选差异定向用例 7/7，`npm run typecheck`，`git diff --check`。目标文件 ESLint 无错误，仅报告既有 `localFinalDeliveries` 依赖警告；全量 lint 被既有 `AccountSettings.tsx:38` 错误拦截。`make pc` 完成 Portal、Workbench、同步/语音 helper 与 Electron 源码构建，随后实际 `morde-pc` 打开。Vite 有已有大 chunk advisory。
- PC 当前会话的 Task 列表中没有本轮可核验的正式 G13 outcome 样例，因此本次只算源码构建/启动 smoke，未验证真实 outcome 摘要、待决卡片跳转或 iOS 同帐号续接；没有发送消息或修改服务器数据。

## S05b · 连续修订重放与历史 Task 产物 · 2026-12-01

- PostgreSQL 回归在连续应用两条 Task 修订后，用第二条相同 `client_message_id` 与 receipt 重放；确认返回原 applied 消息，消息与 route 各一份，Task 仍为修订 2，修订意图仍为 2，rev2 只启动一次、模型调用次数不变，且没有新 Task 可领取。
- 新 migration `00301_task_artifact_task_revision.sql` 从既有 `task.artifact` 事件、source step 或当前 Task 修订回填 `task_revision`，并将普通/批次产物的路径唯一键按 Task 修订分区。Store 产物写入从 source step 绑定修订，Task 详情仍列出所有修订；完成门只验证当前 Task 修订。批次重试仅清理当前修订产物。API/OpenAPI 返回必填 `task_revision`。
- PC Portal 当前候选/证据只接受 `artifact.task_revision === task.current_revision`；较早修订另列并可按原 Task artifact content API 打开，修订归属不明的记录不作为当前证据。历史成果文件面板带有修订标签。
- PostgreSQL 集成测试验证同路径两版产物同时保留、Task 详情回读两版，并可在旧产物 Workspace checkpoint 已过期时仅凭当前修订产物完成 Task。服务端验证通过：`cd server && go test ./internal/store/postgres ./internal/app ./internal/api -count=1`；单项 API artifact 响应测试与 Task artifact 修订集成测试通过。Portal `Assistant.test.tsx` 386 项、产物/候选定向用例 7 项、typecheck 通过。连续修订重放定向测试 `go test ./internal/store/postgres -run '^TestConversationRevisionStopsRealAgentAndRestartsWithLatestMessages$' -count=1` 通过；`gofmt` 与 `git diff --check` 通过。
- 这验证了本地 PostgreSQL 持久化/事务和 PC 页面投影，没有真实 G13 Task 的历史产物或跨端同帐号场景可验；iOS 展示与实际授权 artifact 内容读取仍待端到端验收。逐项 redo/remove 确认仍未完成。

## B02f · Trusted Go 定向包路径规范化 · 2026-12-01

- 服务端相关包全量测试首次发现 targeted Go runner 身份检查拒绝合法 `./server/internal/app` 路径，因为检查在 `path.Clean` 前包含 `./`。现在先剥离合法前缀再校验相对路径，并明确拒绝 `../` 越界及清理后变化的路径。
- 增加合法带前缀 package selector 的回归覆盖，并断言 `./../outside` 被拒绝。`go test ./internal/store/postgres -run '^TestTaskValidationRunnerCoverageReceiptRequiresExactPlanScope$' -count=1` 通过；随后 `cd server && go test ./internal/store/postgres ./internal/app ./internal/api -count=1` 全部通过。
- 此修正只验证 runner 计划/收据中的包路径身份，不代表 Linux Trusted Go 或 G13 红绿配对的真实 Task 执行；B02 仍待真实环境及独立留出验收。

## P02b · 当前与历史产物呈现 · 2026-12-01

- PC Task 详情将所有已核验产物按 `task_revision` 分为当前、历史与修订待确认；当前候选差异与当前成果证据只读取当前 Task 修订，历史产物保留打开入口，不会冒充新候选证据。PC 文件面板显示产物来源修订。
- Portal `Assistant.test.tsx` 全部 386 项通过，包含产物/候选定向用例；`npm run typecheck`、按 OpenAPI 重新生成 `schema.d.ts` 和 `git diff --check` 通过。`make pc` 从源码完成 PC 构建并打开原生客户端；只读查看现有 Task 页面，没有同一 Task 多修订产物样例可验证历史读取权限。iOS 与正式结果的跨端接续仍待实机验收。

## S05c · 逐项 redo/remove 用户确认 · 2026-12-01

- 新增 `task_requirement_rebase_confirmations`（migration `00302`），每条旧要求的 `redo/remove` receipt 绑定当前 Task/plan 修订、当前计划事件序号、前后 manifest 摘要、动作与目标 ID、当前授权版本、确认用户/凭据类型和幂等键。确认请求只选择旧要求 ID，动作与目标始终从当前持久计划读取；强 `If-Match` 使用该用户、映射和授权版本的精确 disposition SHA-256。
- Task 详情仅在当前授权且计划 fence 匹配时投影旧要求原文、动作、新要求映射和逐项确认状态。PC 卡片对 redo/remove 分别显示执行或撤回内容、要求单项勾选并逐项提交；无效或变化后的 fence 不显示为有效确认。
- 未确认的 redo/remove 同时受 App Broker 和 PostgreSQL completion 事务栅栏约束。PostgreSQL 在 Host、MCP connector、Hub command/file.put、Hostless Sandbox prepared→dispatched 事务中复核每个待确认项；没有在通用 plan binding fence 上误挡只读 admission。
- 验证通过：`cd server && go test ./internal/domain/task ./internal/app ./internal/api -count=1`；App 定向确认/工具门用例；API 强 If-Match、严格请求、幂等键与身份传递用例。隔离本机 PostgreSQL 16 实际应用 migration 00302 后，`TestPostgresTaskRequirementRebaseConfirmationIsPerItemAndInvalidatesOnPlanChange` 与 `TestPostgresTaskRequirementRebaseDispatchRequiresLegacyManifestAttestation` 通过，分别覆盖逐项隔离/幂等/计划事件变化/dispatch/completion，以及旧计划缺 manifest 时“无当前清单确认则拒绝派发、确认为完整后放行”。Host/MCP/Hub/Sandbox/file-fetch 相关 Store 派发回归及 migration rollback 受影响组共 15 项通过。`cd server && go test ./... -count=1` 通过；因未设置 `CH_TEST_DATABASE_URL`，其中 PostgreSQL 集成测试按项目约定跳过，另由前述一次性 PostgreSQL 组实测。Portal `npm run generate:api`、`npm run typecheck`、`npm test -- src/routes/Assistant.test.tsx`（389/389）及 `git diff --check` 通过；`gofmt -d` 无输出。`make pc` 从源码构建并启动实际 `morde-pc`，客户端显示原对话、任务详情和发送区；现有任务无 redo/remove 待确认数据，故此为启动与页面可用 smoke，不计作 S05 逐项确认的 PC 交互验收。构建有既有 Vite 大 chunk advisory。
- 完整 `go test -timeout=30m ./internal/store/postgres -count=1` 第一次运行在迁移回滚夹具触发 `00301_task_artifact_task_revision.sql` 的 Down `DO $$` 缺少 Goose `StatementBegin/StatementEnd` 分段标记后超时；已补齐标记，之前失败的迁移回滚组与 Store 派发定向组均通过。修复后再次在隔离本机 PostgreSQL 16 上运行完整 Store 套件，仍在 30 分钟时限退出失败（`FAIL ... 1801.606s`）；超时堆栈当时位于 `TestPostgresApprovalResponseBeforeDeadlineSurvivesExpiryScan` 的隔离 Store/迁移初始化，不能据此说这是测试断言失败或全量通过。逐项 redo/remove 的两个定向 PostgreSQL 回归均通过；`cd server && go test -timeout=20m ./... -count=1` 在未设置 `CH_TEST_DATABASE_URL` 时全包通过，其中 PostgreSQL 数据库集成用例按约定跳过。无远端数据修改或部署。

## S05d · 原生 iOS 逐项 rebase 确认 · 2026-12-01

- iOS Task 详情显示旧要求、redo/remove 动作、当前映射/撤回目标和确认状态；只对当前 Task 修订、desired revision、Plan revision/event fence 完整匹配且有合法强 ETag 的待确认项显示按钮。请求包含强 `If-Match`、当前 Task/Plan/event fence 和服务端要求的旧要求 ID；冲突后重新读取 Task 并提示用户复核。UI 使用现有 NanoMuseTones/task-section 样式；本 checkout 中未找到 AGENTS 指定的 ice-cream-blue HTML 规范文件。
- 验证通过：`xcodebuild test -quiet -project clients/nanoMuse/android/src/ios/Minis.xcodeproj -scheme morde -destination 'platform=iOS Simulator,id=F44292B7-921C-4528-A589-9A83E5CA980A' -only-testing:MinisTests/MIFTaskViewsTests -only-testing:MinisUITests/MordeRegistrationUITests/testTaskRequirementRebaseRequiresPerItemConfirmation`（退出码 0；MIFTaskViewsTests 与新增本地 fixture 确认 UI 测试通过），`git diff --check`。验证使用 iPhone 17 模拟器和本地 URLProtocol fixture，没有连接真实服务端 Task，也未在真实设备或 PC/iOS 同账号场景验收。

## PC 侧栏与工具连接提示调整 · 2026-12-01

- 按用户要求移除 PC 任务详情中的客户端候选观察表单及历史展示入口；未删除服务端观察记录、API、候选绑定或 Review 栅栏。候选差异、已核验成果、验证状态和任务工作项仍可查看。现有“验证要求清单”确认卡及其服务端确认栅栏未在本次修改，不能将本次结果理解为所有确认卡均已移除。
- MCP 连接列表后台读取失败时不在输入框中展示错误；用户点击“工具”时重读，仍失败才通过页面级提示说明。草稿已有工具选择时，发送仍保留该选择并说明由服务端核验；工具列表变化或暂不可读取时，用户仍可移除已选工具。
- Portal `Assistant.test.tsx` 全量 393/393 和 Portal 类型检查通过，覆盖重试成功清除旧提示、已选工具保留及移除。实际 `make pc` 使用独立 profile、回环 Portal 和临时 PostgreSQL 16：最终源码构建未使用工具时无 MCP 错误，在不可用夹具中点击“工具”后页面右上角提示且输入框未被占用；打开合成候选 Task 后验证状态和工作项可见，未出现客户端候选观察表单。增加重试成功清除旧提示前的构建还发送过普通测试消息，界面显示已收到。`TestNativeDesktopAcceptance` 按手工完成标记通过，数据库确认未写入候选观察且 Review 仍为 pending。该 Task 的步骤和模型为合成夹具，不代表 C07 的真实候选验收或真实 MCP 工具调用；MCP 连接从失败恢复由组件测试模拟。

## PC 任务工作项与对话布局 · 2026-12-01

- 任务详情移除“结果整理”“验证依据与候选”和“验证要求清单”表单；主、子 Agent 发言显示为工作项“对话”，打开后按原有授权读取完整记录，主 Agent 详情将任务原始请求明确标注为原始请求。结果依据在原会话正式交付摘要中按需展开；当前会话的候选差异在“文件”中按需查看；验证要求清单确认移到原会话中按需展开，服务端确认及现有审批栅栏保留。
- Task 步骤、计划事件和 Agent checkpoint 使用各自序号，PC 在各来源内保序后按保存时间近似合并；checkpoint 保存时间不等于实际发生时间，不能据此签收跨来源精确时序。
- Portal `Assistant.test.tsx` 396/396、类型检查和修改文件 ESLint 通过（仍有既有 `localFinalDeliveries` Hook 依赖警告）。覆盖对话与步骤混排、来源序号独立、详情/返回滚动位置、清单确认 fence、原会话依据、未发布任务的候选差异及授权拒绝。
- `make pc` 从源码构建，随后使用同一构建的本地隔离 Electron bundle、独立 profile、回环 Portal 和临时 PostgreSQL 16 实测：原会话的验证要求可展开，未提交确认；任务详情没有上述模块，两条合成 checkpoint 对话分列在合成工具步骤前后，点开长对话后能滚至结束标记并返回列表。`TestNativeDesktopAcceptance` 在手工结束后检查观察未写入、Review 仍为 pending。夹具对话、步骤与模型均为合成数据，只证明此 PC 交互，不是 C07/G13 真实闭环、跨端或隔夜验收。

## S05 · 重复确认复审 · 2026-12-01

- 当前 redo/remove 一律逐项确认，与“用户已明确且低风险的修改不重复确认”的产品要求存在差距。旧计划中的单一来源与原消息摘要只能证明消息身份，不能证明该要求没有同时来自 Workspace 强制规则；仅凭模型映射、关键词或用户消息摘要放行不安全。
- 曾试验只对个人 Task 的特殊双句式和要求字段不变的 redo 免确认，并以 App/API、本地 PostgreSQL 和 iOS 模型测试检查过期、撤权及投影；独立复核发现正常计划对未改变要求应使用原本无需确认的 reverify，真实普通交办不会依赖该 redo 特例。该试验代码已撤回，测试通过不代表 S05 产品问题已解决。当前确认与工具审批逻辑保持原状。
- 后续需要可核实的用户修改、要求多来源和当前授权绑定，区分强制规则、范围变化及实际需审批操作；还须验证普通中文交办、项目任务、撤权、跨端及实际 DSH 流程。S05 保持未完成。

## B02g · 按计划生成配对与本地 Linux 实跑 · 2026-12-01

- 移除精确 G13 命令白名单。仅当当前必需计划检查绑定单个字面 Go 根测试和本地包、候选已推进且有当前 B01 授权基线 pin 时，才申请复合配对；目标测试声明须相对基线新增或修改。Runner 从候选建立有界只读测试 overlay，基线与候选使用相同环境和工具链，强制 `-count=1`；未锚定名称会命中其他测试时不产配对。Store 继续复核当前授权、来源、候选 manifest、两侧快照和 Runner 收据。不支持的命令仍可按普通工具路径执行，不因缺配对而假称验证通过。旧配对收据若缺少本次新增的目标测试路径，会保持 pending，需要重跑才能生成可复核收据。
- 修复 Runtime manifest 分页误把重复父目录计入游标限额、Shell 实际工作目录未切换，以及 Go 可信运行的冷编译临时空间和遥测子进程问题。可信 Go 的临时目录上限为 512 MiB、受原 cgroup 内存上限约束；配置文件为私有只读的 telemetry=off。短暂残留进程最多等待 500 ms 自然退出，只有实际观察到空 cgroup 且未停止/超时才出收据。Go 失败汇总行需与已执行失败测试及包匹配，构建失败或零测试不算红例。
- 本机隔离 Ubuntu ARM64 VM 使用 bubblewrap、cgroup v2 和 Go 1.27.1 实跑 `TestShellJailIntegration` 及 `TestRegressionPairRealRunnerIntegration`，均通过。合成基线返回 0，候选返回 1；候选新增测试与无关测试同时存在，实际收到所选测试的基线失败、候选通过以及匹配的环境、工具链和前后快照收据。该用例还检查 telemetry 配置不可写及普通 Shell 可找到 Go。首次配对耗时 50.68 秒，超过普通 Shell 未指定超时时的 30 秒默认值；修复后仅授权配对在未指定 timeout 时采用不超过运行器配置上限的预算，显式 timeout 不变、回退普通 Shell 时按原始开始时间恢复原预算。以不填写 timeout 的同一合成场景再次实跑通过，耗时 58.46 秒；超时返回失败且不产生配对收据。
- `cd server && go test ./internal/app ./internal/runtimeclient -count=1` 通过；本机 loopback PostgreSQL 16 的 `TestPostgresTaskValidationPlanCheckReplayVerifiesReceiptAndSources` 和 `TestTaskValidationReplaySkipsBaselineViewWhenPairTrustFails` 通过；`cd runtime/morde-runtime && go test ./... -count=1` 通过。VM、数据库均为本机隔离测试，未向外发送文件。
- 这是合成样本和分层组件验证，不代表真实 GitHub Issue、真实 DSH 交办、G13 留出或 PC/iOS 闭环；测试红绿也不单独证明测试覆盖业务要求。B01/B02、V01–V03 继续保持未完成。

## G13 · 本机公开基线准备 · 2026-12-01

- 以只读 Git 获取公开 `spf13/pflag` 修前提交 `2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab`，在本机临时目录得到干净 detached checkout；未发送项目文件、未推送或修改上游。该副本仅用于评审准备，不是 Task 内获批准 GitHub 来源回执或正式封存的运行实例。
- macOS 上现成的 `sha256sum` 不支持回放脚本所需的 `--check` 参数；随后在本机隔离 Ubuntu ARM64 VM、Go 1.27.1 中以 `GOPROXY=off` 运行 `G13-public-replay.sh baseline`。脚本先检查固定提交和依赖摘要，原有测试通过；公开回归实际进入断言并按预期失败，脚本整体退出成功。这是公开基线红例，不是模型编写的测试、修后候选、独立留出或真实 G13 Task。

## 本机 DSH Guardian 隔离准备 · 2026-12-01

- 在本机 Docker Desktop 的 Linux/arm64 环境使用真实 Guardian、cgroup v2、Docker 和临时 PostgreSQL 运行 `TestRealDockerAccountRuntimeTaskIsolationAndGuardianCrashRestart`。测试先因旧 fixture 的 `task_start` 缺少必填 `task_revision` 而返回 `protocol_error`；补齐该字段后，以当前仓库源码直接重编译重跑，主测试及 `postgres-manager`、`portal-task-worker` 子测试均通过（18.49 秒）。验证了账户容器 PID/cgroup 绑定、两个 Task 进程隔离与停止、Guardian 崩溃重启和停止回执。
- DSH 源码只读挂载自当前本机树，底座使用已有本地镜像 `morde-cloud-runtime@sha256:025b7c93dd045b1e0a5f2f577fc8389a796bd8c1428df4deefc866310369e2a0`；测试容器和临时数据库没有外部网络，结束后已清理。模型、Task 输入和业务结果均为合成，未运行 C07/G13，也未验证真实模型 Review。记录保存在本机临时日志 `/private/tmp/morde-harness-guardian-lRAK7PGp/guardian-current.log`。

## 本机模型工具调用探测 · 2026-12-01

- 新增仅用于测试的 `harnessLocalModelClient`：只连接固定 `127.0.0.1` 地址及本地模型目录，禁用代理、重定向和 API key 发送，保留模型实际响应的模型名和用量。它不更改生产网关或 Review 身份目录，不声称支持图片；文本、工具调用和结果往返及拒绝非回环/重定向等三项合成 HTTP 测试通过，race 测试通过。
- 使用本机下载并核验摘要的公开 `Qwen2.5-Coder-0.5B-Instruct-4bit` 和 MLX-LM，模型服务仅监听回环，并用 macOS 沙箱拒绝该进程主动外连；另以监听/连接探针核实沙箱拒绝出站连接且允许本机访问。运行 `TestHarnessLocalModelRealToolRoundTrip` 时，模型返回 `finish_reason=stop`、零结构化工具调用，尽管正文包含类似工具请求的 JSON；因此真实工具往返**失败**。没有把普通文本伪装成工具调用，也没有将该模型用于任务。较大模型权重下载未完成，不能据此宣称已有可用工具模型。
- 此测试不包含真实 DSH 交办、Workspace 或正式 Review。后续须提供经真实工具调用探测通过的本机模型，完成 PC、真实 Gateway/Broker、授权 Workspace 和隔离 Runtime 的装配；生产模型传输及独立 Review 家族校验仍需符合现有安全和身份规则。未向模型提供项目文件或评审留出。

## S08 · 按 Morde 场景提炼缺陷处理方法 · 2026-12-01

- 参考 Lauren Tan 公开的真实用户入口验证、缺陷复现和架构约束方法，结合 Morde 的 Task、Workspace、授权和证据边界独立编写 `verified-bug-fix`，没有导入外部方法原文。该方法要求修复前在授权基线实际观察复现失败，再定位并修改，最终重跑回归并在原会话区分修改、已验证和未验证；无法复现时仍可做不依赖复现的受权调查，但不能宣称修复已验证。配对回执不能反证修前复现或语义覆盖。
- Skill 复用现有 `nanomuse_skill_read` 和任务读取授权，保留固定版本、正文摘要、调用计量和审计事件，不新增运行时或放宽授权。新增后工具目录描述一度超过 2048 字节上限，精简既有摘要以保留全部目录项；原有产品改动 Skill 同时回归。
- 更正 Hostless Workspace 写入处遗留的误导性注释：当前失败测试标记是历史 Step 元数据，既不在 Host 路径上充当统一写入门，也不能由修后的 replay 证明修前实际复现；不改变运行行为。
- `cd server && go test ./internal/app -count=1` 与 `go test ./internal/worker -count=1` 通过；其中没有配置外部 PostgreSQL 的集成用例按项目约定跳过。覆盖目录预算、固定正文发现和读取、摘要/审计以及旧授权拒绝；不代表真实模型选择、遵循方法或最终交付效果。尚需真实 C07/G13、方法启用与关闭的受控比较和评审侧独立留出。

## 本机 Qwen3 工具调用与 C07 基线扫描 · 2026-12-01

- 在本机下载并核验公开 `mlx-community/Qwen3-0.6B-4bit@73e3e38d981303bc594367cd910ea6eb48349da8`；模型进程仅监听 `127.0.0.1:27533`，离线模式且由 macOS 沙箱禁止网络出口。在 `server/` 执行 `MORDE_HARNESS_LOCAL_MODEL_SMOKE=1 MORDE_HARNESS_LOCAL_MODEL_ENDPOINT=http://127.0.0.1:27533/v1/chat/completions MORDE_HARNESS_LOCAL_MODEL_DIR=/tmp/morde-c07-model-qwen3 go test ./internal/worker -run '^TestHarnessLocalModelRealToolRoundTrip$' -count=1 -v -timeout=15m`，真实结构化工具调用及带工具结果的后续回复通过（3.04 秒）。四条额外自然查询只有两条触发结构化工具调用，不能推断该小模型能完成编码交办；未运行独立 Review，也未向模型提供业务文件或留出。
- 使用原生 `mordesync.Scan` 扫描固定源码的本机临时快照，包含已初始化的顶层 `ish` 子模块但不包含其三个未初始化的嵌套子模块：7,174 文件、704 目录、1,055,189,065 逻辑字节，清单约 2.97 MB。两个 Git LFS 指针在本机归档后展开为约 455 MB 内容；实际占用接近 1 GiB 测试配额，因此后续必须检查实例的真实配额和子模块/LFS 策略，不能以 Git 树对象大小代替完整 Workspace。该扫描不是 PC 同步或 C07 候选验收。
- 本机 `git show` 核实固定业务基线的同名实施 TODO 已列出 C07 验收状态和晚到要求；若把整个仓库开放给 Agent，会污染盲测。当前未向模型开放该副本，需先隔离全部评审材料、验证所有可达读取路径并记录实际候选快照，再开始正式评测。S00 和 V01 仍未完成。
- 探索性窄源码快照共 519 个文件、17,754,700 字节；逐文件核对固定 Git blob 和执行位，两份原登记锁文件摘要一致，路径/内容/模式清单 SHA-256 为 `00463a8898f2a7f8a6d962591182cbe4b336f9c07eca9f0591118f9065e52767`。该快照不是原完整仓库，也未作为正式夹具冻结。Node 24、禁止外联下，操作员侧旧版 `Projects.test.tsx` 47/47 通过；在单独构建副本提供原评测 JSON 后 Portal 构建通过，workbench、desktop TypeScript、morde-sync 和 macOS speech 静态构建也通过。Portal 构建后的 JS 实际包含评测内容，构建副本和产物均不能开放给执行 Agent。现有 `node_modules` 的链接均留在各自目录内，但 pnpm 布局导致 `npm ls` 无法证明全部依赖与锁一致；正式构建环境和不泄题的 Agent 验证入口仍待解决。

## S02 · 附件要求来源的 Runtime 协议校验 · 2026-12-01

- 本地复现发现，Go 已将合法 `task_attachment` 要求来源投影进当前与上一修订的 Harness binding，但 Node 的字段白名单遗漏附件字段，导致含该来源的 Task start/resume 被拒绝。Runtime 现按 Go 的附件来源合同校验附件 ID、可选页码与父 ID、成功读取调用 ID 和内容摘要；消息/Workspace 字段不能混入，其他来源的原有行为不变。白名单校验不替代服务端对附件读取、所属 Task、修订及授权的核验。
- 在 `runtime/morde-cloud-runtime` 执行 `node --test --test-reporter=dot --test-concurrency=1 test/*.test.mjs`，最终代码全量通过；首轮同一套测试汇总 349/349，最终重跑以退出码 0 确认。定向回归覆盖 start/resume、当前/上一修订、个人/项目附件、页码和 UTF-8 边界、错误字段及失效授权。这里是 Runtime 协议回归，不是实际 Worker→DSH 附件 Task、PC 或跨端验收。

## S05 · Workspace publish 并发复审 · 2026-12-01

- Workspace publish 的 Store Reserve/Commit 事务自身未重读最新 rebase/plan event。只读追踪发现，当前生产 plan 写入由 root session 发起，DSH 普通工具按 exclusive 执行，Worker 等待 Broker 结果时延后其他工具调用帧；新用户修订、已批准媒体写入和失效租约还有现有 revision、消息和租约栅栏。本轮没有找到正常 Worker 路径下在该窗口提交新 plan 的方式，未复现越权，不能仅凭缺少 Store 内检查认定漏洞。
- 若将来允许并发 plan 写入，须以真实 Worker barrier 回归验证写入与 plan 的实际顺序，并单独用 Store 夹具检验事务防御纵深；该问题不解决已记录的逐项重复确认，S05 仍未完成。

## B01 · 完整 Git 树与固定 Workspace 的有界比对 · 2026-12-01

- 固定 G13 基线有 69 个文件，而原 B01 最多接受 32 个源码读取且要求每个文件均有远读，导致该样本不可能形成完整匹配。现仍要求并重验同 Task/修订的已批准 Issue、commit、tree 和至少一份真实源码读取；所有文件通过固定 Workspace revision 的完整 manifest、真实当前目录、逐文件 Git blob 和按 Git 规则重建的子树/根树核对，即使逐文件都有远读也校验根树。回执注明 `git_tree_sha1_v1`，只列实际已批准的 source read；它依赖获准连接器提供 commit→tree 身份和 Git SHA-1，不声称逐文件远程读取或独立验证 commit 对象。
- 比较器不再用缺少根元数据的 live snapshot 计算 Task 输入身份，而是读取持久化 revision、重算完整 manifest 摘要，并在取证前后分别调用当前目录 verifier。项目 Workspace 在整个读取比较窗口使用现有只读授权 guard，窗口结束后再按原事务重验并保存回执；个人 Workspace 重新验证 `task:read`。旧回执无方法字段仍可读，方法字段遭篡改而未更新摘要会被拒绝。
- 仅在仓库限定 GitHub 连接器实际发现 Issue、commit、tree 和源码读取能力后，`mcp_discover` 的 `local_tools` 提供 Morde 本地 `resolve_issue_baseline` 参数 schema；它与连接器实际发布及已固定的远端工具清单分开。相关发现、所需工具缺失及 schema 不混入远端授权目录的定向测试通过，真实模型能否据此使用仍待验。
- 对照 [GitHub 官方 MCP 工具说明](https://github.com/github/github-mcp-server#readme)发现 `get_repository_tree` 默认非递归；原来的仓库限定 schema 不能传 `recursive`，有子目录的 G13 因此无法通过真实工具取得完整 tree。现允许并提示使用布尔 `recursive=true`，仍要求精确 tree SHA 和同一授权仓库，拒绝 `path_filter`、错误类型与未获准参数；已有非递归读取继续兼容。该递归调用仍须按现有机制审批，真实远端 MCP 调用待验。
- 对照当前官方源码，`get_commit` 使用 `detail` 而不是旧 `include_diff`，`issue_read` 可能将 Issue 包在结构化字段中，文件读取可返回嵌入资源；现按发现的 schema 收紧 commit 参数，兼容单条旧版 JSON 文本和 Issue 包装，受限接收嵌入文本/二进制资源并在回执重放时校验 URI、大小与内容，资源链接不自动访问。合成回执和客户端定向测试通过，未实际访问授权 GitHub MCP。
- MCP SDK 将缺失 `text` 与显式空文本解码为同一值；为避免把没有载荷的资源误记为源码读取，B01 不用这种空文本资源充当 source read，应选择有可验证载荷的文件。该限制不禁止普通 MCP 调用展示空文本。
- 官方当前 `get_commit` 精简结果不含 commit 的根 tree SHA。操作员对另一个公开仓库的只读 Git Trees REST 观察到用 commit SHA 请求时响应中的 `sha` 回显输入，而其真正根树 SHA 不同；官方文档没有承诺该行为可构成 commit→tree 密码学证明。因此当前缺少根树身份时继续拒绝建立 B01，须补充受权且能核实这一关系的来源；不能把重建树、成功调用或一个共享文件的读取包装成真实 Issue 基线。该发现不代表官方托管连接器的实际版本已验证。[GitHub 获取树文档](https://docs.github.com/en/rest/git/trees#get-a-tree) · [官方树工具实现](https://github.com/github/github-mcp-server/blob/main/pkg/github/git.go)
- 对照真实 Git 生成的 73 文件样本验证根树、目录排序和模式；缺失/篡改树项、源码读取不符、目录变化、缺少完整标记及撤权守卫均拒绝。本机禁网 Linux 容器使用真实 `workspacecurrent.Store` 验证固定 manifest 与目录一致、软链目标或普通文件变化均不匹配。操作员侧另用固定 G13 archive 和真实公开 tree JSON 核对全部 69 文件、两个目录；其中一份 source read 是本地构造，verifier 为测试替身，不代表已批准 GitHub 操作。
- `cd server && go test ./internal/app -count=1` 通过；隔离 PostgreSQL 16 的 B01 收据保存/重验、Review replay 及 B02 配对回放测试通过，其中新增 `comparison_method` 持久化和重读覆盖。真实 GitHub 授权 Task、正式 baseline pin、真实 B02 配对及完整端到端仍待验。B01 现明确拒绝根、文件或目录元数据未知的输入；操作员侧的合成测试替身只是假设元数据为空，不是对磁盘原生属性的证明。
- 本机 `make generate` 曾发现已有 `00302` 迁移对应的 sqlc 模型未生成，现按固定工具版本生成并提交；再次运行 `make generate` 后生成文件无差异。本机固定版本 `make lint` 仍因 36 项仓库诊断失败，包含既有 bodyclose、errcheck、errorlint、gofmt、govet、ineffassign、staticcheck 和 unused 问题；本轮新增代码的最终增量 lint 另行记录。

## S06 · live Workspace 快照元数据 · 2026-12-01

- 原扫描把根目录元数据留为未知，却将未读取 xattr/ACL 的文件和目录标为已知；软链模式也与 Workspace manifest 合同不一致。真实 Store 现持 Workspace 锁，通过校验过的根句柄调用 `morde-sync.ScanOpenedRoot`，保留 root/文件/目录/软链元数据和硬链接拓扑；无法读取元数据的旧替身如实标未知。被底层扫描器省略的保留路径、特殊文件和特殊权限位按安全失败处理。
- 禁网、无额外 Linux capabilities 容器内，对 `internal/app` 和 `internal/storage/workspacecurrent` 执行 `go test -race` 两包全量通过；追加特殊权限检查后重跑 `TestWorkspaceLiveSnapshot|TestScanLiveWorkspace` 定向 race 通过。实测根/文件/目录 xattr、Linux POSIX ACL、软链目标和模式、硬链接、根目录替换，以及扫描期间内容/元数据变化；真实 `MatchesManifest` 对快照接受、对后续 xattr 改动拒绝。macOS app 包测试与相关 `go vet` 通过；非空软链 xattr/ACL 未验证。
- 上述扫描锁只覆盖扫描期间：扫描后到 Direct Publish 数据库提交之间没有跨步骤原子锁，缓存块不一定重读；外部 Host 在该窗口修改的影响尚待复现和修复。严格扫描遇目标项目之外的保留路径或特殊文件也会拒绝整个快照，可能影响项目同步。没有完成真实 PC、C07 或 G13 验收。

## 本机真实模型及客户端尝试 · 2026-12-01

- 使用禁止外联、只允许本机模型的隔离环境，真实 TaskWorker、DSH、PostgreSQL 和 ModelGateway 完成一次无 Workspace 的 C07 自然原话探测。测试专用的 HTTPS 身份仅在内存中映射到固定回环模型地址，不属于生产 provider；Guardian/supervisor 为测试替身。Qwen3-0.6B 调用模型一次、未调用工具，回复要求确认需求与工作项是否存在；Task 状态为 completed，只有 progress/result，未创建候选。该探针没有 PC 收件、Workspace、真实问题修复或原会话交付，不能作为 C07 签收，也不能把 completed 理解成业务完成。
- 旧版 PC 的操作员侧测试服务创建三条项目工作项并确认功能开关，组件测试 47/47 通过。隔离 `make pc` 构建后，Chromium 内层沙箱与外层 macOS 沙箱冲突，未出现可操作窗口；临时关闭内层沙箱并保留外层文件/网络隔离的尝试仍未出现窗口，进程停在系统 Security 调用后被终止，未操作系统授权提示，也无法确认该调用是否产生系统侧变化。没有完成 PC 原生入口、候选或跨端验收。
- 后续只读核查确认 Electron 在 macOS 使用系统 Keychain，单独的用户数据目录不能隔离默认钥匙串；切换用户默认 Keychain 会修改真实用户环境，未这样做。另一项本机 Linux 容器探针使用官方缓存的 Electron 二进制，在保留默认 Docker 安全策略和 Chromium 沙箱时，普通用户创建命名空间返回 `Operation not permitted`；现有镜像也没有产品支持的 GNOME Keyring/libsecret。没有启动 Linux 用户界面或读取用户 Keychain。可由管理员提供具备受限命名空间、独立 DBus 和已解锁临时 GNOME Keyring 的隔离 Linux 桌面/VM 后继续 PC 原生验收。
- G13 本机测试曾创建隔离 Workspace revision 和真实 Task，Worker 已领取；DSH 启动时因隔离配置阻止 Node `lstat` 仓库根而失败，尚无模型调用、工具调用或 Issue 审批。后续该并行探测被安全审查拦截，提示内容可能涉及网络安全风险；未继续被拦截的操作。相关不完整测试脚手架移至本机临时目录，临时数据库和模型服务已停止。V01、V02 和 V03 仍未签收。
- 另对固定 `mlx-community/Qwen3-8B-4bit` 修订 `545dc4251c05440727734bcd94334791f6ab0192` 的公开权重做本机 SHA-256 校验；MLX 模型仅监听 127.0.0.1，进程受限为不可主动外联，探测后停止。`TestHarnessLocalModelRealToolRoundTrip` 通过；5 个合成中文请求中，读文件、查询订单、运行测试、列目录各生成预期结构化工具调用并在回复引用对应合成回执，普通问候未调用工具。所谓测试回执由脚本构造，没有真正执行模型提出的命令；这只是小样本工具协议探测，不证明编码能力、Skill 效果、独立 Review 或两条正式交付。
- 使用经过清单核对的 519 文件窄 Workspace，在隔离 PostgreSQL、真实 Worker/DSH 和本机 8B 模型中探索 C07 风格交办；模型首次调用 `ask_user` 时 Broker 提交两个 Step，Store 原 ToolCall 契约要求恰好一个，返回 `task tool call progress is invalid`，任务留在 running，未生成候选。该分支还缺少 step 澄清要求的工具名和 ToolCall 阶段字段；修复及事务回归后，同一交办重跑已把真实待答请求写入 PostgreSQL，未模拟用户答复。
- 重跑时模型未先调用可用的 Workspace 搜索、读取或 Skill，直接询问浏览器/操作系统、是否刷新或清缓存、是否有错误日志以及具体改动。原交办已有 PC Todo 的改动意图与范围，且目标是原生 PC；前几项只有在定位确实受阻后才可能需要，最后一项属于重复询问。这次记录到的非必要追问不能算业务通过。窄快照不等于原冻结仓库，工具范围不含终端、Web、MCP，也没有实际 PC 或独立 Review；测试 PASS 仅指记录到待答，不是 C07 签收。

## 中止时未提交的改动与后续阻塞 · 2026-12-01

- 用户清除目标后停止继续开发。B01/MCP 资源适配、共享项目授权和锁序、step 澄清修复，以及本段文档修改仍在本地 `release` 工作区，尚未提交。它们的最终组合尚未完成回归，不能视作已合并交付。先前 PostgreSQL 17 项授权和锁序用例通过；后续真实 Broker→Store 红例与夹具仍在调整，不能把 Store 单独通过说成完整链路通过。
- 共享项目首次 `mcp_call` 的真实数据库测试在创建审批时被 `step-scoped gate does not match the persisted tool call` 拒绝：模型实际工具名、内部连接器别名、步骤摘要、精确审批摘要和 operation 摘要的现有合同不一致；需同时修复创建、审批响应、持久化操作关联、计划证据和 DSH 恢复，不能简单放宽身份或 hash 检查。新增测试文件含尚未复验的红例，不应当作已通过的回归。
- 一份约 44 KB 且包含大量需 JSON 转义字符的嵌入资源可能在持久化时超过 64 KiB；当前调用链可能把已收到结果标为 unknown 并阻塞后续调用。尚未修复；需要在明确知道结果已返回且可持久化终态时保存有界的 unsupported 状态，不重派发，真正的未知结果和撤权仍保持原对账边界。
- `ask_user` 修复的应用层、PostgreSQL 持久化与恢复及相邻路径定向 `-race` 曾通过；新增撤权测试由不适用的 token 轮换假设改为 installation 撤销后，按停止指令尚未重跑。最终工作区仍需编译、定向测试、完整必需检查和集成审阅。PC、跨端、故障组合与隔夜验收均未完成。


## Harness 启动无响应及用户表达 · 2026-12-01

- **现场只读排查。** 截图对应任务 13:41:51 创建，13:41:53 和 13:42:24 记录 `task_protocol_start_invalid`，13:42:27 生成失败说明。日志/数据库中该 Task 的 Agent 模型调用、检查点和工具操作均为零；工具能力和网页搜索可用。运行的 Portal 构建来源为 `ba2532bf0630084bc5d261e2cea70b6a0460cca1` 且带未提交修改；实际固定 Runtime 镜像的账号运行时和引擎文件与旧 `a706cf39` 一致，其启动帧字段集合缺少新端使用的 `harness_binding`。完整现场启动帧未记录，故版本错配是得到实验证据强烈支持的根因，不虚称已逐字段证明现场帧。
- **先复现和验证方案。** 在临时 Go overlay 中以相同当前 Worker、合成合法绑定和真实 Node 对照：旧 Runtime 拒绝启动，模型调用/检查点均为零；匹配 Runtime 产生一次合成模型回复并完成。修复后同一对照中旧 Runtime 在握手即拒绝，仍无模型调用/检查点，匹配 Runtime 完成。另以缺失联网工具能力复现启动协议拒绝，是独立可触发条件，现场证据不支持将其作为上述截图事故的原因。
- **本地实现与验证。** 新增账号 Runtime 协议修订号，严格校验身份和完整旧握手后才将缺失或不匹配版本标记为协议不匹配，不改 checkpoint 的 engine version；部署前对配置的专用本地 Docker Engine 里的固定镜像逐文件比对 Runtime 源码。首次任务通过租约、修订、授权、检查点、已停止凭据及模型/工具/外部操作账本围栏确认无派发后，持久化失败阶段和原因并通过既有 outbox 向原会话回告；数据库集成测试证明版本不匹配可在模型不可用时回到原会话且重跑不重复。Worker `^TestCloudDSH` 全族、相关定向 race、真实 Node + 隔离 PostgreSQL 的账号 Runtime 复用/重启恢复/兄弟任务隔离通过；Portal `Assistant.test.tsx` 最终 434 项通过；Runtime 全量 350 项、App/API 全包和 `make generate` 通过；`make lint` 仍报告原有 36 项，按本轮起点 `67f2f322b` 做增量检查为 0 项。诊断字段为闭集，不记录错误载荷、凭据或推理。
- **PC 合成界面验证。** 从源码 `make pc` 构建后，用隔离 Electron 数据目录及本机 Portal/隔离 PostgreSQL 的合成 Task，在实际 PC 打开任务和按顺序排列的“对话”工作项；展开长消息并滚动至末尾，侧栏没有结果整理、验证依据模块或客户端观察表单。另以独立合成任务走真实 Broker、PostgreSQL outbox 和确定性回告，在 PC 原会话及任务详情看到版本不匹配的中文说明；计划更新和运行命令的工作项名称也能区分。随后修复已有工作项时仍出现空态的跨分组问题，434 项 Portal 测试通过；最后一次重启隔离 PC 进程停在 macOS `SecItemCopyMatching` Keychain 调用，未出现可操作窗口，未修改或绕过 Keychain，故空态修正后的实际 PC 复验未完成。上述样本不是现场真实失败，也不是 C07/G13 端到端签收。界面回归还需覆盖有意义的多种真实工具动作及故障结果。
- **尚未证明。** 恢复中的旧任务若在取得 Account Runtime 时握手不兼容，只有旧 Agent 有有效停止回执并且 Task 租约、身份、授权、修订和检查点不变时，才经同事务进入待核对状态并在原会话作确定性解释；隔离 PostgreSQL 已验证未停止与篡改回执均拒绝、重新领取后的已停止 Agent 在旧模型调用已派发时不会丢失未知状态或重新派发。没有停止证明时仍可能等待，必须恢复匹配环境并对账旧操作；共享 Runtime 里已注册但未武装的任务缺少独立可靠的未派发/停止证明，不能擅自停止兄弟任务或报确定失败。`writeCloudDSHFrame` 的写入可能在调用方取消后迟到，且共享管道的 `Close` 不会提供该任务已停止证明，因此不能以当前未武装状态推断没有派发。需先建立与 Guardian 和实际发送边界一致的持久状态及可靠停止/未派发凭据，再验证迟到发送、进程崩溃、租约变化和兄弟任务继续运行等组合。单机部署检查的完整 Python 套件 25/26：既有管理员引导文档缺少测试要求的文字导致 1 项失败；镜像检查定向测试通过，真实 Linux/systemd 部署未执行。实际镜像校验不证明镜像内 Node 或依赖树的完整性。
- **澄清恢复本地试验，未合入。** 使用原 HEAD 的 Go 文件和旧 Node 对照，结构化澄清的 Worker 重启恢复在修改前同样失败。测试夹具先适配步骤等待允许独立工作继续的现有语义，随后发现恢复等待被错误归类为未知结果、Worker 发送已答复 gate 太晚、已答复 `ask_user` 在新代次的持久准入不足，以及 gate 答复检查点无法像普通会话消息一样校验来源。试验在最后一页检查点之前传递已答复结果，并增加与当前任务、授权、调用和已答复记录绑定的来源证明；隔离 PostgreSQL、真实 Node 和 Worker，使用合成模型的澄清重启、取消、并发隔离及旧版 `ask_user` 四个业务测试均以 `-race` 通过；其中正常恢复检查了原会话一次回复、一次原调用对账和检查点回执。Runtime 全量 351 项、App/API 全包、迁移回滚/重建定向测试及相对 `ed125239a` 的增量 lint 通过。它们不是真实模型、线上任务或 PC 跨端验收。
- **澄清试验的限制与保存。** 该试验只对已回答 `ask_user` 建立结果证明。其他审批 gate 缺少可独立核验的操作结果证据，试验代码会在对账及执行外部操作之前暂停，因而会阻挡合法已批准操作；旧格式 gate 缺少新证据时也不能自动恢复。真实 PostgreSQL 下回执丢失后的跨代重放及全部审批竞争尚未验证，不能把试验当成完整修复。一次检查点安全校验子任务被自动审查中止，提示内容可能涉及网络安全风险，并要求如有需要先检查 [Daybreak 访问](https://platform.openai.com/settings/organization/status-and-access)；该部分未完成完整安全审阅。为避免影响 release 的既有审批功能，试验保存于本地 Git stash `abcc45a82433334fb9e407c634794a8609962762`，没有合入分支；其中账号 Runtime 协议 3 和迁移 00303 仅属于该试验。增量 lint 在保存前为 0 项；不得把试验结果套用于当前 release。
- **当前 release 复核。** 试验保存后重新运行 Portal `Assistant.test.tsx`（434/434）、类型检查、启动和恢复相关 Worker 定向测试，以及隔离 PostgreSQL 的首次启动无派发、版本不匹配原会话回告、已停止恢复待核对三组 `-race` 测试，均通过。数据库测试第一次使用了错误的临时夹具凭据，未连接成功；改用该隔离容器自身配置后通过。
- **管理员后续动作。** 在审阅和完成候选后，从同一 release 候选构建 Runtime 镜像，在服务所配置的专用 Docker Engine 中使用固定 RepoDigest，核对 Portal/Runtime 协议和数据库迁移均与该候选匹配。先等待在途任务安全结束，再按部署检查切换并核对健康状态；对已有结果未知的任务先查操作账本再决定处理。此前只读检查测试机主库至 migration 292，当前已提交 release 为协议 2、迁移至 00302，默认 Host 曾处于 `stopped/restore_failed`；若需 C07/G13 真机验收，管理员还需恢复同一授权默认 Host 为 running 且心跳健康，并准备其隔离 Workspace 和 G13 受权来源。PC 最后空态修正的复验需要已解锁且可供隔离客户端访问的 Keychain，或提供具有隔离用户会话和已解锁独立密钥环的桌面/VM，再从源码 `make pc` 测试无工作项和已有工作项两种状态。上述服务器状态不是实时监控；本轮不部署、不修改远端服务或数据库。

- **并行 Git 状态。** 工作期间发现本地 `release` 出现 `27a075b68`、`d91e268c2` 两次非本代理发起的提交，前者将当时工作区既有未完成改动与本轮变更一起纳入；本地远端跟踪引用的 reflog 显示两次 `update by push`。这两次提交和推送并非本代理发起；这些混合变更并未全部完成端到端验证，不能将推送等同于发布验收。

## 用户可理解的表达原则 · 2026-12-01

- 用户指出原会话中的“验证要求清单”难以理解。代码检查确认：当前 PC 对匹配原会话且带要求清单的任务展示该入口，内容包含要求来源、验证命令和技术标识；确认 API 记录的是用户对当前版本清单完整性的声明，并非测试通过证明。该记录目前用于部分验证、持久等待和旧计划恢复的条件。此前仅把清单从侧栏搬到原会话，保留了技术表单和不必要的用户负担，不符合产品定位。
- 已将用户可理解、自主推进、必要决策和可核验交付等原则写入根目录 `AGENTS.md`；在 H03 及相关 PC/流程文档中将技术清单列为待改问题，明确保留验证与审批边界。本次仅修改约定和任务文档，没有改动产品代码、执行 PC 验收或声称现有清单已修复。
- H03 后续方案已拆明整体核验、持久等待、旧计划改要求三处服务端依赖。复跑现有 `Assistant.test.tsx` 的原会话清单用例，1 项通过，确认测试仍把原会话入口和提交完整性声明作为预期行为。此次验证范围为现状复核，H03 的代码改造和实际客户端验收待做。

## 技术验证清单与必要业务确认 · 2026-12-01

- Harness 在后台维护验证清单，PC 与 iOS 在原会话展示需要用户决定的业务变更，沿用现有授权与审批流程。沿用当前任务范围和授权的决定可跨测试命令变化保留，变更范围仍要求重新确认。服务端核对等待条件并持久登记，无须用户签核。旧要求具备可信来源时继续核对，缺少依据时暂停受影响的工作，在原会话说明原因并保留工作记录。可信检查记录继续绑定候选，不能证明整体覆盖时明确说明缺口。
- 实际 `make pc` 接入隔离本地 Portal 与 PostgreSQL，查看带技术验证清单的普通任务时原会话和任务侧栏没有确认入口。另打开一条合成的空表导出变更，在原会话确认“空表增加一行暂无数据”。持久数据库仅出现一条具体决定回执，没有通用清单声明，确认卡片随后消失。
- PC 对话自动化 436 项、Runtime 350 项、iPhone 17 模拟器 4 项通过。iOS 覆盖待决项筛选、过期决定拦截、无待决事项的暂停状态和一次界面确认。复跑时未签名的测试构建无法写入模拟器钥匙串，改用本地签名后通过。Go App、API、Worker 及相关域测试通过，增量 lint 为 0 项。
- 隔离 PostgreSQL 的 `-race` 回归覆盖无签核等待及事件和定时唤醒、只改测试命令时复用决定、业务范围变化时重新核对，以及旧要求依据缺失后只留下暂停说明。使用本地合成数据。真实模型的完整交办、隔夜等待、PC↔iOS 跨设备接续仍待验证。

## PC 技能入口与 MCP 工具容量 · 2026-12-01

- 修复前，技能管理埋在「记忆」内，界面用例找不到独立入口。容量边界用例也确认，基础定义占满时会一起略过已选 MCP 的发现和调用入口。
- PC 增加「设置 → 技能」，呈现两条内置方法示例，并复用个人技能的保存、格式检查和启用流程。格式检查点击后直接执行，启用和删除仍需确认。实际 `morde-pc` 使用隔离账号和本地接口夹具，从头像菜单走通保存草稿、检查格式、确认启用，再切换到「记忆」返回验证状态。PersonalData 和 PortalLayout 共 54 项测试、类型检查及 PC 前端构建通过。
- Broker 在 64 项内为两个 MCP 入口和澄清工具预留位置。已明确选择连接器且必需工具确实放不下时，记录容量原因，已在原检查点保存工具清单的任务仍沿用历史清单。App 和 Worker 的定向 `-race` 测试覆盖容量边界、未选连接器、旧检查点和零派发，连接器目录第 65 项的调用测试通过。
- 隔离 PostgreSQL 的 3 项启动与回告回归通过。包含已派发时禁止判定为未启动、当前任务的容量说明只发布一次、原对话不显示内部错误码。PC 验证使用本地合成账号，真实模型与连接器组合仍待验。
- 服务端普通全量测试、覆盖率运行与生成检查通过。全量 `-race` 两次在既有模型调用取消用例超时，该用例定向复跑三次通过。修复相关的 App、Worker 和隔离 PostgreSQL 定向 `-race` 通过。全仓库 lint 报告 34 项诊断，改动段未报告新的诊断。

## PC 技能页布局与原生确认框修复 · 2026-12-01

- 旧界面的格式检查使用 `window.confirm`，截图中的系统确认框来自这一调用。现行技能页默认展示技能列表和内置方法示例。新建、查看和编辑按需打开，列表只显示名称、用途、状态和可执行动作。
- 用户点击「启用」后，客户端先让服务端检查当前草稿，确认该版本检查成功后才提交启用。检查失败时保留未启用状态，并在页面显示同步原因。删除使用应用内中文确认，取消时保留技能。
- 实际 `morde-pc` 使用隔离本地接口走通新建、编辑、启用、取消删除和确认删除，检查系统确认框次数为 0。复测覆盖草稿同步期间打开详情以及同步完成后恢复编辑，核对页面标题与多行输入区尺寸。PersonalData 和 PortalLayout 共 55 项测试通过，覆盖检查未成功时不会发出启用请求。类型检查与 PC 前端构建通过。

## 主机控制权变化后的重新审批 · 2026-12-02

- **复现与修复。** 在隔离 PostgreSQL、真实本地 DSH Runtime 和模拟 Host 的回归中复现：原审批通过后主机控制权版本变化，Broker 创建新审批，但恢复流程错误地把等待审批当作操作终态。现在先校验新旧审批绑定同一任务修订、步骤、工具调用和操作，再持久等待新审批；恢复时以最新审批决定继续，并将确认记录绑定原检查点。已有步骤审批与澄清的身份和授权围栏不放宽。
- **回归证据。** 原失败用例及主机授权撤销用例通过；新增回归覆盖等待期间重启 Worker、重新批准只执行一次、重新拒绝不执行、崩溃后从原检查点等待新审批、审批回应与挂起竞争以及确认记录幂等。相关 PostgreSQL 竞争用例以 `-race -count=5` 通过。实际 `morde-pc` 使用隔离账号、本地 Portal、临时数据库及模拟 Host，显示新审批并在批准后回到原会话显示完成，模拟操作记录为一次；这不代表真实远端 Host 或跨端验收。
- **服务端检查与覆盖口径。** 不配置 PostgreSQL 和 OpenSandbox 时，`go test -race` 覆盖全部 Go 包通过；按 `internal/` 排除 `sqlcgen/` 汇总语句覆盖为 60,013 / 132,006，**45.46%**。另启用本地 PostgreSQL，存储层 1,325 个顶层用例分四组运行，1,315 个通过、10 个按环境跳过；带数据库的 Worker 用例 592 个通过、12 个跳过，其他 Go 包通过或按条件跳过。合并数据库集成测试后的 `internal/` 覆盖为 95,761 / 132,006，**72.54%**，两种口径均未达到 80%。真实 OpenSandbox、依赖 Linux 或外部模型的跳过项未验证。
- **其他检查。** `go vet`、改动范围的增量 lint 和隔离目录中 SQLC 生成结果比对通过；全仓 lint 仍有 33 项已有诊断。当前工作区没有根约定引用的 Harness 总流程和实施 TODO 文档，未将测试结果写入缺失文档。

## 独立网页查询与原消息重试 · 2026-12-03

- 核对截图对应的两条消息。新闻请求已被模型识别为网页搜索，路由却因先前消息未解决而追问要修改哪个任务。README 请求在调用路由模型前失败。同一时段运行时握手失败，线上配置的镜像没有返回服务端要求的协议版本。用例复现了失败实例仍持有租约时，下一次请求得到通用错误的情况。
- 用 `make pc` 启动实际客户端，连接本地 Portal、隔离 PostgreSQL 和测试模型。先发送“查阅 DeepSeek Harness 官方仓库 README”，模拟握手不兼容，看到“云端执行服务暂时不可用，原消息已保留”。恢复后发送“你看下最近AI有什么新闻”，收到对应的测试回复。再点 README 原消息的“再试一次”，同一条消息收到自己的回复。
- 数据库中两条用户消息各对应一个已完成的网页查询任务。README 重试沿用原消息 ID，未重复建任务。回归覆盖了不完整历史、失败租约、恢复前的停止确认和重试幂等。本次验证使用本地测试内容，线上模型和公开网页的实际查询结果待服务端与运行时镜像配套发布后验证。
- PC 对话页面的 442 项测试和 TypeScript 检查通过。服务端 App、Worker、对话领域测试通过，相关路由及 PostgreSQL 重试用例通过 `-race` 检查。本地运行时启动、取消和复用冒烟测试通过。

## PC 真实网页查询修复 · 2026-12-03

- 截图对应的线上运行时与 Portal 协议版本不匹配；在用户授权的现有服务器上，使用服务器已有源码和依赖构建匹配的运行时镜像，并在确认无在途任务后切换服务。没有上传文件。服务健康检查与就绪检查通过；本地改动仍须纳入后续发布，避免服务器源码或配置被部署覆盖。
- 公开网页查询按现有授权调用搜索及读取工具。搜索引擎增加可用的 Yandex、360 搜索；新闻专用引擎返回确定的空结果时，在保留时间范围并重新核验授权后尝试普通搜索，候选来源仍须读取正文和确认日期。GitHub 首页、根文件和 raw 根文件访问超时且官方 API 可用时，仅对可无歧义解析的公开地址读取对应文件，校验仓库、文件身份、编码、长度和 Git blob 摘要；不绕过网络策略或授权错误。
- 个人会话首轮独立网页查询只携带有界的近期上下文，模型看到省略提示；后续修订和其他任务保留原有上下文。搜索结果对一般网页查询最多返回 3 条、新闻最多 5 条。已结算的网页读取用尽既有上限后，非自适应预算路径改为根据已读资料整理答复；未知读取不能算已完成。保留任务硬预算、保守输入预留、请求身份和工具授权，缺少证据时说明缺口。
- 实际 `morde-pc` 中，独立 README 请求完成 1 次搜索和 3 次网页读取，原会话收到中文归纳和固定提交的官方 README 链接；答复注明只读到部分 README，页面仍提示结果尚未完成独立核验。两个不同任务的工作项已从客户端分别打开：失败任务的读取记录显示失败，成功任务显示独立的搜索和 README 读取记录。新闻查询实际读取 Apple 新闻稿和 MacRumors，回复了一条可核实新闻；扩大候选后的再次查询读取 The Verge，另一来源读取失败，仍只核实到一条新闻。两次均如实说明第二条未完成，不能算两条新闻验收通过。
- 服务端完整 `make test race cover`、`make lint` 和隔离目录的 `make generate` 比对通过；完整覆盖率运行在未启用数据库集成环境时汇总为 45.7%。最后新增的搜索回退与预算边界通过相关 App、Worker 全量测试和定向 `-race`；搜索补丁 24 项测试通过。真实 iOS、跨端及其他上游网站的可访问性未验证。

## 网页研究与答复质量调整 · 2026-12-03

- **复现与变更。** 原研究路径同时限制最多两次搜索、一次成功搜索、三次读取、两个来源，并在三次读取后禁用工具强制整理；一般搜索与新闻搜索候选分别限制为三条和五条。现取消这些任务级固定数量和强制整理，保留授权、实际任务预算、同一成功或未决请求去重、读取窗口大小，以及异常或未知结果不重复派发的约束。搜索候选采用连接器原有的每次最多十条。两份 SOUL 和网页研究提示要求按具体问题核对覆盖、来源、日期与缺口，主动补证并以自然中文作答；提示词是自检要求，不是独立质量证明。
- **本地回归。** Runtime 全量 360 项测试通过，定向用例覆盖两次不同搜索、四次网页读取、继续查找及相同请求拦截。服务端 App 和 Worker 的相关定向测试及 `-race` 测试通过；旧版一般/新闻搜索记录按原请求摘要恢复且不重复派发。本地隔离 PostgreSQL 下，当前版本的 `TestCloudDSHModelRecoverySurvivesWorkerProcessRestart` 通过：模拟已确认无消耗的模型故障后重启 Worker，搜索未重复派发、最终结果只交付一次。这不是跨版本升级期间未决模型请求的验证。
- **服务端检查。** `make lint`、`make test race cover` 通过；未启用数据库集成环境的 `internal/` 汇总覆盖率为 45.7%。在隔离副本执行 `make generate` 后生成文件与当前仓库一致。
- **客户端与模型样例。** 实际 `morde-pc` 连接本地 Portal、隔离 PostgreSQL 和模拟模型，发送新闻与 README 两个任务；分别打开各自工作项中的对话，可见各自的模拟结果。观察结束后测试服务等待关闭信号超时，夹具自身未通过；测试工具也未保存真实网页操作，因此未验证网页工作项记录。另在禁止外联的本地 Qwen3 8B 上，以两条虚构网页工具记录生成一条答复，结果关联了两条日期和链接；其他合成样例出现过日期错误及无依据的效果推断。样例不足以说明真实模型稳定达到标准。
- **未完成验收。** 尚未将此次改动发布到现有服务器；真实 DeepSeek、真实搜索来源及多窗口、失败回退的 PC 端结果、耗时和成本均未验收。默认 Task 预算仍为 50,000 模型 token，复杂研究可能在达到预期前受限；调整需兼顾显式额度、成本和既有消息/任务幂等身份。跨版本在途模型调用的账本恢复仍待专项验证。

## PC 搜索工作项展示 · 2026-12-03

- 搜索详情从已保存的结果预览展示关键词、标题、域名及可展开的摘要；合并相同网址，并标明记录截断。搜索工作项不再展示工具记录、原网页入口和摘要标签；格式不完整时仍展示已有的文本摘录，不将搜索摘要冒充已阅读或核实的网页。
- 复现的 20 条未关联当前消息的历史任务原先打开侧栏时触发 20 次完整详情请求，调整后列表只读取摘要，点开具体任务或打开文件页时才读取所需详情；进行中和消息关联的任务仍按原规则读取。空闲任务列表的轮询间隔由 5 秒调整为 30 秒，活动任务仍为 5 秒。测试覆盖不同任务的工作项隔离及历史任务成果。
- 实际 `make pc` 连接本地 Portal、隔离 PostgreSQL 和合成模型，打开两个本地测试任务及搜索工作项。测试服务为两次任务详情注入相同的模拟搜索记录；客户端显示去重后的来源和摘要。这验证了客户端交互，但不能证明真实搜索记录的任务归属，也未验收线上数据或实际网络耗时。
- 对话页、解析和刷新策略的 505 项测试通过；PC 和 Portal 类型检查通过。Portal 全量 lint 仍报告既有 AccountSettings effect 错误及 Assistant hook 依赖警告。本次改动仅在本地，未上传文件或更新服务器。

## PC 任务动态状态图标 · 2026-12-03

- 任务列表使用同一轨道图标：执行中及正在停止时转动，其余状态静止；系统开启减少动态效果时不播放动画。任务与工作项详情标题不再显示状态图标，任务标题不显示“已回复”，搜索词卡片不显示“搜索关键词”标签。工作项列表中的状态图标和需要用户注意的提示保留。
- 从源码构建 `make pc`，以隔离 PostgreSQL、本地 Portal 和可控的合成任务在实际客户端检查：运行中的图标连续画面位置发生变化，已有结束任务的图标保持静止；释放运行中的任务后，列表状态切换为未运行。打开任务和搜索工作项后，客户端可访问性信息确认标题标记已去除，搜索词及搜索结果仍在。测试服务为工作项注入模拟搜索记录，不能据此证明线上数据或搜索内容质量。
- 对话页、搜索结果解析和刷新策略共 506 项测试及 Portal TypeScript 检查通过；隔离数据库的客户端验收夹具通过。改动仅在本地，未上传文件或更新服务器。

## PC 工作项工具记录入口 · 2026-12-03

- 移除工作项详情的“查看工具记录”入口；页面地址、网页摘录、可查看的来源位置和命令输出仍可查看，校验值等内部信息不再显示。命令的执行位置、工作目录、已确认退出码和输出保留；未确认或已取消的工作项不显示未确认的执行结果。
- 本地 `make pc` 连接隔离 PostgreSQL 和合成模型，在实际客户端分别打开注入模拟数据的网页读取与命令工作项；网页摘录可展开，命令、工作目录和输出可见，均没有工具记录入口。两个本地验收夹具通过；这不是线上数据验收。
- 对话页、搜索结果解析及刷新策略共 507 项测试通过；最新的未确认状态回归、Portal 类型检查和 PC 构建通过。改动仅在本地，未上传文件或更新服务器。

## PC 任务动态阅读位置 · 2026-12-03

- 旧版实际客户端中，查看历史任务时新增任务插到列表前方，会让可见内容下移一行，列表末尾的一条已加载任务也被挤出。调整后，在离开顶部浏览时保持已有任务顺序和可见位置，新任务仍排在上方；返回顶部后恢复最新排序。加载更多时也保留正在阅读的位置。
- 去除对话回复头像旁的“Morde”文字和 PC 任务列表的重复标题栏，保留顶部工作区标签及任务详情的返回入口。停止状态的任务图标使用完整圆环，运行状态继续播放动画。
- 使用 `make pc` 构建的客户端、本地 Portal、隔离 PostgreSQL 和 20 条模拟历史任务，实测加载更多和新增任务后原有可见任务保持位置；返回顶部可看到新增任务，任务详情、返回及关闭侧栏入口正常。客户端夹具通过。这些检查使用本地合成数据，未验收线上任务。
- 对话页、搜索结果解析及刷新策略共 508 项测试通过；PC 前端类型检查和构建通过。改动仅在本地，未上传文件或更新服务器。
