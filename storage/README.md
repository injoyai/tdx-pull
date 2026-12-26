# 存储接口与实现

[FinanceStore](finance.go) 是历史基本面同步的可选接口。内置 SQLite 和 MySQL 均支持按证券追加财报版本、更新每日指标和原子保存刷新时间。

`import "github.com/injoyai/tdx-pull/storage"`

本包定义行情同步所需的 BarStore 及可选的年份查询、条件写入接口，业务模型来自 model。元数据获取返回快照，由应用决定是否以及如何持久化，不要求实现 codes、gbbq、finance 或 workday 的存储接口。内置 [SQLite](sqlite/README.md) 和 [MySQL](mysql/README.md) 后端均提供行情与元数据读写方法。MySQL 使用固定的市场、品类及分钟年份分表规则。需要其他布局时由应用实现 BarStore，不要求使用 ORM。

行情实现可复用 model.ValidateDays、ValidateMinutes、ValidateTimeRange 校验源日期、分钟年份和查询范围；空数据不删行情的契约仍由实现入口保证。pull 与 SQLite 均直接使用 model 类型，不提供同名别名。

接入示例、事务和范围语义见[存储契约](../docs/storage.md)；整体职责见[架构说明](../docs/data-architecture.md)。

第三方后端可直接导入 [storagetest](storagetest/README.md) 运行范围、替换、空批次、金额、隔离和事务故障契约测试。公开兼容边界见[公开契约](../docs/public-contracts.md)。
