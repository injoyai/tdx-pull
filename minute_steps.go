package pull

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
	"github.com/injoyai/tdx/v2/protocol/market"
)

// MinuteStep 是服务内按声明顺序运行的分钟处理步骤。
type MinuteStep interface{ minuteName() string }

type minuteBuiltin string

const (
	// SplitAuction 从原生首分钟拆出开盘竞价。
	SplitAuction minuteBuiltin = "SplitAuction"
	// TradeFallback 按日线日期使用历史分笔补齐缺失分钟。
	TradeFallback minuteBuiltin = "TradeFallback"
)

func (b minuteBuiltin) minuteName() string { return string(b) }

// MinuteFunc 修改当日分钟副本。补线完成后只能修改四价和成交额。
type MinuteFunc func(*MinuteContext) error

func (MinuteFunc) minuteName() string { return "func" }

// MinuteContext 仅在回调期间有效。Trades 按需读取当日分笔，返回业务字段副本。
type MinuteContext struct {
	Instrument protocol.Instrument
	Date       string // YYYY-MM-DD
	Bars       []model.KlineMinute
	Trades     func() ([]MinuteTrade, error)
}

// MinuteTrade 使用统一客户端的价格和业务量，时间为该日的 HH:MM:SS。
type MinuteTrade struct {
	Time   string
	Price  *float64
	Volume int64
	Amount *float64
}

func cloneSteps(src map[protocol.MarketID][]MinuteStep) map[protocol.MarketID][]MinuteStep {
	if src == nil {
		return nil
	}
	dst := make(map[protocol.MarketID][]MinuteStep, len(src))
	for id, steps := range src {
		dst[id] = slices.Clone(steps)
	}
	return dst
}

func validateSteps(id protocol.MarketID, steps []MinuteStep) error {
	ex, ok := id.Exchange()
	if !ok {
		return fmt.Errorf("pull: 未定义的分钟市场 %s", id)
	}
	route, _ := ex.Route()
	for j, step := range steps {
		switch v := step.(type) {
		case minuteBuiltin:
			if route.Protocol != protocol.ProtocolStandard || !route.Session.AuctionMinute() {
				return fmt.Errorf("pull: 市场 %s 不支持 %s", id, v)
			}
			if slices.Contains(steps[:j], step) {
				return fmt.Errorf("pull: 市场 %s 重复配置 %s", id, v)
			}
		case MinuteFunc:
			if v == nil {
				return fmt.Errorf("pull: 市场 %s 第 %d 个分钟步骤为空", id, j+1)
			}
		default:
			return fmt.Errorf("pull: 市场 %s 第 %d 个分钟步骤无效", id, j+1)
		}
	}
	return nil
}

// UseMinute 向本服务的路由或品类追加步骤。整批校验成功才生效。
func (s *Service) UseMinute(id protocol.MarketID, steps ...MinuteStep) error {
	if err := s.checkOpen(); err != nil {
		return err
	}
	s.minuteMu.Lock()
	defer s.minuteMu.Unlock()
	next := slices.Concat(s.cfg.MinuteSteps[id], steps)
	if err := validateSteps(id, next); err != nil {
		return err
	}
	if s.cfg.MinuteSteps == nil {
		s.cfg.MinuteSteps = make(map[protocol.MarketID][]MinuteStep)
	}
	s.cfg.MinuteSteps[id] = next
	return nil
}

// 保持已有任务键的分组和顺序，闭包的具体实现不参与持久化。
func (s *Service) minuteIdentity(id protocol.MarketID) string {
	s.minuteMu.RLock()
	defer s.minuteMu.RUnlock()
	groups := map[protocol.SecurityKind][]string{}
	for key, steps := range s.cfg.MinuteSteps {
		ex, _ := key.Exchange()
		route, _ := ex.Route()
		if route.ID != id {
			continue
		}
		var kind protocol.SecurityKind
		if key != id {
			p, _ := key.Product()
			kind = p.Kind
		}
		for _, step := range steps {
			groups[kind] = append(groups[kind], step.minuteName())
		}
	}
	if len(groups) == 0 {
		return ""
	}
	data, _ := json.Marshal(groups)
	return string(data)
}

type minutePlan struct {
	steps    []MinuteStep
	revision int
	include  func(string) bool
}

func (s *Service) minutePlan(i protocol.Instrument, rules protocol.InstrumentRules) minutePlan {
	route, _ := i.Exchange.Route()
	product, _, _ := strings.Cut(i.CodeKey(), ".")
	s.minuteMu.RLock()
	defer s.minuteMu.RUnlock()
	var plan minutePlan
	// 注册只能追加，两组的原始长度之和可检测查询期间的变更。
	add := func(steps []MinuteStep) {
		plan.revision += len(steps)
		for _, step := range steps {
			if _, builtin := step.(minuteBuiltin); builtin && (!rules.SupportsAuction(route.Session) || slices.Contains(plan.steps, step)) {
				continue
			}
			plan.steps = append(plan.steps, step)
		}
	}
	add(s.cfg.MinuteSteps[route.ID])
	if key := protocol.MarketID(product); key != route.ID {
		add(s.cfg.MinuteSteps[key])
	}
	return plan
}

// minuteWork 在一个证券、一个交易日内共享分笔请求，补线只使用原始分笔。
type minuteWork struct {
	instrument protocol.Instrument
	rules      protocol.InstrumentRules
	date       string
	rows       []*model.KlineMinute
	first      *tdx.Kline
	load       func() (*tdx.TradeResp, error)
}

func (w *minuteWork) run(steps []MinuteStep, fill func() error) error {
	w.load = sync.OnceValues(w.load)
	checked := false
	for _, step := range steps {
		var err error
		switch v := step.(type) {
		case minuteBuiltin:
			switch v {
			case SplitAuction:
				err = w.split()
			case TradeFallback:
				err = fill()
				checked = true
			}
		case MinuteFunc:
			err = w.apply(v, checked)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (w *minuteWork) split() error {
	if w.first == nil {
		return nil
	}
	for j, row := range w.rows {
		if row.Time != w.first.Time {
			continue
		}
		trades, err := w.load()
		if err != nil {
			return err
		}
		first := *w.first
		first.Open, first.High, first.Low, first.Close = row.Open, row.High, row.Low, row.Close
		first.Volume, first.Amount = row.Volume, row.Amount
		auction, rest, err := tdx.SplitAuction(w.instrument, first, trades.List)
		if err != nil {
			return err
		}
		if j > 0 && w.rows[j-1].Time == auction.Time {
			return fmt.Errorf("拆分竞价前已存在分钟 %s", auction.Time)
		}
		w.rows[j] = minuteRow(rest)
		w.rows = slices.Insert(w.rows, j, minuteRow(auction))
		return nil
	}
	return nil
}

func copyValue(v *float64) *float64 {
	if v == nil {
		return nil
	}
	n := *v
	return &n
}

func (w *minuteWork) trades() ([]MinuteTrade, error) {
	resp, err := w.load()
	if err != nil {
		return nil, err
	}
	day, err := time.Parse(time.DateOnly, w.date)
	if err != nil {
		return nil, err
	}
	out := make([]MinuteTrade, len(resp.List))
	for j, tr := range resp.List {
		clock := tr.Time
		if resp.Date == "" && w.rules.MinuteLocation(nil) != nil {
			at, err := time.Parse(time.TimeOnly, clock)
			if err != nil {
				return nil, err
			}
			clock, err = w.rules.TradeTime(day, at.Hour(), at.Minute(), at.Second())
			if err != nil {
				return nil, err
			}
		}
		out[j] = MinuteTrade{Time: clock, Price: copyValue(tr.Price), Volume: tr.Volume, Amount: copyValue(tr.Amount)}
	}
	return out, nil
}

func (w *minuteWork) apply(fn MinuteFunc, checked bool) error {
	ctx := MinuteContext{Instrument: w.instrument, Date: w.date, Trades: w.trades, Bars: make([]model.KlineMinute, len(w.rows))}
	for j, row := range w.rows {
		ctx.Bars[j] = *row
		ctx.Bars[j].Amount = copyValue(row.Amount)
	}
	if err := fn(&ctx); err != nil {
		return err
	}
	if len(ctx.Bars) != len(w.rows) {
		return errors.New("自定义分钟函数不能增删分钟")
	}
	for j, bar := range ctx.Bars {
		old := w.rows[j]
		if old.Source != bar.Source || checked && old.Volume != bar.Volume {
			return fmt.Errorf("不能修改分钟 %s 的来源或补线后的成交量", old.Time)
		}
		if old.Time != bar.Time && (checked || !strings.HasPrefix(bar.Time, w.date+" ") ||
			model.ValidateSourceTime(bar.Time, protocol.TimeLayout) != nil ||
			j > 0 && ctx.Bars[j-1].Time >= bar.Time || j+1 < len(ctx.Bars) && bar.Time >= ctx.Bars[j+1].Time) {
			return fmt.Errorf("不能将分钟 %s 改为 %s", old.Time, bar.Time)
		}
	}
	for j := range w.rows {
		w.rows[j] = &ctx.Bars[j]
	}
	return nil
}

// 原生查询和指定区间查询共用转换流程。启用补线时，待取得本地快照后逐日处理。
func minuteRows[T tdx.CommonClient](s *Service, pool tdx.ClientPool[T], i protocol.Instrument, rules protocol.InstrumentRules, plan minutePlan, bars []tdx.Kline, fallback *minuteFallback) ([]*model.KlineMinute, error) {
	if len(plan.steps) == 0 {
		out := make([]*model.KlineMinute, len(bars))
		for j, k := range bars {
			out[j] = minuteRow(k)
		}
		return out, nil
	}
	var auction *market.AuctionRule
	if slices.Contains(plan.steps, MinuteStep(SplitAuction)) {
		var err error
		auction, err = market.NewAuctionRule(i.Exchange, rules)
		if err != nil {
			return nil, err
		}
	}
	out := make([]*model.KlineMinute, 0, len(bars))
	for len(bars) > 0 {
		if err := s.Context().Err(); err != nil {
			return nil, err
		}
		date, _, _ := strings.Cut(bars[0].Time, " ")
		start := len(out)
		var first *tdx.Kline
		for len(bars) > 0 {
			k := &bars[0]
			if err := model.ValidateSourceTime(k.Time, protocol.TimeLayout); err != nil {
				return nil, err
			}
			if k.Time[:10] != date {
				break
			}
			if auction.Start(k.Time) != k.Time {
				first = k
			}
			out = append(out, minuteRow(*k))
			bars = bars[1:]
		}
		if fallback != nil {
			if first != nil {
				fallback.first[date] = *first
			}
			continue
		}
		// 普通分钟按时间升序，跨午夜品种按完整源日期续跑。
		for start < len(out) && plan.include != nil && !plan.include(out[start].Time) {
			start++
		}
		if start == len(out) {
			continue
		}
		work := minuteWork{instrument: i, rules: rules, date: date, rows: out[start:], first: first, load: func() (*tdx.TradeResp, error) {
			return loadMinuteTrades(s, pool, i, rules, strings.ReplaceAll(date, "-", ""))
		}}
		if err := work.run(plan.steps, nil); err != nil {
			return nil, fmt.Errorf("pull: %s %s 分钟处理: %w", i, date, err)
		}
		out = append(out[:start], work.rows...)
	}
	return out, nil
}
