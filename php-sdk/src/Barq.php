<?php
/**
 * Barq SDK لسكربتات PHP خارج WordPress (منبر وغيره) — نفس دوال الإضافة (SPEC §4.4):
 *
 *   Barq\Barq::configure('http://127.0.0.1:7070', getenv('BARQ_ADMIN_TOKEN'));
 *   Barq\Barq::tags('post:123', 'home');   // قبل الإخراج أو أثناءه: الهيدر يُرسل مع أول بايت
 *   Barq\Barq::ttl(300);
 *   Barq\Barq::purge(['post:123', 'home']); // بعد تعديل المحتوى
 *
 * ملف واحد بلا اعتماديات: يعمل بـ require مباشرة أو عبر autoload من Composer.
 *   echo Barq\Barq::esi('views', ['post_id' => 123], 60, $renderViews); // جزء ديناميكي (المرحلة 7)
 */

declare(strict_types=1);

namespace Barq;

final class Barq
{
    public const MAX_TAGS = 200;
    public const MAX_LEN = 64;
    public const MAX_PURGE_ITEMS = 1000;

    private static string $baseUrl = 'http://127.0.0.1:7070';
    private static string $token = '';
    private static float $timeout = 2.0;
    /** @var null|callable(string, string, array<string, string>, ?string, float): array{status: int, body: string, error: string} */
    private static $transport = null;

    /** @var array<string, true> */
    private static array $tags = [];
    private static ?int $ttl = null;
    private static bool $bypass = false;
    private static bool $callbackRegistered = false;

    /**
     * عنوان واجهة إدارة المحرك (engine.admin_listen) وتوكنها (engine.admin_token).
     * $transport للاختبارات؛ الافتراضي HTTP بـ streams (متاح في كل PHP بلا امتدادات).
     */
    public static function configure(string $baseUrl, string $token, ?callable $transport = null, float $timeout = 2.0): void
    {
        self::$baseUrl = rtrim($baseUrl, '/');
        self::$token = $token;
        self::$transport = $transport;
        self::$timeout = $timeout;
    }

    // ── هيدرات الرد (مصدر → محرك) ──────────────────────────────────────────

    /** وسوم الصفحة الحالية (SPEC §5.1). الوسم غير الصالح يُسقط بصمت كما في المحرك. */
    public static function tags(string ...$tags): void
    {
        foreach ($tags as $tag) {
            $tag = self::sanitizeTag($tag);
            if ($tag !== '') {
                self::$tags[$tag] = true;
            }
        }
        self::registerCallback();
    }

    /** مدة طزاجة هذه الصفحة بالثواني؛ تتجاوز قواعد barq.yaml. */
    public static function ttl(int $seconds): void
    {
        self::$ttl = $seconds > 0 ? $seconds : null;
        self::registerCallback();
    }

    /** لا تخزن هذا الرد (X-Barq-Bypass: 1)، مثل صفحة فيها بيانات شخصية. */
    public static function bypass(): void
    {
        self::$bypass = true;
        self::registerCallback();
    }

    /**
     * الهيدرات التي ستُرسل مع الرد (للاختبار والتشخيص).
     *
     * @return array<string, string>
     */
    public static function headers(): array
    {
        $out = [];
        if (self::$tags) {
            $out['X-Barq-Tags'] = implode(',', array_slice(array_keys(self::$tags), 0, self::MAX_TAGS));
        }
        if (self::$ttl !== null) {
            $out['X-Barq-TTL'] = (string) self::$ttl;
        }
        if (self::$bypass) {
            $out['X-Barq-Bypass'] = '1';
        }
        return $out;
    }

    /** يُستدعى من PHP لحظة إرسال الهيدرات (header_register_callback)، فتكفي الوسوم المضافة أثناء الإخراج المخزَّن. */
    public static function sendHeaders(): void
    {
        foreach (self::headers() as $name => $value) {
            header($name . ': ' . $value);
        }
    }

    private static function registerCallback(): void
    {
        if (!self::$callbackRegistered && PHP_SAPI !== 'cli') {
            // PHP يقبل callback واحدًا فقط؛ سكربت يستخدم header_register_callback بنفسه يستدعي Barq::sendHeaders() منه
            header_register_callback([self::class, 'sendHeaders']);
            self::$callbackRegistered = true;
        }
    }

    // ── إشارتا الـ edge: BARQ_EDGE و BARQ_INTERNAL (ADR-007، ADR-010) ────────
    //
    // الإشارتان **متغيّرا بيئة دائمًا، لا هيدرا HTTP**:
    //   · على OpenResty: `fastcgi_param BARQ_EDGE 1` / `BARQ_INTERNAL 1`.
    //   · على cPanel (ADR-010): المصدر Apache يُطلب عبر HTTP، فيرسل المحرك `Barq-Proof` و
    //     `Barq-Internal` بقيمة **السرّ المشترك**، وApache وحده يترجمها بـ SetEnvIf إلى
    //     `BARQ_EDGE` و`BARQ_INTERNAL` — وفي ملف مُضمَّن خاص بدومين Barq وحده.
    //
    // ولا يجوز أبدًا قبول `HTTP_BARQ_INTERNAL`: أي زائر يرسل هيدرًا، وnginx لا يفرّغ هيدرات
    // Barq إلا على كتلة دومين Barq — فعلى أي دومين آخر يصل هيدر الزائر كما هو، وقبوله يفتح
    // `/_barq/frag/` للإنترنت (تصعيد صلاحية). التفصيل في docs/serve.md.

    /** أقصى عدد طبقات REDIRECT_ المقبولة (إعادة توجيه داخلية داخل أخرى). */
    private const MAX_REDIRECT_DEPTH = 4;

    /**
     * قيمة متغيّر بيئة من الـ edge، مع طبقات REDIRECT_ التي يضيفها Apache.
     *
     * Apache يسبق أسماء متغيّرات البيئة بـ `REDIRECT_` عند كل **إعادة توجيه داخلية**، وقاعدة
     * `RewriteRule . /index.php [L]` في ‎.htaccess‎ الخاص بووردبريس إعادة توجيه داخلية. لذلك
     * `BARQ_EDGE` يصل PHP باسم `REDIRECT_BARQ_EDGE` على أي موقع ووردبريس (مُثبَت في
     * tests/integration/raad/run.sh على Apache حقيقي).
     *
     * والاسم المسبوق **لا يمكن تزويره**: هيدر الزائر يصل دائمًا باسم `HTTP_BARQ_*`، فيصير بعد
     * إعادة التوجيه `REDIRECT_HTTP_BARQ_*` لا `REDIRECT_BARQ_*`. فنزع البادئات ثم اشتراط
     * الاسم حرفيًا يبقى محصّنًا.
     *
     * @param array<string, mixed> $server
     */
    private static function edgeVar(array $server, string $name): string
    {
        $key = $name;
        for ($i = 0; $i <= self::MAX_REDIRECT_DEPTH; $i++) {
            if (isset($server[$key]) && $server[$key] !== '') {
                return (string) $server[$key];
            }
            $key = 'REDIRECT_' . $key;
        }
        return '';
    }

    /**
     * إصدار عقد الـ edge إن كان Barq أمام هذا الطلب، وإلا 0 (ADR-007: `>= 1` يعني برق).
     * هذه هي الدالة التي يجب أن تكتشف بها إضافةُ الكاش (Nasaq Cache) وجودَ برق.
     *
     * @param array<string, mixed>|null $server للاختبار؛ الافتراضي $_SERVER
     */
    public static function edge(?array $server = null): int
    {
        $v = self::edgeVar($server ?? $_SERVER, 'BARQ_EDGE');
        return ctype_digit($v) ? (int) $v : 0;
    }

    // ── الأجزاء الديناميكية (SPEC §7.1، ADR-006) ────────────────────────────

    public const FRAGMENT_PREFIX = '/_barq/frag/';

    /**
     * يحيط محتوى الجزء المولَّد مع الصفحة بعلامتي الجزء؛ المحرك يستبدله بنسخته المخزنة عند كل تقديم.
     * الموقع يخدم /_barq/frag/<name> بنفسه (انظر fragmentRequest()). $content نص أو دالة تعيده.
     *
     * @param array<string, scalar> $args
     */
    public static function esi(string $name, array $args, int $ttl, string|callable $content): string
    {
        $html = is_callable($content) ? (string) $content($args) : $content;
        if (!preg_match('/^[a-z0-9_-]{1,64}$/', $name)
            || str_contains($html, '<!--barq:include') || str_contains($html, '<!--/barq:include-->')) {
            return $html; // اسم غير صالح أو تداخل غير مدعوم: المحتوى ثابتًا مع الصفحة
        }
        return '<!--barq:include src="' . self::fragmentSrc($name, $args) . '" ttl="' . max(1, $ttl) . '"-->'
            . $html . '<!--/barq:include-->';
    }

    /** @param array<string, scalar> $args */
    public static function fragmentSrc(string $name, array $args): string
    {
        $clean = [];
        foreach ($args as $k => $v) {
            if (is_string($k) && preg_match('/^[a-z0-9_]{1,32}$/', $k) && is_scalar($v)) {
                $clean[$k] = is_bool($v) ? (int) $v : $v;
            }
        }
        ksort($clean);
        $query = http_build_query($clean, '', '&', PHP_QUERY_RFC3986);
        return self::FRAGMENT_PREFIX . $name . ($query !== '' ? '?' . $query : '');
    }

    /**
     * طلب جزء من المحرك؟ يعيد ['name' => …, 'args' => […]] أو null. الـ edge وحده يضبط
     * BARQ_INTERNAL — **متغيّر بيئة لا هيدر HTTP** (انظر edgeVar() أعلاه)، فالطلب من الإنترنت
     * لا يصل هنا أبدًا. رد الجزء يضبط وسومه بـ tags() وttl().
     *
     * @param array<string, mixed>|null $server للاختبار؛ الافتراضي $_SERVER
     * @return array{name: string, args: array<string, string>}|null
     */
    public static function fragmentRequest(?array $server = null): ?array
    {
        $server ??= $_SERVER;
        if (self::edgeVar($server, 'BARQ_INTERNAL') === '') {
            return null;
        }
        $uri = (string) ($server['REQUEST_URI'] ?? '');
        $path = (string) parse_url($uri, PHP_URL_PATH);
        $name = str_starts_with($path, self::FRAGMENT_PREFIX) ? substr($path, strlen(self::FRAGMENT_PREFIX)) : '';
        if (!preg_match('/^[a-z0-9_-]{1,64}$/', $name)) {
            return null;
        }
        parse_str((string) parse_url($uri, PHP_URL_QUERY), $args);
        return ['name' => $name, 'args' => array_filter($args, 'is_string')];
    }

    // ── purge (docs/api.md §6.2) ─────────────────────────────────────────────

    /**
     * @param string|string[] $tags
     * @return array{ok: bool, status: int, data: array, error: string}
     */
    public static function purge(string|array $tags, string $mode = 'lazy'): array
    {
        $clean = array_values(array_unique(array_filter(array_map([self::class, 'sanitizeTag'], (array) $tags))));
        if (!$clean) {
            return self::result(0, '', 'no valid tags');
        }
        $last = self::result(0, '', '');
        foreach (array_chunk($clean, self::MAX_PURGE_ITEMS) as $chunk) {
            $last = self::call('POST', '/purge', ['tags' => $chunk, 'mode' => $mode]);
            if (!$last['ok']) {
                break;
            }
        }
        return $last;
    }

    /**
     * @param string[] $urls روابط مطلقة (https://host/path) — المضيف يطابق server_name في الـ edge
     * @return array{ok: bool, status: int, data: array, error: string}
     */
    public static function purgeUrls(array $urls): array
    {
        $urls = array_values(array_filter($urls, static fn ($u) => is_string($u) && preg_match('#^https?://#i', $u)));
        if (!$urls) {
            return self::result(0, '', 'no valid URLs');
        }
        return self::call('POST', '/purge/url', ['urls' => array_slice($urls, 0, self::MAX_PURGE_ITEMS)]);
    }

    /** @return array{ok: bool, status: int, data: array, error: string} */
    public static function purgeAll(): array
    {
        return self::call('POST', '/purge/all', new \stdClass());
    }

    /** يحصر الوسم في محارف آمنة لهيدر وقائمة مفصولة بفواصل، ويُسقط المحجوز (barq:) والطويل. */
    public static function sanitizeTag(string $tag): string
    {
        $tag = strtolower(trim($tag));
        if ($tag === '' || strlen($tag) > self::MAX_LEN || str_starts_with($tag, 'barq:')) {
            return '';
        }
        return preg_match('/^[a-z0-9:_.\/-]+$/', $tag) ? $tag : '';
    }

    /** يفرغ حالة الطلب (لعمال PHP طويلي العمر مثل RoadRunner، وللاختبارات). */
    public static function reset(): void
    {
        self::$tags = [];
        self::$ttl = null;
        self::$bypass = false;
    }

    /** @return array{ok: bool, status: int, data: array, error: string} */
    private static function call(string $method, string $path, mixed $payload): array
    {
        if (self::$token === '') {
            return self::result(0, '', 'admin token is not configured');
        }
        $headers = [
            'Accept' => 'application/json',
            'Authorization' => 'Bearer ' . self::$token,
            'Content-Type' => 'application/json',
        ];
        $body = json_encode($payload, JSON_UNESCAPED_SLASHES | JSON_UNESCAPED_UNICODE | JSON_THROW_ON_ERROR);
        $transport = self::$transport ?? [self::class, 'streamTransport'];
        $res = $transport($method, self::$baseUrl . $path, $headers, $body, self::$timeout);
        return self::result((int) $res['status'], (string) $res['body'], (string) $res['error']);
    }

    /** @return array{ok: bool, status: int, data: array, error: string} */
    private static function result(int $status, string $body, string $error): array
    {
        $data = json_decode($body, true);
        $data = is_array($data) ? $data : [];
        if ($error === '' && ($status < 200 || $status >= 300)) {
            $error = isset($data['error']) ? (string) $data['error'] : 'HTTP ' . $status;
        }
        return ['ok' => $error === '', 'status' => $status, 'data' => $data, 'error' => $error];
    }

    /**
     * @param array<string, string> $headers
     * @return array{status: int, body: string, error: string}
     */
    public static function streamTransport(string $method, string $url, array $headers, ?string $body, float $timeout): array
    {
        $lines = [];
        foreach ($headers as $name => $value) {
            $lines[] = $name . ': ' . $value;
        }
        $ctx = stream_context_create(['http' => [
            'method' => $method,
            'header' => implode("\r\n", $lines),
            'content' => $body ?? '',
            'timeout' => $timeout,
            'ignore_errors' => true, // جسم ردود 4xx/5xx يحمل رسالة المحرك
            'follow_location' => 0,
        ]]);
        $err = '';
        set_error_handler(static function (int $no, string $msg) use (&$err): bool {
            $err = $msg;
            return true;
        });
        try {
            $resp = file_get_contents($url, false, $ctx);
        } finally {
            restore_error_handler();
        }
        $statusLine = function_exists('http_get_last_response_headers')
            ? (http_get_last_response_headers()[0] ?? '')
            : ($http_response_header[0] ?? '');
        if ($resp === false || !preg_match('#^HTTP/\S+\s+(\d{3})#', (string) $statusLine, $m)) {
            return ['status' => 0, 'body' => '', 'error' => $err !== '' ? $err : 'request failed'];
        }
        return ['status' => (int) $m[1], 'body' => $resp, 'error' => ''];
    }
}
