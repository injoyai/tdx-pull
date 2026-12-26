package model

import (
	"fmt"
	"time"

	"github.com/injoyai/tdx/v2/lib/finance"
	"github.com/injoyai/tdx/v2/protocol"
)

// FinanceReport 保存一个报告期的一次观察版本。日期沿用 YYYY-MM-DD。
// 首版按公告日生效，更正不得早于观察日。Available 当天不用于收盘估值。
type FinanceReport struct {
	Period, Announce, Observed, Available string
	Version                               int
	finance.Financials
}

// FinanceDay 是单日可见的财务指标。金额为元，股数为股，百分比为百分点。
// 缺失值为 nil。Source 记录实际采用的来源，空字符串表示没有对应值。
type FinanceDay struct {
	Time                                                         string
	Period                                                       string
	Version                                                      int
	Shares, FloatShares                                          *int64
	MarketCap, FloatCap, Turnover, DividendYield                 *float64
	ProfitTTM, RevenueTTM, CashFlowTTM, EPSYoY                   *float64
	PETTM, PEStatic, PB, PS, PCF                                 *float64
	MarketCapSource, DividendSource, PETTMSource, PEStaticSource string
}

// FinanceHistory 按规范完整代码隔离。写入时 Reports 只包含要追加的版本。
type FinanceHistory struct {
	Code      string
	Reports   []FinanceReport
	Days      []FinanceDay
	FetchedAt time.Time
}

// ValidateFinanceCode 仅接受 SDK 财报包支持的规范股票代码。
func ValidateFinanceCode(code string) error {
	key, err := StandardCode(code)
	if err != nil {
		return err
	}
	if key != code || !protocol.IsStock(code) {
		return fmt.Errorf("model: 财务历史不支持 %q", code)
	}
	return nil
}

func (h FinanceHistory) Validate() error {
	if err := ValidateFinanceCode(h.Code); err != nil {
		return err
	}
	if h.FetchedAt.IsZero() && (len(h.Reports) > 0 || len(h.Days) > 0) {
		return fmt.Errorf("model: 财务历史缺少刷新时间")
	}
	for j, r := range h.Reports {
		if err := ValidateSourceTime(r.Period, time.DateOnly); err != nil {
			return err
		}
		if err := ValidateSourceTime(r.Observed, time.DateOnly); err != nil {
			return err
		}
		if err := ValidateSourceTime(r.Available, time.DateOnly); err != nil {
			return err
		}
		if r.Announce != "" {
			if err := ValidateSourceTime(r.Announce, time.DateOnly); err != nil {
				return err
			}
		}
		if r.Version < 1 || r.Available < r.Period || r.Available < r.Announce || (r.Version > 1 || r.Announce == "") && r.Available < r.Observed {
			return fmt.Errorf("model: 无效财报版本 %s #%d", r.Period, r.Version)
		}
		if j > 0 {
			prev := &h.Reports[j-1]
			if prev.Period > r.Period || (prev.Period == r.Period && (prev.Version >= r.Version || prev.Available > r.Available)) {
				return fmt.Errorf("model: 财报版本顺序错误 %s", r.Period)
			}
		}
	}
	for j, d := range h.Days {
		if err := ValidateSourceTime(d.Time, time.DateOnly); err != nil {
			return err
		}
		if j > 0 && h.Days[j-1].Time >= d.Time {
			return fmt.Errorf("model: 每日基本面日期重复或乱序 %s", d.Time)
		}
		if d.Period != "" {
			if err := ValidateSourceTime(d.Period, time.DateOnly); err != nil {
				return err
			}
		}
		if (d.Period == "" && d.Version != 0) || (d.Period != "" && (d.Version < 1 || d.Period >= d.Time)) {
			return fmt.Errorf("model: 每日基本面财报版本错误 %s", d.Time)
		}
	}
	return nil
}
