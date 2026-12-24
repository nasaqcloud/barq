package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"barq/engine/internal/rules"
)

const rulesYAML = `# barq.yaml للاختبار — التعليقات تبقى
engine:
  admin_token: "` + testToken + `"   # من install.sh
  workers: 4
defaults: {ttl: 60, stale: 300}
rules:
  - match: { path: "^/wp-admin" }
    action: bypass
`

func (hs *harness) adminDo(method, path, body string) *httptest.ResponseRecorder {
	hs.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	hs.srv.AdminHandler().ServeHTTP(rec, req)
	return rec
}

func newRulesHarness(t *testing.T) (*harness, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "barq.yaml")
	if err := os.WriteFile(path, []byte(rulesYAML), 0o640); err != nil {
		t.Fatal(err)
	}
	cfg, err := rules.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	hs := newHarness(t)
	hs.srv.SetConfig(cfg)
	hs.srv.EnableRulesFile(path, nil)
	return hs, path
}

func TestRulesGetRedactsToken(t *testing.T) {
	hs, _ := newRulesHarness(t)
	rec := hs.adminDo(http.MethodGet, "/rules", "")
	body := rec.Body.String()
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/yaml") {
		t.Fatalf("GET /rules = %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	if strings.Contains(body, testToken) || !strings.Contains(body, `admin_token: "***"   # من install.sh`) ||
		!strings.Contains(body, "# barq.yaml للاختبار — التعليقات تبقى") {
		t.Fatalf("GET /rules body:\n%s", body)
	}
}

func TestRulesPutLiveAndPersisted(t *testing.T) {
	hs, path := newRulesHarness(t)
	hs.expect("/nocache", cacheMiss, "")
	edited := strings.Replace(hs.adminDo(http.MethodGet, "/rules", "").Body.String(),
		"rules:\n", "rules:\n  - match: { path: \"^/nocache\" }\n    action: bypass\n", 1)

	// dry_run: صالح ولا شيء يتغير
	rec := hs.adminDo(http.MethodPut, "/rules?dry_run=1", edited)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 200 || out["valid"] != true || out["applied"] != false || out["rules"] != float64(2) {
		t.Fatalf("dry run = %d %v", rec.Code, out)
	}
	if b, _ := os.ReadFile(path); string(b) != rulesYAML {
		t.Fatal("dry run wrote the file")
	}
	hs.expect("/nocache", cacheMiss, "")

	rec = hs.adminDo(http.MethodPut, "/rules", edited)
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 200 || out["applied"] != true {
		t.Fatalf("PUT = %d %v", rec.Code, out)
	}
	hs.expect("/nocache", cacheBypass, "") // حيًا بلا إعادة تشغيل
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), `admin_token: "`+testToken+`"   # من install.sh`) || !strings.Contains(string(b), "^/nocache") {
		t.Fatalf("persisted file:\n%s", b)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %v", fi.Mode().Perm())
	}
	// التوكن ما زال يعمل (لم يُستبدل بـ ***)
	if rec := hs.adminDo(http.MethodGet, "/rules", ""); rec.Code != 200 {
		t.Fatalf("token after PUT = %d", rec.Code)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatalf("temp files left: %v", entries)
	}
}

func TestRulesPutRejects(t *testing.T) {
	hs, path := newRulesHarness(t)
	for name, c := range map[string]struct {
		body   string
		code   int
		fields string
	}{
		"yaml":          {"rules: [\n", http.StatusUnprocessableEntity, ""},
		"unknown field": {strings.Replace(rulesYAML, "workers: 4", "workerz: 4", 1), http.StatusUnprocessableEntity, ""},
		"bad regex":     {strings.Replace(rulesYAML, "^/wp-admin", "(", 1), http.StatusUnprocessableEntity, ""},
		"restart field": {strings.Replace(rulesYAML, "workers: 4", "workers: 8", 1), http.StatusConflict, "engine.workers"},
		"token change":  {strings.Replace(rulesYAML, testToken, "ffffffffffffffffffffffffffffffffff", 1), http.StatusConflict, "engine.admin_token"},
	} {
		rec := hs.adminDo(http.MethodPut, "/rules", c.body)
		if rec.Code != c.code {
			t.Errorf("%s: %d %s, want %d", name, rec.Code, rec.Body, c.code)
		}
		if c.fields != "" && !strings.Contains(rec.Body.String(), `"`+c.fields+`"`) {
			t.Errorf("%s: fields = %s", name, rec.Body)
		}
	}
	if b, _ := os.ReadFile(path); string(b) != rulesYAML {
		t.Fatal("rejected PUT changed the file")
	}
	if rec := hs.adminDo(http.MethodPut, "/rules", strings.Repeat("#", maxAdminBody+1)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("huge body = %d", rec.Code)
	}
	// بلا ملف إعدادات: 404
	plain := newHarness(t)
	plain.withToken(testToken)
	if rec := plain.adminDo(http.MethodGet, "/rules", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("no rules file = %d", rec.Code)
	}
}

// SIGHUP: الحي يسري، وحقول إعادة التشغيل تُعاد ولا تُطبَّق.
func TestReloadRules(t *testing.T) {
	hs, path := newRulesHarness(t)
	next := strings.Replace(rulesYAML, "rules:\n", "rules:\n  - match: { path: \"^/nocache\" }\n    action: bypass\n", 1)
	next = strings.Replace(next, "workers: 4", "workers: 8", 1)
	if err := os.WriteFile(path, []byte(next), 0o640); err != nil {
		t.Fatal(err)
	}
	restart, err := hs.srv.ReloadRules()
	if err != nil || strings.Join(restart, ",") != "engine.workers" {
		t.Fatalf("reload = %v, %v", restart, err)
	}
	hs.expect("/nocache", cacheBypass, "")
	if hs.srv.cfg.Load().Engine.Workers != 4 {
		t.Fatal("restart-only field applied live")
	}
	if err := os.WriteFile(path, []byte("rules: [\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := hs.srv.ReloadRules(); err == nil {
		t.Fatal("broken file reloaded")
	}
	hs.expect("/nocache", cacheBypass, "") // القواعد الجارية باقية
	if _, err := newHarness(t).srv.ReloadRules(); err == nil {
		t.Fatal("reload without rules file")
	}
}

func TestTokenRedactRestore(t *testing.T) {
	cur := []byte("engine:\n  admin_token: secret123 # c\n")
	for _, body := range []string{
		"engine:\n  admin_token: \"***\"\n", "engine:\n  admin_token: '***'\n", "engine:\n  admin_token: ***\n",
	} {
		if got := string(restoreSecrets([]byte(body), cur)); got != "engine:\n  admin_token: secret123\n" {
			t.Errorf("restore(%q) = %q", body, got)
		}
	}
	if got := string(restoreSecrets([]byte("engine:\n  admin_token: other\n"), cur)); !strings.Contains(got, "other") {
		t.Errorf("explicit token overwritten: %q", got)
	}
	if got := string(redactSecrets(cur, rules.Default())); got != "engine:\n  admin_token: \"***\" # c\n" {
		t.Errorf("redact = %q", got)
	}
	if got := string(restoreSecrets([]byte("x: 1\n"), []byte("x: 1\n"))); got != "x: 1\n" {
		t.Errorf("no token = %q", got)
	}
}
