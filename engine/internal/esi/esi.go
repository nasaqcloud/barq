// Package esi يحلل علامات الأجزاء الديناميكية في الصفحة ويجمّعها (SPEC §7.1، ADR-006).
//
// الصيغة تعليقات HTML تحيط بمحتوى الجزء كما ولّده المصدر:
//
//	<!--barq:include src="/_barq/frag/views_counter?post_id=123" ttl="60"-->1,204<!--/barq:include-->
//
// الزائر على MISS يرى المحتوى المولَّد فورًا (لا حاجة لتجميع في الـ edge)، والمحرك عند التقديم يستبدل
// ما بين العلامتين بالجزء المخزن مستقلًا. التعليقات لا تغيّر شجرة DOM حيثما وقعت.
package esi

import (
	"bytes"
	"context"
	"regexp"
	"strconv"

	"barq/engine/internal/store"
)

var (
	openTag  = []byte("<!--barq:include")
	openEnd  = []byte("-->")
	closeTag = []byte("<!--/barq:include-->")
)

// SrcPrefix المسار الوحيد المسموح للأجزاء: الـ edge يخدمه على الـ socket الداخلي فقط.
const SrcPrefix = "/_barq/frag/"

// srcPattern اسم الجزء ثم استعلام اختياري بلا مسافات ولا علامات تنصيص أو أقواس (لا حقن في الطلب الداخلي).
var srcPattern = regexp.MustCompile(`^/_barq/frag/[A-Za-z0-9_-]{1,64}(\?[^\s"'<>\\]*)?$`)

// maxSrcLen حد طول الرابط الداخلي (regexp في Go لا يقبل تكرارًا فوق 1000).
const maxSrcLen = 1100

// DefaultTTL لعلامة بلا ttl صالح.
const DefaultTTL = 60

// Contains فحص رخيص قبل Scan: أغلب الصفحات بلا أجزاء.
func Contains(body []byte) bool { return bytes.Contains(body, openTag) }

// Scan يجد الأجزاء بمسح خطي واحد، حتى max جزءًا (ما بعده يبقى محتواه المولَّد كما هو).
// العلامة المعطوبة (بلا إغلاق، أو src غير مسموح، أو جزء داخل جزء) تُترك نصًا كما هي ولا تُجمَّع.
func Scan(body []byte, max int) []store.Include {
	var out []store.Include
	for i := 0; len(out) < max; {
		s := bytes.Index(body[i:], openTag)
		if s < 0 {
			break
		}
		s += i
		attrsEnd := bytes.Index(body[s+len(openTag):], openEnd)
		if attrsEnd < 0 {
			break
		}
		attrs := body[s+len(openTag) : s+len(openTag)+attrsEnd]
		start := s + len(openTag) + attrsEnd + len(openEnd)
		end := bytes.Index(body[start:], closeTag)
		if end < 0 {
			break
		}
		content := body[start : start+end]
		i = start // العلامة التالية تُبحث بعد الفتح؛ الصالحة تقفز بعد الإغلاق أدناه
		if bytes.Contains(content, openTag) {
			continue // تداخل غير مدعوم: الداخلية ستُفحص في الدورة التالية
		}
		src, ttl, ok := parseAttrs(attrs)
		if !ok {
			continue
		}
		out = append(out, store.Include{Start: start, End: start + end, Src: src, TTL: ttl})
		i = start + end + len(closeTag)
	}
	return out
}

// parseAttrs يقرأ src="…" وttl="…" من داخل علامة الفتح.
func parseAttrs(attrs []byte) (src string, ttl int, ok bool) {
	ttl = DefaultTTL
	for len(attrs) > 0 {
		attrs = bytes.TrimLeft(attrs, " \t\r\n")
		eq := bytes.IndexByte(attrs, '=')
		if eq <= 0 || eq+1 >= len(attrs) || attrs[eq+1] != '"' {
			break
		}
		name := string(bytes.TrimSpace(attrs[:eq]))
		rest := attrs[eq+2:]
		q := bytes.IndexByte(rest, '"')
		if q < 0 {
			return "", 0, false
		}
		val := string(rest[:q])
		attrs = rest[q+1:]
		switch name {
		case "src":
			src = val
		case "ttl":
			if n, err := strconv.Atoi(val); err == nil && n > 0 {
				ttl = n
			}
		}
	}
	return src, ttl, len(src) <= maxSrcLen && srcPattern.MatchString(src)
}

// Resolver يعيد محتوى الجزء الحالي، أو false ليبقى المحتوى المولَّد مع الصفحة.
type Resolver func(ctx context.Context, inc store.Include) ([]byte, bool)

// Assemble يجلب كل الأجزاء بالتوازي حتى انتهاء ctx، ويبني الصفحة. الجزء الذي لم يُحل في الوقت
// (أو فشل) يبقى بمحتواه المولَّد — الصفحة لا تفشل ولا تنتظر أبطأ جزء (SPEC §7.1).
// العلامات نفسها تبقى في الناتج (تعليقات) كي يُعرف مصدر كل جزء عند التشخيص.
func Assemble(ctx context.Context, body []byte, incs []store.Include, resolve Resolver) []byte {
	if len(incs) == 0 {
		return body
	}
	type result struct {
		i    int
		data []byte
		ok   bool
	}
	// مخزَّنة بسعة كاملة: الجلب المتأخر بعد المهلة لا يعلق على قناة لا يقرأها أحد
	results := make(chan result, len(incs))
	for i, inc := range incs {
		go func() {
			data, ok := resolve(ctx, inc)
			results <- result{i, data, ok}
		}()
	}
	parts := make([][]byte, len(incs))
	resolved := make([]bool, len(incs)) // جزء فارغ صالح يختلف عن جزء لم يُحل
collect:
	for pending := len(incs); pending > 0; pending-- {
		select {
		case r := <-results:
			parts[r.i], resolved[r.i] = r.data, r.ok
		case <-ctx.Done():
			break collect // ما لم يصل بعد يبقى بمحتواه المولَّد
		}
	}

	size := len(body)
	for i, p := range parts {
		if resolved[i] {
			size += len(p) - (incs[i].End - incs[i].Start)
		}
	}
	out := make([]byte, 0, size)
	prev := 0
	for i, inc := range incs {
		out = append(out, body[prev:inc.Start]...)
		if resolved[i] {
			out = append(out, parts[i]...)
		} else {
			out = append(out, body[inc.Start:inc.End]...)
		}
		prev = inc.End
	}
	return append(out, body[prev:]...)
}
