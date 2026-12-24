package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"barq/engine/internal/rules"
	"barq/engine/internal/store"
)

// SPEC §11 «امتلاء التخزين»: تجاوز الحد يُنظَّف قبل موعد الدورة الكاملة (فحص الضغط)، إلى ما تحت الحد.
func TestJanitorPressureSweep(t *testing.T) {
	old := pressureEvery
	pressureEvery = 20 * time.Millisecond
	t.Cleanup(func() { pressureEvery = old })

	st := store.NewMemory()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body := make([]byte, 1<<20) // 1 MiB لكل صفحة
	for i := range 12 {
		e := &store.Entry{Key: fmt.Sprintf("%064d", i), Status: 200, TTL: time.Hour, Stale: time.Hour,
			CreatedAt: time.Now(), Bodies: map[string][]byte{store.Identity: body}}
		if err := st.Put(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	// الحد 10 MiB مباشرة (max_total_gb بالجيجا أكبر من صفحات الاختبار)
	cfg := rules.StoreConfig{Backend: "memory", MaxTotalGB: 1, SweepIntervalS: 3600, OrphanSweepIntervalS: 3600}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	done := make(chan struct{})
	go func() { runJanitorWithLimit(ctx, st, cfg, 10<<20, logger); close(done) }()

	deadline := time.Now().Add(2 * time.Second)
	for {
		u, _ := st.Usage(ctx)
		if u.Bytes <= 10<<20 {
			if u.Bytes > 9<<20 {
				t.Fatalf("evicted below 90%%: %d", u.Bytes)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still over limit: %d bytes", u.Bytes)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}
