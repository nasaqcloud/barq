package serve

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"

	"barq/engine/internal/revalidate"
)

// originOpts ما يحتاجه Director لكل طلب على حِدة (ReverseProxy واحد لكل العملية).
type originOpts struct {
	host     string // Host الزائر كما وصل — يُحفظ كما هو (canonical redirects تتبعه)
	forStore bool   // رد سيُخزَّن: يُطلب من المصدر خامًا (المحرك يضغط مسبقًا، ADR-003)
	quick    bool   // للمفتاح نسخة احتياطية: مهلة upstream_timeout_ms تسري (originTransport)
}

type originCtxKey struct{}

func errBadOrigin(raw string, err error) error {
	return fmt.Errorf("engine.serve_origin %q ليس عنوانًا صالحًا: %v", raw, err)
}

// newTransport نقل واحد للمصدر. المهلة على **هيدرات الرد** لا على الطلب كله: مهلة سياق كاملة
// كانت ستقطع رفع ملف كبير أو تنزيلًا طويلًا (ما يقابل proxy_read_timeout لا حدًّا كليًا).
func newTransport(timeout time.Duration) *http.Transport {
	return &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: timeout,
		ExpectContinueTimeout: time.Second,
		// المصدر محلي (Apache على 127.0.0.1): لا فائدة من ضغط النقل، والمحرك يحتاج الخام.
		DisableCompression: true,
	}
}

// originTransport يختار المهلة لكل طلب زائر: القصيرة حين توجد نسخة احتياطية تُخدم عند انتهائها
// (stale-if-error)، وبلا مهلة هيدرات فيما عداه. قطع طلب لا بديل له لا يحمي أحدًا: الزائر يرى 502
// وPHP يكمل عمله على أي حال — وقد كان يقطع wp-admin والدفع والأرشيفات البطيئة بعد 5 ثوانٍ.
// الحد حينها لـ Nginx (proxy_read_timeout): إغلاقه الاتصال يلغي سياق الطلب فيُغلق طلب المصدر معه.
type originTransport struct{ quick, patient http.RoundTripper }

func (t originTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if opts, _ := r.Context().Value(originCtxKey{}).(*originOpts); opts != nil && opts.quick {
		return t.quick.RoundTrip(r)
	}
	return t.patient.RoundTrip(r)
}

func newReverseProxy(h *Handler) *httputil.ReverseProxy {
	target := h.origin
	rp := &httputil.ReverseProxy{
		Transport: originTransport{quick: h.transport, patient: newTransport(0)},
		// Director لا Rewrite عن قصد: Director يُلحق عنوان العميل بـ X-Forwarded-For القادم من
		// Nginx بدل أن يستبدله، فلا تُفقد سلسلة الوسطاء (SetXForwarded تستبدلها).
		Director: func(out *http.Request) {
			out.URL.Scheme = target.Scheme
			out.URL.Host = target.Host
			out.URL.Path, out.URL.RawPath = joinURLPath(target, out.URL)
			if target.RawQuery != "" && out.URL.RawQuery != "" {
				out.URL.RawQuery = target.RawQuery + "&" + out.URL.RawQuery
			} else if target.RawQuery != "" {
				out.URL.RawQuery = target.RawQuery
			}
			if _, ok := out.Header["User-Agent"]; !ok {
				out.Header.Set("User-Agent", "")
			}
			opts, _ := out.Context().Value(originCtxKey{}).(*originOpts)
			if opts != nil && opts.host != "" {
				// Host الزائر يُحفظ: المصدر (WordPress) يولّد الصفحة والروابط حسبه.
				out.Host = opts.host
			}
			// X-Forwarded-Host/Proto: لا نلمسهما إن ضبطهما Nginx — هو وحده يعرف السكيم الحقيقي
			// (TLS ينتهي عنده) ولو أعدنا كتابتهما لقلنا للمصدر http على موقع HTTPS.
			if out.Header.Get("X-Forwarded-Host") == "" && out.Host != "" {
				out.Header.Set("X-Forwarded-Host", out.Host)
			}
			if out.Header.Get("X-Forwarded-Proto") == "" {
				out.Header.Set("X-Forwarded-Proto", "http")
			}
			// ADR-007/ADR-010: إشارة «Barq أمامك» للمصدر وإثباتها. الزائر لا يستطيع تزويرها
			// لأنها تُمحى من طلبه عند باب المحرك (sanitizeInbound) ثم نضبطها هنا وحدنا.
			// تُوضع على **كل** طلب نحو المصدر — بما فيه BYPASS والتمرير — لأن Nasaq Cache
			// تحتاج معرفة أن Barq أمامها كي لا تكيّش مرة ثانية ولا تُسقط X-Barq-Tags.
			h.signOrigin(out)
			if opts != nil && opts.forStore {
				// المصدر يرد خامًا: المحرك يخزّن الخام ويولّد gzip/br مسبقًا (ADR-003).
				out.Header.Del("Accept-Encoding")
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			h.stats.OriginError.Add(1)
			h.logger.Warn("serve: origin request failed", "path", r.URL.Path, "err", err)
			if c, ok := w.(*capture); ok {
				c.originFailed()
				return
			}
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	return rp
}

// إشارتا المصدر على مسار cPanel (ADR-010) — ولماذا يلزمهما سرّ.
//
// على OpenResty تصل الإشارتان PHP بوصفهما **متغيّري بيئة** (`fastcgi_param BARQ_EDGE 1` و
// `BARQ_INTERNAL 1`)، فلا يستطيع زائر تزويرهما: هيدر HTTP يصل PHP باسم `HTTP_*` مختلف.
// على cPanel المصدر Apache يُطلب عبر HTTP، فلا سبيل إلا الهيدرات — وPHP يراها
// `$_SERVER['HTTP_BARQ_EDGE']` / `HTTP_BARQ_INTERNAL`. **قبولها بهذا الشكل في الـ SDK ثغرة
// تصعيد صلاحية**: nginx لا يفرّغ هيدرات Barq إلا على كتلة دومين Barq، فعلى أي دومين آخر يصل
// هيدر الزائر إلى Apache كما هو ويفتح `/_barq/frag/`.
//
// الحل: **Apache هو من يترجم الهيدر إلى متغيّر بيئة**، بشرط إثبات أن الطلب جاء من محركنا.
// الإثبات سرّ مشترك لكل تثبيت (engine.serve_origin_secret) يحمله الهيدر نفسه قيمةً:
//
//	SetEnvIf Barq-Proof    "^<secret>$" BARQ_EDGE=1
//	SetEnvIf Barq-Internal "^<secret>$" BARQ_INTERNAL=1
//
// فالسرّ قيمة الهيدر لا هيدر ثالث، فلا نحتاج «و» منطقيًا في mod_setenvif (لا يملكها)، ولا
// mod_rewrite. الملف الذي يكتبه رعد لكل دومين يولّده modules/barq/barq_apache.sh في مستودع رعد.
//
// لماذا لا يكفي حصر المصدر بعنوان IP: على cPanel كل شيء يصل Apache من 127.0.0.1 —
// زائر → nginx → Apache على الدومين غير المفعَّل، وزائر → nginx → محرك → Apache على المفعَّل.
// والعنوان نفسه يعيد mod_remoteip كتابته إلى عنوان الزائر (رعد يثق بـ nginx فيه)، فلا يصلح
// هوية. التفصيل وبقية البدائل المرفوضة في docs/serve.md.
//
// EdgeVersion قيمة `BARQ_EDGE` كما في ADR-007: إصدار العقد لا مجرد «1» منطقية.
const (
	HeaderEdge     = "Barq-Edge"
	HeaderInternal = "Barq-Internal"
	HeaderProof    = "Barq-Proof"
	EdgeVersion    = "1"
)

// signOrigin يضع إشارة «Barq أمامك» وإثباتها على طلب ذاهب إلى المصدر. يُنادى **بعد**
// sanitizeInbound دائمًا، فما يضعه هنا هو الوحيد الذي يصل المصدر.
// بلا سرّ مُعدّ: لا هيدر إثبات إطلاقًا — فتثبيت OpenResty القائم لا يرى بايتًا جديدًا.
//
// دومين غير مفعَّل لا يصله شيء على أي مسار (تمرير، مفتاح الطوارئ، ما بعد panic): لا كاش أمامه، ولا إعداد Apache
// يحذف الإثبات قبل تطبيقه. الفحص بـ Host الذاهب إلى Apache لأنه ما يختار التطبيق الذي سيقرأ الهيدر.
func (h *Handler) signOrigin(req *http.Request) {
	if h.hosts != nil && !h.hosts[normalizeHost(req.Host)] {
		return
	}
	req.Header.Set(HeaderEdge, EdgeVersion)
	if v := h.proof(req.Host); v != "" {
		req.Header.Set(HeaderProof, v)
	}
}

// proof قيمة الإثبات لطلب ذاهب إلى host. المشتقة تتبع Host الذي يصل Apache، لأنه ما يختار به إعداد الدومين
// (وفيه القيمة المتوقعة)، لا اسم مفتاح الكاش.
func (h *Handler) proof(host string) string {
	if h.cfg.OriginSecret == "" || !h.cfg.PerSiteSecret {
		return h.cfg.OriginSecret
	}
	return SiteSecret(h.cfg.OriginSecret, host)
}

// siteSecretLabel يفصل هذا الاشتقاق عن أي استعمال آخر للسرّ. جزء من العقد مع مولّد إعداد Apache (رعد).
const siteSecretLabel = "barq-origin:v1:"

// SiteSecret إثبات مضيف واحد: hex(HMAC-SHA256(السرّ، "barq-origin:v1:" + المضيف بأحرف صغيرة وبلا منفذ)).
// معرفته لا تكشف السرّ ولا إثبات مضيف آخر (ADR-011). www والدومين المجرد قيمتان.
func SiteSecret(secret, host string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(siteSecretLabel + normalizeHost(host)))
	return hex.EncodeToString(mac.Sum(nil))
}

// internalValue قيمة Barq-Internal على طلب جزء. مع سرّ: قيمة الإثبات نفسها (فـ SetEnvIf يطابقها
// حرفيًا). بلا سرّ: "1" كما كانت — لا تفتح شيئًا لأن Apache بلا الملف المولَّد لا يترجمها أصلًا.
func (h *Handler) internalValue(host string) string {
	if v := h.proof(host); v != "" {
		return v
	}
	return "1"
}

// joinURLPath نسخة مطابقة لسلوك httputil.NewSingleHostReverseProxy مع مسار هدف غير جذري.
func joinURLPath(a, b *url.URL) (path, rawpath string) {
	if a.RawPath == "" && b.RawPath == "" {
		return singleJoin(a.Path, b.Path), ""
	}
	apath, bpath := a.EscapedPath(), b.EscapedPath()
	return singleJoin(a.Path, b.Path), singleJoin(apath, bpath)
}

func singleJoin(a, b string) string {
	switch {
	case a == "" || a == "/":
		return b
	case b == "":
		return a
	}
	aslash, bslash := a[len(a)-1] == '/', b[0] == '/'
	switch {
	case aslash && bslash:
		return a + b[1:]
	case !aslash && !bslash:
		return a + "/" + b
	}
	return a + b
}

// toOrigin يمرر الطلب إلى المصدر عبر ReverseProxy القياسي. كل ما لا يُخدم من الكاش يمر هنا:
// chunked وkeepalive والهيدرات hop-by-hop والرفع الكبير شأن المكتبة القياسية لا شأننا.
// quick: للمفتاح نسخة احتياطية، فتسري مهلة upstream_timeout_ms (originTransport).
func (h *Handler) toOrigin(cp *capture, r *http.Request, visitorHost string, forStore, quick bool) {
	ctx := context.WithValue(r.Context(), originCtxKey{}, &originOpts{host: visitorHost, forStore: forStore, quick: quick})
	h.proxy.ServeHTTP(cp, r.WithContext(ctx))
	cp.done()
}

// ── قناة التجديد الخلفي والأجزاء على مسار cPanel ──────────────────────────────
// على OpenResty يطلب المحرك الصفحة من الـ edge (engine.edge_socket) والـ edge يخزّنها.
// هنا لا edge: المحرك يطلبها من المصدر بنفسه ويخزّنها بنفس عقد /_barq/store. بذلك يعمل
// stale-while-revalidate وwarm_after_purge وESI على cPanel بلا قناة خارجية.
// Handler يحقق api.Fetcher وapi.FragmentFetcher.

// Fetch يجلب صفحة للتجديد الخلفي ويخزّنها بالرمز الصادر لها.
func (h *Handler) Fetch(ctx context.Context, job revalidate.Job, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.origin.String()+job.URI, nil)
	if err != nil {
		return err
	}
	for k, vs := range job.Header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Host = job.Host
	if v := job.Header.Get("Host"); v != "" {
		req.Host = v
	}
	req.Header.Del("Host")
	req.Header.Del("Accept-Encoding") // الخام؛ المحرك يضغط مسبقًا
	// job.Header قادم من طلب زائر سابق محفوظ في المخزن: نمحو أي Barq-* منه قبل التوقيع كي لا
	// تعبر قيمة قديمة أو مزوّرة إلى المصدر على قناة التجديد.
	sanitizeInbound(req.Header)
	h.signOrigin(req)

	resp, err := h.client.Do(req)
	if err != nil {
		h.stats.OriginError.Add(1)
		go h.release(job.Key, token, 0)
		return fmt.Errorf("serve revalidate %s: %w", job.URI, err)
	}
	limit := h.maxBody()
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	resp.Body.Close()
	if rerr != nil || int64(len(body)) > limit || !preStorable(resp.StatusCode, resp.Header) {
		h.release(job.Key, token, resp.StatusCode)
	} else {
		h.store(job.Key, token, resp.StatusCode, resp.Header, body)
	}
	if resp.StatusCode >= 500 {
		// فشل يُدخل المفتاح في backoff بدل قصف مصدر معطل مع كل زيارة لصفحة قديمة
		return fmt.Errorf("serve revalidate %s: origin status %d", job.URI, resp.StatusCode)
	}
	return rerr
}

// FetchFragment يجلب جزءًا ديناميكيًا (/_barq/frag/...) من المصدر. Barq-Internal يميّزه عن
// طلب زائر: هيدرات Barq من الزائر تُمحى عند باب المحرك، فلا يستطيع زائر انتحال هذه القناة.
// وقيمة الهيدر هي السرّ المشترك حين يكون مُعدًّا، فحتى لو بلغ الهيدر Apache من طريق آخر
// (دومين غير مفعَّل مثلًا) لم يترجمه Apache إلى BARQ_INTERNAL.
func (h *Handler) FetchFragment(ctx context.Context, host, src string, limit int64) (*revalidate.Fragment, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.origin.String()+src, nil)
	if err != nil {
		return nil, err
	}
	req.Host = host
	h.signOrigin(req)
	req.Header.Set(HeaderInternal, h.internalValue(req.Host))
	resp, err := h.client.Do(req)
	if err != nil {
		h.stats.OriginError.Add(1)
		return nil, fmt.Errorf("serve fragment %s: %w", src, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("serve fragment %s: read: %w", src, err)
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("serve fragment %s: body exceeds %d bytes", src, limit)
	}
	return &revalidate.Fragment{Status: resp.StatusCode, Header: resp.Header, Body: body}, nil
}
