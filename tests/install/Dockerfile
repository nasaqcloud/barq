# سيرفر Ubuntu 22.04 للاختبار: OpenResty مثبت مسبقًا (صورته الرسمية؛ مستودع openresty.org قد لا يكون متاحًا من بيئة
# الاختبار)، وsystemd كـ init، وRedis وPHP-FPM كما على سيرفر حقيقي. install.sh يُشغَّل بـ --skip-packages.
FROM openresty/openresty:jammy
RUN rm -f /etc/apt/sources.list.d/*openresty* \
 && apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      systemd systemd-sysv dbus redis-server php8.1-fpm curl ca-certificates openssl logrotate iproute2 procps \
 && rm -rf /var/lib/apt/lists/* \
 && systemctl enable redis-server php8.1-fpm \
 && systemctl mask systemd-logind getty@tty1 console-getty
# موقع PHP بسيط: يرسل وسمًا ويعرض الإشارة BARQ_EDGE
RUN mkdir -p /var/www/html && printf '%s\n' '<?php' \
      'header("X-Barq-Tags: home");' \
      'echo "hello barq ", uniqid("", true), " edge=", $_SERVER["BARQ_EDGE"] ?? "", "\n";' >/var/www/html/index.php
STOPSIGNAL SIGRTMIN+3
ENTRYPOINT []
CMD ["/sbin/init"]
