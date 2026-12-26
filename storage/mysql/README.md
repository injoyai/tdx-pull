# MySQL 存储

`github.com/injoyai/tdx-pull/storage/mysql` 提供 MySQL 8 后端。为每个数据集准备一个独立的数据库，并授予建表、读写和查看相关表结构的权限。连接串采用 [go-sql-driver/mysql DSN](https://github.com/go-sql-driver/mysql#dsn-data-source-name) 格式，须指定数据库名。可通过环境变量传入，并在 DSN 中设置 `timeout`、`readTimeout` 和 `writeTimeout`。

## 同步行情

```go
import (
    "context"
    "os"

    pull "github.com/injoyai/tdx-pull"
    "github.com/injoyai/tdx-pull/storage/mysql"
    "github.com/injoyai/tdx/v2"
)

func syncExample(ctx context.Context, pool tdx.ClientPool[tdx.StClient]) error {
    store, err := mysql.New(os.Getenv("TDX_PULL_MYSQL_DSN"))
    if err != nil { return err }
    defer store.Close()

    service, err := pull.New(&pull.Config{
        Store: store, Pool: pool,
        Codes: []string{"sz.000001"},
        StartAt: "20260101", Day: true, Minute: true,
    })
    if err != nil { return err }
    defer service.Close()
    return service.UpdateContext(ctx, true)
}
```

应用负责创建和关闭行情连接池。一个 `Store` 可以并发使用。停止所有使用者后再关闭存储。相同数据集请保持连接地址及库名一致，任务身份不含用户名、密码和连接参数。

## 行情分表

`mysql.New(dsn)` 连接指定数据库并初始化公共表。第一次写入非空行情时才创建对应的行情表。查询和空批次不建表。日线按市场和品类分表，分钟再按源时间中的四位年份分表。

| 市场和品类 | 日线 | 2026 年分钟 |
| --- | --- | --- |
| 上海股票 | `sh_stock_day` | `sh_stock_minute_2026` |
| 深圳股票 | `sz_stock_day` | `sz_stock_minute_2026` |
| 北京股票 | `bj_stock_day` | `bj_stock_minute_2026` |
| 上海基金 | `sh_fund_day` | `sh_fund_minute_2026` |
| 上海指数 | `sh_index_day` | `sh_index_minute_2026` |
| 香港股票 | `hk_stock_day` | `hk_stock_minute_2026` |
| 中金所期货 | `cff_future_day` | `cff_future_minute_2026` |

表名使用 SDK 的市场简称和证券品类。沪深 ETF、LOF 均归入各自市场的 `fund`。SDK 未区分品类的美股使用 `us_other`，国际指数使用 `wi_index`。未注册的自定义市场按 `other` 处理，名称包含特殊字符或超长时使用稳定的短标识。

调用 `QueryMinute` 时直接传入起止时间即可。查询包含两个端点，跨年时按时间升序合并已有年表，缺年跳过。单次分钟写入只影响指定源年份，数据与覆盖状态同事务提交。

如果年表缺失或表内已无该证券的记录，`QueryMinuteCoverage` 返回空，后续历史扫描不会因旧覆盖标记跳过该年。再次写入时只采用新批次的覆盖范围。若仍有部分记录，存储层无法据此判断年内缺口，请指定起止日期回补。

日线和分钟表都以 `(market, code, stamp)` 为主键。市场和代码按字节区分，每段最多 512 字节。日期格式为 `YYYY-MM-DD`，分钟格式为 `YYYY-MM-DD HH:MM`。价格和金额保留原币种，成交额缺失时写 SQL NULL。分钟表另有 `source` 列记录来源。

## 公共表

| 表 | 保存内容 |
| --- | --- |
| `codes`、`gbbq`、`finance`、`refresh` | 证券代码、股本事件、最新基本面和刷新时间 |
| `finance_report`、`finance_day` | [历史财报版本和每日指标](../../docs/storage.md#历史基本面) |
| `calendar`、`workday` | 日历来源、覆盖区间和交易日 |
| `coverage`、`scan` | 按证券和源年份保存的分钟覆盖范围、是否启用补线和空扫描 |
| `progress`、`locks` | 更新进度、市场定义指纹和事务锁定行 |

使用 InnoDB 和 utf8mb4。打开数据库时检查公共表，首次读写已有行情表时检查该表。引擎、必需字段的类型和可空性、文本字符集或唯一键不符合要求时会报错。检查结果在当前 Store 中缓存，外部调整表结构后请重新打开 Store。

建表独立于写事务，回滚后可能保留空表。不会自动迁移旧表或修改已有表结构。需要其他表结构或分表策略时，由应用实现 [storage.BarStore](../README.md)，并用 [storagetest](../storagetest/README.md) 验证。

元数据由应用显式保存。获取快照后调用 `ReplaceCodes`、`ReplaceGbbq`、`ReplaceFinance` 或 `SaveWorkdays`。读取使用 `LoadCodes`、`LoadGbbq`、`LoadFinance`、`LoadWorkdays`，参数及替换范围与 SQLite 一致。各读取方法均使用同一事务内的数据及刷新状态。代码和股本事件的有效空快照会清除指定范围内的旧记录。基本面按证券替换，每只证券必须有一条有效记录。

## 隔离验证

使用单独的 MySQL 测试实例。将不指定数据库名的测试 DSN 放入 `TDX_PULL_MYSQL_TEST_DSN`。测试账号需要建库、删库、建表、读写、修改测试表和创建触发器的权限。每个用例创建随机命名的测试库，只清理本次创建成功的库。未提供该变量时跳过数据库用例。

```bash
GOWORK=off go test -race -count=1 ./storage/mysql
```
