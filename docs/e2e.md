# Duckyard v1 端到端测试方案

> **读取时机**：选择或执行 Duckyard 实机验收用例之前
> **适用路径**：按主题

[覆盖矩阵](#覆盖矩阵) · [环境准备](#拓扑与环境准备) · [测试数据](#测试数据) · [用例](#用例) · [清理](#重跑与清理) · [当前验收记录](#当前验收记录)

## 验收范围

从空 Server 状态开始。管理员通过真实 Web UI 或管理 API 选择来源、包版本和目标 Host。主体用例的 Host 是 OrbStack 自带的 Docker 引擎（当前 context `orbstack`）：**Duckyard Agent 以容器运行在该引擎上**，经挂载的 Docker socket 用同一引擎和 Compose v2 执行任务。需要停止 Engine 或第二个独立 Engine 的用例使用 dind Host，D01、D02 使用每轮新建的 OrbStack Linux machine。主路径用浏览器操作，API 用于保存证据、校验协议以及精确触发失败条件。

安装、启动、重启和运行中配置更新通过时，分别保留三份证据。

1. 实例归属正确，相关 Operation 到达 `succeeded`，UI 显示任务结果，实例最终上报期望的运行和健康状态。
2. 目标 Host 的引擎中能按该实例的 `composeProject` 找到正确的容器、服务和端口绑定。重启比较容器的 `StartedAt` 或 Docker 事件，容器 ID 可以复用。
3. 在目标 Host 的网络命名空间内，对 `127.0.0.1:<published-port>` 发起实际 HTTP 请求，响应状态和内容符合用例。停止和卸载验证连接失败，并核对停止容器、项目资源、保留数据及可查询的历史。

`202 Accepted` 仅表示任务已受理。期望状态、上次上报、应用健康和 Operation 结果分别断言。[架构](../ARCHITECTURE.md) · [v1 范围](../README.md#项目现状) · [HTTP API](api.md)

## 覆盖矩阵

完整验收包括主体 `E/M/A/F/T`、双引擎的 `H01`、Linux 单元的 `D01`、Compose 部署的 `D02` 和需要精确控制时序的 `F07`。资源或依赖不足时按用例记录 `BLOCKED` 及缺失条件。

| 流程 | 真实用例 |
| --- | --- |
| 启动、HTTPS、登录、退出与授权 | E01、E02、F02、D01、D02 |
| Host 注册、mTLS、身份重放、Online/Ready | E03、E04、F01、F03、H01 |
| Host 列表/详情、标签、维护、系统/Host 资源、Host 实例视图与隔离 | E05、A01、F01、F03、H01 |
| 内置包、搜索与来源/版本、包校验 | M01、M02、A01、A04 |
| Git 添加、ref、同步竞争、认证、安装确认、快照保留、移除 | M02–M07、A04、F02 |
| 安装、幂等、配置与 Secret、停止、启动、重启、卸载、数据保留、Host 端口占用 | A01–A06、F01–F07 |
| 同一 Host 沿用已卸载实例的数据 | A08 |
| 托管多容器启动、初始化失败重试和中断恢复 | A07、F08 |
| 状态筛选、Operation 历史和事件、健康、日志、资源 | E05、A01、A02、A05、A06、F01、F03、F05 |
| 实例终端、安全边界、重连与回收 | T01–T03、H01 |
| 前台部署、容器真实运行、组件及 Engine 重启、Linux 服务安装 | E01–E04、F01–F07、D01、D02 |

## 拓扑与环境准备

```mermaid
flowchart LR
    B["Mac 浏览器 / API"] -->|"HTTPS / WSS localhost:18443"| S["Mac Server + Web / 独立状态"]
    S -->|"file / smart HTTPS / SSH"| G["本轮 Git 仓库与 sshd 容器"]
    A["Agent 容器 / 主机网络"] -->|"HTTPS 注册、mTLS 心跳和任务 / host.orb.internal:18443"| S
    A -->|"挂载的 Docker socket / Compose v2"| D["OrbStack 默认引擎"]
    D --> P["App 发布端口 / 引擎 127.0.0.1"]
    A -->|"curl"| P
    B -. "OrbStack 端口转发" .-> P
```

Server 仅监听 Mac 回环，浏览器通过 `https://localhost:18443` 建立同源 Cookie 和 WSS。主 Host 是 OrbStack 默认引擎所在的 Linux VM，Agent 以容器运行：`--network host` 让它进入该 VM 的网络命名空间，挂载的 `/var/run/docker.sock` 指向同一引擎。Agent 只对 loopback 上的发布端口做 HTTP 健康探测（[`probeHealth`](../internal/agent/docker.go)），所以必须与发布端口在同一网络命名空间。host 网络中的 `host.orb.internal` 可到达只监听 Mac 回环的 Server。Mac 上的 `docker` 直接操作这个引擎，不切换 context。

默认引擎同时承载其他项目的容器和数据。本方案不停止或重启该引擎，不执行 `prune` 或不带过滤的批量删除，只操作带本轮 `duckyard-e2e=$run` 标签、属于本轮 Compose Project 或以本轮名称命名的资源。需要停止 Engine 或第二个独立 Engine 的用例在 [dind Host](#dind-host) 上执行，D01、D02 在 [systemd machine](#systemd-machine) 上执行。

| Host | 运行方式 | 用例 |
| --- | --- | --- |
| 主 Host `e2e-a` | 默认引擎和 Agent 容器 | E、M、T，F03 以外的 F，A08 以外的 A，H01 的 A |
| dind Host `e2e-b` | 同一 privileged 容器内的 dockerd 与 Agent | F03、A08、H01 的 B、T03 的 Engine 不可用分支 |
| systemd machine | 每轮新建的 OrbStack Linux machine | D01、D02 |

Agent 把实例数据目录写进 Compose 的 bind mount，由引擎解析路径，所以状态目录在 Agent 容器内外必须是同一路径。本方案为每轮创建命名卷，并把它挂在卷自身的 `Mountpoint` 路径上。Agent 要求状态目录为 `0700`，新卷根目录默认不是。

引擎发布在 `127.0.0.1` 的端口由 OrbStack 转发到 Mac 的 `127.0.0.1`，发布在 `0.0.0.0` 的端口转发到 Mac 的所有地址，`docker.expose_ports_to_lan` 开启时局域网也能访问。测试包因此保留回环绑定，判定以 Agent 容器内的请求为准。测试端口须同时避开 Mac 上的监听和默认引擎上其他容器已发布的端口。

Agent 上报的容量是整个 OrbStack VM：核数等于 `nproc --all`，内存等于 `/proc/meminfo` 的 `MemTotal`，磁盘为状态目录所在文件系统的大小。主 Host 和 dind Host 共用这个 VM 的 CPU 与内存，E05、H01 以各 Host 内看到的这些值为容量基准，在线汇总会重复计入同一 VM。

主 Host 的状态卷位于 btrfs。Agent 只在 xfs 或开启日志和写屏障的 ext4 上宣告 `dataInheritanceSupported`（[数据沿用检查](../internal/agent/inherited_data.go)），容器内又看不到 ext4 的分设备 sysfs 选项，所以 A08 在 dind Host 上执行，其 Agent 状态位于 xfs loop 挂载。

以下命令供后续在 Bash 执行。只对本轮的容器、卷、镜像、状态目录和测试证书执行写操作。

### 隔离工作区并检查默认引擎

```bash
set -euo pipefail
umask 077
root=$(git rev-parse --show-toplevel)
rev=${REV:-$(git -C "$root" rev-parse HEAD)}
run=$(date -u +%Y%m%d%H%M%S)-$(openssl rand -hex 2)
run_root="$root/var/e2e/$run"
server_port=18443
git_port=19443
ssh_port=19022
who_port=18081
free_port=18083
base="https://localhost:$server_port"
agent_base="https://host.orb.internal:$server_port"
host_image="duckyard-e2e/host:$run"
agent_ctr="duckyard-e2e-$run-agent"
agent_volume="duckyard-e2e-$run-agent"
compose_pkg='docker-compose-plugin=2.39.4-0~ubuntu.24.04~noble'
mkdir -p "$run_root"/{src,bin,fixtures,evidence,host-image}
git -C "$root" archive "$rev" | tar -x -C "$run_root/src"
printf '%s\n' "$rev" >"$run_root/evidence/revision.txt"
orb version
docker context show
docker info --format '{{.ServerVersion}} {{.OperatingSystem}} {{.Architecture}} {{.Driver}}'
docker image ls --format '{{.ID}} {{.Repository}}:{{.Tag}}' | sort >"$run_root/evidence/images-before.txt"
lsof -nP -iTCP:"$server_port" -iTCP:"$git_port" -iTCP:"$ssh_port" -iTCP:"$who_port" \
  -iTCP:"$free_port" -sTCP:LISTEN || true
docker ps --format '{{.Names}} {{.Ports}}' | grep -E ":($ssh_port|$who_port|$free_port)->" || true
# 如有占用，先改本轮端口。
```

`docker context show` 须为 `orbstack`。记录 `orb version` 和引擎版本。

### 构建并启动 Server、Git fixture 和浏览器

```bash
src="$run_root/src"
(
  cd "$src"
  go build -o "$run_root/bin/duckyard-server" ./cmd/duckyard-server
  CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build \
    -o "$run_root/bin/duckyard-agent" ./cmd/duckyard-agent
)
file "$run_root/bin/duckyard-agent"
npm --prefix "$src/duckyard-web" ci
npm --prefix "$src/duckyard-web" run build
openssl rand -hex 24 >"$run_root/admin-password"
git_cfg="$run_root/fixtures/marketplace.gitconfig"
```

构建 Host 镜像。基础镜像 `docker:29.5.2-dind` 同时提供 dind Host 的 Engine 和 Agent 使用的 Docker CLI。Compose 换成从 Docker 官方 apt 源安装的 `compose_pkg`，可选版本在第一阶段用 `apt-cache madison docker-compose-plugin` 查看，Compose 5 变体改用对应的 `5.x` 版本。

```bash
docker pull docker:29.5.2-dind
docker pull ubuntu:24.04
docker image inspect --format '{{.RepoTags}} {{index .RepoDigests 0}}' \
  docker:29.5.2-dind ubuntu:24.04 >"$run_root/evidence/host-image-bases.txt"
cp "$run_root/bin/duckyard-agent" "$run_root/host-image/"
cat >"$run_root/host-image/Dockerfile" <<'DOCKERFILE'
FROM ubuntu:24.04 AS compose
ARG COMPOSE_PKG
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl \
 && install -m 0755 -d /etc/apt/keyrings \
 && curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc \
 && . /etc/os-release \
 && printf 'Types: deb\nURIs: https://download.docker.com/linux/ubuntu\nSuites: %s\nComponents: stable\nSigned-By: /etc/apt/keyrings/docker.asc\n' \
    "$VERSION_CODENAME" >/etc/apt/sources.list.d/docker.sources \
 && apt-get update \
 && apt-get install -y --no-install-recommends "$COMPOSE_PKG"

FROM docker:29.5.2-dind
RUN apk add --no-cache curl python3 xfsprogs
COPY --from=compose /usr/libexec/docker/cli-plugins/docker-compose \
  /usr/local/libexec/docker/cli-plugins/docker-compose
COPY duckyard-agent /usr/local/bin/duckyard-agent
DOCKERFILE
docker build --label "duckyard-e2e=$run" --build-arg "COMPOSE_PKG=$compose_pkg" \
  -t "$host_image" "$run_root/host-image"
docker run --rm --entrypoint sh "$host_image" -c 'docker --version; docker compose version --short'
```

按[测试数据](#测试数据)准备镜像、Git 仓库和专用认证配置，再启动 Server。

```bash
test -r "$git_cfg"
start_server() {
  env -i PATH="$PATH" "$run_root/bin/duckyard-server" \
    --listen "127.0.0.1:$server_port" --tls-names host.orb.internal \
    --offline-after 20s --state-dir "$run_root/server" \
    --admin-password-file "$run_root/admin-password" \
    --catalog-dir "$src/catalog" --web-dir "$src/duckyard-web/dist" \
    --marketplace-git-config "$git_cfg" >>"$run_root/server.log" 2>&1 &
  server_pid=$!
  printf '%s\n' "$server_pid" >"$run_root/server.pid"
}
stop_server() {
  kill -TERM "$server_pid"
  wait "$server_pid"
}
start_server
ca="$run_root/server/ca.crt"
# 重试以下两条只读检查，直到健康就绪或 30 秒预算用完。
curl --noproxy '*' --max-time 5 --retry 30 --retry-all-errors --retry-delay 1 --retry-max-time 30 -fsS --cacert "$ca" "$base/healthz"
docker run --rm --network host -v "$ca:/etc/duckyard-e2e/ca.crt:ro" --entrypoint curl "$host_image" \
  --noproxy '*' --max-time 5 --retry 30 --retry-all-errors --retry-delay 1 --retry-max-time 30 -fsS \
  --cacert /etc/duckyard-e2e/ca.crt "$agent_base/healthz"
```

两端都验证证书链和各自使用的主机名。

浏览器用本轮专用 Firefox/NSS profile。以下命令使用 lockfile 中的 Playwright 启动可见窗口，供手工用例操作，保留真实证书验证。

```bash
browser_profile="$run_root/firefox"
mkdir -m 0700 "$browser_profile"
certutil -N --empty-password -d "sql:$browser_profile"
certutil -A -a -d "sql:$browser_profile" -n "Duckyard E2E $run" -t 'C,,' -i "$ca"
browser_cache="$run_root/browsers"
web_modules="$src/duckyard-web/node_modules"
PLAYWRIGHT_BROWSERS_PATH="$browser_cache" "$web_modules/.bin/playwright" install firefox
PLAYWRIGHT_BROWSERS_PATH="$browser_cache" node - "$web_modules" "$browser_profile" "$base" \
  >"$run_root/firefox.log" 2>&1 <<'JS' &
const { firefox } = require(process.argv[2] + '/playwright');
async function openBrowser() {
  const context = await firefox.launchPersistentContext(process.argv[3], {
    headless: false, ignoreHTTPSErrors: false,
  });
  const closed = new Promise(resolve => context.once('close', resolve));
  process.once('SIGTERM', () => void context.close());
  try {
    const page = context.pages()[0] ?? await context.newPage();
    await page.goto(process.argv[4]);
    await closed;
  } finally {
    await context.close();
  }
}
openBrowser().catch(error => {
  console.error(error);
  process.exitCode = 1;
});
JS
browser_pid=$!
```

### 注册并启动 Agent 容器

先完成 E01/E02。E03 从空 **Applications → Register host** 给本轮 Host 命名，例如 `e2e-a`。在 UI 点 **Copy token** 后，可用 `pbpaste >"$run_root/enrollment-token"` 在已设置 `umask 077` 的 Bash 保存。API 路线可用 `POST /api/v1/hosts/enrollment-tokens`，正文 `{"name":"e2e-a"}`，从 `201` 响应取 `.token`。留证只取令牌到期时间和后续 Host ID。

```bash
http() {
  curl --noproxy '*' --silent --show-error --connect-timeout 3 --max-time 75 \
    --cacert "$ca" --user "admin:$(cat "$run_root/admin-password")" "$@"
}
api() { http --fail-with-body "$@"; }
docker volume create --label "duckyard-e2e=$run" "$agent_volume"
agent_state=$(docker volume inspect --format '{{.Mountpoint}}' "$agent_volume")
docker run --rm -v "$agent_volume:$agent_state" --entrypoint chmod "$host_image" 0700 "$agent_state"
docker run --rm -i -v "$agent_volume:$agent_state" --entrypoint sh "$host_image" \
  -c 'umask 077; cat >"$1"' sh "$agent_state/enrollment-token" <"$run_root/enrollment-token"
host_name=e2e-a
start_agent() {
  docker run -d --name "$agent_ctr" --label "duckyard-e2e=$run" --init --network host \
    -v /var/run/docker.sock:/var/run/docker.sock -v "$agent_volume:$agent_state" \
    -v "$ca:/etc/duckyard-e2e/ca.crt:ro" --entrypoint duckyard-agent "$host_image" \
    --server "$agent_base" --ca /etc/duckyard-e2e/ca.crt --name "$host_name" \
    --state-dir "$agent_state" --docker-socket /var/run/docker.sock --heartbeat-interval 4s "$@"
}
stop_agent() {
  docker stop "$agent_ctr"
  docker rm -v "$agent_ctr"
}
hrun() { docker exec -i "$agent_ctr" "$@"; }
agent_docker() {
  hrun env -i PATH=/usr/local/bin:/usr/bin:/bin HOME="$agent_state/docker" LANG=C LC_ALL=C \
    docker --host unix:///var/run/docker.sock --config "$agent_state/docker" "$@"
}
start_agent --enrollment-token-file "$agent_state/enrollment-token"
agent_docker compose version --short
agent_docker info --format '{{.ServerVersion}} {{.OSType}} {{.Architecture}}'
docker logs "$agent_ctr"
api "$base/api/v1/hosts" | jq '.[] | {id,name,connectionStatus,runtimeStatus,architecture,terminalSupported}'
# E04 如需重放，在有效期内先完成；之后删除 Mac 上的令牌文件和状态卷中的 enrollment-token。
```

`agent_docker compose version --short` 须为 `2.x`，`agent_docker info` 须成功，记录两者的结果。`hrun` 在 Agent 容器内执行命令，该容器与引擎共享网络命名空间并挂载状态卷，下文的 Host 内请求和状态文件读取都经它完成。`--init` 让 Agent 不作为 PID 1 运行，信号按普通进程处理。D01 另验收仓库提供的正式服务单元。重启 Agent 先执行 `stop_agent`，再执行 `start_agent`，复用状态卷和身份并省略 enrollment 参数。需要强制中断时用 `docker kill --signal=SIGKILL "$agent_ctr"`，容器内的其他进程随之结束，再 `docker rm -v "$agent_ctr"` 后启动。Host 镜像继承 `docker:dind` 声明的 `VOLUME /var/lib/docker`，删除 Agent 容器时须带 `-v`，否则留下匿名卷。Server 重启也沿用本轮原路径、CA、配置和数据库。[运维恢复](operations.md#状态与重启)

### dind Host

F03、A08、H01 的 B 和 T03 的 Engine 不可用分支使用 dind Host：一个 privileged 容器内同时运行独立的 dockerd 和 Agent。容器的 PID 1 是 `sleep`，停止 dockerd 时容器、网络命名空间和 Agent 都保留，Host 因而保持在线并报告 `not_ready`。Agent 状态位于容器内的 xfs loop 挂载，Host 因此宣告 `dataInheritanceSupported`。dind 的发布端口只存在于该容器的网络命名空间，Host 内请求用 `brun`。

```bash
dind_ctr="duckyard-e2e-$run-b"
docker run -d --privileged --init --name "$dind_ctr" --label "duckyard-e2e=$run" \
  --entrypoint sleep "$host_image" infinity
brun() { docker exec -i "$dind_ctr" "$@"; }
bdocker() { brun docker --host unix:///var/run/docker.sock "$@"; }
bstart_engine() {
  docker exec -d "$dind_ctr" sh -c \
    'exec dind dockerd --host=unix:///var/run/docker.sock >>/var/log/dockerd.log 2>&1'
  brun sh -c 'for i in $(seq 1 30); do docker info >/dev/null 2>&1 && exit 0; sleep 1; done; exit 1'
}
bstop_engine() {
  brun sh -c 'kill "$(cat /var/run/docker.pid)"; while [ -e /var/run/docker.pid ]; do sleep 1; done'
}
brun sh -euc '
  truncate -s 8G /var/lib/duckyard-agent.img
  mkfs.xfs -q /var/lib/duckyard-agent.img
  install -d /var/lib/duckyard-agent
  mount -o loop /var/lib/duckyard-agent.img /var/lib/duckyard-agent
  chmod 0700 /var/lib/duckyard-agent'
bstart_engine
bdocker info --format '{{.ServerVersion}} {{.Driver}} {{.ID}}'
docker cp "$ca" "$dind_ctr:/etc/duckyard-e2e-ca.crt"
brun sh -c 'umask 077; cat >/var/lib/duckyard-agent/enrollment-token' <"$run_root/enrollment-token-b"
bstart_agent() {
  docker exec -d "$dind_ctr" sh -c 'exec duckyard-agent "$@" >>/var/log/duckyard-agent.log 2>&1' sh \
    --server "$agent_base" --ca /etc/duckyard-e2e-ca.crt --name e2e-b \
    --state-dir /var/lib/duckyard-agent --docker-socket /var/run/docker.sock --heartbeat-interval 4s "$@"
}
bstop_agent() {
  brun sh -c 'pkill -TERM -x duckyard-agent; while pgrep -x duckyard-agent >/dev/null; do sleep 1; done'
}
bstart_agent --enrollment-token-file /var/lib/duckyard-agent/enrollment-token
brun tail -n 20 /var/log/duckyard-agent.log
```

`enrollment-token-b` 是为 `e2e-b` 另生成的令牌，生成和保存方式同主 Host。需要 Probe 等本地镜像时用 `docker save duckyard-e2e/probe:1.0.0 duckyard-e2e/worker:1.0.0 | bdocker load` 预置。在 dind Host 上取证时，把前文模板里的 `docker`、`hrun`、`start_agent`、`stop_agent` 换成 `bdocker`、`brun`、`bstart_agent`、`bstop_agent`。`bstop_engine`、`bstart_engine` 相当于停启 Docker 单元：容器随 dockerd 停止，恢复时按重启策略启动。

### systemd machine

D01、D02 验证由 systemd 启动的 Agent，在每轮新建的 OrbStack Linux machine 中执行。两项都会安装正式单元、服务用户、`/etc/duckyard` 和镜像，需要从干净状态开始；[测试环境规则](../AGENTS.md#测试环境)也要求测试结束后清理本任务创建的资源，所以 machine 在两项取证后删除，不长期保留。

machine 以 `--isolated` 创建，不挂载 Mac 的 `/Users`、`/private`、`/Volumes` 等目录，也没有暴露其他 machine 和默认引擎卷的 `/mnt/machines`。它与默认引擎共用 OrbStack 的 VM 和内核，但有自己的 systemd、网络命名空间和 Docker Engine。machine 内监听 `127.0.0.1` 的端口由 OrbStack 转发到 Mac 的 `127.0.0.1`。

```bash
machine="duckyard-e2e-$run"
machine_root="/var/tmp/duckyard-e2e-$run"
orb list
# 如存在同名 machine，先改本轮命名。
orb create --isolated --arch arm64 --cpus 2 --memory 4G --disk 24G ubuntu:noble "$machine"
mrun() { orb -m "$machine" -w / "$@"; }
mdocker() { mrun docker --host unix:///var/run/docker.sock "$@"; }
mrun sudo -n sh -euc '
  export DEBIAN_FRONTEND=noninteractive
  apt-get update -qq
  apt-get install -y -qq ca-certificates curl
  install -m 0755 -d /etc/apt/keyrings
  curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
  chmod a+r /etc/apt/keyrings/docker.asc
  . /etc/os-release
  printf "Types: deb\nURIs: https://download.docker.com/linux/ubuntu\nSuites: %s\nComponents: stable\nSigned-By: /etc/apt/keyrings/docker.asc\n" \
    "$VERSION_CODENAME" >/etc/apt/sources.list.d/docker.sources
  apt-get update -qq
  apt-get install -y -qq docker-ce docker-ce-cli containerd.io docker-buildx-plugin "$1"
  usermod -aG docker "$2"
' sh "$compose_pkg" "$(mrun id -un)"
mrun install -d -m 0700 "$machine_root"
mrun uname -sm
mrun ps -p 1 -o comm=
mrun sh -c 'test ! -e /Users && test ! -e /mnt/mac && test ! -e /mnt/machines'
mrun systemctl show docker.service docker.socket --property=Id,LoadState,ActiveState
mdocker compose version --short
mdocker info --format '{{.ServerVersion}} {{.OSType}} {{.Architecture}}'
```

`mrun` 固定 `-w /`：`orb` 默认沿用 Mac 的当前目录，isolated machine 中没有该路径时改用用户主目录。`orb create` 不改变 Docker context，machine 内的引擎只经 `mdocker` 访问。D01、D02 取证后执行 `orb delete -f "$machine"`，再用 `orb list` 和 `lsof` 确认 machine 及其转发端口已消失。

machine 镜像自带 LXC generator（`/etc/systemd/system-generators/lxc`），每次启动都会生成对所有服务生效的 `/run/systemd/system/service.d/zzz-lxc-service.conf`。该 drop-in 清空 `LoadCredential=` 和 `ImportCredential=`，并关闭 `NoNewPrivileges`、`ProtectSystem`、`ProtectHome`、`PrivateTmp` 等加固。不处理时，Server 单元拿不到 `${CREDENTIALS_DIRECTORY}/admin-password` 而反复重启，两个单元也不在声明的沙箱中运行。按运维安装单元文件后、执行 `systemctl enable --now` 之前，为每个单元加一个文件名排在其后的 drop-in，只重新声明仓库单元中被覆盖的行。D02 只为 Agent 单元执行。

```bash
mrun sudo -n sh -euc '
  for unit in "$@"; do
    install -d -m 0755 "/etc/systemd/system/$unit.service.d"
    { printf "[Service]\n"
      grep -E "^(LoadCredential|NoNewPrivileges|ProtectSystem|ProtectHome|PrivateTmp)=" "/etc/systemd/system/$unit.service"
    } >"/etc/systemd/system/$unit.service.d/zzzz-e2e-restore-unit.conf"
  done
  systemctl daemon-reload
' sh duckyard-server duckyard-agent
mrun systemctl show duckyard-server duckyard-agent \
  --property=DropInPaths,ProtectSystem,ProtectHome,PrivateTmp,NoNewPrivileges
```

`DropInPaths` 应以该 drop-in 结尾，加固项为 `yes` 或 `strict`。服务启动后，Server 进程的凭据目录应包含 `admin-password`。

## 测试数据

### 有可观察响应的测试包

主路径用仓库自带 Whoami，用运行号构造两个不同的 `HOSTNAME`。HTTP `GET /` 为 `200` 且响应包含当前名称。保留包默认的 `APP_PORT` 和 `BIND_ADDRESS`，安装时传入 `HOST_PORT=$who_port`。镜像按仓库中的 digest 拉取，确认支持 Host 架构。[内置包](../catalog/whoami/app.yaml) · [Whoami Compose](../catalog/whoami/compose.yaml)

另建 `e2e-probe` 验证存储、Secret、多服务终端、健康与回滚。先执行 `fixture="$run_root/fixtures"` 和 `mkdir -p "$fixture/image" "$fixture/repo/packages/probe"`。以下文件保存到 image 目录，作为默认引擎上的构建上下文。

```python
# image/probe.py
import json
import os
import signal
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

data = Path("/e2e-data")
sentinel = data / "sentinel"
if not sentinel.exists():
    sentinel.write_text(os.environ["RUN_MARKER"] + "\n")
print("e2e-probe-start " + os.environ["API_SECRET"], flush=True)

def terminate(signum, frame):
    if (data / "slow-stop").exists():
        (data / "stopping").touch()
        time.sleep(8)
    raise SystemExit(0)

signal.signal(signal.SIGTERM, terminate)

class Probe(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/health":
            healthy = os.environ["HEALTH_MODE"] == "ok" and not (data / "fail-health").exists()
            code, body = (200, b"ok\n") if healthy else (503, b"unhealthy\n")
        elif self.path == "/":
            code, body = 200, json.dumps({
                "message": os.environ["MESSAGE"],
                "sentinel": sentinel.read_text().strip()
            }).encode()
        elif self.path == "/emit":
            print("e2e-probe-request", flush=True)
            code, body = 200, b"logged\n"
        else:
            code, body = 404, b"missing\n"
        self.send_response(code)
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, format, *args):
        pass

ThreadingHTTPServer(("0.0.0.0", 8080), Probe).serve_forever()
```

```dockerfile
# image/Dockerfile
ARG BASE
FROM $BASE AS probe
COPY probe.py /e2e/probe.py
ENTRYPOINT []
CMD ["python3", "/e2e/probe.py"]

FROM $BASE AS worker
RUN apk add --no-cache bash \
    && addgroup -g 10001 e2e \
    && adduser -D -u 10001 -G e2e e2e \
    && printf '%s\n' 'touch /tmp/e2e-unwanted-startup' > /home/e2e/.bashrc \
    && cp /home/e2e/.bashrc /home/e2e/.bash_profile \
    && cp /home/e2e/.bashrc /home/e2e/startup.sh
ENV HOME=/home/e2e BASH_ENV=/home/e2e/startup.sh ENV=/home/e2e/startup.sh \
    HISTFILE=/tmp/e2e-unwanted-history PROMPT_COMMAND="touch /tmp/e2e-unwanted-startup"
USER 10001:10001
CMD ["python3", "-c", "import time; time.sleep(86400)"]
```

```bash
base_tag=python:3.12-alpine
docker pull "$base_tag"
base_digest=$(docker image inspect --format '{{index .RepoDigests 0}}' "$base_tag")
printf '%s\n' "$base_digest" >"$run_root/evidence/probe-base.txt"
docker build --label "duckyard-e2e=$run" --build-arg "BASE=$base_digest" --target probe \
  -t duckyard-e2e/probe:1.0.0 "$fixture/image"
docker build --label "duckyard-e2e=$run" --build-arg "BASE=$base_digest" --target worker \
  -t duckyard-e2e/worker:1.0.0 "$fixture/image"
```

重跑可把 `base_tag` 换成已记录的 digest。保留两份本地镜像 ID 及 worker 的 `bash --version`。镜像须以包中完全相同的名称预置在本轮 Engine。镜像构建用于提供测试数据，App 的 Compose Project 一律由正常安装入口创建。[镜像与包约束](app-package.md#受控-compose) · [Agent Compose 调用](../internal/agent/operations.go)

在 `$fixture/repo/packages/probe/app.yaml` 保存以下清单。

```yaml
apiVersion: homelab.dev/v1
kind: App
metadata:
  id: e2e-probe
  name: E2E Probe
  version: 1.0.0
spec:
  runtime: {type: docker-compose, file: compose.yaml}
  config:
    - {key: HOST_PORT, label: Published port, type: integer, default: 18082}
    - {key: MESSAGE, label: Response message, type: string, default: probe-a}
    - {key: RUN_MARKER, label: Storage marker, type: string, required: true}
    - {key: HEALTH_MODE, label: HTTP health, type: enum, options: [ok, bad], default: ok}
    - {key: API_SECRET, label: Test secret, type: secret, required: true}
  health: {type: http, service: web, path: /health, intervalSeconds: 2, timeoutSeconds: 2}
  storage:
    - {id: data, type: directory, mountPath: /e2e-data}
```

在同目录保存 `compose.yaml`。

```yaml
services:
  web:
    image: duckyard-e2e/probe:1.0.0
    restart: unless-stopped
    ports: ['127.0.0.1:${HOST_PORT}:8080']
    volumes: ['${HOMELAB_STORAGE_DATA}:/e2e-data']
    environment:
      MESSAGE: '${MESSAGE}'
      RUN_MARKER: '${RUN_MARKER}'
      HEALTH_MODE: '${HEALTH_MODE}'
      API_SECRET: '${API_SECRET}'
  worker:
    image: duckyard-e2e/worker:1.0.0
    restart: unless-stopped
    healthcheck:
      test: ['CMD', 'python3', '-c', 'from pathlib import Path; raise SystemExit(Path("/tmp/e2e-degraded").exists())']
      interval: 2s
      timeout: 1s
      retries: 2
```

### 可反复变更的本地 Git 来源

复用 Probe 和内置 Whoami，创建一个只在本机和本轮测试容器使用的 Git 仓库。各来源可以指向同一测试快照，安装时记录实际 `sourceId`、版本和快照 commit。测试用的 Git 身份和 key 独立于日常账户。

```bash
repo="$fixture/repo"
g() {
  GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null \
    git -c user.name='Duckyard E2E' -c user.email='e2e@example.invalid' \
    -c commit.gpgsign=false "$@"
}
cp -R "$src/catalog/whoami" "$repo/packages/whoami"
sed 's/whoami\.home\.arpa/whoami-market-a/' "$src/catalog/whoami/app.yaml" \
  >"$repo/packages/whoami/app.yaml"
cp -R "$repo/packages/probe" "$repo/packages/fail-exec"
sed 's/id: e2e-probe$/id: e2e-fail-exec/; s/name: E2E Probe$/name: E2E Failed Exec/' \
  "$repo/packages/probe/app.yaml" >"$repo/packages/fail-exec/app.yaml"
awk '{ print } /^  web:$/ { print "    command: [\"/duckyard-e2e/missing-executable\"]" }' \
  "$repo/packages/probe/compose.yaml" >"$repo/packages/fail-exec/compose.yaml"
cat >"$repo/marketplace.yaml" <<'YAML'
name: E2E Market
packages: [packages/whoami, packages/probe, packages/fail-exec]
YAML
g init -b main "$repo"
g -C "$repo" add marketplace.yaml packages
g -C "$repo" commit -m 'fixture A'
commit_a=$(g -C "$repo" rev-parse HEAD)
g -C "$repo" tag fixture-a
g -C "$repo" branch same
g -C "$repo" tag same
g clone --bare "$repo" "$fixture/market.git"
file_url=$(python3 -c 'from pathlib import Path; import sys; print(Path(sys.argv[1]).as_uri())' "$fixture/market.git")
https_url="https://127.0.0.1:$git_port/market.git"
publish_fixture() {
  g -C "$repo" add marketplace.yaml packages
  g -C "$repo" commit -m "$1"
  g -C "$repo" push "$fixture/market.git" main:main
}
```

M05 构造 B 时，将 `probe/app.yaml` 的版本改为 `1.1.0`，将 `MESSAGE` 的默认改为 `probe-b`。也可并列增加 Whoami `1.0.1`，保留 `1.0.0`，并把目录加入 `marketplace.yaml`。调用 `publish_fixture 'fixture B'`。构造坏快照时，在 `probe/compose.yaml` 末尾追加顶层 `privileged: true`，调用 `publish_fixture 'invalid fixture'`。修复时移除这一行后提交 C。每次保存 `git rev-parse HEAD` 和触发前后的 API 结果。M02 的固定 tag/commit 仍指向 A。

### 托管启动测试包

A07、F08 使用独立的 file Marketplace。复用 Probe 镜像、HTTP 响应和声明式数据，在同一实例目录中放置控制文件。执行到用例指定的门槛后，再用 `hrun` 创建对应控制文件。[依赖和初始化契约](app-package.md#依赖与初始化)

```bash
managed_repo="$fixture/managed-market"
mkdir -p "$managed_repo/packages/managed"
sed 's/id: e2e-probe$/id: e2e-managed-startup/; s/name: E2E Probe$/name: E2E Managed Startup/' \
  "$repo/packages/probe/app.yaml" >"$managed_repo/packages/managed/app.yaml"
```

在同一包目录保存 `compose.yaml`。

```yaml
services:
  db:
    image: duckyard-e2e/probe:1.0.0
    command: ['python3', '-c', 'import time; time.sleep(86400)']
    volumes: ['${HOMELAB_STORAGE_DATA}:/e2e-data:ro']
    healthcheck:
      test: ['CMD', 'test', '-f', '/e2e-data/db-ready']
      interval: 1s
      timeout: 1s
      retries: 60
  setup:
    image: duckyard-e2e/probe:1.0.0
    x-duckyard-init: true
    depends_on:
      db: {condition: service_healthy}
    command: ['sh', '-c', 'echo setup >> /e2e-data/setup.log']
    volumes: ['${HOMELAB_STORAGE_DATA}:/e2e-data']
  migrate:
    image: duckyard-e2e/probe:1.0.0
    x-duckyard-init: true
    depends_on:
      db: {condition: service_healthy}
      setup: {condition: service_completed_successfully}
    command:
      - sh
      - -c
      - |
        echo migrate >> /e2e-data/migrate.log
        if [ ! -f /e2e-data/allow-migration ]; then
          echo 'fixture migration denied' >&2
          exit 17
        fi
        while [ ! -f /e2e-data/finish-migration ]; do sleep 1; done
    volumes: ['${HOMELAB_STORAGE_DATA}:/e2e-data']
  web:
    image: duckyard-e2e/probe:1.0.0
    restart: unless-stopped
    depends_on:
      db: {condition: service_healthy}
      migrate: {condition: service_completed_successfully}
    ports: ['127.0.0.1:${HOST_PORT}:8080']
    volumes: ['${HOMELAB_STORAGE_DATA}:/e2e-data']
    environment:
      MESSAGE: '${MESSAGE}'
      RUN_MARKER: '${RUN_MARKER}'
      HEALTH_MODE: '${HEALTH_MODE}'
      API_SECRET: '${API_SECRET}'
```

```bash
cat >"$managed_repo/marketplace.yaml" <<'YAML'
name: E2E Managed Startup
packages: [packages/managed]
YAML
g init -b main "$managed_repo"
g -C "$managed_repo" add marketplace.yaml packages
g -C "$managed_repo" commit -m 'managed startup fixture'
managed_url=$(python3 -c 'from pathlib import Path; import sys; print(Path(sys.argv[1]).as_uri())' "$managed_repo")
```

开始运行 A07 或 F08 时，在 **Catalog → Marketplaces** 添加 `$managed_url`，记录返回的来源 ID 和 commit。两项用例各选独立实例 ID 和 Host 空闲端口，安装 `e2e-managed-startup` `1.0.0`，传入本轮 `RUN_MARKER` 和测试 `API_SECRET`。从实例详情 API 取得 `deploymentId`，控制文件路径为 `$agent_state/deployments/<deploymentId>/data/data/`。通过 `hrun touch` 创建文件，按 Compose Project 和服务标签定位指定实例的容器。用 `docker inspect` 记录指定容器的状态、退出码和启动时间。[Engine 验收方法](#engine-验收方法)

### HTTPS 认证 fixture

在 `$fixture` 下保存 `git-https.py`。它在 Mac 回环提供真实 `git http-backend`，仅开放 upload-pack。挂起标记使同步并发测试可重复。密码及 TLS 私钥留在本轮目录。

```python
import base64
import hmac
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import os
from pathlib import Path
import ssl
import subprocess
import sys
import time
from urllib.parse import urlsplit

root = Path(sys.argv[1])
port = int(sys.argv[2])
password = (root / "git-server-password").read_text().strip()
auth = "Basic " + base64.b64encode(f"e2e-git:{password}".encode()).decode()

class GitHandler(BaseHTTPRequestHandler):
    def serve_git(self):
        request = urlsplit(self.path)
        if (self.command, request.path, request.query) not in {
            ("GET", "/market.git/info/refs", "service=git-upload-pack"),
            ("POST", "/market.git/git-upload-pack", ""),
        }:
            self.send_error(404)
            return
        if not hmac.compare_digest(self.headers.get("Authorization", ""), auth):
            print(self.command, request.path, 401, flush=True)
            self.send_response(401)
            self.send_header("WWW-Authenticate", 'Basic realm="Duckyard E2E"')
            self.send_header("Content-Length", "0")
            self.end_headers()
            return
        hold = root / "hold-sync"
        if self.command == "GET" and hold.exists():
            (root / "sync-entered").touch()
            deadline = time.monotonic() + 25
            while hold.exists() and time.monotonic() < deadline:
                time.sleep(0.1)
            if hold.exists():
                self.send_error(503)
                return
        size = int(self.headers.get("Content-Length", "0"))
        env = {
            "PATH": os.environ["PATH"], "GIT_CONFIG_NOSYSTEM": "1",
            "GIT_CONFIG_GLOBAL": os.devnull, "GIT_PROJECT_ROOT": str(root),
            "GIT_HTTP_EXPORT_ALL": "1", "PATH_INFO": request.path,
            "QUERY_STRING": request.query, "REQUEST_METHOD": self.command,
            "CONTENT_LENGTH": str(size), "CONTENT_TYPE": self.headers.get("Content-Type", ""),
            "HTTP_GIT_PROTOCOL": self.headers.get("Git-Protocol", ""),
        }
        result = subprocess.run(["git", "http-backend"], env=env, input=self.rfile.read(size),
                                capture_output=True, timeout=20)
        head, sep, body = result.stdout.partition(b"\r\n\r\n")
        if not sep:
            head, sep, body = result.stdout.partition(b"\n\n")
        if result.returncode or not sep:
            self.send_error(500)
            return
        headers = [line.decode().split(": ", 1) for line in head.splitlines()]
        status = next((int(value.split()[0]) for key, value in headers if key.lower() == "status"), 200)
        print(self.command, request.path, status, flush=True)
        self.send_response(status)
        for key, value in headers:
            if key.lower() != "status":
                self.send_header(key, value)
        self.end_headers()
        self.wfile.write(body)

    do_GET = serve_git
    do_POST = serve_git

    def log_message(self, format, *args):
        pass

server = ThreadingHTTPServer(("127.0.0.1", port), GitHandler)
tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
tls.load_cert_chain(root / "git-tls.crt", root / "git-tls.key")
server.socket = tls.wrap_socket(server.socket, server_side=True)
server.serve_forever()
```

```bash
openssl rand -hex 24 >"$fixture/git-server-password"
printf '%s\n' e2e-intentionally-wrong >"$fixture/git-client-password"
cat >"$fixture/git-tls.cnf" <<'CONF'
[req]
prompt = no
distinguished_name = dn
x509_extensions = ext
[dn]
CN = 127.0.0.1
[ext]
subjectAltName = IP:127.0.0.1
basicConstraints = critical,CA:TRUE
keyUsage = critical,digitalSignature,keyEncipherment,keyCertSign
CONF
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -config "$fixture/git-tls.cnf" \
  -keyout "$fixture/git-tls.key" -out "$fixture/git-tls.crt"
cat >"$fixture/git-helper" <<'SH'
#!/bin/sh
[ "$1" = get ] || exit 0
printf 'username=e2e-git\npassword='
cat "$(dirname "$0")/git-client-password"
SH
chmod 0700 "$fixture/git-helper"
g config --file "$git_cfg" "credential.$https_url.useHttpPath" true
g config --file "$git_cfg" "credential.$https_url.helper" "!\"$fixture/git-helper\""
g config --file "$git_cfg" "http.$https_url.sslCAInfo" "$fixture/git-tls.crt"
python3 "$fixture/git-https.py" "$fixture" "$git_port" >"$fixture/git-https.log" 2>&1 &
git_pid=$!
printf '%s\n' "$git_pid" >"$run_root/git.pid"
```

先用错密码执行 M03。进入正例前用 `install -m 0600 "$fixture/git-server-password" "$fixture/git-client-password"`，helper 会在下一次 Git 进程中读取正确密码。

### SSH 认证 fixture

用本轮 sshd 容器提供 A 的只读副本。容器把 22 端口发布到引擎回环，OrbStack 转发到 Mac 的 `127.0.0.1:$ssh_port`，Mac 上的 Server 经此访问。主机密钥在容器启动时生成。

```bash
sshd_image="duckyard-e2e/sshd:$run"
sshd_ctr="duckyard-e2e-$run-sshd"
mkdir -p "$fixture/sshd-image"
cat >"$fixture/sshd-image/Dockerfile" <<'DOCKERFILE'
FROM ubuntu:24.04
RUN apt-get update \
 && apt-get install -y --no-install-recommends openssh-server git \
 && rm -rf /var/lib/apt/lists/* /etc/ssh/ssh_host_* \
 && useradd -m -p '*' -s /bin/sh git \
 && install -d -m 0700 -o git -g git /home/git/.ssh \
 && install -d -m 0755 /run/sshd /srv/git
CMD ["sh", "-c", "ssh-keygen -A >/dev/null && exec /usr/sbin/sshd -D -e -o PasswordAuthentication=no -o KbdInteractiveAuthentication=no"]
DOCKERFILE
docker build --label "duckyard-e2e=$run" -t "$sshd_image" "$fixture/sshd-image"
docker run -d --name "$sshd_ctr" --label "duckyard-e2e=$run" -p "127.0.0.1:$ssh_port:22" "$sshd_image"
ssh-keygen -q -t ed25519 -N '' -C "duckyard-e2e-$run" -f "$fixture/git-ssh-key"
tar -C "$fixture" -cf - market.git | docker exec -i "$sshd_ctr" tar -C /srv/git -xf -
docker exec "$sshd_ctr" sh -c 'mv /srv/git/market.git /srv/git/ssh-market.git && chown -R git:git /srv/git'
{
  printf 'restrict,command="/usr/bin/git-upload-pack /srv/git/ssh-market.git" '
  cat "$fixture/git-ssh-key.pub"
} | docker exec -i "$sshd_ctr" sh -c \
  'umask 077; cat >/home/git/.ssh/authorized_keys; chown git:git /home/git/.ssh/authorized_keys'
docker exec "$sshd_ctr" sh -c \
  'until [ -s /etc/ssh/ssh_host_ed25519_key.pub ]; do sleep 1; done; cat /etc/ssh/ssh_host_ed25519_key.pub' |
  awk -v host="[127.0.0.1]:$ssh_port" '{print host,$1,$2}' >"$fixture/git-known-hosts"
cat >"$fixture/git-ssh.config" <<CONF
Host 127.0.0.1 duckyard-e2e-ssh
  HostName 127.0.0.1
  Port $ssh_port
  IdentityFile "$fixture/git-ssh-key"
  IdentityAgent none
  IdentitiesOnly yes
  BatchMode yes
  UserKnownHostsFile "$fixture/git-known-hosts"
  StrictHostKeyChecking yes
CONF
g config --file "$git_cfg" core.sshCommand "ssh -F \"$fixture/git-ssh.config\""
ssh_url="ssh://git@127.0.0.1:$ssh_port/srv/git/ssh-market.git"
scp_url="git@duckyard-e2e-ssh:/srv/git/ssh-market.git"
```

sshd 日志用 `docker logs "$sshd_ctr"` 读取。容器重建后重取主机公钥。[Git URL 与配置](operations.md#marketplace-来源)

## 执行与取证约定

按以下顺序执行。保留 Whoami 和 Probe 到 A06，故障用例使用新的实例 ID 和 Host 空闲端口。每个 ID 带本轮 `$run` 后缀。失败后先完成该用例的恢复与清理，再执行依赖它的用例。

需要切换 Host 维护状态、停启共享组件或停启 Engine 的用例应独占对应环境。并行用例使用各自的实例、端口和浏览器 profile，并等共享 Host 恢复 Active、Online、Ready 后再提交新安装。

1. 记录环境预检，跑 E01–E05 与 M01–M04。
2. 用 Whoami 跑 A01–A03。用 HTTPS 来源的 A 快照安装 A04 的 Probe，保存来源、版本、初始 Release 和数据。
3. 跑 M05、M06，完成 A04 中既有 Release 和 Secret 的断言。保留固定在 A 的 file 来源供 F05、F06 和 A08 使用。
4. 跑 A05 和 T01–T03，再跑 F01–F07，其中 F03 在 dind Host 上。复核应用稳定后跑 A06。
5. 用独立来源跑 A07 和 F08。F08 独占该 Host 的 Agent。用固定的 file 来源在 dind Host 上跑 A08。M07 使用独立的可移动 ref，保持包版本不变。H01、D01、D02 可单独起状态运行。

用 `var/e2e/<run>/evidence/<case>/` 保存各表列出的证据。每条用例记录命令或 UI 动作、UTC 时间、退出码/HTTP 状态、目标 Host、结论 `PASS`、`FAIL` 或 `BLOCKED`。写操作保存请求中的非敏感字段、响应 `operationId`、`Location` 与最终响应。只保留 Agent、Server、Docker 日志的相关片段。令牌、口令、会话 Cookie、环境明文、Agent 日志、数据库与 TLS/SSH 私钥留在私有运行目录。屏幕截图避开输入或显示凭据的页面。

### 提交和等待

UI 写入后从 Network 响应或实例详情取得 `operationId`。API 可用下列模板。前端有轮询延迟，App、健康和日志允许在终态后按各自条件等待。保持同一实例每次只写一个 Operation。

```bash
case_dir="$run_root/evidence/A01"
mkdir -p "$case_dir"
who_id="who-$run"
host_id='<E03 的 Host ID>'
jq -nc --arg host "$host_id" --arg id "$who_id" --arg name "who-a-$run" \
  --argjson port "$who_port" \
  '{sourceId:"builtin",appId:"whoami",version:"1.0.0",hostId:$host,instanceId:$id,
    config:{HOSTNAME:$name,HOST_PORT:$port}}' >"$case_dir/install-request.json"
status=$(http -o "$case_dir/accepted.json" -D "$case_dir/accepted.headers" -w '%{http_code}' \
  -H 'Content-Type: application/json' -H "Idempotency-Key: $run-$who_id" \
  --data-binary @"$case_dir/install-request.json" "$base/api/v1/instances")
test "$status" = 202
op=$(jq -er .operationId "$case_dir/accepted.json")
instance="$base/api/v1/instances/$who_id"
```

上面的 POST 用于 API 实跑。若已从 UI 安装，直接沿用该请求和 Operation。保存同一个安装请求体可验证幂等；配置变更前重新读取 `revision`。

```bash
wait_op() {
  local id=$1 expected=$2 out=$3 deadline status
  deadline=$((SECONDS + ${4:-1020}))
  while (( SECONDS < deadline )); do
    if api --max-time 8 "$base/api/v1/operations/$id" >"$out.tmp"; then
      status=$(jq -er --arg id "$id" 'select(.id == $id) | .status' "$out.tmp")
      mv "$out.tmp" "$out"
      case "$status" in
        succeeded|failed)
          api "$base/api/v1/operations/$id/events" >"${out%.json}-events.json"
          test "$status" = "$expected"
          return $?
          ;;
        queued|running) ;;
        *) return 1 ;;
      esac
    fi
    sleep 2
  done
  printf 'Operation %s timed out. See %s\n' "$id" "$out" >&2
  return 1
}
wait_op "$op" succeeded "$case_dir/operation.json"
api "$instance" >"$case_dir/instance.json"
project=$(jq -er .composeProject "$case_dir/instance.json")
deployment=$(jq -er .deploymentId "$case_dir/instance.json")
docker ps -a --filter "label=com.docker.compose.project=$project" \
  --format '{{.ID}} {{.Status}} {{.Ports}} {{.Label "com.docker.compose.service"}}' \
  >"$case_dir/containers.txt"
hrun curl --noproxy '*' --max-time 5 -fsS -w '\nHTTP %{http_code}\n' \
  "http://127.0.0.1:$who_port/" >"$case_dir/response.txt"
grep -F "who-a-$run" "$case_dir/response.txt"
```

中间进度上报允许缺项，证据以 Operation 终态、最后事件、实际 Engine 与探测结果为准。建议 Host/普通遥测等待 60 秒，预热场景优先使用场景预算。`wait_op` 的默认 Operation 预算须覆盖 Agent 的 Compose 工作上限、验证窗口及回滚预算；长探测或冷拉取应记录实际阈值。故障注入依赖时序时，单独断言进入门槛。超时先取证并归因，无法建立夹具记 `BLOCKED`，已进入有效场景却未达到终态记 `FAIL`。[执行与验证](../internal/agent/operations.go) · [任务结果持久化](../internal/server/agent.go)

生命周期请求示例。每个模板单独提交，检查 `202` 并等待该响应的 Operation。

```bash
revision=$(api "$instance" | jq -er .revision)
jq -nc --argjson rev "$revision" --arg name "who-b-$run" \
  '{expectedRevision:$rev,config:{HOSTNAME:$name}}' |
  api -X PATCH -H 'Content-Type: application/json' --data-binary @- "$instance/config"
api -H 'Content-Type: application/json' -d '{"action":"stop"}' "$instance/actions"
# 下一次 POST 的 action 可为 start。
api -X DELETE "$instance"
```

### Engine 验收方法

- 用 API 返回的 `composeProject` 和 `deploymentId` 对照每个服务，用 `docker inspect --format '{{.State.Status}} {{.State.StartedAt}}' "$container_id"` 读指定字段。需要 Compose `ps` 时，从状态目录读取 journal 中指定部署的 `runtime.generation`，用 `agent_docker compose --project-directory "$agent_state/deployments/$deployment" --env-file /dev/null --project-name "$project" -f "$agent_state/deployments/$deployment/compose-$recipe_generation.yaml" ps --all`。运行时 recipe 代次可早于 Server 的部署代次，例如失败回滚或停止。保存 Compose 输出，避免归档完整配置。
- 核对已发布端口为 `127.0.0.1:<port>` 且目标正确。停止和卸载后执行 `hrun sh -c 'curl --noproxy "*" --max-time 5 -sS -o /dev/null -w "HTTP %{http_code} " "$1"; printf "curl exit %s\n" "$?"' sh "http://127.0.0.1:$port/"`，期望 `HTTP 000 curl exit 7`。HTTP 503 是端口可达的应用响应。
- 卸载后用 `docker ps -aq --filter "label=com.docker.compose.project=$project"` 和 `docker network ls -q --filter "label=com.docker.compose.project=$project"` 验证项目容器和网络都清理。Agent 成功确认的是 Compose down 和容器已无，网络另取证。Probe 数据验证 `hrun cat "$agent_state/deployments/$deployment/data/data/sentinel"`。记录目录仍是普通目录且内容等于安装时标记。

## 用例

各用例以表内判据为通过条件。有效前置已满足时，任一判据不符即失败。对拒绝请求另核实无新增任务、实例、来源或容器。清理皆指本轮资源，最后按「重跑与清理」收尾。

### 启动、接入和 Host

| 用例 | 前置、数据与入口 | 通过判据 | 取证与清理 |
| --- | --- | --- | --- |
| E01 Server、Web 和 TLS | 本轮 Host、构建产物和空 Server 状态，按准备步骤启动。Mac 与引擎主机网络中的容器分别访问 `/healthz`，打开真实 HTTPS 首页及其 bundle。在未加入测试 CA 的客户端重复一次 | 两条受信任路径返回 200/`ok`，UI 渲染登录页、静态资源 200；未信任 CA 的请求在 TLS 阶段失败。Agent 实际 URL 的 SAN 可验证 | `E01/` 保存两端 HTTP/证书摘要、浏览器非敏感 Network 截图与 Server 启动记录，保留服务供后续使用 |
| E02 管理员会话 | E01，准备本轮正确密码和错误值。浏览器访问受保护页，错密码后正确登录，并验证退出。用 API 发无认证请求、带 Basic 的请求、带错误 `Origin` 的合法测试写请求 | 无会话 `401 AUTH_REQUIRED`；错密码 `401 INVALID_PASSWORD`；正确登录并进入受保护页，Cookie 属性为 Secure、HttpOnly、SameSite=Strict，退出 `204` 后受保护页回到登录；Basic 正常，跨源写入 `403 CROSS_ORIGIN` | `E02/` 保存状态/错误码与去值后的 Cookie 属性。关闭额外会话，重新为后续用例登录 |
| E03 真实 Agent 注册 | E01/E02、Host 镜像中的系统级 Compose v2。从空 Applications 点 **Register host** 打开注册对话框。生成 `e2e-a` 令牌，用 **Copy token** 传到本轮文件，按命令模板填写本轮参数并启动 Linux Agent。分别读 Hosts UI 和 `GET /hosts/{id}` | 令牌响应 `201` 且有到期时间，复制给出反馈，复制内容可用于注册。命令包含 Server 地址、公开 CA、状态目录及令牌文件参数，界面指出 Online 和 Ready 两项就绪条件。Agent 日志出现一个 Host ID，Host 达到 `online/ready/active`，OS=`linux`、架构与 Host 一致（本例为 `arm64`）、当前 Agent 终端能力出现，`lastSeen` 继续更新 | `E03/` 保存 Host JSON、Agent 注册和 heartbeat 侧证。保留 Agent 和状态，按下一用例处理令牌并清空测试剪贴板 |
| E04 注册重放和鉴权 | E03 令牌有效期内，用状态卷中本轮的 `enrollment.csr`，另生成测试 CSR。调用 `POST /api/v1/agent/enroll`。另用错令牌，或令一个未兑换令牌自然到期后使用。用 Agent CLI 分别从独立空状态目录提交错令牌和已领取令牌。以管理员访问 Agent 专用 heartbeat 路径，使用 Agent 客户端证书访问管理路由 | 同 token+同公钥 `201` 且 Host ID 和证书指纹相同；另一公钥 `409 TOKEN_USED`；错值/到期 `401 INVALID_ENROLLMENT_TOKEN`。CLI 两次退出码均为 1，分别提示生成新令牌和使用原 Agent 状态目录，输出无令牌。管理员凭据单独访问 Agent 路由 `401 AGENT_CERTIFICATE_REQUIRED`；Agent 证书单独访问管理路由 `401 AUTH_REQUIRED` | `E04/` 保存状态码、Host 数量和指纹。CSR 重放正文在本轮私有目录中处理，清理多余测试 key 和令牌文件 |
| E05 Host 管理与资源 | E03 Online/Ready。Hosts 列表进入详情，Edit host 把标签改为 `{"lane":"e2e"}`，设为 Maintenance；Catalog 试选它，API 对该 Host 请求新安装。恢复 Active，并用 API 验证省略标签和 `{}` 清空、非法状态/空标签键。A01 后在 Maintenance 验证已有应用可执行 Stop/Start | 标签原样显示，整体替换并持久，省略保留；维护 Host UI 不可选，API `409 HOST_MAINTENANCE`。非法写返回 `422` 和对应问题码。现有实例操作仍可用。Host `/stats` 与 `/system/status`、`/system/resources` 有正确计数、容量和可用样本（容量基准见[拓扑](#拓扑与环境准备)），Host 的 `/instances` 归属正确 | `E05/` 保存管理状态前后 JSON、UI 目标选项、资源样本和归属。恢复 Active，清空测试 labels |

E04 可用 `jq -n --rawfile token "$run_root/enrollment-token" --rawfile csr "$csr" '{token:($token|rtrimstr("\n")),csr:$csr,name:"e2e-a"}'` 构造正文。用 `openssl ecparam -name prime256v1 -genkey -noout -out "$run_root/other-csr.key"` 和 `openssl req -new -key "$run_root/other-csr.key" -subj /CN=e2e-other -out "$run_root/other.csr"` 生成第二个测试请求。自然过期只需提早生成独立令牌，超过 `expiresAt` 后验证。TLS 客户端证书可在 Agent 容器内从 `identity.json` 提取 `certificate`，配合同一状态目录的 `agent-key.pem`，仅在该容器内运行 curl。[CSR 校验](../internal/server/pki.go) · [注册 API](../internal/server/hosts.go)

### Catalog 与 Marketplace

| 用例 | 前置、数据与入口 | 通过判据 | 取证与清理 |
| --- | --- | --- | --- |
| M01 内置 Catalog 与校验 | E01。搜索 Whoami，清空和搜索无命中。API 查 `GET /api/v1/apps/whoami`，用 `POST /api/v1/apps/validate` 分别校验原 Whoami、Probe 和带越权字段的 Compose | UI 与 API 都出现内置 Whoami `1.0.0`，搜索结果正确。两个有效包 `200 valid=true`，坏包 `422 INVALID_PACKAGE`。校验前后 Catalog、实例及项目无变化 | `M01/` 保存 Catalog、校验问题码和资源对照。删除临时无效文件 |
| M02 file 来源、ref 与来源身份 | fixture A。UI 添加 `$file_url`，Ref `fixture-a`，再以 A 完整 commit 注册一个来源。在各来源行点 **Browse packages** 并搜索 Whoami，再点 **All packages**。负例用 `same`、不存在的 ref、含 HTTPS userinfo 的地址。用 API 按来源/版本查询同 ID Whoami | 两条正确来源都到 A，短 tag 保存为 `refs/tags/fixture-a`，commit 固定。来源内搜索只显示该来源的 Whoami，全量 Catalog 可见两个 Git 来源和内置 Whoami。`same` 报有歧义，`refs/heads/same` 可用。不存在的 ref `422 MARKETPLACE_IMPORT_FAILED`，不支持的 URL `422 INVALID_REPOSITORY_URL`。Git 详情遗漏版本 `400 VERSION_REQUIRED`，错误组合 `404 APP_NOT_FOUND`；内置和 Git 来源的不同默认值可见 | `M02/` 保存来源 ID、规范化 ref、commit 和校验响应。保留一个 pin A 的 file 来源供 F05/F06，移除其余临时来源 |
| M03 私有 HTTPS | E01 与 smart HTTPS fixture，helper 先读错密码。UI 添加 `$https_url`，Ref 留空；用 API 核对来源列表。切换为正确测试密码后从 UI 重试 | 错密码 UI 显示 Git 鉴权错误，API 等价为 `422 MARKETPLACE_IMPORT_FAILED`，来源无记录，测试口令无回显。正确密码添加 `201`，来源在 A，Catalog 可按来源辨认。`git http-backend` 实际收到 upload-pack | `M03/` 保存错误/成功响应、两次列表和 fixture 的脱敏日志，保留正确凭据和来源给 A04/M05 |
| M04 私有 SSH | 本轮 sshd 容器的只读仓库、专用 key 和 known_hosts。UI 输入 `$ssh_url` 添加，移除后再输入 `$scp_url` 添加。需要验证错误 key 时生成同轮未授权 key，暂换 SSH 配置的 IdentityFile，或用同一来源的 Sync 验证 | 两种写法都经真实 sshd 拉取 A，来源列表保存所填写法。未授权 key 拒绝，失败诊断不包含密钥或原始远端输出；恢复 key 后可再次同步 | `M04/` 保存 URL、commit、成功/失败状态和 sshd 脱敏片段，移除 SSH 来源，sshd 容器和密钥仅供本轮 |
| M05 同步、并发和坏快照 | A04 已从 HTTPS A 安装 Probe。提交 B，UI Sync。再提交坏快照，以 `hold-sync` 门槛并发发两次 Sync。在第一请求挂起时查询 Catalog，再释放门槛。提交修复 C 并同步 | B 更新来源 commit 和可选包版本。阻塞期间仍读到 B；并发第二请求 `409 MARKETPLACE_SYNC_IN_PROGRESS`；第一请求校验失败 `422 MARKETPLACE_SYNC_FAILED`，`commit`、`syncedAt`、包仍为 B，`syncError` 更新。修复后 commit 到 C 且错误清除。已安装 A 实例始终保留其版本、响应和 Release | `M05/` 保存 A/B/坏/C SHA、两次响应、同步前/中/后快照和 A 实例探测。移除门槛文件，保留修复后的 fixture |
| M06 移除来源 | M05、Probe 仍由 A Release 运行。UI Remove HTTPS 来源并确认，对比 `GET /marketplaces`、Catalog 和固定 file 来源。用已移除来源的 ID 请求包详情/安装 | 删除 `204`，已移除来源和包从列表消失，旧来源查包/新安装返回 `404 APP_NOT_FOUND`。其他来源可用，Probe 仍响应，A04 后半段可继续改配置/重启 | `M06/` 保存删除响应、列表和 Probe HTTP，固定 file 来源留待 F05/F06 |
| M07 确认安装快照 | 打开来自可移动 ref 的安装表单，记录 commit A，填写 Host、实例 ID、普通值和 Secret。保持表单打开，在另一页同步同版本且配置默认值改变的 B，再提交旧表单 | 安装返回 `409 CATALOG_SNAPSHOT_CHANGED`，没有实例或 Operation。点 **Review updated package** 才显示 B，仍适用的普通值保留，对应 B 的默认值更新，Secret 需重新输入。再次确认返回 `202`，最终 Operation 成功，Host 内 HTTP 返回 B 的内容 | `M07/` 保存 A/B commit、两次安装 HTTP 状态、无旧实例及新实例的 HTTP 和配置证明。卸载本轮实例 |

M05 使用 `POST /api/v1/marketplaces/$source_id/sync`。创建 `$fixture/hold-sync` 前清掉本轮旧的 `sync-entered` 标志。后台启动第一次请求，观察新的 `sync-entered` 后在 25 秒内读取快照并发第二次请求，记下 HTTP 状态，移除 `hold-sync`，最后等待第一次请求。若门槛没命中，记录夹具失败并重跑，避免把两次串行响应当成并发已验证。M02 的 SHA-256 可在本机 Git 支持时追加同样的文件夹具，以 `git init --object-format=sha256` 生成完整 64 位 SHA，验证选中相同格式而无需远端。

M05 可在修复前用原状态重启 Server，核对 B 快照、`syncedAt` 和 `syncError` 仍在，再登录执行修复同步。也可在 B 阶段短暂替换 `git-client-password` 发一次失败同步，核对鉴权错误同样保留 B，然后恢复测试密码。

- **M01/M05 校验变体。** 在独立夹具中分别使用同时含 `Packages` 和 `packages` 的索引，以及仅当目标端口变量与已发布的同协议端口冲突时才能匹配探测的包。工作区 `validate --json` 应退出 1 并指明问题位置；同步相同内容时保留上一份可用快照。
- **M02/M05/M06 列表重读变体。** 仅对写入成功后紧接的来源列表 GET 注入 503。确认新增来源仍可见、同步保留已确认的 commit、移除的来源不再可操作。解除注入并点 **Retry**，核对列表与 Server 一致。另记录故障注入，不能将模拟的 503 记成 Git 故障。
- **M05 同步回执乱序。** 在同一成功快照上依次制造两次原因不同的失败。仅延迟第一次 422 到达浏览器的时间，等另一页面完成第二次同步，在原页面同步另一来源以重读列表，再放行第一次 422，并对紧接的列表 GET 注入 503。另测先读到第一次失败再收到第二次 422 的顺序。两种情况下都应显示较大 `syncRevision` 对应的错误，保留上次成功的 commit。记录两份回执、列表和故障注入；解除注入后核对 **Retry** 结果。
- **M02–M04 Gitlink 变体。** 在本轮夹具的不同 ref 中，分别用 `git update-index --add --replace --cacheinfo "160000,$test_oid,$gitlink_path"` 把根索引、包文件或其祖先目录替换为指向测试 commit 的 Gitlink。提交已暂存的索引，不重新 `git add`。把测试 ref 更新到本轮 `$fixture/market.git`，若走 SSH 则同步更新 sshd 容器中的 `ssh-market.git` 副本。用 `git ls-tree` 确认相应副本中的模式 `160000`。导入时，根索引和包文件应报告不是普通文件，祖先则应报告该路径不是目录；均为 `422 MARKETPLACE_IMPORT_FAILED`，无新来源。
- **M03 缺失凭据变体。** 保持同一个 HTTPS 源和 CA，在独立测试 Server 配置中不设置 helper，再添加相同 ref。确认 TLS 成功、源在无 Authorization 时返回 `401`，Duckyard 返回 `422 MARKETPLACE_IMPORT_FAILED` 及 Git 鉴权诊断，不注册来源。错误凭据变体应在挑战后向源发送 Authorization、仍返回 `401`；取证只记录凭据有无及校验结果，不记录值。

### App 生命周期与观察

| 用例 | 前置、数据与入口 | 通过判据 | 取证与清理 |
| --- | --- | --- | --- |
| A01 真实安装和放置 | A Host Online/Ready。Catalog 选择内置 Whoami `1.0.0`、A、唯一 ID 和 `HOSTNAME=who-a-$run`、`HOST_PORT=$who_port`。进入实例 Overview、Host 详情和 **View operation**。 | `202` 最终 `succeeded`，实例 `running/healthy`，选中 Host 的一个 `web` 容器已运行，Host 内 GET `200` 且含 `who-a-$run`。Applications 搜索/Running、Host 实例列表和 Operation 事件一致。实例 Overview 和 Host 详情的 **Published ports** 均显示 `127.0.0.1:$who_port` 到 `web:80/tcp`。实例页标明回环地址属于目标 Host，提示转发，并提供 **Copy port bindings** | `A01/` 保存安装回执和 UI、Instance/Operation/Events、Compose 服务和端口、Host HTTP。保留 Whoami 到 A06 |
| A02 幂等、配置和拒绝 | A01。重发原 body 和安装键，再用同键改正文。UI Configuration 放弃一次草稿，然后保存 `HOSTNAME=who-b-$run`。API 测旧 revision、改 immutable `APP_PORT`、`HOST_PORT` 非整数或空补丁 | 同键原正文返回原 Operation，项目唯一；同键异正文 `409 IDEMPOTENCY_CONFLICT`。保存走 `apply_config` 并成功，revision +1，Release ID 更新，Host HTTP `200` 含 `who-b-$run`。旧 revision `409 REVISION_CONFLICT`；不可变字段 `422 IMMUTABLE_CONFIG`；类型错误 `422 CONFIG_VALIDATION_FAILED`；空补丁 `422 INVALID_CONFIG_REQUEST` | `A02/` 保存回执、错误码、旧/新修订号、HTTP 和项目列表。保留新配置 |
| A03 停止、停止态配置、启动、重启 | A02，依次点 Stop，在停止态把 `HOSTNAME` 改为 `who-c-$run`，然后 Start、Restart。在 stopped 时用 API 试 Restart | Stop `succeeded`，期望/观测 stopped，端口不通，Applications 的 Stopped 筛选可见。停止态 Restart `409 INSTANCE_STOPPED`。停止态 PATCH `succeeded` 且不启动容器；Start 和 Restart 均 `succeeded`，HTTP `200` 含 `who-c-$run`，Restart 的 `StartedAt` 或 Engine 事件变化 | `A03/` 分操作保存状态、UI、项目列表、前后启动时间与端口请求。保持运行 |
| A04 Git Release、Secret 和存储 | M03 的 A。UI 从 HTTPS 来源安装 Probe `1.0.0`，传 `RUN_MARKER=$run`、唯一端口和仅用于测试的 `API_SECRET`。在 M05/M06 后再改 `MESSAGE` 和重启；可另走 API 更新一份由 LF/CRLF 两行组成的测试 Secret | 安装 `succeeded`，`/` 返回初始 message 和 sentinel，两个服务运行。同步和移除以后，旧实例仍可改 `MESSAGE`，新响应包含新值及原 sentinel。实例 GET 仅列 `configuredSecrets` 的键，响应、API/ UI 日志与 Operation 证据不含测试 Secret，输出启动行含 `[redacted]`。多行变体各非空片段均被遮蔽 | `A04/` 保存安装时 sourceId/commit（Catalog API）、Instance 版本、Release 和 revision、前后 HTTP 与安全日志。Probe 留给终端、故障与卸载 |
| A05 日志、资源与事件流 | A04 运行。UI Logs 用 50/100/200、Refresh 与 Auto-refresh，Overview 刷新 Resources 和查看任务。API 同时读 `logs?tail=1`、`tail=0`、`stats`、`/operations?instanceId=…`，以及 `logs?follow=true` 和 Operation SSE。Host 内请求 Probe `/emit` 生成日志 | UI/JSON/SSE 看到 `web` 的标记，`tail=0` 返回 `400 INVALID_LOG_TAIL`。日志 SSE 在新标记出现后收到 `event: log`；操作 SSE `event: operation` 的终态后关闭。以浏览器 Cookie 开的日志流在退出后关闭，独立 Basic 流可继续直到主动取消。资源数值或缺项符合采样语义，健康和任务独立呈现 | `A05/` 保存裁剪 SSE、API 与 UI、Host `/emit`。结束测试流并重新登录 |
| A06 卸载与保留 | Whoami、Probe 和故障实例已完成其他用例。UI **Uninstall app** 后先 Cancel，复核无任务，再确认；API 对另一实例 DELETE。另试 `?purge=true`、已卸载实例 Start 与复用原实例 ID | `purge` `422 INVALID_ACTION`。正常卸载 `202→succeeded`，全局和 Host 列表移除，按 ID 查询 `uninstalled` 且历史保留。无项目容器与网络，端口连接失败，Probe 原 sentinel 在原目录。已卸载实例 Start `409 INSTANCE_UNINSTALLED`，新安装复用 ID `409 INSTANCE_EXISTS` | `A06/` 保存卸载回执/历史、列表差异、容器/网络空结果、连接退出码和保留数据。全轮验收后按[重跑与清理](#重跑与清理)删除本轮资源 |
| A07 托管启动与普通重启 | 目标 Host 宣告 `managedStartupSupported`。从 Catalog 安装[托管启动测试包](#托管启动测试包)。确认 `db` 的健康检查为 `starting` 且下游尚未启动。先创建 `allow-migration` 和 `finish-migration`，再创建 `db-ready`。安装成功后在原实例执行 Restart | `db` 就绪后初始化才开始，`setup` 和 `migrate` 均以 0 退出并显示 `completed`。Host 内请求 `/` 返回 200 及预期 message 和本轮 sentinel。Restart 后常驻服务重新启动，两个初始化容器的 ID、启动时间及各自的一条记录保持一致，HTTP 恢复 | `A07/` 保存来源 commit、安装和重启 Operation、门槛前后的 Engine 与服务状态、初始化日志行数及 HTTP。按正常入口卸载 |
| A08 沿用已卸载实例的数据 | 在 [dind Host](#dind-host) 上执行，Host 宣告 `dataInheritanceSupported`。从固定的 file 来源依次在同一 Host 安装 Probe 实例 X、A、B，使用三个新 ID 和不同的 `RUN_MARKER`。每次传入仅用于测试的 `API_SECRET`，将 `HOST_PORT` 设置为 Host 中的空闲端口。先正常安装并卸载 X，从卸载结果点 **Reinstall with retained data**，选择版本并确认沿用数据后安装 A。卸载 A 后查询 `GET /api/v1/hosts/{id}/retained-data?packageId=e2e-probe`，用另一个新 ID 直接提交 `inheritDataFrom` 为 X 的安装请求，再从 A 沿用数据安装 B | 卸载结果的链接带入原包与 Host。安装表单预选已验证可沿用的 X。A 和 B 安装成功且 `/` 返回 X 写入的 sentinel，各自的 `data/data/sentinel` 内容与 X 相同，直接来源部署下的 `data/` 已移走。A 卸载后，候选列表包括 A 且排除 X，显式选择 X 返回 `409 INHERIT_SOURCE_CLAIMED`，`detail` 指明 A | `A08/` 保存表单中的选择、安装和卸载的 Operation、候选列表、拒绝响应、三个 `deploymentId`、Host HTTP、sentinel 及目录检查。按正常入口卸载 B |

A01/A03 的一次性容器变体在专用 Host 给运行中的测试项目添加一个已退出的 `docker compose run` 容器，以及一个不在包定义中的孤立容器。确认两者仍被 `docker compose ps --all` 列出，但不会改变应用的 `running/healthy`，也不会阻止 Stop 或 Start 的正常验证。保存项目容器清单、实例状态和重新启动后的 HTTP 结果。卸载前只移除孤立容器，保留一次性容器交给卸载清理。

A01 的长命令变体使用带 HTTP 健康检查的测试包，令多个已声明服务分别使用较长的普通命令参数，使 `docker compose ps --all --no-trunc --format json` 的输出超过 256 KiB。安装仍须到达 `succeeded` 并上报 `running/healthy`。核对项目服务、端口、发布服务的实际 HTTP 响应，并用实例终端目标接口核对运行服务的完整容器 ID。只记录原状态输出的字节数，不保存全量命令或标签。

A02 的并发配置变体在 Web 保留一个草稿，另用 API 或另一标签页更新同一实例的配置并等待成功。确认旧表单显示已修改字段的当前值、保留草稿，且不能直接提交。选择 **Keep edits on revision …** 后不产生新 Operation；再次提交时使用新修订号，补丁不包含未编辑的字段。

A02 另在原端口前加一个零、修改显示名，用另一页更换端口。复核后提交的补丁只能包含显示名，访问新端口仍能读到新显示名。

A04 在来源同步和移除后，分别核对实例 **Deployment** 与实例详情 API 的来源、完整 commit 仍匹配安装时的 A；配置更新后再核对一次。

A05/A06 在 **Applications → Operation history** 找到已卸载的实例，从应用名进入详情再打开 **Operation history**。核对仅含该实例、按受理时间倒序，重试成功之前的失败诊断与原 Operation 终态事件一致。记录请求过滤条件和对应 Operation ID。

A07 的能力变体使用独立 Host。按 E04 用测试令牌和 P-256 CSR 先单独注册，保留私钥和注册结果，不启动 Agent。确认 `lastSeen` 为空，Catalog 列表和详情的 `requiresManagedStartup` 均为 true；安装表单提示缺少能力，直接提交 API 返回 `409 AGENT_UPGRADE_REQUIRED`，无实例和 Operation。保持表单打开，在令牌有效期内用同一把 PKCS#8 私钥（专用状态目录的 `agent-key.pem`，0600）和令牌启动 Agent。确认重放注册得到原 Host ID，收到支持托管启动的心跳后再完成安装。

A07 的副本变体在专用项目中为无发布端口的常驻服务增加一个受管副本，停止其中一个。确认其余副本仍运行，实例为 `degraded/unhealthy`，详情显示未就绪副本的状态；恢复全部副本后再次检查。一次性容器不能作为副本证据。

A05 的乱序变体用 `stop_agent` 暂停本轮 Agent，以本轮 Host 的 mTLS 身份领取新任务。打开 SSE，确认收到 `claimed` 且流仍打开。向 `/api/v1/agent/operations/{id}/events` 先发送 `applying`，再发送同代次且从未上报的 `pulling_images`、重复的 `applying`，最后发送 `checking_health`。四次均返回 `204`；中途 GET 保持 `applying`，最后前进至 `checking_health`；JSON 和 SSE 只出现一次 `applying`，不包含迟到的 `pulling_images`。恢复 Agent 接续该任务，确认同一条 SSE 收到终态后关闭。仅保存请求阶段、代次和响应，不保存 Host 私钥。

A05 的已有回退变体先在旧 Server 上向已领取的操作发送 `applying`、`preparing`，确认当前为 `preparing`，但历史保留 `applying`。保留本轮私有状态目录及 CA，换用受验 Server。重发 `applying` 或首次上报 `pulling_images` 均应返回 `204`，操作及历史原样保留；首次上报 `checking_health` 才继续推进。恢复 Agent 完成同一个操作。

A08 的并行认领变体在常规安装和定向重装各打开一份指向同一来源的表单，再由另一安装先认领。两份旧表单均应在 `409 INHERIT_SOURCE_CLAIMED` 后显示接替实例、刷新候选并保留输入。常规表单可以改选或清空选择，定向表单只接受原来源。

A08 的目录缺失变体只用本轮专用测试实例。Stop 后把已有哨兵的声明式存储子目录临时改名并设置退出时还原，提交配置。期望 `AGENT_STORAGE_ERROR`，没有新空目录，修订号和原 Release 不变。还原目录后按原修订重提，配置成功且未启动；Start 后 HTTP 返回新配置和原哨兵。

对正在执行的 Probe，可使用 `curl --no-buffer --max-time 60` 读取 `logs?follow=true&tail=5` 并另发 `/emit`，测试结束主动关闭。对 Operation 用 `-H 'Accept: text/event-stream'`。UI 的 **Logs** 和任务页实际轮询 JSON。[日志和任务 API](api.md#实例和生命周期) · [服务端遥测](../internal/server/telemetry.go) · [Web 实例页](../duckyard-web/src/instances.tsx)

### 真实终端

| 用例 | 前置、数据与入口 | 通过判据 | 取证与清理 |
| --- | --- | --- | --- |
| T01 多服务 TTY 和 shell | A04 Probe Online/Ready。**Terminal** 从 `web`/`worker` 选 `worker`，先 **Auto**，再选 **bash**。运行 `id -u`、`id -g` 和 `stty size`；改浏览器尺寸、粘贴命令、运行 `sleep 20` 并 Ctrl+C，再执行标记命令。检查 fixture 的 startup/history 标记 | Auto 报实际 `/bin/sh`，手选 Bash 报实际 Bash 路径；UID/GID 均 10001，窗口变化反映到 PTY，粘贴、Ctrl+C 和后续输入有效。Bash 启动文件和 hook 未产生 `/tmp/e2e-unwanted-startup`，退出未生成指定历史。浏览器断开后重新连接是新 session | `T01/` 保存非敏感终端截图、WS 状态/帧类型、尺寸、所选服务与容器完整 ID。退出每次会话，删除意外测试标志并定位错误 |
| T02 断开、权限和回收 | T01。每个子项重新 Connect。分别测试 `exit 7`、Disconnect、关闭页面、管理员退出、Agent/Server 重启、已有终端时从另一页面 Restart 实例。API 对 Basic 或错误 Origin 提交 session；保留旧容器目标，配置更新重建后用旧代次/ID 创建会话 | 每次断开关联的两个 Docker exec 均停止。正常退出显示 code 7；只断终端时 App 主进程继续提供 HTTP，实例重启后恢复 HTTP。Basic 创建为 `401`，跨源拒绝，旧目标 `409 CONTAINER_REPLACED` 并提示刷新。新目标可再次登录连接 | `T02/` 保存会话列表、Docker `exec_create`/inspect 的安全字段、App 启动时间和请求。恢复 Agent/Server，退出临时会话 |
| T03 不可用、Degraded 与候选路径 | 用已装 Whoami 试 Auto/手选 `sh`。Probe 的 `worker` 创建 `/tmp/e2e-degraded` 并等待其 Docker health 失败；停 Agent、停 App 或触发 F03 时查询 targets。候选路径变体验证下列镜像 | Whoami 显示无 shell 或指定 shell 不可用；Degraded 实例仍列运行容器并可连。离线、Engine 不可用、无运行容器分别显示对应状态。每个单路径镜像的 Auto 和对应手选都显示实际路径，选择不存在的候选组得到可解释错误。`bash-sh` 变体的 Bash 启动时输出 locale 警告，Auto、`sh` 和 `bash` 仍能连接并执行命令 | `T03/` 保存 targets JSON、实际路径、界面错误、worker 健康、App 请求；删除健康标志，恢复 Agent/实例，卸载变体 |

T03 的候选镜像可在同一 `image/Dockerfile` 追加下列 stage。用 `docker build --label "duckyard-e2e=$run" --build-arg "BASE=$base_digest" --build-arg "SHELL_VARIANT=$variant" --target shell-variant -t "duckyard-e2e/worker-$variant:1.0.0" "$fixture/image"` 构建 `bash`、`ash` 和 `busybox`。在创建 A 前为每种复制一份 Probe 包并用唯一 App ID，把 `worker` 镜像换为对应标签，加入 Marketplace 索引。每次安装用独立端口和 ID。T03 的 unsupported 分支需要确实缺少相应协议信号的旧 Agent 构建，当前构建不能产生该条件。

```dockerfile
FROM worker AS shell-variant
ARG SHELL_VARIANT
USER root
RUN rm -f /bin/sh /usr/bin/sh /bin/ash \
    && case "$SHELL_VARIANT" in \
      bash) : ;; \
      ash) rm -f /bin/bash /usr/bin/bash && ln -s /bin/busybox /bin/ash ;; \
      busybox) rm -f /bin/bash /usr/bin/bash && mkdir -p /busybox \
        && ln -s /bin/busybox /busybox/sh ;; \
      *) exit 1 ;; \
    esac
USER 10001:10001
```

`bash-sh` 变体须基于 glibc。把下列内容另存为 `image/shell-locale.Dockerfile`，不要并入共用的 `image/Dockerfile`，以免其他构建也须提供该基础镜像。按下面的命令构建 `duckyard-e2e/worker-bash-sh:1.0.0`，同样复制一份 Probe 包使用它。先用 `docker run --rm duckyard-e2e/worker-bash-sh:1.0.0 sh -c :` 确认 stderr 有 `setlocale: LC_ALL: cannot change locale`，保存为前置证据。终端不显示就绪前的 shell 输出，所以界面上看不到这条警告。

```dockerfile
ARG GLIBC_BASE
FROM $GLIBC_BASE
RUN groupadd -g 10001 e2e \
    && useradd -m -u 10001 -g e2e e2e \
    && printf '%s\n' 'touch /tmp/e2e-unwanted-startup' > /home/e2e/.bashrc \
    && cp /home/e2e/.bashrc /home/e2e/.bash_profile \
    && cp /home/e2e/.bashrc /home/e2e/startup.sh \
    && ln -sf bash /bin/sh
ENV HOME=/home/e2e BASH_ENV=/home/e2e/startup.sh ENV=/home/e2e/startup.sh \
    HISTFILE=/tmp/e2e-unwanted-history PROMPT_COMMAND="touch /tmp/e2e-unwanted-startup" \
    LC_ALL=en_US.UTF-8
USER 10001:10001
CMD ["python3", "-c", "import time; time.sleep(86400)"]
```

```bash
glibc_tag=python:3.12-slim
docker pull "$glibc_tag"
glibc_digest=$(docker image inspect --format '{{index .RepoDigests 0}}' "$glibc_tag")
printf '%s\n' "$glibc_digest" >"$run_root/evidence/shell-locale-base.txt"
docker build --label "duckyard-e2e=$run" -f "$fixture/image/shell-locale.Dockerfile" \
  --build-arg "GLIBC_BASE=$glibc_digest" -t duckyard-e2e/worker-bash-sh:1.0.0 "$fixture/image"
```

在 T02 开启会话前记录 Engine 事件的开始时间，按 `label=com.docker.compose.project=$project`、`event=exec_create` 录制。用容器完整 ID、会话 ID 和时间窗找出 guard 与 TTY 两个 exec。事件 `Action` 含终端会话 ID，因而可以排除同一容器中的健康检查 exec。可按下面模板取单个 exec 的指定字段。正常退出时同时核对 TTY 的退出码。只归档用例自己的 exec 证据。

```bash
# 事后用 --since / --until 限定连接时间窗，记录相关 exec ID。
docker events --since "$since_utc" --until "$until_utc" \
  --filter "label=com.docker.compose.project=$project" --filter event=exec_create \
  --format '{{json .}}'
hrun curl --silent --show-error --unix-socket /var/run/docker.sock \
  "http://localhost/exec/$exec_id/json" | jq '{ID,ContainerID,Running,ExitCode}'
```

会话自然过期可延长到 12 小时单独运行。反向代理部署另验证 Host/Origin、WSS upgrade 与 Agent mTLS，默认 Mac 直连拓扑不经过代理。[终端契约](api/instance-terminal.md) · [Docker exec](../internal/agent/terminal_docker.go)

### 失败与恢复

| 用例 | 前置、数据与入口 | 通过判据 | 取证与清理 |
| --- | --- | --- | --- |
| F01 Agent 离线、排队与重连 | A01/A04 已运行。停本轮 Agent，等待 Host Offline。查看 Applications 的 **Needs attention**。用 Catalog 选仍 Active 的 A 发新安装，打开实例概览和 **View operation**，向同一 pending 实例再发一个变更。用原状态重新启动 Agent | 超过 20s 阈值看到 Offline，对应实例进入 attention 筛选，现有 App 仍 HTTP 200，UI 显示上次上报数据。新任务保持 `queued`，两个页面显示目标 Host 离线及 **View target Host**，重复变更 `409 OPERATION_IN_PROGRESS`。重连以原 Host ID 到 Online/Ready，执行原 Operation 到 `succeeded`，在原引擎创建项目，真实端口响应正确 | `F01/` 保存 lastSeen、队列前后、Agent 日志、Compose 和两个 App 响应。卸载临时实例并保留主实例 |
| F02 Server 重启与回执补报 | A04，原状态目录。先在 Agent 停止时排一条任务，关闭 Server 并直接请求 App，再启动 Server/Agent。第二轮使用下述健康门槛让已经领取的操作在 Server 停机时完成，并在 Server 恢复前重启 Agent | Server 停机时应用继续响应，原 CA、Host ID、快照、历史和队列保留，旧浏览器 Cookie 需要重新登录。原 queued 操作最终执行。第二轮在 Agent 状态中有 `completed` 且未上报的原回执；重连后原 Operation `succeeded`，无额外的容器重启或重复项目 | `F02/` 保存两个 Operation ID、原 CA 指纹、队列/快照、回执白名单字段、响应与 StartedAt。原配置恢复，移除健康标志 |
| F03 Docker 不可用 | 在 [dind Host](#dind-host) 上执行，dockerd 运行、Agent 在线。用 `bstop_engine` 停止 dockerd，等 Host 状态；提交新安装，再用 `bstart_engine` 启动 | heartbeat 继续更新，Host `online/not_ready`，`runtimeDetail=docker_unavailable`；稳定 NotReady 后新任务留在 `queued`。Engine 恢复后 Agent Ready、原任务成功并有真实 HTTP。停 Engine 时现有容器样本单独记录 | `F03/` 保存 dockerd 进程状态、runtimeDetail、队列、Container 与 HTTP。恢复 dockerd，卸载临时实例 |
| F04 端口占用与真实绑定冲突 | Whoami 持有 `$who_port`。在 Catalog 选 A 安装 Whoami，确认表单列出 `$who_port/tcp` 已被原实例占用；用另一实例 ID 和另一个 HOSTNAME 提交同一端口。停止原实例后重试。在 Agent 容器内新建本轮专用空目录 `$empty_dir`，用 `docker exec -d "$agent_ctr"` 运行 `python3 -m http.server "$free_port" --bind 127.0.0.1 --directory "$empty_dir"`，以第二实例 ID 安装到 `$free_port`。终态后结束该进程并对新实例点 **Start** | 两次提交都同步返回 `409 PORT_CONFLICT`，`detail` 指明原实例，不创建实例和 Operation，原实例停止期间端口仍保留。外部进程占用时 Operation `failed/PORT_CONFLICT`，清理后失败项目无容器，外部进程的响应不变。进程结束后新实例 Start 成功，GET 显示新的 HOSTNAME，旧失败 Operation 保留 | `F04/` 保存两次 409 响应、Engine 项目/端口、外部进程 PID 与两个 HTTP 标记。卸载第二实例，确认外部进程已退出，清理本轮空目录，再启动原实例 |
| F05 HTTP 健康失败与配置回滚 | 固定 A 来源。在新端口以 `HEALTH_MODE=bad` 安装 Probe，验证 503。另在已运行 Probe 的配置页提交新标记、替换 Secret 和 `HEALTH_MODE=bad`。回滚后打开 **View operation** 查看失败原因，再返回同一实例点 **Continue editing failed configuration**，恢复 `HEALTH_MODE=ok` 后重新提交。最后给健康实例设置数据目录内 `fail-health` 标志，收到 503 后再提交一次 `HEALTH_MODE=bad` 的配置，终态后移除标志 | 初装 `failed/HEALTH_CHECK_FAILED`，`failure` 指明探测的服务、`http_probe_failed` 和日志摘要；Compose 清理后无容器、端口不通，保留声明数据。运行态 PATCH 失败后旧 revision/Release、实例响应和 `healthy` 恢复。继续编辑时保留新标记与失败的健康选项，Secret 输入为空。修正健康选项重试成功，修订号增加，HTTP 和原 sentinel 恢复。运行期标志导致 `observedState=running,health=unhealthy`，旧 Operation 仍 `succeeded`。标志存在时提交的配置以 `HEALTH_CHECK_FAILED` 失败而非 `ROLLBACK_FAILED`，原 revision 和运行中的容器恢复；清标志后健康恢复，此后无新 Operation | `F05/` 保存 503、终态、当前修订、容器/网络、回滚后 200 和 sentinel。清标志、卸载初装失败实例，保留主 Probe |
| F06 Compose 失败、卸载重试 | 安装现成的 `e2e-fail-exec` 包，使用预置镜像和独立端口。另给一个可清理的已成功实例，暂将 journal `runtime.generation` 对应的 Compose 文件原子移动到同目录测试名，提交正常 DELETE。失败后还原文件，再发 DELETE | 缺少容器可执行文件触发 `failed/COMPOSE_FAILED`，清理项目容器与网络。故障卸载 `failed/COMPOSE_FAILED`，实例与历史仍可查，且原应用仍响应。还原后第二次使用新 Operation，`succeeded`，端口关闭、项目清理、历史保留 | `F06/` 保存诊断、两个卸载 ID 和前后 Engine/HTTP 状态。以退出 trap 还原准确的 recipe 路径，保存证据时略过配置文件内容。卸载失败安装实例 |
| F07 已领取操作中断 | 主 Probe 的数据目录放 `slow-stop`，先清除旧 `stopping`。提交 Restart，在状态目录观察同一 `operationId` 的持久 `applying` 与新 `stopping` 标志，立即停本轮 Agent，再用原状态重启。另可在 `checking_health` 门槛做一次中断，用健康文件有界释放 | 命中 `applying` 时终态 `failed/RESTART_UNCERTAIN`，恢复不重新发 Compose restart；保留 Engine 的实际状态，检查后显式恢复。命中 `checking_health` 时重启 Agent 后接续验证，释放门槛后同一操作能成功，无重复 restart。未观察到指定阶段的运行缺少此场景的证据 | `F07/` 保存 journal 精简字段、同一 Operation ID、Engine 事件与 HTTP。删 `slow-stop`/`stopping`/`fail-health`，必要时按实际状态执行明确的新 Start/Restart，验证 200 |
| F08 托管初始化失败与中断恢复 | 在新实例安装[托管启动测试包](#托管启动测试包)。`db` 运行后只创建 `db-ready`，等失败进入终态。在原实例创建 `allow-migration`，提交 Start，按下述门槛中断 Agent 后接续 | 安装 `failed`，`failure` 标明 `migrate`、`applying`、`exit_nonzero`、退出码 17，诊断包含 `fixture migration denied`。`setup` 为 `completed`，`migrate` 为 `failed`，`web` 未启动。恢复后同一 Start Operation 成功，`setup.log` 仍一行，`migrate.log` 共两行。成功的重试容器未因 Agent 中断重新启动，真实 HTTP 返回预期内容 | `F08/` 保存两条 Operation、失败诊断、门槛前后 Agent 和 Engine 状态、初始化计数及 HTTP。恢复测试 Agent 后按正常入口卸载，并在两项用例均完成后移除独立来源 |

F02、F07、F08 可通过以下模板只读取指定部署的回执字段。journal 的 `runtime.generation` 同样可留作 F06 选择文件的依据。

```bash
journal_status() {
  hrun python3 -c '
import json, sys
record = json.load(open(sys.argv[1])).get(sys.argv[2], {})
op = record.get("operation", {})
print(json.dumps({
    "operationId": op.get("operationId"), "phase": op.get("phase"),
    "reported": op.get("reported", False), "hasResult": op.get("result") is not None,
    "recipeGeneration": (record.get("runtime") or {}).get("generation"),
}))' "$agent_state/deployments.json" "$1"
}
```

- **F02 回执门槛**。停止 Probe，创建 `data/data/fail-health`，提交 Start。等 Engine 容器启动、HTTP 503 且指定 Operation 进入 `checking_health`，立即停止本轮 Server 并确认进程退出。移除标志以便在验证窗口内得到 200。等 `completed`、`hasResult=true` 且 `reported=false`，记录容器 ID/StartedAt，再停 Agent。依次启动原 Server 和原 Agent，验证补报前后 StartedAt 一致。断连阶段停止/启动操作要明确使用本轮 PID 和单元。
- **F05 并发配置变体**。在打开失败草稿之前，用另一标签页成功应用新配置。确认 **Continue editing failed configuration** 仍恢复非敏感编辑，Secret 输入为空；使用 A02 的复核步骤时提交最新修订且保留另一页未被草稿修改的值。
- **F05 无健康信号变体**。用无 HTTP 探测、无 Docker 健康检查的包，分别安装稳定运行的实例，以及在 `checking_health` 中从 Engine 首次进入运行态起不到一秒便以退出码 3 退出、随后持续崩溃重启的实例。第一条应 `succeeded` 并报告 `running/unknown`；第二条应 `failed/HEALTH_CHECK_FAILED`，诊断包含服务、`exit_nonzero`、退出码 3 和退出日志，且项目已清理。保存 Engine 的启动、退出与重启时间、注入时的操作阶段及终态。
- **F06 镜像拉取变体**。可另用 fixture 源新增包，镜像改为 `127.0.0.1:<Host 空闲端口>/e2e/missing:1.0.0`。通过 Catalog 安装，验证 `failed/IMAGE_PULL_FAILED`、Compose 项目无容器，卸载失败实例。拉取先于 Compose up。
- **F06 启动错误归属**。对缺少可执行文件的夹具，若清理前只有一个受管服务报告容器启动错误，核对 Operation 和终态事件保留该服务、`applying` 及脱敏诊断。不以一次性或孤立容器的错误归因。
- **F05 仅观察到重启**。若连续运行态采样之间容器 ID 或启动时间变化，直至超时仍未观察到退出码，核对 `checking_health / timeout` 及对应服务，不推断退出码。记录采样和 Engine 事件，不把只观察到退出的运行当成该变体。
- **F08 失败结果恢复**。另用带门槛的迁移脚本，在 Agent 中断后释放门槛让迁移以 23 退出，再令其依赖不健康。恢复原 Agent，确认同一 Operation 保留迁移失败和退出码、执行次数不变。新 Start 须重新满足依赖后才重试。
- **F06 残留容器变体**。在待卸载实例的项目中分别留一个已退出和一个仍运行的 `docker compose run` 容器，再发一次 DELETE，应 `succeeded`；复核两容器、项目网络和应用端口均已清理，声明数据仍在。另留一个非一次性的孤立容器时，DELETE 应 `failed/UNINSTALL_INCOMPLETE` 且不删除它；只删除本轮创建的孤立容器，再 DELETE 应成功。
- **F06 自动删除冲突变体**。若无法稳定触发真实竞态，可在本轮 Agent 容器的私有 `PATH` 中用临时 Docker 包装器，只对目标容器完整 ID 的首次 `container rm --force` 模拟 `removal of container <id> is already in progress`，其余调用交给真实 Docker。确认后续重试确实调用 Engine，且同一个 DELETE 成功，项目容器和网络均为空。将模拟冲突与自然出现的 Engine 错误分别取证。
- **F07 中断门槛**。用同一脚本短间隔观察标记与过滤后的 journal 并停止 Agent 容器，避免逐条命令的往返占满 8 秒窗口。重新启动前确认 journal 没有完成回执；以同一项目的 Docker 事件和 StartedAt 验证未再次执行。若验证时序落在其他阶段，保存实际状态再重跑此用例。对于 `ROLLBACK_FAILED` 的扩展验证，可让 F05 候选 Release 换空闲端口且报 503，此时用本轮故障容器占用旧端口，阻断恢复旧 Recipe。只在两个端口的实际占用得到确认后断言 `ROLLBACK_FAILED`，随后移除故障容器并验证原 Release 可恢复。
- **F08 中断门槛**。确认同一个 Start 的 journal 处于 `applying`，`migrate.log` 已写入第二行，`migrate` 容器仍在运行。记录其 ID 和 `StartedAt`，用 `docker kill --signal=SIGKILL "$agent_ctr"` 中断本轮 Agent。确认原容器退出、迁移容器仍在运行，执行 `docker rm -v "$agent_ctr"` 后用 `start_agent` 和原状态卷启动 Agent。原 Host 恢复 Online/Ready 后创建 `finish-migration`，等待原 Operation 的终态。核对迁移容器 ID、启动时间、退出码及任务计数；若中断前后任何门槛未命中，另起实例重跑。

Docker 停机后的已领取任务依据实际注入点检查结果，只有稳定 NotReady 时的新任务确定等待领取。[状态与排障](operations.md#监控和排障) · [Agent 恢复与回滚](../internal/agent/operations.go) · [Agent 领取与补报](../internal/agent/agent.go)

### 多 Host 和 Linux 安装入口

| 用例 | 前置、数据与入口 | 通过判据 | 取证与清理 |
| --- | --- | --- | --- |
| H01 两台真实 Host 与身份隔离 | 按 [dind Host](#dind-host) 准备 B，B 使用自己的 Engine、Agent 状态、令牌和 ID，连接同一 Mac Server。用 `stop_agent` 暂停 A Agent，提交 A 任务；B 无待办时用其 mTLS 调用领取和提交 A 结果；对 A 操作做 HEAD。再恢复 A，分别安装给 A/B 的实例，两个引擎可用相同端口 | B 的 GET `/agent/operations/next?wait=1s` 返回 `204`，B 对 A 的结果提交 `404 NOT_FOUND`；A 的 HEAD 返回 `405` 且任务未领取。恢复后各自实际领到自己的任务，每个项目在另一 Engine 不存在，HTTP 响应能区分 A/B。UI Host 实例视图归属一致，系统计数与在线资源聚合符合状态 | `H01/` 保存两个 Host 的容器名和 Engine ID、Host ID、API 结果、交叉项目列表和 HTTP。分别卸载，停止 B 的 Agent，再删除 B 的 dind 容器及其卷 |
| D01 仓库提供的 systemd 部署 | 按 [systemd machine](#systemd-machine) 新建本轮 machine，PID 1 为 systemd，Agent/Server 用 Linux 架构构建。在 machine 内按运维安装两个真实服务单元、用户、Web/Catalog 及状态路径，执行 `systemd-analyze verify`。Server 监听 machine 回环 HTTPS，Mac 经 OrbStack 转发访问；通过 UI 安装 Whoami 并执行卸载。分别停/启服务，另测试 `Restart=on-failure` | 两个单元成功加载，Server 可通过 `LoadCredential` 使用测试密码，Agent 服务用户通过 `docker` 组访问 socket 并找到系统级 Compose v2。日志、身份和状态保留，健康端点及 Whoami HTTP 正常，卸载后项目清除。显式故障退出后在单元的 `RestartSec` 与启动预算内服务恢复。自定义 TLS 子项使用 `--tls-cert`/`--tls-key` 和测试签发链，确认管理员/Agent 验证服务端后，Agent 仍用原 Server CA 签发身份 | `D01/` 保存 verify/status/show/journal 白名单、浏览器操作、Operation、machine Engine 与 HTTP。停止/禁用本轮服务，删除本轮 machine，清理测试 CA |
| D02 仓库提供的 Server 镜像与 Compose | 按 [systemd machine](#systemd-machine) 新建本轮 machine，在 machine 内用受验提交执行 `docker build -t duckyard-server:e2e .`，或拉取该提交对应的 `sha-<短哈希>` 镜像并记录 digest。按运维的 Docker Compose 步骤准备密码文件和 `.env`，`DUCKYARD_IMAGE` 指向该镜像，发布到 machine 回环。Agent 按 D01 的 systemd 单元安装在同一 machine，指向 `https://localhost:8443`。通过 UI 安装 Whoami 并卸载。另添加一个 HTTPS 和一个 SSH Marketplace 来源，SSH 使用 `compose.override.yaml` 挂载的配置。执行 `docker compose restart`、`docker compose down` 后再 `up -d` | 容器以 UID `10001` 运行并变为 `healthy`，`docker compose cp` 取出的 CA 可让 Agent 和浏览器验证服务端。Whoami 安装、HTTP 和卸载与 D01 一致。两个 Marketplace 来源同步成功。`down`/`up` 后登录、Host 身份、实例与来源保留。修改 `DUCKYARD_TLS_NAMES` 并重建容器后，新名称出现在服务端证书的 SAN 中 | `D02/` 保存镜像 ID 或 digest、`docker compose ps`/`logs` 白名单、证书 SAN、Operation、machine Engine 与 HTTP。`docker compose down -v` 删除本轮状态卷，清理本轮镜像并删除 machine |

H01 的 B mTLS 请求在 B 内执行，证书/私钥留在各自 Host 内。对 A 的结果提交用 `POST /api/v1/agent/operations/$op/complete`，正文 `{"deploymentGeneration":<A的代次>,"success":true}`。针对测试数据还可发送一次相同代次的已完成结果，期望 `204`、无重复完成事件；旧代次 `409 STALE_GENERATION`。测试态证书应配合 B 内的 `--cacert /etc/duckyard-e2e-ca.crt`，避免读出私钥。

D01、D02 的 Server 监听 machine 回环 8443，OrbStack 把它转发到 Mac 的 `127.0.0.1:8443`。浏览器打开 `https://localhost:8443` 前，用 `lsof -nP -iTCP:8443 -sTCP:LISTEN` 确认 Mac 上的监听进程是 OrbStack，并在本轮 NSS profile 导入对应 CA。打开 Restart 测试时，可用 `mrun sudo -n systemctl kill --kill-whom=main --signal=SIGKILL duckyard-agent.service` 触发，Server 单元同理。自定义 TLS 测试签发证书应包含浏览器及 Agent 实际访问名，私钥放到单元用户可读的专用 `/etc/duckyard/` 路径。在 `server.env` 配置 `DUCKYARD_TLS_CERT` 和 `DUCKYARD_TLS_KEY`，Agent 的 `--ca` 切换到该签发链，保留原 Agent 身份。验证正式单元时分别记录 `User`、`StateDirectory`、`ProtectHome`、`SupplementaryGroups` 和 `NRestarts`。[systemd 安装与路径](operations.md#systemd) · [Server 单元](../deploy/systemd/duckyard-server.service) · [Agent 单元](../deploy/systemd/duckyard-agent.service)

D02 的 SSH 来源用本轮 sshd 镜像在 machine 的引擎中提供只读副本，授权方式同 [SSH 认证 fixture](#ssh-认证-fixture)。用 `docker save "$sshd_image" | mdocker load` 导入并启动容器，再用 `mdocker network connect --alias git-ssh.d02 <网络> <容器>` 接入 Server 容器所在的 Compose 网络。`known_hosts` 按 `git-ssh.d02` 记录该容器的 `/etc/ssh/ssh_host_ed25519_key.pub`，SSH 配置经 `compose.override.yaml` 挂载并启用 `StrictHostKeyChecking yes`。sshd 容器重建后重新获取主机公钥。

D02 的 HTTPS 来源同样在 machine 的引擎中提供。用 `python:3.12-alpine` 容器运行 [HTTPS 认证 fixture](#https-认证-fixture) 的副本，安装 `git` 和 `git-daemon`（Alpine 的 `git http-backend` 在后者中）。副本监听 `0.0.0.0`，并给 Git 响应补 `Content-Length`，因为 Server 镜像中的 Git 使用 OpenSSL 3，会把未发送 `close_notify` 的连接结束当作错误。证书由本轮测试 CA 为 `git-https.d02` 签发，容器以该别名接入同一 Compose 网络。`DUCKYARD_MARKETPLACE_GIT_CONFIG` 只对该 URL 设置 `sslCAInfo` 和读取挂载口令文件的 credential helper，这些文件同样由 UID `10001` 所有。`docker compose down` 会删除该网络，因此先把两个 fixture 容器移出网络，`up -d` 后再接入。[Docker Compose 部署](operations.md#docker-compose)

## 重跑与清理

1. 时序中断或重启测试须保留原 Server 私有状态、Agent 状态卷（dind Host 为其 xfs 状态）和 CA。重跑普通失败用例前，查询原 `operationId`、实例与 Compose Project，判断写请求是否已落盘。只有安装请求具备文档化的幂等键重放。失败安装用原实例 Start，失败配置读取当前 revision，失败卸载用原实例 DELETE。想重跑全流程时用新 run/machine/ID。
2. 先结束终端与 SSE，解除本轮注入并恢复 Agent/Docker。对本轮每个已登记实例走正常卸载，逐个保存 Operation、容器/网络空结果、端口关闭，按用例确认数据保留。清理仅属于本轮的 Git 来源。对仍有残留的失败用例记录具体项目和容器，再只清理核实标签或名称匹配的资源。
3. 用 `stop_agent` 停本轮 Agent，dind Host 用 `bstop_agent`。确认 PID 的命令和运行目录后向本轮 Server、Git fixture 及专用浏览器发送退出信号，确认监听释放。浏览器测试 CA 随其专用 profile 清理。
4. 用 `docker ps -a`、`docker volume ls` 和 `docker image ls` 加 `--filter label=duckyard-e2e=$run` 列出本轮资源，核对后用 `docker rm -f -v` 删除 Agent 容器、sshd 容器和 dind 容器及其匿名卷，再删除状态卷和本轮构建的 `$host_image`、`$sshd_image`、`duckyard-e2e/probe`、`duckyard-e2e/worker*` 镜像。对照 `images-before.txt` 删除本轮新拉取且没有容器使用的镜像。本轮构建留下的 BuildKit 缓存用 `docker buildx du --verbose` 找出记录 ID，逐个执行 `docker buildx prune -f --filter id=<ID>`，仍被其他记录依赖的在依赖记录删除后重试。确认本轮 Compose Project 在默认引擎上没有容器和网络，不执行全量 `prune`。跑过 D01、D02 时按 [systemd machine](#systemd-machine) 删除 machine。保留脱敏 `evidence/`，按本轮私有路径清除 fixture、口令、证书私钥和状态。

## 按改动选择用例

按[验证改动](../CONTRIBUTING.md#验证改动)选择用例时，逐项记录变更、直接和间接受影响的用户流程、选择的用例 ID 及理由。接口、共享模型、包渲染、Agent 队列、部署和运行环境的变化要沿调用链检查其下游；同时纳入能复现本轮修复的用例。

变更影响托管启动、依赖判定或初始化恢复时，选取 A07、F08，并检查普通安装和 Agent 领取契约是否受影响。修改 Agent 的 Compose 或恢复逻辑时，把生命周期、遥测、终端和故障用例纳入影响分析。OrbStack、默认引擎、Host 镜像、Engine 或 Compose 版本改变时，重新核对环境及运行时证据。

交接保留本轮选择理由、实跑结果与沿用的证据。

## 当前验收记录

判定所需的证据（命令或 UI 动作、退出码或 HTTP 状态、目标环境）写在本表，`var/` 下被 Git 忽略的完整证据只作补充。

下表各用例均于 2026-12-14 在受验提交上实跑通过：源码为该提交的 `git archive`，运行编号 `20261213234721-32f7`，脱敏证据在 `var/e2e/20261213234721-32f7/evidence/<用例>/`，环境细节见 [2026-12-14 OrbStack 全量验收](#2026-12-14-orbstack-全量验收)。除 D01、D02 外，Server 运行在 macOS 回环。环境列中，**主 Host** 指 OrbStack 2.2.5 默认引擎（Docker Engine 29.8.2，aarch64）上的 Agent 容器，**dind Host** 指同一引擎上 privileged 容器内的 Docker Engine 29.5.2 与 Agent，**machine** 指该用例新建的 isolated OrbStack machine（Ubuntu 24.04、systemd 255.4-1ubuntu8.19、Docker Engine 29.10.2、Compose 2.39.4）。

| 用例 | 最近通过的提交 | 环境 | 结果与证据 |
| --- | --- | --- | --- |
| E01 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。Mac 与引擎主机网络中的容器访问 `/healthz` 均返回 `{"status":"ok"}`，首页与静态资源 200；不带 CA 时 `curl exit 60`，Firefox 显示 `SEC_ERROR_UNKNOWN_ISSUER`；服务端证书 SAN 含 `host.orb.internal`。 |
| E02 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。无会话 `401 AUTH_REQUIRED`，错误密码 `401 INVALID_PASSWORD`；Cookie `__Host-duckyard` 带 Secure、HttpOnly 和 SameSite=Strict；退出返回 `204` 并回到登录页；Basic 认证 200；跨源写入与登录 `403 CROSS_ORIGIN`。 |
| E03 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。注册对话框创建令牌 `201` 并显示到期时间；**Copy token** 显示 Copied，剪贴板内容即令牌并用于注册；命令含 Server、CA、状态目录和令牌文件参数，界面提示 Online 与 Ready；Host 为 `online/ready/active`、`linux/arm64`，带终端能力，lastSeen 持续更新。 |
| E04 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。同令牌同 CSR 重放 `201`，Host ID 与证书指纹不变；另一公钥 `409 TOKEN_USED`；错误令牌与自然到期的令牌 `401 INVALID_ENROLLMENT_TOKEN`；CLI 两次退出 1，分别提示换新令牌和沿用原状态目录，输出不含令牌；管理员访问 Agent 路由 `401 AGENT_CERTIFICATE_REQUIRED`，Agent 证书访问管理路由 `401 AUTH_REQUIRED`；Host 仍为 1 台。 |
| E05 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。界面保存标签 `{"lane":"e2e"}` 与 Maintenance；重新加载的安装表单禁用该 Host 并标注 Maintenance，API 新安装 `409 HOST_MAINTENANCE` 且无新任务；维护中已有实例 Stop/Start 成功，随后恢复 Active。省略标签时保留、`{}` 清空，非法状态与空标签键 `422`。Host 资源与 Agent 容器内的 `nproc --all`、`MemTotal`、`df` 一致。 |
| M01 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。界面搜索 Whoami，无命中时显示 No matching packages 与 Clear search；详情为 builtin 1.0.0；Whoami、Probe 校验 200 且 `valid=true`，`privileged` 包 `422 INVALID_PACKAGE`；校验前后 Catalog、实例与项目不变。 |
| M02 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。界面以 tag 和完整 commit 添加 file 来源均 `201`，tag 保存为 `refs/tags/fixture-a`，两者都在 A；按来源浏览只见该来源的包；歧义名 `same` 返回 422，`refs/heads/same` 可用；缺失 ref `422 MARKETPLACE_IMPORT_FAILED`，带 userinfo 的 URL `422 INVALID_REPOSITORY_URL`；缺版本 `400 VERSION_REQUIRED`，错误组合 `404 APP_NOT_FOUND`。 |
| M03 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。错误口令时界面显示 Git 鉴权错误，API `422 MARKETPLACE_IMPORT_FAILED`，不建来源、不回显口令，fixture 记录 401；正确口令 `201` 且 Catalog 列出该来源的包，`info/refs` 与 `git-upload-pack` 均 200。 |
| M04 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。`ssh://` 与 scp 写法经 sshd 容器均 `201`，列表保存所填写法；撤销授权后同步 `422 MARKETPLACE_SYNC_FAILED`，诊断不含密钥与远端输出；恢复授权后同步 200，sshd 记录公钥登录。 |
| M05 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。界面 Sync 到 B 返回 200，Probe 为 1.1.0；`hold-sync` 挂起时 Catalog 仍为 B，并发的第二个请求 `409 MARKETPLACE_SYNC_IN_PROGRESS`，第一个请求 `422 MARKETPLACE_SYNC_FAILED`，commit、syncedAt 与包仍为 B，syncError 更新；修复为 C 后 200 且错误清除；已装 A 的实例版本、Release 与响应不变。 |
| M06 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。界面移除 HTTPS 来源 `204`，列表与 Catalog 不再含其包；按旧来源查询包和新安装均 `404 APP_NOT_FOUND`；固定 file 来源可用，Probe 继续响应，随后改配置与重启成功。 |
| M07 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。从可移动 ref `refs/heads/m07` 的 commit A 打开表单，填写 Host、实例 ID、端口、标记和 Secret；另一页同步到同版本、`MESSAGE` 默认改为 `probe-b` 的 B 后提交旧表单，返回 `409 CATALOG_SNAPSHOT_CHANGED`，实例 404，Operation 数不变；点 **Review updated package** 后才显示 B，Host、ID、端口与标记保留，`MESSAGE` 为 `probe-b`，Secret 清空并提示重填；再次提交 `202→succeeded`，实例来源为 B，HTTP 返回 `probe-b` 与表单标记。 |
| A01 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。从 Catalog 安装内置 Whoami `202→succeeded`，实例 `running/healthy`，项目只有一个 web 容器，绑定 `127.0.0.1:18081->80/tcp`，Host 内 GET 200 并返回本轮名称；Overview 显示端口、回环转发提示与 **Copy port bindings**，**View operation** 可达；Running 筛选、Host 详情的 Published ports 与实例列表一致。 |
| A02 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。同幂等键同正文返回原 Operation，项目唯一；同键异正文 `409 IDEMPOTENCY_CONFLICT`；界面放弃草稿后保存，`apply_config` 成功，revision 1→2，Release 更新，HTTP 返回新名称；旧 revision `409 REVISION_CONFLICT`，改 `APP_PORT` `422 IMMUTABLE_CONFIG`，非整数 `422 CONFIG_VALIDATION_FAILED`，空补丁 `422 INVALID_CONFIG_REQUEST`。 |
| A03 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。界面 Stop 后为 `stopped/stopped`，端口 `curl exit 7`，Stopped 筛选可见；停止态 Restart `409 INSTANCE_STOPPED`；停止态改配置成功且不启动容器；Start 后 HTTP 200 并返回新名称；Restart 成功且 StartedAt 改变。 |
| A04 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。从 HTTPS 来源 A 安装 Probe 1.0.0，`/` 返回 `probe-a` 与 sentinel，两服务运行；来源同步或移除后实例来源仍为 A，API 与 Deployment 区块显示完整 commit；界面改 `MESSAGE` 并重启后返回新值与原 sentinel；`configuredSecrets` 只列键名，日志中 Secret 为 `[redacted]`，LF 与 CRLF 分隔的多行 Secret 均被遮蔽，证据中无明文。 |
| A05 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。界面日志 50/100/200 行、Refresh 与 Auto-refresh 均可见新写入的标记，Overview 资源刷新 200；API `tail=1` 返回一行，`tail=0` 返回 `400 INVALID_LOG_TAIL`；日志 SSE 收到 `event: log`；Operation SSE（`/operations/{id}/events`）推送 6 个事件后关闭；Cookie 日志流在退出登录后关闭，Basic 流持续到客户端取消。 |
| A06 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。`?purge=true` 返回 `422 INVALID_ACTION`；界面 **Uninstall app** 先 Cancel，无 DELETE 请求、任务数不变，再确认 `202→succeeded`；API DELETE Probe `202`，Location 指向 Operation，随后 `succeeded`；全局与 Host 列表均移除，按 ID 查询为 `uninstalled` 且历史保留；两项目无容器和网络，端口 `HTTP 000 curl exit 7`；Probe 原目录仍为普通目录，sentinel 为本轮标记；已卸载实例 Start `409 INSTANCE_UNINSTALLED`，复用 ID 安装 `409 INSTANCE_EXISTS`。 |
| A07 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。Host 宣告 `managedStartupSupported`；界面添加托管启动 file 来源（commit `29c8ccbe5710`）后从 Catalog 安装；门槛前只有 `db` 容器且健康为 `starting`；先建 `allow-migration`、`finish-migration` 再建 `db-ready` 后安装成功，`setup`、`migrate` 退出 0 并显示 `completed`，HTTP 200 返回 `probe-a` 与本轮 sentinel，两份初始化日志各一行；Restart 后 `db`、`web` 的 StartedAt 改变，两个初始化容器的 ID、StartedAt 与日志行数不变，HTTP 恢复。 |
| A08 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，dind Host | 通过。Agent 状态在 `xfs /dev/loop0`，Host 宣告 `dataInheritanceSupported`。X 安装后卸载，结果页的 **Reinstall with retained data** 带入 `reuseFrom=X`、原 Host 与 `e2e-probe`，表单锁定 `e2e-b` 并预选 X；A 安装 `202→succeeded`，`/` 返回 X 写入的 sentinel，A 的 `data/data/sentinel` 与 X 相同，X 的 `data/` 已移走；A 卸载后候选只含 A，直接指定 X 返回 `409 INHERIT_SOURCE_CLAIMED`，`detail` 指明 A；B 沿用 A 成功，sentinel 仍为 X 的值，A 的 `data/` 已移走。 |
| F01 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。停 Agent 后，Host 在最后一次心跳约 21 秒后变为离线，应用仍 200，Needs attention 含两个实例；离线时界面安装 `202` 并保持 `queued`，实例页与任务页显示 **The target Host is offline.** 与 **View target Host**；重复变更 `409 OPERATION_IN_PROGRESS`；以原状态重启后同一 Host ID 为 `online/ready`，原任务 `succeeded`，端口响应正确。 |
| F02 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。Agent 停止时排队，再停 Server，停机期间应用 200；重启后 CA、Host ID、来源快照与历史保留，旧 Cookie 401，排队任务在 Agent 恢复后 `succeeded`。第二轮在 `checking_health` 且 HTTP 503 时停 Server，Agent 本地为 `completed`、有结果且未上报；恢复后原 Operation 补报 `succeeded`，web 容器 ID 与 StartedAt 不变，无重复项目。 |
| F03 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，dind Host | 通过。停止 dockerd 后 Agent 仍运行、心跳继续，Host 为 `online/not_ready`、`docker_unavailable`；稳定 NotReady 时新安装保持 `queued`；恢复后 Ready，排队任务 `succeeded` 且 HTTP 200。停机期间现有容器随 dockerd 停止，恢复后按重启策略启动。 |
| F04 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。安装表单列出 18081/tcp 已被原实例占用；同端口提交两次（含原实例停止时）同步返回 `409 PORT_CONFLICT` 并指明原实例，不建实例和任务；端口被外部进程占用时 Operation `failed/PORT_CONFLICT`，失败项目无容器，外部响应不变；进程结束后新实例 Start 成功并返回新名称，失败任务保留。 |
| F05 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。新端口以 `HEALTH_MODE=bad` 安装时候选 `/health` 为 503，`failed/HEALTH_CHECK_FAILED`，`failure` 为 `web`、`checking_health`、`http_probe_failed` 并带日志摘要，Compose 清理后无容器网络、端口不通，sentinel 保留。运行中实例在界面提交新标记、替换 Secret 并设 `bad`，候选 503 后回滚，revision 4、Release、`healthy` 与含原 sentinel 的 200 恢复；同一页面经 **View operation** 查看 `HEALTH_CHECK_FAILED` 后返回，**Continue editing failed configuration** 保留新标记与 `bad`，Secret 为空；改回 `ok` 重提成功，revision 5，HTTP 返回新标记和原 sentinel。运行期 `fail-health` 使实例 `running/unhealthy`，上次任务仍 `succeeded`；标志存在时提交 `bad` 以 `HEALTH_CHECK_FAILED` 失败而非 `ROLLBACK_FAILED`，revision 与容器恢复；清除标志后 `healthy`，无新 Operation。 |
| F06 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。`e2e-fail-exec` 安装 `failed/COMPOSE_FAILED`，`failure` 为 `web`、`applying`、`compose_failed`，诊断指出缺少容器内的可执行文件，项目无容器网络。可清理实例的 `compose-1.yaml` 原子改名后 DELETE `failed/COMPOSE_FAILED`，实例与历史可查，应用仍 200；还原后第二次 DELETE 为新 Operation 并 `succeeded`，端口 `curl exit 7`，项目无容器网络，历史保留。 |
| F07 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。Probe 放置 `slow-stop` 后提交 Restart，在 journal 为同一 Operation 的 `applying`、无结果且出现新 `stopping` 时停止 Agent；Engine 独立完成了这次 restart；以原状态重启 Agent 后 `failed/RESTART_UNCERTAIN`，恢复未再发 restart，容器 ID 与 StartedAt 不变，事件中每个服务只有一次 restart；移除标志后显式 Restart 成功，HTTP 200。 |
| F08 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。只创建 `db-ready` 时初装 `failed/HEALTH_CHECK_FAILED`，`failure` 为 `migrate`、`applying`、`exit_nonzero`、退出码 17，诊断含 `fixture migration denied`；`setup` 为 `completed`，`migrate` 为 `failed`，`web` 未创建。创建 `allow-migration` 后提交 Start，在 journal 为同一 Operation 的 `applying`、`migrate.log` 已写第 2 行且迁移容器运行时 `SIGKILL` Agent；`docker rm -v` 后以原状态卷启动，恢复 Online/Ready 后创建 `finish-migration`，同一 Start `succeeded`；迁移容器 ID 与 StartedAt 不变且退出 0，日志行数 1/2，HTTP 200。 |
| T01 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。worker 上 Auto 进入 `/bin/sh`，手选 bash 进入 `/bin/bash`，UID/GID 为 10001；窗口变化后 `stty size` 随之改变；Ctrl+C 中断前台命令；重连建立新会话；Chromium 粘贴 UTF-8 命令有效；无启动输出与 history 标记。 |
| T02 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host | 通过。`exit 7` 显示退出码 7，TTY exec 退出码为 7；断开、关闭页面、退出登录、终端中重启实例、停止 Agent、停止 Server 后，guard 与 TTY 两个 exec 均结束；应用 HTTP 与 StartedAt 不受影响；Agent 与 Server 以原状态恢复后可开新会话，CA 不变，旧 Cookie 401；Basic 创建会话 401，跨源 403，旧目标 `409 CONTAINER_REPLACED` 并提示刷新。 |
| T03 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host、dind Host | 通过。Whoami 的 Auto 提示无 shell，手选 sh 提示不可用；worker 不健康时实例为 `degraded/unhealthy`，仍列出容器并可连接；离线、无运行容器和 Docker 不可用（dind Host）分别显示 `host_offline`、`no_running_containers`、`runtime_unavailable` 及对应提示；bash、ash、busybox、bash-sh 变体的 Auto 与手选分别进入 `/bin/bash`、`/bin/ash`、`/busybox/sh`、`/bin/sh` 与 `/bin/bash`，不存在的候选给出不可用提示；bash-sh 变体启动时输出 locale 警告，仍能执行命令。 |
| H01 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，主 Host、dind Host | 通过。两台 Host 的 Engine ID 与 Host ID 不同。A 停止时提交的 A 任务保持 `queued`；B 的 mTLS `GET /agent/operations/next?wait=1s` 返回 204，提交 A 的结果返回 `404 NOT_FOUND`；以 A 的身份 HEAD 返回 `405` 和 `Allow: GET`，任务仍未领取；恢复 A 后由 A 执行成功。两台 Host 在同一端口 18094 分别返回 h01-a 与 h01-b，对端 Engine 均无对方项目的容器和网络；Host 实例 API 与界面 Host 页只列己方实例；两台在线时 CPU、内存、磁盘汇总等于在线 Host 之和，B 离线后只汇总 A。 |
| D01 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，machine | 通过。按 [systemd machine](#systemd-machine) 加 restore drop-in 后，两个正式单元 `systemd-analyze verify` 退出 0，Server 经 `LoadCredential` 使用测试密码，`ProtectSystem=strict`、`ProtectHome`、`PrivateTmp`、`NoNewPrivileges` 生效；Agent 经 `SupplementaryGroups=docker` 访问 `root:docker 660` 的 socket，找到系统级 Compose 2.39.4 并 Online/Ready。Mac 8443 由 OrbStack 监听，Firefox 经转发安装 Whoami `202→succeeded`，machine 内 HTTP 返回新名称；界面卸载成功，项目无容器网络，端口 `curl exit 7`。分别停启两个服务后 Host ID、身份、CA 与历史保留；`SIGKILL` 主进程后 `NRestarts` 0→1，3 秒内恢复。自定义 TLS 下管理员用测试链验证成功、原 CA `curl exit 60`，Agent 改用测试链后以同一 Host 重连，身份证书仍由 Server 自有 CA 签发。 |
| D02 | `a39e1ce4f6a1872bec6603c51a30f03410b28230` | 2026-12-14，machine | 通过。在 machine 内用受验提交的 `git archive` 执行 `docker build -t duckyard-server:e2e .`，镜像 `sha256:2c6300c00ef560716e5dc7e3ff52f0290a9f171bba0d943616ed2d53ac5d96ae`。仓库 Compose 发布到 machine 回环，容器以 UID 10001 运行并 `healthy`；`docker compose cp` 取出的 CA 供 Agent（D01 的正式单元，同样加 restore drop-in）与 Firefox 验证。Firefox 安装 Whoami `202→succeeded`，machine 内 HTTP 返回新名称。machine 内的 HTTPS 与 SSH Marketplace 来源均 `201` 并同步 200。`docker compose restart`、`down`/`up -d` 后登录 200，Host ID、运行中的实例、两个来源与 CA 指纹保留，两个来源重新同步 200；界面卸载成功，项目无容器网络，端口 `curl exit 7`。设置 `DUCKYARD_TLS_NAMES=d02.duckyard.test` 并重建后，服务端证书 SAN 含该名称，用 Compose 取出的 CA 验证通过；`down -v` 删除状态卷。 |

### 未提交工作区复核

2026-12-10，基于 `073d1a5e7e00aa7244ca89ebf5686e51f4d61929` 构建增强工作区。用 Firefox 连接真实 HTTPS Server，Linux Agent 运行在 Colima 0.10.3 独立 profile `duckyard-enhance-ai0fnxh5`（VZ、Ubuntu 24.04.4 aarch64、Docker Engine 29.5.2、已校验的系统级 Compose 2.39.4）。根据注册、安装、配置和数据沿用的差异复核以下变体。最近通过的提交和已评估基点仍以上表为准。

| 用例 | 本轮实测证据 |
| --- | --- |
| E03、E04（注册引导和 CLI 诊断） | 空 Applications 的 **Register host** 打开对话框，令牌 `201`。命令含 Server、CA、状态目录和令牌文件参数，界面指出 Online 和 Ready。真实 Linux Agent 达到 `online/ready`。错令牌和另一身份重用先后返回 HTTP 401 与 409，CLI 均退出 1，分别提示新令牌和原状态目录，无令牌回显。Host 数量仍为 1。 |
| A01（真实安装与访问提示） | 内置 Whoami 安装 `202`，Operation `succeeded`，VM 内一个 web 容器绑定 `127.0.0.1:19081→80/tcp`，GET 返回 HTTP 200 和 `Name: enhance-web-e2e`。浏览器显示目标 Host、回环转发提示和 **Copy port bindings** 按钮。 |
| F05（运行中配置失败与重试） | PATCH `202`，候选健康端点为 503，Operation `failed/HEALTH_CHECK_FAILED`。回滚恢复原 Release、revision 1 和 HTTP 200。继续编辑保留新标记与健康选项，清空 Secret。修正后重试 `202→succeeded`，revision 2，HTTP 200 且原 sentinel 保留。 |
| M07 | 打开 commit `4f78943aee4c7b4885dcaa965b662d707479c1b6` 的 Probe 1.0.0 表单，另一页同步到 `35258ace52c0a1e01fed7facc6c1226045169534`。旧表单提交返回 `409 CATALOG_SNAPSHOT_CHANGED`，实例查询 404。查看更新后保留 Host、实例 ID 和普通标记，使用 B 的默认值并重新输入 Secret。再次提交 `202→succeeded`，实际 GET 返回 200、`probe-b` 和原表单标记。 |
| A08（卸载结果入口） | 卸载 `202→succeeded`。从结果页进入重装，选择固定来源，安装表单预选原 Host 与已卸载实例。安装 `202→succeeded`，VM 内 GET 200，新目录及应用均读取原 sentinel，原数据目录已移走。 |
| A07 | 托管 Probe 的 Git commit 为 `7b18d367dd2a2c9be0879f9c76a7df32a1a50919`。DB 健康检查为 `starting` 时下游无容器。释放门槛后 `setup` 与 `migrate` 显示 `completed`，都以 0 退出且各写一行。安装和 Restart 均 `succeeded`。Restart 更新 db/web 启动时间，两个初始化容器的 ID、启动时间和记录数保持一致，重启前后 GET 都返回 200。 |
| F08 | 同一测试包初装 `failed`，浏览器显示 `migrate / applying / exit_nonzero`、退出码 17 和 `fixture migration denied`。setup 已完成，web 无容器。重试的 Start `op_c4c126df2ec905e2eebcf632d4af96a2b19211755b28c0a8` 在 `applying` 且迁移运行时用 `SIGKILL` 中断 Agent。恢复原 Agent 状态后释放门槛，同一 Operation `succeeded`。迁移容器 `c77660c608db` 的启动时间保持为 `2026-12-10T04:34:57.626224206Z`，最终退出 0。setup/migrate 日志分别 1/2 行，GET 200 并返回预期 sentinel。 |

本轮实例已卸载，各项目容器和网络为空，VM 内端口 19081–19086 均已关闭。专用 profile 和运行时磁盘已删除，Server 监听已释放。

E03 用输入框读取令牌，本轮未实测 E03 与 A01 的系统剪贴板写入，也未检查 E04 的同公钥重放、自然过期与鉴权隔离，A01 的筛选与跨页归属，F05 的初装失败与运行期健康故障，以及 A08 的第二次沿用和已领取来源拒绝。

### 第二轮未提交工作区复核

2026-12-10，基于 `073d1a5e7e00aa7244ca89ebf5686e51f4d61929` 构建增强工作区。测试使用 Firefox、真实 HTTPS Server 和 Colima 0.10.3 独立 profile `duckyard-r2-eszgkha6`（Ubuntu 24.04.4 aarch64、Docker Engine 29.5.2、校验发布 SHA-256 后安装的系统级 Compose 2.39.4）。以上通过提交和评估基点继续适用。

| 用例变体 | 本轮实测证据 |
| --- | --- |
| F04/F05 端口冲突下的配置排障往返 | 在 VM 用独立监听进程占用候选端口 19713。配置 PATCH `202`，真实 Operation `failed/PORT_CONFLICT`，原 Release、revision 1 和 HTTP 200 保留。进入 **View operation** 查看错误，从任务页返回同一实例后恢复候选名称和端口。修正端口后重试 `202→succeeded`，revision 2，HTTP 200 返回候选名称。 |
| F01 离线排队与重连 | 停本轮 Agent 并达到 Offline 阈值。原应用仍返回 HTTP 200，新安装 `202` 且保持 `queued`。实例概览和任务详情均显示 **The target Host is offline.**，**View target Host** 指向原 Host。恢复 Agent 原状态目录后 Host ID 相同，原 Operation `op_972e29c2dc1784eb41c03f8781910ee51a24b3f1bf9290cc` 到达 `succeeded`，新实例真实 HTTP 200。 |
| A08 并行认领 | 复用 Whoami 镜像并声明目录存储。另一安装先认领来源后，两个打开的表单均收到 `409 INHERIT_SOURCE_CLAIMED`，显示接替实例、刷新候选并保留输入。定向重装仍禁止提交。常规表单可以清空选择，改选后实际安装 `202→succeeded`，应用返回 HTTP 200，VM 数据目录保留第二个来源的 sentinel。 |

本轮未重新执行 F01 的 attention 筛选及重复变更，也未用实机重跑 F05 的健康故障变体。任务详情 HTTP 503、首次心跳前及 Docker 未就绪由浏览器替身覆盖。

### 2026-12-11 未提交工作区复核

基于 `6cd8de0dfc80ce6098bcfcda670d24e8c4a99988` 的工作区，使用本机 HTTPS Server、Colima 0.10.3 独占 profile `dycbaf3b`（VZ、Linux aarch64、Docker Engine 29.5.2、校验过的系统级 Compose 2.39.4）。以下是用例变体，不更新上表通过提交或评估基点。

| 用例变体 | 实测证据 |
| --- | --- |
| A01/A03/A06：一次性容器 | 内置 Whoami 安装成功且 VM HTTP 200。一次性容器仍在运行时，Stop `succeeded` 并上报 `stopped/unknown`，应用端口断开。单独停止该容器后，Start `succeeded` 且应用恢复 `running/healthy` 和 HTTP 200。一次性容器继续保留为 exited 时，PATCH 成功至 revision 2，Restart 成功。移除测试容器后正常卸载，项目容器和网络均为空。 |
| A02：并发修订 | Firefox 在 320px 视口登录并从 Catalog 安装 Whoami。保留显示名草稿，再通过独立 API 请求改显示名及端口；旧修订 PATCH 返回 `409 REVISION_CONFLICT`。界面同时显示草稿和当前名称，不允许直接提交。**Keep edits on revision 2** 不改变 Operation；**Apply configuration** 仅发送显示名和 revision 2。成功至 revision 3 后，另一请求设置的端口仍返回 HTTP 200，响应含草稿名称。卸载 `202→succeeded`。 |
| A01/A06：长命令 | 三个服务各包含 90 KiB 普通参数，真实项目的默认完整 `compose ps` 输出为 281,111 B。修复后的真实安装 `succeeded`，三个服务运行，实例 `running/healthy`，VM 的 `127.0.0.1:19582`（`web:80/tcp`）返回 HTTP 200 和 `compose-output-ready`；终端候选为三个运行服务，没有打开终端会话。加入已退出的 one-off 后，新心跳仍为 `running/healthy`。移除测试 one-off 后卸载成功、项目容器及网络均为空。 |

独立 Compose 夹具用 `ps --all --no-trunc` 比较新旧格式（281,246 B 和 893 B），确认完整容器 ID、服务、状态、健康、端口、退出码和 one-off 标签一致。实际环境未重做 F05 并发失败草稿、孤立容器变体和 Compose 5 验证；前两者由浏览器或 Go 替身覆盖。

### Compose 5 补充验收

2026-12-11，基于 `6cd8de0dfc80ce6098bcfcda670d24e8c4a99988` 的未提交工作区。使用独占 Colima 0.10.3 profile `dyd6e0f0`（Linux aarch64、Docker Engine 29.5.2）。在 Agent 实际使用的环境中执行 `docker compose version --short` 得 `5.5.0`；系统级插件来自 Docker Compose 发布资产，SHA-256 核对通过。此变体不替代上表的 Compose v2 记录。

| 用例变体 | 实测证据 |
| --- | --- |
| E03、A01–A03、A06 | 真实 Linux Agent 完成 HTTPS 注册并上报 `online/ready`。两服务测试包安装成功；重放同一幂等键返回原 Operation。运行态配置、Stop、停止态配置、Start、Restart 均 `succeeded`，修订从 1 增至 3。VM 回环 HTTP 响应依次为 `a → b → 无连接 → 无连接 → c → c`，Restart 后容器 `StartedAt` 改变。卸载 `202→succeeded`，实例退出列表，项目容器和网络为空，VM HTTP 返回 `curl: (7) Failed to connect`。 |
| T01、T02 | Chromium 使用管理员会话经真实 WSS 连接 `worker`。Auto 和手选 `sh` 均进入 `/bin/sh`（UID/GID `10001/10001`），`stty size` 随窗口从 `25×89` 变为 `29×112`。UTF-8 粘贴、Ctrl+C、主动断开、重连和 `exit 7` 通过。连接中执行 Restart，原会话收到 `deployment_changed` 并结束，任务成功。三次会话在 Engine 事件中各对应两个 exec，均确认 `Running:false`；正常 `exit 7` 的 TTY 退出码为 7。 |

本轮未覆盖完整 Compose 5 矩阵、托管初始化恢复、Bash/ash 候选、多 Host 隔离，或 Agent/Server 重启时的终端回收。专用 profile 和测试凭据已移除。

### Compose 5 托管恢复与终端回收

2026-12-11，基于 `6cd8de0dfc80ce6098bcfcda670d24e8c4a99988` 的未提交工作区。使用独占 Colima 0.10.3 profile `dy2bc4e7`（Linux arm64、Docker Engine 29.5.2），Agent 环境下 `docker compose version --short` 返回 `5.5.0`，系统级插件来自 Docker Compose 发布资产并通过 SHA-256 校验。托管测试包来自本轮独立 file Marketplace 的 commit `7028b0243a69ddb3dab11a734f033ec85e15a805`。不更新已验提交或评估基点。

| 用例变体 | 实测证据 |
| --- | --- |
| A07：托管初始化和普通重启 | DB 健康检查为 `starting` 时项目只有 DB。释放就绪门槛后，Engine 时间戳确认 `setup` 完成、`migrate` 完成、Web 启动的顺序；两项初始化退出码均为 0。安装和 Restart 均 `succeeded`，前后 HTTP 都为 200。Restart 改变 DB、Web 的 `StartedAt`，两个初始化容器的 ID、`StartedAt` 和日志行数 `1/1` 保持不变。 |
| F08：失败后中断并接续 | 初装 `failed/HEALTH_CHECK_FAILED`，诊断为 `migrate / applying / exit_nonzero`、退出码 17、`fixture migration denied`，未创建 Web 容器。重试 Start `op_5457c3caa4c162f728e54b81254b930e9c60501a0d3cf77f` 持久记录为 `applying` 且无结果、迁移容器正在运行且已写第 2 行时，对本轮 Agent 发 `SIGKILL`。用原状态重启后，原 Host 回到就绪；迁移容器 ID 和 `StartedAt` 未变。释放门槛后同一 Operation `succeeded`，迁移退出 0，初始化日志行数为 `1/2`，Web 返回 HTTP 200 和预期标记。 |
| T02：仅重启 Agent | Chromium 经真实 WSS 执行命令后停止原 Agent。旧会话收到 `agent_disconnected`，对应 guard 和 TTY 的 Engine `Running` 均从 true 变为 false。Server 持续健康，应用 HTTP 200，容器 ID 和 `StartedAt` 不变。用原 Agent 状态启动后收到原 Host 的新心跳，可建立新的终端会话。 |
| T02：仅重启 Server | 在真实终端运行时以 `SIGTERM` 停止 Server。旧会话收到 `server_closed`，两个 exec 的 `Running` 均从 true 变为 false，停机期间应用仍返回 HTTP 200，容器 ID 和 `StartedAt` 不变。用原状态启动后 CA 不变，旧 Cookie 返回 `401`；重新登录后原 Host 上报新心跳，新终端可执行命令并正常断开。 |

A07、F08 和终端实例均 `202→succeeded` 卸载；项目容器和网络为空，VM HTTP 返回 `curl: (7)`，数据哨兵仍在原目录。测试 Marketplace 已移除。

终端重启变体未覆盖对活跃会话的 `SIGKILL`、非 `sh` 候选或多 Host。F08 的 Agent `SIGKILL` 只针对正在执行的初始化任务。

### 本地 Git gitlink 导入

2026-12-11，通过真实本地 HTTPS Server 向 `/api/v1/marketplaces` 提交 `file:///` 测试来源。`git ls-tree` 确认三个测试位置都是 `160000 commit`。有效 ref 返回 `201`。gitlink 位于根索引或包文件位置时，返回 `422 MARKETPLACE_IMPORT_FAILED`，原因是 `must be a regular file in the Git commit`；位于包文件的父路径时，同一错误码指出该父路径 `must be a directory in the Git commit`。失败请求未注册来源，有效来源保持不变。

### Compose 5 强制中断、Bash/ash 与双 Host 隔离

2026-12-11，基于 `6cd8de0dfc80ce6098bcfcda670d24e8c4a99988` 的未提交工作区。两台独占 Colima 0.10.3 profile `dya175ca`（A）和 `dy1d4675`（B）均为 Linux arm64，分别运行 Docker Engine 29.5.2，Engine ID 不同。系统级 Compose 5.5.0 发布二进制通过 SHA-256 校验。不更新已验提交或评估基点。

| 用例变体 | 实测证据 |
| --- | --- |
| H01：任务、运行时和界面隔离 | A 停止处理任务时，使用 B 的 mTLS 身份领取得到 `204`，提交 A 的结果得到 `404 NOT_FOUND`。A 的 HEAD 得到 `405`（`Allow: GET`）；原任务始终 `queued`，恢复 A 后仍由原 Host 执行并成功。A、B 各装一份实例，分别在 VM 回环端口 `19882` 返回 `h01-a-retry`、`h01-b-retry`，对端 Engine 均无该项目的容器或网络。两个 Host API 与 Chromium 的 Host 详情都只列己方实例；在线 Host 为 1 或 2 时，分别汇总 2 或 4 个 CPU 核，内存和磁盘容量与在线项求和一致。 |
| T01/T03：显式 Bash 和 ash | Chromium 经真实 WSS 连接 A 的 `worker`，显式 `bash` 进入 `/bin/bash`，执行命令读得 `5.2.37(1)-release`；Bash 启动文件未写入测试标记。显式 `ash` 进入 `/bin/ash`，运行中的 shell 可执行文件为 `/bin/busybox`。两者执行 `id` 得 UID/GID `10001/10001`。 |
| T02：仅对活跃终端的 Agent 发 `SIGKILL` | 发信号前 guard 与 TTY 的 `Running` 均为 true。Agent 原进程退出后，浏览器收到 `agent_disconnected`，两 exec 均 `Running:false`；Server 健康，应用 HTTP 200、容器 ID 和 `StartedAt` 不变。用原状态启动 Agent 后，原 Host 上报新心跳，浏览器可开新会话。 |
| T02：仅对活跃终端的 Server 发 `SIGKILL` | 原 Server 进程退出，浏览器 WSS 无退出帧即关闭；两 exec 均由 `Running:true` 变为 `false`。停机期间应用 HTTP 200、容器 ID 和 `StartedAt` 不变。Server 以原状态启动后 CA 不变，旧 Cookie 得 `401`；重新登录后原 Host 上报新心跳，并可打开和正常关闭新的真实 ash 会话。 |

安装夹具首试缺少 `/bin/httpd`，操作 `HEALTH_CHECK_FAILED`；正常卸载后改用包含 HTTP 服务的临时镜像，以新实例 ID 复验通过。最终 A/B 卸载均 `succeeded`，各自 Engine 的项目容器和网络为空，两个 VM 的 `19882` 均返回 `curl: (7)`。

### 本地 HTTPS 与 SSH Git gitlink 导入

2026-12-11，用同一未提交工作区构建真实 Duckyard HTTPS Server，分别连接本机回环 smart HTTPS 和 OpenSSH Git 来源。Apple Git 2.50.1 的 `git ls-tree` 确认根索引、包文件和父路径三类测试条目均为 `160000 commit`。两种传输的有效 ref 均返回 `201`；触发 gitlink 的请求均返回 `422 MARKETPLACE_IMPORT_FAILED`。根索引和包文件的诊断为 `must be a regular file in the Git commit`，父路径的诊断指出具体路径 `must be a directory in the Git commit`。失败不注册来源，原有效来源和包仍在 Catalog。

| 传输 | 实测证据 |
| --- | --- |
| HTTPS | 本轮 CA 尚未受信时，有效 ref 被证书校验拒绝，Git 后端未收到请求；配置信任该 CA 且保持 `sslVerify=true` 后成功导入。`git http-backend` 实收 6 次引用查询和 9 次 `upload-pack` 请求。源是回环只读夹具，未测 Git 源账户鉴权。 |
| SSH | OpenSSH 10.5p1，使用独立测试 host/client key、`StrictHostKeyChecking=yes` 与 `IdentityAgent none`。回环 sshd 记录 9 次经公钥认证的 `git upload-pack` 会话。 |

### Compose 5 终端路径回退与自然到期

2026-12-11，基于 `6cd8de0dfc80ce6098bcfcda670d24e8c4a99988` 的未提交工作区。专用 Colima 0.10.3 profile `dye4b484` 为 Linux arm64，运行经发布校验值验证的系统级 Compose 5.5.0。测试镜像从 VM 本地 shell 和静态 HTTP 程序构成，不更新已验提交或评估基点。

| 用例变体 | 实测证据 |
| --- | --- |
| T03：候选路径回退 | Chromium 的真实 WSS 在缺少靠前候选时，Auto 分别选中 `/usr/bin/sh`、`/bin/bash`、`/usr/bin/bash`、`/bin/ash` 和 `/busybox/sh`，均执行了命令并正常回收 exec。手选 `sh`、`bash`、`ash` 分别回退到 `/usr/bin/sh`、`/usr/bin/bash`、`/busybox/sh`。所有路径均缺失时给 `no_shell`；容器有 Bash 但无 `sh` 组时，手选 `sh` 给 `shell_unavailable`。本轮两个 ash 路径用真实 Dash 可执行文件验证选择和交互，未复验 BusyBox 实现。 |
| T02：未接齐超时 | 默认构建中，创建会话后停本轮 Agent，只让浏览器接入。WSS 在 15.108 秒收到 `attachment_timeout` 并关闭；未启动 Docker exec，VM 应用仍返回 HTTP 200。 |
| T02：活跃终端随登录到期 | `go build -overlay` 只在本轮测试 Server 中将管理员登录期限从 12 小时缩为 60 秒，工作区源代码未改。真实终端成功执行命令，且保持活跃超过接入期限；登录后 60.116 秒收到 `login_ended`，WSS 关闭，guard 和 TTY 的 `Running` 均变为 false。显式重放旧 Cookie 得 `401`，容器 `StartedAt` 不变，VM HTTP 仍为 200。未实等默认 12 小时。 |

首轮 Server 误装载含未预置标签的旧夹具。VM 的 `dockerd` 日志记录了对 Docker Hub 的查询及 `pull access denied … insufficient_scope: authorization failed`，操作 `IMAGE_PULL_FAILED`；未成功拉取镜像，也未用真实账户凭据。失败实例正常卸载后，最终夹具全部改用闭合回环 `127.0.0.1:1` 标签复验通过；最终安装窗口的 `dockerd` 日志未记录外部 registry 查询。最终实例卸载成功、项目容器和网络为空，VM 端口 `19982` 返回 `curl: (7)`。

### 本地 HTTPS Git 源凭据

2026-12-11，以同一未提交工作区构建真实 Duckyard HTTPS Server，导入本机回环的只读 smart HTTPS 源。Duckyard API 与 Git 传输分别校验本轮 CA，Git 仅使用限定到仓库 URL 路径的测试 credential helper。测试值留在内存，响应和记录不含凭据。

| 凭据 | 源与导入 API 的实测证据 |
| --- | --- |
| 缺失 | TLS 成功后，Git 源收到不带 Authorization 的 `GET info/refs`，返回 `401`；未调用 helper。Duckyard 返回 `422 MARKETPLACE_IMPORT_FAILED`，诊断为 `Git authentication or authorization failed`，来源列表保持空。 |
| 错误 | Git 源第一次返回 `401`，Git 调用限定到该 URL 的 helper 一次；源收到凭据但不匹配，仍返回 `401`。Duckyard 返回相同 `422` 及认证诊断，无来源注册。 |
| 正确 | 认证后，两次 `info/refs` 和三次 `git-upload-pack` 均返回 `200`。Duckyard 返回 `201`，保存 `refs/heads/valid` 的实际 commit，Catalog 列出该来源的 Whoami。 |

### OrbStack 引擎上的失败诊断、回滚与卸载

2026-12-11，基于 `6ad97f5c99f182b9cdfb2d0f01634df6f40bdfbb` 的未提交工作区。Server 运行在 macOS，Linux Agent 以 `docker:cli` 容器（Compose v5.8.1）运行在 OrbStack 引擎（Docker Engine 29.8.2，aarch64），使用主机网络，并按原路径挂载 Docker socket 和状态目录。拓扑不同于本方案的 Colima VM，不更新上表的通过提交或评估基点。

| 用例变体 | 实测证据 |
| --- | --- |
| A01 | 内置 Whoami 安装 `succeeded`，实例 `running/healthy`，引擎主机回环端口 19180 返回 `Name: orb-e2e-whoami`。 |
| F05：初装失败的诊断 | 带 HTTP 探测、启动即以退出码 3 退出的普通包，安装 52 秒后 `failed/HEALTH_CHECK_FAILED`。`failure` 为 `app / checking_health / exit_nonzero`、退出码 3，诊断按写入顺序列出 6 行带 Docker 时间戳的日志（INFO、ERROR、panic 各两次）。清理后项目无容器。 |
| F05：修改前已不健康 | 文件健康探测的包安装成功后，删除数据目录中的健康文件，探测返回 404。候选端口被另一容器占用，配置更新 13 秒后 `failed/PORT_CONFLICT`，revision 仍为 1，原端口 19184 的容器运行，探测仍为 404。HEAD 版本的 Agent 对同一实例重放同一更新，62 秒后 `failed/ROLLBACK_FAILED`，原端口同样恢复。 |
| F06：剩余一次性容器 | 在 Whoami 实例的项目中用 `docker compose run --no-deps` 留下已退出的一次性容器，DELETE 52 秒后 `failed/UNINSTALL_INCOMPLETE`。删除该容器后再次 DELETE `succeeded`，项目无容器，端口关闭。 |

未声明 HTTP 探测和 Docker 健康检查、启动即退出的普通包，安装在容器首次进入运行态时就 `succeeded`。本轮未在 Colima 或 systemd 拓扑上复核，也未复测托管启动和终端。测试实例、容器和 Server 状态已清理。

### 2026-12-12 Colima 卸载、启动稳定性与事件顺序复核

基于 `9d8c82e60d8ca5b3f41b1047665d97dd3a1fca08` 的未提交工作区。macOS Server 和 systemd 启动的 Linux Agent 使用专用 Colima 0.10.3 profile `dye16d5c`（VZ、Ubuntu 24.04.4 aarch64、Docker Engine 29.5.2、已校验的系统级 Compose 2.39.4），经 HTTPS 和 mTLS 通信。按改动复跑普通安装、项目卸载和事件流的 API/Engine 变体，未重跑浏览器交互或全表用例。A01、A05、A06 和 F06 的快照包含相同的卸载和事件实现；F05 用加入启动时间判定后的工作区重建 Agent。上表的最近通过提交和评估基点不变。证据见 `var/e2e/20261211235139-e16d5c/evidence/`。

| 用例变体 | 实测证据 |
| --- | --- |
| A01 普通安装 | 内置 Whoami 安装 `202→succeeded`，实例 `running/healthy`，VM 回环 HTTP `200`。见 `A01/`。 |
| A05 乱序事件 | 暂停 Agent，以本轮 mTLS 身份领取 Restart，返回 `200`。先报 `checking_health`，再报从未收到的 `applying`、`preparing`，最后重复 `checking_health`。四次均返回 `204`，每次 GET 都保持 `checking_health`。Agent 恢复后同一任务成功；在终态后订阅，JSON 和 SSE 仅含 `queued → claimed → checking_health → succeeded`，SSE 正常结束。未验证进行中订阅跨越终态的关闭行为。见 `A05/`。 |
| A06/F06 一次性容器清理与数据保留 | 同一项目含两个 `oneoff=True` 容器，一个已退出、一个仍运行。基线 DELETE 为 `failed/UNINSTALL_INCOMPLETE`；修复后首次 DELETE `202→succeeded`，项目容器和网络列表为空，VM 回环 `HTTP 000` / `curl exit 7`，原目录和 `sentinel-e16d5c` 保留。见 `A06_HEAD/`、`A06/`。 |
| F06 卸载失败与重试 | 无可执行文件触发 `COMPOSE_FAILED` 且失败项目已清理。移走 recipe 后 DELETE 为 `failed/COMPOSE_FAILED`，原应用仍返回 `200`；还原后新的 DELETE 成功。另一个项目留有 `oneoff=False` 孤立容器时，首次 DELETE 为 `UNINSTALL_INCOMPLETE`，同一孤立容器仍在运行；只移除该夹具再 DELETE 成功，容器与网络列表均为空。见 `F06/`、`F06_ORPHAN/`。 |
| F05 无健康信号 | 稳定夹具安装 `succeeded`，实例 `running/unknown`。使用相同 `unless-stopped` 崩溃夹具时，基线和只比较两次运行状态的实现均误判 `succeeded`。最终实现下，容器初次运行约 0.835 秒后以退出码 3 退出并重启，安装约 51 秒后 `failed/HEALTH_CHECK_FAILED`，诊断含 `web / checking_health / exit_nonzero`、退出码 3 和退出日志。失败项目的容器、网络均已清理。见 `F05/`、`F05_BASELINE/`、`F05_RUNNING_SAMPLES/`。 |

本轮专用 Server、Colima profile 和私有状态已清理，仅保留脱敏证据；原默认 Docker context 未改变。

### 2026-12-12 Colima 审查修复复核

基于 `9d8c82e60d8ca5b3f41b1047665d97dd3a1fca08` 的审查后未提交工作区。以专用 Colima 0.10.3 profile `dyf67f8`（VZ、Ubuntu 24.04.4 aarch64、Docker Engine 29.5.2、已校验的系统级 Compose 2.39.4）和真实 HTTPS、Agent mTLS 复跑本轮影响的 API/Engine 变体，断言脚本退出 `0`。F05 只补充 Go 回归测试，未再做 Colima 复跑；未验证浏览器交互或全表用例。最近通过提交和评估基点不变。证据见 `var/e2e/20261211235754-1bbda7/evidence/`。

| 用例变体 | 实测证据 |
| --- | --- |
| A05 新任务的乱序和 SSE | SSE 打开时任务仍为 `claimed`。依次上报 `applying`、未见的 `pulling_images`、重复的 `applying` 和 `checking_health`，均返回 `204`；GET 在合法推进前保持 `applying`。JSON 和同一条 SSE 均只记录一次 `applying`，且没有 `pulling_images`。Agent 恢复后，同一流收到 `succeeded` 并正常退出 `0`。见 `fresh-final/`。 |
| A05 已有回退的任务 | 基线 Server 接到 `applying → preparing` 后，当前阶段回到 `preparing`，历史仍含 `applying`。复用同一 SQLite、CA 和 Host 身份切到受验版本后，上报未见的 `pulling_images`、重复的 `applying` 和 `preparing` 均返回 `204`；GET 和历史不变。上报新的 `checking_health` 后才前进，恢复真实 Agent 后同一安装成功。见 `legacy-head/`、`legacy-final/`。 |
| A06/F06 常规卸载与重试 | 一次 DELETE `202→succeeded` 删除运行中和已退出的一次性容器。容器和网络列表为空，VM 回环为 `HTTP 000` / `curl exit 7`，声明数据保留。缺少可执行文件和缺少 recipe 各得到 `COMPOSE_FAILED`；recipe 恢复后新 DELETE 成功。非一次性的孤立容器在 `UNINSTALL_INCOMPLETE` 后仍运行，只移除该夹具再 DELETE 成功。见 `A06/`、`F06/`、`F06_ORPHAN/`。 |
| F06 自动删除冲突注入 | 对真实 `docker compose run --rm` 的容器，在 Agent 的 CLI 边界注入一次 `removal … is already in progress`；同一完整 ID 第二次交给真实 Docker，退出 `0`。原 DELETE 成功，容器、网络与端口已清理，声明数据保留。未捕获自然出现的 Engine 冲突。见 `F06_CONFLICT/`。 |

本轮专用 VM、Server 与私有状态已清理，只保留脱敏证据；原默认 Docker context 未改变。

### 2026-12-12 离线复核范围

基于 `94718257a8e6ce6922b6a2a2ec20443589218f8d` 的未提交工作区只做了[离线流程核对](offline-e2e.md)。本方案的实机用例本轮均未执行，不更新通过提交和评估基点。

### 2026-12-14 OrbStack 默认引擎上的 A01

基于 `1aa4b322b51eba764a8edb2824cf609540683fe2` 的已提交源码（`git archive`）。OrbStack 2.2.5，默认 context `orbstack`，Docker Engine 29.8.2（aarch64）。主 Host 按本方案运行 Agent 容器：Host 镜像基于 `docker:29.5.2-dind`（`sha256:6b9cd914eb9c6b342c040a49a27a5eb3804453bae6ecc90f7ff96133595a95e8`），Compose 为 Docker apt 源的 2.39.4，使用主机网络，状态卷挂在其 `Mountpoint`。macOS 上的 Server 只监听回环。本机没有 Go 和 NSS `certutil`，同样的 `go build` 与 `certutil` 命令在默认引擎的一次性 `golang:1.26` 和 Debian 容器中执行；界面步骤由 Playwright Firefox 无头模式使用本轮 NSS profile 执行，保留真实证书校验。Host 经 API 注册；A01 不用 Marketplace，Git 配置为空文件。A01 的结论已记入上表。证据见 `var/e2e/20261213233024-7416/evidence/`。

| 用例或步骤 | 实测证据 |
| --- | --- |
| 环境与注册 | Mac 和引擎主机网络中的容器访问 `/healthz` 均返回 `{"status":"ok"}`，服务端证书 SAN 含 `host.orb.internal`，不带 CA 为 `curl exit 60`。Agent 环境中 `docker compose version --short` 为 `2.39.4`，`docker info` 为 `29.8.2 linux aarch64`。Host `e2e-a` 为 `online/ready`、`linux/arm64`，上报 18 核和 50496630784 B 内存；状态卷在 btrfs 上，Host 未宣告 `dataInheritanceSupported`。 |
| A01 | 从 Catalog 选择内置 Whoami `1.0.0`、`e2e-a`、实例 `who-20261213233024-7416`、`HOSTNAME=who-a-20261213233024-7416` 和端口 18081，安装返回 `202`。Operation `op_645bef75b0a15f5340e09976034c95b8ddaf3366bea28bcf` 经 `queued → claimed → preparing → pulling_images → applying → checking_health` 约 3.2 秒后 `succeeded`，该实例没有其他 Operation。实例为 `running/healthy`；默认引擎中项目只有一个运行中的 `web` 容器，绑定 `127.0.0.1:18081->80/tcp`，Compose 配置位于状态卷路径下；Agent 容器内 GET 返回 HTTP 200 和 `Name: who-a-20261213233024-7416`。实例 Overview 显示 `127.0.0.1:18081 → web:80/tcp`、提示 “Use 127.0.0.1 on e2e-a. Forward the port to your device for remote access.”、**Copy port bindings** 和 Health · Healthy。Host 详情的 Published ports 为 `18081/tcp`、`127.0.0.1`、`web:80`；Host 实例列表、Applications 搜索加 Running 筛选与实例状态一致，无匹配的搜索显示 **No matching applications**。**View operation** 打开同一 Operation 的成功事件。Mac 上的 18081 由 OrbStack 监听，经转发的请求同样返回 200。 |
| dind Host | 按本方案启动 `e2e-b`：Engine 29.5.2，Agent 状态为 `xfs /dev/loop0`，Host `online/ready` 并宣告 `dataInheritanceSupported`。`bstop_engine` 后 Agent 仍在运行，Host 为 `online/not_ready`、`docker_unavailable`；`bstart_engine` 后回到 `ready`；`bstop_agent` 后没有 Agent 进程。只验证了这些前置条件和机制，F03、A08、H01 未执行。 |
| sshd 容器 | 按本方案启动 sshd 容器，Mac 的 `127.0.0.1:19022` 由 OrbStack 监听。经 Git 配置中的 `core.sshCommand`，`ssh://` 与 scp 写法均能 `git ls-remote`，sshd 记录公钥登录。仓库用最小夹具代替完整 Marketplace，M04 未执行。 |
| systemd machine | 按本方案新建 isolated machine：PID 1 为 systemd，没有 Mac 挂载，`docker.service`、`docker.socket` 为 active，Compose 2.39.4、Engine 29.10.2，随后删除。D01、D02 未执行。 |
| 端口暴露 | 默认引擎上发布到 `0.0.0.0:19188` 的测试容器由 OrbStack 在 Mac 的 `*:19188` 监听，经本机局域网地址返回 HTTP 200。 |
| 清理 | A01 实例 `DELETE` 返回 `202`，卸载 Operation `op_10c8d09c0a21e2ee30d7824868a248f28f47c61e21ea7d5c` `succeeded`，实例为 `uninstalled`，项目容器和网络为空，Agent 容器内为 `HTTP 000 curl exit 7`。本轮容器、状态卷、匿名卷、镜像和 BuildKit 缓存记录均已删除，默认引擎上没有带本轮标签的资源。 |

### 2026-12-14 OrbStack 全量验收

基于 `a39e1ce4f6a1872bec6603c51a30f03410b28230` 的已提交源码（`git archive`），按 CONTRIBUTING 的完整验收执行全部用例，结论已记入上表。OrbStack 2.2.5，默认 context `orbstack`，Docker Engine 29.8.2（aarch64）。Host 镜像基于 `docker:29.5.2-dind`（`sha256:6b9cd914eb9c6b342c040a49a27a5eb3804453bae6ecc90f7ff96133595a95e8`），Compose 2.39.4 取自 `ubuntu:24.04`（`sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391`）构建阶段的 Docker apt 源。测试包镜像基于 `python:3.12-alpine`（`sha256:bc21b0346f531d55bcf3759f1f03df668fa0f0ba6bb1f5fa50f395f9dd680ea7`），`bash-sh` 变体基于 `python:3.12-slim`（`sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016`）。D01、D02 各新建一台 machine，取证后删除。本机没有 Go 和 NSS `certutil`，构建与 `certutil` 在默认引擎的一次性 `golang:1.26` 与 Debian 容器中执行。界面步骤由 Playwright Firefox 无头模式使用本轮 NSS profile 执行。T01 的粘贴改用 Playwright Chromium，并固定本轮服务端证书的 SPKI，因为 Firefox 不接受合成的粘贴数据。

| 项目 | 实测证据 |
| --- | --- |
| systemd 单元覆盖 | D01 首次按运维安装后，Server 单元的 `${CREDENTIALS_DIRECTORY}` 为空，报 `admin password file: open /admin-password: no such file or directory` 并反复重启。同一 machine 中的临时单元用 `SetCredential=` 能得到凭据目录，用 `LoadCredential=` 则不能；原因是 LXC generator 生成的 `zzz-lxc-service.conf` 清空了 `LoadCredential=`，并关闭两个单元声明的加固。按 [systemd machine](#systemd-machine) 加 restore drop-in 后，`DropInPaths` 以该文件结尾，Server 的凭据目录含 `admin-password`，加固项为 `yes` 或 `strict`。 |
| D02 HTTPS 来源 | Alpine 的 `git` 包不含 `git http-backend`，补装 `git-daemon` 后，Server 容器内的 `git ls-remote` 报 `SSL_read: unexpected eof`。fixture 副本补 `Content-Length` 后，来源 `201`，同步 200。 |
| 偏差与观察 | E05：保存维护后，已打开的安装表单在一个 3.5 秒 Host 轮询周期内仍显示该 Host 可选，重新加载后禁用，API 拒绝新安装。M05：坏快照的 `privileged: true` 写在 `services` 下而非顶层，仍被判为无效快照。F03：停止 dockerd 时现有容器随之停止，HTTP 000。F07：断开 Agent 时 Engine 已开始 restart 并独立完成，恢复后未重复执行。H01：第一次提交 A 的结果时，请求体被测试脚本的引号处理破坏，返回 `400 INVALID_JSON`；用正确正文重测返回 `404 NOT_FOUND`。machine 上报的容量同样是整个 VM（18 核、50496630784 B 内存），不受 `--cpus 2 --memory 4G` 限制。 |
| 未执行的变体 | F05 的并发配置、无健康信号与仅观察到重启；F06 的镜像拉取、启动错误归属、残留容器与自动删除冲突；F07 的 `checking_health` 中断与 `ROLLBACK_FAILED` 扩展；F08 的失败结果恢复；A08 的并行认领与目录缺失；H01 的相同代次重复完成与旧代次 `409 STALE_GENERATION`。 |
| 清理 | 全部实例经正常入口卸载，本轮来源已移除。Agent、sshd、dind 容器及其匿名卷、Agent 状态卷、本轮构建的镜像，以及本轮新拉取且无容器使用的镜像均已删除；本轮期间由其他项目拉取的 `ubuntu:26.04` 未删除。本轮 44 条 BuildKit 缓存记录逐条删除，其他记录未动，未执行全量 `prune`，未停止引擎。两台 machine 已删除，Mac 上本轮端口均无监听。私有状态、口令、证书私钥与浏览器 profile 已删除，只保留脱敏证据。 |
