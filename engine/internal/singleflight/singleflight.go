// Package singleflight يضمن طلبًا واحدًا للمصدر لكل مفتاح عند MISS (SPEC §5.4):
// أول طالب يصبح «القائد» ويحمل رمزًا، والباقون ينتظرون نتيجته حتى مهلة محددة.
package singleflight

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

// Call طلب جارٍ للمصدر على مفتاح واحد.
type Call struct {
	Key     string
	Token   string
	Meta    any // ما يحتاجه المستدعي عند اكتمال الطلب (سياسة القاعدة، التسلسل...)
	expires time.Time
	done    chan struct{}
	ok      bool // صحيح إن خُزنت نتيجة صالحة؛ يُقرأ بعد إغلاق done فقط
}

// Wait ينتظر اكتمال الطلب حتى timeout. finished=false عند انتهاء المهلة؛ ok يعني أن نتيجة خُزنت.
func (c *Call) Wait(ctx context.Context, timeout time.Duration) (ok, finished bool) {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-c.done:
		return c.ok, true
	case <-t.C:
		return false, false
	case <-ctx.Done():
		return false, false
	}
}

// Group سجل الطلبات الجارية. آمن للاستخدام المتزامن.
type Group struct {
	mu    sync.Mutex
	calls map[string]*Call // key → الطلب الجاري
	ttl   time.Duration
}

// New ttl: عمر القفل؛ بعده يُعتبر القائد ميتًا (انقطع دون إبلاغ) ويحق لغيره القيادة.
func New(ttl time.Duration) *Group {
	return &Group{calls: make(map[string]*Call), ttl: ttl}
}

// Acquire يعيد الطلب الجاري على المفتاح إن وُجد (leader=false)، أو ينشئ واحدًا جديدًا
// برمز جديد ويجعل المستدعي قائده (leader=true).
func (g *Group) Acquire(now time.Time, key string, meta any) (call *Call, leader bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if c, ok := g.calls[key]; ok {
		if now.Before(c.expires) {
			return c, false
		}
		g.finish(c, false) // قائد انقطع: نحرر منتظريه ونعطي القيادة للجديد
	}
	if len(g.calls) >= 1024 {
		g.sweep(now)
	}
	c := &Call{Key: key, Token: newToken(), Meta: meta, expires: now.Add(g.ttl), done: make(chan struct{})}
	g.calls[key] = c
	return c, true
}

// Running يعيد الطلب الجاري الحي على المفتاح، إن وُجد.
func (g *Group) Running(now time.Time, key string) (*Call, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	c, ok := g.calls[key]
	if !ok || !now.Before(c.expires) {
		return nil, false
	}
	return c, true
}

// Lookup يتحقق أن الرمز هو رمز الطلب الجاري الحي لهذا المفتاح، دون إنهائه.
// لا تخزين بلا رمز صادر من المحرك لهذا المفتاح (يمنع تسميم الكاش بطلب store مزوَّر).
func (g *Group) Lookup(now time.Time, key, token string) (*Call, bool) {
	c, ok := g.Running(now, key)
	if !ok || c.Token != token {
		return nil, false
	}
	return c, true
}

// Done ينهي الطلب ويوقظ المنتظرين. ok=true إن خُزنت نتيجة يمكنهم تقديمها.
// استدعاء Done لطلب انتهى أو استُبدل لا أثر له.
func (g *Group) Done(c *Call, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if cur, exists := g.calls[c.Key]; exists && cur == c {
		g.finish(c, ok)
	}
}

// Len عدد الطلبات الجارية (للإحصاء والاختبار).
func (g *Group) Len() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.calls)
}

// finish يُستدعى والقفل مأخوذ.
func (g *Group) finish(c *Call, ok bool) {
	delete(g.calls, c.Key)
	c.ok = ok
	close(c.done)
}

func (g *Group) sweep(now time.Time) {
	for _, c := range g.calls {
		if !now.Before(c.expires) {
			g.finish(c, false)
		}
	}
}

func newToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// بلا مصدر عشوائية لا يمكن إصدار رموز آمنة؛ الاستمرار أخطر من التوقف
		panic("barq: crypto/rand unavailable: " + err.Error())
	}
	return hex.EncodeToString(b)
}
