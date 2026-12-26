package pull

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
)

type retryClient struct {
	tdx.Client
	calls int
	fail  func() error
}

func (c *retryClient) GetKlineMinuteUntil(string, func(tdx.Kline) bool) (*tdx.KlineResp, error) {
	c.calls++
	if err := c.fail(); err != nil {
		return nil, err
	}
	return &tdx.KlineResp{List: []tdx.Kline{{Time: "2025-01-06 15:00"}}, Count: 1}, nil
}

type closedRetryPool struct{ calls int }

func (p *closedRetryPool) DoContext(context.Context, func(tdx.StClient) error) error {
	p.calls++
	return net.ErrClosed
}

func TestRetryRequestDisconnect(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fault    error
		failures int
	}{
		{"closed", net.ErrClosed, 2},
		{"reset", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, 2},
		{"exhausted", net.ErrClosed, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := new(retryClient)
			c.fail = func() error {
				if c.calls <= tc.failures {
					return tc.fault
				}
				return nil
			}
			s := minuteTestService(t, Config{Codes: []string{"sz.000001"}, Pool: fixedPool[tdx.StClient]{c},
				Minute: true, StartAt: "20250101", Retry: 3, RetryDelay: time.Microsecond})
			err := s.Update(true)
			if c.calls != 3 || tc.failures < 3 && err != nil || tc.failures == 3 && !errors.Is(err, tc.fault) {
				t.Fatal(c.calls, err)
			}
		})
	}
}

func TestMetadataRequestDisconnect(t *testing.T) {
	s, err := New(&Config{Pool: fixedPool[tdx.StClient]{&metadataClient{}}, Retry: 3, RetryDelay: time.Microsecond})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	calls := 0
	err = s.metadataCall(context.Background(), func(tdx.StClient) error {
		calls++
		if calls < 3 {
			return net.ErrClosed
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatal(calls, err)
	}
}

func TestRetryStopsOnCloseAndCancel(t *testing.T) {
	for _, mode := range []string{"pool", "service", "context", "callback"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c := new(retryClient)
			pool := new(closedRetryPool)
			cfg := Config{Codes: []string{"sz.000001"}, Pool: fixedPool[tdx.StClient]{c},
				Minute: true, StartAt: "20250101", Retry: 3, RetryDelay: time.Microsecond}
			if mode == "pool" {
				cfg.Pool = pool
			}
			if mode == "callback" {
				cfg.MinuteSteps = map[protocol.MarketID][]MinuteStep{protocol.MarketSZ: {
					MinuteFunc(func(*MinuteContext) error { return net.ErrClosed }),
				}}
			}
			s := minuteTestService(t, cfg)
			c.fail = func() error {
				switch mode {
				case "service":
					s.Close()
				case "context":
					cancel()
				case "callback":
					return nil
				}
				return net.ErrClosed
			}
			want := net.ErrClosed
			if mode == "context" {
				want = context.Canceled
			}
			if err := s.UpdateContext(ctx, true); !errors.Is(err, want) || c.calls+pool.calls != 1 {
				t.Fatal(err, c.calls, pool.calls)
			}
		})
	}
}

type roundUnit struct {
	mockUnit
	mu       sync.Mutex
	calls    []string
	failures map[string]int
}

func (u *roundUnit) fetch(key string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls = append(u.calls, key)
	if u.failures[key] > 0 {
		u.failures[key]--
		return io.ErrUnexpectedEOF
	}
	return nil
}

func (u *roundUnit) FetchDay(_ *Service, c model.Code) error    { return u.fetch(c.Code + "D") }
func (u *roundUnit) FetchMinute(_ *Service, c model.Code) error { return u.fetch(c.Code + "M") }

func TestRetryRounds(t *testing.T) {
	for _, budget := range []int{1, 2, 3, 5, 7} {
		t.Run(fmt.Sprint(budget), func(t *testing.T) {
			s := testService(t)
			s.retry, s.goro, s.minute = budget, 1, false
			s.cfg.RetryDelay = time.Microsecond
			s.overrides = map[protocol.MarketID][]model.Code{"test": {{Code: "A"}, {Code: "B"}, {Code: "C"}}}
			u := &roundUnit{mockUnit: mockUnit{"test"}, failures: map[string]int{"AD": budget - 1, "BD": 2}}
			s.units = []Unit{u}
			var progress []Progress
			var events []Event
			s.cfg.OnProgress = func(p Progress) { progress = append(progress, p) }
			s.cfg.OnEvent = func(e Event) { events = append(events, e) }
			err := s.Update(true)
			if budget < 3 && !errors.Is(err, io.ErrUnexpectedEOF) || budget >= 3 && err != nil {
				t.Fatal(err)
			}
			want := []string{"AD", "BD", "CD"}
			if budget >= 2 {
				want = []string{"AD", "AD", "BD", "BD", "CD"}
			}
			if budget >= 3 {
				want = append(want, "AD", "BD")
			}
			for i := 4; i <= budget; i++ {
				want = append(want, "AD")
			}
			if !slices.Equal(u.calls, want) {
				t.Fatalf("calls %v, want %v", u.calls, want)
			}
			if len(progress) != 3 || len(events) != 4 || events[3].Stage != "" {
				t.Fatal(progress, events)
			}
			attempts := map[string]int{"A": budget, "B": min(3, budget), "C": 1}
			for j, p := range progress {
				e := events[j]
				if e.Code != p.Code || e.Attempts != attempts[p.Code.Code] || e.Completed != j || p.Completed != j+1 || p.Total != 3 || (p.Err != nil) != (p.Code.Code == "B" && budget < 3) {
					t.Fatal(p, e)
				}
			}
			if _, has, err := s.store.LoadUpdate(s.updateKey("pull:test")); err != nil || has != (budget >= 3) {
				t.Fatal(has, err)
			}
		})
	}
}

func TestRetryRoundsResumeFailedStage(t *testing.T) {
	s := testService(t)
	s.goro = 1
	s.overrides = map[protocol.MarketID][]model.Code{"test": {{Code: "A"}, {Code: "B"}}}
	u := &roundUnit{mockUnit: mockUnit{"test"}, failures: map[string]int{"AD": 2, "AM": 2, "BM": 2}}
	var events []Event
	s.cfg.OnEvent = func(e Event) { events = append(events, e) }
	if err := s.updateUnit(u); err != nil {
		t.Fatal(err)
	}
	want := []string{"AD", "AD", "BD", "BM", "BM", "AD", "AM", "AM", "BM", "AM"}
	if !slices.Equal(u.calls, want) || len(events) != 4 {
		t.Fatal(u.calls, events)
	}
	for _, e := range events {
		want := 3
		if e.Code.Code == "B" && e.Stage == StageDay {
			want = 1
		}
		if e.Status != StatusSuccess || e.Attempts != want {
			t.Fatal(e)
		}
	}
}

func TestRetryRoundBarrier(t *testing.T) {
	s := testService(t)
	s.goro, s.minute = 3, false
	s.overrides["test"] = nil
	u := &roundUnit{mockUnit: mockUnit{"test"}, failures: make(map[string]int)}
	for j := range 12 {
		name := fmt.Sprint(j)
		s.overrides["test"] = append(s.overrides["test"], model.Code{Code: name})
		u.failures[name+"D"] = 2
	}
	if err := s.updateUnit(u); err != nil {
		t.Fatal(err)
	}
	if len(u.calls) != 36 {
		t.Fatal(u.calls)
	}
	counts := make(map[string]int)
	for _, name := range u.calls[:24] {
		counts[name]++
		if counts[name] > 2 {
			t.Fatal("市场首轮尚未完成就开始第三次尝试", u.calls)
		}
	}
}

func TestRetryRoundCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := testService(t)
		s.minute = false
		s.cfg.RetryDelay = time.Second
		u := &updateTestUnit{failDay: true, err: io.ErrUnexpectedEOF}
		s.units = []Unit{u}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(1500*time.Millisecond, cancel)
		var progress []Progress
		s.cfg.OnProgress = func(p Progress) { progress = append(progress, p) }
		if err := s.UpdateContext(ctx, true); !errors.Is(err, context.Canceled) || u.dayCalls != 2 || len(progress) != 1 || !errors.Is(progress[0].Err, context.Canceled) {
			t.Fatal(err, u.dayCalls, progress)
		}
		if _, has, err := s.store.LoadUpdate(s.updateKey("pull:update-test")); has || err != nil {
			t.Fatal(has, err)
		}
	})
}
