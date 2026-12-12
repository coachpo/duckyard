# Catalog 与 Marketplace

Catalog 汇合内置包和各 Git 来源的包。查询详情和安装均按来源、包 ID 与版本选择。省略来源时使用内置包；只有内置包且该 ID 下只有一个版本时，才可省略版本。见[来源与选择规则](../../internal/server/marketplaces.go)和[安装请求](../../internal/server/instances.go)。

安装 Git 包时，可把所见包的 `source.commit` 作为 `expectedSourceCommit` 提交。快照变化会返回 `409 CATALOG_SNAPSHOT_CHANGED`，须重新读取并确认后再提交；省略时使用当前快照。给内置包传入非空 commit 会返回 `422 INVALID_EXPECTED_SOURCE_COMMIT`。同一幂等键重放已受理的原请求仍返回原 Operation。

## Marketplace

添加来源时可指定 ref，短分支名或标签名会保存为完整 ref。URL 不合法返回 `422 INVALID_REPOSITORY_URL`；拉取或校验失败返回 `422 MARKETPLACE_IMPORT_FAILED`，均不注册来源。

同一来源正在同步时，再次同步返回 `409 MARKETPLACE_SYNC_IN_PROGRESS`。同步只在整份快照通过验证后替换原包。`422 MARKETPLACE_SYNC_FAILED` 的 `detail` 说明原因；来源列表可查最近的同步错误，`commit` 和 `syncedAt` 保持为上次成功值。

移除来源只影响 Catalog 中可安装的包。已提交的安装和后续实例操作使用 Release 中保存的包。[包的发布与校验](../app-package.md#发布到-git-marketplace)
