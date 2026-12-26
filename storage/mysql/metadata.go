package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx/v2/protocol"
)

// 分块处理大范围元数据快照，所有批次共用同一个事务和读取视图。
func eachScope(keys []string, fn func(string, []any) error) error {
	for chunk := range slices.Chunk(keys, batchSize) {
		args := make([]any, len(chunk))
		for i, k := range chunk {
			args[i] = k
		}
		list := "(?" + strings.Repeat(",?", len(chunk)-1) + ")"
		if err := fn(list, args); err != nil {
			return err
		}
	}
	return nil
}

func refreshKeys(prefix string, scope []string) []string {
	keys := make([]string, len(scope))
	for i, k := range scope {
		keys[i] = prefix + k
	}
	return keys
}

func oldest(ctx context.Context, tx *sql.Tx, keys []string) (time.Time, error) {
	var at time.Time
	var count int
	err := eachScope(keys, func(list string, args []any) error {
		var n int
		var stamp sql.NullInt64
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*),MIN(fetched_ns) FROM `refresh` WHERE scope_key IN "+list, args...).Scan(&n, &stamp); err != nil {
			return err
		}
		count += n
		if stamp.Valid {
			v := time.Unix(0, stamp.Int64).UTC()
			if at.IsZero() || v.Before(at) {
				at = v
			}
		}
		return nil
	})
	if err != nil || count != len(keys) {
		return time.Time{}, err
	}
	return at, nil
}

func refresh(ctx context.Context, tx *sql.Tx, keys []string, at time.Time) error {
	if err := eachScope(keys, func(list string, args []any) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM `refresh` WHERE scope_key IN "+list, args...)
		return err
	}); err != nil {
		return err
	}
	return insert(ctx, tx, "INSERT INTO `refresh`(scope_key,fetched_ns) VALUES ", "(?,?)", keys, func(a []any, key string) []any { return append(a, key, at.UnixNano()) })
}

func codeScopes(exchanges []protocol.Exchange) []string {
	scope := make([]string, len(exchanges))
	for i, ex := range exchanges {
		scope[i] = model.CodeScope(ex)
	}
	return scope
}

func (s *Store) ReplaceCodes(ctx context.Context, snap model.CodeSnapshot) error {
	if err := snap.Validate(); err != nil {
		return err
	}
	scope := codeScopes(snap.Exchanges)
	return s.write(ctx, model.Code{Code: "codes"}, 0, func(tx *sql.Tx) error {
		if err := eachScope(scope, func(list string, args []any) error {
			_, err := tx.ExecContext(ctx, "DELETE FROM `codes` WHERE market IN "+list, args...)
			return err
		}); err != nil {
			return err
		}
		err := insert(ctx, tx, "INSERT INTO `codes`(market,code,name,lot_size,decimals_count,last_price) VALUES ", "(?,?,?,?,?,?)", snap.Rows, func(a []any, r *model.CodeModel) []any {
			return append(a, r.Exchange, r.Code, r.Name, r.Multiple, r.Decimal, r.LastPrice)
		})
		if err != nil {
			return err
		}
		return refresh(ctx, tx, refreshKeys("codes:", scope), snap.FetchedAt)
	})
}

func (s *Store) LoadCodes(ctx context.Context, exchanges []protocol.Exchange) (model.CodeSnapshot, error) {
	var out model.CodeSnapshot
	if err := (model.CodeSnapshot{Exchanges: exchanges, FetchedAt: time.Now()}).Validate(); err != nil {
		return out, err
	}
	out.Exchanges = slices.Clone(exchanges)
	scope := codeScopes(exchanges)
	slices.Sort(scope)
	err := s.transaction(ctx, true, func(tx *sql.Tx) error {
		err := eachScope(scope, func(list string, args []any) error {
			rows, err := tx.QueryContext(ctx, "SELECT market,code,name,lot_size,decimals_count,last_price FROM `codes` WHERE market IN "+list+" ORDER BY market,code", args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var v model.CodeModel
				if err := rows.Scan(&v.Exchange, &v.Code, &v.Name, &v.Multiple, &v.Decimal, &v.LastPrice); err != nil {
					return err
				}
				out.Rows = append(out.Rows, &v)
			}
			return rows.Err()
		})
		if err != nil {
			return err
		}
		out.FetchedAt, err = oldest(ctx, tx, refreshKeys("codes:", scope))
		return err
	})
	if err != nil {
		return model.CodeSnapshot{}, err
	}
	return out, nil
}

func (s *Store) ReplaceGbbq(ctx context.Context, snap model.GbbqSnapshot) error {
	if err := snap.Validate(); err != nil {
		return err
	}
	return s.write(ctx, model.Code{Code: "gbbq"}, 0, func(tx *sql.Tx) error {
		if err := eachScope(snap.Codes, func(list string, args []any) error {
			_, err := tx.ExecContext(ctx, "DELETE FROM `gbbq` WHERE code IN "+list, args...)
			return err
		}); err != nil {
			return err
		}
		// 同一证券同一时刻可以有多条事件，保留快照中的先后顺序。
		seq := 0
		err := insert(ctx, tx, "INSERT INTO `gbbq`(code,event_ns,seq,category,c1,c2,c3,c4) VALUES ", "(?,?,?,?,?,?,?,?)", snap.Rows, func(a []any, r *model.Gbbq) []any {
			seq++
			return append(a, r.Code, r.Time.UnixNano(), seq, r.Category, r.C1, r.C2, r.C3, r.C4)
		})
		if err != nil {
			return err
		}
		return refresh(ctx, tx, refreshKeys("gbbq:", snap.Codes), snap.FetchedAt)
	})
}

func (s *Store) LoadGbbq(ctx context.Context, codes []string) (model.GbbqSnapshot, error) {
	var out model.GbbqSnapshot
	if err := (model.GbbqSnapshot{Codes: codes, FetchedAt: time.Now()}).Validate(); err != nil {
		return out, err
	}
	out.Codes = slices.Clone(codes)
	scope := slices.Clone(codes)
	slices.Sort(scope)
	err := s.transaction(ctx, true, func(tx *sql.Tx) error {
		err := eachScope(scope, func(list string, args []any) error {
			rows, err := tx.QueryContext(ctx, "SELECT code,event_ns,category,c1,c2,c3,c4 FROM `gbbq` WHERE code IN "+list+" ORDER BY code,event_ns,seq", args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var v model.Gbbq
				var ns int64
				if err := rows.Scan(&v.Code, &ns, &v.Category, &v.C1, &v.C2, &v.C3, &v.C4); err != nil {
					return err
				}
				v.Time = time.Unix(0, ns).In(protocol.Location())
				out.Rows = append(out.Rows, &v)
			}
			return rows.Err()
		})
		if err != nil {
			return err
		}
		out.FetchedAt, err = oldest(ctx, tx, refreshKeys("gbbq:", scope))
		return err
	})
	if err != nil {
		return model.GbbqSnapshot{}, err
	}
	return out, nil
}

func (s *Store) ReplaceFinance(ctx context.Context, snap model.FinanceSnapshot) error {
	if err := snap.Validate(); err != nil {
		return err
	}
	payload := make(map[string][]byte, len(snap.Codes))
	for _, code := range snap.Codes {
		data, err := json.Marshal(snap.Rows[code])
		if err != nil {
			return err
		}
		payload[code] = data
	}
	return s.write(ctx, model.Code{Code: "finance"}, 0, func(tx *sql.Tx) error {
		if err := eachScope(snap.Codes, func(list string, args []any) error {
			_, err := tx.ExecContext(ctx, "DELETE FROM `finance` WHERE code IN "+list, args...)
			return err
		}); err != nil {
			return err
		}
		err := insert(ctx, tx, "INSERT INTO `finance`(code,payload) VALUES ", "(?,?)", snap.Codes, func(a []any, code string) []any {
			return append(a, code, payload[code])
		})
		if err != nil {
			return err
		}
		return refresh(ctx, tx, refreshKeys("finance:", snap.Codes), snap.FetchedAt)
	})
}

func (s *Store) LoadFinance(ctx context.Context, codes []string) (model.FinanceSnapshot, error) {
	out := model.FinanceSnapshot{Codes: slices.Clone(codes), Rows: make(map[string]model.FinanceInfo, len(codes))}
	if err := out.ValidateScope(); err != nil {
		return model.FinanceSnapshot{}, err
	}
	err := s.transaction(ctx, true, func(tx *sql.Tx) error {
		err := eachScope(codes, func(list string, args []any) error {
			rows, err := tx.QueryContext(ctx, "SELECT code,payload FROM `finance` WHERE code IN "+list, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var code string
				var data []byte
				var info model.FinanceInfo
				if err := rows.Scan(&code, &data); err != nil {
					return err
				}
				if err := json.Unmarshal(data, &info); err != nil {
					return err
				}
				out.Rows[code] = info
			}
			return rows.Err()
		})
		if err != nil {
			return err
		}
		out.FetchedAt, err = oldest(ctx, tx, refreshKeys("finance:", codes))
		return err
	})
	if err != nil {
		return model.FinanceSnapshot{}, err
	}
	if err := out.ValidateScope(); err != nil {
		return model.FinanceSnapshot{}, err
	}
	return out, nil
}

func calendar(ctx context.Context, tx *sql.Tx, market protocol.MarketID) (model.WorkdaySnapshot, error) {
	out := model.WorkdaySnapshot{Market: market}
	var ns int64
	err := tx.QueryRowContext(ctx, "SELECT source,start_at,through_at,fetched_ns FROM `calendar` WHERE market=?", market).Scan(&out.Source, &out.From, &out.Through, &ns)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return model.WorkdaySnapshot{}, err
	}
	out.FetchedAt = time.Unix(0, ns).UTC()
	return out, nil
}

func (s *Store) LoadWorkdays(ctx context.Context, market protocol.MarketID) (model.WorkdaySnapshot, error) {
	var out model.WorkdaySnapshot
	err := s.transaction(ctx, true, func(tx *sql.Tx) error {
		var err error
		out, err = calendar(ctx, tx, market)
		if err != nil || out.From == "" {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT stamp FROM `workday` WHERE market=? ORDER BY stamp", market)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var date string
			if err := rows.Scan(&date); err != nil {
				return err
			}
			out.Dates = append(out.Dates, date)
		}
		return rows.Err()
	})
	if err != nil {
		return model.WorkdaySnapshot{}, err
	}
	return out, nil
}

func (s *Store) SaveWorkdays(ctx context.Context, snap model.WorkdaySnapshot) error {
	if err := snap.Validate(); err != nil {
		return err
	}
	if snap.From == "" || snap.FetchedAt.IsZero() {
		return errors.New("mysql: 缺少日历覆盖范围或刷新时间")
	}
	return s.write(ctx, model.Code{Code: "calendar"}, 0, func(tx *sql.Tx) error {
		old, err := calendar(ctx, tx, snap.Market)
		if err != nil {
			return err
		}
		from, through := snap.From, snap.Through
		if old.From != "" {
			a, err := time.Parse(time.DateOnly, min(old.Through, through))
			if err != nil {
				return err
			}
			b, err := time.Parse(time.DateOnly, max(old.From, from))
			if err != nil {
				return err
			}
			if old.Source != snap.Source || b.After(a.AddDate(0, 0, 1)) {
				return errors.New("mysql: 日历来源不同或覆盖不相接")
			}
			from, through = min(old.From, from), max(old.Through, through)
		}
		// 只替换本次扫描区间，保留区间以外的已观察日期。
		if _, err := tx.ExecContext(ctx, "DELETE FROM `workday` WHERE market=? AND stamp BETWEEN ? AND ?", snap.Market, snap.From, snap.Through); err != nil {
			return err
		}
		err = insert(ctx, tx, "INSERT INTO `workday`(market,stamp) VALUES ", "(?,?)", snap.Dates, func(a []any, date string) []any { return append(a, snap.Market, date) })
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO calendar(market,source,start_at,through_at,fetched_ns) VALUES(?,?,?,?,?)
			ON DUPLICATE KEY UPDATE start_at=?,through_at=?,fetched_ns=?`, snap.Market, snap.Source, from, through, snap.FetchedAt.UnixNano(), from, through, snap.FetchedAt.UnixNano())
		return err
	})
}
