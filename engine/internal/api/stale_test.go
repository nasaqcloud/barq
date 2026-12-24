package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"barq/engine/internal/revalidate"
	"barq/engine/internal/rules"
	"barq/engine/internal/store"
)

// fakeFetcher يحاكي الـ edge: يسجّل مهام التجديد ويخزن ردًا جديدًا بالرمز إن طُلب.
type fakeFetcher struct {
	mu    sync.Mutex
	jobs  []revalidate.Job
	hs    *harness
	body  string // "" = لا تخزين (كأن الرد لم يصل)
	err   error
	calls atomic.Int32
}

func (f *fakeFetcher) Fetch(_ context.Context, job revalidate.Job, token string) error {
	f.calls.Add(1)
	f.mu.Lock()
	f.jobs = append(f.jobs, job)
	f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	if f.body != "" {
		f.hs.store_(job.Key, token, 200, map[string]string{"X-Barq-Tags": "post:1"}, f.body)
	}
	return nil
}

// withRevalidation يفعّل التجديد الخلفي ويشغّل عماله حتى نهاية الاختبار.
func (hs *harness) withRevalidation(f *fakeFetcher) {
	f.hs = hs
	hs.srv.EnableRevalidation(f)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { hs.srv.RunRevalidation(ctx); close(done) }()
	hs.t.Cleanup(func() { cancel(); <-done })
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// SPEC §5.4: منتهية ضمن stale → القديم فورًا + تجديد خلفي واحد، ثم HIT بالجديد.
func TestStaleWhileRevalidate(t *testing.T) {
	hs := newHarness(t)
	f := &fakeFetcher{body: "new"}
	hs.withRevalidation(f)

	key, token := hs.missWith("/short/p", map[string]string{"User-Agent": "iPhone", "Accept-Language": "ar", "Cookie": "_ga=1"})
	hs.store_(key, token, 200, nil, "old")
	hs.clock = hs.clock.Add(6 * time.Second) // TTL القاعدة 5s، stale 300s

	rec := hs.lookup("GET", "/short/p", "", nil)
	if rec.Code != 200 || rec.Header().Get("X-Barq-Cache") != cacheStale || rec.Body.String() != "old" {
		t.Fatalf("stale lookup = %d %s %q", rec.Code, rec.Header().Get("X-Barq-Cache"), rec.Body)
	}
	waitFor(t, "revalidation", func() bool { return f.calls.Load() == 1 })

	f.mu.Lock()
	job := f.jobs[0]
	f.mu.Unlock()
	if job.Key != key || job.Host != "example.com" || job.URI != "/short/p" ||
		job.Header.Get("User-Agent") != "iPhone" || job.Header.Get("Accept-Language") != "ar" || job.Header.Get("Cookie") != "" {
		t.Fatalf("revalidation job = %+v", job)
	}

	waitFor(t, "fresh copy", func() bool {
		return hs.lookup("GET", "/short/p", "", nil).Header().Get("X-Barq-Cache") == cacheHit
	})
	if rec := hs.lookup("GET", "/short/p", "", nil); rec.Body.String() != "new" {
		t.Fatalf("after revalidation body = %q", rec.Body)
	}
}

// 100 طلب لصفحة قديمة → كلها STALE، وتجديد واحد فقط.
func TestStaleHerdRevalidatesOnce(t *testing.T) {
	hs := newHarness(t)
	block := make(chan struct{})
	f := &fakeFetcher{}
	hs.withRevalidation(f)
	hs.srv.fetcher = fetchFunc(func(ctx context.Context, j revalidate.Job, tok string) error {
		<-block // المصدر بطيء: الطلبات كلها تصل أثناء التجديد
		return f.Fetch(ctx, j, tok)
	})

	key, token := hs.miss("/short/h")
	hs.store_(key, token, 200, nil, "old")
	hs.clock = hs.clock.Add(6 * time.Second)

	var wg sync.WaitGroup
	var stale atomic.Int32
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if hs.lookup("GET", "/short/h", "", nil).Header().Get("X-Barq-Cache") == cacheStale {
				stale.Add(1)
			}
		}()
	}
	wg.Wait()
	close(block)
	waitFor(t, "revalidation", func() bool { return f.calls.Load() >= 1 })
	time.Sleep(20 * time.Millisecond)
	if stale.Load() != 100 || f.calls.Load() != 1 {
		t.Fatalf("stale=%d fetches=%d", stale.Load(), f.calls.Load())
	}
}

type fetchFunc func(context.Context, revalidate.Job, string) error

func (f fetchFunc) Fetch(ctx context.Context, j revalidate.Job, tok string) error {
	return f(ctx, j, tok)
}

// purge لصفحة ضمن نافذة stale → تُقدَّم القديمة وتُجدَّد (سيناريو التكامل 1).
func TestInvalidatedServesStale(t *testing.T) {
	hs := newHarness(t)
	hs.withToken(testToken)
	f := &fakeFetcher{body: "v2"}
	hs.withRevalidation(f)

	hs.cached("/news/1", "post:1")
	hs.admin("/purge", testToken, `{"tags":["post:1"]}`)
	rec := hs.lookup("GET", "/news/1", "", nil)
	if rec.Header().Get("X-Barq-Cache") != cacheStale || rec.Body.String() != "/news/1" {
		t.Fatalf("purged page = %s %q", rec.Header().Get("X-Barq-Cache"), rec.Body)
	}
	waitFor(t, "renewed", func() bool { return hs.lookup("GET", "/news/1", "", nil).Body.String() == "v2" })
}

func TestRevalidationFailureKeepsStaleAndBacksOff(t *testing.T) {
	hs := newHarness(t)
	f := &fakeFetcher{err: errors.New("origin 502")}
	hs.withRevalidation(f)

	key, token := hs.miss("/short/f")
	hs.store_(key, token, 200, nil, "old")
	hs.clock = hs.clock.Add(6 * time.Second)

	hs.lookup("GET", "/short/f", "", nil)
	waitFor(t, "failed fetch", func() bool { return f.calls.Load() == 1 })
	waitFor(t, "lock released", func() bool { return hs.srv.sf.Len() == 0 })

	for i := 0; i < 5; i++ {
		if rec := hs.lookup("GET", "/short/f", "", nil); rec.Header().Get("X-Barq-Cache") != cacheStale {
			t.Fatal("stale copy should keep being served while origin is down")
		}
	}
	time.Sleep(20 * time.Millisecond)
	if f.calls.Load() != 1 {
		t.Fatalf("origin hammered during backoff: %d fetches", f.calls.Load())
	}
}

func TestRevalidationSkipsWhenRuleNowBypasses(t *testing.T) {
	hs := newHarness(t)
	f := &fakeFetcher{body: "x"}
	hs.srv.EnableRevalidation(f)
	f.hs = hs
	cfg, _ := rules.Parse([]byte(`rules: [{match: {path: "^/gone"}, action: bypass}]`))
	hs.srv.SetConfig(cfg)
	if err := hs.srv.revalidateJob(context.Background(), revalidate.Job{Key: k64("a"), URI: "/gone?x=1"}); err != nil || f.calls.Load() != 0 {
		t.Fatalf("err=%v fetches=%d", err, f.calls.Load())
	}
}

func k64(s string) string { return strings.Repeat(s, 64)[:64] }

// بلا تجديد خلفي مفعّل، المنتهية ضمن stale تُعامل كـ MISS (لا تبقى قديمة بلا حد).
func TestNoRevalidationMeansMiss(t *testing.T) {
	hs := newHarness(t)
	key, token := hs.miss("/short/n")
	hs.store_(key, token, 200, nil, "old")
	hs.clock = hs.clock.Add(6 * time.Second)
	hs.expect("/short/n", cacheMiss, "expired")
}

// SPEC §5.4: 1000 طلب متزامن لصفحة غائبة → قائد واحد، والباقون ينتظرون ويحصلون على HIT.
func TestMissHerdWaitsForLeader(t *testing.T) {
	hs := newHarness(t)
	var leaders atomic.Int32
	var hits atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 1000; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rec := hs.lookup("GET", "/hot", "", nil)
			if tok := rec.Header().Get("X-Barq-Lock-Token"); tok != "" {
				leaders.Add(1)
				time.Sleep(30 * time.Millisecond) // المصدر يولّد الصفحة
				hs.store_(rec.Header().Get("X-Barq-Key"), tok, 200, nil, "hot page")
				hits.Add(1)
				return
			}
			if rec.Header().Get("X-Barq-Cache") == cacheHit && rec.Body.String() == "hot page" {
				hits.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if leaders.Load() != 1 || hits.Load() != 1000 {
		t.Fatalf("leaders=%d served=%d", leaders.Load(), hits.Load())
	}
}

// رد غير قابل للكاش: الـ edge يحرر القفل فورًا، والمنتظرون يذهبون للمصدر بأنفسهم بلا انتظار المهلة.
func TestReleaseFreesWaitersImmediately(t *testing.T) {
	hs := newHarness(t)
	key, token := hs.miss("/private")
	res := make(chan *httptest.ResponseRecorder)
	go func() { res <- hs.lookup("GET", "/private", "", nil) }()
	time.Sleep(20 * time.Millisecond)

	start := time.Now()
	hs.release(key, token)
	rec := <-res
	if time.Since(start) > time.Second {
		t.Fatal("waiter was not released promptly")
	}
	if rec.Code != 404 || rec.Header().Get("X-Barq-Reason") != "uncacheable" || rec.Header().Get("X-Barq-Lock-Token") != "" {
		t.Fatalf("waiter got %d %q token=%q", rec.Code, rec.Header().Get("X-Barq-Reason"), rec.Header().Get("X-Barq-Lock-Token"))
	}
	// الرفض (422) يحرر المنتظرين أيضًا
	key, token = hs.miss("/cookie")
	go func() { res <- hs.lookup("GET", "/cookie", "", nil) }()
	time.Sleep(20 * time.Millisecond)
	hs.store_(key, token, 200, map[string]string{"Set-Cookie": "a=1"}, "x")
	if rec := <-res; rec.Header().Get("X-Barq-Reason") != "uncacheable" {
		t.Fatalf("422 did not release waiter: %q", rec.Header().Get("X-Barq-Reason"))
	}
}

func TestLockTimeout(t *testing.T) {
	hs := newHarness(t)
	cfg, _ := rules.Parse([]byte(testConfig + "\nengine: {lock_wait_ms: 30}\n"))
	hs.srv.SetConfig(cfg)
	hs.miss("/slow") // قائد لا يعود
	start := time.Now()
	rec := hs.lookup("GET", "/slow", "", nil)
	if rec.Header().Get("X-Barq-Reason") != "lock_timeout" || time.Since(start) > time.Second {
		t.Fatalf("follower = %q after %v", rec.Header().Get("X-Barq-Reason"), time.Since(start))
	}
}

// HEAD لا يقود ولا ينتظر.
func TestHeadMissDoesNotLock(t *testing.T) {
	hs := newHarness(t)
	hs.miss("/h")
	start := time.Now()
	rec := hs.lookup("HEAD", "/h", "", nil)
	if rec.Code != 404 || rec.Header().Get("X-Barq-Lock-Token") != "" || time.Since(start) > 500*time.Millisecond {
		t.Fatal("HEAD miss should neither lead nor wait")
	}
}

// SPEC §5.4 stale-if-error: خارج stale وضمن stale_if_error → MISS مع X-Barq-Fallback،
// و/_barq/fallback يقدّم القديم كـ STALE-ERROR ويحرر الرمز.
func TestStaleIfError(t *testing.T) {
	hs := newHarness(t)
	key, token := hs.miss("/short/e")
	hs.store_(key, token, 200, map[string]string{"Content-Type": "text/html"}, "last good")
	hs.clock = hs.clock.Add(400 * time.Second) // بعد TTL 5 + stale 300، قبل stale_if_error 172800

	rec := hs.lookup("GET", "/short/e", "", nil)
	token = rec.Header().Get("X-Barq-Lock-Token")
	if rec.Header().Get("X-Barq-Fallback") != "1" || token == "" {
		t.Fatalf("expected MISS with fallback, got %v", rec.Header())
	}
	waiter := make(chan *httptest.ResponseRecorder)
	go func() { waiter <- hs.lookup("GET", "/short/e", "", nil) }()
	time.Sleep(20 * time.Millisecond)

	fb := hs.fallback(key, token)
	if fb.Code != 200 || fb.Header().Get("X-Barq-Cache") != cacheStaleError || fb.Body.String() != "last good" ||
		fb.Header().Get("X-Barq-Status") != "200" || fb.Header().Get("Content-Type") != "text/html" {
		t.Fatalf("fallback = %d %v %q", fb.Code, fb.Header(), fb.Body)
	}
	if w := <-waiter; w.Header().Get("X-Barq-Reason") != "uncacheable" {
		t.Fatal("fallback did not release the lock for waiters")
	}

	// بعد stale_if_error لا نسخة احتياطية
	hs.clock = hs.clock.Add(200000 * time.Second)
	if fb := hs.fallback(key, ""); fb.Code != 404 {
		t.Fatalf("expired fallback = %d", fb.Code)
	}
	if fb := hs.fallback(k64("f"), ""); fb.Code != 404 {
		t.Fatalf("absent fallback = %d", fb.Code)
	}
}

func (hs *harness) fallback(key, token string) *httptest.ResponseRecorder {
	return hs.fallbackWith(key, token, "")
}

func TestFallbackBodyMissing(t *testing.T) {
	hs := newHarness(t)
	key, token := hs.miss("/short/m")
	hs.store_(key, token, 200, nil, "x")
	hs.srv.store = &noBodies{hs.store}
	if fb := hs.fallback(key, ""); fb.Code != 404 {
		t.Fatalf("fallback without body = %d", fb.Code)
	}
}

// عقد docs/api.md (المرحلة 5): متى يُرسل X-Barq-Fallback، و/_barq/fallback بلا رمز يقرأ ويحترم Accept-Encoding.
func TestFallbackContract(t *testing.T) {
	hs := newHarness(t)
	hs.withToken(testToken)
	page := "<html><body>" + strings.Repeat("<p>برق — خبر عاجل</p>", 200) + "</body></html>"

	// المُبطَلة بـ lazy (وبلا تجديد خلفي → MISS) تبقى نسخة احتياطية
	key, token := hs.miss("/news/lazy")
	hs.store_(key, token, 200, map[string]string{"X-Barq-Tags": "post:1", "Content-Type": "text/html"}, page)
	hs.admin("/purge", testToken, `{"tags":["post:1"]}`)
	rec := hs.lookup("GET", "/news/lazy", "", nil)
	if rec.Header().Get("X-Barq-Reason") != "invalidated" || rec.Header().Get("X-Barq-Fallback") != "1" {
		t.Fatalf("lazy-purged lookup = %d %v", rec.Code, rec.Header())
	}
	hs.release(key, rec.Header().Get("X-Barq-Lock-Token"))

	fb := hs.fallbackWith(key, "", "gzip")
	if fb.Code != 200 || fb.Header().Get("X-Barq-Cache") != cacheStaleError || fb.Header().Get("Content-Encoding") != "gzip" ||
		fb.Header().Get("X-Barq-Status") != "200" || decode(t, "gzip", fb.Body.Bytes()) != page {
		t.Fatalf("fallback without token = %d %v", fb.Code, fb.Header())
	}

	// purge hard يحذف النسخة: لا X-Barq-Fallback ولا ما يُقدَّم
	hs.admin("/purge", testToken, `{"tags":["post:1"],"mode":"hard"}`)
	rec = hs.lookup("GET", "/news/lazy", "", nil)
	if rec.Header().Get("X-Barq-Reason") != "absent" || rec.Header().Get("X-Barq-Fallback") != "" {
		t.Fatalf("after hard purge = %v", rec.Header())
	}
	hs.release(key, rec.Header().Get("X-Barq-Lock-Token"))
	if fb := hs.fallback(key, ""); fb.Code != 404 {
		t.Fatalf("fallback after hard purge = %d", fb.Code)
	}

	// body_missing: الجسم غائب عن القرص فلا نسخة احتياطية تُعلَن
	key, token = hs.miss("/gone")
	hs.store_(key, token, 200, nil, "x")
	hs.srv.store = &noBodies{hs.store}
	rec = hs.lookup("GET", "/gone", "", nil)
	if rec.Header().Get("X-Barq-Reason") != "body_missing" || rec.Header().Get("X-Barq-Fallback") != "" {
		t.Fatalf("body_missing lookup = %v", rec.Header())
	}
}

// صفحة بلا رابط محفوظ (خُزّنت قبل المرحلة 5) لا يمكن تجديدها: MISS لا STALE، ولا مهمة تجديد.
func TestStaleNeedsStoredURI(t *testing.T) {
	hs := newHarness(t)
	f := &fakeFetcher{body: "new"}
	hs.withRevalidation(f)

	rec := hs.lookup("GET", "/short/legacy", "", nil)
	key := rec.Header().Get("X-Barq-Key")
	hs.release(key, rec.Header().Get("X-Barq-Lock-Token"))
	legacy := &store.Entry{
		Key: key, Status: 200, Header: http.Header{}, CreatedAt: hs.clock,
		TTL: 5 * time.Second, Stale: 300 * time.Second, StaleIfError: time.Hour,
		Bodies: map[string][]byte{store.Identity: []byte("legacy")},
	}
	if err := hs.store.Put(context.Background(), legacy); err != nil {
		t.Fatal(err)
	}
	hs.clock = hs.clock.Add(6 * time.Second)
	hs.expect("/short/legacy", cacheMiss, "expired")
	time.Sleep(20 * time.Millisecond)
	if f.calls.Load() != 0 {
		t.Fatalf("revalidated a page without URI: %d fetches", f.calls.Load())
	}
}

func (hs *harness) fallbackWith(key, token, acceptEncoding string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/_barq/fallback", nil)
	req.Header.Set("X-Barq-Key", key)
	if token != "" {
		req.Header.Set("X-Barq-Lock-Token", token)
	}
	if acceptEncoding != "" {
		req.Header.Set("Accept-Encoding", acceptEncoding)
	}
	rec := httptest.NewRecorder()
	hs.h.ServeHTTP(rec, req)
	return rec
}

// طلب STALE قرأ النسخة القديمة قبل اكتمال التجديد ثم جدول تجديدًا بعد اكتماله (القفل حُرِّر والمفتاح
// خرج من الطابور): يجب ألا يصل المصدرَ طلبٌ ثانٍ والنسخة المخزنة طازجة أصلًا (herd.sh تحت ضغط CPU).
func TestLateStaleRequestDoesNotRevalidateAgain(t *testing.T) {
	hs := newHarness(t)
	f := &fakeFetcher{body: "new"}
	hs.withRevalidation(f)

	key, token := hs.miss("/short/late")
	hs.store_(key, token, 200, nil, "old")
	hs.clock = hs.clock.Add(6 * time.Second)
	old, err := hs.store.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}

	if rec := hs.lookup("GET", "/short/late", "", nil); rec.Header().Get("X-Barq-Cache") != cacheStale {
		t.Fatalf("first lookup = %s", rec.Header().Get("X-Barq-Cache"))
	}
	waitFor(t, "fresh copy", func() bool {
		return hs.lookup("GET", "/short/late", "", nil).Header().Get("X-Barq-Cache") == cacheHit
	})

	// الطلب المتأخر: يحمل النسخة القديمة التي صنّفها قبل التخزين
	hs.srv.scheduleRevalidation(old)
	time.Sleep(50 * time.Millisecond)
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("origin fetched %d times for one stale window, want 1", n)
	}
}

// swapOnOpen يستبدل الصفحة بين Get وOpen كما يفعل تجديد خلفي يكتمل أثناء تقديم طلب STALE.
type swapOnOpen struct {
	*store.Memory
	once sync.Once
	next *store.Entry
}

func (s *swapOnOpen) Open(ctx context.Context, e *store.Entry, enc string) (io.ReadCloser, error) {
	s.once.Do(func() { _ = s.Memory.Put(ctx, s.next) })
	return s.Memory.Open(ctx, e, enc)
}

// الرد يجب أن يكون نسخة واحدة متسقة: جسم النسخة التي قُرئت هيدراتها (ETag وContent-Length)، لا
// جسم النسخة الجديدة بهيدرات القديمة.
func TestServeIsConsistentWhenReplacedDuringServe(t *testing.T) {
	hs := newHarness(t)
	hs.withRevalidation(&fakeFetcher{}) // بلا تخزين: المهم مسار STALE
	key, token := hs.miss("/short/swap")
	hs.store_(key, token, 200, nil, "old")
	hs.clock = hs.clock.Add(6 * time.Second)
	old, err := hs.store.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	next := *old
	next.Header = old.Header.Clone()
	next.Header.Set("ETag", `"new"`)
	next.ETag = `"new"`
	next.CreatedAt = hs.clock
	next.Bodies = map[string][]byte{store.Identity: []byte("brand new")}
	hs.srv.store = &swapOnOpen{Memory: hs.store, next: &next}

	rec := hs.lookup("GET", "/short/swap", "", nil)
	if rec.Header().Get("X-Barq-Cache") != cacheStale || rec.Body.String() != "old" || rec.Header().Get("ETag") != old.ETag ||
		rec.Header().Get("Content-Length") != "3" {
		t.Fatalf("%d %s: served body %q with ETag %s and Content-Length %s (old ETag %s)", rec.Code, rec.Header().Get("X-Barq-Cache"),
			rec.Body, rec.Header().Get("ETag"), rec.Header().Get("Content-Length"), old.ETag)
	}
}
