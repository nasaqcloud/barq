<?php
// صفحة اختبار لسيناريوهات التكامل (tests/integration). تُركَّب في /var/www/html/barq-fixtures.
// كل رد فريد (uniqid) كي يُميَّز HIT (نفس الجسم) عن MISS (جسم جديد).
declare(strict_types=1);

// عدّاد طلبات المصدر لاختبارات singleflight: ?count=<اسم> يضيف سطرًا لكل تنفيذ PHP
if (isset($_GET['count'])) {
    $name = preg_replace('/[^a-z0-9_-]/i', '', (string) $_GET['count']);
    file_put_contents(sys_get_temp_dir() . "/barq-hits-$name", "1\n", FILE_APPEND | LOCK_EX);
}
// مصدر بطيء (ms) لتتزاحم الطلبات أثناء التوليد
if (isset($_GET['sleep'])) {
    usleep(min((int) $_GET['sleep'], 10000) * 1000);
}
// ?fail_after=<unix ts>: يرد 500 بعد هذه اللحظة — لمحاكاة سقوط المصدر في اختبار stale-if-error
if (isset($_GET['fail_after']) && time() >= (int) $_GET['fail_after']) {
    http_response_code(500);
    echo 'origin down';
    exit;
}
// ?fail=<اسم>: يفشل ما دام /tmp/barq-fail-<اسم> موجودًا في حاوية wordpress — سقوط ثم تعافٍ.
// محتوى الملف "timeout" → نوم أطول من fastcgi_read_timeout للـ fallback (5s)، وإلا 500.
if (isset($_GET['fail'])) {
    $flag = sys_get_temp_dir() . '/barq-fail-' . preg_replace('/[^a-z0-9_-]/i', '', (string) $_GET['fail']);
    if (is_file($flag)) {
        if (trim((string) file_get_contents($flag)) === 'timeout') {
            sleep(7);
        }
        http_response_code(500);
        echo 'origin down';
        exit;
    }
}

$status = (int) ($_GET['status'] ?? 200);
http_response_code($status);
header('Content-Type: text/html; charset=utf-8');

if (isset($_GET['tags'])) {
    header('X-Barq-Tags: ' . preg_replace('/[^a-z0-9:,_-]/i', '', (string) $_GET['tags']));
}
if (isset($_GET['ttl'])) {
    header('X-Barq-TTL: ' . (int) $_GET['ttl']);
}
if (isset($_GET['stale'])) {
    header('X-Barq-Stale: ' . (int) $_GET['stale']);
}
if (isset($_GET['set_cookie'])) {
    setcookie('barq_test', '1');
}
if (isset($_GET['private'])) {
    header('Cache-Control: private');
}

$size = min((int) ($_GET['kb'] ?? 0), 8192);
echo '<!doctype html><html lang="ar"><body><p id="gen">', uniqid('', true), '</p>';
echo '<p>برق — صفحة اختبار</p>';
// إشارة الـ edge للمصدر (ADR-007): fastcgi_param لا هيدر HTTP، فالزائر لا يزوّرها
echo '<p id="edge">', htmlspecialchars((string) ($_SERVER['BARQ_EDGE'] ?? '')), '</p>';
echo str_repeat('<!-- حشو -->', $size * 64);
echo '</body></html>';
