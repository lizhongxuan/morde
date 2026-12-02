# TODO 00｜锁定全量回归基线

状态：**未开始**

**交付物**　一张可复跑的基线表。后续每一轮都能据此判定是否破坏已有能力，04、05、08 能分清修前复现和修后签收。

**开工条件**　无前轮依赖。对应[主方案第八、十二节](../Morde-自优化开发交付方案-v1.1-精简版.md)。

## 实施范围与入口

本轮更新本页基线表和本地验证记录。以实际 release 工作副本及 CI 配置为准。已有结果先查[首批执行记录](../../验证记录/Morde-Harness-首批两条交付流程执行记录.md)和[Harness 精简设计](../Morde-Harness-精简设计方案.md)。当前树缺少的总流程和首批实施 TODO 可分别用 `git show "279b684c0:docs/Morde 复刻 Muse 最终流程与开发设计.md"` 和 `git show "279b684c0:docs/design/Morde-Harness-首批两条交付流程实施TODO.md"` 查阅。

## 实施清单

- [ ] **00.1** 固定实际受测源码、依赖、环境和授权范围。工作树有未提交改动时，在隔离副本保存纳入测试的改动及摘要。开跑前给每项登记「既有必保」「修前预期失败」或「待签收目标」，写下预期结果和归属轮。
- [ ] **00.2** 按下表入口逐条登记实际检查，同组有多条时拆行，再运行适用的必保项。在接入隔离数据库、云电脑或 CI 的检查中核对用例确实执行。`server/Makefile` 的 `it` 目标会提示跳过未配置的集成环境，须读结果。缺环境、零用例和模拟运行分别登记。
- [ ] **00.3** 用 G13 固定修前提交 `2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab` 跑公开回放，原有用例通过，目标业务断言出现 `got "", want "[]"`，baseline 脚本应成功退出。[冻结清单](../../验证记录/fixtures/harness-first-two/FREEZE.md) §3 的“已修复提交”与[操作单](../../验证记录/fixtures/harness-first-two/G13-setup.md)及[回放脚本](../../验证记录/fixtures/harness-first-two/G13-public-replay.sh)冲突，以实测断言为准。
- [ ] **00.4** 为 08 的连续十次验证先登记任务类别、纳入顺序与成功判据。一次真实交办计一个样本，任务内重试另记。盘点 C07、G13 的执行者可读范围，正式交办前由归属轮实测评审资料和留出样本的隔离。

| 基线范围 | 已核实的入口 | 实际命令、环境与版本 | 分类、预期与归属轮 | 实际结果与证据 |
|---|---|---|---|---|
| 服务端与数据库 | [server/Makefile](../../../server/Makefile) 的 `make -C server test` 和适用的 `make -C server it` | | | |
| DSH Runtime | [Runtime 脚本](../../../runtime/morde-cloud-runtime/package.json)，在该包运行 `npm test` | | | |
| PC 与原生 iOS | 在 [PC 包](../../../clients/desktop/harness/desktop/package.json)运行 `npm test`，根目录 `make pc` 后实际操作。原生 iOS 用 [Morde scheme](../../../clients/nanoMuse/android/src/ios/Morde.xcodeproj/xcshareddata/xcschemes/Morde.xcscheme) 的测试目标和本轮登记设备 | | | |
| CI 与已有 Harness 测评 | 登记当前项目真实作业、受测提交及适用套件。[评测入口](../../../server/internal/evaluation/suite.go) | | | |
| 真实交付 | G13 修前回放在本轮，修后独立验证在 04，原会话差异及独立项目的待审 PR 在 05，C07 全链在 08 | | | |

## 验收与交接

- [ ] 必保项全部通过、修前失败命中预定业务断言，每个尚待签收的目标有归属轮。新失败或未执行的必保项列为阻塞。
- [ ] 另一位执行者按表可取得同一基线、命令和预期结果。历史证据有构建或环境差异时注明，目标首次签收后将适用检查加入后续回归。

本轮及必保回归通过后，把锁定的基线表与 G13 修前记录交给 [01 轮](TODO-01-模块01-工具调用证据.md)。回归与状态按[总索引的共用口径](Morde-实施TODO-总索引.md#round-checks)记录。

## 执行记录（实施时填写）

- 起点、受测候选与实际变更范围
- 环境、检查版本、命令或真实任务及证据位置
- 未覆盖项、结论与下一轮开工条件
