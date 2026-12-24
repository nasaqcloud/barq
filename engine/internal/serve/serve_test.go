// اختبارات مسار serve (ADR-010): المحرك الحقيقي وراء المعالج، ومصدر httptest حقيقي بدل mock.
// الحزمة خارجية (serve_test) لأن api يستورد serve لأجل مقاييس /metrics.
package serve_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"barq/engine/internal/api"
	"barq/engine/internal/revalidate"
	"barq/engine/internal/rules"
	"barq/engine/internal/serve"
	"barq/engine/internal/store"
)

// القواعد الافتراضية للاختبارات: نفس شكل barq.yaml المنشور مصغّرًا. ttl صغير كي تُختبر
// نوافذ stale بزمن حقيقي (ساعة المحرك خاصة بحزمة api ولا تُضبط من الخارج).
const testRules = `
engine:
  serve_listen: 127.0.0.1:0
  lock_wait_ms: 500
defaults: {ttl: 1, stale: 300, stale_if_error: 600}
store: {backend: memory, max_body_mb: 1}
rules:
  - match: { path: "^/wp-admin" }
    action: bypass
  - match: { path: "^/wp-login\\.php" }
    action: bypass
  - match: { method: [POST, PUT, DELETE, PATCH] }
    action: bypass
  - match: { header: { Authorization: "." } }
    action: bypass
  - match: { path: "\\.(css|js|png)(\\?|$)" }
    action: static
  - match: { path: "^/long" }
    ttl: 300
`

type env struct {
	t      *testing.T
	store  store.Store
	api    *api.Server
	h      *serve.Handler
	front  *httptest.Server
	origin *httptest.Server

	originHits atomic.Int64
	// آخر طلب رآه المصدر (للتأكد من الهيدرات المرسلة إليه)
	mu      sync.Mutex
	lastReq *http.Request
	respond func(w http.ResponseWriter, r *http.Request)
}

type envOpt func(*envCfg)

type envCfg struct {
	rulesYAML  string
	store      store.Store
	edge       http.Handler // يتجاوز معالج المحرك (لاختبار الـ panic)
	revalidate bool
	hosts      []string
	killFile   string
	noOrigin   bool
	secret     string
	perSite    bool
}

func withRules(y string) envOpt        { return func(c *envCfg) { c.rulesYAML = y } }
func withStore(s store.Store) envOpt   { return func(c *envCfg) { c.store = s } }
func withEdge(h http.Handler) envOpt   { return func(c *envCfg) { c.edge = h } }
func withRevalidation() envOpt         { return func(c *envCfg) { c.revalidate = true } }
func withHosts(h ...string) envOpt     { return func(c *envCfg) { c.hosts = h } }
func withKillFile(p string) envOpt     { return func(c *envCfg) { c.killFile = p } }
func withoutOrigin() envOpt            { return func(c *envCfg) { c.noOrigin = true } }
func withOriginSecret(s string) envOpt { return func(c *envCfg) { c.secret = s } }

func newEnv(t *testing.T, opts ...envOpt) *env {
	t.Helper()
	cfg := envCfg{rulesYAML: testRules}
	for _, o := range opts {
		o(&cfg)
	}
	rc, err := rules.Parse([]byte(cfg.rulesYAML))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t}
	e.store = cfg.store
	if e.store == nil {
		e.store = store.NewMemory()
	}
	e.api = api.New(rc, e.store, nil)

	e.origin = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.originHits.Add(1)
		e.mu.Lock()
		e.lastReq = r.Clone(context.Background())
		fn := e.respond
		e.mu.Unlock()
		if fn == nil {
			fn = originPage
		}
		fn(w, r)
	}))
	t.Cleanup(e.origin.Close)
	originURL := e.origin.URL
	if cfg.noOrigin {
		e.origin.Close()
	}

	edge := cfg.edge
	if edge == nil {
		edge = e.api.EdgeHandler()
	}
	kill := cfg.killFile
	if kill == "" {
		kill = filepath.Join(t.TempDir(), "disabled") // غير موجود = المفتاح مرفوع عن الطريق
	}
	e.h, err = serve.New(edge, serve.Config{
		Origin:        originURL,
		Hosts:         cfg.hosts,
		DisabledFile:  kill,
		OriginTimeout: 2 * time.Second,
		MaxBody:       e.api.MaxBodyBytes,
		OriginSecret:  cfg.secret,
		PerSiteSecret: cfg.perSite,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.revalidate {
		e.api.EnableRevalidation(e.h)
		e.api.EnableFragments(e.h)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go e.api.RunRevalidation(ctx)
	}
	e.front = httptest.NewServer(e.h)
	t.Cleanup(e.front.Close)
	return e
}

// originPage رد المصدر الافتراضي: صفحة قابلة للكاش مع وسوم وهيدر hint.
func originPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=UTF-8")
	w.Header().Set("X-Barq-Tags", "post:1,home")
	w.Header().Set("X-Origin-Saw-Host", r.Host)
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, "<html>صفحة %s</html>", r.URL.Path)
}

func (e *env) setOrigin(fn func(w http.ResponseWriter, r *http.Request)) {
	e.mu.Lock()
	e.respond = fn
	e.mu.Unlock()
}

func (e *env) originRequest() *http.Request {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastReq
}

// get طلب زائر عبر مستمع serve. host هو Host الزائر، وX-Barq-Host يضبطه nginx (نحاكيه).
func (e *env) do(method, path string, headers map[string]string) (*http.Response, string) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.front.URL+path, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Host = "alpha.test"
	req.Header.Set(serve.HeaderHost, "alpha.test")
	for k, v := range headers {
		if strings.EqualFold(k, "Host") {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	// لا فك ضغط تلقائي: نريد ما أرسله Barq بالضبط
	tr := &http.Transport{DisableCompression: true}
	defer tr.CloseIdleConnections()
	// لا متابعة تحويلات: نريد رد Barq نفسه لا نهاية سلسلة التحويل
	cl := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	res, err := cl.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	return res, string(body)
}

func (e *env) get(path string, headers map[string]string) (*http.Response, string) {
	return e.do(http.MethodGet, path, headers)
}

// waitStore ينتظر اكتمال نداء /_barq/store الذي يجري بعد إتمام رد الزائر.
func (e *env) waitStore(want func(serve.Counters) bool) serve.Counters {
	e.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		c := e.h.Snapshot()
		if want(c) {
			return c
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("انتهت مهلة انتظار /_barq/store: %+v", c)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (e *env) waitStored(n uint64) { e.waitStore(func(c serve.Counters) bool { return c.Stored >= n }) }

func (e *env) pages() int64 {
	u, err := e.store.Usage(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return u.Pages
}

// ─────────────────────────────────────────────────────────────────────────────

// MISS ثم HIT: الطلب الثاني لا يلمس المصدر، والجسم مطابق بايت-ببايت.
func TestMissThenHit(t *testing.T) {
	e := newEnv(t)
	res, body := e.get("/news/1", nil)
	if res.StatusCode != 200 || res.Header.Get("X-Barq-Cache") != "MISS" {
		t.Fatalf("الطلب الأول: %d cache=%q", res.StatusCode, res.Header.Get("X-Barq-Cache"))
	}
	if e.originHits.Load() != 1 {
		t.Fatalf("الطلب الأول لم يصل المصدر مرة واحدة: %d", e.originHits.Load())
	}
	// هيدرات المصدر الموجَّهة للمحرك لا تصل الزائر (SPEC §6.3)
	if res.Header.Get("X-Barq-Tags") != "" {
		t.Fatal("X-Barq-Tags وصل الزائر")
	}
	// المصدر يرى Host الزائر وإشارة Barq-Edge وX-Forwarded-*
	or := e.originRequest()
	if or.Host != "alpha.test" {
		t.Fatalf("المصدر رأى Host=%q", or.Host)
	}
	if or.Header.Get("Barq-Edge") != "1" {
		t.Fatalf("Barq-Edge نحو المصدر = %q", or.Header.Get("Barq-Edge"))
	}
	if or.Header.Get("X-Forwarded-Host") != "alpha.test" || or.Header.Get("X-Forwarded-For") == "" {
		t.Fatalf("X-Forwarded-* = %q / %q", or.Header.Get("X-Forwarded-Host"), or.Header.Get("X-Forwarded-For"))
	}
	if or.Header.Get("X-Barq-Host") != "" {
		t.Fatal("X-Barq-Host عبر إلى المصدر")
	}

	e.waitStored(1)
	res2, body2 := e.get("/news/1", nil)
	if res2.StatusCode != 200 || res2.Header.Get("X-Barq-Cache") != "HIT" {
		t.Fatalf("الطلب الثاني: %d cache=%q", res2.StatusCode, res2.Header.Get("X-Barq-Cache"))
	}
	if e.originHits.Load() != 1 {
		t.Fatalf("HIT وصل المصدر: %d", e.originHits.Load())
	}
	if body2 != body {
		t.Fatalf("جسم HIT ≠ جسم MISS: %q vs %q", body2, body)
	}
	if res2.Header.Get("X-Barq-Age") == "" {
		t.Fatal("HIT بلا X-Barq-Age")
	}
	if res2.Header.Get("Content-Type") != "text/html; charset=UTF-8" {
		t.Fatalf("Content-Type = %q", res2.Header.Get("Content-Type"))
	}
	// الهيدرات الداخلية لا تصل الزائر أبدًا
	for _, name := range []string{"X-Barq-Key", "X-Barq-Lock-Token", "X-Barq-Status", "X-Barq-Reason", "X-Barq-Fallback"} {
		if res2.Header.Get(name) != "" {
			t.Fatalf("هيدر داخلي وصل الزائر: %s", name)
		}
	}
	if res2.Header.Get("Content-Length") != fmt.Sprint(len(body2)) {
		t.Fatalf("Content-Length = %q لجسم %d بايت", res2.Header.Get("Content-Length"), len(body2))
	}
}

// HEAD يُخدم من نسخة GET بلا جسم، ولا يقود توليدًا ولا يخزّن.
func TestHeadFromGetCache(t *testing.T) {
	e := newEnv(t)
	e.get("/news/2", nil)
	e.waitStored(1)

	res, body := e.do(http.MethodHead, "/news/2", nil)
	if res.StatusCode != 200 || res.Header.Get("X-Barq-Cache") != "HIT" || body != "" {
		t.Fatalf("HEAD: %d cache=%q body=%q", res.StatusCode, res.Header.Get("X-Barq-Cache"), body)
	}
	if e.originHits.Load() != 1 {
		t.Fatalf("HEAD وصل المصدر: %d", e.originHits.Load())
	}
	// HEAD لصفحة غير مخزنة: MISS إلى المصدر بلا رمز ⇒ بلا تخزين
	res, _ = e.do(http.MethodHead, "/news/absent", nil)
	if res.StatusCode != 200 || res.Header.Get("X-Barq-Cache") != "MISS" {
		t.Fatalf("HEAD غير مخزن: %d cache=%q", res.StatusCode, res.Header.Get("X-Barq-Cache"))
	}
	if p := e.pages(); p != 1 {
		t.Fatalf("HEAD خزّن صفحة: pages=%d", p)
	}
}

// 304 عبر If-None-Match على نسخة الكاش، مع ETag وبلا جسم وبلا Content-Length.
func TestNotModified(t *testing.T) {
	e := newEnv(t)
	res, body := e.get("/news/3", nil)
	_ = body
	e.waitStored(1)
	res, _ = e.get("/news/3", nil)
	etag := res.Header.Get("ETag")
	if etag == "" {
		t.Fatal("HIT بلا ETag")
	}
	res, body = e.get("/news/3", map[string]string{"If-None-Match": etag})
	if res.StatusCode != http.StatusNotModified {
		t.Fatalf("If-None-Match: %d (توقعنا 304)", res.StatusCode)
	}
	if body != "" {
		t.Fatalf("304 بجسم %q", body)
	}
	if res.Header.Get("ETag") != etag {
		t.Fatalf("304 بلا ETag أصلي: %q", res.Header.Get("ETag"))
	}
	if res.Header.Get("Content-Length") != "" {
		t.Fatalf("304 بـ Content-Length = %q", res.Header.Get("Content-Length"))
	}
	if res.Header.Get("X-Barq-Cache") != "HIT" {
		t.Fatalf("304 cache=%q", res.Header.Get("X-Barq-Cache"))
	}
	// ETag لا يطابق ⇒ الصفحة كاملة
	res, body = e.get("/news/3", map[string]string{"If-None-Match": `"nope"`})
	if res.StatusCode != 200 || body == "" {
		t.Fatalf("ETag مختلف: %d body=%q", res.StatusCode, body)
	}
}

// الترميزات: المصدر يُسأل خامًا، والمحرك يضغط مسبقًا ويقدّم حسب Accept-Encoding مع Vary.
func TestEncodingsAndVary(t *testing.T) {
	big := strings.Repeat("محتوى قابل للضغط. ", 400)
	e := newEnv(t)
	e.setOrigin(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.Header.Get("Accept-Encoding") != "" {
			t.Errorf("المصدر استلم Accept-Encoding=%q على مسار التخزين", r.Header.Get("Accept-Encoding"))
		}
		_, _ = io.WriteString(w, big)
	})
	e.get("/long/page", map[string]string{"Accept-Encoding": "gzip"})
	e.waitStored(1)

	res, body := e.get("/long/page", map[string]string{"Accept-Encoding": "gzip"})
	if res.Header.Get("X-Barq-Cache") != "HIT" || res.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("HIT مضغوط: cache=%q enc=%q", res.Header.Get("X-Barq-Cache"), res.Header.Get("Content-Encoding"))
	}
	if !strings.Contains(strings.ToLower(res.Header.Get("Vary")), "accept-encoding") {
		t.Fatalf("Vary = %q", res.Header.Get("Vary"))
	}
	if !strings.HasPrefix(res.Header.Get("ETag"), "W/") {
		t.Fatalf("النسخة المضغوطة يجب أن تحمل ETag ضعيفًا: %q", res.Header.Get("ETag"))
	}
	zr, err := gzip.NewReader(strings.NewReader(body))
	if err != nil {
		t.Fatalf("الجسم ليس gzip صالحًا: %v", err)
	}
	plain, _ := io.ReadAll(zr)
	if string(plain) != big {
		t.Fatal("فك ضغط HIT ≠ جسم المصدر")
	}
	if got := res.Header.Get("Content-Length"); got != fmt.Sprint(len(body)) {
		t.Fatalf("Content-Length=%q لجسم مضغوط %d", got, len(body))
	}

	// عميل بلا ضغط يأخذ الخام من نفس المدخل (بلا تفتيت للمفتاح، ADR-003)
	res, body = e.get("/long/page", nil)
	if res.Header.Get("Content-Encoding") != "" || body != big {
		t.Fatalf("العميل الخام: enc=%q len=%d", res.Header.Get("Content-Encoding"), len(body))
	}
	if e.originHits.Load() != 1 {
		t.Fatalf("المصدر طُلب %d مرة لمدخل واحد", e.originHits.Load())
	}
}

// مصفوفة التجاوز: كلها تمر بطبقة القواعد في المحرك، لا بقائمة ثانية في serve.
func TestBypassMatrix(t *testing.T) {
	cases := []struct {
		name, method, path string
		headers            map[string]string
	}{
		{"POST", http.MethodPost, "/news/1", nil},
		{"Range", http.MethodGet, "/news/1", map[string]string{"Range": "bytes=0-10"}},
		{"كوكي دخول ووردبريس", http.MethodGet, "/news/1", map[string]string{"Cookie": "a=1; wordpress_logged_in_x=admin"}},
		{"مسار الإدارة", http.MethodGet, "/wp-admin/options.php", nil},
		{"wp-login.php", http.MethodGet, "/wp-login.php", nil},
		{"Authorization بقاعدة", http.MethodGet, "/news/1", map[string]string{"Authorization": "Bearer x"}},
		{"ملف ثابت (قاعدة static)", http.MethodGet, "/assets/app.css", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			for i := 0; i < 2; i++ {
				res, _ := e.do(tc.method, tc.path, tc.headers)
				if res.StatusCode != 200 {
					t.Fatalf("الطلب %d: %d", i, res.StatusCode)
				}
				if c := res.Header.Get("X-Barq-Cache"); c == "HIT" || c == "STALE" {
					t.Fatalf("طلب متجاوَز خُدم من الكاش: %q", c)
				}
			}
			if e.originHits.Load() != 2 {
				t.Fatalf("المصدر طُلب %d مرة (توقعنا 2: لا كاش)", e.originHits.Load())
			}
			if p := e.pages(); p != 0 {
				t.Fatalf("طلب متجاوَز خُزّن: pages=%d", p)
			}
		})
	}
}

// ردود لا تُخزَّن أبدًا: Set-Cookie وprivate وno-store وVary: Cookie و5xx.
func TestUncacheableOriginResponses(t *testing.T) {
	cases := []struct {
		name   string
		status int
		hdr    map[string]string
	}{
		{"Set-Cookie", 200, map[string]string{"Set-Cookie": "sid=1"}},
		{"Cache-Control: private", 200, map[string]string{"Cache-Control": "private, max-age=0"}},
		{"Cache-Control: no-store", 200, map[string]string{"Cache-Control": "no-store"}},
		{"Vary: Cookie", 200, map[string]string{"Vary": "Cookie"}},
		{"X-Barq-Bypass من المصدر", 200, map[string]string{"X-Barq-Bypass": "1"}},
		{"500", 500, nil},
		{"403", 403, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.setOrigin(func(w http.ResponseWriter, r *http.Request) {
				for k, v := range tc.hdr {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, "body")
			})
			res, body := e.get("/news/9", nil)
			if res.StatusCode != tc.status || body != "body" {
				t.Fatalf("رد المصدر لم يمر كما هو: %d %q", res.StatusCode, body)
			}
			// الرمز يُحرَّر أو يُرفض التخزين — الأمر سواء للزائر، والمهم ألا تُخزَّن الصفحة
			e.waitStore(func(c serve.Counters) bool { return c.Released+c.Uncacheable >= 1 })
			if p := e.pages(); p != 0 {
				t.Fatalf("رد غير قابل للكاش خُزّن: pages=%d", p)
			}
			if res.Header.Get("X-Barq-Bypass") != "" {
				t.Fatal("hint المصدر X-Barq-Bypass وصل الزائر")
			}
		})
	}
}

// stale-while-revalidate: النسخة القديمة تُقدَّم فورًا وتُجدَّد في الخلفية من المصدر مباشرةً
// (على cPanel لا قناة edge: Handler نفسه هو api.Fetcher).
func TestStaleWhileRevalidate(t *testing.T) {
	e := newEnv(t, withRevalidation())
	var gen atomic.Int64
	e.setOrigin(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "نسخة %d", gen.Add(1))
	})
	res, body := e.get("/news/swr", nil)
	if body != "نسخة 1" {
		t.Fatalf("MISS = %q", body)
	}
	e.waitStored(1)

	time.Sleep(1100 * time.Millisecond) // ttl = 1s
	res, body = e.get("/news/swr", nil)
	if res.Header.Get("X-Barq-Cache") != "STALE" || body != "نسخة 1" {
		t.Fatalf("توقعنا STALE بالنسخة القديمة، وجدنا cache=%q body=%q", res.Header.Get("X-Barq-Cache"), body)
	}
	// التجديد الخلفي طلب المصدر وخزّن النسخة الجديدة
	e.waitStored(2)
	res, body = e.get("/news/swr", nil)
	if res.Header.Get("X-Barq-Cache") != "HIT" || body != "نسخة 2" {
		t.Fatalf("بعد التجديد: cache=%q body=%q", res.Header.Get("X-Barq-Cache"), body)
	}
}

// السكيم يُحفظ للتجديد الخلفي: Nginx ينهي TLS ويقول للمصدر X-Forwarded-Proto: https. بدونه في طلب
// التجديد يرى WordPress الطلب http فيولّد روابط http:// في الصفحة المجدَّدة (محتوى مختلط على موقع
// HTTPS)، وهذا ما ظهر في أول تجربة حية.
func TestRevalidationKeepsForwardedProto(t *testing.T) {
	e := newEnv(t, withRevalidation())
	var gen atomic.Int64
	protos := make(chan string, 4)
	e.setOrigin(func(w http.ResponseWriter, r *http.Request) {
		protos <- r.Header.Get("X-Forwarded-Proto")
		fmt.Fprintf(w, "نسخة %d", gen.Add(1))
	})
	hdr := map[string]string{"X-Forwarded-Proto": "https"}
	e.get("/news/proto", hdr)
	e.waitStored(1)
	if p := <-protos; p != "https" {
		t.Fatalf("MISS: X-Forwarded-Proto = %q", p)
	}
	time.Sleep(1100 * time.Millisecond) // ttl = 1s
	if res, _ := e.get("/news/proto", hdr); res.Header.Get("X-Barq-Cache") != "STALE" {
		t.Fatalf("توقعنا STALE، وجدنا %q", res.Header.Get("X-Barq-Cache"))
	}
	e.waitStored(2)
	if p := <-protos; p != "https" {
		t.Fatalf("التجديد الخلفي أرسل X-Forwarded-Proto = %q، والمطلوب https", p)
	}
}

// المصدر صار يرفض كاش صفحة كانت مخزَّنة (إضافة فُعِّلت تستثني /feed/ بـ X-Barq-Bypass، أو كوكي):
// التجديد الخلفي يجب أن يحذف النسخة القديمة لا أن يبقيها STALE للأبد. هذا ما ظهر في التجربة الحية:
// /feed/ بقيت 20 ساعة بنسخة قديمة. أما 5xx فخطأ مؤقت يُبقي النسخة (stale-if-error).
func TestRevalidationDropsEntryOriginNoLongerCaches(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(w http.ResponseWriter)
	}{
		{"bypass", func(w http.ResponseWriter) { w.Header().Set("X-Barq-Bypass", "1") }},
		{"cookie", func(w http.ResponseWriter) { w.Header().Set("Set-Cookie", "s=1") }},
		{"no-store", func(w http.ResponseWriter) { w.Header().Set("Cache-Control", "no-store") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, withRevalidation())
			var gen atomic.Int64
			e.setOrigin(func(w http.ResponseWriter, r *http.Request) {
				n := gen.Add(1)
				if n > 1 {
					tc.set(w)
				}
				fmt.Fprintf(w, "نسخة %d", n)
			})
			e.get("/feed/", nil)
			e.waitStored(1)
			time.Sleep(1100 * time.Millisecond) // ttl = 1s
			if res, _ := e.get("/feed/", nil); res.Header.Get("X-Barq-Cache") != "STALE" {
				t.Fatalf("توقعنا STALE، وجدنا %q", res.Header.Get("X-Barq-Cache"))
			}
			deadline := time.Now().Add(3 * time.Second)
			for {
				res, body := e.get("/feed/", nil)
				c := res.Header.Get("X-Barq-Cache")
				if c != "STALE" && c != "HIT" {
					if body == "نسخة 1" {
						t.Fatalf("النسخة القديمة ما زالت تُخدم (cache=%q)", c)
					}
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("النسخة القديمة بقيت تُخدم %q بعد رفض المصدر كاشها", c)
				}
				time.Sleep(100 * time.Millisecond)
			}
		})
	}
}

// stale-if-error: المصدر يرد 5xx بعد انتهاء النسخة ⇒ الزائر يرى النسخة القديمة لا الخطأ.
func TestStaleIfError(t *testing.T) {
	e := newEnv(t) // بلا تجديد: الصفحة المنتهية MISS مع X-Barq-Fallback
	e.setOrigin(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "النسخة الطازجة") })
	e.get("/news/sie", nil)
	e.waitStored(1)

	time.Sleep(1100 * time.Millisecond)
	e.setOrigin(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "انفجر المصدر")
	})
	res, body := e.get("/news/sie", nil)
	if res.StatusCode != 200 {
		t.Fatalf("المصدر 500 وصل الزائر: %d", res.StatusCode)
	}
	if res.Header.Get("X-Barq-Cache") != "STALE-ERROR" || body != "النسخة الطازجة" {
		t.Fatalf("cache=%q body=%q", res.Header.Get("X-Barq-Cache"), body)
	}
	if strings.Contains(body, "انفجر") {
		t.Fatal("جسم خطأ المصدر تسرّب للزائر")
	}
}

// المصدر ساقط ولا نسخة: 502 صادق من المصدر (لا 5xx من Barq نفسه)، والمستمع يبقى حيًا.
func TestOriginDown(t *testing.T) {
	e := newEnv(t, withoutOrigin())
	res, _ := e.get("/news/down", nil)
	if res.StatusCode != http.StatusBadGateway {
		t.Fatalf("المصدر ساقط: %d (توقعنا 502)", res.StatusCode)
	}
	if e.h.Snapshot().OriginError == 0 {
		t.Fatal("barq_serve_origin_errors_total لم يزد")
	}
	// المستمع ما زال يعمل
	if res, _ = e.get("/news/down2", nil); res.StatusCode != http.StatusBadGateway {
		t.Fatalf("الطلب التالي: %d", res.StatusCode)
	}
}

// المصدر ساقط ولنا نسخة ضمن stale_if_error ⇒ STALE-ERROR لا 502.
func TestOriginDownServesStaleError(t *testing.T) {
	e := newEnv(t)
	e.get("/news/keep", nil)
	e.waitStored(1)
	time.Sleep(1100 * time.Millisecond)
	e.origin.Close() // المصدر يسقط الآن
	res, body := e.get("/news/keep", nil)
	if res.StatusCode != 200 || res.Header.Get("X-Barq-Cache") != "STALE-ERROR" {
		t.Fatalf("%d cache=%q body=%q", res.StatusCode, res.Header.Get("X-Barq-Cache"), body)
	}
}

// مفتاح الطوارئ: تمرير كامل بلا كاش، ويسري بلا إعادة تشغيل.
func TestKillSwitch(t *testing.T) {
	kill := filepath.Join(t.TempDir(), "disabled")
	e := newEnv(t, withKillFile(kill))
	e.get("/long/kill", nil) // ttl 300s: الانتظار الحقيقي هنا للمفتاح لا لانتهاء الصفحة
	e.waitStored(1)
	if res, _ := e.get("/long/kill", nil); res.Header.Get("X-Barq-Cache") != "HIT" {
		t.Fatal("لم تُخزَّن الصفحة قبل رفع المفتاح")
	}

	if err := os.WriteFile(kill, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond) // الفحص مرة كل ثانية لكل عملية
	before := e.originHits.Load()
	res, body := e.get("/long/kill", nil)
	if res.StatusCode != 200 || body == "" {
		t.Fatalf("مع المفتاح: %d %q", res.StatusCode, body)
	}
	if c := res.Header.Get("X-Barq-Cache"); c != "" {
		t.Fatalf("مع المفتاح يجب ألا يكون هناك قرار كاش، وجدنا %q", c)
	}
	if e.originHits.Load() != before+1 {
		t.Fatal("مع المفتاح: الطلب لم يذهب للمصدر")
	}
	if e.h.Snapshot().KillSwitch == 0 {
		t.Fatal("عدّاد مفتاح الطوارئ لم يزد")
	}

	if err := os.Remove(kill); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	if res, _ = e.get("/long/kill", nil); res.Header.Get("X-Barq-Cache") != "HIT" {
		t.Fatalf("بعد إنزال المفتاح: cache=%q", res.Header.Get("X-Barq-Cache"))
	}
}

// تزوير الهيدرات من الزائر: لا تسميم ولا دخول للقنوات الداخلية (SPEC §12، ADR-010).
func TestVisitorHeaderForgery(t *testing.T) {
	e := newEnv(t)
	e.get("/news/forge", nil)
	e.waitStored(1)

	forged := map[string]string{
		"Barq-Edge":         "9",
		"Barq-Internal":     "1",
		"X-Barq-Tags":       "site",
		"X-Barq-Key":        strings.Repeat("a", 64),
		"X-Barq-Lock-Token": strings.Repeat("b", 32),
		"X-Barq-Status":     "500",
		"X-Barq-Bypass":     "1",
		"X-Barq-TTL":        "999999",
		"X-Barq-Release":    "1",
	}
	res, _ := e.get("/news/forge", forged)
	if res.Header.Get("X-Barq-Cache") != "HIT" {
		t.Fatalf("هيدرات مزوَّرة غيّرت القرار: cache=%q", res.Header.Get("X-Barq-Cache"))
	}
	// الطلب التالي للمصدر (مسار متجاوَز) يثبت ما يراه المصدر
	res, _ = e.do(http.MethodPost, "/news/forge", forged)
	if res.StatusCode != 200 {
		t.Fatalf("POST متجاوَز: %d", res.StatusCode)
	}
	or := e.originRequest()
	if or.Header.Get("Barq-Edge") != "1" {
		t.Fatalf("Barq-Edge المزوَّر عبر: %q", or.Header.Get("Barq-Edge"))
	}
	if or.Header.Get("Barq-Internal") != "" {
		t.Fatal("Barq-Internal من الزائر عبر إلى المصدر — قناة الأجزاء الداخلية قابلة للانتحال")
	}
	for name := range or.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-barq-") {
			t.Fatalf("هيدر زائر مزوَّر عبر إلى المصدر: %s", name)
		}
	}
	// /_barq/ لا يُقبل من الإنترنت
	for _, p := range []string{"/_barq/lookup", "/_barq/store", "/_barq/fallback", "/_barq/frag/counter"} {
		for _, m := range []string{http.MethodGet, http.MethodPost} {
			res, _ := e.do(m, p, nil)
			if res.StatusCode != http.StatusNotFound {
				t.Fatalf("%s %s = %d (توقعنا 404)", m, p, res.StatusCode)
			}
		}
	}
}

// engine.serve_hosts حزام ثانٍ: دومين غير مفعَّل لا يلمس الكاش مهما قال X-Barq-Host.
func TestServeHostsAllowList(t *testing.T) {
	e := newEnv(t, withHosts("alpha.test"))
	e.get("/news/h", nil)
	e.waitStored(1)
	if res, _ := e.get("/news/h", nil); res.Header.Get("X-Barq-Cache") != "HIT" {
		t.Fatal("الدومين المفعَّل لا يُخدم من الكاش")
	}
	res, _ := e.get("/news/h", map[string]string{serve.HeaderHost: "evil.test"})
	if c := res.Header.Get("X-Barq-Cache"); c != "" {
		t.Fatalf("دومين خارج القائمة أخذ قرار كاش: %q", c)
	}
	if e.h.Snapshot().NotEnabled == 0 {
		t.Fatal("عدّاد الدومين غير المفعَّل لم يزد")
	}
}

// المخزن معطل: fail-open كامل — الزائر يُخدم من المصدر ولا يرى 5xx من Barq (SPEC §13).
func TestStoreDownFailsOpen(t *testing.T) {
	e := newEnv(t, withStore(&brokenStore{Store: store.NewMemory()}))
	for i := 0; i < 2; i++ {
		res, body := e.get("/news/broken", nil)
		if res.StatusCode != 200 || body == "" {
			t.Fatalf("مخزن معطل: %d %q", res.StatusCode, body)
		}
		if res.Header.Get("X-Barq-Cache") != "BYPASS" {
			t.Fatalf("توقعنا BYPASS عند تعطل المخزن، وجدنا %q", res.Header.Get("X-Barq-Cache"))
		}
	}
	if e.originHits.Load() != 2 {
		t.Fatalf("المصدر طُلب %d مرة", e.originHits.Load())
	}
}

// panic في معالج المحرك: الزائر يُخدم من المصدر، والمستمع لا يسقط.
func TestPanicFailsOpen(t *testing.T) {
	panicking := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("انفجار مُتعمَّد في معالج العقد")
	})
	e := newEnv(t, withEdge(panicking))
	for i := 0; i < 3; i++ {
		res, body := e.get("/news/panic", nil)
		if res.StatusCode != 200 || body == "" {
			t.Fatalf("الطلب %d بعد panic: %d %q", i, res.StatusCode, body)
		}
	}
	if e.originHits.Load() != 3 {
		t.Fatalf("المصدر طُلب %d مرة", e.originHits.Load())
	}
	if e.h.Snapshot().Panics != 3 {
		t.Fatalf("عدّاد الـ panic = %d", e.h.Snapshot().Panics)
	}
}

// التخزين لا يبدأ قبل إتمام رد الزائر (محل ngx.timer.at في barq.lua).
func TestStoredOnlyAfterVisitorResponseCompleted(t *testing.T) {
	e := newEnv(t)
	e.setOrigin(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		for i := 0; i < 8; i++ { // عدة دفعات كي تُفحص الحالة أثناء البثّ
			_, _ = io.WriteString(w, strings.Repeat("x", 512))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
	})
	req := httptest.NewRequest(http.MethodGet, "http://alpha.test/news/order", nil)
	req.Header.Set(serve.HeaderHost, "alpha.test")
	w := &watchingWriter{rec: httptest.NewRecorder(), check: func(stage string) {
		if p := e.pages(); p != 0 {
			t.Errorf("%s: الصفحة خُزّنت قبل إتمام رد الزائر (pages=%d)", stage, p)
		}
		if c := e.h.Snapshot(); c.Stored != 0 {
			t.Errorf("%s: /_barq/store نُودي قبل إتمام الرد (%d)", stage, c.Stored)
		}
	}}
	e.h.ServeHTTP(w, req)
	if w.rec.Code != 200 || w.rec.Body.Len() != 8*512 {
		t.Fatalf("رد الزائر: %d بـ %d بايت", w.rec.Code, w.rec.Body.Len())
	}
	e.waitStored(1)
	if p := e.pages(); p != 1 {
		t.Fatalf("لم تُخزَّن الصفحة بعد إتمام الرد: pages=%d", p)
	}
}

// جسم أكبر من max_body_mb: يُخدم للزائر كاملًا ولا يُخزَّن، والرمز يُحرَّر.
func TestOversizedBodyServedButNotStored(t *testing.T) {
	e := newEnv(t)
	body := strings.Repeat("y", (1<<20)+4096) // max_body_mb: 1
	e.setOrigin(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) })
	res, got := e.get("/news/big", nil)
	if res.StatusCode != 200 || got != body {
		t.Fatalf("الجسم الكبير لم يمر كاملًا: %d بـ %d بايت", res.StatusCode, len(got))
	}
	e.waitStore(func(c serve.Counters) bool { return c.Released >= 1 })
	if p := e.pages(); p != 0 {
		t.Fatalf("جسم فوق الحد خُزّن: pages=%d", p)
	}
}

// singleflight عبر مسار serve: طلبات متزامنة على مفتاح واحد ⇒ طلب واحد للمصدر.
func TestSingleflightThroughServe(t *testing.T) {
	e := newEnv(t)
	release := make(chan struct{})
	e.setOrigin(func(w http.ResponseWriter, r *http.Request) {
		<-release
		_, _ = io.WriteString(w, "الصفحة المشتركة")
	})
	const n = 12
	var wg sync.WaitGroup
	bodies := make([]string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, bodies[i] = e.get("/news/herd", nil)
		}(i)
	}
	time.Sleep(150 * time.Millisecond)
	close(release)
	wg.Wait()
	if hits := e.originHits.Load(); hits != 1 {
		t.Fatalf("المصدر طُلب %d مرة لـ %d زائر متزامن", hits, n)
	}
	for i, b := range bodies {
		if b != "الصفحة المشتركة" {
			t.Fatalf("الزائر %d رأى %q", i, b)
		}
	}
}

// التمرير يحفظ رد المصدر كما هو (حالة وهيدرات وجسم) — مسار BYPASS.
func TestPassthroughPreservesOriginResponse(t *testing.T) {
	e := newEnv(t)
	e.setOrigin(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/hello")
		w.Header().Set("Set-Cookie", "sid=abc; Path=/")
		w.Header().Set("X-Barq-Tags", "لا-يجب-أن-يظهر")
		w.WriteHeader(http.StatusFound)
		_, _ = io.WriteString(w, "تحويل")
	})
	res, body := e.do(http.MethodPost, "/wp-admin/admin-ajax.php", nil)
	if res.StatusCode != http.StatusFound || body != "تحويل" {
		t.Fatalf("%d %q", res.StatusCode, body)
	}
	if res.Header.Get("Location") != "/hello" || res.Header.Get("Set-Cookie") == "" {
		t.Fatalf("هيدرات المصدر لم تمر: %v", res.Header)
	}
	if res.Header.Get("X-Barq-Tags") != "" {
		t.Fatal("hint المصدر وصل الزائر على مسار التمرير")
	}
	if res.Header.Get("X-Barq-Cache") != "BYPASS" {
		t.Fatalf("cache=%q", res.Header.Get("X-Barq-Cache"))
	}
}

// جسم الطلب يعبر إلى المصدر كما هو (POST متجاوَز).
func TestRequestBodyReachesOrigin(t *testing.T) {
	e := newEnv(t)
	got := make(chan string, 1)
	e.setOrigin(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- string(b)
		_, _ = io.WriteString(w, "تم")
	})
	req, _ := http.NewRequest(http.MethodPost, e.front.URL+"/wp-comments-post.php", strings.NewReader("comment=مرحبا"))
	req.Host = "alpha.test"
	req.Header.Set(serve.HeaderHost, "alpha.test")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	select {
	case b := <-got:
		if b != "comment=مرحبا" {
			t.Fatalf("المصدر استلم %q", b)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("المصدر لم يستلم الجسم")
	}
}

// X-Forwarded-* القادمة من Nginx لا تُستبدل: هو وحده يعرف السكيم الحقيقي (TLS ينتهي عنده).
func TestForwardedHeadersFromNginxPreserved(t *testing.T) {
	e := newEnv(t)
	e.do(http.MethodPost, "/wp-admin/x.php", map[string]string{
		"X-Forwarded-For":   "203.0.113.9",
		"X-Forwarded-Proto": "https",
		"X-Forwarded-Host":  "alpha.test",
	})
	or := e.originRequest()
	if or.Header.Get("X-Forwarded-Proto") != "https" {
		t.Fatalf("X-Forwarded-Proto = %q (كان يجب أن يبقى https)", or.Header.Get("X-Forwarded-Proto"))
	}
	if xff := or.Header.Get("X-Forwarded-For"); !strings.HasPrefix(xff, "203.0.113.9,") {
		t.Fatalf("X-Forwarded-For = %q (يجب أن يُلحق لا أن يُستبدل)", xff)
	}
}

// %2F في المسار لا يُفك قبل بناء المفتاح (لا تصادم مع /).
func TestEncodedPathKeptRaw(t *testing.T) {
	e := newEnv(t)
	res, _ := e.get("/news/a%2Fb", nil)
	if res.StatusCode != 200 {
		t.Fatalf("%d", res.StatusCode)
	}
	e.waitStored(1)
	if res, _ = e.get("/news/a%2Fb", nil); res.Header.Get("X-Barq-Cache") != "HIT" {
		t.Fatalf("cache=%q", res.Header.Get("X-Barq-Cache"))
	}
	// مسار مختلف فعلًا ⇒ مفتاح آخر
	res, _ = e.get("/news/a/b", nil)
	if res.Header.Get("X-Barq-Cache") != "MISS" {
		t.Fatalf("/news/a/b شارك مفتاح /news/a%%2Fb: cache=%q", res.Header.Get("X-Barq-Cache"))
	}
}

// إعداد غير صالح يُرفض عند البناء لا عند أول طلب.
func TestBadOriginRejected(t *testing.T) {
	for _, bad := range []string{"::::", "not a url at all\n"} {
		if _, err := serve.New(http.NotFoundHandler(), serve.Config{Origin: bad}, nil); err == nil {
			t.Fatalf("Origin=%q قُبل", bad)
		}
	}
	if _, err := rules.Parse([]byte("engine: {serve_listen: '127.0.0.1:7080', serve_origin: 'nonsense'}\n")); err == nil {
		t.Fatal("serve_origin غير مطلق قُبل في barq.yaml")
	}
}

// ─── أدوات ──────────────────────────────────────────────────────────────────

// brokenStore مخزن يفشل في كل ما يحتاجه القرار: يجب أن يعمل الموقع بلا كاش.
type brokenStore struct{ store.Store }

var errBroken = errors.New("store: معطل في الاختبار")

func (b *brokenStore) Get(context.Context, string) (*store.Entry, error)   { return nil, errBroken }
func (b *brokenStore) Put(context.Context, *store.Entry) error             { return errBroken }
func (b *brokenStore) Seq(context.Context) (uint64, error)                 { return 0, errBroken }
func (b *brokenStore) Ping(context.Context) error                          { return errBroken }
func (b *brokenStore) Usage(context.Context) (store.Usage, error)          { return store.Usage{}, nil }
func (b *brokenStore) TagGens(context.Context, []string) ([]uint64, error) { return nil, errBroken }

// watchingWriter ينفّذ فحصًا عند كل كتابة للزائر: يكشف أي تخزين يسبق إتمام الرد.
type watchingWriter struct {
	rec   *httptest.ResponseRecorder
	check func(stage string)
}

func (w *watchingWriter) Header() http.Header { return w.rec.Header() }
func (w *watchingWriter) WriteHeader(code int) {
	w.check("عند الهيدرات")
	w.rec.WriteHeader(code)
}
func (w *watchingWriter) Write(b []byte) (int, error) {
	w.check("أثناء بثّ الجسم")
	return w.rec.Write(b)
}
func (w *watchingWriter) Flush() { w.rec.Flush() }

// Range يمر إلى المصدر كما هو (المحرك يتجاوز Range عند القرار، docs/api.md) ويعود 206 سليمًا.
func TestRangePassthrough(t *testing.T) {
	e := newEnv(t)
	full := []byte("0123456789abcdefghij")
	e.setOrigin(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "f.txt", time.Unix(0, 0), bytes.NewReader(full))
	})
	res, body := e.get("/file.txt", map[string]string{"Range": "bytes=5-9"})
	if res.StatusCode != http.StatusPartialContent {
		t.Fatalf("Range = %d (توقعنا 206)", res.StatusCode)
	}
	if body != "56789" {
		t.Fatalf("الجزء = %q", body)
	}
	if res.Header.Get("Content-Range") != "bytes 5-9/20" {
		t.Fatalf("Content-Range = %q", res.Header.Get("Content-Range"))
	}
	if p := e.pages(); p != 0 {
		t.Fatalf("طلب Range خُزّن: pages=%d", p)
	}
}

// رفع كبير: الجسم يعبر كاملًا إلى المصدر بلا تجميع في الذاكرة ولا مهلة تقطعه.
func TestLargeUploadPassthrough(t *testing.T) {
	e := newEnv(t)
	const size = 6 << 20 // أكبر من max_body_mb كي نتأكد أن حد التخزين لا يمس الرفع
	got := make(chan int64, 1)
	e.setOrigin(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		got <- n
		w.WriteHeader(http.StatusCreated)
	})
	req, _ := http.NewRequest(http.MethodPost, e.front.URL+"/wp-admin/async-upload.php",
		io.LimitReader(newFiller(), size))
	req.Host = "alpha.test"
	req.Header.Set(serve.HeaderHost, "alpha.test")
	req.ContentLength = size
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("رفع كبير: %d", res.StatusCode)
	}
	select {
	case n := <-got:
		if n != size {
			t.Fatalf("المصدر استلم %d من %d بايت", n, size)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("المصدر لم يستلم الرفع")
	}
}

// ترقية البروتوكول (WebSocket): Hijack يُمرَّر كما هو، فالاتصال ينفذ إلى المصدر.
// على cPanel تبقى WebSocket في كتل Nginx إلى Apache؛ هذا يثبت أنها لا تنكسر إن عبرت المحرك.
func TestProtocolUpgradePassesThrough(t *testing.T) {
	e := newEnv(t)
	e.setOrigin(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "echo") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: echo\r\nConnection: Upgrade\r\n\r\n")
		_ = buf.Flush()
		line, _ := buf.ReadString('\n')
		_, _ = buf.WriteString("صدى: " + line)
		_ = buf.Flush()
	})
	req, _ := http.NewRequest(http.MethodGet, e.front.URL+"/wp-admin/ws", nil)
	req.Host = "alpha.test"
	req.Header.Set(serve.HeaderHost, "alpha.test")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "echo")
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	res, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("الترقية = %d", res.StatusCode)
	}
	rwc, ok := res.Body.(io.ReadWriteCloser)
	if !ok {
		t.Fatal("جسم 101 ليس اتصالًا قابلًا للكتابة")
	}
	defer rwc.Close()
	if _, err := io.WriteString(rwc, "مرحبا\n"); err != nil {
		t.Fatal(err)
	}
	out := make([]byte, 64)
	n, _ := rwc.Read(out)
	if !strings.HasPrefix(string(out[:n]), "صدى: مرحبا") {
		t.Fatalf("الصدى = %q", string(out[:n]))
	}
}

type filler struct{}

func newFiller() io.Reader { return filler{} }

func (filler) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'z'
	}
	return len(p), nil
}

// ── السرّ المشترك مع Apache: ترجمة BARQ_EDGE/BARQ_INTERNAL على مسار cPanel (ADR-010) ──
//
// المصدر Apache يُطلب عبر HTTP، فالإشارتان لا تعبران إلا هيدرات — وPHP يراها HTTP_BARQ_*.
// الحل أن يترجمها Apache إلى متغيّري بيئة بشرط سرّ مشترك يحمله الهيدر قيمةً:
//
//	SetEnvIf Barq-Proof    "^<secret>$" BARQ_EDGE=1
//	SetEnvIf Barq-Internal "^<secret>$" BARQ_INTERNAL=1
//
// فما يثبته هذا القسم: المحرك وحده يرسل السرّ، وعلى كل مسار، ولا سبيل لزائر إلى إدخاله.

const testSecret = "sZ7k2Qw9-Lm4Np8Rt6Vx1Yb3Cd5Fg0H_jK"

// الافتراضي معطّل: لا بايت جديد نحو المصدر، فالتثبيت القائم لا يتغيّر.
func TestOriginSecretDisabledByDefault(t *testing.T) {
	e := newEnv(t)
	e.get("/news/nosecret", nil)
	or := e.originRequest()
	if v := or.Header.Get(serve.HeaderProof); v != "" {
		t.Fatalf("سرّ غير مُعدّ ومع ذلك أُرسل %s: %q", serve.HeaderProof, v)
	}
	if v := or.Header.Get(serve.HeaderEdge); v != serve.EdgeVersion {
		t.Fatalf("Barq-Edge = %q (توقعنا إصدار العقد %q)", v, serve.EdgeVersion)
	}
	// وقناة الأجزاء تبقى بقيمتها التاريخية "1"
	if _, err := e.h.FetchFragment(context.Background(), "alpha.test", "/_barq/frag/counter", 1<<20); err != nil {
		t.Fatal(err)
	}
	fr := e.originRequest()
	if v := fr.Header.Get(serve.HeaderInternal); v != "1" {
		t.Fatalf("بلا سرّ: Barq-Internal = %q (توقعنا 1)", v)
	}
	if fr.Header.Get(serve.HeaderProof) != "" {
		t.Fatal("بلا سرّ: هيدر الإثبات أُرسل مع طلب الجزء")
	}
}

// مع السرّ: كل طلب نحو المصدر يحمل الإثبات — HIT وMISS وBYPASS والتمرير والتجديد الخلفي.
// «كل طلب» شرط لا تحسين: Nasaq Cache تحتاج BARQ_EDGE حتى على الردود المتجاوَزة كي لا
// تكيّش مرة ثانية، وبلا BARQ_EDGE لا تُرسل X-Barq-Tags أصلًا فينهار الإبطال بالوسوم.
func TestOriginSecretOnEveryOriginRequest(t *testing.T) {
	e := newEnv(t, withOriginSecret(testSecret), withRevalidation())

	checkProof := func(what string) {
		t.Helper()
		or := e.originRequest()
		if or == nil {
			t.Fatalf("%s: المصدر لم يُطلب أصلًا", what)
		}
		if v := or.Header.Get(serve.HeaderProof); v != testSecret {
			t.Fatalf("%s: %s = %q (توقعنا السرّ)", what, serve.HeaderProof, v)
		}
		if v := or.Header.Get(serve.HeaderEdge); v != serve.EdgeVersion {
			t.Fatalf("%s: Barq-Edge = %q", what, v)
		}
		if v := or.Header.Get(serve.HeaderInternal); v != "" {
			t.Fatalf("%s: طلب عادي حمل Barq-Internal = %q — يفتح قناة الأجزاء", what, v)
		}
	}

	e.get("/news/secret", nil) // MISS
	checkProof("MISS")
	e.waitStored(1)

	e.get("/wp-admin/", nil) // BYPASS بقاعدة
	checkProof("BYPASS")

	e.do(http.MethodPost, "/news/secret", nil) // تمرير (طريقة متجاوَزة)
	checkProof("تمرير POST")

	// التجديد الخلفي: قناة منفصلة تمامًا عن ReverseProxy (origin.go: Fetch)
	hits := e.originHits.Load()
	time.Sleep(1100 * time.Millisecond) // ttl = 1s
	if res, _ := e.get("/news/secret", nil); res.Header.Get("X-Barq-Cache") != "STALE" {
		t.Fatalf("توقعنا STALE، وجدنا %q", res.Header.Get("X-Barq-Cache"))
	}
	e.waitStored(2)
	if e.originHits.Load() <= hits {
		t.Fatal("التجديد الخلفي لم يطلب المصدر")
	}
	checkProof("التجديد الخلفي")
}

// قناة الأجزاء: Barq-Internal قيمته السرّ نفسه، فحتى لو بلغ الهيدر Apache من طريق آخر لم
// يترجمه إلى BARQ_INTERNAL إلا على دومين Barq الذي يحمل ملف SetEnvIf بالسرّ نفسه.
func TestFragmentFetchCarriesSecretAsInternalValue(t *testing.T) {
	e := newEnv(t, withOriginSecret(testSecret))
	if _, err := e.h.FetchFragment(context.Background(), "alpha.test", "/_barq/frag/counter", 1<<20); err != nil {
		t.Fatal(err)
	}
	or := e.originRequest()
	if v := or.Header.Get(serve.HeaderInternal); v != testSecret {
		t.Fatalf("Barq-Internal = %q (توقعنا السرّ)", v)
	}
	if v := or.Header.Get(serve.HeaderProof); v != testSecret {
		t.Fatalf("%s = %q (توقعنا السرّ)", serve.HeaderProof, v)
	}
	if or.Host != "alpha.test" {
		t.Fatalf("Host = %q", or.Host)
	}
}

// التزوير: زائر يرسل الإثبات — صحيحًا كان أو خاطئًا — فلا يصل المصدر منه شيء.
// (وهذا هو سبب أن السرّ سرّ: لو تسرّب من vhost آخر بقي باب المحرك يمحوه.)
func TestVisitorCannotForgeOriginProof(t *testing.T) {
	e := newEnv(t, withOriginSecret(testSecret))
	forged := map[string]string{
		serve.HeaderProof:    testSecret, // السرّ الصحيح نفسه، كأنه تسرّب
		serve.HeaderInternal: testSecret,
		serve.HeaderEdge:     "9",
		"Barq-Anything":      "1",
		"X-Barq-Proof":       testSecret,
	}
	// مسار متجاوَز كي نقرأ ما رآه المصدر بالضبط
	if res, _ := e.do(http.MethodPost, "/news/forgeproof", forged); res.StatusCode != 200 {
		t.Fatalf("POST متجاوَز: %d", res.StatusCode)
	}
	or := e.originRequest()
	if v := or.Header.Get(serve.HeaderInternal); v != "" {
		t.Fatalf("Barq-Internal من الزائر عبر إلى المصدر: %q — تصعيد صلاحية", v)
	}
	if v := or.Header.Get(serve.HeaderEdge); v != serve.EdgeVersion {
		t.Fatalf("Barq-Edge المزوَّر عبر: %q", v)
	}
	// الإثبات يصل، لكن بقيمة المحرك وحده لا بقيمة الزائر (والقيمتان متطابقتان هنا عمدًا:
	// ما يهم أن الهيدر أُعيد ضبطه لا أنه مُرِّر). نثبت المحو بقيمة مختلفة:
	if v := or.Header.Get(serve.HeaderProof); v != testSecret {
		t.Fatalf("%s = %q", serve.HeaderProof, v)
	}
	for name := range or.Header {
		if strings.EqualFold(name, "X-Barq-Proof") || strings.EqualFold(name, "Barq-Anything") {
			t.Fatalf("هيدر Barq مزوَّر عبر إلى المصدر: %s", name)
		}
	}

	// وبلا سرّ مُعدّ: الزائر الذي يرسل الإثبات لا يُدخله إلى المصدر إطلاقًا
	e2 := newEnv(t)
	e2.do(http.MethodPost, "/news/forgeproof2", forged)
	if v := e2.originRequest().Header.Get(serve.HeaderProof); v != "" {
		t.Fatalf("بلا سرّ: إثبات الزائر عبر إلى المصدر: %q", v)
	}
	if v := e2.originRequest().Header.Get(serve.HeaderInternal); v != "" {
		t.Fatalf("بلا سرّ: Barq-Internal من الزائر عبر إلى المصدر: %q", v)
	}
}

// هيدرات الطلب محفوظة في المخزن مع الصفحة، والتجديد الخلفي يعيد إرسالها. أي Barq-* قديم
// أو مزوَّر فيها يجب ألا يعبر إلى المصدر على هذه القناة أيضًا.
func TestRevalidationDoesNotReplayVisitorBarqHeaders(t *testing.T) {
	e := newEnv(t, withOriginSecret(testSecret))
	job := revalidate.Job{
		Key:  strings.Repeat("c", 64),
		URI:  "/news/replay",
		Host: "alpha.test",
		Header: http.Header{
			"Barq-Internal": []string{"forged"},
			"Barq-Proof":    []string{"forged"},
			"X-Barq-Tags":   []string{"site"},
			"User-Agent":    []string{"barq-test"},
		},
	}
	_ = e.h.Fetch(context.Background(), job, "")
	or := e.originRequest()
	if or == nil {
		t.Fatal("المصدر لم يُطلب")
	}
	if v := or.Header.Get(serve.HeaderInternal); v != "" {
		t.Fatalf("Barq-Internal مخزَّن أُعيد إرساله: %q", v)
	}
	if v := or.Header.Get("X-Barq-Tags"); v != "" {
		t.Fatalf("X-Barq-Tags مخزَّن أُعيد إرساله: %q", v)
	}
	if v := or.Header.Get(serve.HeaderProof); v != testSecret {
		t.Fatalf("الإثبات على قناة التجديد = %q", v)
	}
	if v := or.Header.Get("User-Agent"); v != "barq-test" {
		t.Fatalf("هيدر غير Barq ضاع من التجديد: %q", v)
	}
}

// التحويلات لا تُتبَع على قناتَي التجديد والأجزاء: عميل Go الافتراضي يتبع 301/302 وينسخ
// الهيدرات المخصّصة (Barq-Proof وBarq-Internal) إلى أي دومين في Location، فيتسرّب السرّ المشترك
// نصًا إلى طرف خارجي ويُخزَّن محتواه تحت مفتاح صفحتنا. الرد 3xx نفسه هو ما يعود.
func TestOriginRedirectsNotFollowed(t *testing.T) {
	var leaked atomic.Int64
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Add(1)
		_, _ = io.WriteString(w, "محتوى خارجي")
	}))
	defer evil.Close()

	e := newEnv(t, withOriginSecret(testSecret), withRevalidation())
	var gen atomic.Int64
	e.setOrigin(func(w http.ResponseWriter, r *http.Request) {
		if gen.Add(1) > 1 {
			http.Redirect(w, r, evil.URL+"/landing", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, "نسخة 1")
	})

	// قناة الأجزاء (gen=1 كي يحوّل المصدر من أول طلب)
	gen.Store(1)
	fr, err := e.h.FetchFragment(context.Background(), "alpha.test", "/_barq/frag/x", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if fr.Status != http.StatusFound {
		t.Fatalf("الجزء: الحالة %d، والمطلوب 302 كما أرسله المصدر", fr.Status)
	}

	// قناة التجديد الخلفي: الصفحة الأولى 200 ثم المصدر يحوّل للخارج عند التجديد
	gen.Store(0)
	e.get("/news/redir", nil)
	e.waitStored(1)
	time.Sleep(1100 * time.Millisecond) // ttl = 1s
	e.get("/news/redir", nil)           // STALE يطلق التجديد
	deadline := time.Now().Add(2 * time.Second)
	for gen.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if n := leaked.Load(); n != 0 {
		t.Fatalf("المحرك تبع التحويل إلى دومين خارجي %d مرة (تسريب Barq-Proof)", n)
	}
	if _, body := e.get("/news/redir", nil); body == "محتوى خارجي" {
		t.Fatal("محتوى الدومين الخارجي خُزِّن تحت مفتاح الصفحة")
	}
}

// سطرا Cookie (أو Authorization فارغ ثم حقيقي): قرار الكاش يرى كل الأسطر لا الأول فقط. قبل
// الإصلاح كان Get يقرأ السطر الأول فيُكيَّش رد مسجَّل الدخول الذي يصله الكوكي في السطر الثاني.
func TestDuplicateHeadersCannotHideLogin(t *testing.T) {
	e := newEnv(t)
	send := func(path string, set func(h http.Header)) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, e.front.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "alpha.test"
		req.Header.Set(serve.HeaderHost, "alpha.test")
		set(req.Header)
		res, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res
	}
	cases := map[string]func(h http.Header){
		"cookie": func(h http.Header) {
			h.Add("Cookie", "theme=dark")
			h.Add("Cookie", "wordpress_logged_in_abc=admin")
		},
		"authorization": func(h http.Header) {
			h.Add("Authorization", "")
			h.Add("Authorization", "Basic YWRtaW46eA==")
		},
	}
	for name, set := range cases {
		t.Run(name, func(t *testing.T) {
			path := "/news/dup-" + name
			if got := send(path, set).Header.Get("X-Barq-Cache"); got != "BYPASS" {
				t.Fatalf("طلب بهوية مخفية في سطر ثانٍ: X-Barq-Cache = %q، والمطلوب BYPASS", got)
			}
			time.Sleep(100 * time.Millisecond)
			if p := e.pages(); p != 0 {
				t.Fatalf("خُزِّنت %d صفحة من طلب يحمل هوية", p)
			}
		})
	}
}

// انقطاع منتصف الجسم (المصدر أو الزائر): الزائر لا يرى الرد المبتور ردًا كاملًا، وقفل المفتاح
// يُحرَّر فورًا. قبل الإصلاح كان recover يبتلع http.ErrAbortHandler فيُختم الرد chunked كأنه
// مكتمل، ولا يصل miss() إلى التحرير فيبقى القفل lockTTL (30 ثانية) ينتظره كل زائر لاحق.
func TestAbortMidBodyReleasesLockAndAborts(t *testing.T) {
	e := newEnv(t, withRules(strings.Replace(testRules, "lock_wait_ms: 500", "lock_wait_ms: 2000", 1)))
	var n atomic.Int64
	e.setOrigin(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			_, _ = io.WriteString(w, "<html>نصف صفحة")
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler) // المصدر يقطع الاتصال منتصف الجسم
		}
		_, _ = io.WriteString(w, "<html>كاملة</html>")
	})

	req, _ := http.NewRequest(http.MethodGet, e.front.URL+"/news/abort", nil)
	req.Host = "alpha.test"
	req.Header.Set(serve.HeaderHost, "alpha.test")
	if res, err := http.DefaultTransport.RoundTrip(req); err == nil {
		_, rerr := io.ReadAll(res.Body)
		res.Body.Close()
		if rerr == nil {
			t.Fatal("الرد المبتور وصل الزائر كأنه مكتمل")
		}
	}

	start := time.Now()
	_, body := e.get("/news/abort", nil)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("الطلب التالي انتظر %v قفلًا لم يُحرَّر", d)
	}
	if body != "<html>كاملة</html>" {
		t.Fatalf("الجسم %q", body)
	}
}

// مصدر أبطأ من upstream_timeout_ms (2s في newEnv) ولا نسخة احتياطية: الزائر ينتظر رده ولا يرى 502.
func TestSlowOriginIsNotCutWithoutFallback(t *testing.T) {
	e := newEnv(t)
	e.setOrigin(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2500 * time.Millisecond)
		originPage(w, r)
	})
	for _, c := range []struct{ method, path, cookie, cache string }{
		{http.MethodGet, "/news/slow", "", "MISS"},
		{http.MethodGet, "/news/slow-admin", "wordpress_logged_in_x=1", "BYPASS"},
		{http.MethodPost, "/news/slow-post", "", "BYPASS"},
	} {
		res, _ := e.do(c.method, c.path, map[string]string{"Cookie": c.cookie})
		if res.StatusCode != http.StatusOK || res.Header.Get("X-Barq-Cache") != c.cache {
			t.Errorf("%s %s: status=%d cache=%q", c.method, c.path, res.StatusCode, res.Header.Get("X-Barq-Cache"))
		}
	}
	e.waitStored(1) // والصفحة البطيئة تُخزَّن رغم تجاوزها المهلة
}

// المصدر بطيء وله نسخة ضمن stale_if_error: المهلة القصيرة تسري والزائر يأخذ النسخة.
func TestSlowOriginWithFallbackServesStale(t *testing.T) {
	e := newEnv(t)
	e.get("/news/keep-slow", nil)
	e.waitStored(1)
	time.Sleep(1100 * time.Millisecond)
	e.setOrigin(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(6 * time.Second):
		case <-r.Context().Done():
			return
		}
		originPage(w, r)
	})
	start := time.Now()
	res, _ := e.get("/news/keep-slow", nil)
	if res.StatusCode != http.StatusOK || res.Header.Get("X-Barq-Cache") != "STALE-ERROR" {
		t.Errorf("status=%d cache=%q", res.StatusCode, res.Header.Get("X-Barq-Cache"))
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Errorf("انتظر %s رغم وجود نسخة احتياطية", d)
	}
}
