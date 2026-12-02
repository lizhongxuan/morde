# 冻结清单（FREEZE）— 首批两条交付流程 C07 + G13

冻结时间：2026-11-30（北京时间）。冻结后以下基线与样本一律不得改动；
任何改动必须先解冻（新版本 + 记录原因），否则验收结果无效。

## 1. 代码基线

| 项 | 值 |
|---|---|
| 分支 | `release` |
| 基线提交 | `a31e8a3c016e1f122b705b8d87a8335f4ef04d3e`（"Hide obsolete requirement confirmations during task revision"） |
| 设计基线 | `f5d2e93960a8a1ef8568c607101854b59404566e`（"Label result delivery while independent validation is still pending"，设计 §13 证据基线） |
| 基线构建 | `go build ./...` + `go vet ./internal/app/ ./internal/worker/ ./internal/store/postgres/` 在 `/opt/morde-src/server` 通过，结论 `BASELINE-BUILD-OK`（2026-11-30，日志 `/tmp/shoupi-baseline-build.log`，临时日志，结论以执行记录为准） |
| 线上版本（冻结时） | 服务器 `94da8ecd` / 数据库 `292`，健康正常 |

## 2. C07 样本（已冻结，sha256）

目录：`docs/验证记录/fixtures/harness-first-two/`

| 文件 | sha256 |
|---|---|
| `C07-agent-inputs.md`（17 行） | `7aa631e6b3fc34567ec013ca2ebbfa74690998774ba295c9465599294eb54b86` |
| `C07-designer-annotation.png` | `559340430a7d3f73b6e49eaf824c5a53603e40c81cc9661d4fab32e84291da95` |
| `C07-designer-annotation.svg` | `83583858d3ab16526be19648baec9210dc601cc208e971431ceaf82e54c6286f` |

内容要点（只作索引，不替代原文）：PM 叙述——筛选"需求"为空列表、"看起来像坏了"；
深夜追加 iOS 需求——加标题搜索、排序默认/标题、"清除筛选"只清分类、保留搜索+排序；
设计师标注——头像→项目→Todo 的空筛选页；纯预览变体="先只给设计评审，不要改代码"。

## 3. G13 样本（已冻结）

- 缺陷：spf13/pflag #413；修复前版本 v1.0.5；已修复提交 `2e9d26c8c37aae03e3f9d4e90b7116f5accb7cab`。
- 复现环境（执行记录原文）：源码独立解包、Go 1.24.11、无网络；公开测试在目标断言上失败（旧值为空）；
  去掉一条多余断言后现有测试通过；两条命令均用 `-vet=off` 测试；
  默认 Go 1.27.1 会命中上游已有的 `flag_test.go:1221` vet 警告，**不得计为缺陷红例**。
- 注意：Morde 仓库内 pflag 只出现在 `clients/nanoMuse/android/deps/rclone-mobile/go.sum`（v1.0.10，间接依赖），
  与 G13 复现无关。B01 必须按上面记录的修复前 SHA 独立取源码复现，不得用仓库内 pflag 替代，
  不得向任何外部推送/PR。

## 4. 正式端到端配置（已冻结）

- 运行形态：真实 morde-pc + 真实 Portal + 真实 PostgreSQL + 锁定版 DSH + 真实模型提供方。
- 锁定 DSH 镜像：`observability-20261127`（`CH_CLOUD_DSH_IMAGE`，`localhost:5000/morde-cloud-runtime@sha256:a63dce44…`）。
- 模型：唯一已验证连接 DeepSeek Flash（`p4x5pj84`，`deepseek-flash`）。
- 每个常规用例跑 3 轮，每轮用全新身份；结论只取 PASS / FAIL / BLOCKED / NOT_RUN 四档。
- 测试一律用隔离 PostgreSQL 16 scratch 库 `morde_smoke_test`；线上 `cloudhost` 库只读检查，绝不写入。
- 真实 PC（`make pc`）、真实 iOS、真实模型、通宵、独立评审员环节不在本次冻结内，
  见执行记录 V01–V03 待办清单，由用户本人执行。

## 5. 验收 Holdout（已冻结边界，不冻结内容本身）

- Holdout 内容（G13 修复后提交的测试断言、C07 期望终态判定）**不在仓库内**，
  只由独立评审员持有，**绝不进入 Agent 输入**（执行记录与验收文档 G04/G13 规则）。
- 本清单只冻结边界：Agent 侧可见的输入 = 上面 §2 的三个 C07 文件 + §3 的 G13 缺陷描述；
  其余一切判定依据以评审员手中的 Holdout 为准。
- 任何人把 Holdout 内容写入仓库、日志或 Agent 输入，即视为验收作废，需重新冻结。

## 6. 解冻规则

- 冻结物（基线提交、三个 C07 文件、G13 缺陷描述、端到端配置、Holdout 边界）一律不改；
  确需改动时：先在本文件追加一条"解冻记录"（改什么、为什么、谁批准），再改，
  并同步更新 TODO S00 与执行记录。
- 本次冻结后新增的 S01–S07、A01–A02、B01–B02、P01–P02 代码与迁移不在冻结范围内，
  按 TODO 逐项实施、逐项留验证记录。
