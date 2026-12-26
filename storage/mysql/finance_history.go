package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage"
	"github.com/injoyai/tdx-pull/storage/internal/financewrite"
)

var _ storage.FinanceStore = (*Store)(nil)

func (s *Store) LastFinanceDay(ctx context.Context, code string) (string, error) {
	if err := model.ValidateFinanceCode(code); err != nil {
		return "", err
	}
	var last sql.NullString
	err := s.db.QueryRowContext(ctx, "SELECT MAX(stamp) FROM finance_day WHERE code=?", code).Scan(&last)
	return last.String, err
}

func readFinance[T any](ctx context.Context, tx *sql.Tx, dst *[]T, query string, args ...any) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return err
		}
		var r T
		if err := json.Unmarshal(data, &r); err != nil {
			return err
		}
		*dst = append(*dst, r)
	}
	return rows.Err()
}

func (s *Store) LoadFinanceHistory(ctx context.Context, code, from, through string) (model.FinanceHistory, error) {
	var h model.FinanceHistory
	if err := model.ValidateFinanceCode(code); err != nil {
		return h, err
	}
	if err := model.ValidateTimeRange(from, through, time.DateOnly); err != nil {
		return h, err
	}
	h.Code = code
	err := s.transaction(ctx, true, func(tx *sql.Tx) error {
		if err := readFinance(ctx, tx, &h.Reports, "SELECT payload FROM finance_report WHERE code=? ORDER BY stamp,revision", code); err != nil {
			return err
		}
		query := "SELECT payload FROM finance_day WHERE code=?"
		args := []any{code}
		if from != "" {
			query += " AND stamp>=?"
			args = append(args, from)
		}
		if through != "" {
			query += " AND stamp<=?"
			args = append(args, through)
		}
		if err := readFinance(ctx, tx, &h.Days, query+" ORDER BY stamp", args...); err != nil {
			return err
		}
		var err error
		h.FetchedAt, err = oldest(ctx, tx, []string{"history:" + code})
		return err
	})
	if err == nil {
		err = h.Validate()
	}
	if err != nil {
		return model.FinanceHistory{}, err
	}
	return h, nil
}

func (s *Store) SaveFinanceHistory(ctx context.Context, previous time.Time, h model.FinanceHistory) error {
	if err := h.Validate(); err != nil {
		return err
	}
	if len(h.Days) == 0 && len(h.Reports) == 0 {
		return ctx.Err()
	}
	return s.write(ctx, model.Code{Code: "history:" + h.Code}, 0, func(tx *sql.Tx) error {
		keys := []string{"history:" + h.Code}
		at, err := oldest(ctx, tx, keys)
		if err != nil {
			return err
		}
		if !at.Equal(previous) || !h.FetchedAt.After(at) {
			return storage.ErrFinanceChanged
		}
		if err := financewrite.ValidateAppend(h.Reports, func(period string) (model.FinanceReport, error) {
			var rows []model.FinanceReport
			err := readFinance(ctx, tx, &rows, "SELECT payload FROM finance_report WHERE code=? AND stamp=? ORDER BY revision DESC LIMIT 1", h.Code, period)
			if err != nil || len(rows) == 0 {
				return model.FinanceReport{}, err
			}
			return rows[0], nil
		}); err != nil {
			return err
		}
		type record struct {
			stamp   string
			version int
			payload []byte
		}
		reports := make([]record, 0, len(h.Reports))
		for _, r := range h.Reports {
			data, err := json.Marshal(r)
			if err != nil {
				return err
			}
			reports = append(reports, record{r.Period, r.Version, data})
		}
		if err := insert(ctx, tx, "INSERT INTO finance_report(code,stamp,revision,payload) VALUES ", "(?,?,?,?)", reports, func(a []any, r record) []any {
			return append(a, h.Code, r.stamp, r.version, r.payload)
		}); err != nil {
			return err
		}
		stamps := make([]string, len(h.Days))
		days := make([]record, len(h.Days))
		for j, d := range h.Days {
			stamps[j] = d.Time
			data, err := json.Marshal(d)
			if err != nil {
				return err
			}
			days[j] = record{stamp: d.Time, payload: data}
		}
		if err := eachScope(stamps, func(list string, args []any) error {
			_, err := tx.ExecContext(ctx, "DELETE FROM finance_day WHERE code=? AND stamp IN "+list, append([]any{h.Code}, args...)...)
			return err
		}); err != nil {
			return err
		}
		if err := insert(ctx, tx, "INSERT INTO finance_day(code,stamp,payload) VALUES ", "(?,?,?)", days, func(a []any, r record) []any {
			return append(a, h.Code, r.stamp, r.payload)
		}); err != nil {
			return err
		}
		return refresh(ctx, tx, keys, h.FetchedAt)
	})
}
