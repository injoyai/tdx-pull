package pull

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage"
	"github.com/injoyai/tdx-pull/storage/sqlite"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
)

func TestNoHistoryLimit(t *testing.T) {
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	now := time.Date(2026, 4, 1, 16, 0, 0, 0, protocol.Location())
	for _, end := range []string{"", "20251231"} {
		t.Run("end"+end, func(t *testing.T) {
			cfg := Config{Store: minuteTestStore(t), Codes: []string{code.Key()}, Day: true, Minute: true, EndAt: end}
			s := minuteTestService(t, cfg)
			old := "2013-01-04"
			days := []tdx.Kline{{Time: old, Close: 5}, {Time: "2026-01-05", Close: 6}}
			if _, err := pullDaysResult(s, code, dayResponse(t, "0001-01-01", days...)); err != nil {
				t.Fatal(err)
			}
			minutes := []*model.KlineMinute{{Time: old + " 09:31", Close: 5}, {Time: "2026-01-05 09:31", Close: 6}}
			fetch := func(from string) ([]*model.KlineMinute, error) {
				if from > minutes[0].Time {
					t.Fatalf("unexpected limit %s", from)
				}
				return minutes, nil
			}
			if err := pullMinutes(s, code, now, fetch, nil); err != nil {
				t.Fatal(err)
			}
			d, err := s.Bars().QueryDay(code, "", "")
			want := 2
			if end != "" {
				want = 1
			}
			if err != nil || len(d) != want || d[0].Time != old {
				t.Fatal(d, err)
			}
			m, err := s.Bars().QueryMinute(code, "", "")
			if err != nil || len(m) != want || m[0].Time != minutes[0].Time {
				t.Fatal(m, err)
			}
			if end != "" {
				if cov, err := s.Bars().QueryMinuteCoverage(code, 2013); cov != nil || err != nil {
					t.Fatal(cov, err)
				}
				return
			}
			// 跨越空年，重启后仍从末条续拉。更早的数据通过手动区间补拉。
			for _, offset := range []int{1, 7, 30} {
				s = minuteTestService(t, cfg)
				if err := pullMinutes(s, code, now.AddDate(0, 0, offset), func(from string) ([]*model.KlineMinute, error) {
					if from != minutes[1].Time {
						t.Fatal(from)
					}
					return minutes[1:], nil
				}, nil); err != nil {
					t.Fatal(err)
				}
			}
			cfg.EndAt = "20101231"
			s = minuteTestService(t, cfg)
			minutes = append([]*model.KlineMinute{{Time: "2010-01-04 09:31", Close: 4}}, minutes...)
			if err := pullMinutes(s, code, now.AddDate(0, 0, 31), fetch, nil); err != nil || !hasMinutes(s, code, 2010) {
				t.Fatal(err)
			}
		})
	}
}

func TestOldDayTailWithoutStart(t *testing.T) {
	s := minuteTestService(t, Config{Codes: []string{"sz.000001"}, Day: true})
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	const at = "2012-01-05"
	if err := s.Bars().SaveDay(code, "", []*model.KlineDay{{Time: at, Close: 3}}); err != nil {
		t.Fatal(err)
	}
	r, err := pullDaysResult(s, code, dayResponse(t, at, tdx.Kline{Time: at, Close: 4}))
	if err != nil || r.Updated != 1 {
		t.Fatal(r, err)
	}
}

func TestUnboundedMinuteSnapshot(t *testing.T) {
	s := minuteTestService(t, Config{Codes: []string{"sz.000001"}, Minute: true})
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	now := time.Date(2026, 2, 1, 16, 0, 0, 0, protocol.Location())
	const at = "2010-01-04 09:31"
	fetch := func(string) ([]*model.KlineMinute, error) {
		if err := s.Bars().SaveMinute(code, 2010, "", []*model.KlineMinute{{Time: at, Close: 8}}); err != nil {
			t.Fatal(err)
		}
		return []*model.KlineMinute{{Time: at, Close: 2}, {Time: "2026-01-06 09:31", Close: 3}}, nil
	}
	if err := pullMinutes(s, code, now, fetch, nil); !errors.Is(err, storage.ErrMinuteRangeChanged) {
		t.Fatal(err)
	}
	rows, err := s.Bars().QueryMinute(code, "", "")
	if err != nil || len(rows) != 1 || rows[0].Close != 8 {
		t.Fatal(rows, err)
	}
	if err := pullMinutes(s, code, now, func(string) ([]*model.KlineMinute, error) {
		return []*model.KlineMinute{{Time: at, Close: 9}}, nil
	}, nil); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Bars().MinuteYearComplete(code, 2010, "2010-01-01 00:00"); err != nil || !ok {
		t.Fatal(ok, err)
	}
}

func TestUnboundedMinuteFallback(t *testing.T) {
	s := minuteTestService(t, Config{Codes: []string{"sz.000001"}, Minute: true})
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	now := time.Date(2026, 2, 1, 16, 0, 0, 0, protocol.Location())
	var calls int
	supplement := &minuteFallback{steps: []MinuteStep{TradeFallback}, days: func(time.Time) ([]tdx.Kline, error) {
		calls++
		return []tdx.Kline{{Time: "2014-01-06", Volume: 1000}}, nil
	}, trades: testDayTrades(func(time.Time) (protocol.Trades, error) { return fallbackTrades(), nil })}
	if err := pullMinutes(s, code, now, func(string) ([]*model.KlineMinute, error) { return nil, nil }, supplement); err != nil || calls != 1 || !hasMinutes(s, code, 2014) {
		t.Fatal(calls, err)
	}
}

func TestMinuteFallbackHistoryResume(t *testing.T) {
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	cfg := Config{Store: minuteTestStore(t), Codes: []string{code.Key()}, Minute: true}
	s := minuteTestService(t, cfg)
	now := time.Date(2026, 1, 6, 16, 0, 0, 0, protocol.Location())
	// 原生扫描到 2026 年就结束，不能由此推断 2024 年没有交易。
	if err := s.Bars().SaveMinuteEmptyScan(code, 2025, "", now); err != nil {
		t.Fatal(err)
	}
	days := []tdx.Kline{{Time: "2024-12-31", Volume: 1000}, {Time: "2026-01-05", Volume: 1000}}
	run := func(at time.Time, wantFrom, wantDays string) {
		t.Helper()
		var minuteFrom, dayFrom string
		f := &minuteFallback{steps: []MinuteStep{TradeFallback}, days: func(from time.Time) ([]tdx.Kline, error) {
			dayFrom = from.Format(time.DateOnly)
			if wantDays == "" {
				return nil, errors.New("已核验的交易日不应依赖日线服务")
			}
			return days, nil
		}, trades: testDayTrades(func(time.Time) (protocol.Trades, error) { return fallbackTrades(), nil })}
		err := pullMinutes(s, code, at, func(from string) ([]*model.KlineMinute, error) {
			minuteFrom = from
			return nil, nil
		}, f)
		if err != nil || minuteFrom != wantFrom || dayFrom != wantDays {
			t.Fatalf("minute=%q day=%q err=%v", minuteFrom, dayFrom, err)
		}
	}
	run(now, "0001-01-01 00:00", "0001-01-01")
	if !hasMinutes(s, code, 2024) || hasMinutes(s, code, 2025) {
		t.Fatal("未正确区分整日缺失和空年份")
	}
	s = minuteTestService(t, cfg)
	run(now, "2026-01-05 00:00", "")
	days = append(days, tdx.Kline{Time: "2026-01-06", Volume: 1000})
	run(now.AddDate(0, 0, 1), "2026-01-05 00:00", "2026-01-05")
	if last, err := s.Bars().LastMinuteTime(code, 2026); err != nil || last != "2026-01-06 15:00" {
		t.Fatal("增量没有补齐缺失的交易日", last, err)
	}
	days = append(days, tdx.Kline{Time: "2023-01-03", Volume: 1000}, tdx.Kline{Time: "2025-01-06", Volume: 1000})
	run(now.AddDate(0, 0, 7), "2026-01-06 00:00", "2026-01-06")
	cfg.EndAt = "20251231"
	s = minuteTestService(t, cfg)
	run(now.AddDate(0, 0, 8), "0001-01-01 00:00", "0001-01-01")
	if !hasMinutes(s, code, 2023) || !hasMinutes(s, code, 2025) {
		t.Fatal("手动回补时未补齐更早历史或中间空年")
	}
}

func TestFallbackZeroVolumeHistoryResumes(t *testing.T) {
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	cfg := Config{Store: minuteTestStore(t), Codes: []string{code.Key()}, Minute: true}
	now := time.Date(2026, 1, 6, 16, 0, 0, 0, protocol.Location())
	calls := 0
	f := &minuteFallback{
		steps: []MinuteStep{TradeFallback},
		days: func(time.Time) ([]tdx.Kline, error) {
			return []tdx.Kline{{Time: "2025-12-31"}, {Time: "2026-01-05", Volume: 1000}}, nil
		},
		trades: testDayTrades(func(day time.Time) (protocol.Trades, error) {
			calls++
			if day.Year() == 2025 {
				return nil, nil
			}
			return fallbackTrades(), nil
		}),
	}
	wantFrom := "0001-01-01 00:00"
	for _, offset := range []int{0, 1, 7} {
		s := minuteTestService(t, cfg)
		var start string
		err := pullMinutes(s, code, now.AddDate(0, 0, offset), func(from string) ([]*model.KlineMinute, error) {
			start = from
			return nil, nil
		}, f)
		if err != nil || start != wantFrom || calls != 2 {
			t.Fatalf("offset=%d from=%q calls=%d err=%v", offset, start, calls, err)
		}
		rows, err := s.Bars().QueryMinute(code, "", "")
		if err != nil || len(rows) != 482 || rows[0].Time != "2025-12-31 09:30" || rows[481].Time != "2026-01-05 15:00" {
			t.Fatal(len(rows), err)
		}
		for _, k := range rows[:241] {
			if k.Source != model.MinuteSourceTrade || k.Close != 0 || k.Volume != 0 || k.Amount == nil || *k.Amount != 0 {
				t.Fatal(k)
			}
		}
		wantFrom = "2026-01-05 00:00"
	}
}

func TestMinuteFallbackHistoryRetry(t *testing.T) {
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	s := minuteTestService(t, Config{Codes: []string{code.Key()}, Minute: true})
	now := time.Date(2026, 1, 6, 16, 0, 0, 0, protocol.Location())
	failed := errors.New("分笔请求失败")
	fail := true
	var days []tdx.Kline
	f := &minuteFallback{steps: []MinuteStep{TradeFallback}, days: func(time.Time) ([]tdx.Kline, error) {
		return days, nil
	}, trades: testDayTrades(func(day time.Time) (protocol.Trades, error) {
		if fail && day.Format(time.DateOnly) == "2024-01-04" {
			return nil, failed
		}
		return fallbackTrades(), nil
	})}
	fetch := func(from string) ([]*model.KlineMinute, error) {
		if from != "0001-01-01 00:00" {
			t.Fatal("空响应或失败阻止了再次检查历史", from)
		}
		return nil, nil
	}
	if err := pullMinutes(s, code, now, fetch, f); err != nil {
		t.Fatal(err)
	}
	days = append(days, tdx.Kline{Time: "2024-01-03", Volume: 1000}, tdx.Kline{Time: "2024-01-04", Volume: 1000})
	if err := pullMinutes(s, code, now, fetch, f); !errors.Is(err, failed) {
		t.Fatal(err)
	}
	fail = false
	days = append(days, tdx.Kline{Time: "2023-01-03", Volume: 1000})
	if err := pullMinutes(s, code, now, fetch, f); err != nil || !hasMinutes(s, code, 2023) {
		t.Fatal("没有恢复失败年份及更早历史", err)
	}
	if last, err := s.Bars().LastMinuteTime(code, 2024); err != nil || last != "2024-01-04 15:00" {
		t.Fatal("失败日没有补齐", last, err)
	}
}

type historyStore struct {
	*sqlite.PullStore
	writes   []int
	failYear int
}

func (s *historyStore) QueryMinute(code model.Code, start, end string) ([]*model.KlineMinute, error) {
	if start == "" || end == "" || start[:4] != end[:4] {
		return nil, errors.New("发现年份不应读取跨年分钟明细")
	}
	return s.PullStore.QueryMinute(code, start, end)
}

func (s *historyStore) ReplaceMinuteRange(code model.Code, year int, batch storage.MinuteRange) error {
	s.writes = append(s.writes, year)
	if year == s.failYear {
		return storage.ErrMinuteRangeChanged
	}
	return s.PullStore.ReplaceMinuteRange(code, year, batch)
}

func TestMinuteWriteFailureStopsLaterYears(t *testing.T) {
	for _, mode := range []string{"native", "fallback"} {
		t.Run(mode, func(t *testing.T) {
			code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
			store := &historyStore{PullStore: minuteTestStore(t), failYear: 2025}
			s := minuteTestService(t, Config{Store: store, Codes: []string{code.Key()}, Minute: true, StartAt: "20240101"})
			now := time.Date(2026, 1, 6, 16, 0, 0, 0, protocol.Location())
			days := []tdx.Kline{{Time: "2024-01-03", Volume: 1000}, {Time: "2025-01-03", Volume: 1000}, {Time: "2026-01-05", Volume: 1000}}
			var f *minuteFallback
			var native []*model.KlineMinute
			if mode == "fallback" {
				f = &minuteFallback{steps: []MinuteStep{TradeFallback},
					days:   func(time.Time) ([]tdx.Kline, error) { return days, nil },
					trades: testDayTrades(func(time.Time) (protocol.Trades, error) { return fallbackTrades(), nil })}
			} else {
				for _, day := range days {
					native = append(native, &model.KlineMinute{Time: day.Time + " 09:31", Close: 3})
				}
			}
			fetch := func(string) ([]*model.KlineMinute, error) { return native, nil }
			err := pullMinutes(s, code, now, fetch, f)
			if !errors.Is(err, storage.ErrMinuteRangeChanged) || !slices.Equal(store.writes, []int{2024, 2025}) ||
				!hasMinutes(s, code, 2024) || hasMinutes(s, code, 2025) || hasMinutes(s, code, 2026) {
				t.Fatal("写入失败未按年停止", store.writes, err)
			}
			store.writes, store.failYear = nil, 0
			if err := pullMinutes(s, code, now, fetch, f); err != nil || !slices.Equal(store.writes, []int{2025, 2026}) {
				t.Fatal("未从失败年份续写", store.writes, err)
			}
		})
	}
}

func TestMinuteHistoryResumesBehindEmptyScan(t *testing.T) {
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	now := time.Date(2026, 1, 6, 16, 0, 0, 0, protocol.Location())
	store := &historyStore{PullStore: minuteTestStore(t)}
	cfg := Config{Store: store, Codes: []string{code.Key()}, Minute: true}
	auto := minuteTestService(t, cfg)
	cfg.StartAt, cfg.EndAt = "20240101", "20241231"
	backfill := minuteTestService(t, cfg)
	days := []tdx.Kline{{Time: "2026-01-05", Volume: 1000}}
	failed := errors.New("分笔请求失败")
	interrupted := false
	f := &minuteFallback{steps: []MinuteStep{TradeFallback},
		days: func(time.Time) ([]tdx.Kline, error) { return days, nil },
		trades: testDayTrades(func(day time.Time) (protocol.Trades, error) {
			if interrupted && day.Format(time.DateOnly) == "2024-01-04" {
				return nil, failed
			}
			return fallbackTrades(), nil
		})}
	fetch := func(string) ([]*model.KlineMinute, error) { return nil, nil }
	if err := pullMinutes(auto, code, now, fetch, f); err != nil {
		t.Fatal(err)
	}
	days = append(days, tdx.Kline{Time: "2024-01-03", Volume: 1000}, tdx.Kline{Time: "2024-01-04", Volume: 1000})
	interrupted = true
	if err := pullMinutes(backfill, code, now, fetch, f); !errors.Is(err, failed) {
		t.Fatal(err)
	}
	interrupted = false
	if err := pullMinutes(auto, code, now.AddDate(0, 0, 1), fetch, f); err != nil {
		t.Fatal(err)
	}
	rows, err := auto.Bars().QueryMinute(code, "2024-01-01 00:00", "2024-12-31 23:59")
	if err != nil || len(rows) != 482 || rows[481].Time != "2024-01-04 15:00" {
		t.Fatal("空扫描掩盖未完成的历史", len(rows), err)
	}
}

func TestNativeHistoryRechecksPartialYear(t *testing.T) {
	for _, backend := range []string{"indexed", "bar_store"} {
		t.Run(backend, func(t *testing.T) {
			code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
			now := time.Date(2026, 1, 6, 16, 0, 0, 0, protocol.Location())
			db := minuteTestStore(t)
			var store storage.BarStore = &historyStore{PullStore: db}
			if backend == "bar_store" {
				store = struct{ storage.BarStore }{db}
			}
			s := minuteTestService(t, Config{Store: store, Codes: []string{code.Key()}, Minute: true})
			if err := s.Bars().SaveMinuteEmptyScan(code, 2025, "", now); err != nil {
				t.Fatal(err)
			}
			if err := s.Bars().SaveMinuteEmptyScan(code, 2024, "2024-01-01 00:00", now); err != nil {
				t.Fatal(err)
			}
			rows := []*model.KlineMinute{{Time: "2024-01-03 09:31", Close: 3}, {Time: "2024-01-04 09:31", Close: 4}}
			if err := s.Bars().SaveMinute(code, 2024, "", []*model.KlineMinute{{Time: rows[0].Time, Close: 2}}); err != nil {
				t.Fatal(err)
			}
			if err := pullMinutes(s, code, now, func(string) ([]*model.KlineMinute, error) {
				return rows, nil
			}, nil); err != nil {
				t.Fatal(err)
			}
			if done, err := s.Bars().MinuteYearComplete(code, 2024, "2024-01-01 00:00"); err != nil || !done {
				t.Fatal("恢复已有部分数据的年份后应提交覆盖标记", done, err)
			}
			if err := pullMinutes(s, code, now.AddDate(0, 0, 1), func(from string) ([]*model.KlineMinute, error) {
				if from != "2026-01-01 00:00" {
					t.Fatal("重复扫描已完成的年份", from)
				}
				// 分页停止记录落在已完成年份，不能再次覆盖。
				return []*model.KlineMinute{{Time: rows[1].Time, Close: 5}}, nil
			}, nil); err != nil {
				t.Fatal(err)
			}
			if got, err := s.Bars().QueryMinute(code, rows[0].Time, rows[1].Time); err != nil || len(got) != 2 ||
				*got[0] != *rows[0] || *got[1] != *rows[1] {
				t.Fatal("未保留已更正的末条和新增记录", got, err)
			}
		})
	}
}

func TestFallbackWaitsForDaysInRange(t *testing.T) {
	for _, start := range []string{"", "20250101"} {
		t.Run("start"+start, func(t *testing.T) {
			s, code := coverageTestService(t, start)
			now := time.Date(2026, 1, 6, 16, 0, 0, 0, protocol.Location())
			native := coverageTestMinutes(t, time.Date(2025, 1, 3, 0, 0, 0, 0, protocol.Location()))
			for _, row := range native {
				row.Source = ""
			}
			var days []tdx.Kline
			f := &minuteFallback{steps: []MinuteStep{TradeFallback},
				days: func(time.Time) ([]tdx.Kline, error) { return days, nil },
				trades: testDayTrades(func(day time.Time) (protocol.Trades, error) {
					if day.Format(time.DateOnly) == "2026-01-05" {
						return nil, nil
					}
					if day.Format(time.DateOnly) != "2025-01-02" {
						t.Fatal("重复补线", day)
					}
					return fallbackTrades(), nil
				})}
			run := func(offset int, count int, complete bool) {
				t.Helper()
				err := pullMinutes(s, code, now.AddDate(0, 0, offset), func(string) ([]*model.KlineMinute, error) {
					return native, nil
				}, f)
				if err != nil {
					t.Fatal(err)
				}
				rows, err := s.Bars().QueryMinute(code, "2025-01-01 00:00", "2025-12-31 23:59")
				if err != nil || len(rows) != count || rows[count-1].Source != "" {
					t.Fatal(len(rows), err)
				}
				cov, err := s.Bars().QueryMinuteCoverage(code, 2025)
				if err != nil || !complete && cov != nil || complete && (cov == nil || !cov.TradeFallback ||
					cov.Through != "2026-01-01 00:00" || rows[0].Time != "2025-01-02 09:30") {
					t.Fatal("补线覆盖与实际交易日不符", cov, err)
				}
			}
			run(0, 241, false)
			days = []tdx.Kline{{Time: "2026-01-05", Volume: 0}}
			run(1, 241, false)
			days = append(days, tdx.Kline{Time: "2025-01-02", Volume: 1000}, tdx.Kline{Time: "2025-01-03", Volume: 1000})
			run(2, 482, true)
		})
	}
}

func TestNativeEmptyScanRequiresUnchangedSnapshot(t *testing.T) {
	for _, backend := range []string{"range", "bar_store"} {
		t.Run(backend, func(t *testing.T) {
			db := minuteTestStore(t)
			var store storage.BarStore = db
			if backend == "bar_store" {
				store = struct{ storage.BarStore }{db}
			}
			code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
			cfg := Config{Store: store, Codes: []string{code.Key()}, Minute: true}
			s := minuteTestService(t, cfg)
			now := time.Date(2026, 1, 6, 16, 0, 0, 0, protocol.Location())
			old := []*model.KlineMinute{{Time: "2025-01-03 09:31", Close: 1}, {Time: "2025-01-03 09:33", Close: 3}}
			save := func() {
				t.Helper()
				if err := s.Bars().SaveMinute(code, 2025, "", old); err != nil {
					t.Fatal(err)
				}
			}
			const latest = "2026-01-05 15:00"
			run := func(offset int, want string) {
				t.Helper()
				err := pullMinutes(s, code, now.AddDate(0, 0, offset), func(from string) ([]*model.KlineMinute, error) {
					if from != want {
						t.Fatalf("第 %d 天从 %s 拉取，预期 %s", offset, from, want)
					}
					return []*model.KlineMinute{{Time: latest, Close: 4}}, nil
				}, nil)
				if err != nil {
					t.Fatal(err)
				}
			}
			save()
			run(0, "0001-01-01 00:00")
			s = minuteTestService(t, cfg)
			run(1, latest)
			// 更正不改变末条时间和记录数，仍须重新检查。
			old[0].Close = 2
			save()
			run(2, "2025-01-01 00:00")
			run(3, latest)
			run(7, latest)
			run(9, latest)
			// 服务器历史窗口晚于旧记录时，过期重查也会重拉全部可用分钟。
			run(30, latest)
			old[0].Close = 3
			save()
			run(31, "2025-01-01 00:00")
			rows, err := s.Bars().QueryMinute(code, "2025-01-01 00:00", "2025-12-31 23:59")
			if err != nil || len(rows) != 2 || rows[0].Close != 3 {
				t.Fatal("查空不能改变本地分钟", rows, err)
			}
			if cov, err := s.Bars().QueryMinuteCoverage(code, 2025); err != nil || cov != nil {
				t.Fatal("查空不能认证年度完成", cov, err)
			}
		})
	}
}

func TestFallbackTodayDoesNotCertifyHistory(t *testing.T) {
	for _, start := range []string{"", "20260101"} {
		t.Run("start"+start, func(t *testing.T) {
			s, code := coverageTestService(t, start)
			now := time.Date(2026, 1, 6, 16, 0, 0, 0, protocol.Location())
			today := coverageTestMinutes(t, now)
			for _, row := range today {
				row.Source = ""
			}
			fetch := func(string) ([]*model.KlineMinute, error) { return today, nil }
			days := []tdx.Kline{{Time: "2026-01-06", Volume: 1000}}
			f := &minuteFallback{steps: []MinuteStep{TradeFallback}, days: func(from time.Time) ([]tdx.Kline, error) {
				if from.After(now.AddDate(0, 0, -1)) || start == "" && from.Year() > 2025 {
					t.Fatal("跳过未检查的历史", from)
				}
				return days, nil
			}, trades: testDayTrades(func(time.Time) (protocol.Trades, error) { return fallbackTrades(), nil })}
			if err := pullMinutes(s, code, now, fetch, f); err != nil {
				t.Fatal(err)
			}
			if cov, err := s.Bars().QueryMinuteCoverage(code, 2026); err != nil || cov != nil {
				t.Fatal(cov, err)
			}
			if last, err := s.Bars().LastMinuteTime(code, 2026); err != nil || last != "2026-01-06 15:00" {
				t.Fatal(last, err)
			}
			days = append(days, tdx.Kline{Time: "2026-01-05", Volume: 1000})
			if start == "" {
				days = append(days, tdx.Kline{Time: "2025-12-31", Volume: 1000})
			}
			if err := pullMinutes(s, code, now.AddDate(0, 0, 1), fetch, f); err != nil {
				t.Fatal(err)
			}
			rows, err := s.Bars().QueryMinute(code, "2026-01-05 00:00", "2026-01-05 23:59")
			if err != nil || len(rows) != 241 || start == "" && !hasMinutes(s, code, 2025) {
				t.Fatal("历史没有补齐", len(rows), err)
			}
		})
	}
}
