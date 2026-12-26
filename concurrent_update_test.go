package pull

import (
	"slices"
	"testing"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage/sqlite"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
)

type delayedBarsClient struct {
	tdx.StClient
	rows   []tdx.Kline
	before func()
}

func (c *delayedBarsClient) GetKlineUntil(uint8, string, func(tdx.Kline) bool) (*tdx.KlineResp, error) {
	if c.before != nil {
		c.before()
	}
	return &tdx.KlineResp{Count: len(c.rows), List: c.rows}, nil
}

func (c *delayedBarsClient) GetKlineMinuteUntil(code string, stop func(tdx.Kline) bool) (*tdx.KlineResp, error) {
	return c.GetKlineUntil(protocol.TypeKlineMinute, code, stop)
}

func TestConcurrentUpdatesRejectStaleBars(t *testing.T) {
	year := time.Now().In(protocol.Location()).Format("2006")
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	for _, tc := range []struct {
		name, first, next string
		minute            bool
	}{
		{"day/append", "-01-05", "-01-06", false},
		{"day/revise", "-01-05", "", false},
		{"minute/append", "-01-05 09:31", "-01-05 09:32", true},
		{"minute/revise", "-01-05 09:31", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := minuteTestStore(t)
			other, err := sqlite.NewPull(store.Identity(), 1)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { other.Close() })
			// 两个任务通过不同句柄访问同一数据集，独立记录完成状态。
			service := func(store *sqlite.PullStore, c *delayedBarsClient, version string) *Service {
				t.Helper()
				s, err := New(&Config{Store: store, Pool: fixedPool[tdx.StClient]{c}, Codes: []string{code.Key()},
					StartAt: year + "0101", Day: !tc.minute, Minute: tc.minute, Retry: 1, UniverseVersion: version})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { s.Close() })
				return s
			}
			first := year + tc.first
			older := &delayedBarsClient{rows: []tdx.Kline{{Time: first, Close: 10}}}
			newer := &delayedBarsClient{rows: []tdx.Kline{{Time: first, Close: 12}}}
			slow, fast := service(store, older, "old"), service(other, newer, "new")
			if tc.next != "" {
				newer.rows = append(newer.rows, tdx.Kline{Time: year + tc.next, Close: 13})
			} else {
				// 先落一根，后续更正只改变收盘价，最大时间和根数都不改变。
				newer.rows[0].Close = 9
				if err := fast.Update(true); err != nil {
					t.Fatal(err)
				}
				newer.rows[0].Close = 12
			}

			check := func(phase string) {
				t.Helper()
				var got []tdx.Kline
				if tc.minute {
					rows, err := store.QueryMinute(code, "", "")
					if err != nil {
						t.Error(err)
					}
					for _, row := range rows {
						got = append(got, tdx.Kline{Time: row.Time, Close: row.Close})
					}
				} else {
					rows, err := store.QueryDay(code, "", "")
					if err != nil {
						t.Error(err)
					}
					for _, row := range rows {
						got = append(got, tdx.Kline{Time: row.Time, Close: row.Close})
					}
				}
				if !slices.Equal(got, newer.rows) {
					t.Errorf("%s: got %v, want %v", phase, got, newer.rows)
				}
			}
			attempts := 0
			older.before = func() {
				attempts++
				if err := fast.UpdateWithOptions(t.Context(), UpdateOptions{AllowEarly: true, Recheck: true}); err != nil {
					t.Error(err)
				}
				check("新请求提交后")
			}
			if err := slow.Update(true); err == nil || attempts != 1 {
				t.Error("旧请求应仅尝试一次并报错", attempts, err)
			}
			if _, done, err := store.LoadUpdate(slow.updateKey("pull:sz")); done || err != nil {
				t.Error("旧请求错误地标记完成", done, err)
			}
			check("旧请求返回后")
		})
	}
}

func TestDayTailConflictFetchesFreshResponse(t *testing.T) {
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	const date = "2025-01-06"
	client := &delayedBarsClient{rows: []tdx.Kline{{Time: date, Close: 10}}}
	s := minuteTestService(t, Config{Pool: fixedPool[tdx.StClient]{client}, Codes: []string{code.Key()}, Day: true,
		StartAt: "20250101", Retry: 2, RetryDelay: time.Millisecond})
	calls := 0
	client.before = func() {
		calls++
		if calls == 1 {
			if err := s.Bars().SaveDay(code, date, []*model.KlineDay{{Time: date, Close: 12}}); err != nil {
				t.Error(err)
			}
			return
		}
		client.rows[0].Close = 13
	}
	if err := s.Update(true); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Bars().QueryDay(code, "", "")
	if err != nil || calls != 2 || len(rows) != 1 || rows[0].Close != 13 {
		t.Fatal("应重新读取快照和行情", calls, rows, err)
	}
}

func TestDayRangeConflictRetries(t *testing.T) {
	for _, attempts := range []int{1, 2} {
		store := minuteTestStore(t)
		code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
		client := &delayedBarsClient{rows: []tdx.Kline{{Time: "2025-01-06", Close: 10}, {Time: "2025-01-07", Close: 11}}}
		calls := 0
		client.before = func() {
			calls++
			if calls == 1 {
				if err := store.SaveDay(code, "", []*model.KlineDay{{Time: "2025-01-06", Close: 12}}); err != nil {
					t.Error(err)
				}
			} else {
				client.rows[1].Close = 13
			}
		}
		var event Event
		s := minuteTestService(t, Config{Store: store, Pool: fixedPool[tdx.StClient]{client}, Codes: []string{code.Key()}, Day: true,
			StartAt: "20250106", EndAt: "20250107", Retry: attempts, RetryDelay: time.Nanosecond,
			OnEvent: func(e Event) {
				if e.Stage == StageDay {
					event = e
				}
			}})
		err := s.Update(true)
		if calls != attempts || event.Attempts != attempts || (err != nil) != (attempts == 1) {
			t.Fatal(calls, event, err)
		}
		if _, done, err := store.LoadUpdate(s.updateKey("pull:sz")); err != nil || done != (attempts == 2) {
			t.Fatal(done, err)
		}
		rows, err := store.QueryDay(code, "", "")
		if err != nil || len(rows) != attempts || event.Result.Inserted != attempts-1 || event.Result.Updated != attempts-1 ||
			attempts == 1 && rows[0].Close != 12 || attempts == 2 && (rows[0].Close != 10 || rows[1].Close != 13) {
			t.Fatal(rows, event, err)
		}
	}
}
