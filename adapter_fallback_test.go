package pull

import (
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
)

func tradesToMinutes(day time.Time, trades protocol.Trades) ([]*model.KlineMinute, error) {
	ks, err := trades.Klines(day.Format("20060102"))
	if err != nil {
		return nil, err
	}
	return syntheticMinutes(ks), nil
}

func fallbackTrades() protocol.Trades {
	return protocol.Trades{
		{Time: "09:30", Price: 12, Volume: 200, Amount: 2400},
		{Time: "09:25", Price: 10, Volume: 100, Amount: 1000},
		{Time: "09:30", Price: 11, Volume: 300, Amount: 3300},
		{Time: "13:00", Price: 13, Volume: 400, Amount: 5200},
	}
}

func TestStandardDayTradesRejectsMixedDates(t *testing.T) {
	const date = "20250106"
	resp := &tdx.TradeResp{Date: date, Count: 2, List: []tdx.Trade{
		{Date: date, Standard: &protocol.Trade{Time: "09:30"}},
		{Date: date, Standard: &protocol.Trade{Time: "09:31"}},
	}}
	if rows, err := resp.StandardDayTrades(date); err != nil || len(rows) != 2 || rows[1] != resp.List[1].Standard {
		t.Fatal(rows, err)
	}
	if _, err := resp.StandardDayTrades("20250107"); err == nil {
		t.Fatal("accepted wrong response date")
	}
	for _, wrong := range []string{"", "20250105"} {
		resp.List[1].Date = wrong
		if _, err := resp.StandardDayTrades(date); err == nil {
			t.Fatal("accepted missing or mixed date")
		}
	}
}

func TestMinuteFallbackPreservesOddLots(t *testing.T) {
	day := time.Date(2025, 1, 6, 0, 0, 0, 0, protocol.Location())
	// 竞价只有 10 股，即使分钟倍率为 100 也要保留。
	trades := fallbackTrades()
	for _, tr := range trades {
		tr.Volume /= 10
		tr.Amount /= 10
	}
	rows, err := tradesToMinutes(day, trades)
	if err != nil || len(rows) != 241 {
		t.Fatal(len(rows), err)
	}
	var volume int64
	var amount float64
	for _, row := range rows {
		if row.Amount == nil {
			t.Fatal("缺少合成分钟成交额", row.Time)
		}
		volume += row.Volume
		amount += *row.Amount
	}
	if volume != 100 || amount != 1190 || rows[1].Volume != 50 || *rows[1].Amount != 570 {
		t.Fatalf("合成总量=%d 总额=%v，首分钟量=%d 额=%v", volume, amount, rows[1].Volume, *rows[1].Amount)
	}
}

func TestTradesToMinutesTimeAndValues(t *testing.T) {
	loc := time.FixedZone("test-CN", 8*3600)
	day := time.Date(2025, 1, 6, 0, 0, 0, 0, loc)
	trades := fallbackTrades()
	trades = append(trades, &protocol.Trade{Time: "15:18", Price: 13, Volume: 200, Amount: 2600})
	before := *trades[0]
	rows, err := tradesToMinutes(day, trades)
	if err != nil || len(rows) != 241 {
		t.Fatal(len(rows), err)
	}
	if *trades[0] != before {
		t.Fatal("修改了原分笔")
	}
	at := func(h, m int) *model.KlineMinute {
		stamp := time.Date(2025, 1, 6, h, m, 0, 0, loc).Format("2006-01-02 15:04")
		for _, k := range rows {
			if k.Time == stamp {
				return k
			}
		}
		t.Fatalf("缺少 %02d:%02d 或发生时区偏移", h, m)
		return nil
	}
	if k := at(9, 30); k.Open != 10 || k.Close != 10 || k.Volume != 100 {
		t.Fatal(k)
	}
	if k := at(9, 31); k.Open != 12 || k.High != 12 || k.Low != 11 || k.Close != 11 || k.Volume != 500 || (k.Amount == nil || *k.Amount != 5700) {
		t.Fatal(k)
	}
	if k := at(9, 32); k.Close != 11 || k.Volume != 0 || (k.Amount == nil || *k.Amount != 0) {
		t.Fatal("空分钟未沿用既有填充规则", k)
	}
	if k := at(13, 1); k.Close != 13 || k.Volume != 400 {
		t.Fatal(k)
	}
	var volume int64
	var amount float64
	for _, k := range rows {
		if k.Source != model.MinuteSourceTrade {
			t.Fatal("缺少来源", k)
		}
		volume += k.Volume
		if k.Amount == nil {
			t.Fatal("synthetic amount missing")
		}
		amount += *k.Amount
	}
	if volume != 1000 || amount != 11900 {
		t.Fatal(volume, amount)
	}
	for _, bad := range []protocol.Trades{
		{nil},
		{{Time: "2025-01-05 10:00", Price: 1, Volume: 10}},
		{{Time: "10:60", Price: 1, Volume: 10}},
	} {
		if _, err := tradesToMinutes(day, bad); err == nil {
			t.Fatal("无效分笔时间未报错")
		}
	}
}

func TestFallbackRangeUsesDatesOnly(t *testing.T) {
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	s := minuteTestService(t, Config{StartAt: "20250106", EndAt: "20250108", Minute: true, Codes: []string{code.Key()}})
	days := []tdx.Kline{{Time: "2025-01-06"}, {Time: "2025-01-06"}, {Time: "2025-01-08", Volume: 1200}}
	var calls []string
	f := &minuteFallback{steps: []MinuteStep{TradeFallback},
		days: func(time.Time) ([]tdx.Kline, error) { return days, nil },
		trades: testDayTrades(func(day time.Time) (protocol.Trades, error) {
			calls = append(calls, day.Format(time.DateOnly))
			return fallbackTrades(), nil
		})}
	native := &model.KlineMinute{Time: "2025-01-07 13:01", Volume: 800}
	for range 2 {
		err := pullMinutes(s, code, s.Start().AddDate(1, 0, 0), func(string) ([]*model.KlineMinute, error) { return []*model.KlineMinute{native}, nil }, f)
		if err != nil || !reflect.DeepEqual(calls, []string{"2025-01-06", "2025-01-08"}) {
			t.Fatal(calls, err)
		}
		rows, err := s.Bars().QueryMinute(code, "", "")
		if err != nil || len(rows) != 483 || !reflect.DeepEqual(rows[241], native) || rows[121].Volume != 400 || rows[363].Volume != 400 {
			t.Fatal("只按日期补缺，保留没有对应日线的原生分钟", len(rows), err)
		}
		days[0].Volume = 900
	}
}

func TestAuctionPairAmountPrecision(t *testing.T) {
	for _, tc := range []struct {
		price  float64
		shares int64
	}{{10.12, 100}, {10.01, 2000100}} {
		amount := tc.price * float64(tc.shares)
		wire := float64(float32(amount))
		peer := &model.KlineMinute{Time: "2025-01-06 09:31", Volume: tc.shares, Amount: &wire}
		incoming := []*model.KlineMinute{
			{Time: "2025-01-06 09:30", Source: model.MinuteSourceTrade},
			{Time: peer.Time, Volume: tc.shares, Amount: &amount, Source: model.MinuteSourceTrade},
		}
		old := map[string]*model.KlineMinute{peer.Time: peer}
		if err := mergeTradeMinutes(old, incoming); err != nil {
			t.Errorf("原生 %.17g 分笔 %.17g: %v", wire, amount, err)
		}
		peer.Source = model.MinuteSourceTrade
		if sameAuctionAmount(peer, incoming[1], incoming[0].Amount) {
			t.Error("同来源金额差异被舍入")
		}
		peer.Source = ""
		wire = float64(math.Nextafter32(float32(wire), math.MaxFloat32))
		if sameAuctionAmount(peer, incoming[1], incoming[0].Amount) {
			t.Error("不同原生精度值被视为相同")
		}
	}
}

func TestAuctionPairSplitAmountPrecision(t *testing.T) {
	i, err := protocol.ParseInstrument("sz.000001")
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2025, 1, 6, 0, 0, 0, 0, protocol.Location())
	trades := protocol.Trades{
		{Time: "09:25", Price: 10, Volume: 1700000, Amount: 17000000},
		{Time: "09:30", Price: 10.01, Volume: 100100, Amount: 1002001},
	}
	resp, err := testDayTrades(func(time.Time) (protocol.Trades, error) { return trades, nil })(day)
	if err != nil {
		t.Fatal(err)
	}
	wire := float64(float32(trades[0].Amount + trades[1].Amount))
	first := tdx.Kline{Time: "2025-01-06 09:31", Open: 10, High: 10.01, Low: 10, Close: 10.01, Volume: 1800100, Amount: &wire}
	auction, rest, err := tdx.SplitAuction(i, first, resp.List)
	if err != nil {
		t.Fatal(err)
	}
	bars, err := tradesToMinutes(day, trades)
	if err != nil {
		t.Fatal(err)
	}
	if wire != 18002000 || *rest.Amount != 1002000 || *bars[1].Amount != 1002001 {
		t.Fatal("样本未触发拆分前的金额舍入")
	}
	old := minuteRow(rest)
	rows := map[string]*model.KlineMinute{old.Time: old}
	if err := mergeTradeMinutes(rows, bars); err != nil || len(rows) != 241 || rows[old.Time] != old {
		t.Errorf("补线后行数=%d，err=%v", len(rows), err)
	}
	// 移到下一个可表示的原生总额，仍应拒绝补入。
	old.Amount = testAmount(float64(math.Nextafter32(float32(wire), math.MaxFloat32)) - *auction.Amount)
	rows = map[string]*model.KlineMinute{old.Time: old}
	if err := mergeTradeMinutes(rows, bars); err == nil || len(rows) != 1 {
		t.Error("未拦截不同的原生总额")
	}
}

func TestMinuteFallbackDoesNotCountAfterCloseSharesAsIntraday(t *testing.T) {
	s := minuteTestService(t, Config{StartAt: "20251209", Codes: []string{"sh.600519"}})
	code := model.Code{Market: protocol.MarketSH, Code: "sh600519"}
	day := s.Start()
	fallback := &minuteFallback{
		steps: []MinuteStep{TradeFallback},
		days: func(time.Time) ([]tdx.Kline, error) {
			return []tdx.Kline{{Time: day.Format(time.DateOnly), Volume: 1000}}, nil
		},
		trades: testDayTrades(func(d time.Time) (protocol.Trades, error) {
			return protocol.Trades{
				{Time: "10:00", Price: 10, Volume: 800, Amount: 8000},
				{Time: "15:18", Price: 10, Volume: 200, Amount: 2000},
			}, nil
		}),
	}
	now := time.Date(2026, 1, 6, 16, 0, 0, 0, protocol.Location())
	if err := pullMinutes(s, code, now, func(string) ([]*model.KlineMinute, error) { return nil, nil }, fallback); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Bars().QueryMinute(code, "", "")
	if err != nil || len(rows) != 241 {
		t.Fatal(len(rows), err)
	}
	var total int64
	for _, row := range rows {
		total += row.Volume
	}
	if total != 800 || rows[240].Volume != 0 {
		t.Fatal("合成只使用盘中分笔", total)
	}
	coverage, err := s.Bars().QueryMinuteCoverage(code, 2025)
	if err != nil || !minuteDayCovered(coverage, day.Format(time.DateOnly)) {
		t.Fatal("只能记录日期覆盖", coverage, err)
	}
}

func TestMinuteFallbackRepeatsAuctionBackfill(t *testing.T) {
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	amount := 5700.0
	c := &rangeClient{minuteMiddlewareClient: &minuteMiddlewareClient{requests: map[string]int{}}, rows: []tdx.Kline{
		{Time: "2025-01-06 09:31", Open: 12, High: 12, Low: 11, Close: 11, Volume: 500, Amount: &amount},
	}}
	cfg := Config{MinuteSteps: map[protocol.MarketID][]MinuteStep{code.Market: {TradeFallback}}, StartAt: "20250106", EndAt: "20250106", Codes: []string{code.Key()}, Pool: fixedPool[tdx.StClient]{c}}
	s := minuteTestService(t, cfg)
	recheck := func() error {
		clear(c.requests)
		return s.UpdateWithOptions(t.Context(), UpdateOptions{AllowEarly: true, Recheck: true})
	}
	if err := recheck(); err != nil {
		t.Fatal(err)
	}
	before, err := s.Bars().QueryMinute(code, "", "")
	if err != nil || len(before) != 241 || before[0].Source != model.MinuteSourceTrade || before[0].Volume != 100 ||
		before[1].Source != "" || before[1].Volume != 500 {
		t.Fatal("未按原生首分钟和合成竞价补齐", len(before), err)
	}
	checkRows := func() {
		t.Helper()
		if after, err := s.Bars().QueryMinute(code, "", ""); err != nil || !reflect.DeepEqual(after, before) {
			t.Fatal("重复回补改变了原有分钟", len(after), err)
		}
	}
	if err := recheck(); err != nil || len(c.requests) != 0 || len(c.calls) != 2 {
		t.Fatal("相同的已核验分钟应直接复用", err, c.requests, c.calls)
	}
	checkRows()
	amount += 1000
	if err := recheck(); err == nil || !strings.Contains(err.Error(), "集合竞价") {
		t.Fatal("首分钟金额变化应报告冲突", err)
	}
	checkRows()
	amount -= 1000

	// 同年其他交易日失败时，已写入的合成日可能没有覆盖标记。
	s = minuteTestService(t, cfg)
	if err := s.Bars().SaveMinute(code, 2025, before[0].Time, before); err != nil {
		t.Fatal(err)
	}
	c.fail = errors.New("分笔不可用")
	if err := recheck(); !errors.Is(err, c.fail) {
		t.Fatal("缺少核验标记时必须重新请求分笔", err)
	}
	checkRows()
	if mark, err := s.Bars().QueryMinuteCoverage(code, 2025); err != nil || mark != nil {
		t.Fatal("核验失败仍推进了覆盖", mark, err)
	}
	c.fail = nil
	if err := recheck(); err != nil || c.requests["20250106"] != 1 {
		t.Fatal("分笔恢复后应重新补齐该日", err, c.requests)
	}
	checkRows()
}

func TestMinuteFallbackReusesCoveredDates(t *testing.T) {
	for _, tc := range []struct {
		name      string
		coverage  *model.MinuteCoverage
		wantCalls int
	}{
		{"missing", nil, 1},
		{"native", &model.MinuteCoverage{From: "2025-12-09 00:00"}, 1},
		{"later", &model.MinuteCoverage{From: "2025-12-10 00:00", Through: "2026-01-01 00:00", TradeFallback: true}, 1},
		{"excludes close", &model.MinuteCoverage{From: "2025-12-09 00:00", Through: "2025-12-09 15:00", TradeFallback: true}, 1},
		{"covered", &model.MinuteCoverage{From: "2025-12-09 00:00", Through: "2026-01-01 00:00", TradeFallback: true}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, code := coverageTestService(t, "20251209")
			day := s.Start()
			rows := coverageTestMinutes(t, day)
			rows[240].Volume = 200
			if err := s.store.SaveMinute(code, 2025, rows[0].Time, rows, tc.coverage); err != nil {
				t.Fatal(err)
			}
			calls := 0
			f := &minuteFallback{steps: []MinuteStep{TradeFallback},
				days: func(time.Time) ([]tdx.Kline, error) {
					return []tdx.Kline{{Time: day.Format(time.DateOnly), Volume: 1200}}, nil
				},
				trades: testDayTrades(func(time.Time) (protocol.Trades, error) { calls++; return fallbackTrades(), nil })}
			for range 2 {
				if err := pullMinutes(s, code, day.AddDate(1, 0, 0), func(string) ([]*model.KlineMinute, error) { return nil, nil }, f); err != nil {
					t.Fatal(err)
				}
			}
			got, err := s.Bars().QueryMinute(code, "", "")
			var wantVolume int64
			if tc.wantCalls == 0 {
				wantVolume = rows[240].Volume
			}
			if err != nil || calls != tc.wantCalls || len(got) != 241 || got[240].Volume != wantVolume {
				t.Fatal(calls, len(got), err)
			}
			if done, err := s.Bars().MinuteYearComplete(code, 2025, "2025-12-09 00:00"); err != nil || !done {
				t.Fatal(done, err)
			}
		})
	}
}

func TestMinuteFallbackResumesWithNativePriority(t *testing.T) {
	s := minuteTestService(t, Config{StartAt: "20260105", Codes: []string{"sh.600519"}})
	code := model.Code{Market: protocol.MarketSH, Code: "sh600519"}
	day := s.Start()
	bars, err := tradesToMinutes(day, fallbackTrades())
	if err != nil {
		t.Fatal(err)
	}
	cutoff := day.Add(11 * time.Hour)
	var prefix []*model.KlineMinute
	for _, bar := range bars {
		if bar.Time > cutoff.Format(protocol.TimeLayout) {
			break
		}
		native := *bar
		native.Source = ""
		prefix = append(prefix, &native)
	}
	prefix[1].Volume = 900
	fallback := &minuteFallback{
		steps: []MinuteStep{TradeFallback},
		days: func(time.Time) ([]tdx.Kline, error) {
			return []tdx.Kline{{Time: day.Format(time.DateOnly), Volume: 1000}}, nil
		},
		trades: testDayTrades(func(d time.Time) (protocol.Trades, error) { return fallbackTrades(), nil }),
	}
	if err := pullMinutes(s, code, cutoff, func(string) ([]*model.KlineMinute, error) {
		return prefix, nil
	}, fallback); err != nil {
		t.Fatal(err)
	}
	before, err := s.Bars().QueryMinuteCoverage(code, 2026)
	if err != nil || before != nil {
		t.Fatal(before, err)
	}
	now := day.AddDate(0, 0, 1).Add(16 * time.Hour)
	fetch := func(string) ([]*model.KlineMinute, error) { return nil, nil }
	if err := pullMinutes(s, code, now, fetch, fallback); err != nil {
		t.Fatal(err)
	}
	stored, err := s.Bars().QueryMinute(code, "", "")
	if err != nil || len(stored) != 241 || stored[1].Volume != 900 || stored[1].Source != "" || stored[121].Volume != 400 || stored[121].Source != model.MinuteSourceTrade {
		t.Fatal("保留原生量，仅补缺少的分钟", len(stored), err)
	}
	after, err := s.Bars().QueryMinuteCoverage(code, 2026)
	if err != nil || !minuteDayCovered(after, day.Format(time.DateOnly)) {
		t.Fatal(after, err)
	}
}

func TestMinuteFallbackCompletesPartialNativeBoundary(t *testing.T) {
	s := minuteTestService(t, Config{StartAt: "20260105", Codes: []string{"sh.600519"}})
	code := model.Code{Market: protocol.MarketSH, Code: "sh600519"}
	day := s.Start()
	native := &model.KlineMinute{Time: "2026-01-05 13:01", Close: 13, Volume: 400}
	fetch := func(string) ([]*model.KlineMinute, error) { return []*model.KlineMinute{native}, nil }
	haveDaily := false
	var calls int
	fallback := &minuteFallback{
		steps: []MinuteStep{TradeFallback},
		days: func(time.Time) ([]tdx.Kline, error) {
			if !haveDaily {
				return nil, nil
			}
			return []tdx.Kline{{Time: day.Format(time.DateOnly), Volume: 1000}}, nil
		},
		trades: testDayTrades(func(date time.Time) (protocol.Trades, error) {
			calls++
			return fallbackTrades(), nil
		}),
	}
	now := day.AddDate(0, 0, 2)
	if err := pullMinutes(s, code, now, fetch, fallback); err != nil {
		t.Fatal("缺少边界日日线时不能标记完成", err)
	}
	if coverage, err := s.Bars().QueryMinuteCoverage(code, 2026); err != nil || coverage != nil {
		t.Fatal(coverage, err)
	}
	if rows, err := s.Bars().QueryMinute(code, "", ""); err != nil || len(rows) != 1 || rows[0].Time != native.Time || calls != 0 {
		t.Fatal("缺少日线时只保留原生数据", rows, calls, err)
	}
	haveDaily = true
	if err := pullMinutes(s, code, now, fetch, fallback); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Bars().QueryMinute(code, "", "")
	if err != nil || len(rows) != 241 || rows[0].Time != "2026-01-05 09:30" || rows[240].Time != "2026-01-05 15:00" ||
		rows[121].Time != native.Time || rows[121].Source != "" || rows[121].Volume != 400 || calls != 1 {
		t.Fatal("边界日应补齐、保留原生并只查一次分笔", len(rows), calls, err)
	}
	coverage, err := s.Bars().QueryMinuteCoverage(code, 2026)
	if err != nil || !minuteDayCovered(coverage, day.Format(time.DateOnly)) {
		t.Fatal("补齐后没有认证边界日", coverage, err)
	}
}

func TestMinuteFallbackPrefersNativeCorrection(t *testing.T) {
	s := minuteTestService(t, Config{StartAt: "20260105", Codes: []string{"sh.600519"}})
	code := model.Code{Market: protocol.MarketSH, Code: "sh600519"}
	day := s.Start()
	var calls int
	fallback := &minuteFallback{
		steps: []MinuteStep{TradeFallback},
		days: func(time.Time) ([]tdx.Kline, error) {
			return []tdx.Kline{{Time: day.Format(time.DateOnly), Volume: 1000}}, nil
		},
		trades: testDayTrades(func(date time.Time) (protocol.Trades, error) {
			calls++
			return fallbackTrades(), nil
		}),
	}
	if err := pullMinutes(s, code, day.AddDate(0, 0, 1), func(string) ([]*model.KlineMinute, error) { return nil, nil }, fallback); err != nil {
		t.Fatal(err)
	}
	before, err := s.Bars().QueryMinuteCoverage(code, 2026)
	if err != nil || !minuteDayCovered(before, day.Format(time.DateOnly)) {
		t.Fatal(before, err)
	}
	native := &model.KlineMinute{Time: "2026-01-05 13:01", Close: 13, Volume: 900}
	fetch := func(string) ([]*model.KlineMinute, error) { return []*model.KlineMinute{native}, nil }
	now := day.AddDate(0, 0, 2)
	if err := pullMinutes(s, code, now, fetch, fallback); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Bars().QueryMinute(code, "", "")
	if err != nil || len(rows) != 241 || !reflect.DeepEqual(rows[121], native) || calls != 1 {
		t.Fatal("采用原生更正，不重拉已补齐的分笔", len(rows), calls, err)
	}
	after, err := s.Bars().QueryMinuteCoverage(code, 2026)
	if err != nil || !minuteDayCovered(after, day.Format(time.DateOnly)) || after.Through <= before.Through {
		t.Fatal(after, err)
	}
}

func TestMinuteFallbackRecoveryAndCoverage(t *testing.T) {
	s := minuteTestService(t, Config{StartAt: "20250106", Codes: []string{"sz.000001"}})
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	day := s.Start()
	day2 := day.AddDate(0, 0, 1)
	zeroDate := day.AddDate(0, 0, 2).Format(time.DateOnly)
	zero := &model.KlineMinute{Time: zeroDate + " 09:31", Close: 99}
	now := time.Date(2026, 1, 6, 16, 0, 0, 0, protocol.Location())
	current := &model.KlineMinute{Time: minuteDay(now, protocol.Location()).Add(9*time.Hour + 31*time.Minute).Format("2006-01-02 15:04"), Close: 20}
	// 旧标记和本地原生记录必须保留，但不能因此跳过分笔兜底。
	nativeOld := &model.KlineMinute{Time: day.Add(9*time.Hour + 31*time.Minute).Format("2006-01-02 15:04"), Close: 99, Volume: 500, Amount: testAmount(5700)}
	if err := s.Bars().SaveMinuteComplete(code, 2025, day.Format("2006-01-02 15:04"), []*model.KlineMinute{nativeOld}); err != nil {
		t.Fatal(err)
	}
	calls := map[string]int{}
	fail := true
	want := errors.New("trade page failed")
	fallback := &minuteFallback{
		steps: []MinuteStep{TradeFallback},
		days: func(time.Time) ([]tdx.Kline, error) {
			return []tdx.Kline{
				{Time: day.Format(time.DateOnly), Volume: 1000}, {Time: day2.Format(time.DateOnly), Volume: 1000},
				{Time: zeroDate, Volume: 0},                                    // 日线有日期就补线
				{Time: now.AddDate(0, 0, -1).Format(time.DateOnly), Volume: 0}, // 当年已有历史日线
				{Time: now.Format(time.DateOnly), Volume: 1000},                // 原生范围不请求
			}, nil
		},
		trades: testDayTrades(func(d time.Time) (protocol.Trades, error) {
			calls[d.Format("2006-01-02 15:04")]++
			if d.Format(time.DateOnly) == zeroDate || d.Equal(minuteDay(now, now.Location()).AddDate(0, 0, -1)) {
				return nil, nil
			}
			if fail && d.Equal(day2) {
				return nil, want
			}
			return fallbackTrades(), nil
		}),
	}
	fetch := func(string) ([]*model.KlineMinute, error) { return []*model.KlineMinute{zero, current}, nil }
	if err := pullMinutes(s, code, now, fetch, fallback); !errors.Is(err, want) {
		t.Fatal(err)
	}
	rows, err := s.Bars().QueryMinute(code, "", "")
	if err != nil || len(rows) != 3*241+1 {
		t.Fatal("失败丢失了可用数据", len(rows), err)
	}
	for _, k := range rows {
		if k.Time == nativeOld.Time && (k.Close != 99 || k.Source != "") {
			t.Fatal("合成覆盖原生", k)
		}
	}
	c, err := s.Bars().QueryMinuteCoverage(code, 2025)
	if err != nil || c == nil || c.TradeFallback {
		t.Fatal("失败标记完成", c, err)
	}
	if c, err := s.Bars().QueryMinuteCoverage(code, 2026); err != nil || c == nil || !c.TradeFallback {
		t.Fatal("其他年份被失败日期连带影响", c, err)
	}
	fail = false
	if err := pullMinutes(s, code, now, fetch, fallback); err != nil {
		t.Fatal(err)
	}
	if calls[day.Format("2006-01-02 15:04")] != 2 || calls[day2.Format("2006-01-02 15:04")] != 2 || calls[zeroDate+" 00:00"] != 2 || len(calls) != 4 {
		t.Fatal("失败年份内的合成日期应复查，包括零成交日", calls)
	}
	rows, err = s.Bars().QueryMinute(code, "", "")
	if err != nil || len(rows) != 4*241+1 {
		t.Fatal(len(rows), err)
	}
	c, err = s.Bars().QueryMinuteCoverage(code, 2025)
	end := time.Date(2026, 1, 1, 0, 0, 0, 0, protocol.Location()).Format("2006-01-02 15:04")
	if err != nil || c == nil || !c.TradeFallback || c.From != day.Format("2006-01-02 15:04") || c.Through != end {
		t.Fatal(c, err)
	}
	if err := pullMinutes(s, code, now, func(from string) ([]*model.KlineMinute, error) {
		if from != minuteDay(now, now.Location()).Format(protocol.TimeLayout) {
			t.Fatal("已完成历史仍重扫", from)
		}
		return []*model.KlineMinute{current}, nil
	}, fallback); err != nil {
		t.Fatal(err)
	}
	if calls[day.Format("2006-01-02 15:04")] != 2 || calls[day2.Format("2006-01-02 15:04")] != 2 {
		t.Fatal(calls)
	}
}

func TestMinuteFallbackEmptyAndNativeFailure(t *testing.T) {
	s := minuteTestService(t, Config{StartAt: "20260105", Codes: []string{"sz.000001"}})
	c := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	now := s.Start().AddDate(0, 0, 2).Add(16 * time.Hour)
	calls := 0
	fallback := &minuteFallback{
		steps: []MinuteStep{TradeFallback},
		days: func(time.Time) ([]tdx.Kline, error) {
			calls++
			return []tdx.Kline{{Time: s.Start().Format(time.DateOnly), Volume: 1000}}, nil
		},
		trades: testDayTrades(func(time.Time) (protocol.Trades, error) { return nil, nil }),
	}
	network := errors.New("native network failed")
	if err := pullMinutes(s, c, now, func(string) ([]*model.KlineMinute, error) { return nil, network }, fallback); !errors.Is(err, network) || calls != 0 {
		t.Fatal("网络失败进入兜底", err, calls)
	}
	native := &model.KlineMinute{Time: minuteDay(now, protocol.Location()).Add(10 * time.Hour).Format("2006-01-02 15:04"), Close: 10}
	if err := pullMinutes(s, c, now, func(string) ([]*model.KlineMinute, error) { return []*model.KlineMinute{native}, nil }, fallback); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Bars().QueryMinute(c, "", "")
	if err != nil || len(rows) != 242 || !reflect.DeepEqual(rows[241], native) {
		t.Fatal(len(rows), err)
	}
	for j, clock := range fallbackMinutes {
		want := model.KlineMinute{Time: "2026-01-05 " + clock, Source: model.MinuteSourceTrade, Amount: new(float64)}
		if !reflect.DeepEqual(*rows[j], want) {
			t.Fatal(rows[j])
		}
	}
	if coverage, err := s.Bars().QueryMinuteCoverage(c, 2026); err != nil || !minuteDayCovered(coverage, "2026-01-05") {
		t.Fatal(coverage, err)
	}
	// 新原生数据可以替换已有合成值。
	native.Source = model.MinuteSourceTrade
	if err := s.Bars().SaveMinute(c, 2026, native.Time, []*model.KlineMinute{native}); err != nil {
		t.Fatal(err)
	}
	replacement := &model.KlineMinute{Time: native.Time, Close: 88}
	from := minuteDay(now, protocol.Location())
	fill, err := fallback.fill(c, from.Format(protocol.TimeLayout), now.Format(protocol.TimeLayout), []*model.KlineMinute{native}, []*model.KlineMinute{replacement}, nil)
	rows = fill.rows
	if err != nil || len(rows) != 1 || rows[0].Close != 88 || rows[0].Source != "" {
		t.Fatal("原生未替换合成", rows, err)
	}
}

func TestMinuteFallbackYearRollover(t *testing.T) {
	s := minuteTestService(t, Config{StartAt: "20251230", Codes: []string{"sz.000001"}})
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	day := s.Start()
	now := day.AddDate(0, 0, 4).Add(16 * time.Hour)
	ks, err := tradesToMinutes(day, fallbackTrades())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Bars().SaveMinuteFallbackComplete(code, 2025, day.Format("2006-01-02 15:04"), day.Add(16*time.Hour).Format("2006-01-02 15:04"), ks); err != nil {
		t.Fatal(err)
	}
	calls := 0
	fallback := &minuteFallback{
		steps: []MinuteStep{TradeFallback},
		days: func(time.Time) ([]tdx.Kline, error) {
			return []tdx.Kline{{Time: day.Format(time.DateOnly), Volume: 1000}, {Time: day.AddDate(0, 0, 1).Format(time.DateOnly), Volume: 1000}}, nil
		},
		trades: testDayTrades(func(d time.Time) (protocol.Trades, error) {
			calls++
			if !d.Equal(day.AddDate(0, 0, 1)) {
				t.Fatal("重复拉取已完成日期", d)
			}
			return fallbackTrades(), nil
		}),
	}
	// 原生分钟完全为空时，也应通过分笔补齐上一年的剩余交易日。
	if err := pullMinutes(s, code, now, func(from string) ([]*model.KlineMinute, error) {
		if from != day.Format(protocol.TimeLayout) {
			t.Fatal("跨年跳过未覆盖的年末", from)
		}
		return nil, nil
	}, fallback); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Bars().QueryMinute(code, day.Format("2006-01-02 15:04"), now.Format("2006-01-02 15:04"))
	if err != nil || len(rows) != 482 || calls != 1 {
		t.Fatal("跨年补拉失败", len(rows), calls, err)
	}
	coverage, err := s.Bars().QueryMinuteCoverage(code, 2025)
	if err != nil || coverage == nil || coverage.Through != time.Date(2026, 1, 1, 0, 0, 0, 0, day.Location()).Format("2006-01-02 15:04") {
		t.Fatal("跨年覆盖范围未更新", coverage, err)
	}
}

func TestMinuteFallbackReusesCheckedDays(t *testing.T) {
	s := minuteTestService(t, Config{StartAt: "20251230", Codes: []string{"sh.600519"}})
	code := model.Code{Market: protocol.MarketSH, Code: "sh600519"}
	day := s.Start()
	next := day.AddDate(0, 0, 1)
	fetch := func(string) ([]*model.KlineMinute, error) { return nil, nil }
	firstDayVolume := int64(1000)
	expired := errors.New("已核验日期的分笔已超出服务器历史窗口")
	var calls []time.Time
	fallback := &minuteFallback{
		steps: []MinuteStep{TradeFallback},
		days: func(time.Time) ([]tdx.Kline, error) {
			return []tdx.Kline{
				{Time: day.Format(time.DateOnly), Volume: firstDayVolume},
				{Time: next.Format(time.DateOnly), Volume: 1000},
			}, nil
		},
		trades: testDayTrades(func(d time.Time) (protocol.Trades, error) {
			calls = append(calls, d)
			if d.Equal(day) {
				if firstDayVolume != 1000 {
					return nil, expired
				}
				return append(fallbackTrades(), &protocol.Trade{
					Time: "15:18", Price: 13, Volume: 200, Amount: 2600,
				}), nil
			}
			return fallbackTrades(), nil
		}),
	}
	if err := pullMinutes(s, code, next.Add(10*time.Hour), fetch, fallback); err != nil {
		t.Fatal(err)
	}

	// 后续日线总量包含盘后成交，已有盘中认证仍可复用。
	firstDayVolume = 1200
	if err := pullMinutes(s, code, next.Add(16*time.Hour), fetch, fallback); err != nil || len(calls) != 1 {
		t.Fatal("日内增量从尾部续写时重复拉取已核验日", calls, err)
	}
	if err := pullMinutes(s, code, day.AddDate(0, 0, 4).Add(16*time.Hour), fetch, fallback); err != nil ||
		len(calls) != 2 || !calls[1].Equal(next) {
		t.Fatal("跨年应只拉取剩余的交易日", calls, err)
	}
	if complete, err := s.Bars().MinuteYearComplete(code, 2025, day.Format(protocol.TimeLayout)); err != nil || !complete {
		t.Fatal("跨年未延伸旧覆盖区间", complete, err)
	}
	if rows, err := s.Bars().QueryMinute(code, "", ""); err != nil || len(rows) != 482 {
		t.Fatal("延伸覆盖后应保留两天的分钟线", len(rows), err)
	}
}

func TestMinuteFallbackDisabledAfterPartialYear(t *testing.T) {
	cfg := &Config{Store: minuteTestStore(t), StartAt: "20251230", Codes: []string{"sz.000001"}}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// Service 必须使用构造时的配置快照。
	cfg.Minute = true
	cfg.Codes[0] = "sh.000001"
	if got := s.Config(); got.Minute || got.Codes[0] != "sz.000001" {
		t.Fatal("Service 配置被调用方修改", got)
	}
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	day := s.Start()
	ks, err := tradesToMinutes(day, fallbackTrades())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Bars().SaveMinuteFallbackComplete(code, 2025, day.Format("2006-01-02 15:04"), day.Add(16*time.Hour).Format("2006-01-02 15:04"), ks); err != nil {
		t.Fatal(err)
	}
	if complete, err := s.Bars().MinuteYearComplete(code, 2025, day.Format("2006-01-02 15:04")); err != nil || complete {
		t.Fatal("部分兜底范围被当作整年完成", complete, err)
	}
	now := time.Date(2026, 1, 2, 16, 0, 0, 0, protocol.Location())
	called := false
	if err := pullMinutes(s, code, now, func(from string) ([]*model.KlineMinute, error) {
		called = true
		if from != day.Format(protocol.TimeLayout) {
			t.Fatal("关闭兜底后跳过部分覆盖范围", from)
		}
		return nil, nil
	}, nil); err != nil || !called {
		t.Fatal("关闭兜底后没有继续原生扫描", called, err)
	}
}

func TestMinuteFallbackIgnoresEmptyNativeScanCache(t *testing.T) {
	s := minuteTestService(t, Config{StartAt: "20250106", Codes: []string{"sz.000001"}})
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	day := s.Start()
	now := time.Date(2026, 1, 6, 16, 0, 0, 0, protocol.Location())
	if err := s.Bars().SaveMinuteEmptyScan(code, 2025, day.Format("2006-01-02 15:04"), now); err != nil {
		t.Fatal(err)
	}
	calls := 0
	fallback := &minuteFallback{
		steps: []MinuteStep{TradeFallback},
		days: func(time.Time) ([]tdx.Kline, error) {
			return []tdx.Kline{{Time: day.Format(time.DateOnly), Volume: 1000}}, nil
		},
		trades: testDayTrades(func(d time.Time) (protocol.Trades, error) {
			calls++
			return fallbackTrades(), nil
		}),
	}
	err := pullMinutes(s, code, now, func(from string) ([]*model.KlineMinute, error) {
		if from != day.Format(protocol.TimeLayout) {
			t.Fatal("空原生历史缓存阻止了分笔兜底", from)
		}
		return []*model.KlineMinute{{Time: now.Add(-time.Hour).Format("2006-01-02 15:04"), Close: 20}}, nil
	}, fallback)
	if err != nil || calls != 1 {
		t.Fatal("未补缺失历史交易日", calls, err)
	}
	rows, err := s.Bars().QueryMinute(code, "", "")
	if err != nil || len(rows) != 242 {
		t.Fatal("分笔兜底数据未写入", len(rows), err)
	}
}

func testDayTrades(load func(time.Time) (protocol.Trades, error)) func(time.Time) (*tdx.TradeResp, error) {
	return func(day time.Time) (*tdx.TradeResp, error) {
		ts, err := load(day)
		if err != nil {
			return nil, err
		}
		date := day.Format("20060102")
		resp := &tdx.TradeResp{Date: date, Count: len(ts)}
		for _, tr := range ts {
			resp.List = append(resp.List, tdx.Trade{Date: date, Time: tr.Time + ":00", Price: &tr.Price, Volume: tr.Volume, Amount: &tr.Amount, Standard: tr})
		}
		return resp, nil
	}
}
