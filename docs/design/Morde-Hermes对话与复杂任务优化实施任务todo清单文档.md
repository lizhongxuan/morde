# Morde 对话与复杂任务优化实施 TODO

依据：[精简设计方案](Morde-Hermes对话与复杂任务能力优化方案-精简版.md)。本清单以当前代码和本次目标为准，不依赖其他 Harness 文档或清单状态。

## 边界与接口

- 保留 DSH 作为唯一 Agent Runtime，沿用模型网关、工具代理、Task、会话、权限与审批。按需参考 Hermes 源码；适合服务端的逻辑可翻译为 Go。
- 开发和验证优先使用本地源码、本机模型和隔离材料；本轮按用户明确授权，将本次代码提交到 `release` 并部署至指定测试服务器。不得传输用户文件、凭据或本地测试材料；不能在本地或授权测试环境执行的验收标记待验。
- 保留现有会话路由的结构化动作、消息、短计划和 Task 修订接口；用户看到的是自然语言。上下文、工具和交付优先通过现有接口适配，不预设新增公共 HTTP 接口。
- 网页研究的受限工具目录目前只作用于首轮修订；检查点会固定已使用的工具定义。需要增加能力时先重验用户目标和已有授权，优先复用现有修订与恢复机制；不得直接改写旧检查点或重复执行操作。

## 任务顺序

- [x] **T00（完成；本地模型对照待验）固定基线并复现**
  - 修改：本地测试材料和本清单的验证记录。固定当前 Morde 代码、相关 Hermes 参考文件及摘要、工具权限和预算，准备普通对话、追问、工具使用和复杂任务样例。
  - 验收：本地样例和代码基线可复跑；有可用本机模型时记录请求、实际回复、工具行为、完成情况及失败原因。Morde 与 Hermes 的模型和工具条件不一致时标明差异；没有可用模型时继续处理可独立复现的代码缺口，真实模型对照保持待验。
  - 基线证据：源码基线 `9e5e9d0e8`；`go test ./internal/app -run '^TestConversationRoute' -count=1` 与 worker 路由/上下文定向测试通过。本机未检出 Ollama，LM Studio 的 `127.0.0.1:1234` 未运行；其他本机模型尚未确认，真实模型对照待验。

- [x] **T01（代码实现及真实模型链路检查完成；实际客户端交互待 T06，依赖 T00）改善接话和任务承接**
  - 修改：`server/internal/app/conversation_route_decision.go`、`server/internal/app/model_gateway_route.go`、`server/internal/app/conversation_long_reply.go` 及对应测试。为普通回复、长答、结果复核明确统一的简洁表达要求，并优化任务启动短计划；不增加路由模型调用，保留现有意图、修订和停止校验。
  - 验收：普通问题直接回复，不额外创建 Task 或增加模型调用；长任务只在真实接管后显示已接下和有效计划。追问、范围修改、停止及独立任务归属正确；引用或否定“停止”不误取消。

- [x] **T02（现有上下文与记忆边界复核完成；跨端验收待 T06，依赖 T01）补齐上下文与记忆**
  - 修改：会话路由上下文、`server/internal/worker/cloud_dsh_session_tree.go`、现有历史读取、个人数据与 DSH 压缩适配。为确有需要的回复提供当前会话历史、已授权偏好、任务状态及可回读的摘要；如增加路由偏好快照，同步绑定来源版本和检查点摘要。
  - 验收：长对话能找回之前的关键要求；摘要或原文不可用时不猜。记忆关闭、跨账号/项目、撤权和来源改变时不泄露旧内容；只保存用户明确要求记住的信息。

- [x] **T03（修复并通过服务端回归；实际客户端混合任务待 T06，依赖 T02）让工具选择符合实际任务**
  - 修改：`server/internal/worker/cloud_dsh_task_profile.go`、会话路由、`server/internal/app/cloud_dsh_tool_broker.go` 和 DSH 执行适配。复现混合任务被误选为纯网页研究的情况，按原请求、目标资源和现有授权选择工具；用户改要求时复用现有 Task 修订重新核对。
  - 验收：纯网页任务维持必要的受限工具；包含工作区或其他已授权能力的任务能使用对应工具。执行中发现遗漏能力时，服务端重新核对原目标及授权后在安全边界生效；权限不足时明确说明。旧检查点不被静默改写，已完成或结果未知的操作不重放。
  - 接口：先使用现有工具目录和修订机制。若复现证明运行中申请能力确需新接口，只接收必要的能力类别，由服务端绑定 Task、修订和授权并返回可用、待授权或不可用；同时覆盖撤权、重复请求和恢复。

- [x] **T04（续跑与交付决策修复并通过服务端回归；端到端待 T06，依赖 T03）持续执行并交付结果**
  - 修改：`server/internal/worker/cloud_dsh_harness_next_action.go`、`runtime/morde-cloud-runtime/src/plan-verification-handoff.mjs`、现有结果整理和原会话交付路径。根据实际工具结果、当前要求和验证缺口决定继续、等待或交付；在现有额度内保留验证和答复空间。
  - 验收：确定失败时可继续独立工作或使用已授权替代方式；未知操作先对账。原会话能看到实际进展和最终结果，旧修订迟到结果、撤权、重连和重启均不导致重复执行或错误交付。

- [x] **T05（现有 Skills 与子 Agent 机制审查完成；真实并行验收待 T06，依赖 T04）接通 Skills 和子 Agent**
  - 修改：`server/internal/app/cloud_dsh_skills.go`、`server/internal/worker/cloud_dsh_jobs.go`、DSH 子任务与结果回收。对照 Hermes 的按需加载和委派行为，复用现有 Skill 和 `dsh_delegate` / `dsh_job_*`。
  - 验收：主 Agent 并行协调两个互不冲突的子任务，读取并汇总实际结果；失败、截断和未知结果不冒充成功。子任务权限与预算不超出父任务，停止一个不误停其他任务；Skill 不扩大权限。

- [ ] **T06（本地 PC/iOS 回归已完成；消息读取修复已进入 release；测试机发布预检因 SSH/TLS 无响应中断，尚未部署；iOS 跨端与 Hermes 对照待验，依赖 T01–T05）实际客户端与对照验收**
  - 修改：本地隔离测试材料和本清单的验证记录。用 `make pc` 启动实际 `morde-pc`，连接回环服务和本机真实模型，验证普通对话、追问/纠正、工具失败、本地需求改动、缺陷修复和两个子 Agent 协作；另验证同账号 iOS 接续。
  - 验收：核心场景在同一候选上各运行三次，逐次记录自然度盲评、非必要追问、要求覆盖、真实完成情况、耗时和成本；核对产物及独立验证。C07/G13 本地素材可用时可作为样例；不能执行的项目如实记待验，整体验收保持待验，已完成的独立项照实记录。
  - 回归：运行 Runtime `npm test`；服务端运行 `make lint`、`make test race cover`、`make generate`，涉及 PostgreSQL 的改动另跑隔离数据库 `make it`；PC 和 iOS 分别运行对应测试。组件测试不替代真实客户端验收。

## 验证记录

实施时在这里登记候选版本、实际操作、结果和未覆盖项；未执行不标为通过。

- 现状复核：T02–T05 的主要执行机制已存在于当前代码中，不重复实现第二套。路由快照与 DSH 会话已处理授权历史、摘要和历史检索；DSH 任务按权限加载个人上下文并校验记忆版本。网页研究首轮工具限制与 Harness 逐修订能力投影已存在。任务续跑、验证缺口决策、持久化子 Agent 作业、分页回收结果也已有实现及服务端测试。下一步应补 T06 本地候选端到端验收；新增个人偏好进入路由提示前，需先有绑定撤权/版本校验的安全快照接口。

- T01：普通回复、长答、结果复核与旧路由适配共用简洁表达约束；任务启动短计划限定为自然的一步说明，不声称结果已完成或验证。扩大风格提示曾触发 4K 路由上下文下的前置证据预算回归，已恢复为精简版本。Model Gateway 的 DeepSeek Flash 真实对话用例通过（41.920s），覆盖中文事实问答、长回答、多轮追问和历史归档输入。该结果验证链路可运行，不代表主观自然度或 Hermes 对照已通过。
- T02：复核确认路由请求已有当前会话历史/摘要，DSH 任务按授权读取个人上下文并在恢复时校验记忆版本；本轮没有新增未经版本与撤权绑定的个人偏好快照。现有 app、worker 全量测试通过。PC、iOS 跨端接续、跨账号隔离等客户端验收仍待 T06。
- T03：修复 Task 后续修订沿用旧检查点时无法使用新授权工具的问题。首次修订继续固定检查点工具集；后续修订重新按当前 Broker 授权目录验证历史工具定义，并让 Runtime 接收新修订的当前目录。历史工具被撤权、定义变化或当前目录缺少时仍 fail-closed；不改写旧检查点。新增混合任务修订回归与检查点兼容回归均通过。真实工作区工具调用待 T06。
- T04：外部等待只检查未完成要求，等待时返回真实阻塞要求 ID 和观察条件；有独立可做要求时继续执行。续跑预算判断改为使用当前任务已结算的模型 token 累计值，未知用量或额度耗尽时不继续；计数覆盖本次 run 内根会话及子会话的成功模型响应，网关仍对每次调用做权威预算准入。相关 app/worker 回归通过。实际重启恢复和原会话交付待 T06。
- T05：审查确认 Skills 加载仍受 Task 的授权工具目录约束；子 Agent/持久任务有父任务边界、持久状态及结果回收。未重复实现已有能力。服务端 `make test` / `make race` / `make cover` 全量通过，真实 PC 上两个子 Agent 并行协作与产物核验待 T06。
- 服务端验证：`cd server && make lint` 通过（0 issues）；`make test` 全量通过（app 37.358s、worker 88.439s）；`make race` 全量通过（app 71.368s、worker 100.695s）；`make cover` 通过（全仓 45.3%、app 71.5%、worker 75.1%）；`make build`、`make generate` 通过，SQLC 生成未产生额外差异。
- Runtime 验证：`cd runtime/morde-cloud-runtime && npm test` 通过（360 项，0 失败）。
- PC 本地回归：`cd clients/desktop/harness/desktop && npm test` 通过（319 项，0 失败；包含 PC 核心与代理配置测试）。另行聚焦运行 `morde-core` / HTTP trace 28 项及会话续期恢复 6 项，均通过。用例采用 mock，不代表真实 Portal/代理网络已连通。
- iOS 本地 UI 回归：使用隔离的 iPhone 17e / iOS 27.2 模拟器运行 Morde scheme 的 4 项 `IOS03SimulatorAcceptanceUITests`，全部通过（追问进入活动任务、重复开始提示、失败路由原位重试、主 Agent 与子 Agent 活动区分）。这些用例只使用本地合成夹具，不是实际账号登录或跨端接续验收。
- 部署验证：`release` 候选 `b1c0825d703c999c0b8ecfdff5e35e0f831c1355` 部署成功，Portal active，`/healthz=ok`、`/readyz=200`，数据库迁移从 307 到 313。服务器原 DSH 镜像的 `src/SOUL.md` 与 `src/engine.mjs` 含仓库外差异，部署校验因此先 fail-closed；按发布源码构建新镜像 `localhost:5000/morde-cloud-runtime@sha256:0333402b7c10d2468baa189b218fa4d9d719da7c26cba237ab1b6651bcc00046`，在宿主 Docker 与专用 DSH Engine 均通过 Runtime smoke，并保留 root-only 环境文件回滚副本。直接在专用 DSH Engine 构建因无 bridge 网络而失败；改用宿主 Docker 构建后通过本机 `localhost:5000` 注册表导入，未改 DSH 网络隔离。P0 部署门禁 10 项中 5 项通过、0 项失败、5 项按环境记 exception：T01/T26/T36 缺隔离测试库，T10 缺真实 PC 与模型，T43 缺真实 PC/DSH/隔离环境。
- PC 客户端现状：以 `make pc` 重建并重启实际 `morde-pc` 后，客户端仍显示会话无法续期；本次点击“重试连接”后状态未变。未退出登录、未发送对话消息。
- PC 网络诊断：`morde-main.ts` 使用 Electron `net.fetch`，其官方文档说明该 Chromium 网络栈会自动管理系统代理（[Electron net](https://www.electronjs.org/docs/latest/api/net/)）；`morde-core.ts` 的续期请求为 `POST /api/auth/client-web-session`。macOS HTTP/HTTPS/SOCKS 系统代理均指向 `127.0.0.1:7897`，代理例外不含 Portal；本机 Clash Verge/Mihomo 正在该端口监听。直连 Portal `/api/capabilities` 返回 HTTP 200；经该代理则 `CONNECT` 返回 200，但 TLS ClientHello 后连接关闭，curl 报 `SSL_ERROR_SYSCALL`、HTTP 000。Portal 最近 10 分钟的服务日志只记录到本次能力探测，没有 PC 的 `client-web-session` 请求。Chromium 将 `net_error -100` 定义为 `ERR_CONNECTION_CLOSED`（TCP FIN），这本身不等同于 TLS 错误（[Chromium 网络错误码](https://chromium.googlesource.com/chromium/src/+/main/net/base/net_error_list.h)）。因此当前直接故障在系统代理转发路径；具体上游规则/节点尚未确认。服务端尚未返回续期结果，账号凭据有效性仍未验证。没有更改系统代理、绕过代理或忽略证书校验；真实 PC 端到端验收待网络路径恢复后继续。
- 未覆盖项：iOS 实际账号登录及与 PC 同账号接续尚未验收；PostgreSQL 全量集成套件未运行（此前未配置 `CH_TEST_DATABASE_URL`，本轮只跑两项定向回归）；本地 Hermes 同条件对照未运行；PC 普通对话、跨端接续、工具失败反馈、三次稳定性和真实双子 Agent 协作均未验收。不得将这些项目标为通过。

- 2026-12-05 对“消息已受理但没有回复 / 当前状态不允许此操作”的后续修复：实际 PC 请求已到达 Portal，`GET /api/conversations/:id/messages` 返回 409。只读数据库核对发现一条旧 `task_start_plan` 助手消息缺少受保护输出记录。`release@57a8acdb` 在同一写事务中保护并保存新计划；缺记录时只返回安全的暂不可用提示，不回显旧版未保护正文。另修复 `model_budget_below_stage_minimum` 被终止处理的问题，让 DSH 可压缩上下文后重新申请预算，不提高预算上限。
  - 本地：Worker 定向测试通过；消息保护单测通过；首次新增的消息读取集成测试因夹具漏填流状态而违反数据库约束，已修正夹具；使用仅绑定 `127.0.0.1` 的临时 PostgreSQL 16 数据库运行 `TestListMessagesDoesNotFailWhenProtectedAssistantOutputIsMissing` 与 `TestTaskStartPlanAppearsOnlyAtInitialDurableTaskStart`，2/2 通过。Runtime 定向测试 4/4 通过；完整 Runtime 测试 360 通过、0 失败、1 跳过。
  - 测试服务器：Runtime 候选镜像在专用 DSH Engine 通过源码一致性核验；缓存预热后的 P0 smoke 为 5 通过、0 失败、5 环境例外；Linux Portal 候选构建、二进制校验及只读迁移检查通过（迁移 `313/313`）。
  - 再次复现：`make pc` 构建通过；实际 PC 右侧任务栏显示 DeepSeek Harness 查询“未能确认结果”，工作项“任务恢复”显示“模型服务未返回可确认的结果”，并持续显示“连接中断，正在重连…”。截图中的请求在服务端日志对应 `GET /api/conversations/:id/messages`、HTTP 409。服务端源码虽在 `57a8acdb`，运行中的 Portal 尚未包含该修复，因此用户当前会话仍会失败。
  - 部署前置核查：Portal 当前为 `active/ready=200`，但 `/etc/cloudhost/cloudhost.env` 缺少 Compose、备份和 Portal 配置要求的 `CH_POSTGRES_WAL_ARCHIVE_DIR`、`CH_WORKSPACE_SYNC_CURRENT_FILES_DIR`、`CH_WORKSPACE_SYNC_DATA_ROOT_DIR` 及 Workspace sync 的节点/中继镜像、地址、token、状态目录等配置；`portal.yaml` 当前将 `workspace_sync_node.enabled` 设为 `true`。因此无法按当前配置安全启动候选或生成受支持的 v4 备份包。根盘约有 20 GiB 可用空间；`/var/backups/morde` 与系统目录同属 `/dev/vda3`，`/srv/morde-acceptance` 是文件支撑的 `/dev/loop0`。仓库允许在本机创建离线备份包，同盘会失去整盘故障保护，但不是 `remote-release.sh` 的单独拒绝条件。
  - 最新发布预检：`release@43b83552` 已通过 `remote-release.sh pull` 同步到测试机；`remote-release.sh build --no-fetch --jobs 2` 只读核对到运行二进制哈希和迁移状态 `313/313`，随后仍因环境 pin 的 Cloud DSH 镜像源码不匹配而 fail-closed（`Runtime image src does not match candidate source`）。没有构建或替换二进制，没有执行迁移或重启服务。
  - 后续只读核验：在专用 DSH Engine 中逐文件比对所有缓存镜像的 Runtime `src`、入口、package 清单及锁文件；发现 `sha256:af8d346c9d59ba91fe448d3efa45de53f87c391528bcc5afc4301d49f9ca3d9f` 与 release Runtime 源码匹配，当前环境仍指向不匹配的 `sha256:0333402b7c10d2468baa189b218fa4d9d719da7c26cba237ab1b6651bcc00046`。测试机环境文件还缺少 10 个 `CH_WORKSPACE_SYNC_*` / `CH_POSTGRES_WAL_ARCHIVE_DIR` 必需参数；现有挂载和目录只证明存储路径存在，不能替代 Relay 镜像、token、地址及状态目录配置。没有改环境文件或重启服务。
  - 当前请求复核：用户截图的 request/trace 对应 Portal 日志仍是 `GET /api/conversations/:id/messages` HTTP 409。只读 `systemctl` 显示 Portal 进程自 2026-12-04 19:57 CST 起未重启；源码工作区已在 `release@ecc6c983`（包含 `57a8acdb` 修复），但运行进程仍是旧二进制，因此用户端实际 bug 尚未修好。
  - 未部署：未替换二进制、未执行迁移或重启，也未绕过备份门禁；T06 的真实 PC 复验仍待补齐受支持的 Portal/Workspace sync 环境配置、让 DSH 镜像与候选 Runtime 源码一致、创建并验证本地离线备份包，再完成部署后复验。不能把“release 已有修复”表述为“用户端已修复”。
  - 2026-12-05 最新截图复核：request ID `2b515666-3735-4205-b015-27cf8a4de20e` / trace ID `f00981e26ab18e2d2bef709d5da30154` 对应的仍是消息列表 `GET /api/conversations/:id/messages` HTTP 409；没有重放用户的 GitHub 周报任务。
  - 2026-12-05 发布预检：测试机 `/opt/morde-src` 已是 `release@38196a84`。把 `/etc/cloudhost/cloudhost.env` 中的 `CH_CLOUD_DSH_IMAGE` 调整为与候选 Runtime 源码一致的镜像摘要，兼容性检查通过；旧环境文件保存在服务器 root-only 备份目录。只读候选预检读到迁移 `313/313` 并进入 P0 smoke，但随后服务器 SSH banner 和 Portal TLS 握手均超时，远程命令以连接超时结束。`build --dry-run` 不含服务重启步骤；连接中断后无法确认远端 smoke 是否自行结束或当前服务状态，故未运行部署命令，也未宣称已修复。
  - 备份前置复核：活动配置明确 `workspace_sync_node.enabled=false`，保留关闭状态，不配置中继。PostgreSQL 当前 `archive_mode=off` 且 WAL 归档目录缺失；已有文件是逻辑 dump 和旧部署归档，没有可验证的离线备份清单。Docker v4 备份还检测到两个 Caddy 命名卷仍挂在运行中的 Caddy 容器上；当前没有停止服务、删除容器或创建备份包。线上端点 TCP 可连接但 SSH 无 banner、HTTPS TLS 握手超时，待服务器恢复响应后再继续安全备份与部署。
- 2026-12-05 并发输入补充：Portal 的 POST 消息接收路径无全局串行锁；同一会话只在短事务内按序分配消息号，已受理消息写入 PostgreSQL 持久队列。不同用户有独立的变更序号锁。发现项目收消息曾对整个项目/成员/用户行取排他锁，现改用共享授权锁：仍阻止并发撤权，同时允许同项目不同成员/会话一起进入接收流程。新增 16 用户、每会话 4 条消息、64 条并发输入的 PostgreSQL 回归，检查全部收据、消息和连续序号；另验证不同项目会话能同时持有授权锁。隔离 PostgreSQL 上新增回归与“缺少旧助手保护输出仍可读消息”回归通过，64 输入与项目锁回归重复 5 次通过，新增 PostgreSQL 回归在 `-race` 下通过；同会话 4 个 Task 并行 worker E2E 通过。Portal 默认最多 16 个路由 worker、4 个 Task worker、数据库池 16 个连接；Task 执行槽满后消息/任务继续在持久队列排队，不能理解为无限并行执行或容量压测结论。远端仍未完成部署与实际 PC 复验，T06 保持未完成。
- 2026-12-05 本轮复验：`make pc` 构建并启动源码客户端成功；隔离用户目录下实际窗口到达登录页，尚未接通对话服务。通过授权 DeepSeek 凭据运行 `cd server && go test -v ./internal/app -run '^TestDeepSeekFlashDialogueThroughMordeModelGateway$' -count=1`，用例结果通过（29.070s）：覆盖中文事实问答、3,566 输出 token 长答、格式遵循、多轮上下文、约 18.5k 输入 token 的长历史与追问、流式输出和工具结果续答。此结果确认模型网关能力，不等于主观自然度或真实客户端对话验收。Portal HTTPS 请求仍 SSL 握手超时，SSH 状态检查仍在 banner 阶段超时；不能部署或确认线上进程已更新，T06 继续未完成。

- 2026-12-06 对话延迟专项（本地完成，未部署）：澄清动作忽略格式合法但无实际作用的消息引用，避免重复模型调用；在现有任务长连接复用无正文的会话变更提示，补齐读取进行中收到通知时的追赶刷新。保留活动消息的定期读取作为断线与跨进程兜底。
  - 验证：本地 PostgreSQL 与模拟模型链路、实际 morde-pc 连续对话和断线禁发通过；延迟 2 秒的模拟回复在客户端可见，每条消息的数据库记录均只有一次模型调用。路由、通知隔离和竞态定向测试及 Go race 通过，PC 类型检查和构建通过。
  - 限制：未用真实模型或线上服务器复验；通知为进程内提示，多进程场景依赖现有兜底读取。全量前端用例及服务端 Worker 存在可在原始 HEAD 复现的失败，T06 不因此标为完成。
