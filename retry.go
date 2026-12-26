package pull

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"time"

	"github.com/injoyai/tdx-pull/storage"
	"github.com/injoyai/tdx/v2"
)

var errRequestDisconnected = errors.New("pull: 请求期间连接关闭")

// SDK 在等待响应时断线也会返回 net.ErrClosed。只标记借到客户端后的请求错误，
// 保留连接池、存储和业务回调主动关闭的语义。
func doRequest[T tdx.CommonClient](ctx context.Context, pool tdx.ClientPool[T], fn func(T) error) error {
	return pool.DoContext(ctx, func(c T) error {
		err := fn(c)
		if errors.Is(err, net.ErrClosed) {
			return fmt.Errorf("%w: %w", errRequestDisconnected, err)
		}
		return err
	})
}

func retryable(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, net.ErrClosed) {
		return errors.Is(err, errRequestDisconnected)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var network net.Error
	if errors.As(err, &network) && network.Timeout() {
		return true
	}
	var temporary interface{ Temporary() bool }
	return errors.As(err, &temporary) && temporary.Temporary()
}

func (s *Service) retryWait(ctx context.Context, attempt int) error {
	delay := s.cfg.RetryDelay
	if delay <= 0 {
		delay = 5 * time.Second
	}
	for i := 0; i < attempt && delay < 30*time.Second; i++ {
		delay = min(delay*2, 30*time.Second)
	}
	timer := time.NewTimer(min(delay, 30*time.Second))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// retryStage 首次失败在原任务内重试一次，返回 true 表示留到市场下一轮。
func (s *Service) retryStage(ctx context.Context, u Unit, e *Event) bool {
	for {
		if e.Err = ctx.Err(); e.Err != nil {
			return false
		}
		if s.closed.Load() {
			e.Err = net.ErrClosed
			return false
		}
		e.Attempts++
		if unit, ok := u.(ResultUnit); ok {
			if e.Stage == StageDay {
				e.Result, e.Err = unit.FetchDayResult(s, e.Code)
			} else {
				e.Result, e.Err = unit.FetchMinuteResult(s, e.Code)
			}
		} else if e.Stage == StageDay {
			e.Err = u.FetchDay(s, e.Code)
		} else {
			e.Err = u.FetchMinute(s, e.Code)
		}
		if err := ctx.Err(); err != nil {
			e.Err = err
			return false
		}
		if e.Err == nil || e.Attempts >= s.retry || s.closed.Load() {
			return false
		}
		conflict := (e.Stage == StageDay && (errors.Is(e.Err, storage.ErrDayTailChanged) || errors.Is(e.Err, storage.ErrDayRangeChanged))) ||
			(e.Stage == StageMinute && (errors.Is(e.Err, storage.ErrMinuteRangeChanged) || errors.Is(e.Err, errMinuteRulesChanged)))
		if !conflict && !retryable(e.Err) {
			return false
		}
		if e.Attempts > 1 {
			return true
		}
		if err := s.retryWait(ctx, 0); err != nil {
			e.Err = err
			return false
		}
	}
}
