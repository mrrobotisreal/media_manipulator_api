package mcpspike

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

// MaxOpsPerCall is the most ops one edit may carry (ticket decision 6; the
// studio op schema's own maxItems, STUDIO_MAX_OPS in the UI).
const MaxOpsPerCall = 24

// Errors a tool call can end with. Their text goes to the AI app as the tool's
// error result, so each one says what the user should do.
var (
	ErrNoTab       = errors.New("Open the project in Darkroom first")
	ErrRateLimited = errors.New("Too many calls to this Darkroom connector in the last minute; wait a minute and try again")
	ErrTabGone     = errors.New("The Darkroom tab closed or was replaced before it answered; open the project in Darkroom and try again")
	ErrTabTimeout  = errors.New("The Darkroom tab did not answer in time; check that the project is open in Darkroom and try again")
	ErrTabBusy     = errors.New("The Darkroom tab is still working on earlier calls; try again in a moment")
	ErrTooManyOps  = fmt.Errorf("an edit may carry at most %d ops", MaxOpsPerCall)
	ErrUnknownCall = errors.New("unknown or finished call")
)

// Owner is the operator a token or a link belongs to (verified Firebase uid and
// lowercase email, taken from the token at mint or link time).
type Owner struct {
	UID   string
	Email string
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
}

// Link is one Darkroom tab's server-sent-event link. The SSE handler drains
// Events and returns when Gone is closed (replaced by a newer tab on the same
// project, or unlinked).
type Link struct {
	ID        string
	ProjectID string
	LinkedAt  time.Time
	owner     string
	seq       uint64
	events    chan any
	gone      chan struct{}
	replaced  bool
	closeOnce sync.Once
}

// Events is the command stream the SSE handler writes to the tab.
func (l *Link) Events() <-chan any { return l.events }

// Gone is closed when the link ends.
func (l *Link) Gone() <-chan struct{} { return l.gone }

// Replaced reports whether a newer tab took this project over.
func (l *Link) Replaced() bool { return l.replaced }

func (l *Link) close() { l.closeOnce.Do(func() { close(l.gone) }) }

type tokenRecord struct {
	owner     Owner
	createdAt time.Time
}

type pendingCall struct {
	owner, linkID string
	ch            chan TabResult
}

// Registry holds the spike's whole state in this process: hashed tokens, the
// linked tabs (one per operator and project) and the calls waiting for a tab.
// Nothing is persisted and nothing is shared with another API process.
type Registry struct {
	mu        sync.Mutex
	tokens    map[string]*tokenRecord     // sha256(token) hex → owner
	byOwner   map[string]string           // owner uid → token hash
	links     map[string]map[string]*Link // owner uid → project id → link
	calls     map[string]*pendingCall     // call id → waiting call
	window    map[string][]time.Time      // owner uid → recent tool calls
	seq       uint64
	perMinute int
	timeout   time.Duration
	now       func() time.Time
}

// NewRegistry builds an empty registry. perMinute ≤ 0 means 20; timeout ≤ 0
// means 15 s.
func NewRegistry(perMinute int, timeout time.Duration) *Registry {
	if perMinute <= 0 {
		perMinute = 20
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return &Registry{
		tokens: map[string]*tokenRecord{}, byOwner: map[string]string{},
		links: map[string]map[string]*Link{}, calls: map[string]*pendingCall{},
		window: map[string][]time.Time{}, perMinute: perMinute, timeout: timeout, now: time.Now,
	}
}

func randomID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on a supported platform
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// MintToken creates a new connector token for owner, replacing (revoking) any
// earlier one. The raw token is returned once and never stored.
func (r *Registry) MintToken(owner Owner) (string, time.Time) {
	token := randomID(32)
	h := hashToken(token)
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.byOwner[owner.UID]; ok {
		delete(r.tokens, old)
	}
	at := r.now().UTC()
	r.tokens[h] = &tokenRecord{owner: owner, createdAt: at}
	r.byOwner[owner.UID] = h
	return token, at
}

// RevokeToken drops owner's token; false when there was none.
func (r *Registry) RevokeToken(uid string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	h, ok := r.byOwner[uid]
	if !ok {
		return false
	}
	delete(r.tokens, h)
	delete(r.byOwner, uid)
	return true
}

// TokenCreatedAt reports when owner's live token was minted.
func (r *Registry) TokenCreatedAt(uid string) (time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	h, ok := r.byOwner[uid]
	if !ok {
		return time.Time{}, false
	}
	return r.tokens[h].createdAt, true
}

// OwnerForToken resolves a raw token from a connector address.
func (r *Registry) OwnerForToken(token string) (Owner, bool) {
	if len(token) < 20 || len(token) > 128 {
		return Owner{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.tokens[hashToken(token)]
	if !ok {
		return Owner{}, false
	}
	return rec.owner, true
}

// hasRawToken is for tests: whether any stored key equals the raw token.
func (r *Registry) hasRawToken(token string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.tokens[token]
	return ok
}

// LinkTab registers a tab for (owner, project). One tab per project: an
// earlier link on the same project is closed as replaced.
func (r *Registry) LinkTab(uid, projectID string) *Link {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	l := &Link{ID: randomID(12), ProjectID: projectID, LinkedAt: r.now().UTC(), owner: uid, seq: r.seq,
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
		out = append(out, LinkInfo{ProjectID: l.ProjectID, LinkedAt: l.LinkedAt})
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

// allowLocked applies the per-owner sliding one-minute window.
func (r *Registry) allowLocked(uid string) bool {
	now := r.now()
	cut := now.Add(-time.Minute)
	kept := r.window[uid][:0]
	for _, t := range r.window[uid] {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= r.perMinute {
		r.window[uid] = kept
		return false
	}
	r.window[uid] = append(kept, now)
	return true
}

// Call sends one command to owner's newest linked tab and waits for its
// answer. build receives the call id and returns the event to send.
func (r *Registry) Call(ctx context.Context, uid string, build func(callID string) any) (TabResult, error) {
	r.mu.Lock()
	if !r.allowLocked(uid) {
		r.mu.Unlock()
		return TabResult{}, ErrRateLimited
	}
	l := r.newestLocked(uid)
	if l == nil {
		r.mu.Unlock()
		return TabResult{}, ErrNoTab
	}
	callID := randomID(12)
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
