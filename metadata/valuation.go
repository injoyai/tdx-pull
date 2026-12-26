package metadata

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx/v2/lib/finance"
	"github.com/injoyai/tdx/v2/protocol"
)

// ReportChanges 只追加具名财务字段或公告日发生变化的报告。一次读取中
// 同期多条不同记录没有先后依据，不能擅自指定哪一条是更正。
func ReportChanges(history, incoming []model.FinanceReport, observed string) ([]model.FinanceReport, error) {
	if err := model.ValidateSourceTime(observed, time.DateOnly); err != nil {
		return nil, err
	}
	latest := make(map[string]*model.FinanceReport)
	for j := range history {
		r := &history[j]
		if prev := latest[r.Period]; prev == nil || prev.Version < r.Version {
			latest[r.Period] = r
		}
	}
	var changes []model.FinanceReport
	seen := make(map[string]*model.FinanceReport)
	for j := range incoming {
		r := incoming[j]
		if prev := seen[r.Period]; prev != nil {
			if prev.Announce != r.Announce || prev.Financials != r.Financials {
				return nil, fmt.Errorf("财报 %s 同期内容冲突", r.Period)
			}
			continue
		}
		seen[r.Period] = &incoming[j]
		r.Observed, r.Available, r.Version = observed, r.Announce, 1
		// 缺失或明显早于报告期的公告日不能用于回填当时的估值。
		if r.Available < r.Period {
			r.Available = observed
		}
		if prev := latest[r.Period]; prev != nil {
			if r.Financials == prev.Financials && r.Announce == prev.Announce {
				continue
			}
			r.Version = prev.Version + 1
			r.Available = max(r.Available, observed, prev.Available)
		}
		changes = append(changes, r)
	}
	slices.SortFunc(changes, func(a, b model.FinanceReport) int { return cmp.Compare(a.Period, b.Period) })
	return changes, nil
}

func ratio(cap, amount *float64) *float64 {
	if cap == nil || amount == nil || *amount == 0 {
		return nil
	}
	v := *cap / *amount
	return &v
}

// 原始报表的零也可能是未披露，不能把缺失的累计值当零参与跨期相减。
func rolling(annual, current, prior float64) *float64 {
	if annual == 0 || current == 0 || prior == 0 {
		return nil
	}
	v := annual + current - prior
	return &v
}

func applyReports(d *model.FinanceDay, latest, year *model.FinanceReport, known map[string]*model.FinanceReport) {
	if latest == nil {
		return
	}
	d.Period, d.Version = latest.Period, latest.Version
	if year != nil {
		d.PEStatic = ratio(d.MarketCap, &year.ParentNetProfit)
	}
	d.PB = ratio(d.MarketCap, &latest.ParentEquity)
	if latest.ParentProfitTTM != 0 {
		d.ProfitTTM = &latest.ParentProfitTTM
	}
	end, _ := time.Parse(time.DateOnly, latest.Period)
	prior := end.AddDate(-1, 0, 0).Format(time.DateOnly)
	prev := known[prior]
	if prev != nil && prev.EPS != 0 {
		growth := (latest.EPS - prev.EPS) / math.Abs(prev.EPS) * 100
		d.EPSYoY = &growth
	}
	if latest.Period[5:] == "12-31" {
		if latest.ParentNetProfit != 0 {
			d.ProfitTTM = &latest.ParentNetProfit
		}
		d.RevenueTTM, d.CashFlowTTM = &latest.Revenue, &latest.OperatingCashFlow
	} else if annual := known[prior[:4]+"-12-31"]; annual != nil && prev != nil {
		if profit := rolling(annual.ParentNetProfit, latest.ParentNetProfit, prev.ParentNetProfit); profit != nil {
			d.ProfitTTM = profit
		}
		d.RevenueTTM = rolling(annual.Revenue, latest.Revenue, prev.Revenue)
		d.CashFlowTTM = rolling(annual.OperatingCashFlow, latest.OperatingCashFlow, prev.OperatingCashFlow)
	}
	d.PETTM = ratio(d.MarketCap, d.ProfitTTM)
	d.PS = ratio(d.MarketCap, d.RevenueTTM)
	d.PCF = ratio(d.MarketCap, d.CashFlowTTM)
	if d.PETTM != nil {
		d.PETTMSource = "calculated"
	}
	if d.PEStatic != nil {
		d.PEStaticSource = "calculated"
	}
}

// FinanceDays 使用交易日之前已可见的财报。输入应为单只股票、同一区间的资料。
// 按日期合并区间内的存量指标、日线、证券包和盘后统计。
func FinanceDays(history model.FinanceHistory, bars []*model.KlineDay, stocks []finance.StockRecord, stat *protocol.TdxStat, equity *Gbbq) ([]model.FinanceDay, error) {
	if err := history.Validate(); err != nil {
		return nil, err
	}
	if err := model.ValidateDays("", bars); err != nil {
		return nil, err
	}
	byDate := map[string]*model.KlineDay{}
	days := map[string]*model.FinanceDay{}
	get := func(date string) *model.FinanceDay {
		if days[date] == nil {
			days[date] = &model.FinanceDay{Time: date}
		}
		return days[date]
	}
	for _, bar := range bars {
		byDate[bar.Time] = bar
		get(bar.Time)
	}
	for _, r := range stocks {
		if r.Code != history.Code {
			return nil, fmt.Errorf("股票指标归属错误 %s", r.Code)
		}
		if r.Date == "" {
			continue
		}
		if v, ok := r.MarketCap(); ok && v > 0 {
			d := get(r.Date)
			if d.MarketCap != nil && *d.MarketCap != v {
				return nil, fmt.Errorf("%s 总市值冲突", r.Date)
			}
			d.MarketCap, d.MarketCapSource = &v, "gp"
		}
		if v, ok := r.DividendYield(); ok {
			d := get(r.Date)
			if d.DividendYield != nil && *d.DividendYield != v {
				return nil, fmt.Errorf("%s 股息率冲突", r.Date)
			}
			d.DividendYield, d.DividendSource = &v, "gp"
		}
	}
	var statDay string
	if stat != nil {
		i := protocol.Instrument{Exchange: protocol.Exchange(stat.Market), Code: stat.Code}
		at, err := time.Parse("20060102", stat.Date)
		if err != nil || i.QueryCode() != history.Code || len(stat.Fields) < 11 {
			return nil, fmt.Errorf("盘后统计无效 %s", stat.Code)
		}
		statDay = at.Format(time.DateOnly)
		if stat.Fields[3] != "" || stat.Fields[9] != "" || stat.Fields[10] != "" {
			get(statDay)
		}
	}
	for _, old := range history.Days {
		// 补入财报时，即使本次没有返回当天的行情，也可用已存市值重算估值。
		d := get(old.Time)
		// 本次只有部分来源时，保留同日已知的股本与量价指标。
		d.Shares, d.FloatShares = old.Shares, old.FloatShares
		d.FloatCap, d.Turnover = old.FloatCap, old.Turnover
		if d.MarketCap == nil {
			d.MarketCap, d.MarketCapSource = old.MarketCap, old.MarketCapSource
		}
		if d.DividendYield == nil || old.DividendSource == "tdx" {
			d.DividendYield, d.DividendSource = old.DividendYield, old.DividendSource
		}
		if old.PETTMSource == "tdx" {
			d.PETTM, d.PETTMSource = old.PETTM, "tdx"
		}
		if old.PEStaticSource == "tdx" {
			d.PEStatic, d.PEStaticSource = old.PEStatic, "tdx"
		}
	}
	reports := make([]*model.FinanceReport, len(history.Reports))
	for j := range history.Reports {
		reports[j] = &history.Reports[j]
	}
	slices.SortFunc(reports, func(a, b *model.FinanceReport) int {
		return cmp.Or(cmp.Compare(a.Available, b.Available), cmp.Compare(a.Version, b.Version))
	})
	var latest, annual *model.FinanceReport
	known := map[string]*model.FinanceReport{}
	result := make([]model.FinanceDay, 0, len(days))
	for _, date := range slices.Sorted(maps.Keys(days)) {
		d := days[date]
		at, err := time.ParseInLocation(time.DateOnly, date, protocol.Location())
		if err != nil {
			return nil, err
		}
		for len(reports) > 0 && reports[0].Available < date {
			r := reports[0]
			reports = reports[1:]
			known[r.Period] = r
			if latest == nil || r.Period >= latest.Period {
				latest = r
			}
			if r.Period[5:] == "12-31" && (annual == nil || r.Period >= annual.Period) {
				annual = r
			}
		}
		if equity != nil {
			if e := equity.GetEquity(history.Code, at); e != nil {
				// 股本更正只使依赖它的计算值失效。下方有日线时会立即重算。
				if e.Total > 0 {
					if d.MarketCapSource == "calculated" && (d.Shares == nil || *d.Shares != e.Total) {
						d.MarketCap, d.MarketCapSource = nil, ""
					}
					d.Shares = &e.Total
				}
				if e.Float > 0 {
					if d.FloatShares == nil || *d.FloatShares != e.Float {
						d.FloatCap, d.Turnover = nil, nil
					}
					d.FloatShares = &e.Float
				}
			}
		}
		if b := byDate[date]; b != nil && b.Close > 0 {
			if d.Shares != nil && d.MarketCapSource != "gp" {
				v := float64(*d.Shares) * b.Close
				d.MarketCap, d.MarketCapSource = &v, "calculated"
			}
			if d.FloatShares != nil && *d.FloatShares > 0 {
				e := protocol.Equity{Float: *d.FloatShares}
				cap, turn := float64(e.Float)*b.Close, e.Turnover(b.Volume)
				d.FloatCap, d.Turnover = &cap, &turn
			}
		}
		pe, static := d.PETTM, d.PEStatic
		applyReports(d, latest, annual, known)
		if date == statDay {
			if stat.Fields[3] != "" {
				pe = &stat.PETTM
			}
			if stat.Fields[9] != "" {
				static = &stat.PEStatic
			}
			if stat.Fields[10] != "" {
				d.DividendYield, d.DividendSource = &stat.DivYield, "tdx"
			}
		}
		if pe != nil {
			d.PETTM, d.PETTMSource = pe, "tdx"
		}
		if static != nil {
			d.PEStatic, d.PEStaticSource = static, "tdx"
		}
		if *d != (model.FinanceDay{Time: date}) {
			result = append(result, *d)
		}
	}
	return result, nil
}
