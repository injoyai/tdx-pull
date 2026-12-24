package mysql

import (
	"context"
	"database/sql"
	"errors"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage"
	"github.com/injoyai/tdx-pull/storage/internal/barwrite"
)

func (s *Store) QueryMinuteCoverage(c model.Code, year int) (*model.MinuteCoverage, error) {
	if err := validYear(c, year); err != nil {
		return nil, err
	}
	prefix, err := series(c)
	if err != nil {
		return nil, err
	}
	table := minuteTable(prefix, year)
	// 未建表的年份通常没有标记，先查主键，避免逐证券查询系统表。
	if _, ready := s.ready.Load(table); !ready {
		if has, err := s.hasCoverage(c, year); !has {
			return nil, err
		}
		if ok, err := s.readable(s.db, table, minuteColumns); !ok {
			return nil, err
		}
	}
	v, _, err := coverage(s.db, table, c, year)
	if s.missingTable(table, err) {
		// 联查报缺表时，不能吞掉公共表丢失的错误。
		_, err = s.hasCoverage(c, year)
	}
	return v, err
}

func (s *Store) hasCoverage(c model.Code, year int) (bool, error) {
	var one int
	err := s.db.QueryRow("SELECT 1 FROM `coverage`"+yearFilter, c.Market, c.Code, year).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// 同一条语句核对标记和当前证券的年表数据。返回值中的 bool 表示是否存在物理标记，
// 即使年表已重建且没有该证券的数据，写事务仍需要清除旧标记。
func coverage(db reader, table string, c model.Code, year int) (*model.MinuteCoverage, bool, error) {
	var v model.MinuteCoverage
	var hasRows bool
	err := db.QueryRow("SELECT start_at,through_at,fallback_used,volume_checked,"+
		"EXISTS(SELECT 1 FROM "+quote(table)+" AS k WHERE k.market=m.market AND k.code=m.code) "+
		"FROM `coverage` AS m"+yearFilter, c.Market, c.Code, year).
		Scan(&v.From, &v.Through, &v.TradeFallback, &v.IntradayVolumeChecked, &hasRows)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !hasRows {
		return nil, true, nil
	}
	return &v, true, nil
}

func (s *Store) SaveMinute(c model.Code, year int, from string, rows []*model.KlineMinute, cov *model.MinuteCoverage) error {
	return s.saveMinutes(c, year, storage.MinuteRange{From: from, Rows: rows, Coverage: cov}, false)
}

func (s *Store) ReplaceMinuteRange(c model.Code, year int, b storage.MinuteRange) error {
	return s.saveMinutes(c, year, b, true)
}

func (s *Store) saveMinutes(c model.Code, year int, b storage.MinuteRange, check bool) error {
	if len(b.Rows) == 0 {
		return nil
	}
	if err := validYear(c, year); err != nil {
		return err
	}
	if err := barwrite.ValidateMinutes(year, b, check); err != nil {
		return err
	}
	ctx := context.Background()
	prefix, err := series(c)
	if err != nil {
		return err
	}
	table := minuteTable(prefix, year)
	if err := s.prepare(table, minuteColumns); err != nil {
		return err
	}
	return s.write(ctx, c, year, func(tx *sql.Tx) error {
		old, stored, err := coverage(tx, table, c, year)
		if err != nil {
			return err
		}
		next, err := barwrite.Reconcile(old, b, func(from, before string) ([]*model.KlineMinute, error) {
			return minutes(tx, table, c, from, before, false)
		})
		if err != nil {
			return err
		}
		if err := writeMinutes(tx, table, c, b); err != nil {
			return err
		}
		// 失效标记也要在本次事务内清除，避免局部补写后重新生效。
		if !stored && next == nil || old != nil && next != nil && *old == *next {
			return nil
		}
		if stored {
			if _, err := tx.Exec("DELETE FROM `coverage`"+yearFilter, c.Market, c.Code, year); err != nil {
				return err
			}
		}
		if next == nil {
			return nil
		}
		_, err = tx.Exec(`INSERT INTO coverage(market,code,source_year,start_at,through_at,fallback_used,volume_checked)
			VALUES(?,?,?,?,?,?,?)`, c.Market, c.Code, year, next.From, next.Through, next.TradeFallback, next.IntradayVolumeChecked)
		return err
	})
}
