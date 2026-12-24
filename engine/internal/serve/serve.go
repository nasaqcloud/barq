// Package serve واجهة الزائر في المحرك: «المرحلة ب» من docs/edge-requirements.md §14 كما حسمها
// ADR-010 لمسار cPanel. Nginx يمرر دومينًا مفعَّلًا إلى هذا المستمع، فيخدم HIT من الكاش ويمرر
// MISS إلى المصدر (Apache) ويخزّنه — بلا Lua ولا njs ولا أي وحدة nginx إضافية.
//
// المبدأ: هذه الحزمة **لا تعيد تنفيذ أي قرار كاش**. كل قرار يمر عبر عقد docs/api.md نفسه
// (`/_barq/lookup` و`/_barq/store` و`/_barq/fallback`) لكن **في العملية**: المعالج يُنادى
// مباشرةً بـ ServeHTTP بلا قفزة socket. فالقواعد وsingleflight والوسوم وstale وESI تبقى في
// مكان واحد، ويبقى العقد منفَّذًا مرة واحدة لا مرتين (مقابل edge/lua/barq.lua المرجعي).
//
// الفروق المقصودة عن barq.lua موثَّقة عند كل موضع بتعليق «مقابل barq.lua».
package serve

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// حالات X-Barq-Cache التي تخص هذه الحزمة؛ الباقي يأتي من رد المحرك كما هو.
const (
	cacheMiss   = "MISS"
	cacheBypass = "BYPASS"
)

// FORWARD في barq.lua: هيدرات الطلب التي يحتاجها المحرك للمفتاح والقرار (docs/api.md).
// Authorization زيادة على قائمة barq.lua التاريخية (وأُضيفت إليها أيضًا كي تبقى الواجهتان
// متطابقتين): بلا تمريره لا تستطيع أي قاعدة `match.header` أن تتجاوز الطلبات المُصرَّح بها،
// وهي طلبات لا يجوز أن تُخدم من كاش مشترك. العقد لا يتغيّر: docs/api.md يقول «يكفي: …» ولا
// يحصر الهيدرات، والمحرك لا يخزّن Authorization أصلًا (droppedHeaders).
// X-Forwarded-Proto: يحفظه المحرك مع الصفحة (variantHeaders) كي يعيده التجديد الخلفي للمصدر.
var forwardHeaders = []string{"Cookie", "Accept-Encoding", "User-Agent", "Sec-CH-UA-Mobile", "Accept-Language", "If-None-Match", "Range", "Authorization", "Host", "X-Forwarded-Proto"}

// INTERNAL في barq.lua: هيدرات رد المحرك الداخلية التي لا تصل الزائر.
// مقابل barq.lua وnموذج الإثبات: Content-Length **لا** تُحذف هنا — المحرك يضبطها بحجم
// الترميز المقدَّم بالضبط ونحن نبثّ الجسم حرفيًا، فتمريرها يوفّر ردًا بطول معروف بدل chunked.
var internalRespHeaders = map[string]bool{
	"x-barq-key": true, "x-barq-lock-token": true, "x-barq-status": true,
	"x-barq-reason": true, "x-barq-fallback": true,
	"connection": true, "transfer-encoding": true,
}

// ORIGIN_HINTS في barq.lua: هيدرات يرسلها المصدر للمحرك وتُحذف قبل الزائر (SPEC §6.3).
var originHints = []string{"X-Barq-Tags", "X-Barq-TTL", "X-Barq-Stale", "X-Barq-Bypass", "X-Barq-Vary"}

// SKIP في barq_store.lua: هيدرات اتصال لا معنى لها في طلب store.
var storeSkip = map[string]bool{
	"content-length": true, "connection": true, "transfer-encoding": true,
	"keep-alive": true, "x-barq-cache": true,
}

// HeaderHost الهيدر الذي يؤكّده Nginx من $server_name (SPEC §12). لا يُقرأ من الزائر أبدًا:
// كتلة الدومين المفعَّل تضبطه بـ proxy_set_header فتطمس أي قيمة جاءت من الإنترنت.
const HeaderHost = "X-Barq-Host"

// Config إعدادات مسار serve كما تصل من engine.serve_* في barq.yaml.
type Config struct {
	// Origin عنوان المصدر (Apache على cPanel)، مثل http://127.0.0.1:8080.
	Origin string
	// Hosts الدومينات المفعَّلة. فارغة = كل ما يصل هذا المستمع مفعَّل (Nginx وحده يوجّه).
	// غير الفارغة تعمل حزامًا ثانيًا: اسم خارجها يُمرَّر للمصدر بلا كاش وبلا إثبات، فتلزم كل الأسماء (www أيضًا).
	Hosts []string
	// DisabledFile مفتاح الطوارئ (/etc/barq/disabled): وجوده ⇒ تمرير كامل بلا كاش.
	DisabledFile string
	// OriginTimeout مهلة طلب المصدر (engine.upstream_timeout_ms): للتجديد والأجزاء، ولطلب زائر له
	// نسخة احتياطية. بقية طلبات الزوار بلا مهلة هنا (originTransport).
	OriginTimeout time.Duration
	// MaxBody حد الجسم الذي يستحق التجميع للتخزين (store.max_body_mb حيًا). nil = 5 MiB.
	MaxBody func() int64
	// OriginSecret السرّ المشترك مع Apache (engine.serve_origin_secret). فارغ = معطّل:
	// لا يُرسل هيدر Barq-Proof، وBarq-Internal يبقى بقيمته التاريخية "1". التفصيل في origin.go.
	OriginSecret string
	// PerSiteSecret يرسل لكل موقع قيمة مشتقة من OriginSecret بدل السرّ نفسه (SiteSecret، ADR-011).
	PerSiteSecret bool
}

const defaultMaxBody = 5 << 20

// Handler معالج الزائر. يُستخدم كـ http.Handler، وهو أيضًا api.Fetcher وapi.FragmentFetcher
// لقناة التجديد الخلفي والأجزاء على مسار cPanel (origin.go).
type Handler struct {
	edge      http.Handler // معالج العقد نفسه (api.Server.EdgeHandler) — نداء في العملية
	origin    *url.URL
	proxy     *httputil.ReverseProxy
	transport *http.Transport
	client    *http.Client // لقناة التجديد الخلفي والأجزاء (بلا ResponseWriter)
	cfg       Config
	hosts     map[string]bool
	logger    *slog.Logger
	stats     Stats
	maxBody   func() int64

	// مفتاح الطوارئ يُفحص مرة كل ثانية لكل عملية بدل stat مع كل طلب (نفس اصطلاح barq.lua).
	killChecked atomic.Int64
	killOn      atomic.Bool
}

// New يبني المعالج. edge هو api.Server.EdgeHandler() نفسه.
func New(edge http.Handler, cfg Config, logger *slog.Logger) (*Handler, error) {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.Origin == "" {
		cfg.Origin = "http://127.0.0.1:8080"
	}
	u, err := url.Parse(cfg.Origin)
	if err != nil || u.Host == "" {
		return nil, errBadOrigin(cfg.Origin, err)
	}
	if cfg.DisabledFile == "" {
		cfg.DisabledFile = "/etc/barq/disabled"
	}
	if cfg.OriginTimeout <= 0 {
		cfg.OriginTimeout = 5 * time.Second
	}
	h := &Handler{edge: edge, origin: u, cfg: cfg, logger: logger, maxBody: cfg.MaxBody}
	h.transport = newTransport(cfg.OriginTimeout)
	// لا متابعة للتحويلات: عميل Go ينسخ Barq-Proof وBarq-Internal إلى أي دومين في Location
	// فيتسرّب السرّ. الرد 3xx نفسه يعود ويُعامل كأي رد (يُخزَّن أو يُرفض بقواعده).
	h.client = &http.Client{Transport: h.transport, CheckRedirect: noRedirect}
	if h.maxBody == nil {
		h.maxBody = func() int64 { return defaultMaxBody }
	}
	if len(cfg.Hosts) > 0 {
		h.hosts = make(map[string]bool, len(cfg.Hosts))
		for _, name := range cfg.Hosts {
			h.hosts[normalizeHost(name)] = true
		}
	}
	h.proxy = newReverseProxy(h)
	return h, nil
}

// joinHeader يدمج كل أسطر الهيدر لا الأول فقط: Get يرى السطر الأول بينما ReverseProxy يمرّر
// الأسطر كلها للمصدر، فسطر Cookie ثانٍ كان يخفي wordpress_logged_in_ عن قرار الكاش ويصل
// ووردبريس فتُخزَّن صفحة مسجَّل دخول للعامة. Cookie يُدمج بـ "; " كما يفعل nginx وPHP.
func joinHeader(h http.Header, name string) string {
	vs := h.Values(name)
	switch len(vs) {
	case 0:
		return ""
	case 1:
		return vs[0]
	}
	if name == "Cookie" {
		return strings.Join(vs, "; ")
	}
	return strings.Join(vs, ", ")
}

// noRedirect يعيد آخر رد بدل متابعة Location.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func normalizeHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(stripPort(h)), ".")
}

func stripPort(h string) string {
	if i := strings.LastIndex(h, ":"); i > 0 && !strings.Contains(h[i:], "]") {
		return h[:i]
	}
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.stats.Requests.Add(1)
	// fail-open فوق كل شيء (SPEC §13): انهيار في أي طبقة لا يعطي الزائر 5xx من Barq.
	// net/http يعزل الـ panic في اتصاله ولا يُسقط المستمع، لكنه يقطع الرد بلا محتوى؛
	// هنا نلتقطه ونخدم من المصدر ما لم تكن هيدرات الرد قد أُرسلت فعلًا.
	sw := &sentinel{ResponseWriter: w}
	defer func() {
		rec := recover()
		if rec == nil {
			return
		}
		if rec != http.ErrAbortHandler {
			h.stats.Panics.Add(1)
			h.logger.Error("serve: panic recovered; failing open to origin", "panic", rec, "path", r.URL.Path)
		}
		if sw.wrote {
			// الرد بدأ: لا شيء يمكن إنقاذه. نعيد إطلاق ErrAbortHandler كي يقطع net/http الاتصال؛
			// العودة العادية كانت تختم الرد chunked فيرى الزائر (أو CDN) صفحة مبتورة ردًا مكتملًا.
			panic(http.ErrAbortHandler)
		}
		if rec == http.ErrAbortHandler {
			panic(rec) // الزائر انقطع قبل أي بايت: لا أحد نخدمه
		}
		h.passthroughSafe(sw, r, "")
	}()
	h.serve(sw, r)
}

func (h *Handler) serve(w *sentinel, r *http.Request) {
	// SPEC §12 وADR-010: كل هيدر Barq من الزائر يُمحى عند باب المحرك قبل أي شيء.
	// Barq-Edge وBarq-Internal هيدرات HTTP على cPanel (المصدر Apache لا PHP-FPM)، فلو بقيت
	// لزوّرها زائر ودخل قناة داخلية. X-Barq-Host وحده يبقى: Nginx يؤكّده من $server_name.
	visitorHost := r.Host
	sanitizeInbound(r.Header)

	// SPEC §12: /_barq/ لا يُقبل من الإنترنت أبدًا (حزام ثانٍ بعد locations_barq.conf).
	if strings.HasPrefix(r.URL.Path, "/_barq/") {
		http.NotFound(w, r)
		return
	}

	// مفتاح الطوارئ: تمرير كامل بلا كاش، بلا انتظار reload (docs/serve.md).
	if h.killSwitchOn() {
		h.stats.KillSwitch.Add(1)
		h.passthrough(w, r, "", visitorHost)
		return
	}

	// المفتاح يُبنى من server_name الذي يؤكّده Nginx لا من Host الخام (SPEC §12).
	cacheHost := normalizeHost(r.Header.Get(HeaderHost))
	if cacheHost == "" {
		cacheHost = normalizeHost(visitorHost)
	}
	r.Header.Del(HeaderHost)
	if h.hosts != nil && !h.hosts[cacheHost] {
		// دومين غير مفعَّل وصل هذا المستمع: لا يلمس كاشه أبدًا.
		h.stats.NotEnabled.Add(1)
		h.passthrough(w, r, "", visitorHost)
		return
	}

	rep := h.lookup(w, r, cacheHost, visitorHost)
	switch {
	case rep.served: // HIT / STALE / STALE-ERROR — بُثّ للزائر داخل lookup
		return
	case rep.status == http.StatusNoContent: // BYPASS بقاعدة أو كوكي أو طريقة
		h.passthrough(w, r, rep.header.Get("X-Barq-Cache"), visitorHost)
		return
	case rep.status == http.StatusNotFound: // MISS
		h.miss(w, r, visitorHost, rep.header.Get("X-Barq-Key"),
			rep.header.Get("X-Barq-Lock-Token"), rep.header.Get("X-Barq-Fallback") == "1")
		return
	default:
		// المحرك رد بما لا نعرفه (خطأ داخلي، مخزن معطل لم يُترجَم): المصدر مباشرةً.
		h.logger.Warn("serve: unexpected lookup status; passing through",
			"status", rep.status, "host", cacheHost, "path", r.URL.Path)
		h.passthrough(w, r, cacheBypass, visitorHost)
	}
}

// sanitizeInbound يمحو كل هيدرات Barq من طلب الزائر عدا X-Barq-Host (يؤكّده Nginx).
func sanitizeInbound(hdr http.Header) {
	for name := range hdr {
		lower := strings.ToLower(name)
		if !strings.HasPrefix(lower, "barq-") && !strings.HasPrefix(lower, "x-barq-") {
			continue
		}
		if lower == "x-barq-host" {
			continue
		}
		hdr.Del(name)
	}
}

// killSwitchOn يفحص /etc/barq/disabled مرة كل ثانية على الأكثر (اصطلاح barq.lua).
func (h *Handler) killSwitchOn() bool {
	now := time.Now().UnixMilli()
	if last := h.killChecked.Load(); now-last < 1000 {
		return h.killOn.Load()
	}
	h.killChecked.Store(now)
	on := fileExists(h.cfg.DisabledFile)
	h.killOn.Store(on)
	return on
}

// lookupRequest جسم POST /_barq/lookup (docs/api.md، بلا أي تغيير).
type lookupRequest struct {
	Host    string            `json:"host"`
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Query   string            `json:"query"`
	Headers map[string]string `json:"headers"`
}

// lookup ينادي POST /_barq/lookup في العملية. رد 200 (HIT/STALE/STALE-ERROR) يُبثّ للزائر
// مباشرةً من داخل النداء بلا تجميع، والردود الأخرى (JSON صغير) تُجمَّع ليقرّر المتصل.
func (h *Handler) lookup(w *sentinel, r *http.Request, cacheHost, visitorHost string) edgeReply {
	hdrs := make(map[string]string, len(forwardHeaders))
	for _, name := range forwardHeaders {
		if v := joinHeader(r.Header, name); v != "" {
			hdrs[name] = v
		}
	}
	hdrs["Host"] = visitorHost // Host الخام لا يدخل المفتاح؛ يُحفظ ليعيده التجديد كما وصل

	body, err := json.Marshal(lookupRequest{
		Host: cacheHost, Method: r.Method,
		Path: rawPath(r.URL), Query: r.URL.RawQuery, Headers: hdrs,
	})
	if err != nil { // لا يحدث عمليًا؛ وإن حدث فالمصدر أولى من 500
		return edgeReply{status: http.StatusInternalServerError}
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "/_barq/lookup", bytes.NewReader(body))
	if err != nil {
		return edgeReply{status: http.StatusInternalServerError}
	}
	req.Header.Set("Content-Type", "application/json")
	rl := &relay{visitor: w}
	h.edge.ServeHTTP(rl, req)
	rl.finish()
	if rl.reply.served {
		h.stats.Served.Add(1)
	}
	return rl.reply
}

// rawPath المسار كما وصل بلا فك ترميز، كي لا يتصادم %2F مع / في المفتاح (نفس barq.lua).
func rawPath(u *url.URL) string {
	if u.RawPath != "" {
		return u.RawPath
	}
	if u.Path == "" {
		return "/"
	}
	return u.Path
}

// miss: المصدر، ثم تخزين الرد بعد إتمام رد الزائر.
func (h *Handler) miss(w *sentinel, r *http.Request, visitorHost, key, token string, fallback bool) {
	cp := &capture{
		visitor: w,
		limit:   h.maxBody(),
		cache:   cacheMiss,
		// stale-if-error (SPEC §5.4): للمفتاح نسخة ضمن النافذة، فرد 5xx من المصدر لا يصل
		// الزائر — يُحجب الرد حتى تُعرف حالته، ثم يُستبدل بـ /_barq/fallback.
		hold: fallback,
	}
	// انقطاع منتصف الجسم يصل panic (ErrAbortHandler من ReverseProxy) فلا يبلغ التحرير أدناه:
	// بدون هذا يبقى القفل lockTTL وينتظره كل زائر لاحق للمفتاح. لا تخزين لرد مبتور.
	defer func() {
		if rec := recover(); rec != nil {
			if token != "" {
				go h.release(key, token, 0)
			}
			panic(rec)
		}
	}()
	h.toOrigin(cp, r, visitorHost, true, fallback)

	if cp.failed && fallback {
		if h.fallback(w, r, key, token, cp) {
			return
		}
	}
	cp.flush() // رد المصدر (أو خطؤه) إلى الزائر إن كان محجوزًا

	if token == "" {
		return // HEAD أو منتظر بلا رمز: لا تخزين ولا تحرير
	}
	// فحص مبدئي رخيص مطابق لـ barq.lua؛ القرار النهائي للمحرك في /_barq/store.
	if cp.overflow || cp.status == 0 || !preStorable(cp.status, cp.header) {
		go h.release(key, token, cp.status)
		return
	}
	// مقابل barq.lua: هذا هو محل ngx.timer.at + قفزة socket إلى /_barq/store. الرد للزائر
	// انتهى قبل إطلاق هذه المهمة، فالتخزين لا يؤخر أحدًا، والمحرك يخزّن في عمليته.
	go h.store(key, token, cp.status, cp.header, cp.buf.Bytes())
}

func preStorable(status int, hdr http.Header) bool {
	switch status {
	case http.StatusOK, http.StatusMovedPermanently, http.StatusNotFound:
	default:
		return false
	}
	return len(hdr.Values("Set-Cookie")) == 0
}

// fallback: المصدر فشل وللمفتاح نسخة ضمن stale_if_error → POST /_barq/fallback.
// يعيد true إن قُدّمت نسخة للزائر. المحرك يحرر رمز الـ MISS بنفسه عند هذا الطلب.
func (h *Handler) fallback(w *sentinel, r *http.Request, key, token string, cp *capture) bool {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "/_barq/fallback", nil)
	if err != nil {
		return false
	}
	req.Header.Set("X-Barq-Key", key)
	if token != "" {
		req.Header.Set("X-Barq-Lock-Token", token)
	}
	if ae := r.Header.Get("Accept-Encoding"); ae != "" {
		req.Header.Set("Accept-Encoding", ae)
	}
	rl := &relay{visitor: w}
	h.edge.ServeHTTP(rl, req)
	rl.finish()
	if !rl.reply.served {
		return false // لا نسخة احتياطية: خطأ المصدر يصل الزائر كما هو
	}
	h.stats.StaleError.Add(1)
	cp.discard() // الرمز حرّره المحرك في /_barq/fallback؛ لا تخزين ولا تحرير ثانٍ
	return true
}

// release يحرر رمز الـ MISS بلا تخزين كي لا ينتظر المتزاحمون مهلة القفل كاملة.
func (h *Handler) release(key, token string, status int) {
	h.postStore(key, token, status, nil, nil, true)
}

func (h *Handler) store(key, token string, status int, hdr http.Header, body []byte) {
	h.postStore(key, token, status, hdr, body, false)
}

// postStore ينادي POST /_barq/store في العملية بعقد docs/api.md نفسه (barq_store.lua مقابله).
func (h *Handler) postStore(key, token string, status int, hdr http.Header, body []byte, releaseOnly bool) {
	defer func() {
		if rec := recover(); rec != nil {
			h.stats.Panics.Add(1)
			h.logger.Error("serve: panic in store; cache entry skipped", "panic", rec, "key", key)
		}
	}()
	req, err := http.NewRequest(http.MethodPost, "/_barq/store", bytes.NewReader(body))
	if err != nil {
		return
	}
	for k, vs := range hdr {
		lk := strings.ToLower(k)
		if storeSkip[lk] || strings.HasPrefix(lk, "x-barq-") {
			continue
		}
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	// هيدرات المصدر الموجَّهة للمحرك تُمرَّر كما هي (وقد حُذفت من رد الزائر).
	for _, name := range originHints {
		for _, v := range hdr.Values(name) {
			req.Header.Add(name, v)
		}
	}
	req.Header.Set("X-Barq-Key", key)
	req.Header.Set("X-Barq-Lock-Token", token)
	req.Header.Set("X-Barq-Status", strconv.Itoa(status))
	req.ContentLength = int64(len(body))
	if releaseOnly {
		req.Header.Set("X-Barq-Release", "1")
	}

	rec := &discardWriter{header: make(http.Header)}
	h.edge.ServeHTTP(rec, req)
	switch rec.code {
	case http.StatusCreated:
		h.stats.Stored.Add(1)
	case http.StatusNoContent:
		h.stats.Released.Add(1)
	case http.StatusUnprocessableEntity:
		h.stats.Uncacheable.Add(1)
	default:
		h.stats.StoreRejected.Add(1)
		h.logger.Warn("serve: store rejected", "key", key, "status", rec.code,
			"reason", rec.header.Get("X-Barq-Reason"))
	}
}

// passthrough: المصدر مباشرةً بلا تجميع ولا تخزين.
func (h *Handler) passthrough(w *sentinel, r *http.Request, cache, visitorHost string) {
	if cache != "" {
		w.Header().Set("X-Barq-Cache", cache)
	}
	h.stats.Passthrough.Add(1)
	h.toOrigin(&capture{visitor: w, passthrough: true}, r, visitorHost, false, false)
}

// passthroughSafe نسخة للمسار بعد panic: لا تعتمد على شيء من حالة الطلب المُعالَجة.
func (h *Handler) passthroughSafe(w *sentinel, r *http.Request, cache string) {
	defer func() {
		if rec := recover(); rec != nil {
			h.logger.Error("serve: panic while failing open", "panic", rec)
		}
	}()
	h.passthrough(w, r, cache, r.Host)
}
