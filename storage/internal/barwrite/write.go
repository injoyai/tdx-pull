// Package barwrite 保存与数据库无关的尾部替换、快照比较和分钟核验规则。
package barwrite

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage"
	"github.com/injoyai/tdx/v2/protocol"
)

func ValidateDays(from string, previous *model.KlineDay, rows []*model.KlineDay, check bool) error {
	if err := model.ValidateDays(from, rows); err != nil || !check {
		return err
	}
	if previous != nil {
		if err := model.ValidateSourceTime(previous.Time, time.DateOnly); err != nil {
			return err
		}
		if from < previous.Time {
			return fmt.Errorf("storage: 日线替换起点 %s 早于快照末日 %s", from, previous.Time)
		}
	}
	for _, k := range rows {
		if k.Time < from {
			return fmt.Errorf("storage: 日线 %s 早于替换起点 %s", k.Time, from)
		}
	}
	return nil
}

func ValidateDayRange(b storage.DayRange) error {
	if b.From == "" || b.Through == "" {
		return errors.New("storage: 日线回补须指定起止日期")
	}
	if err := model.ValidateTimeRange(b.From, b.Through, time.DateOnly); err != nil {
		return err
	}
	if err := model.ValidateDays(b.From, b.Rows); err != nil {
		return err
	}
	seen := make(map[string]bool, len(b.Rows))
	for _, k := range b.Rows {
		if k.Time < b.From || k.Time > b.Through || seen[k.Time] {
			return fmt.Errorf("storage: 日线 %s 越界或重复", k.Time)
		}
		seen[k.Time] = true
	}
	return nil
}

// DayReplacements 只返回同日有新记录的旧键，避免删除响应遗漏的交易日。
func DayReplacements(b storage.DayRange, actual []*model.KlineDay) ([]string, error) {
	if !slices.EqualFunc(actual, b.Previous, func(a, b *model.KlineDay) bool { return reflect.DeepEqual(a, b) }) {
		return nil, storage.ErrDayRangeChanged
	}
	existing := make(map[string]bool, len(actual))
	for _, k := range actual {
		existing[k.Time] = true
	}
	var keys []string
	for _, k := range b.Rows {
		if existing[k.Time] {
			keys = append(keys, k.Time)
		}
	}
	return keys, nil
}

func ValidateMinutes(year int, b storage.MinuteRange, check bool) error {
	if err := model.ValidateMinutes(year, b.From, b.Rows); err != nil {
		return err
	}
	first := fmt.Sprintf("%04d-01-01 00:00", year)
	next := fmt.Sprintf("%04d-01-01 00:00", year+1)
	if check {
		if err := model.ValidateTimeRange(b.From, b.Before, protocol.TimeLayout); err != nil {
			return err
		}
		if b.From < first || b.Before <= b.From || year < 9999 && b.Before > next {
			return errors.New("storage: 分钟替换区间超出年份")
		}
		if err := model.ValidateMinutes(year, b.From, b.Previous); err != nil {
			return err
		}
		for _, rows := range [][]*model.KlineMinute{b.Previous, b.Rows} {
			for _, k := range rows {
				if k.Time < b.From || k.Time >= b.Before {
					return fmt.Errorf("storage: 分钟 %s 超出替换区间", k.Time)
				}
			}
		}
	}
	if v := b.Coverage; v != nil {
		if err := model.ValidateTimeRange(v.From, v.Through, protocol.TimeLayout); err != nil {
			return err
		}
		if v.TradeFallback {
			if v.From == "" || v.Through <= v.From || check && (v.From < b.From || v.Through > b.Before) {
				return errors.New("storage: 无效分笔覆盖范围")
			}
		} else if v.Through != "" || v.IntradayVolumeChecked || check && (v.From != b.From || b.Before != next) {
			return errors.New("storage: 无效原生扫描标记")
		}
	}
	return nil
}

func sameMinute(a, b *model.KlineMinute) bool {
	if a == nil || b == nil {
		return false
	}
	x, y := *a, *b
	x.Amount, y.Amount = nil, nil
	return x == y && (a.Amount == b.Amount || a.Amount != nil && b.Amount != nil && *a.Amount == *b.Amount)
}

// Changes 跳过已核对且相同的前缀。旧行全部保留时只插入缺失键，不删尾。
func Changes(b storage.MinuteRange) (from string, exclusive, onlyAdd bool, rows []*model.KlineMinute) {
	from, rows = b.From, b.Rows
	if b.Before != "" && len(b.Previous) > 0 && slices.IsSortedFunc(rows, func(a, b *model.KlineMinute) int { return strings.Compare(a.Time, b.Time) }) {
		prev := b.Previous
		for len(prev) > 0 && len(rows) > 0 && sameMinute(prev[0], rows[0]) {
			from, exclusive, rows, prev = prev[0].Time, true, rows[1:], prev[1:]
		}
		if len(rows) >= len(prev) {
			added := make([]*model.KlineMinute, 0, len(rows)-len(prev))
			for _, row := range rows {
				if len(prev) == 0 || row.Time < prev[0].Time {
					added = append(added, row)
				} else if sameMinute(prev[0], row) {
					prev = prev[1:]
				} else {
					return
				}
			}
			if len(prev) == 0 {
				onlyAdd, rows = true, added
			}
		}
	}
	return
}

// Reconcile 在写事务内核对快照，返回写入后的覆盖状态。read 的区间为左闭右开。
// 普通删尾没有调用方快照，只回读与已核验区间重叠的部分。
func Reconcile(old *model.MinuteCoverage, b storage.MinuteRange, read func(from, before string) ([]*model.KlineMinute, error)) (*model.MinuteCoverage, error) {
	if b.Before != "" {
		if (old == nil) != (b.PreviousCoverage == nil) || old != nil && *old != *b.PreviousCoverage {
			return nil, storage.ErrMinuteRangeChanged
		}
		actual, err := read(b.From, b.Before)
		if err != nil {
			return nil, err
		}
		if !slices.EqualFunc(actual, b.Previous, sameMinute) {
			return nil, storage.ErrMinuteRangeChanged
		}
	} else if old != nil && old.TradeFallback && b.Coverage == nil && b.From < old.Through {
		rows, err := read(max(b.From, old.From), old.Through)
		if err != nil {
			return nil, err
		}
		b.Previous = rows
	}
	return nextCoverage(old, b), nil
}

func nextCoverage(old *model.MinuteCoverage, b storage.MinuteRange) *model.MinuteCoverage {
	v := b.Coverage
	if old == nil {
		return v
	}
	// SaveMinute 允许在删尾边界之前补入缺失记录，它同样会改变核验结果。
	affected := b.From
	if old.TradeFallback {
		for _, k := range b.Rows {
			affected = min(affected, k.Time)
		}
	}
	if v == nil {
		if !old.TradeFallback || affected >= old.Through || b.Before != "" && b.Before <= old.From {
			return old
		}
		kept := *old
		// 任何新增、删除或改值都使该时刻起的分笔核验失效。
		incoming := make(map[string]*model.KlineMinute)
		for _, row := range b.Rows {
			if row.Time >= old.From && row.Time < old.Through {
				incoming[row.Time] = row
			}
		}
		for _, row := range b.Previous {
			if row.Time < old.From || row.Time >= old.Through {
				continue
			}
			if r := incoming[row.Time]; r == nil || !sameMinute(row, r) {
				kept.Through = min(kept.Through, row.Time)
			}
			delete(incoming, row.Time)
		}
		for at := range incoming {
			kept.Through = min(kept.Through, at)
		}
		if kept.Through <= kept.From {
			return nil
		}
		return &kept
	}
	if old.TradeFallback != v.TradeFallback || old.IntradayVolumeChecked != v.IntradayVolumeChecked {
		return v
	}
	next := *v
	if v.TradeFallback {
		end := old.Through
		if b.Before == "" || v.From > affected || v.Through < min(b.Before, old.Through) {
			end = min(end, affected)
		}
		if end <= old.From || end < v.From || v.Through < old.From {
			return v
		}
		next.Through = max(end, v.Through)
	}
	next.From = min(v.From, old.From)
	return &next
}
