# 导出行情 CSV

`import "github.com/injoyai/tdx-pull/export"`

本包把 SDK 已返回的标准行情列表写成带 UTF-8 BOM 的 CSV。以 `bars` 和 `trades` 分别表示同一证券的 `*tdx.KlineResp` 与 `*tdx.TradeResp`，请先检查查询结果和错误。

```go
if err := export.KlinesToCSV("./output/day.csv", "sz.000001", "平安银行", bars.List); err != nil {
    return err
}
return export.TradesToCSVForCode("./output/trades.csv", "sz.000001", trades.List)
```

- `KlinesToCSV` 接收 `[]tdx.Kline`。日线时间列留空，分钟线保留源日期和时分。未知成交额留空。
- `TradesToCSVForCode` 接收 `[]tdx.Trade`。日期缺失时留空，时间输出到分钟。优先使用已有成交额。标准分笔有价格但无成交额时，按价格乘成交量计算。
- 价格和金额表头以元为单位，股票成交量为股，沪深 ETF、LOF 为份，可转债为张。直接调用 `TradesToCSV(filename, rows)` 时，成交量表头固定为股。
- 带代码的两个导出函数会用 SDK 推断六位裸码的市场以确定单位，K 线 CSV 保留传入的代码。市场可能有歧义时请传完整代码。

上述函数创建父目录并覆盖同名文件。

## 年度导出

使用 [export.Trade](../README.md#历史分笔下载与-csv-导出) 下载历史分笔并合成 1、5、15、30、60 分钟线。`Source` 接收 `pull.Trade`，`Dir` 指定输出目录，`CodeName` 可选。`PullYear` 导出一年，`Pull` 按年执行指定年份区间。重导前先检查日历覆盖及各文件的每日记录数，全部文件写完并关闭后才逐个替换。
