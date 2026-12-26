# 行情同步跨包集成测试

测试通过公开接口连接 `tdx` SDK、`pull`、元数据查询、导出和存储。输入来自固定样本、内存连接和本地临时数据库，无需真实行情服务器。

| 文件 | 验证内容 |
| --- | --- |
| [api_contract_test.go](api_contract_test.go) | 日线、分钟线及 `pull.Config` 的 JSON 字段名 |
| [market_registration_test.go](market_registration_test.go) | 自定义市场注册、快照路由、共享品类键、自动发现和显式证券落库 |
| [adjusted_export_test.go](adjusted_export_test.go) | 指数前后复权、均价与 CSV 导出的成交量单位 |
| [consistency_test.go](consistency_test.go) | 证券代码、复权、交易日历、成交额缺失值、港股基金存储与跨午夜分钟聚合 |
| [minute_sync_test.go](minute_sync_test.go) | 对比全量、增量和历史回补，重开 SQLite 后核对每根分钟线及年度覆盖 |
| [finance_history_test.go](finance_history_test.go) | 本地 ZIP 读取、财报版本、每日估值、增量与回补、失败隔离及重试 |

[internal/testutil](../../internal/testutil/store.go) 提供与根包测试共用的内存存储替身。元数据获取和显式保存的独立测试见 [metadata_test.go](../../metadata_test.go) 与 [storage/sqlite/metadata_test.go](../../storage/sqlite/metadata_test.go)。

从 `tdx-pull` 项目根目录运行以下命令。

```sh
go test ./tests/integration
go test -race ./tests/integration
```

`go test ./...` 会包含这些用例。`go test .` 只运行根包测试。需要临时挂载 SDK 市场定义的专项验收见[验收说明](../acceptance/README.md)。
