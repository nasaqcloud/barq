package tags

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"barq/engine/internal/store"
)

var ctx = context.Background()

var body = map[string][]byte{store.Identity: []byte("x")}

// put يخزن صفحة وُلدت عند التسلسل الحالي — كما يفعل المحرك عند الـ MISS.
func put(t *testing.T, st *store.Memory, key string, tagList ...string) *store.Entry {
	t.Helper()
	seq, _ := st.Seq(ctx)
	e := &store.Entry{Key: key, Tags: tagList, Seq: seq, Bodies: body}
	if err := st.Put(ctx, e); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestLazyPurgeInvalidatesOnlyTaggedPages(t *testing.T) {
	st := store.NewMemory()
	m := New(st)
	article := put(t, st, "a", "post:1", "home", Site)
	other := put(t, st, "b", "post:2", Site)

	if inv, _ := m.Invalidated(ctx, article); inv {
		t.Fatal("fresh page reported invalidated")
	}
	n, err := m.Purge(ctx, []string{"post:1"}, Lazy)
	if err != nil || n != 0 {
		t.Fatalf("lazy purge = %d, %v", n, err)
	}
	if inv, _ := m.Invalidated(ctx, article); !inv {
		t.Fatal("purged tag did not invalidate page")
	}
	if inv, _ := m.Invalidated(ctx, other); inv {
		t.Fatal("unrelated page invalidated")
	}
	// lazy لا يحذف شيئًا
	if _, err := st.Get(ctx, "a"); err != nil {
		t.Fatal("lazy purge deleted the entry")
	}

	// صفحة جديدة بعد الإبطال طازجة
	renewed := put(t, st, "a", "post:1", "home", Site)
	if inv, _ := m.Invalidated(ctx, renewed); inv {
		t.Fatal("page stored after purge should be fresh")
	}
	// purge/all
	_, _ = m.Purge(ctx, []string{Site}, Lazy)
	if inv, _ := m.Invalidated(ctx, other); !inv {
		t.Fatal("site purge missed a page")
	}
}

// السباق الذي يحله ADR-002: إبطال أثناء توليد المصدر للصفحة.
func TestPurgeDuringOriginRenderIsNotLost(t *testing.T) {
	st := store.NewMemory()
	m := New(st)
	seqAtMiss, _ := st.Seq(ctx)                   // MISS: المصدر بدأ يولّد المحتوى القديم
	_, _ = m.Purge(ctx, []string{"post:1"}, Lazy) // نُشر تعديل أثناء التوليد
	e := &store.Entry{Key: "a", Tags: []string{"post:1"}, Seq: seqAtMiss, Bodies: body}
	_ = st.Put(ctx, e) // وصل الرد القديم للتخزين بعد الإبطال
	if inv, _ := m.Invalidated(ctx, e); !inv {
		t.Fatal("content rendered before the purge was accepted as fresh")
	}
}

func TestHardPurgeDeletes(t *testing.T) {
	st := store.NewMemory()
	m := New(st)
	put(t, st, "a", "post:1")
	put(t, st, "b", "post:1", "home")
	put(t, st, "c", "home")

	n, err := m.Purge(ctx, []string{"post:1"}, Hard)
	if err != nil || n != 2 {
		t.Fatalf("hard purge = %d, %v", n, err)
	}
	for _, k := range []string{"a", "b"} {
		if _, err := st.Get(ctx, k); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s survived hard purge", k)
		}
	}
	if _, err := st.Get(ctx, "c"); err != nil {
		t.Fatal("hard purge deleted an unrelated page")
	}
}

func TestPurgeEdgeCases(t *testing.T) {
	m := New(store.NewMemory())
	if n, err := m.Purge(ctx, nil, Hard); n != 0 || err != nil {
		t.Fatal("empty purge should be a no-op")
	}
	if _, err := m.Purge(ctx, []string{"never-seen"}, Lazy); err != nil {
		t.Fatalf("unknown tag purge errored: %v", err)
	}
	if inv, err := m.Invalidated(ctx, &store.Entry{}); inv || err != nil {
		t.Fatal("untagged entry can't be invalidated")
	}
}

func TestParseAndImplicit(t *testing.T) {
	long := strings.Repeat("x", MaxLen+1)
	if got := Parse(" post:1 ,,home," + long + ",post:1"); strings.Join(got, ",") != "post:1,home" {
		t.Fatalf("Parse = %v", got)
	}
	var many []string
	for i := 0; i < 300; i++ {
		many = append(many, fmt.Sprintf("t%d", i))
	}
	if len(Parse(strings.Join(many, ","))) != MaxPerPage {
		t.Fatal("tag cap not applied")
	}
	if Parse("") != nil {
		t.Fatal("empty header should give nil")
	}
	got := WithImplicit([]string{"post:1", Site}, "", "url:abc")
	if strings.Join(got, ",") != "post:1,site,url:abc" {
		t.Fatalf("WithImplicit = %v", got)
	}
	if strings.Join(WithImplicit(nil, "", ""), ",") != "site" {
		t.Fatal("site tag must always be present")
	}
	if got := WithImplicit([]string{"home"}, "", "url:abc", Warm); strings.Join(got, ",") != "home,site,url:abc,barq:warm" {
		t.Fatalf("WithImplicit with warm = %v", got)
	}
	// مع المضيف: نسخة مقيَّدة من كل وسم مصدر ومن site، لا من وسم الرابط ولا Warm (ADR-007)
	got = WithImplicit([]string{"post:1", "home"}, "News.Example.", "url:abc", Warm)
	want := "post:1,home,site,url:abc,barq:warm,barq:@news.example/post:1,barq:@news.example/home,barq:@news.example/site"
	if strings.Join(got, ",") != want {
		t.Fatalf("WithImplicit scoped = %v", got)
	}
	// النسخة المقيَّدة محجوزة: المصدر لا يستطيع وسم صفحته بنطاق موقع آخر
	if got := Parse("post:1," + Scoped("other.example", "post:1")); strings.Join(got, ",") != "post:1" {
		t.Fatalf("scoped tag from origin not dropped: %v", got)
	}
	// وسوم المحرك المحجوزة لا تأتي من المصدر (ولا من طلب purge)
	if got := Parse("home," + Warm + ",barq:x"); strings.Join(got, ",") != "home" {
		t.Fatalf("reserved tags not dropped: %v", got)
	}
}

// failing يحاكي تعطل المخزن.
type failing struct {
	*store.Memory
	bump, gens, keys, del bool
}

var errDown = errors.New("down")

func (f *failing) BumpTags(c context.Context, t []string) (uint64, error) {
	if f.bump {
		return 0, errDown
	}
	return f.Memory.BumpTags(c, t)
}
func (f *failing) TagGens(c context.Context, t []string) ([]uint64, error) {
	if f.gens {
		return nil, errDown
	}
	return f.Memory.TagGens(c, t)
}
func (f *failing) Keys(c context.Context, t string) ([]string, error) {
	if f.keys {
		return nil, errDown
	}
	return f.Memory.Keys(c, t)
}
func (f *failing) Delete(c context.Context, k string) error {
	if f.del {
		return errDown
	}
	return f.Memory.Delete(c, k)
}

func TestStoreErrorsPropagate(t *testing.T) {
	for name, f := range map[string]*failing{
		"bump": {bump: true}, "keys": {keys: true}, "delete": {del: true},
	} {
		f.Memory = store.NewMemory()
		_ = f.Memory.Put(ctx, &store.Entry{Key: "a", Tags: []string{"t"}, Bodies: body})
		if _, err := New(f).Purge(ctx, []string{"t"}, Hard); !errors.Is(err, errDown) {
			t.Errorf("%s: error not propagated: %v", name, err)
		}
	}
	f := &failing{Memory: store.NewMemory(), gens: true}
	if _, err := New(f).Invalidated(ctx, &store.Entry{Tags: []string{"t"}}); !errors.Is(err, errDown) {
		t.Fatalf("gens error not propagated: %v", err)
	}
}

// معيار قبول المرحلة 3 (SPEC §10): purge وسم يمس 100,000 صفحة في أقل من 50ms،
// وكل الصفحات الحاملة له تصبح مُبطَلة.
func TestPurgePerformance100k(t *testing.T) {
	st := store.NewMemory()
	m := New(st)
	const pages = 100_000
	entries := make([]*store.Entry, pages)
	for i := range entries {
		entries[i] = &store.Entry{Key: fmt.Sprint(i), Tags: []string{"home", fmt.Sprintf("post:%d", i), Site}, Bodies: body}
		_ = st.Put(ctx, entries[i])
	}

	start := time.Now()
	if _, err := m.Purge(ctx, []string{"home"}, Lazy); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	if elapsed > 50*time.Millisecond {
		t.Fatalf("lazy purge of %d pages took %v (limit 50ms)", pages, elapsed)
	}
	t.Logf("lazy purge of %d pages: %v", pages, elapsed)

	for _, i := range []int{0, 1, pages / 2, pages - 1} {
		if inv, _ := m.Invalidated(ctx, entries[i]); !inv {
			t.Fatalf("page %d not invalidated", i)
		}
	}
}

func BenchmarkInvalidated(b *testing.B) {
	st := store.NewMemory()
	m := New(st)
	e := &store.Entry{Key: "a", Tags: []string{"post:1", "term:category:5", "author:7", "home", Site, "url:x"}, Bodies: body}
	_ = st.Put(ctx, e)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = m.Invalidated(ctx, e)
	}
}

func TestHostScopedPurgeLeavesOtherSite(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemory()
	m := New(st)
	a := put(t, st, "a", WithImplicit([]string{"post:5"}, "a.example", "")...)
	b := put(t, st, "b", WithImplicit([]string{"post:5"}, "b.example", "")...)

	// موقع a يبطل post:5 الخاص به فقط
	if _, err := m.Purge(ctx, []string{Scoped("A.example", "post:5")}, Lazy); err != nil {
		t.Fatal(err)
	}
	if inv, _ := m.Invalidated(ctx, a); !inv {
		t.Fatal("scoped purge did not invalidate its own site")
	}
	if inv, _ := m.Invalidated(ctx, b); inv {
		t.Fatal("scoped purge leaked to the other site")
	}
	// الوسم العام (purge بلا host) يبقى يشمل الموقعين كما كان
	if _, err := m.Purge(ctx, []string{"post:5"}, Lazy); err != nil {
		t.Fatal(err)
	}
	if inv, _ := m.Invalidated(ctx, b); !inv {
		t.Fatal("unscoped purge must still reach every site")
	}
	// hard المقيَّد يحذف صفحات موقعه فقط
	c := put(t, st, "c", WithImplicit([]string{"term:3"}, "a.example", "")...)
	d := put(t, st, "d", WithImplicit([]string{"term:3"}, "b.example", "")...)
	n, err := m.Purge(ctx, []string{Scoped("b.example", Site)}, Hard)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 { // b و d
		t.Fatalf("hard scoped site purge deleted %d pages, want 2", n)
	}
	if _, err := st.Get(ctx, c.Key); err != nil {
		t.Fatal("other site's page deleted by scoped hard purge")
	}
	if _, err := st.Get(ctx, d.Key); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("own page survived scoped hard purge")
	}
}

func TestScopedHelpers(t *testing.T) {
	for in, want := range map[string]string{Scoped("A.example", "post:5"): "post:5", "post:5": "post:5", "barq:@broken": "barq:@broken", Warm: Warm} {
		if got := Base(in); got != want {
			t.Errorf("Base(%q) = %q, want %q", in, got, want)
		}
	}
	if !IsSite(Site) || !IsSite(Scoped("x.example", Site)) || IsSite("post:1") || IsSite("mysite") {
		t.Fatal("IsSite")
	}
	for h, ok := range map[string]bool{"example.com": true, "Example.COM.": true, "10.0.0.1": true, "localhost": true,
		"": false, "a/b": false, "a b": false, "a:80": false, strings.Repeat("a", 254): false} {
		if ValidHost(h) != ok {
			t.Errorf("ValidHost(%q) = %v", h, !ok)
		}
	}
}

func TestParseReportOverflowConvention(t *testing.T) {
	var many []string
	for i := 0; i < 250; i++ {
		many = append(many, fmt.Sprintf("post:%d", i))
	}
	// مصدر بلا معالجة: 250 وسمًا → 200 تبقى و50 تُسقط، بلا overflow
	kept, dropped, overflow := ParseReport(strings.Join(many, ","))
	if len(kept) != MaxPerPage || dropped != 50 || overflow {
		t.Fatalf("unhandled: kept=%d dropped=%d overflow=%v", len(kept), dropped, overflow)
	}
	// Nasaq Cache: 199 وسمًا ثم overflow — لا شيء يسقط
	handled := append(slices.Clone(many[:199]), "overflow")
	kept, dropped, overflow = ParseReport(strings.Join(handled, ","))
	if len(kept) != MaxPerPage || dropped != 0 || !overflow {
		t.Fatalf("handled: kept=%d dropped=%d overflow=%v", len(kept), dropped, overflow)
	}
	// صيغة الشبكة b<id>:overflow
	if _, _, overflow = ParseReport("b3:home,b3:post:1,b3:overflow"); !overflow {
		t.Fatal("network overflow tag not recognised")
	}
	// المكرر والطويل والمحجوز لا يُعدّ مُسقطًا
	_, dropped, _ = ParseReport("a,a,barq:x," + strings.Repeat("z", MaxLen+1))
	if dropped != 0 {
		t.Fatalf("invalid tags counted as dropped: %d", dropped)
	}
	if IsOverflow("post:overflowing") || !IsOverflow("overflow") {
		t.Fatal("IsOverflow")
	}
}
