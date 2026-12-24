#!/usr/bin/env bash
# deploy/install.sh — تثبيت Barq على سيرفر Ubuntu 22.04/24.04 (SPEC §13، المرحلة 8، ADR-008).
#
#   sudo deploy/install.sh --domain news.example [--root /var/www/html] [--php-fpm /run/php/php8.3-fpm.sock]
#                          [--ssl-cert fullchain.pem --ssl-key privkey.pem] [--redirect-from www.news.example]
#                          [--binary engine/bin/barq-engine] [--redis redis://127.0.0.1:6379/0]
#   sudo deploy/install.sh --uninstall [--purge]
#
# آمن لإعادة التشغيل: يحدّث الثنائي والإعدادات المولّدة، ولا يمس barq.yaml الموجود (ولا توكنه).
# يثبّت OpenResty (مستودعه الرسمي) وRedis إن غابا. لا يثبّت PHP-FPM أو WordPress: الموقع موجود أصلًا.
# «لا تعديل على nginx.conf الأساسي بدون تحديث هذا السكربت» (CONTRIBUTING.md): nginx.conf يُبنى هنا من edge/nginx.conf.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$SCRIPT_DIR/.." && pwd)"

OR_PREFIX=/usr/local/openresty
OR_CONF=$OR_PREFIX/nginx/conf/nginx.conf
OR_BACKUP=$OR_CONF.barq-orig
ETC=/etc/barq
CACHE=/var/cache/barq
LOGS=/var/log/barq
BIN=/usr/local/bin/barq-engine
UNIT=/etc/systemd/system/barq-engine.service
DROPIN=/etc/systemd/system/openresty.service.d/barq.conf
OWN_OR_UNIT=/etc/systemd/system/openresty.service
MARKER="# barq-edge — مولَّد بـ deploy/install.sh"

DOMAIN="" ROOT_DIR=/var/www/html PHP_FPM="" SSL_CERT="" SSL_KEY="" REDIRECTS=() BINARY="" REDIS_URL=""
UNINSTALL=0 PURGE=0 FORCE=0 SKIP_PACKAGES=0

say()  { printf '\033[1;34m▸\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33m!\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[1;31m✘\033[0m %s\n' "$*" >&2; exit 1; }

usage() { sed -n '2,12p' "$0" | sed 's/^# \{0,1\}//'; exit "${1:-0}"; }

while [[ $# -gt 0 ]]; do
    case "$1" in
        --domain)        DOMAIN="${2:?}"; shift 2 ;;
        --root)          ROOT_DIR="${2:?}"; shift 2 ;;
        --php-fpm)       PHP_FPM="${2:?}"; shift 2 ;;
        --ssl-cert)      SSL_CERT="${2:?}"; shift 2 ;;
        --ssl-key)       SSL_KEY="${2:?}"; shift 2 ;;
        --redirect-from) REDIRECTS+=("${2:?}"); shift 2 ;;
        --binary)        BINARY="${2:?}"; shift 2 ;;
        --redis)         REDIS_URL="${2:?}"; shift 2 ;;
        --uninstall)     UNINSTALL=1; shift ;;
        --purge)         PURGE=1; shift ;;
        --force)         FORCE=1; shift ;;
        # للاختبار أو سيرفر بلا إنترنت: OpenResty وRedis مثبتان مسبقًا
        --skip-packages) SKIP_PACKAGES=1; shift ;;
        -h|--help)       usage 0 ;;
        *)               warn "خيار غير معروف: $1"; usage 1 ;;
    esac
done

[[ $EUID -eq 0 ]] || die "يعمل بصلاحيات root (sudo)"
command -v systemctl >/dev/null && [[ -d /run/systemd/system ]] || die "يحتاج systemd"

# ── الإزالة ────────────────────────────────────────────────────────────────
uninstall() {
    say "إيقاف barq-engine وإزالة وحدته"
    systemctl disable --now barq-engine.service 2>/dev/null || true
    rm -f "$UNIT" "$DROPIN" /etc/tmpfiles.d/barq.conf /etc/logrotate.d/barq "$BIN"
    rmdir "$(dirname "$DROPIN")" 2>/dev/null || true
    if [[ -f "$OR_BACKUP" ]]; then
        say "استعادة nginx.conf الأصلي لـ OpenResty"
        mv -f "$OR_BACKUP" "$OR_CONF"
    fi
    rm -rf "$ETC/edge"
    systemctl daemon-reload
    if systemctl is-active --quiet openresty; then
        systemctl restart openresty || warn "OpenResty لم يعد للعمل بإعداده الأصلي: راجع journalctl -u openresty"
    fi
    gpasswd -d www-data barq >/dev/null 2>&1 || true
    if [[ $PURGE -eq 1 ]]; then
        say "حذف الإعدادات والكاش والسجلات والمستخدم barq (--purge)"
        rm -rf "$ETC" "$CACHE" "$LOGS" /run/barq
        userdel barq 2>/dev/null || true
        if command -v redis-cli >/dev/null; then
            redis-cli --scan --pattern 'barq:*' 2>/dev/null | xargs -r -n 500 redis-cli del >/dev/null 2>&1 || true
        fi
    else
        say "أُبقيت $ETC/barq.yaml و$CACHE و$LOGS (احذفها بـ --purge)"
    fi
    say "تمت الإزالة. OpenResty وRedis باقيان كحزم (apt remove openresty redis-server إن لم تعد تحتاجهما)."
}
if [[ $UNINSTALL -eq 1 ]]; then
    uninstall
    exit 0
fi

# ── فحوص قبل أي تغيير ──────────────────────────────────────────────────────
. /etc/os-release
[[ "${ID:-}" == ubuntu && ( "${VERSION_ID:-}" == 22.04 || "${VERSION_ID:-}" == 24.04 ) ]] \
    || { [[ $FORCE -eq 1 ]] && warn "نظام غير مدعوم (${PRETTY_NAME:-?})؛ متابعة بـ --force" || die "Ubuntu 22.04 أو 24.04 فقط (--force للتجاوز)"; }
[[ -n "$DOMAIN" ]] || die "--domain مطلوب (اسم الموقع كما في server_name، ومنه مفتاح الكاش)"
[[ "$DOMAIN" =~ ^[A-Za-z0-9.-]+$ ]] || die "--domain غير صالح: $DOMAIN"
for r in "${REDIRECTS[@]}"; do [[ "$r" =~ ^[A-Za-z0-9.-]+$ ]] || die "--redirect-from غير صالح: $r"; done
[[ -d "$ROOT_DIR" ]] || die "--root غير موجود: $ROOT_DIR"
[[ -z "$SSL_CERT$SSL_KEY" || ( -r "$SSL_CERT" && -r "$SSL_KEY" ) ]] || die "--ssl-cert و--ssl-key معًا وقابلان للقراءة"

if [[ -z "$BINARY" ]]; then
    for c in "$REPO/engine/bin/barq-engine" "$REPO/barq-engine" "$SCRIPT_DIR/barq-engine"; do
        [[ -x "$c" ]] && { BINARY="$c"; break; }
    done
fi
[[ -n "$BINARY" && -x "$BINARY" ]] || die "ثنائي المحرك غير موجود: ابنه بـ (cd engine && make build) أو مرّره بـ --binary"
grep -q $'\x7fELF' < <(head -c 4 "$BINARY") || die "$BINARY ليس ثنائي ELF"

if [[ -z "$PHP_FPM" ]]; then
    PHP_FPM=$(ls -1 /run/php/php*-fpm.sock 2>/dev/null | sort -V | tail -1 || true)
    [[ -n "$PHP_FPM" ]] || die "لم أجد socket لـ PHP-FPM في /run/php؛ مرّره بـ --php-fpm (مسار socket أو host:port)"
fi
if [[ "$PHP_FPM" == /* ]]; then
    [[ -S "$PHP_FPM" ]] || die "ليس socket: $PHP_FPM"
    UPSTREAM="unix:$PHP_FPM"
else
    UPSTREAM="$PHP_FPM"
fi

# المنفذ 80 (و443) لغير OpenResty: Apache أو nginx آخر يعمل على هذا السيرفر
if command -v ss >/dev/null; then
    for port in 80 443; do
        owner=$(ss -Hltnp "sport = :$port" 2>/dev/null | grep -o 'users:(("[^"]*"' | head -1 | cut -d'"' -f2 || true)
        if [[ -n "$owner" && "$owner" != nginx && "$owner" != openresty ]]; then
            [[ $FORCE -eq 1 ]] && warn "المنفذ $port مشغول بـ $owner (--force)" \
                || die "المنفذ $port مشغول بـ $owner. أوقفه أولًا (Barq يستبدل خادم الويب أمام PHP-FPM)، أو --force"
        fi
    done
fi

# ── الحزم ─────────────────────────────────────────────────────────────────
if [[ $SKIP_PACKAGES -eq 0 ]]; then
    export DEBIAN_FRONTEND=noninteractive
    if [[ ! -x $OR_PREFIX/bin/openresty ]]; then
        say "تثبيت OpenResty من مستودعه الرسمي"
        apt-get update -qq
        apt-get install -y -qq --no-install-recommends wget gnupg ca-certificates lsb-release >/dev/null
        wget -qO - https://openresty.org/package/pubkey.gpg | gpg --dearmor --yes -o /usr/share/keyrings/openresty.gpg
        echo "deb [arch=$(dpkg --print-architecture) signed-by=/usr/share/keyrings/openresty.gpg] http://openresty.org/package/ubuntu $(lsb_release -sc) main" \
            >/etc/apt/sources.list.d/openresty.list
        apt-get update -qq
        apt-get install -y -qq openresty >/dev/null
    fi
    if [[ -z "$REDIS_URL" ]] && ! command -v redis-server >/dev/null; then
        say "تثبيت Redis"
        apt-get install -y -qq redis-server >/dev/null
    fi
fi
[[ -x $OR_PREFIX/bin/openresty ]] || die "OpenResty غير مثبت في $OR_PREFIX"
REDIS_URL="${REDIS_URL:-redis://127.0.0.1:6379/0}"

# ── المستخدم والمجلدات ─────────────────────────────────────────────────────
say "المستخدم barq والمجلدات"
id barq >/dev/null 2>&1 || useradd --system --user-group --no-create-home --home-dir "$CACHE" --shell /usr/sbin/nologin barq
id www-data >/dev/null 2>&1 || die "المستخدم www-data غير موجود (عمال OpenResty وPHP-FPM)"
usermod -aG barq www-data  # عمال OpenResty يصلون engine.sock (0660 barq)
install -d -m 0750 -o barq -g barq "$ETC" "$CACHE" "$LOGS"
install -d -m 0755 "$ETC/edge" "$ETC/edge/lua" "$ETC/edge/conf.d"
install -m 0644 "$REPO/deploy/systemd/barq.tmpfiles" /etc/tmpfiles.d/barq.conf
systemd-tmpfiles --create /etc/tmpfiles.d/barq.conf
for f in engine.log access.log; do
    [[ -e "$LOGS/$f" ]] || install -m 0640 -o barq -g barq /dev/null "$LOGS/$f"
done
install -m 0644 "$REPO/deploy/logrotate/barq" /etc/logrotate.d/barq

# ── barq.yaml: يُنشأ مرة واحدة بتوكن عشوائي، ولا يُمس بعدها ────────────────
NEW_TOKEN=""
if [[ ! -f "$ETC/barq.yaml" ]]; then
    say "إنشاء $ETC/barq.yaml بتوكن جديد"
    NEW_TOKEN=$(openssl rand -hex 32 2>/dev/null || od -An -N32 -tx1 /dev/urandom | tr -d ' \n')
    sed -e "s#^\(  admin_token:\).*#\1 \"$NEW_TOKEN\"#" \
        -e "s#^\(  redis:\).*#\1 $REDIS_URL#" \
        -e "s#^\(  socket:\).*#\1 /run/barq/engine.sock#" \
        -e "s#^\(  admin_listen:\).*#\1 127.0.0.1:7070#" \
        -e "s#^\(  edge_socket:\).*#\1 unix:/run/barq/edge.sock#" \
        "$REPO/deploy/barq.yaml" >"$ETC/barq.yaml.new"
    grep -q "admin_token: \"$NEW_TOKEN\"" "$ETC/barq.yaml.new" || die "لم يُكتب التوكن في barq.yaml"
    chown barq:barq "$ETC/barq.yaml.new"
    chmod 0640 "$ETC/barq.yaml.new"
    mv "$ETC/barq.yaml.new" "$ETC/barq.yaml"
else
    say "$ETC/barq.yaml موجود: يبقى كما هو (والتوكن معه)"
fi

# ── الثنائي والوحدة ─────────────────────────────────────────────────────────
ENGINE_CHANGED=0
if ! cmp -s "$BINARY" "$BIN"; then
    say "تثبيت $BIN"
    install -m 0755 "$BINARY" "$BIN.new"
    mv -f "$BIN.new" "$BIN"
    ENGINE_CHANGED=1
fi
if ! cmp -s "$REPO/deploy/systemd/barq-engine.service" "$UNIT"; then
    install -m 0644 "$REPO/deploy/systemd/barq-engine.service" "$UNIT"
    ENGINE_CHANGED=1
fi

# ── الـ edge ────────────────────────────────────────────────────────────────
say "إعداد OpenResty للموقع $DOMAIN"
install -m 0644 "$REPO"/edge/lua/*.lua "$ETC/edge/lua/"
install -m 0644 "$REPO/edge/site.inc" "$REPO/edge/fastcgi.inc" "$ETC/edge/"

LISTEN="    listen 80;"
TLS=""
REDIRECT_BLOCKS=""
if [[ -n "$SSL_CERT" ]]; then
    LISTEN="    listen 443 ssl;
    http2 on;"
    TLS="    ssl_certificate     $SSL_CERT;
    ssl_certificate_key $SSL_KEY;
    ssl_protocols       TLSv1.2 TLSv1.3;
    ssl_session_cache   shared:barq_ssl:10m;
    ssl_session_timeout 1d;"
    # HTTP → HTTPS، مع مسار ACME للتجديد
    REDIRECT_BLOCKS+="
server {
    listen 80;
    server_name $DOMAIN ${REDIRECTS[*]};
    location ^~ /.well-known/acme-challenge/ { root $ROOT_DIR; }
    location / { return 301 https://$DOMAIN\$request_uri; }
}"
fi
if [[ ${#REDIRECTS[@]} -gt 0 ]]; then
    # أسماء بديلة (www مثلًا) تحوّل للاسم الأساسي ولا تصل المحرك: مفتاح واحد للموقع
    REDIRECT_BLOCKS+="
server {
$LISTEN
    server_name ${REDIRECTS[*]};
$TLS
    return 301 \$scheme://$DOMAIN\$request_uri;
}"
fi
# القالب بـ awk لا sed: القيم متعددة الأسطر
awk -v domain="$DOMAIN" -v root="$ROOT_DIR" -v upstream="$UPSTREAM" -v listen="$LISTEN" -v tls="$TLS" \
    -v redirects="$REDIRECT_BLOCKS" '
    { gsub(/@DOMAIN@/, domain); gsub(/@ROOT@/, root); gsub(/@PHP_FPM@/, upstream) }
    /^@LISTEN@$/    { print listen; next }
    /^@TLS@$/       { if (tls != "") print tls; next }
    /^@REDIRECTS@$/ { print redirects; next }
    { print }' "$REPO/deploy/templates/site.conf.in" >"$ETC/edge/conf.d/barq.conf"

# nginx.conf من edge/nginx.conf: عمال www-data (مجموعة barq تصل engine.sock، وwww-data تصل PHP-FPM والملفات)،
# والسجلات إلى /var/log/openresty (OpenResty يعمل daemon تحت systemd فلا stdout)
install -d -m 0755 /var/log/openresty
if [[ -f "$OR_CONF" && ! -f "$OR_BACKUP" ]] && ! grep -qF "$MARKER" "$OR_CONF"; then
    cp -p "$OR_CONF" "$OR_BACKUP"
fi
{
    echo "$MARKER (من edge/nginx.conf)"
    echo "user www-data;"
    sed -e 's#^error_log /dev/stderr#error_log /var/log/openresty/error.log#' \
        -e 's#access_log /dev/stdout#access_log /var/log/openresty/access.log#' "$REPO/edge/nginx.conf"
} >"$OR_CONF.new"
mv -f "$OR_CONF.new" "$OR_CONF"

# وحدة OpenResty: من الحزمة عادةً؛ تثبيت من المصدر أو صورة بلا وحدة ← وحدتنا
if [[ ! -f /lib/systemd/system/openresty.service && ! -f /usr/lib/systemd/system/openresty.service ]]; then
    install -m 0644 "$REPO/deploy/systemd/openresty.service" "$OWN_OR_UNIT"
fi
install -d -m 0755 "$(dirname "$DROPIN")"
install -m 0644 "$REPO/deploy/systemd/openresty-barq.conf" "$DROPIN"
systemctl daemon-reload

# ── التشغيل والتحقق ────────────────────────────────────────────────────────
say "تشغيل barq-engine"
systemctl enable --quiet barq-engine.service
if [[ $ENGINE_CHANGED -eq 1 ]] || ! systemctl is-active --quiet barq-engine; then
    systemctl restart barq-engine.service
fi
for _ in $(seq 1 50); do [[ -S /run/barq/engine.sock ]] && break; sleep 0.1; done
[[ -S /run/barq/engine.sock ]] || die "المحرك لم يفتح /run/barq/engine.sock: journalctl -u barq-engine و$LOGS/engine.log"

say "فحص إعداد OpenResty ثم التشغيل"
$OR_PREFIX/bin/openresty -t -q || die "إعداد OpenResty غير صالح (nginx.conf الأصلي في $OR_BACKUP)"
systemctl enable --quiet openresty.service
if systemctl is-active --quiet openresty; then
    systemctl reload openresty.service
else
    systemctl start openresty.service
fi

HEALTH=$(curl -s --max-time 3 --unix-socket /run/barq/engine.sock http://engine/health || true)
grep -q '"status":"ok"' <<<"$HEALTH" && say "المحرك: $HEALTH" || warn "المحرك يعمل لكن المخزن لا يرد: $HEALTH"
SCHEME=http PORT=80
[[ -n "$SSL_CERT" ]] && SCHEME=https PORT=443
CACHE_HDR=$(curl -sk --max-time 5 -o /dev/null -D - --resolve "$DOMAIN:$PORT:127.0.0.1" "$SCHEME://$DOMAIN/" \
    | tr -d '\r' | grep -i '^x-barq-cache:' || true)
[[ -n "$CACHE_HDR" ]] && say "الموقع عبر Barq: $CACHE_HDR" || warn "لم يظهر X-Barq-Cache على $SCHEME://$DOMAIN/ (curl -I للتحقق)"

echo
say "Barq مثبت."
if [[ -n "$NEW_TOKEN" ]]; then
    echo "   توكن الإدارة (يُطبع هذه المرة فقط، وهو في $ETC/barq.yaml):"
    echo "     $NEW_TOKEN"
    echo "   في Nasaq Cache: عنوان المحرك http://127.0.0.1:7070 وهذا التوكن."
fi
cat <<EOF
   الحالة:        systemctl status barq-engine openresty
   السجلات:       $LOGS/engine.log و$LOGS/access.log
   القواعد:       $ETC/barq.yaml ثم systemctl reload barq-engine (أو PUT /rules)
   الطوارئ:       touch $ETC/disabled  ← كل الطلبات إلى PHP مباشرة بلا إعادة تشغيل (rm للعودة)
   الإزالة:       sudo $0 --uninstall [--purge]
EOF
