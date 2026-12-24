package serve

import "sync/atomic"

// Stats عدّادات مسار serve. قرارات الكاش نفسها تُعدّ حيث تُتخذ (barq_requests_total في
// engine/internal/api)، فلا نظام مقاييس ثانٍ هنا — هذه عدّادات ما يخص هذه الطبقة وحدها.
type Stats struct {
	Requests    atomic.Uint64 // طلبات الزائر التي دخلت المعالج
	Served      atomic.Uint64 // قُدِّمت من الكاش (HIT/STALE/STALE-ERROR)
	Passthrough atomic.Uint64 // مُرِّرت للمصدر بلا كاش (BYPASS، مفتاح طوارئ، دومين غير مفعَّل)
	NotEnabled  atomic.Uint64 // دومين خارج engine.serve_hosts وصل المستمع
	KillSwitch  atomic.Uint64 // طلبات مرّت ومفتاح الطوارئ مرفوع
	StaleError  atomic.Uint64 // نسخة قديمة قُدِّمت لأن المصدر فشل
	OriginError atomic.Uint64 // تعذّر الوصول للمصدر أو مهلته

	Stored        atomic.Uint64 // 201 من /_barq/store
	Released      atomic.Uint64 // 204: رمز حُرِّر بلا تخزين
	Uncacheable   atomic.Uint64 // 422: المحرك رفض التخزين (متوقع)
	StoreRejected atomic.Uint64 // أي رد آخر من /_barq/store (يستحق التسجيل)
	Panics        atomic.Uint64 // panic التُقط وخُدِم الزائر من المصدر
}

// Counters لقطة قابلة للقراءة من /metrics (engine/internal/api/metrics.go).
type Counters struct {
	Requests, Served, Passthrough, NotEnabled, KillSwitch, StaleError, OriginError uint64
	Stored, Released, Uncacheable, StoreRejected, Panics                           uint64
}

// Snapshot يعيد العدّادات الحالية.
func (h *Handler) Snapshot() Counters {
	s := &h.stats
	return Counters{
		Requests: s.Requests.Load(), Served: s.Served.Load(), Passthrough: s.Passthrough.Load(),
		NotEnabled: s.NotEnabled.Load(), KillSwitch: s.KillSwitch.Load(), StaleError: s.StaleError.Load(),
		OriginError: s.OriginError.Load(), Stored: s.Stored.Load(), Released: s.Released.Load(),
		Uncacheable: s.Uncacheable.Load(), StoreRejected: s.StoreRejected.Load(), Panics: s.Panics.Load(),
	}
}
