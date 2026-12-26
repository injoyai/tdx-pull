package pull

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
)

// 分笔补线与 Trades.Klines 使用同一份市场分钟表。
var fallbackMinutes = func() []string {
	minutes := protocol.DomesticSession.MinuteGrid()
	clocks := make([]string, len(minutes))
	for j, m := range minutes {
		clocks[j] = fmt.Sprintf("%02d:%02d", m/60, m%60)
	}
	return clocks
}()

// minuteFallback 为声明了分笔补线的品种提供按日查询和待拆分的原生首分钟。
type minuteFallback struct {
	refreshDays bool
	rules       *protocol.InstrumentRules
	steps       []MinuteStep
	days        func(from time.Time) ([]tdx.Kline, error)
	trades      func(day time.Time) (*tdx.TradeResp, error)
	first       map[string]tdx.Kline
}

type minuteFill struct {
	rows    []*model.KlineMinute
	through string
	extra   int
}

// fill 按交易日合并。整天没有原生分钟的日期由日线提供，盘中日只处理竞价。
func (f *minuteFallback) fill(code model.Code, fromValue, endValue string,
	local, native []*model.KlineMinute, coverage *model.MinuteCoverage) (minuteFill, error) {
	i, err := code.Instrument()
	if err != nil {
		return minuteFill{}, err
	}
	var rules protocol.InstrumentRules
	if f.rules != nil {
		rules = *f.rules
	} else {
		var ok bool
		rules, ok = i.Rules()
		if !ok {
			return minuteFill{}, fmt.Errorf("pull: %s 缺少品种规则", code.Key())
		}
	}
	route, _ := i.Exchange.Route()
	if !slices.Contains(f.steps, MinuteStep(TradeFallback)) || !rules.SupportsAuction(route.Session) ||
		!rules.Trade.Fields.Price || !rules.Trade.Fields.Volume || rules.Trade.VolumeScale <= 0 {
		return minuteFill{}, fmt.Errorf("pull: %s 的交易时段或量价规则不支持分笔补线", code.Key())
	}
	from, err := time.ParseInLocation(protocol.TimeLayout, fromValue, protocol.Location())
	if err != nil {
		return minuteFill{}, err
	}
	end, err := time.ParseInLocation(protocol.TimeLayout, endValue, protocol.Location())
	if err != nil {
		return minuteFill{}, err
	}
	limit := minuteDay(end, from.Location())
	limitDate := limit.Format(time.DateOnly)
	type batch struct {
		local, native []*model.KlineMinute
		hasDay        bool
	}
	batches := make(map[string]*batch)
	get := func(date string) *batch {
		if batches[date] == nil {
			batches[date] = &batch{}
		}
		return batches[date]
	}
	for _, k := range local {
		b := get(k.Time[:10])
		b.local = append(b.local, k)
	}
	for _, k := range native {
		b := get(k.Time[:10])
		b.native = append(b.native, k)
	}
	// 日线只提供历史日期。已有分钟仍可独立保存，只有同日存在日线才补缺。
	var failures []error
	var missingDays bool
	historyCovered := coverage != nil && coverage.TradeFallback &&
		coverage.From <= fromValue && coverage.Through >= limit.Format(protocol.TimeLayout)
	if from.Before(limit) && (f.refreshDays || !historyCovered) {
		days, err := f.days(from)
		if err != nil {
			failures = append(failures, fmt.Errorf("获取兜底交易日: %w", err))
		} else {
			missingDays = true
			for _, k := range days {
				day, err := time.ParseInLocation(time.DateOnly, k.Time, from.Location())
				if err != nil {
					return minuteFill{}, err
				}
				if !day.Before(from) && day.Before(limit) {
					get(k.Time).hasDay = true
					missingDays = false
				}
			}
		}
	}
	fill := minuteFill{through: endValue}
	if end.After(limit) {
		fill.through = limit.Format(protocol.TimeLayout)
	}
	for _, date := range slices.Sorted(maps.Keys(batches)) {
		b := batches[date]
		day, err := time.ParseInLocation(time.DateOnly, date, from.Location())
		if err != nil {
			return minuteFill{}, err
		}
		work := minuteWork{instrument: i, rules: rules, date: date, rows: b.native, load: func() (*tdx.TradeResp, error) { return f.trades(day) }}
		if first, ok := f.first[date]; ok {
			work.first = &first
		}
		var rows map[string]*model.KlineMinute
		var fillErr error
		err = work.run(f.steps, func() error {
			fill.extra += len(work.rows) - len(b.native)
			native := work.rows
			rows, fillErr = mergeMinuteDay(date, date < limitDate, b.hasDay, b.local, native)
			if fillErr == nil && b.hasDay && !hasMinuteDay(rows, day, minuteDayCovered(coverage, date)) {
				fillErr = work.supplement(rows)
			}
			if fillErr != nil {
				return fillErr
			}
			// 当日只有原生分钟齐全才推进覆盖，否则留到后续按历史日期补缺。
			if date == limitDate && fullNativeDay(native) {
				fill.through = endValue
			}
			// 后续回调只处理合并后的有序副本。
			work.rows = make([]*model.KlineMinute, 0, len(rows))
			for _, row := range rows {
				work.rows = append(work.rows, row)
			}
			sort.Slice(work.rows, func(i, j int) bool { return work.rows[i].Time < work.rows[j].Time })
			return nil
		})
		if err != nil {
			if fillErr == nil {
				return minuteFill{}, fmt.Errorf("pull: %s %s 分钟中间件: %w", code.Key(), date, err)
			}
			failures = append(failures, fmt.Errorf("pull: %s %s: %w", code.Key(), date, err))
			// 复核失败时保留完整旧快照，避免新原生行混入旧合成日。
			if len(b.local) > 0 {
				fill.rows = append(fill.rows, b.local...)
				continue
			}
			for _, row := range rows {
				fill.rows = append(fill.rows, row)
			}
			continue
		}
		fill.rows = append(fill.rows, work.rows...)
	}
	sort.Slice(fill.rows, func(i, j int) bool { return fill.rows[i].Time < fill.rows[j].Time })
	if len(fill.rows) > 0 && len(failures) == 0 {
		yearEnd := fmt.Sprintf("%04d-01-01 00:00", from.Year()+1)
		joins := coverage != nil && coverage.TradeFallback &&
			coverage.From <= fill.through && coverage.Through >= fromValue
		// 分段补到年末时，未重扫的前段仍可能保留旧价。
		uncheckedPrefix := joins && coverage.From < fromValue && coverage.Through < yearEnd
		switch {
		case missingDays:
			// 原生分钟只能证明已返回的交易日。区间内没有日线时，仍须复查整日缺口。
			fill.through = fromValue
		case fill.through == yearEnd && uncheckedPrefix:
			// 保留已核验交易日，右端点仅推进到末根分钟之后。
			last, err := time.Parse(protocol.TimeLayout, fill.rows[len(fill.rows)-1].Time)
			if err != nil {
				return minuteFill{}, err
			}
			fill.through = last.Add(time.Minute).Format(protocol.TimeLayout)
		}
	}
	return fill, errors.Join(failures...)
}

func (w *minuteWork) supplement(rows map[string]*model.KlineMinute) error {
	resp, err := w.load()
	if err != nil {
		return err
	}
	date := strings.ReplaceAll(w.date, "-", "")
	trades, err := resp.StandardDayTrades(date)
	if err != nil {
		return err
	}
	bars, err := trades.Klines(date)
	if err != nil {
		return err
	}
	// 正常响应没有盘中成交时，沿用首笔成交前的空分钟表示，只填缺失时间点。
	if len(bars) == 0 {
		for _, clock := range fallbackMinutes {
			at := w.date + " " + clock
			if rows[at] == nil {
				rows[at] = &model.KlineMinute{Time: at, Source: model.MinuteSourceTrade, Amount: new(float64)}
			}
		}
		return nil
	}
	return mergeTradeMinutes(rows, syntheticMinutes(bars))
}

func mergeMinuteDay(date string, historical, hasDay bool, local, native []*model.KlineMinute) (map[string]*model.KlineMinute, error) {
	rows := make(map[string]*model.KlineMinute, len(local)+len(native))
	var oldOffGrid, newOffGrid string
	check := func(k *model.KlineMinute, off *string) bool {
		if _, ok := slices.BinarySearch(fallbackMinutes, k.Time[11:]); ok {
			return true
		}
		if *off == "" || k.Time < *off {
			*off = k.Time
		}
		return false
	}
	for _, k := range local {
		if check(k, &oldOffGrid) {
			rows[k.Time] = k
		}
	}
	oldFirst := rows[date+" "+fallbackMinutes[1]]
	for _, k := range native {
		if !check(k, &newOffGrid) {
			continue
		}
		rows[k.Time] = k
	}
	if newOffGrid != "" {
		if oldOffGrid != "" {
			newOffGrid = min(oldOffGrid, newOffGrid)
		}
		return rows, fmt.Errorf("分钟 %s 超出交易时段", newOffGrid)
	}
	// 只有同日返回完整原生分钟时才替换旧的异常钟面。
	if oldOffGrid != "" && (!hasDay || !fullNativeDay(native)) {
		return rows, fmt.Errorf("分钟 %s 超出交易时段", oldOffGrid)
	}
	if err := checkAuctionOverlap(local, native, nil); err != nil {
		// 仅补线时，合成竞价可以与原样返回的原生首分钟共存。
		auction := rows[date+" "+fallbackMinutes[0]]
		if !historical || auction == nil || auction.Source != model.MinuteSourceTrade ||
			oldFirst == nil || oldFirst.Source != "" || !reflect.DeepEqual(oldFirst, rows[oldFirst.Time]) {
			return rows, err
		}
	}
	return rows, nil
}

func minuteDay(t time.Time, loc *time.Location) time.Time {
	t = t.In(loc)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
}

func minuteDayCovered(coverage *model.MinuteCoverage, date string) bool {
	return coverage != nil && coverage.TradeFallback &&
		coverage.From <= date+" "+fallbackMinutes[0] && coverage.Through > date+" "+fallbackMinutes[len(fallbackMinutes)-1]
}

// fullNativeDay 只检查本次实际接受的原生分钟，避免重复时间凑齐行数。
func fullNativeDay(native []*model.KlineMinute) bool {
	return slices.EqualFunc(native, fallbackMinutes, func(k *model.KlineMinute, clock string) bool {
		return k.Time[11:] == clock && k.Source == ""
	})
}

// 钟面齐全即可复用。未覆盖的合成分钟仍需重新获取。
func hasMinuteDay(rows map[string]*model.KlineMinute, day time.Time, allowTrade bool) bool {
	date := day.Format(time.DateOnly) + " "
	for _, clock := range fallbackMinutes {
		row := rows[date+clock]
		if row == nil || !allowTrade && row.Source == model.MinuteSourceTrade {
			return false
		}
	}
	return true
}

// 原生分钟优先。先核对竞价与首分钟能否成对合并，避免部分写入。
func mergeTradeMinutes(rows map[string]*model.KlineMinute, trades []*model.KlineMinute) error {
	for j, k := range trades {
		if old := rows[k.Time]; old == nil || old.Source == model.MinuteSourceTrade {
			if err := checkAuctionPeer(rows, trades, j); err != nil {
				return err
			}
		}
	}
	for _, k := range trades {
		if old := rows[k.Time]; old == nil || old.Source == model.MinuteSourceTrade {
			rows[k.Time] = k
		}
	}
	return nil
}

// Trades.Klines 已按股、份或张汇总，量额直接入库。
func syntheticMinutes(ks protocol.Klines) []*model.KlineMinute {
	out := make([]*model.KlineMinute, 0, len(ks))
	for _, k := range ks {
		amount := k.Amount
		out = append(out, &model.KlineMinute{
			Time: k.Time.Format(protocol.TimeLayout), Open: k.Open, High: k.High,
			Low: k.Low, Close: k.Close, Volume: k.Volume,
			Amount: &amount, Source: model.MinuteSourceTrade,
		})
	}
	return out
}
