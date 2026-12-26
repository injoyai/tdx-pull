package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage"
	"github.com/injoyai/tdx-pull/storage/internal/barwrite"
	"github.com/injoyai/tdx/v2/protocol"
)

const yearFilter = " WHERE market=? AND code=? AND source_year=?"

func validCode(c model.Code) error {
	if c.Market == "" || c.Code == "" || len(c.Market) > 512 || len(c.Code) > 512 {
		return errors.New("mysql: 市场和代码须为 1 至 512 字节")
	}
	return nil
}

func validYear(c model.Code, year int) error {
	if year < 1 || year > 9999 {
		return fmt.Errorf("mysql: 无效年份 %d", year)
	}
	return validCode(c)
}

func (s *Store) LastDayTime(c model.Code) (string, error) {
	k, err := s.LastDay(c)
	if k == nil {
		return "", err
	}
	return k.Time, nil
}

func (s *Store) LastDay(c model.Code) (*model.KlineDay, error) {
	table, err := dayTable(c)
	if err != nil {
		return nil, err
	}
	if ok, err := s.readable(s.db, table, dayColumns); !ok {
		return nil, err
	}
	k, err := lastDay(s.db, table, c)
	if s.missingTable(table, err) {
		return nil, nil
	}
	return k, err
}

func (s *Store) QueryDay(c model.Code, start, end string) ([]*model.KlineDay, error) {
	table, err := dayTable(c)
	if err != nil {
		return nil, err
	}
	if err := model.ValidateTimeRange(start, end, time.DateOnly); err != nil {
		return nil, err
	}
	if ok, err := s.readable(s.db, table, dayColumns); !ok {
		return nil, err
	}
	rows, err := queryDays(s.db, table, c, start, end)
	if s.missingTable(table, err) {
		return nil, nil
	}
	return rows, err
}

func (s *Store) ApplyDayRange(c model.Code, b storage.DayRange) error {
	if len(b.Rows) == 0 {
		return nil
	}
	table, err := dayTable(c)
	if err != nil {
		return err
	}
	if err := barwrite.ValidateDayRange(b); err != nil {
		return err
	}
	if err := s.prepare(table, dayColumns); err != nil {
		return err
	}
	return s.write(context.Background(), c, 0, func(tx *sql.Tx) error {
		current, err := queryDays(tx, table, c, b.From, b.Through)
		if err != nil {
			return err
		}
		keys, err := barwrite.DayReplacements(b, current)
		if err != nil {
			return err
		}
		for len(keys) > 0 {
			n := min(len(keys), batchSize)
			args := []any{c.Market, c.Code}
			for _, key := range keys[:n] {
				args = append(args, key)
			}
			stmt := "DELETE FROM " + quote(table) + securityFilter + " AND stamp IN (?" + strings.Repeat(",?", n-1) + ")"
			if _, err := tx.Exec(stmt, args...); err != nil {
				return err
			}
			keys = keys[n:]
		}
		return insertDays(tx, table, c, b.Rows)
	})
}

func (s *Store) SaveDay(c model.Code, from string, rows []*model.KlineDay) error {
	return s.saveDay(c, from, nil, rows, false)
}

func (s *Store) ReplaceDayTail(c model.Code, from string, previous *model.KlineDay, rows []*model.KlineDay) error {
	return s.saveDay(c, from, previous, rows, true)
}

func (s *Store) saveDay(c model.Code, from string, previous *model.KlineDay, rows []*model.KlineDay, check bool) error {
	if len(rows) == 0 {
		return nil
	}
	table, err := dayTable(c)
	if err != nil {
		return err
	}
	if err := barwrite.ValidateDays(from, previous, rows, check); err != nil {
		return err
	}
	if err := s.prepare(table, dayColumns); err != nil {
		return err
	}
	ctx := context.Background()
	return s.write(ctx, c, 0, func(tx *sql.Tx) error {
		if check {
			current, err := lastDay(tx, table, c)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(current, previous) {
				return storage.ErrDayTailChanged
			}
		}
		return writeDays(tx, table, c, from, rows)
	})
}

func (s *Store) LastMinuteTime(c model.Code, year int) (string, error) {
	if err := validYear(c, year); err != nil {
		return "", err
	}
	prefix, err := series(c)
	if err != nil {
		return "", err
	}
	table := minuteTable(prefix, year)
	if ok, err := s.readable(s.db, table, minuteColumns); !ok {
		return "", err
	}
	var stamp sql.NullString
	err = s.db.QueryRow("SELECT MAX(stamp) FROM "+quote(table)+securityFilter, c.Market, c.Code).Scan(&stamp)
	if s.missingTable(table, err) {
		return "", nil
	}
	return stamp.String, err
}

func (s *Store) FirstMinuteYear(c model.Code) (int, error) {
	prefix, err := series(c)
	if err != nil {
		return 0, err
	}
	years, err := minuteYears(s.db, prefix, "", "")
	if err != nil {
		return 0, err
	}
	// 同类证券共用年表，必须按证券核对是否实际有行。
	for _, year := range years {
		last, err := s.LastMinuteTime(c, year)
		if err != nil {
			return 0, err
		}
		if last != "" {
			return year, nil
		}
	}
	return 0, nil
}

func (s *Store) QueryMinute(c model.Code, start, end string) ([]*model.KlineMinute, error) {
	prefix, err := series(c)
	if err != nil {
		return nil, err
	}
	if err := model.ValidateTimeRange(start, end, protocol.TimeLayout); err != nil {
		return nil, err
	}
	if start != "" && end != "" && start[:4] == end[:4] {
		table := prefix + "_minute_" + start[:4]
		if ok, err := s.readable(s.db, table, minuteColumns); !ok {
			return nil, err
		}
		rows, err := minutes(s.db, table, c, start, end, true)
		if s.missingTable(table, err) {
			return nil, nil
		}
		return rows, err
	}
	var out []*model.KlineMinute
	err = s.transaction(context.Background(), true, func(tx *sql.Tx) error {
		years, err := minuteYears(tx, prefix, start, end)
		if err != nil {
			return err
		}
		for _, year := range years {
			table := minuteTable(prefix, year)
			if ok, err := s.readable(tx, table, minuteColumns); err != nil {
				return err
			} else if !ok {
				continue
			}
			rows, err := minutes(tx, table, c, start, end, true)
			if err != nil {
				return err
			}
			out = append(out, rows...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) LoadMinuteEmptyScan(c model.Code, year int) (*model.MinuteEmptyScan, error) {
	if err := validYear(c, year); err != nil {
		return nil, err
	}
	var scan model.MinuteEmptyScan
	err := s.db.QueryRow("SELECT start_at,checked_at FROM `scan`"+yearFilter, c.Market, c.Code, year).Scan(&scan.From, &scan.CheckedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &scan, nil
}

func (s *Store) SaveMinuteEmptyScan(c model.Code, year int, scan model.MinuteEmptyScan) error {
	if err := validYear(c, year); err != nil {
		return err
	}
	if err := model.ValidateTimeRange(scan.From, "", protocol.TimeLayout); err != nil {
		return err
	}
	_, err := s.db.Exec(`INSERT INTO scan(market,code,source_year,start_at,checked_at) VALUES(?,?,?,?,?)
		ON DUPLICATE KEY UPDATE start_at=?,checked_at=?`, c.Market, c.Code, year, scan.From, scan.CheckedAt, scan.From, scan.CheckedAt)
	return err
}
