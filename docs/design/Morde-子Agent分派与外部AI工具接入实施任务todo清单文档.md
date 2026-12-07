# Morde 子 Agent 分派与外部 AI 工具接入实施任务 TODO

> 状态：实施清单；所有开发和真实端到端验收均未开始。本文不代表能力已接通。
>
> 来源：[详细设计](Morde-子Agent分派与外部AI工具接入详细设计.md) · [第二里程碑需求](Morde-第二里程碑需求文档.md) · [Orca 审核清单](Morde-Orca功能迁移审核清单.md) · [Hermes 实施状态](Morde-Hermes对话与复杂任务优化实施任务todo清单文档.md)。研究基线：本地 Morde `6df25a65dd4b`，实际开工时重新核对代码和已有未提交改动。

## 一、范围和已确认决定

- 服务端主 Agent 和 Morde 原生子 Agent 使用 DSH；用户授权的 macOS PC 可以连接 Codex、Claude Code，由 DSH 把具体子任务交给它们，并在原会话回收实际结果。本期至少完成这两种工具，普通问答不依赖 PC。
- 用户已确认：外部工具可以使用各自已登录的账号及模型服务，费用单独说明；产品允许按具体任务和授权范围外发文件及必要内容；首版先覆盖 macOS。连接工具不自动授权上传整个项目，第一里程碑文件夹同步仍由用户点击触发。Windows/Linux 的本机外部执行保持未启用，分别实现和验收后再开放。
- 现行 [AGENTS.md](../../AGENTS.md) 的 DSH 唯一 Runtime 表述与本机第三方执行者的第二里程碑需求存在已记录的冲突。T00 先统一约定：第三方在用户 PC 上运行，不伪称 DSH 子会话，也不引入新的 Morde 云端 Agent 循环；现行规则未统一前外部派发关闭。
- 外部工具与现有 Codex 历史会话同步是不同授权；任务执行不自动读取、同步或使用其他会话。文件、命令、联网、外发、审批和停止均须由实际运行边界落实。安全能力不能落实时只关闭受影响的外部派发，不阻断可独立完成的 DSH 工作。
- 不以本任务默认实施远端 Agent 服务、完整 Orca/Bot 迁移、自动推送或部署。Orca 审核清单的 A01 已记为“可以”；本任务涉及 Claude Code 的必要能力，但不因此视为批准 A02 的完整迁移或其他待审项目。`project/` 是研究副本，发布代码不能从该目录直接加载；选定组件须固定来源、版本和许可证并纳入实际打包。
- **已确认的预算口径**：新任务的模型 token 上限只约束 Morde 网关调用；外部工具的可获得用量与费用单独说明，不可取得时标为未知。用户明确要求覆盖全部执行者的总 token 或费用硬上限时，无法实际控制则暂停外部派发。现行 OpenAPI 将 `model_tokens` 描述为整个 Task 的上限，实施时须版本化区分预算范围，既有任务保持原合同，不能静默放宽；合同未更新前不按新口径开放外部执行。

## 二、研究结论与实施约束

| 核实对象 | 当前证据和结论 | 对清单的影响 |
| --- | --- | --- |
| DSH 委派 | `dsh_delegate` 现只接受标题、目标、工具子集及后台标记；Runtime 按固定字段校验，子会话使用父任务模型。子结果绑定 DSH checkpoint。[工具定义](../../server/internal/worker/cloud_dsh_executor.go) · [Runtime 校验](../../runtime/morde-cloud-runtime/src/engine.mjs) | 需要新增受权执行者选择和外部结果来源；旧调用无执行者字段时仍走 DSH，不能伪造外部子 checkpoint |
| DSH 上游插件 | 本地上游 `fcc0ad462172522aaf5c93a7b2e01f6b9f0b0159` 的 Codex/Claude Code provider 各自启动真实第三方进程，均是一次性运行，不能直接提供本方案要求的续接、逐次人工审批和完整进度；上游子 Agent 管理代码与 `dsh-v0.2.2-rc.1` 标签存在差异，不能仅凭同版号断定兼容。[Codex](../../project/deepseek-harness/packages/subagent/subagent-codex/README.md) · [Claude](../../project/deepseek-harness/packages/subagent/subagent-claude-code/README.md) · [锁定依赖](../../runtime/morde-cloud-runtime/package-lock.json) | T01 先核实复用，不能直接安装插件即宣称完成；Morde 的身份、审批和恢复仍须生效 |
| Orca | 本地参考副本为 `1.4.214`，提供 worker-start/show/read/stop 等能力；其文档说明部分工具默认跳过审批，worktree 不是权限沙箱。Claude 结构化接入已有 `canUseTool` 回调，但全权限模式会自动允许部分请求，不能当作 Morde 审批。本机副本无独立 Git 元数据、无 `node_modules`，本次未构建或运行 Orca。[启动合同](../../project/orca/src/shared/rpc-contract/orchestration/orchestration-worker-start-params.ts) · [权限默认值](../../project/orca/docs/site/content/docs/agents/supported.mdx) · [Claude 审批回调](../../project/orca/src/main/claude/structured/permissions/claude-structured-inbound-control.ts) | 按审核清单优先验证可复用功能组，固定可发布来源和版本，证明执行边界；不能直接把参考副本路径当运行依赖 |
| 现有 Codex 桥 | 现有 profile 授权要求 `read` 和 `live`，随后自动同步 profile 历史；命令必须先绑定已有 `codex_session`，支持发送、纠偏、中断和审批，但不能直接表达“先创建本次子任务会话”。[PC 桥](../../clients/desktop/harness/desktop/src/morde-codex.ts) · [API](../../server/internal/api/codex.go) · [表约束](../../server/migrations/00199_codex_sessions.sql) | 保留已有历史同步入口；任务执行使用单独授权与启动合同，不直接向现有会话注入，也不能仅给旧命令增加类型就解决启动问题 |
| 持久化与隐私 | 现有 `codex_commands.payload`、`codex_events.payload` 是 JSON 字段，迁移注明镜像记录无自动 TTL；现有 DSH 子消息和任务详情有加密封装。[Codex 表](../../server/migrations/00199_codex_sessions.sql) · [加密消息](../../server/internal/app/agent_sessions.go) | 外部任务包和结果不能被假定已加密；新路径必须明确密封、访问、保留和删除，不能把敏感内容直接塞入旧 Codex 明文字段 |
| Task 身份与活动 | `task_steps.agent_session_id` 外键指向 DSH 会话，当前活动筛选通过已知 Agent Session 校验。[外键](../../server/migrations/00194_task_execution_activity.sql) · [活动筛选](../../server/internal/app/task_activity_records.go) | 外部执行要有真实的执行尝试/来源身份；修改活动投影时不能给它伪造 DSH Session 或 checkpoint |
| 现有审批栅栏 | `newPendingApproval` 要求有效运行实例及版本栅栏；当前规则只列 Host、MCP、Workspace 等类型，MCP 已有显式的连接器版本映射。[审批构造](../../server/internal/app/task_execution_helpers.go) · [MCP 映射](../../server/internal/app/cloud_dsh_mcp.go) · [审批类型](../../server/internal/domain/task/types.go) | T07 须为 PC 安装实例、执行尝试及授权版本建立明确的栅栏和动作类型；不能把一个普通 Codex 接收回执当作 Morde 的审批或假装是云端 Host |
| 活动时间 | T27 的 Task 活动计时绑定 Worker lease；Worker 等待期间并不会自然计入独立 PC 进程的运行时间。[Task 计时](../../server/internal/store/postgres/task_execution.go) | T08 必须确定并测试 PC 正在执行、Worker 释放租约、两者并行和结果未知时的硬时限，不能宣称现有计时已覆盖 |
| macOS 限制 | 本机 macOS `27.0.1` 上，用临时夹具测试 `sandbox-exec`：允许文件可读，指定隔离目录读/写、子进程读取和本地环回网络连接均被阻止；仅是小范围原型。系统手册将 `sandbox-exec` 标为弃用。Apple 文档说明用户选定目录的动态权限与子进程权限传递需要单独处理，且不能直接假定任意外部可执行程序可在 App Sandbox 内运行。[Apple 文件权限](https://developer.apple.com/documentation/Security/accessing-files-from-the-macos-app-sandbox) · [Apple 子进程继承说明](https://developer.apple.com/library/archive/documentation/Miscellaneous/Reference/EntitlementKeyReference/Chapters/EnablingAppSandbox.html) | T01/T05 必须实测真实工具、动态目录授权、进程树和出口；不得将弃用命令或本次原型直接认定为可发行方案 |
| 工具版本 | 本机 `codex --version` 为 `0.174.0-alpha.17`；`claude` 不在当前 PATH，未检查其登录状态。上游 DSH Codex provider 固定的 CLI 与本机版本不同。[上游包](../../project/deepseek-harness/packages/subagent/subagent-codex/package.json) | 真实工具兼容、账号和 Claude 可用性未验证，不能从已安装 CLI 或上游 README 推断端到端通过 |

## 三、接口变化与所有权

以下接口名和路径是本次实施的**拟新增/拟调整合同**，不是现状。T00 固定请求与版本后，T02–T10 分别实现；HTTP 的最终定义、调用方和测试在同一变更中同步 [OpenAPI](../../server/openapi/portal.yaml)。

| 接口及位置 | 目标变化、调用方和边界 | 归属 |
| --- | --- | --- |
| `dsh_executor_list`，拟新增模型侧工具 | 按当前用户、Task、修订和授权分页返回可用执行者摘要、能力及不可用原因；目录绑定版本，执行前复验。保障与其他工具共用定义上限时不会静默消失 | T04 |
| `dsh_delegate(..., executor_id?)`，已有工具拟扩展 | 指定受权目录中的执行者；缺字段保留原 DSH 行为。外部任务以后台句柄派发，旧 checkpoint 使用旧 schema，不得静默重放为外部执行 | T04 |
| `dsh_job_list/get/output/message/cancel`，已有工具拟扩展 | 继续读取原生 DSH checkpoint；外部尝试则核验 Task/修订/父调用/执行回执。补充信息区分受理、转交、已应用和未知；停止以实际回执为准 | T04、T07、T09 |
| DSH IPC 的外部派发帧，拟新增 | 单独表达外部执行者、派发身份和后台句柄；原 `child_create/child_settle` 仍只代表 DSH 子会话。重复请求使用同一身份，协议不兼容时 fail-closed | T04 |
| `GET/POST /api/agent-executors/connections`、`DELETE /api/agent-executors/connections/{id}`，拟新增 | PC 按当前登录用户及安装实例创建、列出、撤销工具执行授权；请求包含工具类型、可核对的本机配置引用及授权范围，不含凭据。已配置、已授权和真实可用分别返回 | T02、T03、T10 |
| `POST /api/agent-executors/commands/claim`、`POST /api/agent-executors/commands/{id}/result`，拟新增 | 指定安装实例领取/回告启动、消息、停止等命令；绑定 Task 修订、尝试、授权版本和幂等键。领取超时或回包丢失不自动重新启动 | T02、T03、T06 |
| `POST /api/agent-executors/attempts/{id}/events`，拟新增 | 指定 PC 上报本次尝试的实际进度、问题、回执和终态；按来源事件去重、限制内容并在事务内推进现有 Step。旧修订或其他安装实例被拒绝 | T02、T03、T06、T09 |
| `POST /api/tasks/{id}/approvals/{approval_id}/responses`，已有接口拟复用 | 外部工具的逐动作审批绑定当前尝试、目标、动作、参数摘要及有效版本；用户决策与工具接收回执分开；无权或过期时不执行 | T07、T10 |
| `GET /api/tasks/{id}`、`GET /api/tasks/{id}/activity`，已有接口拟扩展投影 | 显示外部执行者、所在 PC、状态、可访问结果及缺口；外部活动的来源身份不能冒充 DSH Session，按账号、任务、修订逐页授权 | T09、T10 |
| PC 的 `morde:agent-executor-*` IPC，拟新增 | 只向可信 PC 设置页开放选择工具、授权目录、撤权和状态；主进程负责本机操作，不把路径、凭据或本机执行权限暴露给任意页面 | T06、T10 |
| `Task.Budget/Usage`，已有合同拟调整 | 版本化记录预算适用范围：新任务的 `model_tokens` 只约束 Morde 网关，外部用量及费用分别展示；历史任务仍按原合同。明确要求总硬上限但不能落实时不派发；活动时间、工具调用等硬限制仍须实际拦截 | T00、T08 |

## 四、可执行任务

- [ ] **T00（未开始）统一 Runtime、授权与预算合同**
  - 修改：[AGENTS.md](../../AGENTS.md)、[Runtime 约定](../../runtime/morde-cloud-runtime/AGENTS.md)、[详细设计](Morde-子Agent分派与外部AI工具接入详细设计.md)及相关 Harness/Hermes 问题记录；实施时同步本清单。明确 DSH 是 Morde 云端唯一 Runtime，本机外部工具是其自身 Runtime 下的受控执行者；用户确认各自账号、费用独立说明、受权文件可外发、首版 macOS。
  - 接口：固定第三节的执行者能力、派发尝试、外部事件、回执及审批合同；设计可持久化且可由客户端识别的预算范围/版本，明确旧任务原有总 token 语义，新任务的 `model_tokens` 为 Morde 网关累计输入输出上限，外部用量与费用另列。OpenAPI、任务创建和展示必须同步新口径；是否需要迁移或新增字段由实现验证确定，不能靠提示词隐式区分。授权不等于外发全部文件；需受限处理的任务不能因连接而放宽。
  - 验收：逐项对照现行规则、用户决定、详细设计、OpenAPI 和实施清单，冲突有事实和归属；旧任务行为与新任务预算覆盖明确。旧任务或用户明确要求覆盖所有执行者的硬总限额时，无法确保执行的外部工具不得被派发。外部执行默认关闭；T01–T10 的限制与入口就绪后仅在受控测试中启用，T11 实际验收通过后按现有发布规则开放。

- [ ] **T01（未开始，依赖 T00 的执行边界）验证并选定本机执行组件**
  - 修改：本清单的问题及验证记录，必要时仅在本机临时目录建立隔离验证夹具；不引入生产依赖。按 [Orca 审核清单](Morde-Orca功能迁移审核清单.md)先验证已选功能组的整体接入，再比较现有 Codex 桥和 DSH 上游 provider。核对 Codex/Claude 的会话启动、原生账号、问题/审批、补充、停止、重连、结果、macOS 打包、权限继承和实际成本可见性。
  - 决策：Orca 的已选功能组若通过本机鉴权、真实权限/审批、启动/停止/恢复、打包和许可证验证，则优先接入；否则评估以现有 Codex 桥及 Claude 官方 SDK/协议适配完成同一必需合同，不能自建第三方 Agent 循环。DSH 上游一次性 provider 若无法提供所需交互与权限，只保留可验证的复用部分。固定最终来源、版本/提交、依赖和适配边界；不能以未构建的 `project/orca` 或未验证的插件作为运行依赖。已批准的完整功能组若无法保留，先逐项说明缺失、影响及替代方案并请用户决定；不能把部分能力标成完整迁移。
  - 验收：隔离夹具覆盖启动身份、异常和停止路径；替身只证明合同，选定的生产路径还须验证真实工具和目标 macOS 版本。组件或安全机制无法验证时对应外部执行保持关闭，并记录具体阻塞；不阻塞与之无关的 DSH 工作。

- [ ] **T02（未开始，依赖 T00）持久化连接、外部尝试与事件**
  - 修改：`server/internal/domain/task/`、`server/internal/app/` 中拟新增的执行者端口、`server/internal/store/postgres/` 对应实现与下一号必要迁移；相关 Store 集成测试。唯一写入边界为服务端领域、应用端口和数据库结构，不修改 PC 或 DSH Runtime。
  - 实现：以 Task/修订/父 DSH 会话/父调用为唯一委派身份，关联 Step、尝试、PC 安装实例、工具连接、授权版本和外部运行回执；同一逻辑调用只创建一次，重试不新增执行。Task/Step 保持唯一业务状态；外部尝试有独立来源但不虚构 DSH Session。终态回执与现有 Task 等待事件原子关联；先有终态、后登记等待时仍须发现已提交结果，避免丢失唤醒。任务包、消息和结果按现有 Sealer/AAD 保护，明确大小、保留、删除与逐次读取授权，不写入旧 `codex_commands.payload` 的明文路径。
  - 验收：隔离 PostgreSQL 覆盖并发创建、同键同参/异参、跨用户/设备/项目、授权撤销、旧修订迟到、事务崩溃、重复事件和结果早于等待登记；验证敏感正文不出现在新明文字段，失败不推进 Step。迁移使用新增版本，不改既有已发布迁移。

- [ ] **T03（未开始，依赖 T02）接通服务端连接和 PC 命令接口**
  - 修改：`server/internal/api/` 拟新增执行者路由、`server/cmd/portal/` 装配、`server/openapi/portal.yaml` 与对应 API 测试；调用 T02 的强类型应用端口，不在 Handler 直接访问数据库。
  - 实现：按第三节提供连接创建/查询/撤销、指定安装实例领取命令、回告及事件接口；PC 身份来自现有认证主体，不能信任请求体中的安装 ID。查询和写入均重验用户、连接、项目、授权版本与任务修订；旧 Codex 历史接口保持原语义。
  - 验收：实际 HTTP 合同测试覆盖有效与跨账号/安装实例请求、撤权竞争、重复领取/回告、超限载荷及错误码；OpenAPI、响应集合和旧 Codex API 回归一致。

- [ ] **T04（未开始，依赖 T02、T03）让 DSH 发现和派发受权执行者**
  - 修改：`server/internal/worker/cloud_dsh_executor.go`、`cloud_dsh_session_tree.go`、`cloud_dsh_jobs.go`、相关 Worker 测试，以及 `runtime/morde-cloud-runtime/src/engine.mjs`、`src/ipc.mjs` 和 Runtime 测试；本任务独占这些文件，后续 T07/T09 顺序衔接。
  - 实现：按第三节增加有界、可分页的执行者目录，按显式指定、可用性、能力和授权筛选；新委派带 `executor_id` 时走外部派发，外部执行统一使用后台句柄及现有持久 Task 等待/事件机制，等待时释放 Worker，完成后唤醒。缺字段与旧 checkpoint 保持 DSH 路径；服务端在目录展示及实际派发分别复核。主 Agent 只收到必要子结果，不注入其他会话历史。
  - 验收：定向模型/Runtime 回归覆盖 DSH 和两种外部候选、用户指定不可用、未授权和目录版本变化、工具数量上限、旧 schema 恢复、后台不阻塞独立任务；未知派发不重启。运行 Runtime 测试及 `server/internal/worker` 对应回归。

- [ ] **T05（未开始，依赖 T01）实现并验证 macOS 执行边界**
  - 修改：`clients/desktop/harness/desktop/mac/` 下拟新增受控执行组件及 `src/morde-agent-sandbox.ts`、专属测试和必要的打包/签名配置；不改动现有会话同步逻辑。选择经 T01 验证、适合目标发行方式的 macOS 隔离机制；`sandbox-exec` 原型不作为已定生产方案。
  - 实现：以实际生效的文件/目录、子进程、命令、网络和凭据边界执行；动态用户选定目录的授权要能传递给目标进程且可收回。分别限制只读/可写、可联网/禁止外发，并清理第三方自动加载的高权限配置、未受权的工具和绕过审批参数；用户允许的文件外发只到本次授权目标。
  - 验收：使用隔离样例实测允许访问、目录外读写、软/硬链接、子进程、继承句柄、网络出口、凭据及撤权；真实 Codex/Claude 进程也须通过其声称支持的边界。无法证明某项限制时不开放对应能力。记录实际签名、OS、工具版本及未覆盖项。

- [ ] **T06（未开始，依赖 T01、T03、T05）接入本机 Codex 与 Claude Code**
  - 修改：`clients/desktop/harness/desktop/src/morde-codex.ts`、`morde-core.ts`、拟新增的 `morde-agent-executor.ts` 和 Claude 适配模块、专属测试与选定依赖/打包清单；与 T10 顺序修改 `morde-main.ts`、`morde-preload.ts`。不改变既有 Codex 会话镜像授权含义。
  - 实现：对工具分别发现安装、版本和登录状态；在用户授权后创建独立任务会话，持久绑定服务端尝试和本机启动回执，连接 T03 的领取与事件。使用用户各自的账号，传递最小任务输入与授权资源；不读取其他历史会话。适配器明确声明补充、审批、停止、续接和用量是否支持。
  - 验收：本机替身覆盖创建后回包丢失、不同 profile、旧会话不读取、命令去重、版本不兼容、无登录和撤权；在具备真实工具及授权时分别验证实际 Codex 与 Claude Code。真实工具不可用则标阻塞，不以替身通过冒充完成。

- [ ] **T07（未开始，依赖 T04、T06）接通补充消息、审批和停止**
  - 修改：现有 `server/internal/app/task_service.go`、任务审批/Broker 与 Store 的必要部分，按 T04/T06 已有接口顺序修改 Worker 和 PC 执行器；对应 API、Worker、PC 与 PostgreSQL 测试。第三方工具提示只通过既有任务审批/提问入口转给有权用户。
  - 实现：扩展现有审批动作类型和栅栏映射，明确绑定 PC 安装实例、连接授权版本及外部尝试，不伪造云端 Host；审批绑定 Task 修订、动作、目标和参数摘要，批准不扩大权限，也不代替后续动作的审批。补充消息区分已受理、已转交、已应用和未知；停止/撤权先持久化并阻止新动作，再中断指定进程及受管子进程，等待实际回执。
  - 验收：两项并行工作仅指定一项收到消息或停止；审批拒绝、过期、修订变化、撤权和重放时未授权动作实际次数为零；PC 离线或进程未确认退出时保持未知。工具无法逐次审批的场景不派发需要该能力的任务。

- [ ] **T08（未开始；依赖 T00、T02、T04–T07）落实预算与截止时间**
  - 修改：`server/internal/domain/task/types.go`、`server/internal/app/task_execution_helpers.go`、预算准入及 `server/internal/store/postgres/task_execution.go`/模型账本必要部分，必要迁移、OpenAPI、PC 截止时间控制和测试；与 T02/T03/T05/T06 顺序整合。
  - 实现：按 T00 的版本化合同，新任务的模型 token 上限只控制 Morde 网关调用；外部账号可取得的用量和费用单列，未知不得填零。旧任务继续执行原有整个 Task 的 token 语义；旧任务或用户要求覆盖外部工具的硬总限额但无法落实时不派发。同步 OpenAPI、任务创建/读取、预算展示和服务端准入；排队和等待用户不计活动时间，PC 实际执行与云端并行时按同一 Task 的实际活动区间去重结算，不因 Worker 释放 lease 漏计或重复计时。PC 在断连时也须按已授权的本机截止时间约束受管进程树；对工具次数、总时限及离线运行的硬限制分别验证，不能控制的条件不伪称已受控。
  - 验收：覆盖新旧合同并存、新任务网关超限拦截、旧任务或用户要求的外部硬总限额无法落实时不派发、可落实时按限额拦截、外部费用/用量未知的展示、两个外部工作并行、Worker 等待/重启、PC 断线和截止后的真实停止；并发预留不超限，无法确认已停止时保留未知。跨 Task/阶段总预算仍受 Hermes T23 前置条件约束。

- [ ] **T09（未开始，依赖 T02、T04、T06–T08）回收结果并投影任务动态**
  - 修改：`server/internal/worker/cloud_dsh_jobs.go`、`cloud_dsh_session_tree.go`、`server/internal/app/task_activity_records.go`、任务详情和终态回告的必要调用方，以及相应 Store/Worker 测试；与 T04 顺序修改共享文件。
  - 实现：外部回执绑定原 Task、修订、Step、尝试、来源及结果摘要，按同一业务结果合同返回状态、结论、产物、依据和缺口；父 checkpoint 中匹配的已提交结果作为消费回执。活动接口增加真实外部来源和执行者投影，不创建虚假 DSH checkpoint；本地结果只在受权设备可用时显示可访问状态。对外部自报与独立验证分别标记。
  - 验收：结果完整、部分、失败、取消、未知、截断及来源不匹配均如实投影；通知重复、迟到旧修订和父会话重启不重复交付。不同用户、任务和执行者的活动分页/撤权隔离通过；无法核验的结果保留缺口。

- [ ] **T10（未开始，依赖 T03、T06、T07、T09）提供 PC 入口和原会话体验**
  - 修改：`clients/desktop/harness/desktop/src/morde-main.ts`、`morde-preload.ts`，PC 内嵌界面 `web/portal/src/routes/Connections.tsx`、`Codex.tsx`、`Assistant.tsx` 及 API 类型、对应测试；如服务端投影变化影响 iOS，最小同步 `clients/nanoMuse/android/src/ios/Morde/` 的消息/任务读模型与测试。复用统一 UI 规范，不新增普通用户独立 Web 端。
  - 实现：PC 连接设置展示 Codex/Claude 的电脑、账号标识、可用性、资源与动作授权、外部费用说明及撤销；普通用户从原会话看到实际执行者、进度、问题、审批、结果和未验证项。PC 桥仅信任指定窗口和页面，不因新增入口扩大其他页面本机权限；历史同步与任务执行入口分开。
  - 验收：真实 `make pc` 从客户端入口连接、授权、交办、查看与停止；检查未安装/未登录、不可用、撤权、PC 离线及本机文件位置。iOS 按现有合同读取同一授权会话；不得以 iOS 或独立 Web 代替 PC 验收。

- [ ] **T11（未开始，依赖 T00–T10）完成故障注入、真实闭环与发布前回归**
  - 修改：服务端/Runtime/PC 对应集成测试与本清单验证记录；源码修复回到所属任务，不用测试捷径绕过鉴权。固定 Morde 候选、迁移、DSH、macOS、执行组件、工具版本、账号、预算、目录和授权，保留可复现测试数据与结果。
  - 验收：实际 `morde-pc` 分别由 DSH 派发真实 Codex 和 Claude Code 子任务；两工具对独立工作并行、冲突写入隔离、用户中途纠偏/停止、原会话汇总与证据核验。按详细设计 F01–F06、P01–P07、R01–R07 覆盖撤权、跨账号、未授权目录、允许和禁止外发、预算、PC 断线、进程强杀、重复命令、未知回执和旧 checkpoint。涉及文件外发的真实测试须使用用户已授权的测试对象与目标；当前编写清单不执行该动作。
  - 回归：服务端执行项目规定的 `go test -race ./...`、`make lint`、`make generate` 与构建；Runtime 和 PC 执行各自测试及类型检查；PC 必须从实际客户端入口验收。隔离 PostgreSQL、真实工具或账号不可用时记录 `BLOCKED/NOT_RUN`，不以构建、模拟或单项测试代替完整验收。完成后更新相关设计、既有 TODO 和本清单验证记录。

### 执行顺序与文件冲突

T00 固定合同；T01 在不改变用户环境的前提下验证候选，T02/T03 落服务端账本和 API。T04 的 DSH/Worker 与 T05 的 macOS 执行边界在合同固定后可以并行；T06 等 T03/T05 后接本机工具。T07–T09 按序整合消息审批、预算和结果，T10 接客户端，T11 统一验收。

凡共用 `cloud_dsh_session_tree.go`、`cloud_dsh_jobs.go`、`task_execution.go`、`portal.yaml`、`morde-main.ts` 或 `morde-agent-executor.ts` 的任务必须按上面的依赖顺序交接，不由多个任务同时写同一文件。任务编号只划分实现责任，不代表可单独发布：涉及 HTTP、状态机或跨层签名时，必须在同一集成变更中同步 T03/T06/T10 等契约、实现、调用方和测试；T07 的审批及 T08 的预算变化也要同步相关客户端，未完成前保持功能关闭。`project/` 只读；新增代码、测试和迁移各自归所属任务，不抢占已有 Hermes 清单的未完成项。

## 五、问题记录与研究验证

- **P1 Runtime 规则冲突**：现行“主 Agent 和子 Agent 均遵循 DSH Runtime”与第二里程碑本机 Codex/Claude 需求字面冲突；用户已确认允许本机工具各自账号，T00 更新规则时明确云端与本机的界线，不能提前宣称冲突已消除。
- **P2 Task 模型预算口径已由用户确定，合同待实施**：新任务的 `model_tokens` 只约束 Morde 网关，外部用量和费用独立说明；现行 OpenAPI 写的是整个 Task 的 token 上限，而当前账本只核算网关调用。T00/T08 须先版本化并同步接口、显示和测试，历史任务保持原合同；要求总硬上限但无法落实时外部派发保持关闭。
- **P3 真正的 macOS 隔离尚未验收**：本地临时样例只能证明指定拒绝规则在样例中生效；不能证明未签名 Electron、第三方完整进程树、用户选定目录、真实模型网络与逐次审批都可安全运行。T01/T05 必须验证，未通过不得启用相应任务。
- **P4 现有 Codex 存储和同步不能直接复用为新任务合同**：现有 profile 连接触发历史同步，命令需要已有会话且正文为 JSON 存储。T02/T06 分别处理受限持久化、独立会话和授权；旧镜像功能不被悄然改写。
- **P5 活动时间和事件来源**：现有 T27 根据 Worker lease 计时，现有活动按 DSH Session 关联；外部 PC 运行与来源必须由 T08/T09 单独接通并回归，不能靠伪造 Session 或继续持有空闲 Worker 掩盖缺口。
- **P6 真实工具与 Orca 未验证**：本机可找到 Codex CLI；Claude CLI 不在当前 PATH。本地 Orca 缺依赖和独立 Git 元数据；尚未构建、联网登录、启动真实子任务或验证费用。T01/T06/T11 记录可用条件和阻塞，不能将参考源码作为验收证据。

**本轮只读/本地研究，2026-12-07：**

1. 只读取本地 Morde、DSH、Orca 和 Claude SDK 参考源码，以及公开的 Apple 文档；未发送项目文件或启动第三方 Agent。Orca 本地 `package.json` 的 SHA-256 为 `cc37720514bacd31b5b1ba8ac17db38fa1dc756fd6304373aa9da072c5c03abc`，用于识别本次无独立 Git 信息的参考副本，不代替上游发布版本核验。`sandbox-exec` 临时本地夹具的允许读取、目标目录拒绝读写、子进程拒绝读取、环回连接拒绝均通过；profile 使用 `allow default` 加指定拒绝，不能证明完整安全沙箱，也未验证实际工具集成。`man sandbox-exec` 标记该命令已弃用。
2. `GOPROXY=off GOSUMDB=off go test ./internal/app -run '^(TestCodexProfileConnectionRequiresClientAndExactReadLiveGrant|TestCodexCreateCommandUsesIdempotencyFingerprint|TestAgentChildSessionMessageSealsIdentityAndDeduplicatesOperation|TestAgentChildSessionMessageClaimAndReceiptRequireCheckpointIdentity)$' -count=1 -v`：4 项通过。
3. `GOPROXY=off GOSUMDB=off go test ./internal/worker -run '^(TestCloudDSHDelegateToolsAreRestrictedToParentDefinitions|TestCloudDSHExecutorRunsAndSettlesPersistedChildSession|TestCloudDSHExecutorBackgroundJobListStatusAndBoundedResult|TestCloudDSHJobGetPreservesPartialFailedWaitingCancelledAndUnknownStatuses)$' -count=1 -v`：4 项通过。运行时有本机 macOS 链接版本警告；测试使用既有替身，不能代表真实外部工具、隔离 PostgreSQL 或 PC 端验收通过。
