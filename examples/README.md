# 行情同步与复权示例

使用 Go 1.25 或更高版本，从 `tdx-pull` 项目根目录运行。先查看参数并编译示例，以下命令不连接行情服务器。

```sh
go run ./examples/GetQFQKline -h
go run ./examples/pull -h
go test ./examples/...
```

## 计算复权与换手率

[GetQFQKline](GetQFQKline/main.go) 读取标准股票的股本事件和全部可用日线，使用同一份日线计算前复权、后复权和复权因子。程序打印最近五根复权日线，能查到股本时再输出股本及可用的换手率。

```sh
go run ./examples/GetQFQKline -code sh.600519
```

## 同步行情到 SQLite

[pull](pull/main.go) 默认串行同步 `sz.000001` 的日线和 1 分钟线，首次拉取从一个月前开始。指定证券并开启日线时，程序会回读并打印已保存的日线。进度和错误写到标准错误。

```sh
# 仅同步两只证券的日线
go run ./examples/pull -minute=false sz.000001 sh.000001

# 仅同步分钟线，指定首次拉取的起始日和存储目录
go run ./examples/pull -day=false -since 20261201 -dir ./output/minute sz.000001
```

- 默认写入 `./output/pull/`。重复运行会更新同名数据库。可用 `-dir` 指向已有的兼容目录，示例不会自动搬迁数据。格式要求见[存储说明](../docs/storage.md)。
- `-day` 和 `-minute` 至少启用一项。`-force` 可提前拉取，仍按市场更新窗口去重，详见[收盘后更新](../README.md#收盘后更新)。
- 全市场同步需显式传入 `-all`，不能同时指定证券。标准名录包含尚未匹配品种规则的代码，缺少成交量倍率时对应任务会报错。可明确指定证券，或在应用的 `ListCodes` 中按所需周期和换算规则筛选。
- `-market` 从 JSON 读取 `protocol.MarketDef`，启动时注册额外的 7727 市场。示例命令为 `go run ./examples/pull -market ./market.json demoex.Aa12`。配置字段和用法见[自定义市场](../README.md#复用-7727-日线和分钟-k-线)。

两个示例的实际查询均需联网。可用历史范围取决于证券、交易日和行情服务器。
