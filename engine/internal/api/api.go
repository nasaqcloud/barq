// Package api يعرّض واجهات المحرك عبر HTTP: واجهة الـ edge على Unix socket (SPEC §6.1)،
// ولاحقًا واجهة الإدارة على منفذ محلي (§6.2).
package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"barq/engine/internal/revalidate"
	"barq/engine/internal/rules"
	"barq/engine/internal/serve"
	"barq/engine/internal/singleflight"
	"barq/engine/internal/store"
	"barq/engine/internal/tags"
)

// lockTTL عمر قفل singleflight: SPEC §5.2 (barq:lock:<key> بـ TTL 30s).
const lockTTL = 30 * time.Second

// revalidateBackoff مدة الامتناع عن تجديد مفتاح فشل تجديده (المصدر معطل).
const revalidateBackoff = 10 * time.Second

// Version يُضبط وقت البناء عبر -ldflags.
var Version = "dev"

// Server يملك حالة واجهة edge. القواعد خلف مؤشر ذري كي تُبدَّل حيًا دون قفل (SPEC §11: تبديل ذري).
type Server struct {
	cfg         atomic.Pointer[rules.Config]
	store       store.Store
	tags        *tags.Manager
	sf          *singleflight.Group
	reval       *revalidate.Queue
	fetcher     Fetcher      // nil = لا تجديد خلفي؛ المنتهية تُعامل كـ MISS
	limiter     *rateLimiter // توكن الإدارة؛ لكل موقع حده في siteLimits
	guard       keyGuard
	tagWarn     tagWarner
	stats       counters
	siteLimits  siteLimiters
	siteStatsBy siteCounters
	frags       fragments
	rules       *rulesFile // nil = /rules غير مفعّل (اختبارات)
	// serveStats عدّادات مسار serve (ADR-010)؛ nil = المستمع غير مُشغَّل فلا مقاييس له.
	serveStats func() serve.Counters
	access     *slog.Logger // سجل الوصول؛ nil = معطّل
	logger     *slog.Logger
	started    time.Time
	now        func() time.Time
}

// New يبني الخادم. logger اختياري.
func New(cfg *rules.Config, st store.Store, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := &Server{
		store:   st,
		tags:    tags.New(st),
		sf:      singleflight.New(lockTTL),
		reval:   revalidate.NewQueue(max(cfg.Engine.RevalidateQueueMax, 1), revalidateBackoff),
		limiter: newRateLimiter(purgeRatePerSec),
		frags:   fragments{inflight: make(map[string]*fragCall), backoff: make(map[string]time.Time)},
		tagWarn: tagWarner{limit: tagWarnPages},
		logger:  logger,
		started: time.Now(),
		now:     time.Now,
	}
	s.cfg.Store(cfg)
	return s
}

// MaxBodyBytes حد جسم الصفحة القابل للتخزين من الإعداد الجاري (store.max_body_mb).
// يقرؤه مسار serve كي لا يجمع ما لن يُخزَّن، ويتبع إعادة التحميل الحيّ.
func (s *Server) MaxBodyBytes() int64 { return s.cfg.Load().Store.MaxBodyBytes() }

// EnableServeMetrics يضم عدّادات مسار serve إلى GET /metrics. بدونه لا تظهر سلاسل barq_serve_*
// إطلاقًا، فمخرجات /metrics لتثبيت بلا serve تبقى كما هي حرفيًا.
func (s *Server) EnableServeMetrics(src interface{ Snapshot() serve.Counters }) {
	s.serveStats = src.Snapshot
}

// SetConfig يستبدل القواعد ذريًا؛ الطلبات الجارية تكمل بالقديمة.
func (s *Server) SetConfig(cfg *rules.Config) { s.cfg.Store(cfg) }

// EdgeHandler موجّه واجهة edge ↔ engine.
func (s *Server) EdgeHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("POST /_barq/lookup", s.withAccessLog(s.handleLookup))
	mux.HandleFunc("POST /_barq/store", s.handleStore)
	mux.HandleFunc("POST /_barq/fallback", s.withAccessLog(s.handleFallback))
	return mux
}

// handleHealth يرد 200 دائمًا ما دام المحرك يعمل؛ تعطل المخزن يظهر في الحقول
// (المحرك يعمل fail-open بدونه، فليس سببًا لاعتباره ميتًا).
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 300*time.Millisecond)
	defer cancel()
	status, storeState := "ok", "ok"
	if err := s.store.Ping(ctx); err != nil {
		status, storeState = "degraded", "down"
	}
	out := map[string]any{
		"status":   status,
		"store":    storeState,
		"version":  Version,
		"uptime_s": int(time.Since(s.started).Seconds()),
	}
	if st, ok := s.store.(interface{ Warning(context.Context) string }); ok {
		if msg := st.Warning(ctx); msg != "" {
			out["store_warning"] = msg
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError رد خطأ موحّد مع سبب قابل للقراءة آليًا في X-Barq-Reason.
func writeError(w http.ResponseWriter, status int, reason string) {
	w.Header().Set("X-Barq-Reason", reason)
	writeJSON(w, status, map[string]string{"error": reason})
}
