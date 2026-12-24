#!/usr/bin/env bash
# اختبار deploy/install.sh على سيرفر Ubuntu 22.04 بـ systemd حقيقي داخل حاوية (tests/install/Dockerfile):
# التثبيت، الصلاحيات، الكاش عبر OpenResty، واجهة الإدارة وPUT /rules تحت ProtectSystem، مفتاح الطوارئ، إعادة التشغيل،
# إعادة تشغيل السكربت بلا أثر (idempotent)، TLS مع التحويلات، ثم الإزالة و--purge.
#   make test-install      (يحتاج Docker يسمح بـ --privileged)
# ما لا يغطيه: خطوة apt لـ OpenResty من openresty.org (الصورة فيها OpenResty مسبقًا، والاختبار بـ --skip-packages).
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
NAME=barq-install-it
IMAGE=barq-install-test
PASS=0 FAIL=0
ok()    { PASS=$((PASS + 1)); echo "  ✔ $*"; }
bad()   { FAIL=$((FAIL + 1)); echo "  ✘ $*"; }
check() { if [[ "$2" == "$3" ]]; then ok "$1"; else bad "$1 — المتوقع '$3' والفعلي '$2'"; fi; }
ex()    { docker exec "$NAME" "$@"; }
sh_in() { docker exec "$NAME" bash -c "$1"; }
cache() { sh_in "curl -s -o /dev/null -D - $* | tr -d '\r' | grep -i '^x-barq-cache:' | cut -d' ' -f2"; }
trap 'docker rm -f "$NAME" >/dev/null 2>&1' EXIT

echo "▸ التحضير: ثنائي المحرك وصورة السيرفر"
make -s -C "$ROOT/engine" build || { echo "فشل بناء المحرك"; exit 1; }
docker build -q -t "$IMAGE" "$ROOT/tests/install" >/dev/null || { echo "فشل بناء الصورة"; exit 1; }
docker rm -f "$NAME" >/dev/null 2>&1
docker run -d --name "$NAME" --privileged --cgroupns=host -v /sys/fs/cgroup:/sys/fs/cgroup:rw \
    --tmpfs /run --tmpfs /run/lock -v "$ROOT":/barq:ro "$IMAGE" >/dev/null
for _ in $(seq 1 30); do [[ "$(ex systemctl is-system-running 2>/dev/null)" =~ ^(running|degraded)$ ]] && break; sleep 1; done
check "systemd يعمل" "$(ex systemctl is-active redis-server php8.1-fpm | sort -u)" "active"

echo "▸ التثبيت الأول"
OUT=$(ex /barq/deploy/install.sh --domain barq.test --skip-packages 2>&1); RC=$?
check "انتهى بنجاح" "$RC" "0"
[[ $RC -eq 0 ]] || echo "$OUT" | tail -15
TOKEN=$(grep -oE '^ +[0-9a-f]{64}$' <<<"$OUT" | tr -d ' ')
[[ ${#TOKEN} -eq 64 ]] && ok "التوكن طُبع مرة (64 حرفًا)" || bad "لا توكن في المخرج"
check "التوكن نفسه في barq.yaml" "$(sh_in "grep -c 'admin_token: \"$TOKEN\"' /etc/barq/barq.yaml")" "1"
check "barq-engine وopenresty يعملان" "$(ex systemctl is-active barq-engine openresty | sort -u)" "active"
check "مفعّلان عند الإقلاع" "$(ex systemctl is-enabled barq-engine openresty | sort -u)" "enabled"

echo "▸ الصلاحيات (SPEC §12)"
check "/run/barq" "$(ex stat -c '%a %U:%G' /run/barq)" "2770 barq:barq"
check "engine.sock" "$(ex stat -c '%a %U:%G' /run/barq/engine.sock)" "660 barq:barq"
check "edge.sock بمجموعة barq" "$(ex stat -c '%G' /run/barq/edge.sock)" "barq"
check "barq.yaml" "$(ex stat -c '%a %U:%G' /etc/barq/barq.yaml)" "640 barq:barq"
check "/var/cache/barq" "$(ex stat -c '%a %U:%G' /var/cache/barq)" "750 barq:barq"
check "عمال OpenResty بـ www-data" "$(sh_in "ps -o user= -C nginx | sort -u | grep -v root")" "www-data"
check "المحرك بـ barq" "$(sh_in "ps -o user= -C barq-engine")" "barq"
check "واجهة الإدارة على 127.0.0.1 فقط" "$(sh_in "ss -Hltn 'sport = :7070' | awk '{print \$4}'")" "127.0.0.1:7070"

echo "▸ الكاش عبر OpenResty"
URL="-H 'Host: barq.test' http://127.0.0.1/?t=$RANDOM"
check "الطلب الأول MISS" "$(cache "$URL")" "MISS"
sleep 0.3
check "الثاني HIT" "$(cache "$URL")" "HIT"
check "PHP يرى BARQ_EDGE=1" "$(sh_in "curl -s -H 'Host: barq.test' http://127.0.0.1/?e=$RANDOM | grep -o 'edge=[0-9]*'")" "edge=1"
check "/_barq/ مغلق من الخارج" "$(sh_in "curl -s -o /dev/null -w '%{http_code}' -H 'Host: barq.test' -X POST http://127.0.0.1/_barq/lookup")" "404"

echo "▸ واجهة الإدارة وPUT /rules تحت ProtectSystem=strict"
AUTH="-H 'Authorization: Bearer $TOKEN'"
check "/stats" "$(sh_in "curl -s -o /dev/null -w '%{http_code}' $AUTH http://127.0.0.1:7070/stats")" "200"
sh_in "curl -s $AUTH http://127.0.0.1:7070/rules >/tmp/rules.yaml"
grep -q '"\*\*\*"' <<<"$(ex cat /tmp/rules.yaml)" && ok "GET /rules يخفي التوكن" || bad "GET /rules"
RES=$(sh_in "sed 's#^rules:\$#rules:\n  - match: { path: \"^/nocache\" }\n    action: bypass#' /tmp/rules.yaml | curl -s $AUTH -X PUT --data-binary @- http://127.0.0.1:7070/rules")
grep -q '"applied":true' <<<"$RES" && ok "PUT /rules كتب /etc/barq/barq.yaml" || bad "PUT /rules: $RES"
check "والملف ما زال للمحرك" "$(ex stat -c '%a %U:%G' /etc/barq/barq.yaml)" "640 barq:barq"
check "القاعدة حيًا" "$(cache "-H 'Host: barq.test' http://127.0.0.1/nocache")" "BYPASS"
check "systemctl reload = SIGHUP" "$(sh_in "systemctl reload barq-engine && sleep 0.3 && grep -c 'rules reloaded' /var/log/barq/engine.log")" "1"

echo "▸ السجلات"
grep -q '"msg":"access"' <<<"$(ex tail -n 3 /var/log/barq/access.log)" && ok "سجل الوصول JSON" || bad "access.log فارغ"
grep -q '"msg":"engine listening"' <<<"$(ex cat /var/log/barq/engine.log)" && ok "سجل المحرك في /var/log/barq/engine.log" || bad "engine.log"
sh_in "logrotate -f /etc/logrotate.d/barq" && [[ -n "$(ex ls /var/log/barq/engine.log.1 2>/dev/null)" ]] \
    && ok "logrotate يدوّر (engine.log.1)" || bad "logrotate"
sleep 0.2; cache "$URL" >/dev/null
[[ $(ex stat -c %s /var/log/barq/access.log) -gt 0 ]] && ok "المحرك يكمل الكتابة بعد التدوير (copytruncate)" || bad "لا كتابة بعد التدوير"

echo "▸ الطوارئ وإعادة التشغيل"
ex touch /etc/barq/disabled; sleep 1.2
check "مع /etc/barq/disabled: كل شيء إلى PHP" "$(cache "$URL")" "BYPASS"
ex rm /etc/barq/disabled; sleep 1.2
check "بعد إزالته: HIT" "$(cache "$URL")" "HIT"
ex systemctl stop barq-engine
check "المحرك متوقف: الموقع يعمل" "$(sh_in "curl -s -o /dev/null -w '%{http_code}' -H 'Host: barq.test' http://127.0.0.1/")" "200"
ex systemctl start barq-engine; sleep 0.5
check "بعد عودته: HIT من Redis" "$(cache "$URL")" "HIT"
ex systemctl restart openresty
check "إعادة تشغيل OpenResty (edge.sock قديم يُحذف)" "$(ex systemctl is-active openresty)" "active"

echo "▸ إعادة تشغيل السكربت بلا أثر"
SUM=$(ex sha256sum /etc/barq/barq.yaml)
PID=$(ex systemctl show -p MainPID --value barq-engine)
OUT=$(ex /barq/deploy/install.sh --domain barq.test --skip-packages 2>&1)
check "barq.yaml كما هو" "$(ex sha256sum /etc/barq/barq.yaml)" "$SUM"
grep -qE '^ +[0-9a-f]{64}$' <<<"$OUT" && bad "طبع توكنًا جديدًا" || ok "لا توكن جديد"
check "المحرك لم يُعد تشغيله (الثنائي نفسه)" "$(ex systemctl show -p MainPID --value barq-engine)" "$PID"

echo "▸ TLS والتحويلات"
ex openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=barq.test -keyout /etc/ssl/barq.key -out /etc/ssl/barq.crt 2>/dev/null
OUT=$(ex /barq/deploy/install.sh --domain barq.test --skip-packages --ssl-cert /etc/ssl/barq.crt --ssl-key /etc/ssl/barq.key \
    --redirect-from www.barq.test 2>&1); RC=$?
check "التثبيت بـ TLS" "$RC" "0"
HTTPS="-k --resolve barq.test:443:127.0.0.1 https://barq.test/?tls=$RANDOM"
check "HTTPS: MISS" "$(cache "$HTTPS")" "MISS"
sleep 0.3
check "HTTPS: HIT" "$(cache "$HTTPS")" "HIT"
check "HTTP ← 301 إلى https" "$(sh_in "curl -s -o /dev/null -w '%{http_code} %{redirect_url}' -H 'Host: barq.test' http://127.0.0.1/a")" "301 https://barq.test/a"
check "www ← 301 إلى الاسم الأساسي" "$(sh_in "curl -sk -o /dev/null -w '%{http_code} %{redirect_url}' --resolve www.barq.test:443:127.0.0.1 https://www.barq.test/b")" "301 https://barq.test/b"
check "HTTP/2" "$(sh_in "curl -sk -o /dev/null -w '%{http_version}' --http2 --resolve barq.test:443:127.0.0.1 https://barq.test/")" "2"

echo "▸ الإزالة"
ex /barq/deploy/install.sh --uninstall >/dev/null 2>&1
check "barq-engine أُزيل" "$(ex systemctl is-active barq-engine 2>/dev/null)" "inactive"
check "وحدته محذوفة" "$(ex test -e /etc/systemd/system/barq-engine.service && echo yes || echo no)" "no"
check "nginx.conf الأصلي عاد" "$(sh_in "grep -c 'barq-edge' /usr/local/openresty/nginx/conf/nginx.conf")" "0"
check "barq.yaml باقٍ بلا --purge" "$(ex test -f /etc/barq/barq.yaml && echo yes || echo no)" "yes"
ex /barq/deploy/install.sh --uninstall --purge >/dev/null 2>&1
check "--purge يحذف /etc/barq" "$(ex test -e /etc/barq && echo yes || echo no)" "no"
check "والمستخدم barq" "$(ex id barq >/dev/null 2>&1 && echo yes || echo no)" "no"
check "ومفاتيح Redis" "$(ex redis-cli --scan --pattern 'barq:*' | wc -l | tr -d ' ')" "0"

echo
echo "النتيجة: ✔ $PASS  ✘ $FAIL"
[[ $FAIL -eq 0 ]]
