package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"barq/engine/internal/rules"
)

// عزل المواقع وصحة المفتاح (ADR-011). هذا الملف يستعمل واجهات ما قبل ADR-011 وحدها (عدا
// TestIgnoreVary)، فيعمل على الكود القديم أيضًا ويُظهر العيوب عليه.

var (
	viaHTTP  = map[string]string{"X-Forwarded-Proto": "http"}
	viaHTTPS = map[string]string{"X-Forwarded-Proto": "https"}
)

// زيارة http تولّد صفحة روابطها http://؛ لا يجوز أن تُقدَّم لزائر https (B5).
func TestPlainHTTPHasItsOwnCopy(t *testing.T) {
	hs := newHarness(t)
	rec := hs.lookup("GET", "/post", "", viaHTTP)
	key, token := rec.Header().Get("X-Barq-Key"), rec.Header().Get("X-Barq-Lock-Token")
	if got := hs.store_(key, token, 200, nil, "links http://").Code; got != http.StatusCreated {
		t.Fatalf("store = %d", got)
	}
	hs.expectWith("/post", viaHTTP, cacheHit, "")
	hs.expectWith("/post", viaHTTPS, cacheMiss, "absent")
}

// مفتاح https هو مفتاح طلب بلا الهيدر: الترقية لا تُفرغ كاش مواقع HTTPS.
func TestHTTPSKeyIsUnchanged(t *testing.T) {
	hs := newHarness(t)
	hs.cached("/post", "post:1")
	hs.expectWith("/post", viaHTTPS, cacheHit, "")
}

// /purge/url يُسقط نسختي http وhttps معًا.
func TestPurgeURLCoversBothSchemes(t *testing.T) {
	hs := newHarness(t)
	hs.withToken(testToken)
	for _, hdr := range []map[string]string{viaHTTP, viaHTTPS} {
		rec := hs.lookup("GET", "/post", "", hdr)
		hs.store_(rec.Header().Get("X-Barq-Key"), rec.Header().Get("X-Barq-Lock-Token"), 200, nil, "x")
	}
	if rec := hs.admin("/purge/url", testToken, `{"urls":["https://example.com/post"]}`); rec.Code != 200 {
		t.Fatalf("purge url = %d", rec.Code)
	}
	hs.expectWith("/post", viaHTTP, cacheMiss, "invalidated")
	hs.expectWith("/post", viaHTTPS, cacheMiss, "invalidated")
}

// رد يتغيّر حسب هيدر لا يدخل المفتاح لا يُخزَّن: وإلا رأى كل الزوار نسخة أول زائر.
func TestVaryOutsideTheKeyIsNotStored(t *testing.T) {
	for _, tc := range []struct {
		vary, varyBy string
		want         int
	}{
		{"Accept", "[]", 422},
		{"Accept-Encoding, X-Currency", "[]", 422},
		{"User-Agent", "[]", 422},
		{"Accept-Language", "[device]", 422},
		{"Cookie", "[device, lang]", 422},
		{"User-Agent", "[device]", 201},
		{"accept-language", "[lang]", 201},
		{"Accept-Encoding", "[]", 201},
		{"Accept-Encoding, X-Forwarded-Proto, Host", "[]", 201},
		{"Barq-Proof, Accept-Encoding", "[]", 201}, // هيدرنا الداخلي: Apache يضيفه بنفسه مع شرط Barq-Proof
	} {
		hs := newHarness(t)
		cfg, err := rules.Parse([]byte(testConfig + "\nkey: {vary_by: " + tc.varyBy + "}\n"))
		if err != nil {
			t.Fatal(err)
		}
		hs.srv.SetConfig(cfg)
		key, token := hs.miss("/post")
		rec := hs.store_(key, token, 200, map[string]string{"Vary": tc.vary}, "body")
		if rec.Code != tc.want {
			t.Errorf("Vary %q with vary_by %s: store = %d (%s), want %d", tc.vary, tc.varyBy, rec.Code, rec.Header().Get("X-Barq-Reason"), tc.want)
		}
	}
}

// GET /rules لا يُخرج أي سرّ: لا سرّ Apache ولا كلمة مرور Redis، ولو في تعليق أو بصيغة YAML مضغوطة.
func TestRulesNeverShowSecrets(t *testing.T) {
	const secret, pass = "origin-secret-0123456789abcdef0123456789", "redis-pass-0123456789"
	for name, yaml := range map[string]string{
		"block": "engine:\n  admin_token: \"" + testToken + "\"\n  # القديم: " + testToken + "\n  serve_origin_secret: \"" + secret +
			"\"\nstore:\n  redis: \"redis://:" + pass + "@127.0.0.1:6379/2\"\n",
		"flow": "engine: {admin_token: \"" + testToken + "\", serve_origin_secret: " + secret + "}\nstore: {redis: \"redis://:" + pass + "@127.0.0.1:6379/2\"}\n",
	} {
		hs := newHarness(t)
		path := filepath.Join(t.TempDir(), "barq.yaml")
		if err := os.WriteFile(path, []byte(yaml), 0o640); err != nil {
			t.Fatal(err)
		}
		cfg, err := rules.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		hs.srv.SetConfig(cfg)
		hs.srv.EnableRulesFile(path, nil)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/rules", nil)
		req.Header.Set("Authorization", "Bearer "+testToken)
		hs.srv.AdminHandler().ServeHTTP(rec, req)
		body := rec.Body.String()
		if rec.Code != 200 || !strings.Contains(body, "127.0.0.1:6379/2") {
			t.Fatalf("%s: GET /rules = %d %q", name, rec.Code, body)
		}
		for what, s := range map[string]string{"admin_token": testToken, "serve_origin_secret": secret, "redis password": pass} {
			if strings.Contains(body, s) {
				t.Errorf("%s: GET /rules shows %s", name, what)
			}
		}
		// ما خرج من GET يعود في PUT كما هو بلا تغيير أي سرّ
		put := httptest.NewRequest(http.MethodPut, "/rules", strings.NewReader(body))
		put.Header.Set("Authorization", "Bearer "+testToken)
		rec = httptest.NewRecorder()
		hs.srv.AdminHandler().ServeHTTP(rec, put)
		if name == "block" && rec.Code != 200 {
			t.Errorf("PUT of the redacted file = %d %s", rec.Code, rec.Body)
		}
		if after, _ := rules.Load(path); after == nil || after.Engine.ServeOriginSecret != secret ||
			after.Engine.AdminToken != testToken || !strings.Contains(after.Store.Redis, pass) {
			t.Errorf("%s: a secret was lost by PUT", name)
		}
	}
}

// استثناء المدير يسمح بالتخزين، لكنه لا يفتح باب Cookie.
func TestIgnoreVary(t *testing.T) {
	hs := newHarness(t)
	cfg, err := rules.Parse([]byte(testConfig + "\nkey: {ignore_vary: [x-currency]}\n"))
	if err != nil {
		t.Fatal(err)
	}
	hs.srv.SetConfig(cfg)
	for path, tc := range map[string]struct {
		vary string
		want int
	}{"/a": {"X-Currency", 201}, "/b": {"X-Currency, Cookie", 422}, "/c": {"X-Currency, X-Other", 422}} {
		key, token := hs.miss(path)
		if rec := hs.store_(key, token, 200, map[string]string{"Vary": tc.vary}, "x"); rec.Code != tc.want {
			t.Errorf("Vary %q = %d, want %d", tc.vary, rec.Code, tc.want)
		}
	}
}
