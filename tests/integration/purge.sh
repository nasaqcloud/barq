#!/usr/bin/env bash
# اختبارات تكامل المرحلة 3: الإبطال بالوسوم عبر واجهة الإدارة، من حاوية WordPress كما ستفعل الإضافة.
set -uo pipefail

BASE="${BARQ_BASE:-http://localhost:8180}"
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
COMPOSE=(docker compose -f "$ROOT/deploy/docker-compose.yml")
docker info >/dev/null 2>&1 || COMPOSE=(sudo "${COMPOSE[@]}")
TOKEN="${BARQ_ADMIN_TOKEN:-dev-only-token-0123456789abcdef0123}"

PASS=0 FAIL=0
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
ok()    { PASS=$((PASS + 1)); echo "  ✔ $*"; }
bad()   { FAIL=$((FAIL + 1)); echo "  ✘ $*"; }
check() { if [[ "$2" == "$3" ]]; then ok "$1"; else bad "$1 — المتوقع '$3' والفعلي '$2'"; fi; }

get()   { rm -f "$TMP/b"; : >"$TMP/b"; curl -s -D "$TMP/h" -o "$TMP/b" "$@"; tr -d '\r' <"$TMP/h" >"$TMP/h2"; mv "$TMP/h2" "$TMP/h"; }
hdr()   { grep -i "^$1:" "$TMP/h" | head -1 | cut -d' ' -f2-; }
gen()   { grep -o '<p id="gen">[^<]*' "$TMP/b" | cut -d'>' -f2; }
settle() { sleep 0.3; }

# admin PATH JSON [TOKEN] → رمز الحالة؛ الجسم في $TMP/a
admin() {
    "${COMPOSE[@]}" exec -T wordpress curl -s -o /dev/stdout -w '\n%{http_code}' -X POST "http://engine:7070$1" \
        -H "Authorization: Bearer ${3-$TOKEN}" -H 'Content-Type: application/json' -d "$2" >"$TMP/a"
    tail -1 "$TMP/a"
}

# renewed PATH OLD_GEN LABEL → سيناريو SPEC §11 (1): بعد الإبطال STALE بالقديم فورًا،
# ثم يصل الجديد من التجديد الخلفي كـ HIT
renewed() {
    get "$BASE$1"
    check "$3: STALE فورًا" "$(hdr X-Barq-Cache)" "STALE"
    check "$3: بالمحتوى القديم بلا انتظار" "$(gen)" "$2"
    for _ in $(seq 30); do
        sleep 0.1; get "$BASE$1"
        [[ "$(hdr X-Barq-Cache)" == HIT && "$(gen)" != "$2" ]] && break
    done
    [[ "$(hdr X-Barq-Cache)" == HIT && "$(gen)" != "$2" ]] && ok "$3: جُدِّد خلفيًا → HIT بمحتوى جديد" \
        || bad "$3: لم يُجدَّد (cache=$(hdr X-Barq-Cache))"
}

# cache PATH → يولّد الصفحة ويتأكد أنها HIT، ويطبع بصمتها
cache() {
    get "$BASE$1"; local g; g=$(gen); settle
    get "$BASE$1"
    [[ "$(hdr X-Barq-Cache)" == HIT && "$(gen)" == "$g" ]] || { bad "تعذّر تخزين $1"; return; }
    echo "$g"
}

ID=$RANDOM$RANDOM
ARTICLE="/barq-fixtures/page.php?id=a$ID&tags=post:$ID,home"
HOME_P="/barq-fixtures/page.php?id=h$ID&tags=home"
OTHER="/barq-fixtures/page.php?id=o$ID&tags=post:x$ID"

echo "▸ سيناريو 1: MISS → HIT → purge بالوسم → STALE (القديم فورًا) → HIT بمحتوى جديد"
A1=$(cache "$ARTICLE"); H1=$(cache "$HOME_P"); O1=$(cache "$OTHER")
check "purge بوسم المقال" "$(admin /purge "{\"tags\":[\"post:$ID\"]}")" "200"
renewed "$ARTICLE" "$A1" "المقال"
get "$BASE$HOME_P"; check "الرئيسية (وسم مختلف) بقيت HIT" "$(hdr X-Barq-Cache)" "HIT"
check "بلا تغيير" "$(gen)" "$H1"
get "$BASE$OTHER"; check "مقال غير مرتبط بقي HIT" "$(hdr X-Barq-Cache)" "HIT"

echo "▸ purge بوسم مشترك يسقط كل حامليه"
get "$BASE$ARTICLE"; A2=$(gen)
admin /purge '{"tags":["home"]}' >/dev/null
renewed "$ARTICLE" "$A2" "المقال (يحمل home)"
renewed "$HOME_P" "$H1" "الرئيسية"
get "$BASE$OTHER"; check "غير المرتبط بقي HIT" "$(hdr X-Barq-Cache)" "HIT"

echo "▸ purge/url"
get "$BASE$OTHER"; O1=$(gen)
# المضيف = server_name في الـ edge (localhost)، وبارامترات التتبع تُتجاهل كما في المفتاح
check "purge/url" "$(admin /purge/url "{\"urls\":[\"http://localhost$OTHER&utm_source=x\"]}")" "200"
renewed "$OTHER" "$O1" "الرابط"

echo "▸ purge/all"
get "$BASE$OTHER"; O1=$(gen); get "$BASE$HOME_P"; H1=$(gen)
check "purge/all" "$(admin /purge/all '')" "200"
renewed "$OTHER" "$O1" "كل الصفحات (1)"
renewed "$HOME_P" "$H1" "كل الصفحات (2)"

echo "▸ mode=hard"
settle; cache "$HOME_P" >/dev/null
check "purge hard" "$(admin /purge '{"tags":["home"],"mode":"hard"}')" "200"
grep -q '"deleted":[1-9]' "$TMP/a" && ok "حذف فعلي للصفحات" || bad "hard لم يحذف: $(head -1 "$TMP/a")"

echo "▸ الأمان"
check "توكن خاطئ → 401" "$(admin /purge/all '' wrong-token)" "401"
check "بلا توكن → 401" "$(admin /purge/all '' '')" "401"
check "وسم غير موجود → 200 بلا أثر" "$(admin /purge '{"tags":["never:seen"]}')" "200"
curl -s -m 2 -o /dev/null "http://localhost:7070/health" && bad "منفذ الإدارة منشور على المضيف!" || ok "منفذ الإدارة غير منشور على المضيف"
grep -q 'audit: wide purge' < <("${COMPOSE[@]}" logs engine --since 1m 2>/dev/null) && ok "purge/all وhard في سجل التدقيق" || bad "سجل التدقيق فارغ"

echo
echo "النتيجة: ✔ $PASS  ✘ $FAIL"
[[ $FAIL -eq 0 ]]
