package financetest

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage"
)

// History 在每个后端使用同一批记录检查版本、按日更新和刷新失败后的回滚。
func History(t *testing.T, s storage.FinanceStore, failRefresh func()) {
	t.Helper()
	ctx := t.Context()
	const code = "sz.000001"
	at := time.Date(2025, 5, 5, 1, 0, 0, 123, time.UTC)
	r := model.FinanceReport{Version: 1, Period: "2024-12-31", Announce: "2025-04-10", Observed: "2025-05-05", Available: "2025-04-10"}
	r.Revenue = 360
	h := model.FinanceHistory{Code: code, FetchedAt: at, Reports: []model.FinanceReport{r}}
	for j := range 501 {
		date := at.AddDate(0, 0, -500+j).Format(time.DateOnly)
		h.Days = append(h.Days, model.FinanceDay{Time: date, DividendYield: new(float64)})
	}
	read := func(want model.FinanceHistory) {
		t.Helper()
		got, err := s.LoadFinanceHistory(ctx, code, "", "")
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("reports=%d days=%d at=%v err=%v", len(got.Reports), len(got.Days), got.FetchedAt, err)
		}
	}
	if got, err := s.LastFinanceDay(ctx, code); err != nil || got != "" {
		t.Fatal(got, err)
	}
	if err := s.SaveFinanceHistory(ctx, time.Time{}, h); err != nil {
		t.Fatal(err)
	}
	read(h)
	if got, err := s.LastFinanceDay(ctx, code); err != nil || got != h.Days[500].Time {
		t.Fatal(got, err)
	}
	if err := s.SaveFinanceHistory(ctx, time.Time{}, h); !errors.Is(err, storage.ErrFinanceChanged) {
		t.Fatal(err)
	}
	if err := s.SaveFinanceHistory(ctx, at, model.FinanceHistory{Code: code}); err != nil {
		t.Fatal(err)
	}
	read(h)
	rev := r
	rev.Version = 2
	rev.Available = "2025-05-06"
	rev.Observed = rev.Available
	rev.Revenue = 380
	fresh := model.FinanceHistory{Code: code, FetchedAt: at.AddDate(0, 0, 1), Reports: []model.FinanceReport{rev}, Days: []model.FinanceDay{{Time: h.Days[101].Time}}}
	for _, invalid := range []model.FinanceReport{
		{Period: r.Period, Version: 2, Observed: "2025-04-09", Available: "2025-04-09"},
		{Period: r.Period, Version: 3, Observed: rev.Observed, Available: rev.Available},
		{Period: "2025-03-31", Version: 2, Observed: rev.Observed, Available: rev.Available},
	} {
		bad := fresh
		bad.Reports = []model.FinanceReport{invalid}
		if err := s.SaveFinanceHistory(ctx, at, bad); err == nil {
			t.Fatalf("允许无效追加 %s #%d %s", invalid.Period, invalid.Version, invalid.Available)
		}
		read(h)
	}
	if err := s.SaveFinanceHistory(ctx, at, fresh); err != nil {
		t.Fatal(err)
	}
	h.FetchedAt = fresh.FetchedAt
	h.Reports = append(h.Reports, rev)
	h.Days[101] = fresh.Days[0]
	read(h)
	rangeRows, err := s.LoadFinanceHistory(ctx, code, h.Days[100].Time, h.Days[101].Time)
	if err != nil || !reflect.DeepEqual(rangeRows.Days, h.Days[100:102]) || len(rangeRows.Reports) != 2 {
		t.Fatal(len(rangeRows.Days), err)
	}
	if _, err := s.LoadFinanceHistory(ctx, code, "2025-05-10", "2025-05-09"); err == nil {
		t.Fatal("accepted reversed range")
	}
	if other, err := s.LoadFinanceHistory(ctx, "sh.600000", "", ""); err != nil || !other.FetchedAt.IsZero() || len(other.Days)+len(other.Reports) != 0 {
		t.Fatal(other, err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	fresh.FetchedAt = fresh.FetchedAt.AddDate(0, 0, 1)
	fresh.Reports[0].Version = 3
	fresh.Reports[0].Revenue = 400
	fresh.Days[0].Time = "2025-05-07"
	if err := s.SaveFinanceHistory(cancelCtx, h.FetchedAt, fresh); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	failRefresh()
	if err := s.SaveFinanceHistory(ctx, h.FetchedAt, fresh); err == nil {
		t.Fatal("刷新失败未回滚")
	}
	read(h)
}
