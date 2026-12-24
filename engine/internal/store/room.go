package store

import (
	"context"
	"strconv"
	"strings"
)

// ذاكرة Redis (ADR-011). برق يحتاج سياسة لا تطرد مفاتيحه من نفسها: طرد جيل وسم يُحيي صفحات أُبطلت، وطرد التسلسل
// يُسقط الكاش كله. مع noeviction يرفض Redis الكتابة حين يمتلئ، فالمحرك هو من يُخلي: الأقدم وصولًا أولًا، بفهارسه.

const (
	roomBatch      = 200 // صفحات تُخرج في كل محاولة
	putRoomTries   = 1
	purgeRoomTries = 10

	// RelieveMemory: يبدأ فوق highWater وينتهي تحت lowWater، ولا يُخرج في المرة الواحدة أكثر من خُمس الصفحات —
	// الذاكرة قد يشغلها غيرنا في Redis مشترك، فلا نُفرغ الكاش كله لأجله.
	highWater = 0.90
	lowWater  = 0.80
)

func isFull(err error) bool {
	return err != nil && strings.Contains(err.Error(), "OOM command not allowed")
}

// withRoom ينفّذ كتابة، وإن رفضها Redis الممتلئ يُخرج الأقدم ويعيد، حتى tries مرات.
func (r *RedisFS) withRoom(ctx context.Context, tries int, write func() error) error {
	err := write()
	for ; tries > 0 && isFull(err); tries-- {
		n, everr := r.evictOldest(ctx, roomBatch)
		if everr != nil || n == 0 {
			return err
		}
		err = write()
	}
	return err
}

// evictOldest يحذف أقدم n صفحة وصولًا (الحذف مسموح في Redis الممتلئ).
func (r *RedisFS) evictOldest(ctx context.Context, n int) (int, error) {
	keys, err := r.rdb.ZRange(ctx, r.k("lru"), 0, int64(n-1)).Result()
	if err != nil {
		return 0, err
	}
	for i, k := range keys {
		if _, err := r.del(ctx, k); err != nil {
			return i, err
		}
	}
	return len(keys), nil
}

type memoryInfo struct {
	used, max int64
	policy    string
}

func (r *RedisFS) memory(ctx context.Context) (memoryInfo, error) {
	raw, err := r.rdb.Info(ctx, "memory").Result()
	if err != nil {
		return memoryInfo{}, err
	}
	var m memoryInfo
	for _, line := range strings.Split(raw, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), ":")
		switch k {
		case "used_memory":
			m.used, _ = strconv.ParseInt(v, 10, 64)
		case "maxmemory":
			m.max, _ = strconv.ParseInt(v, 10, 64)
		case "maxmemory_policy":
			m.policy = v
		}
	}
	return m, nil
}

// RelieveMemory يُخرج الأقدم حين يقترب Redis من حده، قبل أن يبدأ برفض الكتابة. يعيد عدد الصفحات المُخرجة.
func (r *RedisFS) RelieveMemory(ctx context.Context) (int, error) {
	m, err := r.memory(ctx)
	if err != nil || m.max <= 0 || float64(m.used) < highWater*float64(m.max) {
		return 0, err
	}
	total, err := r.rdb.ZCard(ctx, r.k("lru")).Result()
	if err != nil {
		return 0, err
	}
	evicted := 0
	for limit := max(int(total)/5, 1); evicted < limit; {
		n, err := r.evictOldest(ctx, min(roomBatch, limit-evicted))
		evicted += n
		if err != nil || n == 0 {
			return evicted, err
		}
		if m, err = r.memory(ctx); err != nil || float64(m.used) < lowWater*float64(m.max) {
			return evicted, err
		}
	}
	return evicted, nil
}

// Warning إعداد Redis يُفسد الإبطال، أو "" إن كان سليمًا. volatile-* مقبولة: لا مفتاح لنا بـ TTL إلا التاريخ الإحصائي.
func (r *RedisFS) Warning(ctx context.Context) string {
	m, err := r.memory(ctx)
	if err != nil || m.max <= 0 || !strings.HasPrefix(m.policy, "allkeys-") {
		return ""
	}
	return "redis maxmemory-policy is " + m.policy + ": it can evict purge counters, so purged pages may come back; give Barq its own Redis with noeviction"
}
