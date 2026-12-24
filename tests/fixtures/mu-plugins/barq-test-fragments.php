<?php
/**
 * Plugin Name: Barq test fragments (dev only)
 * Description: أجزاء اختبار لـ tests/integration/esi.sh، مبنية بـ php-sdk (Barq::esi وBarq::fragmentRequest) — بيئة compose فقط.
 *
 * الجزء يُولَّد مع الصفحة بمحتوى gen-، ويجلبه المحرك عبر /_barq/frag/ الداخلي بمحتوى live-، فيميّز الاختبار
 * المحتوى المولَّد من المجمَّع. معامل r يعزل أجزاء كل تشغيل (مفتاح الجزء على مستوى الموقع).
 */

require_once '/opt/barq-php-sdk/Barq.php';

use Barq\Barq;

/**
 * محتوى الجزء. $live صحيح حين يطلبه المحرك.
 *
 * @param array<string, string> $a
 * @return array{html: string, ttl: int, tags: string[]}
 */
function barq_test_fragment( string $name, array $a, bool $live ): ?array {
	$r   = preg_replace( '/[^a-z0-9]/i', '', (string) ( $a['r'] ?? '' ) );
	$who = $live ? 'live' : 'gen';
	switch ( $name ) {
		case 'test_echo':
			return array( 'html' => $who . '-' . (int) ( $a['i'] ?? 0 ), 'ttl' => 60, 'tags' => array() );
		case 'test_slow':
			// بطيء عند الجلب فقط (MISS يبقى سريعًا): سيناريو 8 في SPEC §11
			if ( $live ) {
				usleep( min( (int) ( $a['ms'] ?? 0 ), 5000 ) * 1000 );
			}
			return array( 'html' => $who . '-' . (int) ( $a['i'] ?? 0 ), 'ttl' => 60, 'tags' => array() );
		case 'test_value':
			// قيمة يغيّرها الاختبار (خيار WordPress)، بمدة طزاجة ووسم يحددهما الاختبار
			return array(
				'html' => $who . '-' . (string) get_option( 'barq_test_value_' . $r, '0' ),
				'ttl'  => max( 1, (int) ( $a['ttl'] ?? 60 ) ),
				'tags' => array( 'frag-test:' . $r ),
			);
	}
	return null;
}

// نقطة الأجزاء الداخلية: BARQ_INTERNAL يضبطه الـ edge وحده (fastcgi_param)
add_action(
	'init',
	static function (): void {
		$req = Barq::fragmentRequest();
		if ( null === $req ) {
			return;
		}
		$frag = barq_test_fragment( $req['name'], $req['args'], true );
		if ( null === $frag ) {
			status_header( 404 );
			exit;
		}
		status_header( 200 );
		header( 'Content-Type: text/html; charset=utf-8' );
		header( 'X-Barq-TTL: ' . $frag['ttl'] );
		if ( $frag['tags'] ) {
			header( 'X-Barq-Tags: ' . implode( ',', $frag['tags'] ) );
		}
		echo $frag['html']; // phpcs:ignore WordPress.Security.EscapeOutput
		exit;
	},
	0
);

/**
 * [barq_test_frags n=20 slow=7 ms=1000 r=<تشغيل>]      — n جزءًا أحدها بطيء
 * [barq_test_frags n=0 value=1 ttl=3 r=<تشغيل>]        — جزء قيمة واحد
 */
add_shortcode(
	'barq_test_frags',
	static function ( $atts ): string {
		$a   = shortcode_atts( array( 'n' => 20, 'slow' => -1, 'ms' => 0, 'r' => '', 'value' => 0, 'ttl' => 60 ), $atts );
		$r   = preg_replace( '/[^a-z0-9]/i', '', (string) $a['r'] );
		$out = '';
		for ( $i = 0; $i < (int) $a['n']; $i++ ) {
			$name = $i === (int) $a['slow'] ? 'test_slow' : 'test_echo';
			$args = 'test_slow' === $name ? array( 'i' => $i, 'ms' => (int) $a['ms'], 'r' => $r ) : array( 'i' => $i, 'r' => $r );
			$out .= '<span class="f">' . Barq::esi( $name, $args, 60, barq_test_fragment( $name, $args, false )['html'] ) . '</span>';
		}
		if ( (int) $a['value'] ) {
			$args  = array( 'r' => $r, 'ttl' => (int) $a['ttl'] );
			$frag  = barq_test_fragment( 'test_value', $args, false );
			$out  .= '<span class="v">' . Barq::esi( 'test_value', $args, $frag['ttl'], $frag['html'] ) . '</span>';
		}
		return $out;
	}
);
