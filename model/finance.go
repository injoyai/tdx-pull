package model

import (
	"fmt"
	"time"

	"github.com/injoyai/tdx/v2/protocol"
)

type FinanceInfo = protocol.FinanceInfo

// FinanceSnapshot 按完整证券代码保存最新基本面，保留 SDK 返回的市场号和原始代码。
type FinanceSnapshot struct {
	Codes     []string
	Rows      map[string]FinanceInfo
	FetchedAt time.Time
}

// ValidateScope 校验请求范围和已有记录的归属，允许部分证券尚未同步。
func (s FinanceSnapshot) ValidateScope() error {
	if len(s.Codes) == 0 {
		return fmt.Errorf("model: 基本面快照缺少证券范围")
	}
	seen := make(map[string]bool, len(s.Codes))
	for _, code := range s.Codes {
		i, err := protocol.MFinance.ParseInstrument(code)
		if err != nil {
			return err
		}
		route, ok := i.Exchange.Route()
		if !ok || route.Protocol != protocol.ProtocolStandard || i.QueryCode() != code || seen[code] {
			return fmt.Errorf("model: 无效或重复的基本面证券 %s", code)
		}
		if row, ok := s.Rows[code]; ok && (row.Market != i.Exchange.Uint8() || row.Code != i.Code) {
			return fmt.Errorf("model: 基本面记录与证券 %s 不符", code)
		}
		seen[code] = true
	}
	for code := range s.Rows {
		if !seen[code] {
			return fmt.Errorf("model: 基本面记录超出证券范围 %s", code)
		}
	}
	return nil
}

// Validate 只允许完整快照替换指定范围，空响应不能清除已有记录。
func (s FinanceSnapshot) Validate() error {
	if err := s.ValidateScope(); err != nil {
		return err
	}
	if s.FetchedAt.IsZero() || len(s.Rows) != len(s.Codes) {
		return fmt.Errorf("model: 基本面快照缺少记录或刷新时间")
	}
	return nil
}
