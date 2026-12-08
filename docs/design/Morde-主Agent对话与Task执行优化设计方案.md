# Morde 主 Agent 对话与 Task 执行优化设计

> 设计提案，2026-12-08。本文描述目标和实施边界，不代表已实现、部署或验收。基于本地 `release@9c7157e2a` 及工作树现状；工作树含未提交改动。与现有实现不一致处以代码为现状，以本文为待实施目标。实施前需同步修订 [Hermes 最终设计](Morde-Hermes消息处理与长任务能力优化最终设计方案.md)、[实施 TODO](Morde-Hermes对话与复杂任务优化实施任务todo清单文档.md)及相关验证记录。

## 1. 目标与现状

用户发送消息后，由同一个逻辑主 Agent 理解上下文、选择工具并决定是否建立 Task，结果回到原会话。每个对话回合和 Task 都有基于实际结果的结束或等待机制；消息不能因分类失败而无声消失。

当前 Morde 已有持久消息、模型路由、Task 状态机、任务修订、计划依赖、DSH 子会话、检查点、预算、工具代理和终态回告。普通问答可不建 Task；公开搜索与网页读取**目前**被路由为 Task，这是本方案要改变的现状。当前创建 Task 的默认预算也包含活动时间、工具调用与 token 上限；移除这些默认终止条件需要代码和数据迁移，尚未实现。计划的 `depends_on` 已校验无环，步骤与子会话也有绑定。[当前路由](../../server/internal/app/conversation_route_decision.go) · [Task 与预算](../../server/internal/domain/task/types.go) · [计划](../../server/internal/domain/task/plan.go) · [子会话](../../server/internal/app/agent_sessions.go)

11 月 28 日的一条记录显示，首个模型请求因预算预留被拒，其失败类别被过滤为 `unknown`；另一个新闻截图进入了结果无法确认的安全等待，但未关联具体 Task。它们不足以证明六次请求的共同根因都是意图分类。未知已派发操作仍须对账，不能为避免等待而直接重放。[预算与分类记录](Morde_实时对话与Agent接管_设计方案.md#2026-11-28-pc-复现重复失败说明与任务回复延迟) · [未知结果记录](../验证记录/Morde_Harness_最终流程测试用例.md#task-unknown-result-conversation-reply-2026-11-28)

## 2. 对话与 Task 的关系

| 对象 | 职责 |
|---|---|
| 会话 / 消息 | 保存用户与 Agent 的对话、上下文和原始来源。 |
| 对话回合 Turn | 一条已受理消息的一次处理，记录执行、工具调用、检查点和回复；简单回答不需要 Task。 |
| Task / 修订 | 一项需要独立跟踪的工作及当前要求、授权范围、用户明确提出的约束和验收条件。可来自消息、定时或已授权事件。 |
| 计划步骤 / DAG | Task 内的工作、依赖、产出和完成条件；父子层级与依赖边分别记录。 |
| Run / Attempt | Run 是一次 Task 执行周期；Attempt 是其中某步骤的一次尝试，可关联主 Agent 操作或子 Agent 会话。 |
| 验证与交付 | 记录哪些要求已验证，以及结果是否发布到原会话；执行结束不等于验收通过。 |

Task 使多步骤工作能持续、恢复、协调和交付；它本身不保证完成或授予工具权限。长期 Goal 可产生多个 Task，单次交办无需创建 Goal。Bot 身份、受权记忆与执行记录分开管理。

## 3. 消息直达主 Agent

```mermaid
flowchart TD
    A["PC / iOS 用户消息"] --> B["鉴权、去重、持久受理"]
    B --> C["加载授权上下文与相关任务事实"]
    C --> D["DSH 主 Agent 理解并决定下一步"]
    D -->|"普通问答"| R["主 Agent 在原会话回告"]
    D -->|"调用工具"| W["Broker 授权、记录操作并执行"]
    W --> D
    D -->|"追问 / 修改 / 停止"| U["校验目标、修订和授权"]
    U --> D
    D -->|"准备创建 Task"| Q["查看已授权的相关未结束 Task"]
    Q --> K{"主 Agent 判断"}
    K -->|"更新已有工作"| U
    K -->|"保持已有工作不变"| R
    K -->|"独立新工作"| P{"提交时候选仍有效？"}
    K -->|"关联不明确"| H["向用户澄清"]
    P -->|"需要重读"| Q
    P -->|"有效"| T["创建待接管 Task，并停止原回合为该交办新派发"]
    T --> S["保存回执和检查点，对账已派发操作"]
    S -->|"交接完成"| E["DSH 执行、按需拆分和委派"]
    E --> V["核验结果、证据和交付版本"]
    V --> R
    D -. "模型 / 工具 / 权限异常" .-> F["保留状态并在原会话回告"]
    S -. "暂时无法安全交接" .-> F
    E -. "失败 / 等待 / 结果未知" .-> F
```

1. **去掉独立意图分类调用。** 收件后进入主 Agent 的 DSH 回合，由它结合授权历史判断回复、查状态、修改任务、使用工具或创建 Task。是否创建 Task 由主 Agent 决定，不能按“是否搜索网页”等工具类别硬编码。定时或外部事件可按用户已授权的触发器配置创建 Task。
2. **工具调用与 Task 创建分开。** Turn 和 Task 调用均经 Broker 核验主体、目标、权限和审批。可能产生副作用的操作在派发前保存身份与派发记录，执行后记录回执。主 Agent 可在原回合完成工作，也可创建 Task 跟踪。工具是否只读由服务端判断。
3. **创建前先看已有工作。** 主 Agent 查看授权范围内相关的未结束 Task，包括排队、执行、等待、暂停和待接管的工作，再决定更新、保持不变或新建。用户明确指定目标时优先核对该目标，指代不清时澄清。提交时在同一执行范围内复核候选、目标修订和授权。并发导致候选或修订变化时交回主 Agent 判断。主题相似只用于查找候选。[现有同范围提交校验](../../server/internal/store/postgres/conversation_route_actions.go#L1097)
4. **支持并发对话。** 同一会话保持一个逻辑主 Agent，但独立 Task 可并行；追问绑定明确的目标 Task 和修订。任务中途更改验收、目标或权限时形成新修订；旧执行的事实保留，旧结果不能覆盖新修订。用户关闭客户端不取消已受理工作；停止指定 Task 后阻止其新派发，已派发操作继续对账，不影响其他 Task。

主 Agent 可结合是否需要独立跟踪、跨回合恢复、等待外部条件、多人协作或分步骤验收来决定是否创建 Task；这些是辅助判断的信号，不是服务端强制分类规则。同类搜索或操作在不同上下文中可以做出不同决定，决定后仍须遵循相同的权限与恢复边界。

**创建后的交接。** 创建事务记录来源消息、初始修订、授权和交接身份，同时停止原回合及其子 Agent 为该交办取得新派发资格，同批调用也适用。原回合保存回执和检查点，按原身份对账已获派发资格的操作。Task 在 `queued` 中等待交接，确认可安全接续或转换检查点后才可领取。重试按原调用身份恢复，未确认时保留待接管状态并回告。

实现上，Turn 是处理合同，不预设新增独立表：优先扩展现有消息受理记录，避免两份状态权威。现有 Broker 以 Task 为执行主体；需为 Turn 增加经服务端校验的执行主体、租约和操作账本围栏，才能安全提供无 Task 工具及子 Agent 调用。尚未支持 Turn 的能力应向主 Agent 返回明确的不可用原因，不能绕过授权、静默建 Task 或假装执行。[消息受理](../../server/internal/app/conversation_message_routing.go) · [工具代理](../../server/internal/app/cloud_dsh_tool_broker.go)

## 4. Task 的创建、执行与恢复

### 创建与分解

- **合同：**保存来源消息或事件、目标、交付物、可核验的完成条件、资源与允许动作、用户明确提出的约束及当前修订。缺少必要目标或权限时先询问；不把模型推测当作用户授权。外部事件内容视为不可信数据，工具和资源范围只能严格收窄已有授权。
- **计划：**主 Agent 按需生成步骤和依赖；服务端验证节点身份、引用、无环及用户明确提出的约束。依赖已满足的步骤可启动；动态调整生成新计划修订，保留已执行事实。
- **并发写入：**按用户要求，不同 Task 之间、Task 与普通对话回合之间、不同普通回合之间，不新增共享资源冲突检测、排队或隔离；同时修改同一资源时允许写入覆盖已有内容。同一 Task 内主、子 Agent 的现有 OM02 资源排队继续沿用，本条不改变用户、资源授权、审批和操作记录；PC 文件夹同步与文件恢复仍遵循各自已确认的冲突合同。[同一 Task 内现有规则](Morde-OpenMausBot能力移植与优化设计方案.md#7-子-agent-协作)
- **委派：**复用 DSH 子会话，为每个被委派的子任务明确实际执行者、输入、预期产物、完成条件和工具子集。子 Agent 在授权范围内自主处理与修复，完成或无法继续时向主 Agent 回报；主 Agent 核对真实结果后决定下一步。简单 Task 可由主 Agent 直接完成。

### Task + DAG 的数据合同

| 对象 | 关键字段与关系 | 存储设计 |
|---|---|---|
| Task | `id`、`owner`、`initiator`、`conversation_id`、`bot_id`、`source`、`status` | 复用 `tasks`；`bot_id` 是拟新增关联，来源和授权继续使用已有绑定。 |
| Task 修订 | `task_id`、`revision`、目标、交付物、完成条件、授权版本、用户明确的约束 | 复用现有修订、Harness 绑定和要求清单；新要求产生新修订。 |
| 计划版本 | `task_id`、`task_revision`、`plan_revision`、`goal`、`steps[]` | 复用 `task.plan` 事件作为计划事实，旧版本保留；计划不授予权限。 |
| 步骤与依赖 | `step_id`、描述、`depends_on[]`、输入/产出、完成条件、执行方式 | 复用 `PlanStep`；边表示依赖，不用父子关系代替。`step_id` 在同一计划版本内唯一。 |
| Run | `task_id`、Task 修订、Agent 实例和 generation、租约 | 复用 `task_agent_instances` 与租约；一次 Run 可包含多个步骤尝试。 |
| Step Attempt | `attempt_id`、计划版本、`step_id`、序号、执行会话、状态、回执摘要 | 拟增 `task_plan_node_attempts`，将执行回执、当前有效结论和验收证据关联到尝试。 |
| Evidence / Outcome | 要求 ID、产物或来源版本、检查结果、消息与交付状态 | 复用现有验证证据、结果发布槽和 outbox；不另建一套成果状态。 |

`task_plan_node_attempts` 的计划主键为 `attempt_id`；`(task_id, task_revision, plan_revision, step_id, attempt_no)` 唯一。用部分唯一索引限制同一步骤最多有一个 `prepared / running / unknown` Attempt；`unknown` 对账前不能新开替代尝试，也不能换计划版本或步骤 ID 重放同一未决操作。同一 Task 的既有资源 claim 继续约束其内部调用，不把它描述为跨 Task 的覆盖保护。现有 `task_steps` 和 `task_plan_step_execution_bindings` 继续保存实际步骤与操作绑定，Attempt 负责聚合，不复制它们的工具结果。跨 Task 依赖继续使用 `task_dependencies` 及要求的 Task 修订；它与 Task 内步骤边分别校验，新增依赖时也须防止跨任务等待环。最终迁移通过 goose 增量执行，并保留历史 Task 的原有恢复合同。

例如“修复登录错误”，计划可以如下：

```mermaid
flowchart LR
    A["A 复现与分析"] --> B["B 子 Agent 修改并测试"]
    B --> C["C 主 Agent 汇总交付"]
```

`B` 的子 Agent 负责修改、测试和必要修复。需要独立复核时，主 Agent 将复核步骤加入计划，作为交付的依赖。简单 Task 可由主 Agent 直接完成。

### 子 Agent 自主执行与回报

```mermaid
flowchart TD
    A["主 Agent 委派具体子任务"] --> B["子 Agent 执行并记录实际进展"]
    B --> C{"完成条件是否满足？"}
    C -->|"满足"| D["子 Agent 回报结果和依据"]
    C -->|"未满足，仍可处理"| E["子 Agent 判断并修复、重新检查"]
    E --> B
    C -->|"无法继续 / 需要决定"| F["子 Agent 回报问题和已完成部分"]
    D --> G{"主 Agent 核对结论与证据"}
    G -->|"通过"| K["服务端计算下游是否就绪"]
    G -->|"有缺口"| H
    F --> H{"主 Agent 诊断"}
    H -->|"可调整工作"| I["调整 DAG 或补充委派"]
    H -->|"无法继续"| J["向用户说明结果与原因"]
    I --> A
```

子 Agent 在受权目标、工具与资源范围内自主开展工作。例如测试失败后，先检查原因，能修复就自行修改并重测；只有完成、确实无法继续，或需要父 Agent/用户作决定时才回报主 Agent。进度和测试结果继续持久记录供用户查看，但普通过程不逐条唤醒主 Agent。子 Agent 无权自行扩大目标、权限或改写父 DAG；超出委派范围时先回报。主 Agent 根据实际结果决定继续、调整 DAG、提出必要问题或向用户说明无法完成。

参考 Orca 将 Task 与一次 Dispatch 分开，并通过 `worker_done` / 问题消息回报。Orca 的 Worker 即使发现测试问题也可能报告执行成功，成功会解除依赖；Morde 将执行回执与业务验收分开：实际测试失败且属于必要条件时，不能仅凭 Worker 自报解除依赖或标记 Task 完成。[Orca Worker 报告规则](../../project/orca/src/cli/specs/orchestration.ts#L70) · [Orca 任务简报](../../project/orca/skill-guides/orchestration.md#L149)

### 就绪、派发与版本变更

1. **提交计划。** DSH 主 Agent 通过现有 `morde_task_plan_update` 提出计划；服务端核对 Task/计划修订和授权，校验重复 ID、缺失引用、自环和环。当前单个计划最多 32 个步骤；实施时需支持分页、分阶段或扩容，不能把达到该存储限制当作任务结束。[计划定义](../../server/internal/domain/task/plan.go#L20) · [计划写入](../../server/internal/app/cloud_dsh_task_plan.go#L359)
2. **计算就绪。** 步骤自身的前置条件满足，且上游步骤均已成功结算、通过各自必要验收并提供可用产出，才可就绪。采用当前有效结论，修复后重测通过可放行，已解决的失败留作历史。仍可能影响结果的未知操作须先对账。独立复核可消费待检产物，其结论约束下游和最终验收。`ready` 由服务端根据回执与证据计算。
3. **领取并派发。** 主 Agent 根据就绪结果调用工具或发起 DSH 委派；服务端在同一事务核对 Task/计划/授权版本、用户明确的限制和资源 claim，创建或复用 Attempt 与执行绑定，并将 `prepared` 记录作为可恢复的派发意图。并发领取用行锁或 CAS 和唯一约束，只允许一个有效 Attempt。提交后由现有 Worker/Broker 派发；入库失败或条件变化时不派发。
4. **结算并推进。** 收到真实回执后按 Attempt 身份和租约栅栏结算，并在同一事务登记后续唤醒意图；提交后重新计算受影响的下游步骤。Worker 重启时扫描未处理意图，不能因丢失内存通知而漏跑。相同身份与相同摘要的回执重放返回既有结果；内容不一致则拒绝。主 Agent 汇总的是可核验结果，未完成的步骤不会自动变成成功。
5. **修改计划。** 新任务要求生成 Task 新修订；在同一要求内调整计划生成新计划版本。历史步骤和 Attempt 保留，已开始的旧操作先完成对账；只有来源、产物、要求和授权仍适用时才复用证据。暂停、取消、撤权或旧租约竞争派发时，最终准入事务以当前事实为准。

子任务仍能修复时维持执行，不因一次测试失败立刻结算失败。子 Agent 报告无法继续后，失败或未知的步骤阻止依赖步骤，其他独立步骤可继续；主 Agent 被唤醒后决定调整计划、补充委派或回告用户。报告失败和部分成果不依赖成功路径中的最后一个 DAG 节点，避免所有下游被阻塞后无法说明结果。必要检查为失败、跳过或未知时，不记为已通过；需要变更目标或验收要求时先形成相应修订。

当前已有按执行记录计算的依赖检查和部分操作、子会话绑定；完整 DAG 调度仍需覆盖所有派发入口及并发事务，不能把建议性计划或已有局部检查当作全链路已经完成。[就绪检查](../../server/internal/store/postgres/task_plans.go#L825) · [执行绑定表](../../server/migrations/00244_task_plan_step_execution_bindings.sql)

拟提供的 Go 端口如下，名称和签名为设计草案；`Fence` 包含 owner、发起人、Task/计划修订、租约和授权版本，写入请求另带幂等身份及摘要。

```go
type DAGService interface {
    PublishPlan(ctx context.Context, fence Fence, expectedPlanRevision int64, plan Plan) (PlanRef, error)
    GetReadySteps(ctx context.Context, fence Fence) ([]StepView, error)
    ClaimStep(ctx context.Context, request ClaimRequest) (Attempt, error)
    SettleAttempt(ctx context.Context, request Settlement) (Attempt, error)
    GetGraph(ctx context.Context, principal Principal, taskID string, taskRevision int64) (GraphView, error)
}
```

这些端口收敛现有 app/Store 能力，不引入独立 Agent 循环；读取也须校验当前用户与项目权限。第一期只支持硬依赖和手动/模型提出的新计划版本；条件分支、动态批量扇出作为后续扩展。

### 执行与恢复

Task 沿用现有 `queued / running / waiting_user / pausing / paused / cancelling / completed / failed / cancelled` 状态机；步骤验证与结果交付是独立事实。Attempt 按 Task 修订、步骤和执行身份关联租约、DSH checkpoint、操作回执和用量，优先扩展现有记录，具体表结构在实施时确定。

Worker 报告结束时，服务端在同一事务校验 Task、修订、Attempt、租约和执行者，结算结果并登记就绪传播意图。相同回执重放返回已有结算，不同内容冲突拒绝；回执可重试投递，不能声称外部操作恰好执行一次。启动失败时说明真实原因，并等待依赖恢复或选择可行的替代方式；不能凭沉默宣称完成。

Attempt 的目标状态为 `prepared → running → succeeded / failed / unknown / cancelled`，未派发的 `prepared` 也可取消；`unknown` 只能依据对账证据转为已确认结果，或保持待处理。确认未派发的意图恢复时沿用原 Attempt 和幂等身份；已确认失败且可安全重试时新建 `attempt_no` 并保留旧记录。已派发且结果未知的不重派。重复启动失败可暂时停止对同一故障依赖的派发，依赖恢复后再判断；这不等于 Task 完成或自动终止。Task 自身继续使用既有状态机，避免产生两套 Task 状态。

重启后从已提交检查点、步骤状态和操作账本恢复：已确认完成且仍适用于当前修订的工作复用；确认未派发的调用可按策略重试；已派发但结果未知时先对账，无法确定则暂停并说明。租约、授权或修订失效的执行者不能继续派发或覆盖结果；迟到回执只能作为原 Attempt 的对账事实，不直接推进新修订。副作用的去重还依赖目标系统的幂等键或业务对账。

### 对话和 Task 的结束机制

```mermaid
flowchart TD
    A["主 Agent 判断下一步"] --> B{"工作状态"}
    B -->|"可直接答复或后台已接手"| C["保存本轮回复"]
    B -->|"有可执行工作"| D["继续执行并记录进展"]
    B -->|"等待用户、审批或外部条件"| E["登记等待，空闲时释放 Worker"]
    B -->|"确认无法继续或已取消"| F["提交真实结论及已完成部分"]
    B -->|"Task 准备交付"| G{"目标、必要验收及交付版本相符？"}
    G -->|"相符"| H["提交当前修订结论并标记完成"]
    G -->|"有缺口"| A
    D --> A
    E -->|"收到有效唤醒"| A
```

1. **对话回合。** 答复、承接、明确等待或失败说明都能结束本轮运行。后台 Task 和已登记的待办可独立继续，关闭客户端不取消工作。
2. **Task 验收与产物版本。** 目标达成且必要验收通过后才标记完成。逐项保存 `passed / failed / skipped / not_configured / unknown`、证据和对应的产物或来源版本。交付时标明已核验的版本。若交付当前版本，提交结果时校验其与证据一致，内容被覆盖后重新核验。无法核验时说明缺口。确认失败或取消时回告原因及已完成部分。[现有工作区版本校验](../../server/internal/store/postgres/task_candidate_observation.go#L309)
3. **按实际进展继续。** 与目标相关的新证据、完成验收项、产物实质变化或解除阻塞才算进展。换关键词却反复取得相同资料、续写重复内容、仅改计划编号或重启都不重置阻塞记录。宿主在步骤和工具派发处识别空转，持久保存未完成要求和阻塞依据。仍可尝试不同方法时继续，有有效唤醒条件时登记等待，其他情况由主 Agent 回告。独立工作可以继续。
4. **结束检查。** 复用 DSH `agent/turn-stopping` 核对当前目标、有效证据和未完成工作。异常、中断及持续调用工具时，由宿主结合步骤、`turn/end`、检查点和操作账本处理。补做时从原上下文继续，复用已确认结果。

### 等待与唤醒

等待记录绑定原 Turn 或 Task 修订，以及受阻的步骤或整项工作。局部等待只挂起相关步骤，独立步骤继续。Worker 无在途或可执行工作时释放，释放后被唤醒的工作用新租约从检查点续跑。用户回复、审批或外部事件触发时复核目标、修订和授权，同一等待只消费同一事件一次。无 Task 的提问和审批沿原回合接续，尚不支持的等待类型明确返回原因。

现有外部等待每个 Task 只有一条当前登记，使用 `queued` 加 `external_conditions` 表示，单次登记最长 7 天。按步骤登记后，整个 Task 仅在没有可推进工作时显示等待。长期等待在授权与业务约束有效时到期前续期，保留等待序号和监控绑定。续期与事件登记锁定同一等待，已命中则保留唤醒。停机错过续期时回查条件及可补读事件。复核后条件已满足则唤醒，仍需等待且可重建绑定则重新登记，无法确认则回告。续期、重新登记与唤醒均须遵守业务期限、取消和撤权状态。[外部等待约束](../../server/migrations/00293_task_external_waits.sql#L40) · [等待入口](../../server/internal/app/cloud_dsh_task_wait.go#L47)

### 用量记录与现有限额迁移

目标方案**不以默认 token 总量、工具调用总次数或执行时长作为对话或 Task 的结束条件**。继续记录 Turn、Task、Attempt 和子 Agent 用量。用户明确设置的期限或开销、实际账户与项目额度、供应商限制和授权失效按各自规则处理，受阻时如实回告。

当前代码仍默认限制 Task 活动 1,800 秒、工具调用 100 次和模型 50,000 token，单次 Attempt 也有活动时间限制。迁移时区分只记录用量、明确设置的限制和历史预算合同，由数据库、API、调度、网关、Worker 与 Broker 按同一版本执行。已有 Task 保留原授权和合同。新入口按第 9 节单独验收后切换。[当前预算](../../server/internal/app/task_service.go#L1726) · [单次 Attempt 限制](../../server/internal/app/task_execution_helpers.go#L186) · [现有续额合同](Morde任务自动续额实施任务todo清单文档.md)

模型单次请求仍受供应商上下文窗口和输出协议约束；使用现有 DSH 压缩、原始历史查询及检查点接续。文本被截断时保存已生成的有效部分，有实际进展则继续生成；工具参数被截断时不执行不完整调用，确认未派发后再生成合法调用。没有新进展或供应商不可用时说明阻塞。当前 Runtime 部分截断续写分支只有 1～2 次续接机会并可能标记失败，须一并迁移；不能只移除 Task 预算。[现有续写分支](../../runtime/morde-cloud-runtime/src/engine.mjs#L3069)

未知用量与未知外部副作用分别处理：记录型用量缺失应标记未知，若账户或用户的实际费用约束无法核验则先对账并等待；副作用已派发但结果未知时先对账，不直接重放。

单次网络或工具操作可设置超时来识别不可用，但超时不自动等于整个对话或 Task 结束。已派发且可能产生副作用的操作超时后按结果未知处理，先对账，不自动重派。

## 5. 搜索、失败回告与交付

- 复用已有 `morde_web_search` / `morde_web_read`，为获授权的主 Agent 默认提供可用的公开取网链路；配置不可用、拒绝、超时和读取失败要返回安全原因，供模型决定下一步，并在不能继续时向用户说明。公开搜索不发送本地文件；文件和隐私数据仍受原授权限制。[已有工具](../../server/internal/app/cloud_dsh_mcp_builtin.go)
- 涉及时效的新闻先查询实际来源；回答标明是现搜还是历史知识。对查到的要点给来源链接与可核实日期，区分报道时间与事件时间；无法取得来源时说明限制，不把旧知识说成最新消息。搜索摘要不能冒充已读取的正文。
- **主 Agent 决定回复。** 承接、提问、结果与阻塞说明由主 Agent 选择，每条已受理消息须得到明确回告。主 Agent 不可用时，服务端只按已确认事实发布系统说明。若仍可恢复，说明属于阶段状态，之后仍可交付结果。
- **最终发布。** 普通回复归 Turn，已转交工作的终稿归 Task 修订，原回合可先承接。正常回复和终态兜底共用对应的最终发布位置。结案状态和投递记录同事务提交，发布时核对修订与执行归属。[现有 Task 结果发布](../../server/internal/store/postgres/task_outcome_publication.go#L103)
- **按事件去重。** 承接、每次等待及最终结果各有稳定事件身份，先持久化再投递，重连后补读。同一事件重放只显示一次。复用结果发布与 outbox，补齐普通回合和等待的投递。发布、已读与用户确认分别记录，流式片段及进度只作为过程。存储未成功受理时直接返回失败。[现有终态 outbox](../../server/internal/store/postgres/task_terminal_delivery_outbox.go)

## 6. Bot 身份与协作设计

参考 Orca 的 Bot 身份、工作项与 Dispatch 分离，以及 KiroCrew 的 Bot 配置、专属记忆和固定会话入口。Morde 的 Bot 是一个长期配置和权限边界；每次主 Agent 或子 Agent 执行仍是 DSH 会话，不是新的 Runtime。

- **Orca：**Bot 工作项记录目标、状态和关联 Dispatch；记忆变更有历史与撤销。Morde 借鉴为工作视图、Attempt 链接和可撤回的记忆记录。
- **KiroCrew：**Bot 配置绑定成员身份、工作区与记忆，并有稳定的对话入口；TaskRunner 单独记录步骤与验证。Morde 借鉴身份和记忆隔离，但允许一个 Bot 对应多个 Morde 会话。

| 对象 | 建议内容 | 与现有 Morde 的关系 |
|---|---|---|
| BotProfile | `bot_id`、owner/项目范围、配置版本、名称、职责、模型、技能引用、默认资源、记忆范围、启停状态 | 拟新增逻辑身份；模型经现有网关，技能复用个人/项目技能。配置中不存凭据。 |
| BotMemory | `owner_id`、`bot_id`、可选项目范围、记忆版本及来源 | 在现有记忆和历史机制上增加逻辑隔离与授权；默认不共享其他 Bot 的私有记忆，不要求每个 Bot 一个数据库。 |
| BotConversation | `bot_id` 与多个 `conversation_id` 的关联，可设一个常用入口 | 继续使用 Morde 会话；一条会话绑定一个逻辑主 Bot，但同一 Bot 可有多个会话，历史会话不被强制合并。 |
| BotWork | Task、计划步骤、Run/Attempt、子会话和结果的关联视图 | 类似 Orca 的工作项与执行链接；从现有 Task 和执行记录投影，不复制一套任务状态。 |

```mermaid
flowchart LR
    B["BotProfile：身份与配置"] --> M["受权记忆 / 技能"]
    B --> C["多个会话：各有主 Agent"]
    C --> T["Task 与修订"]
    T --> P["计划 DAG"]
    P --> A["Attempt / DSH 子会话"]
    A --> E["回执与验证"]
    E --> C
    E -. "用户授权后提炼" .-> M
```

**接活和委派。** 默认 Bot 接收用户消息并负责原会话交付。主 Agent 可用当前 Bot 的受限子会话执行工作；若用户启用了其他 Bot，也可委派给获授权的 Bot 配置。每次委派记录目标、输入、产物、验收、用户明确的约束和可用工具；子 Agent 的结果回到父 Agent。委派本身不强制生成 Task，也不默认共享各 Bot 的私有对话或记忆。

**授权。** 所有调用均取实际发起用户、会话/项目、Bot 配置上限及目标资源的交集；有 Task 时增加 Task 来源与当前修订，有子 Agent 时增加委派范围。无 Task 是明确的执行主体类型，不因缺少 Task 条件而扩大权限；每次派发和恢复时重新检查。新 Bot 默认采用 `ask`，高风险操作走现有审批。Bot 配置引用授权资源而非保存授权凭据，Bot 不能自行扩大工具、资源、记忆或审批权限。外部事件的来源上限只能严格收窄已有授权。

**记忆与工作台。** 用户可查看、修改、删除 Bot 记忆并追溯变更；提炼的经验或 Skill 先进入候选，经过受权评估后才能复用。Bot 工作台从 Task 投影“排队、执行、等待外部条件、需要用户、完成或失败”，显示所需决定和实际结果；用户可在原会话追问、修改或停止指定工作。定时和事件复用现有 Schedule/Trigger 合同，事件去重后再建立或关联 Task。

**配置变化与跨端。** Bot 配置有版本；已经开始的 Attempt 记录所用版本，新配置不静默改写旧执行。停用 Bot 后不接收新 Task，已受理任务默认按原有效授权继续，用户可指定停止；撤权立即阻止新派发并对账已发操作。PC 提供 Bot 配置、记忆与工作视图；iOS 能打开同一账号的对应会话、任务和结果。现有无 `bot_id` 的会话与 Task 迁移到默认 Bot，保留实际发起人、项目和原授权，不自动创建多个 Bot；运行中的任务沿原合同完成，或在检查点兼容验证通过后迁移。

来源对照：[Orca Bot 配置](../../project/orca/src/shared/bots/bot-record-schemas.ts) · [Orca 工作与 Dispatch](../../project/orca/src/main/bots/bot-work-store.ts) · [KiroCrew Bot 配置](../../project/KiroCrew/src/kiro_crew/config/sections_session.py#L391) · [KiroCrew 会话入口](../../project/KiroCrew/src/kiro_crew/members_parts/member_sessions.py#L525) · [KiroCrew 记忆绑定](../../project/KiroCrew/src/kiro_crew/memory_stores.py#L752)

### Orca 参考与 Morde 取舍

| Orca 本地源码中的机制 | Morde 采用方式 |
|---|---|
| 可列出 Task 和 Worker，并向已有 Worker 发送补充，而不是总启动新的 Worker | 主 Agent 在创建前查看已授权的相关 Task，判断更新、继续跟踪或新建；这是 Morde 的判断规则，不声称 Orca 自动做语义去重。 |
| Task 与每次 Dispatch 分开；Worker 通过 `worker_done` 或问题消息向协调者回报 | Task、计划步骤和 Attempt 分开记录；每个被委派子任务关联真实 DSH 子会话，结果和问题回到主 Agent。 |
| Worker 的被动进度可写入 note；普通 send 会唤醒协调者 | 过程持久记录供查看；完成、无法继续或需要决定时才主动唤醒主 Agent。 |
| 沉默或存活状态不确定不能证明 Worker 已退出 | Morde 先读取原执行身份、检查点和操作回执；无法确认时标为未知，不自动启动替代执行。 |
| Coordinator 的 `decompose()` 要求预先创建 Task，当前代码不自动拆分 | Morde 由主 Agent 按需规划 DAG，服务端校验并调度，不照搬缺失的自动拆分能力。 |

Orca 文档建议同时编辑相同文件的 Worker 使用独立工作区；本方案按用户要求允许不同 Task 和普通回合之间覆盖。同样不照搬 Orca 固定启动失败次数熔断作为 Task 结束条件。[Orca 任务与消息](../../project/orca/src/cli/specs/orchestration.ts#L62) · [Coordinator](../../project/orca/src/main/runtime/orchestration/coordinator/coordinator.ts#L150) · [并发工作区](../../project/orca/skill-guides/orchestration/references/coordinator-loop.md#L5) · [恢复依据](../../project/orca/skill-guides/orchestration/references/recovery-and-cleanup.md#L3)

## 7. DSH 官方能力复用核查

2026-12-08 对照 DSH 官方 `master` 文档和 Morde 当前锁定的 `0.2.2-rc.1`。官方文档可能领先已发布包；通过 npm 只读查询确认下列新增候选的 `0.2.2-rc.1` 包存在且声明 MIT，**尚未验证已发布包接口、依赖闭包与 Morde 端到端兼容**。安装前需固定版本、核验第三方许可证，并通过账号隔离、授权、取消和恢复验证。

| 官方能力 | Morde 现状与建议 |
|---|---|
| [Agent loop 与结束钩子](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/core/agent-loop/README.md) | **已接入** `dsh-agent-loop`；锁定版本可触发 `agent/turn-stopping`。复用该钩子承接正常结束检查；异常路径仍由宿主处理。 |
| [Checkpoint policy](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/session/session-checkpoint-policy/README.md) 与 [compaction](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/compaction/compaction-basic/README.md) | **已接入**检查点、压缩和结果裁剪；继续通过 Morde 的持久化 provider 使用，扩展到无 Task 的 Turn。压缩不代替完整历史和证据。 |
| [Repeat tool reminder](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/guard/repeat-tool-reminder/README.md) | **已接入**；对相同工具和参数的重复调用给模型建议，不阻止调用或结束任务。它识别不了所有语义相近的无进展循环，仍需结合实际证据判断。 |
| [Tool todo](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/todo/tool-todo/README.md) | **候选**：可供主 Agent 维护会话内清单。它属于单个 Session、每次全量替换，客户端投影在下一回合开始时清空；不能作为共享 Task DAG 的权威状态。Task 的进度仍以服务端计划与回执为准。 |
| [Subagent](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/subagent/subagent/README.md) 与 [control](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/subagent/tool-subagent-control/README.md) | **候选**：支持委派、发消息、查看和中断子 Agent。Morde 已有 `dsh_delegate` 和子会话机制；先验证官方 provider 如何接入既有 Broker、邮箱和租约。官方驻留/收件箱是进程内能力，不能代替跨进程持久回执。 |
| [Tool web](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/web/tool-web/README.md) | **候选**：提供 `web_search` / `web_fetch`。若接入，优先通过 provider 转发已有 Morde 搜索与读取 Broker；保留权限、出站限制和新闻日期核验。官方多查询批次有一项失败时会丢弃该批次的成功结果，需适配或拆分查询。 |
| [Ask user](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/interaction/tool-ask-user/README.md) 与 [tool skill](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/skill/tool-skill/README.md) | **候选**：分别复用提问及技能发现/加载接口。Morde 已有同类工具；需接入现有持久审批、技能版本和授权，不重复注册同名工具。官方提问工具的在运行子 Agent 不能直接问用户，需由父 Agent 承接。 |
| [Session query](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/experimental/tool-session-query/README.md) | **待评估**：可检索历史会话及事件。官方跨会话校验依赖工作目录匹配，不能单独满足 Morde 的账号、项目与会话隔离；先适配现有受权历史检索，再考虑复用工具接口。 |
| [Workflow PTC](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/workflow/workflow-ptc/README.md) | **待评估**：支持脚本并行和流水线，运行模型生成的 JavaScript。先验证 Morde 沙箱、资源授权、操作账本和跨重启恢复；它不是现有 PostgreSQL DAG 状态机的直接替代。 |
| [Goal round driver](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/goal/goal-round-driver/README.md) 与 [Ralph](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/experimental/tool-ralph/README.md) | **暂不直接启用**：两者均包含固定回合上限；Ralph 的完成还基于子 Agent 报告，官方说明并非独立验证。可研究其结束/阻塞语义，但不能把它们另接成第二个任务事实源。 |
| [Experimental auto review](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/experimental/auto-review/README.md) | **不作为权限方案接入**：官方说明其允许的调用使用 Full access，不能替代 Morde 已有的授权、审批和 Broker。 |

## 8. Task + DAG 模块选型

Go 层将**依赖校验、就绪判断、Attempt 结算和恢复规则**收敛为可独立测试的模块，执行继续由 DSH 和现有 Worker/Broker 完成，持久化仍使用 Morde 的 PostgreSQL 事务及既有状态事实。先复用现有计划、依赖、子会话与 outbox，不新增第二套权威 Task 状态机。

附件推荐 Hatchet 作为源码移植候选，其 Go DAG 值得验证；但其[官方自托管方案](https://docs.hatchet.run/self-hosting)包含控制面和数据库，**不能仅凭同为 Go 就认定 operator 可以独立抽取**。以附件建议的 `v0.114.2` 为候选做小范围验证：检查实际依赖闭包、Go/许可证及第三方声明，验证无环、扇入、重复结算、重启恢复，并与现有租约、授权及迁移机制兼容；达标才选择性移植，否则保留 Morde 现有实现并只借鉴机制。Hatchet 官方也说明任务可能执行多次，外部操作仍需幂等处理。[Hatchet 执行保证](https://docs.hatchet.run/v1/architecture-and-guarantees)

DSH 继续是唯一 Agent Runtime。插件复用按上一节执行；插件存在或安装成功不等于功能已接通。[当前依赖](../../runtime/morde-cloud-runtime/package.json)

## 9. 实施顺序与验收

逐项改动、依赖、验收和需用户处理的阻塞见[实施 TODO](Morde-主Agent对话与Task执行优化实施任务todo清单文档.md)。

1. **P0 保证回告。** 复现新闻失败，补齐错误回告、事件去重和终态发布，对比同条件下的首次反馈和最终交付。
2. **P0 切换对话入口。** 首批灰度普通问答和验通的公开工具。接通候选复核与安全交接后，再开放主 Agent 直接创建 Task。每条消息固定一种处理版本。
3. **P1 接通执行与恢复。** 完善 DAG 就绪、子 Agent 自主修复和回报、步骤等待与恢复。无 Task 的写入、审批、委派和等待逐项验证授权、记录及恢复后开放。Hatchet 继续按第 8 节评估。
4. **独立切换默认限额。** 对话回合、手动 Task、新合同的定时和事件 Task 分别验收进展判断、输出截断及对应等待恢复，再切换为默认只记账。已有 Task 和仍使用旧合同的配置延续原规则，用户明确限制始终生效。
5. **P1/P2 接入 Bot。** 先兼容默认 Bot 身份，再按授权接入可配置 Bot、私有记忆和工作台。

以下场景用于验收。

- **建单与交接。** 普通问答和公开搜索可在原回合完成，复杂工作由主 Agent 按需建单。PC、iOS 并发交办同一件事能复核候选，同主题的独立工作可分别创建。同批建 Task 与写入、交接崩溃、重试均只有一个有效执行者，未知操作先对账。
- **DAG 与等待。** 子 Agent 修复并重测通过后下游可运行，未决副作用继续阻塞。两个独立子任务并行并回报，普通过程无需唤醒主 Agent。验证环、缺失依赖和并发领取。两个步骤可等不同条件，其他步骤继续。覆盖续期时收到事件、错过续期后回查、重复事件和撤权。
- **进展与续接。** 超过旧默认限额时，有实际进展可继续。重复搜索成功却无新资料、续写无新增内容时能停止空转，重启后仍识别原阻塞。验证多段截断续写及不完整工具调用，供应商不可用和用户取消时如实回告。
- **交付与证据。** 阶段通知可先发，阶段消息和最终结果均可重连补读。系统兜底与 Agent 回复并发时只提交一个最终结论。跨 Task 或普通回合覆盖允许发生，交付覆盖后的当前版本需要新验证。
- **隔离与跨端。** 并发追问、修改和停止只影响指定工作。验证会话、Task 和 Bot 记忆隔离，以及 Bot 停用和撤权。PC 和 iOS 能查看同一会话中的实际结果。

使用实际 `make pc` 客户端和 iOS 分别验证，另以隔离 PostgreSQL、可控模型和工具覆盖竞争及故障；真实模型、新闻来源、跨端重连分别记录结果。灰度比较正确交付率、静默失败数、首次有用反馈时间、端到端耗时及重复副作用；出现串会话、重复副作用或无证据完成即停止新消息灰度。

## 参考材料的边界

用户提供的三项目对照与《Task + DAG 独立模块：移植设计文档》用于设计参考：Orca 的任务与执行分开、OpenMausBot 的委派与结果回收、KiroCrew 的步骤验证和恢复，以及 Hatchet 的 DAG 均吸收到上述合同中。本机参考源码中 Orca `package.json` 为 `1.4.214`、KiroCrew `pyproject.toml` 为 `0.16.0`，与材料中列举的 Orca 提交及 KiroCrew `v0.12.2` 不一定是同一快照；其他未经核验的版本细节和数量不作为 Morde 已有能力。

需更正一点：OpenMausBot 的 `WireTask` 是线程视图，但其另有带状态和恢复机制的 `Assignment` 运行时；不能笼统说整个 OpenMausBot 没有任务状态机。符合条件的普通回合也会登记根 `Assignment`，因此“普通消息不新建 WireTask”不等于“不登记持久工作”。[普通回合入口](../../../OpenMausBot/server/index.ts#L7615) · [Assignment 定义](../../../OpenMausBot/server/runtime/types.ts) · [根节点创建](../../../OpenMausBot/server/runtime/runtime.ts)
