package sqlite

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage"
	"github.com/injoyai/tdx-pull/storage/internal/financewrite"
	"xorm.io/xorm"
)

var _ storage.FinanceStore = (*Metadata)(nil)

type reportRecord struct {
	Code     string `xorm:"pk"`
	Stamp    string `xorm:"pk"`
	Revision int    `xorm:"pk"`
	Payload  []byte
}

func (*reportRecord) TableName() string { return "finance_report" }

type financeDayRecord struct {
	Code    string `xorm:"pk"`
	Stamp   string `xorm:"pk"`
	Payload []byte
}

func (*financeDayRecord) TableName() string { return "finance_day" }

func (s *Metadata) LastFinanceDay(ctx context.Context, code string) (string, error) {
	if err := model.ValidateFinanceCode(code); err != nil {
		return "", err
	}
	var r financeDayRecord
	_, err := s.db.Context(ctx).Cols(s.column("Stamp")).Where(s.column("Code")+"=?", code).Desc(s.column("Stamp")).Get(&r)
	return r.Stamp, err
}

func (s *Metadata) LoadFinanceHistory(ctx context.Context, code, from, through string) (model.FinanceHistory, error) {
	var h model.FinanceHistory
	if err := model.ValidateFinanceCode(code); err != nil {
		return h, err
	}
	if err := model.ValidateTimeRange(from, through, time.DateOnly); err != nil {
		return h, err
	}
	h.Code = code
	err := transactionContext(ctx, s.db, func(tx *xorm.Session) error {
		var reports []reportRecord
		if err := tx.Where(s.column("Code")+"=?", code).Asc(s.column("Stamp"), s.column("Revision")).Find(&reports); err != nil {
			return err
		}
		for _, row := range reports {
			var r model.FinanceReport
			if err := json.Unmarshal(row.Payload, &r); err != nil {
				return err
			}
			h.Reports = append(h.Reports, r)
		}
		q := tx.Where(s.column("Code")+"=?", code).Asc(s.column("Stamp"))
		if from != "" {
			q = q.And(s.column("Stamp")+">=?", from)
		}
		if through != "" {
			q = q.And(s.column("Stamp")+"<=?", through)
		}
		var days []financeDayRecord
		if err := q.Find(&days); err != nil {
			return err
		}
		for _, row := range days {
			var d model.FinanceDay
			if err := json.Unmarshal(row.Payload, &d); err != nil {
				return err
			}
			h.Days = append(h.Days, d)
		}
		var err error
		h.FetchedAt, err = oldestRefresh(tx, []string{"history:" + code}, s.column("Key"))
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

func (s *Metadata) SaveFinanceHistory(ctx context.Context, previous time.Time, h model.FinanceHistory) error {
	if err := h.Validate(); err != nil {
		return err
	}
	if len(h.Days) == 0 && len(h.Reports) == 0 {
		return ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return transactionContext(ctx, s.db, func(tx *xorm.Session) error {
		key := "history:" + h.Code
		at, err := oldestRefresh(tx, []string{key}, s.column("Key"))
		if err != nil {
			return err
		}
		if !at.Equal(previous) || !h.FetchedAt.After(at) {
			return storage.ErrFinanceChanged
		}
		if err := financewrite.ValidateAppend(h.Reports, func(period string) (model.FinanceReport, error) {
			var row reportRecord
			var prev model.FinanceReport
			ok, err := tx.Where(s.column("Code")+"=? AND "+s.column("Stamp")+"=?", h.Code, period).
				Desc(s.column("Revision")).Get(&row)
			if err == nil && ok {
				err = json.Unmarshal(row.Payload, &prev)
			}
			return prev, err
		}); err != nil {
			return err
		}
		for _, r := range h.Reports {
			data, err := json.Marshal(r)
			if err != nil {
				return err
			}
			if _, err := tx.Insert(&reportRecord{h.Code, r.Period, r.Version, data}); err != nil {
				return err
			}
		}
		for chunk := range slices.Chunk(h.Days, 100) {
			stamps := make([]string, 0, len(chunk))
			rows := make([]financeDayRecord, 0, len(chunk))
			for _, d := range chunk {
				data, err := json.Marshal(d)
				if err != nil {
					return err
				}
				stamps = append(stamps, d.Time)
				rows = append(rows, financeDayRecord{h.Code, d.Time, data})
			}
			if _, err := tx.Where(s.column("Code")+"=?", h.Code).In(s.column("Stamp"), stamps).Delete(new(financeDayRecord)); err != nil {
				return err
			}
			if _, err := tx.Insert(rows); err != nil {
				return err
			}
		}
		return saveState(tx, metadataState{Key: key, FetchedAt: h.FetchedAt.UnixNano()})
	})
}
