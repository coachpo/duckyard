# HTTP API

> **读取时机**：修改管理 API、Agent 派发或遥测协议之前
> **适用路径**：`internal/model/model.go`、`internal/server/agent.go`、`internal/server/instances.go`、`internal/server/hosts.go`、`internal/server/telemetry.go`、`duckyard-web/src/api.ts`

管理员与 Agent 均通过 HTTPS 访问 Server。方法和路径以 [Server 路由](../internal/server/server.go) 为准，Host、实例、任务、终端和 Agent 报告的公共字段见[共享模型](../internal/model/)。包清单以 [App Schema](../schemas/app.schema.json) 为准；管理端额外返回的包来源和安装能力要求见 [Catalog 契约](api/catalog.md)。

各项契约在 [`api/`](api/) 下单独维护，按文件名查找：[Catalog 与 Marketplace](api/catalog.md) · [部署大小限制](api/deployment-size.md) · [Host 端口保留](api/host-ports.md) · [Host](api/hosts.md) · [实例终端](api/instance-terminal.md) · [托管启动](api/managed-startup.md) · [沿用已卸载实例的数据](api/retained-data.md)。

## 管理员会话

浏览器使用会话 Cookie。会话到期或 Server 重启后须重新登录。注销和到期都会关闭该会话已打开的终端、日志流和任务事件流。自动化客户端可使用 HTTPS Basic Auth，以 `admin` 登录，其事件流独立于浏览器会话。

JSON 请求使用 `Content-Type: application/json`。业务失败以 `application/problem+json` 返回，同一 HTTP 状态可能有不同原因，客户端可按 `code` 处理。

## 实例和生命周期

安装须指定目标 Host。安装、修改配置、生命周期操作和卸载在持久受理后返回 `202 Accepted`，按 `Location` 查询 Operation 的最终结果。同一实例同时只能有一个排队或运行中的操作。Restart 要求实例的期望状态为运行中。[写入请求与限制](../internal/server/instances.go)

安装可携带 `Idempotency-Key`。同一键重发相同请求会返回原 Operation 及其当前状态。将该键用于不同请求会产生 `IDEMPOTENCY_CONFLICT`。卸载成功后，实例从全局和 Host 列表移除，按 ID 仍可查询详情和历史。原 ID 保留，重新安装需用新 ID。

`GET /api/v1/operations` 按受理顺序从新到旧返回最近 100 个 Operation，包括已卸载实例的操作。传入 `?instanceId={id}` 时，先按实例筛选再取最近 100 个。已知 Operation ID 时可直接查询 `GET /api/v1/operations/{id}` 和对应的 `/events`，不受列表条数限制。

配置更新提交非空补丁和当前修订号。省略的字段保留原值，包括 Secret。修订冲突时须重新读取实例，不可变字段仅可在安装时设置。初始修订为 1，后续更新只有执行成功才切换当前 Release 并递增修订。包定义与敏感值的处理见[配置与敏感值](app-package.md#配置与敏感值)。

任务失败时，实例仍可能健康运行。失败的 Operation 及其终态事件可带 `failure`，指明出错的服务、阶段、原因和可用的退出码，并附经过脱敏的有限诊断。部署未在验证期限内就绪时，Agent 在清理失败的安装或回滚配置之前采集这些信息。判断观测是否新鲜，须结合所属 Host 的连接和运行时状态。实例日志是周期采集的近期快照，可用 SSE 跟随更新。Operation 的事件流会在任务进入终态后关闭。[日志和任务事件接口](../internal/server/telemetry.go)

实例的观测状态与健康以包定义的服务为准，不计入 `docker compose run` 的一次性容器或不再属于包的孤立容器。同一常驻服务的容器有的运行、有的退出时，实例为 `degraded/unhealthy`；`services` 每个服务只列一条，优先报告未就绪的容器。卸载会删除实例项目下的一次性容器（包括仍在运行的容器），并保留声明式数据。如果项目下仍有剩余容器，操作以 `UNINSTALL_INCOMPLETE` 失败。

## Agent 协议

注册令牌在首次兑换时绑定公钥。令牌仍有效时，同一公钥可重试并取得原证书，其他公钥不能复用该令牌。注册后，Server 以 mTLS 客户端证书识别 Host。[注册接口](../internal/server/hosts.go)

GET 长轮询首次领取任务时会改变任务状态，HEAD 不领取。Server 优先重发该 Host 已领取但未结束的任务。当 Host 最近一次心跳报告 Docker 为 `not_ready` 时，Server 暂停向它派发部署任务，包括故障前已发出的长轮询。尚未领取的 Operation 保持 `queued`。Docker 恢复并上报后，原 Host 可以领取同一 Operation，管理员无需重新提交安装。

Server 仅根据本次 `GET /api/v1/agent/operations/next` 的 `dataInheritance=true` 判断调用是否支持领取继承任务。任务若要求托管启动，无论是否继承，Server 都检查 Host 最近一次心跳的 `managedStartupSupported`。缺少所需能力的领取请求会跳过未领取的任务，同一 Host 的后续兼容任务仍可领取。若任务已是 `running`，Server 暂缓向该请求派发该任务和该 Host 的后续任务，直到符合条件的请求接续原 Operation。

事件和结果必须属于同一 Host 和部署代次。其他 Host 提交任务结果返回 `404`，过时代次返回 `409 STALE_GENERATION`。同一代次内可以跳过阶段；上报的阶段未超过历史中已记录的最远进度时返回 `204`，不改当前阶段，也不追加事件。已结束的任务重复收到相符代次的结果会确认成功。

心跳可分批上报。其他 Host 或过时代次的实例报告不会写入。实例报告省略日志或发送 `logs: null` 会保留原快照，发送 `logs: []` 才清空。缺失的实例 CPU 或已用内存采样保留上次值。同一代次已有较新心跳时，迟到的任务结果仍会结束 Operation，实例观测保留心跳的数据。[任务与报告处理](../internal/server/agent.go)
