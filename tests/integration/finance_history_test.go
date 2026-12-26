package integration_test

import (
	"archive/zip"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pull "github.com/injoyai/tdx-pull"
	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage"
	"github.com/injoyai/tdx-pull/storage/sqlite"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
)

// 固定两个本地数据包，走发布版 SDK 的公开读取路径。
func financeFiles(t *testing.T, profit, firstCap float32) pull.FinanceHistoryOptions {
	t.Helper()
	dir := t.TempDir()
	pack := func(name string, b []byte) string {
		path := filepath.Join(dir, name+".zip")
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		z := zip.NewWriter(f)
		w, err := z.Create(name + ".dat")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.Write(b); err != nil {
			t.Fatal(err)
		}
		if err = errors.Join(z.Close(), f.Close()); err != nil {
			t.Fatal(err)
		}
		return path
	}
	put := binary.LittleEndian.PutUint32
	report := make([]byte, 31+314*4)
	put(report[2:], 20241231)
	binary.LittleEndian.PutUint16(report[6:], 1)
	put(report[12:], 314*4)
	copy(report[20:], "000001")
	put(report[27:], 31)
	for fn, v := range map[int]float32{1: 2, 74: 500, 96: profit, 107: 50, 271: 200, 314: 250410} {
		put(report[31+(fn-1)*4:], math.Float32bits(v))
	}
	var stocks []byte
	for j, cap := range []float32{firstCap, 1, 2} {
		for _, pair := range []struct {
			kind  byte
			value float32
		}{{16, cap}, {21, 3.5}} {
			var b [13]byte
			b[0] = pair.kind
			put(b[1:], []uint32{20250410, 20250411, 20250414}[j])
			put(b[5:], math.Float32bits(pair.value))
			stocks = append(stocks, b[:]...)
		}
	}
	return pull.FinanceHistoryOptions{ReportsFile: pack("gpcw20241231", report), StocksFile: pack("gpsz000001", stocks)}
}

func TestSyncFinanceHistory(t *testing.T) {
	store, err := sqlite.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const code = "sz.000001"
	ctx := t.Context()
	c, err := pull.ParseCode(code)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2025, 4, 11, 0, 0, 0, 0, protocol.Location())
	if err := store.ReplaceGbbq(ctx, model.GbbqSnapshot{Codes: []string{code}, FetchedAt: at,
		Rows: []*model.Gbbq{{Code: code, Time: at, Category: 5, C3: 100, C4: 200}}}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveDay(c, "", []*model.KlineDay{{Time: "2025-04-11", Open: 6, High: 6, Low: 6, Close: 6, Volume: 5}}); err != nil {
		t.Fatal(err)
	}
	var progress []pull.Progress
	var events []pull.Event
	cfg := pull.Config{Store: store, Codes: []string{code, "sz000001", "sh.000001"}, StartAt: "20250410", EndAt: "20250411",
		OnProgress: func(p pull.Progress) { progress = append(progress, p) },
		OnEvent:    func(e pull.Event) { events = append(events, e) }}
	run := func(files pull.FinanceHistoryOptions, want pull.FinanceHistoryResult) model.FinanceHistory {
		t.Helper()
		s, err := pull.New(&cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		got, err := s.SyncFinanceHistory(ctx, files)
		if err != nil || got != want {
			t.Fatalf("sync=%+v want=%+v err=%v", got, want, err)
		}
		h, err := store.LoadFinanceHistory(ctx, code, "", "")
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	files := financeFiles(t, 100, 1)
	first := run(files, pull.FinanceHistoryResult{Completed: 1, Reports: 1, Days: 2})
	if len(progress) != 1 || progress[0].Completed != 1 || progress[0].Total != 1 || len(events) != 1 || events[0].Stage != pull.StageFinanceHistory || events[0].Result.Saved != 3 {
		t.Fatal(progress, events)
	}
	if len(first.Reports) != 1 || len(first.Days) != 2 || first.Days[0].PETTM != nil || first.Days[0].Period != "" {
		t.Fatal("公告日不能使用当日财报", first.Days)
	}
	d := first.Days[1]
	if d.Turnover == nil || *d.Turnover != 5 || d.FloatCap == nil || *d.FloatCap != 600 || first.Days[0].Shares != nil {
		t.Fatal("日线和股本未按生效日期计算", first.Days)
	}
	if d.Period != "2024-12-31" || d.Version != 1 || d.PETTM == nil || *d.PETTM != 100 || *d.PB != 50 || *d.PS != 20 || *d.PCF != 200 || *d.DividendYield != 3.5 || *d.MarketCap != 10000 || d.MarketCapSource != "gp" {
		t.Fatalf("day=%+v", d)
	}
	same := run(files, pull.FinanceHistoryResult{Completed: 1})
	if !same.FetchedAt.Equal(first.FetchedAt) {
		t.Fatal("重复同步推进了进度")
	}
	corrected := financeFiles(t, 200, 3)
	cfg.StartAt, cfg.EndAt = "", ""
	next := run(corrected, pull.FinanceHistoryResult{Completed: 1, Reports: 1, Days: 1})
	if len(next.Reports) != 2 || next.Reports[1].Version != 2 || next.Reports[0].ParentNetProfit != 100 || next.Reports[1].ParentNetProfit != 200 || len(next.Days) != 3 || *next.Days[0].MarketCap != 10000 || *next.Days[1].PETTM != 100 || *next.Days[2].PETTM != 200 {
		t.Fatal("增量或更正影响历史", next.Days)
	}
	cfg.StartAt, cfg.EndAt = "20250410", "20250410"
	backfill := run(corrected, pull.FinanceHistoryResult{Completed: 1, Days: 1})
	if len(backfill.Days) != 3 || *backfill.Days[0].MarketCap != 30000 {
		t.Fatal(backfill.Days)
	}
	s, err := pull.New(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = s.SyncFinanceHistory(canceled, files); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	files.StocksFile = files.ReportsFile
	if _, err = s.SyncFinanceHistory(ctx, files); err == nil {
		t.Fatal("错误数据包未拒绝")
	}
	h, err := store.LoadFinanceHistory(ctx, code, "", "")
	if err != nil || !h.FetchedAt.Equal(backfill.FetchedAt) || len(h.Reports) != 2 {
		t.Fatal(h.FetchedAt, err)
	}
}

// 只提供财务同步需要的接口，不提供行情区间写入接口。
type financeOnlyStore struct {
	storage.BarStore
	storage.FinanceStore
}

func TestFinanceHistoryBackfill(t *testing.T) {
	db, err := sqlite.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	const code = "sz.000001"
	files := financeFiles(t, 100, 1)
	cfg := pull.Config{Store: db, Codes: []string{code}, StartAt: "20250415", EndAt: "20250415"}
	// 股票包只到 14 日。15 日已有市值，且本地没有日线。
	cap := 10000.0
	h := model.FinanceHistory{Code: code, FetchedAt: time.Date(2025, 4, 15, 0, 0, 0, 0, time.UTC),
		Days: []model.FinanceDay{{Time: "2025-04-15", MarketCap: &cap, MarketCapSource: "gp"},
			{Time: "2025-04-16", MarketCap: &cap, MarketCapSource: "gp"}}}
	if err := db.SaveFinanceHistory(ctx, time.Time{}, h); err != nil {
		t.Fatal(err)
	}
	t.Run("stored date", func(t *testing.T) {
		s, err := pull.New(&cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		result, err := s.SyncFinanceHistory(ctx, files)
		if err != nil || result.Reports != 1 || result.Days != 1 {
			t.Fatal(result, err)
		}
		got, err := db.LoadFinanceHistory(ctx, code, "", "")
		if err != nil || len(got.Days) != 2 || got.Days[0].PETTM == nil || *got.Days[0].PETTM != 100 || got.Days[1].PETTM != nil {
			t.Fatal(got.Days, err)
		}
		result, err = s.SyncFinanceHistory(ctx, files)
		if err != nil || result.Reports != 0 || result.Days != 0 {
			t.Fatal(result, err)
		}
	})
	t.Run("without bar range writes", func(t *testing.T) {
		for _, day := range []bool{false, true} {
			c := cfg
			c.Store = financeOnlyStore{db, db}
			c.Day = day
			s, err := pull.New(&c)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if _, err = s.SyncFinanceHistory(ctx, files); err != nil {
				t.Fatal(err)
			}
			want := "MinuteRangeStore"
			if day {
				want = "DayRangeStore"
			}
			if err = s.Update(true); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatal(err)
			}
		}
	})
	t.Run("offline discovery", func(t *testing.T) {
		c := cfg
		c.Codes = nil
		c.ListCodes = func(context.Context) ([]model.Code, error) {
			stock, err := pull.ParseCode(code)
			return []model.Code{stock}, err
		}
		s, err := pull.New(&c)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if r, err := s.SyncFinanceHistory(ctx, files); err != nil || r.Completed != 1 {
			t.Fatal(r, err)
		}
		if err := s.Update(true); err == nil {
			t.Fatal("缺少行情市场仍执行成功")
		}
	})
}

type financePool struct{ tdx.StClient }

func (p financePool) DoContext(ctx context.Context, call func(tdx.StClient) error) error {
	return call(p)
}

func (p financePool) GetTdxStat() ([]*protocol.TdxStat, error) {
	r := &protocol.TdxStat{Code: "000001", Market: protocol.ExchangeSZ.Uint8(), Date: "20250411", Fields: make([]string, 11), PETTM: 15}
	r.Fields[3] = "15"
	return []*protocol.TdxStat{r}, nil
}

type financeStore struct {
	*sqlite.Store
	attempts int
}

func (s *financeStore) LastFinanceDay(ctx context.Context, code string) (string, error) {
	if code == "sh.600000" {
		return "", errors.New("读取失败")
	}
	s.attempts++
	if s.attempts == 1 {
		return "", io.ErrUnexpectedEOF
	}
	return s.Store.LastFinanceDay(ctx, code)
}

func TestSyncFinanceHistoryRetry(t *testing.T) {
	db, err := sqlite.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := &financeStore{Store: db}
	var events []pull.Event
	const code = "sz.000001"
	s, err := pull.New(&pull.Config{Store: store, Pool: financePool{}, Retry: 2, RetryDelay: time.Millisecond,
		Codes: []string{"sh.600000", code}, OnEvent: func(e pull.Event) { events = append(events, e) }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.SyncFinanceHistory(t.Context(), financeFiles(t, 100, 1))
	if err == nil || got != (pull.FinanceHistoryResult{Completed: 2, Failed: 1, Reports: 1, Days: 3}) || len(events) != 2 || events[0].Err == nil || events[1].Attempts != 2 || events[1].Err != nil {
		t.Fatal(got, events, err)
	}
	h, err := store.LoadFinanceHistory(t.Context(), code, "2025-04-11", "2025-04-11")
	if err != nil || len(h.Days) != 1 || h.Days[0].PETTMSource != "tdx" || *h.Days[0].PETTM != 15 {
		t.Fatal(h.Days, err)
	}
}
