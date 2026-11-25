# 0003 · 动态 Git Marketplace

## 背景

将外部应用接入只在启动时加载的 Catalog，需要管理员在 Server 上检出仓库、复制包或修改 Catalog 路径，再重启 Server。管理员需要能在 Web 中管理多个外部来源，并继续显式选择应用的目标 Host。

## 决策

管理员可以在 Server 运行期间注册、同步和移除 Git Marketplace。注册一个来源只会让通过校验的包进入 Catalog。创建实例仍需一次独立的安装操作，由管理员选择包和目标 Host。

Server 从一份已验证的 Git 快照解析安装请求，并将实际采用的包随 Release 保存。已有实例继续使用各自的 Release。

## 取舍

动态注册让调整外部来源无需修改 Server 的启动配置或重启服务。分开注册和安装使管理员可以先浏览包，再决定放置位置，延续 [ADR 0001](0001-agent-pull-deployments.md) 的手动放置决策。

一次安装只读取一份快照，因此同步与安装并行时仍有明确的包内容和来源。保存 Release 的包快照需要控制端保留运行实例所用的定义，也使管理员能在来源变更、暂时不可用或移除后继续管理已有实例。[Catalog 与 Release 的契约](../../ARCHITECTURE.md#catalog-和-release)
