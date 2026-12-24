// herd: أداة الحمل لسيناريوهات SPEC §11. مكتبة Go القياسية فقط (k6 غير مثبت، ولا اعتماديات جديدة — ADR-003).
//
// -mode herd (الافتراضي): «خبر عاجل» — N طلب متزامن فعلًا على رابط واحد. تفتح كل الاتصالات أولًا ثم تطلق
// الطلبات معًا من حاجز واحد، كي تصل كلها أثناء توليد الصفحة لا متتابعة.
//
//	go run . -url http://localhost:8180/page -n 1000 -expect STALE
//
// -mode steady: حمل ثابت بمعدل -rate طلب/ثانية مدة -duration على -pages صفحة (‎{i} في الرابط رقم الصفحة)،
// بعمال -workers واتصالات keep-alive. يقيس p99 ونسبة الإصابة والمعدل الفعلي.
//
//	go run . -mode steady -url 'http://localhost:8180/p?id={i}' -pages 200 -rate 500 -duration 30s
//
// المخرج سطر JSON واحد بالإحصاءات؛ رمز الخروج 1 إن فشل أي طلب أو خالف رد -expect.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sync"
	"time"
)

// gen معرّف التوليد في صفحة الاختبار (tests/fixtures/page.php): جسمان مختلفان = توليدان من PHP
var genRe = regexp.MustCompile(`<p id="gen">([^<]*)`)

type result struct {
	status  int
	cache   string
	gen     string
	latency time.Duration
	err     error
}

type report struct {
	Mode       string         `json:"mode"`
	Requests   int            `json:"requests"`
	Errors     int            `json:"errors"`
	Status     map[int]int    `json:"status"`
	Cache      map[string]int `json:"cache"`
	Bodies     int            `json:"distinct_bodies"`
	P50ms      float64        `json:"p50_ms"`
	P99ms      float64        `json:"p99_ms"`
	MaxMs      float64        `json:"max_ms"`
	WallMs     float64        `json:"wall_ms"`
	RPS        float64        `json:"rps,omitempty"`
	HitRatio   float64        `json:"hit_ratio"` // (HIT+STALE+STALE-ERROR) ÷ (السابق + MISS)
	FirstError string         `json:"first_error,omitempty"`
}

func main() {
	rawURL := flag.String("url", "", "الرابط المطلوب (http فقط)")
	n := flag.Int("n", 1000, "عدد الطلبات المتزامنة")
	expect := flag.String("expect", "", "قيم X-Barq-Cache المقبولة مفصولة بـ | (فارغ = أي قيمة)")
	timeout := flag.Duration("timeout", 30*time.Second, "مهلة الطلب الواحد")
	mode := flag.String("mode", "herd", "herd أو steady")
	pages := flag.Int("pages", 100, "steady: عدد الصفحات ({i} من 0 إلى pages-1)")
	rate := flag.Int("rate", 500, "steady: طلب/ثانية")
	duration := flag.Duration("duration", 30*time.Second, "steady: مدة الحمل")
	workers := flag.Int("workers", 64, "steady: عمال متزامنون")
	flag.Parse()

	var rep *report
	var err error
	switch *mode {
	case "herd":
		rep, err = run(*rawURL, *n, *timeout)
	case "steady":
		rep, err = steady(steadyOpts{url: *rawURL, pages: *pages, rate: *rate, duration: *duration, workers: *workers, timeout: *timeout})
	default:
		err = fmt.Errorf("unknown -mode %q", *mode)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "herd:", err)
		os.Exit(2)
	}
	_ = json.NewEncoder(os.Stdout).Encode(rep)

	bad := rep.Errors > 0 || rep.Status[http.StatusOK] != rep.Requests
	if *expect != "" {
		allowed := regexp.MustCompile(`^(` + *expect + `)$`)
		for c, cnt := range rep.Cache {
			if cnt > 0 && !allowed.MatchString(c) {
				bad = true
			}
		}
	}
	if bad {
		os.Exit(1)
	}
}

func run(rawURL string, n int, timeout time.Duration) (*report, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "http" || u.Host == "" {
		return nil, fmt.Errorf("invalid -url %q (http://host[:port]/path)", rawURL)
	}
	if n < 1 {
		return nil, errors.New("-n must be positive")
	}
	addr := u.Host
	if u.Port() == "" {
		addr = net.JoinHostPort(u.Hostname(), "80")
	}
	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: barq-herd\r\nConnection: close\r\n\r\n", u.RequestURI(), u.Host)

	// الاتصالات كلها مفتوحة قبل الإطلاق: زمن الـ TCP handshake لا يفرّق وصول الطلبات
	conns := make([]net.Conn, n)
	for i := range conns {
		c, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			for _, c := range conns[:i] {
				c.Close()
			}
			return nil, fmt.Errorf("dial %d/%d: %w", i+1, n, err)
		}
		conns[i] = c
	}

	results := make([]result, n)
	start := make(chan struct{})
	var ready, done sync.WaitGroup
	ready.Add(n)
	done.Add(n)
	for i, c := range conns {
		go func() {
			defer done.Done()
			defer c.Close()
			ready.Done()
			<-start
			results[i] = do(c, req, timeout)
		}()
	}
	ready.Wait()
	t0 := time.Now()
	close(start)
	done.Wait()
	wall := time.Since(t0)

	rep := summarize("herd", results, wall)
	return rep, nil
}

// summarize يجمع النتائج في تقرير.
func summarize(mode string, results []result, wall time.Duration) *report {
	rep := &report{Mode: mode, Requests: len(results), Status: map[int]int{}, Cache: map[string]int{}, WallMs: msf(wall)}
	gens := map[string]bool{}
	lat := make([]time.Duration, 0, len(results))
	for _, r := range results {
		if r.err != nil {
			rep.Errors++
			if rep.FirstError == "" {
				rep.FirstError = r.err.Error()
			}
			continue
		}
		rep.Status[r.status]++
		rep.Cache[r.cache]++
		gens[r.gen] = true
		lat = append(lat, r.latency)
	}
	rep.Bodies = len(gens)
	if len(lat) > 0 {
		slices.Sort(lat)
		rep.P50ms = msf(percentile(lat, 0.50))
		rep.P99ms = msf(percentile(lat, 0.99))
		rep.MaxMs = msf(lat[len(lat)-1])
	}
	served := rep.Cache["HIT"] + rep.Cache["STALE"] + rep.Cache["STALE-ERROR"]
	if served+rep.Cache["MISS"] > 0 {
		rep.HitRatio = float64(served) / float64(served+rep.Cache["MISS"])
	}
	return rep
}

func do(c net.Conn, req string, timeout time.Duration) result {
	t := time.Now()
	_ = c.SetDeadline(t.Add(timeout))
	if _, err := io.WriteString(c, req); err != nil {
		return result{err: err}
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return result{err: err}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return result{err: err}
	}
	r := result{status: resp.StatusCode, cache: resp.Header.Get("X-Barq-Cache"), latency: time.Since(t)}
	if m := genRe.FindSubmatch(body); m != nil {
		r.gen = string(m[1])
	}
	return r
}

// percentile بطريقة nearest-rank على شريحة مرتبة
func percentile(sorted []time.Duration, p float64) time.Duration {
	i := int(float64(len(sorted))*p+0.5) - 1
	return sorted[min(max(i, 0), len(sorted)-1)]
}

func msf(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
