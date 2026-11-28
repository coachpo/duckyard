# Duckyard 架构

一个 Server 管理多台 Linux Host。管理员为实例选择 Host，Server 保存这个选择，目标 Host 的 Agent 负责执行。应用容器和持久化数据都留在该 Host。

```mermaid
flowchart LR
    Web["Web / 管理 API 客户端"] -->|HTTPS| Server["Server"]
    Server -->|只读 Git 拉取| Marketplace["Git Marketplace"]
    Server --> DB["控制端状态"]
    Agent["目标 Host 的 Agent"] -->|mTLS 领取任务、上报结果与遥测| Server
    Agent -->|本机 Compose| Docker["Docker Engine"]
    Agent --> Local["部署状态与实例数据"]
```

## 组件边界

| 组件 | 职责与入口 |
| --- | --- |
| [Server](internal/server/server.go) | 托管 Web，向管理员提供 API，验证并保存 Marketplace 快照，持久保存 Host 身份、期望状态和任务，接收 Agent 的结果和观测。 |
| [Agent](internal/agent/agent.go) | 维护本机身份，向 Server 领取任务，通过本机 Docker 执行部署，报告健康、日志和资源。 |
| [App Package](internal/apppackage/package.go) | 为 Server 和 Agent 提供从清单及受控 Compose 到可执行部署的共同契约。 |
| [Web](duckyard-web/src/main.tsx) | 通过同源管理 API 提供实例、Catalog 和 Host 的操作界面。 |

## Catalog 和 Release

Catalog 汇合内置包与存储中的 Git Marketplace 包。Server 从单个 Git commit 读取索引与包文件。完整验证成功后，通过一个 SQLite 事务替换该来源的包与 commit。拉取和校验期间，安装仍可读取当前快照。Server 重启时，已注册的来源和上一份可用快照从持久存储恢复。

安装事务从选定的来源、包 ID 和版本解析包，将归一化包文件、来源和实际 commit 保存到 Release，再为指定 Host 写入任务。实例后续操作读取自己的 Release，配置更新沿用其包快照和来源。Agent 只接收部署任务及所需配置。

## 部署数据流

Server 持久记录安装任务后返回 Operation ID。目标 Agent 主动领取任务，检查部署材料并在本机执行，随后向 Server 提交执行结果和实例观测。管理员可以分别查看任务进度和应用健康。

多容器包定义服务就绪条件和初始化任务，应用负责初始化逻辑及其结果。Agent 根据依赖条件安排启动，保留初始化结果，并在失败时报告服务和原因。随 Release 固定的配置文件按服务只读交付，应用生成的配置留在实例自己的持久目录中。[依赖与初始化](docs/app-package.md#依赖与初始化)

Server 或 Agent 重启后，原 Host 可继续未完成的任务或补报已有结果。控制端断连期间，Docker 继续管理已部署的容器，Server 上的观测可能过时。Docker 不可用时，连接正常的 Agent 仍能报告故障。

实例终端使用短时长轮询派发，再由同源 Web 和目标 Agent 分别连到 Server。Server 中继终端字节，会话绑定到当前管理员登录、Host 和部署代次。Agent 在启动 shell 前复核容器，部署操作先结束该部署的旧终端。[终端接口](docs/api.md#实例终端)

## 契约与决策

- [部署术语](docs/glossary.md) 界定 App Package、Instance、Deployment、Release 和 Operation 的关系。
- [HTTP API](docs/api.md) 说明身份、写入、重试与观测的含义。
- [App Package](docs/app-package.md) 说明包作者依赖的部署、配置与存储约束。
- [部署与运维](docs/operations.md) 给出注册、排障、恢复和实机验收步骤。
- [端到端测试方案](docs/colima-e2e.md) 给出 Colima 实机用例、按改动选择用例的方法和当前验收记录。
- [ADR 0001](docs/adr/0001-agent-pull-deployments.md) 记录手动放置和 Agent 主动连接的理由。
- [ADR 0002](docs/adr/0002-instance-terminal-scope.md) 记录实例终端的范围和 shell 选择理由。
- [ADR 0003](docs/adr/0003-dynamic-marketplace.md) 记录动态注册 Git 来源和固定安装快照的取舍。
