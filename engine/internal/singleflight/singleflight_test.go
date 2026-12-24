package singleflight

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLeaderAndFollowers(t *testing.T) {
	g := New(30 * time.Second)
	now := time.Now()

	leader, isLeader := g.Acquire(now, "k", "meta")
	if !isLeader || len(leader.Token) != 32 || leader.Meta != "meta" {
		t.Fatalf("first acquire: leader=%v token=%q", isLeader, leader.Token)
	}
	follower, isLeader := g.Acquire(now, "k", nil)
	if isLeader || follower != leader {
		t.Fatal("second acquire should join the running call")
	}
	if _, isLeader := g.Acquire(now, "other", nil); !isLeader {
		t.Fatal("different key should get its own leader")
	}

	go g.Done(leader, true)
	ok, finished := follower.Wait(context.Background(), time.Second)
	if !ok || !finished {
		t.Fatalf("follower wait = %v, %v", ok, finished)
	}
	if _, running := g.Running(now, "k"); running {
		t.Fatal("call still running after Done")
	}
	// بعد الانتهاء يصبح الطالب التالي قائدًا جديدًا برمز جديد
	next, isLeader := g.Acquire(now, "k", nil)
	if !isLeader || next.Token == leader.Token {
		t.Fatal("next acquire after Done should lead with a fresh token")
	}
}

// معيار المرحلة 5 مصغّرًا: 1000 طالب متزامن → قائد واحد.
func TestThousandConcurrentOneLeader(t *testing.T) {
	const n = 1000
	g := New(30 * time.Second)
	var leaders atomic.Int32
	var served atomic.Int32
	var acquired atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			c, lead := g.Acquire(time.Now(), "hot", nil)
			acquired.Add(1)
			if lead {
				leaders.Add(1)
				// المصدر ما زال يولّد الصفحة حتى يصل الجميع؛ مهلة ثابتة هنا تجعل الاختبار رهين جدولة
				// الـ goroutines (تحت -race وحمل المعالج يصل بعضها بعد Done فيقود طلبًا جديدًا مشروعًا)
				deadline := time.Now().Add(5 * time.Second)
				for acquired.Load() < n && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
				g.Done(c, true)
				served.Add(1)
				return
			}
			if ok, _ := c.Wait(context.Background(), 5*time.Second); ok {
				served.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if leaders.Load() != 1 || served.Load() != 1000 {
		t.Fatalf("leaders=%d served=%d", leaders.Load(), served.Load())
	}
}

func TestFailedCallReleasesFollowers(t *testing.T) {
	g := New(time.Minute)
	c, _ := g.Acquire(time.Now(), "k", nil)
	f, _ := g.Acquire(time.Now(), "k", nil)
	g.Done(c, false)
	if ok, finished := f.Wait(context.Background(), time.Second); ok || !finished {
		t.Fatalf("uncacheable result: ok=%v finished=%v", ok, finished)
	}
}

func TestWaitTimeoutAndCancel(t *testing.T) {
	g := New(time.Minute)
	c, _ := g.Acquire(time.Now(), "k", nil)
	if ok, finished := c.Wait(context.Background(), 10*time.Millisecond); ok || finished {
		t.Fatal("wait should time out")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if ok, finished := c.Wait(ctx, time.Minute); ok || finished {
		t.Fatal("cancelled wait should return immediately")
	}
}

func TestLookupValidatesToken(t *testing.T) {
	g := New(time.Minute)
	now := time.Now()
	c, _ := g.Acquire(now, "k", nil)
	if _, ok := g.Lookup(now, "k", c.Token); !ok {
		t.Fatal("valid token rejected")
	}
	if _, ok := g.Lookup(now, "k", "forged"); ok {
		t.Fatal("forged token accepted")
	}
	if _, ok := g.Lookup(now, "other", c.Token); ok {
		t.Fatal("token accepted for another key")
	}
	if _, ok := g.Lookup(now.Add(2*time.Minute), "k", c.Token); ok {
		t.Fatal("expired token accepted")
	}
}

// قائد انقطع دون إبلاغ: بعد انتهاء عمر القفل يتولى طالب جديد، ويُحرَّر منتظرو القديم.
func TestExpiredLeaderIsReplaced(t *testing.T) {
	g := New(time.Second)
	now := time.Now()
	dead, _ := g.Acquire(now, "k", nil)
	fresh, lead := g.Acquire(now.Add(2*time.Second), "k", nil)
	if !lead || fresh == dead {
		t.Fatal("expired leader not replaced")
	}
	if ok, finished := dead.Wait(context.Background(), time.Second); ok || !finished {
		t.Fatal("followers of dead leader not released")
	}
	// Done متأخر من القائد الميت لا يمس الطلب الجديد
	g.Done(dead, true)
	if _, running := g.Running(now.Add(2*time.Second), "k"); !running {
		t.Fatal("stale Done finished the new call")
	}
}

func TestSweepExpiredCalls(t *testing.T) {
	g := New(time.Second)
	now := time.Now()
	for i := 0; i < 1100; i++ {
		g.Acquire(now, fmt.Sprint(i), nil)
	}
	g.Acquire(now.Add(2*time.Second), "new", nil)
	if g.Len() != 1 {
		t.Fatalf("expired calls not swept: %d", g.Len())
	}
}
