package sqlite

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage"
	"github.com/injoyai/tdx-pull/storage/internal/barwrite"
	"github.com/injoyai/tdx/v2/protocol"
	"xorm.io/xorm"
)

var _ storage.BarStore = (*PullStore)(nil)
var _ storage.DayRangeStore = (*PullStore)(nil)
var _ storage.DayTailStore = (*PullStore)(nil)
var _ storage.MinuteYearStore = (*PullStore)(nil)
var _ storage.MinuteRangeStore = (*PullStore)(nil)
var _ storage.DefinitionStore = (*PullStore)(nil)

// PullStore 保留一代码一日线库、一代码一年一分钟库的存储布局。
// 注入 Service 后仍由调用方关闭。
type PullStore struct {
	dir         string
	updatedDB   *xorm.Engine
	updateMu    sync.Mutex
	mu          sync.Mutex
	engines     map[string]*cachedEngine
	engineLimit int
	engineClock uint64
	closed      bool
}

// NewPull 打开 SQLite 存储；maxCachedEngines<=0 时默认缓存 32 个引擎。
func NewPull(dir string, maxCachedEngines int) (*PullStore, error) {
	if dir == "" {
		return nil, errors.New("pull: 数据根目录 Dir 不能为空")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := checkTimeFormat(dir); err != nil {
		return nil, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	db, err := Open(filepath.Join(dir, "updated.db"))
	if err != nil {
		return nil, err
	}
	if err := ensureTable(db, new(updateRecord)); err != nil {
		db.Close()
		return nil, err
	}
	if maxCachedEngines <= 0 {
		maxCachedEngines = 32
	}
	return &PullStore{dir: dir, updatedDB: db, engines: map[string]*cachedEngine{}, engineLimit: maxCachedEngines}, nil
}

func (s *PullStore) Identity() string { return s.dir }

func (s *PullStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	var err error
	for path, entry := range s.engines {
		if entry.refs == 0 {
			err = errors.Join(err, entry.db.Close())
			delete(s.engines, path)
		}
	}
	return errors.Join(err, s.updatedDB.Close())
}

// openDay 打开某代码日线库并建表（带引擎缓存）。
func (s *PullStore) openDay(code model.Code) (*xorm.Engine, func(), error) {
	if err := validateCode(code); err != nil {
		return nil, nil, err
	}
	return s.engine(dayFile(code, s.dir), new(model.KlineDay))
}

// openMinute 打开某代码指定年份分钟线库并建表（带引擎缓存）。
func (s *PullStore) openMinute(code model.Code, year int) (*xorm.Engine, func(), error) {
	if err := validateMinuteCode(code, year); err != nil {
		return nil, nil, err
	}
	return s.engine(minuteFile(code, s.dir, year), new(model.KlineMinute))
}

// DayFile 返回某代码日线文件路径；不安全的市场或代码返回空字符串。
func (s *PullStore) DayFile(code model.Code) string { return dayFile(code, s.dir) }

// MinuteFile 返回某代码指定年份分钟线文件路径；非法代码或年份返回空字符串。
func (s *PullStore) MinuteFile(code model.Code, year int) string {
	return minuteFile(code, s.dir, year)
}

// QueryDay 查询某代码日线，按时间范围（升序）；库不存在时返回空，读取失败返回错误。
// start/end 为空字符串时表示不限制该端。
func (s *PullStore) QueryDay(code model.Code, start, end string) ([]*model.KlineDay, error) {
	if err := validateCode(code); err != nil {
		return nil, err
	}
	if err := model.ValidateTimeRange(start, end, time.DateOnly); err != nil {
		return nil, err
	}
	ok, err := fileExists(dayFile(code, s.dir))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	db, release, err := s.openDay(code)
	if err != nil {
		return nil, err
	}
	defer release()
	rows, err := queryDay(db, start, end)
	return rows, err
}

// LastDayTime 查询某代码日线库内最后一条记录的源时间；空库返回空字符串，读取失败返回错误。
func (s *PullStore) LastDayTime(code model.Code) (string, error) {
	last, err := s.LastDay(code)
	if err != nil || last == nil {
		return "", err
	}
	return last.Time, nil
}

// LastDay 读取最新日线快照，缺库或空表返回 nil。
func (s *PullStore) LastDay(code model.Code) (*model.KlineDay, error) {
	if err := validateCode(code); err != nil {
		return nil, err
	}
	ok, err := fileExists(s.DayFile(code))
	if err != nil || !ok {
		return nil, err
	}
	db, release, err := s.openDay(code)
	if err != nil {
		return nil, err
	}
	defer release()
	return lastDay(db)
}

// LastMinuteTime 查询某代码指定年份分钟库内最后一条记录的源时间；空库返回空字符串，读取失败返回错误。
func (s *PullStore) LastMinuteTime(code model.Code, year int) (string, error) {
	if err := validateMinuteCode(code, year); err != nil {
		return "", err
	}
	ok, err := minuteFileExists(code, s.dir, year)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	db, release, err := s.openMinute(code, year)
	if err != nil {
		return "", err
	}
	defer release()
	return LastTime(db, new(model.KlineMinute))
}

// SaveDay 打开某代码日线库并增量写入（删除 Time>=from 后插入，事务内幂等）。
// 空数据直接跳过（不打开库文件，避免创建空库）。
func (s *PullStore) SaveDay(code model.Code, from string, ks []*model.KlineDay) error {
	return s.saveDay(code, from, nil, ks, false)
}

// ReplaceDayTail 在同一事务中核对最新日线并替换尾部，previous 为 nil 表示预期空表。
func (s *PullStore) ReplaceDayTail(code model.Code, from string, previous *model.KlineDay, rows []*model.KlineDay) error {
	return s.saveDay(code, from, previous, rows, true)
}

func (s *PullStore) saveDay(code model.Code, from string, previous *model.KlineDay, ks []*model.KlineDay, checkTail bool) error {
	if err := validateCode(code); err != nil {
		return err
	}
	if len(ks) == 0 {
		return nil
	}
	if err := barwrite.ValidateDays(from, previous, ks, checkTail); err != nil {
		return err
	}
	db, release, err := s.openDay(code)
	if err != nil {
		return err
	}
	defer release()
	return transaction(db, func(session *xorm.Session) error {
		if checkTail {
			current, err := lastDay(session)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(current, previous) {
				return storage.ErrDayTailChanged
			}
		}
		return writeDay(session, from, ks)
	})
}

func (s *PullStore) ApplyDayRange(code model.Code, b storage.DayRange) error {
	if len(b.Rows) == 0 {
		return nil
	}
	if err := barwrite.ValidateDayRange(b); err != nil {
		return err
	}
	db, release, err := s.openDay(code)
	if err != nil {
		return err
	}
	defer release()
	return transaction(db, func(tx *xorm.Session) error {
		current, err := queryDay(tx, b.From, b.Through)
		if err != nil {
			return err
		}
		keys, err := barwrite.DayReplacements(b, current)
		if err != nil {
			return err
		}
		if err := insertBatch(1, func(start, end int) error {
			_, err := tx.In("Time", keys[start:end]).Delete(new(model.KlineDay))
			return err
		}, len(keys)); err != nil {
			return err
		}
		return insertDays(tx, b.Rows)
	})
}

// SaveMinute 原子保存分钟数据及仍然有效的分笔覆盖标记。
func (s *PullStore) SaveMinute(code model.Code, year int, from string, ks []*model.KlineMinute, coverage *model.MinuteCoverage) error {
	return s.saveMinutes(code, year, storage.MinuteRange{From: from, Rows: ks, Coverage: coverage}, false)
}

// ReplaceMinuteRange 在同一事务内核对快照并替换指定范围。
func (s *PullStore) ReplaceMinuteRange(code model.Code, year int, batch storage.MinuteRange) error {
	if len(batch.Rows) == 0 {
		return nil
	}
	return s.saveMinutes(code, year, batch, true)
}

func (s *PullStore) saveMinutes(code model.Code, year int, batch storage.MinuteRange, check bool) error {
	if err := validateMinuteCode(code, year); err != nil {
		return err
	}
	if len(batch.Rows) == 0 {
		return nil
	}
	if check {
		if err := barwrite.ValidateMinutes(year, batch, true); err != nil {
			return err
		}
	} else {
		// 旧库的普通删尾允许只带 From 的历史分笔标记。
		if err := model.ValidateMinutes(year, batch.From, batch.Rows); err != nil {
			return err
		}
		if batch.Coverage != nil {
			if err := model.ValidateTimeRange(batch.Coverage.From, "", protocol.TimeLayout); err != nil {
				return err
			}
		}
	}
	db, release, err := s.openMinute(code, year)
	if err != nil {
		return err
	}
	defer release()
	return saveMinuteRows(db, batch)
}

// MinuteExists 判断某代码指定年份的分钟线文件是否已存在；文件系统错误按不存在处理。
// 需要区分“不存在”和“读取失败”时使用内部带错误返回的检查。
func (s *PullStore) MinuteExists(code model.Code, year int) bool {
	ok, _ := minuteFileExists(code, s.dir, year)
	return ok
}

// minuteYears 只列出该证券的候选年库。ReadDir 按文件名排序，年份固定四位。
func (s *PullStore) minuteYears(code model.Code) ([]int, error) {
	if err := validateCode(code); err != nil {
		return nil, err
	}
	files, err := listFiles(filepath.Dir(minuteFile(code, s.dir, 2000)), ".db")
	if err != nil {
		return nil, err
	}
	var years []int
	for _, file := range files {
		var y int
		name := filepath.Base(file)
		if len(name) < 7 {
			continue
		}
		if _, err := fmt.Sscanf(name[len(name)-7:], "%d.db", &y); err == nil && file == minuteFile(code, s.dir, y) {
			years = append(years, y)
		}
	}
	return years, nil
}

func (s *PullStore) FirstMinuteYear(code model.Code) (int, error) {
	years, err := s.minuteYears(code)
	if err != nil {
		return 0, err
	}
	for _, year := range years {
		last, err := s.LastMinuteTime(code, year)
		if err != nil {
			return 0, err
		}
		if last != "" {
			return year, nil
		}
	}
	return 0, nil
}

// QueryMinute 查询某代码分钟线，自动按年定位文件并拼接（升序）；不存在的年份跳过，读取失败返回错误。
// start/end 为空字符串时表示不限制该端。
func (s *PullStore) QueryMinute(code model.Code, start, end string) ([]*model.KlineMinute, error) {
	if err := model.ValidateTimeRange(start, end, protocol.TimeLayout); err != nil {
		return nil, err
	}
	years, err := s.minuteYears(code)
	if err != nil {
		return nil, err
	}
	out := []*model.KlineMinute{}
	startYear, endYear := minMaxYear(start, end)
	for _, year := range years {
		if year < startYear || year > endYear {
			continue
		}
		db, release, err := s.openMinute(code, year)
		if err != nil {
			return nil, err
		}
		ls, err := queryMin(db, start, end)
		release()
		if err != nil {
			return nil, err
		}
		out = append(out, ls...)
	}
	return out, nil
}

// minMaxYear 返回查询区间覆盖的年份范围；空字符串端点不限制。
func minMaxYear(start, end string) (int, int) {
	startYear, endYear := 0, 9999
	if start != "" {
		fmt.Sscanf(start[:4], "%d", &startYear)
	}
	if end != "" {
		fmt.Sscanf(end[:4], "%d", &endYear)
	}
	return startYear, endYear
}

// fileExists 返回文件是否存在；仅“确实不存在”视为缺数据，其他文件系统错误返回给调用方。
func fileExists(filename string) (bool, error) {
	_, err := os.Stat(filename)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// minuteFileExists 检查分钟线文件是否存在，保留文件系统错误。
func minuteFileExists(code model.Code, dir string, year int) (bool, error) {
	return fileExists(minuteFile(code, dir, year))
}

// listFiles 列出目录内指定后缀的普通文件；目录不存在返回空，其他读取错误返回给调用方。
func listFiles(dir, suffix string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	files := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), suffix) {
			continue
		}
		files = append(files, filepath.Join(dir, entry.Name()))
	}
	return files, nil
}
