package storage

import (
	"context"
	"errors"
	"time"

	"github.com/injoyai/tdx-pull/model"
)

// FinanceStore 是历史基本面同步使用的可选契约，不影响 BarStore。
type FinanceStore interface {
	// LastFinanceDay 返回最后一条每日基本面日期，空库返回空字符串。
	LastFinanceDay(ctx context.Context, code string) (string, error)
	// LoadFinanceHistory 返回全部财报版本及日期闭区间内的每日基本面。空端点不限。
	LoadFinanceHistory(ctx context.Context, code, from, through string) (model.FinanceHistory, error)
	// SaveFinanceHistory 在一个事务内核对上次刷新时间、追加新版本并按日期合并每日指标。
	// 未返回的记录保留。空批次不写入。
	SaveFinanceHistory(ctx context.Context, previous time.Time, batch model.FinanceHistory) error
	LoadGbbq(ctx context.Context, codes []string) (model.GbbqSnapshot, error)
}

var ErrFinanceChanged = errors.New("财务历史已变化")
