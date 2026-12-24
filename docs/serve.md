# مسار `serve` — المحرك يواجه الزائر بنفسه

> يُنفِّذ **ADR-010** («المرحلة ب» من `docs/edge-requirements.md` §14) لمسار cPanel/رعد.
> الكود: `engine/internal/serve` (`serve.go`، `origin.go`، `writers.go`، `metrics.go`).
> **عقد `docs/api.md` لم يتغيّر حرفًا** بإضافة `serve`: `serve` مستهلك جديد للعقد نفسه، لا عقد جديد.

## الشكل

```
الزائر → Nginx (nginx.org stable، بلا أي وحدة)
           └─ الدومين المفعَّل → 127.0.0.1:7080  (مستمع serve في المحرك)
                                    ├─ HIT   → من المخزن مباشرةً
                                    └─ MISS  → Apache (127.0.0.1:8080) ثم تخزين بعد إتمام الرد
           └─ الدومين غير المفعَّل → Apache كما كان (بايت-ببايت)
```

Nginx يبقى كما هو: لا `load_module`، ولا Lua، ولا njs، ولا OpenResty. TLS يبقى في Nginx بالكامل؛
المحرك لا يرى شهادة ولا مفتاحًا.

## الإعداد (`engine:` في `barq.yaml`)

| المفتاح | الافتراضي | الأثر |
| --- | --- | --- |
| `serve_listen` | `""` | عنوان مستمع الزائر. **فارغ = لا يُفتح إطلاقًا** — فتثبيت OpenResty القائم لا يتغيّر بشيء. الموصى به ملف socket: `unix:/run/barq-front/serve.sock` (ADR-011). `127.0.0.1:7080` يعمل، ويسجّل تحذيرًا: أي مستخدم على السيرفر يفتح المنفذ ويكتب في كاش أي موقع. |
| `serve_socket_mode` | `0660` | صلاحيات ملف الـ socket. قيمة تفتحه لغير المالك والمجموعة مرفوضة. المجموعة من المجلد: `2750 barq:nginx` (setgid) يجعل الملف لمجموعة `nginx`. |
| `serve_origin` | `http://127.0.0.1:8080` | المصدر الذي يُمرَّر إليه كل ما لا يُخدم من الكاش. |
| `serve_hosts` | `[]` | الدومينات المفعَّلة. فارغة = كل ما يصل المستمع (Nginx وحده يوجّه). غير الفارغة حزام ثانٍ: دومين خارجها يُمرَّر للمصدر بلا أي لمس للكاش وبلا إثبات. فتلزم كل الأسماء، ومنها `www`. |
| `serve_disabled_file` | `/etc/barq/disabled` | مفتاح الطوارئ: وجود الملف ⇒ تمرير كامل بلا كاش، يُفحص مرة كل ثانية لكل عملية فيسري بلا إعادة تشغيل ولا reload. |
| `serve_origin_secret` | `""` | السرّ المشترك مع Apache الذي به وحده يترجم Apache إشارتَي الـ edge إلى متغيّرَي بيئة (§«إشارتا الـ edge» أدناه). **فارغ = معطّل تمامًا**: لا هيدر جديد نحو المصدر، فلا يتغيّر بايت في أي تثبيت قائم. 32–128 محرفًا من `[A-Za-z0-9_-]` (يُكتب حرفيًا داخل تعبير `SetEnvIf`). |
| `serve_origin_secret_scope` | `shared` | `shared` = السرّ نفسه لكل المواقع. `site` = قيمة مشتقة لكل مضيف (§«سرّ لكل موقع»). |

تجاوزات وقت التشغيل: `-serve-listen` / `BARQ_SERVE_LISTEN` و`-serve-origin` / `BARQ_SERVE_ORIGIN` و
`-serve-origin-secret` / `BARQ_SERVE_ORIGIN_SECRET`. مفاتيح `serve_*` كلها **حقول إعادة تشغيل**
(`RestartFields`): `PUT /rules` بتغييرها يرد `409` كبقية المستمعات. سرّ غير مطابق للشكل يمنع بدء
المحرك برسالة صريحة بدل أن يعمل بصمت بسرّ لا يطابقه أي ملف Apache.
مهلة المصدر `engine.upstream_timeout_ms` تسري على التجديد الخلفي والأجزاء، وعلى طلب زائر **له نسخة احتياطية**
(stale-if-error) تُخدم عند انتهائها. ما عدا ذلك (`BYPASS`، و`POST`، و`MISS` بلا نسخة) لا يقطعه المحرك: الحد مهلة
Nginx (`proxy_read_timeout`)، فلا يرى الزائر `502` لمجرد أن الصفحة بطيئة. وحد ما يُجمَع للتخزين من `store.max_body_mb` حيًّا.

## المقابلة مع `edge/lua/barq.lua` (المرجع)

| في barq.lua | في `serve` |
| --- | --- |
| `access_by_lua` → `ngx.location.capture("/_barq_engine/lookup")` | نداء `POST /_barq/lookup` على معالج العقد **في العملية** (`http.Handler.ServeHTTP`) — بلا قفزة socket |
| `apply(res)` يطبّق رد 200 | `relay`: يترجم الهيدرات ويبثّ الجسم للزائر مباشرةً بلا تجميع، ويقرأ الحالة من `X-Barq-Status` |
| `header_filter` + `body_filter` يجمّعان الرد | `capture` ResponseWriter |
| `ngx.timer.at(0, store.send)` ثم socket إلى `/_barq/store` | `go h.postStore(...)` بعد إتمام رد الزائر — نداء في العملية |
| `@barq_origin_fallback` + `content_by_lua` → `/_barq/fallback` | `capture{hold:true}` يحجب 5xx المصدر ثم `POST /_barq/fallback` |
| `KILL_SWITCH` بفحص مرة/ثانية | نفسه، بـ `atomic` |
| `fastcgi_param BARQ_EDGE 1` | هيدر `Barq-Edge: 1` + `Barq-Proof: <secret>` نحو المصدر، وApache يترجمهما (§«إشارتا الـ edge») |
| `$barq_internal` من socket داخلي | هيدر `Barq-Internal: <secret>` من المحرك وحده؛ يُمحى من طلب الزائر عند الباب |
| `FORWARD` (هيدرات القرار) | نفسها **زائد `Authorization`** (انظر أدناه) |
| `INTERNAL` (هيدرات لا تصل الزائر) | نفسها **ناقص `Content-Length`** (انظر أدناه) |

### فروق مقصودة
1. **`Authorization` يُمرَّر إلى القرار** (وأُضيف إلى `FORWARD` في `barq.lua` أيضًا كي تبقى الواجهتان
   متطابقتين). بدونه لا تستطيع قاعدة `match.header` تجاوز الطلبات المُصرَّح بها، وهي طلبات لا يجوز أن
   تُخدم من كاش مشترك. `deploy/barq.yaml` صار يحمل قاعدة `Authorization → bypass`. المحرك لا يخزّن
   الهيدر أصلًا (`droppedHeaders`).
2. **`Content-Length` يُمرَّر من رد المحرك إلى الزائر.** المحرك يضبطها بحجم الترميز المقدَّم بالضبط،
   و`serve` يبثّ الجسم حرفيًا، فتمريرها تعطي ردًا بطول معروف بدل chunked. (تُحذف في 304.)
3. **`Accept-Encoding` يُحذف نحو المصدر على مسار التخزين فقط** (المحرك يخزّن الخام ويضغط مسبقًا،
   ADR-003)، ويبقى كما هو على مسار التمرير كي لا نخسر ضغط المصدر لطلب لن يُخزَّن.
4. **`X-Forwarded-Proto`/`X-Forwarded-Host` لا تُستبدل إن ضبطها Nginx** (هو وحده يعرف السكيم الحقيقي:
   TLS ينتهي عنده)، و`X-Forwarded-For` **يُلحق** بها لا يستبدلها (لذلك `Director` لا `Rewrite`).
5. **قناة التجديد والأجزاء**: بلا `engine.edge_socket`، `Handler` نفسه يحقق `api.Fetcher` و
   `api.FragmentFetcher` فيطلب المصدر مباشرةً ويخزّن بالعقد نفسه. فـ stale-while-revalidate و
   `warm_after_purge` يعملان على cPanel بلا OpenResty.

## إشارتا الـ edge على cPanel: `BARQ_EDGE` و `BARQ_INTERNAL`

### المشكلة

على OpenResty تصلان PHP **متغيّرَي بيئة** (`fastcgi_param`)، فلا يزوّرهما زائر: هيدر HTTP يصل PHP
باسم `HTTP_*` مختلف. على cPanel المصدر **Apache يُطلب عبر HTTP**، فلا سبيل إلا الهيدرات، وPHP يراها
`$_SERVER['HTTP_BARQ_EDGE']` / `HTTP_BARQ_INTERNAL`. أثر ذلك، بترتيب الخطورة:

1. **Nasaq Cache لا تكتشف Barq، فلا ترسل `X-Barq-Tags`، فلا إبطال بالوسوم على cPanel إطلاقًا.**
   وهو جوهر Barq: موقع أخبار يقدّم مقالًا قديمًا حتى انتهاء الـ TTL.
2. تجميع ESI يفشل (بأمان: الجزء يبقى بمحتواه المولَّد مع الصفحة).

**ولا يجوز إصلاحها بأن يقبل الـ SDK `HTTP_BARQ_INTERNAL`.** أي زائر يرسل أي هيدر، وnginx لا يفرّغ
هيدرات Barq إلا على كتلة دومين Barq — فعلى أي دومين آخر يصل هيدر الزائر إلى Apache كما هو وتُفتح
`/_barq/frag/` للإنترنت. تصعيد صلاحية، لا نقص ميزة. (مُثبَت في §8 من `tests/integration/raad/run.sh`:
على `beta.test` يصل `HTTP_BARQ_INTERNAL` إلى PHP فعلًا.)

### الحل: Apache يترجم، والسرّ هو الإثبات

عقد الـ SDK **لم يتغيّر**: PHP يقرأ `BARQ_EDGE` و`BARQ_INTERNAL` متغيّرَي بيئة كما كان. الجديد أن
**Apache** هو من يصنعهما، بشرط إثبات أن الطلب جاء من محركنا. والإثبات سرّ مشترك لكل تثبيت يحمله
الهيدر **قيمةً**:

| الهيدر (المحرك ← المصدر) | متى | ما يصنعه Apache |
| --- | --- | --- |
| `Barq-Edge: 1` | كل طلب | — (إعلامي؛ إصدار العقد كما في ADR-007) |
| `Barq-Proof: <secret>` | كل طلب | `BARQ_EDGE=1` |
| `Barq-Internal: <secret>` | طلبات `/_barq/frag/` وحدها | `BARQ_INTERNAL=1` |

وملف الدومين عند Apache سطران فعليان:

```apache
SetEnvIf Barq-Proof    "^<secret>$" BARQ_EDGE=1
SetEnvIf Barq-Internal "^<secret>$" BARQ_INTERNAL=1
```

**لماذا السرّ قيمةَ الهيدر لا هيدرًا ثالثًا؟** لأن `mod_setenvif` لا يملك «و» منطقية: لا يمكنه أن
يشترط «السرّ صحيح **و** الهيدر الداخلي مضبوط». جعل السرّ نفسه قيمةَ كل إشارة يحوّل الشرطين إلى شرط
واحد لكل سطر، فلا نحتاج `mod_rewrite` ولا سلسلة `RewriteCond`. الملف الكامل — بمساره وصلاحياته
وطريقة إزالته — في مولّد رعد (`modules/barq/barq_apache.sh` في [مستودع رعد](https://github.com/nasaqcloud/raad)).

والسرّ **لا يصل التطبيق**: الملف نفسه يحمل `RequestHeader unset Barq-Proof` (وأخواته). `mod_headers`
يعمل في طور `fixups`، بعد `header_parser` الذي يعمل فيه `mod_setenvif` — فمتغيّر البيئة يكون قد ضُبط،
والهيدر يُحذف قبل أن يبني `mod_php`/`mod_proxy_fcgi` الـ `$_SERVER`. مُثبَت: `HTTP_BARQ_PROOF` غائب.

### بادئة `REDIRECT_` — ولماذا تغيّر الـ SDK (إضافةً فقط)

Apache يسبق أسماء متغيّرات البيئة بـ `REDIRECT_` عند **كل إعادة توجيه داخلية**، وقاعدة ووردبريس
`RewriteRule . /index.php [L]` في `.htaccess` إعادة توجيه داخلية. فما يراه PHP على أي موقع ووردبريس
هو `REDIRECT_BARQ_EDGE`. لذلك يقشّر الـ SDK بادئات `REDIRECT_` (حتى 4 طبقات) ثم **يشترط الاسم حرفيًا**.

وهذا لا يفتح شيئًا: هيدر الزائر يصل دائمًا باسم `HTTP_BARQ_*`، فيصير بعد إعادة التوجيه
`REDIRECT_HTTP_BARQ_*` — لا `REDIRECT_BARQ_*` أبدًا. البادئة المقشورة تكشف الاسم الأصلي، والاسم
الأصلي لا يخلو من `HTTP_` إلا إذا صنعه Apache بـ `SetEnvIf`. مُثبَت في `php-sdk` وفي §8 من الإثبات.

### البدائل المرفوضة

| البديل | لماذا رُفض |
| --- | --- |
| **الـ SDK يقبل `HTTP_BARQ_INTERNAL`** | تصعيد صلاحية: أي زائر على أي دومين يفتح `/_barq/frag/`. |
| **حصر المصدر بعنوان IP** (`SetEnvIf Remote_Addr ^127\.0\.0\.1$`) | لا يميّز شيئًا: على الدومين المفعَّل السلسلة زائر → nginx → محرك → Apache، وعلى غيره زائر → nginx → Apache، وكلاهما يصل من `127.0.0.1`. وأسوأ: رعد يشغّل `mod_remoteip` بـ `RemoteIPInternalProxy` على nginx، فـ `Remote_Addr` يصير **عنوان الزائر** — فلا هو مميِّز ولا هو ثابت. |
| **السرّ في الرابط** (`/_barq/frag/x?__barq=…`) | يتسرّب إلى سجلات Apache وإلى `REQUEST_URI` فيلتقطه أي إضافة تسجّل، ويدخل مفتاح الكاش ويغيّر عقد `fragmentSrc()`/`fragmentRequest()`. |
| **مصدر على Unix socket** (الهوية من الـ socket لا من سرّ) | `Listen` في Apache لا يقبل Unix socket، والحل يحتاج نسخة Apache ثانية أو حِيَل `mod_proxy` — وcPanel يعيد توليد `httpd.conf` فوقها. |
| **عنوان loopback ثانٍ للمحرك** (`Listen 127.0.0.2:8081` + `SetEnvIf Server_Addr`) | بلا سرّ وهو جميل نظريًا، لكنه يقتضي أن يستمع Apache على عنوان إضافي وأن يتكرّر كل `<VirtualHost>` لكل عنوان — وهذا `httpd.conf` الذي يديره cPanel (`apache_port` في Tweak Settings)، لا ملفات `userdata`. مرفوض لتوغّله، ويبقى الخيار المفضَّل بلا سرّ لو دعمه cPanel يومًا. |
| **الثقة بـ `mod_remoteip`** | يثبّت **عنوان** العميل لا **هويته**، وهو مضبوط أصلًا على الثقة بـ nginx — فأي هوية تُستنتَج منه قابلة للتزوير بنفس القدر. |
| **`mod_rewrite` مع `RewriteCond` مسلسلة** (يعطي «و» منطقية، فيبقى `Barq-Internal: 1`) | وحدة إضافية مطلوبة، و`E=` من `mod_rewrite` تخضع لبادئة `REDIRECT_` مثل غيرها بلا مكسب — والسرّ قيمةً يعطي النتيجة نفسها بسطر واحد و`mod_setenvif` وحده. |

### سرّ لكل موقع (`serve_origin_secret_scope: site`، ADR-011)

إعداد Apache للدومين و`.htaccess` لصاحبه يعملان على الطلب نفسه، فصاحب موقع مفعَّل قد يقرأ الإثبات قبل حذفه. مع `shared` ما
يقرؤه يصلح لكل المواقع. مع `site` يرسل المحرك في `Barq-Proof` و`Barq-Internal` قيمة لا تصلح إلا لمضيفها:

```
hex( HMAC-SHA256( serve_origin_secret , "barq-origin:v1:" + host ) )
```

- `host` هو `Host` الذي يصل Apache: أحرف صغيرة، بلا منفذ. `example.com` و`www.example.com` قيمتان، فإعداد الدومين يقبل
  قيمة كل اسم له (`ServerName` و`ServerAlias`).
- في PHP: `hash_hmac('sha256', 'barq-origin:v1:' . $host, $secret)`.
- **الانتقال من `shared`**: إعداد Apache يقبل القيمتين أولًا، ثم يتغيّر `barq.yaml` ويُعاد تشغيل المحرك، ثم تُزال القيمة
  القديمة. عكس الترتيب يُسقط `BARQ_EDGE` في الفترة بينهما.

### دورة حياة السرّ

- **التوليد**: رعد عند تفعيل أول دومين — 32 بايتًا من `/dev/urandom` بترميز base64url (43 محرفًا).
- **التخزين**: `engine.serve_origin_secret` في `/etc/barq/barq.yaml` (`root:barq`، `0640`)، ونسخة في
  كل ملف `userdata` للدومين المفعَّل (`root:root`، `0600` — Apache يقرأ إعداده بصلاحية root).
- **التدوير**: رعد يكتب ملفات Apache بـ **سرّين** (القديم والجديد، سطرَي `SetEnvIf` لكل إشارة)،
  يعيد بناء Apache ويحمّله، ثم يغيّر `barq.yaml` ويعيد تشغيل المحرك، ثم يزيل السطر القديم ببناء ثانٍ.
  بهذا لا توجد لحظة عدم تطابق.
- **عدم التطابق** (سرّ قديم، ملف محذوف، وحدة Apache ناقصة) — والقاعدة مقصودة وغير متماثلة:
  - **الكشف يفشل مفتوحًا**: `BARQ_EDGE` لا يُضبط ⇒ Nasaq Cache لا تكتشف Barq ⇒ لا `X-Barq-Tags`
    ⇒ الكاش يعمل بالـ TTL وحده. الموقع سليم، والخسارة الإبطال بالوسوم. ولو أفشلناه مغلقًا لعطّلنا
    الكاش كله بسبب ملف إعداد — وهذا أسوأ من فقد ميزة.
  - **الامتياز يفشل مغلقًا**: `BARQ_INTERNAL` لا يُضبط ⇒ `fragmentRequest()` تعيد `null` ⇒ لا وصول
    إلى `/_barq/frag/` ⇒ ESI يعود إلى المحتوى المولَّد مع الصفحة. لا يُمنح وصول عند الشك أبدًا.
- **التشخيص**: المحرك لا يرى الطرف الآخر، فلا يستطيع كشف عدم التطابق. يسجّل عند الإقلاع
  `origin_secret=true|false` (بلا القيمة أبدًا)، والمقارنة الفعلية مسؤولية رعد
  (`raad barq status` و`raad doctor`).

## الأمان (SPEC §12)

- **كل** هيدر يبدأ بـ `Barq-` أو `X-Barq-` يُمحى من طلب الزائر عند باب المحرك، عدا `X-Barq-Host`
  الذي يؤكّده Nginx من `$server_name` (`proxy_set_header`، فيطمس أي قيمة من الإنترنت). مفتاح الكاش
  يُبنى منه لا من `Host` الخام.
- `Barq-Edge` و`Barq-Internal` يضبطهما المحرك نحو المصدر بعد المحو، فلا يزوّرهما زائر.
- `/_barq/*` من مستمع الزائر ⇒ `404` دائمًا (حزام ثانٍ بعد `location ^~ /_barq/ { return 404; }`).
- هيدرات المصدر الموجَّهة للمحرك (`X-Barq-Tags`/`TTL`/`Stale`/`Bypass`/`Vary`) تُحذف قبل الزائر.
- `serve_hosts` غير الفارغة تمنع أي دومين غير مفعَّل من لمس فضاء المفاتيح.

## fail-open (SPEC §13) — أربع طبقات

1. **lookup فشل** (مخزن أو Redis معطل) → المحرك يرد BYPASS والزائر يُخدم من المصدر.
2. **panic في أي طبقة** → يُلتقط؛ إن لم يبدأ الرد يُخدم الزائر من المصدر، والمستمع لا يسقط.
3. **عملية المحرك ساقطة** → `server 127.0.0.1:8080 backup` في `upstream raad_barq` بـ
   `proxy_connect_timeout 200ms`.
4. **مفتاح الطوارئ** → تمرير كامل.

المصدر الساقط نفسه ليس خطأً داخليًا: إن وُجدت نسخة ضمن `stale_if_error` تُقدَّم `STALE-ERROR`، وإلا
يعود خطأ المصدر كما هو (`502`).

## المقاييس

تُضاف إلى `GET /metrics` **فقط إذا شُغِّل المستمع** (فمخرجات تثبيت بلا `serve` تبقى كما هي حرفيًا).
قرارات الكاش نفسها معدودة أصلًا في `barq_requests_total`.

| المقياس | النوع | التسميات |
| --- | --- | --- |
| `barq_serve_requests_total` | counter | `outcome`: served، passthrough، not_enabled، kill_switch، stale_error، panic، total |
| `barq_serve_origin_errors_total` | counter | |
| `barq_serve_store_total` | counter | `result`: stored، released، uncacheable، rejected |

## ما يبقى مفتوحًا

- ~~**`BARQ_EDGE`/`BARQ_INTERNAL` عند المصدر**~~ ✅ حُلّت بالسرّ المشترك (§«إشارتا الـ edge» أعلاه).
  رعد يُصدر ملف Apache لكل دومين مفعَّل (`modules/barq/barq_apache.sh`). خارج رعد تكتبه بنفسك؛ بدونه
  لا يصل `BARQ_EDGE` إلى PHP، والمحرك وحده لا يستطيع إصلاحه.
- **ما لم يُتحقَّق منه بلا جهاز cPanel حقيقي**: أن حزمتَي `mod_setenvif` و`mod_headers` مثبَّتتان في
  ملف تعريف EA4 المستعمل، وأن `/etc/apache2/conf.d/userdata/{std,ssl}/2_4/…` هو المسار على إصدار
  cPanel المستهدف. كلاهما يُفحص بأمر واحد عند التفعيل (انظر مذكّرة رعد)، والإثبات هنا يجري على
  Apache حقيقي بشكل cPanel لكن ليس على cPanel نفسه.
- **الأداء** تحت حمل موقع كبير والقفزة الشبكية الإضافية في MISS.
- **`Vary: Barq-Proof` من Apache**: شرط `SetEnvIfExpr` بـ `req()` يضيفه إلى الرد. المحرك يتجاهله ويحذفه قبل الزائر؛ و`req_novary()` يمنعه من أصله.
- **`static_files` بنمط `serve`/`strict`** في مولّد رعد (الإثبات على `proxy`).
