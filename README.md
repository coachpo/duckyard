# Duckyard

Duckyard 是面向个人 Homelab 单管理员的自托管应用管理器。管理员从 Catalog 选择应用包和目标 Linux Host，在 Applications 页面管理实例，在 Hosts 页面查看连接、Docker 就绪和维护状态。

## 项目现状

v1 支持安装、修改配置、启动、停止、重启和卸载。实例由管理员手动放置。安装新实例时，可以显式沿用同一 Host 上已卸载的同包实例所保留的声明式数据，包版本可以不同。Catalog 同时提供内置包和由管理员添加的 Git Marketplace。v1 不提供内置备份与恢复、应用升级、自动 ingress、跨 Host 迁移和独立 CLI，也没有证书轮换或接管已有部署的操作入口。

## 同机启动

构建需要 Go 1.24+、Node.js 22.12+ 和 npm。同机启动需让 Linux Host 上的 Agent 能访问本机 Docker Unix socket 和系统级 Compose 插件。先用 `docker compose version` 和 `docker info` 检查环境，实机验收使用 Compose v2。

在 macOS 使用 Colima 时，Server 和 Web 可在 Mac 上运行，Linux Agent 与 Docker Engine 在同一台 VM 中运行。连接 Host 和检查应用端口见 [Colima 拓扑与环境准备](docs/colima-e2e.md#拓扑与环境准备)。

在仓库根目录构建两个二进制和 Web。

```sh
mkdir -p bin
go build -o bin/duckyard-server ./cmd/duckyard-server
go build -o bin/duckyard-agent ./cmd/duckyard-agent
npm --prefix duckyard-web ci
npm --prefix duckyard-web run build
```

创建管理员密码文件并启动 Server。

```sh
mkdir -m 700 -p var
if [ ! -f var/admin-password ]; then
  (umask 077; openssl rand -hex 24 > var/admin-password)
fi
./bin/duckyard-server \
  --admin-password-file var/admin-password \
  --web-dir duckyard-web/dist
```

在浏览器信任 `var/server/ca.crt`，打开 `https://localhost:8443`，用密码文件中的值登录。从 Hosts 页面创建注册令牌，在另一个终端运行 Agent。将示例中的令牌占位符替换为刚创建的令牌。

```sh
DUCKYARD_ENROLLMENT_TOKEN='<enrollment-token>' ./bin/duckyard-agent \
  --server https://localhost:8443 --ca var/server/ca.crt \
  --name local --state-dir var/agent
```

Host 显示 **Online** 和 **Ready** 后，在 Catalog 选择 **Whoami**，选择这台 Host 并填写实例 ID。实例详情会显示任务和健康状态。安装成功后，在所选 Host 上执行 `curl -fsS http://127.0.0.1:8081/`。

Server 也可以用发布到 GHCR 的镜像以 Docker Compose 运行，Agent 仍直接运行在 Host 上，见[容器部署](docs/operations.md#docker-compose)。

## 添加 Marketplace

管理员在 **Catalog → Marketplaces → Add Marketplace** 输入 Git 仓库地址（如 `https://…` 或 `git@host:owner/repo.git`），可选填分支、标签或 commit。返回 **Catalog** 即可看到新来源的包，选择包和目标 Host 后提交安装。Server 需要 `git` 命令来拉取 Marketplace。

Marketplace 可手动同步或移除。仓库需要根目录索引，发布前可用 `duckyard-server validate` 检查。私有 HTTPS 来源使用 Server 专用 Git 配置中的只读凭据，SSH 来源使用 Server 自身的 SSH 环境。[包作者指南](docs/app-package.md#发布到-git-marketplace) · [Marketplace 运维](docs/operations.md#marketplace-来源)

## 文档

- [架构](ARCHITECTURE.md) 说明组件边界和部署数据流，并提供术语、API、App Package、端到端测试方案和 ADR 的入口。
- [部署与运维](docs/operations.md) 提供远程注册、Docker Compose 与 systemd 部署、Marketplace 来源配置、API 验证示例和故障处理。
- [贡献指南](CONTRIBUTING.md) 说明开发、验证和提交约定。
- [变更记录](CHANGELOG.md) 记录用户可见的变更。
