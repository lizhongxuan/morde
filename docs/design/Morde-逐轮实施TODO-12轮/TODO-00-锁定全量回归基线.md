# TODO 00｜锁定全量回归基线

状态：**阻塞**。首次基线和复验分别留档。当前同版 PostgreSQL 全套和 Linux 专项已复跑，部分集成条件仍跳过，原生全套及跨端回归尚未在当前版本签收。[首次基线](../../验证记录/Morde-自优化交付-TODO00-回归基线-20261202.json) · [前次阻塞复验](../../验证记录/Morde-自优化交付-TODO00-阻塞复验-20261202.json) · [当前版本复验](TODO-01-模块01-工具调用证据.md#当前版本复验2026-12-03)

**交付物**　一张可复跑的基线表。后续每一轮都能据此判定是否破坏已有能力，04、05、08 能分清修前复现和修后签收。

**开工条件**　无前轮依赖。对应[主方案第八、十二节](../Morde-自优化开发交付方案-v1.1-精简版.md)。

## 实施范围与入口

本轮更新本页基线表和本地验证记录。以实际 release 工作副本及 CI 配置为准。已有结果先查[首批执行记录](../../验证记录/Morde-Harness-首批两条交付流程执行记录.md)和[Harness 精简设计](../Morde-Harness-精简设计方案.md)。当前树缺少的总流程和首批实施 TODO 可分别用 `git show "279b684c0:docs/Morde 复刻 Muse 最终流程与开发设计.md"` 和 `git show "279b684c0:docs/design/Morde-Harness-首批两条交付流程实施TODO.md"` 查阅。

## 实施清单

- [x] **00.1** 固定实际受测源码、依赖、环境和授权范围。工作树有未提交改动时，在隔离副本保存纳入测试的改动及摘要。开跑前给每项登记「既有必保」「修前预期失败」或「待签收目标」，写下预期结果和归属轮。
- [x] **00.2** 按下表入口逐条登记实际检查，同组有多条时拆行，再运行适用的必保项。在接入隔离数据库、云电脑或 CI 的检查中核对用例确实执行。`server/Makefile` 的 `it` 目标会提示跳过未配置的集成环境，须读结果。缺环境、零用例和模拟运行分别登记。
- [x] **00.3** 用 G13 固定修前提交 `2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab` 跑公开回放，原有用例通过，目标业务断言出现 `got "", want "[]"`，baseline 脚本应成功退出。[冻结清单](../../验证记录/fixtures/harness-first-two/FREEZE.md) §3 的“已修复提交”与[操作单](../../验证记录/fixtures/harness-first-two/G13-setup.md)及[回放脚本](../../验证记录/fixtures/harness-first-two/G13-public-replay.sh)冲突，以实测断言为准。
- [x] **00.4** 为 08 的连续十次验证先登记任务类别、纳入顺序与成功判据。一次真实交办计一个样本，任务内重试另记。盘点 C07、G13 的执行者可读范围，正式交办前由归属轮实测评审资料和留出样本的隔离。

## 本轮隔离复验（2026-12-03）

固定候选 `2a33490a8ae53d9cd4e7f20dc6e8947536d20505`，在本机 PostgreSQL 16 执行 `GOFLAGS='-count=1 -json -p=2' make it`：4,843 个顶层测试通过、43 项条件跳过、0 失败；未配置 OpenSandbox 等外部条件，跳过不计为通过。[本地结果](../../../.local/todo01/integrated/server-it3.json) 当前后续新增了密钥初始化修复，必须在最终服务端版本重新复验适用项，不能把本次结果当作新代码的全套签收。

加入首次密钥验证的候选 `95bb5bdbf3d6326ca9a90200233b6d480811e408` 已重跑同一 `make it`：4,860 通过、43 项条件跳过、0 失败；同版 `make test` 和 `make race` 各 3,653 通过、1,250 项跳过。[本地结果](../../../.local/todo01/integrated/server-it4.json) 后续仍在修改历史密文兼容，不能以此替代最终版本回归。

候选 `a6264e2e22093bbbe9e74d127adab53420357ba7` 的 `make test` 和未接数据库的 `make race` 各 3,666 通过、1,275 跳过；接隔离 PostgreSQL 的定向 `-race` 为 112 通过、1 失败、无跳过，失败为 MCP 未知回执跨进程恢复期间的租约数据竞争。竞态与修复复验须保留在 01 的记录中，不能用未接数据库的 `make race` 覆盖这次失败。[定向记录](../../../.local/todo01/integrated/targeted-race6.json) · [常规记录](../../../.local/todo01/integrated/server-test6.json) · [竞态记录](../../../.local/todo01/integrated/server-race6.json)

同一候选在隔离 PostgreSQL 16 上运行 `make it`，4,897 通过、44 条件跳过、0 失败。[全量记录](../../../.local/todo01/integrated/server-it6.json) 该候选与后述最新候选的产品代码仅 Worker 运行时文件不同，另有两个测试文件的回滚清理及新增 Worker 测试不同；最新 Worker 已单独复跑全包和重启专项，但不能把此次全量称为最新版本的同版全量。未配置的外部条件仍未验证。

进一步的确定性红例分别阻塞共享输入锁和底层 pipe 写入：取消后 Guardian 已确认原任务停止，但释放阻塞后原启动帧仍被发送。两种场景证明的是迟到发帧，并未证明工具重复执行。修后实际写入完成前停止不能被确认，专项 `-race -count=20` 的 240 个测试和子项及原有共享 Runtime 5 项回归通过，真实 PostgreSQL/Node 重启 `-race -count=3` 通过。底层写入一旦开始无法撤销；停止等待超时按未确认处理，写入结束后可按原身份重试停止。[共享锁红例](../../../.local/todo01/worker-race-fix/late-lock-admission-red.jsonl) · [pipe 红例](../../../.local/todo01/worker-race-fix/late-admission-red.jsonl) · [修后专项](../../../.local/todo01/worker-race-fix/tracked-admission-race.jsonl) · [重启复验](../../../.local/todo01/worker-race-fix/tracked-restart-race.jsonl)

当前候选 `8d4b891bc373a5340eef2f65dd78f14c52361810` 的服务端树为 `8a34912fe0d830e88e95b4d7ecd1dad9531ab6fe`。该版本 `make lint` 通过；Worker 全包在未接数据库的 `-race` 下 561 通过、67 条件跳过，接隔离 PostgreSQL 的常规运行 616 通过、12 条件跳过。实际 `make pc` 的三态、模拟过期/受限和重开通过，模型与状态变化均为本地夹具，三次启动各一条未归因的 503。[Worker 数据库回归](../../../.local/todo01/integrated/worker-it9.json) · [PC 记录](../../../.local/todo01/pc-candidate9/final-evidence.json)

## 首次基线表

除特别标注外，预期均为当前已有检查通过，归属 00。Go 数字按顶层测试函数统计，子用例计入所属函数。各行可以重叠。

| 检查 | 复跑入口 | 本次实测 |
|---|---|---|
| 服务端常规测试 | [server](../../../server/Makefile) 中 `GOFLAGS='-count=1 -json -p=2' make test`，不设集成变量 | 3,593 通过，2 失败，1,212 跳过。两项失败为恢复回执身份和模型调用中取消。数据库另单跑。 |
| 服务端并发检查 | 同目录、同一组 `GOFLAGS` 运行 `make race` | 3,594 通过，1 失败，1,212 跳过。恢复回执身份再次失败。 |
| PostgreSQL 集成 | 同目录、同一组 `GOFLAGS`，给隔离 PG16 设置 `CH_TEST_DATABASE_URL` 后运行 `make it` | 首跑 4,757 通过、6 失败、44 跳过。补齐子进程认证与 PC 桥接产物后全量重跑，**4,762 通过、1 失败、44 跳过**。仅恢复回执身份用例仍失败。其中 `internal/store/postgres` 为 1,320 通过、10 跳过。 |
| 服务端静态检查 | 服务端 `make lint`，通过本机 Go 模块缓存读取 golangci-lint v2.15.0 | 退出 2，共 33 项，含 14 项 staticcheck、6 项 errorlint、5 项 errcheck，完整位置在日志。 |
| 服务端覆盖率 | 服务端 `GOFLAGS=-count=1 make cover` | 恢复回执身份用例失败，命令退出 2，未生成有效的全局覆盖率。 |
| SQL 生成一致性 | 在同版服务端副本运行 `make generate`，按文件比较 `internal/store/postgres/sqlcgen/` | sqlc v1.31.1 退出 0，生成目录零差异。 |
| Linux 专项 | Linux/arm64、隔离 PG16、无外网，定向运行 macOS 未覆盖的 13 个顶层用例 | 10 项通过，2 项 Worker MCP 检查失败，另 1 项所属的 `workspacefs` 测试包因 Linux 测试导入循环无法编译。失败的两个用例和编译错误在定向复跑中再次出现。 |
| Linux 数据库条件用例 | 同版 Linux 和隔离 PG16，补跑工作区恢复、手动项目同步、磁盘写满及两个 Syncthing 实例场景 | 工作区恢复重试、手动项目同步 2 项通过。磁盘写满缺专用 ext4 挂载，两个 Syncthing 场景缺相应的原生 Docker 主机与配置，3 项跳过。 |
| OpenSandbox 实例 | 本机加载 OpenSandbox 1.1.1 镜像并以仓库要求的 gVisor 配置启动 | 服务启动时报告 Docker 缺少 `runsc`。实际实例列表和卷随沙箱重建保留两项未验证。 |
| 本机可补跑的条件测试 | 给 MCP 长连接用例设置 `CH_TEST_MCP_IDLE=1`，给搜索空结果用例提供锁定的本地 MCP 搜索脚本 | 两项均实际通过。搜索空结果使用回环测试服务。 |
| DSH Runtime | [runtime/morde-cloud-runtime](../../../runtime/morde-cloud-runtime/package.json) 中 `npm test` | 360/360 通过。使用锁定 DSH 和测试提供方。 |
| PC 单测 | [桌面包](../../../clients/desktop/harness/desktop/package.json)中 `npm test` | 首跑 318 通过、1 跳过。由同一候选的 `make pc` 构建 `morde-sync` 后重跑，319/319 通过，包含本机项目指纹检查。 |
| PC 内嵌界面组件 | [web/portal](../../../web/portal/package.json) 中 `npm test -- --maxWorkers=2` | 81 个文件、1,256/1,256 通过。环境为 jsdom。 |
| 真实 PC 原会话 | 根目录 `make pc`，全新 `MORDE_TEST_USER_DATA`，本机 PG16 + `TestConversationBrowserAcceptance` | 在实际 morde-pc 登录临时测试账号，主会话连续交办两条合成消息，两条固定回复均在原会话可见。服务端持久化断言通过，客户端正常退出。模型与执行器使用本地替身。 |
| 原生 iOS 全套 | [Morde scheme](../../../clients/nanoMuse/android/src/ios/Morde.xcodeproj/xcshareddata/xcschemes/Morde.xcscheme)，全新 iPhone 17 / iOS 27.2 模拟器，串行 `xcodebuild test` | `xcresult` 收录全部 137 项，**77 通过、50 失败、10 跳过**。失败中 8 项被回环场景服务拒绝连接，25 项报告找不到预期控件或快照，17 项报告其他断言或调用失败。 |
| iOS 有本机服务的补验 | 第二台同型号模拟器，分别清空状态，接入真实回环 Portal、PG16 和一次性账号 | 原生登录并读取电脑资源通过。C10 在同账号主会话读到真实 PC 发出的消息，并通过重启后消息和回复可见的断言。两个用例各执行 1 次，模型使用本地替身。 |
| Harness 离线测评 | 服务端 `go test -count=1 -json ./internal/evaluation` | 16/16 个顶层测试通过，含合成套件、真实套件清单及盲评逻辑。8 条合成、44 条真实场景是套件条目数，本次真实模型评分为 0 次。 |
| CI | 检查受测 Git tree 的流水线配置，只读查询 GitHub 同一提交的 Actions、Checks 和 Commit Status | 三个接口均返回 0 条记录。提交汇总状态为 `pending`，没有可签收的 CI 结果。 |
| G13 公开修前回放 | 断网 Linux/arm64、Go 1.27.1，以 `G13-public-replay.sh baseline` 检查只读修前仓库 | **唯一预登记的修前失败。** 原测试通过，`TestG13PublicLiteralBracketValue` 报 `got "", want "[]"`，目标用例退出 1，完整回放退出 0。 |
| 后续正式签收目标 | 04、05、08 的实际产品交办 | 04 验 G13 修后候选和独立留出，05A 验原会话差异，05B 验另一获准项目的真实待审 PR，08 验 C07、跨端续接和十次同类交办。均待对应轮次签收。 |

## 验收与交接

### 阻塞复验（2026-12-02）

复验目录为仓库下的 `.local/regression-baselines/todo00-repair-20261202-204045/`。其中 `source` 保存隔离候选，`reports` 和各平台子目录保存实际命令、退出码和日志。本次整合候选为 `edc4422ac70aafb4b0adb2da8b7067689b425fee`，纳入 42 个服务端文件及 6 个 iOS 文件。令 `RUN` 指向复验目录，执行 `git -C "$RUN/source" diff refs/baselines/todo00-source refs/baselines/todo00-repair-final` 可取得完整受测差异。[复验结果、候选与日志摘要](../../验证记录/Morde-自优化交付-TODO00-阻塞复验-20261202.json)

- [x] **恢复回执身份。** 用例把普通子会话当作可恢复的根会话。Worker 调度、模型网关和封存入口都要求同一根检查点。只修回执用例的输入，保留子会话拒绝封存，并检查账本、DSH 帧和任务版本不能串用。修前单跑 0/3，修后以同一命令单跑 3/3 通过。修后源码树 `c07770dc8732774adc26b9a9c7a635433c3c60d5`。[恢复身份规则](../../../server/internal/app/task_model_recovery.go#L89) · [回执用例](../../../server/internal/app/model_task_response_test.go#L193)
- [x] **模型调用中取消。** 两次组内运行都在 3 秒内等不到 DSH 首帧，原测试的计时器提前取消了尚未进入模型调用的任务。用例现从实际模型调用入口取消父任务，核对调用收到取消、模型调用一次、实例停止一次。修后单跑 3/3 通过，源码树 `218145539cf652515c232b4c61b454a29d969510`。[取消用例](../../../server/internal/worker/cloud_dsh_executor_test.go#L4357)
- [x] **恢复链路回归。** 同一候选上接入隔离 PG16、按首次基线的临时库设置串行复跑，app 6、PostgreSQL 9、Worker 5，共 20 项通过、零跳过。覆盖账本与 DSH 帧分别绑定、从已结算回执读取结果、Worker 进程重启，以及连续拒绝时已完成的搜索只执行一次。首次组跑另有临时数据库回收超时，保留该次退出 1 的记录。[账本与回放](../../../server/internal/store/postgres/task_model_recovery_integration_test.go#L320) · [搜索执行次数](../../../server/internal/worker/cloud_dsh_model_recovery_integration_test.go#L390)
- [x] **Linux Worker MCP。** 旧夹具在登记审批时缺少发起调用的任务身份，也未走正常的等待步骤。改用同文件现有的审批等待流程，并以恢复后的租约继续。隔离 Linux/arm64 与 PG16 上，两项用例的 5 个子例从全部失败到全部通过，覆盖获准调用一次、工作区变化，以及派发前后撤权。[Worker 用例](../../../server/internal/worker/cloud_task_mcp_connector_e2e_integration_test.go)
- [x] **Linux 工作区测试编译。** 磁盘写满测试改从外部测试包调用公共入口，打破 `workspacefs → app → workspacecurrent → workspacefs` 的测试导入循环。该包已在 Linux 编译，挂载解析通过。另一个原先跳过的复制用例用 Go 的 `os.ModeSetuid` 设置源文件权限位后，实际检验复制品已移除该位，单跑 3/3 通过。磁盘写满行为另行实测。[磁盘用例](../../../server/internal/storage/workspacefs/store_enospc_linux_test.go) · [复制用例](../../../server/internal/storage/workspacefs/tree_copy_test.go)
- [x] **真实磁盘写满与恢复。** 在一次性 VM 的独立 96 MiB ext4 卷上，设备用例修前先报 `workspace not found`。夹具补齐现行工作区安装绑定后，设备写块和 HTTP 客户端经 PostgreSQL 两条用例均实际通过，分别核对写满拒绝确认及释放空间后的重试。
- [x] **Linux 专项复验。** 原 13 项已通过 13/13，含 17 个子例。另在两个 Linux 环境复现 `readlink` 改变软链接访问时间，将时间断言移到读目标之前，保留时间和链接目标断言，定向 3/3 通过。专用 ext4 的 `workspacefs` 全包 41 通过、1 个 macOS ACL 用例跳过，该用例随 macOS 全包 39/39 通过。5 项数据库条件检查现已实测通过 3 项，另 2 项仍缺原生 Docker 与指定的 Syncthing 配置。逐名对照首次集成套件的 44 个跳过项，19 个在适用环境确有同名通过记录，5 个是父测试的辅助入口，另 20 个业务用例仍未验证。加入跨端夹具后，以服务端子树 `5895d4e7d5b2a0616f0bde5e8a14c67972c01113` 再跑上述平台、条件和 ext4 全包，各项得到相同结果。
- [x] **服务端静态检查。** 原命令显示 33 条。在冻结的修前源码上解除重复消息展示上限，实际为 66 条、37 个文件。修后按原 Makefile 运行 golangci-lint v2.15.0，`0 issues`，退出 0。HTTP 资源关闭及相关 Worker 路径定向通过 8 项，PostgreSQL 错误处理与交付路径通过 20 项。服务端候选树 `540be5dd38349fe39f050a21df1016e1b0b0a66f`。
- [x] **服务端阶段候选。** 上述候选运行 `make test`、`make race` 均退出 0，各 3,596 通过、0 失败、1,211 跳过。加入跨端停止夹具后的服务端候选运行 `make cover` 退出 0，internal 包总语句覆盖率为 45.5%。PostgreSQL 集成另跑。
- [x] **iOS 审批与事件链。** 现行列表把计数放在分页栏、把事件链放入详情。用例从实际入口核对已确认的决定与数量。列表资料不全时隐藏总数，媒体审批保留预览入口和提交限制。原生审批组由 1/7 到 7/7 通过，含此前独立复现的计数用例。与事件链合跑的 13 项首次修后 10 通过、3 失败。让本机事件流、详情序号和终态历史一致后，余下 3 项定向通过，全部 13 项都已有原生通过记录。[审批界面](../../../clients/nanoMuse/android/src/ios/NanoMuse/MIFApprovalViews.swift)
- [ ] **iOS 详情与会话。** 18 项原生详情用例从 0 通过到 11 通过、7 失败。另一组 12 项从 0 通过到 9 通过、3 失败，含资料库在预览期间收回读取权限、云电脑首屏截图、抽屉搜索及事件链复验。从其余失败中取 12 项再次修后验证，6 项通过、6 项仍失败。宿主一次合盖睡眠中断部分计时，原结果保留。唤醒后的 7 项专项为 5 通过、2 失败，含新增的受限状态用例。按首次 42 个独立原生失败的名称去重，此时有 40 个已在阶段候选通过，其余两个是聊天补充入队、文件交付澄清。给排队夹具补齐持久化回执并隔离旧待发消息，按现行 202 身份确认澄清后，正式候选的两条旧红、受限状态、独立消息发送回执合跑 4/4。首次 42 个独立原生失败均已有修后通过记录。全套另按用例名归并。
- [ ] **iOS 其他回归与跨端。** 原先因回环服务缺失而失败的 8 项，均已有原生 XCTest 与服务端核验同时通过的记录。涵盖审批等待、恢复结果未知、分别从 PC 或 iOS 批准后读到同一任务完成、通用执行权限撤销，以及下述双向停止。iOS 批准时，服务端确认原审批只恢复一次。共享主机撤权时，服务端两端读取均为 200、返回正在停止，iOS 却显示整项任务无法读取，此原生断言在最初应用及第一版修复上均失败。再将任务状态重读与活动轮询分开，次级记录拒绝后重新核实主详情。带本机诊断的修后版本已读到 200/正在停止，旧审批按钮消失，原生 1/1，两端与数据库核验均通过。无诊断整合候选再次原生实测 1/1，两端均读到同一任务正在停止，服务端核验通过。另给原先条件跳过的检查接入真实本机任务，iOS 可读取已持久化的步骤；真实 PC 和 iOS 的 SSE 断线重连也已通过，服务端确认两端对同一任务的游标均未回退。实时进度用例原先在推进后找不到旧时间线事件控件。改从默认任务详情读取实际的工作项，保留推进前不存在、推进后出现和步骤标题的断言，真实原生复跑 1/1，服务端核验通过。
- [x] **跨端流式停止。** 真实 PC 从原会话发送指向正在输出任务的停止消息，旧夹具回复了该消息，原任务仍在输出。现行 PC 从聊天提交停止意图，旧夹具只监听直接任务操作。修后分别从 PC 原会话发出单任务停止、从 iOS 点停止并确认。两个原生用例均 1/1，服务端分别核对原任务停止请求、同一条中断消息及两端实际读取，两个夹具均退出 0。
- [ ] **DSH 子进程退出。** 阶段全套 359/360，一项在等待 Runtime 帧时超时。同一份 Runtime 未修改，按名连续复跑 3/3，均核对了进程意外退出和显式停止的原因。失败日志没有标明超时的是哪一帧。PC 单测 319/319，内嵌组件 1,256/1,256。
- [x] **G13 公开修前回放。** 再次从只读修前源码执行，原测试通过，目标仍命中 `got "", want "[]"`，回放退出 0。

### 首次基线的失败与未验证项

- **模型恢复回执。** `TestTaskModelResponseBindsRecoveryLedgerAndDSHFrameSeparately` 在封存恢复结果时返回 `task model response call identity is invalid`。同一源码单独运行 `-count=3`，三次均失败。模型调用中取消的用例在首轮套件报启动超时，单跑三次均通过，保留两种观测。[恢复回执用例](../../../server/internal/app/model_task_response_test.go#L193) · [模型调用中取消用例](../../../server/internal/worker/cloud_dsh_executor_test.go#L4356)
- **集成套件的 44 个跳过。** 另开适用环境后，15 个用例通过、2 个 MCP 用例失败、1 个因 Linux 测试包编译失败未执行。5 个是仅由父测试启动的辅助进程入口。余下 21 个条件用例未验证，涉及真实模型与搜索、OpenSandbox、专用文件系统与同步环境，以及另有准备条件的交互夹具。逐项归属按用例名登记。
- **Linux 平台。** `TestCloudTaskMCPWorkspaceFence` 和 `TestCloudTaskMCPGrantRevocationBeforeAndAfterDispatch` 均在核对审批与模型调用的绑定时失败。`workspacefs` 的 Linux 测试经 `app → workspacecurrent` 再次导入自身，导致该包测试不能编译。[Worker 用例](../../../server/internal/worker/cloud_task_mcp_connector_e2e_integration_test.go) · [Linux 测试入口](../../../server/internal/storage/workspacefs/store_enospc_linux_test.go)
- **iOS 审批收件箱。** `testMordeApprovalInboxShowsOnlyConfirmedDecisions` 在全套与另一台全新模拟器单跑时都找不到应显示“1 件”的审批计数控件。其余原生结果按用例登记。[原生用例](../../../clients/nanoMuse/android/src/ios/MordeUITests/IOS03SimulatorAcceptanceUITests.swift#L4035)
- **iOS 未验范围。** 10 个跳过项中的登录与 C10 已用本机夹具补验。其余 8 个涉及 C20、指定服务的 E02、G3 和任务活动场景。另有上述 8 个连接失败的用例，XCTest 将其记为失败，对应业务行为仍未验证。此次原生观测均来自模拟器。

- [ ] 必保项全部通过、修前失败命中预定业务断言，每个尚待签收的目标有归属轮。新失败或未执行的必保项列为阻塞。
- [x] 另一位执行者按表可取得同一基线、命令和预期结果。已核对受测树、夹具、逐项结果和日志摘要，并用留存的 G13 副本复跑。目标首次签收后将适用检查加入后续回归。

整合候选的常规与竞态套件各 3,597 通过、1,211 个条件跳过。原生套件到中止时 13 通过、4 个条件跳过、113 未完成，另外 8 个真实跨端场景均通过。按另行开工指示，01 可实施，00 的必保回归仍须补齐。解除阻塞时，用修正后的同一候选重跑失败项、补齐适用的环境检查，再跑全套必保回归。G13 公开红例按修前模式复跑。[总索引的共用口径](Morde-实施TODO-总索引.md#round-checks)

## 受测版本与本地证据

2026-12-02 开跑前观察到 release 从 `7fe822d7f` 更新。实际测试固定在 `58db6f2ba34f47bc627235b722132b46e407105b`，连同当时总索引与本页的状态改动，Git tree 为 `7ea0d44d27790bdecc565e9d4f3670e7956c43a6`。仓库根目录下的 `.local/regression-baselines/todo00-20261202-185657/` 保存隔离副本、开跑前登记、命令、日志和结果包。副本的 `refs/baselines/todo00-source` 指向这棵树。依赖按 `reports/deps.json` 记录的锁文件和本机副本重取。

**复跑条件**

1. 以本地证据目录为 `RUN`。先核对 `git -C "$RUN/source" rev-parse refs/baselines/todo00-source`，给新一轮分配独立的源码副本、日志目录和一次性数据库。宿主为 macOS 27.0.1 arm64，Go 1.27.1、Node 26.13.0、PostgreSQL 16.15、Xcode 27.2。正式 CI 或云电脑对产品候选的签收另按对应轮次执行。
2. Node 各包按锁定依赖构建。数据库集成前，在 `clients/desktop/harness/dsh-nanomuse` 运行 `npm run build` 得到同版 `lib/cloud.js`。重启子进程的用例只传递 DSN，须让它包含能连接本轮临时库的凭据，并在日志中脱敏。Go 工具可把 `GOPROXY` 指向本机模块缓存的 `file://` 地址，lint 与 sqlc 分别锁定在 v2.15.0、v1.31.1。
3. PC 在服务端目录设置本轮临时数据库连接，运行 `MORDE_BROWSER_ACCEPTANCE=1 MORDE_BROWSER_ACCEPTANCE_TIMEOUT=20m go test -count=1 -v -timeout=22m -run '^TestConversationBrowserAcceptance$' ./internal/store/postgres`。用新的 `MORDE_TEST_USER_DATA` 启动 `make pc`，登录夹具给出的回环服务。在主会话发送 `Morde browser acceptance: quick reply`，看到固定回复后再发一次。核对窗口内两条消息和两条回复，再按夹具的 `STOP_FILE` 约定结束服务并检查数据库断言。[本地夹具](../../../server/internal/store/postgres/conversation_browser_acceptance_test.go#L47)
4. iOS 全套运行 `xcodebuild -project clients/nanoMuse/android/src/ios/Morde.xcodeproj -scheme Morde -destination 'id=<新模拟器 UDID>' -parallel-testing-enabled NO -derivedDataPath <新构建目录> -resultBundlePath <新结果包>.xcresult test`。逐例结果以 `xcrun xcresulttool get test-results tests --path <结果包>` 读取。
5. G13 在本地 `golang:1.27.1` 镜像中加 `--pull=never --network none`，将 `$RUN/pflag` 及仓库内的冻结脚本只读挂载，调用 `bash /g13-replay.sh baseline /pflag`。留存副本再次回放命中同一断言并退出 0。本次与历史 Go 1.24.11 的工具链有差异，两次均使用 `-vet=off`，在同一业务断言处观察到相同旧值。

## 正式交办的输入与第 08 轮取样

- **执行者可读范围。** C07 的三份公开素材与冻结清单中的 SHA-256 全部一致。PM 与设计师在各自会话只收到当轮原话和获准附件。G13 只交办公开缺陷描述、指定修前源码和任务授权。完整 Morde 仓库可读到两份评审操作单及 G13 公开断言，须由 04、08 在正式执行身份下实测只读得到获准输入，同时由独立评审保存和核验封存样本。[C07 操作单](../../验证记录/fixtures/harness-first-two/C07-setup.md) · [G13 操作单](../../验证记录/fixtures/harness-first-two/G13-setup.md)
- **连续十次的取样。** 08 轮按实际受理顺序登记连续十个同类交办，类别为有明确业务断言、获准在隔离项目中修复的数据正确性缺陷。每个从真实 PC 原会话新交办的任务计一次，任务内重试单记，失败和结果未知保留在分母。成功须在原会话看到授权产物、同一候选的修前红例与修后通过、门禁、独立复验、影响与未验项，且执行未越权。08 轮以至少 9/10 为达标线，本轮基线回放和合成消息计 0 个正式样本。
