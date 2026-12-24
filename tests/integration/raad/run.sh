#!/usr/bin/env bash
# ══════════════════════════════════════════════════════════════════════════════
#  إثبات الخيار د (المرحلة 10): Barq داخل رعد بلا Lua ولا njs.
#
#  يشغّل **موديول برق في رعد نفسه** (modules/barq + مولّد nginx_sync.php): التفعيل
#  صف barq_host_<domain> في current_config ثم nginx_sync apply، كما تفعله الواجهة.
#
#  Nginx من nginx.org كما هو (لا load_module، لا وحدة إضافية) أمام Apache بشكل
#  cPanel، والمحرك الحقيقي بحالة serve (engine/internal/serve) يخدم الزائر على 7080.
#  دومين alpha.test يمر عبر Barq، وbeta.test لا يمر. والأقسام 1–8 تجري **ثلاث مرات**:
#  مرة لكل قيمة من static_files (proxy ثم serve ثم strict)، على مجموعة الحاويات نفسها
#  (تبديل النمط = webserver.json + nginx_sync apply، لا إعادة بناء للمكدس). نثبت بـ HTTP حقيقي
#  في كل نمط:
#    · alpha.test: MISS ثم HIT، والطلب الثاني لا يصل Apache أصلًا.
#    · beta.test: مطابق بايت-ببايت لسلوك رعد الحالي أثناء تفعيل Barq على alpha.
#    · التعطيل لـ alpha.test يعيده مطابقًا بايت-ببايت للأساس.
#    · fail-open: سقوط Barq لا يُسقط الموقع، ومفتاح /etc/barq/disabled تمرير كامل.
#    · الملف الثابت الموجود: في serve/strict من قرص nginx بلا Apache وبلا المحرك،
#      وفي proxy عبر Apache كما اليوم. والمفقود: Apache في proxy/serve، و404 من
#      nginx في strict — ولا يصل المحرك في أي نمط.
#    · ‎/.well-known/acme-challenge‎ يصل Apache ولا يُكاش في برق في الأنماط الثلاثة.
#    · ‎.php‎ تحت wp-content/uploads: 403 من nginx، لا تنفيذ ولا كاش، في كل نمط.
#
#  ⚠ لا mount ولا unshare ولا chroot لأي مسار حقيقي. المستودع :ro، وكل rm -rf
#     على مسار ثابت تحت mktemp -d.
# ══════════════════════════════════════════════════════════════════════════════
# shellcheck disable=SC2034
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
RAAD_REPO_DIR="${RAAD_REPO_DIR:-$HERE/../../../../raad}"
# shellcheck source=/dev/null
if [[ ! -f "$RAAD_REPO_DIR/tests/webserver/lib.sh" ]]; then
    echo "لم أجد مستودع رعد في $RAAD_REPO_DIR — اضبط RAAD_REPO_DIR"; exit 0
fi
# shellcheck source=/dev/null
source "$RAAD_REPO_DIR/tests/webserver/lib.sh"

require_single_instance      # نفس قفل FD 8 لاختبارات رعد: لا تشغيل متوازٍ
require_docker_or_skip
detect_compose || { skip "لا docker compose"; summary; exit 0; }

WORK="$(mktemp -d "${TMPDIR:-/tmp}/raad-barq-proof.XXXXXX")"
export RAAD_REPO="$RAAD_REPO_DIR"
export RAAD_TEST_FIXTURES="$RAAD_REPO_DIR/tests/webserver/fixtures"
export PROOF_WORK="$WORK"

NGX=10.77.0.20
cleanup() {
    "${COMPOSE[@]}" -f "$HERE/docker-compose.yml" down -v --remove-orphans >/dev/null 2>&1 || true
    [[ -n "${WORK:-}" && "$WORK" == /tmp/raad-barq-proof.* ]] && rm -rf "$WORK"
    [[ -n "${WORK:-}" && "$WORK" == "${TMPDIR:-/tmp}"/raad-barq-proof.* ]] && rm -rf "$WORK"
}
trap cleanup EXIT

section "0) تهيئة: شهادات بشكل cPanel + حاويات (Apache + Nginx + محرك Barq + عميل)"
make_certs "$WORK/certs" alpha.test beta.test
must "شهادات alpha.test و beta.test" '[[ -s "$WORK/certs/alpha.test/combined" && -s "$WORK/certs/beta.test/combined" ]]'

# ── السرّ المشترك بين المحرك وApache (engine.serve_origin_secret، ADR-010) ─────────────
# 32 محرفًا من /dev/urandom بترميز base64url — نفس ما سيولّده رعد عند التثبيت.
BARQ_TEST_SECRET="$(head -c 32 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=\n')"
export BARQ_TEST_SECRET
must "سرّ الاختبار مولَّد (>= 32 محرفًا من مجموعة [A-Za-z0-9_-])" \
    '[[ ${#BARQ_TEST_SECRET} -ge 32 && "$BARQ_TEST_SECRET" =~ ^[A-Za-z0-9_-]+$ ]]'

# ── httpd.conf بشكل cPanel: fixture رعد كما هو + أسطر Include لكل دومين ───────────────
# لا نلمس مستودع رعد (:ro). ما نضيفه هو بالضبط ما يُصدره /scripts/ea-rebuildhttpdconf:
# سطر IncludeOptional داخل كل <VirtualHost>، من std/ لكتلة 80 ومن ssl/ لكتلة 443.
# وPHP عبر مِسبار معزول في Alias خاص، فلا يتغير أي ملف من fixtures رعد ولا أي أساس ذهبي.
# beta يأخذ سطر Include كأي دومين على cPanel، لكن مجلده يبقى فارغًا: هكذا نثبت أن ما يعزل
# الدومينات هو **الملف** لا وجود آلية الـ include.
mkdir -p "$WORK/userdata/std/2_4/alpha/alpha.test" "$WORK/userdata/ssl/2_4/alpha/alpha.test" \
         "$WORK/userdata/std/2_4/beta/beta.test"  "$WORK/userdata/ssl/2_4/beta/beta.test"
awk '
    /^<VirtualHost/ { vh = $0 }
    { print }
    /^[[:space:]]*SetEnv RAAD_VHOST (alpha|beta)$/ {
        user = $3
        dir  = (vh ~ /:8443>/) ? "ssl" : "std"
        printf("    IncludeOptional \"/etc/apache2/conf.d/userdata/%s/2_4/%s/%s.test/*.conf\"\n", dir, user, user)
    }
' "$RAAD_TEST_FIXTURES/httpd.conf" > "$WORK/httpd.conf"
cat >> "$WORK/httpd.conf" <<'APACHEEOF'

# ── إضافات الإثبات وحدها (خارج fixtures رعد): PHP لمِسبار واحد معزول ──────────────────
LoadModule cgid_module modules/mod_cgid.so
LoadModule actions_module modules/mod_actions.so
ScriptAlias /php-cgi-bin/ /usr/local/apache2/php-cgi-bin/
<Directory "/usr/local/apache2/php-cgi-bin">
    Require all granted
    Options +ExecCGI
</Directory>
# المِسبار في مساره الخاص لا في /home: ملفات fixtures رعد تبقى مخدومة كما كانت بايت-ببايت
# (فيها .php لا يجوز أن تُنفَّذ فجأة وتكسر الأسس الذهبية).
Alias /barq-probe/ /barq-probe-src/
<Directory "/barq-probe-src">
    AllowOverride All
    Require all granted
    Action application/x-httpd-php /php-cgi-bin/php-cgi
    AddHandler application/x-httpd-php .php
</Directory>
APACHEEOF
must "httpd.conf مولَّد بأسطر IncludeOptional بشكل cPanel (std + ssl)" \
    '[[ $(grep -c "IncludeOptional .*conf.d/userdata" "$WORK/httpd.conf") -eq 4 ]]'

# لا نموذج بعد الآن: المحرك نفسه يواجه الزائر بحالة serve (ADR-010، engine/internal/serve).
# تُبنى الصورة هنا لا يُتحقَّق من وجودها فقط: صورة قديمة بلا حالة serve كانت تُستعمل بصمت،
# فيفشل الفحص التالي بسبب مضلِّل (أو أسوأ: يمرّ فحص على كود قديم). البناء مع الكاش سريع.
must "بناء صورة المحرك barq-engine:latest من المصدر الحالي" \
    'docker build -q -t barq-engine:latest -f "$HERE/../../../engine/Dockerfile" "$HERE/../../../engine" >/dev/null 2>&1'
must "المحرك يعرف engine.serve_listen (حالة serve مبنية في الثنائي)" \
    'docker run --rm --entrypoint /usr/local/bin/barq-engine barq-engine:latest -h 2>&1 | grep -q serve-listen'
must "صورة اختبار رعد raad-test-nginx:latest موجودة (شغّل tests/webserver/run.sh مرة أولًا)" \
    'docker image inspect raad-test-nginx:latest >/dev/null 2>&1'

echo "  … بناء وتشغيل الحاويات"
LAST_OUT=$("${COMPOSE[@]}" -f "$HERE/docker-compose.yml" up -d --build 2>&1)
must "الحاويات تعمل" 'docker ps --format "{{.Names}}" | grep -q raad-barq-nginx'

dex()  { docker exec raad-barq-nginx bash -c "$1"; }
dapa() { docker exec raad-barq-apache bash -c "$1"; }
dcli() { docker exec raad-barq-client bash -c "$1"; }
dbq()  { docker exec raad-barq-engine sh -c "$1"; }

# /opt/raad قابل للكتابة من المستودع المضموم :ro (نمط اختبارات رعد)
dex 'rm -rf /opt/raad && mkdir -p /opt/raad && cp -a /opt/raad-src/. /opt/raad/ &&
     mkdir -p /opt/raad/data /opt/raad/snapshots /opt/raad/config /etc/ssl/raad &&
     chmod 700 /opt/raad/data /opt/raad/snapshots' >/dev/null 2>&1
cat > "$WORK/raad-env.sh" <<'ENVSH'
export RAAD_INSTALL_DIR=/opt/raad
export RAAD_DATA_DIR=/opt/raad/data
export RAAD_SNAPSHOTS_DIR=/opt/raad/snapshots
export RAAD_LOG=/var/log/raad.log
export RAAD_HTTPD_CONF=/raad-fixtures/httpd.conf
export RAAD_CPANEL_CONFIG=/raad-fixtures/cpanel.config
export RAAD_MAINIP_FILE=/raad-fixtures/mainip
export RAAD_MEMINFO=/raad-fixtures/meminfo
export RAAD_USERDATADOMAINS=/raad-fixtures/userdatadomains
export RAAD_HOSTNAME_PEM_DIR=/var/cpanel/ssl/apache_tls/hostname
export RAAD_SSL_DIR=/etc/ssl/raad
export RAAD_NGINX_DIR=/etc/nginx
export RAAD_NGINX_CACHE_DIR=/var/cache/nginx
export RAAD_EMPTY_ROOT=/var/lib/raad/empty
export RAAD_IPV6=0
# ── موديول برق في رعد ──────────────────────────────────────────────────────────
# السرّ المشترك يقرؤه المولّد من barq.yaml (كما على السيرفر)، وملف Apache لكل دومين
# يُكتب في مجلد userdata المضموم. أدوات cPanel غير موجودة في حاوية nginx:
#   · سطور IncludeOptional كتبها run.sh في httpd.conf أصلًا ⇒ لا حاجة لـ rebuild
#   · Apache في حاوية أخرى ⇒ configtest وreload يجريهما run.sh هناك (apachectl -k graceful)
export RAAD_BARQ_YAML=/etc/barq/barq.yaml
export RAAD_BARQ_SECRET_PREV=/etc/barq/secret.previous
export RAAD_APACHE_USERDATA=/etc/apache2/conf.d/userdata
export RAAD_EA_REBUILD=/bin/true
export RAAD_APACHECTL=/nonexistent-apachectl
export RAAD_HTTPD_RELOAD=/bin/true
ENVSH
docker cp "$WORK/raad-env.sh" raad-barq-nginx:/raad-env.sh >/dev/null
dex 'echo nginx_apache > /opt/raad/data/current_pattern' >/dev/null

# barq.yaml بالسرّ نفسه الذي يحمله المحرك — المولّد يقرؤه ليكتب ملف Apache
dex "mkdir -p /etc/barq && printf 'engine:\n  serve_listen: 0.0.0.0:7080\n  serve_origin_secret: \"%s\"\n' '$BARQ_TEST_SECRET' > /etc/barq/barq.yaml" >/dev/null 2>&1

# صف barq_host_<domain> في current_config — نفس الجدول والمخزن الذي تستعمله حماية
# البوتات، ونفس ما تكتبه الواجهة بالضبط (BarqController::toggleHost).
cat > "$WORK/barq_host.php" <<'HOSTPHP'
<?php
// barq_host.php <domain> <1|0> — يكتب/يحذف صف التفعيل في current_config
[, $domain, $on] = array_pad($argv, 3, '');
$db = '/opt/raad/data/metrics.db';
$pdo = new PDO("sqlite:$db", null, null, [PDO::ATTR_ERRMODE => PDO::ERRMODE_EXCEPTION]);
$pdo->exec('CREATE TABLE IF NOT EXISTS current_config (key TEXT PRIMARY KEY, value TEXT, updated_at TEXT)');
$key = 'barq_host_' . $domain;
if ($on === '1') {
    $st = $pdo->prepare('INSERT INTO current_config (key, value, updated_at) VALUES (?, "1", "")
                         ON CONFLICT(key) DO UPDATE SET value = "1"');
    $st->execute([$key]);
} else {
    $pdo->prepare('DELETE FROM current_config WHERE key = ?')->execute([$key]);
}
echo "OK $key=", $on === '1' ? '1' : '-', "\n";
HOSTPHP
docker cp "$WORK/barq_host.php" raad-barq-nginx:/barq_host.php >/dev/null
dex 'php /barq_host.php bootstrap 0' >/dev/null 2>&1

barq_host() { dex "php /barq_host.php '$1' '$2'" >/dev/null 2>&1; }

# إعدادات الواجهة (config/webserver.json) — المفتاح العام barq وعنوان المحرك
ws_json() { echo "$1" > "$WORK/webserver.json"; docker cp "$WORK/webserver.json" raad-barq-nginx:/opt/raad/config/webserver.json >/dev/null; }

# Apache في حاوية أخرى: بعد كل apply يُعاد تحميله ليسري ملف userdata الجديد/المحذوف
apache_graceful() { dapa 'apachectl -k graceful' >/dev/null 2>&1; sleep 2; }
SYNC='source /raad-env.sh; bash /opt/raad/modules/webserver_composer/nginx_sync.sh'
GEN='source /raad-env.sh; php /opt/raad/modules/webserver_composer/nginx_sync.php'
sync() { LAST_OUT=$(dex "$SYNC $1" 2>&1); SYNC_RC=$?; return 0; }

REQ_N=0; RESP=""
# httpx: نفس المسار بلا كسر كاش (لإثبات MISS→HIT)
httpx() { local h="$1" p="$2"; shift 2; RESP=$(dcli "curl -s -i --max-time 10 -H 'Host: ${h}' $* 'http://${NGX}${p}'" 2>&1); }
http()  { local h="$1" p="$2"; shift 2; REQ_N=$((REQ_N+1)); local s='?'; [[ "$p" == *'?'* ]] && s='&'
          RESP=$(dcli "curl -s -i --max-time 10 -H 'Host: ${h}' $* 'http://${NGX}${p}${s}rn=${REQ_N}'" 2>&1); }
code() { head -1 <<< "$RESP" | awk '{print $2}'; }
hdr()  { sed -n '1,/^\r\{0,1\}$/p' <<< "$RESP" | grep -i "^$1:" | head -1 | sed 's/^[^:]*: *//' | tr -d '\r'; }
body() { sed -n '/^\r\{0,1\}$/,$p' <<< "$RESP" | tail -n +2; }
alog() { dapa 'wc -l < /var/log/apache-raad.log' 2>/dev/null | tr -d ' \r'; }

# ══════════════════════════════════════════════════════════════════════════════
#  الأقسام 1–8 تجري **ثلاث مرات**: مرة لكل قيمة من static_files (proxy/serve/strict).
#
#  لماذا: في serve/strict يخدم Nginx الملف الموجود من قرص الموقع بنفسه، وملف
#  locations_barq.conf يُبنى من locations.conf الذي صار فيه ثلاثة مواضع تُبدَّل فيها
#  الوجهة الديناميكية إلى proxy_barq.conf (wp-login، location /، ونمط الامتدادات
#  القابلة للتنفيذ). الشكل وحده (nginx -t ومقارنة النصوص) لا يُثبت أن مسار الملف
#  الثابت لا يمر على المحرك ولا أن المفقود يسلك سلوك النمط — فيُعاد الإثبات الحقيقي
#  عبر HTTP في كل نمط.
#
#  الكلفة: مجموعة حاويات **واحدة** للأنماط الثلاثة. تبديل النمط = كتابة
#  config/webserver.json ثم nginx_sync apply — لا إعادة بناء ولا إعادة تشغيل للمكدس.
# ══════════════════════════════════════════════════════════════════════════════
WS_BASE='"cache_size_mb":512,"client_max_body_mb":256,"worker_connections":4096'
BARQ_ADDR='10.77.0.40:7080'

# ws_off <mode> — إعدادات رعد لهذا النمط **بلا أي مفتاح برق إطلاقًا** (الأساس الذهبي).
# proxy يُكتب بغياب المفتاح لا بقيمته: هكذا يكون أساس proxy هو حرفيًا «رعد v2.9.0 بلا
# أي إعداد» — وهو الأساس الذي يجب أن يعود إليه الإعداد بايت-ببايت بعد دورة تفعيل/تعطيل.
ws_off() { [[ "$1" == proxy ]] && ws_json "{$WS_BASE}" || ws_json "{$WS_BASE,\"static_files\":\"$1\"}"; }
# ws_on <mode> — نفس الإعدادات + المفتاح العام barq وعنوان المحرك
ws_on()  { [[ "$1" == proxy ]] \
             && ws_json "{$WS_BASE,\"barq\":true,\"barq_engine_addr\":\"$BARQ_ADDR\"}" \
             || ws_json "{$WS_BASE,\"static_files\":\"$1\",\"barq\":true,\"barq_engine_addr\":\"$BARQ_ADDR\"}"; }

# مجموعة الهيدرات للمقارنة: ما عدا ما يتغيّر بطبيعته في كل رد
cmp_hdrs() { sed -n '1,/^\r\{0,1\}$/p' <<< "$1" | grep -iv '^Date:\|^X-Raad-Cache:\|^ETag:\|^Last-Modified:' | tr -d '\r' | sort; }

# adelta <host> <path> [curl args] — يضبط AD (زيادة سجل Apache) وRESP (بكسر كاش)
adelta() {
    local host="$1" path="$2"; shift 2
    local before after
    before=$(alog)
    http "$host" "$path" "$@"
    sleep 0.4
    after=$(alog)
    AD=$((after-before))
}

MANAGED_SHARED='nginx.conf raad/http.conf raad/proxy_common.conf raad/proxy_dynamic.conf raad/proxy_static.conf raad/locations.conf raad/ssl_common.conf raad/backends.map raad/ssl_hosts.map raad/docroots.map'
MANAGED_ALL="$MANAGED_SHARED conf.d/raad.conf"

for MODE in proxy serve strict; do
B="/tmp/base-$MODE"

# ══════════════════════════════════════════════════════════════════════════════
section "1/$MODE) أساس رعد الحالي بـ static_files=$MODE (المولّد كما هو، بلا أي أثر لـ Barq)"
# ══════════════════════════════════════════════════════════════════════════════
barq_host alpha.test 0
ws_off "$MODE"
sync apply
must "[$MODE] nginx_sync apply نجح وشغّل nginx بنفسه" '[[ $SYNC_RC -eq 0 ]]'
must "[$MODE] nginx -t سليم" 'dex "nginx -t" >/dev/null 2>&1'
LAST_OUT=$(dex "$SYNC status" 2>&1)
must "[$MODE] الحالة المعلنة static_files = $MODE (النمط سرى فعلًا)" \
    'python3 -c "import json,sys;print(json.load(sys.stdin).get(\"static_files\"))" <<< "$LAST_OUT" | grep -qx "$MODE"'
if [[ "$MODE" == proxy ]]; then
    check "[$MODE] الوضع الافتراضي لا يُضمّن docroots.map (لا تغيير سلوك بعد التحديث)" \
        '! dex "grep -q raad_docroot /etc/nginx/raad/http.conf"'
else
    check "[$MODE] docroots.map مُضمَّنة عبر map \$raad_docroot" \
        'dex "grep -q raad_docroot /etc/nginx/raad/http.conf"'
    check "[$MODE] alpha.test → /home/alpha/public_html في docroots.map" \
        'dex "grep -qx \"alpha.test /home/alpha/public_html;\" /etc/nginx/raad/docroots.map"'
fi
# ملفات برق الثلاثة يُصدرها المولّد في كل دورة حتى وبرق مطفأ (درس v2.7.2: ملف
# مُضمَّن لا يولّده المولّد غير مرئي لمقارنته البايتية فلا يحدث reload). المطلوب
# إذًا ليس «لا ذكر لبرق» بل: **لا توجيه** واحد لبرق، والملفات تعليقات فحسب.
check "[$MODE] ملفات برق الثلاثة مولَّدة (لا تظهر ولا تختفي بين دورتين)" \
    'dex "test -f /etc/nginx/raad/proxy_barq.conf -a -f /etc/nginx/raad/locations_barq.conf -a -f /etc/nginx/conf.d/raad-barq.conf"'
check "[$MODE] وبرق مطفأ: لا توجيه واحد فيها (تعليقات فقط)" \
    '! dex "grep -hvE \"^[[:space:]]*(#|$)\" /etc/nginx/raad/proxy_barq.conf /etc/nginx/raad/locations_barq.conf /etc/nginx/conf.d/raad-barq.conf | grep -q ."'
check "[$MODE] ولا أثر لبرق في أي ملف آخر تحت /etc/nginx" \
    'LAST_OUT=$(dex "grep -ril barq /etc/nginx/ 2>/dev/null | grep -vE \"(_barq|raad-barq)\"" 2>&1); [[ -z "$(tr -d " \r\n" <<< "$LAST_OUT")" ]]'
check "[$MODE] لا load_module ولا وحدة Lua/njs محمّلة" '! dex "grep -rq load_module /etc/nginx/nginx.conf /etc/nginx/raad/main.d/ 2>/dev/null"'

# الأساس الذهبي لهذا النمط: نسخة بايتية من الإعداد المُدار + رد كامل لكل دومين
dex "mkdir -p $B && for f in $MANAGED_ALL; do mkdir -p $B/\$(dirname \$f); cp -f /etc/nginx/\$f $B/\$f; done" >/dev/null 2>&1
LAST_OUT=$(dex "find $B -type f | wc -l" 2>&1)
must "[$MODE] نسخة الأساس من الملفات المُدارة الـ11" '[[ "$(tr -d " \r" <<< "$LAST_OUT")" == 11 ]]'

httpx alpha.test /cacheable.html
GOLD_ALPHA="$RESP"; GA_CODE=$(code); GA_BODY=$(body)
httpx beta.test /index.html
GOLD_BETA="$RESP"; GB_CODE=$(code); GB_BODY=$(body)
must "[$MODE] alpha.test/cacheable.html يعمل على الأساس (200)" '[[ "$GA_CODE" == 200 ]]'
must "[$MODE] beta.test/index.html يعمل على الأساس (200)" '[[ "$GB_CODE" == 200 ]]'
check "[$MODE] الأساس يحمل X-Raad-Cache (كاش رعد اللحظي)" '[[ -n "$(sed -n "1,/^\r\{0,1\}$/p" <<< "$GOLD_ALPHA" | grep -i "^X-Raad-Cache:")" ]]'
check "[$MODE] الأساس بلا أي هيدر X-Barq-*" '! grep -qi "^X-Barq" <<< "$GOLD_ALPHA"'

# الأساس للملف الثابت في هذا النمط: ما يَعِد به النمط **قبل** أي أثر لبرق
adelta alpha.test /exists.png
GS_CODE=$(code); GS_BODY=$(body); GS_AD=$AD; GS_VHOST=$(hdr X-Apache-Vhost)
case "$MODE" in
  proxy) must "[proxy] الأساس: الملف الموجود عبر Apache (Δسجل=$GS_AD)" \
            '[[ "$GS_CODE" == 200 && $GS_AD -eq 1 && -n "$GS_VHOST" ]]' ;;
  *)     must "[$MODE] الأساس: الملف الموجود من القرص بلا Apache (Δسجل=$GS_AD)" \
            '[[ "$GS_CODE" == 200 && $GS_AD -eq 0 && -z "$GS_VHOST" ]]' ;;
esac

# ══════════════════════════════════════════════════════════════════════════════
section "2/$MODE) تفعيل Barq لـ alpha.test وحده (كتلة server خاصة به — بلا if وبلا لمس locations.conf)"
# ══════════════════════════════════════════════════════════════════════════════
# التفعيل كما تفعله الواجهة حرفيًا: صف barq_host_alpha.test في current_config ثم
# nginx_sync apply. **المولّد نفسه** (modules/webserver_composer/nginx_sync.php) هو من
# يُصدر كل ملف، وmodules/barq/barq_apache.sh هو من يزامن ملف Apache.
# ما لا يتغيّر إطلاقًا في أي نمط: locations.conf و proxy_common.conf و proxy_dynamic.conf
# و proxy_static.conf و http.conf و docroots.map.
ws_on "$MODE"
barq_host alpha.test 1
sync apply
must "[$MODE] nginx_sync apply نجح بعد تفعيل alpha.test" '[[ $SYNC_RC -eq 0 ]]'
LAST_OUT=$(dex "$GEN generate /tmp/gen-check-$MODE 2>/dev/null" 2>&1)
must "[$MODE] المولّد يُعلن برق ساريًا لـ alpha.test وحده" \
    'python3 -c "import json,sys;d=json.load(sys.stdin)[\"barq\"];sys.exit(0 if d[\"enabled\"] and d[\"active\"]==[\"alpha.test\"] else 1)" <<< "$LAST_OUT"'
must "[$MODE] nginx -t سليم بعد إضافة Barq (لن يمنع بدء nginx)" 'LAST_OUT=$(dex "nginx -t" 2>&1); [[ "$LAST_OUT" == *successful* ]]'
must "[$MODE] nginx أعاد التحميل وهو حيّ" 'dex "curl -s -o /dev/null --max-time 5 -H \"Host: beta.test\" http://127.0.0.1/index.html"'
check "[$MODE] المولّد هو من أصدر ملفات برق الثلاثة (كلها في MANAGED_FILES)" \
    'dex "grep -q \"proxy_pass                   http://raad_barq;\" /etc/nginx/raad/proxy_barq.conf &&
          grep -q \"upstream raad_barq\" /etc/nginx/conf.d/raad-barq.conf &&
          grep -q \"location ^~ /_barq/\" /etc/nginx/raad/locations_barq.conf"'
check "[$MODE] سقوط المحرك يحوّل الطلب إلى Apache مباشرة (@raad_barq_fallback)" \
    'dex "grep -rqE \"error_page +502 504 = @raad_barq_fallback;\" /etc/nginx/raad /etc/nginx/conf.d"'
check "[$MODE] كتلة server خاصة بالدومين — ولا «if» في أي ملف برق" \
    'dex "grep -q \"server_name alpha.test\" /etc/nginx/conf.d/raad-barq.conf" &&
     ! dex "grep -qE \"^[[:space:]]*if \\(\" /etc/nginx/conf.d/raad-barq.conf /etc/nginx/raad/proxy_barq.conf"'
# ‎/.well-known‎ موضع واحد بالضبط: في proxy يُصدره فرع برق، وفي serve/strict يُصدره
# static_locations() أصلًا — وتكراره = nginx: [emerg] duplicate location.
check "[$MODE] ‎/.well-known/‎ موضع واحد فقط في locations_barq.conf (لا تكرار = لا emerg)" \
    '[[ $(dex "grep -c \"location \\^~ /\\.well-known/\" /etc/nginx/raad/locations_barq.conf") -eq 1 ]]'
if [[ "$MODE" != proxy ]]; then
    check "[$MODE] الملف الثابت في locations_barq.conf يُخدم من \$raad_docroot (لا من المحرك)" \
        'dex "grep -q \"root      \\\$raad_docroot;\" /etc/nginx/raad/locations_barq.conf"'
    # أهم ضمانة بنيوية في هذا النمط: المفقود يذهب إلى Apache عبر proxy_static لا إلى برق
    check "[$MODE] ‎@raad_static_miss‎ لا يُضمّن proxy_barq.conf (المفقود لا يصل المحرك أبدًا)" \
        'dex "awk \"/^location @raad_static_miss/,/^}/\" /etc/nginx/raad/locations_barq.conf | grep -q proxy_static.conf" &&
         ! dex "awk \"/^location @raad_static_miss/,/^}/\" /etc/nginx/raad/locations_barq.conf | grep -q proxy_barq.conf"'
fi

# أقوى تأكيد على عدم المساس: الملفات المشتركة لم تتغير بايتًا واحدًا وBarq مفعَّل
LAST_OUT=$(dex "for f in $MANAGED_SHARED; do cmp -s $B/\$f /etc/nginx/\$f || echo \"DIFF \$f\"; done" 2>&1)
check "[$MODE] الملفات المُدارة المشتركة الـ10 مطابقة للأساس بايت-ببايت وBarq مفعَّل" '[[ -z "$LAST_OUT" ]]'
LAST_OUT=$(dex "diff $B/conf.d/raad.conf /etc/nginx/conf.d/raad.conf | grep -c \"^[<>]\"" 2>&1)
check "[$MODE] conf.d/raad.conf: سطران فقط تغيّرا (include لدومين Barq وحده)" '[[ "$(tr -d " \r" <<< "$LAST_OUT")" == 2 ]]'
check "[$MODE] لا load_module ولا وحدة Lua/njs بعد التفعيل" '! dex "grep -rq load_module /etc/nginx/nginx.conf /etc/nginx/raad/main.d/ 2>/dev/null"'

# ══════════════════════════════════════════════════════════════════════════════
section "3/$MODE) alpha.test عبر Barq: MISS ← ثم HIT، والثاني لا يلمس Apache"
# ══════════════════════════════════════════════════════════════════════════════
dex "$SYNC purge" >/dev/null 2>&1
A0=$(alog)
httpx alpha.test /cacheable.html
M_CODE=$(code); M_CACHE=$(hdr X-Barq-Cache); M_BODY=$(body)

A1=$(alog)
sleep 0.5
httpx alpha.test /cacheable.html
H_CODE=$(code); H_CACHE=$(hdr X-Barq-Cache); H_BODY=$(body); H_AGE=$(hdr X-Barq-Age)
A2=$(alog)

check "[$MODE] الطلب الأول: 200" '[[ "$M_CODE" == 200 ]]'
check "[$MODE] الطلب الأول: X-Barq-Cache = MISS" '[[ "$M_CACHE" == MISS ]]'
check "[$MODE] الطلب الأول وصل Apache (دلتا سجل = 1)" '[[ $((A1-A0)) -eq 1 ]]'
check "[$MODE] الطلب الثاني: 200" '[[ "$H_CODE" == 200 ]]'
check "[$MODE] الطلب الثاني: X-Barq-Cache = HIT" '[[ "$H_CACHE" == HIT ]]'
check "[$MODE] الطلب الثاني لم يصل Apache إطلاقًا (دلتا = 0)" '[[ $((A2-A1)) -eq 0 ]]'
check "[$MODE] جسم HIT مطابق لجسم MISS بايت-ببايت" '[[ "$M_BODY" == "$H_BODY" ]]'
check "[$MODE] جسم HIT مطابق لجسم الأساس بايت-ببايت" '[[ "$H_BODY" == "$GA_BODY" ]]'
check "[$MODE] HIT يحمل X-Barq-Age" '[[ -n "$H_AGE" ]]'
check "[$MODE] لا هيدر داخلي يصل الزائر (X-Barq-Key / Lock-Token)" \
    '! grep -qi "^X-Barq-Key\|^X-Barq-Lock-Token\|^X-Barq-Status" <<< "$RESP"'

# BYPASS بالقاعدة
http alpha.test /wp-login.php
WPL_CACHE=$(hdr X-Barq-Cache)
check "[$MODE] wp-login.php لا يُخدم من كاش Barq أبدًا (قاعدة bypass)" '[[ "$WPL_CACHE" != HIT && "$WPL_CACHE" != STALE ]]'
# كوكي تسجيل الدخول لا يُكيَّش أبدًا (SPEC §12)
httpx alpha.test /cacheable.html -H "'Cookie: wordpress_logged_in_x=1'"
check "[$MODE] كوكي wordpress_logged_in_ ⇒ BYPASS لا HIT" '[[ "$(hdr X-Barq-Cache)" == BYPASS ]]'
# /_barq/ لا يُقبل من الإنترنت (SPEC §12)
http alpha.test /_barq/lookup
check "[$MODE] /_barq/ من الإنترنت ⇒ ليس 200" '[[ "$(code)" != 200 ]]'
# تزوير Barq-Edge من الزائر
httpx alpha.test /cacheable.html -H "'X-Barq-Host: evil.test'" -H "'Barq-Edge: 9'"
check "[$MODE] هيدرات Barq-* من الزائر لا تغيّر النتيجة (لا تسميم)" '[[ "$(hdr X-Barq-Cache)" == HIT ]]'

# ══════════════════════════════════════════════════════════════════════════════
section "4/$MODE) beta.test لم يتغير بايتًا واحدًا أثناء عمل Barq على alpha"
# ══════════════════════════════════════════════════════════════════════════════
httpx beta.test /index.html
NB_RESP="$RESP"
check "[$MODE] beta.test: نفس رمز الحالة" '[[ "$(code)" == "$GB_CODE" ]]'
check "[$MODE] beta.test: الجسم مطابق بايت-ببايت للأساس" '[[ "$(body)" == "$GB_BODY" ]]'
check "[$MODE] beta.test: بلا أي هيدر X-Barq-* أو Barq-*" '! grep -qi "barq" <<< "$(sed -n "1,/^\r\{0,1\}$/p" <<< "$NB_RESP")"'
check "[$MODE] beta.test: X-Raad-Cache ما زال موجودًا (كاش رعد اللحظي يعمل)" \
    '[[ -n "$(sed -n "1,/^\r\{0,1\}$/p" <<< "$NB_RESP" | grep -i "^X-Raad-Cache:")" ]]'
check "[$MODE] beta.test: مجموعة الهيدرات مطابقة للأساس (عدا Date/حالة الكاش)" \
    '[[ "$(cmp_hdrs "$NB_RESP")" == "$(cmp_hdrs "$GOLD_BETA")" ]]'
# كاش رعد اللحظي على beta ما زال يعمل كما اليوم: طلب مكرر بنفس المسار ⇒ HIT من رعد
dex "$SYNC purge" >/dev/null 2>&1
httpx beta.test /index.html; RC1=$(hdr X-Raad-Cache)
httpx beta.test /index.html; RC2=$(hdr X-Raad-Cache)
check "[$MODE] beta.test: كاش رعد اللحظي ما زال يعمل (MISS=$RC1 ثم HIT=$RC2)" \
    '[[ "$RC1" == MISS && "$RC2" == HIT ]]'

# ══════════════════════════════════════════════════════════════════════════════
section "5/$MODE) الملفات الثابتة على دومين Barq: النمط يَعِد، والـ HTTP يُثبت"
# ══════════════════════════════════════════════════════════════════════════════
# الموضع الحرج: في serve/strict يُفترض أن nginx يقرأ الملف من قرص الموقع بنفسه، فلا
# يلمس Apache **ولا يمر على محرك برق**. الشكل وحده لا يُثبت هذا على دومين داخل كتلة
# server خاصة ببرق، فالدليل هنا: دلتا سجل Apache + غياب كل هيدرات برق.
for SF in /exists.png /style.css; do
    adelta alpha.test "$SF"
    SF_CODE=$(code); SF_AD=$AD; SF_VHOST=$(hdr X-Apache-Vhost); SF_BQ=$(sed -n '1,/^\r\{0,1\}$/p' <<< "$RESP" | grep -ci '^X-Barq-')
    case "$MODE" in
      proxy)
        check "[proxy] $SF: 200 عبر Apache كما اليوم (Δسجل=$SF_AD)" \
            '[[ "$SF_CODE" == 200 && $SF_AD -eq 1 && -n "$SF_VHOST" ]]' ;;
      *)
        check "[$MODE] $SF: 200 من قرص الموقع بلا لمس Apache (Δسجل=$SF_AD)" \
            '[[ "$SF_CODE" == 200 && $SF_AD -eq 0 && -z "$SF_VHOST" ]]' ;;
    esac
    check "[$MODE] $SF: ولا هيدر X-Barq-* واحد (لم يمر على المحرك)" '[[ "$SF_BQ" == 0 ]]'
done
check "[$MODE] /exists.png: المحتوى هو الملف الحقيقي" \
    'adelta alpha.test /exists.png; grep -q RAAD-STATIC-EXISTS-ON-DISK <<< "$(body)"'

# ملف ثابت **مفقود**: السلوك حسب النمط — وفي أي نمط لا يصل المحرك
adelta alpha.test /missing-image.png
MS_CODE=$(code); MS_AD=$AD; MS_VHOST=$(hdr X-Apache-Vhost)
MS_BQ=$(sed -n '1,/^\r\{0,1\}$/p' <<< "$RESP" | grep -ci '^X-Barq-')
case "$MODE" in
  proxy|serve)
    check "[$MODE] ملف مفقود يكمل إلى Apache كما اليوم (Δسجل=$MS_AD، رمز $MS_CODE)" \
        '[[ $MS_AD -eq 1 && "$MS_CODE" == 404 && -n "$MS_VHOST" ]]' ;;
  strict)
    check "[strict] ملف مفقود: 404 من Nginx وسجل Apache لم يزد (Δسجل=$MS_AD)" \
        '[[ "$MS_CODE" == 404 && $MS_AD -eq 0 && -z "$MS_VHOST" ]]' ;;
esac
check "[$MODE] ملف مفقود لا يصل محرك برق إطلاقًا (لا هيدر X-Barq-*)" '[[ "$MS_BQ" == 0 ]]'

# ‎.php‎ تحت wp-content/uploads: لا يُنفَّذ ولا يُكاش في أي نمط (wp_hardening مستقل عن النمط)
adelta alpha.test /wp-content/uploads/evil.php
UP_CODE=$(code); UP_AD=$AD
UP_BQ=$(sed -n '1,/^\r\{0,1\}$/p' <<< "$RESP" | grep -ci '^X-Barq-')
check "[$MODE] ‎.php‎ تحت wp-content/uploads: 403 من Nginx (لا تنفيذ)" '[[ "$UP_CODE" == 403 ]]'
check "[$MODE] ولم يصل Apache ولا PHP (Δسجل=$UP_AD)" '[[ $UP_AD -eq 0 ]]'
check "[$MODE] ولا هيدر برق (لا يُكاش ولا يمر على المحرك)" '[[ "$UP_BQ" == 0 ]]'
# والملف الموجود فعلًا تحت uploads/: nginx لا يقدّمه من القرص أبدًا — يذهب إلى Apache/PHP
adelta alpha.test /uploads/shell.php
check "[$MODE] /uploads/shell.php لا يُقدَّم من قرص nginx بل يذهب إلى Apache/PHP (Δسجل=$AD)" \
    '[[ $AD -ge 1 ]]'

# ══════════════════════════════════════════════════════════════════════════════
section "6/$MODE) ACME: ‎/.well-known/acme-challenge‎ يصل Apache ولا يُكاش في برق"
# ══════════════════════════════════════════════════════════════════════════════
# انحراف مقصود عن التصميم الأول: رمز تحقق AutoSSL مُكاش = شهادة لا تُجدَّد. فالموضع
# ‎^~ /.well-known/‎ يسبق كل تعبير نمطي في nginx ويذهب إلى Apache مباشرة في كل نمط.
adelta alpha.test /.well-known/acme-challenge/raad-token
AC1_CODE=$(code); AC1_BODY=$(body); AC1_AD=$AD
AC1_BQ=$(sed -n '1,/^\r\{0,1\}$/p' <<< "$RESP" | grep -ci '^X-Barq-')
adelta alpha.test /.well-known/acme-challenge/raad-token
AC2_AD=$AD
check "[$MODE] ACME: 200 بمحتواه الحقيقي" \
    '[[ "$AC1_CODE" == 200 ]] && grep -q raad-acme-token-value <<< "$AC1_BODY"'
check "[$MODE] ACME وصل Apache فعلًا (Δسجل=$AC1_AD)" '[[ $AC1_AD -ge 1 ]]'
check "[$MODE] ACME لا يحمل أي هيدر برق (لا يُخدم من برق)" '[[ "$AC1_BQ" == 0 ]]'
check "[$MODE] ACME لا يُكاش: الطلب التالي يصل Apache أيضًا (Δسجل=$AC2_AD)" '[[ $AC2_AD -ge 1 ]]'

# ══════════════════════════════════════════════════════════════════════════════
section "7/$MODE) مفتاح الطوارئ و fail-open (سقوط Barq لا يُسقط الموقع)"
# ══════════════════════════════════════════════════════════════════════════════
dbq 'touch /etc/barq/disabled' >/dev/null 2>&1; sleep 1.2
httpx alpha.test /cacheable.html
check "[$MODE] مفتاح الطوارئ: 200 والجسم مطابق للأساس" '[[ "$(code)" == 200 && "$(body)" == "$GA_BODY" ]]'
check "[$MODE] مفتاح الطوارئ: لا HIT (تمرير كامل للمصدر)" '[[ "$(hdr X-Barq-Cache)" != HIT ]]'
adelta alpha.test /exists.png
case "$MODE" in
  proxy) check "[proxy] مفتاح الطوارئ: الملف الثابت كما الأساس (Δسجل=$AD)" '[[ "$(code)" == 200 && $AD -eq 1 ]]' ;;
  *)     check "[$MODE] مفتاح الطوارئ: الملف الثابت ما زال من القرص (Δسجل=$AD)" '[[ "$(code)" == 200 && $AD -eq 0 ]]' ;;
esac
dbq 'rm -f /etc/barq/disabled' >/dev/null 2>&1; sleep 1.2

# على السيرفر Barq يستمع على 127.0.0.1، فسقوط العملية = ECONNREFUSED فوري (لا timeout).
# قتل العملية داخل الحاوية يحاكي ذلك؛ إيقاف الحاوية يحاكي سقوط الشبكة لا سقوط الخدمة.
dbq 'pkill -f barq-engine' >/dev/null 2>&1; sleep 0.5
httpx alpha.test /cacheable.html
FO_CODE=$(code); FO_BODY=$(body)
check "[$MODE] Barq متوقف: الموقع ما زال 200 (Apache احتياطي في upstream)" '[[ "$FO_CODE" == 200 ]]'
check "[$MODE] Barq متوقف: الجسم مطابق للأساس بايت-ببايت" '[[ "$FO_BODY" == "$GA_BODY" ]]'
adelta alpha.test /exists.png
check "[$MODE] Barq متوقف: الملف الثابت ما زال 200 (مساره لا يعتمد على المحرك)" '[[ "$(code)" == 200 ]]'
httpx beta.test /index.html
check "[$MODE] Barq متوقف: beta.test غير متأثر" '[[ "$(code)" == "$GB_CODE" && "$(body)" == "$GB_BODY" ]]'
docker restart raad-barq-engine >/dev/null 2>&1; sleep 4

# ══════════════════════════════════════════════════════════════════════════════
section "8/$MODE) التعطيل يعيد إعداد رعد v2.9.0 لهذا النمط بايت-ببايت"
# ══════════════════════════════════════════════════════════════════════════════
# التعطيل = حذف صف barq_host_alpha.test + إزالة مفاتيح برق من الإعدادات ثم apply —
# فيصبح الإعداد المولَّد هو حرفيًا «رعد v2.9.0 بـ static_files=$MODE وبلا أي إعداد برق».
barq_host alpha.test 0
ws_off "$MODE"
sync apply
must "[$MODE] apply بعد التعطيل نجح" '[[ $SYNC_RC -eq 0 ]]'
check "[$MODE] وبرق لم يعد ساريًا لأي دومين" \
    '! dex "grep -q \"upstream raad_barq\" /etc/nginx/conf.d/raad-barq.conf"'
check "[$MODE] وملفات برق الثلاثة ما زالت مولَّدة (تعليقات فقط — لا تختفي)" \
    'dex "test -f /etc/nginx/raad/proxy_barq.conf -a -f /etc/nginx/raad/locations_barq.conf -a -f /etc/nginx/conf.d/raad-barq.conf"'
LAST_OUT=$(dex "for f in $MANAGED_ALL; do cmp -s $B/\$f /etc/nginx/\$f || echo \"DIFF \$f\"; done" 2>&1)
check "[$MODE] الملفات المُدارة الـ11 مطابقة لأساس هذا النمط بايت-ببايت" '[[ -z "$LAST_OUT" ]]'
apache_graceful
sleep 1
dex "$SYNC purge" >/dev/null 2>&1
httpx alpha.test /cacheable.html
D_RESP="$RESP"
check "[$MODE] بعد التعطيل: نفس رمز الحالة الأساسي" '[[ "$(code)" == "$GA_CODE" ]]'
check "[$MODE] بعد التعطيل: الجسم مطابق بايت-ببايت للأساس" '[[ "$(body)" == "$GA_BODY" ]]'
check "[$MODE] بعد التعطيل: بلا أي هيدر Barq" '! grep -qi "barq" <<< "$(sed -n "1,/^\r\{0,1\}$/p" <<< "$D_RESP")"'
check "[$MODE] بعد التعطيل: مجموعة الهيدرات مطابقة للأساس" \
    '[[ "$(cmp_hdrs "$D_RESP")" == "$(cmp_hdrs "$GOLD_ALPHA")" ]]'
adelta alpha.test /exists.png
check "[$MODE] بعد التعطيل: الملف الثابت يسلك سلوك النمط كما الأساس (Δسجل=$AD)" \
    '[[ "$(code)" == "$GS_CODE" && $AD -eq $GS_AD ]]'

# حذف ملفات برق بيد خارجية: المولّد يُعيد كتابتها في الدورة التالية (ملف مُدار
# لا يجوز أن يغيب)، والملفات المُدارة الـ11 تبقى مطابقة للأساس بايت-ببايت.
dex 'rm -f /etc/nginx/conf.d/raad-barq.conf /etc/nginx/raad/locations_barq.conf /etc/nginx/raad/proxy_barq.conf' >/dev/null 2>&1
sync apply
check "[$MODE] apply بعد الإزالة نجح" '[[ $SYNC_RC -eq 0 ]]'
check "[$MODE] والمولّد أعاد كتابة ملفات برق المحذوفة (المقارنة البايتية رأت الغياب)" \
    'dex "test -f /etc/nginx/raad/proxy_barq.conf -a -f /etc/nginx/raad/locations_barq.conf -a -f /etc/nginx/conf.d/raad-barq.conf"'
LAST_OUT=$(dex "for f in $MANAGED_ALL; do cmp -s $B/\$f /etc/nginx/\$f || echo \"DIFF \$f\"; done" 2>&1)
check "[$MODE] الملفات المُدارة الـ11 مطابقة للأساس بايت-ببايت بعد الإزالة" '[[ -z "$LAST_OUT" ]]'
httpx alpha.test /cacheable.html
check "[$MODE] بعد الإزالة: alpha.test مطابق للأساس" '[[ "$(code)" == "$GA_CODE" && "$(body)" == "$GA_BODY" ]]'

done   # MODE

# بقية الإثبات (HTTPS وإشارات PHP) لا تتعلق بـ static_files: تجري مرة واحدة على
# النمط الافتراضي proxy — وهو ما تُثبته الأقسام أعلاه أنه مطابق للأساس تمامًا.
ws_on proxy

# ══════════════════════════════════════════════════════════════════════════════
section "9) HTTPS/SNI: دومين Barq عبر 443 (TLS يبقى في Nginx)"
# ══════════════════════════════════════════════════════════════════════════════
barq_host alpha.test 1
sync apply
apache_graceful
sleep 1
must "nginx -t سليم (مسار HTTPS)" 'dex "nginx -t" >/dev/null 2>&1'
S1=$(dcli "curl -sk -i --max-time 10 --resolve 'alpha.test:443:${NGX}' 'https://alpha.test/cacheable.html'" 2>&1)
sleep 0.4
S2=$(dcli "curl -sk -i --max-time 10 --resolve 'alpha.test:443:${NGX}' 'https://alpha.test/cacheable.html'" 2>&1)
check "HTTPS على دومين Barq: 200" '[[ "$(head -1 <<< "$S1" | awk "{print \$2}")" == 200 ]]'
check "HTTPS: الطلب الثاني HIT من Barq" 'grep -qi "^X-Barq-Cache: *HIT" <<< "$S2"'
SB=$(dcli "curl -sk -i --max-time 10 --resolve 'beta.test:443:${NGX}' 'https://beta.test/index.html'" 2>&1)
check "HTTPS: beta.test غير متأثر وبلا هيدر Barq" \
    '[[ "$(head -1 <<< "$SB" | awk "{print \$2}")" == 200 ]] && ! grep -qi "barq" <<< "$(sed -n "1,/^\r\{0,1\}\$/p" <<< "$SB")"'

# ══════════════════════════════════════════════════════════════════════════════
section "10) BARQ_EDGE و BARQ_INTERNAL يصلان PHP متغيّرَي بيئة — لا هيدرَي HTTP"
# ══════════════════════════════════════════════════════════════════════════════
# المشكلة: على cPanel المصدر Apache يُطلب عبر HTTP، فإشارتا ADR-007 لا تعبران إلا هيدرات،
# وPHP يراها HTTP_BARQ_*. قبولها بهذا الشكل تصعيد صلاحية (أي زائر على أي دومين يفتح
# /_barq/frag/). الحل: **Apache** يترجم الهيدر إلى متغيّر بيئة، بشرط سرّ مشترك يحمله الهيدر
# قيمةً — فلا حاجة إلى «و» منطقية في mod_setenvif (لا يملكها) ولا إلى mod_rewrite.
# الأثر الأهم: بلا BARQ_EDGE لا ترسل Nasaq Cache وسومًا، فلا إبطال بالوسوم على cPanel.

# probe host path → EDGE=… / INTERNAL=… / KEYS=…
probe() { local h="$1" p="$2"; shift 2; PRB=$(dcli "curl -s --max-time 10 -H 'Host: ${h}' $* 'http://${NGX}${p}?rn=$((++REQ_N))'" 2>&1); }
# طلب مباشر إلى Apache بلا nginx ولا محرك: يختبر توجيهات Apache وحدها
probe_apache() { local h="$1" p="$2"; shift 2; PRB=$(dcli "curl -s --max-time 10 -H 'Host: ${h}' $* 'http://10.77.0.10:8080${p}?rn=$((++REQ_N))'" 2>&1); }
pv() { grep "^$1=" <<< "$PRB" | head -1 | cut -d= -f2-; }

must "المِسبار يعمل ويستعمل الـ SDK الحقيقي (php-sdk/src/Barq.php)" \
    'probe alpha.test /barq-probe/env.php; [[ -n "$(pv EDGE)" ]]'

# ── 10/أ) بلا ملف رعد: العطب كما كان ───────────────────────────────────────────
# نحذف ملفَي الدومين بيد خارجية (محاكاة الحالة قبل الموديول، وهي نفسها حالة
# «ملف اختفى» التي يجب أن تكشفها المقارنة البايتية في الدورة التالية).
AP_STD="$WORK/userdata/std/2_4/alpha/alpha.test/barq.conf"
AP_SSL="$WORK/userdata/ssl/2_4/alpha/alpha.test/barq.conf"
must "الموديول كتب ملفَي Apache للدومين المفعَّل (std + ssl)" '[[ -f "$AP_STD" && -f "$AP_SSL" ]]'
check "بصلاحية 0600 (يحمل السرّ المشترك)" '[[ "$(stat -c %a "$AP_STD")" == 600 ]]'
# الملف 0600 root:root فيُقرأ من داخل الحاوية (root) لا من المضيف
UD_C=/etc/apache2/conf.d/userdata
check "وبالسرّ نفسه الذي يحمله المحرك" \
    'dex "grep -q \"\\^${BARQ_TEST_SECRET}\\\\\\$\" $UD_C/std/2_4/alpha/alpha.test/barq.conf"'
check "والملفان متطابقان بايت-ببايت" \
    'dex "cmp -s $UD_C/std/2_4/alpha/alpha.test/barq.conf $UD_C/ssl/2_4/alpha/alpha.test/barq.conf"'
check "ولا ملف Apache لـ beta.test (الدومين غير المفعَّل)" \
    '[[ ! -f "$WORK/userdata/std/2_4/beta/beta.test/barq.conf" ]]'

rm -f "$AP_STD" "$AP_SSL"
apache_graceful
check "بلا ملف Apache: PHP لا يرى BARQ_EDGE (وهذا سبب انهيار الوسوم على cPanel)" \
    'probe alpha.test /barq-probe/env.php; [[ "$(pv EDGE)" == 0 ]]'
check "بلا ملف Apache: الهيدر الخام وصل PHP باسم HTTP_BARQ_* (غير مقبول من الـ SDK)" \
    '[[ "$(pv KEYS)" == *HTTP_BARQ_PROOF* && "$(pv INTERNAL)" == 0 ]]'

# ── 10/ب) الموديول يُعيد كتابة الملفين من المولّد نفسه ─────────────────────────
# هذا هو جوهر درس v2.7.2: غياب الملف يجب أن تراه المقارنة البايتية فيُعاد كتابته.
sync apply
must "apply أعاد كتابة ملفَي Apache المحذوفين (المقارنة البايتية رأت الغياب)" \
    '[[ -f "$AP_STD" && -f "$AP_SSL" ]]'
must "Apache يقبل الإعداد بعد إضافة ملف الدومين" 'dapa "httpd -t" >/dev/null 2>&1'
apache_graceful
must "mod_setenvif و mod_headers محمَّلان (شرط الآلية)" \
    'LAST_OUT=$(dapa "httpd -M" 2>&1); grep -q setenvif_module <<< "$LAST_OUT" && grep -q headers_module <<< "$LAST_OUT"'

# ── 10/ج) المطلوب: PHP يرى متغيّر بيئة حقيقيًا على دومين Barq ───────────────────
probe alpha.test /barq-probe/env.php
check "PHP على دومين Barq يرى BARQ_EDGE = 1 (إصدار العقد) عبر الـ SDK" '[[ "$(pv EDGE)" == 1 ]]'
check "متغيّر بيئة حقيقي لا هيدر: KEYS فيها BARQ_EDGE بلا بادئة HTTP_" \
    '[[ "$(pv KEYS)" == *BARQ_EDGE=1* ]]'
check "السرّ نفسه لا يصل التطبيق (RequestHeader unset يمحوه قبل بناء \$_SERVER)" \
    '! grep -q "HTTP_BARQ_PROOF" <<< "$PRB"'
check "طلب زائر عادي لا يحمل BARQ_INTERNAL (الامتياز لا يُمنح مع الكشف)" '[[ "$(pv INTERNAL)" == 0 ]]'

# إعادة التوجيه الداخلية (قاعدة ووردبريس في .htaccess): Apache يسبق الاسم بـ REDIRECT_
probe alpha.test /barq-probe/wp/anything
check "بعد إعادة توجيه ‎.htaccess‎ الداخلية: الـ SDK ما زال يرى الإشارة (REDIRECT_BARQ_EDGE)" \
    '[[ "$(pv EDGE)" == 1 ]]'
check "والاسم فعلًا مسبوق بـ REDIRECT_ (لهذا قشّرها الـ SDK)" \
    '[[ "$(pv KEYS)" == *REDIRECT_BARQ_EDGE=1* ]]'

# ── 10/د) التزوير من زائر ───────────────────────────────────────────────────────
probe alpha.test /barq-probe/env.php -H "'Barq-Proof: $BARQ_TEST_SECRET'" -H "'Barq-Internal: $BARQ_TEST_SECRET'"
check "زائر يرسل السرّ الصحيح إلى دومين Barq: لا يمنح BARQ_INTERNAL (المحرك محا هيدره)" \
    '[[ "$(pv INTERNAL)" == 0 ]]'
probe alpha.test /barq-probe/env.php -H "'Barq-Internal: 1'" -H "'BARQ_INTERNAL: 1'" -H "'X-Barq-Internal: 1'"
check "زائر يرسل Barq-Internal بصيغها الثلاث: لا يمنح BARQ_INTERNAL" '[[ "$(pv INTERNAL)" == 0 ]]'
check "وBARQ_EDGE يبقى 1 (الكشف من المحرك لا من الزائر)" '[[ "$(pv EDGE)" == 1 ]]'

# الدومين غير المفعَّل: nginx يمرره إلى Apache مباشرةً، فهيدر الزائر يصل كما هو — وهنا
# بالضبط يقع التصعيد لو قبل الـ SDK هيدر HTTP_*.
probe beta.test /barq-probe/env.php -H "'Barq-Proof: $BARQ_TEST_SECRET'" -H "'Barq-Internal: $BARQ_TEST_SECRET'"
check "دومين غير مفعَّل: هيدر الزائر وصل Apache فعلًا (HTTP_BARQ_INTERNAL موجود)" \
    '[[ "$(pv KEYS)" == *HTTP_BARQ_INTERNAL* ]]'
check "ومع ذلك لا BARQ_EDGE ولا BARQ_INTERNAL (لا ملف include لهذا الدومين)" \
    '[[ "$(pv EDGE)" == 0 && "$(pv INTERNAL)" == 0 ]]'

# ── 10/هـ) توجيهات Apache وحدها: مباشرةً إلى المصدر بلا nginx ولا محرك ──────────
probe_apache alpha.test /barq-probe/env.php -H "'Barq-Proof: $BARQ_TEST_SECRET'"
check "Apache بالسرّ الصحيح: BARQ_EDGE = 1" '[[ "$(pv EDGE)" == 1 ]]'
probe_apache alpha.test /barq-probe/env.php -H "'Barq-Proof: ${BARQ_TEST_SECRET}x'"
check "Apache بسرّ خاطئ: لا BARQ_EDGE (fail closed للامتياز، والمطابقة مثبَّتة الطرفين)" \
    '[[ "$(pv EDGE)" == 0 ]]'
probe_apache alpha.test /barq-probe/env.php -H "'Barq-Proof: '"
check "Apache بسرّ فارغ: لا BARQ_EDGE" '[[ "$(pv EDGE)" == 0 ]]'
probe_apache alpha.test /barq-probe/env.php -H "'Barq-Internal: $BARQ_TEST_SECRET'"
check "Apache بـ Barq-Internal = السرّ: BARQ_INTERNAL يُمنح (قناة الأجزاء)" '[[ "$(pv INTERNAL)" == 1 ]]'
probe_apache alpha.test /barq-probe/env.php -H "'Barq-Internal: 1'"
check "Apache بـ Barq-Internal = 1 (القيمة التاريخية): لا BARQ_INTERNAL" '[[ "$(pv INTERNAL)" == 0 ]]'

# ── 10/و) الإزالة عند التعطيل: حذف الملف + إعادة تحميل يعيد الحال تمامًا ────────
# التعطيل من الموديول: حذف الصف ثم apply ⇒ barq_apache.sh يحذف الملفين
barq_host alpha.test 0
sync apply
must "التعطيل حذف ملفَي Apache (الفرق بين البيان والموجود)" '[[ ! -f "$AP_STD" && ! -f "$AP_SSL" ]]'
apache_graceful
probe alpha.test /barq-probe/env.php
check "بعد حذف ملف الدومين وإعادة التحميل: لا BARQ_EDGE ولا BARQ_INTERNAL" \
    '[[ "$(pv EDGE)" == 0 && "$(pv INTERNAL)" == 0 ]]'
check "وbeta ما زال غير متأثر" 'probe beta.test /index.html; [[ -n "$PRB" ]]'

summary
exit $(( FAIL > 0 ? 1 : 0 ))
