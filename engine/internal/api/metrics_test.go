package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestMetrics(t *testing.T) {
	hs := newHarness(t)
	hs.withToken(testToken)
	key, token := hs.miss("/m")
	hs.clock = hs.clock.Add(700 * time.Millisecond) // زمن المصدر 0.7s ← خانة le=1
	hs.store_(key, token, 200, map[string]string{"X-Barq-Tags": "post:1"}, "m")
	hs.lookup("GET", "/m", "", nil) // HIT
	hs.lookup("POST", "/m", "", nil)
	hs.admin("/purge", testToken, `{"tags":["post:1","home"],"host":"example.com"}`)
	hs.admin("/purge/all", testToken, "")

	rec := hs.adminDo(http.MethodGet, "/metrics", "")
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("metrics = %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	body := rec.Body.String()
	for _, want := range []string{
		`barq_requests_total{cache="hit"} 1`,
		`barq_requests_total{cache="miss"} 1`,
		`barq_requests_total{cache="bypass"} 1`,
		`barq_upstream_duration_seconds_bucket{le="0.5"} 0`,
		`barq_upstream_duration_seconds_bucket{le="1"} 1`,
		`barq_upstream_duration_seconds_bucket{le="+Inf"} 1`,
		`barq_upstream_duration_seconds_sum 0.7`,
		`barq_upstream_duration_seconds_count 1`,
		`barq_purge_total{kind="home",mode="lazy"} 1`,
		`barq_purge_total{kind="post",mode="lazy"} 1`,
		`barq_purge_total{kind="site",mode="lazy"} 1`,
		`barq_store_pages 1`,
		`barq_store_max_bytes 21474836480`,
		`barq_redis_up 1`,
		`barq_revalidate_queue_len 0`,
		`barq_fragments_total{result="fetched"} 0`,
		`barq_build_info{version="dev"} 1`,
		"# TYPE barq_upstream_duration_seconds histogram",
	} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("metrics missing %q", want)
		}
	}
	if t.Failed() {
		t.Log(body)
	}
	// كل سطر غير تعليق: اسم، تسميات اختيارية، قيمة
	for _, line := range strings.Split(strings.TrimSpace(body), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		if f := strings.Fields(line); len(f) != 2 || !strings.HasPrefix(f[0], "barq_") {
			t.Errorf("malformed line %q", line)
		}
	}
	if rec := hs.admin("/metrics", "", ""); rec.Code == http.StatusOK {
		t.Fatal("metrics without token")
	}
}

func TestAccessLog(t *testing.T) {
	hs := newHarness(t)
	var buf bytes.Buffer
	hs.srv.SetAccessLog(slog.New(slog.NewJSONHandler(&buf, nil)))
	hs.h = hs.srv.EdgeHandler()

	key, token := hs.miss("/a")
	hs.store_(key, token, 200, nil, "a")
	hs.clock = hs.clock.Add(3 * time.Second)
	hs.lookup("GET", "/a", "q=1", nil)
	hs.lookup("GET", "/a", "", nil)
	hs.lookup("POST", "/a", "", nil)
	hs.fallback(key, "")

	var lines []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("bad access line %q", l)
		}
		lines = append(lines, m)
	}
	if len(lines) != 5 {
		t.Fatalf("access lines = %d: %s", len(lines), buf.String())
	}
	miss, hit, post, fb := lines[0], lines[2], lines[3], lines[4]
	if miss["cache"] != "MISS" || miss["status"] != float64(404) || miss["key"] != key || miss["path"] != "/a" || miss["host"] != "example.com" {
		t.Fatalf("miss line = %v", miss)
	}
	if hit["cache"] != "HIT" || hit["status"] != float64(200) || hit["age"] != float64(3) || hit["method"] != "GET" {
		t.Fatalf("hit line = %v", hit)
	}
	if post["cache"] != "BYPASS" || post["reason"] != "method" {
		t.Fatalf("post line = %v", post)
	}
	if fb["cache"] != "STALE-ERROR" || fb["key"] != key || fb["path"] != "/a" {
		t.Fatalf("fallback line = %v", fb)
	}
	if _, ok := hit["ms"].(float64); !ok {
		t.Fatalf("ms missing: %v", hit)
	}
}
