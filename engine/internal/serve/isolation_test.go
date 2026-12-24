package serve_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"barq/engine/internal/revalidate"
	"barq/engine/internal/serve"
)

func withPerSiteSecret(s string) envOpt {
	return func(c *envCfg) { c.secret, c.perSite = s, true }
}

// derived يعيد حساب القيمة كما يكتبها مولّد إعداد Apache (PHP: hash_hmac('sha256', 'barq-origin:v1:'.$host, $secret)).
func derived(host string) string {
	mac := hmac.New(sha256.New, []byte(testSecret))
	mac.Write([]byte("barq-origin:v1:" + host))
	return hex.EncodeToString(mac.Sum(nil))
}

// ADR-011: ما يصل Apache على كل قناة هو إثبات المضيف المطلوب وحده، ولا يظهر السرّ الأصلي في أي هيدر.
func TestPerSiteSecretOnEveryChannel(t *testing.T) {
	e := newEnv(t, withPerSiteSecret(testSecret))
	check := func(what, host string, internal bool) {
		t.Helper()
		or := e.originRequest()
		if v := or.Header.Get(serve.HeaderProof); v != derived(host) {
			t.Errorf("%s: proof = %q, want the value of %s", what, v, host)
		}
		want := ""
		if internal {
			want = derived(host)
		}
		if v := or.Header.Get(serve.HeaderInternal); v != want {
			t.Errorf("%s: Barq-Internal = %q, want %q", what, v, want)
		}
		for name, vs := range or.Header {
			if strings.Contains(strings.Join(vs, " "), testSecret) {
				t.Errorf("%s: the master secret reached the origin in %s", what, name)
			}
		}
	}
	e.get("/news/a", nil)
	check("MISS", "alpha.test", false)
	e.do(http.MethodPost, "/news/a", nil)
	check("POST", "alpha.test", false)
	job := revalidate.Job{Key: strings.Repeat("c", 64), URI: "/news/r", Host: "beta.test", Header: http.Header{"Host": {"WWW.Beta.test:443"}}}
	_ = e.h.Fetch(context.Background(), job, "")
	check("revalidate", "www.beta.test", false)
	if _, err := e.h.FetchFragment(context.Background(), "beta.test", "/_barq/frag/x", 1<<20); err != nil {
		t.Fatal(err)
	}
	check("fragment", "beta.test", true)
}

func TestSiteSecretValues(t *testing.T) {
	if got := serve.SiteSecret(testSecret, "Alpha.test:8443"); got != derived("alpha.test") {
		t.Errorf("SiteSecret does not match the documented formula: %q", got)
	}
	if serve.SiteSecret(testSecret, "a.test") == serve.SiteSecret(testSecret, "b.test") {
		t.Error("two hosts share one value")
	}
}

// مضيف خارج serve_hosts لا يصله أي إثبات، حتى حين يذكر X-Barq-Host موقعًا مفعَّلًا.
func TestHostOutsideTheListIsNotSigned(t *testing.T) {
	for _, opt := range []envOpt{withOriginSecret(testSecret), withPerSiteSecret(testSecret)} {
		e := newEnv(t, opt, withHosts("alpha.test"))
		e.get("/news/a", map[string]string{serve.HeaderHost: "evil.test", "Host": "evil.test"})
		or := e.originRequest()
		if or.Host != "evil.test" {
			t.Fatalf("test setup: origin saw Host %q", or.Host)
		}
		if or.Header.Get(serve.HeaderProof) != "" || or.Header.Get(serve.HeaderEdge) != "" {
			t.Errorf("a host outside serve_hosts was signed: %v", or.Header)
		}
		e.get("/news/a", nil)
		if e.originRequest().Header.Get(serve.HeaderProof) == "" {
			t.Error("the enabled host lost its proof")
		}
	}
}

// Apache يضيف Barq-Proof إلى Vary حين يقرؤه شرط في إعداده؛ الزائر لا يرى اسمه، والرد يُخزَّن.
func TestInternalNamesRemovedFromVary(t *testing.T) {
	e := newEnv(t)
	e.setOrigin(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Barq-Proof,Accept-Encoding")
		w.Header().Add("Vary", "X-Barq-Anything")
		originPage(w, r)
	})
	res, _ := e.get("/news/v", nil)
	miss := strings.Join(res.Header.Values("Vary"), ", ")
	e.waitStored(1)
	res, _ = e.get("/news/v", nil)
	hit := strings.Join(res.Header.Values("Vary"), ", ")
	if res.Header.Get("X-Barq-Cache") != "HIT" {
		t.Fatalf("not cached: %q", res.Header.Get("X-Barq-Cache"))
	}
	if miss != "Accept-Encoding" {
		t.Errorf("MISS: Vary = %q", miss)
	}
	if strings.Contains(strings.ToLower(hit), "barq") {
		t.Errorf("HIT: Vary = %q", hit)
	}
}

// مستمع الزائر على unix socket: كاش كامل، وسلسلة X-Forwarded-For تصل كما كتبها Nginx.
func TestServeOverUnixSocket(t *testing.T) {
	e := newEnv(t)
	path := filepath.Join(t.TempDir(), "serve.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	front := &httptest.Server{Listener: ln, Config: &http.Server{Handler: e.h}}
	front.Start()
	t.Cleanup(front.Close)
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}}
	get := func() *http.Response {
		req, _ := http.NewRequest(http.MethodGet, "http://alpha.test/news/u", nil)
		req.Header.Set(serve.HeaderHost, "alpha.test")
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		req.Header.Set("X-Forwarded-Proto", "https")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res
	}
	get()
	if v := e.originRequest().Header.Get("X-Forwarded-For"); v != "203.0.113.9" {
		t.Errorf("X-Forwarded-For = %q", v)
	}
	e.waitStored(1)
	if v := get().Header.Get("X-Barq-Cache"); v != "HIT" {
		t.Errorf("second request = %q", v)
	}
}
