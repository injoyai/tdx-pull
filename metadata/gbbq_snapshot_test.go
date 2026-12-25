package metadata

import (
	"testing"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx/v2/protocol"
)

// TestQFQUsesTradingDay 回归 F01 的公开复权入口: 事件在 15:00, 本地日线在 00:00,
// 同一交易日必须按同一阶段处理。前日收盘 10、除权日收盘 9, 每 10 股派 10 元。
func TestQFQUsesTradingDay(t *testing.T) {
	event := time.Date(2026, 11, 20, 15, 0, 0, 0, protocol.Location())
	g, err := NewGbbq([]*model.Gbbq{{Code: "sz.000001", Time: event, Category: 1, C1: 10}})
	if err != nil {
		t.Fatal(err)
	}
	for _, hour := range []int{0, 15} {
		ks := protocol.Klines{
			dayKline(20261119, hour, 10),
			dayKline(20261120, hour, 9),
		}
		out := g.QFQ("sz.000001", ks)
		if out[0].Close != 9 || out[1].Close != 9 {
			t.Fatalf("hour=%d 前复权收盘 = %v, %v; want 9, 9", hour, out[0].Close, out[1].Close)
		}
	}
}

func dayKline(yyyymmdd, hour int, close float64) *protocol.Kline {
	t := time.Date(yyyymmdd/10000, time.Month(yyyymmdd/100%100), yyyymmdd%100, hour, 0, 0, 0, protocol.Location())
	return &protocol.Kline{Time: t, Open: close, High: close, Low: close, Close: close, Last: close}
}

func TestGbbqEventTradingDayAcrossOffsets(t *testing.T) {
	const code = "sz.000001"
	day := time.Date(2026, 12, 14, 0, 0, 0, 0, protocol.Location())
	for _, zone := range []*time.Location{protocol.Location(), time.UTC, time.FixedZone("UTC-08", -8*3600)} {
		t.Run(zone.String(), func(t *testing.T) {
			event := day.Add(15 * time.Hour).In(zone)
			g, err := NewGbbq([]*model.Gbbq{
				{Code: code, Time: event, Category: 5, C3: 30000},
				{Code: code, Time: event, Category: 1, C1: 10},
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := g.GetEquity(code, day.Add(-time.Nanosecond)); got != nil {
				t.Errorf("equity before midnight: %+v", got)
			}
			if got := g.GetEquity(code, day.UTC()); got == nil || got.Float != 30000 || got.Time != event {
				t.Errorf("equity at midnight: %+v", got)
			}
			events := g.GetXRXDMap(code)
			if got := events["2026-12-14"]; len(events) != 1 || got == nil || got.Time != event {
				t.Errorf("wrong event date or timestamp: %v", events)
			}
		})
	}
}

func TestHistoricalEquityAndSnapshotOwnership(t *testing.T) {
	day := time.Date(2026, 1, 5, 15, 0, 0, 0, protocol.Location())
	old := &model.Gbbq{Code: "sz.000001", Time: day.AddDate(0, 0, -1), Category: 5, C3: 100, C4: 200}
	newer := &model.Gbbq{Code: "sz.000001", Time: day, Category: 5, C3: 300, C4: 400}
	g, err := NewGbbq([]*model.Gbbq{newer, old})
	if err != nil {
		t.Fatal(err)
	}
	old.C3 = 999
	g.All()["sz.000001"][0].C3 = 888
	midnight := day.Add(-15 * time.Hour)
	for _, tc := range []struct {
		at   time.Time
		want int64
	}{
		{day.AddDate(0, 0, -2), 0}, {day.AddDate(0, 0, -1), 100},
		{midnight.Add(-time.Minute), 100}, {midnight.Add(-time.Minute).UTC(), 100},
		{midnight, 300}, {midnight.UTC(), 300}, {midnight.Add(9*time.Hour + 30*time.Minute), 300},
		{day, 300}, {midnight.AddDate(0, 0, 1), 300},
	} {
		e := g.GetEquity("sz/stock.000001", tc.at)
		rate, available := g.Turnover("sz/stock.000001", tc.at, 3)
		if tc.want == 0 {
			if e != nil || available || rate != 0 {
				t.Fatal(tc, e, rate, available)
			}
			continue
		}
		if e == nil || e.Float != tc.want || !available || rate != 300/float64(tc.want) {
			t.Fatal(tc, e, rate, available)
		}
	}
	if v, ok := g.Turnover("sz.000001", day.AddDate(0, 0, -2), 0); ok || v != 0 {
		t.Fatal("missing equity reported as available")
	}
	if v, ok := g.Turnover("sz.000001", day, 0); !ok || v != 0 {
		t.Fatal("actual zero turnover lost")
	}
	for _, bad := range [][]*model.Gbbq{{nil}, {{Code: "invalid", Time: day}}, {{Code: "sz.000001"}}} {
		if _, err := NewGbbq(bad); err == nil {
			t.Fatal("accepted invalid event", bad)
		}
	}
}

func TestGbbqCodeForms(t *testing.T) {
	at := time.Date(2026, 10, 19, 0, 0, 0, 0, protocol.Location())
	g, err := NewGbbq([]*model.Gbbq{
		{Code: "sz.000001", Time: at, Category: 5, C3: 100, C4: 200},
		{Code: "sz.000001", Time: at, Category: 1, C1: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{"000001", "sz.000001", "sz/stock.000001", "SZ000001", "Sz.000001", "SZ/Stock.000001"} {
		if got := g.GetEquity(code, at); got == nil || got.Float != 100 {
			t.Fatalf("%s: %+v", code, got)
		}
		if got := g.GetXRXDs(code); len(got) != 1 {
			t.Fatalf("%s: %+v", code, got)
		}
	}
	for _, code := range []string{"hk.00001", "invalid", "", "000001.SZ", "00001", "sz/index.000001", "sh/stock.600000"} {
		if got := g.GetEquity(code, at); got != nil {
			t.Fatalf("unexpected equity for %q: %+v", code, got)
		}
		if got := g.GetXRXDs(code); got == nil || len(got) != 0 {
			t.Fatalf("expected empty events for %q: %#v", code, got)
		}
	}
}
