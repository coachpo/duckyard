# Catalog 与 Marketplace

`GET /api/v1/apps` 返回内置包和各 Git 来源的包。清单附带 `source`，字段见[来源定义](../../internal/server/marketplaces.go)。短分支名或标签名保存为完整 ref。用 `GET /api/v1/apps/{appId}?sourceId={sourceId}&version={version}` 查询指定包。安装将同一组标识作为 JSON 字段提交。省略 `sourceId` 会选择 `builtin`。内置来源的包 ID 只有一个可用版本时可省略 `version`。Git 来源必须指定版本。

安装 Git 包时，可将所见包的 `source.commit` 作为 `POST /api/v1/instances` 的 `expectedSourceCommit` 提交。若来源已切换快照，Server 返回 `409 CATALOG_SNAPSHOT_CHANGED`，客户端应重新读取包并确认后再提交。省略该字段时使用当前快照。给内置来源传入非空 commit 会返回 `422 INVALID_EXPECTED_SOURCE_COMMIT`。带相同幂等键重放已受理的原请求仍返回原 Operation。

| Marketplace API（相对 `/api/v1`） | 成功响应 |
| --- | --- |
| `GET /marketplaces` | `200`，列出已注册的 Git 来源及最近一次同步失败的原因（如有）。 |
| `POST /marketplaces` | 接收 `repositoryUrl` 和可选的 `ref`。验证首份快照后返回 `201` 和来源。 |
| `POST /marketplaces/{id}/sync` | 拉取并验证配置指向的 ref，原子替换快照，返回 `200` 和新来源。 |
| `DELETE /marketplaces/{id}` | `204`，移除该来源及其可安装包。 |

添加失败返回 `422 MARKETPLACE_IMPORT_FAILED`，此时来源尚未注册。同步失败返回 `422 MARKETPLACE_SYNC_FAILED`，`detail` 给出失败原因，索引或包无效时逐项列出所有无效的条目，`commit` 和 `syncedAt` 保持为上次成功值。对同一来源重复发起正在执行的同步会返回 `409 MARKETPLACE_SYNC_IN_PROGRESS`。已提交的安装和后续实例操作使用 Release 中保存的包。包的校验和发布方法见 [App Package](../app-package.md#验证包)。
