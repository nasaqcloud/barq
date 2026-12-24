package esi

import (
	"encoding/json"
	"os"
	"testing"
)

// عقد الـ SDK ↔ المحرك (tests/contract/esi): الصفحة التي تبنيها Barq::esi() يحللها Scan كما هو متوقع.
// php-sdk/tests/BarqTest.php يثبت الطرف الآخر (الـ SDK ينتج page.html حرفيًا).
func TestContractPluginMarkers(t *testing.T) {
	page, err := os.ReadFile("../../../tests/contract/esi/page.html")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../../../tests/contract/esi/includes.json")
	if err != nil {
		t.Fatal(err)
	}
	var want []struct {
		Src     string `json:"src"`
		TTL     int    `json:"ttl"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	got := Scan(page, 20)
	if len(got) != len(want) {
		t.Fatalf("Scan found %d includes, contract has %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		g := got[i]
		if g.Src != w.Src || g.TTL != w.TTL || string(page[g.Start:g.End]) != w.Content {
			t.Errorf("include %d = %s ttl=%d %q, want %s ttl=%d %q", i, g.Src, g.TTL, page[g.Start:g.End], w.Src, w.TTL, w.Content)
		}
	}
}
