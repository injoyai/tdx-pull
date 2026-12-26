# 持久化存储

[storage.BarStore](../storage/bars.go) 定义行情存储契约，使用 [model](../model/README.md) 中的业务类型。内置 [SQLite](../storage/sqlite/README.md) 和 [MySQL](../storage/mysql/README.md) 均提供行情和元数据读写方法。元数据获取不要求存储接口。实现支持并发调用，错误必须返回，不可把数据库错误当作无数据。其他行情后端由应用实现。

## MySQL 接入

调用 `mysql.New(dsn)` 并将返回的 `*mysql.Store` 传给 `pull.Config.Store`。支持 `DayTailStore`、`DayRangeStore`、`MinuteYearStore`、`MinuteRangeStore` 和 `DefinitionStore`。元数据快照方法与下文 SQLite 示例相同。日线按市场和品类分表，分钟再按源年份分表。其他布局由应用实现 `storage.BarStore`。建表、权限与隔离测试见 [MySQL 使用说明](../storage/mysql/README.md)。

## SQLite 接入

下例使用 `pull "github.com/injoyai/tdx-pull"`、`"github.com/injoyai/tdx-pull/metadata"` 和 `"github.com/injoyai/tdx-pull/storage/sqlite"`。

```go
backend, err := sqlite.New("./output/data")
if err != nil { return err }
defer backend.Close()
syncer, err := pull.New(&pull.Config{
    Pool: pool,
})
if err != nil { return err }
defer syncer.Close()
snapshot, err := syncer.FetchCodes(ctx)
if err != nil { return err }
// 应用选择持久化；FetchCodes 本身不写入 backend。
if err := backend.ReplaceCodes(ctx, snapshot); err != nil { return err }
index, err := metadata.NewCodes(snapshot.Rows)
if err != nil { return err }
_ = index.GetName("sh.600000")
```

pool 与 ctx 由应用提供。只获取元数据无需存储或注册行情市场；仅在内存查询时可省略 backend 和 ReplaceCodes。加入 `Store: backend` 后可通过 `pull` 同步已注册协议市场的行情。标准证券自动发现通过 ListCodes 提供列表；显式指定证券时可省略。

## 行情接口与元数据具体方法

| 契约／具体类型 | 读取 | 写入 |
| --- | --- | --- |
| SQLite / MySQL 代码 | LoadCodes(ctx, exchanges) | ReplaceCodes(ctx, snapshot) |
| SQLite / MySQL 股本 | LoadGbbq(ctx, codes) | ReplaceGbbq(ctx, snapshot) |
| SQLite / MySQL 基本面 | LoadFinance(ctx, codes) | ReplaceFinance(ctx, snapshot) |
| 历史基本面 | LastFinanceDay、LoadFinanceHistory | SaveFinanceHistory |
| SQLite / MySQL 日历 | LoadWorkdays(ctx, market) | SaveWorkdays(ctx, snapshot) |
| BarStore | 行情范围、最后时间和状态查询 | 增量行情、分钟覆盖与任务状态 |

`CodeSnapshot.Exchanges` 按协议市场号明确替换范围。共享市场简称时，代码表的 `Exchange` 保存路由键，且 `CodeModel.FullCode()` 保留路由，允许不同路由保存同一证券代码。单路由仍沿用简称及原有存储格式。`GbbqSnapshot.Codes` 按完整证券代码限定替换范围。写入必须同时提交记录和 FetchedAt，失败保留旧记录与旧刷新状态。有效空快照仅清除指定范围。Load 返回调用方拥有的记录；缺少刷新状态时 FetchedAt 为零。查询多个范围时，FetchedAt 是这些范围中最早的刷新时间；任一范围未同步时返回零。

`FinanceSnapshot` 按规范完整代码保存最新基本面。两种后端的 `finance` 表以代码为主键，记录保存 SDK 结构的 JSON，刷新状态使用 `finance:` 前缀。只替换所选证券，每个代码都必须有匹配的记录。查询部分尚未同步的范围时返回已有记录，`FetchedAt` 为零。

日历只接受同市场、同来源、相交或相接的覆盖区间。保存时修正本次扫描范围，保留范围之外已知的日期，并与刷新时间原子提交。拒绝不同来源和不相接的区间。Status 的覆盖语义见[架构说明](data-architecture.md)。

存储不负责代码分类、股本计算、分页、网络重试或调度。格式和范围校验由 model／pull 提供，存储实现仍应在修改数据前拒绝无效批次。事务边界是每次保存调用，不提供跨任务或跨进程调度锁。Fetch 成功仅代表获取完成；持久化成功后才可视为已提交。

### 历史基本面

仅同步历史基本面时需要在 `BarStore` 之外实现 [FinanceStore](../storage/finance.go)。`LoadGbbq` 读取现有股本快照。`LastFinanceDay` 返回该股票最后一个指标日期，空库返回空字符串。`LoadFinanceHistory(ctx, code, from, through)` 在同一读取视图内返回全部报告期及版本、日期闭区间内的每日指标和上次提交的批次时间。日期为 YYYY-MM-DD，空端点不限。

`SaveFinanceHistory(ctx, previous, batch)` 在事务内比较上次时间，追加新财报版本，按日期合并本次指标，再保存 `history:` 刷新时间。写入基线已变化或批次时间未前进时返回 `storage.ErrFinanceChanged`。同一报告期从第 1 版连续追加，新版的可用日期不得早于上一版。校验同时覆盖库内末版与批次内版本，失败时整批回滚。空批次不写入，未返回的日期和版本保留。两种内置后端都使用 `finance_report`（代码、报告期、版本）和 `finance_day`（代码、日期）作为独立表，记录内容为 JSON。

## 行情契约

KlineDay／KlineMinute.Amount 与统一 Client 一样使用 *float64，nil 为未知、非 nil 的 0 为真实零。SQLite 在既有 Amount 列保存 SQL NULL，不新增状态列、不批量改写旧库；历史零值仍读为非 nil 的 0，无法从数值自动恢复其原有效性。周期合并只有全部记录金额已知时才求和。

- 按 Code.Market、Code.Code 隔离证券；分钟写入限于指定年份。代码比较保留期货合约大小写。
- 日线时间为 YYYY-MM-DD；分钟为 YYYY-MM-DD HH:MM。不推导 Unix 或来源时区。查询升序、包含 start/end，空端点不限范围。无记录返回空、最后时间返回空字符串。
- SaveDay、SaveMinute 原子删除指定证券 Time>=from 的尾部后插入；from 为空表示覆盖全部日线或指定年分钟。空切片不删除行情或写覆盖状态。
- 日线增量优先使用可选的 `storage.DayTailStore`。请求前通过 `LastDay` 读取最后一根，空表返回 nil。提交时，`ReplaceDayTail` 在同一事务中核对末条记录的时间、四价、量和金额（含空值状态），再替换本次响应实际覆盖的尾部。快照不同返回 `storage.ErrDayTailChanged`，保留当前数据。替换起点不早于快照末日，写入行不得早于替换起点。SQLite 和 MySQL 已实现该接口。其他后端如仅提供 `SaveDay`，同一证券的日线写入须由调用方串行执行。
- SQLite 和 MySQL 实现可选的 `storage.MinuteYearStore`。调用 `FirstMinuteYear(code)` 时按源年份升序核对已有年库或年表中的证券记录，无记录返回 0。空表、其他证券的数据和扫描标记不计入。未实现该接口时，pull 先按年查询末条，遇到空年再用 `QueryMinute` 核对更早的记录。
- SaveMinute 同时提交分钟线和覆盖状态。实际写入起点 from 可以晚于 coverage.From。普通写入新增、更改或删除覆盖范围内的记录时，分笔覆盖只保留最早变更之前的前缀。原样重写保留覆盖。
- 设置 `pull.Config.EndAt` 并启用日线时，存储需实现 `storage.DayRangeStore`。请求前用 QueryDay 读取闭区间 [From, Through]。ApplyDayRange 在同一事务内核对整个区间和 Previous，空值状态也须一致。有差异返回 `storage.ErrDayRangeChanged`。只写 Rows 中的日期，拒绝越界或重复日期，保留其余日期。空批次不写。
- 同步按源时间插入新记录，更新本次返回且通过校验的已有记录。范围合并保留未返回的记录，提交前仍需核对快照。
- 若已有分笔覆盖范围未到年末，本次从更晚日期扫到年末且两段相接或重叠，前段仍可能保留旧价。此时覆盖截止最多推进到末根分钟的下一分钟，不能据此认定整年已完成。
- 设置 `pull.Config.EndAt` 并启用分钟时，存储需要 `storage.MinuteRangeStore`。每年使用请求区间与该源年份的交集，截止边界为结束日次日零点或次年零点中较早者。原生回补不新建年度覆盖标记。默认增量模式的存储要求不变。
- 分笔兜底使用 `storage.MinuteRangeStore.ReplaceMinuteRange`。替换范围为 `[From, Before)`，覆盖截止与替换截止分别管理。实现须在同一事务内检查该范围的原分钟快照及旧覆盖，然后替换分钟并更新覆盖。快照有变化时返回 `storage.ErrMinuteRangeChanged`，等待读取新快照后重试。区间外分钟保留，直接调用 SaveMinute 时仍按删尾契约执行。
- 所有内置适配器的普通分钟同步在 SQLite、MySQL 和实现 `MinuteRangeStore` 的自定义存储中也使用上述快照校验。替换从当年请求起点开始，`Before` 为次年 1 月 1 日 00:00，包含本次响应遗漏的本地记录。从连续交易首分钟续跑时，支持竞价拆分的品种将竞价分钟一并纳入快照。SQLite 保留已核对且未变的前缀。增量批次的 `Coverage` 为空。原生历史扫描完成时，`Coverage` 只设置与批次起点相同的 `From`，须与该年分钟在同一事务内保存。仅实现 `BarStore` 的后端仍走 `SaveMinute`，同一品种同一年的并发写入由调用方协调。
- 原生扫描和分笔补线用 `TradeFallback` 区分。分笔补线只合并相接或重叠的有效区间 `[From, Through)`，保留最早的有效起点。
- 空历史扫描由 pull 核对请求范围和时钟。不限起止日期时，已查空且本地快照未变化的历史区间持续复用。只指定起点的增量更新在 7 天后复查。指定结束日期回补时忽略空扫描。后端按证券和年份原样保存 `From`、`CheckedAt`。`From` 为空字符串表示从历史起点至该年末的连续空区间，非空表示该年内的扫描起点。
- 原生分钟查空且本地范围有记录时，pull 通过 `LoadUpdate/SaveUpdate` 按证券和年份保存 `pull:minute-snapshot:` 指纹。指纹包含扫描时间、范围起点、请求前的分钟及覆盖状态。读取时按有符号 int64 原样返回。指纹缺失或不匹配时重新扫描，不改变行情及覆盖的事务边界。
- 不限起止日期时，分笔补线通过 `LoadUpdate/SaveUpdate` 单独保存查空时间（Unix 秒）。`pull:minute-fallback:` 键区分证券、年份和范围起点，独立于市场完成标记。原生分钟查空不能证明该范围没有交易日。
- Identity 稳定且非空，区分数据集，用于任务去重；不得含凭证。相同数据集的连接使用同一身份。
- 市场拉取全部成功才可写完成标记；某市场失败后重试不应影响其他已成功市场。

`BarStore` 直接定义 `LoadUpdate(key)` 和 `SaveUpdate(key, unix)`，完成状态与行情共用同一个存储入口。缺少标记返回 `has=false`，读取不创建占位行；写入支持首次保存和覆盖已有时间。任务完成标记使用 Unix 秒，独立于行情源时间。pull 在全部任务成功后保存本轮开始时选定的更新窗口边界，并据此去重，不能用任务结束时间认证后来出现的窗口。既有 Unix 秒标记继续按原比较读取，不自动重写历史状态，无需迁移表结构。pull 负责生成任务键和计算市场边界，存储只负责持久化。完成标记不提供跨进程执行锁。

`pull:definition:` 是定义绑定的保留键前缀，值使用负整数指纹。SQLite 和 MySQL 在同一事务中建立并校验唯一绑定。已有绑定值须与当前定义指纹一致，否则拒绝更新。自定义 BarStore 使用标识过的市场时须原样保存有符号值。需要多进程原子绑定时，实现可选的 `storage.DefinitionStore`。

## 构造与所有权

`sqlite.New(dir)` 是合并后端；`sqlite.NewPull(dir, limit)` 仅打开行情后端。`sqlite.Open(filename)` 只打开原生 SQLite 引擎，使用 SameMapper、单连接。`sqlite.NewMetadata(db)` 复用调用方引擎，不关闭引擎、不更改 mapper 或时区，只创建缺失表。其他数据库不能传给这些 SQLite 构造器。完成标记为 PullStore 内部实现，不再单独创建标记存储或配置键前缀。

创建方关闭连接。先停止所有使用者，再关闭共享存储。pull 不创建或关闭 Store，不导入 SQLite。纯内存查询包不提供 WithDB、WithStore 或 Close。

New／NewPull 将根目录转换为绝对路径并解析符号链接，Identity 返回该规范路径。同一目录的相对、绝对和符号链接入口使用同一任务身份。过去使用相对路径生成的 pull 完成键可能不再命中，首次更新会重新执行增量检查；旧标记保留，不自动删除。

## 文件与旧库

行情使用 `source-time-v2` 文件布局，源时间与量价语义保持不变；为避免大小写和 Unicode 文件名碰撞，旧 `source-time-v1` 数据目录拒绝打开，须使用新目录。不会迁移、覆盖或清理旧文件。新合并后端的 metadata.db 保存元数据，刷新状态与记录原子提交。旧独立 codes.db、gbbq.db 和 workday.db 不会自动搬迁或转换；显式 NewMetadata 可借用原 SQLite 引擎读取既有代码／股本表，但旧完成标记不作为新快照刷新证明。旧日历表缺少覆盖信息，不自动当作已覆盖日历。

SQLite 在读写前校验路径：市场为不含点段的本地相对层级，代码须能安全作为单个文件名；拒绝路径分隔符、通配符、Windows 保留名和尾随点／空格。期货查询代码如 `cff.IF2609`，存储使用市场键 `cff` 和合约主体 `IF2609`。自定义代码 `A/B` 返回错误。市场各段和代码路径仅保留小写 ASCII、数字、`-_.`，其余 UTF-8 字节（包括大写和 `~`）编码为 `~hh`。例如 `cff.IF2609` 的日线路径为 `cff/day/~49~462609.db`，与 `cff.if2609` 使用不同文件；`A`、`a`、字面 `~41` 也彼此隔离。分钟年份限 1..9999；DayFile／MinuteFile 对非法输入返回空字符串。曾因碰撞混写的旧库需另行核对，不能从文件名自动恢复归属。

分钟查询按实际目录枚举年份文件，数据根目录中的方括号按字面处理。目标目录不存在时返回空结果，其他目录读取错误会返回给调用方。

详见[完整架构与数据语义](data-architecture.md)、[迁移指南](v2-migration.md)。

其他后端可直接使用[公开契约测试包](../storage/storagetest/README.md)。发布兼容边界及 Fetch、Unit、事件口径见[公开契约](public-contracts.md)。
