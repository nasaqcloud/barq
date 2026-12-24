package store

import (
	"os"
	"strings"
	"testing"
	"time"
)

// Redis مستقل بسياسة noeviction (ADR-011) يرفض الكتابة حين يمتلئ. المخزن الممتلئ لا يجوز أن يوقف القراءة
// ولا الإبطال: الأولى تعطّل الكاش كله، والثاني يُبقي محتوى محذوفًا أمام الزوار.
func fullRedis(t *testing.T) *RedisFS {
	t.Helper()
	url := os.Getenv("BARQ_TEST_REDIS")
	if url == "" {
		t.Skip("BARQ_TEST_REDIS unset")
	}
	r := newTestRedisFS(t, url)
	t.Cleanup(func() {
		r.rdb.ConfigSet(ctx, "maxmemory", "0")
		r.rdb.FlushDB(ctx)
	})
	if err := r.rdb.ConfigSet(ctx, "maxmemory-policy", "noeviction").Err(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for i := range 600 {
		e := entry(strings.Repeat("0", 61)+string("0123456789abcdef"[i/256])+string("0123456789abcdef"[i/16%16])+string("0123456789abcdef"[i%16]), "body", "post:1", "site")
		e.CreatedAt = now
		if err := r.Put(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	// الحد تحت المستعمل الآن: كل كتابة جديدة مرفوضة حتى يُخلى شيء
	info, err := r.rdb.Info(ctx, "memory").Result()
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(info, "used_memory:")
	used, _, _ := strings.Cut(rest, "\r\n")
	if err := r.rdb.ConfigSet(ctx, "maxmemory", used).Err(); err != nil {
		t.Fatal(err)
	}
	// تأكيد الامتلاء بكتابة خارج المخزن
	if err := r.rdb.Set(ctx, "filler", strings.Repeat("x", 64<<10), 0).Err(); err == nil {
		if err = r.rdb.Set(ctx, "filler2", "x", 0).Err(); err == nil {
			t.Fatal("test redis is not full")
		}
	}
	return r
}

func TestFullStoreStillServes(t *testing.T) {
	r := fullRedis(t)
	if _, err := r.Get(ctx, strings.Repeat("0", 64)); err != nil {
		t.Fatalf("read from a full store: %v", err)
	}
}

func TestFullStoreStillPurges(t *testing.T) {
	r := fullRedis(t)
	if _, err := r.BumpTags(ctx, []string{"post:1"}); err != nil {
		t.Fatalf("purge on a full store: %v", err)
	}
	if g, err := r.TagGens(ctx, []string{"post:1"}); err != nil || g[0] == 0 {
		t.Fatalf("generation after purge = %v, %v", g, err)
	}
}

// التخزين عند الامتلاء يُخلي الأقدم بدل أن يتجاوز الحد إلى ما لا نهاية.
func TestFullStoreEvictsOnPut(t *testing.T) {
	r := fullRedis(t)
	before, _ := r.Usage(ctx)
	e := entry(strings.Repeat("f", 64), "new", "post:2", "site")
	e.CreatedAt = time.Now()
	if err := r.Put(ctx, e); err != nil {
		t.Fatalf("put on a full store: %v", err)
	}
	after, _ := r.Usage(ctx)
	if after.Pages >= before.Pages {
		t.Fatalf("pages %d -> %d: nothing was evicted", before.Pages, after.Pages)
	}
	if _, err := r.Get(ctx, e.Key); err != nil {
		t.Fatalf("new page missing: %v", err)
	}
}

// التنظيف الدوري يُخلي قبل الامتلاء، ولا يُفرغ الكاش كله حين تكون الذاكرة لغيرنا.
func TestRelieveMemory(t *testing.T) {
	r := fullRedis(t)
	before, _ := r.Usage(ctx)
	n, err := r.RelieveMemory(ctx)
	if err != nil || n == 0 || int64(n) > before.Pages/5 {
		t.Fatalf("evicted %d of %d, %v", n, before.Pages, err)
	}
	if err := r.rdb.ConfigSet(ctx, "maxmemory", "0").Err(); err != nil {
		t.Fatal(err)
	}
	if n, err := r.RelieveMemory(ctx); n != 0 || err != nil {
		t.Fatalf("no limit: evicted %d, %v", n, err)
	}
}

func TestEvictionPolicyWarning(t *testing.T) {
	r := fullRedis(t)
	for policy, warn := range map[string]bool{"noeviction": false, "allkeys-lru": true, "volatile-lru": false} {
		// حد واسع: allkeys-lru مع مخزن ممتلئ يبدأ الطرد فعلًا
		r.rdb.ConfigSet(ctx, "maxmemory", "1gb")
		if err := r.rdb.ConfigSet(ctx, "maxmemory-policy", policy).Err(); err != nil {
			t.Fatal(err)
		}
		if got := r.Warning(ctx); (got != "") != warn {
			t.Errorf("%s: warning = %q", policy, got)
		}
	}
	r.rdb.ConfigSet(ctx, "maxmemory-policy", "noeviction")
}
