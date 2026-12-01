# Morde 复刻 Muse：最终流程与开发设计

> 本文是 Harness 的精简总览：上半部分描述当前源码流程，下半部分列出 Muse 体验差距和实施入口。Muse 内部未被逆向材料证实的机制不作事实陈述。
>
> **源码基线：**本轮 PC 交互移植开工时 HEAD `8c87122f`；本地存在未提交候选改动。图中“代码接入”表示有对应源码路径，不代表已部署或端到端验收通过。逐项进度以[实施任务总大纲](实施任务TODO/00-总大纲.md)、分步 TODO 和[PC 交互移植 TODO](<design/Muse Desktop PC交互移植实施任务TODO（Morde审查修订版）.md>)为准。
>
> **对话计划增量（2026-11-29）：**本地 `release@db4d6a6b` 已接入路由短计划、首次 Task 启动时持久写入 `task_start_plan`、旧客户端兼容投影及 PC/iOS 类型识别；Go、PostgreSQL 和 Portal 有定向自动化通过。此增量尚未推送或部署，真实 PC/DSH/iOS 交互待验；详细范围与限制见[个人 Agent 对话实施清单](design/Morde_个人Agent对话_实施TODO_精简版.md)。

**iOS 项目会话增量：**最新页与按需历史分开，历史网络延迟不应阻塞原会话的新结果；应用内 Task 通知从当前授权的 Task 详情确认个人或项目会话，再读取原聊天。隔离 Go/Swift 已验证，原生 UI 接续待验。

**跨端名称增量：** PC 和 iOS 从同一 Task 投影读取可选名称，原始目标及任务 ID 独立；名称不参与任务执行、修订或停止决策。Swift 数据模型定向回归通过，PC / iOS 同会话续接待实机验收。

**对话交付增量：** 执行结束、回告发布、独立核验分别呈现；客户端不把已经入库的流式或中断片段当作最终回告；直接读取已知且授权的公开来源，核验缺失时不把首页内容或执行终态标成完成。聊天只保留结论以及必要、易懂的状态提醒，内部账本留在任务记录。实施与 PC 待验项见[对话交付与证据核验 TODO](design/Morde_对话交付与证据核验_实施TODO.md)。

**个人 Agent 实施增量（基线 `release@f028a1f`）：** 按 [Muse 参考设计的实施 TODO](design/Morde_个人Agent_实施任务TODO.md) 优先跑通已有链路。图中工具执行（04）继续使用 Broker 和原 DSH：已知且授权的来源直接读；一般发现请求遇到固定搜索连接器确认的干净空结果时，仅允许在原两次上限内改写一次查询，不把空响应当作来源证据。检查点恢复（03）、当前修订交付（05/06）与问答接续（07a）仍走既有机制，记录组件/实端验证的区别，不先造活动面板（07b）或启用长期经验（10）。

**整份个人 Agent TODO 续轮：** 03/05 将已确认的停止单独写回原对话，即使待处理的修改还没执行；不放行旧修订的结果。06 PC/iOS 在连接恢复后对仍可见的最终消息补报回执，不把失败回执当作用户看到。07a 在原聊天解释需要补充或确认的动作；08 不把未知结果包装成成功。09 只对显式绑定的周频字段检查按独立证据报告变化；明确选择 ISO 日期时，独立核实的前后日期和同源 HTTPS 站点可一起回到原聊天；10 经验先使用默认未接入的离线引用目录，用独立留出的配对评分器复核实际收益；通过评分只代表可人工审查，不会改变运行时开关。分项验证见 [实施 TODO](design/Morde_个人Agent_实施任务TODO.md)，原生双端和真实模型验收不替代。

**Muse 必要功能补齐：** [实施 TODO](design/Morde_Muse功能差距_实施任务TODO.md) 跟踪远程通知、原聊天交付、只读连接器、长期目标和可控记忆。站内通知仍是事实来源；iOS 系统推送是默认关闭的外部传输，唤醒后重新验证任务版本与权限。GitHub 仅支持获准仓库的只读连接；经验自动复用仍未进入正式对话。使用隔离 PostgreSQL、替身服务与端侧回归逐项验证，未部署，也未用组件测试替代原生双端验收。

**计划停止与继续：** 调度仍用已有 DSH 工具和任务停止队列。停用只影响未来运行；显式取消还需要工具或 PC 提供已观察的当前运行 ID，服务端与计划版本一起校验后原子写入。当前运行换了或正在提交结果时返回冲突，不自动重试，不在尚未停止时回报完成。见 [D07 执行记录](验证记录/Morde_Muse必要功能_执行记录.md#d07安全停用并处置当前运行)。

**输入附件路由：** 消息声明的附件全部落到授权范围且绑定后才可路由。分类器只拿到存在与数量，不读取文件字节，也不直接给出文件结论；阅读走同一原消息绑定的 DSH 附件工具，页码以可审计的页面材料为准。见 [F01 执行记录](验证记录/Morde_Muse必要功能_执行记录.md#f01原生-pc-双-pdf-附件)。

**已确认预算拒绝的回告：** 07 原会话交付在当前授权的 Task 已记录可信派发前预算拒绝时，直接经既有 outbox 发布预算停点，不再依赖解释模型；任务详情保留已有记录，不把部分进展或外部独立评分当完成。隔离 PG 定向通过，原生 PC/iOS 与原 G04 完整交付待验。见[个人 Agent 实施 TODO](design/Morde_个人Agent对话_实施TODO_精简版.md)。

**首条结果与独立核验：** 原会话先交付结果时，若同一结果确有独立核验在途，明确说明尚未完成核验；如果核验先结束则据真实结论回告。迟到结论仍沿用既有唯一来源。没有当前绑定证据时不提示正在核验。原生客户端与完整验收仍待覆盖。

## Morde Harness 总览 · 收件到交付

**首批交付流程开工评审（2026-11-30）。** 图中的 03、04/05、06、07 分别承担任务恢复、工具执行、候选核验与原会话回告。首批用“含糊需求变成可评审改动”和“真实缺陷从复现到验证”检验这条链。新增设计约定了离线等待何时唤醒、失败后怎样选下一步、改要求何时生效，以及进度追问与终稿同时到达时怎样交付。[决策顺序](design/Morde-Harness-能力设计与开工评审.md#decision-on-resume) · [原会话发布](design/Morde-Harness-能力设计与开工评审.md#publication-race) · [首批实施 TODO](design/Morde-Harness-首批两条交付流程实施TODO.md)

**首批交付实现进展（2026-12-01）。** A01 的 Task plan/Brief 已可保存入口、四类 UI 状态和证据等级、可逆假设/回退方案及影响交付的决定；同一 Task 修订中的 `design_review_only` 会在 Broker 拦住写操作。它们仍是模型提交且可省略的计划字段，不证明原话或实际界面观察。A02 服务端已接入当前候选的客户端观察 API、证据绑定与 Review replay；PC 任务侧栏已移除技术验收表单及其历史展示入口，已保存的观察仍在服务端；新观察会在同一 Store 事务锁定对应 Review，失效活动 generation 并排回 pending，使新 claim 的 replay 包含观察；已 reviewed 的正式结果保持终态，后到的客户端观察仍是独立未验证陈述，不能替代可信 Runner 或更新正式回告。隔离 PostgreSQL 回归覆盖 pending/processing 竞态、旧 claim fencing、幂等重放和 reviewed 终态。本机合成候选在实际 PC 中验证了无该表单及保留候选状态，真实 C07 候选交互仍待验。B01 已将已批准的仓库限定 Issue/commit/tree/source 读取持久化为可重验基线回执；完整未截断源码树与固定 Workspace revision 核对一致后才认定源副本一致；除逐文件远读，也可用本地 blob 与重建 Git 树 SHA-1 对照已批准的根树，回执区分证明方法和实际远读。项目读取窗口重验授权；匹配后 Runtime 可固定独立只读 baseline view。B02 根据当前必需计划检查和候选中新增或修改的单个 Go 回归测试，在唯一当前 B01 pin 与最终候选之间构造有界只读测试 overlay；两侧强制重新执行并绑定测试、快照、授权和 Runner 身份。Store 复核来源与配对，缺失或冲突仍为 pending。隔离 PostgreSQL fixture 和本机 Linux bubblewrap/cgroup 合成红绿运行已通过；这只能证明该测试的运行事实，不能代替独立业务评审。B01 的真实 GitHub 授权任务及完整源码匹配、B02 的真实任务配对/独立留出/Review/API 呈现和两条流程签收仍待做，见[首批实施 TODO](design/Morde-Harness-首批两条交付流程实施TODO.md)与[执行记录](验证记录/Morde-Harness-首批两条交付流程执行记录.md)。

**附件要求协议（2026-12-01）。** DSH Runtime 的 start/resume 校验现接受 Go 已绑定的当前及上一修订附件要求来源，仍严格检查附件标识、页码、读取调用与摘要；不改变服务端的来源和授权校验。Runtime 全量测试通过，真实 Worker 与 PC 的附件交办仍待验。[记录](验证记录/Morde-Harness-首批两条交付流程执行记录.md)

**工作方法与信任（2026-12-01）。** 结合公开方法提炼为可核验结果、适合 Morde 的工作方法和易于 Agent 使用且受约束的系统；不直接照搬外部工作流。现有 DSH 按需读取产品改动及缺陷修复方法，缺陷流程以先复现、再修复、跑回归为目标；证据绑定最终候选，原会话说明已修改、已验证和未验证。Skill 的可读性与配对测试回执不证明真实模型遵循方法、修前已复现或覆盖全部业务语义，真实双流程及方法效果仍按 [S08](design/Morde-Harness-首批两条交付流程实施TODO.md) 验收。

```mermaid
flowchart TD
  subgraph client[用户端]
    P["PC / iOS<br/>读取同一 Task 标识与可选名称<br/>发送消息、查看进度与结果；实机待验"]
  end

  subgraph intake[Harness 收件与路由]
    I["01 收件 + 10 上下文<br/>代码接入：消息身份、幂等、附件/长文来源、授权历史"]
    R{"02 结构化路由<br/>代码接入，真实复杂意图待验"}
    A["路由应用门禁<br/>代码接入：身份、授权、Task 候选、修订与范围<br/>join 只接受可加入且授权一致的请求"]
  end

  subgraph execute[Task 与 DSH 执行]
    C["02 / 03 Task Worker + DSH 主 Agent<br/>唯一 Agent Runtime，按需 brief / 计划 / 依赖<br/>子会话摘要与服务端校验一致，真实并发汇总待验"]
    B["04 / 05 Tool Broker 与操作账本<br/>代码接入：白名单、授权、预算、Workspace / MCP / Host<br/>审批同显于对话和审核列表，批准后重验；真实 PC 闭环待验"]
  end

  subgraph finish[验证与交付]
    V["06 验证复核<br/>A02 新观察会失效活动 Review；已 reviewed 结果保持终态<br/>客户端陈述仍未验证；B01/B02 真实来源、配对与 runner 仍待验"]
    Q["07 / 09 原会话交付<br/>直接回复、进度、结果、失败/取消或待对账<br/>回执重连补报；iOS 可选系统提醒，原生双端待验"]
  end

  P --> I --> R
  R -->|reply / status / clarify / stop；或已记录的路由失败| Q
  R -->|new / join / update / steer| A
  A -->|Task 已通过准入| C
  C <-->|DSH 工具请求、有限搜索、审批恢复或未知状态对账| B
  C -->|按任务要求验证| V
  V -->|PASS / FAIL / pending| Q
  C -->|结果、部分完成、失败、取消或等待| Q
  Q -->|呈现在原会话| P
```

**图例：**“代码接入”表示源代码落点存在，“待验”表示真实 PC/DSH 交互链路尚无完整证据，“待补”表示关键验证证据本身缺失。箭头表示可能的数据流，不代表每条消息都经过全部节点。步骤号对应下方 11 步表。分类、DSH 和必要的终态说明调用共用 Model Gateway；该网关不是另一个 Agent Runtime。PC 文件夹同步是独立的用户手动单向路径，授权 Workspace 的读取仍经 Broker；细节见[步骤 04](实施任务TODO/04-工具执行与工作项.md)。所有公开网页搜索和页面读取都由 DSH Task Agent 在授权工具范围内执行、核验并综合回答；路由层不直接返回原始网页工具结果。实际搜索服务可用性与模型执行仍待验。

**路由动作**包括 `reply`、`status`、`new`、`join`、`update`、`steer`、`stop`、`stop_all` 和 `clarify`。公开网页搜索/页面读取会转交 DSH Task Agent；旧式 `tool` 输出只有在上下文完整且参数有效时才会被提升为 Task，否则要求澄清。分类服务失败或返回无效结果时先保留原消息并持久记录；只有确认可安全重试时才重新处理。

**模型预算状态（2026-11-28）：** B02 能力元数据与当前源码 PC 本地构建已通过；本轮 PC 的测试门户会话无法续期，代理隧道后的上游探测超时，真实目录读写仍未验。锁定 DSH 已接入 opt-in 的逐次预算请求钩子与 Worker/Runtime 计划协议；预算账本、单次 plan 和基于精确并发限额的容量等待由服务端 PostgreSQL 路径实现。等待事务持久化 Task/Agent/call/checkpoint fence 并清除 lease；reconciler 核对旧 Agent stop receipt 后重新检查额度并唤醒或安全暂停。恢复 attempt 持久化独立的 DSH frame ID 与 ledger call ID。migration 00270 按 `BudgetCallID` 保存首次容量等待时间和 deadline：单次调用最多等待 5 分钟，同一调用 requeue 后不会重置；成功 prepare 与 inactive Task 清理会删除 marker。migration 00272 为有效 FIFO waiter 保留一个后续账户并发槽，普通新请求不能插队占用；waiter 成功 prepare 后清除 claim，过期等待不占槽。动态 PG 用例证明策略与项目费率改变后会丢弃旧计划、按当前值重算，容量唤醒后也会按当前费率重新定价。migration 00273 与现有管理员未知用量页面支持自适应 Task overage 核对：管理员提交供应商证据和确认用量后，账户/项目账本按实际用量结算并保留审计；这不增加预算，也不恢复丢失回复，当前仅完成本地代码验证。另有 B05 的 40,000 signed-cap 本地链路，验证 DSH final frame、PG reservation 与 fake provider HTTP 一致；旧路径 cap 保持；Portal planner bootstrap 与 exact-route 资格门控已接入，但部署配置为 false；共享 endpoint resolver 会按当前 exact route/version 清除过期的输出/上下文目录值。B06 本地已增加有界长正文传输：fake SSE 512 KiB、PostgreSQL durable delta 超过旧 32 KiB、2 MiB 累计上限与超限拒绝均有定向验证；助手正文持久化上限为 2 MiB、delta 不超过 32 KiB、DSH frame 不超过 4 MiB，Task 模型总时限 10 分钟且正文空闲时限 60 秒。这些是假 provider/本地 PG 证据，不代表真实 provider 或 PC 已验；测试 PC 会话无法续期，实际刷新重连交付仍待验，B05/B06 不勾选。Worker plan binding、ModelGateway reservation、响应密封/回放均验证 prepare ledger ID 与最终 DSH frame ID；本地 DSH runtime → PostgreSQL → ModelGateway → fake HTTP 整链通过，确认一个 3,072 cap、8/6 usage 入账，settled replay 后 provider 仍仅被调用一次；timeout、503、派发后 cancel 均阻止同键二次派发。另有真实锁定 DSH + Worker 子进程在 DB 派发提交后、fake HTTP 前被 SIGKILL 的用例：恢复标记 ledger 为 `unknown`，相同调用 replay 被拒绝且 HTTP 仍为 0。它不代表运行中的 Portal 二进制或真实 provider 已验。Portal bootstrap 已接入但部署配置为 false，发送上限未改变。完整状态与验证命令见[模型预算自适应实施 TODO](../design/Morde-模型生成预算自适应实施任务todo清单文档.md)。

B03 另实现默认关闭的 Task-only 影子路径：用只读 repeatable-read PG 快照计算账户、Task 和项目额度余量，不写/释放 reservation、不改 Task、不调整 provider cap；unknown limit 保持未知。精确 HTTPS 路由和采样率由配置控制，trace 记录 route fingerprint、策略版本、候选预算与 provider 用量，低基数 metrics 不带 route/version label；Gateway tests 证明 cap、账本 reserve/dispatch 和返回值与影子关闭时一致。shadow resource ceiling 已与 adaptive 协议上限统一，并以 40,000 token 目标验证可预演高于旧 32,768 边界的计划，同时保持 live legacy cap 不变；`content_filtered` 失败类别也保留在低基数指标中。当前可按子 Agent、工具步骤与根 Agent 无工具结构识别阶段；根阶段记为 root_text_only，不表示语义上的短答或长答；Task 侧 summary/long_form/text_continuation 元数据仍未接入，且没有生产采样和真实流量质量/首字延迟对照，影子配置保持关闭。PG trigger 和合成传输错误验证事务回滚、settled replay no-duplicate 与 unknown/no-replay；另有锁定 DSH + Worker 子进程在派发提交后、fake HTTP 前被 SIGKILL 的本地恢复用例，不是 Portal 二进制或真实 provider 验收。该 dispatch trigger 目前只覆盖 Store 事务边界，通过 `Gateway.Complete` 注入并断言 provider HTTP=0 的联合用例仍待补。migration 00272 的 FIFO slot claim 与动态策略/费率重算定向 PG 用例通过；migration 00273 的管理员 overage 核对/结算本地 PG 与 API/UI 定向验证通过，长期/高并发公平性、部署后供应商账单流程仍待验。Portal bootstrap 已接入但部署 admission 关闭，生产模型请求仍走现有上限；生产策略、真实 provider 计费和影子核验通过前不开放 cap，当前发送上限未改变。完整状态与验证命令见[模型预算自适应实施 TODO](../design/Morde-模型生成预算自适应实施任务todo清单文档.md)。

**模型截断与有限续写状态（2026-11-28）：** 自适应签约 Task 才能把“已知用量 + provider 明确 `length` + 无工具调用的纯文本”密封保存并映射为 DSH `max-tokens`。DSH 通过 `agent/turn-stopping` 在原会话最多排两次续写，每次新 turn 重新请求预算计划；已确认前文保留在请求上下文。模型派发前发现新用户消息时跳过续写；派发后新消息由 delivery-version fence 丢弃旧结果并随后处理，provider 可能已收到那次在途请求。恢复时重排已持久化的续写 inbox；若同时有较新的用户输入，则移除旧续写并先处理新输入，不追加通用 recovery prompt。Responses 在提供方确认输出上限且该回合含工具时舍弃整个不可执行的批次，保留已知用量，按截断失败结算且不发布半成品。带工具请求、过滤、超时、取消或未知用量不会自动续写，两次后仍截断则以部分失败状态返回。锁定 DSH Runtime、Worker、应用层和隔离 PostgreSQL 自动化验证通过；全套 Runtime 298/298 通过，含续写入队后崩溃并恢复的用例。B07 的本地实现已完成，整体仍受 B05/B06 和 PC 刷新/重连验收门禁限制。planner bootstrap 已接入但部署关闭，普通与旧 Task cap 未改变。状态和验证证据见[模型预算自适应实施 TODO](../design/Morde-模型生成预算自适应实施任务todo清单文档.md) 第 19 节。

**受限调研与结果交付输出补强（2026-11-30）：** 参考 [OpenClaw 输出配置](https://docs.openclaw.ai/concepts/model-providers/quick-rules)及[有限恢复](https://docs.openclaw.ai/concepts/agent-loop)。已核实模型和上下文的只读网页研究按 Task 容量调整旧路径的起始输出；不全局打开预算自适应，不改变 Task 累计额度。结果复核使用有界的 JSON 输出并独立校验，单源结构故障沿原事务交付已完成正文，模型内容过滤不走原样兜底。未签约根 Task 遇到可信、带用量、纯文本 `length` 可从会话记录恢复一次；未知用量、内容过滤和不完整工具参数不触发恢复。完整验收仍见[精简 TODO](design/Morde_个人Agent对话_实施TODO_精简版.md)，仅验证的范围标为完成。

**显式无 Task 长回复状态（2026-11-28）：** personal/project 会话消息通过 `response_mode=long_form` 在分类模型前分流，短答仍走原快路径；长回复使用已验证的模型上下文窗/输出上限和当前 route 账本，发起一次无工具、纯文本请求，最长 4 分钟。取消标记持久化，迟到结果受状态 fence 约束；明确 `length` 时只保存并展示部分结果，未知用量不报成功。每条无 Task 回复先限制为一次 provider 调用，避免在没有持久化回复级累计预算/调用数之前自动叠加预留；用户可在新消息中决定是否续问。Portal 已有模式切换、纯文本约束和取消状态。当前源码 `make pc` 构建、启动成功；实际客户端点击重试并等待 15 秒仍显示云端会话无法续期，未进入助手页面。`/healthz` HTTPS 请求 8 秒超时，SSH TCP 可达但 banner exchange 超时；因此 PC 消息/取消/刷新重连、真实 provider 与生产账单尚未验收。Go app/API/Worker、隔离 PostgreSQL 定向测试及 Portal 364 项测试/类型检查通过；未调用真实 provider、未部署。B08 本地实现已完成但整体验收未通过。状态和验证证据见[模型预算自适应实施 TODO](../design/Morde-模型生成预算自适应实施任务todo清单文档.md) 第 21 节。

**按图执行时的关键分支：**

- 普通问答、进度、澄清和停止可直接回到对话；复杂工作才通过准入后建立或修订 Task。合并只发生在 prior request 明确 `joinable` 且作用范围与授权匹配时。
- Broker 负责工具准入、审批绑定、操作记录和结果对账。结果未知时先恢复/核对，不盲目重放；审批决定返回后重新检查当前授权和版本。
- 验证是按任务要求执行的门，不是每条普通对话都要跑测试。缺少 runner 实际清单或覆盖范围证据时，结果保持 pending；不能把命令成功或摘要当成完整覆盖证明。
- 超长消息的 receipt/reference 保留原文身份；预览或摘要不能证明模型已读取全文。实际理解范围要以授权来源读取及模型结果核验。

## 四层与代码落点

| 层 | 当前实现 | 与 Muse 体验的主要差距 |
|---|---|---|
| **L1 路由** | Agent 输出结构化动作；代码校验消息身份、任务引用、控制范围、授权、修订和幂等。支持直接回复、状态、任务新建/关联/修改/停止和澄清；公开网页搜索与读取由 DSH Task Agent 完成。 | 真实 PC + 模型下的复杂意图、追问和新闻请求仍需验证；分类失败虽会保留消息并可安全重试，用户端失败体验仍要实测。 |
| **L2 合并** | 仅对显式 `joinable` 的先前请求开放加入；同一执行范围、控制范围、授权及其他关键输入需匹配。可将同一工作的补充消息纳入 Task。 | 主题相似不能作为合并依据；需要继续验收并发消息、不同授权/项目和独立请求不会误合并。 |
| **L3 Task** | Task 保存目标、brief/计划、步骤、依赖、修订、工具调用和结果；复杂任务按需使用计划，不要求普通问答创建 Task。 | 部分计划与验证门禁仍在收口；计划完整不代表执行完成，缺少真实结果时不能提前报成功。 |
| **L4 协调** | Task Worker 驱动 DSH 会话；DSH 子会话树支持按需委派、依赖和结果回传。DSH 是唯一 Agent Runtime。 | 代码有子会话和恢复路径，但真实 PC + DSH 的并行执行、阻塞恢复及主 Agent 汇总尚未完整验收。独立的“每目标 watch-loop”不视为已实现。 |

## 11 步现状与实施入口

| 步骤 | 当前代码边界与待补体验 | 实施任务 |
|---|---|---|
| <a id="step-01"></a>**01 收件与会话** | 消息持久化/幂等：[conversation_message_routing.go](../../../server/internal/store/postgres/conversation_message_routing.go)；PC 发件箱与分块：[message-outbox.ts](../../../web/portal/src/app/message-outbox.ts)、[message-upload.ts](../../../web/portal/src/app/message-upload.ts)。跨端接续和断线恢复仍需端到端核验。 | [01 TODO](实施任务TODO/01-收件与会话.md) |
| <a id="step-02"></a>**02 意图路由与任务拆分** | 结构化动作：[conversation_route_decision.go](../../../server/internal/app/conversation_route_decision.go)；消费与失败记录：[conversation_route_worker.go](../../../server/internal/worker/conversation_route_worker.go)；任务应用校验：[conversation_route_actions.go](../../../server/internal/store/postgres/conversation_route_actions.go)。真实复杂意图、新闻来源与追问绑定继续待验。 | [02 TODO](实施任务TODO/02-意图路由与任务拆分.md) |
| <a id="step-03"></a>**03 并发与协调** | [task_worker.go](../../../server/internal/worker/task_worker.go)、[cloud_dsh_session_tree.go](../../../server/internal/worker/cloud_dsh_session_tree.go)、[agent_sessions.go](../../../server/internal/app/agent_sessions.go)。实际并发、结果汇总和恢复闭环待验。 | [03 TODO](实施任务TODO/03-并发派发与协调.md) |
| <a id="step-04"></a>**04 工具与工作项** | 工具准入与账本：[cloud_dsh_tool_broker.go](../../../server/internal/app/cloud_dsh_tool_broker.go)；只读查询：[conversation_route_internal_tool_executor.go](../../../server/internal/worker/conversation_route_internal_tool_executor.go)；PC 同步入口：[morde-main.ts](../../../clients/desktop/harness/desktop/src/morde-main.ts)。真实工具/云电脑结果、同步冲突及 PC 体验待验。 | [04 TODO](实施任务TODO/04-工具执行与工作项.md) |
| <a id="step-05"></a>**05 授权与审批** | [task_approvals.go](../../../server/internal/app/task_approvals.go)、[TaskApprovalCard.tsx](../../../web/portal/src/components/TaskApprovalCard.tsx)、[Reviews.tsx](../../../web/portal/src/routes/Reviews.tsx)。撤权、过期、重连后的真实 PC 闭环待验。任务动态只展示工作信息，不承担审批。 | [05 TODO](实施任务TODO/05-审批.md) |
| <a id="step-06"></a>**06 验证** | [task_validation_review_worker.go](../../../server/internal/worker/task_validation_review_worker.go) 负责复核检查回执、范围和版本栅栏。缺少 runner 实际 package/test inventory 或实际覆盖证明时，H07 必须保持 pending。 | [06 TODO](实施任务TODO/06-验证.md) |
| <a id="step-07"></a>**07 交付与提问** | [task_terminal_delivery_worker.go](../../../server/internal/worker/task_terminal_delivery_worker.go) 读取成功、失败、取消和部分等待事实并发布到原会话。未知恢复状态会把服务端 allowlist 诊断事实交给无工具说明模型；说明模型也无法确认时，同一 outbox 持久化一条确定性说明，且晚到模型结果不能覆盖或重复发布。现有记录无法确定中断原因时，说明会同时讲明原因未知、上一步是否完成也无法确认。 唯一已完成来源的会话合并回合若输出形状无效，可保留原 Task 结果；发布仍原子核对当前身份/修订和结果验证，多源不使用该兜底。 若网关确认输出上限使本批工具被舍弃，只说明这一批未执行，并与之前已结案的只读调用分开，不宣称来源已核实。PC 自然语言仍待实机验收。 | [07 TODO](实施任务TODO/07-交付与提问.md) |
| <a id="step-08"></a>**08 记忆与纠正** | [cloud_dsh_history_tools.go](../../../server/internal/app/cloud_dsh_history_tools.go)、[conversation_summary_maintenance.go](../../../server/internal/worker/conversation_summary_maintenance.go)。授权历史检索和摘要维护有代码；跨会话使用、撤权与长期语义仍需真实体验验收。 | [08 TODO](实施任务TODO/08-记忆与纠正沉淀.md) |
| <a id="step-09"></a>**09 失败、限流与恢复** | [cloud_dsh_tool_broker.go](../../../server/internal/app/cloud_dsh_tool_broker.go)、[conversation_message_retry.go](../../../server/internal/app/conversation_message_retry.go)、[task_terminal_delivery_worker.go](../../../server/internal/worker/task_terminal_delivery_worker.go)。模型请求无法确认时先尝试已有的受控恢复路径；未能安全恢复则暂停，保留失败分类，禁止盲目重放未知工具操作。只读模型恢复绑定 checkpoint 与工具集；恢复重放开始前发现新的 follow-up/steer 输入时会拒绝按旧 checkpoint 自动重放。恢复模型已运行期间收到 steer 时，交付新输入并用“重新评估当前任务”的提示取代旧结果。回告模型失败时向原会话交付安全的系统说明；具体事故原因仍需关联任务事件与模型账本。 | [09 TODO](实施任务TODO/09-失败限流与恢复.md) |
| <a id="step-10"></a>**10 上下文管理** | 收件：[conversation_message_upload.go](../../../server/internal/app/conversation_message_upload.go)；路由引用：[conversation_route_decision.go](../../../server/internal/app/conversation_route_decision.go)；DSH 引用与摘要：[engine.mjs](../../../runtime/morde-cloud-runtime/src/engine.mjs)。长文接收不代表模型完整读懂；超长语义与跨窗口追问仍待验。 | [10 TODO](实施任务TODO/10-上下文管理.md) |
| <a id="step-11"></a>**11 Bug 处理** | 复现、定位、修复、按需回归和如实记录是开发方法，不是每条用户任务都必须经过的产品步骤。 | [11 TODO](实施任务TODO/11-Bug发现与处理.md) |

## 与 Muse 体验对齐时不能越过的边界

- 普通问答直接在对话中回复；公开网页搜索和页面读取由 DSH Task Agent 执行并综合来源；其他复杂工作按范围创建或关联 Task。 已持久标记的窄网页研究主任务对官方 DeepSeek Flash 的旧 1,024 token 上限使用非思考模式，不扩累计预算；网页评估须给出实际可查来源并标注未验证项。
- 只有明确可加入且范围、授权一致时才合并；合并运行不算任务失败。独立目标不能因主题相似而合并。
- Worker 领取 Task 不等于 DSH 接活。PC 等待启动时只显示状态，真实确认与计划由服务端持久化；同步启动不能确认时，回告只说明该执行尝试未派发模型或工具。
- 工具调用先经过 Morde Broker 的身份、权限、范围、审批、预算和操作记录检查。批准后再次校验当前授权与版本。 普通任务同一 DSH 轮次内，已成功或尚未结算的完全相同内置网页搜索会在派发前跳过，不占新的工具额度；所有实际工具调用仍经过 Broker。不同参数、新轮次、已确认失败后的重试不受此规则限制。
- 用户审批在对话 MCP App 和审核列表中呈现同一请求；任务动态是只读进度与工作项。
- 成功、失败、取消、待用户输入和结果未知必须区分。结果未知先恢复或对账；无可信验证证据时标记待验证，不能报 PASS。
- 长输入需保留原文身份与来源。摘要或预览不能代替未读取的原文；模型窗口/预算不足时须明确说明覆盖范围。
- 代码与自动化测试不是 PC 用户验收。普通用户交互按项目约定使用源码 `morde-pc`；未能实测的路径标为待验。

## 当前优先收口项

1. 用源码 `morde-pc` 建立可复验的登录、同会话消息、进度和交付闭环；保留无法绑定到确定窗口/profile 的验收为未完成。
2. 打通真实新闻搜索配置与来源核验；上游不可达时不伪造结果、不关闭 TLS 验证，并让失败原因回到对话。
3. 补齐 H07 的实际 runner、测试清单与覆盖范围证据；没有这些证据时不把任务标为验证通过。
4. 完成真实 DSH 下的追问/任务关联、审批恢复、未知结果对账、长上下文理解、并发委派及默认 Workspace 同步验收。

## 并行任务与原聊天回告（2026-11-29）

原聊天中发起另一项独立任务，不应让先前已保存的失败说明消失。终态 outbox 只对服务端已验证的另一任务起始消息放行；无法归属的新消息、旧修订和失效授权继续按原围栏处理。回告与已发布标记仍在同一事务、重放不多发。验证范围与真实 PC 双 PDF 故障证据见[对话实施 TODO](design/Morde_个人Agent对话_实施TODO_精简版.md)。

## 澄清问题的可回答状态（2026-11-29）

只有当前任务修订上完整、待答且仍授权的问题才能在原聊天提交。新问题在持久化时给来源模型步骤和等待步骤绑定可信修订，避免有效问题错误显示为中断；既有未绑定步骤不回填。原生 PC 隔离验收已证明可提交并接回同一 Task 的唯一结果，实际部署及 iOS 仍待确认。

## 选中任务与模型前诊断（2026-11-29）

单任务停止依赖模型理解操作意图与服务端确认用户所选 Task 一致；不一致明确澄清，原授权及修订栅栏不变。DSH 在首个模型调用开始之前的失败通过既有 trace 附加固定阶段，区分收件、checkpoint、Runtime 回报等边界，不记录失败正文或改变恢复。原生 PC 合成搜索已验证一次交付与会话切换补读；真实网络重连及澄清仍未收口。见[精简实施 TODO](design/Morde_个人Agent对话_实施TODO_精简版.md)。

## 定时日期证据（2026-11-29）

长任务完成后，定时日期观察复用现有 Host 只读浏览器核验、调度基线、权限栅栏和原聊天回告。Host 将同源 HTTPS 页面之实际 HTTP 200 状态与唯一、格式合法的日期同时核对；错误页或未知响应不给日期证据，Portal 不更新已核实基线。原聊天发送已有的核实失败说明，不把错误页日期当变更；连续失败沿用去重。隔离 HTTPS 真浏览器与原聊天 PostgreSQL 回归分别验证；部署后的 Host → Portal → 原生 PC 整链仍待验。见 [D03/D08 实施 TODO](design/Morde_Muse功能差距_实施任务TODO.md) 和 [执行记录](验证记录/Morde_Muse必要功能_执行记录.md)。

## 任务详情活动记录实施状态（2026-11-29）

任务详情从已校验的 Task 计划事件和授权 DSH checkpoint 生成 Agent 活动记录，服务端 app/API 路由已接入，详情正文按 32 KiB 分页；投影明确区分 `reasoning`、`reasoning_summary` 与 Agent 发言，不直接暴露 checkpoint 中的工具调用 / 返回 block。稳定 Agent 显示名为 `MAIN` / `SUBAGENT NN`。子 Agent 摘要上限为 16,000 个 UTF-16 code units，另有 64 KiB 字节防线；不是 token 限制，完整结果由独立结果引用保留，旧 2,048 字节规则仅用于兼容检查。

2026-12-01 的 PC 交互约束：任务详情不再显示结果整理、验证依据或技术验收表单；Agent 发言作为“对话”工作项排列，点击后按授权读取详情，长内容可滚动并继续按页读取。不同来源按记录保存时间大致合并，各自保留来源内顺序；checkpoint 保存时间不是事件发生时间，跨来源先后不能当作精确执行顺序。已发布结果的依据在原会话中按需展开，任务候选差异可从会话“文件”入口查看。MCP 连接列表失败仅在打开相关工具入口或提交已选工具等使用场景提示，提示不占用对话输入框；未使用工具的普通聊天不因此弹错，已选工具和服务端授权校验保留。[PC 任务与验收](<design/Muse Desktop PC交互移植实施任务TODO（Morde审查修订版）.md#pc-interaction-contract>)

验证清单由 Harness 维护。PC 和 iOS 在原会话只提示需要用户决定的实际变更，说明原要求和拟议变更。重跑同一要求和修改验证方法不重复提问。服务端核对当前计划、授权和证据，允许符合条件的任务在用户离线时等待外部条件；能从可信来源延续的旧要求由 Agent 接手。证据不足时原会话说明已验证结果、剩余缺口或暂停原因，整体通过仍须独立核验。[本地验证记录](验证记录/Morde-Harness-首批两条交付流程执行记录.md#技术验证清单与必要业务确认--2026-12-01)

水位 `-1` 表示对应来源尚无已提交事件，`0` 是合法 DSH 事件序号；游标上限为 8,192 字节。2026-11-29 在隔离 profile 的本地 `morde-pc` 中实际发起合成任务并查看任务列表、详情、MAIN 工作项和恢复未知状态；iOS 原生模拟器随后查看同账号的同一 Task，跨端夹具确认状态一致。PC 的子 Agent、多页历史、无内容提示、刷新 / 重连和返回位置尚未全部在实际客户端验收，T07 的并发子 Agent、计划变更、权限失效、断网恢复及无重复执行综合场景也未完成。现状与缺口详见[任务详情工作记录需求](design/Morde_任务详情运行过程展示需求文档.md)及[Harness 可观测方案](design/Morde-Harness可观测系统设计方案.md)。

## 本轮结构化追问移植状态（2026-11-28）

M05–M07 已在本地代码中形成同一条持久化路径：`task.ClarificationRequest` 保存单题或结构化题组、稳定题目/选项 ID、版本与答案格式；PostgreSQL 写入时同步持久化 `answer_format` 并校验其与题组一致，`POST /api/v2/tasks/{id}/clarifications/{clarification_id}/responses` 将答复绑定请求版本和幂等键；`CloudDSHToolBroker` 在原 `ask_user` DSH 调用下创建或恢复待答项，答复返回时校验原 CallID、题组和版本。旧单题 schema 与旧 checkpoint 仍保留兼容；PG16 定向 E2E 已覆盖旧 checkpoint 恢复。PC 聊天气泡提供单选、多选、自填、可跳过和提交/冲突/失败/结果未知状态，侧栏仅展示只读详情。

没有直接加载上游 `dsh-tool-ask-user`：本地 DSH 版本没有 Morde 所需的结构化问答 provider seam；该插件通过 `ctx.userQuestions`/answerer 交互，无法替代 Morde 已持久化的 PG Request、原工具调用 ID 和恢复合同（参见 DSH [官方工具目录](https://github.com/deepseek-ai/deepseek-harness/blob/master/docs/tool-catalog.md) 和 [ask-user 插件源码](https://github.com/deepseek-ai/deepseek-harness/blob/master/packages/interaction/tool-ask-user/src/index.ts)）。实现只适配 Morde Broker，没有增加第二套 Agent Runtime，也没有调整 DSH 依赖/锁文件。仓库引用的 `docs/muse_docs/muse_steps/` 上游归档目录当前不存在；本节以本文件、设计方案和实际代码为准。

本地验证记录：M05 domain/app/API 包测试通过，结构化答复版本绑定、幂等和用户隔离 PostgreSQL 集成用例在隔离工作树通过；M06 DSH Runtime 全套 `node --test --test-concurrency=1 test/runtime.test.mjs` 通过 235/235。真实 `TaskWorker + DSH + CloudDSHToolBroker + PostgreSQL 16` 四项定向 E2E（Worker 重启、等待 Task 取消、双 Task 并发隔离、旧 checkpoint 兼容）4/4 通过；主恢复用例 `-count=3` 3/3，覆盖过期版本冲突、答复持久化/重排队、Worker 重启恢复原 session/CallID、一次 reconciliation 及 assistant message 和 `task.result` 各一次。全量 `go test ./internal/worker -count=1 -v` 499 PASS / 2 FAIL（345.612s）；失败在退出未知并行 suite 后单独重跑仍复现：`TestConversationSummaryDSHMainAndSideChatsContinueAfterLongHistoryRestart` summary version 2→3 不匹配，`TestCloudDSHModelBudgetPostgresHTTPWorkerProcessKilledBeforeProviderHTTP` stale recovery marked=0。M07 Portal 路由/API 定向组合测试 421/421 且 typecheck 通过；此前 Go app/API/worker 联测通过。上述为本地代码/隔离测试证据，不代表服务端已部署或真实 PC + DSH 跨端闭环已验；结构化追问仍列为真实 `morde-pc` 验收待办。

桌面通知增量（M10）已实现：所有任务通知和来源通知在各自插入事务内锁定同一账号的 sequence 行，再写通知并提交序号；增量读以该已提交顺序为准，不按时间戳排序。`GET /api/notifications/incremental` 首次无游标请求只建立基线、不回补历史；续页游标签名并绑定账号，30 天后过期，扫描会跨越已撤权的项目通知推进游标。为避免完成摘要进入 Electron 主进程，增量记录只返回通知 `id` 和 `kind`；现有站内列表和已读合同未变。隔离 PostgreSQL 16 集成测试通过 3 项，覆盖反向时间戳的双连接提交顺序、分页/断线续读、基线、过期重建、撤权过滤及 Task completed 通知。M11 的 Electron 轮询、默认关闭的按账号设置、凭据安全存储、去重、过期游标恢复与通用通知文案已接入；桌面逻辑 51/51、Portal 设置 3/3、类型检查和 desktop build 通过。签名 macOS 包的真实系统弹窗仍待验收。

## 本轮 Muse Desktop PC 交互移植状态（2026-11-28）

M01 活动折叠、M08 附件草稿拖放、M07 结构化追问卡片、M09a 语音取消和 M09b 默认关闭的真波形已在代码/自动化层实现；Portal 定向组合测试 421/421、Portal 类型检查通过。新增的超限合成图片用例确认 M08 的 picker/drop 两个入口给出同样的拒绝结果且不上传、不发送。M09b 设备电平未验：此前本机 macOS 会话报告未获麦克风权限，未接受系统权限提示。M01/M07/M08/M09a 的源码候选入口尚未完成真实 `morde-pc` 交互验收。

M02 长输出已有 opt-in Runtime/client sideband transport 和 Server 闭环：默认不发 capture descriptor；Shell 旧 `Operation.Result` 与执行次数保持不变。Broker/RuntimeToolExecutor 仅在显式开启时读取有界 spill；运行时重启对账同一 operation，不重跑命令。双独立 Go 测试进程模拟 Manager 所在进程在操作成功后退出并以新 generation 重开，验证 terminal operation 不重放且 volatile capture 不恢复；执行中的进程崩溃和部署 Host 仍待验。Shell stdout/stderr 在新结果落库及回给 DSH 前脱敏；捕获原始前缀只留请求内存，与 spill 合并后全流脱敏，再加密分页保存。M03 增加五类完整/截断/未记录/失败状态、授权分页 API/OpenAPI、Project 成员授权版本校验、原子收据及密文页、周期清理；不完整状态不返回字节。PG16 集成测试验证分页读回、跨用户拒绝、授权版本撤销、不完整状态仅元数据及过期清理。每账号最多保留 10,000 个 receipt/status，状态达到上限会淘汰最旧元数据。M04 PC 页面已实现 lazy page fetch、UTF-8/字节偏移验证、请求取消、状态提示和切账号清内容；Portal 自动化通过。

本次续做基线为本地 `release@79eb5c73`，当时 `origin/release@ee618bed`；代码实现已提交为本地 `release@09bbde23`，该分支还包含本任务之前的本地提交。OS macOS 27.0.1（Build 26A434，arm64），Morde PC `0.1.0` / Electron `44.7.0`。Portal 定向组合测试 421/421、Portal typecheck 通过；Desktop 全量 `npm test` 308/308 和 typecheck，以及之前记录的通知/桥接 51/51 通过。Go `internal/app`/`internal/api` 全量包测试通过；M02 Runtime Go、runtimeclient、HTTPS Runner、Broker/recovery 定向测试通过，DSH Runtime 235/235；PG16 输出捕获集成测试通过。Desktop 全量套件此前曾发现 Session mock 缺少 `setPermissionCheckHandler`，夹具补齐后 `morde-main-path` 2/2、`morde-main-recovery` 63/63 和全量套件通过。`MORDE_TEST_USER_DATA=/tmp/morde-pc-output-capture-acceptance make pc` 完成 Portal、Workbench、Desktop 构建并启动隔离用户目录的源码客户端；CUA 通过精确 Electron app path 检查了该候选 `morde-pc` 窗口的对话页。仅确认启动和渲染，尚未验证输出分页；停止该隔离实例时 Ctrl-C 返回 130。未向会话发送消息；未部署测试服务器或生产服务端更改。视觉规范文件 `docs/design/ice-cream-blue/morde-icecream-blue-ui-spec.html` 当前不存在，外观对照待核对。详情见[PC 交互移植 TODO 的 M12 记录](<design/Muse Desktop PC交互移植实施任务TODO（Morde审查修订版）.md>)。

2026-11-28 后续续验记录：本地 `release@abc4c90c`（从 `cf8fe5f1` 继续，macOS 27.0.1 arm64）。M02 RuntimeCore 独立进程重启定向测试通过；M04 合成分页 UI 用例 1/1；M07 DSH 初始请求去重/runtime 合同用例 2/2。PC `systemFetch` 仅对指定瞬时网络错误的 GET/HEAD 重试一次，登录 POST 不重放；Desktop `npm test` 309/309、`npm run build` 通过。当前源码 PC 实机未验：CUA `getState` 两次超时，源码 Electron.app 绑定也超时；未启动额外 Electron 实例、输入凭据、登录或访问服务端数据。测试机部署与 M07 临时 Task 额度调整仍待授权；真实 PC 活动折叠、Task 卡、文件拖放、语音/波形、通知、长输出尾标记及跨端完整 M12 验收均未通过，本地测试不计作实机证据。

### 2026-11-30 · Personal Agent 对话验收边界

已接管后进入用户等待的 PC Task 继续沿同一帐号、原会话/修订的一次补读，不凭状态捏造确认；定向组件 10 项通过。修订围栏的固定输入回归用真实 Node/隔离 PG 通过三次；审批过期及取消对工具派发的两个竞争顺序等隔离 PG 定向通过。当前源码原生 morde-pc 已登录隔离 Portal，在合成模型／工具下验证搜索与失败分支；真实供应商与部署联验、原生等待态事件竞态和图产物打开未在此范围，不勾总项。


### 2026-11-30 · 终态回告 03d：没有可用结果的已确认输出上限

普通 Task 提供方明确返回输出上限，且可核对用量、没有可见正文或工具调用时，经既有 Worker 失败诊断和终态 outbox 向原会话解释；不持久化推理/摘要作为结果，不启用恢复，不重放以前完成的调用。Responses 拒答不会被长度标记覆盖。定向 Gateway、锁定 Node DSH（模型替身）和隔离 PostgreSQL 用例已覆盖；真实 G04、部署与原生端仍待验，见个人 Agent 精简 TODO。

### 2026-11-30 · 终态回告 03e：自适应步骤预算在派发前拒绝

步骤预留不足的判定来自内部预算账本。锁定 DSH 先安全停止，原会话通过既有 outbox 说明该次模型请求未发送；不归因为模型服务扣费失败、不再执行之前的工具、不要求用户重新审批。上下文压力、并发等候和普通运行时错误走各自原有分支。代码、已部署版本和原生验收分开记录，见[精简 TODO](design/Morde_个人Agent对话_实施TODO_精简版.md)。

### 2026-11-30 · Harness 首批双流程启动

C07/G13 共同路径从受理和固定交办来源开始。普通路由 Task 的初始事件保存原用户消息引用并在上下文读回时重验，在既有消息幂等和 Task 事务上演进，不增加第二个执行器。后续修订的资源绑定、等待及原聊天发布仍在实施范围。实测边界见[首批执行与验证记录](验证记录/Morde-Harness-首批两条交付流程执行记录.md)。


### 2026-11-30 · 初始验收建议与 C07 方法

路由给出的短验收建议与起始用户消息同事务绑定，只给首修订的 DSH 当可核对建议，不能授权、替代原话或算作验证。C07 先增加现有技能读取通道上的可评审改动方法，不增权、不自动执行。正式候选、真实端验收和中途变化留在双流程实施清单。


### 2026-11-30 · 延迟项目 Workspace 绑定保留交办范围

普通对话仍可先接手。首次延迟绑定项目 Workspace 只能使用原消息或显式生效修订所选的资源，当前版本和清单不匹配时停止该绑定，不换目标、不扩大权限。该约束不把已经绑定的 Task 操作或待对账回执当成未派发。 正式计划引用起始用户要求时，已有受理回执的任务须重新核对具体消息、参与者、序号和主路由后才能使用该来源，不能拿路由建议冒充用户验收要求。 相同来源只证明记录身份。历史完整性声明只对同一任务、授权和当前计划有效。缺少整体覆盖依据时，原会话说明已核实的检查和剩余验证缺口。 运行中的缺陷修复也可通过内部只读接口取得带计划和工作区检查点身份的已观察检查；有 Host 的根 Agent 在目录容量允许时可按当前计划版本读取该结果，但读到 PASS 不等于最终候选验收。若当前修复留下必做检查缺口，根会话在交付前至多发起一次持久复核回合，不替模型选工具，也不自动重试未知的操作。 新要求已受理、旧执行正在停止时，Task 详情仍可保留旧计划供参考，但不展示其要求确认。 主 Agent 组装新会话工具目录时，在 64 项内优先保留 Broker 已授权的入口及可用的结果证据槽，再容纳整组子任务管理工具和委派；恢复仍核对保存过的原目录及当前权限。 产品或设计改动没有缺陷修复说明也可以声明检查；回告保留相应覆盖待验提示，不把完成正文当成核验通过。 工作区完成及丢失响应后的就地回查都比较本次候选清单，不能用不同候选的成功回执结算已知的目标；证据冲突按原机制待对账。 不可变 Workspace 可在权限和工具容量允许时按 UTF-8 字节窗口读取大文件，回执标识精确范围和摘要；不把局部读取当成整文件验证。详见[首批执行记录](验证记录/Morde-Harness-首批两条交付流程执行记录.md)。


### 2026-12-01 · Harness 启动协议与故障回告

账号 Runtime 与 Portal 在接收任务前核对独立协议修订；发布前还需确认目标固定 Runtime 镜像与候选源码一致。只有数据库事务证明本次首次尝试未派发且执行已安全停止时，才能按确定失败回告；历史任务及停止或副作用未知的情况继续核对，不因升级重放。任务侧栏按人能理解的动作和状态展示工作项，对话按需展开；失败原因以受控说明回到原会话，有限的阶段与原因留在内部诊断。实际部署、旧任务恢复、共享 Runtime 的未武装任务和真实 PC 故障闭环仍待验证，不能把本地合成证明当作线上签收。详见[实施 TODO](design/Morde-Harness-首批两条交付流程实施TODO.md)与[执行记录](验证记录/Morde-Harness-首批两条交付流程执行记录.md)。
