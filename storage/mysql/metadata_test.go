package mysql

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage/internal/financetest"
	"github.com/injoyai/tdx/v2/protocol"
)

func TestCodeSnapshots(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	at := time.Date(2026, 1, 5, 3, 4, 5, 123, time.UTC)
	scope := []protocol.Exchange{protocol.ExchangeSH, protocol.ExchangeSZ}
	sh := model.CodeSnapshot{Exchanges: scope[:1], FetchedAt: at}
	for i := range batchSize + 1 {
		sh.Rows = append(sh.Rows, &model.CodeModel{Exchange: "sh", Code: fmt.Sprintf("600%03d", i), Name: "测试证券", Decimal: 2, Multiple: 100, LastPrice: 10.123})
	}
	must(t, s.ReplaceCodes(ctx, sh))
	got, err := s.LoadCodes(ctx, scope)
	must(t, err)
	if !got.FetchedAt.IsZero() || !reflect.DeepEqual(got.Rows, sh.Rows) {
		t.Fatal("批量记录或缺失市场的刷新时间不正确")
	}
	sz := model.CodeSnapshot{Exchanges: scope[1:], FetchedAt: at.Add(time.Hour), Rows: []*model.CodeModel{{Exchange: "sz", Code: "000001"}}}
	must(t, s.ReplaceCodes(ctx, sz))
	got, err = s.LoadCodes(ctx, scope)
	must(t, err)
	if got.FetchedAt != at || len(got.Rows) != len(sh.Rows)+1 {
		t.Fatal(got.FetchedAt, len(got.Rows))
	}
	sh.Rows = nil
	sh.FetchedAt = at.Add(2 * time.Hour)
	must(t, s.ReplaceCodes(ctx, sh))
	got, err = s.LoadCodes(ctx, scope)
	must(t, err)
	if !got.FetchedAt.Equal(sz.FetchedAt) || !reflect.DeepEqual(got.Rows, sz.Rows) {
		t.Fatal("空快照越界")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if !errors.Is(s.ReplaceCodes(cancelled, sz), context.Canceled) {
		t.Fatal("忽略取消")
	}
	failInsert(t, s, "refresh")
	sz.Rows = nil
	sz.FetchedAt = at
	if s.ReplaceCodes(ctx, sz) == nil {
		t.Fatal("应当写入失败")
	}
	after, err := s.LoadCodes(ctx, scope)
	must(t, err)
	if !reflect.DeepEqual(after, got) {
		t.Fatal("刷新失败未回滚")
	}
}

func TestGbbqSnapshots(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	at := time.Date(2026, 1, 5, 15, 0, 0, 123, protocol.Location())
	snap := model.GbbqSnapshot{FetchedAt: at.UTC()}
	for i := range batchSize + 1 {
		key := fmt.Sprintf("sh.600%03d", i)
		snap.Codes = append(snap.Codes, key)
		snap.Rows = append(snap.Rows, &model.Gbbq{Code: key, Time: at, Category: 5, C1: 1.25, C2: 3, C3: 4, C4: 5})
	}
	snap.Rows = append(snap.Rows, &model.Gbbq{Code: snap.Codes[batchSize], Time: at, Category: 1, C1: 2})
	must(t, s.ReplaceGbbq(ctx, snap))
	got, err := s.LoadGbbq(ctx, snap.Codes)
	must(t, err)
	if !reflect.DeepEqual(snap, got) {
		t.Fatal("事件批次、同日顺序或时间不匹配")
	}
	clearOne := model.GbbqSnapshot{Codes: snap.Codes[:1], FetchedAt: at.Add(time.Hour)}
	must(t, s.ReplaceGbbq(ctx, clearOne))
	got, err = s.LoadGbbq(ctx, snap.Codes)
	must(t, err)
	if !reflect.DeepEqual(got.Rows, snap.Rows[1:]) || got.FetchedAt != snap.FetchedAt {
		t.Fatal("事件删除范围或刷新时间不符")
	}
	failInsert(t, s, "refresh")
	if s.ReplaceGbbq(ctx, snap) == nil {
		t.Fatal("刷新时间写入应失败")
	}
	after, err := s.LoadGbbq(ctx, snap.Codes)
	must(t, err)
	if !reflect.DeepEqual(after, got) {
		t.Fatal("事件未回滚")
	}
}

func TestCalendar(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	snap := model.WorkdaySnapshot{Market: protocol.MarketSH, Source: "fixture", From: "2026-01-01", Through: "2026-01-03", Dates: []string{"2026-01-02", "2026-01-03"}, FetchedAt: time.Now().UTC()}
	must(t, s.SaveWorkdays(ctx, snap))
	snap.From, snap.Through, snap.Dates = "2026-01-04", "2026-01-06", []string{"2026-01-05"}
	must(t, s.SaveWorkdays(ctx, snap))
	snap.From, snap.Through, snap.Dates = "2026-01-03", "2026-01-04", nil
	snap.FetchedAt = snap.FetchedAt.Add(time.Hour)
	must(t, s.SaveWorkdays(ctx, snap))
	got, err := s.LoadWorkdays(ctx, snap.Market)
	must(t, err)
	if got.From != "2026-01-01" || got.Through != "2026-01-06" || got.FetchedAt != snap.FetchedAt || !reflect.DeepEqual(got.Dates, []string{"2026-01-02", "2026-01-05"}) {
		t.Fatal(got)
	}
	bad := snap
	bad.Source = "other"
	if s.SaveWorkdays(ctx, bad) == nil {
		t.Fatal("接受不同来源")
	}
	bad = snap
	bad.From, bad.Through = "2026-01-08", "2026-01-09"
	if s.SaveWorkdays(ctx, bad) == nil {
		t.Fatal("接受不相接区间")
	}
	failInsert(t, s, "calendar")
	snap.From = "2026-01-01"
	if s.SaveWorkdays(ctx, snap) == nil {
		t.Fatal("日历更新应失败")
	}
	after, err := s.LoadWorkdays(ctx, snap.Market)
	must(t, err)
	if !reflect.DeepEqual(after, got) {
		t.Fatal("日历未回滚")
	}
}

func TestFinanceSnapshots(t *testing.T) {
	s, _ := testStore(t)
	financetest.Run(t, s, func() { failInsert(t, s, "refresh") })
}

func TestFinanceHistory(t *testing.T) {
	s, _ := testStore(t)
	financetest.History(t, s, func() { failInsert(t, s, "refresh") })
}
