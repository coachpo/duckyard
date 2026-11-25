# HTTP API

管理员与 Agent 均通过 HTTPS 访问 Server。方法和路径以 [Server 路由](../internal/server/server.go) 为准，Host、实例、任务和 Agent 报告的字段见[共享模型](../internal/model/model.go)。Catalog 返回的清单以 [App Schema](../schemas/app.schema.json) 为准。

## 管理员会话

浏览器使用会话 Cookie。会话到期或 Server 重启后须重新登录。注销和到期都会关闭该会话已打开的日志和任务事件流。自动化客户端可使用 HTTPS Basic Auth，以 `admin` 登录，其事件流独立于浏览器会话。

JSON 请求使用 `Content-Type: application/json`。业务失败以 `application/problem+json` 返回，同一 HTTP 状态可能有不同原因，客户端可按 `code` 处理。

## Catalog 和 Host

查询或安装包时，只有同一包 ID 对应唯一版本才可以省略版本。校验包不改变 Catalog，发布方法见 [App Package](app-package.md#验证包)。

Host 的连接状态反映 Server 多久前收到心跳，运行时状态反映 Agent 最后一次报告的 Docker 就绪情况，首个心跳前为未知。维护状态由管理员设置，决定是否接受新安装。处于 Active 的 Host 即使暂时离线或 Docker 未就绪也可以排队，任务等待原 Host 执行。

更新 Host 时，省略标签会保留原标签，提供标签映射会整体替换，空映射会清空。系统资源只汇总在线 Host。内存和磁盘按字节计，缺少 CPU 或已用内存采样与实测为零含义不同。系统 CPU 使用率按有效采样的核心数加权，Host CPU 百分比超出 0 至 100 的采样不参与计算。[Host 请求与资源汇总](../internal/server/hosts.go)

## 实例和生命周期

安装须指定目标 Host。安装、修改配置、生命周期操作和卸载在持久受理后返回 `202 Accepted`，按 `Location` 查询 Operation 的最终结果。同一实例同时只能有一个排队或运行中的操作。Restart 要求实例的期望状态为运行中。[写入请求与限制](../internal/server/instances.go)

安装可携带 `Idempotency-Key`。同一键重发相同请求会返回原 Operation 及其当前状态。将该键用于不同请求会产生 `IDEMPOTENCY_CONFLICT`。卸载成功后，实例从全局和 Host 列表移除，按 ID 仍可查询详情和历史。原 ID 保留，重新安装需用新 ID。

配置更新提交非空补丁和当前修订号。省略的字段保留原值，包括 Secret。修订冲突时须重新读取实例，不可变字段仅可在安装时设置。初始修订为 1，后续更新只有执行成功才切换当前 Release 并递增修订。包定义与敏感值的处理见[配置与敏感值](app-package.md#配置与敏感值)。

期望状态、最近观测、应用健康和最近一次操作结果各有含义。任务失败时，实例仍可能健康运行。判断观测是否新鲜，须结合所属 Host 的连接和运行时状态。实例日志是周期采集的近期快照，可用 SSE 跟随更新。Operation 的事件流会在任务进入终态后关闭。[日志和任务事件接口](../internal/server/telemetry.go)

## Agent 协议

注册令牌在首次兑换时绑定公钥。令牌仍有效时，同一公钥可重试并取得原证书，其他公钥不能复用该令牌。注册后，Server 以 mTLS 客户端证书识别 Host。[注册接口](../internal/server/hosts.go)

GET 长轮询首次领取任务时会改变任务状态，HEAD 不领取。Server 优先重发该 Host 已领取但未结束的任务。事件和结果必须属于同一 Host 和部署代次。其他 Host 提交任务结果返回 `404`，过时代次返回 `409 STALE_GENERATION`。已结束的任务重复收到相符代次的结果会确认成功。

心跳可分批上报。其他 Host 或过时代次的实例报告不会写入。实例报告省略日志或发送 `logs: null` 会保留原快照，发送 `logs: []` 才清空。缺失的实例 CPU 或已用内存采样保留上次值。同一代次已有较新心跳时，迟到的任务结果仍会结束 Operation，实例观测保留心跳的数据。[任务与报告处理](../internal/server/agent.go)

安装或配置更新在入队前发现部署超限会返回 `422 DEPLOYMENT_TOO_LARGE`。已入队的任务在派发或执行时超限，会以 `DEPLOYMENT_TOO_LARGE` 失败，同一 Host 的后续任务继续处理。卸载只需要清理所需的服务和网络，不下发运行配置、挂载或 Secret，因此超限的实例仍可卸载并保留数据。[超限后的恢复](operations.md#监控和排障)
