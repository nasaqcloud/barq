package serve

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
)

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// ── sentinel ─────────────────────────────────────────────────────────────────
// يراقب هل بدأ رد الزائر: بعد أول بايت لا يمكن fail-open، وقبله يمكن.

type sentinel struct {
	http.ResponseWriter
	wrote bool
}

func (s *sentinel) WriteHeader(code int) {
	s.wrote = true
	s.ResponseWriter.WriteHeader(code)
}

func (s *sentinel) Write(b []byte) (int, error) {
	s.wrote = true
	return s.ResponseWriter.Write(b)
}

func (s *sentinel) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack يُمرَّر كما هو: ReverseProxy يحتاجه لترقية البروتوكول (101، WebSocket).
func (s *sentinel) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := s.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("barq serve: ResponseWriter لا يدعم Hijack")
	}
	s.wrote = true
	return hj.Hijack()
}

func (s *sentinel) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// ── relay ────────────────────────────────────────────────────────────────────
// ResponseWriter لنداء معالج العقد في العملية. رد 200 (HIT/STALE/STALE-ERROR) يُترجَم
// ويُبثّ للزائر مباشرةً بلا تجميع؛ أي رد آخر (JSON صغير) يُهمَل ويُعاد رمزه للمتصل.

type edgeReply struct {
	status int
	header http.Header
	served bool // 200: قُدِّم للزائر بالكامل
}

type relay struct {
	visitor *sentinel
	hdr     http.Header
	out     io.Writer
	reply   edgeReply
	decided bool
}

func (rl *relay) Header() http.Header {
	if rl.hdr == nil {
		rl.hdr = make(http.Header)
	}
	return rl.hdr
}

func (rl *relay) WriteHeader(code int) {
	if rl.decided {
		return
	}
	rl.decided = true
	rl.reply.status = code
	if code != http.StatusOK {
		rl.out = io.Discard // BYPASS/MISS/404: الجسم رسالة خطأ JSON لا تخص الزائر
		return
	}

	// المحرك يرد 200 دائمًا للصفحة المخزنة، وحالتها الأصلية في X-Barq-Status (docs/api.md).
	out := rl.visitor.Header()
	for k, vs := range rl.hdr {
		if internalRespHeaders[strings.ToLower(k)] {
			continue
		}
		out[k] = slices.Clone(vs)
	}
	status := http.StatusOK
	if s, err := strconv.Atoi(rl.hdr.Get("X-Barq-Status")); err == nil && s > 0 {
		status = s
	}
	if status == http.StatusNotModified {
		// 304 لا يحمل جسمًا ولا طولًا، ويحمل ETag (وهذا سبب أن barq.lua لا يستخدم ngx.exit(304)).
		out.Del("Content-Length")
		rl.visitor.WriteHeader(http.StatusNotModified)
		rl.out = io.Discard
		rl.reply.served = true
		return
	}
	rl.visitor.WriteHeader(status)
	rl.out = rl.visitor
	rl.reply.served = true
}

func (rl *relay) Write(b []byte) (int, error) {
	if !rl.decided {
		rl.WriteHeader(http.StatusOK)
	}
	return rl.out.Write(b)
}

func (rl *relay) Flush() {
	if rl.reply.served {
		rl.visitor.Flush()
	}
}

func (rl *relay) finish() {
	if !rl.decided {
		rl.reply.status = http.StatusInternalServerError // معالج لم يكتب شيئًا: نعامله فشلًا
	}
	rl.reply.header = rl.Header()
}

// ── capture ──────────────────────────────────────────────────────────────────
// ResponseWriter لرد المصدر: يخدم الزائر ويجمع نسخة للتخزين بحد max_body_mb
// (دور header_filter + body_filter في barq.lua).

type capture struct {
	visitor     *sentinel
	limit       int64
	cache       string // X-Barq-Cache الذي يراه الزائر
	hold        bool   // احجز الرد حتى تُعرف حالته (stale_if_error)
	passthrough bool   // بلا تجميع: لا تخزين لهذا الرد

	hdr      http.Header
	header   http.Header // هيدرات رد المصدر كما وصلت (للتخزين)
	status   int
	buf      bytes.Buffer
	overflow bool
	failed   bool
	wrote    bool
	decided  bool
	gone     bool // أُلغي الرد المحجوز (قُدِّمت نسخة احتياطية بدلًا منه)
}

func (c *capture) Header() http.Header {
	if c.hdr == nil {
		c.hdr = make(http.Header)
	}
	return c.hdr
}

func (c *capture) WriteHeader(code int) {
	if c.decided {
		return
	}
	c.decided = true
	c.status = code
	c.header = c.Header().Clone()
	if c.hold && code >= 500 {
		// نسخة احتياطية موجودة: خطأ المصدر يُحجب حتى تُجرَّب STALE-ERROR.
		c.failed = true
		return
	}
	c.emit()
}

// emit يكتب هيدرات رد المصدر للزائر بعد حذف ما يخص المحرك (SPEC §6.3).
func (c *capture) emit() {
	out := c.visitor.Header()
	for k, vs := range c.hdr {
		if strings.HasPrefix(strings.ToLower(k), "x-barq-") {
			continue // هيدرات المصدر الموجَّهة للمحرك لا تصل الزائر
		}
		if strings.EqualFold(k, "Vary") {
			if vs = publicVary(vs); len(vs) == 0 {
				continue
			}
		}
		out[k] = slices.Clone(vs)
	}
	if c.cache != "" {
		out.Set("X-Barq-Cache", c.cache)
	}
	c.wrote = true
	c.visitor.WriteHeader(c.status)
}

// publicVary يحذف هيدرات برق الداخلية من Vary: Apache يضيف Barq-Proof بنفسه حين يقرؤه شرط في إعداده، فيكشف
// للزائر اسم هيدر الإثبات.
func publicVary(values []string) []string {
	var out []string
	for _, v := range values {
		var kept []string
		for _, f := range strings.Split(v, ",") {
			f = strings.TrimSpace(f)
			if l := strings.ToLower(f); f != "" && !strings.HasPrefix(l, "barq-") && !strings.HasPrefix(l, "x-barq-") {
				kept = append(kept, f)
			}
		}
		if len(kept) > 0 {
			out = append(out, strings.Join(kept, ", "))
		}
	}
	return out
}

func (c *capture) Write(b []byte) (int, error) {
	if !c.decided {
		c.WriteHeader(http.StatusOK)
	}
	if !c.wrote {
		c.collect(b) // محجوز: لا شيء للزائر بعد
		return len(b), nil
	}
	if !c.passthrough {
		c.collect(b)
	}
	return c.visitor.Write(b)
}

// collect يجمع نسخة للتخزين؛ ما تجاوز الحد لا يُجمَع أصلًا (نفس MAX_BODY في barq.lua).
func (c *capture) collect(b []byte) {
	if c.overflow {
		return
	}
	if int64(c.buf.Len()+len(b)) > c.limit {
		c.overflow = true
		c.buf.Reset()
		return
	}
	c.buf.Write(b)
}

func (c *capture) Flush() {
	if c.wrote {
		c.visitor.Flush()
	}
}

// Hijack لترقية البروتوكول (WebSocket): لا كاش ولا تجميع في هذا المسار.
func (c *capture) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c.wrote = true
	c.decided = true
	return c.visitor.Hijack()
}

// originFailed: تعذّر الوصول للمصدر (ErrorHandler). في وضع الحجز نصمت كي تُجرَّب STALE-ERROR.
func (c *capture) originFailed() {
	c.failed = true
	c.decided = true
	if c.hold || c.wrote {
		return
	}
	c.wrote = true
	c.visitor.WriteHeader(http.StatusBadGateway)
}

func (c *capture) done() {
	if c.status == 0 {
		c.failed = true
	}
}

// flush يُفرغ الرد المحجوز إلى الزائر (لا نسخة احتياطية، أو لم يكن محجوزًا أصلًا).
func (c *capture) flush() {
	if c.wrote || c.gone {
		return
	}
	if c.status == 0 {
		c.wrote = true
		c.visitor.WriteHeader(http.StatusBadGateway)
		return
	}
	c.emit()
	if c.buf.Len() > 0 {
		_, _ = c.visitor.Write(c.buf.Bytes())
	}
}

func (c *capture) discard() {
	c.gone = true
	c.buf.Reset()
}

// ── discardWriter ────────────────────────────────────────────────────────────
// ResponseWriter لنداء /_barq/store: لا زائر ينتظر، يهمّنا الرمز والسبب فقط.

type discardWriter struct {
	header http.Header
	code   int
}

func (d *discardWriter) Header() http.Header         { return d.header }
func (d *discardWriter) Write(b []byte) (int, error) { return len(b), nil }
func (d *discardWriter) WriteHeader(code int) {
	if d.code == 0 {
		d.code = code
	}
}
