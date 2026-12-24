package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"barq/engine/internal/rules"
	"barq/engine/internal/store"
)

const testToken = "0123456789abcdef0123456789abcdef"

func (hs *harness) withToken(token string) {
	cfg, _ := rules.Parse([]byte(testConfig + "\nengine: {admin_token: \"" + token + "\"}\n"))
	hs.srv.SetConfig(cfg)
}

func (hs *harness) admin(path, token, body string) *httptest.ResponseRecorder {
	hs.t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	hs.srv.AdminHandler().ServeHTTP(rec, req)
	return rec
}

// cached يخزن صفحة للمسار بوسوم محددة ويتحقق أنها HIT.
func (hs *harness) cached(path, tagHeader string) {
	hs.t.Helper()
	key, token := hs.miss(path)
	if rec := hs.store_(key, token, 200, map[string]string{"X-Barq-Tags": tagHeader}, path); rec.Code != 201 {
		hs.t.Fatalf("store %s = %d", path, rec.Code)
	}
	if rec := hs.lookup("GET", path, "", nil); rec.Header().Get("X-Barq-Cache") != cacheHit {
		hs.t.Fatalf("%s not cached", path)
	}
}

// expect يتحقق من حالة الصفحة، ويحرر رمز الـ MISS إن صدر كما يفعل الـ edge مع رد غير قابل للكاش،
// كي لا ينتظر الطلب التالي على نفس المفتاح قائدًا لن يعود.
func (hs *harness) expect(path, cache, reason string) {
	hs.t.Helper()
	hs.expectWith(path, nil, cache, reason)
}

func (hs *harness) expectWith(path string, headers map[string]string, cache, reason string) {
	hs.t.Helper()
	rec := hs.lookup("GET", path, "", headers)
	if tok := rec.Header().Get("X-Barq-Lock-Token"); tok != "" {
		hs.release(rec.Header().Get("X-Barq-Key"), tok)
	}
	if rec.Header().Get("X-Barq-Cache") != cache || (reason != "" && rec.Header().Get("X-Barq-Reason") != reason) {
		hs.t.Fatalf("%s: got %s/%s, want %s/%s", path, rec.Header().Get("X-Barq-Cache"), rec.Header().Get("X-Barq-Reason"), cache, reason)
	}
}

func (hs *harness) release(key, token string) {
	hs.t.Helper()
	if rec := hs.store_(key, token, 0, map[string]string{"X-Barq-Release": "1"}, ""); rec.Code != http.StatusNoContent {
		hs.t.Fatalf("release = %d", rec.Code)
	}
}

// purge بأكثر من 200 وسم (الـ SDK يرسل دفعات من 1000): الوسم رقم 450 يُبطل فعلًا. كان الطلب
// يمر عبر حد الصفحة (200) فيُقصّ الباقي بصمت والرد 200 OK.
func TestPurgeManyTags(t *testing.T) {
	hs := newHarness(t)
	hs.withToken(testToken)
	hs.cached("/news/450", "post:450")
	hs.cached("/news/5000", "post:5000")
	list := make([]string, 1000)
	for i := range list {
		list[i] = fmt.Sprintf("%q", fmt.Sprintf("post:%d", i+1))
	}
	rec := hs.admin("/purge", testToken, `{"tags":[`+strings.Join(list, ",")+`]}`)
	if rec.Code != 200 {
		t.Fatalf("purge = %d %s", rec.Code, rec.Body)
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["purged_tags"] != float64(1000) {
		t.Fatalf("purged_tags = %v، والمطلوب 1000", out["purged_tags"])
	}
	hs.expect("/news/450", cacheMiss, "invalidated")
	hs.expect("/news/5000", cacheHit, "")

	// 1001 وسم: رفض صريح لا قصّ صامت
	list = append(list, `"post:1001"`)
	if rec := hs.admin("/purge", testToken, `{"tags":[`+strings.Join(list, ",")+`]}`); rec.Code != 400 {
		t.Fatalf("1001 وسم: %d، والمطلوب 400", rec.Code)
	}
}

// سيناريو التكامل 1 وSPEC §5: purge بوسم يبطل الصفحات الحاملة له فقط.
func TestPurgeByTag(t *testing.T) {
	hs := newHarness(t)
	hs.withToken(testToken)
	hs.cached("/news/1", "post:1,home")
	hs.cached("/", "home")
	hs.cached("/news/2", "post:2")

	rec := hs.admin("/purge", testToken, `{"tags":["post:1"]}`)
	if rec.Code != 200 {
		t.Fatalf("purge = %d %s", rec.Code, rec.Body)
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["mode"] != "lazy" || out["purged_tags"] != float64(1) {
		t.Fatalf("purge response = %v", out)
	}
	hs.expect("/news/1", cacheMiss, "invalidated")
	hs.expect("/", cacheHit, "")
	hs.expect("/news/2", cacheHit, "")

	// بعد إعادة التوليد تعود الصفحة HIT
	hs.cached("/news/1", "post:1,home")

	hs.admin("/purge", testToken, `{"tags":["home"]}`)
	hs.expect("/news/1", cacheMiss, "invalidated")
	hs.expect("/", cacheMiss, "invalidated")
	hs.expect("/news/2", cacheHit, "")
}

func TestPurgeHardDeletes(t *testing.T) {
	hs := newHarness(t)
	hs.withToken(testToken)
	hs.cached("/a", "post:9")
	key := hs.lookup("GET", "/a", "", nil).Header().Get("X-Barq-Key")

	rec := hs.admin("/purge", testToken, `{"tags":["post:9"],"mode":"hard"}`)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 200 || out["deleted"] != float64(1) {
		t.Fatalf("hard purge = %d %v", rec.Code, out)
	}
	if _, err := hs.store.Get(context.Background(), key); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("hard purge left the entry")
	}
	hs.expect("/a", cacheMiss, "absent")
}

func TestPurgeURLAndAll(t *testing.T) {
	hs := newHarness(t)
	cfg, _ := rules.Parse([]byte(testConfig + "\nengine: {admin_token: \"" + testToken + "\"}\nkey: {vary_by: [device]}\n"))
	hs.srv.SetConfig(cfg)
	hs.cached("/news/1", "")
	hs.cached("/news/2", "")

	// نسخة الجوال variant مستقل لنفس الرابط؛ purge/url يسقط الاثنين
	mobile := map[string]string{"User-Agent": "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) Mobile/15E148"}
	key, token := hs.missWith("/news/1", mobile)
	if rec := hs.store_(key, token, 200, nil, "mobile"); rec.Code != 201 {
		t.Fatalf("mobile store = %d", rec.Code)
	}

	rec := hs.admin("/purge/url", testToken, `{"urls":["http://EXAMPLE.com/news/1?utm_source=x"]}`)
	if rec.Code != 200 {
		t.Fatalf("purge/url = %d %s", rec.Code, rec.Body)
	}
	hs.expect("/news/1", cacheMiss, "invalidated")
	hs.expectWith("/news/1", mobile, cacheMiss, "invalidated")
	hs.expect("/news/2", cacheHit, "")

	if rec := hs.admin("/purge/all", testToken, ""); rec.Code != 200 {
		t.Fatalf("purge/all = %d", rec.Code)
	}
	hs.expect("/news/2", cacheMiss, "invalidated")
}

// ADR-007: موقعان على محرك واحد يتشاركان post:5؛ purge بـ host يمس موقعه فقط، وبدونه الاثنين.
func TestPurgeScopedByHost(t *testing.T) {
	hs := newHarness(t)
	hs.withToken(testToken)
	onSite := func(host string, fn func()) { hs.host = host; fn(); hs.host = "" }
	onSite("a.example", func() { hs.cached("/p", "post:5"); hs.cached("/q", "home") })
	onSite("b.example", func() { hs.cached("/p", "post:5"); hs.cached("/q", "home") })

	rec := hs.admin("/purge", testToken, `{"tags":["post:5"],"host":"A.Example"}`)
	if rec.Code != 200 {
		t.Fatalf("scoped purge = %d %s", rec.Code, rec.Body)
	}
	onSite("a.example", func() { hs.expect("/p", cacheMiss, "invalidated"); hs.expect("/q", cacheHit, "") })
	onSite("b.example", func() { hs.expect("/p", cacheHit, "") })

	// purge/all بموقع واحد: الآخر يبقى HIT
	onSite("a.example", func() { hs.cached("/p", "post:5") })
	if rec := hs.admin("/purge/all", testToken, `{"host":"b.example"}`); rec.Code != 200 {
		t.Fatalf("scoped purge/all = %d %s", rec.Code, rec.Body)
	}
	onSite("b.example", func() { hs.expect("/p", cacheMiss, "invalidated"); hs.expect("/q", cacheMiss, "invalidated") })
	onSite("a.example", func() { hs.expect("/p", cacheHit, ""); hs.expect("/q", cacheHit, "") })

	// بلا host: السلوك السابق، يشمل كل المواقع
	onSite("b.example", func() { hs.cached("/p", "post:5") })
	hs.admin("/purge", testToken, `{"tags":["post:5"]}`)
	onSite("a.example", func() { hs.expect("/p", cacheMiss, "invalidated") })
	onSite("b.example", func() { hs.expect("/p", cacheMiss, "invalidated") })

	// hard بـ host يحذف صفحات موقعه فقط
	onSite("a.example", func() { hs.cached("/p", "post:5") })
	onSite("b.example", func() { hs.cached("/p", "post:5") })
	rec = hs.admin("/purge", testToken, `{"tags":["post:5"],"mode":"hard","host":"b.example"}`)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 200 || out["deleted"] != float64(1) {
		t.Fatalf("scoped hard purge = %d %v", rec.Code, out)
	}
	onSite("a.example", func() { hs.expect("/p", cacheHit, "") })
	onSite("b.example", func() { hs.expect("/p", cacheMiss, "absent") })

	for _, body := range []string{`{"tags":["post:5"],"host":"a/b"}`, `{"tags":["post:5"],"host":"a b"}`} {
		if rec := hs.admin("/purge", testToken, body); rec.Code != 400 {
			t.Fatalf("purge %s = %d, want 400", body, rec.Code)
		}
	}
	if rec := hs.admin("/purge/all", testToken, `{"host":"x:80"}`); rec.Code != 400 {
		t.Fatalf("purge/all bad host = %d, want 400", rec.Code)
	}
}

// عقد Nasaq Cache (docs/api.md): /purge/all بلا جسم أو بـ {} مقبول، وJSON تالف مرفوض.
func TestPurgeAllBodies(t *testing.T) {
	hs := newHarness(t)
	hs.withToken(testToken)
	for body, want := range map[string]int{"": 200, "{}": 200, " \n": 200, `{"host":""}`: 200, "{": 400, "[1]": 400} {
		if rec := hs.admin("/purge/all", testToken, body); rec.Code != want {
			t.Errorf("purge/all %q = %d, want %d", body, rec.Code, want)
		}
	}
}

func (hs *harness) missWith(path string, headers map[string]string) (string, string) {
	hs.t.Helper()
	rec := hs.lookup("GET", path, "", headers)
	return rec.Header().Get("X-Barq-Key"), rec.Header().Get("X-Barq-Lock-Token")
}

// ADR-002: إبطال يقع بين MISS والتخزين لا يضيع.
func TestPurgeBetweenMissAndStore(t *testing.T) {
	hs := newHarness(t)
	hs.withToken(testToken)
	key, token := hs.miss("/race")
	hs.admin("/purge", testToken, `{"tags":["post:5"]}`)
	hs.store_(key, token, 200, map[string]string{"X-Barq-Tags": "post:5"}, "old content")
	hs.expect("/race", cacheMiss, "invalidated")
}

func TestExpiredReason(t *testing.T) {
	hs := newHarness(t)
	hs.cached("/short/x", "")
	hs.clock = hs.clock.Add(6 * time.Second)
	hs.expect("/short/x", cacheMiss, "expired")
}

func TestAdminAuth(t *testing.T) {
	hs := newHarness(t)

	// التوكن الافتراضي CHANGE_ME لا يفتح الواجهة أبدًا
	hs.withToken(PlaceholderToken)
	if rec := hs.admin("/purge/all", PlaceholderToken, ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("placeholder token = %d", rec.Code)
	}
	hs.withToken("short")
	if rec := hs.admin("/purge/all", "short", ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("short token = %d", rec.Code)
	}

	hs.withToken(testToken)
	for name, tok := range map[string]string{"missing": "", "wrong": testToken[:31] + "x"} {
		if rec := hs.admin("/purge/all", tok, ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s token = %d", name, rec.Code)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/purge/all", nil)
	req.Header.Set("Authorization", "Basic "+testToken)
	rec := httptest.NewRecorder()
	hs.srv.AdminHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("non-bearer scheme = %d", rec.Code)
	}

	// /health بلا توكن
	rec = httptest.NewRecorder()
	hs.srv.AdminHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != 200 {
		t.Fatalf("admin health = %d", rec.Code)
	}
}

func TestAdminValidation(t *testing.T) {
	hs := newHarness(t)
	hs.withToken(testToken)
	many := `{"tags":[` + strings.Repeat(`"t",`, 1000) + `"t"]}`
	cases := map[string][2]string{
		"bad json":      {"/purge", "{"},
		"no tags":       {"/purge", `{"tags":[]}`},
		"only invalid":  {"/purge", `{"tags":["` + strings.Repeat("x", 65) + `"]}`},
		"bad mode":      {"/purge", `{"tags":["a"],"mode":"nuke"}`},
		"too many tags": {"/purge", many},
		"no urls":       {"/purge/url", `{"urls":[]}`},
		"relative url":  {"/purge/url", `{"urls":["/news/1"]}`},
		"url bad json":  {"/purge/url", `[`},
	}
	for name, c := range cases {
		if rec := hs.admin(c[0], testToken, c[1]); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d", name, rec.Code)
		}
	}
	// رابط بلا مسار = "/"
	if rec := hs.admin("/purge/url", testToken, `{"urls":["https://example.com"]}`); rec.Code != 200 {
		t.Fatalf("bare host url = %d", rec.Code)
	}
}

func TestAdminRateLimit(t *testing.T) {
	hs := newHarness(t)
	hs.withToken(testToken)
	ok := 0
	for i := 0; i < 60; i++ {
		if hs.admin("/purge", testToken, `{"tags":["a"]}`).Code == 200 {
			ok++
		}
	}
	if ok != purgeRatePerSec {
		t.Fatalf("allowed %d requests in the same instant, want %d", ok, purgeRatePerSec)
	}
	if rec := hs.admin("/purge", testToken, `{"tags":["a"]}`); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("over limit = %d", rec.Code)
	}
	hs.clock = hs.clock.Add(100 * time.Millisecond) // يعيد 5 رموز
	ok = 0
	for i := 0; i < 10; i++ {
		if hs.admin("/purge", testToken, `{"tags":["a"]}`).Code == 200 {
			ok++
		}
	}
	if ok != 5 {
		t.Fatalf("after 100ms allowed %d, want 5", ok)
	}
}

type brokenBump struct{ *store.Memory }

func (*brokenBump) BumpTags(context.Context, []string) (uint64, error) { return 0, errors.New("down") }
func (*brokenBump) Seq(context.Context) (uint64, error)                { return 0, errors.New("down") }
func (*brokenBump) TagGens(context.Context, []string) ([]uint64, error) {
	return nil, errors.New("down")
}

func TestStoreFailuresInTagPaths(t *testing.T) {
	cfg, _ := rules.Parse([]byte(testConfig + "\nengine: {admin_token: \"" + testToken + "\"}\n"))
	mem := store.NewMemory()
	srv := New(cfg, &brokenBump{mem}, nil)

	req := httptest.NewRequest(http.MethodPost, "/purge/all", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	srv.AdminHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("purge with broken store = %d", rec.Code)
	}

	hs := &harness{t: t, srv: srv, h: srv.EdgeHandler()}
	// Seq معطل → MISS يتحول BYPASS
	if rec := hs.lookup("GET", "/x", "", nil); rec.Header().Get("X-Barq-Reason") != "store_error" {
		t.Fatalf("seq failure = %q", rec.Header().Get("X-Barq-Reason"))
	}
	// صفحة موجودة لكن TagGens معطل → BYPASS
	_ = mem.Put(context.Background(), &store.Entry{Key: "k", Tags: []string{"t"}, TTL: time.Hour, CreatedAt: time.Now()})
	srv.store = &keyedStore{Store: &brokenBump{mem}}
	if rec := hs.lookup("GET", "/y", "", nil); rec.Header().Get("X-Barq-Reason") != "store_error" {
		t.Fatalf("gens failure = %q", rec.Header().Get("X-Barq-Reason"))
	}
}

// keyedStore يعيد الصفحة "k" لأي مفتاح كي نصل لفحص الأجيال.
type keyedStore struct{ store.Store }

func (k *keyedStore) Get(ctx context.Context, _ string) (*store.Entry, error) {
	return k.Store.Get(ctx, "k")
}
