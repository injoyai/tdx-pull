package pull

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
)

type rangeClient struct {
	*minuteMiddlewareClient
	calls [][3]string
	rows  []tdx.Kline
	err   error
}

func (c *rangeClient) GetKlineRange(code, from, to string) (*tdx.KlineResp, error) {
	c.calls = append(c.calls, [3]string{code, from, to})
	return &tdx.KlineResp{List: c.rows, Count: len(c.rows)}, c.err
}

type clockRangeClient struct {
	rangeClient
	history []string
	live    int
}

func (c *clockRangeClient) GetTradeAll(string) (*tdx.TradeResp, error) {
	c.live++
	return &tdx.TradeResp{Count: 1, List: []tdx.Trade{{Time: "22:31:00"}}}, nil
}

func (c *clockRangeClient) GetHistoryTradeDay(date, code string) (*tdx.TradeResp, error) {
	c.history = append(c.history, date)
	return &tdx.TradeResp{Date: date, Count: 1, List: []tdx.Trade{{Date: date, Time: "09:31:00"}}}, nil
}

func TestMinuteRangeTradeClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		i, err := protocol.ParseInstrument("us.AAPL")
		if err != nil {
			t.Fatal(err)
		}
		rules, _ := i.Rules()
		steps := []MinuteStep{MinuteFunc(func(day *MinuteContext) error {
			ticks, err := day.Trades()
			if err != nil {
				return err
			}
			if len(ticks) != 1 || ticks[0].Time != "09:31:00" {
				t.Errorf("%s: unexpected trades %+v", day.Date, ticks)
			}
			return nil
		})}
		start := time.Date(2026, 12, 14, 0, 0, 0, 0, protocol.Location())
		s := &Service{start: start, end: start, cfg: &Config{EndAt: "20261214"}}
		c := &clockRangeClient{}
		c.rows = []tdx.Kline{{Time: "2026-12-14 09:31"}}
		// 北京 23:00 和次日 01:00 同属纽约 14 日，次日 14:00 才已跨过纽约午夜。
		for _, hours := range []int{23, 25, 38} {
			time.Sleep(time.Until(start.Add(time.Duration(hours) * time.Hour)))
			if _, err := fetchMinuteRange(s, fixedPool[tdx.ExClient]{c}, i, rules, minutePlan{steps: steps}, nil); err != nil {
				t.Fatal(err)
			}
		}
		if c.live != 2 || !reflect.DeepEqual(c.history, []string{"20261214"}) {
			t.Errorf("live=%d history=%v", c.live, c.history)
		}
	})
}

func TestMinuteRangeConfig(t *testing.T) {
	store := minuteTestStore(t)
	cfg := Config{Store: store, Codes: []string{"us.AAPL"}, StartAt: "20240229", EndAt: "20240229"}
	for _, end := range []string{"2024-02-29", "20240230", "20240228", "99991231"} {
		bad := cfg
		bad.EndAt = end
		if _, err := New(&bad); err == nil {
			t.Fatal("accepted end", end)
		}
	}
	bad := cfg
	bad.Day = true
	bad.Store = testStore(t.Name())
	if _, err := New(&bad); err == nil || !strings.Contains(err.Error(), "DayRangeStore") {
		t.Fatal(err)
	}
	bad = cfg
	bad.Store = testStore(t.Name())
	if _, err := New(&bad); err == nil || !strings.Contains(err.Error(), "MinuteRangeStore") {
		t.Fatal(err)
	}
	newService := func() *Service {
		t.Helper()
		s, err := New(&cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	a := newService()
	cfg.EndAt = "20240301"
	b := newService()
	if a.updateKey("pull") == b.updateKey("pull") || a.Config().EndAt != "20240229" || a.day || !a.minute {
		t.Fatal("range scope or configuration not isolated")
	}
	cfg.StartAt = ""
	if got := newService().Start().Format("20060102"); got != "20220301" {
		t.Fatal(got)
	}
}

func TestMinuteRangeBackfill(t *testing.T) {
	c := &rangeClient{rows: []tdx.Kline{
		{Time: "2024-12-30 23:59", Close: 99},
		{Time: "2024-12-31 00:00", Close: 10},
		{Time: "2025-01-01 23:59", Close: 20},
		{Time: "2025-01-02 00:00", Close: 99},
	}}
	s := minuteTestService(t, Config{Codes: []string{"us.AAPL"}, ExPool: fixedPool[tdx.ExClient]{c}, StartAt: "20241231", EndAt: "20250101"})
	code := model.Code{Market: protocol.MarketUS, Code: "AAPL"}
	first := []*model.KlineMinute{{Time: "2024-12-30 23:59", Close: 1}, {Time: "2024-12-31 00:00", Close: 2}, {Time: "2024-12-31 12:34", Close: 3}}
	last := []*model.KlineMinute{{Time: "2025-01-02 00:00", Close: 4}}
	if err := s.Bars().SaveMinuteComplete(code, 2024, "2024-01-01 00:00", first); err != nil {
		t.Fatal(err)
	}
	if err := s.Bars().SaveMinute(code, 2025, "", last); err != nil {
		t.Fatal(err)
	}
	if err := s.Bars().SaveMinuteEmptyScan(code, 2025, "2025-01-01 00:00", time.Now()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.Update(true); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(c.calls, [][3]string{{"us.AAPL", "20241231", "20250101"}}) {
		t.Fatal(c.calls)
	}
	want := []*model.KlineMinute{first[0], minuteRow(c.rows[1]), first[2], minuteRow(c.rows[2]), last[0]}
	check := func() {
		t.Helper()
		got, err := s.Bars().QueryMinute(code, "", "")
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("rows=%+v err=%v", got, err)
		}
		if mark, err := s.Bars().QueryMinuteCoverage(code, 2025); err != nil || mark != nil {
			t.Fatal(mark, err)
		}
		if mark, err := s.Bars().QueryMinuteCoverage(code, 2024); err != nil || mark == nil || mark.From != "2024-01-01 00:00" {
			t.Fatal(mark, err)
		}
	}
	check()
	c.rows = nil
	if err := s.UpdateWithOptions(context.Background(), UpdateOptions{AllowEarly: true, Recheck: true}); err != nil || len(c.calls) != 2 {
		t.Fatal(err, c.calls)
	}
	check()
	c.err = errors.New("range failed")
	c.rows = []tdx.Kline{{Time: "2024-12-31 00:00", Close: 77}}
	if err := s.UpdateWithOptions(context.Background(), UpdateOptions{AllowEarly: true, Recheck: true}); !errors.Is(err, c.err) {
		t.Fatal(err)
	}
	check()
}

func TestMinuteRangeFillsGapBeforeLastBar(t *testing.T) {
	c := &rangeClient{rows: []tdx.Kline{
		{Time: "2025-01-06 14:59", Close: 10},
		{Time: "2025-01-06 15:00", Close: 11},
	}}
	s := minuteTestService(t, Config{
		Codes: []string{"sh.880741"}, Pool: fixedPool[tdx.StClient]{c},
		Minute: true, StartAt: "20250106", EndAt: "20250106",
	})
	code := model.Code{Market: protocol.MarketSH, Code: "sh880741"}
	last := minuteRow(c.rows[1])
	if err := s.Bars().SaveMinute(code, 2025, "", []*model.KlineMinute{last}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateWithOptions(t.Context(), UpdateOptions{AllowEarly: true, Recheck: true}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Bars().QueryMinute(code, "", "")
	if err != nil || !reflect.DeepEqual(got, []*model.KlineMinute{minuteRow(c.rows[0]), last}) {
		t.Fatalf("回补后应同时保留 14:59 和 15:00，得到 %v，错误 %v", got, err)
	}
}

func TestMinuteRangeSnapshot(t *testing.T) {
	s := minuteTestService(t, Config{Codes: []string{"us.AAPL"}, StartAt: "20250106", EndAt: "20250106"})
	code := model.Code{Market: protocol.MarketUS, Code: "AAPL"}
	now := time.Date(2025, 1, 9, 12, 0, 0, 0, protocol.Location())
	latest := []*model.KlineMinute{{Time: "2025-01-09 00:00", Close: 1}}
	if err := s.Bars().SaveMinute(code, 2025, "", latest); err != nil {
		t.Fatal(err)
	}
	err := pullMinutes(s, code, now, func(from string) ([]*model.KlineMinute, error) {
		if from != "2025-01-06 00:00" {
			t.Fatal(from)
		}
		if err := s.Bars().SaveMinute(code, 2025, from, append([]*model.KlineMinute{{Time: from, Close: 2}}, latest...)); err != nil {
			t.Fatal(err)
		}
		return []*model.KlineMinute{{Time: from, Close: 3}}, nil
	}, nil)
	if !errors.Is(err, storage.ErrMinuteRangeChanged) {
		t.Fatal(err)
	}
	got, err := s.Bars().QueryMinute(code, "", "")
	if err != nil || len(got) != 2 || got[0].Close != 2 || got[1].Close != 1 {
		t.Fatal(err, got)
	}
}

func TestMinuteRangeMiddleware(t *testing.T) {
	for _, name := range []string{"split", "fallback"} {
		t.Run(name, func(t *testing.T) {
			steps := []MinuteStep{SplitAuction}
			want := 2
			if name == "fallback" {
				steps = append(steps, TradeFallback)
				want = 241
			}
			a := 6700.0
			c := &rangeClient{minuteMiddlewareClient: &minuteMiddlewareClient{requests: map[string]int{}}, rows: []tdx.Kline{
				{Time: "2025-01-06 09:31", Open: 10, High: 12, Low: 10, Close: 11, Volume: 600, Amount: &a},
				{Time: "2025-01-07 09:31", Volume: 600},
			}}
			s := minuteTestService(t, Config{MinuteSteps: map[protocol.MarketID][]MinuteStep{protocol.MarketSZ: steps}, Codes: []string{"sz.000001"}, Pool: fixedPool[tdx.StClient]{c}, Minute: true, StartAt: "20250106", EndAt: "20250106"})
			code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
			u := stdUnit{name: code.Market}
			result, err := u.FetchMinuteResult(s, code)
			if err != nil || result.Saved != want || len(c.requests) != 1 || c.requests["20250106"] != 1 || len(c.calls) != 1 {
				t.Fatal(result, err, c.requests, c.calls)
			}
			got, err := s.Bars().QueryMinute(code, "", "")
			if err != nil || len(got) != want || got[0].Time != "2025-01-06 09:30" || got[0].Volume != 100 || got[1].Volume != 500 {
				t.Fatal(err, got)
			}
			mark, err := s.Bars().QueryMinuteCoverage(code, 2025)
			if err != nil || (name == "fallback" && (mark == nil || mark.Through != "2025-01-07 00:00" || !mark.TradeFallback)) || (name == "split" && mark != nil) {
				t.Fatal(err, mark)
			}
		})
	}
}

func TestMinuteRangeKeepsAuctionAboveNativeVolume(t *testing.T) {
	amount := 500.0
	c := &rangeClient{
		minuteMiddlewareClient: &minuteMiddlewareClient{requests: map[string]int{}},
		rows:                   []tdx.Kline{{Time: "2025-01-06 09:31", Open: 10, High: 10, Low: 10, Close: 10, Volume: 50, Amount: &amount}},
	}
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	s := minuteTestService(t, Config{
		MinuteSteps: map[protocol.MarketID][]MinuteStep{protocol.MarketSZ: {SplitAuction}},
		Codes:       []string{code.Key()}, Pool: fixedPool[tdx.StClient]{c},
		Minute: true, StartAt: "20250106", EndAt: "20250106",
	})
	u := stdUnit{name: code.Market}
	if _, err := u.FetchMinuteResult(s, code); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Bars().QueryMinute(code, "", "")
	if err != nil || len(rows) != 2 {
		t.Fatal(err, rows)
	}
	a, b := rows[0], rows[1]
	if a.Time != "2025-01-06 09:30" || a.Volume != 100 || a.Amount == nil || *a.Amount != 1000 ||
		b.Time != "2025-01-06 09:31" || b.Volume != 0 || b.Amount == nil || *b.Amount != 0 {
		t.Fatalf("竞价量应保留，连续成交余额应归零，实际成交量 %d 和 %d", a.Volume, b.Volume)
	}
}

func TestMinuteAuctionLayoutChange(t *testing.T) {
	for _, mode := range []string{"backfill", "fallback", "incremental", "historical"} {
		t.Run(mode, func(t *testing.T) {
			phase, dir := minuteTestPhase(t, "split", "reopen")
			if phase == "" {
				return
			}
			amount := 6700.0
			client := &rangeClient{minuteMiddlewareClient: &minuteMiddlewareClient{requests: map[string]int{}}, rows: []tdx.Kline{
				{Time: "2025-01-06 09:31", Open: 10, High: 12, Low: 10, Close: 11, Volume: 600, Amount: &amount},
			}}
			code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
			cfg := Config{Store: minuteTestStoreAt(t, dir), Codes: []string{code.Key()}, Pool: fixedPool[tdx.StClient]{client}, Minute: true, StartAt: "20250106", EndAt: "20250106"}
			switch {
			case phase == "split":
				cfg.MinuteSteps = map[protocol.MarketID][]MinuteStep{protocol.MarketSZ: {SplitAuction}}
			case mode == "fallback":
				cfg.MinuteSteps = map[protocol.MarketID][]MinuteStep{protocol.MarketSZ: {TradeFallback}}
			case mode == "incremental" || mode == "historical":
				cfg.EndAt = ""
			}
			s := minuteTestService(t, cfg)
			if phase == "split" {
				if err := s.Update(true); err != nil {
					t.Fatal(err)
				}
			}
			before, err := s.Bars().QueryMinute(code, "", "")
			if err != nil || len(before) != 2 || before[0].Volume != 100 || before[1].Volume != 500 ||
				before[0].Amount == nil || before[1].Amount == nil || *before[0].Amount+*before[1].Amount != amount {
				t.Fatal(before, err)
			}
			if phase == "split" {
				return
			}
			if mode == "incremental" || mode == "historical" {
				now := s.Start().Add(10 * time.Hour)
				if mode == "historical" {
					now = now.AddDate(1, 0, 0)
				}
				err = pullMinutes(s, code, now, func(from string) ([]*model.KlineMinute, error) {
					return []*model.KlineMinute{minuteRow(client.rows[0])}, nil
				}, nil)
			} else {
				err = s.UpdateWithOptions(t.Context(), UpdateOptions{AllowEarly: true, Recheck: true})
			}
			if err == nil || !strings.Contains(err.Error(), "集合竞价") {
				t.Fatalf("应报告拆分口径冲突，得到 %v", err)
			}
			if after, err := s.Bars().QueryMinute(code, "", ""); err != nil || !reflect.DeepEqual(after, before) {
				t.Fatalf("竞价和首分钟应保留原值，得到 %+v, %v", after, err)
			}
			if mark, err := s.Bars().QueryMinuteCoverage(code, 2025); err != nil || mark != nil {
				t.Fatal("冲突时不应扩大覆盖范围", mark, err)
			}
		})
	}
}

func TestMinuteLunchBackfill(t *testing.T) {
	const date = "2025-01-06 "
	at := func(clock string, volume int64) *model.KlineMinute {
		amount := float64(volume) * 10
		return &model.KlineMinute{Time: date + clock, Open: 10, High: 11, Low: 9, Close: 10, Volume: volume, Amount: &amount}
	}
	early, prev, raw, fixed, next := at("11:28", 100), at("11:29", 200), at("13:00", 300), at("11:30", 300), at("13:01", 400)
	original := []*model.KlineMinute{early, prev, raw}
	corrected := []*model.KlineMinute{prev, fixed, next}
	t.Run("insert only keeps local clock", func(t *testing.T) {
		s := minuteTestService(t, Config{Codes: []string{"sz.000001"}, StartAt: "20250106", EndAt: "20250106", WriteMode: InsertOnly})
		code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
		if err := s.Bars().SaveMinute(code, 2025, "", original); err != nil {
			t.Fatal(err)
		}
		err := pullMinutes(s, code, s.Start().AddDate(1, 0, 0), func(string) ([]*model.KlineMinute, error) { return corrected, nil }, nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.Bars().QueryMinute(code, "", "")
		if err != nil || !reflect.DeepEqual(got, []*model.KlineMinute{early, prev, raw, next}) {
			t.Fatal(got, err)
		}
	})
	want := []*model.KlineMinute{early, prev, fixed, next}
	independent := []*model.KlineMinute{prev, fixed, raw, next}
	changed := *fixed
	changed.Close++
	trade := at("09:31", 100)
	trade.Source = model.MinuteSourceTrade
	tomorrow := &model.KlineMinute{Time: "2025-01-07 09:31", Volume: 500}
	for _, tc := range []struct {
		name            string
		old, rows, want []*model.KlineMinute
		conflict        bool
	}{
		{"correct", original, corrected, want, false},
		{"keep entire synthetic date", []*model.KlineMinute{trade, prev, raw},
			[]*model.KlineMinute{prev, fixed, next, tomorrow}, []*model.KlineMinute{trade, prev, raw, tomorrow}, false},
		{"same key missing right neighbor", original, original[1:], original, false},
		{"shorter response after correction", want, original[1:], want, false},
		{"two actual bars", original[1:], independent, independent, false},
		{"previously independent", independent, corrected, independent, false},
		{"different values", original, []*model.KlineMinute{prev, &changed, next}, original, true},
		{"missing context", original, corrected[1:], original, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := minuteTestService(t, Config{Codes: []string{"sz.000001"}, StartAt: "20250106", EndAt: "20250107"})
			code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
			if err := s.Bars().SaveMinute(code, 2025, "", tc.old); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				err := pullMinutes(s, code, s.Start().AddDate(1, 0, 0), func(string) ([]*model.KlineMinute, error) {
					return append([]*model.KlineMinute(nil), tc.rows...), nil
				}, nil)
				if (err != nil) != tc.conflict {
					t.Fatalf("conflict=%v, err=%v", tc.conflict, err)
				}
				got, err := s.Bars().QueryMinute(code, "", "")
				if err != nil || !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("got %d rows, want %d rows, err=%v", len(got), len(tc.want), err)
				}
			}
		})
	}
}

func TestWriteModeConfig(t *testing.T) {
	cfg := Config{Store: testStore(t.Name()), Codes: []string{"sz.000001"}, Day: true, WriteMode: WriteMode(9)}
	if _, err := New(&cfg); err == nil || !strings.Contains(err.Error(), "WriteMode") {
		t.Fatal(err)
	}
	cfg.WriteMode = InsertOnly
	if _, err := New(&cfg); err == nil || !strings.Contains(err.Error(), "DayTailStore") {
		t.Fatal(err)
	}
	cfg.Day, cfg.Minute = false, true
	if _, err := New(&cfg); err == nil || !strings.Contains(err.Error(), "MinuteRangeStore") {
		t.Fatal(err)
	}
}

func TestRangeBothWriteModes(t *testing.T) {
	store := minuteTestStore(t)
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	oldDay := &model.KlineDay{Time: "2025-01-06", Close: 42, Volume: 3}
	oldMin := &model.KlineMinute{Time: "2025-01-06 09:32", Close: 42, Volume: 3, Source: model.MinuteSourceTrade}
	if err := store.SaveDay(code, "", []*model.KlineDay{oldDay}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMinute(code, 2025, "", []*model.KlineMinute{oldMin}, nil); err != nil {
		t.Fatal(err)
	}
	c := &rangeClient{minuteMiddlewareClient: &minuteMiddlewareClient{}, rows: []tdx.Kline{
		{Time: "2025-01-06 09:31", Volume: 1}, {Time: oldMin.Time, Volume: 2}, {Time: "2025-01-06 09:33", Volume: 3},
	}}
	cfg := Config{Store: store, Day: true, Minute: true, Codes: []string{"sz.000001"}, Pool: fixedPool[tdx.StClient]{c}, StartAt: "20250106", EndAt: "20250107", WriteMode: InsertOnly}
	var results []FetchResult
	cfg.OnEvent = func(e Event) {
		if e.Stage != "" {
			results = append(results, e.Result)
		}
	}
	s := minuteTestService(t, cfg)
	for n := range 2 {
		results = nil
		if err := s.UpdateWithOptions(t.Context(), UpdateOptions{AllowEarly: true, Recheck: n > 0}); err != nil {
			t.Fatal(err)
		}
		if len(results) != 2 {
			t.Fatal(results)
		}
		for j, r := range results {
			if r.Inserted != (1-n)*(j+1) || r.Saved != r.Inserted || r.Updated != 0 || r.Retained != 1+n*(j+1) {
				t.Fatal(n, j, r)
			}
		}
		days, err := store.QueryDay(code, "", "")
		if err != nil || !reflect.DeepEqual(days, []*model.KlineDay{oldDay, {Time: "2025-01-07", Volume: 1000}}) {
			t.Fatal(days, err)
		}
		mins, err := store.QueryMinute(code, "", "")
		if err != nil || !reflect.DeepEqual(mins, []*model.KlineMinute{minuteRow(c.rows[0]), oldMin, minuteRow(c.rows[2])}) {
			t.Fatal(mins, err)
		}
	}
	results = nil
	cfg.WriteMode = Merge
	merge := minuteTestService(t, cfg)
	if merge.updateKey("pull") == s.updateKey("pull") {
		t.Fatal("write mode reused task key")
	}
	if err := merge.Update(true); err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 || results[0].Updated != 1 || results[0].Retained != 1 || results[1].Updated != 1 || results[1].Retained != 2 || results[1].Inserted != 0 {
		t.Fatal(results)
	}
	days, err := store.QueryDay(code, "", "")
	if err != nil || len(days) != 2 || days[0].Volume != 1000 {
		t.Fatal(days, err)
	}
	mins, err := store.QueryMinute(code, "", "")
	if err != nil || len(mins) != 3 || !reflect.DeepEqual(mins[1], minuteRow(c.rows[1])) {
		t.Fatal(mins, err)
	}
}

func TestInsertOnlyIncrement(t *testing.T) {
	s := minuteTestService(t, Config{StartAt: "20250101", Codes: []string{"sz.000001"}, WriteMode: InsertOnly})
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	day := &model.KlineDay{Time: "2025-01-06", Close: 1}
	m := &model.KlineMinute{Time: "2025-01-06 10:00", Close: 2}
	if err := s.Bars().SaveDay(code, "", []*model.KlineDay{day}); err != nil {
		t.Fatal(err)
	}
	if err := s.Bars().SaveMinute(code, 2025, "", []*model.KlineMinute{m}); err != nil {
		t.Fatal(err)
	}
	d, err := pullDaysResult(s, code, dayResponse(t, day.Time, tdx.Kline{Time: day.Time, Close: 9}, tdx.Kline{Time: "2025-01-07", Close: 3}))
	if err != nil || d.Saved != 1 {
		t.Fatal(d, err)
	}
	mins, err := pullMinutesResult(s, code, s.Start().AddDate(0, 1, 0), func(from string) ([]*model.KlineMinute, error) {
		if from != m.Time {
			t.Fatal(from)
		}
		return []*model.KlineMinute{{Time: m.Time, Close: 9}, {Time: "2025-01-06 10:01", Close: 4}}, nil
	}, nil)
	if err != nil || mins.Saved != 1 {
		t.Fatal(mins, err)
	}
	ds, err := s.Bars().QueryDay(code, "", "")
	if err != nil || len(ds) != 2 || *ds[0] != *day || ds[1].Close != 3 {
		t.Fatal(ds, err)
	}
	ms, err := s.Bars().QueryMinute(code, "", "")
	if err != nil || len(ms) != 2 || *ms[0] != *m || ms[1].Close != 4 {
		t.Fatal(ms, err)
	}
}

type fallbackRangeClient struct {
	rangeClient
	days     []tdx.Kline
	dayCalls int
}

func (c *fallbackRangeClient) GetKlineUntil(category uint8, code string, stop func(tdx.Kline) bool) (*tdx.KlineResp, error) {
	if category == protocol.TypeKlineDay {
		c.dayCalls++
		return &tdx.KlineResp{List: c.days, Count: len(c.days)}, nil
	}
	return &tdx.KlineResp{List: c.rows, Count: len(c.rows)}, nil
}

func TestFallbackRangeRefreshesTradingDays(t *testing.T) {
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	c := &fallbackRangeClient{days: []tdx.Kline{{Time: "2025-01-06", Volume: 1000}}}
	c.minuteMiddlewareClient = &minuteMiddlewareClient{requests: map[string]int{}}
	s := minuteTestService(t, Config{
		Codes: []string{code.Key()}, Pool: fixedPool[tdx.StClient]{c}, Minute: true, StartAt: "20250106", EndAt: "20250107",
		MinuteSteps: map[protocol.MarketID][]MinuteStep{code.Market: {TradeFallback}},
	})
	for round, count := range []int{241, 482, 482} {
		if round == 1 {
			c.days = append(c.days, tdx.Kline{Time: "2025-01-07", Volume: 1000})
		}
		if err := s.UpdateWithOptions(t.Context(), UpdateOptions{AllowEarly: true, Recheck: true}); err != nil {
			t.Fatal(err)
		}
		rows, err := s.Bars().QueryMinute(code, "", "")
		if err != nil || len(rows) != count || c.dayCalls != round+1 {
			t.Fatal(round, len(rows), c.dayCalls, err)
		}
	}
	if c.requests["20250106"] != 1 || c.requests["20250107"] != 1 {
		t.Fatal("每个交易日仅应补一次分笔", c.requests)
	}
}

func TestFallbackAuctionPair(t *testing.T) {
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	for _, mode := range []WriteMode{Merge, InsertOnly} {
		for _, tc := range []struct {
			clock    string
			volume   int64
			amount   *float64
			conflict bool
		}{
			{"09:30", 100, testAmount(1100), true}, {"09:30", 100, testAmount(1000), false},
			{"09:31", 500, testAmount(5800), true}, {"09:31", 500, testAmount(5700), false},
			{"09:31", 500, nil, true},
		} {
			c := &rangeClient{minuteMiddlewareClient: &minuteMiddlewareClient{requests: map[string]int{}}}
			s := minuteTestService(t, Config{
				Codes: []string{code.Key()}, Pool: fixedPool[tdx.StClient]{c}, Minute: true,
				StartAt: "20250106", EndAt: "20250106", WriteMode: mode,
				MinuteSteps: map[protocol.MarketID][]MinuteStep{code.Market: {TradeFallback}},
			})
			old := []*model.KlineMinute{{Time: "2025-01-06 " + tc.clock, Volume: tc.volume, Amount: tc.amount}}
			if err := s.Bars().SaveMinute(code, 2025, "", old); err != nil {
				t.Fatal(err)
			}
			err := s.Update(true)
			if (err != nil) != tc.conflict || err != nil && !strings.Contains(err.Error(), "无法成对补入") {
				t.Fatalf("mode=%v case=%+v err=%v", mode, tc, err)
			}
			rows, err := s.Bars().QueryMinute(code, "", "")
			if err != nil || tc.conflict && !reflect.DeepEqual(rows, old) || !tc.conflict && len(rows) != 241 {
				t.Fatal(mode, tc, len(rows), err)
			}
			if cov, err := s.Bars().QueryMinuteCoverage(code, 2025); err != nil || (cov == nil) != tc.conflict {
				t.Fatal(mode, tc, cov, err)
			}
		}
	}
}

func TestInsertOnlyFallbackAllowsMergeCorrection(t *testing.T) {
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	for _, tc := range []struct {
		end       string
		tailStart string
		tailMode  WriteMode
	}{
		{end: ""}, {end: "20251231"}, {end: "20250106"},
		{"20250106", "20250107", InsertOnly},
		{"20250106", "20250107", Merge},
		{"20250107", "20250107", Merge},
	} {
		end := tc.end
		c := &fallbackRangeClient{days: []tdx.Kline{{Time: "2025-01-06", Volume: 1000}}}
		c.minuteMiddlewareClient = &minuteMiddlewareClient{requests: map[string]int{}}
		c.rows = []tdx.Kline{{Time: "2025-01-06 13:01", Volume: 400, Close: 13}}
		cfg := Config{
			Store: minuteTestStore(t), Codes: []string{code.Key()}, Pool: fixedPool[tdx.StClient]{c}, Minute: true,
			StartAt: "20250106", EndAt: end, WriteMode: InsertOnly,
			MinuteSteps: map[protocol.MarketID][]MinuteStep{code.Market: {TradeFallback}},
		}
		old := &model.KlineMinute{Time: c.rows[0].Time, Volume: 400, Close: 12}
		if err := cfg.Store.SaveMinute(code, 2025, "", []*model.KlineMinute{old}, nil); err != nil {
			t.Fatal(err)
		}
		if tc.tailStart != "" {
			// 前段保留了旧价。后段即使切回 Merge，也没有查询 1 月 6 日。
			c.days = append(c.days, tdx.Kline{Time: "2025-01-07", Volume: 1000})
			if err := minuteTestService(t, cfg).Update(true); err != nil {
				t.Fatal(err)
			}
			cfg.StartAt, cfg.EndAt, cfg.WriteMode = tc.tailStart, "20251231", tc.tailMode
		} else if end == "20250106" {
			// 已有年末覆盖时，短区间回补也可能拼出年度完成标记。
			next := time.Date(2025, 1, 7, 0, 0, 0, 0, protocol.Location())
			mark := &model.MinuteCoverage{From: "2025-01-07 00:00", Through: "2026-01-01 00:00", TradeFallback: true, IntradayVolumeChecked: true}
			if err := cfg.Store.SaveMinute(code, 2025, mark.From, coverageTestMinutes(t, next), mark); err != nil {
				t.Fatal(err)
			}
		}
		for round, price := range []float64{12, 13} {
			clear(c.requests)
			s := minuteTestService(t, cfg)
			if err := s.UpdateWithOptions(t.Context(), UpdateOptions{AllowEarly: true, Recheck: true}); err != nil {
				t.Fatal(err)
			}
			rows, err := s.Bars().QueryMinute(code, old.Time, old.Time)
			if err != nil || len(rows) != 1 || rows[0].Close != price {
				t.Fatalf("case=%+v round=%d 未写入预期收盘价 %v，行数=%d err=%v", tc, round, price, len(rows), err)
			}
			if done, err := s.Bars().MinuteYearComplete(code, 2025, "2025-01-06 00:00"); err != nil || done != (round == 1) {
				t.Errorf("case=%+v round=%d 年度完成=%v err=%v", tc, round, done, err)
			}
			cfg.WriteMode, cfg.StartAt, cfg.EndAt = Merge, "20250106", ""
		}
	}
}

func TestInsertOnlyFallback(t *testing.T) {
	amount := 6700.0
	c := &rangeClient{minuteMiddlewareClient: &minuteMiddlewareClient{requests: map[string]int{}}, rows: []tdx.Kline{
		{Time: "2025-01-06 09:31", Open: 10, High: 12, Low: 10, Close: 11, Volume: 600, Amount: &amount},
	}}
	cfg := Config{Codes: []string{"sz.000001"}, Pool: fixedPool[tdx.StClient]{c}, StartAt: "20250106", EndAt: "20250106", WriteMode: InsertOnly,
		MinuteSteps: map[protocol.MarketID][]MinuteStep{protocol.MarketSZ: {SplitAuction, TradeFallback, MinuteFunc(func(ctx *MinuteContext) error { ctx.Bars[0].Close = 777; return nil })}}}
	s := minuteTestService(t, cfg)
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	old := []*model.KlineMinute{{Time: "2025-01-06 09:30", Volume: 100, Close: 3, Source: model.MinuteSourceTrade}, {Time: "2025-01-06 09:31", Volume: 500, Close: 4}}
	if err := s.Bars().SaveMinute(code, 2025, "", old); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(true); err != nil {
		t.Fatal(err)
	}
	got, err := s.Bars().QueryMinute(code, "", "")
	if err != nil || len(got) != 241 || !reflect.DeepEqual(got[:2], old) {
		t.Fatal(len(got), err)
	}
	cov, err := s.Bars().QueryMinuteCoverage(code, 2025)
	if err != nil || cov == nil || !cov.IntradayVolumeChecked || cov.Through != "2025-01-07 00:00" {
		t.Fatal(cov, err)
	}
}

func TestInsertOnlyZeroAuction(t *testing.T) {
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	amount, zero := 6700.0, 0.0
	first := tdx.Kline{Time: "2025-01-06 09:31", Open: 10, High: 12, Low: 10, Close: 11, Volume: 600, Amount: &amount}
	old := &model.KlineMinute{Time: "2025-01-06 09:30", Amount: &zero}
	for _, tc := range []struct {
		name  string
		steps []MinuteStep
	}{
		{"unsplit", nil},
		{"split", []MinuteStep{SplitAuction}},
		{"fallback", []MinuteStep{SplitAuction, TradeFallback}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &rangeClient{minuteMiddlewareClient: &minuteMiddlewareClient{requests: map[string]int{}}, rows: []tdx.Kline{first}}
			s := minuteTestService(t, Config{
				Codes: []string{code.Key()}, Pool: fixedPool[tdx.StClient]{c},
				StartAt: "20250106", EndAt: "20250106", WriteMode: InsertOnly,
				MinuteSteps: map[protocol.MarketID][]MinuteStep{code.Market: tc.steps},
			})
			if err := s.Bars().SaveMinute(code, 2025, "", []*model.KlineMinute{old}); err != nil {
				t.Fatal(err)
			}
			err := s.Update(true)
			conflict := len(tc.steps) > 0
			if (err != nil) != conflict || err != nil && !strings.Contains(err.Error(), "无法成对补入") {
				t.Fatalf("conflict=%v err=%v", conflict, err)
			}
			want := []*model.KlineMinute{old}
			if !conflict {
				want = append(want, minuteRow(first))
			}
			if got, err := s.Bars().QueryMinute(code, "", ""); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatal(got, err)
			}
			if _, done, err := s.store.LoadUpdate(s.updateKey("pull:sz")); err != nil || done == conflict {
				t.Fatal(done, err)
			}
			if cov, err := s.Bars().QueryMinuteCoverage(code, 2025); err != nil || cov != nil {
				t.Fatal(cov, err)
			}
		})
	}
}

func TestInsertOnlyFallbackNativeCoverage(t *testing.T) {
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	day := time.Date(2025, 1, 6, 0, 0, 0, 0, protocol.Location())
	now := day.AddDate(1, 0, 0)
	native := coverageTestMinutes(t, day)
	for _, k := range native {
		k.Source = ""
	}
	fetch := func(from string) ([]*model.KlineMinute, error) {
		if from > native[0].Time {
			return nil, nil
		}
		return native, nil
	}
	fallback := &minuteFallback{
		steps: []MinuteStep{TradeFallback},
		days: func(time.Time) ([]tdx.Kline, error) {
			return []tdx.Kline{{Time: day.Format(time.DateOnly), Volume: 1000}}, nil
		},
		trades: func(time.Time) (*tdx.TradeResp, error) {
			t.Fatal("原生分钟已齐全，不应请求分笔")
			return nil, nil
		},
	}
	for _, tc := range []struct {
		name   string
		volume int64
		live   bool
	}{
		{"mismatch", 300, false}, {"match", 400, false}, {"recheck next day", 300, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := minuteTestStore(t)
			cfg := Config{Store: store, Codes: []string{code.Key()}, StartAt: "20250101", Minute: true, WriteMode: InsertOnly,
				MinuteSteps: map[protocol.MarketID][]MinuteStep{code.Market: fallback.steps}}
			old := &model.KlineMinute{Time: "2025-01-06 13:01", Volume: tc.volume}
			if err := store.SaveMinute(code, 2025, "", []*model.KlineMinute{old}, nil); err != nil {
				t.Fatal(err)
			}
			s := minuteTestService(t, cfg)
			if tc.live {
				if err := pullMinutes(s, code, day.Add(16*time.Hour), fetch, fallback); err != nil {
					t.Fatal(err)
				}
				if cov, err := store.QueryMinuteCoverage(code, 2025); err != nil || cov == nil || cov.Through != "2025-01-06 00:00" {
					t.Fatal(cov, err)
				}
				if err := pullMinutes(s, code, day.AddDate(0, 0, 1), fetch, fallback); err == nil || !strings.Contains(err.Error(), "900") {
					t.Fatal("次日应复核旧分钟", err)
				}
				if cov, err := store.QueryMinuteCoverage(code, 2025); err != nil || cov == nil || cov.Through != "2025-01-06 00:00" {
					t.Fatal(cov, err)
				}
				return
			}
			result, err := pullMinutesResult(s, code, now, fetch, fallback)
			cov, e := store.QueryMinuteCoverage(code, 2025)
			if e != nil {
				t.Fatal(e)
			}
			rows, e := store.QueryMinute(code, "", "")
			if e != nil {
				t.Fatal(e)
			}
			if tc.volume == 400 {
				if err != nil || result.Inserted != 240 || len(rows) != 241 || *rows[121] != *old || !minuteDayCovered(cov, "2025-01-06") {
					t.Fatal(result, err, cov)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "900") || result.Inserted != 0 || cov != nil || !reflect.DeepEqual(rows, []*model.KlineMinute{old}) {
				t.Errorf("不应提交量不符的混合日或推进覆盖，结果=%+v err=%v 覆盖=%+v 行数=%d", result, err, cov, len(rows))
			}
			cfg.WriteMode = Merge
			if err := pullMinutes(minuteTestService(t, cfg), code, now, fetch, fallback); err != nil {
				t.Fatal(err)
			}
			if got, err := store.QueryMinute(code, "", ""); err != nil || !reflect.DeepEqual(got, native) {
				t.Fatal("Merge 未能恢复完整原生数据", len(got), err)
			}
		})
	}
}

func TestMergeFallbackAfterInsertOnly(t *testing.T) {
	day := time.Date(2025, 12, 31, 0, 0, 0, 0, protocol.Location())
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	native := coverageTestMinutes(t, day)
	for _, k := range native {
		k.Source = ""
	}
	fallback := &minuteFallback{
		steps: []MinuteStep{TradeFallback},
		days: func(time.Time) ([]tdx.Kline, error) {
			return []tdx.Kline{{Time: day.Format(time.DateOnly), Volume: 1000}}, nil
		},
		trades: func(time.Time) (*tdx.TradeResp, error) {
			t.Fatal("原生分钟齐全时不应请求分笔")
			return nil, nil
		},
	}
	for _, tc := range []struct {
		name     string
		response []*model.KlineMinute
		recovery []*model.KlineMinute
	}{
		{"empty", nil, native},
		{"partial", native[122:], native[121:]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := minuteTestStore(t)
			cfg := Config{Store: store, Codes: []string{code.Key()}, StartAt: "20250101", Minute: true, WriteMode: InsertOnly,
				MinuteSteps: map[protocol.MarketID][]MinuteStep{code.Market: fallback.steps}}
			old := *native[121]
			old.Volume = 300
			if err := store.SaveMinute(code, 2025, "", []*model.KlineMinute{&old}, nil); err != nil {
				t.Fatal(err)
			}
			syncDay := func(now time.Time, response []*model.KlineMinute) error {
				return pullMinutes(minuteTestService(t, cfg), code, now, func(from string) ([]*model.KlineMinute, error) {
					if from > native[0].Time {
						t.Fatal("跳过了未核验的年末交易日", from)
					}
					return response, nil
				}, fallback)
			}
			closeTime := day.Add(16 * time.Hour)
			if err := syncDay(closeTime, native); err != nil {
				t.Fatal(err)
			}
			before, err := store.QueryMinuteCoverage(code, 2025)
			if err != nil || before == nil || before.Through != "2025-12-31 00:00" {
				t.Fatal(before, err)
			}
			cfg.WriteMode = Merge
			if err := syncDay(closeTime, tc.response); err != nil {
				t.Fatal(err)
			}
			if cov, err := store.QueryMinuteCoverage(code, 2025); err != nil || !reflect.DeepEqual(cov, before) {
				t.Error("当日沿用旧分钟不应推进覆盖", cov, err)
			}
			nextYear := day.AddDate(0, 0, 2)
			if err := syncDay(nextYear, tc.response); err == nil || !strings.Contains(err.Error(), "900") {
				t.Error("跨年应报告合并后的成交量不符", err)
			}
			want := append([]*model.KlineMinute(nil), native...)
			want[121] = &old
			if got, err := store.QueryMinute(code, "", ""); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatal("复核失败应保留旧快照", len(got), err)
			}
			if cov, err := store.QueryMinuteCoverage(code, 2025); err != nil || !reflect.DeepEqual(cov, before) {
				t.Fatal("复核失败不应推进年度覆盖", cov, err)
			}
			if err := syncDay(nextYear, tc.recovery); err != nil {
				t.Fatal(err)
			}
			if got, err := store.QueryMinute(code, "", ""); err != nil || !reflect.DeepEqual(got, native) {
				t.Fatal("未写入更正后的分钟", len(got), err)
			}
			if cov, err := store.QueryMinuteCoverage(code, 2025); err != nil || !minuteDayCovered(cov, "2025-12-31") || cov.Through != "2026-01-01 00:00" {
				t.Fatal("更正后应完成年度覆盖", cov, err)
			}
		})
	}
}

func TestInsertOnlyKeepsIncompleteSyntheticDay(t *testing.T) {
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	next := &model.KlineMinute{Time: "2025-01-07 09:31", Volume: 700}
	for _, tc := range []struct {
		name, end, stored, incoming string
	}{
		{"range", "20250107", "09:30", "09:31"},
		{"history", "", "09:31", "09:30"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := minuteTestService(t, Config{Codes: []string{code.Key()}, StartAt: "20250106", EndAt: tc.end, WriteMode: InsertOnly})
			old := &model.KlineMinute{Time: "2025-01-06 " + tc.stored, Volume: 100, Source: model.MinuteSourceTrade}
			if err := s.Bars().SaveMinute(code, 2025, "", []*model.KlineMinute{old}); err != nil {
				t.Fatal(err)
			}
			fetch := func(string) ([]*model.KlineMinute, error) {
				return []*model.KlineMinute{{Time: "2025-01-06 " + tc.incoming, Volume: 600}, {Time: "2025-01-06 10:00"}, next}, nil
			}
			for _, inserted := range []int{1, 0} {
				result, err := pullMinutesResult(s, code, s.Start().AddDate(1, 0, 0), fetch, nil)
				if err != nil || result.Inserted != inserted || result.Saved != inserted || result.Retained != 2-inserted {
					t.Fatal(result, err)
				}
				if rows, err := s.Bars().QueryMinute(code, "", ""); err != nil || !reflect.DeepEqual(rows, []*model.KlineMinute{old, next}) {
					t.Fatal("应保留合成日并补入次日分钟", rows, err)
				}
				if cov, err := s.Bars().QueryMinuteCoverage(code, 2025); err != nil || cov != nil {
					t.Fatal("不应推进年度覆盖", cov, err)
				}
			}
		})
	}
}

func TestInsertOnlyAuctionPair(t *testing.T) {
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	pair := []*model.KlineMinute{{Time: "2025-01-06 09:30", Volume: 100}, {Time: "2025-01-06 09:31", Volume: 500}}
	for i, old := range []*model.KlineMinute{pair[0], pair[1], {Time: pair[1].Time, Volume: 600}} {
		s := minuteTestService(t, Config{Codes: []string{code.Key()}, StartAt: "20250106", EndAt: "20250106", WriteMode: InsertOnly})
		if err := s.Bars().SaveMinute(code, 2025, "", []*model.KlineMinute{old}); err != nil {
			t.Fatal(err)
		}
		err := pullMinutes(s, code, s.Start().AddDate(1, 0, 0), func(string) ([]*model.KlineMinute, error) { return append([]*model.KlineMinute{}, pair...), nil }, nil)
		if (err != nil) != (i == 2) {
			t.Fatalf("old=%+v err=%v", old, err)
		}
		want := pair
		if i == 2 {
			want = []*model.KlineMinute{old}
		}
		got, err := s.Bars().QueryMinute(code, "", "")
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatal(got, err)
		}
	}
}
