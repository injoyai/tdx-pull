package pull

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
)

type minuteMiddlewareClient struct {
	tdx.Client
	requests    map[string]int
	minuteCalls int
	fail        error
}

func (c *minuteMiddlewareClient) GetKlineUntil(category uint8, code string, stop func(tdx.Kline) bool) (*tdx.KlineResp, error) {
	var rows []tdx.Kline
	switch category {
	case protocol.TypeKlineMinute:
		c.minuteCalls++
		amount := 6700.0
		rows = []tdx.Kline{{Time: "2025-01-06 09:31", Open: 10, High: 12, Low: 10, Close: 11, Volume: 600, Amount: &amount}}
	case protocol.TypeKlineDay:
		rows = []tdx.Kline{{Time: "2025-01-06", Volume: 1000}, {Time: "2025-01-07", Volume: 1000}, {Time: "2025-01-08", Volume: 0}}
	default:
		return nil, fmt.Errorf("unexpected category %d", category)
	}
	return &tdx.KlineResp{List: rows, Count: len(rows)}, nil
}

func (c *minuteMiddlewareClient) GetHistoryTradeDay(date, code string) (*tdx.TradeResp, error) {
	c.requests[date]++
	if c.requests[date] != 1 {
		return nil, fmt.Errorf("重复查询分笔 %s", date)
	}
	if c.fail != nil {
		return nil, c.fail
	}
	day, err := time.ParseInLocation("20060102", date, protocol.Location())
	if err != nil {
		return nil, err
	}
	return testDayTrades(func(time.Time) (protocol.Trades, error) {
		ts := fallbackTrades()
		ts[0], ts[1] = ts[1], ts[0]
		return ts, nil
	})(day)
}

type scanMinuteClient struct {
	minuteMiddlewareClient
	rows []tdx.Kline
}

func (c *scanMinuteClient) GetKlineMinuteUntil(_ string, stop func(tdx.Kline) bool) (*tdx.KlineResp, error) {
	rows := c.rows
	for j := len(rows) - 1; j >= 0; j-- {
		if stop(rows[j]) {
			rows = rows[j:]
			break
		}
	}
	return &tdx.KlineResp{List: rows, Count: len(rows)}, nil
}

func TestMinuteStepsOnlyProcessPendingRanges(t *testing.T) {
	year := time.Now().In(protocol.Location()).Year()
	older := fmt.Sprintf("%d-01-06", year-2)
	covered := fmt.Sprintf("%d-01-06", year-1)
	current := fmt.Sprintf("%d-01-06", year)
	amount := 6700.0
	c := &scanMinuteClient{rows: []tdx.Kline{
		{Time: older + " 09:31", Open: 10, High: 12, Low: 10, Close: 11, Volume: 600, Amount: &amount},
		{Time: covered + " 09:31", Volume: 600},
		{Time: current + " 09:31", Volume: 600},
		{Time: current + " 14:59", Close: 11},
		{Time: current + " 15:00", Close: 12},
	}}
	c.requests = make(map[string]int)
	var seen []string
	observe := MinuteFunc(func(day *MinuteContext) error {
		for _, bar := range day.Bars {
			seen = append(seen, bar.Time)
		}
		return nil
	})
	u := stdUnit{name: protocol.MarketSZ}
	code := model.Code{Market: u.name, Code: "sz000001"}
	s := minuteTestService(t, Config{
		Codes: []string{code.Key()}, Pool: fixedPool[tdx.StClient]{c},
		MinuteSteps: map[protocol.MarketID][]MinuteStep{u.name: {SplitAuction, observe}},
	})
	if err := s.Bars().SaveMinuteComplete(code, year-1, fmt.Sprintf("%d-01-01 00:00", year-1),
		[]*model.KlineMinute{{Time: covered + " 09:31", Volume: 500}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Bars().SaveMinute(code, year, "", []*model.KlineMinute{{Time: current + " 14:59", Close: 10}}); err != nil {
		t.Fatal(err)
	}
	result, err := u.FetchMinuteResult(s, code)
	if err != nil || result.Fetched != 6 || result.Saved != 4 || result.LatestTime != current+" 15:00" {
		t.Fatal(result, err, c.requests)
	}
	if len(c.requests) != 1 || c.requests[strings.ReplaceAll(older, "-", "")] != 1 ||
		!slices.Equal(seen, []string{older + " 09:30", older + " 09:31", current + " 14:59", current + " 15:00"}) {
		t.Fatal(c.requests, seen)
	}
	rows, err := s.Bars().QueryMinute(code, "", "")
	if err != nil || len(rows) != 5 || rows[0].Volume != 100 || rows[1].Volume != 500 ||
		rows[2].Volume != 500 || rows[3].Close != 11 || rows[4].Close != 12 {
		t.Fatal(rows, err)
	}
}

func TestMinuteMiddlewareSharedTrades(t *testing.T) {
	c := &minuteMiddlewareClient{requests: map[string]int{}}
	s := minuteTestService(t, Config{
		MinuteSteps: map[protocol.MarketID][]MinuteStep{protocol.MarketSZ: {SplitAuction, TradeFallback}},
		StartAt:     "20250106", Codes: []string{"sz.000001"}, Pool: fixedPool[tdx.StClient]{c},
	})
	u := stdUnit{name: protocol.MarketSZ}
	code := model.Code{Market: u.name, Code: "sz000001"}
	wantErr := errors.New("history unavailable")
	c.fail = wantErr
	if _, err := u.FetchMinuteResult(s, code); !errors.Is(err, wantErr) {
		t.Fatal(err)
	}
	if len(c.requests) != 1 || c.requests["20250106"] != 1 {
		t.Fatal(c.requests)
	}
	if rows, err := s.Bars().QueryMinute(code, "", ""); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if mark, err := s.Bars().QueryMinuteCoverage(code, 2025); err != nil || mark != nil {
		t.Fatal(mark, err)
	}
	c.fail = nil
	clear(c.requests)
	result, err := u.FetchMinuteResult(s, code)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.requests) != 3 || c.requests["20250106"] != 1 || c.requests["20250107"] != 1 || c.requests["20250108"] != 1 {
		t.Fatal(c.requests)
	}
	rows, err := s.Bars().QueryMinute(code, "", "")
	if err != nil || len(rows) != 3*241 || result.Fetched != 2 || result.Saved != 3*241 {
		t.Fatal(len(rows), result, err)
	}
	if rows[0].Time != "2025-01-06 09:30" || rows[0].Volume != 100 || rows[0].Source != "" ||
		rows[1].Time != "2025-01-06 09:31" || rows[1].Volume != 500 || rows[1].Source != "" ||
		rows[1].Open != 12 || rows[1].Amount == nil || *rows[1].Amount != 5700 {
		t.Fatal(rows[0], rows[1])
	}
	if rows[121].Source != model.MinuteSourceTrade || rows[121].Volume != 400 || rows[241].Source != model.MinuteSourceTrade || rows[241].Volume != 100 {
		t.Fatal(rows[121], rows[241])
	}
	if mark, err := s.Bars().QueryMinuteCoverage(code, 2025); err != nil || !minuteDayCovered(mark, "2025-01-07") {
		t.Fatal(mark, err)
	}
	t.Logf("requests=%v fetched=%d saved=%d", c.requests, result.Fetched, result.Saved)
}

func TestMinuteRegistrationChangeDuringFetch(t *testing.T) {
	const id = protocol.MarketBJ
	s := minuteTestService(t, Config{MinuteSteps: auctionSteps(), StartAt: "20250106", Codes: []string{"bj.920001"}})
	code := model.Code{Market: id, Code: "bj920001"}
	now := time.Date(2025, 1, 6, 10, 0, 0, 0, protocol.Location())
	_, err := pullMinutesResult(s, code, now, func(string) ([]*model.KlineMinute, error) {
		if err := s.UseMinute(id, TradeFallback); err != nil {
			t.Fatal(err)
		}
		return []*model.KlineMinute{{Time: "2025-01-06 09:31", Volume: 100}}, nil
	}, nil)
	if err == nil {
		t.Fatal("配置切换时仍然提交了旧批次")
	}
	if rows, err := s.Bars().QueryMinute(code, "", ""); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
}

type changingMinuteClient struct {
	*minuteMiddlewareClient
	continuous bool
	service    *Service
}

func (c *changingMinuteClient) GetKlineMinuteUntil(code string, stop func(tdx.Kline) bool) (*tdx.KlineResp, error) {
	var err error
	if c.continuous {
		err = c.service.UseMinute(protocol.MarketSZ, MinuteFunc(func(*MinuteContext) error { return nil }))
	} else {
		err = c.service.UseMinute(protocol.MarketSZ, SplitAuction, TradeFallback)
	}
	if err != nil {
		return nil, err
	}
	return c.minuteMiddlewareClient.GetKlineMinuteUntil(code, stop)
}

func TestMinuteRegistrationChangeRetry(t *testing.T) {
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	for _, continuous := range []bool{false, true} {
		t.Run(fmt.Sprintf("continuous=%t", continuous), func(t *testing.T) {
			c := &changingMinuteClient{&minuteMiddlewareClient{requests: map[string]int{}}, continuous, nil}
			cfg := Config{
				StartAt: "20250106", Minute: true, Codes: []string{code.Key()},
				Pool: fixedPool[tdx.StClient]{c}, Retry: 3, RetryDelay: time.Millisecond,
			}
			var event Event
			if !continuous {
				cfg.OnEvent = func(e Event) {
					if e.Stage == StageMinute {
						event = e
					}
				}
			}
			s := minuteTestService(t, cfg)
			c.service = s
			err := s.Update(true)
			rows, readErr := s.Bars().QueryMinute(code, "", "")
			if readErr != nil {
				t.Fatal(readErr)
			}
			if continuous {
				if err == nil || c.minuteCalls != cfg.Retry || len(rows) != 0 {
					t.Fatal("重试耗尽仍写入或尝试次数不符", err, c.minuteCalls, len(rows))
				}
				return
			}
			// 第二次必须按新规则重新选择补线路径，不能重用第一次未拆分的结果。
			if err != nil || c.minuteCalls != 2 || event.Attempts != 2 || len(rows) != 3*241 || rows[0].Time != "2025-01-06 09:30" {
				t.Fatal(err, c.minuteCalls, event, len(rows))
			}
		})
	}
}

func TestMinuteRegistrationFallbackSnapshot(t *testing.T) {
	const id = protocol.MarketID("sz/stock")
	c := &minuteMiddlewareClient{requests: map[string]int{}}
	s := minuteTestService(t, Config{
		MinuteSteps: map[protocol.MarketID][]MinuteStep{protocol.MarketSZ: {SplitAuction, TradeFallback}},
		StartAt:     "20250106", Codes: []string{"sz.000001"}, Pool: fixedPool[tdx.StClient]{c},
	})
	var dates []string
	if err := s.UseMinute(id, MinuteFunc(func(day *MinuteContext) error {
		if len(day.Bars) != 241 {
			return fmt.Errorf("中间件未收到完整合并结果 %s", day.Date)
		}
		dates = append(dates, day.Date)
		if len(dates) == 1 {
			return s.UseMinute(id, MinuteFunc(func(*MinuteContext) error {
				return errors.New("本次查询不应执行中途追加的步骤")
			}))
		}
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	u := stdUnit{name: protocol.MarketSZ}
	code := model.Code{Market: u.name, Code: "sz000001"}
	result, err := u.FetchMinuteResult(s, code)
	if err != nil || result.Saved != 3*241 || len(dates) != 3 || dates[0] != "2025-01-06" || dates[1] != "2025-01-07" || dates[2] != "2025-01-08" {
		t.Fatal(result, dates, err)
	}
	i, err := code.Instrument()
	if err != nil {
		t.Fatal(err)
	}
	if rules, ok := i.Rules(); !ok || len(s.minutePlan(i, rules).steps) != 4 {
		t.Fatal("后续规则未更新")
	}
}

// 在不同进程中重启服务，跨阶段只共享临时库。
func minuteTestPhase(t *testing.T, phases ...string) (phase, dir string) {
	t.Helper()
	if os.Getenv("TDX_PULL_TEST_NAME") == t.Name() {
		return os.Getenv("TDX_PULL_TEST_PHASE"), os.Getenv("TDX_PULL_TEST_DIR")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(t.Name(), "/")
	for i, part := range parts {
		parts[i] = "^" + regexp.QuoteMeta(part) + "$"
	}
	if len(phases) > 1 {
		dir = t.TempDir()
	}
	args := []string{"-test.run=" + strings.Join(parts, "/"), "-test.v"}
	// 保留各阶段的计数，供父进程汇总 go test -cover 的结果。
	if cover := flag.Lookup("test.gocoverdir"); cover != nil && cover.Value.String() != "" {
		args = append(args, "-test.gocoverdir="+cover.Value.String())
	}
	for _, stage := range phases {
		cmd := exec.CommandContext(t.Context(), exe, args...)
		cmd.Env = append(os.Environ(), "TDX_PULL_TEST_NAME="+t.Name(), "TDX_PULL_TEST_PHASE="+stage,
			"TDX_PULL_TEST_DIR="+dir, "GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0")
		output, err := cmd.CombinedOutput()
		// 没有匹配到测试时，测试二进制也会成功退出。
		if err != nil || !bytes.Contains(output, []byte("--- PASS: "+t.Name()+" (")) {
			t.Fatalf("分钟测试阶段 %s 未通过 (%v)\n%s", stage, err, output)
		}
		if testing.Verbose() && testing.CoverMode() == "" {
			t.Logf("%s\n%s", stage, output)
		}
	}
	return "", ""
}

func (c *minuteMiddlewareClient) GetKlineMinuteUntil(code string, stop func(tdx.Kline) bool) (*tdx.KlineResp, error) {
	return c.GetKlineUntil(protocol.TypeKlineMinute, code, stop)
}

func TestUpdateScopesMinuteMiddlewares(t *testing.T) {
	const id = protocol.MarketID("sz/stock")
	c := &minuteMiddlewareClient{requests: map[string]int{}}
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	s := minuteTestService(t, Config{StartAt: "20250106", Minute: true, Codes: []string{code.Key()}, Pool: fixedPool[tdx.StClient]{c}, Retry: 1})
	now := time.Date(2026, 1, 15, 17, 0, 0, 0, protocol.Location())
	update := func(calls int) {
		t.Helper()
		if err := s.update(now, false); err != nil {
			t.Fatal(err)
		}
		if c.minuteCalls != calls {
			t.Fatalf("分钟请求次数 %d，期望 %d", c.minuteCalls, calls)
		}
	}
	update(1)
	update(1)
	rows, err := s.Bars().QueryMinute(code, "", "")
	if err != nil || len(rows) != 1 || rows[0].Time != "2025-01-06 09:31" || rows[0].Volume != 600 || len(c.requests) != 0 {
		t.Fatal(rows, c.requests, err)
	}

	// 同一服务、同一更新窗口，注册补线后必须重新检查之前的原生覆盖。
	if err := s.UseMinute(id, SplitAuction, TradeFallback); err != nil {
		t.Fatal(err)
	}
	update(2)
	update(2)
	rows, err = s.Bars().QueryMinute(code, "", "")
	if err != nil || len(rows) != 3*241 || rows[0].Time != "2025-01-06 09:30" || c.requests["20250106"] != 1 || c.requests["20250107"] != 1 {
		t.Fatal(len(rows), c.requests, err)
	}
	if mark, err := s.Bars().QueryMinuteCoverage(code, 2025); err != nil || mark == nil || !mark.TradeFallback {
		t.Fatal(mark, err)
	}
}

func TestServiceMinuteSteps(t *testing.T) {
	const id = protocol.MarketSZ
	steps := map[protocol.MarketID][]MinuteStep{id: {SplitAuction}}
	s := minuteTestService(t, Config{MinuteSteps: steps, Codes: []string{"sz.000001"}})
	other := minuteTestService(t, Config{MinuteSteps: steps, Codes: []string{"sz.000001"}})
	steps[id][0] = TradeFallback
	s.Config().MinuteSteps[id][0] = TradeFallback
	if err := s.UseMinute("sz/stock", SplitAuction, TradeFallback); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		s    *Service
		code string
		want string
	}{
		{s, "sz.000001", "[SplitAuction TradeFallback]"},
		{s, "sz.399001", "[]"},
		{other, "sz.000001", "[SplitAuction]"},
	} {
		i, err := protocol.ParseInstrument(tc.code)
		if err != nil {
			t.Fatal(err)
		}
		rules, _ := i.Rules()
		if got := fmt.Sprint(tc.s.minutePlan(i, rules).steps); got != tc.want {
			t.Fatal(tc.code, got)
		}
	}
	key := s.minuteIdentity(id)
	for _, bad := range [][]MinuteStep{{nil}, {MinuteFunc(nil)}, {TradeFallback, SplitAuction}} {
		if err := s.UseMinute(id, bad...); err == nil || s.minuteIdentity(id) != key {
			t.Fatal("追加失败时必须保留原配置", bad)
		}
	}
	if err := s.UseMinute(protocol.MarketUS, TradeFallback); err == nil {
		t.Fatal("扩展市场不能配置分笔补线")
	}
}

func TestMinuteCallbackProtectsCheckedRows(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit MinuteFunc
	}{
		{"time", func(c *MinuteContext) error { c.Bars[0].Time = c.Date + " 09:33"; return nil }},
		{"volume", func(c *MinuteContext) error { c.Bars[0].Volume++; return nil }},
		{"source", func(c *MinuteContext) error { c.Bars[0].Source = ""; return nil }},
		{"delete", func(c *MinuteContext) error { c.Bars = nil; return nil }},
		{"error", func(c *MinuteContext) error { *c.Bars[0].Amount = 1; return errors.New("reject") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			amount := 1000.0
			row := &model.KlineMinute{Time: "2025-01-06 09:31", Source: model.MinuteSourceTrade, Volume: 100, Amount: &amount}
			work := minuteWork{date: "2025-01-06", rows: []*model.KlineMinute{row}}
			if err := work.apply(tc.edit, true); err == nil || work.rows[0] != row || amount != 1000 || row.Volume != 100 || row.Time != "2025-01-06 09:31" || row.Source != model.MinuteSourceTrade {
				t.Fatal("核验记录被修改", row, err)
			}
		})
	}
}
