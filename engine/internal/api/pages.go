package api

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"barq/engine/internal/lookup"
	"barq/engine/internal/revalidate"
	"barq/engine/internal/rules"
	"barq/engine/internal/store"
	"barq/engine/internal/tags"
)

// حدود /pages (SPEC §6.2، المرحلة 8): صفحة رد واحدة، ومسح محدود لكل طلب بـ path كي لا يمر طلب واحد على
// كل المخزن؛ المؤشر next يكمل من حيث توقف.
const (
	pagesLimit   = 100
	pagesMaxScan = 5000
	scanBatch    = 500
	maxWarmURLs  = 1000
)

type pageInfo struct {
	Key         string   `json:"key"`
	Host        string   `json:"host"`
	URI         string   `json:"uri"`
	Status      int      `json:"status"`
	AgeS        int64    `json:"age_s"`
	TTLS        int64    `json:"ttl_s"`
	State       string   `json:"state"` // fresh | stale | expired
	Invalidated bool     `json:"invalidated"`
	Tags        []string `json:"tags"` // وسوم المصدر وsite؛ بلا الوسوم الداخلية ولا وسم الرابط
	Bytes       int64    `json:"bytes"`
	Fragments   int      `json:"fragments"`
}

// handlePages GET /pages?tag=<وسم>[&host=] أو ?path=<نمط بـ *>[&host=][&cursor=].
func (s *Server) handlePages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	tag, pattern, host := q.Get("tag"), q.Get("path"), q.Get("host")
	if (tag == "") == (pattern == "") {
		writeError(w, http.StatusBadRequest, "exactly one of tag or path is required")
		return
	}
	if host != "" && !tags.ValidHost(host) {
		writeError(w, http.StatusBadRequest, "invalid host")
		return
	}
	sc := scopeOf(r)
	if host != "" && !sc.allows(host) {
		writeError(w, http.StatusForbidden, "host is outside this token's site")
		return
	}
	now := s.now()
	ctx := r.Context()
	out := map[string]any{}
	var pages []pageInfo
	add := func(e *store.Entry) {
		if !sc.allows(e.Host) || (host != "" && lookup.NormalizeHost(e.Host) != lookup.NormalizeHost(host)) {
			return
		}
		invalidated, err := s.tags.Invalidated(ctx, e)
		if err != nil {
			return
		}
		pages = append(pages, describePage(e, invalidated, now))
	}

	if tag != "" {
		list := tags.Parse(tag)
		if len(list) != 1 {
			writeError(w, http.StatusBadRequest, "invalid tag")
			return
		}
		list, ok := scoped(w, sc, host, list)
		if !ok {
			return
		}
		var keys []string
		for _, t := range list {
			k, err := s.store.Keys(ctx, t)
			if err != nil {
				writeError(w, http.StatusServiceUnavailable, "store unavailable")
				return
			}
			keys = append(keys, k...)
		}
		out["total"] = len(keys)
		for _, k := range keys {
			if len(pages) == pagesLimit {
				break
			}
			if e, err := s.store.Get(ctx, k); err == nil {
				add(e)
			}
		}
	} else {
		match := globMatcher(pattern)
		cursor, err := strconv.ParseUint(q.Get("cursor"), 10, 64)
		if err != nil && q.Get("cursor") != "" {
			writeError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
		scanned := 0
		for scanned < pagesMaxScan && len(pages) < pagesLimit {
			keys, next, err := s.store.Scan(ctx, cursor, scanBatch)
			if err != nil {
				writeError(w, http.StatusServiceUnavailable, "store unavailable")
				return
			}
			scanned += len(keys)
			for _, k := range keys {
				e, err := s.store.Get(ctx, k)
				if errors.Is(err, store.ErrNotFound) || err != nil {
					continue
				}
				if path, _, _ := strings.Cut(e.URI, "?"); match(path) {
					add(e)
				}
			}
			if cursor = next; cursor == 0 {
				break
			}
		}
		// next غير صفري: بقي ما لم يُمسح (الصفحات قد تتجاوز pagesLimit قليلًا من آخر دفعة)
		out["next"] = strconv.FormatUint(cursor, 10)
		out["scanned"] = scanned
	}
	if pages == nil {
		pages = []pageInfo{}
	}
	out["pages"] = pages
	writeJSON(w, http.StatusOK, out)
}

func describePage(e *store.Entry, invalidated bool, now time.Time) pageInfo {
	age := e.Age(now)
	state := "fresh"
	switch {
	case !invalidated && e.Fresh(now):
	case age < e.TTL+e.Stale:
		state = "stale"
	default:
		state = "expired"
	}
	var visible []string
	for _, t := range e.Tags {
		if !strings.HasPrefix(t, tags.ReservedPrefix) && !strings.HasPrefix(t, tags.URLPrefix) {
			visible = append(visible, t)
		}
	}
	return pageInfo{
		Key: e.Key, Host: e.Host, URI: e.URI, Status: e.Status,
		AgeS: int64(age.Seconds()), TTLS: int64(e.TTL.Seconds()),
		State: state, Invalidated: invalidated, Tags: visible,
		Bytes: e.TotalSize(), Fragments: len(e.Includes),
	}
}

// globMatcher نمط مسار بـ * وحدها (أي تسلسل، يعبر /)، مطابق للمسار كله: /news/* يطابق /news/a/b.
func globMatcher(pattern string) func(string) bool {
	parts := strings.Split(pattern, "*")
	return func(s string) bool {
		if len(parts) == 1 {
			return s == pattern
		}
		if !strings.HasPrefix(s, parts[0]) {
			return false
		}
		s = s[len(parts[0]):]
		last := parts[len(parts)-1]
		for _, mid := range parts[1 : len(parts)-1] {
			i := strings.Index(s, mid)
			if i < 0 {
				return false
			}
			s = s[i+len(mid):]
		}
		return strings.HasSuffix(s, last)
	}
}

type warmSkip struct {
	URL    string `json:"url"`
	Reason string `json:"reason"`
}

// handleWarm POST /warm {"urls":[...]}: يضع الروابط في طابور التجديد، فتُطلب من المصدر وتُخزَّن قبل أول زائر.
// النسخة الافتراضية فقط (بلا هيدرات variant). الرد 202 بعد الإدراج لا بعد التخزين.
func (s *Server) handleWarm(w http.ResponseWriter, r *http.Request) {
	if s.fetcher == nil {
		writeError(w, http.StatusServiceUnavailable, "revalidation channel not configured (engine.edge_socket)")
		return
	}
	var req purgeRequest
	if !decodeAdmin(w, r, &req) {
		return
	}
	if len(req.URLs) == 0 || len(req.URLs) > maxWarmURLs {
		writeError(w, http.StatusBadRequest, "urls must contain 1..1000 items")
		return
	}
	cfg := s.cfg.Load()
	queued, skipped := 0, []warmSkip{}
	for _, raw := range req.URLs {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			skipped = append(skipped, warmSkip{raw, "invalid absolute URL"})
			continue
		}
		if !scopeOf(r).allows(u.Hostname()) {
			skipped = append(skipped, warmSkip{raw, "outside this token's site"})
			continue
		}
		path := u.EscapedPath()
		if path == "" {
			path = "/"
		}
		host := lookup.NormalizeHost(u.Hostname())
		d := cfg.Decide(rules.Request{Host: host, Method: http.MethodGet, Path: path, Query: u.RawQuery})
		if d.Action != rules.ActionCache {
			skipped = append(skipped, warmSkip{raw, "not cacheable by rules (" + string(d.Action) + ")"})
			continue
		}
		// السكيم من الرابط: يحدد المفتاح، وبدونه يولّد المصدر روابط http:// في نسخة https
		hdr := http.Header{"Host": {u.Host}, "X-Forwarded-Proto": {u.Scheme}}
		key := lookup.Key(lookup.Request{Host: host, Path: path, Query: d.Query(u.RawQuery), Header: hdr}, cfg.Key.IgnoreQuery, d.VaryBy)
		uri := path
		if u.RawQuery != "" {
			uri += "?" + u.RawQuery
		}
		// Host كما في الرابط (بالمنفذ إن وُجد): المصدر يولّد الصفحة لـ Host الطلب (ADR-005)
		job := revalidate.Job{Key: key, Host: host, URI: uri, Header: hdr}
		if !s.reval.Enqueue(job) {
			skipped = append(skipped, warmSkip{raw, "already queued or backing off"})
			continue
		}
		queued++
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"queued": queued, "skipped": skipped})
}
