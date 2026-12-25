package pull

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
)

// Trade 按历史交易日历下载标准行情分笔。连接池由调用方管理。
type Trade struct {
	Pool    tdx.ClientPool[tdx.StClient]
	Workday interface {
		RangeYear(int, func(time.Time) bool)
	}
}

// TradeDay 是同一天的统一分笔和标准分笔。两者共享底层记录，按只读使用。
type TradeDay struct {
	Date     time.Time
	Rows     []tdx.Trade
	Standard protocol.Trades
}

// Validate 在下载或检查已有导出文件前核对依赖。
func (p Trade) Validate() error {
	if isNil(p.Pool) {
		return fmt.Errorf("pull: 历史分笔下载需要配置 Pool")
	}
	if isNil(p.Workday) {
		return fmt.Errorf("pull: 历史分笔下载需要配置 Workday")
	}
	return nil
}

// FetchYear 按日历顺序逐日下载并校验，归还连接后同步调用 visit，空交易日也会回调。
// 下载、校验或回调失败时停止，已交付的日期不会回滚。
func (p Trade) FetchYear(ctx context.Context, year int, code string, visit func(TradeDay) error) error {
	if ctx == nil {
		return fmt.Errorf("pull: nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if year < 1 || year > 9999 {
		return fmt.Errorf("pull: 无效年份 %d", year)
	}
	if err := p.Validate(); err != nil {
		return err
	}
	if visit == nil {
		return fmt.Errorf("pull: 分笔回调不能为空")
	}
	if _, err := protocol.ParseInstrument(code); err != nil {
		return err
	}

	var err error
	p.Workday.RangeYear(year, func(day time.Time) bool {
		if err != nil || ctx.Err() != nil {
			return false
		}
		date := day.Format("20060102")
		var resp *tdx.TradeResp
		err = p.Pool.DoContext(ctx, func(c tdx.StClient) error {
			var fetchErr error
			resp, fetchErr = c.GetHistoryTradeDay(date, code)
			return fetchErr
		})
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			slog.Error("拉取历史分笔失败", "code", code, "date", date, "err", err)
			return false
		}
		trades, checkErr := resp.StandardDayTrades(date)
		if checkErr != nil {
			err = checkErr
			return false
		}
		err = visit(TradeDay{Date: day, Rows: resp.List, Standard: trades})
		return err == nil && ctx.Err() == nil
	})
	if err != nil {
		return err
	}
	return ctx.Err()
}
