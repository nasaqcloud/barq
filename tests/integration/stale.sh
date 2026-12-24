#!/usr/bin/env bash
# اختبارات تكامل المرحلة 5: stale-if-error عبر nginx (SPEC §5.4، وسيناريو التكامل 5 في §11).
# المصدر يُسقَط بملف علم في حاوية wordpress (page.php?fail=<اسم>) أو بإيقاف php-fpm نفسه.
set -uo pipefail

BASE="${BARQ_BASE:-http://localhost:8180}"
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
COMPOSE=(docker compose -f "$ROOT/deploy/docker-compose.yml")
docker info >/dev/null 2>&1 || COMPOSE=(sudo "${COMPOSE[@]}")
TOKEN="${BARQ_ADMIN_TOKEN:-dev-only-token-0123456789abcdef0123}"

PASS=0 FAIL=0
TMP=$(mktemp -d)
ID=$RANDOM$RANDOM
cleanup() {
    rm -rf "$TMP"
    "${COMPOSE[@]}" exec -T wordpress sh -c "rm -f /tmp/barq-fail-*$ID" >/dev/null 2>&1
    wp_up >/dev/null 2>&1
}
trap cleanup EXIT
ok()    { PASS=$((PASS + 1)); echo "  ✔ $*"; }
bad()   { FAIL=$((FAIL + 1)); echo "  ✘ $*"; }
check() { if [[ "$2" == "$3" ]]; then ok "$1"; else bad "$1 — المتوقع '$3' والفعلي '$2'"; fi; }

get()   { rm -f "$TMP/b"; : >"$TMP/b"; curl -s -D "$TMP/h" -o "$TMP/b" "$@"; tr -d '\r' <"$TMP/h" >"$TMP/h2"; mv "$TMP/h2" "$TMP/h"; }
hdr()   { grep -i "^$1:" "$TMP/h" | head -1 | cut -d' ' -f2-; }
code()  { head -1 "$TMP/h" | cut -d' ' -f2; }
gen()   { grep -ao '<p id="gen">[^<]*' "$TMP/b" | cut -d'>' -f2; }
settle() { sleep 0.3; }
ms()    { echo $(( ($(date +%s%N) - $1) / 1000000 )); }

# العلم: "500" أو "timeout"؛ بلا قيمة = المصدر يعود
fail_on()  { "${COMPOSE[@]}" exec -T wordpress sh -c "echo $2 > /tmp/barq-fail-$1"; }
fail_off() { "${COMPOSE[@]}" exec -T wordpress rm -f "/tmp/barq-fail-$1"; }

# php-fpm عاد: قد يأخذ عنوانًا جديدًا في شبكة compose، وnginx حلّ اسم upstream عند التشغيل → reload
wp_up() {
    "${COMPOSE[@]}" start wordpress >/dev/null 2>&1
    "${COMPOSE[@]}" exec -T openresty openresty -s reload >/dev/null 2>&1
    for _ in $(seq 50); do
        [[ "$(curl -s -o /dev/null -w '%{http_code}' "$BASE/barq-fixtures/page.php?id=up$RANDOM")" == 200 ]] && return 0
        sleep 0.2
    done
    return 1
}

no_internal_headers() {
    local leaked
    leaked=$(grep -iE '^x-barq-(key|lock-token|status|reason|fallback):' "$TMP/h" | tr '\n' ' ')
    [[ -z "$leaked" ]] && ok "$1: لا هيدرات داخلية للزائر" || bad "$1: تسربت: $leaked"
}

# ttl=2 وstale=1: بعد 3.3s الصفحة خارج نافذة stale (MISS) لكن ضمن stale_if_error (يومان افتراضيًا)
PAGE="$BASE/barq-fixtures/page.php?id=e$ID&ttl=2&stale=1&fail=e$ID&tags=se:$ID"

echo "▸ المصدر يرد 500 لصفحة منتهية → STALE-ERROR بالنسخة القديمة"
get "$PAGE"; OLD=$(gen)
check "MISS أول مرة" "$(hdr X-Barq-Cache)" "MISS"
sleep 3.3
fail_on "e$ID" 500
START=$(date +%s%N); get "$PAGE"; T=$(ms "$START")
check "الحالة 200 لا 500" "$(code)" "200"
check "STALE-ERROR" "$(hdr X-Barq-Cache)" "STALE-ERROR"
check "بالمحتوى القديم" "$(gen)" "$OLD"
[[ -n "$(hdr X-Barq-Age)" ]] && ok "X-Barq-Age موجود ($(hdr X-Barq-Age)s)" || bad "X-Barq-Age غائب"
[[ $T -lt 1000 ]] && ok "خلال ${T}ms" || bad "بطيء: ${T}ms"
no_internal_headers "STALE-ERROR"

echo "▸ رمز الـ MISS يُحرَّر عند الـ fallback: لا انتظار lock_wait_ms للطلبات التالية"
START=$(date +%s%N)
for i in $(seq 20); do
    curl -s -o /dev/null -w '%{http_code} ' -D "$TMP/p$i" "$PAGE" >>"$TMP/codes" &
done
wait
T=$(ms "$START")
check "20 طلبًا متزامنًا كلها 200" "$(tr ' ' '\n' <"$TMP/codes" | grep -c '^200$')" "20"
check "وكلها STALE-ERROR" "$(cat "$TMP"/p* | tr -d '\r' | grep -ci '^x-barq-cache: STALE-ERROR$')" "20"
[[ $T -lt 2000 ]] && ok "خلال ${T}ms (أقل من lock_wait_ms)" || bad "انتظروا القفل: ${T}ms"

echo "▸ المصدر يعود → MISS يولّد ويخزن، ثم HIT بالجديد"
fail_off "e$ID"
get "$PAGE"; NEW=$(gen)
check "MISS" "$(hdr X-Barq-Cache)" "MISS"
[[ -n "$NEW" && "$NEW" != "$OLD" ]] && ok "محتوى جديد من المصدر" || bad "المحتوى لم يتجدد: '$NEW'"
settle
get "$PAGE"
check "HIT" "$(hdr X-Barq-Cache)" "HIT"
check "بالجديد" "$(gen)" "$NEW"

echo "▸ المصدر لا يرد (timeout) → STALE-ERROR بعد fastcgi_read_timeout"
SLOW="$BASE/barq-fixtures/page.php?id=s$ID&ttl=1&stale=1&fail=s$ID"
get "$SLOW"; OLD=$(gen); sleep 2.3
fail_on "s$ID" timeout
START=$(date +%s%N); get "$SLOW"; T=$(ms "$START")
check "STALE-ERROR" "$(hdr X-Barq-Cache)" "STALE-ERROR"
check "بالمحتوى القديم" "$(gen)" "$OLD"
[[ $T -ge 4500 && $T -lt 7000 ]] && ok "بعد ${T}ms (مهلة 5s)" || bad "زمن غير متوقع: ${T}ms"
fail_off "s$ID"

echo "▸ ضمن نافذة stale والمصدر ساقط → STALE (التجديد الخلفي يفشل بصمت)"
WIN="$BASE/barq-fixtures/page.php?id=w$ID&ttl=1&stale=60&fail=w$ID"
get "$WIN"; OLD=$(gen); sleep 1.3
fail_on "w$ID" 500
get "$WIN"; check "STALE" "$(hdr X-Barq-Cache)" "STALE"; check "بالقديم" "$(gen)" "$OLD"
settle
get "$WIN"; check "ما زال STALE بعد فشل التجديد" "$(hdr X-Barq-Cache)" "STALE"; check "بالقديم" "$(gen)" "$OLD"
fail_off "w$ID"

echo "▸ لا نسخة احتياطية (purge hard) → خطأ المصدر كما هو"
"${COMPOSE[@]}" exec -T wordpress curl -s -o /dev/null -X POST http://engine:7070/purge \
    -H "Authorization: Bearer $TOKEN" -d "{\"tags\":[\"se:$ID\"],\"mode\":\"hard\"}"
fail_on "e$ID" 500
get "$PAGE"
check "500 من المصدر" "$(code)" "500"
check "X-Barq-Cache: MISS" "$(hdr X-Barq-Cache)" "MISS"
fail_off "e$ID"

echo "▸ سيناريو 5: php-fpm متوقف → STALE-ERROR لصفحة مخزنة، و502 لغير المخزنة"
DOWN="$BASE/barq-fixtures/page.php?id=d$ID&ttl=1&stale=1"
get "$DOWN"; OLD=$(gen); sleep 2.3
"${COMPOSE[@]}" stop wordpress >/dev/null 2>&1
get "$DOWN"
check "المخزنة: 200" "$(code)" "200"
check "المخزنة: STALE-ERROR" "$(hdr X-Barq-Cache)" "STALE-ERROR"
check "المخزنة: بالقديم" "$(gen)" "$OLD"
get "$BASE/barq-fixtures/page.php?id=n$ID"
check "غير المخزنة: 502" "$(code)" "502"
wp_up && ok "php-fpm عاد" || bad "php-fpm لم يعد"
get "$DOWN"
check "بعد العودة: MISS بمحتوى جديد" "$(hdr X-Barq-Cache)" "MISS"

echo
echo "النتيجة: ✔ $PASS  ✘ $FAIL"
[[ $FAIL -eq 0 ]]
