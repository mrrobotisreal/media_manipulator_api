package reviews

import (
	"strings"
	"testing"
)

func TestNormalizeBody(t *testing.T) {
	cases := []struct {
		name, in, want  string
		short, long, ln bool
	}{
		{"empty", "   \n\t ", "", false, false, false},
		{"trim and collapse", "  Great   tool,\n\n  no   watermark at all!  ", "Great tool, no watermark at all!", false, false, false},
		{"html stripped", "<b>Bold</b> claim <script>alert(1)</script> that is long enough", "Bold claim alert(1) that is long enough", false, false, false},
		{"inline tags vanish", "Removed it in two <b>seconds</b>, really.", "Removed it in two seconds, really.", false, false, false},
		{"block tags separate words", "First line<br>second line<p>third para</p>", "First line second line third para", false, false, false},
		{"encoded html stripped", "&lt;img src=x onerror=alert(1)&gt; this is a long enough body", "this is a long enough body", false, false, false},
		{"control and zero-width dropped", "Nice\u0000 tool\u200b with\u202e no bidi tricks at all", "Nice tool with no bidi tricks at all", false, false, false},
		{"too short", "Great tool!", "Great tool!", true, false, false},
		{"exactly 20", strings.Repeat("a", 20), strings.Repeat("a", 20), false, false, false},
		{"exactly 500", strings.Repeat("я", 500), strings.Repeat("я", 500), false, false, false},
		{"501 too long", strings.Repeat("я", 501), strings.Repeat("я", 501), false, true, false},
		{"url flagged", "See https://example.com for my other work please", "See https://example.com for my other work please", false, false, true},
		{"www flagged", "Visit www.mystudio for more of my work", "Visit www.mystudio for more of my work", false, false, true},
		{"email flagged", "Write me at someone@example.org about this tool", "Write me at someone@example.org about this tool", false, false, true},
		{"bare domain flagged", "Better than othertool.com by a long way honestly", "Better than othertool.com by a long way honestly", false, false, true},
		{"no link", "Removed the background in two seconds, perfect edges.", "Removed the background in two seconds, perfect edges.", false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizeBody(tc.in)
			if got.Body != tc.want || got.TooShort != tc.short || got.TooLong != tc.long || got.HasLink != tc.ln {
				t.Fatalf("NormalizeBody(%q) = %+v, want body %q short %v long %v link %v", tc.in, got, tc.want, tc.short, tc.long, tc.ln)
			}
		})
	}
}

func TestDisplayName(t *testing.T) {
	cases := []struct{ mode, full, want string }{
		{DisplayNameInitial, "Mitch Wintrow", "Mitch W."},
		{DisplayNameInitial, "  ana  maria  da silva ", "ana S."},
		{DisplayNameInitial, "Alina", "Alina"},
		{DisplayNameInitial, "Юрий гагарин", "Юрий Г."},
		{DisplayFirstName, "Mitch Wintrow", "Mitch"},
		{DisplayAnonymous, "Mitch Wintrow", ""},
		{DisplayNameInitial, "", ""},
		{DisplayNameInitial, "<b>Evil</b> Name", "Evil N."},
	}
	for _, tc := range cases {
		if got := DisplayName(tc.mode, tc.full); got != tc.want {
			t.Errorf("DisplayName(%s, %q) = %q, want %q", tc.mode, tc.full, got, tc.want)
		}
	}
	if !IsDisplayMode("first_name") || IsDisplayMode("full") {
		t.Error("display modes")
	}
}

func TestNormalizeRole(t *testing.T) {
	if r, ok := NormalizeRole("  Wedding   videographer "); !ok || r != "Wedding videographer" {
		t.Errorf("role = %q %v", r, ok)
	}
	if _, ok := NormalizeRole(strings.Repeat("x", 41)); ok {
		t.Error("41 characters must be refused")
	}
	if r, ok := NormalizeRole(strings.Repeat("ж", 40)); !ok || r == "" {
		t.Error("40 characters is fine")
	}
}
