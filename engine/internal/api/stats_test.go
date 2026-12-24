package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"barq/engine/internal/rules"
)

// adminGet طلب GET موثَّق على واجهة الإدارة ويعيد الجسم مفكوكًا.
func (hs *harness) adminGet(path string) (int, map[string]any) {
	hs.t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	hs.srv.AdminHandler().ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// SPEC §6.2: حجم التخزين وعدد الصفحات وأبطأ المسارات بزمن المصدر.
func TestStatsStoreAndSlowest(t *testing.T) {
	hs := newHarness(t)
	hs.withToken(testToken)
	for i, d := range []time.Duration{300 * time.Millisecond, 20 * time.Millisecond, 100 * time.Millisecond} {
		path := fmt.Sprintf("/p%d", i)
		rec := hs.lookup("GET", path, "b=2", nil) // المسار بلا استعلام في أبطأ المسارات
		key, token := rec.Header().Get("X-Barq-Key"), rec.Header().Get("X-Barq-Lock-Token")
		hs.clock = hs.clock.Add(d)
		if rec := hs.store_(key, token, 200, nil, "body"); rec.Code != 201 {
			t.Fatalf("store %s = %d", path, rec.Code)
		}
	}
	code, st := hs.adminGet("/stats")
	if code != 200 {
		t.Fatalf("stats = %d", code)
	}
	if st["pages"] != float64(3) || st["store_bytes"].(float64) <= 0 {
		t.Fatalf("pages/store_bytes = %v/%v", st["pages"], st["store_bytes"])
	}
	slow := st["slowest"].([]any)
	if len(slow) != 3 {
		t.Fatalf("slowest = %v", slow)
	}
	first := slow[0].(map[string]any)
	if first["path"] != "/p0" || first["host"] != "example.com" || first["avg_ms"] != float64(300) || first["count"] != float64(1) {
		t.Fatalf("slowest[0] = %v", first)
	}
	if slow[2].(map[string]any)["path"] != "/p1" {
		t.Fatalf("order = %v", slow)
	}
}

// التاريخ في المخزن: يبقى بعد «إعادة تشغيل» المحرك (خادم جديد على نفس المخزن)، وخانة بلا طلبات نسبتها null.
func TestStatsHistory(t *testing.T) {
	hs := newHarness(t)
	hs.withToken(testToken)
	hs.clock = time.Date(2026, 9, 25, 12, 4, 45, 0, time.UTC)

	key, token := hs.miss("/h") // MISS في خانة 12:00
	hs.store_(key, token, 200, nil, "h")
	hs.lookup("GET", "/h", "", nil) // HIT
	hs.lookup("GET", "/h", "", nil) // HIT
	if err := hs.srv.FlushStats(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := hs.srv.FlushStats(t.Context()); err != nil { // بلا جديد: لا يضاعف
		t.Fatal(err)
	}
	hs.clock = hs.clock.Add(30 * time.Second) // خانة 12:05 (والصفحة ما زالت طازجة: ttl 60)
	hs.lookup("GET", "/h", "", nil)           // HIT، يُرسل مع طلب التاريخ نفسه

	code, st := hs.adminGet("/stats?history=1h")
	if code != 200 {
		t.Fatalf("stats history = %d %v", code, st)
	}
	hist := st["history"].([]any)
	if len(hist) != 12 || st["history_step_s"] != float64(300) {
		t.Fatalf("history len %d step %v", len(hist), st["history_step_s"])
	}
	last, at1200, empty := hist[11].(map[string]any), hist[10].(map[string]any), hist[0].(map[string]any)
	if last["t"] != "2026-09-25T12:05:00Z" || last["hits"] != float64(1) || last["hit_ratio"] != float64(1) {
		t.Fatalf("last point = %v", last)
	}
	if at1200["t"] != "2026-09-25T12:00:00Z" || at1200["hits"] != float64(2) || at1200["misses"] != float64(1) {
		t.Fatalf("12:00 point = %v", at1200)
	}
	if empty["hit_ratio"] != nil {
		t.Fatalf("empty bucket ratio = %v", empty["hit_ratio"])
	}

	// محرك جديد على نفس المخزن يرى التاريخ ويضيف إليه
	cfg, _ := rules.Parse([]byte(testConfig + "\nengine: {admin_token: \"" + testToken + "\"}\n"))
	hs.srv = New(cfg, hs.store, nil)
	hs.srv.now = func() time.Time { return hs.clock }
	hs.h = hs.srv.EdgeHandler()
	hs.lookup("GET", "/h", "", nil) // HIT في 12:05 من المحرك الجديد
	_, st = hs.adminGet("/stats?history=1h")
	last = st["history"].([]any)[11].(map[string]any)
	if last["hits"] != float64(2) {
		t.Fatalf("history after restart = %v", last)
	}

	if code, _ := hs.adminGet("/stats?history=7d"); code != http.StatusBadRequest {
		t.Fatalf("bad history range = %d", code)
	}
}

func TestPurgeKind(t *testing.T) {
	for tag, want := range map[string]string{
		"post:5": "post", "home": "home", "term:category:3": "term", "barq:@a.example/post:5": "post",
		"barq:@a.example/site": "site", "url:abc": "url", "Weird Tag:1": "other", "": "other",
		"g-1": "other", "post123": "other", "feed": "feed", "barq:@a.example/g-1": "other",
	} {
		if got := purgeKind(tag); got != want {
			t.Errorf("purgeKind(%q) = %q, want %q", tag, got, want)
		}
	}
}

func TestSlowPathsWindowAndLimit(t *testing.T) {
	var p slowPaths
	t0 := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	p.record(t0, "h", "/old", time.Second)
	p.record(t0.Add(slowWindow), "h", "/mid", 500*time.Millisecond) // تدوير: /old في السابقة
	if top := p.top(10, nil); len(top) != 2 || top[0].Path != "/old" {
		t.Fatalf("after one rotation = %+v", top)
	}
	p.record(t0.Add(2*slowWindow), "h", "/new", time.Millisecond) // تدوير ثانٍ: /old يخرج
	if top := p.top(10, nil); len(top) != 2 || top[0].Path != "/mid" || top[1].Path != "/new" {
		t.Fatalf("after two rotations = %+v", top)
	}
	for i := range slowLimit + 10 {
		p.record(t0.Add(2*slowWindow), "h", fmt.Sprint("/x", i), time.Millisecond)
	}
	if n := len(p.cur); n != slowLimit {
		t.Fatalf("tracked %d paths, limit %d", n, slowLimit)
	}
	if top := p.top(slowTop, nil); len(top) != slowTop {
		t.Fatalf("top = %d", len(top))
	}
}
