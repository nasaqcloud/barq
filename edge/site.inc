# مواقع الموقع نفسه — تُضمَّن في الخادم العام وفي خادم التجديد الداخلي.
# الحالة بين مراحل الطلب في متغيرات nginx لا ngx.ctx: تبقى عبر ngx.exec إلى المواقع المسماة.
# root في كتلة server (يختلف بين compose والإنتاج: deploy/templates/site.conf.in)
index index.php;
client_max_body_size 64m;

set $barq_key      "";
set $barq_token    "";
set $barq_cache    "";

# SPEC §12: مسارات المحرك الداخلية لا تُقبل من الإنترنت أبدًا
location ^~ /_barq/ {
    return 404;
}

# قنوات subrequest إلى المحرك — داخلية فقط
location = /_barq_engine/lookup {
    internal;
    proxy_pass http://unix:/run/barq/engine.sock:/_barq/lookup;
    proxy_pass_request_headers off;
    proxy_set_header Content-Type application/json;
    proxy_http_version 1.1;
    # المحرك متوقف → فشل خلال 50ms وتمرير للمصدر (SPEC §13)
    proxy_connect_timeout 50ms;
    proxy_send_timeout    2s;
    # أطول من lock_wait_ms (5s): المنتظر خلف قائد singleflight يبقى معلقًا حتى يُخزَّن الرد
    proxy_read_timeout    7s;
    proxy_buffer_size 16k;
    proxy_buffers 64 128k;
    proxy_max_temp_file_size 0;
}

location = /_barq_engine/fallback {
    internal;
    proxy_pass http://unix:/run/barq/engine.sock:/_barq/fallback;
    proxy_method POST;
    proxy_pass_request_headers off;
    proxy_pass_request_body off;
    # $barq_fb_* لا $barq_key/$barq_token: الـ subrequest يبدأ بمتغيرات جديدة ويعيد تنفيذ
    # set الخادم أعلاه (فيصفّرها)، فتُمرَّر القيم بـ vars إلى متغيرين لا يمسّهما set الخادم
    proxy_set_header X-Barq-Key        $barq_fb_key;
    proxy_set_header X-Barq-Lock-Token $barq_fb_token;
    proxy_set_header Accept-Encoding   $http_accept_encoding;
    proxy_connect_timeout 50ms;
    proxy_read_timeout    2s;
    proxy_buffer_size 16k;
    proxy_buffers 64 128k;
    proxy_max_temp_file_size 0;
}

# الملفات الثابتة تُخدم من Nginx مباشرة ولا تمر على المحرك (SPEC §4.1)
location ~* \.(?:css|js|png|jpe?g|gif|webp|avif|svg|ico|woff2?|ttf)$ {
    try_files $uri =404;
    expires 30d;
    access_log off;
}

location / {
    try_files $uri $uri/ /index.php?$args;
}

location ~ \.php$ {
    try_files $uri =404;
    access_by_lua_block        { require("barq").access() }
    header_filter_by_lua_block { require("barq").header_filter() }
    body_filter_by_lua_block   { require("barq").body_filter() }
    log_by_lua_block           { require("barq").log() }
    include /etc/barq/edge/fastcgi.inc;
}

# MISS توجد له نسخة ضمن stale_if_error: فشل المصدر (5xx/timeout) يُقدّم القديم بدل الخطأ (SPEC §5.4)
location @barq_origin_fallback {
    header_filter_by_lua_block { require("barq").header_filter() }
    body_filter_by_lua_block   { require("barq").body_filter() }
    log_by_lua_block           { require("barq").log() }
    include /etc/barq/edge/fastcgi.inc;
    fastcgi_read_timeout 5s;  # engine.upstream_timeout_ms
    fastcgi_intercept_errors on;
    error_page 500 502 503 504 = @barq_stale_error;
}

location @barq_stale_error {
    # تعريف فقط (ngx.location.capture{vars} يحتاج متغيرًا معرّفًا)؛ قيمها تُضبط للـ subrequest من Lua
    set $barq_fb_key   "";
    set $barq_fb_token "";
    content_by_lua_block { require("barq").stale_error() }
}
