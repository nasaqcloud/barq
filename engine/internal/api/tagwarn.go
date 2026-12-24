package api

import (
	"context"
	"strings"
	"sync"
	"time"

	"barq/engine/internal/store"
	"barq/engine/internal/tags"
)

// تحذير تضخم الوسوم (SPEC §12): وسم يحمل أكثر من tagWarnPages صفحة يجعل purge hard ثقيلًا ويشير غالبًا إلى وسم
// عام بالخطأ (مثل type:post على كل مقال). يُفحص بعد التخزين في الخلفية (SCARD لكل وسم، O(1))، ويُسجَّل مرة كل ساعة
// للوسم. site ووسم الرابط والوسوم الداخلية مستثناة: الأول يحمل كل الصفحات بطبيعته.
const tagWarnPages int64 = 100_000

const tagWarnEvery = time.Hour

type tagWarner struct {
	limit int64 // tagWarnPages؛ يُغيَّر في الاختبارات قبل أي تخزين
	mu    sync.Mutex
	last  map[string]time.Time
}

// due صحيح إن لم يُحذَّر للوسم خلال الساعة الأخيرة.
func (w *tagWarner) due(now time.Time, tag string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.last == nil || len(w.last) > 10_000 {
		w.last = make(map[string]time.Time)
	}
	if now.Sub(w.last[tag]) < tagWarnEvery {
		return false
	}
	w.last[tag] = now
	return true
}

// checkTagSizes يُستدعى في الخلفية بعد Put ناجح بوسوم الصفحة ولحظة التخزين. المخزن يُمرَّر
// صراحةً: المهمة تفحص الوسوم في المخزن الذي خزّنت فيه فعلًا، لا في ما قد يصير إليه الحقل بعدها.
func (s *Server) checkTagSizes(st store.Store, now time.Time, entryTags []string) {
	var check []string
	for _, t := range entryTags {
		if t != tags.Site && !strings.HasPrefix(t, tags.URLPrefix) && !strings.HasPrefix(t, tags.ReservedPrefix) {
			check = append(check, t)
		}
	}
	if len(check) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	sizes, err := st.TagSizes(ctx, check)
	if err != nil {
		return // تحذير فقط: فشل المخزن يظهر في مسارات أخرى
	}
	for i, n := range sizes {
		if n > s.tagWarn.limit && s.tagWarn.due(now, check[i]) {
			s.stats.tagWarnings.Add(1)
			s.logger.Warn("tag indexes too many pages; purge hard on it is slow and it may be tagged too widely",
				"tag", check[i], "pages", n, "limit", s.tagWarn.limit)
		}
	}
}

// reportTagOverflow يميّز صفحة تجاوزت حد الوسوم وعولجت عند المصدر (اصطلاح overflow من Nasaq Cache) من قصّ
// غير معالَج: المصدر أرسل أكثر من MaxPerPage فأسقط المحرك الزائد، وتعديل عنصر سقط وسمه لن يجدّد الصفحة حتى
// ينتهي عمرها. الأول مقياس فقط؛ الثاني مقياس وتحذير مرة كل ساعة للموقع.
func (s *Server) reportTagOverflow(now time.Time, host, uri string, dropped int, overflow bool) {
	switch {
	case dropped > 0:
		s.stats.tagTruncated.Add(1)
		if s.tagWarn.due(now, "truncate:"+host) {
			s.logger.Warn("source sent more tags than the limit; extra tags were dropped, so edits to those items will not refresh this page until it expires",
				"host", host, "uri", uri, "dropped", dropped, "limit", tags.MaxPerPage, "overflow_marked", overflow)
		}
	case overflow:
		s.stats.tagOverflowPages.Add(1)
	}
}

// reportUnkeyedVary يخبر المدير لماذا لا يُكيَّش موقعه، مرة كل ساعة لكل موقع وهيدر.
func (s *Server) reportUnkeyedVary(now time.Time, host, uri, field string) {
	if s.tagWarn.due(now, "vary:"+host+":"+strings.ToLower(field)) {
		s.logger.Warn("page not stored: its Vary header names a request header that is not part of the cache key; add the matching key.vary_by, or key.ignore_vary if the page does not depend on it",
			"host", host, "uri", uri, "vary", field)
	}
}
