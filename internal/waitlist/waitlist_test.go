package waitlist

import (
	"strings"
	"testing"
	"time"
)

func TestNormalizeEmail(t *testing.T) {
	ok := map[string]string{
		"  Ada@Example.COM ":     "ada@example.com",
		"a.b+tag@sub.example.io": "a.b+tag@sub.example.io",
		"x@y.co":                 "x@y.co",
	}
	for in, want := range ok {
		got, valid := NormalizeEmail(in)
		if !valid || got != want {
			t.Errorf("NormalizeEmail(%q) = %q %v, want %q", in, got, valid, want)
		}
	}
	for _, in := range []string{
		"", "ada", "ada@", "@example.com", "ada@example", "ada@.example.com", "ada@example.com.",
		"ada@exa..mple.com", "Ada <ada@example.com>", "ada@example.com, bob@example.com",
		"ada @example.com", "ada@example.com\r\nBcc: x@y.z", strings.Repeat("a", 250) + "@x.co",
	} {
		if got, valid := NormalizeEmail(in); valid {
			t.Errorf("NormalizeEmail(%q) accepted as %q", in, got)
		}
	}
}

func TestParsePlatforms(t *testing.T) {
	p, ok := ParsePlatforms([]string{"Android", "ios", "android", "blackberry"})
	if !ok || !p.Android || !p.IOS {
		t.Errorf("got %+v %v", p, ok)
	}
	if p, ok := ParsePlatforms([]string{"iphone"}); !ok || p.Android || !p.IOS {
		t.Errorf("iphone: %+v %v", p, ok)
	}
	for _, in := range [][]string{nil, {}, {"windows"}, {""}} {
		if _, ok := ParsePlatforms(in); ok {
			t.Errorf("%v must be refused", in)
		}
	}
	if got := (Platforms{Android: true, IOS: true}).List(); strings.Join(got, ",") != "android,ios" {
		t.Errorf("List = %v", got)
	}
	if got := (Platforms{IOS: true}).Union(Platforms{Android: true}); !got.Android || !got.IOS {
		t.Errorf("Union = %+v", got)
	}
}

func TestNormalizeSource(t *testing.T) {
	for in, want := range map[string]string{"footer": SourceFooter, " FOOTER ": SourceFooter, "home": SourceHome, "": SourceHome, "x": SourceHome} {
		if got := NormalizeSource(in); got != want {
			t.Errorf("NormalizeSource(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTokensAreRandomAndOnlyTheHashIsStored(t *testing.T) {
	tok, hash, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	if !PlausibleToken(tok) || len(tok) != 43 {
		t.Errorf("token %q is not a 32-byte base64url token", tok)
	}
	if len(hash) != 64 || hash != HashToken(tok) || strings.Contains(hash, tok) {
		t.Errorf("hash %q", hash)
	}
	tok2, _, _ := NewToken()
	if tok2 == tok {
		t.Error("two tokens are equal")
	}
	for _, bad := range []string{"", "short", strings.Repeat("a", 42), strings.Repeat("a", 44), strings.Repeat("!", 43), "' OR 1=1 --" + strings.Repeat("a", 32)} {
		if PlausibleToken(bad) {
			t.Errorf("%q accepted as a token", bad)
		}
	}
}

// The ticket's decision 3: a repeat request never changes a confirmed row and
// resends to an unconfirmed one at most every 10 minutes, 3 emails in all.
func TestDecideRepeat(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		e    Existing
		want Action
	}{
		{"confirmed is left alone", Existing{Confirmed: true, ConfirmSentAt: now.Add(-48 * time.Hour), ConfirmSends: 1}, ActionNone},
		{"unconfirmed, inside the window", Existing{ConfirmSentAt: now.Add(-9 * time.Minute), ConfirmSends: 1}, ActionNone},
		{"unconfirmed, past the window", Existing{ConfirmSentAt: now.Add(-11 * time.Minute), ConfirmSends: 1}, ActionResent},
		{"unconfirmed, at the cap", Existing{ConfirmSentAt: now.Add(-time.Hour), ConfirmSends: MaxConfirmSends}, ActionNone},
	}
	for _, tc := range cases {
		if got := DecideRepeat(tc.e, now); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	if ActionNone.SendsEmail() || !ActionInserted.SendsEmail() || !ActionResent.SendsEmail() {
		t.Error("SendsEmail")
	}
}

func TestRetentionWindows(t *testing.T) {
	if UnconfirmedRetention != 7*24*time.Hour || MaxRetentionMonths != 24 {
		t.Errorf("windows %v / %d months", UnconfirmedRetention, MaxRetentionMonths)
	}
	created := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	if got := ExpiresAt(created); !got.Equal(time.Date(2028, 12, 10, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("ExpiresAt = %v", got)
	}
}
