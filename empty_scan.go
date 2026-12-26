package pull

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"time"

	"github.com/injoyai/tdx-pull/model"
)

// MinuteYearRecentlyEmpty 检查最近 7 天的空历史扫描；更早范围和时钟回退不复用。
func (b Bars) MinuteYearRecentlyEmpty(code model.Code, year int, from string, now time.Time) (bool, error) {
	if err := b.service.checkOpen(); err != nil {
		return false, err
	}
	if err := model.ValidateTimeRange(from, "", "2006-01-02 15:04"); err != nil {
		return false, err
	}
	scan, err := b.minuteScan(code, year, now, false)
	return scan != nil && scan.From <= from, err
}

func (b Bars) minuteScan(code model.Code, year int, now time.Time, unbounded bool) (*model.MinuteEmptyScan, error) {
	scan, err := b.service.store.LoadMinuteEmptyScan(code, year)
	if err != nil || scan == nil {
		return nil, err
	}
	if !validScan(scan.CheckedAt, now, unbounded) {
		return nil, nil
	}
	return scan, nil
}

// 不限起点的自动更新复用已查空的历史范围。本地已有记录时还要单独核对快照。
func validScan(checkedAt int64, now time.Time, unbounded bool) bool {
	age := now.Sub(time.Unix(checkedAt, 0))
	return checkedAt > 0 && age >= 0 && (unbounded || age < 7*24*time.Hour)
}

// 原生查空时本地可能已有记录。把扫描时间、范围和请求前快照一起核对，
// 防止旧扫描、并发补写或仅更正中间记录时跳过复查。每个证券每年只保留一个指纹。
func (t minuteTarget) scanFingerprint(code model.Code, checkedAt int64) (string, int64, error) {
	h := sha256.New()
	enc := json.NewEncoder(h)
	if err := enc.Encode([]any{t.from, checkedAt, t.coverage}); err != nil {
		return "", 0, err
	}
	for _, row := range t.previous {
		if err := enc.Encode(row); err != nil {
			return "", 0, err
		}
	}
	key := fmt.Sprintf("pull:minute-snapshot:%s:%s:%04d", code.Market, code.Code, t.year)
	return key, int64(binary.BigEndian.Uint64(h.Sum(nil))), nil
}

// 原生分钟为空仍可能有交易日。用独立进度键记录补线也检查过的空范围。
func fallbackScanKey(code model.Code, year int, from string) string {
	return fmt.Sprintf("pull:minute-fallback:%s:%s:%04d:%s", code.Market, code.Code, year, from)
}

func (b Bars) fallbackScan(code model.Code, year int, now time.Time, unbounded bool) (*model.MinuteEmptyScan, error) {
	for _, from := range []string{"", fmt.Sprintf("%04d-01-01 00:00", year)} {
		at, ok, err := b.service.store.LoadUpdate(fallbackScanKey(code, year, from))
		if err != nil {
			return nil, err
		}
		if ok && validScan(at, now, unbounded) {
			return &model.MinuteEmptyScan{From: from, CheckedAt: at}, nil
		}
	}
	return nil, nil
}

// SaveMinuteEmptyScan 仅记录成功的空历史扫描，不能缓存失败请求。
func (b Bars) SaveMinuteEmptyScan(code model.Code, year int, from string, now time.Time) error {
	if err := b.service.checkOpen(); err != nil {
		return err
	}
	if err := model.ValidateTimeRange(from, "", "2006-01-02 15:04"); err != nil {
		return err
	}
	return b.service.store.SaveMinuteEmptyScan(code, year, model.MinuteEmptyScan{From: from, CheckedAt: now.Unix()})
}
