# Catalog 与 Marketplace

Catalog 汇合内置包和各 Git 来源的包。查询详情和安装均按来源、包 ID 与版本选择。省略来源时使用内置包；只有内置包且该 ID 下只有一个版本时，才可省略版本。见[来源与选择规则](../../internal/server/marketplaces.go)和[安装请求](../../internal/server/instances.go)。

列表与详情中的 `requiresManagedStartup` 表示安装该包是否要求目标 Host 宣告[托管启动能力](managed-startup.md)。它来自包定义，选择 Host 前即可读取，无需先填写配置或 Secret。最终以 Server 受理请求时的能力检查为准。

安装 Git 包时，可把所见包的 `source.commit` 作为 `expectedSourceCommit` 提交。快照变化会返回 `409 CATALOG_SNAPSHOT_CHANGED`，须重新读取并确认后再提交；省略时使用当前快照。给内置包传入非空 commit 会返回 `422 INVALID_EXPECTED_SOURCE_COMMIT`。同一幂等键重放已受理的原请求仍返回原 Operation。

`GET /api/v1/instances/{id}` 的 `source` 来自实例当前 Release。内置包的来源 ID 是 `builtin`；Git 包包含安装时的仓库地址、所选 ref（如有）和实际 commit。来源同步、移除、修改实例配置及卸载都不改变这份来源。Release 缺少来源记录时省略该字段。

## Marketplace

添加来源时可指定 ref，短分支名或标签名会保存为完整 ref。URL 不合法返回 `422 INVALID_REPOSITORY_URL`；拉取或校验失败返回 `422 MARKETPLACE_IMPORT_FAILED`，均不注册来源。

来源列表和添加响应中的 `syncRevision` 是该来源的同步修订号，初始为 0。每次保存同步结果（成功或失败）时加 1。同一来源正在同步时，再次同步返回 `409 MARKETPLACE_SYNC_IN_PROGRESS`，不改变修订号。

同步只在整份快照通过验证后替换原包。成功时返回更新后的来源并清除 `syncError`。失败时，`422 MARKETPLACE_SYNC_FAILED` 的 `detail` 说明原因，`marketplace` 返回本次保存的来源，包含 `syncRevision` 和 `syncError`；`commit` 和 `syncedAt` 保持为上次成功值。列表与同步响应乱序到达时，对同一来源 ID 保留修订号较大的结果，不能用上次成功时间判断两次失败的先后。

移除来源只影响 Catalog 中可安装的包。已提交的安装和后续实例操作使用 Release 中保存的包。[包的发布与校验](../app-package.md#发布到-git-marketplace)
