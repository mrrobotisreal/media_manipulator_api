package email

import (
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite golden files")

func sampleData(kind Kind) Data {
	d := Data{Name: "Alina", BaseURL: "https://media-manipulator.com"}
	if kind == KindExpiryDigest {
		d.Count, d.Days, d.Names = 7, 3, []string{"a.mp4", "", "c.png", "d.wav", "e.mov"}
	}
	return d
}

var allKinds = []Kind{KindWelcome, KindAIJobFinished, KindExpiryDigest, KindPaymentFailed, KindAccountDeleted}

func TestAllLocalesRenderAllTemplates(t *testing.T) {
	r := MustRenderer()
	for _, loc := range Locales {
		for _, k := range allKinds {
			out, err := r.Render(k, loc, sampleData(k))
			if err != nil {
				t.Fatalf("%s/%s: %v", loc, k, err)
			}
			for name, v := range map[string]string{"subject": out.Subject, "text": out.Text, "html": out.HTML} {
				if strings.TrimSpace(v) == "" {
					t.Errorf("%s/%s: empty %s", loc, k, name)
				}
				if strings.Contains(v, "{{") || strings.Contains(v, "email.") {
					t.Errorf("%s/%s: %s has an unresolved key or placeholder: %q", loc, k, name, v)
				}
			}
			if strings.ContainsAny(out.Subject, "\r\n") {
				t.Errorf("%s/%s: subject has a newline", loc, k)
			}
		}
	}
}

func TestPreferencesLinkAndAccountDeletedHasNoLinks(t *testing.T) {
	r := MustRenderer()
	for loc, want := range map[string]string{
		"en-us": "https://media-manipulator.com/account?tab=profile",
		"ru-ru": "https://media-manipulator.com/ru/account?tab=profile",
		"he-il": "https://media-manipulator.com/he/account?tab=profile",
	} {
		for _, k := range []Kind{KindWelcome, KindAIJobFinished, KindExpiryDigest, KindPaymentFailed} {
			out, _ := r.Render(k, loc, sampleData(k))
			if out.PreferencesURL != want || !strings.Contains(out.Text, want) || !strings.Contains(out.HTML, want) {
				t.Errorf("%s/%s: preferences link %q missing", loc, k, want)
			}
		}
	}
	out, _ := r.Render(KindAccountDeleted, "en-us", sampleData(KindAccountDeleted))
	if out.PreferencesURL != "" || strings.Contains(out.Text, "http") || strings.Contains(out.HTML, "http") || strings.Contains(out.HTML, "<a ") {
		t.Errorf("account_deleted must contain no links:\n%s", out.Text)
	}
}

func TestPaymentFailedLinksToBilling(t *testing.T) {
	out, _ := MustRenderer().Render(KindPaymentFailed, "de-de", sampleData(KindPaymentFailed))
	if !strings.Contains(out.Text, "https://media-manipulator.com/de/account?tab=billing") {
		t.Errorf("billing link missing:\n%s", out.Text)
	}
}

func TestDigestListsNamesAndMore(t *testing.T) {
	out, _ := MustRenderer().Render(KindExpiryDigest, "en-us", sampleData(KindExpiryDigest))
	for _, want := range []string{"7 saved items expire soon", "- a.mp4", "- Untitled item", "and 2 more", "within 3 days"} {
		if !strings.Contains(out.Subject+out.Text, want) {
			t.Errorf("digest missing %q:\n%s\n%s", want, out.Subject, out.Text)
		}
	}
	one := sampleData(KindExpiryDigest)
	one.Count, one.Names = 1, []string{"x.mp4"}
	o, _ := MustRenderer().Render(KindExpiryDigest, "en-us", one)
	if o.Subject != "1 saved item expires soon" {
		t.Errorf("singular subject = %q", o.Subject)
	}
}

func TestHTMLEscapesUserText(t *testing.T) {
	d := sampleData(KindWelcome)
	d.Name = `<script>alert(1)</script>`
	out, _ := MustRenderer().Render(KindWelcome, "en-us", d)
	if strings.Contains(out.HTML, "<script>") {
		t.Error("name not escaped in HTML")
	}
}

func TestFallbackToEnglishForMissingKeys(t *testing.T) {
	r := &Renderer{tables: map[string]map[string]string{
		DefaultLocale: {"email.common.greetingNoName": "Hi,", "email.welcome.subject": "EN subject"},
		"de-de":       {"email.welcome.subject": "DE Betreff"},
	}}
	if got := r.t("de-de", "email.welcome.subject", nil); got != "DE Betreff" {
		t.Errorf("de key = %q", got)
	}
	if got := r.t("de-de", "email.common.greetingNoName", nil); got != "Hi," {
		t.Errorf("fallback = %q", got)
	}
	if got := r.t("fr-fr", "email.welcome.subject", nil); got != "EN subject" {
		t.Errorf("unknown locale = %q", got)
	}
}

func TestRussianPluralCategories(t *testing.T) {
	for n, want := range map[int]string{1: "one", 2: "few", 5: "many", 11: "many", 21: "one", 22: "few", 25: "many"} {
		if got := pluralCategory("ru-ru", n); got != want {
			t.Errorf("ru %d = %s, want %s", n, got, want)
		}
	}
}

func TestNormalizeLocale(t *testing.T) {
	for in, want := range map[string]string{
		"en": "en-us", "en-US": "en-us", "ru": "ru-ru", "de_DE": "de-de", "uk-UA": "uk-ua", "he": "he-il",
		"fr": "fr-fr", "es": "es-es", "es-MX": "es-mx", "es-419": "es-es", "pt": "pt-pt", "pt-BR": "pt-br",
		"zh": "zh-cn", "zh-CN": "zh-cn", "zh-TW": "zh-tw", "zh-Hant": "zh-tw", "zh-HK": "zh-tw",
		"ja": "ja-jp", "ko-KR": "ko-kr", "ar": "ar-sa", "hi": "hi-in", "vi": "vi-vn", "it": "it-it",
		"xx": "", "": "",
	} {
		if got := NormalizeLocale(in); got != want {
			t.Errorf("NormalizeLocale(%q) = %q, want %q", in, got, want)
		}
	}
	if LocaleOrDefault("zz") != "en-us" {
		t.Error("default locale")
	}
}

// MM68: the API serves every UI locale, with the UI's URL prefixes and text direction.
func TestEveryUILocaleHasATable(t *testing.T) {
	r := MustRenderer()
	if len(Locales) != 18 {
		t.Fatalf("Locales has %d entries, want the UI's 18", len(Locales))
	}
	for _, loc := range Locales {
		if !r.Has(loc) {
			t.Errorf("%s: no embedded table (run go run ./scripts/gen-email-locales)", loc)
		}
	}
}

func TestURLPrefixMatchesUI(t *testing.T) {
	for loc, want := range map[string]string{
		"en-us": "", "de-de": "/de", "es-es": "/es", "es-mx": "/es-mx", "fr-fr": "/fr", "ja-jp": "/ja",
		"zh-cn": "/zh-cn", "zh-tw": "/zh-tw", "ko-kr": "/ko", "ar-sa": "/ar", "hi-in": "/hi",
		"pt-pt": "/pt-pt", "pt-br": "/pt-br", "vi-vn": "/vi",
	} {
		if got := urlPrefix(loc); got != want {
			t.Errorf("urlPrefix(%q) = %q, want %q", loc, got, want)
		}
	}
}

func TestRTLLocales(t *testing.T) {
	for _, loc := range Locales {
		if want := loc == "he-il" || loc == "ar-sa"; isRTL(loc) != want {
			t.Errorf("isRTL(%q) = %v", loc, !want)
		}
	}
	out, err := MustRenderer().Render(KindWelcome, "ar-sa", sampleData(KindWelcome))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.HTML, `dir="rtl"`) {
		t.Error("ar-sa HTML is not dir=rtl")
	}
}

func TestPluralCategoriesNewLocales(t *testing.T) {
	cases := []struct {
		loc  string
		n    int
		want string
	}{
		{"ar-sa", 0, "zero"}, {"ar-sa", 1, "one"}, {"ar-sa", 2, "two"}, {"ar-sa", 3, "few"}, {"ar-sa", 10, "few"},
		{"ar-sa", 11, "many"}, {"ar-sa", 99, "many"}, {"ar-sa", 100, "other"}, {"ar-sa", 103, "few"},
		{"fr-fr", 0, "one"}, {"fr-fr", 1, "one"}, {"fr-fr", 2, "other"},
		{"pt-br", 0, "one"}, {"pt-pt", 0, "other"}, {"pt-pt", 1, "one"}, {"hi-in", 0, "one"},
		{"ja-jp", 1, "other"}, {"zh-cn", 1, "other"}, {"ko-kr", 1, "other"}, {"vi-vn", 1, "other"},
		{"es-mx", 1, "one"}, {"it-it", 2, "other"},
	}
	for _, c := range cases {
		if got := pluralCategory(c.loc, c.n); got != c.want {
			t.Errorf("pluralCategory(%s, %d) = %s, want %s", c.loc, c.n, got, c.want)
		}
	}
}

// TestGoldenWelcomePerLocale pins the welcome email for every locale. Run
// `go test ./internal/email -update` after changing a template or a locale file.
func TestGoldenWelcomePerLocale(t *testing.T) {
	r := MustRenderer()
	for _, loc := range Locales {
		out, err := r.Render(KindWelcome, loc, sampleData(KindWelcome))
		if err != nil {
			t.Fatal(err)
		}
		got := "Subject: " + out.Subject + "\n\n" + out.Text + "\n--- html ---\n" + out.HTML + "\n"
		path := filepath.Join("testdata", "welcome."+loc+".golden")
		if *update {
			if err := os.MkdirAll("testdata", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%s: %v (run with -update)", loc, err)
		}
		if string(want) != got {
			t.Errorf("%s: output differs from %s (run with -update if intended)", loc, path)
		}
	}
}

func TestEmbeddedLocaleFilesAreValid(t *testing.T) {
	r, err := NewRenderer()
	if err != nil {
		t.Fatal(err)
	}
	if !r.Has(DefaultLocale) {
		t.Fatal("en-us table missing")
	}
	// Every non-default table may only use keys that exist in en-us.
	for loc, tbl := range r.tables {
		for k := range tbl {
			if _, ok := r.tables[DefaultLocale][k]; !ok && !strings.Contains(k, "_") {
				t.Errorf("%s has key %q that en-us lacks", loc, k)
			}
		}
	}
}

// MM69: no transactional email names a price or a currency today (payment
// failed points to the portal; Stripe sends receipts). If one ever does, it
// must take a {{price}} the API formatted in the subscription's currency,
// never a hard-coded "$" or "€" amount.
func TestNoHardCodedPriceInTemplates(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("locales", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no locale files: %v", err)
	}
	money := regexp.MustCompile(`[$€£]\s?\d|\d\s?[$€£]|\b(USD|EUR)\b`)
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if m := money.Find(raw); m != nil {
			t.Errorf("%s: hard-coded amount %q; use a preformatted {{price}} placeholder", f, m)
		}
	}
}

// MM180: the waitlist confirmation in every locale names the platforms, links
// to confirm and unsubscribe, has no account preferences link, and is translated.
func TestAppWaitlistConfirmRenders(t *testing.T) {
	r := MustRenderer()
	d := Data{BaseURL: "https://media-manipulator.com", Android: true, IOS: true,
		ConfirmURL: "https://api.example/api/waitlist/confirm?token=c", UnsubscribeURL: "https://api.example/api/waitlist/unsubscribe?token=u"}
	for _, loc := range Locales {
		out, err := r.Render(KindAppWaitlistConfirm, loc, d)
		if err != nil {
			t.Fatalf("%s: %v", loc, err)
		}
		for name, v := range map[string]string{"subject": out.Subject, "text": out.Text, "html": out.HTML} {
			if strings.TrimSpace(v) == "" || strings.Contains(v, "{{") || strings.Contains(v, "email.") {
				t.Errorf("%s: bad %s: %q", loc, name, v)
			}
		}
		if !strings.Contains(out.Text, d.ConfirmURL) || !strings.Contains(out.Text, d.UnsubscribeURL) || out.UnsubscribeURL != d.UnsubscribeURL {
			t.Errorf("%s: links missing:\n%s", loc, out.Text)
		}
		if out.PreferencesURL != "" || strings.Contains(out.Text, "/account") {
			t.Errorf("%s: a waitlist email has no account preferences link", loc)
		}
	}
	en, _ := r.Render(KindAppWaitlistConfirm, "en-us", d)
	// Every locale ships its own copy (generated from the UI's email.json), not the English fallback.
	for _, loc := range Locales {
		if loc == DefaultLocale {
			continue
		}
		if out, _ := r.Render(KindAppWaitlistConfirm, loc, d); out.Subject == en.Subject {
			t.Errorf("%s: subject is still English", loc)
		}
	}
	if !strings.Contains(en.Text, "Android and iPhone") {
		t.Errorf("both platforms not named:\n%s", en.Text)
	}
	d.IOS = false
	en, _ = r.Render(KindAppWaitlistConfirm, "en-us", d)
	if !strings.Contains(en.Text, "out for Android.") || strings.Contains(en.Text, "iPhone") {
		t.Errorf("android only:\n%s", en.Text)
	}
	if _, err := r.Render(KindAppWaitlistConfirm, "en-us", Data{}); err == nil {
		t.Error("rendering without links must fail")
	}
}
