package pull

import (
	"fmt"
	"slices"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
)

// stdUnit 标准行情(7709)市场的基础实现：直接使用连接池和元数据缓存。
// 负责原始行情适配与增量边界，分页结果通过 Service 存储。
type stdUnit struct {
	name protocol.MarketID // 市场标识（protocol.MarketID 枚举）
}

func (u *stdUnit) Name() string { return u.name.String() }

func (u *stdUnit) Identity() string { return u.name.Identity() }

// Codes 从同一份标准代码元数据筛选新增的国内品种。
func (u *stdUnit) Codes(s *Service) ([]model.Code, error) {
	list, err := s.DiscoverCodes()
	if err != nil {
		return nil, err
	}
	out := []model.Code{}
	for _, code := range list {
		if code.Market == u.name {
			out = append(out, code)
		}
	}
	if u.name.DiscoversBlocks() {
		blocks, err := u.blockCodes(s)
		if err != nil {
			return nil, err
		}
		out = append(out, blocks...)
	}
	return out, nil
}

func (u *stdUnit) pool(s *Service) (tdx.ClientPool[tdx.StClient], error) {
	p := s.Pool()
	if p == nil {
		return nil, fmt.Errorf("pull: 市场 %s 需要配置 Pool（标准行情7709连接池）", u.name)
	}
	return p, nil
}

func dayUntil(s *Service, pool tdx.ClientPool[tdx.StClient], i protocol.Instrument, from string) ([]tdx.Kline, error) {
	category, err := dayCategory(i)
	if err != nil {
		return nil, err
	}
	var days []tdx.Kline
	err = doRequest(s.Context(), pool, func(c tdx.StClient) error {
		resp, err := c.GetKlineUntil(category, i.QueryCode(), func(k tdx.Kline) bool { return k.Time <= from })
		if err != nil {
			return err
		}
		days = resp.List
		return nil
	})
	return days, err
}

func (u *stdUnit) minUntil(c tdx.CommonClient, code string, from string) ([]tdx.Kline, error) {
	resp, err := c.GetKlineMinuteUntil(code, func(k tdx.Kline) bool { return k.Time <= from })
	if err != nil {
		return nil, err
	}
	return resp.List, nil
}

// ---- FetchDay 通用实现：仅保存原始行情 ----

func (u *stdUnit) FetchDay(s *Service, code model.Code) error {
	_, err := u.FetchDayResult(s, code)
	return err
}

func (u *stdUnit) FetchDayResult(s *Service, code model.Code) (FetchResult, error) {
	if code.Market != u.name {
		return FetchResult{Known: true}, fmt.Errorf("pull: 证券 %s 不属于市场 %s", code.Key(), u.name)
	}
	i, err := code.Instrument()
	if err != nil {
		return FetchResult{Known: true}, err
	}
	pool, err := u.pool(s)
	if err != nil {
		return FetchResult{Known: true}, err
	}
	return pullDaysResult(s, code, func(from string) ([]tdx.Kline, error) {
		return dayUntil(s, pool, i, from)
	})
}

// FetchMinute 将全部待补年份合并为一次分页，股票/ETF 集合竞价也只拆分一次。
func (u *stdUnit) FetchMinute(s *Service, code model.Code) error {
	_, err := u.FetchMinuteResult(s, code)
	return err
}

func (u *stdUnit) FetchMinuteResult(s *Service, code model.Code) (FetchResult, error) {
	if code.Market != u.name {
		return FetchResult{Known: true}, fmt.Errorf("pull: 证券 %s 不属于市场 %s", code.Key(), u.name)
	}
	pool, err := u.pool(s)
	if err != nil {
		return FetchResult{Known: true}, err
	}
	var fallback *minuteFallback
	i, err := code.Instrument()
	if err != nil {
		return FetchResult{Known: true}, err
	}
	info, _ := i.Rules()
	query := i.QueryCode()
	plan := s.minutePlan(i, info)
	if slices.Contains(plan.steps, MinuteStep(TradeFallback)) {
		fallback = &minuteFallback{
			rules: &info,
			steps: plan.steps,
			first: make(map[string]tdx.Kline),
			days: func(from time.Time) ([]tdx.Kline, error) {
				return dayUntil(s, pool, i, from.Format(time.DateOnly))
			},
			trades: func(day time.Time) (*tdx.TradeResp, error) {
				return loadMinuteTrades(s, pool, i, info, day.Format("20060102"))
			},
		}
	}
	return pullMinuteBatch(s, code, time.Now(), plan, func(from string, _ map[string]struct{}, plan minutePlan) ([]*model.KlineMinute, error) {
		if !s.end.IsZero() {
			return fetchMinuteRange(s, pool, i, info, plan, fallback)
		}
		var ks []tdx.Kline
		err := doRequest(s.Context(), pool, func(c tdx.StClient) error {
			var err error
			if fallback != nil {
				// 延后到逐日补线时再拆竞价，避免同一天的分笔请求两次。
				resp, err := c.GetKlineUntil(protocol.TypeKlineMinute, query, func(k tdx.Kline) bool { return k.Time <= from })
				if err != nil {
					return err
				}
				ks = resp.List
				return nil
			}
			ks, err = u.minUntil(c, query, from)
			return err
		})
		if err != nil {
			return nil, err
		}
		return minuteRows(s, pool, i, info, plan, ks, fallback)
	}, fallback)
}

func minuteRow(k tdx.Kline) *model.KlineMinute {
	return &model.KlineMinute{Time: k.Time, Open: k.Open, High: k.High, Low: k.Low, Close: k.Close, Volume: k.Volume, Amount: k.Amount}
}
