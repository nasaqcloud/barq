package rules

import (
	"strings"
	"testing"
)

// يتحقق أن ملفات barq.yaml المنشورة في المستودع تُحمَّل كما هي (بما فيها مفاتيح serve_*).
func TestShippedConfigFilesLoad(t *testing.T) {
	for _, p := range []string{"../../../deploy/barq.yaml", "../../../tests/integration/raad/front/barq.yaml"} {
		c, err := Load(p)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if c.Engine.ServeOrigin == "" {
			t.Fatalf("%s: serve_origin فارغ", p)
		}
		t.Logf("%s: serve_listen=%q origin=%q rules=%d", p, c.Engine.ServeListen, c.Engine.ServeOrigin, len(c.Rules))
	}
}

// السرّ المشترك مع Apache (ADR-010): يُكتب حرفيًا داخل تعبير SetEnvIf في ملف يولّده رعد،
// فمحرف واحد له معنى في تعبير نمطي يحوّل «مطابقة السرّ» إلى «مطابقة أي شيء».
func TestValidateOriginSecret(t *testing.T) {
	good := "sZ7k2Qw9-Lm4Np8Rt6Vx1Yb3Cd5Fg0H_jK"
	if err := ValidateOriginSecret(""); err != nil {
		t.Fatalf("فارغ = معطّل وهو الافتراضي، ومع ذلك رُفض: %v", err)
	}
	if err := ValidateOriginSecret(good); err != nil {
		t.Fatalf("سرّ سليم رُفض: %v", err)
	}
	bad := map[string]string{
		"قصير":                  "abc",
		"طويل":                  strings.Repeat("a", 129),
		"نقطة (أي محرف)":        strings.Repeat("a", 31) + ".",
		"نجمة":                  strings.Repeat("a", 31) + "*",
		"قوس":                   strings.Repeat("a", 31) + ")",
		"دولار (نهاية التعبير)": strings.Repeat("a", 31) + "$",
		"مسافة":                 strings.Repeat("a", 31) + " ",
		"سطر جديد":              strings.Repeat("a", 31) + "\n",
	}
	for name, s := range bad {
		if err := ValidateOriginSecret(s); err == nil {
			t.Errorf("%s: قُبل سرّ غير صالح %q", name, s)
		}
	}

	// وتغييره حقل إعادة تشغيل كبقية حقول المستمعات
	a, b := Default(), Default()
	b.Engine.ServeOriginSecret = good
	found := false
	for _, f := range RestartFields(a, b) {
		if strings.Contains(f, "serve_origin_secret") {
			found = true
		}
	}
	if !found {
		t.Fatal("تغيير engine.serve_origin_secret لم يُحسب حقل إعادة تشغيل")
	}
}
