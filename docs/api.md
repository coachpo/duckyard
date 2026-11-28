# HTTP API

管理员与 Agent 均通过 HTTPS 访问 Server。方法和路径以 [Server 路由](../internal/server/server.go) 为准，Host、实例、任务和 Agent 报告的字段见[共享模型](../internal/model/model.go)。Catalog 返回的包清单字段以 [App Schema](../schemas/app.schema.json) 为准。

## 管理员会话

浏览器使用会话 Cookie。会话到期或 Server 重启后须重新登录。注销和到期都会关闭该会话已打开的终端、日志流和任务事件流。自动化客户端可使用 HTTPS Basic Auth，以 `admin` 登录，其事件流独立于浏览器会话。

JSON 请求使用 `Content-Type: application/json`。业务失败以 `application/problem+json` 返回，同一 HTTP 状态可能有不同原因，客户端可按 `code` 处理。

## Catalog 和 Host

`GET /api/v1/apps` 返回内置包和各 Git 来源的包。清单附带 `source`，包含 `id` 和 `name`。Git 来源还提供 `repositoryUrl`、`commit` 和指定的 `ref`。短分支名或标签名保存为完整 ref。用 `GET /api/v1/apps/{appId}?sourceId={sourceId}&version={version}` 查询指定包。安装将同一组标识作为 JSON 字段提交。省略 `sourceId` 会选择 `builtin`。内置来源的包 ID 只有一个可用版本时可省略 `version`。Git 来源必须指定版本。

| Marketplace API（相对 `/api/v1`） | 成功响应 |
| --- | --- |
| `GET /marketplaces` | `200`，列出已注册的 Git 来源，含来源字段、`syncedAt` 和最近一次失败的 `syncError`（如有）。 |
| `POST /marketplaces` | 接收 `repositoryUrl` 和可选的 `ref`。验证首份快照后返回 `201` 和来源。 |
| `POST /marketplaces/{id}/sync` | 拉取并验证配置指向的 ref，原子替换快照，返回 `200` 和新来源。 |
| `DELETE /marketplaces/{id}` | `204`，移除该来源及其可安装包。 |

添加失败返回 `422 MARKETPLACE_IMPORT_FAILED`，此时来源尚未注册。同步失败返回 `422 MARKETPLACE_SYNC_FAILED`，`detail` 给出失败原因，索引或包无效时逐项列出所有无效的条目，`commit` 和 `syncedAt` 保持为上次成功值。对同一来源重复发起正在执行的同步会返回 `409 MARKETPLACE_SYNC_IN_PROGRESS`。已提交的安装和后续实例操作使用 Release 中保存的包。包的校验和发布方法见 [App Package](app-package.md#验证包)。

Host 的连接状态反映 Server 多久前收到心跳，运行时状态反映 Agent 最后一次报告的 Docker 就绪情况，首个心跳前为未知。维护状态由管理员设置，决定是否接受新安装。处于 Active 的 Host 即使暂时离线或 Docker 未就绪也可以排队，任务等待原 Host 执行。

更新 Host 时，省略标签会保留原标签，提供标签映射会整体替换，空映射会清空。系统资源只汇总在线 Host。内存和磁盘按字节计，缺少 CPU 或已用内存采样与实测为零含义不同。系统 CPU 使用率按有效采样的核心数加权，Host CPU 百分比超出 0 至 100 的采样不参与计算。[Host 请求与资源汇总](../internal/server/hosts.go)

`GET /api/v1/hosts/{id}/retained-data?packageId={packageId}` 返回 `200` 和候选实例数组。每项包含 `instanceId`、`deploymentId`、`packageVersion` 和 `updatedAt`。候选实例须在该 Host、属于该包 ID、已卸载且尚未被其他部署接替。该实例或沿来源链向前查到的某个实例须有声明了存储的 Release。即使候选实例从未安装成功，数据仍可能保留在更早的部署中。没有候选时返回 `[]`，Host 不存在时返回 `404 NOT_FOUND`。[沿用已卸载实例的数据](#沿用已卸载实例的数据)

## 实例和生命周期

安装须指定目标 Host。安装、修改配置、生命周期操作和卸载在持久受理后返回 `202 Accepted`，按 `Location` 查询 Operation 的最终结果。同一实例同时只能有一个排队或运行中的操作。Restart 要求实例的期望状态为运行中。[写入请求与限制](../internal/server/instances.go)

安装可携带 `Idempotency-Key`。同一键重发相同请求会返回原 Operation 及其当前状态。将该键用于不同请求会产生 `IDEMPOTENCY_CONFLICT`。卸载成功后，实例从全局和 Host 列表移除，按 ID 仍可查询详情和历史。原 ID 保留，重新安装需用新 ID。

配置更新提交非空补丁和当前修订号。省略的字段保留原值，包括 Secret。修订冲突时须重新读取实例，不可变字段仅可在安装时设置。初始修订为 1，后续更新只有执行成功才切换当前 Release 并递增修订。包定义与敏感值的处理见[配置与敏感值](app-package.md#配置与敏感值)。

同一 Host 上，未完成卸载的实例按端口和协议保留其当前 Release 发布的宿主机端口，停止或安装失败的实例同样保留。排队或执行中的配置更新还保留目标 Release 的端口。两种允许的监听地址相互重叠，因此保留不区分地址。安装或配置更新要发布已被保留的端口时，返回 `409 PORT_CONFLICT`，`detail` 指明占用的实例，不创建实例或 Operation。Server 看不到 Host 上不受 Duckyard 管理的进程，这类占用要到 Docker 绑定时才发现，Operation 以 `PORT_CONFLICT` 失败。

实例详情和列表的 `ports` 列出当前 Release 的全部宿主机端口绑定。目标 Release 与当前 Release 不同时，`pendingPorts` 列出排队或执行中的目标 Release 的绑定。成功后以新 Release 的端口作为 `ports`，失败后仍以原 Release 为准。

期望状态、最近观测、应用健康和最近一次操作结果各有含义。任务失败时，实例仍可能健康运行。判断观测是否新鲜，须结合所属 Host 的连接和运行时状态。实例日志是周期采集的近期快照，可用 SSE 跟随更新。Operation 的事件流会在任务进入终态后关闭。[日志和任务事件接口](../internal/server/telemetry.go)

托管启动的包需要目标 Host 上报 `managedStartupSupported`。Host 未宣告该能力时，提交部署返回 `409 AGENT_UPGRADE_REQUIRED`。实例详情的 `services` 可显示各服务状态，初始化任务成功退出时显示 `completed`，失败时显示 `failed` 及可用的 `exitCode`。操作和终态事件的 `failure` 可包含 `service`、`phase`、`reason`、`exitCode` 和经过脱敏的有限诊断。确认失败原因后，使用 Start 重试未完成的初始化。同一个安装幂等键仍查询原 Operation。[包的启动与重试契约](app-package.md#依赖与初始化)

### 沿用已卸载实例的数据

`POST /api/v1/instances` 可在 JSON 中传入 `inheritDataFrom`，值为已卸载的来源实例 ID。来源与新实例须在同一 Host 且包 ID 相同，包版本可以不同。省略该字段时，安装使用新实例自己的存储目录。

安装一经受理，来源数据的归属即永久转给新部署。即使安装失败或接替实例后来卸载，原来源也不可再选。接替实例卸载后，可以从它继续沿用该数据。如果它卸载前尚未搬迁数据，Agent 会沿链寻找实际持有数据的部署。同一 `Idempotency-Key` 重发相同请求只返回原 Operation，跳过来源校验。

| HTTP 状态及错误码 | 含义 |
| --- | --- |
| `404 INHERIT_SOURCE_NOT_FOUND` | 来源实例不存在。 |
| `409 INHERIT_SOURCE_ACTIVE` | 来源实例尚未完成卸载。 |
| `422 INHERIT_HOST_MISMATCH` | 来源实例不在目标 Host 上。 |
| `422 INHERIT_PACKAGE_MISMATCH` | 来源实例与新实例的包 ID 不同。 |
| `409 INHERIT_SOURCE_CLAIMED` | 来源部署已被接替，`detail` 指明直接接替它的实例。 |
| `422 INHERIT_SOURCE_NO_DATA` | 来源链上没有声明了存储的 Release。 |
| `409 AGENT_UPGRADE_REQUIRED` | 目标 Host 最近一次心跳未声明 `dataInheritanceSupported`。Agent 版本不支持，或其状态目录不满足[搬迁条件](operations.md#状态与重启)，后者的原因见 Agent 日志。只有沿用数据的安装要求此能力。 |

受理前拒绝的安装不会创建实例或 Operation，也不会占用来源。受理后，找不到来源数据时 Operation 返回 `INHERITED_DATA_MISSING`，挂载不满足搬迁条件时返回 `INHERITED_DATA_UNMOVABLE`，路径检查、目录读写或同步失败时返回 `AGENT_STORAGE_ERROR`。详情见目标 Host 的 Agent 日志，修复后可对原实例执行 Start。[数据位置和挂载要求](operations.md#状态与重启) · [故障排查](operations.md#监控和排障)

## 实例终端

以下路径相对于 `/api/v1/instances/{id}`。

| 请求 | 契约 |
| --- | --- |
| `GET /terminal` | 返回 `generation`、`status` 和 `targets`。Degraded 实例仍会列出由部署管理且正在运行的服务容器，每个目标包含完整容器 `id`、Compose `service` 和容器 `name`。 |
| `POST /terminal` | 使用管理员 Cookie 发送 `generation`、`containerId`、`rows`、`cols` 和可选的 `shell`。返回 `201` 及会话 `id`。尺寸各为 2 至 1000 的整数。`shell` 接受字符串 `auto`、`sh`、`bash` 和 `ash`，省略时为 `auto`。无效选项返回 `422 INVALID_TERMINAL_REQUEST`。收到 `CONTAINER_REPLACED` 时，重新读取目标并由管理员选择。 |
| `GET /terminal/{session}/stream` | WebSocket 握手要求同源 HTTPS `Origin` 及创建该会话的管理员 Cookie。会话只允许接入一次。 |

`status` 为 `ready`、`host_offline`、`agent_unsupported`、`runtime_unavailable`、`operation_in_progress` 或 `no_running_containers`。Server 从实例记录确定 Host 和部署代次。Agent 在本机复核完整容器 ID、Compose 归属及运行状态。容器被替换后，原会话不会切换目标。

Agent 连接时按顺序尝试 `/bin/sh`、`/usr/bin/sh`、`/bin/bash`、`/usr/bin/bash`、`/bin/ash`、`/busybox/sh`。手选时只尝试该组路径，`/busybox/sh` 属于 `ash`。只有候选缺失或明确无法执行时才尝试下一条路径。

收到 `{"type":"ready","shellPath":"/usr/bin/bash"}` 后，客户端可用二进制消息发送输入并接收输出，每条消息最多 64 KiB。`shellPath` 为实际使用的候选路径。通过文本消息 `{"type":"resize","rows":24,"cols":80}` 同步尺寸。文本消息 `type: "exit"` 的 `reason` 描述结束原因。启动失败时，`no_shell` 表示 Auto 无可用候选，`shell_unavailable` 表示手选的 shell 不可用，`setup_failed` 表示终端初始化失败。`container_stopped`、`container_replaced` 和 `docker_unavailable` 分别表示容器已停止、被替换或 Docker 不可用。Shell 正常退出时，`reason` 为 `exited`，并提供 `exitCode`。关闭 WebSocket 即可断开，再次连接需要创建新会话。

支持终端的 Agent 在心跳中声明 `terminalSupported`，并在实例报告中附带 `terminalTargets`。Agent 用现有 mTLS 身份短时长轮询 `GET /api/v1/agent/terminal/next`，任务携带 `shell`。领取后接入 `/api/v1/agent/terminal/{session}/stream`。Server 在管理员和 Agent 均接入后发送 `{"type":"start"}`，并校验 Agent 就绪消息中的 `shellPath` 属于请求的候选路径。终端与部署任务分别派发，生命周期操作会结束旧会话。会话及终端字节只在内存中传输。

## Agent 协议

注册令牌在首次兑换时绑定公钥。令牌仍有效时，同一公钥可重试并取得原证书，其他公钥不能复用该令牌。注册后，Server 以 mTLS 客户端证书识别 Host。[注册接口](../internal/server/hosts.go)

GET 长轮询首次领取任务时会改变任务状态，HEAD 不领取。Server 优先重发该 Host 已领取但未结束的任务。当 Host 最近一次心跳报告 Docker 为 `not_ready` 时，Server 暂停向它派发部署任务，包括故障前已发出的长轮询。尚未领取的 Operation 保持 `queued`。Docker 恢复并上报后，原 Host 可以领取同一 Operation，管理员无需重新提交安装。

Host 停止宣告 `managedStartupSupported` 时，尚未领取的托管启动任务继续排队，同一 Host 的后续兼容任务仍可领取。已经领取的托管启动任务保留优先级，Server 暂缓向该 Host 派发后续任务，直到兼容 Agent 上报能力并接续原 Operation。

继承部署的非卸载任务携带 `inheritDeploymentIds`，按直接来源到最早来源的顺序列出部署 ID。能接管数据的 Agent 在心跳中上报 `dataInheritanceSupported: true`，Server 据此受理沿用数据的安装，继承部署的后续操作不再检查该字段。Server 仅根据本次 `GET /api/v1/agent/operations/next` 的 `dataInheritance=true` 判断调用是否支持领取继承任务。任务若还要求托管启动，Server 同时检查 Host 最近一次心跳的 `managedStartupSupported`。

缺少所需能力的领取请求会跳过未领取的任务，同一 Host 的后续兼容任务仍可领取。若任务已是 `running`，Server 暂缓向该请求派发该任务和该 Host 的后续任务，直到符合条件的请求接续原 Operation。卸载任务省略来源链。

事件和结果必须属于同一 Host 和部署代次。其他 Host 提交任务结果返回 `404`，过时代次返回 `409 STALE_GENERATION`。已结束的任务重复收到相符代次的结果会确认成功。

心跳可分批上报。其他 Host 或过时代次的实例报告不会写入。实例报告省略日志或发送 `logs: null` 会保留原快照，发送 `logs: []` 才清空。缺失的实例 CPU 或已用内存采样保留上次值。同一代次已有较新心跳时，迟到的任务结果仍会结束 Operation，实例观测保留心跳的数据。[任务与报告处理](../internal/server/agent.go)

安装或配置更新在入队前发现部署超限会返回 `422 DEPLOYMENT_TOO_LARGE`。已入队的任务在派发或执行时超限，会以 `DEPLOYMENT_TOO_LARGE` 失败，同一 Host 的后续任务继续处理。卸载只需要清理所需的服务和网络，不下发运行配置、挂载或 Secret，因此超限的实例仍可卸载并保留数据。[超限后的恢复](operations.md#监控和排障)
