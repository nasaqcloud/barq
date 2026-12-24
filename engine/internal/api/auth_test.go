package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func siteTok(t *testing.T, domain string) string {
	t.Helper()
	tok, err := SiteToken(testToken, domain)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func (hs *harness) get(path, token string) *httptest.ResponseRecorder {
	hs.t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	hs.srv.AdminHandler().ServeHTTP(rec, req)
	return rec
}

// twoSites موقعان على محرك واحد، لكل منهما صفحة بالوسم نفسه.
func twoSites(t *testing.T) *harness {
	hs := newHarness(t)
	hs.withToken(testToken)
	for _, h := range []string{"a.com", "b.com"} {
		hs.host = h
		hs.cached("/p", "post:1")
	}
	return hs
}

func (hs *harness) state(host string) string {
	hs.t.Helper()
	hs.host = host
	rec := hs.lookup("GET", "/p", "", nil)
	if tok := rec.Header().Get("X-Barq-Lock-Token"); tok != "" {
		hs.release(rec.Header().Get("X-Barq-Key"), tok)
	}
	return rec.Header().Get("X-Barq-Cache")
}

// كل طرق المسح بتوكن a.com: موقعه يسقط، وb.com لا يُمس أبدًا — بـ host أو بدونه.
func TestSiteTokenPurgesOnlyItsSite(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
		code             int
		purged           bool
	}{
		{"tags without host", "/purge", `{"tags":["post:1"]}`, 200, true},
		{"hard without host", "/purge", `{"tags":["post:1"],"mode":"hard"}`, 200, true},
		{"tags with own host", "/purge", `{"tags":["post:1"],"host":"a.com"}`, 200, true},
		{"site tag", "/purge", `{"tags":["site"]}`, 200, true},
		{"all, empty body", "/purge/all", ``, 200, true},
		{"all, own host", "/purge/all", `{"host":"A.com."}`, 200, true},
		{"own URL", "/purge/url", `{"urls":["https://a.com/p"]}`, 200, true},
		{"other host", "/purge", `{"tags":["post:1"],"host":"b.com"}`, 403, false},
		{"all, other host", "/purge/all", `{"host":"b.com"}`, 403, false},
		{"other URL", "/purge/url", `{"urls":["https://b.com/p"]}`, 403, false},
		{"own and other URL", "/purge/url", `{"urls":["https://a.com/p","https://b.com/p"]}`, 403, false},
		{"lookalike host", "/purge/all", `{"host":"xa.com"}`, 403, false},
		{"subdomain is another site", "/purge/all", `{"host":"shop.a.com"}`, 403, false},
		{"reserved scoped tag", "/purge", `{"tags":["barq:@b.com/post:1"]}`, 400, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hs := twoSites(t)
			if rec := hs.admin(tc.path, siteTok(t, "a.com"), tc.body); rec.Code != tc.code {
				t.Fatalf("code = %d %s, want %d", rec.Code, rec.Body, tc.code)
			}
			if got := hs.state("b.com"); got != cacheHit {
				t.Errorf("b.com = %s: another site's cache was touched", got)
			}
			if got := hs.state("a.com") != cacheHit; got != tc.purged {
				t.Errorf("a.com purged = %v, want %v", got, tc.purged)
			}
		})
	}
}

func TestSiteTokenCoversWWW(t *testing.T) {
	hs := newHarness(t)
	hs.withToken(testToken)
	hs.host = "www.a.com"
	hs.cached("/p", "post:1")
	if siteTok(t, "www.A.com") != siteTok(t, "a.com") {
		t.Fatal("www and bare domain must share one token")
	}
	if rec := hs.admin("/purge", siteTok(t, "a.com"), `{"tags":["post:1"]}`); rec.Code != 200 {
		t.Fatalf("purge = %d", rec.Code)
	}
	if got := hs.state("www.a.com"); got != cacheMiss {
		t.Fatalf("www.a.com = %s", got)
	}
}

func TestSiteTokenForgery(t *testing.T) {
	hs := twoSites(t)
	good := siteTok(t, "a.com")
	mac := strings.TrimSuffix(strings.TrimPrefix(good, "site."), ".a.com")
	for name, tok := range map[string]string{
		"domain swapped": "site." + mac + ".b.com", "www form": "site." + mac + ".www.a.com",
		"upper case": "site." + mac + ".A.com", "no domain": "site." + mac, "empty mac": "site..a.com",
		"prefix only": "site.", "empty": "", "truncated": good[:len(good)-1],
	} {
		if rec := hs.admin("/purge/all", tok, `{}`); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s = %d", name, rec.Code)
		}
	}
	// تدوير توكن الإدارة يُبطل توكنات المواقع
	hs.withToken(strings.Repeat("z", 40))
	if rec := hs.admin("/purge/all", good, `{}`); rec.Code != http.StatusUnauthorized {
		t.Errorf("after admin token rotation = %d", rec.Code)
	}
	for _, d := range []string{"", "com", "a b.com", "a.com/x", "www."} {
		if tok, err := SiteToken(testToken, d); err == nil {
			t.Errorf("SiteToken(%q) = %q, want an error", d, tok)
		}
	}
	if _, err := SiteToken("CHANGE_ME", "a.com"); err == nil {
		t.Error("a site token must not come from the placeholder")
	}
}

func TestSiteTokenReads(t *testing.T) {
	hs := twoSites(t)
	hs.srv.EnableRulesFile("/nonexistent", nil)
	tok := siteTok(t, "a.com")
	for path, want := range map[string]int{
		"/rules": 403, "/metrics": 403, "/stats?history=1h": 403,
		"/pages?tag=post:1&host=b.com": 403, "/pages?path=/*&host=b.com": 403,
	} {
		if rec := hs.get(path, tok); rec.Code != want {
			t.Errorf("GET %s = %d, want %d", path, rec.Code, want)
		}
	}
	put := httptest.NewRequest(http.MethodPut, "/rules", strings.NewReader("{}"))
	put.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	if hs.srv.AdminHandler().ServeHTTP(rec, put); rec.Code != 403 {
		t.Errorf("PUT /rules = %d", rec.Code)
	}
	for _, path := range []string{"/pages?tag=post:1", "/pages?path=/*", "/pages?tag=site", "/stats"} {
		rec := hs.get(path, tok)
		if rec.Code != 200 || strings.Contains(rec.Body.String(), "b.com") {
			t.Errorf("GET %s = %d %s", path, rec.Code, rec.Body)
		}
	}
	var pages struct {
		Total int        `json:"total"`
		Pages []pageInfo `json:"pages"`
	}
	_ = json.Unmarshal(hs.get("/pages?tag=post:1", tok).Body.Bytes(), &pages)
	if pages.Total != 1 || len(pages.Pages) != 1 || pages.Pages[0].Host != "a.com" {
		t.Errorf("pages = %+v", pages)
	}
	var st struct {
		Site         string
		Hits, Misses uint64
		Pages        *int64
		StoreBytes   *int64 `json:"store_bytes"`
	}
	_ = json.Unmarshal(hs.get("/stats", tok).Body.Bytes(), &st)
	// twoSites: لكل موقع MISS ثم HIT. الإجمالي ضعف ذلك ولا يجوز أن يظهر هنا
	if st.Site != "a.com" || st.Hits != 1 || st.Misses != 1 || st.Pages == nil || *st.Pages != 1 || st.StoreBytes != nil {
		t.Errorf("stats = %+v", st)
	}
	var all struct{ Hits, Misses uint64 }
	_ = json.Unmarshal(hs.get("/stats", testToken).Body.Bytes(), &all)
	if all.Hits != 2 || all.Misses != 2 {
		t.Errorf("admin stats = %+v", all)
	}
}

func TestSiteTokenWarm(t *testing.T) {
	hs := twoSites(t)
	f := &fakeFetcher{body: "warmed"}
	hs.withRevalidation(f)
	rec := hs.admin("/warm", siteTok(t, "a.com"), `{"urls":["https://b.com/x","https://a.com/x"]}`)
	var out struct {
		Queued  int
		Skipped []warmSkip
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusAccepted || out.Queued != 1 || len(out.Skipped) != 1 || out.Skipped[0].URL != "https://b.com/x" {
		t.Fatalf("warm = %d %s", rec.Code, rec.Body)
	}
}

// موقع يستهلك حدّه لا يوقف مسح موقع آخر ولا المدير.
func TestSiteRateLimitIsPerSite(t *testing.T) {
	hs := twoSites(t)
	tok := siteTok(t, "a.com")
	last := 0
	for range purgeRatePerSec + 5 {
		last = hs.admin("/purge/all", tok, `{}`).Code
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("a.com after the limit = %d", last)
	}
	if got := hs.admin("/purge/all", siteTok(t, "b.com"), `{}`).Code; got != 200 {
		t.Errorf("b.com = %d", got)
	}
	if got := hs.admin("/purge/all", testToken, `{}`).Code; got != 200 {
		t.Errorf("admin = %d", got)
	}
}

// معالج وصل إليه طلب بلا مصادقة (خطأ برمجي مستقبلي) لا يصل إلى أي موقع.
func TestZeroScopeReachesNothing(t *testing.T) {
	hs := twoSites(t)
	rec := httptest.NewRecorder()
	hs.srv.handlePurgeAll(rec, httptest.NewRequest(http.MethodPost, "/purge/all", strings.NewReader(`{}`)))
	if rec.Code == 200 || hs.state("a.com") != cacheHit || hs.state("b.com") != cacheHit {
		t.Fatalf("unauthenticated handler = %d", rec.Code)
	}
}
