# 托管启动

托管启动的包需要目标 Host 上报 `managedStartupSupported`。Host 未宣告该能力时，提交部署返回 `409 AGENT_UPGRADE_REQUIRED`。领取时的能力检查见 [HTTP API](../api.md#agent-协议)。实例详情的 `services` 可显示各服务状态，初始化任务成功退出时显示 `completed`，失败时显示 `failed` 及可用的 `exitCode`。操作和终态事件的 `failure` 可包含 `service`、`phase`、`reason`、`exitCode` 和经过脱敏的有限诊断。确认失败原因后，使用 Start 重试未完成的初始化。同一个安装幂等键仍查询原 Operation。[包的启动与重试契约](../app-package.md#依赖与初始化)
