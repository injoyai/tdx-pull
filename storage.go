package pull

import (
	"fmt"
	"net"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx/v2/protocol"
)

func (s *Service) checkOpen() error {
	if s == nil {
		return fmt.Errorf("pull: service 未初始化")
	}
	if s.closed.Load() {
		return net.ErrClosed
	}
	if s.store == nil {
		return fmt.Errorf("pull: 行情同步需要 Store")
	}
	return s.Context().Err()
}

// Bars 提供同步期间的行情读写与覆盖校验，沿用所属服务的关闭和取消状态。
type Bars struct {
	service *Service
}

// Bars 供自定义 Unit 读写行情。调用方持有的存储仍可独立查询。
func (s *Service) Bars() Bars { return Bars{service: s} }

func (b Bars) LastDayTime(code model.Code) (string, error) {
	if err := b.service.checkOpen(); err != nil {
		return "", err
	}
	return b.service.store.LastDayTime(code)
}

func (b Bars) LastMinuteTime(code model.Code, year int) (string, error) {
	if err := b.service.checkOpen(); err != nil {
		return "", err
	}
	return b.service.store.LastMinuteTime(code, year)
}

func (b Bars) QueryDay(code model.Code, start, end string) ([]*model.KlineDay, error) {
	if err := b.service.checkOpen(); err != nil {
		return nil, err
	}
	if err := model.ValidateTimeRange(start, end, time.DateOnly); err != nil {
		return nil, err
	}
	return b.service.store.QueryDay(code, start, end)
}

// QueryMinute 按源日期时分查询闭区间。SQLite 按时间键升序返回，同一源日期内凌晨排在夜盘之前。
// 聚合跨午夜品种时，请查全所需时段，再用 aggregate.MinuteToSessions 按交易顺序合并。
func (b Bars) QueryMinute(code model.Code, start, end string) ([]*model.KlineMinute, error) {
	if err := b.service.checkOpen(); err != nil {
		return nil, err
	}
	if err := model.ValidateTimeRange(start, end, protocol.TimeLayout); err != nil {
		return nil, err
	}
	return b.service.store.QueryMinute(code, start, end)
}

func (b Bars) SaveDay(code model.Code, from string, rows []*model.KlineDay) error {
	if err := b.service.checkOpen(); err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	if err := model.ValidateDays(from, rows); err != nil {
		return err
	}
	return b.service.store.SaveDay(code, from, rows)
}

func (b Bars) SaveMinute(code model.Code, year int, from string, rows []*model.KlineMinute) error {
	if err := b.service.checkOpen(); err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	if err := model.ValidateMinutes(year, from, rows); err != nil {
		return err
	}
	return b.service.store.SaveMinute(code, year, from, rows, nil)
}
