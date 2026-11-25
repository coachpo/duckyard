# App Package v1

包作者提供 `app.yaml` 和 `compose.yaml`。清单字段、类型和必填项以 [App Schema](../schemas/app.schema.json) 为准，允许的 Compose 字段以 [Compose Schema](../schemas/compose.schema.json) 为准。[Whoami](../catalog/whoami/) 是可安装的最小示例。

## 目录和清单

每个包占用本地 Catalog 的一个直属非隐藏子目录。两份源文件须为常规文件，各自只含一个 YAML 对象，不使用重复键、锚点或别名。大小限制分别适用于每份源文件及其规范化表示。同一包 ID 和版本只能出现一次。任何包无效都会阻止 Server 加载 Catalog。[包加载、解析及大小限制](../internal/apppackage/package.go)

## 受控 Compose

包只能引用已声明的配置与存储，不依赖 Host 上的项目 `.env`，也不能要求特权或任意宿主机挂载。只把 Secret 用作服务环境值。需要可重复拉取同一镜像内容时使用 digest。省略 `command` 沿用镜像默认命令，显式的 `command: []` 会清除默认命令。

同一部署内的服务不能发布相同的宿主机端口与协议组合。HTTP 健康探测必须能唯一选中一个已发布的 TCP 端口，可由 ingress 补齐服务和目标端口。Agent 从 Host 的回环地址发起 GET，收到 2xx 才算成功。容器内的 Docker 健康检查可以另行声明，其非零时长至少为 1ms。包校验通过后，具体实例配置仍可能导致端口冲突或探测目标不唯一。[跨文件引用、端口和探测规则](../internal/apppackage/compose.go)

存储声明与 Compose 挂载的源和容器内目标必须匹配。存储变量后缀取大写 ID，连字符换成下划线。ID 为 `data` 时也接受 `${HOMELAB_DATA_DIR}`。安装失败和普通卸载都会保留声明式数据。`backup` 只标记备份意图。权限和数据目录见[状态与重启](operations.md#状态与重启)。

CPU 下限受 Linux 调度配额约束，实际可用的上限取决于目标 Host。配置和 Secret 展开、实际存储路径变长，都可能使部署超过大小限制。[清单校验与探测默认值](../internal/apppackage/manifest.go) · [部署大小限制](../internal/apppackage/limits.go) · [部署定义](../internal/apppackage/plan.go) · [超限处理](api.md#agent-协议)

## 配置与敏感值

安装时省略配置使用包默认值，必填项须有值。允许空字符串或 `false` 的字段会保留这些显式输入。整数以 JSON 数字传输，须保留有符号 64 位精度。字符串和 Secret 可包含 LF 和 CRLF。`path` 表示容器内的绝对路径，宿主机存储须另行声明。

修改配置以实例当前 Release 保存的包定义为基础，即使 Catalog 已更新，已有实例仍沿用原定义。补丁的修订和提交规则见[实例和生命周期](api.md#实例和生命周期)。

敏感字段不能在清单中设置默认值。Release 仅保存 Secret 引用，Server 加密保存值，只经 mTLS 交付给执行该任务的 Host。实例详情只显示已配置的敏感字段名称。拥有该 Host 的 Docker 管理权限就能看到容器环境中的值。诊断时使用任务事件和实例日志。日志会遮蔽匹配的 Secret 文本，多行值按非空行片段匹配。

## 验证包

在仓库根目录，先按 [API 示例准备](operations.md#api-示例准备) 定义 `api`。以下请求只校验包。要将包加入或更新到 Catalog，还需放好本地文件并重启 Server。

```sh
jq -n --rawfile app catalog/whoami/app.yaml --rawfile compose catalog/whoami/compose.yaml \
  '{appYaml:$app,composeYaml:$compose}' |
  api -H 'Content-Type: application/json' --data-binary @- "$base/api/v1/apps/validate" | jq
```

包格式的本地检查见[贡献指南](../CONTRIBUTING.md#本仓库验证入口)，实际 Compose 行为按[安装并验证 Whoami](operations.md#安装并验证-whoami) 验收。
