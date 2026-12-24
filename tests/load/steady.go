package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type steadyOpts struct {
	url      string
	pages    int
	rate     int
	duration time.Duration
	workers  int
	timeout  time.Duration
}

// steady حمل ثابت (SPEC §11 «صفحات مكيّشة متنوعة» و«purge مستمر»): موزّع يطلق رمزًا كل 1/rate ثانية، والعمال
// يأخذون الرموز ويطلبون صفحة بالتناوب. إن لم يلحق العمال بالمعدل تُسقط الرموز الزائدة، فيظهر ذلك في rps الفعلي.
func steady(o steadyOpts) (*report, error) {
	if u, err := url.Parse(strings.ReplaceAll(o.url, "{i}", "0")); err != nil || u.Scheme != "http" || u.Host == "" {
		return nil, fmt.Errorf("invalid -url %q", o.url)
	}
	if o.pages < 1 || o.rate < 1 || o.workers < 1 || o.duration <= 0 {
		return nil, errors.New("-pages, -rate, -workers and -duration must be positive")
	}
	client := &http.Client{
		Timeout: o.timeout,
		Transport: &http.Transport{
			MaxIdleConns:        o.workers,
			MaxIdleConnsPerHost: o.workers,
			DisableCompression:  true, // الجسم كما يصل؛ لا نفك ضغطًا في العميل
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	tokens := make(chan int, o.workers)
	var mu sync.Mutex
	var results []result
	var wg sync.WaitGroup
	for range o.workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local := make([]result, 0, 1024)
			for i := range tokens {
				local = append(local, get(client, strings.ReplaceAll(o.url, "{i}", strconv.Itoa(i%o.pages))))
			}
			mu.Lock()
			results = append(results, local...)
			mu.Unlock()
		}()
	}

	t0 := time.Now()
	interval := time.Second / time.Duration(o.rate)
	next := t0
	for i := 0; time.Since(t0) < o.duration; i++ {
		select {
		case tokens <- i:
		default: // العمال مشغولون: الطلب يسقط ولا يتراكم خلفهم
		}
		next = next.Add(interval)
		if d := time.Until(next); d > 0 {
			time.Sleep(d)
		}
	}
	close(tokens)
	wg.Wait()
	wall := time.Since(t0)
	rep := summarize("steady", results, wall)
	rep.RPS = float64(len(results)) / wall.Seconds()
	return rep, nil
}

func get(c *http.Client, u string) result {
	t := time.Now()
	resp, err := c.Get(u)
	if err != nil {
		return result{err: err}
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return result{err: err}
	}
	return result{status: resp.StatusCode, cache: resp.Header.Get("X-Barq-Cache"), latency: time.Since(t)}
}
