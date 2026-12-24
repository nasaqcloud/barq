<?php
// ══════════════════════════════════════════════════════════════════════════════
//  ⚠ مُتجاوَز (أُبقي للأثر التاريخي). run.sh صار يشغّل موديول برق في رعد نفسه
//    (modules/barq + مولّد nginx_sync.php) لا هذه الرقعة. لا تعدّلها ولا تعتمد
//    عليها: مصدر الحقيقة الوحيد لكل ملف هو مولّد رعد.
//
//  barq_patch.php — يُنتج، حيًّا، ما سيصدره nginx_sync.php لموديول Barq.
//  التصميم: كتلة server لكل دومين مفعَّل (لا «if»)، و locations.conf الأصلي
//  لا يُمَس إطلاقًا — فالدومينات غير المفعَّلة تبقى مطابقة بايت-ببايت.
//
//  الاستخدام: php barq_patch.php enable <host> <barq_addr> | disable
// ══════════════════════════════════════════════════════════════════════════════
$dir  = '/etc/nginx';
$raad = "$dir/raad";
$mode = $argv[1] ?? 'enable';
$host = $argv[2] ?? 'alpha.test';
$addr = $argv[3] ?? '127.0.0.1:7080';
$apacheHttp = $argv[4] ?? '127.0.0.1:8080';

$barqConf   = "$dir/conf.d/raad-barq.conf";
$locBarq    = "$raad/locations_barq.conf";
$proxyBarq  = "$raad/proxy_barq.conf";

if ($mode === 'disable') {
    // التعطيل = حذف ملفات Barq وإعادة توليد conf.d/raad.conf من المولّد.
    @unlink($barqConf); @unlink($locBarq); @unlink($proxyBarq);
    echo "DISABLED\n";
    exit(0);
}

// ── 1) proxy_barq.conf: نفس هيدرات proxy_common.conf، لكن الوجهة المحرك ──────
$common = file_get_contents("$raad/proxy_common.conf");
if (strpos($common, 'proxy_pass ') === false) { fwrite(STDERR, "no proxy_pass in proxy_common.conf\n"); exit(1); }
$pb = preg_replace(
    '/^proxy_pass\s+\$raad_scheme:\/\/\$raad_backend_ip:\$raad_backend_port;$/m',
    "proxy_pass                   http://raad_barq;\n"
  . "# سقوط Barq يجب أن يُلحظ فورًا لا بعد 10s: المحرك على 127.0.0.1 فالرفض فوري،\n"
  . "# وهذه المهلة تحمي من حالة السقوط الصامت (drop بلا RST).\n"
  . "proxy_connect_timeout        200ms;\n"
  . "proxy_next_upstream          error timeout http_502 http_503 http_504;\n"
  . "proxy_next_upstream_tries    2;\n"
  . "# host مفتاح الكاش من إعداد رعد لا من Host الخام (SPEC §12)\n"
  . "proxy_set_header             X-Barq-Host       \$server_name;\n"
  . "# الزائر لا يزوّر إشارة «Barq أمامك» (ADR-007)\n"
  . "proxy_set_header             Barq-Edge         \"\";\n",
    $common, 1);
if ($pb === $common) { fwrite(STDERR, "proxy_pass replace failed\n"); exit(1); }
// proxy_common.conf فيه proxy_connect_timeout 10s — نحذف الأصلي ونُبقي مهلة Barq القصيرة
$pb = preg_replace('/^proxy_connect_timeout\s+10s;$/m', '', $pb, 1);
file_put_contents($proxyBarq, "# مولَّد لموديول Barq — لا تعدّله\n" . $pb);

// ── 2) locations_barq.conf: نسخة locations.conf بالوجهة المحرك للطلبات الديناميكية ──
$loc = file_get_contents("$raad/locations.conf");
$pair = "    include /etc/nginx/raad/proxy_common.conf;\n    include /etc/nginx/raad/proxy_dynamic.conf;";
$repl = "    include /etc/nginx/raad/proxy_barq.conf;\n    # لا كاش لحظي: Barq هو الكاش لهذا الدومين";
$n = substr_count($loc, $pair);
if ($n === 0) { fwrite(STDERR, "dynamic include pair not found\n"); exit(1); }
$lb = str_replace($pair, $repl, $loc);
// مسارات المحرك الداخلية لا تُقبل من الإنترنت أبدًا (SPEC §12)
$lb = "# مولَّد لموديول Barq — لا تعدّله\nlocation ^~ /_barq/ {\n    return 404;\n}\n\n" . $lb;
file_put_contents($locBarq, $lb);

// ── 3) conf.d/raad-barq.conf: المحرك + Apache احتياطيًا + كتلة HTTP للدومين ──
$aliases = '';
$raadConf = file_get_contents("$dir/conf.d/raad.conf");
if (preg_match('/^\s*server_name\s+(' . preg_quote($host, '/') . '[^;]*);/m', $raadConf, $m)) {
    $aliases = trim($m[1]);
} else { $aliases = $host; }

$out  = "# مولَّد لموديول Barq — لا تعدّله\n";
$out .= "# Apache احتياطي في المجموعة نفسها: سقوط Barq لا يُسقط الموقع (fail-open)\n";
$out .= "upstream raad_barq {\n";
$out .= "    server $addr max_fails=2 fail_timeout=5s;\n";
$out .= "    server $apacheHttp backup;\n";
$out .= "    keepalive 16;\n}\n\n";
$out .= "# HTTP للدومين المفعَّل: server_name صريح يفوز على الخادم الافتراضي (server_name _)\n";
$out .= "server {\n    listen 80;\n    server_name $aliases;\n\n";
$out .= "    set \$raad_scheme       http;\n";
$out .= "    set \$raad_backend_port \$raad_apache_http_port;\n\n";
$out .= "    include /etc/nginx/raad/locations_barq.conf;\n}\n";
file_put_contents($barqConf, $out);

// ── 4) كتلة HTTPS للدومين: سطر include واحد يتغيّر (وهذا ما سيصدره المولّد) ──
$lines = explode("\n", $raadConf);
$depth = 0; $inHost = false; $changed = 0;
foreach ($lines as $i => $l) {
    if (preg_match('/^server\s*\{/', trim($l))) { $depth = 1; $inHost = false; continue; }
    if ($depth > 0) {
        if (preg_match('/^\s*server_name\s+.*\b' . preg_quote($host, '/') . '\b/', $l)
            && strpos($l, 'ssl') === false) { $inHost = true; }
        if ($inHost && trim($l) === 'include /etc/nginx/raad/locations.conf;') {
            $lines[$i] = str_replace('locations.conf', 'locations_barq.conf', $l);
            $changed++;
        }
        if (trim($l) === '}') { $depth = 0; $inHost = false; }
    }
}
if ($changed === 0) { fwrite(STDERR, "no server block matched $host\n"); exit(1); }
file_put_contents("$dir/conf.d/raad.conf", implode("\n", $lines));
echo "ENABLED host=$host aliases=[$aliases] dynamic_blocks=$n server_blocks=$changed\n";
