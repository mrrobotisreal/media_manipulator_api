package connector

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/mrrobotisreal/media_manipulator_api/internal/assistant"
)

// The Darkroom tab's side (moved from the MM184 spike, design §3): the open
// tab keeps a server-sent-event link while the user has a connected app, the
// MCP tools send it commands, and it posts each answer back.

const (
	maxResultBody   = 64 << 10
	maxResultErrors = 8
	maxErrorChars   = 500
	maxLinksPerUser = 8
	pingEvery       = 15 * time.Second
)

var projectIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)

// Status handles GET /api/connector/status: whether this account has a
// connected app (the editor links its tab only then) and its linked tabs.
func (s *Server) Status(c *gin.Context) {
	u := userOf(c)
	rows, err := s.store.ListGrants(c.Request.Context(), u.ID)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "store_unavailable"})
		return
	}
	connected := 0
	for _, g := range rows {
		if g.RefreshExpiresAt == nil || g.RefreshExpiresAt.After(s.now()) {
			connected++
		}
	}
	// public and address (MM209 decision 7): Darkroom's "Connect an AI app"
	// panel shows only when the connector is open to everyone, with the
	// address to paste into the AI app.
	c.JSON(http.StatusOK, gin.H{"enabled": true, "public": s.cfg.Public, "address": s.resource, "connectedApps": connected, "links": s.reg.Links(u.ID)})
}

// stopBody is POST /api/connector/stop.
type stopBody struct {
	LinkID string `json:"linkId"`
}

// Stop handles POST /api/connector/stop: the user pressed Stop on the AI app
// banner of the tab holding linkId. The link ends at once (MM209 decision 3).
func (s *Server) Stop(c *gin.Context) {
	u := userOf(c)
	var b stopBody
	if err := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 4<<10)).Decode(&b); err != nil || b.LinkID == "" || len(b.LinkID) > 64 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_body", "message": "linkId is required"})
		return
	}
	if !s.reg.Stop(u.ID, b.LinkID) {
		c.JSON(http.StatusNotFound, gin.H{"error": "unknown_link"})
		return
	}
	s.log.Info("connector: the user stopped AI apps on a tab")
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// linkedEvent opens the tab's link; replacedEvent ends it when a newer tab
// linked the same project.
type linkedEvent struct {
	Type      string `json:"type"` // "linked"
	LinkID    string `json:"linkId"`
	ProjectID string `json:"projectId"`
}

type replacedEvent struct {
	Type string `json:"type"` // "replaced" | "stopped"
}

const (
	// projectNameHeader carries the open project's name (URI-encoded).
	projectNameHeader = "X-MM-Project-Name"
	maxProjectName    = 120
)

func projectName(h string) string {
	if v, err := url.PathUnescape(h); err == nil {
		return v
	}
	return h
}

func writeData(w gin.ResponseWriter, ev any) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
		return err
	}
	w.Flush()
	return nil
}

// Link handles GET /api/connector/link?projectId=: the tab's server-sent-event
// link. Medi's wire format: `data: {json}` records and `: ping` comments.
func (s *Server) Link(c *gin.Context) {
	u := userOf(c)
	projectID := strings.TrimSpace(c.Query("projectId"))
	if !projectIDRe.MatchString(projectID) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_project_id"})
		return
	}
	if links := s.reg.Links(u.ID); len(links) >= maxLinksPerUser && !linked(links, projectID) {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "too_many_links", "message": fmt.Sprintf("at most %d Darkroom tabs can be linked at once", maxLinksPerUser)})
		return
	}
	// The project's name for list_projects travels in a header, never in the
	// query string (the request log keeps paths and queries).
	name := cleanText(projectName(c.GetHeader(projectNameHeader)), maxProjectName)
	l := s.reg.LinkTab(u.ID, projectID, name)
	defer s.reg.Unlink(l)

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)
	if writeData(c.Writer, linkedEvent{Type: "linked", LinkID: l.ID, ProjectID: projectID}) != nil {
		return
	}
	ping := time.NewTicker(pingEvery)
	defer ping.Stop()
	ctx := c.Request.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.Gone():
			switch {
			case l.Stopped():
				_ = writeData(c.Writer, replacedEvent{Type: "stopped"})
			case l.Replaced():
				_ = writeData(c.Writer, replacedEvent{Type: "replaced"})
			}
			return
		case <-ping.C:
			if _, err := io.WriteString(c.Writer, ": ping\n\n"); err != nil {
				return
			}
			c.Writer.Flush()
		case ev := <-l.Events():
			if writeData(c.Writer, ev) != nil {
				return
			}
		}
	}
}

func linked(ls []LinkInfo, projectID string) bool {
	for _, l := range ls {
		if l.ProjectID == projectID {
			return true
		}
	}
	return false
}

// resultBody is POST /api/connector/result.
type resultBody struct {
	LinkID  string   `json:"linkId"`
	CallID  string   `json:"callId"`
	Applied bool     `json:"applied"`
	Errors  []string `json:"errors"`
	Digest  string   `json:"digest"`
}

// Result handles POST /api/connector/result: the tab's answer to one command.
func (s *Server) Result(c *gin.Context) {
	u := userOf(c)
	var b resultBody
	if err := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, maxResultBody)).Decode(&b); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "body_too_large"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_body"})
		return
	}
	if b.LinkID == "" || b.CallID == "" || len(b.CallID) > 64 || len(b.LinkID) > 64 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_body", "message": "linkId and callId are required"})
		return
	}
	if len(b.Digest) > assistant.MaxDigestBytes || !utf8.ValidString(b.Digest) {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "digest_too_large"})
		return
	}
	res := TabResult{Applied: b.Applied, Digest: b.Digest}
	for i, e := range b.Errors {
		if i == maxResultErrors {
			break
		}
		if utf8.RuneCountInString(e) > maxErrorChars {
			e = string([]rune(e)[:maxErrorChars])
		}
		res.Errors = append(res.Errors, e)
	}
	if err := s.reg.Deliver(u.ID, b.LinkID, b.CallID, res); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "unknown_call"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
