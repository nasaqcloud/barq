package revalidate

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestEnqueueDedupesAndDropsOldest(t *testing.T) {
	q := NewQueue(3, time.Minute)
	for _, k := range []string{"a", "b", "a", "c"} {
		q.Enqueue(Job{Key: k})
	}
	if q.Len() != 3 {
		t.Fatalf("dedupe failed: len=%d", q.Len())
	}
	if !q.Enqueue(Job{Key: "d"}) || q.Dropped() != 1 || q.Len() != 3 {
		t.Fatalf("drop-oldest failed: len=%d dropped=%d", q.Len(), q.Dropped())
	}
	var got []string
	for {
		j, ok := q.pop()
		if !ok {
			break
		}
		got = append(got, j.Key)
	}
	if fmt.Sprint(got) != "[b c d]" {
		t.Fatalf("order = %v", got)
	}
	// "a" أُسقط فيمكن إضافته مجددًا
	if !q.Enqueue(Job{Key: "a"}) {
		t.Fatal("dropped key can't be re-enqueued")
	}
}

func TestRunProcessesAllAndBacksOffFailures(t *testing.T) {
	q := NewQueue(100, time.Minute)
	var done atomic.Int32
	var mu sync.Mutex
	var errs []string
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan struct{})
	go func() {
		q.Run(ctx, 4, func(_ context.Context, j Job) error {
			done.Add(1)
			if j.Key == "bad" {
				return errors.New("origin down")
			}
			return nil
		}, func(j Job, err error) {
			mu.Lock()
			errs = append(errs, j.Key+":"+err.Error())
			mu.Unlock()
		})
		close(finished)
	}()

	for i := 0; i < 50; i++ {
		q.Enqueue(Job{Key: fmt.Sprint(i)})
	}
	q.Enqueue(Job{Key: "bad"})
	deadline := time.Now().Add(2 * time.Second)
	for done.Load() < 51 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if done.Load() != 51 {
		t.Fatalf("processed %d/51", done.Load())
	}
	mu.Lock()
	if len(errs) != 1 || errs[0] != "bad:origin down" {
		t.Fatalf("errors = %v", errs)
	}
	mu.Unlock()
	// فشل → لا إعادة محاولة فورية
	if q.Enqueue(Job{Key: "bad"}) {
		t.Fatal("failed key re-enqueued during backoff")
	}
	q.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if !q.Enqueue(Job{Key: "bad"}) {
		t.Fatal("key still blocked after backoff")
	}
	cancel()
	<-finished
}

func TestBackoffMapIsPruned(t *testing.T) {
	q := NewQueue(10, time.Millisecond)
	past := time.Now().Add(-time.Hour)
	q.now = func() time.Time { return past }
	for i := 0; i < 5000; i++ {
		q.failed(fmt.Sprint(i))
	}
	q.now = time.Now
	q.failed("last")
	if len(q.backoff) != 1 {
		t.Fatalf("expired backoff entries kept: %d", len(q.backoff))
	}
}

func TestEdgeFetcher(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "edge.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var got *http.Request
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		if r.URL.Path == "/down" {
			w.WriteHeader(502)
			return
		}
		_, _ = w.Write([]byte("page"))
	})}
	go srv.Serve(ln)
	defer srv.Close()

	f := NewEdgeFetcher("unix:"+sock, time.Second)
	job := Job{Key: "k1", Host: "example.com", URI: "/news/1?a=1", Header: http.Header{"User-Agent": {"iPhone"}}}
	if err := f.Fetch(context.Background(), job, "tok"); err != nil {
		t.Fatal(err)
	}
	if got.Host != "example.com" || got.URL.RequestURI() != "/news/1?a=1" || got.Header.Get(HeaderKey) != "k1" ||
		got.Header.Get(HeaderToken) != "tok" || got.Header.Get("User-Agent") != "iPhone" || got.Header.Get("Cookie") != "" {
		t.Fatalf("request = %s %s %v", got.Host, got.URL, got.Header)
	}
	// Host الزائر المحفوظ يتقدم على server_name (localhost:8180 خلف منفذ منشور مثلًا)
	job.Header.Set("Host", "example.com:8180")
	if err := f.Fetch(context.Background(), job, "tok"); err != nil || got.Host != "example.com:8180" {
		t.Fatalf("replayed host = %q (err %v)", got.Host, err)
	}
	// الأجزاء: Host الصفحة، الجسم والهيدرات تعود للمحرك، وحد الحجم
	frag, err := f.FetchFragment(context.Background(), "example.com:8180", "/_barq/frag/views?post_id=1", 100)
	if err != nil || frag.Status != 200 || string(frag.Body) != "page" || got.Host != "example.com:8180" ||
		got.URL.RequestURI() != "/_barq/frag/views?post_id=1" {
		t.Fatalf("fragment = %+v host %q (err %v)", frag, got.Host, err)
	}
	if _, err := f.FetchFragment(context.Background(), "h", "/_barq/frag/x", 2); err == nil {
		t.Fatal("oversized fragment should be an error")
	}
	if _, err := NewEdgeFetcher(filepath.Join(t.TempDir(), "nope.sock"), time.Second).FetchFragment(context.Background(), "h", "/_barq/frag/x", 10); err == nil {
		t.Fatal("fragment dial failure should be an error")
	}
	if _, err := f.FetchFragment(context.Background(), "h", "%zz", 10); err == nil {
		t.Fatal("bad fragment URI should be an error")
	}
	if err := f.Fetch(context.Background(), Job{Key: "k", URI: "/down"}, "t"); err == nil {
		t.Fatal("5xx should be an error")
	}
	if err := NewEdgeFetcher(filepath.Join(t.TempDir(), "nope.sock"), time.Second).Fetch(context.Background(), job, "t"); err == nil {
		t.Fatal("dial failure should be an error")
	}
	if err := f.Fetch(context.Background(), Job{URI: "%zz"}, "t"); err == nil {
		t.Fatal("bad URI should be an error")
	}
}

// مسار socket محدود بـ 108 حرفًا؛ t.TempDir() قد يتجاوزه.
func shortTempDir(t *testing.T) string {
	t.Helper()
	d, err := makeShortDir()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeAll(d) })
	return d
}
