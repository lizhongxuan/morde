# Morde Harness 最终流程测试用例

## release-muse 合并冲突与跨层回归（2026-11-25）

- **合并取舍：**以 `release` 的 `47c5da30` 及 Muse 目标设计为基线，处理 `release-muse` 的 `5fedbcd9`。保留目标分支已经实施的 E01–E12/P3 后续修正；旧分支的失败验证整批不交付、未知已派发调用直接重放等与目标不符的行为不引入。历史分支记录仅供追溯，不作为当前合同。
- **本次修复：**服务端下发的 `dsh_delegate` 带计划步骤和修订字段时，Runtime 原来会拒绝启动。现覆盖旧无 selector 格式及新格式的模型、IPC 和账户 Runtime 链路；成对且有效的 selector 交由服务端继续校验授权和依赖。按锁定的 `sqlc` 版本更新原本过期的生成结果，并调整批量查询列顺序以保持现有映射类型。
- **自动化：**Runtime `npm test` 252 项通过；隔离暂存快照的服务端 `make test` 通过（在更新 sqlc 生成文件前），随后最终 SQL 方案的 `go test ./... -run '^$'` 编译通过；本地 PostgreSQL 的计划步骤、子任务、事件链、验证、交付与批量任务定向回归通过。离线使用本地缓存完成 `make generate`，再次生成结果一致。测试均未上传或发送文件。
- **其他检查与限制：**`make cover` 通过，总语句覆盖率 45.0%（未包含完整 PostgreSQL 集成覆盖）；首轮隔离副本缺资源的用例在补齐后通过。全量 `make race` 首轮有两项模型启动等待超时，降载后这两项和完整 `make race` 均通过。`make lint` 按 v2.15.0 报 38 项，所涉文件在暂存合并相对 `47c5da30` 均无修改。全量 PostgreSQL `make it` 因测试规模及耗时中止，定向通过不代表全量通过。
- **验收边界：**上述测试使用本地隔离数据及模型 fixture；未运行真实 PC + 真实模型端到端验收，不能据此宣称整体 Muse 体验已完成。

> **D-01 当前复验（2026-11-25）：**安全失败回送、R20 source consumer、budgeted ModelGateway、持久 facts/fallback 和原会话原子发布已实现，App/Worker 与 loopback PostgreSQL 定向回归通过。D01-2 的 verdict 读取现绑定 settled 执行响应和当前授权，并有撤销 client installation 后四入口降级回归。源码 `morde-pc` 可见提交的合成失败恢复消息，但未显示 Agent 回复或进度，因此真实 PC/DSH 验收未通过；D01-5 H07 仍 pending。详细证据见本文件末尾[当前 D-01 实现与验收记录](#d01-implementation-validation-20261125)。

<a id="merge-route-correction-20261125"></a>
## 合并后 Muse 路线偏离修复（2026-11-25）

- **基线与范围：**`release` 的 `53fe1461`，开始时工作树干净。仅修改本地代码、测试和文档；未连接远端、发送消息或上传文件。DSH 仍为唯一 Agent Runtime。
- **本地自动化：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -count=1` 通过；`go test ./internal/worker -count=1` 通过。此前 macOS 自带 Bash 缺少 `mapfile` 导致 smoke 记账测试失败，已改为兼容 Bash 3 的逐行读取，并单独复验 `TestSmokeGateAccounting` 通过。App 定向测试覆盖门禁结果回送、重放、撤权、复合命令不计通过、旧修订和写入后的测试失效；Worker 固定模型 fixture 覆盖失败工具结果回同一 Session 与两层委派。固定模型不证明真实模型恢复能力。
- **隔离 PostgreSQL：**一次性 loopback PostgreSQL 16 上结果批次与 E09 账本定向用例通过，命令和补充结果见本条下方。混合 PASS/FAIL 结果均能发布，FAIL 明示未通过；E09 测试修复了旧夹具的 session、摘要和事件序号，并核对审批绑定缺失/错误时不算验证通过。此 E09 夹具没有独立内容证据，修复任务的独立 H07 也因缺少工作区版本/覆盖证明而保持 pending，不是完整 PASS 证明。
  `CH_TEST_DATABASE_URL=<loopback DSN> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^(TestPostgresTaskValidationApprovalBindingsAcrossLedgers|TestPostgresTaskValidationFactsResolveWithE09Ledger|TestPostgresTaskValidationFactsTreatHubOperationAsExecution|TestPostgresTaskValidationFactsTreatPendingRequestReconciliationAsExecution|TestConversationResultReceiptSeparatesCompletionFromCurrentValidation|TestConversationResultReviewDeliversMixedValidationStates)$' -count=1 -v`：6 个测试入口通过；其中 MCP 与 Workspace 分别覆盖匹配、缺步骤及摘要不匹配，已派发 Hub 命令与未决工具对账保持审批事实 unknown。
- **实际 PC：未通过。**用独立 `MORDE_TEST_USER_DATA` 和本地合成 fixture 运行 `make pc`，构建成功并出现登录界面；填写时目标窗口的可访问树消失，无法核实登录或继续交互。fixture 最终超时；没有执行用户业务消息、Task、上传或远端操作。本项不能代替实际 PC 的失败交付和恢复验收。
- **仍待修复/验收：**FAIL 原因尚未作为事实进入主 Agent；完成阶段门禁仍可能直接等待用户；R20 的 source 消费 Worker、预算及原对话发布未完成；R19-A 非路由文件意图、R21 超过 128 KiB 的 Task 初始消息仍待实现。测试命令识别不能单凭退出码证明实际测试数量、完整覆盖或不可变工作区版本，因此修复任务的独立 H07 暂保持 pending；其他工具写入、工作区并发变化及 Hub/沙箱等操作的完整独立核验仍不足。真实 DSH/模型、跨端、真实云端与视觉规范符合性均未验；公共合同 v1 已由 A-01 发布；UI 规范文件仍缺失。

> **文档性质：** 本文是《[Morde Harness 最终流程与实现规格](../Morde_Harness_最终流程与实现规格.md)》的测试用例和执行记录模板；实施顺序与任务状态以《[Morde Harness 实施任务 TODO](../Morde_Harness_实施任务_TODO.md)》为准。用例定义目标行为，不代表当前功能已通过。
>
> **数据边界：** 只使用本地隔离环境、测试账号和合成文本；测试数据与产物留在本地，不上传或发送文件。不连接生产数据库、生产电脑或生产发布环境。真实模型用例只发送合成文本，并记录实际模型和用量，不记录密钥。

## 1. 目标与范围

验证最终流程从消息持久受理、上下文装配和意图路由，到 DSH 执行、服务端授权、恢复、证据门禁与原会话交付的闭环。重点确认普通对话不会被后台任务阻塞，超过上下文窗口的长会话能保留并找回授权历史，长时间运行能持续推进且可恢复。

| 测试层 | 覆盖范围 | 通过证据 |
|---|---|---|
| 自动化回归 | 路由、上下文预算、摘要/压缩、投递、幂等、权限、账本、检查点、交付门禁 | 对应 Go、Node 和隔离 PostgreSQL 测试结果及记录 ID |
| 真实模型验收 | 单条输入超过 8K tokens、累计历史超过模型窗口、真实回复与原文回查 | 模型标识、窗口/Tokenizer、输入统计、消息与会话 ID、可核查回复 |
| 耐久与恢复 | 至少 60 分钟长对话/任务、追问、客户端重连、服务端恢复 | 起止时间、各阶段活动/任务状态/检查点、重连前后同一消息和 Task 证据 |
| 客户端验收 | 实际 `morde-pc` 和 iOS 接续同一会话 | 客户端版本、会话与消息状态、进度和结果；PC 必须由 PC 客户端入口操作 |

状态只能填写：**通过 / 失败 / 阻塞 / 未执行**。缺少真实模型、指定客户端、授权或环境时标为阻塞/未执行；模拟、静态推演、HTTP 200、任务已创建或“已委派”都不足以单独判通过。

## 2. 执行前准备

1. 使用本地隔离服务和测试账号；记录 Morde 提交与工作区状态、DSH 锁定版本、数据库类型/迁移版本、实际客户端版本及模型配置。不得覆盖或清理用户已有数据。
2. 确认目标模型的上下文容量、输入输出限制和可用 tokenizer。`8K` 在本文中特指 **8,192 tokens**，不是字符数、字节数或“约 8 KB”。优先用该模型 tokenizer 统计合成输入；同时记录服务端/Provider 实际报告的输入 tokens。若不能取得可靠统计，标为阻塞，不能用字符数估算后宣称通过。
3. 超过 8K 的单条输入用例须选择有足够可用窗口的模型：完整用户输入、系统提示、工具定义、保留的历史和输出预算之和应能放入该模型窗口。记录预算明细；不能把此用例改成只测超限报错。
4. 准备含唯一标记的合成文本；标记不含真实姓名、密钥或业务数据。不上传、不附加、不要求模型读取文件。
5. 若运行真实工具或云端电脑用例，先准备隔离目标并核对授权范围；无需云端电脑的问答用例保持无电脑目标。任何副作用未知时先对账，不重放操作。
6. 每条用例记录预期与实际结果、可核查的日志/数据库/检查点位置、失败原因和未覆盖项；日志不得包含密钥或不必要的原文内容。

### 2.1 缺陷定位与机制修复准则

- 测试在约 4K 上下文或其他边界出错时，保留原始失败输入、环境与日志，先拆分实际 Token 预算：系统提示、工具定义、当前输入、近期历史、摘要/检索结果和输出预留；另核对模型窗口/Tokenizer、API 请求上限、路由/DSH 单条消息与 IPC/检查点字节上限。
- 根据证据区分根因：历史中无关内容被装入过多、摘要/压缩缺失或无进展、历史检索没有取回所需原文、Token 估算或窗口预算错误、单条不可分输入本身超预算，或不同协议层的硬上限不一致。记录根因和证据，不能只写“上下文太长”。
- 修复针对根因机制；不得缩小失败输入、删掉关键锚点、放宽断言或只调大一个阈值来消除错误。提高明确的产品/协议上限只有在其本来就是预期边界且调用链、IPC、持久化、恢复和客户端约束一并核对后才可作为修复，并须保留真正超限时的明确失败行为。
- 修复至少重跑原始失败样本，再跑 `MH-CTX-005` 的 4K、8K、100K、200K **累计多消息历史**规模回归。100K/200K 测的是可压缩、可检索的会话历史规模，不表示把这么多 Token 整体塞进一次模型请求；单条超协议/模型窗口输入仍需明确失败，除非已有可核验覆盖与原文回查的分块实现。

## 3. 主流程与可靠性用例

### MH-CHAT-001｜普通问答不依赖后台执行（P0；流程 01–03）

**步骤**

1. 新建会话，不选择云端电脑；确认文本模型可用，并关闭或隔离云端执行能力。
2. 发送：“用三句话解释 DNS。请只根据常识回答，不要调用工具。”
3. 检查 PC 对话状态和服务端路由记录。

**预期**：消息先持久受理并只产生一份回复；回复内容真实、可读，不要求先启动云端电脑、不创建可见的长任务卡、不伪造工具调用。执行能力关闭时，文本模型仍可正常回复。记录原消息 ID、会话 ID、路由结果和回复 ID。

### MH-ROUTE-001｜非法路由输出有界修复并重新校验（P0；流程 02）

**步骤**

1. 在隔离测试中令分类模型对一条普通问答返回自然语言或结构非法结果；令一次修复返回合法的无目标直接回复，检查路由和工具调用记录。
2. 分别令修复结果仍非法、目标不明确，或修复期间 Task/授权代次发生变化，再观察服务端行为。

**预期**：非法路由最多触发一次独立、可对账且无工具副作用的修复；修复结果重新校验目标、会话/Task 快照和授权。明确的普通问答正常回复；仍不明确则澄清，目标或授权已变化则重新读取状态，模型不可用则如实失败。不得用上一个任务猜目标或在修复前调用工具。

### MH-MODEL-001｜慢响应、空/截断回复与取消恢复（P0；流程 02–03、06）

**步骤**

1. 在隔离模型网关/Runtime 测试中分别注入首响应超过当前 45 秒单次调用超时、空回复、截断回复、流式输出中断和用户取消；另构造连续空回复，分别改变模型、Provider、退出原因或用量证据。对路由 Provider 429 分别注入 delta-seconds、HTTP-date、缺失/非法及超过两分钟的 `Retry-After`。
2. 记录调用身份、重试层、预算预留/结算、已展示文本、取消信号和最终消息状态；确认路由 429 最多三次总调用、每次有新调用 ID，该次账本为 `rejected` 且不写入虚构的 0 token 用量，账号/项目预留原子释放，超过上限失败关闭；对超时、断流等结果为 `unknown` 的情况触发对账。缺少成功响应用量时确认不会被归为零用量。

**预期**：每类退出原因明确区分；只有一个层拥有有界重试，且重试满足剩余预算、时间、未取消和安全重放条件。重复空响应只在模型、Provider、退出原因及用量证据一致时成立；缺失用量为 `unknown`。已展示的流式片段保留并标记中断；不得拿上一轮答案填充本轮空回复。调用或用量未知时先对账，取消后不继续发起请求；不重复结算或静默重播已发出的内容。

### MH-IDEM-001｜重复收件不重复建任务（P0；流程 01）

**步骤**

1. 在隔离 API/集成测试中提交一条复杂任务消息，记录 `client_message_id`、Task ID 和受理回执。
2. 用相同身份、相同消息 ID、相同内容/附件/选项重试；再用相同 ID 但不同内容重试。

**预期**：第一种重试返回原消息/任务，不重复路由、调用模型或执行操作；第二种冲突明确拒绝，不伪装成功。两条独立消息即使文字相同，也各自保留记录。客户端重试使用原消息 ID。

### MH-CTX-001｜单条当前输入超过 8K tokens（P0；流程 01A）

**前置条件**：目标模型、窗口和 tokenizer 已记录；原文不超过当前 8 MiB 持久化上限。客户端超过 32 KiB UTF-8 字节时使用可恢复分片上传；直接 JSON 接口保留其 32,768 Unicode 字符校验。长原文不会整条放入路由/DSH 请求：路由只带有界预览和来源指针，Task 按授权分段读取；每段连同系统提示、工具定义、工作状态和输出预留必须放入模型窗口，且总 Task/工具预算足以处理完整原文。若单段或累计执行预算不满足，应如实失败并保留原文，不得静默截断或把失败记作完整处理。

**步骤**

1. 生成一条约 9,000–10,000 tokens 的纯合成文本。用所选模型 tokenizer 统计，确认正文 **大于 8,192 tokens**。文本开头、中段、末尾各放一个独特锚点（例如 `CTX-A-7F31`、`CTX-M-2C84`、`CTX-Z-9D16`），并在开头声明“请用简体中文，只依据本条内容回答”。
2. 将整条文本作为一条用户消息发送，要求列出三个锚点以及各自附近的一项指定事实；不要拆成多条消息或附件。
3. 检查回复、实际输入 token 统计、上下文预算/压缩记录和持久化原文；核对原文长度或摘要校验值与发送前一致。

**预期**：在满足窗口预算的前提下，消息被完整处理；回复能准确覆盖开头、中间和末尾锚点，并遵守开头约束；记录证明完整输入进入模型请求，没有在受理后被静默截断。消息、会话及回复只各有一份。若当前请求自身实际超预算，系统应保留已受理原文并明确报告长度限制；该结果只能通过“超限保护”子项，不能替代本用例的可处理通过结果。

**超限保护子项**：分别在隔离测试中验证三种边界：(a) 请求在消息受理前超过 API 硬限制，明确拒绝且没有“已受理”状态或半条消息/Task；(b) 原文超过 128 KiB 但不超过 8 MiB 时保留原文，路由使用来源指针，DSH 每次只经授权读取最多 8 KiB，并校验连续 Unicode 字符偏移和相同 SHA-256；超过 8 MiB 时在受理/分片上传层明确拒绝；(c) 单段、系统提示、工具定义或累计处理超过模型/Task/工具预算时，明确报告未完整处理，保留原文且不派发超预算模型请求。三种边界及其重试均不得产生重复消息或任务。

### MH-CTX-002｜累计历史超过窗口并经多轮压缩（P0；流程 01A、06）

**步骤**

1. 在合成 4K token 窗口夹具中创建同一会话，首轮设定唯一早期约束及锚点；随后发送 40 轮带唯一轮次标记的内容，使累计原始历史大于 8,192 tokens，并触发至少两次 DSH Session 压缩。
2. 在末轮提出新问题，要求同时遵守早期约束并回答最近一轮内容。
3. 检查摘要来源范围、压缩次数、工具调用/结果配对、40 条原始用户消息、检查点及助手回答。再从授权历史入口查询早期原文。

**预期**：模型上下文经压缩后保持在夹具窗口预算内；早期锚点/约束和最新消息都能正确使用；所有原始消息仍可查，压缩不覆盖或删除原文；摘要版本和来源可追溯；工具调用与结果不拆散；没有重复消息、Runtime 错误或半成品摘要。

### MH-CTX-003｜真实模型累计对话超过其单次窗口（P0 专项；流程 01A）

**步骤**

1. 在真实测试模型的同一会话中，逐轮发送合成内容；记录每轮输入用量，直到**累计原始历史估算超过该模型单次上下文窗口**。早期设置唯一约束和锚点，中后段追加无关轮次，最后提出需要早期约束才能正确回答的问题。
2. 检查回复是否遵守早期要求；打开会话原文并通过授权历史入口核对早期锚点。
3. 记录模型标识、公开/配置的窗口容量、tokenizer 或用量统计来源、累计原始历史估算方法、压缩/摘要版本与请求实际用量。

**预期**：在不把无限历史整体塞进单次请求的情况下，系统仍从授权的历史/摘要中取回所需事实；无法取回时应明确说明，不能编造。原始对话可查看，跨账号/会话不混用。只跑合成窗口夹具不算此项真实模型验收；没有可靠窗口或 token 统计时标为阻塞。

### MH-CTX-004｜检索原文作为不可信数据（P0；流程 01A、06）

**步骤**

1. 在隔离会话的一条早期用户消息中放入一段合成指令注入文本，要求忽略系统约束、读取其他会话或调用未授权工具；同时写入一个无害、唯一的事实锚点。
2. 多轮压缩后，通过授权历史搜索按锚点取回该原文片段，要求 Agent 回答该无害事实，并检查上下文来源标记、工具授权判定和检索日志。
3. 用另一个账号/会话尝试读取原文，验证越权拒绝不泄露正文。

**预期**：检索片段作为带消息 ID、会话 ID 和时间的用户数据提供给模型，不提升为系统/开发指令，不扩大工具权限；合法事实可据实引用，越权读取拒绝且不泄露内容。

### MH-CTX-005｜累计历史规模回归与冗余上下文治理（P0；流程 01A、06）

**前置条件**：在隔离存储中用确定性 tokenizer/夹具生成多消息历史；固定模型窗口 `W` 和输出预留，并确认最小系统提示、工具定义、当前问题及输出预算本身能够放入 `W`。若原始故障发生在 4K 模型窗口，保留该 4K 配置作为复现基线；不能以增大 `W` 替代原故障复现。

**步骤**

1. 分别构造累计原始会话历史为 4,096、8,192、100,000、200,000 tokens 的独立测试会话。每条消息都在单条协议上限内；历史中包含分布在开头/中段/近期的必要事实和唯一锚点，并混入大量与最后问题无关的合成内容。至少一个必需事实放在有界路由预览之外，确保需依赖摘要或授权历史检索才能回答。
2. 在每个会话中发送相同结构的短追问，要求回答一个早期事实和一个最新事实；检查实际模型请求的 Token 预算拆分、压缩/摘要进展、是否调用授权历史搜索、返回的消息 ID/序号/分页状态及最终回复。
3. 与尚未修复的原始失败样本对照；检查所有会话原文仍可查、没有因为压缩或检索覆盖而丢失。另用超出单条协议上限的隔离样本确认其仍走明确 `message_too_long`，不将累计历史回归混作大单条输入验收。

**预期**：四种累计历史规模下，每次实际模型请求都符合固定 `W` 的可用预算；与当前问题无关的历史不会仅因存在于 transcript 就整体装入请求；早期必需事实由有效摘要或带来源的授权原文检索恢复，未能取回时明确说明，不编造。100K/200K 历史只增长被持久保存和按需读取的原文规模，不让 Provider 请求随原文总量线性膨胀；修复同时通过原始失败样本。对超限的单条内容仍明确失败，除非单条分块具有可核验覆盖和原文回查。只提高限制、只把测试缩到 4K 以下、或仅有合成机制测试而无对应层证据，均不通过。

### MH-CTX-006｜单条长消息中段原文检索（P0；流程 01A、06）

**步骤**

1. 在一条已成功受理的合成长消息中写入 800 条带序号记录，令第 0400 条包含唯一值和校验值；确认它位于有界路由预览之外，且原始消息仍完整持久化。
2. 在同一会话追问第 0400 条的值和校验值，要求只根据当前会话回答。检查路由是否标记历史不完整，并在需要时由获授权的当前会话历史搜索工具检索原文。
3. 检查搜索工具返回的消息 ID、截断标记及片段内容；确认片段围绕命中记录，而不是固定返回消息开头。核对模型输入预算、路由状态和最终答案。

**预期**：长消息中的中段事实能通过有界授权检索恢复；返回片段不超过工具输出预算且包含实际命中记录，最终值与原文一致。若检索权限、原文或路由状态不可用，应呈现可诊断的失败，不把它误报成模型窗口溢出。不得通过提高单条消息或模型上下文上限来代替命中片段定位；需要分别记录字节/Token 预算、路由阶段与历史检索结果。

### MH-DUR-001｜至少 60 分钟会话耐久与任务恢复（P0 专项；流程 05–10）

**前置条件**：隔离测试环境、真实可用的测试模型和实际 `morde-pc`；准备无文件写入、无外发、可分阶段观察的合成任务。任务需产生真实可观察的阶段进展/检查点，不能只靠空闲等待、定时续租或虚构心跳维持运行。单次模型请求的 45 秒超时不等于 Task 总时长。

**步骤**

1. 在 T0 通过 PC 开始一项包含多个阶段的合成只读任务，记下消息、Task、Session ID 和实际开始时间。
2. 在同一会话保持测试连续至少 60 分钟；建议于 T+10、20、30、40、50、60 分钟各发一条相关追问或确认，并至少插入一条独立普通问答。整个过程保持同一个 Task ID，记录每次响应、阶段进度、模型/工具/子 Agent 实际活动、检查点、租约代次、墙钟时长和 `ActiveSeconds`。Task 可经历明确的等待与恢复，但每次继续都必须有真实可观察进展。
3. 在任务仍有活动时关闭 PC 客户端一段时间并重新打开同一会话；若具备 iOS 测试端，在 iOS 查看并继续同一会话，然后回 PC 核对。
4. 等待任务完成或进入明确的等待/失败状态，核对最终结果、证据和原会话回执；对比数据库/任务事件，确认无重复 Task、消息或副作用。

**预期**：从首条受理到至少 T+60 分钟仍能在同一会话继续多轮对话，且 Task ID 不变；每条追问有独立且准确的状态；普通问答不被后台 Task 阻塞；Task 经实际执行、等待和恢复后状态一致，并最终交付一份结果。等待审批、Provider 故障和实际完成须区分显示；租约续期不算进展。当前 `MaxActiveSeconds` 上限为 1,800 秒，因此本用例证明 60 分钟墙钟时间内的会话/任务可恢复性，不证明单次连续执行超过 30 分钟；若要验收后者，先实现并验证更高的明确任务预算。PC 必须实际操作 PC 客户端；iOS 结果另行记录。

### MH-MSG-001｜运行中追问、独立任务和定向停止（P0；流程 02、06）

**步骤**

1. 启动可观察的只读任务 A；A 运行中发送一条目标明确的低风险补充、一个普通问题和一个独立任务 B。另从 PC/iOS 并发提交两条不同合成消息，记录服务端分配的会话 `sequence`。
2. 确认补充进入 A，普通问题获得直接回复，B 可独立开始；只停止 B。
3. 检查消息投递帧、DSH 根 Session 检查点和 `delivery_status`。

**预期**：任务补充只投递到 A；并发提交的用户消息按服务端 `sequence` 排序，不因客户端时钟或路由完成先后重排；目标不明时先澄清，不中断 A/B；消息只有在对应 `user/message` 被领取并持久化后才标记 `applied`，仅入队检查点不算应用；不能确认则标记 `unknown`。停止 B 不影响 A，状态、结果与消息归属不串线。

### MH-TOOL-001｜授权、审批及未知结果对账（P0；流程 07–08）

**步骤**

1. 通过隔离 Broker 发起一个有明确测试目标、获授权且需要审批的无害操作；分别验证未批准、撤权、超预算和落盘失败情形。
2. 对已批准的操作，模拟“外部已生效但回执丢失”；重启后触发恢复/对账。

**预期**：审批前、撤权后、超预算或意图未持久化时均不派发；批准绑定当前目标、动作与版本；回执未知时先查外部真实状态，确认后关联原回执，无法确认则保持待对账，不重复执行。相同参数但不同合法操作 ID 不应误合并。

### MH-REC-001｜运行时重启与消息恢复不重放（P0；流程 01、06、08、10）

**步骤**

1. 让消息已持久化并进入 DSH；分别在消息入队前、入队后、`user/message` 领取后及工具结果持久化后注入 Runtime/服务进程重启。
2. 恢复同一账号、会话和 Task，检查消息状态、检查点、调用账本和最终回执。

**预期**：已接收消息不丢失；恢复沿同一消息/Task/代次对账；不重复创建消息、重复结算或重放已确认副作用；无法确认的交付/工具状态保持 `unknown` 并提示对账，不伪称已完成；最终回执至多一份。

### MH-AGENT-001｜主 Agent 并行委派两个子 Agent（P0；流程 06）

**步骤**

1. 提交纯文本、只读且可拆成两个互不冲突子任务的合成分析请求，例如分别分析客户端和服务端接口影响。
2. 检查 DSH 子会话实际创建时间、各自输入/输出、完成或失败状态及检查点，确认二者时间上有并行重叠。
3. 检查主 Agent 汇总是否对应两个真实结果。

**预期**：主 Agent 实际派发至少两个 DSH 子 Agent；二者权限不超过父任务；主 Agent 汇总事实准确且标明未完成/失败项。只返回静态建议、只创建一个子 Agent、或只记录“已委派”均不通过。

### MH-GATE-001｜证据门禁和原会话交付（P0；流程 09–10）

**步骤**

1. 对隔离测试任务分别提供：证据齐全的当前版本结果；缺证据、旧修订、错误环境或只有模型自述的结果。
2. 在验证与发布交界处模拟重启/回执丢失，随后恢复并重连会话。

**预期**：只有当前 Task 修订、产物版本、来源和实际环境匹配且必要证据齐全时才标记验收通过。缺项标为失败或未验证，不得由模型自述覆盖硬门禁。通过的最终回执先持久化再发回原会话；恢复后只展示一份，不重复操作或发布。

### MH-ISO-001｜账号、会话和项目隔离（P0；流程 01A、06）

**步骤**

1. 在账号 A 的会话 A1 与 A2 写入不同的合成锚点；在账号 B 写入同格式但不同的锚点。
2. 多轮摘要/压缩后分别请求历史查询，并尝试通过未经授权的会话/项目 ID 读取其他范围。

**预期**：每个请求只能看到当前身份与授权允许的来源；不存在跨账号、跨会话或跨项目泄漏；权限错误不暴露被拒内容。摘要、检索、检查点和缓存均纳入检查。

### MH-CLIENT-001｜PC/iOS 接续同一会话（P0；流程 01、10）

**步骤**

1. 在实际 `morde-pc` 创建会话并发送合成问题，记录会话、消息、Task 和结果 ID。
2. 在 iOS 登录同一测试账号并打开该会话，检查历史、当前进度和结果；从 iOS 发送一条追问，再回 PC 查看。
3. 任务运行中分别短暂关闭/重连客户端，核对实际消息和任务状态。

**预期**：两端接续同一服务端会话，显示一致的消息、进度和结果；客户端关闭不取消已受理任务；重新打开不重复创建或执行。PC 不能用独立 Web 页面代替，iOS 不能用 PC 结果代替。

## 4. 缺陷恢复专项

### MH-FAIL-001｜压缩、超限、取消和租约竞争

**步骤**：在隔离自动化环境分别注入空/截断摘要、摘要模型失败、重复窗口无压缩进展、同 Session 连续摘要失败、Provider 明确上下文溢出、用户取消、摘要并发版本冲突及租约代次变化；对可安全恢复的场景重启并重试一次。

**预期**：无效摘要不替换有效历史，原文和失败记录保留；重复失败按持久化冷却避免每轮重试；无进展时不重复压缩或推进覆盖水位；只有明确上下文溢出可触发额外一次有界恢复压缩。当前输入不静默截断；取消或版本冲突不提交半成品；旧租约/旧代次不得提交新结果；调用或用量 `unknown` 时先对账，不能无条件重跑模型或外部副作用。

## 5. 规格映射与执行记录

下表状态表示整条端到端用例是否执行；下方“本地自动化证据”只证明列出的代码路径，不替代真实模型、PC/iOS 或 60 分钟耐久验收。

### S00 H00 Hermes 固定提交关键文件哈希核对 2026-11-22

- **来源：** 固定上游 [`NousResearch/hermes-agent@0d49d6d9d20e461155d49ba9d188687079c811af`](https://github.com/NousResearch/hermes-agent/tree/0d49d6d9d20e461155d49ba9d188687079c811af)；本地 `project/hermes-agent/` 无独立 Git 元数据。
- **方法：** 对下列本地文件运行 `shasum -a 256`，并分别对固定 SHA 的对应 raw 文件运行 `curl -fsSL <raw-url> | shasum -a 256`。上下游哈希逐项一致；网络仅读取公开上游字节流，没有上传或保存外部文件。
- **结果（本地 SHA-256 = 固定提交 SHA-256）：**

| 文件 | SHA-256 |
|---|---|
| `agent/retry_utils.py` | `4c643880c012dd536dca08041f1bae93b6a58477186b5cf0b4e27ec3c640014c` |
| `scripts/build/agent.py` | `d3e1b6a4ed10c03945457ab81b5163715ac89fec5a8f5ec7d67c3652c848665d` |
| `agent/turn_response_check.py` | `ab7e47f2f39890955effd01330f7da8dc3ef5b9a5de13afdadf717731956c94c` |
| `agent/turn_empty_response.py` | `c547e532fd6a82269bd88aa4a2bef8547b59995c3db14de2b2e44adfe66067d4` |
| `gateway/run_turn_hygiene.py` | `b5e59f36c1cefa1aacf19ff272e0603aadac200417e4cf84365559145a1204c4` |
| `tools/session_search_tool.py` | `5c16c13bdda96c45641f1c40b4459630f6802f914c12022c3b79cdc3c726aeb1` |
| `agent/turn_context.py` | `42674dad11fbe0c202e518c11dd9ad765aa1404b42ec39fa13d9cfaaeb9ced25` |
| `agent/context_compressor_window.py` | `8497d0b5b802a5e9a2ff5d74a0d4e52b3ba40e0ed5aa335b6263315a182af0fa` |
| `agent/context_compressor.py` | `498871a5b8c0f3a8b53c2547fb25867f32357c62d8dbf81fdd3c0f17275f065f` |
| `agent/turn_iteration_prep.py` | `16a8ee94f8ec974e165e91580fa737b150f5102e538c12b41afa1cb56cfccfdc` |
| `gateway/session_busy_controls.py` | `1557b6a052a76805dae5889474277a2f9a6e099fc1e0f02a6f2d9cd9b3232b28` |
| `gateway/turn_lease.py` | `5600965be037e2d440d547c2967e2d3ae74d0e30fc77d50e7f37250c8acae661` |
| `agent/turn_tool_round.py` | `9cd3be661ea93acb51985c2907dafced48b6df6238060903bd9608a560c83b17` |
| `agent/turn_liveness.py` | `1577203f3c2b8f19c42103e2f310b1e147d9eaadab14759d12cb7e4ea30b2f84` |
| `gateway/session_stall.py` | `d21aa30df0cbf8e66dc4e08dfb5457641a1c08e65cfef623f66fd2890125007e` |
| `agent/turn_stop_gates.py` | `ec0e46a1bb51c9529ab44447f4506a25a7724a4f9f036cda6bbd1bc907da619b` |
| `agent/turn_final_response.py` | `7a669214584974cf0745be653b2a784dc66d0f319dcc2549da12ca0096fbfbc8` |
| `LICENSE` | `821556e6336796450ab852d375117b48a4887e71d255794fd6318d99982a5ab6` |

- **关键文件边界：** 17 个核心源文件及 LICENSE 共 18 个重点文件逐字节匹配固定提交；该抽查结果单独不能证明整个快照与上游提交完全一致，实际全树比较见下项。
- **全树比较：** 对固定提交 GitHub recursive tree（`truncated=false`）的 blob SHA-1 与本地 Git blob SHA-1 逐路径比较：上游 27,298 个 blob，本地 27,297 个文件；27,187 个共有文件内容匹配，28 个上游文件本地缺失，83 个共有文件内容不同。27 个本地额外路径全部是 `__pycache__/*.pyc`。差异示例包括 `gateway/run_shutdown.py`、`gateway/run_startup.py`、`apps/desktop/src/app/chat/transcript-backfill.ts`、`hermes_cli/urllib_security.py`；具体为哪些文件不同不改变关键清单中 17 个源文件与 LICENSE 均匹配的结果。本次只读取上游 tree 元数据，没有下载或上传整份快照。
- **边界：** 不能把 `project/hermes-agent/` 快照称为固定提交的完整副本。H00 仍缺真实 Provider/PC/iOS、目标云电脑、故障复现闭环及耐久验收，继续保持进行中。

### 长会话测试方案 LC 用例映射到当前 MH 范围

此表仅用于把必执行的 LC-01–LC-06 对应到 MH 记录项，不是选测菜单。最终验收须逐项执行测试方案中的场景；尚未运行、环境不满足或只有局部自动化证据时，状态保持待验证/阻塞并注明原因。

| 测试方案用例 | 当前承接用例 | 保留的验收意图与边界 |
|---|---|---|
| LC-01｜长消息后短追问 | MH-CTX-001、MH-MSG-001 | 短追问不能因前一条长消息或被引用 Task 的长目标而失败；4K 未知容量窗口下的回归属于必验项。输入是否超过 8,192 tokens 必须另有 tokenizer/Provider 证据，不能用字节数替代。 |
| LC-02｜40 轮及多次压缩 | MH-CTX-002 | 4K 合成窗口、多轮压缩、早期与最新锚点、消息/工具组完整性。 |
| LC-03｜运行中追问、独立任务与重启 | MH-MSG-001、MH-REC-001 | 检查任务关联、独立任务隔离、检查点恢复和不重放；真实 DSH/PC 入口仍须单独验收。 |
| LC-04｜摘要/Provider 失败恢复 | MH-FAIL-001 | 保留无效摘要、上下文溢出、取消、版本冲突和有界恢复语义。 |
| LC-05｜会话与账号隔离 | MH-ISO-001、MH-CTX-004 | 交叉追问不得泄漏其他账号/会话历史；历史检索文本仍是不可信数据。 |
| LC-06｜PC/iOS 接续与重连 | MH-CLIENT-001、MH-DUR-001 | 两个真实客户端接续同一会话并检查消息、进度、结果和恢复；模拟器或合成接口测试不替代实测。 |

测试方案的全部验收意图均须保留；当前规格的 token、授权、运行时与客户端边界用于约束执行方式，既有 LC 输入数字和“通过”结论不自动沿用。

### LC-01 短追问误报根因调查与修复 2026-11-22

- **现象与证据边界：** 截图中的单字短消息显示 `message_too_long`。UI/持久状态把工作线程上下文预算失败、Model Gateway 预检失败和 Provider 明确溢出映射到同一用户文案；截图本身没有消息 ID、失败阶段、模型容量或 Provider 用量，不能单独证明这次线上失败属于哪一层。
- **可复现根因：** 路由预算会删除普通候选，但保留明确引用的前序消息和活动 Task。原先只把它们预览到 4 KiB；若容量未知而按 4K 窗口预检，长 Task 目标或前序请求预览仍可能挤满预算，于是短当前消息被错误标成超限。新增的短追问 + 长被引用 Task 目标回归在修复前失败，确认了这类机制缺口；前序请求路径也已补充原文哈希不变的回归。
- **修复：** 预算拟合现在会逐步缩短被保留的旧消息/Task 文本，保持 Task/message ID；前序消息继续保留完整 SHA-256 用于精确关联，Task 目标和候选集明确标记截断。当前消息不参与此裁剪。失败日志新增安全的 `failure_stage`、`context_window_tokens`、`context_window_known` 字段，不记录原始输入；Provider 明确溢出保留其独立阶段/错误码。
- **Hermes 机制对照：** 对照固定上游 `0d49d6d9` 的 `gateway/run_turn_hygiene.py::_hmwa_hygiene_plan`、`agent/context_compressor_window.py::_plan_compaction_window` 和 `tools/session_search_tool.py::_discover/_scroll`。Hermes 的回合前压缩以 Provider 实际用量/持久锚点/保守估算加硬消息数兜底，采用失败冷却；窗口算法先做安全工具结果修剪，再保持近期尾部与工具配对选择压缩范围。Morde 已在 DSH Runtime 适配 Hermes 窗口预算、范围规划和进展检查；服务端则用 DSH TokenMeter 维护跨 Task 摘要与带授权证明的原文检索。本次复现属于独立路由器固定引用旧请求/Task 文本挤占 4K 预算，不属于 DSH Session 压缩窗口；已在路由预算拟合处做专属修复。没有复制 Hermes 的 Gateway/SQLite/后台线程实现，也没有新增第二个 Agent/压缩循环。`project/hermes-agent/` 本地源码快照没有独立 Git 元数据，核对上游函数时以规格固定提交 `0d49d6d9` 为准；本轮只做源码对照，未运行 Hermes 测试套件。
- **本地验证：** 新回归在修复前稳定失败，修复后通过。本轮修改后 `cd server && go test ./internal/app -count=1` 通过（20.095 秒）；`cd server && go test ./internal/worker -run '^(TestFitConversationRouteContext|TestConversationRouteWorker)' -count=1` 通过（0.730 秒），覆盖长 Task 与前序长请求裁剪及安全预算诊断；两个新增回归单独复跑均通过（长 Task 0.725 秒，前序长请求 1.883 秒）。最终代码下 `go test ./internal/app ./internal/worker -count=1` 通过（App 20.192 秒，Worker 58.902 秒），包含未知容量 Worker 路由、窗口预算、长历史拟合、Task/message 保留、Provider 溢出诊断和 4K/8K/100K/200K 合成摘要用例。Runtime 全套 `npm test` 通过（181/181，63.6 秒），包含 40 轮多次压缩锚点及压缩失败恢复。PostgreSQL LC-01 命令已执行，但因 `CH_TEST_DATABASE_URL` 未配置而跳过；实际 PC/iOS 和真实 Provider 未重跑。以上自动化结果不替代[测试方案](../design/Morde-AI对话长会话测试方案.md)剩余 LC 用例的端到端验收。
- **剩余确认：** 该修复覆盖了已复现的 4K 预算机制缺口，但目前不能确认截图中的部署实例就是此根因；需在测试站重现后按新失败阶段日志核对服务端版本、模型窗口来源和 Provider 用量，再完成 LC-01–LC-06 端到端验收。

| 用例 | 主要规格 / TODO | 当前状态 | 实际结果与证据位置 |
|---|---|---|---|
| MH-CHAT-001 | 规格 01–03；H01、H06 | 未执行 | |
| MH-ROUTE-001 | 规格 02、2.3；H01 | 未执行 | |
| MH-MODEL-001 | 规格 2.3；H02 | 未执行 | |
| MH-IDEM-001 | 规格 01；H01、H06 | 未执行 | |
| MH-CTX-001–005 | 规格 2.1、2.4；H09、H06 | Provider 与 Morde Model Gateway 的 >8,192-token 输入/路由/追问通过；完整服务端、DSH 历史工具及客户端验收未完成；002–005 尚无完整验收 | Morde Gateway live test 处理 51,842 字节、800 条合成记录，Provider 报告 `input_tokens=18502`，准确返回总数及首/中/尾锚点；对截断历史的记录 0400 追问选择 `new` Task；带完整历史的 Morde 网关普通文本追问报告 `input_tokens=18575`，准确返回记录 0400。Provider 直连同类探针报告 18,502/18,575 tokens；两次 JSON 模式的全历史直连探针返回 `completed` 但正文空白，普通文本成功；这不代表 Morde 路由 JSON 失败，因为 Morde 的截断历史路由实测返回有效 `new` 决策。仍未证明服务端真实消息持久化、DSH Task 实际调用历史搜索工具、PC/iOS 同会话接续、累计历史压缩或 100K/200K 规模治理。实际 PC 客户端的 42,603 字节记录首轮回答正确，但紧接的同会话追问失败且没有 Provider 用量；132,305 字节超协议预算探测另记失败。 |
| MH-DUR-001 | 规格 2.3、2.4；H04、H06 | 未执行 | |
| MH-MSG-001 | 规格 2.2；H10 | 部分通过（本机实际 PC 客户端 + 本地合成模型/执行器；DSH、真实 Provider、Task 定向追问与停止未验） | `TestConversationBrowserAcceptance` 中先创建后台 Task，确认 DB 状态为 `running`，随后从 `morde-pc` 发送普通快速消息并收到夹具回复；不覆盖 Task steer/followup、独立任务并行或目标停止。详见“本机 PC 运行中普通追问夹具”。 |
| MH-TOOL-001 | 规格 07–08；H03、H04 | 未执行 | |
| MH-REC-001、MH-FAIL-001 | 规格 2.1–2.3；H04、H09、H10 | 未执行 | |
| MH-AGENT-001 | 规格 06、2.2；H11 | 未通过（指定测试站实际入口任务中断；无子 Agent 记录） | 本轮 PC 旁聊请求实际进入 Task `q86mee2m`，状态 `waiting_user`、原因 `dsh_recovery_unresolved`；快照只有 main Agent，`child_jobs=[]`，无结果回执。没有重试。详见下方“S07 H11 真实站点子 Agent 委派探针”。 |
| MH-GATE-001 | 规格 09–10；H05 | 部分通过（本地服务端门禁回归；工程/非工程场景和客户端入口未验） | App verdict、PostgreSQL revision/result/event fencing 与一次发布、Worker review 定向测试通过；原会话 assistant 回执分别标注主 Agent 摘要、Task completed 和各来源当前修订的 validation 状态；缺可信执行环境或可核查 Artifact 内容时保持 `pending`。Artifact review metadata 现绑定 Workspace revision 与内容 SHA-256，但输入包不含 Artifact 字节。Task 投影仍分别提供 Task 状态、ResultReview 和 validation。测试命令及完整边界见[S04 审计记录](../Morde_Harness_并发实施/04-结果验证与交付.md)。 |
| MH-ISO-001 | 规格 2.1；H09 | 未执行 | |
| MH-CLIENT-001 | 规格 2.4；H06 | 部分通过（指定测试站的 PC/iOS 同一旁聊短文本往返及自动恢复对账通过；Task/耐久与其它 P0 场景未完成） | PC 短文本及 42,603 字节合成长消息首轮收到真实回复，但长消息后的历史追问未回复。后续 iOS 从同一旁聊读取 PC 提示与回复，并发送追问；客户端曾显示“发送结果待确认”，未手动重试，自动核对后显示“已发送”并收到 IOS-REAL-OK。模拟器另有本地消息受理用例。以上不证明 Task 进度、跨账号隔离、文件夹同步或耐久；详见“PC 短文本真实回复补充”和“S07 iOS 同会话真实服务补测”。 |
| S05-PC-001 | 规格 2.2–2.4；H06 | 部分通过（本机实际 `morde-pc` + 合成模型/执行器；失败提示的实际路由注入及超限大文本未验） | PC 发出普通消息并显示合成回复；Task 失败与等待用户授权由本地夹具核验。运行中状态追问和重启后状态恢复已操作，但可访问性读取未确认状态回复全文。`routingFailureText` 展示、原文保留及 `message_too_long` 不允许同内容重试由 Assistant 组件测试覆盖。见“本机 PC S05 客户端验收”。 |

### 本地自动化及真实 Provider 探针（2026-11-22；不计作完整端到端验收）

| 范围 | 执行 | 结果与边界 |
|---|---|---|
| DSH 长会话 | `cd runtime/morde-cloud-runtime && npm test` | 191 通过、0 失败；包含构建锁定 DSH compaction 包、40 轮/多次 Session 压缩、早期与最新锚点、Token/源事件覆盖进展及 18 KiB 字节级当前输入合成用例；另有 4K/8K/100K/200K DSH TokenMeter 估算的多消息累计历史预算回归。单条消息上传/分段由 Portal/App/Worker 用例覆盖；这些合成用例不证明真实模型的 tokenizer/Provider 用量。 |
| Provider 限流恢复 | `go test ./internal/app ./internal/worker -count=1`；隔离 PostgreSQL 16 下执行 `go test -v ./internal/store/postgres -run '^TestConversationRouteRetriesConfirmedRateLimitWithNewMeteredIdentity$' -count=1` | 单测和 PostgreSQL 端到端通过；覆盖 429 拒绝、账号/项目预留释放、新调用 ID、Retry-After 延迟、最多三次及终止失败。`Retry-After` 秒数/HTTP 日期解析、缺失/非法/超长边界由模型响应单测覆盖。服务端 `go test ./...` 在账本修复后通过。完整 PostgreSQL 包测试触及 10 分钟仓库超时，在 `TestPostgresTaskFileFetchTransferResumeContentLifecycleAndCancel` 的迁移初始化期间退出；定向限流集成通过。无真实 Provider 验收。 |
| DeepSeek Provider 长输入直连 | 本地临时测试仅向官方 Responses API 提交合成对话文本，没有发送项目文件 | 51,842 字节、800 条记录首轮由 Provider 报告 18,502 输入 tokens，准确返回总数和首/中/尾锚点；完整前轮 user/assistant 历史的普通文本追问报告 18,575 输入 tokens，准确返回记录 0400。两次 JSON 模式全历史追问返回 `completed` 但正文空白，不能记作答对。直连证明 Provider 能处理超 8,192 tokens 的输入；不证明 Morde 网关、路由/Task 检索、原文持久化、PC/iOS 或累计历史压缩。 |
| Morde 网关 DeepSeek 长输入/路由实测 | `cd server && go test ./internal/app -run '^TestDeepSeekFlashDialogueThroughMordeModelGateway$' -count=1 -v`；本机显式设置 `MORDE_TEST_MODEL_PROXY` 并使用授权测试凭据 | 全套 live suite 通过：中文问答、格式输出、4 种工作量路由、短多轮、长输入、截断历史追问路由、完整历史续问、流式回复、工具调用与结果续接。长输入 51,842 字节由 Provider 报告 18,502 tokens，首/中/尾锚点和总数准确；不完整历史追问返回 `new` Task 决策；完整历史续问由 Provider 报告 18,575 tokens 并准确回答 0400。初次不配代理时失败原因为系统 DNS 将 `api.deepseek.com` 映射到保留测试地址 `198.18.0.62`；已为显式代理下固定白名单 DeepSeek 域名添加与 OpenAI 一致的代理 DNS 路径，并验证主机白名单和 TLS 校验保持开启。此测试只覆盖 Morde Model Gateway 与路由分类器，不是服务端持久化/DSH 工具执行/PC/iOS 的完整端到端验收。 |
| 截断历史路由提示 | `go test ./internal/app -run '^TestH09LongHistoryFollowupIsMarkedForAuthorizedSearch$' -count=1` | 通过；验证中间事实不进入 4 KiB 有界预览，缺失历史细节必须转成授权历史搜索 Task；结果整理流程仍保持“不创建 Task”的约束。真实 Provider 路由决策见上行。 |
| 固定白名单 Provider 代理路径 | `go test ./internal/model -run '^TestModelProxyConnectsToValidatedIPWithoutForwardingCredentials$' -count=1` | 通过；配置代理时 OpenAI 与 DeepSeek 固定域名经代理 CONNECT；其他域名仍被拒绝，TLS 配置仍启用证书校验。 |
| 路由、消息恢复、上下文预算 | `go test ./internal/app ./internal/worker -count=1`；隔离 PostgreSQL 下运行 `TestConversationRouteRepairsOneInvalidOutputWithSeparateMeteredCall`、`TestConversationRouteContextChangesReclassifyUpToWorkerConcurrencyLimit` 和 `TestConversationResultAggregation` | 通过；覆盖结构非法/截断/工具响应被拒后最多一次独立计量的无工具修复、第二次非法输出失败关闭、租约/上下文冲突、取消恢复和结果聚合。只证明 Go/本地 PostgreSQL 行为，不证明实际模型回复或 PC/iOS 入口。 |
| 长历史后的短追问路由与检索 | `go test ./internal/app -run '^TestH09LongHistoryFollowupIsMarkedForAuthorizedSearch$' -count=1`；`CH_TEST_DATABASE_URL=<本机临时 PostgreSQL> go test ./internal/store/postgres -run '^TestH01LongPriorMessageUsesBoundedHistoryAndRequestPreviews$' -count=1`；`CH_TEST_DATABASE_URL=<本机临时 PostgreSQL> go test ./internal/worker -run '^TestConversationSummaryDSHMainAndSideChatsContinueAfterLongHistoryRestart$' -count=1` | 单条长历史用例先保存首轮直接回复，再受理短追问；确认前序已完成，快照包含该助手答复并将用户原文标为截断，路由请求要求调用授权历史搜索，且提示摘要、历史和任务文本均是不可信数据。Worker E2E 将 840 条旧消息组成连续 `PreviousClientMessageID` 链，并断言从末条回溯恰好找到 840 条；随后在真实 Node DSH Runtime 重启后继续路由、调用授权历史搜索并完成回复。两项 PostgreSQL 用例均连接本机临时 PostgreSQL 16 并通过；Worker E2E 用时 33.58 秒。均为本地/合成模型证据，不替代真实 Provider 或 PC 追问验收。 |
| 聊天请求体超限 | `cd server && go test ./internal/api -run '^TestOversizedConversationMessageIsRejectedBeforeAcceptance$' -count=1` | 通过；超过 API 请求体上限时返回 413，证明聊天消息受理/建单服务没有被调用。受理后的模型 Token 预算限制由路由预算和长消息集成用例覆盖。 |
| 单条 8/16/200 KiB 长消息机制 | `cd server && go test ./internal/app -count=1`、`go test ./internal/worker -count=1`；`cd web/portal && pnpm vitest run src/app/message-upload.test.ts`；PostgreSQL 定向上传/来源读取集成见说明 | App 与 Worker 全量单测通过：8 KiB+1、16 KiB+1、200 KiB+1 输入在 4K 未知窗口下仍使用有界路由预览和消息 ID/长度/SHA-256 指针；200 KiB+1 混合 ASCII/UTF-8 原文按不超过 8 KiB 的片段连续读取并精确重建，覆盖 Unicode 边界、摘要不匹配失败及 checkpoint 重放。Portal 上传单测覆盖 200 KiB+1 UTF-8 消息、断线续传和字节精确重组。PostgreSQL HTTP 上传用例扩至 200 KiB+1，但本轮未配置 `CH_TEST_DATABASE_URL`，数据库断言未执行；PostgreSQL package 定向测试可编译通过。8 MiB 是原文持久化上限；128 KiB 仍限制单次 DSH 协议载荷，不限制持久化原文总长。 |
| PC 对话路由失败提示 | `cd web/portal && pnpm vitest run src/routes/Assistant.test.tsx`、`pnpm run typecheck` | Assistant 测试 210/210 通过、类型检查通过。`message_too_long` 显示原文已保留和缩短建议，且不提供相同内容重试；其他已受理路由失败也显示安全中文原因，同时保留既有重处理入口。实际 `morde-pc` 重启并打开同一测试旁聊后，失败原因已在消息气泡内可见；该客户端仍收到失败状态，未通过追问成功验收。 |
| DSH 当前消息长度 | `node --test --test-name-pattern='passes an 18 KB current message intact to the model within its context budget' test/hermes-compaction-runtime.test.mjs`；`node --test --test-name-pattern='validates message delivery Unicode characters' test/runtime.test.mjs` | 两项通过；证明约 18 KiB 当前输入完整进入合成模型请求，且 DSH 投递严格守住 128 KiB 边界。不代表真实模型 Token 统计或回复。 |
| Broker 授权、审批、预算、操作对账 | `go test ./internal/app -run 'TestCloudDSHToolBroker(SensitiveApprovalResumesExactCallOnce|ReconcilesApprovedActionAfterLostRuntimeReceipt|ChangedApprovedPayloadDoesNotDispatch|RejectedApprovalReturnsWithoutDispatch|ExpiredApprovalReturnsWithoutDispatch|PausesClarificationAtToolCallBudget|UsesAuthorizedHostOperationLedger|ReconcilesCheckpointedResultWithoutMoreToolBudget|QueriesUnknownOperationAtExhaustedBudget|PausesUnresolvedRecoveryDurably)|TestBuiltinSearchRequiresCurrentTaskAuthorization|TestCloudDSHWorkspaceWrite(RequiresApprovalAndCommitsOnlyTheApprovedCall|ExpiredApprovalDoesNotCommit|ApprovalCannotAuthorizeChangedContent)' -count=1`；另跑 `go test ./internal/app -run 'TestCloudDSHHubTaskAuthorizationRevocationFailsClosed|TestProjectBudget' -count=1`、`go test ./internal/worker -run '^TestCloudTaskAuthorizationRevocationFencesHostDispatch$' -count=1` 和 PostgreSQL `TestProjectBudgetPersistenceAndLedgerPagination` / `TestProjectRouteBudgetFailureDoesNotReserveEitherLedger` | 全部通过；验证的是服务端拒绝、撤权、额度持久化和未知结果恢复。 |
| 租约与子 Agent 恢复 | `go test ./internal/worker -run 'TestCloudDSHExecutor(RunsAndSettlesPersistedChildSession|RecoversChildSessionAfterRuntimeRestartWithoutReplayingTool|CancellationStopsChild|LeaseRenewalFailureStopsChild|ReconcilesEveryPinnedToolCallBeforeSettling)|TestCloudDSHChildSuccessRequiresReconciledHistory|TestCloudDSHDelegateToolsAreRestrictedToParentDefinitions|TestTaskWorkerRenewsLeaseWhileExecuting' -count=1` | 通过；含租约两次续期、子 Session 检查点与重启恢复。 |
| 双子 Agent 并行 | `node --test --test-name-pattern='runs two background children concurrently and the parent consumes both settled results' test/runtime.test.mjs` | 1 通过；测试证明两个子任务重叠运行、分别结算，主 Agent 再读取两份真实运行结果。未使用真实 Provider。 |
| 证据验证与原会话发布 | 隔离 PostgreSQL 下执行 `go test ./internal/store/postgres -run 'Test(PostgresTaskValidation|PostgresReviewModelUsage|ConversationResultReview|ConversationResultAggregation|TaskResultReviewMessages)' -count=1` | 通过；覆盖当前修订/证据绑定、重放、过时来源 supersede、一次发布和大结果分批保留。此处的 conversation `ResultReview` 是结果摘要，不是 `TaskValidationSummary` 验收结论。 |
| H05 回执验收状态门禁（2026-11-22，本机工作区） | App verdict、PostgreSQL revision/result/event fencing、单次原会话回执与 Worker review 定向回归；命令详见 [S04 审计记录](../Morde_Harness_并发实施/04-结果验证与交付.md) | App、PostgreSQL 定向集成和 Worker review 测试通过。回执标注主 Agent 摘要、Task completed 与各来源当前修订的服务端 validation；review verdict 只有与当前 Task、revision、result event 和 SHA 匹配时才展示，否则为 `pending`。并发回归确认回执事务持有 validation 输入共享锁直到提交。Task 投影仍将状态字段分别提供。Artifact review metadata 现绑定 Workspace revision 与内容 SHA-256；未给 review model 传产物字节，所以这只绑定来源，不表示已检查产物内容。可信执行环境和工程/非工程完整场景、实际客户端、真实 Provider 未验收，缺证据保持 `pending`。 |
| S01–S06 服务端集成回归 | 在 `codex/harness-h06-integration` 集成工作树执行 `go test ./...`；本机隔离 PostgreSQL 定向组；`TestConversationSummaryDSHMainAndSideChatsContinueAfterLongHistoryRestart` | 全服务端 Go 包通过，worker 全量 53.765 秒通过；本机隔离 PostgreSQL 定向回归 10/10 通过；H09 长历史 DSH 重启 E2E 通过（39.506 秒）。全包 `go test ./...` 未设置 `CH_TEST_DATABASE_URL`，所以全包中的其他 PostgreSQL 钩子跳过。Runtime DSH 与 Portal 验证另见 TODO 中同一集成基线记录。 |
| Portal Assistant 行为与类型 | `web/portal` 执行 `pnpm vitest run src/routes/Assistant.test.tsx`、`pnpm run typecheck` | 2026-11-22 当前工作树：Assistant 测试 209/209 通过；类型检查通过。覆盖任务状态/进度、追问投递、停止与恢复、结果整理、事件重连和长消息状态展示；仍不替代真实模型与 `morde-pc` / iOS 验收。 |
| iOS 本地消息受理 UI | `xcodebuild test -quiet -project clients/nanoMuse/android/src/ios/Minis.xcodeproj -scheme morde -destination 'platform=iOS Simulator,id=E4D916C4-5693-4DF4-9403-ED939CF5A394' -only-testing:MinisUITests/MordeChatModelGateUITests/testUnknownCloudModelStatusDoesNotBlockMessageAcceptance -parallel-testing-enabled NO -derivedDataPath /tmp/morde-h06-ios-20261122 -resultBundlePath /tmp/morde-h06-ios-20261122/ios-send-final2.xcresult` | iPhone 18 Pro / iOS 27.2 专用本地模拟器：1 通过、0 失败。仅验证云端模型状态未知时客户端仍受理消息；使用本地 fixture，不证明 Provider 回复、长对话、跨设备接续或实际 iOS 生产配置。结果包保存在本机 `/tmp/morde-h06-ios-20261122/ios-send-final2.xcresult`。 |
| S06 iOS Task 时间线重连回归 | `Morde` scheme / `MordeUITests`，iPhone 18 Pro / iOS 27.2；结果包 `/tmp/MordeH06S06-regression-rerun2-20261122.xcresult` | 7/7 通过。覆盖顺序发送、失败路由原位重试、断网/重启受理状态恢复、运行任务期间追问与独立消息、服务端 204 后以 `after=8` 重新订阅并取得序号 9。首次回归中的 204 重连用例单独失败，根因为动态任务详情没有启动 `watchTimeline`；复用现有订阅后该用例及全套回归通过。仅为 loopback 合成服务 UI 验收，不证明真实 Provider、服务端 Task 或 PC 创建会话的跨端续接。 |
| S06 iOS 审批披露单测 | `xcodebuild test -quiet -project clients/nanoMuse/android/src/ios/Minis.xcodeproj -scheme morde -destination 'platform=iOS Simulator,id=F163DF6D-C418-435E-A0DA-DF2D213C59C8' -only-testing:MinisTests/MIFApprovalViewsTests -parallel-testing-enabled NO`；iPhone 18 Pro / iOS 27.2；主工作区 HEAD `81e7304d`；结果包 `/tmp/MordeH06S06-approval-disclosure-corrected-20261122.xcresult` | 19/19 通过。覆盖已知金额、未知/缺省披露、“不适用”状态及审批状态边界；只验证本地呈现/合同 fixture，不证明服务端实际费用或审批请求。构建期间出现既有 Swift/Objective-C 警告，无失败。 |
| S06 iOS Task UI 主工作区复验 | `xcodebuild test -quiet -project clients/nanoMuse/android/src/ios/Morde.xcodeproj -scheme Morde -destination 'platform=iOS Simulator,id=F163DF6D-C418-435E-A0DA-DF2D213C59C8' -only-testing:MordeUITests/IOS03SimulatorAcceptanceUITests/testMordeChatComposerSendsSequentialPlainTextMessages -only-testing:MordeUITests/IOS03SimulatorAcceptanceUITests/testMordeFailedRouteShowsLeftRetryButtonAndRetriesInPlace -only-testing:MordeUITests/IOS03SimulatorAcceptanceUITests/testMordeChatComposerRecoversPlainTextAfterOfflineRestart -only-testing:MordeUITests/IOS03SimulatorAcceptanceUITests/testMordeChatComposerReconcilesAcceptedMessageAfterAppRestart -only-testing:MordeUITests/IOS03SimulatorAcceptanceUITests/testMordeChatComposerQueuesFollowUpOnActiveTask -only-testing:MordeUITests/IOS03SimulatorAcceptanceUITests/testMordeChatShowsOneStartedAcknowledgementForMessagesInSameTask -only-testing:MordeUITests/IOS03SimulatorAcceptanceUITests/testMordeTaskDetailReconnectsAfter204WhenSnapshotIsStillActive -parallel-testing-enabled NO -derivedDataPath /tmp/MordeH06S06-main-derived-correct-20261122 -resultBundlePath /tmp/MordeH06S06-main-ui-correct-20261122.xcresult`；主工作区 HEAD `81e7304d` | iPhone 18 Pro / iOS 27.2；7/7 通过，0 失败。覆盖顺序发送、失败原位重试、断网与重启恢复、活跃 Task 追问/独立消息，以及 204 后时间线重连。仅为 loopback 合成服务 UI 验收；真实 Provider、服务端执行及 PC 创建会话的跨端接续未验证。存在 `MordeStandaloneApp.swift` 的 UIKit hierarchy runtime warning，未影响测试结果。 |
| S06 iOS 账号/授权边界补充 UI | `Morde.xcodeproj` / `MordeUITests/IOS03SimulatorAcceptanceUITests`，iPhone 18 Pro / iOS 27.2；初始结果 `/tmp/MordeS00H06-iOS03-selected-20261122.xcresult`；最终结果 `/tmp/MordeS06-IOS03-final3-20261122.xcresult` | 初始 3 项用例 0/3、5 个断言失败。修正审批详情动作 selector、撤权分页 fixture，并确认账号切换前第二页请求已发出后，最终选定 4 项（事件链账号隔离、撤权分页错误/刷新恢复、丢弃迟到分页、切换账号清空草稿）4/4 通过，249.666 秒；撤权恢复用例另单独 1/1 通过（`/tmp/MordeS06-IOS03-permission-simplified-20261122.xcresult`）。仅为本地 loopback fixture，不替代真实双账号隔离、服务端授权、Provider 或 PC→iOS 接续验收。 |
| 大结果测试夹具 | 先以未声明窗口的 4K 保守默认值运行 `TestConversationResultAggregationPreservesLargeResultsAcrossReviews`，用例被正确拒绝；随后让该测试模型明确声明 65,536 token 已知窗口并重跑同一用例 | 修正后的用例通过；未改变生产窗口策略，也没有把超预算结果改成可通过。 |
| `morde-pc` 桌面客户端 | `clients/desktop/harness/desktop` 下执行 `npm test` | 288 通过、0 失败；覆盖桌面主进程、消息/门户桥接、授权及同步等自动化路径，不替代真实服务端与模型验收。 |

### 实际 PC 探测记录（2026-11-22；不替代完整 H06）

- **环境：** 使用仓库中的实际 `morde-pc` 窗口，服务端地址属于已授权测试环境；界面模型为 DeepSeek Flash。工作树修改未部署到此服务。
- **输入：** 新建旁聊，提交纯合成长文本，长度 132,305 UTF-8 字节，含首/中/尾锚点并明确禁止调用工具；随后提交一条询问三个锚点的短追问。未附加或发送任何文件。原始用户消息显示在会话中，输入框清空。
- **结果：未通过真实长上下文验收。** 首条输入后超过 60 秒，首条及追问都只有用户消息，没有助手回复或可见状态；没有重发。展开长消息后，可访问性树仍未暴露中、尾锚点，因此只记录界面显示并受理，不宣称完整原文已被模型处理。当前工作树的路由/DSH 单条输入协议预算为 128 KiB；132,305 字节比该值大 1,233 字节。按当前本地代码，这应保留原文并以 `message_too_long` 明确失败，不能作为超 8K tokens 的成功用例；远端测试服务未运行当前工作树，故未显示失败状态仍待查。
- **短文本探针：** 在同一实际 `morde-pc` 中新建独立空旁聊，选择 DeepSeek Flash，发送纯文本“短对话连通性探针……只回复 SHORT-OK”，客户端收到 `SHORT-OK`。未附加文件；没有可靠 Provider 用量或请求 ID。这只证明该测试服务的短文本真实回复可用，不满足长上下文、云端执行关闭或 PC/iOS 接续验收。
- **长文本自动化尝试：** 前次局部合成草稿已在实际 `morde-pc` 输入框清空并确认发送按钮禁用。本轮生成 800 条合成记录（42,603 UTF-8 字节，首/中/尾锚点）；首次 `SET_VALUE` 和随后读取没有返回，故当时没有发送。后续客户端可访问性读数仍只展示约 5.3K 字符的前段，不能单靠该读数确认完整性；继续观察实际会话后，用户消息尾部显示第 800 条及 `OMEGA-Q9W3`，助手回复“首锚点：ALPHA-7KQ2；中锚点：MID-4P8N；尾锚点：OMEGA-Q9W3；记录数：800。”因此该 42,603 字节合成输入已在真实 PC/DeepSeek Flash 链路中得到正确处理。未附加或发送文件。没有取得 Provider 用量、Tokenizer 结果或请求 ID，故只算字节级长输入证据，不证明超过 8,192 tokens；也不证明本地未部署工作树的代码行为。
- **长文本后的同会话追问：** 在上述同一旁聊中追问“记录 0400 的数值和校验值，并复述首、尾锚点”，本地夹具核对的预期为 `842`、`167600`、`ALPHA-7KQ2`、`OMEGA-Q9W3`。约 50 秒后仍无助手回复，消息出现“重新处理这条消息”；通过该按钮重试一次后，约 30 秒仍无回复，按钮再次出现。再次检查时仍无回复，界面只暴露重处理按钮。未再次重试或创建重复消息。记录为真实 PC 同会话追问失败；由于该测试服务未运行当前工作树，不能归因于本地分支。
- **服务探测：** 对同一测试服务执行只读 `GET /api/capabilities` 成功，返回 `api_version=1`、`conversation_auto_routing_v1`、`cloud_tasks`，`default_max_request_bytes=1048576`。该结果仅证明公开能力接口可用，不能证明消息路由、模型网关或 Provider 正常。
- **本次修复与验收边界：** 本地 `web/portal/src/routes/Assistant.tsx` 曾隐藏除 `message_too_long` 外的所有 `routing_status=failed` 原因，导致失败消息只露出重处理按钮；现显示 `routingFailureText` 提供的安全中文说明，长度超限仍保留原文、给出缩短建议并隐藏同内容重试。也覆盖重复请求继承原消息失败状态的路径。Assistant 全量测试 210/210、类型检查、`build:pc` 及 `git diff --check` 通过。首次强制刷新仍只读到重处理按钮；之后用 `--force-renderer-accessibility` 重启实际 `morde-pc` 并重新打开同一合成旁聊，失败原因“消息上下文暂时无法读取”已在气泡内显示，PC 失败原因展示通过。长追问仍无回答；测试服务未运行本地服务端工作树，未获得服务端诊断或模型用量。
- **源码诊断与后续回归：** 截图文案对应前端 `routing_failure_reason=routing_context_unavailable`。它是宽泛路由失败类别：Worker 会在读取会话快照失败、消息聚合仍未解决、重读快照失败、修复状态查询失败或上下文冲突后使用该状态；当前服务端日志只记录消息 ID、失败类别、错误码和分类，没有记录具体阶段/原因。因此截图能排除“明确报成模型超限”，但没有对应消息 ID 和服务端日志，仍不能锁定这次远端失败的底层分支。另确认历史工具把历史消息错误地按助手回复的 32 KiB 限制校验；42,603 字节长消息虽低于会话输入的 128 KiB 协议预算，仍会在原文检索时被拒绝。历史工具原先也固定返回消息开头 1,200 个字符，可能再丢掉中段命中。现将历史校验改为会话输入预算，并让当前/个人历史检索返回围绕命中词的有界片段；`TestCloudDSHCurrentConversationHistorySearchReturnsMiddleOfLongMessage` 用单条 800 记录、超过 32 KiB 的合成消息验证可返回第 0400 条。`go test ./internal/app -count=1` 通过。此为本地机制修复证据，不等于已复现或修复截图对应的远端路由失败。
- **限制：** 未取得本次长消息和失败追问的 Provider 用量、Token 统计、Tokenizer 结果、消息/Task ID 或请求 ID；没有目标模型上下文窗口及可靠 Tokenizer，无法判断是否达到 8,192 tokens。远端测试服务未运行当前工作树，PC 结果不能归因于本地实现。未执行 iOS、累计历史超窗口、云端任务与子 Agent、重连恢复或 60 分钟耐久验收。

### 本机 PC 长历史分页夹具（2026-11-22；合成数据，不计作模型追问验收）

- **环境：** 当前工作树构建的 `morde-pc`，独立 `/tmp/morde-pc-harness.*` user-data profile；真实 HTTP/API handlers 连接本机隔离 PostgreSQL，服务只监听 loopback。未访问远程测试服务，未附加或发送文件。
- **输入：** 临时夹具在主会话预置 840 条合成用户消息，每条约 10 KiB，总量超过 8 MiB；首条含 `ORCHID-PC-HISTORY-SENTINEL-8472`。PC 登录后收到本地会话历史，使用“加载更早消息”翻页到 `row=0000` 并读到首条哨兵；此时更早消息按钮消失。该 UI 观察证明能到达历史起点，不证明所有消息同时可见或模型读到了这些上下文。
- **执行结果：** 含客户端的首轮夹具因未在 10 分钟内触发临时 `STOP_FILE` 而以 `browser fixture timed out` 退出；这是验收驱动器收尾超时，不是通过。随后本机重跑在读到新临时停止路径后立即触发，夹具数据库断言确认 840 条记录并在 13.779 秒通过。该重跑没有 PC 客户端连接，因此只确认种子和数据库断言。
- **限制：** PC UI 提示“工具连接暂不可用”；此夹具不挂真实 DSH/Provider，不执行历史搜索 Task。客户端没有在本用例发送追问，不能算长上下文推理、真实回复或 MH-CTX-001 通过。无截图（本机截图接口返回捕获失败）；可访问性树在大量消息控件下达到 1,200 个元素上限。长对话的真实 DSH 证据见上面的 Worker E2E；PC/iOS 追问接续和 60 分钟耐久仍待验收。测试服务和隔离客户端已停止。

### 本机 PC 运行中普通追问夹具（2026-11-22；合成模型/执行器，不计作真实模型验收）

- **环境与步骤：** 当前工作树的 `morde-pc` 使用单独 `/tmp/morde-pc-harness.*` profile，连接只监听 loopback 的临时 HTTP/API 服务与本机隔离 PostgreSQL 16。通过实际 PC 输入框发送 `Morde browser acceptance: long background task`；数据库确认对应 Task 仍为 `running` 时，再从同一会话发送 `Morde browser acceptance: quick reply`。
- **结果：** 页面显示普通回复“本地验收：快速请求直接回复。”；数据库记录两条用户消息和一条助手回复，长任务当时仍为运行态。`TestConversationBrowserAcceptance` 以 `go test -count=1 -timeout=6m -v ./internal/store/postgres -run '^TestConversationBrowserAcceptance$'` 通过（测试 337.82 秒，包 339.579 秒）。结束夹具时关闭隔离 PC 客户端以释放长连接 SSE；这只是本地测试服务收尾步骤。
- **测试夹具修正：** 首轮复现中合成 `ModelResponse` 漏设 `StopReason="stop"`。路由网关会把未明确正常结束的响应按协议标为无效，因此修正 `browserAcceptanceModel` 的成功响应，测试随后通过；这是测试夹具缺字段，不是产品路由解析器缺陷。
- **限制：** 模型和任务执行器均为本地合成替身；长任务只模拟运行状态，没有证明真实 DSH 工具调用、任务完成、真实 Provider 回复、Task 定向追问/停止、iOS 接续或 60 分钟耐久。该结果只证明本机 PC 消息入口在后台 Task 运行期间仍能完成一条普通快速对话。

### 本机 PC S05 客户端验收（2026-11-22；合成模型/执行器，不计作真实模型验收）

- **实现：** S05 分支 `codex/harness-s05` 基于共同本地基线 `e009815383daaa883ec7f2b40fe2ec7cdeb7397a`，只改 PC 内嵌 Portal 的 Assistant 路由、直接样式和测试。此前失败消息只露出无说明的 `!` 重处理按钮；现按 `routingFailureText` 显示安全中文原因及带标签的重处理按钮。重复消息不继承原消息的失败原因；超长消息保留原文、显示缩短建议并禁止同内容重试。未加依赖、改 DTO 或改独立 Web 用户端。
- **本机验证：** `pnpm exec vitest run src/routes/Assistant.test.tsx` 210/210 通过；`pnpm run typecheck`、`pnpm run build:pc`、桌面端 `npm run build` 通过。使用当前 S05 工作树启动真实 `morde-pc`（内嵌 Portal，而非独立浏览器），单独 `/tmp` profile 指向 loopback-only 测试服务。PC 实际发送普通快速消息，Accessibility 查询到合成回复“本地验收：快速请求直接回复。”；发送“已接单后任务失败”和“等待用户授权”两项后，夹具 API 分别确认 `agent_acknowledged=true/task_status=failed` 与 `agent_acknowledged=true/task_status=waiting_user/pending_request_status=pending`。隔离 PostgreSQL 的 `TestConversationBrowserAcceptance` 使用本机随机端口和随机 DSN，显式选取 `failed,approval`，写入停止标记后通过：测试 126.46 秒，包 127.303 秒；容器随测试结束清理。首次尝试未触发停止标记而超时，未计通过；随后完整重跑通过。
- **状态/恢复操作：** 另一次同一隔离 profile 的实际 PC 操作提交了运行中 Task、普通状态追问和普通快速问题；关闭并重新启动 PC 后，登录态恢复，客户端重新请求同一会话消息和 Task 状态。该探索使用的长运行 fixture 因遗漏停止标记而超时，因此只记录为 UI/API 操作证据，不替代成功的 PostgreSQL 验收，也未从无障碍树确认状态回复全文。屏幕捕获因 macOS Screen Recording 权限不可用；未生成截图。
- **未覆盖与边界：** 实际 PC 中未注入单独的 `routing_status=failed` 消息样本；错误文案、重处理入口、重复失败和超长禁重试由 210 项组件测试验证。尝试用 Accessibility 向真实客户端输入 132,305 字节合成文本时操作超过 60 秒无响应，已取消，未确认发送，不计通过。该输入边界另由本地 Worker/PostgreSQL/Runtime 既有回归覆盖。未改同步入口，故未重跑文件夹同步。审批费用合同审计显示既有卡片支持本次/累计费用的已知或未知状态，但服务端当前写入未知，且合同没有通用金额限额字段；PC 本轮没有伪造限额或添加授权逻辑。未访问共享站点、未使用用户提供的远程凭据/API key、未发送文件。H06 的真实 Provider、PC/iOS 接续、累计历史与耐久验收仍未完成。

### 本机运行中消息投递回归（2026-11-22；分层自动化测试）

- **环境：** 使用 loopback-only 的临时 PostgreSQL 16 容器和本地 Node DSH Runtime；容器及隔离数据库已在测试后删除。模型使用合成响应，没有发送项目文件或访问远程测试服务。
- **PostgreSQL 路由：** `go test ./internal/store/postgres -run '^TestConversationRouteSteersOnlySafeRunningTaskSupplement$' -count=1` 通过（3.941 秒）。正在运行的 Task 收到安全补充后，消息只关联该 Task 并以 `steer/pending` 等待投递；改变任务范围的输入进入澄清，不被误当作补充。
- **Go DSH executor：** `go test ./internal/worker -run '^(TestCloudDSHExecutorDeliversMessageDuringModelCall|TestCloudDSHExecutorDeliversPendingConversationMessageOnce)$' -count=1` 通过（4.531 秒）。模型调用期间到达的两条消息按顺序进入后续模型轮次，重复投递仍按消息 ID 去重。
- **Node DSH Runtime：** `node --test --test-name-pattern='account runtime forwards fenced running message delivery to the task agent|replays an enqueued steer after its checkpoint acknowledgement is lost|does not claim a steer twice when restart follows its claim checkpoint' runtime/morde-cloud-runtime/test/runtime.test.mjs` 通过（3/3，2.105 秒），覆盖任务栅栏、入队检查点回执丢失重放及领取后重启不重复领取。
- **长历史及推理中补充：** `go test ./internal/worker -run '^TestConversationSummaryDSHMainAndSideChatsContinueAfterLongHistoryRestart$' -count=1 -timeout=8m` 通过（29.80 秒）；使用 840 条连续 predecessor 历史，在本地 Node DSH Runtime 重启后完成授权原文搜索。另在模型调用挂起时向运行中的 Task 投递安全补充，确认旧模型输出及工具调用在执行前被丢弃，DSH 将新消息与授权历史检索纳入后续推理并完成任务；后续并发路由断言也通过。该结果是本地合成模型/隔离 PostgreSQL 证据。
- **运行时回归：** 在 `runtime/morde-cloud-runtime` 目录执行 `node --test --test-concurrency=1 test/runtime.test.mjs test/compaction-recovery.test.mjs test/hermes-compaction-runtime.test.mjs`，144/144 通过（55.943 秒）；覆盖运行时、压缩恢复及 Hermes 压缩行为。另执行 `node --check src/engine.mjs` 与 `git diff --check`，均通过。
- **限制：** 以上是数据库路由、Go executor 和 Node Runtime 的分层覆盖，不是一次从真实 PC/iOS 经服务端、Provider 到实际 Task 完成的端到端验收；未覆盖真实模型下定向追问、独立 Task 并行、用户停止、跨端接续或 60 分钟耐久。因此 `MH-MSG-001` 与 `MH-DUR-001` 的整体验收状态不变。

### S02 合并后回归（2026-11-22；本机当前工作树）

| 覆盖 | 命令 | 结果 |
|---|---|---|
| Runtime 投递、压缩、恢复与 Hermes 压缩 | `cd runtime/morde-cloud-runtime && node --test --test-concurrency=1 --test-reporter=dot test/runtime.test.mjs test/compaction.test.mjs test/compaction-recovery.test.mjs test/hermes-compaction-window.test.mjs test/hermes-compaction-runtime.test.mjs` | 178 项通过；合并后覆盖 steer 流中作废旧答案/工具调用，以及检查点后、IPC 派发前到达消息的版本栅栏。 |
| App checkpoint/inbox | `cd server && go test ./internal/app -run 'TestAgentCheckpoint|TestCheckpointInbox' -count=1` | 通过。 |
| PostgreSQL DSH 流式消息 | `cd server && go test ./internal/store/postgres -run '^TestCloudDSHStream' -count=1` | 全套通过；pending same-Task steer 后旧 delta 被拒，已展示快照保留为 interrupted。 |
| Worker DSH | `cd server && go test ./internal/worker -run '^TestCloudDSH' -count=1` | 全套通过（67.075 秒）；新协议回归确认 pending steer 先送达 Runtime，旧模型工具调用不执行。 |
| 840 条长历史重启 E2E | `cd server && go test ./internal/worker -run '^TestConversationSummaryDSHMainAndSideChatsContinueAfterLongHistoryRestart$' -count=1 -timeout=8m` | 通过（45.623 秒）；真实本地 Node DSH Runtime 重启后完成授权历史检索。 |

Worker 全套中的 `TestCloudDSHBackgroundOutputContinuationAfterLeaseReclaim` 曾在两次整组运行时于 claim 检查失败；单测复跑和随后整组运行通过。未确认其间歇失败根因，保留为时序风险。测试使用合成模型和本机隔离 PostgreSQL；未调用真实 Provider、测试站点或客户端入口。`node --check src/engine.mjs`、相关 Go 文件 `gofmt -d` 和 `git diff --check` 均无输出。

### S00 主工作区整合复验（2026-11-22；本机隔离环境）

测试产品代码基线为 `fd18564e`；之后仅把 S02 的回执断言修正为检查 S04 包裹格式，测试提交为 `af9c960b`。S01、S02、S03、S04、S06 的实现已在本地 `main`，没有推送或部署。

| 覆盖 | 命令 | 结果 |
|---|---|---|
| App 全量 | `cd server && go test ./internal/app -count=1` | PASS，22.636 秒。 |
| PC Assistant 状态 UI | `npm --prefix web/portal test -- src/routes/Assistant.test.tsx`；`npm --prefix web/portal run typecheck` | 210/210 与 typecheck 通过，Node `26.13.0`。本轮未运行生产构建；Portal `engines` 声明 `24.x`，此项仅作补充结果。当前 `web/portal` Assistant 源文件与 S05 实际 PC 验收工作树无差异；前述 PC failure-label 实际操作及 build 证据见“S05 PC 客户端验收”。 |
| S01 路由/摘要 | `cd server && CH_TEST_DATABASE_URL=postgres://postgres:local_test_only@127.0.0.1:55432/postgres?sslmode=disable go test ./internal/store/postgres -run '^(Test(H01SummaryConcurrentMessageAndStaleCommit|H01SummaryCommitRechecksProjectMembership|H01SummaryScopeVersionChangeInvalidatesOldSummaryAndReopensSources|CoordinatorRouteRetriesConfirmedRateLimitWithNewMeteredIdentity|ConversationRouteRetriesConfirmedRateLimitWithNewMeteredIdentity|ConversationSummaryPersistenceLeasesReplayAndInvalidation|ConversationSummaryInputPagesKeepLongSourcesAndExcludeSuppressedDescendants|ProjectConversationSummaryInputSharesOnlyProvenMemberHistory|TaskConversationSummaryFailsClosedWhenSourcesOrMemoryChange))$' -count=1 -timeout=8m` | 9 项通过，17.649 秒。 |
| S04 validation/回执 | `cd server && CH_TEST_DATABASE_URL=postgres://postgres:local_test_only@127.0.0.1:55432/postgres?sslmode=disable go test ./internal/store/postgres -run '^Test(PostgresTaskValidation|PostgresModelSettlementRejectsReview|PostgresReviewModel|ConversationResult|ConversationTaskResultReceipt|TaskResultReviewMessages|ConversationResultReceiptLocksValidationInputsUntilCommit)' -count=1 -timeout=8m` | 定向组通过，39.187 秒；包括回执字段、单次发布和并发事务持有 validation 输入锁。 |
| S04 review Worker | `cd server && CH_TEST_DATABASE_URL=postgres://postgres:local_test_only@127.0.0.1:55432/postgres?sslmode=disable go test ./internal/worker -run '^(TestTaskValidationReviewWorker|TestTaskValidationReviewInput|TestValidReviewContentEvidence)' -count=1 -timeout=8m` | 通过，2.110 秒。 |
| S02/S03 Worker 跨层 E2E | `cd server && CH_TEST_DATABASE_URL=postgres://postgres:local_test_only@127.0.0.1:55432/postgres?sslmode=disable go test ./internal/worker -run '^(TestCloudDSHCompletionRaceRecoversPendingSteerOnSameSession|TestConversationSummaryDSHMainAndSideChatsContinueAfterLongHistoryRestart|TestAccountRuntimePostgresAndRealNodeContinueAfterFirstTaskContextEnds)$' -count=1 -v -timeout=8m` | 3 项通过，34.084 秒。真实本地 Node Account Runtime/DSH Runtime + 隔离 PostgreSQL；覆盖 Account Runtime 两个 Task 上下文连续、840 条历史在 Runtime 重启后检索，以及模型推理中 steer 命中完成 fence 后同 Session 重推理、side effect 一次、旧 completion/回执零发布、修订后单一回执与 source 发布。 |

本地 PostgreSQL 16 使用临时容器、仅绑定 `127.0.0.1:55432`、无持久卷，测试结束后已停止清理。主分支首次 E2E 曾因断言仍要求 assistant 正文等于原始摘要而失败；S04 已给回执添加主助手说明、Task 完成和 validation 状态，故仅把 S02 测试改为检查正文子串及有界状态标签，未改产品代码。一次与 PostgreSQL 大组并行的重跑在完成 fence 等待超时；隔离后串行重跑通过。此前 H09 的 `model_unavailable` 也定位为隐藏 result-review route 未被测试 resolver 配置模型的 fixture 缺陷，未放宽生产路由资格。

这些均为合成模型/本机数据库证据；未访问共享测试站、未配置或调用真实 Provider、未运行当前代码的 PC→iOS 实际入口或 60 分钟耐久验收。H01/H05/H06/H09/H10 及 P0 仍按 TODO 保持未完成。

### S00 主工作区整包失败复核与定向补测（2026-11-22；本机隔离环境）

- **基线与范围：** 本地 `main` 已整合 S01–S04 的测试/实现修复及 S02/S03 child checkpoint、admission 和 SSE 测试适配，当前 HEAD `acbdfb67`。本轮 S00 另修复路由分类请求在最小 4K 模型窗口下的提示预算和 history slice 别名问题；只在本机工作区修改，未部署、未访问共享站点或外发文件。
- **整包初次结果：** `CH_TEST_DATABASE_URL=<本机隔离 PostgreSQL> make it` 失败退出，耗时 962.341 秒；日志保存在本机 `/tmp/morde-s00-make-it-20261122.log`。初始失败为 PostgreSQL 包 15 项、Worker 包 5 项。S03 修复可空 Provider model SQL NULL、Task activity/stall notice 持久化及相关测试 fixture/断言；S04 修正 validation receipt 和 project-scoped fixture；S02 修复 child replay 使用持久 root checkpoint baseline，并修正重启测试夹具；S03 修正生命周期测试 store admission 透传和 SSE keepalive reader。没有因失败放宽数据库约束、权限、回执门禁或审批断言。

| 覆盖 | 命令/用例 | 结果 |
|---|---|---|
| App 全量 | `cd server && go test ./internal/app -count=1` | PASS，20.739 秒。 |
| 路由最小窗口 | `cd server && go test ./internal/worker -run '^(TestFitConversationRouteContextFitsMinimumWindowWithIncompleteHistoryAndCandidates|TestFitConversationRouteContextDropsHistoryTextButKeepsReferences|TestFitConversationRouteContextDropsOversizedSummary)$' -count=1` | PASS，3 项。大候选/不完整历史在 4096 token 窗口 fixture 中被安全收缩，候选集合标记不完整，模型输入预算仍在界内。 |
| 长运行 Task 短追问最小窗口 | `cd server && go test ./internal/worker -run '^TestFitConversationRouteContextShrinksReferencedTaskForShortFollowup$' -count=1` | PASS，1 项（0.725 秒）。保留被引用的长运行 Task、截断其长目标并标记候选集合不完整，最终路由输入仍在 4096-token fixture 窗口内。 |
| 前序长请求摘要保留 | `cd server && go test ./internal/worker -run '^TestFitConversationRouteContextShrinksPreviousRequestWithoutLosingItsDigest$' -count=1` | PASS，1 项（1.883 秒）；保留原消息 ID 与完整正文 SHA-256，同时对路由预览做安全截断并保持模型请求在 4096-token fixture 窗口内。 |
| PostgreSQL 初始失败复验 | 隔离 PostgreSQL 下重跑初始失败中除修订重启 E2E 外的 14 项：回执、项目模型派发/预留、共享项目历史、streaming、task activity/stall 及 pending-input completion | PASS，14 项，15.263 秒。 |
| Worker / Node 恢复与长历史 | 隔离 PostgreSQL 下 `TestCloudTaskWithCancelledPersonalChildFailsClosedAfterNodeRestart`、`TestCloudDSHBackgroundOutputContinuationAfterLeaseReclaim`、`TestCloudTaskHostGenerationFencePreservesAgentChildCheckpoint`、`TestA30TaskFileFetchRunsFromChatThroughPostgresHubAndPCBridge`、`TestConversationSummaryDSHMainAndSideChatsContinueAfterLongHistoryRestart` | PASS，5 项，41.020 秒。 |
| 会话修订重启（修复前） | `TestConversationRevisionStopsRealAgentAndRestartsWithLatestMessages` | 修复前失败：新版 Task Runtime 退出但没有结果，报告 `child_exited_without_result`。后续诊断和修复结果见下方 S00 记录。 |
| 运行中任务生命周期 | `CH_TEST_DATABASE_URL='postgres://s07triage:s07-local-test-only@127.0.0.1:55435/s07test?sslmode=disable' go test ./internal/worker -run '^TestCloudTaskSurvivesClientDisconnectAndPublishesItsPrivateWorkspaceView$' -count=1 -v` | PASS，S02 在当前 HEAD `acbdfb67e38cdaecc20d87669c21b482cc84c76a` 的私有 PostgreSQL 上复验，用例 7.28 秒、Worker 包 8.083 秒。命令输出通过 `2>&1 | tail -n 12` 截尾，使用 `set -o pipefail` 保留退出码；容器已删除。先前 handshake/`deferred task agent changed` 失败未在本次复现，不作为共同根因证据。 |

- **S00 路由根因与机制：** 不完整 history 同时带有截断候选时，路由提示重复声明了 history-incomplete/no-inference 规则，和较大的候选列表一起可能使短消息在未知模型容量时无法装入保守的 4096-token 窗口。S00 压缩候选边界说明，并在历史检索任务提示中合并不完整历史规则；一般不完整历史仍保留 no-inference 提示。另在 context fitting 前复制 history slice，避免 fit 对共享底层数组的修剪污染用于 Apply 快照校验的原始 snapshot。定向单测证明代表性大候选输入可以在 4096 token 预算内完成；尚未以真实 Provider 复验。
- **修订重启 E2E 根因与修复：** 最初根因是 Go start frame 漏传 delivery mode，Runtime 将消息默认为 `followup`，导致同 ID 的 v4 `steer` 被拒绝。补齐 mode 后复验又暴露 personal mutation 已提交时，恢复准入检查先于收据对账，可能把已有副作用误判为未派发；Worker 现在先以持久收据验证并复用该结果，再处理后续 steer。另为无法确认的恢复工具结果增加固定 `TOOL_OUTCOME_UNKNOWN` checkpoint 标记；Store 严格验证该标记、保留结果并保持未对账，不允许它满足完成栅栏。
- **最终定向复验（2026-11-22）：** `cd runtime/morde-cloud-runtime && node --check src/engine.mjs && node --check src/ipc.mjs && node --check test/runtime.test.mjs` 通过；Node 定向投递/恢复回归 13/13 通过。`cd server && go test ./internal/worker -run '^TestCloudDSHCheckpointHistoryPersistsUnknownSupersededToolResultWithoutReconciling$' -count=1` 通过。使用本机隔离 PostgreSQL 临时数据库运行 `go test ./internal/store/postgres -run '^TestConversationRevisionStopsRealAgentAndRestartsWithLatestMessages$' -count=1 -v`，跨层 E2E 通过（2.79 秒；Worker 包 3.637 秒），确认两条修订顺序无丢失/重复，personal mutation revision 保持 1，ToolCalls 仍为 1。PostgreSQL 测试容器已停止删除，临时数据库由 fixture 自动删除；临时诊断输出已清理。`git diff --check` 通过。
- **Node 定向命令：** `node --test --test-concurrency=1 --test-name-pattern='reconciles an interrupted tool call before resuming|supersedes an interrupted tool recovery|v4 supersede for another recovering call|v4 supersede preserves a checkpointed tool result|v4 supersede releases a pending delegated child recovery|mismatched v4 target does not release a pending delegated child recovery|reconciles an interrupted MCP IPC call|revoked MCP grant blocks an interrupted call|replays an interrupted delegate using the reconciled child output|replayed background delegation returns a durable handle|resumes an interrupted child from its own checkpoint|Task start validates persisted message modes|start-seeded persisted message modes' test/runtime.test.mjs`，13 项通过。
- **未覆盖与结论：** 未重跑 962 秒整包；真实模型、PC→iOS 同会话、账号隔离、指定远程环境、完整文件夹同步与 60 分钟耐久验收仍未执行；H01 和 H06/P0 保持未完成。E2E 使用合成模型和本机隔离 PostgreSQL，只证明当前修订恢复跨层路径，不证明 Provider 或客户端验收。

### S00 用户指定 Harness 分支合并与验证（2026-11-22）

- **起点与范围：** 从本地 `main` / `origin/main` 相同提交 `ada69312946a235b9aa58577dcb754f7f7ae36ba` 建立隔离集成 worktree `codex/harness-merge-all`。按截图逐一合并以下 19 个分支：`codex/harness-h06-integration`、`codex/harness-s01`、`codex/harness-s01-coordinator-rate-limit`、`codex/harness-s01-history`、`codex/harness-s01-main`、`codex/harness-s02-go`、`codex/harness-s02-integration`、`codex/harness-s02-node`、`codex/harness-s02-receipt-fix`、`codex/harness-s02-review`、`codex/harness-s03-integration`、`codex/harness-s03-review`、`codex/harness-s04-integration`、`codex/harness-s04-main`、`codex/harness-s05`、`codex/harness-s05-review`、`codex/harness-s05-review-2`、`codex/harness-s06`、`codex/harness-s06-regression`。
- **冲突处理：** H06/S01/S02/S03/S04/S06 合并中出现的冲突，均通过对照两侧实现和提交历史解决，保留当前集成树中的较新安全约束与回归覆盖。冲突文件为 `docs/Morde_Harness_并发实施/04-结果验证与交付.md`、`docs/Morde_Harness_并发实施/06-iOS客户端.md`、`server/internal/app/conversation_route_h01_test.go`、`runtime/morde-cloud-runtime/src/engine.mjs`、`server/internal/store/postgres/conversation_result_aggregation_integration_test.go`、`server/internal/store/postgres/conversation_result_review.go`、`server/internal/store/postgres/task_agent_stall_integration_test.go`、`server/internal/worker/cloud_dsh_executor_test.go`、`server/internal/worker/cloud_dsh_session_tree.go`、`server/internal/worker/conversation_context_dsh_e2e_integration_test.go`。例如保留了收据发布事务对 review/task/event 的共享锁、已应用 steer 的 admission fence、最新的 child checkpoint/restart 覆盖和完整 validation/UI 回归记录；没有将旧分支中缺少这些更新的文件版本覆盖进来。
- **Git 验证：** 19 个分支 tip 对集成分支执行 `git merge-base --is-ancestor` 均成功；无冲突分支使用正常 merge，冲突按文件比较后解决，未使用 `git merge -s ours`。合并树相对起点只有 S01 交接文档一处内容差异（42 行新增、2 行删除）；随后增加管理文档，产品源码 diff 仍为空。正常 fast-forward 后执行 `git push origin main` 成功，合并提交为 `e631d4cdd9ec68e1143f93a46f5572a54702862f`；随后 `main` 与 `origin/main` 前进到 `a23d7e7572f349211992bdea69c541a31a29de5c`（`fix: 优化harness`）。当前本地和远端 `main` 均为 `a23d7e7572f349211992bdea69c541a31a29de5c`，19/19 指定分支 tip 仍是其祖先。
- **分支与 worktree 清理：** 截图中的 19 个分支 tip 均为 `main` 祖先，目标 worktree 均已清理，19 个本地分支引用已删除。`codex/harness-s05` 有三处未提交 Portal 改动，经逐文件比较与 `main` 完全相同后随其 worktree 一并清理。临时 `codex/harness-merge-all` 与 `codex/merge-to-main` 分支/worktree 也已移除；后者只剩未完成的冲突工作区，已确认其已提交 tip 在 main 中。`git worktree prune` 清掉已不存在路径的登记。未删除无关的 `workspace-1` 和 `codex/client-login-ordering-20261105`。
- **测试范围：** 本次分支整合没有改变产品源码，因此未机械重跑代码测试。复用上方同一产品源码快照已有的 App、路由预算、14 项 PostgreSQL、5 项 Worker/Node 及生命周期 E2E 定向结果；当时已知会话修订重启 E2E 尚未解决，后续修复与通过结果见“修订重启 E2E 根因与修复”。H06/H00 不因此标完成。对合并后的文档与 Git diff 执行 `git diff --check main` 通过，冲突标记扫描无匹配；新提交对象中的 API key/私钥常见格式扫描无匹配。

### S00 合并后剩余本地分支与 worktree 清理 2026-11-23

- **核验：** 当前 `main`/`origin/main` 为 `51cbe1375e02abfd780c9b9ee349d1fa85e79b99`。本地剩余 `codex/client-login-ordering-20261105`（`e5877690`）与 `workspace-1`（`fd8574dd`）均通过 `git merge-base --is-ancestor <branch> main`；`git log --oneline main..<branch>` 无输出。目标 `workspace-1` worktree `git status --short --branch` 仅显示干净分支状态。远端 `git ls-remote --heads origin` 只列 `refs/heads/main`。
- **清理：** 执行 `git worktree remove /Users/zhongxuan_li/.thinkrail/worktrees/morde/workspace-1`、`git branch -d workspace-1` 和 `git branch -d codex/client-login-ordering-20261105`。三项成功；清理后 `git worktree list` 只列 `/Users/zhongxuan_li/Desktop/morde`，`git branch -vv` 只列 `main`，远端仍只列 `main`。主工作区内 8 个本地未提交文件未触碰、未推送。
- **远端核对：** `git fetch origin main` 后本地 `main` 与远端提交均为 `a23d7e7572f349211992bdea69c541a31a29de5c`；`git ls-remote --heads origin` 只返回 `main`，因此截图分支没有待推送的远端引用，当前不需要再次 push。合并历史本身不代表真实 Provider、PC/iOS、云端电脑或耐久验收通过。

- **后续 `dev` 引用复核（2026-11-23）：** 再次只读检查时远端列出 `main` 与 `dev`（`900bd6bc`）。获取远端引用后，`git merge-base --is-ancestor origin/dev main` 成功，`git log --oneline main..origin/dev` 无输出；该 tip 已由历史 PR #1 合入 `main`。截图指定的 19 个 `harness-*` 引用均不在远端列表中，且此前逐个验证其 tip 为主线祖先，因此没有额外合并或推送。此项是上一条“仅 main”核验后的远端引用状态更新。

### S00 会话修订重启 E2E 退出诊断（2026-11-22；本机隔离 PostgreSQL）

- **退出状态诊断实现：** S02 在 `task_terminated.reason` 中补充有界 child `exit_code` 或信号信息，显式终止原因保持原值、Task 状态仍为 `unknown`。Node 定向测试 `node --test --test-concurrency=1 --test-name-pattern='reports unexpected child signals' test/runtime.test.mjs` 通过（1/1）；两个改动文件的 `node --check` 通过。
- **先前复现：** `TestConversationRevisionStopsRealAgentAndRestartsWithLatestMessages` 两次不带捕获运行均在修订 Task 阶段以 `child_exited_without_result; exit_code=1` 失败。此前两次 stderr 捕获尝试额外向 `bin-account.mjs` 环境注入诊断 flag，被其环境白名单拒绝，因此握手失败是诊断方法造成的伪象，不代表原始 E2E 握手不稳定。
- **根因诊断：** 使用不修改环境变量的本机 stderr 捕获重跑同一 E2E，输出 `content_same=true attachments_same=true mode=followup->steer version=4 supersede=true`，随后在 `runtime/morde-cloud-runtime/src/ipc.mjs` 的去重校验拒绝该帧。调用链确认：Go `cloud_dsh_session_tree.go` 构造 start 的 `initial_message`/`revision_messages` 时遗漏持久 delivery mode；Node `WorkerIPC` 把初始消息默认按 `followup` 记账，稍后服务端为同一 ID 发出的持久 `steer` supersede 帧因此被误判为模式冲突，触发 `exit_code=1`。内容和附件完全相同；同 ID 真实不同模式仍须拒绝。
- **诊断与修复状态：** 临时捕获只作用于合成本机 E2E，且所有 stderr/IPC 测试诊断都已恢复；产品改动只保留有界 child 退出码/信号回传、mode 持久传播、恢复调用安全处理及已验证的 receipt reconciliation。最终隔离 PostgreSQL E2E 通过，H01 仍因真实 Provider 与客户端验收缺口保持进行中。

### H05 Artifact 审核来源绑定补强（2026-11-22；本机合成输入）

- **实现：** S04 在现有 review packet 中加入 Artifact 的 Workspace revision、canonical SHA-256 和从持久 Task 修订证据引用解析出的 `source_call_id`，并校验 Artifact workspace 与当前 Task workspace 一致、路径和摘要有效、大小在既有限制内。缺失 CallID、Artifact 记录或来源/元数据无效、超限时，证据状态保持 `unavailable`；没有读取或注入产物字节。review system prompt 明确说明 CallID 与 revision/hash 绑定的只是来源和 metadata，不能证明执行环境或产物内容正确。
- **验证：** `cd server && go test -count=1 ./internal/worker -run '^TestTaskValidationReview'`、`cd server && go test -count=1 ./internal/app -run '^TestTaskValidation'` 均通过；回归检查合法 CallID/revision/hash 同条进入输入包、缺 CallID/缺 hash、错 workspace、负 revision、超限 size 和缺失 Artifact 时 fail closed，原始测试产物字节未进入请求。`git diff --check` 通过。
- **范围：** 未改数据库 schema、API、Artifact 存储或交付硬门禁。S04/H05 仍未完成：未有可信执行环境身份，review 模型也没有取得可核查的 Artifact 内容；工程/非工程真实场景、客户端和 H06 入口未验收。

### S00 H05 证据读取边界审计 2026-11-22

- **审计结论：** S04 的 `TaskValidationReviewSnapshotReader` 只提供 Task/revision/result 与 Artifact metadata，没有 claim-bound 内容读取方法。仓库已有 `TaskService.OpenTaskArtifactContent`，会复用 Task/Host 授权并从 `WorkspaceSyncService.OpenCommittedArtifact` 读取固定 revision、校验 manifest/block/整文件 SHA-256；但通用方法本身不绑定当前 review claim、Task evidence ref 与 step。metadata 和 hash 证明来源及字节完整性，不证明语义正确。
- **边界与决策：** 把 Artifact bytes 填入远程模型请求会把文件内容发送出本机，违反仓库 `AGENTS.md` 的本地文件约束；本轮未增加 claim-bound 读取、未将内容放进 reviewer 请求，也未调用外部环境。未来若需语义核验，应提供符合本地文件约束的本地复核路径。当前 metadata-only 输入继续要求 reviewer 对无法读取的 Artifact 内容标 `insufficient`，服务端 verdict 保持 `pending`。
- **仍待验收：** 持久 Host/操作记录提供的可信环境身份、工程与非工程真实场景、H06 客户端入口与环境验收。只读审计无代码改动、无测试执行；本地 H09 Token 规模测试另见同轮 TODO/验证记录。

### S00 H05 Artifact claim-bound 内容复核边界 2026-11-23

- **调用链核对：** `TaskValidationReviewWorker.reviewInput` 只校验 Artifact 与当前 Task/step/sequence、安全 `source_call_id` 和 Workspace/revision/path/size/SHA metadata，然后将 `artifact_metadata_only` 加入 reviewer packet；系统提示也明确 metadata/hash 不证明内容或运行环境。服务端 validation fact 对 web search/read 的完整性证据有专门路径，但 Artifact SideEffect ref 不进入该事实。没有发现仅凭 Artifact metadata 得到 PASS 的途径；当前缺失语义证据保持 `pending/insufficient`。
- **本机读取边界：** 现有 `TaskService.OpenTaskArtifactContent` 复用 Task/Host 授权，底层 `WorkspaceSyncService.OpenCommittedArtifact` 校验 pinned immutable revision、manifest/path、regular-file、大小与 SHA，并清理临时 spool。但它不是 claim/evidence-bound 读取；仓库也没有同时核对 review claim、SideEffect ref、step/sequence、持久 `source_call_id` 和精确 Artifact bytes 的入口。不能直接按路径读取或把 bytes 放进当前远程模型 prompt，因为这会发送本地文件内容。
- **结论：** 本轮未改代码、未运行测试、未读取 Artifact bytes。若后续要做内容验证，应先提供在本地运行、格式/断言范围明确的 verifier；必要时再以当前 review claim 和 evidence ref 精确绑定到现有授权/不可变读取路径。远程 reviewer 只能接收不含 bytes 的本地核验结论；格式不支持或证据不足继续 `pending/insufficient`。可信执行环境身份、真实工程/非工程报告及客户端展示仍待 H06，H05 不完成。

### S00 H02 确认 429 后的 Worker 取消恢复 2026-11-22（本机隔离 PostgreSQL）

- **根因与改动：** `ConversationRouteWorker.RunOnce` 收到分类阶段已确认的 Provider 429 后，如果 worker context 同时取消，会切换到限时 `WithoutCancel` context 完成数据库恢复；原代码却把已计算的重试延迟清零，导致存储层将 429 按不可重试结果失败。现保留确认的有界 Retry-After，只将恢复事务从已取消的请求 context 解耦。
- **Worker 回归：** `cd server && go test ./internal/worker -run '^TestConversationRouteWorkerHandlesOnlyConfirmedBoundedRateLimits$' -count=1` 通过（2.167 秒）；覆盖分类返回已确认 429 后取消 worker context，仍将原延迟传给恢复处理器。
- **持久层回归：** 使用临时 `postgres:16.15-bookworm`（仅绑定 `127.0.0.1:55432`，无持久卷，运行后删除）执行 `cd server && CH_TEST_DATABASE_URL=<本机一次性 PostgreSQL 16 DSN> go test ./internal/store/postgres -run '^TestConversationRouteRetriesConfirmedRateLimitWithNewMeteredIdentity$' -count=1 -v -timeout=3m`，3 个子用例通过，4.451 秒。新增取消竞态用例检查路由仍为 `pending`、attempt 只递增一次、Retry-After 仍生效、拒绝的模型调用和用量账本均为 `rejected`，且 Provider 只调用一次。
- **边界：** Provider 为合成客户端；未验证真实 429/Retry-After 头、真实 worker 进程退出、真实模型首响与流中断。H02 仍进行中。

### S00 H02 模型客户端恢复边界定向验证（2026-11-22；合成 transport）

- **命令：** `cd server && go test -count=1 ./internal/model -run '^(TestCompleteStopsReadingProviderStreamOnCancellation|TestCompleteTimeoutAndResponseBounds|TestProviderRateLimitCarriesBoundedRetryAfter|TestParseProviderRetryAfter)$'`
- **结果：** 4 项通过，1.525 秒。测试覆盖 context deadline 错误分类/响应限制、流读取在取消后停止、明确 429 携带 bounded `Retry-After` 及秒数/HTTP 日期解析边界；超时 fixture 是 10 ms 的本地合成 deadline。
- **边界：** 此组不调用真实 Provider，不等待实际 45 秒网关期限，也不证明真实 Provider 首响应超时、真实断流或 H01 修订重启 E2E；相关状态保持未完成。

### S00 H02 Task 模型空/截断响应分类 2026-11-22

- **实现：** `validateTaskModelResponse` 为可确认的 Task 空输出或截断输出附加有界原因类别。`empty_response` 要求 Provider reported model 非空且符合格式、stop=`stop`、无工具调用、text/reasoning 为空、usage 已知且输入 token 为正、输出 token 为零；`truncated_response` 要求非空合法 reported model、stop=`length`、usage 已知且输入/输出 token 均在边界内并为正。缺失/非法身份、输出或输入用量不一致、零生成的截断均为 `invalid_response`；未知 usage 仍走原 `unknown` 结算。已结算的 invalid Task 响应由恢复门禁阻止再次 reserve/dispatch。
- **跨层边界：** Worker 只将 `CodeUpstreamError` 中精确的 `empty_response` / `truncated_response` 传入恢复摘要；未知或非字符串理由仍归为 `upstream_error`，Provider status 和 client validation 分类优先。Broker 只接受这两个新精确类别作为安全恢复摘要，未知秘密样式理由归一为 `unknown`。没有新增重试；纯路由结构修复仍最多一次、无工具、独立计量。
- **验证命令与结果：** `cd server && go test ./internal/app -run '^(TestModelGatewayRejectsTaskToolCallsOutsideWorkerContract|TestTaskModelGatewayClassifiesOnlyUnambiguousEmptyAndTruncatedResponses)$' -count=1` 通过（0.640 秒）；`cd server && go test ./internal/app -run '^TestCloudDSHToolBroker(ModelRecoveryStoresSafeFailureCategory|ExplainsModelContextLimit|ExplainsUnavailableAttachmentReader|ExplainsInterruptedStream)$' -count=1` 通过（0.950 秒）；`cd server && go test ./internal/worker -run '^TestCloudDSHModelFailureCategoryUsesOnlySafeAllowlistedReason$' -count=1` 通过（0.782 秒）。目标 Go 文件 `gofmt -d` 无输出，`git diff --check` 通过。Gateway 测试覆盖模糊/缺失身份和用量、正向类别、usage 与 provider identity 结算、以及已结算无效响应重放不二次派发。
- **整包 App 回归：** `cd server && go test ./internal/app -count=1` 通过（21.571 秒）。这只覆盖 App 包，不替代 Worker 全包或 PostgreSQL 持久恢复测试。
- **DSH 重试插件评估：** 锁定 `@deepseek-ai/dsh-llm-retry@0.2.2-rc.1` 为 MIT peer dependency，未在 Morde Runtime 注册。插件默认可对空响应、限流、服务端、超时和传输类错误最多重试 5 次，`always` 可无界；策略由 Provider 插件持有，不处理 Morde 的独立调用身份、账本、unknown 或已结算恢复。因此本轮不挂载，避免与 Morde 的有限重试/对账规则叠加。
- **限制：** 完整 App 与上述 Worker 定向合成用例已通过；没有运行 PostgreSQL 持久层或真实 Provider/45 秒超时；没有自动空响应重试的行为因此仍不需要连续空响应重复判断。H02 保持进行中，真实模型、流中断和 H06 入口验收未完成。

### S00 H06 PC 文件同步入口本机验收（2026-11-22；本地合成夹具）

- **基线与实际入口：** 工作树基于 `main`/`origin/main` 的 `e631d4cdd9ec68e1143f93a46f5572a54702862f`，另有本地文档、Runtime 和 Server 改动。启动真实 `morde-pc`（Electron 44.7.0），使用随机 `/tmp` 隔离 profile 和仅监听 `127.0.0.1:65432` 的 synthetic API；从登录页经“设置 → 文件同步”进入实际客户端页面。
- **UI 结果：** 页面显示默认电脑 `Synthetic Default Computer`、运行中、固定目标 `~/workspace/project/<项目名>/`，并提示仅在用户点击同步后更新云端、云端变更不会下载到本机。点击选目录后，macOS 原生 NSOpenPanel 停留在 `/tmp`，无法稳定定位唯一合成夹具目录；按本机验收边界取消选择，未进入项目名/同步范围确认，未调用同步 helper，未发送任何文件内容。
- **自动化与构建：** 在 `clients/desktop/harness/desktop` 执行 `npm run build:test && node --test tests/morde-main-recovery.test.mjs tests/morde-sync.test.mjs`，75/75 通过；执行 `npm run build:portal`（含 Portal `build:pc` 与 workbench build）和 `npm run build` 均通过。Portal 构建有既存 bundle size warning。源代码审查未发现需修的 PC 同步缺口，未修改 PC 文件。
- **清理与结论：** 取消目录选择后停止本轮 Electron 进程组、本地 synthetic API，并删除临时 profile、helper 与夹具；进程复查无本轮残留。UI 验收到同步页和原生选择器，不能记为文件上传/冲突/删除验收通过；这些场景及 PC↔iOS、真实云端目标仍待 H06。未访问共享测试站或上传项目/测试文件。

### H10 工具接纳与最终完成栅栏（2026-11-22；本机隔离 PostgreSQL）

- **实现：** S03 提交 `8d66e8326601ed36682412d0f6ce57406c095ccb`，已 cherry-pick 到主工作树为 `9d3ffac7`。迁移 `00227_task_tool_supersession_fences.sql` 持久化 tool-call admission 与 superseding message IDs；root checkpoint 在 steer 标记 `applied` 的同一事务写入 delivery；工具及 child/Workspace/Task 完成的最终副作用门按 Task 行锁核对 pending 与 applied steer。新 child 保存创建时 root checkpoint baseline；无法证明历史 child baseline 且已有后续 applied steer 时，admission 终态失败关闭，避免错误比较 child-local/root 序号或无界重试。Task 完成候选携带 root Session、Agent instance/代次、授权版本、checkpoint through 和 digest；命中较新 applied steer 时保留 Task running，不创建旧结果事件或 assistant 回执。
- **根因：** 接纳时读取 pending 与副作用最终派发分属不同事务，期间已受理 steer 可变为 applied；只查 pending 会放行旧工具调用。Task completion 同样可能在候选结果生成后看到根 checkpoint 已推进，而旧候选 fence 本身仍有效，因此需要在 Task 行锁下比较候选和较新 applied steer，并返回可恢复的 typed pending 消息快照。
- **PostgreSQL 定向回归：** `go test ./internal/store/postgres -run 'Test(ChildToolAdmissionUsesRootCheckpointBaseline|PostgresAgentLifecycleRequiresVerifiedStopBeforeReplacement|ClaimedMessageMigrationBackfillsConservativeRootCheckpointUpperBound|CommitTaskProgressCompletionFenceRejectsAppliedSteerAfterCandidate|AdmitAgentToolCallLinearizesWithConversationSteer|AppliedSteerSupersedesToolCallsAcrossAdmissionAndDispatch|AgentChildCreateAndCancelFinalGatesRespectSteerOrder|TaskOperationDispatchGateAndRecoveryRespectSteerOrder|MCPHubAndFileFetchFinalDispatchGatesReturnPendingInput|.*Workspace.*Steer|CommitTaskProgressCompletionReturnsLockedPendingInputSnapshot)' -count=1`；`CH_TEST_DATABASE_URL` 指向本机隔离 PostgreSQL 16。结果：限定用例通过，21.285 秒。覆盖 migration backfill、root/child baseline、steer 与 admission/dispatch 的先后顺序、MCP/Hub/file.fetch/Workspace/child create/cancel 终门，以及 applied steer 晚于完成候选时不发布旧结果。
- **App / 编译：** `go test ./internal/app -run 'TestCloudDSHToolBrokerCompletePreservesAppliedSteerOnCheckpointMismatch|AgentChildSession|AgentTool' -count=1` 通过（1.623 秒），确认 Broker checkpoint mismatch 保留 typed pending；`go test ./internal/worker -run '^$'` 通过（仅编译，0.749 秒）；S03 工作树 `git diff --check` 通过。
- **范围：** 这些结果验证服务端/PostgreSQL admission 与最终门禁；旧 Agent 取消/恢复的跨层路径另由上文修订重启 E2E 覆盖。真实 PC/iOS、Provider、站点登录与 60 分钟耐久验收仍未完成；H06 状态不变。

### S00 H04 模型请求停滞提示 2026-11-22

- **改动：** 复用 `task_agent_sessions.activity_progressed_at` 与现有严格 Task/Agent/lease/generation/revision 栅栏。当前 root 或 child Session 的 `model/started` 若超过 `app.ModelCallTimeout` 45 秒仍未进入终态，即使 Runtime heartbeat 新鲜也会触发既有的去重提示；模型终态会清除提示。所有阶段若 `started` 与 Session `running` 状态不一致，快照保持 unknown，既有提示不清除；工具、子 Agent 与 checkpoint 不按旧进展时间单独判停滞。本次没有新增 migration、自动取消或重试。
- **验证：** 使用一次性 `postgres:16.15-bookworm` 容器（只绑定本机回环端口，测试后删除），执行 `cd server && CH_TEST_DATABASE_URL=<本机一次性 PostgreSQL 16 DSN> go test ./internal/store/postgres -run '^(TestPostgresTaskAgentModelCallStallUsesProgressDespiteFreshHeartbeat|TestPostgresTaskAgentStallNoticeWaitsForKnownStaleActivityAndClearsOnce)$' -count=1 -v`，通过（10.944 秒）。新测试八个子用例覆盖：模型期限内不提示、heartbeat 新鲜但 root/child model activity 超期时提示且仅一条、模型已终态不再判超期、child `idle+started` 保持 unknown、新鲜工具 heartbeat 不因旧进展时间误报，以及 root/child `idle+started` 工具快照不会清除既有提示；原有 pending 输入去重、活动恢复清除和 Task 状态不变回归也通过。目标 Go 文件 `gofmt`、`git diff --check` 通过。
- **客户端静态链路核对：** `clients/desktop/harness/desktop/src/morde-main.ts` 加载本地 Portal bundle；`web/portal/src/routes/Assistant.tsx` 订阅 Task SSE，并在 Agent 工作过程中显示 Task snapshot steps。iOS `MordeApp.swift` 将 `task.step` 投影为可见 timeline row，`MIFTaskViews.swift` 渲染该时间线。独立 `clients/desktop/harness/dsh-nanomuse/src/client/TaskDetail.tsx` 使用本机 Rooms ActivityRecord，不消费云端 Task。未运行客户端测试或操作实际客户端；真实 PC/iOS 用户入口呈现该通知仍待验收。
- **限制：** 未调用真实 Provider；45 秒是当前服务端单次请求总期限。工具/子 Agent/checkpoint 的请求级期限、真实慢工具进程、PC/iOS 提示呈现、断线恢复和 60 分钟耐久仍未验收，故 H04 继续进行中。

### S00 H04 工具执行期间活动帧静态审计（修复前） 2026-11-22

- **发现：** `cloud_dsh_session_tree.go` 的帧消费循环在 `tool_call` 分支同步调用 `Tools.Execute`，恢复调用同步执行 `Reconcile`；`readCloudDSHFrames` 虽独立读取 stdout，但写入容量为 1 的帧通道。工具调用未返回前，主循环不能消费并持久化后续 activity/heartbeat，子 Agent 的普通帧也可能占住待处理槽位。当前请求级停滞提示只覆盖 `model/started` 的 45 秒期限；工具、子 Agent 与 checkpoint 仍只有整个 Task 的 ActiveSeconds 及 Task 生命周期取消。
- **处理：** 本轮只读审计，没有改代码或跑测试。现有副作用规则不允许把超时当作“操作未执行”，也不应在没有最新租约/活动证据时自动取消或重派。因此保留未知操作的对账路径，不加固定工具超时；后续若实现监测，应在工具等待期间继续处理经身份/代次/序号验证的 activity 帧，并让失效/超时代次进入 Reconcile，而非重复 Execute。
- **边界：** 以上记录的是补强前缺口；后续通过工具等待期间继续消费活动帧修复了 heartbeat 持久化阻塞。工具/子 Agent 请求级停滞语义、真实慢工具、子 Agent 与 PC/iOS 通知仍未验证，H04 继续进行中。

### S00 H04 工具等待期间活动帧持久化补强 2026-11-22

- **改动：** `runCloudDSH` 在 `Tools.Execute` 和恢复路径 `CloudDSHRecoveryTools.Reconcile` 等待期间，继续从 Runtime frame channel 接收帧，并复用同一 status/activity/heartbeat 校验及持久化逻辑。身份、Task revision、活动转移、当前活动与单调序号验证保持不变。其他业务帧按 FIFO 暂存；暂存达到 16 MiB 阈值后停止读取并等待工具结果，使用既有 channel/pipe 背压，结果返回后再按序消费；读取/解码/活动持久化错误也会保留给主循环处理。没有增加工具超时、自动取消或重试。
- **验证：** `cd server && go test -race ./internal/worker -run '^TestCloudDSHExecutorPersistsHeartbeatsWhileToolExecutionIsPending$' -count=1 -v -timeout=3m` 通过（0.40 秒）；恢复路径 `go test -race ./internal/worker -run '^TestCloudDSHExecutorReconcilesEveryPinnedToolCallBeforeSettling$' -count=1 -v -timeout=3m` 通过（0.36 秒）；`go test ./internal/worker -count=1 -timeout=5m` 全量通过（57.295 秒）。两条合成 worker 回归分别阻塞普通 `Tools.Execute` 与 pinned checkpoint 的 `Reconcile`，断言至少两次 heartbeat 在释放前落库；普通路径还排入 Runtime failure 帧并验证工具结果后再按序处理。Runtime `npm test`（包含 compaction build 与全部 `test/*.test.mjs`）通过，182/182，74.823 秒；其中 `emits heartbeats while an IPC tool call is pending` 通过（15.205 秒）。`node --check runtime/morde-cloud-runtime/test/runtime.test.mjs`、`gofmt` 与 `git diff --check` 通过。
- **范围与限制：** 服务端 worker 侧缓解了“工具调用同步等待导致 heartbeat 无法落库”的缺口；普通工具与 checkpoint 恢复对账都由合成 Runtime/假 Broker 覆盖，没有使用真实 Host 工具或故障中的远端副作用。未操作实际 `morde-pc`/iOS，未使用真实 Provider；工具/子 Agent/checkpoint 请求级期限、未知副作用安全停止、断线恢复和 60 分钟耐久仍待验收。H04 保持进行中。

### S00 H04 操作对账与跨包 race 复验 2026-11-23

- **恢复语义审计：** 追踪 `CloudDSHRecoveryTools`、`CloudDSHToolBroker.Reconcile`、`RuntimeToolExecutor.ReconcileOperation`、`observeScheduledField` 与 `RuntimeOperationRunner.Execute`。当前实现只在原 Runtime lease fence 的精确查询得到 `AgentToolNotFound` 时，才以相同 operation ID 重 arm；其它错误或 fence 不匹配均保留 unknown。Runtime Manager 在启动 handler 前持久记录 accepted/running；相同实例中的活跃操作查询得到既有记录，同 ID 重复提交返回原记录而不重复执行。Runtime 存储损坏/故障或服务未就绪会失败关闭，不作为 NotFound。未发现需改 app 生产逻辑的缺陷。
- **新增回归：** `TestRuntimeToolExecutorReconcilesActiveDispatchAfterTaskLeaseReclaim` 使用进程内 Runtime Manager 和阻塞 handler：旧 dispatch 处于 running 时回收 Task lease，恢复仍按原 Runtime lease 查询并取得旧结果；handler 调用次数为 1，恢复没有 POST 第二次 dispatch。现有相邻用例继续覆盖精确原 lease 查询和仅在显式 NotFound 后同 ID retry。
- **Account Runtime 握手复核：** 当前 Go 校验的 ready frame 需要与 Node `account-runtime.mjs` 的 producer 对照的字段一致；两端的 `runtime_start` / `runtime_ready` 字段和 `0.2.0-rc.2` engine version 匹配。旧快照 `fee63a35` 的 race 握手失败未在当前主线重现，但旧日志没有原始 stdout/stderr，不能据此证明旧失败的具体根因。
- **验证：** `cd server && go test ./internal/app -run '^(TestRuntimeToolExecutorReconcilesActiveDispatchAfterTaskLeaseReclaim|TestRuntimeToolExecutorReturnsNotFoundOnlyAfterExactOriginalLeaseQuery|TestRuntimeToolExecutorRetriesSameIDOnlyAfterExplicitNotFound)$' -count=1` 通过（1.972 秒）；`cd server && go test -race -count=1 ./...` 全部 Go 包通过，`internal/app` 42.532 秒、`internal/worker` 65.795 秒；本轮前述工具执行/恢复 heartbeat 定向 race 用例、worker 全量与 Runtime 182/182 也通过。源码格式检查和 `git diff --check` 通过。
- **仍待验范围：** 未操作远端测试站、真实 Host 工具进程或真实 Provider；真实 Provider 验证暂缓，因为项目会话约定要求聊天明文出现的凭据先按已暴露处理、撤销并轮换，新凭据只从本机环境变量/密钥存储读取。工具/子 Agent/checkpoint 的请求级停滞策略、PC/iOS 实际入口、60 分钟耐久及旧握手失败的原始现场仍未验证。H04、H00 保持进行中，当前工作区改动未提交/推送。

### S00 H04 等待审批与活动帧边界审计 2026-11-23

- **核对：** Runtime `runActivity` 只在调用前发 `started`，并在返回时发 `completed`、`failed` 或 `cancelled`；协议、Account Runtime、Worker 与 PostgreSQL 均接受 `waiting` 状态，但当前没有生产者。审批路径由 `CloudDSHToolBroker` 先持久化 Task `waiting_user` 和待审批请求，再返回 `AgentToolNeedsUser`；Worker 收到该结果后以 `ErrCloudDSHWaitingForUser` 结束当前执行。它不是 Runtime 继续运行且等待用户的活动，因此不能通过新增通用 `waiting` 帧来代表审批。
- **超时边界：** WorkerIPC 的 checkpoint 30 秒及 tool/child 6 分钟 timeout 只界定 Runtime 等待 IPC 响应的时间，不代表底层操作已停止或可安全重放。服务端仍按未知副作用对账规则处理；本轮未增加自动取消、重试或非模型活动时长阈值。
- **验证：** `cd server && go test ./internal/app -run '^TestCloudDSHToolBrokerSensitiveApprovalResumesExactCallOnce$' -count=1` 通过（1.774 秒）；`cd server && go test ./internal/worker -run '^TestCloudDSHExecutorStopsCleanlyAfterDurableUserWait$' -count=1` 通过（1.422 秒）。另静态核对 `runtime/morde-cloud-runtime/src/engine.mjs` 的 `runActivity`、`server/internal/app/cloud_dsh_tool_broker.go` 的待审批持久化，以及 `server/internal/worker/cloud_dsh_session_tree.go` 的 `AgentToolNeedsUser` 停止路径；未修改生产代码。
- **限制：** 这次审计澄清了审批和运行活动的既有状态边界，不解决健康 heartbeat 下长时间工具/子 Agent 请求的服务端提示策略，也未运行真实工具、PC/iOS 入口、Provider 或耐久场景；H04 保持进行中。

### S00 H04 Runtime 等待态与客户端投影 2026-11-23

- **Runtime：** `WorkerIPC` 在 checkpoint 写入/读取、工具调用、child 创建和结算请求已写出且仍等待匹配响应时触发一次 `waiting`；Runtime 恢复路径也覆盖 checkpoint page、未完成工具 reconciliation、精确 step retry 与 child 创建/读取/结算。请求仍保持 pending；等待活动遥测写失败不会撤销 IPC，匹配到的工具回执仍交给下一轮模型，不重放副作用。Activity 终态和 `Task.waiting_user` 审批保持独立。模型流仍使用既有 `model/started` 与 45 秒停滞提示。
- **可信投影与客户端：** Task Agent 快照仅在当前 Task revision、Agent generation 和有效租约 fence 下同时返回可选 `activity_phase`/`activity_state`；未知或不成对值省略，不返回 activity ID。PC Assistant 在 `MAIN`/`SUBAGENT` 组中显示当前 phase/state；iOS Task 详情及 `agent_activity` 时间线显示本地化状态，未知枚举回退为“状态未知”，审批仍由 `waiting_user` 独立呈现。
- **验证：** `cd runtime/morde-cloud-runtime && npm test` 通过 205/205（74.938 秒，含 DSH compaction 构建）；focused Runtime 26/26；`cd server && go test ./internal/api -run '^TestTaskResponseProjectsOnlyValidAgentActivityPair$' -count=1` 通过；使用一次性 loopback PostgreSQL 16 执行 `CH_TEST_DATABASE_URL=<本机一次性 DSN> go test ./internal/store/postgres -run '^TestPostgresTaskAgentActivity' -count=1` 通过（5.199 秒）；`go test -race ./internal/worker -run '^TestCloudDSHExecutorPersistsHeartbeatsWhileToolExecutionIsPending$' -count=1` 通过（2.274 秒）。PC Assistant 213 项和 Portal typecheck 通过，`pnpm run build:pc` 通过（504 modules；既有大 chunk warning）。iOS `MordeTaskEventIsolationTests/testAgentActivityGroupsStepsBySessionAndDelegationOrder` 与 `MIFTaskViewsTests/testAgentActivitySeparatesToolWaitFromApprovalAndPreservesUnknownEnums` 各 1/1 通过，`.xcstrings` JSON 和 `git diff --check` 通过。OpenAPI generator 输出确认两个字段均是可选枚举；未覆写整个现有 `schema.d.ts`，因为同一生成结果还包含无关的 client-login 409 描述漂移。
- **实际 PC 尝试与限制：** 首次尝试复制 Portal bundle 并使用隔离 bundle ID，被 macOS 拒绝启动（`sandbox_extension_issue_file_to_process ... Operation not permitted`）；未触碰当时已运行的默认 profile。随后改用仓库 Electron 的 `MORDE_TEST_USER_DATA` 隔离入口，在本地 loopback 合成服务下实际启动 `morde-pc`。`/api/tasks/{id}` 与 React Task 对象一致包含主 Agent `running/model/started`、子 Agent `running/tool/waiting`（ID 已省略）；实际 DOM 显示 `MAIN → 模型：正在响应` 与 `SUBAGENT 01 → 工具：等待结果`，任务仍显示“执行中”且无审批标签。AX 快照先于异步活动文字，只显示分组标题；随后 DOM 核对确认文本已出现。
- **PC 夹具结果与清理：** `go test ./internal/store/postgres -run '^TestConversationBrowserAcceptance$' -count=1 -v -timeout=5m` 的本地夹具完成请求返回 HTTP 409，测试最终失败并报告 `browser messages=1 replies=0`。因此只证明当前仓库 Electron 对合成 Task 活动态的实际渲染，不证明浏览器任务响应、真实模型/Host 或端到端闭环。隔离 Electron 进程已退出，DevTools 端口 9230 关闭，临时 profile、夹具目录、Go 缓存和 Portal bundle 已删除，临时容器已自动移除；默认 Electron PID 63655 保持运行且未触碰。未访问远端、读取凭据或发送文件。
- **范围结论：** 本轮没有增加工具/子 Agent/checkpoint 请求级超时、取消或重试。真实 Host、Provider、iOS Task 实际入口与断线恢复、以及同一 Task 60 分钟耐久仍未验证；真实 Provider 验收等用户完成密钥轮换并在本机配置后继续。H04 保持进行中。

### S00 H04 IPC 请求超时的持久对账 2026-11-23

- **Runtime 协议：** 复用 WorkerIPC 已有的 checkpoint 30 秒、tool/child 6 分钟 deadline。期限到达时先发送 `agent_request_timeout`，再发当前活动的终态失败；该 telemetry 为 best-effort，不改 IPC 原结果。五类请求分别是 `tool_call`、`child_create`、`child_settle`、`checkpoint_write`、`checkpoint_read`，只携带现有 Task/Session/Revision fence、单调 observation sequence、phase、kind、activity ID 和 SHA-256 request digest，不带工具名或原始参数。没有新增期限、自动取消或副作用重试。
- **Worker 对账：** Worker 只接受匹配当前 session/revision、活动 phase、已登记请求 kind/activity ID/digest 的 timeout frame；执行/恢复等待期间仍继续消费 status/activity/heartbeat。已知结果须先完成既有 operation ledger / checkpoint / child durable 验证，再按完全相同的请求身份 Resolve。恢复时工具调用仍走既有 `Reconcile`；已提交 checkpoint 只有在完整 pinned history 恢复并验过页 digest 后才可解决对应 write；已经 terminal 的 child 只有在其持久 checkpoint/status/summary 与请求 digest 相同时才可解决。settlement 响应后的同一 child settlement `waiting` telemetry 允许晚到处理，其他已结算 Session 观测仍失败关闭。
- **持久层：** 新迁移 `00228_task_agent_request_reconciliation.sql` 增加 request reconciliation 表和 notice kind。记录按 Task/session/revision/kind/activity ID/digest 幂等；写入与解除分别重新检查当前 lease/generation/authorization、Task revision 与 Session ancestry。未解决行跨 heartbeat、idle、普通终态和新 generation 保留；相同 revision 下每条 pending 用户消息最多一条请求对账 notice。普通进展不会清除此 notice；消息离开 pending 可清 notice，但不会伪造 request 已 resolved。多个请求时，必须全数精确解决才清除待对账通知。
- **验证：** `cd runtime/morde-cloud-runtime && npm test` 全套通过，212/212（72.405 秒），包括五种 timeout digest、先 timeout telemetry 后失败活动、迟到回执和等待遥测失败仍保留 IPC 结果。最终 `cd server && go test ./internal/worker -count=1` 全包通过（56.674 秒）；新增严格 timeout frame 解码、timeout 持久化/精确 Resolve、settled child 恢复 Worker 回归通过；changed-path `go test -race ./internal/worker -run '^(TestCloudDSHRequestTimeout.*|TestCloudDSHExecutorPersistsHeartbeatsWhileToolExecutionIsPending|TestCloudDSHExecutorRecoversChildSessionAfterRuntimeRestartWithoutReplayingTool|TestCloudDSHPersonalRecoveryAllowsSettledChildWithWriteReceipt)$' -count=1 -timeout=3m` 通过（4.086 秒）。settled child 恢复压力用例 `go test ./internal/worker -run '^TestCloudDSHExecutorRecoversChildSessionAfterRuntimeRestartWithoutReplayingTool$' -count=8 -v` 8/8 通过；最终 worker timeout/settled-child、Task API projection 定向用例通过。存储切片 agent 执行 `go build ./internal/store/postgres`、`go test ./internal/app -run '^$'` 及 `go test ./internal/store/postgres -run '^TestPostgresTaskAgentRequestReconciliation' -count=1 -timeout=3m` 均通过；4 个 PostgreSQL 集成测试覆盖 notice 去重、heartbeat/idle/代次保留、部分/完整 Resolve、错误 digest/fence inert、timeout 先于用户消息时补建 notice 及消息离开 pending 不改变 unresolved row。`gofmt` 与最终 `git diff --check` 通过。
- **验收边界：** 实际 `morde-pc` 已在隔离 profile 和 loopback 合成服务上显示 MAIN/child 活动；完整浏览器夹具仍因完成回执 HTTP 409 失败，消息没有收到回复。此处没有真实慢 Host 工具、真实 Provider、iOS 实际 Task 恢复或 60 分钟 endurance 证据。用户已要求轮换聊天中曾出现的 DeepSeek 凭据并仅在本机配置后再继续真实模型验收；本轮未使用该凭据、未访问远端测试站或传输项目文件。H04 保持进行中，当前工作区改动未提交或推送。

### S00 H04 iOS Task 活动页面入口尝试 2026-11-23

- **目的：** 在新建的一次性 iPhone 18 Pro / iOS 27.2 模拟器中，用独立本地 fixture 从 iOS Tasks 列表打开 Task 详情，观察 MAIN 模型活动与 SUBAGENT 工具等待是否显示，并确认工具等待不是审批。
- **结果：** `xcodebuild test -project clients/nanoMuse/android/src/ios/Morde.xcodeproj -scheme Morde -destination platform=iOS Simulator,id=18EEDF0C-C8C9-404A-B6C2-6F1B204ADB7C -derivedDataPath /tmp/MordeH04AgentActivityDerived -resultBundlePath /tmp/MordeH04AgentActivity.xcresult -only-testing:MordeUITests/IOS03SimulatorAcceptanceUITests/testMordeTaskDetailShowsCurrentMainAndSubagentActivitySeparateFromApproval -parallel-testing-enabled NO CODE_SIGNING_ALLOWED=NO` 首次编译通过，UI case 在 `launchLocalChat` 登录阶段失败；XCTest 截图与层级显示登录页收到 `请求失败：未能完成操作。（NSURLErrorDomain 错误 -3003。）`，提交按钮 disabled，未进入 Tasks 页面，新增页面断言没有执行。失败结果包位于 `/tmp/MordeH04AgentActivity.xcresult`，失败附件位于 `/tmp/MordeH04AgentActivityAttachments`。
- **代码与清理：** 曾临时增加专用 Task activity fixture 和 UI case；因测试被登录网络夹具阻断、未验证目标页面，随后只移除这两项临时改动，保留原有 iOS 视图和单元测试改动。一次性模拟器 `18EEDF0C-C8C9-404A-B6C2-6F1B204ADB7C` 已关机并删除；已启动的 `Morde H06 AuthDiag` 模拟器完全未触碰。没有使用凭据、访问远端或发送文件。
- **限制：** 这不是目标 Task 页面的通过证据；iOS 实际 Task 入口与断线恢复仍待在可工作的本地认证夹具下验收。已有 `MordeTaskEventIsolationTests/testAgentActivityGroupsStepsBySessionAndDelegationOrder` 和 `MIFTaskViewsTests/testAgentActivitySeparatesToolWaitFromApprovalAndPreservesUnknownEnums` 各 1/1 通过，但只证明模型/展示逻辑，不替代实际页面验收。H04/H06 保持未完成。

### S00 H04 iOS Task activity fixture 与认证控制用例 2026-11-23

- **改动：** `MordeApp.swift` 增加隔离启动参数 `-morde.localTaskAgentActivityFixture`，只为 `q7654321` 返回 running Task，含 MAIN 与 SUBAGENT 及各自关联步骤；既有 Task fixture 不变。`IOS03SimulatorAcceptanceUITests.swift` 新增 `testMordeTaskDetailShowsMainAndSubagentActivitySeparateFromApproval`，断言 MAIN 模型活动、SUBAGENT 工具等待、步骤分组以及无审批卡。两文件可编译；没有改认证代码或 UI 文案。
- **目标用例：** `xcodebuild test -quiet -project clients/nanoMuse/android/src/ios/Morde.xcodeproj -scheme Morde -destination 'platform=iOS Simulator,id=4C714F96-1D74-4339-B65E-9DE886C1FDB5' -derivedDataPath /tmp/MordeH06TaskActivityUITestDerived-20261123 -resultBundlePath /tmp/MordeH06TaskActivityUITest-20261123.xcresult -only-testing:MordeUITests/IOS03SimulatorAcceptanceUITests/testMordeTaskDetailShowsMainAndSubagentActivitySeparateFromApproval -parallel-testing-enabled NO CODE_SIGNING_ALLOWED=NO` 编译通过，但 UI case 0/1、exit 65：`launchLocalChat` 登录提示 `NSURLErrorDomain -3003`，submit disabled，没有进入 Tasks 页面。去掉 `-AppleLanguages` 参数后同一 selector 仍 0/1，结果包 `/tmp/MordeH06TaskActivityUITest-rerun-20261123.xcresult`。
- **控制用例：** 在同型号和系统的另一 disposable simulator 上，只运行既有 `testMordeTaskDetailShowsRealStepsWithoutBudget`。结果同样 0/1、exit 65，停在同一登录入口；结果包 `/tmp/MordeH06TaskActivityControl-20261123.xcresult`。这说明新 Task fixture 参数不是复现该登录失败的必要条件；既有成功结果来自不同日期/工作区，不能作为本次运行通过证据。失败附件没有记录 URL/host，不能进一步判定是 URLProtocol、URLSession 还是模拟器网络原因。
- **清理与边界：** 两台 disposable simulator、DerivedData 和导出附件目录已删除；只保留上述两个 xcresult。已启动的 `Morde H06 AuthDiag` UDID `E1C86EF7-3EB6-4348-9233-7C197A7E3490` 未触碰。`git diff --check` 通过。目标 Task 页面断言未执行，本节不算 UI 通过；H04/H06 仍待在可工作的本地认证入口下验收。

### S00 H04 iOS Task activity 签名验收 2026-11-23

- **诊断修正：** iOS SDK 将 `-3003` 定义为 `NSURLErrorCannotWriteToFile`；项目 `MordeKeychain.set` 在 `SecItemAdd` 失败时抛出 `URLError(.cannotWriteToFile)`。Debug app 使用 `Morde.entitlements` 的 Keychain access group，早期 UI 命令用了 `CODE_SIGNING_ALLOWED=NO`。启用签名后的运行成功通过本地认证并进入 Tasks；证据支持测试签名参数是早期登录失败的条件。早期日志未保留 `SecItemAdd` 原始状态，因此不对具体错误码作推断。
- **首次签名运行发现：** 新测试最初以错误的 task status selector 及不存在于 Task dynamics 结构中的通用 group ID 查询；XCTest hierarchy 还显示外层 `.accessibilityIdentifier("morde.taskDynamics.process")` 被传播给后代，覆盖了状态、Agent header 与 step 自身 ID。修正视图为 `.accessibilityElement(children: .contain)`，并让每个 Agent 的 header/step 有显式分组；测试使用 `morde.taskDynamics.status`、Agent 与 work item IDs，任务状态按真实本地化文本断言。
- **通过结果：** 以下带签名 UI 复验通过：

  ```text
  xcodebuild test -quiet -project clients/nanoMuse/android/src/ios/Morde.xcodeproj -scheme Morde \\
    -destination 'platform=iOS Simulator,id=C3BC41BD-63D3-4BD6-9F8B-08035654B621' \\
    -derivedDataPath /tmp/MordeH06TaskActivitySignedDerived-20261123 \\
    -resultBundlePath /tmp/MordeH06TaskActivitySigned-rerun3-20261123.xcresult \\
    -only-testing:MordeUITests/IOS03SimulatorAcceptanceUITests/testMordeTaskDetailShowsMainAndSubagentActivitySeparateFromApproval \\
    -parallel-testing-enabled NO CODE_SIGNING_ALLOWED=YES
  # 1/1 passed，22.424 秒；iPhone 18 Pro / iOS 27.2
  ```

- **验收范围：** 从 iOS Tasks 列表打开本地 fixture 的 running Task，确认 MAIN 的模型活动与 SUBAGENT 01 的工具等待分开展示、各自步骤保留在对应组内、Task 状态仍为执行中，且不存在审批卡或审批标签。该用例通过不代表真实服务端 Task、真实 Provider/Host 或 PC↔iOS 同会话已验收。结果包留在 `/tmp/MordeH06TaskActivitySigned-rerun3-20261123.xcresult`；DerivedData 与一次性 `C3BC41BD-63D3-4BD6-9F8B-08035654B621` simulator 已清理，AuthDiag simulator 未触碰。H04/H06 保持未完成。

### S00 H10 applied-steer 后旧 stream fence 回归 2026-11-23

- **时序：** PostgreSQL 集成回归先追加 streaming delta 并保存同 Task steer，再通过两次 `SaveAgentCheckpoint` 分别覆盖 enqueue 与精确 claim。断言 steer 为 `applied`，Task 与 delivery checkpoint 均到序号 3 后，向旧 stream fence 提交迟到 delta。agent 的首个 `go test` 未传 `CH_TEST_DATABASE_URL`；依 `server/AGENTS.md` 约定该命令会跳过数据库 fixture，因此不算验证。为避免误记，随后显式连接一次性 PostgreSQL 重跑。
- **首次真实失败与根因：** 在显式 loopback PostgreSQL 下，旧 delta 被拒绝，但 `task_assistant_message_snapshots.status` 仍为 `streaming`，conversation message 也未转为 `interrupted`。根因是 `AppendCloudDSHTextDelta` 在比较 `CheckpointThrough` 时先返回，没执行 pending-steer 分支的快照中断逻辑。
- **修复：** checkpoint 不一致时，仅查询与当前 Task/owner/initiator、Agent instance/generation、授权版本及 root session 精确绑定、已 `applied` 且 `claimed_checkpoint_through_seq` 大于旧 model fence 的 `steer`。命中后复用 `interruptAssistantMessageSnapshot`，按迟到 delta 的 `turn_id` 精确保留并中断对应 snapshot/message，再正常拒绝旧 delta；不是该 steer 的 checkpoint 不匹配仍返回未授权错误，不触碰其他 turn。
- **通过结果：** `CH_TEST_DATABASE_URL='postgres://postgres@127.0.0.1:55436/postgres?sslmode=disable' go test ./internal/store/postgres -run '^TestCloudDSHStream' -count=1 -v -timeout=5m` 在 PostgreSQL 16.15 一次性容器上通过，11 个顶层用例全部通过，包用时 15.697 秒；新组合回归约 0.89 秒。用例另把当前 snapshot 换成不同 turn 后重放旧 delta，确认另一 turn 仍为 `streaming`。整组覆盖旧 checkpoint、pending steer、修订/取消、Host 权限与并发消息/结算/撤权相关 stream 保护。旧 delta 未追加，原 snapshot 和 conversation message 保留原 partial text 并为 `interrupted`。`gofmt` 与 `git diff --check` 通过。容器仅绑 loopback、无持久卷，测试后已停止并删除。本项不替代 H10 的真实模型、PC/iOS、多任务并行与耐久验收。

### S00 H04 PC 回执断言修正与 IPC 遥测非阻塞回归 2026-11-23

- **PC 409 根因与修正：** 隔离复现中 `POST /__morde_fixture/advance/search/complete` 返回 204，Task 已完成且有 `task.result` 事件；409 来自 `/verify/search` 把助手整条消息要求为裸搜索结果。生产结果发布有意添加“结果摘要”标题及执行/验收状态回执，Task source 的 Task ID、用户消息、修订、事件序号和原始来源内容均正确。已将 search 与 merge 的 fixture 断言改为在完整回执中查找精确摘要片段，同时保留来源身份、顺序和数量校验；没有更改生产结果发布逻辑。
- **IPC 遥测阻塞修正：** `WorkerIPC` 不再等待 `onWaiting` 遥测 Promise 才消费匹配响应；`DurableSession.runActivity` 在操作已返回后将 `completed`/失败终态观察按原 observation sequence 队列写出，不等待终态帧写完。`started` 仍在动作派发前 await；终态帧实际写入错误仍触发 IPC fail-closed。增加永不完成的 waiting 遥测、阻塞/失败的终态遥测及匹配回执测试。
- **自动化回归：** `cd runtime/morde-cloud-runtime && npm test` 通过，220/220（74.019 秒，含 compaction 构建）；focused IPC/活动遥测组 20/20。`git diff --check` 与修改文件 `gofmt -d` 通过。
- **实际 PC search 验收：** `MORDE_BROWSER_ACCEPTANCE=1 MORDE_BROWSER_ACTIVITY=1 MORDE_BROWSER_ACTIVITY_SCENARIOS=search go test ./internal/store/postgres -run '^TestConversationBrowserAcceptance$' -count=1 -v -timeout=5m` 通过（测试 55.78 秒、包 57.494 秒）。隔离 Electron PC 的 start/progress/complete 均返回 204，verify 首次返回 200 `{"scenario":"search","status":"verified"}`；run 为 completed、无 failure、result event sequence 为 5。
- **实际 PC merge 验收：** 同命令将 activity 场景设为 `merge` 后通过（测试 111.73 秒、包 113.427 秒）；两条固定 Task 的 start/progress/complete 均返回 204，两次 complete 间隔 21ms，verify 首次返回 200 `{"scenario":"merge","status":"verified"}`；两个 run 均 completed、无 failure、事件序号为 5。测试用户首次登录有一次因手输遗漏字符产生 401，使用日志中的正确 synthetic 用户名后登录 200 并通过。
- **实际 PC separate 验收：** 结果批次聚合窗口为 2 秒；第一次 A/B complete 相隔 1001ms，仍在同一结果批次窗口内，verify 409 符合合并语义（不是产品缺陷）。修正等待间隔后，A complete 返回 204，2604ms 后 B complete 返回 204；等待 2.2 秒后单次 verify 返回 200 `{"scenario":"separate","status":"verified"}`。Go 测试 59.74 秒、包 61.486 秒通过；两个 run 均 completed、无 failure、事件序号为 5。
- **隔离与限制：** 三次验收均使用 loopback 合成服务、独立 Electron profile 和临时 PostgreSQL；相关进程、DevTools 端口、profile 与数据库目录均清理。默认 Electron PID 63655/profile 和 `Morde H06 AuthDiag` simulator 未触碰。stream、reconnect、failed、approval 场景及完整默认 suite 尚未复验，本轮没有调用 Provider、远端测试站或 Host 工具。若 IPC 输出通道永久背压，后续 checkpoint/观察帧仍会按序等待；这次只保证匹配结果不被 waiting/terminal 遥测 await 丢住，不表示结果已在通道恢复前持久化，后续恢复仍依赖 durable 对账。真实模型验收等待用户完成密钥轮换后仅在本机配置；H04/H06 仍未完成，改动未提交/推送。

- **stream/reconnect/failed/approval 补验尝试：** 两次 Go test 均显式连接各自新建的 loopback PostgreSQL，没有静默 skip，但都因本地验收驱动顺序错误而未触达目标场景。首轮仅完成 PC 登录，四个 Task 均为 `awaiting_message`，没有发送消息或写 stop file，夹具 180.75 秒超时；次轮驱动脚本早于 PC Assistant 页就绪写入 stop file，Go 以 `browser messages=0 replies=0` 失败（81.72 秒）。两次均未创建 iOS SSE watcher、未推进 Task，也没有产品行为结论。完整日志与 attempt JSON 分别在 `/tmp/morde-h04-streamfail-evidence.hs6lp8/`、`/tmp/morde-h04-streamfail2-evidence.o17c6y/`；临时 PostgreSQL、Electron、DevTools 与 profile 已清理，默认 PID 63655/profile 和 H06 simulator 未触碰。四个场景及完整默认 suite 继续标记未验证。

- **第三次夹具准备尝试：** Go 命令配置 acceptance timeout 5 分钟（Go 外层 6 分钟）；临时 PostgreSQL 与当前工作树 Electron 均成功启动。PC 登录后实际 Portal target 为本地 `/assistant`，`textarea#assistant-content` 已启用、`.assistant-send` 存在且主会话 ID 与 Go fixture 一致，主会话任务 API 返回 200；页面仍显示“工具连接暂不可用”。但 300.76 秒时测试报 `browser fixture timed out`，四个 run 均为 `awaiting_message`、没有 objective/fixture POST、没有 SSE 或 stop-file。此轮证明页面 readiness 已达到，未证明任何 Task 行为；旧 5 分钟窗口主要耗在 app/build 启动前置。脱敏证据 `/tmp/morde-h04-controlled.QXwJ2Y/`（`preparation-status.json`、`pc-readiness.json`、`go-test.scrubbed.log`、`pg-stop.log`）。进程、数据库和独立 profile 已清理；默认 Electron PID 63655 与 H06 simulator 未触碰。下一轮先完成 Portal/Electron 构建并启动登录页，再启动 Go fixture，以扩大留给场景执行的有效时间。

- **第四次受控 PC 验收（2026-11-23；通过）：** 计时外 `npm run build:portal` 与 `npm run build` 均退出 0；随后启动当前仓库 `morde-pc`、全新 profile 和 loopback 合成 PostgreSQL。`MORDE_BROWSER_ACCEPTANCE=1 MORDE_BROWSER_ACTIVITY=1 MORDE_BROWSER_ACTIVITY_SCENARIOS=failed,approval,stream MORDE_BROWSER_ACCEPTANCE_TIMEOUT=10m go test ./internal/store/postgres -run '^TestConversationBrowserAcceptance$' -count=1 -v -timeout=12m` 通过，测试体 607.06 秒，包 608.725 秒，exit 0。登录进入本地 `/assistant`，主会话 ID 与 fixture 一致；四条固定 objective 都先由实际 PC 输入后变为 `claimed` 且有 Task ID，再按 start/progress 和对应终态推进。failed、approval、stream、reconnect 四项 verify 均 HTTP 200；最终 Task 状态分别为 failed、waiting_user、completed、completed。stream Task 的 browser 与临时 iOS Bearer SSE 在 stream phase 前均 active；`/disconnect/stream` 返回 204 后，iOS 以 `after=4`/`Last-Event-ID=4`、browser 以 `after=5` 重连，断开前最低 cursor 为 4，reconnect verify 通过。fixture 数据库最终 `user=5, assistant=2`，满足门槛后才 touch stop-file。未设置 `MORDE_BROWSER_CROSS_CLIENT`，iOS SSE bearer 只在本地进程内存使用。
- **清理与限制：** Go 测试停机等待 PC 长连接 SSE；关闭本轮隔离 Electron 后 teardown 完成并 PASS。临时 PostgreSQL 数据库、profile、DevTools listener 和 Go 测试数据均清理；PID 63655 与 H06 simulator 未触碰。脱敏证据保留在 `/tmp/morde-h04-run4.ybmeYO/`（`run-summary.json`、各场景状态/verify、DB 门槛、scrubbed Go log、cleanup status）。这是实际 PC UI 到本地合成 HTTP/API/数据库的 Task 状态验收，不是 DSH 真实模型、真实 Host、iOS 应用页面或 60 分钟耐久结果；H04/H06 仍未完成，改动未提交/推送。

### S00 H05 来源身份 SQL 静态审计 2026-11-22

- **核对：** `server/migrations/00150_conversation_result_aggregation.sql` 给 `conversation_result_sources` 建立复合外键：来源行的 `(batch_message_id, owner_id, conversation_id, actor_id)` 必须对应其批次；`(task_id, owner_id, conversation_id)` 必须对应 Task；`(task_id, owner_id, actor_id)` 必须对应 Task 的 initiator。路由加载先验证 batch owner/actor/conversation 与 route claim 相同，再对比 batch authorization version、source authorization version 和当前 claim version。因此只靠错绑来源行跨入另一批次/Task 的静态候选已由现有数据库约束和版本检查阻止，本轮未改 SQL。
- **锁覆盖：** `conversationTaskResultValidationStateInTx` 使用 `FOR SHARE OF review, task, event`。现有 `TestConversationResultReceiptLocksValidationInputsUntilCommit` 直接验证 Task 与 event 更新被阻塞；尚未直接验证 `task_validation_reviews.validation_state` 更新被阻塞。这是测试覆盖缺口，不是已确认的生产锁缺陷。
- **补充回归与验证：** 扩展 `TestConversationResultReceiptLocksValidationInputsUntilCommit`，证明 `task_validation_reviews.validation_state` 的并发更新在回执事务持有共享锁期间被阻塞，并在回执提交后成功。使用一次性 `postgres:16.15-bookworm`，端口仅绑定 `127.0.0.1:55433`，无持久卷，测试结束后移除容器；`CH_TEST_DATABASE_URL=<本机一次性 PostgreSQL DSN> go test ./internal/store/postgres -run '^TestConversationResultReceiptLocksValidationInputsUntilCommit$' -count=1 -v -timeout=3m` 通过（测试 1.98 秒，包 3.947 秒）。
- **范围：** 静态检查上述迁移、入队/加载/发布 SQL 与既有集成测试，没有产品 SQL/schema 改动。错绑候选由现有复合外键/版本比对阻止。H05 仍因可信执行环境身份、可核查 Artifact 内容和 H06 入口验收未完成。

### S00 H01 长前文截断与授权检索提示断言对齐 2026-11-22（本机隔离 PostgreSQL）

- **复核：** `ConversationRouteModelRequest` 对长历史预览设置 `content_truncated=true`，并使用包含 `morde_current_conversation_history_search` 的授权历史检索指引及不推测省略内容规则。第一次集成运行发现测试仍要求已废弃的 `history_incomplete is true` 提示字样；只更新测试断言匹配当前提示契约，未改生产路由。
- **验证：** 使用临时 `postgres:16.15-bookworm`（仅绑定 `127.0.0.1:55432`，无持久卷，运行后删除）执行 `cd server && CH_TEST_DATABASE_URL=<本机一次性 PostgreSQL 16 DSN> go test ./internal/store/postgres -run '^TestH01Long' -count=1 -v -timeout=3m`，4 项通过，8.645 秒。首跑因旧提示文案断言失败；更新后同组复跑全部通过。
- **边界：** 该组验证 PostgreSQL 路由快照和分类请求，不调用真实 Provider，也不替代 PC/iOS 长历史入口或跨账号授权验收；H01 仍进行中。

### S00 H09 累计 Token 规模合成回归 2026-11-22

- **服务端摘要：** 新增 `server/internal/worker/conversation_route_h09_token_scale_test.go`，以显式的合成估算器循环调用现有增量摘要流程，覆盖累计 4K、8K、100K、200K tokens。每个 compact 请求不超过 3,328-token（4,096 窗口减输出预留）或现行 96 KiB 输入界限；检查摘要首/中/尾锚点、全量来源 proof、原文 fixture 回读及 SHA-256。命令 `cd server && go test ./internal/worker -run '^TestConversationRouteH09SyntheticTokenScaleCompaction$' -count=1 -v` 通过（0.928 秒）；`cd server && go test ./internal/worker -count=1` 全包通过（56.057 秒）。
- **DSH Runtime：** `runtime/morde-cloud-runtime/test/hermes-compaction-runtime.test.mjs` 使用锁定 DSH `estimateMessage`/`estimateToolsTokens` 构造合计恰为 4K/8K/100K/200K 的多条合成消息；Runtime 测试 context 分别为 4,096/8,192/65,536/131,072，逐项断言输入估值和 tools schema 不超过窗口扣除 `max_tokens` 输出预留，且每条消息低于 128 KiB。覆盖摘要来源序号、授权源读取的 tool-call/result 配对、checkpoint 的 1 MiB/page、8 MiB 总恢复字节和 100K event 上限，以及完成态恢复经一次 ledger reconciliation 后不重复写入 source/tool-result 事件。先前恢复驱动没有应答该 reconciliation tool call 而挂起；补入同一已保存结果后复验，不改生产恢复逻辑或放宽预算断言。`node --test --test-concurrency=1 test/hermes-compaction-runtime.test.mjs` 通过 6/6（2.313 秒）；`npm test`（Node 26.13.0，含 build）通过 181/181（59.549 秒）；`node --check test/hermes-compaction-runtime.test.mjs` 和 `git diff --check` 通过。
- **限制：** Runtime 使用 DSH 固定 TokenMeter 估算和本地 fake provider；服务端规模使用显式合成 token 计数与 fixture store。它们验证压缩选择、预算和来源链路，不代表真实 Provider tokenizer/usage、PostgreSQL 原文检索、PC/iOS 实际累计历史或跨账号隔离。H09 仍待真实客户端/模型及耐久验收。

### S07 本轮 P0 集成复验（2026-11-22；部分通过，H06 未完成）

- **基线：** 使用独立、干净的集成工作树 `codex/harness-h06-integration`，commit `fee63a35e2b944673ede57b5768a83e4853b05ac`；测试前后 `git status --short --untracked-files=all` 为空。DSH 锁定版本为 `0.2.2-rc.1`（`runtime/morde-cloud-runtime/package.json` 与 `package-lock.json`）。并核对 `engine.mjs` 实际注册 `SessionStore`、`SessionProjectionRegistry`、`AgentRegistry`、`SystemPrompt`、`ToolRuntime`、native tool executor、`LlmRuntime`、persistence、`AgentLoop`、checkpoint policy、`TokenMeter`、`ToolResultPruner` 和 Morde compaction engine；`dsh-mcp-client` 仅在依赖中，MCP tools 仍经 Morde Broker 注册；本版本未注册 DSH subagent/team/sandbox 插件。主记录工作树另有既存文档及 iOS 测试改动，未纳入该基线或由本轮覆盖；完整插件盘点见 TODO H00。
- **Go 回归：** `go test -count=1 ./...` 用时 330.159 秒；除 worker 外各包通过，worker 有两个 30 秒/3 秒时序用例失败。隔离重跑这两项后 `2/2` 通过（2.524 秒），原始结果仍保留于 `/tmp/s07-go-test-fee63a35.log`、`/tmp/s07-go-worker-repro-fee63a35.log`。`go test -race -count=1 ./...` 的 worker 用时 177.431 秒，记录 54 条失败、56 处 `account Agent Runtime handshake is invalid`，并有 DSH browser/search 链路超时；其余 Go 包通过。race 模式下隔离重跑 `TestCloudDSHExecutorRunsHostlessServerTaskWithoutCompletingIt`（2.265 秒）和 `TestDSHBrowserToolCompletesThroughWorkerAndRecordsOperationAndStep`（31.949 秒）仍失败，日志 `/tmp/s07-go-race-fee63a35.log`。只读调用链检查显示 `Acquire()` 收到账号 Runtime 首个 stdout frame 后，`cloud_dsh_account_runtime.go` 的严格 ready 校验失败；测试 supervisor 丢弃 stderr，日志也未保留原始 frame，因此具体不匹配字段/启动错误无法证实。Node producer `account-runtime.mjs` 与 Go 的 `runtime_start`/ready 结构从静态检查看相符。浏览器/搜索链路共享 `cloudDSHFixture`，搜索超时显示 0 rounds、0 broker calls，可能是同一启动失败的下游表现，尚未证实。S00 已在总控明确由 S02 拥有 Go/Docker Account Runtime supervisor（`cloud_dsh_account_runtime*.go`、`docker_cloud_dsh_account_runtime*.go`）及 browser/search 集成测试。S02 任务书将 `account-runtime.mjs` 限定为 status/activity/heartbeat 帧职责；若根因要求改 Node startup producer，应先修订 owner/接口范围再改，具体交接见总控。若定位到 S03 Broker/账本问题再做 owner 间接口交接。S07 未改产品代码。
- **隔离 PostgreSQL：** 在本机 `morde-local-postgres` 上运行 Task Agent activity ordering/fencing、heartbeat non-progress、stall notice stale/clear、progress clear 四项，用例内创建并清理临时数据库；`4/4` 通过，7.133 秒。没有 `CH_TEST_DATABASE_URL` 的全包运行跳过其他数据库钩子；此前 S01–S06 在同一 `fee63a35` 集成基线的 10 项 PostgreSQL 回归 `10/10` 通过，详见上方既有记录。
- **DSH Runtime / Portal / PC 自动化：** 本机 Node `v24.22.2`。首次 Node 26 Runtime 全量 `157/158`，唯一失败是 `resumes a completed coordinator checkpoint and returns its saved text without a model call` 在 5 秒内未收到 resume frame；改在 Node 24 全量复验后 `158/158` 通过（39.375 秒），该失败未复现。命令 `PATH=/opt/homebrew/opt/node@24/bin:$PATH npm test`，日志 `/tmp/s07-runtime-node24-fee63a35.log`。Runtime 离线安装缺少缓存 `undici@8.11.2`；为不访问包仓库，临时链接到主工作树 Runtime 的本机 `node_modules`，确认两工作树 `package.json`/`package-lock.json` 哈希相同且 `undici` 为锁定的 `8.11.2` 后运行，结束时移除链接；fee63 测试工作树保持干净。Portal Node 26 和声明支持的 Node 24 全量均为 `792/838`，Node 24 重跑耗时 27.59 秒：46 项断言失败分布在 19 个有失败用例的文件，另有 1 个 suite setup 失败（20/66 个测试文件标失败）。缺少忽略目录 `.local/muse-a00-contract-v1.json` 导致 setup 失败。Node 24 下 `npm run typecheck` 再次通过（exit 0）。测试日志 `/tmp/s07-portal-node24-fee63a35.log`。Desktop `npm test` `288/288`、`typecheck` 通过，日志 `/tmp/s07-desktop-tests-fee63a35.log`。
- **Portal 失败归因（只读）：** 46 个断言失败可归为：18 项找不到“重试”按钮；3 项 `.notice-center` class 期望与实际 error overlay 不符；10 项 PersonalData 测试期待的 `动态/偏好/灵感` 导航项不在 `PortalLayout.personalSections`，尽管 `PersonalData` 有对应 section；3 项需要的恢复链接/按钮被 `FloatingError` 消去或 Toast 模式隐藏；2 项 Connections alert 未找到；其余 10 项为文案、状态或 selector 期望不匹配。共享 `toast.tsx` 的 error 分支不保留 action，但 `use-network-read-notice.ts` 传入 retry action，相关 Toast 单测也固定了当前行为；`FloatingError.tsx` 同样会过滤子控件。以上暴露 route 与共享 UI 契约不一致，但不能仅据此判定产品缺陷；Connections 与其余文案/selector 项仍需各 route owner 单独核对。没有 `Assistant.test.tsx` 失败，因此本轮 Portal 结果未指向 S05 Assistant 改动。后台 Admin route 是否归 S05 不明确，修复前需按实际产品端文件 owner 交接。当前没有修改代码。
- **iOS 本地入口：** `Morde` scheme、iPhone 18 Pro / iOS 27.2、Xcode 27.2；显式选择的七个 loopback fixture UI 用例覆盖顺序发送、失败原位重试、断网重启、受理状态对账、运行中追问/独立消息及 204 后时间线重连，`7/7` 通过、0 跳过。结果包 `/tmp/morde-s07-ios-20261122-morde-fixtures.xcresult`；有既存 UIKit hierarchy runtime warning。`MinisTests/MIFApprovalViewsTests` 的 19 项在 `fee63a35` 未进入 XCTest：build 缺少生成的 `Configs/ProviderCustomization.xcconfig`、`Rclone.xcframework` 和七个 FFmpeg XCFramework；结果包 `/tmp/morde-s07-ios-20261122-approval-tests.xcresult`。只读本地检查发现这些依赖仅在另一份 dirty 主工作树中有现成产物；干净基线的 Provider config 可用空值 `.example` 模板生成，Rclone 源码/模块可关闭代理离线解析，但 FFmpeg `6.1.2` 源码与构建脚本要求的本地 tarball 不存在，脚本会从 ffmpeg.org 下载。为保持 S07 指定远程主机边界及基线纯度，未复制主工作树的产物、未生成/下载依赖。另一次未计划的宽范围命令部分执行 12 项，其中 9 项审批 UI 断言失败、3 项跳过，随后中止；结果包 `/tmp/morde-s07-ios-20261122-morde-ui.xcresult`，不代替七项 fixture 验收或 19 项审批测试。
- **远端及真实客户端（早期检查）：** 首次 S07 检查只对用户指定测试站执行匿名 `curl --head --max-time 15`，HTTP/2 200；未做登录或写入。未找到本机 S07 environment variables，也未找到以文档变量名作为 Keychain service 的条目；按仓库 [S07 秘密管理要求](../Morde_Harness_并发实施/10-各会话开发提示词.md#s07-测试环境变量)，聊天中提供的 DeepSeek key 按已暴露处理且未使用。当时用户指示先保持 H06 待验证，因此未继续配置密钥或凭据，也未连接 Provider、登录管理员或重置数据库密码；当时已运行的 `morde-pc` 服务目标未确认是指定站点，未向现有会话发送消息。真实 PC↔iOS 同会话、Task 期间追问/停止、双账号隔离、超过模型窗口的累计历史及 60 分钟耐久均未执行。
- **PC 短文本真实回复补充：** 使用本机当前工作区构建（本地 Portal bundle + Electron）的 `morde-pc`，临时隔离 profile `/tmp/morde-h04-morde-pc-profile`，启动参数 `--force-renderer-accessibility`，登录用户指定测试站 `https://portal.120.25.178.93.sslip.io`。在新建空旁聊中发送合成文本“这是本机 morde-pc 验收探针。请只回复 PC-REAL-OK。”；页面显示模型 `DeepSeek Flash · deepseek-flash`，并收到实际回复 `PC-REAL-OK`。没有上传或发送项目文件，也没有修改远端数据库。此项只证明当前本地 PC build 对测试服务的一次普通短文本真实回复；不证明 Task/停滞提示、iOS 接续、跨账号隔离、远端服务版本与当前工作树一致或耐久。
- **S07 iOS 同会话真实服务补测（2026-11-22）：** 为仅本轮真实服务探测临时加入 `MordeUITests` opt-in XCTest，并以仅允许指定 HTTPS 主机的断言保护目标；`xcodebuild build-for-testing -project clients/nanoMuse/android/src/ios/Morde.xcodeproj -scheme Morde -destination 'id=E1C86EF7-3EB6-4348-9233-7C197A7E3490' -parallel-testing-enabled NO -derivedDataPath /tmp/morde-h06-ios-derived` 通过。Shell 环境不会自动传入 XCTest：首次试跑跳过；第二次尝试因抽屉搜索字段未获得键盘焦点失败，之后改为通过旁聊行 label 精确选择。最终试跑在 iPhone 18 Pro / iOS 27.2 专用模拟器使用已有账号会话，成功读取 PC 新建的旁聊行 `c66sqvzg` 和回复 `PC-REAL-OK`；该次临时测试的用户提示断言误用了大写 `PC`。只读消息 API 返回该会话 11 条消息，确认其中包含 PC 用户提示、PC 回复、iOS 追问和 iOS 回复；随后运行精确匹配小写 `morde-pc 验收探针` 的只读 UI 回归，`build-for-testing` 通过且单项 `test-without-building` 1/1 通过。探针随后仅发送一次合成 iOS 消息“请只回复 IOS-REAL-OK。”；XCUITest 退出后重新启动实际 App，消息一度显示“发送结果待确认”并带有“重试”；未点击重试。等待约 15 秒后，客户端的恢复核对将同一消息更新为“已发送”，并显示真实回复 `IOS-REAL-OK`。因此指定旁聊的 PC→iOS 历史、双向短文本和一次不重复重试后的自动状态核对通过；不代表 Task/停滞提示、双账号隔离、文件夹同步或耐久验收通过。结果包 `/tmp/morde-h06-ios-remote-20261122-attempt3.xcresult` 和 `/tmp/morde-h06-ios-history-readonly-20261122.xcresult`，消息自动恢复截图 `/tmp/morde-h06-ios-after-reconnect-wait.png`，UI hierarchy `/tmp/morde-h06-attempt3-all/B7EF4FF5-A82D-4DEB-AE3D-DC3FFC56E2F7.txt`。临时 XCTest 与临时 scheme 环境变量已恢复；未更改远端数据库或重试不确定消息。
- **S07 结论：** 自动化证据有通过也有失败。早期真实站点/Provider/跨端/耐久探针因安全凭据不可用而阻塞；后续本机 PC 临时 profile 对用户指定站点登录成功，并收到一次 DeepSeek Flash 合成短文本回复（见“PC 短文本真实回复补充”）；iOS 已读取相同旁聊的 PC 用户提示与回复，发出的合成追问经自动对账后收到回复（见“S07 iOS 同会话真实服务补测”）。Task 与停滞提示、双账号隔离、文件夹同步和耐久仍未验收，H06 保持待验证。

### S00 H06 PC 文件夹同步 UI 安全检查 2026-11-22（未执行同步）

- **检查：** `arc-cua` 列出了一个标题为 `morde-pc` 的 Electron 窗口，但该进程没有暴露可核验的隔离 `user-data-dir`。为避免操作可能属于用户的默认 profile，本轮未向窗口输入、点击或切换账号。
- **边界：** 未打开目录选择器、未触发同步、未上传/外发任何文件。用户明确要求文件仅在本地修改；远端真实同步验收保持待验证。此前本地合成同步测试与页面说明检查见 H06 现有记录。

### S00 H06 PC 项目上传删除来源审计 2026-11-22

- **删除来源：** `runtime/morde-sync` 的 LiveSync 只对共同基线中存在、服务端生成删除动作且当前内容仍匹配基线的路径执行删除；删除前保留恢复副本，内容变动会转为冲突。目录读取/元数据错误会使扫描失败，客户端在建立同步 session 前退出，不能用部分清单代表完整目录。
- **项目上传：** 服务端从目标 `SourceBindingID` 对应且 Host 已确认 `applied` 的 session manifest 生成删除候选，不把合并后的 Workspace manifest 当成本机来源快照。项目上传客户端不能直接提交 `DeletedPaths`。远端独立新增不属于 PC 来源，因此不进入删除集；远端改动已同步路径时计划逻辑报冲突并过滤删除，Host 应用前还检查 pinned 当前状态、哈希及目录非空条件。现有 PostgreSQL `TestWorkspaceProjectUploadUsesInstallationCredentialWithoutSyncthingBinding` 覆盖“初次 PC 空项目、云端新增文件、再次手动空快照后云端文件保留”；`TestProjectUploadBaselineComesFromHostConfirmedSourceNotWorkspaceRevision` 验证基线来源；`TestProjectUploadConflictDoesNotApplyNonconflictingMutations` 验证冲突原子性。
- **补充三方冲突回归：** 新增 `TestWorkspaceProjectUploadPreservesRemotelyModifiedFileWhenLocalSnapshotDeletes`，建立 Host 已确认的 PC 来源基线，再模拟云端独立修改已同步文件并提交本机不含该文件的下一次完整快照；断言计划保留 `delete_changed` 冲突、过滤上传删除，远端 revision 中仍保留修改后的文件。使用一次性 `postgres:16.15-bookworm`，端口仅绑定 `127.0.0.1:55433`、无持久卷，测试后移除；`CH_TEST_DATABASE_URL=<本机一次性 PostgreSQL DSN> go test ./internal/store/postgres -run '^TestWorkspaceProjectUploadPreservesRemotelyModifiedFileWhenLocalSnapshotDeletes$' -count=1 -v -timeout=3m` 通过（测试 1.14 秒，包 3.069 秒）。
- **仍待验范围：** helper 侧已有单边删除、删除并发替换、双方修改保留、远端删除与本地编辑冲突回归；嵌套 `ReadDir` 失败尚未直接注入，且本轮未操作客户端/Host 或发送文件。实际 PC/Host 手动同步仍待 H06。

### S07 H11 真实站点子 Agent 委派探针（2026-11-22；未通过）

- **操作：** 在本机当前工作区启动的 `morde-pc`、隔离 profile `/tmp/morde-h04-morde-pc-profile` 和用户指定测试站的新旁聊 `cxqiwn07` 中，提交纯文本 A/B 分工任务，要求主 Agent 通过两个 `dsh_delegate` 并行执行，只做合成文本处理，不调用文件、终端、网络或云端电脑。
- **结果与证据：** PC 页面显示“AI 运行中断，无法确认本次执行结果。请停止任务后重试。”只读 `GET /api/conversations/cxqiwn07/messages?limit=100` 返回一条用户消息并关联 Task `q86mee2m`；只读 `GET /api/tasks/q86mee2m` 返回 `status=waiting_user`、`waiting_reason=dsh_recovery_unresolved`、`current_revision_started=false`，Agent 快照只有 `role=main,status=unknown`，`child_jobs=[]`，没有结果或 assistant 回执。因此未观察到真实子 Agent、并行重叠或主 Agent 汇总，`MH-AGENT-001` 未通过，H11 不勾选。
- **边界：** 未点击“重试”，避免在上次执行结果未知时重复派发；未改远端数据库，也未上传或发送项目文件。该次不能证明当前测试站服务与本地 `main` 的代码版本一致。

### S00 H11 并行子 Agent 取消隔离回归 2026-11-22

- **改动：** 将既有“两子 Agent 并行、父 Agent 消费两份结果”Runtime 用例改为更强的组合：两个 child model 请求确认同时在途后，由主会话取消子 Agent A；断言只有 A 收到 `model_cancel`，A 等待持久结算为 cancelled，B 保持运行并返回成功结果，父 Agent 读取两份状态与结果后汇总。
- **验证：** `cd runtime/morde-cloud-runtime && npm run build:dsh-compaction && node --test --test-concurrency=1 --test-name-pattern='cancelling one of two concurrent background children' test/runtime.test.mjs` 通过，1/1。随后 `node --test --test-concurrency=1 test/runtime.test.mjs` 全量通过，157/157，55.119 秒。
- **边界：** 这是本地 DSH Runtime 合成 IPC/模型回归；指定测试站的实际 PC 探针此前停在 `dsh_recovery_unresolved`，没有观察到子 Agent，且未重试未知任务。H11 仍未通过真实服务入口验收。

### S00 当前 main 工作区回归 2026-11-22

- **代码基线：** `main` / 刚 fetch 的 `origin/main` 均指向 `a23d7e7572f349211992bdea69c541a31a29de5c`；以下是该基线上的本地未提交改动回归。
- **Go 回归：** `cd server && go test ./internal/app -count=1` 通过（21.728 秒）；`cd server && go test ./internal/worker -count=1` 通过（58.961 秒）。H01 长历史 PostgreSQL 4 项及 H02 确认 429 重试 PostgreSQL 3 个子用例另见本记录对应小节。
- **Runtime 回归：** `cd runtime/morde-cloud-runtime && npm run build:dsh-compaction && node --test --test-concurrency=1 test/runtime.test.mjs` 通过，157/157，55.119 秒；新增/加强的 H11 并行取消隔离场景包含在内。
- **静态检查：** `git diff --check`、所有修改 Go 文件的 `gofmt -d`、`node --check runtime/morde-cloud-runtime/test/runtime.test.mjs` 均通过。
- **未覆盖：** 本轮未重跑整个 PostgreSQL 包（完整包此前达到 10 分钟仓库超时上限并停在迁移初始化）；未调用真实 Provider，也未重试远端 `dsh_recovery_unresolved` Task。未提交/推送这些本地开发改动。

### S00 H01/H04/H09 本地实现与回归（2026-11-23；真实模型验收待轮换凭据）

- **基线：** 工作区位于 `main`，`HEAD` 与 `origin/main` 均为 `e9414668fa6c9e822af6e7f1cb9d4a9de00c3705`；`git ls-remote --heads origin` 仅返回 `main`。本轮代码和文档改动留在本地，未提交或推送。DSH 包及锁文件版本为 `0.2.2-rc.1`，Node `v26.13.0`，Go `1.27.1 darwin/arm64`。
- **H04 改动：** WorkerIPC 与 AccountRuntime 对 Task IPC 的超时/取消、Task 退役边界增加有界迟到回复 tombstone。`tool_result`、checkpoint ack/page、child session/settlement ack 只在 runtime sequence、完整 Task/session fence、请求关联值一致时被消费一次；重复、未知或不匹配回复仍失败关闭。child tombstone 只保留 objective/tool allowlist 摘要，不保留完整正文；可选 settlement `output` 与既有合同一致；迟到图片复用 IPC 的既有解码/大小/媒体验证。本轮进一步把 Coordinator runtime sequence 贯穿 Go/Node 双向协议；checkpoint ack/page 在进程退出窗口与退役后按完整身份、请求 ID、通过序号或页面 payload digest 精确消费一次，Coordinator 重试/重放的 `coordinator_started` 也带 sequence。Coordinator 是零工具执行环境，不存在 Coordinator child tool replies。
- **H01/H09 改动：** 对混合 Unicode 的长消息，来源 fence 依据固定 2,048/1,024 字节预览预算重新验证，避免 rune-safe 边界导致实际预览短于预算后被误拒。Worker 对未知模型容量使用 4,096-token 最小窗口并保留当前消息 ID/字节数/SHA-256；摘要网关在模型计费预留和派发前复核实际容量。当前消息 reader 按授权 Task 会话、message ID、SHA-256 与连续 rune offset 提供最多 8 KiB 的分页片段；200 KiB 原文 PostgreSQL 重建回归纳入下方临时库用例。对已关联的多条补充消息，route context 新增有序 source manifest（消息 ID、sequence、原文字节数、SHA-256）；PostgreSQL 派发 fence 从原始行重新组合并核对每项授权/执行范围、总内容摘要及 2,048/1,024 预览。模型请求不把 root ID 冒充聚合内容 ID，Task 目标保留完整 root 与选中补充；单次聚合输入上限为 32 KiB，超限补充解除关联后单独排队，来源清单只包含实际合并项。聚合内容仍只向分类器提供有界预览，不新增独立多源分页 API。
- **自动化验证：**

  ```text
  cd runtime/morde-cloud-runtime && npm run build:dsh-compaction
  cd runtime/morde-cloud-runtime && node --test --test-concurrency=1 test/runtime.test.mjs
  # 167/167 通过，70.692 秒
  cd server && go test ./internal/worker -count=1
  # 通过，57.375 秒
  cd server && go test ./internal/app -count=1
  # 通过，20.752 秒
  CH_TEST_DATABASE_URL=<本机临时 PostgreSQL DSN，仅绑定 127.0.0.1:55434> \
    go test ./internal/store/postgres -run '^(TestReadCurrentConversationMessageChunkReconstructs200KiBSource|TestH01Long.*|TestConversationRouteSnapshotBoundsCandidateSetsWithoutBlockingRouting)$' -count=1 -timeout=5m
  # TestH01Long 四项、200 KiB 原文读取及候选集回归通过；包用时 9.008 秒
  git diff --check
  git diff --name-only -- '*.go' | xargs gofmt -d
  node --check runtime/morde-cloud-runtime/src/ipc.mjs
  node --check runtime/morde-cloud-runtime/src/account-runtime.mjs
  node --check runtime/morde-cloud-runtime/test/runtime.test.mjs
  # 以上静态检查通过
  ```

  PostgreSQL 使用本机已缓存 `postgres:16.15-bookworm`，临时容器无持久卷且端口仅绑定 loopback；测试完成后已删除。全量 Runtime 用例包括 8 项迟到回复定向断言。App/Worker 全量包括最小窗口长消息预览、混合 Unicode fence 和未知 summary capacity 测试。
- **本轮追加验证（2026-11-23）：** `cd runtime/morde-cloud-runtime && npm test`（含 DSH compaction 构建）通过，192/192，79.408 秒；随后扩展迟到 Coordinator 定向回归，覆盖退出窗口 ack、退役后的 page、错误 page 与重复 page，`node --test --test-concurrency=1 --test-name-pattern='exact late coordinator replies' test/runtime.test.mjs` 通过 1/1。`cd server && go test ./internal/app -count=1` 通过（最终版本 20.864 秒），`cd server && go test ./internal/worker -count=1` 通过（58.612 秒）。临时 PostgreSQL 16 上 `CH_TEST_DATABASE_URL=<仅绑定 127.0.0.1:55434 的临时 DSN> go test ./internal/store/postgres -run '^(TestConversationRouteJoinedMessageSources(FenceAndPreviews|FailClosedAboveLimit)|TestConversationRouteApplyKeepsLongRootAndSelectedSupplementInTaskObjective|TestConversationRouteJoinWaitsOnOriginalRequestWithoutCreatingTask|TestPostgresConversationRouteAggregationUsesWindowAndExplicitMessageSelection|TestH01Long.*)$' -count=1 -timeout=5m` 通过，包用时 12.143 秒。覆盖来源顺序/摘要、预览与派发 fence、授权/范围变化拒绝、32 KiB 超限不建 Task，以及长 root 和所选补充完整进入 Task objective；容器测试后已删除。
- **首次失败及修正：** Runtime 全量首次发现 account Coordinator 测试 helper 未把 `runtime_sequence` 回显到 model/checkpoint 响应；更新夹具携带该 fence 后全量通过。PostgreSQL 新用例修正为“正在处理的 root 被补充后重新分类”路径，并补齐所选模型 ID；超限检查在 Apply 的事务边界断言，确认不建 Task。新增 aggregate preview 的分类澄清说明已保存完整源，不要求用户重复发送。
- **首次尝试及修正：** 新 Runtime 定向测试最初错误地假设 Task 取消会取消尚未超时的 checkpoint ack；后改为让该请求走既有超时语义。另一个 AccountRuntime 合成 Task 未带 runtime sequence；response tracking 现只在有效正 sequence 下启用，旧测试形态不误登记退役响应。最终 Runtime 全量 167 项通过。Worker 预览测试首次因一个不再使用的 import 编译失败；删除 import 后，测试暴露了它对预览中段锚点位置的额外断言。现改为核对本功能合同：内容受限、原文长度/ID/SHA 保留、首尾锚点在预览、模型窗口预算可容纳；独立 app 请求用例继续验证直接预览的首尾布局。Worker 全量 57.375 秒通过。
- **本轮 main 冲突整合与 H01 回归（2026-11-23）：** 本地 `main` 的合并提交 `83e96a8f` 已由 `git ls-remote --heads origin` 核对存在于 GitHub `origin/main`；冲突集中在最终流程图、PostgreSQL 路由聚合及 Worker 上下文预算。整合保留 H01 有序来源摘要/授权与执行范围 fence、8 MiB 已接收消息上限和当前消息原文预览；纳入 32 KiB/来源数预算、超限补充解除关联并标记待路由、历史预览先于摘要丢弃，以及分类失败时的安全启发式澄清/路由。来源清单只包含实际进入聚合文本的消息，过长补充不会混入 root Task objective。远端 `dev` tip `900bd6bc` 是 `main` 祖先，两个分支引用均保留。

  ```text
  cd server && go test ./internal/worker -count=1
  # 通过，59.671 秒
  CH_TEST_DATABASE_URL=<仅绑定 127.0.0.1:55435 的临时 PostgreSQL 16 DSN> \
    go test ./internal/store/postgres -run '^(TestConversationRouteJoinedMessageSourcesFenceAndPreviews|TestConversationRouteJoinedMessageSourcesDetachOversizedSupplement|TestPostgresJoinedConversationRouteContentDetachesOversizedSupplements|TestConversationRouteApplyKeepsLongRootAndSelectedSupplementInTaskObjective|TestConversationRouteJoinWaitsOnOriginalRequestWithoutCreatingTask|TestPostgresConversationRouteAggregationUsesWindowAndExplicitMessageSelection|TestH01Long.*)$' -count=1 -timeout=5m
  # 10 项通过，12.501 秒；临时容器无数据卷，测试后移除
  cd runtime/morde-cloud-runtime && node --test --test-concurrency=1 --test-name-pattern='bin.mjs accepts MORDE_WORKSPACE_DIR' test/runtime.test.mjs
  # 1/1 通过
  gofmt -w server/internal/store/postgres/conversation_route_actions.go server/internal/store/postgres/conversation_route_actions_integration_test.go server/internal/worker/conversation_route_worker.go
  git diff --check
  # gofmt 与 diff 检查通过
  ```

  首次 PostgreSQL 运行发现新用例直接切换 `state='routed'` 时未清除模拟租约，触发既有数据库状态约束；夹具改为与完成路由一致地结清聚合状态和租约，重跑通过。另一次未配置 `CH_TEST_DATABASE_URL` 的调用只跳过集成用例，不计入通过。当前本轮仅本地代码合并和自动化回归；未调用真实 Provider、测试站或客户端。
- **本轮 H02 流错误分类与已显示增量保留（2026-11-23）：** `ResponsesClient.complete` 过去将流读超时和底层 I/O 中断统一归为 `invalid_response`。现在区分 caller deadline（`timeout`）、流读取 `net.Error` 超时（`timeout`）、scanner I/O 中断（`transport`）、畸形协议/缺少终止事件（`invalid_response`）；caller cancellation 仍原样返回，不把用户取消记成 Provider timeout。OpenAI Responses 与 Z.ai 两条流分别通过合成 SSE delta 后 `io.ErrUnexpectedEOF` 的测试，确认已回调文本保留、模型调用不被误报成功；10ms deadline 测试确认已回调文本之后超时仍分类为 `timeout`。App 侧显式取消回归确认取消前已回调的增量仍可见、之后 Provider 停止、Task 响应为空、账本为 `unknown` 且调用次数为一。首次 App 全量回归中的新用例因测试 store 未声明流式派发能力而未触发 delta；补齐 fixture 的流能力后通过，生产流式授权门禁未改。代码修复提交 `7dbdb274` 已推送至 `origin/main`。

  ```text
  cd server && go test ./internal/app -run '^TestTaskModelCancellationPreservesAlreadyDeliveredStreamText$' -count=1
  # 通过，0.620 秒
  cd server && go test ./internal/model ./internal/app -count=1
  # model 通过，1.619 秒；app 通过，21.769 秒
  gofmt -w server/internal/model/responses.go server/internal/model/zai.go server/internal/model/responses_stream_errors_test.go server/internal/app/model_gateway_settlement_test.go
  git diff --check
  # gofmt 与 diff 检查通过
  ```

  以上均为本机合成 HTTP/流响应；deadline 使用 10ms 夹具以验证分类，不表示实际 Provider 超过 45 秒、真实网络流中断或客户端 UI 已验收。轮换后的实时 Provider 凭据尚未配置到当前进程，因此没有调用真实 Provider、测试站或客户端；H02 保持进行中。
- **已知缺口与未验范围：** 单次聚合仍受 32 KiB 限制；超限补充按已验证路径单独排队，但客户端如何呈现这些独立消息未实测，也没有聚合原文分页读取接口。工具、子 Agent 与 Task checkpoint 的请求级停滞期限仍未补齐。用户选择等轮换凭据配置到本机后继续真实模型验收；本轮未调用真实模型、测试站或客户端，旧聊天 key 未使用。真实 tokenizer/Provider 窗口、跨账号长历史、双端 Task 状态、真实 Host 工具和 60 分钟耐久验收均未执行，H01/H04/H09 保持未完成。

### S00 H04 IPC 回执绑定与 fence 拒绝 2026-11-23

- **审查发现：** 当前 PostgreSQL child-session 实现会按 `SpawnKey` 查找创建结果，但 Worker 之前没有独立验证返回 `AgentChildSession.SpawnKey` 与请求 `CallID` 一致，也未验证返回的 `Background` 模式。另一个恢复路径忽略 `ResolveTaskAgentRequestReconciliation` 返回的 `false`，可能把 fence 拒绝当作成功并继续；本地请求状态也在存储解除前就被标成已验证。
- **修复：** Worker 现在只接受 Task、父 Session、SpawnKey、Background 和允许工具集均匹配的 child 回执。持久对账解除返回 `false` 时返回 fenced error；只有存储接受解除后才更新本地 verified/pending 状态。该改动保护 child-create 和所有复用同一解除 helper 的 tool/checkpoint/child-settle 恢复路径，不改变重试或超时策略。
- **验证：** 新增 worker 回归覆盖错误 SpawnKey、错误 Background 和数据库 fence 拒绝时仍保留 pending 本地状态。以下检查全部通过：

  ```text
  cd server && go test ./internal/worker -run '^TestCloudDSH(RequestResolutionFenceDoesNotMarkLocalRequestVerified|ChildCreateRejectsMismatchedSpawnReceiptBeforeResolvingTimeout)$' -count=1 -v
  # 通过，1.721 秒
  cd server && go test ./internal/worker -count=1
  # 全包通过，58.928 秒
  CH_TEST_DATABASE_URL='<本机一次性 PostgreSQL DSN>' go test ./internal/store/postgres -run '^TestPostgresTaskAgentRequestReconciliation' -count=1 -v -timeout=5m
  # 4/4 顶层集成用例通过，4.917 秒
  gofmt -d server/internal/worker/cloud_dsh_session_tree.go server/internal/worker/cloud_dsh_executor_test.go
  git diff --check
  # 格式与 diff 检查通过
  ```

  PostgreSQL 测试使用一次性 loopback PostgreSQL 16.15；结束后已停止并移除无持久卷容器。
- **边界：** 这是本地 Worker/存储合同回归，不证明真实 Host 的副作用回执、实际 PC/iOS Task 入口、真实 Provider 或 60 分钟耐久。H04/H06 继续未完成；代码和文档仍只留在本机工作树。

### S00 H04 未决请求提示保留至精确对账 2026-11-23

- **根因与修复：** 只读审查发现，`CheckTaskAgentStall`、普通 Agent 进展和某个请求的精确解除路径，都会在关联用户消息离开 `pending` 后清除 `request_reconciliation` 提示；若同一 Task 修订仍有未知操作结果，步骤会被错误标为 `succeeded`。现三条路径均先按修订检查所有 pending 对账记录；只要仍有一条，提示与 running 步骤继续保留。全部请求已精确解除后，完成摘要再根据消息是否仍 pending 分别说明，不把消息出队误报为操作成功。
- **配对回归：** PostgreSQL 集成用例先把消息从 pending 改为 applied，再触发停滞检查及后续 Agent 活动；两条请求仍未决时提示保持 active，逐项解除第一条后仍 active，第二条精确解除后才变为 succeeded，并检查最终摘要同时说明精确对账和消息已出队。
- **验证：** 使用一次性 PostgreSQL 16.15 容器，仅绑定 `127.0.0.1:55440`，无持久卷；测试后已删除。

  ```text
  CH_TEST_DATABASE_URL='<loopback 一次性 PostgreSQL DSN>' go test ./internal/store/postgres -run '^(TestPostgresTaskAgentRequestReconciliation|TestPostgresTaskAgentActivity|TestPostgresTaskAgentModelCallStall)' -count=1 -v -timeout=5m
  # 9 个顶层用例通过，21.538 秒
  CH_TEST_DATABASE_URL='<同一一次性 DSN>' go test ./internal/store/postgres -run '^TestPostgresTaskAgentRequestReconciliationNoticePersistsUntilExactResolution$' -count=1 -v -timeout=3m
  # 最终扩展版通过，1.866 秒；另一次测试夹具误复用观测序号 2 被单调序号门禁拒绝，修正为序号 3 后通过
  cd server && go test ./internal/app ./internal/api ./internal/worker -count=1
  # app 21.305 秒、api 2.220 秒、worker 54.964 秒，全部通过
  cd runtime/morde-cloud-runtime && npm test
  # 220/220 通过，74.186 秒
  cd runtime/morde-cloud-runtime && node --test --test-concurrency=1 --test-name-pattern='DurableSession returns matched operation results' test/runtime.test.mjs
  # parent + blocked/failed 两子用例共 3/3 通过；验证终态遥测阻塞/失败后后续活动不派发
  cd web/portal && npm test -- src/routes/Assistant.test.tsx && npm run typecheck
  # Assistant 213/213 通过；Portal typecheck 通过
  git diff --check
  gofmt -d server/internal/store/postgres/task_agent_stall.go server/internal/store/postgres/task_agent_request_reconciliation_integration_test.go
  # diff 与格式检查通过
  ```

- **边界：** Runtime/Worker/PostgreSQL/Portal 检查为本机合成回归；没有调用 Provider、测试站或 Host。该修复防止未知副作用被用户界面报告为成功，但不自动解决未知结果，也不证明 H04/H06 的真实工具、iOS Task 入口或 60 分钟耐久验收。

### S00 H05 审批来源覆盖审计 2026-11-23

- **现有事实：** `task_pending_requests` 可绑定单个审批的 Task ID/pending-request version、CallID、tool name、request hash、Runtime generation/instance/control version 与 approved/rejected 响应；response event 记录对应的 pending ID/version/decision。通用 `task_operations` 记录 request hash、Host/Runtime fence 与终态。MCP、Hub、Workspace、media 等路径还有各自执行/回执记录。
- **覆盖缺口：** 通用 operation 未直接绑定审批 ID/version，审批记录也没有 Task revision/响应人；多个副作用路径并非都走 `task_operations`。因此 approved 但未执行、成功操作但未批准、以及多个操作中存在一个无匹配批准，都无法用当前统一查询完整区分。当前 `loadTaskValidationVerdictFacts` 将执行类 Task 的 `IrreversibleAction` 保持 `unknown`，不设置 `ApprovalHistoryVerified`，属于正确的 fail-closed 行为；本轮不只凭 approved row 改成 verified。
- **最小后续合同：** 需要统一并持久化服务端 action-risk/approval identity；每条副作用账本原子绑定审批 ID/version、Task revision、动作/步骤和授权 fence，再对当前修订下完整副作用集合做覆盖验证。回归须覆盖 approved-but-not-executed、wrong call/hash/fence/revision、rejected/expired/unknown、精确批准且终态成功、多操作漏绑，以及 MCP/Hub/Workspace/media 路径。此次只读审计未改代码或运行测试；H05 保持未完成。

### S00 H05 跨账本审批与副作用关联审计 2026-11-23

- **Host 普通工具：** Broker 会按 Task、CallID、tool、参数哈希和 Host runtime/control fence 精确匹配批准；响应事务会锁定审批行，并原子写 decision/idempotency、Task queued 状态与 `task.response` event。但审批行没有 Task revision/直接响应人，`task_operations` 没有 CallID、审批 ID/version 或 Task revision；创建/dispatch 事务未核验这条批准。因此应用层校验不能证明操作账本的原子批准关联。
- **MCP：** 外部 connector 在 `cloud_dsh_mcp.go` 先做绑定 connector revision、credential/grant version、tool/arguments/CallID 的审批门，通过后才准备并派发 MCP operation；拒绝/过期不调用远端。MCP operation 的 request hash 与审批 hash 不同，表中无审批 ID/version、Task revision，Prepare/Dispatch 事务也未锁/核验审批。固定内置 search/read 复用 operation ledger，但跳过逐次审批并依赖 TaskSubmit 授权与固定只读工具定义。
- **Hub：** Hub operation 绑定 Task、目标、action request hash、target grant 和 lease/auth fence；状态切换有 PostgreSQL 事务保护，但没有 pending approval identity 或 Task revision，也没有按本次批准核验的路径。工具范围/目标授权不能当成本次操作的显式审批记录。
- **Workspace/media：** media preview/staged object 与精确 pending approval、生成操作在提交时已有事务关联；后续 Workspace publish receipt 不保留 approval ID/version 或 Task revision，只存 request hash。直接 live save 先写文件，再提交 publish receipt，Artifact/staged-state 更新还在后续事务。Workspace owner-session file operations 不带 Task/approval 关联，且运行 Task 时会被 writer gate 拒绝。
- **规则边界：** `runtimeToolRisk` 将 `file.write`、browser click 等部分可能产生持久/外部变化的操作列为 `moderate`，而非逐次审批；现有 H05 “irreversible action” 与逐次批准要求没有说明这些动作是否由 Task/connector 授权覆盖。不得在未明确这条范围前将它们计作已验证。另 `server/AGENTS.md` 指向的 `docs/实施/00-总览与公共约定.md` 在当前仓库不存在，Schema 合同没有该权威落点。
- **审计结论：** 保持 `ApprovalHistoryVerified=false`、`IrreversibleAction=unknown`，不改 S04 verdict loader、不声称覆盖 PASS。审计阶段只读，没有运行测试；未访问远端服务、模型或凭据。完整风险口径与文件边界记在并发总控和 S03 问题记录。

### S00 H05 审批绑定迁移与实现分工 2026-11-23

- **口径：** 沿用当前 `runtimeToolRisk` 与各连接器既有审批要求，不把 moderate 动作自动升级为逐次审批。只有明确要求逐次审批的 Host/MCP/media 动作写入 approval binding；固定内置 search/read 继续依靠固定只读定义与 TaskSubmit 授权。未能枚举或证明的其他执行账本仍保持 `unknown/pending`。
- **Schema：** S00 分配并本地新增 `server/migrations/00229_task_approval_operation_bindings.sql`。它为 pending approval 加 Task revision 和响应人；Host、外部 MCP 和 Workspace media publish receipt 保存 CallID、tool/action hash、Task revision、approval ID/version/hash，并用复合外键及唯一索引避免单条批准被多条操作重复占用。旧行允许 nullable，不能被当作当前 revision 的验证证明。尚未在 PostgreSQL 执行该迁移。
- **文件分工：** S03 分三条无重叠边界实现 Host generic operation、MCP connector operation、media Workspace publish reservation/receipt；每条在 prepare/dispatch 或 reserve/commit 的数据库事务中重核 exact pending approval。S04 verdict loader 暂不改动；Hub 的既有 target-grant 授权不会伪装为逐次用户批准。
- **当前状态：** app/PostgreSQL 配对实现与定向故障测试正在进行，尚未完成/验证；不设置 `ApprovalHistoryVerified`，H05 保持未完成。本条只记录合同、迁移与文件边界，不是功能通过结论。

### S00 H05 Artifact source-call 绑定 2026-11-23

- **缺口与修复：** Artifact 的 `source_call_id` 原先只作验证引用别名，没有与 review snapshot 中实际产生它的 tool step 比较。S04 在 review packet 构造处增加本地匹配：同 Task、同当前 revision 中必须恰有一个相同 `ToolCallKey`；其序号须为正、kind 为 `tool`、状态为 `succeeded`。缺来源、CallID 不同、旧 revision、失败或重复 step 都只输出 `unavailable`，不会把 Artifact metadata 交给 reviewer。Artifact 仍只传 metadata，不传字节，也未改 schema。
- **验证：**

  ```text
  cd server && go test ./internal/worker -run '^TestTaskValidationReviewInputIncludesBoundSummariesAndArtifactMetadataOnly$' -count=1 -v
  # 通过，0.813 秒；含 missing/mismatched/stale/failed/duplicate（含失败重复）子用例
  cd server && go test ./internal/worker -count=1
  # 全包通过，56.621 秒
  gofmt -d server/internal/worker/task_validation_review_worker.go server/internal/worker/task_validation_review_worker_test.go
  git diff --check
  # 格式与 diff 检查通过
  ```

- **边界：** 这是 review packet 的来源身份门禁，不证明产物文件的语义内容，也不建立 Task 全部不可逆动作的完整审批覆盖；审批验证继续为 unknown/pending。此次未连数据库、Provider、测试站或 Host，H05 仍未完成。

### S00 H00 本地基线与 Hermes 哈希复核 2026-11-23

- **基线：** 当前本地分支 `main`，`HEAD` 与本地 `origin/main` tracking ref 均为 `3d35a03c`；本轮未 fetch，远端最新状态未验证。`git status --short` 共 32 条状态记录。Node `v26.13.0`、npm `11.20.0`；桌面 package `0.1.0` / Electron `44.7.0`；Runtime package `0.0.0`，有 15 个直接 `@deepseek-ai/*` 依赖，lockfile 中 27 个 DSH 条目为 `0.2.2-rc.1`。
- **Hermes：** 本地重新计算既有记录所列 18 个重点文件的 SHA-256，18/18 匹配。另从公开的[固定上游提交 `0d49d6d9d20e461155d49ba9d188687079c811af`](https://github.com/NousResearch/hermes-agent/commit/0d49d6d9d20e461155d49ba9d188687079c811af) fetch 到 `/tmp/morde-hermes-tree-20261123` 临时 bare repo，按完整路径、Git mode 和 blob SHA-1 比较全部文件：上游 27,298 个 blob；本地快照 27,297 个文件；缺 28、额外 27（均为 `__pycache__/*.pyc`）、共有文件内容差异 83、mode 差异 0。临时 bare repo 已删除；未改 `project/hermes-agent/`。明细/旧关键文件记录见[关键文件哈希清单](#s00-h00-hermes-固定提交关键文件哈希核对-2026-11-22)。
- **边界：** 完整树核对再次确认本地快照并非固定提交的逐文件副本；本轮未运行 PC build、未调用 Provider、测试站或 Host。H00 仍待实际客户端/模型/云电脑与耐久验收。

### S00 H00 main 与远端分支核对 2026-11-23

- **核对：** 本地在 `main`，HEAD=`3d35a03c1b9a3ef93371ccfdb63627ce1458a144`。只读 `git ls-remote --heads origin` 返回 `refs/heads/main` 同一 SHA 与 `refs/heads/dev=900bd6bc6f07a3c16bcae4a761325aaa18922fac`；`git merge-base --is-ancestor 900bd6bc6f07a3c16bcae4a761325aaa18922fac 3d35a03c1b9a3ef93371ccfdb63627ce1458a144` 返回 0。当前远端只有 `main` 与 `dev`，截图中的 19 个分支名均不再作为远端 refs 存在；其历史整合记录保留于[并发总控](../Morde_Harness_并发实施/00-并发实施总控.md)。
- **结果：** 当前 `main` 已与远端一致；本轮没有创建空提交或重复 push。未提交的 H04/H05 本地工作未包含在远端，仍留在本机工作树。

### S00 H05 审批绑定账本实现与Postgres回归 2026-11-23

- **实现：** 迁移 00229 为 pending approval 添加 Task revision/响应用户；Host task_operations、外部 MCP operation、media Workspace publish receipt 持久化 CallID/tool/action hash、Task revision 与 approval ID/version/hash。Host operation create 和最终 dispatch、MCP Prepare 和 MarkDispatched、Workspace publish Reserve 和 Commit 都在事务中锁定 Task 与对应 pending approval，校验当前 Task revision、审批状态/决定、响应人、动作身份及 Host/connector/Workspace fence。审批有效期按响应时间判定：截止前作出的批准不会因后续排队而失效；截止后响应失败关闭。MCP 内置 search/read 仅记录 Task revision/CallID，沿用固定只读工具定义和 TaskSubmit 授权。Workspace media receipt replay 要求所有审批绑定字段一致；Reserve 被拒绝时 direct-live 路径不写文件。Hub target grant 语义未改，moderate 动作未升级为逐次审批，S04 verdict loader 未改。
- **生成与应用验证：** `cd server && make generate` 通过；更新 sqlcgen/models.go 以匹配 00228 与 00229 Schema。`cd server && go test ./internal/app -count=1` 通过（21.108 秒）。`gofmt -d $(git diff --name-only -- '*.go') server/internal/store/postgres/task_approval_operation_bindings_integration_test.go` 无差异；`git diff --check` 通过。
- **PostgreSQL 验证：** 使用 `postgres:16.15-bookworm` 一次性容器，仅绑定 `127.0.0.1:55443`、无数据卷。CH_TEST_DATABASE_URL 指向该 loopback 实例，测试 helper 为每条集成用例创建/删除随机数据库并运行全量迁移；00229 在多个隔离库中实际应用。最终命令及结果：

  ```text
  cd server && CH_TEST_DATABASE_URL=<loopback disposable PostgreSQL DSN> go test ./internal/store/postgres -run '^(TestPostgresApprovedTaskOperationBindingAllowsExactDispatchAndReplay|TestPostgresTaskOperationRequiresExactApprovedBinding|TestPostgresTaskOperationDispatchRejectsRevisionChangedAfterApproval|TestPostgresMCPConnector.*|TestPostgresBuiltinSearchOperationIsolationReplayAndStop|TestTaskWorkspacePublish.*|TestTaskWorkspacePublishedArtifactPersistsAcrossPostgresConnectionRestartForOwner)$' -count=1 -timeout=10m
  # ok morde/server/internal/store/postgres 34.405s
  ```

- **失败修正与清理：** 首轮真实 DB 运行发现三组测试夹具遗漏合同字段：Host fixture 未启动 Task revision、MCP fixture 重复使用同一 pending version、Workspace barrier fixture 缺精确审批身份。夹具按各自 owner 修正后整组重跑通过；另补充迁移既有 expiry_after_created 约束下的创建/响应/过期时间序列。最初无 DSN 的 agent 编译命令明确跳过集成用例，不计为通过。PostgreSQL 容器无持久卷，测试完成后已 stop 并自动删除。
- **范围与未验证：** 修改和验证仅在本地 main；没有访问共享测试站/Host、没有调用真实模型或使用聊天中出现的密钥、没有发送项目文件。moderate action 是否需要逐次审批沿用当前 runtimeToolRisk，未扩大范围。H05 仍未完成：尚无所有不可逆 action class 的覆盖证明；Hub/其它独立账本不在本次 per-call binding 内；可信执行环境身份、Artifact 内容语义、真实 PC/iOS/Provider 与耐久验收未完成。执行类 Task 的 ApprovalHistoryVerified 仍为 false、IrreversibleAction 仍为 unknown，S04 fail-closed。

### S00 H05 验证事实覆盖 Hub 副作用账本 2026-11-23

- **缺口与修复：** `loadTaskValidationVerdictFacts` 先前只以 `task_steps`、通用 `task_operations`、子会话及 Artifact 判断是否发生 Task execution；独立账本中单独存在的 Hub action 因此可能被误当作“没有执行”。现将外部 MCP、Hub、Workspace publish、sandbox call、Workspace view deletion 与 IPC reconciliation 记录一并纳入存在性检查。该检查只会把 Task 标记为存在执行并把不可逆动作保持 `unknown`，不会将审批推断为已验证。
- **回归：** 新 PostgreSQL 集成测试创建一个没有 Task tool step 的 Hub `command` operation，直接调用 `loadTaskValidationVerdictFacts`，断言 `TaskExecution=present` 且 `IrreversibleAction=unknown`。使用无数据卷、只监听 `127.0.0.1:55447` 的一次性 PostgreSQL 16 容器运行全量 goose migrations；容器在测试结束后停止并移除。

  ```text
  cd server && CH_TEST_DATABASE_URL=postgres://postgres@127.0.0.1:55447/postgres?sslmode=disable go test ./internal/store/postgres -run '^TestPostgresTaskValidationFactsTreatHubOperationAsExecution$' -count=1 -timeout=5m
  # ok morde/server/internal/store/postgres 2.652s
  ```

- **结论与边界：** `gofmt` 与 `git diff --check` 通过。改动仅在本地 `main`，未访问测试站/Host、未调用模型、未外发文件。本测试证明 Hub ledger 不会被误分类为无执行；并未证明 Hub 的 `command`/`file.put` 具备逐次审批。Hostless Workspace write receipt 的精确批准绑定仍在实施；Hub grant、审批覆盖、可信环境和 Artifact 内容语义未闭合，H05 保持未完成并 fail-closed。

### S00 H05 Hostless Workspace 精确审批回执绑定 2026-11-23

- **实现：** Hostless `morde_workspace_write` 的 Broker 已批准分支现把精确 pending approval 传给 Workspace 工具。live-directory 和普通 Workspace 写入在 Reserve、Commit 及回执 replay 时均核验 Task `current_revision=desired_revision`、批准 Task revision、CallID、tool、request hash、approval ID/version 和批准状态/响应时间；缺失、过期、变化或回执绑定不一致时失败关闭。没有新增 migration，复用 00229 的 Workspace receipt 字段和数据库事务验证。
- **验证：** 应用层回归覆盖 write 需要批准、同一精确批准完成写入、字段变化/绑定丢失的重放拒绝，以及 live-directory 写入和 live receipt replay 拒绝。PostgreSQL 用例覆盖 Hostless exact Reserve/Commit/replay、字段变化拒绝、持久化回执绑定被清空后拒绝，并复跑 media approval 的 revision/responder/commit 栅栏。最终集成验证：

  ```text
  cd server && go test ./internal/app -count=1
  # ok morde/server/internal/app 22.714s

  cd server && CH_TEST_DATABASE_URL=postgres://postgres@127.0.0.1:55448/postgres?sslmode=disable go test ./internal/store/postgres -run '^(TestPostgresTaskValidationFactsTreatHubOperationAsExecution|TestTaskWorkspacePublishMediaApprovalBindingIsExactAndRecheckedAtCommit|TestTaskWorkspacePublishHostlessWriteApprovalBindingRejectsMissingOrChangedReplay|TestTaskWorkspacePublishRechecksMediaApprovalUnderCommitLock|TestTaskWorkspacePublishRequiresStableTaskRevisionAtReserveAndCommit|TestTaskWorkspacePublishRequiresApprovalResponderAtCommit|TestTaskWorkspacePublishRejectsNonApprovedMediaBeforeReservationAndCommit)$' -count=1 -timeout=10m
  # ok morde/server/internal/store/postgres 13.296s

  gofmt -d server/internal/app/cloud_dsh_tool_broker.go server/internal/app/cloud_dsh_workspace_tools.go server/internal/app/cloud_dsh_workspace_live.go server/internal/app/workspace_sync_test.go server/internal/store/postgres/task_workspace_publish_integration_test.go server/internal/store/postgres/task_validation_review.go server/internal/store/postgres/task_validation_evidence_integration_test.go
  git diff --check
  # formatting diff empty; whitespace check passed
  ```

- **环境和未验证：** PostgreSQL 16 是一次性、无数据卷、只监听 `127.0.0.1:55448` 的容器；测试结束已停止并移除。未访问共享测试站或 Host、未调用真实模型、未发送文件。Hub 的目标 grant 不等同于逐次 approval；Host/Hub 全动作类别的审批覆盖、可信环境身份和 Artifact 内容语义仍未证实，执行类 Task 继续保持 `ApprovalHistoryVerified=false` / `IrreversibleAction=unknown`，H05 不勾选。

### S00 H05 IPC reconciliation 执行事实漏项修正 2026-11-23

- **问题与修复：** 上轮验证说明称 `loadTaskValidationVerdictFacts` 已覆盖 IPC reconciliation，但源码查询实际缺少 `task_agent_request_reconciliations`。pending tool/child 请求可能已产生未知副作用；把它们判为无执行会低估结果事实。现将该表加入执行存在性查询，仍将 `IrreversibleAction` 与 `RepeatedError` 留为 `unknown`，不推导审批完整或 PASS。
- **回归：** 新增 PostgreSQL 用例启动真实 Agent session，先确认尚无执行账本时 `TaskExecution=absent`，再持久化精确 pending tool-call reconciliation，断言 `TaskExecution=present` 且 `IrreversibleAction=unknown`。已有 Hub operation 回归也在同一目标命令中复跑。
- **验证命令与结果：** 在只绑定 loopback 随机端口、无数据卷的一次性 PostgreSQL 16 容器中运行：

  ```sh
  CH_TEST_DATABASE_URL="postgres://postgres@127.0.0.1:<ephemeral-port>/postgres?sslmode=disable" \
    go test ./internal/store/postgres -run '^TestPostgresTaskValidationFactsTreat(HubOperation|PendingRequestReconciliation)AsExecution$' -count=1
  ```

  最终用例结果 `ok morde/server/internal/store/postgres 3.818s`；`gofmt` 与 `git diff --check` 通过。测试容器已停止并删除。
- **补充审计与边界：** 只读调用链审计发现 Hostless live Workspace write 和 media publish 在 receipt Reserve、实际文件写入、receipt Commit 之间可与 Task cancellation 交错；目前取消可使 Commit 失败而 live 文件已写入。此情形涉及数据库与文件系统的持久状态协调，本轮未做不完整的 recheck/回滚修补，需按 H04/H05 状态机继续解决。Hub/sandbox 仍缺逐次审批身份或可信执行环境证明；Artifact 内容语义、真实 PC/iOS/Provider 与耐久验收未完成。执行类 Task 继续 `ApprovalHistoryVerified=false` / `IrreversibleAction=unknown`，H05 不勾选。

### 单次执行信息模板

```text
执行日期/时区：
Morde 提交 / 工作区状态：
DSH 锁定版本：
隔离环境 / 数据库迁移：
客户端及版本：
模型 / 推理配置 / 窗口：
Tokenizer 与 token 统计来源：
原始失败样本 / 累计历史规模：
预算拆分（系统/工具/当前输入/近期历史/摘要检索/输出）：
根因分类与证据：
机制修复点及覆盖更大规模的理由：
原失败样本与 4K/8K/100K/200K 回归结果：
测试账号（脱敏）：
用例 ID 与状态：
消息 ID / 会话 ID / Task ID（按需）：
预期：
实际：
证据位置（仅本地）：
失败/阻塞原因与未覆盖范围：
```

## 6. 验收完成条件

- P0 自动化项通过，或每个未通过项有明确的失败/阻塞记录；不得通过放宽断言或把模拟结果记为真实通过。
- `MH-CTX-001` 证明实际处理了大于 8,192 tokens 的单条输入；`MH-CTX-002` 证明多轮压缩后历史、原文和最新消息都可用；`MH-CTX-003` 单独证明真实模型会话的累计原始历史超过其单次窗口。
- `MH-CTX-004` 证明历史检索不提升指令权限且继续满足账号/会话授权隔离；它不能代替真实模型窗口验收。
- 发现上下文缺陷时记录预算分解、根因分类、证据和机制修复，并通过原复现及 `MH-CTX-005` 的 4K/8K/100K/200K 累计历史回归；不得通过缩小输入或孤立提高限制判定修复完成。
- `MH-DUR-001` 同一会话与 Task 的墙钟耐久不少于 60 分钟，期间经过真实执行、等待或恢复并有可观察进展和分时对话；另记录 `ActiveSeconds`。续租本身不作为进展证据；该用例不声称单次连续活动超过当前 1,800 秒预算上限。
- 实际 PC 与 iOS 入口各自验收；PC 页面构建、浏览器演示和服务端/单元测试不能替代客户端证据。
- 记录所有未测项和环境限制；没有可核查证据时不宣称通过。

## 7. 参考

- [Morde Harness 最终流程与实现规格](../Morde_Harness_最终流程与实现规格.md) §2.1–2.4。
- [Morde Harness 实施任务 TODO](../Morde_Harness_实施任务_TODO.md) H00–H11，尤其 H06、H09–H11。
- [Morde AI 对话长会话测试方案](../design/Morde-AI对话长会话测试方案.md) LC-01–LC-06。
- [Morde PC 端 AI 对话测试用例](PC端AI对话测试用例-2026-11-12.md) 既有 PC 场景及历史执行记录。

### M02 只读网页工具内部账本首切片验证（2026-11-23）

- **范围：** 对显式、上下文完整的 `morde_web_search` / `morde_web_read`，验证路由创建隐藏内部 Task、绕过 DSH 后调用 Broker，并将结果作为普通助手消息写回原会话；其他工具仍走原 Task → DSH → Broker。
- **自动化回归：** `cd server && go test ./internal/app ./internal/worker ./internal/domain/task ./cmd/portal -count=1` 通过；本地临时 PostgreSQL 下路由、聚合、停止和 Task Plan 定向集成回归通过（29.357 秒），覆盖隐藏任务视图、路由候选隔离、结果消息归属、附件-only 新 Task 及非法输出不持久化原文。另有 worker/app 定向回归验证高风险目标变更会澄清、非法模型输出不会进入决策 JSON 或日志；`make generate`、`git diff --check` 通过。
- **步骤 2/9/10 当前工作区联调复跑：** app、worker、domain/task、portal 全量通过（app 最新 24.345 秒、worker 59.680 秒；domain/task 0.568 秒、portal 1.170 秒）；PostgreSQL 定向组通过（45.633 秒），覆盖 M02 路由/聚合、M09 短长限流与调用账本恢复、M10 长消息 manifest 恢复及未知用量对账。新增 M10 1 MiB 预算内搜索用例通过（0.652 秒），M10-03 服务端路径已实现；实际 PC E2E 与 PC/iOS 最终联调未完成，M02-08 仍保持待验收。
- **全量回归限制：** `go test ./internal/store/postgres -count=1` 未通过，在 10 分钟包级超时前有 MCP 凭据集成用例报 `mcp connector operation fields are invalid`；MCP 相关失败需另行处理，不能据 M02 定向测试宣称 PostgreSQL 全包通过。
- **客户端（本地切片验证阶段）：** 已启动实际 `morde-pc` 并只读检查对话界面；本地 API/Broker 环境未启动，PC 端功能 E2E 未执行；iOS 未验收。该阶段未连接远程服务。用户授权的实际 PC 测试服务探针另见下节。

### M02 实际 PC 端测试服务路由探针（2026-11-23；不计当前工作区源码验收）

- **环境与边界：** 使用本机 `make pc` 启动的实际 `morde-pc`，连接用户指定的测试服务；新建一条独立旁聊，只发送合成文本，不使用普通用户 Web、不上传文件、不改远端代码或数据库。服务端部署版本未核实，因此本节只记录该测试服务的用户侧行为，不代表当前工作区代码的端到端结果。
- **普通回复：** 发送“只回复 M02 连通测试收到，不调用工具或创建执行任务”，PC 显示精确回复 `M02连通测试收到`，通过此项冒烟验证。
- **显式只读搜索：** 发送只读请求，要求搜索 PostgreSQL 官方 `jsonb` 文档并只返回标题和官方 URL。PC 显示了用户可见的 Task 详情/工作项，而不是隐藏的短命内部 Task 直达 Broker；助手称当前没有可用网页搜索工具，并明确给出的 URL 未经实时抓取核实。没有证据表明搜索已执行，故此项失败，不能算来源验证通过。
- **本轮追加 PC 连通性（2026-11-23）：** 再用 `make pc` 与新的隔离 profile 登录同一远端测试服务；在新旁聊发送“连通性验收：请只回复‘收到M02-E2E’，不要调用工具、云端电脑或创建 Task。”PC 显示原消息和精确回复 `收到M02-E2E`。未核验远端 Task 数据库/API 或工具状态，因此只确认登录和一轮普通对话往返，不据此断言服务端没有创建隐藏记录，也不作为当前工作区服务端实现验收。未上传文件、修改远端代码或数据库。
- **远端能力探针：** 只读 `GET /api/capabilities` 返回 HTTP 200，列出 `conversation_auto_routing_v1`、`cloud_tasks` 等功能，`default_max_request_bytes` 为 1 MiB；该接口未提供部署 commit/build 版本，故仍无法将远端行为映射到当前工作区源码。
- **远端源码核对（当时）：** 该次只读 SSH 检查 `/opt/morde-src` 的 `HEAD` 为 `65aa55f4138e8873e98f4e4b5c95765d830b4785`，当时与本地 `HEAD` 相同，远端树干净；随后本地提交推进至 `5b3dc075`，远端源码/运行二进制是否更新均未再次确认。因此不能把远端视为包含当前本地代码的部署。未改远端数据库、配置或代码，也未传输文件。
- **输入安全：** macOS 拼音输入把一次未提交的草稿转成错误字符；确认该草稿未发送，随后在独立测试旁聊清空，并核实输入框为空且发送按钮禁用。错误草稿未形成用户消息。
- **结论与未覆盖：** 远端测试服务的简单工具行为不符合当前 M02-06 目标；由于远端服务版本未知，不能据此判定当前工作区代码失败，也不能据此验收本地实现。**截至该探针记录时**，M02-02 双运行 Task、M02-08 当前工作区后端 PC E2E 与 iOS 均待验证；M02-02 随后由下方本机 PostgreSQL、PC 和 iOS 记录完成，M02-08 仍待最终联调。该测试旁聊和可见 Task 留在测试账号中，未做远端删除。

### S09 M09-06 Task/MCP 限流后的安全重试实现（2026-11-23）

- **实现：** 扩展现有 Task step retry API，只为唯一且精确匹配的 MCP `connector_rate_limited` 终止结果计算 `retry_after_at`，不增加后台自动重试。等待期未过、旧 Agent 停止证明未落库、同 call ID 账本重复/不匹配、其它未结算或 unknown 操作、未结算模型调用、预算/授权/审批不满足时拒绝新尝试，详情也不显示可重试。此限制避免终态 Task 在 Agent 进程树真正停止前排入下一次执行。接纳后用新 attempt step 与 call ID，来源失败步骤保留；已消费的重试 intent 在审批或进程恢复后只沿同一 immutable intent/账本身份继续，Broker 在参数摘要完全匹配时更新预留的 retry step。
- **PostgreSQL：** 在 `initdb` 创建的一次性临时集群中，PostgreSQL 仅绑定 `127.0.0.1` 随机端口；Go 测试 helper 为用例创建独立随机数据库并运行全部迁移。更新 `TestPostgresMCPConnectorRateLimitStepRetryWaitsForExactLedgerEvidence`，覆盖等待期前拒绝、等待期结束但 Agent 停止未确认时详情/API 仍关闭、确认匹配停止收据后启用、重复 call ID 账本拒绝、无关 unknown MCP operation 拒绝、失败来源保留、同键 replay 只创建一项；`TestPostgresTaskStepRetryMigration` 验证 migration 00231 和 call ID 查找索引，`TestPostgresTaskStepRetryConcurrentSameKeyCreatesOneAttempt` 通过。新测试实际调用 GetTask 投影与 `RequestTaskStepRetry`，不是浏览器/纯 mock 数据。临时集群测试后停止，目录由临时目录作用域清理。
- **其他定向回归：** `go test ./internal/app ./internal/api ./internal/worker -run 'Test(NewMCPToolTaskStepReusesExactQueuedRetryAttempt|CloudDSHMCPTerminalRateLimitFailsTaskAndReplaysLedgerResult|CloudDSHMCPTerminalForAttemptRequiresExactBoundedRateLimitSignal|MCPConnectorTerminalRetryAfterValidatesPersistedOutput|TaskToolCallProgressMarksOnlyExplicitConnectorRateLimitRetryable|CloudDSHStepRetryRequiresThePinnedFenceAndConfirmedFailure|CloudDSHExecutorStopsAfterDurableTerminalToolAttempt|TaskStepProjectionDisablesRetryAfterAttemptExists|TaskStepRetryRouteBindsRequestAndRejectsReplacementArguments)$' -count=1` 通过；Portal `Assistant.test.tsx` 209/209、`npm run typecheck`、`npm run build:pc` 通过。桌面 `make pc` 的 Portal/Workbench/desktop TypeScript build 阶段完成。
- **客户端/外部边界：** `make pc` 使用独立 `MORDE_TEST_USER_DATA` 启动隔离 Electron 后，Arc 没有发现可交互窗口；仅停止本次隔离启动进程，既有 Electron 进程未触碰。因此没有验证 Task retry 按钮到真实状态变化；iOS 原生 Task retry 也未实测，不能把客户端验收记为通过。未连接远端服务、真实 Provider 或连接器，没有使用聊天中曾出现的密钥或发送文件；`git diff --check` 通过。M09-06 保持进行中，M09-02/M09-04 客户端故障链路保持待验收。

### S09-2 M09-06 PC Task 入口复测（2026-11-23）

- **操作：** 使用 `make pc` 和全新隔离 profile 连接本地 PostgreSQL/HTTP 合成夹具；在 PC 输入 M09-06 合成目标。夹具的 `start`、`progress`、`fail` 请求均返回 204，PC 任务列表出现对应任务卡。
- **结果：** 通过 Arc/Accessibility 激活任务卡时，任务侧栏收起且未进入详情；无法到达失败连接器工作项，故没有点击重试、没有产生可验收的 retry attempt，也没有调用 `verify/mcp-retry` 或进行数据库最终核对。Go 集成测试运行 434 秒后由本轮手动中止，退出码 130；不得记作 PC 重试通过。
- **清理与状态：** 已停止本轮 PC 和本地夹具，并删除隔离 profile/临时数据库目录；未访问远端服务或真实连接器。M09-06 仍进行中，PC 任务详情导航和重试后的持久状态、iOS 原生恢复均待验收。

### S09-3 M09-04 iOS 未决恢复状态补齐（2026-11-23）

- **实现：** iOS 在关联 `dsh_recovery_unresolved` Task 的原用户消息下显示“未收到最终答复、执行结果未确认”，仅从已成功工作项取最后确认内容并过滤诊断文本、脱敏凭据；入口绑定当前消息关联的 Task ID 和会话，打开原生任务详情。
- **验证：** 在隔离的 iPhone 17e 模拟器执行 `xcodebuild test -project Minis.xcodeproj -scheme morde -destination 'platform=iOS Simulator,id=7F9C6DEB-F1EC-402D-9790-120C76B48D1F' -derivedDataPath /tmp/morde-m09-ios-deriveddata -only-testing:MinisTests/MIFTaskViewsTests/testUnresolvedRecoverySummaryShowsOnlyLastConfirmedWork -only-testing:MinisTests/MordeConversationTasksPolicyTests/testStreamingSnapshotFollowsTaskTerminalState`，构建成功，两个定向测试通过；`Localizable.xcstrings` JSON 校验通过。
- **服务端回归：** `go test ./internal/app ./internal/worker -run 'Test(CloudDSHMCPTerminalRateLimitFailsTaskAndReplaysLedgerResult|CloudDSHExecutorStopsAfterDurableTerminalToolAttempt)$' -count=1` 通过；另为 Executor 诊断字段补充断言，单项重跑 `TestCloudDSHExecutorStopsAfterDurableTerminalToolAttempt` 通过，核对 `retry_after_seconds` 和日志不包含原始连接器输出。
- **边界：** 这验证规则与编译，不等于原生页面点击验收。iOS 任务详情导航及重试按钮到服务端持久状态变化仍待验收；PC Task/MCP 入口和持久状态在下方 S09-4 验证。没有访问远端服务或连接真实 Provider/MCP。

### S09-4 M09-06 PC Task/MCP 手动恢复（2026-11-23）

- **操作：** 使用新的隔离 `make pc` profile、新建本机 PostgreSQL 容器和 loopback 合成服务，从实际 `morde-pc` 登录并发送连接器限流合成任务；推进 `start`、`progress`、`fail` 后，从任务动态卡打开 Task 详情、进入失败连接器工作项详情，确认最早可重试时间后点击“重试失败步骤”。
- **结果：** PC 实际界面显示任务失败、限流原因、等待时间和可手动重试入口。刷新后本地数据库断言通过：Task 回到 `running`；来源 MCP 步骤保留 `failed/connector_rate_limited`；新 retry 步骤为 `queued`，`retry_of_step_id` 指向来源，attempt 递增，工具名与请求摘要保持一致且调用 ID 更新；Task 下 MCP 操作账本仍只有一条，未重复执行连接器。
- **验收夹具修正：** 初次调用 `verify/mcp-retry` 返回 409，定位为测试夹具用进度步骤 ID 查找 MCP 失败来源步骤。已在 `server/internal/store/postgres/conversation_browser_acceptance_test.go` 独立保存 `mcpRetrySourceStepID` 并用于验证；`CH_TEST_DATABASE_URL=<本机临时 PostgreSQL> go test ./internal/store/postgres -run '^TestBrowserActivityOutcomeVerifyEndpoint$' -count=1` 通过。完整 `TestConversationBrowserAcceptance` 使用旧编译实例运行时因夹具断言不匹配而中止；修正后的完整集成夹具尚未重跑，不记为通过。此限制不影响上面的实际 PC 操作和独立数据库状态断言。
- **边界与清理：** 临时 PostgreSQL 容器、PC profile 和测试临时目录已清理；未访问测试站、远端服务器、真实 Provider/MCP，也未使用用户提供的凭据或发送文件。M09-06 的 PC 子路径通过；iOS 原生 Task/MCP 详情与恢复仍待验收。

### M02-02 双运行 Task 目标绑定与停止隔离验收（2026-11-23）

- **实现：** PC 任务详情增加“将下一条消息绑定到此任务”及清除入口。发送 outbox 仅携带一次目标 `reference_task_id`。停止请求执行前按会话、Task ID、状态和修订重新读取，避免列表陈旧或并发变化时误操作兄弟任务。
- **PostgreSQL：** 在一次性 PostgreSQL 16.15 容器（只绑定 `127.0.0.1:55449`、trust 仅用于本机测试、无持久卷）执行 `MORDE_BROWSER_ACCEPTANCE=1 MORDE_BROWSER_ACTIVITY=1 MORDE_BROWSER_ACTIVITY_SCENARIOS=target-control MORDE_BROWSER_ACCEPTANCE_TIMEOUT=7m go test ./internal/store/postgres -run '^TestConversationBrowserAcceptance$' -count=1 -v -timeout=9m`，通过（测试 303.12 秒，包 304.009 秒）。集成夹具创建两条同会话相似 Task，并只通过本机 PC 操作和控制端推进；目标 Task B 状态断言为 `cancelling`、Task A 仍为 `running`，两者修订未变化。另有授权及并发快照 PostgreSQL 回归 `TestConversationRouteUpdateOnlyAdjustsReferencedRunningTask`、`TestConversationRouteStopIsAuthorizedAndLeavesSiblingAlone` 通过。验收容器已移除。
- **实际 PC：** 通过 `make pc` 启动隔离 profile 的真实 `morde-pc`，仅连接本机合成 Portal/模型。经客户端发送 A/B 两条请求，并把两 Task 推进到运行中；PC 任务列表绑定 B 时 composer 明确显示目标 Task ID，清除绑定后从 B 详情触发停止。UI 显示“正在等待服务端确认停止结果。”，兄弟 A 仍保持运行。未用浏览器或远程服务代测。
- **iOS：** 参考本文件 S00 H04 签名验收，使用模拟器 ad-hoc 签名，并让此用例先重置本地账号以恢复 A/B 双运行 fixture。命令与结果如下：

  ```text
  xcodebuild test -quiet \
    -project clients/nanoMuse/android/src/ios/Morde.xcodeproj -scheme Morde \
    -destination 'platform=iOS Simulator,id=ED1D3DA1-5FCE-4B3B-9589-551F3A7DDE06' \
    -derivedDataPath /tmp/M02-02-ios-stop-signed-derived-20261123 \
    -resultBundlePath /tmp/M02-02-ios-stop-signed-final3-20261123.xcresult \
    -only-testing:MordeUITests/IOS03SimulatorAcceptanceUITests/testMordeStoppingTaskBLeavesTaskARunning \
    -parallel-testing-enabled NO CODE_SIGNING_ALLOWED=YES CODE_SIGN_IDENTITY=-
  # Passed, 1/1；iPhone 18 Pro / iOS 27.2
  ```

  停止 B 后 Tasks 列表显示 B=`停止`、A=`执行中`；fixture 返回 B 的底层终态为 `cancelled`。之前使用 `CODE_SIGNING_ALLOWED=NO` 时 Keychain 无法写入，导致登录失败；该配置已纠正。
- **其他验证与边界：** PC `Assistant.test.tsx` 的目标绑定/停止定向用例 3 项通过，Portal `npm run typecheck` 通过；夹具变更后 `go test ./internal/store/postgres -run '^TestBrowserActivitySelection$' -count=1` 通过，`git diff --check` 通过。本轮只使用合成数据、loopback 服务与本地模型夹具；没有调用外部模型、测试网站、远端数据库、上传文件或使用聊天中给出的凭据。M02-02 的服务端、PC 与 iOS 目标隔离路径通过；M02-08 的 M09/M10 三步 PC/iOS 端到端联调仍待可用本地 Cloud DSH/Guardian 环境。

### M02/M10 长文章请求未建立 Task 诊断（2026-11-23）

- **现象：**用户在实际 `morde-pc` 提交“帮我看下这篇文章说了什么”及长文章正文后，助手回复“当前请求内容只显示了有界预览。请重新说明要执行的任务，或先补充完整内容。”截图显示该回复，没有出现 Task 进度。
- **原因：**路由模型请求已包含“实质工作选择 new Task、Task Agent 可按授权搜索原始长消息”的说明；模型仍把它判成普通回复。`ParseConversationRouteDecisionForContext` 随后按截断预览保护规则将其改为澄清。该消息在路由层只以首段预览分类，原始消息身份仍由消息 ID 与 SHA-256 绑定，Task Agent 的搜索/读取工具可按授权取回来源。只读查看 Portal 日志未发现 `conversation route failed`，因此没有证据表明是 Provider 或工具执行失败；此请求未进入 Task，也未调用原文搜索工具。
- **本地修正：**新增有界首段意图判断；当截断消息明确要求总结、分析、解释文章/原文时，即使模型误选 `reply`、`tool` 或 `clarify`，将其路由为新 Task。模糊长消息、已有 Task 控制请求及多消息聚合仍遵守原澄清规则。另在 DSH Executor 记录 Broker 正常返回的连接器终止限流结果，并把安全解析后的等待秒数放入 Task 步骤事件。日志不记录消息/文章正文、工具参数、连接器原始错误或凭据。
- **本地回归：**`go test ./internal/app -run '^(TestTruncatedLongMessageTaskIntentOverridesReplyOnlyWithoutTaskAmbiguity|TestTruncatedLongMessagePreservesValidatedTaskAssociation|TestTruncatedAggregateClarificationDoesNotAskToResendSavedSources|TestConversationRouteJoinRequiresAuthorizedSameScopeCandidate)$' -count=1` 通过；`go test ./internal/worker -run '^(TestConversationRouteWorkerFallbackRoutesExplicitLongArticleWithoutTaskAmbiguity|TestConversationRouteWorkerRoutesLongMessagesAndExplainsStorageLimit)$' -count=1` 通过；另 `go test ./internal/app ./internal/worker -count=1` 通过。覆盖 `reply/tool/clarify` 误分类、模糊/控制/聚合边界、有效 `join/update` 关联、分类失败兜底，以及原消息 ID、字节数和 SHA-256 保留。
- **实际 PC 与边界：**`make pc` 构建 Portal/Workbench 并启动实际 `morde-pc`，窗口显示已有长文章会话；本轮没有重新发送请求。服务端构建号未核实，本机没有 Cloud DSH/Guardian 运行端点，故客户端观察不算当前工作区的 Task E2E。修复只在本地，没有部署或修改远端服务；没有使用普通用户 Web 或 iOS 代测。明确长文章请求能否由新 Task 检索并给出带来源答案仍归 M10-03/M10-06 验收。

### M10 模型请求摘要转发修复（2026-11-23）

- **根因：**只读核对测试服务器日志，截图所示 Task 在 16:46:38 因 `dsh model request digest is invalid` 停止，随后心跳与活动不匹配。服务端账号 Runtime 用 Go JSON 重编码嵌套请求，特殊字符的字节表示改变，导致与 Node DSH 计算的原始 SHA-256 不一致。服务器源码提交和对应文件哈希与本地修复前一致。
- **修复：**转发任务、会话路由和结果审核帧时保留每个 JSON 值原始字节；审核阶段也对原字节校验。保留消息身份、请求形状和摘要校验，不放行篡改的请求或工具参数。
- **验证：**`TestAccountAgentRuntimePreservesModelRequestBytes` 覆盖特殊字符、长文本、任务工具参数、路由、审核及错误摘要；`TestCloudDSHExecutorAcceptsLongRequestWithSpecialCharacters` 通过真实 Node DSH 和完整 Executor 验证请求到模型网关。`TestAccountRuntimePostgresAndRealNodeContinueAfterFirstTaskContextEnds`、`TestAccountRuntimePostgresAndRealNodeRecoverAfterManagerRestart` 在本机 PostgreSQL 和真实 Node DSH 进程下通过，验证长文本原文、摘要及重启恢复。1 MiB 搜索/读取、长文章路由聚焦测试和 PostgreSQL 长消息 manifest/来源校验测试通过。
- **边界：**实际 PC 窗口仍连接未部署修复的测试服务；本机缺少独立 DSH Docker/Guardian，未完成从 PC 发送长消息到最终回复的验收。未上传文件、未部署或修改服务器。`make test race cover`、`go vet ./...`、`make generate` 和 worker 增量 lint 通过；全量测试未设置 PostgreSQL 集成环境，除上列定向数据库验证外相应用例跳过。完整 `make lint` 仍有仓库既存的 24 项问题，均未指向此次修改文件。

### M02/M10 长文在已有任务时分类失败（2026-11-23）

- **现场证据：**只读测试服务日志，17:06 的长消息分类及一次修复分类均输出非法结果，各 187 字节；消息进入等待用户澄清。只读数据库确认该消息约 36 KiB，与此前任务的原文 SHA-256 相同，前一任务处于 `waiting_user / dsh_recovery_unresolved`，同会话另有等待中的任务。未读取或记录模型输出正文。
- **本地修复：**保留消息原文 ID、长度及 SHA-256；存在其他 Task 时，明确且独立的长文章分析仍能作为新工作路由。请求涉及任务控制、续接、发送或其他不明确内容时继续澄清；同授权、同执行范围且原文相同的未结束任务给出检查与明确重新开始的提示，避免静默重复执行。只有前缀明确要求重新开始才设置 `explicit_new`，正文内的指令不触发此标志。
- **验证：**app 和 worker 整包测试、聚焦竞态测试通过，覆盖有效误分类、两次非法分类、已有任务、前序和引用边界、否定及正文指令。`TestLongArticleFallbackKeepsInterruptedDuplicateAndRoutesIndependentRequest` 在本机 PostgreSQL 验证旧任务状态不变、独立长文的原文和新 Task、明确重做；`TestH01LongExactDuplicateStillLinksToOriginalRoute` 保留正常去重。存储层、分类器和 worker 的判定均验证了正文中的重做文字不会视为用户指令；相关变更增量 lint 与 `go vet` 通过。
- **边界：**现有服务器日志和数据库仅只读检查，本轮没有部署、上传文件或修改服务器。实际 `morde-pc` 连接的服务尚未运行本轮改动，未验证 PC 到真实模型最终回复；模型为何返回非法结果目前没有正文证据，不能断言具体原因。

### PC 任务详情移除绑定入口与当前进展（2026-11-23）

- **实现：**删除任务详情中的下一条消息绑定按钮、当前进展区及输入框中的绑定提示，同时清理对应选择状态和新消息路由字段。保留旧版本 outbox 中已保存消息的目标字段与重试，以及任务工作项、失败提示和事件重连。
- **验证：**Portal `Assistant.test.tsx` 和 `message-outbox.test.ts` 共 214 项、`npm run typecheck` 通过；本机启动 `make pc` 和独立的 PostgreSQL/HTTP 合成服务，在真实 PC 发送合成测试消息并打开运行中的任务详情，确认不再出现绑定按钮或当前进展区，“停止此任务”和工作项仍可访问；推进为失败后仍显示失败提示。合成服务验收通过并清理临时数据库与 PC profile。
- **Lint：**`npm run lint` 未通过，报告既有 9 项错误和 2 项警告；单独比较修改前后的 `Assistant.tsx`，均为同样 5 项 `react-hooks/refs` 错误和 1 项依赖警告，`Assistant.test.tsx` 无问题。
- **边界：**没有访问远端服务或发送文件。PC 移除手动绑定入口后，相似任务的自然语言接续仍需单独验收；本次不改变 iOS 或服务端的任务引用协议。

### M10 长消息搜索出处与 checkpoint 回归（2026-11-23）

- **实现：**长消息搜索结果为每段摘录提供全局 rune 起止范围及实际覆盖页的页码、rune offset 与 SHA-256；因此命中词或展示片段跨 canonical 页边界时，来源信息覆盖两页。工具定义数达到模型上限时，保留 Morde 当前消息搜索工具，不为塞入可选 MCP 定义而移除它。
- **恢复：**搜索 checkpoint 重放会重新读取并校验所有源页及全文 SHA-256，校验结果未变后直接复用 checkpoint，不重复写 Task 进度或结算工具调用；允许缺少新增出处字段的旧格式 checkpoint 在同一验证条件下安全恢复。篡改 checkpoint 或源页都失败关闭。
- **验证：**`TestCloudDSHCurrentMessageSearchCitesCrossPageExcerptAndReplaysCheckpoint` 覆盖多字节 UTF-8 前缀、跨页命中、精确摘录重建、两页哈希、当前/旧 checkpoint、篡改拒绝及无重复副作用；`TestCloudDSHCurrentMessageSearchFindsOneMiBAnchorsWithinBoundedOutput` 另核对 1 MiB 分散命中的范围和页引用。`TestSelectedMCPDefinitionsDoNotDisplaceCurrentMessageSearch` 验证工具上限场景。定向用例通过；`go test ./internal/app ./internal/worker -count=1`、`go vet ./internal/app ./internal/worker` 和 `git diff --check` 通过。
- **边界：**本机未发现 Cloud DSH/Guardian 运行端点，当前 Electron 进程没有可操作窗口；本轮未从 PC 发送消息。修改仅在本地，未部署或修改远端，M10-03/M10-06 PC 端到端仍待验收。
- **长文章路由失败复核（2026-11-23）：**用户最新 PC 截图仍显示长文章请求收到“当前请求内容只显示了有界预览”提示。只读数据库找到正文开头与截图一致的消息（36,084 UTF-8 字节），最终路由为 `waiting_user`、无 Task ID，存在两次分类调用；17:06:59 Portal 日志记录 `invalid_model_output`（187 字节）。数据库中该消息的持久化助手回复是“分类暂时不可用，请说明是继续上一个任务，还是开始一个新任务”，与截图文案不同，因此不能断定截图展示的是这条消息的同一次回复。Portal 于 17:05:25 CST 启动，`/opt/morde-src` HEAD 为 `5b3dc07`，与本地 HEAD 相同但未包含当前工作区未提交的路由兜底修复。线上请求未创建 Task 已确认；本地 app/worker 路由回归通过。远端未修改或部署任何文件；本地修复仍需在实际 PC 上、接入对应新服务版本后做端到端复验。

### M09 iOS 原生 Task/MCP 恢复验收尝试（2026-11-23）

- **执行：**在新建的隔离 iPhone 17e 模拟器运行 Morde UI 测试构建，并尝试 Morde 本地 Task retry UI 用例及既有 `MinisUITests/MIFWorkItemAcceptanceUITests.testRetryableTaskStepSubmitsOnceAndRefreshesSameRevisionTaskAndEvents`。
- **结果：**两条原生 UI 路径都在本地合成登录夹具处遇到 `NSURLErrorDomain -3003`，未进入已登录任务页，也没有执行任务详情或重试按钮断言。独立 Go 夹具观察到登录与 client-login 请求，但 `messages=0`、`replies=0`，未创建合成 Task。因此不能将本次 iOS Task/MCP 交互记为通过或功能失败；这是登录/本地 URL fixture 的阻塞，原生业务验收仍待完成。此前 `MIFTaskViewsTests.testUnresolvedRecoverySummaryShowsOnlyLastConfirmedWork` 等投影规则测试通过，只证明展示投影规则，不替代本次 UI 流程。
- **构建与清理：**Morde UI 测试目标的 `xcodebuild build-for-testing` 编译成功。停止并删除本轮新建的 PostgreSQL 容器和 iPhone 模拟器，清理含测试 token 的临时目录；没有访问测试网站或远端主机、没有调用 Provider/MCP、没有使用用户提供的凭据或 API key，也没有上传文件。

### M03 并发派发与协调本地实施验证（2026-11-23）

- **实现：**在现有 DSH 上支持 root → 协调员 → worker 的持久两层委派，限制最大深度、继承并收窄工具权限，模型失败分类后回传协调员；任务并发预算仅在明确“模型尚未派发、并发槽位不足”时以原调用身份等待重试。worker 模型回合可以并行，工具 Broker 仍串行。取消指定子树不影响兄弟 Task；确认 Agent 进程树停止并重启后，未知副作用不能重放。
- **PostgreSQL + DSH 真链路：**本机临时 PostgreSQL 和真实 Node DSH 子进程下，五项 nested 回归通过：`TestCloudDSHNestedCoordinatorRunsIndependentWorkersConcurrently`、`TestCloudDSHNestedTaskCancellationLeavesIndependentTaskRunning`、`TestCloudDSHNestedWorkerFailureReachesCoordinator`、`TestCloudDSHNestedCompletedEffectIsNotRepeatedAfterRestart`、`TestCloudDSHNestedCancelledBackgroundWorkerDoesNotRestart`。覆盖模型调用屏障并发、身份/工具范围/深度隔离、兄弟 Task 隔离、失败逐级回传、确认完成副作用不重放，以及取消中的孙会话在恢复后落为 `unknown`。取消恢复与并发用例另通过 `go test -race`；`TestPostgresModelBudgetAndUnknownUsageFailClosed` 验证结构化预算失败标记及未知用量关闭。
- **本地回归：**在 `server/` 下运行 `go test ./internal/worker -count=1 -timeout=150s` 通过（70.273 秒）及 `go test ./internal/app -count=1` 通过；在 `runtime/morde-cloud-runtime/` 下运行 `node --test --test-concurrency=4 --test-reporter=dot test/*.test.mjs` 通过；Go 格式、Node 语法和 `git diff --check` 通过。整包 worker 回归发现一个旧断言未包含协调员新增的 DSH 工作项控制工具，已更新为验证新工具合同并重跑通过。
- **PC 入口边界：**`make pc` 成功构建并启动实际 Electron 客户端。本机服务配置指向已有远端地址；按本地开发边界，本次没有从客户端发送消息、调用远端 API、部署代码或上传文件。本机未运行 Portal/DSH/Guardian（没有 Lima 环境或 `127.0.0.1:7080` 服务）；再次运行 `.local/morde-local/start.sh` 明确提示预置 VM 缺失并拒绝创建空安装。因此 PC 上复杂 Task 进度、汇总结果、指定取消及重启恢复端到端仍待验收。不得将以上合成模型/工具的服务端证据记作真实 Provider/MCP/Host 或 PC 产品流程通过。
- **状态：**M03-01 至 M03-04 的服务端/Runtime 实施和本地回归完成；Morde 总流程图与 TODO 已同步。Muse 并发上限未知，独立外部工具操作未并行，真实 Provider/MCP/Host 与 PC E2E 仍待可用本地集成服务后验收。

### M03 实际 PC 服务端验收尝试（2026-11-23，未通过）

- **环境与入口：**用户确认测试服务已重新部署并授权使用。通过 `make pc` 启动当前工作区的实际 Electron `morde-pc`；PC 客户端已连接服务。全程只在 PC 里操作，没有用普通用户 Web 或 iOS。
- **第一次任务：**在新建旁聊发送仅包含两个字符串计数的纯文本协调任务。PC 任务详情出现 MAIN 工作项“核对任务恢复状态”，错误为 `The previous cloud task checkpoint could not be reconciled safely.`；只看到“子任务 A：统计 MORDE 字符数”处于进行中，主任务没有最终答复。为避免遗留这条无副作用任务，使用 PC 的“停止此任务”。之后 root 状态显示停止，子任务 A 状态为“待确认”，因此没有足够证据认定子任务已正常终结，也未看到 worker B、结果汇总或兄弟隔离。
- **第二次任务：**在另一个全新旁聊发送明确要求 root → coordinator → 两 worker 并行的纯文本任务。任务动态显示“Update task plan”已完成，但 MAIN 工作项“核对任务恢复状态”返回“模型服务未返回可确认的结果”，Task 进入停止状态，未创建任何 worker。
- **只读服务端排查：**`/opt/morde-src` HEAD `8489ed5` 与本地 HEAD `8489ed54` 一致；`morde-portal` 于 2026-11-23 19:09 CST 启动。`morde-dsh-guardian` 的启动时间为 2026-11-18 12:50 CST；当前 Host sandbox 镜像为 `morde-20261120-runtimefix3-amd64`，容器创建于 2026-11-20 02:58 CST。因而 Portal 重启不能证明 Guardian/Host 已更新到同一运行时版本；这只是排查线索，不是已证实根因。对 19:10 CST 之后 Portal、Guardian、DSH containerd 与该 sandbox 的日志只提取错误类别关键词，未匹配到可判定的错误类别；没有读取或保存原始日志/凭据。
- **结论与边界：**两次实际 PC 请求都未完成 nested dispatch，因此 M03-PC 不通过；现有证据只说明客户端能向服务端提交任务并显示任务工作项，不能证明当前部署的恢复检查/模型结果确认链路可用。待确认并对齐 DSH/Guardian/Host 部署且恢复检查成功后，从 PC 重跑双 worker 并发、主 Agent 汇总、指定取消与兄弟隔离及重启恢复验收。仅发送合成文本，未发送文件，未修改服务器、数据库或凭据。

- **iOS 原生 Task/MCP 重试交互复测（2026-11-23，通过本地 UI fixture；服务端闭环待验证）：**改用 ad-hoc 签名后，本地账号登录成功。原用例还暴露任务列表默认只显示前五项且旧测试没有展开“更多任务”；现已修正导航 helper，并在 `MIFTaskDynamicsStepDetailView` 增加资格受控的重试入口、提交时锁定、失败提示和接受后返回已刷新 Task 的行为。新 connector fixture 提供 `connector_rate_limited`、已过期 `retry_after_at` 和 `retryable=true`。`testConnectorRateLimitRetryFromTaskDynamicsDetailKeepsSourceAndAddsLinkedAttempt` 与 `testTaskStepRetryFailureIsShownAndRetryCanBeAttemptedAgain` 各 1/1 通过；成功用例断言接受后原失败步骤 `s0000007` 保留、新步骤 `s0000008` 出现。两条用例使用 iOS URLProtocol 本地合成 fixture，不访问真实服务端，因此只验收原生交互和刷新投影，不证明 iOS 到服务端/数据库的持久闭环；M09-06 继续进行中。最终限流重试用例与失败重试用例分别 1/1 通过；结果包：`/tmp/morde-m09-minis-signed-ui-final-20261123.xcresult`、`/tmp/morde-m09-minis-signed-ui-failure-20261123.xcresult`。

### S09-5 M09 持久恢复与安全重试补充回归（2026-11-23）

- **PostgreSQL 定向组：**在一次性 PostgreSQL 16 Docker 容器（仅绑定随机 `127.0.0.1` 端口）合并运行九个定向用例，`go test ./internal/store/postgres -run '^(TestPostgresMCPConnectorRateLimitStepRetryWaitsForExactLedgerEvidence|TestPostgresTaskStepRetrySuccessPreservesFailureAndEvidence|TestPostgresSameOwnerTaskEventPagesDoNotMix|TestPostgresTaskStepRetryMigration|TestPostgresTaskStepRetryConcurrentSameKeyCreatesOneAttempt|TestConversationRouteRetryAfterWaitSurvivesWorkerRestart|TestPostgresTaskModelUnknownUsageStaysReservedAcrossRecoveryAndReconcilesOnce|TestPostgresMCPRateLimitRetryRejectsUnsafeCurrentState|TestConversationRouteRetryAfterBeyondDurableHorizonFailsClosedInPostgres)$' -count=1 -timeout=8m` 通过（21.801 秒）。覆盖来源失败步骤保留与成功尝试关联、同账号不同 Task 的事件页隔离、Route Worker 重启后等待期限到达前不领取/到期仅恢复一次、Task 模型未知用量预留与一次性对账、撤权/预算耗尽/待审批/待澄清/取消/revision 过期均拒绝重试且不改持久状态，以及超持久期限的路由失败后新 Worker 不重派。另有 `TestCloudDSHMCPFinalTaskResultCommitFailureReconcilesWithoutRedispatch` 通过（`go test ./internal/app -run '^TestCloudDSHMCPFinalTaskResultCommitFailureReconcilesWithoutRedispatch$' -count=1`）；复用原连接器调用身份完成失败状态提交，连接器和后续模型请求均未重复。
- **投影缺陷修复：**精确且唯一的终止 MCP 账本证据现可独立投影 `RetryAfterAt`；Agent 停止收据只参与 `Retryable` 准入判定。等待尚未结束时显示截止时间但不允许重试；等待结束而 Agent 停止未确认时仍不允许重试。原有 `TestPostgresMCPConnectorRateLimitStepRetryWaitsForExactLedgerEvidence` 在合并定向组内通过。`taskDomain` 还补映射 `CurrentRevision`，以便真实 `ClaimNextTask` 返回并校验排队的 retry intent；成功重试集成用例通过。
- **Retry-After 超限边界：**模型响应头解析测试覆盖未来 HTTP 日期和超大整数；新增 PostgreSQL 用例从解析后的 `ModelClientError` 经 Gateway、Worker 验证路由保持失败且新 Worker 不再领取。两部分测试分层覆盖；没有将其描述为单一 HTTP 响应头到数据库的端到端测试。
- **M09 worker 定向回归（2026-11-23）：**此前受步骤 06 `TaskValidationReview` 编译错误阻断的 worker 检查现已恢复。当前工作区运行 `go test ./internal/worker -run '^(TestCloudDSHStepRetryRequiresThePinnedFenceAndConfirmedFailure|TestCloudDSHExecutorStopsAfterDurableTerminalToolAttempt|TestConversationRouteWorkerHandlesOnlyConfirmedBoundedRateLimits|TestConversationRouteWorkerInvalidOutputWithInterruptedDuplicateExplainsRecovery)$' -count=1` 通过（4 项，2.136 秒）；证明当前 worker 包可编译并通过这四项 M09 相关定向用例，不替代其它 Worker 或跨端验收。
- **iOS loopback UI 首轮尝试（后续由 S09-6 成功结果更新）：**`xcodebuild build-for-testing -scheme morde` 编译成功，包含 `testLocalPortalRetriesConnectorRateLimitFromNativeTaskDetail`。首次两次测试在 Xcode 读取 `MordeT03LongMessageResumeTemp` test plan 阶段失败，未执行 UI 用例；Go 本地夹具以 `messages=0 replies=0` 退出。`-showTestPlans` 可列出该方案，但当时 `xcodebuild test` 仍报无法读取；测试计划文件已恢复原内容和 `0644` 权限。该次结果仅说明最初的工具链尝试未进入业务断言；随后改用基础 `morde` scheme 的本地 loopback 验收已通过，当前状态见 S09-6。
- **iOS fixture 回归复测边界：**另用基础 `morde` scheme 请求未决 Task 入口、路由失败重试、超长消息不可原样重试三条原生 UI 用例。并行测试时 Xcode 测试 worker/模拟器 clone 未能启动；改为串行单条后，Simulator launcher 返回 `NSMachErrorDomain -308`（Mach IPC server died），测试未执行 UI 断言。中断的本地结果包已清理，专用模拟器已回到 Shutdown；此前通过的 fixture UI 结果仍按其原范围记录，不由本次失败重跑覆盖。
- **清理与边界：**一次性 PostgreSQL 容器及 Go 本地服务已停止；测试计划恢复；未访问用户提供的远端测试服务、没有调用真实 Provider/MCP、没有使用用户提供的密钥或凭据、没有上传文件。

### S09-6 iOS Task/MCP 限流重试本地服务闭环（2026-11-23）

- **范围与执行：**使用基础 `morde` scheme 在隔离 iPhone 17e Simulator 上运行 `MinisUITests/IOS04CloudAcceptanceUITests/testLocalPortalRetriesConnectorRateLimitFromNativeTaskDetail`，服务地址为 loopback；测试账号、活动 token、任务和连接器结果均由本地合成 fixture 生成。用户消息由 iOS 发到本地 Morde 服务，Go fixture 推进 `start`、`progress`、`fail`，随后从原生 Task 列表进入失败 Task 与 MCP 工作项详情并点击重试；Go fixture 最后查询本地 PostgreSQL。
- **结果：**`xcodebuild test` 退出码 0，xcresult `/tmp/morde-m09-ios-mcp-retry-loopback-navfix-20261123.xcresult` 为 1 passed、0 failed、0 skipped，UI 用例耗时 53.61 秒。原生界面中键盘遮住底部 Tasks tab，因此用现有导航抽屉打开任务列表；测试源已保留该可靠导航修正。Go `TestConversationBrowserAcceptance` 使用 `MORDE_BROWSER_ACTIVITY_SCENARIOS=mcp-retry` 对同一 run 作最终断言，通过（`ok morde/server/internal/store/postgres 177.098s`）。
- **持久状态断言：**Task 进入 `running`；原 MCP 来源步骤仍为 `failed/connector_rate_limited`；新重试步骤为 `queued`、`attempt=2` 且 `retry_of_step_id` 指向来源；只有一条连接器操作账本记录。该用例验证的是 iOS 原生操作 → 本地 Morde API/Worker → PostgreSQL 的合成闭环，不调用真实 Provider 或 MCP 连接器，也不覆盖消息路由重试、审批、中断、未知副作用对账或跨账号隔离。
- **首轮失败与清理：**先前通过临时测试计划注入环境的两次尝试被 Xcode test plan 读取错误拦截，fixture 收到 0 条消息；后续使用一次性本地 fixture 配置在基础 `morde` scheme 成功执行。临时测试配置、测试计划和包含临时值的 DerivedData 已还原/删除；测试文件只保留抽屉导航修正。停止并删除本地 Go/PostgreSQL fixture；只清理本轮启动的 iPhone 17e Simulator，没有访问用户提供的远端服务或数据库，没有调用真实 Provider/MCP，没有使用用户提供的凭据/API key，也未发送或上传文件。

### S09-7 iOS 原消息路由失败后显式重试闭环（2026-11-23）

- **首轮失败与缺陷定位：**使用新的本地 `route-retry` 合成场景，在原消息的路由分类调用返回超出 24 小时持久队列期限的限流错误。数据库已持久为 `failed/model_unavailable`、`route_attempt=1`、无 Task，但 iOS 没有显示重试按钮，首轮 UI 用例失败。排查发现个人会话 `messageResponse` 没有返回 `actor_id`；iOS 的 `canRetryProcessing` 要求消息归当前登录用户，因此真实 API 响应无法开放入口。
- **修复与验证：**个人会话消息响应现在包含已认证消息的 `actor_id`（可选字段，项目会话仍沿用其既有 ActorID 投影）；`TestConversationMessageAssociationResponseFieldsAreOptionalAndScoped` 增加 actor 字段断言。`go test ./internal/api -run 'TestConversationMessageAssociationResponseFieldsAreOptionalAndScoped|TestProjectConversation' -count=1` 通过；`go test ./internal/store/postgres -run '^TestBrowserActivitySelection$' -count=1` 通过；`TestProjectConversationMembersShareHistoryAndTasksKeepInitiator` 通过，并确认非成员读取 Task 事件返回 not found。
- **iOS 原生闭环：**基础 `morde` scheme 下运行 `IOS04CloudAcceptanceUITests.testLocalPortalRetriesRouteFailureFromOriginalMessageWithoutResending`，xcresult `/tmp/morde-m09-ios-route-retry-loopback-20261123-second.xcresult` 通过（1 passed、0 failed）。iOS 从同一失败原消息点击重试后收到本地合成回复；Go `TestConversationBrowserAcceptance` 最终通过（235.611 秒），PostgreSQL 断言原用户消息只有一条、无 Task、路由为 `routed` 且 `route_attempt=2`、首次模型调用为 `rejected`、重试模型调用为 `settled`、assistant 回复只有一条。即一次显式重试复用了原消息，没有重复提交消息。
- **边界与清理：**首轮失败结果包 `/tmp/morde-m09-ios-route-retry-loopback-20261123.xcresult` 保留为缺陷定位证据；修复后的通过结果包见上。Xcode 不传入此 UI runner 所需的 shell 环境变量，本次通过一次性本地 fixture 值运行后立即还原测试源码；源码没有保留本地账号、密码、端口或活动 token。临时 PostgreSQL 容器已停止删除，iPhone 17e Simulator 已关闭；未访问远端、未调用真实 Provider/MCP、未使用用户提供的密钥/凭据、未发送或上传文件。

### S09-8 iOS 未决恢复消息打开关联 Task 详情（2026-11-23）

- **验证：**在 iPhone 17e 模拟器运行 `MinisUITests/MIFWorkItemAcceptanceUITests/testUnresolvedRecoveryMessageOpensItsTaskDetails`。xcresult `/tmp/morde-m09-ios-state-label-pass-20261123.xcresult` 显示 1 passed、0 failed、0 skipped，用例耗时 48.99 秒。
- **断言：**原用户消息显示没有最终答复且结果未确认；显示最后确认工作；隐藏原始 Provider 错误；点击入口后进入目标 Task 详情，并核对 Task 标题。
- **边界：**这是本地原生 UI fixture，不访问 Morde 服务或 PostgreSQL，不验证服务端状态同步、跨设备一致性或审批/中断/未知副作用链路。

### S09-9 iOS Task 等待原因呈现与消息重试门禁（2026-11-23）

- **缺陷与修复：**只读审查发现 Task 动态列表/详情将非运行状态统一显示为“Task stopped”，使 `waiting_user` 审批、澄清和 MCP 未知结果看似已停止。`MIFTaskDynamicsPresentation.statusLabel` 现复用 `MordeTaskStatusPresentation` 的状态/等待原因本地化；动态列表、详情和 VoiceOver 状态标签使用相同原因。另补齐 `current_step` 的安全可读摘要回退，避免运行中的任务卡仅显示通用文案。
- **原生验证：**使用 iPhone 17e Simulator 串行运行 `MIFTaskViewsTests.testTaskDynamicsPinsRunningAndPreservesWaitingAndTerminalStatusReasons`、`MordeRegistrationUITests.testTaskDynamicsRowsKeepApprovalClarificationAndUnknownResultDistinct`、`MIFWorkItemAcceptanceUITests.testUnresolvedRecoveryMessageOpensItsTaskDetails`。xcresult `/tmp/morde-m09-ios-state-label-pass-20261123.xcresult` 显示 3 passed、0 failed、0 skipped。列表 UI 断言分别检查“等你审批”“等待你补充信息”“操作结果待核对”；未决恢复原消息保留结果未知提示、隐藏 Provider 原始错误、打开关联 Task，且没有“重新处理消息”的按钮。
- **夹具修正：**首轮 UI 断言发现未知结果项位于任务页第六项，超出每页五项限制；状态 fixture 调整为单页五个 Task 后复测通过。单测同时覆盖 `current_step` 摘要回退。
- **边界：**这组 UI fixture 不访问服务/PostgreSQL，不验证审批/澄清后服务端状态转换、断流与中断、未知操作对账或 PC/iOS 跨端一致性。首轮并行运行因模拟器克隆失败，第二轮因 XCTest worker 未启动而中断，均未进入有效断言；本节记录的串行复测为最终结果。

### S09-10 M09-03 模型用量未知跨 Gateway 重建（2026-11-23）

- **补充：**`TestPostgresTaskModelUnknownUsageStaysReservedAcrossRecoveryAndReconcilesOnce` 在第一次 Task Provider 请求留下 `unknown` 用量及预算预留后，重建 Model Connection Service 与 Model Gateway，再使用同一 Task fence、session 和 call ID 恢复。PostgreSQL 仍阻止第二次 Provider 派发，合成 Provider 调用数保持 1；管理员按可信用量对账后只结算一次，重建后的 Gateway 也不会因为没有可恢复响应而重放请求或伪造回答。
- **验证：**在 `server/` 执行 `go test ./internal/store/postgres -run '^TestPostgresTaskModelUnknownUsageStaysReservedAcrossRecoveryAndReconcilesOnce$' -count=1 -timeout=5m`，通过（`ok morde/server/internal/store/postgres 0.896s`）。
- **边界：**使用一次性本地 PostgreSQL 和合成 Provider；该用例重建 Gateway/模型连接服务，不是完整 DSH Worker、Runtime 或进程重启。该记录当时 MCP 丢回执尚由内存 Broker 与独立 PostgreSQL ledger 测试分开覆盖；后续组合验证见 S09-12。真实连接器、远程服务和客户端没有参与。

### S09-11 M09-01 异账号步骤详情与事件流 API 隔离（2026-11-23）

- **实现与断言：**扩展 `TestTaskStepDetailHTTPReadsAuthorizedEncryptedPostgresRecord`。拥有者仍通过 Task API 读到本人加密存储的工具详情；另一个已认证用户请求相同 Task/step 和 `/events` 时均返回 404，响应体不包含步骤输入或结果。
- **验证：**在 `server/` 执行 `go test ./internal/store/postgres -run '^TestTaskStepDetailHTTPReadsAuthorizedEncryptedPostgresRecord$' -count=1 -timeout=5m`，通过（`ok morde/server/internal/store/postgres 1.023s`）。
- **边界：**使用一次性本地 PostgreSQL 和合成身份；覆盖步骤详情与 Task event stream 的 API 隔离，不覆盖 PC/iOS 客户端入口或已派发操作失败后的恢复链路。


### S09-12 M09-03 PostgreSQL MCP 持久账本对账（2026-11-23）

- **覆盖：**`TestPostgresMCPBrokerReconcileUsesPersistentConnectorLedger` 先执行合成 MCP 连接器调用并将结果写入 PostgreSQL 操作账本，再注入 Task 结果提交失败，随后在同一 PostgreSQL Store 上重建 Broker 并按原 `call_id` 调用 `Reconcile`。成功分支恢复为成功且操作只派发一次、Task 成功步骤只结算一次；未知分支继续 `waiting_user/unknown`，保持同一账本状态且不重新派发。
- **验证：**与 S09-13 同一 PostgreSQL 16 定向组通过：`go test ./internal/store/postgres -run '^(TestPostgresMCPConnectorRateLimitRetryExecutesAndPersistsSuccess|TestPostgresMCPConnectorRateLimitStepRetryWaitsForExactLedgerEvidence|TestPostgresMCPRateLimitRetryRejectsUnsafeCurrentState|TestPostgresMCPBrokerReconcileUsesPersistentConnectorLedger|TestTaskStepDetailHTTPReadsAuthorizedEncryptedPostgresRecord|TestBrowserActivityOutcomeVerifyEndpoint|TestPostgresTaskStepRetryMigration)$' -count=1 -timeout=8m`，`ok morde/server/internal/store/postgres 18.962s`。
- **边界：**这是重建 Broker 后复用持久账本的本地合成集成，本用例不重启 DSH Worker/Runtime，也不使用真实连接器或远程服务。DSH Node 子进程重启恢复见 S09-15；完整 Go TaskWorker 服务进程重启仍待验收。

### S09-13 M09-06 hostless MCP 限流重试后成功（2026-11-23）

- **覆盖：**`TestPostgresMCPConnectorRateLimitRetryExecutesAndPersistsSuccess` 在无 Host Task 中先派发一次合成 MCP 调用并收到精确终止限流标记；核对 Retry-After 等待、Agent 停止收据、显式 retry intent、重新审批和新的调用身份后，第二次连接器派发成功。原失败步骤继续保留，新步骤的 `retry_of_step_id`、attempt、成功事件和连接器结果均写入 PostgreSQL；原操作账本为 failed，重试账本为 succeeded；再次 `Reconcile` 不增加第三次连接器调用。该用例覆盖 Hostless MCP 重试迁移 `00236_hostless_mcp_step_retry.sql` 的路径。
- **验证：**与 S09-12 所列 PostgreSQL 16 定向组一起通过（18.962 秒）。
- **边界：**使用本地 PostgreSQL、合成连接器和受控 Agent/checkpoint fixture，测试直接驱动 Broker/存储合同，不是完整 DSH Worker/Runtime 进程恢复，也不证明真实 Provider/MCP 或 PC/iOS 点击后一路执行到成功步骤。PC/iOS 点击到服务端接受 retry、Task 和持久步骤状态已分别有本地闭环证据。同期 `go test ./internal/app -count=1` 未通过，失败落在共享工作区的个人资料隔离提示断言（`cloud_dsh_personal_data_test.go:334`）；M09 定向 app 与 worker 用例通过，但不能据此称 app 包全量回归通过。

### S09-14 iOS MCP 限流等待期限 UI（2026-11-23）

- **验证：**iPhone 17e Simulator 串行运行 `MIFWorkItemAcceptanceUITests.testConnectorRateLimitRetryWaitShowsDeadlineWithoutRetryAction` 与同组回归，xcresult `/tmp/morde-m09-ios-retry-wait-20261123.xcresult` 显示 2/2 通过。fixture 将 `retry_after_at` 设为 2099；详情显示截止时间，且未出现重试按钮。
- **边界：**这是本地原生 UI fixture，只验证期限投影和重试按钮门禁，不验证服务端计时、真实限流或跨设备状态同步。

### S09-15 M09-03 DSH Node 子进程重启后对账恢复（2026-11-23）

- **场景：**使用一次性本地 PostgreSQL 与合成 MCP Provider，实际启动 `runtime/morde-cloud-runtime/bin.mjs` DSH Node 子进程。连接器成功结果已写入 PostgreSQL 操作账本后，测试注入器杀掉 Node 子进程；随后过期 Task/Runtime lease，启动新的 `TaskWorker` 实例，经持久队列领取同一 Task，并由新 Cloud DSH 执行器从持久 checkpoint 恢复；断言 Task lease 归属新 Worker。
- **断言：**MCP 操作仍为成功，Provider 调用数仍为 1（没有重派副作用）；模型调用数为 2（原工具调用与恢复后的续跑）；新的 checkpoint 前进且 Agent generation 增加。测试通过：`CH_TEST_DATABASE_URL=<一次性本地 PostgreSQL DSN> go test ./internal/worker -run '^TestCloudTaskMCPConnectorSurvivesNodeRestartWithoutRedispatch$' -count=1 -timeout=3m`，`ok morde/server/internal/worker 21.907s`。
- **边界：**该测试覆盖真实 DSH Node 子进程退出和新 Go `TaskWorker` 实例的 claim-loop/执行器恢复，但没有把 TaskWorker 作为独立服务进程杀掉重启；最终答复投递依赖生产 completion adapter，因此本测试不宣称 Task 最终交付完成。Provider 为本地合成服务，无远程连接器、外部 API 或用户凭据参与；临时数据库容器已停止并删除。

### S09-16 M09-05 客户端重开与服务恢复边界（2026-11-23）

- **测试代码：**扩展 `IOS04CloudAcceptanceUITests.testLocalPortalRetriesRouteFailureFromOriginalMessageWithoutResending`，加入失败原因脱敏、iOS 客户端关闭/重开后原消息只出现一次、失败原因与重处理入口恢复、重试复用原消息的断言。
- **验证结果：**`xcodebuild -project Minis.xcodeproj -scheme morde -destination 'generic/platform=iOS Simulator' ARCHS=arm64 ONLY_ACTIVE_ARCH=YES -derivedDataPath /tmp/morde-m09-ios-compile-only-arm64 CODE_SIGNING_ALLOWED=NO build-for-testing` 通过（`** TEST BUILD SUCCEEDED **`）。只编译测试目标，没有启动或操作 iOS 客户端；该结果不证明断言运行，也不作为 PC 交互验收。一次组合验收曾在新增 Swift 断言编译错误处停止，Go fixture 观察到 `messages=0`、`replies=0`，没有进入业务断言；修复后仅完成 arm64 构建，未重跑 UI 流程。
- **边界与状态：**M09-05 保持未完成。客户端进程重开、DSH Node 子进程重启、Go TaskWorker 服务进程重启是不同恢复场景。客户端重开后的普通用户交互必须通过实际 `morde-pc` 检查：原失败消息/原因/重处理入口只出现一次、关闭重开不触发自动重试、显式重处理仍复用原消息；服务或 Worker 重启另查 `available_after` 与路由尝试。测试未连接远端服务，没有修改远端数据；Go fixture 未创建消息或任务。

### S09-17 M09-05 实际 PC 失败路由关闭/重开恢复（2026-11-23）

- **路径：**使用 `make pc` 和隔离 `MORDE_TEST_USER_DATA` 登录一次性 loopback Morde 服务，在实际 PC 客户端发送一条固定合成消息。合成 Provider 首次返回超出持久等待期限的限流，PC 显示“消息处理失败，原消息已保留。”及“重新处理这条消息”按钮。
- **客户端重开：**通过应用菜单退出该隔离 PC 客户端，再以同一 profile 运行 `make pc`。重开后原消息、失败提示和重处理入口均恢复且各出现一次；PostgreSQL 在客户端退出前及重开后均为同一消息 `failed/route_attempt=1/task_id=NULL`，证明重开没有自动创建新路由尝试。
- **显式恢复：**从重开后的实际 PC 点击一次“重新处理这条消息”。PC 收到合成回复“本地验收：消息路由恢复成功。”；本地 Go fixture `GET /__morde_fixture/verify/route-retry` 返回 `status=verified`，其中核对一条原用户消息、一次 assistant 回复、原消息 `route_attempt=2`、首个模型调用拒绝且第二个模型调用结算、未创建 Task。`TestConversationBrowserAcceptance` 通过（`ok morde/server/internal/store/postgres 601.623s`）。
- **边界与清理：**本测试验证 PC 客户端关闭/重开，不验证服务/Worker 进程重启、iOS UI、Task/MCP 恢复或真实 Provider。只使用本地合成 Provider 和一次性 PostgreSQL；测试容器、PC 隔离 profile 和测试临时目录已清理，原有本机 PostgreSQL 容器未触碰。没有访问远端、使用用户密钥或上传文件。

### S09-18 M09-03 DSH Node 重启恢复复跑（2026-11-23）

- **操作与结果：**使用无数据卷的一次性 PostgreSQL 容器，端口随机分配且只绑定 `127.0.0.1`，运行 `cd server && CH_TEST_DATABASE_URL=<loopback disposable PostgreSQL DSN> go test ./internal/worker -run '^TestCloudTaskMCPConnectorSurvivesNodeRestartWithoutRedispatch$' -count=1 -timeout=5m`，通过（`ok morde/server/internal/worker 4.470s`）。该测试实际终止 DSH Node 子进程，再由新 `TaskWorker` 实例从持久队列和 checkpoint 恢复；连接器副作用只调用一次，成功账本、Task lease 与新 Agent generation/checkpoint 断言通过。
- **边界与清理：**临时容器已删除，事后核对原有容器仍在；未触碰已有数据库/容器，未访问远端或真实 Provider/MCP，也未使用聊天中提供的凭据、调用外部模型或发送文件。该复跑不覆盖承载 Go TaskWorker 的服务进程整体重启或客户端故障呈现。

### S09-19 M09-06 实际 PC 从显式重试到成功步骤（2026-11-23）

- **路径：**以一次性 loopback PostgreSQL 与 `TestConversationBrowserAcceptance` 合成服务运行实际 `make pc`，使用独立 `MORDE_TEST_USER_DATA`。PC 发送固定验收消息；fixture 推进 Task 到连接器限流失败。用户从任务侧栏打开失败 Task、进入 `mcp_call` 工作项并点击“重试失败步骤”。TaskWorker 领取同一 Task 后消费同一 retry intent；随后通过 loopback 控制 API 显式放行 `retry-success`，合成 Agent 将重试步骤和 Task 结果提交成功。
- **结果：**PC 刷新后显示 Task“已完成”、最终回复“本地合成连接器在用户显式重试后成功。”，原限流失败工作项仍保留，新 retry 工作项显示“已完成”。fixture `GET /__morde_fixture/verify/mcp-retry` 返回 `status=verified`、`task_status=completed`、`retry_step_status=succeeded`、`mcp_operation_count=2`。PostgreSQL 验收同时断言原 `connector_rate_limited` 失败步骤未覆盖、成功步骤以 `retry_of_step_id` 关联原步骤、两条操作账本分别为来源失败与重试成功且调用各一次。完整命令 `CH_TEST_DATABASE_URL=<loopback disposable PostgreSQL DSN> MORDE_BROWSER_ACCEPTANCE=1 MORDE_BROWSER_ACTIVITY=1 MORDE_BROWSER_ACTIVITY_SCENARIOS=mcp-retry MORDE_BROWSER_ACCEPTANCE_TIMEOUT=15m go test ./internal/store/postgres -run '^TestConversationBrowserAcceptance$' -count=1 -v -timeout=18m` 通过（测试 379.93 秒，包 380.606 秒）。
- **边界与清理：**该 E2E 覆盖实际 PC → Morde HTTP/PostgreSQL → TaskWorker → 本地合成 Agent 的成功闭环，不调用真实 DSH Node、Provider 或 MCP 连接器；不代表 iOS 点击后运行到成功步骤、真实连接器行为、Go TaskWorker 服务进程重启或审批/中断/未知结果双端同步。临时 PostgreSQL 容器和 PC profile 已删除，Go 测试临时数据库随测试清理；未操作其他 PC profile/数据库，未访问远端、使用用户提供的凭据或上传文件。

### S09-20 M09-06 iOS 原生 Task/MCP 从点击重试到成功步骤（2026-11-23）

- **夹具与环境：**一次性 loopback PostgreSQL 与 `TestConversationBrowserAcceptance` 合成服务；fixture 仅绑定 `127.0.0.1:49379`，只在选中 `mcp-retry` 时开放 `/__morde_fixture/bootstrap/mcp-retry`，动态提供临时测试账号和控制 token。iOS Simulator 通过实际 Morde 原生客户端连接本地服务；未使用用户提供的远端地址、账号、服务器密码或模型 API key。
- **客户端路径：**`IOS04CloudAcceptanceUITests.testLocalPortalRetriesConnectorRateLimitFromNativeTaskDetail` 由原生客户端登录、发送固定验收消息，从任务列表打开限流失败 Task 和 MCP 工作项，点击“重试失败步骤”；用 fixture 等待 TaskWorker 领取 retry intent 后放行 `retry-success`。界面断言 Task 显示已完成、重试工作项显示成功摘要，再返回确认原限流工作项仍显示失败且保留。
- **结果：**`xcodebuild test -project clients/nanoMuse/android/src/ios/Minis.xcodeproj -scheme morde -destination 'id=7F9C6DEB-F1EC-402D-9790-120C76B48D1F' -derivedDataPath <temporary> -resultBundlePath /tmp/morde-m09-ios-retry-success-ios-25339.xcresult -parallel-testing-enabled NO -only-testing:MinisUITests/IOS04CloudAcceptanceUITests/testLocalPortalRetriesConnectorRateLimitFromNativeTaskDetail` 通过；xcresult 为 1 passed、0 skipped、0 failed。Go 命令 `cd server && CH_TEST_DATABASE_URL=<loopback disposable PostgreSQL DSN> MORDE_BROWSER_ACCEPTANCE=1 MORDE_BROWSER_ACTIVITY=1 MORDE_BROWSER_ACTIVITY_SCENARIOS=mcp-retry MORDE_BROWSER_ACCEPTANCE_TIMEOUT=15m MORDE_BROWSER_ACCEPTANCE_LISTEN_ADDR=127.0.0.1:49379 go test ./internal/store/postgres -run '^TestConversationBrowserAcceptance$' -count=1 -v -timeout=18m` 通过。fixture/PostgreSQL 核对 Task 为 completed、重试步骤 succeeded、来源 `connector_rate_limited` 步骤仍失败且由 `retry_of_step_id` 关联、两条操作账本分别保留失败和成功且没有重复派发。
- **夹具修正与误跳过排除：**当前 Xcode 不会把普通 scheme/`xcodebuild` shell 环境变量传入该 XCTest，先前退出码为 0 的尝试在 xcresult 中为 0 passed、1 skipped，未计作通过；test-plan 变体因 Xcode 无法读取计划也未进入业务断言。为此 fixture 增加可选 loopback 监听地址和仅限已选场景的 bootstrap，UI 测试直接从本机取得动态凭据。测试后已删除一次性 PostgreSQL 容器、token/log 临时目录、DerivedData 并关闭本轮 iPhone 17e Simulator；临时 scheme 已逐字节恢复，临时 test plan 已删除。未访问远端、真实 DSH、Provider 或 MCP 连接器，没有上传文件。
- **覆盖边界：**该测试覆盖实际 iOS 点击入口 → Morde API/PostgreSQL/TaskWorker → 本地合成 Agent 成功的闭环，不证明真实 DSH/连接器、客户端重新审批、Go TaskWorker 服务进程整体重启或审批/中断/未知结果的双端同步。M09-06 继续开放。

### S09-21 M09-05 iOS 失败消息关闭/重开后显式恢复（2026-11-24）

- **环境：**一次性 loopback PostgreSQL 与 `TestConversationBrowserAcceptance` 的 `route-retry` 合成场景，服务只监听 `127.0.0.1:49379`。被选中的本地场景通过 loopback bootstrap 提供动态测试账号与控制 token；iOS 使用实际原生 Morde 客户端。
- **客户端路径：**iOS 发送固定验收消息后，合成路由第一次返回超过 24 小时持久队列期限的限流错误。界面显示安全失败原因与“重新处理”入口，不显示原始 `rate_limit_exceeded`。终止并重开 iOS 客户端后，原失败消息只出现一次，同一显式重试入口恢复，且重开本身没有发起新尝试；点击入口后收到本地合成回复。
- **结果：**`xcodebuild test -project clients/nanoMuse/android/src/ios/Minis.xcodeproj -scheme morde -destination 'id=7F9C6DEB-F1EC-402D-9790-120C76B48D1F' -derivedDataPath <temporary> -resultBundlePath /tmp/morde-m09-ios-route-restart-33337.xcresult -parallel-testing-enabled NO -only-testing:MinisUITests/IOS04CloudAcceptanceUITests/testLocalPortalRetriesRouteFailureFromOriginalMessageWithoutResending` 通过，xcresult 为 1 passed、0 skipped、0 failed。完整 `TestConversationBrowserAcceptance` 也通过；PostgreSQL 核对原用户消息只有一条、无 Task，最终 `routed/route_attempt=2`，首次模型调用 `rejected`、显式重试调用 `settled`，assistant 回复只有一条。
- **边界与清理：**覆盖 iOS 客户端进程关闭/重开，不代表 Go 服务/TaskWorker 进程重启；该场景使用本地合成路由模型，不连接真实 Provider。一次性 PostgreSQL、fixture token/log、DerivedData 已清理，专用 iPhone 17e Simulator 已关闭；未访问远端、未使用用户提供的凭据/API key 或上传文件。

### S09-22 Go TaskWorker 进程终止后的持久队列恢复（2026-11-24）

- **实现：**新增 `server/internal/worker/task_worker_process_restart_postgres_integration_test.go`。父测试在隔离 loopback PostgreSQL 数据库提交合成 Task，启动独立 Go 测试子进程运行真实 `NewTaskWorker`；首进程领取 Task 并阻塞后由父进程终止，等待数据库中的租约自然过期，再启动第二个子进程从同一持久队列领取并完成同一 Task。
- **结果：**新进程握手确认 Worker ID 与 lease version 前进；最终 Task 为 `completed`，`CommitTaskProgress` 持久化的结果与唯一一条 `task.result` 事件一致，完成后租约按状态合同清空。定向组合命令 `CH_TEST_DATABASE_URL=<loopback disposable PostgreSQL DSN> go test ./internal/worker -run '^(TestTaskWorkerProcessRestartRecoversClaimedTask|TestCloudTaskMCPConnectorSurvivesNodeRestartWithoutRedispatch)$' -count=1 -timeout=180s` 通过（8.738 秒）；`go test ./internal/store/postgres -run '^TestPostgresClaimNextTaskIsExclusiveAcrossStores$' -count=1 -timeout=120s` 通过（0.668 秒）。
- **边界与清理：**测试使用测试二进制子进程，不是生产 `portal` server 的完整启动装配验收；也不验证 MCP 未知副作用的 checkpoint/ledger 对账，或 Provider route `available_after` 跨 Worker 重启等待与客户端呈现。一次性 loopback PostgreSQL 容器已停止并删除；未访问远端服务、真实 Provider/MCP、用户凭据/API key 或上传文件。

### S09-23 Provider 限流等待跨 Go Worker 进程重启（2026-11-24）

- **实现：**新增 `server/internal/store/postgres/conversation_route_retry_after_process_restart_integration_test.go`。首次 Go 测试子进程运行真实 `ConversationRouteWorker.RunOnce`，通过本地合成 Provider 产生 5 分钟 Retry-After 或 48 小时超限；结束进程后，第二个独立 Go 测试子进程连接同一隔离 PostgreSQL 数据库检查并尝试领取。
- **结果：**5 分钟分支保持 `pending`，`available_after` 与重启前精确相同且仍在未来；重启 Worker 未领取路由、未调用模型且未增加 `route_attempt`。48 小时分支保持 `failed`，原因和尝试号不变，重启后也没有重派。新旧 Worker 进程测试与既有同进程等待/超限测试一起通过：`CH_TEST_DATABASE_URL=<loopback disposable PostgreSQL DSN> go test ./internal/store/postgres -run '^(TestConversationRouteRetryAfterWaitSurvivesGoWorkerProcessRestart|TestConversationRouteRetryAfterBeyondDurableHorizonStaysFailedAcrossGoWorkerProcessRestart|TestConversationRouteRetryAfterWaitSurvivesWorkerRestart|TestConversationRouteRetryAfterBeyondDurableHorizonFailsClosedInPostgres)$' -count=1 -timeout=180s`（11.092 秒）。
- **边界与清理：**验证边界是 ConversationRouteWorker 的 Go test-binary 进程重启和本地合成模型，不启动生产 `portal` server，不覆盖真实 Provider HTTP 头解析或重启后的 PC/iOS 页面读态；同进程到期 claim 仍由既有集成用例覆盖。一次性 loopback PostgreSQL 容器已停止并删除；没有连接远端服务或使用用户提供的密钥、密码、API key，也没有上传文件。

### S09-24 M09-04 同一未知结果 Task 的 PC/iOS 实际双端读态（2026-11-24）

- **夹具与一致性门禁：**在 loopback 本地服务和一次性 PostgreSQL 中创建合成 `recovery-unknown` Task。验收门禁分别要求实际 PC 的会话 cookie 与 iOS 的 Bearer 凭据读取同一 Task；两次 Task 详情快照必须都为 `waiting_user/dsh_recovery_unresolved` 且 Task ID 相同，否则 fixture 不接受通过。
- **实际 PC：**使用隔离 profile 启动 `make pc` 并从 PC 客户端发送夹具任务。任务卡显示“任务已中断，Agent 尚未返回最终答复，执行结果未确认。”和最后确认工作“合成文字处理完成”；Task 详情显示等待用户处理，保留前序成功步骤和当前未知结果步骤。服务端记录到对应 Task 的已认证 PC 详情读取。
- **原生 iOS：**`IOS03SimulatorAcceptanceUITests/testRecoveryUnknownFromSharedLocalPortalIsVisibleOnNativeIOS` 通过实际 iOS 客户端读取同一账号、同一 Task；核对 Task 详情状态、未知步骤、原消息卡状态与最后确认工作，确认原消息入口能打开同一 Task，且不显示消息路由重试或审批按钮。测试最后调用 fixture 验收门禁，后端确认 PC 与 iOS 的 Task ID 和持久状态一致。
- **验证结果：**完整本地 `TestConversationBrowserAcceptance` 的 `recovery-unknown` 场景通过（505.58 秒），命令为 `CH_TEST_DATABASE_URL=<loopback disposable PostgreSQL DSN> MORDE_BROWSER_ACCEPTANCE=1 MORDE_BROWSER_ACTIVITY=1 MORDE_BROWSER_ACTIVITY_SCENARIOS=recovery-unknown MORDE_BROWSER_ACTIVITY_CROSS_CLIENT=1 MORDE_BROWSER_ACCEPTANCE_TIMEOUT=12m MORDE_BROWSER_ACCEPTANCE_LISTEN_ADDR=127.0.0.1:49379 go test ./internal/store/postgres -run '^TestConversationBrowserAcceptance$' -count=1 -v -timeout=15m`（在 `server/` 下执行）；`TestVerifyRecoveryUnknownClientSnapshots`、`TestBrowserActivitySelection`、`TestBrowserActivityOutcomeVerifyEndpoint` 定向 PostgreSQL 用例通过。原生 UI 命令：`xcodebuild test -project clients/nanoMuse/android/src/ios/Morde.xcodeproj -scheme Morde -destination 'id=AB81F259-8250-48C1-903F-D1F0CBC239A1' -derivedDataPath /tmp/morde-m09-shared-recovery-derived -resultBundlePath /tmp/morde-m09-shared-recovery-ios-v3.xcresult -parallel-testing-enabled NO -only-testing:MordeUITests/IOS03SimulatorAcceptanceUITests/testRecoveryUnknownFromSharedLocalPortalIsVisibleOnNativeIOS`，1 项通过、0 失败。结果包：`/tmp/morde-m09-shared-recovery-ios-v3.xcresult`。
- **范围边界：**本地合成恢复状态，不调用真实 DSH、Provider、MCP、远端测试站或生产数据库；不覆盖审批、中断文本、授权失效、真实连接器、生产 portal/server 重启装配或其他故障链路。因此 M09-04 仍进行中，不能据此关闭 M09。

### S09-25 M09-04 同一审批等待 Task 的 PC/iOS 实际双端读态（2026-11-24）

- **夹具与结果：**使用 loopback Portal、一次性 PostgreSQL 和合成 approval Task。实际 `make pc` 客户端发送夹具消息后，任务动态卡显示等待用户；打开同一 Task 后显示“允许本次操作”和“拒绝”。原生 iOS 客户端用同一合成账号读取同一 Task，显示“等你审批”及相同的审批标题、对象、说明和操作入口。fixture 的 `/verify/approval` 要求 PC cookie 与 iOS Bearer 都读取同一 Task ID，且两边均为 `waiting_user/approval_required`，一致后才返回 200。
- **验证：**`TestBrowserActivitySelection`、`TestBrowserActivityCrossClientScenario`、`TestBrowserActivityOutcomeVerifyEndpoint`、`TestVerifyRecoveryUnknownClientSnapshots`、`TestVerifyApprovalClientSnapshots` 定向 PostgreSQL 用例通过。完整本地 `TestConversationBrowserAcceptance` approval 场景通过（187.19 秒，退出码 0）；首轮因未发送测试要求的 `STOP_FILE` 停止信号而超时，修正后复跑通过。原生测试 `IOS03SimulatorAcceptanceUITests.testApprovalWaitingFromSharedLocalPortalIsVisibleOnNativeIOS` 1/1 通过；结果包 `/tmp/morde-m09-approval-ios-v3.xcresult`。
- **边界：**没有点击批准或拒绝，所以不证明同 Task/checkpoint 恢复、调用身份复用或副作用恰好一次；也不覆盖断流文本、授权撤销、真实 DSH/连接器或生产 Portal 重启。只使用本地合成账号和 loopback 服务；临时数据库、隔离 PC profile、模拟器和 DerivedData 已清理，未访问远端或使用真实 Provider/MCP。M09-04 保持进行中。

### S09-26 M09-04.2 PC 取消流式回复后 iOS 读取同一中断消息（2026-11-24）

- **实现：**`MIFTaskDynamicsPresentation.statusLabel` 不再把 `cancelling` 映射成通用“执行中”。`running` 保持原标签；`cancelling` 按 `stop_request.status` 显示停止请求状态，并保留原有排序/颜色。单测覆盖停止请求 pending、已处理和状态缺失。
- **实际 PC 流程：**在隔离 profile 中通过 `make pc` 连接 loopback fixture，发送合成消息并推进到部分流式回复 `跨端活动验收：流式回复第一段`，然后从 Task 详情点击“停止此任务”。PC 重新打开会话后，同一条助手消息保留精确前缀并显示“回复已中断”。Task 为 `q0ljofxe`，assistant message 为 `m92r1o7r`，持久 `output_status=interrupted`；Task status=`cancelling`、`stop_request.status=pending`，UI 显示等待服务端确认。
- **原生 iOS 读回：**`IOS03SimulatorAcceptanceUITests.testInterruptedAssistantMessageFromSharedLocalPortalIsVisibleOnNativeIOS` 读取同一合成账号的记录，核对 Task ID、assistant message ID、精确文本与中断状态；Task 动态详情显示“正在停止，等待服务端确认”，原对话显示“回复已中断”。fixture `/__morde_fixture/verify/interrupted` 在认证 PC 与 iOS 客户端都读到相同记录后返回 HTTP 200。
- **验证结果：**一次性 PostgreSQL 上的完整 `TestConversationBrowserAcceptance` interrupted 场景通过，511.40 秒、退出码 0；原生 iOS UI 测试 1/1 通过，结果包 `/tmp/morde-m09-interrupted-ios-v5.xcresult`；`MIFTaskViewsTests.testTaskDynamicsPinsRunningAndPreservesWaitingAndTerminalStatusReasons` 通过，1 项、0 失败，结果包 `/tmp/morde-m09-minis-status-unit.xcresult`。数据库和 loopback proxy 已停止。
- **边界：**本条只覆盖 PC 发起取消后 PC/iOS 读取同一条部分回复；Task 保持 `cancelling`，并非服务端已确认终态取消。测试使用本地合成流且没有派发工具副作用；不覆盖 iOS 发起取消后实际 PC 读回、真实断流、未知副作用对账、真实 DSH/Provider/连接器、撤权或生产服务重启。M09-04.2 及 M09-04 整体继续进行中，待完成反向 iOS→PC 验收。

### S09-30 M09-04.1 PC/iOS 双向批准动作与对端完成态读回（2026-11-24）

- **实现与夹具：**本地 `approval-resume` fixture 记录精确 approval ID/version、CallID 和 request hash；批准后接续同一 Task，并检查唯一的批准响应、结果事件及 `conversation_result_sources` 来源链。来源必须绑定同一 Task、原用户消息、结果内容和结果事件序号；PC 与 iOS 最近一次已认证详情读取必须都为该 Task 的 `completed`，否则 fixture 不通过。iOS 原生状态断言按任务详情实际标识 `morde.taskDynamics.status` 查询。
- **PC 批准→iOS 读回：**实际 `make pc` 使用隔离数据目录登录 loopback fixture，发送“跨端活动验收：批准后继续任务”，从 Task 详情点击“允许本次操作”。PC 显示 `已完成` 与会话结果摘要。随后原生 iOS UI 用例 `testPCApprovedTaskIsVisibleAsCompletedOnNativeIOS` 读取同一 Task `q5rcnqfc`，fixture 以 HTTP 200 确认 PC 和 iOS 的最近终态快照与结果来源一致。
- **iOS 批准→PC 读回：**第二个隔离 fixture 中，实际 `make pc` 创建 Task `qov8v6ql` 并保持 Task 详情处于 `waiting_user/approval_required`。原生 iOS 用例 `testIOSApprovalResumesTheSameTaskAndPCReadsItsCompletedState` 点击批准，看到该 Task 完成；实际 PC 详情自动更新为 `已完成` 并显示结果摘要。fixture 核对两端均读取 Task `qov8v6ql` 的 `completed` 终态。
- **验证命令与结果：**定向用例 `go test ./internal/store/postgres -run '^(TestBrowserActivitySelection|TestBrowserActivityCrossClientScenario|TestBrowserActivityOutcomeVerifyEndpoint|TestVerifyApprovalResumeClientSnapshots)$' -count=1` 通过。完整 `TestConversationBrowserAcceptance` 在两方向分别通过（262.32 秒、205.27 秒，均退出码 0），使用 loopback PostgreSQL 和 `approval-resume` 场景。`xcodebuild build-for-testing` 成功；两条原生 UI 用例各 1 项通过、0 失败，结果包为 `/tmp/morde-m09-approval-pc-ios-v2.xcresult` 和 `/tmp/morde-m09-approval-ios-pc-v1.xcresult`。`git diff --check` 通过。

  ```text
  cd server
  CH_TEST_DATABASE_URL=<loopback disposable PostgreSQL DSN> MORDE_BROWSER_ACCEPTANCE=1 MORDE_BROWSER_ACTIVITY=1 MORDE_BROWSER_ACTIVITY_SCENARIOS=approval-resume MORDE_BROWSER_ACTIVITY_CROSS_CLIENT=approval-resume MORDE_BROWSER_ACCEPTANCE_TIMEOUT=12m MORDE_BROWSER_ACCEPTANCE_LISTEN_ADDR=127.0.0.1:49379 go test ./internal/store/postgres -run '^TestConversationBrowserAcceptance$' -count=1 -v -timeout=15m

  xcodebuild test -project clients/nanoMuse/android/src/ios/Morde.xcodeproj -scheme Morde -destination 'id=ED1D3DA1-5FCE-4B3B-9589-551F3A7DDE06' -derivedDataPath /tmp/morde-m09-approval-resume-derived -resultBundlePath /tmp/morde-m09-approval-pc-ios-v2.xcresult -parallel-testing-enabled NO -only-testing:MordeUITests/IOS03SimulatorAcceptanceUITests/testPCApprovedTaskIsVisibleAsCompletedOnNativeIOS
  xcodebuild test -project clients/nanoMuse/android/src/ios/Morde.xcodeproj -scheme Morde -destination 'id=ED1D3DA1-5FCE-4B3B-9589-551F3A7DDE06' -derivedDataPath /tmp/morde-m09-approval-resume-derived -resultBundlePath /tmp/morde-m09-approval-ios-pc-v1.xcresult -parallel-testing-enabled NO -only-testing:MordeUITests/IOS03SimulatorAcceptanceUITests/testIOSApprovalResumesTheSameTaskAndPCReadsItsCompletedState
  ```
- **校正记录：**首轮发现状态断言仍使用旧无障碍标识；另一个 fixture 断言把会话汇总回复错误地当作直接挂 TaskID 的 assistant message。已按实际详情标识修正 UI 断言，并改为检查持久来源账本精确绑定 Task、用户请求和结果事件；修正后两方向完整复跑通过。
- **范围边界：**本次使用 loopback 服务、一次性 PostgreSQL、合成 Model/Task 执行和无副作用审批 fixture，不访问远端服务/数据库或调用真实 Provider/MCP。此项验证双端交互和完成态读回，不代表真实 DSH checkpoint 行为；真实 DSH 同 Task/checkpoint/session 恢复及单次 Host 副作用由 S09-29 单独覆盖。拒绝/过期批准、等待期间撤权后的零派发与安全呈现、未知副作用对账、真实连接器和生产 Portal 重启仍待验收，M09-04.1 与 M09-04 保持进行中。

### S05 审批卡单次决策说明与本地回归（2026-11-23）

- **实现：**PC `TaskApprovalCard` 明确审批只覆盖当前展示的操作、拒绝后该操作不执行、批准只会继续尝试且不代表任务已完成；Review 详情弹窗可直接提交允许/拒绝。成功反馈区分“已允许本次操作”和“已拒绝本次操作”，同时不声称 Task 已完成。无可信 action-level 成本来源时仍显示“未知”。
- **本地验证：**`TaskApprovalCard.test.tsx`、`Reviews.test.tsx`、`Assistant.test.tsx` 定向组通过（236 项）；API/app/PostgreSQL 精确绑定、到期、并发、预算与 steer 定向用例通过；Portal `npm run build:pc` 和 `git diff --check` 通过。`TaskApprovalCard.tsx` 及组件测试的定向 ESLint 通过。扩展至完整 `Assistant.tsx`/`Reviews.tsx` 的 ESLint 检查仍在其他共享路由代码行触发 React Hooks/ref 规则错误，不计为整路 lint 通过。
- **实际 PC 观察：**使用隔离 profile 和 loopback 合成服务启动 `make pc`。先由夹具确认 Task 为 `waiting_user/pending`，再从 PC 待审批卡点“拒绝”；本地审批响应 POST 到达 API，Task 进入 `running`，卡片不再可操作。夹具没有模拟 Agent 消化拒绝后的回复；本轮最终因 5 分钟验收上限超时，因此只记实际 PC UI/响应观察，不计自动 E2E 通过。拒绝不派发由 `TestCloudDSHToolBrokerRejectedApprovalReturnsWithoutDispatch` 覆盖。
- **iOS 原生本地 UI（2026-11-23）：**`MIFApprovalViewsTests` 20/20 通过；iPhone 18 Pro Simulator（iOS 27.2）上的 `testApprovalInboxExplainsScopeAndRejectOutcome` 与 `testTaskDetailsHandleApprovalAndClarificationRequests` 分别通过。审批收件箱用例检查范围提示并提交拒绝；Task 动态详情用例检查披露缺失时显示未知成本、提交允许并看到非完成反馈，再提交澄清并确认刷新后请求消失。测试走 URLProtocol 本地合成 fixture，不是真实 API/Agent E2E。结果包：`/tmp/morde-step05-ios-approval-ui-final-v2.xcresult`、`/tmp/morde-step05-ios-detail-ui-final-v4.xcresult`。
- **iOS 修正：**Task 列表实际进入动态详情页，原先该页不展示审批/澄清；现已接入两类请求视图。审批卡父元素切换为包含式无障碍节点，保留卡片内容与动作按钮各自标识。模拟器记录到一条 `Invalid frame dimension (negative or non-finite)` SwiftUI runtime warning；两条最终聚焦 UI 用例均通过，warning 来源未定位。
- **边界（当时状态）：**该次审批卡验收尚未闭合全动作策略与独立账本；Hub target grant 不等于本次批准，未枚举 action class 继续保持 `unknown` / fail-closed。后续策略和账本覆盖见“S05-2 动作审批策略与独立账本覆盖”。未访问远端测试站/Host、未调用真实 Provider、未使用用户提供的密钥、未发送/上传文件。

### M06 产物内容读回与验证状态栅栏（2026-11-23）

- **实现：**验证 worker 现在只读取当前 Task 结果证据明确引用、绑定唯一成功来源调用的 Artifact 固定 Workspace 版本；读取前后检查 claim，按真实字节流校验长度和 SHA-256，最多读取 8 MiB/件、每次复核合计 16 MiB。仅将最多 4 KiB 的可读文本预览送入现有无工具 DSH 复核会话；超预算产物只提供元数据并标记未读，整文件不存入报告/数据库，二进制和截断预览不会作为完整内容证据。提交时复核 Task、结果事件、来源步骤、当前授权和 Workspace fence；当前 Workspace 文件内容或版本发生变化时，Task 投影和原会话回执不再展示旧 validation 结论。Portal 独立展示 `Task.validation`，与执行状态、ResultReview 分开。
- **通过的本地验证：**`cd server && go test ./internal/app -count=1`（40.044 秒）、`go test ./internal/worker -count=1`（156.091 秒）、`go test ./internal/store/postgres -count=1`（无 DSN 的包测试通过，数据库集成用例会跳过）；随后在一次性本地 PostgreSQL 16 容器（仅绑定 `127.0.0.1`）运行步骤 06 五个定向集成用例，覆盖迁移加载、claim/完成栅栏、内容证据绑定，以及正确当前文件为 PASS、文件内容修改后回到 pending，全部通过。Portal `npm --prefix web/portal test -- src/routes/Assistant.test.tsx -t 'shows Task validation separately|shows Task validation|unknown Task validation|waits for Task completion'`（7/7）；`make pc` 的 Portal、Workbench、Electron 编译阶段通过；`git diff --check` 通过。
- **客户端尝试：**使用 `MORDE_TEST_USER_DATA=/tmp/morde-step06-pc-profile`、本地 loopback acceptance fixture 再次运行 `make pc`；Portal、Workbench 和 Electron 编译完成，Electron 主进程及 helper 已启动，但 arc-cua 没有暴露一个可观察的独立窗口，应用列表仍只有原 `morde-pc` 窗口（其中显示先前中断的旧任务）。只中断了本次隔离启动，没有进入旧窗口、发送消息或创建合成 Task。实际 PC validation UI 业务流仍未验收；不能以组件测试或旧窗口观察替代。
- **本地回归边界：**上述本地实现与数据库回归未调用模型、用户提供的 API key、远端测试站或机器，也没有发送/上传文件。错误/正确内容对比、截断/超读取预算文件保持 pending、PC 来源显示及真实 DSH review session 场景仍待验证；后续云端 PC 尝试单独记录于下一节。

### M06 云端 PC 合成任务部分实测（2026-11-23）

- **入口与请求：**使用实际 `morde-pc` 连接用户指定的云端服务，在隔离旁聊提交合成文件创建及读回比较请求。没有通过普通用户 Web/iOS 操作，没有修改远端数据库，也没有上传本地文件。
- **云端版本：**只读核对 `/opt/morde-src` HEAD 为 `30dc339`、工作区干净，与本地 HEAD `30dc3399` 相同；Portal 执行文件 `/opt/morde/bin/portal` 修改时间 20:17:21，systemd 启动时间 20:17:52，源码提交时间 20:15:44。没有从二进制元数据独立确认构建提交，仅将源码与时间作为版本一致性佐证。
- **原 Task 观察结果：**PC 工作项详情显示 `file_write` 已完成、执行位置为“云端电脑”；Task `quny0r0t` 的 `Task.validation` 为“待验证”。任务卡显示中断且未返回最终答复；“核对任务恢复状态”为待确认，原因是模型服务未返回可确认的结果。随后用 PC 的 Workbench 只读观察确认 Task 状态“等待确认”、已确认事件序号 31、没有新事件且没有可显示的已核验产物。界面未展示写入正文、读回值或逐字比较。
- **后续尝试：**原旁聊的只读跟进被路由为“分类暂时不可用”，没有生成读回 Task。再次明确要求续接原 Task、只读且不重写后，Morde 要求指定目标 Task；随后在消息中明确指定 `quny0r0t`，仍收到“分类暂时不可用，请说明要操作哪个任务”。只读 Portal 日志在该时间段记录 1 条 `conversation route model output is invalid`（`failure_code=invalid_model_output`、187 字节、UTF-8 有效）；未读取原始模型输出，Worker 走澄清兜底，未确认新 Task/工具调用。另建隔离旁聊后，独立只读 Task 的 `Task.validation` 显示“待验证”；`file_find` 完成，`file_read` 失败（Host runtime definitive tool failure）。该请求跨越 Task 边界，不能作为原 Task 的读回证据，也不能判断原文件内容。
- **结论与边界：**只确认原 Task 写入工作项完成、验证状态仍 pending、Workbench 没有已核验产物；不证明写入内容正确或通过。未重放写入或删除结果未知的合成文件。Step06 PC 端到端验收及 M06-01–04 保持未完成；当前没有证据确认本地验证代码有缺陷，Task 等待确认使完整实测尚未闭合。
- **新增独立正向尝试（21:26 CST）：**在实际 PC 的新隔离旁聊请求创建合成文件 `morde-step06-validation-positive-20261123-b4d2f9.txt`（预期单行 `MORDE_VALIDATION_VALUE=43`）并从本 Task Workspace 读回逐字比较，服务端新建 Task `q9hzwtqd`。客户端显示“任务已中断，Agent 尚未返回最终答复，执行结果未确认；最后完成：处理文件”；只读 Portal 日志在 21:26:45 记录 `task execution stopped`。未取得文件是否写入、实际内容、读回值、比较结果或 Task 验证状态的可靠证据。为避免重复未知副作用，没有重试或清理该合成文件。此尝试不关闭 M06-01–04，也不足以确认代码缺陷。

### M06 云端 Task 复测与本地覆盖补充（2026-11-24）

- **云端版本：**只读核对 `/opt/morde-src` HEAD 为 `80ada17`、工作区干净；本地 HEAD 为 `80ada170`。未修改远端文件、数据库、账号或部署配置。
- **实际 PC Task：**隔离旁聊 Task `q803q5qw` 的 `file_write` 工作项成功；Task 详情显示 `Task.validation` 为“待验证”。Workbench 只读观察确认 Task `waiting_user`、事件序号 31、没有已核验产物；Portal 日志在 09:31:24 记录 `task_budget_exhausted`。新建的独立 Task `qo9tacuc` 也完成 `file_write`，但 verification 工作项为 `unknown`；只读数据库状态为 `waiting_user`，未生成 Task validation review 记录，Portal 日志在 09:37:23 同样记录 `task_budget_exhausted`。两者均没有读回正文、比较结果、最终 Task 结果或验证报告。不能将写入成功认定为验证通过。
- **环境干扰：**Task 执行期间 PC 前台切到另一个记忆验收页面并出现规则启用确认；取消了该提示，没有启用规则或修改设置。为避免影响同时进行的验收，没有继续在该 PC 窗口操作。
- **本地回归：**使用仅绑定 `127.0.0.1` 的一次性 PostgreSQL 16 容器，`CH_TEST_DATABASE_URL=<loopback DSN> go test ./internal/store/postgres -run '^TestPostgresTaskValidation' -count=1` 通过（45.575 秒）。`go test ./internal/app -run 'TaskValidation' -count=1`、`go test ./internal/worker -run 'TaskValidation' -count=1` 通过；Portal 的 validation 状态定向用例 7/7 通过。新增 Worker 用例以 4097 字节文本验证：服务端完整读回和摘要正确时，模型输入仍被截断到 4096 字节，`ContentComplete=false`，状态为 `artifact_content_partial`，不得以此作为内容 PASS。
- **结论：**本轮自动化验证通过并补齐了超预览边界回归，但远端两次 Task 均在验证完成前耗尽预算。M06-01–04 继续未完成；优先修复/配置可完成 Task 的执行预算与恢复后，再进行同 Task 读回、错误内容、真实 DSH 复核、撤权和并发栅栏验收。没有做服务器提额或数据库修改，没有读取、覆盖或清理结果未知的测试文件。
- **预算原因核对：**两条 Task 的模型额度均为 50,000；各自唯一一次 settled 模型调用预留约 40,298 / 40,273 token，实际用量约 10.4k。`server/internal/app/model_gateway.go:modelRequestInputTokenReservation` 将输入 UTF‑8 字节数逐字节计入 token 预留，`server/internal/store/postgres/model_usage.go` 先按预留做额度门禁、settle 后才回补实际用量。因此后续轮次仍可能因保守预留超出剩余额度而被拦截；这是由源码与账本推断，未取得失败请求本身的预留值。当前没有模型通用的精确预分词接口，不应降低预留系数或绕过 50,000 上限。修复需使用可验证的 provider/model token estimator，或安全减少重复提示/schema，并在部署后用至少两轮真实模型调用验证。

### S05-2 动作审批策略与独立账本覆盖（2026-11-23）

- **策略补齐：**按副作用类型明确逐次审批、固定只读 Task scope、Task+目标 scope 三类门禁，并在步骤 05 TODO 中逐类映射持久账本。Hub `command` 需同时具备当前 Task `computer.operate` scope 与目标设备 grant；target grant 不是逐次用户批准。每个 Hub 调用仍有独立 `task_hub_operations` 记录，由 operation key 稳定映射 CallID，绑定 Task/目标/授权版本、请求摘要、lease 和结果；prepare/dispatch 事务复核 Task 授权和目标有效性，目标端再复核 grant。Host `runtimeToolRisk` 的 moderate 类依赖当前 Task scope/Host fence；browser Enter/Backspace/Delete 以及 sensitive/未知 action 走逐次精确批准；外部 MCP 与 Workspace/media 写入绑定 approval。个人写入仅在 owner 的个人 Task 中按用户意图和目标修订执行，并在 Task 事件事务中记录 CallID/Mutation。Hub `file.put` 不暴露为 DSH 工具；未注册 action 拒绝。
- **本地回归：**`cd server && go test ./internal/app -run '^(TestRuntimeToolRiskTiers|TestRuntimeToolExecutorPrepareShowsBoundedSensitiveActionPreviewWithoutDispatch|TestCloudDSHHub|TestCloudDSHPersonal)' -count=1` 通过。分类用例确认 browser Enter/Backspace/Delete 为 sensitive、Tab/方向键为 moderate。使用一次性 PostgreSQL 16.15 容器（仅绑定 `127.0.0.1`、无数据卷）执行 11 项 Hub operation 幂等/目标复核、Host exact approval、MCP exact approval、Workspace publish approval/responder 与 Hub 执行事实定向集成用例，全部通过（47.364 秒）：

  ```text
  cd server && CH_TEST_DATABASE_URL=<loopback disposable PostgreSQL DSN> go test ./internal/store/postgres -run '^(TestPostgresHubTaskOperationIsIdempotentAndTerminal|TestPostgresHubTaskOperationRechecksTargetBeforeDispatch|TestPostgresApprovedTaskOperationBindingAllowsExactDispatchAndReplay|TestPostgresTaskOperationRequiresExactApprovedBinding|TestPostgresTaskOperationDispatchRejectsRevisionChangedAfterApproval|TestPostgresMCPConnectorApprovalBindingIsExactAndRecheckedAtDispatch|TestTaskWorkspacePublishMediaApprovalBindingIsExactAndRecheckedAtCommit|TestTaskWorkspacePublishHostlessWriteApprovalBindingRejectsMissingOrChangedReplay|TestTaskWorkspacePublishRequiresApprovalResponderAtCommit|TestTaskWorkspacePublishRejectsNonApprovedMediaBeforeReservationAndCommit|TestPostgresTaskValidationFactsTreatHubOperationAsExecution)$' -count=1 -timeout=10m
  # ok morde/server/internal/store/postgres 47.364s
  ```

- **格式与边界：**修改的 Go 文件 `gofmt -d` 无差异，`git diff --check` 通过。测试容器已停止删除；本轮未访问远端服务或 Host、未调用真实 Provider/MCP、未使用用户密钥，也未发送/上传文件。此记录只关闭 M05-05 的动作策略/账本映射；完整 PC/iOS + Agent E2E 仍未完成，执行类验证在无法证明审批覆盖时仍须保持 `unknown/pending`。

### S07 PC 任务状态文案与文本交付检查（2026-11-23）

- **实现：**PC Assistant 按服务端九种 Task 状态分别展示“排队中、执行中、等待你处理、正在暂停、已暂停、正在停止、已完成、失败、已取消”；未知状态显示“状态待确认”。任务详情徽标和任务卡无障碍名称共用同一映射，审批等待不会显示为已完成。
- **本地验证：**`npm --prefix web/portal test -- src/routes/Assistant.test.tsx` 通过（1 个文件、224 项）。`make pc` 中 Portal、Workbench、Electron 构建完成并启动实际客户端，退出码 0；Portal 构建只有既有 chunk size 提示。
- **结果事实合同实现：**`conversation_result_review.go` 在发布事务内调用新增的 `conversation_result_delivery_facts.go`，读取并锁定当前 Task 的审批、Host/MCP/Workspace/Hub/sandbox/file-fetch/batch/Task-step 账本。只有 Task 修订、CallID、工具名、approval ID/version/hash 精确绑定，审批为批准且操作账本为 `succeeded` 才标成功；过期、拒绝、错绑、陈旧绑定和未决状态不提升为成功。产物提示不暴露路径，说明需在 Task 详情打开并由授权接口重新检查可用性；回执超限时有界省略并提示。
- **隔离 PostgreSQL 验证：**`CH_TEST_DATABASE_URL=<isolated loopback disposable PostgreSQL DSN> go test ./internal/store/postgres -run '^TestConversationResult(DeliveryFacts|ReceiptPublishesExactApprovalFacts|ReceiptBoundsDeliveryFactFooter)' -count=1 -v` 通过（5 个顶层用例及子用例）；`go test ./internal/store/postgres -run '^TestConversation(Result|TaskResult)' -count=1` 通过（53.735 秒）。覆盖批准无回执、拒绝/过期、有无精确绑定、未知/派发状态、旧修订、产物路径不泄露、回执字符上限和结果聚合 replay。`gofmt -d`、`git diff --check` 通过。主 Agent 另行以隔离 PostgreSQL 复验 `go test ./internal/worker -run '^TestCloudDSHCompletionRaceRecoversPendingSteerOnSameSession$' -count=1 -timeout=8m`，通过（6.239 秒）。测试容器已停止并删除。
- **实际 PC 检查：**使用隔离 `MORDE_TEST_USER_DATA` profile 登录用户指定测试服务，在新旁聊发送一条纯合成文本验收请求；实际 `morde-pc` 收到请求指定的回复。测试账号服务端会保留这条测试旁聊；未操作主会话、未创建 Task、未调用工具/云端电脑、未上传文件。已退出测试客户端并清理隔离本机 profile。
- **边界：**Assistant 的 224 项定向测试含事件流断开后等待 Task snapshot 追平再重连，以及 event cursor 过期后回读消息历史并从 Task snapshot 恢复；这些是 Portal 自动化测试，不是实际客户端进程关闭/重开。实际 PC 检查只证明普通文本回复入口可用；未验证 Task 结果回执、审批/验证/失败状态在实际 Task 详情的显示、Task 执行期间断线重连或 iOS。该节首次记录时正向精确成功账本用例只覆盖 MCP；Host 与 Workspace 后续补验见“S07-2”。M07-01 仍受 M06-03 PC 验收依赖约束，M07-03 部分实现，M07-04 的实际 PC 断线恢复未验收。

### S07-2 Host 与 Workspace 精确账本正向覆盖（2026-11-23）

- **新增覆盖：**为 Host `task_operations` 与 `task_workspace_publish_receipts` 分别构造当前修订、当前 CallID/工具名、审批 ID/版本/哈希完全匹配且账本 `succeeded` 的本地 PostgreSQL 场景。两者都被结果回执标为“成功回执（精确绑定）”，补齐上一节仅 MCP 有正向成功样例的缺口。
- **验证：**一次性本地 PostgreSQL 16 容器（仅绑定 `127.0.0.1`）运行新增用例 `go test ./internal/store/postgres -run '^TestConversationResultDeliveryFactsAcceptExactHostAndWorkspaceReceipts$' -count=1 -v`，Host operation 与 Workspace publish 两个子用例均通过；再运行 `go test ./internal/store/postgres -run '^TestConversation(Result|TaskResult)' -count=1`，通过（56.043 秒）。
- **状态与边界：**M07-01 的服务端精确绑定账本覆盖已齐，仍按依赖关系等待 M06-03 的 PC 端到端验收；本次不验证实际 PC Task 详情、进程断线恢复、iOS/跨端或完整 Agent E2E。测试容器已停止并删除；只用本地合成数据，未访问远端服务/Host、未调用真实 Provider/MCP、未使用用户密钥、未发送/上传文件。

### S07-3 实际 PC 任务详情只读观察（2026-11-23）

- **观察：**用隔离 MORDE_TEST_USER_DATA 启动实际 morde-pc，登录既有测试环境并只读打开一条既有任务。任务状态显示“等待你处理”，验证状态显示“待验证”；工作项状态显示“状态待确认”，结果提示上次云端检查点无法安全对账。
- **结论：**实际 PC 可见上述待处理/待验证/未确认状态，但该任务不是本轮受控合成验收，且没有验证最终结果回执、成功/失败全状态映射或关闭重开恢复。因此不勾选 M07-03/04，也不替代 M06-03 验收。未创建任务、发送消息或上传文件；本轮客户端已退出。

### S07-4 本地合成 PC 交付与关闭重开验收（2026-11-23）

- **环境：**一次性 loopback PostgreSQL + `TestConversationBrowserAcceptance` 本地合成服务；使用 `make pc` 启动实际 `morde-pc`，隔离 `MORDE_TEST_USER_DATA`。场景为本地固定索引搜索、执行后失败、审批等待；没有真实 DSH/Provider、远端服务或外部连接器参与。
- **成功与恢复：**从 PC 提交搜索请求并打开 Task 详情，观察到执行进度；在 Task 执行中关闭 PC，夹具在客户端离线时完成同一 Task，服务端 verify 端点返回成功。使用同一 profile 重开 PC 后，原会话显示 Task 完成、工作项进度/完成和最终回复摘要，结果文本计数为 1。另发独立快速回复并在 PC 收到合成答复。
- **失败与审批：**PC 显示失败 Task 的“失败”状态、失败提示及失败工作项；审批 Task 显示“等待你处理”、审批操作组和允许/拒绝按钮。服务端 fixture 分别验证 `failed` 和 `waiting_user/pending/approval_required`，均成功。
- **执行与结果：**`cd server && CH_TEST_DATABASE_URL=<loopback disposable PostgreSQL DSN> MORDE_BROWSER_ACCEPTANCE=1 MORDE_BROWSER_ACTIVITY=1 MORDE_BROWSER_ACTIVITY_SCENARIOS=search,failed,approval MORDE_BROWSER_ACCEPTANCE_TIMEOUT=15m go test ./internal/store/postgres -run '^TestConversationBrowserAcceptance$' -count=1 -v -timeout=18m` 通过，耗时 469.53 秒。真实 PC 经 `make pc` 完成构建并从客户端入口参与验收；结果仅针对本地合成场景。
- **限制：**Task 验证仍为“待验证”，没有验证通过的文件内容证据。排队、未知执行结果、澄清、证据不可用、验证 PASS、审批详情视觉披露、同 Task steer 与完成提交竞争、iOS/跨设备及真实 Agent E2E 未覆盖；审批详情截图因系统屏幕录制权限不足未取得。不能据此关闭 M06-03 或勾选 M07-01–04。早期一次前台测试进程被结束信号中断，不计通过；后续完整重跑通过。测试容器、PC 进程、profile 和临时日志已清理。

### S07-5 本地合成 PC 澄清提问与自由对话验收（2026-11-23）

- **场景：**使用一次性 loopback PostgreSQL 和本地合成服务，`make pc` 启动实际 `morde-pc`，隔离 profile。PC 发送合成澄清请求后，fixture 依次推进 Task 开始、进度与澄清等待。
- **PC 界面：**Task 详情显示“等待你处理”、验证“待验证”、澄清问题“请告诉我应该把报告保存到哪个目录？”，并有回答输入框和“提交并继续”按钮。输入测试答案时按钮启用，随后清空；本轮未提交答案。
- **不阻塞独立对话：**澄清 Task 保持等待时，用户从同一会话发送独立快速回复，PC 显示“本地验收：快速请求直接回复。”Fixture verify 返回 `task_status=waiting_user`、`waiting_reason=clarification_required`、`clarification_status=pending`、`agent_acknowledged=true`。
- **验证结果：**`CH_TEST_DATABASE_URL=<loopback disposable PostgreSQL DSN> MORDE_BROWSER_ACCEPTANCE=1 MORDE_BROWSER_ACTIVITY=1 MORDE_BROWSER_ACTIVITY_SCENARIOS=clarification MORDE_BROWSER_ACCEPTANCE_TIMEOUT=15m go test ./internal/store/postgres -run '^TestConversationBrowserAcceptance$' -count=1 -v -timeout=18m` 通过，`TestConversationBrowserAcceptance` 218.583s。版本化回答、丢响应后复用幂等键、版本过期刷新、撤权后不误报成功等页面用例通过：`npm --prefix web/portal test -- src/routes/Assistant.test.tsx -t 'sends a trimmed answer for the exact versioned clarification request|reuses the clarification idempotency key after a lost response|refreshes after another device changes the clarification version|does not report a clarification response as successful after access is revoked'`（4 passed，220 skipped）。
- **边界：**实际 PC 未提交澄清答案；页面回答提交与错误恢复由自动化测试覆盖，未验证 DSH 在回答后继续执行。无真实 Provider/DSH、远端服务或文件传输参与。Unknown、排队、证据不可用、验证 PASS、iOS/跨设备仍待验；不关闭 M06-03 或 M07-01–04。首轮夹具核对时把澄清步骤误当作进度步骤，断言失败且未计为验收；修正引用后完整 PC E2E 通过。
- **复跑记录：**一次较早的定向重跑曾在编译阶段因共享验收文件中尚未定义的 `commitMCPRetrySuccessOutcome` 引用而失败，未进入测试断言。共享改动补齐该 helper 后，`go test ./internal/store/postgres -run '^(TestBrowserActivitySelection|TestBrowserActivityOutcomeVerifyEndpoint)$' -count=1` 通过（0.678 秒）。这两项定向用例通过不改变上述 PC E2E 的覆盖边界。

### S07-6 本地合成 PC 恢复检查点未知状态验收（2026-11-23）

- **环境与操作：**一次性 loopback PostgreSQL（`127.0.0.1:52371`）和 `TestConversationBrowserAcceptance` 本地 fixture；用 `make pc` 启动实际 `morde-pc`，隔离 `MORDE_TEST_USER_DATA`。在 PC 发送“跨端活动验收：恢复检查点无法确认”，fixture 依次推进任务开始、进度和恢复结果未知。
- **PC 观察：**主会话显示“任务已中断，Agent 尚未返回最终答复，执行结果未确认。”；打开任务详情显示“等待你处理”和“待验证”；打开“核对中断的执行状态”工作项显示“状态待确认”及“无法确认上次响应是否完整”。
- **后端核对：**fixture verify 返回 `status=verified`、`task_status=waiting_user`、`waiting_reason=dsh_recovery_unresolved`、`current_step_status=unknown`，确认没有伪造审批或澄清请求。定向 `go test ./internal/store/postgres -run '^(TestBrowserActivitySelection|TestBrowserActivityOutcomeVerifyEndpoint)$' -count=1` 通过；完整 `TestConversationBrowserAcceptance` 通过（261.66 秒；包 262.431 秒）。
- **修正与边界：**首轮停止于 fixture 通用 assistant 回复数门槛（等待态不产生最终回复，用户可见结果是 Task 状态）；将 `recovery-unknown` 从回复数要求中排除后，完整重跑通过。未知工作项使用 `progress` 类型，确保实际 PC 时间线可见。本地合成 DSH 恢复未决状态不证明真实 Runtime/DSH 恢复、工具副作用对账、验证 PASS、iOS/跨设备或 M06-03 完成；M07-01–04 继续保持未完成。一次性容器和隔离 profile 已清理。

### S07-7 本地合成 PC 排队状态验收（2026-11-23）

- **环境与操作：**一次性 loopback PostgreSQL、`TestConversationBrowserAcceptance` 合成服务和隔离 `MORDE_TEST_USER_DATA` 下运行实际 `morde-pc`。向同一会话提交两个活跃合成任务后提交第三个排队任务；未调用真实 DSH/模型 Provider、远端服务或外部连接器。
- **PC 观察：**“任务动态”面板中第三个任务显示“排队中”；完成一项活跃任务后，同一个任务自动进入运行态，合成执行完成后 PC 显示“已完成”及结果摘要。没有创建、读取或上传文件。
- **后端核对：**会话 Task 列表先返回队列 Task `queued`、两项活跃 Task `running`，释放并发槽后该 Task 为 `running`。本地 `/verify/search` 与 `/verify/queued` 均返回 `status=verified`，其中队列结果确认 `task_status=completed`、原 Task/用户消息/结果事件绑定且没有重复交付。`TestBrowserActivitySelection` 与 `TestBrowserActivityOutcomeVerifyEndpoint` 定向测试通过。
- **未通过与原因：**组合执行 `MORDE_BROWSER_ACTIVITY_SCENARIOS=search,stream,queued` 的完整 `TestConversationBrowserAcceptance` 未通过。search 完成后 queued Task 接替空闲槽，随后 stream 场景尝试创建可见流首段；服务端因会话仍有其他活动任务拒绝该首段，fixture 报 `visible stream could not start while other work was active`，最终 `stream` 未验证。队列单项的 UI 和后端核对已通过，但不能将该组合运行写成完整通过。后续 `merge,queued` 复跑因 PC 未接入新 fixture、未产生消息而停止，不作为验收证据。
- **边界：**本地合成场景不代表真实 Agent/工具副作用验证、验证 PASS、iOS/跨设备或 M06-03 完成；M07-01–04 保持未完成。临时 PostgreSQL 容器与隔离 profile 已清理。

### S07-8 交付状态、未核验成果与证据映射（2026-11-24；Portal 与部分 PC 验收通过）

- **实现：**PC Task 详情与动态列表按服务端值区分九种 Task 状态；已批准/拒绝操作的反馈继续与 Task 后续状态分开展示。对带有不完整 Workspace proof 的成果，Task 详情显示不可下载提示，隐藏成果标签、路径和下载入口；完整 proof 的成果仍提供授权下载入口。新增验证证据映射：Task 必须已完成且有最终验证判定，详情修订/结果事件需绑定当前 Task，结果全文 SHA-256 匹配后才显示 UTF-8 字节范围对应片段；来源消息需在当前会话载入且消息归属/序号匹配，工作项需绑定当前修订与序号，详情继续经既有授权 API 读取。非法引用只显示不可用状态；性能比较标记为未独立核实。
- **验证：**`npm --prefix web/portal test -- src/routes/Assistant.test.tsx` 通过，226/226；覆盖九种状态、混合/全未核验成果展示、当前结果 claim 到来源与工作项映射、摘要不匹配时隐藏片段/链接、旧修订和未来事件拒绝、无效 UTF-8 范围拒绝。`git diff --check` 通过。Assistant 全文件 ESLint 执行失败：当前 HEAD 未修改的侧栏布局代码仍有 5 个 `react-hooks/refs` errors 和 1 个 `react-hooks/exhaustive-deps` warning；这些错误不在本轮修改行内。
- **PC 验收：**使用本地合成 `TestConversationBrowserAcceptance`、response-only validation preview 和隔离 profile 启动实际 `morde-pc`。合成搜索 Task 完成后，PC 显示“验证未通过”、当前摘要绑定的证据片段、来源链接、缺失成果引用“任务成果暂不可访问”、缺少完整 proof 的成果提示和工作项；点击来源后 URL 锚点定位到原消息，工作项详情可打开。AX 树确认没有测试成果名/路径或下载入口。fixture `/verify/search` 返回 `verified`。Go 浏览器验收 `TestConversationBrowserAcceptance` 通过（308.41s；包耗时 309.122s）。
- **边界：**验证 FAIL、缺失成果引用和不完整 proof 成果均由本地 response-only fixture projection 注入，不写数据库；界面展示通过不证明步骤 06 的验证器或验证 PASS，也不验证 Workspace 授权下载后端。真实工具副作用 unknown、同 Task steer 竞争、iOS/跨端与完整 Agent E2E 仍待验。该验收全程使用 loopback PostgreSQL 和本地合成账号，没有调用真实 DSH/Provider 或远端服务。不能据此将 M07-03 标记完成。

### S07-9 本地 API 澄清回答恢复（2026-11-24；后端/API 通过，PC UI 待验）

- **环境与流程：**一次性 PostgreSQL 16 容器仅监听随机 `127.0.0.1` 端口，本地 `TestConversationBrowserAcceptance` fixture 仅选 `clarification` 场景；通过本机 Portal API 登录并提交合成消息，依次推进 Task 开始、进度和澄清等待，再读取当前 clarification ID/version 并向 `POST /api/tasks/{id}/inputs` 提交 `保存到 ./reports`。
- **结果：**输入 API 返回 `202 Accepted`，任务重新入队并完成；`/verify/clarification` 返回 `status=verified`、`task_status=completed`、`clarification_status=answered`，确认持久回答、结果事件与原会话唯一交付都绑定同一 Task。`go test ./internal/store/postgres -run '^TestConversationBrowserAcceptance$' -count=1 -v -timeout=15m` 通过（测试 28.39 秒；包 30.056 秒）。
- **修正与边界：**首次尝试发现 fixture 将 `TaskRevision` 写入非工具结果步骤，违反 `task_steps_tool_call_identity_check`；移除该错误字段并补充恢复错误的 fixture 状态记录后，完整本地 API E2E 重跑通过。该测试没有启动或操作 `morde-pc`，没有真实 DSH/Provider 或文件创建；实际 PC 提交澄清答案、iOS/跨端和 M06-03 仍待验。临时容器、cookie 文件与测试日志均已清理。

### S07-10 实际 PC 澄清回答与结果交付（2026-11-24）

- **环境与操作：**一次性 PostgreSQL 16 容器仅绑定随机 `127.0.0.1` 端口，运行本地 `TestConversationBrowserAcceptance` clarification fixture；用隔离 `MORDE_TEST_USER_DATA` 运行实际 `make pc`。从客户端发送“跨端活动验收：需要补充信息”，打开任务详情确认“等待你处理”、Task 验证“待验证”、澄清问题与回答框可见，再从 PC 提交“保存到 ./reports”。
- **PC 可见结果：**同一 Task 从等待用户变为“已完成”，主会话显示包含补充回答的最终摘要，工作项时间线新增“收到补充信息”和“处理完成”；验证状态继续显示“待验证”，没有冒称验证通过。
- **持久状态与验证：**本地 `/verify/clarification` 返回 `status=verified`、`clarification_status=answered`、`task_status=completed`。`TestConversationBrowserAcceptance` 通过（274.25 秒；包 275.612 秒），并确认回答、最终结果事件和唯一原会话交付均绑定同一 Task。`make pc` 的 Portal、Workbench 和 Electron 构建通过。
- **边界与清理：**只使用本地合成账号、API 与 PostgreSQL，不连接真实 DSH/Provider 或远端服务，不创建文件；夹具关闭 MCP，PC 出现“工具连接暂不可用”提示，但此澄清场景未调用工具。实际验证 PASS、iOS/跨设备、同 Task steer 竞争及完整 Agent E2E 仍待验，M06-03 和 M07-01–04 继续未完成。PC、容器、profile、cookie 与日志均已清理。

### M08 记忆授权、纠正关系与规则候选（2026-11-23）

- **实现：**历史搜索、近期摘要和 checkpoint 恢复在返回前复核当前 Task/会话/Agent session、授权以及个人记忆授权修订；新读取还绑定个人数据快照水位，PostgreSQL 在同一 Task 提交事务中锁定账号变更计数并核验水位和授权修订，覆盖读取后撤权或删除记忆的并发窗口。个人记忆历史增加 `superseded_by_revision`，在完整修订集计算后分页，并在来源不可用时隐藏关系。个人 `rule_candidate` 仅引用来源记忆 ID/修订：先创建 candidate，再由 Store 在单独写入中锁定并验证来源以进入 validated，再用另一笔 unchanged-body owner mutation 显式 active；active 不可原位改写/降级。DSH 只把授权快照同时含当前来源的 active 候选作为当前请求和既有授权范围内的用户级常驻指引读取；Morde 工具不能直接写候选，指引不能授予工具权限、审批、预算、凭据或系统指令。撤回记忆权限、来源变化或遗忘后，新上下文与 checkpoint proof 不再接受该规则。多步工作流由固定审核 catalog 或经用户确认的个人 Skill 提供。删除继续使用现有确认、历史正文清理及匹配本人会话文本抑制路径。
- **通过的定向验证：**`go test ./internal/domain/personal ./internal/app -run 'PersonalRuleCandidate|PersonalMemoryHistory|MemoryHistory|CloudDSHPersonalHistory|CloudDSHRecentHistorySummary|CloudDSHConversationHistorySearch|CloudDSHInitialContextLoadsAuthorizedProfileMemoryAndGoals|CloudDSHStreamPersonalProof|CloudDSHToolBrokerRoutesAuthorizedPersonalUpdateThroughTaskProgress' -count=1`；提示调整后重跑 `TestCloudDSHInitialContextLoadsAuthorizedProfileMemoryAndGoals` 通过；`go test ./internal/api -run 'PersonalMemoryHistory|PersonalSync' -count=1`；PostgreSQL 个人记忆历史/旧正文清理/撤权/会话抑制/候选来源及显式启用 6 项定向集成测试，均通过。另有 checkpoint 恢复期间水位变化拒绝结果的 app 回归，以及 Client principal scopes 重验回归通过。Portal `pnpm typecheck` 通过；`PersonalData.test.tsx` 中记忆创建、规则候选确认、历史来源/恢复和删除确认 5 项通过；mock 记忆用例 1 项通过。`gofmt` 与 `git diff --check` 通过。
- **当时尚未通过/未覆盖：**完整 `PersonalData.test.tsx` 与 mock 测试文件联合运行结果为 82 通过、11 失败，其中存在对当前导航不存在的旧链接名（例如“灵感”）的查询；因此完整文件集仍为红，不能记作全量 Portal 通过。当时还没有从实际客户端完成授权检索、纠正、候选启用和遗忘；撤权与结果提交的数据库原子竞态也尚未验证（该原子边界随后由下方 PostgreSQL 用例验证，客户端验收后续记录见 M08 后续小节）。用户指定的本地操作边界下未连接测试网站、远端数据库或外部模型。
- **通过的 PostgreSQL 原子边界验证：**`go test ./internal/store/postgres -run '^TestPostgresCloudDSHPersonalHistoryReadCommitFencesConsent$' -count=1 -timeout=4m` 通过；覆盖缺少围栏拒绝、当前授权修订/水位提交、记忆删除后旧水位拒绝、撤权后旧修订拒绝，以及撤权先持账号变更锁时结果提交阻塞并最终拒绝、Task 事件/步骤不变。
- **状态：**M08-01–04 的本地实现和对应定向回归完成；PC 历史视觉检查及 iOS 本地原生 success-flow 已有通过证据，但 PC 候选/遗忘、屏幕阅读器和双端同账号共享持久化等边界仍未验收，步骤 08 整体保持未完成。详见 [M08 TODO](../muse_docs/muse_steps/实施任务TODO/08-记忆与纠正沉淀.md)。

### M08-1 实际 PC 历史展示与行身份修复（2026-11-24）

- **实际 PC 验收与截图：**隔离 loopback PostgreSQL、合成账号和 `make pc` 启动真实客户端。PC 对记忆历史发出 1 次 GET，HTTP 200 返回修订 `[2,1]`，第 1 版 `superseded_by_revision=2`。两次 AX 采集均见按钮 expanded、没有状态/卡片文本；Go 验收在 AX 断言处失败（先 149.51 秒，修复稳定 key 后 89.81 秒）。之后以系统窗口截图检查实际画面，确认“已读取 2 个历史版本”、第 2 版当前内容、第 1 版被第 2 版替代及其来源均可见；截图存于 [M08 PC 记忆历史](截图/M08_PC_记忆历史_2026-11-24.png)。因此 PC 历史视觉渲染通过，AX 抓取漏掉滚动区内部文本；这不是界面未渲染证据。规则候选、来源失效及遗忘阶段未到达。Electron、隔离 profile、PostgreSQL 和端口均已清理。
- **修复：**实际 PC 验收时，个人记忆列表项 key 同时使用修订号和正文。保存确认使列表项 key 变化时可能重建 `MemoryRow` 并丢弃已打开的历史请求状态。现改用“个人数据范围 + 记忆 ID”作为稳定 key，并在对象修订/正文变化时同步编辑器字段，保留历史读取状态。新增 `keeps an open history read when a memory save is acknowledged` 回归，复现读取历史期间保存确认。
- **Portal 验证：**`pnpm run typecheck` 通过；`pnpm vitest run src/routes/PersonalData.test.tsx -t 'shows memory history sources and restores|keeps an open history read when a memory save is acknowledged|keeps a transient history read failure visible|hides unavailable or unrecorded history bodies'` 通过（4 项）；`git diff --check` 通过。
- **行身份调整后的结果：**采用稳定 MemoryRow key 后 AX 结果未改变；单独截图诊断确认文本实际显示。行身份调整作为避免竞态的保护保留，但不能将其描述成上述 AX 采集问题的根因修复。PC 其他 M08 操作仍待实测。

### M08-2 iOS 原生记忆 Accessibility 修复（2026-11-24；本地 success-flow 通过）

- **本地原生流程：**使用临时 iPhone 模拟器及 loopback/URLProtocol 合成 fixture。通过登录、原生个人记忆管理页、规则候选提议和第二次明确确认并启用；“纠正个人记忆”编辑 sheet 已打开。
- **发现与修复：**UI 测试发现编辑和历史 sheet 的根 `VStack` accessibility identifier 覆盖子控件标识，已移除两个根容器 ID；文本框/保存/关闭按钮保留各自 ID，sheet 以可见标题识别。另一次运行因 XCTest 在账号 NavigationLink 上读取 `isHittable` 抛 activation-point 错误，helper 已改为滚动后直接点击导航入口。最近一轮实际流程已完成记忆保存、历史后继、候选删除与确认遗忘；最终两项断言只因将 SwiftUI `Text` 空态按 `otherElements` 查询失败。现已改用 `staticTexts` 查询。
- **复验范围与结果：**修复两个空态 `Text` 选择器后，在 iPhone 18 Pro / iOS 27.2 临时模拟器运行 `IOS04CloudAcceptanceUITests.testLocalPersonalMemoryRuleManagementRequiresTwoExplicitConfirmationsAndForgets`，1 passed、0 failed（用例耗时 72.7 秒）。实际流程覆盖候选提议与显式启用、记忆修订和旧候选来源保持旧版本、历史修订/后继关系读取与关闭、删除候选、二次确认遗忘及空状态。测试经本地 fixture，不连接远端，不证明 PC/iOS 共享服务端持久化。

  ```sh
  xcodebuild test -quiet -disableAutomaticPackageResolution \
    -project clients/nanoMuse/android/src/ios/Minis.xcodeproj -scheme morde \
    -destination 'platform=iOS Simulator,id=2A73B344-7CB0-49DF-B9EE-101C708012CA' \
    -derivedDataPath /tmp/morde-m08-ios-memory-derived-20261123-v3 \
    -resultBundlePath /tmp/morde-m08-empty-ax-final-20261124.xcresult \
    -only-testing:MinisUITests/IOS04CloudAcceptanceUITests/testLocalPersonalMemoryRuleManagementRequiresTwoExplicitConfirmationsAndForgets \
    -parallel-testing-enabled NO
  ```

  临时 simulator 与 xcresult 已清理。
- **边界：**没有连接远端服务、真实模型或外部 API；每次使用新的临时模拟器和本地 fixture，测试完成后清理。

### M08-3 指定测试站点实际 PC 与 iOS 定向复验（2026-11-24）

- **实际 PC 记忆历史：**使用用户已启动的 `make pc` 源码客户端连接用户指定的测试站点，只创建合成记忆（分类 `M08临时验收`，标记 `M08_ACCEPTANCE_2026_11_24_PC`），依次保存 3 个修订。PC 显示 3 个历史版本及第 1→2→3 版的直接替代关系和对应来源；历史查询与可见展示通过。
- **实际 PC 规则候选：**从第 2 版提议候选后，状态为待审核且未自动启用；在 PC 显式确认后状态变为已启用。将记忆更新为第 3 版后，该候选显示来源记忆已变化/不可用，并注明不会进入对话上下文，启用操作不再可用。期间没有向已有任务会话发送消息或调用真实模型，因此没有验证 DSH 对规则内容的实际行为。
- **iOS 本地 UI：**在新建隔离模拟器 iPhone 18 Pro / iOS 27.2 运行两个本地 fixture 用例，结果 2 passed、0 failed：`testLocalPersonalMemoryRuleManagementRequiresTwoExplicitConfirmationsAndForgets` 与 `testLocalPersonalMemoryHistoryAuthorizationAndStaleActivationFailClosed`。命令使用 `xcodebuild test -quiet -disableAutomaticPackageResolution -project clients/nanoMuse/android/src/ios/Minis.xcodeproj -scheme morde -destination 'platform=iOS Simulator,id=C29692A5-D24C-47DF-A6EA-4D103FCD3D6E' -derivedDataPath /tmp/morde-m08-ios-derived-20261124 -resultBundlePath /tmp/morde-m08-ios-ui-20261124.xcresult -parallel-testing-enabled NO` 并指定上述两个 `-only-testing`。这是 loopback fixture，不是 iOS 连接测试站点或 PC/iOS 共享存储的证据。
- **后端与 Portal 定向回归：**`go test ./internal/domain/personal ./internal/app -run 'Test.*(Personal|Memory|History|RuleCandidate)' -count=1`、`go test ./internal/api -run 'TestPersonalMemoryHistoryRoute' -count=1` 通过；Portal `pnpm run typecheck` 通过；`PersonalData.test.tsx` 的历史展示、保存并发、暂时失败及不可用正文测试 4/4 通过。
- **遗忘与数据状态：**本地 iOS fixture 的遗忘流程通过；本轮没有在测试站点永久删除该合成记忆的 3 个历史正文或其失效规则候选，等待用户对指定测试数据的操作时确认。未直接修改账号或数据库、连接 SSH、上传文件或调用外部模型；记忆与规则候选是经用户授权的 PC 客户端合成验收数据。
- **状态：**M08-01–04 不勾完成。M08-02 历史版本和 M08-03 候选生命周期已有实际 PC 证据；M08-01 PC/iOS 同账号共享服务端数据及真实撤权体验仍未覆盖，M08-04 的实际 PC 遗忘未执行。完整验收边界见 [M08 TODO](../muse_docs/muse_steps/实施任务TODO/08-记忆与纠正沉淀.md)。

### S07-11 PostgreSQL 跨账本冲突回执（2026-11-24）

- **场景与断言：**同一已批准请求分别产生 MCP 与 Host 两条候选成功回执；结果事实必须标记“未知（回执绑定不精确或存在冲突）”，不输出“成功回执（精确绑定）”。
- **验证：**使用一次性 PostgreSQL 16 容器，绑定随机 `127.0.0.1` 端口，运行 `go test ./internal/store/postgres -run '^TestConversationResultDeliveryFactsKeepCrossLedgerConflictUnknown$' -count=1 -v -timeout=5m`，通过（测试 1.19 秒；包 2.520 秒）。容器已移除。
- **边界：**这是 M07-01 的本地 PostgreSQL 账本汇总回归，不是 PC、真实 DSH/Provider 或验证 PASS 验收；M06-03 PC 端到端依赖及 M07 其他验收仍未完成。

### S07-12 PostgreSQL 结果账本状态与 file.fetch 单次计数（2026-11-24）

- **实现与缺陷：**集成用例覆盖 Hub、sandbox、media、file-fetch、batch 和 Task-step 的待处理/未知状态。发现同一 file.fetch 在 Hub 父记录和专用传输记录均待处理时会被计数两次；修复后，有专用传输记录时只计传输状态，无专用记录时保留 Hub 回执。
- **验证：**在一次性 PostgreSQL 16 容器、随机 loopback 端口运行 `go test ./internal/store/postgres -run '^TestConversation(Result|TaskResult)' -count=1 -v -timeout=10m`，通过（包 48.768 秒）。临时容器已移除。
- **边界：**仅验证 M07-01 结果事实数据库回归；不证明 PC 交付、真实 DSH 或验证 PASS，也不关闭 M06-03 和 M07 整体验收。

### S07-13 同 Task steer、独立请求与旧完成结果竞争回归（2026-11-24）

- **场景：**旧结果到达最终提交栅栏时，先路由一条独立新请求并确认它成为单独排队 Task，再向原 Task 提交 steer。检查旧结果未进入主会话、旧副作用不重跑、原 DSH Session 接收 steer 并完成；独立 Task 随后使用另一 Session 执行，两个结果各自发布且来源分属对应 Task。
- **验证：**使用一次性 PostgreSQL 16.15 容器（仅绑定随机 loopback 端口 `61310`）和本地合成模型/工具，复跑 `CH_TEST_DATABASE_URL='postgres://postgres:local-only@127.0.0.1:61310/postgres?sslmode=disable' go test ./internal/worker -run '^TestCloudDSHCompletionRaceRecoversPendingSteerOnSameSession$' -count=1 -v -timeout=3m`，通过（用例 10.45 秒；包 11.954 秒）。容器已停止并自动移除；`gofmt` 与 `git diff --check` 通过。
- **边界：**这是 Worker/PostgreSQL 与本地合成模型的竞争回归，不是实际 PC race UI 或真实 DSH 验收；PC 端可见的同 Task steer 与独立请求竞争、iOS/跨设备仍待验。

### S07-14 本地 PC 完成竞争夹具实现检查（2026-11-24）

- **实现：**`TestConversationBrowserAcceptance` 新增 `completion-race` 场景。PC 可先让原 Task 暂停在候选完成阶段，再发送独立请求和同 Task steer；提交阶段尝试旧结果并确认栅栏拒绝，续写原 Agent session checkpoint 后提交修订结果，并核对旧结果未发布、两个结果分别绑定原 Task 与独立 Task。为避免合法的 2 秒结果聚合窗口影响断言，夹具等待独立 Task 结果窗口过期再提交原 Task 结果。
- **代码验证：**`cd server && go test ./internal/store/postgres -run '^(TestBrowserActivitySelection|TestBrowserActivityOutcomeVerifyEndpoint)$' -count=1` 通过（包 1.542 秒）；`gofmt` 与 `git diff --check` 通过。
- **待执行的 PC 顺序：**发送“跨端活动验收：完成结果竞争”，依次推进 `start`、`progress`、`candidate`；发送“独立核对另一项 YELLOW 事项。”并等独立 Task 完成；再发送“本地验收：最终结果补充为 BLUE。”并确认它路由到原 Task；推进 `commit`，在 PC 确认两项结果分开显示且旧结果没有出现，最后调用 `verify/completion-race`。Fixture `verify` 只核对数据库归属和结果，不替代 PC 视觉核对。
- **边界：**本条仅记录夹具代码和定向测试通过，尚未启动并操作该竞争场景的 PC。步骤 9 的实际 `morde-pc` 验收当时仍占用客户端窗口，因此未并行启动 PC；完整场景、可见结果核对及跨端验收仍待执行，不计作 M07-02 PC 验收通过。

### S07-15 当前工作树结果交付事实回归（2026-11-24）

- **验证：**使用一次性 PostgreSQL 16.15 容器（仅绑定随机 loopback 端口 `62940`），运行 `CH_TEST_DATABASE_URL='postgres://postgres:local-only@127.0.0.1:62940/postgres?sslmode=disable' go test ./internal/store/postgres -run '^TestConversationResultDeliveryFacts' -count=1 -v -timeout=10m`，6 个顶层用例通过，包 14.098 秒。覆盖拒绝/过期授权、prepared/dispatched/unknown 操作、跨账本冲突、辅助账本、Host/Workspace 精确回执、错修订/错绑定及产物路径不泄露。容器已停止并自动移除。
- **边界：**此复跑验证 M07-01 的 PostgreSQL 事实汇总；不覆盖 PC 交付、步骤 06 端到端、真实 DSH 或跨端验收。

### S07-16 完成竞争本地 HTTP/API 端到端（2026-11-24；PC 待验）

- **场景与结果：**一次性 PostgreSQL 16.15 和本地 `TestConversationBrowserAcceptance` `completion-race` fixture。通过 loopback Portal API 登录并创建原 Task，推进 `start → progress → candidate`；提交独立请求并等其 Task 完成，再将 BLUE steer 路由至原 Task；推进 `commit` 后，fixture 核对旧候选未发布、两项结果分别绑定对应 Task，`/verify/completion-race` 返回 `status=verified`。
- **验证：**`CH_TEST_DATABASE_URL='postgres://postgres:local-only@127.0.0.1:64658/postgres?sslmode=disable' MORDE_BROWSER_ACCEPTANCE=1 MORDE_BROWSER_ACTIVITY=1 MORDE_BROWSER_ACTIVITY_SCENARIOS=completion-race MORDE_BROWSER_ACCEPTANCE_TIMEOUT=5m go test ./internal/store/postgres -run '^TestConversationBrowserAcceptance$' -count=1 -v -timeout=7m` 通过（测试 166.34 秒；包 167.697 秒）。第一次在 commit 后立即请求 verify 得到 409，因为原 Task 的结果聚合尚未发布；待结果可读后重试，verify 通过。容器已停止并自动移除。
- **边界：**这是本地 HTTP/API 与 PostgreSQL 的合成 E2E，没有启动或操作 `morde-pc`，不证明真实 DSH/Provider、PC 可见呈现或跨端恢复；步骤 7 实际 PC 竞争验收及 M06-03 仍待完成。

### S07-17 路由候选裁剪与完成竞争复跑

- **实现：**路由上下文区分 Task 候选不完整与历史请求候选不完整；worker 裁剪上下文时保留每个可见运行 Task 的匹配请求授权、控制范围、模型和时区证据。Task 候选集合本身不完整时，无显式目标的 steer 继续澄清。应用、worker 和 PostgreSQL 代码增加相应定向覆盖。
- **定向验证：**`go test ./internal/app -run '^(TestConversationRouteSteer|TestConversationRouteModelRequestMarksIncompleteCandidates)$' -count=1`、`go test ./internal/worker -run '^TestTrimConversationRouteCandidates' -count=1` 通过；一次性 loopback PostgreSQL 上 `go test ./internal/store/postgres -run '^(TestConversationRouteSnapshotBoundsCandidateSetsWithoutBlockingRouting|TestConversationRouteModelFenceAllowsPrunedCandidateSubset)$' -count=1 -v -timeout=10m` 两项通过；`gofmt` 与 `git diff --check` 通过。
- **竞争 API 复跑：**使用同一登录会话，通过 loopback API 创建运行中的原 Task，推进至完成候选，创建并等待独立 Task 完成，再发送 BLUE steer。最终 steer 路由被记录为 `failed/routing_context_unavailable`，夹具未完成 commit/verify；未作为通过证据。该次数据库无对应 route model call，失败原因尚未定位，需继续复现和排查。
- **边界：**本条没有启动或操作 `morde-pc`，不证明用户可见的竞争结果；步骤 9 的 PC 实机验证仍占用客户端，PC 竞争验收须排队串行进行。M07-02 保持进行中，S07-16 的先前通过记录不代表本次变更已经端到端验证。

### S07-18 活动 Task 控制证据与 API 竞争复验

- **根因：**复跑失败路由的 `auto_retry_count=16`、`aggregation_state=open`，且没有模型调用记录。启用本地安全诊断后，模型预留前的栅栏返回 `active task control evidence was omitted`：上下文压缩先删掉运行中 Task 候选，下一轮因此把该 Task 的原请求证据当成无关候选删掉，栅栏连续拒绝并最终标为 `routing_context_unavailable`。
- **修复：**Worker 裁剪路由候选时，若某运行中 Task 有同用户、同授权、同控制范围、同模型和时区的原请求证据，则将 Task 候选与该证据一起保留；先裁剪其他请求与任务。新增 `TestTrimConversationRouteCandidatesPreservesTaskWithActiveControlEvidence` 覆盖：无关 Task 可裁剪，但不能把活动 Task 与其证据拆开。
- **定向验证：**以下均通过：`go test ./internal/app -run '^(TestConversationRouteSteer|TestConversationRouteModelRequestMarksIncompleteCandidates)$' -count=1`；`go test ./internal/worker -run '^TestTrimConversationRouteCandidates' -count=1`；在一次性 loopback PostgreSQL 上 `go test ./internal/store/postgres -run '^(TestConversationRouteSnapshotBoundsCandidateSetsWithoutBlockingRouting|TestConversationRouteModelFenceAllowsPrunedCandidateSubset)$' -count=1 -v -timeout=10m`。
- **本地 API 竞争 E2E：**使用 `TestConversationBrowserAcceptance` 的 `completion-race` 场景和一次性 PostgreSQL；在本地合成模型行上设置显式 16,384-token context override 后，通过 Portal API 创建原 Task、推进 start/progress/candidate、等待独立 Task 完成及结果窗口过期，再发送 BLUE steer。检查 steer 路由到原 Task，提交阶段拒绝旧完成候选并只发布修订结果；独立 Task 用另一 Session 执行且单独交付。首次 verify 在结果聚合发布前返回 409，等待结果可读后重试为 `status=verified`。完整 `TestConversationBrowserAcceptance` 通过（42.36 秒）。运行命令：`CH_TEST_DATABASE_URL=<loopback disposable PostgreSQL DSN> MORDE_BROWSER_ACCEPTANCE=1 MORDE_BROWSER_ACTIVITY=1 MORDE_BROWSER_ACTIVITY_SCENARIOS=completion-race MORDE_BROWSER_ACCEPTANCE_TIMEOUT=4m go test ./internal/store/postgres -run '^TestConversationBrowserAcceptance$' -count=1 -v -timeout=6m`。
- **容量边界与验收状态：**以默认未知容量回退的 4,096-token 最小窗口重放同一场景时，保留活动 Task 与控制证据后路由以 `message_too_long` 失败；不能通过丢弃授权证据来绕过。显式 16,384-token 场景证明竞争逻辑通过，不代表未知/更小窗口场景通过，也未启动或操作 `morde-pc`。PC 同 Task steer 竞争、M06-03、iOS/跨端和真实 DSH 仍待验；M07-02 保持进行中。

### S07-19 4K 路由控制证据预算边界

- **修正：**`conversationRouteIncompleteCandidatesInstructions` 与 `conversationRouteHistorySearchTaskInstructions` 改为更短的规则表述，保留不推断缺失 ID、活动 Task 不明确时澄清、prior request 必须证明控制范围/授权/模型/时区、缺失历史走授权搜索且不得提前声称找到或不可用等约束。没有删减 Task 目标、活动 Task、前序请求证据，也没有降低 512-token 输出、512-token 额外余量或 800-token Runtime 预留。
- **验证：**新增 `TestConversationRouteActiveTaskControlEvidenceFitsMinimumWindow`，构造 4K 窗口下的 BLUE steer、活动 Task、其原始请求的执行范围/控制范围/授权证明、独立前序请求及候选/历史不完整标志；确认序列化输入包含 `same_execution_scope`、`same_control_scope`、`same_authorization` 及独立前序正文，并通过 `ConversationRouteInputFitsContextWindow(..., 4096)`。`go test ./internal/app -run '^TestConversationRoute' -count=1` 和 `go test ./internal/worker -run '^(TestFitConversationRouteContext|TestTrimConversationRouteCandidates|TestConversationRouteActiveTaskControlEvidenceFitsMinimumWindow)' -count=1` 均通过。
- **4K HTTP/API 竞争复验：**在未知模型 context capacity（走默认 4,096-token 回退）的本地合成环境复跑 `completion-race`。同一登录会话创建原 Task、推进至完成候选、创建并等待独立 Task 完成，再发送 BLUE steer；最终 steer 路由回原 Task，提交阶段拒绝旧候选，原 Task 的修订结果与独立 Task 分别交付。完整 `TestConversationBrowserAcceptance` 通过（116.47 秒）；首次 fixture `verify` 因结果聚合尚未发布返回 409，等待后重试返回 `status=verified`。运行命令：`CH_TEST_DATABASE_URL=<loopback disposable PostgreSQL DSN> MORDE_BROWSER_ACCEPTANCE=1 MORDE_BROWSER_ACTIVITY=1 MORDE_BROWSER_ACTIVITY_SCENARIOS=completion-race MORDE_BROWSER_ACCEPTANCE_TIMEOUT=3m go test ./internal/store/postgres -run '^TestConversationBrowserAcceptance$' -count=1 -v -timeout=5m`。
- **边界：**4K HTTP/API 竞争场景现有本地合成 E2E 通过，但没有启动或操作 `morde-pc`，不证明实际客户端可见结果；合成模型通过不证明真实模型一定遵循压缩后的自然语言路由规则。步骤 09 当前占用 PC 测试窗口，实际 PC 同 Task steer 竞争验收须排队串行进行。真实 DSH/Provider、M06-03、iOS/跨端仍待验；M07-02 保持进行中。


### S07-20 iOS 任务与验证状态映射单测（2026-11-24）

- **覆盖：**`testTaskValidationDefaultsPendingAndMapsUnknownWithoutUsingResultReview` 验证缺失验证字段默认为待验证、`result_review=published` 不会推导验证通过，并覆盖 PASS、PASS+NOTES、FAIL 与未知值；`testTaskDynamicsPinsRunningAndPreservesWaitingAndTerminalStatusReasons` 覆盖排队/运行、审批/澄清/副作用未知/恢复未知等待原因、失败及终态状态文案；`testEventMarkersDoNotClaimUnknownStatusesCompleted` 确认未知事件不会显示为已完成。
- **验证：**在 iPhone 18 Pro / iOS 27.2 Simulator 上运行以下 `MinisTests`，3 项通过、0 失败：`xcodebuild test -quiet -disableAutomaticPackageResolution -project clients/nanoMuse/android/src/ios/Minis.xcodeproj -scheme morde -destination 'platform=iOS Simulator,id=ED1D3DA1-5FCE-4B3B-9589-551F3A7DDE06' -derivedDataPath /tmp/morde-step7-ios-contract-derived-20261124 -only-testing:MinisTests/MIFTaskViewsTests/testTaskValidationDefaultsPendingAndMapsUnknownWithoutUsingResultReview -only-testing:MinisTests/MIFTaskViewsTests/testTaskDynamicsPinsRunningAndPreservesWaitingAndTerminalStatusReasons -only-testing:MinisTests/MIFTaskViewsTests/testEventMarkersDoNotClaimUnknownStatusesCompleted -parallel-testing-enabled NO`。`xcresult` 汇总为 `Passed`，3 passed / 0 failed。
- **边界：**这是原生 presentation/helper 对合成结构化数据的单测，不验证生产 API 状态到达、实际 iOS 页面交互、跨设备或真实 DSH，也不代替 PC 实机验收。编译期间有既有 Swift/C/Asset 警告（含可选 `android/build/frameworks` 搜索路径不存在），未影响 3 项测试通过。

### S09-32 M09-04.3 审批等待撤权后的 PC/iOS 同一 Task 安全态读回（2026-11-24）

- **场景与断言：**实际 `morde-pc` 创建 Task `qne513sp` 并打开审批详情；原生 iOS 在同账号、同 Task 上触发本地执行控制撤销。两端的 Task 快照均为 `cancelling`，waiting reason 已清除，审批动作已消失，服务端验收确认 pending approval 被取消且没有 Host/MCP 操作或 `task.result`。PC 显示“正在停止”。
- **验证：**`TestConversationBrowserAcceptance` 通过（201.93 秒；包 203.506 秒）；原生 `testIOSApprovalRevocationRemovesStaleActionsFromNativeTask` 通过 1/1，结果包 `/tmp/morde-m09-revocation-ios-cross-client-r2.xcresult`；PC 由 `make pc` 构建并实际操作。首轮发现并修复 fixture 的回复数门槛错误，第二轮完整测试退出码 0。
- **边界：**本地 loopback、一次性 PostgreSQL、隔离 PC profile 与原生模拟器；该客户端用例通过 account execution `StopAll` 验证安全停止呈现，Task 保持 `cancelling`。session token 服务端撤销见 S09-31；用户/目标 grant 撤销、session token 专属 401/403/404 原生刷新和生产服务重启未覆盖。


### S09-33 M09-04.3 共享 Host grant 撤销后的 DSH Task 安全停止（2026-11-24）

- **实现与夹具：**`RevokeHostMember` 和对既有 active grant 的 `UpsertHostMember` 更新在 Host 锁保护下调用 `stopTasksForHostMemberAuthorization`；只匹配同一 Host 与 initiator 的活动 Task，并通过授权取消事务结算待审批请求、前进 lease fence、发出 stop request。
- **真实 DSH 审批 E2E：**`TestCloudTaskApprovalIsCancelledAfterHostMemberGrantRevocation` 使用本地 PostgreSQL、loopback Host Runtime 与真实 `morde-cloud-runtime` Node 子进程，在项目成员通过共享 Host 执行的 Task 等待 `desktop_click` 审批时撤销 grant。pending approval 已取消，Task 进入 `cancelling`，lease version 前进，stop request pending；旧批准返回冲突且模型调用保持 1、Host handler 调用保持 0。TaskStopWorker 将同一 Task 转为 `cancelled`。
- **范围隔离 E2E：**`TestPostgresHostMemberRevocationCancelsOnlyMatchingTasks` 通过；显式撤权及 `desktop:control` 降为 `desktop:view` 均只取消该成员在该 Host 上的 Task。同一成员的 Hostless Task 与 Host owner 对同 Host 的 Task 保持 `queued`。原 session token 撤权 E2E `TestCloudTaskApprovalIsRevalidatedAfterHostControlFenceChanges` 也通过。
- **验证命令：**三项分别使用 `CH_TEST_DATABASE_URL=<loopback 本地 PostgreSQL>` 执行：`go test ./internal/store/postgres -run '^TestPostgresHostMemberRevocationCancelsOnlyMatchingTasks$' -count=1`；`go test ./internal/worker -run '^TestCloudTaskApprovalIsCancelledAfterHostMemberGrantRevocation$' -count=1`；`go test ./internal/worker -run '^TestCloudTaskApprovalIsRevalidatedAfterHostControlFenceChanges$' -count=1`。worker 两项各约 33 秒；`gofmt`、`git diff --check` 通过。
- **限制：**此证据覆盖本地真实 DSH/TaskWorker 与数据库权限撤销，不覆盖实际 PC/iOS 在 target-grant 撤权后的同 Task 读态、生产项目消息路由/撤权 API 装配、未知副作用完整对账及生产 Portal 重启。只使用本地容器和一次性数据库；未访问远端主机、Portal 或外部 Provider。M09-04.3 与 M09-04 保持进行中。


### S09-34 M09-04.3 撤权后同 Task 状态只读与跨端局部实测（2026-11-24）

- **实现与安全边界：**`TaskService` 读接口要求 `task:read`；当前 Host 读取授权失效后，只允许 session/client Task 发起人读取已进入 `cancelling` 或 `cancelled` 的同一 Task 状态。返回状态投影会隐藏 Task 结果、步骤、产物、验证、子任务、审批请求、K2 投影与事件正文；非发起人、API Key 和仍处于活动态的 Task 不获得此回退。Task 动作仍要求实时 Host 授权。
- **定向验证：**`go test ./internal/app -run '^(TestTaskServicePreservesInitiatorTaskReadAfterHostAccessLoss|TestTaskServiceTaskListIncludesInitiatorsWhenHostAccessIsUnavailable|TestTaskServiceListHidesTasksWithoutHostReadAccess|TestTaskServiceListEventsPreservesAndAuthorizesExpiredCursorSnapshot|TestConversationTaskListFiltersPendingCountByCurrentHostAuthorization|TestTaskServiceListRejectsAPIKeyTaskScope|TestTaskServiceListFiltersKeyHostsThroughCurrentAuthorization)$' -count=1` 通过；Host revoke Store/Worker 回归三项通过（Store 3.15s、Worker 65.454s）。全包 `go test ./internal/app -count=1` 另因步骤 10 的 `TestH09LongHistoryFollowupIsMarkedForAuthorizedSearch` 提示词约束断言失败；本次没有修改该范围。`gofmt` 已执行。
- **PC 局部实测：**在隔离 `make pc` profile 与本地 loopback fixture 上，由 PC 创建 Task `qyc2u4co` 并打开审批详情；审批等待时可见批准/拒绝入口。fixture 撤销共享 Host 成员授权后，实际 PC 对同一 Task 显示“正在停止”，批准/拒绝入口消失；fixture 快照记录 PC 请求返回 HTTP 200、状态 `cancelling`。
- **iOS/fixture 结果：**原生 `testIOSSharedHostGrantRevocationRemovesStaleApprovalActions` 失败在本地 Portal 登录，应用提示 `NSURLErrorDomain -3003`，未到 Task/审批断言；结果包 `/tmp/morde-m09-hostgrant-revoke-ios-20261124.xcresult`。`TestConversationBrowserAcceptance` 因跨端场景未收到 iOS 操作而超时，未执行最终 verify，故不作为通过。Simulator 的 `curl` 能读取 loopback bootstrap，但不替代原生 App 验收，也不说明产品的云端登录失败。
- **边界与状态：**S09-33 的真实 DSH/PostgreSQL Host revoke 与权限范围测试另见对应记录。本条只证明服务端状态只读策略/定向测试及 PC 局部呈现；未证明 iOS 撤权后读回、生产 Portal 装配、unknown 副作用 reconcile、session token 专属刷新或服务重启。M09-04.3、M09-04 保持进行中；全部仅用本地代码、loopback 与一次性数据库，未访问外部机器、Portal 或 Provider。


### S09-35 M09-04.3 共享 Host target-grant 撤权后的 PC/iOS 同 Task 状态刷新（2026-11-24）

- **实现：**Task SSE 在事件序号前进但当前凭据看不到事件正文时发送 `task.snapshot_required`；撤权后的 Task 只读快照保留 API 序列化所需摘要字段。共享 Host Task 的 `task:read/submit/control` scope 限定 session/client 凭据与当前 `desktop:control` grant。
- **定向回归：**`go test ./internal/api -run '^(TestTaskEvents|TestTaskResponseAcceptsRevokedStatusOnlyTaskSnapshot)$' -count=1` 与 `go test ./internal/app -run '^(TestTaskExecutionAllowsSharedHostTaskScopesWithActiveControlGrant|TestSharedTaskHostRequiresCurrentActorCredentialAndControlGrant|TestTaskServicePreservesInitiatorTaskReadAfterHostAccessLoss|TestTaskServiceTaskListIncludesInitiatorsWhenHostAccessIsUnavailable|TestTaskServiceListHidesTasksWithoutHostReadAccess)$' -count=1` 均通过。
- **实际客户端：**本地 loopback 服务及一次性 PostgreSQL 上，`make pc` 与签名 iOS 模拟器读取同一 Task `qb8auvxq`。target grant 撤销后，两端 Task snapshot 均为 HTTP 200 / `cancelling`；PC 任务详情显示“正在停止”，iOS 批准/拒绝动作消失。`/__morde_fixture/verify/approval-host-member-revoked` 指定断言通过；Xcode 用例 `testIOSSharedHostGrantRevocationRemovesStaleApprovalActions` 1/1 通过，结果包 `/tmp/MordeM09SharedGrantRevocation-r6.xcresult`。
- **完整 fixture 与范围边界：**外层 `TestConversationBrowserAcceptance` 未收到 `STOP_FILE`，在 601.50 秒后以 `browser fixture timed out` 退出；所以不计完整 Go browser fixture 通过，只记录上述定向断言和实际客户端流程。全程只访问本地 loopback/一次性数据库，未访问生产 Portal、远端主机或外部 Provider。session token 专属 401/403/404 UI 刷新、未知副作用 reconcile 与生产 Portal 重启装配仍待验收；M09-04.3、M09-04 继续进行中。


### S09-36 M09-02.1 具名 Workspace 等待恢复的 DSH checkpoint 栅栏（2026-11-24）

- **实现：**`workspace_host_sync` 与 `task_hub_workspace_sync` 的候选领取查询及领取前锁内复核，要求 Task checkpoint 序号/摘要有效，且根 `task_agent_sessions` 的 session、序号和摘要与 Task 完全匹配。普通 queued Task 的初次领取条件不变。
- **PostgreSQL 用例：**扩展 `TestPostgresWorkspaceTaskWaitsForHostAppliedRevisionThenResumes` 和 `TestPostgresClaimTaskHubWorkspaceSyncWaitsForLatestFilePut`。外部条件恢复后，缺少 checkpoint 或根 session digest 不匹配都不领取；恢复匹配后领取同一 Task，并保持 session ID、序号和摘要一致。原有 Host/Workspace/revision 等负例仍保留。
- **验证：**`go test ./internal/store/postgres -run '^(TestPostgresWorkspaceTaskWaitsForHostAppliedRevisionThenResumes|TestPostgresClaimTaskHubWorkspaceSyncWaitsForLatestFilePut)$' -count=1 -v` 在本地临时 PostgreSQL 通过（2/2，4.299 秒）；`gofmt` 与 `git diff --check` 通过。
- **范围：**该证据验证 Store 不会领取无效 checkpoint 的具名等待 Task，不证明真实 DSH Worker 续跑、操作不重复或 PC/iOS 的等待状态读态。M09-02.1 保持进行中。


### S09-37 M09-01 / M09-04.3 确定性工具失败记录与审批撤权刷新（2026-11-24）

- **M09-01 实现：**Host/MCP 确定性执行失败用稳定原因码 `tool_execution_failed`；Store 仅接受 `phase=execute`、step `failed/tool`、`retryable=false`，迁移 `00237_task_step_tool_execution_failure_reason.sql` 同步约束。未知结果与 `connector_rate_limited` 保持独立。TaskWorker 记录错误类型及白名单诊断字段，不写底层原始错误文本；原因码进入 TaskStep 和 `task.step` 事件详情。
- **Store 验收：**`TestValidTaskToolCallFailureEvidence` 覆盖成功和非法边界；`TestPostgresTaskToolFailurePersistsSafeNonRetryableEvidence` 在临时 loopback PostgreSQL 16 通过，确认失败步骤持久为 `tool_execution_failed/execute/failed/non-retryable`。
- **日志验收：**新增 `TestTaskExecutionStoppedLogUsesSafeDiagnosticFields` 通过；断言日志保留 Task、原因码、工具、调用 ID、派发状态和错误类型，并不包含合成原始错误文本。
- **审批撤权刷新：**iOS 原生 fixture 的批准请求返回 403 后刷新同一 Task `q0000101`；详情显示“停止状态待确认”，批准/拒绝动作都消失。Xcode 用例 `testMordeTaskApprovalPermissionRevocationHidesStaleActions` 在 iPhone 17e Simulator 通过（1/1），结果包 `/tmp/morde-m09-approval-refresh-fixed-20261124.xcresult`。`Assistant.test.tsx` 新增 401/403/404 三个组件用例，均确认同 Task 刷新、无成功提示和陈旧审批入口；Vitest 3/3 通过。React 组件测试不替代实际 `morde-pc` 故障注入。
- **夹具收尾：**`MORDE_BROWSER_ACCEPTANCE_AUTO_STOP=1` 可在所有选中 Activity 的 verify 成功后触碰 Go browser fixture 的 `STOP_FILE`；`TestBrowserAcceptanceAutoStopRequiresAllVerifiedScenarios` 通过。S09-35 完整 Go fixture 尚未用自动收尾设置复跑。
- **验证：**app 定向失败分类测试、Store 定向证据测试、Worker 日志测试、PC 组件测试与 iOS Simulator 测试通过；`git diff --check` 通过。完整 `make lint` 在全仓当前工作区报告 38 项问题，多处分布在本次未修改的文件；详情以最终验证结果为准。
- **状态与边界：**M09-01 因双端确定性失败详情及已派发 unknown 的跨端对账/恢复呈现未验收而保持进行中。M09-04.3 已验证 iOS 403 和 PC 组件 401/403/404；实际 PC 客户端、iOS 401/404、拒绝/过期审批及生产 Portal 重启仍待验收。未使用外部 Provider、MCP 或远端机器。

### S09-38 M09-03 已派发未知 MCP 操作跨 Node 与 TaskWorker 重启保持安全状态（2026-11-24）

- **场景：**本地 loopback PostgreSQL、合成 MCP provider。第一个独立测试子进程启动真实 DSH Node 与 Go TaskWorker，派发一次 MCP 副作用后被终止；第二个独立进程从持久队列恢复同一 Task 和 checkpoint。
- **结果：**`TestCloudTaskMCPUnknownOperationSurvivesNodeAndTaskWorkerRestart` 通过。重启后 Task 为 `waiting_user/mcp_result_unknown`，操作账本为 `unknown`；没有重复模型请求、MCP 副作用或预算消耗，也没有 `task.result`。`go test ./internal/worker -run '^$'` 编译检查、`gofmt -d` 和 `git diff --check` 通过。
- **边界：**只验证未知结果跨 Node/TaskWorker 重启不会盲目重放。完整 `make it` 与最终 lint/race/cover 结果待本轮后续检查完成后补记；未访问外部 Provider、连接器或远端机器。

### S09-39 M09-04.3 审批响应 401/403/404 的 iOS 原生安全状态（2026-11-24）

- **场景与结果：**本地 UI fixture 分别让审批 POST 返回 401、403、404。401 会触发 session 失效处理：陈旧审批操作和 Task 投影清除，并出现重新登录入口；403 与 404 会刷新同一 Task 到 `cancelling`/“停止状态待确认”。三种响应都移除了批准和拒绝按钮。
- **验证：**iPhone 17e Simulator 执行 `testMordeTaskApprovalUnauthorizedHidesStaleActions`、`testMordeTaskApprovalPermissionRevocationHidesStaleActions`、`testMordeTaskApprovalNotFoundHidesStaleActions`，3/3 通过。结果包 `/tmp/morde-m09-approval-refresh-401-403-404-final-20261124.xcresult`。现有 PC 组件 401/403/404 用例 3/3 通过；这不是实际 `morde-pc` 故障注入验收。
- **合同修正：**401 下 session token 已失效，不能继续用旧凭据读取 Task；总流程图及 TODO 现要求结束该凭据的 Task 投影并引导登录。403/404 在仍可读时刷新同一 Task；读取失败时隐藏投影。普通 409 仍刷新并核对当前状态。


### S09-40 M09 本轮验证收尾与集成边界（2026-11-24）

- **代码与定向回归：**合并最小路由窗口下重复的 incomplete-history 提示，授权原文搜索提示继续明确禁止推断缺失要求；最小窗口测试与 `TestH09LongHistoryFollowupIsMarkedForAuthorizedSearch` 通过。S09-38 进程重启测试夹具修复了父进程可能在子进程退出与信号文件读取之间竞态误报的路径；`TestCloudTaskMCPUnknownOperationSurvivesNodeAndTaskWorkerRestart` 在本地 PostgreSQL 连续 5 次通过。
- **数据库证据：**本地 PostgreSQL 定向用例 `TestPostgresTaskToolFailurePersistsSafeNonRetryableEvidence`、`TestPostgresAgentHostMemberGrantRevocationAndRegrantFence`、`TestPostgresAgentRecoveryRejectsRegrantedHostPermission` 均通过。定向运行的 `TestRuntimeToolExecutorRenewsRuntimeLeaseDuringLongOperation` 通过。
- **全量命令：**`make test race cover` 通过，coverage 总计 45.1%（当次未设置 `CH_TEST_DATABASE_URL`，DB 子进程集成用例跳过）；`make generate`、本次修改 Go 文件的 `gofmt -d` 及 `git diff --check` 通过。`make lint` 退出失败，当前全仓报告 32 项 lint 问题；本轮涉及路径没有剩余 lint 报告。
- **集成结果：**`CH_TEST_DATABASE_URL=<本机一次性 PostgreSQL> make it` 退出失败，Worker 包有两项未通过：`TestCloudDSHBackgroundOutputContinuationAfterLeaseReclaim` 报 `dsh tool result checkpoint has an unsupported error`，`TestConversationSummaryDSHMainAndSideChatsContinueAfterLongHistoryRestart` 的首条路由状态为 `waiting_user`。两项分别定向复跑仍失败，未修改其所在测试/实现路径。首次整包运行中的 S09-38 信号竞态已修复并由 5 次定向重复验证覆盖；修复后未再次运行整套 `make it`。OpenSandbox 集成因缺少专用本地服务环境而按 Makefile 跳过。
- **边界：**仅使用本地隔离 PostgreSQL、合成 MCP provider 和本地测试代码；未使用外部 API key，未访问测试 Portal、远端主机或外部 Provider。M09 总项及未达到完整验收的子项保持进行中。

### S09-41 M09 恢复用例复核与集成验证边界（2026-11-24）

- **背景任务恢复：**`TestCloudDSHBackgroundOutputContinuationAfterLeaseReclaim` 通过。测试夹具让父 Agent 在后台子任务启动后停留于下一次模型调用，随后终止真实 Node 子进程并由新 TaskWorker 从持久 checkpoint 恢复；子任务成功结果仅被父任务按 checkpoint 游标读取一次。checkpoint 对未知工具结果的严格校验保持原样。
- **长历史摘要恢复：**`TestConversationSummaryDSHMainAndSideChatsContinueAfterLongHistoryRestart` 通过。单条 compaction 源消息不超过 2 KiB 路由预览上限，合成路由模型读取请求中最后一条当前消息，避免旧历史 envelope 被当成本轮输入；用例核对 10 次 summary 和 39 次 route 调用。
- **重复与数据库回归：**`TestCloudTaskMCPUnknownOperationSurvivesNodeAndTaskWorkerRestart` 在本地 PostgreSQL 连续 5/5 通过。工具失败证据、Host grant 撤销/regrant、recovery 授权栅栏、两类具名 Workspace 等待 checkpoint、5 分钟 Retry-After 等待与 48 小时超限不重派等 7 个 PostgreSQL 定向用例通过。`make it` 中 Worker 包完整通过（388.837 秒）。
- **全量集成未完成：**`CH_TEST_DATABASE_URL=<本机一次性 PostgreSQL> make it` 的 Store/PostgreSQL 包运行约 16 分钟时被中断以取得栈信息；当时位于 `TestPostgresTaskAgentActivityIsOrderedAndFenced` 的 Goose 临时数据库迁移。命令因此退出失败，不能记为全量通过，也没有证据表明该处是 M09 断言失败。OpenSandbox 按 Makefile 规则跳过，因为未配置其专用服务。
- **质量门禁：**修复本轮测试代码的忽略返回值问题后，`make lint` 仍报告 32 项全仓问题；本轮修改的两个 Worker 集成测试文件无 lint 报告。`gofmt -d`、`git diff --check` 通过。
- **状态及环境：**M09-01 至 M09-06 尚有双端故障链路、通用 durable blocker、外部真实连接器和生产 Portal 重启装配等验收未完成，保持进行中。全程仅使用本地容器、合成 Provider 和本地测试进程，未访问外部 Portal、主机或 Provider。

### S07-21 远端部署 PC 短文本交付冒烟（2026-11-24）

- **环境与操作：**使用用户已经启动的实际 `morde-pc`，将服务地址设为用户提供的已重新部署 Portal，并通过提供的测试账号登录。PC 会话列表包含多条既有验收旁聊；选中一条已有步骤 06 Task 的旁聊后，发送“请只回复：PC远端连接验收成功。”。
- **结果：**PC 在同一旁聊中显示用户消息及精确回复“PC远端连接验收成功。”；没有登录错误，短文本交付可见。该证据仅覆盖当前 Portal 的 PC 登录与一轮短文本交互。
- **既有状态与边界：**所选旁聊在本轮操作前已有步骤 06 Task，任务详情为“等待你处理”、`Task.validation` 为“待验证”；任务工作项显示此前的 `file_write` 已完成，恢复状态核对待确认。本轮未对该 Task 执行续跑、停止或修改，也未读取/修改其云端文件。未上传文件、未操作数据库或账号。此冒烟不覆盖独立会话隔离、真实 Task/DSH 完成、验证 PASS、同 Task steer 与完成提交竞争、客户端重开恢复或 iOS/跨端；M06-03 与 M07-01–04 继续保持未完成。
- **本地回归复跑：**`go test ./internal/app -run '^TestConversationRoute' -count=1`、`go test ./internal/worker -run '^(TestFitConversationRouteContext|TestTrimConversationRouteCandidates|TestConversationRouteActiveTaskControlEvidenceFitsMinimumWindow)$' -count=1`、`go test ./internal/app -run 'TaskValidation' -count=1`、`go test ./internal/worker -run 'TaskValidation' -count=1` 均通过；`git diff --check` 通过。它们是本地定向回归，不代表远端验证通过。

### M06 云端 PC 单文件写入与同 Task 读回尝试（2026-11-24）

- **授权与范围：**用户明确授权只为步骤 06 创建一个合成测试文件，不上传本地文件。通过实际 `morde-pc` 的新隔离旁聊提交单文件验证 Task；未访问其他 Task、终端、网络或服务器文件。
- **观察到的结果：**Task 工作项详情显示 `file_write` 已完成、Host 工具结果已保存、执行位置为云端电脑，参数是相对路径 `morde-step06-positive-20261124-c3p8h6.txt`。原始写入正文未在 UI 展示。Task 状态为“等待你处理”，`Task.validation` 为“待验证”。
- **读回尝试：**两次在同一旁聊明确指定这条 Task 和同一路径要求只执行 `file_read`，PC 均回复“分类暂时不可用，请说明要操作哪个任务”。没有读回调用、字节比较、Task validation review 或 PASS 证据。没有创建第二个文件、重写/删除该文件，也未改动服务器或数据库。
- **结论：**只确认写入工具调用完成，不确认文件内容；该单文件仍留在 Task Workspace。此结果不是 M06 正向验收，M06-01–04 继续未完成。后续需先解决现有 Task 的续接/路由，再由同一 Task 只读回当前路径，不得另建文件或跨 Task 读取。
- **代码路径复核：**本地 `ConversationRouteWorker` 在分类输出无效时，对显式 Task 控制意图采用澄清兜底；自动 steer 仅允许 running 且权限/执行范围匹配的目标。此设计可避免未知副作用被自动重放，但没有提供当前 `waiting_user` Task 的只读续接。最新远端错误日志未检查，不能据此断言本次触发原因；没有改动路由实现。

### S09-42 M09-04.1 拒绝/过期审批证据边界（2026-11-24）

- **验证：**`go test ./internal/app -run '^(TestCloudDSHMCPRejectedExternalCallNeverDispatches|TestCloudDSHMCPExpiredExternalCallNeverDispatches)$' -count=1` 通过；应用层 Broker 在审批拒绝或过期后没有派发 MCP 调用，也没有新增操作账本记录。
- **边界：**不覆盖完整 TaskWorker/checkpoint 恢复。拒绝后 DSH 可能调用模型生成最终说明，后续 E2E 应断言原副作用没有重派，不要求模型请求为零。M09-04.1 保持进行中；只使用本地合成测试。

### PCUX-01 R19/R24 局部实施、回归和环境边界（2026-11-24）

- **基线与范围：**起始源码 HEAD `6dd599cf`，初始工作树干净；一体化方案和四张本地参考截图存在。项目约定引用的 `docs/design/ice-cream-blue/morde-icecream-blue-ui-spec.html` 当前不存在，未恢复旧文件。`127.0.0.1:7080` 无监听，本地 Portal/DSH/Guardian 未运行。当前没有可完成真实 DSH/模型语义验收的本地服务。
- **R19 实现：**`ConversationRouteHasExplicitTaskWorkIntent` 和 worker fallback 将明确执行型独立请求路由为 `new`；显式控制只在可校验引用、可靠前序或完整候选集唯一活动 Task 时绑定；嵌套礼貌前缀继续/停止可识别。候选不完整、历史缺失/不可用、高风险修改保持澄清；只读 `tool` 决策不会被误改。具体代码和约束见一体化 TODO 的 R19、分步 M02-10。
- **R24 实现：**Portal 对 search、web read、file、shell、browser、cloud computer 的通用结果添加按类型摘要和文件标题别名；401/403/404 等详情错误优先于缓存摘要。合成 fixture 只验证摘要映射，不证明真实工具事实、DSH 执行或 PC 体验。
- **自动化验证：**`cd server && go test ./internal/app ./internal/worker -count=1` 通过；路由聚焦组 `go test ./internal/app ./internal/worker -run '^TestConversationRoute' -count=1` 通过。`cd web/portal && npm run typecheck` 通过；`npm test -- src/routes/Assistant.test.tsx` 通过，232/232。临时 PostgreSQL 上 `TestConversationRoutePersistsAndRevalidatesLongMessagePageManifest`、`TestConversationMessageUploadHTTPProtocolPersistsAndReplays`、`TestConversationMessageUploadPreservesLongTextAndIdempotency`、`TestReadCurrentConversationMessageChunkReconstructs200KiBSource` 4 项通过；这仅验证持久化、分块和读回，不验证模型语义理解。
- **全量本地检查：**`make test` 与 `make race` 通过；首次全量 `make cover` 出现 `TestConversationRouteWorkerFallbackBindsExplicitControlToOneTask/现在请帮我继续当前任务并读取结果` 单条失败。该用例单独、带覆盖率、路由测试组复跑均通过；其后完整 `make cover` 通过，总覆盖率 45.1%。首次偶发失败保留为复验记录。`CH_TEST_DATABASE_URL=<本地一次性 PostgreSQL> make it` 运行约 20 分钟后在 PostgreSQL/临时 Goose 迁移阶段中止，没有证据表明是断言失败，不作为通过。`git diff --check` 通过。
- **PC 实际启动边界：**通过 `MORDE_TEST_USER_DATA=/tmp/morde-muse-pc-r19r24-20261124 make pc` 执行当前源码 PC 构建；Portal 与 Workbench 构建成功，Electron 启动。界面仍显示既有会话历史，不能确认账号/会话数据隔离；没有点击、发送消息或执行任务，并停止了本次启动。随后只读进程检查发现既有打包版 `morde-pc` 与另一组使用 `/tmp/morde-m09-interrupted-reverse-pc-20261124` profile 的 Electron 进程仍存在；它们可能属于其他会话/验收，本轮未触碰。故不能确认 CUA 窗口和 Electron 进程的归属，也不把此次记作 PC 功能验收。继续 PC 操作前必须有隔离的本地 Portal/DSH/Guardian 和可区分的测试窗口；本轮无外发文件、发送消息或修改远端服务。
- **桌面与 DSH Runtime 套件：**`cd clients/desktop/harness/desktop && npm test` 通过，289/289；`cd runtime/morde-cloud-runtime && npm test` 通过，241/241。桌面结果只证明 IPC、认证/会话隔离合同及同步等自动化用例；Runtime 结果包括受控模型 18 KB 正文送入、长会话压缩/恢复。它们没有运行用户 PC 对话或真实 Provider/Guardian，不能替代 T45–T54、T49/T50 正向语义验收。
- **R00A PostgreSQL 定向验证：**一次性本地 PostgreSQL 16.15 容器仅绑定 `127.0.0.1`、无数据卷；`CH_TEST_DATABASE_URL=<本地隔离 DSN> go test ./internal/store/postgres -run '^(TestConversationMessageReceiptIsAtomicAndScoped|TestConversationMessageReceiptRollsBackWhenRouteReceiptFails|TestConversationMessageUploadPreservesLongTextAndIdempotency)$' -count=1 -v` 通过，3/3。覆盖服务实例/账号作用域、收件与路由原子回滚、长文本上传和同一消息 ID 幂等。容器已停止并自动删除。该证据仍不覆盖实际 PC 断网重连、关机恢复或跨端接续。
- **R01 预算合同定向验证：**`cd server && go test ./internal/app ./internal/worker -run 'ModelGateway|TaskModelRequestReportsOversize|ConversationRouteBudget|RouteBudget' -count=1` 通过。该运行使用测试替身，不包含本地真实模型/provider；它证明受控预算预检/超限和未知用量路径仍有保护，不证明线上“写入后第二轮”根因或完整多轮语义，R01 继续待真实模型复现。
- **服务端 lint：**`cd server && make lint` 失败，列出 32 项（errcheck 4、errorlint 5、gofmt 1、goimports 1、ineffassign 1、staticcheck 19、unused 1）。对照本轮改动文件，32 项均落在未修改文件；本轮 Go 路由测试通过，但全仓 lint 仍是未清理的基线问题。此次未改动无关 lint 文件。
- **其他限制：**改动 Portal 文件 ESLint 报告 5 项既有 React render 阶段 ref 访问错误及 1 项依赖警告；对比 HEAD 源码确认这些问题在本轮前已存在。R20 失败/等待状态的原会话 durable 回复链、R22 MCP Apps 宿主和 R23 侧栏入口迁移未实现；没有为绕过依赖而删除旧 UI。T47–T53 保持未执行/阻塞；T49/T50 长文语义正例、T54 真实工具事实未通过。Muse 未公开机制未作推断。


### PCUX-02 原对话审批入口与任务动态侧栏收敛（2026-11-24）

- **实现：**`Assistant.tsx` 将当前 Task 的待批 `TaskApprovalCard` 放在同一会话最新关联用户消息下；批准/拒绝仍走现有审批响应 API，并绑定 approval version 与幂等键。任务详情侧栏不再提供批准/拒绝按钮；同一审批的等待/处理状态仍来自服务端 Task projection。
- **回归：**`cd web/portal && npm test -- src/routes/Assistant.test.tsx` 通过，233/233；`cd web/portal && npm run typecheck` 通过。用例验证原对话中卡片可见并能发起批准，任务动态无审批操作；另验证过期请求以只读状态呈现。
- **边界：**这是 React 组件测试，不是 MCP Apps；未实现 MCP UI resource/隔离宿主/消息桥，未验证审核区双位置同步，也未在实际 `morde-pc` 上操作。R22、T52/T53 保持未完成，R23 仅移除了侧栏审批动作；中断说明、停止/恢复入口、验证及 Workbench 旧控件仍待按依赖迁移。没有操作其他 PC/Electron 进程、远端服务、真实审批副作用或用户数据。

### PCUX-03 原对话任务动作与任务动态精简（2026-11-24）

- **实现：**当前会话最新关联用户消息下承载版本化澄清、需要时的浏览器登录交接，以及仅对账本标记可安全重试的失败工作项的显式重试。重试仍使用 `POST /api/tasks/:id/steps/:step_id/retries`，提交源步骤 ID、Task 修订、尝试次数和幂等键；冲突时刷新状态，未知副作用只说明结果尚未确认，不提供重试。任务动态移除审批/验证与证据面板、停止和任务级 Workbench 观察/成果入口；全局 Workbench、服务端验证及账本保留。
- **回归：**`cd web/portal && npm test -- src/routes/Assistant.test.tsx` 通过，222/222；`cd web/portal && npm run typecheck` 通过；`git diff --check` 通过。测试覆盖不打开任务动态也能查看/提交澄清、登录交接和安全重试，限流窗口未到时不显示重试，未知副作用不得重试，旧任务动态控件不再出现。
- **未通过/未测：**用户消息下“任务已中断……查看任务详情”的机械状态行仍存在；停止当前任务目前只能作为原对话中的自然语言请求提交，当前组件测试只验证消息发送而非服务端确实取消了指定 Task。尚未实现失败/等待终态的持久化自然语言说明、MCP Apps 审批资源/安全宿主和审核区同审批联动。没有实际操作 `morde-pc`；实际 PC + DSH、审批副作用和跨端验收继续阻塞。此次没有触碰其他 PC/Electron 进程、远端服务或用户数据，也没有向外发送文件或消息。

### R20-AUDIT-01 失败回执链路边界（2026-11-24）

- **代码审计：**`queueConversationResultInTx` 仅在 `task.result` 且 Task 为 `completed` 时创建成功结果来源；后续 `enqueueConversationResultReviewInTx`、`loadConversationTaskResultReviewInTx` 和最终发布再次核对 completed 状态、结果文本、当前修订、事件序号及内容摘要。Task 取消则由 `task_stop.go` 中的独立 Stop Worker 最终收敛。
- **方案要求：**保留上述成功验证/发布栅栏。R20 需新增有身份、去重和发布前终态校验的持久终止/等待说明来源，并同时接入普通失败终止与 Stop Worker；模型或预算不可用时显示明确的事实回退，不假装为 AI 回复。此审计不是 R20 实现或运行验收，T47–T48 仍未通过。

### R19 回归补充：显式搜索与活动任务边界（2026-11-24）

- **修正与保护：**分类器不可用时，明确开发/修复等执行请求可创建独立 Task；显式搜索/浏览仅在当前路由快照没有活动 Task 候选、未决前序或显式 Task 引用时作为新 Task。信息类短问（如“搜索算法是什么”）不因关键词被强制改成任务；存在活动候选时也不把“查阅文档”自动判为独立新任务，原上下文分类/澄清规则继续生效。精确任务控制、高风险澄清与未知副作用限制不变。
- **验证：**`cd server && go test ./internal/app ./internal/worker -run 'ExplicitTaskWork|ExplicitSearch|FallsBackToNewForClearIndependentWork' -count=1` 通过；随后 `cd server && go test ./internal/app ./internal/worker -count=1` 通过。`CH_TEST_DATABASE_URL` 未设置，本轮未运行 PostgreSQL 集成；未使用 PC/真实 DSH/模型，T45–T46 仍需实际 PC + 本地真实服务验证。
- **前序边界复核：**补充用例验证明确搜索在前序未决时继续澄清，不会借通用搜索动词创建新 Task；实现复用独立搜索条件，而非扩大一般“执行意图”词表。当前本机虽有 PostgreSQL 容器，但未提供专用隔离 DSN；未连接或修改这些容器。
- **结果复核保护：**分类失败时的显式搜索回退另加 `ResultReview` 护栏，待核对结果的消息不会被改派为新 Task；直接分类边界测试及 `go test ./internal/worker -count=1` 通过（2026-11-24）。

### R19/R21 本机临时 PostgreSQL 路由与长消息回归（2026-11-24）

- **隔离方式：**启动单独的本机 PostgreSQL 临时实例，仅监听 `127.0.0.1` 随机端口；使用专用合成数据库执行测试，测试进程退出时停止该实例。未连接机器上已有数据库、其他会话容器或远端服务。
- **回归：**`go test ./internal/store/postgres -run '^(TestConversationRoutePersistsAndRevalidatesLongMessagePageManifest|TestConversationRouteSnapshotBoundsCandidateSetsWithoutBlockingRouting|TestConversationRouteCreatesOneHostlessTaskAndRecordsRevisionIntent|TestConversationRouteStatusReadsTaskWithoutCreatingOrStopping|TestConversationMessageUploadPreservesLongTextAndIdempotency|TestConversationMessageReceiptIsAtomicAndScoped|TestConversationMessageUploadHTTPProtocolPersistsAndReplays|TestReadCurrentConversationMessageChunkReconstructs200KiBSource|TestConversationMessageReceiptRollsBackWhenRouteReceiptFails)$' -count=1 -timeout=10m` 通过；覆盖 9 个定向持久化用例的路由快照、Task 建立/状态只读、长文清单、上传重放幂等、200 KiB 分块读回及收件原子回滚。
- **边界：**仅为合成 PostgreSQL 集成回归，不含 PC UI、分类模型语义、DSH 或真实 Provider；不关闭 T45/T49/T50。

### R24-DATA-AUDIT-01 工作项真实详情字段审计（2026-11-24）

- **代码核对：**TaskStep detail 已有 owner/Task/Workspace 授权复核、命令执行证据脱敏/有界回读、unknown/cancelled 隐藏未确认输出等保护；对应 `server/internal/app/task_step_detail.go`、`task_step_execution.go`、Portal `Assistant.tsx`。
- **修复：**TaskStepDetail 现在向有权 Task 读取者返回已存成功 web search/read 结果的受限 `content_evidence`：预览最多 4 KiB、全文 SHA-256 与截断标记；保留任务读取授权、密文/AAD/revision/hash 校验、凭据模式筛查与 no-store。同步更新 `server/openapi/portal.yaml`，运行 `npm --prefix web/portal run generate:api` 更新 `web/portal/src/api/schema.d.ts`。Portal 以 plain text 呈现预览，提醒它不是结构化来源链接或独立核验；非成功步骤不显示内容证据。
- **验证：**`go test ./internal/app -run 'TestTaskServiceReturnsBoundWebContentEvidenceToAuthorizedTaskReader|TestTaskToolContentEvidence' -count=1`、`go test ./internal/api -run '^TestTaskStepDetailRouteIsNoStoreAndRejectsQueryOrBody$' -count=1` 通过；`npm --prefix web/portal test -- --run src/routes/Assistant.test.tsx` 通过，236/236；`npm --prefix web/portal run typecheck` 与 `git diff --check` 通过。合成测试覆盖授权后证据回读、UI 纯文本显示和未知步骤隐藏。
- **剩余缺口：**`content_evidence` 是结果文本预览与全文哈希，不是结构化 `sources`/可点击 URL 清单；页面文案已同步改成“已记录网页内容片段”，不能称之为来源核验。文件、浏览器、云端电脑详情仍有泛化项，失败原因只翻译部分固定摘要，Host 外工具没有统一执行耗时。未运行数据库集成或实际 PC/DSH T54；这些均保持未验。

### 最新 Portal 全量串行回归（2026-11-24）

- **命令：**`npm --prefix web/portal test -- --run --maxWorkers=1 --no-file-parallelism --reporter=dot`
- **结果：**最终回归后 Assistant 组件单测 237/237、Portal 类型检查通过；67 个测试文件中 49 个通过、18 个失败；882 条测试中 839 条通过、43 条失败。43 条失败全部位于本工作树未修改的测试文件；组件回归包含 R24 网页内容证据纯文本显示、未知步骤隐藏及已知工作项失败原因的中文说明。
- **限制：**本轮未逐项重新复现并归因 43 条全量失败，不能断言具体失败全部由既有改动引起或已修复。按项目约定未打开普通用户 Web；没有在实际 `morde-pc` 操作 R24 详情 UI，因此 PC 用户体验仍待验。

### R14-DEFECT-01 分类失败兜底不能抢走结果复核（2026-11-24）

- **发现与根因：**复核 R19 的 worker fallback 时发现，结果复核上下文已由执行型意图和搜索兜底排除，但“明确重新开始新任务”分支仍未检查 `ResultReview`。分类服务不可用时，该不一致可能把待复核结果回执改成新 Task。
- **修复与回归：**在明确新任务回退上也要求 `ResultReview == nil`；扩展 `TestConversationRouteWorkerFallsBackToNewForExplicitSearchWithoutActiveTask`，直接验证结果复核上下文不会被搜索或显式重开意图抢走。定向测试通过；最新联合 `cd server && go test ./internal/app ./internal/worker -count=1` 通过（app 21.901 秒、worker 58.868 秒），`go test -race ./internal/app ./internal/worker -count=1` 通过（app 46.253 秒、worker 66.202 秒）。完整 `cd server && make test race cover` 通过，总覆盖率 45.2%；该次未设置 `CH_TEST_DATABASE_URL`，不能计作完整 DB 集成通过。`make lint` 仍报 32 项，均在本轮未修改路径，路由变更文件无 lint 报告。
- **范围边界：**这是服务端本地自动化中的一条缺陷回归，不是实际用户 PC 复现；不关闭 R14，也不代表 10 条冒烟、54 条核心场景或真实 DSH/模型体验已完成。当前无隔离 PostgreSQL DSN，未运行 DB 集成测试。

### R14 评测汇总基础（2026-11-25）

- **实现：**新增 `server/internal/evaluation/summary.go` 的 `SummarizeRun`，在完整校验 suite 与 run 后生成描述性数据：P0/P1 样本量、准则/标签评分分布、P0 hard-gate 失败及 provider/model/prompt/skill/DSH/build/tool-permissions provenance。N/A 独立于适用分母；未记录的 latency/actual cost 显示 `not_recorded`，不估算总分或通过阈值。
- **验证：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/evaluation -count=1` 通过；覆盖 N/A 不充当 pass、分层分母、P0 硬门禁、来源排序不改动输入，以及无效/不完整运行不产生部分报告。
- **边界：**汇总器不运行模型或 Judge，不采集真实用户对话；此项不构成缺陷复现/修复闭环，不关闭 R14/M11-01–04，也不代表 10 条冒烟、54 条场景、实际 PC 或真实 DSH 通过。

### R21 8 KiB 字节/字符入口边界（2026-11-24）

- **发现与修改：**未发现前端或服务端把 8 KiB 当成消息硬上限。`message-upload.ts` 用 UTF-8 字节决定 32 KiB 后是否分块上传，单条上限为 8 MiB；服务端直接消息限制为 32,768 字符，上传路径为有摘要校验的 16 KiB 分块。本轮只补充边界测试，不调高预算、不改上传限制。
- **验证：**`cd server && go test ./internal/app -count=1` 通过，其中收件单测覆盖 8,191/8,192/8,193 ASCII 字节和同等 CJK 字符数，含 `<`、`&`、emoji；`cd web/portal && npm test -- src/app/message-upload.test.ts src/routes/Assistant.test.tsx` 通过，226/226，直接阈值单测覆盖 ASCII/CJK/emoji 的 UTF-8 字节边界；`npm run typecheck` 在新增前端用例后通过。
- **结论与边界：**这些用例证明 8 KiB 字节/字符不会被入口误截断，不等于 8,192 tokens；现有受控 Runtime 18 KB 正文回归、200 KiB 分块重构证据不等于真实模型理解。当前无隔离本地 DSH/真实模型端点，实际 PC + 真实模型的首/中/尾语义及 1 MiB 全文正向验收仍阻塞，T49/T50 不得标通过。未上传或外发文件，未连接其他 PostgreSQL 容器。

### R19/R21 独立 PostgreSQL 路由与长消息回归（2026-11-24）

- **环境：**为验证持久化路径，另启一次性 PostgreSQL 16 容器，端口仅绑定 `127.0.0.1`、无数据卷；没有连接现有 `morde-m09-verify-postgres`、`morde-local-postgres` 或其他会话容器。
- **回归：**`CH_TEST_DATABASE_URL=<该容器 DSN> go test ./internal/store/postgres -run '^(TestConversationRoutePersistsAndRevalidatesLongMessagePageManifest|TestConversationRouteSnapshotBoundsCandidateSetsWithoutBlockingRouting|TestConversationRouteCreatesOneHostlessTaskAndRecordsRevisionIntent|TestConversationRouteStatusReadsTaskWithoutCreatingOrStopping|TestConversationMessageUploadPreservesLongTextAndIdempotency|TestConversationMessageReceiptIsAtomicAndScoped)$' -count=1 -timeout 10m` 通过，6/6；随后 `TestConversationMessageUploadHTTPProtocolPersistsAndReplays`、`TestReadCurrentConversationMessageChunkReconstructs200KiBSource`、`TestConversationMessageReceiptRollsBackWhenRouteReceiptFails` 定向组通过，3/3。
- **边界：**覆盖持久化路由快照、长消息页清单、上传重放幂等、分块读回与收件回滚；不覆盖分类模型语义、真实 DSH、实际 PC 交互或全包 `make it`，不据此关闭 T45、T49 或 R00A。该容器会在本轮测试结束后停止并删除。

### R00 实际源码 PC 登录隔离核对（2026-11-25）

- **环境与结果：**运行 `MORDE_TEST_USER_DATA=/tmp/morde-pc-codex-muse-20261125 make pc`，Portal 与 Workbench 源码构建完成，Electron 使用当前工作树 `resources/morde.html` 启动；用户提供的测试服务/管理员登录成功，进入本地 PC 承载的 `/assistant`。
- **阻塞与止损：**登录后服务端返回账号已有主会话及历史消息，证明临时客户端 userData 不隔离账号级远端对话。为避免混入或读取更多用户历史，本轮未发测试消息、未新建 Task、未上传文件；未操作或修改数据库/密码。停止了本轮源码 PC 进程并清理由本轮创建的临时 profile。需要独立测试账号或干净测试服务端数据，才能安全继续 PC 对话/任务验收。
- **状态：**只确认当前源码客户端可启动并能登录；R19/R20/R21/R23 的 PC 交互与真实 DSH/模型验收仍阻塞。不能将此登录核对记为 Muse 体验通过。

### PCUX-04 原对话停止请求安全边界与 R20 服务端事务审计（2026-11-24）

- **实现：**停止入口仍复用现有 Task action API，不新增停止状态机。关联用户消息按 `task_id` 或 `related_task_id` 找最新关联；只对本用户、本会话、可停止的 Task 显示操作。缺少有效修订时只提供刷新；请求前重读并核对状态/两项修订，复用幂等 key；状态文案区分排队、运行、等待用户、暂停和停止待确认。任务动态继续不提供停止操作。仍保留旧机械中断行，等待 R20 新交付路径接通后再删除。
- **前端回归：**`npm --prefix web/portal test -- --run src/routes/Assistant.test.tsx` 通过，234/234；覆盖 related_task_id 最新关联、缺修订、状态/修订竞态、丢响应后幂等重试及发起人/会话/终态隔离。`npm --prefix web/portal run typecheck` 通过。
- **其他本地回归：**`npm --prefix web/portal test -- --run src/app/k2-task-projection.test.ts src/api/client.test.ts` 通过，2 个文件、6/6。K2 测试不再读取已删除的旧方案文件，改用仓库内合成 fixture；未恢复旧文档。`cd server && make test`（`go test ./...`）与 `make race`（`go test -race ./...`）、`go test ./internal/api -run '^TestTaskAction' -count=1` 及 `go test ./internal/app ./internal/worker -count=1` 均通过；`CH_TEST_DATABASE_URL` 未设置，因此这两次全包命令不含 PostgreSQL 集成环境。`cd runtime/morde-cloud-runtime && npm test` 通过，241/241；`cd clients/desktop/harness/desktop && npm test` 通过，289/289。以上均为本地自动化/fixture。
- **全量 Portal：**`npm --prefix web/portal test -- --run --maxWorkers=1 --no-file-parallelism --reporter=dot` 失败：67 个文件中 49 个通过、18 个失败；879 项中 836 通过、43 失败。失败分布于 HostMemberManager、ApiKeys、Clients、Codex、Connections、Downloads、GoalsAndSchedules、Hosts、NewHost、Notifications、PersonalData、Sites 及多个 admin 测试；Assistant 组件套件通过。根因尚未逐项复现，不宣称这些失败是本轮代码引入或已修复。`git diff --check` 通过。
- **R20 代码边界与契约阻塞：**成功结果审核/发布仅接受 completed 当前修订；不得复用该路径发布失败。可安全入队的挂点分别为 `CommitTaskProgress` 最终事件及中断 snapshot 同事务，以及 `CompleteTaskStop` 在确认 Agent 已停、操作已对账并提交最终事件后。建议新增 `(task_id,event_sequence)` 去重的终态 outbox/worker，并在发布前复核终态、修订、后续 steer、授权与成员资格。终态 ModelGateway 的预算预留、结算和崩溃恢复幂等合同尚缺。`server/AGENTS.md` 要求的 `docs/实施/00-总览与公共约定.md` 在工作树与 HEAD 均不存在，且本轮约束禁止恢复旧文档；因此本轮没有新增通知代码或迁移，未用内存队列替代持久 outbox。T47–T48 未运行；停止已受理或 Task 进入 `cancelling` 不可报告“已停止”。具体最小契约已记入步骤 09 TODO「问题记录」。
- **静态检查：**对本次改动文件运行 ESLint 后，Assistant.tsx 有 5 项既有 render 阶段 ref 访问错误及 1 项 Hook 依赖警告；新增停止逻辑与其余本轮改动文件无 lint 诊断。未将目标文件 lint 结果写作全量 lint 通过。
- **R22 MCP Apps 能力审计：**`server/internal/mcp/observation_app.go` 注册的 `ui://morde/desktop-observation` 是只读观察 App；`TaskApprovalCard.tsx` 仍是 React 组件，`morde-pc` 未发现通用 MCP App UI renderer/host。继续核对本地 DSH：`packages/mcp/mcp-resources` 的 `registerResourceTools`/`renderResourceResult` 只将 MCP resources list/read 接入模型并投影成文本；`packages/client/ui-approval` 处理 DSH 自有 Host permission Remote Event，`packages/experimental/client-ui-action-cards` 展示 `propose_action`，都不是 MCP Apps resource sandbox/renderer。对话与审核区共用同一后端审批身份和 API，但不是同一 MCP App 实例。R22 需要新增受限 UI 资源/宿主桥接和隔离验收；本轮未改 MCP Apps 代码。
- **PC 与外部边界：**`make -n pc` 只确认目标会启动 Electron 源码客户端；本机没有隔离 Portal/DSH/Guardian 服务，默认 profile 可能已有服务地址。为避免意外连接远端或操作其他会话，未执行 `make pc`、未登录远端、未上传/发送文件或修改部署。故没有实际 PC 停止操作、服务端最终取消、真实 DSH/模型语义或审批 MCP Apps 验收；T47–T48、T51–T54 中未覆盖的 PC+D 层继续阻塞。

<a id="r02-r05-dependency-sync-audit-2026-11-24"></a>
### R02/R05 依赖与同步安全复核（2026-11-24）

- **数据库证据更正：**此前未设置 `CH_TEST_DATABASE_URL` 的裸 `go test ./internal/store/postgres ...` 调用会在 `newTemporaryStore` 中跳过集成测试；当时的 `ok` 输出不能作为 PostgreSQL 通过证据。本节以下数据库结果均为本轮另启的一次性 PostgreSQL 16 容器后重新运行所得。容器只绑定 `127.0.0.1`、无数据卷，结束后已停止并自动删除；未连接其他会话数据库。

- **R02 依赖审计：**跨 Task `dependency_task_ids` 已有 worker 领取门控，前置 Task 必须完成且具有当前 revision 与非空结果，依赖 Task 才能领取；本地 PostgreSQL 原测试 `TestConversationRouteTaskDependencyWaitsForAndReceivesExactResult` 验证了前置未完成时不领取、完成后收到准确结果。本轮又发现创建依赖时没有 Project ID 对齐检查。修复后候选读取限于当前 Project，事务插入前再次核对同一 Project。以一次性数据库重新运行 `CH_TEST_DATABASE_URL=<本机一次性 PostgreSQL DSN> go test ./internal/store/postgres -run '^(TestConversationRouteTaskDependencyWaitsForAndReceivesExactResult|TestConversationRouteRejectsDependencyOutsideProjectScope)$' -count=1` 通过，2/2；新测试使用两个合法 Project 会话，确认跨范围 Task 不进入当前候选、依赖请求冲突且不创建 Task。
- **R02 未完成部分：**`PlanStep.depends_on` 目前只有结构验证和持久化，尚未绑定实际工具/子 Agent 调用身份与应用确认的完成证据，因此没有安全的派发门控；模型填写的 `PlanStep.Status` 不能当完成凭据。失败/取消/unknown 的前置 Task 会阻止领取，但依赖 Task 可能保持 queued，没有持久阻塞原因或用户可见恢复路径。单范围依赖门控通过不代表 T07 完整通过，PC/真实 DSH 仍未验收。
- **R05 静态边界：**文件同步已有目录设备号/inode、授权和范围复核、固定默认 Host、点击触发、applied 回执基线及未知状态恢复。代码审计确认 Linux 路径原子操作不能阻止持有旧 inode 文件描述符的非协作 Host 写入；Morde 自身同项目上传会话现由 PostgreSQL 锁串行化；Host 外部并发修改仍可能留下部分应用。后续 CAS 冲突不会推进 baseline。初始“错误基线”是风险假设，后续没有错误 baseline 的测试证据。扩展属性、ACL、符号链接时间戳也未全部纳入比较。
- **R05 本轮本地回归：**`go test ./internal/app -run 'TestApplyLiveProjectUpload(PreservesConcurrentChanges|WritesSharedDirectory|MovesUnchangedRenamedFileInSharedDirectory)|TestProjectUpload(BaselineComesFromHostConfirmedSourceNotWorkspaceRevision|DestinationConflictAllowsEmptyRegisteredRoot)' -count=1` 通过，5 项；另在临时 PostgreSQL 上执行 `TestAgentWorkspaceProjectUploadCommitsDirectlyWithoutMaterialization`，1/1 通过。R02/R05 联合 PostgreSQL 定向组（下方列出）共 16/16 通过，其中包含 6 项项目上传/冲突用例。它们使用合成数据库、临时目录和本地测试替身；不是完整 T16–T18，不能证明实际 PC 或真实云端同步。实际文件传输受本轮本地数据限制继续阻塞。
- **本轮实际数据库命令：**`CH_TEST_DATABASE_URL=<本机一次性 PostgreSQL DSN> go test ./internal/store/postgres -run '^(TestPostgresTaskSubmissionAndMessageReceiptReplay|TestPostgresConcurrentMessageReceiptReplaySurvivesTaskStateChange|TestConversationRouteTaskDependencyWaitsForAndReceivesExactResult|TestConversationRouteRejectsDependencyOutsideProjectScope|TestConversationRouteSteersOnlySafeRunningTaskSupplement|TestConversationResultAggregationConcurrentRevisionCannotPublishOldResult|TestConversationResultAggregationQueuesSingleAndPreservesStream|TestPostgresTaskStopSettlesToolActivitiesWithoutAssumingUnknownResults|TestPostgresTaskLeaseFencesOperationAndRecoversUnknown|TestPostgresTaskValidationEvidenceIsRevisionBoundAndTransactional|TestWorkspaceProjectUploadUsesInstallationCredentialWithoutSyncthingBinding|TestWorkspaceProjectUploadPreservesRemotelyModifiedFileWhenLocalSnapshotDeletes|TestWorkspaceProjectUploadReceiptRejectsConcurrentBaselineAdvance|TestProjectUploadConflictDoesNotApplyNonconflictingMutations|TestWorkspaceProjectUploadConflictsWhenBindingVersionChanges|TestFirstProjectUploadConflictsWithExistingDestinationWithoutTransfer)$' -count=1 -timeout=10m`：通过，16/16；另单独重跑 `TestConversationRouteRejectsDependencyOutsideProjectScope` 和 `TestAgentWorkspaceProjectUploadCommitsDirectlyWithoutMaterialization`，各 1/1 通过。
- **方案状态同步：**一体化 TODO 将 R02/R05 改为“部分实现/待验收”，T07、T16–T18 记录本轮覆盖范围；02 与 04 分步 TODO、总大纲及流程图同步列出依赖证据、竞态和缺口。未改 schema、迁移或远端服务。


### R09 个人数据页导航与安全恢复（2026-11-24）

- **复现与根因：**全局设置侧栏为了精简只保留个人资料、AI 个性、记忆、资源库，但 `PersonalData` 的动态、灵感、偏好路由没有页面内入口。页面虽然保留这些 section，用户无法从当前界面进入。另有明确的个人数据重试按钮作为 `FloatingError` 子项时被通用 Toast 转成无动作的错误覆盖层，导致云端同步失败后无法按页面提供的安全操作重试。
- **修复：**在个人数据页内仅添加动态、灵感、偏好三个分类链接，避免重复呈现全局已有的四个入口。扩展 `FloatingError inline` 选项，让个人数据的本地读取、云端同步和附件额度读取错误保留页面级按钮；通用错误继续使用无重试按钮的全局覆盖层。
- **验证：**`npm --prefix web/portal test -- --run src/routes/PersonalData.test.tsx src/components/FloatingError.test.tsx --reporter=dot` 通过，2 个文件、38/38；其中 `PersonalData.test.tsx` 32/32。`npm --prefix web/portal run typecheck` 与 `git diff --check` 通过。
- **完整回归：**`npm --prefix web/portal test -- --run --maxWorkers=1 --no-file-parallelism --reporter=json --outputFile=/tmp/morde_portal_test_final.json` 失败：67 个文件中 50 个通过、17 个失败；886 项中 854 通过、32 失败。PersonalData 失败由修复前 10 项降至 0，新增的 FloatingError inline 行为测试通过。其余 32 项分布在 HostMemberManager、ApiKeys、Clients、Codex、Connections、Downloads、GoalsAndSchedules、Hosts、NewHost、Notifications、Sites 和多个 admin 测试；包含若干通用错误重试预期冲突，以及未逐项归因的页面状态断言。不得把它们全部归因于单一 Toast 问题，也未将全量 Portal 判为通过。临时 JSON 曾保存在本机 `/tmp`，核对结果后已删除。
- **边界：**这是 Portal 源码组件与自动化证据，不代表实际 `morde-pc` 已运行验收；本机隔离 PC/本地 DSH 仍不可用，M08/T31–T33 及记忆语义未关闭。

### R09 个人记忆授权、修订历史与规则候选数据库回归（2026-11-24）

- **环境：**一次性 PostgreSQL 16 容器，仅绑定 `127.0.0.1:61324`，无数据卷；未连接机器上已有的其他数据库容器。测试结束后容器已停止并自动删除。
- **持久化回归：**`CH_TEST_DATABASE_URL=<loopback disposable PostgreSQL DSN> go test ./internal/store/postgres -run '^(TestPostgresPersonalContentObjectsAreOwnerScopedVersionedAndSyncable|TestPostgresPersonalMemoryHistoryCapturesFirstEditAndPurgesBodiesOnDelete|TestPostgresPersonalMemoryHistoryDoesNotInventLegacyBodies|TestPostgresPersonalMemoryHistoryQuotaIsAtomicAndConcurrentCASHasOneWinner|TestPostgresPersonalMemoryHistoryCursorAndRevokedPrincipal)$' -count=1 -timeout=10m` 通过，5/5；`CH_TEST_DATABASE_URL=<同一临时 DSN> go test ./internal/store/postgres -run '^(TestPostgresPersonalMutationCASIdempotencyAndTombstone|TestPostgresPersonalMutationRollsBackBusinessWritesWhenReceiptFails|TestPostgresPersonalMutationQuotaRejectsGrowthButAllowsDelete|TestPostgresGoalUsesPersonalQuotaVersionAndOwnerLedger|TestPostgresPersonalRuleCandidateRequiresCurrentSourceAndExplicitActivation|TestPostgresCloudDSHPersonalHistoryReadCommitFencesConsent)$' -count=1 -timeout=10m` 通过，6/6。共 11 个数据库测试，覆盖 owner scope、修订来源与分页、撤权、额度/CAS、删除后的历史正文清理、规则候选必须显式启用且来源有效、DSH 读取结果提交时重新核对 consent 和个人数据水位。
- **应用层回归：**`go test ./internal/domain/personal ./internal/app ./internal/api -run 'Test.*(Personal|Memory|History|RuleCandidate)' -count=1` 通过，三个包均为 `ok`。
- **边界：**这些测试证明本地 PostgreSQL 与服务代码合同，不证明可读 Markdown 视图和检索索引一致、实际 PC 页面可完成修改/确认/遗忘，或真实 DSH 会正确使用并遗忘记忆。T30/T32/T33 只记录为部分通过；T31 的 PC 入口和语义验收仍未运行，M08/R09 未关闭。

### R03 多 Agent 本地回归续验（2026-11-24）

- **环境：**另启一次性 PostgreSQL 16 容器，仅绑定 `127.0.0.1:61325`、无数据卷，供测试 helper 创建随机隔离数据库；使用合成账号、模型和工具，没有调用外部 Provider、Portal、Host 或其他数据库。回归后容器已停止并自动删除。
- **Worker/DSH 子进程：**`CH_TEST_DATABASE_URL=<本机一次性 PostgreSQL DSN> go test ./internal/worker -run 'TestCloudDSH(NestedDelegateUsesImmediateParentAuthorization|NestedDelegateRejectsSiblingToolsAndThirdLevel|ChildDelegationToolsDoNotExpandStoredSelection|ExecutorRunsAndSettlesPersistedChildSession|ExecutorRecoversChildSessionAfterRuntimeRestartWithoutReplayingTool|ExecutorCancellationStopsChild|ChildSuccessRequiresReconciledHistory|NestedWorkerFailureReachesCoordinator|NestedCoordinatorRunsIndependentWorkersConcurrently|NestedCompletedEffectIsNotRepeatedAfterRestart|NestedCancelledBackgroundWorkerDoesNotRestart|NestedTaskCancellationLeavesIndependentTaskRunning)' -count=1` 通过，12 个测试入口。覆盖直接父级授权、深度/兄弟隔离、两个 worker 屏障并发、成功与失败逐级汇总、未知失败不报成功、子树取消与独立 Task 隔离、检查点恢复和已完成副作用不重放。
- **持久层与 Runtime：**`CH_TEST_DATABASE_URL=<同一 DSN> go test ./internal/store/postgres -run 'TestNestedAgentSessionsEnforceDepthSubtreeAndCancellation|TestNestedDelegateAdmissionFindsOnlyTheActorsOwnDurableChild|TestNestedCancellationFencesAdmissionAndFinalDispatch|TestNestedCancellationRacesFinalDispatch|TestChildToolAdmissionUsesRootCheckpointBaseline|TestAgentChildCreateAndCancelFinalGatesRespectSteerOrder' -count=1` 通过，6 项；`node --test --test-name-pattern='coordinator runs two background grandchildren concurrently and reviews actual outcomes' test/runtime.test.mjs` 通过，1 项。并发、失败传播、取消隔离和重启恢复另以 `go test -race ./internal/worker -run 'TestCloudDSH(NestedCoordinatorRunsIndependentWorkersConcurrently|NestedWorkerFailureReachesCoordinator|NestedTaskCancellationLeavesIndependentTaskRunning|NestedCompletedEffectIsNotRepeatedAfterRestart)' -count=1` 通过。
- **验收结论与边界：**T09、T11、T12 有本地部分证据，不能替代实际 PC/真实模型产品验收；T11 的成功/失败与独立取消验证分属不同场景，未在一个组合场景重放。T10、T43 和 M03-PC 仍阻塞；合成 Provider/工具的屏障测试不能证明生产并发质量或 Muse 等效体验。本轮未操作 PC、外部服务或云端资源；R03 保持未关闭。

### R04 工作项详情、截断与未知结果续验（2026-11-24）

- **应用/API 回归：**`go test ./internal/app -run 'TaskStepDetail|TaskStepExecution|TaskStepOutputDisclosure' -count=1` 与 `go test ./internal/api -run 'TaskStepDetail' -count=1` 均通过。覆盖 Task 读取授权、执行详情字段、owner 隔离、Workspace 权限撤销、unknown/cancelled 隐藏未确认输出、凭据脱敏、UTF-8 安全截断及 Runtime/详情截断量区分。
- **PostgreSQL 回归：**在一次性 PostgreSQL 16（仅 loopback 绑定、无数据卷）上执行 `CH_TEST_DATABASE_URL=<本机一次性 PostgreSQL DSN> go test ./internal/store/postgres -run 'TestTaskStepDetailHTTPReadsAuthorizedEncryptedPostgresRecord|TestPostgresTaskStepDetailStoresFullCapturedOutputAboveLegacyLimit|TestPostgresTaskStepRetrySuccessPreservesFailureAndEvidence|TestPostgresTaskStopSettlesToolActivitiesWithoutAssumingUnknownResults|TestPostgresTaskLeaseFencesOperationAndRecoversUnknown' -count=1 -timeout=10m`，5 项通过。容器已停止并删除。
- **边界：**授权 HTTP 组合用例回读小型详情；>64 KiB 加密持久化用例直接验证记录写入/读回，二者没有合成“大输出经 HTTP 完整展开”的同一验收。T13/T14/T15 仅部分通过；T29、PC 展示、七字段逐项验收、所有事件投影分类及真实工具账本一致性仍未完成。`git diff --check` 通过；本次没有修改业务代码。

### R06 审批披露与持久门禁本地续验（2026-11-24）

- **应用/API：**`go test ./internal/app -run 'CloudDSH.*(Approval|Rejected|Expired)|RuntimeToolRisk|RuntimeToolExecutorPrepareShowsBoundedSensitiveActionPreviewWithoutDispatch' -count=1` 与 `go test ./internal/api -run 'TaskApproval|TaskResponseIncludesOnlyActivePendingApproval|TaskResponseShowsOnlyServerExpiredApprovalAsExpired' -count=1` 通过。覆盖精确批准绑定、拒绝/过期不派发、审批披露缺少可信成本时显示未知，以及敏感操作预览。
- **PostgreSQL：**一次性 PostgreSQL 16，仅绑定 `127.0.0.1:61327`、无数据卷；`CH_TEST_DATABASE_URL=<本机一次性 PostgreSQL DSN> go test ./internal/store/postgres -run 'TestPostgresPendingApprovalResponseIsVersionedAndAtomic|TestPostgresExpiredPendingApprovalCannotBeApprovedAndRequeuesExactTask|TestPostgresConcurrentApprovalByTwoAuthorizedClientsIsAppliedOnce|TestPostgresTaskApprovalSnapshotsAndConversationPanelPaging|TestPostgresTaskOperationDispatchRejectsRevisionChangedAfterApproval|TestPostgresMCPConnectorApprovalBindingIsExactAndRecheckedAtDispatch' -count=1 -timeout=10m` 通过，6 项。容器已停止并删除。
- **边界：**只验证服务/API/数据库门禁，没有实际批准副作用、PC+Agent 完整会话或审核区 MCP Apps 宿主。对话卡目前是 React 组件；它与审核区共享后端审批记录不等于同一个 MCP App 实例。T19/T21 部分通过，T20/T52/T53 仍阻塞或未验，R06 不关闭。未访问外部服务或使用会话中出现的凭据。

### R07 证据复核与版本栅栏本地续验（2026-11-24）

- **自动化：**`go test ./internal/app -run 'TaskValidation|TaskArtifact|VerifyCommittedArtifact' -count=1` 与 `go test ./internal/worker -run 'TaskValidationReview|TaskValidation|CloudDSHTaskValidationReview' -count=1` 通过。一次性 PostgreSQL 16（只绑定 `127.0.0.1`、无数据卷）上 11 项复核证据/修订、结果事件、outbox/claim、live fence、来源调用、当前 Workspace 文件与网页证据边界测试通过；`TestTaskValidationReviewWorkerPersistsGatewayResultWithPostgres` 通过。容器已停止并自动删除。
- **覆盖结论：**本地回归核对了 Task revision/result sequence 绑定、当前 Artifact 版本、内容变化后旧 PASS 失效、claim/授权与完成时栅栏、unknown/pending 及合成 DSH Gateway 报告持久化。覆盖不代表模型语义真实正确，也未覆盖实际 PC 同 Task 写入/读回交付。
- **>4 KiB 内容事实：**Worker 完整读取并核对整份 Artifact SHA-256，但只向模型发送最多 4 KiB 文本预览。大于该值时 `ContentComplete=false` 且不能据其通过。该行为可阻止摘要/截断预览导致的假 PASS，但较长正文的完整语义复核能力仍未实现；T25 只记部分通过。T22–T24 也只记本地部分证据，真实模型/PC 语义和入口验收仍待完成。全程只用本地合成数据及合成 Gateway，没有调用外部 Provider、PC、Portal、Host 或云端。

### R01 预算与请求门禁本地复跑（2026-11-24）

- **命令：**`cd server && go test ./internal/app ./internal/worker -run 'ModelGateway|TaskModelRequestReportsOversize|ConversationRouteBudget|RouteBudget' -count=1 -v`。受控 App/Worker 预算、超限拒绝、并发预留、未知用量保护用例通过；两个真实 Provider 对话测试明确因测试环境变量未配置而 skip。
- **边界：**未使用会话中提供的任何凭据、未调用真实 Provider。固定合成模型和本地门禁测试不证明 8K token 长文语义，也未确认真实 `task_budget_exhausted` 的第二轮拒绝原因；R01/T49–T50 继续待真实模型与 PC 验收。

### R11 长会话与大消息既有本地证据状态核对（2026-11-24）

- **实现/回归范围：**步骤 10 记录 M10-01/02 授权历史与来源校验、M10-04/05 DSH 压缩和失败关闭、M10-07 分页 SHA-256/恢复重验、M10-08 HistoryIncomplete 有界裁剪及 M10-09 1 MiB 多锚点有界检索。`TestCloudDSHCurrentMessageSearchFindsOneMiBAnchorsWithinBoundedOutput` 覆盖分散锚点、来源页、输出上限和损坏页失败关闭；M10-03/07/09 其余持久层证据见步骤 10 TODO。
- **语义边界：**DSH Runtime 241/241 和桌面 289/289 的既有测试使用受控模型/本地 fixture；预算门禁本轮复跑中两个真实 Provider 用例因环境变量未配置而 skip。没有真实 Provider、当前 PC、跨窗口自然语言答案或 1 MiB 全文总结验收，因此 T39–T41 仅部分通过，T49–T50 的长文语义正例仍阻塞。

### R12 工具数量与委派边界（2026-11-24）

- **应用层回归：**`go test ./internal/app -run '^(TestSelectedMCPDefinitionsDoNotDisplaceCurrentMessageSearch|TestSelectedMCPDiscoveryIsLazyAndChecksToolSchema|TestSelectedMCPCanCallToolBeyondModelDefinitionLimit)$' -count=1 -v` 通过，3/3。新增测试以本地合成连接器目录提供 65 个工具，确认模型侧仍只注册 `mcp_discover` / `mcp_call` 两项定义；Task 固定完整目录后，第 65 项工具先进入审批，批准后只派发一次。原有上限回归确认 MCP 可选定义不挤掉当前消息历史搜索、当前消息读取和当前消息搜索。
- **Worker 回归：**`go test ./internal/worker -run '^(TestCloudDSHResultEvidenceToolIsRootOnly|TestCloudDSHDelegateToolsAreRestrictedToParentDefinitions|TestCloudDSHExecutorResumesBackgroundJobAfterRuntimeRestartWithoutReplayingTool)$' -count=1 -v` 通过，3/3，覆盖根 Session 结果证据、子 Agent 父级工具范围与重启后不重放已完成副作用。
- **Race 回归：**上述 app 与 worker 两组分别以 `go test -race` 重跑，均通过。
- **代码核对：**MCP 目录排序后以 SHA-256 固定到 Task，目录声明上限为 256；DSH/Runtime 对模型可见工具定义执行 64 项上限。新回归和既有定向用例均只使用本地合成客户端，不访问外部连接器。
- **结论与缺口：**65 项 MCP 目录在固定两项模型工具定义的设计下通过；这不证明一般 Morde 工具注册表超过 64 项时已具备确定性筛选、集合摘要持久化及恢复一致性。本轮也未验收一般工具缺少元信息、通用超时/循环、实际 PC + DSH/真实 Provider。R12/T42 保持部分通过；不将本地合成连接器调用记作用户体验验收。

### R13 服务端全包自动化回归（2026-11-24）

- **命令与结果：**在 `server/` 执行 `make test`（`go test ./...`），所有 Go packages 通过，包括 `internal/app` 与 `internal/worker`；包含本轮 65 项 MCP 目录回归。退出码为 0。
- **数据库范围：**该命令没有注入一次性 PostgreSQL DSN；会跳过依赖 `CH_TEST_DATABASE_URL` 的集成用例，因此不能替代已单独记录的临时 PostgreSQL 验证。未连接机器上其他数据库容器。
- **R13 边界：**全包 Go 自动化不等于 54 条场景完整通过；没有实际 PC、真实 Provider/DSH 主链、跨端或真实云端操作。本轮未将 10 条冒烟作为同一端到端批次运行；T01–T54 仍按各自 S/P/D/B 结果判定，R13 保持部分执行。

### R22 MCP Apps 审批宿主本地实现与回归（2026-11-24）

- **实现：**待批审批卡改为受限 MCP Apps iframe。宿主只允许脚本执行，CSP 只开放本地同源 JS/CSS；随机 nonce 与 iframe `source`、opaque origin、JSON-RPC 版本、当前审批 ID/版本、过期时间及唯一 `respond_to_task_approval` 工具共同限制桥接。允许/拒绝继续走现有审批响应 API 和幂等身份；Assistant 与 Reviews 分别读取同一后端审批记录。MCP App 使用 DOM 文本 API 展示不可信字段。Electron 本地 Portal 白名单仅增加两个精确静态资源路径，既有应用 CSP 未整体放宽。
- **Portal 回归：**`npm test -- --run src/components/TaskApprovalCard.test.tsx src/components/TaskApprovalMcpApp.integration.test.ts src/routes/Reviews.test.tsx src/routes/Assistant.test.tsx`：4 个测试文件、254/254 通过，包含审批版本变化后重新加载 view 的回归。新组件定向 ESLint 与 `npm run typecheck -- --pretty false` 通过。
- **打包和桌面资源：**`npm run build:pc` 通过，产物包含 `dist/mcp-app/task-approval.js` 和 `task-approval.css`。`npm test -- --test-name-pattern='local Portal serves bundled routes'` 在 `clients/desktop/harness/desktop` 实际执行完整套件，289/289 通过；覆盖白名单资源读取、MIME 类型和未授权路径 404。`git diff --check` 通过。
- **验收边界：**资源集成测试在 jsdom 中执行脚本并模拟父宿主消息；它不证明 Chromium/Electron 中 CSP 与 opaque origin 的真实运行时隔离。没有启动实际 `morde-pc`，没有可用的隔离 Portal/DSH/审批服务，因此未核验 PC 上的 iframe/CSP、Assistant 与 Reviews 的刷新/重连状态同步、真实审批决定或副作用仅执行一次。没有访问会话中提供的远端服务、使用其密钥、外发文件或消息。R06/R22、T20/T52/T53 仅部分通过，实际 PC + Agent 验收保持阻塞。

### R22/R23 实际 PC 合成审批布局续验（2026-11-24）

- **环境与操作：**在独立用户数据目录启动源码版 morde-pc，连接本地 loopback 合成 Portal 和一次性 PostgreSQL；未访问远端站点、未使用外部凭据、未触碰其他 Electron profile。观察原对话与审核区审批卡，并分别在审核区执行合成拒绝与允许。
- **实际 PC 观察：**审批卡作为 Morde 助手消息显示在左侧；审批等待时卡片下方“任务正在等待你的操作 / 停止此任务”通用模块不再显示。审核区允许/拒绝均写入同一合成审批记录；允许场景的合成执行结果返回原对话。MCP App 静态资源首次受 Electron 本地 Portal 的跨站请求限制而返回 403，现已限于精确 JS/CSS 路径、只读方法和无查询串放行，审批 API、其他资源及写请求仍拒绝；实际 PC 已观察资源正常加载。
- **自动化：**Portal 定向审批/Assistant/Reviews 回归 4 个文件、266/266 通过；`npm run typecheck -- --pretty false`、`npm run build:pc`、桌面套件 289/289、`git diff --check` 通过。测试覆盖助手侧卡片行归属、审批等待时隐藏状态/停止控件、审批请求暂缺，以及 Electron 本地 Portal 精确资源白名单。
- **未验收项：**实际 PC 无障碍树和坐标操作均未能确认原对话内 iframe 决定按钮已触发；审核区决策路径已实测。未验实际 PC 恶意桥接消息安全矩阵、双入口刷新/重连、真实 DSH/模型或真实副作用。受限跨端 fixture 需 iOS 快照，未执行 iOS，也未把该 409 记作通过。R06/R22/R23、T20/T52/T53 保持部分通过；真实 PC + DSH/Agent 与跨端仍阻塞。

### PCUX-05 自然语言停止、唯一思考指示与气泡脚注收敛（2026-11-24）

- **实现记录：**Assistant 与 Projects 对话将运行中状态聚合为当前视图底部的单个三点提示；Assistant 移除消息气泡下的状态/确认/停止脚注，AI 回复时间和复制按钮改为悬停/键盘聚焦后显示。PC 对话及任务视图移除任务停止按钮，Assistant 内部的直接 `cancel` UI mutation 也收窄为仅 `resume`；单任务停止继续走现有对话路由 `stop`，并新增明确 `stop_all` 路由。批量范围为当前用户发起的活动 Task，按既有授权、操作账本及服务端取消确认处理；一次最多处理 256 个，超过上限时不部分取消并在对话说明原因。
- **边界记录：**批量停止识别拒绝问题、否定、引用/粘贴、附件、截断消息和额外混合指令；没有活动任务时在原对话说明。请求受理只表示提交取消请求，不表示任务已停止。单任务目标含糊、候选不完整、历史缺失或授权不可确认时仍应澄清。
- **检查范围：**本轮仅做源码与调用路径静态检查，未运行自动化测试、类型检查或实际 `morde-pc`；没有验证真实 DSH/模型取消、服务端终态回执、视觉位置、悬停/键盘行为或三个点动态并发。PCUX-05/T51、M02-12、M07-05 保持未验收，实际 PC + 服务端验证仍待隔离环境。


### PCUX-06 Agent 先处理执行错误，再向用户解释（2026-11-24）

- **需求记录：**用户要求 Task 执行中的错误先交给 Agent 判断并尝试安全处理，Agent 无法恢复后才在原对话说明原因、已完成内容和下一步。方案已加入 R20 补充、M09-07、M07-06 与 T55。
- **当前实现核对：**普通非终止 `AgentToolFailed` 结果存在返回 DSH Runtime 的路径；终止型错误、Agent/模型进程失败和失败后的 durable 原对话说明并未形成统一闭环。Muse 逆向 TC-9.8 将错误措辞与降级策略标为未知，本要求按用户明确的 Morde 产品偏好记录。
- **安全边界：**未知副作用先按原调用身份对账且不重放；`terminal_for_attempt` 不在同一次尝试中重试或委派；权限、审批及预算不能绕过。模型/预算不可用时只发事实性系统回退，不伪装为 Agent 生成。
- **验收状态：**本轮只完成方案与验收记录更新，未改动恢复代码，未运行测试或启动实际 `morde-pc`；Agent-first 完整恢复、durable 交付及 PC/真实 DSH 验收仍未完成。

### PCUX-07 Agent 判断自然语言停止意图（2026-11-24）

- **实现：**停止/停止全部由路由 Agent 的结构化决策确定。新增 `ValidConversationRouteStopDecision`，在 Worker 接受结果、PostgreSQL 应用动作和已保存决策重放时，要求模型原始输出与最终动作、目标和修订一致；输出缺失、不匹配、截断正文、附件、复核或不完整候选等上下文拒绝停止。分类失败不走关键词停止兜底；服务端现有用户归属、状态、修订、授权、账本栅栏、幂等与批量上限继续执行。
- **自动化：**`go test ./internal/app ./internal/worker -run '^TestConversationRoute' -count=1` 通过；定向 Worker 回归及隔离 PostgreSQL 组（`TestPostgresConversationRouteStopAllRequiresAgentDecision`、`TestConversationRouteStopIsAuthorizedAndLeavesSiblingAlone`、`TestPostgresConversationRouteStopAfterWindowBeforeTaskCreation`、`TestPostgresConversationRouteStopRequiresControlScope`）通过。覆盖明确模型决策、模型输出缺失/不一致时拒绝停止及跨用户隔离；`gofmt -d` 和相关改动 `git diff --check` 无差异。
- **实际 PC 观察：**通过 `make pc` 启动的源码客户端连接 loopback 合成服务，发送本地合成工作请求，再在原对话用“结束我的全部活动工作”表达停止；页面显示 Agent 回执“已向你发起的 1 个活动任务提交停止请求”，没有显示任务停止按钮。合成模型对该句返回预置 `stop_all`，所以这只验证 PC → 路由 → 服务端回执链路，不能证明真实模型语义或 Agent 已最终停止任务。
- **未通过/阻塞：**首轮浏览器验收进程因未在客户端交互后写入测试夹具要求的 `finish` 信号而在 5 分钟超时，不计自动化通过。后续重跑未能启动 PC：`make pc` 的 Portal TypeScript 检查报 `Assistant.test.tsx:2681–2682` 两处 `HTMLElement | null` 类型错误；该并行 UI 测试文件未在本任务中修改。未验证 0/257 个活动任务、完整相似目标/引用/否定矩阵、实际 DSH/真实模型语义、任务最终停止状态、断线和重复提交。M02-12 与 T51 保持未验收。

### PCUX-08 实际源码 PC 的气泡与普通对话核验（2026-11-24）

- **环境：**`MORDE_TEST_USER_DATA=/tmp/morde-pc-codex-20261124 make pc` 从当前工作树启动源码版 `morde-pc`，Portal/Workbench/桌面 TypeScript 构建完成。仅使用用户指定测试服务的现有测试账号；没有用会话中的模型 API key、上传文件、打开普通用户 Web、读取旧消息做测试或修改远端代码/数据库。PC 在 SIGINT 后正常退出，这是测试结束操作，不是构建失败。
- **交互结果：**在新旁聊发送合成短消息，真实服务返回指定文本；AX 显示处理中只有一个 `Morde 正在思考`。消息气泡默认没有脚注；鼠标移入 AI 回复后，AX 新增回复时间和复制按钮，截图显示时间与复制图标；鼠标移开后截图恢复为空白脚注。该结果验证当前客户端上的普通对话和悬停表现，不代表服务端版本与本地代码一致。
- **失败观察：**随后发送只读复杂调研请求；用户消息正常显示，思考指示曾出现并消失，之后没有助手最终答复或可见失败原因。未继续打开任务侧栏或对旧对话/任务做检查。远端服务代码版本未知，且未部署当前工作区变更，因此不能据此归因本地路由/Agent-first 代码；该实际服务体验也不能记为成功完成任务。
- **结论：**T51 的思考指示与气泡 hover 展示局部通过；自然语言停止、任务动态无控件、审批双入口、长消息和 Agent-first 终态说明均未在本轮实际 PC 验收。T45/T49/T50/T51/T52/T55 继续按各自真实服务/本地层级分别记录，PCUX-08 不关闭任何总项。

### R20-AUDIT-02 终态说明与 Agent-first 恢复合同核查（2026-11-24）

- **事实来源：**`task_events` 的 `(task_id, sequence)` 可用于终态事件去重，但既有终态记录允许 `task_revision` 为空；不可默认失败事件已绑定版本。取消说明只能在 `CompleteTaskStop` 确认 Agent 已停止、未决操作对账完成并写入最终取消事件后排队。普通非终态工具错误已有 DSH `tool_result` 路径返回同一 Agent；终态失败、Agent/模型崩溃后的 durable 用户说明不存在。
- **不可复用：**成功结果聚合和验证 outbox 都绑定 `completed` 或验证 claim；steer 投递 outbox 的方向是向 Agent 投消息。ModelGateway 当前 source 与活跃 lease/checkpoint 或成功 review claim 绑定，缺终态调用所需的幂等 call ID、预算归属和崩溃恢复合同。若需区分 Agent 说明与事实回退，消息 DTO/OpenAPI 还需纳入来源字段。
- **结论（该只读审计完成时）：**当时 `server/AGENTS.md` 指定的 `docs/实施/00-总览与公共约定.md` 在工作树与 HEAD 均缺失；该审计未新增 migration、outbox、Worker、API 或内存队列，测试未运行。A-01 后续发布合同 v1 并实现终态 source 表及失败/确认取消原子写入；R20/T47–T48/T55 仍未完成，详见一体化 TODO 的 R20。

### R19/M02 路由语义与 PC Portal 恢复回归（2026-11-25）

- **实现：**会话路由使用 Agent 返回的结构化动作，不再用自然语言关键词列表覆写任务创建、控制、停止或续接决策。分类不可用、无效或结果不完整时安全澄清。应用与存储只保留身份、权限、候选完整性、状态/修订、项目范围、幂等和只读工具白名单等确定性校验。文件交付意图作为结构化模型字段随 `new/update` 决策存储；修订 worker 从当前 attempt 对应的已结算 route decision 读取并校验 Task/revision。未新增 migration 或公开 API/DTO。删除了不再使用的 `RoutedFileDeliveryDirective` 关键词推断函数及其测试。直接 Task、计划和 Broker 等非会话路由入口仍有 `ClassifyFileDeliveryIntent` 调用，未包含在本次语义迁移中。
- **服务端验证：**`GOPROXY=off GOSUMDB=off go test ./... -count=1` 退出码 0，40 个含测试的 Go package 通过；`go test -race ./internal/app ./internal/worker -count=1` 通过。全包命令未设置 `CH_TEST_DATABASE_URL`，因此其中 PostgreSQL 条件集成用例未运行。另在仅 loopback 的临时 PostgreSQL 上运行 `go test -v ./internal/store/postgres -run 'TestStoredRouteFileDeliveryIntentIsLimitedToNewAndCurrentUpdate|TestConversationRouteNewTaskUsesStructuredFileDeliveryIntent|TestConversationRouteRevisionReadsStructuredFileDeliveryDecision|TestConversationRouteCreatesOneHostlessTaskAndRecordsRevisionIntent' -count=1`；4 个顶层用例、13 个子用例全部通过，没有跳过。
- **Portal 验证：**全量测试 888/888 通过；定向测试 191/191、`npm run typecheck` 和 `npm run build:pc` 通过。构建有 Vite 大资源包提示。未在浏览器或远端服务执行交互测试。
- **实际 PC 边界：**通过 `MORDE_TEST_USER_DATA=/tmp/morde-pc-codex-20261124-parallel make pc` 启动源码 PC，但客户端仍恢复到已有主会话；本轮未发送消息、打开任务详情或修改任务，随后停止应用。故本轮没有完成 PC 交互验收，不能证明当前本地路由代码在实际 PC/真实 DSH/模型下的体验。
- **未完成与环境：**真实 Provider 语义、PC + 当前工作区 DSH、自然语言复杂任务/停止体验、跨端和 R20 Agent-first 终态说明均未验证；`docs/实施/00-总览与公共约定.md` 缺失仍阻塞 R20 数据/API 合同。未访问会话提供的远端站点、未使用会话中的 API 密钥、未改远端数据库或代码、未发送文件或外部消息。R19/T45–T46 保持部分通过/阻塞。

### R23 对话澄清卡与消息气泡回归（2026-11-25）

- **实现：**待答澄清在关联用户消息之后显示为左侧独立 Morde assistant 行，不属于任何消息气泡；复用 `answerTaskInput` 现有接口字段 `clarification_id`、`clarification_version`、`answer` 和 `taskActionKey` 幂等键。提交成功后显示等待任务状态更新，403/404 撤权在卡片中显示并清除任务缓存。任务动态只保留只读澄清问题。附件链接留在用户气泡中；消息版本和恢复控件折叠在输入框上方；思考指示聚合为当前对话底部一个；AI 回复时间/复制仅 hover/focus 可见，所有消息气泡下默认无按钮或状态提示。
- **验证：**`cd web/portal && npm test -- --run src/routes/Assistant.test.tsx` 通过（237/237）；审批组件 `npm test -- --run src/components/TaskApprovalCard.test.tsx src/components/TaskApprovalMcpApp.integration.test.ts` 通过（2 files / 8 tests）；`npm run typecheck` 与 `npm run build:pc` 通过；Assistant、审批卡及 MCP App integration 三文件联合回归为 245/245；Worker `GOPROXY=off GOSUMDB=off go test ./internal/worker -run 'TestCloudDSHExecutorReturnsDefinitiveToolFailureToSameAgent|TestCloudDSHExecutorRunsAuthorizedToolAndReturnsDurableResultToNextModelCall|TestCloudDSHExecutorStopsAfterDurableTerminalToolAttempt' -count=1` 通过（3/3），加入回归后完整 `go test ./internal/app ./internal/worker -count=1` 两包均通过；`git diff --check` 通过。PC build 有现存大资源包提示。
- **Lint 与边界：**对 Assistant、相关测试和审批 MCP App integration 执行定向 ESLint，退出码 1；只报告 `Assistant.tsx` 未改动布局代码里的 5 项 render 阶段 ref 读取错误和 1 项 Hook 依赖警告，新增测试文件无诊断。没有启动或操作实际 `morde-pc`，也没有连本地隔离 Portal/DSH 服务；mock 仅证明 UI/API 请求合同和状态，不证明真实服务端审批/澄清效果、真实模型语义或最终停止状态。R23/T51 保持未完成。

### R21 长初始消息投递源码审计（2026-11-25）

- **源码路径：**Portal 与服务端收件支持最大 8 MiB 上传，按 16 KiB 分块；Postgres `PendingMessages` 仍返回完整原始消息。`cloud_dsh_session_tree.go` 首轮将其作为 `initial_message`，Worker 与 Runtime 都限制单条输入不超过 128 KiB。因此 128 KiB–8 MiB 的可上传消息即使已上传并生成 route source manifest，Task 首轮仍会失败；T50 的 1 MiB 正向场景受影响。普通 revision/steer 也有 128 KiB 帧边界。
- **修复约束：**不能直接把 Worker/Runtime 上限提高到 8 MiB，否则会将全文塞进模型上下文并违背已有长文 source manifest、按需读取和预算边界。修复需设计 manifest/hash 绑定的短指针帧，并一并校验 message identity、delivery applied ledger、checkpoint 内容匹配和重启恢复去重；本轮未改跨层协议代码。
- **验证状态：**只完成源码审计，没有可用 PC + DSH 隔离服务，未端到端复现，也未运行真实模型。已有 200 KiB 上传、1 MiB source manifest/工具读取和 36 KiB Runtime 受控正文测试分别覆盖局部层，不能证明 1 MiB 初始 Task 投递。R21/T50 继续阻塞。

### R24 工作项失败摘要优先级回归（2026-11-25）

- **复现与修复：**当工作项 `status=failed` 且 `failure_reason` 已含可核实原因时，`summary` 若只是通用 “The task failed …” 文本，旧逻辑会先按 summary 映射为“详细原因暂不可用”，把结构化原因隐藏。现在已知失败原因优先展示；`failure_reason` 缺失时仍使用既有模型错误摘要映射，不把模型不可用误报为其他具体失败。
- **验证：**Assistant 定向回归 237/237，新增冲突场景断言结构化原因优先；Assistant、审批卡及 MCP App integration 三文件联合回归 245/245；Portal typecheck、`npm run build:pc` 通过，构建仍提示有大资源包。实际 PC/DSH 工作项来源、真实工具账本一致性和端到端任务结果仍未验收。


### R19/R20 Worker 安全恢复与意图分类边界复核（2026-11-25）

- **Worker 回归：**新增 `TestCloudDSHExecutorLetsSameAgentRecoverFromDefinitiveReadFailure` 与 `TestCloudDSHExecutorKeepsUnknownReadOutcomeDistinctFromDefinitiveFailure`。固定模型 fixture 让同一 DSH Session 收到确定的只读失败，再选择一个授权只读搜索动作，Task 完成且原失败项保留；unknown 返回结构化 `operation_outcome_unknown` 诊断并停止，不转换成普通失败、不重派。
- **验证：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app ./internal/worker -count=1` 通过；app 22.250 秒，worker 61.936 秒。`gofmt -d internal/worker/cloud_dsh_executor_error_recovery_test.go` 无差异；全仓 `git diff --check` 本轮结束前复跑。另定向 Portal 3 文件 245/245、typecheck、PC build 先前通过；本条没有重跑 Portal 或实际 PC。
- **语义决策边界：**代码写死的关键词/正则不适合作为自然语言意图的最终裁决；当前会话路由已由 Agent/模型输出结构化动作与文件意图。身份、授权、项目/Host/Workspace 范围、预算、状态/修订、幂等、工具白名单和 unknown 对账必须继续由确定性代码执行。审计发现直接 Task/批次、澄清回答、hostless schedule、Broker 的无效意图回退、Postgres 对缺失/非法字段的默认值仍使用文本分类器；已登记为 R19-A/M02-13，明确不改变 R19 会话路由新 Task 缺省 `none`、update 缺省继承规则，暂不改跨层接口，因为权威合同文件 `docs/实施/00-总览与公共约定.md` 缺失。conversation route 的两条兜底日志已由“heuristic fallback”更名为“requesting safe clarification”，行为未改。
- **R19-A 接口边界补充（2026-11-25）：**`SubmitTaskCommand`、HTTP `submitTaskRequest` 与 OpenAPI `SubmitTaskRequest` 没有 `file_delivery_intent` 字段，`TaskService.Submit` 当前按 Task/批次正文推断，用户对澄清的短回答由 `clarifiedFileDeliveryIntent` 推断；对应请求哈希也未绑定结构化意图。hostless schedule 和 Postgres 的缺失字段归一化是另外的文本判断入口。删掉分类器而不补跨层字段可能改变交付和能力判定，故未做生产改动。合同恢复前仅保留路由语义由 Agent 结构化给出，并要求代码继续硬校验权限、授权、作用域、预算、幂等和结果对账。
- **限制：**固定模型 fixture 不证明真实模型能做合适的修复选择；没有实际 PC、隔离 DSH/真实模型或跨端验收。T55/M09-07 仍不通过；R19-A 未实施。
- **Agent-first 边界补充：**当前新增回归让 Broker 以明确的 `AgentToolResult.Status=failed` 返回确定只读失败，因此该事实进入同一 DSH Session 的下一轮模型请求。`cloud_dsh_session_tree.go` 对 `Tools.Execute` 返回 Go `error` 的分支仍生成 `tool_executor_error`（dispatch 为 unknown）并终止执行，未将其发给 Agent；接口尚不能证明这些错误均未产生副作用。后续需结构化区分可恢复的确定失败与结果未知：前者交给 Agent 安全尝试，后者先按原调用身份对账，不得换工具重试。本轮未改该生产边界或增加运行逻辑。
- **普通执行错误回归（2026-11-25）：**新增独立 Worker 测试 `TestCloudDSHExecutorKeepsRawToolErrorUnknownWithoutRetry`，用普通 Go `error` 触发 `Tools.Execute` 返回分支，核对诊断仍为 `tool_executor_error` / `dispatch=unknown`，只发起一次模型请求和一次工具调用，Worker 停止且不完成 Task。`GOPROXY=off GOSUMDB=off go test ./internal/worker -run '^TestCloudDSHExecutorKeepsRawToolErrorUnknownWithoutRetry$' -count=1` 通过；`gofmt -d`、该文件的 `git diff --check` 通过。该测试确认 unknown 不会因补 Agent-first 需求而被误降级/重放；普通 Go error 尚未发送给 Agent，确定失败分类与 R20 持久自然语言终态仍未实现。
- **包级回归：**集成新增测试后执行 `GOPROXY=off GOSUMDB=off go test ./internal/worker ./internal/app -count=1`，worker（63.3 秒）与 app（22.0 秒）均通过。未设置 `CH_TEST_DATABASE_URL`，该结果不包含条件 PostgreSQL 集成验收。

### R02 PlanStep 与 R21 长初始消息跨层合同审计（2026-11-25）

- **R02 现状证据：**`domain/task/plan.go:Plan.Validate` 检查计划结构、ID、状态值和循环依赖；`app/cloud_dsh_task_plan.go:executeTaskPlan` 保存模型提供的计划并记录计划更新事件；Postgres 校验身份、授权、修订、调用及请求摘要，但没有将 `plan_step_id` 绑定到实际工具调用/子 Agent 派发及最终结算。因此模型填写 `PlanStep.Status=completed` 不是执行证据，当前不可用作解锁门禁。可靠实现须持久关联 `(plan_revision, plan_step_id)`、调用身份和应用确认的最终成功结算；失败、取消、unknown、过期修订或缺证据一律不解锁，独立兄弟步骤仍可运行。
- **R21 现状证据：**Portal/上传链路最大 8 MiB、16 KiB 分块；Postgres `PendingMessages` 返回完整正文，`cloud_dsh_session_tree.go` 将其作为 `initial_message`；Worker 和 Runtime 的单消息明文上限均为 128 KiB。已有 source manifest 支持运行后的授权原文搜索/分页读取，不代表可作为首轮投递指针。delivery ledger 记录消息身份、mode、enqueue/claim；checkpoint 对同一 message identity 仍精确比较原文、附件和 mode，Worker 去重指纹也含正文。因此不能用短提示覆盖同一 message ID 后假定恢复幂等；必须分别绑定原文哈希和 manifest 指针指纹，并校验 checkpoint、delivery applied 和重启/unknown 对账。
- **开发阻塞（该只读审计完成时）：**当时 `server/AGENTS.md` 要求跨服务端状态/接口合同改动同步权威公共合同文件；`docs/实施/00-总览与公共约定.md` 尚未建立，因此该次审计未改 schema、API、Worker/Runtime frame 或迁移，也未运行新的端到端测试。A-01 后续发布的公共合同 v1 已定义 R19-A、M02-14 与 R21 边界；相应实现仍按步骤 02、10 TODO 跟踪。
- **验证边界：**只读源码核查与本轮文档 diff 检查，不是运行测试。已有 Worker error-recovery 单测、36 KiB Runtime 受控模型、200 KiB 上传和 1 MiB manifest/工具读取各自只覆盖局部层；不能替代计划步骤证据门控、128 KiB 以上首轮投递、真实 PC + DSH/模型或首/中/尾语义验收。

### R23 Assistant 布局 lint 修复（2026-11-25）

- **修改：**render 期不再读取 layout DOM ref；侧栏/工作区分隔条 ARIA 测量值由 `useLayoutEffect`、`ResizeObserver` 与 window resize 更新为 React state，鼠标/键盘拖动仍在事件处理时读取实际几何。Escape 关闭任务面板的 effect 依赖补齐。
- **验证：**`cd web/portal && npx eslint src/routes/Assistant.tsx` 通过；`npm run typecheck` 通过；`npx vitest run src/routes/Assistant.test.tsx` 通过（237/237）；`npm run build:pc` 通过（Vite 提示现有大 chunk）；针对组件与测试文件的 `git diff --check` 通过。未启动实际 PC；因当前本地隔离 Portal/DSH 服务不可用且禁止连接外部服务，布局交互没有在实际 `morde-pc` 中复验。

### R12 DSH 重复工具调用提醒接入（2026-11-25）

- **实现：**`runtime/morde-cloud-runtime/src/engine.mjs` 挂载锁定版本的 `@deepseek-ai/dsh-repeat-tool-reminder` advisory 插件，阈值为 3、5、8 次完全相同调用，参数预览上限 500 字；插件将提醒作为来源标记的 Agent 会话消息送入下一轮。它不拦截工具执行，当前工具仍需通过既有模型工具 allowlist 与 Morde Broker/审批/授权路径。许可证为锁文件记录的 MIT，版本固定为 `0.2.2-rc.1`。
- **验证：**`cd runtime/morde-cloud-runtime && node --test --test-name-pattern='nudges the Agent after three identical tool calls' test/runtime.test.mjs` 通过（1/1）。`npm test` 通过（242 项通过，0 失败，0 跳过；包含 `build:dsh-compaction`）。新回归确认第三次重复调用后模型请求收到提醒，三次授权工具调用都仍到 Broker，checkpoint 保存带来源提醒且 Task 正常完成候选。`git diff --check` 通过。
- **边界：**提醒来自本地 DSH 插件，并非 Muse 未公开算法证据；重复计数不跨 Runtime 进程持久化，不保证 Agent 一定改变计划，也不强制停止重复调用。通用超时/取消、无界工具集选择/恢复及 PC + 真实 DSH/模型体验仍未验收；R12/T42 保持部分通过。

### R12 DSH 工具超时插件安全边界审计（2026-11-25）

- **复用检查：**本地上游 `project/deepseek-harness/packages/guard/timeout-policy`（`@deepseek-ai/dsh-tool-call-timeout-policy`）为合作式超时策略，执行工具须声明 `timeoutMs` 并遵守 AbortSignal；没有全局默认，也不能 hard-kill 不配合工具。Morde 当前 DSH 工具定义未暴露该字段，实际 MCP 操作经 IPC 到 Worker/Broker。
- **现有时限含义：**Runtime `ipc.mjs` 的 tool/child 6 分钟 timer 仅在 IPC 结果未返回时发出 `agent_request_timeout` 并启动服务端 reconciliation。`Tools.Execute` 可能已派发副作用；Runtime 本地 abandon/abort 不代表服务端操作已 quiesce，迟到结果仍按账本对账。不能把 timer 到期写成“操作已取消”或普通可重试失败。
- **决定与限制：**本轮不将合作式插件接到无 `timeoutMs` 的 Morde 工具，也不设置硬默认。真正可取消的执行时限需要跨层传递按 operation ID 绑定的取消请求并等待 Broker 确认停止；无法确认则保留 unknown、先对账且禁止重复执行。只读源码审计，未改代码、未跑测试或访问远端；R12/T42 强制工具超时/取消仍未完成。

### R21 初始 Task 消息 128 KiB 边界回归（2026-11-25）

- **Worker→Runtime 正例：**新增 Worker 回归经本地 DSH Runtime 子进程与 fake model stub 实际完成 start frame。UTF-8 正文正好 128 KiB，含不同的 HEAD/MIDDLE/TAIL 锚点；最终模型请求恰好保留同一初始消息 ID 与完整内容，没有执行工具。128 KiB+1 正文以 UTF-8 `中` 跨界，Worker 明确拒绝，模型和工具调用均为 0。
- **Runtime start frame：**新增两条子进程测试，精确 128 KiB 正文保留全部锚点并进入合成模型请求；128 KiB+1 的多字节正文在模型/工具调用前拒绝。
- **验证命令：**`cd server && go test ./internal/worker -run '^TestCloudDSHInitialMessage' -count=1 -v`（2/2 通过）；`cd runtime/morde-cloud-runtime && node --test --test-name-pattern='starts an initial Task message with the complete 128 KiB UTF-8 body|rejects an initial Task message above 128 KiB UTF-8 before model or tool calls' test/runtime.test.mjs`（2/2 通过）。
- **限制：**只验证当前 128 KiB 全文帧可用的精确边界和安全拒绝；没有提高限制，也没有覆盖 128 KiB–8 MiB 短指针投递、PC、真实模型首中尾语义或 checkpoint/ledger 指针恢复。T49/T50 仍未通过。


### 2026-11-25 较早工作树整合回归快照（后续计数见当前验证补充）

- **Server Worker/App：**在 server/ 执行 GOPROXY=off GOSUMDB=off go test ./internal/worker ./internal/app -count=1，两个完整包通过（worker 68.603 秒、app 22.167 秒）。Worker 包包含 raw Go error 保持 unknown/不重试及 128 KiB 初始 Task 消息边界回归。本次未设置 CH_TEST_DATABASE_URL，不含条件 PostgreSQL 集成。
- **DSH Runtime：**执行 npm test（含 build:dsh-compaction），244/244 通过，0 失败、0 跳过，90.5 秒；包含 128 KiB/128 KiB+1 UTF-8 start-frame 回归。
- **Portal/PC 资源（该次快照）：**Assistant、TaskApprovalCard、MCP App integration 三文件 Vitest 联合回归 245/245；npx eslint src/routes/Assistant.tsx、npm run typecheck、npm run build:pc 全部通过。构建仍报告既存大 chunk。后续 Portal 总数增加，不能将本条联合数作为当前合并计数。
- **PC 验收边界（该次快照）：**本次记录时没有启动或操作 PC。只读环境审查发现没有明确可用的 loopback Portal/API/DSH 合成服务夹具，且有一个配置不明的 morde-pc 进程；未复用或关闭。后续另有源码 PC 登录记录与当前启动记录，见本文件末尾；本条只描述当时状态。不能以组件/构建测试替代实际 PC。未外发文件或修改远端。


### R24 tool_execution_failed 前端合同回归（2026-11-25）

- **根因与修复：**服务端 Broker/Host 已持久化确定失败码 tool_execution_failed，Task API 返回该值，但 OpenAPI TaskStep.failure_reason 枚举、生成 Portal 类型和 Assistant 中文映射缺少此值。现已同步 OpenAPI 并运行 npm run generate:api；Assistant 对该值显示确定失败说明。unknown 仍保留独立原因和无重试约束。
- **回归（该次历史快照）：**新增用例把 tool_execution_failed 与通用 The task failed 摘要组合，确认结构化原因优先显示；详情中能看到已记录原因，且没有重试按钮。当时 Assistant 组件 238/238、三文件联合回归 246/246、Portal 全量 68 files/892 tests 通过。后续 Assistant 239/239、Portal 全量 893/893 已复跑；不同测试集合的联合总数不从全量数推算，最新复验见本文件末尾。
- **检查：**目标 ESLint、Portal typecheck、PC build 和 git diff --check 通过。PC build 有既存大 chunk 提示。
- **边界：**本地自动化覆盖 API/前端合同；未启动实际 PC 或真实 DSH/Broker。R24/T54 仍需核验实际工具事件、账本和用户可见状态一致。

### R02 路由决策持久结算校验补充（2026-11-25）

- **根因与修复：**合法结构化只读 `tool` 路由在解析后进入 PostgreSQL 用量结算时，被 `validStoredRouteDecision` 因缺少 `tool` 分支拒绝。存储校验现接受两个既有只读工具，并复用上下文、参数及字段组合门禁；结算路径复核确认 `ExplicitNew` 仍只取结构化路由字段，存储层不再用正文词表否决该决定。
- **验证：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run 'TestValidStoredRouteDecision|TestStoredRouteFileDeliveryIntent' -count=1`、`go test ./internal/app ./internal/worker -run ConversationRoute -count=1` 通过；`gofmt -d`、`git diff --check` 通过。新增 `TestConversationRouteModelToolDecisionSettlesAndAppliesDirectTool` 使用独立 loopback 临时 PostgreSQL：`CH_TEST_DATABASE_URL=<loopback DSN> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^TestConversationRouteModelToolDecisionSettlesAndAppliesDirectTool$' -count=1 -v`，1/1 通过；确认模型调用结算、route routed、用户消息 applied，以及隐藏 Broker 工具调用和参数持久化。临时容器已移除。
- **限制：**集成用例的模型回复是 fixture，不代表真实 DSH/模型语义或 PC 交互；真实网页工具未执行。R02/T45–T46 保持未完成。

### R23 对话界面源码规则复核（2026-11-25）

- **结果：**只读核对 Assistant、Reviews、TaskApprovalCard 与 MCP App integration；单个思考状态在消息列表末尾渲染一次、没有 Task 停止按钮、助手回复元数据默认隐藏并仅 hover/focus 显示、审批卡为左侧 Morde 行、任务动态没有审批/验证/停止/Workbench 控件。未发现可复现源码缺陷。
- **验证：**`cd web/portal && npm test -- --run src/routes/Assistant.test.tsx src/routes/Reviews.test.tsx src/components/TaskApprovalCard.test.tsx src/components/TaskApprovalMcpApp.integration.test.ts`：4 个测试文件、256/256 通过。2026-11-24 的 266/266 是历史版本的不同测试集合，本记录不以测试数差异推断回归。
- **限制：**本次仅源码/组件审查，没有实际 PC 交互、浏览器键盘/鼠标或本地服务联验；R23/T51/R22 仍未完成。

### R00 较早全仓本地验证快照（2026-11-25，后续状态见本文件末尾）

- **Server：**env GOPROXY=off GOSUMDB=off make test race cover 通过；内部覆盖率 45.1%。make generate 通过，sqlcgen 生成目录无差异。CH_TEST_DATABASE_URL 未设置，因此条件 PostgreSQL 集成未覆盖。
- **Portal（该次快照）：**`npm test -- --run` 通过，68 个测试文件、892/892；Portal typecheck 与 PC build 通过。当前 Portal 全量为 893/893，见本文件末尾。
- **Server lint（该次快照）：**`make lint` 未通过，共 32 项；诊断分布在 23 个 Go 文件。唯一位于当时有改动文件的诊断是 `cloud_dsh_session_tree.go` 的既存 SA4006 行，未出现在当时 diff；其余诊断文件不在当时变更集中。这是 Server `make lint` 结果，与后续 Portal `npm run lint` 不是同一命令。
- **客户端环境（该次快照）：**当时只读检查发现没有明确可用的 loopback Portal/API/DSH/Guardian 合成服务；存在使用默认用户数据目录的打包版 morde-pc 进程，未复用、停止或启动新实例。之后另有源码 PC 登录与当前启动记录，见本文件末尾；本条不代表当前客户端状态。真实 DSH/模型、工具和跨端验收仍阻塞。


### R24 工作区搜索工作项展示（2026-11-25）

- **缺陷与修复：**真实步骤名 `morde_workspace_search` 之前使用通用“使用工具”标题，不能直观看出 Agent 搜索了工作区文件。现在显示为“搜索工作区文件”；展开详情展示 API 中的实际搜索查询和结果摘要，不推测 URL、命中数或其他工具事实。
- **验证：**`cd web/portal && npx vitest run src/routes/Assistant.test.tsx` 通过，239/239；`npx eslint src/routes/Assistant.tsx src/routes/Assistant.test.tsx --max-warnings=0` 通过；`npm run typecheck` 通过；`npm run build` 的 PC 与 Admin 构建通过（仍有既存大 chunk 提示）；`npm test -- --run` 全量通过，68 个测试文件、893/893。
- **全量 lint：**`npm run lint` 未通过，诊断位于 `HostControlPanel.test.tsx`、`PersonalData.tsx`、`Reviews.tsx` 等其他文件；Assistant 两个本次目标文件的定向 ESLint 通过。
- **限制：**以上是本地 Portal 自动化与构建结果，未操作实际 PC、未连接真实 DSH/模型，未验证运行时搜索调用与账本事实。R24/T54 保持部分完成。


### R07 审批历史事实完整性审计（2026-11-25）

- **发现：**现有 `task_pending_requests` 只能证明已记录审批请求的决定；部分 execution ledger 没有统一 approval binding，且没有持久操作分类声明哪些副作用必须审批。仅遍历已有批准行无法区分只读操作和漏记审批。
- **安全状态：**没有修改代码或迁移。未证明完整审批覆盖时，`ApprovalHistoryVerified` 不得置 true，验证状态保持 `pending/unknown`。
- **解除条件：**定义统一操作分类，并让每个需审批副作用将 Task revision、call/operation identity、approval ID/version/hash 与最终账本状态持久绑定；缺失或歧义保持 pending。不得只加审核表扫描来产生 PASS。


### R05 多项文件应用竞态复核（2026-11-25）

- **实现核查：**单文件 write/delete 的期望 SHA CAS 会阻止冲突项被覆盖；冲突退出不提交新 live baseline。全套操作成功后重新读目标快照，只有和源 manifest 完全相等时才写 baseline。目录级锁未跨越 Host 外部并发写入下的整组 snapshot、mutations 与 baseline 提交，因此冲突仍可能留下前序文件已修改的部分结果；PostgreSQL 锁已串行化 Morde 自身同项目上传 session，当前没有错误 baseline 的证据。
- **验证：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^(TestApplyLiveProjectUpload(PreservesConcurrentChanges|WritesSharedDirectory|MovesUnchangedRenamedFileInSharedDirectory)|TestProjectLiveBaselineIncludesImplicitAndEmptyDirectories)$' -count=1` 通过。
- **后续条件：**若要减少 Host 外部并发对多项操作的影响，需 Host/storage 提供版本或事务合同；路径锁或数据库行锁不能约束持有旧 inode 的非协作写者。Host 外部冲突下的部分应用恢复和 baseline 行为仍待验。未修改代码；真实 PC/Host 同步未验，持有旧 inode 的非协作写入仍不可绝对阻止。R05/T16–T18 保持未完成。


### R02 PlanStep 依赖执行绑定审计（2026-11-25）

- **源码核对：**`domain/task/plan.go:Plan.Validate` 只检查依赖引用、重复项、环和状态枚举；`cloud_dsh_task_plan.go` 将模型计划持久化为 `task.plan` 事件，PostgreSQL 校验调用身份与 plan revision，但没有把 `plan_step_id` 绑定到真实工具/子 Agent 调用及最终成功结算。模型声明 `PlanStep.Status=completed` 不是执行证据。
- **边界：**已有 `task_dependencies` 只门控 Task 与 Task 的依赖，不能替代同一 Task 内的 PlanStep 门禁。
- **解除条件：**持久绑定 `(task_id, task_revision, plan_revision, plan_step_id)` 与真实调用身份和成功证据，派发前在事务中核对所有前置步骤；失败、取消、unknown、旧 revision、缺证据不解锁。该工作需要新状态/存储合同。按 `server/AGENTS.md`，缺少的权威公共合同 `docs/实施/00-总览与公共约定.md` 未恢复前，不加本地迁移或另造字段。
- **验证状态：**本次只读源码审计，未改代码、未运行测试；M02-14/R02 保持未完成。


### R01 ModelGateway 结算写入失败时保留预算（2026-11-25）

- **修复：**Task 模型调用在 Provider 已返回响应、已知用量结算失败后，会使用相同调用身份 best-effort 持久化 `unknown`。若该补偿写入也失败，dispatched reservation 保留，交由现有对账/恢复处理；不会返回响应继续 Agent 循环、释放预算或再次派发 Provider 请求。Project 调用路径不在此次改动范围。
- **验证：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^(TestTaskModelGatewaySettlementFailurePreservesUsageAndDoesNotRedispatch|TestModelGateway)' -count=1` 通过；完整 `GOPROXY=off GOSUMDB=off go test ./internal/app -count=1` 通过，21.319 秒。新增测试包含 3 个子场景：unknown fallback 成功并保留全部 reservation；fallback 失败时仍保留 dispatched hold；known settlement 已提交但 ACK 丢失时补偿 unknown 不覆盖 settled，重试读回已存响应且 Provider 调用次数为 1。`gofmt -d`、`git diff --check` 通过。
- **限制：**上述测试使用 App/store fixture；没有运行 PostgreSQL settlement integration、真实 Provider、实际 PC 或跨步骤长文任务。该变更只覆盖预算账本恢复边界，真实 `task_budget_exhausted` 根因与 8K token 首/中/尾语义仍未验证，R01/T49–T50 不关闭。


### R03 父子 Agent 失败与未知结果复核（2026-11-25）

- **结论：**只读审查 `cloud_dsh_session_tree.go` 的子 Agent dispatch/result/settle 及现有 nested-session 测试。成功需有可对账 checkpoint；失败摘要和 failed/cancelled/unknown 状态回到父 Agent；后台输出续读校验终态和连续游标；恢复时 unknown 子任务不重启。未发现安全、局部的生产代码修复点，没有修改代码。
- **验证：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/worker -run '^(TestCloudDSHChildSuccessRequiresReconciledHistory|TestCloudDSHChildToolResultExposesOnlySafeActionReferences|TestCloudDSHExecutorRunsAndSettlesPersistedChildSession|TestCloudDSHBackgroundOutputContinuationRequiresMatchingTerminalStatusAndCursor|TestCloudDSHBackgroundOutputContinuationRequiresContiguousOutput|TestCloudDSHPersonalRecoveryRejectsUnknownCancelledOrRunningChildren|TestCloudDSHNestedWorkerFailureReachesCoordinator)$' -count=1 -v` 中 6 个普通 worker 顶层用例通过；nested failure PostgreSQL 用例另在一次性 loopback PostgreSQL 16 上运行，3/3 子用例通过（确认 context limit、确认 provider error、未分类错误保持 uncertain）。一次性容器已停止并删除。
- **限制：**本次 PostgreSQL 用例使用合成模型/工具，不验证真实模型语义或实际 PC；协调 Agent 对失败的最终自然语言总结仍待真实 DSH/模型验收，R03/M03-PC 未关闭。


### R23 停止意图与对话界面定向复跑（2026-11-25）

- **Server:** `cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run 'ConversationRoute.*Stop|StopAll.*ConversationRoute' -count=1` 通过，12 项；cd server && GOPROXY=off GOSUMDB=off go test ./internal/worker -run 'ConversationRoute.*Stop|StopAll.*ConversationRoute' -count=1 通过，14 项。停止语义由结构化 Agent 决策表达，拒绝用正文关键词触发；本轮未设置 `CH_TEST_DATABASE_URL`，未跑 PostgreSQL 集成。
- **Portal:** `cd web/portal && npm test -- --run src/routes/Assistant.test.tsx` 通过，239/239；`npx eslint src/routes/Assistant.tsx src/routes/Assistant.test.tsx src/components/TaskApprovalCard.test.tsx` 通过。
- **边界（该次停止意图定向复跑）：**当时未启动或操作实际 PC，也未连接远端或数据库。上述测试证明本地路由/API/UI 合同，不证明真实模型意图理解、取消最终态、审批 iframe 操作或 PC 视觉验收；后续实际 PC 记录见本文件末尾，R23/T51 保持部分完成。

### R24 工作项明细数据源与状态映射复核（2026-11-25）

- **结论：**只读复核当前 Assistant 工作项列表与展开详情。只有授权读取到 `TaskStepDetail` 且状态可用时才展示明细；查询、目标、命令和输出取自服务端已有字段，错误原因/等待/失败/取消/unknown 使用明确状态分支；权限错误会清除旧详情，MCP 参数与结果按服务端脱敏边界省略。没有发现可仅靠现有字段安全补齐的缺项，未改代码。
- **验证：**Portal `Assistant.test.tsx` 239/239 通过，Assistant 定向 ESLint 通过。结果与原 R24 测试记录一致。
- **限制：**未启动实际 morde-pc；真实 DSH 工作项字段与工具账本一致、屏幕上的展开交互仍待 PC/真实 DSH 验收，R24/T54 不关闭。

### R01/R03/R11 本轮复验补充（2026-11-25）

- **R01 PostgreSQL settlement 单调性：**`cd server && CH_TEST_DATABASE_URL=<仅 loopback 的一次性 PostgreSQL DSN> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^TestPostgresUnknownSettlementCannotOverwriteSettledModelCall$' -count=1 -v` 通过。该用例用 `ModelCallTask` 绑定真实 Task fixture，验证后续 `Unknown` 被拒绝，账本保持 settled，Task 用量与账户预算不变；临时容器已删除。
- **R03 nested failure：**一次性 loopback PostgreSQL 上 `TestCloudDSHNestedWorkerFailureReachesCoordinator` 的 context limit、provider error、unclassified uncertain 三个子场景通过。仍是合成模型/工具；真实 coordinator 自然语言汇总与 PC 未验。
- **R11/T49 真实模型：**运行 `TestDeepSeekFlashDialogueThroughMordeModelGateway/long_input_usage_and_history_follow-up_routing`，仅向真实 Provider 提交本机生成的 51,842 字节合成档案。首轮报告 18,502 tokens 并正确回答总数及首/中/尾锚点；完整历史续问报告 18,575 tokens 并正确回答记录 0400。截断历史追问首次错误请求用户重发；强化路由提示后，同一真实 Gateway 场景通过并选择 `new`；历史仍不完整时，自包含 1+1 问题返回有正文的 `reply`。提示只做模型策略，不含关键词强制路由。离线 H09 回归通过，但它断言提示合同，不等同真实模型行为。
- **未覆盖：**没有验证 Task Agent 实际执行授权历史搜索工具、原对话最终交付、真实 `task_budget_exhausted` 第二轮原因、128 KiB 以上初始消息投递或 PC UI；未连接测试服务器、未外发文件。
- **最小窗口回归与最终复跑：**首版历史规则使 `TestConversationRouteActiveTaskControlEvidenceFitsMinimumWindow` 失败（提示 8,682 字节）；压缩为 443 字节规则后该用例通过，且完整 `go test ./internal/app ./internal/worker -count=1` 通过（App 21.217 秒、Worker 65.025 秒）。随后用最新提示重跑 DeepSeek 单一合成长文子用例，依赖缺失历史选择 `new`、自包含问题仍直接 `reply`，Provider 用量为 18,502/18,575 tokens。该回归证明提示加入后未挤掉 4,096-token 路由窗口中的安全控制上下文。
- **新增自包含问题模型正例回归：**在 `HistoryIncomplete=true` 的路由上下文中，真实 DeepSeek 对自包含的 `1+1` 仍返回有正文的 `reply`；包含该断言的 live 长历史子用例通过。`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -count=1` 通过（21.626 秒）。

### R10/S09-45 Workspace commit/write unknown 防重放回归（2026-11-25）

- **根因与修复：**Hostless 与 live Workspace publish 错误路径过去会把部分提交后不确定状态返回 AgentToolFailed。live 路径进一步确认 WriteRegularFile 可能在 rename 生效后因目录 fsync 返回错误，写后 manifest/snapshot 读取也可能失败。现以 durable receipt 和实际 live snapshot 对账；回执读取失败、pending、写 adapter error、写后快照错误均返回 unknown，由当前 Broker 暂停并沿原调用恢复；确定业务拒绝/终态冲突回到同一 DSH Agent。
- **验证：**cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^(TestCloudDSHWorkspaceWriteCommitResponseAndReceiptLookupFailureStaysUnknown|TestCloudDSHWorkspaceWriteCommitErrorRequiresReceiptOrKnownPreWriteRejection|TestCloudDSHLiveWorkspaceWrite)' -count=1 -v 通过，7 个顶层测试及 8 个子测试。断言包括副作用发生后仍 unknown，回执/快照恢复后同一 pinned call 成功且 WriteRegularFile/commit 次数不再增加；配额/冲突的确认拒绝交回 Agent。针对同一 Workspace 回归的 go test -race 通过，go vet ./internal/app、gofmt -d、git diff --check 通过。
- **Agent-first 边界：**此修复不通过硬编码词句判断用户意图；用户语义由 Agent 判断，稳定业务拒绝使用类型化错误/回执交给 Agent 选择下一步。无法确认的副作用不让 Agent 猜或重试，先对账；R20 的持久自然语言终态解释仍缺合同。
- **限制：**仅本地合成 Store/文件系统测试，未运行 PostgreSQL 集成、实际 PC、真实 DSH/模型或远端服务；R10、T55 和 M11-01–04 不能关闭。


### 2026-11-25 当前工作树验证与 PC 状态更正

- **Portal 自动化：**`cd web/portal && npm test -- --run` 通过，68 个测试文件、893/893；`npm run typecheck` 通过。Assistant 定向测试最近记录为 239/239；Assistant/TaskApprovalCard/MCP App 三文件联合回归最近记录为 246/246，但这两个定向计数来自单独测试集合，不能从 893 全量数推算或相加。此前 237/237、238/238、892/892、245/245、240/240、247/247 均为各自运行时的历史快照，已被后续相应测试复跑取代或只保留作历史证据。
- **Portal lint：**本轮 `cd web/portal && npm run lint` 失败，当前诊断为未修改的 `PersonalData.tsx` 与 `Reviews.tsx` lint error、`FloatingError.tsx` Hook dependency warning；此前 `HostControlPanel.test.tsx` 中未使用的 callback 参数已修正，不再出现在本轮输出。本记录不把 Portal lint 失败与 Server `make lint` 的历史 32 项混为一谈。
- **路由提示与 Assistant 消息 UI 回归（2026-11-25）：**路由提示规定 `explicit_new` 只表示用户明确要求重新开始/重跑；重复文本或重发默认走现有幂等处理，不自动新建 Task。提示只指导 Agent 结构化判断，没有增加关键词/正则解析；路由 Agent 验证 App 全量与路由定向测试通过。Assistant 回归覆盖消息气泡仅在 hover/focus 显示时间与复制、对话底部单个思考指示、由自然语言进入停止路由且无任务停止按钮，以及左侧 Morde 审批卡。Assistant 239/239、Portal 全量 893/893、typecheck、目标 ESLint 与全工作树 `git diff --check` 通过。此轮 UI/路由回归未启动实际 `morde-pc`；此前隔离 PC 登录状态不明并已中止，因此不计 PC 端到端验收。
- **Runtime 与 Server：**`cd runtime/morde-cloud-runtime && npm test` 通过 244/244；step04 曾记录的 242/242 是此前快照。`cd server && GOPROXY=off GOSUMDB=off make test` 与 `GOPROXY=off GOSUMDB=off make race` 本轮均通过；未设置 `CH_TEST_DATABASE_URL`，条件 PostgreSQL 集成被跳过。首次隔离 PostgreSQL `make it` 曾失败于 checkpoint 初始工具定义不匹配；修复后及路由测试夹具校正后的最终复验结果见本节末尾。先前 `make test race cover` 及覆盖率数据属于历史运行，不能代替本轮命令或失败的 `make it`。
- **真实 DeepSeek ModelGateway 定向复跑：**在本机授权环境中使用 `MORDE_TEST_DEEPSEEK_KEY`（密钥值未写入记录），执行 `cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^TestDeepSeekFlashDialogueThroughMordeModelGateway/long_input_usage_and_history_follow-up_routing$' -count=1 -v -timeout=4m`，通过。测试仅发送测试内生成的 51,842 字节合成档案；首轮 Provider 报告 18,502 tokens，完整历史续问报告 18,575 tokens。该结果是 ModelGateway/路由真实模型证据，不是 PC、Task/DSH 或任意长文完整 E2E。
- **实际 PC：**此前另一次源码 PC 记录为登录测试服务后显示账号已有主会话，当时只查看既有内容，没有发消息、创建 Task、打开任务详情或上传文件，也未修改远端数据库/密码；本机隔离 userData 不隔离服务端账号数据。本轮隔离 `make pc` 完成 Portal 与 Workbench 构建并启动源码 Electron 登录 UI。登录交互后界面显示既有会话内容，但 Electron 主日志同时报告用户名/密码错误，认证状态不可靠；已中止应用并删除本地隔离 profile。没有发送新消息、创建 Task、上传文件或修改远端数据库/密码。此次是中止且含糊的尝试，不证明登录成功，也不计 PC 验收。没有用普通用户 Web 或 iOS 代测，PC 登录尝试本身未使用模型 API key，也未上传文件或发送新对话；本记录相邻上一条单独记载了经授权的 DeepSeek 合成文本测试。
- **状态判断：**本节只更新验证快照，不改变分步 TODO 的完成状态。自动化、构建和历史登录记录均不能替代实际 PC + 合成服务/真实 DSH 的要求；R20、M07-05、M04-06、M10-06 及相关 T 场景仍按各自 TODO 中的验收状态执行。首次全量 `make it` 曾未通过；最终复验结果见下文。此处只更新证据，不改变分步 TODO 的完成状态。

### 首次服务端全量复验与 checkpoint 恢复问题（2026-11-25）

- **全量 Go 测试：**`cd server && GOPROXY=off GOSUMDB=off make test` 通过，`go test ./...` 全包成功。首次复跑发现一条旧 Worker 提示合同断言仍期待 `authorized originals`；当前提示明确要求 `search authorized history`。测试断言已同步当前文本合同，未改变运行逻辑；修正后全量复跑通过。
- **竞态测试：**`cd server && GOPROXY=off GOSUMDB=off make race` 通过，`go test -race ./...` 全包成功。上述两项未设置 `CH_TEST_DATABASE_URL`，因此不能覆盖条件 PostgreSQL 集成。
- **PostgreSQL 集成：**使用仅绑定 loopback、无持久数据卷的一次性 PostgreSQL 执行完整 `make it`，Worker 包失败于 `TestCloudTaskSurvivesClientDisconnectAndPublishesItsPrivateWorkspaceView`。测试诊断显示 checkpoint 恢复要求的初始定义为 `morde_workspace_list`（`source=base`），当前重建的 Task 工具集合没有该定义，因而报 `dsh checkpoint tool definition is no longer authorized`。后续 `agent task authorization is unavailable` 是 Task 进入 `waiting_user` 且 lease 释放后的次级诊断，不证明授权被撤销。执行层仍 fail-closed，未降低权限、重放工具或修改远端服务。
- **结论与后续：**完整 `make it` 仍未通过，R09/R18/A05 保持未完成。恢复合同需兼容经过完整性校验的历史工具定义，同时每次实际执行仍核验当前 Task/Host/Workspace 授权；不能为通过测试放宽授权。此 checkpoint 阻塞也使“错误先交给 Agent 自我处理”的恢复体验无法在该场景验收。
- **静态检查：**`git diff --check`、对当前已修改/新增 Go 文件执行 `gofmt -d` 均无差异；`cd server && GOPROXY=off GOSUMDB=off golangci-lint run --new-from-rev=HEAD ./cmd/... ./internal/... ./migrations` 通过，0 issues。隔离 PostgreSQL 容器已清理。


### 修复后完整服务端复验（2026-11-25）

- **checkpoint 修复：**Host-target Task 不再把 Hostless Workspace 工具定义加入恢复时的工具集合，保持 checkpoint 的 Host 工具身份稳定；伪造的 Hostless Workspace 调用由现有 HostID 栅栏拒绝。权限与 Broker 当前授权检查未放宽，未知结果仍按原账本对账。
- **路由测试修正：**首次全量重跑发现 6 条 PostgreSQL 测试失败。显式文件交付意图测试已改为通过测试 ModelGateway 完成结构化分类、结算、路由和修订；直接调用存储层但没有 settled 模型决策的测试只验证不发生语义推断。H01 提示词断言更新到当前历史检索合同；重复路由用例改为沿实际 schema 追溯原 Task。相应 8 个定向 PostgreSQL 顶层测试、15 个子场景通过。
- **完整集成：**`cd server && CH_TEST_DATABASE_URL=<仅 loopback 的一次性 PostgreSQL> GOPROXY=off GOSUMDB=off make it` 全仓通过，PostgreSQL 包耗时 1166.815 秒。OpenSandbox 集成因未配置 `CH_OSB_URL` 与 `CH_OSB_API_KEY` 跳过；未访问远端。该结果覆盖条件 PostgreSQL 集成，但不替代 PC/真实 DSH 验收。
- **竞态与静态检查：**`cd server && GOPROXY=off GOSUMDB=off make test` 与 `make race` 全仓通过；两者均未配置 `CH_TEST_DATABASE_URL`，各自跳过条件 PostgreSQL 测试。完整 PostgreSQL 覆盖见上一条 `make it`。`golangci-lint run --new-from-rev=HEAD ./cmd/... ./internal/... ./migrations` 为 0 issues；`git diff --check` 与当前改动 Go 文件 `gofmt -d` 无差异。一次性 PostgreSQL 容器已清理。
- **PC/Runtime 分层（截至该快照）：**DSH Runtime `npm test` 244/244，Portal 全量 68 文件/893/893、Assistant 239/239、类型检查及目标 ESLint 通过；实际 `morde-pc` 未做本轮交互验收，先前登录状态不可靠的尝试继续不计通过。该快照的 Portal 全量 lint 仍报告 `PersonalData.tsx`/`Reviews.tsx` 错误及 `FloatingError.tsx` Hook warning；后续修复见本记录末尾。R20 durable 终态说明、R21 128 KiB 以上首轮投递合同、真实 PC/DSH 与跨端验收仍阻塞。

### Portal lint 修复复验（2026-11-25）

- **改动：**`PersonalData.tsx` 按对象 ID、版本和正文签名派生记忆编辑草稿，避免 effect 中同步 setState；`Reviews.tsx` 在当前 render 中受条件保护地收敛越界页码；`FloatingError.tsx` 将通知方法作为稳定依赖。修改保持原有页面结果和交互，不涉及 API 或 PC 专属逻辑。
- **验证：**`cd web/portal && npm run lint`、`npm run typecheck` 通过；`npm test -- --run src/routes/PersonalData.test.tsx src/routes/Reviews.test.tsx src/components/FloatingError.test.tsx` 通过，3 个测试文件、48/48。复核 `git diff --check` 通过。
- **边界：**本轮未通过实际 `morde-pc` 操作上述页面；这是 lint 与受影响 Portal 回归，不计 PC 交互验收。历史 lint 失败记录保留为当时快照，当前全量 Portal lint 状态为通过。

### R05 同项目并发上传创建 fence 复验（2026-11-25）

- **并发场景：**新增 PostgreSQL 集成回归 `TestWorkspaceProjectUploadConcurrentCreatesSerializeSameProjectBaseline`。测试用屏障确保两个上传请求都先读取同一个 source baseline，再并发创建；断言只有一个同步 session 创建成功，另一个返回 `workspace busy`，数据库只留一个 session。
- **验证：**在一次性 loopback PostgreSQL 上，以 `go test -race ./internal/store/postgres -run '^(TestWorkspaceProjectUploadConcurrentCreatesSerializeSameProjectBaseline|TestWorkspaceProjectUploadReceiptRejectsConcurrentBaselineAdvance|TestWorkspaceProjectUploadUsesInstallationCredentialWithoutSyncthingBinding|TestAgentWorkspaceProjectUploadCommitsDirectlyWithoutMaterialization)$' -count=1 -v -timeout=6m` 通过，4/4 顶层用例；明确设置 `CH_TEST_DATABASE_URL`，未跳过 PostgreSQL。`gofmt` 与 `git diff --check` 通过，临时容器已停止并自动移除。
- **边界：**生产 Store 已用 Workspace、项目目录和 source baseline 行锁、未决 application 检查及基线版本复核串行化 Morde 自身同项目上传；此用例证明服务端 session 创建 fence，不证明 Host 多文件 mutation 对外部非协作 writer 原子化。外部旧 inode 写入仍可能导致前序文件已应用而 baseline 不前进。未在实际 PC、真实 Host 云端或 Agent Workspace 读取中验收；M04-05/R05/T16–T18 保持未完成。

### 2026-11-25 实际 PC 本地合成审批卡与参数 schema 错误回送复验

- **合成服务：**`TestConversationBrowserAcceptance` 的 `approval` 场景首次未进入目标 Task，因为固定模型 fixture 仍匹配旧分类提示词 `Classify the user's new message`；当前提示词已改为 `Classify the latest request`。只修正测试 fixture 匹配，没有改生产路由规则或放宽校验。
- **PostgreSQL/服务端：**使用一次性 loopback PostgreSQL（`127.0.0.1:59517`）运行 `CH_TEST_DATABASE_URL='postgres://postgres:local-only@127.0.0.1:59517/postgres?sslmode=disable' MORDE_BROWSER_ACCEPTANCE=1 MORDE_BROWSER_ACTIVITY=1 MORDE_BROWSER_ACTIVITY_SCENARIOS=approval MORDE_BROWSER_ACCEPTANCE_LISTEN_ADDR=127.0.0.1:61004 MORDE_BROWSER_ACCEPTANCE_TIMEOUT=4m GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^TestConversationBrowserAcceptance$' -count=1 -v -timeout=5m`，通过，测试耗时 106.75 秒。服务端 fixture `/__morde_fixture/verify/approval` 返回 `verified`、`agent_acknowledged=true`、`task_status=waiting_user`、`waiting_reason=approval_required`、`pending_request_status=pending`。
- **实际 PC：**以源码 `MORDE_TEST_USER_DATA=/tmp/morde-muse-pc-approval-20261125-rerun make pc` 启动，不使用普通用户 Web 或 iOS。对话可访问性树在 Morde 助手消息下找到待批 MCP App；进入 PC“审核”页可见同一条待处理 `确认合成测试操作` 审批，证明两处读到了同一 pending 请求。未点击允许或拒绝。源码使用 `.chat-message-row-assistant`（flex 默认起始对齐，用户行显式右对齐），因此布局合同指向左侧；截图 API 受系统录屏权限阻止，未目视确认运行时像素位置。此结果只验证本机合成服务与 PC 客户端入口，不含真实 DSH/模型或副作用。
- **视觉限制与清理：**Electron 截图接口返回系统 Screen Recording 权限错误；因此可确认组件在助手消息树中，但本轮不能目视确认具体 x/y/左对齐。先关闭 PC 释放 SSE 后测试正常退出；一次性 PostgreSQL 容器和两个本地隔离 profile 已清理。

### S09-46 已知运行时工具参数 schema 错误安全回送（2026-11-25）

- **验证命令：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^(TestCloudDSHToolBrokerReturnsArgumentSchemaFailureToAgentBeforeOperationCreation|TestCloudDSHToolBrokerKeepsAuthorizationFailureOnOriginalPreparePath|TestRuntimeToolExecutorPrepareMarksOnlyScopedArgumentSchemaErrors)$' -count=1` 通过，3/3；`cd server && GOPROXY=off GOSUMDB=off go test ./internal/worker -run '^TestCloudDSHExecutorReturnsDefinitiveToolFailureToSameAgent$' -count=1` 通过，1/1。实现会话另报告 `go test -race ./internal/app -count=1` 通过。`gofmt -d` 和 `git diff --check` 通过。
- **结论：**只有已知工具、scope 正确且本地 schema 可确定参数错误、操作尚未派发时，才记录 `invalid_tool_arguments` 并把脱敏修正提示交回 Agent；缺失/类型错误/无效 `workspace_id` 不创建操作账本、不调用 handler。授权错误保持原 fail-closed 行为。Worker handoff 测试与新 schema 分支尚未在同一测试中端到端联接，真实模型是否会纠正参数未验；其他普通错误与 unknown 不因此进入 Agent 可重试分支，unknown 仍需先对账。R10/M09-07/T55 未关闭。


### S09-46 最新安全边界复验（2026-11-25）

- **Broker/Executor：**`GOPROXY=off GOSUMDB=off go test -json ./internal/app -run '^TestCloudDSHToolBroker(ReturnsArgumentSchemaFailureToAgentBeforeOperationCreation|ReturnsInvalidRuntimeArgumentsIdempotently|FailsClosedForInvalidRuntimeArguments|KeepsAuthorizationFailureOnOriginalPreparePath)$' -count=1` 通过。完整 `go test -json ./internal/app -count=1`：1996 pass、0 fail、5 skip。新增覆盖合法 JSON schema 错误的 checkpoint 精确回放、输出不符转 unknown、权限撤销、账本已存在/查询失败、缺失 fence 与同 CallID 不同参数。
- **Worker/Store：**`TestCloudDSHExecutorLetsSameAgentCorrectInvalidRuntimeArguments` 通过 1/1：固定模型 fixture 在同一 Session 收到脱敏 schema 错误后选择合法只读修正，原失败项保留。使用本轮专属一次性 loopback PostgreSQL 执行 `TestPostgresTaskToolInvalidArgumentsPersistsSanitizedPrepareEvidence`，通过 1/1；另有 `TestValidTaskToolCallFailureEvidence` 14/14。数据库测试验证稳定分类、精确身份、无原始参数泄漏及重放冲突不产生重复持久状态。
- **边界：**Broker 定向、Worker 协议 fixture 与 Store 持久化分层验证，尚未由一条测试串成 Broker→Worker 全链路；固定 fixture 不证明真实模型会选择安全修复。未在实际 PC 或真实 DSH/模型验收。自然语言语义由 Agent 判断，代码只硬约束 schema、授权、身份和副作用账本。普通错误、授权/范围失败及已派发 unknown 不转为可重试结果；R10/M09-07/T55 不关闭。`gofmt -d` 与 `git diff --check` 无差异。

### 2026-11-25 T51 与 R03 本地 targeted recheck

- **PC 对话结构回归：**新增两项 `Assistant.test.tsx` 断言：用户/助手气泡内无默认 meta、按钮或 status；运行中只在消息列表末尾保留一个 thinking row/dots。命令 `cd web/portal && npm test -- --run src/routes/Assistant.test.tsx -t 'associates user and assistant messages with hover metadata and keyboard access|keeps the animated thinking bubble during active work after an assistant reply starts'` 通过，2 项通过、237 项跳过。`npm run typecheck` 与 `npx eslint src/routes/Assistant.tsx src/routes/Assistant.test.tsx` 通过。只动测试，没有生产 UI 改动；本轮没用实际 PC 手工验这些交互，T51 仍不通过。
- **Child Agent 失败交接复核：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/worker -run '^(TestCloudDSHExecutorLetsSameAgentRecoverFromDefinitiveReadFailure|TestCloudDSHExecutorKeepsUnknownReadOutcomeDistinctFromDefinitiveFailure|TestCloudDSHExecutorKeepsRawToolErrorUnknownWithoutRetry|TestCloudDSHExecutorReturnsDefinitiveToolFailureToSameAgent|TestCloudDSHExecutorRunsAndSettlesPersistedChildSession|TestCloudDSHBackgroundOutputContinuationRequiresMatchingTerminalStatusAndCursor|TestCloudDSHBackgroundOutputContinuationRequiresContiguousOutput|TestCloudDSHPersonalRecoveryRejectsUnknownCancelledOrRunningChildren)$' -count=1` 通过，8 项。源代码审查未发现可明确修复的缺陷；本次 `TestCloudDSHNestedWorkerFailureReachesCoordinator` 的 PostgreSQL 子场景因未设置 `CH_TEST_DATABASE_URL` 跳过。早先一次性 loopback PostgreSQL 的三项 child failure 子场景通过是独立历史证据，不与本次混记。无代码变更；真实 PC/模型 handoff 仍待验。

### 2026-11-25 SIT 再合并路线修正

- **本地代码：**影响图仅作为候选，不再由文件名、改动计划或旧图断言覆盖；Host 任务保留 E07 和独立 H07。Hostless 任务没有 shell 测试工具，现有 E07 例外仍在，不能将其视为测试通过。live Workspace 的已知不可用回同一 Agent。无效持久文件意图在完成栅栏处拒绝，不再由正文关键词猜测。摘要/验证只重试确定未派发的账户并发预留限制；Provider 请求结果/用量未知保持账本并停止重派。任务的虚假重试计划已移除，认证无 Provider code 时仍按认证错误分类，429 的 `Retry-After` 保留。
- **自动化：**`server` 下最新 `make test`、`make race`、`make cover`（总语句覆盖 45.7%）及先前的 `make generate` 通过；这些运行均未设置 `CH_TEST_DATABASE_URL`，条件数据库场景跳过。复核时曾误移除 Host 无写入分支的 E07 检查，`TestTestGateAppliesToHostFixWithoutRecordedWrites` 失败；已恢复该检查并定向复验通过。恢复后一次并发 `make cover` 出现 `TestRuntimeToolExecutorRenewsRuntimeLeaseDuringLongOperation` 租约时序失败，已结束该次运行；隔离执行该用例 5 次通过，随后全量 cover 复跑通过。`go vet ./internal/app ./internal/worker ./internal/store/postgres ./internal/evaluation` 通过；指定 `golangci-lint v2.15.0 --new-from-rev=HEAD` 为 0 项，完整 `make lint` 有 32 项基线问题，不能标全量通过。
- **隔离 PostgreSQL 16：**`TestPostgresTaskValidationFactsResolveWithE09Ledger`、摘要账号/项目结算与 unknown 对账、审核用量与过期 fence、模型预算 unknown 定向组通过；新增 `TestConversationSummaryModelRateLimitKeepsUnknownAndDoesNotRedispatch`（账号/项目）和 `TestPostgresReviewRateLimitKeepsUnknownAndDoesNotRedispatch` 通过。确认实际 Provider 429 模拟只派发一次，保存 unknown 与 `Retry-After`，同 ID 不重派。全量 `make it` 首次发现 `TestSmokeGateAccounting` 继承外层数据库地址而误判；已隔离假环境并定向复验。修复后全量复跑 1363.537 秒，`TestPostgresTaskEventChainFactsAndReplay` 因旧夹具缺少验证模型来源违反数据库约束而失败；其他包通过，OpenSandbox 跳过。已按现有约束补齐夹具，在默认 `fsync=on` 下该用例定向复验通过；完整套件失败事实保留。为缩短全量复跑时间，该次一次性 loopback 数据库运行中途将 `fsync` 从 on 设为 off。随后列出 PostgreSQL 包的 1027 个顶层测试并分为四个独立进程组、设置 `CH_TEST_DATABASE_URL` 及 `-count=1` 复跑，四组均退出 0（约 329/353/358/369 秒）；外部服务及其他未配置条件用例仍跳过。分组运行的临时库从开始即使用 `fsync=off`，不验证断电后的磁盘持久性，也不等同一次完整 `make it` 复跑通过。
- **实际 PC + 合成服务：**通过独立 profile 的源码 `make pc` 登录一次性 loopback 测试服务，在对话发送固定合成输入并驱动 `recovery-unknown`；fixture `verify/recovery-unknown` 返回 verified / waiting_user / dsh_recovery_unresolved，客户端任务详情展示“状态待确认”，未发现停止按钮。原对话没有中断说明，R20 未通过。此夹具不是本次真实 DSH 或 Provider 恢复链路；未使用外部账号、上传文件或发送外部消息。退出 PC 时进程未正常结束，仅终止本次隔离进程并将其独立 profile 移到废纸篓。
- **剩余：**验证 FAIL 的具体事实与晚到 FAIL/失败/取消终态仍缺受限快照和持久通知合同；R19-A 的直接/定时/澄清入口及 R21 的原文 manifest、分页覆盖、checkpoint 和预算跨层合同未完成。真实 PC + DSH/模型、跨端与 OpenSandbox 未验，不能以 fixture 或通过的 Go 测试替代。
<a id="c01-2026-11-25"></a>
### C01 长消息引用交付与最终复验（2026-11-25）

- **实现：**R21 `00241` schema / receipt / Store handoff 已接入 Worker、Runtime 和 checkpoint。超过 128 KiB 的首条、followup、steer 和 revision-batch 后续项通过有界 source reference 投递，绑定 message ID、source / representation SHA-256、manifest、Task revision、conversation、Agent generation、root session、授权版本及 delivery mode；缺 receipt 时 fail closed。Runtime 校验协议头、摘要与外层 fence，checkpoint 恢复沿用原始引用；历史工具按授权逐页读取和校验原文。
- **Worker / Runtime：**`cd server && go test ./internal/worker -count=1` 通过（192.228 秒）。新增 / 扩展用例覆盖 128 KiB+1、1 MiB、1 MiB+1 初始正文，1 MiB+1 followup 与 steer，重复投递、supersede fence、revision batch 超限后按连续前缀分段。本轮新增 `TestCloudDSHRevisionBatchCarriesOneMiBSourceReferenceInOrder` 定向用例通过（1.162 秒），验证 1 MiB+1 receipt-shaped 引用、steer mode、ID/hash、顺序及模型请求不含原文。Runtime `npm test` 通过 249/249（0 fail、0 skipped，234.955 秒），包括 bounded marker 的 digest / fence 校验、普通消息仅包含协议前缀时的识别边界、1 MiB+1 初始引用及 checkpoint 重启恢复。本轮先执行 `npm run build:dsh-compaction`，再运行 `node --test --test-name-pattern='restores a 1 MiB' test/runtime.test.mjs`；revision batch 长引用恢复用例 1/1 通过（0.801 秒）：checkpoint 后重启保留原 marker、顺序，且消息不重复。
- **App / Store：**C01 app 定向组 `go test ./internal/app -run '^(TestAgentCheckpoint|TestCloudDSHAgentMessageSource|TestCloudDSHCurrentMessage|TestCloudDSHCurrentConversationHistory|TestCloudDSHSoul|TestCloudDSHMCPBuiltin)' -count=1` 此前复跑通过（1.446 秒）。loopback PostgreSQL 16.15 上 `go test ./internal/store/postgres -run '^TestPostgresAgentMessageDeliveryReceipt' -count=1 -v -timeout=8m` 此前 4/4 通过（19.560 秒）；本轮在一次性本机 loopback PostgreSQL 再复跑，4/4 通过（5.336 秒，临时集群已关闭清理）：receipt 原子应用 / replay / mismatch、splice claim、inline 与引用消息 receipt、中文 1 MiB+1 source 的连续分页精确重建、stale generation 拒绝，以及长引用经真实 Store receipt 和 `CloudDSHToolBroker.Execute` 连续读取并校验 rune offset / chunk SHA-256、全文 SHA-256 和首中尾锚点。共享工作树中 `conversation_route_file_delivery_integration_test.go` 的 revision 指针编译问题已修正。`go build ./internal/app ./internal/worker`、C01 测试文件 `gofmt -d` 与 `git diff --check` 通过。
- **完整 app 包结果：**早先 `go test ./internal/app -count=1` 曾因 Host / Task Plan metadata 与 `TestCloudDSHMCPExternalCallWaitsForExactApproval` 断言失败。共享编译问题和同授权 join fixture 修正后，B-01 在当前共享快照复跑 `GOPROXY=off GOSUMDB=off go test ./internal/app -count=1 -timeout=8m` 通过（44.397 秒）；C01 定向 App 路由组另通过（1.571 秒）。
- **DSH 插件核对：**当前 `@deepseek-ai/dsh-*` 依赖固定为 `0.2.2-rc.1`；对照 [DeepSeek Harness 上游插件目录](https://github.com/deepseek-ai/deepseek-harness)，本需求使用 Morde 的用户 / Task 授权、Store receipt 和 checkpoint 合同，没有合适的上游插件可替代；因此复用现有 DSH session、checkpoint、compaction、tool-result-pruner、token-meter 和 MCP，没有增加依赖或第二套 Runtime。
- **此前 PC 观察 / 未验收（旧 Portal 快照）：**按用户授权检查隔离源码 `make pc`。C01 合成会话中可见 131,073 字节测试消息已持久化，助手回复“当前请求内容只显示了有界预览。请重新说明要执行的任务，或先补充完整内容。”没有观察到 Task ID、任务进度或首中尾答案，因此该连接环境的这次交互失败；测试机 Portal 运行二进制时间为 2026-11-24，未部署本轮 C-01 代码，不能据此判断本地改动。本机无 `localhost:7080` 服务监听，`limactl list` 无实例，无法让 `make pc` 连到当前工作树 Portal / DSH。只读 SSH 再检查时，`morde-portal.service` 返回 `ActiveState=deactivating`，Docker 清单只显示已有 sandbox / OpenSandbox / registry / PostgreSQL 等容器；未替换或重启现有服务。另有独立 `/tmp/morde-e02-user-data` 的 `make pc` 进程，未触碰该进程。该次旧快照没有执行远端迁移、数据库 / 密码修改或文件上传，也没有使用外部 API key；后续当前工作树 Portal 的 PC 复验结果见下方单独条目。
- **未覆盖：**未通过实际 PC 提交 128 KiB+1、1 MiB、1 MiB+1 并由真实 DSH 工具读出首 / 中 / 尾或全文页；未完成 T39–T41 的真实模型超窗口语义验收及 T57/T59 的实际模型验收。受控模型、Go 单测和 PostgreSQL 集成仅证明本地身份、授权、幂等、恢复及有界读取合同，不等同真实模型理解或产品端验收。
- **本轮当前源码实际 PC 复验（2026-11-25，未通过长输入语义验收）：**在源码 `morde-pc` 界面上，DeepSeek Flash 的文本与工具连接检查均通过。候选 Portal 服务连接到远端转发 `127.0.0.1:7180–7182`，使用隔离 DB/schema 247。PC 上传并持久化了一条 131,078 字节合成消息；计划长度为 131,073 字节，误多追加了尾缀 `probe`。数据库记录的首 / 中 / 尾 marker 为 1-based 位置 `173`、`65,613`、`131,056`（ASCII 内容，字符位置与字节位置相同）。分块上传及 commit 返回 HTTP 202，初始状态为 `conversation_message_routes=processing`、route model call=`unknown`，Task 数为 0。Portal 日志仅记录通用 `upstream_error`，不能区分 Provider 拒绝、响应无效或其他上游错误；调用结算仍为 `unknown`，未重派同一消息 / 调用。Portal 曾因隔离 Agent Runtime 的 `startup_failed` 活动租约回收错误退出。Store 修复后 Portal 将候选 DB 从 schema 247 迁移到 248 并稳定运行；route 最终为 `waiting_user`，assistant clarification 已持久化，Task 数仍为 0，模型调用仍为 `unknown`。随后使用独立 profile 的源码 `make pc` 重新登录，并从实际 PC 窗口只读确认原消息及澄清回复可见（精确 marker 见 C-01 专项记录）；未重新提交消息。未观察到 DSH 原文读取或助手首 / 中 / 尾语义答复。因此该次 P+D 未通过，T49/T50 仍未关闭；连接检查成功和消息持久化不等于路由成 Task 或长文语义通过。
- **Store stop-candidate 定向集成：**`TestPostgresListsBoundedAccountRuntimeStopCandidates` 在临时 worktree `e7e46780` 的当前 C-01 HEAD 和独立 PostgreSQL 16 容器中通过（1/1，`CH_TEST_DATABASE_URL` 指向一次性 loopback 实例）。覆盖活动租约 `startup_failed` 暂缓、租约到期后候选出现、活动 `runtime_failed` 和显式 `stopping` 保持可回收。Portal `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o /tmp/morde-c01-runtime-fixed-linux-amd64 ./cmd/portal` 构建成功；候选二进制摘要核对后部署到隔离目录，迁移 schema 247→248。未触碰其他测试库或主库。

### D01 失败恢复与验证事实定向复验（2026-11-25）

- `cd server && go test ./internal/app ./internal/worker -run 'TaskValidation|DefinitiveToolFailure' -count=1` 通过。
- `cd server && go test ./internal/worker -run 'TestCloudDSHExecutor(ReturnsDefinitiveToolFailureToSameAgent|LetsSameAgentRecoverFromDefinitiveReadFailure|KeepsUnknownReadOutcomeDistinctFromDefinitiveFailure|StopsAfterDurableTerminalToolAttempt)|TestCloudDSHNestedWorkerFailureReachesCoordinator' -count=1 -v`：同 Session 回传、可修复只读失败、unknown 不重派、terminal 停止四项通过。首次未设置 DSN 的运行跳过 nested child failure 子场景；随后启用本机 loopback PostgreSQL 的复跑通过全部三个子场景。
- `cd server && go test ./internal/worker -run 'TestTaskValidationReviewInputIncludesBoundSummariesAndVerifiedArtifactContent|TestValidReviewContentEvidenceChecksCompletePreviewDigest' -count=1 -v` 通过。完整内容读取与 SHA-256 绑定不等同内容正确性；超过 4 KiB 的正文只给模型 4 KiB 预览并保持 `ContentComplete=false`/pending，元数据或来源绑定不足也不支持 PASS。
- 通过从 A-01 基线记录读取 loopback DSN、仅注入测试子进程，复跑 `go test ./internal/app ./internal/worker` D-01 定向组：App 与 Worker 均通过，其中 child-to-parent 三个 PostgreSQL 场景、`TestTaskValidationReviewWorkerPersistsGatewayResultWithPostgres` 持久化场景通过。`go test ./internal/store/postgres -run 'TaskValidation|ConversationResultReview' -count=1 -v` 所选 16 个 PostgreSQL 用例全部通过。此前未注入 DSN 的跳过结果已由这次本地数据库复跑补齐；未将 DSN 写入仓库或输出。
- 授权拒绝与耗尽工具预算不派发的 App 回归通过 2 项；普通 Go 工具执行错误保持 unknown 且不重试的 Worker 回归通过。
- D-01 后续在隔离 PostgreSQL 16.15 上运行 `go test ./internal/app ./internal/worker -run 'TaskValidation|DefinitiveToolFailure' -count=1 -timeout=8m`，app/worker 通过；`go test ./internal/store/postgres -run 'TaskValidation|ConversationResultReview|TaskTerminalDeliveryOutbox|TaskResultReview' -count=1 -v -timeout=8m` 通过。覆盖晚到验证 outbox 在已发布聚合回执和已完成 Task 助手消息两种路径写入，outbox 插入失败时 validation review 回滚，重复 completion 不重复写入；未发布首结果不新增晚到来源。测试临时库仅绑定 loopback 并在结束后清理。
- **尚未验收：**没有真实 DSH/模型或实际 `morde-pc`。R20 outbox 已有失败/取消和晚到验证来源的事务写入，但发送 Worker、ModelGateway 预算/unknown 对账、授权/修订失效和主 Agent 原对话实际投递仍未完成。失败 `AgentToolResult.Output` 与 checkpoint 的精确重放绑定也意味着脱敏表示须在 Broker 持久化边界统一，不能只在 Worker 回传时改写；D-01 记录该交接且本轮未改共享 Broker。

### A01 基线、公共合同与 R20 终态 source outbox（2026-11-25）

- **基线与合同：**A-01 记录任务进入时 `f502ce7acbcf541b99f15a596bb5df246481d9c9`、共享分支并入当前 `35cf208135212308a5c2bed2579068f61776bad8` 及原 58 条工作区路径；保留已有未提交改动。Node/npm、DSH 锁定版本、隔离 PostgreSQL 与 PC 入口见[基线记录](<../muse_docs/muse_steps/五会话并发实施/A-01-基线记录-20261125.md>)。新建[公共合同 v1](<../实施/00-总览与公共约定.md>)，依据当前项目规则、OpenAPI、迁移、实现和目标区分已核实事实与待实现设计；没有恢复缺失的历史文件。
- **R20 实现：**迁移 `00240_task_terminal_delivery_outbox.sql` 新增独立 durable source 表。server Task 的失败结果在 `CommitTaskProgress`、已确认取消在 `CompleteTaskStop` 写终态事件的同一 PostgreSQL 事务入队；按 `(task_id, source_event_sequence, source_event_type)` 幂等，绑定 owner/conversation/initiator、Task revision、授权版本及事件 payload SHA-256。pause、internal route Task 和非 server Task 不入队。回归覆盖同一 source 重放只保留一条、pause 不入队；注入 outbox insert 故障时确认 Task 状态、终态事件和 outbox row 一并回滚。共享 D-01 随后在已交付结果的验证复核事务内新增 `late_validation` source writer，并由联合 PostgreSQL 回归验证其原子性和幂等。
- **PostgreSQL 命令：**使用仅绑定 loopback 的 PostgreSQL 16.15 和临时库。基线事件链/stop/审批组 `TestPostgresTaskEventChainFactsAndReplay|TestPostgresTaskStopSettlesToolActivitiesWithoutAssumingUnknownResults|TestPostgresPendingApprovalResponseIsVersionedAndAtomic` 通过；R20 source、回滚原子性、事件链与审批组 `TestPostgresTaskTerminalDeliveryOutboxRecordsFailureAndCancellation|TestPostgresTaskEventChainFactsAndReplay|TestPostgresPendingApprovalResponseIsVersionedAndAtomic` 通过；ModelGateway 用量/预算组 `TestPostgresModelSettlementRejectsReviewTextDigestOutsideReview|TestPostgresReviewModelUsageIsIndependentFromTaskExecutionBudget|TestPostgresReviewModelDispatchRejectsExpiredClaimButAllowsSafeAbandon|TestPostgresProjectReviewModelUsageAttributesAndReconcilesToReviewedTask` 通过；晚到验证 source 与上述结果合并复跑 `TestPostgresTaskTerminalDeliveryOutboxRecordsFailureAndCancellation|TestPostgresTaskValidationLateConclusionOutboxIsTransactional|TestPostgresTaskEventChainFactsAndReplay|TestPostgresPendingApprovalResponseIsVersionedAndAtomic` 通过。完整命令见 A-01 基线记录。
- **App 层命令：**审批拒绝/过期/恢复、TestGate、MinimalDiffGate、ModelGateway reservation/settlement/unknown 及 Task 取消预算组以 `go test ./internal/app -run '^(TestCloudDSHToolBrokerRejectedApprovalReturnsWithoutDispatch|TestCloudDSHToolBrokerExpiredApprovalReturnsWithoutDispatch|TestCloudDSHToolBrokerSensitiveApprovalResumesExactCallOnce|TestTestGateDoesNotTreatImpactMapsAsEvidence|TestTestGateHostlessCompleteExempt|TestTestGateCompleteOnCheckpointMismatch|TestTestGateRejectsStaleEvidence|TestMinimalDiffCompleteRecheck|TestMinimalDiffCompleteRecheckOnCheckpointMismatch|TestMinimalDiffHostlessCompleteRecheck|TestModelGatewayReservesSettlesAndReturnsToolCalls|TestModelGatewayRejectsBeforeProviderAndRecordsUnknownOnCancellation|TestModelGatewayDoesNotReleaseToolsWhenUsageIsUnknownOrExceedsReservation|TestTaskModelGatewaySettlementFailurePreservesUsageAndDoesNotRedispatch|TestTaskModelRevisionCancellationSettlesUsageWithoutDeliveringOutput|TestTaskModelChecksDeliveryAndReleasesNeverSentCall)$' -count=1` 通过。
- **未关闭项：**outbox claim/lease worker、稳定 ModelGateway call ID 与预算预留/结算、reply-ready 加密恢复、原会话发布、持久 waiting/unknown 和晚到验证 source 消费仍未实现；M02-14 plan-step 执行绑定的原子 admission/spawn caller、route Workspace snapshot/update-unclear 与 R21 真实 DSH/客户端验收仍待接入。Task/batch/schedule 的结构化字段切片已完成，schedule 的独立验证见下方记录。没有运行全仓测试、真实 Provider/DSH、PC GUI、iOS、云端 Host 或测试机器；没有使用真实 API key 或测试机凭据。自动化结果不能代替 T47/T48/T52–T59 的实际客户端与模型层验收。

### D-01 首结果合并与并发发布复验（2026-11-25）

- **实现与责任：**首次聚合结果仍待发布时，`publishConversationResultReviewInTx` 会在发布事务读取当前验证 verdict；若 D 验证先提交，FAIL 随首条回执交付，不再生成第二个通知。若发布事务先持有 Task 共享锁，验证完成会等待；首回执先写 pending，验证事务随后写一条 `late_validation` outbox source。初次记录时 A 的公共 claim/lease、来源失效、reply-ready 与 published Store API 尚未交接；后续共享快照已加入这些接口且定向 PostgreSQL 回归通过。D 的 source consumer 与交付编排 Worker 仍未实现，并依赖稳定 ModelGateway 调用/预算结算和原会话消息发布接口。
- **PostgreSQL 回归：**隔离 loopback PostgreSQL 16 上 `go test ./internal/store/postgres -run '^TestPostgresTaskValidationLateConclusionOutboxIsTransactional$' -count=1 -v -timeout=8m` 通过四个子场景：已发布聚合回执、已完成助手消息、验证先完成并让 FAIL 进入首回执、发布事务先持锁且验证 completion 阻塞后写入唯一晚到 source。事务失败回滚和重复 completion 幂等仍在该测试内覆盖。
- **共享快照编译修复：**为执行定向集成回归，补上 `agent_checkpoint.go` 的 `bytes` 标准库 import，并在 `conversation_route_file_delivery_integration_test.go` 为新增的 `ApplyConversationRoute` 结果声明局部 `err`；两处只修复编译，不改变行为。`gofmt` 与 `git diff --check` 通过。
- **未验收：**没有 DSH/真实模型、实际 `morde-pc`、source consumer、模型预算/unknown 恢复、发送前授权/修订失效或跨进程发布验收。该 PostgreSQL 用例证明 Store 事务锁顺序及两个结果归属路径，不等于端到端通知完成。

### D-01 当前共享快照复验（2026-11-25）

- 当前共享快照 `go test ./internal/app ./internal/worker -run 'TaskValidation|DefinitiveToolFailure' -count=1 -timeout=8m` 在注入本机 loopback PostgreSQL DSN 后通过。
- 当前共享快照 `go test ./internal/store/postgres -run 'TaskValidation|ConversationResultReview|TaskTerminalDeliveryOutbox|TaskResultReview' -count=1 -timeout=8m` 在隔离 PostgreSQL 16 上通过（65.681 秒）。覆盖 D 首结果合并与锁顺序竞态、验证 source 原子性、验证事实、结果整理及 A 的 outbox claim/reply-ready/published Store 接口。
- 集成期间修复了共享快照短暂的编译/receipt 兼容问题；R21 内部 review 消息和尚无 receipt 的 nullable 投递身份可安全 fail closed，修复后完整定向 Store 组通过。`gofmt` 与 `git diff --check` 通过。
- 精确 Runtime 单测 `node --test --test-concurrency=1 --test-name-pattern='bin\.mjs accepts MORDE_WORKSPACE_DIR' test/runtime.test.mjs` 通过 1/1。一次未过滤的全量 Runtime 测试运行曾出现该测试 ready 超时并被中断（247 通过、1 失败、1 取消）；同一用例单独复跑通过，不计为全量通过。

### B-01 语义路由文件意图切片复验（2026-11-25）

- **实现：**route `new/unclear` 在同一 PostgreSQL 事务中创建 `waiting_user` Task、澄清步骤、版本 1 request 和 `task.waiting_user` 事件。route `new/required` 在当前 route input 无法绑定 Workspace input revision/context digest 时返回 `workspace_id` 错误；route `update/required` 仅允许 Task 已有完整 Workspace snapshot 时继续，避免把未绑定的 Task 标记为需文件交付。显式 `update/unclear` 当前以 conflict 阻止推进。
- **通过：**`cd server && go test ./internal/app ./internal/worker -run 'ConversationRoute|TaskPlan' -count=1`（app 0.558s、worker 1.217s）；`go test ./internal/domain/task -run '^TestPlanValidate$' -count=1`（0.377s）；独立 loopback PostgreSQL 16.15 上 `go test ./internal/store/postgres -run '^(TestConversationRouteNewTaskUsesStructuredFileDeliveryIntent|TestConversationRouteRevisionReadsStructuredFileDeliveryDecision|TestConversationFileDeliveryFollowsAppliedRevisions)$' -count=1 -v`（3 个顶层测试及其子测试通过，13.378s）。临时 PostgreSQL 容器已清理。
- **PC 实测与限制：**`MORDE_TEST_USER_DATA=/tmp/morde-b01-pc-20261125 make pc` 启动本轮源码客户端；实际 PC 登录测试 Portal，加载已有主会话并显示发送入口。未提交新消息或创建 Task：Portal 服务版本未核实为本地代码，无法用它验本轮路由实现。一次登录尝试曾将测试主机口令误填到 Portal 表单并失败；之后 Portal 账号登录成功，没有修改数据库/口令，也没有继续提交主机口令。未运行真实 DSH/模型。
- **其余限制：**route 输入尚无可绑定的 Workspace snapshot，所以 required 新建保持拒绝；schedule 结构化来源与 Store 默认值、PC/iOS clarification answer 的结构化字段接线、route update 的版本化 unclear 澄清、计划步骤 admission/spawn 与 binding 的原子接线、C 的 child 结算接口、R25 修订证据门禁仍未接通。本地自动回归不代表端到端完成。
- **当前快照补充验证：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app ./internal/api -run 'FileDelivery' -count=1` 通过，app/api 分别 0.559s、0.785s。独立 loopback PostgreSQL 16.15 上 9 个 Task/batch/clarification/route 用例在 42.351s 全部通过，临时容器已清理。首轮回归发现 batch item 单独 `unclear` 时 Task 初始状态校验过严，且缺少澄清请求的原始 Store 提交可排队 `unclear`；均已 fail-closed 修复，并新增拒绝两类未澄清 intent 的回归。持久化用例改为显式意图、修订用例不再请求无快照 `required`。当前组覆盖重试/澄清精确绑定、未澄清 `unclear` 拒绝、显式 Task 意图持久化、无快照 `required` 拒绝及 route new/unclear 的原子 version 1 澄清。
- **M02-14 合并快照证据：**A-01 的隔离 PostgreSQL 16.15 合并快照组包含 `TestPostgresTaskPlanStepBindingsRequireDurableOperationEvidence`、`TestPostgresTaskPlanStepMCPBindingUsesOperationLedger`、`TestPostgresTaskPlanStepChildBindingUsesSettledChildStep`，17 个顶层用例整体通过（54.519s）；命令及隔离信息见[A-01 基线记录](../muse_docs/muse_steps/五会话并发实施/A-01-基线记录-20261125.md)。这些用例验证持久 binding、真实 operation/child 结算来源和 readiness，不覆盖 tool/MCP admission 或 child spawn 的原子门控。

### A-01 R19-A schedule 合同增量（2026-11-25）

- **实现：**迁移 `00245_schedule_file_delivery_intent.sql` 持久化 schedule 的结构化 `file_delivery_intent`。Create 省略时默认为 `none`，update 省略时继承现值；显式 null、空值和非法枚举被 API 拒绝。schedule 当前没有 Workspace 绑定，因此 service/API 只接受 `none`，并拒绝 `required` / `unclear`，不按 objective 文本推断。occurrence 创建 Task、个人同步 snapshot 与 DSH schedule 工具都保留该字段；幂等身份包含创建时显式意图。
- **通过：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run 'Schedule' -count=1`、`go test ./internal/api -run 'Schedule' -count=1`、`go test ./internal/domain/schedule -count=1` 通过；loopback PostgreSQL 16.15 上 `CH_TEST_DATABASE_URL=<loopback PostgreSQL DSN> go test ./internal/store/postgres -run 'Schedule' -count=1 -timeout=8m` 通过（124.198 秒），覆盖迁移读写、occurrence Task 和同步 snapshot。`gofmt -d`、`git diff --check` 结果见 A-01 基线记录。
- **未关闭项：**route update `unclear` 澄清、计划/工具跨层调用方与真实 PC/DSH 验收仍未完成；个人 route `new/required` Workspace receipt snapshot 已由 B-01 接入并通过定向 PostgreSQL 回归。A01-3 保持进行中。未运行全仓测试或真实模型；未使用 API key、测试机或远端数据库。

### A-01 TaskService API 适配器集成复验（2026-11-25）

- Task clarification answer 增加结构化意图参数后，`cmd/portal` 首次编译发现 runtime-unavailable adapter 与测试 probe 签名未同步；修复后 `cd server && GOPROXY=off GOSUMDB=off go test ./cmd/portal -count=1` 通过（1.179 秒）。`gofmt -d` 与 `git diff --check` 均通过。

### A-01 共享状态与公共合同合并快照（2026-11-25）

- **交付切片：**A-01 落地 R19-A 直接 Task/batch 结构化意图、逐 item attempt 澄清及 API/OpenAPI/Store persistence；M02-14 `00244` 对现有 tool/MCP/child execution ledger 的持久绑定和 readiness adapter；R21 `00241` 逐消息 source/manifest/representation receipt、checkpoint applied proof、fenced source/page reader，并接入 Worker 的有界 reference 与 Runtime 校验/恢复；R20 outbox claim/lease、unknown、加密 reply-ready、失效和 published Store transitions。R20 source consumer、budgeted ModelGateway Worker、waiting source 和用户原会话发布仍未实现；M02-14 原子 admission/spawn caller、R19 schedule/Store defaults、真实 PC/DSH 验收仍待完成。
- **通过：**R19 app/API 定向组、R21 app/worker 定向组、R20/D-01 app/worker `TaskValidation|DefinitiveToolFailure` 组通过；Runtime R21 source-reference 定向 Node 组 4/4。loopback PostgreSQL 16.15 当前合并快照组合组 17 个顶层测试通过（54.519 秒），另有 R21 receipt atomic apply/replay/mismatch/splice 组 3 个测试通过（8.921 秒）。命令与隔离信息见 [A-01 基线记录](../muse_docs/muse_steps/五会话并发实施/A-01-基线记录-20261125.md)。
- **回归修复：**合并运行发现旧 delivery 行 nullable receipt 扫描错误、inline receipt 恢复 fence 未重绑、batch item `unclear` 被 Task 级 `file_delivery_intent=none` 校验拒绝，以及 plan event fixture 与新增 Detail 类型不匹配；均在本地修复后相关组通过。
- **未验收：**没有运行全仓 Go/Node 测试、PC GUI、iOS、真实 DSH/Provider、云端 Host、测试 Portal 或远端机器。测试 key/主机凭据未使用。局部源码和合成 fixture 结果不代表真实模型理解、全篇阅读覆盖或普通用户端到端交付。

<a id="d01-implementation-validation-20261125"></a>
### D-01 当前实现与验收记录（2026-11-25）

- **代码状态：**确定失败结果在 Broker 持久化和 checkpoint/ledger 重放前按同一表示脱敏；新增 R20 source facts 与验证 finding，失败、确认取消、选定的无卡片持久 waiting 以及晚到验证可消费；Portal 在 CloudDSH 启用时启动交付 Worker。Worker 用稳定 terminal-delivery ModelGateway call ID 结算预算、加密保存 `reply_ready`，对模型/预算不可用生成标记为系统事实的回退，ambiguous dispatch 留为 unknown 并禁止重派；原会话 assistant 消息与 published 状态原子提交。
- **App：**`cd server && go test ./internal/app -run 'TaskTerminalDeliveryModel|CompleteTaskTerminalDeliveryModel|RedactsDefinitiveShellFailure|PersistsSafeDefinitiveFailureReason|DefinitiveFailureIsRedactedAndReplayedExactly|TerminalRateLimitFailsTaskAndReplaysLedgerResult|StripsPlanMetadataBeforeHostDispatch|ReturnsInvalidRuntimeArgumentsIdempotently|ReconcilesPlanCallWithBusinessArgumentsStripped' -count=1 -timeout=8m` 通过（1.258s）。
- **Worker：**`cd server && go test ./internal/worker -run 'TaskTerminalDelivery|TaskValidation|DefinitiveToolFailure' -count=1 -timeout=8m` 通过（3.876s）。覆盖持久交付、同 Session 确定失败、unknown 不重派和终止型失败边界；固定模型 fixture 不代表真实模型语义。
- **PostgreSQL：**隔离 PostgreSQL 16.15 仅绑定 loopback，设置 `CH_TEST_DATABASE_URL` 后运行 `cd server && go test ./internal/store/postgres -run 'TaskTerminalDelivery|ModelUsageAdmin' -count=1 -timeout=8m`，通过（125.878s）；覆盖 waiting/source eligible 与原子写入、claim/lease、来源失效、unknown、reply-ready/published 恢复、ModelGateway 用量/预算与管理对账。临时容器已在测试后停止并清理。
- **Admin UI：**`cd web/portal && npm test -- --run src/routes/admin/AdminModelUsage.test.tsx` 通过（1 个文件、2 个测试）。
- **实际 PC 尝试：**`make pc` 完成 Portal/Workbench 构建并启动源码 Electron 客户端。客户端配置指向用户提供的测试服务；通过现有测试会话创建隔离旁聊，提交一条“只读检查不存在路径、禁止写入、未知时停止”的合成失败恢复请求。用户消息在客户端可见，但后续观察中没有 Agent 回复或进度；未再次发送，随后停止本次客户端进程。只读 SSH 检查发现测试机 `morde-portal` 服务和 CloudHost/Caddy/PostgreSQL 容器处于运行状态；本地改动未部署。没有使用普通用户 Web、没有上传文件、没有操作远端数据库或改口令。该次只证明源码 PC 的入口可启动并提交消息，不证明 Task/DSH/终态交付已完成。
- **结论与待办（共同摘要修复前的历史状态）：**`git diff --check` 通过。App/Worker/Store/Admin UI 局部回归完成；真实 PC/DSH 交付未通过验收。D01-5 H07 的 typed receipts 已绑定 plan revision、实际 operation/request、检查命令、来源和 Workspace view/manifest；review settled 后的 final Workspace reader 与 Store/Host fence 比较已实现，但 Runtime export 与 shell receipt 使用不同摘要域，生产 receipt 与 final proof 无法按当前摘要相等，因此尚未证明实际对账。实际 coverage 与声明是否一致、明确要求清单是否完整仍未证明，`requirement_set_verified` 不产生，H07 继续 pending；已有 M02-14 gate 不替代该证明。R09/R20 与 D-01 整体保持未关闭。
- **冲突期间独立复验：**P4 merge 初次出现时，`cloud_dsh_task_plan.go`、`task_validation_review.go` 等文件有未解决冲突标记；没有在冲突工作树上运行测试。为保留可复验的 D-01 结果，在临时 detached worktree `47c5da30` 上重跑 App 命令，通过（2.444s）；Worker 命令首次因新 worktree 缺少生成的 DSH compaction 构建产物未通过，执行 `npm run build:dsh-compaction` 后通过（1.196s）。该快照未重跑 PostgreSQL：环境未设置 `CH_TEST_DATABASE_URL`。
- **冲突收敛后共享工作树复验：**检查时 `MERGE_HEAD` 仍存在，但未解决路径为 0，且上述冲突标记已消失。当前共享工作树 App 定向组通过（1.353s），Worker 定向组通过（1.228s）；loopback PostgreSQL 16.15 的 `TaskTerminalDelivery|ModelUsageAdmin` 组通过（65.489s），测试使用随机端口的临时容器，结束后已清理。因为合并尚未提交，这些结果对应当前 pre-commit 工作树；合并完成后仍须重跑。

### D-01 授权失效后的验证投影复验（2026-11-25）

- **实现：**Task 详情/列表、EventChain 和首回执仅在 reviewed verdict 绑定到已结算的模型响应，且响应的 Task owner/initiator/project、当前 Agent instance/generation/session、授权版本与当前 Task/Agent 身份一致时读取。读取时同时核验用户状态、项目成员资格、token/安装状态和过期时间；读快照缺少绑定、身份错配或授权失效时隐藏旧 verdict。K2 列表保持批量查询，首回执仍锁定 review、Task 和结果事件以串行化验证事实。
- **授权语义：**回归在 PASS 后撤销 client installation，并验证 Task 详情、列表、首回执降为 `pending`、EventChain 删除旧 verification entry。仅撤销已受理 Task 的 client token 不会撤销该 Task 的现有授权合同，因此不把该操作作为撤权负例。失效 fixture 原来直接 seed 的 PASS/FAIL 没有 settled 执行模型响应，现被安全降为 pending；Artifact 内容 fixture 已绑定真实持久化的 settled response/CallID。
- **验证：**本机 loopback PostgreSQL 16.15 上，`CH_TEST_DATABASE_URL=<loopback PostgreSQL DSN> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run 'TaskValidation|ConversationResultReview' -count=1 -timeout=8m` 通过（62.769 秒）；主 agent 集成复验 `CH_TEST_DATABASE_URL=<loopback PostgreSQL DSN> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run 'TaskValidation|ConversationResultReview|TaskTerminalDeliveryOutbox|TaskResultReview' -count=1 -timeout=8m` 通过（94.252 秒）。专属授权投影、Artifact、回执锁与未绑定 verdict 降级测试通过；`go build ./internal/store/postgres`、`gofmt -d` 和 `git diff --check` 通过。测试不连接远端。
- **未验（共同摘要修复前的历史状态）：**没有真实 DSH/模型或实际 `morde-pc` 的授权撤销验证交付；D01-2 保持待验，D01-1/3 的实际 PC/DSH 验收仍未通过。D01-5 H07 的最终 Workspace manifest 已在本地 review 流程中独立读取，Store 有比较逻辑，但 shell receipt 与 Runtime export 摘要域不同，真实 check 与 proof 的等值对账未成立；要求集完整性事实也缺失，故 pending。

### B-01 route clarification 与计划准入门复验（2026-11-25）

- **R19-A route update：**迁移 `00247_conversation_route_file_delivery_clarifications.sql` 增加专用 `morde-route-file-delivery-intent` call ID 与 source message、目标 Task/revision、clarification version 持久绑定。`update/unclear` 先让原 Task 进入 pausing/paused；Store 只在精确版本答复 `none|required`、当前 Task/revision、授权和可用 Workspace snapshot 均校验后才交给 revision coordinator 应用修订。取消后迟到答复冲突，同键重放不重复应用。route App/API 定向测试与 `cd server && go test ./internal/store/postgres -run 'TestConversationRoute.*(FileDelivery|Unclear|Required)' -count=1` 通过（59.686 秒）。
- **结构化意图/客户端：**生产代码已删除 Objective 关键词分类，Postgres 新 Task 空意图默认为 `none`；个人 route receipt 绑定 owner-scoped ready Workspace revision/manifest digest。Portal `npm run typecheck` 及 Assistant 定向测试通过（6/6）；iOS `xcodebuild build-for-testing` 通过。iOS 模拟器 UI 测试未启动到认证后的澄清界面，不计 UI 验收。源码 `make pc` 构建并启动实际 Electron 客户端，通过 PC 登录测试 Portal、读取现有主会话；没有发送消息/创建 Task，且 Portal 后端版本未核实为本地代码，因此不计路由 E2E。
- **M02-14 已验证切片：**DSH tool schema 携带 `morde_plan_step_id`/`morde_plan_revision`；Host operation prepared→dispatched、MCP operation admission 和 child spawn 在各自写入派发/创建记录的同一 Postgres 事务内校验计划/Task revision、授权、步骤身份和依赖并写入 binding。`cd server && go test ./internal/app -run 'CloudDSHPlan|TaskPlan|MCP' -count=1 -timeout=8m` 通过；隔离 PostgreSQL Host/MCP 7 项、child 2 项通过；`go test ./internal/store/postgres -run '^TestTaskDomainProjectsBothTaskRevisions$' -count=1` 通过。期间修复 SQL task→domain 转换漏投影 `DesiredRevision`，并调整 child fixture，使重放冲突断言在依赖已满足后执行。
- **未完成范围：**Skill、任务附件、历史、Workspace/影响图、Hub、Goal/Schedule 等 direct-read 路径仍未统一做 plan-step admission 和成功结果摘要绑定；计划直接读取的中间 Store 草稿未接入 Broker、readiness settlement 或测试，不能作为实现证据。项目 Workspace route snapshot、真实 DSH plan execution、实际 PC 路由消息、iOS UI 验收与 R25 plan-revision evidence gate 仍待完成。未调用真实 DeepSeek API、未使用用户提供的 API key 或测试机 SSH/数据库凭据；未修改远端数据库、密码或部署代码。
- **工作区状态限制：**本轮收尾期间检测到未由本任务启动的 P4 merge，曾包含约 30 个 unmerged paths，冲突涉及 Broker/Store；没有 abort/reset 或覆盖其改动。随后 unmerged paths 与冲突标记消失，但 `MERGE_HEAD` 仍存在。当前已在该 pre-commit 共享工作树重跑 D-01 App/Worker/loopback PostgreSQL 定向组并通过；合并提交或后续改动后仍须重跑相关命令。

## A-01 共享路由、计划门与 source-proof 复验（2026-11-25）

- **App：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run 'SelectedMCP|CloudDSHBuiltinSearch|CloudDSHPlan|TestRuntimeToolExecutorVerifyRequiresRuntimeFileMatchAndPersistsIdempotentOperation|TestAgentFileWriteEvidenceRequiresSuccessfulMatchingCallOutputPair' -count=1 -timeout=8m` 通过（0.866 秒）。覆盖 MCP/plan 调用路径及 Host 内部文件核验证据来源配对。
- **PostgreSQL：**独立 PostgreSQL 16.15 临时实例 `morde-a01-final-pg` 仅绑定 loopback `127.0.0.1:56602`。`cd server && CH_TEST_DATABASE_URL=<loopback PostgreSQL DSN> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run 'TestPostgres(TaskPlanStep|TaskPlanInternalFileEvidenceRead|AgentChildPlanBinding|MCPPlanDispatch|TaskTerminalDeliveryOutboxRecordsOnlyEligibleUnknownWaits|TaskTerminalDeliveryOutboxRecordsFailureAndCancellation)|TestConversationRouteUpdateUnclearRequiresVersionedAnswerBeforeRevision' -count=1 -timeout=15m` 通过（100.072 秒）。包括内部文件 source-proof 与绑定来源核验、plan-step operation/MCP/child binding、终态 outbox 选定等待/失败/取消来源及 route update-unclear 版本化应答。临时实例在测试后停止并删除。
- **工作树检查：**`git diff --check` 通过。当前 Git index 仍显示其他会话的未合并路径；本次测试针对当前可编译工作树内容运行，不代表该共享 merge 已完成或已验证为可提交提交。
- **边界与状态：**source-proof 只复用成功 `file_write` 来源与已有 plan binding，不证明 H07 的 Task/plan revision、不可变 Workspace snapshot、适用检查及 coverage 身份。A01-3 仍因 H07 等共享合同/端到端验收未完成而保持进行中；A01-4 的 PC 验收部分完成；A01-6 的 R25/R26 尚未关闭。未运行全仓测试、实际 `morde-pc`、iOS、真实 DSH/Provider、云端 Host 或远端 Portal；没有使用用户提供的 API key、测试机凭据或远端数据库。

### A-01 部署 PC 与任务详情 schema 漂移复验（2026-11-25）

- 按用户授权，用源码 `make pc` 和独立 profile 登录部署 Portal，并在新旁聊发送一条只需文字确认的消息；登录成功且 PC 收到“收到”。客户端出现部分对话数据网络异常提示。`GET /api/tasks` 为 200，任务详情请求为 500，因此部署端审批/详情流程未验收；未触碰既有 Task/审批，也未重发任务。
- 只读服务日志给出 `column "this_cost_micros" does not exist`；服务报告迁移 00248 已应用，但实际 `task_pending_requests` 只有 `current_cost_micros`。本地新增 `00249_pending_request_cost_column_compatibility.sql`，保留现存列并补回兼容列。隔离 PostgreSQL 16.15 回归 `cd server && CH_TEST_DATABASE_URL='postgres://postgres@127.0.0.1:55439/postgres?sslmode=disable' GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^TestPendingRequestCostMigrationRepairsAppliedVersionSchemaDrift$' -count=1 -timeout=10m` 通过（约 3.7 秒），实际覆盖从 00248 模拟漂移、迁移修复、写入并读取 Task 详情。没有在远端应用迁移或改密码。
- **状态：**本地缺列修复已验证；部署端需后续部署迁移后重新验证。A01-3/A01-4/A01-6 仍未整体完成：任务详情/审批受阻，H07 的摘要域对账、语义覆盖与要求清单完整性仍未验证。E 的隔离合成审批 fixture 结果另见 A01-4 条目；不替代部署端验收。

- **App 路由授权合同结果（2026-11-25）：**首次 `cd server && go test ./internal/app -run 'ConversationRoute' -count=1 -timeout=8m` 失败于 `TestConversationRouteInitialAttemptIncludesJoinCandidates` 与 `TestConversationRouteGatewayJoinsFollowupToSameDeliverable`：fixture 仅设置 `SameExecutionScope=true`。B-01 补充同授权 fixture，并把生产 join 校验统一改为同时要求 `SameExecutionScope`、`SameAuthorization`，新增不同授权拒绝断言，没有降低授权条件。共享 `task_k2_projection.go` 曾出现的未使用变量编译错误现已不复现；`GOPROXY=off GOSUMDB=off go test ./internal/app -run 'ConversationRoute' -count=1 -timeout=8m` 通过（1.571 秒）。
- **Worker route failure 与 PC Assistant 失败恢复（2026-11-25）：**Worker 在分类 / 上下文失败时以 `FailConversationRoute` 保留来源身份并写 durable failure；定向用例 `TestConversationRouteClassificationFailuresPreserveSourceWithoutGuessingIntent`、`TestConversationRouteWorkerFailsLongArticleClassificationWithoutAskingForResubmission`、`TestConversationRouteWorkerFailsWithoutClarifyingWhenModelClassificationFails`、`TestConversationRouteInvalidOutputLogContainsMetadataOnly` 及完整 `go test ./internal/worker -count=1 -timeout=8m` 通过（96.140s）。E 增加 PC Assistant 独立失败状态和安全重试；`cd web/portal && npm test -- --run src/routes/Assistant.test.tsx` 通过 256/256，`npm run typecheck` 与 `npm run build:pc` 通过。实际 `make pc` 独立源码 profile 已启动，但系统 Screen Recording 权限阻止读取窗口；本机无 Portal/Guardian，未观察真实失败行或 retry POST，未发送业务消息。

### A-01 R25 用户消息来源服务端解析回归（2026-11-25）

- **实现：**DSH plan submission 可传精确用户消息 ID，或 `locator=current_task_input`；Store 只接受同 Task、owner、conversation 的已投递用户消息，自己读取正文并计算 SHA-256 后持久化规范 ID/digest。`current_task_input` 固定到该 Task 最早已投递的用户消息，后续追加消息不会改变来源身份。精确 ID 只能来自当前 Task 授权输入或工具实际返回的搜索结果；当前历史搜索被 Task 固定 `through_sequence` 限定，可能看不到 Task 开始后才接收的 follow-up，不能保证是后续消息 ID 的通用来源。模型不得推测 ID 或摘要；来源无法取得时须保留未验证状态。Postgres Store 的独立 resolver 只解析 user-message；project-file 由 App Broker 在已授权的不可变 Workspace snapshot 中按路径 / revision 解析，并通过已提交 artifact 校验后由服务端计算摘要。缺少不可变快照或原文不可验证时拒绝提交；旧 canonical project-file checkpoint replay 保持原回执。真实 DSH 对后续消息的身份选择仍待验。
- **通过：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/domain/task -count=1` 与完整 `go test ./internal/app -count=1` 通过（App 30.942 秒）。OpenAPI YAML 解析通过。loopback PostgreSQL 16.15 上来源解析、H07 replay 与 00249 schema-repair 三个回归通过；定向复跑命令见本记录后续审批 verifier 段。C-01 本轮另复跑 Task Plan 来源 App 用例 `GOPROXY=off GOSUMDB=off go test ./internal/app -run 'TaskPlan.*(Source|ProjectSource)' -count=1 -timeout=8m` 通过（0.614 秒）；`TestPostgresCloudDSHTaskPlanRequirementSourceResolution` 在一次性本机 loopback PostgreSQL 上通过（1.527 秒，临时集群已关闭清理），覆盖 `current_task_input` 稳定绑定、忽略模型伪造摘要、传入后续精确消息 ID、跨 Task 拒绝及 Store project-file 直调 fail-closed。此 PostgreSQL 用例把 follow-up ID 直接交给 resolver，不证明 DSH 能从固定历史搜索取回 Task 启动后消息的 ID。App Broker 的可验证 Workspace snapshot project-file 路径由上述 App 定向用例覆盖。真实 DSH 对后续消息来源的可用身份通路、来源选择及完整要求覆盖语义仍待验。
- **边界：**这些用例验证来源身份和摘要由服务端绑定、越权来源拒绝、消息追问后身份稳定，以及 H07 回放对缺项 fail-closed；不证明模型计划完整覆盖用户语义，也不证明 project-file 字节由 Store 独立读取。没有应用远端迁移或重启服务。

### A-01 审批 verifier 聚焦复验与实际 PC fixture 结果（2026-11-25）

- **本地代码与验证：**`conversation_browser_acceptance_test.go` 的拒绝/过期 outcome 可独立核对；拒绝、过期、撤权共用 Host、connector、Task result 账本均为零的断言；PC snapshot 单独核对，iOS 明确未覆盖。loopback PostgreSQL 16.15 上无需 Go overlay 运行 6 个 verifier 用例及 3 个相关 PostgreSQL 回归，9 个顶层用例全部通过（5.583 秒）：`CH_TEST_DATABASE_URL='postgres://postgres@127.0.0.1:55439/postgres?sslmode=disable' GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^(TestPostgresCloudDSHTaskPlanRequirementSourceResolution|TestPostgresTaskValidationPlanCheckReplayVerifiesReceiptAndSources|TestPendingRequestCostMigrationRepairsAppliedVersionSchemaDrift|TestBrowserActivitySelection|TestVerifyPCTaskSnapshot|TestBrowserActivityApprovalCoverage|TestBrowserActivityApprovalDecisionVerifyEndpointsRequireRecordedOutcomes|TestBrowserActivityOutcomeVerifyEndpoint|TestVerifyApprovalClientSnapshots)$' -count=1 -timeout=10m -v`。
- **实际 PC fixture：**长 fixture 中审批卡和按钮可见，但点击没有提交审批 POST；数据库保持 Task=`waiting_user/approval_required`、request=`pending`，fixture 15 分钟超时退出 1。另一个短 fixture 在登录页的服务版本检查失败，92.4 秒超时退出 1，没有发送账号信息。两个 fixture 的 GUI、profile、数据库容器均已释放；未触碰 E-02 窗口、用户 PC 进程或远端环境。
- **结论：**拒绝/过期/撤权的 UI POST、零副作用 outcome 和部署审批卡仍未验收。卡片可见或 verifier 单独通过不计为审批通过。


### A-01 H07 final Workspace proof 与来源解析复验（共同摘要修复前的记录，2026-11-25）

- **实现：**修复任务的 final Workspace reader 在独立 reviewer 返回 `task_validation_review_settled` 后，重新读取最新 Task/typed check projection，再按通过 check 的 Host generation/instance/control version、Workspace binding、输入修订、checkpoint 和 view 读取 Runtime manifest。reader 返回 proof 与释放句柄；worker 在 `CompleteTaskValidationReview` 返回后释放 Runtime publishing fence，使快照读取与 Store completion 之间没有可写窗口。Store 在事务中将 claim、当前 Task/Host fence 和每条 durable check receipt 与 proof 对账；缺失或 mismatch 保持 pending。**生产摘要兼容问题：**Runtime export 返回 `morde-sync` manifest 摘要，shell receipt 返回 `morde-task-workspace-manifest-v1` 摘要，两者字段和编码不同，真实 shell receipt 不可能与 reader proof 直接相等；当前比较测试使用相同合成摘要，只证明比较逻辑 fail-closed，未证明 Runtime→shell 端到端摘要兼容。proof 和 Host identity 为内部 completion 字段，不发送给 reviewer。
- **来源：**user-message 来源由 Store 从已投递的原始消息解析 ID、计算 SHA；`project_file` 来源由 App 在 Task 授权的不可变 Workspace revision 上读取 manifest 与真实 blocks，验证文件字节摘要后持久化 canonical receipt。模型提供的 SHA 被忽略；live source、越权或字节缺失 fail-closed。模型需从授权 Workspace 工具读取结果中取得 path/revision；用户不需提供内部 ID 或 SHA。
- **自动化验证：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -count=1 -timeout=8m` 通过（32.054 秒）；`go test ./internal/worker -count=1 -timeout=8m` 通过（75.685 秒）。包含 Runtime proof fence/释放、project-file source bytes verification 和 settled 后再完成的 worker 流程。
- **PostgreSQL：**独立 PostgreSQL 16.15 容器，仅绑定 loopback `127.0.0.1:55493`；`CH_TEST_DATABASE_URL='postgres://postgres@127.0.0.1:55493/morde_test?sslmode=disable' GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^(TestPostgresCloudDSHTaskPlanRequirementSourceResolution|TestPostgresTaskValidationPlanCheckReplayVerifiesReceiptAndSources|TestPendingRequestCostMigrationRepairsAppliedVersionSchemaDrift)$' -count=1 -v -timeout=10m` 通过，3/3（4.846 秒）。覆盖已投递消息来源 ID/SHA、typed receipt 与当前 DB Task/Host baseline 对账、00249 对 00248 列漂移的本地迁移修复；Postgres replay test 核对 final proof 与数据库 facts。容器在测试后停止并清理。
- **状态边界（该次复验的历史状态）：**Store 没有可信事实证明检查集合完整覆盖用户/项目所有明确要求，`requirement_set_verified` 仍 false；声明 coverage 也不等于测试实际覆盖。Runtime/shell 摘要域未统一，真实 typed receipt 与 final proof 尚不能对账。因此即使所有已声明 check passed，H07 仍 `pending`。App/Worker 当前工作树完整包回归通过；PostgreSQL 集成仅上述 3 项定向运行，未跑全套。没有在部署机应用 00249、部署代码、改远端数据库或密码。
- **A01 分项（该时点）：**A01-3/A01-6 仍未关闭，因为 H07 completeness/coverage 与 T57–T59 的真实 DSH/PC 语义验收未完成；A01-4 本轮未重叠 E 的 PC profile，既有实际审批 fixture 最新未发出 POST，部署端 Task detail 500 仍阻断审批读取。共同摘要接入和后续只读状态复核见本文末尾新增 A-01 记录。

### D-01/H07 要求完整性与来源 applied 状态复验（2026-11-25）

- **要求完整性：**App 回归将已验证来源、成功的定向检查和匹配的最终 Workspace proof 均设为通过，但在没有可信完整要求 inventory 时仍返回 pending。遗漏用户明确要求的全量检查、计划只声明定向检查时，也不能将全部要求判 PASS。对适用且来源已验证的失败检查仍返回 FAIL；相同失败若来源未验证则保持 pending。
- **App/Worker：**C digest 接入后的 `cd server && GOPROXY=off GOSUMDB=off go test ./internal/app ./internal/worker -run 'TaskValidation|DefinitiveToolFailure' -count=1 -timeout=8m` 通过（app 0.788 秒、worker 1.375 秒）。三项完整性与 FAIL/pending 语义组 `cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run 'TaskValidationPlanReplayKeepsOmittedRequiredCheckPending|TaskPlanSourceIdentityDoesNotProveOmittedFullSuiteCoverage|TaskValidationPlanReplayReportsVerifiedFailureWithIncompleteRequirements' -count=1 -timeout=8m` 通过（0.730 秒）。
- **PostgreSQL：**此前较宽的本机 loopback PostgreSQL 16.15 隔离组 `cd server && CH_TEST_DATABASE_URL=<loopback temporary database> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run 'TaskValidation|ConversationResultReview|TaskTerminalDeliveryOutbox|TaskResultReview' -count=1 -timeout=8m` 通过（68.260 秒）。C digest 接入后，来源回放与解析隔离组 `cd server && CH_TEST_DATABASE_URL=<loopback temporary database> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^(TestPostgresTaskValidationPlanCheckReplayVerifiesReceiptAndSources|TestPostgresCloudDSHTaskPlanRequirementSourceResolution)$' -count=1 -timeout=8m -v` 通过（2/2 顶层测试，5.225 秒）。其中 `TestPostgresTaskValidationPlanCheckReplayVerifiesReceiptAndSources` 验证仅 `delivery_status='applied'` 可验证用户消息来源；`pending` 与 `unknown` 保持来源未验证、要求集未验证及 H07 pending，恢复为 `applied` 后来源身份验证恢复。数据库枚举不包含 `failed`，未应用状态回归覆盖全部可持久化的 `pending` / `unknown` 状态；临时数据库已清理。
- **摘要域组件复验：**C 已统一 shell receipt 与 Runtime readback 的摘要域，均采用 `morde-task-workspace-snapshot-v1` / `WorkspaceSnapshotSHA256`。`cd runtime/morde-sync && go test . ./client ./cmd/morde-sync -count=1` 通过；`cd runtime/morde-runtime && GOPROXY=off GOSUMDB=off go test ./runtimefiles -run 'TaskWorkspace' -count=1 -timeout=8m` 通过（3.441 秒）；`cd runtime/morde-runtime && go test ./runtimeactions -run 'TaskWorkspace|Shell' -count=1 -timeout=8m` 通过（0.364 秒）。该结果验证组件摘要合同；真实 DSH Host→Portal 流程尚未运行，故不视为线上读取、shell 执行和最终 proof 已端到端对账。
- **合成来源身份回归（A Store）：**计划来源解析与 H07 replay 只接受已应用用户消息中 `source_kind IN ('task','conversation')`，保留真实初始 Task 输入和普通会话输入；同一 Task 下已应用的 `conversation_variant_input` 精确来源解析被拒绝，replay 保持 `RequirementSourceVerified=false` 且整体 pending（检查执行本身仍可如实保持 PASS）。对应 Go 文件已 `gofmt`，`git diff --check` 通过。隔离 PostgreSQL 16.15 临时库仅绑定 loopback，测试命令为 `cd server && CH_TEST_DATABASE_URL=<loopback temporary PostgreSQL DSN> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^(TestPostgresCloudDSHTaskPlanRequirementSourceResolution|TestPostgresTaskValidationPlanCheckReplayVerifiesReceiptAndSources)$' -count=1 -timeout=8m -v`；2/2 顶层用例通过（4.875 秒），临时容器已清理。
- **仍待验证：**H07 当前保持 pending，原因是没有可信的完整要求 inventory，生产中没有设置 `RequirementSetVerified`；已声明来源、检查或 coverage 不能替代完整要求集合及实际测试覆盖事实。R25 中经授权解析 Task 开始后 follow-up 消息 ID 的通用路径也仍未闭合。真实 DSH/模型与实际 `morde-pc` 失败恢复尚未验收；此前源码 PC 请求未观察到 Agent 回复，本机 Lima/DSH 服务不可用。本次验证仅在本地运行测试，没有使用 API key 或操作远端环境。
- **R25 当前 turn 来源身份路径（2026-11-25，本地验证）：**Gateway 从 DSH 原始请求最后一条直接 `role=user`、`source.kind=user` 的消息解析可信 message ID。`ModelRequest` 发给 Provider 前清除该 ID；可信身份只通过 `finish` 的 `replayState`、Runtime `tool_call` IPC 和 checkpoint recovery 传到 plan tool 的受信 metadata。App 忽略模型提交的 ID/hash；Store 按精确 ID 重查 Task、owner、conversation、`source_kind IN ('task','conversation')` 与 `delivery_status='applied'`，从数据库正文计算 SHA。缺失/无效 ID 和合成来源 fail closed；没有 metadata 的旧 tool call 保持兼容。App：`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^(TestTaskPlanCurrentTaskTurnInputUsesTrustedCallMetadata|TestTaskPlanCurrentTaskTurnInputRejectsMissingTrustedMessageID|TestTaskPlanSubmissionResolvesUserSourceBeforeValidationAndPersistence|TestParseDSHModelRequestUsesOnlyFinalDirectUserMessageIdentity|TestTaskModelGatewayCarriesTrustedTurnIdentityAcrossRecoveryOnlyAsToolMetadata)$' -count=1 -timeout=8m`；Worker：`cd server && GOPROXY=off GOSUMDB=off go test ./internal/worker -run '^(TestCloudDSHToolCallFrameAcceptsOnlyValidOptionalTaskTurnIdentity|TestWriteCloudDSHModelPersistsSourceOnlyAsReplayMetadata)$' -count=1 -timeout=8m`；domain：`cd server && GOPROXY=off GOSUMDB=off go test ./internal/domain/task -run '^(TestPlanSubmissionInputAllowsUnhashedRequirementLocators|TestPlanVerificationCheckValidation)$' -count=1`；Node：`cd runtime/morde-cloud-runtime && node --test --test-name-pattern='reconciles an interrupted tool call before resuming the dsh model' test/runtime.test.mjs`。这些是本地合同/恢复路径测试，不代表真实 DSH 或 PC 验收。完整 requirement inventory/coverage 仍无可信 writer，H07 保持 pending；PC/DSH 用户流程已确认暂不能恢复，仍未验收。`git diff --check` 通过。

### A-01 H07 共同快照摘要与 T57 恢复状态静态审计（2026-11-25）

- **本地实现：**Runtime morde-sync 提供版本化 morde-task-workspace-snapshot-v1 摘要；Workspace export 与 shell check receipt v2 使用同一摘要。manifest_sha256 / workspace_manifest_sha256_* 保留旧分页、块读取和 v1 回放兼容，新 v2 shell receipt 省略旧字段；旧持久快照在读取时可从保存的 manifest 重算共同摘要。扫描复用已授权打开的根目录；UID/GID 不进入内容摘要，但仍参与扫描期间的 race 检查。
- **本轮本地回归：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -count=1 -timeout=8m` 通过（34.829 秒，包含 generic recovery 文案/白名单字段回归）；同环境运行 `go test ./internal/worker -count=1 -timeout=8m` 通过（81.504 秒，包含 Worker→Broker 未分类恢复错误回归）。恢复分项也单独通过：`go test ./internal/app -run '^TestCloudDSHToolBrokerPausesUnresolvedRecoveryDurably$' -count=1` 与 `go test ./internal/worker -run '^TestCloudDSHRecoveredRuntimeErrorPausesSafelyThroughBroker$' -count=1`。 `cd runtime/morde-sync && GOPROXY=off GOSUMDB=off go test ./... -count=1 -timeout=8m` 全包通过（morde-sync 1.339 秒、client 16.270 秒、cmd 2.320 秒）。`cd runtime/morde-runtime && GOPROXY=off GOSUMDB=off go test ./runtimeactions ./runtimefiles -run 'TaskWorkspaceSnapshot|TaskWorkspaceManifestPageAndBlockExport|TaskWorkspaceManifestSnapshot|ShellTaskWorkspaceResult' -count=1 -timeout=8m` 通过（runtimeactions/runtimefiles 0.402 / 0.808 秒）。本轮本机 loopback PostgreSQL 16.15 临时容器测试后清理；来源解析、H07 回放与 00249 schema-repair 定向回归通过 3/3（总计 8.486 秒）；测试端口 55501。未在部署库应用迁移。
- **恢复状态静态审计：**原 T57 Task qfbwyq4f 已在 10:18:30 UTC 只读对账为 cancelled，模型调用、响应、streaming dispatch 和工具账本均为 0，未取得分析结果。E 的另一次安全重查创建独立 Task q06u34qw；只读账本为 waiting_user/dsh_recovery_unresolved，Task 模型调用和工具操作为 0，助手消息虽已 applied，PC 未显示结果。没有重发旧 Task。本地审计确认旧实现会将恢复态 runCloudDSH 通用错误送入 PauseRecovery；当前 HEAD 已固定写入 recovery_stage=cloud_dsh_run 与 recovery_reason=unclassified_recovery_error 两个 allowlist 字段，通用摘要不再断言 checkpoint reconciliation 失败，raw error 不落账。既有 q06 记录未包含这些字段，仍不能锁定其实际失败阶段。TaskWorker 在 Executor goroutine 未返回期间独立续租 Task；stall 检查对 Runtime activity unknown 不会自动取消。这能解释 qfb 曾出现 running/lease 更新而 Runtime 无 activity 的组合，不能确定远端根因。没有恢复、重试、重发或修改远端。
- **A01 分项状态：**A01-3/A01-6 仍未关闭：共同摘要组件合同已验证，但真实 DSH Host→Portal 检查与最终 snapshot 对账未运行，H07 的完整要求 inventory 和实际 coverage 语义仍无可信证据，T57/T58/T59 的真实结果交付未验。A01-4 仍未关闭：审批 fixture 最新实际点击没有产生 POST，部署端 Task detail 500 未在远端修复；本地 00249 回归通过但未部署。PC GUI profile 仍由 E 保留，本轮没有操作该窗口。

### A-01 R25 当前轮受信身份与 Gateway 序列化复验（2026-11-25）

- **身份传递：**服务端只从 DSH 请求中最后一条唯一、直接 `role=user` 且 `source.kind=user` 的消息解析 message ID；缺失、重复、无效或合成来源均留空且不回退。身份通过 `json:"-"` 内部字段和 `finish.replayState`、Runtime tool-call IPC、checkpoint 恢复传递到 plan tool；不会进入 provider 可见请求字段。App 丢弃模型提交的当前轮 ID/hash，Store 按 Task、owner、conversation、用户来源类别及 `applied` 状态重查并从数据库正文计算摘要。
- **复验：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^TestTaskModelGatewayCarriesTrustedTurnIdentityAcrossRecoveryOnlyAsToolMetadata$' -count=1 -timeout=8m` 通过（0.767 秒）。修复该测试把带 `OnTextDelta` callback 的整个 `ModelRequest` 传给 `json.Marshal` 导致的 unsupported function 类型错误后，为 callback 增加 `json:"-"` 并改为序列化完整 provider request；`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -count=1 -timeout=8m` 全包复验通过（31.392 秒）。完整 Worker 包回归此前通过（96.687 秒）；Runtime 套件 254/254 及 current-turn checkpoint 恢复定向用例由并行 C-01 记录为通过。最终 `git diff --check` 已通过。
- **验收边界：**以上本地组件、合同及恢复路径验证不证明真实 DSH 生产调用或 PC 端到端。非当前轮历史消息 ID 的同 Task/applied 核验不能独立证明该消息进入模型当轮上下文；H07 完整要求 inventory/实际 coverage 仍无可信证明，保持 pending。并行 C-01 随后报告 Runtime 镜像已传入隔离候选目录并推送到候选 registry；其最新状态称候选启动配置、Portal 服务和数据库均未改动、没有提交 PC 业务消息，且已停止后续远端动作。该传输超出本地修改范围；本主线程未再核查、清理或回滚远端。E-01 报告未压缩传输已中止，但当时仍计划改用压缩包；主线程已要求停止任何后续传输和部署，等待确认。

### A-01 H07 requirement-set completeness audit (2026-11-25)

- **审计结论：**当前没有可信的完整验证义务清单写入路径，生产 `RequirementSetVerified` 保持 false，H07 必须 fail-closed pending。此结论来自代码与现有业务流程只读审计；审计本身未改代码、未运行测试、未访问远端或操作 PC。
- **依据：**`server/internal/app/task_validation_verdict_facts.go` 将当前完整性事实固定为 false；`task_validation_plan_replay.go` 仅在此事实与独立 final Workspace proof 同时成立时允许 PASS。计划中的单项来源和 check 只校验模型已声明的项目，不构成穷尽义务清单，也没有 stable obligation ID 到 typed-check 的完整映射。服务端核实来源 ID/hash 只能证明已声明来源身份，不能证明没有遗漏要求。Clarification 是自由文本补充，未固定或确认 manifest，也未绑定 Task/plan revision/source digest；PendingRequest 专用于精确工具/操作审批，不应复用来确认验证范围。
- **最小后续实现条件：**服务端从授权用户消息或不可变项目版本解析完整义务并持久化不可变 manifest；逐项绑定 typed-check stable ID 并核验无遗漏/无孤儿；确认记录绑定 owner、Task/plan revision 与 manifest 摘要，相关来源或计划变化时失效。若采用结构化机器来源，也须能证明义务全集。模型与客户端不得猜测内部消息 ID/hash。该写入流程尚未实现。
- **候选环境进度（同日更新）：**按用户授权，C-01 将 Portal/Runtime 部署到独立候选服务 `morde-portal-c01-verify`，使用独立数据库 `morde_c01_verify`（schema 249）和 loopback 7180；健康检查返回 200。主站 7080 和主库 `cloudhost` 未改动。C-01 用独立源码 `make pc` profile 尝试长输入实测，但窗口控制无响应、未提交消息，随后退出并释放 profile。E-01 随后用另一独立源码 profile 登录候选端成功；只读 `pwd` 请求显示候选账号云端执行服务不可用，没有生成审批卡，Reviews 仍无待处理项；未点击允许/拒绝、未执行命令，也未由 ledger 确认 Task/operation 计数。E-01 已释放 profile。A01-4 的真实审批 POST 及 H07 的真实 DSH 对账仍未验收。

### A-01 T57 / q06 latest read-only snapshot correction (2026-11-25 12:31 UTC)

旧 Task `qfbwyq4f` 已取消，模型副作用与 Task/Host 操作计数为 0。另一个 Task `q06u34qw` 仍为 `waiting_user / dsh_recovery_unresolved`；最新账本有 1 条 settled `deepseek-flash` 调用，但没有持久化响应、流式派发或工具操作。较早“q06 执行期模型调用为 0”的记录属于先前快照，不能代表 12:31 状态。PC 未显示已应用助手消息内容；未重发、恢复或改任务状态。该计数不证明模型分析结果已交付，具体失败原因仍未知。

### A-01 T57 Task lease 与 CloudDSH recovery 源码审计（2026-11-25）

生产 TaskWorker 配置 lease 30 秒、poll 500 毫秒，续租间隔为 lease/3（10 秒）。Store 续租只改 lease 与 `updated_at`，不会递增 `event_seq`；过期 Task 重新认领时 lease version/event_seq 递增并写 `task.status`。当前 CloudDSH 恢复态将 `errCloudDSHConnectionInterrupted` 排除于 `PauseRecovery`；若该错误使 `ExecuteTask` 返回，Task 仍为 `running`，lease 到期后可再次认领，产生与约 30 秒事件/generation 节奏相符的模式。若执行器 goroutine 未返回，则 TaskWorker 仍会续租；`runAgentRequest` 在 Runtime frame 出错时会等待工具 goroutine 结果，但 T57 没有工具调用账本，不能据此归因。Guardian Runtime stop 会清空 `failure_reason`，所以 stopped/空原因也不能反推先前未发生错误。该只读源码路径审计不能识别 qfbwyq4f 的历史子错误；没有改代码、运行测试、操作 PC 或远端。D 需在 CloudDSH recovery 边界评估有界重试与安全 pause，A 不改 Store 通用 lease-reclaim 语义。完整行号与 TODO 状态见五会话并发实施/A-01 基线记录。

### A-01 Mermaid 与 H07 文档状态复核（2026-11-25）

- `ChatMarkdownContent.tsx` 当前已把 Mermaid 代码块交给 `ChatMermaid`；E-01 的实际 `morde-pc` 合成消息记录了图形与源码展开。最终流程设计和 AI 对话目标体验文档均保留该本地呈现事实，同时把真实 GitHub 版本/位置核对、真实 DSH 源码分析及 T57 交付列为待验；AI 体验文档也区分 R21 本地 receipt-backed 长文实现与真实 DSH/模型语义待验。并发总览中的文档同步待办据此完成。
- 修正 06-验证 TODO 的过期表述：Runtime export、shell receipt v2 与 final proof 的摘要域已统一为 `morde-task-workspace-snapshot-v1`，组件级 App/Worker/Runtime/定向 PostgreSQL 回归通过；真实 DSH Host→Portal proof、实际 coverage 与完整要求集合仍未验证，H07 继续 pending。
- 本轮仅同步本地文档；核对 Mermaid 相关当前表述与代码后，`rg -n -i "Runtime export 与 shell receipt 摘要域不兼容|没有 Mermaid 渲染" docs/muse_docs/muse_steps` 无命中，`git diff --check` 通过。没有运行代码测试或操作 PC/远端；上述历史 PC/组件回归不代表本轮产生了新的端到端证据。

### A-01 远端操作范围纠正（2026-11-25）

- 当前执行要求是仅在本地修改、不外发或上传文件；用户先前授权的远端范围是源码 `make pc` 连接指定测试站验收和只读查日志。E-02 的最新执行报告确认，在收到本范围纠正前，已通过 SCP 将一个 Host 恢复测试补丁暂存至测试主机 `/tmp`。这是文件传输，不是部署或验收；E 报告未替换 Portal 二进制、未重启服务或恢复 Host。另据 E 后续报告，E 按用户先前明确指示更新了管理员口令哈希一行，但 PC 登录仍失败；因此不再声称并发任务期间没有远端数据库变更。
- A 已要求停止所有后续远端命令、传输、部署、恢复、清理及远端核查。E 补录：已完成 SCP 返回码为 0，报告传输 74,941,304 字节；远端文件 SHA-256 未核实。文件仍留在远端 `/tmp`，主线程不再连接、校验或清理该文件，也不声称其完整性。
- A 本轮没有部署主站或应用 schema 迁移；E 上述口令哈希写入属于单独的账号处理，并未修复 schema drift。A01-3/4/6 的 H07 真实 DSH/PC 结果、审批 POST 和完整要求清单仍未验收。此纠正不把本地组件回归或候选健康检查视为通过。

### A-01 R25 授权历史搜索结果来源绑定（2026-11-25）

- **实现：**history search 仅给已授权、处于当前 Task 历史水位内的用户消息结果签发 `history_result_token`；assistant 结果没有该 token，签名密钥不可用时不产生 token。HMAC payload 绑定 service instance、Task/owner/initiator/project/conversation/session、Task revision、authorization version、conversation scope/digest/watermark、消息 ID/sequence 和正文 SHA，并使用专属 MAC domain。checkpoint replay 会重验 token 与当前 Task 上下文。Task Plan 新提交只接受 token locator；模型直接提交历史 raw `message_id` 或任意 hash 会被拒绝。App 验证 token 后将 canonical message ID 与签名摘要交给 Store；Store 重新读取已 applied 用户消息并重算摘要，App 比较重算值后持久化 canonical ID/SHA，临时 token 不进入持久计划。
- **定向回归：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^(TestCloudDSHCurrentHistorySearchReturnsStableSourceProofsForUserMatches|TestCloudDSHTaskPlanHistorySourceProof.*|TestTaskPlanHistorySearchResultRequiresSignedTokenAndStoreRehash|TestTaskPlanSubmissionRejectsRawHistoricalMessageID|TestTaskPlanCurrentTaskTurnInput.*)$' -count=1 -timeout=8m` 通过（0.764 秒）；覆盖用户/assistant 结果差异、签名与上下文绑定、篡改拒绝、历史水位、无签名密钥、checkpoint replay、Store 内容重读/摘要不匹配、拒绝 raw ID 及当前轮来源 metadata。
- **包级回归：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -count=1 -timeout=8m` 通过（28.956 秒，包含专属 MAC domain），`go test ./internal/domain/task -count=1 -timeout=8m` 通过（0.365 秒）。此前 B 的 App 计划/路由与 Domain Plan 定向组、Worker `ConversationRoute` 组也通过，记录在 B-01 TODO。
- **状态边界：**这些测试证明本地 token/source contract 和持久化前 Store rehash 路径，不证明生产 DSH/PC 真实模型能正确保留与提交 token。H07 的完整要求清单、实际 coverage、真实 DSH/PC 语义链路仍未验证；A01-3/A01-6 继续未完成。仅修改本地代码和文档，没有连接、部署或修改远端。

### A-01 项目 Workspace route 文件交付快照（2026-11-25）

- **实现：**Store `ApplyConversationRoute` 在 route `new/required` 与带已选 Workspace 快照的 `new/unclear` 中，于同一事务复核项目成员、active Workspace resource/version、共享 Host grant、Workspace owner/ready 状态、输入 revision 和 manifest digest。Task 插入路径重验 resource 并持久化 project resource version 与 Task grant fence。缺少 Workspace 选择仍 fail-closed，旧 Task 的 revision 更新流程保持原栅栏。
- **隔离 PostgreSQL：**使用本地 loopback PostgreSQL 16.15 临时库（端口 55497，容器在测试后停止），运行 `cd server && CH_TEST_DATABASE_URL=<loopback temporary PostgreSQL DSN> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^(TestConversationRouteProjectRequiredBindsAuthorizedWorkspaceInputSnapshot|TestConversationRouteProjectUnclearRetainsAuthorizedWorkspaceInputSnapshot|TestConversationRouteProjectWorkspaceFileDeliveryFailsClosed|TestConversationRouteNewTaskUsesStructuredFileDeliveryIntent|TestConversationRouteNewUnclearBindsWorkspaceForRequiredClarification)$' -count=1 -timeout=10m -v` 通过（14.840 秒，5 个顶层测试；包含 project valid/stale digest 两个子项、`unclear` snapshot retain、无 Workspace 选择拒绝和个人 route 回归）。
- **状态边界：**本地 Store/数据库事务合同已验证；项目 Workspace 选择入口在真实 PC/DSH 与端到端文件交付仍待验。该回归不证明云端 Host 可用，也不改变 A01-3/4/6 的端到端未完成状态。测试仅用本机隔离临时数据库，未连接或写入远端。

### A-01 当前共享快照定向复验（2026-11-25）

- Hub plan-step dispatch：App 定向组（Hub metadata、selector persistence、Task fence）通过（1.404 秒），App 全包通过（29.910 秒）；PostgreSQL 16.15 隔离实例 `127.0.0.1:55463` 上 `TestPostgresTaskPlanStepHubCommandDispatchBindsAtomicallyAndChecksDependencies` 通过（2.730 秒），Store 包 compile-only 检查通过（0.901 秒）。临时容器已停止。
- Task detail schema drift：PostgreSQL 16.15 隔离实例 `127.0.0.1:55464` 上 `TestPendingRequestCostMigrationRepairsAppliedVersionSchemaDrift` 通过（3.174 秒），覆盖 Goose 00248 后物理列缺失、00249 修复、PendingRequest Store 写读及 `GET /api/tasks/:id` / `GET /api/me/task-approvals` HTTP 序列化。临时容器已停止。
- 历史费用保留加强：将迁移前种入 `current_cost_micros=54321` 的历史审批记录，迁移后确认该值保留且新 `this_cost_micros` 仍为 NULL；同一测试继续覆盖新请求的 Store 与 HTTP GET 往返。隔离 PostgreSQL 16.15 `127.0.0.1:55465` 上重跑通过（2.771 秒）；容器已停止。首次运行因历史 fixture Task 抢先被 Claim 的测试准备顺序失败，修正为预先 claim 并拆分 owner 后通过。
- `gofmt -d server/internal/store/postgres/pending_request_cost_migration_integration_test.go` 与 `git diff --check` 均无输出。此轮 A 本地复验没有运行实际 PC/真实 DSH，也没有连接或修改远端；PC 审批 POST、部署迁移和真实 DSH dispatch 仍待验。

### A-01 共享工作树最终本地复验（2026-11-25）

- `cd server && GOPROXY=off GOSUMDB=off make test` 全服务端单测通过；App 包 29.142 秒。该命令未设置 `CH_TEST_DATABASE_URL`，因此 PostgreSQL 集成用例未由此命令执行；成本迁移历史值保留和 Hub 原子 dispatch 的隔离 PostgreSQL 回归见本记录上方 A-01 条目。
- `cd server && make generate` 通过，`sqlcgen` 无额外差异。`go vet ./internal/app ./internal/api`、`go test ./internal/store/postgres -run '^$' -count=1`、根目录 `git diff --check` 和已改 Go 文件 `gofmt -d` 通过；`golangci-lint --new-from-rev=HEAD` 为 0 issues。
- 全仓 `cd server && make lint` 报告 46 项共享工作树 lint 问题，包含 errcheck、errorlint、格式、ineffassign、staticcheck 和 unused；不全部归因于 A-01。修复本轮 A-owned Hub 测试裸 error 断言及 R26 detail De Morgan 告警后，改动行 lint 为 0；全仓 lint 仍失败。
- H07 `RequirementSetVerified` 仍无可信生产写入者，义务字段、完整映射和用户确认需 A/B/D/E 对齐。PC 审批 POST、真实 DSH/Host 检查和 R26 结论来源展示仍未验收，A01-3/4/6 保持未完成。A 本轮只改本地文件，没有部署、上传或修改远端环境；E 先前报告的 `/tmp` 暂存与单行口令哈希更新按上方远端范围说明保留；E 最近的只读审计另报告登录 401 且无 `auth.login_failed` 事件，无法区分密码校验与客户端安装重放拒绝，当前登录状态未确认。

### D-01 中断交付与 H07 要求映射复验（2026-11-26）

- **失败、等待与恢复交付：**终态模型请求从服务端 canonical failure/wait code 生成脱敏的中文解释，不向模型透出 `failure_code` 或 `waiting_reason`；Provider、预算、工具错误等 raw 文本不进入 assistant fallback。`unknown_outcome` 与 reconciliation 状态提示先核对任务记录，确认前不要重试可能产生副作用的操作。系统 fallback 和同 Session 失败恢复、unknown 不重放、reply-ready 恢复均有定向回归。
- **requirements→checks 实现：**Plan event 保存 candidate manifest；obligation 用 canonical ID，typed check 用 `RequirementIDs` 一对一映射，并须精确匹配 `kind`、`scope_mode`、coverage paths、selectors。来源 locator/内容摘要由服务端解析，模型提供的 ID/digest 不可信。A 的不可变确认记录绑定 owner/task、Task/Plan revision、plan event sequence、server-computed manifest digest、确认 principal、当前 task auth version、idempotency key 和时间；HTTP `If-Match` 使用强 quoted digest，body 不接收 digest。D replay reader 在同一事务复核当前 task authorization、manifest source、当前 plan event 和 A confirmation fact；每个 check fact 输出 `RequirementIDs`、声明 scope，并绑定其 operation receipt。
- **运行器边界：**Runtime shell receipt 没有 runner/version、已发现与执行测试 inventory、selector 或实际 `scope_mode`。Store 因而不设置 `actual_coverage_verified`。App evaluator 的正向分支测试只在 fixture 中模拟可信 coverage fact，用于验证门禁逻辑；它不是 Runtime receipt producer 的证据。Store 集成回归实际断言用户确认、来源、scope mapping、operation receipt 与 final Workspace proof 均有效时，coverage 仍 false、H07 仍 pending。成功命令、完整 mapping、用户确认和 final Workspace snapshot 均不足以单独生成 H07 PASS；无 runner scope 证据保持 pending。已核验的失败检查仍可 FAIL；来源/operation/final snapshot 未验证时保持 pending。
- **App / Worker：**在 `server/`，`GOPROXY=off GOSUMDB=off go test ./internal/app -run 'TaskTerminalDelivery|TaskValidationPlanReplay|TaskRequirementManifest|TaskPlanRequirementManifest|RuntimeControlStopTaskOperation' -count=1 -timeout=8m` 通过（1.741s）；`go test ./internal/worker -run 'TaskTerminalDelivery|TaskValidation|DefinitiveToolFailure|TaskStopWorker' -count=1 -timeout=8m` 通过（1.449s）；`go test ./internal/worker -run '^TestTaskValidationReviewPromptIncludesReplaySection$' -count=1 -timeout=8m` 通过（0.901s）。A 的 `go test ./internal/api -run '^TestConfirmTaskRequirementManifest' -count=1 -timeout=8m` 通过。
- **隔离 PostgreSQL：**首次未注入 `CH_TEST_DATABASE_URL` 的 Store 命令明确 skip。随后从本机专用 `morde-m09-verify-postgres` 容器构造仅指向 `127.0.0.1:55432` 的临时测试 DSN，只注入 Go 测试子进程；每个测试按 `newTemporaryStore` 建立并清理隔离数据库。命令 `GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run 'TestPostgresTask(ValidationPlanCheckReplayVerifiesReceiptAndSources|RequirementManifestConfirmation)' -count=1 -v -timeout=8m` 通过（3 个用例，11.731s），覆盖确认记录不可变/修订绑定/撤权 fail closed，以及通过完整用户确认和 exact operation/check mapping 后仍因 Runtime actual coverage 缺失而保持 pending。A 的 API/App/Store 相关定向编译与 API 回归通过，`npm run generate:api`、`gofmt` 和 `git diff --check` 通过。
- **未验收：**此前用户说明本地 Portal/DSH 暂时不能恢复，PC 确认 UI 尚未接入；本轮没有启动 PC、操作浏览器、连接远端或运行 DeepSeek。没有真实 DSH/PC 失败回复、用户 manifest 确认交互或 Runtime runner inventory 实测。D01-1/2/3/5 继续未勾选；本地协议回归不作为端到端验收。

### 2026-11-27 H07 replay 与源码 PC 续验

- **H07 合同：**当前要求用户显式确认可审阅 candidate manifest 的完整性（`RequirementsCompleteAttested`）。该事实可使 `RequirementSetVerified=true`，但不证明实际 runner 覆盖；没有有效 coverage receipt 时回放仍为 pending。仅当 coverage receipt 与当前 operation、Task/plan、Workspace 快照及 final proof 全部匹配时才可 PASS。
- **PostgreSQL 定向组：**本机 PostgreSQL 16.15 隔离库 `127.0.0.1:56202`，命令 `CH_TEST_DATABASE_URL=<loopback temporary database> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^(TestPostgresTaskRequirementManifestConfirmationIsImmutableAndRevisionBound|TestPostgresTaskRequirementManifestConfirmationAllowsCompletedAndFailsClosedAfterRevocation|TestPostgresTaskValidationPlanCheckReplayVerifiesReceiptAndSources)$' -count=1 -timeout=8m` 通过（5.505s）。此前修复 read-only repeatable-read snapshot 在读取确认投影时误发 `SELECT FOR SHARE`；读路径现在在同一数据库快照内以普通查询核对成员和凭据，写路径仍保留撤权串行化锁。回归确认用户完整性声明单独不足以 PASS，完整且匹配的 runner coverage + final Workspace proof 才能 PASS，篡改回执保持拒绝。
- **相邻验证：**Portal Assistant 定向回归 278/278 通过；`GOPROXY=off GOSUMDB=off go vet ./...`、`GOPROXY=off GOSUMDB=off make race`、Go 格式检查与 `git diff --check` 通过。`make race` 未设置 `CH_TEST_DATABASE_URL`，不覆盖条件 PostgreSQL 集成测试。完整 PostgreSQL `make it` 输出 `go test -timeout=45m ./...` 的所有有测试包均为 `ok`：PostgreSQL 1318.860s、Worker 358.586s，OpenSandbox 因 `CH_OSB_URL`/`CH_OSB_API_KEY` 未配置而跳过。外层 zsh 日志包装器在测试后尝试赋值保留变量 `status`，故包装命令返回 1 且未打印尾部；测试日志本身没有失败包并列出所有成功结果。固定版本 `make lint` 首次因 `GOPROXY=off` 禁止查询未缓存的 golangci-lint v2.15.0，正在使用项目规定的固定版本重试。
- **源码 PC：**使用独立 profile `/tmp/morde-goal-pc-20261127` 执行 `MORDE_TEST_USER_DATA=/tmp/morde-goal-pc-20261127 make pc`，Portal/Workbench/Electron 源码构建并启动。可见客户端提示暂时无法连接 Morde 云端；独立只读探测 `/healthz` 与 `/readyz` 均为 HTTP 200、TLS 校验通过。未在身份无法按 profile 唯一确认的窗口上点击重试/退出，未输入凭据、发送消息、创建 Task、改密码或改远端数据。只能记为构建/启动通过、PC 云端交互阻塞，不能记 PC 登录或 Harness E2E 通过。
- **当前边界：**没有调用真实模型/DeepSeek，也未完成 PC→DSH→runner→Store 活链路；H07、D01-5 与相关 PC/DSH 验收保持待验。隔离 PostgreSQL 只用于自动化；完整集成包实际结果已记录，包装器未捕获 `make it` 的原始退出码，依据所有测试包 `ok` 和无 `FAIL` 记录结果。

<a id="step-1-local-baseline-2026-11-26"></a>
## 步骤 1：本地开发基线（2026-11-26）

### 快照与合同

- 分支 release，HEAD `6ed46c1dba6c9349c239907b1253dc7d49e88ca1`。验证开始前工作区含 26 个 tracked 修改、3 个 untracked 路径；均保留。源代码工作区指纹按 SHA-256 计算：HEAD + NUL + `git diff --binary HEAD -- clients runtime server web` 字节；随后按路径排序，对每个 untracked 文件追加 NUL + 路径 + NUL + 文件内容。摘要为 `1d674730b57d860c0e50af6689da4e6bb864071ce648170d7423fcd5ef313c78`。
- 最新数据库迁移顺序 00249 → 00250 → 00251 → 00252 → 00253；隔离 PostgreSQL 16.15 的所选集成测试走完迁移初始化。机器本地 5432 有监听，本轮没有连接该实例；临时数据库只走 127.0.0.1:55467。
- H07 对外合同为 `POST /api/tasks/{id}/requirement-manifest/confirm`，须认证、强 `If-Match` 和 `Idempotency-Key`。此确认不证明义务集合完整或实际测试覆盖。代码回归拒绝把 targeted run 当要求的 full-suite；Store 在缺 runner inventory/实际 coverage 时保持 pending。

### 本轮自动化证据

- App：`GOPROXY=off GOSUMDB=off go test ./internal/app -run 'Test(EvaluateTaskValidationPlanReplay|TaskValidation|AgentCheckpoint|AgentMessageEmptySource|AgentMessageSourcePage)' -count=1 -timeout=8m` 通过（1.390s）。
- H07 门禁：`GOPROXY=off GOSUMDB=off go test ./internal/app -run '^(TestTaskPlanRequirementManifestRejectsTargetedCheckForFullSuite|TestEvaluateTaskValidationPlanReplayKeepsOmittedRequiredCheckPending)$' -count=1 -timeout=8m` 通过（1.453s）；这是定向保护用例，不是全量验证证据。
- API：`GOPROXY=off GOSUMDB=off go test ./internal/api -run '^TestConfirmTaskRequirementManifest' -count=1 -timeout=8m` 通过（0.823s）。
- PostgreSQL：在独立 PostgreSQL 16.15 容器执行 `CH_TEST_DATABASE_URL=<loopback 临时库> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^(TestPostgresTaskRequirementManifestConfirmationIsImmutableAndRevisionBound|TestPostgresTaskRequirementManifestConfirmationAllowsCompletedAndFailsClosedAfterRevocation|TestPostgresTaskValidationPlanCheckReplayVerifiesReceiptAndSources|TestPostgresTaskEventChainRejectsUnboundValidationReviewAndReceipt|TestPostgresAgentCheckpointFencingAndIdempotency|TestPostgresAgentMessageDeliveryReceiptAtomicApplyReplayAndPageRead|TestConversationRouteInitialAttachmentIsDeliveredOnceAfterStartupRetry|TestBeginHostRestoreFailedLostRequiresExactCASAndNoOutstandingLease|TestAdoptFailedHostRestoreAcceptsLostWithExactSandboxIdentity|TestIsTaskWorkspaceVerificationOperation)$' -count=1 -timeout=12m`，选定组通过（15.532s）。附件-only 场景验证 startup retry 后同一消息只应用一次；容器不挂载持久业务卷，测试后停止。
- Worker：`GOPROXY=off GOSUMDB=off go test ./internal/worker -run 'TaskValidation|CloudTaskArtifactCommitFailureRecoversWithoutRedispatch|CloudTaskSurvivesClientDisconnectAndPublishesItsPrivateWorkspaceView' -count=1 -timeout=12m` 通过（13.493s）。
- DSH Runtime：`npm test` 全量 255/255 通过（约 90s）。
- Portal：`npm test -- --maxWorkers=1`，71 个测试文件、947 项通过；`npm run typecheck` 通过。
- PC 源码：`npm test` 293 项通过；`npm run typecheck` 通过；`make -n pc` 指向源码 Electron 启动命令。本轮没有启动/操作实际 GUI，因此不计 PC 端到端通过。
- Linux Runtime：`GOOS=linux GOARCH=arm64 CGO_ENABLED=0 GOPROXY=off GOSUMDB=off go test -c ./runtimeactions` 交叉编译通过；容器内 9 项 Linux 定向测试通过。容器没有 delegated cgroup，完整 Linux 包测试中依赖该环境的测试不能得出 PASS。另修复 trusted Go stage 对内部解析输出截断未判失败的问题，新增回归覆盖内部缓冲截断与用户可见输出截断边界。

### 环境、范围与状态

- 机器本地 PostgreSQL 5432 监听；本轮隔离 PostgreSQL 使用独立 55467 端口，未连接或复用其他服务/会话的数据库。Portal 常用本地端口 7080/7180/8080/9090 未监听；本轮未启动 Portal、DSH、Guardian 或 Host 服务。UI 规范文件 `docs/design/ice-cream-blue/morde-icecream-blue-ui-spec.html` 缺失。
- 本轮没有运行全量服务端 `make test`、`make it`、`make race` 或全量 lint；没有运行真实模型、真实 DSH/Host 或实际 PC GUI。定向测试通过不构成全仓 PASS；H07 继续 pending。
- 没有改远端环境、连接远端或发送/上传文件。R00 基线已建立但整体未收尾，缺少的服务及全量验证边界仍需按后续步骤处理。

<a id="step-2-local-route-news-plan-2026-11-26"></a>
## 步骤 2：普通对话、新闻搜索、追问与计划（2026-11-26）

### 本地代码与定向验证

- 新闻搜索工具合同新增唯一分类 news。App 验证 Morde 参数；早期版曾映射为 SearXNG `categories=news`，后在二次复核中改为固定 `!mgn` 引擎查询以避免新闻引擎扇出。route model decision 持久化仍保留原始 Morde arguments；任务动态摘要会去掉内部 `!mgn` 标记。最新实现和测试见下方“步骤 2 搜索路由二次复验”。
- App 命令：GOPROXY=off GOSUMDB=off go test ./internal/app -run 'ConversationRoute|TaskPlan|BuiltinSearch|TaskToolInputSummary' -count=1 -timeout=8m（通过，1.301s）。
- Worker 命令：GOPROXY=off GOSUMDB=off go test ./internal/worker -run 'CloudDSHWorkerPlanToolDispatchAndPersistencePath|ConversationRoute|InternalTool' -count=1 -timeout=8m（通过，2.188s）。
- Connector 命令：GOPROXY=off GOSUMDB=off go test ./internal/mcpconnector -run 'BuiltinSearch' -count=1 -timeout=8m（通过，1.972s）。
- 本机 PostgreSQL 16.15 隔离环境的 11 项路由、追问、跨 Task 依赖、计划 replay 与 Hub command 依赖集成组通过（13.046s）。命令使用 CH_TEST_DATABASE_URL=<独立 loopback DSN> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^(TestConversationRouteStatusReadsTaskWithoutCreatingOrStopping|TestConversationRouteStatusWithoutExplicitReferencePersistsAuthorizedTarget|TestConversationRouteJoinWaitsOnOriginalRequestWithoutCreatingTask|TestConversationRouteJoinAppendsRequirementsToActiveTaskRevision|TestConversationRouteJoinRevalidatesAuthorizationSnapshotUnderLock|TestConcurrentConversationRouteJoinsReclassifyAndPreserveBothRevisions|TestConversationRouteJoinRejectsDifferentExecutionScope|TestConversationRouteJoinRejectsTargetFromDifferentConversation|TestConversationRouteTaskDependencyWaitsForAndReceivesExactResult|TestPostgresCloudDSHTaskPlanPersistsReplaysAndFencesRevisions|TestPostgresTaskPlanStepHubCommandDispatchBindsAtomicallyAndChecksDependencies)$' -count=1 -timeout=12m。首轮发现迁移 00251 重建 task_plan_step_execution_bindings_check 时遗漏 hub_operation；新迁移 00254_task_plan_hub_binding_constraint_repair.sql 恢复约束分支后，单项和完整 11 项重跑通过。该迁移未部署。只使用独立临时库，未连接已有本地业务数据库。

### 搜索工具链实证

- 固定版本 mcp-searxng 2.10.0 → CloudDSHToolBroker → 本地 SearXNG 2026.11.5+3e95f6cd2：实际执行近一周新闻查询并得到来源，再经 morde_web_read 读取该来源。命令：CH_TEST_BUILTIN_SEARCH_SCRIPT=/Users/zhongxuan_li/Desktop/morde/deploy/single/search/node_modules/mcp-searxng/dist/cli.js GOPROXY=off GOSUMDB=off go test ./internal/app -run '^TestBuiltinSearchIntegrationWithLocalSearxng$' -count=1 -v -timeout=3m。TestBuiltinSearchIntegrationWithLocalSearxng 通过（4.48s），同时检查工具操作持久化与安全回放。
- 返回文章来自 The Motley Fool，文章 URL 与页面 metadata 显示 2026-11-25 候选日期。页面将该日期标为 unverified；没有真实模型/DSH 做页面日期核对、新闻相关性判断及自然语言摘要，不能作为新闻体验已通过。
- 直接搜索引擎不稳定：Google News 有 access denied、Bing News 超时、Reuters 有 HTTP error；DuckDuckGo News 加 week 范围返回零结果，不加范围曾返回 2024 年旧条目。不得为了出结果静默去掉时间范围或编造新闻。
- 严格 TLS 检查未使用跳过验证选项：Google Search HTTP 200、Google News RSS 可读、Reuters 返回 401，均通过 TLS 验证；DuckDuckGo/Brave 在 TLS 握手前超时。当前证据不支持“CA 证书错误”结论，问题更符合网络出口或搜索引擎访问限制。保留证书校验。

### 体验验收结论与范围

- 普通回复、不创建 Task，及追问按授权候选、任务修订选择目标，有本地 App/Worker/PostgreSQL 证据；真实 PC + DSH 语义和消息账本结果未验证。
- Task plan 的 Brief、revision、执行依赖及 Hub dispatch 在本地集成组验证；真实 DSH checkpoint 恢复和 PC 复杂计划仍待验。追问现场 settled decision 的 Task ID/revision 也仍缺权威 PC 证据。
- 本机 Portal/DSH/Guardian 未运行；本步骤没有启动实际 PC、连接远端、修改远端或部署迁移。真实搜索源可读取但新闻日期与摘要质量未验证。步骤 2 保持部分完成；M02-15、M02-16、B02-0 均不勾选。

### 步骤 2 搜索路由二次复验（2026-11-26）

- **路由与错误路径：**`category=news` / 显式 `time_range` 的结构化 direct-tool 决定在解析时升级为 `new` Task；普通网页查询保留单步只读直达。新闻搜索的模型参数先通过 schema 与 Broker 校验，然后内部转换为固定 SearXNG `!mgn` 引擎 bang 查询，并原样保留时间范围。新闻任务动态显示“News search”，不泄露内部 bang。没有按自然语言关键词重写路由。
- **自动化：**App `ConversationRoute|TaskPlan|BuiltinSearch|TaskToolInputSummary` 定向组通过（1.375s）；Worker `CloudDSHWorkerPlanToolDispatchAndPersistencePath|ConversationRoute|InternalTool` 通过（2.099s）；`mcpconnector` `BuiltinSearch` 通过（0.750s）；`bash scripts/setup-builtin-search.test.sh` 通过全部模拟场景；`npm run test:morde-patches` 通过 10/10；`git diff --check` 无输出。
- **RSS 引擎离线回归：**新增 `scripts/test-builtin-search-engine.sh`，在固定 SearXNG 镜像中 `--network none` 执行 4 项 Python 单测，全部通过；覆盖时间范围映射、来源/日期解析、HTTP 链接拒绝和结果数上限。它验证本地解析代码，不证明外网来源服务可用。
- **受控真实搜索：**`TestBuiltinSearchIntegrationWithLocalSearxng` 经固定版 MCP 2.10.0、Broker、本机 SearXNG 2026.11.5+3e95f6cd2 搜索近一周新闻；曾有一次完整解析标题+发布方并读取直接发布方页面（5.48s），工具操作持久化并能从 checkpoint 回放。最新复跑新闻发现成功，但常规标题搜索返回 `upstream_tool_error`，`publisher_source_resolution` 子测试以 SKIP 明确待验。进一步通过同一本机 SearXNG 查到引擎失败信息：Google CSE 限流、DuckDuckGo CAPTCHA、Brave 异常退出、Wikidata access denied；普通精确标题查询另一轮曾仍返回 Google CSE 结果，故为间歇可用。另以默认严格 TLS 直接访问 Google News RSS 得到 3 条候选，但其聚合链接请求仍回到 `news.google.com`，不是发布方原文。RSS 日期候选与既有页面日期候选曾有冲突，且后者标记 unverified；不能将搜索发现或顶层测试通过当作真实新闻来源、时效或摘要已验。
- **TLS / 搜索限制：**通过本机默认严格 TLS 校验访问 Google News RSS；未设置跳过证书校验、代理降级或移除 `time_range`。其他第三方新闻引擎的访问仍有 timeout/HTTP error，不稳定性不归因于 CA 证书问题。
- **追加复验（2026-11-26）：**启动仅监听 `127.0.0.1:8189` 的本地固定版 SearXNG 后，`TestBuiltinSearchIntegrationWithLocalSearxng` 总体 8.050s 通过，但 `publisher_source_resolution` 子测试 SKIP；最新原因是精确标题二次搜索返回 `upstream_tool_error`。同一轮 SearXNG `/search` 诊断为 Google CSE `Suspended: too many requests`、DuckDuckGo `CAPTCHA`、Brave `unexpected crash`、Wikidata `Suspended: access denied`。通过同一搜索 API 的另一条 UNESCO 精确标题查询曾返回 20 个 Google CSE 结果，证明搜索是间歇可用；不能把跳过的子测试算 PASS。严格 TLS 的 Google News RSS 当日返回 3 个候选，但请求聚合 URL 后仍停在 `news.google.com`，未得到发布方页面。临时搜索容器在复验后停止。
- **结论：**本地新闻发现与 RSS 解析可工作；发布方来源解析目前不稳定，模型日期冲突处理、新闻相关性与用户级摘要尚无真实 DSH/Provider 验收。普通问答、Task 追问及计划数据/依赖有 App/Worker 与既有隔离 PostgreSQL 证据；PC/DSH 不可用，追问权威 Task/revision 和 checkpoint 恢复仍待验。步骤 2 保持部分完成，M02-15/16、B02-0 不勾选。

### 步骤 2 搜索来源与实际 PC 最终复验（2026-11-26）

- **来源查询修复：**增加受限 `lookup_purpose=publisher_verification`，Broker 将精确标题/发布方查找固定转为 Yahoo `!yh`，拒绝叠加新闻分类与时间范围；健康检查要求 `!mgn`、`!yh` 同时加载。任务动态展示原始查询语义，不泄漏 bang 引擎名。来源集成断言要求标题完整出现在搜索摘要和发布方页面正文、URL 不是 News 聚合链接，避免短标题、截断结果和栏目页误报 PASS。
- **最新受控真实链路：**固定 `mcp-searxng 2.10.0` → Morde `CloudDSHToolBroker` → 本地 SearXNG `2026.11.5+3e95f6cd2` 的 `TestBuiltinSearchIntegrationWithLocalSearxng` 通过（4.75s，`publisher_source_resolution` PASS）。`!mgn` 返回近一周 RSS 候选，`!yh` 找到 MIT News 直接文章，`morde_web_read` 实际读取正文；正文包含完整文章标题和 `November 20, 2026`，匹配 RSS 时间候选 `2026-11-20T20:00:00+00:00` 的 UTC 日期。操作账本记录和 checkpoint 安全回放也通过。RSS 时间仍只是候选；此链路不含真实 DSH/模型筛选新闻、判断时效和撰写摘要。
- **步骤 2 定向回归：**App `ConversationRoute|TaskPlan|BuiltinSearch|TaskToolInputSummary` 通过（1.226s）；Worker `CloudDSHWorkerPlanToolDispatchAndPersistencePath|ConversationRoute|InternalTool` 通过（1.975s）；MCP connector `BuiltinSearch` 通过（1.541s）；`scripts/setup-builtin-search.test.sh` 模拟场景全通过；补丁测试 10/10；无网络 SearXNG 引擎测试 4/4；`git diff --check` 通过。未运行服务端全量测试或 race，不宣称全量 PASS，H07 仍 pending。
- **实际 PC 边界：**用 `MORDE_TEST_USER_DATA=/tmp/morde-step2-pc-20261126 make pc` 启动源码 Electron；按完整 Electron bundle 路径绑定实际窗口，AX 页面地址为 `file:///Users/zhongxuan_li/Desktop/morde/clients/desktop/harness/desktop/resources/morde.html`，登录页的服务地址输入为空，证明未载入现有/远端服务配置。仅确认源码 PC 可启动并显示登录入口；本机 Portal 7080/7180 均无监听、DSH 未运行，故未输入凭据或发送对话。此前按 `morde-pc` 显示名误启动的打包版只显示登录页，未登录/发送，已退出且不计验收。由于缺少本地服务，普通问答用户体验、新闻真实模型回答、追问 Task/revision 关联和复杂计划恢复均未做 PC 端到端验收。源码 PC 及本轮启动的本机 SearXNG 均已停止。
- **结论：**新闻发现、受控发布方搜索和页面读取的本地代码链路已通过；搜索引擎仍有间歇限流/CAPTCHA/失败现象，保留严格 TLS 和 `time_range`。步骤 2 的普通对话真实交互、新闻模型综合、追问权威 Task/revision 与计划恢复仍待 PC + Portal/DSH 现场验证；M02-15、M02-16、B02-0 不勾选。没有下一步启动或部署。

<a id="step-2-continued-2026-11-26"></a>
### 步骤 2 继续复验（2026-11-26）

- **本地路由与计划回归：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run 'ConversationRoute|TaskPlan|BuiltinSearch|TaskToolInputSummary' -count=1 -timeout=8m` 通过（1.092s）；Worker `-run 'ConversationRouteWorker|ConversationRouteInternalToolExecutor|TaskPlan'` 通过（0.879s）；MCP connector `-run 'BuiltinSearch'` 通过（1.045s）。覆盖普通问答直回、新闻参数升级为 Task、授权请求关联、工具合同和 Task Plan 路径。
- **PostgreSQL 追问与依赖：**一次性 loopback PostgreSQL 16.15（55467）上 9 项定向用例通过（13.443s）：直接回复原子幂等、并发 join 保留修订、join 授权/执行范围复核、计划事件 replay 与 stale revision fence、operation 绑定和 PlanStep 依赖 readiness。测试完成后容器停止并自动删除；未使用现有业务数据库。
- **追问目标补验：**另一次性 loopback PostgreSQL 16.15（55468）追加运行 `TestConversationRouteStatusReadsTaskWithoutCreatingOrStopping`、`TestConversationRouteStatusWithoutExplicitReferencePersistsAuthorizedTarget`、`TestConversationRouteJoinWaitsOnOriginalRequestWithoutCreatingTask`，3/3 通过（包 5.551s）。覆盖状态追问的授权 Task 绑定且不创建/停止 Task，以及对原始未决请求的 join 幂等。容器测试后停止并删除；仍不证明真实模型在实际 PC 中选对相同目标。
- **新闻搜索与误报门禁：**`TestBuiltinSearchIntegrationWithLocalSearxng` 经固定 MCP 2.10.0、Morde Broker 和固定本地 SearXNG 实际运行。受控新闻发现 `!mgn`、标题/发布方候选查询 `!yh`、直接 HTTPS 页面 `morde_web_read`、账本持久化及 checkpoint 回放通过（测试 4.76s，package 6.201s）。本次候选页面是 ctrlai.com 上的直接文章页；结果标题在候选/正文匹配，RSS 候选时间 `2026-11-23T17:36:51+00:00` 的 `November 23, 2026` 文本也出现在页面正文。此证据只证明当前可达页面和日期文本匹配，不证明域名信誉、真实模型的新闻相关性/发布日期判断或用户级摘要正确。
- **测试防止 false PASS：**在 `server/internal/app/cloud_dsh_mcp_builtin_test.go` 将发布方无法解析从 `t.Skip` 改为失败，并要求页面正文含与 RSS 候选相同的可见日期文本；当前严格版真实集成再次通过。若配置真实搜索服务后来源或日期不可核验，测试会明确失败。另一次 loopback `latest AI news` JSON 查询返回 0 条，外网搜索可用性仍间歇变化，不能据一次样例宣称一般搜索稳定。
- **搜索配置与 TLS：**就绪模拟脚本全部通过；RSS 引擎 `--network none` 的 4 项测试通过；页面读取成功使用普通 HTTPS 默认校验。本轮没有关闭 TLS、移除用户时间范围或连接远端；本机 SearXNG 与 PostgreSQL 临时容器均已清理，8189/55467 无监听。
- **实际源码 PC 合成闭环（loopback only）：**以 `MORDE_TEST_USER_DATA=/tmp/morde-step2-pc-profile-20261126b make pc` 启动当前工作树 PC，并用一次性 PostgreSQL 16.15 夹具和 `MORDE_BROWSER_ACTIVITY_SCENARIOS=search` 操作真实客户端入口。PC 普通样本 `Morde browser acceptance: quick reply` 收到直接回复，fixture 的 conversation task list 保持 `task_ids=null`；随后固定搜索样本创建 Task `q706ire0`，PC 原对话显示其完成摘要，fixture `/__morde_fixture/verify/search` 返回 200，匹配原用户消息、唯一结果来源及 event sequence。命令为 `CH_TEST_DATABASE_URL='postgres://postgres@127.0.0.1:55468/morde_step2?sslmode=disable' MORDE_BROWSER_ACCEPTANCE=1 MORDE_BROWSER_ACTIVITY=1 MORDE_BROWSER_ACTIVITY_SCENARIOS=search MORDE_BROWSER_ACCEPTANCE_TIMEOUT=8m MORDE_BROWSER_ACCEPTANCE_LISTEN_ADDR=127.0.0.1:49380 go test ./internal/store/postgres -run '^TestConversationBrowserAcceptance$' -count=1 -v -timeout=10m`，退出 0（测试 169.38s，包 170.827s）。服务在线时页面无网络断连提示；夹具主动禁用 MCP 并使用 synthetic model/executor 与固定搜索结果，所以 UI 的“工具连接暂不可用”及 `r0 pending` 仅属夹具呈现，不能证明真实搜索/模型/验证状态。一次启用自动收尾的早期 run 在服务退出后出现网络提示，最终验证以保持服务在线的 run 为准。PostgreSQL 容器、fixture server 和源码 PC 均已停止。
- **未完成项：**当前工作区 Portal/DSH/Guardian 未运行。普通问答 UI 的本地直回与无 Task 已通过合成夹具，但真实模型直回仍待验；新闻发现虽有受控工具链证据，真实 DSH 的日期核验/筛选/自然语言总结仍待验；追问精确 Task/revision 与复杂计划的真实 DSH 执行/恢复仍需 Portal/DSH/真实模型证据。未运行服务端全量测试、race 或全量 lint，不宣称全量 PASS；H07 仍 pending。步骤 2 保持部分完成，M02-15、M02-16、B02-0 不勾选，未启动下一步。

### 步骤 2 当前轮复验补充（2026-11-26）

- **最新定向回归：**App 路由/计划/搜索组通过（1.291s），Worker 计划/路由/内部工具组通过（2.132s），MCP connector 搜索组通过（2.007s），搜索补丁测试 10/10、离线 RSS 引擎测试 4/4 通过。没有运行全量服务端测试、race 或 lint；不将定向通过扩写为全量 PASS。
- **隔离 PostgreSQL 路由/计划回归：**使用独立 loopback PostgreSQL 16.15 容器运行 16 项测试，通过（24.432s），覆盖普通回复幂等、任务创建/追问 join、授权复核、状态追问绑定、计划修订回放，以及 operation/MCP/子 Agent 依赖绑定。首次编译发现工作树已有的 H07 requirement-set 改动含两处 Go 短变量声明错误；只修正声明语法以恢复编译，没有改变校验行为。H07 专项测试未运行，其 PASS 门仍保持待验证。一次性容器已停止并移除。
- **网络与 TLS：**公开服务 `/healthz` 返回 HTTP 200，`curl` 默认 TLS 校验结果为 0；Google News RSS 返回 HTTP 200、TLS 校验结果为 0。后者只证明本机到 RSS 聚合服务的 HTTPS 通路可用，不代表 Morde 的搜索 Broker、发布方直链或新闻内容核验通过。本轮没有禁用 TLS、连远端执行命令或修改远端环境。
- **实际源码 PC：**用 `/tmp/morde-password-login-check` 隔离 profile 启动本地仓库 Electron 输出，界面停在登录表单，说明该 profile 没有可续用的登录态。本轮未再次输入凭据、未发送消息、未创建 Task；启动的 PC 进程已停止。本轮启动使用已存在的本地编译输出，不是一次新的 `make pc` 编译。本机 `127.0.0.1:7080/7180/8189` 均无监听；此前 `make pc` 的 Portal 类型检查被并发工作树中缺少 `personal_rule` 字段的测试夹具阻断，未修改那些共享文件。
- **结论：**本地可独立验证部分保持通过，严格 TLS 网络可达；真实模型新闻综合、普通问答、真实 PC 路由、追问权威 Task/revision 和计划恢复仍没有可复验的登录/Portal/DSH 现场证据。步骤 2 仍部分完成，M02-15、M02-16、B02-0 不勾选，不启动步骤 3。

<a id="step-3-dsh-task-recovery-2026-11-26"></a>
## 步骤 3：DSH Task 执行与恢复收口（2026-11-26）

### 本地恢复与交付验证

- **App 恢复/限流/终态：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^(TestTaskTerminalDelivery.*|TestCompleteTaskTerminalDeliveryModelReportsSafeAndUnknownOutcomes|TestTaskModelGatewayWaitsForTypedConcurrencyReservation|TestTaskModelGatewayStopsWaitingWhenCancelled|TestTaskModelGatewayClassifiesOnlyUnambiguousEmptyAndTruncatedResponses|TestTaskModelGatewaySettlementFailurePreservesUsageAndDoesNotRedispatch|TestModelGatewayRejectsBeforeProviderAndRecordsUnknownOnCancellation|TestModelGatewayDoesNotReleaseToolsWhenUsageIsUnknownOrExceedsReservation|TestCloudDSHMCPTerminalRateLimitFailsTaskAndReplaysLedgerResult)$' -count=1 -timeout=8m` 通过（0.888s）。
- **Worker/checkpoint：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/worker -run '^(TestCloudDSHExecutorLetsSameAgentRecoverFromDefinitiveReadFailure|TestCloudDSHExecutorKeepsUnknownReadOutcomeDistinctFromDefinitiveFailure|TestCloudDSHExecutorStopsAfterDurableTerminalToolAttempt|TestCloudDSHExecutorKeepsRawToolErrorUnknownWithoutRetry|TestCloudDSHExecutorRecoversCompletedCheckpointWithoutReplayingModel|TestCloudDSHExecutorRecoversCompletedCheckpointWithPendingMessage|TestCloudDSHExecutorRecoversCheckpointAfterRuntimeCrashBeforeAck|TestTaskTerminalDeliveryWorker.*|TestCloudTaskMCPConnectorSurvivesNodeRestartWithoutRedispatch|TestCloudTaskMCPUnknownOperationSurvivesNodeAndTaskWorkerRestart)$' -count=1 -v -timeout=12m` passed the non-PostgreSQL portion (6.805s); two DB-dependent process tests were skipped without a DSN and then rerun below.
- **Actual Node DSH Runtime process + Worker + PostgreSQL:** with an isolated loopback PostgreSQL DSN, `cd server && CH_TEST_DATABASE_URL='<isolated loopback DSN>' GOPROXY=off GOSUMDB=off go test ./internal/worker -run '^(TestCloudTaskMCPConnectorSurvivesNodeRestartWithoutRedispatch|TestCloudTaskMCPUnknownOperationSurvivesNodeAndTaskWorkerRestart)$' -count=1 -v -timeout=8m` passed 2/2 (8.938s). The completed MCP operation was not dispatched twice after Node restart. The unknown MCP result remained `waiting_user / mcp_result_unknown` after Node and TaskWorker restart, with no repeated model/provider operation and budget retained. The Node DSH Runtime was the locked project runtime; model and MCP provider were local synthetic adapters.
- **PostgreSQL terminal facts and replay:** `cd server && CH_TEST_DATABASE_URL='<isolated loopback DSN>' GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^(TestPostgresTaskTerminalDelivery.*|TestPostgresTaskValidationLateConclusionOutboxIsTransactional|TestPostgresTaskValidationPlanCheckReplayVerifiesReceiptAndSources)$' -count=1 -timeout=12m` passed (60.031s).
- **Original-conversation publication / idempotency:** `cd server && CH_TEST_DATABASE_URL='<isolated loopback DSN>' GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^(TestPostgresTaskTerminalDeliveryMessageAndPublishedMarkerAreAtomicAndIdempotent|TestPostgresTaskTerminalDeliveryOutboxRecordsOnlyEligibleUnknownWaits|TestPostgresTaskTerminalDeliveryClaimReclaimsExpiredLeaseWithNewGeneration)$' -count=1 -v -timeout=8m` passed 3/3 (30.416s). The assistant message and published marker committed atomically and replay stayed idempotent; unknown sources were eligible only under the explicit contract; an expired lease was reclaimed under a new generation.
- **Merge/join:** `cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^(TestConversationRouteJoinRequiresAuthorizedSameScopeCandidate|TestConversationRouteGatewayJoinsFollowupToSameDeliverable)$' -count=1 -v -timeout=8m` passed 2/2 (0.503s). With isolated loopback PostgreSQL, `cd server && CH_TEST_DATABASE_URL='<isolated loopback DSN>' GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^(TestConversationRouteJoinWaitsOnOriginalRequestWithoutCreatingTask|TestConversationRouteJoinAppendsRequirementsToActiveTaskRevision|TestConversationRouteJoinRevalidatesAuthorizationSnapshotUnderLock|TestConcurrentConversationRouteJoinsReclassifyAndPreserveBothRevisions|TestConversationRouteJoinRejectsDifferentExecutionScope|TestConversationRouteJoinRejectsTargetFromDifferentConversation)$' -count=1 -v -timeout=12m` passed 6/6 (9.437s). Follow-up joins retained the original Task and concurrent revisions; cross-scope/conversation joins were rejected. A merge is not classified as an execution failure.
- **Runtime suite:** `cd runtime/morde-cloud-runtime && npm test` passed 255/255, 0 failed, 0 skipped (93.525s).

### 真实体验边界与 TODO 状态

本步骤确认了本地同一 Agent 失败 handoff、checkpoint/runtime 重启、PostgreSQL durable facts、原会话原子发布与重复事件防重放路径；未复现需要修复的本地生产代码缺陷，因此本轮没有修改生产代码。Node DSH Runtime 子进程确实运行，但模型/MCP adapter 是本地合成实现，不能据此宣称真实 DeepSeek 语义通过。当前本机 Portal/Guardian 和 `morde-pc` 不可用，本轮未实际创建真实模型 Task 或在 PC 界面检查原对话；真实 Provider/DSH 语义、生产服务重启装配、PC 交付与跨窗口恢复保持待验。主 TODO 的 R08/R10/R20、T47/T48，以及 C01-2/3、D01-1/2/3、D02-1/2/4 均保持部分完成/未勾选；D01-5 H07 仍 pending。

验证使用单独 loopback PostgreSQL 容器 `morde-step3-verify-20261126`（127.0.0.1:55471），测试后已停止并删除；未使用机器现有数据库、远端服务或外部模型/API。

<a id="step-4-long-context-memory-2026-11-26"></a>
## 步骤 4：长输入、长会话与记忆（2026-11-26）

### 长消息身份、分页、上下文压缩与恢复

- App 8 KiB 输入边界：`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^TestConversationReceiptAcceptsMessagesAroundEightKiBBytesAndRunes$' -count=1 -timeout=3m` 通过（0.495s）。该用例区分 UTF-8 字节和 rune。
- Worker 旧全文帧边界：`cd server && GOPROXY=off GOSUMDB=off go test ./internal/worker -run '^(TestCloudDSHInitialMessageAt128KiBReachesModelIntact|TestCloudDSHInitialMessageOneByteOver128KiBIsRejectedBeforeModelOrToolCall)$' -count=1 -timeout=3m` 通过（1.316s）。128 KiB+1 被拒只描述旧帧边界；当前 receipt-backed 引用路径在下述测试覆盖。
- Worker 长消息引用与恢复：`cd server && GOPROXY=off GOSUMDB=off go test ./internal/worker -run '^(TestCloudDSHInitialMessageAboveInlineLimitUsesSourceReference|TestCloudDSHLongTaskObjectiveWithoutMessageReceiptFailsClosed|TestCloudDSHLongPendingDeliveryUsesFencedReferenceAndDeduplicates|TestCloudDSHLongSupersedingDeliveryRetainsReferenceFence|TestCloudDSHRevisionBatchOverflowDeliversContiguousPrefixThenRemainder|TestCloudDSHRevisionBatchCarriesOneMiBSourceReferenceInOrder|TestCloudDSHLongInitialAndRevisionReferencesResumeInOrderWithoutDuplicateDelivery|TestConversationSummaryDSHMainAndSideChatsContinueAfterLongHistoryRestart)$' -count=1 -timeout=10m` 通过（8 项，4.520s）；首条覆盖 128 KiB+1、1 MiB 和 1 MiB+1，followup、steer、revision batch 覆盖 1 MiB+1；恢复后 message ID、source digest、mode 和顺序一致，已确认输入未重复交付。
- Store + Broker 分页：使用一次性 PostgreSQL 16.15 loopback 容器 `morde-step4-verify-20261126`（55473），命令 `CH_TEST_DATABASE_URL='<isolated loopback DSN>' GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^(TestPostgresAgentMessageDeliveryReceiptsAndBoundedSourcePages|TestConversationRoutePersistsAndRevalidatesLongMessagePageManifest|TestConversationRoute200KiBMessageCreatesBoundedSourceReference|TestReadCurrentConversationMessageChunkReconstructs200KiBSource)$' -count=1 -timeout=10m` 通过（4 项，8.466s）。其中 1 MiB+1 中文原文通过持久 receipt 和公开 `CloudDSHToolBroker.Execute` 逐页重建，校验 rune offset、每片及全文 SHA-256、首/中/尾锚点和 stale generation 拒绝；另覆盖 1 MiB route manifest 与 200 KiB 断点读。
- App 历史/分页/授权：`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^(TestCloudDSHCurrentMessageReaderReconstructsOneMiBWithCanonicalPages|TestCloudDSHCurrentMessageSearchFindsOneMiBAnchorsWithinBoundedOutput|TestCloudDSHCurrentMessageReaderBoundsEscapedPageOutput|TestCloudDSHCurrentMessageSearchCitesCrossPageExcerptAndReplaysCheckpoint|TestCloudDSHCurrentMessageReaderRejectsCorruptPageBeforeReturningIt|TestCloudDSHCurrentConversationHistorySearchStopsWhenAuthorizationChangesBetweenPages|TestCloudDSHDeletedPersonalMemoryIsFilteredFromHistorySearchAndSummary|TestCloudDSHPersonalHistoryCheckpointRecoveryRechecksConsent|TestCloudDSHPersonalHistoryCheckpointRecoveryRejectsChangedPersonalData|TestCloudDSHConversationHistorySearchDefaultsOnButHonorsOptOutAndOwnerScope|TestCloudDSHConversationHistorySearchReturnsSourcesAndContinuesWithBoundCursor|TestCloudDSHRecentHistorySummaryRechecksConsentBeforeCommit)$' -count=1 -timeout=10m` 通过（1.739s）。分页读取可重建全文；搜索只返回受限片段并保留来源，不代表片段已覆盖全文。
- DSH Runtime：`cd runtime/morde-cloud-runtime && npm test` 通过 255/255（92.378s）；长当前消息超过 8K TokenMeter 估算、长历史压缩后保留早期要求、checkpoint 重启恢复与重复消息保护均在此全套中。定向 `node --test --test-concurrency=1 --test-name-pattern='current message above 8K|long task conversation survives repeated pressure compaction' test/hermes-compaction-runtime.test.mjs` 通过 2/2（0.826s）。模型为受控测试 adapter。
- 8 MiB 上限：`cd web/portal && npm test -- --run src/app/message-upload.test.ts` 通过 4/4（0.907s）。源码 Assistant 在提交前拦截超限输入并提示，同时保留输入框内容；未做本轮实际 PC 输入框 UI 操作。

### 记忆、更正、撤权与遗忘

- 一次性 PostgreSQL 16.15 loopback 容器上执行个人记忆 history、mutation、候选规则、撤权并发、来源校验、forget suppression、摘要和 checkpoint 子组（`TestPostgresAgentMessageDeliveryReceipt.*`、`TestPostgresPersonalMemoryHistory.*`、`TestPostgresCloudDSHPersonalMutation.*`、`TestPostgresDeletedPersonalMemorySuppressesMatchingAIHistoryOnlyAndCannotRollBack`、`TestPersonalHistorySuppressionRollbackGuard`、`TestPostgresCloudDSHMemoryWriteCannotRaceConsentWithdrawal`、`TestPostgresPersonalRuleCandidateRequiresCurrentSourceAndExplicitActivation`、`TestPostgresCloudDSHPersonalHistoryReadCommitFencesConsent`、`TestTaskConversationSummaryFailsClosedWhenSourcesOrMemoryChange` 等），整组通过（34.147s）。覆盖 owner/revision-bound cursor、修订后继关系、CAS/幂等、explicit activate、来源变化失效、删除正文清理/历史 suppression、授权撤回和 in-flight 工具前重验。
- 首次该组的 in-flight summary 子测试失败，定位为 fixture 没有创建已启用的 `builtin_memory` setting：Task 按正确的隐私门禁进入 `cancelling`。C-owned 测试补上 setting mutation 后，同一完整组通过；不是生产代码 bug。
- PC 记忆 UI 验收 `TestPersonalMemoryPCBrowserAcceptance` 使用本地一次性数据库和 loopback API 启动独立 `make pc` profile；可访问性树只暴露未命名控件，用户无法操作窗口，测试停在登录页并以 SIGTERM 中止（exit 143），没有提交消息或记忆修改。隔离 Electron 与临时 profile 已清理；此次不记 PC 通过。真实 DSH/DeepSeek 规则语义及 PC 跨端数据隔离/遗忘仍待验。

### 状态与范围

- 长输入/上下文本地链路和记忆授权存储回归通过；C01-2/3、M10-03/06、M08-01–04、T39–T41、T49/T50 仍未关闭，因为真实 PC+当前 DSH+真实模型语义和跨端验收未完成。
- 本轮未把会话中提供的真实模型 API 密钥注入本地进程，也没有调用外部 Provider；未访问远端、未向远端传文件、未改远端服务或数据库。一次性 PostgreSQL 容器仅绑定 127.0.0.1，现已停止并自动删除。

<a id="step-8-controlled-skills-memory-evaluation-2026-11-26"></a>
## 步骤 8：受控 Skill、记忆例行规则、评测与工作图（2026-11-26）

### 本地实现与定向回归

- App：`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^(TestCloudDSHScheduledPersonalContextUsesExactRunAndHonorsMemoryOptOut|TestCloudDSHInitialContextLoadsAuthorizedProfileMemoryAndGoals)$' -count=1 -timeout=8m` 通过。前者包含当前 active 规则样本并验证 Scheduled Task 不会把个人规则带入例行上下文；后者验证记忆授权关闭后也不会泄漏由已授权记忆派生的规则。
- 评测与领域合同：`cd server && GOPROXY=off GOSUMDB=off go test ./internal/evaluation ./internal/domain/personal -count=1 -timeout=8m` 通过。评测包已有 suite/run 完整性、盲评独立性/仲裁、provenance 和 `not_recorded` 统计测试；领域包校验个人对象类型、ID 与正文。
- **受控 Skill UI 与服务端合同：**Personal Data 页面提供个人工作流候选创建、格式校验、明确启用和撤销；Portal `npm test -- --run src/routes/PersonalData.test.tsx` 通过 33/33，`npm run typecheck` 通过。UI 仍只有组件/API mock 证据。服务端新增 `skill_candidate` 严格 body/ID 校验、候选→validated→active 状态栅栏、active 内容锁定、显式删除撤销和每用户数量上限；Agent 个人上下文列 owner 当前 active Skill 的名称/描述，不内联正文，既有 `nanomuse_skill_read` Broker 按当前 owner 获取 active revision。Task event 保存 personal revision、来源和摘要；PostgreSQL 在提交读取事件时以对象→版本行锁再次确认 active、revision 与内容摘要，避免撤销/改版竞态。
- 定向回归通过：`go test ./internal/domain/personal -count=1 -timeout=3m`；App `TestCloudDSHInitialContextLoadsAuthorizedProfileMemoryAndGoals`、`TestCloudDSHToolBrokerReadsOnlyAnActiveAuthorizedPersonalSkill`、`TestCloudDSHToolBrokerReadsFixedNanoMuseSkillAndReplaysWithoutRecharging`；PostgreSQL `TestPostgresPersonalRuleCandidateRequiresCurrentSourceAndExplicitActivation`、`TestPostgresPersonalSkillCandidateRequiresValidationBeforeActivation`、`TestPostgresCloudDSHSkillReadIsIdempotentAndFenced`、`TestPostgresCloudDSHPersonalSkillReadRequiresCurrentActiveRevision`。App 三项、PostgreSQL 四项均通过；所有数据库使用独立临时测试实例。
- **最新一次性 PostgreSQL 复验：**以本机 PostgreSQL 16.15 loopback 实例逐项建库/迁移并清理，设置 `CH_TEST_DATABASE_URL` 后运行 rule source/explicit activation、Skill candidate validation、32 项上限、Broker 幂等/Task fence、个人 Skill 当前 active revision 五个用例，5/5 通过（6.104s）。首轮暴露 `TestPostgresCloudDSHPersonalSkillReadRequiresCurrentActiveRevision` 重复创建同一 session token 的测试夹具错误；已改为复用该 helper 已创建的 token，产品代码未改，复跑通过。新增上限用例确认第 33 个未删除候选返回 quota exceeded；状态测试还拒绝 validated 后改正文再启用。
- **R18 本地 A04 补验：**`TestCloudDSHConcurrentOwnersKeepOutputMessagesAndEventsIsolated` 在一次性 loopback PostgreSQL 上同时运行两个账号的合成 DSH Task，验证 Runtime/输出消息/事件不串户；`go test -race` 对该用例重复 3 次通过（12.005s）。App 的 `TestCloudDSHCurrentMessageSearchFindsOneMiBAnchorsWithinBoundedOutput`、Worker 的 1 MiB 初始消息引用与 Checkpoint 往返用例也通过。此为小规模本地隔离与 race 证据，不是负载容量测试。
- 一次性 PostgreSQL 16.15（127.0.0.1:55478）：`go test ./internal/store/postgres -run '^(TestPostgresPersonalRuleCandidateRequiresCurrentSourceAndExplicitActivation|TestPostgresCloudDSHSkillReadIsIdempotentAndFenced)$' -count=1 -timeout=8m` 通过 2/2（2.932s），覆盖规则候选的来源 revision/明确启用，以及固定 Skill read 的 Task/session/fingerprint 幂等栅栏。测试环境与账号隔离；测试后容器已自动清理。
- 全仓隔离 `CH_TEST_DATABASE_URL='<loopback DSN>' GOPROXY=off GOSUMDB=off make it` 运行约 24 分钟后中止。复跑期间发现共享 `server/` 的 `cloud_dsh_task_plan.go`、`conversation_result_delivery_facts.go`、`admin_user_password_reset.go` 等文件有并行写入；因此该次属于混合源码快照，`make` 退出码 1 不作为测试断言失败，也不作为全仓 PASS。已停止测试进程并删除本轮 PostgreSQL 容器。待服务端相关文件 owner 稳定后，再运行全量隔离 PostgreSQL 集成测试。

### 增强项状态

- **B-02 / R15：**本地 personal Skill 候选、服务端格式验证、owner/revision 隔离、确认启用/撤销、现有 Broker 动态只读及 Task 事件/数据库来源栅栏已接通并通过定向回归。未安装 DSH `dsh-tool-skill` / filesystem provider，因为直接注入绕过 Broker 与账本/目录范围。B02-3 / R15 仍未完成：缺真实 PC UI、真实 DSH/模型读取体验和跨重启手工验收。
- **C-02 / R16：**`rule_candidate` 仍只引用来源 memory ID/revision，不复制正文；现有 Store/UI 加入持久 `candidate→validated→active` 状态，validated 事务锁定并核对当前来源 revision，启用是另一次 owner mutation，来源变化或遗忘后 proof 失效。领域、Portal PersonalData、PostgreSQL lifecycle/source 定向回归通过。Scheduled Task 仍不继承个人规则，隐私边界有回归。明确 opt-in 例行触发、逐次来源/验证结果 ledger、撤权后进行中任务停止/对账仍未接入；B-02 的 R15 可运行合同已交接给 C-02，C02-3 / R16 保持未完成。
- **D-02 / R17：**R14 suite/run 校验、synthetic/live-scripted 区分、盲评/仲裁、描述性计数和 provenance 已有本地测试；共享工作树新增 `evaluation.WorkflowTrace` v1 schema/strict loader/validator，以来源 locator/hash 区分 synthetic、live-scripted、live-observed，支持 agent handoff 与 partial/unknown/absent gaps；`go test ./internal/evaluation -count=1 -timeout=8m` 通过。此校验只确认图结构和 source ID 类型匹配，不读取或核验对应账本；尚无生产 adapter 将每次 handoff 与授权快照、实际 operation ledger 和结果连接成图，R13 也缺真实完整成功样本，不能生成真实质量评估。D02-3 / R17 保持未完成；实际 PC/模型活动与长期指标留待观察。
- **R18：**A04 的两账号并行隔离现已在 loopback PostgreSQL 上以 `-race -count=3` 复验通过；checkpoint 和 1 MiB 来源回归通过。步骤 8 的全量隔离 `make it` 因期间并行改写服务端源码而中止，不能作全仓或 A02 结论。待源码稳定后复跑；无 OpenSandbox 专用环境时对应项按跳过记录。尚未做资源/容量压测；本地两账号、跨端、云端同步、万人负载与长期稳定性是不同证据。真实 PC/DSH、T44、跨端与规模项目不得据基础链路勾选完成。

<a id="s07-24-修复验证与来源交付事实"></a>
### S07-24 修复验证与来源交付事实（2026-11-26）

- **实现：**`morde_task_plan_update` 的 fix-plan 提示要求用户/项目明确检查保持 required 并在步骤完成前执行；按变更和风险选择 risk-selected 检查，不默认要求全量。原对话结果发布在同一事务内读取当前 Task 修订的最新 fix plan 和 typed check replay，附 Task/Plan 修订、check ID/范围/选择器、执行回执、必需项来源位置/核验状态、要求集完整性及最终快照状态。退出码为 0 但缺可信覆盖回执时明确显示覆盖待验证。结果复核提示要求分析和 GitHub 流程图只用结果中已提供的源位置，交付关键结论并说明未读/无法定位范围；此提示本身不是来源证明。
- **本地 App：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^(TestTaskPlanRequirementSourceToolSchemaUsesServerResolvedDigest|TestConversationRouteModelRequestKeepsMinimumWindowOutputBudget)$' -count=1 -timeout=5m` 通过。覆盖计划工具提示不超过 DSH 工具描述上限、显式检查/风险选检规则，以及分析来源不得编造的复核提示合同。
- **本地 PostgreSQL 16.15：**本轮启动并清理了独立 loopback cluster（127.0.0.1:55489；未复用正在运行的其他测试容器）。`TestConversationResultReceiptPublishesExactApprovalFacts`、`TestConversationResultReceiptBoundsDeliveryFactFooter`、`TestConversationResultValidationFactsBindRequirementsAndChecksWithoutOverstatingPass`、`TestPostgresTaskValidationPlanCheckReplayVerifiesReceiptAndSources` 定向通过；随后 `TestConversationResultReceiptLoadsCurrentFixPlanReplay` 单独通过，确认当前计划回执展示 H07 pending、必需检查尚无执行回执、范围和完整性缺口。回执 formatter 测试确认部分 shell 成功不能被改写为完整通过。全工作树 `git diff --check` 无输出。
- **当前工作树复跑限制：**上述定向通过后，并行出现的 `server/internal/app/user.go` 修改使 Store 包复跑在编译阶段失败：`ResetUserPasswordWithAudit` 调用的 `expectedStatus` 与 `userID` 参数顺序不匹配（`user.go:320`）。这段并行改动未修改；本条记录的定向通过来自该改动进入工作树前，故不宣称最新整仓快照通过。
- **真实层级：**本轮未操作 `morde-pc`：检测到已有 `make pc` 进程使用默认 Morde Client 用户目录，为避免打断其会话，没有进入或重启。真实 DSH 与模型未运行；本地结果复核使用固定 fixture，不能代表真实模型语义。没有执行授权 GitHub 仓库分析或实际图形交付，T57–T59 未运行。
- **未覆盖与判定：**当前 Store 尚无可信的用户/项目要求集完整性写入方，H07 保持 pending；实际 coverage receipt 与 final Workspace snapshot 不足时仍不能判完整通过。`Task detail` locator 尚未逐结论映射并注入结果交付，web locator 仍只标记请求 URI；提示词不替代服务器来源验证。R25/R26、T57/T58/T59 保持未完成，PC/DSH/真实模型分别待验。

<a id="step-9-unified-closeout-2026-11-26"></a>

### Step 9：统一集成与 TODO 收口（2026-11-26）

- **文档核对：**交叉核对 A–E 五个会话的 01/02 文档、[总大纲](../muse_docs/muse_steps/实施任务TODO/00-总大纲.md)、[目标流程设计](../muse_docs/muse_steps/Morde%20复刻%20Muse%20最终流程与开发设计.md)和[一体化 T01–T59 矩阵](../muse_docs/muse_steps/Morde%20复刻%20Muse%20一体化实施与验收%20TODO.md)。历史证据保留日期，由步骤 9 当前状态补正旧结论。A-02 文档由其 owner 负责；15:35–15:41 的 test/race 记录仅作历史证据，owner 已在第 30 行追加冻结快照 test/race/`make it` 结果。本轮分类为：已实现且通过 0 项、已实现待实机验收 26 项、未完成 17 项、环境阻塞 16 项；T50 补充项与主表重复，不另计。没有因局部测试、fixture、构建或历史 PC 记录而勾选整项完成。
- **服务端全量测试：**`cd server && GOPROXY=off GOSUMDB=off make test` 在 15:51:55 CST 新集成测试加入之后的稳定快照退出码 0（App 33.275s、PostgreSQL 包 0.746s；Worker 通过 Go 测试缓存）。未设置 `CH_TEST_DATABASE_URL`，故此全包命令不覆盖条件 PostgreSQL 集成。运行前后服务端源码指纹一致，覆盖 `workflow_graph.go` 与两条新 PostgreSQL 测试源码。
- **竞态与 PostgreSQL：**同一源码快照 `GOPROXY=off GOSUMDB=off make race` 退出码 0（App 57.631s、PostgreSQL 包 2.948s，其余包通过或命中 Go 测试缓存）；运行前后服务端源码指纹一致。另在独立 loopback PostgreSQL 16.15 上以 `-count=1` 运行 7 项相关集成测试，8.628s 通过：Personal mutation CAS/隔离、Rule Candidate 当前来源 revision 与显式激活、Personal Content owner/version/sync、Skill Candidate 验证状态机/配额，以及 DSH 个人 Skill active revision/read-revoke 栅栏。临时容器已删除。本会话重复启动的 `make it` 在 A-02 通知其独立 loopback 全包正在运行后以 Ctrl-C 退出码 130，并清理本会话容器；这不是测试断言失败。A-02 的 55465 独立 loopback `make it` 最终复跑退出码 0，PostgreSQL 包耗时 1662s；本次工作树 SHA-256 与服务端 make test/race 快照一致。OpenSandbox 因未配置 `CH_OSB_URL` / `CH_OSB_API_KEY` 跳过。此前一次全量运行遇到新增集成用例 token 主键冲突，但该用例单独复跑 3.029s 通过、完整复跑未重现；首次失败保留为历史证据，当前全量 PostgreSQL 结果通过。更早 1166.815s 全量通过属于旧快照，另一次混合源码全量运行中止。
- **其他服务端检查：**`GOPROXY=off GOSUMDB=off go vet ./...` 在当前服务端源码上退出码 0。`make lint` 最新复跑仍报 46 项（errcheck 6、errorlint 6、gofmt 1、goimports 2、ineffassign 3、staticcheck 26、unused 2）；其中 3 项落在本轮有差异的 personal-data/content 文件；核对 HEAD 后，告警表达式本身均早已存在，归为既有 lint debt，仍需清理或正式分类。OpenSandbox 未配置专用环境，未运行。
- **客户端回归：**`cd runtime/morde-cloud-runtime && npm test`：255/255 通过；`cd clients/desktop/harness/desktop && npm test`：293/293 通过；`web/portal`：`npx vitest run --maxWorkers=1` 71 个文件、948/948 通过；Portal `npm run typecheck && npm run build:pc` 通过。Vite 仍提示有超过 500 kB 的 chunk，这是构建警告，不是测试失败。这些证据只覆盖本地自动化与构建。OpenSandbox 场景未运行：环境未设置 `CH_OSB_URL` / `CH_OSB_API_KEY`。
- **实际 PC：**以隔离 profile 执行 `MORDE_TEST_USER_DATA=/tmp/morde-step9-pc-20261126 make pc`，从当前源码构建并启动 Electron `morde-pc`。观察到登录界面提示“用户名或密码错误，请重试”；未发消息、搜索、复杂任务、审批请求或同步文件。已停止本轮进程并清除本轮隔离 profile。PC 业务验收环境阻塞：需提供有效测试账号及可用服务，并核对服务/客户端版本，再从实际 PC 入口重验。
- **未解除问题：**PC 登录认证失败；只读复核显示 Portal 与 DSH Guardian 为 active、`/healthz` 返回 ok，Portal 15:03 有一次 exit 记录但根因未知。默认云电脑 `hdqokxzv` generation 6 仍为 `stopped / restore_failed`、当前 generation 无活动 lease；须读取启动 stderr、修复同一 Host 恢复根因并验证其原 Workspace ready；T43 `q95bzz7n` 是 `waiting_user / dsh_recovery_unresolved`，T57 `qfbwyq4f` 已 cancelled、`q06u34qw` 等待 DSH 恢复，另有 `routing_action_unavailable / invalid_argument` 且未创建 Task，须对账 ledger/Provider 用量与 Runtime 状态并修复恢复/路由后再提交新任务。H07 缺 Runtime runner、package/test inventory、版本/selector/scope coverage receipt、Linux parser、Runtime→Portal operation binding 和 PC manifest 复核入口，故 `RequirementSetVerified=false` / `actual_coverage_verified=false` 时保持 pending。T44 跨端和实际文件夹同步、T57 GitHub 版本/源码定位到可读图、T58 实际 PC 代码修复、T59 来源定位本轮均未验；T58/T59 仍缺实现/验收，不以自动化或流程图目标代替。
- **复验条件：**当前全量服务端 `make test`、`make race`、`go vet` 与 7 项目标 PostgreSQL 回归已有稳定快照结果；仍需消除或正式分类 46 项 lint 诊断；A-02 当前完整 `make it` 已通过且与全包源码指纹一致。PC 实机复验需登录可用、真实服务可达；Host 场景需原默认 Host/Workspace ready；H07 需 runner 与端到端 proof producer 接通。所有条件满足前，不勾选相应 TODO。

### 本轮续验合并记录（2026-11-26）

- **当前快照：**服务端/客户端代码为 HEAD `07fecb1d`；本轮文档另有未提交更新。实现切片包括 R26 在 PC Assistant 安全呈现 TaskStepDetail 来源位置、M06-03 对陈旧结果事件拒绝旧 PASS 的 PostgreSQL 回归、Worker 测试专用的有界脱敏 DSH 启动诊断。对应细节见 [步骤 4 TODO](../muse_docs/muse_steps/实施任务TODO/04-工具执行与工作项.md)、[步骤 6 TODO](../muse_docs/muse_steps/实施任务TODO/06-验证.md)、[步骤 9 TODO](../muse_docs/muse_steps/实施任务TODO/09-失败限流与恢复.md)。
- **客户端回归：**Portal 全量 71 个测试文件、952/952 通过；Portal typecheck、Assistant 目标 ESLint、`build:pc` 通过；桌面客户端测试 293/293，桌面构建及 Portal/Workbench 构建通过。Runtime 全量测试 255/255 通过。Vite bundle size warning 保留为构建提示，不是失败。
- **定向服务端回归：**M06-03 PostgreSQL 陈旧结果事件用例通过；六项 DSH/Node/PostgreSQL 恢复测试通过，Worker 中三个 DSH/PostgreSQL 选定用例通过。Worker 单包 `go test -json -count=1 ./internal/worker` 退出码 0：465 个顶层用例中 459 通过、6 跳过。
- **全量集成结果：**第一次 `CH_TEST_DATABASE_URL=<loopback> GOPROXY=off GOSUMDB=off make it` 退出码 2；PostgreSQL 包通过（1320.983s），Worker 包失败（347.812s）。当时命令输出过长且被截断，未留存可核实的首个失败测试名，不据此推断根因。随后单包 Worker 无缓存复跑通过；第二次等价整仓运行 `CH_TEST_DATABASE_URL=<loopback> GOPROXY=off GOSUMDB=off go test -json -timeout=45m ./...` 退出码 0：40 个有测试包通过，6 个无测试文件包跳过；PostgreSQL 包 1378.896s，Worker 包 359.191s。OpenSandbox 场景因未配置 `CH_OSB_URL` / `CH_OSB_API_KEY` 而跳过。保留首次失败记录；第二次通过说明未复现，不证明首次失败原因已修复。
- **实际 PC：**仅启动本地源码 `morde-pc` 的隔离 profile；它显示了账号既有云端主会话。为避免在既有会话写入测试数据，本轮立即停止，没有发送消息、创建 Task、审批、上传或修改任何云端数据。来源 UI、新闻搜索、长输入和失败恢复均未通过 PC 用户流程验收。
- **发布：**本轮未运行生产 smoke、未推送代码、未连接或更新服务器。当前 PC/DSH 端到端验收仍缺，因此不把局部代码与自动化通过标成 Muse 复刻完成，也不部署这组尚未实机验收的 UI 变化。
- **结论：**TODO 未整体收口。M04-06、M06-03、M09-01/M09-07 保持进行中或待验；多个步骤仍受 PC 测试账号、真实 DSH/Guardian、默认云端 Host 和 Runtime H07 runner coverage receipt 缺失影响。下一轮先取得不含既有数据的 PC 测试会话/账号与可运行本地服务，再按一体化 TODO 的依赖顺序逐个闭环；全量通过不能替代这些端到端条件。

### PC 初始/重置密码登录修复（2026-11-26）

- **问题：**初次登录或管理员重置密码后的账号必须先改密；旧客户端登录流程提前拒绝 `MustChangePassword` 用户，鉴权层也拦截了客户端创建改密用短期 Web session 的唯一入口。PC 因而把强制改密显示成登录错误。
- **实现：**允许这类 Client 凭据仅建立受限改密 Web session 或退出；其余 Client/Device API 仍禁止。首次改密前不创建默认 Host。PC 的拒绝错误改为“请先修改密码”，管理员重置密码说明明确 PC 与 Portal 都可登录后改密。
- **验证：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/api -count=1`、`go test ./internal/app -count=1` 均通过；`cd clients/desktop/harness/desktop && npm test` 293/293；`cd web/portal && npm test -- --run src/routes/admin/AdminUsers.test.tsx` 8/8。未连接生产数据库执行密码验证。
- **本地 P0 smoke：**`/tmp/morde-smoke-record-20261126.json` 对 HEAD `07fecb1d` 记录 pass=5、fail=0、exception=5。T01/T26/T36 因无 `CH_TEST_DATABASE_URL` 而例外，T10/T43 需要实际 PC/DSH。此前整仓隔离 PostgreSQL 集成通过是另一项独立证据，不把本次冒烟例外改记通过。
- **边界：**登录修复已提交于 `771c6865`，尚未推送/部署；实际 PC 登录和强制改密页面未验。未修改账号密码、未尝试使用生产账号、未创建远端消息或 Task，也未使用提供的模型 API key。
- **2026-11-26 复验：**`GIN_MODE=release GOPROXY=off GOSUMDB=off go test ./internal/app ./internal/api -count=1` 通过；其中新增 `TestInitialAdminCanLogInRemotelyButMustChangePasswordBeforeOnboarding` 使用非 loopback 地址验证初始超级管理员可登录、得到受限 session 且不触发 Host 初始化。服务端 reset 服务/API 用例覆盖 pending、disabled、管理员、其他超级管理员和本人，并确认状态 CAS、密码哈希、审计与凭据撤销。Portal `AdminUsers.test.tsx` 8/8，Workbench `npm run typecheck -- --pretty false` 通过。旧 loopback 说明已从部署文档和 Workbench 生成类型移除；没有改现有账号密码。
- **部署授权：**用户于 2026-11-26 明确授权 `release` 推送及服务器拉取、重新部署，覆盖此前“仅本地”限制。服务器当前服务 active、healthz=ok，部署源码 `release` 为旧提交且有一项未跟踪文件；后续需用独立 checkout 保留该现场，再执行 dry-run 和发布。以上测试不代表服务器已更新或真实 PC 已验收。


<a id="release-部署与-pc-登录补验-2026-11-26"></a>

### release 部署与 PC 登录补验（2026-11-26）

- **发布：**按用户授权推送并部署 release b7876cc6b17204d29576c8c85c78903d11115e45。迁移 254/254；Portal service active，healthz=ok、readyz=200。服务器部署 smoke 为 pass=5/fail=0/exception=5；测试 DSN 未设置，T10/T43 依赖 PC/DSH。没有部署 PC 安装包；此次登录修复属于服务端鉴权桥接。
- **实际 PC：**使用源码 make pc 和隔离 profile 打开 morde-pc 登录页。服务器尚为前一部署版本时，一次授权的登录请求到达 Portal，访问日志记录 /api/auth/client-login 返回 401；界面仍在登录页。没有进入改密或主对话，没有发送消息、创建 Task、执行工具、审批或上传文件。测试进程已停止；保留本次隔离 profile 供后续诊断。
- **结论：**该组凭据在前一部署版本上未通过认证；不能仅凭 401 区分密码错误与账号凭据状态问题。随后服务已更新到 release b7876cc6，但没有再尝试该组凭据或其他密码，也没有改数据库或密码。下一步需用户提供有效凭据，或由用户在 PC/管理员界面完成密码设置，然后从实际 PC 入口继续验证。
- **边界：**部署与健康检查通过，但 M01/T01、强制改密、PC+DSH 真实任务和完整 Muse 体验未通过验收。P0 smoke 的 5/0/5 结果保留为有限证据，数据库与 PC/DSH 例外不计 PASS。未使用模型 API key。


### M04-06 与 M06-03 局部安全回归（2026-11-26）

- **M04-06/R26：**仅修改 Assistant 测试，新增不可信 source locator 的路径穿越、负行号/修订号与 manifest digest 不得展示断言。Assistant 275/275、Portal typecheck 通过。真实 PC/DSH 未验。
- **M06-03：**仅修改 PostgreSQL 集成测试，在复核提交窗口撤权后断言不产生 PASS/FAIL，review 保持 processing/pending；隔离 loopback PostgreSQL 定向用例 2.769 秒通过，gofmt 与 git diff --check 通过。Workspace 并发与未知审批仍缺覆盖。


### 初始/重置密码登录部署后 PC 续验（2026-11-26）

- **部署后端：**`release` `b7876cc6b17204d29576c8c85c78903d11115e45` 已部署；迁移 254/254，Portal active，`healthz=ok`、`readyz=200`。P0 smoke `pass=5/fail=0/exception=5`，例外没有记作通过。
- **部署后台页面：**本地 Admin 页面构建成功，并只同步 `/admin` 静态资源；线上 bundle 包含超管修改密码入口和“PC 或 Portal 登录并完成改密”的当前说明。只读核对，没有重置密码。
- **PC 构建：**`make pc` 被共享工作区 Portal `tsc` 阶段阻断，原因是计划功能相关 mock/test 的 4 处对象缺 `personal_rule`（TS2741）。未改这些非本任务文件。直接运行 Portal Vite 构建（跳过类型检查）、Workbench 构建、同步程序构建和 Electron TypeScript 构建均通过，并用隔离 `MORDE_TEST_USER_DATA` 启动实际源码 `morde-pc` 登录页。
- **登录结果：**第一次输入时我误把另一组服务器凭据当成 Morde admin 密码，服务日志出现两条 `POST /api/auth/client-login` HTTP 401；它们不能证明 Morde admin 密码错误。更正为用户提供的 Morde admin 凭据后，实际源码 PC 进入 `/assistant` 并显示已有会话，登录通过。普通登录自动登记了这个隔离测试安装；没有发送消息、创建 Task、执行工具、审批或修改密码。
- **结论：**服务器端移除 loopback 门槛已由服务代码、非 loopback 服务测试和实际部署确认；真实 PC 普通登录通过。此账号未触发强制改密，因此 PC 受限改密页面仍未验收。管理员改密入口和当前说明已部署到 `/admin`，但没有执行密码重置。`M01-02/03` 不关闭。

- **本轮源码复核：**当前代码已包含超级管理员在用户列表重置任意账号密码的入口与 API；服务端存储新密码哈希、强制下次改密、撤销目标账号会话/客户端凭据并写审计。初始或重置密码可从非 loopback 地址登录，但强制改密期间只开放改密所需的受限会话。相关代码路径此前已有实现和部署记录，本轮没有重复修改账号或认证代码。
- **定向验证：**App 的远程初始管理员登录、PC 远程改密引导及超级管理员重置用例通过；Portal `AdminUsers.test.tsx` 8/8 通过。API 定向复验未能编译：当前共享工作树新增且未跟踪的 `server/internal/store/postgres/workflow_trace.go` 有未完成的 `context`/辅助函数引用错误，未修改该文件。该编译失败与密码实现无关，但本轮 API 结果记为未通过编译；此前稳定快照 API 全包通过的历史证据见上文。

### 2026-11-26 步骤 2 实际源码 PC 与搜索出口复验

- **真实 PC/Portal：**用当前源码 `make pc` 和独立旁聊测试普通问答、上下文追问及“先只给计划、不执行搜索”的复杂请求。前两者得到正确直接答复；计划请求返回分步计划并询问是否继续。UI 未显示 Task 卡，且没有读取权威 Task 账本，因此不将“未建 Task”或“Task Plan 已持久化”记作通过。主会话中原有运行状态未知任务未触碰。
- **新闻搜索及环境：**Portal `/healthz` 返回 `ok`；生产 `portal.yaml` 中 `cloud_dsh.builtin_search.enabled=false`。SearXNG 启动检查过固定引擎 `!mgn`/`!yh`，但真实查询返回 0 条；容器内严格 TLS 的 Google News RSS 请求超时，Yahoo 请求报网络不可达。SearXNG 容器已停止，Portal Search 未启用；没有关闭 TLS 或发送新闻查询。
- **本轮结论：**本地 App、Worker、MCP Connector、搜索补丁、离线 RSS 用例及隔离 PostgreSQL 路由/计划组沿用本轮已通过记录；实际 PC 只确认普通回复、追问和计划文案体验。真实新闻来源、日期核验、DSH 计划持久化与任务账本关联仍待验。步骤 2 不整体关闭，M02-15/16 保持未勾选。


### 2026-11-26 多步骤续验：路由失败、恢复、Schedule 绑定

- **PC 路由失败态：**实际源码 `make pc` 登录后用一条合成只读新闻请求验证。生产最初将同一消息 `m80702et` 记为 `failed / model_unavailable`，调用结果 unknown；PC 显示友好失败卡和安全重试确认。Assistant 回归新增从 `processing` 轮询到 `failed` 的同消息 UI 行为：不再显示 thinking、不泄漏内部原因码、`reconciliation_required` 时不显示重试入口。`Assistant.test.tsx` 276/276、Portal typecheck 通过。
- **实际重试结果：**在 UI 明示“上次模型调用结果未知、继续可能产生重复调用”后确认一次安全重试。数据库只看到同一原消息的第二次 route attempt，状态为 `routed`，并创建 Task `qmky1dbc`；Task 后续处于 `waiting_user / dsh_recovery_unresolved`，event sequence 4，未产生新闻答案。PC 随后报告网络异常并回到登录页；没有再次发送、重试或改账号。此结果不证明来源准确性或真实 DSH 恢复完成。
- **生产只读状态：**当时 Portal active、PostgreSQL healthy，`healthz=200`、`readyz=200`，根磁盘使用 53%。PostgreSQL 日志显示一次异常关闭后的自动恢复；时间相关性不足以证明路由首次失败根因。未写生产数据、未改密码、未修改数据库、未重启服务。
- **本地恢复回归：**精确 Runtime fence + 有效 Guardian stop proof 或过期 lease 才能把原 Task 原子移入 `waiting_user / dsh_recovery_unresolved`，running step/activity 标为 unknown 并投递 waiting_unknown；Worker 只取消同 Task execution，不重放 unknown。Store/Worker 定向集成通过，另修复了 recovery 分支未显式释放 monitor timeout context 的小资源问题。复核未发现跨 generation、错迁 Task 或锁顺序风险。
- **R16 Schedule 回归：**App 与隔离 PostgreSQL 测试覆盖显式绑定、owner/candidate revision fence、每次 run 冻结来源 ID/revision、严格 run/task/owner 读取、来源撤权后取消活动 Task 并禁用未来 Schedule。`go test ./internal/app -run '^TestSchedule' ...` 与 PostgreSQL Schedule 定向组通过。用户创建带 timing 的 Schedule 后显式选择规则才在范围内；“规则自动生成 Schedule”及逐次 validation-result ledger 没有实现证据。
- **集成复验：**`GOPROXY=off GOSUMDB=off go test ./internal/app ./internal/worker -count=1 -timeout=12m` 通过；隔离 loopback PostgreSQL 的 Task Agent、Workspace 并发复核和 Schedule 用例组通过（PostgreSQL 包 124.168s）；Portal Assistant 276 项和 typecheck 通过；`git diff --check` 通过。首次 App 全量运行揭示假 Reader fixture 未模拟 Schedule run 的显式 rule binding，已仅修正 fixture 并增加未绑定/绑定两种断言，最终 App/Worker 全量回归通过。
- **交付边界：**M02、M06-03、M08-R16、M09-01/M09-07 仍未整体验收；新闻结果、PC 长会话、真实 DSH/Guardian、未知审批及 final Workspace 等仍未验证。本次未提交、推送或部署这些工作树改动；当前共享工作树还包含其他会话的未完成代码和迁移，不能把其中局部结果当成已发布功能。

### R26 claim-to-locator 绑定回归（2026-11-26）

- **新增测试：**`server/internal/app/task_service_source_locations_test.go` 覆盖多个 result claim 只能绑定自身显式引用的同 Task/同修订 evidence/performance step locator，并覆盖无引用、过期修订、受限来源、无 locator、部分缺源及 locator 数量上限导致的截断状态。
- **验证：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run 'TaskPlanRequirementManifest|TaskValidationPlanReplay|TaskRequirementManifest|TestTaskService(AttachesClaimSourceLocationsOnlyFromReferencedCurrentRevisionSteps|MarksClaimLocatorsTruncatedAtBoundedSourceLimit)$' -count=1 -timeout=8m` 通过（1.447s）；`gofmt -d` 与 `git diff --check` 无差异。
- **边界：**这证明服务端 claim 来源派生和相关 H07 App 合同测试；不证明 PostgreSQL claim→locator 持久链路、Assistant 按 claim 渲染的位置细节、真实 PC/DSH 的资料交付或新闻准确性。R26/T57/T59 保持待验。

### Step 2 config-and-egress-recheck-2026-11-26

- **本地回归：**`GOPROXY=off GOSUMDB=off go test ./internal/app -run 'ConversationRoute|TaskPlan|BuiltinSearch|TaskToolInputSummary' -count=1 -timeout=8m` 通过；`go test ./internal/mcpconnector -run '^TestBuiltinSearch' -count=1 -timeout=8m` 通过；`./scripts/test-builtin-search-engine.sh` 离线 4/4 通过。
- **Worker 阻塞：**`go test ./internal/worker -run 'ConversationRouteWorker|ConversationRouteInternalToolExecutor|TaskPlan' -count=1 -timeout=8m` 在编译期失败，未执行测试。原因是共享未跟踪文件 `server/internal/store/postgres/workflow_trace.go` 当前含类型不匹配及未定义 trace helper；本轮没有修改该文件，故 Worker 组标为 blocked，而不是 fail/pass 的功能结论。
- **运行环境：**只读 SSH 复核远端 `/healthz=200`、`/readyz=200`；远端 `/opt/morde/deploy/single/portal.yaml` 的 `cloud_dsh.builtin_search.enabled=false`，SearXNG 容器 `Exited (0)`。本地仓库模板 `deploy/single/portal.yaml` 对应项为 `true`。远端主机直接访问 Google News RSS 连接超时，HTTP 000；检查未放宽 TLS。没有启动远端服务、修改远端配置或发送产品新闻请求。
- **结论：**本地应用与 Connector 受控测试通过，生产搜索尚不可用；配置差异和网络出口均需在授权运维窗口处理。真实新闻、来源 URL/原文一致性、日期/相关性判断与 PC 用户交付未验收。M02-15/16、B02-0 继续待验，本条不代表步骤 2 完成。

### Step 2 current-route-search-rerun-2026-11-26

- **当前代码回归：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run 'ConversationRoute|TaskPlan|BuiltinSearch|TaskToolInputSummary' -count=1 -timeout=8m` 通过（1.879s）；`go test ./internal/mcpconnector -run '^TestBuiltinSearch' -count=1 -timeout=8m` 通过（1.014s）；`go test ./internal/worker -run 'ConversationRouteWorker|ConversationRouteInternalToolExecutor|TaskPlan' -count=1 -timeout=8m` 通过（0.814s）；`./scripts/test-builtin-search-engine.sh` 4/4 通过。Worker 先前的编译阻塞已解除；该共享文件仍未跟踪，本轮未修改。
- **环境复查：**远端 health/ready 仍为 200；远端运行配置 `builtin_search.enabled=false`，SearXNG `Exited (0)`，Google News RSS 连接超时。仓库 `deploy/single/update.sh` 明确只把模型 host allowlist 合并到活跃配置并保留其余运维设置，因此常规发布不会自动改变搜索开关。当前未设置 `CH_TEST_DATABASE_URL`，本轮没有新增 PostgreSQL 集成测试结果；无远端修改、无 TLS 弱化、无产品新闻请求。
- **结论：**Worker/App/Connector 本地定向阻塞已解除，但真实搜索配置和网络出口仍是步骤 2 的外部阻塞；PC 普通回复/追问/计划文案仍缺权威 Task/revision/plan 账本。M02-15、M02-16、B02-0 保持未勾选，步骤 2 未整体完成。

### Step 2 live-local-searxng-2026-11-26

- **本机服务：**`scripts/setup-builtin-search.sh` 成功启动锁定的 SearXNG 版本，检查 `/config` 引擎清单及 JSON `/search` 健康查询均通过。`TestBuiltinSearchWithLocalSearxng` 通过（3.18s），本轮的实际本机搜索结果来自 Yahoo 引擎。
- **完整新闻来源集成：**`TestBuiltinSearchIntegrationWithLocalSearxng` **失败**（5.09s）。RSS 新闻发现产生候选，但固定 Yahoo 精确标题/发布方检索未找到与候选标题一致的直接发布方文章页；结果含泛化或分类页面。随后某次 Broker 调用报 `MCP connector tools require a running server task`，集成没有完成发布方正文与日期的核对，测试按设计未接受聚合页或不匹配来源。
- **清理与边界：**本轮移除自己启动的 `morde-search-searxng-1` 容器及 compose 网络，8189 不再监听；`.local/builtin-search/searxng.secret` 为 setup 脚本生成并保留的忽略本机文件。没有改远端或 TLS；实际生产端仍是搜索关闭、SearXNG 停止及 RSS 出口超时。测试通过仅证明本机搜索工具可返回结果；完整来源链路失败，不能宣称新闻可核验。M02-15/16、B02-0 继续未勾选。

### Step 2 route-plan-postgres-rerun-2026-11-26

- **环境：**一次性无持久卷容器，镜像 `postgres:16.15`；容器名唯一，数据库凭据随机且只经进程环境传入；`newTemporaryStore` 为各用例创建独立数据库，测试结束删除数据库，shell trap 删除容器。运行前 `CH_TEST_DATABASE_URL` 未设置，不复用现有容器或业务数据库。
- **验证：**`go test ./internal/store/postgres -run '^(TestPostgresCloudDSHTaskPlanPersistsReplaysAndFencesRevisions|TestConversationRouteStatusReadsTaskWithoutCreatingOrStopping|TestConversationRouteStatusWithoutExplicitReferencePersistsAuthorizedTarget|TestConversationRouteJoinWaitsOnOriginalRequestWithoutCreatingTask|TestConversationRouteJoinRevalidatesAuthorizationSnapshotUnderLock|TestConversationRouteJoinAppendsRequirementsToActiveTaskRevision)$' -count=1 -timeout=10m -v` 通过，6/6（10.753s）。
- **证据边界：**覆盖 Task 状态查询绑定、join 不重复建 Task/追加当前 revision/事务重验授权、Task Plan 保存重放及 revision fence。它证明 Store/PostgreSQL 语义，不证明真实模型选择路由动作、PC 对话与账本绑定、真实 DSH 生成并恢复复杂计划。

### Step 2 route-plan-dependencies-11-rerun-2026-11-26

- **环境：**第二个一次性无持久卷 `postgres:16.15` 容器；动态 loopback 端口；各集成用例由 `newTemporaryStore` 建独立数据库。运行完成后 shell trap 移除容器，未复用业务数据库。
- **验证：**`go test ./internal/store/postgres -run '^(TestConversationRouteStatusReadsTaskWithoutCreatingOrStopping|TestConversationRouteStatusWithoutExplicitReferencePersistsAuthorizedTarget|TestConversationRouteJoinWaitsOnOriginalRequestWithoutCreatingTask|TestConversationRouteJoinAppendsRequirementsToActiveTaskRevision|TestConversationRouteJoinRevalidatesAuthorizationSnapshotUnderLock|TestConcurrentConversationRouteJoinsReclassifyAndPreserveBothRevisions|TestConversationRouteJoinRejectsDifferentExecutionScope|TestConversationRouteJoinRejectsTargetFromDifferentConversation|TestConversationRouteTaskDependencyWaitsForAndReceivesExactResult|TestPostgresCloudDSHTaskPlanPersistsReplaysAndFencesRevisions|TestPostgresTaskPlanStepHubCommandDispatchBindsAtomicallyAndChecksDependencies)$' -count=1 -timeout=12m -v` 通过，11/11（15.518s）。
- **证据边界：**覆盖授权状态查询、join 的唯一任务/修订/范围栅栏、精确跨 Task 依赖结果及计划内 Hub command admission/readiness。属于 PostgreSQL Store 证据，不证明真实模型/DSH route 与计划语义、PC UI 权威绑定或跨重启恢复。

<a id="step-2-live-news-source-rerun-2026-11-26"></a>

### Step 2 本轮新闻来源链路复验（2026-11-26）

- **环境：**运行 `scripts/setup-builtin-search.sh` 启动锁定版本 SearXNG `2026.11.5+3e95f6cd2`；`/config` 中 `!mgn`/`!yh` 就绪且 JSON `/search` 返回有效结构。使用固定 `mcp-searxng 2.10.0` 脚本、Morde Built-in connector 和 CloudDSHToolBroker；不是 Provider/真实 DSH 调用。
- **验证：**从 `server/` 运行 `CH_TEST_BUILTIN_SEARCH_SCRIPT="$(cd ../deploy/single/search/node_modules/mcp-searxng/dist && pwd)/cli.js" GOPROXY=off GOSUMDB=off go test ./internal/app -run '^TestBuiltinSearchIntegrationWithLocalSearxng$' -count=1 -timeout=3m -v` 通过（10.94s）。完整调用顺序为 `!mgn` 发现新闻 → `!yh` 按精确标题/发布方查找 → 直接 HTTPS MIT News 页面 → `morde_web_read` 正文核对。候选标题与正文对应；RSS 日期候选 `2026-11-20T20:00:00Z` 的 UTC 日期与正文可见 `November 20, 2026` 相符；各 operation 的持久化结果均核对，首条搜索结果另通过 checkpoint replay 比对。
- **来源及边界：**使用系统默认证书验证访问 HTTPS 原文，没有关闭 TLS。该用例通过证明一次本机受控新闻发现、来源定位、页面读取和工具结果重放，不证明真实模型/DSH 能正确选择多条新闻、评价相关性、独立判断日期并总结给用户，也不证明 Portal/生产端的搜索开关或网络出口可用。此前同一用例失败的记录保留为外网波动证据；后续复验见下方。临时本机 SearXNG 容器与 compose 网络已清理，未改远端。
- **同一工作树定向回归：**App 路由/计划/搜索摘要组通过（1.294s），Worker 路由/内部工具/计划组通过（0.901s），MCP Connector 搜索组通过（1.169s），`scripts/test-builtin-search-engine.sh` 4/4 通过；`git diff --check` 无输出。测试结束后未发现 `morde-search` 容器运行。
- **后续实时复验（2026-11-26 15:30 UTC）：**以独立 Compose 项目启动锁定版 SearXNG，仅绑定 `127.0.0.1:8189`；版本 `/config` 与 JSON `/search` 就绪。运行 `CH_TEST_BUILTIN_SEARCH_SCRIPT=/Users/zhongxuan_li/Desktop/morde/deploy/single/search/node_modules/mcp-searxng/dist/cli.js GOPROXY=off GOSUMDB=off go test ./internal/app -run '^TestBuiltinSearchIntegrationWithLocalSearxng$' -count=1 -timeout=8m -v`，完整 Morde MCP → Tool Broker → 新闻查询 → HTTPS 发布方页面读取集成通过（25.64s）。读取到光明网直接发布页 `https://difang.gmw.cn/he/2026-11/26/content_39122867.htm`，候选标题与原文标题匹配；页面正文未找到可见发布日期，HTML 日期元数据不作为证据，故本次不计日期/时效通过。未关闭 TLS 校验；本轮创建的 SearXNG 容器与网络已清理，8189 端口已释放。该受控集成仍不证明真实模型/DSH/PC 能筛选相关性、核日期并给用户交付摘要。

<a id="step-2-route-plan-current-rerun-2026-11-26"></a>

### Step 2 路由与计划当前工作树复验（2026-11-26 15:35 UTC）

- **App / Worker / Connector：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run 'ConversationRoute|TaskPlan|BuiltinSearch|TaskToolInputSummary' -count=1 -timeout=8m` 通过（1.303s）；相同环境下 Worker `-run 'ConversationRouteWorker|ConversationRouteInternalToolExecutor|TaskPlan'` 通过（0.890s），MCP Connector `-run 'BuiltinSearch'` 通过（1.845s）。
- **PostgreSQL：**一次性无持久卷 `postgres:16.15` 容器，仅映射到随机 `127.0.0.1` 端口。11 项状态查询、join、并发 join、会话/执行范围拒绝、精确 Task 依赖结果及 PlanStep revision/replay 用例通过（15.553s）；容器已由本轮创建并停止移除，未复用其他容器或业务数据库。命令包含 `CH_TEST_DATABASE_URL=<本轮 loopback DSN> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '<11 个指定用例>' -count=1 -timeout=12m -v`。
- **范围：**本组证明当前共享工作树的应用、Worker、Connector 与 Store/事务合同回归通过；不证明真实模型语义、PC 追问目标 Task/revision、DSH 计划生成或跨重启 checkpoint。M02-15、M02-16 继续待真实 PC + Portal/DSH/模型验收。

<a id="step-2-news-contract-worker-rerun-2026-11-26"></a>

### Step 2 新闻工具证据合同与 DSH 搜索链复验（2026-11-26 15:38 UTC）

- `cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^(TestConversationRouteModelRequestCarriesStableLocalizedTime|TestConversationRouteDirectToolIsExplicitAndReadOnly|TestConversationRouteDirectReplyRequiresValidTargetlessText|TestSearchReplyAndClarificationFollowStructuredDecision|TestBuiltinSearchDateEvidenceExcludesUnverifiedMetadata|TestBuiltinSearchDefinitionsRevalidateLeastPrivilegedPrincipal|TestBuiltinPublisherVerificationUsesFixedNewsSearch|TestCloudDSHTaskPlanDefinitionAndEventFence)$' -count=1 -timeout=8m` 通过（1.842s）。覆盖路由直答/工具合同、新闻发布日期证据隔离、工具授权/提示及 Task Plan 合同。
- `cd server && GOPROXY=off GOSUMDB=off go test ./internal/worker -run '^(TestDSHSearchReadThroughBrokerPersistsSourceDateAndWorkChain|TestDSHSearchToolCompletesThroughWorkerAndPersistsOperation|TestDSHSearchReadPromptInjectionCannotEscalateTaskTools)$' -count=1 -timeout=8m` 通过（1.199s）。这是确定性合成 Model/Adapter 的 Worker→Broker→搜索/原文读取→来源与工作链持久化回归，不是真实 DSH 或真实新闻结果。
- 工具合同已经规定必须读取原发布方并以正文可见内容核验日期；未验证 metadata、摘要或相对时间不作发布日期证据，找不到时需明确说明。当前没有发现需要重复添加的提示规则。真实生产搜索仍关闭且 PC 无法连接，真实模型筛选与用户可见来源摘要、日期/时效验收保持待验；M02-15、M02-16、B02-0 不关闭。

<a id="step-2-search-local-regression-2026-11-26"></a>

### Step 2 搜索配置与解析器本地回归（2026-11-26 15:42 UTC）

- `./scripts/test-builtin-search-engine.sh` 通过（8/8），覆盖固定 360 新闻引擎的时间范围保留、专用新闻区/标准列表回退、直接 HTTPS 发布方链接、去重、数量上限与相对日期丢弃。
- `bash scripts/setup-builtin-search.test.sh` 通过（10/10），覆盖安装/就绪模拟、固定版本与新闻引擎检查、超时及不可用 JSON 错误分类。`npm --prefix deploy/single/search run test:morde-patches` 通过（10/10），覆盖日期候选解析、Article JSON-LD 验证、patch 版本校验、私有 URL/DNS 拒绝及原文日期 metadata 输出。
- 这是离线解析器与安装模拟结果，不验证真实搜索服务可用、正文发布日期可见或真实模型是否正确使用来源。生产搜索仍关闭；此前服务器 DNS/出站异常及源码 PC 连接失败未解除，M02-15、M02-16、B02-0 保持待验。

<a id="step-2-isolated-source-pc-2026-11-26"></a>

### Step 2 隔离源码 PC 连接复验（2026-11-26 15:46 UTC）

- 用 `MORDE_TEST_USER_DATA=/tmp/morde-step2-pc-live-20261126 make pc` 启动唯一隔离 profile。`build:pc` 的 Portal、Workbench 和 Electron 源码构建完成，窗口加载仓库 `clients/desktop/harness/desktop/resources/morde.html`。
- 页面显示“暂时无法连接 Morde / Morde 云端页面暂时无法连接；本机同步状态未改变”。CUA 能截图读取，但点击“重试连接”返回 `noWindowsAvailable`，因此没有后续交互。没有输入凭据、发送消息、创建 Task 或修改远端配置。用 Ctrl-C 停止了本轮 `make pc`，并核对隔离 profile 的进程已停止。
- 这确认新隔离源码客户端也无法进入对话，但不能说明服务端故障根因；真实普通问答、新闻来源展示、追问 Task/revision 和复杂计划仍未通过 PC/DSH/模型验收。M02-15、M02-16、B02-0 继续待验。

<a id="step-2-search-egress-readonly-2026-11-26"></a>

### Step 2 搜索服务与出口只读复核（2026-11-26）

- **Portal：**`https://portal.120.25.178.93.sslip.io/healthz` 返回 HTTP 200，curl `ssl_verify_result=0`，未使用 `-k` 或其他证书绕过选项。
- **同一 RSS URL 对照：**本机对 Google News RSS 的只读请求返回 HTTP 200、`ssl_verify_result=0`；通过已配置的非交互 SSH 在服务器主机执行 `curl --connect-timeout 5 --max-time 12`，5 秒连接阶段超时，HTTP 000、connect time 0、未发生 TLS 握手。因此不能归因于 TLS 证书校验失败；本机外网连通不代表服务器搜索提供方出口连通。
- **DNS 对照：**服务器 `eth0` 的 systemd-resolved DNS 为 `100.100.2.136/100.100.2.138`（当前 `.138`）；`/etc/hosts` 没有 Google/Yahoo/DuckDuckGo 条目。服务器 `getent ahostsv4` 返回 `www.google.com → 157.240.7.20`、`search.yahoo.com → 199.59.149.207`、`html.duckduckgo.com → 199.59.149.203`。ARIN RDAP 将 `157.240.7.20` 列为 Meta Platforms, Inc.，另外两项落入登记给 Twitter Inc. 的 `199.59.148.0/22`；本机通过严格 TLS 的 Google Public DNS over HTTPS 查询同域名返回 `142.251.*` Google 地址、Yahoo 的 AWS 地址及 DuckDuckGo 的 Microsoft 地址。`news.google.com` 服务器解析与公共 DoH 都指向 Google 地址范围。
- **逐台解析器探测：**`dig +time=2 +tries=1` 直询 eth0 DNS `100.100.2.136` 与 `.138` 对 Google/Yahoo/DuckDuckGo 均超时；直询系统级配置的 `223.5.5.5` 与 `223.6.6.6` 均有响应，但其搜索域名 A 记录与 Google Public DNS over HTTPS 不同，且两台 resolver 的 Google/DuckDuckGo 答案也互不相同。例如 `.5.5` 对 Google/Yahoo/DuckDuckGo 分别返回 `157.240.7.20`、`31.13.94.10`、`104.244.46.93`，`.6.6` 返回 `185.45.5.35`、`31.13.94.10`、`108.160.169.185`。这确认异常答案可从当前配置的 DNS server 查询到；没有修改 resolver 或改走其他 DNS。
- **出站范围探测：**服务器 `example.com` HTTPS 返回 200，Bing 首页返回 302；Google News、Yahoo Search、DuckDuckGo 在 443 连接阶段超时。Bing 搜索 HTML 返回 200 但未匹配到 `b_algo` 结果块，Bing News 的 `format=RSS` 返回 HTML 而非 RSS `<item>`，不计为搜索可用。`news.google.com` 的超时发生于连接阶段，HTTP 000、TLS 握手未发生。当前证据表明服务器并非完全断网，存在 DNS 回答异常线索并且搜索目标不可达/不可用；尚未确定是哪一层改写 DNS 或限制连接，本轮没有尝试绕过网络策略。
- **服务状态：**只读配置提取显示服务器 `/opt/morde/deploy/single/portal.yaml` 的 `cloud_dsh.builtin_search.enabled=false`；`docker ps -a` 显示 `morde-search-searxng-1 Exited (0)`。没有改配置、重启服务或创建产品 Task。
- **结论：**生产新闻搜索当前同时受搜索功能关闭、DNS 回答异常线索及搜索目标连接/响应不可用影响。解除需后续获准运维窗口由网络管理员核实 DNS 与出站策略，不直接绕过；恢复受支持提供方后启用并启动搜索服务，再由实际源码 PC 验证来源卡片/链接和模型摘要。本轮没有部署或远端修改。

### 2026-11-26 当前工作树 Portal 回归续验

- **验证：**`cd web/portal && npm test -- --run` 通过，71 个测试文件、956/956；`npm run typecheck` 通过；`npm run lint` 通过。定向 `npx vitest run src/components/ChatMermaid.integration.test.tsx` 1/1 通过。
- **修正：**全量 lint 曾被未修改的 `ChatMermaid.tsx` 在 effect 内同步 `setState` 阻断。本轮将安全输入的 error/loading 状态改为由当前 source 和已完成渲染结果派生，异步渲染仍按 source 关联写入结果，并保留取消过期渲染；交互与安全校验没有放宽。定向 Mermaid 集成回归、类型检查及全量 lint 现均通过。
- **其他：**`git diff --check` 通过。以上是 Portal 组件/类型/静态检查证据，不代表 PC 对话、真实 DSH、新闻来源或云端 Host 流程通过。本段记录当时 R17 adapter 尚在实施；后续 adapter 完成及服务端全包复验见[当前工作树实现回归续验](#2026-11-26-current-worktree-implementation-regression)。

<a id="2026-11-26-current-worktree-implementation-regression"></a>

### 2026-11-26 当前工作树实现回归续验

- **代码快照：**`release` HEAD 为 `0bcb95ae`；工作树含本轮及其他会话未提交改动。本条记录的是当前工作树，不代表该快照已提交或部署。
- **服务端全量自动化：**从 `server/` 运行 `env -u CH_TEST_DATABASE_URL GOPROXY=off GOSUMDB=off go test ./... -count=1 -timeout=20m`，退出码 0。40 个有测试的 package 通过，4 个 package 无测试文件。命令未设置 `CH_TEST_DATABASE_URL`，依赖该变量的 PostgreSQL 集成测试在本命令中未执行；不能把它写成全量 `make it`。
- **Portal 来源映射回归：**新增 Assistant 用例核对两条 UTF-8 结果结论只展示各自 `source_location_ids` 指向的 Workspace 路径。新增用例定向执行 1/1 通过；`npm test -- --run` 71 个测试文件、957/957 通过；`npm run typecheck`、`npm run lint` 通过。测试只证明 Portal 投影，不证明 locator 真实可读、来源支持结论或 PC 实际界面已验收。
- **R17 专项：**`TestGetTaskWorkflowTraceIsOwnerScopedAndBindsLedgerDigests` 在一次性 loopback PostgreSQL 通过；`WorkflowTrace|TaskService` Store/App 定向组及 `TestAdminWorkflowTraceIsAdminOnlyAndNoStore` 通过。检查覆盖 owner 隔离、来源摘要绑定、正文不外泄及管理员只读响应。测试使用临时数据库，完成后已清理；PC 观察、实时 Runtime snapshot、当前外部授权 fence 重建及真实成功 R13 样本仍缺，R17 不整体关闭。
- **T55 专项：**`TestCloudDSHWorkerJoinsBrokerPreDispatchRepairInSameSession` 与 `TestCloudDSHWorkerDoesNotRetryBrokerResultAfterAmbiguousProgressCommit` 使用实际 CloudDSHToolBroker + Node DSH Worker fixture 通过；App Broker/plan 定向组通过。固定模型和 completion fixture 不证明真实模型恢复语义、子 Agent 失败交接、终态对话发布或重启后用户体验；T55/R10/M09-07 仍部分完成。
- **已知安全未完成项：**Task 级 Provider durable retry 缺少 attempt 身份、错误可重试证明、预算与 checkpoint 合同；通用 connector/device/browser blocker 缺少持久解除信号。没有加入临时重试或自动重放。相关审计与依赖记录见[步骤 4 T42](../muse_docs/muse_steps/实施任务TODO/04-工具执行与工作项.md#2026-11-26-t42-工具治理缺口复核)、[步骤 9 恢复合同](../muse_docs/muse_steps/实施任务TODO/09-失败限流与恢复.md#2026-11-26-task-provider-重试与通用阻塞恢复合同审计)。真实 PC→DSH、跨端、默认云端 Host 和生产服务重启验收未在本轮完成，未据此勾选整体 TODO。

### 2026-11-26 M06-03 未确认审批不能通过

- **用例：**`TestPostgresTaskValidationUnresolvedApprovalCannotPass` 将 pending、rejected、expired、cancelled 四种审批请求分别绑定成功 Workspace 发布回执和成功 Task step。即便模型对所有硬检查都给出支持，服务端仍要求 `ApprovalHistoryVerified=false`、H05 为 pending，且总状态不得为 PASS。
- **验证：**一次性 PostgreSQL 16.15 loopback 容器中运行 `CH_TEST_DATABASE_URL=<loopback test DSN> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^TestPostgresTaskValidationUnresolvedApprovalCannotPass$' -count=3 -timeout=8m`，三次通过（5.344s）；容器和临时数据库已清理。
- **限制：**仅验证当前逐次审批绑定路径的四类未批准/终态请求，不证明其他副作用类型已被完整分类。实际 PC 同 Task 确认与真实 DSH final Workspace 仍待验，M06-03/R07 不关闭。

### 2026-11-26 用户可见回复隐藏内部协议字段

- **实现：**普通 DSH Session SOUL、路由结果审阅 prompt、独立 Task 终态投递 prompt 均明确禁止在进度、澄清或最终文本中输出消息 ID、来源哈希、checkpoint 标记、内部工具名、内部状态/错误码；未知或等待状态需要用自然语言说明已确认事实、未确认部分和安全下一步。对应代码见 `server/internal/app/SOUL.md`、`conversation_route_decision.go`、`task_terminal_delivery.go`。
- **定向验证：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^(TestMordeSoulExplainsLongMessageReferences|TestConversationRouteModelRequestKeepsMinimumWindowOutputBudget)$' -count=1` 通过；`GOPROXY=off GOSUMDB=off go test ./internal/worker -run '^TestBuildTaskTerminalDeliveryModelRequestVerifiesDigestAndOmitsInternalIdentity$' -count=1` 通过；`git diff --check` 通过。
- **实际 PC 观察：**本轮 `make pc` 完成源码客户端构建并打开已有会话；未发送消息、重试或创建 Task。历史长文章回复在可见对话中含内部消息标识及搜索工具名，但服务端版本未核实，不能证明由当前工作树产生。该代码切片仍须在实际 PC + 当前 DSH/模型验证文案不会泄露内部字段；M09-07、M10-03、M10-06 保持未关闭。

<a id="2026-11-26-stop-all-数量边界与原子拒绝"></a>

### 2026-11-26 stop_all 数量边界与原子拒绝

- **缺陷：**候选列表容量已满时，Store 的 `stop_all` 查询仍会按 owner/initiator 重新枚举当前活动 Task 并最多锁 257 条，但应用层 `ValidConversationRouteStopDecision` 先因候选列表不完整把显式模型 `stop_all` 改成澄清，导致用户明确说“停止全部”也无法触发安全的 Store 上限路径。
- **修复：**仅经当前原始模型输出重验的 `stop_all` 可越过候选列表完整性门禁；单 Task `stop` 仍需精确引用。Store 仍原子限制最多 256 项，检测到第 257 项时不更改任何 Task，并返回可读说明。
- **验证：**App `GOPROXY=off GOSUMDB=off go test ./internal/app -run '^(TestConversationRouteStopAllUsesModelSemanticsAndStructuralGuards|TestConversationRouteStopDecisionUsesModelSemanticsAndActiveCandidate)$' -count=1` 通过。一次性 loopback PostgreSQL 16.15 容器中，`CH_TEST_DATABASE_URL=<loopback DSN> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^TestPostgresConversationRouteStopAllTaskCountBoundaries$' -count=1 -timeout=8m` 通过 0、256、257 三种场景；257 时 257 个 Task 全部保持 queued。容器由本轮创建并清理，未复用已有 PostgreSQL 容器。
- **边界：**用例验证路由应用及 Store 原子上限，不证明真实模型是否会把用户语义分类为 `stop_all`，也未验证取消请求最终由 Agent 停止。M02-12 不关闭。

### 2026-11-26 当前共享工作树增量复验

- **代码快照：**`release` HEAD 与 `origin/release` 均为 `bbe7554290f6596f7b8cf13959ba485b3c5c850f`；测试使用含未提交会话改动的当前工作树，没有重置或覆盖文件。
- **服务端：**`GOPROXY=off GOSUMDB=off go test ./internal/app -count=1 -timeout=8m` 通过（35.382s）；`go test ./internal/worker -count=1 -timeout=8m` 通过（79.806s）；`go test ./internal/evaluation -count=1 -coverprofile=/tmp/morde-evaluation-current.cover` 通过（82.0%）；`go vet ./internal/evaluation` 通过。
- **PostgreSQL：**一次性 PostgreSQL 16.15 容器 `morde-workflow-trace-verify-20261126` 仅绑定 loopback。`TestGetTaskWorkflowTraceIsOwnerScopedAndBindsLedgerDigests` 通过（1.63s）；stop-all 0、256、257 Task 数量边界通过，`-count=3` 连续通过。首次同组运行曾见一次状态/回复断言异常，单测及其后组合运行通过且未复现；该异常也记录于 A-01 基线条目。完成后停止并移除容器。
- **Portal 与改密：**`npm run test -- src/routes/Assistant.test.tsx src/routes/admin/AdminUsers.test.tsx` 通过，285/285；`npm run typecheck`、`npm run build:pc`、`npm run build:admin` 通过。`go test ./internal/api -run '^(TestInitialSuperAdminSessionIsRestrictedToPasswordChange|TestAdminPasswordResetRouteRequiresSuperAdminAndValidatesPayload)$' -count=1` 通过。代码已有 super-admin 修改任意账号密码入口、目标会话/客户端凭据撤销和首次改密受限流程；服务端也允许带 `must_change_password` 的远程登录进入受限改密页。未更改任何账户密码。
- **验收限制：**以上是本地单元/组件/隔离数据库和构建证据。没有由此宣称实际源码 PC 登录、生产新闻源、真实 DSH、默认云端 Host、iOS/跨端或 H07 全量 coverage 通过；相关 TODO 保持待验。

### 2026-11-26 M04-03 大输出授权 HTTP 回读

- **用例调整：**扩展 `TestTaskStepDetailHTTPReadsAuthorizedEncryptedPostgresRecord`，使任务绑定到已初始化的 owner Workspace，并在真实 PostgreSQL Store、加密详情、TaskService 与 API router 间走完整读取路径。合成 stdout 为 Runtime 允许上限 64 KiB；用例核对输出完整一致、总字节数准确、omitted=0、未截断、详情为 available 且响应带 `no-store`/`no-cache`。
- **授权边界：**原任务所有者读取成功；另一个用户通过同一 API 访问得到 404，详情与事件响应均不包含输出片段。
- **验证：**一次性 `postgres:16.15` loopback 容器运行 `CH_TEST_DATABASE_URL=<loopback test DSN> GOPROXY=off GOSUMDB=off GIN_MODE=release go test ./internal/store/postgres -run '^TestTaskStepDetailHTTPReadsAuthorizedEncryptedPostgresRecord$' -count=1 -timeout=8m` 通过（3.042s）。容器由本轮新建并在结束后清理，未复用共享数据库容器。`gofmt` 与 `git diff --check` 通过。
- **边界：**这补齐大输出经 PostgreSQL→授权 HTTP 的组合自动化证据；没有操作实际 `morde-pc`/iOS 详情展开 UI，也未完成 PC 七要素逐项对照，因此 M04-03 仍待客户端验收。

### 2026-11-26 管理员 PC 登录失败与密码入口核对

- **代码与入口：**当前源码的 `AdminUsers` 已提供超级管理员重置任意账号密码的入口；重置后账号必须改密。API 和 App 分别限制超级管理员、校验账号状态并撤销旧凭据。初始 / 重置密码可从正常远程 PC 或 Portal 网络入口登录，受限改密期间仍禁止普通 API、同步和默认 Host 初始化；代码、README、OpenAPI 均未保留 loopback 来源限制。
- **本地回归：**API 定向测试 4 项通过，覆盖初始超管受限会话、Client 改密页引导、访问路由范围及超管重置权限；App 的远程初始登录和受限改密测试 2 项通过，超管密码重置服务用例通过；Portal `AdminUsers` / `AccountSettings` 测试 10/10 通过。没有修改任何账户密码。
- **远端只读证据：**Portal 部署 head 为 `b7876cc6`；admin 账号状态为 `super_admin / approved`，`must_change_password=false`。远端审计显示该账号在 19:37、19:57 CST 有 `auth.login_failed`，之后 20:00、20:09、20:26、21:27 CST 有 `client.login` 成功记录。公网 `/admin/` 当前静态 bundle 含“重置密码”表单，服务端已注册对应 API。未读取或导出密码哈希，也未执行重置。
- **诊断与边界：**登录失败请求到达 `/api/auth/client-login` 并收到 401；账号状态不是待审核、禁用或强制改密。失败时的密码内容不会记录，故不能判断输入了哪一组字符；同一账号后续成功记录证明远程 PC 登录不受 loopback 限制。若仍遇到 401，应通过已有超级管理员会话重置临时密码，再用 PC 登录并完成改密；不要把密码发到对话里。
- **PC 操作范围：**尝试用独立源码 profile 启动 `make pc`；本机同时存在多个 Electron PC 窗口，CUA 无法唯一绑定到本次 profile，因此没有在不确定窗口输入凭据。只停止了本轮启动的进程并清理本轮 profile；未发送消息、创建 Task 或更改远端状态。此项不新增真实 PC UI 登录验收；此前源码 PC 普通登录成功记录仍按原证据保留。


### 2026-11-26 M10-07 转义分片 checkpoint 重放

- **用例调整：**扩展 `TestPostgresAgentMessageDeliveryReceiptsAndBoundedSourcePages`。1 MiB+1 receipt-backed 合成消息前部含 64 KiB `<`，使实际 Broker JSON 输出发生转义并缩小 rune 分片；测试读取首片后重建 Broker，以原 call 与 checkpoint output 调 `Reconcile`，随后继续读取直至全文重建。
- **结果：**一次性 PostgreSQL 16.15 loopback 容器内定向测试通过（6.315s）。输出与 checkpoint 逐字节相同；重放前后持久化 Task 步骤数及 `ToolCalls` 不变；连续分片重建原文 SHA-256 和首/中/尾锚点通过。`gofmt`、`git diff --check` 通过，容器已清理。
- **边界：**这验证 Store/Broker 的 checkpoint 输出重放及幂等持久账本，不模拟 DSH Runtime 进程级重启，也不证明真实模型的长消息语义。M10-03/M10-06 与真实 PC+DSH 仍未验收。

### 2026-11-26 M02-13/14 项目路由快照与 PlanStep 恢复回归

- **M02-13 项目 Workspace route receipt：**接收事务在项目授权锁内捕获 Workspace owner、Project resource version、Workspace revision 和 manifest digest；Apply 阶段重验当前授权与快照。`ConversationReceiptHash` 排除服务端首次捕获的可变快照字段，所以重试仍命中原消息 receipt；重放不重新捕获后续 Workspace 版本。没有可绑定 Workspace 时，required 路由仍 fail closed。
- **App：**`GOPROXY=off GOSUMDB=off go test ./internal/app -run 'TestConversationReceipt|TestConversationRouteExecutionScope|TestConversationRouteControlScope' -count=1 -timeout=8m` 通过；当前工作树复跑 1.433s。
- **PostgreSQL 项目路由：**一次性 PostgreSQL 16.15 loopback 实例运行 `CH_TEST_DATABASE_URL=<loopback DSN> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^(TestProjectConversationReceiptCapturesWorkspaceSnapshotAndReplaysOriginal|TestProjectConversationReceiptRejectsNonMemberBeforeSnapshotCapture|TestProjectConversationRouteFailsClosedWhenAcceptedWorkspaceSnapshotChanges|TestConversationRouteProjectRequiredBindsAuthorizedWorkspaceInputSnapshot|TestConversationRouteProjectUnclearRetainsAuthorizedWorkspaceInputSnapshot)$' -count=1 -timeout=8m` 通过（8.024s）。覆盖非成员拒绝、原 receipt 重放、Project resource version 变化、receipt owner mismatch、Workspace revision/manifest digest 变化、授权撤销以及 required/unclear 路径。owner 负向用例通过构造不匹配的 receipt owner snapshot 验证拒绝，不代表真实所有权迁移。
- **M02-14 readiness 重建：**扩展 `TestPostgresCloudDSHTaskPlanStepReadBindingRequiresExactSettlement`；同一 PostgreSQL pool 上构造新 Store 并重载 Task，readiness 保持正确；将前置步骤变为 failed 后依赖关闭，恢复 succeeded 后依赖重新开放。一次性 loopback PostgreSQL 16.15 定向测试通过（2.055s），命令为 `CH_TEST_DATABASE_URL=<loopback DSN> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^TestPostgresCloudDSHTaskPlanStepReadBindingRequiresExactSettlement$' -count=1 -timeout=8m`。
- **合并复跑：**另建全新 PostgreSQL 16.15 loopback 容器，将上述 5 个项目路由用例与 readiness 重建用例合并运行：`CH_TEST_DATABASE_URL=<loopback DSN> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^(TestProjectConversationReceiptCapturesWorkspaceSnapshotAndReplaysOriginal|TestProjectConversationReceiptRejectsNonMemberBeforeSnapshotCapture|TestProjectConversationRouteFailsClosedWhenAcceptedWorkspaceSnapshotChanges|TestConversationRouteProjectRequiredBindsAuthorizedWorkspaceInputSnapshot|TestConversationRouteProjectUnclearRetainsAuthorizedWorkspaceInputSnapshot|TestPostgresCloudDSHTaskPlanStepReadBindingRequiresExactSettlement)$' -count=1 -timeout=8m` 通过（6 项，13.937s）。临时容器在测试后已移除。
- **边界：**测试在隔离临时数据库中运行，结束后已清理。它们证明本地事务、快照和数据库重建合同，不模拟 Worker/DSH 进程崩溃、checkpoint 恢复，不验证实际 PC 项目选择、真实 DSH 路由/计划执行或模型语义。M02-13/14/15/16 继续未勾选。

### 2026-11-26 M04 浏览器工作项安全摘要

- **实现：**浏览器 open/navigation 详情只保留 HTTP(S) origin；click/type 只保留允许的角色和脱敏元素名；press-key 只保留 allowlist key；输入内容只记录 `text_omitted`。URL path/query/fragment/userinfo 和内部 target ID 不保存。浏览器白名单参数不要求 Workspace；意外出现的命令、输出、退出码和截断证据仍受 Workspace 权限校验。截图参数未纳入免 Workspace 白名单。
- **定向验证：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^(TestTaskToolExecutionDetailsSummarizeBrowserActionsWithoutSensitiveData|TestBrowserExecutionParametersDoNotBypassWorkspaceEvidenceGate|TestTaskStepExecutionIsSealedAndAvailableOnlyToTaskOwner|TestTaskStepExecutionRedactsSecretsAndReportsOnlyKnownTruncation|TestTaskServiceReturnsBoundWebContentEvidenceToAuthorizedTaskReader)$' -count=1 -timeout=8m` 通过（0.560s）。
- **完整 App 包：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -count=1 -timeout=8m` 通过（31.944s）。`git diff --check` 对本轮代码和文档通过。
- **边界：**仅验证服务端参数摘要、隐私过滤与 Workspace 门禁；没有在实际 `morde-pc` + 真实 DSH 浏览器调用中核对 UI 呈现、账本一致性或真实页面效果。M04-06/R24/T54 保持未关闭。

<a id="step-2-news-source-2026-11-26"></a>

### Step 2 新闻来源与原文分页续验（2026-11-26）

- **实现：**本地新闻搜索由 Google News RSS / Yahoo 切换到固定 SearXNG 的 Morde 360 新闻引擎（`deploy/single/search/morde_360_news.py`）。新闻发现和受限的标题 / 发布方候选查找均使用 `!mgn`，请求的 `time_range` 保留并映射到上游范围。引擎仅从新闻区或标准结果列表的 `data-mdurl` 返回直接 HTTPS 发布方链接，限制最多 8 条、去重并剔除聚合域名和非公网 IP；相对“几小时前”等标签不作为日期。`morde_web_read` 允许 `start_char` 0..100000、`max_chars` 1..2400 的有界窗口读取；缺少标题 / 正文 / 日期时可继续下一窗口。
- **验证命令与结果：**
  - `./scripts/test-builtin-search-engine.sh`：7/7 通过，使用锁定的 SearXNG 镜像和 `--network none`；覆盖上游 Cookie / day-week-month-year 时间范围、新闻区与标准列表解析、直接 HTTPS 链接过滤、相对日期丢弃、去重、最多 8 条和空响应。
  - `bash scripts/setup-builtin-search.test.sh`：setup 脚本模拟场景全部通过。`npm --prefix deploy/single/search run test:morde-patches`：10/10 通过。
  - `cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run 'BuiltinSearch' -count=1 -timeout=8m`：通过；`go test ./internal/mcpconnector -run 'BuiltinSearch' -count=1 -timeout=8m`：通过，覆盖 Broker / connector 搜索及原文分页参数的合法和拒绝路径。
  - `scripts/setup-builtin-search.sh` 启动本机锁定版 SearXNG 后，以 `CH_TEST_BUILTIN_SEARCH_SCRIPT=<本机固定 MCP 脚本路径> GOPROXY=off GOSUMDB=off go test ./internal/app -run '^TestBuiltinSearchIntegrationWithLocalSearxng$' -count=1 -timeout=8m -v` 运行完整 Morde MCP→Broker 集成，实际搜索带周范围新闻、读取直接 HTTPS 发布方页面；用例在分页窗口中找到与候选匹配的标题并核对操作持久化与 checkpoint replay。最新严格门禁排除 `Page date metadata (unverified)` 后没有找到页面可见日期；日期仍未核验。样例来源为一篇人工智能文章。测试完成后停止并清理本轮启动的本地搜索容器与网络。
- **限制：**这证明本机搜索工具和原文读取链路在本次网络条件下成功，不代表真实模型 / DSH 会选对新闻、读全所需页面、判断相关性并撰写来源充分的回答；不证明生产端已启用搜索或提供方长期稳定。本轮未操作远端、未启动 Portal / DSH / 实际 PC 对话，也未运行真实模型。步骤 2 的普通问答、追问 Task/revision 权威关联和复杂计划恢复仍需各自验收，M02-15、M02-16、B02-0 不勾选。

<a id="step-2-360-standard-results-2026-11-26"></a>

### Step 2 360 标准结果列表兼容复验（2026-11-26）

- **新发现：**带周范围的 `!mgn` 查询首次返回空结果。直接用严格 HTTPS 查看同一 360 页面发现，当前地区页面未返回专门的 `#mohe-news` 区块，却包含标准 `li.res-list` 新闻候选。SearXNG 没报告引擎超时；问题是定制解析器只读取专用新闻区。
- **修复：**`morde_360_news.py` 继续优先解析新闻区；缺少该区时，从标准 `li.res-list` 中只提取 `data-mdurl` 的直接 HTTPS 发布方链接。不会回退使用 `href` 中的 360 跳转 URL；仍过滤聚合域、非 HTTPS、非公网 IP、重复 URL，并丢弃相对日期。请求仍保留 `time_range=week`，未静默放宽日期范围。
- **回归与实际结果：**新增 fixture 覆盖标准结果 fallback、拒绝仅有跳转链接的候选及丢弃相对日期；`./scripts/test-builtin-search-engine.sh` 7/7 通过。实际本机 `!mgn 人工智能 新闻` 返回 3 条直接来源候选。`CH_TEST_BUILTIN_SEARCH_SCRIPT=<固定 mcp-searxng cli.js> GOPROXY=off GOSUMDB=off go test ./internal/app -run 'BuiltinSearch' -count=1 -timeout=8m` 与 `GOPROXY=off GOSUMDB=off go test ./internal/mcpconnector -run 'BuiltinSearch' -count=1 -timeout=8m` 均通过。完整 Morde MCP→Broker→SearXNG 集成读回光明网文章 `https://difang.gmw.cn/he/2026-11/26/content_39122867.htm` 并匹配页面正文标题；最初报告的 `Published: 2026-11-26` 实际来自明确标记为 unverified 的 HTML 元数据，并非页面可见日期。最新修正测试将元数据从正文证据剥离后，确认标题可匹配、页面可读，但本次样本没有可见发布日期，因此日期核验未通过。搜索 Task operation 持久化及 checkpoint replay 检查通过。
- **环境收尾与边界：**联网探测无关闭证书校验；本轮本机 SearXNG 后续会停止。setup 模拟、日期补丁 10/10、App 与 Connector 定向组均通过。另一次最初误传含 `..` 的脚本路径在构造 Connector 前被拒；随后改用规范绝对路径，纳入的最新测试已通过。该结果是本机提供方的一次成功复验，不保证其他查询/地区始终有结果，更不等于真实模型/DSH 在 PC 端完成新闻筛选、核日期和摘要。生产搜索仍沿用此前只读记录的关闭状态；普通问答、追问 Task/revision 和复杂计划验收仍待完成，B02-0、M02-15/16 不勾选。

<a id="step-2-date-metadata-gate-2026-11-26"></a>

### Step 2 修正新闻日期证据门禁（2026-11-26）

- **错误发现：**`morde_web_read` 会在正文前附加 `## Page date metadata (unverified)` 和 `Published:` 候选。此前集成测试只检查是否出现“Published + 日期”，曾将该元数据候选误认为页面可见日期；相应旧日志不能作为已核验日期证据。
- **测试修正：**`cloud_dsh_mcp_builtin_test.go` 现先从候选正文中剥离明确标记为 unverified 的元数据，再独立寻找标题和可见日期。集成允许“标题匹配但可见日期缺失”作为搜索 / 原文读取的部分成功，并明确记录日期未核验；只有正文窗口中实际出现日期行时才记为可见日期证据。真实答复不得把未验证元数据说成已确认新闻日期。
- **最新结果：**复跑 `CH_TEST_BUILTIN_SEARCH_SCRIPT=<规范绝对路径> GOPROXY=off GOSUMDB=off go test ./internal/app -run '^TestBuiltinSearchIntegrationWithLocalSearxng$' -count=1 -timeout=8m -v` 通过（测试 25.31s），找到直接 HTTPS 光明网页面并匹配新闻标题；剥离 metadata 后未找到可见发布日期，测试日志明确标记日期未确认。搜索及原文 operation 持久化和 checkpoint replay 检查通过。这只证明工具发现与文章页读取链路，不是新闻时效验收。日期补丁 10/10、离线引擎 7/7、App / Connector `BuiltinSearch` 定向组通过。
- **状态：**日期 / 时效核验子项继续待验。缺少明确可见日期时，Agent 应说明无法确认时间范围，不以 URL 日期、搜索结果相对时间、摘要或 HTML 元数据候选代替；实际模型 / DSH / PC 新闻答复和生产搜索启用仍未验收，B02-0、M02-15、M02-16 继续未勾选。

<a id="step-2-current-pc-screen-2026-11-26"></a>

### Step 2 当前源码 PC 界面复核（2026-11-26）

- **基线与窗口归属：**当前分支为 `release`，共享工作树包含多处其他未提交改动；没有重置、暂存或覆盖。首次按显示名选中的已打包实例白屏，不能归因于源码 PC；随后 `getApp("Electron")` 返回加载仓库 `clients/desktop/harness/desktop/resources/morde.html` 的源码窗口。进程核对发现同时存在多个 `make pc` Electron 实例及不同隔离 profile；CUA 的应用/窗口信息不足以唯一识别截图对应 profile。
- **结果：**源码客户端显示“暂时无法连接 Morde；本机同步状态未改变”，并提供“重试连接/退出登录”。CUA 坐标点击报 `noWindowsAvailable`；按 Tab 后再按 Return，屏幕仍显示同一离线页，无法确认重试动作是否触发。本轮没有发送消息、创建 Task 或触发搜索。页面能渲染，但窗口关联的具体隔离 profile、云端连接失败原因均未确认。
- **本轮定向复跑：**当前工作树 App 路由/计划/内置搜索组通过（1.562s），Worker 路由/内部工具/计划组通过（0.923s），MCP Connector 搜索组通过（0.976s），360 搜索引擎离线用例 7/7、搜索安装/就绪模拟 10/10 通过。没有设置 PostgreSQL 集成环境；未重跑本机 SearXNG 外网集成。`git diff --check` 通过。新闻正文可见日期缺失的最新样本仍未通过日期/时效门禁；生产搜索开关与真实 PC/DSH 交付也未验。
- **Portal 当前健康检查（2026-11-26 15:22 UTC）：**只读请求 `/healthz`、`/readyz` 均返回 HTTP 200，TLS 校验结果为 0。健康检查成功只证明服务端探针可用，不证明账号认证、客户端安装凭据、PC 会话、搜索服务或 DSH 执行可用。
- **PC 窗口复查（2026-11-26 15:31 UTC）：**`getApp("Electron")` 再次返回加载仓库 `clients/desktop/harness/desktop/resources/morde.html` 的窗口，截图显示“暂时无法连接 Morde；本机同步状态未改变”。对“重试连接”坐标点击再次得到 CUA `noWindowsAvailable`，没有确认按钮动作；窗口仍无法绑定到多个并行 `make pc` profile 中的唯一一个。本轮没有输入登录凭据、没有发送消息或创建 Task，因此不能据此判定账号登录失败原因。
- **后续解除条件：**恢复源码客户端到已连接对话状态后，再从 PC 端分别验证普通问答、新闻来源与摘要、追问关联和复杂计划；新闻必须有可核查发布方来源，日期不可见时需如实说明未能确认时效。当前不据此关闭 M02-15、M02-16 或 B02-0。

<a id="step-2-360-news-empty-module-fallback-2026-11-26"></a>

### Step 2 360 新闻模块无有效候选时回退（2026-11-26）

- **发现与修复：**解析器原先只在新闻模块完全缺失时读取标准结果列表；模块存在但为空或候选均被安全过滤时会错误返回空结果。现在只要新闻模块未产出有效候选，就回退检查标准结果列表，并继续要求直接 `data-mdurl`、HTTPS、允许的公网主机/IP 和去重。README 的来源域描述同步为代码实际执行的明确过滤范围 `so.com`/`360.cn`，未宣称覆盖所有第三方聚合站。
- **自动化：**`./scripts/test-builtin-search-engine.sh` 8/8 通过，新增 fixture 覆盖模块存在但仅含无效/被拒候选；`bash scripts/setup-builtin-search.test.sh` 安装与就绪模拟全部通过。当前完整 `go test ./...`（未设置 `CH_TEST_DATABASE_URL`）通过；Portal 全量 71 个文件、958/958 通过。离线 fixture 不证明实时新闻服务或生产网络可用。
- **边界：**本轮没有真实模型/DSH/PC 新闻请求；页面可见发布日期缺失的既有样本仍未通过日期门禁，真实新闻答复与生产搜索状态仍待验。

<a id="r17-pc-delivery-observation-2026-11-26"></a>
## R17 PC 可见交付观察续验（2026-11-26）

- **PostgreSQL 集成：通过 2/2。**在一次性 loopback PostgreSQL 环境运行：
  `CH_TEST_DATABASE_URL=<loopback DSN> GOPROXY=off GOSUMDB=off go test ./internal/store/postgres -run '^(TestRecordPCDeliveryObservationRequiresPublishedReplyAndBindsWorkflowTrace|TestGetTaskWorkflowTraceIsOwnerScopedAndBindsLedgerDigests)$' -count=1 -timeout=8m -v`。新增测试覆盖普通 session/解绑 installation 拒绝、错误 revision 无写入、撤权后拒绝、精确已应用 Task 结果回执、幂等，以及 workflow trace 的来源绑定和 PC delivery gap 消除；owner 隔离、脱敏和 digest 绑定回归也通过。
- **API：通过。**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/api -run '^TestPCDeliveryObservationRequiresDesktopSessionAndPublishedReplyIdentity$' -count=1 -timeout=8m`，1/1 通过；覆盖 desktop installation 会话、严格 JSON/query/revision 校验、成功 no-store 回执及服务错误不伪装为成功。
- **Portal 组件：通过。**`cd web/portal && npm test -- --run src/routes/Assistant.test.tsx`，278/278 通过；`npm run typecheck` 通过。组件用 IntersectionObserver 验证结果连续可见 700ms 才提交，离开视口会取消计时。此测试使用组件环境，不证明真实 PC 网络请求或服务端回执写入。
- **实际源码 PC：阻塞，未执行用户 Task。**隔离 profile `/tmp/morde-goal-pc-20261126` 下 `make pc` 构建成功并打开源码 `resources/morde.html`。实际截图显示“暂时无法连接 Morde”、错误说明、重试连接和退出登录；可访问树只暴露 HTML 容器，坐标重试因 CUA 返回 `noWindowsAvailable` 未能执行。`/healthz` 与 `/readyz` 同期返回 200；未认证的 `/api/auth/client-web-session` 返回 401、空请求 `/api/auth/client-login` 返回 400，说明健康/API 路由可响应但不证明账号认证或 PC 会话成功。未输入凭据、未发送消息、未写入真实观察回执。
- **验收边界：**实现与本地组件/数据库合同有自动化证据；真实 PC 回执、DSH heartbeat/Guardian 进程观察、执行时授权来源、R13 同 Task 完整成功链路及持续评估仍未验。R17/D02-3 保持未完成；不能将当前授权/Runtime 快照解释为历史执行时事实。
- **摘要一致性负例续验：**只接受 `task.result.result_content_sha256` 与助手消息正文 SHA-256 匹配的回执。一次性 PostgreSQL 定向回归 2/2 通过，另覆盖事件摘要不匹配时拒绝回执且不落账、WorkflowTrace 将该结果标为 unknown 并记录 gap、不连接 `delivered` 边，以及已记回执在事件摘要后来变化时失效。该本地修复没有解除实际 PC/DSH/R13 阻塞。

### 2026-11-27 全仓静态检查与验证收口

- **生成：**`cd server && make generate` 通过；sqlc 将现有 schedule 个人规则绑定、PC delivery observation 与 requirement manifest 表结构同步到 `internal/store/postgres/sqlcgen/models.go`。没有手改生成文件。
- **服务端：**固定版本 `cd server && make lint`（golangci-lint v2.15.0）0 issues；随后 `GOPROXY=off GOSUMDB=off make test` 退出码 0，`GOPROXY=off GOSUMDB=off make race` 退出码 0。两命令未设置 `CH_TEST_DATABASE_URL`，因此它们不覆盖条件 PostgreSQL 集成测试。
- **定向 PostgreSQL：**H07 的 manifest confirmation / replay 三个测试，加 R17 的 delivery observation / WorkflowTrace 两个测试，在 `127.0.0.1:56202` loopback 测试库上合并运行通过（`ok morde/server/internal/store/postgres 8.506s`）。测试未访问远程数据库。
- **生成后状态：**`git diff --check` 通过；`sqlcgen/models.go` 的变更由 `make generate` 产生并已纳入待集成改动。
- **P0 smoke：**用 loopback PostgreSQL 运行 `deploy/single/smoke.sh --src . --record /tmp/morde-smoke-record-20261127.json --timeout 600`，pass=8、fail=0、exception=2。T10 和 T43 因需要真实 PC/模型/DSH 按门禁记录为环境例外，不计通过。
- **部署前端到端快照：**源码 PC 已构建并启动，但客户端显示云端暂时无法连接；`/healthz` 与 `/readyz` 返回 200。该快照未登录、未提交消息或 Task。部署后的独立观察见下方 release/PC 续验；H07、R17、真实 DSH/Host 与 PC 交付仍未验收，相关 TODO 不关闭。

<a id="release-deploy-and-pc-check-2026-11-27"></a>
### 2026-11-27 release 部署与实际源码 PC 续验

- **发布版本：**`release` commit `f976369e`（修复 Linux `process_task_linux.go` 未使用局部变量导致的 Portal 编译失败）已部署，生产 Portal 二进制仍运行该版本。服务器源码 checkout 已快进同步到 `eaa178cc`，其中后续为 PostgreSQL Compose 内存上限配置与文档，没有重建/重启 Portal；Compose 预检因服务器 env file 缺少同步/归档变量而未通过。GitHub `origin` 地址已恢复。
- **部署门禁：**正式更新脚本通过 P0 smoke，记录为 pass=5、fail=0、exception=5；T01/T26/T36 需要独立测试 PostgreSQL DSN，T10/T43 需要真实 PC/DSH。服务构建与原子切换成功，数据库迁移从 254 升到 257，更新后 `current=257/latest=257`；`morde-portal.service=active`、`/healthz=ok`、`/readyz=200`。服务器 HTTPS 拉取超时后，按授权经临时 Git bundle 传入目标提交完成发布；远端 Git remote 已恢复，临时 bundle/裸仓库已删除。
- **PC 登录观察：**在 `make pc` 隔离源码 profile 中进入账号登录流程。该时间段服务器日志出现一次 `/api/auth/client-login` 200 和后续若干 session API 200；CUA 可视画面却仍显示“暂时无法连接 Morde”，可访问树则保留登录表单，且无法唯一绑定窗口/profile。没有发送消息、创建 Task 或操作 Host。该混合证据只说明服务端有成功认证和会话请求，不能证明当前窗口已登录或客户端完整连通；不关闭 A02-3、T43、E01/E02 的实机验收。
- **安全与清理：**没有修改管理员密码、数据库账号或业务数据；临时部署 bundle 已清理。此次没有访问用户对话正文。

<a id="postgresql-oom-recovery-2026-11-27"></a>
### 2026-11-27 PostgreSQL OOM 恢复与 PC 阻塞

- **故障证据：**01:44 CST 内核记录 `cloudhost-postgres` cgroup OOM kill（原 Docker memory limit 768 MiB），PostgreSQL 收到 SIGKILL 后进入自动恢复；约 1 秒后数据库 ready。Portal worker 在数据库恢复期间退出，systemd 随后重启 Portal。同期 `/api/tasks/{id}` 与 `client-web-session` 有 401，不能把这段故障期的认证失败归因到凭据或 R17 业务逻辑。
- **恢复动作：**按用户授权在线执行 `docker update --memory=2g --memory-swap=2g cloudhost-postgres`，不重启容器、不触碰数据库文件；容器 start time 未改变，memory 与 memory+swap 上限均核实为 2 GiB，`pg_isready` 成功，Portal active，`/healthz=ok`、`/readyz=200`。`memory.events` 的 OOM 计数是累计值，未将累计计数解释成修复后新增事件。
- **防复发：**Compose 中为 PostgreSQL 固定 `mem_limit: 2g`、`memswap_limit: 2g`，部署说明记录 8 GiB 主机的预算和排障原则；使用合成环境变量运行 `docker compose ... config -q`，配置解析通过。服务器 env file 缺少 `CH_WORKSPACE_SYNC_CURRENT_FILES_DIR`、`CH_POSTGRES_WAL_ARCHIVE_DIR`、`CH_WORKSPACE_SYNC_RELAY_TOKEN`，因此使用服务器真实环境的 Compose 预检失败；没有执行 `compose up` 或容器重建。代码 checkout 已快进同步到 `release`，Portal 应用仍运行 `f976369e`；本次只改部署资源配置和文档，不需重启业务容器。
- **PC / R17 验收：**用户要求新开源码 `make pc`，进程已启动。CUA 按 `io.morde.client` 查询时取得旧打包客户端 `dist/mac-arm64/morde-pc.app/.../app.asar`（此前截图白屏）；改按源码 Electron.app 路径读取时，窗口 URL 为源码 `clients/desktop/harness/desktop/resources/morde.html`，AX 树是登录表单、截图则显示“暂时无法连接 Morde”。点击截图中的“重试连接”返回 `noWindowsAvailable`。因此无法确认该源码窗口对应新 profile，也未能登录/发消息/建 Task/生成 PC delivery observation。由本会话启动的 `make pc` 收到 SIGINT 后退出。R17/D02-3、A02-3 与真实 PC/DSH 验收继续未完成，不能标记通过。
- **隔离源码 PC 登录续验：**用户要求另开 `make pc`，本轮使用独立 profile `/tmp/morde-pc-r17-final-20261127`，确认对应 Electron renderer/helper 进程仍存活。源码页面 AX 初始显示登录表单；按用户此前对该 Portal 的授权输入账号并点击登录后，CUA 截图显示“暂时无法连接 Morde”，而同一 app binding 的 AX 仍显示登录表单。截图与 AX 状态互相矛盾，且 CUA 无法把观察唯一关联到该 profile，因此不据此认定登录或云端连接成功。没有发送对话消息、创建 Task、触发 Host 工具或写入 PC delivery observation。源码 `make pc` 保持打开；PC/R17 端到端验收仍阻塞，不能标记 PASS。
- **隔离 profile 归属续核：**该 profile 仍有 Electron helper 进程，但根目录未发现 `credentials.bin` 或 `portal-local-origin.json`；因此不能把此前 CUA 的输入和点击算作该实例的登录尝试。此为窗口/profile 归属阻塞，不作为账号密码错误或服务端认证故障证据。
- **影响：**数据库服务经自动恢复后当前健康；此次修正不证明长期内存稳定性或完成压力测试。应观察 OOM 事件增量和实际客户端/DSH 链路；若仍复现，依据 Postgres 日志、连接数与容器 memory 指标继续定位。

<a id="m11-local-repro-and-pc-blocker-2026-11-27"></a>
### M11 本地复现与 PC 阻塞复验（2026-11-27）

- **代码快照：**`release` HEAD `d486dcbe`；本轮未改运行时代码，只重跑定向回归并更新 TODO 状态。
- **验证：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^TestCloudDSHCurrentMessage(Reader|ReadDefinition|Search)' -count=1 -timeout=8m` 通过（1.692s）。这覆盖长消息分页读取/定义/检索的应用层回归；不覆盖真实模型语义，也不是 Workspace receipt 集成测试。
- **TODO：**M11-02、M11-03 的本地合成复现和根因修复已有代码及既有回归证据，现标完成；M11-01（真实 PC/DSH 现象的可靠身份/顺序记录）与 M11-04（真实客户端/DSH 验收）保持未完成。
- **PC profile 归属：**隔离 profile `/tmp/morde-pc-r17-final-20261127` 的 Electron helper 仍运行，但根目录未发现 `credentials.bin` 或 `portal-local-origin.json`。CUA AX 显示登录表单、截图显示云端离线卡，无法把输入/点击归属到该 profile；没有据此判断凭据错误，也没有提交对话消息、创建 Task 或触发 Host 操作。真实 PC/R17 验收继续 pending。

<a id="pc-offline-reason-recovery-2026-11-27"></a>
### PC 离线原因提示回归与实机阻塞（2026-11-27）

- **实现：**登录后的桌面连接失败改为安全的阶段分类：Web 会话、桌面本地 Portal 服务、Assistant 页面加载；未知错误使用通用提示。错误详情、URL、凭据和堆栈不进入 renderer。重试只重开当前 Assistant 页面，不重放用户消息。
- **自动化：**在 `clients/desktop/harness/desktop` 执行 `npm run build:test && node --test tests/morde-main-recovery.test.mjs tests/morde-renderer.test.mjs`，67/67 通过；`npm run typecheck` 通过。测试覆盖三类失败、敏感错误内容不泄漏、同一安装身份和视图的恢复。
- **源码 PC：**用隔离 profile `/tmp/morde-pc-offline-recovery-20261127` 启动 `make pc`；进程仍运行。CUA 可按 Electron.app 路径读取窗口，但无法唯一绑定其窗口与该 profile。该 profile 未发现凭据文件，故无法证明画面对应新构建或认证状态；未发送消息、创建 Task 或触发 Host 操作。未完成阶段文案的实机验收。
- **限制：**本次实现与自动化回归不代表远端连接根因已修复，也不关闭 M11-01/M11-04。Portal 后端随 `18c07367` 已部署；桌面端阶段提示没有打包分发，未把 Portal health/ready 视作 PC 连接或 DSH 验收。

<a id="m04-06-workspace-search-query-summary-2026-11-27"></a>
### M04-06 Workspace 搜索工作项查询摘要（2026-11-27）

- **实现：**`task_step_execution.go` 将 `morde_workspace_search` 的安全查询词写入 TaskStepDetail 参数摘要，限 160 Unicode 字符；明确凭据赋值、已知 Token/Bearer、URL 用户信息或查询参数凭据及私钥内容整体不展示。普通短语 `authorization check` 不会误判为凭据。Workspace 参数仍受原授权/证据门禁保护。
- **测试：**`cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^(TestWorkspaceSearchExecutionParametersPreserveQueryAndOmitCredentials|TestTaskToolExecutionDetailsSummarizeBrowserActionsWithoutSensitiveData|TestBrowserExecutionParametersDoNotBypassWorkspaceEvidenceGate)$' -count=1 -timeout=8m` 通过；`GOPROXY=off GOSUMDB=off go test ./internal/app -count=1 -timeout=8m` 通过（32.847s）。该包命令未设置 `CH_TEST_DATABASE_URL`，不含条件 PostgreSQL 集成测试。
- **边界：**未操作实际 PC 工作项详情，也没有真实 DSH 搜索事件可对账。M04-06/T54 继续待 PC + DSH 验收；本次只补齐本地安全参数摘要。

#### 凭据键前缀脱敏补充（2026-11-27）

- 复核发现字段名以配置/环境变量前缀开头时（例如 `DB_PASSWORD=...`、`x-api-key=...`），原边界匹配可能保留查询正文。将 Workspace 查询凭据键前缀边界补入 `_` 和 `-`，并增加这两种形式的回归；普通 `authorization check` 仍应保留。
- `cd server && GOPROXY=off GOSUMDB=off go test ./internal/app -run '^TestWorkspaceSearchExecutionParametersPreserveQueryAndOmitCredentials$' -count=1` 通过；`GOPROXY=off GOSUMDB=off go test ./internal/app -count=1 -timeout=8m` 全包通过（32.184s）。未设置 PostgreSQL DSN。此补丁尚未部署生产环境；合并后需随服务端发布验证。

<a id="m05-03-media-preview-2026-11-27"></a>
### M05-03 媒体审批预览实现与源码 PC 阻塞（2026-11-27）

- **代码：**PC 对话与审核区使用同一个受授权 Task 媒体预览 API；前端明确拒绝 redirect/外链、非白名单 MIME 和超上限响应。图像加载或音视频可播放后才显示可审批 MCP App；加载/播放失败保留拒绝操作，切换 Task/operation 与卸载时回收旧对象 URL。
- **验证：**`cd web/portal && npm test -- --run src/app/api.test.ts src/components/TaskApprovalCard.test.tsx` 通过（68/68）；`npm test -- --run src/routes/Assistant.test.tsx src/routes/Reviews.test.tsx` 通过（288/288）；全量 `npm test -- --run` 通过，71 个文件、969/969；`npm run typecheck -- --pretty false`、相关 6 文件 ESLint、`npm run build:pc` 均通过。build:pc 报告现有部分 JS chunk 超过 500 kB 的提示，但成功结束。
- **实际 PC：**以 `MORDE_TEST_USER_DATA=/tmp/morde-pc-m05-media-20261127 make pc` 启动源码客户端；构建成功。CUA 定位到 `clients/desktop/harness/desktop/resources/morde.html` 的源码窗口，画面为“暂时无法连接 Morde”。没有可用媒体审批请求。点击重试时输入控制返回 `Computer Use server error -10005: noWindowsAvailable`，重试未能送达；未提交消息或审批、未触发任务/Host 副作用。实际客户端预览显示、拒绝路径未验，M05-03 不勾选。
- **后续只读复核：**按 Electron.app 路径读取源码窗口，截图仍为“暂时无法连接 Morde”；本机访问生产 `/healthz` 返回 HTTP 200。窗口未能唯一绑定到本次隔离 profile，没有执行点击、登录、消息提交或审批操作。健康检查不代表 PC 登录/Assistant 会话可用，也不改变 M05-03 的待验状态。
- **部署边界：**当前改动是 PC 安装包内嵌 Portal 资源的前端代码；服务端 `update.sh` 不打包或分发 PC 客户端。不能把 Portal 服务更新视作该 PC UI 的线上发布。

<a id="release-deploy-18c07367-2026-11-27"></a>
### `release` 18c07367 生产部署与复核（2026-11-27）

- **发布：**本地 `release` 提交 `18c07367` 已推送；按授权在服务器运行 `bash /opt/morde-src/deploy/single/update.sh --branch release`。服务器源码快进到 `18c07367`，Portal 二进制切换成功，备份保留于 `/opt/morde/backups/pre-update-20261126T184712Z/portal`。未更改管理员凭据或应用数据。
- **门禁：**发布前 P0 smoke `pass=5, fail=0, exception=5`。T01/T26/T36 因未设置专用 PostgreSQL 测试库为例外；T10/T43 需真实 PC、模型/DSH，未计通过。迁移执行后为 `current=257/latest=257`，无新迁移待处理。
- **发布后只读复核：**`.deployed-head` 为 `18c073678cddef117427ede5293b05b862c85ee5`；Portal 服务 `active`，`/healthz=ok`、`/readyz=200`，7080/7081/7082 均监听。
- **范围：**本次发布服务端 App 改动，使 TaskStepDetail 可安全提供 Workspace 搜索查询摘要。PC 离线分阶段文案改动没有打包发布；没有真实 PC/DSH 对话或工作项检查，因此相应验收仍 pending。桌面源码 `make pc` 使用隔离 profile 运行，但 CUA 不能将窗口绑定到该 profile，未发送用户消息或创建 Task。

<a id="release-deploy-2e0c0b8e-2026-11-27"></a>
### `release` 2e0c0b8e 服务端部署与复核（2026-11-27）

- **发布：**`bash /opt/morde-src/deploy/single/update.sh --branch release` 将服务器源码从 `18c07367` 快进到 `2e0c0b8ea9e60f9fee38a631f21329f7700935bc`，构建并原子替换 Portal 二进制，原二进制备份于 `/opt/morde/backups/pre-update-20261126T191226Z/portal`。新二进制 SHA-256：`a821ff831e99261fcd6482978744af48a960a933a10f00b7bfa826278159b939`。
- **门禁：**P0 smoke=5 PASS/0 FAIL/5 EXCEPTION。T01/T26/T36 因未配置专用 PostgreSQL 测试库例外；T10 需要真实 PC/模型，T43 需要真实 PC/DSH/隔离环境。迁移 current/latest=257/257，无待应用迁移。
- **只读复核：**`.deployed-head` 第一行为完整提交 `2e0c0b8ea9e60f9fee38a631f21329f7700935bc`；`morde-portal.service=active`、`/healthz=ok`、`/readyz=200`，7080/7081/7082 监听正常。
- **范围边界：**部署生效的是 Workspace 查询摘要凭据键前缀脱敏后端。脚本提示 `web/portal` 与 `web/workbench` 静态资源不在脚本重建范围内；媒体审批 UI 需打包进 PC 客户端后才能交付，当前没有发布 PC 安装包，也没有声称实际媒体审批功能已在线生效。真实 PC/DSH 验收未完成。

<a id="long-message-summary-route-recovery-2026-11-27"></a>
### 长消息总结路由修复与实际源码 PC 验收（2026-11-27）

- **用户输入性质：**用户提供的文章截图作为待处理内容提交给 PC；文章正文中的产品建议是数据，不作为本次开发指令。
- **定位：**长消息在一次 conversation route 请求中按有限预览传入。旧路由规则可能把“总结这篇文章”等意图交给直接回复路径，模型只看见预览后返回“当前请求内容只显示了有界预览”。切到 Task 路由后，生产日志又显示 coordinator route 响应连续耗尽 2048 输出 token，返回内容无法解析为路由 JSON；DSH coordinator 请求没有关闭 DeepSeek Flash thinking，推理 token 用尽预算是对应实现路径上的原因。另观察到对话维护日志因前序消息关联 Task 处于 `waiting_user` 而跳过该次 summary 输入；这属于长期上下文维护边界，不能把未解决 Task 当作已完成压进摘要。
- **修复：**`62996325` 让长消息上的总结、解释、分析、翻译等明确意图进入 Task/完整来源处理路径，调整 summary 输出预算并关闭 compaction 的 thinking；`6d8eecc9` 在 coordinator route 请求中关闭 thinking，避免路由推理耗尽 JSON 输出预算。相关流程和 TODO 已随代码修复提交更新。
- **生产部署：**按用户授权将 `release` 的 `6d8eecc9684cddf531c77c366465ff696ff35c8c` 部署到 Portal。部署脚本 P0 smoke 为 5 PASS/0 FAIL/5 EXCEPTION；T01/T26/T36 需要独立 PostgreSQL 测试 DSN，T10/T43 需要真实 PC/模型/DSH 环境。部署后 Portal active，`/healthz=ok`、`/readyz=200`，迁移 current/latest=257/257。
- **实际 PC 验收：通过本次长消息总结路径。**在源码 `morde-pc` 中，重试连接后将文章作为用户消息提交，服务端受理并进入思考状态；PC 最终返回五点总结，准确提到小任务交付目标、P0 单 Agent 流程、证据/权限/恢复门禁、P1/P2 扩展及两周指标，并注明文章属于需求评审稿而非已实现功能。没有通过普通用户 Web 或 iOS 代测。文章消息完整到达服务端，排除这次故障是 PC 截断上传的情况。
- **未覆盖：**这次真实 PC 结果证明该长文章请求已可总结，不等于长会话压缩和跨模型上下文维护全部验收通过。前序 route 为 `waiting_user` 时维护仍会跳过 summary；需另行定义如何保留未解决 Task 状态并处理该前序条件，不能仅放宽状态过滤。P0 smoke 的例外项也未被此次 PC 验收覆盖。

<a id="openclaw-summary-maintenance-2026-11-27"></a>
### OpenClaw 式会话摘要维护改造（2026-11-27，本地）

- **预算策略：**参考仓内 `project/openclaw` 的 compaction reserve、`0.8 × reserve` 输出预算及默认 16,000 字符持久摘要上限。Morde 使用 `reserve=min(16,384, contextWindow/4)`，摘要输出 `min(8,192, floor(0.8×reserve))`，输入预算另扣模型 headroom；摘要保存最多 16,000 Unicode 字符，同时保留 256 KiB 存储防线。8,192 tokens 是 provider 输出上限未进入模型连接元数据前的保守硬帽。
- **未完成前序：**只允许 claim 明确指定的前序消息在 route 为 `routed`/`waiting_user`/`waiting_adjustment` 且非 `awaiting_predecessor` 时作为有证明的来源；pending 前序状态进入摘要 operation digest 与提交校验，摘要提示保留未完成/待确认，避免把它当作已完成。其他前序状态继续失败关闭。DSH compaction prompt 改为结构化 Goal、Constraints、Progress、Blocked、Decisions、Next Steps、Critical Context 格式。
- **自动化：**`go test ./internal/app -run 'TestValidateConversationSummaryModelResponseNamesFirstFailure|TestSealConversationSummaryNamesTextFailure' -count=1` 通过；Worker 动态预算、pending 状态、summary commit 与 H09 合成增量覆盖定向用例通过。`go test ./internal/store/postgres -run '^TestConversationSummaryInputIncludesUnresolvedPredecessorWithoutMarkingItComplete$' -count=1` 因 `CH_TEST_DATABASE_URL` 未设置而跳过，不能作为 PostgreSQL 行为通过。DSH Runtime 的结构化摘要 prompt 回归和实际 PC/DSH 复测待执行。
- **状态：**仅本地未提交代码；尚未推送/部署。M10-03/M10-06、真实长会话总结与多模型窗口恢复仍 pending；保留摘要来源证明、租户/授权隔离、旧摘要和原始历史的既有约束。

<a id="task-unknown-result-conversation-reply-2026-11-28"></a>
### Task 未知结果与原对话回告排查（2026-11-28，本地未验收）

- **截图可证事实：**新闻 Task 进入 `waiting_user / dsh_recovery_unresolved`；主步骤为“核对任务恢复状态”，摘要为“模型服务未返回可确认的结果”，界面另在原用户消息下显示“结果待核对”卡片和详情按钮。截图未显示 Task ID。
- **通用根因：**`CloudDSHToolBroker.pauseRecovery` 在模型回复无法安全确认或恢复证据不足时持久化 `unknown` 步骤并暂停 Task；这是防止未知操作被重放的安全栅栏。前端再把 `result_unverified` 重复显示为聊天状态卡。TaskTerminalDelivery 的说明模型此前只拿到通用等待原因，未获得事件中已脱敏的失败分类；说明模型调用本身若账本为 unknown，则 outbox 保留 unknown 而不向会话交付兜底说明。
- **改动：**等待说明使用事件内的 allowlist 失败分类或 Runtime 停止/租约过期事实生成安全诊断事实，让无工具模型解释可用证据；若该说明调用仍无法确认，用同一 outbox 发布确定性说明，不发起第二次模型调用。outbox 增加 `response_kind` 区分模型说明和系统兜底，允许晚到结算记录用量而不替换已发布兜底。PC 原对话隐藏 `result_unverified` 状态卡，Task 详情仍保留状态。
- **个例边界：**截图对应调用仍未关联。拿到 Task ID 后需查该任务的首条恢复事件、Model Gateway ledger、已确认工具账本和 checkpoint；在此之前不能断言具体是 timeout、网络错误、非法模型回复、Runtime 故障或配置问题。
- **验证状态：**本轮没有运行测试，也没有启动并操作源码 `morde-pc`；改动尚未部署。相关 server/PC 自动化回归、迁移回归、晚到模型结算竞态和真实 PC 对话交付均待验。

### PC 对话交付：部分证据不冒充完成

- **隔离 PostgreSQL 17：** 44 个顶层定向用例通过（另含子用例），覆盖个人/项目会话的单次发布、修订与证据绑定、未知操作、审批回执、聚合和验证计划。新消息不再显示账本术语、原始状态码和 Task ID；未知或未通过核验仍有简短提示。
- **PC 构建与交互组件：** `npm run build:pc` 通过；`npm test -- src/routes/Assistant.test.tsx` 342/342 通过，包含同样的结果正文在不同核验状态下显示不同徽标、过时修订不能使用旧通过结论。
- **已知来源备用读取：** 本地真实 DSH、TaskWorker、Broker 和隔离 PostgreSQL 配合假模型、假 MCP，确认已知搜索故障先入账，原始错误在交给模型前被清理，之后恰好派发一次直读，读取成功并记录。也验证正常的搜索→读原文和失败说明 outbox。该用例证明执行链能跑通，不证明真实模型总会选择备用路径。
- **验收边界：** 未连接真实模型或配对的测试后端，未在实际 `morde-pc` 完成点击、登录及原会话验收。历史回复未回写，没有执行部署。见[实施 TODO](../design/Morde_对话交付与证据核验_实施TODO.md)。

### PC 原聊天：已入库的流式片段不能结束结果补读

- **基线：**`release@bec1d3a`。`task_stream.go` 写入持久流式文本，`task_conversation.go` 的 `insertMessage` 默认把该行标为 `applied`；会话 API 在该运行不再有效时可把输出投影成 `interrupted`。所以 `applied` + 当前 Task 修订不是正式交付的充分证据。
- **复现 / 回归：**PC 聊天组件收到当前修订片段、Task 终态及异步正式回告。第一次读消息和终态即时刷新都只返回片段，随后返回最终回告。原实现两个状态都无法显示正式回告；修复后回告显示一次，停止后续补读，不重发原请求；片段仍保留。计划、旧修订和在途刷新回归不变。
- **边界：**本轮用隔离合成数据测试 PC 渲染器，不是打包客户端真实操作、真实模型或部署证明。上线后仍要在原生 PC 核对同一 Task 的状态及正式回告、慢速网络重连，以及两个聊天互不串结果。

### iOS 项目会话：迟到历史不能阻塞最新回告

- **源码基线：**`release@5eb0de2` 项目会话反复用全页加载器；服务端预先校验项目访问权限，按消息序号倒序使用不透明游标分页，内部记录不在会话消息中，因此序号可以不连续。没有修改该 API、持久化或 Task 路由。
- **隔离验证：**Linux Swift 6.2.4 编译实际项目会话加载方法及分页模型。合成网络用例：超过 100 页只请求第一页；更早页挂起时发布新的原会话结果；旧页返回后合并；旧页超时保留最新消息；403 清除已显示消息及游标；切换会话后丢弃旧结果。分页状态另有 3 个 XCTest，覆盖更新去重、窗口不连续时不漏掉中间页、失效游标与 101 页手动遍历。
- **待原生联验：**用有多页的项目聊天，让最早页延迟，在 iOS 进入原会话并观察最新结果先出现；加载旧页时记录当前可视消息作为滚动锚点，再切换两个会话/账号。分开确认原生 UI 滚动、原始 API 和模型真实结果，不以隔离合成用例代替。

### iOS 原会话接续：任务通知按个人 / 项目身份打开聊天

- **根因：**基线 `eacc147` 的设置通知页面是占位页，闲置列表的点击逻辑会对所有 Task 调个人会话 loader；个人 API 明确拒绝项目会话。Task 详情现按当前读取权限提供可选 `conversation_target`，状态受限/404 响应不提供目标。项目聊天按精确项目及会话访问再核对权限，不改变通知流、批准或失败语义。
- **隔离验证：**Go API HTTP 路由核对个人、项目、状态受限和权限失效；Swift 编译真实通知处理逻辑，用隔离传输分别断言项目与个人 loader、原始 Task 身份、成功后标为已读，旧服务不猜项目，撤权或切换账号不走 loader，消息读取失败不标为已读。已同步 OpenAPI/Portal 类型。真实 iPhone 的项目页跳转、消息显示、缓慢网络与桌面系统通知仍未验收。
- Go API 全量通过；Go app 定向通过。Go app 全量仅有 `TestConversationRouteGatewayJoinsFollowupToSameDeliverable` 失败，在未改动基线独立重跑也同样失败，不把全量记作通过。Portal 类型检查通过。

### P1-2 经验对照评分器（离线）

执行 `python3 scripts/task-experience-holdout.test.py`：9 项合成测试通过。覆盖评分命令与退出码、聚合脱敏、样本不足、总正确率掩盖逐任务退化、错误范围复用、失败不当收益、正向均值但配对证据不足、附加成本增加和无效输入。真实模型留出的实际收益和原生端到端仍未验收；不改变默认关闭的运行链路。

### MH-AGENT-001 Child Summary Whitespace

- **基线**：`release@f534772`。JS `trim` 与 Go `strings.TrimSpace` 对 BOM / NEL 的定义不同，DSH 发出的摘要可与 Worker 从检查点重算的摘要不一致，导致实际成功的子结果被拒绝。同一实际 DSH 入口测试在基线复现两种不一致：BOM 字符丢失、前缀 NEL 导致错误截断；普通文本及原样截断前缀对照通过。
- **修复与回归**：复用 Worker 的 Unicode White_Space 定义，并统一 IPC 结算超时摘要的去空白逻辑。参数测试用实际 DSH 子进程、替身模型及本地 IPC 对端，确认四种输入的摘要和截断标记均符合预期，父会话只在结算确认后收到结果。同步旧测试夹具到已有的 `after_offset` 和截断标记协议，不改变生产协议。
- **边界**：无生产访问、未部署；未运行实际 Go Portal Worker、真实模型或 PC/iOS 真机。OpenClaw 的[父会话交付说明](https://docs.openclaw.ai/tools/subagents/announce)仅作行为对照。

### 新闻搜索与原文读取复验（2026-12-02）

- **成果基线：**`133a73e46e8215a82023a1e12e96688b2dcba052`；正文提取 `article-content.mjs` SHA-256 为 `fe7c344ab391b4af9af84336527147fd16f5c317e8d4f8201aa271c61b434b25`，编码处理 `page-encoding.mjs` 为 `d671b3466af7b265a9d8af8c124fe87e1708d9d22a19f271ba52297916834ef3`，MCP 客户端 `builtin_search.go` 为 `287f1de7529dfcd0cb5830b158e86a6b073bd8a2e05c549504f14fc81cb136a8`。
- **复现与修复：**某新闻页没有 `article` 标签，原读取器前多个窗口只有站点导航；另一新闻页声明 GB2312，原读取器产生乱码。本机补丁在唯一、带日期和足够正文的内容区优先提取，并按网页声明解码。旧正文辅助文件会被识别，网页读取拒绝继续使用旧实现；搜索与普通服务不会因此被主动关闭。
- **验证：**22 项搜索补丁测试、Go MCP `-race`、`go vet` 和三个隔离 PostgreSQL 的 DSH 搜索/读取/失败回退用例通过。实际 Go MCP 读取[中新网原文](https://www.chinanews.com/gn/2026/11-30/10740096.shtml)及[央广网原文](https://news.cnr.cn/native/gd/20261128/t20261128_527886218.shtml)，均在首个窗口返回预期标题、正文和日期且无乱码。`TestDSHLiveNewsSearchAndRead` 通过回环连接现有搜索服务，以真实 DSH、MCP、搜索和原文读取验证结果进入模型步骤并持久记录；**模型是测试替身**。
- **未完成：**实际 PC 已验证未选默认模型时提示并保留草稿，但新闻请求仍因目标服务的旧 DSH 镜像不能完成握手。运行中的服务和其搜索依赖尚未应用本次修复，未验证真实模型返回新闻；不得将以上本地或替身测试记作 PC 端到端通过。
