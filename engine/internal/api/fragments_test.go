package api

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"barq/engine/internal/revalidate"
)

// fakeFrags يحاكي الـ edge الداخلي للأجزاء: رد لكل src، مع تأخير اختياري.
type fakeFrags struct {
	mu     sync.Mutex
	bodies map[string]string
	header map[string]http.Header
	status map[string]int
	delay  time.Duration
	calls  atomic.Int32
	hosts  []string
}

func newFrags() *fakeFrags {
	return &fakeFrags{bodies: map[string]string{}, header: map[string]http.Header{}, status: map[string]int{}}
}

func (f *fakeFrags) FetchFragment(ctx context.Context, host, src string, _ int64) (*revalidate.Fragment, error) {
	f.calls.Add(1)
	f.mu.Lock()
	f.hosts = append(f.hosts, host)
	body, h, st, delay := f.bodies[src], f.header[src].Clone(), f.status[src], f.delay
	f.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if st == 0 {
		st = http.StatusOK
	}
	if h == nil {
		h = http.Header{}
	}
	return &revalidate.Fragment{Status: st, Header: h, Body: []byte(body)}, nil
}

func (f *fakeFrags) set(src, body string, header map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bodies[src] = body
	h := http.Header{}
	for k, v := range header {
		h.Set(k, v)
	}
	f.header[src] = h
}

const (
	viewsSrc = "/_barq/frag/views?post_id=1"
	endMark  = "<!--/barq:include-->"
)

func mark(src string, ttl int, inline string) string {
	return `<!--barq:include src="` + src + `" ttl="` + strconv.Itoa(ttl) + `"-->` + inline + endMark
}

// esiPage يخزن صفحة بجزء عدّاد مشاهدات محتواه المولَّد "100".
func (hs *harness) esiPage(path string) string {
	hs.t.Helper()
	key, token := hs.missWith(path, map[string]string{"Host": "example.com:8180"})
	page := "<html><body><h1>" + strings.Repeat("مقال ", 400) + "</h1><p>views: " + mark(viewsSrc, 5, "100") + "</p></body></html>"
	if rec := hs.store_(key, token, 200, map[string]string{"Content-Type": "text/html; charset=utf-8", "ETag": `"origin"`}, page); rec.Code != 201 {
		hs.t.Fatalf("store = %d", rec.Code)
	}
	return key
}

func (hs *harness) withFrags() *fakeFrags {
	f := newFrags()
	hs.srv.EnableFragments(f)
	return f
}

func views(body string) string {
	i := strings.Index(body, `ttl="5"-->`)
	j := strings.Index(body, endMark)
	if i < 0 || j < 0 {
		return "<no marker>"
	}
	return body[i+len(`ttl="5"-->`) : j]
}

func TestESIPageStoredAsTemplate(t *testing.T) {
	hs := newHarness(t)
	key := hs.esiPage("/news/esi")
	e, err := hs.store.Get(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Includes) != 1 || e.Includes[0].Src != viewsSrc || e.ETag != "" || e.Header.Get("ETag") != "" || len(e.Sizes) != 1 {
		t.Fatalf("stored ESI page = includes %+v etag %q header %v sizes %v", e.Includes, e.ETag, e.Header, e.Sizes)
	}
	// بلا جلب مفعّل: HIT بالمحتوى المولَّد، بلا ETag ولا 304 ولا ترميز من المحرك
	rec := hs.lookup("GET", "/news/esi", "", map[string]string{"Accept-Encoding": "gzip, br", "If-None-Match": `"origin"`})
	if rec.Code != 200 || rec.Header().Get("X-Barq-Status") != "200" || rec.Header().Get("ETag") != "" ||
		rec.Header().Get("Content-Encoding") != "" || views(rec.Body.String()) != "100" ||
		rec.Header().Get("Content-Length") != strconv.Itoa(rec.Body.Len()) {
		t.Fatalf("HIT = %d %v views=%q", rec.Code, rec.Header(), views(rec.Body.String()))
	}
	head := hs.lookup("HEAD", "/news/esi", "", nil)
	if head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Length") != "" {
		t.Fatalf("HEAD = %d %v", head.Code, head.Header())
	}
	// صفحة عادية لم تتأثر
	key2, tok := hs.miss("/plain")
	hs.store_(key2, tok, 200, map[string]string{"Content-Type": "text/html"}, strings.Repeat("<p>x</p>", 500))
	if e2, _ := hs.store.Get(t.Context(), key2); e2.ETag == "" || len(e2.Sizes) < 2 || len(e2.Includes) != 0 {
		t.Fatalf("plain page = %+v", e2)
	}
}

// معيار المرحلة 7 مصغّرًا: الجزء يتجدد بمدته بينما الصفحة نفسها تبقى HIT بنفس النسخة.
func TestFragmentLifecycle(t *testing.T) {
	hs := newHarness(t)
	f := hs.withFrags()
	f.set(viewsSrc, "101", map[string]string{"X-Barq-Tags": "views:1"})
	hs.esiPage("/news/esi")

	rec := hs.lookup("GET", "/news/esi", "", nil)
	if rec.Header().Get("X-Barq-Cache") != cacheHit || views(rec.Body.String()) != "101" {
		t.Fatalf("first HIT views = %q", views(rec.Body.String()))
	}
	f.mu.Lock()
	host := f.hosts[0]
	f.mu.Unlock()
	if host != "example.com:8180" {
		t.Fatalf("fragment fetched with Host %q, want the page's original Host", host)
	}
	// طازج: من المخزن بلا جلب
	f.set(viewsSrc, "102", map[string]string{"X-Barq-Tags": "views:1"})
	if v := views(hs.lookup("GET", "/news/esi", "", nil).Body.String()); v != "101" || f.calls.Load() != 1 {
		t.Fatalf("fresh fragment = %q after %d fetches", v, f.calls.Load())
	}
	// بعد ttl الجزء (5s): القديم فورًا + تجديد خلفي، ثم الجديد — والصفحة ما زالت HIT (TTL الصفحة 60s)
	hs.clock = hs.clock.Add(6 * time.Second)
	rec = hs.lookup("GET", "/news/esi", "", nil)
	if rec.Header().Get("X-Barq-Cache") != cacheHit || views(rec.Body.String()) != "101" {
		t.Fatalf("stale fragment: %s views=%q", rec.Header().Get("X-Barq-Cache"), views(rec.Body.String()))
	}
	waitFor(t, "fragment refresh", func() bool { return views(hs.lookup("GET", "/news/esi", "", nil).Body.String()) == "102" })

	// إبطال وسم الجزء: يتجدد الجزء، والصفحة لا تُمس
	hs.withToken(testToken)
	hs.srv.EnableFragments(f)
	f.set(viewsSrc, "103", map[string]string{"X-Barq-Tags": "views:1"})
	hs.admin("/purge", testToken, `{"tags":["views:1"]}`)
	waitFor(t, "purged fragment", func() bool { return views(hs.lookup("GET", "/news/esi", "", nil).Body.String()) == "103" })
	if rec := hs.lookup("GET", "/news/esi", "", nil); rec.Header().Get("X-Barq-Cache") != cacheHit {
		t.Fatalf("page after fragment purge = %s", rec.Header().Get("X-Barq-Cache"))
	}
}

// جزء بطيء: الصفحة لا تنتظره أكثر من timeout_ms، والجلب يكمل ويُخزَّن للزائر التالي.
func TestSlowFragmentFallsBackThenCompletes(t *testing.T) {
	hs := newHarness(t)
	f := hs.withFrags()
	f.set(viewsSrc, "999", nil)
	f.delay = 500 * time.Millisecond // أبطأ من 300ms الافتراضية
	hs.esiPage("/news/slow")

	start := time.Now()
	rec := hs.lookup("GET", "/news/slow", "", nil)
	if d := time.Since(start); d > 450*time.Millisecond || views(rec.Body.String()) != "100" {
		t.Fatalf("slow fragment: %v views=%q", d, views(rec.Body.String()))
	}
	waitFor(t, "late fragment stored", func() bool {
		return views(hs.lookup("GET", "/news/slow", "", nil).Body.String()) == "999"
	})
	if f.calls.Load() != 1 {
		t.Fatalf("fetches = %d (the in-flight fetch should be shared)", f.calls.Load())
	}
}

// 50 طلبًا متزامنًا لصفحات تحمل نفس الجزء الغائب → جلب واحد.
func TestFragmentFetchIsShared(t *testing.T) {
	hs := newHarness(t)
	f := hs.withFrags()
	f.set(viewsSrc, "7", nil)
	f.delay = 50 * time.Millisecond
	hs.esiPage("/a")
	var wg sync.WaitGroup
	var ok atomic.Int32
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if views(hs.lookup("GET", "/a", "", nil).Body.String()) == "7" {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if f.calls.Load() != 1 || ok.Load() != 50 {
		t.Fatalf("fetches=%d served=%d", f.calls.Load(), ok.Load())
	}
}

// جزء شخصي أو فاشل لا يُدمج ولا يُخزن، ويُمتنع عنه مؤقتًا (لا جلب مع كل زيارة).
func TestBadFragmentsAreNotMerged(t *testing.T) {
	hs := newHarness(t)
	f := hs.withFrags()
	f.set(viewsSrc, "secret-for-one-user", map[string]string{"Set-Cookie": "s=1"})
	hs.esiPage("/p")
	if v := views(hs.lookup("GET", "/p", "", nil).Body.String()); v != "100" {
		t.Fatalf("personal fragment merged: %q", v)
	}
	hs.lookup("GET", "/p", "", nil)
	if f.calls.Load() != 1 {
		t.Fatalf("failed fragment refetched within backoff: %d", f.calls.Load())
	}
	// بعد backoff: 500 من المصدر → المولَّد أيضًا
	hs.clock = hs.clock.Add(revalidateBackoff + time.Second)
	f.mu.Lock()
	f.status[viewsSrc] = 500
	f.mu.Unlock()
	if v := views(hs.lookup("GET", "/p", "", nil).Body.String()); v != "100" || f.calls.Load() != 2 {
		t.Fatalf("5xx fragment: %q after %d fetches", v, f.calls.Load())
	}
	if hs.srv.stats.fragFailed.Load() != 2 || hs.srv.stats.fragFetched.Load() != 0 {
		t.Fatalf("fragment stats fetched=%d failed=%d", hs.srv.stats.fragFetched.Load(), hs.srv.stats.fragFailed.Load())
	}
}

// X-Barq-TTL من الجزء يتجاوز ttl العلامة.
func TestFragmentOriginTTL(t *testing.T) {
	hs := newHarness(t)
	f := hs.withFrags()
	f.set(viewsSrc, "1", map[string]string{"X-Barq-TTL": "120"})
	hs.esiPage("/t")
	hs.lookup("GET", "/t", "", nil)
	hs.clock = hs.clock.Add(60 * time.Second) // بعد ttl العلامة (5)، قبل 120، والصفحة ما زالت طازجة
	f.set(viewsSrc, "2", nil)
	hs.lookup("GET", "/t", "", nil)
	time.Sleep(20 * time.Millisecond)
	if f.calls.Load() != 1 {
		t.Fatalf("X-Barq-TTL ignored: %d fetches", f.calls.Load())
	}
}

// STALE-ERROR: المصدر معطل، فالتجميع من المخزن فقط بلا أي جلب.
func TestStaleErrorAssemblesWithoutFetching(t *testing.T) {
	hs := newHarness(t)
	f := hs.withFrags()
	f.set(viewsSrc, "55", nil)
	key := hs.esiPage("/short/e")
	hs.lookup("GET", "/short/e", "", nil) // يخزن الجزء
	before := f.calls.Load()
	hs.clock = hs.clock.Add(400 * time.Second) // الصفحة (TTL 5 + stale 300) والجزء منتهيان، ضمن stale_if_error
	rec := hs.lookup("GET", "/short/e", "", nil)
	fb := hs.fallback(key, rec.Header().Get("X-Barq-Lock-Token"))
	if fb.Code != 200 || fb.Header().Get("X-Barq-Cache") != cacheStaleError || views(fb.Body.String()) != "55" {
		t.Fatalf("stale-error = %d %s views=%q", fb.Code, fb.Header().Get("X-Barq-Cache"), views(fb.Body.String()))
	}
	time.Sleep(20 * time.Millisecond)
	if f.calls.Load() != before {
		t.Fatal("fetched a fragment while the origin is down")
	}
}
