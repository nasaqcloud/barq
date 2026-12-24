package rules

import (
	"net/http"
	"slices"

	"barq/engine/internal/lookup"
)

// Request ما تحتاجه القواعد من الطلب؛ لا يعتمد على net/http كي تبقى الواجهة قابلة للاستبدال.
type Request struct {
	Host   string
	Method string
	Path   string
	Query  string // الاستعلام الخام بلا "?"
	Header http.Header
}

// Decision نتيجة مطابقة طلب بالقواعد.
type Decision struct {
	Action         Action
	Policy         Policy
	VaryBy         []string
	WarmAfterPurge bool
	RuleIndex      int // -1 عند عدم مطابقة أي قاعدة
	allowQuery     *[]string
}

// Query الاستعلام كما يدخل المفتاح ووسم الرابط: بقائمة allow_query البيضاء للقاعدة إن وُجدت، وإلا كما هو.
// ignore_query يُطبَّق بعدها في lookup.
func (d Decision) Query(raw string) string {
	if d.allowQuery == nil || raw == "" {
		return raw
	}
	return lookup.FilterQuery(raw, *d.allowQuery)
}

// Decide يطبّق أول قاعدة مطابقة ويملأ الأزمنة الفارغة من defaults.
func (c *Config) Decide(req Request) Decision {
	target := req.Path
	if req.Query != "" {
		target += "?" + req.Query
	}
	for i := range c.Rules {
		r := &c.Rules[i]
		if !r.Match.matches(req, target) {
			continue
		}
		return Decision{
			Action:         r.Action,
			Policy:         c.policyFor(r),
			VaryBy:         mergeVary(c.Key.VaryBy, r.VaryBy),
			WarmAfterPurge: r.WarmAfterPurge,
			RuleIndex:      i,
			allowQuery:     r.AllowQuery,
		}
	}
	return Decision{Action: ActionCache, Policy: c.Defaults, VaryBy: c.Key.VaryBy, RuleIndex: -1}
}

func (c *Config) policyFor(r *Rule) Policy {
	p := c.Defaults
	if r.TTL > 0 {
		p.TTL = r.TTL
	}
	if r.Stale > 0 {
		p.Stale = r.Stale
	}
	if r.StaleIfError > 0 {
		p.StaleIfError = r.StaleIfError
	}
	return p
}

func (m *Match) matches(req Request, target string) bool {
	if m.path != nil && !m.path.MatchString(target) {
		return false
	}
	if m.host != nil && !m.host.MatchString(req.Host) {
		return false
	}
	if len(m.Method) > 0 && !slices.Contains(m.Method, req.Method) {
		return false
	}
	for name, re := range m.header {
		if !re.MatchString(req.Header.Get(name)) {
			return false
		}
	}
	return true
}

func mergeVary(base, extra []string) []string {
	if len(extra) == 0 {
		return base
	}
	out := slices.Clone(base)
	for _, v := range extra {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}
