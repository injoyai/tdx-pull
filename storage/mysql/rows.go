package mysql

import (
	"context"
	"database/sql"
	"errors"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage"
	"github.com/injoyai/tdx-pull/storage/internal/barwrite"
)

const (
	fields         = "stamp,open_price,high_price,low_price,close_price,volume,amount"
	securityFilter = " WHERE market=? AND code=?"
)

type reader interface {
	QueryRow(string, ...any) *sql.Row
	Query(string, ...any) (*sql.Rows, error)
}

func lastDay(db reader, table string, c model.Code) (*model.KlineDay, error) {
	var k model.KlineDay
	err := db.QueryRow("SELECT "+fields+" FROM "+quote(table)+securityFilter+" ORDER BY stamp DESC LIMIT 1", c.Market, c.Code).Scan(&k.Time, &k.Open, &k.High, &k.Low, &k.Close, &k.Volume, &k.Amount)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &k, nil
}

func queryDays(db reader, table string, c model.Code, start, end string) ([]*model.KlineDay, error) {
	if end == "" {
		end = "9999-12-31"
	}
	rows, err := db.Query("SELECT "+fields+" FROM "+quote(table)+securityFilter+" AND stamp BETWEEN ? AND ? ORDER BY stamp", c.Market, c.Code, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.KlineDay
	for rows.Next() {
		var k model.KlineDay
		if err := rows.Scan(&k.Time, &k.Open, &k.High, &k.Low, &k.Close, &k.Volume, &k.Amount); err != nil {
			return nil, err
		}
		out = append(out, &k)
	}
	return out, rows.Err()
}

func writeDays(tx *sql.Tx, table string, c model.Code, from string, rows []*model.KlineDay) error {
	if _, err := tx.Exec("DELETE FROM "+quote(table)+securityFilter+" AND stamp>=?", c.Market, c.Code, from); err != nil {
		return err
	}
	return insertDays(tx, table, c, rows)
}

func insertDays(tx *sql.Tx, table string, c model.Code, rows []*model.KlineDay) error {
	return insert(context.Background(), tx, "INSERT INTO "+quote(table)+"(market,code,"+fields+") VALUES ", "(?,?,?,?,?,?,?,?,?)", rows, func(a []any, k *model.KlineDay) []any {
		return append(a, c.Market, c.Code, k.Time, k.Open, k.High, k.Low, k.Close, k.Volume, k.Amount)
	})
}

// 公开查询含两端，事务内的快照核对不含右端。
func minutes(db reader, table string, c model.Code, start, end string, inclusive bool) ([]*model.KlineMinute, error) {
	op := "<"
	if inclusive {
		op = "<="
		if end == "" {
			end = "9999-12-31 23:59"
		}
	}
	rows, err := db.Query("SELECT "+fields+",source FROM "+quote(table)+securityFilter+" AND stamp>=? AND stamp"+op+"? ORDER BY stamp", c.Market, c.Code, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.KlineMinute
	for rows.Next() {
		var k model.KlineMinute
		if err := rows.Scan(&k.Time, &k.Open, &k.High, &k.Low, &k.Close, &k.Volume, &k.Amount, &k.Source); err != nil {
			return nil, err
		}
		out = append(out, &k)
	}
	return out, rows.Err()
}

func writeMinutes(tx *sql.Tx, table string, c model.Code, b storage.MinuteRange) error {
	from, exclusive, onlyAdd, rows := barwrite.Changes(b)
	if !onlyAdd {
		op := ">="
		if exclusive {
			op = ">"
		}
		stmt := "DELETE FROM " + quote(table) + securityFilter + " AND stamp" + op + "?"
		args := []any{c.Market, c.Code, from}
		if b.Before != "" {
			stmt += " AND stamp<?"
			args = append(args, b.Before)
		}
		if _, err := tx.Exec(stmt, args...); err != nil {
			return err
		}
	}
	return insert(context.Background(), tx, "INSERT INTO "+quote(table)+"(market,code,"+fields+",source) VALUES ", "(?,?,?,?,?,?,?,?,?,?)", rows, func(a []any, k *model.KlineMinute) []any {
		return append(a, c.Market, c.Code, k.Time, k.Open, k.High, k.Low, k.Close, k.Volume, k.Amount, k.Source)
	})
}
