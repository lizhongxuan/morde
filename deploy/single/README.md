# 基础版单机启动

项目模型调用必须配置 `models.project_rates`：每个 `model_id` 对应一个版本化费率，`model` 要与平台连接实际使用的上游模型一致，输入/输出费率单位为每百万 token 的货币微单位。费率变更时递增 `version`；空列表（默认）会拒绝项目模型调用，避免未计价调用绕过预算。配置字段见 `deploy/single/portal.yaml`。

> 唯一网络方案：runsc + 专用 Docker 网桥 + 宿主 nftables。固定 OSB 不发送 networkPolicy、不部署 egress sidecar。规则检查失败时 Portal 启动、readiness 和创建均失败。

目标环境为 Linux：Docker 已注册 runsc，安装 nftables、Python 3.11+（tomllib）、coreutils 和 util-linux（flock）。当前测试机只有一块系统盘，因此 Docker、PostgreSQL 和系统日志仍共享物理盘；Portal 在 Docker 数据根目录剩余空间低于 10 GiB 时拒绝新建 Host，但不提供每个 Workspace 硬配额或数据库独立保护。默认只对外开放 Caddy，Portal/数据库/OpenSandbox/Host 端口保持回环监听。F02 私有 Syncthing relay 使用独立 Compose profile，默认不启动；公网入口仅开放 TCP 22067，不开放 relay status 端口。账号节点使用普通 Docker bridge；启动前 nftables 先建立空的 relay 接口白名单，默认拒绝主机入站、跨网络转发和未授权的已建立流量。仅允许 Portal 访问账号节点 REST TCP 8384 的已建立响应；只有当前设备/Workspace 配置已应用并持久提交后，才放行该账号 bridge 到 relay 主机绑定 IPv4 的 TCP 22067 及同一账号接口的返回包；撤权在数据库更新前先关闭该账号接口。Relay 不接入账号 bridge。执行前先跑 `m0/02-gvisor.sh`，证明固定 AIO 的核心接口和浏览器可用。

F02 中继由 Morde 自行托管，转发 Syncthing 加密节点流量，不加入公共 relay pool。Compose 使用独立的 `CH_WORKSPACE_SYNC_RELAY_TOKEN` 限制只有持有共享 token 的节点能加入；生成 32 字节随机 token（例如 `openssl rand -hex 32`），只保存在 root 持有、权限 `0600` 的 `/etc/cloudhost/cloudhost.env`，不要提交到仓库。桌面端通过设备登记响应取得 relay 的公网静态 URI；服务端账号节点使用 `CH_WORKSPACE_SYNC_RELAY_BIND_ADDRESS` 对应的主机 IPv4 连接同一个 relay，避免依赖云公网 NAT 回环。`CH_WORKSPACE_SYNC_RELAY_PUBLIC_ADDRESS` 必须是静态公网 IPv4 字面量和 TCP 22067，不能用 DNS 主机名；`CH_WORKSPACE_SYNC_RELAY_BIND_ADDRESS` 必须是可从账号 Docker bridge 路由到的具体主机 IPv4，不能用 `0.0.0.0` 或回环地址。nftables 按该主机 bind IPv4 的原始目的地址和原始 TCP 端口精确允许账号节点访问 relay，其他新建连接默认拒绝。每次 `preload` / `apply` 都清空动态接口白名单；Portal 启动时重放数据库中的所有账号配置，单账号在配置已应用并提交 `applied_revision` 后才重新开放 relay。设备、安装、账号状态/角色、凭据变更和自然到期撤权都先在 owner execution-control 锁内关闭接口，再提交授权变化。主机防火墙和云安全组仅开放 relay 入站 TCP 22067。Relay 使用关闭 IP masquerading 的专用 bridge，不接入账号 bridge，也不提供节点 API 通道。Portal 配置模板默认启用 workspace-sync 能力；固定容量挂载、镜像摘要、relay 网络或授权屏障缺失时，服务启动或单账号接入会按现有校验拒绝继续。Compose 的 `workspace-sync` profile 仍仅用于手动管理的 relay 实例。Portal 使用的 bind address 与 Compose 实际发布地址必须一致；Supervisor 会逐项比对 Docker inspect 结果。

项目文件上传与 Host 直连 Agent Workspace 在部署配置中默认启用，并继续要求安装绑定的同步凭据、当前 Host/Workspace 授权和范围校验；同步冲突会保留受影响内容并提示。缺少依赖时会明确失败，不会静默回退。真实上传、冲突、恢复和撤权验收仍是生产发布检查项，不再作为用户账号的额外启用开关。

Syncthing 节点与 relay 镜像只在本机生成，不需要推送外部 registry。构建脚本固定并核对 Syncthing commit、Morde patch SHA-256 和 Go 1.27.1，检查配额 hook 源码与调用点，并只给节点镜像加 `f02-v1` hook 标记；Portal 拒绝缺少此标记的节点镜像。不要复用先前未包含该 hook 标记的本地镜像。创建 relay 状态目录时设为 `65532:65532` 所有、`0700` 权限；共享卷已挂载后，例如 `sudo install -d -o 65532 -g 65532 -m 0700 /srv/morde-workspace-sync/relay`。未挂载共享卷时不要在挂载点底层创建同名子目录。使用受控的 F02 Syncthing 源码 worktree 构建：

```sh
SYNCTHING_SOURCE_DIR="/path/to/local/syncthing-f02-worktree" IMAGE_PLATFORM=linux/amd64 images/workspace-sync/build.sh
```

构建脚本拒绝非本机 Docker endpoint、使用 `GOPROXY=off`，并输出两个镜像 tag 与内容 ID。将节点和 relay 内容 ID 分别填入 `CH_WORKSPACE_SYNC_NODE_IMAGE_ID`、`CH_WORKSPACE_SYNC_RELAY_IMAGE_ID`；将输出的 relay tag 填入 `CH_WORKSPACE_SYNC_RELAY_IMAGE`。再设置节点数据根目录和 relay 对外地址。Portal 默认配置启用 workspace-sync；启动前仍须完成 T04 的真实设备共享、relay 互通和撤权屏障验收。当前没有进行这些部署操作。

1. 在目标机本地准备 `/etc/cloudhost/cloudhost.env`（root 持有、0600），按 `.env.example` 填写真实值。PostgreSQL 密码与 DSN 一致；Portal 和 OpenSandbox 使用同一 API Key。默认 Portal 配置启用 Cloud DSH、内置搜索和 Workspace sync，因此还要设置 `CH_CLOUD_DSH_IMAGE` 为专用 Docker Engine 中已构建镜像的完整 RepoDigest，安装 DSH supervisor/Guardian 与搜索服务，并准备 `/etc/morde/dsh-supervisor.key`、`/etc/morde/dsh-guardian/attestation.pub`。`CH_DOCKER_DATA_DIR` 必须与 Docker Engine `/info` 返回的 `DockerRootDir` 相同，`CH_DOCKER_MIN_FREE_BYTES` 默认 10 GiB。低于此余量会阻止新建 Host；已运行 Host 和 PostgreSQL 仍可能继续占用空间。Workspace sync 使用一个独立、固定容量且非 thin-provisioned 的数据文件系统，挂载到 `CH_WORKSPACE_SYNC_DATA_ROOT_DIR`；块库、当前目录、节点状态和 relay 状态是该挂载下彼此分离的直接子目录。该共享卷必须在 Portal 启动前挂载；数据卷必须与系统、Docker、Site、PostgreSQL 分离。挂载根由 Portal 账户持有、权限 `0700`，未挂载时其底层目录不得预建数据子目录。安装脚本仅验证挂载和目录拓扑，无法证明底层虚拟盘不是超配 thin pool。
2. 若没有自有域名，可用目标机公网 IPv4 构造测试地址：`portal.<IPv4>.sslip.io` 和 `<IPv4>.nip.io`。分别设置为 `CH_PORTAL_DOMAIN` 与 `CH_HOST_SUFFIX`，`CH_CADDY_PORTAL_ADDRESS` 设为门户域名，`CH_CADDY_HOST_ADDRESS` 设为 `*.<IPv4>.nip.io`；设 `CH_SCHEME=https`、`CH_COOKIE_SECURE=true`。将两个 `CH_CADDY_*_TLS` 值分别设为多行 Caddy 配置 `tls {`、下一行缩进写 `on_demand`、最后一行 `}`。Caddy 按需申请每个具体主机名的证书，Portal 只授权门户自身和运行中的 Host/允许端口预览域名。公网入口须允许 TCP 80/443。动态 DNS 服务会公开目标 IP，适合临时验收；正式公网使用建议改成自有域名。临时域名不支持通配符证书。
3. 生成两份独立的 32 字节随机密钥到 `CH_DATA_KEY_FILE`、`CH_COOKIE_KEY_FILE`，权限 0600、属主为 Portal 专用用户。已有密钥保留，替换会使现有密文/Cookie 失效。
4. 在现有 `/etc/docker/daemon.json` 的 runsc runtime 中固定 `runtimeArgs` 为 `["--net-raw=false", "--allow-packet-socket-write=false"]`，保留其他 Docker 配置并 reload Docker。安装受保护的配置与网络检查脚本：

   ```sh
   sudo install -d -m 0755 /etc/cloudhost /etc/opensandbox /opt/cloudhost
   sudo install -o root -g root -m 0644 deploy/single/resolv.conf /etc/cloudhost/resolv.conf
   sudo install -o root -g root -m 0644 deploy/single/opensandbox.toml /etc/opensandbox/opensandbox.toml
   sudo install -o root -g root -m 0755 deploy/single/network-policy.sh /opt/cloudhost/network-policy.sh
   sudo /opt/cloudhost/network-policy.sh apply
   ```

   `apply` 只修改 `cloudhost` 专用表和网桥，不清空其他防火墙；固定子网 `172.30.0.0/24` 与现有网络冲突时失败。Sandbox 使用只读的公共 DNS 配置，避免 runsc 下 Docker 内嵌 DNS 的 NAT 路径；不开放宿主 DNS 或私网访问。安装后，systemd 会在 Docker 启动前 `preload` 规则，Docker 启动后再 `apply` 并核对真实网桥，最后启动 Portal。安装脚本用 `visudo` 生成 Portal 所需的窄 sudoers：仅允许列出两张 `cloudhost` nft 表，以及通过固定脚本、stdin 传入一个 64 位小写 owner SHA-256 的 relay enable/disable 命令；不允许直接写 nftables、执行 `apply` 或传入任意脚本参数。动态接口元素不参与静态规则 fingerprint，避免 gate 更新和 readiness 检查互相竞态。

   Task OpenSandbox 是独立的本地候选服务，不属于 Host 的 OpenSandbox 实例，也不会由标准安装器自动启动。若仅需在目标 Linux 安装候选配置与未启用的 systemd 单元，可从仓库运行 `sudo deploy/single/install-task-sandbox-service.sh`；该脚本只安装本地文件并执行 `systemctl daemon-reload`，不会启服务、创建网桥或改防火墙。单元显式按“在同一策略锁内创建并校验专用 bridge、preload Task 拒网规则 → 启动 task-sandbox Compose profile → 核对实际服务/网络/规则”排序，且 Docker 不会独立重启该容器。全局 nftables 启停或 reload 会先取得同一 Task 锁并持有到 Host 规则变更结束；仍有活动 Task 服务或网桥容器时拒绝清空或替换规则。**在真实 Linux 上完成 Docker DNS/直连 IP/IPv6/私网/metadata/Execd 控制路径抓包验证，并实现 Task Guardian 与停止/恢复围栏前，不要 enable/start 此单元或注册 Shell 工具。**
   5. 在仓库根目录安装 Go 1.27.1 和 Docker Buildx。先构建本地 OpenSandbox 补丁镜像：`IMAGE_PLATFORM=linux/arm64 images/opensandbox-server/build.sh`（AMD64 使用 `linux/amd64`）；它基于固定的 release 1.1.1 digest，发布 Host Runtime 的 TLS 端口 8090，并让 endpoint API 返回该端口的直连地址（44772 代理只支持 HTTP）。再运行 `images/host/build.sh`，默认构建 linux/amd64；ARM 主机使用 `IMAGE_PLATFORM=linux/arm64 images/host/build.sh`。Go 版本由 `runtime/morde-runtime/go.mod` 的 `toolchain` 固定，脚本会本机交叉编译 runtime，再由 Docker 组装镜像。构建会输出 digest；将 `deploy/single/templates/std-2c4g.yaml` 的 `image` 更新为 `<tag>@<digest>` 后再创建 Host，模板入口必须保持 `/usr/local/bin/morde-host-entrypoint`。Host 容器需要通过 `hosts.runtime_portal_url`（环境变量 `CH_HOST_RUNTIME_PORTAL_URL`）访问 Portal runtime ledger；留空时使用 `domains.portal`，该地址必须是 Host 容器可验证证书链的 HTTPS origin。仓库模板固定到当前本机 linux/arm64 镜像 digest；该镜像尚未推送到任何 registry。可先运行 `images/host/test-runtime-bootstrap.sh` 做本地引导烟雾测试（该测试关闭浏览器，只验运行凭证文件和 AIO 服务启动）；它不能替代目标 Linux 的 runsc/GUI 验收。镜像供同机 OpenSandbox 使用；对 `clients/desktop/harness/desktop`、`web/portal` 与 `web/workbench` 执行各自的依赖安装和构建。`web/portal` 的 `npm run build` 分别生成 PC 用户界面和 `/admin/assets/` 管理后台资源；桌面打包使用 `build:pc`，只带 PC 所需的界面资源。新 `morde-pc` 从本机安装包加载用户界面。迁移期间，环境变量 `CH_PORTAL_LEGACY_PC_ENABLED` 未设置时默认为 `true`，`deploy/single/.env.example` 显式设为 `true`；服务端据此继续为旧 PC 提供 `/`、SPA 深链和静态资源，旧 `/app/*` 手机 Web 始终返回 404。这个回退只为旧 PC 版本过渡保留，不作为普通用户 Web 的新交付。确认旧 PC 升级路径并达到实施清单 U17 准出条件后，才将该环境变量设为 `false`，验证普通用户页面返回 404，并保留 `/admin/`。此开关使用已有 systemd `EnvironmentFile`，旧二进制会忽略未识别的变量，二进制回滚不会因严格 YAML 字段校验失败。当前没有旧版安装包与升级路径证据时，不得提前关闭回退或部署 404 变更。PC 资源随安装包构建，不部署到服务端。先在仓库根目录 `mkdir -p .local/bin`，再在 `server/` 显式按目标机架构构建 Linux Portal：`GOOS=linux GOARCH=amd64 go build -o ../.local/bin/portal ./cmd/portal`（x86_64），或将 `GOARCH=arm64` 用于 aarch64。安装脚本会在写入 systemd 单元前验证 ELF 格式与目标 CPU，拒绝 macOS Mach-O 或架构不匹配的二进制。

   安装前要求 `web/portal/dist/admin/index.html` 和 `web/workbench/dist/index.html` 已生成；任一入口缺失时安装会失败。正式 PC 客户端在打包时构建并内嵌 `web/portal` 用户页面，复用唯一同步引擎 `runtime/morde-sync`；其签名、公证和下载发布不在本部署步骤内。

   迁移期间保持 `CH_PORTAL_LEGACY_PC_ENABLED=true`，服务端继续兼容旧版 PC 所依赖的普通用户页面；这些页面只作为过渡入口，不作为独立 Web 产品交付。只有确认旧 PC 升级路径可用并满足实施清单 U17 的全部准出条件后，才将该开关设为 `false`。下线后，新 `morde-pc` 从安装包内的 `web/portal` 资源加载用户界面，向账号服务请求业务 API、MCP，以及受限的 `/downloads/manifest.json` 和版本化 `/downloads/files/<安装包>`；普通用户 Portal 页面和 SPA 深链返回 404，`/app/*` 仍返回 404；管理后台页面和资源继续由 `/admin/*` 提供。Portal 用户界面修改后须重建 PC 安装包；自动化发布验证会检查 PC 静态资源打包、回环代理与服务端静态路由边界。

每个 Workspace 注册独立的 `workspace-<workspace_id>` Docker named volume，Host 只把已核验身份的卷挂载到 `/home/gem/workspace`；卷 registry 已就绪但卷缺失或标签不符时启动失败，不会创建空卷替代。旧 `workspace-root` 卷仅供唯一明确绑定它的旧 Host 使用；`runtime-data` 与 `host-apps` 旧卷均保留，等待 W22 迁移和回滚预检。新 Host 不再挂载独立 `host-apps` 卷，Apps catalog 使用容器临时目录 `/run/morde-runtime/apps`。`runtime-<host_id>` 卷仍挂载 `/var/lib/morde-runtime`，保存 Runtime cache 与本地日志证据；Runtime 操作账本的权威副本已迁至 Portal PostgreSQL。Host 入口以 `root:root`、`0700` 初始化 runtime 目录，以 `root:1000`、`3770`（setgid）初始化 Workspace 根；AIO UID/GID 1000 可读写，Runtime 原子提交的文件使用 `0660`。新 Workspace Host 的空 profile 默认桌面目录及 Chromium 下载目录指向 Workspace；已有非空 profile 目录、用户自定义路径和旧卷保持原样。删除 Host 或清理失败 Sandbox 时，确认 Sandbox 已清理后再回收 Host runtime 卷；Workspace named volume 独立于 Host 生命周期。OpenSandbox Docker 后端忽略 PVC `storage` 请求，因此 `20Gi` 只是请求值，不是硬配额，Docker named volumes 仍受宿主 Docker 数据盘容量限制。固定 linux/amd64 镜像、Linux 卷重建和硬容量限额尚未验收；不要据此开放依赖这些能力的正式功能。
Host 入口会在 Morde Runtime 进程意外退出后采用 1–30 秒有界退避重启；AIO 和桌面进程继续运行，Host 健康检查在 Runtime readiness 恢复前保持失败。该机制只恢复 Runtime 控制面进程，不会恢复尚未登记的 PTY / GUI 会话，也不会把未知操作结果标成成功。

6. 在仓库根目录切换到 root shell，指定现有专用服务账户并启动基础服务。执行前先把有硬容量上限的专用数据文件系统挂载到 `CH_WORKSPACE_SYNC_DATA_ROOT_DIR`，并让挂载根归服务账户所有、权限为 `0700`。该卷承载 `blocks/`、`current/`、`nodes/` 和 `relay/`；各目录不得另挂子卷。即使同步功能关闭，Portal 仍从同一卷读写块库和 Workspace 当前目录。`cloudhost.env` 遵循 systemd 的 EnvironmentFile 语法；不要用 Bash `source` 执行它，尤其是多行 Caddy 配置。下面的读取器只提取单行路径和本地服务地址，不读取或打印密码、API Key：

   ```sh
   set -e
   PORTAL_USER='填写已有的 Portal 服务账户名'
   REPO_ROOT=$(pwd -P)
   CH_WORKSPACE_SYNC_DATA_ROOT_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_WORKSPACE_SYNC_DATA_ROOT_DIR)
   CH_WORKSPACE_STORAGE_ROOT_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_WORKSPACE_STORAGE_ROOT_DIR)
   CH_WORKSPACE_SYNC_CURRENT_FILES_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_WORKSPACE_SYNC_CURRENT_FILES_DIR)
   CH_WORKSPACE_SYNC_NODE_STATE_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_WORKSPACE_SYNC_NODE_STATE_DIR)
   CH_WORKSPACE_SYNC_RELAY_STATE_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_WORKSPACE_SYNC_RELAY_STATE_DIR)
   CH_SITE_STORAGE_ROOT_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_SITE_STORAGE_ROOT_DIR)
   CH_DOCKER_HOST=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_DOCKER_HOST)
   CH_OSB_URL=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_OSB_URL)
   CH_OSB_CONFIG_FILE=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_OSB_CONFIG_FILE)
   export CH_DOCKER_HOST CH_OSB_URL CH_OSB_CONFIG_FILE
   mountpoint -q -- "$CH_WORKSPACE_SYNC_DATA_ROOT_DIR" || { printf 'Workspace shared data path must already be mounted: %s\n' "$CH_WORKSPACE_SYNC_DATA_ROOT_DIR" >&2; exit 1; }
   chown "$PORTAL_USER:$(id -gn "$PORTAL_USER")" "$CH_WORKSPACE_SYNC_DATA_ROOT_DIR"
   chmod 0700 "$CH_WORKSPACE_SYNC_DATA_ROOT_DIR"
   for dir in "$CH_WORKSPACE_STORAGE_ROOT_DIR" "$CH_WORKSPACE_SYNC_CURRENT_FILES_DIR" "$CH_WORKSPACE_SYNC_NODE_STATE_DIR" "$CH_SITE_STORAGE_ROOT_DIR"; do
     if [ ! -e "$dir" ] && [ ! -L "$dir" ]; then install -d -o "$PORTAL_USER" -g "$(id -gn "$PORTAL_USER")" -m 0700 "$dir"; fi
   done
   if [ ! -e "$CH_WORKSPACE_SYNC_RELAY_STATE_DIR" ] && [ ! -L "$CH_WORKSPACE_SYNC_RELAY_STATE_DIR" ]; then install -d -o 65532 -g 65532 -m 0700 "$CH_WORKSPACE_SYNC_RELAY_STATE_DIR"; fi
   docker compose --env-file /etc/cloudhost/cloudhost.env -f deploy/single/docker-compose.yml up -d
   /opt/cloudhost/network-policy.sh check
   portal_once() {
     systemd-run --wait --collect --pipe -p "User=$PORTAL_USER" \
       -p "WorkingDirectory=$REPO_ROOT" \
       -p EnvironmentFile=/etc/cloudhost/cloudhost.env \
       "$REPO_ROOT/.local/bin/portal" "$@" --config "$REPO_ROOT/deploy/single/portal.yaml"
   }
   portal_once migrate up
   portal_once workspace verify
   deploy/single/install-portal-service.sh "$PORTAL_USER"
   ```

   PostgreSQL 容器设置 2 GiB 内存上限，且不预留容器 swap；这是面向 8 GiB 主机的最低运行预算。发生 OOM 时应先检查数据库连接数、查询内存和主机可用内存，不要通过重启 Portal 掩盖数据库进程被杀的问题。

   空库首次启动会初始化超级管理员 `admin`，默认密码为 `admin`。初始密码可通过正常 Portal/PC 网络入口登录，不要求服务器 loopback；账号会获得受限改密会话，在改密前只能读取本人资料、修改密码或退出，不能访问其他 API，也不会触发默认云电脑初始化。请立即在 `/admin/change-password` 或 PC 的密码设置页修改默认密码；改密完成后再正常使用账号，后续重启不会恢复默认密码。普通用户在 `morde-client` 内注册，初始状态为待审核；管理员通过审核后才能登录。管理员凭据文件同步和 `portal user add` 入口均已移除。新目录只在不存在时创建并明确归属于 Portal 账户；现有目录不自动改属主或递归改数据。迁移由同一个账户执行。已有服务账户应是非 root、禁止 shell 登录的专用账户；不要另建第二套数据目录。安装脚本要求 Workspace / Site 根目录为该账户所有且权限 0700，两份 32 字节密钥为该账户所有且权限 0600，并检查该账户可访问 Docker 和只读 nftables 检查。Docker socket/组权限等同 root，须限制该账户的其他用途。仓库放在 `/opt` 或 `/srv` 等非 home 目录，确保服务账户可读取仓库、前端构建物和 Portal 二进制；服务启用后不要移动仓库。安装脚本不复制代码或创建账户。真实密码不要放命令行或日志。

   安装脚本注册三个 systemd 单元和一个 Docker 服务依赖：Docker 启动前 root 预装载 `cloudhost` nftables 规则，Docker 启动后 root 重新核对网桥并应用相同规则，Portal 以指定账户启动并在异常退出后重启。人工重启 Docker 会按“预装载 → Docker → 后置应用 → Portal”顺序重启；网络策略单元也会在 Docker 或预装载单元重启后重放，Portal 随策略重启并恢复全部账号授权快照。策略单元重载通过重启处理，避免只清空动态 allow-set 而漏掉 Portal 恢复。安装脚本会为受支持的发行版 nftables unit 安装生命周期 drop-in：stop 前停止 Portal/托管节点并清空 relay allow-set，保留默认拒绝规则；reload 前停服务，并将基础配置和 Morde policy 一次提交，成功后才排队恢复 Portal。若生命周期动作失败，节点恢复不会排队，当前 Morde 规则保留。安装时会先停止 Portal，再装载或重载 nftables 策略，最后重启 Portal；门户会短暂不可用。安装脚本在 Docker 已运行时重装策略并重启 Portal 以重放授权，不为此主动重启 Docker。`systemctl daemon-reload` 只更新单元定义，不清空已装载的 nftables 表。若预装载失败，Docker 不启动，也不会自动恢复旧 Host。数据库或 OpenSandbox 尚未就绪时 Portal 会重试启动；网络策略检查失败则拒绝服务。安装前先停止旧的手工 `portal serve` 进程，避免端口冲突；如果已有非本脚本管理的同名 systemd 单元或 Docker drop-in，脚本会拒绝覆盖，需先核对旧配置再迁移。使用 `systemctl status morde-portal.service` 和 `curl -fsS http://127.0.0.1:7080/readyz` 检查状态；配置或二进制更新后先运行迁移，再执行 `sudo systemctl restart morde-portal.service`。备份 / 恢复前使用 `sudo systemctl stop morde-portal.service` 并保持停止，结束后再启动。

   预装载无需 Docker 运行，按固定 `chbr0` 网桥名提前安装规则；目标 Linux 仍须做实际重启与阻断私网出站的验收，并确认其他防火墙管理器没有在 Docker 启动后清空 `cloudhost` 专用表。预装载失败会阻止整个 Docker 服务启动，连同该机的 PostgreSQL/OpenSandbox 容器也会受影响；先检查 `systemctl status morde-network-preload.service` 和日志，再修复根因。若既有 Docker `cloudhost` 网络被管理员改为其他网桥，预装载无法保护它；真实网桥核验失败会阻止 Portal，但必须先修正网络漂移再恢复 Host。

   Workspace 同步的每账号节点只读挂载自己的 `/var/lib/morde-quota/<owner-hash>` Unix socket 目录，用它申请、结算和撤销文件接收预留。安装脚本仅在该路径不存在时创建 `0700` Portal 私有根目录；已有路径必须已由 Portal 账户持有且为 `0700`，不会递归改属主。Portal systemd 服务加入数值组 `65532`，以便向节点组写入 `0660` socket；节点加入同一组但只获得自己 socket 目录的只读挂载。该路径须与 Workspace、节点和 relay 数据根分离。

   `site_storage.root_dir` 与 Workspace、Docker 数据根及 Portal 静态目录必须分离，并由 Portal 服务账户私有持有。`CH_SITE_STORAGE_MAX_RELEASE_BYTES` 限制单个版本，`CH_SITE_STORAGE_MAX_OWNER_BYTES` 限制每位用户的累计发布物；未物化候选按固定 Workspace revision 字节数预留，物化产物持续计入。当前启动只初始化并验证不可变发布物存储；发布 API、执行沙箱与站点路由尚未开放。

   `workspace_sync_node.workspace_root` 是普通 Workspace 当前目录，`workspace_storage.root_dir` 是不可变块库；两者和 `.morde-staging`、同步接收临时文件、节点索引、relay 状态统一放在 `workspace_sync_node.data_root` 下的独立直接子目录。MVP 中当前目录是 PostgreSQL revision 与块库的可重建投影，私有 `.morde-revisions` marker 会在 Portal 启动对账时发现目录缺失或数据库恢复到不同 revision，并重建目录。`backup.py` 仍备份 PostgreSQL 与块库，不备份当前目录；这个恢复合同只适用于直接 Syncthing 写入关闭的 MVP。用户已选择“共享硬上限”：用一个独立、固定容量且非 thin-provisioned 的文件系统限制全部 Workspace 同步数据；它必须与系统、Docker、Site、PostgreSQL 分离。Portal 启动和 systemd 安装门禁要求数据根是活动 mount，并要求 blocks/current 以及启用同步时的 nodes/relay 是彼此独立的直接子目录、没有嵌套挂载且同属该文件系统；Portal 服务仅绑定这一个 mount。接收新文件前，服务端按共享卷 `MinFreeBytes` 余量及本次文件大小做容量准入，空间不足时拒绝新的写入 reservation；删除仍允许。底层文件系统容量是所有数据的最终硬上限。该门禁只能验证挂载拓扑和当时的可用空间，不能证明云盘底层无 thin overcommit，也不能把并发准入转换为容量预留；同时写入仍由文件系统硬上限兜底。一个账号仍受现有逻辑块额度约束，但共享卷满时不保证每个账号都能同时用满逻辑额度。升级或更改根目录后重跑安装脚本；挂载维护必须通过 systemd 管理。当前 Ubuntu 尚未准备该固定容量卷，默认配置仍为 enabled，Portal 会在隔离校验未通过时拒绝启动；准备卷并完成容量/接收验收后再启动实例。

   升级旧版本时，先为 `CH_WORKSPACE_SYNC_DATA_ROOT_DIR` 准备独立、固定容量的活动挂载，并确认挂载根由 Portal 账户持有且为 `0700`；块库、当前目录、节点与 relay 状态必须是其彼此独立的直接子目录。旧部署没有这些变量或仍把根指向普通目录时，必须先完成挂载和环境文件更新。旧版若把 block/current/node/relay 分别放在其他数据根，须先停止 Portal、同步节点与 relay，在新共享卷上离线复制数据并核对完整性；本流程不自动搬动这些数据，原目录需保留到备份和恢复核验完成。随后停止旧 Portal 和旧 Host 的写入，再执行 `migrate up`。导入器只读取未被任何 Docker 容器引用的旧卷；需移除引用该卷的旧 Host 容器，同时保留 named volume 本身，并确认容器内没有需要保留的非卷数据。逐个运行 `.local/bin/portal workspace import-legacy --workspace <workspace-id> --config deploy/single/portal.yaml`。旧共享 Workspace 卷根下若有合法 Workspace ID 命名的一级子目录，导入器只读取与 `--workspace` 完全匹配的目录；缺少该目录、混有未分类根层内容或路径结构不安全时会拒绝并保留原卷，不会猜测归属。导入成功前不要删除旧卷；导入后再执行 `workspace verify`。Portal 会在仍有待导入旧卷时拒绝启动，并提示待处理 Workspace。全新安装没有待迁移的旧卷，可直接运行下面的 verify。

   `portal workspace verify` 会只读核对数据库所有历史 Workspace revision 引用的正文块，以及块目录里的哈希、大小和路径；发现缺块、损坏或未知残留时失败并保留原文件。它是完整性检查，不会创建备份，也不能替代数据库与正文块的一致备份 / 恢复演练。
7. 登录门户，创建主机并进入工作台，验证浏览器、终端和文件；在 API Key 页创建平台 Key，按 `examples/agent/codex/config.toml` 接入 MCP。预览为私有，用户先进入主机再打开预览链接。删除主机默认保留工作目录；自动空闲释放当前禁用，用户显式释放计算资源时保留 Host、Workspace 和 runtime 数据。

本机没有额外数据盘时，不要把同一根分区上的不同目录当作磁盘隔离或备份。达到停创阈值后，先迁移数据或清理经确认可删除的数据；不要对 Docker 执行自动 prune。正式多用户开放前还需要独立数据库/容器存储、可用的备份目标及恢复演练。

验证脚本在 `verify/`。只配置指向本机的测试服务，使用合成数据；测试输出保存在本地。runsc 不可用或真实 OpenSandbox 缺失时，应记录未完成，禁止将 mock UI 结果当作真实主机验收。首版没有暂停/唤醒、直连令牌、公开预览、VSCode、通知及一键安装器。

## 单机 release 发布工具

仓库根目录的 `deploy/single/remote-release.sh` 在开发机上通过 SSH 操作单机部署。默认连接 `root@120.25.178.93`，从 GitHub 的 `release` 更新服务器 `/opt/morde-src`；可通过参数或环境变量覆盖目标。SSH 可使用本机密钥、ssh-agent 或终端交互式密码提示；脚本不保存密码、令牌或 API Key。

```sh
deploy/single/remote-release.sh status
deploy/single/remote-release.sh connect
deploy/single/remote-release.sh pull
deploy/single/remote-release.sh build
deploy/single/remote-release.sh logs --lines 200
```

`pull` 会先检查服务器工作区没有已跟踪文件改动，再切换到指定分支的远端版本；不会清理未跟踪文件。若有已跟踪改动，命令会停止并保留现场。GitHub 拉取使用 HTTP/1.1、15 秒连接超时，并在失败后重试一次；每次最多 85 秒。`build` 默认只拉取一次，再调用 `update.sh --no-fetch --dry-run`；更新脚本确认工作区无已跟踪改动、当前分支正确且 HEAD 与 `origin/<branch>` 完全相同后，才运行 P0、构建、二进制校验和迁移状态检查，不执行迁移、不替换二进制、不重启服务。若 GitHub 暂时不可达，可在先前成功拉取后显式使用 `build --no-fetch`，只构建已核验的当前提交。`--no-fetch` 只跳过 Git 拉取，构建所需的 Go 模块仍可能通过配置的代理下载。默认将 Go 并行任务限制为 2，适配 4 核测试机；可用 `--jobs` 调整。

如果候选改动了 `runtime/morde-cloud-runtime`，构建前还要在专用 DSH Docker Engine 准备与候选源码完全匹配的固定摘要镜像，并让部署环境文件中的 `CH_CLOUD_DSH_IMAGE` 指向它。现有更新脚本会逐文件核对镜像源码；不匹配时在 P0 smoke 和 Portal 构建前停止。该工具不会暗中改写 DSH 配置。完整部署同样要求持久配置已指向匹配镜像。

完整发布会执行数据库迁移并重启服务。先按本节后面的离线备份步骤创建并验证备份 bundle，再将服务器上的 bundle 路径传给工具：

```sh
BACKUP_BUNDLE=/var/backups/morde/morde-20261204T000000Z
deploy/single/remote-release.sh deploy --backup "$BACKUP_BUNDLE"
```

工具会在发布前再次运行 `backup.py verify`；备份不存在或校验失败时停止。它不会自动创建备份，因为受支持的备份流程要求先停止所有数据库和工作区写入者。完整发布由 `update.sh --no-fetch` 执行，并要求服务器 HEAD 与已拉取的 `origin/<branch>` 完全一致；发布会运行数据库迁移、切换 Portal 二进制并重启服务。若 GitHub 暂时不可达，可显式使用 `deploy --no-fetch`，但仍须先成功拉取目标候选并提供通过校验的备份。若更新同时改动 Web 静态资源，需按更新脚本警告另行构建发布。按其输出核对迁移、健康检查和回滚结果。该脚本不代表服务端或 PC 端功能验收。

常用覆盖方式：

```sh
MORDE_SSH_KEY=~/.ssh/morde deploy/single/remote-release.sh status
deploy/single/remote-release.sh status --host root@example.com --branch release
```

首次使用可验证 `connect`，按终端提示输入密码，或配置本机公钥；不要把密码写入 shell 历史、脚本或仓库。

## Harness 可观测系统发布

可观测系统继续运行在现有 Portal 与 PostgreSQL 上：不新增容器、服务、对外端口或数据库连接池。Portal 使用本地 OpenTelemetry Go SDK 和有界 PostgreSQL span exporter；span、消息关联和 trace 关联日志保留 7 天，DSH 事件只读现有加密 checkpoint，清理任务不会触碰 checkpoint。Span 队列上限 512、单批最多 128 spans、单 span payload 上限 64 KiB、单批 4 MiB；zap 日志镜像队列上限 512、单批最多 64 条、单条属性不超过 8 KiB。导出或日志写入失败时业务继续，管理页显示采集缺口。

发布时按常规单机升级顺序先完成本地 PostgreSQL 备份，再构建目标 Linux 架构的 Portal，运行 `portal migrate up` 应用 `00258_observability_spans.sql`、`00259_observability_trace_links.sql`、`00260_observability_logs.sql` 和 `00261_observability_task_attempt_links.sql`，然后安装并重启 Portal。迁移为追加表和索引；迁移不创建其他进程。新服务就绪后以管理员检查 `/admin/observability` 的来源状态、span 树与跨 attempt link、关联日志和 DSH checkpoint 详情。4 核 / 8 GiB 单机继续受现有 PostgreSQL 内存限制；发布后观察 Portal 延迟、PostgreSQL 内存和磁盘增长，确认所有 7 天观测保留清理持续运行。

部署前以当前线上数据库 schema 实测准备好的回滚版本。Portal 启动要求数据库 schema 等于二进制内嵌的最新迁移版本；仅更换二进制的回滚只适用于两版期望的 schema 一致。DSH 故障关联日志补丁本身不新增迁移；从更旧的 release 整体升级时仍须检查中间迁移，并先验证同一时点的数据库与密文备份及恢复路径。不要为应用回滚执行 Goose Down：它会删除 Span、消息/attempt 关联和日志数据；DSH checkpoint 不属于这些迁移，也不得清理或重建。若数据库恢复需要回退，遵循下方恢复步骤。

## 离线备份与恢复

`backup/backup.py` 的 v4 bundle 包含四个本地数据根：PostgreSQL 完整数据目录、连续 WAL 归档、Workspace 不可变块、Site 发布物，以及 Morde-managed、`cloudhost` Compose 和已知旧 Host/Workspace Docker named volumes。个人附件块、记录正文及记录专用附件随 PostgreSQL 目录备份；Workspace 当前文件投影不归档，恢复后由数据库 revision 与块库重建。校验覆盖校验和、tar 路径、控制文件、WAL 段、卷归档与块/发布物结构，不逐行核对业务引用。

PostgreSQL 容器启用 WAL 归档和 60 秒切段。部署前在独立于 Workspace 数据文件系统的位置创建归档目录，并设为 PostgreSQL 容器用户 `999:999`、权限 `0700`；安装器会拒绝目录缺失、权限不符、与 PGDATA/Workspace 重叠或与 Workspace 共用文件系统。例如：

```sh
sudo install -d -o 999 -g 999 -m 0700 /srv/cloudhost-postgres-wal-archive
```

归档包含数据库变更日志，需限制本地介质访问；当前没有自动保留/清理策略，容量会随写入持续增长。

备份与恢复不会自动停止或启动服务。先通过实际使用的进程管理器停止 `portal serve` 和所有 Host/Sandbox，再停止 Compose 服务；保持 Portal、PostgreSQL、Host/Sandbox 及其他写入者停止，并移除引用待归档 named volume 的容器（包括已停止容器），保留卷本身。保留 Compose 中已退出的 `postgres` 容器，脚本需要确认该数据库容器存在且已干净关闭。Docker Compose `down` 会移除这个容器；如使用 `down`，之后需先重建并停止 PostgreSQL 容器，再运行脚本。任何时候都不要加 `-v` 或删除 named volume。脚本会检查 Portal/PostgreSQL 未运行、PostgreSQL 已干净关闭、无运行容器写入受保护目录，并且待归档卷未被任何容器引用；它无法阻止外部管理器重新启动服务。例如：

```sh
sudo docker compose --env-file /etc/cloudhost/cloudhost.env -f deploy/single/docker-compose.yml stop postgres
```

在 Linux 部署仓库目录执行。需要 root、GNU tar、Docker/Compose、util-linux `findmnt`，且四个数据根、current root 和备份目标必须在脚本支持的本地文件系统；所有数据根和 current root 必须是彼此分离的真实目录，不能是挂载点或包含内部挂载点。备份目标先由 root 创建为私有目录；从受信任的环境文件读取路径，只把路径参数交给 sudo：

```sh
set -e
sudo install -d -o root -g root -m 0700 /var/backups/morde
sudo install -d -o root -g root -m 0700 /var/backups/morde/.tmp
CH_POSTGRES_DATA_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_POSTGRES_DATA_DIR)
CH_POSTGRES_WAL_ARCHIVE_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_POSTGRES_WAL_ARCHIVE_DIR)
CH_WORKSPACE_STORAGE_ROOT_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_WORKSPACE_STORAGE_ROOT_DIR)
CH_WORKSPACE_SYNC_CURRENT_FILES_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_WORKSPACE_SYNC_CURRENT_FILES_DIR)
CH_SITE_STORAGE_ROOT_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_SITE_STORAGE_ROOT_DIR)
sudo env TMPDIR=/var/backups/morde/.tmp python3 deploy/single/backup/backup.py create \
  --postgres-data-dir "$CH_POSTGRES_DATA_DIR" \
  --postgres-wal-archive-dir "$CH_POSTGRES_WAL_ARCHIVE_DIR" \
  --workspace-root "$CH_WORKSPACE_STORAGE_ROOT_DIR" \
  --workspace-current-root "$CH_WORKSPACE_SYNC_CURRENT_FILES_DIR" \
  --site-storage-root "$CH_SITE_STORAGE_ROOT_DIR" \
  --destination "/var/backups/morde/morde-$(date -u +%Y%m%dT%H%M%SZ)"
```

若 PostgreSQL 由旧安装方式独立创建、没有 Compose 服务标签，可额外传入 `--postgres-container cloudhost-postgres`。脚本会核对该容器已以退出码 0 停止、其镜像内容 ID 与 Compose 中固定的 PostgreSQL 镜像一致，且其可写 `PGDATA` bind mount 精确指向备份目标；不满足时拒绝备份。

v4 bundle 只写到本机指定目录，不覆盖已存在的 bundle；目录权限为 `0700`，bundle 文件为 `0600`。metadata 记录四个源路径、PostgreSQL 镜像 digest、系统 ID、时间线、checkpoint/redo LSN、WAL 段大小、数据统计，以及所有 `morde.managed_by=portal`、`cloudhost` Compose 和已知未标记 Workspace/Host 旧卷的身份、归档路径、大小及 SHA-256。采集前后会比对 Docker 全部卷名和待归档卷身份；卷变化、未知 Morde 卷身份、非本地驱动、自定义卷选项或仍被容器引用时拒绝并删除未完成 bundle。其他 Compose 项目的卷不会纳入备份。v3 仅能离线校验，不能用于新建 `restore`；其已中断的目录恢复仍可用 `recover` 回滚。当前脚本不支持 v1/v2，若仍需它们，请在升级前保留旧脚本与归档。备份目标需容纳四份完整归档、所有目标 named volume 归档及 rollback bundle；`verify` 会在 `TMPDIR`（通常为 `/tmp`）解包四个目录归档并校验卷归档，也需预留相应空间。`verify` 不连接或修改在线服务，且需要本机已缓存 metadata 中记录的精确 PostgreSQL 镜像。

```sh
BUNDLE=/var/backups/morde/morde-实际时间戳
sudo env TMPDIR=/var/backups/morde/.tmp python3 deploy/single/backup/backup.py verify --bundle "$BUNDLE"
```

`restore` 使用两个经校验的 v4 bundle：从较早的 base bundle 取 PostgreSQL 数据目录，从较后的 follow-up bundle 取 WAL、Workspace、Site 和全部部署 named volume；PostgreSQL 在隔离容器中重放 WAL 到 follow-up checkpoint 并提升。两个 bundle 必须属于同一 PostgreSQL 系统、同一时间线、相同路径和相同 Docker 卷身份，连续 WAL 段齐全；follow-up checkpoint 还必须不早于当前数据库状态。这样保留随 PostgreSQL 事务记录的新增、删除和撤权状态。条件不满足时，会在替换目录或卷前失败。此恢复不能修复损坏或缺失的当前目录，因为脚本需要读取当前状态并创建 rollback bundle。

恢复会替换四个数据根和 bundle 中列出的 named volume，并在操作前创建并校验包含当前目录和卷内容的 rollback bundle。卷内容按顺序写入；每个卷在 journal 中记录恢复进度，失败时用 rollback bundle 重放原卷。确认服务已停止、卷没有容器引用、bundle 已验证，且同级目录、卷空间和 `TMPDIR` 有足够空间后，在交互终端执行；准确输入脚本显示的四个目标路径和 `DOCKER_VOLUMES` 名单才会继续：

```sh
set -e
CH_POSTGRES_DATA_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_POSTGRES_DATA_DIR)
CH_POSTGRES_WAL_ARCHIVE_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_POSTGRES_WAL_ARCHIVE_DIR)
CH_WORKSPACE_STORAGE_ROOT_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_WORKSPACE_STORAGE_ROOT_DIR)
CH_WORKSPACE_SYNC_CURRENT_FILES_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_WORKSPACE_SYNC_CURRENT_FILES_DIR)
CH_SITE_STORAGE_ROOT_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_SITE_STORAGE_ROOT_DIR)
BASE_BUNDLE=/var/backups/morde/较早的基线时间戳
FOLLOW_UP_BUNDLE=/var/backups/morde/较后的可信时间戳
sudo env TMPDIR=/var/backups/morde/.tmp python3 deploy/single/backup/backup.py restore \
  --postgres-data-dir "$CH_POSTGRES_DATA_DIR" \
  --postgres-wal-archive-dir "$CH_POSTGRES_WAL_ARCHIVE_DIR" \
  --workspace-root "$CH_WORKSPACE_STORAGE_ROOT_DIR" \
  --workspace-current-root "$CH_WORKSPACE_SYNC_CURRENT_FILES_DIR" \
  --site-storage-root "$CH_SITE_STORAGE_ROOT_DIR" \
  --bundle "$BASE_BUNDLE" \
  --follow-up-bundle "$FOLLOW_UP_BUNDLE" \
  --confirm-restore
```

恢复完成前不要启动服务。脚本会保留 rollback bundle；若卷或目录替换期间意外中断，保持服务停止，保留 `.pre-restore-*`、`.morde-restore-*` 路径和 rollback bundle，不要手工改名或删除。仅对这类中断执行下面的 `recover`；恢复会根据 journal 幂等地恢复已变更的 Docker 卷，再恢复原始目录：

```sh
set -e
CH_POSTGRES_DATA_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_POSTGRES_DATA_DIR)
CH_POSTGRES_WAL_ARCHIVE_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_POSTGRES_WAL_ARCHIVE_DIR)
CH_WORKSPACE_STORAGE_ROOT_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_WORKSPACE_STORAGE_ROOT_DIR)
CH_WORKSPACE_SYNC_CURRENT_FILES_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_WORKSPACE_SYNC_CURRENT_FILES_DIR)
CH_SITE_STORAGE_ROOT_DIR=$(python3 deploy/single/read-env-values.py /etc/cloudhost/cloudhost.env CH_SITE_STORAGE_ROOT_DIR)
ROLLBACK_BUNDLE=/var/backups/morde/本次生成的回滚目录
sudo env TMPDIR=/var/backups/morde/.tmp python3 deploy/single/backup/backup.py recover \
  --postgres-data-dir "$CH_POSTGRES_DATA_DIR" \
  --postgres-wal-archive-dir "$CH_POSTGRES_WAL_ARCHIVE_DIR" \
  --workspace-root "$CH_WORKSPACE_STORAGE_ROOT_DIR" \
  --workspace-current-root "$CH_WORKSPACE_SYNC_CURRENT_FILES_DIR" \
  --site-storage-root "$CH_SITE_STORAGE_ROOT_DIR" \
  --rollback-bundle "$ROLLBACK_BUNDLE" \
  --confirm-recover
```

还必须在交互终端准确输入脚本显示的四个目标路径和 Docker 卷名单，才能恢复保留的原始目录及卷。脚本会逐文件比对目录与已校验 rollback 归档，并重新归档卷校验 SHA-256；若不能证明目录或卷状态，会标记 `manual_recovery_required` 并拒绝自动替换。遇到该状态、目标与原始目录都缺失或任何校验错误时，保持服务停止，保留所有路径和 rollback bundle，交由人工检查。

该工具归档 `cloudhost` Compose、Morde-managed Workspace 与已知旧 Workspace/Host named volumes，但不归档 Portal 二进制/迁移文件、配置、数据加密密钥、Cookie 密钥或镜像；不能单独作为跨版本升级包。自定义 Docker volume driver/options 会被拒绝。恢复后应用代码、数据库 schema、密钥和部署配置必须仍兼容。当前仅允许同系统、同时间线的 LSN 恢复，不能跨时间线分支。工具只支持同一 Linux 主机的原路径归档验证、恢复及中断恢复。Docker 卷归档可保留绝对符号链接本身，恢复在隔离容器中进行；归档仍禁止链接下的条目、相对路径逃逸、硬链接和特殊文件。其他数据根继续拒绝绝对符号链接。备份内容可能含用户数据，保存在受保护的本地介质上，自行管理介质保管。工具不加密、不上传。目标环境尚未完成真实备份/恢复演练；当前验证仅使用合成数据，不能替代演练。
