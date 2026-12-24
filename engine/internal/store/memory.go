package store

import (
	"bytes"
	"context"
	"io"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Memory مخزن في الذاكرة للاختبارات وبيئة التطوير. لا استمرارية بعد إعادة التشغيل.
type Memory struct {
	mu       sync.RWMutex
	entries  map[string]*memEntry
	byTag    map[string]map[string]struct{}
	seq      uint64
	gens     map[string]uint64
	bytes    int64
	accessed func() time.Time
	stats    map[int64]memStats // بداية الخانة (unix) ← عدّاداتها
	bodySeq  uint64             // مولّد BodyID
}

type memStats struct {
	counts  map[string]int64
	expires time.Time
}

type memEntry struct {
	e          *Entry
	bodies     map[string][]byte
	lastAccess time.Time
	// أجسام النسخة المستبدَلة: من قرأ metadata قبل الاستبدال يفتح جسم نسخته (Store.Open).
	// تبقى حتى الاستبدال التالي — مخزن تطوير، فلا مهلة زمنية ولا حساب لحجمها.
	prevID     string
	prevBodies map[string][]byte
}

func NewMemory() *Memory {
	return &Memory{
		entries:  make(map[string]*memEntry),
		byTag:    make(map[string]map[string]struct{}),
		gens:     make(map[string]uint64),
		accessed: time.Now,
		stats:    make(map[int64]memStats),
	}
}

func (m *Memory) Ping(context.Context) error { return nil }

func (m *Memory) Seq(context.Context) (uint64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.seq, nil
}

func (m *Memory) BumpTags(_ context.Context, tags []string) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	for _, t := range tags {
		m.gens[t] = m.seq
	}
	return m.seq, nil
}

func (m *Memory) TagGens(_ context.Context, tags []string) ([]uint64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]uint64, len(tags))
	for i, t := range tags {
		out[i] = m.gens[t]
	}
	return out, nil
}

func (m *Memory) Get(_ context.Context, key string) (*Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	me, ok := m.entries[key]
	if !ok {
		return nil, ErrNotFound
	}
	me.lastAccess = m.accessed()
	return me.e, nil
}

func (m *Memory) Open(_ context.Context, e *Entry, encoding string) (io.ReadCloser, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	me, ok := m.entries[e.Key]
	if !ok {
		return nil, ErrNotFound
	}
	bodies := me.bodies
	switch e.BodyID {
	case me.e.BodyID:
	case me.prevID:
		bodies = me.prevBodies
	default:
		return nil, ErrNotFound
	}
	b, ok := bodies[encoding]
	if !ok {
		return nil, ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

// Put يستبدل أي نسخة سابقة لنفس المفتاح (آخر كاتب يفوز) ويحدّث فهرس الوسوم.
func (m *Memory) Put(_ context.Context, e *Entry) error {
	if _, ok := e.Bodies[Identity]; !ok {
		return errNoIdentity
	}
	stored := *e
	stored.Bodies = nil
	stored.Sizes = make(map[string]int64, len(e.Bodies))
	bodies := make(map[string][]byte, len(e.Bodies))
	for enc, b := range e.Bodies {
		stored.Sizes[enc] = int64(len(b))
		bodies[enc] = b
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.bodySeq++
	stored.BodyID = strconv.FormatUint(m.bodySeq, 10)
	me := &memEntry{e: &stored, bodies: bodies, lastAccess: m.accessed()}
	if old, ok := m.entries[e.Key]; ok {
		m.remove(old)
		me.prevID, me.prevBodies = old.e.BodyID, old.bodies
	}
	m.entries[e.Key] = me
	m.bytes += stored.TotalSize()
	for _, t := range stored.Tags {
		set, ok := m.byTag[t]
		if !ok {
			set = make(map[string]struct{})
			m.byTag[t] = set
		}
		set[e.Key] = struct{}{}
	}
	return nil
}

func (m *Memory) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if me, ok := m.entries[key]; ok {
		m.remove(me)
	}
	return nil
}

func (m *Memory) Keys(_ context.Context, tag string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	set := m.byTag[tag]
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys, nil
}

func (m *Memory) Sweep(_ context.Context, now time.Time, maxBytes int64) (SweepResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var res SweepResult
	for _, me := range m.entries {
		if now.After(me.e.Deadline()) {
			m.remove(me)
			res.Expired++
		}
	}
	if maxBytes > 0 && m.bytes > maxBytes {
		byAge := make([]*memEntry, 0, len(m.entries))
		for _, me := range m.entries {
			byAge = append(byAge, me)
		}
		sort.Slice(byAge, func(i, j int) bool { return byAge[i].lastAccess.Before(byAge[j].lastAccess) })
		target := maxBytes * 9 / 10
		for _, me := range byAge {
			if m.bytes <= target {
				break
			}
			m.remove(me)
			res.Evicted++
		}
	}
	res.Bytes = m.bytes
	return res, nil
}

// Len عدد الصفحات المخزنة.
func (m *Memory) Len() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.entries)
}

// remove يُستدعى والقفل مأخوذ.
func (m *Memory) remove(me *memEntry) {
	e := me.e
	delete(m.entries, e.Key)
	m.bytes -= e.TotalSize()
	for _, t := range e.Tags {
		if set, ok := m.byTag[t]; ok {
			delete(set, e.Key)
			if len(set) == 0 {
				delete(m.byTag, t)
			}
		}
	}
}

func (m *Memory) Usage(context.Context) (Usage, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return Usage{Pages: int64(len(m.entries)), Bytes: m.bytes}, nil
}

// Scan المؤشر هنا موضع في قائمة المفاتيح المرتبة (+1، كي يبقى الصفر للبداية).
func (m *Memory) Scan(_ context.Context, cursor uint64, count int) ([]string, uint64, error) {
	m.mu.RLock()
	keys := make([]string, 0, len(m.entries))
	for k := range m.entries {
		keys = append(keys, k)
	}
	m.mu.RUnlock()
	slices.Sort(keys)
	start := 0
	if cursor > 0 {
		start = int(cursor - 1)
	}
	if start >= len(keys) {
		return nil, 0, nil
	}
	end := min(start+max(count, 1), len(keys))
	next := uint64(0)
	if end < len(keys) {
		next = uint64(end + 1)
	}
	return keys[start:end], next, nil
}

func (m *Memory) AddStats(_ context.Context, bucket time.Time, counts map[string]int64, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.accessed()
	for k, st := range m.stats {
		if now.After(st.expires) {
			delete(m.stats, k)
		}
	}
	st, ok := m.stats[bucket.Unix()]
	if !ok {
		st = memStats{counts: make(map[string]int64)}
	}
	for k, v := range counts {
		st.counts[k] += v
	}
	st.expires = now.Add(ttl)
	m.stats[bucket.Unix()] = st
	return nil
}

func (m *Memory) StatsRange(_ context.Context, from, to time.Time, step time.Duration) ([]StatsBucket, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	times := bucketTimes(from, to, step)
	out := make([]StatsBucket, len(times))
	for i, t := range times {
		counts := make(map[string]int64)
		if st, ok := m.stats[t.Unix()]; ok {
			for k, v := range st.counts {
				counts[k] = v
			}
		}
		out[i] = StatsBucket{Start: t, Counts: counts}
	}
	return out, nil
}

func (m *Memory) TagSizes(_ context.Context, tags []string) ([]int64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]int64, len(tags))
	for i, t := range tags {
		out[i] = int64(len(m.byTag[t]))
	}
	return out, nil
}
