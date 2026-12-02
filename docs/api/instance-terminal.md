# 实例终端

以下路径相对于 `/api/v1/instances/{id}`。

| 请求 | 契约 |
| --- | --- |
| `GET /terminal` | 返回 `generation`、`status` 和 `targets`。Degraded 实例仍会列出由部署管理且正在运行的服务容器。 |
| `POST /terminal` | 使用管理员 Cookie 提交[终端请求](../../internal/server/terminal.go)，`shell` 可选。返回 `201` 及会话 `id`。尺寸各为 2 至 1000 的整数。`shell` 接受字符串 `auto`、`sh`、`bash` 和 `ash`，省略时为 `auto`。无效选项返回 `422 INVALID_TERMINAL_REQUEST`。收到 `CONTAINER_REPLACED` 时，重新读取目标并由管理员选择。 |
| `GET /terminal/{session}/stream` | WebSocket 握手要求同源 HTTPS `Origin` 及创建该会话的管理员 Cookie。会话只允许接入一次。 |

`status` 为 `ready`、`host_offline`、`agent_unsupported`、`runtime_unavailable`、`operation_in_progress` 或 `no_running_containers`。Server 从实例记录确定 Host 和部署代次。Agent 在本机复核完整容器 ID、Compose 归属及运行状态。容器被替换后，原会话不会切换目标。

Agent 连接时按顺序尝试 `/bin/sh`、`/usr/bin/sh`、`/bin/bash`、`/usr/bin/bash`、`/bin/ash`、`/busybox/sh`。手选时只尝试该组路径，`/busybox/sh` 属于 `ash`。只有候选缺失或明确无法执行时才尝试下一条路径。

收到 `{"type":"ready","shellPath":"/usr/bin/bash"}` 后，客户端可用二进制消息发送输入并接收输出，每条消息最多 64 KiB。`shellPath` 为实际使用的候选路径。通过文本消息 `{"type":"resize","rows":24,"cols":80}` 同步尺寸。文本消息 `type: "exit"` 的 `reason` 描述结束原因。启动失败时，`no_shell` 表示 Auto 无可用候选，`shell_unavailable` 表示手选的 shell 不可用，`setup_failed` 表示终端初始化失败。`container_stopped`、`container_replaced` 和 `docker_unavailable` 分别表示容器已停止、被替换或 Docker 不可用。Shell 正常退出时，`reason` 为 `exited`，并提供 `exitCode`。关闭 WebSocket 即可断开，再次连接需要创建新会话。

支持终端的 Agent 在心跳中声明 `terminalSupported`，并在实例报告中附带 `terminalTargets`。Agent 用现有 mTLS 身份短时长轮询 `GET /api/v1/agent/terminal/next`，任务携带 `shell`。领取后接入 `/api/v1/agent/terminal/{session}/stream`。Server 在管理员和 Agent 均接入后发送 `{"type":"start"}`，并校验 Agent 就绪消息中的 `shellPath` 属于请求的候选路径。终端与部署任务分别派发，生命周期操作会结束旧会话。会话及终端字节只在内存中传输。
