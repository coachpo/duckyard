# Host 端口保留

同一 Host 上，未完成卸载的实例按端口和协议保留其当前 Release 发布的宿主机端口，停止或安装失败的实例同样保留。排队或执行中的配置更新还保留目标 Release 的端口。两种允许的监听地址相互重叠，因此保留不区分地址。安装或配置更新要发布已被保留的端口时，返回 `409 PORT_CONFLICT`，`detail` 指明占用的实例，不创建实例或 Operation。Server 看不到 Host 上不受 Duckyard 管理的进程，这类占用要到 Docker 绑定时才发现，Operation 以 `PORT_CONFLICT` 失败。

实例详情和列表的 `ports` 列出当前 Release 的全部宿主机端口绑定。目标 Release 与当前 Release 不同时，`pendingPorts` 列出排队或执行中的目标 Release 的绑定。成功后以新 Release 的端口作为 `ports`，失败后仍以原 Release 为准。
