package api

import (
	"sync"
	"time"

	"barq/engine/internal/lookup"
)

// keyGuard حد المفاتيح الجديدة لكل مضيف في الدقيقة (SPEC §12، ADR-009): روابط ببارامترات عشوائية (cache busting)
// تصنع مفتاحًا جديدًا لكل طلب فتملأ المخزن وتقصف المصدر. فوق الحد: BYPASS مؤقت للمفاتيح الجديدة فقط حتى الدقيقة
// التالية؛ الصفحات المخزنة تبقى تُقدَّم. يُعدّ القائد وحده (مفتاح غائب يبدأ توليده)، لا كل طلب ينتظره.
type keyGuard struct {
	mu      sync.Mutex
	minute  int64
	counts  map[string]int
	tripped map[string]bool
}

// allow يعدّ مفتاحًا جديدًا للمضيف. first صحيح عند أول رفض في الدقيقة (للتسجيل مرة واحدة).
func (g *keyGuard) allow(now time.Time, host string, limit int) (ok, first bool) {
	if limit <= 0 {
		return true, false
	}
	host = lookup.NormalizeHost(host)
	g.mu.Lock()
	defer g.mu.Unlock()
	if m := now.Unix() / 60; m != g.minute || g.counts == nil {
		g.minute, g.counts, g.tripped = m, make(map[string]int), make(map[string]bool)
	}
	if g.counts[host] >= limit {
		first = !g.tripped[host]
		g.tripped[host] = true
		return false, first
	}
	g.counts[host]++
	return true, false
}
