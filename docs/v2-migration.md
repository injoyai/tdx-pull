# 从 tdx SDK 迁移到 tdx-pull

模块路径为 `github.com/injoyai/tdx-pull`，根包名为 `pull`。按[本地安装与联调](../README.md#本地安装与联调)安装 `v0.3.0`，或通过 Go 工作区联调本地源码。

## 从 v0.2.0 升级

- `TradeFallback` 按日线日期补分钟，成交量为零的日期也会补。要补齐已完成年份中原先跳过的日期，请同时指定 `StartAt` 和 `EndAt` 回补。
- **不兼容变更**。已移除 `model.MinuteCoverage.IntradayVolumeChecked`，调用方须删除对该字段的引用。新建的分钟覆盖表只保存进度和补线类型。原 MySQL `coverage` 表的 `volume_checked` 列必填且无默认值，无法直接使用新写入方式。库不自动迁移旧表。
- 基本面沿用元数据流程。调用 `Service.FetchFinance(ctx, codes)` 后用 `ReplaceFinance` 保存最新快照，通过 `LoadFinance` 回读。内置后端初始化时创建 `finance` 表。历史财报不在此流程内。
- [历史财报和每日估值](../README.md#历史财报和每日估值) 单独调用 `Service.SyncFinanceHistory`。内置后端自动创建 `finance_report` 和 `finance_day`，自定义后端启用此功能时实现 `storage.FinanceStore`。历史记录从财务包建立，最新快照不参与回填。
- 使用支持历史基本面的存储时，缺少行情市场、区间写入接口或自定义行情单元不支持回补等错误由 `Update` 系列方法返回。财务回补可独立使用 `ListCodes`。已有市值却缺少估值的日期可指定区间重新同步财务数据。
- v0.3.0 依赖 tdx v2.5.0。自行实现 `tdx.StClient` 的调用方需按 SDK 调整 F10 接口，使用 `GetF10Category`、`GetF10`。内置存储通过可选的 `storage.MinuteYearStore` 查找最早有分钟数据的年份，已有 `BarStore` 实现无需增加方法。
- 已移除 `Config.WriteMode`、`pull.WriteMode`、`pull.Merge` 和 `pull.InsertOnly`。原先显式选择 `Merge` 的调用方删除该配置即可。依赖 `InsertOnly` 的调用方升级前须确认允许更新已有记录，尤其是指定区间回补。新版本不提供仅插入缺失时间点的选项。
- 分笔补线写库失败后与原生分钟一样停止写入后续年份。下次增量同步会检查已部分写入的历史年份，旧空扫描不会阻止恢复。
- 不填 `StartAt` 时，`Service.Start()` 返回零值。增量和只指定 `EndAt` 的回补均不限制年限。若要保持最近两年的范围，请显式指定起始日期。自定义 `Unit` 应按不限范围处理零值，避免从公元 1 年逐年遍历。
- 不填 `StartAt` 的任务使用新的完成键，升级后会重新检查本窗口。已有日线仍从末条续拉，补齐更早的日线须指定回补区间。原先使用默认写入规则且显式指定起点的任务键不变。
- 自定义存储应支持 `MinuteEmptyScan.From` 为空字符串并原样回读。现有 `LoadUpdate/SaveUpdate` 需原样读写 `pull:minute-fallback:` 的空扫描时间和 `pull:minute-snapshot:` 的有符号 int64 快照指纹。内置 SQLite 和 MySQL 的空扫描表无需迁移。
- 不限起止日期的自动更新持续复用已查空且本地快照未变化的历史区间。复查数据源后来补充的历史时，请指定回补区间。
- 补线查询区间内没有历史日线（含仅返回当天日线）时不再推进覆盖。升级不会清除旧版已写入的完成标记。如曾遇到日线查空后整日分钟缺失，请启用 `TradeFallback` 并指定 `StartAt` 和 `EndAt` 复查受影响区间。
- 分钟增量只对待更新范围执行竞价拆分和自定义函数。回调可能只收到续拉当天的部分分钟。
- SDK 请求期间断线或连接重置会触发重试。行情阶段从第 3 次尝试开始按市场分轮重试。总尝试次数仍由 `Retry` 控制，完成回调可能比原先更晚到达。

## 从 v0.1.0 升级

v0.2.0 调整了以下公开入口，未保留旧名称。升级时同步修改应用和测试的导入及调用。现有行情表、更新标记、分钟覆盖和 CSV 文件无需转换。

| v0.1.0 调用 | v0.2.0 调用 |
| --- | --- |
| `pull.DayToPeriod`、`pull.MinuteToPeriod` | `aggregate.DayToPeriod`、`aggregate.MinuteToPeriod` |
| `pull.DayToCalendar`、`pull.CalendarPeriod` 及其四个周期常量 | 改用 `aggregate` 包中的同名函数、类型和常量 |
| `pull.MinuteToSessions`、`[]pull.TradingSession` | `aggregate.MinuteToSessions`、`[]aggregate.TradingSession` |
| `pull.NewTrade(dir)`、`pull.Trade.PullYear`、`pull.Trade.Pull` | 用 [export.Trade](#历史分笔下载与导出) 组合下载配置和导出目录。只需分笔时使用 `pull.Trade.FetchYear` |
| `s.QueryDay(...)` 等服务读写方法 | 调用 `s.Bars().QueryDay(...)` 等同名方法。独立查询可直接调用 `store.QueryDay(...)` |

聚合包的导入路径为 `github.com/injoyai/tdx-pull/aggregate`。例如导出五分钟线时，时段类型和合并函数需一起切换，原有时段参数和品种规则保持不变。详见[周期合并](../README.md#周期合并)。

重新计算日线周期时，`DayToPeriod` 和 `DayToCalendar` 都保留首日的零开盘价。旧版本会用后续交易日的开盘价替换零值。

自定义 `Unit` 仍接收 `*pull.Service`。以下方法的参数和返回值不变，接收者统一改为 `bars := s.Bars()`。如果原来直接传递 `*pull.Service` 满足读写接口，请改传 `bars`。

- 行情查询与保存使用 `LastDayTime`、`LastMinuteTime`、`QueryDay`、`QueryMinute`、`SaveDay`、`SaveMinute`。
- 分钟覆盖使用 `QueryMinuteCoverage`、`MinuteYearComplete`、`SaveMinuteComplete`、`SaveMinuteFallbackComplete`。
- 空扫描使用 `MinuteYearRecentlyEmpty`、`SaveMinuteEmptyScan`。

### 移除 HTTP 服务和客户端

**破坏性变更**。v0.2.0 移除了 `github.com/injoyai/tdx-pull/httpserver` 和 `github.com/injoyai/tdx-pull/metadata/httpclient`。仍导入这两个包的程序无法直接编译。需要继续运行原服务时，可暂时保留 v0.1.0，待调用方迁移后再升级。

- 应用可直接通过 [tdx SDK](https://github.com/injoyai/tdx) 查询远端行情。
- 原 `CodesHandler` 和元数据客户端的使用者可从存储加载快照，或调用 `Service.FetchCodes`、`Service.FetchGbbq` 获取快照，再用 [metadata](../metadata/README.md) 构造查询对象。
- 如果其他进程仍依赖原 HTTP 路由，应用需自行提供接口并处理响应格式。本次移除不改变行情存储格式或已有同步进度。

## 更新导入路径

从 SDK 拆分前的版本迁移时，替换下列导入。应用代码、测试、存储实现及生成器输入中指向同一数据类型的引用需要一起更新。旧包和新包具有不同的 Go 包路径，即使结构相同，具名类型也可能无法互相赋值。

| 原路径，相对 `github.com/injoyai/tdx/v2/` | 当前导入 |
| --- | --- |
| `extend/pull` | `pull "github.com/injoyai/tdx-pull"` |
| `extend/model` | `"github.com/injoyai/tdx-pull/model"` |
| `extend/export` | `"github.com/injoyai/tdx-pull/export"` |
| `extend/metadata` | `"github.com/injoyai/tdx-pull/metadata"` |
| `extend/storage` | `"github.com/injoyai/tdx-pull/storage"` |
| `extend/storage/sqlite` | `"github.com/injoyai/tdx-pull/storage/sqlite"` |
| `extend/storage/storagetest` | `"github.com/injoyai/tdx-pull/storage/storagetest"` |

`tdx.Client`、连接池、`protocol` 及市场注册仍从 SDK 导入。`extend/local`、`extend/spider` 和 `lib/gbbq` 也留在 SDK。旧路径没有兼容转发。

如果同时升级至拆分后的 SDK，请移除对 `lib/zip` 的导入。`gbbq.Download` 和 `gbbq.DownloadAndDecode` 在包内解压文件。`tdx.DialClientFunc` 可替换为 `func() (tdx.Client, error)`。`protocol.I64Sqrt` 和 `protocol.FloatUnit` 已移除，数值展示仍可用 `protocol.FloatUnitString`。

仅变更模块路径时，现有 SQLite 文件、元数据快照和 CSV 布局沿用原有格式。请检查应用的数据目录。切换工作目录后，相同的相对路径可能指向另一份数据。确认新旧程序指向同一预期数据集后，再启用更新任务。

## 升级至 tdx v2.3.0

tdx-pull v0.1.0 新增 [MySQL 存储](../storage/mysql/README.md)。将 `mysql.New(dsn)` 的返回值传给 `Config.Store` 即可。请使用独立数据库。日线按市场与品类分表，分钟再按源年份分表。未发布试验版的 `pull_*` 表和自定义映射不会自动读取、重命名或迁移。要沿用其他表结构，请实现 `storage.BarStore`。沿用 SQLite 时无需调整目录。两个后端之间不会自动迁移数据或完成标记。

- `protocol.Trade.Volume` 改为 `int64`，与统一行情使用相同的股、份或张。带代码的分笔和 K 线 CSV 对沪深 ETF、LOF 标注为份。手动构造分笔时同时提供 `Amount`。合成分钟、CSV、复权和换手率计算直接使用业务数量。自定义规则的倍率用于解码，`CheckedMinutes` 不再要求成交量能整除分钟倍率。
- **SDK 量额口径变化**。标准分笔的 `Standard.Volume` 从协议数量改为最小单位，增加 `Standard.Amount`。扩展 K 线的 `Extended.Trade` 为业务数量，`Extended.Amount` 为原币种金额。优先读取顶层 `Volume` 和可空的 `Amount`。标准指数和沪市板块分笔保留成交额，成交量不可用。
- 若曾单独升级 SDK 至 v2.2.0 或更高版本，同时仍使用旧版补线或 CSV 换算逻辑，请核对这些批次的量额。升级不会重写已保存的历史记录。

## v0.0.2 升级至 tdx v2.0.5-beta.2

已启用 `pull.SplitAuction` 的服务沿用原配置。有有效竞价分笔时，即使分笔与原生分钟量价不一致也会拆分。若竞价量额超过原生首分钟，保留竞价，09:31 对应的余额记为 0，此时合计可能超过原生总数。没有启用该步骤的服务仍保存原生分钟。升级不会自动重算之前的零量占位。

## 升级至 tdx v2.0.5-beta.1

- 直接引用连接类型时，把 `github.com/injoyai/ios` 和 `github.com/injoyai/ios/client` 分别改为 `github.com/injoyai/ios/v2` 和 `github.com/injoyai/ios/v2/client`。仅使用 `tdx.With*` 的调用方式保持不变。默认重试仍为三次。
- SDK 已移除分钟中间件。原来调用 `id.Use(protocol.SplitAuction, protocol.TradeFallback)` 的应用，改为对每个需要的服务调用 `s.UseMinute(id, pull.SplitAuction, pull.TradeFallback)` 并检查错误，也可以在构造服务时配置 [MinuteSteps](../README.md#历史分笔兜底股票etflof)。请在首次更新前完成配置。单独调用 SDK 的 K 线查询只返回原生分钟。
- 从自定义市场的 `InstrumentRules` 移除 `MinuteMiddlewares`。将 `protocol.MinuteFunc`、`protocol.MinuteContext` 和 `protocol.MinuteTrade` 改为 `pull` 包中的同名类型。回调的 `Bars` 为 `[]model.KlineMinute`。将原市场自带的函数放在对应服务的步骤列表中，保留原执行顺序。
- 自定义市场需同时声明正确的分笔、分钟和日线数量倍率。当时的 `CheckedMinutes` 要求每分钟业务量能按分钟倍率精确还原，不能整除时返回错误。金额已按分笔业务量计算。详见 [SDK 的分钟合成规则](https://github.com/injoyai/tdx/blob/v2.0.5-beta.2/docs/unified-client.md#标准分笔时间与分钟合成)。
- 新版 `tdx.KlineResp` 的字段有变化。`Category` 改为业务周期，日线为 9，一分钟为 7。区间结算价从 `RangeExtended.SettlementPrice` 改读 `Extended.Price`。单页不再返回 `Skipped`，需要全部可用日线时使用 SDK 的 `GetKlineAll`。

## 连接池与更新

标准行情使用 `tdx.ClientPool[tdx.StClient]`，扩展行情使用 `tdx.ClientPool[tdx.ExClient]`。池的类型参数取决于工厂函数声明的返回类型。使用以下签名即可传入 `pull.Config.Pool` 和 `ExPool`。

```go
st, err := tdx.NewPool(func() (tdx.StClient, error) {
    return tdx.DialDefault()
}, 1)
if err != nil { return err }
defer st.Close()

ex, err := tdx.NewPool(func() (tdx.ExClient, error) {
    return tdx.DialExDefault()
}, 1)
if err != nil { return err }
defer ex.Close()
```

仅创建实际需要的连接池。`DoContext` 在回调结束后归还原连接，回调不能关闭或保留借来的请求视图。服务结束后由应用关闭存储和连接池。详见 [SDK 连接池与取消](https://github.com/injoyai/tdx/blob/v2.0.5-beta.2/docs/unified-client.md#连接池与取消)。

以下各节供同时升级早期 SDK 的应用核对。已使用拆分前相同接口和数据格式的应用可以跳过。

| 旧入口 | 当前做法 |
| --- | --- |
| `extend.PullKline`、`Config.Dir` | 使用 `pull.New`，通过 `Config.Store` 传入 `storage.BarStore`。SQLite 可用 `sqlite.NewPull(dir, maxCachedEngines)` |
| `Types` | 以 `Day`、`Minute` 指定周期。日期采用 `YYYYMMDD`，回补日线或分钟时可同时给出 `StartAt` 和 `EndAt` |
| `DayKlines`、`MinKlines` | 用 `s.ParseCode` 取得 `model.Code`，再调用 `store.QueryDay` 或 `store.QueryMinute` |
| `Config.CodeCache` | 通过 `ListCodes(ctx)` 提供标准行情证券列表。显式指定 `Codes` 时跳过发现 |
| `Config.Tracker`、`Config.Workday` | `BarStore.LoadUpdate/SaveUpdate` 保存每个市场的更新窗口。调度通过 `Config.Schedules` 按路由键设置 |
| 自动调度 | 由应用决定何时调用 `s.UpdateContext(ctx)`。单次 `Update(true)` 允许提前执行，重复检查已完成窗口请显式设置 `Recheck` |

`Recheck` 仍从增量边界开始。修补更早的日线或分钟缺口时，按[指定回补区间](../README.md#指定回补区间)配置日期。原有仅设置 `EndAt` 的配置仍只拉分钟。关闭分笔补线时，原生响应未覆盖的合成日仍按整日保留，不影响其他日期的回补。自定义存储按周期实现[条件写入接口](storage.md#行情契约)。第三方任务实现 `ResultUnit` 后，更新会调用结果方法，包装器应同步覆写。计数及事件触发条件见[公开契约](public-contracts.md#更新与事件)。

## 元数据、查询与存储

- 通过 `Service.FetchCodes`、`FetchGbbq`、`FetchWorkdays` 获取校验后的快照。创建服务只需标准行情池。成功后由应用决定是否持久化、何时发布。代码、股本、日历内存查询分别使用 `metadata.NewCodes`、`NewGbbq` 和 `NewWorkday`。
- `model` 提供 `Code`、`KlineDay`、`KlineMinute` 等共享类型。价格和金额保留原币种，成交量使用 SDK 统一单位。`Amount=nil` 表示未知，非空指针指向的零表示真实零。历史零值保持原值。
- SQLite 可通过 `sqlite.New(dir)` 同时提供行情和元数据存储。代码、股本、日历分别调用 `ReplaceCodes`、`ReplaceGbbq` 和 `SaveWorkdays`。当前行情布局为 `source-time-v2`，旧 `source-time-v1` 和 Unix 时间目录需要单独迁移。请保留旧数据，参阅[文件与旧库](storage.md#文件与旧库)。
- 自定义后端可用 [storagetest](../storage/storagetest/README.md) 在独立空数据集上运行契约测试。并发写入同一证券时，日线与分钟线的快照校验要求见[行情契约](storage.md#行情契约)。

## 分钟处理与市场调度

SDK 注册市场时，`pull` 按路由自动适配。删除早期实现中空导入的市场适配包。只在应用自定义拉取流程时使用 `pull.Register`。调度键使用实际路由，如 `sz` 和 `hk/fund`。时区和收盘时间用于调度，存储保留源日期和钟面时间。详见[收盘后更新](../README.md#收盘后更新)。

内置市场默认未启用拆竞价或分笔补线。需要这两项处理时，在更新前按市场启用，参阅[历史分笔兜底](../README.md#历史分笔兜底股票etflof)。`GetKlineMinuteUntil` 可执行已启用的拆竞价步骤，分笔补线还要使用拉取服务中的日线和本地分钟快照。切换配置前检查历史 09:30 和 09:31 是否已拆分，旧记录不会被自动重算。

启用分笔补线后，日线只提供历史日期。没有日线的日期保留已有分钟。显式回补会重新查询日线，已覆盖且分钟齐全的日期可直接复用。

用分笔补竞价或首分钟之一时，若另一根原生分钟的量额不匹配，会保留原记录并报错。金额齐全的记录按拆分前总额的 `float32` 精度核对。此前因拆分舍入差异失败的日期可重新回补。

旧分笔覆盖可能包含尚未更正的分钟。分段补到年末时，可能需要从前段起点重新扫描才能标记完成。升级不会自动重写已完成的年份。要接收这些年份的原生更正，请[指定回补区间](../README.md#指定回补区间)。

## 自定义市场定义变更

**自行实现 `protocol.Market` 的应用需要改代码。** 使用内置市场查询或单独调用 `protocol.NewMarket(def)` 的应用可保留原接入方式。完整示例见[多个品类共用一条路由](https://github.com/injoyai/tdx/blob/v2.0.5-beta.2/docs/unified-client.md#多个品类共用一条路由)。

1. 每个“市场 + 品类”实现一个对象。将 `Info() protocol.MarketInfo` 改为 `Info() protocol.MarketSpec`，每个对象只填一条 `Route`。同一简称下的对象共用名称、调度和版本，同一协议编号的路由声明必须完全一致。
2. 新增 `Match(code string) bool`，将品类选择从 `Rules` 移到这里。同一路由首个对象的 `Resolve` 负责校验和规范化所有品类的代码。确定协议编号后，按注册顺序匹配规范化代码。
3. 注册时 `Rules` 要接受仅有 `Exchange`、代码为空的 `Instrument`。查询实际代码时，品类和竞价能力须与注册时一致。移除手填的 `RouteInfo.Kinds` 或 `MarketInfo.Products`。`MarketID.Info()` 仍返回汇总的 `(MarketInfo, bool)`。
4. 在启动时调用一次 `protocol.Register(stock, index)` 注册同一简称下的全部对象。单个对象仍可调用 `protocol.Register(m)`。同一编号下品类不能重复。`SecurityOther` 和跨编号重名的品类不生成 `前缀/品类` 键，查询时使用相应路由键。

`protocol.StandardRules(kind)` 已移除。按协议布局选用 `protocol.StockRules()`、`protocol.FundRules()`、`protocol.IndexRules()` 或 `protocol.BondRules()`。扩展行情继续使用 `protocol.ExtendedRules(kind)`。内置证券的实际规则通过 `instrument.Rules()` 读取。

手写 `InstrumentRules` 时，`Security` 仅声明分类。按需设置 `Finance`、`AuctionMinute`、`MinuteClockWrap` 和 `Day9VolumeScale`，见[字段说明](https://github.com/injoyai/tdx/blob/v2.0.5-beta.2/docs/unified-client.md#配置行情规则)。原来依赖 `SecurityFuture` 推断跨午夜的自定义市场，须显式设置 `MinuteClockWrap=true`，通过 `protocol.NewMarket` 构造时也要在 `MarketDef` 中设置。

### 自定义市场的数据绑定

自行实现市场时，影响代码归属、量价换算或历史覆盖的改动须同步更新同组的 `MarketSpec.Version`。仅拆分对象并保留原简称、版本和有序路由定义时，定义指纹保持不变。

所有 `protocol.NewMarket` 对象均按匹配顺序计入同一份市场定义，包括单个对象。定义标识包含路由及各对象的代码模式、品类、量价配置和跨午夜设置。单对象市场的标识格式有变化。自定义市场启用日内时间换算时，报文时区和市场时区共同参与绑定。仅调整调度时间不改变绑定。

从仍有 `MarketInfo.PreferBareSymbol` 和 `RouteInfo.BareSymbols` 的旧版升级时，请删除这两个字段的读写。自定义市场的代码仍须带市场前缀。自行实现的市场即使旧字段均为零值，删除字段也会改变定义指纹。该项变化不影响内置市场或单独注册的 `protocol.NewMarket` 对象。

定义指纹不匹配时，`pull` 在拉取前报错，保留原绑定和历史数据。请备份旧库，在新数据集中重建，或核对代码归属、量价单位和历史覆盖后显式迁移。不要只改写绑定值。

## 历史分笔下载与导出

原 `pulltrade.NewPullTrade(dir)` 和 `pull.NewTrade(dir)` 的年度导出改用以下写法。导入 `github.com/injoyai/tdx-pull/export`，保留原有目录、连接池和日历。

```go
source := pull.Trade{Pool: pool, Workday: calendar}
writer := export.Trade{Source: source, Dir: dir, CodeName: codeCache.GetName}
return writer.PullYear(ctx, year, code)
```

多年度导出调用 `writer.Pull(ctx, startYear, endYear, code)`。`CodeName` 可省略。只导出现有查询结果时，可直接调用 [export](../export/README.md) 的 CSV 编码函数。

首次按年导出需要日历提供 `RangeYear`。重导已有文件还需要 `Status(time.Time) (bool, bool)` 证明目标范围有来源覆盖。`metadata.Workday` 实现了两者。覆盖或记录数检查失败时保留旧文件，详见[年度导出规则](../README.md#历史分笔下载与-csv-导出)。

## 财务字段迁移

`GetFinanceInfo` 返回的 `protocol.FinanceInfo` 移除下列旧字段。表中按同一报文位置列出新旧名称。部分旧名称误述了数据含义，依赖原含义的计算需要另找对应数据。

| 移除的字段 | 新字段 | 含义与单位 |
|---|---|---|
| `GuoJiaGu` | `CSRCIndustryCode` | 通达信证监会行业分类数字码，保留报文原值，取消原来的万倍换算 |
| `FaQiRenFaRenGu` | `TongQiJingLiRun` | 上年同期归母净利润，元 |
| `FaRenGu` | `TongQiYingYeShouRu` | 上年同期营业收入，元 |
| `ZhiGongGu` | `MeiGuShouYi` | 本期每股收益，元/股 |
| `ChangQiFuZhai` | `ShaoShuGuDongQuanYi` | 少数股东权益，元 |
| `ZhuYingLiRun` | `YingYeChengBen` | 营业成本，银行、保险公司为营业支出，券商可对应营业总支出，元 |
| `BaoLiu1` | `MeiGuJingZiChan` | 股票每股净资产，元/股，仅更名，数值与精度不变 |

读取旧股票快照时，`BaoLiu1` 的值可以直接映射至 `MeiGuJingZiChan`。不要再乘金额倍率或用最新股本重新计算。`BaoLiu2` 保留原名和原值。

`CSRCIndustryCode` 保持 `float64`。当前股票报文的 `1966` 对应行业分类 `J66`，旧版会输出 `GuoJiaGu=19660000`。请移除依赖该字段计算国家持股数的逻辑。历史报文的字段含义和行业分类版本需单独核实，不能直接把旧值除以一万当作行业代码。

财务金额按千元转元，每股指标直接读取。股本仍按万股转股，股东户数直接读取。旧快照不会自动迁移。涉及单位或含义变化的字段请用原始报文重新解码，或重新查询最新快照。历史快照须保留原报告期，不能只改列名或用最新值回填。

批量查询时请排除可转债。可转债响应无法按 `FinanceInfo` 解释，`GetFinanceInfo` 和 `protocol.MFinance.Decode` 会返回错误。已保存的转债快照不能作为公司财报使用。
