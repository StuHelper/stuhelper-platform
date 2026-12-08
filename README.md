# StuHelper Platform

<!-- updated: 2026-12-09 -->

StuHelper 的公共 Go 框架，提供模块注册与可用性探测、HTTP 路由与 RFC 9457 `ProblemDetails` 错误处理、`OpenTelemetry Go SDK` 监控接入、PostgreSQL 18 公共 Outbox、动作资格求值、管理员角色授权及跨模块操作记录汇总。正式服务入口由私有 `stuhelper-backend` 组装，各业务模块通过公开接口接入。

## 本地运行与检查

需要 Go 1.27.4、Node.js 24.22.1、pnpm 10.33.4、PostgreSQL 18 和 actionlint 1.7.12。精确版本见[工具链清单](https://github.com/StuHelper/stuhelper/blob/develop/architecture/toolchains.yaml)。

```bash
make setup
make run
```

`make run` 启动 `examples/server`。监听地址默认 `127.0.0.1:8080`，可用 `STUHELPER_LISTEN` 配置。启用模块通过 `STUHELPER_MODULES` 指定，公开示例默认只有 `platform`。配置未知模块会导致启动失败。

`/healthz` 检查进程存活，`/readyz` 检查关键模块及其必需依赖，`/api/v1/system/capabilities` 返回本轮完整的可用能力列表。能力列表支持公开强 `ETag`，列表未变化时返回 304。探测超过时限时返回 503 `capabilities_unavailable`。

公开示例未注入身份和授权适配器，访问受保护的 `/api/v1/admin/modules` 返回 503 `identity_unavailable`。已接入身份时，通用路由分别返回 401 `authentication_required`、403 `permission_denied` 或 503 依赖故障。

```bash
bash scripts/check-with-postgres.sh
```

检查脚本创建仅监听 Unix 套接字的临时 PostgreSQL 集群，自动设置 `STUHELPER_PLATFORM_TEST_DSN`、执行 `make check` 并清理集群。非 Debian 系统可以用 `STUHELPER_TEST_PG_BIN` 指定 PostgreSQL 程序目录。直接运行 `make check` 需要调用者提供隔离测试库。

`make check` 默认设置 `GOWORK=off`，依次检查生成文件一致性、仓库规则、文档规则（`pnpm run check:docs`）、OpenAPI 兼容性、包导入边界、脚本单测和 Go 格式，随后执行 `go vet`、竞态测试、构建和工作流检查。场景与测试函数登记在 [module.yaml](module.yaml)。

`make test` 仅运行 Go 竞态测试，也需要隔离测试库。契约兼容性默认与 `HEAD` 比较，可设置 `CONTRACT_BASE_REF=origin/develop` 检查候选变更。

## 模块装配与公共设施

`module.Definition` 声明模块标识、版本、接口主版本、必需依赖、可选依赖、能力级依赖和生命周期。`application.New` 接收模块、路由和访问控制适配器并通过 Fx 装配。模块启停在修改配置并重启后生效。

宿主可用 `telemetry.New` 初始化 OpenTelemetry，通过 `application.Modules.Telemetry` 挂载 HTTP 观测和 `/metrics`。配置 `pgxpool` 时把 `PGXTracer()` 赋给 `ConnConfig.Tracer`，并通过 `ObservePool` 注册连接统计。

数据库观测省略 SQL 正文、绑定参数、连接详情和原始错误。指标端点随观测一起启用，由宿主在部署入口限制访问。

`cache` 提供有容量上限和 TTL 的泛型防击穿缓存，支持按键、条件、前缀和全量失效。`ratelimit` 提供有界键控令牌桶。`transport` 提供 RFC 9457 `WriteProblem` 和强 `ETag` 协商。受保护的读接口先验证会话、权限、对象可见性和配额，再调用 `RespondConditionalJSON`。

```bash
GOWORK=off go run ./examples/extension
```

该示例额外注册一条返回合成状态的公开路由。通用 HTTP 路由共享单次请求的可用性判断并生成请求 ID，支持带自身访问控制的显式 HEAD 路由。停机时 HTTP 使用独立排空预算，为模块停止钩子留出时间。

`module.Remote.Definition` 通过 `GET /internal/v1/module` 校验模块标识、接口主版本和约定能力，后台探测维护短期可用性状态。开始探测时遇到暂时故障，宿主仍可启动，相关能力暂停。启动探测识别到配置或协议错误时，组合启动失败。

## 契约与持久化

| 契约 | 用途 |
| --- | --- |
| [platform.openapi.yaml](contracts/platform.openapi.yaml) | 健康、能力和模块状态 |
| [module.openapi.yaml](contracts/module.openapi.yaml) | 远程模块握手 |
| [eligibility.openapi.json](contracts/eligibility.openapi.json) | 动作资格规则、学校矩阵、覆盖重置和用户预检 |
| [admin.openapi.json](contracts/admin.openapi.json) | 管理角色、授权和操作记录 |
| [policy.openapi.json](contracts/policy.openapi.json) | 动态配置 Schema、当前值、修订和回滚 |

```bash
make generate
make check-generated
```

生成脚本使用 `oapi-codegen` 和 `openapi-typescript`。接口变更先修改契约，再生成 Go 代码并同步更新跨端 `@stuhelper/sdk`；Web、Admin 与微信小程序统一通过锁定版本的 `@stuhelper/sdk` 调用平台接口。正式发行组合见[根仓发行记录](https://github.com/StuHelper/stuhelper/releases)。

`postgres` 在 `platform` schema 保存资格规则、安装事实、审计、配置修订和幂等回执。迁移账号执行升级，宿主通过数据库就绪检查后接收流量。

运行账号对 `system_policies`、`outbox_events` 和 `inbox_revisions` 拥有 `SELECT, INSERT, UPDATE`，对 `system_policy_revisions` 和 `inbox_receipts` 拥有 `SELECT, INSERT`，对 `policy_requests` 拥有 `SELECT, INSERT, DELETE`。

`outbox.New` 绑定模块自有 schema，由迁移账号执行 `Queue.SchemaSQL()`。运行账号在该 schema 内写队列、消费收据和修订游标。业务、审计与 `Enqueue` 同事务提交，relay 监听提交后的 PostgreSQL 通知并定期补读。

失败进入退避时暂停同一聚合，满 24 小时转人工。人工重投沿用原事件 ID。消费方在业务事务中调用 `RecordInbox`，跳过重复或过期事件。

`policy.NewPlatformRegistry` 注册平台参数，也接受各模块追加自己的 Schema。宿主把运行池传给 `postgres.PolicyRepository`，用 `policy.NewStore` 创建 Store，并传给 `application.Modules.Policies`。同时注入现有的身份验证适配器和 `admin.Service`，应用负责挂载配置路由和监听失效通知。

配置写入需要 `platform.policies.manage`、`Idempotency-Key`、当前作用范围的 `expected_revision` 和修改原因。首次修改或建立学校覆盖时修订是 0。

学校规则可继承全站值。回滚把历史值写为新修订，初始历史值可用修订 0 恢复。安全准入和配额读取失败时关闭放行，展示参数可显式启用最近有效值回退。

修改配置存储 SQL 后，用 `sqlc 1.31.1` 执行 `sqlc generate -f postgres/sqlc.yaml` 重新生成 Go 查询。

`eligibility` 以已验证的登录账号和调用方提供的业务事实求值。资料购买和会员购买分别配置，默认都要求校园资格，调整购买条件时下载规则和已有权益各自按原规则处理。发布课程评价的初始条件为校园资格和手机号。动作资格预检不会查询个人选课。

资格配置来源依次为学校覆盖、全站配置和初始默认值。学校动作的规则版本同时记录本校修订和该动作的全站基准修订。保存覆盖或恢复继承须提交当前动作版本，过期版本返回 409。

将同一 Policy Store 传给 `eligibility.CachedRules.Policies` 后，规则缓存读取 `platform.eligibility_cache_ttl_seconds`（默认 5 秒）和 `platform.eligibility_cache_max_entries`（默认 4096 项）。当前进程写入或重置规则后立即使缓存失效，读取失败时直接返回错误。

安装事实独立于模块启停。经核实从未安装的模块可初始化为从未安装，安装事实只向已安装状态推进。每次都从数据库读取，记录缺失或读取失败时按未知处理。

管理员授权、审计留存、宿主接入和验证范围见[管理角色与操作记录](docs/development/admin-operations.md)。项目级设计、规格与工作区说明见 [StuHelper 文档导航](https://github.com/StuHelper/stuhelper/blob/develop/docs/README.md)。

本仓新增依赖及其许可证见 [第三方组件声明](THIRD_PARTY_NOTICES.md)。
