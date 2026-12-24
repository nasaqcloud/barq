package lookup

import (
	"net/http"
	"testing"
)

var ignore = []string{"utm_source", "utm_medium", "fbclid", "gclid"}

func hdr(kv ...string) http.Header {
	h := http.Header{}
	for i := 0; i+1 < len(kv); i += 2 {
		h.Add(kv[i], kv[i+1])
	}
	return h
}

func TestQueryOrderDoesNotMatter(t *testing.T) {
	a := Key(Request{Host: "x.com", Path: "/p", Query: "a=1&b=2"}, ignore, nil)
	b := Key(Request{Host: "x.com", Path: "/p", Query: "b=2&a=1"}, ignore, nil)
	if a != b {
		t.Fatal("reordered query produced different keys")
	}
}

func TestTrackingParamsIgnored(t *testing.T) {
	base := Key(Request{Host: "x.com", Path: "/p", Query: "page=2"}, ignore, nil)
	tracked := Key(Request{Host: "x.com", Path: "/p", Query: "utm_source=fb&page=2&fbclid=abc&gclid=1"}, ignore, nil)
	if base != tracked {
		t.Fatal("tracking params changed the key")
	}
	// اسم مرمَّز يُفك قبل المقارنة
	enc := Key(Request{Host: "x.com", Path: "/p", Query: "utm%5Fsource=fb&page=2"}, ignore, nil)
	if base != enc {
		t.Fatal("encoded tracking param changed the key")
	}
}

func TestKeyDistinguishesInputs(t *testing.T) {
	base := Request{Host: "x.com", Path: "/p", Query: "page=2"}
	k := Key(base, ignore, nil)
	for name, r := range map[string]Request{
		"host":  {Host: "y.com", Path: "/p", Query: "page=2"},
		"path":  {Host: "x.com", Path: "/q", Query: "page=2"},
		"query": {Host: "x.com", Path: "/p", Query: "page=3"},
		// الحدود بين الحقول لا تتداخل: "/p" + "a" ≠ "/pa" + ""
		"boundary": {Host: "x.com", Path: "/ppage=2"},
	} {
		if Key(r, ignore, nil) == k {
			t.Errorf("%s: expected different key", name)
		}
	}
	if Key(Request{Host: "X.COM.", Path: "/p", Query: "page=2"}, ignore, nil) != k {
		t.Error("host case/trailing dot should not matter")
	}
}

func TestNormalizeQuery(t *testing.T) {
	cases := map[string]string{
		"":                     "",
		"&&":                   "",
		"b=2&a=1":              "a=1&b=2",
		"a=1&utm_source=x":     "a=1",
		"flag&a=1":             "a=1&flag",
		"q=%D8%A8%D8%B1%D9%82": "q=%D8%A8%D8%B1%D9%82",
		"bad%zz=1&a=1":         "a=1&bad%zz=1",
	}
	for in, want := range cases {
		if got := NormalizeQuery(in, ignore); got != want {
			t.Errorf("NormalizeQuery(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestVariantAcceptEncoding(t *testing.T) {
	dims := []string{"accept_encoding"}
	cases := map[string]string{
		"gzip, deflate, br":  "accept_encoding=br",
		"gzip, deflate":      "accept_encoding=gzip",
		"br;q=0, gzip":       "accept_encoding=gzip",
		"br; q=0.0":          "accept_encoding=identity",
		"":                   "accept_encoding=identity",
		"identity":           "accept_encoding=identity",
		"GZIP":               "accept_encoding=gzip",
		"gzip;q=0.5, br;q=1": "accept_encoding=br",
	}
	for ae, want := range cases {
		if got := Variant(hdr("Accept-Encoding", ae), dims); got != want {
			t.Errorf("Accept-Encoding %q → %q, want %q", ae, got, want)
		}
	}
	// صيغتان مختلفتان لنفس القدرة → مفتاح واحد
	r1 := Request{Host: "x", Path: "/", Header: hdr("Accept-Encoding", "gzip, deflate, br, zstd")}
	r2 := Request{Host: "x", Path: "/", Header: hdr("Accept-Encoding", "br, gzip")}
	if Key(r1, nil, dims) != Key(r2, nil, dims) {
		t.Error("equivalent Accept-Encoding values fragment the cache")
	}
}

// التصنيف يطابق wp_is_mobile() حرفيًا: القالب يختار نسخة الجوال به، وأي فرق يخلط النسختين.
func TestIsMobileMatchesWordPress(t *testing.T) {
	cases := []struct {
		name string
		h    http.Header
		want bool
	}{
		{"iphone", hdr("User-Agent", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) Mobile/15E148 Safari/604.1"), true},
		{"android", hdr("User-Agent", "Mozilla/5.0 (Linux; Android 14; Pixel 8)"), true},
		{"kindle", hdr("User-Agent", "Mozilla/5.0 (X11; U; Linux armv7l like Android; en-us) Kindle/3.0"), true},
		{"silk", hdr("User-Agent", "Mozilla/5.0 (Linux; U) AppleWebKit/537.36 Silk/98.4.1 like Chrome"), true},
		{"opera mobi", hdr("User-Agent", "Opera/9.80 (S60; SymbOS; Opera Mobi/499; U; ar)"), true},
		{"blackberry", hdr("User-Agent", "BlackBerry9700/5.0.0.351"), true},
		{"desktop", hdr("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/126.0"), false},
		// wp_is_mobile حساس لحالة الأحرف: "mobile" صغيرة ليست جوالًا عنده
		{"lowercase mobile", hdr("User-Agent", "SomeBot mobile-check/1.0"), false},
		{"iPad iPadOS (desktop UA)", hdr("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Safari/605.1.15"), false},
		{"empty", http.Header{}, false},
		// Sec-CH-UA-Mobile يحسم وحده كما في ووردبريس، حتى لو خالفه User-Agent
		{"client hint mobile", hdr("Sec-CH-UA-Mobile", "?1", "User-Agent", "Mozilla/5.0 (Windows NT 10.0)"), true},
		{"client hint desktop", hdr("Sec-CH-UA-Mobile", "?0", "User-Agent", "Mozilla/5.0 (Linux; Android 14) Mobile"), false},
	}
	for _, c := range cases {
		if got := IsMobile(c.h); got != c.want {
			t.Errorf("%s: IsMobile = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestVariantDeviceAndLang(t *testing.T) {
	dims := []string{"lang", "device", "device"}
	iphone := hdr("User-Agent", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1", "Accept-Language", "ar-EG,ar;q=0.9,en;q=0.8")
	if got := Variant(iphone, dims); got != "device=mobile|lang=ar" {
		t.Errorf("iphone variant = %q", got)
	}
	desktop := hdr("User-Agent", "Mozilla/5.0 (Windows NT 10.0)", "Accept-Language", "EN")
	if got := Variant(desktop, dims); got != "device=desktop|lang=en" {
		t.Errorf("desktop variant = %q", got)
	}
	if Variant(desktop, nil) != "" {
		t.Error("no dims should give empty variant")
	}
}

func TestHasBypassCookie(t *testing.T) {
	prefixes := []string{"wordpress_logged_in_", "comment_author_"}
	cases := []struct {
		cookie string
		want   bool
	}{
		{"", false},
		{"_ga=GA1.2; theme=dark", false},
		{"_ga=1; wordpress_logged_in_abc123=admin%7C1", true},
		{"comment_author_9f=Ali", true},
		{"wordpress_test_cookie=WP", false},
		{"xwordpress_logged_in_=1", false},
		// وسيط دمج سطرَي Cookie بفاصلة (كان barq.lua يفعل): الكوكي الثاني لا يُبتلع
		{"theme=dark, wordpress_logged_in_abc=admin", true},
		{"expires=Thu, 01 Jan 2026 00:00:00 GMT", false},
	}
	for _, tc := range cases {
		h := http.Header{}
		if tc.cookie != "" {
			h.Set("Cookie", tc.cookie)
		}
		if got := HasBypassCookie(h, prefixes); got != tc.want {
			t.Errorf("cookie %q → %v, want %v", tc.cookie, got, tc.want)
		}
	}
	// عدة أسطر Cookie
	h := http.Header{"Cookie": {"a=1", "wordpress_logged_in_x=1"}}
	if !HasBypassCookie(h, prefixes) {
		t.Error("second Cookie header line ignored")
	}
	if HasBypassCookie(h, nil) {
		t.Error("no prefixes should never bypass")
	}
}

func TestURLFingerprint(t *testing.T) {
	a := URLFingerprint("X.com", "/p", "b=2&a=1&utm_source=z", ignore)
	b := URLFingerprint("x.com", "/p", "a=1&b=2", ignore)
	if a != b || len(a) != 16 {
		t.Fatalf("fingerprints differ or wrong length: %q %q", a, b)
	}
	if URLFingerprint("x.com", "/q", "a=1&b=2", ignore) == a {
		t.Fatal("different path, same fingerprint")
	}
}

func TestFilterQuery(t *testing.T) {
	for _, c := range []struct{ raw, want string }{
		{"q=a&junk=1&page=2", "q=a&page=2"},
		{"junk=1", ""},
		{"", ""},
		{"q=a&&q=b", "q=a&q=b"},
		{"%71=x&z=1", "%71=x"}, // اسم مرمَّز (q)
	} {
		if got := FilterQuery(c.raw, []string{"q", "page"}); got != c.want {
			t.Errorf("FilterQuery(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
	if got := FilterQuery("a=1&b=2", nil); got != "" {
		t.Errorf("empty allow list kept %q", got)
	}
}
