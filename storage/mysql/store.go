// Package mysql 提供 MySQL 行情和元数据存储。
package mysql

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"

	driver "github.com/go-sql-driver/mysql"
	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage"
)

var (
	_ storage.BarStore         = (*Store)(nil)
	_ storage.DayRangeStore    = (*Store)(nil)
	_ storage.DayTailStore     = (*Store)(nil)
	_ storage.MinuteYearStore  = (*Store)(nil)
	_ storage.MinuteRangeStore = (*Store)(nil)
	_ storage.DefinitionStore  = (*Store)(nil)
)

// Store 持有一个数据集的连接池，可供多个服务并发使用。
type Store struct {
	db       *sql.DB
	identity string
	ready    sync.Map // 仅缓存已完成建表和校验的行情表。
}

// New 连接 DSN 指定的已有数据库并初始化公共表。行情表首次写入时创建。
func New(dsn string) (*Store, error) {
	cfg, err := driver.ParseDSN(dsn)
	if err != nil || cfg.DBName == "" {
		return nil, errors.New("mysql: 需要包含数据库名的有效 DSN")
	}
	if err := cfg.Apply(driver.Charset("utf8mb4", "")); err != nil {
		return nil, err
	}
	conn, err := driver.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(conn)
	for _, table := range sharedTables {
		if err := table.ensure(db); err != nil {
			db.Close()
			return nil, err
		}
	}
	return &Store{db: db, identity: "mysql:" + cfg.Net + "(" + cfg.Addr + ")/" + cfg.DBName}, nil
}

// Close 关闭存储的连接池。
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Identity() string { return s.identity }

func (s *Store) transaction(ctx context.Context, readOnly bool, fn func(*sql.Tx) error) error {
	level := sql.LevelReadCommitted
	if readOnly {
		level = sql.LevelRepeatableRead
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: level, ReadOnly: readOnly})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// 插入或锁定同一条主键，确保空表首次写入时也能串行比较快照。
// 日线使用年份 0，元数据以空市场和数据种类隔离，事务结束后释放行锁。
func (s *Store) write(ctx context.Context, c model.Code, year int, fn func(*sql.Tx) error) error {
	return s.transaction(ctx, false, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO locks(market,code,source_year) VALUES(?,?,?)
			ON DUPLICATE KEY UPDATE source_year=source_year`, c.Market, c.Code, year)
		if err != nil {
			return err
		}
		return fn(tx)
	})
}

const batchSize = 500

// 每批使用一条参数化 INSERT，调用方的事务覆盖所有批次。
func insert[T any](ctx context.Context, tx *sql.Tx, prefix, group string, rows []T, appendRow func([]any, T) []any) error {
	for len(rows) > 0 {
		n := min(batchSize, len(rows))
		args := make([]any, 0, n*strings.Count(group, "?"))
		for _, row := range rows[:n] {
			args = appendRow(args, row)
		}
		if _, err := tx.ExecContext(ctx, prefix+group+strings.Repeat(","+group, n-1), args...); err != nil {
			return err
		}
		rows = rows[n:]
	}
	return nil
}

func (s *Store) LoadUpdate(key string) (int64, bool, error) {
	var v int64
	err := s.db.QueryRow("SELECT mark_value FROM `progress` WHERE mark_key=?", key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return v, err == nil, err
}

func (s *Store) SaveUpdate(key string, v int64) error {
	if strings.HasPrefix(key, "pull:definition:") {
		ok, err := s.BindDefinition(key, v)
		if err == nil && !ok {
			return errors.New("mysql: 市场定义已绑定到其他版本")
		}
		return err
	}
	_, err := s.db.Exec("INSERT INTO `progress`(mark_key,mark_value) VALUES(?,?) ON DUPLICATE KEY UPDATE mark_value=?", key, v, v)
	return err
}

// BindDefinition 同一键只接受首次绑定的负数指纹。
func (s *Store) BindDefinition(key string, token int64) (bool, error) {
	if token >= 0 {
		return false, errors.New("mysql: 定义指纹必须为负数")
	}
	var current int64
	err := s.transaction(context.Background(), false, func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO `progress`(mark_key,mark_value) VALUES(?,?) ON DUPLICATE KEY UPDATE mark_value=mark_value", key, token); err != nil {
			return err
		}
		return tx.QueryRow("SELECT mark_value FROM `progress` WHERE mark_key=?", key).Scan(&current)
	})
	return err == nil && current == token, err
}
