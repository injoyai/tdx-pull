# tdx-pull 公开契约

本文件与 `docs/storage.md` 是发布和适配验收依据。固定的是可观察行为及方法边界；不固定私有表、缓存、任务键哈希实现或数据源实时覆盖量。后续修改公开字段、方法、单位、空值、替换范围、回调频率或磁盘布局时，须说明源码、数据及行为兼容影响，同步迁移说明和契约测试。破坏既有契约的变更须明确标注，不能作为无行为变化的内部调整发布。

## model

- `Code.Market/Code.Code` 共同定义证券身份；市场路由与输入形式见 [市场路由](../README.md#代码自动路由)。代码主体保留期货大小写，不把不同身份混为一条记录。
- `KlineDay.Time` 为 `YYYY-MM-DD`；`KlineMinute.Time` 为 `YYYY-MM-DD HH:MM`。它们是源日期／钟面时间，不推导来源时区、Unix 时间或夜盘交易日。
- OHLC 和 Amount 是原币种／报价单位；Volume 使用统一 Client 的最小单位，股票为股、沪深 ETF 和 LOF 为份、可转债和期货为张。`Amount=nil` 表示未知，非 nil 的零表示真实零；不能以当前值回填历史缺失金额。
- 板块指数日线的 `Volume` 为股数。标准指数和板块指数原生分钟 K 线的 `Volume=0` 表示通达信没有提供可用成交量，OHLC 和成交额照常保存。
- `KlineMinute.Source=""` 为原生分钟，`"trade"` 为分笔合成；合成结果不等于原生分钟精度。
- `MinuteCoverage.From` 是已处理请求范围左端；原生扫描 `Through` 为空，分笔覆盖 `Through` 为右开端点。覆盖只证明已处理服务器可提供的范围，不证明历史无缺笔。
- `MinuteEmptyScan.CheckedAt` 是缓存检查 Unix 秒；空扫描不是永久完成证明。
- `CodeSnapshot.Exchanges` 按协议市场号限定范围，`GbbqSnapshot.Codes` 按证券代码限定范围。有效空 Rows 表示该范围内没有记录；`FetchedAt` 表示获取完成时间，不是行情源时间。
- `WorkdaySnapshot` 是按市场、来源和闭区间描述的已观察日期，不是未来节假日预测。

## BarStore

完整规则见[存储契约](storage.md#行情契约)，可执行验收见[storagetest](../storage/storagetest/README.md)。接口不要求 SQL、ORM、驱动或自有调度器。

- 所有方法支持并发，按证券及分钟年份隔离；查询按源时间升序、包含两端，空端点不限范围。无记录返回空集合，最后时间为空字符串，缺少覆盖／空扫描返回 nil；读取错误必须返回。
- `SaveDay/SaveMinute` 在一次原子操作内删除 `Time>=from` 的尾部后插入；分钟仅影响给定年，空 `from` 为全部日线／指定年分钟。空批次不删除、也不写覆盖状态。
- 分钟行情和非 nil 覆盖状态原子提交；失败保留原数据和原覆盖。写入边界与覆盖左端可不同，不得因认证较早的请求范围而删除服务器未返回的本地前缀。
- 相容原生覆盖取范围并集；分笔覆盖只合并相接或重叠区间，不跨过未扫描空隙。不相容覆盖按新范围替换。
- `LoadUpdate` 缺少键返回 `has=false`，只读不创建占位；`SaveUpdate` 支持首次保存和覆盖，任务完成键存 Unix 秒，由 pull 生成。定义绑定使用 `pull:definition:` 保留键和负整数指纹，SQLite 和 MySQL 支持原子绑定。
- `Identity` 非空、稳定、区分数据集且不含凭证；同一数据集的连接使用相同身份。Store 由应用关闭。
- 事务边界为单次保存，不保证多个年份、多个证券或行情与市场完成标记整体回滚，也不提供跨进程任务锁。

## MySQL

- `mysql.New(dsn)` 创建并管理连接池，初始化公共表，调用方负责关闭 Store。一个数据库对应一套数据。
- 日线按市场和品类分表，分钟再按源年份分表。首次写入非空数据时建表，读取不建表。跨年查询按源时间排序，缺失年份返回空数据，数据库错误仍须返回。
- 已有表需要符合[标准表结构](../storage/mysql/README.md)。分钟年表缺失或该证券在年表中没有记录时，旧覆盖标记失效。公共覆盖表缺失仍返回错误。
- 特殊存储布局由应用实现 `storage.BarStore`。内置后端不自动迁移表和更新状态。

## 行情连接池

- `pull.Config.Pool` 和 `pull.Trade.Pool` 接收 `tdx.ClientPool[tdx.StClient]`，`pull.Config.ExPool` 接收 `tdx.ClientPool[tdx.ExClient]`。创建者负责关闭池。
- `DoContext` 负责取消等待、为借用方绑定一次请求上下文，以及在回调结束后归还原客户端。回调不得保留或关闭请求视图，也不得修改共享超时。自定义客户端的取消约定见[统一 Client](https://github.com/injoyai/tdx/blob/v2.3.0/docs/unified-client.md#连接池与取消)。

## Fetch 与 Unit

`Service.Bars()` 返回绑定当前服务的 `pull.Bars`。各方法在访问存储前检查服务关闭、存储配置和当前任务的取消状态。保存时保留原有时间、年份和数据校验。已取得的 `Bars` 在服务关闭后也不能继续读写。应用直接使用的 `storage.BarStore` 仍由应用管理。

`Service.FetchCodes/FetchGbbq/FetchWorkdays` 仅获取并校验快照，不持久化、不自动发布、不关闭注入的资源；应用明确决定保存或使用。任一错误返回零快照，不能把部分返回当作完整替换依据。支持 context 取消及现有瞬时错误重试。

`FetchCodes` 默认查询全部已注册标准行情路由（内置沪深北），可明确指定范围；`FetchGbbq` 必须有非空且有效的标准证券范围，返回这些证券的完整事件历史；`FetchWorkdays` 使用上证指数已观察日线生成日历，空返回不能认证覆盖，须报错。

`Unit.FetchDay` 和 `Unit.FetchMinute` 负责获取和增量保存，只返回 `error`。可选接口 `ResultUnit` 增加 `FetchDayResult` 和 `FetchMinuteResult`，返回 `(FetchResult, error)`。对应方法的拉取和保存行为必须一致。

更新时，凡是实现了 `ResultUnit` 的任务都调用对应的结果方法，与是否配置 `OnEvent` 无关。内置任务均实现了 `ResultUnit`。包装器若嵌入了 `ResultUnit` 实现并覆写普通拉取方法，也必须覆写对应的结果方法。仅实现 `Unit` 的任务仍调用普通方法，其事件中 `Result.Known=false`，零计数不能解释为无数据。

## 历史分笔与导出

`pull.Trade.FetchYear` 按 `Workday.RangeYear` 的顺序逐日借用连接，请求和数据日期通过 SDK 校验后才交给回调。回调在连接归还后同步执行。`TradeDay.Date` 为日历给出的日期，`Rows` 为统一分笔，`Standard` 为同一批记录的标准分笔，按只读使用。合法空响应也会回调。取消、下载错误、校验错误或回调错误都会停止后续下载，已执行的回调不回滚。

`export.Trade` 负责从分笔合成分钟并导出年度 CSV。重导前检查日历覆盖和各文件每日记录数。全部临时文件写完后逐文件替换，不提供跨文件事务。详见[年度导出规则](../README.md#历史分笔下载与-csv-导出)。

## 分钟处理

`Config.MinuteSteps` 按市场路由键和品类键声明 `[]pull.MinuteStep`。构造时复制各组步骤，`Service.Config()` 返回独立副本。`Service.UseMinute(id, steps...)` 只向当前服务追加，整批成功才生效。同组不得重复内置步骤，路由和品类同时声明同一内置步骤时以首次出现为准。默认无步骤。直接调用 SDK 查询分钟 K 线时仍返回原生分钟。

`pull.SplitAuction` 使用 [SDK 的竞价拆分规则](https://github.com/injoyai/tdx/blob/v2.3.0/docs/unified-client.md#竞价拆分)。原生首分钟量额不足时仍保留竞价，扣减后的负余额记为 0。

`pull.MinuteFunc` 接收单日 `*pull.MinuteContext`。可以修改业务量价和当日时间，修改时间后须保持相邻分钟的严格顺序。不能增删记录或更改来源。`TradeFallback` 核验后不得改时间和成交量。回调失败终止该批次。当天的拆竞价、补线及回调共享分笔请求，回调看到业务字段副本。普通查询期间追加相关步骤会触发重试，补线按开始时的配置执行到本轮结束。

## 更新与事件

`Update()` 和 `UpdateContext(ctx)` 保留原调度和去重；`Update(true)` 只允许提前执行。新增：

```go
err := service.UpdateWithOptions(ctx, pull.UpdateOptions{
    AllowEarly: false,
    Recheck:    true,
})
```

`AllowEarly` 与 `Recheck` 独立：前者允许收盘边界前执行并只认证前一窗口，后者忽略本窗口完成标记。零选项等价于普通更新。复查仍读取状态并传播存储错误，保留增量边界、历史分钟覆盖和空扫描缓存，不等于重扫全部历史。成功只认证本轮开始选定的窗口；失败不写新标记，既有成功标记保留。复查失败后如需再试，继续使用 Recheck。

同一 Service 的各更新入口共用串行门控，排队可取消；不关闭共享资源。

`OnProgress` 保持每证券一次终态通知，Completed 包含最终失败证券。新增 `Config.OnEvent` 接收阶段及市场终态，两类回调在同一 Service 更新中串行执行，须及时返回，不能同步重入任一更新方法。事件不表示开始或逐页进度；并发证券之间没有固定事件顺序。

| 字段／状态 | 口径 |
| --- | --- |
| `Stage="day"/"minute"` | 单证券日线／分钟阶段终态，先于该证券 OnProgress |
| `Stage=""` | 市场终态，Code 和计数字段为零；完成标记提交失败也会产生 failed |
| `Completed/Total` | 阶段事件中为该市场已结束证券数／总数；阶段不增加计数 |
| `Attempts` | 阶段实际调用次数，包含重试；日线失败阻止分钟时为零 |
| `Result.Known` | 是否提供计数；旧 Unit 为 false |
| `Result.Fetched` | 最后一次尝试的主行情扫描向保存流程返回的记录数，指定区间时只计区间内记录。普通增量含分页停止记录。不统计协议分页流量和兜底分笔／合成数据 |
| `Result.Inserted / Updated / Retained` | 最后一次尝试中按时间键新增、字段发生变化、保留原值的记录数。以成功提交的批次及无需改动的快照为准，保留数只统计参与合并的本地记录，不代表全库 |
| `Result.Saved` | 最后一次尝试中成功保存的行数，含覆盖和分笔合成。`InsertOnly` 只计新增行。普通分钟增量中仅用于快照核对的本地前缀不计入。阶段失败时可能已有其他年份成功提交 |
| `Result.LatestTime` | 本次主行情扫描按交易顺序返回的最新时间，未返回则为空。跨午夜时可小于库内最大的时间键 |
| `skipped` | Reason 明确：before_close、completed、empty_universe、covered、future_start、day_failed |
| `no_data` | 指标已知，阶段无错误、无跳过，Fetched 和 Saved 均为零；不表示永久无数据 |
| `success` | 阶段无错误且不属于上述状态；旧 Unit 成功但计数未知也属此状态。市场 success 表示本轮完成标记已保存 |
| `failed` | 获取、保存、取消或完成标记错误，通过 Err 返回；失败阶段优先于无数据判断 |

## 旧版本升级注意事项

- 使用 tdx v2.3.0 时，SDK 响应中嵌套字段的量额单位及手工构造分笔的要求有变化。详见[迁移说明](v2-migration.md#升级至-tdx-v230)。

- **`protocol.Market` 有源码不兼容变更。** `Info()` 返回单条路由的 `MarketSpec`，新增 `Match(string) bool`。同一简称下的品类对象由 `protocol.Register` 一次注册。`MarketID.Info()` 仍返回聚合资料，pull 和存储仍按路由区分。自定义市场的规则构造、竞价能力和版本标识见[迁移指南](v2-migration.md#自定义市场定义变更)。
- **连接池类型有源码不兼容变更**。旧池的工厂、回调和测试替身按[迁移指南](v2-migration.md#连接池与更新)调整。此项不改变行情字段、单位或存储格式。
- `BarStore`、`Unit`、`Progress` 和旧更新方法的签名保持不变。新增更新入口、可选结果接口及 `Config.OnEvent`；Config 请用带字段名的结构字面量，无字段名构造须调整。
- SQLite 改用 `source-time-v2`，为解决大小写不敏感文件系统的证券碰撞。**不兼容旧数据目录**：旧 `source-time-v1`、Unix 格式或未标记的旧库拒绝打开，不迁移、覆盖或清理，须使用新目录。字段、源时间和量价语义不变。
- 路径各段只保留小写 ASCII 字母、数字、`-_.`，其余 UTF-8 字节编码成 `~hh`，包括大写和 `~` 本身。期货按市场键和合约主体存储。例如 `cff.IF2609` 的日线路径为 `cff/day/~49~462609.db`，与 `cff.if2609` 使用不同文件；自定义市场名同样编码，避免 Unicode 规范化碰撞。
