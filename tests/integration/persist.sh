#!/usr/bin/env bash
# اختبارات تكامل المرحلة 4: التخزين الدائم (Redis + قرص)، الضغط المسبق، fail-open عند تعطل Redis.
set -uo pipefail

BASE="${BARQ_BASE:-http://localhost:8180}"
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
COMPOSE=(docker compose -f "$ROOT/deploy/docker-compose.yml")
docker info >/dev/null 2>&1 || COMPOSE=(sudo "${COMPOSE[@]}")

PASS=0 FAIL=0
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"; "${COMPOSE[@]}" start redis >/dev/null 2>&1' EXIT
ok()    { PASS=$((PASS + 1)); echo "  ✔ $*"; }
bad()   { FAIL=$((FAIL + 1)); echo "  ✘ $*"; }
check() { if [[ "$2" == "$3" ]]; then ok "$1"; else bad "$1 — المتوقع '$3' والفعلي '$2'"; fi; }

get()   { rm -f "$TMP/b"; : >"$TMP/b"; curl -s -D "$TMP/h" -o "$TMP/b" "$@"; tr -d '\r' <"$TMP/h" >"$TMP/h2"; mv "$TMP/h2" "$TMP/h"; }
hdr()   { grep -i "^$1:" "$TMP/h" | head -1 | cut -d' ' -f2-; }
code()  { head -1 "$TMP/h" | cut -d' ' -f2; }
gen()   { grep -ao '<p id="gen">[^<]*' "$TMP/b" | cut -d'>' -f2; }
settle() { sleep 0.3; }
engine_up() {
    for _ in $(seq 50); do
        grep -q '"store":"ok"' < <("${COMPOSE[@]}" exec -T openresty wget -qO- http://127.0.0.1/_edge/engine-health 2>/dev/null) && return 0
        sleep 0.2
    done
    return 1
}

ID=$RANDOM$RANDOM
# kb=4 → صفحة أكبر من حد الضغط (1KB) فتُخزن بترميزات gzip وbr
PAGE="$BASE/barq-fixtures/page.php?id=p$ID&kb=4"

echo "▸ الضغط المسبق يُختار حسب Accept-Encoding"
get "$PAGE"; FIRST=$(gen); settle
get "$PAGE" -H 'Accept-Encoding: gzip, deflate, br' -o "$TMP/br"
check "br لمن يقبله" "$(hdr Content-Encoding)" "br"
check "HIT" "$(hdr X-Barq-Cache)" "HIT"
check "Vary: Accept-Encoding" "$(hdr Vary)" "Accept-Encoding"
get "$PAGE" -H 'Accept-Encoding: gzip' --compressed
check "gzip لمن لا يقبل br" "$(hdr Content-Encoding)" "gzip"
check "الجسم بعد فك gzip سليم" "$(gen)" "$FIRST"
get "$PAGE"
check "خام بلا Accept-Encoding" "$(hdr Content-Encoding)" ""
check "الجسم الخام سليم" "$(gen)" "$FIRST"
KEY_FILES=$("${COMPOSE[@]}" exec -T engine sh -c 'find /var/cache/barq -type f -newer /etc/barq/barq.yaml | sed "s#.*/##" | sed -E "s/^[0-9a-f]{64}(\.[0-9a-f]{16})?//" | sort | uniq -c' | tr -s ' ')
grep -q ' .gz' <<<"$KEY_FILES" && grep -q ' .br' <<<"$KEY_FILES" && ok "الأجسام على القرص: خام + .gz + .br" || bad "ملفات القرص: $KEY_FILES"
PERMS=$("${COMPOSE[@]}" exec -T engine sh -c 'find /var/cache/barq -type f ! -perm 640 | head -1')
[[ -z "$PERMS" ]] && ok "صلاحيات الملفات 0640" || bad "ملف بصلاحيات خاطئة: $PERMS"

echo "▸ إعادة تشغيل المحرك لا تفقد الكاش (معيار قبول المرحلة 4)"
"${COMPOSE[@]}" restart engine >/dev/null 2>&1
engine_up && ok "المحرك عاد" || bad "المحرك لم يعد"
get "$PAGE"
check "HIT بعد إعادة التشغيل" "$(hdr X-Barq-Cache)" "HIT"
check "بنفس المحتوى" "$(gen)" "$FIRST"

echo "▸ الإبطال يبقى بعد إعادة التشغيل (الأجيال في Redis)"
TOKEN="${BARQ_ADMIN_TOKEN:-dev-only-token-0123456789abcdef0123}"
TAGGED="$BASE/barq-fixtures/page.php?id=t$ID&tags=post:$ID"
get "$TAGGED"; settle
"${COMPOSE[@]}" exec -T wordpress curl -s -o /dev/null -X POST http://engine:7070/purge \
    -H "Authorization: Bearer $TOKEN" -d "{\"tags\":[\"post:$ID\"]}"
"${COMPOSE[@]}" restart engine >/dev/null 2>&1; engine_up
get "$TAGGED"; check "المُبطَل قبل إعادة التشغيل ما زال مُبطَلًا (STALE)" "$(hdr X-Barq-Cache)" "STALE"

echo "▸ Redis معطل → الموقع يعمل (fail-open، سيناريو 7)"
"${COMPOSE[@]}" stop redis >/dev/null 2>&1
START=$(date +%s%N); get "$PAGE"; MS=$(( ($(date +%s%N) - START) / 1000000 ))
check "الصفحة تصل" "$(code)" "200"
check "BYPASS" "$(hdr X-Barq-Cache)" "BYPASS"
[[ $MS -lt 2000 ]] && ok "خلال ${MS}ms" || bad "بطيء بلا Redis: ${MS}ms"
grep -q '"store":"down"' < <("${COMPOSE[@]}" exec -T openresty wget -qO- http://127.0.0.1/_edge/engine-health) \
    && ok "/health يبلّغ store=down" || bad "/health لا يبلّغ تعطل Redis"
grep -q '"store failed"' < <("${COMPOSE[@]}" logs engine --since 30s 2>/dev/null) && ok "الخطأ مسجّل" || bad "الخطأ غير مسجّل"
"${COMPOSE[@]}" start redis >/dev/null 2>&1
engine_up && ok "Redis عاد والمحرك اتصل تلقائيًا" || bad "لم يتعافَ بعد عودة Redis"
get "$PAGE"; check "والكاش يعمل مجددًا" "$(hdr X-Barq-Cache)" "HIT"

echo
echo "النتيجة: ✔ $PASS  ✘ $FAIL"
[[ $FAIL -eq 0 ]]
