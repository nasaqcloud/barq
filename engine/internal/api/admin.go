package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"barq/engine/internal/lookup"
	"barq/engine/internal/revalidate"
	"barq/engine/internal/rules"
	"barq/engine/internal/tags"
)

const (
	maxAdminBody = 1 << 20
	// SPEC §12: 50 طلب purge/ثانية لكل token
	purgeRatePerSec = 50
	maxPurgeItems   = 1000
)

// PlaceholderToken القيمة في barq.yaml المشحون؛ واجهة الإدارة لا تعمل بها أبدًا.
const PlaceholderToken = "CHANGE_ME"

// AdminHandler موجّه واجهة الإدارة والـ purge (SPEC §6.2). كل المسارات عدا /health تتطلب Bearer:
// s.site لتوكن موقع أو توكن الإدارة، وs.admin لتوكن الإدارة وحده (auth.go).
func (s *Server) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.Handle("POST /purge", s.site(s.handlePurge))
	mux.Handle("POST /purge/url", s.site(s.handlePurgeURL))
	mux.Handle("POST /purge/all", s.site(s.handlePurgeAll))
	mux.Handle("GET /stats", s.site(s.handleStats))
	mux.Handle("GET /pages", s.site(s.handlePages))
	mux.Handle("POST /warm", s.site(s.handleWarm))
	mux.Handle("GET /metrics", s.admin(s.handleMetrics))
	mux.Handle("GET /rules", s.admin(s.handleRulesGet))
	mux.Handle("PUT /rules", s.admin(s.handleRulesPut))
	return mux
}

// AdminTokenUsable صحيح إن كان التوكن المضبوط صالحًا لتشغيل واجهة الإدارة.
func AdminTokenUsable(token string) bool {
	return len(token) >= 32 && token != PlaceholderToken
}

type purgeRequest struct {
	Tags []string  `json:"tags"`
	Mode tags.Mode `json:"mode"`
	URLs []string  `json:"urls"`
	// Host اختياري (ADR-007): يقصر الإبطال على صفحات هذا المضيف (server_name في الـ edge).
	// بدونه: كل المواقع لتوكن الإدارة، وموقع التوكن وحده لتوكن الموقع.
	Host string `json:"host"`
}

// scoped يحوّل الوسوم إلى نسخها المقيَّدة بالمضيف: المطلوب في host، أو كل مضيفي توكن الموقع إن لم يُحدد. توكن موقع
// لا يصل أبدًا إلى الوسم العام، فطلبه بلا host يبقى داخل موقعه. توكن الإدارة بلا host: كل المواقع.
func scoped(w http.ResponseWriter, sc scope, host string, list []string) ([]string, bool) {
	hosts := sc.hosts()
	if host != "" {
		if !tags.ValidHost(host) {
			writeError(w, http.StatusBadRequest, "invalid host")
			return nil, false
		}
		if !sc.allows(host) {
			writeError(w, http.StatusForbidden, "host is outside this token's site")
			return nil, false
		}
		hosts = []string{host}
	}
	if len(hosts) == 0 {
		if !sc.all {
			writeError(w, http.StatusForbidden, "no site for this token")
			return nil, false
		}
		return list, true
	}
	out := make([]string, 0, len(list)*len(hosts))
	for _, h := range hosts {
		for _, t := range list {
			out = append(out, tags.Scoped(h, t))
		}
	}
	return out, true
}

func decodeAdmin(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(io.LimitReader(r.Body, maxAdminBody)).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return false
	}
	return true
}

func (s *Server) handlePurge(w http.ResponseWriter, r *http.Request) {
	var req purgeRequest
	if !decodeAdmin(w, r, &req) {
		return
	}
	if req.Mode == "" {
		req.Mode = tags.Lazy
	}
	if req.Mode != tags.Lazy && req.Mode != tags.Hard {
		writeError(w, http.StatusBadRequest, "mode must be lazy or hard")
		return
	}
	if len(req.Tags) > maxPurgeItems {
		writeError(w, http.StatusBadRequest, "tags must be 1..1000 valid tags")
		return
	}
	list := tags.ParseList(req.Tags, maxPurgeItems)
	if len(list) == 0 {
		writeError(w, http.StatusBadRequest, "tags must be 1..1000 valid tags")
		return
	}
	if list, ok := scoped(w, scopeOf(r), req.Host, list); ok {
		s.purge(w, r, list, req.Mode)
	}
}

// handlePurgeURL مسح بالمسار للتوافق مع إضافات أخرى: يبطل وسم الرابط الضمني،
// فتسقط كل نسخ الرابط (br/gzip/جهاز) معًا.
func (s *Server) handlePurgeURL(w http.ResponseWriter, r *http.Request) {
	var req purgeRequest
	if !decodeAdmin(w, r, &req) {
		return
	}
	if len(req.URLs) == 0 || len(req.URLs) > maxPurgeItems {
		writeError(w, http.StatusBadRequest, "urls must contain 1..1000 items")
		return
	}
	cfg := s.cfg.Load()
	list := make([]string, 0, len(req.URLs))
	for _, raw := range req.URLs {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			writeError(w, http.StatusBadRequest, "invalid absolute URL: "+raw)
			return
		}
		if !scopeOf(r).allows(u.Hostname()) {
			writeError(w, http.StatusForbidden, "URL is outside this token's site: "+raw)
			return
		}
		path := u.EscapedPath()
		if path == "" {
			path = "/"
		}
		// نفس الاستعلام الذي دخل وسم الرابط عند التخزين: بعد allow_query لقاعدة الرابط
		d := cfg.Decide(rules.Request{Host: u.Hostname(), Method: http.MethodGet, Path: path, Query: u.RawQuery})
		list = append(list, tags.URLPrefix+lookup.URLFingerprint(u.Hostname(), path, d.Query(u.RawQuery), cfg.Key.IgnoreQuery))
	}
	s.purge(w, r, list, tags.Lazy)
}

// handlePurgeAll يقبل جسمًا فارغًا أو {} أو {"host":"…"}؛ مع host يُبطل موقعًا واحدًا فقط.
func (s *Server) handlePurgeAll(w http.ResponseWriter, r *http.Request) {
	var req purgeRequest
	body, err := io.ReadAll(io.LimitReader(r.Body, maxAdminBody))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if len(bytes.TrimSpace(body)) > 0 && json.Unmarshal(body, &req) != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if list, ok := scoped(w, scopeOf(r), req.Host, []string{tags.Site}); ok {
		s.purge(w, r, list, tags.Lazy)
	}
}

func (s *Server) purge(w http.ResponseWriter, r *http.Request, list []string, mode tags.Mode) {
	start := time.Now()
	deleted, err := s.tags.Purge(r.Context(), list, mode)
	if err != nil {
		s.logger.Error("purge failed", "tags", list, "mode", mode, "err", err)
		writeError(w, http.StatusServiceUnavailable, "store unavailable")
		return
	}
	s.stats.recordPurge(list, string(mode))
	if mode == tags.Lazy && s.fetcher != nil {
		go s.warmAfterPurge(list)
	}
	// سجل تدقيق للعمليات الواسعة (SPEC §12)
	if mode == tags.Hard || slices.ContainsFunc(list, tags.IsSite) {
		s.logger.Warn("audit: wide purge", "tags", list, "mode", mode, "deleted", deleted, "remote", r.RemoteAddr)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"purged_tags": len(list),
		"mode":        mode,
		"deleted":     deleted,
		"took_us":     time.Since(start).Microseconds(),
	})
}

// rateLimiter دلو رموز بسيط لكل توكن.
type rateLimiter struct {
	mu     sync.Mutex
	tokens float64
	last   time.Time
	rate   float64
}

func newRateLimiter(perSec float64) *rateLimiter {
	return &rateLimiter{tokens: perSec, rate: perSec}
}

func (l *rateLimiter) allow(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.last.IsZero() {
		l.tokens += now.Sub(l.last).Seconds() * l.rate
		if l.tokens > l.rate {
			l.tokens = l.rate
		}
	}
	l.last = now
	if l.tokens < 1 {
		return false
	}
	l.tokens--
	return true
}

// maxWarmScan حد صفحات warm_after_purge التي تُفحص في purge واحد. المجموعة صغيرة عادةً
// (الرئيسية وصفحاتها)؛ الحد يمنع قاعدة واسعة بالخطأ من تحويل كل purge إلى مسح كامل.
const maxWarmScan = 1000

// warmAfterPurge يجدّد فورًا صفحات warm_after_purge التي أبطلها هذا الـ purge (SPEC §8)، كي لا
// يرى أول زائر بعد النشر النسخة القديمة (STALE). يعمل بعد الرد: الإبطال نفسه يبقى O(1).
func (s *Server) warmAfterPurge(purged []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	keys, err := s.store.Keys(ctx, tags.Warm)
	if err != nil {
		s.logger.Warn("warm after purge: list keys", "err", err)
		return
	}
	if len(keys) > maxWarmScan {
		s.logger.Warn("warm after purge: too many warm pages, scanning a subset", "pages", len(keys), "limit", maxWarmScan)
		keys = keys[:maxWarmScan]
	}
	all := slices.Contains(purged, tags.Site)
	queued := 0
	for _, k := range keys {
		e, err := s.store.Get(ctx, k)
		if err != nil {
			continue // حُذفت منذ قراءة الفهرس
		}
		if e.URI == "" || (!all && !slices.ContainsFunc(e.Tags, func(t string) bool { return slices.Contains(purged, t) })) {
			continue
		}
		if s.reval.Enqueue(revalidate.Job{Key: e.Key, Host: e.Host, URI: e.URI, Header: e.ReqHeader}) {
			queued++
		}
	}
	if queued > 0 {
		s.logger.Info("warm after purge", "queued", queued)
	}
}
