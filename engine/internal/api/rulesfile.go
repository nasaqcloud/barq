package api

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"barq/engine/internal/rules"
)

// ملف الإعدادات وتحريره حيًا (SPEC §8، المرحلة 8، ADR-008): GET/PUT /rules وSIGHUP.
// الملف مصدر الحقيقة: PUT يكتبه ذريًا ثم يطبّقه، فما يُطبَّق هو ما يبقى بعد إعادة التشغيل.

// RedactedToken ما يظهر مكان كل سرّ في GET /rules (admin_token وserve_origin_secret وكلمة مرور store.redis)، ويُقبل
// في PUT بمعنى «أبقِ القيمة الحالية».
const RedactedToken = "***"

// secretLines سطر كل سرّ في YAML (مفتاح في أول السطر بعد مسافات، لا داخل تعليق). المجموعة 2 القيمة.
var secretLines = []*regexp.Regexp{
	regexp.MustCompile(`(?m)^(\s*admin_token:[ \t]*)("[^"\n]*"|'[^'\n]*'|[^\s#]*)`),
	regexp.MustCompile(`(?m)^(\s*serve_origin_secret:[ \t]*)("[^"\n]*"|'[^'\n]*'|[^\s#]*)`),
}

// redisLine كلمة مرور store.redis وحدها (المجموعة 2)؛ العنوان ورقم القاعدة يبقيان ظاهرين.
var redisLine = regexp.MustCompile(`(?m)^(\s*redis:[ \t]*["']?rediss?://[^:@/\s"']*:)([^@\s"']*)@`)

type rulesFile struct {
	mu       sync.Mutex // PUT وSIGHUP لا يتداخلان
	path     string
	override func(*rules.Config) // ما تفرضه البيئة فوق الملف (BARQ_ADMIN_TOKEN…)
}

// EnableRulesFile يفعّل /rules وReloadRules على ملف الإعدادات. override يُطبَّق على كل إعداد يُحمَّل منه.
func (s *Server) EnableRulesFile(path string, override func(*rules.Config)) {
	if override == nil {
		override = func(*rules.Config) {}
	}
	s.rules = &rulesFile{path: path, override: override}
}

// ReloadRules يعيد قراءة الملف (SIGHUP). الحقول غير الحية تُعاد ولا تُطبَّق حتى إعادة التشغيل؛ الباقي يسري فورًا.
func (s *Server) ReloadRules() (restart []string, err error) {
	if s.rules == nil {
		return nil, errors.New("rules file not configured")
	}
	s.rules.mu.Lock()
	defer s.rules.mu.Unlock()
	cur, err := rules.Load(s.rules.path)
	if err != nil {
		return nil, err
	}
	s.rules.override(cur)
	restart = rules.RestartFields(s.cfg.Load(), cur)
	s.SetConfig(keepRestartFields(s.cfg.Load(), cur))
	return restart, nil
}

// keepRestartFields الإعداد الجديد بحقوله الحية، وحقول إعادة التشغيل من الجاري (لا تتغير تحت محرك يعمل).
func keepRestartFields(running, next *rules.Config) *rules.Config {
	out := *next
	out.Engine = running.Engine
	st := running.Store
	st.MaxBodyMB, st.Precompress = next.Store.MaxBodyMB, next.Store.Precompress
	out.Store = st
	out.Logging = running.Logging
	return &out
}

func (s *Server) handleRulesGet(w http.ResponseWriter, _ *http.Request) {
	if s.rules == nil {
		writeError(w, http.StatusNotFound, "rules file not configured")
		return
	}
	data, err := os.ReadFile(s.rules.path)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "read config file")
		return
	}
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	_, _ = w.Write(redactSecrets(data, s.cfg.Load()))
}

// handleRulesPut PUT /rules[?dry_run=1]: جسم YAML كامل للملف. يُرفض (والجاري كما هو) إن لم يكن صالحًا (422)، أو غيّر
// حقلًا لا يسري إلا بإعادة تشغيل (409 بأسمائها)، أو تعذّرت الكتابة. admin_token يُرسل "***" ليبقى كما هو.
func (s *Server) handleRulesPut(w http.ResponseWriter, r *http.Request) {
	if s.rules == nil {
		writeError(w, http.StatusNotFound, "rules file not configured")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxAdminBody+1))
	if err != nil || len(body) > maxAdminBody {
		writeError(w, http.StatusRequestEntityTooLarge, "config larger than 1 MiB")
		return
	}
	s.rules.mu.Lock()
	defer s.rules.mu.Unlock()

	current, err := os.ReadFile(s.rules.path)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "read config file")
		return
	}
	body = restoreSecrets(body, current)
	next, err := rules.ParseStrict(body)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	old, err := rules.Parse(current)
	if err != nil { // الملف على القرص تالف (عُدّل يدويًا): المقارنة بالجاري
		old = s.cfg.Load()
	}
	if fields := rules.RestartFields(old, next); len(fields) > 0 {
		w.Header().Set("X-Barq-Reason", "restart required")
		writeJSON(w, http.StatusConflict, map[string]any{"error": "fields that need an engine restart changed", "fields": fields})
		return
	}
	out := map[string]any{"valid": true, "rules": len(next.Rules), "applied": false}
	if r.URL.Query().Get("dry_run") == "1" {
		writeJSON(w, http.StatusOK, out)
		return
	}
	if err := writeAtomic(s.rules.path, body); err != nil {
		s.logger.Error("write config file", "path", s.rules.path, "err", err)
		writeError(w, http.StatusInternalServerError, "config file not writable")
		return
	}
	s.rules.override(next)
	s.SetConfig(keepRestartFields(s.cfg.Load(), next))
	s.logger.Warn("audit: rules replaced", "rules", len(next.Rules), "remote", r.RemoteAddr)
	out["applied"] = true
	writeJSON(w, http.StatusOK, out)
}

// redactSecrets يخفي الأسرار من نص الملف. بعد استبدال الأسطر المعروفة تُمحى كل قيمة سرّية بقيت في أي مكان آخر:
// تعليق، أو صيغة YAML مضغوطة لا يراها التعبير النمطي.
func redactSecrets(data []byte, running *rules.Config) []byte {
	secrets := secretValues(running)
	if onDisk, err := rules.Parse(data); err == nil {
		secrets = append(secrets, secretValues(onDisk)...)
	}
	for _, re := range secretLines {
		data = re.ReplaceAll(data, []byte(`${1}"`+RedactedToken+`"`))
	}
	data = redisLine.ReplaceAll(data, []byte(`${1}`+RedactedToken+`@`))
	for _, v := range secrets {
		data = bytes.ReplaceAll(data, []byte(v), []byte(RedactedToken))
	}
	return data
}

func secretValues(c *rules.Config) []string {
	list := []string{c.Engine.AdminToken, c.Engine.ServeOriginSecret}
	if u, err := url.Parse(c.Store.Redis); err == nil && u.User != nil {
		if p, ok := u.User.Password(); ok {
			list = append(list, p, u.User.String()) // كما هي وبترميز الرابط
			if _, raw, ok := strings.Cut(u.User.String(), ":"); ok {
				list = append(list, raw)
			}
		}
	}
	// قيمة قصيرة (كلمة مرور من حرفين) لو مُحيت من كل النص لأتلفته؛ سطرها أُخفي أعلاه
	return slices.DeleteFunc(list, func(v string) bool { return len(v) < 6 || v == RedactedToken || v == PlaceholderToken })
}

// restoreSecrets يضع قيم الملف الحالي مكان "***" في الجسم الجديد.
func restoreSecrets(body, current []byte) []byte {
	for _, re := range secretLines {
		m := re.FindSubmatch(current)
		if m == nil {
			continue
		}
		body = re.ReplaceAllFunc(body, func(line []byte) []byte {
			sub := re.FindSubmatch(line)
			if strings.Trim(string(sub[2]), `"'`) == RedactedToken {
				return append(append([]byte{}, sub[1]...), m[2]...)
			}
			return line
		})
	}
	if m := redisLine.FindSubmatch(current); m != nil {
		body = redisLine.ReplaceAllFunc(body, func(line []byte) []byte {
			sub := redisLine.FindSubmatch(line)
			if string(sub[2]) == RedactedToken {
				return append(append(append([]byte{}, sub[1]...), m[2]...), '@')
			}
			return line
		})
	}
	return body
}

// writeAtomic ملف مؤقت في نفس المجلد ثم rename: القارئ يرى القديم أو الجديد كاملًا، بصلاحيات الملف الأصلي.
func writeAtomic(path string, data []byte) error {
	mode := os.FileMode(0o640)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".barq.yaml-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // بلا أثر بعد rename الناجح
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("rename: %w", err)
	}
	return nil
}
