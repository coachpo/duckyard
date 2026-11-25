# 部署术语

| 术语 | 在 Duckyard 中的含义 |
| --- | --- |
| Marketplace | 由管理员通过 Git 注册的 Catalog 来源，包含一个可用 commit 及该 commit 中通过校验的包。 |
| App Package | 用来源、包 ID 和版本标识的可安装应用定义。它声明服务、配置接口和存储，可以安装到不同的 Host。 |
| Instance | 管理员操作的应用身份，有自己的期望状态、最近观测和当前配置修订。卸载后仍保留身份和操作历史。 |
| Deployment | 一个 Instance 在一台指定 Host 上的放置。每个 Instance 有一个 Deployment，其 Compose Project 保持稳定，部署代次随新的变更递增，用于区分同一部署的新旧任务与观测。 |
| Release | 某个 Instance 的一版部署，包含包定义快照、包来源、部署计划、普通配置及 Secret 引用。后续修改配置会产生候选 Release。 |
| Operation | 针对某个 Instance、Host、Release 和部署代次的一次操作，记录安装、配置更新或生命周期操作的进度及结果。 |
