// Package feedback holds the pure rules of MM164 tool feedback
// (docs/design/TOOL_FEEDBACK.md §3-§5, ADR-0023): the closed enums (kind,
// verdict, general kind, surface, inbox status), the reason vocabulary per
// verdict, body and email normalisation, the page path, the input size bucket
// and the job error class. No I/O: the store (internal/telemetry
// feedback_store.go) and the handlers (internal/handlers feedback.go) call it.
//
// Body text uses the reviews normaliser (internal/reviews text.go) so the two
// features strip HTML, control characters and whitespace the same way.
package feedback

import (
	"net/mail"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/mrrobotisreal/media_manipulator_api/internal/analyticsemit"
	"github.com/mrrobotisreal/media_manipulator_api/internal/reviews"
)

// Kinds (mm_tool_feedback.kind).
const (
	KindResult  = "result"
	KindGeneral = "general"
)

// Verdicts (mm_tool_feedback.verdict; NULL for a general record).
const (
	VerdictUp     = "up"
	VerdictDown   = "down"
	VerdictFailed = "failed"
)

// IsVerdict reports whether v is a known verdict.
func IsVerdict(v string) bool { return v == VerdictUp || v == VerdictDown || v == VerdictFailed }

// General kinds (mm_tool_feedback.general_kind; only for a general record).
const (
	GeneralIdea    = "idea"
	GeneralProblem = "problem"
	GeneralOther   = "other"
)

// IsGeneralKind reports whether k is a known general kind.
func IsGeneralKind(k string) bool {
	return k == GeneralIdea || k == GeneralProblem || k == GeneralOther
}

// Surfaces (mm_tool_feedback.surface). The first five are result surfaces
// (PUT /api/feedback/jobs/:jobId), the last two the general box's entries.
const (
	SurfaceResult       = "result"
	SurfaceStudioExport = "studio_export"
	SurfacePhotoExport  = "photo_export"
	SurfaceVectorExport = "vector_export"
	SurfaceFailed       = "failed"
	SurfaceFooter       = "footer"
	SurfaceAccount      = "account"
)

// IsResultSurface reports whether s is a surface a job answer may carry.
func IsResultSurface(s string) bool {
	switch s {
	case SurfaceResult, SurfaceStudioExport, SurfacePhotoExport, SurfaceVectorExport, SurfaceFailed:
		return true
	}
	return false
}

// IsGeneralSurface reports whether s is an entry of the general box.
func IsGeneralSurface(s string) bool { return s == SurfaceFooter || s == SurfaceAccount }

// Inbox statuses (mm_tool_feedback.status).
const (
	StatusNew      = "new"
	StatusRead     = "read"
	StatusActioned = "actioned"
	StatusArchived = "archived"
)

// IsStatus reports whether s is an inbox status.
func IsStatus(s string) bool {
	return s == StatusNew || s == StatusRead || s == StatusActioned || s == StatusArchived
}

// Reason keys (design §3.4). The UI localises them as feedback.reasons.<key>
// and groups the down reasons by tool family; the API validates against the
// closed vocabulary per verdict, not per family (the slug -> family table is
// the UI's).
const (
	ReasonQuality        = "quality"
	ReasonNotExpected    = "not_expected"
	ReasonTooSlow        = "too_slow"
	ReasonWrongSettings  = "wrong_settings"
	ReasonOther          = "other"
	ReasonArtifacts      = "artifacts"       // AI image family
	ReasonAudioArtifacts = "audio_artifacts" // audio AI family
	ReasonInaccurateText = "inaccurate_text" // transcription, captions, summary
	ReasonExportMismatch = "export_mismatch" // editors' exports
	ReasonFailedOnFile   = "failed_on_file"
	ReasonTooLong        = "too_long"
	ReasonUnhelpfulError = "unhelpful_error"
)

// DownReasons is every reason a thumbs-down may carry: the common set plus each
// family's extra.
var DownReasons = []string{
	ReasonQuality, ReasonNotExpected, ReasonTooSlow, ReasonWrongSettings, ReasonOther,
	ReasonArtifacts, ReasonAudioArtifacts, ReasonInaccurateText, ReasonExportMismatch,
}

// FailedReasons is the failed-job set.
var FailedReasons = []string{ReasonFailedOnFile, ReasonTooLong, ReasonUnhelpfulError, ReasonOther}

// AllReasons is the whole closed vocabulary (the admin list's reason filter).
func AllReasons() []string {
	seen := map[string]bool{}
	var out []string
	for _, set := range [][]string{DownReasons, FailedReasons} {
		for _, r := range set {
			if !seen[r] {
				seen[r] = true
				out = append(out, r)
			}
		}
	}
	return out
}

// IsReason reports whether r is in the closed vocabulary.
func IsReason(r string) bool {
	for _, k := range AllReasons() {
		if k == r {
			return true
		}
	}
	return false
}

// NormalizeReasons validates reasons for a verdict: up carries none, down any of
// DownReasons, failed any of FailedReasons. Duplicates are folded and the
// result is sorted (stable storage, stable comparisons). bad is the first key
// that is not allowed ("" when ok).
func NormalizeReasons(verdict string, in []string) (out []string, bad string, ok bool) {
	var allowed []string
	switch verdict {
	case VerdictDown:
		allowed = DownReasons
	case VerdictFailed:
		allowed = FailedReasons
	case VerdictUp:
		allowed = nil
	default:
		return nil, "", false
	}
	seen := map[string]bool{}
	out = []string{}
	for _, r := range in {
		r = strings.TrimSpace(r)
		if !contains(allowed, r) {
			return nil, r, false
		}
		if !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	sort.Strings(out)
	return out, "", true
}

func contains(set []string, v string) bool {
	for _, s := range set {
		if s == v {
			return true
		}
	}
	return false
}

// Body limits (design §3.1, §3.3). The column CHECK is 1200 as headroom.
const (
	BodyMax        = 1000
	GeneralBodyMin = 10
	EmailMax       = 254
	PagePathMax    = 200
)

// Body is a normalised feedback text.
type Body struct {
	// Text is "" when nothing is left after normalisation.
	Text    string
	HasLink bool
	Runes   int
}

// NormalizeBody normalises a submitted text the way reviews do (trimmed,
// whitespace collapsed, HTML and control characters stripped) and flags a URL
// or email (a moderation hint only).
func NormalizeBody(raw string) Body {
	t := reviews.NormalizeText(raw)
	return Body{Text: t, HasLink: t != "" && reviews.HasLink(t), Runes: utf8.RuneCountInString(t)}
}

// TooLong reports whether the body is over BodyMax characters.
func (b Body) TooLong() bool { return b.Runes > BodyMax }

// NormalizeEmail trims and lowercases the domain part of an optional reply
// address. ok=false when it is not a plain address (no display name, a dotted
// domain, at most 254 characters). "" in gives "", true.
func NormalizeEmail(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", true
	}
	if len(s) > EmailMax || strings.ContainsAny(s, " \t\r\n<>,;\"") {
		return "", false
	}
	addr, err := mail.ParseAddress(s)
	if err != nil || addr.Name != "" || addr.Address != s {
		return "", false
	}
	at := strings.LastIndexByte(s, '@')
	if at <= 0 {
		return "", false
	}
	domain := strings.ToLower(s[at+1:])
	if !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return "", false
	}
	return s[:at+1] + domain, true
}

// NormalizePagePath keeps the path of a site URL the general box was sent
// from: it must start with "/", the query string and fragment are dropped, and
// control or whitespace characters refuse it. At most 200 characters (longer is
// cut at a rune boundary). ok=false refuses it; "" in gives "", true.
func NormalizePagePath(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", true
	}
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	if !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || !utf8.ValidString(s) {
		return "", false
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) {
			return "", false
		}
	}
	if utf8.RuneCountInString(s) > PagePathMax {
		s = string([]rune(s)[:PagePathMax])
	}
	return s, true
}

// Input size buckets (mm_tool_feedback.input_size_bucket; binary units, like
// the tier byte caps).
const (
	SizeUnder10MB  = "<10MB"
	Size10To100MB  = "10-100MB"
	Size100MBTo1GB = "100MB-1GB"
	SizeOver1GB    = ">1GB"
)

const mib = int64(1024 * 1024)

// SizeBucket buckets an input size. Unknown (<= 0) is "".
func SizeBucket(bytes int64) string {
	switch {
	case bytes <= 0:
		return ""
	case bytes < 10*mib:
		return SizeUnder10MB
	case bytes < 100*mib:
		return Size10To100MB
	case bytes < 1024*mib:
		return Size100MBTo1GB
	default:
		return SizeOver1GB
	}
}

// ErrorCode is the job_error_code stored for a failed job: the closed class
// analyticsemit.ErrorType gives its error message (timeout, unsupported_input,
// corrupt_input, out_of_memory, disk, gpu, upstream, cancelled, too_large,
// tool_failure, unknown). The raw message never leaves mm_conversion_jobs:
// it can hold a path with the user's filename. "" for a job that did not fail.
func ErrorCode(jobStatus, errorMessage string) string {
	if jobStatus != "failed" {
		return ""
	}
	return analyticsemit.ErrorType(errorMessage)
}

// Tiers stored on a record (mm_tool_feedback.tier).
const (
	TierAnonymous = "anonymous"
	TierFree      = "free"
	TierPremium   = "premium"
	TierPro       = "pro"
)

// StoredTier maps the caller's resolved tier onto the column domain: operator
// is stored as pro (like analytics), an unknown value as free when signed in
// and anonymous otherwise.
func StoredTier(tier string, signedIn bool) string {
	switch tier {
	case "operator", TierPro:
		return TierPro
	case TierPremium, TierFree:
		return tier
	case TierAnonymous:
		if !signedIn {
			return TierAnonymous
		}
	}
	if signedIn {
		return TierFree
	}
	return TierAnonymous
}

// VerdictFitsJob is the verdict / job-status coupling: failed needs a failed
// job, up and down a completed one.
func VerdictFitsJob(verdict, jobStatus string) bool {
	switch verdict {
	case VerdictFailed:
		return jobStatus == "failed"
	case VerdictUp, VerdictDown:
		return jobStatus == "completed"
	}
	return false
}

// DownRate is down / (up + down), the satisfaction figure of the admin summary
// (failure reports are counted apart: they are about a failure, not about a
// result's quality). nil when there is no up or down vote.
func DownRate(up, down int) *float64 {
	if up+down <= 0 {
		return nil
	}
	r := float64(down) / float64(up+down)
	return &r
}

// ReasonCount is one reason and how often it was picked.
type ReasonCount struct {
	Reason string `json:"reason"`
	Count  int    `json:"count"`
}

// TopReasons returns the n most picked reasons, most first; a tie is broken by
// the key so the order is stable.
func TopReasons(counts map[string]int, n int) []ReasonCount {
	out := make([]ReasonCount, 0, len(counts))
	for r, c := range counts {
		if c > 0 {
			out = append(out, ReasonCount{Reason: r, Count: c})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Reason < out[j].Reason
	})
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// ShouldNotify is the tool_feedback_received rule (ticket decision 7): a row is
// written on insert when the record has text or is a failure report, and on an
// update the first time text appears (the previous row had none).
func ShouldNotify(created, prevHadText, hasText bool, verdict string) bool {
	if created {
		return hasText || verdict == VerdictFailed
	}
	return hasText && !prevHadText
}
