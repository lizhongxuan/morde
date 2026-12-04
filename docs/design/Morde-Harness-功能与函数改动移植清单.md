# Morde Harness 功能与函数改动、移植清单

依据：[《Morde Harness 能力设计与开工评审》](Morde-Harness-能力设计与开工评审.md)。本清单只按功能列出需要改动、接入或移植的内容，不按是否已经实现分类；同一个目标涉及的现有函数与拟定接口放在同一项内。拟定名称是设计中的接口名，实施时可以采用职责相同的现有函数。

每项“证据”说明可核查的源码、合同或已有验证记录；“改后的好处”是依据这些机制提出的预期，不等同于已测得真实任务收益。涉及第三方时，固定来源、版本及许可证，`project/` 仅作本地研究参考，不在产品代码中直接引用；继续使用唯一的 DSH Runtime 和现有 Broker，不绕过用户、会话、任务和工作区授权。[参考项目约定](../../project/README.md) · [DSH 依赖](../../runtime/morde-cloud-runtime/package.json)

1. **识别用户消息与任务关系：`AcceptConversationMessage`、`ConversationRouteDecision`。**

   **功能和改动：** 区分普通问答、查进度、修改正在执行的任务、独立新任务和停止；无法明确关联且会改变结果时才澄清。

   **改后的好处：** 用户中途追问或纠正时，相关任务能继续工作，独立任务不被误停，也不必反复解释上下文。

   **证据：** [路由决策](../../server/internal/app/conversation_route_decision.go) 和[设计中的中途输入规则](Morde-Harness-能力设计与开工评审.md#4-入场目标绑定与消息中途变化)定义了这些不同动作。应以同时运行两项任务、分别追问和停止的结果核验。

2. **绑定任务目标与授权：`ResolveHarnessBinding`、`BuildCloudDSHHarnessBinding`，参考 OpenBot 工作目录绑定。**

   **功能和改动：** 将原会话、用户、Task 修订、成品要求、指定工作区或云电脑、可读写范围和授权版本绑定；纯问答不强制启动电脑。

   **改后的好处：** 减少同名项目、错误工作区或其他用户资源被误用，恢复任务时仍能知道用户交办的是哪一个目标。

   **证据：** [绑定入口](../../server/internal/app/cloud_dsh_harness_binding.go#L156)会重新读取当前 Task 并核对修订与授权；[OpenBot 工作目录](../../project/openbot/src/backend/agent/thread-lifecycle.ts#L665)可作行为参考，其非商业许可证要求独立实现；[目标绑定设计](Morde-Harness-能力设计与开工评审.md#4-入场目标绑定与消息中途变化)区分了附件、工作区和指定电脑。

3. **理解含糊交办：pstack `sharpen` 与任务意图、成品要求。**

   **功能和改动：** 从用户原话和获授权材料提炼目标、受众、成品、验收例子、约束及可逆假设；只有关键歧义确实改变结果时才提出具体问题。

   **改后的好处：** 用户可以描述想要的结果，无须先指定文件、函数或技术方案；Agent 仍能在已知范围内推进。

   **证据：** [上游 sharpen](https://github.com/cursor/plugins/blob/4d5593ed7f5d978ab643800443aad3d8c131d289/pstack/skills/sharpen/SKILL.md)要求补充原始材料、方法和独立判据；[设计 §4.1](Morde-Harness-能力设计与开工评审.md#41-在用户少说话时理解交办)规定可逆事项先做。

4. **识别错误前提：pstack `principle-attack-the-premise`。**

   **功能和改动：** 当多个尝试依赖同一前提且持续失败时，明确该前提，寻找能够支持或推翻它的实际观察，再决定下一步。

   **改后的好处：** 减少沿错误前提反复重试，例如把支付人数增长误认为转化率增长。

   **证据：** [上游方法](https://github.com/cursor/plugins/blob/4d5593ed7f5d978ab643800443aad3d8c131d289/pstack/skills/principle-attack-the-premise/SKILL.md)明确要求测试共同前提；[设计中的两期指标样例](Morde-Harness-能力设计与开工评审.md#102-三类扩展场景)给出了可复算的反例。

5. **按新要求重算影响：`RebaseRequirements`、`beginConversationTaskRevision`、`ApplyNextConversationTaskRevision`。**

   **功能和改动：** 收到改要求时，按来源和依赖标记哪些要求可保留、需重验、重做或移除；旧操作未结清时先对账，已有历史和独立任务保留。

   **改后的好处：** 用户改范围或受众后，最终交付不会混入过期内容；已明确且授权内的低风险修改不必为每条技术清单重复打断用户。

   **证据：** [修订事务](../../server/internal/store/postgres/conversation_route_revisions.go)和[设计 §4.2](Morde-Harness-能力设计与开工评审.md#42-改要求后怎样继承工作)规定旧代停止、来源重验和受影响结果失效；[工作表达约定](../../AGENTS.md#面向用户的工作与表达)禁止把内部清单转嫁给用户。

6. **保留长会话关键事实：`cloud_dsh_compaction`、DSH projection 和 compaction。**

   **功能和改动：** 按优先级保留原请求、后续纠正、授权、当前候选、未决事项和证据引用；压缩旧日志时保留原文的受权回读入口。

   **改后的好处：** 长任务或长对话不会因上下文缩短而忘记限制、把待办写成已完成，用户仍可查看原始记录。

   **证据：** [Worker 摘要实现](../../server/internal/worker/cloud_dsh_compaction.go)和[设计 §6](Morde-Harness-能力设计与开工评审.md#6-模型怎样用有限上下文形成好判断)分别规定摘要与事实优先级；需用超窗口多轮对话和撤权后回读验证。

7. **建立当前任务可用能力目录：`Definitions`、拟定 `BuildAuthorizedCatalog`。**

   **功能和改动：** 根据当前主体、项目、Task 修订、目标、授权、连接器选择和技能作用域，生成可发现能力及不可用原因。

   **改后的好处：** Agent 看到的入口更接近当前实际可用的能力，减少选中别人的工具或误以为无权工具可用。

   **证据：** [Broker 的 Definitions](../../server/internal/app/cloud_dsh_tool_broker.go#L403)按任务条件组装工具；[设计 §5.4](Morde-Harness-能力设计与开工评审.md#capability-selection)定义了目录身份和撤权规则。

8. **中英文工具检索：Hermes `CatalogEntry / build_catalog / search_catalog`、Mercury `buildIndex / match`。**

   **功能和改动：** 在已授权集合内索引工具名、描述、参数和来源，按相关度、准确名称和必要词覆盖返回候选；补充中文分词及经审核的业务别名。

   **改后的好处：** 工具较多时，用户说“核对退款”也有机会找到合法的退款查询工具，模型无须一次接收全部工具说明。

   **证据：** [Hermes 检索源码](../../project/hermes-agent/tools/tool_search_catalog.py#L101)使用目录和 BM25；其[分词规则](../../project/hermes-agent/tools/tool_search_catalog.py#L38)只匹配英数字；[Mercury 意图索引](../../project/mercury-agent/src/skills/intent-router.ts#L29)展示触发词候选筛选。本地按该正则实测“核对退款”得到零个词，中文方案仍须按 K02 与基线比较。

9. **检索摘要与可执行 schema 分开：Codex `ToolSearchEntry.to_loadable_spec`。**

   **功能和改动：** 检索阶段使用精简摘要；选中后再加载当前任务已固定、完整且获授权的参数 schema。

   **改后的好处：** 可减少无关工具定义对上下文的占用，同时避免只凭模糊描述直接执行错误工具。

   **证据：** [Codex 工具条目](../../project/codex/codex-rs/tools/src/tool_search.rs#L14)分别保存检索文本和实际定义；[Morde 已选 MCP 入口](../../server/internal/app/cloud_dsh_mcp_selected.go)负责真实发现与调用。

10. **工具数量与发现容量：`appendSelectedMCPDefinitionsWithinLimit`、`mcp_discover`。**

    **功能和改动：** 保留必要控制入口和已选连接器的发现能力；工具目录过大时分页或明确返回可恢复的容量原因，不把不完整结果伪装成完整目录。

    **改后的好处：** 工具较多时，Agent 更可能找到用户明确选择的合法能力；装不下时用户能看到真实原因。

    **证据：** [容量边界测试](../../server/internal/app/cloud_dsh_tool_broker_test.go#L1257)和[第 65 项工具测试](../../server/internal/app/cloud_dsh_mcp_selected_test.go#L195)覆盖边界及审批；本次会话已在本地复跑这两项并通过，尚不代表真实连接器场景均通过。

11. **连接器服务目录：DS-Bot `CATALOG / entryOf`。**

    **功能和改动：** 按服务提供可配置的连接器条目，向用户呈现服务、账户、可用范围及其前置条件。

    **改后的好处：** 用户更容易理解自己连接了什么，Agent 也能围绕用户实际选择的服务发现能力。

    **证据：** [DS-Bot 连接器目录](../../project/DS-Bot/ds-bot/src/host/connectors/catalog.js#L20)定义服务条目；[Morde 连接设置](../../web/portal/src/routes/Connections.tsx)是现有产品入口。

12. **发现和执行双重授权：DS-Bot `createGateway`、Morde `authorizeMCPCall`。**

    **功能和改动：** 列工具时过滤，实际派发时再次校验用户、项目、凭据版本、作用域和精确审批；凭据由服务端或代理持有。

    **改后的好处：** 授权撤销、账户切换或工具说明变化后，旧工具名不能继续越权执行。

    **证据：** [DS-Bot 网关](../../project/DS-Bot/ds-bot/src/host/connectors/gateway.js#L46)在列举和调用时过滤；[Morde MCP 调用](../../server/internal/app/cloud_dsh_mcp.go)保存具体授权与操作边界。远端自称只读不能独立充当授权证明。

13. **服务配置与实际调用者分离：LibreChat `resolveAllowlists / getServerConfig`。**

    **功能和改动：** 分开解析服务端配置、具体用户或角色、网络地址白名单及当次操作权限。

    **改后的好处：** 某个服务已经配置，不会被误认为任何用户、项目或目标都可以访问。

    **证据：** [LibreChat 配置解析](../../project/LibreChat/packages/api/src/mcp/registry/MCPServersRegistry.ts#L532)包含请求上下文；[Morde 已选连接器测试](../../server/internal/app/cloud_dsh_mcp_selected_test.go)覆盖撤权和选择变化。

14. **按需发现和读取技能：DSH `SkillProvider.list / get`。**

    **功能和改动：** 先返回技能摘要、来源及可用性，再按选中的定位符读取正文；读取走 Morde Broker，按版本、用户和任务记账。

    **改后的好处：** 可接入不同来源的方法，减少每轮携带全部正文，并保留授权、审计和恢复语义。

    **证据：** [DSH SkillProvider](../../project/deepseek-harness/packages/skill/skill/src/index.ts#L230)区分目录和正文；[Morde 技能读取](../../server/internal/app/cloud_dsh_skills.go#L157)提供现有授权入口。本次会话复跑[技能读取重放用例](../../server/internal/app/cloud_dsh_tool_broker_test.go#L1541)通过。

15. **区分用户调用与模型自动发现：OpenClaw `isSkillPromptVisible / isSkillUserInvocable`。**

    **功能和改动：** 为技能分别设置用户能否主动选用、模型能否自动发现和调用。

    **改后的好处：** 用户明确选择的方法仍可使用，同时避免模型自动调用仅适合人工触发的方法。

    **证据：** [OpenClaw 可见性函数](../../project/openclaw/src/skills/discovery/skill-index.ts#L14)明确分开两个条件；[pstack 原文约束](Morde-Harness-能力设计与开工评审.md#76-github-上哪些-pstack-可以给-morde-用)记录了显式调用限制。

16. **技能同名和别名消歧：OpenClaw `resolveSkillStatusEntry`。**

    **功能和改动：** 精确名称优先；同一层级存在多个候选时显示来源与范围，不能按加载顺序悄悄选第一个。

    **改后的好处：** 项目、个人或上游方法重名时，减少读取或修改错技能的情况。

    **证据：** [OpenClaw 名称解析](../../project/openclaw/src/skills/discovery/skill-index.ts#L32)在最强匹配有多个候选时返回空；Morde 自有与 pstack 的 `correct` 就是需要区分的例子。

17. **技能完整依赖树和版本：OpenClaw `digestClawHubSkillTree / checkClawHubSkillPlanAtPath`。**

    **功能和改动：** 固定来源、许可、入口文件及附属文件摘要；更新时比较整棵依赖树并限制越界路径和链接。

    **改后的好处：** 附属说明变化、文件缺失或技能被替换时可识别并停止使用旧版本，恢复任务时更可追溯。

    **证据：** [OpenClaw 摘要与校验](../../project/openclaw/src/skills/lifecycle/skill-tree-digest.ts#L14)核对文件内容并拒绝符号链接和硬链接；[Morde 导入合同](Morde-Harness-能力设计与开工评审.md#76-github-上哪些-pstack-可以给-morde-用)规定来源及文件清单。

18. **技能适用条件与效果声明：`ResolveSkillForTask / ReadPinnedSkill`。**

    **功能和改动：** 给方法记录支持的产物、所需能力、允许效果、适用和不适用条件、验证方式；按当前任务约束筛选后读取。

    **改后的好处：** 用户只要求聊天比较时，不会因为方法默认要求生成文件或公开搜索而引入不需要的动作。

    **证据：** [设计 §7.7](Morde-Harness-能力设计与开工评审.md#77-morde-应该主动选哪些工作方法)指出 `compare-options` 摘要与正文要求不同；[当前方法正文](../../server/internal/app/cloud_dsh_skills/compare-options.md)可直接检查。

19. **产品能力指南：nanoMuse `desktopSkillProvider`。**

    **功能和改动：** 基于 DSH 公共接口独立编写 Morde 的 PC、iOS、任务、云电脑和前置条件指南，按实际宿主提供必要上下文。

    **改后的好处：** Agent 更容易知道怎样在当前产品中完成任务，不必把用户本机路径当成共享服务端路径。

    **证据：** [nanoMuse Provider](../../project/nanoMuse/harness/dsh-nanomuse/src/capability-skill.ts#L16)先列摘要再读取正文；[其许可证](../../project/nanoMuse/LICENSE)为 GPL，应独立实现而非直接复制。

20. **文件定位工具：DSH `tool-fs-search` 的 `glob / grep`。**

    **功能和改动：** 在授权工作区内按文件名、路径和内容定位，限制输出、超时和进程环境，并返回实际扫描范围。

    **改后的好处：** 面对较大项目时，Agent 能先定位相关文件，再读取必要上下文，减少盲目逐文件探索。

    **证据：** [DSH 搜索插件](../../project/deepseek-harness/packages/fs/tool-fs-search/src/index.ts#L1)通过固定 ripgrep 参数和 `subprocess` 工作；必须适配 Morde 工作区和 Broker 边界。

21. **大文件与来源窗口读取：`morde_workspace_read_range`、拟定 `ReadSourceRange`。**

    **功能和改动：** 按授权对象、快照、路径和字节或行范围读取，返回来源身份、覆盖范围、截断原因及可续读位置，保护 UTF-8 边界。

    **改后的好处：** Agent 能读取大文件中的定义、调用点和测试，不必因整文件超过上限就失去关键证据。

    **证据：** [工作区范围读取](../../server/internal/app/cloud_dsh_workspace_tools.go#L633)有路径、敏感范围及读取上限检查；[设计 §2.1](Morde-Harness-能力设计与开工评审.md#21-截图样例工程工具与消息交付的源码事实)记录了基线整文件限制和超限文件大小。

22. **授权副本局部补丁：`ApplyCandidatePatch`、`publishWorkspacePatch`。**

    **功能和改动：** 对固定版本和文件摘要应用有界、不重叠的局部修改；多文件候选完整生成后一次提交，冲突返回具体位置并重新读取。

    **改后的好处：** 避免整文件覆盖和把半完成补丁当成可评审成果，也能让每次改动对应可追溯候选。

    **证据：** [工作区补丁发布](../../server/internal/app/cloud_dsh_workspace_tools.go#L962)及[设计 §5.2](Morde-Harness-能力设计与开工评审.md#52-仓库专项与大文件读取协议)规定基线、摘要与候选身份。

23. **仓库目标及版本固定：拟定 `repo_resolve`。**

    **功能和改动：** 把用户指定仓库和分支、标签或提交解析为固定 commit 与 tree；非 Git 工作区使用快照或 manifest 身份。

    **改后的好处：** 读取、修改和验证都针对同一版本，不会因分支移动或同名本地仓库而混淆目标。

    **证据：** [仓库操作合同](Morde-Harness-能力设计与开工评审.md#52-仓库专项与大文件读取协议)定义输入、commit 和根 tree；[任务目标绑定](../../server/internal/app/cloud_dsh_harness_binding.go)提供接入位置。

24. **仓库目录及有界搜索：拟定 `repo_tree / repo_search`。**

    **功能和改动：** 对固定版本按目录逐层枚举、在已授权范围搜索，返回截断、跳过范围和游标；不能把不完整结果当作全仓库结论。

    **改后的好处：** Agent 能更快定位实现，同时清楚说明没有搜索到的地方和可能遗漏的范围。

    **证据：** [设计中的仓库合同](Morde-Harness-能力设计与开工评审.md#52-仓库专项与大文件读取协议)规定 tree 完整性与搜索覆盖；[DSH glob/grep](../../project/deepseek-harness/packages/fs/tool-fs-search/src/index.ts)提供可适配的定位能力。

25. **固定版本的源码引用：拟定 `repo_read`、`ReadSourceRange`。**

    **功能和改动：** 读取固定源码对象的上下文，记录路径、版本、行或字节范围和摘要；链接与实际读取内容绑定。

    **改后的好处：** 用户可以打开具体实现核对结论，避免仅靠仓库首页、文件名或搜索片段解释代码行为。

    **证据：** [设计中的源码读取合同](Morde-Harness-能力设计与开工评审.md#52-仓库专项与大文件读取协议)要求来源、范围和完整性；[Step 来源定位](../../server/internal/app/task_step_detail.go)是现有接入点。

26. **真实 Issue 与修前基线：`resolve_issue_baseline`、`ReadCurrentTaskGitHubIssueBaseline`。**

    **功能和改动：** 绑定获批准的 Issue、固定 commit/tree、来源读取、工作区快照和授权版本；授权变化或来源不匹配时使回执失效。

    **改后的好处：** 缺陷修复能够说明复现的是哪个问题、哪份旧代码，避免拿同名仓库或浮动分支充当基线。

    **证据：** [Issue 基线工作区比较](../../server/internal/app/task_github_issue_baseline_workspace.go)和[GitHub 只读能力](../../server/internal/app/mcp_github_readonly.go)提供来源与授权校验；真实任务仍须按[设计验收](Morde-Harness-能力设计与开工评审.md#101-首批两条可验收的交付体验)复核。

27. **附件和表格范围读取：`executeTaskAttachmentRead`、拟定 `ReadSourceRange`。**

    **功能和改动：** 为获授权附件返回格式、页或工作表、逻辑行、来源版本、覆盖和截断信息；CSV 要正确处理引号内换行、重复列名和缺值。

    **改后的好处：** 对长文档或数据表作结论时，能指出实际读取了哪页、哪行，避免把半页或错误物理行当成完整数据。

    **证据：** [附件工具](../../server/internal/app/cloud_dsh_task_attachments.go)、[PDF 页证据](../../server/internal/app/cloud_dsh_task_attachments_pdf.go)和[设计 §5.3](Morde-Harness-能力设计与开工评审.md#53-通用资料与桌面工具需要返回什么)说明当前入口及需要的范围信息。

28. **可复算的数据分析。**

    **功能和改动：** 对关键指标记录期间、分子、分母、单位、筛选、去重与缺失项，使用受权数据和确定性计算复核数字，区分事实与可能原因。

    **改后的好处：** 用户能核对指标口径，减少把增长人数误写成增长率或把相关性写成原因。

    **证据：** [设计中的经营会样例](Morde-Harness-能力设计与开工评审.md#102-三类扩展场景)给出 100/1000 与 120/1500，可独立复算出转化率从 10% 降至 8%；这只是验收夹具，不是线上收益数据。

29. **网页搜索、读取和一致的重试策略：DSH `tool-web`、Worker 网页守卫。**

    **功能和改动：** 通过授权 provider 搜索和读取，统一 Node 与 Go 对空结果、不同页面窗口、失败和重试次数的判定，返回可检查来源。

    **改后的好处：** 减少“换了查询或窗口却被不同层错误拦截”，也能让用户核查答案出处。

    **证据：** [DSH 网页工具](../../project/deepseek-harness/packages/web/tool-web/src/index.ts)提供 provider 接口；[设计 §2.1](Morde-Harness-能力设计与开工评审.md#21-截图样例工程工具与消息交付的源码事实)记录了基线 Node 允许而 Worker 拒绝的两组组件复现。

30. **授权环境内执行命令：DSH `tool-bash`、Morde Runtime Shell。**

    **功能和改动：** 在绑定的工作目录和受权沙箱中执行命令，记录实际参数、退出状态、输出范围和操作身份，终端使用仍经过 Broker。

    **改后的好处：** Agent 可以根据项目实际命令构建、测试和诊断，同时能向用户说明到底运行了什么、是否成功。

    **证据：** [DSH Bash 工具](../../project/deepseek-harness/packages/shell/tool-bash/src/index.ts#L34)依赖 shell 和工作目录；[Morde Runtime 受限执行](../../runtime/morde-runtime/runtimeactions/shell_linux.go)承载实际环境与回执。

31. **指定云电脑的观察、操作与业务读回。**

    **功能和改动：** 操作前绑定用户指定 Host、窗口和目标；动作后重新观察或读取明确的作业、业务状态与文件内容；响应丢失时先对账。

    **改后的好处：** 用户能够知道指定电脑上业务是否真的完成，避免把点击成功、弹窗出现或同名旧文件误报为结果。

    **证据：** [桌面 Handler](../../runtime/morde-runtime/runtime_desktop/handler.go)校验操作所需观察；[设计 §5.3 和指定电脑场景](Morde-Harness-能力设计与开工评审.md#102-三类扩展场景)要求业务后置条件和产物读回。

32. **依据缺口选择下一步：拟定 `EvaluateNextAction`。**

    **功能和改动：** 在允许的权限和预算内，结合当前未满足要求、证据、候选、期限及可用能力，选择继续、换路、对账、等待、提问或交付。

    **改后的好处：** Agent 遇到一项失败时能继续合法的独立工作，不必把选择工具和下一步的责任退给用户。

    **证据：** [设计 §6.1](Morde-Harness-能力设计与开工评审.md#next-action)给出了输入、决策类型和预期观察；[Worker 执行入口](../../server/internal/worker/cloud_dsh_executor.go)是现有接入点。

33. **交付前检查缺项：OpenBot `finishCheckPrompt / finishCheckGap`。**

    **功能和改动：** 比对原请求、计划、近期操作、候选答复及未完成项；在仍有合法可完成工作时，向同一 DSH 会话返回具体缺口。

    **改后的好处：** 减少“读取了一点材料或完成部分任务就宣布全部完成”的情况。

    **证据：** [OpenBot 完成检查](../../project/openbot/src/backend/agent/finish-check.ts#L97)实际比较这些输入；[Morde 有界复核记录](../验证记录/Morde-Harness-首批两条交付流程执行记录.md#s02e--结稿前一次有界复核)包含受控模型实验。OpenBot 为非商业许可，应独立实现行为。

34. **停滞检测与有限换路。**

    **功能和改动：** 按目标版本、动作、来源窗口和待解决要求识别是否获得新证据；连续无实质进展时只尝试有区别的授权方案，不能让心跳重置预算。

    **改后的好处：** 减少重复搜索、重复读取和无进展的长时间运行，同时保留真正可继续的任务。

    **证据：** [设计 §7.1](Morde-Harness-能力设计与开工评审.md#71-只有一个执行循环)规定同一缺口与新证据的计数；[Worker 停滞处理](../../server/internal/store/postgres/task_agent_stall.go)是现有接入点。

35. **限流和普通失败返回同一任务：`runCloudDSH`、`AgentToolFailed`。**

    **功能和改动：** 区分已确认失败、限流、未派发和结果未知；保存失败回执与复查时间，在合法范围内选择同目标替代或继续独立项。

    **改后的好处：** 某一个服务限流不会必然让整项工作提前结束；用户仍能收到已完成部分和真实等待原因。

    **证据：** [Worker 工具回包处理](../../server/internal/worker/cloud_dsh_session_tree.go)、[MCP 限流处理](../../server/internal/app/cloud_dsh_mcp.go)及[设计 §7.1](Morde-Harness-能力设计与开工评审.md#71-只有一个执行循环)定义失败和任务终态的区别。

36. **外部操作幂等与未知结果对账：`CloudDSHToolBroker.Reconcile`。**

    **功能和改动：** 将操作键、目标、参数摘要和实例绑定；已派发但结果未知时先查询账本或外部状态，无法证明未执行时不生成新操作重做。

    **改后的好处：** 网络丢包或重启后，减少重复写文件、重复导出和重复产生外部副作用。

    **证据：** [Broker 操作与对账](../../server/internal/app/cloud_dsh_tool_broker.go)和[派发准入](../../server/internal/store/postgres/task_agent_tool_admission.go)提供操作边界；设计中以丢失导出回包为反例。[指定电脑场景](Morde-Harness-能力设计与开工评审.md#102-三类扩展场景)

37. **持久等待与到期唤醒：`RegisterTaskWait / ClaimDueWait`，参考 Mercury `markRetry / recoverInterrupted`。**

    **功能和改动：** 保存等待对象、修订、唤醒事件、复查时间和到期动作；释放执行资源，到点或收到事件后只允许一个有效认领。

    **改后的好处：** 用户关闭客户端或 Worker 重启后，等待外部作业、授权或电脑恢复的任务仍能继续，而不是依赖客户端心跳。

    **证据：** [等待登记与到期认领](../../server/internal/store/postgres/task_execution.go#L1295)、[等待集成测试](../../server/internal/store/postgres/task_external_wait_integration_test.go)和[Mercury 中断恢复](../../project/mercury-agent/src/core/work-ledger.ts#L197)可核查各自机制；实际跨夜效果须另验。

38. **步骤级审批和独立工作：`pauseForApproval / RespondToPendingRequest`。**

    **功能和改动：** 审批绑定具体步骤、目标、参数和修订；某项等待人决定时，允许不依赖该项且已授权的步骤继续，批准与普通澄清分别处理。

    **改后的好处：** 一个外部操作待批不会无条件拖住整个任务，用户回来只需处理真正影响结果的决定。

    **证据：** [Broker 审批入口](../../server/internal/app/cloud_dsh_tool_broker.go)、[待答事务](../../server/internal/store/postgres/task_pending.go)和[设计中的步骤级等待](Morde-Harness-能力设计与开工评审.md#74-用户睡着之后工作由谁接手)提供对应边界；批准后的实际副作用须按 K05 核验。

39. **同一 DSH 下的子 Agent 协作。**

    **功能和改动：** 主 Agent 根据目标拆分独立子任务，检查资源是否冲突、继承授权与预算；收回实际结果、失败及证据后由主 Agent 复核汇总。

    **改后的好处：** 互不冲突的工作可并行，用户仍能在原会话收到统一结果；不会把“已委派”误报为“已完成”。

    **证据：** [DSH 子会话及检查点](../../server/internal/worker/cloud_dsh_session_tree.go)和[设计 §7.3](Morde-Harness-能力设计与开工评审.md#73-子-agent互斥和重启)定义子任务、互斥与恢复，必须使用同一 DSH Runtime。

40. **为验证和答复预留预算：`PrepareTaskModelBudget`。**

    **功能和改动：** 根据真实模型窗口、账本和任务阶段估计后续验证及交付余量；父子任务共享预算准入，不把规划预留当作已经扣费。

    **改后的好处：** 降低探索阶段用尽额度，导致有候选却没有资源完成必要验证或向用户回告的风险。

    **证据：** [预算准备](../../server/internal/app/model_budget_preparation.go)、[预算事务](../../server/internal/store/postgres/model_budget_preparation.go)和[设计 §7.2](Morde-Harness-能力设计与开工评审.md#72-每次花费之前看得到验证与答复的余量)分别说明投影和账本责任。

41. **已核验方法的积累与受权召回：`Capture / Recall / Retire`。**

    **功能和改动：** 从可读取且已验证的结果提炼方法候选，记录范围、条件、版本和来源；独立变体验证后按授权召回，过期或撤权时停用。

    **改后的好处：** 适用的项目约定和验收方法可以复用，减少用户反复交代，同时避免把上次数字、密码或一次性审批带到新任务。

    **证据：** [经验服务](../../server/internal/app/task_experience_shadow.go#L23)定义提取、召回和撤销；[设计 §7.5](Morde-Harness-能力设计与开工评审.md#75-工作方法怎样积累什么时候主动出手)要求来源重验和独立变体对照。

42. **主动关注与去重通知：`ClassifyInitiative`、`GoalAgentTriggerService.ProcessPending`。**

    **功能和改动：** 区分当前任务内可自行处理的异常、仅提出建议的范围外事项和用户明确开启的持续关注；通知绑定事实变化及事件身份。

    **改后的好处：** 重要风险能及时出现，同一问题没有变化时不反复打扰，也不会把原任务授权扩大到新任务。

    **证据：** [Goal 跟进入口](../../server/internal/app/goal_agent_triggers.go#L68)、[通知服务](../../server/internal/app/notification_service.go)和[设计 §7.5](Morde-Harness-能力设计与开工评审.md#75-工作方法怎样积累什么时候主动出手)定义触发和授权区别。

43. **含糊需求到可评审改动：`reviewable-product-change`、pstack `principle-experience-first`。**

    **功能和改动：** 从用户入口和设计材料识别正常、加载、空、错误及恢复状态，登记关键假设，在授权副本产生最小改动并验证同一候选。

    **改后的好处：** 产品经理或设计师不必提供函数名，也能得到可打开的改动、体验证据和未验范围。

    **证据：** [Morde 产品改动方法](../../server/internal/app/cloud_dsh_skills/reviewable-product-change.md)、[上游体验原则](https://github.com/cursor/plugins/blob/4d5593ed7f5d978ab643800443aad3d8c131d289/pstack/skills/principle-experience-first/SKILL.md)和[设计中的 C07](Morde-Harness-能力设计与开工评审.md#101-首批两条可验收的交付体验)可核查方法与验收。

44. **真实缺陷定位与根因修复：`verified-bug-fix`、pstack `principle-fix-root-causes`。**

    **功能和改动：** 先在授权基线实际复现，定位最早错误，做最小修复，再跑同一行为和相邻回归；无法复现时区分事实与推测。

    **改后的好处：** 减少只修改表面提示或凭推测声称修复，工程师能审查根因、候选和实际验证。

    **证据：** [Morde 缺陷方法](../../server/internal/app/cloud_dsh_skills/verified-bug-fix.md)、[上游根因原则](https://github.com/cursor/plugins/blob/4d5593ed7f5d978ab643800443aad3d8c131d289/pstack/skills/principle-fix-root-causes/SKILL.md)和[方法读取验证记录](../验证记录/Morde-Harness-首批两条交付流程执行记录.md#s08--按-morde-场景提炼缺陷处理方法--2026-12-01)。

45. **围绕用户行为设计回归：pstack `principle-test-behavior-not-implementation`。**

    **功能和改动：** 为用户可观察结果和相邻状态写检查，避免测试仅复制内部实现或只断言函数被调用。

    **改后的好处：** 内部结构改变但行为不变时减少无意义测试破坏；相邻业务行为被破坏时更容易发现。

    **证据：** [上游行为测试原则](https://github.com/cursor/plugins/blob/4d5593ed7f5d978ab643800443aad3d8c131d289/pstack/skills/principle-test-behavior-not-implementation/SKILL.md)和[设计中的 C07 状态验收](Morde-Harness-能力设计与开工评审.md#101-首批两条可验收的交付体验)给出对应判据。

46. **同一回归定义的红绿配对：`candidateRegressionTestPairRequest`、`taskValidationRegressionPairReplay`。**

    **功能和改动：** 从当前任务计划和实际测试定义生成受限配对，在固定基线和最终候选用同环境、同工具链重跑；回执绑定两侧快照、测试定义、退出码和失败事实。

    **改后的好处：** 用户可以检查旧版本为何失败、最终候选是否通过，避免把另一个候选或未运行测试当成修复证据。

    **证据：** [配对请求](../../server/internal/app/task_validation_regression_pair.go)、[Store 回放](../../server/internal/store/postgres/task_validation_plan_replay.go)和[本地 Linux 合成回归记录](../验证记录/Morde-Harness-首批两条交付流程执行记录.md#b02g--按计划生成配对与本地-linux-实跑--2026-12-01)可核查。配对不单独证明 Agent 修前确曾复现，也不能证明业务覆盖完整。

47. **复杂设计的独立方案与收敛：pstack `architect / arena`。**

    **功能和改动：** 对跨模块或有争议的改动先追踪现有系统，再比较类型、接口和模块边界；必要时让资源不冲突的 DSH 子 Agent 独立提出方案并由主 Agent 复核。

    **改后的好处：** 重要架构选择更容易在实现前暴露状态归属和接口冲突，降低反复返工。

    **证据：** [上游 architect](https://github.com/cursor/plugins/blob/4d5593ed7f5d978ab643800443aad3d8c131d289/pstack/skills/architect/SKILL.md)和[多视角方案](https://github.com/finografic/pstack/blob/629dc5ea1c816031125231ca1c647afbc57d2e63/skills/design/architect/SKILL.md)说明不同方案及收敛过程；小任务无需强制并行。

48. **阻止重复工程错误：pstack `correct`。**

    **功能和改动：** 归纳反复出现的错误，优先通过架构、类型、明确报错的检查或必要测试阻止重犯；与 Morde 现有同名技能使用命名空间区分。

    **改后的好处：** 常见错误不必依赖每个 Agent 恰好读到同一条说明，后续修改更容易沿正确路径完成。

    **证据：** [上游 correct](https://github.com/cursor/plugins/blob/4d5593ed7f5d978ab643800443aad3d8c131d289/pstack/skills/correct/SKILL.md)与[Morde 自有 correct](../../.agents/skills/correct/SKILL.md)职责不同；任何新增检查都应能针对已发生的错误验证。

49. **解释性能与评测数字：pstack `principle-explain-the-number`。**

    **功能和改动：** 报告测量条件、实际运行次数、波动、资源限制，排除缓存、跳过和错误路径；引用与同一指标对应的前后证据。

    **改后的好处：** 用户能区分真实改善、测量噪声和工作没有执行，减少无依据的性能承诺。

    **证据：** [上游数字解释原则](https://github.com/cursor/plugins/blob/4d5593ed7f5d978ab643800443aad3d8c131d289/pstack/skills/principle-explain-the-number/SKILL.md)规定波动和限制因素；[Morde 结果证据工具](../../server/internal/worker/cloud_dsh_executor.go#L874)要求同指标的可对照回执。

50. **正文与证据位置绑定：`TaskResultClaim`、`TaskValidationEvidenceRecord`。**

    **功能和改动：** 模型提交分段正文和当前任务中实际可见的来源引用；由程序在最终排版后计算 UTF-8 字节范围并核验版本与权限。

    **改后的好处：** 中文、emoji 或 Markdown 调整后，结论仍能准确指向实际依据，减少模型手算偏移导致的引用失配。

    **证据：** [现有主张验证](../../server/internal/app/task_validation.go)使用正文范围；[设计 §8.2](Morde-Harness-能力设计与开工评审.md#82-把自然语言结论接到现有证据模型)规定最终正文与引用重建。

51. **任务完成和用户新消息的发布仲裁：拟定 `PublishTaskOutcome`。**

    **功能和改动：** 对进度追问、修改要求和正式结果竞争进行同修订仲裁；保留合法历史，防止旧稿覆盖新要求或同一结果重复发布。

    **改后的好处：** 用户在任务收尾时追问或改变要求，原会话仍能看到正确的当前结果，不必判断哪个终稿有效。

    **证据：** [结果发布事务](../../server/internal/store/postgres/conversation_result_review.go)、[终态回告事务](../../server/internal/store/postgres/task_terminal_delivery_delivery.go)和[设计 §9.1](Morde-Harness-能力设计与开工评审.md#91-终稿已经准备好时用户又说了一句话)提供竞争边界。

52. **完整、部分和受阻成果的原会话回告。**

    **功能和改动：** 根据真实操作、当前候选及可披露证据，明确说明交付物、已验证范围、未完成原因和必要决定；结果整理失败时仍保留有依据的简短回告。

    **改后的好处：** 用户不需要翻执行日志就能接手，也不会把环境阻塞、推测或只完成一部分当成完整成功。

    **证据：** [结果整理合同](../../server/internal/app/conversation_route_decision.go)要求区分实际读取与未验证内容；[设计 §9](Morde-Harness-能力设计与开工评审.md#9-结果发布与读模型)区分发布事实和前台收件。

53. **跨端补读和已应用回执：`RecordConversationDeliveryReceipt`，参考 Mercury `getUndeliveredResponses / markDelivered`。**

    **功能和改动：** 正式结果在服务端持久化后，PC 与 iOS 按同账号和权限补读；每端记录其已应用的消息，重连只补读，不重复执行任务。

    **改后的好处：** 关闭客户端或漏掉推送后，用户仍能在另一端接续看到同一个结果。

    **证据：** [Morde 前台回执](../../server/internal/store/postgres/conversation_delivery_receipts.go#L11)核对正式消息、修订和读取者；[Mercury 未送达结果](../../project/mercury-agent/src/core/work-ledger.ts#L225)展示完成与送达分开记录。

54. **内部活动筛选：Muse `isInternalActivity / isBackgroundOnly`。**

    **功能和改动：** 区分内部后台活动和用户需要理解的进展；重大风险、待决事项和最终证据不得隐藏在后台分组中。

    **改后的好处：** 长任务聊天更容易阅读，用户仍能看到会影响自己决定的信息。

    **证据：** [Muse 活动分类](../../project/muse-desktop/src/renderer/src/activity.ts#L3)区分内部事件；[Morde 产品表达约定](../../AGENTS.md#面向用户的工作与表达)要求用户可理解的信息。

55. **工具步骤折叠与展开：Muse `ToolGroup`。**

    **功能和改动：** 将连续的工具工作按用户能理解的活动分组，提供摘要和按需展开入口，并保留错误与实际结果。

    **改后的好处：** 用户能快速了解工作进度，需要追查时仍能找到相关细节，而不必在聊天中逐条阅读技术日志。

    **证据：** [Muse ToolGroup](../../project/muse-desktop/src/renderer/src/components/Transcript.tsx#L214)汇总工具并支持展开；Morde 应在实际 PC 客户端按统一 UI 规范验证。

56. **明确的授权卡片：Muse `ApprovalCard`。**

    **功能和改动：** 在原会话说明目标服务、账户、对象、具体动作和影响，允许批准或拒绝；PC 和 iOS 使用同一待批身份。

    **改后的好处：** 用户知道自己批准什么，减少普通文本答复被误当成操作授权的风险。

    **证据：** [Muse 审批卡片](../../project/muse-desktop/src/renderer/src/components/Transcript.tsx#L322)、[Morde PC 审批入口](../../web/portal/src/routes/Assistant.tsx#L5894)和[步骤级审批合同](Morde-Harness-能力设计与开工评审.md#10-实际页面api-与一次用户操作)可核查。

57. **必要业务决定卡片：Muse `QuestionCard`。**

    **功能和改动：** 只提出会实质改变成果的具体问题，提供选项、建议及自由回答；当前授权内的技术选择由 Agent 自行处理。

    **改后的好处：** 用户只需对自己能判断的业务选择拍板，不必确认测试命令或内部验收清单。

    **证据：** [Muse 问题卡片](../../project/muse-desktop/src/renderer/src/components/Transcript.tsx#L379)支持选项和文本；[Morde 澄清入口](../../web/portal/src/routes/Assistant.tsx#L5161)和[用户表达约定](../../AGENTS.md#面向用户的工作与表达)给出接入及交互边界。

58. **在原会话打开成品、差异和证据。**

    **功能和改动：** 将正式消息与当前候选、可打开的文件或差异、验证范围和来源入口关联；读取时重新检查当前用户权限，历史产物保持正确修订归属。

    **改后的好处：** 用户可以从原聊天直接核验交付物和依据，而不必翻找工作日志，也不会把历史候选当成当前成果。

    **证据：** [Task 产物读取](../../server/internal/app/task_artifact_content.go)、[工作区差异](../../server/internal/app/workspace_diff.go)和[设计 §10](Morde-Harness-能力设计与开工评审.md#10-实际页面api-与一次用户操作)规定成果入口及授权。

59. **反馈错误后的修订和证据重验。**

    **功能和改动：** 用户针对正式消息、要求、候选或来源提出纠正时，关联原事实并创建合适的新修订；只重验受影响内容，保留历史和权限边界。

    **改后的好处：** 用户指出“这里不对”后能看到对应事实如何改变，避免整份工作无故重做或旧证据继续冒充新结论。

    **证据：** [会话修订事务](../../server/internal/store/postgres/conversation_route_revisions.go)和[设计 §10.4](Morde-Harness-能力设计与开工评审.md#104-用户如何知道它值得托付也能纠正它)规定反馈对象、版本与失权处理。

60. **固定条件的真实任务与故障验收。**

    **功能和改动：** 冻结模型、权限、预算、输入和候选，分别比较工具发现、方法、恢复和交付；覆盖 C07、G13、K01–K07、独立留出、真实 PC、iOS 接续与跨夜恢复。

    **改后的好处：** 可以判断哪些改动真的提高完整交付、减少错误和不必要打扰，而不是仅凭安装成功、测试文件存在或单次演示判断有效。

    **证据：** [设计 §11.1](Morde-Harness-能力设计与开工评审.md#111-评测方法)定义对照条件和指标；[K01–K07](Morde-Harness-能力设计与开工评审.md#capability-gates)定义容量、中文、撤权、技能、恢复、实际方法收益和跨端验收。


61. **针对可复现缺陷先写失败检查：pstack `tdd`。**

    **功能和改动：** 对有清晰、成本可控测试路径的缺陷，先写能反映预期行为的最小检查，确认它因目标问题失败，再修复并重跑；测试路径不可用时如实记录限制。

    **改后的好处：** 可把“这个问题确实发生、修改后对应行为恢复”变成可重复检查，减少先改代码再猜测是否修好的情况。

    **证据：** [上游 TDD 方法](https://github.com/cursor/plugins/blob/4d5593ed7f5d978ab643800443aad3d8c131d289/pstack/skills/tdd/SKILL.md)规定先确认失败原因；[设计中的真实缺陷验收](Morde-Harness-能力设计与开工评审.md#101-首批两条可验收的交付体验)要求修前复现和最终候选验证。

62. **项目规格变化与验收同步：pstack `ps-spec`。**

    **功能和改动：** 当用户改变范围或原方案被事实推翻时，将变化及原因关联当前任务修订，并同步受影响的规格、验收条件和状态；项目文件改动仍受原交办授权约束。

    **改后的好处：** 开发方向改变后，当前实施内容和验收依据保持一致，减少按过时条件交付或漏验新要求。

    **证据：** [上游 ps-spec](https://github.com/phthomas/pstack/blob/faa4e9fb22e5cd19ac85ca094f6056ba89eaa701/.agents/skills/ps-spec/SKILL.md)将规格和阶段状态一起更新；[Morde 修订事务](../../server/internal/store/postgres/conversation_route_revisions.go)提供任务侧接入位置。

63. **技能跨宿主移植及来源说明：pstack 可移植版本。**

    **功能和改动：** 把上游提交、许可证、依赖文件、支持宿主、中文名称及调用限制记录为技能版本元数据；按任务和租户通过 Provider 加载，不使用共享 Worker 的全局安装路径。

    **改后的好处：** 同一方法适配不同宿主时更容易核对来源和缺失依赖，也能避免同名近似版本相互覆盖。

    **证据：** [设计中的 pstack 来源对照](Morde-Harness-能力设计与开工评审.md#76-github-上哪些-pstack-可以给-morde-用)列出 DSH 移植映射、中文分支和版本清单；[DSH SkillProvider](../../project/deepseek-harness/packages/skill/skill/src/index.ts#L246)提供目录及正文接入点。

64. **可选的远程方法目录：pstack MCP 的 `list_pstack_skills / get_pstack_skill / get_pstack_agent`。**

    **功能和改动：** 确有动态方法库需求并获授权时，通过已选连接器发现目录、读取具体方法或角色说明，固定 schema 并保留访问、撤权及字节限制；返回角色说明本身不启动子 Agent。

    **改后的好处：** 对需要动态更新方法库的场景，可以按需发现和读取方法，不必把所有正文预先放入每次上下文。

    **证据：** [上游 MCP 服务源码](https://github.com/ahmedbenaw/pstack/blob/d478a0dd244b72c5bbac8c98b132c373a3502375/mcp-server/src/index.ts)声明目录、读取工具及无连接级认证的前提；[设计评审](Morde-Harness-能力设计与开工评审.md#76-github-上哪些-pstack-可以给-morde-用)明确它不是首批交付的必需依赖。

