# Duckyard v1 离线流程核对与验收记录

**2026-12-12 · 基于 `94718257a8e6ce6922b6a2a2ec20443589218f8d` 的未提交工作区。** 环境为 macOS arm64、Go 1.26.12、Node.js 24.21.0、Playwright 1.63.0、Chromium 153.0.8010.12。以下是本地代码与模拟边界的证据，不是 Linux、Docker、真实 Git 来源或服务器验收。

## 流程清单

“实现”依据入口、调用方和实现代码；“已有覆盖”列代表性仓库测试，不表示它们都运行过。“本次”只列本轮实际验证的行为。Go 使用新临时目录、SQLite、测试证书、`httptest` 和运行时替身。浏览器测试拦截管理 API 和终端 WebSocket，未连接实际部署。代码入口：[Server 路由](../internal/server/server.go) · [Agent](../internal/agent/agent.go) · [Web 路由](../duckyard-web/src/main.tsx) · [浏览器规格](../duckyard-web/tests/browser.spec.mjs)。

| 入口与实现 | 结果与失败收敛 | 已有覆盖 | 本次离线验证 |
| --- | --- | --- | --- |
| 已实现：Server 启动 → [状态库](../internal/server/store.go)、[证书](../internal/server/pki.go)、Web 登录 | 打开私有状态和 Catalog；会话失效需重新登录，注销关闭会话流 | `TestMissingAuthorityPreservesEnrolledHostTrust`、[会话测试](../internal/server/session_test.go) | 缺 CA 拒绝、健康检查 200、未登录 401、跨源拒绝、Cookie 流结束与独立 Basic 流继续；浏览器迟到的 401 不撤销新登录 |
| 已实现：Hosts → [令牌与注册](../internal/server/hosts.go) → [Agent 身份](../internal/agent/client.go) → 心跳 | 令牌绑定公钥；同钥重试获得原身份，其他公钥或过期令牌被拒 | `fixture.enroll`、`TestEnrollmentRejectsExpiredAndUnknownTokens`、`TestAgentReportsEnrollmentRejection` | 临时 CA 签发、Agent 经测试 mTLS 发送心跳并领取任务；同钥重放 201、异钥 409、过期 401；浏览器注册引导 |
| 已实现：Host 管理、系统资源 → [Host 视图](../internal/server/hosts.go) | 标签可保留或替换；维护阻止新安装。连接状态与 Docker 就绪独立 | [Host 测试](../internal/server/hosts_test.go)、`TestHostCPUPercentIgnoresInvalidSamples` | 维护 409 且无任务；CPU 按核加权；在线但 Docker 不可用仍计入容量，过期后不汇总、单机仍可读上次值 |
| 已实现：作者 `validate`、管理 API 校验、内置 [Whoami](../catalog/whoami/) → [包解析](../internal/apppackage/package.go) → 计划 | 无效索引或 Compose 不可导入；实际配置仍需校验 | `TestValidateCommand`、`TestWhoamiCatalogPackage`、`TestValidateAppAcceptsEscapedPackageDocuments` | 本机 CLI 退出 0/1/2；拒绝大小写混用索引和必然冲突的探测绑定；允许跨协议及独立可选目标，已存快照可读但无效配置不能部署 |
| 已实现，部分验证：Marketplaces → [拉取和校验](../internal/apppackage/marketplace.go) → [来源与快照](../internal/server/marketplaces.go) | 整份同步成功才替换，失败保留可用快照；移除来源不撤销已有 Release | `TestMarketplaceSnapshotsAndAgentTasks`、[Git 夹具](../internal/server/marketplaces_test.go) | Git 命令替身下，注册 201、坏索引同步 422 保留原 commit 和包，修复后同步 200、移除 204。浏览器验证并发拒绝、列表 503 和迟到回执。未跑真实 Git 传输 |
| 原部分实现，已补齐：Catalog 选择来源、版本、Host → [安装表单](../duckyard-web/src/inventory.tsx) → [安装事务](../internal/server/instances.go) | 检查快照、维护、托管启动能力及端口；拒绝不入队。受理返回 202，不等于应用可用 | `TestManagedStartupRequiresAgentSupportAndReportsJobFailure`、`TestHostPortsStayReservedUntilUninstall` | 两种来源列表/详情、缺能力 409、能力恢复、普通包离线排队、旧 commit 409、同键重查、异正文冲突；Web 对明确拒绝与丢失回执分别处理 |
| 已实现：[队列](../internal/server/agent.go) → 原 Host 领取 → [本地回执](../internal/agent/storage.go) → 事件和结果 | 一实例一任务；Docker 故障暂停派发；重启接续、先补报，不重复执行不确定的 Restart | `TestHostScopedQueueSurvivesServerRestart`、`TestRecoveryDeliversUnreportedResultBeforePolling` | 重发同一任务、跨 Host 404、旧代次 409、HEAD 不领取、能力过滤、乱序事件不回退、补报重试及 `RESTART_UNCERTAIN` |
| 已实现：[普通安装与生命周期](../internal/agent/operations.go) → Compose → 健康验证 | Start、Stop、Restart 与停止态改配置；失败清理或回滚，独立保留任务诊断 | `TestInstallVerifiesRunningPackagesWithoutHealthSignals`、[停止态测试](../internal/agent/stopped_config_test.go) | 连续稳定采样、重启/替换、退出码、探测失败、端口冲突、清理前脱敏和不可归属时不猜服务；停止态更新不启动 |
| 已实现：[托管启动](../internal/agent/startup.go) → 依赖、初始化 → 常驻服务 | 不越过失败依赖；Start 重试未完成任务，Restart 保留已完成任务 | `TestManagedStartupReportsAndRetriesTheFailedJob`、`TestManagedStartupRecoversExitedJobWithoutRepeatingIt` | 两种副本顺序均为 degraded，不能误报启动或停止成功；回滚按原运行服务判断。初始化退出 23 后中断，依赖随后失败仍保留原结果；新重试重新检查依赖 |
| 已实现：[配置编辑](../duckyard-web/src/instances.tsx) → 修订补丁 → 候选 Release → Agent | 不可变、旧修订和冲突端口拒绝；执行成功才切换配置和端口 | `TestConfigRevisionCommitsOnlySuccessfulRelease`、[配置测试](../duckyard-web/tests/config.test.mjs) | 保留 64 位整数、空值和混合换行；并发刷新后格式等价的整数不入补丁；失败草稿不保存 Secret；失败保留原修订，重试成功才递增 |
| 已实现：卸载、重装 → [来源归属](../internal/server/inheritance.go) → [目录搬迁](../internal/agent/inherited_data.go) | 保留数据和历史，ID 不复用，同 Host 同包显式接替；被认领来源不可再选 | [Server 沿用测试](../internal/server/inheritance_test.go)、[Agent 搬迁测试](../internal/agent/inherited_data_test.go) | 旧 ID 和重复认领拒绝、跨版本沿用、来源链、中断恢复；真实临时目录哨兵保留，挂载信息模拟。缺目录时不重建空数据，恢复后可再提交 |
| 原部分实现，已补齐：Applications / 实例 → [操作历史](../duckyard-web/src/operation-history.tsx) → 详情和事件 | 可找回已卸载实例、查看重试前失败；操作状态与健康分开 | `TestOperationEventStreamEndsAfterTerminalPhase`、`TestReplayedAndLateOperationEventsLeaveOperationUnchanged` | 全局最近 100 条已被其他实例占满时，按实例仍返回此前的卸载和安装；浏览器验证筛选、重试、详情返回、等待终态及空列表 |
| 已实现：[观测采集](../internal/agent/monitor.go) → 心跳 → [日志、资源、SSE](../internal/server/telemetry.go) | 采样缺失保留旧值，显式空日志清空；其他 Host 或旧代次不能覆盖 | `TestStateOnlyCompletionKeepsTelemetry`、`TestCompletionPreservesLaterSameGenerationHeartbeat` | 采集轮转与分批、Secret 遮蔽、部分报告、新旧观测竞争、SSE 终态关闭和会话失效。未验证真实容器数据 |
| 已实现：[实例终端](../duckyard-web/src/terminal.tsx) → [Server 中继](../internal/server/terminal.go) → [Agent](../internal/agent/terminal.go) | 会话绑定管理员、Host、代次和容器；被替换或不再可用时拒绝，生命周期变更时回收 | `TestTerminalAttachmentBindingAndFrames`、`TestDockerTerminalShellSelection` | 测试 WebSocket、Unix socket 替身及浏览器分别覆盖目标、shell、尺寸、重连、注销、回收；未启动真实 shell |
| 已有部署入口，运行未核实：[命令](../cmd/)、[systemd](../deploy/systemd/)、[Compose](../deploy/compose/)、[镜像](../Dockerfile) | Server 管理控制端状态，Agent 执行本机任务 | [实机方案 D01/D02](colima-e2e.md#多-host-和-linux-安装入口) | 本机、Linux arm64 和 amd64 编译；未启服务、构建镜像或部署 |

[v1 范围](../README.md#项目现状)之外的备份恢复、应用升级、自动 ingress、跨 Host 迁移、独立管理 CLI、证书轮换和接管已有部署，在当前管理路由和 Web 入口中未实现。包校验命令、配置回滚及同 Host 数据沿用不等同于这些功能。

## 扩展与调用方

| 原有缺口 | 可观察结果 | 受影响契约 |
| --- | --- | --- |
| 后续操作覆盖了 Web 上的最近一次操作入口 | 全局与实例历史均可回到旧任务；全局列表还可打开已卸载实例 | 复用 `GET /operations`、`?instanceId=`、单任务及事件接口；未改变存储与列表上限 |
| 同 ID、版本的包来自不同来源，当前 Catalog 无法证明安装时的内容 | 实例显示固定的来源与完整 commit；移除来源、配置成功或失败后仍可核对 | [实例详情](api/catalog.md)新增可选 `source`，只读当前 Release，不从当前 Catalog 补填，不传给 Agent |
| 填完安装表单后才知道 Host 不支持所选包 | 选择 Host 即可见能力缺口；收到支持该功能的心跳后可提交，保留输入 | [Catalog](api/catalog.md)列表和详情新增 `requiresManagedStartup`，使用现有 Host 心跳；Server 仍决定是否受理 |
| 普通 Compose 命令失败后清理现场，错误无法追溯 | 可确定故障服务时保留 `applying` 及有限的脱敏容器错误；不转发命令原始输出 | 复用 `TaskResult.failure`、Operation 和终态事件 |

存储修复在 Agent 本地执行记录中使用 `storageInitialized` 标记，区分尚未准备数据的部署与首次配置已准备数据、但回滚后没有旧配方的部署。内部 Go 函数 `apppackage.Materialize` 增加了是否允许创建数据目录的参数。未改变数据目录布局、Agent 任务格式或数据库表结构。

## 实跑证据

[跨模块回归](../internal/agent/controller_flow_test.go)从临时包和新注册的 Host 开始。安装 → 卸载 → 沿用后可读取原哨兵；重复认领返回 `409 INHERIT_SOURCE_CLAIMED`。移开子目录后 PATCH 受理但终态为 `AGENT_STORAGE_ERROR`，修订 1、端口 8081 和原 Release 保持，原位置仍空缺。还原目录后重试到修订 2、端口 8082；模拟 8083 绑定失败，回滚到修订 2。卸载后仍读到五条接替实例操作及相同的脱敏终态诊断。端口数字是 API 中的绑定，不是实机连通性证明。

下列命令从仓库根执行；Web 命令在 `duckyard-web/` 执行。使用本地缓存工具链、`GOPROXY=off`、`GOTOOLCHAIN=local`、`GOFLAGS=-mod=readonly` 和 npm 离线模式。`$trial` 表示本轮新建的临时目录，构建未覆盖已有 `dist/`。

```sh
go test -race -count=1 -json -skip '^Test(ValidateMarketplace|FetchMarketplace|Marketplace)' ./...
go test -race -v -count=1 ./internal/server -run '^Test(SystemStatusSeparatesConnectivityFromDockerReadiness|OperationHistoryFiltersBeforeLimitAndIncludesRetiredInstances)$'
go test -race -v -count=1 ./internal/agent ./internal/server -run '^Test(RetainedDeploymentConfigRecovery|ConfigureReleaseFromExistingSnapshot)$'
go test -race -v -count=1 ./internal/server -run '^Test(CatalogShowsAgentRequirementsBeforeInstall|InstanceShowsPinnedSourceAfterCatalogRemovalAndConfigChanges)$'
go test -race -count=1 -v ./internal/apppackage -run '^TestValidateMarketplaceMatchesGitPathCase$/^(index|Unicode_normalization)$'
go test -race -count=1 ./cmd/duckyard-server ./internal/apppackage ./internal/server -run '^Test(ValidateCommand|Probe.*|StaticPort.*|VariablePort.*|Package.*Default.*|SnapshotStill.*|CatalogShowsAgentRequirementsBeforeInstall|InstanceShowsPinnedSourceAfterCatalogRemovalAndConfigChanges|ValidateAppAcceptsEscapedPackageDocuments)$'
```

六条命令退出码均为 0。首条按 JSON 汇总 160 个顶层测试（Agent 86、Server 44、包 29、命令 1）；第二条补测新增的系统状态和历史窗口，合计 **162 个不同顶层测试**。第三、四条在整理跨模块夹具、增加旧快照断言和 Git 命令替身后定向复验。第五条仅验证两个不创建 Git 提交的子用例。第六条在细化端口冲突诊断后复验包、命令和管理 API。复验不重复计数，结果不代表未过滤的全套测试。

| 检查 | 结果 |
| --- | --- |
| `go vet ./...`，后续按改动检查 `./internal/agent`、`./internal/server`、`./internal/apppackage`；`gofmt -l` 检查改动 Go 文件；`git diff --check` | 均退出 0，无格式差异或空白错误 |
| `go build -o "$trial/local-check/" ./cmd/...`；另以 `CGO_ENABLED=0 GOOS=linux` 分别设置 `GOARCH=arm64`、`GOARCH=amd64` 构建至各自临时目录 | Server、Agent 均通过；`file` 核对 Mach-O arm64 和两种静态 ELF |
| 本机构建的 `duckyard-server validate --json <临时目录>` | Whoami 索引和跨协议探测退出 0；大小写冲突、同协议探测冲突按预期退出 1，分别指出 `unknown field "Packages"; use name and packages` 和 `publish host port 80 twice for the same protocol`；目录不存在按预期退出 2 |
| `npm test`、`npm run test:browser` | 12/12 和 72/72 通过。浏览器规格包含拒绝、刷新失败、迟到响应和键盘交互 |
| `npm run build -- --outDir "$trial/web-final"` | 类型检查及打包通过。非阻塞提示：输出目录在项目外，不自动清空；lucide-react 的 `"use client"` 触发 `MODULE_LEVEL_DIRECTIVE` |
| Chromium 在本地打包产物上拦截静态资源和 API 请求 | Applications、历史、实例及两种安装对话框在 320、390、641、768、1024、1280 px 均无横向溢出；未连接真实 Server |

### 复现及修正期间的关键失败输出

| 触发条件 | 关键输出 | 最终证据 |
| --- | --- | --- |
| 数据目录不可用仍更新配置、重放未清理 | `success=true code="" commands=[pull stop up]`；`replayed change: code="AGENT_STORAGE_ERROR" commands=[] remaining=1` | `TestConfigRequiresPreviouslyMaterializedData`、`TestInterruptedChangeDoesNotReplaceMissingStorage`、`TestFailedConfigurationWithoutPriorRecipeRecovers` 通过 |
| 同服务一运行一退出，反转行序 | `verified stopped despite mixed replicas` / `verified running despite mixed replicas`；`mixed replicas after rollback: previously running=true code="HEALTH_CHECK_FAILED"` | `TestManagedReplicasCannotMaskAStoppedContainer` 通过 |
| 重放退出的初始化任务，依赖又发生故障 | `Service:db Phase:applying Reason:unhealthy`；`wrong initialization failure after replay` | `TestManagedStartupRecoversExitedJobWithoutRepeatingIt` 保留 migrate 的 23；曾在调整中出现 `TestManagedStartupStillRejectsMissingInheritedHealthcheck` 意外成功，复用首次观测后也通过 |
| 诊断缺失或错误归属 | `missing restart evidence: <nil>`；`attributed an unrelated container failure to the application` | `TestInstallVerifiesRunningPackagesWithoutHealthSignals`、`TestPlainComposeFailureKeepsOnlyAttributableContainerErrors` 通过 |
| 索引、探测与旧快照 | `ambiguous index keys: 0 {"valid":true,"problems":[]}`；`accepted a probe whose only target forces a port conflict: <nil>`；`could not read existing package` | 导入和具体配置分开校验；CLI、`TestProbeSelectionRequiresAUsablePublishedPort` 通过 |
| Web 并发修订、保留 ID、来源重读 | `'01' !== '9'`；`'fixture'` 与 `'fixture-reused'` 不符；`0 !== 1`（迟到同步覆盖较新来源） | Chromium 复核补丁、改名、切换 Host、迟到回执及 503 后重试通过 |
| 托管启动、来源、历史原无显示或重试丢键 | `list=false detail=false want managed startup=true`；`got source {ID: Name: RepositoryURL: Ref: Commit:}`；`waiting for getByRole('link', { name: 'Operation history' })`；`an unchanged retry must reuse the original key` | [快照测试](../internal/server/snapshot_test.go)、历史 API、浏览器用例通过 |
| 新跨模块夹具初编译 | `"net/http" imported and not used` | 去掉未用导入后重跑通过 |

## 未验证与阻塞

- **Git 传输受限。** [包](../internal/apppackage/marketplace_test.go)和 [Server](../internal/server/marketplaces_test.go) 中 10 个顶层测试的完整执行会在临时 Git 仓库创建提交，本轮未整项执行。要复跑原测试，需单独允许仅在新临时夹具中产生 Git 提交。索引、存储快照与 UI 替身不能证明真实 HTTPS/SSH、ref 解析或远程同步。
- **实机验收未授权。** 对照 `bea5b8ea26f4cbd36c43677d3612856488d2aed5`、`b39b80d81bb4c63db67855b5e8f400f50b54af64` 与 HEAD 的差异及工作树，Web 共用请求和 Host 影响 E01–E05，包与来源影响 M01–M07，实例、启动与恢复影响 A01–A08、F01–F08，部署和终端联动涉及 T01–T03、H01。D01/D02 还依赖 Linux 单元及镜像。需另行授权独立 Linux 测试 Host、专用状态目录和测试引擎，按[实机方案](colima-e2e.md)分场景验证。未改动实机通过提交或评估基点。
- **本轮未覆盖。** 仅运行 Chromium。锁定版 Playwright 期望的 Firefox 和 WebKit 构建不在本机缓存；若需复验，准备对应浏览器后使用 [Web 验证入口](../duckyard-web/CONTRIBUTING.md)。会话到期使用测试时限，未实际等待默认的 12 小时。
