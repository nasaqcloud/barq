<?php
// خادم وهمي لواجهة إدارة المحرك (php -S) لاختبار النقل الحقيقي في BarqTest.
header('Content-Type: application/json');
$auth = $_SERVER['HTTP_AUTHORIZATION'] ?? '';
if ($auth !== 'Bearer good-token') {
    http_response_code(401);
    echo '{"error":"invalid token"}';
    return true;
}
$body = json_decode((string) file_get_contents('php://input'), true);
echo json_encode(['path' => $_SERVER['REQUEST_URI'], 'method' => $_SERVER['REQUEST_METHOD'], 'got' => $body]);
return true;
