// Package rules يحمّل barq.yaml (SPEC §8) ويطابق الطلبات بقواعد الكاش.
// القواعد تُطابَق بالترتيب وأول مطابقة تفوز.
package rules

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config هو محتوى barq.yaml كاملًا بعد التحقق وترجمة الـ regex.
type Config struct {
	Engine    EngineConfig    `yaml:"engine"`
	Store     StoreConfig     `yaml:"store"`
	Key       KeyConfig       `yaml:"key"`
	Defaults  Policy          `yaml:"defaults"`
	Rules     []Rule          `yaml:"rules"`
	Fragments FragmentsConfig `yaml:"fragments"`
	Logging   LoggingConfig   `yaml:"logging"`
}

type EngineConfig struct {
	Socket             string `yaml:"socket"`
	AdminListen        string `yaml:"admin_listen"`
	AdminToken         string `yaml:"admin_token"`
	Workers            int    `yaml:"workers"`
	RevalidateQueueMax int    `yaml:"revalidate_queue_max"`
	UpstreamTimeoutMS  int    `yaml:"upstream_timeout_ms"`
	LockWaitMS         int    `yaml:"lock_wait_ms"`
	// EdgeSocket قناة التجديد الخلفي: المحرك يطلب الصفحة من الـ edge عليها. فارغ = لا STALE.
	EdgeSocket string `yaml:"edge_socket"`

	// ── مسار serve (ADR-010): المحرك يواجه الزائر بنفسه خلف nginx على cPanel ──
	// ServeListen عنوان مستمع الزائر، مثل 127.0.0.1:7080. **فارغ = لا يُفتح إطلاقًا**، فالإعداد
	// الغائب لا يغيّر شيئًا في أي تثبيت قائم. المستمعان الآخران (socket الـ edge وواجهة الإدارة)
	// لا يتأثران.
	ServeListen string `yaml:"serve_listen"`
	// ServeOrigin عنوان المصدر الذي يُمرَّر إليه MISS (Apache على cPanel).
	ServeOrigin string `yaml:"serve_origin"`
	// ServeHosts الدومينات المفعَّلة. فارغة = كل ما يصل المستمع (nginx وحده يوجّه)؛ غير الفارغة
	// حزام ثانٍ: دومين خارجها يُمرَّر للمصدر بلا كاش.
	ServeHosts []string `yaml:"serve_hosts"`
	// ServeDisabledFile مفتاح الطوارئ: وجود الملف ⇒ تمرير كامل بلا كاش بلا إعادة تشغيل.
	ServeDisabledFile string `yaml:"serve_disabled_file"`
	// ServeOriginSecret السرّ المشترك بين المحرك وApache على مسار cPanel (ADR-010، docs/serve.md
	// «إشارتا المصدر»). المحرك يرسله في هيدر `Barq-Proof` مع كل طلب نحو المصدر، وفي
	// `Barq-Internal` بدل القيمة `1` على طلبات الأجزاء وحدها؛ وApache يترجمه إلى متغيّرَي البيئة
	// `BARQ_EDGE` و`BARQ_INTERNAL` بـ SetEnvIf. القيمة هي **إثبات أن الطلب جاء من محركنا**:
	// الزائر لا يعرفها، وكل هيدر Barq من الزائر يُمحى عند باب المحرك أصلًا.
	//
	// **فارغ = معطّل تمامًا** (الافتراضي): لا هيدر جديد نحو المصدر، فلا يتغيّر شيء في أي تثبيت
	// قائم (وعلى OpenResty لا معنى له أصلًا: هناك fastcgi_param يحمل المتغيّرين مباشرةً).
	ServeOriginSecret string `yaml:"serve_origin_secret"`
	// ServeOriginSecretScope ما يُرسل فعلًا إلى المصدر (ADR-011):
	//   shared  السرّ نفسه لكل المواقع (الافتراضي، سلوك ما قبل ADR-011).
	//   site    قيمة مشتقة لكل مضيف (serve.SiteSecret). صاحب موقع يستطيع قراءة ما يصل Apache من ‎.htaccess،
	//           فبالقيمة المشتقة لا يعرف إلا إثبات موقعه. إعداد Apache لكل دومين يجب أن يحمل القيمة المشتقة.
	ServeOriginSecretScope string `yaml:"serve_origin_secret_scope"`
	// ServeSocketMode صلاحيات ملف الـ socket حين يكون serve_listen بصيغة unix:/path (ثماني).
	ServeSocketMode string `yaml:"serve_socket_mode"`
}

type StoreConfig struct {
	// Backend: redisfs (Redis + قرص، الافتراضي) أو memory (تطوير/اختبار، يُفقد عند إعادة التشغيل)
	Backend     string   `yaml:"backend"`
	Redis       string   `yaml:"redis"`
	BodyDir     string   `yaml:"body_dir"`
	MaxBodyMB   int      `yaml:"max_body_mb"`
	MaxTotalGB  int      `yaml:"max_total_gb"`
	Precompress []string `yaml:"precompress"`
	// فواصل عامل التنظيف: المنتهية وتجاوز الحجم، ثم الملفات اليتيمة (أبطأ — مسح القرص كاملًا)
	SweepIntervalS       int `yaml:"sweep_interval_s"`
	OrphanSweepIntervalS int `yaml:"orphan_sweep_interval_s"`
}

// MaxBodyBytes حد جسم الصفحة القابل للتخزين.
func (s StoreConfig) MaxBodyBytes() int64 { return int64(s.MaxBodyMB) << 20 }

type KeyConfig struct {
	IgnoreQuery   []string `yaml:"ignore_query"`
	VaryBy        []string `yaml:"vary_by"`
	BypassCookies []string `yaml:"bypass_cookies"`
	// IgnoreVary هيدرات في Vary لا تمنع التخزين رغم غيابها عن المفتاح (ADR-011): للمدير الذي يعلم أن الصفحة لا تتغيّر
	// بها. Cookie و* لا يُقبلان: استثناؤهما يخزّن صفحة شخصية للعامة.
	IgnoreVary []string `yaml:"ignore_vary"`
	// MaxNewPerMinute حد المفاتيح الجديدة (MISS لصفحة غير مخزنة) لكل مضيف في الدقيقة؛ فوقه BYPASS مؤقت للجديد فقط
	// (SPEC §12: حماية من تضخيم المفاتيح). 0 = بلا حد.
	MaxNewPerMinute int `yaml:"max_new_per_minute"`
}

type FragmentsConfig struct {
	TimeoutMS  int `yaml:"timeout_ms"`
	MaxPerPage int `yaml:"max_per_page"`
}

type LoggingConfig struct {
	Level     string `yaml:"level"`
	AccessLog string `yaml:"access_log"`
	JSON      bool   `yaml:"json"`
}

// Policy أزمنة الطزاجة بالثواني. الصفر في قاعدة يعني «ورِث من defaults».
type Policy struct {
	TTL          int `yaml:"ttl"`
	Stale        int `yaml:"stale"`
	StaleIfError int `yaml:"stale_if_error"`
}

func (p Policy) TTLDuration() time.Duration   { return time.Duration(p.TTL) * time.Second }
func (p Policy) StaleDuration() time.Duration { return time.Duration(p.Stale) * time.Second }
func (p Policy) StaleIfErrorDuration() time.Duration {
	return time.Duration(p.StaleIfError) * time.Second
}

// Action ما يفعله المحرك بالطلب المطابق.
type Action string

const (
	ActionCache  Action = "cache"
	ActionBypass Action = "bypass"
	ActionStatic Action = "static" // يُترك للواجهة (Nginx) تخدمه مباشرة
)

// Rule قاعدة واحدة من قائمة rules.
type Rule struct {
	Match          Match    `yaml:"match"`
	Action         Action   `yaml:"action"`
	TTL            int      `yaml:"ttl"`
	Stale          int      `yaml:"stale"`
	StaleIfError   int      `yaml:"stale_if_error"`
	VaryBy         []string `yaml:"vary_by"`
	WarmAfterPurge bool     `yaml:"warm_after_purge"`
	// AllowQuery قائمة بيضاء لمعاملات الاستعلام في المفتاح (SPEC §12، ADR-009): غيرها لا يصنع نسخة جديدة.
	// غائبة = كل المعاملات (عدا ignore_query)؛ [] = لا معاملات أبدًا.
	AllowQuery *[]string `yaml:"allow_query"`
}

// Match شروط القاعدة؛ كل الشروط المحددة يجب أن تتحقق.
type Match struct {
	Path   string            `yaml:"path"`
	Host   string            `yaml:"host"`
	Method []string          `yaml:"method"`
	Header map[string]string `yaml:"header"`

	path   *regexp.Regexp
	host   *regexp.Regexp
	header map[string]*regexp.Regexp
}

// Default يعيد الإعدادات الافتراضية المطابقة لمثال SPEC §8 بلا قواعد.
func Default() *Config {
	return &Config{
		Engine: EngineConfig{
			Socket:             "/run/barq/engine.sock",
			AdminListen:        "127.0.0.1:7070",
			Workers:            4,
			RevalidateQueueMax: 10000,
			UpstreamTimeoutMS:  5000,
			LockWaitMS:         5000,
			EdgeSocket:         "unix:/run/barq/edge.sock",
			// serve_listen فارغ افتراضيًا: مسار serve اختياري تمامًا (ADR-010). العنوان الموصى به
			// عند تفعيله 127.0.0.1:7080 — وهو ما يضعه رعد في barq.yaml وما يقابله upstream raad_barq.
			ServeListen:       "",
			ServeOrigin:       "http://127.0.0.1:8080",
			ServeDisabledFile: "/etc/barq/disabled",
			// السرّ معطّل افتراضيًا: التثبيت القائم لا يرسل هيدرًا جديدًا ولا يحتاج إعداد Apache.
			ServeOriginSecret:      "",
			ServeOriginSecretScope: SecretShared,
			ServeSocketMode:        "0660",
		},
		Store: StoreConfig{
			Backend:              "redisfs",
			Redis:                "redis://127.0.0.1:6379/0",
			BodyDir:              "/var/cache/barq",
			MaxBodyMB:            5,
			MaxTotalGB:           20,
			Precompress:          []string{"gzip", "br"},
			SweepIntervalS:       600,
			OrphanSweepIntervalS: 3600,
		},
		Key: KeyConfig{
			IgnoreQuery: []string{"utm_source", "utm_medium", "utm_campaign", "utm_term", "utm_content", "fbclid", "gclid", "ref"},
			// لا accept_encoding افتراضيًا: الضغط المسبق يحفظ كل الترميزات في مدخل واحد (ADR-003)
			VaryBy:          []string{},
			BypassCookies:   []string{"wordpress_logged_in_", "wordpress_sec_", "wp-postpass_", "comment_author_", "woocommerce_", "wp_woocommerce_session_"},
			MaxNewPerMinute: 100000,
		},
		Defaults:  Policy{TTL: 3600, Stale: 86400, StaleIfError: 172800},
		Fragments: FragmentsConfig{TimeoutMS: 300, MaxPerPage: 20},
		Logging:   LoggingConfig{Level: "info", JSON: true},
	}
}

// Load يقرأ ملف YAML فوق القيم الافتراضية ثم يتحقق منه.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return Parse(data)
}

// Parse مثل Load لكن من بايتات جاهزة (للاختبارات و PUT /rules لاحقًا).
func Parse(data []byte) (*Config, error) {
	cfg := Default()
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if err := cfg.compile(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ParseStrict مثل Parse لكن يرفض الحقول المجهولة (خطأ إملائي في مفتاح يُسقط بصمت في Parse). لـ PUT /rules.
func ParseStrict(data []byte) (*Config, error) {
	cfg := Default()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if err := cfg.compile(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// RestartFields الحقول التي تختلف بين إعدادين ولا تسري إلا بإعادة تشغيل المحرك: المستمعات والتوكن والعمال
// والمخزن نفسه والسجلات. ما يسري حيًا: key، defaults، rules، fragments، store.max_body_mb، store.precompress.
func RestartFields(old, cur *Config) []string {
	var out []string
	diff := func(name string, a, b any) {
		if fmt.Sprint(a) != fmt.Sprint(b) {
			out = append(out, name)
		}
	}
	e, n := old.Engine, cur.Engine
	diff("engine.socket", e.Socket, n.Socket)
	diff("engine.admin_listen", e.AdminListen, n.AdminListen)
	diff("engine.admin_token", e.AdminToken, n.AdminToken)
	diff("engine.workers", e.Workers, n.Workers)
	diff("engine.revalidate_queue_max", e.RevalidateQueueMax, n.RevalidateQueueMax)
	diff("engine.upstream_timeout_ms", e.UpstreamTimeoutMS, n.UpstreamTimeoutMS)
	diff("engine.lock_wait_ms", e.LockWaitMS, n.LockWaitMS)
	diff("engine.edge_socket", e.EdgeSocket, n.EdgeSocket)
	diff("engine.serve_listen", e.ServeListen, n.ServeListen)
	diff("engine.serve_origin", e.ServeOrigin, n.ServeOrigin)
	diff("engine.serve_hosts", e.ServeHosts, n.ServeHosts)
	diff("engine.serve_disabled_file", e.ServeDisabledFile, n.ServeDisabledFile)
	diff("engine.serve_origin_secret", e.ServeOriginSecret, n.ServeOriginSecret)
	diff("engine.serve_origin_secret_scope", e.ServeOriginSecretScope, n.ServeOriginSecretScope)
	diff("engine.serve_socket_mode", e.ServeSocketMode, n.ServeSocketMode)
	st, ns := old.Store, cur.Store
	diff("store.backend", st.Backend, ns.Backend)
	diff("store.redis", st.Redis, ns.Redis)
	diff("store.body_dir", st.BodyDir, ns.BodyDir)
	diff("store.max_total_gb", st.MaxTotalGB, ns.MaxTotalGB)
	diff("store.sweep_interval_s", st.SweepIntervalS, ns.SweepIntervalS)
	diff("store.orphan_sweep_interval_s", st.OrphanSweepIntervalS, ns.OrphanSweepIntervalS)
	diff("logging", old.Logging, cur.Logging)
	return out
}

var knownVary = map[string]bool{"accept_encoding": true, "device": true, "lang": true}

// قيم engine.serve_origin_secret_scope.
const (
	SecretShared  = "shared"
	SecretPerSite = "site"
)

// UnixPrefix بادئة serve_listen لملف socket بدل منفذ.
const UnixPrefix = "unix:"

var headerName = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

// safeSecret محارف السرّ المسموحة: base64url/hex بلا أي محرف له معنى في تعبير نمطي أو في هيدر.
var safeSecret = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// ValidateOriginSecret يفحص engine.serve_origin_secret. فارغ = معطّل وهو الافتراضي.
// السرّ يُكتب حرفيًا داخل تعبير SetEnvIf في ملف Apache الذي يولّده رعد، فنحصره في محارف لا
// معنى خاص لها في تعبير نمطي ولا في قيمة هيدر HTTP، وطوله لا يقل عن 32 محرفًا كي لا يُخمَّن.
func ValidateOriginSecret(s string) error {
	if s == "" {
		return nil
	}
	if len(s) < 32 || len(s) > 128 {
		return fmt.Errorf("engine.serve_origin_secret must be 32..128 characters, got %d", len(s))
	}
	if !safeSecret.MatchString(s) {
		return fmt.Errorf("engine.serve_origin_secret must match [A-Za-z0-9_-]+ (it is written literally into an Apache SetEnvIf pattern)")
	}
	return nil
}

func (c *Config) compile() error {
	if c.Defaults.TTL <= 0 {
		return fmt.Errorf("defaults.ttl must be > 0")
	}
	if c.Store.MaxBodyMB <= 0 {
		return fmt.Errorf("store.max_body_mb must be > 0")
	}
	switch c.Store.Backend {
	case "redisfs", "memory":
	default:
		return fmt.Errorf("store.backend must be redisfs or memory, got %q", c.Store.Backend)
	}
	for _, enc := range c.Store.Precompress {
		if enc != "gzip" && enc != "br" {
			return fmt.Errorf("store.precompress: unknown encoding %q", enc)
		}
	}
	if c.Store.SweepIntervalS <= 0 || c.Store.OrphanSweepIntervalS <= 0 {
		return fmt.Errorf("store sweep intervals must be > 0")
	}
	if c.Engine.ServeListen != "" {
		if c.Engine.ServeOrigin == "" {
			return fmt.Errorf("engine.serve_origin is required when engine.serve_listen is set")
		}
		if u, err := url.Parse(c.Engine.ServeOrigin); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("engine.serve_origin must be an absolute http(s) URL, got %q", c.Engine.ServeOrigin)
		}
	}
	if err := ValidateOriginSecret(c.Engine.ServeOriginSecret); err != nil {
		return err
	}
	if v := c.Engine.ServeOriginSecretScope; v != SecretShared && v != SecretPerSite {
		return fmt.Errorf("engine.serve_origin_secret_scope must be %s or %s, got %q", SecretShared, SecretPerSite, v)
	}
	if path, ok := strings.CutPrefix(c.Engine.ServeListen, UnixPrefix); ok {
		if !strings.HasPrefix(path, "/") {
			return fmt.Errorf("engine.serve_listen: socket path must be absolute, got %q", path)
		}
		// الـ socket يثق بمن يفتحه (X-Barq-Host): صلاحية «الآخرين» تعيد الثغرة التي وُجد ليغلقها
		if m, err := strconv.ParseUint(c.Engine.ServeSocketMode, 8, 32); err != nil || m > 0o777 || m&0o007 != 0 {
			return fmt.Errorf("engine.serve_socket_mode must be octal and closed to others (like 0660), got %q", c.Engine.ServeSocketMode)
		}
	}
	if c.Key.MaxNewPerMinute < 0 {
		return fmt.Errorf("key.max_new_per_minute must be >= 0")
	}
	for _, v := range c.Key.VaryBy {
		if !knownVary[v] {
			return fmt.Errorf("key.vary_by: unknown dimension %q", v)
		}
	}
	for _, v := range c.Key.IgnoreVary {
		if !headerName.MatchString(v) || strings.EqualFold(v, "cookie") {
			return fmt.Errorf("key.ignore_vary: %q is not allowed", v)
		}
	}
	for i := range c.Rules {
		r := &c.Rules[i]
		if r.Action == "" {
			r.Action = ActionCache
		}
		switch r.Action {
		case ActionCache, ActionBypass, ActionStatic:
		default:
			return fmt.Errorf("rules[%d]: unknown action %q", i, r.Action)
		}
		for _, v := range r.VaryBy {
			if !knownVary[v] {
				return fmt.Errorf("rules[%d].vary_by: unknown dimension %q", i, v)
			}
		}
		if r.AllowQuery != nil {
			for _, name := range *r.AllowQuery {
				if name == "" || strings.ContainsAny(name, "&=?# ") {
					return fmt.Errorf("rules[%d].allow_query: invalid parameter name %q", i, name)
				}
			}
		}
		var err error
		if r.Match.path, err = compileOpt(r.Match.Path); err != nil {
			return fmt.Errorf("rules[%d].match.path: %w", i, err)
		}
		if r.Match.host, err = compileOpt(r.Match.Host); err != nil {
			return fmt.Errorf("rules[%d].match.host: %w", i, err)
		}
		for j, m := range r.Match.Method {
			r.Match.Method[j] = strings.ToUpper(m)
		}
		if len(r.Match.Header) > 0 {
			r.Match.header = make(map[string]*regexp.Regexp, len(r.Match.Header))
			for name, expr := range r.Match.Header {
				re, err := regexp.Compile(expr)
				if err != nil {
					return fmt.Errorf("rules[%d].match.header[%s]: %w", i, name, err)
				}
				r.Match.header[name] = re
			}
		}
	}
	return nil
}

func compileOpt(expr string) (*regexp.Regexp, error) {
	if expr == "" {
		return nil, nil
	}
	return regexp.Compile(expr)
}
