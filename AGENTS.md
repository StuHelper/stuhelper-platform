# 工程约定

更新日期：2026-12-09。

遵循 [StuHelper 根仓工程约定](https://github.com/StuHelper/stuhelper/blob/develop/AGENTS.md)。本仓库维护 StuHelper 公共 Go 框架、HTTP 与监控中间件、PostgreSQL 18 公共基础设施和跨模块 Outbox，不包含具体业务领域的私有规则或线上配置。

## 职责与技术约束

- 基于 PostgreSQL 18 提供 `pgx/v5`（`pgxpool`）、`OpenTelemetry Go SDK`（`otelhttp`、`otelpgx`、`Prometheus`）、RFC 9457 `ProblemDetails`、`ETag` 条件请求辅助与 `UUIDv7` + `FOR UPDATE SKIP LOCKED` 公共 Outbox（或 `River`）。
- 进程内防击穿与限流统一封装 `golang.org/x/sync/singleflight`、`hashicorp/golang-lru/v2/expirable` 和 `golang.org/x/time/rate`，不在框架层重复编写自研缓存或限流实现。
- 修改平台公开接口时，先改 `contracts/` 下的 OpenAPI 文件，再执行 `make generate` 生成 `oapi-codegen v2` Strict Server 代码并同步更新 `@stuhelper/sdk`，禁止手改生成文件。
- `examples/server` 用于公开应用联调和示例运行，不引入私有模块源码或生产凭据。

## 本地验证

- 正式 Go 构建与检查必须设置 `GOWORK=off`。
- 执行 `make setup` 后运行 `bash scripts/check-with-postgres.sh` 验证文档规则、隔离 PostgreSQL、竞态测试与契约兼容，并在 [module.yaml](module.yaml) 的 `scenario_tests` 登记真实测试函数名。
