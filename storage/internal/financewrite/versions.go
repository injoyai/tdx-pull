// Package financewrite 提供内置存储共用的财报追加校验。
package financewrite

import (
	"fmt"

	"github.com/injoyai/tdx-pull/model"
)

// ValidateAppend 在写事务内校验按报告期、版本排序的批次。
// 首版由主键防重。只有更正才读取同期末版，同一批中的后续版本直接比较。
func ValidateAppend(rows []model.FinanceReport, latest func(string) (model.FinanceReport, error)) error {
	for i := range rows {
		r := &rows[i]
		if r.Version == 1 {
			continue
		}
		var prev model.FinanceReport
		if i > 0 && rows[i-1].Period == r.Period {
			prev = rows[i-1]
		} else {
			var err error
			prev, err = latest(r.Period)
			if err != nil {
				return err
			}
		}
		if prev.Version != r.Version-1 || prev.Available > r.Available {
			return fmt.Errorf("财报 %s 无法追加版本 #%d", r.Period, r.Version)
		}
	}
	return nil
}
