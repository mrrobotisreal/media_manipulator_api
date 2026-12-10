package connector

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mrrobotisreal/media_manipulator_api/internal/assistant"
	"github.com/mrrobotisreal/media_manipulator_api/internal/config"
	"github.com/mrrobotisreal/media_manipulator_api/internal/middleware"
	"github.com/mrrobotisreal/media_manipulator_api/internal/models"
	"github.com/mrrobotisreal/media_manipulator_api/internal/tiers"
)

// ── fakes ────────────────────────────────────────────────────────────────────

// fakeVerifier maps a bearer token to a site sign-in (the Firebase seam).
type fakeVerifier map[string]*middleware.Principal

func (f fakeVerifier) Verify(_ context.Context, tok string) (*middleware.Principal, error) {
	if p, ok := f[tok]; ok {
		cp := *p
		return &cp, nil
	}
	return nil, errors.New("bad token")
}

const (
	opUserID   = "11111111-1111-4111-8111-111111111111"
	freeUserID = "22222222-2222-4222-8222-222222222222"
)

var signIns = fakeVerifier{
	"site-op":   {UID: "fb-op", Email: "op@example.com", EmailVerified: true},
	"site-free": {UID: "fb-free", Email: "free@example.com", EmailVerified: true},
}

// fakeAccounts is the account table and the usage counters.
type fakeAccounts struct {
	mu    sync.Mutex
	users map[string]*models.User // by id
	usage map[string]int64
}

func newFakeAccounts() *fakeAccounts {
	return &fakeAccounts{users: map[string]*models.User{
		opUserID:   {ID: opUserID, FirebaseUID: "fb-op", Email: "op@example.com", EmailVerified: true, Tier: "free"},
		freeUserID: {ID: freeUserID, FirebaseUID: "fb-free", Email: "free@example.com", EmailVerified: true, Tier: "free"},
	}, usage: map[string]int64{}}
}

func (f *fakeAccounts) UserByID(_ context.Context, id string) (*models.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u, ok := f.users[id]; ok {
		cp := *u
		return &cp, nil
	}
	return nil, nil
}

func (f *fakeAccounts) UserByFirebaseUID(_ context.Context, uid string) (*models.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, u := range f.users {
		if u.FirebaseUID == uid {
			cp := *u
			return &cp, nil
		}
	}
	return nil, nil
}

func (f *fakeAccounts) IncrementUsage(_ context.Context, _ models.UsageSubjectKind, key, metric string, _ time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usage[key+"/"+metric]++
	return f.usage[key+"/"+metric], nil
}

func (f *fakeAccounts) DecrementUsage(_ context.Context, _ models.UsageSubjectKind, key, metric string, _ time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.usage[key+"/"+metric] > 0 {
		f.usage[key+"/"+metric]--
	}
	return f.usage[key+"/"+metric], nil
}

func (f *fakeAccounts) count(userID string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.usage[userID+"/"+models.MetricConnectorCalls]
}

// ── rig ──────────────────────────────────────────────────────────────────────

const (
	claudeClientID = "https://claude.ai/oauth/mcp-oauth-client-metadata"
	claudeRedirect = "https://claude.ai/api/mcp/auth_callback"
)

type rig struct {
	t        *testing.T
	s        *Server
	srv      *httptest.Server
	store    *MemoryStore
	accounts *fakeAccounts
	logged   []string
	mu       sync.Mutex
}

type rigOpts struct {
	public         bool
	freeCalls      int
	callsPerMinute int
}

func newRig(t *testing.T, o rigOpts) *rig {
	t.Helper()
	gin.SetMode(gin.TestMode)
	if o.callsPerMinute == 0 {
		o.callsPerMinute = 100
	}
	cc := config.ConnectorConfig{Enabled: true, Public: o.public, CallsPerMinute: o.callsPerMinute, ResultTimeoutSeconds: 2,
		ClientHosts: config.DefaultConnectorClientHosts, AccessTokenSeconds: 900, RefreshTokenDays: 30,
		ConsentURL: "https://site.example/connect/authorize", TierFreeCalls: o.freeCalls, TierPremiumCalls: 200, TierProCalls: 600}
	reg := tiers.New(&config.Config{OperatorEmails: []string{"op@example.com"}, Connector: cc})
	clients := NewClientResolver(cc.ClientHosts)
	clients.Fetch = func(_ context.Context, u string) ([]byte, error) {
		docs := map[string]string{
			claudeClientID: `{"client_id":"` + claudeClientID + `","client_name":"Claude","redirect_uris":["` + claudeRedirect + `"],"grant_types":["authorization_code","refresh_token"],"response_types":["code"],"token_endpoint_auth_method":"none"}`,
			"https://claude.ai/oauth/claude-code-client-metadata": `{"client_id":"https://claude.ai/oauth/claude-code-client-metadata","client_name":"Claude Code","redirect_uris":["http://localhost/callback","http://127.0.0.1/callback"],"token_endpoint_auth_method":"none"}`,
			"https://chatgpt.com/oauth/liar.json":                 `{"client_id":"https://chatgpt.com/oauth/other.json","redirect_uris":["https://evil.example/cb"]}`,
		}
		if d, ok := docs[u]; ok {
			return []byte(d), nil
		}
		return nil, errors.New("404")
	}
	rg := &rig{t: t, store: NewMemoryStore(), accounts: newFakeAccounts()}
	r := gin.New()
	r.Use(func(c *gin.Context) { // access-log stand-in, after RedactPath has run
		c.Next()
		rg.mu.Lock()
		rg.logged = append(rg.logged, c.Request.URL.Path)
		rg.mu.Unlock()
	})
	r.Use(RedactPath())
	r.Use(func(c *gin.Context) { // the site's identity middleware, /api only (onAPIPaths)
		if strings.HasPrefix(c.Request.URL.Path, "/api/") {
			middleware.OptionalFirebaseAuth(true, signIns)(c)
			return
		}
		c.Next()
	})
	api := r.Group("/api")
	api.GET("/account/me", func(c *gin.Context) { // an ordinary site route
		if p, ok := middleware.PrincipalFrom(c); ok && p != nil {
			c.JSON(200, gin.H{"uid": p.UID})
			return
		}
		c.JSON(401, gin.H{"error": "sign_in_required"})
	})
	rg.srv = httptest.NewServer(r)
	t.Cleanup(rg.srv.Close)
	s, err := New(Deps{Cfg: cc, PublicAPIBaseURL: rg.srv.URL, Store: rg.store, Accounts: rg.accounts, Tiers: reg,
		Ops: assistant.NewOpsValidator(), Log: slog.New(slog.DiscardHandler), Clients: clients})
	if err != nil {
		t.Fatal(err)
	}
	Register(r, api, s)
	rg.s = s
	return rg
}

func (rg *rig) req(method, path, bearer string, body any) *http.Response {
	rg.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, rg.srv.URL+path, rd)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		rg.t.Fatal(err)
	}
	rg.t.Cleanup(func() { res.Body.Close() })
	return res
}

func readAll(r *http.Response) string {
	b, _ := io.ReadAll(r.Body)
	return string(b)
}

// browser is one user agent with its own cookies that never follows a
// redirect (each hop is checked).
func browser() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func pkce() (verifier, challenge string) {
	verifier = randomSecret(32)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

// signIn is what the AI app and the user do: authorize, consent, finish.
// It returns the code from the redirect back to the app.
type signIn struct {
	verifier, state, sessionID, approveRedirect string
	b                                           *http.Client
}

func (rg *rig) startSignIn(scope string) *signIn {
	rg.t.Helper()
	v, ch := pkce()
	si := &signIn{verifier: v, state: randomSecret(8), b: browser()}
	q := url.Values{"response_type": {"code"}, "client_id": {claudeClientID}, "redirect_uri": {claudeRedirect},
		"code_challenge": {ch}, "code_challenge_method": {"S256"}, "state": {si.state}, "resource": {rg.s.Resource()}}
	if scope != "" {
		q.Set("scope", scope)
	}
	res, err := si.b.Get(rg.srv.URL + "/connect/authorize?" + q.Encode())
	if err != nil {
		rg.t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusFound {
		rg.t.Fatalf("authorize = %d", res.StatusCode)
	}
	loc, _ := url.Parse(res.Header.Get("Location"))
	if loc.Host != "site.example" || loc.Path != "/connect/authorize" {
		rg.t.Fatalf("authorize went to %s, not the consent page", loc)
	}
	si.sessionID = loc.Query().Get("session")
	if len(si.sessionID) < 40 {
		rg.t.Fatalf("session id %q", si.sessionID)
	}
	return si
}

func (rg *rig) decide(si *signIn, siteToken, decision string) {
	rg.t.Helper()
	res := rg.req("POST", "/api/connector/consent", siteToken, map[string]string{"session": si.sessionID, "decision": decision})
	if res.StatusCode != 200 {
		rg.t.Fatalf("consent = %d %s", res.StatusCode, readAll(res))
	}
	var b struct{ Redirect string }
	_ = json.NewDecoder(res.Body).Decode(&b)
	si.approveRedirect = b.Redirect
}

// finish follows the consent answer in the browser and returns the redirect
// to the app (its query: code, state, iss, or error).
func (rg *rig) finish(si *signIn, b *http.Client) url.Values {
	rg.t.Helper()
	res, err := b.Get(si.approveRedirect)
	if err != nil {
		rg.t.Fatal(err)
	}
	res.Body.Close()
	loc, err := url.Parse(res.Header.Get("Location"))
	if err != nil || !strings.HasPrefix(loc.String(), claudeRedirect) {
		rg.t.Fatalf("finish = %d to %q", res.StatusCode, res.Header.Get("Location"))
	}
	return loc.Query()
}

type tokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Type    string `json:"token_type"`
	Expires int    `json:"expires_in"`
	Scope   string `json:"scope"`
	Error   string `json:"error"`
}

func (rg *rig) token(form url.Values) (int, tokens) {
	rg.t.Helper()
	res, err := http.PostForm(rg.srv.URL+"/connect/token", form)
	if err != nil {
		rg.t.Fatal(err)
	}
	defer res.Body.Close()
	var tk tokens
	_ = json.NewDecoder(res.Body).Decode(&tk)
	return res.StatusCode, tk
}

func (rg *rig) exchange(code, verifier string) (int, tokens) {
	return rg.token(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {claudeRedirect},
		"client_id": {claudeClientID}, "code_verifier": {verifier}, "resource": {rg.s.Resource()}})
}

// connect runs the whole sign-in for siteToken and returns the tokens.
func (rg *rig) connect(siteToken string) tokens {
	rg.t.Helper()
	si := rg.startSignIn("")
	rg.decide(si, siteToken, decisionApprove)
	q := rg.finish(si, si.b)
	if q.Get("error") != "" || q.Get("code") == "" {
		rg.t.Fatalf("finish query %v", q)
	}
	status, tk := rg.exchange(q.Get("code"), si.verifier)
	if status != 200 || tk.Access == "" || tk.Refresh == "" {
		rg.t.Fatalf("token = %d %+v", status, tk)
	}
	return tk
}

// ── fake Darkroom tab ────────────────────────────────────────────────────────

type fakeTab struct {
	mu      sync.Mutex
	linkID  string
	edits   []assistant.EditsEvent
	tools   []string
	plans   [][]string
	stopped bool
	cancel  context.CancelFunc
	done    chan struct{}
}

func (rg *rig) openTab(siteToken, digest string) *fakeTab {
	rg.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	tab := &fakeTab{cancel: cancel, done: make(chan struct{})}
	req, _ := http.NewRequestWithContext(ctx, "GET", rg.srv.URL+"/api/connector/link?projectId=p1", nil)
	req.Header.Set("Authorization", "Bearer "+siteToken)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		rg.t.Fatal(err)
	}
	if res.StatusCode != 200 {
		rg.t.Fatalf("link = %d", res.StatusCode)
	}
	linked := make(chan struct{})
	go func() {
		defer close(tab.done)
		defer res.Body.Close()
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
			data, ok := strings.CutPrefix(sc.Text(), "data: ")
			if !ok {
				continue
			}
			var ev struct {
				Type, LinkID, CallID, Summary, Tool, Group, App, View string
				Steps                                                 []string
				Ops                                                   json.RawMessage
			}
			_ = json.Unmarshal([]byte(data), &ev)
			// Every command names the MCP tool that sent it (the tab's analytics).
			if (ev.Type == "read" || ev.Type == "edits" || ev.Type == "plan") && (ev.Tool == "" || ev.Group == "" || ev.App == "") {
				rg.t.Errorf("%s command lacks tool/group/app: %q %q %q", ev.Type, ev.Tool, ev.Group, ev.App)
			}
			var answer TabResult
			switch ev.Type {
			case "linked":
				tab.mu.Lock()
				tab.linkID = ev.LinkID
				tab.mu.Unlock()
				close(linked)
				continue
			case "read":
				d := digest
				if ev.View == "transcript" {
					d = "q1 0.0-2.0: Hello there"
				}
				answer = TabResult{Applied: true, Digest: d}
			case "edits":
				tab.mu.Lock()
				tab.edits = append(tab.edits, assistant.EditsEvent{Type: ev.Type, CallID: ev.CallID, Summary: ev.Summary, Ops: ev.Ops})
				tab.tools = append(tab.tools, ev.Tool+"/"+ev.Group)
				tab.mu.Unlock()
				answer = TabResult{Applied: true}
			case "plan":
				tab.mu.Lock()
				tab.plans = append(tab.plans, ev.Steps)
				tab.mu.Unlock()
				answer = TabResult{Applied: true}
			case "stopped":
				tab.mu.Lock()
				tab.stopped = true
				tab.mu.Unlock()
				continue
			default:
				continue
			}
			tab.mu.Lock()
			b, _ := json.Marshal(map[string]any{"linkId": tab.linkID, "callId": ev.CallID, "applied": answer.Applied, "digest": answer.Digest})
			tab.mu.Unlock()
			pr, _ := http.NewRequest("POST", rg.srv.URL+"/api/connector/result", bytes.NewReader(b))
			pr.Header.Set("Authorization", "Bearer "+siteToken)
			pr.Header.Set("Content-Type", "application/json")
			if r, err := http.DefaultClient.Do(pr); err == nil {
				r.Body.Close()
			}
		}
	}()
	select {
	case <-linked:
	case <-time.After(3 * time.Second):
		rg.t.Fatal("tab never linked")
	}
	rg.t.Cleanup(func() { tab.cancel(); <-tab.done })
	return tab
}

// bearerTransport adds the access token to every MCP request.
type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func (rg *rig) mcpSession(access string) (*mcp.ClientSession, error) {
	c := mcp.NewClient(&mcp.Implementation{Name: "connector-test", Version: "1"}, nil)
	return c.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: rg.s.Resource(), DisableStandaloneSSE: true, MaxRetries: -1,
		HTTPClient: &http.Client{Transport: bearerTransport{token: access}}}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
}

func toolText(r *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range r.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// ── tests ────────────────────────────────────────────────────────────────────

// Acceptance 2: the whole sign-in flow against a test server, then a read and
// an edit through a fake tab; refresh rotates; every secret is stored hashed.
func TestWholeSignInFlowReadsAndEdits(t *testing.T) {
	rg := newRig(t, rigOpts{freeCalls: 20})

	// Discovery: 401 with the metadata pointer, then both documents.
	res := rg.req("POST", "/mcp", "", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	if res.StatusCode != 401 || !strings.Contains(res.Header.Get("WWW-Authenticate"), `resource_metadata="`+rg.srv.URL+"/.well-known/oauth-protected-resource/mcp") {
		t.Fatalf("unauthenticated /mcp = %d %q", res.StatusCode, res.Header.Get("WWW-Authenticate"))
	}
	var prm map[string]any
	_ = json.NewDecoder(rg.req("GET", "/.well-known/oauth-protected-resource/mcp", "", nil).Body).Decode(&prm)
	if prm["resource"] != rg.s.Resource() || prm["authorization_servers"].([]any)[0] != rg.srv.URL {
		t.Fatalf("protected resource metadata %v", prm)
	}
	var as map[string]any
	_ = json.NewDecoder(rg.req("GET", "/.well-known/oauth-authorization-server", "", nil).Body).Decode(&as)
	if as["issuer"] != rg.srv.URL || as["client_id_metadata_document_supported"] != true || as["authorization_response_iss_parameter_supported"] != true {
		t.Fatalf("authorization server metadata %v", as)
	}
	if m, _ := json.Marshal(as); strings.Contains(string(m), "registration_endpoint") || !strings.Contains(string(m), `"code_challenge_methods_supported":["S256"]`) ||
		!strings.Contains(string(m), `"token_endpoint_auth_methods_supported":["none"]`) {
		t.Fatalf("authorization server metadata %s", m)
	}

	// The consent page's read names the app, the redirect host and the three permissions.
	si := rg.startSignIn("")
	res = rg.req("GET", "/api/connector/consent?session="+url.QueryEscape(si.sessionID), "site-op", nil)
	var info struct {
		App, AppName, RedirectHost string
		Loopback                   bool
		Permissions                []string
	}
	_ = json.NewDecoder(res.Body).Decode(&info)
	if res.StatusCode != 200 || info.App != "claude" || info.AppName != "Claude" || info.RedirectHost != "claude.ai" || info.Loopback ||
		strings.Join(info.Permissions, " ") != "darkroom:read darkroom:edit tools:run" {
		t.Fatalf("consent info %d %+v", res.StatusCode, info)
	}
	rg.decide(si, "site-op", decisionApprove)
	q := rg.finish(si, si.b)
	if q.Get("state") != si.state || q.Get("iss") != rg.srv.URL || q.Get("code") == "" {
		t.Fatalf("redirect to the app %v", q)
	}
	status, tk := rg.exchange(q.Get("code"), si.verifier)
	if status != 200 || tk.Type != "Bearer" || tk.Expires != 900 || tk.Scope != "darkroom:read darkroom:edit tools:run" {
		t.Fatalf("token = %d %+v", status, tk)
	}
	// The code is one-time.
	if status, _ := rg.exchange(q.Get("code"), si.verifier); status == 200 {
		t.Fatal("a code worked twice")
	}
	// Hmm: a replayed code revokes the grant (RFC 6749 §4.1.2), so connect again.
	tk = rg.connect("site-op")

	// Hashes only.
	for _, secret := range []string{tk.Access, tk.Refresh, si.sessionID, q.Get("code")} {
		if rg.store.rawSecretIn(secret) {
			t.Fatalf("a raw secret is stored")
		}
	}

	rg.openTab("site-op", "Project: Demo\nV1: clip c1 0-10s")
	cs, err := rg.mcpSession(tk.Access)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	out, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolGetProject, Arguments: map[string]any{}})
	if err != nil || out.IsError || !strings.Contains(toolText(out), "<document>\nProject: Demo") {
		t.Fatalf("get_project = %v %+v", err, out)
	}
	out, err = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_title", Arguments: map[string]any{
		"edits": []any{map[string]any{"template": "title", "lines": []string{"Hello"}, "start": 2, "duration": 4}}}})
	if err != nil || out.IsError {
		t.Fatalf("add_title = %v %+v", err, out)
	}
	calls := rg.store.Calls()
	if len(calls) != 2 || calls[0].Tool != ToolGetProject || calls[0].Outcome != "ok" || calls[1].Tool != "add_title" || calls[1].OpsCount != 1 || calls[0].App != "claude" {
		t.Fatalf("call record %+v", calls)
	}
	// The operator is never counted.
	if rg.accounts.count(opUserID) != 0 {
		t.Fatalf("operator charged %d", rg.accounts.count(opUserID))
	}

	// Refresh rotates: the new one works, the old one is refused (invalid_grant)
	// and, as a reused refresh token, ends the grant.
	status, tk2 := rg.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tk.Refresh}, "client_id": {claudeClientID}})
	if status != 200 || tk2.Refresh == "" || tk2.Refresh == tk.Refresh || tk2.Access == tk.Access {
		t.Fatalf("refresh = %d %+v", status, tk2)
	}
	if status, again := rg.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tk.Refresh}, "client_id": {claudeClientID}}); status == 200 || again.Error != "invalid_grant" {
		t.Fatalf("old refresh token = %d %+v", status, again)
	}

	// The account screen lists the connection with its last use.
	res = rg.req("GET", "/api/connector/grants", "site-op", nil)
	var list struct{ Grants []grantView }
	_ = json.NewDecoder(res.Body).Decode(&list)
	if len(list.Grants) != 1 || list.Grants[0].App != "claude" || list.Grants[0].LastUsedAt == nil || len(list.Grants[0].Permissions) != 3 {
		t.Fatalf("grants %+v", list)
	}

	// The session id never reaches the access log.
	rg.mu.Lock()
	defer rg.mu.Unlock()
	for _, p := range rg.logged {
		if strings.Contains(p, si.sessionID) {
			t.Fatalf("the access log saw a session id: %s", p)
		}
	}
}

// Acceptance 2: a wrong PKCE value fails (and the code is spent).
func TestWrongPKCEFails(t *testing.T) {
	rg := newRig(t, rigOpts{})
	si := rg.startSignIn("")
	rg.decide(si, "site-op", decisionApprove)
	q := rg.finish(si, si.b)
	if status, tk := rg.exchange(q.Get("code"), "wrong-"+si.verifier); status == 200 || tk.Error != "invalid_grant" {
		t.Fatalf("wrong verifier = %d %+v", status, tk)
	}
	if status, _ := rg.exchange(q.Get("code"), si.verifier); status == 200 {
		t.Fatal("the code worked after a failed exchange")
	}
	// A request with no PKCE at all is refused before consent.
	b := browser()
	res, _ := b.Get(rg.srv.URL + "/connect/authorize?" + url.Values{"response_type": {"code"}, "client_id": {claudeClientID},
		"redirect_uri": {claudeRedirect}, "resource": {rg.s.Resource()}, "state": {"x"}}.Encode())
	res.Body.Close()
	if loc := res.Header.Get("Location"); !strings.Contains(loc, "error=invalid_request") || !strings.Contains(loc, "iss=") {
		t.Fatalf("no PKCE = %d %q", res.StatusCode, loc)
	}
}

// Acceptance 2: a connector token is refused on /api, and a site sign-in token
// is refused on the connector.
func TestTokensDoNotCross(t *testing.T) {
	rg := newRig(t, rigOpts{})
	tk := rg.connect("site-op")
	if res := rg.req("GET", "/api/account/me", tk.Access, nil); res.StatusCode != 401 {
		t.Fatalf("connector token on /api = %d", res.StatusCode)
	}
	if res := rg.req("GET", "/api/connector/grants", tk.Access, nil); res.StatusCode != 404 {
		t.Fatalf("connector token on the Connected apps API = %d", res.StatusCode)
	}
	if res := rg.req("GET", "/api/account/me", "site-op", nil); res.StatusCode != 200 {
		t.Fatalf("site token on /api = %d", res.StatusCode)
	}
	res := rg.req("POST", "/mcp", "site-op", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	if res.StatusCode != 401 {
		t.Fatalf("site token on /mcp = %d", res.StatusCode)
	}
	// A refresh token is not an access token either.
	if res := rg.req("POST", "/mcp", tk.Refresh, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}); res.StatusCode != 401 {
		t.Fatalf("refresh token on /mcp = %d", res.StatusCode)
	}
}

// Acceptance 2: disconnecting ends access at once.
func TestDisconnectEndsAccess(t *testing.T) {
	rg := newRig(t, rigOpts{})
	tk := rg.connect("site-op")
	rg.openTab("site-op", "Project: Demo")
	cs, err := rg.mcpSession(tk.Access)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolGetProject, Arguments: map[string]any{}}); err != nil || out.IsError {
		t.Fatalf("before disconnect: %v %+v", err, out)
	}
	cs.Close()
	var list struct{ Grants []grantView }
	_ = json.NewDecoder(rg.req("GET", "/api/connector/grants", "site-op", nil).Body).Decode(&list)
	if len(list.Grants) != 1 {
		t.Fatalf("grants %+v", list)
	}
	// Another account cannot disconnect it.
	if res := rg.req("DELETE", "/api/connector/grants/"+list.Grants[0].ID, "site-free", nil); res.StatusCode != 404 {
		t.Fatalf("someone else's disconnect = %d", res.StatusCode)
	}
	if res := rg.req("DELETE", "/api/connector/grants/"+list.Grants[0].ID, "site-op", nil); res.StatusCode != 200 {
		t.Fatalf("disconnect = %d %s", res.StatusCode, readAll(res))
	}
	if res := rg.req("POST", "/mcp", tk.Access, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}); res.StatusCode != 401 {
		t.Fatalf("after disconnect /mcp = %d", res.StatusCode)
	}
	if status, _ := rg.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tk.Refresh}, "client_id": {claudeClientID}}); status == 200 {
		t.Fatal("the refresh token outlived the disconnect")
	}
	_ = json.NewDecoder(rg.req("GET", "/api/connector/grants", "site-op", nil).Body).Decode(&list)
	if len(list.Grants) != 0 {
		t.Fatalf("still listed %+v", list)
	}
}

// Acceptance 2: the daily limit and the per-app rate limit.
func TestDailyLimitAndRateLimit(t *testing.T) {
	rg := newRig(t, rigOpts{public: true, freeCalls: 2, callsPerMinute: 100})
	tk := rg.connect("site-free")
	rg.openTab("site-free", "Project: Demo")
	cs, err := rg.mcpSession(tk.Access)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	for i := 0; i < 2; i++ {
		if out, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolGetProject, Arguments: map[string]any{}}); err != nil || out.IsError {
			t.Fatalf("call %d: %v %+v", i, err, out)
		}
	}
	out, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolGetProject, Arguments: map[string]any{}})
	if err != nil || !out.IsError || !strings.Contains(toolText(out), "today's AI app calls") {
		t.Fatalf("third call = %v %+v", err, out)
	}
	if n := rg.accounts.count(freeUserID); n != 2 {
		t.Fatalf("counted %d, want 2 (a refused call is refunded)", n)
	}

	rl := newRig(t, rigOpts{public: true, freeCalls: 100, callsPerMinute: 2})
	tk = rl.connect("site-free")
	rl.openTab("site-free", "Project: Demo")
	cs2, err := rl.mcpSession(tk.Access)
	if err != nil {
		t.Fatal(err)
	}
	defer cs2.Close()
	for i := 0; i < 2; i++ {
		if out, err := cs2.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolGetProject, Arguments: map[string]any{}}); err != nil || out.IsError {
			t.Fatalf("call %d: %v %+v", i, err, out)
		}
	}
	out, err = cs2.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolGetProject, Arguments: map[string]any{}})
	if err != nil || !out.IsError || !strings.Contains(toolText(out), "Too many calls") {
		t.Fatalf("rate-limited call = %v %+v", err, out)
	}
	if n := rl.accounts.count(freeUserID); n != 2 {
		t.Fatalf("a rate-limited call was charged: %d", n)
	}
}

// Acceptance 2: while MCP_PUBLIC is false a non-operator gets 404 everywhere.
func TestNonOperatorGets404WhileNotPublic(t *testing.T) {
	rg := newRig(t, rigOpts{public: false})
	si := rg.startSignIn("")
	for _, p := range []struct{ method, path string }{
		{"GET", "/api/connector/consent?session=" + url.QueryEscape(si.sessionID)},
		{"GET", "/api/connector/grants"},
		{"GET", "/api/connector/status"},
		{"GET", "/api/connector/link?projectId=p1"},
	} {
		res := rg.req(p.method, p.path, "site-free", nil)
		if body := readAll(res); res.StatusCode != 404 || body != notFoundBody {
			t.Errorf("%s %s = %d %q", p.method, p.path, res.StatusCode, body)
		}
	}
	if res := rg.req("POST", "/api/connector/consent", "site-free", map[string]string{"session": si.sessionID, "decision": "approve"}); res.StatusCode != 404 {
		t.Errorf("consent POST = %d", res.StatusCode)
	}
	// A token approved while public stops working when the gate closes.
	pub := newRig(t, rigOpts{public: true, freeCalls: 20})
	tk := pub.connect("site-free")
	pub.s.cfg.Public = false
	if res := pub.req("POST", "/mcp", tk.Access, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}); res.StatusCode != 404 {
		t.Fatalf("non-operator token while not public = %d", res.StatusCode)
	}
}

// Consent phishing: a sign-in started in one browser cannot be finished in
// another, and the starter cannot finish one approved elsewhere.
func TestSignInIsBoundToOneBrowser(t *testing.T) {
	rg := newRig(t, rigOpts{})
	si := rg.startSignIn("")
	rg.decide(si, "site-op", decisionApprove)
	q := rg.finish(si, browser()) // the victim's browser: no starter cookie
	if q.Get("error") != "access_denied" || q.Get("code") != "" {
		t.Fatalf("finish in another browser = %v", q)
	}
	// The starter's browser without the approval token cannot finish either.
	si2 := rg.startSignIn("")
	rg.decide(si2, "site-op", decisionApprove)
	si2.approveRedirect = strings.Split(si2.approveRedirect, "?")[0]
	if q := rg.finish(si2, si2.b); q.Get("error") != "access_denied" {
		t.Fatalf("finish without the approval = %v", q)
	}
}

// Deny sends access_denied back to the app with the issuer.
func TestDenyReturnsAccessDenied(t *testing.T) {
	rg := newRig(t, rigOpts{})
	si := rg.startSignIn("")
	rg.decide(si, "site-op", decisionDeny)
	q := rg.finish(si, si.b)
	if q.Get("error") != "access_denied" || q.Get("iss") != rg.srv.URL || q.Get("state") != si.state {
		t.Fatalf("deny = %v", q)
	}
	// The sign-in is over: the consent page cannot reopen it.
	if res := rg.req("GET", "/api/connector/consent?session="+url.QueryEscape(si.sessionID), "site-op", nil); res.StatusCode != 404 {
		t.Fatalf("finished sign-in consent = %d", res.StatusCode)
	}
}

// Clients: only metadata documents on allowed hosts, naming themselves.
func TestClientResolution(t *testing.T) {
	rg := newRig(t, rigOpts{})
	v, ch := pkce()
	for _, tc := range []struct {
		name, clientID, redirect string
	}{
		{"unknown host", "https://evil.example/client.json", "https://evil.example/cb"},
		{"document names another client", "https://chatgpt.com/oauth/liar.json", "https://evil.example/cb"},
		{"redirect not in the document", claudeClientID, "https://evil.example/cb"},
		{"http client id", "http://claude.ai/oauth/mcp-oauth-client-metadata", claudeRedirect},
	} {
		b := browser()
		res, _ := b.Get(rg.srv.URL + "/connect/authorize?" + url.Values{"response_type": {"code"}, "client_id": {tc.clientID},
			"redirect_uri": {tc.redirect}, "code_challenge": {ch}, "code_challenge_method": {"S256"}, "resource": {rg.s.Resource()}}.Encode())
		res.Body.Close()
		if res.StatusCode == http.StatusFound && strings.HasPrefix(res.Header.Get("Location"), "https://site.example") {
			t.Errorf("%s: reached the consent page", tc.name)
		}
		if loc := res.Header.Get("Location"); strings.HasPrefix(loc, "https://evil.example") {
			t.Errorf("%s: redirected to an unregistered address", tc.name)
		}
	}
	_ = v
	// Claude Code's loopback redirect: any port, and the consent page warns.
	b := browser()
	res, _ := b.Get(rg.srv.URL + "/connect/authorize?" + url.Values{"response_type": {"code"}, "client_id": {"https://claude.ai/oauth/claude-code-client-metadata"},
		"redirect_uri": {"http://127.0.0.1:53682/callback"}, "code_challenge": {ch}, "code_challenge_method": {"S256"}, "resource": {rg.s.Resource()}}.Encode())
	res.Body.Close()
	loc, _ := url.Parse(res.Header.Get("Location"))
	if loc == nil || loc.Host != "site.example" {
		t.Fatalf("loopback client = %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	var info struct{ Loopback bool }
	_ = json.NewDecoder(rg.req("GET", "/api/connector/consent?session="+url.QueryEscape(loc.Query().Get("session")), "site-op", nil).Body).Decode(&info)
	if !info.Loopback {
		t.Fatal("a loopback redirect must be flagged for the warning")
	}
}

// A resource other than the connector is refused (audience).
func TestWrongResourceRefused(t *testing.T) {
	rg := newRig(t, rigOpts{})
	_, ch := pkce()
	b := browser()
	res, _ := b.Get(rg.srv.URL + "/connect/authorize?" + url.Values{"response_type": {"code"}, "client_id": {claudeClientID},
		"redirect_uri": {claudeRedirect}, "code_challenge": {ch}, "code_challenge_method": {"S256"}, "resource": {"https://other.example/mcp"}}.Encode())
	res.Body.Close()
	if loc := res.Header.Get("Location"); !strings.Contains(loc, "error=invalid_target") {
		t.Fatalf("wrong resource = %d %q", res.StatusCode, loc)
	}
}

// A read-only grant cannot edit.
func TestPermissionsAreEnforced(t *testing.T) {
	rg := newRig(t, rigOpts{})
	si := rg.startSignIn(ScopeRead)
	rg.decide(si, "site-op", decisionApprove)
	q := rg.finish(si, si.b)
	_, tk := rg.exchange(q.Get("code"), si.verifier)
	if tk.Scope != ScopeRead {
		t.Fatalf("scope %q", tk.Scope)
	}
	rg.openTab("site-op", "Project: Demo")
	cs, err := rg.mcpSession(tk.Access)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	out, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_marker", Arguments: map[string]any{"edits": []any{map[string]any{"at": 1, "label": "Hi"}}}})
	if err != nil || !out.IsError || !strings.Contains(toolText(out), "permission") {
		t.Fatalf("edit with read-only = %v %+v", err, out)
	}
}

// An edit the server refuses before it reaches the tab (ops the schema
// refuses) is still a recorded call, as refused, and spends nothing.
func TestRefusedEditIsRecordedAndFree(t *testing.T) {
	rg := newRig(t, rigOpts{})
	tk := rg.connect("site-op")
	rg.openTab("site-op", "Project: Demo")
	cs, err := rg.mcpSession(tk.Access)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	before := rg.accounts.count(opUserID)
	// A range that ends before it starts passes the tool's JSON Schema but not
	// the op refinements (opRefinements), so the tab never sees it.
	out, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "cut_range", Arguments: map[string]any{"edits": []any{map[string]any{"startSeconds": 5, "endSeconds": 2}}}})
	if err != nil || !out.IsError {
		t.Fatalf("reversed range = %v %+v", err, out)
	}
	calls := rg.store.Calls()
	if len(calls) == 0 || calls[len(calls)-1].Tool != "cut_range" || calls[len(calls)-1].Outcome != "refused" {
		t.Fatalf("call record = %+v", calls)
	}
	if got := rg.accounts.count(opUserID); got != before {
		t.Fatalf("a refused call spent the allowance: %d -> %d", before, got)
	}
}

// Revoking an access token at /connect/revoke (RFC 7009) ends it at once.
// go-oidc re-saves the token with RevokedAt set, so the store must accept a
// second save of the same hash (the Postgres upsert; TestPGStoreRoundTrip).
func TestRevokeEndpointEndsAccessToken(t *testing.T) {
	rg := newRig(t, rigOpts{})
	tk := rg.connect("site-op")
	res, err := http.PostForm(rg.srv.URL+"/connect/revoke", url.Values{"token": {tk.Access}, "client_id": {claudeClientID}})
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("/connect/revoke = %d", res.StatusCode)
	}
	if res := rg.req("POST", "/mcp", tk.Access, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}); res.StatusCode != 401 {
		t.Fatalf("revoked access token on /mcp = %d", res.StatusCode)
	}
}

// Safety rules every tool inherits (ticket decision 9): no tool exports,
// deletes, or touches billing or the account, and an edit carries at most
// MaxOpsPerCall operations.
func TestSafetyRules(t *testing.T) {
	rg := newRig(t, rigOpts{})
	tk := rg.connect("site-op")
	cs, err := rg.mcpSession(tk.Access)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range list.Tools {
		name := strings.ToLower(tool.Name + " " + tool.Title)
		// MM209 decision 5: no job (captions, voiceover, derived audio, export,
		// a converter tool); MM208 decision 9: no project delete, billing or account.
		for _, banned := range []string{"export", "render", "billing", "account", "subscription", "payment",
			"delete_project", "generate", "voiceover", "derive", "job", "upload", "convert", "run_tool", "open_tool"} {
			if strings.Contains(name, banned) {
				t.Errorf("tool %q looks like a %s tool", tool.Name, banned)
			}
		}
		if strings.Contains(name, "project") && !(tool.Annotations != nil && tool.Annotations.ReadOnlyHint) {
			t.Errorf("tool %q acts on a whole project and is not read-only", tool.Name)
		}
		// Only the two tools that take clips off the timeline are marked
		// destructive (each still one undo step).
		destructive := tool.Annotations != nil && tool.Annotations.DestructiveHint != nil && *tool.Annotations.DestructiveHint
		if destructive != (tool.Name == "delete_clip" || tool.Name == "cut_range") {
			t.Errorf("tool %q destructiveHint = %v", tool.Name, destructive)
		}
	}
	one := map[string]any{"op": "add_title", "template": "title", "lines": []string{"x"}, "start": 0, "duration": 1}
	many := make([]map[string]any, MaxOpsPerCall+1)
	for i := range many {
		many[i] = one
	}
	b, _ := json.Marshal(many)
	if _, err := rg.s.reg.SendEdits(context.Background(), rg.s.ops, opUserID, callMeta{Tool: "add_title", Group: GroupText, App: "claude"}, "too many", b); !errors.Is(err, ErrTooManyOps) {
		t.Fatalf("%d ops = %v, want ErrTooManyOps", len(many), err)
	}
	if outcomeOf(fmt.Errorf("wrapped: %w", ErrTooManyOps), TabResult{}) != "refused" {
		t.Fatal("too many ops is not recorded as refused")
	}
}

// Account deletion removes the grants (the mm_users cascade; the memory store
// mirrors it) and the token stops working.
func TestAccountDeletionRemovesGrants(t *testing.T) {
	rg := newRig(t, rigOpts{})
	tk := rg.connect("site-op")
	rg.store.DeleteUser(opUserID)
	rg.accounts.mu.Lock()
	delete(rg.accounts.users, opUserID)
	rg.accounts.mu.Unlock()
	if res := rg.req("POST", "/mcp", tk.Access, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}); res.StatusCode != 401 {
		t.Fatalf("after deletion /mcp = %d", res.StatusCode)
	}
	if rows, _ := rg.store.ListGrants(context.Background(), opUserID); len(rows) != 0 {
		t.Fatalf("grants survived: %+v", rows)
	}
}
