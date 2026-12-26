package pull

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/injoyai/tdx-pull/metadata"
	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/lib/finance"
	"github.com/injoyai/tdx/v2/protocol"
)

// FinanceHistoryOptions 指定本地 ZIP。路径为空时按需读取对应的在线数据包。
type FinanceHistoryOptions struct {
	ReportsFile, StocksFile string
}

// FinanceHistoryResult 只统计已提交的版本和每日指标，失败时保留此前提交的结果。
type FinanceHistoryResult struct {
	Completed, Failed, Reports, Days int
}

// SyncFinanceHistory 按 Config 的证券范围和日历日期独立同步，不触发行情更新。
// 财报按报告期读取，估值使用本地日线、股本快照及当日可用资料。
func (s *Service) SyncFinanceHistory(ctx context.Context, opts FinanceHistoryOptions) (FinanceHistoryResult, error) {
	var result FinanceHistoryResult
	err := s.withUpdate(ctx, func() error {
		if err := s.checkOpen(); err != nil {
			return err
		}
		store, ok := s.store.(storage.FinanceStore)
		if !ok {
			return errors.New("pull: 历史基本面需要 storage.FinanceStore")
		}
		codes, err := s.financeCodes()
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		today := now.In(protocol.Location()).Format(time.DateOnly)
		through := today
		if !s.end.IsZero() {
			through = min(today, s.end.Format(time.DateOnly))
		}
		if !s.start.IsZero() && s.start.Format(time.DateOnly) > through {
			return nil
		}
		reports, err := s.readReports(ctx, opts.ReportsFile, codes, through)
		if err != nil {
			return fmt.Errorf("pull: 读取历史财报: %w", err)
		}
		stocks, err := s.openFinance(ctx, finance.Stocks, opts.StocksFile)
		if err != nil {
			return fmt.Errorf("pull: 打开股票数据包: %w", err)
		}
		defer stocks.Close()
		stats, err := s.financeStats(ctx, codes)
		if err != nil {
			return fmt.Errorf("pull: 读取盘后统计: %w", err)
		}
		var failures []error
		for _, c := range codes {
			if err := s.checkOpen(); err != nil {
				return errors.Join(err, errors.Join(failures...))
			}
			key := c.Key()
			event := Event{Stage: StageFinanceHistory, Market: c.Market.String(), Code: c, Total: len(codes), Completed: result.Completed}
			err := s.retryMetadata(ctx, func() error {
				event.Attempts++
				event.Result = FetchResult{Known: true}
				batch, err := s.syncFinanceCode(ctx, store, c, now, through, reports[key], stocks, stats[key], &event)
				if err == nil {
					result.Reports += len(batch.Reports)
					result.Days += len(batch.Days)
					event.Result.Saved = len(batch.Reports) + len(batch.Days)
				}
				return err
			})
			delete(reports, key)
			if err != nil {
				result.Failed++
				event.Err = fmt.Errorf("pull: %s 历史基本面: %w", key, err)
				failures = append(failures, event.Err)
			}
			event.Status, event.Reason = stageStatus(event.Result, event.Err)
			s.emit(event)
			result.Completed++
			if notify := s.cfg.OnProgress; notify != nil {
				notify(Progress{Market: event.Market, Code: c, Completed: result.Completed, Total: len(codes), Err: event.Err})
			}
		}
		return errors.Join(ctx.Err(), errors.Join(failures...))
	})
	return result, err
}

func (s *Service) financeCodes() ([]model.Code, error) {
	var codes []model.Code
	if len(s.overrides) > 0 {
		for _, list := range s.overrides {
			codes = append(codes, list...)
		}
	} else {
		list, err := s.DiscoverCodes()
		if err != nil {
			return nil, err
		}
		codes = uniqueCodes(list)
	}
	var selected []model.Code
	for _, c := range codes {
		if _, err := c.Instrument(); err != nil {
			return nil, err
		}
		if model.ValidateFinanceCode(c.Key()) == nil {
			selected = append(selected, c)
		}
	}
	if len(selected) == 0 {
		return nil, errors.New("pull: 历史基本面范围内没有沪深北股票")
	}
	slices.SortFunc(selected, func(a, b model.Code) int { return cmp.Compare(a.Key(), b.Key()) })
	return selected, nil
}

func (s *Service) openFinance(ctx context.Context, name, path string) (*finance.Archive, error) {
	if path != "" {
		return finance.OpenFile(path)
	}
	var a *finance.Archive
	err := s.retryMetadata(ctx, func() error {
		var err error
		a, err = finance.Open(ctx, name)
		return err
	})
	return a, err
}

// 报告期文件由所有证券共享。只保留所选证券的具名字段，释放本期原始列。
// 每次均复查历史报告期，以发现晚于原公告的更正。
func (s *Service) readReports(ctx context.Context, path string, codes []model.Code, through string) (map[string][]model.FinanceReport, error) {
	archive, err := s.openFinance(ctx, finance.Reports, path)
	if err != nil {
		return nil, err
	}
	defer archive.Close()
	query := finance.Query{To: through}
	if len(codes) == 1 {
		query.Code = codes[0].Key()
	}
	var out map[string][]model.FinanceReport
	err = s.retryMetadata(ctx, func() error {
		out = make(map[string][]model.FinanceReport, len(codes))
		for _, c := range codes {
			out[c.Key()] = nil
		}
		return archive.WalkReports(query, func(period string, rows []finance.Report) error {
			if err := s.checkOpen(); err != nil {
				return err
			}
			for j := range rows {
				r := &rows[j]
				if _, ok := out[r.Code]; ok {
					out[r.Code] = append(out[r.Code], model.FinanceReport{Period: period, Announce: r.Announce, Financials: r.Financials})
				}
			}
			return nil
		})
	})
	return out, err
}

func (s *Service) financeStats(ctx context.Context, codes []model.Code) (map[string]*protocol.TdxStat, error) {
	if s.Pool() == nil {
		return nil, nil
	}
	var rows []*protocol.TdxStat
	if err := s.metadataCall(ctx, func(c tdx.StClient) error {
		var err error
		rows, err = c.GetTdxStat()
		return err
	}); err != nil {
		return nil, err
	}
	out := make(map[string]*protocol.TdxStat, len(codes))
	for _, c := range codes {
		out[c.Key()] = nil
	}
	for _, r := range rows {
		if r == nil || r.Date == "" {
			continue
		}
		i := protocol.Instrument{Exchange: protocol.Exchange(r.Market), Code: r.Code}
		key := i.QueryCode()
		if _, selected := out[key]; !selected {
			continue
		}
		if out[key] != nil {
			return nil, fmt.Errorf("%s 盘后统计重复", key)
		}
		out[key] = r
	}
	return out, nil
}

func (s *Service) syncFinanceCode(ctx context.Context, store storage.FinanceStore, c model.Code, now time.Time, through string, incoming []model.FinanceReport, stocks *finance.Archive, stat *protocol.TdxStat, event *Event) (model.FinanceHistory, error) {
	key := c.Key()
	batch := model.FinanceHistory{Code: key, FetchedAt: now}
	from := ""
	if !s.start.IsZero() {
		from = s.start.Format(time.DateOnly)
	}
	if s.end.IsZero() {
		last, err := store.LastFinanceDay(ctx, key)
		if err != nil {
			return batch, err
		}
		from = max(from, last)
	}
	if from > through {
		event.Result.SkipReason = SkipFuture
		return batch, nil
	}
	previous, err := store.LoadFinanceHistory(ctx, key, from, through)
	if err != nil {
		return batch, err
	}
	changes, err := metadata.ReportChanges(previous.Reports, incoming, now.In(protocol.Location()).Format(time.DateOnly))
	if err != nil {
		return batch, err
	}
	event.Result.Fetched = len(incoming)
	records, err := stocks.GetStocks(finance.Query{Code: key, From: from, To: through})
	if err != nil {
		return batch, err
	}
	event.Result.Fetched += len(records)
	if stat != nil {
		at, err := time.Parse("20060102", stat.Date)
		if err != nil {
			return batch, err
		}
		if day := at.Format(time.DateOnly); day < from || day > through {
			stat = nil
		} else {
			event.Result.Fetched++
		}
	}
	bars, err := s.Bars().QueryDay(c, from, through)
	if err != nil {
		return batch, err
	}
	events, err := store.LoadGbbq(ctx, []string{key})
	if err != nil {
		return batch, err
	}
	equity, err := metadata.NewGbbq(events.Rows)
	if err != nil {
		return batch, err
	}
	combined := previous
	combined.FetchedAt = now
	combined.Reports = slices.Concat(previous.Reports, changes)
	slices.SortFunc(combined.Reports, func(a, b model.FinanceReport) int {
		return cmp.Or(cmp.Compare(a.Period, b.Period), cmp.Compare(a.Version, b.Version))
	})
	days, err := metadata.FinanceDays(combined, bars, records, stat, equity)
	if err != nil {
		return batch, err
	}
	batch.Reports = changes
	// 按时间比较旧值，重复同步不重写未变化的每日指标。
	for _, d := range days {
		event.Result.LatestTime = d.Time
		for len(previous.Days) > 0 && previous.Days[0].Time < d.Time {
			previous.Days = previous.Days[1:]
		}
		if len(previous.Days) > 0 && previous.Days[0].Time == d.Time {
			if reflect.DeepEqual(previous.Days[0], d) {
				event.Result.Retained++
				continue
			}
			event.Result.Updated++
		} else {
			event.Result.Inserted++
		}
		batch.Days = append(batch.Days, d)
	}
	if len(batch.Reports)+len(batch.Days) == 0 {
		return batch, nil
	}
	if err = s.checkOpen(); err == nil {
		err = store.SaveFinanceHistory(ctx, previous.FetchedAt, batch)
	}
	if err != nil {
		event.Result.Inserted, event.Result.Updated = 0, 0
		return batch, err
	}
	event.Result.Inserted += len(changes)
	return batch, nil
}
