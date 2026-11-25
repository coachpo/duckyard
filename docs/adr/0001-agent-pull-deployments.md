# 0001 · 中心 Server 与主动连接的 Host Agent

## 背景

管理员需要从一个界面管理多台 Homelab Linux Host。Host 可能位于 NAT 或家庭网络后。首版要求每个实例有明确的放置位置和独立的数据，管理服务断线时，已部署应用仍能在原 Host 运行。

## 决策

Server 维护 Host Registry、期望状态和任务队列。管理员为每个 Instance 选择一台 Host。该 Host 的 Agent 用一次性令牌注册，之后使用独立的 mTLS 凭据，通过 HTTPS 长轮询主动领取任务。Agent 在本机用 Docker Compose 部署，Docker Engine 负责运行容器。Host 离线时保留原放置和本机数据。

## 原因

主动连接无需在 Agent 上开放管理端口，适用于家庭网络、VPN 和 NAT。长轮询可以复用 HTTPS 客户端、心跳和任务重试机制。本机执行使应用能在 Server 不可用时继续运行。手动放置让管理员明确实例和持久化数据的位置，也避免因 Host 失联而在另一台 Host 重复启动应用。
