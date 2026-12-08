# Morde 任务自动续额实施 TODO

> 状态：实施中；AR00–AR05 已完成，AR06 进行中，AR07–AR13 尚未开始。工作在 `release` 分支进行；当前工作树已有多处未提交改动，逐项保留并避开无关范围。
>
> 依据：[任务资源限制现状与长任务修复方案](Morde任务资源限制现状与长任务修复方案.md)、[Hermes 长任务最终设计](Morde-Hermes消息处理与长任务能力优化最终设计方案.md)、[Hermes 实施清单 T23/T27/T28](Morde-Hermes对话与复杂任务优化实施任务todo清单文档.md)、[子 Agent 与外部工具实施清单](Morde-子Agent分派与外部AI工具接入实施任务todo清单文档.md)。
>
> 2026-12-07 用户确认：Task 与工作项的初始预算均可在账户可用额度和用户明确硬上限内，由主 Agent 判断后自动提高；首版同时覆盖手动交办与定时/计划任务。外部工具可使用各自账号，外部费用和可获得的用量单独说明；无法实施用户要求的跨执行者硬总限额时不派发外部工具。
>
> 2026-12-08 新目标：[补充设计](Morde-主Agent对话与Task执行优化设计方案.md)要求新对话和 Task 默认只记录用量，不按固定 token、工具次数或时长终止；用户明确的限制仍须遵守。该合同尚未实施，现有任务及授权继续沿用原合同。AR 项目的历史状态和验证不自动证明新目标，实施前需补齐迁移及对应任务。

## 一、修改边界和现状

- **目标行为**：新合同的手动任务和定时任务在达到阶段额度前，由主 DSH Agent 根据真实进展和下一步提出续额，服务端在既定授权与保护范围内自动提高 Task 及需要时的工作项预算并继续。正常续额不逐次打断用户；额度、权限、操作审批和用户明确的硬上限是独立约束。
- **工作归属**：每次明确交办建立不可变工作链身份；用户明确关联已有工作项时，工作链同时归该工作项预算。只按会话、项目名或时间邻近不能合并独立交办。定时计划的每次有效发生创建独立运行工作链，同时按计划身份累计真实消耗并执行跨运行保护；同一发生的重放不产生新运行或新额度。
- **多工作项关联口径**：用户确认同一 Task 可以关联多个工作项；若多个工作项都设置 token 预算，该 Task 的全部可归属模型 token 分别全额计入每个绑定工作项。此规则保守防止拆链绕额度，各工作项汇总不可相加当作独立全局消耗；真实总消耗仍以原始调用账本为准。
- **复用已有事实**：模型使用复用 [model_call_ledger 与账户预留](../../server/internal/store/postgres/model_usage.go) 和 [项目费用账本](../../server/internal/app/project_budget.go)；工具复用 Task Step、操作准入和回执；活动时间复用 Hermes T27 的 lease/heartbeat 事实。新增预算身份、分配和修订不得成为第二份可独立扣费账本。
- **现有约束**：普通 Task 默认 5 万 token，活动秒和工具调用当前最高为 1,800 和 100；定时任务单次 token 当前最高 5 万，相关限制同时存在于 Go、数据库和 OpenAPI。当前账户平台模型账本遇到 unknown 用量会阻断新的相关模型预留；个人模型不按平台账号池扣减。不能把这两项现状说成已完成的工作项预算。[类型和校验](../../server/internal/domain/task/types.go) · [计划服务](../../server/internal/app/schedule_service.go)
- **新旧语义**：现有显式 Task/计划预算按原硬限合同处理；新能力须通过可识别的新预算合同表达“初始额度、自动续额和可选硬限”，不能把旧客户端或既有计划提交的硬上限静默改为可突破的估算。新客户端按用户已确认的策略启用自动续额；策略和相关能力验收完成前不得宣称已启用。
- **模型与外部工具**：工作项 token 统计按 Morde 网关实际输入/输出及供应商缓存口径归属；币种、费率和 token 不混算。外部 Codex/Claude Code 的用量和费用单列，未知不记为 0；其接入、macOS 进程隔离和离线约束由外部工具 T00/T08 负责，本清单不假设外部接入已实现。
- **既有依赖**：Hermes T27 已有活动计时完成记录；T23 明确依赖 T14 的同 Task 真实 provider 用量/过程注入对照，证据未补齐前跨阶段功能保持关闭。单独的合同、隔离夹具和不改变生产行为的准备可先做；不以本清单替代 T14 前置或把 T23/T28 提前勾选。

## 二、必须固定的接口和账本合同

下表是待实现合同；确切字段命名在 AR00 与实现同时落定。现有 HTTP 只以 [OpenAPI](../../server/openapi/portal.yaml) 为事实来源；数据库变更使用新增 goose 迁移，禁止修改已发布迁移。

| 接口或数据 | 现有 → 目标 | 所有者与调用方 |
| --- | --- | --- |
| Task 创建与预算 | 现有 TaskBudgetRequest 为三个必填字段，但 model_tokens 描述又写省略默认；新合同须明确版本、初始 token/活动秒/工具次数、自动续额策略和用户可选硬限，区分旧合同。TaskBudget/TaskUsage 返回当前已批准分配与实际用量；unknown 保持未知 | AR00、AR01、AR03、AR10；Task 创建/读取、消息路由、PC/iOS |
| 工作链和工作项预算（拟新增内部合同） | 初始创建事务绑定 owner、initiator、conversation、适用 project/work item、工作链和授权版本；后续阶段仅由受信任转换继承。查询返回已结算、在途、未知占用、初始估算、当前分配、决策预留、适用硬限与预算版本 | AR01–AR05；Task/调度创建、网关、Broker、Worker |
| 计划与发生（已有接口及数据拟扩展） | 计划保存适用的新预算策略；按 schedule、run、occurrence、版本和 owner 绑定每次运行。单次额度修订不静默改写计划模板；计划聚合和滑动保护不能因新发生、重连或重放重置 | AR01、AR04、AR10；ScheduleService、Schedule Worker、PC/iOS 计划入口 |
| 模型、工具和活动时间准入（已有内部合同拟扩展） | 同一次事务校验身份、权限、预算版本及所有适用余额，预留后派发；结果按同一操作身份结算一次。决策预留转成实际调用预留时原子转移，禁止双重占用；未知结果保守占用并对账 | AR02、AR03、AR06；模型网关、各 Broker、Task Worker 与 Store |
| 续额建议与预算修订（拟新增内部合同） | 事件绑定工作链、Task、触发序号、修订、授权、预算版本、主会话和检查点；主 Agent 输出继续/改变方法/等待/结束、依据、下一步、增额及预期结果。服务端重新核验后 CAS 写修订、原因和恢复凭据，模型不直接修改账本 | AR05–AR09；DSH 主会话、Task/Worker、Store |
| 循环和恢复（拟新增内部合同） | 相同动作及短周期交替使用工作范围、调用身份、参数指纹、环境版本、结果类别和有界证据；恢复读取原检查点及操作回执，旧修订失效，unknown 不得自动重发 | AR07、AR09；DSH、Broker、Task/Worker、活动投影 |
| 状态与用户决定（已有 Task/活动/计划接口拟扩展） | 受权用户可看到自动续额、当前进展、阻塞原因、已用/预留/未知、适用硬限及可行的继续方式；按版本投影并回读服务端事实，不展示内部摘要、密钥或原始私有推理 | AR10–AR12；GET /api/tasks/{id}、活动/事件和既有计划读取接口，PC/iOS |

**计量与并发不变量**：

1. 可用于新调用的额度必须扣除已结算、在途预留和未对账的未知占用；已预留的主 Agent 决策资源既不能被普通子任务花掉，也不能在转为真实调用时重复计入。决策调用本身计入同一工作、账户及适用项目预算。
2. Task/子 Agent/重试/阶段消耗同一工作范围。并发 Task 的工作项活动时间按各有效执行区间的并集计算，各 Task 仍分别计自己的活动秒；等待用户和外部条件不计活动时间，不能证明停止时保留未知占用。现有 T27 时间片的保守误差不能被多次恢复放大而不记录。
3. 平台账号 token、项目费用、工作项和 Task 是同时适用的不同约束。用户明确硬限不因重启、换模型、拆 Task、定时再触发或派发子 Agent 改变。个人模型和外部账号的提供方费用上限不能冒充已由平台控制。
4. 工作项可在用户确认的自动策略内随真实进展提高初始估算；实际提高由服务端受可用余额、授权、保护策略及显式硬限约束。单次建议、预留、修订和恢复均需稳定幂等身份及版本栅栏。

## 三、执行顺序与文件边界

AR00 明确合同和策略；AR01 建立身份；AR02/AR03 接通三类账本；AR04 接通计划跨运行保护；AR05 实现服务端修订。之后 AR06 预留决策资源并触发，AR07 提供循环证据，AR08 让主 Agent 判断，AR09 安全恢复。AR10 输出统一事实，AR11/AR12 分别接入 PC 和 iOS，AR13 完成组合验收与策略校准。

AR02、AR03、AR04、AR05 会修改相邻 Store 事务或迁移，按上述顺序串行；AR06–AR09 会触及同一 Worker/DSH/Task 状态，按依赖串行。AR11 的 PC 代码与 AR12 的 iOS 代码可在 AR10 合同稳定后并行，由 AR13 统一验收。任何实现任务涉及 HTTP、状态机、迁移或跨层接口时，同一变更同步 OpenAPI/迁移、实现、调用方、测试与本清单。

## 四、可执行任务

- [x] **AR00（已完成）固定预算、策略和兼容合同**
  - 修改：相关设计和本清单的问题记录；核对 [Task 类型](../../server/internal/domain/task/types.go)、[Task 创建](../../server/internal/app/task_service.go)、[计划服务](../../server/internal/app/schedule_service.go) 与 [OpenAPI](../../server/openapi/portal.yaml)。本任务先定合同，不接通执行。
  - 实现：区分 Task 初始分配、工作项初始估算、当前已批准分配、用户硬限、账户/项目限制和决策预留；冻结 token、费用、活动时间、工具调用及外部执行者的归属。明确新客户端新合同允许手动和计划任务自动续额；旧请求与旧计划继续原硬限。明确缺省值、全部省略和部分字段省略的处理，以及策略版本、计划停用/授权撤销、用户取消与期限对续额的影响。
  - 验收：用合同样例覆盖新旧客户端、新旧计划、独立交办与显式工作项、多次定时发生、用户硬限、BYOK、外部工具费用未知及全部/部分预算省略。各数值上下限可落在 Go、SQL 和 OpenAPI，冲突有所属任务，不把初始估算描述为用户硬限。

- [x] **AR01（已完成，依赖 AR00）建立工作链与预算作用域**
  - 修改：[Task 创建](../../server/internal/app/task_service.go)、[Task Store](../../server/internal/store/postgres/task_execution.go)、[计划发生创建](../../server/internal/store/postgres/schedule.go)、领域类型及新增迁移；不在此任务引入模型扣费新账本。
  - 实现：初始 Task 与不可变工作链身份及预算策略版本同事务创建；显式关联工作项时绑定其 owner/project 权限。可信阶段继承原身份；定时发生以 schedule、run、occurrence 和版本建立单次链路并绑定计划聚合身份。历史 Task/计划标记原合同，不按会话、时间或名称回填归并。明确并校验取消、授权版本和用户更新时的作用域。
  - 验收：隔离 PostgreSQL 中覆盖独立会话 Task、同工作项明确关联、跨用户/项目拒绝、同一发生重放、不同发生隔离、事务中途崩溃和历史记录读取；无重复身份或未关联的新 Task。迁移和新旧 Worker 兼容/禁混跑条件形成可操作的发布记录。

- [x] **AR02（已完成，依赖 AR01）接入模型 token、费用与工作链总账**
  - 修改：[模型网关](../../server/internal/app/model_gateway.go)、[模型用量 Store](../../server/internal/store/postgres/model_usage.go)、[项目预算](../../server/internal/app/project_budget.go)、[Task 费用投影](../../server/internal/store/postgres/task_billing.go) 及必要新增迁移。
  - 实现：在现有账本上关联工作链/工作项，统一检查已结算、prepared、dispatched、unknown 与适用账户/项目占用；先审计当前 owner、账户、Task、项目等锁顺序，再确定所有入口统一锁顺序。明确主/子 Agent、Task 压缩、可证明归属的 review、最终交付与恢复调用；不能可靠归属的路由/摘要单列。复用每个真实调用的唯一身份结算，不同时把控制预留与真实调用重复计算；保留未知和超额对账，实际提供方超出预留不能被当成 0 或被账本截断。不新增脱离模型能力的统一单次输出业务上限；仍遵守供应商请求协议、模型输出能力、上下文窗口和可用额度。
  - 验收：两条并行 Task 和多个子 Agent 竞争剩余额度时无双领；覆盖个人模型、平台模型、项目费率、已知/未知/超额、review/交付/压缩、取消后迟到结果、同一调用重放及 owner/project 隔离。核实供应商输入预留误差和实际结算分别可见，不以预估承诺零超额。
  - 当前进度：新增 `00318_project_work_item_model_budgets.sql` 和工作项预算锁/聚合逻辑，在模型原始账本上按显式绑定的 Task 聚合已结算、prepared/dispatched、rejected 和 unknown；对已配置工作项预算的 Task、review、最终交付调用，在真实调用预留时串行检查，未知用量失败关闭。共享项目下绑定表 `owner_id` 是 Task 所有者，而模型账本归属实际发起人；独立审阅发现的漏算漏洞已改为经 `tasks.initiator_id` 关联，并补了两个不同发起人、两条 Task 共用同一工作项的并发争额测试。每个 Task 的全部模型用量按用户确认分别全额计入它所关联的每个预算工作项；真实总消耗仍只按原始账本计算一次。v1 Task 用量和 Task 账单纳入可归属的 review/最终交付；v0 旧合同只把 `task` 来源计入 Task 用量及账单。自适应模型预留会根据可用工作项额度裁定输出空间，未增加固定单次输出业务上限。迁移不回填既有工作项，且有数据时拒绝 Down。
  - 来源边界：DSH 主/子 Agent 的 Task 模型调用沿用同一 Task 身份；review 与最终交付有稳定 Task 归属并已接入。现有对话压缩和路由模型调用没有稳定 Task/工作链身份，仍按原账本独立记录，不能算作工作项或宣称已纳入自动续额总额；外部 AI 工具不属于 Morde 网关 token 账本。缓存 token 属于 provider 报告的输入总量，按普通输入费率计入项目预算，可能高于 provider 缓存折扣后的实扣金额。向工作项应用预算的产品/API入口及自动预算修订属于后续 AR05/AR10，当前测试通过隔离夹具直接配置旁表，尚未启用生产自动续额。
  - 锁序审阅：平台模型调用先锁 owner 账本和账号预算；项目调用随后锁项目/成员，再锁 Task 与按排序的工作项预算行，最后锁项目预算/账本。模型实际预留与自适应准备按这一顺序；AR05 的工作项预算修订必须遵守同一顺序，并与在途预留串行。
  - 尚待完成：补齐全量调用源核对及剩余定向回归；记录预留误差与提供方实耗口径。当前没有生产代码创建/修订工作项预算行，属于 AR05 的服务端原子修订入口；AR02 完成不代表预算 API 或自动续额已开放。

- [x] **AR03（已完成，依赖 AR01，已在 AR02 后集成）接入活动时间与工具次数**
  - 修改：[Task 时间与 lease](../../server/internal/store/postgres/task_execution.go)、[工具准入](../../server/internal/store/postgres/task_agent_tool_admission.go)、[DSH 工具 Broker](../../server/internal/app/cloud_dsh_tool_broker.go)、[MCP Broker](../../server/internal/app/cloud_dsh_mcp.go)、[执行辅助](../../server/internal/app/task_execution_helpers.go)、领域校验、新增迁移及同次变更涉及的 OpenAPI 数值约束。
  - 实现：列清全部受管工具入口，按操作身份预留、实际派发、结算或记录未知；审批、已完成操作重放和有副作用的未知结果保持现有边界。以 T27 的有效 lease 区间求工作项活动时间并集，不把并行重叠时间重复算到工作项。将固定的单 Task 1,800 秒/100 次业务边界改为受控策略，更新 SQL 约束及验证；保留单段执行保护。复核用量投影截断路径：真实超额事实要从账本/对账可核实，不能因展示或恢复截断而消失。
  - 验收：并行两项各执行 10 分钟、完全重叠时工作项累计 10 分钟、各 Task 分别 10 分钟；不重叠则累计 20 分钟。覆盖排队、外部等待、lease 过期、重启、工具调用并发、审批拒绝、重放、已派发失败及未知，超过旧 30 分钟/100 次后仍受新策略控制，不漏记或重复计数。
  - 实现结果：初始 Task 请求继续限制 1,800 秒/100 次，只有受信任的服务端续额才能提高已批准分配；累计 Task 存储边界为 31,536,000 秒和 1,000,000 次，作为一年单 Task 与调用数的运行保护上限，不代表用户授权或自动续额额度。单次 DSH attempt 仍最多执行 1,800 秒。新增 `00319_task_active_time_intervals.sql`，按 lease/attempt 身份保存活动区间并回填迁移时在跑的 Task；所有已枚举的 lease/attempt 清理与撤销事务显式关闭区间，不使用数据库 trigger。工作项活动时间查询以绑定时间裁切 Task 区间并求区间并集。新增 `00320_task_tool_call_usage.sql`，在 DSH 工具准入事务内按幂等操作身份预留次数，在进入 Broker Execute/Reconcile 前记录派发，结果结算、明确未派发和未知分别落账；只保存请求摘要与范围标识，不重复存储调用内容。确认未派发的 guard/取消/审批等待会释放占用；unknown 只有 Broker 给出未派发证明后才能释放。工具账本与既有 Task usage 投影按每 Task 的较大值合并，且把绑定时适用的工作项范围固定在调用记录。新增 `00321_task_budget_execution_safety_limits.sql` 扩大服务端续额后的存储校验边界；migration Down 在存在区间、工具事实或超限分配时拒绝丢失性回滚。移除 `boundedTaskUsage` 对实际活动秒、工具次数和 token 的裁切，并允许服务端提交真实超额进展；准入预算仍控制后续工作。AR03 未向生产开放。
  - AR03 定向验证：在本地隔离 PostgreSQL 17 上运行 `CH_TEST_DATABASE_URL='postgres://morde@127.0.0.1:61911/postgres?sslmode=disable' go test ./internal/store/postgres -run 'Test(PostgresTaskActiveInterval|PostgresTaskActiveTimeCommitPreservesUsageBeyondCurrentAllocation|TaskAgentToolCallUsage|AdmitAgentToolCallLinearizesWithConversationSteer|TaskBudgetExecutionSafetyLimitsMigrationAndRollbackGuard)' -count=1`，通过。覆盖区间重叠 10 分钟只计 10 分钟、串行区间计 20 分钟、每 Task 独立用时、lease 到期与重放、暂停和 Down 回滚保护；工具调用并发额度、同键重放/参数冲突、释放/重预留、Broker 确认 unknown 未派发、终态幂等及工作项全额归属；累计存储边界迁移和回滚门禁。`go test ./internal/app -run 'TestTaskUsageForCommitPreservesMeasuredOverage|TestTaskAttemptActiveSecondsRetainsSingleAttemptCap' -count=1`、`go test ./internal/worker -run 'TestCloudDSHWorkspaceRangeRepeatRuntimeAdmission|TestCloudDSHWorkspaceRangeRepeatRecoveryRebuildsGuardFromOriginalCheckpoint|TestCloudDSHToolCallFrameAcceptsOnlyValidOptionalTaskTurnIdentity' -count=1` 及完整 `go test ./internal/app -count=1` 均通过。Go linker 提示测试产物按 macOS 27.0 构建、当前链接目标为 26.5，不影响本次结果。没有真实 provider、生产环境或客户端验收。

- [x] **AR04（已完成，依赖 AR01–AR03）覆盖定时任务和跨运行保护**
  - 修改：[计划服务](../../server/internal/app/schedule_service.go)、[计划 Store](../../server/internal/store/postgres/schedule.go)、[计划 Worker](../../server/internal/worker/schedule_worker.go)、计划领域类型和新增迁移；若计划合同变化，在同一变更同步 OpenAPI 和调用方，AR10 负责统一可见状态投影。
  - 实现：计划与每个 occurrence 持久保存预算合同及滑动窗口保护快照；发生准入在 occurrence 事务中锁计划与相关 Task，聚合模型账本、工具调用账本和活动区间。按真实窗口消耗与活动 Task 剩余分配共同检查保护上限；prepared/dispatched/reserved 继续占用，unknown 或缺失的 token 投影失败关闭。超限或未知写入 `budget_protection` skip reason，不创建 Task，不无界补跑；历史计划继续固定预算。计划停用或一次性计划完成后，只要具体 Task 仍活动且用户选择继续，该 Task 的预算检查仍可使用原保护快照。
  - 边界：AR04 建立计划/发生策略快照、v1 Task scope 和跨运行保护；Task 的实际预算 CAS 修订由 AR05 实现。计划自动续额 API 在 AR13 校准前仍被服务层拒绝；本项以隔离数据库中的内部 v1 合同验证保护，不代表已经开放用户创建或自动续额。
  - 验收：多次运行累计消耗不因新 occurrence 归零；同发生并发、重复提交、窗口耗尽与恢复、已知在途、unknown、NULL token 投影、legacy 计划、一次性计划完成和“停用但当前运行继续”均通过隔离 PostgreSQL 集成验证。计划保护事务由 Store 实现，`schedule_worker.go` 无需改动；OpenAPI/TS 增加保护阻止原因枚举。
  - AR04 定向验证：`CH_TEST_DATABASE_URL='postgres://morde@127.0.0.1:61911/postgres?sslmode=disable' go test ./internal/store/postgres -run 'Test(PostgresScheduleBudgetProtection|PostgresSchedule|PostgresLegacySchedule|PostgresScheduled|PostgresHostlessSchedule|PostgresGoalFollowupSchedule|RepeatedScheduleOccurrences)' -count=1`，通过；覆盖 3 个保护集成用例、legacy 兼容、现有 schedule 回归及本次补充的 completed/disabled 当前 Task 续额边界。`go test ./internal/domain/schedule ./internal/app ./internal/api -run 'Test(BudgetProtection|Schedule)' -count=1` 通过。`gofmt -d` 和本项文件 `git diff --check` 通过。Down guard 实际拒绝包含保护事实的回滚。Go linker 提示 macOS 27.0 编译对象链接到 26.5，不影响通过。没有运行全仓 make lint/test/generate、生产部署或客户端验收。

- [x] **AR05（已完成，依赖 AR02–AR04）实现服务端预算修订和授权校验**
  - 修改：现有 Task/预算应用服务、PostgreSQL Store、预算策略配置及新增迁移；复用账户和项目账本。
  - 实现：接受主 Agent 的结构化建议，但由服务端独立核验 owner、工作链、Task、预算版本、Task 修订、授权、在途/未知、计划策略和账户/项目可用余额。允许时在同一事务 CAS 更新当前 Task 分配及必要的工作项估算，记录原值、增量、新值、原因和幂等身份；禁止模型或子 Agent 直接改账本。增量以可验证的下一步骤最低需要及最近实际消耗为输入，留出可配置余量，再受单次增额策略、可用余额和显式硬限共同约束；估算缺失时只能按配置进行有限探索，不能编造精确需求。若允许增量不足以开始计划中的下一步，先要求重新拆解或说明阻塞，不反复写入无法执行的无效小额修订。
  - 验收：真实进展下 Task 与工作项可多次自动提高；用户/项目硬限、账户不足、撤权、停止、旧修订、预算版本变化和不适用计划被拒绝。并发相同建议只应用一次，不同建议以当前版本重新计算；事务中途故障既不丢修订，也不凭空释放在途占用。
  - 子任务状态：
    - [x] 完成三维纯策略计算、有限探索、余量及原子 `needs_replan` 逻辑；服务层验证主会话栅栏、证据引用和工作项单独续额结果。
    - [x] 完成 PostgreSQL 修订事务、预算版本 CAS、账本聚合、权限复核和迁移 `00323`。
    - [x] 完成幂等、拒绝无副作用、账户/项目容量、共享工作项、多项目和并发隔离 PostgreSQL 集成验收。
  - 实现结果：修订策略只由服务端配置；Task 与每个显式绑定工作项在同一事务内原子 CAS，使用 current/used/reserved/recent 账本及已核验 checkpoint/证据计算下一步；同一 owner 下按模型账本、账户、排序项目、计划及其 Task、目标 Task 与排序工作项锁定。主 Agent 建议经 `checkTaskModelFence` 复核授权、Host/Workspace、lease、会话、修订和 checkpoint 后才应用；幂等重放仍重新核验授权。支持同一 Task 多项目快照、多个 Task 共享工作项的溢出安全累计和只增加工作项额度；未知/在途占用计入或失败关闭。迁移记录可审计的预算版本、分维用量/增量/硬限快照、项目余额快照和证据摘要，Down 在已有修订事实时拒绝删除。
  - 定向验证通过：`cd server && go test ./internal/app -run 'Test(PlanTaskBudgetRevision|TaskBudgetRevisionService)' -count=1`；`CH_TEST_DATABASE_URL='postgres://morde@127.0.0.1:61911/postgres?sslmode=disable' go test ./internal/store/postgres -run '^TestPostgresTaskBudgetRevision' -count=1 -v`（9 个 AR05 集成测试函数通过，含 exhausted account/project、拒绝无副作用、幂等/冲突、撤权/lease/checkpoint、共享工作项超 Task 上限、work-item-only、并发 CAS、多项目快照及 evidence digest）。`gofmt -d` 与本项文件 `git diff --check` 通过；Go linker 有 macOS 27.0 对 26.5 的目标版本提示，不影响测试通过。
  - 复核限制：没有单独新增 Host/Workspace 撤权集成用例，依赖同一 `checkTaskModelFence` 完整栅栏；定时 Task 续额路径由代码复核，并复用 AR04 的计划保护集成覆盖，未增加单独的 AR05 定时续额用例。项目余额快照只确认 unknown/耗尽/无可用余额，不按“总 token 数”估算本步骤费用，因为缺少模型路由与输入/输出拆分；真实模型派发仍由项目账本按精确费率预留并阻止超额，不会超支。AR13 校准时应决定是否把保守的下一步项目费用估算加入结构化建议合同。

- [ ] **AR06（进行中，依赖 AR05）预留主 Agent 决策资源并触发续额**
  - 修改：Task/预算准入、[DSH 执行器](../../server/internal/worker/cloud_dsh_executor.go)、模型网关和各受管工具入口；沿用原 Task 与工作链。
  - 实现：创建工作时在适用额度内为主 Agent 预留 token、活动时间和必要只读工具次数，普通子任务不能使用；工作调用与决策调用都受账户/项目和明确硬限约束。接近执行分配、或下一次模型/工具请求不适合剩余额度时发出幂等触发；事件绑定触发序号、工作链、任务修订、授权及检查点。预留用尽、模型服务不可用或无法建立有效检查点时，用已存事实进入可解释的等待/部分交付，不绕过网关。
  - 验收：分别耗尽 token、活动秒、工具次数，主 Agent 仍能使用已预留资源判断；普通子 Agent 不能伪造决策资格或透支预留。测试多子任务同时触发、判断资源不足、请求尚未发出、进程中断与重复事件；预留转调用只扣一次且不会以反复触发无限消耗控制额度。
  - 合同边界：决策预留是当时 Task 分配中的专用份额，不是新增额度或第二份可扣费账本；实际模型调用仍只经现有网关/账户/项目/工作项账本预留与结算。活动秒继续使用同一 Task 活动区间和工作项区间并集，不另加时长或重复计时；到达普通执行边界时先停止/收敛子任务，再由根 DSH 使用剩余份额。决策触发按 Task 预算版本去重；只有 AR05 成功增加预算、预算版本推进后，才允许下一轮触发。
  - 子任务状态：
    - [ ] 决策预留与触发的应用合同、迁移快照及持久幂等 Store 状态。
    - [ ] 现有模型/工具/活动准入识别普通份额边界；根会话持有决策资格，子会话无法声明或继承。
    - [ ] DSH 以同一根会话和已持久检查点接收触发；账户/项目/未知/权限失败时安全停等，不生成第二套 Agent 循环。
    - [ ] 分维度耗尽、并发 child、重复触发、dispatch unknown/no-dispatch 和恢复集成验收。

- [ ] **AR07（未开始，依赖 AR01，须与 AR06 顺序集成）识别重复动作和无进展**
  - 修改：先复核 [DSH 重复提醒](../../runtime/morde-cloud-runtime/src/engine.mjs)、[文件区间守卫](../../server/internal/app/cloud_dsh_workspace_range_repeat.go) 和 [网页研究守卫](../../server/internal/worker/cloud_dsh_web_research_guard.go)；在现有 Broker/Task 事实中补有界、受权的循环证据，不引入第二套 Agent Runtime。
  - 实现：按工作范围/子任务、工具、规范化参数、环境/文件版本、结果类别和失败类型识别精确重复及 A→B→A→B 的反复交替；只存必要摘要/指纹及引用，不复制私有原文或凭证。区分修改文件后的重新测试、可证明的合法轮询、长时间构建、退避后重试和获得新证据的失败；疑似停滞提供受限新假设探索，明确重复可阻断对应动作，不误停无关工作。提醒/阻断阈值可配置并经 AR13 校准，3 次提醒、5 次阻断仅可作为候选测试值。
  - 验收：覆盖连续重复、交替循环、跨恢复重复、参数或环境变化、结果变化、受权读取和跨用户隔离；明确重复被阻断，合法重复与其他独立工作继续。断言未实际派发的拒绝不被当作一次真实工具调用，副作用未知不因重试而再次执行。

- [ ] **AR08（未开始，依赖 AR06、AR07）接入主 Agent 的进展判断**
  - 修改：现有 Task/Worker、[DSH 主会话](../../runtime/morde-cloud-runtime/src/engine.mjs)、子 Agent 结果回收及必要的只读工具适配；不新增 Agent 循环。
  - 实现：向同一主 DSH 会话提供有界事实：用户目标、当前修订、已完成产物及可核验证据、失败中新发现、待完成项、最近消耗、循环提示及未知状态。返回继续、改变方法、等待或结束；继续时必须给下一具体步骤、可验证结果及 token/活动秒/工具次数建议，证据带来源和版本。子 Agent 触及额度先向主 Agent 汇总；主 Agent 不能仅凭自身断言把虚假进展当成已核验事实。
  - 验收：合成模型覆盖有实质进展、失败但产生新证据、需要有限新探索、重复失败、目标已完成、证据缺失和不合法/越界建议；服务端拒绝无依据或过期建议。验证主/子身份不能互换，正常续额不弹用户审批，原 Task 和原会话仍为唯一交付锚点。

- [ ] **AR09（未开始，依赖 AR05–AR08）实现检查点恢复与并发栅栏**
  - 修改：现有 Task Worker、[检查点处理](../../server/internal/worker/cloud_dsh_checkpoint_history.go)、操作准入/回执及必要持久状态；预算修订事实由 AR05 写入。
  - 实现：预算修订、可恢复续跑意图及幂等身份在同一事务持久化；调度动作在事务后执行。恢复时重读当前目标、Task/授权/预算/lease 版本、计划状态、DSH 会话、检查点及操作账本；同一检查点只由有效 Worker 接管。完成回执可复用，已派发或结果未知的操作先对账，不能换身份重做；用户停止、修改目标、撤权和计划停用使旧建议及唤醒失效。
  - 验收：在建议前、修订提交前后、唤醒前后和模型/工具派发前后注入崩溃；覆盖重复唤醒、两个 Worker、旧 lease、旧修订迟到、用户停止及不可确认副作用。每次增额、模型结算和工具副作用最多生效一次；未确认时真实显示未知而非完成。

- [ ] **AR10（未开始，依赖 AR05、AR09）投影预算和计划的用户可见状态**
  - 修改：[OpenAPI](../../server/openapi/portal.yaml)、Task/活动/事件及计划读取 API、对应应用服务和调用方类型；优先扩展现有接口，仅在现有接口不能表达时设计新增接口。
  - 实现：返回当前已用、在途/未知、阶段分配、适用硬限、自动续额是否生效、计划跨运行保护及可理解的状态/原因；说明本次自动续额和剩余工作，不把内部 ID、提示词、模型私有推理或原始日志暴露给普通用户。权限、旧合同、分页及重连均基于同一已提交事实；未知和不支持保持不同状态。
  - 验收：HTTP 及隔离数据库测试覆盖正常续额、停滞、账户不足、明确硬限、计划保护、授权撤销、旧客户端、跨用户/项目、过期游标及未知用量。投影不得冒充已续跑或隐藏部分失败。

- [ ] **AR11（未开始，依赖 AR10）接入实际 PC 会话与计划入口**
  - 修改：PC 内嵌界面 [Assistant.tsx](../../web/portal/src/routes/Assistant.tsx)、[GoalsAndSchedules.tsx](../../web/portal/src/routes/GoalsAndSchedules.tsx)、相关 API 类型和客户端测试；遵循项目统一 UI 规范。
  - 实现：在原会话呈现自动续额后的实际进展、需要决定的阻塞、已用额度与工作项状态；计划创建/查看能区分单次初始额度、自动续额和可选硬限。正常自动续额不弹逐次确认；仅展示适用账户与可获得的费用信息。与服务端同一策略，不在客户端绕过准入或伪造成功。
  - 验收：用 make pc 启动实际 morde-pc，在客户端内完成手动和计划任务的发起、自动续额、查看、暂停/停止、余额不足及断开重连；核对状态与服务端账本一致、原会话仍可打开成果。当前工作树缺少约定的 UI 规范文件，实施前确认其项目内位置；不得以构建、浏览器或独立 Web 替代 PC 实测。

- [ ] **AR12（未开始，依赖 AR10）接入 iOS 同一任务与计划状态**
  - 修改：[iOS Morde](../../clients/nanoMuse/android/src/ios/Morde/)、[任务视图](../../clients/nanoMuse/android/src/ios/NanoMuse/MIFTaskViews.swift)、[计划视图](../../clients/nanoMuse/android/src/ios/NanoMuse/NanoMuseScheduler.swift) 及对应原生测试。
  - 实现：消费 AR10 的同一受权状态和新预算合同，展示自动续额、实际进展、阻塞及计划策略；复用现有任务/计划控制，不能让 iOS 使用不同预算事实。
  - 验收：真实 iOS 客户端或原生模拟器以同一测试账号接续 PC 创建的会话和计划，核对续额、阻塞、停止、重连及旧合同展示；模拟器、真实 provider 和真实跨端覆盖范围分别记录。

- [ ] **AR13（未开始，依赖 AR00–AR12；T14 前置满足后开放完整跨阶段验收）完成组合验收与策略校准**
  - 修改：本清单验证记录及现有隔离数据库、Worker/Runtime、PC/iOS 验收夹具；不为通过测试增加生产特判。
  - 验收：① 使用模拟账本让初始额度低于 1 亿的工作项经过多次真实逻辑的自动续额后累计超过 1 亿，并超过旧 30 分钟/100 次；记录每次证据、预算版本、三个维度用量和决策开销，不实际消耗 1 亿 token。② 同时验证并行子 Agent、多个工作链、多个定时发生、账户/项目/用户硬限、未知结果、循环、崩溃恢复、停止与独立任务隔离。③ 用授权隔离环境和不含项目/真实用户材料的输入执行代表性真实模型任务，记录模型、版本、已用 token/费用和可核验证据，再用实际 PC 与 iOS 验证同一会话/计划。④ 对照有进展、失败有新证据、死循环、合法轮询/长构建、不同复杂度及定时运行样例，测量续额次数、耗费、延迟、误停和漏停，以此确定初始额度、预留、单次增量、触发比例及消耗速率策略；在策略和保护未验收前不启用生产自动续额。
  - 必需检查：按 [server 开发约定](../../server/AGENTS.md) 执行 make lint、make test race cover、make generate，并设置隔离 CH_TEST_DATABASE_URL 执行 make it；按实际修改运行 Runtime/PC/iOS 的定向测试与真实客户端验收。标明 provider 和隔离环境限制，不把模拟结果、单元测试或图表解析称为端到端通过。

## 五、问题与验证记录

- **AR00 已完成**：固定新策略版本 `morde.auto_renew.v1`；无版本仍为旧固定预算。初始阶段默认暂沿用 1,800 秒/100 次/50,000 个 Morde 网关 token，完整预算省略可用服务器版本化默认，部分省略拒绝。Task/项目工作项/计划分别有独立硬限和聚合范围；项目工作项只认显式授权绑定；计划每次 occurrence 独立但整条计划另有跨运行保护。硬限、账户/项目余额、服务端保护和操作权限均须满足。AR13 前定时自动续额不允许在没有实测校准的计划级速率保护时启用。策略仅作为合同版本，不表示现已开放生产续额。[修复方案 AR00 合同](Morde任务资源限制现状与长任务修复方案.md#25-ar00-已冻结的预算合同)
- **AR00 验证**：对照 Task/Schedule 请求必填和默认描述、Go budget 校验、Task 与计划表约束、计划 occurrence 唯一键与既有项目工作项绑定事务；确认老记录/请求无新版本时沿用固定预算，新版完整省略使用存档默认、部分省略拒绝。未修改生产代码、未运行服务端测试，下一项 AR01 将持久化新旧合同和作用域身份。
- **AR01 实现**：新增迁移 `00316_task_budget_scopes.sql` 和 Store 辅助逻辑。每个 Task 有独立、不可变的 `task:<task_id>` 工作链、固定合同版本和创建时预算快照；Task 插入时同事务写入。计划 Task 在 occurrence/run/task 同一事务内绑定 schedule、run 和计划版本；schedule run 后续解除 Task 关联时仍保留原 occurrence 归属。项目工作项的已授权链接作为独立、不可删除绑定留痕，并保存绑定时活动/工具/token 基线；自动续额合同 Task 必须在首次执行前绑定，拒绝已运行或存在未知/在途调用的绑定。已有 Task/计划运行回填为固定合同，不依据会话或时间归并。
- **AR01 验证**：使用临时 PostgreSQL 17 容器和隔离数据库实跑 `TestTaskBudgetScopeMigrationBackfillsExistingTasksAsFixedContract`、`TestTaskBudgetScopeIdentityRollsBackWithTaskTransaction`、`TestRepeatedScheduleOccurrencesHaveSeparateBudgetScopes`、`TestProjectWorkItemStoreEnforcesTaskInitiatorAndCheckpoint`、`TestPostgresScheduleOccurrenceAtomicallyCreatesTaskGraphAndDeduplicatesConcurrentPolls` 及 `TestPostgresConversationConcurrentTasksAndRevisionReceipts`，通过；覆盖旧数据回填、迁移 Down/Up、写入事务回滚、重复发生去重、不同发生隔离、跨权限项目链接拒绝及独立 Task 身份。容器已停止。Go 链接器提示测试产物按 macOS 27 构建而当前链接目标为 26.5，不影响通过结果。
- **AR01 发布兼容**：迁移仅新增旁表及 schedule_runs 组合唯一键；旧二进制忽略旁表时仍按固定预算运行。旧 Worker 在迁移后仍可能创建没有旁表行的旧 Task，因此新旧版本混跑期间必须关闭 `morde.auto_renew.v1`；全部 API/Worker 升级后先核对/补齐缺失的固定合同记录，再允许启用新合同。回滚应用版本时保留迁移并关闭新策略，不对有数据的生产库执行 Down。当前版本尚无生产开关或自动续额入口，不能据此启用功能。

- **既有合同冲突**：现有 TaskBudgetRequest 的必填和默认描述不一致，且 token 说明覆盖整个 Task；新外部工具口径和自动续额必须版本化，由 AR00/AR10 统一，不静默改变已承诺的旧合同。
- **计划跨运行计量缺口**：现有计划发生事务为每个发生创建新的 Task/会话；单次 Task 预算不能防止整条计划长期重复消耗。AR04 负责按计划聚合实际事实并控制异常速率，不能靠每次重新分配隐藏用量。
- **DSH 插件适配**：本地上游 goal-round-driver 支持目标轮次推进，但不负责 Morde 的 token/费用自动续额；当前 Runtime 未直接接入该插件。第三方预算插件的许可证与版本不适合直接采用。AR08 开工前仍须核对当前锁定版本和上游可用插件；不兼容时记录原因并复用现有 DSH 会话与服务端能力。
- **保护阈值与估算**：用户已确认 Task/工作项自动续额及手动/计划范围；初始额度、预留比例、增额粒度和计划消耗速率的具体数值未由用户指定，也没有代表性实测。AR13 负责对照校准；示例数字和候选阈值不能直接当生产默认。
- **AR02 验证（本地完成）**：使用隔离 PostgreSQL 17 容器（`127.0.0.1:61911`），未连接生产服务器、未调用真实 provider。编译检查 `go test ./internal/store/postgres -run '^$' -count=1` 通过；完整 AR02 定向回归集通过，覆盖平台模型/BYOK、账户/项目账本、prepared/unknown/超额/迟到结算/恢复、review/终端交付、Task v0/v1、跨 initiator/Task 工作项并发预留、动态输出预留上限、迁移无回填/回滚保护和 schedule run 解绑。包括 `TestTaskWorkItemModelBudgetSerializesDifferentInitiators`、`TestTaskModelV1IncludesAttributedReviewUsageAndKeepsLegacyScope`、`TestPostgresLegacyTaskBudgetExcludesTerminalDeliveryTokensAndBilling`、`TestPostgresProjectTaskModelReservationUsesPersistedScopeAndInitiator`、`TestPostgresHostlessScheduledTaskAuthorizationIsScopeAndRunBound`、`TestPostgresConcurrentTaskBudgetPreparationsShareAccountAndProjectLimits`、`TestPostgresTerminalDeliveryModelProjectSettlementAndReplyRecovery`、`TestPostgresProjectModelReservationsAndSettlementsUseBothLedgers`、`TestPostgresReviewModelUsageIsIndependentFromTaskExecutionBudget`、`TestProjectWorkItemModelBudgetMigrationDoesNotBackfillAndProtectsRollback`，以及同一命令中的其余聚合、unknown、超额、恢复和隔离用例，均通过。首次 `go test ./internal/store/postgres -count=1` 全包运行在默认 10 分钟后超时，不能称完整服务端套件通过；首轮发现的旧合同账单期望值和 schedule run 解绑外键已修正，并在上述定向测试覆盖。Go linker 提示产物按 macOS 27.0 构建、当前链接目标 26.5。没有真实 provider、PC/iOS 或生产启用验收。
- **来源和验证**：AR00–AR05 的合同、作用域与定向验证记录见上；AR06–AR13 按依赖顺序实施。按每个任务记录候选版本、命令、测试结果、真实 provider/客户端环境和未覆盖项。
- **文档检查**：AR00–AR13 编号和修改/验收边界检查通过，本清单 41 个本地链接有效；关联方案的两张 Mermaid 图解析通过，已跟踪设计/TODO 的 git diff --check 通过。以上仅验证文档，不代表功能或客户端验收。
