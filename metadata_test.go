package pull

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/injoyai/tdx-pull/metadata"
	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage/sqlite"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
)

type metadataClient struct {
	tdx.StClient
	calls, closes int
	failExchange  protocol.Exchange
	fail          bool
	badDate       string
	badEvents     bool
	emptyCalendar bool
	name          string
}

func (c *metadataClient) Close() error { c.closes++; return nil }
func (c *metadataClient) GetCodeAll(ex protocol.Exchange) (*tdx.CodeResp, error) {
	c.calls++
	if c.fail && ex == c.failExchange {
		return nil, errors.New("metadata source failed")
	}
	code := "600000"
	if ex == protocol.ExchangeSZ {
		code = "000001"
	}
	if ex == protocol.ExchangeBJ {
		return &tdx.CodeResp{}, nil
	}
	name := c.name
	if name == "" {
		name = "fixture"
	}
	return &tdx.CodeResp{Count: 1, List: []tdx.Code{{Standard: &protocol.Code{Code: code, Name: name, Decimal: 2}}}}, nil
}
func (c *metadataClient) GetGbbq(code string) (*protocol.GbbqResp, error) {
	c.calls++
	at := time.Date(2026, 1, 5, 15, 0, 0, 0, protocol.Location())
	if c.badEvents {
		code = "sz.000001"
	}
	return &protocol.GbbqResp{Count: 2, List: []*protocol.Gbbq{{Code: code, Time: at, Category: 5, C3: 100, C4: 200}, {Code: code, Time: at.AddDate(0, 0, 1), Category: 5, C3: 300, C4: 400}}}, nil
}
func (c *metadataClient) GetKlineDayAll(string) (*tdx.KlineResp, error) {
	c.calls++
	if c.emptyCalendar {
		return &tdx.KlineResp{}, nil
	}
	rows := []tdx.Kline{{Time: "2026-01-05"}, {Time: "2026-01-06"}}
	if c.badDate != "" {
		rows = append(rows, tdx.Kline{Time: c.badDate})
	}
	return &tdx.KlineResp{Count: len(rows), List: rows}, nil
}

func TestMetadataFetchingAndExplicitPersistence(t *testing.T) {
	backend, err := sqlite.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	client := &metadataClient{}
	s, err := New(&Config{Pool: fixedPool[tdx.StClient]{client}, Retry: 1})
	if err != nil {
		t.Fatal(err)
	}
	if client.calls != 0 {
		t.Fatal("constructor performed network I/O")
	}
	ctx := context.Background()
	snapshot, err := s.FetchCodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	index, err := metadata.NewCodes(snapshot.Rows)
	if err != nil {
		t.Fatal(err)
	}
	if index.GetName("sh.600000") != "fixture" {
		t.Fatal(snapshot)
	}
	before, err := backend.LoadCodes(ctx, snapshot.Exchanges)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Rows) != 0 || !before.FetchedAt.IsZero() {
		t.Fatal("fetch persisted a code snapshot", before)
	}
	if err := backend.ReplaceCodes(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	before, err = backend.LoadCodes(ctx, snapshot.Exchanges)
	if err != nil {
		t.Fatal(err)
	}
	client.name = "new name"
	refreshed, err := s.FetchCodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	index, err = metadata.NewCodes(refreshed.Rows)
	if err != nil || index.GetName("sh.600000") != "new name" {
		t.Fatal("refresh failed", refreshed, err)
	}
	unchanged, err := backend.LoadCodes(ctx, snapshot.Exchanges)
	if err != nil || !reflect.DeepEqual(before, unchanged) {
		t.Fatal("refresh implicitly replaced persisted codes", unchanged, err)
	}
	client.fail, client.failExchange = true, protocol.ExchangeSZ
	if partial, err := s.FetchCodes(ctx); err == nil || !reflect.DeepEqual(partial, model.CodeSnapshot{}) {
		t.Fatal("partial source response was exposed", partial, err)
	}
	after, err := backend.LoadCodes(ctx, snapshot.Exchanges)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("partial response changed snapshot/state", after, err)
	}
	client.fail = false
	events, err := s.FetchGbbq(ctx, []string{"sh/stock.600000", "sh.600000"})
	if err != nil {
		t.Fatal(err)
	}
	if len(events.Codes) != 1 || len(events.Rows) != 2 {
		t.Fatal(events)
	}
	if got, err := backend.LoadGbbq(ctx, events.Codes); err != nil || len(got.Rows) != 0 || !got.FetchedAt.IsZero() {
		t.Fatal("fetch persisted equity events", got, err)
	}
	if err := backend.ReplaceGbbq(ctx, events); err != nil {
		t.Fatal(err)
	}
	query, err := metadata.NewGbbq(events.Rows)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 5, 0, 0, 0, 0, protocol.Location())
	if equity := query.GetEquity("sh.600000", at); equity == nil || equity.Float != 100 {
		t.Fatal(equity)
	}
	if equity := query.GetEquity("sh.600000", at.AddDate(0, 0, -1)); equity != nil {
		t.Fatal("future equity leaked into history")
	}
	client.badEvents = true
	if partial, err := s.FetchGbbq(ctx, []string{"sh.600000"}); err == nil || !reflect.DeepEqual(partial, model.GbbqSnapshot{}) {
		t.Fatal("wrong-security events were exposed", partial, err)
	}
	stored, err := backend.LoadGbbq(ctx, events.Codes)
	if err != nil || !reflect.DeepEqual(events, stored) {
		t.Fatal("bad events overwrote snapshot", stored, err)
	}
	calendar, err := s.FetchWorkdays(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := backend.LoadWorkdays(ctx, calendar.Market); err != nil || len(got.Dates) != 0 || !got.FetchedAt.IsZero() {
		t.Fatal("fetch persisted a calendar", got, err)
	}
	if err := backend.SaveWorkdays(ctx, calendar); err != nil {
		t.Fatal(err)
	}
	w, err := metadata.NewWorkday(calendar)
	if err != nil {
		t.Fatal(err)
	}
	if !w.Is(at.UTC()) {
		t.Fatal("source calendar changed timezone")
	}
	for _, bad := range []string{"20260106", "2026-02-30", "2026-01-06 15:00", "2026-1-06"} {
		client.badDate = bad
		if partial, err := s.FetchWorkdays(ctx); err == nil || !reflect.DeepEqual(partial, model.WorkdaySnapshot{}) {
			t.Fatal("bad calendar was exposed", bad, partial, err)
		}
		got, err := backend.LoadWorkdays(ctx, calendar.Market)
		if err != nil || !reflect.DeepEqual(got, calendar) {
			t.Fatal("calendar changed after invalid response", got, err)
		}
	}
	client.emptyCalendar = true
	if partial, err := s.FetchWorkdays(ctx); err == nil || !reflect.DeepEqual(partial, model.WorkdaySnapshot{}) {
		t.Fatal("empty calendar was exposed", partial, err)
	}
	if got, err := backend.LoadWorkdays(ctx, calendar.Market); err != nil || !reflect.DeepEqual(got, calendar) {
		t.Fatal("empty response damaged calendar", got, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	calls := client.calls
	if _, err := s.FetchCodes(cancelled); !errors.Is(err, context.Canceled) || client.calls != calls {
		t.Fatal("cancelled task reached source", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FetchCodes(ctx); !errors.Is(err, net.ErrClosed) {
		t.Fatal(err)
	}
	if client.closes != 0 {
		t.Fatal("closed borrowed client")
	}
	if _, err := backend.LoadCodes(ctx, snapshot.Exchanges); err != nil {
		t.Fatal("closed borrowed backend", err)
	}
}

func TestMetadataFetchingNeedsOnlyPool(t *testing.T) {
	if _, err := New(&Config{}); err == nil {
		t.Fatal("accepted neither a bar store nor a metadata source")
	}
	client := &metadataClient{}
	s, err := New(&Config{Pool: fixedPool[tdx.StClient]{client}, Retry: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if client.calls != 0 {
		t.Fatal("constructor fetched metadata")
	}
	if err := s.UpdateContext(context.Background()); err == nil {
		t.Fatal("bar synchronization accepted no BarStore")
	}
	if _, err := s.FetchCodes(nil); err == nil {
		t.Fatal("accepted nil context")
	}
}

type universeUnit struct{ name string }

func (*universeUnit) Schedule() Schedule {
	return Schedule{TimeZone: "Asia/Shanghai", CloseTime: "15:30", Delay: 5 * time.Minute}
}

func (u *universeUnit) Name() string                           { return u.name }
func (u *universeUnit) Codes(s *Service) ([]model.Code, error) { return s.DiscoverCodes() }
func (*universeUnit) FetchDay(*Service, model.Code) error      { return nil }
func (*universeUnit) FetchMinute(*Service, model.Code) error   { return nil }

func TestFinanceDiscoveryWithCustomUnit(t *testing.T) {
	registerMockOnce.Do(func() { Register(&mockUnit{name: "test"}) })
	db, err := sqlite.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stock, err := ParseCode("sz.000001")
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(&Config{Store: db, StartAt: "20250410", EndAt: "20250411",
		ListCodes: func(context.Context) ([]model.Code, error) { return []model.Code{stock}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if codes, err := s.financeCodes(); err != nil || !reflect.DeepEqual(codes, []model.Code{stock}) {
		t.Fatal(codes, err)
	}
	if err := s.Update(true); err == nil || !strings.Contains(err.Error(), "不支持 EndAt") {
		t.Fatalf("自定义行情仍须拒绝区间回补: %v", err)
	}
}

func TestUniverseFixedWithinOneRun(t *testing.T) {
	registerMockOnce.Do(func() { Register(&mockUnit{name: "test"}) })
	calls := 0
	list := []model.Code{{Market: protocol.MarketSH, Code: "sh600000"}}
	backend := testStore(t.Name())
	s, err := New(&Config{Store: backend, Codes: []string{"test.one"}, Day: true, ListCodes: func(context.Context) ([]model.Code, error) { calls++; return list, nil }})
	if err != nil {
		t.Fatal(err)
	}
	s.units = []Unit{&universeUnit{name: "test"}, &universeUnit{name: "universe"}}
	s.overrides = nil
	if err := s.UpdateContext(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("universe changed during run", calls)
	}
	backend.Mu.Lock()
	backend.Marks.Marks = nil
	backend.Mu.Unlock()
	list = []model.Code{{Market: protocol.MarketSZ, Code: "sz000001"}}
	if err := s.UpdateContext(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatal("next run retained stale universe", calls)
	}
}

func TestMetadataCancellationWhileWaitingForPool(t *testing.T) {
	client := &metadataClient{}
	pool := testPool[tdx.StClient](t, client)
	borrowed, err := pool.Get()
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Put(borrowed)
	s, err := New(&Config{Pool: pool, Retry: 1})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := s.FetchCodes(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("pool wait ignored cancellation", err)
	}
	if client.calls != 0 {
		t.Fatal("cancelled borrower reached source")
	}
}

func TestMetadataFetchingFromDiscovery(t *testing.T) {
	registerMockOnce.Do(func() { Register(&mockUnit{name: "test"}) })
	client := &metadataClient{}
	var s *Service
	calls := 0
	cfg := &Config{
		Store: testStore(t.Name()), Pool: fixedPool[tdx.StClient]{client},
		Codes: []string{"test.one"}, Day: true, Retry: 1,
		ListCodes: func(ctx context.Context) ([]model.Code, error) {
			calls++
			snapshot, err := s.FetchCodes(ctx)
			if err != nil {
				return nil, err
			}
			var codes []model.Code
			for _, row := range snapshot.Rows {
				code, err := ParseCode(row.FullCode())
				if err != nil {
					return nil, err
				}
				codes = append(codes, code)
			}
			return codes, nil
		},
	}
	var err error
	s, err = New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.units = []Unit{&universeUnit{name: "test"}, &universeUnit{name: "universe"}}
	s.overrides = nil
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.UpdateContext(ctx, true); err != nil {
		t.Fatal("discovery could not fetch metadata during Update", err)
	}
	if calls != 1 || client.calls != 3 {
		t.Fatal("discovery did not share one fetched universe", calls, client.calls)
	}
}

type financeClient struct {
	tdx.StClient
	get func(string) (*protocol.FinanceInfo, error)
}

func (c financeClient) GetFinanceInfo(code string) (*protocol.FinanceInfo, error) {
	return c.get(code)
}

func TestFetchFinance(t *testing.T) {
	sh := model.FinanceInfo{Market: protocol.ExchangeSH.Uint8(), Code: "600000", UpdatedDate: 20260101, ZongGuBen: 12500, MeiGuShouYi: -1.25}
	sz := model.FinanceInfo{Market: protocol.ExchangeSZ.Uint8(), Code: "000001"}
	codes := []string{"sh.600000", "sz.000001"}
	var calls []string
	var second func() (*protocol.FinanceInfo, error)
	client := financeClient{get: func(code string) (*protocol.FinanceInfo, error) {
		calls = append(calls, code)
		if code == codes[0] {
			return &sh, nil
		}
		return second()
	}}
	s, err := New(&Config{Pool: fixedPool[tdx.StClient]{client}, Retry: 2, RetryDelay: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	zero := func(ctx context.Context, inputs []string) error {
		t.Helper()
		got, err := s.FetchFinance(ctx, inputs)
		if err == nil || !reflect.DeepEqual(got, model.FinanceSnapshot{}) {
			t.Fatal("失败返回部分数据", got, err)
		}
		return err
	}
	zero(ctx, nil)
	zero(ctx, []string{codes[0], "sz.127045"})
	zero(ctx, []string{"hk.00700"})
	if len(calls) != 0 {
		t.Fatal("无效范围发起请求", calls)
	}
	second = func() (*protocol.FinanceInfo, error) {
		if len(calls) == 2 {
			return nil, net.ErrClosed
		}
		return &sz, nil
	}
	snap, err := s.FetchFinance(ctx, []string{"sz000001", "sh/stock.600000", "sh.600000"})
	if err != nil || snap.Validate() != nil || !reflect.DeepEqual(snap.Codes, codes) ||
		!reflect.DeepEqual(calls, []string{codes[0], codes[1], codes[1]}) || snap.Rows[codes[0]] != sh || snap.Rows[codes[1]] != sz {
		t.Fatal(calls, snap, err)
	}
	sh.ZongGuBen++
	if snap.Rows[codes[0]] == sh {
		t.Fatal("快照引用了客户端缓冲区")
	}
	store, err := sqlite.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.ReplaceFinance(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if got, err := store.LoadFinance(ctx, codes); err != nil || !reflect.DeepEqual(got, snap) {
		t.Fatal(got, err)
	}
	second = func() (*protocol.FinanceInfo, error) { return nil, errors.New("请求失败") }
	zero(ctx, codes)
	second = func() (*protocol.FinanceInfo, error) { return nil, nil }
	zero(ctx, codes)
	second = func() (*protocol.FinanceInfo, error) { return &sh, nil }
	zero(ctx, codes)
	cancelled, cancel := context.WithCancel(ctx)
	second = func() (*protocol.FinanceInfo, error) { cancel(); return &sz, nil }
	if err := zero(cancelled, codes); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
