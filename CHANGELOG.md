# 变更记录

## 0.1.0 - 2026-11-28

- 单管理员可以在 Applications 中管理多台 Host 上的实例，在 Catalog 安装应用时选择目标 Host。
- 支持通过 HTTPS 注册 Linux Agent、查看 Host 连接与 Docker 状态、管理标签和维护状态，以及查看应用健康、日志和资源。
- 支持安装、配置更新、启动、停止、重启和卸载。管理员可查看操作进度和历史。卸载后保留声明式数据。
- 提供 `homelab.dev/v1` App Package、JSON Schema、固定镜像内容的 Whoami 示例，以及 Server 和 Agent 的 systemd 单元。
- Server 提供 `linux/amd64` 和 `linux/arm64` 容器镜像及 Compose 文件。镜像包含 Web 和内置 Catalog，由 GitHub Actions 在 main 分支和版本标签上发布到 GHCR。
- 管理员可在 Web 添加、同步和移除 Git Marketplace，来源可填写 HTTPS、`ssh://` 或托管平台给出的 `git@host:path` 地址，包括配置了只读访问的私有来源。SSH 来源使用 Server 自身的 SSH 环境。添加来源后即可在 Catalog 安装其中的包。
- 包作者可用 `duckyard-server validate` 在推送前检查 Marketplace 仓库。检查和同步失败时都会列出所有无效的条目。
- 实例详情提供容器 Web Terminal，支持自动选择 shell，也可手动选择 `sh`、`bash` 或 `ash`。
- 多容器包可以等待依赖就绪并运行一次性初始化任务。失败时可查看具体服务和原因，修复后可从原实例重试未完成的任务。
- 安装和配置更新在提交时拒绝同一 Host 上其他实例已保留的端口，停止的实例仍保留其端口。实例详情列出全部端口绑定，Host 详情列出已发布的端口，安装和配置表单提示该 Host 已占用的端口。

### 修复

- 日志量大时仍能看到近期输出。任务完成后，较新的实例状态和已有资源采样得以保留。
- 过大的部署在受理前报错。历史超限任务失败后，同一 Host 的其他任务仍可执行，原实例仍可卸载并保留数据。
- 已有 Host 注册时，缺失原 CA 的 Server 会拒绝启动并保留公开 CA。浏览器会话注销或过期后，已打开的日志和任务事件流随之关闭。
- Web 编辑配置时保留有符号 64 位整数、允许的空字符串和混合 LF/CRLF。单独切换 Host 维护状态会保留原标签。实例即使健康，最近一次任务失败也会出现在 **Needs attention**。
- 校验包时即可发现能预先确定的端口冲突和健康探测歧义。Whoami 支持非默认容器端口。包中显式指定空命令可以清除镜像的默认命令。
