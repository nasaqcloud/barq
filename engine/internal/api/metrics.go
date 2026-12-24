package api

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// handleMetrics GET /metrics بصيغة Prometheus النصية 0.0.4 (SPEC §13، المرحلة 8). مكتوبة يدويًا بلا مكتبة
// عميل (ADR-003: لا اعتماديات Go جديدة). الأسماء والتسميات عقد في docs/api.md، والتنبيهات في
// deploy/prometheus/barq-alerts.yml.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	c := &s.stats
	ctx, cancel := context.WithTimeout(r.Context(), 300*time.Millisecond)
	defer cancel()
	storeUp := 1
	if err := s.store.Ping(ctx); err != nil {
		storeUp = 0
	}
	usage, usageErr := s.store.Usage(ctx)

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	b := bufio.NewWriter(w)
	defer b.Flush()
	metric := func(name, typ, help string) {
		fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
	}

	metric("barq_requests_total", "counter", "Lookup decisions by cache status since engine start.")
	for _, p := range []struct {
		label string
		v     uint64
	}{{"hit", c.hit.Load()}, {"stale", c.stale.Load()}, {"stale_error", c.staleError.Load()}, {"miss", c.miss.Load()}, {"bypass", c.bypass.Load()}} {
		fmt.Fprintf(b, "barq_requests_total{cache=%q} %d\n", p.label, p.v)
	}

	metric("barq_upstream_duration_seconds", "histogram", "Origin time per MISS, from lock token to /_barq/store.")
	var cum uint64
	for i, le := range upstreamBuckets {
		cum += c.upBuckets[i].Load()
		fmt.Fprintf(b, "barq_upstream_duration_seconds_bucket{le=%q} %d\n", strconv.FormatFloat(le, 'f', -1, 64), cum)
	}
	count := c.upCount.Load()
	fmt.Fprintf(b, "barq_upstream_duration_seconds_bucket{le=\"+Inf\"} %d\n", count)
	fmt.Fprintf(b, "barq_upstream_duration_seconds_sum %s\n", strconv.FormatFloat(float64(c.upSumUS.Load())/1e6, 'f', -1, 64))
	fmt.Fprintf(b, "barq_upstream_duration_seconds_count %d\n", count)

	metric("barq_revalidate_queue_len", "gauge", "Pages waiting in the background revalidation queue.")
	fmt.Fprintf(b, "barq_revalidate_queue_len %d\n", s.reval.Len())

	metric("barq_purge_total", "counter", "Tags purged, by tag kind (text before the first colon) and mode.")
	c.purgeMu.Lock()
	keys := make([]string, 0, len(c.purges))
	for k := range c.purges {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		kind, mode, _ := strings.Cut(k, "|")
		fmt.Fprintf(b, "barq_purge_total{kind=%q,mode=%q} %d\n", kind, mode, c.purges[k])
	}
	c.purgeMu.Unlock()

	metric("barq_key_guard_total", "counter", "New keys bypassed by key.max_new_per_minute (cache-busting guard).")
	fmt.Fprintf(b, "barq_key_guard_total %d\n", c.guarded.Load())
	metric("barq_tag_oversize_total", "counter", "Warnings for tags indexing more pages than the SPEC limit (100,000).")
	fmt.Fprintf(b, "barq_tag_oversize_total %d\n", c.tagWarnings.Load())
	metric("barq_tags_truncated_total", "counter", "Stored pages whose source sent more than 200 tags; the extra tags were dropped (unhandled truncation).")
	fmt.Fprintf(b, "barq_tags_truncated_total %d\n", c.tagTruncated.Load())
	metric("barq_tags_overflow_pages_total", "counter", "Stored pages over the tag limit that the source handled with the overflow tag convention.")
	fmt.Fprintf(b, "barq_tags_overflow_pages_total %d\n", c.tagOverflowPages.Load())

	metric("barq_fragments_total", "counter", "Dynamic fragment fetches by result.")
	fmt.Fprintf(b, "barq_fragments_total{result=\"fetched\"} %d\n", c.fragFetched.Load())
	fmt.Fprintf(b, "barq_fragments_total{result=\"failed\"} %d\n", c.fragFailed.Load())

	if usageErr == nil {
		metric("barq_store_pages", "gauge", "Pages (and fragments) in the store.")
		fmt.Fprintf(b, "barq_store_pages %d\n", usage.Pages)
		metric("barq_store_bytes", "gauge", "Bytes of stored bodies, all encodings.")
		fmt.Fprintf(b, "barq_store_bytes %d\n", usage.Bytes)
	}
	metric("barq_store_max_bytes", "gauge", "Configured store.max_total_gb in bytes.")
	fmt.Fprintf(b, "barq_store_max_bytes %d\n", int64(s.cfg.Load().Store.MaxTotalGB)<<30)
	metric("barq_redis_up", "gauge", "1 if the store (Redis) answers a ping.")
	fmt.Fprintf(b, "barq_redis_up %d\n", storeUp)

	// مسار serve (ADR-010): قرارات الكاش نفسها معدودة أعلاه في barq_requests_total — هذه
	// السلاسل تخص طبقة الزائر وحدها، وتغيب تمامًا إن لم يُشغَّل المستمع.
	if s.serveStats != nil {
		c := s.serveStats()
		metric("barq_serve_requests_total", "counter", "Visitor requests handled by the engine's serve listener, by outcome.")
		for _, p := range []struct {
			label string
			v     uint64
		}{{"served", c.Served}, {"passthrough", c.Passthrough}, {"not_enabled", c.NotEnabled},
			{"kill_switch", c.KillSwitch}, {"stale_error", c.StaleError}, {"panic", c.Panics}} {
			fmt.Fprintf(b, "barq_serve_requests_total{outcome=%q} %d\n", p.label, p.v)
		}
		fmt.Fprintf(b, "barq_serve_requests_total{outcome=\"total\"} %d\n", c.Requests)
		metric("barq_serve_origin_errors_total", "counter", "Origin (Apache) requests that failed or timed out on the serve path.")
		fmt.Fprintf(b, "barq_serve_origin_errors_total %d\n", c.OriginError)
		metric("barq_serve_store_total", "counter", "In-process /_barq/store calls made after the visitor's response completed, by result.")
		for _, p := range []struct {
			label string
			v     uint64
		}{{"stored", c.Stored}, {"released", c.Released}, {"uncacheable", c.Uncacheable}, {"rejected", c.StoreRejected}} {
			fmt.Fprintf(b, "barq_serve_store_total{result=%q} %d\n", p.label, p.v)
		}
	}

	metric("barq_uptime_seconds", "gauge", "Seconds since the engine started.")
	fmt.Fprintf(b, "barq_uptime_seconds %d\n", int64(time.Since(s.started).Seconds()))
	metric("barq_build_info", "gauge", "Engine build; always 1.")
	fmt.Fprintf(b, "barq_build_info{version=%q} 1\n", Version)
}
