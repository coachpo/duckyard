# 沿用已卸载实例的数据

> **读取时机**：修改数据沿用的归属或搬迁流程之前
> **适用路径**：`internal/server/inheritance*.go`、`internal/agent/inherited_data*.go`

`GET /api/v1/hosts/{id}/retained-data?packageId={packageId}` 返回 `200` 和候选实例数组。候选字段见[候选定义](../../internal/server/inheritance.go)。候选实例须在该 Host、属于该包 ID、已卸载且尚未被其他部署接替。该实例或沿来源链向前查到的某个实例须有声明了存储的 Release。即使候选实例从未安装成功，数据仍可能保留在更早的部署中。没有候选时返回 `[]`，Host 不存在时返回 `404 NOT_FOUND`。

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
| `409 AGENT_UPGRADE_REQUIRED` | 目标 Host 未声明 `dataInheritanceSupported`。先确认已收到心跳，再检查 Agent 版本和状态目录的[搬迁条件](../operations.md#状态与重启)，后者的原因见 Agent 日志。只有沿用数据的安装要求此能力。 |

受理前拒绝的安装不会创建实例或 Operation，也不会占用来源。受理后，找不到来源数据时 Operation 返回 `INHERITED_DATA_MISSING`，挂载不满足搬迁条件时返回 `INHERITED_DATA_UNMOVABLE`，路径检查、目录读写或同步失败时返回 `AGENT_STORAGE_ERROR`。详情见目标 Host 的 Agent 日志，修复后可对原实例执行 Start。[数据位置和挂载要求](../operations.md#状态与重启) · [故障排查](../operations.md#监控和排障)

## Agent 协议

继承部署的非卸载任务携带 `inheritDeploymentIds`，按直接来源到最早来源的顺序列出部署 ID。卸载任务省略来源链。能接管数据的 Agent 在心跳中上报 `dataInheritanceSupported: true`，Server 据此受理沿用数据的安装，继承部署的后续操作不再检查该字段。领取时的能力检查见 [HTTP API](../api.md#agent-协议)。
