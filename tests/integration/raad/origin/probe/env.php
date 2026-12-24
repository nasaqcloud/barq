<?php
// مِسبار الإثبات: يطبع ما يراه PHP فعلًا من إشارتَي الـ edge، عبر الـ SDK الحقيقي
// (php-sdk/src/Barq.php مضموم :ro) لا بقراءة $_SERVER يدويًا — فما يثبت هنا يثبت للمواقع.
declare(strict_types=1);
require '/barq-sdk/Barq.php';

header('Content-Type: text/plain; charset=UTF-8');
header('Cache-Control: no-store'); // المِسبار لا يُخزَّن، فكل طلب يصل المصدر

// الكشف كما ستفعله Nasaq Cache: إصدار العقد أو 0
echo 'EDGE=', Barq\Barq::edge(), "\n";

// بوابة الأجزاء كما يفعلها الـ SDK بالضبط: نعطيه $_SERVER الحقيقي بمسار جزء
$frag = Barq\Barq::fragmentRequest(['REQUEST_URI' => '/_barq/frag/probe'] + $_SERVER);
echo 'INTERNAL=', $frag === null ? '0' : '1', "\n";

// ما وصل فعلًا، للتشخيص: أي مفتاح فيه BARQ. HTTP_BARQ_* = هيدر خام من العميل.
$keys = [];
foreach ($_SERVER as $k => $v) {
    if (stripos($k, 'BARQ') !== false) {
        $keys[] = $k . '=' . (is_scalar($v) ? (string) $v : '?');
    }
}
sort($keys);
echo 'KEYS=', implode('|', $keys), "\n";
