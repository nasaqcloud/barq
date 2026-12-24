// Package lookup يبني مفتاح الكاش (SPEC §5.6):
// sha256(host + path + query_sorted_allowed + variant)، ويُضاف السكيم لزيارات http وحدها (ADR-011).
package lookup

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// Request الحقول التي يدخل منها شيء في المفتاح.
type Request struct {
	Host   string
	Path   string
	Query  string // خام بلا "?"
	Header http.Header
}

// Key يعيد مفتاح الكاش. الطريقة ليست جزءًا منه: HEAD يخدم من كاش GET.
func Key(req Request, ignoreQuery, varyBy []string) string {
	h := sha256.New()
	// الفاصل \x00 لا يظهر في host/path/query صالحة، فلا تصادم بين الحقول المتجاورة
	h.Write([]byte(NormalizeHost(req.Host)))
	h.Write([]byte{0})
	h.Write([]byte(req.Path))
	h.Write([]byte{0})
	h.Write([]byte(NormalizeQuery(req.Query, ignoreQuery)))
	h.Write([]byte{0})
	h.Write([]byte(Variant(req.Header, varyBy)))
	if PlainHTTP(req.Header) {
		h.Write([]byte("\x00http"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// PlainHTTP صحيح لزيارة وصلت بلا TLS (X-Forwarded-Proto الذي تكتبه الواجهة من $scheme). المصدر يولّد روابط
// http:// لهذه الزيارة، فلها مفتاحها. https والهيدر الغائب مفتاح واحد: الترقية لا تُفرغ كاش مواقع HTTPS.
func PlainHTTP(h http.Header) bool {
	return strings.EqualFold(strings.TrimSpace(h.Get("X-Forwarded-Proto")), "http")
}

// URLFingerprint بصمة الرابط بلا variant ولا سكيم: كل نسخ الرابط (br/gzip/جهاز/لغة/http) تشترك فيها،
// فيُبطلها وسم واحد عند POST /purge/url.
func URLFingerprint(host, path, query string, ignoreQuery []string) string {
	sum := sha256.Sum256([]byte(NormalizeHost(host) + "\x00" + path + "\x00" + NormalizeQuery(query, ignoreQuery)))
	return hex.EncodeToString(sum[:8])
}

// NormalizeHost صيغة المضيف الموحّدة في المفتاح ونطاق الوسوم: أحرف صغيرة وبلا نقطة ختامية.
func NormalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// NormalizeQuery يحذف بارامترات التتبع ويرتب الباقي كي لا تتكاثر النسخ
// (?a=1&b=2 و ?b=2&a=1 مفتاح واحد). الأزواج تبقى بترميزها الأصلي.
func NormalizeQuery(raw string, ignore []string) string {
	if raw == "" {
		return ""
	}
	pairs := strings.Split(raw, "&")
	kept := pairs[:0]
	for _, p := range pairs {
		if p == "" {
			continue
		}
		name, _, _ := strings.Cut(p, "=")
		if decoded, err := url.QueryUnescape(name); err == nil {
			name = decoded
		}
		if slices.Contains(ignore, name) {
			continue
		}
		kept = append(kept, p)
	}
	slices.Sort(kept)
	return strings.Join(kept, "&")
}

// FilterQuery يبقي من الاستعلام المعاملات المسماة في allow وحدها (قائمة بيضاء، SPEC §12)، بترتيبها وترميزها.
func FilterQuery(raw string, allow []string) string {
	if raw == "" {
		return ""
	}
	var kept []string
	for _, p := range strings.Split(raw, "&") {
		name, _, _ := strings.Cut(p, "=")
		if decoded, err := url.QueryUnescape(name); err == nil {
			name = decoded
		}
		if p != "" && slices.Contains(allow, name) {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "&")
}

// mobileMarkers نسخة حرفية من wp_is_mobile() في ووردبريس (بحث حساس لحالة الأحرف).
// المطابقة التامة شرط: القالب يقرر نسخة الجوال بـ wp_is_mobile()، فأي فرق في التصنيف
// (Kindle وSilk وOpera Mobi كانت تُعدّ سطح مكتب هنا) يخزّن نسخة جهاز في خانة الآخر.
var mobileMarkers = []string{"Mobile", "Android", "Silk/", "Kindle", "BlackBerry", "Opera Mini", "Opera Mobi"}

// IsMobile يطابق wp_is_mobile(): هيدر Sec-CH-UA-Mobile إن وُجد يحسم وحده، وإلا User-Agent.
func IsMobile(h http.Header) bool {
	if v := h.Values("Sec-CH-UA-Mobile"); len(v) > 0 {
		return v[0] == "?1"
	}
	ua := h.Get("User-Agent")
	for _, m := range mobileMarkers {
		if strings.Contains(ua, m) {
			return true
		}
	}
	return false
}

// Variant يشتق قيمة الأبعاد المطلوبة بترتيب ثابت، مثل "accept_encoding=br|device=mobile".
func Variant(h http.Header, dims []string) string {
	if len(dims) == 0 {
		return ""
	}
	sorted := slices.Clone(dims)
	slices.Sort(sorted)
	parts := make([]string, 0, len(sorted))
	for _, d := range slices.Compact(sorted) {
		var v string
		switch d {
		case "accept_encoding":
			v = encodingClass(h.Get("Accept-Encoding"))
		case "device":
			v = "desktop"
			if IsMobile(h) {
				v = "mobile"
			}
		case "lang":
			v = primaryLang(h.Get("Accept-Language"))
		}
		parts = append(parts, d+"="+v)
	}
	return strings.Join(parts, "|")
}

// encodingClass يختزل Accept-Encoding إلى أفضل ترميز نخزنه، لا إلى النص الخام
// (آلاف الصيغ المختلفة للمتصفحات كانت ستفتت الكاش).
func encodingClass(ae string) string {
	ae = strings.ToLower(ae)
	switch {
	case Accepts(ae, "br"):
		return "br"
	case Accepts(ae, "gzip"):
		return "gzip"
	default:
		return "identity"
	}
}

// Accepts صحيح إن قبل Accept-Encoding الترميز صراحة (q=0 رفض).
func Accepts(ae, coding string) bool {
	ae = strings.ToLower(ae)
	for _, part := range strings.Split(ae, ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if strings.TrimSpace(name) != coding {
			continue
		}
		// q=0 يعني رفضًا صريحًا
		for _, prm := range strings.Split(params, ";") {
			k, v, _ := strings.Cut(strings.TrimSpace(prm), "=")
			if strings.TrimSpace(k) == "q" {
				if q, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && q == 0 {
					return false
				}
			}
		}
		return true
	}
	return false
}

func primaryLang(al string) string {
	first, _, _ := strings.Cut(al, ",")
	first, _, _ = strings.Cut(first, ";")
	first, _, _ = strings.Cut(strings.TrimSpace(first), "-")
	return strings.ToLower(first)
}

// HasBypassCookie صحيح إن حمل الطلب كوكي يبدأ اسمه بأي بادئة من القائمة
// (wordpress_logged_in_ وأمثاله) — هذه الطلبات لا تُقرأ من الكاش ولا تُخزَّن أبدًا.
func HasBypassCookie(h http.Header, prefixes []string) bool {
	if len(prefixes) == 0 {
		return false
	}
	for _, line := range h.Values("Cookie") {
		// ";" فاصل الكوكيز، و"," احتياط لوسيط دمج أسطر Cookie المكررة بفاصلة: الخطأ هنا في
		// اتجاه BYPASS أسلم من ابتلاع كوكي دخول داخل قيمة كوكي سابق.
		for _, c := range strings.FieldsFunc(line, func(r rune) bool { return r == ';' || r == ',' }) {
			name, _, _ := strings.Cut(strings.TrimSpace(c), "=")
			for _, p := range prefixes {
				if strings.HasPrefix(name, p) {
					return true
				}
			}
		}
	}
	return false
}
