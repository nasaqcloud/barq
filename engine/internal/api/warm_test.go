package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"barq/engine/internal/rules"
	"barq/engine/internal/tags"
)

// warmConfig: الرئيسية بقاعدة warm_after_purge كما في deploy/barq.yaml، والباقي بلا تسخين.
const warmConfig = `
defaults: {ttl: 60, stale: 300}
engine: {admin_token: "` + testToken + `"}
rules:
  - match: { path: "^/$" }
    ttl: 60
    warm_after_purge: true
  - match: { path: ".*" }
    ttl: 600
`

func newWarmHarness(t *testing.T) (*harness, *fakeFetcher) {
	t.Helper()
	hs := newHarness(t)
	cfg, err := rules.Parse([]byte(warmConfig))
	if err != nil {
		t.Fatal(err)
	}
	hs.srv.SetConfig(cfg)
	f := &fakeFetcher{body: "renewed"}
	hs.withRevalidation(f)
	return hs, f
}

func (hs *harness) jobURIs(f *fakeFetcher) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, j := range f.jobs {
		out = append(out, j.URI)
	}
	return out
}

// SPEC §8 warm_after_purge: نشر مقال يبطل home → الرئيسية تُجدَّد فورًا، فلا يرى أول زائر نسختها القديمة.
func TestWarmAfterPurge(t *testing.T) {
	hs, f := newWarmHarness(t)

	key, token := hs.miss("/")
	hs.store_(key, token, 200, map[string]string{"X-Barq-Tags": "home,post:1"}, "old home")
	e, _ := hs.store.Get(t.Context(), key)
	if !slices.Contains(e.Tags, tags.Warm) {
		t.Fatalf("warm page stored without %s: %v", tags.Warm, e.Tags)
	}
	hs.cached("/news/1", "post:1") // قاعدة بلا تسخين
	if e, _ := hs.store.Get(t.Context(), hs.lookup("GET", "/news/1", "", nil).Header().Get("X-Barq-Key")); slices.Contains(e.Tags, tags.Warm) {
		t.Fatal("non-warm rule got the warm tag")
	}

	if rec := hs.admin("/purge", testToken, `{"tags":["post:1"]}`); rec.Code != 200 {
		t.Fatalf("purge = %d", rec.Code)
	}
	waitFor(t, "warm job", func() bool { return f.calls.Load() == 1 })
	if got := hs.jobURIs(f); !slices.Equal(got, []string{"/"}) {
		t.Fatalf("warmed %v, want only /", got)
	}
	// التخزين يكتمل داخل Fetch بعد عدّ الاستدعاء: ننتظر النسخة الجديدة لا العدّاد
	waitFor(t, "renewed home", func() bool { return hs.lookup("GET", "/", "", nil).Body.String() == "renewed" })
	if rec := hs.lookup("GET", "/", "", nil); rec.Header().Get("X-Barq-Cache") != cacheHit {
		t.Fatalf("home after warm = %s", rec.Header().Get("X-Barq-Cache"))
	}
	// والنسخة المجددة ما زالت تحمل وسم التسخين (التجديد يمر بنفس القاعدة)
	if e, _ := hs.store.Get(t.Context(), key); !slices.Contains(e.Tags, tags.Warm) {
		t.Fatalf("renewed page lost warm tag: %v", e.Tags)
	}
}

func TestWarmAfterPurgeScope(t *testing.T) {
	hs, f := newWarmHarness(t)
	key, token := hs.miss("/")
	hs.store_(key, token, 200, map[string]string{"X-Barq-Tags": "home"}, "old")

	// وسم لا تحمله الرئيسية → لا تسخين
	hs.admin("/purge", testToken, `{"tags":["post:99"]}`)
	time.Sleep(30 * time.Millisecond)
	if f.calls.Load() != 0 {
		t.Fatalf("unrelated purge warmed %v", hs.jobURIs(f))
	}
	// purge hard يحذف ولا يسخّن
	hs.admin("/purge", testToken, `{"tags":["home"],"mode":"hard"}`)
	time.Sleep(30 * time.Millisecond)
	if f.calls.Load() != 0 {
		t.Fatal("hard purge warmed a deleted page")
	}
	// purge/all يسخّن كل صفحات warm_after_purge
	key, token = hs.miss("/")
	hs.store_(key, token, 200, map[string]string{"X-Barq-Tags": "home"}, "old")
	hs.admin("/purge/all", testToken, `{}`)
	waitFor(t, "warm on purge/all", func() bool { return f.calls.Load() == 1 })
}

// بلا قناة تجديد (edge_socket فارغ) لا تسخين: الإبطال وحده كما قبل المرحلة 6.
func TestWarmNeedsRevalidation(t *testing.T) {
	hs := newHarness(t)
	cfg, _ := rules.Parse([]byte(warmConfig))
	hs.srv.SetConfig(cfg)
	key, token := hs.miss("/")
	hs.store_(key, token, 200, map[string]string{"X-Barq-Tags": "home"}, "old")
	if rec := hs.admin("/purge", testToken, `{"tags":["home"]}`); rec.Code != 200 {
		t.Fatalf("purge = %d", rec.Code)
	}
	time.Sleep(30 * time.Millisecond)
	if hs.srv.reval.Len() != 0 {
		t.Fatal("queued warm without a fetcher")
	}
}

func TestStats(t *testing.T) {
	hs := newHarness(t)
	hs.withToken(testToken)

	key, token := hs.miss("/a") // MISS
	hs.store_(key, token, 200, nil, "a")
	hs.lookup("GET", "/a", "", nil)                                                    // HIT
	hs.lookup("GET", "/a", "", nil)                                                    // HIT
	hs.lookup("POST", "/a", "", nil)                                                   // BYPASS
	hs.lookup("GET", "/a", "", map[string]string{"Cookie": "wordpress_logged_in_x=1"}) // BYPASS
	hs.clock = hs.clock.Add(400 * time.Second)                                         // خارج stale، ضمن stale_if_error
	rec := hs.lookup("GET", "/a", "", nil)                                             // MISS مع fallback
	hs.fallback(key, rec.Header().Get("X-Barq-Lock-Token"))                            // STALE-ERROR

	req := httptest.NewRequest(http.MethodGet, "/stats", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	out := httptest.NewRecorder()
	hs.srv.AdminHandler().ServeHTTP(out, req)
	if out.Code != 200 {
		t.Fatalf("stats = %d", out.Code)
	}
	var st map[string]any
	if err := json.Unmarshal(out.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	want := map[string]float64{"hits": 2, "misses": 2, "stale": 0, "stale_error": 1, "bypass": 2, "hit_ratio": 0.6}
	for k, v := range want {
		if st[k] != v {
			t.Errorf("%s = %v, want %v (all: %v)", k, st[k], v, st)
		}
	}
	if _, ok := st["since"].(string); !ok {
		t.Errorf("since missing: %v", st)
	}

	// بلا توكن → 401
	req = httptest.NewRequest(http.MethodGet, "/stats", nil)
	out = httptest.NewRecorder()
	hs.srv.AdminHandler().ServeHTTP(out, req)
	if out.Code != http.StatusUnauthorized {
		t.Fatalf("stats without token = %d", out.Code)
	}
}

// ADR-007: purge مقيَّد بمضيف يسخّن رئيسية ذلك الموقع فقط.
func TestWarmAfterScopedPurge(t *testing.T) {
	hs, f := newWarmHarness(t)
	for _, host := range []string{"a.example", "b.example"} {
		hs.host = host
		key, token := hs.miss("/")
		hs.store_(key, token, 200, map[string]string{"X-Barq-Tags": "home"}, "old "+host)
	}
	hs.host = ""
	if rec := hs.admin("/purge/all", testToken, `{"host":"b.example"}`); rec.Code != 200 {
		t.Fatalf("purge/all = %d", rec.Code)
	}
	waitFor(t, "warm job", func() bool { return f.calls.Load() == 1 })
	time.Sleep(50 * time.Millisecond) // لا مهمة ثانية لموقع a
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.jobs) != 1 || f.jobs[0].Host != "b.example" {
		t.Fatalf("warm jobs = %+v, want only b.example", f.jobs)
	}
}
