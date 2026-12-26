package pull

import (
	"fmt"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
)

func loadMinuteTrades[T tdx.CommonClient](s *Service, pool tdx.ClientPool[T], i protocol.Instrument, rules protocol.InstrumentRules, date string) (*tdx.TradeResp, error) {
	var resp *tdx.TradeResp
	err := doRequest(s.Context(), pool, func(c T) error {
		var err error
		loc := rules.MinuteLocation(protocol.Location())
		expected := date
		if date == time.Now().In(loc).Format("20060102") {
			expected = ""
			resp, err = c.GetTradeAll(i.QueryCode())
		} else {
			resp, err = c.GetHistoryTradeDay(date, i.QueryCode())
		}
		if err != nil {
			return err
		}
		if resp == nil || resp.Date != expected || (expected == "" && date != time.Now().In(loc).Format("20060102")) {
			return fmt.Errorf("分笔响应与请求交易日 %s 不符", date)
		}
		for j, tr := range resp.List {
			if tr.Date != expected {
				return fmt.Errorf("第 %d 条分笔与请求交易日 %s 不符", j+1, date)
			}
		}
		return nil
	})
	return resp, err
}

// 两种查询均取原生分钟，裁剪后再逐日执行中间件，避免触发区间外分笔请求。
func fetchMinuteRange[T tdx.CommonClient](s *Service, pool tdx.ClientPool[T], i protocol.Instrument, rules protocol.InstrumentRules, plan minutePlan, fallback *minuteFallback) ([]*model.KlineMinute, error) {
	query := i.QueryCode()
	from := s.start.Format(protocol.TimeLayout)
	before := s.end.AddDate(0, 0, 1).Format(protocol.TimeLayout)
	var bars []tdx.Kline
	err := doRequest(s.Context(), pool, func(c T) error {
		var resp *tdx.KlineResp
		var err error
		if rules.Kline(protocol.TypeKlineMinute, protocol.KlineRange).Supported {
			resp, err = c.GetKlineRange(query, s.start.Format("20060102"), s.cfg.EndAt)
		} else {
			// 同一源日期内可能跨午夜，必须读到更早日期才能结束。
			resp, err = c.GetKlineUntil(protocol.TypeKlineMinute, query, func(k tdx.Kline) bool { return k.Time < from })
		}
		if err != nil {
			return err
		}
		if resp == nil {
			return fmt.Errorf("pull: %s 分钟区间响应为空", query)
		}
		for _, k := range resp.List {
			if err := s.Context().Err(); err != nil {
				return err
			}
			if err := model.ValidateSourceTime(k.Time, protocol.TimeLayout); err != nil {
				return err
			}
			if k.Time >= from && k.Time < before {
				bars = append(bars, k)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return minuteRows(s, pool, i, rules, plan, bars, fallback)
}
