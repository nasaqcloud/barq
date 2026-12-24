package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// الطلبات تصل معًا: الخادم يحجز كل طلب حتى يصل الجميع، فلو كانت متتابعة لانتهت المهلة.
func TestRunConcurrentArrival(t *testing.T) {
	const n = 50
	var arrived atomic.Int32
	all := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if arrived.Add(1) == n {
			close(all)
		}
		select {
		case <-all:
		case <-time.After(3 * time.Second):
			http.Error(w, "not concurrent", http.StatusGatewayTimeout)
			return
		}
		w.Header().Set("X-Barq-Cache", "HIT")
		fmt.Fprint(w, `<p id="gen">g1</p>`)
	}))
	defer srv.Close()

	rep, err := run(srv.URL+"/p?x=1", n, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Errors != 0 || rep.Status[200] != n || rep.Cache["HIT"] != n || rep.Bodies != 1 {
		t.Fatalf("report = %+v", rep)
	}
	if rep.P99ms <= 0 || rep.MaxMs < rep.P50ms {
		t.Fatalf("latencies = p50 %v p99 %v max %v", rep.P50ms, rep.P99ms, rep.MaxMs)
	}
}

func TestRunRejectsBadInput(t *testing.T) {
	for _, u := range []string{"", "https://x/", "localhost:8180/p"} {
		if _, err := run(u, 1, time.Second); err == nil {
			t.Errorf("run(%q) accepted", u)
		}
	}
	if _, err := run("http://127.0.0.1:1/", 0, time.Second); err == nil {
		t.Error("n=0 accepted")
	}
}

func TestPercentile(t *testing.T) {
	d := make([]time.Duration, 100)
	for i := range d {
		d[i] = time.Duration(i+1) * time.Millisecond
	}
	if p := percentile(d, 0.99); p != 99*time.Millisecond {
		t.Errorf("p99 = %v", p)
	}
	if p := percentile(d, 0.50); p != 50*time.Millisecond {
		t.Errorf("p50 = %v", p)
	}
	if p := percentile(d[:1], 0.99); p != time.Millisecond {
		t.Errorf("p99 of one = %v", p)
	}
}

// steady: المعدل الفعلي قريب من المطلوب، والصفحات تتوزع، ونسبة الإصابة تُحسب.
func TestSteady(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.URL.Query().Get("id")]++
		n := seen[r.URL.Query().Get("id")]
		mu.Unlock()
		if n == 1 {
			w.Header().Set("X-Barq-Cache", "MISS")
		} else {
			w.Header().Set("X-Barq-Cache", "HIT")
		}
		fmt.Fprint(w, "ok")
	}))
	defer srv.Close()

	rep, err := steady(steadyOpts{url: srv.URL + "/p?id={i}", pages: 10, rate: 200, duration: time.Second, workers: 8, timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Errors != 0 || rep.Mode != "steady" || rep.RPS < 150 || rep.RPS > 230 {
		t.Fatalf("report = %+v", rep)
	}
	if len(seen) != 10 || rep.Cache["MISS"] != 10 {
		t.Fatalf("pages = %d, misses = %d", len(seen), rep.Cache["MISS"])
	}
	if want := float64(rep.Requests-10) / float64(rep.Requests); rep.HitRatio < want-0.001 || rep.HitRatio > want+0.001 {
		t.Fatalf("hit ratio = %v, want %v", rep.HitRatio, want)
	}
	for _, bad := range []steadyOpts{{url: "x", pages: 1, rate: 1, duration: time.Second, workers: 1}, {url: srv.URL, pages: 0, rate: 1, duration: time.Second, workers: 1}} {
		if _, err := steady(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}
