package api

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"strings"

	"github.com/andybalholm/brotli"

	"barq/engine/internal/lookup"
	"barq/engine/internal/store"
)

// أصغر من هذا لا يستحق الضغط: الهيدرات أكبر من التوفير.
const minCompressSize = 1024

// precompress يبني ترميزات الجسم مرة واحدة عند التخزين (SPEC §4.3) كي يُقدَّم HIT بلا إعادة ضغط.
// ترميز لا يصغّر الجسم لا يُحفظ.
func precompress(body []byte, h http.Header, encodings []string) map[string][]byte {
	out := map[string][]byte{store.Identity: body}
	if len(body) < minCompressSize || h.Get("Content-Encoding") != "" || !compressible(h.Get("Content-Type")) {
		return out
	}
	for _, enc := range encodings {
		var buf bytes.Buffer
		switch enc {
		case store.Gzip:
			w, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
			_, _ = w.Write(body)
			_ = w.Close()
		case store.Brotli:
			w := brotli.NewWriterLevel(&buf, 9)
			_, _ = w.Write(body)
			_ = w.Close()
		default:
			continue
		}
		if buf.Len() < len(body) {
			out[enc] = buf.Bytes()
		}
	}
	return out
}

func compressible(contentType string) bool {
	ct := strings.ToLower(contentType)
	for _, p := range []string{"text/", "application/json", "application/xml", "application/rss+xml",
		"application/atom+xml", "application/javascript", "image/svg+xml"} {
		if strings.HasPrefix(ct, p) {
			return true
		}
	}
	return false
}

// chooseEncoding أفضل ترميز مخزن يقبله العميل: br ثم gzip ثم الخام.
func chooseEncoding(acceptEncoding string, sizes map[string]int64) string {
	for _, enc := range []string{store.Brotli, store.Gzip} {
		if _, ok := sizes[enc]; ok && lookup.Accepts(acceptEncoding, enc) {
			return enc
		}
	}
	return store.Identity
}
