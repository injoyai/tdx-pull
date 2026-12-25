package pull

import (
	"fmt"
	"reflect"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
)

// 未配置的 Day.Category 为零，直接发包会误查五分钟线。
func dayCategory(i protocol.Instrument) (uint8, error) {
	rules, ok := i.Rules()
	day := rules.Kline(protocol.TypeKlineDay, protocol.KlinePage)
	if !ok || !day.Supported {
		return 0, fmt.Errorf("pull: %s 不支持分页日线", i.QueryCode())
	}
	return day.Category, nil
}

// 查询期间不持有数据库事务。增量核对尾记录，回补核对指定日期区间。
func pullDaysResult(s *Service, code model.Code, fetch func(string) ([]tdx.Kline, error)) (FetchResult, error) {
	result := FetchResult{Known: true}
	if err := s.checkOpen(); err != nil {
		return result, err
	}
	store, _ := s.store.(storage.DayTailStore)
	rangeStore, _ := s.store.(storage.DayRangeStore)
	from := s.Start().Format(time.DateOnly)
	var previous *model.KlineDay
	var batch storage.DayRange
	var err error
	if !s.end.IsZero() {
		if rangeStore == nil {
			return result, fmt.Errorf("pull: 日线回补需要存储实现 storage.DayRangeStore")
		}
		batch.From, batch.Through = from, s.end.Format(time.DateOnly)
		batch.Previous, err = s.Bars().QueryDay(code, from, batch.Through)
	} else if store != nil {
		previous, err = store.LastDay(code)
		if previous != nil {
			from = max(from, previous.Time)
		}
	} else {
		if s.cfg.WriteMode == InsertOnly {
			return result, fmt.Errorf("pull: 日线增量 InsertOnly 需要存储实现 storage.DayTailStore")
		}
		var last string
		last, err = s.store.LastDayTime(code)
		if err == nil && last >= from {
			from = last
			batch.Previous, err = s.Bars().QueryDay(code, last, last)
		}
	}
	if err != nil {
		return result, err
	}
	bars, err := fetch(from)
	if err != nil {
		return result, err
	}
	existing := make(map[string]*model.KlineDay, len(batch.Previous))
	for _, k := range batch.Previous {
		existing[k.Time] = k
	}
	if previous != nil && previous.Time >= from {
		existing[previous.Time] = previous
	}
	// 排除 Until 返回的界外停止记录，仅覆盖实际返回的尾部。
	out := make([]*model.KlineDay, 0, len(bars))
	var writeFrom string
	for _, k := range bars {
		if batch.Through != "" {
			if err := model.ValidateSourceTime(k.Time, time.DateOnly); err != nil {
				return result, err
			}
			if k.Time < from || k.Time > batch.Through {
				continue
			}
		}
		result.Fetched++
		result.LatestTime = max(result.LatestTime, k.Time)
		if k.Time < from || (s.cfg.WriteMode == InsertOnly && existing[k.Time] != nil) {
			continue
		}
		if len(out) == 0 || k.Time < writeFrom {
			writeFrom = k.Time
		}
		out = append(out, &model.KlineDay{
			Time: k.Time, Open: k.Open, High: k.High, Low: k.Low, Close: k.Close,
			Volume: k.Volume, Amount: k.Amount,
		})
	}
	if err := s.checkOpen(); err != nil {
		return result, err
	}
	if len(out) == 0 {
		result.Retained = len(existing)
		return result, nil
	}
	if batch.Through != "" {
		batch.Rows = out
		err = rangeStore.ApplyDayRange(code, batch)
	} else if store != nil {
		if err := model.ValidateDays(writeFrom, out); err != nil {
			return result, err
		}
		err = store.ReplaceDayTail(code, writeFrom, previous, out)
	} else {
		err = s.Bars().SaveDay(code, writeFrom, out)
	}
	if err == nil {
		result.Saved = len(out)
		result.Retained = len(existing)
		for _, k := range out {
			if old := existing[k.Time]; old == nil {
				result.Inserted++
			} else if !reflect.DeepEqual(old, k) {
				result.Updated++
				result.Retained--
			}
		}
	}
	return result, err
}
