# Barq — عقد الواجهات

<!-- مُستخرج من SPEC.md — القسم 6 و8. عند التعارض SPEC.md هو المرجع حتى تُحدَّث هذه النسخة -->

## 6. واجهات API

ثلاث واجهات فقط: واجهة داخلية بين الـ edge والمحرك، واجهة purge وإدارة للمصدر واللوحة، وعقد هيدرات بين المصدر والمحرك. توثيق العقد ثابت في `docs/api.md` ويُختبر بـ contract tests.

**6.1 واجهة edge ↔ engine (Unix socket، HTTP/1.1)**

| المسار | الطريقة | الطلب | الرد |
| --- | --- | --- | --- |
| `/_barq/lookup` | POST | JSON: `host, method, path, query, headers (Cookie, Accept-Encoding, User-Agent, Sec-CH-UA-Mobile, Accept-Language)` | `200` + هيدرات الصفحة + الجسم عند HIT/STALE؛ `404` عند MISS مع هيدر `X-Barq-Key` و`X-Barq-Lock-Token` (للقائد فقط) و`X-Barq-Fallback: 1` إن وُجدت نسخة احتياطية؛ `204` عند BYPASS |
| `/_barq/store` | POST | هيدرات الرد الأصلي كاملة + `X-Barq-Key` + `X-Barq-Lock-Token` + الجسم | `201` أو `422` إن كان الرد غير قابل للكاش (Set-Cookie، `Cache-Control: private`، حالة غير 200/301/404)؛ `204` مع `X-Barq-Release: 1` (تحرير بلا تخزين) |
| `/_barq/fallback` | POST | `X-Barq-Key` + `X-Barq-Lock-Token` + `Accept-Encoding` | `200` + النسخة القديمة كـ `STALE-ERROR` إن فشل المصدر وكانت ضمن `stale_if_error`؛ وإلا `404` |
| ~~`/_barq/assemble`~~ | — | — | أُلغي (ADR-006): التجميع داخل `/_barq/lookup` نفسه، والـ edge يستلم الصفحة جاهزة |

الـ edge يمرر `X-Barq-Lock-Token` مع الطلب للمصدر ثم يعيده مع `/_barq/store` كي يحرر المحرك قفل singleflight.

**6.2 واجهة الإدارة والـ purge (HTTP على `127.0.0.1:7070`، أو socket ثانٍ)**

كل الطلبات تحمل `Authorization: Bearer <token>`: توكن الإدارة من ملف الإعدادات، أو توكن موقع مشتق منه لا يصل إلا إلى موقعه
(«التوكنات» في ملحق المرحلة 3، ADR-011).

| المسار | الطريقة | الوصف |
| --- | --- | --- |
| `/purge` | POST | `{"tags":["post:123","home"], "mode":"lazy" \| "hard"}` — الافتراضي lazy |
| `/purge/url` | POST | `{"urls":["https://site/news/123"]}` — مسح بالمسار للتوافق مع إضافات أخرى |
| `/purge/all` | POST | يزيد جيل الوسم `site` |
| `/stats` | GET | hits, misses, stale, bypass, hit\_ratio، حجم التخزين، عدد الصفحات، أطول 20 مسارًا زمنًا |
| `/pages` | GET | `?tag=post:123` أو `?path=/news/*` — قائمة الصفحات المخزنة مع عمرها ووسومها |
| `/rules` | GET/PUT | قراءة وتحديث قواعد الكاش (YAML) مع إعادة تحميل حية |
| `/warm` | POST | `{"urls":[...]}` — تسخين مسبق (يُستخدم بعد purge للصفحات الأهم) |
| `/health` | GET | حالة Redis والقرص والطابور |

**6.3 عقد الهيدرات بين المصدر والمحرك**

| الهيدر | الاتجاه | المعنى |
| --- | --- | --- |
| `X-Barq-Tags` | مصدر → محرك | وسوم الصفحة مفصولة بفواصل (حد 200 وسم) |
| `X-Barq-TTL` | مصدر → محرك | ثوانٍ الطزاجة؛ يتجاوز القاعدة في ملف الإعدادات |
| `X-Barq-Stale` | مصدر → محرك | ثوانٍ السماح بتقديم النسخة القديمة |
| `X-Barq-Bypass: 1` | مصدر → محرك | لا تخزن هذا الرد |
| `X-Barq-Vary` | مصدر → محرك | قائمة أبعاد variant إضافية لهذه الصفحة |
| `X-Barq-Cache` | محرك → زائر | `HIT`, `MISS`, `STALE`, `STALE-ERROR`, `BYPASS` (للتشخيص؛ قابل للإخفاء) |
| `X-Barq-Age` | محرك → زائر | عمر النسخة بالثواني |

تُحذف هيدرات `X-Barq-*` القادمة من المصدر قبل الوصول للزائر.

## 8. ملف الإعدادات وقواعد الكاش

ملف واحد `barq.yaml` يحمل إعدادات المحرك وقواعد المسارات، يُعاد تحميله حيًا بـ `SIGHUP` أو عبر `PUT /rules`، والقواعد تُطابَق بالترتيب وأول مطابقة تفوز. هيدرات المصدر (`X-Barq-TTL`) تتجاوز القاعدة دائمًا.

```markdown
engine:
  socket: /run/barq/engine.sock
  admin_listen: 127.0.0.1:7070
  admin_token: "CHANGE_ME"
  workers: 4                 # عمال التجديد الخلفي
  revalidate_queue_max: 10000
  upstream_timeout_ms: 5000  # التجديد والأجزاء، وطلب زائر له نسخة احتياطية؛ غيره بمهلة Nginx (docs/serve.md)
  lock_wait_ms: 5000
  edge_socket: unix:/run/barq/edge.sock   # قناة التجديد الخلفي (ADR-004)؛ فارغ = لا STALE

store:
  redis: redis://127.0.0.1:6379/0
  body_dir: /var/cache/barq
  max_body_mb: 5
  max_total_gb: 20
  precompress: [gzip, br]

key:
  ignore_query: [utm_source, utm_medium, utm_campaign, utm_term, utm_content, fbclid, gclid, ref]
  vary_by: [accept_encoding]     # إضافات ممكنة: device (يطابق wp_is_mobile حرفيًا: Sec-CH-UA-Mobile ثم User-Agent), lang
  bypass_cookies: [wordpress_logged_in_, wordpress_sec_, wp-postpass_, comment_author_, woocommerce_, wp_woocommerce_session_]

defaults:
  ttl: 3600
  stale: 86400
  stale_if_error: 172800

rules:
  - match: { path: "^/wp-admin" }
    action: bypass
  - match: { path: "^/wp-login.php|^/xmlrpc.php" }
    action: bypass
  - match: { path: "^/wp-json/" }
    action: bypass
  - match: { path: "^/(\\?s=|search/)" }
    action: bypass
  - match: { method: [POST, PUT, DELETE, PATCH] }
    action: bypass
  - match: { path: "^/$" }
    ttl: 60
    stale: 3600
    warm_after_purge: true
  - match: { path: "^/(category|tag|author)/" }
    ttl: 120
    stale: 3600
  - match: { path: "^/feed|sitemap.*\\.xml$" }
    ttl: 300
  - match: { path: "\\.(css|js|png|jpg|jpeg|webp|svg|woff2?)$" }
    action: static           # يُترك لـ Nginx
  - match: { path: ".*" }
    ttl: 21600
    stale: 86400

fragments:
  timeout_ms: 300
  max_per_page: 20

logging:
  level: info
  access_log: /var/log/barq/access.log     # سطر لكل طلب: key, status, cache, age, ms
  json: true
```

**حقول القاعدة**

| الحقل | النوع | الوصف |
| --- | --- | --- |
| `match.path` | regex | يُطابَق على المسار مع الاستعلام |
| `match.host` | regex | لتعدد المواقع على محرك واحد |
| `match.method` | قائمة | طرق HTTP |
| `match.header` | map | مثل `{User-Agent: "Googlebot"}` |
| `action` | `cache` \| `bypass` \| `static` | الافتراضي cache |
| `ttl`, `stale`, `stale_if_error` | ثوانٍ | تتجاوز `defaults` |
| `vary_by` | قائمة | أبعاد إضافية لهذه القاعدة |
| `warm_after_purge` | bool | إعادة توليد فوري بعد الإبطال بدل انتظار أول زائر |

إضافة WordPress تكتب هذا الملف من لوحتها في الإصدار الأول، وتُعرض القواعد المتقدمة كنص YAML خام لمن يريد تحريرها يدويًا.


## ملحق: تفاصيل العقد كما نُفِّذت (المرحلة 1)

هذه تفاصيل لم تحددها الوثيقة الأصلية وحُسمت في التنفيذ؛ اختبارات `engine/internal/api` تثبتها.

### `POST /_barq/lookup`
- الجسم JSON: `{"host","method","path","query","headers":{...}}`. `query` خام بلا `?`. `headers` خريطة اسم → قيمة
  (يكفي: `Cookie`, `Accept-Encoding`, `User-Agent`, `Sec-CH-UA-Mobile`, `Accept-Language`, `If-None-Match`, `Range`, `Host`, `X-Forwarded-Proto`).
  `Host` الخام لا يدخل المفتاح؛ يُحفظ مع الصفحة ليعيده التجديد الخلفي (المرحلة 6). `X-Forwarded-Proto` يُحفظ كذلك،
  ويدخل المفتاح حين تكون قيمته `http` وحدها (ADR-011): المصدر يولّد لزيارة http روابط `http://`، فلها نسختها. `https`
  والهيدر الغائب مفتاح واحد. `/purge/url` يُسقط النسختين معًا.
- الهيدر المكرر يُدمج كله لا السطر الأول فقط: `Cookie` بـ `"; "` والباقي بـ `", "`. والمحرك يقسم `Cookie` على `;`
  و`,` معًا عند فحص `bypass_cookies`، فسطر ثانٍ (أو دمج وسيط بفاصلة) لا يخفي كوكي الدخول. الـ edge لا يستشير المحرك
  أصلًا إن تجاوز الطلب 100 هيدر (جدول مبتور).
- `host` يرسله الـ edge من `server_name` لا من هيدر Host الخام (§12).
- **HIT**: `200` دائمًا، والحالة الأصلية للصفحة في `X-Barq-Status` (200 / 301 / 404، أو 304 عند تطابق
  `If-None-Match` مع ETag المخزن — بلا جسم). مع `X-Barq-Cache: HIT` و`X-Barq-Age` وهيدرات الصفحة المخزنة.
  طلب `HEAD` يخدم من نسخة GET بلا جسم.
- **MISS**: `404` مع `X-Barq-Cache: MISS` و`X-Barq-Key` و`X-Barq-Reason` (`absent` | `expired` | `invalidated`
  | `body_missing` | `uncacheable` | `lock_timeout` — الثلاثة الأخيرة في المرحلتين 4 و5)، و`X-Barq-Lock-Token` لطلبات GET فقط
  (رد HEAD لا يصلح نسخة لـ GET فلا رمز له). تفاصيل القائد والمنتظرين في قسم المرحلة 5.
- **BYPASS**: `204` مع `X-Barq-Cache: BYPASS` و`X-Barq-Reason`:
  `method` | `range` | `cookie` | `bypass` (قاعدة) | `static` (قاعدة؛ الواجهة تخدم الملف) | `store_error` (fail-open).
- `400` لجسم غير صالح أو مسار غير مطلق.

### `POST /_barq/store`
- الجسم = جسم رد المصدر كما هو. هيدرات رد المصدر تُرسل كهيدرات لهذا الطلب، ومعها:
  `X-Barq-Key`، `X-Barq-Lock-Token`، و**`X-Barq-Status`** (حالة رد المصدر — إلزامي).
- المحرك يتجاهل هيدرات طلب الـ edge نفسه (`Host`, `User-Agent`, `Accept*`, `Content-Length`...) والهيدرات
  الخاصة بالاتصال، ولا يخزن `Set-Cookie`/`Cookie`/`Authorization` ولا أي `X-Barq-*`.
- `201` عند التخزين. `422` مع `X-Barq-Reason` إن كان الرد غير قابل للكاش: حالة خارج 200/301/404،
  `Set-Cookie`، `Cache-Control: private|no-store`، `Vary` بهيدر لا يميّزه المفتاح (أدناه)، `X-Barq-Bypass: 1`، جسم أكبر من `max_body_mb`،
  أو تحويل `Location` إلى نفس المسار والاستعلام (المرحلة 6: توحيد مضيف أو منفذ يتبع `Host` الطلب لا المفتاح،
  وتخزينه يعطي كل الزوار حلقة تحويل).
- **`409`** إن كان الرمز مجهولًا أو منتهيًا (30 ثانية) أو صادرًا لمفتاح آخر، أو استُخدم من قبل —
  لا تخزين بلا MISS صادر من المحرك (يمنع تسميم الكاش). `400` بلا `X-Barq-Status`. `503` إن تعطل المخزن.
- **`Vary`** (ADR-011): رد يتغيّر بهيدر لا يدخل المفتاح لا يُخزَّن، وإلا أخذ كل الزوار نسخة أول زائر.
  - لا يمنع التخزين: `Accept-Encoding`، `Host`، `X-Forwarded-Proto`، `X-Forwarded-Host`، وهيدرات برق (`Barq-*` و`X-Barq-*`)؛
    و`User-Agent`/`Sec-CH-UA-Mobile` إن كان `device` في `vary_by`، و`Accept-Language` إن كان `lang` فيه.
  - غيرها → `422` باسم الهيدر في `X-Barq-Reason`، وتحذير في السجل مرة كل ساعة لكل موقع وهيدر.
  - `key.ignore_vary: [اسم]` (حي) استثناء لهيدر يعلم المدير أن الصفحة لا تتغيّر به. `Cookie` و`*` مرفوضان فيه.
- إن لم يرسل المصدر `ETag` يولّد المحرك واحدًا من hash الجسم.
- `X-Barq-TTL` و`X-Barq-Stale` الموجبة تتجاوز القاعدة؛ القيم غير الصالحة تُتجاهل.

### واجهة الإدارة (المرحلة 3)
- تعمل فقط إن كان `engine.admin_token` (أو `BARQ_ADMIN_TOKEN`) ≥ 32 حرفًا وليس `CHANGE_ME`؛ وإلا لا يُفتح المنفذ أصلًا.
- `Authorization: Bearer <token>` مقارن بزمن ثابت؛ `401` عند الخطأ؛ `429` فوق 50 طلبًا/ثانية لكل توكن.
- **التوكنات** (ADR-011، اختبارات `engine/internal/api/auth_test.go`):
  - **توكن الإدارة** `engine.admin_token`: كل المسارات وكل المواقع. يبقى على السيرفر ولا يوضع في تطبيق موقع.
  - **توكن موقع** `site.<hex>.<domain>`، و`<hex>` = `HMAC-SHA256(admin_token, "barq-site-token:v1:" + domain)`. الدومين بأحرف
    صغيرة وبلا `www.`، والتوكن يصل إلى `<domain>` و`www.<domain>` وحدهما؛ أي نطاق فرعي آخر موقع مستقل.
    يُستخرج بـ `barq-engine -config /etc/barq/barq.yaml -site-token <domain>`. تدوير توكن الإدارة يُبطل كل توكنات المواقع.

  | المسار | بتوكن موقع |
  | --- | --- |
  | `/purge`، `/purge/all` | بلا `host` = الموقع وحده (لا كل المواقع)؛ `host` لغيره → `403` |
  | `/purge/url` | رابط واحد خارج الموقع → `403` للطلب كله، ولا يُمسح شيء |
  | `/warm` | رابط خارج الموقع يعود في `skipped` |
  | `/pages` | صفحات الموقع وحدها؛ `host` لغيره → `403`. مع `path` قد تكون الصفحة أقل من الحد أو فارغة ومعها `next` |
  | `/stats` | أرقام الموقع وحده منذ التشغيل مع الحقل `site`؛ `store_bytes` = `null`؛ `?history=` → `403` |
  | `/rules`، `/metrics` | `403` |
- `POST /purge` `{"tags":[...], "mode":"lazy"|"hard"}` — 1..1000 وسم؛ الوسوم الأطول من 64 حرفًا تُسقط. أكثر من 1000
  → `400`. حد 200 وسم للصفحة (`X-Barq-Tags`) لا ينطبق هنا: كل الوسوم المرسلة تُبطَل.
- `POST /purge/url` `{"urls":["https://host/path?q"]}` — المضيف يجب أن يطابق `server_name` في الـ edge؛
  بارامترات `ignore_query` تُتجاهل؛ يبطل كل variants الرابط.
- `POST /purge/all` — يبطل الوسم الضمني `site`.
- الرد: `{"purged_tags":n,"mode":"lazy","deleted":n,"took_us":n}`. `/purge/all` و`mode=hard` تُسجَّل كـ `audit: wide purge`.
- وسوم ضمنية لكل صفحة: `site` و`url:<بصمة>` (ADR-002).

### التخزين والترميزات (المرحلة 4)
- المحرك يخزن مع كل صفحة الخام وgzip وbr (ADR-003) ويختار عند HIT حسب `Accept-Encoding` المرسل في lookup:
  يضبط `Content-Encoding` و`Vary: Accept-Encoding` و`Content-Length` للترميز المختار، وETag ضعيفًا (`W/`) للمضغوط.
- `X-Barq-Reason: body_missing` عند MISS: metadata موجودة بلا جسم على القرص (يُحذف الأثر ويُعاد التوليد).
- `/health` قد يحمل `store_warning` (نص) إن كانت سياسة Redis تطرد المفاتيح من نفسها (`allkeys-*` مع `maxmemory`): الطرد
  يمس عدادات الإبطال فتعود صفحات مُسحت. الحل Redis مستقل بـ `noeviction` (ADR-011). `status` لا يتأثر.
- `/health` (على الـ socket وواجهة الإدارة): `{"status":"ok"|"degraded","store":"ok"|"down",...}` — 200 دائمًا
  ما دام المحرك حيًا؛ تعطل Redis يعني BYPASS لكل الطلبات لا توقف الموقع.

### stale وsingleflight وstale-if-error (المرحلة 5، ADR-004)
اختبارات `engine/internal/api/stale_test.go` تثبت هذا القسم، و`tests/integration/stale.sh` و`tests/load/herd.sh` تثبته عبر nginx.

**`/_barq/lookup`**
- **STALE**: `200` كـ HIT لكن مع `X-Barq-Cache: STALE`، ويشترط أربعة أمور: الصفحة منتهية أو مُبطَلة، وعمرها أقل من `ttl + stale`،
  والتجديد مفعّل (`engine.edge_socket` غير فارغ)، ومع الصفحة رابطها (الصفحات المخزنة قبل المرحلة 5 بلا رابط → MISS).
  يُجدول تجديد خلفي واحد للمفتاح، ولا يُجدول إن كان طلب للمصدر جاريًا عليه، أو كان في backoff (10s بعد تجديد فاشل).
- **MISS مع singleflight**: أول GET يصبح القائد ويأخذ `X-Barq-Lock-Token` (صالح 30s ولمرة واحدة). الطلبات التالية على المفتاح
  نفسه تنتظر حتى `engine.lock_wait_ms`:
  - إن خُزّنت نتيجة القائد: `200` بـ `X-Barq-Cache: HIT` من النسخة الجديدة.
  - إن حرّر القائد الرمز بلا تخزين (`X-Barq-Release` أو `422` أو `/_barq/fallback`): `404` بلا رمز و`X-Barq-Reason: uncacheable`.
  - إن انتهت المهلة: `404` بلا رمز و`X-Barq-Reason: lock_timeout`.

  الطلب بلا رمز يذهب إلى المصدر ولا يُخزَّن رده.
- `HEAD` لا يقود ولا ينتظر.
- **`X-Barq-Fallback: 1`** مع MISS إن كانت للمفتاح نسخة عمرها أقل من `ttl + stale_if_error`، حتى لو أُبطلت بـ lazy
  (`purge` بـ `mode=hard` يحذف النسخة فلا يبقى ما يُقدَّم). لا يُرسل مع `body_missing`. عند وجوده يرسل الـ edge الطلب إلى موقع
  `@barq_origin_fallback`، وفيه يتحوّل رد 5xx أو انتهاء `fastcgi_read_timeout` (`upstream_timeout_ms`) إلى `/_barq/fallback`.

**`/_barq/store`**
- `X-Barq-Release: 1` مع `X-Barq-Key` و`X-Barq-Lock-Token` → `204`: يحرر المنتظرين بلا تخزين. الـ edge يرسله إن كانت حالة الرد خارج
  200/301/404، أو فيه `Set-Cookie`، أو جسمه أكبر من `max_body_mb`. رفض `422` يحرر المنتظرين أيضًا.
- الرفض يحذف النسخة القديمة: إن رد المصدر على مفتاح له نسخة مخزَّنة بحالة دون 500 لكنه غير قابل للكاش (`422`، أو
  `X-Barq-Release` بـ `X-Barq-Status` دون 500) تُحذف تلك النسخة، فلا تبقى تُخدم STALE حتى نهاية نافذة `stale`.
  الحالة 0 أو 5xx خطأ مصدر مؤقت: النسخة تبقى (stale-if-error).
- انقطاع قبل اكتمال الجسم (الزائر أو المصدر): الـ edge يرسل `X-Barq-Release` بالحالة 0 من مرحلة `log` (`serve` بعد
  `ErrAbortHandler`) فلا يبقى القفل حتى انتهاء الرمز، ولا يُخزَّن الجسم الناقص، والزائر يرى اتصالًا مقطوعًا لا ردًا مكتملًا.
- قناتا التجديد الخلفي والأجزاء لا تتبعان التحويلات: رد 3xx يعود كما هو ويُخزَّن أو يُرفض بقواعده. متابعته كانت تنسخ
  `Barq-Proof`/`Barq-Internal` إلى أي دومين في `Location` وتخزّن محتواه تحت مفتاح الصفحة.

**`POST /_barq/fallback`**
- الهيدرات: `X-Barq-Key`، و`X-Barq-Lock-Token` (اختياري؛ إن كان رمز القائد الحي حُرّر)، و`Accept-Encoding` لاختيار الترميز.
- `200` بنفس شكل HIT مع `X-Barq-Cache: STALE-ERROR` و`X-Barq-Status` بحالة الصفحة الأصلية، إن كان عمر النسخة أقل من `ttl + stale_if_error`.
- `404` إن لم توجد نسخة، أو تجاوزت `stale_if_error`، أو غاب جسمها عن القرص. الـ edge حينها يعيد خطأ المصدر كما هو
  (مع `X-Barq-Cache: MISS`).
- لا يكتب شيئًا في الكاش، فلا يحتاج رمزًا صالحًا كي يقرأ.

**قناة التجديد الخلفي (محرك ← edge)**
- `GET <uri>` على `engine.edge_socket` مع هيدرات الـ variant المحفوظة مع الصفحة (`User-Agent` و`Sec-CH-UA-Mobile` و`Accept-Language`
  و`X-Forwarded-Proto`؛ بلا كوكيز أبدًا)، و`X-Barq-Revalidate-Key` و`X-Barq-Revalidate-Token`. `Host` هو Host الزائر الأصلي المحفوظ
  (المرحلة 6)، وإلا `host` الصفحة (server_name) للصفحات الأقدم.
- الـ edge يقبل هذين الهيدرين على الـ socket الداخلي فقط (`$barq_internal = 1`)، ويعامل الطلب كـ MISS برمز المحرك،
  فيُخزَّن الرد بـ `/_barq/store` كالمعتاد.
- مهلة الطلب `upstream_timeout_ms`. الفشل هو تعذر الاتصال أو رد ≥ 500، وحينها يُمنع المفتاح 10s.
  عدد العمال `engine.workers`، والطابور بلا تكرار، وأقصى طوله `revalidate_queue_max`، ويُسقط الأقدم عند الامتلاء.

### التسخين بعد الإبطال و`/stats` (المرحلة 6)
اختبارات `engine/internal/api/warm_test.go` تثبت هذا القسم.

**`warm_after_purge`**
- الصفحة المخزنة بقاعدة `warm_after_purge: true` تحمل وسمًا ضمنيًا محجوزًا اسمه `barq:warm`.
- بعد كل purge بـ lazy (`/purge` و`/purge/url` و`/purge/all`) يفحص المحرك **في الخلفية، بعد الرد**، صفحات `barq:warm` فقط
  (بحد 1,000). ما يحمل منها وسمًا مُبطَلًا يدخل طابور التجديد فورًا، و`/purge/all` يشمل كلها. زمن الإبطال نفسه لا يتغير.
- الغرض: لا يرى أول زائر بعد النشر نسخة قديمة (STALE) من الرئيسية.
- يحتاج قناة التجديد (`engine.edge_socket`). `mode=hard` يحذف الصفحات ولا يسخّنها.
- الوسوم التي تبدأ بـ `barq:` محجوزة للمحرك: تُسقط من `X-Barq-Tags` ومن طلبات `/purge`.

**`GET /stats`** (Bearer، ويخضع لحد المعدل نفسه)
```json
{"hits":2,"stale":0,"stale_error":1,"misses":2,"bypass":2,"hit_ratio":0.6,
 "revalidate_queued":0,"since":"2026-09-25T12:00:00Z","uptime_s":3600}
```
- عدّادات قرارات `/_barq/lookup` و`/_barq/fallback` منذ تشغيل المحرك، في الذاكرة، وتُصفَّر عند إعادة التشغيل.
- `hit_ratio` = (hits + stale + stale_error) ÷ (السابق + misses). الـ BYPASS خارج النسبة.
- المنتظر خلف القائد الذي يُخدم من النسخة الجديدة يُعد hit. طلبات التجديد الخلفي لا تمر بـ lookup فلا تُعد.
- بقية حقول SPEC §6.2 (حجم التخزين، عدد الصفحات، أبطأ المسارات) والتاريخ: قسم المرحلة 8 أدناه.

### الأجزاء الديناميكية (المرحلة 7، ADR-006)
اختبارات `engine/internal/esi` و`engine/internal/api/fragments_test.go` و`tests/contract/esi/` تثبت هذا القسم.

**العلامة (مصدر ← محرك)**: تعليقا HTML يحيطان بمحتوى الجزء كما ولّده المصدر مع الصفحة:
```html
<!--barq:include src="/_barq/frag/views_counter?post_id=123" ttl="60"-->1,204<!--/barq:include-->
```
- `src` يبدأ بـ `/_barq/frag/` ثم اسم `[A-Za-z0-9_-]{1,64}` واستعلام اختياري بلا مسافات أو `"'<>\` (حد 1,100 حرف).
  `ttl` بالثواني (الافتراضي 60). العلامة المعطوبة أو المتداخلة تُترك نصًا ولا تُجمَّع.
- حد `fragments.max_per_page` جزءًا للصفحة؛ ما بعده يبقى بمحتواه المولَّد.

**`/_barq/store`**: جسم يحمل علامات صالحة يُخزَّن قالبًا: مواضع الأجزاء مع الصفحة، والخام فقط بلا ضغط مسبق، وبلا
`ETag` (يُحذف ETag المصدر).

**`/_barq/lookup` و`/_barq/fallback` لصفحة بأجزاء**: الرد نفسه (HIT/STALE/STALE-ERROR) بعد استبدال محتوى كل جزء
بنسخته الحالية. بلا `ETag` ولا 304 ولا `Content-Encoding` (nginx يضغط gzip عند الإرسال). `HEAD` بلا `Content-Length`.
- الجزء الطازج يُستخدم؛ المنتهي ضمن `stale` يُستخدم ويُجدَّد في الخلفية؛ الغائب أو الأقدم يُجلب — وينتظره التجميع
  حتى `fragments.timeout_ms` للصفحة كلها، وإلا يبقى محتواه المولَّد (والجلب يكمل ويُخزَّن للزائر التالي).
- جلب واحد جارٍ لكل جزء مهما تعددت الصفحات؛ الجزء الذي فشل جلبه يُمتنع عنه 10s.
- STALE-ERROR: بلا أي جلب (المصدر معطل) — ما في المخزن ضمن `stale_if_error` أو المولَّد.

**قناة الأجزاء (محرك ← edge)**: `GET <src>` على `engine.edge_socket` بـ `Host` الذي وُلّدت به الصفحة. الـ edge يمرر
`/_barq/frag/` على الـ socket الداخلي فقط إلى PHP مع `BARQ_INTERNAL=1` (من الإنترنت 404؛ وعلى cPanel
الشرط سرّ مشترك بدل الـ socket — أدناه). الرد:
- `200` فقط يُقبل؛ `X-Barq-Tags` وسوم الجزء (+ `site` ضمنيًا)، و`X-Barq-TTL` يتجاوز `ttl` العلامة.
- رد غير قابل للكاش (`Set-Cookie`، `Cache-Control: private|no-store`، `Vary: Cookie`...) لا يُدمج في الصفحة أبدًا.
- مفتاح الجزء من `frag:<host>` والرابط كما هو (معاملاته هويته، بلا `ignore_query`). الإبطال بالوسوم كالصفحات.

**`GET /stats`**: حقلان جديدان `fragments_fetched` و`fragments_failed`.

**واجهات المصدر العامة للأجزاء** (أجزاء تُملأ في المتصفح مثلًا) شأن المصدر نفسه، وتكون خارج `/_barq/` الذي يبقى
داخليًا كله (SPEC §12).

### ربط Nasaq Cache (ADR-007)
اختبارات `engine/internal/api` (`TestPurgeScopedByHost`، `TestPurgeAllBodies`، `TestWarmAfterScopedPurge`) و`engine/internal/tags`
و`tests/integration/edge.sh` تثبت هذا القسم.

**`BARQ_EDGE` (edge → مصدر)**: **متغيّر بيئة** على كل طلب يمرره الـ edge لـ PHP (العادي والـ fallback وقناة
التجديد والأجزاء). القيمة إصدار هذا العقد: تزيد عند تغيير غير متوافق. **ليست هيدر HTTP، فلا يزوّرها زائر**
(`$_SERVER['BARQ_EDGE']` في PHP). الإضافة تكتشف بها Barq بلا إعداد يدوي.

من يصنعها يختلف بالمسار، والعقد لا يتغيّر:
- **OpenResty**: `fastcgi_param BARQ_EDGE 1` (وكذلك `BARQ_INTERNAL 1` لقناة الأجزاء).
- **cPanel** (ADR-010، المصدر Apache عبر HTTP): المحرك يرسل `Barq-Proof: <secret>` — و`Barq-Internal: <secret>`
  على طلب الجزء — و**Apache** يترجمهما بـ `SetEnvIf` في ملف الدومين إلى `BARQ_EDGE=1` و`BARQ_INTERNAL=1`.
  السرّ `engine.serve_origin_secret`. التفصيل في `docs/serve.md` §«إشارتا الـ edge».

**قراءتهما في PHP**: بادئات `REDIRECT_` التي يضيفها Apache عند كل إعادة توجيه داخلية (قاعدة ووردبريس في
`.htaccess`) تُقشَّر، ثم **يُشترط الاسم حرفيًا**. `HTTP_BARQ_*` لا يُقبل أبدًا: هيدر من الزائر. الدالتان
الجاهزتان `Barq\Barq::edge()` و`Barq\Barq::fragmentRequest()` في `php-sdk/src/Barq.php`.

**نطاق الوسوم بالمضيف**: المحرك يسجّل كل وسم من `X-Barq-Tags` ومعه `site` مرتين: عامًا، ومقيَّدًا بمضيف الصفحة
(`server_name` في الـ edge). الصيغة المقيَّدة داخلية (`barq:@<host>/<tag>`، بادئة `barq:` المحجوزة) لا يرسلها المصدر.
- `POST /purge` `{"tags":[...], "mode":..., "host":"news.example"}` و`POST /purge/all` `{"host":"news.example"}`:
  مع `host` يُبطل وسوم هذا الموقع وحده، وبدونه كل المواقع (السلوك السابق). `host` يُطبَّع (أحرف صغيرة، بلا نقطة ختامية)
  ويجب أن يطابق `server_name`؛ غير الصالح (`/` أو مسافة أو منفذ) → `400`.
- `warm_after_purge` يتبع النطاق: purge مقيَّد يسخّن صفحات ذلك الموقع فقط.
- صفحات خُزّنت قبل هذا الإصدار بلا نسخ مقيَّدة: purge بـ `host` لا يصلها، وتسقط بانتهاء مدتها أو بـ purge بلا `host`.

**`POST /purge/all`**: الجسم اختياري: فارغ أو `{}` أو `{"host":…}`. JSON تالف → `400`.

### الإدارة والمراقبة (المرحلة 8، ADR-008)
اختبارات `engine/internal/api` (`stats_test.go`، `pages_test.go`، `rulesfile_test.go`، `metrics_test.go`) و`engine/internal/store`
(`TestContractUsageAndScan`، `TestContractStatsBuckets`) و`tests/integration/admin.sh` تثبت هذا القسم. كل المسارات بـ Bearer وتخضع
لحد المعدل نفسه (50/ثانية).

**`GET /stats[?history=1h|6h|24h]`**: حقول المرحلة 6 كما هي، وجديد:
```json
{"pages":1532,"store_bytes":48213344,"store_max_bytes":21474836480,
 "slowest":[{"host":"news.example","path":"/archive/","count":12,"avg_ms":840.5,"max_ms":1210}],
 "history_step_s":300,
 "history":[{"t":"2026-09-25T12:00:00Z","hits":950,"stale":20,"stale_error":0,"misses":30,"bypass":80,"hit_ratio":0.97}]}
```
- `pages` و`store_bytes` من المخزن (`null` إن تعطل). `store_max_bytes` = `store.max_total_gb`.
- `slowest`: حتى 20 مسارًا بمتوسط زمن المصدر (من إصدار رمز الـ MISS إلى وصول `/_barq/store`، ويشمل التجديد الخلفي والأجزاء)،
  على نافذة آخر ساعة إلى ساعتين. المسار بلا استعلام. حتى 5,000 مسار متتبَّع لكل نافذة.
- `history` (مع `?history=` فقط): خانات 5 دقائق، الأقدم أولًا والحالية آخرها (`1h` = 12 نقطة، `24h` = 288). تُحفظ في المخزن
  (`barq:stats:<unix>`، بقاء 25 ساعة) كل دقيقة، فتبقى بعد إعادة التشغيل، ومحركات تشترك في Redis واحد تجمع في الخانة نفسها.
  `hit_ratio` لكل خانة `null` إن لم يكن فيها طلب قابل للكاش. مدى آخر → `400`.

**`GET /pages?tag=<وسم>[&host=]`** أو **`?path=<نمط>[&host=][&cursor=]`**: أحدهما بالضبط، وإلا `400`.
```json
{"total":2,"pages":[{"key":"…","host":"news.example","uri":"/news/1?a=1","status":200,"age_s":42,"ttl_s":3600,
  "state":"fresh","invalidated":false,"tags":["post:1","home","site"],"bytes":20480,"fragments":0}]}
```
- `tag`: من فهرس الوسم (`total` عدد الصفحات الحاملة)؛ مع `host` النسخة المقيَّدة (ADR-007). حتى 100 صفحة.
- `path`: `*` تطابق أي تسلسل (تعبر `/`)، والمطابقة على المسار كله بلا استعلام: `/news/*` تطابق `/news/a/b`. مسح حتى 5,000 مفتاح
  لكل طلب؛ `next` مؤشر المتابعة (`"0"` = انتهى)، و`scanned` ما مُسح. قد تتكرر صفحة بين طلبين (كـ SCAN في Redis).
- `state`: `fresh`، أو `stale` (منتهية أو مُبطَلة ضمن نافذة stale)، أو `expired` (خارجها، باقية لـ stale-if-error).
  `tags` بلا الوسوم الداخلية (`barq:`) ولا وسم الرابط.

**`POST /warm {"urls":["https://news.example/", …]}`**: 1–1000 رابط مطلق → `202`
`{"queued":n,"skipped":[{"url":…,"reason":…}]}`. كل رابط قابل للكاش بالقواعد يدخل طابور التجديد (النسخة الافتراضية بلا
هيدرات variant)، ويُطلب بـ `Host` كما في الرابط. يحتاج `engine.edge_socket`، وإلا `503`. `202` عند الإدراج لا عند التخزين.

**`GET /rules`** → `application/yaml`: ملف `barq.yaml` كما هو على القرص، وكل سرّ مستبدل بـ `***`: `admin_token`
و`serve_origin_secret` وكلمة مرور `store.redis`، ولو وردت قيمتها في تعليق.

**`PUT /rules[?dry_run=1]`**: جسم YAML كامل للملف (حتى 1 MiB).
- `***` مكان أي سرّ منها يبقي قيمته الحالية. الحقول المجهولة مرفوضة (خطأ إملائي لا يُسقط بصمت).
- `422` YAML أو قاعدة غير صالحة. `409` `{"error":…,"fields":["engine.workers",…]}` إن تغيّر حقل لا يسري إلا بإعادة تشغيل:
  `engine.*` (ومنه `admin_token`)، `store.backend|redis|body_dir|max_total_gb|sweep_interval_s|orphan_sweep_interval_s`، `logging`.
  يسري حيًا: `key`، `defaults`، `rules`، `fragments`، `store.max_body_mb`، `store.precompress`.
- `200` `{"valid":true,"rules":n,"applied":true}`: الملف كُتب ذريًا (بصلاحياته) ثم طُبّق؛ الطلبات الجارية تكمل بالقديم. مع
  `dry_run=1` → `"applied":false` ولا شيء يُكتب. تعذّر الكتابة → `500` ولا يُطبَّق شيء. يُسجَّل `audit: rules replaced`.
- `SIGHUP` يعيد قراءة الملف: الحي يسري، وحقول إعادة التشغيل تُسجَّل ولا تُطبَّق، والملف التالف يُرفض والقواعد الجارية تبقى.

**`GET /metrics`** (`text/plain; version=0.0.4`):

| المقياس | النوع | التسميات |
|---|---|---|
| `barq_requests_total` | counter | `cache`: hit، stale، stale_error، miss، bypass |
| `barq_upstream_duration_seconds` | histogram | حدود 0.05، 0.1، 0.25، 0.5، 1، 2، 5، 10 |
| `barq_revalidate_queue_len` | gauge | |
| `barq_purge_total` | counter | `kind` (ما قبل أول `:` من الوسم الأصلي؛ وبلا `:` الاسم إن كان home أو feed أو site أو date أو search أو sitemap، وإلا `other`)، `mode` |
| `barq_fragments_total` | counter | `result`: fetched، failed |
| `barq_store_pages`، `barq_store_bytes` | gauge | (يغيبان إن تعطل المخزن) |
| `barq_store_max_bytes`، `barq_redis_up`، `barq_uptime_seconds` | gauge | |
| `barq_build_info` | gauge | `version` (دائمًا 1) |

التنبيهات: `deploy/prometheus/barq-alerts.yml` (نسبة الإصابة، p99 المصدر، الطابور، التخزين، Redis، قفزة الإبطال).

**سجل الوصول** (`logging.access_log`): سطر JSON لكل `/_barq/lookup` و`/_barq/fallback`:
`{"time":…,"msg":"access","host","method","path","key","status","cache","reason","age","ms"}`. تعذّر فتح الملف يعطّله بتحذير
ولا يوقف المحرك. `logging.level` (debug|info|warn|error) و`logging.json` يسريان عند التشغيل.

### حمايات SPEC §12 (المرحلة 9، ADR-009)
اختبارات `engine/internal/api/protect_test.go` و`engine/internal/rules` و`engine/internal/lookup` و`tests/integration/admin.sh` تثبت
هذا القسم.

**`allow_query` في القاعدة** (حي): قائمة بيضاء لمعاملات الاستعلام التي تدخل مفتاح الكاش ووسم الرابط.
```yaml
- match: { path: "^/search" }
  allow_query: [q, page]     # ?q=a&junk=1 و?junk=2&q=a مفتاح واحد؛ [] = بلا معاملات
```
- المطابقة باسم المعامل بعد فك ترميزه، و`ignore_query` يُطبَّق بعدها. غياب الحقل = كل المعاملات كما كان.
- المصدر يستلم الاستعلام كاملًا دائمًا؛ القائمة تخص المفتاح وحده. `/purge/url` و`/warm` يطبّقانها على رابطهما.
- اسم فارغ أو فيه `& = ? #` أو مسافة → الإعداد مرفوض.

**`key.max_new_per_minute`** (افتراضي 100,000، و0 = بلا حد، حي): مفاتيح جديدة لكل مضيف في الدقيقة (الدقيقة بتقويم الساعة).
- يُعدّ الطلب الذي يبدأ توليد صفحة غير مخزنة (قائد singleflight لمفتاح غائب)، لا المنتظرون خلفه ولا تجديد المنتهية.
- فوق الحد: `/_barq/lookup` يرد `204` BYPASS بـ `X-Barq-Reason: key_guard` وبلا `X-Barq-Key`، حتى الدقيقة التالية. الصفحات
  المخزنة تُقدَّم كالمعتاد، والمضيفات الأخرى لا تتأثر.
- يُسجَّل `key guard: too many new keys…` مرة لكل مضيف في الدقيقة، ويزيد `barq_key_guard_total` في `/metrics`.

**تحذير تضخم الوسم**: بعد كل تخزين، في الخلفية، يُفحص عدد صفحات كل وسم من وسوم المصدر (`site` ووسم الرابط والوسوم الداخلية
مستثناة). فوق 100,000 صفحة: تحذير `tag indexes too many pages…` مرة في الساعة للوسم، و`barq_tag_oversize_total`.

**حد الوسوم لكل صفحة واصطلاح `overflow`**: المحرك يحفظ أول 200 وسم صالح من `X-Barq-Tags` ويُسقط الزائد.
- قصّ غير معالَج (المصدر أرسل أكثر من 200): تعديل عنصر سقط وسمه لا يجدّد الصفحة حتى ينتهي عمرها. يزيد
  `barq_tags_truncated_total`، ويُسجَّل `source sent more tags than the limit…` بعدد المُسقط مرة في الساعة للمضيف.
- اصطلاح `overflow` (Nasaq Cache): صفحة تتجاوز الحد عند المصدر تُرسَل بـ 199 وسمًا ثم `overflow` (أو `<بادئة>:overflow`)،
  وكل `/purge` لـ `post:*` يحمل `overflow` معه. هذا قصّ معالَج: يزيد `barq_tags_overflow_pages_total` بلا تحذير. أي مصدر
  آخر يستطيع اتباع الاصطلاح نفسه. لا ترويسة إضافية: المحرك يعرف عدد المُسقط بنفسه.
