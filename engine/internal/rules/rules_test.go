package rules

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// الإعداد الفعلي المشحون في deploy/ هو ما نختبره — لا نسخة موازية قد تنحرف عنه.
func loadShipped(t *testing.T) *Config {
	t.Helper()
	cfg, err := Load(filepath.Join("..", "..", "..", "deploy", "barq.yaml"))
	if err != nil {
		t.Fatalf("load deploy/barq.yaml: %v", err)
	}
	return cfg
}

func TestShippedConfigDecisions(t *testing.T) {
	cfg := loadShipped(t)

	cases := []struct {
		name   string
		method string
		path   string
		query  string
		action Action
		ttl    int
		stale  int
	}{
		{"wp-admin", "GET", "/wp-admin/edit.php", "", ActionBypass, 0, 0},
		{"wp-login", "GET", "/wp-login.php", "", ActionBypass, 0, 0},
		{"xmlrpc", "POST", "/xmlrpc.php", "", ActionBypass, 0, 0},
		{"wp-json", "GET", "/wp-json/wp/v2/posts", "", ActionBypass, 0, 0},
		{"search query first", "GET", "/", "s=gaza", ActionBypass, 0, 0},
		{"search query later", "GET", "/", "lang=ar&s=gaza", ActionBypass, 0, 0},
		{"search path", "GET", "/search/gaza", "", ActionBypass, 0, 0},
		{"preview", "GET", "/news/1", "preview=true", ActionBypass, 0, 0},
		{"cart", "GET", "/cart/", "", ActionBypass, 0, 0},
		{"post method", "POST", "/news/1", "", ActionBypass, 0, 0},
		{"static css", "GET", "/wp-content/themes/x/style.css", "ver=6.6", ActionStatic, 0, 0},
		{"static webp", "GET", "/wp-content/uploads/a.webp", "", ActionStatic, 0, 0},
		{"home", "GET", "/", "", ActionCache, 60, 3600},
		{"home paginated query", "GET", "/", "page=2", ActionCache, 60, 3600},
		{"category", "GET", "/category/sport/", "", ActionCache, 120, 3600},
		{"author", "GET", "/author/ali/", "", ActionCache, 120, 3600},
		{"feed", "GET", "/feed/", "", ActionCache, 300, 86400},
		{"sitemap", "GET", "/sitemap_index.xml", "", ActionCache, 300, 86400},
		{"article", "GET", "/news/2026/09/breaking", "", ActionCache, 21600, 86400},
		{"cartoon is not cart", "GET", "/cartoons/1", "", ActionCache, 21600, 86400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := cfg.Decide(Request{Host: "example.com", Method: tc.method, Path: tc.path, Query: tc.query, Header: http.Header{}})
			if d.Action != tc.action {
				t.Fatalf("action = %s, want %s (rule %d)", d.Action, tc.action, d.RuleIndex)
			}
			if tc.action != ActionCache {
				return
			}
			if d.Policy.TTL != tc.ttl || d.Policy.Stale != tc.stale {
				t.Fatalf("ttl/stale = %d/%d, want %d/%d", d.Policy.TTL, d.Policy.Stale, tc.ttl, tc.stale)
			}
			if d.Policy.StaleIfError != 172800 {
				t.Fatalf("stale_if_error = %d, want inherited 172800", d.Policy.StaleIfError)
			}
		})
	}
}

func TestHomeWarmAfterPurge(t *testing.T) {
	d := loadShipped(t).Decide(Request{Method: "GET", Path: "/", Header: http.Header{}})
	if !d.WarmAfterPurge {
		t.Fatal("home rule should set warm_after_purge")
	}
}

func TestNoRulesUsesDefaults(t *testing.T) {
	cfg, err := Parse([]byte("defaults: {ttl: 10}"))
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.Decide(Request{Method: "GET", Path: "/x", Header: http.Header{}})
	if d.Action != ActionCache || d.RuleIndex != -1 || d.Policy.TTL != 10 {
		t.Fatalf("got %+v", d)
	}
	// القيم غير المذكورة في الملف تبقى من Default()
	if d.Policy.Stale != 86400 || cfg.Store.MaxBodyMB != 5 {
		t.Fatalf("defaults not preserved: stale=%d max_body=%d", d.Policy.Stale, cfg.Store.MaxBodyMB)
	}
}

// كوكي جلسة WooCommerce بادئته wp_woocommerce_session_ لا woocommerce_: بدونه في القائمة
// الافتراضية تُخدَم صفحة متجر مخزَّنة لزائر سلّته نشطة.
func TestDefaultBypassCookiesCoverWooCommerceSession(t *testing.T) {
	cfg, err := Parse([]byte("defaults: {ttl: 10}"))
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, c := range cfg.Key.BypassCookies {
		have[c] = true
	}
	for _, want := range []string{"wordpress_logged_in_", "wordpress_sec_", "woocommerce_", "wp_woocommerce_session_"} {
		if !have[want] {
			t.Errorf("default bypass_cookies missing %q: %v", want, cfg.Key.BypassCookies)
		}
	}
}

func TestHostHeaderAndVaryMatching(t *testing.T) {
	cfg, err := Parse([]byte(`
rules:
  - match: { host: "^m\\.", header: { User-Agent: "Googlebot" } }
    ttl: 5
    vary_by: [device, accept_encoding]
  - match: { method: [get] }
    ttl: 7
`))
	if err != nil {
		t.Fatal(err)
	}
	bot := http.Header{"User-Agent": {"Mozilla/5.0 (compatible; Googlebot/2.1)"}}
	d := cfg.Decide(Request{Host: "m.example.com", Method: "GET", Path: "/", Header: bot})
	if d.Policy.TTL != 5 {
		t.Fatalf("host+header rule not matched: %+v", d)
	}
	if strings.Join(d.VaryBy, ",") != "device,accept_encoding" {
		t.Fatalf("vary merge = %v", d.VaryBy)
	}

	d = cfg.Decide(Request{Host: "www.example.com", Method: "GET", Path: "/", Header: bot})
	if d.Policy.TTL != 7 {
		t.Fatalf("lower-case method rule should match GET: %+v", d)
	}
}

func TestInvalidConfigs(t *testing.T) {
	cases := map[string]string{
		"bad yaml":       "rules: [",
		"bad regex":      `rules: [{match: {path: "("}}]`,
		"bad host regex": `rules: [{match: {host: "["}}]`,
		"bad header":     `rules: [{match: {header: {X: "("}}}]`,
		"bad action":     `rules: [{action: explode}]`,
		"bad vary":       `key: {vary_by: [color]}`,
		"bad rule vary":  `rules: [{vary_by: [color]}]`,
		"zero ttl":       `defaults: {ttl: -1}`,
		"zero body":      `store: {max_body_mb: -1}`,
		"bad backend":    `store: {backend: mysql}`,
		"bad encoding":   `store: {precompress: [zstd]}`,
		"bad sweep":      `store: {sweep_interval_s: 0}`,
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(doc)); err == nil {
				t.Fatalf("expected error for %q", doc)
			}
		})
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.yaml")); err == nil {
		t.Fatal("expected error")
	}
}

func TestLoadFromDisk(t *testing.T) {
	p := filepath.Join(t.TempDir(), "barq.yaml")
	if err := os.WriteFile(p, []byte("store: {max_body_mb: 2}"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Store.MaxBodyBytes() != 2<<20 {
		t.Fatalf("max body bytes = %d", cfg.Store.MaxBodyBytes())
	}
	if cfg.Defaults.TTLDuration().Seconds() != 3600 || cfg.Defaults.StaleDuration().Hours() != 24 {
		t.Fatal("duration helpers wrong")
	}
}

func TestParseStrictAndRestartFields(t *testing.T) {
	if _, err := ParseStrict([]byte("defaults: {ttl: 60}\nrulez: []\n")); err == nil {
		t.Fatal("unknown field accepted by ParseStrict")
	}
	if _, err := Parse([]byte("defaults: {ttl: 60}\nrulez: []\n")); err != nil {
		t.Fatalf("Parse stays lenient: %v", err)
	}
	if _, err := ParseStrict(nil); err != nil {
		t.Fatalf("empty document = %v", err)
	}
	base := `
engine: {socket: /run/a.sock, admin_token: t1, workers: 4}
store: {redis: "redis://r/0", max_body_mb: 5, precompress: [gzip]}
defaults: {ttl: 60}
rules: [{match: {path: "^/"}, ttl: 30}]
`
	old, err := ParseStrict([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	live, _ := ParseStrict([]byte(strings.Replace(strings.Replace(base, "ttl: 30", "ttl: 90", 1), "max_body_mb: 5", "max_body_mb: 8", 1)))
	if f := RestartFields(old, live); len(f) != 0 {
		t.Fatalf("live-only change flagged: %v", f)
	}
	restart, _ := ParseStrict([]byte(strings.NewReplacer("workers: 4", "workers: 8", "admin_token: t1", "admin_token: t2",
		`redis://r/0`, `redis://r/1`).Replace(base) + "logging: {level: debug}\n"))
	want := "engine.admin_token,engine.workers,store.redis,logging"
	if f := strings.Join(RestartFields(old, restart), ","); f != want {
		t.Fatalf("restart fields = %s, want %s", f, want)
	}
}

func TestAllowQueryAndKeyGuardConfig(t *testing.T) {
	cfg, err := Parse([]byte(`
rules:
  - match: { path: "^/search" }
    allow_query: [q, page]
  - match: { path: "^/none" }
    allow_query: []
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Key.MaxNewPerMinute != 100000 {
		t.Fatalf("default max_new_per_minute = %d", cfg.Key.MaxNewPerMinute)
	}
	d := cfg.Decide(Request{Method: "GET", Path: "/search", Query: "q=x&utm=1&page=2"})
	if got := d.Query("q=x&utm=1&page=2"); got != "q=x&page=2" {
		t.Fatalf("allow_query = %q", got)
	}
	if got := cfg.Decide(Request{Method: "GET", Path: "/none"}).Query("a=1"); got != "" {
		t.Fatalf("empty allow_query kept %q", got)
	}
	if got := cfg.Decide(Request{Method: "GET", Path: "/other"}).Query("a=1&b=2"); got != "a=1&b=2" {
		t.Fatalf("no allow_query changed %q", got)
	}
	for _, bad := range []string{
		"rules: [{match: {path: x}, allow_query: [\"a=b\"]}]",
		"rules: [{match: {path: x}, allow_query: [\"\"]}]",
		"key: {max_new_per_minute: -1}",
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
