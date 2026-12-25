package pull

import (
	"context"
	"errors"
	"testing"

	"github.com/injoyai/tdx-pull/metadata"
	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
)

type dailyTradesClient struct {
	tdx.StClient
	calls    int
	mismatch bool
}

func (c *dailyTradesClient) GetHistoryTradeDay(date, code string) (*tdx.TradeResp, error) {
	c.calls++
	i, err := protocol.ParseInstrument(code)
	if err != nil {
		return nil, err
	}
	r := &tdx.TradeResp{Instrument: i, Date: date}
	if c.calls == 1 {
		row := &protocol.Trade{Time: "09:31", Volume: 100}
		if c.mismatch {
			date = "20250103"
		}
		r.List = []tdx.Trade{{Date: date, Time: "09:31:00", Volume: row.Volume, Standard: row}}
		r.Count = 1
	}
	return r, nil
}

func TestTradeFetchYear(t *testing.T) {
	days, err := metadata.NewWorkday(model.WorkdaySnapshot{
		Market: protocol.MarketSH, Source: "fixture", From: "2025-01-02", Through: "2025-01-03",
		Dates: []string{"2025-01-02", "2025-01-03"},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := &dailyTradesClient{}
	source := Trade{Pool: fixedPool[tdx.StClient]{c}, Workday: days}
	const code = "sz.000001"
	var got []TradeDay
	err = source.FetchYear(t.Context(), 2025, code, func(day TradeDay) error {
		got = append(got, day)
		return nil
	})
	if err != nil || len(got) != 2 || got[0].Date.Day() != 2 || got[1].Date.Day() != 3 ||
		len(got[0].Rows) != 1 || len(got[0].Standard) != 1 || got[0].Rows[0].Volume != 100 ||
		got[0].Standard[0].Volume != 100 || len(got[1].Rows) != 0 || len(got[1].Standard) != 0 {
		t.Fatal(got, err)
	}

	stop := errors.New("stop")
	for _, want := range []error{stop, context.Canceled} {
		c.calls = 0
		ctx, cancel := context.WithCancel(t.Context())
		err := source.FetchYear(ctx, 2025, code, func(TradeDay) error {
			if want == context.Canceled {
				cancel()
				return nil
			}
			return stop
		})
		cancel()
		if !errors.Is(err, want) || c.calls != 1 {
			t.Fatal(err, c.calls)
		}
	}

	c.calls, c.mismatch = 0, true
	err = source.FetchYear(t.Context(), 2025, code, func(TradeDay) error {
		t.Fatal("delivered trades for the wrong day")
		return nil
	})
	if err == nil || c.calls != 1 {
		t.Fatal(err, c.calls)
	}
}
