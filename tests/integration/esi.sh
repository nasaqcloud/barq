#!/usr/bin/env bash
# اختبارات تكامل المرحلة 7: الأجزاء الديناميكية (SPEC §7، ADR-006) مع WordPress حقيقي.
# الأجزاء من tests/fixtures/mu-plugins/barq-test-fragments.php، مبنية بـ php-sdk (Barq::esi وBarq::fragmentRequest).
# معيار القبول: جزء يتحدث عند انتهاء مدته والصفحة تبقى HIT بنفس النسخة، وسيناريو 8 في SPEC §11.
set -uo pipefail

BASE="${BARQ_BASE:-http://localhost:8180}"
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
COMPOSE=(docker compose -f "$ROOT/deploy/docker-compose.yml")
[[ -n "${BARQ_COMPOSE_EXTRA:-}" ]] && COMPOSE+=(-f "$BARQ_COMPOSE_EXTRA")
docker info >/dev/null 2>&1 || COMPOSE=(sudo "${COMPOSE[@]}")
ADMIN_PASS="${BARQ_WP_ADMIN_PASSWORD:-barq-dev-admin}"
TOKEN="${BARQ_ADMIN_TOKEN:-dev-only-token-0123456789abcdef0123}"

PASS=0 FAIL=0
TMP=$(mktemp -d)
ID=$RANDOM$RANDOM
trap 'rm -rf "$TMP"' EXIT
ok()    { PASS=$((PASS + 1)); echo "  ✔ $*"; }
bad()   { FAIL=$((FAIL + 1)); echo "  ✘ $*"; }
check() { if [[ "$2" == "$3" ]]; then ok "$1"; else bad "$1 — المتوقع '$3' والفعلي '$2'"; fi; }

get()   { rm -f "$TMP/b"; : >"$TMP/b"; curl -s -D "$TMP/h" -o "$TMP/b" -w '%{time_total}' "$@" >"$TMP/t"; tr -d '\r' <"$TMP/h" >"$TMP/h2"; mv "$TMP/h2" "$TMP/h"; }
hdr()   { grep -i "^$1:" "$TMP/h" | head -1 | cut -d' ' -f2-; }
code()  { head -1 "$TMP/h" | cut -d' ' -f2; }
ms()    { awk '{printf "%d", $1 * 1000}' "$TMP/t"; }
# محتوى جزء من الصفحة المقدَّمة: ما بعد علامة الفتح حتى الإغلاق
frag()  { grep -o "$1\"[^>]*-->[^<]*" "$TMP/b" | head -1 | sed 's/.*-->//'; }
wpcli() { "${COMPOSE[@]}" --profile tools run --rm -T wpcli "$@" 2>/dev/null | tr -d '\r'; }
admin() { "${COMPOSE[@]}" exec -T wordpress curl -s -H "Authorization: Bearer $TOKEN" "http://engine:7070$1" "${@:2}"; }

echo "▸ الإعداد: صفحة بـ 20 جزءًا أحدها بطيء، وصفحة بجزء قيمة مدته 3s"
SETUP=$(wpcli sh -c "
    wp core is-installed || wp core install --url='$BASE' --title=Barq --admin_user=admin \
        --admin_password='$ADMIN_PASS' --admin_email=admin@example.com --skip-email >/dev/null
    wp rewrite structure '/%postname%/' >/dev/null
    wp option update barq_test_value_$ID 1 >/dev/null
    echo \"PAGE=\$(wp post create --post_type=page --post_title='Frags $ID' --post_name=frags-$ID \
        --post_content='[barq_test_frags n=20 slow=7 ms=1000 r=$ID]' --post_status=publish --porcelain)\"
    echo \"VAL=\$(wp post create --post_type=page --post_title='Value $ID' --post_name=value-$ID \
        --post_content='[barq_test_frags n=0 value=1 ttl=3 r=$ID]' --post_status=publish --porcelain)\"
")
PAGE=$(sed -n 's/^PAGE=//p' <<<"$SETUP"); VAL=$(sed -n 's/^VAL=//p' <<<"$SETUP")
[[ -n "$PAGE" && -n "$VAL" ]] && ok "صفحتان $PAGE و$VAL" || { bad "فشل الإعداد: $SETUP"; exit 1; }
PAGE_URL="$BASE/frags-$ID/"
VAL_URL="$BASE/value-$ID/"

echo "▸ الحدود: /_barq/frag/ داخلي فقط"
get "$BASE/_barq/frag/test_echo?i=1"
check "من الإنترنت 404" "$(code)" "404"
get -H 'BARQ_INTERNAL: 1' -H 'Barq-Internal: 1' "$PAGE_URL?probe=$ID"
grep -q -- '-->live-' "$TMP/b" && bad "هيدر HTTP زوّر BARQ_INTERNAL" || ok "هيدر HTTP لا يزوّر BARQ_INTERNAL"

echo "▸ سيناريو 8: 20 جزءًا أحدها بطيء (1s) → الصفحة لا تنتظره"
get "$PAGE_URL"
check "MISS" "$(hdr X-Barq-Cache)" "MISS"
check "الزائر على MISS يرى الأجزاء مولَّدة" "$(grep -o -- '-->gen-[0-9]*' "$TMP/b" | wc -l | tr -d ' ')" "20"
check "بلا ETag لصفحة بأجزاء" "$(hdr ETag)" ""
sleep 0.3
get "$PAGE_URL"
check "HIT" "$(hdr X-Barq-Cache)" "HIT"
[[ $(ms) -lt 400 ]] && ok "وصلت بعد $(ms)ms (مهلة الأجزاء 300ms)" || bad "انتظرت الجزء البطيء: $(ms)ms"
check "19 جزءًا جلبها المحرك" "$(grep -o -- '-->live-[0-9]*' "$TMP/b" | wc -l | tr -d ' ')" "19"
check "والبطيء بمحتواه المولَّد" "$(frag 'test_slow[^"]*')" "gen-7"
sleep 1.2
get "$PAGE_URL"
check "الجلب المتأخر خُزّن: البطيء الآن من المحرك" "$(frag 'test_slow[^"]*')" "live-7"
[[ $(ms) -lt 100 ]] && ok "والصفحة كلها من الكاش ($(ms)ms)" || bad "بطيئة: $(ms)ms"

echo "▸ معيار القبول: الجزء يتحدث عند انتهاء مدته والصفحة تبقى HIT"
get "$VAL_URL"; sleep 0.3; get "$VAL_URL"
check "الصفحة HIT" "$(hdr X-Barq-Cache)" "HIT"
check "الجزء من المحرك" "$(frag 'test_value[^"]*')" "live-1"
AGE0=$(hdr X-Barq-Age)
wpcli wp option update "barq_test_value_$ID" 2 >/dev/null
T0=$(date +%s); SEEN=""; STAYED_HIT=1
while [[ $(( $(date +%s) - T0 )) -lt 10 ]]; do
    get "$VAL_URL"
    [[ "$(hdr X-Barq-Cache)" == "HIT" ]] || STAYED_HIT=0
    if [[ "$(frag 'test_value[^"]*')" == "live-2" ]]; then SEEN=$(( $(date +%s) - T0 )); break; fi
    sleep 0.5
done
[[ -n "$SEEN" ]] && ok "القيمة الجديدة ظهرت بعد ~${SEEN}s (مدة الجزء 3s)" || bad "لم تتحدث خلال 10s ($(frag 'test_value[^"]*'))"
check "الصفحة بقيت HIT طوال الانتظار" "$STAYED_HIT" "1"
[[ $(hdr X-Barq-Age) -ge ${AGE0:-0} ]] && ok "بنفس نسخة الصفحة (العمر $(hdr X-Barq-Age)s لم يُصفَّر)" || bad "أُعيد توليد الصفحة"

echo "▸ purge بوسم الجزء يحدّثه فورًا والصفحة لا تُمس"
wpcli wp option update "barq_test_value_$ID" 3 >/dev/null
RES=$(admin /purge -d "{\"tags\":[\"frag-test:$ID\"]}")
grep -q '"purged_tags":1' <<<"$RES" && ok "purge الوسم frag-test:$ID" || bad "purge: $RES"
T0=$(date +%s); UPDATED=""
while [[ $(( $(date +%s) - T0 )) -lt 3 ]]; do
    get "$VAL_URL"
    if [[ "$(frag 'test_value[^"]*')" == "live-3" ]]; then UPDATED=1; break; fi
    sleep 0.2
done
[[ -n "$UPDATED" ]] && ok "الجزء صار live-3 قبل انتهاء مدته" || bad "لم يتحدث بعد purge ($(frag 'test_value[^"]*'))"
check "والصفحة ما زالت HIT" "$(hdr X-Barq-Cache)" "HIT"

echo "▸ الإحصاءات"
grep -qE '"fragments_fetched":[1-9]' <<<"$(admin /stats)" && ok "fragments_fetched في /stats" || bad "/stats: $(admin /stats)"

echo
echo "النتيجة: ✔ $PASS  ✘ $FAIL"
[[ $FAIL -eq 0 ]]
