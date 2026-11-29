package reviews

import (
	"html"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Body limits (design §4.2, ticket decision 5). The column CHECK is 600 as
// headroom; a body is 20-500 characters when present.
const (
	BodyMin = 20
	BodyMax = 500
	RoleMax = 40
)

var (
	// blockTagRe tags become a space ("a<br>b" stays two words); every other
	// tag vanishes ("<b>seconds</b>." stays "seconds.").
	blockTagRe = regexp.MustCompile(`(?is)</?(br|p|div|li|ul|ol|h[1-6]|tr|td|th|table|blockquote|pre|hr|section|article)\b[^>]*>`)
	htmlTagRe  = regexp.MustCompile(`(?s)<[^>]*>`)
	// linkRe flags a URL, a bare domain with a path or a common TLD, or an
	// email address. It is a moderation hint, not a filter.
	linkRe = regexp.MustCompile(`(?i)(https?://|www\.|[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}|\b[a-z0-9-]+\.(com|net|org|io|co|app|dev|me|ly|gg|xyz|info|biz|ru|de|uk)\b)`)
)

// NormalizeText strips HTML tags (and decodes entities so an encoded tag
// cannot survive), drops control and format characters (zero-width, bidi
// overrides), collapses every run of whitespace to one space, and trims.
func NormalizeText(s string) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	strip := func(s string) string {
		return htmlTagRe.ReplaceAllString(blockTagRe.ReplaceAllString(s, " "), "")
	}
	for i := 0; i < 2; i++ { // twice: "&lt;b&gt;" decodes to a tag
		s = html.UnescapeString(strip(s))
	}
	s = strip(s)
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for _, r := range s {
		switch {
		case unicode.IsSpace(r):
			space = true
			continue
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), r == '<', r == '>':
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	return b.String()
}

// BodyResult is a normalised body.
type BodyResult struct {
	// Body is "" for a star-only answer.
	Body    string
	HasLink bool
	// TooShort / TooLong report a length outside 20-500 characters.
	TooShort bool
	TooLong  bool
}

// NormalizeBody normalises a submitted body and checks its length.
func NormalizeBody(raw string) BodyResult {
	body := NormalizeText(raw)
	n := utf8.RuneCountInString(body)
	return BodyResult{
		Body:     body,
		HasLink:  body != "" && linkRe.MatchString(body),
		TooShort: n > 0 && n < BodyMin,
		TooLong:  n > BodyMax,
	}
}

// HasLink reports whether s carries a URL or email pattern.
func HasLink(s string) bool { return linkRe.MatchString(s) }

// Display modes (mm_reviews.display_mode).
const (
	DisplayNameInitial = "name_initial"
	DisplayFirstName   = "first_name"
	DisplayAnonymous   = "anonymous"
)

// IsDisplayMode reports whether m is a known display mode.
func IsDisplayMode(m string) bool {
	return m == DisplayNameInitial || m == DisplayFirstName || m == DisplayAnonymous
}

// DisplayName renders the snapshot shown on the card from the account's
// display name: "Mitch W." (name_initial), "Mitch" (first_name), "" for
// anonymous or when no name is known (the card then shows "Anonymous").
func DisplayName(mode, fullName string) string {
	parts := strings.Fields(NormalizeText(fullName))
	if mode == DisplayAnonymous || len(parts) == 0 {
		return ""
	}
	first := truncateRunes(parts[0], 60)
	if mode == DisplayFirstName || len(parts) == 1 {
		return first
	}
	last, _ := utf8.DecodeRuneInString(parts[len(parts)-1])
	return first + " " + string(unicode.ToUpper(last)) + "."
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// NormalizeRole is the optional role line: normalised, ≤ 40 characters
// (longer is refused, never cut). ok=false means too long.
func NormalizeRole(raw string) (string, bool) {
	r := NormalizeText(raw)
	return r, utf8.RuneCountInString(r) <= RoleMax
}
