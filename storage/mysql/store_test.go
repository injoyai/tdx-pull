package mysql

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	driver "github.com/go-sql-driver/mysql"
	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage"
	"github.com/injoyai/tdx-pull/storage/storagetest"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// 不选择已有数据库。只删除本次 CREATE 成功的随机测试库。
func testStore(t *testing.T) (*Store, string) {
	t.Helper()
	dsn := os.Getenv("TDX_PULL_MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("需要隔离实例的 TDX_PULL_MYSQL_TEST_DSN")
	}
	cfg, err := driver.ParseDSN(dsn)
	if err != nil || cfg.DBName != "" {
		t.Fatal("测试 DSN 必须有效且不能指定数据库")
	}
	admin, err := sql.Open("mysql", dsn)
	must(t, err)
	t.Cleanup(func() { admin.Close() })
	var id [12]byte
	_, err = rand.Read(id[:])
	must(t, err)
	cfg.DBName = fmt.Sprintf("pull_test_%x", id)
	_, err = admin.Exec("CREATE DATABASE " + cfg.DBName)
	must(t, err)
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE " + cfg.DBName); err != nil {
			t.Error(err)
		}
	})
	s, err := New(cfg.FormatDSN())
	must(t, err)
	t.Cleanup(func() { s.Close() })
	if cfg.Passwd != "" && strings.Contains(s.Identity(), cfg.Passwd) {
		t.Fatal("Identity 包含密码")
	}
	return s, cfg.FormatDSN()
}

func failInsert(t *testing.T, s *Store, table string) {
	t.Helper()
	_, err := s.db.Exec("CREATE TRIGGER fail_" + table + " BEFORE INSERT ON " + table + " FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='contract failure'")
	must(t, err)
	t.Cleanup(func() {
		if _, err := s.db.Exec("DROP TRIGGER fail_" + table); err != nil {
			t.Error(err)
		}
	})
}

func TestBarStore(t *testing.T) {
	storagetest.Run(t, func(t *testing.T) storagetest.Fixture {
		s, _ := testStore(t)
		return storagetest.Fixture{Store: s, Fail: func(t *testing.T, f storagetest.Failure) {
			table := map[storagetest.FailurePoint]string{storagetest.DayInsert: "sz_stock_day", storagetest.MinuteInsert: fmt.Sprintf("sz_stock_minute_%04d", f.Year), storagetest.CoverageWrite: "coverage"}[f.Point]
			failInsert(t, s, table)
		}}
	})
}

func TestConditionalWrites(t *testing.T) {
	s, dsn := testStore(t)
	other, err := New(dsn)
	must(t, err)
	defer other.Close()
	if s.Identity() != other.Identity() {
		t.Fatal("同一数据集身份不一致")
	}
	c := model.Code{Market: "sz", Code: "sz000001"}
	// 两个独立连接池同时提交空快照，只能有一个成功。
	run := func(conflict error, fn func(*Store) error) {
		t.Helper()
		result := make(chan error, 2)
		for _, db := range []*Store{s, other} {
			go func() { result <- fn(db) }()
		}
		a, b := <-result, <-result
		if a == nil {
			a, b = b, a
		}
		if !errors.Is(a, conflict) || b != nil {
			t.Fatalf("并发写入 %v / %v", a, b)
		}
	}
	run(storage.ErrDayRangeChanged, func(db *Store) error {
		other := model.Code{Market: "sz", Code: "sz000002"}
		return db.ApplyDayRange(other, storage.DayRange{From: "2025-01-03", Through: "2025-01-03", Rows: []*model.KlineDay{{Time: "2025-01-03", Close: 12}}})
	})
	day := &model.KlineDay{Time: "2025-01-03", Close: 12}
	run(storage.ErrDayTailChanged, func(db *Store) error { return db.ReplaceDayTail(c, day.Time, nil, []*model.KlineDay{day}) })
	zero := 0.0
	updated := *day
	updated.Amount = &zero
	must(t, other.ReplaceDayTail(c, day.Time, day, []*model.KlineDay{&updated}))
	if !errors.Is(s.ReplaceDayTail(c, day.Time, day, []*model.KlineDay{day}), storage.ErrDayTailChanged) {
		t.Fatal("未区分零成交额和缺失")
	}
	got, err := s.LastDay(c)
	must(t, err)
	if !reflect.DeepEqual(got, &updated) {
		t.Fatal(got)
	}
	rows := []*model.KlineMinute{{Time: "2025-01-03 09:30", Volume: 100}, {Time: "2025-01-03 09:31", Volume: 200}, {Time: "2025-01-03 09:32", Volume: 300}}
	cov := &model.MinuteCoverage{From: rows[0].Time, Through: "2025-01-03 09:33", TradeFallback: true, IntradayVolumeChecked: true}
	run(storage.ErrMinuteRangeChanged, func(db *Store) error {
		return db.ReplaceMinuteRange(c, 2025, storage.MinuteRange{From: cov.From, Before: cov.Through, Rows: rows, Coverage: cov})
	})
	must(t, s.SaveMinute(c, 2025, "", rows, nil))
	change := &model.KlineMinute{Time: rows[1].Time, Volume: 201}
	b := storage.MinuteRange{From: rows[1].Time, Before: rows[2].Time, Previous: rows[1:2], Rows: []*model.KlineMinute{change}}
	if !errors.Is(other.ReplaceMinuteRange(c, 2025, b), storage.ErrMinuteRangeChanged) {
		t.Fatal("未拒绝过期覆盖")
	}
	b.PreviousCoverage = cov
	must(t, other.ReplaceMinuteRange(c, 2025, b))
	left, err := s.QueryMinuteCoverage(c, 2025)
	must(t, err)
	if left == nil || !left.IntradayVolumeChecked || left.Through != change.Time {
		t.Fatal(left)
	}
	b.PreviousCoverage = left
	if !errors.Is(s.ReplaceMinuteRange(c, 2025, b), storage.ErrMinuteRangeChanged) {
		t.Fatal("未拒绝过期分钟")
	}
	must(t, s.Close())
	reopened, err := New(dsn)
	must(t, err)
	defer reopened.Close()
	gotRows, err := reopened.QueryMinute(c, "", "")
	must(t, err)
	if !reflect.DeepEqual(gotRows, []*model.KlineMinute{rows[0], change, rows[2]}) {
		t.Fatal(gotRows)
	}
}

func TestDefinition(t *testing.T) {
	s, _ := testStore(t)
	const key = "pull:definition:custom"
	ch := make(chan error, 2)
	for _, token := range []int64{-1, -2} {
		go func() { ch <- s.SaveUpdate(key, token) }()
	}
	a, b := <-ch, <-ch
	if (a == nil) == (b == nil) {
		t.Fatal(a, b)
	}
	v, has, err := s.LoadUpdate(key)
	must(t, err)
	if !has || (v != -1 && v != -2) {
		t.Fatal(v)
	}
	ok, err := s.BindDefinition(key, v)
	must(t, err)
	if !ok {
		t.Fatal("无法复用已绑定指纹")
	}
}

func TestNonTransactionalTable(t *testing.T) {
	s, dsn := testStore(t)
	_, err := s.db.Exec("ALTER TABLE `workday` ENGINE=MyISAM")
	must(t, err)
	other, err := New(dsn)
	if err == nil {
		other.Close()
		t.Fatal("非事务表无法保证日历写入失败后回滚")
	}
}

func TestUnverifiedMinuteEdit(t *testing.T) {
	s, _ := testStore(t)
	c := model.Code{Market: "sz", Code: "sz000001"}
	rows := []*model.KlineMinute{{Time: "2025-01-03 09:30", Volume: 100}, {Time: "2025-01-03 09:32", Volume: 300}}
	cov := &model.MinuteCoverage{From: rows[0].Time, Through: "2025-01-03 09:33", TradeFallback: true, IntradayVolumeChecked: true}
	must(t, s.SaveMinute(c, 2025, "", rows, cov))
	// 删尾起点在覆盖之外，但新插入的一条位于旧覆盖中间。
	change := &model.KlineMinute{Time: "2025-01-03 09:31", Volume: 200}
	must(t, s.SaveMinute(c, 2025, cov.Through, []*model.KlineMinute{change}, nil))
	left, err := s.QueryMinuteCoverage(c, 2025)
	must(t, err)
	if left == nil || left.Through != change.Time {
		t.Fatal(left)
	}
}

func TestMissingWriteLockKey(t *testing.T) {
	base, dsn := testStore(t)
	_, err := base.db.Exec("ALTER TABLE `locks` DROP PRIMARY KEY")
	must(t, err)
	other, err := New(dsn)
	if err == nil {
		other.Close()
		t.Fatal("缺少唯一键的锁表不能保证不同连接的快照互斥")
	}
}
