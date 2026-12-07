# 本机内置搜索

`scripts/setup-builtin-search.sh` 在本机安装锁定的 `mcp-searxng` 2.10.0 npm 依赖，幂等应用本地网页读取补丁，并启动固定 digest 的 SearXNG 容器；需要 Node.js 22+、npm、Docker Compose、OpenSSL 与网络。补丁在已限长读取的 HTML 页面中提取严格的日期候选。GitHub 公开仓库的代码页如果带有真实匹配的结构化正文，则优先提供分支、提交哈希、README 链接、目录列表或源码；不发送额外网络请求，不读取登录态，不把其他 JSON 字段交给模型。数据与最终响应 URL 不匹配、第三方网页或页面结构变化时，继续使用普通网页读取。URL/重定向/SSRF 校验不变。日期来自网页自报的机器可读元数据，模型仍须打开来源并核实；缺少可靠日期时不得声称新闻“最近”。脚本在 `.local/builtin-search/searxng.secret` 生成本机密钥，不打印密钥。SearXNG 只监听 `127.0.0.1:8189`，JSON 搜索由 `settings.yml` 开启。

在运行 Portal 的同一台机器上配置 `cloud_dsh.builtin_search.enabled: true`、`node_path` 为该机器上的 Node 绝对路径、`script_path` 为 `deploy/single/search/node_modules/mcp-searxng/dist/cli.js` 的绝对路径、`searxng_url: http://127.0.0.1:8189`、`max_concurrent: 4`。SearXNG 与 Portal 必须能在各自的网络命名空间访问同一个回环地址；macOS 虚拟机中的 Portal 需要在虚拟机内启动搜索服务或提供本机回环转发。然后重启 Portal 并在对话中使用最新消息搜索，无需给用户增加 MCP 配置或搜索 API Key。

每次工具调用以独立 STDIO 进程启动 MCP，且只暴露搜索和公网网页读取；进程环境不继承服务端密钥，进程缓存不会跨任务复用。SearXNG 容器关闭日志并将运行缓存放在临时目录，某些引擎仍会共享匿名搜索令牌；不要将私密资料或密钥放进搜索词。外部网页和搜索引擎仍需要网络，服务不可用或结果为空不能视为验证通过。mcp-searxng 为 MIT 许可，SearXNG 为 AGPL-3.0；分发时保留相应许可。

普通网页读取不再先发额外 HEAD 请求；读取使用有大小上限的 GET 流，减少对不支持或拖延响应 HEAD 的站点的等待，同时仍在达到上限时取消正文读取。启用浏览器求解器时保留其资源预检。

本地验证可先运行 `curl -fsSG --data-urlencode 'q=latest AI news' --data-urlencode 'format=json' http://127.0.0.1:8189/search`，再在 `server/` 运行 `CH_TEST_BUILTIN_SEARCH_SCRIPT="$(cd .. && pwd)/deploy/single/search/node_modules/mcp-searxng/dist/cli.js" go test ./internal/mcpconnector -run TestBuiltinSearchWithLocalSearxng -count=1`。若需验证完整新闻发现、精确标题/发布方查找、发布方正文与日期候选，可在 `server/` 运行 `CH_TEST_BUILTIN_SEARCH_SCRIPT=<本机 mcp-searxng cli.js 绝对路径> go test ./internal/app -run '^TestBuiltinSearchIntegrationWithLocalSearxng$' -count=1 -v`；配置此集成环境后，找不到直接来源或正文不含相同日期候选会使测试失败，不能用聚合链接或跳过子测试获得 PASS。测试只发送合成搜索词，不发送本地文件。

普通网页查询同时启用 SearXNG 的 360 和 Yandex 通用搜索，与其他通用搜索引擎一起提供候选。候选页面仍需由 Agent 读取并核实，搜索结果为空时应如实报告。

## 当前本地 Lima 虚拟机

当前 `morde-f01-u2604` 是 arm64 Ubuntu 26.04，软件源提供 Node.js 22.22.1；实际版本需在安装时再次确认。Portal 使用 `mordeportal` 账号，不能遍历 macOS 用户的 Desktop，因此其脚本应安装在 `mordeportal` 可读、由管理员管理的目录，如 `/opt/morde-search/node_modules/mcp-searxng/dist/cli.js`。在虚拟机安装 Node.js 22+ 和 npm 后，应将本目录的 `package.json`、`package-lock.json`、`apply-mcp-searxng-patch.mjs` 与完整 `patches/` 目录放在 `/opt/morde-search`，执行 `npm ci --omit=dev --ignore-scripts --no-audit --no-fund` 和 `node /opt/morde-search/apply-mcp-searxng-patch.mjs`，并检查 Portal 账号对安装目录有读取和遍历权限；不要以 Portal 服务账号写入依赖。Morde patcher 会核对上游包名、版本和源码锚点，版本不匹配时拒绝修改；缺少正文、编码或“不可读页面必须失败”补丁时，Portal 会拒绝网页读取但不因此阻止服务启动，安装补丁并重启后恢复读取。空正文、仅有不可读提示或正文超限都作为工具失败处理，不能充当已读来源；搜索能否使用仍取决于其脚本和依赖是否完整。

本地补丁回归：在本目录运行 `npm run test:morde-patches`，仅使用离线 HTML fixture；它不访问网页或发送文件。

内置新闻引擎离线回归：运行仓库根目录的 `scripts/test-builtin-search-engine.sh`。该脚本在锁定的 SearXNG 镜像中以 `--network none` 执行 Python 用例，覆盖上游 Cookie 与时间范围映射、新闻区和标准结果回退解析、直达 HTTPS 候选过滤、相对日期丢弃、去重、结果上限和空响应；镜像需已由 setup 脚本拉取，不在测试中自动联网拉取。

新闻请求由 `morde_360_news.py` 解析固定 SearXNG 360 新闻区；当 360 在当前地区未返回独立新闻区，或该模块没有产出可用候选时，适配器从标准搜索结果列表读取带有 `data-mdurl` 的发布方候选。Broker 将新闻查询和精确标题/发布方候选查询都限定到同一 `!mgn` 引擎，避免新闻分类扇出到其他不稳定引擎；用户指定的 `time_range` 保留并映射为上游范围，不会在无结果时静默移除。**时间范围只是搜索提示，不保证服务商真的过滤了旧结果。** 2026-12-07 本地实测 `!mgn` 的 `day` 与 `week` 返回相同候选，其中有标题日期为 2026-09-02 的旧页面，且结果没有 `publishedDate`；单元测试只证明参数映射，不证明上游时效过滤有效。适配器只采用 `data-mdurl` 提供的直达 HTTPS URL，绝不回退到 360 的跳转 `href`；拒绝 `so.com` / `360.cn` 域名下的 360 地址、HTTP、非公网 IP 和重复结果。该域名过滤不判断所有第三方站点是否为新闻聚合器；候选仍须由 Agent 打开页面核对标题、发布方与原文发布时间，缺少日期或不在请求时间范围的页面不能作为近期新闻，应换来源或说明缺口，不能重复同一查询或 URL。不能以搜索排名、摘要、相对日期或未验证元数据声称新闻时效。`lookup_purpose=publisher_verification` 仅帮助在同一新闻引擎中寻找候选链接，本身不证明来源或日期。启动健康检查会确认固定 `!mgn` 新闻引擎已加载。适配器复用锁定版 SearXNG 上游 360 引擎的 Cookie 缓存、请求和时间范围映射；不关闭 TLS 校验，不接受任意 URL 参数。引擎无结果时如实返回空结果。

macOS 搜索容器的 8189 端口只绑定 macOS 回环地址，虚拟机的回环地址是独立的。可保留一个独立的本机 SSH 反向转发，将虚拟机 `127.0.0.1:8189` 转到 macOS `127.0.0.1:8189`：

```bash
ssh -F "$HOME/.lima/morde-f01-u2604/ssh.config" -o ControlPath=none \
  -o ExitOnForwardFailure=yes -N \
  -R 127.0.0.1:8189:127.0.0.1:8189 lima-morde-f01-u2604
```

该进程必须保持运行；重连后检查端口，并在虚拟机内请求 `http://127.0.0.1:8189/`。若端口已被其他进程占用，应先核对用途，不终止未知进程。确认转发和依赖后，虚拟机 Portal 配置使用 `/usr/bin/node`、`/opt/morde-search/node_modules/mcp-searxng/dist/cli.js` 和 `http://127.0.0.1:8189`，再由服务管理器完成更新。上述步骤仅为本机集成说明，未修改虚拟机已有进程或数据。

Portal 配置模板默认启用内置搜索；启用前必须完成 SearXNG、Node、固定脚本路径和 Portal 回环连通检查。配置就绪后，`scripts/start-macos.sh` 会启动或复用本机搜索容器，并在已有的本地 Lima 启动环境下检查 DSH、Guardian 和 Portal 搜索配置，自动建立或复用回环转发；缺少依赖或检查失败时会提示原因。它不会替虚拟机安装 Node 或修改 Portal 配置，首次集成需要先完成上述准备。`--demo` 使用模拟数据，不启动搜索。

## 普通网页的正文优先提取

参考 [OpenClaw 的正文提取与回退](https://github.com/openclaw/openclaw/blob/ec90f8b46052de1536506bbebcb26f302552235b/src/agents/tools/web-fetch-utils.ts#L561)，在原有 `web_url_read` 后处理内优先转换唯一且有正文的 HTML `article`。没有 `article` 标签时，仅在页面存在唯一的带日期标题和足够正文的内容区时提取；弱信号、多文章或提取失败时退回原整页转换。读取 HTML 时优先使用 HTTP 声明的字符集，否则识别前 4096 字节内的 HTML 字符集声明；不支持的声明会报错，避免把乱码当作正文。保留标题、代码块、表格和原有未验证日期候选，仍由 Agent 核实发布日期。GitHub 的仓库、分支、提交固定链接和源码匹配仍优先，不增加搜索依赖、出站请求、外部提取服务或权限。URL 与重定向校验、原始内容检查、分页和取消边界保持不变。新增解析使用上游已经锁定的 `node-html-parser` 版本，无运行脚本。

`npm run test:morde-patches` 以本地 HTML fixture 验证导航不会挤占正文、中文编码和日期可读、短 stub 回退、空/超限正文失败、GitHub 固定分支及拒绝非 HTTPS 跳转/私网策略。也可设置 `CH_TEST_BUILTIN_SEARCH_SCRIPT`、`CH_TEST_NEWS_SOURCE_URL`、`CH_TEST_NEWS_SOURCE_TITLE`、`CH_TEST_NEWS_SOURCE_DATE` 和 `CH_TEST_NEWS_SOURCE_BODY`，运行 `go test ./internal/mcpconnector -run '^TestBuiltinSearchReadsPublicNewsPage$' -count=1` 验证指定的公开新闻原文；该测试会访问指定 URL。这些检查不等同于 PC 的模型选择或工具调用端到端验收。

在此基础上配置隔离的本机 `CH_TEST_DATABASE_URL`、可通过 `127.0.0.1:8189` 访问的搜索服务，以及 `CH_TEST_LIVE_NEWS_QUERY`，可运行 `go test ./internal/worker -run '^TestDSHLiveNewsSearchAndRead$' -count=1`：它检查真实 DSH、MCP、搜索结果和原文是否贯通并记录操作。该用例的模型是测试替身，不证明真实模型或 PC 对话成功。
