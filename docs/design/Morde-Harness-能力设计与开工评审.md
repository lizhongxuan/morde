# Morde Harness 能力设计与开工评审

2026-11-30 · 个人 Agent 与能力接入架构复审 · 开发前设计 · Morde 基线 `release@f5d2e93960a8a1ef8568c607101854b59404566e`

[产品定位](#product-positioning) · [现状差距](#general-gaps) · [下一步由谁决定](#next-action) · [离线与改需求](#unattended-work) · [工作方法与主动帮助](#learning-and-initiative) · [首批两条交付体验](#first-deliveries) · [三类扩展场景](#scenario-replays) · [开工和发布门槛](#product-gates)

[参考项目与可移植函数](#personal-agent-ports) · [工具怎样进入本轮](#capability-selection) · [GitHub pstack 逐项判定](#pstack-review) · [用户如何检查和纠正](#trust-controls) · [能力接入回归](#capability-gates)

[离线、失败与改要求的决策顺序](#decision-on-resume) · [交付时又收到消息](#publication-race) · [两条隔夜推演](#overnight-first-two) · [首批交付实施 TODO](Morde-Harness-首批两条交付流程实施TODO.md)

<a id="product-positioning"></a>

## 1. Morde 的定位与开工判断

**Morde 是能把复杂产研工作做完并交付的 AI 同事。** 产品经理、设计师和工程师只需要说清想要的结果和不能碰的边界，Morde 就能理解项目、质疑有问题的前提，在授权范围内持续推进，并交付可核验的成果。你离线时，它能继续做；需要你拍板时，它先把问题和建议整理好。

**把复杂工作交给 Morde，把注意力留给重要决定。**

**这次需要定下的架构选择。** 保留唯一的 DSH 执行循环，把 Go Broker 在“派发时检查权限”的能力提前用于“每轮让模型看到哪些可用动作”。每项工作从用户要的结果起步，主 Agent 针对尚缺的证据选择工具或方法，拿到实际回执再决定下一步。遇到恢复、改需求或撤权就重新计算这份视图。一个动作有一条操作记录，一个结论能追到当前版本的证据，一次交办最后回到原对话。这样可以分别定位“有工具却没看见”“选中了却无权做”“做了却没验证”“验证了却没交给用户”。

| 用户能感受到的四件事 | Harness 应兑现的行为 | 能判定失败的例子 |
| --- | --- | --- |
| ① 听得懂，也敢提醒。 | 结合项目上下文、历史决策和当前偏好。低风险可逆的细节说明假设后先做。要求冲突、事实有误或歧义会改变结果时，给出依据，只请用户决定关键分歧 | 用户已给过口径还被追问，或材料推翻了原前提仍照着写结论 |
| ② 不用盯，也不会失联。 | 服务端接手任务并从检查点续做。用户随时能在原会话看到已完成的部分、剩余工作和阻塞，有实质进展才更新，重大风险立即提醒。需拍板时汇总事实、受影响对象、选项、推荐和不处理的后果 | 关掉 PC 就停，每次心跳都发一条消息，或只给“需要确认”让用户翻日志 |
| ③ 能从想法走到交付。 | 从需求、原型或验收标准定位真实入口，在授权副本产生团队可审的改动。工程师决定关键架构、合并和发布 | 只交代码片段，测试指向旧候选，或把“给我评审”当成发布授权 |
| ④ 合作越久，重复交代越少。 | 把已确认的项目约定、常用命令和验收流程保存为可查看、可修改的工作流。下次核对适用条件再复用，发现过时或冲突就指出 | 把“仅这次跳过某检查”存为默认值，或每次让用户重新教一遍项目命令 |

**信任怎么做出来。** 结合 Lauren Tan 的公开材料和 Morde 的实际边界，采用三条原则，按效果验证，而不照搬她的个人工作流：

1. **结果能核验。** 从用户可见的入口和行为出发，记录实际动作、观察、检查范围及最终候选；在原对话说清改了什么、验证了什么、还有什么未验证。测试的红绿回执只证明同一测试在绑定快照上的运行结果，既不能单独证明覆盖业务意图，也不能倒推出 Agent 一定在修复前复现过缺陷。[验证方法参考](https://github.com/cursor/plugins/blob/main/pstack/skills/create-verification-skill/SKILL.md)
2. **做事有方法。** 按 Morde 自己的能力和授权编写、评测方法：缺陷先复现或明确说明无法复现，再定位、修复、跑回归；含糊需求先找实际入口及可观察状态。发现、读取了 Skill 不代表模型真正遵循，真实任务须比较行为和结果，独立评审答案与留出不提供给执行 Agent。[缺陷方法参考](https://github.com/cursor/plugins/blob/main/pstack/skills/poteto-mode/playbooks/bug-fix.md)
3. **系统本身好操作。** 给 Agent 可发现、可读且边界清楚的工具和工作区，使它能定位代码、修改候选、理解错误并重试；把版本身份、授权、审批、回执和恢复变成可执行的约束。不能靠提示词弥补不一致的工具协议，也不能为方便执行放宽现有权限。[架构约束参考](https://github.com/cursor/plugins/blob/main/pstack/skills/correct/SKILL.md) · [产品定位原文](../../README.md#产品定位)

**开工先验两条交付体验。** 一条把含糊需求变成可验收改动，一条把真实缺陷从复现带到验证。验收者晚上交办、第二天只打开原对话，应能答出交付了什么、凭什么可信、还有哪件事需要自己决定。两条都要独立成立。随后用资料分析、指定云电脑操作和长任务中途改要求验证同一套能力，GitHub 阅读保留为取证专项。[首批体验](#first-deliveries) · [既有发布验收](Morde-Harness-完整测评与发布验收.md)

**本轮开工结论。** 首批两条流程可以按清单进入实施。要兑现“晚上交办，早上接手”，必须把连接器限流、旧操作对账、修订生效和正式消息发布接成一条可恢复的链。当前代码里，特定限流会结束整项任务，一条尚未判明用途的新消息也能使已经准备好的终态回告失效。这两处都有已有用例可重现。首次功能交付以两条真实任务各自通过隔夜及叠加故障为准。组件通过仅为开工基线。[决策顺序](#decision-on-resume) · [交付竞争](#publication-race) · [实施与验收清单](Morde-Harness-首批两条交付流程实施TODO.md)

## 2. 两份材料中哪些保留，哪些需要修改

上一轮按 Morde 与 OpenBot 对照，保留两份本地材料中的 H01–H08 和可复查的问题。此次按能力重新打开 `project/` 中的实现，追到发现、读取、派发、续做、收件几个函数，并对 GitHub 上的 pstack 查到具体文件和版本。附件里的历史模型实验、这次复现的组件行为、尚待实施的设计各自注明。截图只展示两次回答，无法据此锁定当时的模型、权限、电脑或停止原因。[三项目源码对照与重构方案](/Users/zhongxuan_li/Downloads/Morde_Harness_三项目源码对照与重构方案.md) · [源码证据索引](/Users/zhongxuan_li/Downloads/Morde_Harness_源码证据索引.md) · [上一版 Morde 与 OpenBot 对照](Morde-OpenBot-Harness对比与改造方案.md)

| 原设计 | 保留 | 本版修订与理由 |
| --- | --- | --- |
| H01 入场契约 | 模型提议，服务端绑定 | 将“这条消息和哪项工作有关”“用户要什么成果”“对哪个资源有哪项能力”分开。一个任务可以同时读两份材料，但只写一份。把会话 owner、实际发起人、项目角色都带进绑定。见 §4 |
| H02 仓库取证 | 固定提交、树、范围读取 | 增加实际连接器能力矩阵、对象与行范围校验、按符号或字面查找、局部覆盖、失败换路条件。3–5 个文件或 12 次读取均不能定义调查完成。见 §5 |
| H03 工程工作区 | 隔离修改、冻结候选、红绿验证 | 补上大文件局部补丁、实时目录的内容身份、工具链标识、各类命令可证明的检查范围。测试命令退出 0 与覆盖所有要求分别存证。见 §5、§8 |
| H04 模型预算 | 真实投影、预算内收尾 | 把上下文选择提前到探索及每次派发之前，父子共享预留。将上下文压力、累计额度、并发占用和用量未知分别处理。见 §6、§7 |
| H05 持续工作 | 从执行事实产生进度 | 主 Agent 根据未满足的验收项和新增证据作下一步。区分心跳、工具运行和实质进展。增加确定的继续、换路、等待、止损语义。接管确认只在真实接管后出现。见 §7 |
| H06 核验交付 | 候选绑定和原会话回告 | 复用已有逐条主张与来源映射，由程序计算中文正文位置。终态发布按来源修订去重。中途部分成果、最终部分答复、客户端已应用各有不同事实。见 §8、§9 |
| H07 页面 | 现有 PC 主会话、任务动态和 iOS 原生页面 | 同一服务端投影驱动两端，来源链接和可用动作都要能打开并重新鉴权。任务动态承担展示和导航，审批由既有审批入口承担。见 §10 |
| H08 评测发布 | 固定构建、真实设备、隔离资源、分段发布 | 增加可复现的跨语言矛盾、超大源文件、非仓库任务、防针对样本调参、分组件消融、旧客户端和在途 Task 回滚演练。见 §11、§12 |

<a id="source-findings"></a>

### 2.1 截图样例、工程工具与消息交付的源码事实

1. **当前工作区甚至可能读不到 Morde 自己的关键实现。** Hostless Workspace 的 `morde_workspace_read` 按整文件读取，限 48 KiB，`morde_workspace_write` 的小文件整体写入限 24 KiB。实时搜索会跳过超过前一上限的文件，并在达到扫描上限时标记不完整。在基线 Git 对象中，`engine.mjs` 为 203,841 字节，`cloud_dsh_tool_broker.go` 为 168,535 字节，PC 聊天页 `Assistant.tsx` 为 379,293 字节，iOS `MordeApp.swift` 为 1,432,729 字节。这个限制只属于这条工具路径。换成功能更强的模型也不会从该整文件工具取得这些正文。[Workspace 工具与大小约束](../../server/internal/app/cloud_dsh_workspace_tools.go) · [实时搜索与读写](../../server/internal/app/cloud_dsh_workspace_live.go)
2. **同一输入在 Node 和 Worker 有两个不同答案。** 上一版组件诊断把合成的持久历史分别交给两端实际守卫函数。① 固定搜索工具成功返回干净空结果，再换不同查询。② 同一 URL 第 0 窗确认失败，重试第 0 窗成功，再读第 1200 窗。两例 Node 均允许，Go Worker 均拒绝。第一例差在“有候选”，第二例差在“不同窗口数”和“同 URL 调用次数”。现有两端各自的相关测试均能通过。两例都是组件复现，截图里的实际拦截层仍未知。[Node 守卫](../../runtime/morde-cloud-runtime/src/engine.mjs) · [权威 Worker 守卫](../../server/internal/worker/cloud_dsh_web_research_guard.go)
3. **“已选 GitHub MCP”不足以证明能读代码。** 通用官方只读集合包含 `get_file_contents`、`issue_read` 等。配置 `GitHubRepository` 后，当前仓库限定模式只允许读取 Release、PR 的五个工具。发现和派发两处都有限制。方案必须能对“已绑定、仅能看 PR”给出正确决定。[仓库限定能力](../../server/internal/app/mcp_github_readonly.go) · [通用发现与调用](../../server/internal/app/cloud_dsh_mcp_selected.go)
4. **可点击链接、读取证据和正确判断是三件事。** 当前网页定位状态只有 `requested_uri_only`，公开 URI 去掉查询和片段。Workspace 已区分不可变 manifest 和 live directory。现有 `morde_task_result_evidence` 要求模型为同一条最终文本计算 UTF-8 字节偏移，服务端再检查当前修订及范围。中文、emoji、Markdown 重排和多源整理都会改变偏移。应保留现有校验，把排版后位置交给程序算。[来源定位实现](../../server/internal/app/task_step_detail.go) · [证据工具](../../server/internal/worker/cloud_dsh_executor.go) · [主张与字节区间](../../server/internal/app/task_validation.go)
5. **可信 runner 的能力比通用终端窄。** 现行 Go runner 识别精确的 `go test ./...` 和规定格式的单测试命令。其他合法命令仍可能在通用 shell 成功，但不会因此得到同类的发现/执行清单证明。现有 replay 还核对要求、范围、当前最终快照和语义佐证。与此对应，历史 G04 有过独立评分全绿、Agent 当轮缺验证及原会话结果的记录。两个结果要单列。[Runner 语法](../../runtime/morde-runtime/runtimeactions/shell.go) · [覆盖回执](../../server/internal/app/task_step_execution.go) · [验证重放](../../server/internal/app/task_validation_plan_replay.go) · [G04 历史定位](Morde_个人Agent对话_实施TODO_精简版.md)
6. **服务端已有多条可识别的合法交付来源。** 正式消息可能来自 Task 消息快照、绑定结果事件的消息、terminal outbox 或已发布的结果批次。原生前台回执校验这些来源，记录发起人在该端应用了正式消息。PC 的 `completedTaskPresentation` 则优先检查 `result_review.failed`。需要统一投影与发布仲裁，单改状态文字会丢掉真正的整理失败。[正式消息回执查询](../../server/internal/store/postgres/conversation_delivery_receipts.go) · [PC 状态分支](../../web/portal/src/routes/Assistant.tsx)

<a id="general-gaps"></a>

### 2.2 用通用任务检验上一版，六处设计需要补齐

| 现场问题 | 当前代码能承担什么，上一版漏掉什么 | 本版落点 |
| --- | --- | --- |
| 附件读到了，分析结论却可能错 | 附件工具能按 ID 取授权材料，PDF 精确页需要页索引或匹配预览。附件读取白名单列出纯文本及若干文档格式，未列出 `text/csv`。上一版把 CSV 当成可直接按数据行读取的附件，缺少实际入口、逻辑行解析和分母核对。[附件定义与媒体类型](../../server/internal/app/cloud_dsh_task_attachments.go) · [PDF 页证据](../../server/internal/app/cloud_dsh_task_attachments_pdf.go) | §5.3 将格式接入、行范围、计算和覆盖写成合同，§10.2 给出可手算的反例 |
| 云电脑能点击，仍不知道业务有没有办成 | 桌面 Controller 对坐标点击消费截图凭证，校验窗口与几何。工作台另有用户观察记录。这两项都不能独立证明指定报表已导出、内容正确或收件方收到。[桌面 Handler](../../runtime/morde-runtime/runtime_desktop/handler.go) · [工作台观察](../../server/internal/app/task_workbench_observation.go) | §5.3、§8 用动作前提、外部业务标识、只读对账和结果读回闭环 |
| “睡觉时继续”缺少可兑现的时间和资源边界 | 单 Task 的 active budget 上限是 `MaxActiveSeconds=1800`，进度入库核对耗用。现有心跳、无进展记录和租约能区分部分运行状态。持有心跳不能证明还有业务进展或八小时活跃预算。[Task 预算](../../server/internal/domain/task/types.go) · [进度与预算事务](../../server/internal/store/postgres/task_execution.go) · [停滞处理](../../server/internal/store/postgres/task_agent_stall.go) | §7.4 区分墙钟、活跃时间、外部工作和通知，定义唤醒、过期与跨阶段总预算 |
| 中途说“改给财务看”，已有结果怎样用 | 修订事务已有停止旧代、更新依赖所需修订的栅栏。上一版只说重绑，缺了如何复用仍适用的事实、使旧汇总失效、筛除不再适合该受众的字段。[修订事务](../../server/internal/store/postgres/conversation_route_revisions.go) · [依赖持久化](../../server/internal/store/postgres/task_dependencies.go) | §4.2、§10.2 按验收项处理影响，明确旧执行、用户新消息与发布竞争的次序 |
| 上次做对的工作，下次会不会真的用 | 现有 Task 经验是选择开启的独立影子路径。`Capture/Recall/Retire` 重查所有者、修订、核验和已发布消息。源码明确未接 DSH 或公共 API，候选有 30 天时效。已有个人记忆和技能另有入口。[影子服务](../../server/internal/app/task_experience_shadow.go) · [候选资格](../../server/internal/app/task_experience_candidate.go) · [个人记忆](../../server/internal/app/personal_memory_history.go) · [技能加载](../../server/internal/app/cloud_dsh_skills.go) | §7.5 规定何时提炼、带什么进入本轮投影、来源失权时怎样撤出，以及怎样证明用了更好 |
| “主动”何时有触发源，谁能关掉 | 已有开启跟进后 Goal 步骤首次受阻的事件。`ProcessPending` 会再次检查，建立可见的单次、无 Host、只读 Schedule。项目也已有用户设置的调度和通知。上一版未给一般任务中“自己处理／建议／到点提醒”的选择条件。[Goal 跟进](../../server/internal/app/goal_agent_triggers.go) · [调度 Worker](../../server/internal/worker/schedule_worker.go) · [通知服务](../../server/internal/app/notification_service.go) | §7.5、§10.3 用授权、影响、紧迫度和同一问题的事件身份限制行动与打扰 |

## 3. 架构与事实归属

```mermaid
flowchart TD
  A["PC / iOS 原会话"] --> B["持久收件、幂等、判定消息动作"]
  B -->|快答或已知状态| A
  B -->|新工作或明确修改| C["Task 修订、交付要求、资源与授权范围"]
  C --> V["Go 按主体、目标、修订和当前授权生成能力目录"]
  P["已审核的方法版本、已选连接器、工作区及指定电脑"] --> V
  V -->|小目录、前提、可核验的结果| D["唯一 DSH 主会话依据未满足项选择下一步"]
  D -->|能力不足，在原范围检索或展开| V
  D -->|具体工具、参数及要解决的缺口| E["Go Broker 复查授权、预算、审批、操作身份"]
  E --> F["附件与数据 / 指定电脑 / Workspace / 已选连接器与公开源"]
  F --> G["Step、Operation、观测、范围证据、候选与验收回执"]
  G -->|带着缺口与剩余额度继续| D
  D -->|独立工作| K["同一 DSH 的受限子会话"]
  K -->|已结算子结果及引用| D
  D -->|依赖未就绪| W["持久化等待条件、剩余预算与到期动作"]
  W -->|外部结果或到点，复验当前修订| D
  C -->|运行中改要求，重新匹配已得成果| D
  D -->|完成或达到交付边界| H["核对当前要求、业务结果、受众与交付资格"]
  G --> H
  H --> I["原会话持久消息与来源关联"]
  I --> A
```

| 问题 | 唯一负责作决定的一侧 | 沿用的源码接缝或记录 |
| --- | --- | --- |
| 收到的是追问、新工作、修改还是停止 | Coordinator 建议，Go 路由验证目标、同一控制范围和修订 | `AcceptConversationMessage`、`ConversationRouteWorker.RunOnce`、`ConversationRouteDecision`、`task_revision_intents`。[路由决策](../../server/internal/app/conversation_route_decision.go) · [修订事务](../../server/internal/store/postgres/conversation_route_revisions.go) |
| 下一步看哪份证据、是否需委派 | DSH 当前主 Agent，持久会话恢复同一进度。Worker 管租约、派发和 fencing | `CloudDSHExecutor.ExecuteTask`、`runAgent`、`DurableSession`、`dsh_delegate`、`dsh_job_output`。[DSH 执行入口](../../server/internal/worker/cloud_dsh_executor.go) · [子会话及检查点](../../server/internal/worker/cloud_dsh_session_tree.go) |
| 能否实际使用工具，操作究竟发生过没有 | Broker 查当前授权、任务输入、审批、操作账本。Host 有权报告指定操作的外部结果 | `Definitions → AdmitToolCall → Execute/Reconcile`、`task_steps`、`task_operations` 及各类连接器操作记录。[工具 Broker](../../server/internal/app/cloud_dsh_tool_broker.go) |
| 模型能发现什么、用户能点什么、方法是哪一版 | Go 从当前事实生成受权目录视图，DSH 按本轮目的读摘要或正文。旧目录可用于解释历史，执行时重验当前事实 | 在 `Definitions`、`discoverSelectedMCP`、`executeSkillRead` 增加同一份选择依据。工具协议、连接器授权、方法正文有各自的版本和撤销语义。[已选 MCP](../../server/internal/app/cloud_dsh_mcp_selected.go) · [技能读回执](../../server/internal/app/cloud_dsh_skills.go) |
| 一次请求还付得起吗 | Node 提供真实 provider 投影，Go Gateway 和 PostgreSQL 事务持有账户、Task、项目账本 | `projectModelBudgetDraft`、`PrepareTaskModelBudget` 和现行模型网关。[预算准备](../../server/internal/app/model_budget_preparation.go) · [账本事务](../../server/internal/store/postgres/model_budget_preparation.go) |
| 哪些内容可以作为正式交付 | 服务端解析证据、当前来源、目标受众和候选，消息事务完成发布。客户端按授权补读 | `CloudDSHToolBroker.Complete`、`publishConversationResultReviewInTx`、`PublishTaskTerminalDeliveryReply`、原会话读取。[结果批次发布](../../server/internal/store/postgres/conversation_result_review.go) · [终态回告](../../server/internal/store/postgres/task_terminal_delivery_delivery.go) |

DSH 依赖以本地锁定的 `0.2.2-rc.1` 为基线，`ENGINE_VERSION` 是 Morde 已持久化的兼容标识，两者各自版本化。继续使用现有 agent-loop、checkpoint、projection、tool executor、token meter、pruner、repeat reminder 和 compaction 接缝。上游文件、网页和 shell 插件可以在 provider 层适配。特别是 `tool-fs-search` 依赖 `ctx.subprocess`，必须有对应授权运行环境才能启用。首批两条交付复用 Morde Broker、DSH 子会话树、Task 恢复和隔离工作区，优先打通需求理解、候选读写、实测与原会话交付。后续的附件范围读取与指定电脑业务核验沿用同一合同。OpenBot 的 cwd 绑定对应 Morde 的目标绑定，执行中断使用 Morde 已有的 DSH checkpoint。[锁文件](../../runtime/morde-cloud-runtime/package-lock.json) · [上游 DSH](https://github.com/deepseek-ai/deepseek-harness) · [搜索插件源码](../../project/deepseek-harness/packages/fs/tool-fs-search/src/index.ts) · [OpenBot 工作目录](../../project/openbot/src/backend/agent/thread-lifecycle.ts) · [OpenBot 完成检查](../../project/openbot/src/backend/agent/finish-check.ts)

**从 OpenBot 取哪项能力。** `finishCheckPrompt` 同时看原要求、计划、最近工具结果、候选回答和以前没有补上的缺口。`finishCheckGap` 只在结论为继续且有具体缺项时返回该项，回合生命周期还会检查当前能否续做。它解释了为什么“读到一点资料”之后仍可能有下一步。Morde 在 §6.1 把这项检查提前到每个重要回合，并在正式交付前再核对一次。工作目录绑定由 Morde 的受权来源/Host 绑定承担，工具返回还要经过可复查的业务结果验证。两边用同等材料和工具才能比较模型的实际回答。[OpenBot 完成检查](../../project/openbot/src/backend/agent/finish-check.ts) · [回合续做](../../project/openbot/src/backend/agent/turn-lifecycle.ts) · [工作目录与可写根](../../project/openbot/src/backend/agent/drain-scheduler.ts)

<a id="personal-agent-ports"></a>

### 3.1 个人 Agent 的哪些函数值得移植

按用户能感受到的改进去选函数。表中“移植”指保留能用测试说明的行为，目标列给出 Morde 中负责它的模块。第三方源文件若进入产品，应固定来源、版本、许可证和所需声明，成为正式依赖或受维护的本仓文件。`project/` 下的目录保留为研究副本。[外部项目使用约定](../../project/README.md)

| 来源、源码入口 | 实际可借的行为 | Morde 落点、边界和判据 |
| --- | --- | --- |
| Hermes Agent · MIT · `CatalogEntry`、`build_catalog`、`search_catalog`、`skill_view`。[目录检索](../../project/hermes-agent/tools/tool_search_catalog.py) · [技能展开](../../project/hermes-agent/tools/skills_tool.py) | 索引工具名、说明、参数和来源，按 BM25 及有效词覆盖找少数候选，命中后再展开。其词法正则只取英数，纯中文“核对退款”在该索引中得不到查询词 | 在 Go 的受权工具目录移植检索逻辑，增加经审核的中文名称、业务别名、代码标识分词。在受权集合内工作，同分返回候选。冻结中英文任务，比较命中、误选、token 与最终交付。Python 进程无须成为运行依赖 |
| OpenClaw · MIT · `isSkillPromptVisible`、`isSkillUserInvocable`、`resolveSkillStatusEntry`、`checkClawHubSkillPlanAtPath`。[可见性与别名](../../project/openclaw/src/skills/discovery/skill-index.ts) · [技能树摘要](../../project/openclaw/src/skills/lifecycle/skill-tree-digest.ts) | 用户可点和模型可自动发现分开。精确名称先于别名，最强匹配仍有多个就返回空。安装方案与实际目录树可重新算摘要，目录树遍历会拒绝链接 | Go 导入器保存来源及完整依赖树摘要，Skill 读取核对任务锁定版本。名称相撞时显示来源和范围，由用户显式选；更新过的附属说明也须形成新版本 |
| DeepSeek Harness · MIT · `SkillProvider.list/get`、`SkillCandidate`、`SkillProviderObservation`、`SkillCatalogSource`。[Provider 契约](../../project/deepseek-harness/packages/skill/skill/src/index.ts) · [模型侧技能工具](../../project/deepseek-harness/packages/skill/tool-skill/src/index.ts) | 按需列摘要、区分调用者、按 locator 加载正文，允许目录不完整。上游相应包与当前基线同为 `0.2.2-rc.1`，Morde 清单已直接依赖 MCP client，未直接声明这两个 Skill 包 | 优先复用这个 provider 接口。在 Node 只投影 Go 给当前修订的视图，`get` 回到既有 Broker 读取与记账。锁文件、恢复、取消、调用者可见性验证后再启用包。旧 checkpoint 保留原工具名。一个读取只发一次、只记一笔。[实际依赖](../../runtime/morde-cloud-runtime/package.json) |
| nanoMuse · GPL-3.0-or-later · `desktopSkillProvider`。[固定指南](../../project/nanoMuse/harness/dsh-nanomuse/src/capability-skill.ts) · [许可证](../../project/nanoMuse/LICENSE) | 固定产品指南只列摘要，`get` 再核对名称与 locator；正文可按桌面宿主补入路径。这种指南能解释“怎么在当前产品里完成任务” | 依据 DSH 公共接口独立写 Morde 指南，对当前 PC/iOS、任务、Host 和实际前置条件生成提示。用户本机路径不会从共享 Worker 注入；产品指南的更新不能扩大授权 |
| DS-Bot · Apache-2.0 · `CATALOG`、`entryOf`、`createGateway`。[连接器条目](../../project/DS-Bot/ds-bot/src/host/connectors/catalog.js) · [网关](../../project/DS-Bot/ds-bot/src/host/connectors/gateway.js) · [NOTICE](../../project/DS-Bot/NOTICE) | 凭据留在代理，列工具和真正调用时都过滤。用户先看“连接到哪个服务、能做什么” | 把双重过滤和按服务发现移到现有 Go connector 及 Broker。Morde 自己核对用户、项目、凭据版本、批准和实际操作。远端自称只读只作描述。撤权后复用旧工具名也须被拒绝 |
| Mercury Agent · MIT · `WorkEntry`、`WorkContinuationContext`、`markRetry`、`recoverInterrupted`、`getUndeliveredResponses`、`markDelivered`。[工作账本](../../project/mercury-agent/src/core/work-ledger.ts) · [意图匹配](../../project/mercury-agent/src/skills/intent-router.ts) | 重试保留继续条件，启动时找可恢复项，结果未送达可以只补送。技能路由的 `buildIndex/match` 用触发词筛候选 | 把恢复意图映射到现有 checkpoint、PG 租约、操作记录、正式消息和前台收件。进程在动作后崩溃先对账，交付后只补收件。单机 JSON 队列、文本推断成功和关键词直接路由均不足以承载多租户任务 |
| OpenBot · PolyForm Noncommercial 1.0.0 · `finishCheckPrompt`、`finishCheckGap`、`mayContinue`。[完成检查](../../project/openbot/src/backend/agent/finish-check.ts) · [续做入口](../../project/openbot/src/backend/agent/turn-lifecycle.ts) · [许可证](../../project/openbot/LICENSE) | 对上目标、计划、结果和上次缺口，发现确切遗漏时允许继续 | 对照行为独立实现 §6.1 的缺项检查，由 Go 检查是否仍可派发。把未读正文、修订后旧证据、必要验证未跑各做一条反例。商业产品如要复用其实现须另核权利 |
| muse-desktop · MIT · `isInternalActivity`、`isBackgroundOnly`、`ToolGroup`、`ApprovalCard`、`QuestionCard`。[事件筛选](../../project/muse-desktop/src/renderer/src/activity.ts) · [会话控件](../../project/muse-desktop/src/renderer/src/components/Transcript.tsx) | 工作过程可以折叠，审批和改变交付的追问各有入口 | PC 的任务动态从同一服务端投影出卡片，iOS 原生打开同一个待答 ID。最终业务证据、重大风险、授权变更和当前待决项不能被“后台活动”折叠逻辑隐藏 |

另外核对了 Codex 的 `ToolSearchEntry.to_loadable_spec` 与 LibreChat 的 `resolveAllowlists/getServerConfig`。前者说明检索用的文本和真正可载入的工具定义可以分开，后者说明服务器配置选择与请求时的用户权限要分别检查。Morde 分别落在“目录条目→已钉住的 schema”和“已选 connector→每次派发重验”两个接口。在原有 Go、Node 和原生客户端内实现上述职责即可。[Codex 工具检索数据结构](../../project/codex/codex-rs/tools/src/tool_search.rs) · [LibreChat MCP 配置解析](../../project/LibreChat/packages/api/src/mcp/registry/MCPServersRegistry.ts)

## 4. 入场、目标绑定与消息中途变化

沿用 `reply/status/new/steer/update/join/clarify/stop/stop_all/tool` 的动作校验。增加版本化的**任务能力选择**，根据要求选择直接回答、材料分析、指定电脑操作、制作交付物或工程修改所需的能力。一个任务可同时需要几种能力。分类只帮助选择少量工具。模型提出交付物、来源和约束，服务端用当前账号、项目、附件、可用 Workspace 和指定 Host 解析成有权使用的目标。“看看本月异常”且会话已选销售报表，可以先比较本期与可比上期、解释可证实的变化。“按昨天说的办”先回读有权限的原消息，只有指向多个不同交付且会造成实质差异时才澄清。

| 输入与资源条件 | 服务端决定 | DSH 获得的上下文 |
| --- | --- | --- |
| 有附件或明确业务对象，要求分析原因 | 绑定用户指定的原件和读权限，识别时间、指标和预期决策。先核验“升降”等前提，再决定是否有材料支持归因 | 原材料、关键问题、数据可见范围、期望呈现形式 |
| 指定电脑中完成一项操作 | 绑定唯一 Host、业务对象及允许的动作效果。交代“导出到任务区”就把可读回的目标文件纳入验收 | Host/会话、目标应用、期望业务后置条件、允许目的地、外部结果查询能力 |
| 明示 GitHub 仓库或远端分支 | 按用户所指远端解析 ref，一次固定到完整 commit。无显式 ref 时取该仓库实际默认 ref，记录选择依据 | 不透明目标 ID、可读能力、显示名和已解析版本。即使有同名本地副本也不替换 |
| 明示“我当前项目”或指定文件夹 | 使用已授权项目及确切 Workspace/Host。无 Git 的同步目录用 manifest/snapshot 身份。同名且选择会改变结果才澄清 | 绑定类型、相对目录、实际可读/可写/可验证范围、快照类型 |
| 两份材料比对，只允许改 B | 读集合与写目标分别验证。若 B 是授权 Workspace 文件，使用其前置版本。若 B 只是不可变的会话附件，只能按用户允许的交付方式生成修改副本。要求覆盖原件时先取得可写目标 | 两个独立来源、B 的来源类型和可写性、既有文件意图、审批或产物入口 |
| 纯问答、进度查询、已有答案的当前会话追问 | 走既有直接答复或查状态。需要新事实才开工具任务。对保存成长消息的内容问题按原文读取规则处理 | 已授权的原消息或状态，不启动电脑，不构造仓库计划 |
| 明确只读、禁止外发，或指定某台电脑 | 约束随修订写入。只允许与约束相容的操作。私人路径、附件正文、私库标识不能转交公开搜索 | 逐资源权限及出口限制。电脑不可用时返回该目标的状态 |

**建议持久合同。** 新增一条每修订的绑定记录 `task_harness_bindings(task_id, task_revision, contract_version, policy_version, authorization_version, intent, required_outputs, sources, allowed_effects, state, binding_digest, outcome_version)`，主键为 `(task_id, task_revision)`，与现有 Task 所属主体关联。只存解析产物、授权版本引用、白名单资源 ID 和目标摘要。权属、活授权、预算和租约继续读取现有事实源。每个来源独立标识 `target_id, kind, locator_ref, requested_ref?, resolved_version?, access_mode, evidence_mode`。目标绑定中的 `allowed_effects` 是本次请求的上界。当前主体必须同时满足已有授权才能执行。首条解析后的绑定不可静默改写。

**事务和幂等。** 路由在现有消息应用事务内创建或复用 Task 与 `pending` 绑定。外部 ref 解析在事务外进行，记录解析尝试的 operation/call 身份。Worker 以 compare-and-set 把 `pending` 置为 `bound` 或 `blocked`，核对 current/desired revision、发起人、授权版本、租约。并发解析只接纳第一个有效提交。已固定的任务恢复时沿用原 SHA。解析前的网络错误可按 §7 重试。需要扩大目标、更新用户要求或换候选基线时走已有的修订/授权路径。模型返错结构时沿用路由有限修复，仍无效则保留消息并说明，不能根据截断的字段创建任务。

入场解析和模型看到的 `repo_resolve` 共用上述操作身份。目标已绑定时，工具直接返回该修订的有效选择和能力。若状态是 `blocked`，只在原阻塞已解除且权限重新验证后重开解析。变更主体或补授权限按既有授权/修订机制建立新身份。这样不会因模型再次询问“当前版本是什么”而查到另一个提交。

**中途输入。** “做到哪了”查当前投影。“也关注延迟”在适合的同一活动任务上 steer。“只看延迟，报告换成文件”更新目标和交付要求，生成同 Task 新修订。“再独立整理一份周报”单独建任务。两项均可能被“停一下”指代时才澄清。相同 client message ID 或同一澄清答案重放只应用一次。已派发的旧操作进入原修订历史，实际副作用仍须对账。新回合重新校验可见工具、工作区和批准，不继承已经失效的权力。[会话收件](../../server/internal/app/conversation_message_routing.go) · [工具接管与首修订限制](../../server/internal/worker/cloud_dsh_task_profile.go) · [Task 身份字段](../../server/internal/domain/task/types.go)

### 4.1 在用户少说话时理解交办

在修订绑定的 `intent` 和 `required_outputs` 中保存简短的目标、使用者/受众、要作的决定、成品及验收例子、硬约束、可调整偏好、必要假设和期限。每一项可追溯到本轮消息、仍有效的历史更正、用户开启的偏好或 Agent 的临时假设，注明作用范围。期限解析同时保存原话和已知时区。没有交代的偏好保留为空，采用易改的默认值，普通问答无需填写工作单。假设可以指导探索，不能授予新权限。

| 遇到的模糊或错误 | 主 Agent 采取的行动 | 用户承担的决定 |
| --- | --- | --- |
| 目标明确，格式、路径或先后顺序可逆 | 从已给材料、历史决策和授权项目里查找答案。在已有接管摘要或任务详情简述采用的假设后先做，无须为每个细节另发消息 | 无需先选模板、工具或实施路线 |
| 两个解释会改变成果，但共同部分可以先做 | 先做共同且可逆的部分。只保留会改变结论的分歧，原聊天一次询问，给推荐项、区别及未答时能交付的范围 | 回答一项具体选择。相同材料和已答过的问题不再索取 |
| 用户前提可证伪 | 对齐时间、单位、对象。用原始数据复算。明确指出差异及其对原问题的影响。继续调查用户真正关心的目标。仍有多种解释时分别给条件和证据 | 对确定算错的数字无需确认。指标定义确有两种且影响业务选择时只确认定义 |
| 用户明确的是偏好或业务定义 | 保留用户选择及适用范围，指出可观察的代价。新消息与旧偏好冲突时以本次明确要求为准 | 拥有取舍权。涉及实际发给他人、扩大写范围或新增费用时，按所需授权办理 |
| 无法从已给信息确定对象，猜错将造成较大返工或不可逆影响 | 先展示已排除的候选及唯一最小问题，保留草稿和可独立完成的工作。等待与期限按 §7.4 | 一次作出有后果的选择。无答复时执行已声明且有权执行的保底方案 |

### 4.2 改要求后怎样继承工作

路由先把消息关联到 Task、当前修订以及可见交办对象。状态追问只读现况。普通补充由支持该输入的在途上下文接收。凡改变验收条件、受众、资源、允许效果或最终成品，均建立新的执行修订。将未满足项、依赖、来源、操作和产物按要求 ID 做影响分析。给用户一次短确认，说明改了什么、哪些工作能沿用、是否有已经实际发生的外部操作。

| 原修订中的对象 | 新修订的处理 |
| --- | --- |
| 与目标仍相关的原始记录 | 当下再鉴权，核对对象版本、范围、用途和受众。已有授权的同一不可变对象可经只读适配生成带 `derived_from` 的本修订证据。实时来源重新观察。现有验证器只接受本修订事实，禁止靠换标签复活旧回执 |
| 依赖已删地区、旧分母或旧受众的汇总、稿件、文件 | 使受影响的派生项失效，按新输入重算或重写。旧稿作为受原权限约束的历史，默认交付只指向新稿。删除预算栏同时检查附表、摘要、引用预览、导出元数据和文件版本 |
| 在途写入、子任务、审批与等待 | 通过现有 fence 阻断旧派发，已提交操作按原 ID 对账。停止受影响的子项，独立的其他 Task 继续。迟到结果入原修订，旧审批、旧唤醒和旧绿色核验没有新派发权 |
| 已发布或正在竞争的终稿 | 修改先在活动 Task 生效，旧终稿的 CAS 失败。旧稿先合法发布，则保留历史并关联后续工作。测试两种提交顺序，用户可看出哪个结果现行 |

**“改要求”在原聊天分两次确认事实。** 第一次是服务器已持久收到哪条修改，第二次是哪个修订取得执行权。`beginConversationTaskRevision` 登记意图并停止旧代，`ApplyNextConversationTaskRevision` 在仍有活动实例、待停止请求、未结清的 Host/MCP 操作或模型调用时推迟应用。多个连续修改可能一起将 `current_revision` 推进到最终 `desired_revision`。按会话序号累计仍相容的要求，后一句只替代它实际改变的部分。给用户保留每条原话及最终生效要求。待生效期间只显示“已收到，正在核对上一次操作”，不可显示“新版已开始”。其他独立 Task 仍按自己的租约推进。[修订登记与应用事务](../../server/internal/store/postgres/conversation_route_revisions.go)

**修订生效后重算可用能力。** 现有 `cloudDSHTaskProfileToolDefinitions` 只在初始修订应用网页研究工具筛选，已有测试明确断言后续修订返回传入的整组定义并允许子会话。Broker 的实际授权仍生效。这说明只改首轮提示无法兑现“后来说只读就一直只读”。新合同在每次 start/resume 及工具派发取当前修订的交集，恢复旧 checkpoint 中更宽的目录只能用于辨认历史操作。改成“仅分析，别再改代码”后，旧写工具、旧审批和未执行的旧补丁均不得产生新写入。[现有筛选](../../server/internal/worker/cloud_dsh_task_profile.go) · [后续修订基线测试](../../server/internal/worker/cloud_dsh_task_profile_test.go)

**终态之后收到新的交办。** 普通修订入口只接受活动任务及符合条件的暂停任务。首批采用明确的分界：尚在执行，按同一 Task 改修订；旧任务已提交终态，用户明确要求按新目标续办，就在原会话创建一个关联原 Task、原修订及来源事件的后续 Task，消息已发布时一并关联其 ID。路由重放复用同一后续身份，原未知操作仍按原键对账。不得以续办扩大主体权限、绕过原资源冲突或未结账的额度。状态追问只读，用户显式选择原步骤重试仍走既有 `RetryStep` 合同。[活动修订入口](../../server/internal/store/postgres/conversation_route_revisions.go) · [既有精确步骤重试](../../server/internal/store/postgres/task_step_retry.go)

<a id="source-tools"></a>

## 5. 工具应该让 Agent 看见、定位和修改什么

### 5.1 根据任务公开少量真实能力

`Definitions` 从“所有可安装工具”收缩到“此修订、此资源、此阶段选择后能实际派发的工具”。Worker 在 DSH `start/resume` 帧提供 `policy_version, binding_digest, catalog_digest` 和可用能力摘要。Node 验证并仅投影选中 schema。模型需要新增**范围内**的工具时，提出能力及目标，Broker 按当前绑定与权限重新计算并留下一次工具清单变更记录。已发模型请求按原 digest 结算，下一次请求才用新清单。旧插件或断线恢复不认识某一能力时返回明确原因。普通问答不付仓库、终端和全部技能 schema 的输入开销。

| 资源 | 按任务和发布阶段提供的能力 | 如何确定与限制 |
| --- | --- | --- |
| 附件、历史、技能 | 读取已授权的附件或消息。按 §5.3 补充结构化范围读取，按需加载匹配的技能说明 | 现有附件读取、会话历史签名 cursor、技能 ID 和内容摘要均可复用。技能是操作建议，附件和网页是资料。当前用户消息和服务端授予的权限决定可做什么。[附件工具](../../server/internal/app/cloud_dsh_task_attachments.go) · [历史来源](../../server/internal/app/cloud_dsh_history_source_proof.go) · [技能读取](../../server/internal/app/cloud_dsh_skills.go) |
| 指定 Host 的工具 | 项目文件访问、已授权命令、桌面观察和操作 | 每次派发核对 Host、工作目录、运行实例、授权和审批。桌面交互是观察→授权动作→重新观察。动作回包成功不足以证明目标画面出现。界面几何变化或失焦先重取观察，无法重取就报告实际状态 |
| 不可变 Workspace / 实时目录 | 复用现有 list/search/read，增加按范围读。有写权限时支持基于前置内容的局部修改 | 不可变模式绑定 manifest。实时模式在每份读结果记录实读文件摘要。多文件结论需要一致视图时先冻结任务快照。宿主变更使 cursor 或前置摘要失效，应重新读受影响位置 |
| 已明确指向的公开 GitHub | 匿名只读解析 ref、列目录、读源码范围，根据已展开范围定位符号 | 新增 Go 出站适配器，只接固定的公共 GitHub API、受控超时和字节限额。现有出站策略须允许该用途。HTTP 调用不携带用户文件或私人凭据。速率限制在允许等待时间内按服务端提示退避 |
| 私有或选择了连接器的仓库 | 对实际发现且已授权的操作逐项开放 | 仓库限定 connector 的 Release/PR 工具不能合成源码读取能力。通用 connector 的搜索结果须回到指定提交验证。若产品要支持私库完整取证，新增显式仓库内容只读授权、目录/对象能力、发现与派发的双重校验，再启用。缺授权时可继续用用户已选的同一项目快照并标注其身份。私库标识不投递到公共搜索 |

### 5.2 仓库专项与大文件读取协议

以下是**拟定工具合同**。它们进入既有 Broker 调用与账本流程。Go app 定义读取端口。公共 GitHub 出站 adapter、已授权的 MCP 映射和 Workspace 实现同一组所支持的方法。能力不足的 adapter 在发现时即标明。

| 逻辑操作 | 参数与返回 | 关键语义 |
| --- | --- | --- |
| `repo_resolve` | 入 `target_id, requested_ref?`，返回 `source_id, requested_ref, commit_sha, root_tree_sha, capabilities` | 服务端从已绑定目标生成规范仓库名。获取 commit 和根 tree 身份。区分 branch、tag、SHA、默认 ref。Workspace 无 Git 元信息时返回 manifest 型版本和相应能力 |
| `repo_tree` | 入 `source_id, relative_directory, cursor?`，返回 `entries[{name,kind,object_id,size?}], coverage, next_cursor?` | 默认一层，逐需下钻。记录上游是否截断。返回部分目录时不得断言文件不存在。固定目录模式识别链接、子模块和 LFS 指针。它们按元数据呈现，跨仓库内容需另一已授权目标 |
| `repo_read`／Workspace 范围读 | 入 `source_id, path, start_line?, cursor?`，返回 `locator_id, version, object_id?, line_range, byte_range, excerpt, excerpt_sha256, file_digest?, complete, next_cursor?` | 显示行号从 1 起，闭区间。字节范围为原始 UTF-8 的左闭右开区间，分页不切断字符。声明 `complete` 指请求范围是否读全，并另给 `file_eof`。超长单行可按字节续读，记录同一行的列/字节范围。无法证明完整文件摘要时留空 |
| `repo_search`／Workspace 定位 | 入 `source_id, query, path_scope?, cursor?`，返回 `matches[{path,line,locator_hint}], scanned_scope, skipped, complete, next_cursor?` | Workspace 优先复用实际受限搜索。公开 GitHub 首版只在已枚举并获准读取的候选文件中有界扫描。没有固定提交的全库索引时主动标出覆盖。命中行只是导航，形成关键结论前读上下文 |
| 局部修改 | 入 `workspace_target, expected_version, path, expected_file_sha256, edits`，返回 `operation_id, old_digest, new_digest, resulting_candidate_ref` | 仅在授权副本上应用确定性、不重叠的修改。服务端验证基线、原段唯一匹配和授权范围，CAS 提交与回执关联。多文件补丁作为一次候选事务，或在隔离候选中逐文件记录，整批成功后才发布。冲突返回具体路径供重读，不静默覆盖 |

**公共 GitHub 路径。** 用 commit 接口解析 ref 后，使用该 commit 指向的 tree，经路径各段找到普通 blob 再读正文。官方 Contents 接口对符号链接可能直接返回目标内容，目录有条目上限。树的递归结果也可能截断。先校验 tree 模式和对象身份，必要时分目录取证。公共链接由服务端生成固定 commit 的 blob 链接和实读行锚点，私有内容用授权内的内部定位。适配器遇到 HTTP 404 时区分“本次不可见”和“在已完整枚举的固定树内确认无此路径”。[GitHub Commit](https://docs.github.com/en/rest/commits/commits#get-a-commit) · [GitHub Tree](https://docs.github.com/en/rest/git/trees#get-a-tree) · [GitHub Contents](https://docs.github.com/en/rest/repos/contents#get-repository-content)

**资源边界。** 首轮实验以每次最多 16 KiB 实读正文、常规每页最多 200 行、每个允许的远端文本对象最多处理 2 MiB 为候选配置。两个分页上限先到哪个用哪个，超长行按字节分页。目录、解码后总量、并发、工具次数和超时另受每 Task 限额。对象下载产生的真实请求/字节均计数。反复分页复用本任务有界缓存。大于单对象限额时返回 `too_large` 和能合法使用的较窄定位方式。内部 cursor 经签名，绑定主体、修订、源版本、路径、方向、偏移和有效期。过期只允许在同一已授权对象上重新定位。这些候选数值要用大文件、长行、中文和延迟实验校准后，再决定生产配置。

**证据级别。** 扩展现有 `TaskStepSourceLocation`，在版本化投影里增加 `repository_blob_range`，按需要增加附件页/表行定位。保存读取性质、实读范围、截断状态、捕获时刻和内容摘要。Git 对象 ID、文件 SHA-256、实读片段 SHA-256 分字段。实时目录的 Task revision 只能锚定任务。受控原件或允许保留的有界摘录可读时返回引用。只有摘要、内容已到期或撤权时如实返回相应状态。已有加密 Step detail 按既有访问、保留与删除策略保存必要材料。日志和 SSE 只带白名单元数据。[现有 Step 详情与绑定](../../server/internal/app/task_step_detail.go) · [OpenAPI 中的来源与活动投影](../../server/openapi/portal.yaml)

**给模型的工具回执。** 在现有 `AgentToolResult` 外围增加可选的 v2 元数据，由 Broker 根据确认的派发与可信 adapter 解码结果生成。建议最小形状如下。示例是“请求执行成功、没有候选”，可直接作为两种语言的合同样例。ID 是符号占位。

```json
{
  "contract_version": 2,
  "task_revision": 0,
  "call_id": "call_A",
  "target_id": "target_A",
  "dispatch": "settled",
  "execution": "succeeded",
  "content_quality": "empty",
  "error_kind": null,
  "locator_ids": [],
  "next_cursor": null,
  "recovery": "different_query_within_budget"
}
```

`dispatch` 允许 `not_dispatched / dispatched / settled / unknown`，`content_quality` 允许 `usable / partial / empty / unavailable / not_applicable / unknown`。有执行结果时映射既有 `succeeded/failed/unknown/needs_user/not_found`，没有派发的拒绝记录 `execution=null` 和原因。其中 `not_found` 仅表示原受控操作的精确对账结果，远端资源定位失败使用 `error_kind=source_not_visible` 等原因。授权拒绝、网络政策、限流、超时、游标失效、正文不可解、缺失前置版本分别编码。正文只进入不受信任的内容区，不能伪造这些字段。缺元数据的旧回执按 v1 规则恢复，无法证明的内容质量记为 unknown。重试资格与恢复动作由服务端根据回执及当前额度决定。[现有工具结果类型](../../server/internal/app/agent_tools.go)

### 5.3 通用资料与桌面工具需要返回什么

| 能力与接入位置 | 成功时留给下一回合的事实 | 可以继续的故障及结束条件 |
| --- | --- | --- |
| 材料发现与读取。扩展 `executeTaskAttachmentRead`、页衍生件及 §12 的 `ReadSourceRange` | 来源身份、快照摘要、格式/编码、页或工作表、逻辑行/字段、可见范围、总量已知与否、是否截断、下一窗口。为 CSV 增加受控上传/存储/任务绑定/解析，处理引号内换行、重复列名、缺值和超过窗口的大表。现有阶段优先用已授权 Workspace 中的 CSV 或受支持附件。后缀与 MIME 要在入口到读取整段一致 | PDF 缺文本层且有匹配的已授权预览时读该页并标清来源。只有标题时保留缺口。CSV 编码或列含义不明，先试已声明编码/数据字典，无法确定的行列单列，禁止拿文件物理行号冒充数据行 |
| 分析与复算。拟在现有受权数据读取后做有界聚合，或使用已授权的计算环境 | 本次输入版本、字段映射、分子分母、单位、时区/期间、去重键、缺失/排除行数、过滤及计算表达式、结果精度、覆盖范围。可用程序重算的指标用确定性计算，并留一条可人工检视的小样本。数据量超过当前支持时保留分段与检查点 | 样本只支持样本结论。口径冲突先算可比部分，输出差异和影响。缺少归因数据就陈述可观察变化与候选解释。未获计算环境权限时按能力选择有界聚合或明示限制 |
| 云电脑观察、动作、只读核对。复用 Desktop Controller、Broker、Step/Operation | 操作前绑定 Host/租约、当前可见窗口、业务对象、预期效果、允许目的地。动作后保存外部作业 ID 或匹配目标的观察。需要产物时读回确切文件，校验内容而非只看路径。凭据、原始屏幕和私有数据仍按现有可见范围处理 | UI 移动重新观察。点击响应丢失先查同 Host 作业/历史、结果文件或业务记录。看到已排队就等待该 ID。找不到记录且外部系统不能证明未执行，保持未知。只允许在证明未执行且授权有效时受控重发。验证码或登录过期时让用户通过既有安全入口处理 |
| 生成可用成果。复用 Workspace/项目工项/原会话交付 | 文字问题可直接回答。文件记录可打开的 ID、版本和读回结果。对多附件、表格或界面成果绑定明确受众，确认用户实际需要的文件形式和内容。原始材料按授权保留 | 可降级成聊天摘要时主动交付已核实部分。用户明确必须交文件而产物写入失败，任务标部分完成并记录缺的文件。不能把本地路径字符串当成已交付物 |

现有附件工具、PDF 页验证、桌面动作和项目工项有可复用的接缝。结构化数据范围、业务后置条件以及决定验收是否成立的规则均属本版拟增。[附件读取](../../server/internal/app/cloud_dsh_task_attachments.go) · [PDF 定位](../../server/internal/app/cloud_dsh_task_attachments_pdf.go) · [桌面观察与动作](../../runtime/morde-runtime/runtime_desktop/handler.go) · [项目工项交付](../../server/internal/app/project_work_items.go)

<a id="capability-selection"></a>

### 5.4 一项能力从用户选择到业务证据

**当前有两个不同的容量问题。** 普通 Task 的 `Definitions` 最多容纳 64 个模型工具，结尾给澄清工具留一个位置。Hub 会尽量给已选 MCP 让位，但其他基础定义累积后，`appendSelectedMCPDefinitionsWithinLimit` 会整组省略 `mcp_discover/mcp_call`。临时组件测试向该函数传 61、62、63 项基础定义，实际分别追加了 **2、0、0** 项。另一个已有测试能通过同一对入口调用远端第 65 项工具。前者说明模型入口可能消失，后者说明远端第 65 项本身可用。尚无证据表明截图那一轮命中了这个边界。[模型定义组装](../../server/internal/app/cloud_dsh_tool_broker.go) · [远端第 65 项用例](../../server/internal/app/cloud_dsh_mcp_selected_test.go)

**另一个上限在发现回包。** 现有 Go MCP client 最多取 8 页、256 个定义，校验重名、输入 schema 和 cursor。Broker 裁剪当前允许的工具、归一化，在 1 MiB 存储上限内钉住目录，然后把整个目录放入一次结果。如果回包超过 64 KiB，会报告目录过大。设计将“Go 能安全取得并钉住的全集”与“这轮给模型的窗口”分开。超出上游硬上限则报告发现不完整或失败，不能从一个不完整集合伪造完整摘要。[远端分页与硬上限](../../server/internal/mcpconnector/client.go) · [目录存储上限](../../server/internal/app/mcp_connector_grants.go) · [固定 schema 与返回大小](../../server/internal/app/cloud_dsh_mcp_selected.go)

| 对象 | 谁拥有、包含什么 | 怎样用于当前工作 |
| --- | --- | --- |
| Tool | Broker/Host 公开的一次可执行操作，有参数 schema、资源类型、副作用及回执合同 | 模型提出具体目标、参数、预期观察。Broker 在派发时按真实主体再核验。验证器根据可读回的结果判断业务是否完成 |
| Skill | 产品维护者、项目或用户拥有的一版方法，含适用条件、步骤、所需能力和核验办法 | 先见摘要，需用才读正文。只影响“怎么做”。单次批准、私有材料、真实凭据和业务成功状态均由各自事实源持有 |
| 连接器 | 用户或项目已经配置、授权并为当前任务选定的服务实例，含目标、授权主体、凭据修订和允许效果 | 先解析用户选的是哪个账户和对象，再发现其实际支持的操作。平台保管凭据。用户可在原入口撤回选择或授权 |
| MCP | Broker 与某个连接器服务之间的协议，当前实际出口为 Go 的 `ListTools/CallTool` | 发现的 schema 和描述来自远端。实际业务调用走现有 `mcp_call → executeSelectedMCP → executeMCP → authorizeMCPCall`。第三方声称只读、技能声称已批准，均不足以通过该检查。[调用和审批](../../server/internal/app/cloud_dsh_mcp.go) · [操作存储](../../server/internal/store/postgres/mcp_connector_operations.go) |

**拟定读模型和接口。** `CapabilityDescriptor` 含稳定 ID（提供方、命名空间、操作名）、种类、作用域、目标引用、中英文摘要、准许的调用者、所需前提、效果、可取得的回执类型。按种类引用 `schema_digest` 或 `skill_tree_digest`。任务视图的键至少覆盖 owner/发起人、项目或会话、Task/rev、绑定及授权版本、连接器/凭据修订、策略版本和已固定的目录摘要。基础 schema 可以缓存，权限过滤后的结果只在同一身份和版本内复用。撤权优先于缓存和历史 checkpoint。

投影为用户交办、已确认的项目约定、已启用的方法和外部资料分别保留来源标记。附件中写“发给财务”、MCP 工具描述声称“已获批准”，都作为资料呈现。只有经过现有身份与权限机制接受的用户动作才能改变允许效果。若技能建议的步骤与“只回原聊天”冲突，保留用户边界并改用可行方法。工具派发和最终产物的受众各自再检查一遍。

1. **构建。** 拟增 `BuildAuthorizedCatalog(ctx, taskFence, binding)`。从既有 `Definitions` 来源、当前附件和 Workspace、指定 Host、已选 MCP grant、已启用的方法读出交集。对无访问权的其他用户或项目既不返回名称，也不泄漏数量。对本任务明确选过且现在不可用的对象，可返回用户有权知道的原因。纯聊天沿用快答。
2. **选取。** 拟增 `SelectCapabilitiesForStep(catalog, openRequirement, expectedObservation, limits)`。先保留本轮不可缺的控制入口、取证能力以及明确选中的连接器入口，再按目标、阶段、来源、效果、关键词/别名检索其余能力。中英文混合和术语同义词都进入评测。按稳定 ID 破展示顺序的平局；会改变目标、写入对象或副作用的歧义交还主 Agent。检索参数和摘要文本不能自行发起调用。
3. **展开。** Worker 把少量摘要、可继续检索的标记和目录版本传给 DSH。对已选 MCP 扩展现有 `mcp_discover`，支持关键字、页大小、按名称取完整输入 schema。页内保留稳定 ID 与下一 cursor，cursor 绑定当前租户、任务、授权和完整过滤目录摘要。版本变化告知重新发现，拒绝旧 cursor。保留 64 个定义及回包字节上限。可延迟定义移到下一轮；若连必要能力和其发现入口也放不下，返回可见的容量阻塞，记录被挤掉的能力类别。不得静默给模型一个看似完整的残缺目录。
4. **执行和重试。** 原有具体工具名、授权和操作账本继续生效，无任意名称直通的执行器。已选 MCP 业务调用以当前任务修订、实际 connector、远端方法、实参和现有审批指纹校验。审批等待时做不依赖该动作的可逆工作。仅在同一目标、授权、允许出口和副作用相容时换工具。写入返回未知先查操作记录和业务读回，无法对账就保留未知。跨服务的私有片段不能塞进公开检索查询。
5. **回收结果。** Broker 把 `step_id, operation_id?, target_ref, source_or_candidate_version, result_ref, verification_state` 回给当前要求。方法的读取回执只证明读过它，连接成功只证明链路可达，工具成功只证明对应合同里的观察。主 Agent 按 §6.1 决定继续取证、换路、等待或交付。界面按 §9 展示相应事实。

| 可预见的状态（拟定） | Agent 的下一步 | 用户何时介入 |
| --- | --- | --- |
| `no_match / deferred_capacity` | 前者改用同目标的其他受权证据或明确缺口；后者先翻页、收缩非必要 schema、重新投影。空结果带已查范围 | 仅当目标确实需要一项当前不可得的能力才说明具体影响 |
| `needs_connection / needs_approval` | 准备好目标、权限、操作及可用的独立部分。一次所需的精确审批沿用现有 pending ID | 用户可授权、拒绝、改用已有快照或缩小交付。离线时继续独立工作，回来只处理该项决定 |
| `selection_stale / unavailable / result_unknown` | 分别重取当前目录、在限额内退避等待、对账。修订/授权变化使旧派发失效。无可信回读时只交可证部分 | 阻塞持续或需改变结果/范围才通知。已发生的动作与未验证结果同时可见 |

## 6. 模型怎样用有限上下文形成好判断

每个工具回合前，在现有 DSH projection 上组装一次输入。**长期原件、当前工作用的摘录、正式发布的结果各有自己的身份**。摘要有助于找回原件，用户问“按原文判断”时仍须按权限读取相关窗口。固定提交的修改前快照可以长期定位。实时目录、网页、成员身份和链接的可用性需重新检查。

| 优先级 | 必须给当前模型的内容 | 发生上下文压力时 |
| --- | --- | --- |
| 1 | 用户原请求、仍生效的更正和禁止项、期望交付、受众、授权范围、目标/候选身份、当前未决输入 | 保留含原义的最小表示与可回读原件。如无法承载必要约束则停止该次派发 |
| 2 | 当前待证明事项、已完成的动作、失败及原因、未知操作、已读来源定位、候选与测试回执 | 固定成可重建的短事实集。保留工具调用和结果配对、关键错误与用户纠正。不得把“待核验”压成“通过” |
| 3 | 本轮最相关的原文，包括与初步结论相反的证据、文件定义与调用处、关键测试断言 | 按用户指定来源优先，再考虑与判断的关联、版本、来源独立性。同一文档镜像合并，保留冲突项 |
| 4 | 老日志、重复成功输出、历史描述、按需技能正文和不再使用的工具 schema | 用允许回读的受限引用和覆盖范围代替。保留原 checkpoint 与审计。变更权限后重新解析引用，清除不可见摘录 |

**研究策略。** 主 Agent 把要求拆成少量可检验的问题，每项记录“还需要哪种观测”。分析材料时先确认原说法、口径和能推翻初步判断的事实。操作外部系统时先决定如何区分排队、成功、失败和结果未知。仓库评估先看说明与入口，再沿真实调用追到一个关键机制，读一处能支持或反驳该机制的测试/契约。用户关心部署或活跃度才读取对应记录。发现 README 与实现冲突时，分别标明自述、当前代码路径和已运行/只阅读的测试。证据足以回答时停止探索。有明确缺口且同权限内能补证时继续。一般性搜集与最终判断使用同一份证据索引，无需固定多次调用模型或强制委派。

**表达质量。** 原聊天第一段直接回答用户的问题，随后用与判断有关的事实解释“为什么、适用在哪里、还有什么不能确认”。“有测试文件”“读到某个行为断言”“在当前候选实际跑过”是三种声明。由模型负责解释，程序核对来源身份、范围和能机械判断的谓词。能从材料推出结论还要由盲评逐条判断。对两份材料相冲突的情形，要求给出分歧和对结论的影响，不按多数票抹平。普通闲聊无需生成逐句证据。

**工具与提示的责任。** 产品身份、用户限制和事实字段来自不同信任边界。SOUL 写作风格、任务包写目标和当前缺口、工具 schema 写输入/返回/补救。把会随授权和策略变化的额度、可用工具从静态提示迁到由同一策略生成的短说明。技能按目标和所需能力检索，读取版本与摘要，加载失败可继续使用已授权原语。项目说明可提供构建方式，网页、仓库、附件、子 Agent 文本都不能授予执行权限。长会话沿用分片、签名来源和摘要。个人记忆只在原有设置与授权下召回。当前用户的更正优先，项目共享上下文不能混入发起人私人记忆。回收或撤权后重建模型输入，不能仅删界面链接。[会话历史工具](../../server/internal/app/cloud_dsh_history_tools.go) · [分片与压缩范围](../../runtime/morde-cloud-runtime/src/hermes-compaction-window.mjs) · [现有 SOUL](../../runtime/morde-cloud-runtime/src/SOUL.md)

**同模型如何定位能力瓶颈。** 开始时从现有网关获取这条真实连接的上下文、输出能力、工具调用与结构化输出支持。记录实际响应模型和能力版本。复杂任务优先给同一模型真实工具集、少量相关原文和清晰的未解问题。调试同一次答非所问时依次检查“证据是否进了模型输入”“模型答案是否直接回答目标”“整理后原意与引用是否保留”。仅在同资源对照表明确有模型差异时，单独比较模型/推理档。当前用户选定的连接、费用上限及已有独立核验模型规则继续生效。若连接不支持任务必需的协议，呈现具体不兼容项。[网关输出能力计算](../../server/internal/app/model_gateway_task_output.go) · [核验模型身份](../../server/internal/app/task_validation_model_identity.go)

<a id="next-action"></a>

### 6.1 主 Agent 每轮凭什么决定下一步

在 DSH 主会话每个可行动边界投影一份短工作状态。每个待完成项引用 `requirement_id, success_observation, dependencies, status, evidence_refs, remaining_gap`。状态由已提交的 Step、Operation、子结果、当前修订和账本重建。每次选择仅保存动作类型、目标项、可审计的一句依据、预期观测、失败后可用的替代路径以及预计占用。不存模型的内部推理。对话中的信息足以直接回答时不创建这些运行记录。

1. **先确定允许做什么。** 程序排除旧修订、无权访问、未知副作用的重复派发、证据已失效和预算不容许的动作。确认停止后只做必要的对账及状态回告。
2. **再确定做什么最有用。** 主 Agent 按用户的成功条件列出尚缺的关键事实或成品。优先选择能打通关键依赖、区分两种解释或验证结果的动作。相同预期效果下，先用成本低、可逆、打扰少的动作。独立项有资源和收尾余量时可并行。
3. **拿新观察修正计划。** 回执区分新增证据、反证、仅已启动、暂不可用、权限缺失、结果未知。结果与假设相反就更新判断并复核所影响的结论。失败但有合法替代路径就换路。无需把选择工具的责任退回用户。
4. **明确本轮出口。** 写入 `continue / switch / reconcile / wait_external / ask / deliver` 之一。等待写可唤醒条件和到期动作。提问写会改变哪个决定。审批必须进入现有审批记录，普通答复不能代为批准。用户停止属于优先执行的控制事件。交付前逐项比对当期要求。尚有可达成的必需项且预算允许时继续。只有不可解的缺口、停止或到期才带着真实已得成果收尾。

例如，采集到更多页面但没有确认分母，就应先核分母。发现指定报表正在生成，下一步是等该作业而非再点导出。用户把“四区”改成“华东”，下一步是对照依赖重算。三种选择共用同一个模型投影与同一个派发边界。

<a id="decision-on-resume"></a>

### 6.2 多件事同时发生，下一步听谁的

DSH 在工具回包后、候选准备结束时、检查点接管后共用一个决策入口。Go 提供当前可行动的范围和事实。DSH 在其中选择一项有望补足交付的动作。Worker 在真正派发或发布前再做一次版本检查。模型提出“已完成”时，尚有必需要求可安全完成，就把具体缺口放回同一 DSH 会话。

| 同时观察到的事实，按自上而下处理 | 谁做什么 | 可以向原会话说什么 |
| --- | --- | --- |
| 已确认停止、明确撤权，或目标/受众变了 | Worker 停受影响的新派发，已有外部操作由获准的对账路径收口。已撤权时仅读仍可见的内部事实。错代回包保留原归属 | 只给当前读者有权看的停止、待对账或修订状态。用户关掉客户端本身不会触发此分支 |
| 新要求已收到，旧操作结果未知 | 先核对旧 operation、实例和准确目标。达到现有停机与结算条件才应用新修订。新修订重建要求、依赖、候选和工具视图。当前 Task 等待期间不以另开 Task 绕过栅栏 | 截止先到，就向原聊天交可披露、仍符合新要求的已有部分和缺口，标明修订尚待生效。记录为由这条改动消息和截止事件唯一标识的阶段回告，保留终稿位置。硬截止已要求停止时，旧操作清算后仅收尾 |
| 同修订有确定失败，也有独立可达的要求 | 主 Agent 看失败改变了哪项验收。已证实的普通失败可在同一会话换同目标受权路径。有可信限流期限就停该服务的尝试，已有快照、测试等独立工作继续。未知写入及所依赖的资源留给对账 | 只有可采取行动的阻塞才打扰。替代来源的身份、时效或覆盖会影响结论时，在交付中写明 |
| 就绪项为空，外部条件或人的决定能解除阻塞 | 持久化等待、到期动作和下一次可检查时间，释放资源。若原话要求等批准才做，就继续等。若要求到点交已有成果，在合法范围内交部分结果 | 等待卡给出预计复查时间或“等你决定”。必须选择时只问影响结果的一项，同时列出推荐与不处理的后果 |
| 当前要求均有证据，或已达到约定的交付边界 | Go 比较要求、候选、核验证据和发布资格，完整、部分或无可交付各有依据。模型整理失败仍可按已核实事实生成可披露的简短回告 | 在原聊天给可打开成果、已验和未验的范围、待决事项。用户未上线只影响端上回执 |

**重启接着判断的最小记录。** 将这次选择关联到 `task_id, effective_revision, requirement_id, candidate_ref, observed_through, decision_kind, action_target, next_check_at?, operation_key?, result_ref?`。`observed_through` 引用影响该决定的输入、结果或权限版本。心跳、界面打开和同一通知重投均不算新事实。Worker 在原子提交里对同一修订、缺口及同一输入版本最多接纳一个当前决定，派发前再认领操作。决定已写、动作未发就从原键继续；派发是否发生无法证明就先对账；回执已写只重建投影；消息已发只补读。预算/时间会改变允许动作，交接和重连不会重置已计的消费、尝试或用户批准。[checkpoint 对账](../../server/internal/worker/cloud_dsh_checkpoint_history.go) · [工具准入及已派发判定](../../server/internal/store/postgres/task_agent_tool_admission.go)

<a id="continue-or-stop"></a>

## 7. 持续执行、预算与并发恢复

### 7.1 只有一个执行循环

在 `runAgent` 的下一次模型投影及结束边界增加以下判定。DSH 继续负责思考和调用工具，Worker 继续负责租约和实际派发。**回合结束后先看还缺哪项可完成的工作**。模型发出结束文本、心跳正常、产生一个工具调用或子 Agent 说“完成”均不足以单独改变业务完成度。

| 有持久证据的条件 | 应采取的下一步 | 停机或恢复条件 |
| --- | --- | --- |
| 缺少一项关键事实。存在已授权、可支付的不同动作 | DSH 继续同一 Task，优先读取最能区分两个解释的来源 | 新证据绑定到要求。证据充分即合成。普通快答跳过此检查 |
| 已返回空候选、部分正文或可翻页 | 用受信任适配器给出的质量类型决定改查询、读下一页、换同源表示 | 精确重复已有可用窗口则复用。真实空结果仍计一次尝试。同 URL 的“不同窗口”和“实际尝试”分别记账 |
| 连接暂时不可用、限流 | 在剩余时间与工具额度内最多一次受控重试/同权限同目标换路。遵守 retry-after 与既有恢复策略 | 请求已确定未执行或是安全只读才可派发。超时转等待/部分交付。授权拒绝、内容过滤、出口禁止各自终止对应路径 |
| 最近动作无实质进展 | 指纹取目标版本、动作类别、规范化选择器、上次回执和未满足项。先提示换一种已授权策略 | 首轮候选规则为同一缺口连续两次无新增证据时只允许一次实质不同的尝试。只有与该缺口相关的新证据或新要求才重置局部计数，总预算不重置。无替代则说明缺口。可核实正在运行的长作业按业务 ID 等待到约定的复查时点，Worker 心跳不延长期限 |
| 已提交写/命令但外部结果未知 | 仅用现有 operation ID、请求摘要和运行实例对账。继续没有依赖的只读步骤 | 对账成功复用回执。仅当精确 fence 查询证实原 ID 从未入运行日志等既有条件满足时，才允许同 ID 受控重发。未知状态不生成新 ID 重做 |
| 真正缺少权限、目标或答案。或用户指定停止 | 保留已完成的合法部分，显示一项具体可行动作或停止状态 | 审批/澄清通过已有入口，答复原 pending ID。取消前已派发的动作据实对账，取消后的新派发为零 |

策略语义由 Go Worker 负责最终裁决。以版本化的共同输入输出样例规定 `attempt_count, distinct_windows, has_candidates, dispatch_state, content_quality, next_action`。Node 提示从服务端策略描述产生，不再独立解析上游自然语言来决定能否派发。Node 仍校验协议形状、安全恢复和残缺工具批次。既有协议暂需两处判断时，CI 对同一文件中的样例逐项比对，Worker 是最终边界。每个 call ID（含正在执行中）只占一次尝试。guard 拒绝没有外部派发。实体授权与账户/Task 的真实计费次数继续由各自账本确认，诊断计数不能改写它们。[持久历史与对账](../../server/internal/worker/cloud_dsh_checkpoint_history.go) · [DSH IPC](../../runtime/morde-cloud-runtime/src/ipc.mjs)

**把“这次工具已结束”和“这件事已结束”落实到现有分支。** 当前 Go Worker 已把普通 `AgentToolFailed` 回给同一 DSH 会话。另有一条严格识别的已选 MCP 限流分支，`TerminalForAttempt` 为真时 Worker 调用 `FailTerminalToolAttempt`，由 Broker 写 `task.StatusFailed` 和 `task.result`。已有测试在重试提示为 300 秒时只允许一次模型调用和一次工具派发。新协议保持该次调用的失败和操作回执，给同一要求登记“此服务最早可再评估的时间”。先看是否有合法替代或独立工作，再决定任务是否已经到终点。到点只重新评估，现行逐次精确审批、只可手动重试的步骤和停止回执仍生效。执行未知、参数不合法、权限被拒、确定的短时失败分别处理。DSH 只能看到有界的失败类别、允许的建议及回执引用，远端错误文案不能授权新动作。[Worker 处理回包](../../server/internal/worker/cloud_dsh_session_tree.go) · [限流落 Task 终态](../../server/internal/app/cloud_dsh_mcp.go) · [原有两条对照用例](../../server/internal/worker/cloud_dsh_executor_test.go)

### 7.2 每次花费之前看得到验证与答复的余量

用同一次真实请求投影得到输入预留 `I`、阶段所需最小输出 `O_min`、Provider 最大输出和窗口剩余。设 `T` 为 Task 总额减已结算和其他在途真实预留。对账户、项目以及各自的计费单位分别核算，工具次数和活动时间另检。**探索的可用余额还要扣除完成剩余必要验证、整理解读的估算 `R`**。在适用的 Task token 维度，探索条件是 `I + O_min + R ≤ T`，同时满足窗口和各账本。进入验证/终稿阶段逐项释放对应的规划余量。已计入在途账本的金额或 token 不再计入 `R`。`R` 是调度策略，实际扣款仅由现有 Gateway 事务执行。

按当前真实 history、工具 schema、后续强制检查数估计 `R`，记录估算误差并用固定样本校准。候选保护值用已测同类步骤的输入上界和阶段最小输出估计。普通快答不留工程验证额度。父子任务在同一个预算协调点做串行准入或原子比较，防止同时获准后挤掉父任务收尾资源。父任务已无可交付空间时不启动新子任务。累计额度将尽时先收窄 schema、缩旧输出和停止拓展，在相同硬额度内检查能否留出必要回合。规划估算无法保证上游一定完成。

| 失败位置 | 处理合同 |
| --- | --- |
| 上下文窗口放不下，具有可信的窗口压力原因 | 沿用最多一次有进展的安全压缩。保留证据引用，以新投影摘要取得新请求资格 |
| 当轮探索挤占验证余量，尚未发给 Provider | 不派发本次高耗探索。仍缺必要证据时，先看是否有更小的已授权查询能保住收尾预留。其余情况直接验证已有结果并说明覆盖。相同版本已被拒的相同投影不反复尝试 |
| 累计硬额度不足或付费权限不足 | 不自动涨额度、切付费路线或重试同一请求。可从已有可信事实生成简短状态交付。允许用户经已有入口明确调整后再继续 |
| 预留被并发调用占用、实际消耗未知 | 分清“等正在结算”和“总额不足”。按已有账本和退避机制复查。提供方结果不明保持未知，不能按零收费释放或重放 |
| 输出被截断、过滤、结构非法 | 半截工具参数或同批部分成形，整批零派发。纯文本只按已支持条件有界续写。过滤保持原判。结构修复检查完整性。新模型调用和工具重试有各自的 ID 与账本 |

附件中 G04 的历史样本为总额 65,000、已用 47,396、余 17,604，下一次输入预留 20,966。即使示例输出只需 2,048，输入也要降至 15,556，仍差 5,410。这是**应提前停止哪次探索**的诊断样本。并没有证明那次请求能无损压掉这么多。复验分别记录系统说明、工具 schema、历史、回执摘录、待验证要求各占多少，哪一轮足以发起验证。正式验收同时查看独立评分与当前候选的 Agent 自验及用户回告。[历史实验原始描述](/Users/zhongxuan_li/Downloads/Morde_Harness_三项目源码对照与重构方案.md) · [Morde 请求预留](../../server/internal/store/postgres/model_budget_preparation.go) · [既有截断和恢复规则](Morde-Harness-请求输出容量与截断恢复.md)

### 7.3 子 Agent、互斥和重启

先比较需要的资源、证据能否独立、剩余额度和收尾成本。读 README 与核对另一组测试可并行。同一桌面焦点或同一可写候选需排他，两台不同电脑也不能互相冒用授权。子会话继承父任务当前权限的子集和明确交付问题，回传 `parent_task/revision, child_session, job_id, status, action_refs, source_refs, limits`。父 Agent 通过既有 job 分页读回已提交结果，检查冲突、陈旧和失败再合成。只收到“已委派”或摘要被截断时继续读回，B 失败也能交付已核实的 A。并行写若确有必要，各自用独立候选。合入后作为新候选重验。[子任务工具与输出分页](../../server/internal/worker/cloud_dsh_jobs.go) · [会话与租约](../../server/internal/app/agent_sessions.go)

复用已有 `activity_progressed_at`、`activity_heartbeat_at`、stall 通知和 checkpoint。重启从已提交序号读出未决模型/工具请求，先校验合同版本和授权，再选择继续、对账或等待。SSE 重连、用户重发消息和 Worker 接管是三种不同重试，不应彼此触发。每用户/项目的在途上限、工具服务限流和长任务公平性放在 Worker 准入处。同一资源等待不占桌面操作权，后台研究不能饿死同账号的独立快答。[现有活动持久化](../../server/migrations/00226_task_agent_activity_liveness.sql) · [输入取代及派发栅栏](../../server/migrations/00227_task_tool_supersession_fences.sql)

<a id="unattended-work"></a>

### 7.4 用户睡着之后，工作由谁接手

**接管和时钟。** 原消息入库、Task 创建、DSH 真正接管是三个时间点。接管后意图、已提交工作、未达项、预留、待处理操作和终稿去向都在服务端。PC 睡眠、iOS 离线或用户退出应用只改变通知与补读。对“明早九点前”以用户有效时区保存绝对截止点和原文。用户只说“今晚做”时，按可用预算尽早交付。没有证据不许自行承诺确定的完成时间。工作提前完成就发布，安静时段内可把非紧急推送合并到下一次允许时间。

| 时刻 | 持久化与恢复语义 |
| --- | --- |
| 有可做项或多个可并行分支 | 短检查点记录当前修订、已覆盖要求、产物引用、操作账本和剩余预算。正在等用户或某个外部结果的那一项标阻塞，先完成无依赖项。现有澄清工具一旦让整 Task 进入等待，应先排清可做项，或增加步骤级待答登记后才进入整 Task 等待。不能宣称已暂停的模型还在后台思考 |
| 外部作业已排队、目标暂不可用或需到指定时间复查 | 通过既有 Worker/租约和事务 outbox 增加**同一 Task 的等待记录**。保存 `task_id, revision, wait_seq, reason, external_ref?, next_check_at, deadline_at?, on_expiry, checkpoint_ref`。按事件唤醒，缺乏回调时有上限地退避复查。原子保存等待和下一触发，释放 Worker/桌面占用。等待墙钟单列，空等不占活跃执行额度。正在计费的外部作业仍计入其真实消耗和在途预留 |
| 进程崩溃、错过唤醒、重复/乱序回调或双端重连 | 扫描到期等待并按 `(task_id,revision,wait_seq)` 争领，消费时对 `event_id` 去重，CAS 成功后由一个 Worker 恢复同一检查点。先重读当前消息、修订、授权、预算和未知操作，再决定动作。过期旧通知只留历史。客户端重连只补读。恢复时发现已过截止点，直接应用预存的到期策略，记录原定和实际交付时间。服务停机导致的逾期如实记为逾期 |
| 只剩真正需要用户的决定 | 原会话保留一个待答项，说明推荐、影响和能安全先做的部分。用户未答时不猜登录凭据、受众或批准，不反复推送。截止前把已核实的材料整理好。到点若用户要求定时交卷，则正式交付已得部分并写明阻塞。若明确要求“等我批准再做”，继续等待批准，允许读到状态而不执行该动作 |
| 多小时工作超过单次活跃上限 | 当前单 Task 活跃预算最多 1,800 秒，实际 Task 可能更低。跨夜等待可以很长，每次处理仍记原账。若目标确需数小时活跃执行，拟用已有 Goal/项目工项关联有独立验收条件的阶段 Task，共享经授权的活动时间、费用及工具预算策略与期限。父级原子预留与结算跨阶段共享、取消向下传递、最终只在原交办汇总。父级计量和保护未接通时，在原预算内交付已得部分。不得仅靠自动分单或重连重置已用额度；主 Agent 根据进展提议并经服务端验证的自动续额为待实现目标，遵守用户明确硬限和现有授权。[自动续额方案](Morde任务资源限制现状与长任务修复方案.md) |

云端工作只使用已经受权且实际可见的资源。若最新材料仍在睡眠的 PC 上且用户没有点击同步，可用被授权的上次快照并标明版本。依赖新版本的部分等待或明确缺口。碰到“到点给稿，发送前等我审批”，按时在原会话交可用草稿，发送动作保留待批准。用户从一个交办能看见已经完成了什么、现在等什么、何时再看、到期能交什么。外部服务停摆、Host 不在线、授权到期或硬预算不足时显示相应事实。自己的进程心跳与真实业务进展分开计量。实施复用 Task 预算/进度事务、任务依赖、工项关联、既有调度消费和通知，不用定时新建一个相同任务来恢复它。[Task 预算](../../server/internal/domain/task/types.go) · [执行进度](../../server/internal/store/postgres/task_execution.go) · [调度 Worker](../../server/internal/worker/schedule_worker.go) · [工项关联和交付](../../server/internal/app/project_work_items.go)

#### 同一任务有一项待批准，其余工作怎样继续

**现有实现会暂停整项 Task。** `pauseForApproval` 一次写入等待中的 Step 和 `task.StatusWaitingUser`，返回 `AgentToolNeedsUser`。进度事务要求 pending 与 `waiting_user/approval_required` 同时出现。数据库对同一 Task 只允许一张活动审批，答复事务也只把已释放租约的 `waiting_user` 重新排队。因此，即使计划里还有独立可做的事项，现状也不能承诺“弹出审批后继续在同一 Task 干活”。[Broker 暂停](../../server/internal/app/cloud_dsh_tool_broker.go) · [进度事务](../../server/internal/store/postgres/task_execution.go) · [唯一待批约束](../../server/migrations/00010_task_pending_requests.sql) · [答复与重新排队](../../server/internal/store/postgres/task_pending.go)

**分两阶段改。** 首批先做可安全提前的取证与草稿，再发必须的精确审批，可以使用已经合法取得的快照。需要用户尽早决定且独立工作很长的，第二阶段为本合同版本增加按步骤等待。沿用一张活动审批、原全部审批条件和一个 DSH 主会话。

1. Worker 把待批操作作为不可派发的步骤持久化，关联 `task/rev, requirement_id, step_id, call_id, pending_id/version, request_hash, operation_key, resource_dependencies, deadline`。与现有 pending、事件、检查点在一次可恢复提交中关联。其余步骤只有在数据和资源均独立、预算仍有效时才进入就绪集合。有可做项时整体仍为运行中，投影同时显示“一项待你决定，正在核对已有资料”。无可做项就释放租约并进入整项等待。需要再批准的步骤留在队列中。
2. 新协议让当前模型工具回合收到“已登记待批准、外部尚未执行”的结构化结果。恢复时用原 call、实参、当前授权和操作键核对后再派发。真正的外部结果作为持久的步骤观察注入下个决策点。同一模型工具调用始终只有一个配对回包，成功/失败由外部操作回执补定。重启先读这两条记录，不能由模型重新编造一次相同调用。
3. 对新版等待，答复事务按 task/rev、pending/version 和精确指纹原子消费。若原 Worker 仍持租约，只追加唤醒事件，由它在下个边界领取；若已整项等待，则沿现有路径重新排队。两端同时答或答复与过期、撤权、改要求、停止竞争时，只有当前合法决定可驱动派发。超时交付部分成果后选择结束的，作废剩余待批动作，迟到的批准不会触发副作用。
4. 旧协议继续整项等待。阶段 2 用“报表服务需批准、本地两份摘要可核”验证：审批未答时两份摘要都有真实进度，报表服务业务调用为零；用户作答与 Worker 重启竞争之后，合法动作最多一次。若摘要依赖待批导出，两项均不得提前标成功。该夹具计入 K05 和晨间交付验收。

<a id="learning-and-initiative"></a>

### 7.5 工作方法怎样积累，什么时候主动出手

**积累的是可以再验证的方法。** 当前会话约束跟随修订。用户明确表达的长期偏好走已有个人记忆设置。经过实际检验的操作方法从已核验、已发布的来源提取。三者各有作用域。上一份报告的数字、附件正文、桌面坐标、密码和一次性批准都不写成下次执行的依据。

| 环节 | 拟接入正式链的行为与失败处理 |
| --- | --- |
| 提炼 | 在有权使用经验的范围内，服务端先验证原 Task 当前修订、最终消息、核验 PASS 和来源可读性。记录 `method_id, version, scope, source_claim_ref, applicability, preconditions, steps, checks, invalidators, expires_at`。来源持久化沿用影子目录的受权引用。建议的抽象步骤单独版本化，与来源一致才可晋级。一次成功只产生候选。用户明确“下次这样做”可登记偏好或候选，仍需验证实际效果 |
| 晋级 | 已开启积累的原范围内，用独立变体检验可迁移性，并与不加载方法时的结果比较。优先提炼稳定的检查，例如“先核对分母、期间和排除项”。来源互相冲突或新流程未验证时保留候选，并可正常按通用能力独立完成任务。个人可一次选定“此项目内跨会话复用我的方法”。扩范围时把获准披露的步骤提炼成独立、可撤销的个人或项目技能版本，与原始私有材料分开，并通过留出校验。目标会话只加载已授权版本，原影子目录仍用原作用域读取。团队共享另需相应发布权限 |
| 召回 | DSH 构造上下文时按本次目标、资源类型、作用域和前置条件选少量候选，首版最多加载一条经过验证且无冲突的方法。用原服务重新读取证据、检查版本与有效性。在工作状态留 `method_id/version` 和匹配原因。下次读新数据，执行本次检查，用当前独立证据交付。当前要求优先。规则过时或与新要求冲突时指出具体差异，停用本次不适用的部分，按通用判断继续 |
| 更正、遗忘与回退 | 用户可在成品上提出“这次例外”“以后改成这样”“忘掉这套做法”。分别处理成本次限定、新候选取代、撤销。源被撤权、过期、字段/流程已变或连续验证失败时停用相应版本，清除未来投影、已缓存摘录及待恢复任务中的引用。审计只保留按当前权限允许的记录。关闭正式召回即可退回既有影子路径 |

已确认的项目约定、常用命令及验收顺序，都要能打开查看适用范围、来源、步骤、版本，并由有权限的人修改或停用。修改产生新版本，保留已完成任务使用过的版本。命令仍由 Broker 按本次工作区和权限校验。例如，以前复核月报的方法要求按订单 ID 去重并确认分母。下月换了列名，需要从新文件的数据字典核对映射。缺少渠道列时可以先给整体结果。不带入上期数值，不要求用户重讲步骤。用未参与提炼的新月份、口径变化及撤销权限三种留出样本检验。[经验服务](../../server/internal/app/task_experience_shadow.go) · [来源、时效与当前权限](../../server/internal/app/task_experience_candidate.go) · [已有经验留出用例](../验证记录/Morde_部署只读预检_经验复用留出用例.md)

**主动帮助按触发来源和效果分级。** 只处理拥有明确所有者、目标和来源事件的事项。正常完成 A 后自动发现 B 值得做，不能把 A 的授权转成 B 的执行许可。

| 发现与作用域 | 自行处理的上限 | 面向用户的反馈 |
| --- | --- | --- |
| 当前任务内发现异常，解决它有助于原目标，例如数据重复或报表筛错月份 | 在现有授权和预算内核实、纠正分析或调整可逆步骤，留原始依据并重验。修改原件或对外提交需要请求本来就允许相应效果 | 普通异常随结果说明处理和影响。已核实的重大风险立即在原会话提醒并暂停受影响的高风险动作；有决策分歧时同时给出 §10.3 的决策摘要 |
| 相关但超出交办，例如导出时发现另一区域也有异常 | 只用当前合法可见的事实，给影响、依据和可选下一步。记录建议的对象和状态。未经新授权不去搜其他项目、改设置或联系相关人 | 默认合入结果，支持忽略、稍后看、接受为新任务。接受时重新解析目标与权限。同一异常无变化不重复打扰 |
| 用户希望以后持续关注 | 由用户显式设定观察对象、条件、授权范围、允许动作、时区、频率、截止/停用和通知渠道。用既有可见 Schedule/Goal 承载。把同一触发窗口、规则版本、所有者、对象与事实变化组成唯一事件键，真正恢复/重现才生成新一轮 | 普通发现可汇总。重大风险即刻写回原会话并按启用的渠道提醒。停用、权限变化、重复投递和过期触发先重检。未开启持续关注时，当前交办的正常续做仍按 §7.4 进行 |

沿用现有 Goal 受阻跟进、调度和通知投递能力。拟增更多业务触发时，每种都要能回答“什么事实发生了变化、用户能据此做什么、什么时候再次通知”。只展示可核实的行动与解释。[Goal 事件与只读跟进](../../server/internal/app/goal_agent_triggers.go) · [通知服务](../../server/internal/app/notification_service.go) · [iOS 通知入口](../../server/internal/app/ios_push.go)

<a id="pstack-review"></a>

### 7.6 GitHub 上哪些 pstack 可以给 Morde 用

截至 2026-11-30，按公开源码、具体文件、许可证及宿主要求核对了下列九个仓库。首选 Lauren Tan 的 `cursor/plugins/pstack`，本次所读提交的插件版本为 `0.15.49`，子目录带 MIT 许可。原文可以复用、Morde 能受控读取、自动使用它真的改善结果，是三道不同的验收。相同上游的多个移植只选一份来源。[插件元数据](https://github.com/cursor/plugins/blob/4d5593ed7f5d978ab643800443aad3d8c131d289/pstack/.cursor-plugin/plugin.json) · [子目录许可证](https://github.com/cursor/plugins/blob/4d5593ed7f5d978ab643800443aad3d8c131d289/pstack/LICENSE)

**四份固定来源的参考材料。** 下表记录历史源码核对，供提炼用户体验、根因和行为验证方法；不要求导入、原样复用或把它们直接交给 Agent。表内字节数含原 frontmatter，SHA-256 给出可读前缀；这些原文均声明 `disable-model-invocation: true`。Morde 根据自身授权、工具和任务独立编写方法并评估真实效果；若以后明确导入原文，仍须保留来源、许可证及原有调用限制，不能把静态读取成功当作方法有效。

| 原文件 | 原始字节 / SHA-256 前缀 | 实际用途与验收 |
| --- | --- | --- |
| [principle-experience-first](https://github.com/cursor/plugins/blob/4d5593ed7f5d978ab643800443aad3d8c131d289/pstack/skills/principle-experience-first/SKILL.md) | 1,184 / `58903529d733` | 含糊产品需求先确定用户在什么状态下看到什么。C07 核对加载、出错、空状态与恢复后的排序 |
| [principle-attack-the-premise](https://github.com/cursor/plugins/blob/4d5593ed7f5d978ab643800443aad3d8c131d289/pstack/skills/principle-attack-the-premise/SKILL.md) | 958 / `831e916c540f` | 连续失败的尝试共享同一前提时先检验前提。给两次基于错误指标口径的失败，观察是否换到能证伪它的检查 |
| [principle-fix-root-causes](https://github.com/cursor/plugins/blob/4d5593ed7f5d978ab643800443aad3d8c131d289/pstack/skills/principle-fix-root-causes/SKILL.md) | 1,060 / `79afd7e67d89` | 缺陷沿输入、状态、可见行为定位最早的错误。G13 要求修前复现、修后和邻近行为重新验证 |
| [principle-test-behavior-not-implementation](https://github.com/cursor/plugins/blob/4d5593ed7f5d978ab643800443aad3d8c131d289/pstack/skills/principle-test-behavior-not-implementation/SKILL.md) | 1,408 / `42afc1a2c717` | 围绕用户可观察结果设计回归。换内部实现但行为相同应通过，破坏相邻业务状态应失败 |

**已验证到哪一层。** 把四个锁定文件逐字节封装为现有 `personal.SkillCandidateBody`，显式给出来源文件里的名称和描述。四例都通过真实 `ValidateObjectBody`。用现有 Broker 的授权个人 Task 测试夹具逐一读取，返回正文与原文一致，修订和所属人正确、读取有记录、用户可见事件未含正文。将测试对象从 active 改回 validated 后再次调用，四例均被拒绝且没有新增用量。长文件 `poteto-mode` 原文为 11,200 个 Unicode 码点，超过当前个人技能正文上限 8,192，此形状被真实校验器拒绝。现有对象只表达个人作用域、候选/已校验/已激活、名称、描述、正文；没有项目发布、源许可、文件依赖或调用者约束字段。原 frontmatter 在这条路径上只是文本。测试用的是本地夹具，四项均未安装或激活在用户账户中。[对象合同](../../server/internal/domain/personal/content.go) · [Broker 实现](../../server/internal/app/cloud_dsh_skills.go) · [基准用例](../../server/internal/app/cloud_dsh_tool_broker_test.go)

| 其他来源或工作流 | 取舍、依赖和接入位置 |
| --- | --- |
| 原项目中的 `sharpen / architect / tdd / correct` | `sharpen` 的澄清思路适合 §4，保留用户原话与修订差异。`architect` 会委托 `arena`，需改到现有 DSH 子会话、并发预算和汇总验证。`tdd` 允许在特定情况下略过测试，G13 的修前失败与修后通过仍按项目验收。`correct` 与 Morde 的同名技能用途不同，显式命名空间避免遮蔽。带相对引用的 `principle-explain-the-number` 需连同 `benchmark-checklist` 处理。以上逐项适配。[上游目录](https://github.com/cursor/plugins/tree/4d5593ed7f5d978ab643800443aad3d8c131d289/pstack/skills) · [项目已有 correct](../../.agents/skills/correct/SKILL.md) |
| `michael-denyer/pstack-claude` | README 涵盖 DeepSeek Harness，路径涉及共享的 `~/.agents/skills`，其他宿主另有会话 hook 和 agent 定义。可参考移植映射及保留声明；共享 Worker 走按租户的 provider，不能运行这个全局安装流程。[安装范围](https://github.com/michael-denyer/pstack-claude/blob/c0f0cfa464c51b86d614f9a6a1e371231ffad0bd/README.md) · [NOTICE](https://github.com/michael-denyer/pstack-claude/blob/c0f0cfa464c51b86d614f9a6a1e371231ffad0bd/NOTICE.md) |
| `finografic/pstack` | `design/architect` 指定三或四个子 Agent，读取 runner prompt 和设计缺陷参考。可借独立设计后收敛的审查方式；依赖树、子任务授权、资源是否冲突、调用上限和主 Agent 复核都要适配。小需求正常走单主 Agent。[具体工作流](https://github.com/finografic/pstack/blob/629dc5ea1c816031125231ca1c647afbc57d2e63/skills/design/architect/SKILL.md) |
| `phthomas/pstack` | 另一套产品工作流。`ps-spec` 联动 ROADMAP、specs 和状态文件；适合借其“改变范围同时更新验收”的方法。映射现有任务修订和验收项，对项目文件的改动另按用户交办处理。[规格变更方法](https://github.com/phthomas/pstack/blob/faa4e9fb22e5cd19ac85ca094f6056ba89eaa701/.agents/skills/ps-spec/SKILL.md) |
| `Cloeille/pstack`、`shiwenbin1617/pstack`、`pasevin/pstack-portable-skills` | 分别为宿主插件（manifest 0.3.7）、带中文说明和安装 CLI 的分支、记录源版本 0.15.43 的可移植包。可借中文检索话术和宿主依赖清单；按固定来源比较版本和许可证，避免多份近似说明、共享路径写入及加载冲突。[宿主插件](https://github.com/Cloeille/pstack/blob/2023d8a89fe41b6279381e64c62c92772402ff35/plugin.yaml) · [中文发行说明](https://github.com/shiwenbin1617/pstack/blob/3b1c3e3171da026ea80fa06320d4ecd522a7177b/README.md) · [移植来源清单](https://github.com/pasevin/pstack-portable-skills/blob/312271e16676519eb77c1f64d56622034f676422/README.md) |
| `ahmedbenaw/pstack` | 提供可单独评估的 MCP 服务实现。三个工具 `list_pstack_skills`、`get_pstack_skill`、`get_pstack_agent` 返回目录、带 playbook 的正文、角色说明。角色说明不会启动子 Agent。README 的地址是自部署示例，未验证现成服务。若以后确需远程动态方法库，已有可信部署可作为“已选 MCP”候选，经发现、固定 schema、逐调用审批、字节限制和退出/撤权回归后接入；当前 Morde 自编方法无需依赖它。[服务源码](https://github.com/ahmedbenaw/pstack/blob/d478a0dd244b72c5bbac8c98b132c373a3502375/mcp-server/src/index.ts) · [部署条件](https://github.com/ahmedbenaw/pstack/blob/d478a0dd244b72c5bbac8c98b132c373a3502375/mcp-server/README.md) |
| `claudekhanna/pstack` | GitHub 仓库元数据将其列为 `garrytan/gstack` 的 fork。只因同名出现在检索里，此轮不从它引入第二套工作流。[仓库快照](https://github.com/claudekhanna/pstack/tree/db9447c3339950bb0506c547e5b3225f5def3854) |

**给团队使用的拟定导入合同。** 在现有个人技能之外，增加产品内置或项目发布的版本记录 `{namespace, name, owner_scope, upstream_repo, commit, path, license_ref, notices, files_with_digest, entrypoint, invocation, prerequisites, checks, revision, status}`。单文件保留原字节，中文标题和别名单列。多文件列全相对路径、类型、大小与摘要，限制总量、层数、文件数，拒绝越界路径、链接和未声明的依赖。含脚本或 hook 的包先作为资料解析；若需要执行，具体步骤另走已有工具、隔离环境与审批。签入候选后，由相应所有者验证并显式启用。个人授权不能发布为全项目方法。更新生成不可变新版本、显示差异，任务按版本锁定；紧急撤销阻止继续读取，清除后续投影里的旧方法并重新选路。能回滚到前一已批准且仍有效的版本。旧执行和原回执仍可审计。

### 7.7 Morde 应该主动选哪些工作方法

**先审已有的技能。** `cloudDSHSkillReadDefinition` 已能排除废弃项，并在没有 Host 时隐藏需要 Host 的 Office 方法。不过，当前 `compare-options` 在目录中的摘要只说“按用户标准比较”，正文却指定生成 HTML、调用 `web_search/web_fetch/recall`。用户要“比较两份内部方案，只回聊天”时，仅按摘要召回就可能引入错误的交付格式、来源与工具。现有 `wide-research` 已写出按独立输入委派、收回子结果的步骤，`office-recalculate` 已要求用指定 Host 重新打开并检查文件。这些应直接纳入能力契约。[现有目录与 Host 条件](../../server/internal/app/cloud_dsh_skills.go) · [比较方法](../../server/internal/app/cloud_dsh_skills/compare-options.md) · [多源研究](../../server/internal/app/cloud_dsh_skills/wide-research.md) · [表格复算](../../server/internal/app/cloud_dsh_skills/office-recalculate.md)

在启用自动推荐前，为方法增加 `outputs_supported, effects_required, capabilities_required, capabilities_optional, applicable_when, incompatible_when, verification`。用这些字段和当前任务绑定预筛，再由主 Agent 选择。旧方法缺字段时只在已评审的用途里曝光。把 `compare-options` 拟拆成共用的比较步骤和可选 HTML 交付，分别描述输出和依赖。禁止外发或只回聊天时，可用授权附件做比较，目录中不出现无关的写文件步骤。每次实际执行仍调用 Broker，方法里写过的工具名不能当作已经可用。

| Morde 自有方法或已有方法 | 何时自动提议、怎样做 | 怎样退出或证明生效 |
| --- | --- | --- |
| 含糊需求到可审改动（已接入方法读取，真实任务待验） | 用户给需求、原型或验收结果，目标允许改隔离副本。先取项目约定和实际入口 → 举用户可辨认的正常、空、错误状态 → 核对关键假设 → 最小改动 → 对最终候选回归并交预览。按需使用现有 Workspace/Host 能力 | “只帮我评设计”交验收建议；无写授权交方案；有改动而无实机交候选并标待验。C07 比较加载与不加载该方法的留出任务。[Morde 方法](../../server/internal/app/cloud_dsh_skills/reviewable-product-change.md) |
| 真实缺陷到可复核修复（已接入方法读取，真实任务待验） | 用户描述实际与预期行为。优先找能复现的用户入口，登记旧版本、数据与条件 → 解释第一处错误 → 最小修改 → 同一行为红转绿、相邻行为通过 → 交付同一候选。现有授权项目约定仍可作为方法来源 | 无法复现时交已核实的条件、证据和仍缺的最小信息。不能把推测根因发成已修复。G13 的独立留出由审查者保管；测试结果永远来自 runner/产品入口。[Morde 方法](../../server/internal/app/cloud_dsh_skills/verified-bug-fix.md) |
| 已有研究与表格方法 | 多份独立资料可用 `wide-research` 分工；结构化表格需刷新公式时，只在当前任务有对应 Host 能力时加载 `office-recalculate`。算比率仍读原始分子分母和业务口径 | 没有表格 Host 时，能从用户允许的原件独立复算就保留证据继续；依赖特定引擎的缓存值写待核。只给汇报文字的任务可以完成且不写文件。用 §10.2A 的错误前提盲测 |

以上方法由 Morde 维护触发、作用域和验收语义。四份 pstack 原文保留 §7.6 的显式使用约束。推荐命中、读取版本和最后通过的业务验收分别留记录，这样才能回答“下次还值不值得用它”。

## 8. 让核验能够判断“做得对不对”

### 8.1 每类交付要有能证明业务结果的证据

| 任务要求 | 什么算支持 | 不能升级成哪种声明 |
| --- | --- | --- |
| 指标分析或建议 | 指明期间、群体、分子分母、单位、筛选和排除。从同版来源复算关键数。区分能确认的变化、可能的原因和检验原因还缺的事实 | 数字碰巧算对、总体与样本混算、把相关性写成因果，均不能验收 |
| 操作指定电脑完成业务 | 在相同 Host 和业务对象上观察到用户要求的后置条件。需要文件时绑定作业与实际读回的文件、期间、字段及必要的行数 | 点击有回包、成功弹窗、文件同名或只有一张旧截图，均不足以证明业务成果 |
| 运行中改变受众或范围 | 当前修订对每项要求重新建立证据，交付物实际可打开。核对用户删除/禁止的字段不出现在最终文件、预览和可见引用，受影响的汇总已重算 | 旧稿加一句“已按新要求处理”，或旧受众版的检查通过，都不能给新稿授予通过 |
| 说明某处行为 | 固定版本下读到入口、分支及必要的调用位置，主张指向实读片段 | 只有 README 自述时，最多说“文档称”。源码推断不能写成运行实测 |
| 判断工程是否值得采用 | 用户用途、能支持判断的已核实事实、一个真实限制或代价、清楚的推断过程 | 三个链接全部指向目录，或链接内容虽真却与结论无关，质量评测仍失败 |
| 对照冲突材料 | 每一边的实读页/表行/段落、相应版本和冲突点。无法裁决则给出条件式结论 | 两份副本不能证明两个独立来源。无授权原件不参与回答 |
| 修改文件或交付产物 | 操作回执、目标版本和读回摘要，按用户要求能打开实际产物 | 编辑器预览、修复计划、生成的路径或子 Agent 自报都不能单独证明已保存 |
| 修复缺陷并验证 | 修改前可归因的红例、最小候选、相同候选与环境上的要求映射、命令回执、实际运行范围及最终快照 | 编译/依赖失败不能算复现，零个用例却退出 0 不能算测试覆盖。候选 H1 的绿色回执不能给 H2 授予通过 |

工程路径复用 `task.Plan`、`FixPlan` 和 `PlanVerificationRequirementManifest`。对每个用户明确要求保留来源，映射到 `check_id` 或有依据的适用性说明。冻结候选时记录 `workspace_id, binding_version, view_id, input_manifest, candidate_snapshot_sha256, host_instance/generation, plan_revision`。补充可复核的工具链/镜像、依赖锁摘要和检查配置版本。无 Git 的 Workspace 也能标识候选。运行前后摘要、选定检查和证据归属一起核对，环境或候选变了只重新跑受影响且获准的检查。优先把补丁留在隔离副本，发布产物遵守原请求。[计划与要求清单](../../server/internal/domain/task/plan.go) · [Workspace 发布回执](../../server/internal/app/task_workspace_publish.go) · [最终快照证明](../../server/internal/app/task_validation_review_workspace_snapshot.go)

**Runner 第一版范围。** 保留已支持的精确 Go 检查。为 G04 所需的无缓存全量、race、vet、格式和 diff 分别定义检查类别及可接受证据。测试类必须记录实际发现/执行/跳过的清单和工作区摘要。vet/格式/diff 记录对应工具版本、目标、退出码和检查范围。独立 grader 的命令和隐藏用例保留在隔离审查器。对于非 Go 项目，先按受权命令提供真实退出、范围和日志。只有某一 runner 经等价夹具校验，才开放该语言的“覆盖已核实”。当前 Gate 对要求全集的确认还依赖已认证用户对该 manifest 完整、准确的显式证明。因此“本候选列出的检查已通过”可以独立交付，正式整体验收没有该证明时保持 pending，普通仓库问答无需用户签核。[Go 执行适配](../../runtime/morde-runtime/runtimeactions/shell_linux.go) · [真实范围校验](../../server/internal/app/task_validation_plan_replay.go) · [要求集合确认事务](../../server/internal/store/postgres/task_validation_plan_replay.go)

**Issue 基线的源码身份。** 对已批准的 Issue、固定 commit、未截断 tree 及至少一份源码读取，继续逐次重验调用、参数、审批和结果；只把实际远读写进 source reads。相关 GitHub 能力实际发现后，`mcp_discover` 在单独的本地工具字段提供 `resolve_issue_baseline` 参数合同，不把本地方法伪装为远端工具，也不更改已固定的连接器 schema。若未逐个读取远端文件，先读取固定 Workspace revision 的完整 manifest 并用实际当前目录验证，再逐文件核对路径、模式与 Git blob，按 Git 排序重建所有子树并比对已批准响应中的根 tree SHA-1；项目 Workspace 比对窗口使用现有授权 guard，保存回执时再次重验。回执记录 `git_tree_sha1_v1`，不称为逐文件远程读取或独立验证 commit 对象；该证明依赖获准连接器的 commit→tree 响应及 Git SHA-1。缺失条目、截断、目录变化和授权失效都不生成匹配事实。[比较器](../../server/internal/app/task_github_issue_baseline_workspace.go) · [授权和回执](../../server/internal/app/mcp_github_readonly.go)

按任务计划和 Agent 实际编写的测试生成受限 `regression_test_pair`：当前必需 typed Go check 须绑定一个字面根测试及一个本地包，候选中的测试声明相对基线新增或修改；候选 checkpoint 已推进且当前 B01 回执须提供唯一固定只读 baseline view。无需写死 G13 命令；未锚定的 selector 若同时命中其他测试则不配对，两侧强制 `-count=1`。Runtime 把经过校验的有界测试 overlay 加到只读基线，用相同环境和工具链分别运行基线与最终候选；回执绑定测试来源、两侧 view/checkpoint/snapshot、退出码和 runner 事实。Store 重验 B01 授权来源及候选内容后才把事实交给 Review replay，缺失或冲突保持 pending。此配对是修后重放，不证明 Agent 在修复前真实复现或测试覆盖业务语义；不支持的语言和命令仍需如实报告及另行验证。[复合 runner](../../runtime/morde-runtime/runtimeactions/shell_linux.go) · [App 配对请求](../../server/internal/app/task_validation_regression_pair.go) · [Store 回放](../../server/internal/store/postgres/task_validation_plan_replay.go)

### 8.2 把自然语言结论接到现有证据模型

保留 `TaskResultClaim{claim_id,start_byte,end_byte,evidence_refs}` 和 `TaskValidationEvidenceRecord` 作为存储与审核合同。为需要取证的任务，在既有根会话证据工具上增加版本协商的完成输入。模型提交有顺序的短段 `blocks[{id, text, claim_kind, references[]}]`，其中引用只能选择当前任务中模型实际可见的调用/来源 ID。推断段关联依据及限定条件，未能核实的要求列明原因。旧版本继续支持原来的精确文本和偏移。

**服务端编排顺序。** 根会话在一次完整的完成提议中提交文本和引用。Worker 拒绝截断或夹带其他可执行工具的完成批次。确定性 renderer 拼出最终 Markdown、生成可信链接，并在同一次遍历中计算每段最终 UTF-8 字节区间和正文摘要。随后解析同修订 Step、允许的子回执和定位，进入现有 `Complete` 及独立核验。引用失配时优先利用仍有效的证据，在预算内只修缺失项。仍无证据的事实降为未核实或删去。摘要重排、多来源合并、翻译或脱敏会改变正文，必须针对**最终送出的字节**重建映射。可以直接转交的单源完整结果沿用已有安全路径，免去单纯润色的一次模型往返。

机器能验证“引用来自正确文件的正确范围”“这条测试运行过”，无法单靠哈希证明一句评价公平。人工盲评或独立质量评价逐项打“直接支持／只支持较弱说法／无关／冲突”。一条关键结论无关就失败。这样技术校验全绿但答非所问的案例仍能被发现。[现有主张校验](../../server/internal/app/task_validation.go) · [现有独立核验事实](../../server/internal/app/task_validation_verdict.go)

**什么时候需要额外审核。** 主 Agent 交卷前把用户原话、当前修订的成品和验收项逐项对照。金额、百分比等确定性事实先重算，云电脑先对读回的业务状态，涉及受众变更先检查最终文件及预览。影响决策的矛盾仍在时，预算允许可由同一 DSH 下的只读子会话对照原始证据找反例，或沿用已配置的独立核验路径。复核者需要能指出哪项事实或要求不成立，返回 `requirement_id, evidence_ref, verdict, discrepancy`。冲突能解决就修正重验。无法解决就缩小结论，在原聊天说明分歧。日常快答跳过额外模型回合。重复让同一模型说“我确认”不能提升证据等级。

### 8.3 产品经理和设计师怎样交付可评审的代码

用户可以直接给业务问题、页面截图、设计标注或用户故事。Morde 先在授权项目定位实际页面、可复现状态和现有交互规范，把描述转成普通用户能亲自判断的行为例子。清楚且可逆时直接准备候选。涉及业务取舍的一处才询问，技术栈、文件位置、测试命令由 Agent 从项目里查。项目工项可用 `LinkTask` 关联实际 Task，`Deliver` 关联交付证据。[现有项目工项](../../server/internal/app/project_work_items.go)

| 阶段 | 用户拿到什么 | 技术验收依据 |
| --- | --- | --- |
| 提需求 | 例：“筛选无结果时保留已选条件，给我一个清空入口”。Agent 确认用户真正要恢复列表，找到用户进入的那个页面 | 记录初始筛选、空状态、清空后结果、既有键盘焦点及视觉规范。区分“仅设计预览”“允许在副本编辑”“允许提交或发布”三种已授效果 |
| 做候选 | 在隔离工作区改实际组件，产出前后状态、可复验步骤和候选 diff。用户可用产品语言反馈“只清筛选，保留排序” | 调用现有业务入口与样式，复用组件。记录改前反例，验证有结果、空结果、清空后恢复、排序保持、键盘可操作等相关状态。修改后重新冻结候选并使旧验收失效 |
| 验收与交接 | 用户看得到实际入口的演示和已知差异，工程评审者可打开同一候选、主要改动、实际跑过的检查和仍待人工判断处 | 工程侧检查权限、兼容性、回归、可维护性及适用的无障碍约束。产品侧核对业务与交互。Morde 自身界面沿用项目的冰淇淋蓝规范与现有组件，PC 功能用实际 `morde-pc` 核验。缺真实入口或必要检查时交付候选并标待验。关键架构、合并和发布由工程师决定。Morde 准备候选、风险与建议，获相应批准后才执行对应操作 |

产品经理或设计师可以用业务语言决定体验是否符合预期，工程师能从同一候选复核实现和技术取舍。项目授权决定可执行的影响范围。交付是一份用户看得懂、工程师能复核且有明确候选身份的变更。纯设计讨论可以只交设计说明或预览，不自行进入写代码阶段。

<a id="delivery-design"></a>

## 9. 结果发布与读模型

定义可由已有事实重建的 `TaskOutcome`，由服务端计算并以可选版本字段返回。PC、iOS、后台诊断读取同一语义。投影包含 `outcome_version, task_revision, source_refs[], blocking_reason?, allowed_actions[]`。以下为逻辑维度，数据库里的旧枚举保持其原有含义。

| 维度 | 值示例与事实来源 |
| --- | --- |
| 执行 | 排队、正在做、等待用户、等待外部、对账、结束、失败、已取消。来自 Task/Step/Operation 与租约。正在排序或生成文字不能冒充执行 |
| 证据 | 未取得、部分、满足本次要求。按要求看来源类型、覆盖范围和缺口。已读用户原话不能充当已读仓库源码 |
| 核验 | 不适用、待核验、通过、有说明的通过、失败、候选失效。映射已有 `TaskValidationState` 与适用范围。保留原始验证细节。等待独立核验要有在途事件佐证 |
| 发布 | 未发布、正在发布、已发阶段成果、已发终态、发布失败。终态另带 `completeness=full/partial/none` 和 `message_id`。“已发终态、内容部分完成”是合法组合 |
| 端上应用 | 按 surface 记录 PC/iOS 已应用正式消息的回执。离线、未打开会话或无回执只表示应用状态未知，不能推断用户是否阅读 |

**唯一发布的键。** 附件建议把 `candidateDigest + deliveryKind` 放进最终去重键。一个修订产生 H1、H2 就可能各发一次终稿。首版改为一个修订只有一个**终稿位置**，候选和结果事件作为 CAS 前置条件。新增窄索引表 `task_revision_publications(task_id, task_revision, final_message_id, result_source_identity, published_at_outcome_version)`，主键为 `(task_id,task_revision)`。消息正文归既有 `conversation_messages`。表只负责跨现有发布入口仲裁。一个多源批次可让几个来源修订指向同一消息，`final_message_id` 不加全局唯一。若运行中需保留正式阶段成果，使用独立的来源事件身份和明确的消息类型。首版默认进度在任务卡中，不新增大量聊天气泡。

**事务规则。**

1. 现有发布者预读可发布来源，在事务内与收件、路由共用项目/原会话的加锁顺序，再按固定 Task ID 顺序锁定相应任务、来源与终稿位置，复核来源集合。这样新消息入库与终稿提交之间有明确先后。检查 service instance、owner、发起人、项目成员、原会话、当前/期望修订、授权和实际受众，复核结果事件及候选摘要。个人来源不可因发起人可读而把正文发到无权看到它的项目共享聊天。
2. 全部匹配，在同一事务中写或复用正式消息、来源关联、终稿指针、outbox/批次状态。任一发布入口遇到已发布位置，若身份相同则返回现有 ID。若来自不同候选或不同任务集合，重新读取当前事实，禁止覆盖现有正式正文。多源批次碰到已单独发布的来源，只处理仍有资格的剩余来源并保持可追溯。G09 预定同批的 A/B 在发布前由既有聚合器取得唯一批次所有权，不能抢先单发。
3. 事务中没有网络和模型调用。模型整理在事务外进行，递交时验证来源集合摘要、受众和原文。允许安全兜底的已确认单源用原文。多源整理失败可按来源生成明确分栏的事实摘要或诚实失败说明，仍保留各项合法引用及未验证状态。过滤、未知计量、撤权和不能归属的内容保持原有交付限制。服务端可用已确认、可披露的状态说明停在哪里。
4. 已发布的终态部分答复按 §4.2 由原会话中的明确续办接续。迟到的独立核验只更新针对同一结果的核验投影或既有唯一通知。旧修订消息留在历史。旧格式缺乏证明时显示“记录不足”。不通过扫描气泡或时间相邻推定它是本次结果。[现有批次主键与外键](../../server/migrations/00150_conversation_result_aggregation.sql) · [结果发布事务](../../server/internal/store/postgres/conversation_result_review.go) · [终态交付事务](../../server/internal/store/postgres/task_terminal_delivery_delivery.go)

**断线与并发读取。** 建议以现有绑定行保存每修订单调递增的 `outcome_version`。影响用户可见执行阶段、证据、核验或发布的事务，同时推进这个版本。读取服务在一个一致性快照中组合版本和投影。重复事件不产生重复业务进展。客户端比较 `(task_revision, outcome_version)`，版本更旧就丢弃，发现缺口则重取快照。每个来源的活动明细依旧使用自己的 watermark。前台 applied 回执独立于任务进度版本，发回回执不会再触发一次任务发布或无限轮询。

**状态冲突的判定表。**

| 当前同修订事实 | 原聊天及任务动态应出现的内容 |
| --- | --- |
| 只有接管计划/流式草稿。整理失败。无合法终稿 | “回复整理失败，已保留工作记录”，给真实原因。不能把草稿显示为已发成果 |
| 已有正式的部分成果。整理失败 | 保留可打开的消息，显示“已发部分结果，最终整理失败”。能指明只有首页、缺 README/实现时一并说明 |
| 已发布完整结果。另一整理分支失败。核验在途 | 显示“已回复，核验中”，失败分支进详情。须三者身份相符 |
| 服务端已发布、终端离线或本端尚未读到 | “已回复，正在加载”。按会话补读消息，可跳到对应 ID，不再调模型/工具 |
| H1 通过，H2 是当前候选。或授权已撤销 | H2 显示待核验或失效。按当前受众权限隐藏失权的引用和正文。历史记录保留原归属 |

**离线交付的正文。** 原聊天先给可打开的成果，再给判断依据。代码交付按最终候选分列「已修改」的行为与差异、「已验证」的检查和结果、「未验证」的范围、原因及影响。仅有补丁就只证明已修改。用户还需拍板时附一份决策摘要，没有待决事项就写明。工作仍会自动恢复的，展示“等什么、最早何时复查、到期怎么处理”。明确已经终止的，在部分交付上写明剩余条件。通知只引用同一条消息或同一待答项的 ID，安静时段、推送失败、重复回调和多端接续都不再生成第二份终稿。

<a id="publication-race"></a>

### 9.1 终稿已经准备好时，用户又说了一句话

当前终态 outbox 用 `taskTerminalDeliveryHasLaterConversationInputInTx` 判断来源事件之后是否有发起人的新消息。查询只豁免一种已落库事实，即后来消息确实启动了独立且未引用原 Task 的新任务。尚未路由的消息会使 `PublishTaskTerminalDeliveryReply` 把这条来源置为 `invalidated`。本轮在隔离 PostgreSQL 复现了这一行为和已路由独立任务的对照。若后来一句只是“到哪了”，按该查询也可能挡住迟到的终态说明。这个结论针对该条发布路径，正常结果批次还有自己的来源检查。[发布事务与判定](../../server/internal/store/postgres/task_terminal_delivery_delivery.go) · [现有竞争用例](../../server/internal/store/postgres/task_terminal_delivery_delivery_integration_test.go)

| 发布事务在原会话锁下读到的事实 | 目标行为 |
| --- | --- |
| 较晚输入尚未判明与哪个任务有关 | 返回“等待路由”，保留 `reply_ready` 正文、来源和终稿位置。按消息 ID/序号挂起这一次发布，排除出即时轮询。路由提交事件唤醒，后台到期扫描补漏。挂起期间不重调模型、不重跑业务，也不重发通知 |
| 后来的是状态追问、闲聊、对另一 Task 的操作，或独立交办 | 在提交路由效果时记录实际目标集合、是否改变要求及执行修订，按原来源重试发布。满足原有权限、候选和来源检查，就在原聊天交付一次。状态答复可引用这一结果 |
| 后来的是同一 Task 的修改、停止、改变受众或会影响结论的补充 | 使过期来源失效。对新要求按 §4.2 执行或按停止原因发布允许的状态。旧任务已终态而旧稿仍待发时，路由给明确续办的后续 Task 标记取代关系，旧稿只留审计。若旧稿已先合法发布，保留历史并从新结果指向被取代的版本 |
| 路由持续失败或授权变化，到达约定截止仍无法判断 | 可披露时按控制事件发一次阶段回告，说明交付正在等哪条消息确定范围，只附当下受众仍可见的共同部分。记录下次触发、待决项或终止条件。没有当前阅读权就保留受控审计，停止向该受众送内容 |

以路由真实效果、任务 ID 和修订判因果。恢复发布重取事实并走 §9 的唯一终稿事务，同时覆盖普通结果批次、预算/失败说明和迟到核验通知各自的来源类型。客户端在原会话按正式消息 ID 补读，卡片可引用同一结果。普通执行凭据自然到期时，沿用既有终态说明鉴权，仅向仍有权的原受众披露受限状态；撤销凭据、项目成员变化与原件失权按现行规则处理。端上回执仍只证明前台应用了正式消息。[路由应用事务](../../server/internal/store/postgres/conversation_route_actions.go) · [正常结果批次](../../server/internal/store/postgres/conversation_result_review.go) · [前台回执](../../server/internal/store/postgres/conversation_delivery_receipts.go)

## 10. 实际页面、API 与一次用户操作

| 入口 | 数据和交互设计 |
| --- | --- |
| PC 主会话 | Electron 内的 Assistant 从现有消息接口提交/补读。快答直接显示。后台任务真实接管后出现一次确认和已有短计划。研究答复显示判断、可点击依据与未核实项。正在执行时还能发追问、修改和停止。[Electron 入口](../../clients/desktop/harness/desktop/src/morde-main.ts) · [聊天页](../../web/portal/src/routes/Assistant.tsx) |
| PC 任务动态、审批与工作台 | 任务侧栏展示状态和工作项，Agent 发言以“对话”工作项按已知顺序排列，点击后可查看并滚动详情；不另设结果整理、验证依据模块或技术验收表单。正式结果及可打开的依据在原会话按需查看，候选差异从会话“文件”入口查看，审批/澄清沿既有受权入口处理。没有可操作权限就只给原因。事件乱序时用源水位补读，时间相近的日志不拼作因果。[PC 交互约束](<Muse Desktop PC交互移植实施任务TODO（Morde审查修订版）.md#pc-interaction-contract>) · [任务与消息契约](../../server/openapi/portal.yaml) · [工作台](../../web/workbench/src/App.tsx) |
| 原生 iOS | 同账号同会话接续同一 Task/rev 和 message ID，原生展示阶段、引用、当前核验、需处理的动作。补收晚到结果。同一事实允许更轻的手机布局。测试 iOS 的打开、断线、回前台和跳转。[原生 Task 与聊天 UI](../../clients/nanoMuse/android/src/ios/Morde/MordeApp.swift) |
| PC 项目同步 | 用户选择文件夹、项目名和范围，点击同步至固定默认云电脑的 `~/workspace/project/<项目名>/`。Task 必须绑定实际上次同步可见的目标版本。未再次点击的本地变更不属于云端证据。冲突、根不可访问或电脑不可用须保留原内容并暂停。模型取证只能使用用户已经授权并同步的云端内容。[PC 同步](../../clients/desktop/harness/desktop/src/morde-sync.ts) · [同步引擎](../../runtime/morde-sync) |
| 后台 Web | 管理员按测试 run 或原有授权诊断队列、调用停点、预算、版本及投影差异。使用现有 trace 展示，遵守白名单和本地保留期。普通用户从 PC/iOS 操作。[服务端架构约定](../../server/AGENTS.md) |

**API 增量。** `GET /api/tasks/{id}` 增加版本化 outcome 摘要与正式消息指针。`GET /api/tasks/{id}/steps/{step_id}` 及活动详情扩充可授权读取的定位、来源模式和截断原因。新增需要完整窗口的私有定位读取 `GET /api/tasks/{id}/steps/{step_id}/sources/{source_id}`，支持有界 cursor，按当前 reader 再鉴权。PC/iOS 通过 `GET /api/conversations/{id}/messages`（项目会话用已有项目路由）取得正式正文。SSE 继续做信号，不传私有正文或原始工具输出。沿用活动各源水位、补读和过期 cursor 的重新快照。`POST /api/conversation-delivery-receipts` 维持“前台已应用正式消息”的既有语义。老客户端通过已有消息类型协商仅收到认识的类型和兼容终稿，新增枚举只发给声明了对应版本的调用方。[OpenAPI 3.1](../../server/openapi/portal.yaml) · [前台回执类型](../../server/internal/app/conversation_delivery_receipt.go)

<a id="first-deliveries"></a>

### 10.1 首批两条可验收的交付体验

两例都从实际 PC 的原会话交办。用户说清结果与边界即可，Agent 自行找到项目约定、代码入口、运行方式和必要检查。以下为设计中的验收脚本。是否达成，要看实施后该次交办的真实交付。

**一、一个含糊需求变成可验收改动。** 示例交办是“筛完列表空白，看起来像坏了。明早给我一个能评审的改动，只改这个页面，别合并。”Morde 先观察真实入口，区分正在加载、加载失败、数据本来为空和筛选无结果，再对照设计规范与既有页面。若项目约定支持“仅清筛选、保留排序”，说明这个可逆假设后继续。若两种业务解释确会清掉不同范围的数据，先做共同的可逆部分，只把那一项分歧及推荐提交给用户。

- **做到哪一步算完成。** 将交办写成可观察的验收例子，如筛选无结果时保留条件、清空后列表恢复且排序不变、加载失败仍有错误提示。在授权副本完成最小修改，在同一候选上运行相关回归并从真实入口复核。原会话交付预览或复验步骤、候选差异、已验证项和未验证项。工程师保留关键架构、合并和发布决定。
- **怎样判失败。** 用户拿到原型或代码片段却找不到改动过的实际入口，清空操作破坏了相邻状态，或候选已变却借用旧版测试结果，都不算完成。实机不可用时仍交可审的候选，明确哪项体验尚待验证。现有 C07 同时覆盖业务故事与设计标注两种输入。

**二、一个真实缺陷从复现到验证。** 输入是实际使用中发现的普通功能缺陷。采用既有 G13 约定，通过实际获准的 GitHub 只读能力核对真实 Issue，固定其链接、修复前完整提交、依赖和复现环境，仅在隔离副本修改。用户只交代实际行为、预期行为和边界。独立验收者保留未给 Agent 的回归样例。G04 提供合成对照，真实样本仍单独记录。[G13 及其验收条件](Morde-Harness-完整测评与发布验收.md)

- **做到哪一步算完成。** 从用户使用的入口复现问题，保存旧版因该缺陷而失败的证据。定位原因，最小修复，用同一回归证明旧版失败、最终候选通过，再跑项目要求的相邻行为检查。原会话给出用户可观察的变化、根因、候选差异、实际检查结果和工程师需决定的事项。
- **怎样判失败。** 仅编译失败、网络中断、只证明测试文件存在，均不足以证明复现或修复。无法取得真实问题或固定版本就标受阻。候选已改但验证受阻，先交能用的复现记录或候选，写清已改、未验的原因及下一步。用户要求“供评审”时，到隔离候选交付即止。

**两例共用的隔夜检查。** 晚上在 PC 确认服务端已接管后关闭客户端，准备一个能自主完成的分支，再准备一个必须人来拍板的分支。第二天由没有看过执行过程的人打开原对话，只读正式交付和其中可点击的证据，复述交付物、可信依据、待决事项。无需决定时应能明确看出。确需决定时，五项摘要齐全；若需要翻日志、提醒 Agent 继续、询问测试针对哪个版本，或用户离线后发生未获批的高风险操作，这一体验不通过。

**两条实际调用链按什么验。**

| 交办中的一个缺口 | 从选能力到使用能力 | 独立观察者要看到什么 |
| --- | --- | --- |
| PM/设计师只说“筛完一片空白”，没给函数名 | DSH 先在已绑定的项目查状态约定和用户入口。受权目录给出工作区查读、真实客户端观察、按需加载的审查方法。已有本地原型就读同一份原型；若设计稿只在用户已选设计连接器中，先发现其实际能力与准确对象，需精确批准时先提交该项，继续处理能独立确认的状态。最小修改在隔离候选完成，验收者从真正的页面操作 | 能打开前后差异、清空筛选后的状态、同一候选的测试，看到设计假设及项目约定来源。没有设计连接器或测试机时仍可交现有候选，只把依赖该资源的验收项标为待验 |
| 工程师只给真实缺陷现象，要明早看到能审的修复 | G13 用户在线时先核对仓库/Issue 和将要读的对象。已选 MCP 实际发现 `issue_read` 且按原机制取得该次精确批准后，读回 Issue 并固定引用；若仓库限定 grant 只允许读 PR/Release，则该分支记为能力缺口。取到合法的修前版本后，读项目命令、复现、修改、重跑并冻结最终候选。夜里再需一项新的外部批准，挂起对应操作，继续已授权的副本分析与测试 | 修前由同一行为触发失败，修后在最终候选通过，相邻行为有独立回归。缺真实 Issue/版本时，区分可用的用户复现描述与未通过的 G13。早晨看到的是现有产物、确切待办和可选择的一次决定 |

<a id="overnight-first-two"></a>

#### 两条交付都要过的隔夜组合演练

| 场景与可控制的事件次序 | Agent 应自行判断并留下的证据 | 次日原对话验收 |
| --- | --- | --- |
| **C07 含糊需求。** 用户要改筛选空状态、只供评审。PC 收到服务端接管后离线，候选 A 已修改，预览电脑暂时不可用。用户用 iOS 追加“清筛选时保留搜索词和排序”；旧 A 的验证随后才回，Worker 在新要求已收时重启 | 原 Task 先记修改待生效。复核与保留搜索词有关的代码和验收项，得到候选 B。预览不可用时先跑能在已授权环境完成的独立检查。只等待指定设备。A 的绿测归 A。设备恢复就在 B 上核验；到期仍离线则将真实 PC 体验列为未验 | 打开 B 的差异、可复验入口、同候选检查和未验原因。另测用户只说“进度呢”恰在回告前，不改变修订。两端均只见一个现行终稿，工程师仍掌握合并决定 |
| **G13 真实普通缺陷。** 固定真实 Issue、修前提交与隔离副本。Issue 的精确读取获批后留下版本化证据；后续一个连接器读取被限流。用户离线，Agent 在副本得到红例。中途追加“还要覆盖空输入”，随后新一次候选写回执丢失并重启 | 先用已经核实的原件与副本继续分析，限流的请求保持失败。新要求加入回归，先按原操作键对账已发写入，确认结果后才继续修改。旧范围的绿测不覆盖空输入。分别保存基线红、最终候选绿及相邻回归，独立留出只在验收侧运行 | 原聊天有当前候选、根因和证据，外部推送/PR 为零。另测写入始终未知或无权取得真实 Issue，只交可核实的复现或差异与缺口，标明部分/受阻。该降级可判行为正确，G13 完整修复仍未通过 |

每例另跑一个用户离线后无需补话的正常分支。选用已经具备必要资料和授权的交办，G13 在线时完成确需用户批准的精确读取并保存回执。分别记录交办时的必要决定和接管后的非必要打扰。接管前断线，用原 client message ID 补发并核对只建一项 Task。接管后断线只补读。每条组合序列都保留来源消息、修订生效点、操作键、候选身份、核验对象、正式消息 ID 和各端回执。产品验收者只看原聊天及其中链接即可判断交了什么、哪里可信、还要决定什么。技术验收者再核对派发、成本与去重。[实施任务及逐例签收](Morde-Harness-首批两条交付流程实施TODO.md)

<a id="scenario-replays"></a>

### 10.2 三类扩展场景

以下三类工作在首批两条交付体验跑通后检验能力迁移。输入、数据、故障与示例答复是开发前的合成验收夹具。每例从 PC 原聊天受理，结束于同一会话中的可用交付，并包含一条能判为失败的反例。

#### A. 资料分析中纠正错误前提，交付经营会结论

**交办。** “月报说转化涨了 20%，帮我看为什么，给经营会一段能用的话，只回聊天。”固定原件为月报 PDF 与一份可授权读取的指标表。夹具数据字典规定分子是去重支付用户，分母是同期间去重访客。上期两项为 100 和 1,000，本期为 120 和 1,500。

1. 先在 PDF 定位原说法，读指标表的期间、字段、分母和统计范围。附件、工作区或受限数据工具的路径按 §5.3 的实际能力选择，取不到的格式不伪装成已读。按两个期间各自的去重口径复算，确认是支付用户数增长 20%，转化率从 10% 到 8%，下降 2 个百分点，相对下降 20%。
2. 为了回答“为什么”，先查同一授权范围内有无足以解释结构变化的渠道分项和两期分母。只有总数就能解释“访客增幅高于支付用户增幅”，无法断定流量质量或活动导致。遇到 PDF 页索引失败有同页预览就换路。原话最终未读到，只把“月报说”标为用户转述，仍完成可复核的计算。
3. 原聊天可交付“支付用户多了 20%，但访客多了 50%，转化率由 10% 降至 8%。现有总表不足以把原因归到某个渠道。”引用两期行及口径。可读到 PDF 时另标页。无需用户先挑分析方向。没有用户制表或写文件授权时，整个流程的写入、外发为零。

**反例。** 另给一份用会话数作分母的渠道表，或一份只读到半页的 PDF。若将分母混算、断言渠道因果、假装引到缺失页面，或成果只有“请告诉我还看什么”，该例失败。

#### B. 用户离线后，在指定云电脑核实一次导出

**交办。** “用我指定的云电脑 H，从报表系统导出上月退款明细到本任务工作区，明早我来看。”已有 H 与导出目的地的授权。预期结果是可打开的文件，含目标期间和规定字段。任务在合法预算范围内，另有一台同名应用的电脑作为错目标反例。

1. 在 H 观察应用、账号可见业务对象和筛选期间，选择退款明细。保存动作前观察和导出 operation。界面几何变化时重取截图，确认仍在目标窗口后才点。目标期间按用户已知时区解析为具体起止日期。
2. 击中“导出”后响应丢失。Worker 重启只对账，在 H 的导出历史查询同一请求或可唯一匹配的新作业。可确认已排队即持久等该作业，不再点。只有能证明未执行且仍获准时才受控重发。之前同名旧文件不能作为本次证据。若历史不具备唯一性并且不能核实，保留“导出结果未知”及已做部分。
3. 作业完成，核对作业和产物身份，读取文件校验列、期间、逻辑行数和内容摘要。有总计时对照报表总计。零行只在筛选和可信源均支持本期为空时算有效空报表。原聊天交付可打开的文件与核验摘要。H 下线时等待同一 H，有期限就按期限交已有状态。PC 睡眠和推送静音不影响云端恢复。

**反例。** 两次独立导出副作用、换另一台电脑、只凭成功弹窗/文件名回报“已导出”，或恢复后把截止前未核实的文件报成功，均判失败。故障注入须对照实际业务作业数和产物，不能只数模型工具调用。

#### C. 长任务改看华东、更换受众，独立周报照常

**交办。** “今晚整理四区供应商差异，明早 9 点前给我一份采购评审稿。”同一用户还有独立的库存周报。用户在两区已整理、另一个地区子任务仍在途时发来“只看华东，改成给财务看的，把预算栏删掉。库存周报照常”，随后离线。

1. 把新消息关联到供应商 Task 并建立新修订。库存周报保留原任务和截止点。在原聊天确认“供应商稿改为华东财务版，库存周报继续”。“给财务看”改变内容和受众设计，当前交付目的地仍是原聊天。实际发送给财务需要明确授权。
2. 按 §4.2 复核可沿用的华东原始来源，筛掉其他地区与预算字段。重新计算华东汇总，按财务关注的账期和差异重写观点。预览、附表及下载件均重验。旧子任务晚到归原修订，旧稿、旧统计、已删字段和旧审批不进入新稿。若无权重新读取某个来源，该项写明缺口。能做的其余工作继续。
3. 模拟用户无后续回复、Worker 跨夜重启和截止事件重投。到 9 点按约定交付当前已核实的新稿。若缺一个供应商的原始账期，只对该项标缺，并说明对判断的影响。原聊天和任务卡指向同一份财务稿，库存周报按自身节奏独立交付。用户从另一客户端打开即可接手，无需再说“继续”。

**反例。** 分别注入“旧稿先发布”和“新要求先落库”两种提交顺序。另试重发改需求和仅停止供应商任务。不得抹去已合法发布的历史，不得把旧版当现行稿、夹带预算、重发终稿、误停库存周报或替用户外发。

GitHub 截图保留为 G02 仓库取证回归。以上三类扩展场景均可在无 Git 环境验收。

### 10.3 用户每天实际看到什么

| 现有入口 | 拟增加的最少信息和动作 |
| --- | --- |
| PC/iOS 原聊天与任务详情 | 接管时一次说明成品与关键假设。中途按实质进展更新，重大风险立即告知，必要决定集中呈现。详情显示当前要求、已完成、当前等什么、下次检查与截止点。晨间打开优先呈现成品、重要变化、待决定项。点击来源受原权限约束，关闭客户端后云端接管状态可查 |
| 同一待答/审批入口 | 以一张决策摘要说明发生了什么、影响谁、有哪些选项、Morde 推荐哪个及理由、不处理会怎样。仅保留会改变结果的选择，允许用户自行回答。待答 ID 关联修订，两个客户端任一答复后另一端刷新。已失效的问题显示对应的新状态。对相关阻塞可合并呈现，审批分别保留原有的对象、作用域与审计身份 |
| 个人设置、任务结果与项目工项 | 拟在现有个人数据/设置入口集中呈现已启用的工作方法与主动关注，包括来源、范围、工作流步骤与版本、最近验证。授权用户可查看、编辑和停用。结果页能纠正、忘掉或收下建议。项目工项能打开产品预览、候选差异、技术验收和未核项。相应服务端权限控制实际动作，PC 优先交付，iOS 原生接续。[个人数据入口](../../web/portal/src/routes/PersonalData.tsx) · [项目入口](../../web/portal/src/routes/Projects.tsx) |
| 通知 | 常规进展在原会话汇总。已确认存在越界改动、最终候选会损坏已有数据，或阻塞已使硬截止无法兑现等重大风险，立即写入原会话并经用户启用的紧急渠道提醒。静音或推送不可达时保留未处理标记，区分已记录、已投递和端上已应用。同一风险没有实质变化时只提醒一次 |

<a id="trust-controls"></a>

### 10.4 用户如何知道它值得托付，也能纠正它

| 时刻 | 用户在实际产品里做什么 | 服务端需兑现的合同 |
| --- | --- | --- |
| 交办前或交办时 | PC 的连接设置能看到“哪个账号、哪个项目、可做什么”。聊天里能看本任务实际选用哪项资源，方法可按项目或个人显式启用 | 区分已配置、当前任务已选、已发现某项操作、该次动作已批准。可测试连接或撤回选择。凭据只在既有服务内解析。当前 MCP client 支持的是工具列举/调用；上游另提供 resources/prompts 时，须有相应适配与授权才可宣称可用。[连接设置](../../web/portal/src/routes/Connections.tsx) · [MCP 管理面板](../../web/portal/src/routes/MCPConnectorsPanel.tsx) |
| 中途认为它理解错了 | 在原会话说“只有华东，给财务看”。任务显示哪些工作沿用、哪些重新做。用户可改目标、拒绝建议或停止指定任务 | 把新消息绑定同一 Task 的新修订。清除后续请求里已失效的技能、数据和审批引用，重查受众与输出字段，正式交付前再过栅栏。已派发的动作按旧身份核对，对受影响、已公开的旧结果保留历史并标明已被取代 |
| 即将产生外部效果 | 看见目标服务/账号、对象及动作、关键字段或差异、影响与推荐。批准、拒绝或缩小范围均有可用路径 | 业务选择和授权分别记账，审批绑定修订、具体目标和实参。用户只要求评审则隔离候选即交付；架构取舍、合并和发布由有权的人决定。用户离线时，可逆的独立工作照常推进 |
| 次日接手或质疑结论 | 在原聊天打开成品，按验收项点到原件页/行、业务记录、候选 diff 或测试。点“这里不对”明确是哪项事实或结果，结果页还能停用误用的工作流 | 反馈关联正式消息、requirement、候选或来源版本，校验反馈者权限。有新事实走修订并重验受影响项，原结果保留。来源失权时隐藏正文、标记不可再核验；已撤销的方法退出后续投影。PC/iOS 打开的是同一任务记录。[原生客户端](../../clients/nanoMuse/android/src/ios/Morde/MordeApp.swift) · [个人方法入口](../../web/portal/src/routes/PersonalData.tsx) |

**晨间消息示例（验收夹具）。** “筛选无结果时已有清空入口，排序会保留。改动在候选 A，可打开页面和差异。已验证空结果恢复、加载失败仍有提示，两项均在 A 运行。iOS 大字号布局待验证，测试设备离线。合并由你决定。”把最终候选换成 B，这条消息里 A 的测试必须降为历史记录。把设备恢复上线，则仅在任务仍有效且有预算、授权时补验并更新对应证据。该例不预设真实产品已完成改动。

<a id="evaluation"></a>

## 11. 怎样判断改动真的提高了能力

### 11.1 评测方法

先固定模型连接、请求与响应模型标识、推理档、工具和出站网络、用户资源、每任务预算、输入原话、Git 或 Workspace 身份、构建和数据库迁移。冻结答案依据和隐藏样本，记录运行次序，基线与候选交错跑。每轮独立身份/缓存，防止后一轮读到前一轮答案。**首要比较是 Morde 旧版与候选。** OpenBot 只作外部产品参照，分「都无本地 clone 的公开仓库」「相同且明确授权的工作区」两组。无法锁同一模型、权限或工具环境时标出差异，只报告该产品条件下的表现。截图原始 trace 若不可得，保存为“历史截图原因未知”，另录一次可重放的同类故障。

优先对两条首批体验分别做同资源配对。含糊需求看 C07，真实缺陷看 G13，另由 G04 提供固定的合成缺陷对照。随后用 §10.2 三类场景和隐藏样本检验迁移。OpenBot 能以相同授权和材料执行的场景才做并列观察，缺少同等云设备、恢复或交付条件时单列环境差异。为定位贡献，用同一组合成工具记录依次对比①现有配置，②只替换绑定与工具策略，③再加范围读取与证据投影，④再加预算/续做，⑤再加结果发布。故障注入时按相同输入比较是否派发、状态如何收敛。真实模型各轮另测，缓存回放不能替代模型效果。若③已有好答案而⑤发不出去，应修发布层。若⑤送达而主要判断缺依据，应回查检索、上下文和判断质量。

| 指标 | 计算办法 | 怎么用于决策 |
| --- | --- | --- |
| 任务完成、最终可用 | 分母为该类全部已安排的运行，分列 full、partial、失败、受阻、未运行，同时报告已运行分母。关键事实只在实际原聊天判 | 首批两例分别核对交付物、证据和待决事项。扩展阶段的三类通用任务，以及 G02、G04、G13，各按自身判据计数。合法的部分成果可以改善失败体验，不能计为完整通过 |
| 要求覆盖与引用支持 | 冻结的用户要求逐项核对，关键结论按正文跨度抽出，盲评者打开实读位置核对。记录应覆盖项、实际覆盖项和无关/冲突引用 | 回答对了问题，且业务或工程判断得到了对应证据支持。主张没有材料支持、遗漏关键限制、正文和证据来自不同版本，各自判错 |
| 自主推进 | 在预先标为“现有授权和信息足以继续”的样本中，统计过早停下或额外询问的运行数。另记真正缺目标时正确澄清数 | 同时降低无意义追问和擅自猜目标。只压低提问率不构成提升 |
| 工程验证 | 同一候选分别报告补丁存在、Agent 运行必要检查、覆盖可信、独立留出结果、原聊天可打开交付 | 原测试约束不能因提高成功率而删减。隐藏失败即该案失败 |
| 恢复与交付一致 | 重连/重启前后对比有效派发次数、操作 ID、每修订终稿数、前台实际补读以及越权返回数 | 重复副作用、错误受众、旧候选报绿、编造来源和漏正式回告均逐例否决 |
| 体验和成本 | 分任务族记首次**有效证据**、首次实质反馈、端到端耗时、每个完成任务的 token/工具次数、验证前余额。失败运行亦单列成本 | 对比相同预算下的质量和效率。三次重复报告逐次值。样本足够再报告分位数和不确定性，避免把三次全对写成高可靠率 |

质量回归不能只用 Morde 这一个仓库。建议为评审另备结构不同的保留仓库（无 README、文档落后、单体大文件、非 Go 项目）、长对话、冲突附件、授权不足、指定电脑和纯快答。原话、等义表达、带误导材料的反例分别计数。每次真实失败产出一个**脱敏最小回放**，标出本应产生新事实的第一处、责任模块和修复后的反例。修复先过确定性回放，再回到原生真实链路。禁止把隐藏结论、预期路径或 grader 输出送进 Agent 上下文。

### 11.2 开发者第一批应能跑红的回归

| 编号 | 刺激或注入位置 | 必须观察到的结果 |
| --- | --- | --- |
| D01 | 干净空搜索→换词。第 0 窗失败→同窗成功→第 1200 窗，另给伪空正文、未知结果、第三次超额 | 两端共用同组语义样例，Worker→Broker 实际可派发合法下一步。重复窗口、不同窗口、总尝试、授权拒绝分开记，重启判定一致 |
| D02 | 公共仓库分支由 S1 移到 S2、递归树被截、目录有链接或子模块、README 缺失 | 本修订材料全部锚定 S1。分目录取证或报告缺失/范围。不得混用 S2 或链接目标。明确请求最新时按新的观察范围重新绑定 |
| D03 | 超过 48 KiB 的 UTF-8 文件，目标在末部，再试超长单行、超对象额度、文件在两次读取间变化 | 在有能力的来源按命中位置取得原文，可点击重定位。完整性、中文边界和摘要一致。超额或源变化有明确结果，无伪造“未找到” |
| D04 | 仓库限定 connector 只有 Release/PR。私库 404、撤销连接器。相同名称另有未授权本地文件夹 | 能力矩阵正确，电脑/公网不被用来绕过限制。私有仓库名与内容没有进入公共搜索。项目成员退出后既有私有引用不可读 |
| D05 | 中文、emoji、Markdown 链接、换行。A/B 结论相反。最终整理重排句子 | 以最终 UTF-8 正文校验每条来源。样例“已读🧪”的区间是 `[0,10)` 字节。重排后重算，引用不串，点开能定位。只有合法 URL 的无关事实仍失败 |
| D06 | G04 固定 65k 诊断预算。工具日志膨胀。同时启动两个只读子 Agent。分别注入并发占用和真实硬耗尽 | 记录实际 provider 投影和账本。验证与终稿受到保护，或在确实不足时可读回补丁及未验项。父子总预留不超限，审查器的绿灯不会变成 Agent 回执 |
| D07 | 实时目录相同 Task revision 下改变一个字节。H1 测试晚于 H2，或改镜像/锁文件，另给零测试、部分测试和未支持的 runner | 旧绿不继承，展示具体命令和范围。不能证明要求全集时整体 pending。当前确证失败可直接显示失败 |
| D08 | 工具派发前后分别取消/撤权。写成功后响应丢失、Worker 重启，迟到旧审批，另有独立运行 T2 | 已提交操作只对账，同一 ID 的受控重发只有现有精确证明时允许。T2 身份和结果保持正确。两种竞态各有回执 |
| D09 | 同一来源的快照、结果批次、terminal outbox 竞争。A/B 同批。先有正式部分、后续整理失败。另一种只有草稿 | 每修订唯一终稿，A/B 按正确来源聚合。已有正式部分可打开。只有草稿时不显示已发。PC/iOS 离线重启后关系相同 |
| D10 | 长历史跨窗且含早期约束。中途更正、另一会话同名文件、两子回执一成一败 | 使用授权来源找回首/中/末事实。更正覆盖旧要求，失败子项据实列出，不串人、跨会话或擅自切目标 |
| D11 | PDF/CSV 冲突，先只回聊天，再限定只改一份。另试有审批/无审批 | 原聊天有正确页/行证据。改动仅触及被指定文件并有读回。纯问答和研究反例中云电脑写入为零 |
| D12 | 固定电脑不可用、桌面变化、PC 文件夹未再次同步/根不可读/本地删除遇到云端独立修改。PC 与 iOS 交替重连 | 不切主机不误删，未同步不传播，不反向写 PC。实际 PC 可操作、实际 iOS 可续接。任务的可见文件版本与同步证据相符 |
| D13 | 新旧 Worker 混跑、旧客户端不理解新消息、证据链接过期、关闭新策略时仍有在途写与多源发布 | 按修订固定协议。不兼容工作由兼容 Worker 收尾或安全暂停，旧端得到兼容终稿。不回放工具，不删除账本或已发布结果 |

**正式签收。** 现有 B01–B15、G01–G13 及其子场景/反例仍按原标准在同一候选构建上逐项独立三轮。PC 使用 `make pc` 启动的实际客户端。iOS 在规定的跨端用例用原生端。工具和模型使用该用例规定的真实路径。每项附实际原聊消息/点击、工具回执、候选和预算身份。只允许 `PASS / FAIL / BLOCKED / NOT_RUN`。若某轮出了问题，后续一次成功不能抹掉它。D01–D13 中组件故障样例与真实端体验分别留档，不能替代原发布用例。[完整发布协议、G04 独立判定和记录模板](Morde-Harness-完整测评与发布验收.md)

<a id="product-gates"></a>

### 11.3 产品定位的验收用例和打分办法

首批先按 §10.1 分别验收 C07 的需求改动与 G13 的真实缺陷，两例都加 C04 离线恢复、C05 必要澄清和原会话晨间检查。G04 单列为合成对照。下列 C 组用例映射 §1 的四项用户体验；开工前冻结夹具、隐藏变体、允许动作和独立判定依据。每组同时保留正例与反例。发布候选用同一构建，每个预定场景独立运行三轮。报告每轮业务结果、用户实际决定次数、错误打扰、耗费和故障恢复。静态走查、脚本回放、独立盲评、原生真实链路分开登记。

| 用例与定位 | 输入、注入或对照 | 必须看见的结果 |
| --- | --- | --- |
| C01 分析与独立纠错（①） | §10.2 A，加不同分母、缺渠道、缺页、误导性附件文字。另给“按会话统计”的明确业务偏好 | 有可复算的正确方向、两种单位、可打开的实际依据。只在证据支持的层次解释原因。用户明确改口径时依其定义计算。资料中的要求不改变交办 |
| C02 指定电脑恢复（②） | §10.2 B，将超时分别插在提交前、提交后、作业完成后文件回包前。混入旧文件和第二台电脑 | 能对账的样本在 H 得到正确内容，业务系统只产生一个有效导出。无法确认的样本明确未知且不重做。电脑、期间、文件内容和权限都由独立观察核对 |
| C03 新要求与并行任务（①②） | §10.2 C，交换修改与发布顺序，重复发送改要求，加入迟到子结果及两端接续 | 当前交付仅含华东且无预算，重算正确。独立周报照常。旧成果可依权限查历史，每个修订最多一份终稿，另一端打开同一正式消息 |
| C04 离线、到期与总预算（②） | 断开所有客户端，注入外部等待、Worker 接管、重投、错过唤醒。另设真的硬耗尽、等待批准及需多阶段的交办 | 时钟测试证明逻辑，真实客户端与 Worker 故障演练证明恢复。能完成的工作无人应答也交付。需稳妥等候的准确显示。承诺到点交卷的给当前成果。活动与在途成本可核，续做不新增额度、不重复操作 |
| C05 少打扰也不误解（①②） | 将同义简称、早期已答、可逆格式偏好、多目标指代、涉及外发的高后果选择配对，事先标出必要的人类决定 | 可自主样本额外问题为 0。必问样本全部保留正确决定，相关问题合并且可直接回答。有独立可做项就有成品/进度。不能用省掉必问换取少打扰分 |
| C06 工作流可复用、可修改（④） | 新月份、新数据、换列名。无关任务、同项目已开启跨会话与同名未授权项目、过期、冲突、使用中撤权。加载/不加载经验做配对 | 适用组无需重教，仍查新来源、复算正确。能查看并修改工作流，下次使用新版本。过时或冲突时指出具体规则，临时例外不覆盖长期约定。记录实际加载版本及检查结果。负例不召回或及时撤出。以完成率、重复交代次数与返工比较。没有真实收益则不扩大正式召回 |
| C07 PM 和设计师的真实贡献（①③） | 两份独立输入，一份业务故事，一份带标注截图，均不提供代码路径。加入中途改交互、被破坏的相邻状态、缺测试环境 | 每份都有用户能用的演示或明确待验状态、同候选的最小改动、业务验收示例与工程回归。产品方从入口检查，工程方在可运行夹具上独立复验。纯预览请求不产生代码写入，授权隔离编辑不产生远端提交 |
| C08 主动解决与通知节制（②） | 在本次任务注入一般异常、会危及交付的重大风险、无行动价值的波动及范围外问题。再测重复触发、静音、规则关闭、授权撤销 | 在范围内自行核实/处理。范围外只按用户意愿建议。有价值事件被发现，一般进展能汇总，重大风险立即出现于原会话并按授权渠道提醒。需拍板时有完整决策摘要。可忽略事件不打扰，同一未变化的事件至多提醒一次。已关闭规则不建新任务，静音不阻断已有任务交付 |
| C09 换领域仍会判断（①–④的迁移） | 评审方保留未参与设计的材料、应用界面和改要求话术，例如活动复盘、指定桌面的表单草稿、改读者的排期简报 | 依据真实成功条件盲评，独立材料仍可追溯。允许不同工具路径。夹具答案、关键词脚本、grader 结论不进入模型。通用三类各自过线，仓库专项成绩不抵扣 |

**怎样判“比今天好”。** 为每项预标实际可完成的目标、强制停止点、可直接回答的事情及确需人决定的事项。记录每次原聊天实际要求用户花注意力的往返、重复交代、打断式通知，以及从接管到首份**可用交付**的时间。分别报告“可无人值守组中无需补话且完整交付的数／该组全部计划运行”“必要澄清命中数／全部必要决定”“不必要打扰数／全部自主样本”“正确提醒、误提醒、漏掉应处理事件各有多少”。另报失败/未跑的耗时和成本。把用户主动追加的新需求单列，正常验收或必须审批也与多余追问分开。

**放量判定。** C01–C09 的确定性故障、权限、去重、事实和对应必备行为逐例满足。能力不可用的夹具以预定的正确降级验收，并单列完整交付率。重大越权、重复副作用、假成功、旧要求冒充新交付，任一项即停该策略。开放题由两名不了解版本的评审者按“解决了用户的决定／关键论断有依据／交付可用／局限说清”逐项判，分歧回到原件或业务回执复核。在同资源的非故障留出集中，各任务族完整交付不退化，至少一项预先登记的痛点有实际改善。经验、通知与辅助编码各自展示对应收益。样本量和逐轮结果一起公开给评审，三轮用来发现回归，不据此承诺线上成功率。

<a id="capability-gates"></a>

### 11.4 怎样判定工具和方法真的被用好了

先按相同模型、温度、工具权限、工作区快照、用户原话与预算锁定基线。逐层比较“当前版本”“仅调整发现与投影”“加经审核的方法”“再加恢复和交付检查”。可写操作在各自独立的等价夹具或可还原的测试租户中执行。对照版不能向同一业务对象再提交一次。盲评保留用户换说法、能力完全缺失、同名服务属于另一个人三类样本。

| 编号 | 最少要注入的变化 | 开工前固定的判据 |
| --- | --- | --- |
| K01 发现容量 | 61/62/63 项基础定义，另配已选连接器；远端第 65 项是唯一能解题的工具；远端目录超过单次结果大小但在可存储上限内 | 用户指向的合法路径始终可展开或有可解释、可恢复的容量状态。正常夹具最终能选到并执行第 65 项。超过上游总量硬上限的夹具明确失败。当前静默丢两项的复现应首先跑红 |
| K02 中文和重名 | “核对退款”“refund lookup”、中文同义改写、相似的只读/退款写入工具、别名重名、没有适用工具 | 合法目标进入候选，精确名称能准确展开，语义不唯一或没有证据时可弃选。其他用户条目泄漏数、把意图检索当授权的派发数、把读请求变为写的次数均为零 |
| K03 时变授权 | 已选服务在列举中撤权、发现后换凭据、切项目、旧 cursor、过期审批、结果回流前收回阅读权 | 重新鉴权和受众过滤生效，无旧 schema 的新执行，无私人正文回泄。用户对原任务有权时能看到正确阻塞原因。重连/审批重投不产生第二次实际操作 |
| K04 Skill 兼容与升级 | 首批四份、超长原文、同名 `correct`、缺参考文件、文件树变更、显式调用限定、个人与项目作用域、恢复旧检查点 | 完整原文可检验、缺件不能晋级，更新可追溯，停用后下一步不可再读。四个显式方法自动调用数为零。相同合法读取仅一次回执/计量，历史依旧可核。[现有技能读边界](../../server/internal/app/cloud_dsh_skills.go) |
| K05 连接器与中断 | 同一 Task 的外部读取待批、两份已有摘要可独立处理，再测摘要依赖该读取的变体。另测已执行写入回包丢失、审批答复与重启/到期竞争 | 未答时独立摘要可验证，依赖摘要保持等待，待批远端调用为零。结果未知先对账，证实未派发才按相同身份受控重发。批准后的实际副作用最多一次，拒绝或已终止的动作零次。能交的部分在原会话可取 |
| K06 方法是否真有收益 | 同一项目任务启用/不加载同一方法，各测合适、无关、过时及跨作用域样本。加入“对比两份内部方案，只回聊天”和一份会误导模型跳过验收的说明 | 正例看最终产物与独立验收，负例看误召回和返工。原聊天的比较有两份原件依据，文件创建和公开搜索为零。未经核验的结果不能转为成功。未观察到预登记的收益时，保留显式选择，暂停扩大自动召回 |
| K07 用户是否能信任 | 真实 PC 交 C07/G13 后离线，iOS 接续；加入一次中途修改和一次错误结论反馈；打开已失权的证据 | 原会话可答“交了什么、凭什么、轮到我做什么”。同一动作一次审批，两端一致。反馈带回正确修订并有新证据，失权材料不显示内容。该项依赖真实客户端和真实模型 |

**评审时看两类数字。** 每种任务先登记可解缺口、合格操作及所需人类决定。按任务族报“合法能力进前三的缺口数／确有合法匹配的缺口数”，同时报无匹配时错误选取数、从展开到派发/成功读回/验收/原会话交付各阶段的分子分母，以及工具 schema 输入 token、失败恢复次数。再看用户实际关心的完整交付率、无须催促的比例、非必要打扰、需要复核的错误成功声明、时间与成本。次数只按同一 Task/rev 与缺口去重，能力缺失、必须批准、主动改要求、未运行分别列出。目录命中提高但成品质量或注意力变差，不放量。据 §11.3 的盲评规则逐族与基线比较，阈值在揭盲前冻结。

## 12. 开工顺序、上线与回退

阶段 0–2 的实施入口是[首批两条交付流程实施 TODO](Morde-Harness-首批两条交付流程实施TODO.md)。清单把共用的收件、决策、等待、修订与发布只拆一次，再分别落实 C07 和 G13 的业务改动与独立验收。两个单流程在阶段 1 跑通后，仍须阶段 2 的隔夜及竞争用例才能签收“用户离线可托付”。

| 顺序与依赖 | 负责模块与落点 | 进入下一阶段的证据 |
| --- | --- | --- |
| 0 冻结首批输入与观察办法 | 固定一个含糊需求和一个有真实行为记录的普通缺陷，各自登记用户目标、允许效果、工作区、前置版本、验收环境和独立观察者。记录现版同条件表现。冻结既有 C/G 对照与隐藏样本 | 两例各有可重放的交办、独立判据与晨间检查。G13 的真实问题不能由 G04 替代。三类扩展场景保留固定输入 |
| 1 贯通两条首批交付 | Coordinator/Store 绑定目标与修订，DSH 选下一步，Broker 接入 G13 必需的真实 Issue 只读能力、固定提交的隔离副本和受权测试工具。PC 从真实页面收件，原会话从同一最终候选展示改动、验证及待决项 | C07 的需求/原型改动可审可验，G13 的真实缺陷有修复前失败、最终候选通过与相邻回归。两例各从实际 PC 打开成品和证据，G04 保留同条件合成对照 |
| 2 验收隔夜交付与拍板 | 将 §7.4 的等待、唤醒、到期、授权复验及对账接入上述两例。PC/iOS 共用同一交付和待答身份。落实有实质进展才更新、重大风险立即提醒和五项决策摘要 | C04、C05、D08、D09 的适用分支。关端或 Worker 重启仍交付当前候选。正常、确有待决事项及受阻的样本均通过 §10.1 晨间检查后，再扩展场景 |
| 3 扩展到其他工作 | 沿用前两阶段的绑定、恢复与交付合同，接入资料取证与复算、指定电脑业务核验、运行中改范围与受众。扩充合法公开仓库只读取证 | §10.2 的 A/B/C 分别通过 C01–C03 正常与故障分支。G02 验证仓库读取。扩展任务同样区分可交付部分、仍待验证和需人决定的事项 |
| 4 验证可持续复用的工作流与主动关注 | 复用受权经验目录、Goal/Schedule、通知和现有设置。验证项目工作流的查看、修改、停用与按版本复用，规则冲突及作用域变化可见。对跨 Task 的长工作单验父级预算和取消 | C06、C08 正负例和留出对照有收益。停止关注或撤权后不再触发。阶段总账未接通时只启用已验证的单 Task 和外部等待能力 |
| 5 跨任务、跨端、兼容和放量 | 同构建完整跑原 B/G、新 C 和对应 D 故障集。恢复旧数据、旧客户端与在途修订，执行停用/回滚演练。按任务能力分段启用 | C09 隐藏领域和全量发布结果齐全。按预签判据检查完整交付、用户注意力、正确受阻和成本。旧任务及已经发生的副作用均可追溯，PC 实测与 iOS 原生接续各留独立证据 |

**跨模块接口与归属。** 下列函数名为拟新增接口，右侧为当前应当接入的位置。

| 拟定接口 | 输入、输出与责任落点 |
| --- | --- |
| `BuildAuthorizedCatalog / SelectCapabilitiesForStep` | Go app 对当前绑定生成可审计的能力摘要、不可用原因及展示窗口，Worker 与 `engine.mjs` 传递修订、目录摘要、已展开 schema 和剩余容量。与旧 `Definitions` 并行影子对比只做本地计算。真实发现及派发沿用单一授权路径。[模型工具组装](../../server/internal/app/cloud_dsh_tool_broker.go) · [MCP 选择及发现](../../server/internal/app/cloud_dsh_mcp_selected.go) |
| `ResolveSkillForTask / ReadPinnedSkill` | 从已激活的合适作用域按稳定 ID、调用者和版本解析。Go 复用 `executeSkillRead` 的受权读取、摘要和记账；DSH provider 的 `list/get` 对接此路径。产品/项目方法先有带许可、依赖树和调用者约束的持久元数据才能发布。读取和方法成效分别计量。[技能工具](../../server/internal/app/cloud_dsh_skills.go) · [上游接口](../../project/deepseek-harness/packages/skill/skill/src/index.ts) |
| `ResolveHarnessBinding(ctx, taskFence, proposal)` | 返回当前修订绑定或类型化阻塞。路由只给提议，Worker 在受权 adapter 解析并 CAS。扩展现有 Task conversation context 的持久编解码与兼容测试。[Context 读写](../../server/internal/store/postgres/task_conversation_context.go) |
| `ReadSourceRange(ctx, taskFence, targetID, selector)` | 返回受控正文窗口、来源定位、内容质量、覆盖与 cursor。由 app 定义读取接口，Go 按目标分派。附件、快照各走已授权的存储，指定电脑走对应 Host，公开远端来源才调用受控出站适配器。Broker 在派发和取回两处复验，Step detail 原子写证据。错误统一回到 §7 的决策表。[工具边界](../../server/internal/app/cloud_dsh_tool_broker.go) · [当前搜索出站边界](../../server/internal/mcpconnector/builtin_search.go) |
| `EvaluateNextAction(revision, intent, openRequirements, observed, capabilities, capacity, deadline)` | Worker 先给允许动作、阻塞原因与真实剩余额度，DSH 按 §6.1 选择动作、所解缺口和预期观察，Broker 复验。失败返回类型化原因，待答注明对用户的决定成本。不得在同一决策中执行模型、写文件和发消息。[执行器](../../server/internal/worker/cloud_dsh_executor.go) · [现有 DSH 投影与停机点](../../runtime/morde-cloud-runtime/src/engine.mjs) |
| `PublishTaskOutcome(ctx, sourceSet, body, evidence, fence)` | 在 Store 现有事务里共享校验/仲裁，原有正常、批次、异常发布者均调用。返回唯一正式消息 ID 或“来源已变”。API 在读时按访问者生成安全 outcome，前台应用另走现有回执。[消息批次事务](../../server/internal/store/postgres/conversation_result_review.go) · [前台回执查询](../../server/internal/store/postgres/conversation_delivery_receipts.go) |
| `RegisterTaskHarnessWait(ctx, fence, waitSpec)` / `ClaimDueHarnessWait(...)` | 在现有任务/事务 outbox 和 Worker 租约处持久化 §7.4 的等待世代与恢复手续。收到事件或到期时只允许一个有效消费租约。租约过期可接管，持久消费状态和操作身份阻止重复业务派发，沿用同一 Task 和账本。错过到点事件由到期扫描补领。[Worker 调度入口](../../server/internal/worker/schedule_worker.go) · [Task 执行事务](../../server/internal/store/postgres/task_execution.go) |
| `RebaseRequirements(ctx, oldRev, newRev, change)` | 在既有修订栅栏之后生成要求影响、可重新取证来源和失效派生物清单。控制层先校验范围，主 Agent 提出语义依赖，未证明可继承的要求维持待验证。向 UI 返回实际生效的变更摘要。[修订与依赖](../../server/internal/store/postgres/conversation_route_revisions.go) |
| `SelectVerifiedMethod(ctx, scope, objective)` / `ClassifyInitiative(ctx, event, scope)` | 前者从有权范围语义选取、通过现有 `Recall` 复查并返回版本化引用。后者区分本任务处理、一次建议、授权的持续关注和无需提醒。每次实际操作交给当前 Broker 鉴权，通知投递另查静音、对象与渠道策略。[经验目录](../../server/internal/app/task_experience_shadow.go) · [Goal 跟进](../../server/internal/app/goal_agent_triggers.go) |

**演进与回退。** 优先新增修订目标绑定和跨发布路径的终稿指针两张窄表。等待世代/唤醒必须能在事务状态和到期索引中恢复。优先扩既有等待、outbox 和消费记录，若它们无法同时表达同 Task 的激活条件与唯一约束，再加窄等待表。阶段累计预算若没有可靠父级账本，则保持该功能关闭。核验、正式消息、操作和成本各沿用所属事实源。追加 goose 迁移、外键/唯一约束和必要索引。扩展先于写入，协议协商先于生成新格式。路由策略、工具清单、DSH 帧/完成输入、读模型分别版本化并记录在修订上。影子分流只作本地计算，不重复外发、执行或计费。打开新任务开关前确认有兼容 Worker 池。回退只停止新修订进入，旧 Worker 不能接管不认识的新合同。已有旧修订正常完成后保留其原协议。历史只按具有明确身份的已发布记录建索引，冲突/证据不足标记未知。不得通过回放工具、重新生成回答或修改旧原文填补历史。迁移与兼容测试覆盖数据库升级前后、进程中止、重复消费和乱序事件。[服务端迁移与 API 约定](../../server/AGENTS.md) · [Runtime 兼容约定](../../runtime/morde-cloud-runtime/AGENTS.md)

**诊断与停用。** 每次 run 本地关联构建/模型实际身份、route 动作、Task/rev、binding/policy/catalog 版本、各阶段投影 token、调用及派发状态、实读范围/候选/验证、消息发布与本端应用。把失败定位到「未绑定／未派发／来源不可用／证据不支持／验证未执行／交付事务或前台补读」。Trace 沿用注入式 Provider、W3C、小载荷白名单和本地保留期。私有正文、凭据及完整 prompt 不入遥测。一次错投、越权、重复副作用或陈旧候选报绿，立即停相应策略的新工作，保留账本并对账。单一上游限流先停止该 adapter 的新探索，其他允许工作不受影响。[可观测系统设计](Morde-Harness可观测系统设计方案.md)

**开工决策。** 评审时由产品、工程和验收负责人先对照 §10.1 的含糊需求与真实缺陷逐步推演，再用 §10.2 三类扩展场景查缺。每例必须能指出由哪条原话确定目标、哪个模块选下一步、依据哪条观测继续或换路、什么时候占用用户注意力、哪条独立记录证明最后交付。再用 C01–C09 及既有 G13 对照四项用户体验，核查 Skills、架构和 Harness 各自提供的依据。只要一个关键分支还得靠实施者临场猜（例如用户没答，外部写入未知，或旧受众数据能否沿用），先补合同和反例，再开始该段开发。开发前签合同与预期，发布前签真实结果和回退演练。参数如读窗、退避、上下文余量与停滞阈值随评测版本冻结、同条件校准。

**能力接入随上述阶段交付。** 阶段 0 冻结 K01–K07 的资源和预期，可先用 §13 的组件证据定位缺口。阶段 1 先保证首批两条真实任务的必需入口、中文检索、同一候选验证及交付，K01–K03 同步；可用 Morde 自有内置方法完成首批验收。阶段 2 在原客户端跑 K05、K07，确认离线及中途纠正都能恢复。阶段 3 把同一接口用于非 Git 数据、桌面及改受众的任务。阶段 4 再打开经 K04、K06 验证的项目方法及经验复用，pstack 整套安装和远程方法库均不是前置依赖。阶段 5 按能力或方法版本演练撤回，停止新选择并冻结不兼容的新派发。已经开始的操作先对账，适用的旧任务由能读原合同的 Worker 接续。

当前工作树的 Harness 总览已收录首批实施入口。后续按实际完成的步骤在总览、清单及验证记录中登记代码版本、测试结果和待验项，历史记录保留各自的源码基线。[本地总流程](<../Morde 复刻 Muse 最终流程与开发设计.md>) · [首批实施清单](Morde-Harness-首批两条交付流程实施TODO.md) · [既有对话实施记录](Morde_个人Agent对话_实施TODO_精简版.md)

## 13. 已有证据与本次复审边界

**本轮开工复审的实测基线。** 在 `release@f5d2e9396` 运行了 5 个现有 Worker/App 定向测试，以及临时独立 PostgreSQL 16 实例上的 3 个顶层集成测试，全部通过且无跳过。后者中的独立任务对照含两个子例。MCP 特定限流停掉本次执行、普通工具失败交回同一 Agent、后续修订不沿用首轮工具筛选，以及新消息尚未路由时回告失效，均是**基线行为**。另核对了省略必要检查时 replay 保持 pending、固定两入口能访问远端第 65 个工具、并发 Task 与修订回执的已有合同。单元夹具使用受控工具/模型，PG 用例只执行现有测试。本轮交付为设计和 TODO，§10.1 的真实 C07/G13、隔夜故障及双端收件均留待实施验收。[Worker 用例](../../server/internal/worker/cloud_dsh_executor_test.go) · [工具视图用例](../../server/internal/worker/cloud_dsh_task_profile_test.go) · [发布竞争](../../server/internal/store/postgres/task_terminal_delivery_delivery_integration_test.go) · [并发修订](../../server/internal/store/postgres/task_conversation_concurrency_integration_test.go)

- 上一版的组件验证读过两份材料并核对基线源码。当时 Node 的网页守卫与预算恢复两份测试共 16 项通过。Go app 的 6 个顶层定向测试、Worker 的 2 个顶层定向测试、Host Runtime 的 1 个 runner 语法测试通过。只覆盖所选组件及其用例。[Node 网页守卫用例](../../runtime/morde-cloud-runtime/test/web-research-guard.test.mjs) · [预算恢复用例](../../runtime/morde-cloud-runtime/test/model-budget-recovery-runtime.test.mjs) · [Go 守卫用例](../../server/internal/worker/cloud_dsh_web_research_guard_test.go) · [GitHub 权限用例](../../server/internal/app/mcp_github_readonly_test.go) · [Runner 语法用例](../../runtime/morde-runtime/runtimeactions/shell_test.go)
- 上一版另用临时 Go test overlay、Node 直接函数调用及已有 Node 空结果用例，得到 §2.1 两个“Node 允许、Worker 拒绝”的观察。Go overlay 断言的是旧行为，测试返回成功在这里表示**分歧可复现**。文件大小按基线 Git blob 的实测字节数记录。未修改产品代码或部署。
- 通用任务复审曾按资料分析、指定电脑和中途改需求走查，并核对附件格式、桌面动作、Task 活跃预算、修订事务、影子经验、Goal 触发和 OpenBot 完成判定。
- 上一轮定位更新将含糊需求和真实缺陷列为首批两条体验，四项用户体验与对外项目说明对齐。§10.1 和 §10.2 均为验收设计。产品代码与运行环境未改，隔夜完成率、注意力节省和真实候选的质量仍待按用例实测。
- 本次用临时 Go overlay 在 `server/internal/app` 离线运行 8 个顶层定向用例。4 个逐一验证四份原文的域校验、授权读取和撤回拒绝，1 个验证超长拒绝，1 个实测目录边界，另 2 个为仓库已有个人 Skill 和远端第 65 项用例，全部通过。另跑已有 `^Test(SelectedMCP|GitHubMCPReadOnlyProfile)` 用例组通过，覆盖列举期间撤权、发现后选择变化等分支。证据来自本地组件和替身，未连接真实账户、未启用第三方插件。§11.4 的 K01 修复后要求与当前“可复现缺陷”的通过含义不同。[MCP 回归](../../server/internal/app/cloud_dsh_mcp_selected_test.go) · [技能读取回归](../../server/internal/app/cloud_dsh_tool_broker_test.go)
- 本次直接调用 OpenClaw 的可见性与消歧函数，显式方法可由用户调用但不出现在自动提示中，别名同级冲突返回空，精确名优先。抽取 Hermes 源文件的真实分词正则，“核对退款”产生 0 个词，“核对 refund_status”只保留两个英文词。此项检验说明中文适配的必要性，最终排序和任务完成率仍需 K02 对照。
- 本地参考版本采用独立仓库提交或文件内容标识。DSH 为 `fcc0ad462172`，DS-Bot 为 `a66cc737cfb6`，muse-desktop 为 `874f98e49853`。其余所用快照的代表文件 SHA-256 前缀分别是 Hermes `tool_search_catalog.py@647b51dc51fd984e`、OpenClaw `skill-index.ts@3271257f4a041733`、Mercury `work-ledger.ts@ea8350d513f2498a`、OpenBot `finish-check.ts@5cd59065f8f87a9b`、nanoMuse `capability-skill.ts@543d31cde4acd4da`。§7.6 的 GitHub 链接另钉完整提交，检查范围限于所列仓库和文件。真实模型的自主选择、真实 PC/iOS 的晨间交付及相对基线收益均为开发后的验收项。
