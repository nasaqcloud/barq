package esi

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"barq/engine/internal/store"
)

func inc(src string, ttl int) string {
	return `<!--barq:include src="` + src + `" ttl="` + itoa(ttl) + `"-->`
}

func itoa(n int) string { return fmt.Sprintf("%02d", n) }

const end = `<!--/barq:include-->`

func TestScan(t *testing.T) {
	body := "<p>" + inc("/_barq/frag/views?post_id=1", 60) + "120" + end + "</p>" +
		"<ul>" + `<!--barq:include ttl="30" src="/_barq/frag/most-read"-->` + "<li>a</li>" + end + "</ul>"
	got := Scan([]byte(body), 20)
	if len(got) != 2 {
		t.Fatalf("Scan = %+v", got)
	}
	if got[0].Src != "/_barq/frag/views?post_id=1" || got[0].TTL != 60 || body[got[0].Start:got[0].End] != "120" {
		t.Fatalf("first = %+v content %q", got[0], body[got[0].Start:got[0].End])
	}
	if got[1].Src != "/_barq/frag/most-read" || got[1].TTL != 30 || body[got[1].Start:got[1].End] != "<li>a</li>" {
		t.Fatalf("second = %+v", got[1])
	}
	if !Contains([]byte(body)) || Contains([]byte("<p>no fragments</p>")) {
		t.Fatal("Contains")
	}
}

func TestScanRejectsMalformed(t *testing.T) {
	cases := map[string]string{
		"external src":  `<!--barq:include src="https://evil.example/x" ttl="5"-->a` + end,
		"other path":    `<!--barq:include src="/wp-admin/x" ttl="5"-->a` + end,
		"traversal":     `<!--barq:include src="/_barq/frag/../../wp-admin" ttl="5"-->a` + end,
		"header inject": `<!--barq:include src="/_barq/frag/x?a=1 HTTP/1.1\r\nX: y" ttl="5"-->a` + end,
		"no src":        `<!--barq:include ttl="5"-->a` + end,
		"unquoted":      `<!--barq:include src=/_barq/frag/x ttl=5-->a` + end,
		"unterminated":  `<!--barq:include src="/_barq/frag/x" ttl="5"-->a`,
		"open unclosed": `<!--barq:include src="/_barq/frag/x"`,
		"broken quote":  `<!--barq:include src="/_barq/frag/x-->a` + end,
		"empty":         ``,
	}
	for name, body := range cases {
		if got := Scan([]byte(body), 20); len(got) != 0 {
			t.Errorf("%s: Scan = %+v", name, got)
		}
	}
}

func TestScanNestedAndCap(t *testing.T) {
	// جزء داخل جزء: الخارجي يُترك، والداخلي يُجمَّع وحده
	nested := inc("/_barq/frag/outer", 10) + "x" + inc("/_barq/frag/inner", 10) + "y" + end + end
	got := Scan([]byte(nested), 20)
	if len(got) != 1 || got[0].Src != "/_barq/frag/inner" || nested[got[0].Start:got[0].End] != "y" {
		t.Fatalf("nested = %+v", got)
	}
	// ttl غائب أو غير صالح → الافتراضي
	if got := Scan([]byte(`<!--barq:include src="/_barq/frag/a" ttl="-3"-->z`+end), 20); len(got) != 1 || got[0].TTL != DefaultTTL {
		t.Fatalf("bad ttl = %+v", got)
	}
	var b strings.Builder
	for i := 0; i < 25; i++ {
		b.WriteString(inc("/_barq/frag/f"+itoa(i), 5) + "c" + end)
	}
	if got := Scan([]byte(b.String()), 20); len(got) != 20 {
		t.Fatalf("cap: %d includes", len(got))
	}
}

func TestAssemble(t *testing.T) {
	body := []byte("A" + inc("/_barq/frag/one", 5) + "old1" + end + "B" + inc("/_barq/frag/two", 5) + "old2" + end + "C" +
		inc("/_barq/frag/empty", 5) + "old3" + end)
	incs := Scan(body, 20)
	out := Assemble(context.Background(), body, incs, func(_ context.Context, inc store.Include) ([]byte, bool) {
		switch inc.Src {
		case "/_barq/frag/one":
			return []byte("NEW-ONE-LONGER"), true
		case "/_barq/frag/empty":
			return []byte{}, true // جزء فارغ صالح
		}
		return nil, false // يبقى المولَّد
	})
	want := "A" + inc("/_barq/frag/one", 5) + "NEW-ONE-LONGER" + end + "B" + inc("/_barq/frag/two", 5) + "old2" + end + "C" +
		inc("/_barq/frag/empty", 5) + end
	if string(out) != want {
		t.Fatalf("Assemble =\n%s\nwant\n%s", out, want)
	}
	if string(Assemble(context.Background(), []byte("plain"), nil, nil)) != "plain" {
		t.Fatal("no includes should return body as is")
	}
}

// SPEC §11 سيناريو 8 مصغّرًا: 20 جزءًا أحدها بطيء → الصفحة خلال المهلة، والبطيء بمحتواه المولَّد.
func TestAssembleDeadline(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 20; i++ {
		b.WriteString(inc("/_barq/frag/f"+itoa(i), 5) + "gen" + itoa(i) + end)
	}
	body := []byte(b.String())
	incs := Scan(body, 20)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	out := Assemble(ctx, body, incs, func(ctx context.Context, inc store.Include) ([]byte, bool) {
		if inc.Src == "/_barq/frag/f07" {
			time.Sleep(time.Second) // جزء عالق
			return []byte("late"), true
		}
		return []byte("live" + inc.Src[len(SrcPrefix)+1:]), true
	})
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("assembly waited for the slow fragment: %v", d)
	}
	s := string(out)
	if !strings.Contains(s, "gen07") || strings.Contains(s, "late") || !strings.Contains(s, "live19") || strings.Count(s, "live") != 19 {
		t.Fatalf("assembled = %s", s)
	}
}
