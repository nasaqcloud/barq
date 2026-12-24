// Package store يعرّف واجهة التخزين وتطبيقاتها (SPEC §4.3).
// لا أحد خارج هذه الحزمة يتكلم مع Redis أو القرص مباشرة.
package store

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"
)

// ErrNotFound يُعاد من Get وOpen عند غياب المفتاح أو الجسم.
var ErrNotFound = errors.New("store: not found")

// ترميزات الجسم المخزنة. Identity إلزامي؛ الباقي ضغط مسبق اختياري (SPEC §4.3).
const (
	Identity = "identity"
	Gzip     = "gzip"
	Brotli   = "br"
)

// Entry صفحة مخزنة. تُعامل كقيمة ثابتة بعد Put: لا تعدّلها بعد تسليمها للمخزن.
type Entry struct {
	Key          string
	Status       int
	Header       http.Header // هيدرات الرد بعد التنقية (بلا Set-Cookie ولا hop-by-hop)
	Tags         []string
	ETag         string
	CreatedAt    time.Time
	TTL          time.Duration // مدة الطزاجة
	Stale        time.Duration // مدة السماح بالنسخة القديمة بعد TTL
	StaleIfError time.Duration // مدة الاحتفاظ لتقديمها عند تعطل المصدر
	// Seq قيمة التسلسل العام لحظة الـ MISS (قبل طلب المصدر). الصفحة مُبطَلة إن كان
	// جيل أي وسم من وسومها أكبر منه (ADR-002).
	Seq uint64

	// ما يلزم لإعادة طلب الصفحة من المصدر في التجديد الخلفي (SPEC §5.4): المضيف والمسار مع
	// الاستعلام كما وصلا، وهيدرات الـ variant فقط (User-Agent، Accept-Language) — بلا كوكيز أبدًا.
	Host      string
	URI       string
	ReqHeader http.Header

	// Includes مواضع الأجزاء الديناميكية في جسم Identity (المرحلة 7، ADR-006)، مرتبة وغير متداخلة.
	// صفحة بأجزاء تُخزَّن بلا ضغط مسبق: المحرك يجمّعها عند كل تقديم.
	Includes []Include

	// Bodies مدخل Put فقط: ترميز → بايتات. Identity إلزامي.
	Bodies map[string][]byte
	// Sizes يملؤه المخزن: الترميزات المتوفرة وأحجامها. الأجسام تُقرأ بـ Open لا تُحمَّل مع Get.
	Sizes map[string]int64
	// BodyID يملؤه المخزن في Put: نسخة الأجسام التي تصفها هذه الـ metadata. Open يقرأ هذه النسخة
	// بعينها، فطلب قرأ metadata ثم استُبدلت الصفحة قبل فتح الجسم يقدّم جسم نسخته لا جسم البديلة
	// (وإلا خرج جسم جديد بـ ETag وContent-Length القديمين). "" = مدخل أقدم من هذا الحقل.
	BodyID string
}

// Include جزء ديناميكي في الصفحة: [Start, End) محتواه وقت توليد الصفحة (يبقى احتياطيًا إن تعذّر
// جلب الجزء)، وSrc رابطه الداخلي، وTTL مدة طزاجته المعلنة في العلامة.
type Include struct {
	Start int    `json:"s"`
	End   int    `json:"e"`
	Src   string `json:"src"`
	TTL   int    `json:"ttl"`
}

// Age عمر النسخة عند اللحظة now.
func (e *Entry) Age(now time.Time) time.Duration { return now.Sub(e.CreatedAt) }

// Fresh صحيح ما دام العمر أقل من TTL.
func (e *Entry) Fresh(now time.Time) bool { return e.Age(now) < e.TTL }

// Deadline لحظة انتهاء فائدة الصفحة كليًا: بعدها يحذفها عامل التنظيف.
func (e *Entry) Deadline() time.Time {
	keep := max(e.Stale, e.StaleIfError)
	return e.CreatedAt.Add(e.TTL + keep)
}

// TotalSize مجموع أحجام كل الترميزات.
func (e *Entry) TotalSize() int64 {
	var n int64
	for _, s := range e.Sizes {
		n += s
	}
	return n
}

// SweepResult ما أنجزه عامل التنظيف.
type SweepResult struct {
	Expired int   // صفحات تجاوزت Deadline
	Evicted int   // صفحات أُخرجت لتجاوز الحجم (LRU تقريبي)
	Bytes   int64 // الحجم الكلي بعد التنظيف
}

// Store واجهة التخزين. كل التطبيقات آمنة للاستخدام المتزامن.
type Store interface {
	// Get يعيد metadata الصفحة (بلا أجسام) ويحدّث وقت آخر وصول لها.
	Get(ctx context.Context, key string) (*Entry, error)
	// Open يفتح جسم الصفحة بترميز محدد للبث المباشر إلى الرد: جسم النسخة e (e.Key وe.BodyID) كما
	// أعادها Get. النسخة السابقة تبقى قابلة للفتح مهلة قصيرة بعد استبدالها؛ بعدها ErrNotFound.
	Open(ctx context.Context, e *Entry, encoding string) (io.ReadCloser, error)
	// Put يخزن الصفحة ويستبدل أي نسخة سابقة (آخر كاتب يفوز، بلا ملفات تالفة).
	Put(ctx context.Context, e *Entry) error
	Delete(ctx context.Context, key string) error
	// Keys مفاتيح الصفحات الحاملة للوسم (للإبطال القسري والإحصاء).
	Keys(ctx context.Context, tag string) ([]string, error)

	// Seq القيمة الحالية للتسلسل العام للإبطال.
	Seq(ctx context.Context) (uint64, error)
	// BumpTags يزيد التسلسل العام بواحد ويجعله جيل كل وسم من الوسوم، ويعيد القيمة الجديدة.
	// عملية واحدة بغض النظر عن عدد الصفحات الحاملة للوسوم (الإبطال الكسول، SPEC §5.3).
	BumpTags(ctx context.Context, tags []string) (uint64, error)
	// TagGens أجيال الوسوم بنفس ترتيبها؛ وسم لم يُبطَل قط جيله 0.
	TagGens(ctx context.Context, tags []string) ([]uint64, error)

	// Sweep يحذف الصفحات المنتهية، ثم يُخرج الأقل استخدامًا حتى ينزل الحجم تحت 90% من maxBytes.
	Sweep(ctx context.Context, now time.Time, maxBytes int64) (SweepResult, error)
	// Ping يفحص اتصال المخزن (لـ /health).
	Ping(ctx context.Context) error

	// TagSizes عدد الصفحات الحاملة لكل وسم بنفس ترتيبها (O(1) لكل وسم؛ لتحذير التضخم، SPEC §12).
	TagSizes(ctx context.Context, tags []string) ([]int64, error)
	// Usage عدد الصفحات المخزنة وحجم أجسامها (لـ /stats و/metrics).
	Usage(ctx context.Context) (Usage, error)
	// Scan يمر على مفاتيح الصفحات دفعة دفعة: cursor 0 يبدأ، وnext 0 يعني النهاية. قد يعيد مفتاحًا مرتين
	// أو يفوّت ما أُضيف أثناء المرور (كـ SCAN في Redis)؛ للإدارة لا للقرار.
	Scan(ctx context.Context, cursor uint64, count int) (keys []string, next uint64, err error)
	// AddStats يجمع عدّادات إلى خانة زمنية تبدأ عند bucket وتُحذف بعد ttl. محركات تشترك في مخزن واحد تجمع
	// في الخانة نفسها.
	AddStats(ctx context.Context, bucket time.Time, counts map[string]int64, ttl time.Duration) error
	// StatsRange خانات من from إلى to (شاملة) بخطوة step، بالترتيب؛ الخانة الغائبة بعدّادات فارغة.
	StatsRange(ctx context.Context, from, to time.Time, step time.Duration) ([]StatsBucket, error)
}

// Usage حجم التخزين.
type Usage struct {
	Pages int64
	Bytes int64
}

// StatsBucket عدّادات خانة زمنية واحدة.
type StatsBucket struct {
	Start  time.Time
	Counts map[string]int64
}

// bucketTimes لحظات بدء الخانات من from إلى to بخطوة step (from مقرَّب لأسفل إلى مضاعف step).
func bucketTimes(from, to time.Time, step time.Duration) []time.Time {
	if step <= 0 {
		return nil
	}
	var out []time.Time
	for t := from.Truncate(step); !t.After(to); t = t.Add(step) {
		out = append(out, t)
	}
	return out
}
