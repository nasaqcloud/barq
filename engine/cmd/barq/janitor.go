package main

import (
	"context"
	"log/slog"
	"syscall"
	"time"

	"barq/engine/internal/rules"
	"barq/engine/internal/store"
)

// orphanSweeper يطبقه المخزن الذي يملك ملفات على القرص (redisfs).
type orphanSweeper interface {
	SweepOrphans(ctx context.Context, minAge time.Duration) (int, error)
}

// memoryReliever يطبقه المخزن الذي له حد ذاكرة (redisfs).
type memoryReliever interface {
	RelieveMemory(ctx context.Context) (int, error)
	Warning(ctx context.Context) string
}

// maxStoreBytes الحد الفعلي للتخزين: max_total_gb أو 70% من القرص أيهما أقل (SPEC §12).
func maxStoreBytes(cfg rules.StoreConfig) int64 {
	limit := int64(cfg.MaxTotalGB) << 30
	var fs syscall.Statfs_t
	if cfg.Backend == "redisfs" && syscall.Statfs(cfg.BodyDir, &fs) == nil {
		if disk := int64(fs.Blocks) * int64(fs.Bsize) * 7 / 10; disk > 0 && disk < limit {
			limit = disk
		}
	}
	return limit
}

// pressureEvery فحص الحجم بين دورات التنظيف (قراءة عدّاد واحد من المخزن): SPEC §11 يطلب أن يعود الحجم تحت
// max_total_gb خلال 5 دقائق من تجاوزه، ودورة التنظيف الكاملة كل sweep_interval_s (10 دقائق افتراضيًا). متغير للاختبار.
var pressureEvery = 30 * time.Second

// runJanitor عامل التنظيف الدوري (SPEC §5.3 خطوة 4 و§10 المرحلة 4). يتوقف مع ctx.
func runJanitor(ctx context.Context, st store.Store, cfg rules.StoreConfig, logger *slog.Logger) {
	runJanitorWithLimit(ctx, st, cfg, maxStoreBytes(cfg), logger)
}

func runJanitorWithLimit(ctx context.Context, st store.Store, cfg rules.StoreConfig, maxBytes int64, logger *slog.Logger) {
	logger.Info("janitor started", "max_bytes", maxBytes, "every_s", cfg.SweepIntervalS)

	sweep := time.NewTicker(time.Duration(cfg.SweepIntervalS) * time.Second)
	orphans := time.NewTicker(time.Duration(cfg.OrphanSweepIntervalS) * time.Second)
	pressure := time.NewTicker(pressureEvery)
	defer sweep.Stop()
	defer orphans.Stop()
	defer pressure.Stop()

	warned := ""
	// checkMemory يُخرج الأقدم قبل أن يمتلئ Redis، ويحذّر من سياسة تطرد عدادات الإبطال (ADR-011)
	checkMemory := func() {
		if m, ok := st.(memoryReliever); ok {
			if n, err := m.RelieveMemory(ctx); err != nil {
				logger.Error("relieve store memory failed", "err", err)
			} else if n > 0 {
				logger.Info("store memory near its limit; evicted oldest pages", "evicted", n)
			}
			if msg := m.Warning(ctx); msg != warned {
				if warned = msg; msg != "" {
					logger.Warn(msg)
				}
			}
		}
	}
	checkMemory()

	runSweep := func(why string) {
		res, err := st.Sweep(ctx, time.Now(), maxBytes)
		if err != nil {
			logger.Error("sweep failed", "err", err)
			return
		}
		if res.Expired > 0 || res.Evicted > 0 {
			logger.Info("sweep", "trigger", why, "expired", res.Expired, "evicted", res.Evicted, "bytes", res.Bytes)
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-sweep.C:
			runSweep("interval")
		case <-pressure.C:
			checkMemory()
			// فوق الحد قبل موعد الدورة: تنظيف الآن (الإخراج إلى 90% من الحد، كما في Sweep)
			if u, err := st.Usage(ctx); err == nil && maxBytes > 0 && u.Bytes > maxBytes {
				runSweep("over_limit")
			}
		case <-orphans.C:
			sw, ok := st.(orphanSweeper)
			if !ok {
				continue
			}
			// دقيقة كاملة تكفي أي كتابة جارية لتسجّل metadata
			n, err := sw.SweepOrphans(ctx, time.Minute)
			if err != nil {
				logger.Error("orphan sweep failed", "err", err)
			} else if n > 0 {
				logger.Info("orphan sweep", "removed", n)
			}
		}
	}
}
