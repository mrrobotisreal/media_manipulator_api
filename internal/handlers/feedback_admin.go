package handlers

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/mrrobotisreal/media_manipulator_api/internal/feedback"
	"github.com/mrrobotisreal/media_manipulator_api/internal/reviews"
	"github.com/mrrobotisreal/media_manipulator_api/internal/telemetry"
)

// MM164 admin routes for tool feedback, on the existing /api/admin group (the
// MM149 allowlist and the admin-project auth of its follow-up; everyone else
// gets the router's own 404). Mounted only when FEEDBACK_ENABLED, like the user
// routes, so a dark feature leaves no trace.
//
//	GET   /admin/feedback          ?kind=&verdict=&tool=&reason=&status=&since=&has_text=&cursor=&limit=
//	PATCH /admin/feedback/:id      {status?, admin_note?}
//	GET   /admin/feedback/summary  ?days=7|30|90

// RegisterAdminFeedbackRoutes mounts the admin routes on the admin group. A nil
// or disabled handler mounts nothing.
func RegisterAdminFeedbackRoutes(admin gin.IRouter, h *FeedbackHandler) {
	if !h.Enabled() {
		return
	}
	admin.GET("/feedback", h.AdminList)
	admin.GET("/feedback/summary", h.AdminSummary)
	admin.PATCH("/feedback/:id", h.AdminPatch)
}

const (
	adminFeedbackDefLimit = 50
	adminFeedbackMaxLimit = 100
	adminNoteMax          = 2000
)

// adminFeedbackJSON is the full record for the inbox. author_email is the
// signed-in author's current email (null for a guest or an anonymised row).
type adminFeedbackJSON struct {
	ID              string   `json:"id"`
	Kind            string   `json:"kind"`
	Verdict         *string  `json:"verdict"`
	GeneralKind     *string  `json:"general_kind"`
	Reasons         []string `json:"reasons"`
	Body            *string  `json:"body"`
	ReplyEmail      *string  `json:"reply_email"`
	JobID           *string  `json:"job_id"`
	Tool            *string  `json:"tool"`
	Mode            *string  `json:"mode"`
	MediaKind       *string  `json:"media_kind"`
	JobStatus       *string  `json:"job_status"`
	JobErrorCode    *string  `json:"job_error_code"`
	DurationMS      *int     `json:"duration_ms"`
	InputSizeBucket *string  `json:"input_size_bucket"`
	PagePath        *string  `json:"page_path"`
	Surface         string   `json:"surface"`
	UserID          *string  `json:"user_id"`
	IsGuest         bool     `json:"is_guest"`
	Tier            string   `json:"tier"`
	Locale          string   `json:"locale"`
	Status          string   `json:"status"`
	AdminNote       *string  `json:"admin_note"`
	HasLink         bool     `json:"has_link"`
	CreatedAt       string   `json:"created_at"`
	UpdatedAt       string   `json:"updated_at"`
	AuthorEmail     *string  `json:"author_email"`
}

func toAdminFeedbackJSON(f *telemetry.ToolFeedback, authorEmail string) adminFeedbackJSON {
	reasons := f.Reasons
	if reasons == nil {
		reasons = []string{}
	}
	return adminFeedbackJSON{
		ID: f.ID, Kind: f.Kind, Verdict: strOrNil(f.Verdict), GeneralKind: strOrNil(f.GeneralKind), Reasons: reasons,
		Body: strOrNil(f.Body), ReplyEmail: strOrNil(f.ReplyEmail), JobID: strOrNil(f.JobID), Tool: strOrNil(f.Tool),
		Mode: strOrNil(f.Mode), MediaKind: strOrNil(f.MediaKind), JobStatus: strOrNil(f.JobStatus),
		JobErrorCode: strOrNil(f.JobErrorCode), DurationMS: f.DurationMS, InputSizeBucket: strOrNil(f.InputSizeBucket),
		PagePath: strOrNil(f.PagePath), Surface: f.Surface, UserID: strOrNil(f.UserID), IsGuest: f.UserID == "",
		Tier: f.Tier, Locale: f.Locale, Status: f.Status, AdminNote: strOrNil(f.AdminNote), HasLink: f.HasLink,
		CreatedAt: timeRFC(f.CreatedAt), UpdatedAt: timeRFC(f.UpdatedAt), AuthorEmail: strOrNil(authorEmail),
	}
}

// encodeFeedbackCursor / decodeFeedbackCursor: an opaque base64url of
// "<created_at RFC3339Nano>|<id>".
func encodeFeedbackCursor(f telemetry.ToolFeedback) string {
	return base64.RawURLEncoding.EncodeToString([]byte(f.CreatedAt.UTC().Format(time.RFC3339Nano) + "|" + f.ID))
}

func decodeFeedbackCursor(s string) (*telemetry.FeedbackCursor, bool) {
	c, ok := decodeReviewCursor(s)
	if !ok {
		return nil, false
	}
	return &telemetry.FeedbackCursor{CreatedAt: c.CreatedAt, ID: c.ID}, true
}

// parseAdminFeedbackFilter reads the list query; it writes the 400 itself.
func parseAdminFeedbackFilter(c *gin.Context) (telemetry.FeedbackFilter, *telemetry.FeedbackCursor, bool) {
	var f telemetry.FeedbackFilter
	switch k := c.Query("kind"); k {
	case "", feedback.KindResult, feedback.KindGeneral:
		f.Kind = k
	default:
		badAdminQuery(c, "kind")
		return f, nil, false
	}
	if v := c.Query("verdict"); v != "" {
		if !feedback.IsVerdict(v) {
			badAdminQuery(c, "verdict")
			return f, nil, false
		}
		f.Verdict = v
	}
	if v := strings.TrimSpace(c.Query("tool")); v != "" {
		if !reviewToolRe.MatchString(v) {
			badAdminQuery(c, "tool")
			return f, nil, false
		}
		f.Tool = v
	}
	if v := c.Query("reason"); v != "" {
		if !feedback.IsReason(v) {
			badAdminQuery(c, "reason")
			return f, nil, false
		}
		f.Reason = v
	}
	if v := c.Query("status"); v != "" {
		if !feedback.IsStatus(v) {
			badAdminQuery(c, "status")
			return f, nil, false
		}
		f.Status = v
	}
	if v := c.Query("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			if t, err = time.Parse("2006-01-02", v); err != nil {
				badAdminQuery(c, "since")
				return f, nil, false
			}
		}
		f.Since = &t
	}
	if v := c.Query("has_text"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			badAdminQuery(c, "has_text")
			return f, nil, false
		}
		f.HasText = &b
	}
	f.Limit = adminFeedbackDefLimit
	if v := c.Query("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			badAdminQuery(c, "limit")
			return f, nil, false
		}
		f.Limit = min(n, adminFeedbackMaxLimit)
	}
	var cur *telemetry.FeedbackCursor
	if v := c.Query("cursor"); v != "" {
		var ok bool
		if cur, ok = decodeFeedbackCursor(v); !ok {
			badAdminQuery(c, "cursor")
			return f, nil, false
		}
	}
	return f, cur, true
}

// AdminList handles GET /api/admin/feedback.
//
//	200 {"feedback": [AdminFeedback], "next_cursor": string|null}
//	400 {"error":"invalid_query","field"}
func (h *FeedbackHandler) AdminList(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	f, cur, ok := parseAdminFeedbackFilter(c)
	if !ok {
		return
	}
	want := f.Limit
	f.Limit++ // one extra row says whether there is a next page
	rows, err := h.store.AdminListFeedback(c.Request.Context(), f, cur)
	if err != nil {
		h.unavailable(c, "admin list", err)
		return
	}
	var next *string
	if len(rows) > want {
		rows = rows[:want]
		s := encodeFeedbackCursor(rows[want-1].ToolFeedback)
		next = &s
	}
	out := make([]adminFeedbackJSON, 0, len(rows))
	for i := range rows {
		out = append(out, toAdminFeedbackJSON(&rows[i].ToolFeedback, rows[i].AuthorEmail))
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"feedback": out, "next_cursor": next})
}

// AdminPatch handles PATCH /api/admin/feedback/:id.
//
//	body {status?: new|read|actioned|archived, admin_note?: string|null (≤ 2000)}
//	200  AdminFeedback (author_email null)
//	404  {"error":"feedback_not_found"}
//	422  {"error":"invalid_patch","field"}
func (h *FeedbackHandler) AdminPatch(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	if _, err := uuid.Parse(id); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "feedback_not_found"})
		return
	}
	var raw map[string]json.RawMessage
	if !readFeedbackBody(c, &raw) {
		return
	}
	bad := func(field string) {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "invalid_patch", "field": field})
	}
	if len(raw) == 0 {
		bad("body")
		return
	}
	var p telemetry.FeedbackPatch
	for k, v := range raw {
		switch k {
		case "status":
			var s string
			if err := json.Unmarshal(v, &s); err != nil || !feedback.IsStatus(s) {
				bad(k)
				return
			}
			p.Status = &s
		case "admin_note":
			var s *string
			if err := json.Unmarshal(v, &s); err != nil {
				bad(k)
				return
			}
			p.SetNote = true
			if s != nil {
				note := strings.TrimSpace(reviews.NormalizeText(*s))
				if utf8.RuneCountInString(note) > adminNoteMax {
					bad(k)
					return
				}
				p.AdminNote = note
			}
		default:
			bad(k)
			return
		}
	}
	rec, err := h.store.AdminPatchFeedback(c.Request.Context(), id, p)
	switch {
	case errors.Is(err, telemetry.ErrFeedbackNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "feedback_not_found"})
	case err != nil:
		h.unavailable(c, "admin patch", err)
	default:
		c.JSON(http.StatusOK, toAdminFeedbackJSON(rec, ""))
	}
}

type feedbackToolSummaryJSON struct {
	Tool           string                 `json:"tool"`
	Up             int                    `json:"up"`
	Down           int                    `json:"down"`
	FailedReported int                    `json:"failed_reported"`
	DownRate       *float64               `json:"down_rate"`
	PrevDownRate   *float64               `json:"prev_down_rate"`
	TopReasons     []feedback.ReasonCount `json:"top_reasons"`
	JobsCompleted  int                    `json:"jobs_completed"`
}

// AdminSummary handles GET /api/admin/feedback/summary?days=7|30|90 (default 7).
//
//	200 {"days", "from", "to",
//	     "tools": [{tool, up, down, failed_reported, down_rate|null, prev_down_rate|null,
//	                top_reasons: [{reason, count}] (≤ 3), jobs_completed}],
//	     "totals": {up, down, failed_reported, down_rate|null, prev_down_rate|null, jobs_completed, general},
//	     "new_by_kind": {result, general}}
//
// down_rate = down / (up + down) (failure reports are counted apart); the
// previous period is the `days` before `from`; jobs_completed counts the
// period's completed jobs of the tool in mm_conversion_jobs (response rate =
// (up + down + failed_reported) / jobs_completed). A tool appears when it has a
// result answer in the period ("" = a job whose row named no tool).
func (h *FeedbackHandler) AdminSummary(c *gin.Context) {
	if !h.ready(c) {
		return
	}
	days := 7
	if v := c.Query("days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || (n != 7 && n != 30 && n != 90) {
			badAdminQuery(c, "days")
			return
		}
		days = n
	}
	s, err := h.store.FeedbackSummary(c.Request.Context(), days, h.now())
	if err != nil {
		h.unavailable(c, "admin summary", err)
		return
	}
	tools := make([]feedbackToolSummaryJSON, 0, len(s.Tools))
	for _, t := range s.Tools {
		top := t.TopReasons
		if top == nil {
			top = []feedback.ReasonCount{}
		}
		tools = append(tools, feedbackToolSummaryJSON{Tool: t.Tool, Up: t.Up, Down: t.Down, FailedReported: t.FailedReported,
			DownRate: t.DownRate, PrevDownRate: t.PrevDownRate, TopReasons: top, JobsCompleted: t.JobsCompleted})
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{
		"days": s.Days, "from": timeRFC(s.From), "to": timeRFC(s.To),
		"tools": tools,
		"totals": gin.H{"up": s.Totals.Up, "down": s.Totals.Down, "failed_reported": s.Totals.FailedReported,
			"down_rate": s.Totals.DownRate, "prev_down_rate": s.Totals.PrevDownRate,
			"jobs_completed": s.Totals.JobsCompleted, "general": s.Totals.General},
		"new_by_kind": s.NewByKind,
	})
}
