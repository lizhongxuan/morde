# Morde 参考 OpenMausBot 的能力移植与优化实施任务清单

> 状态：进行中。来源为 [Morde 参考 OpenMausBot 的任务与对话能力移植设计方案](Morde-OpenMausBot能力移植与优化设计方案.md)。本文基于 2026-12-07 本地 Morde 源码编写；接口路径是实施建议，不表示已有实现。实施前按当时的代码、OpenAPI 和既有 TODO 再核对，完成一项时记录候选版本、环境及可复核的验证结果。

## 范围与共用约束

覆盖外部事件、条件监控、任务运行与恢复、子 Agent、等待与跟进、文件版本恢复，以及会话分支、技能导入共享、通用密钥库、本机和本地 VM 控制。服务端、PC、iOS 分别交付；后台 Web 只做确有需要的管理入口，不作为普通用户客户端。

- Task、DSH 会话、检查点、操作账本、原会话交付与 Schedule 继续是各自的事实来源。触发记录、监控记录和恢复操作只保存自身状态及关联身份，不复制 Task 执行状态；只用 DSH 作为云端 Agent Runtime。
- 复用 [消息处理与长任务实施清单](Morde-Hermes对话与复杂任务优化实施任务todo清单文档.md) 的 T14、T17–T19、T22–T24、T27、T28。T14、T17–T19、T24 仍有未完成验证，T23/T28 未开始，T22/T27 已完成的范围以原清单为准；本清单不重复实现其预算和回执机制，也不改变原任务状态。跨阶段预算和自动续额必须等 T23/T28 各自完成后才能宣称可用。
- 现有设备 Hub 已有截图、文件读取和命令等合同，但已有工具和协议不等于指定 PC/VM 的完整观察、输入、接管和撤权链路已经接通。现有 Task wait 已有存储和到期复查，但当前未找到生产代码调用 RecordTaskWaitEvent。
- UI 统一遵循项目约定的 Ice Cream Blue 规范；普通用户界面在实际 morde-pc 和原生 iOS 分别交付、验证。PC 验收优先执行 make pc 并操作真实客户端，不以浏览器或独立普通用户 Web 替代。任务动态与对话保持并行视图，不新增消息到任务动态的跳转按钮。
- HTTP、跨层合同、状态或表结构变更，须在同一实现变更中同步 [OpenAPI](../../server/openapi/portal.yaml)、迁移、服务实现、调用方、测试和相关文档。服务端采用 [server/AGENTS.md](../../server/AGENTS.md) 指定的 Gin、pgxpool、goose 与分层约束。
- 新增或升级 DSH 插件前核对当前已接入组件、上游插件、版本兼容及许可证；固定依赖版本并回归会话、检查点、取消和恢复。上游 schedule、agent-team、skill-filesystem 的 Host 级存储、共享工作区或自动扫描不能绕开 Morde 的用户隔离与授权。直接复制 OpenMausBot 代码时逐文件检查许可证和 NOTICE；优先移植行为。
- PC 本地文件夹同步继续由用户点击触发，单向同步到该用户固定的默认云电脑；恢复不反向修改本地文件、不自动发起同步。范围外文件或外部系统不因快照存在而被宣称可恢复。

## 实施顺序

1. OM01–OM03 接好既有 Task、子 Agent 和可信等待事件。事件创建类工作与条件探测可并行推进，不必等待 T23/T28；跨阶段预算及自动续额以原清单为前置。
2. OM04–OM10 完成事件接收、监控与到时跟进，OM11 接入 Agent 自然语言调用。一次性跟进复用现有 Schedule；仅当用户明确要求持续关注时建立重复监控。
3. OM12–OM17 完成扩展服务、指定设备执行及受控工作区恢复点；OM18 在解决 Host 恢复合同冲突并证明写入隔离后实施。
4. OM19–OM23 分别完成 PC 和 iOS 的可用入口；OM24 用同一候选版本完成跨层与跨端验收。各任务状态为“未开始 / 进行中 / 待验证 / 完成 / 阻塞”，实现和该项验收均完成才勾选。

不同任务可并行，但共享的 OpenAPI、数据库迁移、Worker 装配、PC 的 Assistant.tsx 及 iOS 的 MordeApp.swift 需串行合并；每个任务对自己的接口、调用方和测试负责，不能用未合并的临时合同当作最终依赖。

主要依赖如下；PC/iOS 的每个入口只等待对应服务，不必等待图中所有功能。完整依赖以各任务为准。

```mermaid
flowchart TD
    A["OM01：任务身份与恢复"] --> B["OM03：可信等待事件"]
    A --> C["OM02：子 Agent 协作"]
    B --> D["OM05：Webhook 派发"]
    A --> G["OM04：事件配置"]
    G --> D
    D --> E["OM06：应用事件接入"]
    A --> M["OM07–08：监控与探测"]
    M --> N["OM09：监控后续动作"]
    B --> N
    B --> F["OM10：到时跟进"]
    N --> H["OM11：Agent 工具"]
    F --> H
    A --> I["OM15：设备授权合同"]
    I --> J["OM16：PC / VM 执行"]
    M --> J
    A --> K["OM17：文件基线与普通恢复"]
    K --> L["OM18：Host 受控恢复"]
    D --> U["OM19–23：对应的 PC / iOS 入口"]
    E --> U
    N --> U
    F --> U
    H --> U
    J --> U
    L --> U
    X["OM12–14：分支、技能与密钥"] --> U
    C --> Z["OM24：联合验收"]
    U --> Z
```

## 主要接口与状态合同

以下是拟落地合同，方法、路径和字段须在实施时核对既有路由并写入 OpenAPI；新增接口均为**拟新增**，现有接口按所述范围扩展。所有管理接口按当前账号及项目/会话授权，创建或产生副作用的请求携带稳定幂等键：相同键和相同请求关联同一业务结果，不同请求返回冲突。一次性密钥只在首次成功响应中展示；响应丢失或重复请求只返回状态，需要时通过轮换取得新密钥。下述 ID 均由服务端生成或在受权范围内校验，不能作为授权本身。

| 接口 / 调用 | 变化及调用方 | 关键结果与限制 | 归属 |
|---|---|---|---|
| 内部 Task 来源与操作回执 | 现有 Task 创建、Worker、Broker 扩展来源身份、预期修订和恢复查询；事件/监控/跟进调用 | 以来源配置和发生身份关联唯一 Task 或会话记录；已派发但结果未知时先对账，不自动重做 | OM01、OM05、OM09、OM10 |
| 内部等待事件 | 扩展 app 层受权端口调用既有 RecordTaskWaitEvent；Webhook、监控和跟进作为可信生产者 | 输入包含 owner、Task、当前修订、wait_seq、允许的 event_type、稳定 event_id 和来源授权版本；只有精确匹配的等待可变为可消费 | OM03、OM05、OM09、OM10 |
| POST/GET /api/event-triggers；GET/PATCH/DELETE /api/event-triggers/{id}；POST /api/event-triggers/{id}/actions；GET /api/event-triggers/{id}/deliveries | 已由 OM04 接入 Portal API；PC/iOS 后续提供配置和记录界面。创建/更新提交会话、来源、过滤、预设目标、动作、资源范围、有效期；actions 为启停和轮换 | 返回配置版本、状态及安全的投递摘要；密钥仅创建/轮换时返回一次。使用预期版本防并发修改；不回显载荷或密钥 | OM04、OM19、OM22 |
| POST /hooks/{trigger_id} | 拟新增公开入站地址；外部发送方提交原始请求体、稳定投递 ID 和签名，认证独立于管理会话 | 落库后返回 202 和接收身份；鉴权失败、缺 ID、过大、冲突、超限或不可持久化不派发；同一投递不重复产生工作 | OM05 |
| 应用事件适配器 pull / commit / ack | 拟新增内部连接器调用；Worker 拉取已授权应用的事件及游标 | 接收记录和游标持久提交后才 ack；稳定来源身份、断线重投与无法确认遗漏均有明确状态 | OM06 |
| POST/GET /api/monitors；GET /api/monitors/{id}；POST /api/monitors/{id}/actions；GET /api/monitors/{id}/observations | 拟新增；PC/iOS 提交目标、条件、截止、动作；actions 支持停止和受权恢复 | 返回监控版本、下次检查、最近有界证据和未满足/不可检查/满足/到期/停止等状态；服务端配置频率及配额 | OM07–OM09、OM19、OM22 |
| 现有 Schedule 创建与到期处理 | 增加一次跟进的来源会话、关联 Task/修订、发生身份和交付目标；PC/iOS 与现有 morde_schedule_create 工具调用 | 到期仅执行用户选定的一种动作；可恢复等待才唤醒，否则按已授权目标创建唯一后续 Task 或暂停 | OM10、OM11、OM19、OM22 |
| morde_monitor_create / list / stop | 拟新增 DSH Broker 工具；主 Agent 根据用户要求提交与监控 API 相同的目标、条件和动作 | 返回受权配置与状态，不返回密钥或扩权；目标或授权不清楚时请求用户补充 | OM11 |
| POST /api/conversations/{id}/forks；POST /api/projects/{id}/conversations/{conversation_id}/forks | 拟新增；PC/iOS 传锚点消息、可见版本和幂等键 | 返回独立会话及来源关系；读取时再次校验源授权，锚点后历史和在途任务不复制 | OM12、OM20、OM23 |
| POST /api/skill-imports/preview；POST /api/skill-imports；GET /api/skills；POST /api/skills/{id}/actions；POST /api/skills/{id}/shares；DELETE /api/skills/{id}/shares/{share_id} | 拟新增；PC 用已授权上传的文件清单和目标创建预览，确认后保存；PC/iOS 列表、启停及指定项目或成员共享/撤回。文件上传沿用现有 personal-data/uploads，如需扩展在同一合同内处理 | 返回限时预览、摘要、版本及分享状态；过期预览、资源变化或无权返回冲突/拒绝，默认停用且不扩大工具授权 | OM13、OM20、OM23 |
| GET/POST /api/vault/secrets；PUT/DELETE /api/vault/secrets/{id} | 拟新增；PC/iOS 创建、轮换、撤销和查看元数据；受权 Broker 内部按目标/用途取值 | GET 不返回密钥明文；按用户、密钥和版本绑定密文及审计，禁止将明文交给模型或任意终端 | OM14、OM20、OM23 |
| Hub 目标、动作及回执 | 扩展现有 Hub 设备协议及 Broker，不另建 Agent 循环；PC 执行器和 VM 受权节点调用 | 绑定账号、安装、目标、Task/修订、授权版本和操作身份；区分成功、失败、离线、拒绝、未知 | OM15–OM16、OM21、OM23 |
| 现有 /api/workspaces/{id}/diff 和 /restore；拟新增 POST /api/workspaces/{id}/host-restores、GET /api/workspaces/{id}/host-restores/{operation_id}、POST /api/workspaces/{id}/host-restores/{operation_id}/actions | 无 Host 绑定历史且满足既有条件时沿用现有恢复；电脑绑定目录由新增操作处理；PC/iOS 提交目标版本、范围、预期当前版本和用户确认，查询/对账使用同一操作 ID | 现有恢复仅限 owner Portal 会话且拒绝 live 目录为权威来源的 revision 写入；新流程返回各阶段和逐路径回执，无法证明隔离或结果时保持待处理。适用范围与认证写入 OpenAPI | OM17–OM18、OM21、OM23 |

通用 Webhook 首版建议使用 application/json，原始正文上限 256 KiB。签名输入为 UTF-8 编码的四行：morde-webhook-v1、Unix 秒时间戳、投递 ID、原始正文 SHA-256 的小写十六进制；行间单个换行，末尾无换行，对其做 HMAC-SHA-256。建议请求头 X-Morde-Webhook-Timestamp、X-Morde-Webhook-Delivery-ID、X-Morde-Webhook-Signature（值为 sha256= 加小写十六进制）；投递 ID 限定为无换行的受限字符，建议时间窗口为前后 5 分钟。以上协议初值须由 OM05 固化到 OpenAPI 和示例测试，不能先按 JSON 重序列化验签。GitHub 使用其自身原始正文签名合同，不假定其签名覆盖投递 ID 或事件头。

## 实施任务

### 任务运行、子 Agent 与可信等待

- [x] **OM01（完成；实际 Webhook `create_task` 派发归 OM05）建立 Task 来源身份、执行授权与恢复回执合同**
  - 修改：server/internal/app 的 Task 创建、检查点与交付服务，server/internal/worker/task_worker.go、cloud_dsh_executor.go，server/internal/store/postgres/task_execution.go 和 runtime_operation_ledger.go；按需新增来源唯一约束及迁移。受理时持久绑定 owner、会话、来源类型/配置、发生身份和适用修订；派发前与恢复时检查现有授权和租约。
  - 行为：未派发可安全重试，确认完成复用回执，已派发结果未知先查同一目标并保留未知；旧租约/旧修订结果不得覆盖新结果。执行完成、结果发布和用户已读分别记录。沿用现有活动时间和工具预算，不自行实现跨阶段总账或自动续额。
  - 进度：已有外部等待事件的 Task/source 身份、授权版本与事务内围栏，以及终态结果发布槽和用户已读回执 API；PC 已接入精确结果已读上报，iOS 接入待验。本轮完成 Webhook 来源 Task 的持久身份与运行时授权合同：Task、消息、原有 submit 幂等记录和 source receipt 映射在同一 PostgreSQL 事务提交；重复/并发提交找回唯一 Task，并重新核对触发器配置版本、授权版本、回执、租约及目标会话。用户于 2026-12-08 确认 `AllowedTools`/`ResourceIDs` 只能严格收窄账户/会话既有授权；空工具清单禁止全部工具调用，空资源清单禁止资源绑定调用。DSH 工具目录按来源上限过滤，数据库准入事务逐次校验 Task 目标、来源版本、工具名与精确资源 ID。撤权后拒绝新调用及修改后的重放，仅允许同一条已派发调用作精确恢复对账。Webhook `create_task` 的生产派发仍由 OM05 接入；接入前继续 fail-closed。
  - 验收：应用层覆盖工具和资源精确允许、空工具/资源拒绝、目标越界及工具目录过滤；隔离 PostgreSQL 覆盖单一来源账本、重复与并发提交、触发器撤权后拒绝新调用、允许精确的已派发调用恢复对账并拒绝修改后重放。相关定向测试及 PostgreSQL 包编译通过。真实 Webhook `create_task` 端到端派发归 OM05，未在本项提前启用。现有预算、取消与终态交付合同保持不变。

- [x] **OM02（完成；依赖 OM01；复用既有 T14/T22）完善子 Agent 依赖、冲突与结果回收**
  - 修改：server/internal/worker/cloud_dsh_executor.go、cloud_dsh_jobs.go、cloud_dsh_session_tree.go、server/internal/app/agent_sessions.go 及 Broker 工具授权。扩展委派简报、依赖、允许工具与排他资源；同一操作重放复用子会话，依赖未完成或共享写资源冲突时排队或使用受控隔离副本；拒绝等待环和超深委派。
  - 行为：咨询模式由服务端过滤为只读工具；子 Agent 只能使用父任务已授权资源。必要问题、答复、父子修订与消费回执持久绑定，主 Agent 先继续独立工作，再处理问题；结果按现有有界读取及 T14 回执回收，由主 Agent 核验，未验证内容如实展示。定向纠偏与取消沿用 T22。
  - 进度：已实现 DSH 子 Agent 的咨询只读模式：用 `[consult] ` 标记、服务端只读工具白名单、拒绝写入/等待/连接器能力、禁止继续委派，并将模式随子会话持久化、在恢复时重新核对。绑定 Task Plan 的子任务会在一个事务内检查依赖步骤的持久执行绑定和成功回执，未知或未完成依赖不会解锁；相同 spawn 重放仍校验原绑定。新增 Task 级 PostgreSQL 排他资源 claim：Worker 从服务端定义推导范围，文件按路径摘要、Shell 按 Workspace、Host/设备/连接器按授权目标排队；DSH 委派控制调用不持共享外部资源锁，未知范围和旧版未完成调用按 Task-wide fail-closed。已修复内部委派准入漏声明无外部资源造成父子互等，以及审批结果未结算造成后续同 Workspace 写入一直排队；审批通过后重取原 claim，确认成功/失败或确认未派发后释放，结果未知继续保留。不同文件并行、冲突 FIFO、跨 Store 竞争、换代恢复和旧调用迁移回填已覆盖。真实模型的双子 Agent 并行、完整结果引用核验和主 Agent 汇总归 OM24/T19 验收。
  - 验收：覆盖两个独立子任务并发、依赖串行、共享写冲突、循环、咨询写工具拒绝、问题重复投递、父会话恢复、旧修订与定向停止。真实模型至少两个子 Agent 的并行和实际结果核验归 OM24 及原 T19，不能以模拟通过替代。

- [x] **OM03（完成；依赖 OM01）建立可授权的等待事件生产入口**
  - 修改：server/internal/app/cloud_dsh_task_wait.go、task_external_wait_outcome.go、server/internal/store/postgres/task_execution.go 和 Worker 领取/消费链路。为生产者提供 app 层受权方法，映射到现有 TaskWaitEvent 和 RecordTaskWaitEvent；在最终写入事务以行锁或 CAS 将授权版本检查、等待状态检查与事件落库置于同一栅栏。使用 outbox 时在派发/消费前再次复核，避免“先验权再撤权”的竞态。
  - 行为：只接受绑定 owner、Task、当前/目标修订、wait_seq、允许的事件类型、稳定事件 ID 和授权版本的可信事件；仅根 Agent 在符合现有计划约束时登记等待；生产者须映射到现有允许的事件类型，如需新增类型则同步工具 schema、校验和固定检查点工具目录。prepared、active、ready、consumed、expired、superseded 按现有状态机处理，不能拿任意事件创建等待或新 Task。
  - 进度：已接入 Webhook、Schedule 跟进和 Monitor `resume_wait`，并通过统一 ingress 绑定 owner、Task、修订、wait_seq、事件类型、稳定事件 ID 与来源/Task 授权版本。最终写入事务锁定 Task、来源授权和等待，原子复核有效期及状态；Webhook 另在事务内复核动作、目标会话和触发器版本。事件先于 `prepared` 等待提交时只保存收据，Task 进度提交后才可唤醒；撤权、取消、修订变化和等待到期先发生时则拒绝事件。有效期使用 PostgreSQL 时钟。新增 PostgreSQL 集成用例覆盖 prepared 事件激活，以及授权预检后 Task 取消、修订/授权变化、来源撤权和等待过期的失效竞态；原有用例覆盖 active 事件、重复与冲突 ID、唯一 Worker 领取和消费重放。
  - 验收：真实调用存储入口覆盖 prepared/active 边界、重复事件、同 ID 异内容、取消/到期/修订及授权变化与事件竞争；持久化状态重放后只消费一次，缺少或不匹配的等待可见为未生效。保持已有到期复查行为。

### 外部事件、条件监控和后续跟进

- [x] **OM04（完成；依赖 OM01）实现事件配置和受权投递记录**
  - 修改：server/internal/domain、app、api、store/postgres 新增事件配置领域、服务及表，server/migrations、server/openapi/portal.yaml 和对应客户端类型；挂载到现有 Portal 路由。
  - 行为：用户固定来源、过滤、目标会话、任务目标、动作（create_task / wake_wait / post_only）、工具和资源授权、有效期及版本；创建/轮换时只显示一次密钥，保存时加密。启停、删除、轮换和授权变化使旧版本不能继续派发；列表只返回必要元数据、投递摘要及可解释状态。
  - 进度：事件触发领域、owner-scoped app service、AES-GCM 密钥封装及 PostgreSQL 配置/来源授权版本表已实现；Portal API 提供创建、查询、更新、删除、启停、轮换和受权投递摘要，创建/轮换仅展示新密钥一次，投递列表不返回原始载荷或密钥。配置版本与来源授权在同一事务更新，旧版本不能继续接收/派发。OM01 已把 `AllowedTools`/`ResourceIDs` 作为严格收窄上限接入 DSH Task 工具准入；Webhook `create_task` 和 `post_only` 后端派发已由 OM05 接通，Portal 管理页是否暴露相应配置以 OM19 为准。配置按当前账号和固定目标会话隔离，不支持跨账号或项目成员共享。
  - 验收：隔离账号测试增查改、授权和项目隔离、版本冲突、轮换撤销、重复创建；测试创建成功但首个响应丢失后只能查看状态或轮换，不能重复取回旧密钥；不得越权读配置或取得已保存明文。

- [x] **OM05（完成：Webhook 接收、三种动作派发和持久恢复已实现；真实第三方发送方及远端服务联调待验；依赖 OM01、OM03、OM04）实现 Webhook 接收及可靠派发**
  - 修改：server/internal/api 新增入站 Handler，app/worker/store 新增验签、限流、接收回执和可恢复 outbox；连接既有 Task 创建、原会话消息及 OM03 唤醒。公网上游必须由可信边缘终止 HTTPS，不信任任意客户端提供的转发头。
  - 行为：按上文合同验证原始字节、时间戳、稳定 ID、体积及签名，常量时间比较；同配置/ID 同摘要返回原回执，不同摘要返回 409。GitHub 按其原始正文签名验证，同一正文指纹在短期窗口出现不同 ID 时进入“待核对”，不静默去重或自动执行，并提示可能是合法重复。过滤不匹配记录忽略；接收与处理意图提交后才返回 202。派发再检查配置版本、授权及待处理限额；正文始终为不可信数据，只保留处理所需字段，必要内容加密并按期清除。建议投递身份保留 7 天、加密正文保留 24 小时，可由服务端策略调整，但去重身份不得短于对外承诺的重试窗口。GitHub 签名不带可信时间戳，这个短期指纹策略不能保证防止窗口外重放。
  - 错误：缺少或非法 ID/参数返回 400，签名失败 401，请求过大 413，限流 429，不能持久接收返回 503；响应不得泄露密钥。一次投递只能选择配置的一个动作；wake_wait 不匹配时不改成新任务。
  - 进度：通用协议和 GitHub 协议已接入公开 HTTP 入站、原始正文 HMAC-SHA-256 验签、投递去重及持久收据/outbox。入口固定绑定 `generic` 或 `github`，签发密钥后不可换协议；00337 迁移会停用旧入口并撤销旧密钥，须重新绑定协议、轮换密钥后再启用。GitHub 使用 `X-GitHub-Delivery`、`X-GitHub-Event`、`X-Hub-Signature-256`，仅处理 `repository_dispatch`，并要求 `client_payload` 精确指向现存 Task wait；内部事件类型取用户配置。通用协议保留 256 KiB 正文上限、5 分钟时间窗和常量时间比较。`wake_wait` 复核实时来源版本后经 OM03 精确唤醒；`create_task` 将签名事件作为不可信输入，经已保存的会话身份和 `AllowedTools`/`ResourceIDs` 严格权限上限提交，来源收据映射、Task、原会话用户消息和提交幂等记录在同一 PostgreSQL 事务落库；`post_only` 原子写入一条可见助手消息和结果消息回执，不创建 Task，并从后续模型上下文排除。规范化事件对象上限为 16 KiB，完整 Task 输入上限为 32768 字符；加密 outbox 正文保留 24 小时，已接收 Task 的原会话输入按既有聊天记录保留策略保存。Worker 过期租约时先根据持久 Task 来源或 `post_only` 消息回执完成对账，不重复派发；没有已提交副作用时，仅对仍有效的来源版本重试，撤权/过期/重试耗尽保持失败或未知。重复正文进入 `pending_review` 时不自动派发。真实 GitHub/第三方发送方、远端测试服务部署和应用事件来源未在本地完成。
  - 验收：HTTP Handler 覆盖签名正确、篡改、过期、同 ID 不同内容、缺 ID、超限及撤权；隔离 PostgreSQL 覆盖接收与派发恢复、同一回执只有一个 Task/消息以及撤权前已提交副作用的对账。`202` 只代表接收，不代表 Task 完成。测试日志和响应不含秘密及原始敏感载荷。

- [ ] **OM06（未开始，依赖 OM04、OM05）接入应用事件游标与回执**
  - 修改：现有 MCP/应用连接器授权及 app/worker 层新增事件适配器端口，store/postgres 保存来源、稳定事件身份、游标和回执；复用 OM05 的配置、派发和去重。
  - 行为：仅从用户指定并授权的连接拉取；先持久提交事件接收记录和游标，再确认远端消费。重连重投只处理一次；来源没有稳定身份、远端保留期不足或无法证明无遗漏时停止自动执行并显示异常，不把模拟数据当成真实应用连接。
  - 验收：受控连接器替身覆盖重复、断线、提交与 ack 间崩溃、游标回退、撤权和事件丢失无法确认。接通至少一个实际受权事件来源并记录来源合同和回执；实际来源不可用时本项为待验证，不能仅凭替身勾选完成。

- [ ] **OM07（进行中：条件领域类型；依赖 OM01）实现监控定义与调度**
  - 修改：server/internal/domain、app、api、worker、store/postgres 新增监控配置、租约、观察及发生记录，server/migrations 和 OpenAPI；PC/iOS 使用本清单监控接口。
  - 行为：创建时绑定用户、目标电脑/Workspace/Task、条件、授权版本、截止及唯一动作（通知、继续等待或创建后续 Task）；一次性默认首次满足即结束，重复监控须用户明确要求。持久保存 generation、到期/下次检查与可见状态；Worker 领取和停止/撤权使用同一栅栏，检查失败退避，状态无变化不反复通知。
  - 进度：已新增条件领域校验、带租约版本的监控记录、PostgreSQL 持久化、owner-scoped API、创建/分页/控制/观测服务和轮询 Worker；授权在探测前和提交前复核，写入使用租约 CAS。Worker 已检查 OM08 的 Task/Agent 与 Workspace 文件条件，并在满足边沿事务内写入稳定动作 outbox；通知和精确等待唤醒可恢复派发，撤权、停止、过期会撤销来源授权并取消未接受事件的动作。通用 `create_task` 尚未接通 Task 来源幂等合同，故会安全失败；本机/VM 等资源探测和全部竞态验收仍待完成。
  - 验收：覆盖租约竞争、重复检查、重启、到期、暂停/恢复及停止/撤权与迟到结果竞争；无权、不可访问和过期状态可区分且不误报满足。

- [ ] **OM08（进行中：探测条件领域类型；依赖 OM07）实现云端及 Workspace 的确定性条件探测**
  - 修改：server/internal/app 的受权资源访问和相应 Host 适配器，新增文件、进程、网页和 Task/子 Agent 状态探测；观察结果回传 OM07，不调用模型。本机/VM 的同类探测由 OM16 接入，不阻塞本任务。
  - 行为：文件出现/消失/变化限定授权根、规范化路径并防符号链接越界；变化先取得基线，根不可访问不算消失。进程绑定目标及 PID 与启动时间等可验证身份，不能确认唯一性时不触发。网页遵循出站/SSRF、重定向和体积限制；失败、截断或需要 JS 不视为文本不存在。Task 状态绑定用户及修订，空闲不等于完成。
  - 进度：已新增无需模型的 Task/子 Agent 状态探测，按 owner 与 Task revision 读取，idle 不作为完成证据，并接入监控 Worker。Workspace 文件出现、消失和变化也已接入：changes/disappears 的初始基线由服务端安全读取并计算；只保存有界状态码，不保存正文。公网网页条件现复用固定的内置 HTTPS 读取器，限制为最多 12 页、每页 1200 个 UTF-16 字符和 20 秒；拒绝凭据 URL、私网目的地址及私网重定向，页面正文不进入观察记录。读取器未配置、失败或读取截断时明确返回不可检查。Host 文件、进程及本机/VM 探测仍不可检查；真实公网网页读取和完整监控命中动作尚未端到端验收。
  - 验收：分别实际探测测试文件、真实测试进程、受控本地网页和测试 Task；覆盖首次无基线、PID 复用、根失联、网页截断/跳转、无权限、取消和目标失联。确认不调用模型，本机/VM 的实际探测由 OM16 单独验收。

- [ ] **OM09（进行中：通知与精确等待动作后端已接入；依赖 OM03、OM07、OM08）将监控结果安全连接到后续动作**
  - 修改：监控 Worker、app 层受权入口和 PostgreSQL 发生回执；复用会话投递、OM01 Task 创建和 OM03 等待事件。
  - 行为：匹配、generation/授权复核和触发意图写入同一事务或可恢复 outbox；每个观察发生身份只绑定所选一种动作。继续任务须精确命中当前等待；新工作有唯一来源关联；取消、修订、过期或撤权后的迟到结果不得派发。保留有界可核验观察证据。
  - 进度：新满足边沿与稳定动作回执在观察事务内写入；`notify` 通过现有通知 source-event 队列，`resume_wait` 通过 OM03 精确等待入口，Worker 对租约过期、重启及重复事件使用同一回执恢复。连续保持满足不重复通知，先离开再满足才产生新发生。`create_task` 因 OM01 的通用 Task 来源幂等/结果对账合同尚未完成而明确失败，不创建替代 Task。隔离 PostgreSQL 的通知、等待、重复边沿、撤权及陈旧等待用例已通过；2026-12-08 全量 `make it` 在隔离 PostgreSQL 16 上复验通过。真实条件来源、真实发送方及 `create_task` 合同仍待完成。
  - 验收：在满足前后崩溃、重复检查、条件反复变化及停止竞争时，通知/唤醒/后续任务均不重复；等待失效只显示未生效，不创建替代任务。

- [ ] **OM10（进行中：已实现精确等待唤醒；依赖 OM01、OM03）复用 Schedule 实现到时跟进**
  - 修改：server/internal/domain/schedule、server/internal/api/schedules.go、app/schedule_service.go、worker/schedule_worker.go、store/postgres/schedule_origin_delivery.go 及 OpenAPI；必要时扩展 DSH 调用现有计划工具的参数。
  - 行为：一次计划绑定来源会话、目标及原 Task/修订、预计时间和唯一发生身份。到期按已有计划回执持久登记意图：原 Task 仍安全等待且匹配时通过 OM03 恢复，否则在原任务已终止或用户明确要求新工作时创建唯一关联 Task；目标含糊、授权失效或结果未知则暂停说明。只在到点后检查，不把跟进描述成持续监控。现有 Task wait 的 expires_after_seconds 上限为 604800 秒，超过等待期限的跟进不得强行唤醒已过期等待；新建后续工作须事先得到用户授权。用户明确要求等待审批时不得按默认时长自动关闭。
  - 进度：已扩展 Schedule 创建、查询和运行回执，保存一次性跟进与指定 Task/会话/修订/wait_seq/event_type 的绑定；到期以幂等 outbox 只唤醒仍匹配且授权有效的等待。等待过期、任务变化或授权撤销时持久记录暂停/未知状态，不创建新 Task，也不发送聊天消息。原任务已结束后按用户授权创建新 Task 的分支尚未实现；因此当前只支持现存等待跟进。
  - 验收：控制时钟覆盖到时、休眠/重启、重复到期、受阻 Task 恢复、已结束 Task 的后续工作、撤权及暂停；崩溃发生在意图提交和派发之间时可恢复，既不重复也不静默漏启动。


- [ ] **OM11（进行中：DSH Broker 工具后端已接入，待真实 Agent 验收；依赖 OM07–OM10）将条件监控和跟进接入主 Agent**
  - 修改：server/internal/app/cloud_dsh_goal_schedule_tools.go、cloud_dsh_task_wait.go 和 DSH 工具 Broker 的目录与调用分发；新增 morde_monitor_create、morde_monitor_list、morde_monitor_stop，扩展已有 morde_schedule_create 的一次跟进参数，调用 OM07/OM10 的服务而不另建监控或定时状态。
  - 行为：从用户要求中确定目标、条件、截止及唯一动作，缺少目标或授权时在原会话提出具体问题；区分“到点检查”和“持续监控”。仅授予当前账号、任务和目标允许的调用；工具返回可读状态与必要回执，执行待审批操作仍走现有审批，不向模型返回事件密钥或私密载荷。
  - 进度：Broker 已注册创建/列出/停止监控工具，并扩展 `morde_schedule_create` 的一次性精确 Task wait 跟进；复用现有 MonitorService、Schedule 与等待事件入口，不另造状态存储。工具仅允许个人根 Task，并重新验证 owner、Task fence 和会话；不把能力授予项目 Task 或子 Agent。Revision 0 的初始等待可用。尚未用真实 DSH 模型完成自然语言调用、澄清与重试验收。
  - 验收：用 DSH 主 Agent 实际调用覆盖自然语言创建一次监控、停止、设置到点跟进、目标不清及无权限；重试不重复创建，子 Agent 不能借工具扩大授权，等待事件按 OM03 精确匹配。用模拟模型/工具的验证与真实模型验收分别记录。

### 扩展能力

- [ ] **OM12（进行中：服务端实现及隔离 PostgreSQL 测试已通过，待客户端/全流程验收）实现可授权的独立会话分支**
  - 修改：server/internal/api/conversations.go、project_conversations.go、app/conversation_message_variants.go、相应 store、迁移与 OpenAPI；支持个人和项目会话。
  - 行为：分支绑定来源会话、锚点消息及其可见版本；幂等创建独立会话，历史上下文只到锚点，不复制进行中的 Task、审批、等待或外部操作。每次访问检查来源及项目当前权限；分支独立继续/停止/删除，删除不影响来源。
  - 验收：覆盖锚点编辑后的固定边界、两个分支隔离、删除、项目撤权、跨账号读取和幂等重放；无法取得必要授权历史时说明而不编造。
  - 进度：个人和项目会话的 fork API、app service、授权读取、固定锚点历史及迁移已实现；隔离 PostgreSQL 的加密分支和项目权限撤销测试已通过。PC/iOS 入口及真实多轮分支验收仍待 OM20、OM23。

- [ ] **OM13（进行中：个人技能固定版本与共享后端完成；复用既有 T24）实现技能导入、固定版本和共享**
  - 修改：server/internal/app/cloud_dsh_skills.go、personal-data 与项目授权服务、对应 API/store/迁移；PC 使用现有个人数据上传路径及明确的文件选择，不隐式上传目录以外内容。
  - 行为：接收用户选择的 SKILL.md 和必要资源，先预览清单、来源、摘要和权限提示，确认目标后保存为默认停用的固定版本；限制文件数/体积、拒绝路径越界与不安全链接。区分内置、个人和项目空间；指定项目/成员共享某个版本，接收方可查看来源及撤销状态。加载时复核授权、版本与摘要，不自动加载发生变化的新内容，技能脚本不能扩大工具权限。
  - 验收：覆盖导入预览、重复导入、越界文件和链接、停启用、指定成员共享/撤回、项目撤权和运行中版本变化；验证未授权文件不会进入导入清单。原 T24 的真实 provider 使用与效果对照仍按原清单完成。
- 进度：已增加基于当前用户已上传附件的 owner-scoped 预览、幂等确认、AES-GCM 加密固定版本存储及默认停用/CAS 启停；DSH Broker 仅读取当前 active 的精确版本/摘要，技能内容不授予工具权限。新增按项目或指定当前成员共享固定版本的 API；成员加入时间作为授权代际，项目/用户/技能启用状态在工具目录、读取和 Task 结果提交事务中复核，撤权与结果提交通过行锁线性化。`available` 对撤回、技能停用或成员代际失效返回 false。Portal 导入仍复用用户已上传附件；单个工具输出限制 64 KiB，超限时拒绝而不截断。PC 共享入口已接入 OM20；iOS 技能共享仍待 OM23，真实 provider 效果对照仍待 T24。

- [ ] **OM14（进行中：加密元数据与版本管理服务端切片）实现通用密钥库及受权注入**
  - 修改：server/internal/app/sealer.go、连接器授权/Broker，新增密钥领域、API、PostgreSQL 存储及迁移；PC/iOS 使用写入及元数据管理接口。
  - 行为：新密钥密文绑定用户、密钥 ID、版本及用途；读取权限、使用权限和撤销权限分开，精确限定连接器、能力和目标。模型/连接器已有凭据仍由原服务管理，不复制为新密钥。Broker 只向受权目标注入值，列表和后续读取不返回明文，轮换/撤权后拒绝旧授权，审计不含密钥。
  - 验收：实际调用覆盖首次写入、元数据查询、轮换、撤销、跨用户/跨连接器拒绝；检查接口、工具输出、模型输入、事件和日志均不包含测试密钥，审批规则仍有效。
- 进度：已新增独立 owner-scoped Vault 表、Portal API/OpenAPI 及 AES-GCM 密文存储；密文绑定 owner、secret ID、版本和目标/能力/用途，创建与轮换响应只返回元数据，启用目标按 owner 校验，撤销会清除密文。服务端已有仅供内部调用的 `WithSecretForAuthorizedTarget`，只向指定回调提供 active 且完整 scope 相同的明文并在回调后清零；调用方仍须先核验 Task/操作授权。目标共享行锁与 active secret 查询在一个事务内串行化；该事务查询成功是本次使用的授权点，之后撤权不会取消已 in-flight 的使用，未来 Broker 只能在目标动作即将派发时读取，不得提前读取后排队。尚无向 Broker/目标注入的调用链。当前不改 MCP 连接器已有凭据，客户端入口仍未接入。

- [ ] **OM15（进行中：现有 Hub command 逐次审批切片；依赖 OM01）扩展指定本机/VM 的设备授权与动作合同**
  - 修改：server/internal/domain/hub/protocol.go、app/hub_devices.go、hub_task_actions.go、store/postgres/hub_task_operations.go 和设备通道协议；如对外 API 改变同步 OpenAPI、迁移及 PC/iOS。
  - 行为：保留已有截图/文件读取/命令的授权边界，新增观察、输入、文件范围及明确目标所需的受权动作；绑定 owner、安装身份、PC 或 VM 目标、Task/修订、授权版本和操作身份。服务端和目标侧均校验授权，敏感动作仍走审批；设备离线、断连和不明回执不切换其他目标或自动重做。
  - 验收：协议测试和隔离数据库验证目标冒充、跨账户、错误版本、重复动作、撤权与派发竞争、离线及结果未知；展示本机和 VM 分别可授权，不能仅凭设备在线授予操作。
- 进度：现有 Hub 已绑定账号安装、Task fence、目标授权版本和幂等操作回执，断连时保留 `unknown`，不会自动切换设备；PC 端截图/文件/命令授权默认关闭，文件限制在用户选定 root，命令只支持带受控 helper 的 Linux。DSH Hub `command` 已接入现有 Task approval 状态机的逐次审批，绑定操作摘要、Task 修订和目标授权，拒绝/过期/失效时不派发，结果不返回 stdout/stderr；Hub 定向测试通过。DSH 尚无鼠标/键盘动作，本地 `operator.ts` 输入能力未桥接到 Task Hub。`file.put` 未在工具目录开放。没有本机与 VM 独立配对身份；完整协议/PC 客户端实现尚未开始。

- [ ] **OM16（未开始，依赖 OM08、OM15）在实际 PC 接通本机与指定本地 VM 执行器**
  - 修改：clients/desktop/harness/desktop/src/morde-main.ts、morde-preload.ts 和设备执行适配器；评估复用旧 operator.ts 的截屏/输入能力，不加载旧 Agent 循环。为用户已有并明确选定的本地 VM 增加独立受权目标身份和执行节点/适配器，明确运行前置和支持的平台；不自动创建 VM。
  - 行为：PC 选择本机或指定 VM 后分别申请系统观察/输入权限和任务目标授权，显示控制中状态，支持立即接管和撤销；命令、文件、输入等按范围和审批执行。VM 节点与目标身份绑定，失联或身份不能核实则暂停；将 OM08 的文件/进程探测接入受权本机及 VM 目标；iOS 只能查看状态及撤销服务端授权。
  - 验收：使用 make pc 的实际客户端，在受权测试本机和指定测试 VM 分别完成可观察截图、输入/点击及授权范围内的文件操作；分别在本机和 VM 验证文件与进程条件探测；测试系统权限拒绝、接管、撤权、断线及禁止切换目标。某平台/VM 前置不可用时登记待验证，不标记整体完成。

### 文件版本与恢复

- [ ] **OM17（阻塞：缺少通用逐轮写前基线记录/恢复引用合同；依赖 OM01）保存任务写入基线并接通普通 Workspace 恢复**
  - 修改：server/internal/app/task_workspace_snapshot.go、workspace_live_snapshot.go、cloud_dsh_workspace_tools.go、runtime_tool_executor.go、workspace_diff.go，server/internal/store/postgres/workspace_diff.go 及相关 API/客户端合同。
  - 行为：对承诺可恢复的受控 Task 工作区，在每轮首次写入前建立覆盖授权修改范围的完整基线；可能写入该范围的终端操作同样受控。基线失败时停止受保护写入；只有用户明确选择不要求恢复且已有权限允许时，才能通过既有授权路径继续并标明不可恢复。完成修改关联 Task/修订、结果版本和变更清单；用户比较并选择范围后，以预期当前版本创建新 revision，历史及旧验证证据不被改写。
  - 验收：覆盖创建、修改、删除及终端写入、基线失败、范围越界、当前版本变化、部分选择和快照保留；对无 Host 绑定历史、非 live 权威目录且满足现有合同的 Workspace，以 owner Portal 会话实际调用现有 diff/restore；覆盖 revision 已提交但物化失败时用相同幂等键续查。范围外文件、外部系统和无法证明纳入的独立写入不宣称可恢复。
  - 进度：已有 Task 工作区不可变 revision 发布、普通 Workspace owner diff/restore、预期 revision 与物化恢复回执；但通用终端/Task 写入前完整基线仍未接入。对现有链路的定向检查确认：非 live Workspace 工具写入会从固定 revision 生成候选并保留原 revision；Host `shell_exec` / `file_write` 使用 fenced workspace view 后再发布；live 单文件写入只在执行前读入快照内存并检查目标摘要，尚无通用持久化写前基线；`PinTaskWorkspaceBaselineView` 仅用于初始 GitHub Issue 基线，不是逐轮通用合同。缺少可关联每轮快照、恢复引用与对账状态的持久记录和 live 写入围栏，因此本项阻塞；不得用工作后 manifest 声称可恢复，live 权威目录恢复继续受现有拒绝条件保护。

- [ ] **OM18（未开始，依赖 OM01、OM17；先解决下方问题记录）实现电脑专属目录的受控恢复**
  - 修改：server/internal/app/workspace_diff.go、workspace_sync.go、Host/同步/Task 写入栅栏、server/internal/store/postgres/workspace_diff.go、workspace_current_materialization.go 及其恢复集成测试、相应 API、迁移、OpenAPI，以及目标 Host 物化和回执。先登记并统一现有接口和 live 权威目录冲突，保持 /restore 对当前或历史 Host 绑定、live 权威目录写入的拒绝；新增 Host 专属恢复操作，不复活 PC 旧解绑/重绑路径。
  - 行为：记录用户确认的历史版本、路径及 expected_current_revision；证明指定 Host、同步、Task 和其他写入者已停止或隔离，保存恢复前安全版本，以 CAS 生成不可变候选 revision 并在同一指定 Host 应用。操作和每个阶段/路径使用持久身份与回执；重启后查询实际状态并对账，无法证明完整性或已应用时维持待处理/未知并保留内容。保护正在被恢复引用的快照不被清理。
  - 验收：在隔离 Host 和 Workspace 实际调用覆盖并发写、版本冲突、同步进行、根目录不可访问、写入者无法证明停止、逐文件部分应用、断连及重启对账；只有回执确认完整时显示完成。验证 PC 本地文件没有反向修改，下一次用户手动同步遇到双方冲突时保留内容并提示。

### PC 与 iOS 交付

- [ ] **OM19（进行中，依赖 OM04–OM05、OM07–OM10）在 PC 接入事件、监控和跟进**
  - 修改：web/portal/src/routes/Assistant.tsx、GoalsAndSchedules.tsx、相关 API 客户端及 clients/desktop/harness/desktop 的必要桥接；界面按项目 UI 规范实现并进入 morde-pc。
  - 行为：可选择原会话、配置事件来源与唯一动作、复制一次性展示的密钥、查看/暂停/轮换及投递状态；可创建并停止条件监控，解释目标、到期、最近检查及不可检查原因；可设置一次跟进并区分到点检查与持续监控。面向用户显示可理解的状态、结果和下一步。
  - 进度：Portal 页面、API 封装和导航已接入：事件配置支持创建、编辑、启停、密钥轮换及投递状态，监控支持文件、Task/Agent、网页和进程条件及暂停/继续/停止。事件入口显式选择并保存 `generic` / `github` 来源协议；GitHub 固定为唯一 `repository_dispatch`，已签发密钥后协议不可编辑。旧入口迁移后停用并撤销旧密钥，需绑定协议并轮换后才能启用。当前页面只提供事件 `wake_wait` 和监控 `notify`/`resume_wait`；后端 `create_task`/`post_only` 已接通，但页面尚未提供配置入口。进程会明确显示暂不可检查；应用事件 provider 和专用重复跟进入口仍未接通。`make pc` 实际客户端已打开并核验协议选择表单和 GitHub 固定筛选；未提交写操作。测试 Portal 仍对事件管理 API 返回 404，端到端客户端操作、监控命中和跟进验收待候选服务端部署。
  - 验收：使用 make pc 和隔离账号在实际客户端完成创建、受控测试事件触发、监控满足、到时跟进、停用和重连；核对服务端回执与原会话结果一致。OM06 的实际应用来源未接通时不得显示已可用。

- [ ] **OM20（进行中，依赖 OM12–OM14）在 PC 接入分支、技能与密钥**
  - 修改：web/portal/src/routes/Assistant.tsx、PersonalSkills.tsx、PersonalData.tsx 及相关组件/API，clients/desktop/harness/desktop 的系统文件选择和必要授权桥接。
  - 行为：从消息选择历史版本创建/返回分支；选择技能文件和必要资源、预览确认、导入及共享/撤回；管理通用密钥的名称、用途、状态、轮换和撤销，保存后不回显。
  - 进度：个人与项目会话都已增加从所选消息版本创建分支的入口，带来源校验、幂等重试及复制范围说明。账号设置已接入技能文件上传/预览/确认导入（默认停用）、密钥创建/轮换/撤销和一次性显示，并新增启用技能的项目/成员固定版本共享、元数据状态查看及 revision-fenced 撤回。共享不显示技能正文，项目/成员选择复用现有 API；当前授权失效会显示为不可用。实际 morde-pc 核验和服务端真实 API 端到端仍待完成。
  - 验收：在实际 morde-pc 完成分支探索、指定文件的技能导入和授权共享/撤回、密钥创建/轮换/删除；刷新和重连后状态一致，未授权用户和资源不可见。

- [ ] **OM21（未开始，依赖 OM16–OM17；Host 恢复依赖 OM18）在 PC 接入设备控制与版本恢复**
  - 修改：morde-pc 的设备授权/控制入口，web/portal/src/routes/Workspaces.tsx、src/app/workspace-restore.ts 及相应 API 调用；沿用 OM16 的实际执行器。
  - 行为：显示指定本机/VM、授权范围、运行和接管状态；历史版本可比较新增/覆盖/删除路径并选择恢复范围，确认时展示目标和当前版本，内部请求携带 expected_current_revision。依据 Host 与非 Host 的实际合同选择服务端流程；设备控制及非 Host 恢复可先做，Host 恢复须待 OM18。待处理、部分应用和未知均展示可操作状态，不显示虚假成功。
  - 验收：在实际 morde-pc 分别完成安全的非 Host 路径恢复和满足条件的 Host 恢复；验证并发修改、授权拒绝、断线、接管及本机手动单向同步冲突。无法证明 Host 写入者隔离或结果回执时，相关入口保持不可完成并说明。

- [ ] **OM22（进行中：iOS 页面与 API 接入已实现，待原生设备和真实服务端验收；依赖 OM04–OM05、OM07–OM10）在 iOS 接入事件、监控和跟进**
  - 修改：clients/nanoMuse/android/src/ios/Morde 的 MordeApp.swift、原生 API/状态与相关视图；复用现有会话及 Schedule 能力。
  - 行为：为同一账号提供事件配置、监控创建/停止、一次跟进和状态查询；只在创建/轮换时展示秘密，不在通知中暴露密钥或敏感载荷。跨端看到同一会话的真实结果、待决事项和失败原因。
  - 进度：Settings 已新增事件/监控/一次跟进入口。事件要求固定 `generic`/`github` 协议、GitHub 只允许 `repository_dispatch`；不可用协议或动作不能启用/轮换。监控支持 `notify` 和个人 Task 的精确 `resume_wait`，跟进复用 Schedule 的一次性 authorization。账号/服务切换会清空状态和一次性密钥。iOS Simulator Debug 构建通过；Swift Package 104 项和凭据过期脚本通过，但 Package 排除了新增的 `MordeApp.swift` 页面逻辑，未做设备 UI、真实事件源或跨端端到端验收。
  - 验收：在原生 iOS 客户端创建/查看、停用及重连，在 PC 验证相同配置与结果；失权、到期与不可检查均显示正确。模拟器和服务替身结果与实际设备/真实来源验收分别记录。

- [ ] **OM23（进行中：iOS 会话分支、技能启停/共享、Vault 元数据和结果已读切片已实现；恢复及设备控制仍未完成；依赖 OM12–OM15、OM17–OM18）在 iOS 接入其他适用能力**
  - 修改：clients/nanoMuse/android/src/ios/Morde 的会话、个人技能、凭据和 Workspace 原生视图与 API 调用。
  - 行为：提供分支创建/返回、已导入技能的查看启停与共享/撤回、通用密钥元数据管理、版本差异与受权恢复；调用仅允许 owner Portal 会话的既有恢复时复用 iOS 受保护的 owner 文件访问会话并校验同一账号，失效时提示重新登录，不能用普通 bearer 凭据绕过。可查看指定设备状态和撤销服务端授权。本机/VM 的系统授权与实际控制必须在对应 PC 完成，iOS 不冒充授权端。
  - 进度：iOS Settings 已接入个人/项目会话分支、启用技能的固定版本共享/撤回、技能 revision-fenced 启停及 Vault 创建/轮换/撤销与一次性本地展示；Vault 页面明示 Agent/连接器自动注入尚未接通。个人和项目最终结果已读使用 Task 发起人、当前 revision 和精确发布消息校验，并在前台可见 1.2 秒后调用，与送达回执分开。普通 Workspace/Host 版本差异恢复、Host 控制和设备管理扩展仍未完成，依赖 OM15、OM17–OM18；不得以本切片视为完成。
  - 验收：在原生 iOS 客户端按同一账号与 PC 交叉检查分支、技能、密钥和恢复状态；跨账号访问被拒绝，Host 不安全状态不显示已恢复；撤销设备授权后服务端和 PC 后续操作被阻止。

### 联合验收

- [ ] **OM24（未开始，依赖 OM01–OM23）完成同一候选版本的跨端与故障恢复验收**
  - 修改：只补足实际暴露的问题、必要回归及验证记录；原长任务清单的 T14、T17–T19 和 T24 分别更新各自证据与状态，不因为本清单测试而自动勾选。
  - 验收：在隔离账号/数据库、明确授权的测试电脑和受控事件源下，完成“事件或条件 → 唯一 Task → 主 Agent 协调至少两个实际并行子 Agent → 证据与结果回原会话 → PC/iOS 接续”；分别注入 Worker 中断、重复投递、任务取消/修订、授权撤销和未知外部结果，核对无误重发、无串用户、无虚假完成。另验证一次跟进、分支/技能/密钥以及文件范围恢复和手动同步冲突。
  - 记录：PC 必须操作 make pc 启动的客户端，iOS 使用原生客户端；明确真实模型、真实应用源、VM、系统权限和 Host 写入隔离是否具备。某前置缺失时相应项标记待验证并记录原因，不能以替身、构建或单元测试宣称真实端到端通过。

## 问题记录

1. **Host 恢复合同冲突，归属 OM18。** 当前 OpenAPI 的 /api/workspaces/{id}/restore 仅接受 owner Portal 会话，拒绝当前或历史 Host 绑定以及在途写入等不安全状态；服务还禁止 live 目录为权威来源时的 revision 写入。PC 的旧解绑/重绑恢复路径已停用；目标方案要求对电脑专属目录提供受控恢复。实施时先在本记录补齐现行合同、写入者隔离能力及拟新增操作的适用范围，同步设计和 OpenAPI，再实现和验证。若不能证明全部写入者被隔离及目标应用结果，保持禁用或待处理，不以删除拒绝条件代替解决。
2. **UI 规范文件当前缺失，归属 OM19–OM23。** 项目约定的 docs/design/ice-cream-blue/morde-icecream-blue-ui-spec.html 当前不在工作区；历史版本可通过 Git 中的 69ca48681 查看。界面实施前须确认该规范的项目内维护位置并按约定执行；服务端和其他独立工作可以先做。
3. **应用事件真实来源合同待落实，归属 OM06。** 目前已确认现有连接器授权基础，未确认一个可直接用于事件拉取、稳定 ID、游标和 ack 的实际供应商合同。实施时先选现有受权连接能支持的来源，登记端点/授权/重试/保留期及许可证；没有合适来源时保留受控适配器和可见阻塞，不声称应用事件端到端完成。
4. **VM 平台与写入隔离待验证，归属 OM16、OM18。** 当前方案没有指定 VM 产品、Guest 节点安装机制，也未证明 Host 之外所有写入者可被栅栏。实施时记录首个受支持平台、实际身份/配对和权限机制，以及各写入者的停写证明；无法验证的平台/恢复场景不开放为已完成。
5. **原清单的长任务前置，归属 OM01–OM02、OM24。** T14 同一 Task 的真实 provider 过程注入量对照尚待验；T23/T28 未开始。T22/T27 已完成的具体范围和 T17–T19/T24 的待验项以原清单为准；新入口不得依赖或宣称尚未验收的跨阶段预算与自动续额。
6. **通用逐轮写前基线合同未建立，归属 OM17。** 现有不可变 Workspace revision 和运行时 view 能保留若干源版本，但 live 单文件写入未持久保存写前完整基线；初始 `PinTaskWorkspaceBaselineView` 不适用于每轮写入。需要先为每轮定义持久基线身份、覆盖范围、恢复引用及崩溃对账，并将其与 live 写入栅栏放在同一安全合同中，再扩展 Runtime 基线接口、状态存储和迁移。此前不得开启 live 目录恢复或把工作后 manifest 作为写前快照证据。

## 验证记录

本轮已完成一部分服务端垂直切片，但完整功能和端到端验收仍在进行。真实外部来源、监控命中动作、客户端入口以及其余 OM 任务尚未完成。后续每项继续在此或其权威清单记录候选版本、配置、命令/实际操作、结果和未覆盖范围：

- 2026-12-07：`cd server && go test ./internal/app ./internal/domain/task ./internal/domain/monitor` 通过；`go vet ./internal/domain/monitor` 通过。覆盖 app ingress 拒绝无效/无权来源、绑定 Task 授权版本的用例，以及签名、监控条件领域校验。
- 2026-12-07：临时本机 Docker PostgreSQL 16 隔离容器中，`CH_TEST_DATABASE_URL=… go test -v ./internal/store/postgres -run '^TestPostgresTaskWaitEventAndDueClaimWakeExactlyOneTaskLease$' -count=1` 在加入 Webhook 配置事务围栏及 00327 migration 后重跑通过；覆盖 00326/00327 迁移、来源与 Task 授权版本、目标会话和 internal event type 匹配、同 ID 冲突及唯一租约唤醒。编译器提示 macOS 链接目标版本不一致，不影响结果；配置撤权/轮换的并发竞争仍待事件配置回归进一步验证。
- 2026-12-07：`git diff --check` 通过。PC、iOS、真实 Webhook、真实监控源、模型及远端服务器均未做本轮联调。

- 2026-12-07：`cd server && make lint` 通过（golangci-lint，0 issues）；首次发现的 6 处错误字符串大写已修正。`git diff --check` 通过。
- 2026-12-07：`go test ./internal/app -run '^TestTaskMonitorProbe' -count=1` 与 `go vet ./internal/app` 通过，覆盖 owner 隔离、Task revision、Task/Agent 状态、过期和不可检查结果；当前仍是 app 层孤立探测器，未接监控 Worker/API。
- 2026-12-07：事件触发 Portal 管理路由新增创建、读取、轮换与严格 JSON/版本参数单测；`cd server && go test ./internal/api -run '^TestEventTriggerRoutes' -count=1`、`go test ./internal/api -run '^$'`、`go test ./cmd/portal -run '^$'` 通过。仅验证配置管理 HTTP 合同；尚未验证公开 Webhook 接收、实际事件派发、审计与真实来源。
- 2026-12-08：`cd server && go test ./cmd/portal ./internal/api ./internal/app ./internal/worker -run '^(TestEventTrigger|TestMonitor|TestTaskWaitEventIngress|TestTaskMonitorProbe)' -count=1` 通过；覆盖 Webhook 签名入站、配置管理/投递查询、`wake_wait` 派发、Worker 租约与重试、监控 API/Worker 和 Task 状态探测。
- 2026-12-08：`cd server && make lint` 通过，golangci-lint 为 0 issues。首次运行发现 monitor authorization 的无效赋值，已修复后复跑通过。
- 2026-12-08：`cd server && make test` 与 `cd server && make race` 全量通过；race 下 Worker 包通过。链接器有对象文件目标为 macOS 27、当前链接目标 macOS 26.5 的非致命提示。
- 2026-12-08：本地隔离 PostgreSQL 16 中，`go test ./internal/store/postgres -run '^(TestEventTriggerDeliveryPersistenceConcurrencyAndLeaseCAS|TestEventTriggerPersistenceSecretVerificationAndWaitAuthorization|TestPostgresMonitor|TestPostgresTaskWaitEventAndDueClaimWakeExactlyOneTaskLease|TestConversationForkCreatesEncryptedIndependentPersonalAndProjectBranches)$' -count=1` 通过。覆盖投递并发重放、同 ID 冲突、重复指纹待核对、过滤事件、限额、正文/身份清理、配置撤权、监控、精确等待唤醒及加密会话分支。
- 2026-12-08：`cd server && make cover` 通过，总内部覆盖率 45.0%；新建 `domain/eventtrigger` 与 `domain/monitor` 包分别为 86.1% 和 82.6%，达到新增内部包 80% 要求。既有包的较低覆盖率不代表本次新增路径均有覆盖，仍以专项用例和后续补测为准。
- 2026-12-08：`cd server && make generate` 通过；sqlc 更新 `server/internal/store/postgres/sqlcgen/models.go` 以包含本次迁移中的表结构。
- 2026-12-08：`cd server && make it` 全量集成套件运行约 16 分钟后失败。PostgreSQL 用例 `TestPostgresAgentMessageDeliveryReceiptsAndBoundedSourcePages` 报 `agent runtime lease is unavailable`；`internal/worker` 包也返回失败，但当次完整子用例日志未能保留。随后该 PostgreSQL 用例在隔离数据库中单独复跑通过；Worker 的 DSH 恢复、未知 MCP 操作重启恢复和领取任务进程重启恢复三个定向用例通过。定向复跑不能覆盖全量集成失败，因此 `make it` 仍记为失败/待查，不据此关闭相关验收。
- 2026-12-08：Ruby YAML parser 解析 `server/openapi/portal.yaml` 通过；`git diff --check` 通过。尚未验证真实 Webhook 发送方、真实模型、PC/iOS 客户端或远端部署。
- 2026-12-08：OM02 定向验证通过：`go test ./internal/app -run '^TestAgentChildSession' -count=1`；咨询模式和 DSH 子任务恢复/拒绝用例通过，包含 `TestCloudDSHChildResultRecoverySurvivesCommitAndNotificationFaults` 及其 `-race` 复跑。依赖编排、共享写冲突隔离和真实模型并行验收仍未覆盖。
- 2026-12-08：OM08 定向验证通过：`go test ./internal/app -run '^TestMonitorResourceProbe|^TestNewMonitorResourceProbe' -count=1`、`go vet ./internal/app`、Monitor Worker 定向测试及 `-race`、`go build ./internal/worker`。用例使用注入的 Workspace reader；未在本机 macOS 对 Linux `openat2` 实现做端到端验证。
- 2026-12-08：公网网页探测定向验证通过：`cd server && go test ./internal/domain/monitor -count=1`、`go test ./internal/app -run '^(TestMonitorResourceProbe|TestNewMonitorResourceProbe|TestMonitorAuthorization)' -count=1`、`go test ./cmd/portal -run '^$'`。用例覆盖跨页包含、完整读取后确认不包含、截断返回不可检查、无效 URL 不调用 reader、观察不保存正文和会话 owner 授权；未实连公网 URL，也未验证部署环境中的内置 reader 配置、真实 SSRF/重定向行为及监控动作。
- 2026-12-08：OM13/OM14/OM15 后端切片新增定向验证：技能 domain、app（含 `-race`）及 Store 包编译通过；Vault domain/app 及 Store 包编译通过；`go test ./internal/app -run 'TestCloudDSHHub' -count=1` 通过。SkillImport/Vault Postgres 集成测试在子任务首次验证时因未设置 `CH_TEST_DATABASE_URL` 而跳过。Portal 新增技能和 Vault API 测试、`go test ./cmd/portal -run '^$'`、OpenAPI YAML 解析及 `git diff --check` 通过。随后在本机隔离 PostgreSQL 16 中重新执行 00331–00335 关联的 10 个集成用例（结果发布已读回执、监控动作、SkillImport 生命周期和 Vault 生命周期/目标校验）全部通过；首次实跑发现 00335 Goose 函数缺少语句块边界，已修正并从迁移初始化后复跑。两个未修改的 Hub 测试在 SkillImport 子任务首次全量 app 测试中出现等待 call frame 超时，Hub 定向复跑通过；全量测试仍需复验。
- 2026-12-08：新增个人技能 DSH 读取定向测试通过：当前用户 active 列表、owner 隔离、固定版本/摘要、超 64 KiB 拒绝且不截断、空资源文件边界、原技能候选兼容；`go test ./cmd/portal -run '^$'` 在 Broker 注入后通过。Vault 内部读取单测通过；本机隔离 PostgreSQL 16 中 `TestPostgresPersonalVaultUseRechecksTargetRevokedAfterApplicationPrecheck`、`TestPostgresVaultTargetSharedLockBlocksConcurrentRevocationUntilTransactionEnds` 与 Vault lifecycle 测试通过，覆盖撤权与读取串行化及授权线性化语义。
- 2026-12-08：`cd server && make lint` 通过（golangci-lint 0 issues）；曾报告的 SkillImport 命名检查已修正。`cd server && make generate` 在加入 00334/00335 后通过。最终 `cd server && make test race cover` 通过：全仓普通测试、全仓 race 测试及覆盖率测试均通过，内部覆盖率总计 45.1%。macOS 链接器对对象文件目标为 27.0、当前目标 26.5 的提示为非致命环境警告。全量集成套件的历史失败仍以此前日志记录为准，本轮用当前迁移初始化后的 00331–00335 定向 PostgreSQL 用例覆盖相关数据路径。
- 2026-12-08：OM10 的 `go test ./internal/domain/schedule`、`go test -race ./internal/app -run 'TestScheduleFollowup'`、`go test -race ./internal/api -run 'TestScheduleCreateFollowup'`、`go test ./internal/store/postgres -run '^$'`、相关 `go vet` 和 `git diff --check` 通过。隔离 PostgreSQL 16 上 `TestPostgresScheduleFollowupOccurrenceCreatesOneStableReceiptAndWakesExactWait` 与 `TestPostgresMonitorCreateReplayOwnerIsolationAndMicrosecondExpiry` 通过。覆盖一次性跟进、精确等待、授权撤销、重复到期和不创建 Task 的回执；未覆盖已结束 Task 后创建新 Task 的分支（该分支尚未实现）。
- 2026-12-08：最新整合后的 `cd server && make lint` 通过（0 issues），`make test` 和 `make race` 全量通过；OpenAPI YAML 解析、相关 Go 文件 `gofmt` 检查及 `git diff --check` 通过。编译期间有 macOS 27.0 对 26.5 的非致命链接器版本提示。`make test`/`make race` 不替代 PostgreSQL 集成测试；当时的全量 `make it` 失败已在后续修复并复验通过，见本节末条记录。
- 2026-12-08：加入 OM05 GitHub `repository_dispatch`、OM09 监控通知/精确等待动作 outbox、OM11 DSH 监控/跟进工具及 OM01 结果已读回执后，`cd server && make lint` 通过（0 issues），`make test race cover` 通过，内部语句覆盖率 45.1%，`make generate` 通过；`server/openapi/portal.yaml` YAML 解析与 `git diff --check` 通过。隔离 PostgreSQL 16、应用全部迁移至 00333 后，7 个 GitHub delivery、monitor action 和 Task 结果回执集成用例通过。链接器仍提示 macOS 27.0 对 26.5 的非致命目标版本差异；完整 `make it` 的历史失败/待查状态未被本次定向用例替代。
- 2026-12-08：PC 已接入 Task 最终结果已读回执；`cd web/portal && npm run typecheck`、`npm run lint` 通过，`npm test -- --run src/app/api.test.ts src/routes/Assistant.test.tsx` 两个测试文件 625 项通过，覆盖精确最终消息锚点、阶段回复排除及可见后上报。`make pc` 完成客户端构建并启动，实际 morde-pc 主会话可读取和呈现已有消息；测试服务仍未部署本次 API（此前只读状态为迁移 315/337，目标地址对新增接口返回 404），因此未实际写入或验证已读收据。本地 UI 验收不替代真实服务端联调。
- 2026-12-08：Portal 最新整合验证通过：`cd web/portal && npm run test -- --reporter=dot`（83 个文件、1395 项）、`npm run typecheck -- --pretty false`、`npm run lint`；`MORDE_TEST_USER_DATA=/tmp/morde-om19-om20-pc-profile make pc` 构建并启动了实际 `morde-pc`。在实际客户端打开外部事件、条件监控、账户设置/扩展能力页面，确认入口及表单渲染；事件列表和监控列表向指定测试 Portal 请求时返回 404，说明该服务端尚未提供本次候选 API。未提交创建、导入、密钥或其他写操作；OM19/OM20 的服务端联调和真实功能验收仍待候选版本部署后完成。
- 2026-12-08：再次以全新隔离目录 `MORDE_TEST_USER_DATA=/tmp/morde-openmaus-skillshare-pc-profile make pc` 构建并启动实际 `morde-pc`；输入用户提供的测试账号后服务端返回 HTTP 401“用户名或密码错误”，未进入已登录设置页、未创建电脑授权或提交其他写操作，退出客户端并释放 CUA 会话。此项不能作为 OM20/OM19 的真实客户端验收；需取得有效测试账号后再继续。此前使用现有隔离登录态完成的只读页面核验仍按上一条记录。
- 2026-12-08：OM23 iOS 原生应用 Debug Simulator 构建通过，实际 iPhone 17 Simulator 安装并启动了 `morde`；登录页正常显示。由于此前指定 Portal 测试账号登录返回 401，本轮未进入需登录的 Settings 页面，也未写入服务端数据；分支、技能启停/共享、Vault 和结果已读的客户端手工流程仍待有效测试会话与候选服务端。`swift test --package-path clients/nanoMuse/android/src/ios/Morde` 104 项通过，`git diff --check` 通过；这些测试不覆盖 `MordeApp.swift` 的页面逻辑。已读回执当前只做精确 Task final outcome 显示状态核验，滚动消息可见区域同时按屏幕和滚动视口计算。
- 2026-12-08：`git push origin release` 已推送到 `1476f15f`；指定主机 `remote-release.sh pull` 成功同步到相同提交。`remote-release.sh build --no-fetch --jobs 2` 的只读预检通过当前 Portal/迁移状态检查（Portal active、schema 315/315），随后因专用 DSH Engine 中的固定摘要镜像源码与候选 Runtime 不匹配而中止，未进入 P0/build/migration/swap。直接在专用 Engine 构建时，Dockerfile 的 `npm ci` 因该 Engine 无默认网络 bridge 失败；随后在同机普通 Docker Engine 运行 `runtime/morde-cloud-runtime/build.sh` 成功，Node 测试 378 项中 377 项通过、1 项因 gateway 源码不在构建上下文而跳过；同机 `docker save | docker load` 导入专用 Engine 后 RepoDigest 保持为 `sha256:fcee5e5fcb528e71dcdb0f4d58be6a7a4a30a57cc004fc41ae76c2fa7eec7752`，`runtime/morde-cloud-runtime/smoke.sh` 通过。当前 Portal 环境文件仍指向旧摘要，候选摘要未写入服务配置；更新脚本尚未进入 P0/build/migration/swap，测试 Portal API 仍为旧版本，OM19/20 端到端验收待按部署流程发布候选版本后完成。
- 2026-12-08：本轮 `release` 提交 `2a2f2d52` 已由指定主机 `remote-release.sh pull --branch release` 成功拉取并核对。随后 `remote-release.sh build --no-fetch --jobs 2` 只读预检发现当前固定 Cloud DSH 镜像源码与候选 Runtime 不匹配，返回失败；未运行候选 P0、构建、迁移、二进制替换或重启，运行中服务和环境配置未改动。预检保留的主机未跟踪缓存/文件没有清理。需先按部署合同准备并授权切换到源码匹配的固定 DSH 镜像，才能继续通过该构建门禁。
- 2026-12-08：修复全量 PostgreSQL 回归：工具用量超配额校验只用于包含媒体审批的原子提交，普通任务进度继续保存执行器报告的实际用量。`TestPostgresTaskMediaApprovalCommitIsAtomic` 与 `TestPostgresTaskActiveTimeCommitPreservesUsageBeyondCurrentAllocation` 定向用例通过；修复后以隔离 PostgreSQL 16 运行 `cd server && make it` 全量通过（PostgreSQL 包 741.723 秒，Worker 包 655.961 秒）。OpenSandbox 集成因未配置 `CH_OSB_URL`/`CH_OSB_API_KEY` 按项目目标跳过。随后 `cd server && make lint` 通过（0 issues）；macOS 链接器仍有 27.0 对 26.5 的非致命目标版本提示。
- 2026-12-08：OM01 完成来源身份与逐调用授权合同。用户确认触发器授权严格收窄账户/会话既有权限。`go test ./internal/app -run '^(TestTaskSubmissionSourceToolAuthorizationIsAnExactCeiling|TestCloudDSHDefinitionsApplyTaskSubmissionSourceToolCeiling|TestEventTriggerDeliveryDispatcherReconcilesOnlyExactPersistedTaskSource|TestEventTriggerDeliveryDispatcherFailsStaleConfigurationAndUnsupportedActions|TestGoalFollowupReadOnlyToolsUseExplicitAllowlist)$' -count=1` 通过；隔离 PostgreSQL 16 执行 `go test -v ./internal/store/postgres -run '^(TestPostgresTaskSubmissionSource.*|TestDurableRecoveredToolAdmissionRebindsCheckpointUnderNewAgentGeneration|TestAdmitAgentToolCallLinearizesWithConversationSteer|TestChildToolAdmissionUsesRootCheckpointBaseline)$' -count=1` 通过。验证包含精确工具/资源允许、未授权工具和目标拒绝、撤权阻止新调用、同一已派发调用恢复对账、来源重复/并发及现有恢复/steer/子任务准入回归。`go test ./internal/store/postgres -run '^$'` 编译通过。该次记录时 Webhook `create_task` 生产派发仍归 OM05；后续接通状态见 OM05 记录。链接器出现 macOS 27.0 对 26.5 的非致命版本提示。
- 2026-12-08：OM02 完成并通过验证。隔离 PostgreSQL 16 上 `CH_TEST_DATABASE_URL=… make it` 全量通过：PostgreSQL 包 734.866 秒、Worker 包 653.391 秒，其余 Go 包通过；OpenSandbox 集成因未设置 `CH_OSB_URL`/`CH_OSB_API_KEY` 跳过。`cd server && make lint` 为 0 issues，`make generate` 通过，`make test race cover` 全量通过，内部语句覆盖率 45.0%。定向 `-race` 覆盖嵌套子 Agent 完成结果/取消恢复、个人任务子 Agent 恢复，以及 Host 操作审批后同 Workspace 文件继续写入。macOS 链接器目标版本 27.0 对 26.5 的提示为非致命环境警告。真实模型双子 Agent 并行及主 Agent 的完整结果核验归 OM24/T19；未在本项宣称通过。
- 2026-12-08：OM03 完成并通过验证。新增定向 PostgreSQL 集成测试验证事件先于等待提交时保持 `prepared` 并在提交后变为 `ready`，以及授权预检后 Task 取消、修订/授权版本变化、来源撤权和等待过期均不入事件表。原有集成用例继续覆盖 active 等待、精确重放、同 ID 不同条件冲突、唯一 Worker 领取与消费重放。隔离 PostgreSQL 16 上 `CH_TEST_DATABASE_URL=… make it` 全量通过：PostgreSQL 包 717.131 秒、Worker 包 645.774 秒；OpenSandbox 因未设置 `CH_OSB_URL`/`CH_OSB_API_KEY` 跳过。`make generate`、`make lint`（0 issues）、`make test race cover` 通过，内部语句覆盖率 45.0%；`git diff --check` 通过。macOS 链接器目标版本 27.0 对 26.5 的提示为非致命环境警告。
- 2026-12-08：OM04 复核完成。现有全量服务端检查覆盖事件触发 CRUD、密钥只展示一次与 AES-GCM 存储、owner 隔离、目标会话绑定、版本冲突、协议固定、撤权/轮换和投递摘要；`make test race cover` 与隔离 PostgreSQL 16 的 `CH_TEST_DATABASE_URL=… make it` 均通过（PostgreSQL 包 717.131 秒、Worker 包 645.774 秒）。Portal `npm run typecheck -- --pretty false` 通过，`npm test -- --run src/app/api.test.ts` 1 个文件 77 项通过。该次记录时 `create_task` 和 `post_only` 尚未接通；后续由 OM05 完成本地派发，真实第三方仍待验。
- 2026-12-08：OM05 定向验证：`go test ./cmd/portal ./internal/api ./internal/app ./internal/worker -run '^(TestEventTrigger|TestTaskSubmissionSource|TestSubmitEventTriggerTask)' -count=1` 通过。应用层派发及 Task 输入用例通过；隔离 PostgreSQL 16 执行 `CH_TEST_DATABASE_URL=<本机隔离库> go test ./internal/store/postgres -run '^(TestEventTriggerCreateTaskDispatchAndLeaseRecoveryAreExactlyOnce|TestEventTriggerPostOnlyStoresVisibleMessageOnceAndExcludesItFromModelContext|TestPostgresTaskSubmissionSource.*)$' -count=1 -v` 通过。覆盖真实签名接收服务、`create_task` Task/原始消息/来源回执事务、Task 来源授权上限、`post_only` 可见消息与模型上下文隔离、重复及租约过期对账，以及配置撤权后仍安全确认已提交副作用。未实连 GitHub/外部发送方，也未部署候选服务端；macOS 链接器仍提示目标版本 27.0 对 26.5，非致命。
- 2026-12-08：OM05 完成。`cd server && make lint` 通过（0 issues），`make generate` 通过，`make test race cover` 全包通过（内部语句覆盖率 45.0%），隔离 PostgreSQL 16 的 `CH_TEST_DATABASE_URL=… make it` 全量通过（PostgreSQL 包 745.838 秒、Worker 包 665.918 秒）；OpenSandbox 因未设置 `CH_OSB_URL`/`CH_OSB_API_KEY` 跳过。`git diff --check` 通过。HTTP Handler 单测与本地 PostgreSQL/app 集成均通过；未向真实 GitHub/第三方发送请求，也未部署远端 Portal。链接器目标版本 27.0 对 26.5 提示非致命。
- 服务端变更按 server/AGENTS.md 执行 make lint、make test race cover、make generate；涉及 PostgreSQL 或迁移时使用隔离 CH_TEST_DATABASE_URL 执行 make it。新增内部包按项目覆盖率要求检查。
- 修改 DSH Runtime、PC 或页面代码时，分别运行相关目录现有测试；涉及普通用户 PC 流程，再以 make pc 操作实际客户端，iOS 使用原生客户端分别验收。
- 事件、并发和恢复用有界的隔离数据、故障注入及实际调用；真实模型、真实第三方应用、VM 与电脑操作各自记录是否验证，不以模拟结果代替。代码推送与测试服务器操作仅按用户对 `release` 分支及指定主机的明确授权执行；凭据不写入代码、日志、提交或命令输出。
