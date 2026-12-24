package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func pageURIs(t *testing.T, out map[string]any) []string {
	t.Helper()
	var uris []string
	for _, p := range out["pages"].([]any) {
		uris = append(uris, p.(map[string]any)["uri"].(string))
	}
	slices.Sort(uris)
	return uris
}

func TestPagesByTagAndPath(t *testing.T) {
	hs := newHarness(t)
	hs.withToken(testToken)
	hs.cached("/news/1", "post:1,home")
	hs.cached("/news/sport/2", "post:2")
	hs.cached("/", "home")
	hs.host = "b.example"
	hs.cached("/news/1", "post:1")
	hs.host = ""

	code, out := hs.adminGet("/pages?tag=post:1")
	if code != 200 || out["total"] != float64(2) || len(out["pages"].([]any)) != 2 {
		t.Fatalf("pages by tag = %d %v", code, out)
	}
	_, out = hs.adminGet("/pages?tag=post:1&host=example.com")
	if out["total"] != float64(1) {
		t.Fatalf("pages by tag+host = %v", out)
	}
	p := out["pages"].([]any)[0].(map[string]any)
	if p["uri"] != "/news/1" || p["host"] != "example.com" || p["state"] != "fresh" || p["invalidated"] != false ||
		p["status"] != float64(200) || p["bytes"].(float64) <= 0 {
		t.Fatalf("page = %v", p)
	}
	// الوسوم الظاهرة: المصدر وsite، بلا المقيَّدة ولا وسم الرابط
	if got := p["tags"].([]any); len(got) != 3 || got[0] != "post:1" || got[1] != "home" || got[2] != "site" {
		t.Fatalf("visible tags = %v", got)
	}

	// بعد purge كسول: مُبطَلة وحالتها stale (ضمن نافذة stale)
	hs.admin("/purge", testToken, `{"tags":["home"],"host":"example.com"}`)
	_, out = hs.adminGet("/pages?tag=home&host=example.com")
	for _, p := range out["pages"].([]any) {
		if pm := p.(map[string]any); pm["invalidated"] != true || pm["state"] != "stale" {
			t.Fatalf("after purge = %v", pm)
		}
	}

	_, out = hs.adminGet("/pages?path=/news/*")
	if got := pageURIs(t, out); !slices.Equal(got, []string{"/news/1", "/news/1", "/news/sport/2"}) || out["next"] != "0" {
		t.Fatalf("pages by path = %v (next %v)", got, out["next"])
	}
	_, out = hs.adminGet("/pages?path=/news/*&host=b.example")
	if got := pageURIs(t, out); !slices.Equal(got, []string{"/news/1"}) {
		t.Fatalf("pages by path+host = %v", got)
	}
	_, out = hs.adminGet("/pages?path=/")
	if got := pageURIs(t, out); !slices.Equal(got, []string{"/"}) {
		t.Fatalf("exact path = %v", got)
	}

	for _, bad := range []string{"/pages", "/pages?tag=a&path=/", "/pages?tag=" + strings.Repeat("x", 70),
		"/pages?tag=home&host=a/b", "/pages?path=/&cursor=x"} {
		if code, _ := hs.adminGet(bad); code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", bad, code)
		}
	}
}

func TestGlobMatcher(t *testing.T) {
	for _, c := range []struct {
		pattern, path string
		want          bool
	}{
		{"/news/*", "/news/a/b", true}, {"/news/*", "/news/", true}, {"/news/*", "/sport/news/1", false},
		{"/news", "/news", true}, {"/news", "/news/1", false}, {"*.xml", "/sitemap.xml", true},
		{"/a/*/c", "/a/b/x/c", true}, {"/a/*/c", "/a/b/c/d", false}, {"*", "/anything", true},
	} {
		if got := globMatcher(c.pattern)(c.path); got != c.want {
			t.Errorf("glob(%q, %q) = %v", c.pattern, c.path, got)
		}
	}
}

func TestWarm(t *testing.T) {
	hs := newHarness(t)
	hs.withToken(testToken)

	// بلا قناة تجديد: 503
	if rec := hs.admin("/warm", testToken, `{"urls":["http://example.com/a"]}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("warm without fetcher = %d", rec.Code)
	}

	f := &fakeFetcher{body: "warmed"}
	hs.withRevalidation(f)
	rec := hs.admin("/warm", testToken, `{"urls":["http://EXAMPLE.com:8180/warm?x=1","http://example.com/wp-admin/","ftp://example.com/a","nope"]}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("warm = %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Queued  int        `json:"queued"`
		Skipped []warmSkip `json:"skipped"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Queued != 1 || len(out.Skipped) != 3 || !strings.Contains(out.Skipped[0].Reason, "bypass") {
		t.Fatalf("warm response = %+v", out)
	}
	waitFor(t, "warm fetch", func() bool { return f.calls.Load() == 1 })
	f.mu.Lock()
	job := f.jobs[0]
	f.mu.Unlock()
	// المضيف في المفتاح بلا منفذ، وHost الطلب للمصدر كما في الرابط
	if job.Host != "example.com" || job.Header.Get("Host") != "EXAMPLE.com:8180" || job.URI != "/warm?x=1" {
		t.Fatalf("warm job = %+v", job)
	}
	// السكيم من الرابط يصل المصدر: بدونه تُولَّد نسخة https بروابط http://
	if job.Header.Get("X-Forwarded-Proto") != "http" {
		t.Fatalf("warm scheme = %q", job.Header.Get("X-Forwarded-Proto"))
	}
	// أول زائر بعد التسخين: HIT بالنسخة المسخّنة
	waitFor(t, "warmed page", func() bool { return hs.lookup("GET", "/warm", "x=1", viaHTTP).Body.String() == "warmed" })
	if rec := hs.lookup("GET", "/warm", "x=1", viaHTTP); rec.Header().Get("X-Barq-Cache") != cacheHit {
		t.Fatalf("after warm = %s", rec.Header().Get("X-Barq-Cache"))
	}

	for _, body := range []string{`{"urls":[]}`, `{}`, `nope`} {
		if rec := hs.admin("/warm", testToken, body); rec.Code != http.StatusBadRequest {
			t.Errorf("warm %s = %d", body, rec.Code)
		}
	}
}
