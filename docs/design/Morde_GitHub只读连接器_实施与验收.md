# Morde GitHub 仓库只读连接｜实施与验收

面向 PC 的「连接 → MCP 工具 → 连接 GitHub（只读）」新增固定的 GitHub Remote MCP 入口。用户输入 `owner/repository`，不填写服务地址或 PAT。保存后由 Morde 打开 GitHub 授权窗口；回到 Morde 启用连接，再在新聊天任务中选中该连接。公开链接仍可用普通网页读取；已授权仓库的任务可直接使用 `get_latest_release`，无需先搜索仓库。这里的 latest release 指公开或私有仓库发布过的 **GitHub Release**，不等于名为 release 的分支。

## 部署条件

GitHub Remote MCP 不提供动态客户端注册。[官方接入说明](https://github.com/github/github-mcp-server/blob/main/docs/host-integration.md)要求宿主预注册自己的 GitHub App 或 OAuth App。此产品入口按【独立 GitHub App】部署：安装到隔离仓库并选择仅需要的仓库，Repository permissions 使用 Contents: Read-only 与 Pull requests: Read-only（Metadata 读由 GitHub 提供），不开放任何写权限。现有 HTTPS Portal 回调必须预登记为 `https://<portal>/api/mcp/oauth/callback`。管理员配置，不让普通用户创建或粘贴 OAuth 客户端密钥。

```yaml
mcp:
  github_oauth_client_id: "${CH_GITHUB_MCP_OAUTH_CLIENT_ID}"
  github_oauth_client_secret: "${CH_GITHUB_MCP_OAUTH_CLIENT_SECRET}"
```

以上为环境变量引用示例，不含实际凭据。两项都缺省时，通用 MCP 连接不变；此入口会明确请联系 Morde 管理员配置 GitHub App，不启动未经配置的登录。只能把合法凭据配置到服务器，不进入 iOS/PC 包或仓库。正式启用前检查隔离 App 的权限、安装范围和组织策略。先应用新增迁移；回滚到不识别仓库约束的旧服务端前必须停用并删除此类连接，Down 迁移也会在仍有受限连接时拒绝执行。

## 授权边界与验收

1. GitHub 的资源和 OAuth 元数据通过既有 MCP OAuth 发现获取；部署凭据的授权、交换地址固定校验。初始化挑战未附范围时，仅在官方资源元数据明确支持 `repo` 的已注册 GitHub App 路径启用内部证据范围；GitHub App 的实际安装权限决定数据可读范围，浏览器授权地址不请求经典 OAuth `repo` 范围。
2. 发现目录与实际执行双层只允许 `get_latest_release`、`get_release_by_tag`、`list_releases`、`list_pull_requests`、`pull_request_read`。服务端检查确切 owner/repo，不允许把搜索或写入能力混入目录；每次任务授权和执行检查照旧。南向 MCP 工具错误原文不进入对话或检查点。
3. 用隔离账户授权 GitHub App、选仓库，真实 PC 新会话发「这个仓库最新 release 改了什么？列两条发现和来源」。对照上游原始 Release 与 PR 链接；另录无 Release、跨仓库、撤权/停用、旧步骤未执行、过期、限流。上游没有可验证结果时不得宣称成功。提供方授权、原生 PC 实测与真实模型均是独立验收，不以本地替身代替。

本次自动化覆盖方法包含 UI 客户端入口、DSH Broker 调用、OAuth 元数据/PKCE 假提供方和隔离数据库仓库范围。测试命令及发布状态以本轮总 TODO 的验证记录为准。
