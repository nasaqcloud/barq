package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// عقد واحد تختبره كل تطبيقات Store: memory دائمًا، وredisfs عند توفر Redis اختبار
// (BARQ_TEST_REDIS=redis://127.0.0.1:16379/0 — لا تستخدم Redis إنتاجي: الاختبار يمسح القاعدة).

var ctx = context.Background()

// quietRedis يُسكت سجل go-redis في اختبارات Redis المعطل.
type quietRedis struct{}

func (quietRedis) Printf(context.Context, string, ...any) {}

func TestMain(m *testing.M) {
	redis.SetLogger(quietRedis{})
	os.Exit(m.Run())
}

type backend struct {
	name string
	make func(t *testing.T) Store
}

func backends(t *testing.T) []backend {
	b := []backend{{"memory", func(*testing.T) Store { return NewMemory() }}}
	if url := os.Getenv("BARQ_TEST_REDIS"); url != "" {
		b = append(b, backend{"redisfs", func(t *testing.T) Store { return newTestRedisFS(t, url) }})
	} else {
		t.Log("BARQ_TEST_REDIS unset: redisfs contract tests skipped")
	}
	return b
}

func newTestRedisFS(t *testing.T, url string) *RedisFS {
	t.Helper()
	r, err := NewRedisFS(url, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := r.rdb.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("flush test redis: %v", err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func forEach(t *testing.T, fn func(t *testing.T, st Store)) {
	for _, b := range backends(t) {
		t.Run(b.name, func(t *testing.T) { fn(t, b.make(t)) })
	}
}

// k يولّد مفتاحًا صالحًا (64 hex) من نص قصير.
func k(s string) string {
	return fmt.Sprintf("%064x", []byte(s))[:64]
}

func entry(key string, tags ...string) *Entry {
	return &Entry{
		Key: key, Status: 200, Tags: tags, ETag: `"e"`,
		Header:    http.Header{"Content-Type": {"text/html"}, "X-A": {"1", "2"}},
		CreatedAt: time.UnixMilli(time.Now().UnixMilli()),
		TTL:       time.Minute, Stale: time.Hour, StaleIfError: 2 * time.Hour,
		Seq:       7,
		Host:      "example.com",
		URI:       "/news/1?a=1",
		ReqHeader: http.Header{"User-Agent": {"iPhone"}},
		Bodies:    map[string][]byte{Identity: []byte("<p>" + key[:4] + "</p>"), Gzip: []byte("gz")},
	}
}

// readBody يقرأ جسم النسخة الحالية (Get ثم Open) كما يفعل المحرك.
func readBody(t *testing.T, st Store, key, enc string) string {
	t.Helper()
	e, err := st.Get(ctx, key)
	if err != nil {
		t.Fatalf("get %s: %v", key[:6], err)
	}
	return readEntry(t, st, e, enc)
}

func readEntry(t *testing.T, st Store, e *Entry, enc string) string {
	t.Helper()
	key := e.Key
	rc, err := st.Open(ctx, e, enc)
	if err != nil {
		t.Fatalf("open %s/%s: %v", key[:6], enc, err)
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	return string(b)
}

func TestContractPutGetOpenDelete(t *testing.T) {
	forEach(t, func(t *testing.T, st Store) {
		key := k("a")
		if _, err := st.Get(ctx, key); !errors.Is(err, ErrNotFound) {
			t.Fatalf("empty get = %v", err)
		}
		if err := st.Ping(ctx); err != nil {
			t.Fatal(err)
		}

		e := entry(key, "post:1", "home")
		if err := st.Put(ctx, e); err != nil {
			t.Fatal(err)
		}
		got, err := st.Get(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != 200 || got.ETag != `"e"` || got.Seq != 7 || !got.CreatedAt.Equal(e.CreatedAt) ||
			got.TTL != time.Minute || got.Stale != time.Hour || got.StaleIfError != 2*time.Hour {
			t.Fatalf("metadata round trip: %+v", got)
		}
		if strings.Join(got.Header.Values("X-A"), ",") != "1,2" || got.Header.Get("Content-Type") != "text/html" {
			t.Fatalf("header round trip: %v", got.Header)
		}
		if got.Host != "example.com" || got.URI != "/news/1?a=1" || got.ReqHeader.Get("User-Agent") != "iPhone" {
			t.Fatalf("revalidation fields round trip: %q %q %v", got.Host, got.URI, got.ReqHeader)
		}
		if len(got.Includes) != 0 {
			t.Fatalf("page without fragments got includes: %v", got.Includes)
		}
		// الأجزاء الديناميكية (المرحلة 7)
		withInc := entry(k("inc"))
		withInc.Includes = []Include{{Start: 3, End: 5, Src: "/_barq/frag/views?post_id=1", TTL: 60}, {Start: 9, End: 9, Src: "/_barq/frag/x", TTL: 5}}
		if err := st.Put(ctx, withInc); err != nil {
			t.Fatal(err)
		}
		if g, err := st.Get(ctx, withInc.Key); err != nil || len(g.Includes) != 2 || g.Includes[0] != withInc.Includes[0] || g.Includes[1] != withInc.Includes[1] {
			t.Fatalf("includes round trip: %+v (err %v)", g, err)
		}
		if got.Sizes[Identity] != int64(len(e.Bodies[Identity])) || got.Sizes[Gzip] != 2 || got.TotalSize() != int64(len(e.Bodies[Identity]))+2 {
			t.Fatalf("sizes = %v", got.Sizes)
		}
		if readBody(t, st, key, Identity) != string(e.Bodies[Identity]) || readBody(t, st, key, Gzip) != "gz" {
			t.Fatal("body round trip")
		}
		if _, err := st.Open(ctx, got, Brotli); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing encoding = %v", err)
		}

		if err := st.Delete(ctx, key); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Get(ctx, key); !errors.Is(err, ErrNotFound) {
			t.Fatal("entry survived delete")
		}
		if _, err := st.Open(ctx, got, Identity); !errors.Is(err, ErrNotFound) {
			t.Fatal("body survived delete")
		}
		if keys, _ := st.Keys(ctx, "home"); len(keys) != 0 {
			t.Fatalf("tag index survived delete: %v", keys)
		}
		if err := st.Delete(ctx, k("never")); err != nil {
			t.Fatalf("delete missing = %v", err)
		}
	})
}

func TestContractRequiresIdentity(t *testing.T) {
	forEach(t, func(t *testing.T, st Store) {
		e := entry(k("x"))
		delete(e.Bodies, Identity)
		if err := st.Put(ctx, e); err == nil {
			t.Fatal("put without identity body accepted")
		}
	})
}

func TestContractReplaceUpdatesIndexesAndFiles(t *testing.T) {
	forEach(t, func(t *testing.T, st Store) {
		a, b := k("a"), k("b")
		_ = st.Put(ctx, entry(a, "post:1", "home"))
		_ = st.Put(ctx, entry(b, "home"))
		if keys, _ := st.Keys(ctx, "home"); !slices.Equal(keys, sorted(a, b)) {
			t.Fatalf("home = %v", keys)
		}

		// نسخة جديدة بوسوم مختلفة وبلا gzip
		e := entry(a, "post:2")
		e.Bodies = map[string][]byte{Identity: []byte("v2")}
		if err := st.Put(ctx, e); err != nil {
			t.Fatal(err)
		}
		if keys, _ := st.Keys(ctx, "post:1"); len(keys) != 0 {
			t.Fatalf("stale tag index: %v", keys)
		}
		if keys, _ := st.Keys(ctx, "home"); !slices.Equal(keys, []string{b}) {
			t.Fatalf("home after replace = %v", keys)
		}
		if readBody(t, st, a, Identity) != "v2" {
			t.Fatal("replacement body not served")
		}
		cur, _ := st.Get(ctx, a)
		if _, err := st.Open(ctx, cur, Gzip); !errors.Is(err, ErrNotFound) {
			t.Fatal("old gzip body served for the new version")
		}
	})
}

// طلب قرأ metadata ثم استُبدلت الصفحة قبل فتح الجسم: يقرأ جسم نسخته لا جسم البديلة، فلا يخرج
// جسم جديد بهيدرات (ETag، Content-Length) قديمة. ونسخة الطلب الحالية تقرأ الجديد.
func TestContractOpenReadsTheVersionItWasGiven(t *testing.T) {
	forEach(t, func(t *testing.T, st Store) {
		key := k("ver")
		v1 := entry(key)
		v1.Bodies = map[string][]byte{Identity: []byte("one"), Gzip: []byte("gz1")}
		if err := st.Put(ctx, v1); err != nil {
			t.Fatal(err)
		}
		old, err := st.Get(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		v2 := entry(key)
		v2.Bodies = map[string][]byte{Identity: []byte("two")}
		if err := st.Put(ctx, v2); err != nil {
			t.Fatal(err)
		}
		cur, err := st.Get(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if cur.BodyID == "" || cur.BodyID == old.BodyID {
			t.Fatalf("body ids old=%q new=%q", old.BodyID, cur.BodyID)
		}
		if got := readEntry(t, st, old, Identity); got != "one" {
			t.Fatalf("old metadata opened body %q", got)
		}
		if got := readEntry(t, st, old, Gzip); got != "gz1" {
			t.Fatalf("old metadata opened gzip %q", got)
		}
		if got := readEntry(t, st, cur, Identity); got != "two" {
			t.Fatalf("new metadata opened body %q", got)
		}
	})
}

func sorted(s ...string) []string { slices.Sort(s); return s }

func TestContractGenerations(t *testing.T) {
	forEach(t, func(t *testing.T, st Store) {
		if seq, _ := st.Seq(ctx); seq != 0 {
			t.Fatalf("initial seq = %d", seq)
		}
		s1, err := st.BumpTags(ctx, []string{"a", "b"})
		if err != nil {
			t.Fatal(err)
		}
		s2, _ := st.BumpTags(ctx, []string{"b"})
		if s1 != 1 || s2 != 2 {
			t.Fatalf("seqs = %d, %d", s1, s2)
		}
		gens, err := st.TagGens(ctx, []string{"a", "b", "never"})
		if err != nil || !slices.Equal(gens, []uint64{1, 2, 0}) {
			t.Fatalf("gens = %v, %v", gens, err)
		}
		if seq, _ := st.Seq(ctx); seq != 2 {
			t.Fatalf("seq = %d", seq)
		}
		if gens, _ := st.TagGens(ctx, nil); len(gens) != 0 {
			t.Fatal("no tags → no gens")
		}
	})
}

func TestContractSweepExpired(t *testing.T) {
	forEach(t, func(t *testing.T, st Store) {
		old, fresh := entry(k("old")), entry(k("fresh"))
		old.CreatedAt = time.Now().Add(-3 * time.Hour) // TTL 1m + max(stale 1h, sie 2h) انقضت
		_ = st.Put(ctx, old)
		_ = st.Put(ctx, fresh)

		res, err := st.Sweep(ctx, time.Now(), 0)
		if err != nil || res.Expired != 1 || res.Evicted != 0 {
			t.Fatalf("sweep = %+v, %v", res, err)
		}
		if _, err := st.Get(ctx, old.Key); !errors.Is(err, ErrNotFound) {
			t.Fatal("expired page survived sweep")
		}
		if _, err := st.Get(ctx, fresh.Key); err != nil {
			t.Fatal("fresh page swept")
		}
		if res.Bytes != fresh.TotalSizeOf() {
			t.Fatalf("bytes = %d, want %d", res.Bytes, fresh.TotalSizeOf())
		}
	})
}

// TotalSizeOf حجم Bodies في مدخل لم يمر على المخزن بعد.
func (e *Entry) TotalSizeOf() int64 {
	var n int64
	for _, b := range e.Bodies {
		n += int64(len(b))
	}
	return n
}

func TestContractSweepEvictsLeastRecentlyUsed(t *testing.T) {
	forEach(t, func(t *testing.T, st Store) {
		clock := time.Now()
		setClock(st, func() time.Time { return clock })
		var keys []string
		for i := 0; i < 10; i++ {
			key := k(fmt.Sprintf("p%d", i))
			keys = append(keys, key)
			e := entry(key)
			e.Bodies = map[string][]byte{Identity: make([]byte, 100)}
			_ = st.Put(ctx, e)
			clock = clock.Add(time.Second)
		}
		// الوصول للصفحة الأولى يجعلها الأحدث استخدامًا
		clock = clock.Add(time.Second)
		_, _ = st.Get(ctx, keys[0])

		// 1000 بايت؛ الحد 500 → الهدف 450 → يُخرج 6 صفحات هي الأقدم وصولًا
		res, err := st.Sweep(ctx, clock, 500)
		if err != nil {
			t.Fatal(err)
		}
		if res.Bytes > 450 || res.Evicted < 6 {
			t.Fatalf("sweep = %+v", res)
		}
		if _, err := st.Get(ctx, keys[0]); err != nil {
			t.Fatal("recently used page was evicted")
		}
		if _, err := st.Get(ctx, keys[1]); !errors.Is(err, ErrNotFound) {
			t.Fatal("least recently used page survived")
		}
	})
}

func setClock(st Store, now func() time.Time) {
	switch s := st.(type) {
	case *Memory:
		s.accessed = now
	case *RedisFS:
		s.now = now
	}
}

func TestContractConcurrentWritersSameKey(t *testing.T) {
	forEach(t, func(t *testing.T, st Store) {
		key := k("race")
		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				e := entry(key, fmt.Sprintf("t%d", i%3))
				e.Bodies = map[string][]byte{Identity: []byte(strings.Repeat(fmt.Sprint(i%10), 4096))}
				if err := st.Put(ctx, e); err != nil {
					t.Error(err)
				}
				_, _ = st.Get(ctx, key)
			}(i)
		}
		wg.Wait()
		// آخر كاتب فاز والجسم متسق: 4096 بايت من نفس الرقم (لا خليط من كاتبين)
		body := readBody(t, st, key, Identity)
		if len(body) != 4096 || strings.Count(body, body[:1]) != 4096 {
			t.Fatal("torn body from concurrent writers")
		}
	})
}

// ── خاص بـ redisfs ─────────────────────────────────────────────────────

func redisOnly(t *testing.T) *RedisFS {
	t.Helper()
	url := os.Getenv("BARQ_TEST_REDIS")
	if url == "" {
		t.Skip("BARQ_TEST_REDIS unset")
	}
	return newTestRedisFS(t, url)
}

// معيار قبول المرحلة 4: إعادة تشغيل المحرك لا تفقد الكاش.
func TestRedisFSSurvivesRestart(t *testing.T) {
	r := redisOnly(t)
	key := k("persist")
	_ = r.Put(ctx, entry(key, "home"))
	_, _ = r.BumpTags(ctx, []string{"x"})
	r.Close()

	r2, err := NewRedisFS(os.Getenv("BARQ_TEST_REDIS"), r.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if _, err := r2.Get(ctx, key); err != nil {
		t.Fatalf("page lost across restart: %v", err)
	}
	if readBody(t, r2, key, Identity) == "" {
		t.Fatal("body lost across restart")
	}
	if seq, _ := r2.Seq(ctx); seq != 1 {
		t.Fatalf("seq lost: %d", seq)
	}
}

func TestRedisFSLayoutAndPermissions(t *testing.T) {
	r := redisOnly(t)
	key := k("layout")
	_ = r.Put(ctx, entry(key))
	e, err := r.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(r.dir, key[:2], key+"."+e.BodyID)
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatalf("body not at hashed path: %v", err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Fatalf("body perm = %o", fi.Mode().Perm())
	}
	if _, err := os.Stat(p + ".gz"); err != nil {
		t.Fatal("gzip variant missing")
	}
}

// النسخة المستبدَلة تُحذف من القرص بعد المهلة (هنا فورًا)، والحذف يزيل النسخة الحالية.
func TestRedisFSRetiresReplacedBodies(t *testing.T) {
	r := redisOnly(t)
	r.bodyGrace = 0
	key := k("retire")
	_ = r.Put(ctx, entry(key))
	_ = r.Put(ctx, entry(key))
	files := func() []string {
		names, _ := filepath.Glob(filepath.Join(r.dir, key[:2], key+"*"))
		return names
	}
	e, _ := r.Get(ctx, key)
	want := []string{r.bodyPath(key, e.BodyID, Identity), r.bodyPath(key, e.BodyID, Gzip)}
	if got := files(); !slices.Equal(sorted(got...), sorted(want...)) {
		t.Fatalf("files after replace = %v, want %v", got, want)
	}
	_ = r.Delete(ctx, key)
	if got := files(); len(got) != 0 {
		t.Fatalf("files after delete = %v", got)
	}
}

func TestRedisFSRejectsUnsafeKeys(t *testing.T) {
	r := redisOnly(t)
	for _, bad := range []string{"../../etc/passwd", "ABC", strings.Repeat("g", 64), ""} {
		e := entry(k("x"))
		e.Key = bad
		if err := r.Put(ctx, e); !errors.Is(err, errBadKey) {
			t.Errorf("put key %q = %v", bad, err)
		}
		if _, err := r.Open(ctx, &Entry{Key: bad}, Identity); !errors.Is(err, errBadKey) {
			t.Errorf("open key %q = %v", bad, err)
		}
		if err := r.Delete(ctx, bad); !errors.Is(err, errBadKey) {
			t.Errorf("delete key %q = %v", bad, err)
		}
	}
	e := entry(k("x"))
	e.Bodies["zstd"] = []byte("?")
	if err := r.Put(ctx, e); err == nil {
		t.Fatal("unknown encoding accepted")
	}
	if _, err := r.Open(ctx, &Entry{Key: k("x"), BodyID: "../../../etc/x"}, Identity); !errors.Is(err, errBadKey) {
		t.Fatal("unsafe body id accepted")
	}
	if _, err := r.Open(ctx, &Entry{Key: k("x")}, "zstd"); !errors.Is(err, ErrNotFound) {
		t.Fatal("unknown encoding open should be not found")
	}
}

func TestRedisFSFormatVersionMismatchIsMiss(t *testing.T) {
	r := redisOnly(t)
	key := k("old-format")
	_ = r.Put(ctx, entry(key))
	r.rdb.HSet(ctx, r.pageKey(key), "v", "0")
	if _, err := r.Get(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old format = %v", err)
	}
	// التنسيق التالف يُبلَّغ كخطأ لا كصفحة فارغة
	_ = r.Put(ctx, entry(key))
	r.rdb.HSet(ctx, r.pageKey(key), "tags", "{not json")
	if _, err := r.Get(ctx, key); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("corrupt tags = %v", err)
	}
	for _, field := range []string{"header", "sizes", "status", "rqh"} {
		_ = r.Put(ctx, entry(key))
		r.rdb.HSet(ctx, r.pageKey(key), field, "{bad")
		if _, err := r.Get(ctx, key); err == nil {
			t.Fatalf("corrupt %s accepted", field)
		}
	}
}

func TestRedisFSSweepOrphans(t *testing.T) {
	r := redisOnly(t)
	r.bodyGrace = time.Hour // النسخة المستبدَلة يبقى مؤقتها معلقًا (كأن المحرك أُعيد تشغيله قبله)
	live := k("live")
	_ = r.Put(ctx, entry(live))
	_ = r.Put(ctx, entry(live)) // النسخة الأولى (جسم + gzip) صارت يتيمة

	orphan := k("orphan")
	_ = os.MkdirAll(filepath.Join(r.dir, orphan[:2]), 0o750)
	for _, name := range []string{orphan, orphan + ".gz", orphan + ".0123456789abcdef.br", ".tmp-123"} {
		_ = os.WriteFile(filepath.Join(r.dir, orphan[:2], name), []byte("x"), 0o640)
	}
	foreign := filepath.Join(r.dir, "README")
	_ = os.WriteFile(foreign, []byte("not ours"), 0o640)

	// ملفات حديثة لا تُلمس (قد تكون كتابة جارية)
	if n, _ := r.SweepOrphans(ctx, time.Hour); n != 0 {
		t.Fatalf("young files removed: %d", n)
	}
	r.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	n, err := r.SweepOrphans(ctx, time.Hour)
	if err != nil || n != 6 {
		t.Fatalf("orphans removed = %d, %v", n, err)
	}
	if readBody(t, r, live, Identity) == "" {
		t.Fatal("live body removed")
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Fatal("foreign file removed")
	}
}

func TestRedisFSDown(t *testing.T) {
	r, err := NewRedisFS("redis://127.0.0.1:1/0", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	key := k("x")
	checks := map[string]error{
		"ping":  r.Ping(ctx),
		"put":   r.Put(ctx, entry(key)),
		"del":   r.Delete(ctx, key),
		"sweep": func() error { _, err := r.Sweep(ctx, time.Now(), 1); return err }(),
		"seq":   func() error { _, err := r.Seq(ctx); return err }(),
		"bump":  func() error { _, err := r.BumpTags(ctx, []string{"a"}); return err }(),
		"gens":  func() error { _, err := r.TagGens(ctx, []string{"a"}); return err }(),
		"keys":  func() error { _, err := r.Keys(ctx, "a"); return err }(),
		"get":   func() error { _, err := r.Get(ctx, key); return err }(),
		"bytes": func() error { _, err := r.Bytes(ctx); return err }(),
		"orph": func() error {
			_ = os.MkdirAll(filepath.Join(r.dir, key[:2]), 0o750)
			_ = os.WriteFile(filepath.Join(r.dir, key[:2], key), nil, 0o640)
			r.now = func() time.Time { return time.Now().Add(time.Hour) }
			_, err := r.SweepOrphans(ctx, time.Minute)
			return err
		}(),
	}
	for name, err := range checks {
		if err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("%s with redis down = %v", name, err)
		}
	}
	if _, err := NewRedisFS("not-a-url", t.TempDir()); err == nil {
		t.Fatal("bad url accepted")
	}
	var _ redis.UniversalClient = r.rdb
}

func TestEntryHelpers(t *testing.T) {
	now := time.Now()
	e := &Entry{CreatedAt: now.Add(-30 * time.Second), TTL: time.Minute, Stale: time.Hour, StaleIfError: 2 * time.Hour}
	if !e.Fresh(now) || e.Fresh(now.Add(31*time.Second)) || e.Age(now) != 30*time.Second {
		t.Fatal("freshness helpers wrong")
	}
	if !e.Deadline().Equal(e.CreatedAt.Add(time.Minute + 2*time.Hour)) {
		t.Fatalf("deadline = %v", e.Deadline())
	}
}

func TestContractUsageAndScan(t *testing.T) {
	forEach(t, func(t *testing.T, st Store) {
		if u, err := st.Usage(ctx); err != nil || u.Pages != 0 || u.Bytes != 0 {
			t.Fatalf("empty usage = %+v, %v", u, err)
		}
		var want []string
		for i := range 25 {
			key := k(fmt.Sprint("scan", i))
			want = append(want, key)
			if err := st.Put(ctx, entry(key)); err != nil {
				t.Fatal(err)
			}
		}
		u, err := st.Usage(ctx)
		if err != nil || u.Pages != 25 || u.Bytes <= 0 {
			t.Fatalf("usage = %+v, %v", u, err)
		}
		// المرور كاملًا بدفعات صغيرة يعطي كل المفاتيح (التكرار مسموح في العقد)
		seen := map[string]bool{}
		cursor, rounds := uint64(0), 0
		for {
			keys, next, err := st.Scan(ctx, cursor, 7)
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range keys {
				seen[key] = true
			}
			if cursor = next; cursor == 0 {
				break
			}
			if rounds++; rounds > 100 {
				t.Fatal("scan did not terminate")
			}
		}
		for _, key := range want {
			if !seen[key] {
				t.Fatalf("scan missed %s (saw %d)", key, len(seen))
			}
		}
		if err := st.Delete(ctx, want[0]); err != nil {
			t.Fatal(err)
		}
		if u, _ := st.Usage(ctx); u.Pages != 24 {
			t.Fatalf("pages after delete = %d", u.Pages)
		}
	})
}

func TestContractStatsBuckets(t *testing.T) {
	forEach(t, func(t *testing.T, st Store) {
		step := 5 * time.Minute
		t0 := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
		for _, add := range []struct {
			at     time.Time
			counts map[string]int64
		}{
			{t0, map[string]int64{"hit": 3, "miss": 1}},
			{t0, map[string]int64{"hit": 2, "zero": 0}}, // خانة واحدة تجمع (محركان على مخزن واحد)
			{t0.Add(2 * step), map[string]int64{"stale": 4}},
		} {
			if err := st.AddStats(ctx, add.at, add.counts, time.Hour); err != nil {
				t.Fatal(err)
			}
		}
		got, err := st.StatsRange(ctx, t0.Add(-step+time.Minute), t0.Add(2*step+time.Minute), step)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 4 || !got[0].Start.Equal(t0.Add(-step)) || !got[3].Start.Equal(t0.Add(2*step)) {
			t.Fatalf("buckets = %+v", got)
		}
		if len(got[0].Counts) != 0 || got[1].Counts["hit"] != 5 || got[1].Counts["miss"] != 1 ||
			len(got[2].Counts) != 0 || got[3].Counts["stale"] != 4 {
			t.Fatalf("counts = %+v", got)
		}
		if _, ok := got[1].Counts["zero"]; ok && got[1].Counts["zero"] != 0 {
			t.Fatalf("zero counter = %d", got[1].Counts["zero"])
		}
		if b, err := st.StatsRange(ctx, t0, t0, 0); err != nil || len(b) != 0 {
			t.Fatalf("zero step = %v, %v", b, err)
		}
	})
}

func TestContractTagSizes(t *testing.T) {
	forEach(t, func(t *testing.T, st Store) {
		for i := range 3 {
			if err := st.Put(ctx, entry(k(fmt.Sprint("ts", i)), "big", fmt.Sprint("own", i))); err != nil {
				t.Fatal(err)
			}
		}
		got, err := st.TagSizes(ctx, []string{"big", "own1", "none"})
		if err != nil || len(got) != 3 || got[0] != 3 || got[1] != 1 || got[2] != 0 {
			t.Fatalf("TagSizes = %v, %v", got, err)
		}
		if got, err := st.TagSizes(ctx, nil); err != nil || len(got) != 0 {
			t.Fatalf("empty = %v, %v", got, err)
		}
	})
}
