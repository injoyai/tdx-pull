package sqlite

import (
	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage"
	"github.com/injoyai/tdx-pull/storage/internal/barwrite"
	"xorm.io/xorm"
)

// QueryMinuteCoverage 查询分钟覆盖记录；缺少记录时返回 nil。
func (s *PullStore) QueryMinuteCoverage(code model.Code, year int) (*model.MinuteCoverage, error) {
	if err := validateMinuteCode(code, year); err != nil {
		return nil, err
	}
	exists, err := minuteFileExists(code, s.dir, year)
	if err != nil || !exists {
		return nil, err
	}
	db, release, err := s.openMinute(code, year)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := db.Sync2(new(coverageRecord)); err != nil {
		return nil, err
	}
	var c coverageRecord
	has, err := db.Table("minuteCoverage").ID(1).Get(&c)
	if err != nil || !has {
		return nil, err
	}
	return c.coverage(), nil
}

func (c coverageRecord) coverage() *model.MinuteCoverage {
	return &model.MinuteCoverage{From: c.From, Through: c.Through, TradeFallback: c.TradeFallback, IntradayVolumeChecked: c.MergedVolumeChecked}
}

func saveMinuteRows(db *xorm.Engine, batch storage.MinuteRange) error {
	before, coverage := batch.Before, batch.Coverage
	if coverage != nil || before != "" {
		if err := db.Sync2(new(coverageRecord)); err != nil {
			return err
		}
	}
	return transaction(db, func(session *xorm.Session) error {
		var old coverageRecord
		exists, err := session.IsTableExist(&old)
		if err != nil {
			return err
		}
		if !exists {
			if before != "" {
				return storage.ErrMinuteRangeChanged
			}
			return writeMin(session, batch)
		}
		query := session.ID(1)
		if coverage == nil && before == "" {
			// 普通写入也适用于尚未增加核验字段的旧库。
			query = query.Cols("ID", "From", "Through", "TradeFallback")
		}
		has, err := query.Get(&old)
		if err != nil {
			return err
		}
		var previous *model.MinuteCoverage
		if has {
			previous = old.coverage()
		}
		next, err := barwrite.Reconcile(previous, batch, func(from, before string) ([]*model.KlineMinute, error) {
			var rows []*model.KlineMinute
			err := session.Where("Time >= ? AND Time < ?", from, before).Asc("Time").Find(&rows)
			return rows, err
		})
		if err != nil {
			return err
		}
		if err := writeMin(session, batch); err != nil {
			return err
		}
		if coverage == nil {
			switch {
			case !has || next != nil && next.Through == old.Through:
				return nil
			case next == nil:
				_, err := session.ID(1).Delete(new(coverageRecord))
				return err
			default:
				_, err := session.ID(1).Cols("Through").Update(&coverageRecord{Through: next.Through})
				return err
			}
		}
		if _, err := session.Table("minuteCoverage").ID(1).Delete(new(coverageRecord)); err != nil {
			return err
		}
		_, err = session.Table("minuteCoverage").Insert(&coverageRecord{
			ID: 1, From: next.From, Through: next.Through,
			TradeFallback: next.TradeFallback, MergedVolumeChecked: next.IntradayVolumeChecked,
		})
		return err
	})
}
