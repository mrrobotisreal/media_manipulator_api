package connector

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
)

// MaxOpsPerCall is the most ops one edit may carry (ticket decision 6; the
// studio op schema's own maxItems, STUDIO_MAX_OPS in the UI).
const MaxOpsPerCall = 24

// Errors a tool call can end with. Their text goes to the AI app as the tool's
// error result, so each one says what the user should do.
var (
	ErrNoTab       = errors.New("Open the project in Darkroom first")
	// ErrStopped: the user pressed Stop on the AI app banner (MM209 decision 3).
	ErrStopped     = errors.New("The user pressed Stop in Darkroom, which ended AI app access to that tab. Ask the user to let AI apps work on the project again (the button in Darkroom's AI app banner)")
	ErrRateLimited = errors.New("Too many calls from this app in the last minute; wait a minute and try again")
	ErrTabGone     = errors.New("The Darkroom tab closed or was replaced before it answered; open the project in Darkroom and try again")
	ErrTabTimeout  = errors.New("The Darkroom tab did not answer in time; check that the project is open in Darkroom and try again")
	ErrTabBusy     = errors.New("The Darkroom tab is still working on earlier calls; try again in a moment")
	ErrTooManyOps  = fmt.Errorf("an edit may carry at most %d ops", MaxOpsPerCall)
	// ErrBadOps: an edit did not match the studio op schema (wrapped with the detail).
	ErrBadOps      = errors.New("ops do not match the studio op schema")
	ErrUnknownCall = errors.New("unknown or finished call")
)

// Owner is who a tool call acts for: the user (mm_users.id, also the key of
// the user's tab links) and the connected app's grant.
type Owner struct {
	UserID  string
	GrantID string
	App     string
	Scopes  string
	user    *models.User
}

// TabResult is the linked tab's answer to one command (POST /result).
type TabResult struct {
	Applied bool     `json:"applied"`
	Errors  []string `json:"errors,omitempty"`
	Digest  string   `json:"digest,omitempty"`
}

// LinkInfo is one linked tab as GET /status shows it.
type LinkInfo struct {
	ProjectID string    `json:"projectId"`
	LinkedAt  time.Time `json:"linkedAt"`
	// Name is the project's name as the tab reported it (list_projects).
	Name string `json:"name,omitempty"`
}

// Link is one Darkroom tab's server-sent-event link. The SSE handler drains
// Events and returns when Gone is closed (replaced by a newer tab on the same
// project, or unlinked).
type Link struct {
	ID        string
	ProjectID string
	Name      string
	LinkedAt  time.Time
	owner     string
	seq       uint64
	events    chan any
	gone      chan struct{}
	replaced  bool
	stopped   bool
	closeOnce sync.Once
}

// Events is the command stream the SSE handler writes to the tab.
func (l *Link) Events() <-chan any { return l.events }

// Gone is closed when the link ends.
func (l *Link) Gone() <-chan struct{} { return l.gone }

// Replaced reports whether a newer tab took this project over.
func (l *Link) Replaced() bool { return l.replaced }

// Stopped reports whether the user pressed Stop on this tab (MM209).
func (l *Link) Stopped() bool { return l.stopped }

func (l *Link) close() { l.closeOnce.Do(func() { close(l.gone) }) }

type pendingCall struct {
	owner, linkID string
	ch            chan TabResult
}

// Registry holds the tab links in this process: the linked Darkroom tabs (one
// per user and project) and the calls waiting for a tab. Moved from the MM184
// spike unchanged apart from the tokens (now OAuth grants in Postgres). It is
// not shared with another API process: MM209 moves the link to Redis pub/sub
// (design DARKROOM_AGENT_MCP.md §5); until then run one API process.
type Registry struct {
	mu      sync.Mutex
	links   map[string]map[string]*Link // owner uid → project id → link
	calls   map[string]*pendingCall     // call id → waiting call
	// stopped: owners whose last ended link was stopped by the user (MM209),
	// so a call then says why rather than "open the project". Cleared when the
	// user links a tab again.
	stopped map[string]bool
	seq     uint64
	timeout time.Duration
	now     func() time.Time
}

// NewRegistry builds an empty registry. timeout ≤ 0 means 15 s.
func NewRegistry(timeout time.Duration) *Registry {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return &Registry{
		links: map[string]map[string]*Link{}, calls: map[string]*pendingCall{}, stopped: map[string]bool{},
		timeout: timeout, now: time.Now,
	}
}

// LinkTab registers a tab for (owner, project). One tab per project: an
// earlier link on the same project is closed as replaced.
func (r *Registry) LinkTab(uid, projectID, name string) *Link {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	delete(r.stopped, uid)
	l := &Link{ID: randomSecret(12), ProjectID: projectID, Name: name, LinkedAt: r.now().UTC(), owner: uid, seq: r.seq,
		events: make(chan any, 8), gone: make(chan struct{})}
	byProject := r.links[uid]
	if byProject == nil {
		byProject = map[string]*Link{}
		r.links[uid] = byProject
	}
	if old := byProject[projectID]; old != nil {
		old.replaced = true
		old.close()
	}
	byProject[projectID] = l
	return l
}

// Unlink removes l if it is still the project's current link, and closes it.
func (r *Registry) Unlink(l *Link) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if byProject := r.links[l.owner]; byProject != nil && byProject[l.ProjectID] == l {
		delete(byProject, l.ProjectID)
		if len(byProject) == 0 {
			delete(r.links, l.owner)
		}
	}
	l.close()
}

// Links lists owner's linked tabs, newest first.
func (r *Registry) Links(uid string) []LinkInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	ls := make([]*Link, 0, len(r.links[uid]))
	for _, l := range r.links[uid] {
		ls = append(ls, l)
	}
	sort.Slice(ls, func(i, j int) bool { return ls[i].seq > ls[j].seq })
	out := make([]LinkInfo, 0, len(ls))
	for _, l := range ls {
		out = append(out, LinkInfo{ProjectID: l.ProjectID, LinkedAt: l.LinkedAt, Name: l.Name})
	}
	return out
}

func (r *Registry) newestLocked(uid string) *Link {
	var best *Link
	for _, l := range r.links[uid] {
		if best == nil || l.seq > best.seq {
			best = l
		}
	}
	return best
}

// Call sends one command to owner's newest linked tab and waits for its
// answer. build receives the call id and returns the event to send.
func (r *Registry) Call(ctx context.Context, uid string, build func(callID string) any) (TabResult, error) {
	r.mu.Lock()
	l := r.newestLocked(uid)
	if l == nil {
		err := r.noTabLocked(uid)
		r.mu.Unlock()
		return TabResult{}, err
	}
	callID := randomSecret(12)
	p := &pendingCall{owner: uid, linkID: l.ID, ch: make(chan TabResult, 1)}
	r.calls[callID] = p
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.calls, callID)
		r.mu.Unlock()
	}()

	select {
	case l.events <- build(callID):
	case <-l.gone:
		return TabResult{}, ErrTabGone
	default:
		return TabResult{}, ErrTabBusy
	}
	timer := time.NewTimer(r.timeout)
	defer timer.Stop()
	select {
	case res := <-p.ch:
		return res, nil
	case <-l.gone:
		return TabResult{}, ErrTabGone
	case <-timer.C:
		return TabResult{}, ErrTabTimeout
	case <-ctx.Done():
		return TabResult{}, ctx.Err()
	}
}

// Deliver hands a tab's answer to the waiting call. The caller must own the
// call and answer from the link it was sent on.
func (r *Registry) Deliver(uid, linkID, callID string, res TabResult) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.calls[callID]
	if !ok || p.owner != uid || p.linkID != linkID {
		return ErrUnknownCall
	}
	delete(r.calls, callID)
	select {
	case p.ch <- res:
	default:
	}
	return nil
}

func (r *Registry) noTabLocked(uid string) error {
	if r.stopped[uid] {
		return ErrStopped
	}
	return ErrNoTab
}

// noTabError is the error a call gets when owner has no linked tab.
func (r *Registry) noTabError(uid string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.noTabLocked(uid)
}

// Stop ends owner's link linkID at once because the user pressed Stop on the
// tab's AI app banner (MM209 decision 3): the tab gets `stopped`, a call
// waiting on it fails, and later calls fail with ErrStopped until the user
// links a tab again. It reports whether the link was found.
func (r *Registry) Stop(uid, linkID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for pid, l := range r.links[uid] {
		if l.ID != linkID {
			continue
		}
		delete(r.links[uid], pid)
		if len(r.links[uid]) == 0 {
			delete(r.links, uid)
		}
		l.stopped = true
		l.close()
		r.stopped[uid] = true
		return true
	}
	return false
}
