# Morde Harness Go 核心接口实施 TODO

范围为 Portal Go 层的工具派发、任务持久化和工作区候选发布。沿用现有 DSH、存储事务、HTTP API 和运行协议。I01 与 I02 共用 Broker 文件，I02 与 I03 共用执行器文件，按 I01 → I02 → I03 → I04 在本地 `release` 实施。[精简设计](Morde-Harness-精简设计方案.md)

- [ ] **I01（接口已实现，审批恢复待验证）将工具准入和恢复对账设为必需能力。**
  - **接口** `worker.CloudDSHTools` 增加现有 `AdmitToolCall` 和 `Reconcile` 合同。配置工具的 Worker 使用这两项显式依赖。Broker 构造时要求 `AgentToolCallAdmissionStore`。保留现有调用参数和 `AgentToolResult` 状态。
  - **修改** Worker 在派发前通过 Broker 校验 Task 修订、授权和调用身份，恢复时按原调用和操作身份查账。移除缺准入时按默认允许继续的分支。待审批、已被新要求取代和结果未知沿用现有处理。无工具回合仍可直接回复。[Worker 接口](../../server/internal/worker/cloud_dsh_executor.go) · [派发与恢复](../../server/internal/worker/cloud_dsh_session_tree.go) · [Broker](../../server/internal/app/cloud_dsh_tool_broker.go)
  - **验收** 缺少准入或对账实现的工具 Broker 无法装配。新要求先被受理时旧调用派发为零。回执丢失后重启仍按原身份核对，已执行动作只发生一次，结果未知时保留待核对状态。复用 Worker 与隔离 PostgreSQL 的准入、改要求和恢复用例。[已有准入用例](../../server/internal/store/postgres/task_agent_tool_supersession_integration_test.go) · [已有恢复用例](../../server/internal/store/postgres/task_agent_tool_admission_recovery_integration_test.go)
  - **验证** 缺能力及空存储拒绝装配；Worker 改要求、恢复不重派发用例及隔离 PostgreSQL 原子准入用例通过。实际 Node DSH、隔离 PostgreSQL、模拟运行端的 [`TestCloudTaskSurvivesClientDisconnectAndPublishesItsPrivateWorkspaceView`](../../server/internal/worker/cloud_task_lifecycle_e2e_integration_test.go) 未通过；用原 `release` 文件对照也能复现，属于现有恢复链路问题。测试用检查点包装器未暴露步骤级 gate 接口；临时补齐后又观察到已决定的 gate 恢复时机、原调用检查点和内部 gate 消息来源需要联合处理。试验性修改已撤回，避免放宽审批与来源校验；修复后须重验批准、拒绝、撤权、新要求、重启及不重复派发，才能签收。
  - **后续修复入口** 让测试包装器转发 gate 能力；恢复已决请求时按原调用和原检查点校验期间的新要求，并对运行时生成的 gate 消息核对已持久化的决定及来源。覆盖租约续期和恢复时序，不能仅靠缩短测试租约或跳过来源验证使测试通过。

- [x] **I02（已完成，依赖 I01）按调用方收窄任务存储依赖。**
  - **接口** 在 `app` 按会话与消息、任务进度提交、操作账本拆出调用方实际使用的接口，沿用已有方法签名和 `TaskProgress`。Worker 继续使用已有 `TaskLeaseStore`，`TaskService` 组合自身确实需要的端口。
  - **修改** 迁移 `ConversationService`、Broker 和 `RuntimeToolExecutor` 的存储依赖。保留主会话、项目隔离及分页语义，由同一 PostgreSQL Store 实现各端口。任务创建与来源消息、进度与步骤及事件、审批登记保持各自现有原子事务。[TaskStore](../../server/internal/app/task_store.go) · [会话服务](../../server/internal/app/conversation_service.go) · [进度事务](../../server/internal/store/postgres/task_execution.go)
  - **验收** 会话服务可用只实现所需会话方法的测试替身。重复交办只建一项任务，旧租约不能提交进度，事务中途失败时步骤、待审记录和事件一起回滚。回归会话、任务租约及审批路径。
  - **验证** 会话替身不实现 TaskStore；会话、Broker、执行器相关 Go 回归通过。隔离 PostgreSQL 验证重复提交、旧租约和审批并发，并在事件写入处注入失败，确认步骤、审批、事件及状态全部回滚。

- [x] **I03（已完成，依赖 I02）明确工作区快照和候选发布接口。**
  - **接口** 在 `RuntimeToolExecutor` 的调用侧拟增 `TaskWorkspaceSnapshotReader` 和 `TaskWorkspacePublisher`，由 `WorkspaceSyncService` 实现。读取按授权的任务、工作区及固定版本返回清单和摘要。发布复用 `TaskWorkspacePublishCommand`、`TaskWorkspacePublishReceipt` 及原操作键。
  - **修改** 执行器通过接口读取基线、取得输出快照、提交候选、查回执和验证产物。目录访问、配额、块完整性校验留在工作区服务。保留项目授权、云电脑绑定、预期版本和提交时复查。回执持久化后若当前目录还在准备，续做沿用原操作键。[执行器](../../server/internal/app/runtime_tool_executor.go) · [发布服务](../../server/internal/app/task_workspace_publish.go)
  - **验收** 覆盖云电脑和无云电脑两条路径。基线过期或撤权时拒绝发布。同一操作和候选重放复用原回执，同一操作提交不同候选返回冲突。验证和打开产物使用回执指向的版本。复用发布并发、回滚和断线恢复用例。[已有发布用例](../../server/internal/store/postgres/task_workspace_publish_integration_test.go)
  - **验证** 本地接口替身验证固定版本和配额，项目权限撤销拒绝读取；隔离 PostgreSQL 云电脑/无云电脑发布、过期/撤权、回执重放、并发、回滚及版本固定产物用例通过。实际 Runtime 工具在产物提交故障后恢复，同一写入只执行一次。

- [ ] **I04（阻塞，依赖 I01–I03）本地集成与验收。**
  - 核对 Portal 装配和测试替身，运行相关 Go 回归，并在隔离 PostgreSQL 跑并发与恢复用例。用实际 `morde-pc` 从原会话发起工作区任务，检查同一操作只派发一次、重连后状态正确、能打开同一候选的产物。逐项记录结果和具体阻塞，只有实现与对应验收均通过才勾选。[Portal 装配](../../server/cmd/portal/main.go)
  - **当前验证边界** 已从源码启动实际 `morde-pc`，仅到登录界面，未从客户端发起或完成工作区任务；不能以客户端启动、合成模型或服务端集成测试代替 PC 签收。实际 Runtime 的产物提交故障恢复测试通过，验证写入不重派发，但不含真实 PC 交互。
  - **本地检查** 接口相关 App、Worker 定向 `go test -race` 和隔离 PostgreSQL 的准入、审批、回滚及发布恢复定向 `-race` 用例通过；`go vet ./...`、固定版本的 `make generate` 通过，生成代码无差异。`make cover` 通过，总语句覆盖率 45.1%；此运行未配置 PostgreSQL，数据库集成测试跳过，另由前述定向测试覆盖。固定版本的完整 `make lint` 报告 34 项现有问题，相对 HEAD 的增量检查为 0；完整 lint 不能记为通过。工作区并行变更期间全量 `go test -race -p 3 ./...` 有两项 Worker 模型调用启动超时，单独 `-race` 重跑通过，不能据此把全量运行记为通过；本轮未运行完整数据库 `make it`。其他改动同时触及 Broker 和 Worker 文件，需在共享工作区稳定后对最终合并内容重新跑完整门禁。
  - **阻塞与后续条件** 先解决 I01 已记录的步骤级审批恢复问题。本机未发现可用的本地真实模型服务；要在不外发文件的约束下完成 PC 验收，还需提供支持工具调用的本地模型服务，并准备与当前源码、迁移版本匹配的隔离 Portal、已授权且健康的工作区运行环境。随后从 PC 原对话发起任务、断线重连并打开同一候选产物。
