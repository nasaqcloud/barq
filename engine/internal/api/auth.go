package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"barq/engine/internal/lookup"
	"barq/engine/internal/tags"
)

// التوكنات (ADR-011). اثنان:
//   - توكن الإدارة (engine.admin_token): كل المسارات وكل المواقع. لا يغادر السيرفر.
//   - توكن موقع: site.<hex>.<domain>، مشتق من توكن الإدارة بـ HMAC، ويصل إلى موقعه (الدومين وwww) وحده. هو ما
//     يوضع في إعدادات تطبيق الموقع: من يقرؤه يمسح كاش موقعه ولا يمس غيره.
//
// الاشتقاق يغني عن سجل توكنات: لا ملف جديد ولا إعادة تشغيل عند إضافة موقع، وتدوير توكن الإدارة يُبطلها كلها.

const (
	siteTokenPrefix = "site."
	siteTokenLabel  = "barq-site-token:v1:" // يفصل هذا الاشتقاق عن أي استعمال آخر للمفتاح
)

// SiteToken يشتق توكن الدومين. www.<domain> و<domain> توكن واحد.
func SiteToken(adminToken, domain string) (string, error) {
	if !AdminTokenUsable(adminToken) {
		return "", errors.New("engine.admin_token is unset, CHANGE_ME, or shorter than 32 chars")
	}
	domain = siteDomain(domain)
	if !tags.ValidHost(domain) || !strings.Contains(domain, ".") {
		return "", errors.New("invalid domain")
	}
	mac := hmac.New(sha256.New, []byte(adminToken))
	mac.Write([]byte(siteTokenLabel + domain))
	return siteTokenPrefix + hex.EncodeToString(mac.Sum(nil)) + "." + domain, nil
}

func siteDomain(host string) string {
	return strings.TrimPrefix(lookup.NormalizeHost(host), "www.")
}

// scope ما يصل إليه توكن الطلب. القيمة الصفرية لا تصل إلى شيء: معالج يُستدعى بلا مصادقة لا يفتح كل المواقع.
type scope struct {
	all    bool
	domain string
}

func (sc scope) allows(host string) bool {
	return sc.all || (sc.domain != "" && siteDomain(host) == sc.domain)
}

// hosts المضيفون الذين يُقيَّد بهم طلب لم يحدد host. لا شيء لتوكن الإدارة (كل المواقع) ولا للقيمة الصفرية (لا موقع).
func (sc scope) hosts() []string {
	if sc.all || sc.domain == "" {
		return nil
	}
	return []string{sc.domain, "www." + sc.domain}
}

type scopeKey struct{}

func scopeOf(r *http.Request) scope {
	sc, _ := r.Context().Value(scopeKey{}).(scope)
	return sc
}

// authenticate يحدد نطاق التوكن. المقارنة بزمن ثابت (SPEC §12).
func authenticate(adminToken, got string) (scope, bool) {
	if subtle.ConstantTimeCompare([]byte(got), []byte(adminToken)) == 1 {
		return scope{all: true}, true
	}
	rest, ok := strings.CutPrefix(got, siteTokenPrefix)
	if !ok {
		return scope{}, false
	}
	_, domain, ok := strings.Cut(rest, ".")
	if !ok {
		return scope{}, false
	}
	want, err := SiteToken(adminToken, domain)
	// want بالدومين المطبَّع: www.example.com أو EXAMPLE.COM في التوكن لا يطابق
	if err != nil || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		return scope{}, false
	}
	return scope{domain: domain}, true
}

// site مسار يقبل التوكنين؛ المعالج يقيّد نفسه بـ scopeOf.
func (s *Server) site(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := s.cfg.Load().Engine.AdminToken
		if !AdminTokenUsable(want) {
			writeError(w, http.StatusServiceUnavailable, "admin token not configured")
			return
		}
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		sc, valid := authenticate(want, got)
		if !ok || !valid {
			writeError(w, http.StatusUnauthorized, "invalid token")
			return
		}
		limiter := s.limiter
		if !sc.all {
			limiter = s.siteLimits.get(sc.domain)
		}
		if !limiter.allow(s.now()) {
			writeError(w, http.StatusTooManyRequests, "purge rate limit exceeded")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), scopeKey{}, sc)))
	})
}

// admin مسار لتوكن الإدارة وحده: إعداد المحرك كله أو أرقام كل المواقع.
func (s *Server) admin(next http.HandlerFunc) http.Handler {
	return s.site(func(w http.ResponseWriter, r *http.Request) {
		if !scopeOf(r).all {
			writeError(w, http.StatusForbidden, "this endpoint needs the admin token")
			return
		}
		next(w, r)
	})
}

// siteLimiters حد طلبات لكل موقع: موقع يغرق الواجهة لا يوقف مسح موقع آخر. لا مدخل إلا لتوكن صحيح، فعدده بعدد
// المواقع التي أصدر لها المدير توكنًا.
type siteLimiters struct {
	mu sync.Mutex
	m  map[string]*rateLimiter
}

func (l *siteLimiters) get(domain string) *rateLimiter {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = make(map[string]*rateLimiter)
	}
	rl, ok := l.m[domain]
	if !ok {
		rl = newRateLimiter(purgeRatePerSec)
		l.m[domain] = rl
	}
	return rl
}

// siteCounters قرارات الكاش لكل مضيف منذ التشغيل، لـ /stats بتوكن موقع. الإجمالي في counters.
type siteCounters struct {
	mu sync.Mutex
	m  map[string]map[string]uint64
}

// maxSiteCounters سقف المضيفين المتتبَّعين؛ الجديد بعده لا يُعدّ (يبقى في الإجمالي).
const maxSiteCounters = 5000

func (c *siteCounters) record(host, cache string) {
	if host == "" || cache == "" {
		return
	}
	host = lookup.NormalizeHost(host)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[string]map[string]uint64)
	}
	h, ok := c.m[host]
	if !ok {
		if len(c.m) >= maxSiteCounters {
			return
		}
		h = make(map[string]uint64, 5)
		c.m[host] = h
	}
	h[cache]++
}

func (c *siteCounters) sum(hosts []string) map[string]uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]uint64, 5)
	for _, host := range hosts {
		for k, v := range c.m[host] {
			out[k] += v
		}
	}
	return out
}

// siteStats رد GET /stats بتوكن موقع: أرقام الموقع وحده، بأسماء الحقول نفسها. ما لا يُقاس لكل موقع (حجم المخزن)
// null لا رقم السيرفر كله.
func (s *Server) siteStats(w http.ResponseWriter, r *http.Request, sc scope) {
	if r.URL.Query().Get("history") != "" {
		writeError(w, http.StatusForbidden, "history covers every site and needs the admin token")
		return
	}
	n := s.siteStatsBy.sum(sc.hosts())
	served := n[cacheHit] + n[cacheStale] + n[cacheStaleError]
	ratio := 0.0
	if p := hitRatio(served, n[cacheMiss]); p != nil {
		ratio = *p
	}
	out := map[string]any{
		"site": sc.domain,
		"hits": n[cacheHit], "stale": n[cacheStale], "stale_error": n[cacheStaleError],
		"misses": n[cacheMiss], "bypass": n[cacheBypass], "hit_ratio": ratio,
		"slowest":     s.stats.slow.top(slowTop, sc.allows),
		"since":       s.started.UTC().Format(time.RFC3339),
		"uptime_s":    int64(time.Since(s.started).Seconds()),
		"pages":       nil,
		"store_bytes": nil,
	}
	var siteTags []string
	for _, h := range sc.hosts() {
		siteTags = append(siteTags, tags.Scoped(h, tags.Site))
	}
	if sizes, err := s.store.TagSizes(r.Context(), siteTags); err == nil {
		var pages int64
		for _, v := range sizes {
			pages += v
		}
		out["pages"] = pages
	}
	writeJSON(w, http.StatusOK, out)
}
