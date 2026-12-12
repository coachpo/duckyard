# App Package v1

包作者提供 `app.yaml` 和 `compose.yaml`。清单字段、类型和必填项以 [App Schema](../schemas/app.schema.json) 为准，允许的 Compose 字段以 [Compose Schema](../schemas/compose.schema.json) 为准。[Whoami](../catalog/whoami/) 是可安装的最小示例。

## 目录和清单

每个包占用一个目录。内置 Catalog 从启动配置指定的目录加载直属非隐藏子目录。两份源文件须为常规文件，各自只含一个 YAML 对象，不使用重复键、锚点或别名。大小限制分别适用于每份源文件及其规范化表示。同一来源内的包 ID 和版本只能出现一次。无效的内置包会阻止 Server 启动。[包加载、解析及大小限制](../internal/apppackage/package.go)

## 发布到 Git Marketplace

项目配套的应用包维护在独立仓库 [coachpo/duckyard-apps](https://github.com/coachpo/duckyard-apps)，其中的 `packages/bark/` 是完整示例。添加或手动同步 Marketplace 后，包即可供安装。

在仓库根目录提交 `marketplace.yaml`，声明来源显示名称和可安装包目录。

```yaml
name: Duckyard Apps
packages:
  - packages/bark
```

每项路径从仓库根目录开始，使用 `/` 分隔。索引与包文件须为同一 Git commit 中的普通文件。索引仅接受一个 YAML 对象，`name` 最多 128 字节，`packages` 明确列出目录（允许空列表）。Server 校验索引中每个目录内的 `app.yaml` 和 `compose.yaml`。任一包无效时整次同步失败，错误列出所有无效的条目，管理员仍可安装上一份快照中的包。要同时发布同一包的多个版本，请为每个版本声明一个目录。

推送前，在仓库根目录用 Server 的二进制检查 Marketplace：

```sh
duckyard-server validate .
```

没有本地二进制时，可以用 [Server 镜像](operations.md#docker-compose)检查：`docker run --rm -v "$PWD:/repo:ro" ghcr.io/coachpo/duckyard-server:edge validate /repo`。

命令按导入时的规则逐个检查索引列出的包，列出全部问题。参数可以是仓库目录或其中的 `marketplace.yaml`，`--json` 输出 `valid` 和 `problems`（每项含 `path`、`message`）。退出码 `0` 表示通过，`1` 表示有问题，`2` 表示无法检查，此时 stdout 无输出。命令读取工作区，未提交的改动也会被检查，而 Server 导入的是推送后的 commit。路径的大小写须与索引一致；在 macOS 上只改大小写的重命名要用 `git mv`，否则 Git 不会记录。

## 受控 Compose

包只能引用已声明的配置与存储，不依赖 Host 上的项目 `.env`，也不能要求特权或任意宿主机挂载。只把 Secret 用作服务环境值。需要可重复拉取同一镜像内容时使用 digest。省略 `command` 沿用镜像默认命令，显式的 `command: []` 会清除默认命令。

同一部署内的服务不能发布相同的宿主机端口与协议组合。HTTP 健康探测必须能唯一选中一个已发布的 TCP 端口，可由 ingress 补齐服务和目标端口。Agent 从 Host 的回环地址发起 GET，收到 2xx 才算成功。容器内的 Docker 健康检查可以另行声明，其非零时长至少为 1ms。Compose 应用变更后，常驻服务须在约 50 秒内全部运行、Docker 健康状态离开 `starting` 并通过 HTTP 探测，否则操作以 `HEALTH_CHECK_FAILED` 结束；镜像拉取、依赖等待和 Compose 操作共用 12 分钟。只声明 `test` 的健康检查沿用 Docker 默认的 30 秒间隔，应用在首次检查时尚未就绪就要等下一次检查，容易超出期限，应把 `interval` 设为数秒。安装时如果没有 HTTP 探测且 Docker 未提供健康信号，间隔约 1 秒的连续两次采样须看到同一批常驻容器在运行，且启动时间不变。短暂的持续运行不能替代健康检查。除 Secret 以外的必填字段都有默认值时，校验会用默认配置渲染一次部署（必填的 Secret 以占位值代替），默认值之间的端口冲突或探测歧义因此在发布前即可发现；通过校验后，具体实例配置仍可能导致端口冲突或探测目标不唯一。监听地址可引用字符串或枚举字段，枚举的每个选项都必须是 `127.0.0.1` 或 `0.0.0.0`。宿主机端口应做成配置字段，方便管理员避开同一 Host 上已占用的端口。[跨文件引用、端口和探测规则](../internal/apppackage/compose.go) · [验证期限](../internal/agent/operations.go) · [Host 端口保留](api/host-ports.md)

存储声明与 Compose 挂载的源和容器内目标必须匹配。存储变量后缀取大写 ID，连字符换成下划线。ID 为 `data` 时也接受 `${HOMELAB_DATA_DIR}`。安装失败和卸载都会保留声明式数据。安装同包的新实例时可显式沿用同一 Host 上已卸载实例的数据。相同存储 ID 沿用原目录，新增 ID 创建空目录，旧包独有的目录随数据移入但不会挂载。`backup` 只标记备份意图。权限和数据目录见[状态与重启](operations.md#状态与重启)。

CPU 下限受 Linux 调度配额约束，实际可用的上限取决于目标 Host。配置和 Secret 展开、实际存储路径变长，都可能使部署超过大小限制。[清单校验与探测默认值](../internal/apppackage/manifest.go) · [部署大小限制](../internal/apppackage/limits.go) · [部署定义](../internal/apppackage/plan.go) · [超限处理](api/deployment-size.md)

## 依赖与初始化

服务可用 `depends_on` 名称列表声明启动顺序，或使用映射为每项指定条件。映射中的 `service_started` 等待容器运行，`service_healthy` 等待依赖自己的 Docker 健康检查通过，`service_completed_successfully` 等待声明了 `x-duckyard-init: true` 的任务退出且退出码为 0。依赖必须属于同一包且不能成环。服务运行期间仍需要某个依赖时，应直接声明该依赖及其就绪条件。

`service_healthy` 可使用 Compose 中声明的检查或镜像自带的 `HEALTHCHECK`。如果依赖运行后没有可用的健康检查，Operation 会报告 `HEALTH_CHECK_FAILED`，`failure.reason` 为 `healthcheck_missing`。发布前应按包实际引用的镜像核对检查是否可用。

初始化服务使用固定镜像、命令和必要的配置。包负责生成初始配置、执行迁移，并让未完成任务可以安全重试。使用声明式目录保存结果，必要时让初始化服务为目录设置应用所需的所有权。任务运行成功后，Agent 保留容器的退出状态，用于诊断、恢复和判断后续启动是否需要初始化。

同一部署中的成功任务在 Start、普通 Restart 和后续配置更新中继续视为完成。对失败的安装执行 Start 会重新尝试未完成任务。普通 Restart 只重启常驻服务，仍检查它们声明的依赖。Agent 中断后会重新观察容器和已记录的尝试，接续仍在运行的任务，并保留本次尝试已经产生的退出结果。初始化输入应在包中声明为不可变。

初始化容器的退出状态是完成依据。Host 清理已退出的容器后，Start 会把缺少完成记录的任务按未完成处理。此时 Restart 会返回初始化不完整。

顶层 `configs` 用 `content` 声明随 Release 固定的文件。服务通过 `configs` 中的 `source` 和容器内绝对 `target` 获得只读文件。文件内容按字面值交付，可以包含脚本和多行配置。实例密钥由包声明为 Secret，按服务显式引用在 `environment` 中。应用可把生成的配置写入自己的托管存储目录。

## 配置与敏感值

安装时省略配置使用包默认值，必填项须有值。允许空字符串或 `false` 的字段会保留这些显式输入。整数以 JSON 数字传输，须保留有符号 64 位精度。字符串和 Secret 可包含 LF 和 CRLF。`path` 表示容器内的绝对路径，宿主机存储须另行声明。

修改配置以实例当前 Release 保存的包定义为基础，即使 Catalog 已更新，已有实例仍沿用原定义。补丁的修订和提交规则见[实例和生命周期](api.md#实例和生命周期)。

敏感字段不能在清单中设置默认值。Release 仅保存 Secret 引用，Server 加密保存值，只经 mTLS 交付给执行该任务的 Host。实例详情只显示已配置的敏感字段名称。拥有该 Host 的 Docker 管理权限就能看到容器环境中的值。诊断时使用任务事件和实例日志。日志会遮蔽匹配的 Secret 文本，多行值按非空行片段匹配。

## 验证包

在仓库根目录，先按 [API 示例准备](operations.md#api-示例准备) 定义 `api`。以下请求只校验包。内置目录由 Server 启动时加载。

```sh
jq -n --rawfile app catalog/whoami/app.yaml --rawfile compose catalog/whoami/compose.yaml \
  '{appYaml:$app,composeYaml:$compose}' |
  api -H 'Content-Type: application/json' --data-binary @- "$base/api/v1/apps/validate" | jq
```

从已有 Compose 应用迁入包时，使用包含待验包的 Marketplace 快照，从 Catalog 安装到测试 Host。记录来源 commit、包版本和安装 Operation 的终态，再验证至少一项能代表该应用用途的操作，记录其结果。容器运行状态和通用健康检查作为佐证。涉及外部服务时，注明使用的测试依赖和尚未验证的环节。

包格式的本地检查见[贡献指南](../CONTRIBUTING.md#本仓库验证入口)，实际 Compose 行为按[安装并验证 Whoami](operations.md#安装并验证-whoami) 验收。
