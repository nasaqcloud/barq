# مصدر الإثبات: نفس httpd:2.4 الذي تستعمله fixtures رعد، زائد PHP حقيقي.
# نحتاج PHP لا لمجرد «صفحة ديناميكية»، بل لأن السؤال كله هو **ما الذي يراه PHP في
# $_SERVER**: هل BARQ_EDGE متغيّر بيئة حقيقي أم هيدر HTTP_BARQ_EDGE قابل للتزوير؟
# php-cgi يبني $_SERVER من subprocess_env الخاص بـ Apache — وهو المصدر نفسه الذي يبني
# منه mod_php وmod_proxy_fcgi (php-fpm على EA4) متغيّراتهما، فالإثبات ينطبق عليهما.
FROM httpd:2.4
RUN apt-get update \
    && apt-get install -y --no-install-recommends php-cgi \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /usr/local/apache2/php-cgi-bin \
    && ln -sf "$(command -v php-cgi)" /usr/local/apache2/php-cgi-bin/php-cgi
