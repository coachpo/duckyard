# 部署与运维

> **读取时机**：更改部署入口、身份文件或持久化目录布局之前
> **适用路径**：`deploy/**`、`Dockerfile`、`cmd/duckyard-agent/main.go`、`cmd/duckyard-server/main.go`、`internal/server/pki.go`、`internal/agent/storage.go`

先按[同机启动](../README.md#同机启动)构建 Server、Agent 和 Web，再为远程 Linux Host 注册 Agent。下文的 `homelab.home.arpa`、`local` 和 `remote` 均为示例。

## 注册远程 Host

1. 将 Server 的监听地址从默认回环地址改为 Agent 可达的地址。使用内置证书时，把实际 DNS 名或 IP 加入证书的 SAN，例如 `--listen 0.0.0.0:8443 --tls-names homelab.home.arpa`。
2. 从 Hosts 页面创建注册令牌，将对应 Linux 架构的 Agent 二进制、用于验证 Server 的公开 CA 和令牌送到目标 Host，在令牌到期前完成注册。
3. 启动 Agent，使用独立的私有状态目录。Agent 只需要能够主动访问 Server。

```sh
DUCKYARD_ENROLLMENT_TOKEN_FILE=/path/to/enrollment-token \
  ./duckyard-agent --server https://homelab.home.arpa:8443 \
  --ca ./ca.crt --name remote --state-dir ./remote-agent-state
```

使用内置 HTTPS 证书时，`--ca` 指向 Server 生成的 `ca.crt`。如用 `--tls-cert` 和 `--tls-key` 提供已有证书，`--ca` 应信任其签发链。两种设置下，Agent 客户端证书均由 Server 自己的 CA 签发。

注册响应丢失时，在令牌有效期内用原状态目录和其中的私钥重试，可取回原 Host ID 和证书。成功后可移除令牌文件。重启时沿用原目录，空目录配合新令牌会注册为另一台 Host，原部署仍与旧 ID 绑定。

## Marketplace 来源

在 Server 上安装 `git`，确保 Server 进程能访问来源。Web 的 **Catalog → Marketplaces** 支持添加、同步和移除。

来源接受 `https://`、`ssh://`、`user@host:path`，以及 Server 可读取的绝对 `file:///` Git URL。可填写分支名、标签名或 SHA-1、SHA-256 的完整 commit ID，留空使用默认分支。首次添加时，短分支或标签名解析为完整 ref 并保存。分支和标签同名时，使用 `refs/heads/<name>` 或 `refs/tags/<name>`。直接指定 commit 时，远端须允许 Git fetch 该对象。

Server 通过 `--marketplace-git-config` 或 `DUCKYARD_MARKETPLACE_GIT_CONFIG` 指定专用 Git 配置文件。Git 拉取使用独立的配置和工作目录，不读取 Server 用户自己的 Git 配置。HTTPS 来源的凭据写在专用配置中：用限定到仓库 URL 的 `credential` helper 提供只读凭据，用 `useHttpPath = true` 区分同一站点的仓库，并限制凭据文件的读取权限。URL 重写须使用与来源相同的传输协议。密码或令牌不能填进来源 URL。

SSH 来源使用 Server 进程自身的 SSH 环境，包括服务用户 `~/.ssh` 中的配置、密钥和 `known_hosts`，以及 `SSH_AUTH_SOCK` 指向的 ssh-agent。Git 依次选用 Server 环境中的 `GIT_SSH_COMMAND`、专用 Git 配置中的 `core.sshCommand`、环境中的 `GIT_SSH`。拉取不连接终端，SSH 无法询问口令或确认主机密钥，因此主机须已在 `known_hosts` 中，密钥须无口令或已加载到 agent。

`systemd` 安装时，在 Server 的 `server.env` 指定 Git 配置文件路径。配置和所引用的凭据须可由服务用户访问，并放在 `ProtectHome=true` 可访问的位置，例如 `/etc/duckyard/`。服务用户没有家目录，SSH 来源要在 `server.env` 中设置 `GIT_SSH_COMMAND="ssh -F /etc/duckyard/marketplace-ssh.config"`，或在专用 Git 配置中设置等价的 `core.sshCommand`。在该 SSH 配置中指定仓库的只读密钥、`IdentitiesOnly yes` 和可信的 `UserKnownHostsFile`。修改 Server 启动选项或环境后重启服务。

### 拉取失败

同步失败时，来源保留最后成功的 commit 和包，并显示失败原因。连续失败时，成功时间无法区分新旧结果；按同一来源的[同步修订号](api/catalog.md)判断最新状态。索引或包无效时，错误逐项列出所有无效的条目。

Web 只显示归类后的 Git 诊断，不转发 Git 的原始输出，因为其中可能含有凭据 helper 打印的内容。

| 诊断 | 检查 |
| --- | --- |
| `the repository does not have Git ref …`、`the repository does not have the requested ref`、`invalid Git ref …` | ref 的拼写。分支和标签同名时填写完整 ref。 |
| `the repository did not serve the requested commit` | 远端须允许按 commit 拉取，例如 `uploadpack.allowReachableSHA1InWant`。否则改填分支或标签。 |
| `Git authentication or authorization failed …` | HTTPS 检查专用配置中的 credential helper 和凭据权限。SSH 检查 Server 使用的密钥，以及它是否无口令或已加载到 agent。 |
| `Git could not verify the HTTPS certificate` | Server 信任的 CA。私有 CA 可在专用配置中用 `http.<url>.sslCAInfo` 指定。 |
| `Git could not verify the SSH host key` | 主机是否在 SSH 实际使用的 `known_hosts` 中。 |
| `Git could not resolve the repository host`、`Git could not connect to the repository host` | Server 上的 DNS、网络和防火墙。 |
| `Git could not find the repository …` | 地址拼写和读取权限。很多托管平台对无权读取的私有仓库也报告不存在。 |
| `Git transport is not allowed for this repository URL` | 专用配置中的 `insteadOf` 是否把来源改写成了其他协议。 |
| `Git could not read the repository …` | 用下面的命令查看 Git 的原始输出。 |
| `<文件>: not found in the Git commit` | 核对所选 ref、文件路径和大小写，并确认文件已提交；仅存在于工作区的文件不会被导入。 |
| `must be a regular file in the Git commit`、`parent path … must be a directory in the Git commit` | 所需路径的叶项必须是普通文件，父级必须是目录。导入不会跟随符号链接或读取子模块内容。 |
| `marketplace.yaml: …`、`<包目录>: …` | 索引或包文件。发布前用 [`duckyard-server validate`](app-package.md#发布到-git-marketplace) 检查。 |

个人终端能克隆，不代表 Server 也能读取。需要原始输出时，在 Server 上以服务用户身份、用与拉取相同的环境运行 `git ls-remote`。输出只在自己的终端查看。`setsid` 让命令脱离终端，与 Server 一样无法交互。

```sh
sudo -u duckyard-server setsid -w env -i PATH=/usr/local/bin:/usr/bin:/bin HOME=/nonexistent LC_ALL=C \
  GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/etc/duckyard/marketplace.gitconfig \
  GIT_ALLOW_PROTOCOL=https GIT_TERMINAL_PROMPT=0 SSH_ASKPASS_REQUIRE=never \
  git ls-remote -- https://git.example.com/team/apps.git
```

`GIT_CONFIG_GLOBAL` 填实际的专用配置路径，未配置时填 `/dev/null`。SSH 来源把 `GIT_ALLOW_PROTOCOL` 换成 `ssh`，并加上 `server.env` 中的 `GIT_SSH_COMMAND`。

## Docker Compose

镜像 `ghcr.io/coachpo/duckyard-server` 由 [GitHub Actions](../.github/workflows/server-image.yml) 构建和发布，镜像内容见 [Dockerfile](../Dockerfile)。推送版本标签 `vX.Y.Z` 时发布 `X.Y.Z`、`X.Y` 和 `latest`，main 分支发布 `edge`。容器内的 Server 不访问 Docker。Agent 仍按 [systemd](#systemd) 安装在各 Linux Host 上，因为它调用本机 Compose，实例数据路径也要与 Docker Engine 看到的 Host 路径一致。

在 Server Host 上复制 [Compose 目录](../deploy/compose/)，在其中创建管理员密码文件。容器以 UID `10001` 运行，密码文件须能被该 UID 读取。

```sh
(umask 077; openssl rand -hex 24 > admin-password)
sudo chown 10001:10001 admin-password
```

在同一目录的 `.env` 中按需覆盖默认值。

```ini
DUCKYARD_IMAGE=ghcr.io/coachpo/duckyard-server:0.1.0
DUCKYARD_PUBLISH=0.0.0.0:8443
DUCKYARD_TLS_NAMES=homelab.home.arpa
```

需要固定版本时，把 `DUCKYARD_IMAGE` 改为版本或 `sha-<短哈希>` 标签。默认发布只在 Host 回环上，同机 Agent 可用 `https://localhost:8443` 连接；远程注册时把 `DUCKYARD_PUBLISH` 改为 Agent 可达的地址，并把 Agent 使用的 DNS 名或 IP 写入 `DUCKYARD_TLS_NAMES`。修改后重新 `docker compose up -d` 即可，内置证书在每次启动时按当前名称签发。Docker 发布的端口绕过 ufw 规则，需要限制来源时按 [Docker 的防火墙文档](https://docs.docker.com/engine/network/packet-filtering-firewalls/#docker-and-ufw)另行配置。

```sh
docker compose up -d
docker compose ps
docker compose cp server:/var/lib/duckyard-server/ca.crt ./ca.crt
```

`docker compose ps` 显示 `healthy` 后，按[同机启动](../README.md#同机启动)或[注册远程 Host](#注册远程-host) 使用取出的 `ca.crt`。

控制端状态位于命名卷 `duckyard_state`，内容与 [Server 状态目录](#状态与重启)相同。不要用 `docker compose down -v` 删除它。改用 Host 目录挂载时，目录所有者须为 `10001`，权限为 `0700`。升级时修改 `DUCKYARD_IMAGE`，再运行 `docker compose pull` 和 `docker compose up -d`。

其他 [Server 选项](../cmd/duckyard-server/main.go)写在同目录的 `compose.override.yaml` 中。以下示例为 Marketplace 提供专用 Git 配置和 SSH 配置。`marketplace/` 下的文件，包括 SSH 私钥和 `known_hosts`，须由 UID `10001` 所有，私钥权限为 `0600`。配置内引用的路径使用容器内的 `/etc/duckyard/`。自定义证书同理，挂载证书和私钥后设置 `DUCKYARD_TLS_CERT` 与 `DUCKYARD_TLS_KEY`。

```yaml
services:
  server:
    environment:
      DUCKYARD_MARKETPLACE_GIT_CONFIG: /etc/duckyard/marketplace.gitconfig
      GIT_SSH_COMMAND: ssh -F /etc/duckyard/marketplace-ssh.config
    volumes:
      - ./marketplace:/etc/duckyard:ro
```

## systemd

在各组件所在的 Linux Host 上安装对应的[单元文件](../deploy/systemd/)。在 Server Host 上运行以下命令，`var/admin-password` 来自同机启动步骤。

```sh
sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin duckyard-server
sudo install -m 0755 bin/duckyard-server /usr/local/bin/duckyard-server
sudo install -d -m 0755 /etc/duckyard /usr/local/share/duckyard/catalog /usr/local/share/duckyard/web
sudo install -m 0600 var/admin-password /etc/duckyard/admin-password
sudo cp -R catalog/. /usr/local/share/duckyard/catalog/
sudo cp -R duckyard-web/dist/. /usr/local/share/duckyard/web/
sudo install -m 0644 deploy/systemd/duckyard-server.service /etc/systemd/system/
sudo systemd-analyze verify /etc/systemd/system/duckyard-server.service
sudo systemctl daemon-reload
sudo systemctl enable --now duckyard-server
```

若需远程注册，在 Server 的 `/etc/duckyard/server.env` 设置 `DUCKYARD_LISTEN` 与 `DUCKYARD_TLS_NAMES`，然后运行 `sudo systemctl restart duckyard-server`。Server 的公开 CA 位于 `/var/lib/duckyard-server/ca.crt`。

在 Agent Host 上安装对应的 Linux 二进制和单元。使用 Docker Unix socket 的默认路径时，Agent 单元通过 `docker` 组获得访问权限。

```sh
sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin duckyard-agent
sudo install -m 0755 bin/duckyard-agent /usr/local/bin/duckyard-agent
sudo install -d -m 0755 /etc/duckyard
sudo install -m 0644 deploy/systemd/duckyard-agent.service /etc/systemd/system/
sudo systemd-analyze verify /etc/systemd/system/duckyard-agent.service
sudo systemctl daemon-reload
```

将公开的 `ca.crt` 安装到 `/etc/duckyard/ca.crt`，使 Agent 可以读取。将私有令牌写入 Agent 用户所有、权限为 `0600` 的文件。填写 `/etc/duckyard/agent.env`。

```ini
DUCKYARD_SERVER=https://homelab.home.arpa:8443
DUCKYARD_CA=/etc/duckyard/ca.crt
DUCKYARD_HOST_NAME=remote
DUCKYARD_ENROLLMENT_TOKEN_FILE=/etc/duckyard/enrollment-token
```

执行 `sudo systemctl enable --now duckyard-agent`。同机部署可用回环 HTTPS 地址。两个服务均可在 Docker 停止时运行。Agent 需要系统级 Compose 插件（如 `/usr/local/lib/docker/cli-plugins/docker-compose`），自定义 Docker socket 时使用本机绝对路径。

前台参数、环境变量和默认值见 [Server 入口](../cmd/duckyard-server/main.go)和 [Agent 入口](../cmd/duckyard-agent/main.go)。

## API 示例准备

以下示例从 Server 仓库根目录运行，使用 `curl` 和 `jq`。按实际部署调整 `base`、CA 和管理员密码文件路径。

```sh
base=https://localhost:8443
api() {
  curl -fsS --cacert var/server/ca.crt \
    --user "admin:$(cat var/admin-password)" "$@"
}
```

## 安装并验证 Whoami

配置项和默认值见 [Whoami 清单](../catalog/whoami/app.yaml)。从测试网络访问时可设置 `BIND_ADDRESS` 为 `0.0.0.0`，再访问目标 Host 的网络地址。

```sh
api "$base/api/v1/hosts" | jq '.[] | {id, name, connectionStatus, runtimeStatus, managementStatus}'
hostId='<target-host-id>'
request=$(jq -nc --arg host "$hostId" \
  '{appId:"whoami",version:"1.0.0",instanceId:"whoami-main",hostId:$host,config:{HOST_PORT:8081}}')
op=$(api -H 'Content-Type: application/json' -H 'Idempotency-Key: install-whoami-main' \
  -d "$request" "$base/api/v1/instances" | jq -r .operationId)
api "$base/api/v1/operations/$op" | jq
api "$base/api/v1/operations/$op/events" | jq
```

Operation 显示 `succeeded` 后，在所选 Host 上执行 `curl -fsS http://127.0.0.1:8081/`。用以下命令取得 Compose Project，再在两台 Host 上携带相同 `project` 值运行 `docker ps --filter "label=com.docker.compose.project=$project"`，核对实例只位于目标 Host。

```sh
instance="$base/api/v1/instances/whoami-main"
project=$(api "$instance" | jq -r .composeProject)
api "$instance" | jq
api "$instance/logs?tail=200" | jq
api "$instance/stats" | jq
```

用 API 修改配置时先读取当前修订。

```sh
revision=$(api "$instance" | jq -r .revision)
patch=$(jq -nc --argjson revision "$revision" \
  '{expectedRevision:$revision,config:{HOSTNAME:"whoami-updated"}}')
api -X PATCH -H 'Content-Type: application/json' -d "$patch" "$instance/config"
```

每次写入后，用返回的 Operation ID 查到终态，再发下一条请求。需要停止实例时执行 `api -H 'Content-Type: application/json' -d '{"action":"stop"}' "$instance/actions"`，启动和重启分别使用 `start` 和 `restart`。完成卸载验证时执行 `api -X DELETE "$instance"`。

## 监控和排障

在 **Applications → Operation history** 查看最近操作。卸载后可从记录中的应用名重新打开实例。实例概览的 **Operation history** 只查该实例；点操作名称可查看当时的事件和诊断，包括重试前的失败记录。核对安装的 Git 包时，以实例 **Deployment** 下的来源和完整 commit 为准，当前 Catalog 可能已经变化。

| 现象 | 检查 |
| --- | --- |
| Server 无法访问 | 用 `GET /healthz` 检查 Server 和 SQLite。检查 `systemctl status duckyard-server` 和 `journalctl -u duckyard-server`，容器部署检查 `docker compose ps` 和 `docker compose logs server`。 |
| Host 为 `offline` | 比较 `lastSeen` 与离线阈值。通过 `systemctl status duckyard-agent` 和 `journalctl -u duckyard-agent` 检查进程、Server 地址、CA 和连接。 |
| Host 为 `online` 但 Docker `not_ready` | 查看 Host 的 `runtimeDetail`。以 Agent 的服务用户、socket 和配置目录运行 `docker info` 与 `docker compose version`，核对 Engine 权限和系统级插件。若为 `compose_version_unsupported`，以 [Agent 版本检查](../internal/agent/docker.go)为准：接受 v2 或 v5。 |
| 一直排队 | 检查指定 Host 的连接和 Docker 状态。已排队的任务等待原 Host 恢复。若安装请求被拒，另查 Host 是否处于维护状态。 |
| 任务失败 | 查看 Operation 的错误码、`failure`、事件和应用日志。用实例的 Compose Project 筛选 `docker ps --all`，核对实际容器。 |
| 镜像拉取失败（`IMAGE_PULL_FAILED`） | 若 Operation 有 `failure`，先核对 `pulling_images` 阶段的服务和原因。到目标 Host 检查包的镜像引用、Agent 服务用户及其 Docker 配置和镜像仓库访问权限。Git 来源访问在 [Server 的 Marketplace 配置](#marketplace-来源)中单独验证。[Agent 使用的 Docker 配置](../internal/agent/agent.go) |
| 端口冲突（`PORT_CONFLICT`） | 提交时返回 `409` 表示端口被同一 Host 上 `detail` 所指的实例保留。可换一个端口，或先卸载该实例。停止实例后端口仍保留。Operation 以此失败表示 Docker 未能绑定端口，可在目标 Host 用 `ss -ltnup` 和 `docker ps` 核对实际占用。解决占用后，失败安装用原实例 Start 重试，失败的配置更新按当前修订号重新提交。 |
| 遥测停止更新 | Host 断连或 Docker 不可用时，查看上次有效报告的日志、资源和健康数据。日志是有界的近期快照。 |
| `DEPLOYMENT_TOO_LARGE` | 按 [App Package](app-package.md#受控-compose) 检查配置展开后的大小。提交时被拒绝的安装可缩小配置或包后重提。实例已受理时，可按当前修订号提交更小的可修改配置。若需换包版本，先卸载再用新 ID 安装。刚卸载的实例有可沿用的数据时，可将它选为来源。 |
| `UNINSTALL_INCOMPLETE` | 卸载会清理包的服务和 `docker compose run` 留下的一次性容器，但项目下仍有容器，例如不再属于包的孤立容器。从故障实例详情取得 `composeProject` 作为 `project`，到目标 Host 用 `docker ps --all --filter "label=com.docker.compose.project=$project"` 找到它们，确认不再需要后删除，再向原实例发送 DELETE。 |
| `AGENT_STORAGE_ERROR` | 在原 Host 检查 Agent 状态目录的权限、挂载和[实际数据位置](#状态与重启)。已准备好的声明式数据目录缺失时，配置更新不会重建空目录。恢复原目录访问后，按当前修订号重新提交配置；失败安装用原实例 Start 重试。 |
| `INHERITED_DATA_MISSING` | 到目标 Host 查看 Agent 日志中的部署 ID，按[数据位置](#状态与重启)核对候选目录，恢复数据目录访问。对安装失败的实例执行 Start。 |
| `INHERITED_DATA_UNMOVABLE` | 到目标 Host 查看 Agent 日志中的文件系统、挂载或移动错误。按[挂载要求](#状态与重启)检查源和目标是否在同一受支持的挂载上，并确认数据目录可见。对安装失败的实例执行 Start。 |

- **普通安装失败。** 若 Compose 应用或随后的验证失败，Agent 会尝试清理项目。能从容器错误确定故障服务时，操作的 `failure` 保留清理前的脱敏诊断。若无健康信号，连续采样间容器重启或被替换导致验证超时，可能只有 `checking_health / timeout` 和日志，没有退出码。修复端口冲突、Docker 故障或应用自身的问题后，在原实例执行 Start。重发同一安装键只会查回原 Operation。
- **托管启动失败。** 查看实例的 `services` 和操作的 `failure`，核对服务、阶段、原因、退出码或诊断。Agent 保留初始化状态和容器诊断。排除原因后在原实例执行 Start，继续未完成的任务。对照[依赖与初始化](app-package.md#依赖与初始化)区分 Start、Restart 和中断恢复。
- **修改配置失败。** Agent 会尝试恢复先前部署。修改前部署已不健康时，恢复以当时的状态为准，操作保留候选配置的失败原因：服务未全部运行或 Docker 健康检查未通过时，只要求原先运行的服务重新运行；只有健康探测失败时，不再要求探测通过。普通包恢复时仍会重新启动全部服务，原本未运行的服务若无法启动（例如端口被其他进程占用），操作仍报告 `ROLLBACK_FAILED`。排除原因后，用 **Continue editing failed configuration** 恢复本次会话中的失败草稿，或按当前修订号通过 API 重提配置。如果草稿基于较旧的修订，先对照改过的非敏感字段旁的当前值，再选择 **Keep edits on revision …**；此操作不会提交，复核后再选择 **Apply configuration**。失败草稿不保存 Secret 值，需要时重新输入。遇到 `ROLLBACK_FAILED` 或 `RESTART_UNCERTAIN`，先按 Compose Project 核实实际容器状态。
- **卸载失败。** 排除原因后，再次向原实例发送 DELETE。重新安装遵循[实例身份与写入规则](api.md#实例和生命周期)。

## 实例终端排障

会话以容器配置的用户运行交互式 shell，连接后显示实际路径。在终端内先按 Escape，再按 Tab，可将焦点移到 **Disconnect**。重新连接时会启动新 shell。

| 现象 | 检查 |
| --- | --- |
| Agent 不支持终端 | 查看 Host 的 `terminalSupported`。该字段缺失或为 `false` 时，需要支持终端的 Agent。 |
| 没有运行中的容器 | 查看实例状态、任务和服务容器。在 Degraded 实例上可选择仍在运行的容器。 |
| 容器已停止或被替换 | 等待容器运行，刷新目标列表并重新选择。 |
| Auto 找不到支持的 shell | 核对镜像是否包含[支持的候选路径](../internal/model/terminal.go)，也可使用实例日志。 |
| 手选的 shell 不可用 | 选择 **Auto** 或镜像中已有的其他 shell，重新连接。 |
| 终端无法启动 | 确认该容器允许配置用户访问同容器进程的 `/proc` 文件描述符，且 Docker 支持 exec 流升级。 |

如果在 Server 前使用 HTTPS 反向代理，保留浏览器使用的 Host 和 Origin，转发终端路径的 WebSocket 升级。Agent 需要经由现有 mTLS 入口请求主机专属终端连接。[终端接口](api/instance-terminal.md)

注销、登录过期、连接中断和实例生命周期变更都会结束会话。仅断开终端时，Agent 回收交互 shell，容器主进程继续运行。已进入独立进程组的后台作业可能继续运行。需要结束这类作业时，单独核对其进程状态。

终端流量不进入 Duckyard 的日志或持久化存储。Server、Web 和 Agent 需使用同一终端协议版本。

## 状态与重启

- **Server。** 使用原状态目录，保留 `duckyard.db` 及其 WAL、`secrets.key` 和含 CA 私钥的 `authority.pem`。只分发公开的 `ca.crt`。已有数据库缺少原加密密钥时，先恢复原密钥再启动。已登记 Host 却缺少原 CA 私钥时，Server 会拒绝启动并保留公开证书，须先恢复原 `authority.pem`。沿用数据的安装尚未成功时，不要把 Server 降级到没有数据沿用功能的版本，否则新实例会以空目录启动。
- **Agent。** 使用原私有状态目录的绝对路径重启，以便复用身份、接续任务和补报结果。Compose 文件和执行记录可能含敏感值，诊断时使用实例 API、任务事件和已脱敏的应用日志。
- **实例数据。** 数据位于原 Host 的 `<Agent 状态目录>/deployments/<deploymentId>/data/<storage-id>`。沿用数据时，Agent 在同一可写挂载内移动整个 `data/`。支持启用写屏障的 XFS，以及启用日志和写屏障的 ext4。Agent 必须能读取内核提供的挂载和 ext4 选项来确认这些条件。状态目录不满足条件时，Host 不上报 `dataInheritanceSupported`，沿用数据的安装返回 `409 AGENT_UPGRADE_REQUIRED`，原因写在 Agent 日志。若需使用另一块盘，应挂载整个 Agent 状态目录或整个 `deployments/`。单个部署目录及其下任何路径都不能是挂载点，包括 `data/` 和各存储目录。手工定位时，从实例详情或 `retained-data` 的候选列表取得 `deploymentId`。在 Server 的 `duckyard.db` 中只读查询 `inherited_data`，由 `deployment_id` 逐级查到 `source_deployment_id`。按新到旧检查原 Host 上的部署目录，第一个含 `data/` 的部署即为数据所在位置。镜像以非 root UID 写入时，按镜像要求检查数据目录的所有者和权限。声明式挂载要求真实目录，不能用符号链接替代。[来源归属](api/retained-data.md)
