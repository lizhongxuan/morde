# Morde Muse 必要功能｜执行记录

**对照基线：** `38ffcf516d7fcc1061624a6b0ac48b4fbdb2b496`。候选改动仅在隔离环境验证。下表不将 API 接受写成设备已经显示，也不将用户打开会话写成人已读。

| 用例 | 证据 | 尚未验证 |
|---|---|---|
| A02 改口、冷重连和单一结果 | `TestConversationRevisionStopsRealAgentAndRestartsWithLatestMessages` 在实际 DSH + 隔离 PostgreSQL 16.16 上通过，使用替身模型；旧修订结果和迟到回执不盖掉当前回复，冷读仍只有一份有效结果。 | PC/iPhone 真机改口、冷启动和到屏。 |
| A03 同一个浏览器接管和归还 | `TestDSHBrowserUserHandoffResumesSameTaskThroughWorker` 与 `TestRuntimeBrowserUserHandoffResultMustMatchRequestedTaskTarget` 均通过。实际 DSH/Worker 使用替身模型、浏览器和用户决定；原 Task/Session/目标保留，已记账调用不重复。 | 真实浏览器由人登录后归还。 |
| B01 签名与权限契约 | `TestAPNsPayloadIsGenericAndResponseIsClassified`、`TestIOSPushAPIRoutesUseVerifiedInstallationAndCurrentRevision` 通过。测试签名、固定通用载荷、结果分类和安装范围。`TestPostgresIOSPushFollowsDurableNoticesAndScopesInstallations` 在隔离 PostgreSQL 通过，覆盖水位、注册去重、跨账号、租约重试、旧修订、审批过期、安装撤权及回收。真实 APNs 未调用。 | Sandbox 签名包、系统权限，以及 iPhone 锁屏、冷启动和真实送达。 |
| B02/B03 iOS 源码 | Xcode 27.2 Simulator SDK 对 APNs delegate、注册方法代表片段类型检查；新增 4 个 XCTest 仅语法检查。两处通知详情 GET 使用原生客户端凭据，Task/Conversation 继续使用既有 Portal 路径。 | 全 App 构建；CoreSimulator 不可连接，当前 Mac 无可写缓存；设备 XCTest 未执行。 |
| C01–C03 GitHub 只读 | PC Connections 33 项通过，隔离 PostgreSQL 授权/撤权 2 组通过。Go 目标用例检查官方 MCP、仓库选择、只读约束、撤权及服务端预配置 OAuth。 | 真实 GitHub App 的 OAuth 授权和隔离仓库的现场复验。 |
| D01–D03 周报日期变化 | 22 项 PC 组件测试覆盖原聊天链接、授权详情、下次运行、历史、暂停和查不到时的状态；7 项 Host 用例及 4 组 PostgreSQL 集成包含 baseline、无变化、变化、重复、失败、撤权。 | PC 实际登录操作、iOS 原生深链接、真实模型和实际浏览器的端到端组合。 |
| E01–E02 可控记忆 | 36 项 PersonalData 组件测试、TypeScript/定向 lint、应用/API Go 9 组；隔离 PostgreSQL 10 组（另含同意撤回、删除清理、旧修订与作用域），离线经验评分器 9 项。修复 PC 切换账号/服务或更新源记忆后旧草稿继续生效的缺口。 | 获授权的真实模型交叉会话验证和留出盲评；自动经验复用未接入正式对话。 |

跨端核验先用已知合成数据、同一隔离账号和同一候选提交记录正反两种流程。单独核对 PC 接活、服务端发布、原会话到屏、审批当前状态和并行任务未受影响。云端运行实际 Electron 的启动尝试因创建应用单实例系统套接字被拒绝；已连接的 Mac 不具备当前真机/模拟器验收能力。本轮发布范围为 release 源码，不部署，不读写生产数据或凭据。

综合 PC 渲染回归：Assistant、Connections、GoalsAndSchedules 和 PersonalData 共 441 项通过，另有 TypeScript 类型检查及 PC 界面构建通过；Portal 启动装配测试、Go app/API/config/APNs/MCP 通过。由 `38ffcf5` 可独立重现一项既有路由测试失败：模型指令已改写，旧断言仍匹配过时原句；本轮只对齐断言，仍保留对实际路由结果和仅可合并目标的检查，未改变生产路由。

Release 收尾：从独立检出重跑 Connections、GoalsAndSchedules、PersonalData，89 项通过。独立检出按项目脚本构建 DSH 后，冷重连、iOS 推送、仓库权限、经验作用域四组隔离 PostgreSQL 集成全部通过。系统推送到屏、真机、真实 GitHub 授权和真实模型仍标为未验。

### D04｜PC 启停与并行改动

- 基线 `fb92128`：PC 展示 v2，另一端更新到 v3 后，普通启用/停用会先读 v3 并用它提交，覆盖了用户尚未看见的新版本。列表停用和原聊天直达详情启用两条参数用例均在基线复现。
- 候选：提交用户看到的版本，已有的服务端校验拒绝过期版本；只刷新计划，不重试写入。以 [OpenClaw 的版本对照写入](https://docs.openclaw.ai/gateway/configuration/config-rpc) 作实现参考。编辑和有当前运行处置的入口未变更。
- 22 项 PC 界面测试、TypeScript 检查、PC 界面构建，以及隔离 PostgreSQL 的既有启停版本冲突测试通过；原生 Electron 启动因隔离环境拒绝创建系统套接字，未完成实际 PC 登录操作。未部署。

### D05｜PC 保存计划草稿与并行改动

- 基线 `e3b1775`：在计划列表或从原聊天进入详情，打开 v2 编辑后另一端保存 v3。本端提交前重读 v3，导致仍装着 v2 内容的草稿以 v3 写入。两条 PC 组件用例均复现发出错误版本。
- 改为提交打开编辑器时的版本。服务端拒绝过期请求后，草稿留在当前表单可复制，不自动更新版本或重试；用户主动刷新后可重开并保存。未改当前运行处置入口。
- 24 项计划界面测试、TypeScript 检查和 PC 界面构建通过；参数回归覆盖列表和原聊天详情的草稿保留、主动刷新和按新版本保存。隔离 PostgreSQL 的 `TestPostgresScheduleDefinitionsPublishBusinessVersionsAndSyncProjection` 验证过期保存返回实际/预期版本，且定义与同步修订不变。实际原生 Electron 启动时系统套接字被隔离权限拒绝，未完成原生登录操作。未部署。

### D06｜PC 原聊天直达编辑的后台重读

- 基线 `5fb9f4f`：打开原聊天中的定时计划链接，输入未保存内容，后台重读同一计划时卸载表单；成功确认后编辑框恢复的是旧计划内容，而非草稿。组件回归在基线复现。
- 编辑器在同一计划重读时保留本地状态，但保持隐藏且不可操作；核验成功后恢复草稿，403 时卸载表单且不发写入。未改变计划保存的版本校验，也未放宽聊天链接的读取授权。
- 两条参数回归覆盖核验成功与撤权，计划界面共 26 项通过；TypeScript 检查及 PC 界面构建通过。隔离环境拒绝 Electron 创建系统套接字，原生 PC 登录未验；未部署。

### D07｜安全停用并处置当前运行

- 基线 `130f367`：PC 处置正在运行的计划前重新读最新版本；应用层在校验计划版本之前尝试取消任务，且发送的 `schedule.cancel_run` 不满足实际任务停止存储契约。真实 HTTP 候选首轮还发现通用错误过滤删掉了可供 UI 判断的冲突细节；改为只在计划写入端点明确允许经过校验的版本号或原请求运行 ID。
- PC「继续」提交所见计划版本，仅停未来运行；「取消」附所见运行 ID，在单个隔离事务检查计划及运行后，复用普通任务停止流程（先显示“正在停止”，不是“已取消”）。旧版本、运行变化或任务正被锁定时均无副作用；相同请求重放不增加停止记录。客户端冲突后读新状态，不重发写操作。
- 已用 Go 的真实 HTTP 路由、应用服务与隔离 PostgreSQL 回归两种停用方式、重复请求、过期计划、错误运行 ID 和并发任务行锁；已有任务暂停/继续与远程操作停止回归一并覆盖。29 项 PC 组件测试、TypeScript 检查与 PC 界面构建通过。隔离环境拒绝实际 Electron 启动所需的系统套接字，未完成实际 PC 登录验收；未部署。

### F01｜原生 PC 双 PDF 附件

- 实测基线 PC `22f4915`：两份 PDF 都显示已提取文字，消息最终显示两个附件；直接回复称附件列表为空，同聊天重问仍未读取。相同数据以纯文本输入可正确比较。原生测评当时未确认测试服务端 SHA。
- 本地 release 反例：`TestConversationRouteClassifiesBoundAttachmentsAsAvailableToTask` 在原代码返回无附件分类上下文；实际路由快照虽知道消息绑定了附件，分类请求却未传递事实，也接受没有阅读附件能力的普通直答。修复将存在和数量显式提供给分类器；此种直接回复交给现有模型输出修复路径，不绕过意图判断、权限或绑定边界。
- 两份校验夹具复用真实 DSH、原任务附件读取工具和隔离 PostgreSQL；验证第一份绑定时不可开始，第二份齐备才路由，并给替身模型提供两个正确页号的材料。前端 PDF 提取 12 项通过；隔离模型网关以同一中文提示调真实 DeepSeek Flash，确认选择新建附件任务而非直答。真实服务端部署与原生 + DeepSeek 的完整链路单列，不以分层测试替代。

关联：[功能补齐 TODO](../design/Morde_Muse功能差距_实施任务TODO.md) · [iOS 推送验收](../design/Morde_iOS系统推送部署与验收.md) · [GitHub 连接验收](../design/Morde_GitHub只读连接器_实施与验收.md)

## 2026-11-29 · D03 / D08：定时日期跟踪不采信错误页

- 基线：`release@87b13b6`。用 Chrome for Testing Headless Shell 133.0.6943.98、隔离本机 HTTPS 站点和真实 Host 浏览器控制器/CDP。保持浏览器沙箱开启，TLS 只信任合成站点的测试公钥。
- 旧版复现：404、503 正文仍包含有效日期与同一选择器，旧 Host 两次都返回了日期及指纹，不应形成证据。新 Host 在隔离执行上下文要求最终 HTTP 200；404 和 503（包含覆盖页面 JavaScript 状态读取的脚本）安全失败。真实浏览器还覆盖首次日期、相同日期、变更、同源重定向、重复选择器、故障恢复共 8 案。单元测试补 206 和状态不可用，原本的跨源拒绝和日期格式约束继续有效。
- 定向命令：`cd runtime/morde-runtime && go test ./runtimebrowser -count=1`；设置 `MORDE_TEST_CHROME_HEADLESS_SHELL` 后执行 `go test ./runtimebrowser -run '^TestISODateObservationWithRealHTTPSPage$' -count=1 -v`。浏览器状态读取依据 [Resource Timing responseStatus](https://w3c.github.io/resource-timing/#dom-performanceresourcetiming-responsestatus)，隔离执行使用 [Chrome DevTools Page.createIsolatedWorld](https://chromedevtools.github.io/devtools-protocol/tot/Page/#method-createIsolatedWorld)。
- 隔离 Portal/PG 测试从失败、恢复、去重、原会话送达、停用和撤权等边界补查已有链路，不等同于部署后运行整条 Host → Portal → 原生 PC 链路。因此只勾 D08 代码和隔离验收；D03 整链待验。未部署、未改数据库配置、未改 PC 界面。
- 隔离 PG 与 app 定向 8 组通过：观察完成与工具分发、原会话结果权限、文本/日期观察状态和去重、失败回告、HTTP 停用及撤权。Runtime 全包另有三组基线同样失败：WeChat/Xauthority 路径校验（`TestValidXAuthorityAcceptsGemOwned0664FileAndRejectsUnsafePath`）及两组 Workspace 同步超时（`TestLiveSyncConflictPausesOneWorkspaceAndResetResumesIt`、`TestLiveSyncAppliedReceiptRetriesAndSurvivesRestart`）。不计作全包通过；未改变上述模块。
