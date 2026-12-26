package mysql

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage"
	"github.com/injoyai/tdx/v2/protocol"
)

func TestSeries(t *testing.T) {
	for _, tc := range []struct {
		market     protocol.MarketID
		code, want string
	}{
		{"sh", "sh600000", "sh_stock"},
		{"sz", "sz000001", "sz_stock"},
		{"bj", "bj920001", "bj_stock"},
		{"sh", "sh000001", "sh_index"},
		{"sh", "sh880001", "sh_block"},
		{"sh", "sh113052", "sh_bond"},
		{"sh", "sh900901", "sh_bshare"},
		{"sh", "sh510300", "sh_fund"},
		{"sh", "sh501018", "sh_fund"},
		{"sz", "sz161725", "sz_fund"},
		{"hk/stock", "00700", "hk_stock"},
		{"hk/fund", "02800", "hk_fund"},
		{"hk/index", "HSI", "hk_index"},
		{"cff", "IF2609", "cff_future"},
		{"csi", "000300", "csi_index"},
		{"global/index", "A_IXIC", "wi_index"},
		{"us/stock", "AAPL", "us_other"},
		{"custom", "A", "custom_other"},
	} {
		c := model.Code{Market: tc.market, Code: tc.code}
		got, err := series(c)
		if err != nil || got != tc.want {
			t.Errorf("%v: got %q, %v, want %q", c, got, err, tc.want)
		}
	}
	if _, err := series(model.Code{Market: "sh", Code: "sz000001"}); err == nil {
		t.Fatal("接受了跨市场代码")
	}
}

func tableNames(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.db.Query("SELECT table_name FROM information_schema.tables WHERE table_schema=DATABASE() ORDER BY table_name")
	must(t, err)
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		must(t, rows.Scan(&name))
		names = append(names, name)
	}
	must(t, rows.Err())
	return names
}

func TestStandardTables(t *testing.T) {
	s, _ := testStore(t)
	want := []string{"calendar", "codes", "coverage", "finance", "finance_day", "finance_report", "gbbq", "locks", "progress", "refresh", "scan", "workday"}
	check := func() {
		t.Helper()
		slices.Sort(want)
		if got := tableNames(t, s); !slices.Equal(got, want) {
			t.Fatalf("tables=%v, want %v", got, want)
		}
	}
	check()
	cases := []struct {
		market       protocol.MarketID
		code, prefix string
	}{
		{"sh", "sh600000", "sh_stock"}, {"sh", "sh000001", "sh_index"}, {"sh", "sh510300", "sh_fund"},
		{"sz", "sz000001", "sz_stock"}, {"sz", "sz161725", "sz_fund"}, {"hk/stock", "00700", "hk_stock"},
		{"cff", "IF2609", "cff_future"},
	}
	for i, tc := range cases {
		c := model.Code{Market: tc.market, Code: tc.code}
		day := &model.KlineDay{Time: "2025-01-02", Close: float64(i + 1)}
		min := &model.KlineMinute{Time: "2025-01-02 09:31", Close: day.Close}
		must(t, s.ReplaceDayTail(c, day.Time, nil, []*model.KlineDay{day}))
		must(t, s.SaveMinute(c, 2025, "", []*model.KlineMinute{min}, nil))
		for _, suffix := range []string{"_day", "_minute_2025"} {
			table := tc.prefix + suffix
			want = append(want, table)
			var price float64
			must(t, s.db.QueryRow("SELECT close_price FROM "+quote(table)+" WHERE market=? AND code=?", c.Market, c.Code).Scan(&price))
			if price != day.Close {
				t.Fatal(table, price)
			}
		}
	}
	check()
}

func TestMissingYearsAndReopen(t *testing.T) {
	s, dsn := testStore(t)
	c := model.Code{Market: "sh", Code: "sh600000"}
	before := tableNames(t, s)
	if last, err := s.LastDay(c); err != nil || last != nil {
		t.Fatal(last, err)
	}
	if last, err := s.LastMinuteTime(c, 2025); err != nil || last != "" {
		t.Fatal(last, err)
	}
	if rows, err := s.QueryMinute(c, "2025-01-01 00:00", "2025-12-31 23:59"); err != nil || len(rows) > 0 {
		t.Fatal(rows, err)
	}
	must(t, s.SaveMinute(c, 2025, "", nil, nil))
	if !slices.Equal(before, tableNames(t, s)) {
		t.Fatal("空查询或空保存创建了行情表")
	}
	a := &model.KlineMinute{Time: "2024-12-31 23:59", Volume: 101, Source: "trade"}
	b := &model.KlineMinute{Time: "2026-01-01 00:00", Volume: 203}
	must(t, s.SaveMinute(c, 2024, "", []*model.KlineMinute{a}, nil))
	other, err := New(dsn)
	must(t, err)
	defer other.Close()
	previous, err := other.QueryMinute(c, "", "")
	must(t, err)
	if !reflect.DeepEqual(previous, []*model.KlineMinute{a}) {
		t.Fatal(previous)
	}
	must(t, s.ReplaceMinuteRange(c, 2026, storage.MinuteRange{From: b.Time, Before: "2027-01-01 00:00", Rows: []*model.KlineMinute{b}}))
	// 不把无关的同名备份表当作年份，也不缓存缺失的年表。
	_, err = s.db.Exec("CREATE TABLE sh_stock_minute_copy(id INT)")
	must(t, err)
	for _, tc := range []struct {
		from, end string
		want      []*model.KlineMinute
	}{
		{"", "", []*model.KlineMinute{a, b}},
		{a.Time, b.Time, []*model.KlineMinute{a, b}},
		{"2025-01-01 00:00", "", []*model.KlineMinute{b}},
		{"", "2025-12-31 23:59", []*model.KlineMinute{a}},
	} {
		got, err := other.QueryMinute(c, tc.from, tc.end)
		must(t, err)
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("range %s..%s: %v", tc.from, tc.end, got)
		}
	}
	if slices.Contains(tableNames(t, s), "sh_stock_minute_2025") {
		t.Fatal("跳过的年份被建表")
	}
	// 补入缺年。右端恰好是下一张表的首根，不能参与当年快照核对或删除。
	mid := &model.KlineMinute{Time: "2025-12-31 23:59", Volume: 150}
	must(t, other.ReplaceMinuteRange(c, 2025, storage.MinuteRange{From: mid.Time, Before: b.Time, Rows: []*model.KlineMinute{mid}}))
	got, err := s.QueryMinute(c, a.Time, b.Time)
	must(t, err)
	if !reflect.DeepEqual(got, []*model.KlineMinute{a, mid, b}) {
		t.Fatal("跨年边界读写错误", got)
	}
	if last, err := s.LastMinuteTime(c, 2026); err != nil || last != b.Time {
		t.Fatal(last, err)
	}
}

func TestExistingColumnTypes(t *testing.T) {
	s, dsn := testStore(t)
	c := model.Code{Market: "custom", Code: "ABC"}
	day := &model.KlineDay{Time: "2025-01-02", Close: 1}
	must(t, s.SaveDay(c, "", []*model.KlineDay{day}))
	_, err := s.db.Exec("ALTER TABLE custom_other_day MODIFY code VARCHAR(100) COLLATE utf8mb4_general_ci NOT NULL")
	must(t, err)
	other, err := New(dsn)
	must(t, err)
	defer other.Close()
	c.Code = "abc"
	if _, err := other.QueryDay(c, "", ""); err == nil {
		t.Error("读取接受了不区分大小写的代码列")
	}
	if err := other.SaveDay(c, "", []*model.KlineDay{{Time: day.Time, Close: 2}}); err == nil {
		t.Error("写入接受了不区分大小写的代码列")
	}
	var price float64
	must(t, s.db.QueryRow("SELECT close_price FROM custom_other_day").Scan(&price))
	if price != day.Close {
		t.Errorf("旧记录被覆盖，收盘价为 %v", price)
	}
	_, err = s.db.Exec("ALTER TABLE progress MODIFY mark_value INT NOT NULL")
	must(t, err)
	if bad, err := New(dsn); err == nil {
		bad.Close()
		t.Fatal("接受了无法保存 int64 指纹的进度表")
	}
}

func TestOrphanMinuteCoverage(t *testing.T) {
	s, dsn := testStore(t)
	a := model.Code{Market: "sz", Code: "sz000001"}
	b := model.Code{Market: "sz", Code: "sz000002"}
	rows := []*model.KlineMinute{{Time: "2025-01-02 09:31", Volume: 100}}
	old := &model.MinuteCoverage{From: "2025-01-01 00:00"}
	for _, c := range []model.Code{a, b} {
		must(t, s.SaveMinute(c, 2025, "", rows, old))
	}
	_, err := s.db.Exec("RENAME TABLE sz_stock_minute_2025 TO backup_2025")
	must(t, err)
	other, err := New(dsn)
	must(t, err)
	defer other.Close()
	check := func(db *Store, c model.Code, want *model.MinuteCoverage) {
		t.Helper()
		got, err := db.QueryMinuteCoverage(c, 2025)
		must(t, err)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s 覆盖为 %+v，期望 %+v", c.Code, got, want)
		}
	}
	check(s, a, nil)
	check(other, a, nil)
	if slices.Contains(tableNames(t, s), "sz_stock_minute_2025") {
		t.Fatal("读取覆盖时创建了年表")
	}
	// 同一 Store 重建年表，只补一段时不能复用旧年度标记。
	must(t, s.ReplaceMinuteRange(a, 2025, storage.MinuteRange{
		From: rows[0].Time, Before: "2025-01-03 00:00", Rows: rows,
	}))
	check(other, a, nil)
	check(other, b, nil)
	next := &model.MinuteCoverage{From: rows[0].Time}
	must(t, other.SaveMinute(b, 2025, "", rows, next))
	check(s, b, next)
	_, err = s.db.Exec("RENAME TABLE coverage TO backup_coverage")
	must(t, err)
	if _, err := s.QueryMinuteCoverage(b, 2025); err == nil {
		t.Fatal("覆盖表丢失应返回错误")
	}
}

func TestUnsafePartitionRejected(t *testing.T) {
	s, _ := testStore(t)
	c := model.Code{Market: "sz", Code: "sz000001"}
	_, err := s.db.Exec("CREATE TABLE sz_stock_minute_2025 (id INT) ENGINE=MyISAM")
	must(t, err)
	k := &model.KlineMinute{Time: "2025-01-02 09:31"}
	if err := s.SaveMinute(c, 2025, "", []*model.KlineMinute{k}, &model.MinuteCoverage{From: k.Time}); err == nil || !strings.Contains(err.Error(), "InnoDB") {
		t.Fatalf("未在写入前拒绝非事务表: %v", err)
	}
	if v, err := s.QueryMinuteCoverage(c, 2025); err != nil || v != nil {
		t.Fatal(v, err)
	}
	for _, y := range []int{0, 10000} {
		if _, err := s.LastMinuteTime(c, y); err == nil {
			t.Errorf("无效年份 %d", y)
		}
	}
}
