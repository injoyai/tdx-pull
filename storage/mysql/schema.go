package mysql

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	security      = "market VARBINARY(512) NOT NULL, code VARBINARY(512) NOT NULL,"
	annual        = security + " source_year SMALLINT UNSIGNED NOT NULL"
	annualKey     = "market,code,source_year"
	prices        = "open_price DOUBLE NOT NULL, high_price DOUBLE NOT NULL, low_price DOUBLE NOT NULL, close_price DOUBLE NOT NULL, volume BIGINT NOT NULL, amount DOUBLE NULL"
	dayColumns    = security + " stamp VARBINARY(10) NOT NULL," + prices
	minuteColumns = security + " stamp VARBINARY(16) NOT NULL," + prices + ", source VARCHAR(32) NOT NULL"
)

type tableSchema struct{ name, columns, key string }

var sharedTables = []tableSchema{
	{"locks", annual, annualKey},
	{"progress", "mark_key VARBINARY(2048) NOT NULL, mark_value BIGINT NOT NULL", "mark_key"},
	{"coverage", annual + `, start_at VARBINARY(16) NOT NULL, through_at VARBINARY(16) NOT NULL,
 fallback_used TINYINT(1) NOT NULL`, annualKey},
	{"scan", annual + ", start_at VARBINARY(16) NOT NULL, checked_at BIGINT NOT NULL", annualKey},
	{"codes", security + ` name VARCHAR(128) NOT NULL, lot_size SMALLINT UNSIGNED NOT NULL,
 decimals_count TINYINT NOT NULL, last_price DOUBLE NOT NULL`, "market,code"},
	{"gbbq", `code VARBINARY(1024) NOT NULL, event_ns BIGINT NOT NULL, seq INT UNSIGNED NOT NULL,
 category INT NOT NULL, c1 DOUBLE NOT NULL, c2 DOUBLE NOT NULL, c3 DOUBLE NOT NULL, c4 DOUBLE NOT NULL`, "code,event_ns,seq"},
	{"finance", "code VARBINARY(1024) NOT NULL, payload BLOB NOT NULL", "code"},
	{"finance_report", "code VARBINARY(1024) NOT NULL, stamp VARBINARY(10) NOT NULL, revision BIGINT NOT NULL, payload BLOB NOT NULL", "code,stamp,revision"},
	{"finance_day", "code VARBINARY(1024) NOT NULL, stamp VARBINARY(10) NOT NULL, payload BLOB NOT NULL", "code,stamp"},
	{"refresh", "scope_key VARBINARY(1100) NOT NULL, fetched_ns BIGINT NOT NULL", "scope_key"},
	{"calendar", `market VARBINARY(512) NOT NULL, source TEXT NOT NULL, start_at VARBINARY(10) NOT NULL,
 through_at VARBINARY(10) NOT NULL, fetched_ns BIGINT NOT NULL`, "market"},
	{"workday", "market VARBINARY(512) NOT NULL, stamp VARBINARY(10) NOT NULL", "market,stamp"},
}

// 读取已有行情表前也要检查键的比较语义。缺表不建表，也不缓存缺失结果。
func (s *Store) readable(db reader, name, columns string) (bool, error) {
	if _, ok := s.ready.Load(name); ok {
		return true, nil
	}
	table := tableSchema{name, columns, "market,code,stamp"}
	if err := table.check(db); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	s.ready.Store(name, true)
	return true, nil
}

// MySQL DDL 会隐式提交，必须在行情事务开始前执行。失败后允许下次重试。
func (s *Store) prepare(name, columns string) error {
	if _, ok := s.ready.Load(name); ok {
		return nil
	}
	table := tableSchema{name, columns, "market,code,stamp"}
	if err := table.ensure(s.db); err != nil {
		return err
	}
	s.ready.Store(name, true)
	return nil
}

func (t tableSchema) ensure(db *sql.DB) error {
	name := t.name
	ddl := "(" + t.columns + ", PRIMARY KEY(" + t.key + "))"
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS " + quote(name) + " " + ddl + " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"); err != nil {
		return fmt.Errorf("mysql: 初始化 %s: %w", name, err)
	}
	return t.check(db)
}

func (t tableSchema) check(db reader) error {
	name := t.name
	// IF NOT EXISTS 不会改变旧表引擎，非事务表无法与覆盖标记一起回滚。
	var engine sql.NullString
	err := db.QueryRow("SELECT engine FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name=?", name).Scan(&engine)
	if err != nil {
		return fmt.Errorf("mysql: 检查表 %s: %w", name, err)
	}
	if engine.String != "InnoDB" {
		return fmt.Errorf("mysql: 表 %s 必须使用 InnoDB", name)
	}
	if err := t.checkColumns(db); err != nil {
		return err
	}
	// 锁行及幂等更新依赖唯一键。允许已有库使用不同的索引名和列顺序。
	rows, err := db.Query(`SELECT GROUP_CONCAT(column_name ORDER BY seq_in_index)
 FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name=? AND non_unique=0
 GROUP BY index_name HAVING COUNT(sub_part)=0 AND COUNT(column_name)=COUNT(*)`, name)
	if err != nil {
		return err
	}
	defer rows.Close()
	want := keyColumns(t.key)
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return err
		}
		if slices.Equal(want, keyColumns(key)) {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return fmt.Errorf("mysql: 表 %s 缺少唯一键 (%s)", name, t.key)
}

// 标准列定义只包含列名、类型和可空性。按列名核对，允许列顺序不同。
func (t tableSchema) checkColumns(db reader) error {
	rows, err := db.Query(`SELECT column_name, column_type, is_nullable, COALESCE(character_set_name,'')
 FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name=?`, t.name)
	if err != nil {
		return err
	}
	defer rows.Close()
	actual := make(map[string]string)
	for rows.Next() {
		var name, typ, nullable, charset string
		if err := rows.Scan(&name, &typ, &nullable, &charset); err != nil {
			return err
		}
		if charset != "" && charset != "utf8mb4" {
			return fmt.Errorf("mysql: %s.%s 字符集应为 utf8mb4", t.name, name)
		}
		if nullable == "NO" {
			typ += " NOT"
		}
		actual[strings.ToLower(name)] = typ + " NULL"
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for col := range strings.SplitSeq(t.columns, ",") {
		name, want, _ := strings.Cut(strings.TrimSpace(col), " ")
		if !strings.EqualFold(actual[name], want) {
			return fmt.Errorf("mysql: %s.%s 应为 %s，实际为 %q", t.name, name, want, actual[name])
		}
	}
	return nil
}

func keyColumns(key string) []string {
	cols := strings.Split(strings.ToLower(key), ",")
	slices.Sort(cols)
	return cols
}
