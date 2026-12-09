# 第三方组件声明

<!-- updated: 2026-12-10 -->

本仓通过 Go 模块引入以下公共设施。锁定版本见 [go.mod](go.mod) 和 [go.sum](go.sum)。

| 组件 | 用途 | 上游许可证 |
| --- | --- | --- |
| [HashiCorp golang-lru](https://github.com/hashicorp/golang-lru) | 有界缓存和冷键回收 | MPL-2.0 |
| [Go x/sync](https://pkg.go.dev/golang.org/x/sync/singleflight) | 合并并发读取 | BSD-3-Clause |
| [Go x/time](https://pkg.go.dev/golang.org/x/time/rate) | 令牌桶限流 | BSD-3-Clause |
| [Masterminds squirrel](https://github.com/Masterminds/squirrel) | 动态筛选查询构建 | MIT |
| [OpenTelemetry Go](https://github.com/open-telemetry/opentelemetry-go) 与 [Go Contrib](https://github.com/open-telemetry/opentelemetry-go-contrib) | 链路、指标、HTTP 中间件和 Prometheus 导出 | Apache-2.0 |
| [otelpgx](https://github.com/exaring/otelpgx) | PostgreSQL 链路和连接池指标 | Apache-2.0 |
| [pressly goose](https://github.com/pressly/goose) | PostgreSQL 版本化迁移执行 | MIT |
| [Prometheus Go client](https://github.com/prometheus/client_golang) | 指标采集端点 | Apache-2.0 |
| [sqlc](https://github.com/sqlc-dev/sqlc) | 从 PostgreSQL 查询生成 Go 代码 | MIT |
