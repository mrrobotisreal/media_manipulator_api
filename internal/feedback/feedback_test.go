package feedback

import (
	"strings"
	"testing"
)

// Design §3.4: the closed vocabulary per verdict.
func TestNormalizeReasonsPerVerdict(t *testing.T) {
	cases := []struct {
		name    string
		verdict string
		in      []string
		want    string // joined, or "!bad" for a refusal naming bad
		ok      bool
	}{
		{"up carries none", VerdictUp, nil, "", true},
		{"up refuses a reason", VerdictUp, []string{"quality"}, "!quality", false},
		{"down common", VerdictDown, []string{"too_slow", "quality"}, "quality,too_slow", true},
		{"down family extras", VerdictDown, []string{"artifacts", "audio_artifacts", "inaccurate_text", "export_mismatch"}, "artifacts,audio_artifacts,export_mismatch,inaccurate_text", true},
		{"down folds duplicates", VerdictDown, []string{"other", "other", " other "}, "other", true},
		{"down refuses a failed reason", VerdictDown, []string{"failed_on_file"}, "!failed_on_file", false},
		{"down refuses an unknown key", VerdictDown, []string{"Quality"}, "!Quality", false},
		{"failed set", VerdictFailed, []string{"unhelpful_error", "failed_on_file", "too_long", "other"}, "failed_on_file,other,too_long,unhelpful_error", true},
		{"failed refuses a down reason", VerdictFailed, []string{"quality"}, "!quality", false},
		{"unknown verdict", "meh", nil, "", false},
	}
	for _, tc := range cases {
		got, bad, ok := NormalizeReasons(tc.verdict, tc.in)
		if ok != tc.ok {
			t.Errorf("%s: ok = %v", tc.name, ok)
			continue
		}
		if strings.HasPrefix(tc.want, "!") {
			if bad != tc.want[1:] {
				t.Errorf("%s: bad = %q", tc.name, bad)
			}
			continue
		}
		if ok && strings.Join(got, ",") != tc.want {
			t.Errorf("%s: got %v", tc.name, got)
		}
		if ok && got == nil {
			t.Errorf("%s: an empty set is [] not nil", tc.name)
		}
	}
	if len(AllReasons()) != 12 || !IsReason("unhelpful_error") || IsReason("nope") {
		t.Errorf("vocabulary = %v", AllReasons())
	}
}

func TestEnums(t *testing.T) {
	for _, v := range []string{"up", "down", "failed"} {
		if !IsVerdict(v) {
			t.Error(v)
		}
	}
	for _, s := range []string{"result", "studio_export", "photo_export", "vector_export", "failed"} {
		if !IsResultSurface(s) || IsGeneralSurface(s) {
			t.Error(s)
		}
	}
	for _, s := range []string{"footer", "account"} {
		if !IsGeneralSurface(s) || IsResultSurface(s) {
			t.Error(s)
		}
	}
	for _, k := range []string{"idea", "problem", "other"} {
		if !IsGeneralKind(k) {
			t.Error(k)
		}
	}
	for _, s := range []string{"new", "read", "actioned", "archived"} {
		if !IsStatus(s) {
			t.Error(s)
		}
	}
	if IsVerdict("") || IsGeneralKind("bug") || IsStatus("done") || IsResultSurface("link") {
		t.Error("closed sets accept outsiders")
	}
}

// Ticket decision 4: failed needs a failed job, up/down a completed one.
func TestVerdictFitsJob(t *testing.T) {
	cases := []struct {
		v, status string
		want      bool
	}{
		{"up", "completed", true}, {"down", "completed", true}, {"failed", "failed", true},
		{"up", "failed", false}, {"down", "processing", false}, {"failed", "completed", false},
		{"failed", "cancelled", false}, {"up", "", false}, {"x", "completed", false},
	}
	for _, tc := range cases {
		if got := VerdictFitsJob(tc.v, tc.status); got != tc.want {
			t.Errorf("%s on %s = %v", tc.v, tc.status, got)
		}
	}
}

func TestNormalizeBody(t *testing.T) {
	b := NormalizeBody("  The <b>edges</b>\n\n are   jagged  ")
	if b.Text != "The edges are jagged" || b.HasLink || b.Runes != 20 || b.TooLong() {
		t.Errorf("body = %+v", b)
	}
	if !NormalizeBody("see https://example.com").HasLink {
		t.Error("a link is flagged")
	}
	if !NormalizeBody(strings.Repeat("ж", 1001)).TooLong() || NormalizeBody(strings.Repeat("ж", 1000)).TooLong() {
		t.Error("1000 characters, counted as runes")
	}
	if NormalizeBody("<p></p>  ").Text != "" {
		t.Error("an empty body normalises to empty")
	}
}

func TestNormalizeEmail(t *testing.T) {
	cases := map[string]string{
		"":                      "",
		" ann@Example.COM ":     "ann@example.com",
		"Ann <ann@example.com>": "!",
		"ann@localhost":         "!",
		"not an email":          "!",
		"a,b@example.com":       "!",
		"ann@example.com.":      "!",
	}
	for in, want := range cases {
		got, ok := NormalizeEmail(in)
		if want == "!" {
			if ok {
				t.Errorf("%q accepted as %q", in, got)
			}
			continue
		}
		if !ok || got != want {
			t.Errorf("%q = %q %v", in, got, ok)
		}
	}
	if _, ok := NormalizeEmail(strings.Repeat("a", 250) + "@example.com"); ok {
		t.Error("over 254 characters")
	}
}

func TestNormalizePagePath(t *testing.T) {
	cases := map[string]string{
		"":                                    "",
		"/tools/compress-video?utm=x#top":     "/tools/compress-video",
		" /account?tab=overview ":             "/account",
		"https://evil.example/tools":          "!",
		"//evil.example":                      "!",
		"tools/x":                             "!",
		"/a b":                                "!",
		"/ok​":                                "!",
		"/" + strings.Repeat("p", 300) + "?q": "/" + strings.Repeat("p", 199),
	}
	for in, want := range cases {
		got, ok := NormalizePagePath(in)
		if want == "!" {
			if ok {
				t.Errorf("%q accepted as %q", in, got)
			}
			continue
		}
		if !ok || got != want {
			t.Errorf("%q = %q %v", in, got, ok)
		}
	}
}

func TestSizeBucket(t *testing.T) {
	const m = 1024 * 1024
	cases := map[int64]string{0: "", -1: "", 1: "<10MB", 10*m - 1: "<10MB", 10 * m: "10-100MB", 100*m - 1: "10-100MB",
		100 * m: "100MB-1GB", 1024*m - 1: "100MB-1GB", 1024 * m: ">1GB", 5 * 1024 * m: ">1GB"}
	for in, want := range cases {
		if got := SizeBucket(in); got != want {
			t.Errorf("%d = %q, want %q", in, got, want)
		}
	}
}

func TestErrorCodeAndTier(t *testing.T) {
	if ErrorCode("completed", "timeout") != "" {
		t.Error("only a failed job has an error code")
	}
	if got := ErrorCode("failed", "open /srv/uploads/x/tax_return_2025.pdf: context deadline exceeded"); got != "timeout" {
		t.Errorf("classified = %q (never the raw message)", got)
	}
	if ErrorCode("failed", "") != "unknown" {
		t.Error("no message = unknown")
	}
	cases := []struct {
		tier     string
		signedIn bool
		want     string
	}{
		{"operator", true, "pro"}, {"pro", true, "pro"}, {"premium", true, "premium"}, {"free", true, "free"},
		{"anonymous", false, "anonymous"}, {"", false, "anonymous"}, {"", true, "free"}, {"anonymous", true, "free"},
	}
	for _, tc := range cases {
		if got := StoredTier(tc.tier, tc.signedIn); got != tc.want {
			t.Errorf("StoredTier(%q, %v) = %q", tc.tier, tc.signedIn, got)
		}
	}
}

// Summary maths: down_rate = down / (up + down); top three reasons, ties by key.
func TestDownRateAndTopReasons(t *testing.T) {
	if DownRate(0, 0) != nil {
		t.Error("no votes = nil")
	}
	if r := DownRate(3, 1); r == nil || *r != 0.25 {
		t.Errorf("3 up 1 down = %v", r)
	}
	if r := DownRate(0, 2); r == nil || *r != 1 {
		t.Errorf("all down = %v", r)
	}
	top := TopReasons(map[string]int{"quality": 4, "too_slow": 4, "other": 1, "artifacts": 6, "zero": 0}, 3)
	if len(top) != 3 || top[0] != (ReasonCount{"artifacts", 6}) || top[1] != (ReasonCount{"quality", 4}) || top[2] != (ReasonCount{"too_slow", 4}) {
		t.Errorf("top = %+v", top)
	}
	if got := TopReasons(nil, 3); got == nil || len(got) != 0 {
		t.Error("no reasons = []")
	}
}

// Ticket decision 7: the outbox row is written for text or a failure, on insert
// and the first time text is added; a quiet vote never.
func TestShouldNotify(t *testing.T) {
	cases := []struct {
		name                       string
		created, prevText, hasText bool
		verdict                    string
		want                       bool
	}{
		{"quiet up", true, false, false, "up", false},
		{"bare down", true, false, false, "down", false},
		{"down with text", true, false, true, "down", true},
		{"failed without text", true, false, false, "failed", true},
		{"general (always text)", true, false, true, "", true},
		{"text added later", false, false, true, "down", true},
		{"text edited", false, true, true, "down", false},
		{"vote changed, no text", false, false, false, "up", false},
		{"failed updated, no text", false, false, false, "failed", false},
	}
	for _, tc := range cases {
		if got := ShouldNotify(tc.created, tc.prevText, tc.hasText, tc.verdict); got != tc.want {
			t.Errorf("%s = %v", tc.name, got)
		}
	}
}
