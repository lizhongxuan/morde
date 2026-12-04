# Morde OpenClaw Go 可验证增强实施任务 TODO

依据本轮对 `project/morde-openclaw-go` 与 Morde 现有代码的对照，选择任务模型恢复、重复只读调用和对话摘要三个方向。每项都先给出当前代码和参考机制的证据，再用同一组输入比较改动前后的结果。源码差异和受控测试表明这些场景有可改进空间，尚不能推断真实任务的成功率、耗时或成本已经改善。

**基线** Morde HEAD `6f08a5304`，本地工作区有其他未提交改动。参考库是 `project/` 下的本地研究副本，未纳入该提交。DSH 本地上游为 `fcc0ad462172522aaf5c93a7b2e01f6b9f0b0159`，Morde 锁定的 DSH 包版本为 `0.2.2-rc.1`。实施前重新核对目标文件及既有 TODO 状态。相关要求见 [Harness 能力设计](Morde-Harness-能力设计与开工评审.md)、[功能与函数改动清单](Morde-Harness-功能与函数改动移植清单.md) 和 [任务功能 TODO](morde-task-feature-implementation-todo.md)。

**实现边界** 保持 DSH 为唯一 Agent Runtime。产品代码不引用 `project/`，借鉴行为时接入现有 Gateway、Broker、PostgreSQL 租约、操作账本和 DSH 插件；每次恢复继续核验用户、Task 修订、授权、预算、checkpoint、工具集和已停止证明。参考库目录没有单独的许可证文件，若实际复制其代码，先核实该 Go 代码及其上游来源的授权和声明；否则按已验证的行为独立实现。现有的真实用户消息、任务和操作记录都要保留。

**实施顺序** T01 为 T02 的依赖，T03、T04 独立实施，T05 从实际 PC 核对用户能看到的结果。Portal 源码已默认启用符合既有资格的自动恢复，可通过 `MORDE_TASK_MODEL_RECOVERY_AUTO=false` 关闭。实施基线为 `release@7fe822d7f`。本地对照、提交版本和各端验收状态见 [执行记录](../验证记录/Morde-Harness-首批两条交付流程执行记录.md#openclaw-go-增强验证)。

仓库 `AGENTS.md` 要求开工前阅读的 `docs/Morde 复刻 Muse 最终流程与开发设计.md` 和 `docs/design/Morde-Harness-首批两条交付流程实施TODO.md` 在本地当前目录下均不存在。上述现存设计和执行记录已用于本次清单；开工前从删除提交 `ef9c6ad3` 的父版本读取了两份文件。现行设计入口为上方 Harness 能力设计，执行证据仍记入首批交付流程执行记录。

## T01 让任务模型恢复遵守提供方等待时间

- [x] **T01 持久化有依据的恢复时间**

  **结果** 基线收到 2 秒等待提示后仍可立即被另一 Worker 领取。现在数据库保存最早执行时间，到期前无法领取或派发。本地 HTTP 夹具在自适应预算路径分别观察到 2.667 秒和 2.450 秒后重发。未提供时间的确定拒绝沿用有界退避，超过 24 小时的限流切换为暂停原因。

  **证据与预期收益** Morde 已有确认零用量拒绝后的单次恢复，且自动模式默认关闭；启用时 `ScheduleTaskModelRecovery` 将任务排队。`TaskModelRecoveryFailureEvidence` 没有等待时间字段，而路由路径已单独处理 `Retry-After`。因此 Task 安全恢复需要把已确认的等待时间传到持久调度，避免限流后过早再次请求。参考库的 [`RetryDelay`](../../project/morde-openclaw-go/attempt/attempt.go#L514) 提供了按提供方等待的思路，实际等待以 Morde 已有的持久调度和安全账本为准。[当前恢复证据](../../server/internal/app/model_gateway.go#L198) · [调度入口](../../server/internal/app/task_model_recovery_broker.go#L20) · [路由等待规则](../../server/internal/worker/conversation_route_worker.go#L507)

  **修改与接口** 在 `server/internal/app/model_gateway.go` 的 `TaskModelRecoveryFailureEvidence` 增加已验证的 `Retry-After` 及超过可持久等待期限的标记，只有提供方明确返回的限流响应才能携带。调整 `ValidateTaskModelRecoveryCommand`、`ScheduleTaskModelRecovery` 和 `server/internal/store/postgres/task_model_recovery.go`，在现有恢复记录中持久化最早可执行时间并由数据库时钟判断。根据实际结构新增 migration，更新 `ClaimNextTaskWithOwnerLimit` 所依赖的领取条件，使未到期的恢复不占运行槽且不能提前派发。沿用路由现有的 24 小时等待上限，超出时保留真实等待原因并停止自动派发。无等待头的确认拒绝使用现有有界退避策略；延迟不能短于提供方给出的时间。

  **验收** 用本地假模型端点和隔离 PostgreSQL 返回确定零用量的 `429 + Retry-After`。比较改动前后的第二次 HTTP 派发时间，改动后必须在期限到达后才派发；到期前重启 Worker、并发领取和重复调度都不能提前派发或创建第二次恢复。覆盖无头、超期、取消、撤权、修订变化、预算不足和通过配置关闭自动恢复。超时、断流及用量未知仍先对账，不能自动重发。检查等待状态能回到原会话。

## T02 扩展安全子集的有界模型重试

- [x] **T02 从一次恢复扩展到有限次数**

  **结果** 两次确定拒绝后，在原根会话和同一原检查点成功执行第三次模型请求。PostgreSQL 核对了分别结算的两条拒绝记录，已完成的搜索只执行一次，原会话只交付一条结果。连续三次拒绝时停止继续派发。带预算预案和已有单次记录的升级回归均通过。

  **证据与预期收益** 现有恢复合同和数据库主键限制每个 Task 修订只有一次恢复调用；若第一次恢复再次遭遇确定拒绝，不能再自动尝试。参考库的 [`RunPreparedLoop`](../../project/morde-openclaw-go/attempt/attempt.go#L2127) 对确认的临时失败采用有界重试。对“连续两次确认零用量拒绝，第三次成功”的固定夹具，增加一次安全机会可使原 Task 继续完成。当前实现与参考库分别支持的行为见 [Morde 单次恢复合同](../../server/internal/app/task_model_recovery.go#L41) 和 [现有持久化表](../../server/migrations/00263_task_model_recovery.sql#L2)。

  **DSH 复用检查** 锁定的 `dsh-llm-retry 0.2.2-rc.1` 在 DSH 的 `agent/request-error` 钩子内等待并原地重试。实际夹具的 Task 根会话在 Gateway 确认拒绝后，由 Worker 停止旧 Agent，再经 Broker 写入下一尝试。插件钩子位于旧 Agent 进程内，无法执行这一跨租约的结算与停止流程。调度继续由现有 Broker 和 Store 负责。DSH 协议为每次尝试校验独立身份，共用原 checkpoint，只有经核验的恢复过程记录可以追加到唤醒位置。[上游插件合同](../../project/deepseek-harness/packages/llm/llm-retry/README.md#L25) · [锁文件](../../runtime/morde-cloud-runtime/package-lock.json#L262) · [Worker 恢复合同](../../server/internal/worker/cloud_dsh_model_recovery.go)

  **修改与接口** 扩展现有 `task.ModelRecoveryIntent`、`TaskModelRecoveryStore`、恢复调用 ID 与 DSH `model_recovery` frame，使每次尝试有可持久化的序号、不同的账本调用 ID 和 DSH 调用 ID。同一链允许原始调用加最多两次自动恢复，总计最多三次模型派发。每次仅在前次得到已结算、确认零用量的限流或不可用拒绝后继续，并逐次检查 T01 的等待时间和现有只读工具集、根会话、checkpoint、租约、授权、停止证明与预算。重复提交同一尝试返回原记录；已有单次恢复记录升级后保持原身份与状态。调整 `server/internal/store/postgres/task_model_recovery.go`、`server/internal/worker/cloud_dsh_model_recovery.go`、`cloud_dsh_session_tree.go` 和 `runtime/morde-cloud-runtime/src/engine.mjs` 的对应合同，并同步必要迁移、配置及协议测试。通过组件与数据库安全回归后将现有自动恢复开关默认值设为启用，显式关闭仍阻止已排队但未派发的自动尝试。

  **验收** 在同一 DSH session 和固定 checkpoint 中注入 `429 → 429 → 成功`，基线显式启用现有自动恢复开关，比较改动前后的模型调用次数及最终 Task 状态。修改后两次拒绝各有确定结算，第三次成功，原 Task 只交付一次，已经完成的工具操作不重放。再验证连续三次拒绝后停止、重复 Worker 领取和重启后无额外派发、已有单次恢复记录可安全回放、开关关闭、取消/撤权/新修订、unknown 用量和疑似副作用均不会进入下一次自动恢复。真实 Provider 效果另记为待验证。

## T03 阻止已确认无变化的重复只读调用

- [x] **T03 在 DSH 中补充有证据的重复调用止损**

  **结果** 真实 DSH、Worker 和 Broker 只派发前 19 次已核实的固定版本区间读取。第 20 次仍通过 Broker 核验当前授权与保存的读取回执，随后返回未执行反馈，无额外文件内容读取。持续重复时，独立工作先完成，任务保留结果并披露后续待确认事项。第 3、5、8 次提醒和新修订、重启回归均通过。

  **证据与预期收益** Morde 已加载 DSH `repeat-tool-reminder`，在第 3、5、8 次相同调用后提醒模型，插件本身不拦截；现有 Task 的工具预算可达到 100。本轮参考现有 Runtime 测试夹具，分别用合成模型连续请求同一 `file_read` 和同一 `morde_workspace_read_range` 各 20 次，并用相同的模拟结果应答，两次均观察到 Runtime 发出 20 次工具请求、21 次模型请求，最后产生完成候选。参考库的 `observeToolRepeat` 在第 20 次相同调用前停止，其本地测试确认执行了前 19 次；它只比较名称和参数，不比较结果。后者表明有界拦截机制可工作；Morde 的实验是 Runtime 与模拟工具的协议验证，没有经过真实 Broker，也没有证明线上存在该频率的重复调用。[Morde 插件装配](../../runtime/morde-cloud-runtime/src/engine.mjs#L2814) · [Morde 夹具](../../runtime/morde-cloud-runtime/test/runtime.test.mjs#L2964) · [参考函数](../../project/morde-openclaw-go/loop/loop.go#L736) · [库的止损测试](../../project/morde-openclaw-go/loop/loop_test.go#L1029) · [Morde 工具预算](../../server/internal/domain/task/types.go#L293)

  **修改与接口** 在现有 DSH `tools/pre-execute` 与工具结果记录处增加 Morde 局部判断，沿用现有提醒插件和 Broker 授权。首批针对 `morde_workspace_read_range` 的不可变 Workspace 版本，使用 Broker 可核验的 `source_mode`、revision、manifest、文件和区间摘要作为结果身份；该工具的 live 目录路径不进入首批。把目标版本、工具名、规范化参数摘要与结果摘要绑定到同一 Task 修订和 Agent session，拦截前重验当前授权，不凭旧结果授予读取权限。以参考库的 20 次作为夹具阈值，第 20 次派发前返回“本次未执行”的反馈，让 Agent 根据已有证据选择其他合法行动；若仍连续请求同一被拦调用，先继续可独立完成的授权工作，无可继续项时安全暂停并交付已有结果和未完成事项。轮询或结果可变化的工具、无版本证明、结果未知、审批等待以及副作用工具不套用该止损。新用户输入、有效目标或结果变化后重新判断。并发批次要在派发前原子计数，重启从已验证的原始 checkpoint 重建，不从缺失或不完整记录猜测次数。[不可变区间回执及鉴权测试](../../server/internal/app/cloud_dsh_workspace_range_test.go#L15)

  **验收** 先用相同的固定只读工具夹具记录 Morde 基线。改后前 19 次相同请求均返回相同不可变版本与相同结果时，第 20 次请求在 Broker 实际读文件前拦截，Agent 能看到未执行反馈。改变参数、版本、结果、用户输入、Agent session 或 Task 修订时，合法调用可以继续，轮询工具不受此规则影响。覆盖同批并发、进程重启、授权撤销和未知结果，确认无跨用户计数、重复副作用或虚假完成。保留第 3、5、8 次提醒的现有回归。

## T04 保留待处理前序请求的原文依据

- [x] **T04 给对话摘要增加可回读的原文锚点**

  **结果** 受控摘要故意漏掉约 35 KB 原文中段的一条审核规则，实际 PC 同会话追问仍正确返回规则。路由使用同主体、同会话、当前修订的原文依据，长消息引用最多 1024 字节的 UTF-8 中段，保留消息身份、原文摘要、字节区间和覆盖状态。再次压缩、旧版本派发、撤回与跨主体隔离已有回归。

  **证据与预期收益** 对话摘要有来源摘要与未完成提示，但文本校验只检查停止原因、编码、大小等；现有 Worker 测试会提交模型返回的 `short summary`，不检验原请求语义是否保留。参考库的 [`CommitCompactionSummary`](../../project/morde-openclaw-go/compaction/floor.go#L358) 可以把用户原文片段附在模型摘要后。Morde 的 Task 内压缩已固定早期要求，并有重复压缩测试，故本项聚焦对话路由摘要的待处理前序请求。将已知请求的原文身份和必要片段保留下来，能在模型摘要漏写该片段的固定夹具中提供可核对依据；这不证明所有长会话需求都能自动完整保留。[Morde 文本校验](../../server/internal/app/conversation_summary_validation.go#L53) · [摘要提交测试](../../server/internal/worker/conversation_route_worker_test.go#L1840) · [Task 已有保护测试](../../runtime/morde-cloud-runtime/test/hermes-compaction-runtime.test.mjs#L207)

  **修改与接口** 扩展 `ConversationSummaryInputPage`、`ConversationSummaryDocument`、`ConversationRouteContext` 与 Worker 的摘要组装，在已有同会话、同主体授权下，携带已明确关联的待处理前序用户消息的身份、版本摘要和有界原文引用。引用标明覆盖范围和截断状态，通过现有加密、来源证明和版本围栏保存；不要把模型生成的摘要当作原文，也不要把引用当作完成证据。对话路由复用或扩展 `ConversationSummaryInputPageStore.LoadConversationSummaryInputPage` 的受权读取合同，按来源身份和偏移取得所需原文；Task 内可沿用现有历史工具。无法读取或授权已变更时标记覆盖不足，不能编造内容。沿用 DSH 摘要和工具调用配对规则，预算不足时保留原文与来源身份并说明未覆盖范围，不覆盖原记录。

  **验收** 构造多轮同会话，在前序用户消息的中文中段放一个必要限制，让摘要模型夹具故意返回缺少限制的短摘要。改前记录摘要及路由输入，改后核对限制能通过原文锚点或受权回读进入后续判断，且带正确来源；修改要求后只使用仍有效的内容。覆盖长消息截断与中段回读、摘要版本竞争、重复压缩、撤权、跨用户隔离和缺失原文。摘要失败仍保留原记录与旧有效摘要，工具调用和结果不拆散。

## T05 客户端和证据闭环

- [ ] **T05（进行中）从 PC 核对最终行为**

  **修改** 在现有服务端、Runtime 与 PostgreSQL 定向测试中接通对应场景，并把验证结果写入 [Harness 执行记录](../验证记录/Morde-Harness-首批两条交付流程执行记录.md)。使用本机隔离数据和假模型/工具端点，不使用现有用户会话。

  **验收** 使用 `make pc` 启动实际 `morde-pc`，从原会话分别观察等待后恢复、重复只读调用暂停或继续、以及长对话原文回读。检查用户看到的任务状态、已有结果和未完成事项与账本一致；重连及 Worker 重启不重复执行或重复交付。逐项记录当前提交、实际命令、通过/失败/未覆盖、模型与客户端身份；合成模型和假端点结果不能写成真实 Provider 验收。T01–T04 的对应 PC 场景通过后才将该项标为完成。

## 暂不纳入本轮的参考项

- 消息聚合已有 350ms 窗口，且提交时重核候选、授权与执行范围。旧任务 TODO 提出 500ms 防抖和 20 条 `drop: summarize`；本轮尚无能够证明它改善 Morde 体验的负载对照，参考库的摘要还只保留每条开头 80 个字符。先保留既有计划，后续以真实工作负载验证收益和完整性，再决定如何落地。[聚合事务](../../server/internal/store/postgres/conversation_route_actions.go#L1625) · [参考库截断](../../project/morde-openclaw-go/merge/merge.go#L711)
- 工具目录、审批、上下文压缩和模型预算均已有 Morde 实现或 DSH 插件，直接再引入库中的同类状态或 Agent loop 没有本轮证据支持。库的 verifier 接收已有 verdict，Morde 当前已有独立复核 Worker 并在 Portal 中装配和启动；真实复核效果仍需单独验收。[DSH 依赖](../../runtime/morde-cloud-runtime/package.json) · [Morde 复核 Worker](../../server/internal/worker/task_validation_review_worker.go#L117) · [Portal 启动](../../server/cmd/portal/main.go#L2010)

## 本轮已核验的基线

在本机离线运行以下定向测试，均通过。它们核实组件行为，不代表上述 TODO 已实现，也不代表真实 Provider 或 PC 场景已通过。

- 参考库 `go test ./loop ./compaction -run '^(TestToolRepeatLimit|TestToolRepeatNoteAtThree|TestCommitCompactionSummaryAppendsFloor|TestFormatRequiredAskContext)$' -count=1 -v`，`go test ./merge -run '^TestCapDropSummarize$' -count=1 -v` 和 `go test ./attempt -run '^TestRunPreparedLoopRateLimitThenSuccess$' -count=1 -v`。
- 在 `server/` 运行 `go test ./internal/app -run '^(TestTaskModelRecoveryCommandAcceptsOnlyKnownZeroUsageEvidenceForCurrentRevision|TestTaskModelGatewayEmitsRetryableFailureOnlyAfterConfirmedZeroUsageSettlement|TestValidateConversationSummaryModelResponseNamesFirstFailure|TestBeginTaskModelRecoveryAttemptDefersQueuedAutomaticPlanWhenGateIsClosed)$' -count=1 -v`。
- 在 `server/` 运行 `go test ./internal/app -run '^(TestCloudDSHWorkspaceRangeReadsOnlyTouchedBlocksAtPinnedRevision|TestCloudDSHWorkspaceRangeBrokerRejectsMissingReadScope|TestCloudDSHWorkspaceRangeBrokerRevalidatesPersonalScope)$' -count=1 -v`，核对不可变区间的版本与摘要以及读取权限。
- 在 `server/` 运行 `go test ./internal/worker -run '^(TestCloudDSHReadOnlyRecoveryRequiresExactRootCheckpointAndToolset|TestConversationRouteWorkerMarksPendingPredecessorSummaryIncomplete|TestCloudDSHModelFailureWaitsForConfirmedStopBeforeRecovery|TestConversationRouteWorkerCommitsBoundedDSHSummaryBeforeRouting)$' -count=1 -v`。本轮实际分两次运行这些用例。
- Runtime `node --test --test-name-pattern='nudges the Agent after three identical tool calls' test/runtime.test.mjs` 与 `node --test --test-name-pattern='long task conversation survives repeated pressure compaction and keeps its early requirement' test/hermes-compaction-runtime.test.mjs`。
- 重复调用对照在本地直接启动 `bin.mjs`，按上述 Runtime 夹具的协议确认 checkpoint，让合成模型连续发出 20 次相同的 `file_read` 或 `morde_workspace_read_range`，并由模拟工具返回相同结果。两次进程退出码均为 0，各计 20 次工具请求、21 次模型请求，终态为 `settled:completed_candidate`。区间回包中的版本和摘要均为合成数据；对照未访问文件或真实 Broker。T03 实施时应将同等夹具固化为回归并接入 Broker 验证。

参考库不在 Morde 的 Git 基线中，本轮比对文件的 SHA-256 如下，便于之后确认参考代码是否变化。

```text
attempt/attempt.go   9e1b8f381da464f10f66c8aa03db89aaf9676f89b5a260c409b6ea9ee623abd5
loop/loop.go         ddee96cbdf6230e69d04a483def4d7c20755aeae43ee469e592e0b16f0326ca3
compaction/floor.go  8f440df052916ca4cfa2caa8f51a201301bf41e023e6a1c363303457f7ba8bfd
merge/merge.go       5a6dda1cef6b6ecc426811b22792bf3a0b1125ef9cbba4fe85a3c20ff59fc2a3
```

### 2026-12-03 网页研究与回复质量

- [x] 对照产品定位与 SOUL 定义覆盖请求、证据、缺口和自然表达的交付自检；简单问题无需额外研究。
- [x] 去掉初始网页研究的固定次数与三次读取后强制总结，保留实际任务预算、授权和已成功/未决请求去重；为旧搜索操作的参数身份增加恢复回归。
- [x] 本地 DSH 模拟链路覆盖多次搜索和多个来源；在隔离 `morde-pc` 查看两个任务及各自对话。模拟结果不作为真实模型和网页验收。
- [ ] 在真实模型与真实来源可用的环境复验：指定两条不同信息，检查均有可读来源、日期和自然答复，记录预算与耗时；同时测需要多窗口的来源和失败后可行替代路径。
- [ ] 用真实账本覆盖升级时在途模型调用和模型恢复，确认未知结果不重复派发；评估默认 50,000 token 在复杂研究中的可用性和成本，设计兼容幂等请求与显式额度的调整方式。
