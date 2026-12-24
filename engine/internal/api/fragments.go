package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"barq/engine/internal/esi"
	"barq/engine/internal/lookup"
	"barq/engine/internal/revalidate"
	"barq/engine/internal/store"
	"barq/engine/internal/tags"
)

// FragmentFetcher يجلب جزءًا ديناميكيًا من الـ edge الداخلي (revalidate.EdgeFetcher).
type FragmentFetcher interface {
	FetchFragment(ctx context.Context, host, src string, limit int64) (*revalidate.Fragment, error)
}

// EnableFragments يفعّل جلب الأجزاء. بدونه تُجمَّع الصفحة من الأجزاء المخزنة فقط، وما غاب منها
// يبقى بمحتواه المولَّد مع الصفحة.
func (s *Server) EnableFragments(f FragmentFetcher) { s.frags.fetcher = f }

// fragments حالة الأجزاء: جلب واحد جارٍ لكل جزء مهما تعددت الصفحات الطالبة، وامتناع مؤقت عن جزء فشل.
type fragments struct {
	fetcher  FragmentFetcher
	mu       sync.Mutex
	inflight map[string]*fragCall
	backoff  map[string]time.Time
}

type fragCall struct {
	done chan struct{}
	body []byte
	ok   bool
}

// fragKey مفتاح الجزء: بمساحة مستقلة عن الصفحات (frag:host)، ومن الرابط كما هو — معاملات الجزء
// (post_id...) جزء من هويته، فلا تُطبَّق عليها قائمة ignore_query.
func fragKey(host, src string) string {
	path, query, _ := strings.Cut(src, "?")
	return lookup.Key(lookup.Request{Host: "frag:" + host, Path: path, Query: query}, nil, nil)
}

// serveAssembled يقدّم صفحة بأجزاء: يقرأ القالب المخزن ويستبدل كل جزء بنسخته الحالية.
// بلا ETag ولا 304 (المحتوى يتغير مع أجزائه)، وبلا ضغط من المحرك: nginx يضغط gzip عند الإرسال.
func (s *Server) serveAssembled(w http.ResponseWriter, r *http.Request, e *store.Entry, now time.Time, head bool, cache string) (bool, error) {
	var body []byte
	if !head {
		rc, err := s.store.Open(r.Context(), e, store.Identity)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		} else if err != nil {
			return false, err
		}
		body, err = io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return false, err
		}
		// المصدر معطل (STALE-ERROR): لا جلب، فقط ما في المخزن
		body = s.assemble(r.Context(), e, body, cache != cacheStaleError)
	}

	h := w.Header()
	for k, vs := range e.Header {
		h[k] = slices.Clone(vs)
	}
	h.Del("ETag")
	h.Set("X-Barq-Cache", cache)
	h.Set("X-Barq-Age", strconv.Itoa(int(e.Age(now).Seconds())))
	h.Set("X-Barq-Status", strconv.Itoa(e.Status))
	if !head {
		h.Set("Content-Length", strconv.Itoa(len(body)))
	}
	w.WriteHeader(http.StatusOK)
	if !head {
		if _, err := w.Write(body); err != nil {
			s.logger.Warn("write assembled body", "key", e.Key, "err", err)
		}
	}
	return true, nil
}

// assemble يجمّع الأجزاء بحد fragments.timeout_ms للصفحة كلها (SPEC §7.1).
func (s *Server) assemble(ctx context.Context, page *store.Entry, body []byte, allowFetch bool) []byte {
	cfg := s.cfg.Load()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(max(cfg.Fragments.TimeoutMS, 1))*time.Millisecond)
	defer cancel()
	// Host الذي وُلّدت به الصفحة: الجزء يُطلب بنفسه كي يولّده المصدر لنفس الموقع (ADR-005)
	fetchHost := page.ReqHeader.Get("Host")
	if fetchHost == "" {
		fetchHost = page.Host
	}
	return esi.Assemble(ctx, body, page.Includes, func(ctx context.Context, inc store.Include) ([]byte, bool) {
		return s.resolveFragment(ctx, page.Host, fetchHost, inc, allowFetch)
	})
}

// resolveFragment: طازج → يُستخدم. ضمن stale → يُستخدم ويُجدَّد في الخلفية. غائب أو منتهٍ → جلب
// ينتظره التجميع حتى مهلته، وإلا يبقى المحتوى المولَّد (والجلب يكمل ويُخزَّن للزائر التالي).
func (s *Server) resolveFragment(ctx context.Context, keyHost, fetchHost string, inc store.Include, allowFetch bool) ([]byte, bool) {
	key := fragKey(keyHost, inc.Src)
	now := s.now()
	e, err := s.store.Get(ctx, key)
	switch {
	case err == nil:
		invalidated, ierr := s.tags.Invalidated(ctx, e)
		age := e.Age(now)
		fresh := ierr == nil && !invalidated && e.Fresh(now)
		switch {
		case fresh, !allowFetch && age < e.TTL+e.StaleIfError:
			return s.fragmentBody(ctx, e)
		case age < e.TTL+e.Stale:
			if body, ok := s.fragmentBody(ctx, e); ok {
				s.fetchFragment(key, keyHost, fetchHost, inc) // لا ينتظر
				return body, true
			}
		}
	case !errors.Is(err, store.ErrNotFound):
		return nil, false // المخزن معطل: المحتوى المولَّد
	}
	if !allowFetch {
		return nil, false
	}
	call := s.fetchFragment(key, keyHost, fetchHost, inc)
	if call == nil {
		return nil, false
	}
	select {
	case <-call.done:
		return call.body, call.ok
	case <-ctx.Done():
		return nil, false
	}
}

func (s *Server) fragmentBody(ctx context.Context, e *store.Entry) ([]byte, bool) {
	rc, err := s.store.Open(ctx, e, store.Identity)
	if err != nil {
		return nil, false
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	return b, err == nil
}

// fetchFragment يبدأ جلب الجزء أو ينضم لجلب جارٍ. nil إن كان الجلب معطلًا أو الجزء في backoff.
func (s *Server) fetchFragment(key, keyHost, fetchHost string, inc store.Include) *fragCall {
	f := &s.frags
	if f.fetcher == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.inflight[key]; ok {
		return c
	}
	if s.now().Before(f.backoff[key]) {
		return nil
	}
	c := &fragCall{done: make(chan struct{})}
	f.inflight[key] = c
	go func() {
		c.body, c.ok = s.runFragmentFetch(key, keyHost, fetchHost, inc)
		f.mu.Lock()
		delete(f.inflight, key)
		if !c.ok {
			f.backoff[key] = s.now().Add(revalidateBackoff)
		} else {
			delete(f.backoff, key)
		}
		f.mu.Unlock()
		close(c.done)
	}()
	return c
}

// runFragmentFetch يجلب الجزء ويخزنه بوسومه وTTL. مهلته مستقلة عن طلب الصفحة (upstream_timeout_ms):
// التجميع قد يتوقف عن انتظاره، لكن الجلب يكمل كي يجد الزائر التالي الجزء جاهزًا.
func (s *Server) runFragmentFetch(key, keyHost, fetchHost string, inc store.Include) ([]byte, bool) {
	cfg := s.cfg.Load()
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(max(cfg.Engine.UpstreamTimeoutMS, 1))*time.Millisecond)
	defer cancel()

	// التسلسل قبل الطلب (ADR-002): إبطال يقع أثناء التوليد لا يضيع
	seq, err := s.store.Seq(ctx)
	if err != nil {
		s.stats.fragFailed.Add(1)
		return nil, false
	}
	frag, err := s.frags.fetcher.FetchFragment(ctx, fetchHost, inc.Src, cfg.Store.MaxBodyBytes())
	if err == nil && frag.Status != http.StatusOK {
		err = errors.New("status " + strconv.Itoa(frag.Status))
	}
	if err == nil {
		// جزء شخصي (كوكي، private) لا يُدمج في صفحة مشتركة أبدًا (SPEC §12)
		if reason := uncacheable(frag.Status, frag.Header); reason != "" {
			err = errors.New(reason)
		}
	}
	if err != nil {
		s.stats.fragFailed.Add(1)
		s.logger.Warn("fragment fetch failed", "src", inc.Src, "err", err)
		return nil, false
	}
	s.stats.fragFetched.Add(1)

	ttl := time.Duration(inc.TTL) * time.Second
	if v, ok := positiveInt(frag.Header.Get("X-Barq-TTL")); ok {
		ttl = time.Duration(v) * time.Second
	}
	header := http.Header{}
	if ct := frag.Header.Get("Content-Type"); ct != "" {
		header.Set("Content-Type", ct)
	}
	entry := &store.Entry{
		Key:          key,
		Status:       http.StatusOK,
		Header:       header,
		Tags:         tags.WithImplicit(tags.Parse(frag.Header.Get("X-Barq-Tags")), keyHost, ""),
		CreatedAt:    s.now(),
		TTL:          ttl,
		Stale:        cfg.Defaults.StaleDuration(),
		StaleIfError: cfg.Defaults.StaleIfErrorDuration(),
		Seq:          seq,
		Host:         keyHost,
		URI:          inc.Src,
		ReqHeader:    http.Header{"Host": {fetchHost}},
		Bodies:       map[string][]byte{store.Identity: frag.Body},
	}
	if err := s.store.Put(ctx, entry); err != nil {
		s.logger.Warn("fragment store failed", "src", inc.Src, "err", err)
	}
	return frag.Body, true
}
