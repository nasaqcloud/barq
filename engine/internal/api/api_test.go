package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/andybalholm/brotli"

	"barq/engine/internal/rules"
	"barq/engine/internal/store"
)

const testConfig = `
defaults: {ttl: 60, stale: 300}
store: {max_body_mb: 1}
rules:
  - match: { path: "^/wp-admin" }
    action: bypass
  - match: { path: "\\.css$" }
    action: static
  - match: { path: "^/short" }
    ttl: 5
`

type harness struct {
	t     *testing.T
	srv   *Server
	store *store.Memory
	h     http.Handler
	clock time.Time
	host  string // server_name في طلبات lookup؛ الافتراضي example.com
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	cfg, err := rules.Parse([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	hs := &harness{t: t, store: store.NewMemory(), clock: time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)}
	hs.srv = New(cfg, hs.store, nil)
	hs.srv.now = func() time.Time { return hs.clock }
	hs.h = hs.srv.EdgeHandler()
	return hs
}

func (hs *harness) lookup(method, path, query string, headers map[string]string) *httptest.ResponseRecorder {
	hs.t.Helper()
	host := hs.host
	if host == "" {
		host = "example.com"
	}
	body, _ := json.Marshal(lookupRequest{Host: host, Method: method, Path: path, Query: query, Headers: headers})
	rec := httptest.NewRecorder()
	hs.h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_barq/lookup", bytes.NewReader(body)))
	return rec
}

func (hs *harness) store_(key, token string, status int, headers map[string]string, body string) *httptest.ResponseRecorder {
	hs.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/_barq/store", strings.NewReader(body))
	req.Header.Set("X-Barq-Key", key)
	req.Header.Set("X-Barq-Lock-Token", token)
	req.Header.Set("X-Barq-Status", fmt.Sprint(status))
	for k, v := range headers {
		req.Header.Add(k, v)
	}
	rec := httptest.NewRecorder()
	hs.h.ServeHTTP(rec, req)
	return rec
}

// miss يتحقق من MISS ويعيد المفتاح والرمز.
func (hs *harness) miss(path string) (string, string) {
	hs.t.Helper()
	rec := hs.lookup("GET", path, "", nil)
	if rec.Code != http.StatusNotFound || rec.Header().Get("X-Barq-Cache") != cacheMiss {
		hs.t.Fatalf("expected MISS for %s, got %d %q", path, rec.Code, rec.Header().Get("X-Barq-Cache"))
	}
	key, token := rec.Header().Get("X-Barq-Key"), rec.Header().Get("X-Barq-Lock-Token")
	if len(key) != 64 || len(token) != 32 {
		hs.t.Fatalf("bad key/token %q %q", key, token)
	}
	return key, token
}

func TestHealth(t *testing.T) {
	hs := newHarness(t)
	rec := httptest.NewRecorder()
	hs.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	var body map[string]any
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body["status"] != "ok" {
		t.Fatalf("health = %d %s", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	hs.h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/health", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /health = %d", rec.Code)
	}
}

// معيار قبول المرحلة 1: HIT بعد MISS.
func TestMissStoreHit(t *testing.T) {
	hs := newHarness(t)
	key, token := hs.miss("/news/1")

	rec := hs.store_(key, token, 200, map[string]string{
		"Content-Type":  "text/html; charset=utf-8",
		"X-Barq-Tags":   "post:1, home,post:1",
		"Host":          "engine", // هيدر طلب الـ edge نفسه — يجب ألا يُخزن
		"User-Agent":    "lua-resty-http",
		"X-Custom":      "kept",
		"Cache-Control": "public, max-age=60",
	}, "<h1>خبر</h1>")
	if rec.Code != http.StatusCreated {
		t.Fatalf("store = %d %s", rec.Code, rec.Body)
	}

	hs.clock = hs.clock.Add(10 * time.Second)
	rec = hs.lookup("GET", "/news/1", "", nil)
	h := rec.Header()
	if rec.Code != 200 || h.Get("X-Barq-Cache") != cacheHit || rec.Body.String() != "<h1>خبر</h1>" {
		t.Fatalf("expected HIT, got %d %q %q", rec.Code, h.Get("X-Barq-Cache"), rec.Body)
	}
	if h.Get("X-Barq-Status") != "200" || h.Get("X-Barq-Age") != "10" || h.Get("X-Custom") != "kept" {
		t.Fatalf("bad HIT headers: %v", h)
	}
	if h.Get("Content-Type") != "text/html; charset=utf-8" || h.Get("ETag") == "" {
		t.Fatalf("content-type/etag missing: %v", h)
	}
	if h.Get("User-Agent") != "" || h.Get("X-Barq-Tags") != "" {
		t.Fatalf("edge request headers leaked into stored page: %v", h)
	}
	e, _ := hs.store.Get(context.Background(), key)
	// وسوم المصدر + الضمنية: site ووسم الرابط، ثم النسخ المقيَّدة بالمضيف (ADR-007)
	if len(e.Tags) != 7 || strings.Join(e.Tags[:3], ",") != "post:1,home,site" || !strings.HasPrefix(e.Tags[3], "url:") ||
		strings.Join(e.Tags[4:], ",") != "barq:@example.com/post:1,barq:@example.com/home,barq:@example.com/site" {
		t.Fatalf("tags = %v", e.Tags)
	}
}

func TestExpiryAndOriginTTL(t *testing.T) {
	hs := newHarness(t)

	// قاعدة ^/short تعطي 5 ثوانٍ
	key, token := hs.miss("/short/a")
	hs.store_(key, token, 200, nil, "a")
	hs.clock = hs.clock.Add(4 * time.Second)
	if hs.lookup("GET", "/short/a", "", nil).Code != 200 {
		t.Fatal("should be fresh at 4s")
	}
	hs.clock = hs.clock.Add(2 * time.Second)
	hs.miss("/short/a")

	// X-Barq-TTL من المصدر يتجاوز القاعدة، وX-Barq-Stale يُحترم
	key, token = hs.miss("/short/b")
	hs.store_(key, token, 200, map[string]string{"X-Barq-TTL": "100", "X-Barq-Stale": "7"}, "b")
	e, _ := hs.store.Get(context.Background(), key)
	if e.TTL != 100*time.Second || e.Stale != 7*time.Second {
		t.Fatalf("ttl/stale = %v/%v", e.TTL, e.Stale)
	}
	// قيمة غير صالحة تُتجاهل → سياسة القاعدة
	key, token = hs.miss("/other")
	hs.store_(key, token, 200, map[string]string{"X-Barq-TTL": "abc"}, "c")
	e, _ = hs.store.Get(context.Background(), key)
	if e.TTL != 60*time.Second || e.Stale != 300*time.Second {
		t.Fatalf("default policy not applied: %v/%v", e.TTL, e.Stale)
	}
}

func TestHeadAndConditional(t *testing.T) {
	hs := newHarness(t)

	// HEAD عند MISS لا يحصل على رمز تخزين
	rec := hs.lookup("HEAD", "/p", "", nil)
	if rec.Code != http.StatusNotFound || rec.Header().Get("X-Barq-Lock-Token") != "" {
		t.Fatalf("HEAD miss = %d token=%q", rec.Code, rec.Header().Get("X-Barq-Lock-Token"))
	}

	key, token := hs.miss("/p")
	hs.store_(key, token, 200, map[string]string{"ETag": `W/"v1"`}, "body")

	rec = hs.lookup("HEAD", "/p", "", nil)
	if rec.Code != 200 || rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "4" {
		t.Fatalf("HEAD hit = %d body=%q cl=%q", rec.Code, rec.Body, rec.Header().Get("Content-Length"))
	}

	for _, inm := range []string{`"v1"`, `W/"v1"`, `"x", W/"v1"`, `*`} {
		rec = hs.lookup("GET", "/p", "", map[string]string{"If-None-Match": inm})
		if rec.Header().Get("X-Barq-Status") != "304" || rec.Body.Len() != 0 {
			t.Fatalf("If-None-Match %s → status %q body %q", inm, rec.Header().Get("X-Barq-Status"), rec.Body)
		}
	}
	rec = hs.lookup("GET", "/p", "", map[string]string{"If-None-Match": `"other"`})
	if rec.Header().Get("X-Barq-Status") != "200" || rec.Body.String() != "body" {
		t.Fatal("non-matching ETag should return full page")
	}
}

func TestBypassCases(t *testing.T) {
	hs := newHarness(t)
	cases := []struct {
		name, method, path string
		headers            map[string]string
		reason             string
	}{
		{"post", "POST", "/news/1", nil, "method"},
		{"range", "GET", "/news/1", map[string]string{"Range": "bytes=0-10"}, "range"},
		{"logged in", "GET", "/news/1", map[string]string{"Cookie": "a=1; wordpress_logged_in_x=admin"}, "cookie"},
		{"rule bypass", "GET", "/wp-admin/", nil, "bypass"},
		{"static", "GET", "/style.css", nil, "static"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := hs.lookup(tc.method, tc.path, "", tc.headers)
			if rec.Code != http.StatusNoContent || rec.Header().Get("X-Barq-Cache") != cacheBypass || rec.Header().Get("X-Barq-Reason") != tc.reason {
				t.Fatalf("got %d %q reason=%q", rec.Code, rec.Header().Get("X-Barq-Cache"), rec.Header().Get("X-Barq-Reason"))
			}
		})
	}
	if hs.srv.sf.Len() != 0 {
		t.Fatal("bypass must not issue lock tokens")
	}
}

// زائر مسجّل لا يرى النسخة المكيّشة حتى لو وُجدت (SPEC §11 سيناريو 3).
func TestLoggedInNeverServedFromCache(t *testing.T) {
	hs := newHarness(t)
	key, token := hs.miss("/news/1")
	hs.store_(key, token, 200, nil, "public")
	rec := hs.lookup("GET", "/news/1", "", map[string]string{"Cookie": "wordpress_logged_in_abc=1"})
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("logged-in user got cached page: %d %q", rec.Code, rec.Body)
	}
}

func TestStoreRejections(t *testing.T) {
	hs := newHarness(t)
	big := strings.Repeat("x", 1<<20+1)

	cases := []struct {
		name    string
		status  int
		headers map[string]string
		body    string
		code    int
	}{
		{"set-cookie", 200, map[string]string{"Set-Cookie": "sid=1"}, "b", 422},
		{"private", 200, map[string]string{"Cache-Control": "max-age=0, Private"}, "b", 422},
		{"no-store", 200, map[string]string{"Cache-Control": "no-store"}, "b", 422},
		{"vary cookie", 200, map[string]string{"Vary": "Accept-Encoding, Cookie"}, "b", 422},
		{"vary star", 200, map[string]string{"Vary": "*"}, "b", 422},
		{"origin bypass", 200, map[string]string{"X-Barq-Bypass": "1"}, "b", 422},
		{"5xx", 500, nil, "b", 422},
		{"403", 403, nil, "b", 422},
		{"too big", 200, nil, big, 422},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key, token := hs.miss("/r/" + tc.name)
			rec := hs.store_(key, token, tc.status, tc.headers, tc.body)
			if rec.Code != tc.code || rec.Header().Get("X-Barq-Reason") == "" {
				t.Fatalf("got %d reason=%q", rec.Code, rec.Header().Get("X-Barq-Reason"))
			}
			if _, err := hs.store.Get(context.Background(), key); !errors.Is(err, store.ErrNotFound) {
				t.Fatal("rejected response was stored")
			}
		})
	}
	// 301 و404 قابلان للكاش
	for _, st := range []int{301, 404} {
		key, token := hs.miss(fmt.Sprintf("/ok/%d", st))
		if rec := hs.store_(key, token, st, nil, ""); rec.Code != http.StatusCreated {
			t.Fatalf("status %d should be cacheable, got %d", st, rec.Code)
		}
		if rec := hs.lookup("GET", fmt.Sprintf("/ok/%d", st), "", nil); rec.Header().Get("X-Barq-Status") != fmt.Sprint(st) {
			t.Fatalf("cached %d served with status %q", st, rec.Header().Get("X-Barq-Status"))
		}
	}
}

func TestStoreTokenValidation(t *testing.T) {
	hs := newHarness(t)
	key, token := hs.miss("/a")
	otherKey, _ := hs.miss("/b")

	if rec := hs.store_(key, "forged", 200, nil, "x"); rec.Code != http.StatusConflict {
		t.Fatalf("forged token = %d", rec.Code)
	}
	if rec := hs.store_(otherKey, token, 200, nil, "x"); rec.Code != http.StatusConflict {
		t.Fatalf("token for another key = %d", rec.Code)
	}
	// المحاولات المرفوضة لا تستهلك الرمز الصحيح
	if rec := hs.store_(key, token, 200, nil, "x"); rec.Code != http.StatusCreated {
		t.Fatalf("valid token after rejected attempts = %d", rec.Code)
	}
	// الرمز ينتهي باكتمال التخزين
	if rec := hs.store_(key, token, 200, nil, "x"); rec.Code != http.StatusConflict {
		t.Fatalf("reused token = %d", rec.Code)
	}

	key, token = hs.miss("/c")
	hs.clock = hs.clock.Add(lockTTL + time.Second)
	if rec := hs.store_(key, token, 200, nil, "x"); rec.Code != http.StatusConflict {
		t.Fatalf("expired token = %d", rec.Code)
	}

	key, token = hs.miss("/d")
	req := httptest.NewRequest(http.MethodPost, "/_barq/store", strings.NewReader("x"))
	req.Header.Set("X-Barq-Key", key)
	req.Header.Set("X-Barq-Lock-Token", token)
	rec := httptest.NewRecorder()
	hs.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing X-Barq-Status = %d", rec.Code)
	}
}

func TestBadLookupRequests(t *testing.T) {
	hs := newHarness(t)
	for name, body := range map[string]string{
		"not json":      "{",
		"relative path": `{"method":"GET","path":"news"}`,
		"no method":     `{"path":"/"}`,
	} {
		rec := httptest.NewRecorder()
		hs.h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_barq/lookup", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d", name, rec.Code)
		}
	}
}

// ADR-003: مدخل واحد يحمل كل الترميزات، والمحرك يختار حسب Accept-Encoding.
func TestPrecompressedEncodings(t *testing.T) {
	hs := newHarness(t)
	page := "<html><body>" + strings.Repeat("<p>برق — خبر عاجل</p>", 200) + "</body></html>"
	key, token := hs.miss("/big")
	if rec := hs.store_(key, token, 200, map[string]string{"Content-Type": "text/html; charset=utf-8", "Vary": "Accept-Encoding"}, page); rec.Code != 201 {
		t.Fatalf("store = %d", rec.Code)
	}

	cases := []struct{ ae, enc string }{
		{"gzip, deflate, br", "br"},
		{"gzip", "gzip"},
		{"br;q=0, gzip", "gzip"},
		{"", ""},
		{"identity", ""},
	}
	for _, tc := range cases {
		rec := hs.lookup("GET", "/big", "", map[string]string{"Accept-Encoding": tc.ae})
		h := rec.Header()
		if h.Get("X-Barq-Cache") != cacheHit || h.Get("Content-Encoding") != tc.enc {
			t.Fatalf("AE %q → cache=%s enc=%q, want %q", tc.ae, h.Get("X-Barq-Cache"), h.Get("Content-Encoding"), tc.enc)
		}
		if h.Get("Content-Length") != fmt.Sprint(rec.Body.Len()) {
			t.Fatalf("AE %q: Content-Length %s but body %d", tc.ae, h.Get("Content-Length"), rec.Body.Len())
		}
		if got := decode(t, tc.enc, rec.Body.Bytes()); got != page {
			t.Fatalf("AE %q: decoded body differs", tc.ae)
		}
		if h.Values("Vary")[0] != "Accept-Encoding" || len(h.Values("Vary")) != 1 {
			t.Fatalf("Vary = %v", h.Values("Vary"))
		}
		if tc.enc != "" && !strings.HasPrefix(h.Get("ETag"), "W/") {
			t.Fatalf("compressed representation must have weak ETag, got %s", h.Get("ETag"))
		}
		if tc.enc != "" && rec.Body.Len() >= len(page) {
			t.Fatalf("%s not smaller than identity", tc.enc)
		}
	}
	// If-None-Match بالـ ETag الضعيف يطابق
	etag := hs.lookup("GET", "/big", "", map[string]string{"Accept-Encoding": "gzip"}).Header().Get("ETag")
	if rec := hs.lookup("GET", "/big", "", map[string]string{"Accept-Encoding": "gzip", "If-None-Match": etag}); rec.Header().Get("X-Barq-Status") != "304" {
		t.Fatal("weak ETag did not revalidate")
	}
}

func decode(t *testing.T, enc string, b []byte) string {
	t.Helper()
	var r io.Reader = bytes.NewReader(b)
	switch enc {
	case "gzip":
		zr, err := gzip.NewReader(r)
		if err != nil {
			t.Fatal(err)
		}
		r = zr
	case "br":
		r = brotli.NewReader(r)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestSmallOrBinaryBodiesNotCompressed(t *testing.T) {
	hs := newHarness(t)
	for path, ct := range map[string]string{"/small": "text/html", "/img": "image/png"} {
		body := "x"
		if path == "/img" {
			body = strings.Repeat("x", 5000)
		}
		key, token := hs.miss(path)
		hs.store_(key, token, 200, map[string]string{"Content-Type": ct}, body)
		e, _ := hs.store.Get(context.Background(), key)
		if len(e.Sizes) != 1 {
			t.Fatalf("%s: sizes = %v", path, e.Sizes)
		}
		rec := hs.lookup("GET", path, "", map[string]string{"Accept-Encoding": "br, gzip"})
		if rec.Header().Get("Content-Encoding") != "" || rec.Header().Get("Vary") != "" {
			t.Fatalf("%s: unexpected encoding headers %v", path, rec.Header())
		}
	}
}

// metadata بلا جسم (حُذف الملف) → MISS بسبب body_missing، ويُحذف الأثر.
func TestBodyMissingBecomesMiss(t *testing.T) {
	hs := newHarness(t)
	key, token := hs.miss("/gone")
	hs.store_(key, token, 200, nil, "x")
	hs.srv.store = &noBodies{hs.store}
	rec := hs.lookup("GET", "/gone", "", nil)
	if rec.Code != http.StatusNotFound || rec.Header().Get("X-Barq-Reason") != "body_missing" {
		t.Fatalf("got %d %q", rec.Code, rec.Header().Get("X-Barq-Reason"))
	}
	if _, err := hs.store.Get(context.Background(), key); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("dangling metadata not deleted")
	}
	// خطأ قراءة غير «غير موجود» → BYPASS
	key, token = hs.miss("/broken")
	hs.srv.store = hs.store
	hs.store_(key, token, 200, nil, "x")
	hs.srv.store = &brokenBodies{hs.store}
	if rec := hs.lookup("GET", "/broken", "", nil); rec.Header().Get("X-Barq-Reason") != "store_error" {
		t.Fatalf("open error = %q", rec.Header().Get("X-Barq-Reason"))
	}
}

type noBodies struct{ *store.Memory }

func (*noBodies) Open(context.Context, *store.Entry, string) (io.ReadCloser, error) {
	return nil, store.ErrNotFound
}

type brokenBodies struct{ *store.Memory }

func (*brokenBodies) Open(context.Context, *store.Entry, string) (io.ReadCloser, error) {
	return nil, errors.New("disk on fire")
}

func TestSetConfigSwapsRules(t *testing.T) {
	hs := newHarness(t)
	cfg, _ := rules.Parse([]byte(`rules: [{match: {path: "^/news"}, action: bypass}]`))
	hs.srv.SetConfig(cfg)
	if rec := hs.lookup("GET", "/news/1", "", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("new rules not applied: %d", rec.Code)
	}
}

// failingStore يحاكي تعطل المخزن (Redis معطل في المراحل اللاحقة).
type failingStore struct{ *store.Memory }

func (*failingStore) Get(context.Context, string) (*store.Entry, error) {
	return nil, errors.New("redis down")
}
func (*failingStore) Put(context.Context, *store.Entry) error { return errors.New("redis down") }

func TestStoreFailureFailsOpen(t *testing.T) {
	cfg, _ := rules.Parse([]byte(testConfig))
	srv := New(cfg, &failingStore{store.NewMemory()}, nil)
	h := srv.EdgeHandler()

	body, _ := json.Marshal(lookupRequest{Method: "GET", Path: "/x"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_barq/lookup", bytes.NewReader(body)))
	if rec.Code != http.StatusNoContent || rec.Header().Get("X-Barq-Reason") != "store_error" {
		t.Fatalf("store failure should bypass, got %d", rec.Code)
	}

	call, _ := srv.sf.Acquire(time.Now(), "k", missMeta{policy: cfg.Defaults})
	token := call.Token
	req := httptest.NewRequest(http.MethodPost, "/_barq/store", strings.NewReader("x"))
	req.Header.Set("X-Barq-Key", "k")
	req.Header.Set("X-Barq-Lock-Token", token)
	req.Header.Set("X-Barq-Status", "200")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("put failure = %d", rec.Code)
	}
}

type downStore struct{ *store.Memory }

func (*downStore) Ping(context.Context) error { return errors.New("down") }

func TestHealthReportsStoreDown(t *testing.T) {
	cfg, _ := rules.Parse([]byte(testConfig))
	srv := New(cfg, &downStore{store.NewMemory()}, nil)
	rec := httptest.NewRecorder()
	srv.EdgeHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != 200 || body["status"] != "degraded" || body["store"] != "down" {
		t.Fatalf("health = %d %v", rec.Code, body)
	}
}

// تحويل لنفس الرابط (توحيد مضيف/منفذ/بروتوكول) يتبع Host الطلب لا المفتاح: تخزينه = حلقة تحويل لكل الزوار.
func TestSelfRedirectNotCached(t *testing.T) {
	hs := newHarness(t)
	cases := []struct {
		path, query, location string
		code                  int
	}{
		{"/", "", "http://localhost:8180/", 422},
		{"/q", "a=1", "https://example.com/q?a=1", 422},
		{"/rel", "", "/rel", 422},
		{"/about", "", "/about/", 201},                     // إضافة / : مستقل عن Host
		{"/old", "", "https://example.com/new-slug/", 201}, // نقل مقال
		{"/q2", "a=1", "https://example.com/q2?a=2", 201},  // استعلام مختلف
		{"/bad", "", "http://[::1", 422},                   // هدف لا يُفهم
	}
	for _, tc := range cases {
		miss := hs.lookup("GET", tc.path, tc.query, nil)
		rec := hs.store_(miss.Header().Get("X-Barq-Key"), miss.Header().Get("X-Barq-Lock-Token"), 301, map[string]string{"Location": tc.location}, "")
		if rec.Code != tc.code {
			t.Errorf("%s?%s → %s: store = %d %q, want %d", tc.path, tc.query, tc.location, rec.Code, rec.Header().Get("X-Barq-Reason"), tc.code)
		}
	}
}

// Host الزائر يُحفظ مع الصفحة كي يعيده التجديد الخلفي، ولا يدخل المفتاح.
func TestHostKeptForRevalidationNotInKey(t *testing.T) {
	hs := newHarness(t)
	a := hs.lookup("GET", "/h", "", map[string]string{"Host": "example.com:8180"})
	hs.store_(a.Header().Get("X-Barq-Key"), a.Header().Get("X-Barq-Lock-Token"), 200, nil, "p")
	b := hs.lookup("GET", "/h", "", map[string]string{"Host": "EVIL.example"})
	if b.Header().Get("X-Barq-Cache") != cacheHit || a.Header().Get("X-Barq-Key") != b.Header().Get("X-Barq-Key") {
		t.Fatal("raw Host changed the cache key")
	}
	e, err := hs.store.Get(t.Context(), a.Header().Get("X-Barq-Key"))
	if err != nil || e.ReqHeader.Get("Host") != "example.com:8180" {
		t.Fatalf("stored request headers = %v (err %v)", e.ReqHeader, err)
	}
}
