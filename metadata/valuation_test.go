package metadata

import (
	"reflect"
	"testing"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx/v2/lib/finance"
	"github.com/injoyai/tdx/v2/protocol"
)

func TestReportChanges(t *testing.T) {
	r := model.FinanceReport{Period: "2023-12-31"}
	first, err := ReportChanges(nil, []model.FinanceReport{r, r}, "2024-04-01")
	if err != nil || len(first) != 1 || first[0].Available != "2024-04-01" || first[0].Version != 1 {
		t.Fatal(first, err)
	}
	r.Announce = "2024-03-31"
	if _, err := ReportChanges(nil, []model.FinanceReport{r, first[0]}, "2024-04-01"); err == nil {
		t.Fatal("接受同期冲突记录")
	}
	rev, err := ReportChanges(first, []model.FinanceReport{r}, "2024-05-01")
	if err != nil || len(rev) != 1 || rev[0].Available != "2024-05-01" || rev[0].Version != 2 {
		t.Fatal(rev, err)
	}
	rev[0].ParentProfitTTM = 55
	h := model.FinanceHistory{Code: "sz.000001", FetchedAt: time.Now(), Reports: append(first, rev...)}
	days, err := FinanceDays(h, []*model.KlineDay{{Time: "2024-05-01"}, {Time: "2024-05-06"}}, nil, nil, nil)
	if err != nil || len(days) != 2 || days[0].Version != 1 || days[1].Version != 2 || days[0].ProfitTTM != nil || *days[1].ProfitTTM != 55 {
		t.Fatal(days, err)
	}
}

func TestFinanceDays(t *testing.T) {
	const code = "sz.000001"
	reports, err := ReportChanges(nil, []model.FinanceReport{
		{Period: "2023-03-31", Announce: "2023-04-20", Financials: finance.Financials{ParentNetProfit: 20, Revenue: 100, OperatingCashFlow: 30, EPS: 1}},
		{Period: "2023-12-31", Announce: "2024-04-20", Financials: finance.Financials{ParentNetProfit: 100, Revenue: 500, OperatingCashFlow: 120}},
		{Period: "2024-03-31", Announce: "2024-04-29", Financials: finance.Financials{ParentNetProfit: 40, Revenue: 200, OperatingCashFlow: 60, EPS: 1.5, ParentEquity: 300}},
	}, "2024-05-10")
	if err != nil {
		t.Fatal(err)
	}
	h := model.FinanceHistory{Code: code, Reports: reports, FetchedAt: time.Now()}
	equity, err := NewGbbq([]*model.Gbbq{
		{Time: time.Date(2024, 5, 6, 0, 0, 0, 0, protocol.Location()), Code: code, Category: 5, C3: 100, C4: 200},
		{Time: time.Date(2024, 5, 9, 0, 0, 0, 0, protocol.Location()), Code: code, Category: 5, C3: 200, C4: 400},
	})
	if err != nil {
		t.Fatal(err)
	}
	bars := []*model.KlineDay{{Time: "2024-04-29", Close: 6}, {Time: "2024-05-06", Close: 6, Volume: 5}, {Time: "2024-05-07", Close: 6}}
	stat := &protocol.TdxStat{Market: protocol.ExchangeSZ.Uint8(), Code: "000001", Date: "20240507", Fields: make([]string, 11), PETTM: 8, PEStatic: 9}
	stat.Fields[3], stat.Fields[9], stat.Fields[10] = "8", "9", "0"
	gp := []finance.StockRecord{{Code: code, Series: finance.GP, Type: 16, Date: "2024-05-07", Value1: 1500}, {Code: code, Series: finance.GP, Type: 21, Date: "2024-05-07", Value1: 3}}
	days, err := FinanceDays(h, bars, gp, stat, equity)
	if err != nil || len(days) != 3 {
		t.Fatal(days, err)
	}
	if days[0].MarketCap != nil || days[0].Period != "2023-12-31" {
		t.Fatal("使用了未来的股本或财报")
	}
	d := days[1]
	if *d.ProfitTTM != 120 || *d.RevenueTTM != 600 || *d.CashFlowTTM != 150 || *d.EPSYoY != 50 || *d.MarketCap != 1200 || *d.FloatCap != 600 || *d.Turnover != 5 || *d.PETTM != 10 || *d.PEStatic != 12 || *d.PB != 4 || *d.PS != 2 || *d.PCF != 8 {
		t.Fatalf("%+v", d)
	}
	d = days[2]
	if *d.MarketCap != 1500 || *d.PETTM != 8 || *d.PEStatic != 9 || *d.DividendYield != 0 || d.DividendSource != "tdx" || d.PETTMSource != "tdx" || d.MarketCapSource != "gp" {
		t.Fatalf("%+v", d)
	}
	h.Days = days
	got, err := FinanceDays(h, bars, nil, nil, equity)
	if err != nil || !reflect.DeepEqual(got, days) {
		t.Fatal("来源缺失时丢失原始指标", err)
	}
	got, err = FinanceDays(h, nil, gp, nil, nil)
	if err != nil || !reflect.DeepEqual(got, days) {
		t.Fatal("缺少日线和股本时丢失已有指标", err)
	}
	t.Run("equity correction", func(t *testing.T) {
		corrected, err := NewGbbq([]*model.Gbbq{
			{Time: time.Date(2024, 5, 6, 0, 0, 0, 0, protocol.Location()), Code: code, Category: 5, C3: 200, C4: 400},
		})
		if err != nil {
			t.Fatal(err)
		}
		missing, err := FinanceDays(h, nil, nil, nil, corrected)
		if err != nil || len(missing) != len(days) {
			t.Fatal(missing, err)
		}
		d := missing[1]
		if *d.Shares != 400 || *d.FloatShares != 200 || d.MarketCap != nil || d.MarketCapSource != "" ||
			d.FloatCap != nil || d.Turnover != nil || d.PETTM != nil || d.PEStatic != nil || d.PB != nil || d.PS != nil || d.PCF != nil {
			t.Fatalf("更正股本后仍使用旧计算值 %+v", d)
		}
		d = missing[2]
		if *d.MarketCap != 1500 || *d.PETTM != 8 || *d.PEStatic != 9 || *d.DividendYield != 0 || d.FloatCap != nil || d.Turnover != nil {
			t.Fatalf("原始指标和计算值未分开处理 %+v", d)
		}
		history := h
		history.Days = missing
		restored, err := FinanceDays(history, bars, nil, nil, corrected)
		if err != nil || len(restored) != len(days) {
			t.Fatal(restored, err)
		}
		d = restored[1]
		if *d.MarketCap != 2400 || *d.FloatCap != 1200 || *d.Turnover != 2.5 || *d.PETTM != 20 {
			t.Fatalf("日线补齐后未按新股本重算 %+v", d)
		}
	})
	got, err = FinanceDays(model.FinanceHistory{Code: code}, bars, nil, nil, nil)
	if err != nil || len(got) != 0 {
		t.Fatal("空数据推进每日基本面", err)
	}
}
