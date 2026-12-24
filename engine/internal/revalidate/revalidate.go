// Package revalidate طابور التجديد الخلفي (SPEC §5.4): الصفحة القديمة تُقدَّم فورًا
// وطلب واحد فقط لكل مفتاح يجدّدها في الخلفية عبر مجمّع عمال محدود.
package revalidate

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Job طلب تجديد صفحة واحدة. الهيدرات هي ما يلزم لإعادة إنتاج نفس النسخة (variant) — بلا كوكيز أبدًا.
type Job struct {
	Key    string
	Host   string
	URI    string // المسار مع الاستعلام كما وصل
	Header http.Header
}

// Handler ينفذ التجديد. خطأه يُسجَّل ويوقف تكرار المحاولة على المفتاح مدة backoff.
type Handler func(ctx context.Context, job Job) error

// Queue طابور بلا تكرار للمفتاح نفسه، يُسقط الأقدم عند الامتلاء (SPEC §12).
type Queue struct {
	mu      sync.Mutex
	order   []Job
	queued  map[string]bool
	backoff map[string]time.Time
	max     int
	wait    time.Duration
	notify  chan struct{}
	now     func() time.Time
	dropped int
}

// NewQueue max: أقصى عدد مفاتيح منتظرة؛ backoff: مدة الامتناع عن مفتاح فشل تجديده
// (المصدر معطل لا يُقصف بطلب مع كل زيارة لصفحة قديمة).
func NewQueue(max int, backoff time.Duration) *Queue {
	return &Queue{
		queued:  make(map[string]bool),
		backoff: make(map[string]time.Time),
		max:     max,
		wait:    backoff,
		notify:  make(chan struct{}, 1),
		now:     time.Now,
	}
}

// Enqueue يضيف المهمة إن لم يكن مفتاحها منتظرًا أو في فترة backoff. يعيد true إن أُضيفت.
func (q *Queue) Enqueue(job Job) bool {
	q.mu.Lock()
	if q.queued[job.Key] || q.now().Before(q.backoff[job.Key]) {
		q.mu.Unlock()
		return false
	}
	if len(q.order) >= q.max {
		oldest := q.order[0]
		q.order = q.order[1:]
		delete(q.queued, oldest.Key)
		q.dropped++
	}
	q.order = append(q.order, job)
	q.queued[job.Key] = true
	q.mu.Unlock()

	select {
	case q.notify <- struct{}{}:
	default:
	}
	return true
}

// Len عدد المهام المنتظرة؛ Dropped عدد ما أُسقط لامتلاء الطابور.
func (q *Queue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.order)
}

func (q *Queue) Dropped() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropped
}

func (q *Queue) pop() (Job, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.order) == 0 {
		return Job{}, false
	}
	job := q.order[0]
	q.order = q.order[1:]
	delete(q.queued, job.Key)
	return job, true
}

func (q *Queue) failed(key string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now()
	q.backoff[key] = now.Add(q.wait)
	if len(q.backoff) > 4096 {
		for k, until := range q.backoff {
			if now.After(until) {
				delete(q.backoff, k)
			}
		}
	}
}

// Run يشغّل workers عاملًا حتى إلغاء ctx.
func (q *Queue) Run(ctx context.Context, workers int, h Handler, onError func(Job, error)) {
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				job, ok := q.pop()
				if !ok {
					select {
					case <-ctx.Done():
						return
					case <-q.notify:
						continue
					}
				}
				if err := h(ctx, job); err != nil {
					q.failed(job.Key)
					if onError != nil {
						onError(job, err)
					}
				}
				// إيقاظ عامل آخر إن بقيت مهام (إشعار واحد قد يكون استُهلك)
				select {
				case q.notify <- struct{}{}:
				default:
				}
			}
		}()
	}
	wg.Wait()
}

// EdgeFetcher يطلب الصفحة من الـ edge على socket داخلي لا يصله إلا المحرك؛ الـ edge يعاملها
// كـ MISS برمز المحرك ويخزن الرد بالمسار المعتاد (/_barq/store).
type EdgeFetcher struct {
	client *http.Client
}

// Revalidation headers — الـ edge يقبلها على الـ socket الداخلي فقط.
const (
	HeaderKey   = "X-Barq-Revalidate-Key"
	HeaderToken = "X-Barq-Revalidate-Token"
)

// NewEdgeFetcher socket بصيغة "unix:/path" أو "/path".
func NewEdgeFetcher(socket string, timeout time.Duration) *EdgeFetcher {
	path := strings.TrimPrefix(socket, "unix:")
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
		MaxIdleConnsPerHost: 16,
	}
	// لا متابعة للتحويلات: الـ edge يخزّن الرد 3xx نفسه، ومتابعته كانت ستطلب مسارًا آخر
	// بنفس رمز التجديد.
	return &EdgeFetcher{client: &http.Client{Transport: tr, Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// Fetch يطلب الصفحة ويتجاهل الجسم؛ التخزين يتم من الـ edge.
func (f *EdgeFetcher) Fetch(ctx context.Context, job Job, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://edge"+job.URI, nil)
	if err != nil {
		return err
	}
	for k, vs := range job.Header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	// Host الزائر الأصلي إن حُفظ: المفتاح مبني على server_name، لكن المصدر (WordPress) يولّد
	// الصفحة حسب Host الطلب — بـ Host مختلف (بلا المنفذ، أو اسم آخر) يرد بتحويل canonical بدل الصفحة.
	req.Host = job.Host
	if h := job.Header.Get("Host"); h != "" {
		req.Host = h
	}
	req.Header.Set(HeaderKey, job.Key)
	req.Header.Set(HeaderToken, token)

	resp, err := f.client.Do(req)
	if err != nil {
		return fmt.Errorf("revalidate %s: %w", job.URI, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode >= 500 {
		return fmt.Errorf("revalidate %s: origin status %d", job.URI, resp.StatusCode)
	}
	return nil
}

// Fragment رد جزء ديناميكي من المصدر (SPEC §7.1).
type Fragment struct {
	Status int
	Header http.Header
	Body   []byte
}

// FetchFragment يطلب جزءًا ديناميكيًا (src يبدأ بـ /_barq/frag/) من الـ edge الداخلي، الذي يمرره
// لـ PHP مع BARQ_INTERNAL=1 (edge/conf.d/barq.conf). host هو Host الذي وُلّدت به الصفحة الحاملة.
// الجسم محدود بـ limit بايت؛ ما يتجاوزه خطأ.
func (f *EdgeFetcher) FetchFragment(ctx context.Context, host, src string, limit int64) (*Fragment, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://edge"+src, nil)
	if err != nil {
		return nil, err
	}
	req.Host = host
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fragment %s: %w", src, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("fragment %s: read: %w", src, err)
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("fragment %s: body exceeds %d bytes", src, limit)
	}
	return &Fragment{Status: resp.StatusCode, Header: resp.Header, Body: body}, nil
}
