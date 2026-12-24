package api

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"barq/engine/internal/tags"
)

// إحصاءات المحرك (SPEC §6.2 و§13، المرحلة 8، ADR-008):
//   - عدّادات قرارات lookup منذ التشغيل (ذرية، في الذاكرة).
//   - تاريخ بخانات 5 دقائق في المخزن: يُرسل الفرق كل دقيقة، فيبقى بعد إعادة التشغيل وتجمعه المحركات المشتركة.
//   - زمن المصدر لكل MISS (من إصدار الرمز إلى وصول /_barq/store): أبطأ المسارات وhistogram لـ /metrics.
const (
	statsStep      = 5 * time.Minute
	statsKeep      = 25 * time.Hour // أطول تاريخ يُطلب 24 ساعة؛ ساعة احتياط
	statsFlushEach = time.Minute
	slowWindow     = time.Hour
	slowLimit      = 5000 // مسارات متتبَّعة في النافذة؛ الجديد بعدها يُتجاهل حتى التدوير
	slowTop        = 20
)

// أسماء العدّادات في خانات التاريخ.
const (
	statHit        = "hit"
	statStale      = "stale"
	statStaleError = "stale_error"
	statMiss       = "miss"
	statBypass     = "bypass"
)

var historyRanges = map[string]time.Duration{"1h": time.Hour, "6h": 6 * time.Hour, "24h": 24 * time.Hour}

// upstreamBuckets حدود histogram زمن المصدر بالثواني (barq_upstream_duration_seconds).
var upstreamBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10}

type counters struct {
	hit, stale, staleError, miss, bypass atomic.Uint64
	// جلب الأجزاء الديناميكية (المرحلة 7): الفشل يُبقي محتواها المولَّد مع الصفحة
	fragFetched, fragFailed atomic.Uint64
	// guarded مفاتيح جديدة رُفضت بحد key.max_new_per_minute (SPEC §12)
	guarded atomic.Uint64
	// tagWarnings وسوم تجاوزت tagWarnPages صفحة عند التخزين
	tagWarnings atomic.Uint64
	// tagTruncated صفحات أرسل مصدرها أكثر من tags.MaxPerPage فأُسقط الزائد (قصّ غير معالَج)
	tagTruncated atomic.Uint64
	// tagOverflowPages صفحات تجاوزت الحد عند المصدر وعولجت باصطلاح overflow (Nasaq Cache)
	tagOverflowPages atomic.Uint64

	// زمن المصدر: عدّاد لكل حد في upstreamBuckets (تراكمي عند العرض)، والمجموع بالميكروثانية
	upBuckets [8]atomic.Uint64
	upCount   atomic.Uint64
	upSumUS   atomic.Uint64

	purgeMu sync.Mutex
	purges  map[string]uint64 // "<kind>|<mode>" ← عدد الوسوم المُبطلة

	flushMu sync.Mutex
	flushed map[string]uint64 // آخر مجاميع أُرسلت للمخزن

	slow slowPaths
}

func (c *counters) record(cache string) {
	switch cache {
	case cacheHit:
		c.hit.Add(1)
	case cacheStale:
		c.stale.Add(1)
	case cacheStaleError:
		c.staleError.Add(1)
	case cacheMiss:
		c.miss.Add(1)
	case cacheBypass:
		c.bypass.Add(1)
	}
}

func (c *counters) totals() map[string]uint64 {
	return map[string]uint64{
		statHit: c.hit.Load(), statStale: c.stale.Load(), statStaleError: c.staleError.Load(),
		statMiss: c.miss.Load(), statBypass: c.bypass.Load(),
	}
}

// recordUpstream يسجل زمن المصدر لـ MISS واحد.
func (c *counters) recordUpstream(now time.Time, host, uri string, d time.Duration) {
	sec := d.Seconds()
	for i, b := range upstreamBuckets {
		if sec <= b {
			c.upBuckets[i].Add(1)
			break
		}
	}
	c.upCount.Add(1)
	c.upSumUS.Add(uint64(max(d.Microseconds(), 0)))
	path, _, _ := strings.Cut(uri, "?")
	c.slow.record(now, host, path, d)
}

// recordPurge يعدّ الوسوم المُبطلة بنوعها لا بالوسم نفسه: وسم لكل مقال يصنع سلسلة مقاييس لكل مقال.
// النوع ما قبل أول ":"؛ والوسم بلا ":" باسمه فقط إن كان من الوسوم العامة المعروفة، وإلا other.
func (c *counters) recordPurge(list []string, mode string) {
	c.purgeMu.Lock()
	defer c.purgeMu.Unlock()
	if c.purges == nil {
		c.purges = make(map[string]uint64)
	}
	for _, t := range list {
		c.purges[purgeKind(t)+"|"+mode]++
	}
}

// flatKinds وسوم بلا ":" تبقى باسمها في barq_purge_total (عددها ثابت صغير).
var flatKinds = map[string]bool{"home": true, "feed": true, "site": true, "date": true, "search": true, "sitemap": true}

func purgeKind(tag string) string {
	base := tags.Base(tag)
	kind, _, hasColon := strings.Cut(base, ":")
	if !hasColon && !flatKinds[kind] {
		return "other"
	}
	if len(kind) > 32 || kind == "" {
		return "other"
	}
	for _, r := range kind {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return "other"
		}
	}
	return kind
}

// FlushStats يرسل ما تجمّع منذ آخر إرسال إلى خانة الوقت الحالي. الفشل يُبقي الفرق للإرسال التالي.
func (s *Server) FlushStats(ctx context.Context) error {
	c := &s.stats
	c.flushMu.Lock()
	defer c.flushMu.Unlock()
	cur := c.totals()
	delta := make(map[string]int64, len(cur))
	for k, v := range cur {
		if d := v - c.flushed[k]; d > 0 {
			delta[k] = int64(d)
		}
	}
	if len(delta) == 0 {
		return nil
	}
	if err := s.store.AddStats(ctx, s.now().Truncate(statsStep), delta, statsKeep); err != nil {
		return err
	}
	c.flushed = cur
	return nil
}

// RunStats يرسل التاريخ كل دقيقة حتى إيقاف ctx، ثم مرة أخيرة.
func (s *Server) RunStats(ctx context.Context) {
	t := time.NewTicker(statsFlushEach)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			final, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if err := s.FlushStats(final); err != nil {
				s.logger.Warn("final stats flush failed", "err", err)
			}
			cancel()
			return
		case <-t.C:
			if err := s.FlushStats(ctx); err != nil {
				s.logger.Warn("stats flush failed", "err", err)
			}
		}
	}
}

func hitRatio(served, miss uint64) *float64 {
	if served+miss == 0 {
		return nil
	}
	r := float64(served) / float64(served+miss)
	return &r
}

type historyPoint struct {
	T          string   `json:"t"`
	Hits       int64    `json:"hits"`
	Stale      int64    `json:"stale"`
	StaleError int64    `json:"stale_error"`
	Misses     int64    `json:"misses"`
	Bypass     int64    `json:"bypass"`
	HitRatio   *float64 `json:"hit_ratio"` // null لخانة بلا طلبات قابلة للكاش
}

// handleStats GET /stats[?history=1h|6h|24h]. hit_ratio = ما خُدم من الكاش (HIT + STALE + STALE-ERROR) مقسومًا
// على الطلبات القابلة للكاش (السابق + MISS)؛ BYPASS خارج النسبة لأنه لم يكن قابلًا للكاش أصلًا.
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	if sc := scopeOf(r); !sc.all {
		s.siteStats(w, r, sc)
		return
	}
	c := &s.stats
	hit, stale, staleErr, miss := c.hit.Load(), c.stale.Load(), c.staleError.Load(), c.miss.Load()
	ratio := 0.0
	if p := hitRatio(hit+stale+staleErr, miss); p != nil {
		ratio = *p
	}
	cfg := s.cfg.Load()
	out := map[string]any{
		"hits":              hit,
		"stale":             stale,
		"stale_error":       staleErr,
		"misses":            miss,
		"bypass":            c.bypass.Load(),
		"hit_ratio":         ratio,
		"revalidate_queued": s.reval.Len(),
		"fragments_fetched": c.fragFetched.Load(),
		"fragments_failed":  c.fragFailed.Load(),
		"store_max_bytes":   int64(cfg.Store.MaxTotalGB) << 30,
		"slowest":           c.slow.top(slowTop, nil),
		"since":             s.started.UTC().Format(time.RFC3339),
		"uptime_s":          int64(time.Since(s.started).Seconds()),
	}
	// الحجم وعدد الصفحات من المخزن؛ تعطله لا يُسقط بقية الإحصاءات (null)
	out["pages"], out["store_bytes"] = nil, nil
	if u, err := s.store.Usage(r.Context()); err == nil {
		out["pages"], out["store_bytes"] = u.Pages, u.Bytes
	}
	if raw := r.URL.Query().Get("history"); raw != "" {
		span, ok := historyRanges[raw]
		if !ok {
			writeError(w, http.StatusBadRequest, "history must be 1h, 6h or 24h")
			return
		}
		hist, err := s.history(r.Context(), span)
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "store unavailable")
			return
		}
		out["history_step_s"] = int(statsStep.Seconds())
		out["history"] = hist
	}
	writeJSON(w, http.StatusOK, out)
}

// history نقاط span الأخيرة بخطوة statsStep، والخانة الحالية آخرها. يرسل ما تجمّع أولًا كي تظهر الدقيقة الأخيرة.
func (s *Server) history(ctx context.Context, span time.Duration) ([]historyPoint, error) {
	if err := s.FlushStats(ctx); err != nil {
		s.logger.Warn("stats flush before history failed", "err", err)
	}
	now := s.now()
	buckets, err := s.store.StatsRange(ctx, now.Add(-span+statsStep), now, statsStep)
	if err != nil {
		return nil, err
	}
	out := make([]historyPoint, len(buckets))
	for i, b := range buckets {
		n := b.Counts
		out[i] = historyPoint{
			T:    b.Start.UTC().Format(time.RFC3339),
			Hits: n[statHit], Stale: n[statStale], StaleError: n[statStaleError], Misses: n[statMiss], Bypass: n[statBypass],
			HitRatio: hitRatio(uint64(n[statHit]+n[statStale]+n[statStaleError]), uint64(n[statMiss])),
		}
	}
	return out, nil
}

// slowPaths أبطأ المسارات بمتوسط زمن المصدر في نافذتين متتاليتين (الحالية والسابقة، ساعة لكل منهما).
type slowPaths struct {
	mu        sync.Mutex
	cur, prev map[string]*pathStat
	since     time.Time
}

type pathStat struct {
	Host    string  `json:"host"`
	Path    string  `json:"path"`
	Count   int64   `json:"count"`
	AvgMS   float64 `json:"avg_ms"`
	MaxMS   float64 `json:"max_ms"`
	totalMS float64
}

func (p *slowPaths) record(now time.Time, host, path string, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cur == nil || now.Sub(p.since) >= slowWindow {
		p.prev, p.cur, p.since = p.cur, make(map[string]*pathStat), now
	}
	key := host + "\x00" + path
	st, ok := p.cur[key]
	if !ok {
		if len(p.cur) >= slowLimit {
			return
		}
		st = &pathStat{Host: host, Path: path}
		p.cur[key] = st
	}
	ms := float64(d.Microseconds()) / 1000
	st.Count++
	st.totalMS += ms
	st.MaxMS = max(st.MaxMS, ms)
}

// top أعلى n مسارًا بمتوسط الزمن، بجمع النافذتين. keep يقصرها على مضيفين (nil = الكل).
func (p *slowPaths) top(n int, keep func(host string) bool) []pathStat {
	p.mu.Lock()
	merged := make(map[string]*pathStat)
	for _, m := range []map[string]*pathStat{p.prev, p.cur} {
		for k, st := range m {
			if keep != nil && !keep(st.Host) {
				continue
			}
			agg, ok := merged[k]
			if !ok {
				agg = &pathStat{Host: st.Host, Path: st.Path}
				merged[k] = agg
			}
			agg.Count += st.Count
			agg.totalMS += st.totalMS
			agg.MaxMS = max(agg.MaxMS, st.MaxMS)
		}
	}
	p.mu.Unlock()
	out := make([]pathStat, 0, len(merged))
	for _, st := range merged {
		st.AvgMS = round1(st.totalMS / float64(st.Count))
		st.MaxMS = round1(st.MaxMS)
		out = append(out, *st)
	}
	slices.SortFunc(out, func(a, b pathStat) int {
		return cmp.Or(cmp.Compare(b.AvgMS, a.AvgMS), cmp.Compare(b.MaxMS, a.MaxMS), cmp.Compare(a.Path, b.Path))
	})
	return out[:min(n, len(out))]
}

func round1(v float64) float64 { return float64(int64(v*10+0.5)) / 10 }
