package api

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"barq/engine/internal/rules"
)

// SPEC §12: allow_query — بارامترات عشوائية خارج القائمة البيضاء لا تصنع مفتاحًا جديدًا.
func TestAllowQuery(t *testing.T) {
	hs := newHarness(t)
	cfg, err := rules.Parse([]byte(testConfig + `
  - match: { path: "^/search" }
    allow_query: [q]
engine: {admin_token: "` + testToken + `"}
`))
	if err != nil {
		t.Fatal(err)
	}
	hs.srv.SetConfig(cfg)

	key, token := hs.missQ("/search", "q=gaza&junk=1")
	hs.store_(key, token, 200, nil, "results")
	for _, q := range []string{"junk=2&q=gaza", "q=gaza", "q=gaza&fbclid=x&junk=3"} {
		if rec := hs.lookup("GET", "/search", q, nil); rec.Header().Get("X-Barq-Cache") != cacheHit {
			t.Fatalf("?%s = %s, want HIT (same key)", q, rec.Header().Get("X-Barq-Cache"))
		}
	}
	if rec := hs.lookup("GET", "/search", "q=other", nil); rec.Header().Get("X-Barq-Cache") != cacheMiss {
		t.Fatalf("allowed param must still vary the key")
	} else {
		hs.release(rec.Header().Get("X-Barq-Key"), rec.Header().Get("X-Barq-Lock-Token"))
	}
	// /purge/url ببارامترات عشوائية يصل الصفحة نفسها (وسم الرابط بعد allow_query)
	if rec := hs.admin("/purge/url", testToken, `{"urls":["http://example.com/search?junk=9&q=gaza"]}`); rec.Code != 200 {
		t.Fatalf("purge/url = %d", rec.Code)
	}
	hs.expectQ("/search", "q=gaza", cacheMiss, "invalidated")
}

func (hs *harness) missQ(path, query string) (string, string) {
	hs.t.Helper()
	rec := hs.lookup("GET", path, query, nil)
	if rec.Header().Get("X-Barq-Cache") != cacheMiss {
		hs.t.Fatalf("expected MISS for %s?%s, got %s", path, query, rec.Header().Get("X-Barq-Cache"))
	}
	return rec.Header().Get("X-Barq-Key"), rec.Header().Get("X-Barq-Lock-Token")
}

func (hs *harness) expectQ(path, query, cache, reason string) {
	hs.t.Helper()
	rec := hs.lookup("GET", path, query, nil)
	if tok := rec.Header().Get("X-Barq-Lock-Token"); tok != "" {
		hs.release(rec.Header().Get("X-Barq-Key"), tok)
	}
	if rec.Header().Get("X-Barq-Cache") != cache || (reason != "" && rec.Header().Get("X-Barq-Reason") != reason) {
		hs.t.Fatalf("%s?%s: got %s/%s, want %s/%s", path, query, rec.Header().Get("X-Barq-Cache"),
			rec.Header().Get("X-Barq-Reason"), cache, reason)
	}
}

// SPEC §12: فوق key.max_new_per_minute لمضيف: BYPASS للمفاتيح الجديدة، والمخزنة تبقى HIT، ومضيف آخر لا يتأثر.
func TestKeyGuard(t *testing.T) {
	hs := newHarness(t)
	cfg, _ := rules.Parse([]byte(testConfig + "\nkey: {max_new_per_minute: 3}\nengine: {admin_token: \"" + testToken + "\"}\n"))
	hs.srv.SetConfig(cfg)
	hs.clock = time.Date(2026, 9, 26, 12, 0, 5, 0, time.UTC)

	hs.cached("/kept", "") // مفتاح جديد 1
	hs.expect("/n1", cacheMiss, "absent")
	hs.expect("/n2", cacheMiss, "absent") // 3
	rec := hs.lookup("GET", "/n3", "", nil)
	if rec.Header().Get("X-Barq-Cache") != cacheBypass || rec.Header().Get("X-Barq-Reason") != "key_guard" ||
		rec.Header().Get("X-Barq-Key") != "" || rec.Header().Get("X-Barq-Lock-Token") != "" {
		t.Fatalf("4th new key = %v", rec.Header())
	}
	hs.expect("/kept", cacheHit, "") // المخزن يُقدَّم رغم الحد
	hs.host = "other.example"
	hs.expect("/x", cacheMiss, "absent") // عدّاد لكل مضيف
	hs.host = ""

	hs.clock = hs.clock.Add(time.Minute) // الدقيقة التالية
	hs.expect("/n3", cacheMiss, "absent")
	if n := hs.srv.stats.guarded.Load(); n < 1 {
		t.Fatalf("guarded counter = %d", n)
	}

	// 0 = بلا حد
	cfg, _ = rules.Parse([]byte(testConfig + "\nkey: {max_new_per_minute: 0}\n"))
	hs.srv.SetConfig(cfg)
	for i := range 10 {
		hs.expect(fmt.Sprint("/u", i), cacheMiss, "absent")
	}
}

func TestKeyGuardUnit(t *testing.T) {
	var g keyGuard
	now := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	for i := range 2 {
		if ok, _ := g.allow(now, "A.example.", 2); !ok {
			t.Fatalf("key %d refused", i)
		}
	}
	ok, first := g.allow(now, "a.example", 2)
	if ok || !first {
		t.Fatalf("3rd = %v first=%v (host must normalize)", ok, first)
	}
	if ok, first = g.allow(now, "a.example", 2); ok || first {
		t.Fatalf("4th = %v first=%v (log once)", ok, first)
	}
	if ok, _ = g.allow(now.Add(time.Minute), "a.example", 2); !ok {
		t.Fatal("next minute still refused")
	}
	if ok, _ = g.allow(now, "b", 0); !ok {
		t.Fatal("limit 0 refused")
	}
}

// SPEC §12: وسم يتجاوز حد الصفحات → تحذير (مرة في الساعة)، وsite لا يُحذَّر منه.
func TestTagOversizeWarning(t *testing.T) {
	hs := newHarness(t)
	hs.srv.tagWarn.limit = 2
	for i := range 4 {
		hs.cached(fmt.Sprint("/t", i), "big,own"+fmt.Sprint(i))
	}
	waitFor(t, "tag warning", func() bool { return hs.srv.stats.tagWarnings.Load() >= 1 })
	time.Sleep(50 * time.Millisecond)
	if n := hs.srv.stats.tagWarnings.Load(); n != 1 {
		t.Fatalf("warnings = %d, want 1 (big once per hour; site/url/own excluded)", n)
	}
	w := tagWarner{limit: tagWarnPages}
	now := time.Now()
	if !w.due(now, "x") || w.due(now.Add(time.Minute), "x") || !w.due(now.Add(2*time.Hour), "x") {
		t.Fatal("tagWarner rate limit")
	}
	if !strings.Contains(fmt.Sprint(tagWarnEvery), "1h") {
		t.Fatal("warn interval")
	}
}

// اصطلاح overflow (Nasaq Cache، docs/api.md): أكثر من 200 وسم بلا معالجة = مقياس وتحذير
// مرة في الساعة للموقع؛ صفحة عولجت بـ overflow = مقياس فقط بلا تحذير.
func TestTagTruncationVsOverflow(t *testing.T) {
	hs := newHarness(t)
	hs.withToken(testToken)
	var logs bytes.Buffer
	hs.srv.logger = slog.New(slog.NewTextHandler(&logs, nil))

	many := make([]string, 0, 250)
	for i := range 250 {
		many = append(many, fmt.Sprintf("post:%d", i))
	}
	hs.cached("/unhandled/1", strings.Join(many, ","))
	hs.cached("/unhandled/2", strings.Join(many, ","))
	if n := hs.srv.stats.tagTruncated.Load(); n != 2 {
		t.Fatalf("truncated = %d, want 2", n)
	}
	if n := strings.Count(logs.String(), "extra tags were dropped"); n != 1 {
		t.Fatalf("truncation warnings = %d, want 1 per host per hour", n)
	}
	if !strings.Contains(logs.String(), "dropped=50") {
		t.Fatalf("warning lacks dropped count: %s", logs.String())
	}

	handled := append(slices.Clone(many[:199]), "overflow")
	hs.cached("/handled", strings.Join(handled, ","))
	if hs.srv.stats.tagOverflowPages.Load() != 1 || hs.srv.stats.tagTruncated.Load() != 2 {
		t.Fatalf("overflow=%d truncated=%d", hs.srv.stats.tagOverflowPages.Load(), hs.srv.stats.tagTruncated.Load())
	}
	if n := strings.Count(logs.String(), "extra tags were dropped"); n != 1 {
		t.Fatal("handled overflow page must not warn")
	}

	body := hs.adminDo(http.MethodGet, "/metrics", "").Body.String()
	for _, line := range []string{"barq_tags_truncated_total 2", "barq_tags_overflow_pages_total 1"} {
		if !strings.Contains(body, line) {
			t.Fatalf("/metrics lacks %q", line)
		}
	}
}
