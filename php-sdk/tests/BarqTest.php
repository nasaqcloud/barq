<?php

declare(strict_types=1);

use Barq\Barq;
use PHPUnit\Framework\TestCase;

final class BarqTest extends TestCase
{
    /** @var list<array{0: string, 1: string, 2: array, 3: ?string}> */
    private array $calls = [];

    protected function setUp(): void
    {
        Barq::reset();
        Barq::configure('http://engine:7070/', 'tok', function ($method, $url, $headers, $body) {
            $this->calls[] = [$method, $url, $headers, $body];
            return ['status' => 200, 'body' => '{"purged_tags":1}', 'error' => ''];
        });
    }

    public function testResponseHeaders(): void
    {
        Barq::tags('Post:1', 'home', 'bad tag', 'barq:warm', 'post:1');
        Barq::tags('term:category:5');
        Barq::ttl(300);
        $this->assertSame(
            ['X-Barq-Tags' => 'post:1,home,term:category:5', 'X-Barq-TTL' => '300'],
            Barq::headers()
        );
        Barq::bypass();
        Barq::ttl(0); // صفر أو سالب = قواعد barq.yaml
        $this->assertSame(['X-Barq-Tags' => 'post:1,home,term:category:5', 'X-Barq-Bypass' => '1'], Barq::headers());
        Barq::reset();
        $this->assertSame([], Barq::headers());
    }

    public function testTagCap(): void
    {
        Barq::tags(...array_map(static fn ($i) => "post:$i", range(1, 250)));
        $this->assertCount(Barq::MAX_TAGS, explode(',', Barq::headers()['X-Barq-Tags']));
    }

    public function testPurgeShapes(): void
    {
        $res = Barq::purge(['post:1', 'x y', 'post:1'], 'hard');
        $this->assertTrue($res['ok']);
        $this->assertSame(1, $res['data']['purged_tags']);
        [$method, $url, $headers, $body] = $this->calls[0];
        $this->assertSame('POST', $method);
        $this->assertSame('http://engine:7070/purge', $url);
        $this->assertSame('Bearer tok', $headers['Authorization']);
        $this->assertSame('{"tags":["post:1"],"mode":"hard"}', $body);

        Barq::purge('home');
        Barq::purgeUrls(['https://example.com/a', 'ftp://x', 'nope']);
        Barq::purgeAll();
        $this->assertSame('{"tags":["home"],"mode":"lazy"}', $this->calls[1][3]);
        $this->assertSame('{"urls":["https://example.com/a"]}', $this->calls[2][3]);
        $this->assertSame(['http://engine:7070/purge/all', '{}'], [$this->calls[3][1], $this->calls[3][3]]);
    }

    public function testPurgeChunksAtEngineLimit(): void
    {
        Barq::purge(array_map(static fn ($i) => "post:$i", range(1, 1500)));
        $this->assertCount(2, $this->calls);
        $this->assertCount(500, json_decode((string) $this->calls[1][3], true)['tags']);
    }

    public function testNothingValidSendsNothing(): void
    {
        $this->assertSame('no valid tags', Barq::purge(['', 'a,b'])['error']);
        $this->assertSame('no valid URLs', Barq::purgeUrls(['javascript:x'])['error']);
        Barq::configure('http://engine:7070', '', fn () => $this->fail('no request without token'));
        $this->assertSame('admin token is not configured', Barq::purgeAll()['error']);
        $this->assertSame([], $this->calls);
    }

    public function testSanitize(): void
    {
        $this->assertSame('widget:most-read', Barq::sanitizeTag(' Widget:Most-Read '));
        $this->assertSame('', Barq::sanitizeTag("a\r\nX: 1"));
        $this->assertSame('', Barq::sanitizeTag(str_repeat('x', 65)));
        $this->assertSame('', Barq::sanitizeTag('منبر'));
    }

    // ── النقل الحقيقي عبر streams أمام خادم php -S ──

    /** @var resource|null */
    private static $server = null;
    private static string $url = '';

    public static function setUpBeforeClass(): void
    {
        $sock = stream_socket_server('tcp://127.0.0.1:0');
        $port = (int) substr(strrchr((string) stream_socket_get_name($sock, false), ':'), 1);
        fclose($sock);
        self::$url = "http://127.0.0.1:$port";
        self::$server = proc_open(
            [PHP_BINARY, '-S', "127.0.0.1:$port", __DIR__ . '/router.php'],
            [['pipe', 'r'], ['file', '/dev/null', 'w'], ['file', '/dev/null', 'w']],
            $pipes
        );
        for ($i = 0; $i < 100 && !@fsockopen('127.0.0.1', $port); $i++) {
            usleep(20000);
        }
    }

    public static function tearDownAfterClass(): void
    {
        if (is_resource(self::$server)) {
            proc_terminate(self::$server);
            proc_close(self::$server);
        }
    }

    public function testStreamTransport(): void
    {
        Barq::configure(self::$url, 'good-token');
        $res = Barq::purge(['post:9']);
        $this->assertTrue($res['ok'], $res['error']);
        $this->assertSame('/purge', $res['data']['path']);
        $this->assertSame(['tags' => ['post:9'], 'mode' => 'lazy'], $res['data']['got']);

        Barq::configure(self::$url, 'wrong-token');
        $res = Barq::purgeAll();
        $this->assertSame([false, 401, 'invalid token'], [$res['ok'], $res['status'], $res['error']]);

        Barq::configure('http://127.0.0.1:1', 'good-token', null, 0.5);
        $res = Barq::purgeAll();
        $this->assertFalse($res['ok']);
        $this->assertSame(0, $res['status']);
        $this->assertNotSame('', $res['error']);
    }

    // ── الأجزاء: عقد المحرك (tests/contract/esi/page.html) ──

    public function testEsiMatchesContract(): void
    {
        $page = "<!doctype html>\n<p>views "
            . Barq::esi('views_counter', ['post_id' => 123], 60, static fn (array $a) => 'views:' . $a['post_id'])
            . "</p>\n<aside>" . Barq::esi('most_read', [], 300, '<ol><li>a</li></ol>') . "</aside>\n<p>"
            . Barq::esi('views_counter', ['z' => 'a b"<', 'post_id' => 7], 5, 'views:7')
            . "</p>\n";
        $this->assertStringEqualsFile(__DIR__ . '/../../tests/contract/esi/page.html', $page);
    }

    public function testEsiRefusesBadNamesAndNesting(): void
    {
        $this->assertSame('x', Barq::esi('Bad Name', [], 5, 'x'));
        $inner = Barq::esi('a', [], 5, 'x');
        $this->assertSame($inner, Barq::esi('b', [], 5, $inner));
        $this->assertSame('/_barq/frag/a?b=1&on=1', Barq::fragmentSrc('a', ['on' => true, 'b' => 1, 'Bad' => 2, 'arr' => [1]]));
    }

    public function testFragmentRequest(): void
    {
        $this->assertNull(Barq::fragmentRequest(['REQUEST_URI' => '/_barq/frag/views?post_id=1']));
        $this->assertNull(Barq::fragmentRequest(['BARQ_INTERNAL' => '1', 'REQUEST_URI' => '/news/1']));
        $this->assertNull(Barq::fragmentRequest(['BARQ_INTERNAL' => '1', 'REQUEST_URI' => '/_barq/frag/../x']));
        $this->assertSame(
            ['name' => 'views', 'args' => ['post_id' => '1', 'z' => 'a b']],
            Barq::fragmentRequest(['BARQ_INTERNAL' => '1', 'REQUEST_URI' => '/_barq/frag/views?post_id=1&z=a%20b&arr[]=1'])
        );
    }

    /** إشارة الـ edge لا تُقبل أبدًا من هيدر HTTP — لا للكشف ولا للأجزاء (ADR-010). */
    public function testEdgeSignalsNeverComeFromAnHttpHeader(): void
    {
        $uri = '/_barq/frag/views?post_id=1';
        // هيدر الزائر يصل PHP باسم HTTP_BARQ_* — على أي دومين غير دومين Barq يعبر كما هو
        $this->assertNull(Barq::fragmentRequest(['HTTP_BARQ_INTERNAL' => '1', 'REQUEST_URI' => $uri]));
        $this->assertNull(Barq::fragmentRequest(['HTTP_BARQ_INTERNAL' => 'secret', 'REQUEST_URI' => $uri]));
        $this->assertNull(Barq::fragmentRequest(['HTTP_BARQ_PROOF' => 'secret', 'REQUEST_URI' => $uri]));
        // وحتى بعد إعادة توجيه داخلية تبقى البادئة HTTP_ ملتصقة بالاسم فلا يُقبل
        $this->assertNull(Barq::fragmentRequest(['REDIRECT_HTTP_BARQ_INTERNAL' => '1', 'REQUEST_URI' => $uri]));
        $this->assertNull(Barq::fragmentRequest(['REDIRECT_REDIRECT_HTTP_BARQ_INTERNAL' => '1', 'REQUEST_URI' => $uri]));
        $this->assertSame(0, Barq::edge(['HTTP_BARQ_EDGE' => '9']));
        $this->assertSame(0, Barq::edge(['REDIRECT_HTTP_BARQ_EDGE' => '9']));
    }

    /**
     * Apache يسبق أسماء متغيّرات البيئة بـ REDIRECT_ عند كل إعادة توجيه داخلية، وقاعدة ووردبريس
     * في ‎.htaccess‎ واحدة منها. مُثبَت على Apache حقيقي في tests/integration/raad/run.sh.
     */
    public function testEdgeSignalsSurviveApacheInternalRedirect(): void
    {
        $uri = '/_barq/frag/views?post_id=1';
        $want = ['name' => 'views', 'args' => ['post_id' => '1']];
        $this->assertSame($want, Barq::fragmentRequest(['BARQ_INTERNAL' => '1', 'REQUEST_URI' => $uri]));
        $this->assertSame($want, Barq::fragmentRequest(['REDIRECT_BARQ_INTERNAL' => '1', 'REQUEST_URI' => $uri]));
        $this->assertSame($want, Barq::fragmentRequest(['REDIRECT_REDIRECT_BARQ_INTERNAL' => '1', 'REQUEST_URI' => $uri]));

        $this->assertSame(0, Barq::edge([]));
        $this->assertSame(1, Barq::edge(['BARQ_EDGE' => '1']));
        $this->assertSame(1, Barq::edge(['REDIRECT_BARQ_EDGE' => '1']));
        $this->assertSame(1, Barq::edge(['REDIRECT_REDIRECT_REDIRECT_BARQ_EDGE' => '1']));
        $this->assertSame(2, Barq::edge(['BARQ_EDGE' => '2']), 'القيمة إصدار العقد لا مجرد 1');
        $this->assertSame(0, Barq::edge(['BARQ_EDGE' => 'yes']), 'قيمة غير رقمية لا تُعتبر إصدارًا');
    }
}
