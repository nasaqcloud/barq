// Package tags يدير الإبطال بالوسوم بأسلوب الأجيال الكسولة (SPEC §5، ADR-002).
package tags

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"barq/engine/internal/lookup"
	"barq/engine/internal/store"
)

// وسوم ضمنية يضيفها المحرك لكل صفحة.
const (
	// Site يُبطل كل الصفحات (POST /purge/all).
	Site = "site"
	// URLPrefix يسبق بصمة الرابط؛ يسمح بـ /purge/url لكل نسخ (variants) الرابط دفعة واحدة.
	URLPrefix = "url:"
	// Warm يحمله ما خُزّن بقاعدة warm_after_purge: الإبطال يجدّده فورًا بدل انتظار أول زائر،
	// ومسحه لا يحتاج إلا هذه المجموعة الصغيرة لا كل صفحات الوسم المُبطَل.
	Warm = ReservedPrefix + "warm"
	// ReservedPrefix بادئة وسوم المحرك الداخلية؛ تُسقط من وسوم المصدر وطلبات purge كي لا تُزوَّر.
	ReservedPrefix = "barq:"
	// scopePrefix يسبق نسخة الوسم المقيَّدة بمضيف الصفحة (ADR-007): barq:@<host>/<tag>.
	scopePrefix = ReservedPrefix + "@"
)

// حدود SPEC §12.
const (
	MaxPerPage = 200
	MaxLen     = 64
)

// Mode طريقة الإبطال.
type Mode string

const (
	// Lazy يرفع جيل الوسم فقط: O(1) مهما كان عدد الصفحات؛ الصفحات تُعامل كمنتهية عند أول lookup.
	Lazy Mode = "lazy"
	// Hard يحذف الصفحات فعليًا عبر فهرس الوسم: O(n)، للحالات الطارئة (خبر خاطئ يجب إزالته الآن).
	Hard Mode = "hard"
)

// Manager واجهة الإبطال فوق المخزن.
type Manager struct {
	st store.Store
}

func New(st store.Store) *Manager { return &Manager{st: st} }

// Parse يفصل قيمة X-Barq-Tags، يزيل التكرار ويطبق الحدود. الوسم الأطول من MaxLen يُسقط.
func Parse(raw string) []string {
	kept, _, _ := ParseReport(raw)
	return kept
}

// ParseReport مثل Parse، ويعيد أيضًا عدد الوسوم الصالحة المُسقطة لتجاوز MaxPerPage، وهل أعلن المصدر اصطلاح
// overflow. اصطلاح Nasaq Cache (docs/api.md): صفحة تتجاوز الحد تُرسَل بـ 199 وسمًا ثم
// overflow (أو <بادئة>:overflow في الشبكة)، وكل purge لـ post:* يحمل overflow معه — فالقصّ معالَج عند المصدر.
// أكثر من MaxPerPage من أي مصدر = قصّ غير معالَج: تعديل عنصر سقط وسمه لا يجدّد الصفحة حتى ينتهي عمرها.
func ParseReport(raw string) (kept []string, dropped int, overflow bool) {
	if raw == "" {
		return nil, 0, false
	}
	return clean(strings.Split(raw, ","), MaxPerPage)
}

// ParseList ينظف قائمة وسوم طلب purge بنفس قواعد Parse لكن بحده هو لا بحد الصفحة: طلب purge
// يحمل حتى 1000 وسم (docs/api.md)، وتمريره عبر Parse كان يقصّه عند 200 بصمت ويرد 200 OK.
func ParseList(items []string, limit int) []string {
	var flat []string // عنصر "a,b" كان يُفصل حين كانت القائمة تُدمج بفاصلة؛ يبقى كذلك
	for _, it := range items {
		flat = append(flat, strings.Split(it, ",")...)
	}
	kept, _, _ := clean(flat, limit)
	return kept
}

func clean(items []string, limit int) (kept []string, dropped int, overflow bool) {
	seen := make(map[string]bool, len(items))
	for _, t := range items {
		t = strings.TrimSpace(t)
		if t == "" || len(t) > MaxLen || strings.HasPrefix(t, ReservedPrefix) || seen[t] {
			continue
		}
		seen[t] = true
		overflow = overflow || IsOverflow(t)
		if len(kept) == limit {
			dropped++
			continue
		}
		kept = append(kept, t)
	}
	return kept, dropped, overflow
}

// IsOverflow صحيح لوسم اصطلاح overflow: overflow أو <بادئة>:overflow.
func IsOverflow(tag string) bool {
	return tag == "overflow" || strings.HasSuffix(tag, ":overflow")
}

// WithImplicit يضيف الوسوم الضمنية (site ووسم الرابط وأي وسم محرك آخر مثل Warm) لوسوم المصدر،
// ثم نسخة مقيَّدة بمضيف الصفحة من كل وسم مصدر ومن site (ADR-007): موقعان على محرك واحد يتشاركان
// الوسم العام post:5، ولكل منهما نسخته المقيَّدة. وسم الرابط وWarm لا يُقيَّدان: الأول مشتق من المضيف
// أصلًا، والثاني فهرس داخلي للمحرك كله. host فارغ = بلا نسخ مقيَّدة.
func WithImplicit(origin []string, host, urlTag string, extra ...string) []string {
	out := slices.Clone(origin)
	for _, t := range append([]string{Site, urlTag}, extra...) {
		if t != "" && !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	if host == "" {
		return out
	}
	scoped := make([]string, 0, len(origin)+1)
	for _, t := range append(slices.Clone(origin), Site) {
		if s := Scoped(host, t); !slices.Contains(scoped, s) {
			scoped = append(scoped, s)
		}
	}
	return append(out, scoped...)
}

// Scoped نسخة الوسم المقيَّدة بمضيف واحد. purge يحمل host يبطل هذه النسخة وحدها، فلا يمس الموقع الآخر.
// البادئة محجوزة: لا المصدر ولا طلب purge يستطيع كتابتها مباشرة.
func Scoped(host, tag string) string {
	return scopePrefix + lookup.NormalizeHost(host) + "/" + tag
}

// Base الوسم الأصلي من نسخته المقيَّدة (barq:@host/post:5 ← post:5)؛ غير المقيَّد كما هو.
func Base(tag string) string {
	if rest, ok := strings.CutPrefix(tag, scopePrefix); ok {
		if _, t, ok := strings.Cut(rest, "/"); ok {
			return t
		}
	}
	return tag
}

// IsSite صحيح لوسم site العام أو نسخته المقيَّدة بمضيف: كلاهما «مسح كل شيء» (للموقع أو للمحرك).
func IsSite(tag string) bool {
	return tag == Site || (strings.HasPrefix(tag, scopePrefix) && strings.HasSuffix(tag, "/"+Site))
}

// ValidHost صحيح لمضيف صالح في حقل host بطلبات purge: اسم نطاق أو IPv4 كما في server_name.
func ValidHost(host string) bool {
	host = lookup.NormalizeHost(host)
	if host == "" || len(host) > 253 {
		return false
	}
	for _, c := range host {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// Invalidated صحيح إن أُبطل أي وسم من وسوم الصفحة بعد لحظة الـ MISS التي وُلدت منها.
// وسمان بجيلين مختلفين: الأعلى يحكم تلقائيًا لأن أي جيل أكبر يكفي.
func (m *Manager) Invalidated(ctx context.Context, e *store.Entry) (bool, error) {
	if len(e.Tags) == 0 {
		return false, nil
	}
	gens, err := m.st.TagGens(ctx, e.Tags)
	if err != nil {
		return false, fmt.Errorf("tag gens: %w", err)
	}
	for _, g := range gens {
		if g > e.Seq {
			return true, nil
		}
	}
	return false, nil
}

// Purge يبطل الوسوم. وسم غير موجود لا أثر له ولا خطأ (SPEC §11).
// يعيد عدد الصفحات المحذوفة فعليًا (دائمًا 0 في Lazy).
func (m *Manager) Purge(ctx context.Context, tagList []string, mode Mode) (int, error) {
	if len(tagList) == 0 {
		return 0, nil
	}
	if _, err := m.st.BumpTags(ctx, tagList); err != nil {
		return 0, fmt.Errorf("bump tags: %w", err)
	}
	if mode != Hard {
		return 0, nil
	}
	deleted := 0
	for _, t := range tagList {
		keys, err := m.st.Keys(ctx, t)
		if err != nil {
			return deleted, fmt.Errorf("keys %s: %w", t, err)
		}
		for _, k := range keys {
			if err := m.st.Delete(ctx, k); err != nil {
				return deleted, fmt.Errorf("delete %s: %w", k, err)
			}
			deleted++
		}
	}
	return deleted, nil
}
