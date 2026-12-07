# Morde 对话与新闻任务体验修复实施 TODO

依据：[对话与新闻任务体验修复方案](Morde-对话与新闻任务体验修复方案.md)、[AI 对话与长任务进度反馈设计](Morde-AI对话与长任务进度反馈优化设计方案.md)。状态：**进行中**（本地 `release` 工作区，改动未提交）。R00 的历史慢新闻诊断和 R01 的一轮真实搜索/网页读取链路验证已完成，5 次优化前后对照及真实模型验收仍未完成；R02–R07 已有实现和局部验证，但完整验收尚未通过；R08 部分完成。各项只有在实现及对应验收全部通过后才能勾选。

## 修改边界与接口

- 沿用 DSH、现有模型网关、Task、预算、授权及消息发布链路；网页或子 Agent 的执行不能扩大原有权限。实施前核对已接入及上游 DSH 插件，优先复用已有能力，不另建 Agent 循环。
- 任务动态与会话改为并行视图；本清单的导航要求覆盖进度设计及 [Hermes 既有 TODO](Morde-Hermes对话与复杂任务优化实施任务todo清单文档.md) 中 T17/T18 的消息跳转要求。实施时补充新规则和验证记录，保留原编号及历史证据。
- **已有内部合同：** 会话路由与 DSH `agent_tool_profile`、`dsh_delegate` / `dsh_job_get` 调整受控工具选择和结果回收；`morde_web_search` / `morde_web_read` 保留授权、地址和错误边界，若参数或结果合同变化，同步调用方及测试。原 `Task.outcome` 继续负责正式结果，不新建交付状态。
- **拟新增进度合同：** `morde_report_progress(summary, fact_refs)` 由服务端绑定主 Agent、用户、会话、Task 和当前修订，只接受同任务当前修订已提交且受权的事实；复用消息持久化和 `task.message`。通过现有 `X-Morde-Conversation-Message-Kinds` 协商新增 `task_progress`；未声明的旧客户端继续使用现有状态和结果。消息、回执和通知的原子与幂等规则按进度设计 §5.4 实施。
- **拟扩展 Task Agent 投影：** 按进度设计提供可选 `activity_progressed_at`，仅表示受权活动状态变化，不能把心跳当成果；同步服务端合同、OpenAPI、PC 和 iOS。任何接口、持久结构或状态语义变动均同步实现、调用方、测试与相关文档。

## 推荐顺序

先执行 R00，按其证据实施 R01–R03；再依次完成 R04–R07，最后由 R08 做真实链路验收。R01 与 R02 如并行：R01 只写 `server/internal/mcpconnector/`、`cloud_dsh_mcp_builtin.go` 及其测试、`deploy/single/search/`；R02 只写路由、`cloud_dsh_session_tree.go`、Runtime 及其测试。其他共用 Broker、提示词或测试文件待 R01 完成后串行整合，同一文件同一时间只由一个实现者修改。

- [ ] **R00（进行中；历史诊断/局部观测已完成，待建立 5 次对照基线）复现并建立耗时基线**
  - 修改：本清单验证记录；必要时在现有 `server/internal/worker/*observability*`、Runtime 和 PC 观测中补足有界阶段计时。
  - 验收：优先定位本次新闻请求，核对网页错误、实际路由/子任务、预算与交付记录；记录 PC 发送到完整答复及排队、路由、模型、搜索/读取、重试和发布各阶段耗时。固定基线候选和环境，普通问答、新闻查询及冷/热启动各典型场景在优化前至少测 5 次并记录失败。历史证据缺失则说明缺口并重放可比场景，不猜根因；记录不含正文、凭据或私有推理，遵守现有本地追踪边界。
  - 当前诊断：授权测试服务器上找到本次历史新闻任务（内部 task `qcc6uwr0`，09:45:59 受理，09:48:19 进入等待用户），从路由开始到路由结束为 **18.684 秒**；Agent 尝试 **119.046 秒**，其中根 DSH 会话 **105.380 秒**。网页搜索 3 次共 **29.560 秒**；网页读取 5 次共 **54.263 秒**（3 次失败共 **45.696 秒**，2 次成功共 **8.567 秒**）；模型成功调用约 **9.078 秒**，最终拒绝在 **175 毫秒**内返回；发布约 **0.3 秒**。搜索与读取共 **83.823 秒**，约占 Agent 尝试时长的 **70%**；失败读取约占 **38%**。持久记录显示 profile 为 `web_research`、只有根 Agent session，没有子 Agent；因此任务按串行方式探索，未并行核验独立来源。3 次失败读取的 URL/request digest 不同，历史工具结果和失败代码未保存，无法从旧记录确定 TLS、HTTP 或正文解析原因。最后一轮模型调用在派发前因 `quota_exhausted / model_budget_below_stage_minimum` 被拒；任务自身仍有 **26,226/50,000** token、工具 **92/100**，所以不是任务 token 总量或工具次数耗尽。历史事件未保留受限额度维度，无法判定是账号、项目、模型能力还是上下文容量。
  - 2026-12-07 本地补充测量（非 5 次对照基线）：未限定引擎的三次 SearX 新闻查询分别耗时 **12.05 / 5.24 / 2.77 秒**；固定 `!mgn` 的 `day` / `week` 查询耗时 **0.27 / 0.19 秒**，但返回相同且含旧日期候选的结果。完整本地 DSH + MCP 新闻工具链用例 **6.87 秒**，含测试初始化与数据库操作、使用合成模型。该数据说明引擎选择和上游响应会造成波动，不代表真实模型或端到端用户时延改善。
  - 当前实现与验证：路由阶段新增有界 OTel 阶段事件，聚焦未来请求的上下文加载、模型解析和分类耗时；新闻查询转入受限的并行研究 profile。预算拒绝的 OTel 事件新增额度维度与可用/最低输出 token 等白名单字段，不记录原始请求或服务商错误。2026-12-07 又为内置网页工具补充队列等待、MCP 启动/握手、上游工具调用和总耗时事件；仅记录固定工具名、阶段、状态和毫秒数，不记录 URL、查询词或正文。路由对历史任务的总阶段约 **18.684 秒**，但旧追踪未拆分出分类模型调用耗时，不能把全部延迟归因于分类器。新增明确近期时间范围的独立新闻查询快路径，满足上下文与任务候选完整、无附件及无待处理前序等条件时跳过语义分类；其他/有歧义请求仍走原分类器。路由阶段新的分段事件用于后续请求查明各阶段耗时。该改动尚无真实请求前后耗时对比。**历史慢任务诊断已完成，优化后真实端到端基线尚未测量**；三类场景各 5 次的基线与对照仍待做。

- [ ] **R01（部分完成，依赖 R00）修复网页读取与可证实的慢环节**
  - 修改：根据 R00 的失败分类调整 `server/internal/mcpconnector/builtin_search.go`、`server/internal/app/cloud_dsh_mcp_builtin.go` 和 `deploy/single/search/` 解析补丁；修复重定向、编码、正文/日期提取等实际缺陷，控制等待和重试。动态页面仅使用已有且已授权的浏览器能力，无法读取则说明限制或改查其他公开来源。
  - 验收：可控页面覆盖正常读取、重定向、编码、超时和拒绝；真实公开新闻页面能核对正文与日期。重复失败有界，保留目标地址/TLS 校验，不把搜索摘要当已读正文；改动对 R00 确认的耗时或失败原因有可复现改善。
  - 当前实现与验证：普通 HTTP URL 读取省去不必要的预检 HEAD，保留有界流式 GET；浏览器求解路径仍保留 HEAD。工具失败新增安全分类并写入追踪，不写入原始 URL 或服务商错误；覆盖 pinned `mcp-searxng@2.10.0` 实际 TLS/URL 格式错误文案；研究会话对同一查询/URL 拒绝未决或成功的重复调用，确认失败最多允许一次重试，继续失败后要求换来源，避免相同请求无限消耗网络时间与模型回合。2026-12-07 本地 `npm run test:morde-patches` **24/24 通过**，覆盖正常内容、文章正文/日期抽取、GB2312、超时、403 拒绝、不安全重定向、私网 URL 拦截及无 HEAD 额外往返；`go test ./internal/mcpconnector` 与错误分类/重试边界定向测试通过。使用本地 patched reader 实际读取 NASA 公开新闻页，3 个 1200 字窗口内核对到标题、发布时间和正文，耗时 **2.44 秒**。新增本地实际检查：固定 `!mgn` 搜索 MCP 用例 **0.93 秒**通过；公开 Tencent 新闻页的标题、日期及正文读取用例 **0.94 秒**通过；本地 SearXNG + MCP + DSH 合成模型的搜索→原文读取→结果回合 **6.87 秒**通过（不包含真实模型）。另直接比较 `!mgn` 的 `day`/`week` 查询，返回相同的 5 条候选，包括标题中有 `2026-09-02` 的旧页面，且没有 `publishedDate`；这证实上游映射参数不等于服务商确实按日期过滤。现已在搜索工具说明中明确时间范围只是提示，必须核对原文日期，过旧/缺日期时换来源而不重复相同查询。历史失败不能证明由 HEAD 或重复同一 URL 导致；实时单轮验证不代表真实新闻任务提速，日期过滤可靠性和优化前后性能仍待实测。
  - 2026-12-07 追加修复：`mcp-searxng` 对正文超限及转换后空正文原先返回普通消息，`IsError=false`，会被工具账本误记为成功。补丁现将不可读、空正文和超限正文转成受控内容错误；Portal 继续只保存 `content_extraction` 等白名单类别。旧补丁缺少该语义时只禁用网页读取，不阻止搜索或服务启动。新增空页/超限页 fixture、补丁兼容检查及错误状态回归；`npm run test:morde-patches` **24/24 通过**，`go test ./internal/mcpconnector -count=1`、`go test ./internal/app -run '^TestBuiltinSearch' -count=1` 通过。MCP 启动和上游请求的拆分计时已加入 Trace；它能区分本地排队/进程启动与工具请求整体时延，但还不能把远端 DNS/TLS/下载/解析继续细分。R01 仍待真实模型任务、日期质量和优化前后对照验收。

- [ ] **R02（进行中；Runtime 强制委派及真实模型验收待完成，依赖 R00）接通主 Agent 的新闻分工**
  - 修改：`server/internal/app/conversation_route_decision.go`、`server/internal/worker/cloud_dsh_session_tree.go`、现有 Broker 和 `runtime/morde-cloud-runtime/src/engine.mjs` 的工具选择；复用 `wide-research`、DSH 子会话和已有结果回收。检查 `web_research` 限制及检查点固定工具定义，按授权选择可委派模式，不改写旧检查点。
  - 验收：两个可独立核查的新闻来源由至少两个子 Agent 实际执行并返回，主 Agent 依据真实结果汇总；简单问答不强制委派。覆盖子任务失败、取消、重启恢复、旧修订和重试，不串用户或重复派发。
- 当前实现与验证：历史任务实际存储 profile 为 `web_research` 且只有一个根 session，未发生子 Agent 委派。新闻查询路由现会把日期/检索意图明确的 `action=new` 提升到受限的 `web_research_parallel`，即使分类器漏掉 profile；对“昨天/今天/最近/最新/本周”等明确近期查询，在上下文完整且无活动任务候选等歧义时可直接选用同一受限 profile，跳过一次语义路由模型调用；非近期、否定或指向先前内容的提问继续走原分类器。并加强 Runtime 指令，要求宽泛新闻先用 `run_in_background` 并发委派至少两个独立来源/类别，再由主 Agent 回收并核验实际结果；最多 3 个，窄查询不凑子 Agent。原有禁止递归委派及事务并发限制保留。Runtime 网页研究守卫 **14/14**、实际双后台子 Agent 并发及结果回收测试 **1/1**、新闻路由 **3 项**、新增 worker 快路径/歧义保护定向测试及 worker 并行 profile 定向测试均通过。该测试证明当前 DSH Runtime 能执行双后台子 Agent，并不证明真实新闻模型一定调用委派；历史任务无子 Agent，真实模型结果质量、取消/恢复仍待端到端验证。

- [ ] **R03（部分完成，依赖 R01、R02）保证新闻结果能够交付**
  - 修改：`server/internal/app/model_output_budget_plan.go`、相关预算准备/结算及 `task_terminal_delivery*`；按 R00 查明最低预留不足的具体原因，减少无效探索，为最终整理保留必要预算，复用现有 `outcome` 发布到原会话。
  - 验收：预算充足时输出至少两条不同新闻的要点、实际读取的来源链接和可核实发布时间，按用户时区区分“昨天”的发布时间与事件时间。来源或预算不足时如实交付可证实部分及缺口；预算不超限，重试/恢复不重复发布，不以工具调用成功冒充新闻交付。
  - 当前实现与验证：最低输出预算拦截记录安全的可用量、最低需求、输入预留和限制维度；DSH 拒绝写入白名单追踪事件。针对发现的保守门槛，带工具的模型请求最低预算从已验证输出上限的 1/8（最高 2,048）降为 1/32（最高 512、最低 16）；实际输出上限和账号/项目/提供商硬预留不变，仅让尚有小额额度时可尝试简短答复。预算边界定向 Go 测试、`go test ./internal/app` 通过。2026-12-07 本机临时 PostgreSQL 集成测试通过：迁移回滚、阶段最低预算拒绝与结算、工具调用并发预留/释放/未知结果保留、工作项全量调用统计、进展事务及终态预算诊断。测试发现并修复 00320 工具账本迁移复合外键、00321 回滚 SQL 分隔符、已结算调用的迟到派发回报幂等处理，以及两个集成测试夹具身份复用问题。历史记录未保留本次调用的精确额度维度，真实模型新闻任务仍待复验；额度低于新门槛仍会安全拒绝，不能宣称结果已确保交付。

- [ ] **R04（部分完成，依赖 R02、R03）优化实际生效的 System Prompt**
  - 修改：对照 [Muse system_prompt](../muse-data/docs/muse-all-materials/system_prompt.md)，调整 `runtime/morde-cloud-runtime/src/SOUL.md`、`server/internal/app/SOUL.md` 和路由/任务提示；两份 SOUL 当前一致，修改后保持一致，保留 Morde 身份、真实工具与授权。
  - 验收：普通问答、新闻、多任务、用户纠正和失败场景均能围绕当前要求自然答复；需要时真实委派并核验依据，不照搬 Muse 专属工具或虚构执行。记录真实模型结果，提示词或 mock 存在不等于通过。
- 当前实现与验证：两份 SOUL 字节一致；在既有事实核查、工具使用、诚实表达、授权及自然沟通规则上，补入 Muse 中适用于 Morde 的温暖、好奇、尊重、匹配用户节奏与简单表达但不简化实质等风格要求，并避免照搬 Muse/Meta 身份、具体产品信息和越权指令。提示保持精简；2026-12-07 `go test ./internal/app -count=1` 全包通过，包含 SOUL 和 prompt 预算回归。获授权尝试用合成请求调用 DeepSeek 网关 4 次，均被认证拒绝，未取得模型回答；真实模型普通问答、新闻、并行任务及失败场景的行为验收仍未完成。

- [ ] **R05（部分完成，依赖 R04）创建与修改任务时自然承接**
  - 修改：会话路由、`server/internal/store/postgres/task_revision_start.go`、PC 消息状态及 iOS 会话展示。复用 `task_start_plan`：排队只说等待，真实启动后在原会话显示短计划；缺计划时在启动事务保存真实兜底，不增加一次模型调用。修改按已收到、已应用或未知分别表达。
  - 验收：创建、修改、并行任务、失败和重连均显示正确任务的真实状态，重复事件不重复承接。按进度设计的受控场景，每端 20 次中至少 19 次在修订启动后 2 秒内显示一条承接；这不是任务完成时限。
  - 当前实现与验证：启动事务在缺少有效短计划时，现在会为能绑定原用户消息的首个修订持久化确定性承接“已开始处理你的请求。”；不增加模型调用，保留 `task_start_plan` 兼容协商。`go test ./internal/store/postgres -run TestTaskStartAcknowledgementContent -count=1` 通过。2026-12-07 在本机临时 PostgreSQL 上运行 `TestConversationAcknowledgementAppearsOnlyAfterTaskRevisionStarts` 与 `TestConversationAcknowledgementStaysOnOriginalTaskMessageAcrossRevision`，**2/2 通过（2.794 秒）**，确认任务启动前不提前确认、启动后能确认，且修订确认仍锚定原请求。尚未测量 PC/iOS 承接时延，也未验证快速完成、修订竞争和重连幂等。

- [ ] **R06（部分完成：PostgreSQL 事务已验证，待真实客户端验收；依赖 R02、R05）提供有依据的阶段反馈**
  - 修改：`server/internal/app/cloud_dsh_tool_broker.go`、会话消息/来源回执 Store、Task Agent 投影及 PC/iOS 消息解析；按进度设计 §5.3–5.4 实现拟新增进度合同和可选活动时间，必要时同步迁移与 `server/openapi/portal.yaml`。
  - 验收：仅主 Agent 可引用当前修订的受权已提交事实发布阶段消息；无事实、跨任务、旧修订、撤权或内容冲突被拒绝。重复调用、同来源重放及重连最多显示一次；旧客户端不误判结果，心跳不生成进度，正式结果仍独立发布。
- 当前实现与验证：服务端新增 `morde_report_progress(summary,fact_refs)`，仅当前修订的根 Agent 可基于同 Task 已提交、可读的成功/失败 Task step 发布进展；服务端重新核对 Task/修订、账号授权、租约、工具调用准入和 steer 状态，并在 PostgreSQL 事务中原子写入受保护的对话消息、来源集合、幂等回执、`task.message` 事件和对象变更。相同来源与内容重放不重复生成消息；工具计入 Task 调用预算。新增 `task_progress` 消息类型采用逗号分隔的能力协商，旧客户端不声明时仍隐藏该类消息；迁移 `00317` Down 在已存在进展记录时拒绝破坏性回滚。事实范围目前只支持同 Task、当前修订下已提交的 Task step，不支持其他活动来源或工作项。PC 个人/项目会话与 iOS 均已订阅该类型，将其显示为独立“进展”，隐藏来源片段，且不当作最终答复、结果回执或项目最终交付。2026-12-07 `go test ./internal/app`、`go test ./internal/api` 通过；本机临时 PostgreSQL 上新增 `task_progress_message_integration_test.go`，3/3 通过，覆盖原子消息/事件落库、同调用重放、来源集合去重、事件写失败时的事务回滚及未准入/伪造来源拒绝。测试发现并修复 Store 错误地对缺少 `SupervisorID` 的 `ModelTaskFence` 调用 `AgentInstanceFence.Validate`、使所有进展提交失败的问题；现改为验证传入围栏并在事务内重核数据库中的 Agent/授权/租约。`swift test` **104 项通过**，arm64 模拟器 `xcodebuild build-for-testing` 通过；Portal typecheck 与进展/协商定向测试通过。完整 PostgreSQL 套件、PC/iOS 真实后端交互和断线重连尚未验收。

- [ ] **R07（PC 部分完成，依赖 R05、R06）让对话与任务动态并行**
  - 修改：`web/portal/src/routes/Assistant.tsx` 和 iOS `MordeApp.swift` 的对应结果消息入口与任务导航；移除消息中的“查看任务动态”入口，任务详情由独立入口访问，查看任务不自动切换会话。保留正式结果与 Task 的服务端关联及用户确需处理的审批等入口。
  - 验收：实际 PC 切换两个会话、查看来自不同会话的任务，当前对话保持不变且结果回到正确原会话；iOS 检查对应消息入口和任务导航。覆盖分页、重连与撤权，并更新既有 T17/T18 的新要求及验证记录，不覆盖历史结果。
- 当前实现与验证：移除聊天结果消息中的“查看任务动态”按钮；点击任务摘要在独立工作区打开任务详情。2026-12-07 `Assistant.test.tsx` **543/543 全部通过**，覆盖共享事件流、多任务游标隔离、重连、消息状态更新、审批与权限刷新；测试夹具现已拦截统一 `/api/tasks/events/stream`，断言按任务 ID 的游标映射和选中任务优先级。另有此前 `pnpm run typecheck` 发现 `budget_protection` 新枚举缺少用户文案映射，现已补“已达到本周期预算保护上限”，重跑类型检查通过。此前一次完整回归为 520/543；逐项定位后确认 23 项来自测试仍按旧轮询/每任务独立 SSE、未拦截统一事件流，以及单次 mock 把打开详情时的刷新误作审批后刷新，已更新断言和读取顺序，再跑完整文件后 543 项全通过。`git diff --check` 通过。本机 `make pc` 已启动实际客户端；原生界面确认消息中无该按钮、任务列表可独立打开，打开“看看昨天有什么新闻”任务后当前“主会话”仍保持显示。iOS 已移除个人与项目对话结果/恢复消息的任务详情跳转；`swift test` **104/104 通过**，arm64 模拟器 UI 测试 runner 成功构建。未运行 UI 交互测试：本地 Portal 登录 fixture `127.0.0.1:49713` 未启动，恢复用 loopback `127.0.0.1:49379` 连接被拒绝。跨两个会话结果归属、分页、断线重连与撤权仍待真实客户端验收；启动 PC 期间观察到两条 HTTP 404，未在本次定位。

- [ ] **R08（部分完成，依赖 R01–R07）端到端复验并记录结果**
  - 修改：本清单及相关设计/TODO 的验证记录；不以组件或模拟测试代替真实客户端结果。
  - 验收：以 `make pc` 启动实际 `morde-pc`，使用隔离数据和获授权的真实模型/公开新闻重放新闻任务；另用可控网页/模型验证故障及恢复。真实 PC 验证普通问答、两子 Agent、新闻交付、并行任务、任务修改、断网重连和独立任务动态；iOS/跨端按进度设计验收。每个典型冷/热场景优化前后各至少 5 次，记录单次/中位数、成功/失败/超时和主要阶段变化，确认整体耗时可复现改善且答复质量不下降，不设统一完成时限。缺少真实环境则标为待验证。
  - 当前结果：本地隔离用户目录下，通过 `make pc` 启动实际 PC，向合成服务端发送两条独立消息，均在界面中收到回复；PostgreSQL 验收夹具核对到两条用户消息和两条助手消息。真实新闻搜索/读取与合成 DSH 结果回合通过，公开页标题、日期和正文匹配。首次夹具进程因测试清理阶段的 `http.Server.Shutdown(context.Background())` 等待 SSE 长连接而挂到 6 分钟超时；已给该夹具加 2 秒有界关闭并超时后强制关闭连接，复跑 **PASS (274.37 秒，含 PC 冷构建/启动等待，不能作为消息响应耗时)**。只读复核最新 xcresult 后更正此前的 iOS 错误归因：恢复状态 UI 测试在 App 启动前，由测试 runner 直连未启动的 `127.0.0.1:49379` fixture，实际错误是 `NSURLErrorDomain -1004`（无法连接主机）；另一个登录 UI 失败没有保留 failing URL 和底层错误，现有证据不能确认是 `-3003` 或 URLProtocol 缺陷。目标导航断言未执行，iOS UI 不能记作通过。真实模型、真实新闻交付、iOS/跨端及 5 次优化前后对照仍未完成，不能据此宣称整体性能或真实模型答复已修复。

## 验证记录

本轮新增代码修改和自动验证在本地 `release` 工作区（开始时 HEAD `537c8df8c`）完成，改动尚未提交。为定位用户指定的新闻任务，经授权只读查询了测试服务器的任务事件、Trace 与安全错误字段；没有在服务器写入、更新或部署代码，也没有发送文件。另获授权尝试 4 次只含合成内容的 DeepSeek 网关请求，均返回认证拒绝，未获得模型结果。

- 本次回归复验：`Assistant.test.tsx` 完整文件 **543/543 通过**；共享流事件与审批状态定向回归 **6/6 通过**，另一个事件流定向组 **9/10 通过**后发现“断线重连用例的 3 秒等待与服务端 3 秒退避同边界”，将测试窗口改为 5 秒；随后完整 543 项回归全通过。Portal `pnpm run typecheck` 在补齐 `budget_protection` 文案后通过。`git diff --check` 通过。早期失败项现已复验通过，不再列为未通过。
- 新闻实时链路：本地 `TestBuiltinSearchWithLocalSearxng` **PASS (0.93 秒)**；`TestBuiltinSearchReadsPublicNewsPage` **PASS (0.94 秒)**，验证指定公开原文可读并包含标题、发布日期和正文；`TestDSHLiveNewsSearchAndRead` **PASS (6.87 秒)**，实际调用本地 SearXNG 与 patched MCP 搜索/网页读取并写入工具操作记录，模型为本地合成替身。`!mgn` 直接检查发现 day/week 返回相同旧候选且不带发布日期；工具描述和 `deploy/single/search/README.md` 已记录这一限制及核验规则。以上不证明真实模型可按用户时间范围稳定交付新闻。
- 相关回归：`go test ./internal/app -count=1` **PASS (39.101 秒)**；`go test ./internal/mcpconnector -count=1` **PASS (1.170 秒)**；搜索工具提示定向测试 **PASS**；`npm run test:morde-patches` **24/24 PASS**；`gofmt -d`（本次触及的 Go 文件）与 `git diff --check` 无输出。一次早期 app 定向测试因测试辅助函数同名无法编译；当前工作区已使用唯一的预算测试辅助函数名，完整 app 包重跑通过。
- 2026-12-07 本轮网页失败语义/计时复验：`npm run test:morde-patches` **24/24 PASS**（包含空正文、超限正文、HTTPS/私网、字符集、重定向及 patcher 幂等）；`go test ./internal/mcpconnector -count=1` **PASS (1.256 秒)**，覆盖缺少新失败语义标记时拒绝网页读取及 Trace stage 事件；`go test ./internal/app -run '^TestBuiltinSearch' -count=1` **PASS (1.081 秒)**；`go test ./internal/tracing -run '^TestMakeSpanRecordStoresOnlyAllowlistedMetadata$' -count=1` **PASS (1.362 秒)**，验证新耗时事件只保留允许字段。第一次回归暴露两个 patcher 合成夹具缺少 `completeConversion` 源码锚点，以及 exporter 未允许 `morde.tool_name`；补全夹具和事件 allowlist 后全部复验通过。
- 2026-12-07 新闻路由优化复验：历史记录仅能确认总路由阶段约 **18.684 秒**，无法从旧 Trace 拆分分类模型的具体耗时；为消除可避免的分类调用，新增近期新闻独立查询快路径及歧义保护。最终改动后 `go test ./internal/worker -run 'TestConversationRouteWorkerFastStartsIndependentNewsLookup|TestConversationRouteWorkerDoesNotFastStartNewsWithTaskAmbiguity' -count=1` **PASS (1.038 秒)**；`go test ./internal/app -run 'TestConversationRouteExplicitNewsLookupIsNarrowAndRejectsNegation|TestConversationRouteWebLookupUsesTaskAgentAndSynthesis' -count=1` **PASS (0.931 秒)**。此前完整 `go test ./internal/app -count=1` **PASS (74.836 秒)**。首轮 worker 回归因测试夹具缺少任务发起人身份而提前失败，补齐有效身份后复验通过。快路径不会使搜索、原文核验或最终交付变快；真实端到端时延、新闻质量与子 Agent 实际委派仍未验证。
- 本轮追加验证：在独立临时 PostgreSQL 16 容器运行 `CH_TEST_DATABASE_URL=… go test ./internal/store/postgres -run '^TestPostgresTaskBudgetRevision' -count=1 -v`，**8 个主用例及 5 个失败关闭子用例全部通过**，覆盖预算修订回放/审计证据、授权与租约围栏、共享工作项、并发 CAS 和多项目快照。首次执行暴露新集成测试缺少 `time` 导入；已补齐并全量重跑通过。临时数据库容器在验证后清理。
- PC 与夹具：使用 `/tmp/morde-news-pc-e2e-20261207-rerun` 隔离用户数据，通过实际 `make pc` 客户端登录本地 `TestConversationBrowserAcceptance` fixture，发送两条消息并在 UI 看到两条快速回复；PostgreSQL 中核实两条 user 和两条 assistant 消息，`TestConversationBrowserAcceptance` **PASS (274.37 秒)**。首次复跑已在数据库写入正确消息与回复，但测试清理等待 SSE 长连接导致测试超时；将 fixture 清理改为 2 秒 `Shutdown` 加强制 `Close` 后复测通过。该总时长包含 PC 构建和人工启动等待，不代表聊天处理时间。停止本轮临时 PostgreSQL 与 SearXNG 容器。
- 未通过/未覆盖：完整 PostgreSQL 集成套件未运行；目前只选择性覆盖进展消息、任务启动确认、预算修订、工具账本与迁移事务。iOS UI 测试未进入目标导航：已确认的 -1004 来自启动 App 前请求未启动的恢复测试 fixture；另一条登录 UI 失败缺少 failing URL 和底层错误，尚不能归因或修复。需由本地测试脚本先启动 Go fixture、验证可访问，再重跑 UI 测试；不得按当前证据修改 App 登录网络层。`make pc` 启动期间记录两条未归因 HTTP 404。DeepSeek 网关 4 次认证均被拒绝，没有真实模型输出；因此无真实模型新闻任务基线与复验。历史网页读取失败的网络/HTTP/解析类别和额度拒绝的具体限制维度未保留；新增 Trace 需在后续重放确认。R00 要求的普通问答/新闻/冷热启动各 5 次对照尚未完成，R01 的真实模型新闻和日期质量验收、R02 真实模型实际并发委派、R05–R07 完整真实客户端验收仍待验证。不能宣称整体速度或新闻交付问题已端到端修复。
- 记录限制：历史新闻任务数据仅用于本地诊断记录。三类典型场景各 5 次的优化前后耗时、准确性和成功率对照必须后续补测，完成前不得勾选 R00–R08 或宣称最终修复完成。
