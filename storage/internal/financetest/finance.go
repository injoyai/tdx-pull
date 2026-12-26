// Package financetest 验证内置元数据存储的基本面快照契约。
package financetest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx/v2/protocol"
)

type store interface {
	LoadFinance(context.Context, []string) (model.FinanceSnapshot, error)
	ReplaceFinance(context.Context, model.FinanceSnapshot) error
}

// Run 使用独立空库，failRefresh 在写入刷新状态时触发事务失败。
func Run(t *testing.T, s store, failRefresh func()) {
	t.Helper()
	ctx := t.Context()
	snap := model.FinanceSnapshot{Rows: map[string]model.FinanceInfo{}, FetchedAt: time.Date(2026, 1, 5, 10, 0, 0, 123, time.UTC)}
	for i := range 501 {
		code := fmt.Sprintf("600%03d", i)
		key := "sh." + code
		snap.Codes = append(snap.Codes, key)
		snap.Rows[key] = model.FinanceInfo{Market: protocol.ExchangeSH.Uint8(), Code: code, IPODate: 20200101, JingLiRun: -12.375, BaoLiu2: 1.125}
	}
	if err := s.ReplaceFinance(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if got, err := s.LoadFinance(ctx, snap.Codes); err != nil || !reflect.DeepEqual(got, snap) {
		t.Fatal(len(got.Rows), err)
	}
	if got, err := s.LoadFinance(ctx, []string{snap.Codes[0], "sz.000001"}); err != nil || len(got.Rows) != 1 || !got.FetchedAt.IsZero() {
		t.Fatal(got, err)
	}
	first := snap.Codes[0]
	fresh := model.FinanceSnapshot{Codes: snap.Codes[:1], FetchedAt: snap.FetchedAt.Add(time.Hour), Rows: map[string]model.FinanceInfo{first: {Market: protocol.ExchangeSH.Uint8(), Code: "600000"}}}
	if err := s.ReplaceFinance(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if got, err := s.LoadFinance(ctx, fresh.Codes); err != nil || !reflect.DeepEqual(got, fresh) {
		t.Fatal(got, err)
	}
	ctxCancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.ReplaceFinance(ctxCancelled, snap); !errors.Is(err, context.Canceled) {
		t.Fatal("忽略取消", err)
	}
	for _, invalid := range []model.FinanceSnapshot{
		{Codes: snap.Codes, FetchedAt: snap.FetchedAt, Rows: fresh.Rows},
		{Codes: fresh.Codes, FetchedAt: snap.FetchedAt, Rows: map[string]model.FinanceInfo{first: snap.Rows[snap.Codes[1]]}},
		{Codes: fresh.Codes, Rows: fresh.Rows},
		{Codes: []string{first, first}, FetchedAt: snap.FetchedAt, Rows: fresh.Rows},
		{Codes: fresh.Codes, FetchedAt: snap.FetchedAt},
	} {
		if err := s.ReplaceFinance(ctx, invalid); err == nil {
			t.Fatal("接受无效快照")
		}
	}
	failRefresh()
	if err := s.ReplaceFinance(ctx, snap); err == nil {
		t.Fatal("未回滚失败写入")
	}
	snap.Rows[first] = fresh.Rows[first]
	if got, err := s.LoadFinance(ctx, snap.Codes); err != nil || !reflect.DeepEqual(got, snap) {
		t.Fatal("批次或刷新时间不一致", err)
	}
	if got, err := s.LoadFinance(ctx, fresh.Codes); err != nil || !reflect.DeepEqual(got, fresh) {
		t.Fatal(got, err)
	}
}
