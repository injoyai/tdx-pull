# 行情记录与元数据快照

`import "github.com/injoyai/tdx-pull/model"`

[拉取服务](../README.md) 和 [存储接口](../storage/README.md) 共用这些类型。自定义存储可直接引用本包，无需引入 SQLite。

| 数据 | 类型 | 关键约定 |
| --- | --- | --- |
| 证券身份 | `Code` | 按 `Market` 和 `Code` 共同隔离数据。通过 `pull.ParseCode` 或 `Service.ParseCode` 生成 |
| 日线和分钟线 | `KlineDay`、`KlineMinute` | `Time` 使用源日期或源日期时分。成交量沿用统一客户端单位，`Amount=nil` 表示未知 |
| 分钟来源 | `KlineMinute.Source` | 空值为原生行情，`MinuteSourceTrade` 为分笔合成 |
| 历史检查 | `MinuteCoverage`、`MinuteEmptyScan` | 区分已扫描范围与暂时无数据的检查时间 |
| 代码快照 | `CodeSnapshot` | 以 `Exchanges` 界定替换范围，记录为 `CodeModel` |
| 股本事件 | `GbbqSnapshot` | 以 `Codes` 界定证券范围，`Gbbq` 复用 SDK 的 `protocol.Gbbq` |
| 最新基本面 | `FinanceSnapshot` | `Rows` 用完整证券代码索引 SDK 的 `FinanceInfo`，每个请求代码对应一条记录 |
| 历史基本面 | `FinanceHistory` | 单只股票的 `FinanceReport` 按报告期及版本升序，`FinanceDay` 按日期升序。缺失的每日指标为 nil |
| 历史日历 | `WorkdaySnapshot` | 限定市场、来源和覆盖日期闭区间 |

`ValidateDays` 和 `ValidateMinutes` 用于检查记录及源时间格式。分钟校验还检查指定年份。需检查写入范围、处理空批次或提交覆盖状态时，按[行情契约](../docs/storage.md#行情契约)执行。

快照的 `Validate()` 可检查范围和记录。有效的空代码或股本快照可以清除明确范围内的记录，获取失败时要保留原快照。参阅[快照发布和生命周期](../docs/data-architecture.md#数据流)。
