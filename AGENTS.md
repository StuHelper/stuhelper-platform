# 工程约定

更新日期：2026-12-09。

遵循 [StuHelper 根仓工程约定](https://github.com/StuHelper/stuhelper/blob/develop/AGENTS.md)。本仓库维护 StuHelper 公共 Go 运行时框架、通用 HTTP/观测中间件、PostgreSQL 18 基础设施与跨模块标准 Outbox，不承载具体业务规则或生产配置。

## 专属边界与约束

- 采用 PostgreSQL 18 基线，提供 `pgx/v5`（`pgxpool`）、`OpenTelemetry Go SDK`（`otelhttp`、`otelpgx`、`Prometheus`）、RFC 9457 `ProblemDetails`、`ETag` 协商辅助与标准 `UUIDv7` + `SKIP LOCKED` Outbox（或 `River`），废除私有 `DiagnosticHook`。
- 进程内缓存与限流统一封装 `golang.org/x/sync/singleflight`、`hashicorp/golang-lru/v2/expirable` 与 `golang.org/x/time/rate`，不自研通用轮子。
- 平台级公开契约先改 `contracts/` 下的 OpenAPI，再执行 `make generate` 生成 `oapi-codegen v2` Strict Server 代码，禁止手改生成文件。
- `examples/server` 保留给公开应用联调与演示，不引入私有模块源码或生产凭据。

## 本地验证

- 正式 Go 构建与检查必须设置 `GOWORK=off`。
- 在本仓执行 `make setup` 后运行 `bash scripts/check-with-postgres.sh` 验证隔离 PostgreSQL、竞态测试与契约，并在 [module.yaml](module.yaml) 的 `scenario_tests` 登记真实测试函数名。
