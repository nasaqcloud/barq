package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"barq/engine/internal/esi"
	"barq/engine/internal/lookup"
	"barq/engine/internal/revalidate"
	"barq/engine/internal/rules"
	"barq/engine/internal/store"
	"barq/engine/internal/tags"
)

// حالات X-Barq-Cache (SPEC §6.3).
const (
	cacheHit        = "HIT"
	cacheMiss       = "MISS"
	cacheStale      = "STALE"
	cacheStaleError = "STALE-ERROR"
	cacheBypass     = "BYPASS"
)

const maxLookupBody = 64 << 10 // جسم طلب lookup صغير دائمًا

// variantHeaders هيدرات الطلب التي تُحفظ مع الصفحة لإعادة إنتاج نفس النسخة عند التجديد الخلفي.
// Host الخام لا يدخل المفتاح (SPEC §12)، لكن التجديد يعيده كما وصل كي يولّد المصدر نفس الصفحة.
// X-Forwarded-Proto للسبب نفسه: TLS ينتهي في Nginx، وبدونه يولّد المصدر في التجديد روابط http://
// على موقع HTTPS. زيارة http لها مفتاحها (lookup.PlainHTTP)؛ والزائر لا يملكه لأن Nginx يكتبه ($scheme) فوق ما يرسله.
var variantHeaders = []string{"User-Agent", "Sec-CH-UA-Mobile", "Accept-Language", "Host", "X-Forwarded-Proto"}

// lookupRequest جسم POST /_barq/lookup. الـ edge يرسل host من server_name لا من Host الخام (SPEC §12).
type lookupRequest struct {
	Host    string            `json:"host"`
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Query   string            `json:"query"`
	Headers map[string]string `json:"headers"`
}

func (req lookupRequest) uri() string {
	if req.Query == "" {
		return req.Path
	}
	return req.Path + "?" + req.Query
}

// missMeta ما عرفه المحرك وقت الـ MISS ويحتاجه عند /_barq/store.
type missMeta struct {
	policy    rules.Policy
	varyBy    []string // أبعاد المفتاح: ما عداها في Vary يمنع التخزين
	seq       uint64   // التسلسل العام لحظة الـ MISS (ADR-002)
	urlTag    string   // وسم الرابط الضمني لـ /purge/url
	warm      bool     // قاعدة warm_after_purge: تُوسم الصفحة بـ tags.Warm
	host, uri string
	reqHeader http.Header
	start     time.Time // لحظة إصدار الرمز: زمن المصدر = وصول /_barq/store ناقصها
}

func (m missMeta) warmTag() string {
	if m.warm {
		return tags.Warm
	}
	return ""
}

func (s *Server) handleLookup(w http.ResponseWriter, r *http.Request) {
	var req lookupRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxLookupBody)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid lookup JSON")
		return
	}
	req.Method = strings.ToUpper(req.Method)
	noteAccess(r.Context(), req.Host, req.Method, req.Path)
	if req.Method == "" || !strings.HasPrefix(req.Path, "/") {
		writeError(w, http.StatusBadRequest, "method and absolute path are required")
		return
	}
	hdr := make(http.Header, len(req.Headers))
	for k, v := range req.Headers {
		hdr.Set(k, v)
	}

	cfg := s.cfg.Load()

	// قواعد أمان ثابتة قبل أي قاعدة قابلة للضبط (SPEC §7.3 و§11)
	switch {
	case req.Method != http.MethodGet && req.Method != http.MethodHead:
		s.bypass(w, "method")
		return
	case hdr.Get("Range") != "":
		s.bypass(w, "range")
		return
	case lookup.HasBypassCookie(hdr, cfg.Key.BypassCookies):
		s.bypass(w, "cookie")
		return
	}

	d := cfg.Decide(rules.Request{Host: req.Host, Method: req.Method, Path: req.Path, Query: req.Query, Header: hdr})
	if d.Action != rules.ActionCache {
		s.bypass(w, string(d.Action))
		return
	}

	// allow_query للقاعدة (SPEC §12): معاملات خارجها لا تصنع مفتاحًا جديدًا، والمصدر يستلم الاستعلام كاملًا
	keyQuery := d.Query(req.Query)
	key := lookup.Key(lookup.Request{Host: req.Host, Path: req.Path, Query: keyQuery, Header: hdr}, cfg.Key.IgnoreQuery, d.VaryBy)
	w.Header().Set("X-Barq-Key", key)
	head := req.Method == http.MethodHead
	now := s.now()

	entry, state, err := s.classify(r.Context(), key, now)
	if err != nil {
		s.storeFailed(w, "classify", key, err)
		return
	}
	if state == stateFresh || state == stateStale {
		cache := cacheHit
		if state == stateStale {
			cache = cacheStale
		}
		served, err := s.serveOrForget(w, r, entry, now, head, hdr, cache)
		if err != nil {
			s.storeFailed(w, "open", key, err)
			return
		}
		if served {
			if state == stateStale {
				// SPEC §5.4: القديم فورًا + تجديد خلفي واحد للمفتاح
				s.scheduleRevalidation(entry)
			}
			return
		}
		state = stateBodyMissing
	}

	// MISS. fallback: نسخة ضمن stale_if_error تُقدَّم إن فشل المصدر (SPEC §5.4)
	if state != stateBodyMissing && entry != nil && entry.Age(now) < entry.TTL+entry.StaleIfError {
		w.Header().Set("X-Barq-Fallback", "1")
	}
	w.Header().Set("X-Barq-Cache", cacheMiss)
	if head {
		// HEAD لا يقود ولا ينتظر: رده بلا جسم ولا يصلح لتخزين نسخة GET
		w.Header().Set("X-Barq-Reason", state.String())
		s.stats.record(cacheMiss)
		w.WriteHeader(http.StatusNotFound)
		return
	}

	seq, err := s.store.Seq(r.Context())
	if err != nil {
		w.Header().Del("X-Barq-Fallback")
		s.storeFailed(w, "seq", key, err)
		return
	}
	meta := missMeta{
		policy:    d.Policy,
		varyBy:    d.VaryBy,
		seq:       seq,
		urlTag:    tags.URLPrefix + lookup.URLFingerprint(req.Host, req.Path, keyQuery, cfg.Key.IgnoreQuery),
		warm:      d.WarmAfterPurge,
		host:      req.Host,
		uri:       req.uri(),
		reqHeader: pick(hdr, variantHeaders),
		start:     now,
	}
	call, leader := s.sf.Acquire(now, key, meta)
	if leader && state != stateBodyMissing {
		// فحص مزدوج: الفحص الأول والقفل ليسا ذريين معًا؛ طلب فحص المخزن قبل تخزين القائد السابق
		// وأخذ القفل بعد انتهائه يصير قائدًا ثانيًا ويطلب المصدر مرة أخرى بلا داعٍ
		if e, st, err := s.classify(r.Context(), key, s.now()); err == nil && st == stateFresh {
			s.sf.Done(call, true)
			w.Header().Del("X-Barq-Fallback")
			if served, _ := s.serveOrForget(w, r, e, s.now(), false, hdr, cacheHit); served {
				return
			}
			call, leader = s.sf.Acquire(s.now(), key, meta)
		}
	}
	if leader && state == stateAbsent {
		if ok, first := s.guard.allow(now, req.Host, cfg.Key.MaxNewPerMinute); !ok {
			s.sf.Done(call, false) // من ينتظر هذا المفتاح يذهب للمصدر بنفسه
			s.stats.guarded.Add(1)
			if first {
				s.logger.Warn("key guard: too many new keys, bypassing new keys until next minute",
					"host", req.Host, "limit_per_minute", cfg.Key.MaxNewPerMinute)
			}
			w.Header().Del("X-Barq-Key")
			s.bypass(w, "key_guard")
			return
		}
	}
	if leader {
		w.Header().Set("X-Barq-Reason", state.String())
		w.Header().Set("X-Barq-Lock-Token", call.Token)
		s.stats.record(cacheMiss)
		w.WriteHeader(http.StatusNotFound)
		return
	}

	// طلب آخر يجلب نفس الصفحة الآن: ننتظر نتيجته بدل قصف المصدر (SPEC §5.4)
	wait := time.Duration(cfg.Engine.LockWaitMS) * time.Millisecond
	stored, finished := call.Wait(r.Context(), wait)
	if stored {
		if e, err := s.store.Get(r.Context(), key); err == nil {
			w.Header().Del("X-Barq-Fallback")
			if served, _ := s.serveOrForget(w, r, e, s.now(), false, hdr, cacheHit); served {
				return
			}
		}
	}
	// لم تُخزَّن نتيجة (رد غير قابل للكاش، أو مهلة): هذا الطلب يذهب للمصدر بنفسه بلا رمز
	reason := "uncacheable"
	if !finished {
		reason = "lock_timeout"
	}
	w.Header().Set("X-Barq-Reason", reason)
	s.stats.record(cacheMiss)
	w.WriteHeader(http.StatusNotFound)
}

type entryState int

const (
	stateAbsent entryState = iota
	stateFresh
	stateStale       // منتهية أو مُبطَلة، ضمن نافذة stale، وقابلة للتجديد الخلفي
	stateExpired     // منتهية خارج نافذة stale
	stateInvalidated // مُبطَلة ولا يمكن تقديمها قديمة
	stateBodyMissing
)

func (st entryState) String() string {
	return [...]string{"absent", "fresh", "stale", "expired", "invalidated", "body_missing"}[st]
}

// classify يحدد حالة الصفحة المخزنة (SPEC §5.4). entry غير nil لكل الحالات عدا absent.
func (s *Server) classify(ctx context.Context, key string, now time.Time) (*store.Entry, entryState, error) {
	e, err := s.store.Get(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		return nil, stateAbsent, nil
	}
	if err != nil {
		return nil, stateAbsent, err
	}
	invalidated, err := s.tags.Invalidated(ctx, e)
	if err != nil {
		return nil, stateAbsent, err
	}
	if !invalidated && e.Fresh(now) {
		return e, stateFresh, nil
	}
	// التجديد الخلفي يحتاج رابط الصفحة وطريقًا للمصدر؛ وإلا تُعامل كـ MISS عادي
	if s.fetcher != nil && e.URI != "" && e.Age(now) < e.TTL+e.Stale {
		return e, stateStale, nil
	}
	if invalidated {
		return e, stateInvalidated, nil
	}
	return e, stateExpired, nil
}

// serveOrForget يقدّم الصفحة؛ إن غاب جسمها عن المخزن يحذف أثرها ويعيد false كي تُعامل كـ MISS.
// خطأ قراءة آخر (قرص معطل مؤقتًا) يُعاد كما هو ولا يحذف شيئًا.
func (s *Server) serveOrForget(w http.ResponseWriter, r *http.Request, e *store.Entry, now time.Time, head bool, hdr http.Header, cache string) (bool, error) {
	served, err := s.serveEntry(w, r, e, now, head, hdr, cache)
	if err != nil {
		return false, err
	}
	if served {
		s.stats.record(cache)
	}
	if !served {
		// الصفحة استُبدلت أو حُذفت منذ قراءتها وجسم نسختها زال: الموجود الآن سليم، لا يُحذف
		if cur, err := s.store.Get(r.Context(), e.Key); err != nil || cur.BodyID != e.BodyID {
			return false, nil
		}
		// metadata بلا جسم على القرص (حُذف يدويًا أو انقطاع): نحذف الأثر ونعيد التوليد
		if err := s.store.Delete(r.Context(), e.Key); err != nil {
			s.logger.Warn("delete entry without body", "key", e.Key, "err", err)
		}
	}
	return served, nil
}

func (s *Server) scheduleRevalidation(e *store.Entry) {
	if _, running := s.sf.Running(s.now(), e.Key); running {
		return // طلب للمصدر جارٍ أصلًا على هذا المفتاح
	}
	s.reval.Enqueue(revalidate.Job{Key: e.Key, Host: e.Host, URI: e.URI, Header: e.ReqHeader})
}

// storeFailed: المخزن معطل → لا نُسقط الموقع: BYPASS مع تسجيل الخطأ (SPEC §11 سيناريو 7).
func (s *Server) storeFailed(w http.ResponseWriter, op, key string, err error) {
	s.logger.Error("store failed", "op", op, "key", key, "err", err)
	s.bypass(w, "store_error")
}

func (s *Server) bypass(w http.ResponseWriter, reason string) {
	s.stats.record(cacheBypass)
	w.Header().Set("X-Barq-Cache", cacheBypass)
	w.Header().Set("X-Barq-Reason", reason)
	w.WriteHeader(http.StatusNoContent)
}

func pick(h http.Header, names []string) http.Header {
	out := make(http.Header)
	for _, n := range names {
		if v := h.Get(n); v != "" {
			out.Set(n, v)
		}
	}
	return out
}

// serveEntry يرد بـ 200 دائمًا؛ حالة الصفحة الأصلية في X-Barq-Status كي يفرّق الـ edge
// بين «وجدتُ صفحة 404 مخزنة» و«MISS». الجسم يُبث من المخزن بالترميز الأفضل الذي يقبله العميل.
// يعيد false بلا خطأ إن غاب الجسم عن المخزن.
func (s *Server) serveEntry(w http.ResponseWriter, r *http.Request, e *store.Entry, now time.Time, head bool, reqHdr http.Header, cache string) (bool, error) {
	if len(e.Includes) > 0 {
		return s.serveAssembled(w, r, e, now, head, cache)
	}
	enc := chooseEncoding(reqHdr.Get("Accept-Encoding"), e.Sizes)
	etag := e.ETag
	if enc != store.Identity && !strings.HasPrefix(etag, "W/") {
		// تمثيل مختلف لنفس المحتوى: ETag ضعيف كما يفعل nginx مع gzip
		etag = "W/" + etag
	}
	notModified := e.ETag != "" && etagMatches(reqHdr.Get("If-None-Match"), e.ETag)

	var body io.ReadCloser
	if !head && !notModified {
		var err error
		if body, err = s.store.Open(r.Context(), e, enc); errors.Is(err, store.ErrNotFound) {
			return false, nil
		} else if err != nil {
			return false, err
		}
		defer body.Close()
	}

	h := w.Header()
	for k, vs := range e.Header {
		h[k] = slices.Clone(vs)
	}
	h.Set("X-Barq-Cache", cache)
	h.Set("X-Barq-Age", strconv.Itoa(int(e.Age(now).Seconds())))
	if etag != "" {
		h.Set("ETag", etag)
	}
	if len(e.Sizes) > 1 {
		addVary(h, "Accept-Encoding")
	}
	if enc != store.Identity {
		h.Set("Content-Encoding", enc)
	}

	if notModified {
		h.Set("X-Barq-Status", "304")
		h.Del("Content-Length")
		w.WriteHeader(http.StatusOK)
		return true, nil
	}
	h.Set("X-Barq-Status", strconv.Itoa(e.Status))
	h.Set("Content-Length", strconv.FormatInt(e.Sizes[enc], 10))
	w.WriteHeader(http.StatusOK)
	if body != nil {
		if _, err := io.Copy(w, body); err != nil {
			s.logger.Warn("stream body", "key", e.Key, "err", err)
		}
	}
	return true, nil
}

func addVary(h http.Header, field string) {
	for _, v := range h.Values("Vary") {
		for _, f := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(f), field) {
				return
			}
		}
	}
	h.Add("Vary", field)
}

func etagMatches(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" {
		return false
	}
	if strings.TrimSpace(ifNoneMatch) == "*" {
		return true
	}
	// مقارنة ضعيفة (RFC 9110 §13.1.2): W/"x" يطابق "x"
	want := strings.TrimPrefix(etag, "W/")
	for _, c := range strings.Split(ifNoneMatch, ",") {
		if strings.TrimPrefix(strings.TrimSpace(c), "W/") == want {
			return true
		}
	}
	return false
}

// هيدرات لا تُخزَّن أبدًا: خاصة بالاتصال، أو شخصية (SPEC §12)، أو تعود لطلب الـ edge نفسه
// لا لرد المصدر (الـ edge يرسل هيدرات الرد الأصلي كهيدرات لطلب /_barq/store).
var droppedHeaders = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Proxy-Connection": true, "Proxy-Authenticate": true,
	"Proxy-Authorization": true, "Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
	"Content-Length": true, "Date": true, "Age": true,
	"Set-Cookie": true, "Cookie": true, "Authorization": true,
	"Host": true, "User-Agent": true, "Accept": true, "Accept-Encoding": true, "Expect": true,
}

var cacheableStatus = map[int]bool{http.StatusOK: true, http.StatusMovedPermanently: true, http.StatusNotFound: true}

func (s *Server) handleStore(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("X-Barq-Key")
	now := s.now()

	call, ok := s.sf.Lookup(now, key, r.Header.Get("X-Barq-Lock-Token"))
	if !ok {
		// لا تخزين بلا MISS صادر من المحرك لهذا المفتاح: يمنع تسميم الكاش بطلب store مزوَّر
		writeError(w, http.StatusConflict, "unknown or expired lock token")
		return
	}
	stored := false
	defer func() { s.sf.Done(call, stored) }() // يوقظ المنتظرين في كل المسارات
	miss := call.Meta.(missMeta)

	// الـ edge يحرر القفل بلا جسم عندما يعرف مسبقًا أن الرد غير قابل للكاش (كوكي، 5xx، كبير)
	if r.Header.Get("X-Barq-Release") == "1" {
		if st, err := strconv.Atoi(r.Header.Get("X-Barq-Status")); err == nil {
			s.dropRefused(r.Context(), key, st)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	status, err := strconv.Atoi(r.Header.Get("X-Barq-Status"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing X-Barq-Status")
		return
	}
	// المصدر رد (قابلًا للكاش أم لا): زمنه من إصدار الرمز
	if !miss.start.IsZero() {
		s.stats.recordUpstream(now, miss.host, miss.uri, now.Sub(miss.start))
	}
	cfg := s.cfg.Load()
	reason := uncacheable(status, r.Header)
	if reason == "" {
		if field := unkeyedVary(r.Header, miss.varyBy, cfg.Key.IgnoreVary); field != "" {
			reason = "Vary: " + field + " is not part of the cache key"
			s.reportUnkeyedVary(now, miss.host, miss.uri, field)
		}
	}
	if reason != "" || selfRedirect(status, r.Header.Get("Location"), miss.uri) {
		if reason == "" {
			reason = "redirect to the same URL"
		}
		s.dropRefused(r.Context(), key, status)
		writeError(w, http.StatusUnprocessableEntity, reason)
		return
	}

	limit := cfg.Store.MaxBodyBytes()
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "read body")
		return
	}
	if int64(len(body)) > limit {
		writeError(w, http.StatusUnprocessableEntity, "body exceeds max_body_mb")
		return
	}

	policy := miss.policy
	if v, ok := positiveInt(r.Header.Get("X-Barq-TTL")); ok {
		policy.TTL = v // هيدر المصدر يتجاوز القاعدة دائمًا (SPEC §8)
	}
	if v, ok := positiveInt(r.Header.Get("X-Barq-Stale")); ok {
		policy.Stale = v
	}

	header := make(http.Header)
	for k, vs := range r.Header {
		if droppedHeaders[k] || strings.HasPrefix(k, "X-Barq-") {
			continue
		}
		header[k] = slices.Clone(vs)
	}
	header.Del("Vary") // يُعاد بناؤه عند التقديم حسب الترميزات المخزنة

	// صفحة بأجزاء ديناميكية (ADR-006): تُجمَّع عند كل تقديم، فلا ضغط مسبق ولا ETag ثابت لمحتوى يتغير
	var includes []store.Include
	if esi.Contains(body) {
		includes = esi.Scan(body, max(cfg.Fragments.MaxPerPage, 1))
	}
	bodies := map[string][]byte{store.Identity: body}
	etag := ""
	if len(includes) > 0 {
		header.Del("ETag")
	} else {
		bodies = precompress(body, header, cfg.Store.Precompress)
		if etag = header.Get("ETag"); etag == "" {
			sum := sha256.Sum256(body)
			etag = `"` + hex.EncodeToString(sum[:8]) + `"`
			header.Set("ETag", etag)
		}
	}

	originTags, dropped, overflow := tags.ParseReport(r.Header.Get("X-Barq-Tags"))
	s.reportTagOverflow(now, miss.host, miss.uri, dropped, overflow)

	entry := &store.Entry{
		Key:          key,
		Status:       status,
		Header:       header,
		Includes:     includes,
		Bodies:       bodies,
		Tags:         tags.WithImplicit(originTags, miss.host, miss.urlTag, miss.warmTag()),
		ETag:         etag,
		CreatedAt:    now,
		TTL:          policy.TTLDuration(),
		Stale:        policy.StaleDuration(),
		StaleIfError: policy.StaleIfErrorDuration(),
		Seq:          miss.seq,
		Host:         miss.host,
		URI:          miss.uri,
		ReqHeader:    miss.reqHeader,
	}
	if err := s.store.Put(r.Context(), entry); err != nil {
		s.logger.Error("store put failed", "key", key, "err", err)
		writeError(w, http.StatusServiceUnavailable, "store unavailable")
		return
	}
	stored = true
	go s.checkTagSizes(s.store, now, entry.Tags)
	w.WriteHeader(http.StatusCreated)
}

// handleFallback يقدّم آخر نسخة مخزنة عندما فشل المصدر (5xx/timeout) ما دامت ضمن
// stale_if_error (SPEC §5.4)، ويحرر رمز الـ MISS إن أُرسل.
func (s *Server) handleFallback(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("X-Barq-Key")
	now := s.now()
	if call, ok := s.sf.Lookup(now, key, r.Header.Get("X-Barq-Lock-Token")); ok {
		s.sf.Done(call, false)
	}
	e, err := s.store.Get(r.Context(), key)
	if err != nil || e.Age(now) >= e.TTL+e.StaleIfError {
		writeError(w, http.StatusNotFound, "no fallback copy")
		return
	}
	path, _, _ := strings.Cut(e.URI, "?")
	noteAccess(r.Context(), e.Host, http.MethodGet, path)
	if served, err := s.serveOrForget(w, r, e, now, false, r.Header, cacheStaleError); err != nil || !served {
		writeError(w, http.StatusNotFound, "fallback body unavailable")
	}
}

// revalidateJob يُنفَّذ في عمال التجديد: يأخذ القيادة على المفتاح ويطلب الصفحة من الـ edge.
// التخزين نفسه يصل عبر /_barq/store بالرمز كأي MISS.
func (s *Server) revalidateJob(ctx context.Context, job revalidate.Job) error {
	cfg := s.cfg.Load()
	path, query, _ := strings.Cut(job.URI, "?")
	d := cfg.Decide(rules.Request{Host: job.Host, Method: http.MethodGet, Path: path, Query: query, Header: job.Header})
	if d.Action != rules.ActionCache {
		return nil // تغيّرت القواعد منذ التخزين
	}
	seq, err := s.store.Seq(ctx)
	if err != nil {
		return err
	}
	meta := missMeta{
		policy:    d.Policy,
		varyBy:    d.VaryBy,
		seq:       seq,
		urlTag:    tags.URLPrefix + lookup.URLFingerprint(job.Host, path, d.Query(query), cfg.Key.IgnoreQuery),
		warm:      d.WarmAfterPurge,
		host:      job.Host,
		uri:       job.URI,
		reqHeader: job.Header,
		start:     s.now(),
	}
	call, leader := s.sf.Acquire(s.now(), job.Key, meta)
	if !leader {
		return nil
	}
	// فحص مزدوج كما في MISS: طلب STALE صنّف النسخة القديمة قبل اكتمال تجديد سابق، ثم جدول هذا
	// التجديد بعد تحرير قفله وخروج المفتاح من الطابور. النسخة طازجة الآن: لا طلب ثانٍ للمصدر.
	if _, st, err := s.classify(ctx, job.Key, s.now()); err == nil && st == stateFresh {
		s.sf.Done(call, true)
		return nil
	}
	if err := s.fetcher.Fetch(ctx, job, call.Token); err != nil {
		s.sf.Done(call, false)
		return err
	}
	return nil
}

// dropRefused يحذف النسخة المخزَّنة لمفتاح رد المصدرُ عليه الآن برد لا يُخزَّن (X-Barq-Bypass، كوكي،
// no-store، كبير…). بدونه تبقى النسخة القديمة تُخدم STALE حتى نهاية نافذة stale، لأن كل تجديد يُرفض
// فلا يحل محلها شيء (رُصد في التجربة الحية: /feed/ 20 ساعة). الصفر وما فوق 499 خطأ مصدر مؤقت:
// النسخة تبقى احتياطًا (stale-if-error). على MISS بلا نسخة سابقة الحذف لا يفعل شيئًا.
func (s *Server) dropRefused(ctx context.Context, key string, status int) {
	if status <= 0 || status >= 500 {
		return
	}
	if err := s.store.Delete(ctx, key); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.logger.Warn("drop refused entry failed", "key", key, "err", err)
	}
}

// uncacheable يعيد سبب رفض التخزين أو "" إن كان الرد قابلًا للكاش (SPEC §7.3 و§12).
func uncacheable(status int, h http.Header) string {
	if !cacheableStatus[status] {
		return "status " + strconv.Itoa(status) + " is not cacheable"
	}
	if h.Get("X-Barq-Bypass") == "1" {
		return "origin requested bypass"
	}
	if len(h.Values("Set-Cookie")) > 0 {
		return "response sets cookies"
	}
	for _, cc := range h.Values("Cache-Control") {
		for _, d := range strings.Split(strings.ToLower(cc), ",") {
			switch strings.TrimSpace(d) {
			case "private", "no-store":
				return "Cache-Control " + strings.TrimSpace(d)
			}
		}
	}
	for _, v := range h.Values("Vary") {
		for _, f := range strings.Split(v, ",") {
			switch strings.ToLower(strings.TrimSpace(f)) {
			case "cookie", "*":
				return "Vary: " + strings.TrimSpace(f)
			}
		}
	}
	return ""
}

// varyDimension بُعد vary_by الذي يغطي هيدر Vary.
var varyDimension = map[string]string{"user-agent": "device", "sec-ch-ua-mobile": "device", "accept-language": "lang"}

// unkeyedVary أول هيدر في Vary لا يميّزه المفتاح، أو "" (ADR-011). تخزين رد كهذا يعطي كل الزوار نسخة أول زائر:
// صفحة JSON لمن طلب HTML، أو عملة غيره. ignore استثناء المدير لهيدر يعلم أنه لا يغيّر الصفحة.
func unkeyedVary(h http.Header, varyBy, ignore []string) string {
	for _, v := range h.Values("Vary") {
		for _, f := range strings.Split(v, ",") {
			f = strings.TrimSpace(f)
			name := strings.ToLower(f)
			switch {
			case name == "", name == "accept-encoding", // الترميزات تُبنى هنا (ADR-003)
				name == "host", name == "x-forwarded-proto", name == "x-forwarded-host", // في المفتاح
				strings.HasPrefix(name, "barq-"), strings.HasPrefix(name, "x-barq-"): // هيدراتنا: لا تصل من زائر
				continue
			case slices.Contains(varyBy, varyDimension[name]) && varyDimension[name] != "":
				continue
			case slices.ContainsFunc(ignore, func(i string) bool { return strings.EqualFold(i, f) }):
				continue
			}
			return f
		}
	}
	return ""
}

// selfRedirect صحيح لتحويل يشير لنفس المسار والاستعلام: لا يكون إلا توحيد مضيف أو منفذ أو بروتوكول
// (canonical)، وهذا يتبع Host الطلب بينما المفتاح لا يتبعه — تخزينه يعطي كل الزوار حلقة تحويل.
// طلب واحد بـ Host غير معتاد كان سيكفي لتسميم الصفحة (SPEC §12).
func selfRedirect(status int, location, uri string) bool {
	if status < 300 || status > 399 || location == "" {
		return false
	}
	u, err := url.Parse(location)
	if err != nil {
		return true // تحويل لا يُفهم هدفه لا يُخزن
	}
	target := u.EscapedPath()
	if target == "" {
		target = "/"
	}
	if u.RawQuery != "" {
		target += "?" + u.RawQuery
	}
	return target == uri
}

func positiveInt(s string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	return n, err == nil && n > 0
}

// Fetcher يطلب صفحة من الـ edge للتجديد الخلفي.
type Fetcher interface {
	Fetch(ctx context.Context, job revalidate.Job, token string) error
}

// EnableRevalidation يفعّل تقديم STALE مع التجديد الخلفي. بدونه الصفحات المنتهية تُعامل كـ MISS.
func (s *Server) EnableRevalidation(f Fetcher) { s.fetcher = f }

// RunRevalidation يشغّل عمال التجديد حتى إلغاء ctx.
func (s *Server) RunRevalidation(ctx context.Context) {
	workers := max(s.cfg.Load().Engine.Workers, 1)
	s.reval.Run(ctx, workers, s.revalidateJob, func(j revalidate.Job, err error) {
		s.logger.Warn("revalidation failed", "key", j.Key, "uri", j.URI, "err", err)
	})
}
