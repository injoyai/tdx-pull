package pull

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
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
	insertOnly  bool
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
		!rules.Trade.Fields.Price || !rules.Trade.Fields.Volume || rules.Trade.VolumeScale <= 0 ||
		!rules.DayFields.Volume || rules.Day.VolumeScale <= 0 {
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
	type batch struct{ local, native []*model.KlineMinute }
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
	// 显式回补要重新发现整日缺口，已有覆盖仍可用于复用已核验的分钟。
	daily := sync.OnceValues(func() (map[string]int64, error) {
		days, err := f.days(from)
		if err != nil {
			return nil, fmt.Errorf("获取兜底交易日: %w", err)
		}
		volumes := make(map[string]int64)
		for _, k := range days {
			day, err := time.ParseInLocation(time.DateOnly, k.Time, from.Location())
			if err != nil {
				return nil, err
			}
			if !day.Before(from) && day.Before(limit) && volumes[k.Time] <= 0 {
				volumes[k.Time] = k.Volume
			}
		}
		return volumes, nil
	})
	var failures []error
	historyCovered := coverage != nil && coverage.TradeFallback && coverage.IntradayVolumeChecked &&
		coverage.From <= fromValue && coverage.Through >= limit.Format(protocol.TimeLayout)
	if from.Before(limit) && (f.refreshDays || !historyCovered) {
		volumes, err := daily()
		if err != nil {
			failures = append(failures, err)
		}
		for date, v := range volumes {
			if v > 0 {
				get(date)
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
			if f.insertOnly {
				native, fillErr = missingMinutes(b.local, native, nil, true)
				if fillErr != nil {
					return fillErr
				}
			}
			var volume int64
			rows, volume, fillErr = f.mergeMinuteDay(day, date < limitDate, b.local, native, coverage, rules, daily)
			if fillErr == nil && volume > 0 {
				fillErr = work.supplement(rows, volume, f.insertOnly)
			}
			if fillErr != nil {
				return fillErr
			}
			// 当日还没有可复核的日线。保留了旧分钟时，留到下一交易日核对。
			if date == limitDate && fullNativeDay(native) && hasMinuteDay(rows, day, false) {
				fill.through = endValue
			}
			// 后续回调只处理已合并、已核验的有序副本。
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
		if f.insertOnly {
			// 分笔核验后的自定义步骤仍能调整价格，只允许改动本次新增的行。
			idx := 0
			for j, k := range work.rows {
				if idx < len(b.local) && k.Time == b.local[idx].Time {
					work.rows[j] = b.local[idx]
					idx++
				}
			}
			if idx != len(b.local) {
				return minuteFill{}, fmt.Errorf("pull: %s 补线结果缺少已有分钟", date)
			}
		}
		fill.rows = append(fill.rows, work.rows...)
	}
	sort.Slice(fill.rows, func(i, j int) bool { return fill.rows[i].Time < fill.rows[j].Time })
	if len(fill.rows) > 0 && len(failures) == 0 {
		yearEnd := fmt.Sprintf("%04d-01-01 00:00", from.Year()+1)
		joins := coverage != nil && coverage.TradeFallback && coverage.IntradayVolumeChecked &&
			coverage.From <= fill.through && coverage.Through >= fromValue
		// 旧覆盖不记录写入模式。即使本次用 Merge，未重扫的前段也可能保留了旧价。
		uncheckedPrefix := joins && coverage.From < fromValue && coverage.Through < yearEnd
		keepOld := f.insertOnly && (len(local) > 0 || joins)
		switch {
		case f.insertOnly && joins && coverage.Through >= yearEnd:
			// 不向前扩展已有年末覆盖，交给存储按实际写入保留仍有效的范围。
			fill.through = fromValue
		case fill.through == yearEnd && (keepOld || uncheckedPrefix):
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

func (w *minuteWork) supplement(rows map[string]*model.KlineMinute, volume int64, insertOnly bool) error {
	resp, err := w.load()
	if err != nil {
		return err
	}
	date := strings.ReplaceAll(w.date, "-", "")
	trades, err := resp.StandardDayTrades(date)
	if err != nil {
		return err
	}
	bars, err := trades.CheckedMinutes(date, volume, w.rules)
	if err != nil {
		return err
	}
	return mergeTradeMinutes(rows, syntheticMinutes(bars), insertOnly)
}

func (f *minuteFallback) mergeMinuteDay(day time.Time, historical bool, local, native []*model.KlineMinute, coverage *model.MinuteCoverage,
	rules protocol.InstrumentRules, daily func() (map[string]int64, error)) (map[string]*model.KlineMinute, int64, error) {
	date := day.Format(time.DateOnly)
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
	checked := minuteDayCovered(coverage, date)
	for _, k := range native {
		if !check(k, &newOffGrid) {
			continue
		}
		if old := rows[k.Time]; old == nil || old.Volume != k.Volume || old.Source != k.Source {
			checked = false
		}
		rows[k.Time] = k
	}
	if newOffGrid != "" {
		if oldOffGrid != "" {
			newOffGrid = min(oldOffGrid, newOffGrid)
		}
		return rows, 0, fmt.Errorf("分钟 %s 超出交易时段", newOffGrid)
	}
	if oldOffGrid != "" {
		// 只有无重复且整日成交量核对通过的完整原生响应才可替换旧异常日。
		original := make(map[string]*model.KlineMinute, len(native))
		for _, k := range native {
			original[k.Time] = k
		}
		if !historical || len(native) != len(fallbackMinutes) || len(original) != len(native) {
			return rows, 0, fmt.Errorf("分钟 %s 超出交易时段", oldOffGrid)
		}
		volumes, err := daily()
		volume := minuteDayVolume(original, day, false)
		if err != nil || volume <= 0 || volumes[date] <= 0 || !rules.MatchesDayVolume(volume, volumes[date]) {
			return rows, 0, errors.Join(err, fmt.Errorf("分钟 %s 超出交易时段，原生分钟与日线量无法核对，分钟 %d 股，日线 %d 股", oldOffGrid, volume, volumes[date]))
		}
		return original, 0, nil
	}
	if err := checkAuctionOverlap(local, native, nil); !f.insertOnly && err != nil {
		// 仅补线时，合成竞价可以与原样返回的原生首分钟共存。
		// 缺少整日核验标记时仍走下方的日线、分笔复核。
		auction := rows[date+" "+fallbackMinutes[0]]
		if !historical || auction == nil || auction.Source != model.MinuteSourceTrade ||
			oldFirst == nil || oldFirst.Source != "" || !reflect.DeepEqual(oldFirst, rows[oldFirst.Time]) {
			return rows, 0, err
		}
	}
	if !historical {
		return rows, 0, nil
	}
	// 两种写入模式都可能沿用旧分钟。未核验且本次未完整替换时，按合并后的整日量复核。
	mergedVolume := minuteDayVolume(rows, day, checked)
	if mergedVolume > 0 && (checked && !f.refreshDays || fullNativeDay(native)) {
		return rows, 0, nil
	}
	volumes, err := daily()
	if err != nil {
		return rows, 0, err
	}
	volume, ok := volumes[date]
	if mergedVolume > 0 && checked && !ok {
		// 本次日线响应遗漏该日时，仍沿用已核验的完整分钟。
		return rows, 0, nil
	}
	if mergedVolume > 0 && ok {
		if !rules.MatchesDayVolume(mergedVolume, volume) {
			// 显式回补发现日线量更正时，只能用重新核验的分笔替换合成行。
			if checked && !f.insertOnly && volume > 0 && minuteDayVolume(rows, day, false) == 0 {
				return rows, volume, nil
			}
			return rows, 0, fmt.Errorf("合并后成交量与日线不符，分钟 %d 股，日线 %d 股", mergedVolume, volume)
		}
		return rows, 0, nil
	}
	if ok && volume == 0 {
		for _, row := range rows {
			if row.Source == model.MinuteSourceTrade || row.Volume != 0 {
				ok = false
				break
			}
		}
		if ok {
			return rows, 0, nil
		}
	}
	if !ok || volume <= 0 {
		return rows, 0, errors.New("分钟缺少可用于复核的日线")
	}
	return rows, volume, nil
}

func minuteDay(t time.Time, loc *time.Location) time.Time {
	t = t.In(loc)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
}

func minuteDayCovered(coverage *model.MinuteCoverage, date string) bool {
	return coverage != nil && coverage.TradeFallback && coverage.IntradayVolumeChecked &&
		coverage.From <= date+" "+fallbackMinutes[0] && coverage.Through > date+" "+fallbackMinutes[len(fallbackMinutes)-1]
}

// fullNativeDay 只检查本次实际接受的原生分钟，避免重复时间凑齐行数。
func fullNativeDay(native []*model.KlineMinute) bool {
	return slices.EqualFunc(native, fallbackMinutes, func(k *model.KlineMinute, clock string) bool {
		return k.Time[11:] == clock && k.Source == ""
	})
}

// hasMinuteDay 要求钟面齐全且有有效盘中量。只有已核验的合成记录能直接复用。
func hasMinuteDay(rows map[string]*model.KlineMinute, day time.Time, allowTrade bool) bool {
	return minuteDayVolume(rows, day, allowTrade) > 0
}

func minuteDayVolume(rows map[string]*model.KlineMinute, day time.Time, allowTrade bool) int64 {
	var sum int64
	date := day.Format(time.DateOnly) + " "
	for _, clock := range fallbackMinutes {
		row := rows[date+clock]
		if row == nil || row.Volume < 0 || row.Volume > math.MaxInt64-sum || (!allowTrade && row.Source == model.MinuteSourceTrade) {
			return 0
		}
		sum += row.Volume
	}
	return sum
}

// 核对保留行与对应分笔分钟的总量。只插入时，已有合成行也参与核对。
func mergeTradeMinutes(rows map[string]*model.KlineMinute, trades []*model.KlineMinute, insertOnly bool) error {
	var nativeVolume, replacedVolume int64
	var pairErr error
	for j, k := range trades {
		old := rows[k.Time]
		if old == nil || (!insertOnly && old.Source == model.MinuteSourceTrade) {
			if pairErr == nil {
				pairErr = checkAuctionPeer(rows, trades, j, insertOnly)
			}
			continue
		}
		if old.Volume < 0 || old.Volume > math.MaxInt64-nativeVolume {
			return fmt.Errorf("原生分钟 %s 的成交量无效或汇总溢出", k.Time)
		}
		nativeVolume += old.Volume
		replacedVolume += k.Volume
	}
	if nativeVolume != replacedVolume {
		return fmt.Errorf("原生分钟与对应分笔分钟合计不一致，原生 %d 股，分笔 %d 股", nativeVolume, replacedVolume)
	}
	if pairErr != nil {
		return pairErr
	}
	for _, k := range trades {
		if old := rows[k.Time]; old == nil || (!insertOnly && old.Source == model.MinuteSourceTrade) {
			rows[k.Time] = k
		}
	}
	return nil
}

// CheckedMinutes 已按股、份或张汇总，量额直接入库。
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
