#!/usr/bin/env bash
# اختبار حمل المرحلة 5 (make load): 1,000 طلب متزامن على صفحة منتهية → طلب PHP واحد (SPEC §11).
# page.php?count=<اسم> يكتب سطرًا لكل تنفيذ PHP في /tmp/barq-hits-<اسم> داخل حاوية wordpress،
# وsleep=300 يُبقي التوليد جاريًا بينما تصل الطلبات كلها.
set -uo pipefail

BASE="${BARQ_BASE:-http://localhost:8180}"
N="${BARQ_HERD_N:-1000}"
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
COMPOSE=(docker compose -f "$ROOT/deploy/docker-compose.yml")
docker info >/dev/null 2>&1 || COMPOSE=(sudo "${COMPOSE[@]}")

PASS=0 FAIL=0
TMP=$(mktemp -d)
ID=$RANDOM$RANDOM
trap 'rm -rf "$TMP"; "${COMPOSE[@]}" exec -T wordpress sh -c "rm -f /tmp/barq-hits-*$ID" >/dev/null 2>&1' EXIT
ok()    { PASS=$((PASS + 1)); echo "  ✔ $*"; }
bad()   { FAIL=$((FAIL + 1)); echo "  ✘ $*"; }
check() { if [[ "$2" == "$3" ]]; then ok "$1"; else bad "$1 — المتوقع '$3' والفعلي '$2'"; fi; }

(cd "$ROOT/tests/load" && go build -o "$TMP/herd" .) || { echo "herd: فشل البناء"; exit 2; }

hits()  { "${COMPOSE[@]}" exec -T wordpress sh -c "cat /tmp/barq-hits-$1 2>/dev/null | wc -l" | tr -d ' \r'; }
reset() { "${COMPOSE[@]}" exec -T wordpress rm -f "/tmp/barq-hits-$1"; }
field() { grep -o "\"$1\":[^,}]*" "$TMP/out" | head -1 | cut -d: -f2-; }
cache() { grep -o "\"$1\":[0-9]*" "$TMP/out" | cut -d: -f2 || true; }

# herd <اسم> <رابط> <قيم X-Barq-Cache المقبولة>
herd() {
    "$TMP/herd" -url "$2" -n "$N" -expect "$3" >"$TMP/out"
    local rc=$?
    echo "    $(cat "$TMP/out")"
    [[ $rc -eq 0 ]] && ok "$N رد 200 بلا أخطاء، وX-Barq-Cache ضمن $3" || bad "ردود فاشلة أو غير متوقعة (rc=$rc)"
    check "كلهم استلموا نفس الجسم" "$(field distinct_bodies)" "1"
}

# حد SPEC المطلق (p99 < 200ms) يُقاس على جهاز حمل منفصل: هنا العميل وnginx والمحرك وRedis على نفس
# الأنوية، فيُقاس مسار STALE نسبةً إلى HIT عادي تحت نفس الدفعة (كلاهما مقدَّم من الكاش).
echo "▸ خط الأساس: $N طلب متزامن على صفحة HIT"
NAME="h$ID"
URL="$BASE/barq-fixtures/page.php?id=$NAME"
curl -s -o /dev/null "$URL"; sleep 0.3
herd "$NAME" "$URL" "HIT"
HIT_P99=$(field p99_ms)

echo "▸ صفحة منتهية ضمن نافذة stale: كلهم STALE فورًا + تجديد خلفي واحد"
NAME="s$ID"
URL="$BASE/barq-fixtures/page.php?id=$NAME&count=$NAME&sleep=300&ttl=1&stale=600"
curl -s -o /dev/null "$URL"; sleep 1.3; reset "$NAME"
herd "$NAME" "$URL" "STALE"
P99=$(field p99_ms)
# الطلبات لا تنتظر المصدر (300ms): زمن STALE بزمن HIT لا بزمن التوليد
awk "BEGIN{exit !($P99 <= $HIT_P99 * 1.5 + 20)}" \
    && ok "p99 ${P99}ms ضمن زمن HIT (${HIT_P99}ms): لا أحد ينتظر المصدر" \
    || bad "p99 ${P99}ms أعلى بكثير من HIT (${HIT_P99}ms)"
echo "    (مرجع SPEC §11: p99 < 200ms على جهاز حمل منفصل)"
sleep 1
check "طلبات PHP" "$(hits "$NAME")" "1"

echo "▸ صفحة منتهية خارج نافذة stale: قائد واحد للمصدر والباقون ينتظرون نتيجته (معيار قبول المرحلة 5)"
NAME="e$ID"
URL="$BASE/barq-fixtures/page.php?id=$NAME&count=$NAME&sleep=300&ttl=1&stale=1"
curl -s -o /dev/null "$URL"; sleep 2.3; reset "$NAME"
herd "$NAME" "$URL" "MISS|HIT"
check "MISS واحد (القائد)" "$(cache MISS)" "1"
sleep 0.5
check "طلبات PHP" "$(hits "$NAME")" "1"

echo "▸ صفحة لم تُخزَّن قط (خبر عاجل جديد)"
NAME="c$ID"
URL="$BASE/barq-fixtures/page.php?id=$NAME&count=$NAME&sleep=300"
herd "$NAME" "$URL" "MISS|HIT"
check "MISS واحد (القائد)" "$(cache MISS)" "1"
sleep 0.5
check "طلبات PHP" "$(hits "$NAME")" "1"

echo
echo "النتيجة: ✔ $PASS  ✘ $FAIL"
[[ $FAIL -eq 0 ]]
