#!/usr/bin/env bash
# سيناريوهات الحمل في SPEC §11 (المرحلة 9) على بيئة compose، بأداة tests/load (وضع steady):
#   1. صفحات مكيّشة متنوعة: حمل ثابت → صفر أخطاء، ونسبة إصابة ≥ 99%، وp99 تحت الحد.
#   2. purge مستمر (10/ثانية على وسوم عشوائية) تحت الحمل → نسبة الإصابة فوق 90%.
#   3. إعادة تشغيل المحرك أثناء الحمل (سيناريو 6) → صفر أخطاء للزوار (الـ edge يمرر للمصدر مؤقتًا).
# «امتلاء التخزين» مختبر في engine/cmd/barq/janitor_test.go (فحص الضغط يعيد الحجم تحت الحد قبل الدورة).
#
# الافتراضي مصغّر لجهاز واحد يشغّل العميل والـ edge والمحرك وRedis معًا. أرقام SPEC المطلقة على سيرفر حقيقي وجهاز حمل
# منفصل: make load-full (5,000 طلب/ثانية، 10 دقائق، p99 < 30ms).
set -uo pipefail

BASE="${BARQ_BASE:-http://localhost:8180}"
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
COMPOSE=(docker compose -f "$ROOT/deploy/docker-compose.yml")
[[ -n "${BARQ_COMPOSE_EXTRA:-}" ]] && COMPOSE+=(-f "$BARQ_COMPOSE_EXTRA")
docker info >/dev/null 2>&1 || COMPOSE=(sudo "${COMPOSE[@]}")
TOKEN="${BARQ_ADMIN_TOKEN:-dev-only-token-0123456789abcdef0123}"

RATE="${BARQ_LOAD_RATE:-300}"          # طلب/ثانية
SECS="${BARQ_LOAD_SECONDS:-20}"        # مدة كل سيناريو
PAGES="${BARQ_LOAD_PAGES:-200}"
WORKERS="${BARQ_LOAD_WORKERS:-64}"
P99_MAX="${BARQ_LOAD_P99_MS:-150}"     # SPEC: 30ms على سيرفر حقيقي؛ هنا كل شيء على الأنوية نفسها
PURGE_PER_SEC=10

PASS=0 FAIL=0
TMP=$(mktemp -d)
ID=$RANDOM$RANDOM
trap 'rm -rf "$TMP"' EXIT
ok()    { PASS=$((PASS + 1)); echo "  ✔ $*"; }
bad()   { FAIL=$((FAIL + 1)); echo "  ✘ $*"; }
check() { if [[ "$2" == "$3" ]]; then ok "$1"; else bad "$1 — المتوقع '$3' والفعلي '$2'"; fi; }
field() { grep -o "\"$1\":[^,}]*" "$TMP/out" | head -1 | cut -d: -f2-; }
ge()    { awk "BEGIN{exit !($1 >= $2)}"; }

(cd "$ROOT/tests/load" && go build -o "$TMP/herd" .) || { echo "load: فشل البناء"; exit 2; }
URL="$BASE/barq-fixtures/page.php?id=$ID-{i}&tags=p$ID-{i}"
steady() { "$TMP/herd" -mode steady -url "$URL" -pages "$PAGES" -rate "$1" -duration "$2" -workers "$WORKERS" >"$TMP/out"; }

echo "▸ التسخين: $PAGES صفحة"
steady 400 "$(( PAGES / 400 + 2 ))s"; sleep 0.5

echo "▸ 1. حمل ثابت: $RATE طلب/ثانية مدة ${SECS}s على $PAGES صفحة مكيّشة"
steady "$RATE" "${SECS}s"; echo "    $(cat "$TMP/out")"
check "صفر أخطاء" "$(field errors)" "0"
check "كلها 200" "$(grep -o '"200":[0-9]*' "$TMP/out" | cut -d: -f2)" "$(field requests)"
ge "$(field hit_ratio)" 0.99 && ok "نسبة الإصابة $(field hit_ratio)" || bad "نسبة الإصابة $(field hit_ratio) < 0.99"
ge "$P99_MAX" "$(field p99_ms)" && ok "p99 $(field p99_ms)ms ≤ ${P99_MAX}ms" || bad "p99 $(field p99_ms)ms > ${P99_MAX}ms"
ge "$(field rps)" "$(( RATE * 9 / 10 ))" && ok "المعدل الفعلي $(field rps) طلب/ثانية" || bad "المعدل الفعلي $(field rps) أقل من 90% من $RATE"

echo "▸ 2. purge مستمر ($PURGE_PER_SEC/ثانية على وسوم عشوائية) تحت الحمل"
N=$(( PURGE_PER_SEC * SECS ))
"${COMPOSE[@]}" exec -T wordpress sh -c "i=0; ok=0; while [ \$i -lt $N ]; do
    t=\$(( (i * 37) % $PAGES ))
    c=\$(curl -s -o /dev/null -w '%{http_code}' -H 'Authorization: Bearer $TOKEN' -d \"{\\\"tags\\\":[\\\"p$ID-\$t\\\"]}\" http://engine:7070/purge)
    [ \"\$c\" = 200 ] && ok=\$((ok + 1)); i=\$((i + 1)); sleep 0.1
done; echo \$ok >/tmp/purges-$ID" &
PURGER=$!
steady "$RATE" "${SECS}s"; echo "    $(cat "$TMP/out")"
wait "$PURGER"
PURGED=$("${COMPOSE[@]}" exec -T wordpress sh -c "cat /tmp/purges-$ID; rm -f /tmp/purges-$ID" | tr -d '\r')
[[ ${PURGED:-0} -ge $(( N * 9 / 10 )) ]] && ok "purge ناجح: $PURGED من $N" || bad "purge: ${PURGED:-0} من $N"
check "صفر أخطاء" "$(field errors)" "0"
ge "$(field hit_ratio)" 0.90 && ok "نسبة الإصابة $(field hit_ratio) ≥ 0.90 (STALE يُعد إصابة)" || bad "نسبة الإصابة $(field hit_ratio) < 0.90"

echo "▸ 3. إعادة تشغيل المحرك أثناء الحمل (سيناريو 6)"
( sleep 4; "${COMPOSE[@]}" restart engine >/dev/null 2>&1 ) &
RESTARTER=$!
steady "$(( RATE / 2 ))" "${SECS}s"; echo "    $(cat "$TMP/out")"
wait "$RESTARTER"
check "صفر أخطاء للزوار" "$(field errors)" "0"
check "كلها 200" "$(grep -o '"200":[0-9]*' "$TMP/out" | cut -d: -f2)" "$(field requests)"
grep -q '"BYPASS":[1-9]' "$TMP/out" && ok "أثناء التوقف: BYPASS إلى المصدر (fail-open)" || ok "إعادة التشغيل أسرع من أن يلحظها طلب"
grep -q '"HIT":[1-9]' "$TMP/out" && ok "والكاش عاد بعدها (HIT)" || bad "لا HIT بعد العودة"

echo
echo "النتيجة: ✔ $PASS  ✘ $FAIL"
[[ $FAIL -eq 0 ]]
