#!/usr/bin/env bash
# اختبارات تكامل المرحلة 8: واجهة الإدارة والمراقبة (docs/api.md «الإدارة والمراقبة»، ADR-008) على المحرك الحقيقي.
# /stats بالتاريخ وأبطأ المسارات، /pages، /warm، /rules (PUT حيًا وSIGHUP)، /metrics (promtool)، سجل الوصول.
set -uo pipefail

BASE="${BARQ_BASE:-http://localhost:8180}"
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
COMPOSE=(docker compose -f "$ROOT/deploy/docker-compose.yml")
[[ -n "${BARQ_COMPOSE_EXTRA:-}" ]] && COMPOSE+=(-f "$BARQ_COMPOSE_EXTRA")
docker info >/dev/null 2>&1 || COMPOSE=(sudo "${COMPOSE[@]}")
TOKEN="${BARQ_ADMIN_TOKEN:-dev-only-token-0123456789abcdef0123}"

PASS=0 FAIL=0
TMP=$(mktemp -d)
ID=$RANDOM$RANDOM
ORIG_RULES=""
cleanup() {
    # القواعد كما كانت، حتى إن فشل الاختبار في منتصفه
    [[ -n "$ORIG_RULES" ]] && admin /rules -X PUT --data-binary @- <"$TMP/rules.orig" >/dev/null
    rm -rf "$TMP"
}
trap cleanup EXIT
ok()    { PASS=$((PASS + 1)); echo "  ✔ $*"; }
bad()   { FAIL=$((FAIL + 1)); echo "  ✘ $*"; }
check() { if [[ "$2" == "$3" ]]; then ok "$1"; else bad "$1 — المتوقع '$3' والفعلي '$2'"; fi; }

get()   { rm -f "$TMP/b"; : >"$TMP/b"; curl -s -D "$TMP/h" -o "$TMP/b" "$@"; tr -d '\r' <"$TMP/h" >"$TMP/h2"; mv "$TMP/h2" "$TMP/h"; }
hdr()   { grep -i "^$1:" "$TMP/h" | head -1 | cut -d' ' -f2-; }
page()  { echo "$BASE/barq-fixtures/page.php?id=$ID-$1"; }
# واجهة الإدارة من داخل شبكة compose (غير منشورة على المضيف)
admin() { "${COMPOSE[@]}" exec -T wordpress curl -s -H "Authorization: Bearer $TOKEN" "http://engine:7070$1" "${@:2}"; }
admin_code() { "${COMPOSE[@]}" exec -T wordpress curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TOKEN" "http://engine:7070$1" "${@:2}"; }
jnum()  { grep -o "\"$1\":[0-9.]*" | head -1 | cut -d: -f2; }

echo "▸ /stats: التاريخ وأبطأ المسارات"
get "$(page slow)&sleep=300"; sleep 0.3; get "$(page slow)&sleep=300"
check "الصفحة البطيئة HIT بعد MISS" "$(hdr X-Barq-Cache)" "HIT"
STATS=$(admin "/stats?history=1h")
[[ $(jnum pages <<<"$STATS") -ge 1 ]] && ok "pages=$(jnum pages <<<"$STATS")" || bad "pages: $STATS"
[[ $(jnum store_bytes <<<"$STATS") -gt 0 ]] && ok "store_bytes=$(jnum store_bytes <<<"$STATS")" || bad "store_bytes: $STATS"
check "12 نقطة لساعة" "$(grep -o '"t":"' <<<"$STATS" | wc -l | tr -d ' ')" "12"
LAST=$(grep -o '"history":\[[^]]*\]' <<<"$STATS" | grep -o '{[^{}]*}' | tail -1)
[[ $(jnum hits <<<"$LAST") -ge 1 ]] && ok "الخانة الحالية فيها إصابات ($(jnum hits <<<"$LAST"))" || bad "الخانة الحالية: $LAST"
SLOW=$(grep -o '"slowest":\[[^]]*\]' <<<"$STATS")
# كل صفحات الاختبار مسار واحد (page.php)، فالمتوسط يخلط السريع والبطيء: الحد الأقصى يثبت القياس
MAXMS=$(grep -o '"path":"/barq-fixtures/page.php"[^}]*' <<<"$SLOW" | jnum max_ms)
[[ ${MAXMS%.*} -ge 300 ]] 2>/dev/null && ok "أبطأ المسارات: page.php بحد أقصى ${MAXMS}ms (sleep=300)" || bad "slowest: $SLOW"
check "مدى تاريخ غير صالح" "$(admin_code '/stats?history=7d')" "400"

echo "▸ /pages"
get "$(page tagged)&tags=post:$ID,home"; sleep 0.3
RES=$(admin "/pages?tag=post:$ID")
check "بالوسم: صفحة واحدة" "$(jnum total <<<"$RES")" "1"
grep -q "\"uri\":\"/barq-fixtures/page.php?id=$ID-tagged" <<<"$RES" && ok "برابطها" || bad "pages: $RES"
grep -q '"state":"fresh"' <<<"$RES" && ok "state=fresh" || bad "state: $RES"
# المسح بالمسار يتابع المؤشر next: المخزن قد يحمل آلاف صفحات الاختبار على المسار نفسه (100 في الرد)
CURSOR=0 FOUND="" ROUNDS=0
while :; do
    RES=$(admin "/pages?path=/barq-fixtures/*&cursor=$CURSOR")
    grep -q "id=$ID-tagged" <<<"$RES" && { FOUND=1; break; }
    CURSOR=$(grep -o '"next":"[0-9]*"' <<<"$RES" | cut -d'"' -f4)
    ROUNDS=$((ROUNDS + 1))
    [[ -z "$CURSOR" || "$CURSOR" == 0 || $ROUNDS -ge 200 ]] && break
done
[[ -n "$FOUND" ]] && ok "بالمسار /barq-fixtures/* (بعد $ROUNDS متابعة بالمؤشر)" || bad "pages by path: لم توجد بعد $ROUNDS دفعة"
check "بلا tag ولا path → 400" "$(admin_code /pages)" "400"

echo "▸ /warm: أول زائر يأخذ HIT"
WARM_URL="$(page warm)"
RES=$(admin /warm -d "{\"urls\":[\"$WARM_URL\",\"$BASE/wp-admin/\"]}")
check "queued" "$(jnum queued <<<"$RES")" "1"
grep -q 'bypass' <<<"$RES" && ok "wp-admin متروك (bypass)" || bad "warm: $RES"
sleep 1
get "$WARM_URL"
check "أول طلب بعد التسخين HIT" "$(hdr X-Barq-Cache)" "HIT"

echo "▸ /rules: قراءة بلا التوكن، وتعديل حي"
admin /rules >"$TMP/rules.orig"
grep -q 'admin_token: "\*\*\*"' "$TMP/rules.orig" && ok "admin_token مخفي" || bad "GET /rules: $(grep admin_token "$TMP/rules.orig")"
grep -q "$TOKEN" "$TMP/rules.orig" && bad "التوكن ظاهر" || ok "التوكن لا يظهر"
ORIG_RULES=1
NOCACHE="$(page nocache)"
get "$NOCACHE"; sleep 0.3; get "$NOCACHE"
check "قبل التعديل: HIT" "$(hdr X-Barq-Cache)" "HIT"
sed "s#^rules:\$#rules:\n  - match: { path: \"nocache\" }\n    action: bypass#" "$TMP/rules.orig" >"$TMP/rules.new"
RES=$(admin '/rules?dry_run=1' -X PUT --data-binary @- <"$TMP/rules.new")
grep -q '"applied":false' <<<"$RES" && ok "dry_run صالح ولا يطبّق" || bad "dry_run: $RES"
get "$NOCACHE"; check "بعد dry_run ما زال HIT" "$(hdr X-Barq-Cache)" "HIT"
RES=$(admin /rules -X PUT --data-binary @- <"$TMP/rules.new")
grep -q '"applied":true' <<<"$RES" && ok "PUT طُبّق" || bad "PUT: $RES"
get "$NOCACHE"; check "القاعدة الجديدة حيًا: BYPASS" "$(hdr X-Barq-Cache)" "BYPASS"
sed 's/^  workers: .*/  workers: 99/' "$TMP/rules.orig" >"$TMP/rules.bad"
check "حقل يحتاج إعادة تشغيل → 409" "$(admin_code /rules -X PUT --data-binary @- <"$TMP/rules.bad")" "409"
printf 'rules: [\n' >"$TMP/rules.bad"
check "YAML تالف → 422" "$(admin_code /rules -X PUT --data-binary @- <"$TMP/rules.bad")" "422"
get "$NOCACHE"; check "والقواعد الجارية باقية" "$(hdr X-Barq-Cache)" "BYPASS"

echo "▸ حمايات SPEC §12 (تُفعَّل حيًا بـ PUT /rules)"
# أولًا allow_query وحده (بحد المفاتيح الافتراضي)، ثم حد منخفض: مفاتيح الأقسام السابقة في الدقيقة نفسها تُحسب عليه
sed -e "s#^rules:\$#rules:\n  - match: { path: \"^/barq-fixtures/page.php\" }\n    allow_query: [id]#" \
    "$TMP/rules.orig" >"$TMP/rules.aq"
RES=$(admin /rules -X PUT --data-binary @- <"$TMP/rules.aq")
grep -q '"applied":true' <<<"$RES" && ok "allow_query طُبّق حيًا" || bad "PUT: $RES"
AQ="$BASE/barq-fixtures/page.php?id=$ID-aq"
get "$AQ&junk=1"; sleep 0.3
get "$AQ&junk=2&fbclid=x"; check "allow_query: بارامتر عشوائي آخر = نفس المفتاح (HIT)" "$(hdr X-Barq-Cache)" "HIT"
sed -e '/^  max_new_per_minute:/d' \
    -e "s#^  bypass_cookies:\(.*\)\$#  bypass_cookies:\1\n  max_new_per_minute: 5#" "$TMP/rules.aq" >"$TMP/rules.guard"
RES=$(admin /rules -X PUT --data-binary @- <"$TMP/rules.guard")
grep -q '"applied":true' <<<"$RES" && ok "max_new_per_minute: 5 طُبّق حيًا" || bad "PUT: $RES"
BYP=0
for i in $(seq 1 8); do get "$BASE/barq-fixtures/page.php?id=$ID-flood-$i"; [[ "$(hdr X-Barq-Cache)" == BYPASS ]] && BYP=$((BYP + 1)); done
[[ $BYP -ge 3 ]] && ok "حد المفاتيح الجديدة: $BYP من 8 روابط جديدة BYPASS" || bad "لم يعمل الحد ($BYP BYPASS)"
get "$AQ&junk=3"; check "والمخزنة تبقى HIT تحت الحد" "$(hdr X-Barq-Cache)" "HIT"
grep -q '^barq_key_guard_total [1-9]' <<<"$(admin /metrics)" && ok "barq_key_guard_total" || bad "مقياس الحد"
admin /rules -X PUT --data-binary @- <"$TMP/rules.orig" >/dev/null

echo "▸ SIGHUP يعيد قراءة الملف"
admin /rules -X PUT --data-binary @- <"$TMP/rules.orig" >/dev/null
"${COMPOSE[@]}" exec -T engine sh -c "sed -i 's#^rules:\$#rules:\n  - match: { path: \"hupcache\" }\n    action: bypass#' /etc/barq/barq.yaml"
"${COMPOSE[@]}" kill -s HUP engine >/dev/null 2>&1; sleep 0.5
get "$(page hupcache)"; sleep 0.3; get "$(page hupcache)"
check "القاعدة من الملف بعد SIGHUP: BYPASS" "$(hdr X-Barq-Cache)" "BYPASS"
grep -q '"msg":"rules reloaded"' < <("${COMPOSE[@]}" logs engine --since 30s 2>&1) && ok "سُجّل rules reloaded" || bad "لا سجل reload"

echo "▸ /metrics"
admin /metrics >"$TMP/metrics"
grep -q '^barq_requests_total{cache="hit"} [1-9]' "$TMP/metrics" && ok "barq_requests_total" || bad "metrics: $(head -5 "$TMP/metrics")"
grep -q '^barq_upstream_duration_seconds_count [1-9]' "$TMP/metrics" && ok "histogram زمن المصدر" || bad "upstream histogram"
grep -q '^barq_redis_up 1' "$TMP/metrics" && ok "barq_redis_up 1" || bad "redis_up"
if RES=$(docker run --rm -i --entrypoint promtool prom/prometheus:latest check metrics <"$TMP/metrics" 2>&1); then
    ok "promtool check metrics"
else
    bad "promtool: $RES"
fi
check "بلا توكن → 401" "$("${COMPOSE[@]}" exec -T wordpress curl -s -o /dev/null -w '%{http_code}' http://engine:7070/metrics)" "401"

echo "▸ سجل الوصول"
LINE=$("${COMPOSE[@]}" exec -T engine grep -F "id=$ID-" /var/log/barq/access.log 2>/dev/null | tail -1)
[[ -z "$LINE" ]] && LINE=$("${COMPOSE[@]}" exec -T engine tail -n 200 /var/log/barq/access.log | grep '"path":"/barq-fixtures/page.php"' | tail -1)
grep -q '"msg":"access"' <<<"$LINE" && grep -q '"cache":"' <<<"$LINE" && grep -q '"ms":' <<<"$LINE" \
    && ok "سطر JSON لكل طلب: $(grep -o '"cache":"[A-Z-]*"' <<<"$LINE")" || bad "access log: $LINE"

echo
echo "النتيجة: ✔ $PASS  ✘ $FAIL"
[[ $FAIL -eq 0 ]]
