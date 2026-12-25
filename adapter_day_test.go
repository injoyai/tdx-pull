package pull

import (
	"testing"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
)

func dayResponse(t *testing.T, want string, rows ...tdx.Kline) func(string) ([]tdx.Kline, error) {
	t.Helper()
	return func(from string) ([]tdx.Kline, error) {
		if from != want {
			t.Fatalf("日线起点 %q，预期 %q", from, want)
		}
		return rows, nil
	}
}

func TestSaveDaysPreservesExpiredHistoryAndRefreshesBoundary(t *testing.T) {
	s, err := New(&Config{Store: testStore(t.TempDir()), StartAt: "20200101", Codes: []string{"sz.000001"}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	old := &model.KlineDay{Time: s.Start().Add(15 * time.Hour).Format("2006-01-02"), Close: 10}
	if err := s.Bars().SaveDay(code, "", []*model.KlineDay{old}); err != nil {
		t.Fatal(err)
	}
	newer := tdx.Kline{Time: "2020-01-02", Close: 11}
	newest := tdx.Kline{Time: "2020-01-03", Close: 12}
	if _, err := pullDaysResult(s, code, dayResponse(t, old.Time, newest, newer)); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Bars().QueryDay(code, "", "")
	if err != nil || len(rows) != 3 || rows[0].Time != old.Time {
		t.Fatal("服务器未返回的旧记录丢失", rows, err)
	}
	// Until 可能返回界外停止记录；只能覆盖返回的增量边界，不能重复插入旧前缀。
	if _, err := pullDaysResult(s, code, dayResponse(t, newest.Time, newer, tdx.Kline{Time: newest.Time, Close: 99})); err != nil {
		t.Fatal(err)
	}
	rows, err = s.Bars().QueryDay(code, "", "")
	if err != nil || len(rows) != 3 || rows[2].Close != 99 {
		t.Fatal("边界未更新或重复插入旧记录", rows, err)
	}
}

func TestSaveDaysFiltersStartAndEmptyResult(t *testing.T) {
	s, err := New(&Config{Store: testStore(t.TempDir()), StartAt: "20260101", Codes: []string{"sz.000001"}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	from := s.Start().Format("2006-01-02")
	code := model.Code{Market: protocol.MarketSH, Code: "sh000001"}
	if _, err := pullDaysResult(s, code, dayResponse(t, from, tdx.Kline{Time: "2025-12-31"}, tdx.Kline{Time: from, Close: 10})); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Bars().QueryDay(code, "", "")
	if err != nil || len(rows) != 1 || rows[0].Time != from {
		t.Fatal("起始边界错误", rows, err)
	}
	if _, err := pullDaysResult(s, code, dayResponse(t, from, tdx.Kline{Time: "2025-12-31"})); err != nil {
		t.Fatal(err)
	}
	rows, err = s.Bars().QueryDay(code, "", "")
	if err != nil || len(rows) != 1 || rows[0].Close != 10 {
		t.Fatal("空结果侵蚀旧记录", rows, err)
	}
	empty := model.Code{Market: protocol.MarketHK, Code: "00700"}
	if _, err := pullDaysResult(s, empty, dayResponse(t, from, tdx.Kline{Time: "2025-12-31"})); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Bars().LastDayTime(empty); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.Bars().QueryDay(empty, "", ""); err != nil || len(rows) != 0 {
		t.Fatal("未来起始日期写入已有行情", rows, err)
	}
}

func TestDayRangeBackfill(t *testing.T) {
	store := minuteTestStore(t)
	code := model.Code{Market: protocol.MarketSZ, Code: "sz000001"}
	old := []*model.KlineDay{{Time: "2024-12-30", Close: 1}, {Time: "2024-12-31", Close: 2}, {Time: "2025-01-02", Close: 3}, {Time: "2025-01-06", Close: 4}}
	if err := store.SaveDay(code, "", old); err != nil {
		t.Fatal(err)
	}
	s, err := New(&Config{Store: store, Codes: []string{"sz.000001"}, Day: true, StartAt: "20241231", EndAt: "20250103"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.day || s.minute {
		t.Fatal("wrong periods")
	}
	for _, data := range [][]tdx.Kline{
		{{Time: "2025-01-06", Close: 9}, {Time: "2025-01-03", Close: 5}, {Time: "2024-12-31", Close: 6}, {Time: "2024-12-30", Close: 9}},
		{{Time: "2025-01-06"}}, nil,
	} {
		res, err := pullDaysResult(s, code, dayResponse(t, "2024-12-31", data...))
		if err != nil {
			t.Fatal(err)
		}
		if len(data) > 1 {
			if res.Fetched != 2 || res.Saved != 2 || res.LatestTime != "2025-01-03" {
				t.Fatal(res)
			}
		} else if res.Fetched != 0 || res.Saved != 0 || res.LatestTime != "" {
			t.Fatal(res)
		}
		got, err := store.QueryDay(code, "", "")
		if err != nil || len(got) != 5 {
			t.Fatal(got, err)
		}
		for j, close := range []float64{1, 6, 3, 5, 4} {
			if got[j].Close != close {
				t.Fatal(j, *got[j])
			}
		}
	}
}
