package api

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"time"
)

// سجل الوصول (SPEC §8 logging.access_log، المرحلة 8): سطر JSON لكل طلب lookup/fallback من الـ edge، بالمفتاح
// والحالة ونوع الكاش والعمر والزمن. منفصل عن سجل المحرك كي يُدوَّر ويُحلَّل وحده.

type accessKey struct{}

// accessEntry ما يعرفه المعالج فقط بعد فك جسم الطلب.
type accessEntry struct{ host, method, path string }

// SetAccessLog يفعّل سجل الوصول؛ nil يعطّله.
func (s *Server) SetAccessLog(l *slog.Logger) { s.access = l }

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(code int) {
	w.code = code
	w.ResponseWriter.WriteHeader(code)
}

func (s *Server) withAccessLog(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a := &accessEntry{}
		if s.access == nil {
			next(w, r.WithContext(context.WithValue(r.Context(), accessKey{}, a)))
			s.siteStatsBy.record(a.host, w.Header().Get("X-Barq-Cache"))
			return
		}
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, code: http.StatusOK}
		next(sw, r.WithContext(context.WithValue(r.Context(), accessKey{}, a)))
		h := sw.Header()
		s.siteStatsBy.record(a.host, h.Get("X-Barq-Cache"))
		age, _ := strconv.Atoi(h.Get("X-Barq-Age"))
		key := h.Get("X-Barq-Key")
		if key == "" { // fallback: المفتاح في الطلب لا في الرد
			key = r.Header.Get("X-Barq-Key")
		}
		s.access.LogAttrs(r.Context(), slog.LevelInfo, "access",
			slog.String("host", a.host),
			slog.String("method", a.method),
			slog.String("path", a.path),
			slog.String("key", key),
			slog.Int("status", sw.code),
			slog.String("cache", h.Get("X-Barq-Cache")),
			slog.String("reason", h.Get("X-Barq-Reason")),
			slog.Int("age", age),
			slog.Float64("ms", float64(time.Since(start).Microseconds())/1000),
		)
	}
}

// noteAccess يسجل ما فُك من طلب lookup لسطر الوصول وعدّادات الموقع.
func noteAccess(ctx context.Context, host, method, path string) {
	if a, ok := ctx.Value(accessKey{}).(*accessEntry); ok {
		a.host, a.method, a.path = host, method, path
	}
}
