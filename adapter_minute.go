package pull

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/injoyai/tdx-pull/model"
	"github.com/injoyai/tdx-pull/storage"
	"github.com/injoyai/tdx/v2"
	"github.com/injoyai/tdx/v2/protocol"
)

var errMinuteRulesChanged = errors.New("查询期间分钟中间件发生变化，请重试")

type minuteTarget struct {
	year       int
	from       string
	historical bool
	through    string
	coverage   *model.MinuteCoverage
	previous   []*model.KlineMinute
}

// 先按实际存量确定待检查的年份，之后才能复用空扫描。期间可能有其他任务回补了更早的年份。
func (b Bars) firstMinuteYear(code model.Code, first int) (int, error) {
	if err := b.service.checkOpen(); err != nil {
		return 0, err
	}
	if store, ok := b.service.store.(storage.MinuteYearStore); ok {
		year, err := store.FirstMinuteYear(code)
		if err != nil {
			return 0, err
		}
		if year < 0 || year > 9999 {
			return 0, fmt.Errorf("pull: %s 无效的最早分钟年份 %d", code.Key(), year)
		}
		if year != 0 {
			first = min(first, year)
		}
		return first, nil
	}
	// 仅实现 BarStore 时逐年查末条，遇到断年再核对更早的范围。
	for first > 1 {
		year := first - 1
		last, err := b.LastMinuteTime(code, year)
		if err != nil {
			return 0, err
		}
		if last != "" {
			first--
			continue
		}
		rows, err := b.QueryMinute(code, "", fmt.Sprintf("%04d-12-31 23:59", year))
		if err != nil {
			return 0, err
		}
		if len(rows) > 0 {
			at, err := time.Parse(protocol.TimeLayout, rows[0].Time)
			if err != nil {
				return 0, err
			}
			first = min(first, at.Year())
		}
		break
	}
	return first, nil
}

// pullMinuteBatch 对所有待补年份共用一次扫描，按年提交。
func pullMinuteBatch(s *Service, code model.Code, now time.Time, plan minutePlan,
	fetch func(string, map[string]struct{}, minutePlan) ([]*model.KlineMinute, error), supplement *minuteFallback) (result FetchResult, err error) {
	result = FetchResult{Known: true}
	bars := s.Bars()
	start := s.Start()
	startValue := start.Format(protocol.TimeLayout)
	now = now.In(protocol.Location())
	i, err := code.Instrument()
	if err != nil {
		return result, err
	}
	rules, ok := i.Rules()
	if !ok {
		return result, fmt.Errorf("pull: %s 缺少品种规则", code.Key())
	}
	bounded := !s.end.IsZero()
	if !rules.Kline(protocol.TypeKlineMinute, protocol.KlinePage).Supported &&
		!(bounded && rules.Kline(protocol.TypeKlineMinute, protocol.KlineRange).Supported) {
		return result, fmt.Errorf("pull: %s 不支持所请求的一分钟 K 线", i.QueryCode())
	}
	info, _ := i.Exchange.Route()
	if start.After(now) && info.Protocol == protocol.ProtocolStandard {
		result.SkipReason = SkipFuture
		return result, nil
	}
	historyBefore := now.Year()
	wrap := rules.MinuteClockWraps()
	if info.Protocol == protocol.ProtocolExtended {
		// 扩展源时区未知。等最晚进入新年的 UTC−12 也跨年后，才认证上一年。
		historyBefore = now.UTC().Add(-12 * time.Hour).Year()
	}
	resume := func(year int) (string, error) {
		last, err := bars.LastMinuteTime(code, year)
		if err != nil || !wrap || last == "" {
			return last, err
		}
		// 最大键只能确定日期。快照覆盖当天，实际分页边界由报文顺序确定。
		if err := model.ValidateSourceTime(last, protocol.TimeLayout); err != nil {
			return "", err
		}
		return last[:10] + " 00:00", nil
	}
	var targets []minuteTarget
	var earliest string
	rangeStore, _ := s.store.(storage.MinuteRangeStore)
	replaceRange := bounded || (supplement == nil && rangeStore != nil)
	auctionPair := rules.SupportsAuction(info.Session)
	lastYear := max(start.Year(), now.Year())
	var before string
	if bounded {
		lastYear = s.end.Year()
		before = s.end.AddDate(0, 0, 1).Format(protocol.TimeLayout)
		if supplement != nil {
			// 盘中仍按原来的核验边界处理，不能把当天当作完整历史日。
			before = min(before, now.Add(time.Minute).Format(protocol.TimeLayout))
			lastYear = min(lastYear, now.Year())
		}
	} else if replaceRange && info.Protocol == protocol.ProtocolExtended && now.Year() < 9999 {
		// 年末夜盘可能已使用下一年的源日期，须在发起请求前一并读取快照。
		lastYear = max(lastYear, now.Year()+1)
	}
	firstYear := start.Year()
	scanEarlier := false
	loadScan := bars.minuteScan
	if supplement != nil {
		loadScan = bars.fallbackScan
	}
	if start.IsZero() {
		firstYear, err = bars.firstMinuteYear(code, min(historyBefore, lastYear))
		if err != nil {
			return result, err
		}
		scanEarlier = firstYear > 1
		if scanEarlier && !bounded {
			scan, err := loadScan(code, firstYear-1, now, true)
			if err != nil {
				return result, err
			}
			scanEarlier = scan == nil || scan.From != ""
		}
	}
	for year := firstYear; year <= lastYear; year++ {
		from := max(fmt.Sprintf("%04d-01-01 00:00", year), startValue)
		historical := year < historyBefore
		through := fmt.Sprintf("%04d-01-01 00:00", year+1)
		if bounded {
			if year == lastYear {
				through = before
			}
			if through <= from {
				continue
			}
		} else if !historical && supplement != nil {
			through = now.Add(time.Minute).Format(protocol.TimeLayout)
		}
		coverage, err := bars.QueryMinuteCoverage(code, year)
		if err != nil {
			return result, err
		}
		fallbackCovered := coverage != nil && coverage.TradeFallback
		var scan *model.MinuteEmptyScan
		// 显式回补不从库内最后一根续跑，也不复用年度完成或空扫描标记。
		if !bounded && historical {
			// 分笔补线覆盖也包含原生扫描，单独的原生覆盖不能跳过补线。
			if coverage != nil && coverage.From <= from &&
				(!coverage.TradeFallback || coverage.Through >= through) &&
				(supplement == nil || fallbackCovered) {
				continue
			}
			scan, err = loadScan(code, year, now, start.IsZero())
			if err != nil {
				return result, err
			}
			if scan != nil && scan.From <= from {
				last, err := bars.LastMinuteTime(code, year)
				if err != nil {
					return result, err
				}
				if last < from {
					continue
				}
			}
		} else if !bounded {
			last, err := resume(year)
			if err != nil {
				return result, err
			}
			if supplement != nil {
				// 旧标记或未完成的当年仍需补早期历史，不能只从最新一根继续。
				if !fallbackCovered || coverage.From > from {
					last = ""
				} else {
					last = min(last, coverage.Through)
				}
			}
			if last > from {
				from = last
				if supplement != nil {
					// 续跑日也可能需要分笔补线，原生扫描和补线必须使用同一个整日起点。
					at, err := time.ParseInLocation(protocol.TimeLayout, from, protocol.Location())
					if err != nil {
						return result, fmt.Errorf("pull: 无效分钟续跑起点 %q: %w", from, err)
					}
					from = minuteDay(at, protocol.Location()).Format(protocol.TimeLayout)
				}
			}
		}
		// 分页仍从原生首分钟续跑，存储快照要同时包含可能已拆出的竞价。
		pageFrom := from
		if auctionPair {
			if date, first := strings.CutSuffix(from, " "+fallbackMinutes[1]); first {
				from = date + " " + fallbackMinutes[0]
			}
		}
		if (supplement != nil || replaceRange) && rangeStore == nil {
			return result, fmt.Errorf("pull: 分钟范围写入需要存储实现 storage.MinuteRangeStore")
		}
		target := minuteTarget{year: year, from: from, historical: historical, through: through, coverage: coverage}
		// 历史年用同一份请求前快照核对查空记录和合并分钟。
		if (historical || supplement != nil || replaceRange) && through > from {
			end, err := time.Parse(protocol.TimeLayout, through)
			if err != nil {
				return result, err
			}
			target.previous, err = bars.QueryMinute(code, from, end.Add(-time.Minute).Format(protocol.TimeLayout))
			if err != nil {
				return result, err
			}
		}
		if supplement == nil && scan != nil && scan.From == from && len(target.previous) > 0 {
			key, token, err := target.scanFingerprint(code, scan.CheckedAt)
			if err != nil {
				return result, err
			}
			stored, ok, err := s.store.LoadUpdate(key)
			if err != nil {
				return result, err
			}
			if ok && stored == token {
				continue
			}
		}
		if earliest == "" || pageFrom < earliest {
			earliest = pageFrom
		}
		targets = append(targets, target)
	}
	if len(targets) == 0 {
		result.SkipReason = SkipCovered
		return result, nil
	}
	var known map[string]struct{}
	// 只有最早待扫日期能提前结束分页，不能因碰到新年份的数据而跳过旧年。
	if scanEarlier {
		earliest = startValue
	} else if wrap && !bounded && !targets[0].historical {
		rows := targets[0].previous
		if !replaceRange {
			rows, err = bars.QueryMinute(code, earliest, earliest[:10]+" 23:59")
			if err != nil {
				return result, err
			}
		}
		known = make(map[string]struct{}, len(rows))
		for _, row := range rows {
			if strings.HasPrefix(row.Time, earliest[:11]) {
				known[row.Time] = struct{}{}
			}
		}
	}
	planned := make(map[int]string, len(targets))
	for _, target := range targets {
		planned[target.year] = target.from
	}
	// 共用分页可能穿过已完成的年份和续跑起点。保留原始扫描结果，只在待写范围执行分钟步骤。
	// 指定区间和分笔补线分别在区间查询和逐年补线时裁剪。
	if !bounded && supplement == nil && len(plan.steps) > 0 {
		plan.include = func(at string) bool {
			year, _ := strconv.Atoi(at[:4]) // minuteRows 已校验源时间
			if from, ok := planned[year]; ok {
				return at >= from
			}
			return scanEarlier && year < firstYear || year > now.Year() && at >= startValue
		}
	}
	ks, err := fetch(earliest, known, plan)
	if err != nil {
		return result, err
	}
	byYear := make(map[int][]*model.KlineMinute)
	oldest := firstYear
	for _, k := range ks {
		if k == nil {
			return result, fmt.Errorf("pull: nil 分钟线")
		}
		at, err := time.Parse(protocol.TimeLayout, k.Time)
		if err != nil || at.Format(protocol.TimeLayout) != k.Time {
			return result, fmt.Errorf("pull: 无效源时间 %q", k.Time)
		}
		if bounded && (k.Time < startValue || k.Time >= before) {
			continue
		}
		result.Fetched++
		year := at.Year()
		oldest = min(oldest, year)
		// 扩展源时区未知，原生查询按实际返回年份落库。分笔补线只写入已有快照的范围。
		if !bounded && supplement == nil && year > now.Year() && planned[year] == "" && k.Time >= startValue {
			from := max(fmt.Sprintf("%04d-01-01 00:00", year), startValue)
			// 计划外的源年没有请求前快照，条件提交只能接受空范围。
			if !replaceRange {
				last, err := resume(year)
				if err != nil {
					return result, err
				}
				from = max(from, last)
			}
			targets = append(targets, minuteTarget{year: year, from: from, through: fmt.Sprintf("%04d-01-01 00:00", year+1)})
			planned[year] = from
		}
		byYear[year] = append(byYear[year], k)
		if wrap || k.Time > result.LatestTime {
			result.LatestTime = k.Time
		}
	}
	// 分笔可能补出早于原生分钟的交易日。各年共用一次日线查询。
	var cacheFallback bool
	loadDays := sync.OnceValues(func() ([]tdx.Kline, error) {
		at, err := time.ParseInLocation(protocol.TimeLayout, earliest, protocol.Location())
		if err != nil {
			return nil, err
		}
		days, err := supplement.days(at)
		if err == nil && !bounded && start.IsZero() {
			// 当天日线不能证明历史范围已经查过。
			today := now.Format(time.DateOnly)
			for _, k := range days {
				if k.Time >= earliest[:10] && k.Time < today {
					cacheFallback = true
					break
				}
			}
		}
		return days, err
	})
	if scanEarlier {
		if supplement != nil {
			days, err := loadDays()
			if err != nil {
				return result, err
			}
			for _, k := range days {
				at, err := time.Parse(time.DateOnly, k.Time)
				if err != nil {
					return result, err
				}
				oldest = min(oldest, at.Year())
			}
		}
		// 请求前已确认这些年份没有本地记录。提交时仍按空快照核对并发写入。
		older := make([]minuteTarget, 0, firstYear-oldest)
		for year := oldest; year < firstYear; year++ {
			older = append(older, minuteTarget{year: year, historical: true,
				from: fmt.Sprintf("%04d-01-01 00:00", year), through: fmt.Sprintf("%04d-01-01 00:00", year+1)})
		}
		targets = append(older, targets...)
	}
	// 同一证券按年提交。写入失败时停止，重试从重新读取的覆盖状态恢复。
	commit := func(target minuteTarget, rows []*model.KlineMinute, coverage *model.MinuteCoverage) error {
		if err := s.checkOpen(); err != nil {
			return err
		}
		batch := storage.MinuteRange{
			From: target.from, Before: target.through, Previous: target.previous,
			PreviousCoverage: target.coverage, Rows: rows, Coverage: coverage,
		}
		if err := rangeStore.ReplaceMinuteRange(code, target.year, batch); err != nil {
			return fmt.Errorf("pull: %s %d 分钟写入: %w", code.Key(), target.year, err)
		}
		return nil
	}
	if supplement != nil {
		fallback := *supplement
		fallback.refreshDays = bounded
		fallback.days = func(time.Time) ([]tdx.Kline, error) { return loadDays() }
		var failures []error
		var emptyScans []string
		for _, target := range targets {
			var yearNative []*model.KlineMinute
			for _, k := range byYear[target.year] {
				if k.Time >= target.from && k.Time < target.through {
					yearNative = append(yearNative, k)
				}
			}
			fill, err := fallback.fill(code, target.from, target.through, target.previous, yearNative, target.coverage)
			result.Fetched += fill.extra
			var coverage *model.MinuteCoverage
			if err != nil {
				failures = append(failures, err)
			} else if fill.through > target.from {
				coverage = &model.MinuteCoverage{
					From: target.from, Through: fill.through, TradeFallback: true,
				}
			}
			if len(fill.rows) == 0 {
				if cacheFallback && target.historical && len(yearNative) == 0 && len(target.previous) == 0 {
					emptyScans = append(emptyScans, fallbackScanKey(code, target.year, target.from))
				}
				continue
			}
			if err := commit(target, fill.rows, coverage); err != nil {
				return result, errors.Join(append(failures, err)...)
			}
			result.countMinutes(target.previous, fill.rows)
			result.Saved += len(fill.rows)
		}
		if len(failures) > 0 {
			return result, errors.Join(failures...)
		}
		if scanEarlier && cacheFallback && oldest > 1 {
			emptyScans = append(emptyScans, fallbackScanKey(code, oldest-1, ""))
		}
		for _, key := range emptyScans {
			if err := s.checkOpen(); err != nil {
				return result, err
			}
			if err := s.store.SaveUpdate(key, now.Unix()); err != nil {
				return result, err
			}
		}
		return result, nil
	}
	// 补线使用整轮快照。普通查询中途追加步骤时，丢弃旧批次后重新选择路径。
	if s.minutePlan(i, rules).revision != plan.revision {
		return result, fmt.Errorf("pull: %s %w", code.Key(), errMinuteRulesChanged)
	}
	for _, target := range targets {
		// 续跑快照已包含同一根首分钟可能拆出的竞价。
		from := target.from
		var out []*model.KlineMinute
		for _, k := range byYear[target.year] {
			if k.Time >= from {
				out = append(out, k)
			}
		}
		if len(out) == 0 {
			result.Retained += len(target.previous)
			if !bounded && target.historical && len(ks) > 0 {
				if err := bars.SaveMinuteEmptyScan(code, target.year, target.from, now); err != nil {
					return result, err
				}
				if len(target.previous) > 0 {
					key, token, err := target.scanFingerprint(code, now.Unix())
					if err != nil {
						return result, err
					}
					if err := s.store.SaveUpdate(key, token); err != nil {
						return result, err
					}
				}
			}
			continue
		}
		complete := false
		writeFrom := firstMinuteTime(out)
		// 仅提供 BarStore 的后端由调用方串行写入。历史年已在请求前读取。
		if !replaceRange && !target.historical {
			target.previous, err = bars.QueryMinute(code, target.from, fmt.Sprintf("%04d-12-31 23:59", target.year))
			if err != nil {
				return result, err
			}
		}
		if replaceRange || target.historical || wrap || (auctionPair && strings.HasSuffix(target.from, " "+fallbackMinutes[0])) {
			out, complete, err = mergeNativeMinutes(target.previous, out, replaceRange, rules, info.Session)
			if err != nil {
				return result, fmt.Errorf("pull: %s: %w", code.Key(), err)
			}
			if len(out) == 0 {
				result.Retained += len(target.previous)
				continue
			}
		}
		if replaceRange {
			var coverage *model.MinuteCoverage
			if !bounded && target.historical && complete {
				coverage = &model.MinuteCoverage{From: target.from}
			}
			err = commit(target, out, coverage)
		} else if target.historical && complete {
			err = bars.SaveMinuteComplete(code, target.year, target.from, out)
		} else {
			// 保留服务器滚动历史窗口之前的本地记录。
			err = bars.SaveMinute(code, target.year, firstMinuteTime(out), out)
		}
		if err != nil {
			return result, err
		}
		result.countMinutes(target.previous, out)
		// 普通增量只统计实际覆盖的尾部。未返回的前缀仅参与快照核对。
		if replaceRange && !wrap && !bounded {
			for len(out) > 0 && out[0].Time < writeFrom {
				out = out[1:]
			}
		}
		result.Saved += len(out)
	}
	if scanEarlier && !bounded && len(ks) > 0 && oldest > 1 {
		// 只缓存一次连续空区间，不为数据源出现前的每一年写一条空扫描。
		if err := bars.SaveMinuteEmptyScan(code, oldest-1, "", now); err != nil {
			return result, err
		}
	}
	return result, nil
}

// 午休两侧可能在不同页。完整回补和随后到达的短页都不能使同一根分钟出现两次。
// 只标记已确认的旧时间，保留用于并发校验的原始快照。
func replacedMinuteKeys(local, native []*model.KlineMinute, keepDay map[string]bool,
	rules protocol.InstrumentRules, session protocol.TradingSession) (map[string]bool, error) {
	fix := rules.KlineTimeFix(protocol.TypeKlineMinute)
	if fix == nil {
		return nil, nil
	}
	clock := func(m int) string { return fmt.Sprintf(" %02d:%02d", m/60, m%60) }
	start, end := clock(session.LunchStart), clock(session.LunchEnd)
	find := func(rows []*model.KlineMinute, key string) (int, bool) {
		j := sort.Search(len(rows), func(j int) bool { return rows[j].Time >= key })
		return j, j < len(rows) && rows[j].Time == key
	}
	at := func(r *model.KlineMinute) time.Time {
		// 两份快照的源时间均已在读写边界校验。
		t, _ := time.Parse(protocol.TimeLayout, r.Time)
		return t
	}
	replaced := make(map[string]bool)
	check := func(rows, other []*model.KlineMinute) error {
		for _, row := range rows {
			if row.Source != "" || !strings.HasSuffix(row.Time, end) || keepDay[row.Time[:10]] {
				continue
			}
			key := row.Time[:10] + start
			k, found := find(other, key)
			if !found || other[k].Source != "" {
				continue
			}
			// 同一快照同时给出了两个时间，说明它们是独立记录。
			if _, both := find(rows, key); both {
				continue
			}
			if _, both := find(other, row.Time); both {
				continue
			}
			bar := other[k]
			if k == 0 || k+1 == len(other) || other[k-1].Source != "" || other[k+1].Source != "" ||
				!fix(at(other[k-1]), at(row), at(other[k+1])).Equal(at(bar)) ||
				row.Open != bar.Open || row.High != bar.High || row.Low != bar.Low || row.Close != bar.Close ||
				row.Volume != bar.Volume || row.Amount == nil || bar.Amount == nil || *row.Amount != *bar.Amount {
				return fmt.Errorf("分钟时间冲突 %s 与 %s，无法确认同源", row.Time, key)
			}
			replaced[row.Time] = true
		}
		return nil
	}
	if err := check(local, native); err != nil {
		return nil, err
	}
	return replaced, check(native, local)
}

// 旧竞价和新首分钟可能包含同一批成交。缺少成对的新记录时不能推断应删除哪一根。
func checkAuctionOverlap(local, native []*model.KlineMinute, keepDay map[string]bool) error {
	if len(local) == 0 || len(native) == 0 {
		return nil
	}
	auctions := make(map[string]bool)
	for _, k := range local {
		if k.Time[11:] == fallbackMinutes[0] && !keepDay[k.Time[:10]] &&
			(k.Volume != 0 || k.Amount == nil || *k.Amount != 0) {
			auctions[k.Time[:10]] = true
		}
	}
	if len(auctions) == 0 {
		return nil
	}
	for _, k := range native {
		if k.Time[11:] == fallbackMinutes[0] {
			delete(auctions, k.Time[:10])
		}
	}
	for _, k := range native {
		if k.Time[11:] == fallbackMinutes[1] && auctions[k.Time[:10]] {
			return fmt.Errorf("%s 与已存集合竞价可能重复，请核对拆分配置或迁移该日数据", k.Time)
		}
	}
	return nil
}

// 仅补竞价或首分钟之一时，保留的另一根须与同批返回的量额相符。
func checkAuctionPeer(old map[string]*model.KlineMinute, incoming []*model.KlineMinute, j int) error {
	k := incoming[j]
	var peer *model.KlineMinute
	var pos int
	switch k.Time[11:] {
	case fallbackMinutes[0]:
		peer, pos = old[k.Time[:11]+fallbackMinutes[1]], j+1
	case fallbackMinutes[1]:
		peer, pos = old[k.Time[:11]+fallbackMinutes[0]], j-1
		// 只有本次未拆出竞价时，零量额占位才能与完整首分钟共存。
		if peer != nil && peer.Volume == 0 && peer.Amount != nil && *peer.Amount == 0 &&
			(pos < 0 || incoming[pos].Time != peer.Time) {
			return nil
		}
	default:
		return nil
	}
	if peer == nil || peer.Source == model.MinuteSourceTrade {
		return nil
	}
	if pos < 0 || pos >= len(incoming) || incoming[pos].Time != peer.Time ||
		incoming[pos].Volume != peer.Volume || !sameAuctionAmount(incoming[pos], peer, k.Amount) {
		return fmt.Errorf("pull: %s 与已有 %s 无法成对补入", k.Time, peer.Time)
	}
	return nil
}

func sameAuctionAmount(a, b *model.KlineMinute, other *float64) bool {
	if a.Amount == nil || b.Amount == nil {
		return a.Amount == b.Amount
	}
	x, y := *a.Amount, *b.Amount
	if a.Source == b.Source {
		return x == y
	}
	// 原生首分钟在拆分前按 float32 传输。把待补的另一根加回两侧，
	// 避免按较小的拆分后金额计算精度，误拒原始总额的舍入差。
	if other != nil {
		x += *other
		y += *other
	}
	return math.Abs(x) <= math.MaxFloat32 && math.Abs(y) <= math.MaxFloat32 && float32(x) == float32(y)
}

// mergeNativeMinutes 保留未返回的本地分钟。没有待复查的合成日时，历史年才可标记完成。
func mergeNativeMinutes(local, native []*model.KlineMinute, keepPrefix bool,
	rules protocol.InstrumentRules, session protocol.TradingSession) ([]*model.KlineMinute, bool, error) {
	if len(local) == 0 {
		if rules.MinuteClockWraps() {
			// 存储范围以时间键升序提交，不能改变 SDK 停止位置和末根统计。
			sort.Slice(native, func(i, j int) bool { return native[i].Time < native[j].Time })
		}
		return native, true, nil
	}
	incoming := make(map[string]bool, len(native))
	for _, row := range native {
		incoming[row.Time] = true
	}
	missing := make(map[string]bool)
	for _, row := range local {
		if !incoming[row.Time] {
			missing[row.Time[:10]] = true
		}
	}
	// 即使合成日早于服务器返回的第一根，也必须保留整日并等待下次复查。
	keepDay := make(map[string]bool)
	for _, row := range local {
		if row.Source == model.MinuteSourceTrade && missing[row.Time[:10]] {
			keepDay[row.Time[:10]] = true
		}
	}
	replaced, err := replacedMinuteKeys(local, native, keepDay, rules, session)
	if err != nil {
		return nil, false, err
	}
	if rules.SupportsAuction(session) {
		if err := checkAuctionOverlap(local, native, keepDay); err != nil {
			return nil, false, err
		}
	}
	out := native[:0]
	writeFrom := ""
	for _, row := range native {
		if keepDay[row.Time[:10]] || replaced[row.Time] {
			continue
		}
		out = append(out, row)
		if writeFrom == "" || row.Time < writeFrom {
			writeFrom = row.Time
		}
	}
	if len(out) == 0 {
		return nil, false, nil
	}
	for _, row := range local {
		// 快照替换从读取起点开始，普通删尾写入只从首根原生分钟开始。
		if replaced[row.Time] || (!keepPrefix && row.Time < writeFrom) || (incoming[row.Time] && !keepDay[row.Time[:10]]) {
			continue
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time < out[j].Time })
	return out, len(keepDay) == 0, nil
}
