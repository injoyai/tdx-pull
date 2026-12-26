package pull

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
)

// metadataCall checks cancellation between bounded client operations. The caller owns
// client timeouts; cancellation never closes a client borrowed from a shared pool.
func (s *Service) metadataCall(ctx context.Context, call func(tdx.StClient) error) error {
	return s.retryMetadata(ctx, func() error {
		if isNil(s.cfg.Pool) {
			return errors.New("pull: 元数据获取需要 Pool")
		}
		return doRequest(ctx, s.cfg.Pool, func(c tdx.StClient) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if isNil(c) {
				return errors.New("pull: pool returned a nil client")
			}
			return call(c)
		})
	})
}

func (s *Service) retryMetadata(ctx context.Context, call func() error) error {
	if ctx == nil {
		return errors.New("pull: nil context")
	}
	for attempt := 0; attempt < max(1, s.retry); attempt++ {
		if s.closed.Load() {
			return net.ErrClosed
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		err := call()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			return nil
		}
		if s.closed.Load() || !retryable(err) || attempt+1 == max(1, s.retry) {
			return err
		}
		if err := s.retryWait(ctx, attempt); err != nil {
			return err
		}
	}
	return nil
}

// FetchCodes fetches and validates a standard-market snapshot without persistence.
// On error it returns a zero snapshot; callers decide whether to save or publish a successful result.
func (s *Service) FetchCodes(ctx context.Context, exchanges ...protocol.Exchange) (model.CodeSnapshot, error) {
	if len(exchanges) == 0 {
		exchanges = protocol.StandardExchanges()
	}
	out := model.CodeSnapshot{Exchanges: append([]protocol.Exchange(nil), exchanges...), FetchedAt: time.Now().UTC()}
	if err := out.Validate(); err != nil {
		return model.CodeSnapshot{}, err
	}
	for _, ex := range exchanges {
		var response *tdx.CodeResp
		err := s.metadataCall(ctx, func(c tdx.StClient) error {
			var err error
			response, err = c.GetCodeAll(ex)
			return err
		})
		if err != nil {
			return model.CodeSnapshot{}, err
		}
		if response == nil || response.Count != len(response.List) {
			return model.CodeSnapshot{}, fmt.Errorf("pull: incomplete code snapshot for %s", ex)
		}
		scope := model.CodeScope(ex)
		for _, item := range response.List {
			row := item.Standard
			if row == nil {
				return model.CodeSnapshot{}, fmt.Errorf("pull: standard code metadata required")
			}
			out.Rows = append(out.Rows, &model.CodeModel{Exchange: scope, Code: row.Code, Name: row.Name, Multiple: row.Multiple, Decimal: row.Decimal, LastPrice: row.LastPrice})
		}
	}
	if err := out.Validate(); err != nil {
		return model.CodeSnapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return model.CodeSnapshot{}, err
	}
	out.FetchedAt = time.Now().UTC()
	return out, nil
}

func standardCodes(inputs []string) ([]string, error) {
	var codes []string
	seen := map[string]bool{}
	for _, input := range inputs {
		key, err := model.StandardCode(input)
		if err != nil {
			return nil, err
		}
		if !seen[key] {
			codes = append(codes, key)
			seen[key] = true
		}
	}
	sort.Strings(codes)
	return codes, nil
}

// FetchGbbq fetches complete histories for the requested securities without persistence.
// Errors return a zero snapshot, never partial event histories.
func (s *Service) FetchGbbq(ctx context.Context, inputs []string) (model.GbbqSnapshot, error) {
	out := model.GbbqSnapshot{FetchedAt: time.Now().UTC()}
	codes, err := standardCodes(inputs)
	if err != nil {
		return model.GbbqSnapshot{}, err
	}
	out.Codes = codes
	if err := out.Validate(); err != nil {
		return model.GbbqSnapshot{}, err
	}
	for _, code := range out.Codes {
		var response *protocol.GbbqResp
		err := s.metadataCall(ctx, func(c tdx.StClient) error { var err error; response, err = c.GetGbbq(code); return err })
		if err != nil {
			return model.GbbqSnapshot{}, err
		}
		if response == nil || int(response.Count) != len(response.List) {
			return model.GbbqSnapshot{}, fmt.Errorf("pull: incomplete events for %s", code)
		}
		for _, row := range response.List {
			if row == nil {
				return model.GbbqSnapshot{}, fmt.Errorf("pull: nil equity event")
			}
			copy := *row
			key, err := model.StandardCode(copy.Code)
			if err != nil || key != code {
				return model.GbbqSnapshot{}, fmt.Errorf("pull: event does not belong to %s", code)
			}
			copy.Code = key
			out.Rows = append(out.Rows, &copy)
		}
	}
	if err := out.Validate(); err != nil {
		return model.GbbqSnapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return model.GbbqSnapshot{}, err
	}
	out.FetchedAt = time.Now().UTC()
	return out, nil
}

// FetchFinance 获取每只证券的最新基本面。任一请求失败时返回零快照。
func (s *Service) FetchFinance(ctx context.Context, inputs []string) (model.FinanceSnapshot, error) {
	codes, err := standardCodes(inputs)
	if err != nil {
		return model.FinanceSnapshot{}, err
	}
	out := model.FinanceSnapshot{Codes: codes, Rows: make(map[string]model.FinanceInfo, len(codes))}
	if err := out.ValidateScope(); err != nil {
		return model.FinanceSnapshot{}, err
	}
	for _, code := range codes {
		err := s.metadataCall(ctx, func(c tdx.StClient) error {
			info, err := c.GetFinanceInfo(code)
			if err != nil {
				return err
			}
			if info == nil {
				return errors.New("空基本面响应")
			}
			out.Rows[code] = *info
			return nil
		})
		if err != nil {
			return model.FinanceSnapshot{}, fmt.Errorf("pull: 获取 %s 基本面: %w", code, err)
		}
	}
	out.FetchedAt = time.Now().UTC()
	if err := out.Validate(); err != nil {
		return model.FinanceSnapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return model.FinanceSnapshot{}, err
	}
	return out, nil
}

// FetchWorkdays derives observed mainland trading dates from Shanghai-index daily bars.
// It never persists data. An empty or invalid response returns a zero snapshot and an error.
func (s *Service) FetchWorkdays(ctx context.Context) (model.WorkdaySnapshot, error) {
	out := model.WorkdaySnapshot{Market: protocol.MarketSH, Source: "tdx:sh000001", FetchedAt: time.Now().UTC()}
	var response *tdx.KlineResp
	err := s.metadataCall(ctx, func(c tdx.StClient) error { var err error; response, err = c.GetKlineDayAll("sh.000001"); return err })
	if err != nil {
		return model.WorkdaySnapshot{}, err
	}
	if response == nil || response.Count != len(response.List) {
		return model.WorkdaySnapshot{}, errors.New("pull: incomplete calendar response")
	}
	seen := map[string]bool{}
	for _, row := range response.List {
		if err := model.ValidateSourceTime(row.Time, time.DateOnly); err != nil {
			return model.WorkdaySnapshot{}, err
		}
		if !seen[row.Time] {
			out.Dates = append(out.Dates, row.Time)
			seen[row.Time] = true
		}
	}
	sort.Strings(out.Dates)
	if len(out.Dates) == 0 {
		return model.WorkdaySnapshot{}, errors.New("pull: empty calendar response cannot certify coverage")
	}
	out.From, out.Through = out.Dates[0], out.Dates[len(out.Dates)-1]
	if err := out.Validate(); err != nil {
		return model.WorkdaySnapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return model.WorkdaySnapshot{}, err
	}
	out.FetchedAt = time.Now().UTC()
	return out, nil
}
