#!/usr/bin/env bash
# اختبارات تكامل المرحلة 2: زائر → OpenResty → المحرك → PHP-FPM.
# يتطلب البيئة تعمل: docker compose -f deploy/docker-compose.yml up -d
set -uo pipefail

BASE="${BARQ_BASE:-http://localhost:8180}"
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
COMPOSE=(docker compose -f "$ROOT/deploy/docker-compose.yml")
# docker بلا sudo يحتاج عضوية مجموعة docker في جلسة جديدة
docker info >/dev/null 2>&1 || COMPOSE=(sudo "${COMPOSE[@]}")

PASS=0 FAIL=0
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

ok()   { PASS=$((PASS + 1)); echo "  ✔ $*"; }
bad()  { FAIL=$((FAIL + 1)); echo "  ✘ $*"; }
check() { if [[ "$2" == "$3" ]]; then ok "$1"; else bad "$1 — المتوقع '$3' والفعلي '$2'"; fi; }

# get URL [curl args...] → يكتب الهيدرات في $TMP/h والجسم في $TMP/b
get() { rm -f "$TMP/b"; : >"$TMP/b"; curl -s -D "$TMP/h" -o "$TMP/b" "$@"; tr -d '\r' <"$TMP/h" >"$TMP/h2"; mv "$TMP/h2" "$TMP/h"; }
hdr()  { grep -i "^$1:" "$TMP/h" | head -1 | cut -d' ' -f2-; }
code() { head -1 "$TMP/h" | cut -d' ' -f2; }
gen()  { grep -o '<p id="gen">[^<]*' "$TMP/b" | cut -d'>' -f2; }
# المحرك يخزن من ngx.timer بعد انتهاء الرد — مهلة قصيرة قبل الطلب التالي
settle() { sleep 0.3; }

page() { echo "$BASE/barq-fixtures/page.php?id=$RANDOM$RANDOM&$1"; }

echo "▸ MISS ثم HIT بنفس الجسم"
U=$(page "")
get "$U"; check "الطلب الأول MISS" "$(hdr X-Barq-Cache)" "MISS"; FIRST=$(gen)
settle
get "$U"; check "الطلب الثاني HIT" "$(hdr X-Barq-Cache)" "HIT"
check "HIT يعيد نفس الجسم" "$(gen)" "$FIRST"
check "حالة HIT 200" "$(code)" "200"
check "Content-Type محفوظ" "$(hdr Content-Type)" "text/html; charset=utf-8"
[[ -n "$(hdr X-Barq-Age)" ]] && ok "X-Barq-Age موجود" || bad "X-Barq-Age مفقود"
[[ -z "$(hdr X-Barq-Key)$(hdr X-Barq-Lock-Token)$(hdr X-Barq-Status)" ]] && ok "هيدرات المحرك الداخلية لا تصل للزائر" || bad "تسرّب هيدر داخلي"

echo "▸ ترتيب الاستعلام وبارامترات التتبع لا تغيّر المفتاح"
N=$RANDOM$RANDOM
get "$BASE/barq-fixtures/page.php?a=$N&b=2"; FIRST=$(gen); settle
get "$BASE/barq-fixtures/page.php?b=2&utm_source=fb&a=$N&fbclid=x"
check "نفس الصفحة بترتيب مختلف + utm = HIT" "$(hdr X-Barq-Cache)" "HIT"
check "ونفس الجسم" "$(gen)" "$FIRST"

echo "▸ HEAD وIf-None-Match من الكاش"
get -I "$U"; check "HEAD بعد التخزين HIT" "$(hdr X-Barq-Cache)" "HIT"
ETAG=$(hdr ETag)
get "$U" -H "If-None-Match: $ETAG"; check "If-None-Match مطابق → 304" "$(code)" "304"
[[ ! -s "$TMP/b" ]] && ok "304 بلا جسم" || bad "304 أعاد جسمًا"
check "304 يحمل ETag" "$(hdr ETag)" "$ETAG"

echo "▸ الضغط يتم في الـ edge والجسم المخزن خام"
get "$U" -H 'Accept-Encoding: gzip' --compressed
check "Content-Encoding: gzip للزائر" "$(hdr Content-Encoding)" "gzip"
[[ -n "$(gen)" ]] && ok "الجسم يُفك بشكل صحيح" || bad "الجسم المضغوط تالف"

echo "▸ BYPASS"
get "$U" -H 'Cookie: wordpress_logged_in_abc=admin'
check "زائر مسجّل → BYPASS" "$(hdr X-Barq-Cache)" "BYPASS"
[[ "$(gen)" != "$FIRST" && -n "$(gen)" ]] && ok "المسجّل يرى نسخة حية من المصدر" || bad "المسجّل رأى نسخة مكيّشة"
get -X POST "$U"; check "POST → BYPASS" "$(hdr X-Barq-Cache)" "BYPASS"
get "$U" -H 'Range: bytes=0-10'; check "Range → BYPASS" "$(hdr X-Barq-Cache)" "BYPASS"
get "$BASE/barq-fixtures/page.php?s=gaza&id=$RANDOM"; check "بحث ?s= → BYPASS" "$(hdr X-Barq-Cache)" "BYPASS"

echo "▸ إشارة BARQ_EDGE للمصدر (ADR-007)"
edge() { grep -o '<p id="edge">[^<]*' "$TMP/b" | cut -d'>' -f2; }
get "$(page "")"; check "المصدر يرى BARQ_EDGE=1" "$(edge)" "1"
get "$(page "")" -H 'BARQ_EDGE: 9' -H 'Barq-Edge: 9'; check "هيدر HTTP لا يزوّرها" "$(edge)" "1"

echo "▸ ردود غير قابلة للتخزين"
for q in set_cookie=1 private=1 status=500; do
    U2=$(page "$q"); get "$U2"; settle; get "$U2"
    check "$q لا يُخزَّن (الطلب الثاني MISS)" "$(hdr X-Barq-Cache)" "MISS"
done
U2=$(page "status=404"); get "$U2"; settle; get "$U2"
check "404 يُخزَّن" "$(hdr X-Barq-Cache)" "HIT"
check "404 المخزن يُقدَّم بحالته" "$(code)" "404"

echo "▸ هيدرات المصدر X-Barq-* لا تصل للزائر"
U2=$(page "tags=post:1,home&ttl=120"); get "$U2"
[[ -z "$(hdr X-Barq-Tags)$(hdr X-Barq-TTL)" ]] && ok "X-Barq-Tags/TTL محذوفة" || bad "هيدر المصدر تسرّب للزائر"

echo "▸ جسم أكبر من max_body_mb يمر بلا تخزين"
U2=$(page "kb=6000"); get "$U2"; SIZE=$(stat -c %s "$TMP/b"); settle; get "$U2"
check "الطلب الثاني MISS" "$(hdr X-Barq-Cache)" "MISS"
[[ $SIZE -gt 5000000 ]] && ok "الجسم الكبير وصل كاملًا ($SIZE بايت)" || bad "الجسم الكبير مقطوع ($SIZE)"

echo "▸ الملفات الثابتة ومسارات المحرك"
get "$BASE/wp-includes/css/dashicons.min.css"
check "static بلا X-Barq-Cache" "$(hdr X-Barq-Cache)" ""
check "static 200" "$(code)" "200"
get -X POST "$BASE/_barq/lookup" -d '{}'; check "/_barq/ مغلق من الخارج" "$(code)" "404"
get "$BASE/_barq_engine/lookup"; check "قناة lookup الداخلية مغلقة" "$(code)" "404"
get "$BASE/_edge/engine-health"; check "فحص المحرك مغلق من الخارج" "$(code)" "403"

echo "▸ fail-open: المحرك متوقف → الموقع يعمل"
"${COMPOSE[@]}" stop engine >/dev/null 2>&1
U2=$(page ""); START=$(date +%s%N); get "$U2"; MS=$(( ($(date +%s%N) - START) / 1000000 ))
check "الصفحة تصل بلا المحرك" "$(code)" "200"
check "مع BYPASS" "$(hdr X-Barq-Cache)" "BYPASS"
[[ $MS -lt 1000 ]] && ok "خلال ${MS}ms" || bad "بطيء جدًا بلا المحرك: ${MS}ms"
"${COMPOSE[@]}" start engine >/dev/null 2>&1
for _ in $(seq 30); do
    "${COMPOSE[@]}" exec -T openresty wget -qO- http://127.0.0.1/_edge/engine-health >/dev/null 2>&1 && break
    sleep 0.2
done
U2=$(page ""); get "$U2"; check "بعد عودة المحرك: MISS" "$(hdr X-Barq-Cache)" "MISS"

echo "▸ kill switch"
"${COMPOSE[@]}" exec -T -u root openresty sh -c 'mkdir -p /etc/barq && touch /etc/barq/disabled'
sleep 1.1
U2=$(page ""); get "$U2"; settle; get "$U2"
check "مع /etc/barq/disabled لا كاش" "$(hdr X-Barq-Cache)" "BYPASS"
"${COMPOSE[@]}" exec -T -u root openresty rm -f /etc/barq/disabled
sleep 1.1
get "$U2"; check "بعد إزالته يعود المحرك" "$(hdr X-Barq-Cache)" "MISS"

echo
echo "النتيجة: ✔ $PASS  ✘ $FAIL"
[[ $FAIL -eq 0 ]]
