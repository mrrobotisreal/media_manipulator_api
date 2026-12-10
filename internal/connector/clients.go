package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/luikyv/go-oidc/pkg/goidc"
)

// Client ID metadata documents (MCP authorization, revision 2026-07-28,
// "Client ID Metadata Documents"): the AI app's client_id is an https URL that
// serves its own registration as JSON. The server fetches it, checks that the
// document names itself, and uses its redirect URIs. Read 2026-12-09:
//
//	Claude      https://claude.ai/oauth/mcp-oauth-client-metadata  -> https://claude.ai/api/mcp/auth_callback
//	Claude Code https://claude.ai/oauth/claude-code-client-metadata -> http://localhost/callback, http://127.0.0.1/callback
//	ChatGPT     https://chatgpt.com/oauth/client.json               -> https://chatgpt.com/connector_platform_oauth_redirect
//
// Only client IDs on the allowed hosts are fetched (MCP_CLIENT_HOSTS), so the
// server never requests an address an outsider chose (the SSRF rule the
// specification asks for); the dialer also refuses private and loopback
// addresses, redirects are not followed, and a document is at most 16 KiB.

const (
	maxClientDocBytes = 16 << 10
	clientCacheTTL    = 10 * time.Minute
	clientFetchLimit  = 5 * time.Second
)

// ErrUnknownClient is any client_id the connector will not serve.
var ErrUnknownClient = errors.New("connector: unknown client")

// clientDoc is the part of a client metadata document the server reads.
type clientDoc struct {
	ClientID     string   `json:"client_id"`
	ClientName   string   `json:"client_name"`
	ClientURI    string   `json:"client_uri"`
	RedirectURIs []string `json:"redirect_uris"`
	GrantTypes   []string `json:"grant_types"`
}

type cachedClient struct {
	c  *goidc.Client
	at time.Time
}

// ClientResolver turns an allowed client_id into a public client.
type ClientResolver struct {
	hosts map[string]struct{}
	// Fetch reads a document (tests replace it). Default: safeFetch.
	Fetch func(ctx context.Context, u string) ([]byte, error)
	now   func() time.Time

	mu    sync.Mutex
	cache map[string]cachedClient
}

// NewClientResolver builds one for the given hosts (lowercase).
func NewClientResolver(hosts []string) *ClientResolver {
	r := &ClientResolver{hosts: map[string]struct{}{}, now: time.Now, cache: map[string]cachedClient{}}
	for _, h := range hosts {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			r.hosts[h] = struct{}{}
		}
	}
	r.Fetch = safeFetch
	return r
}

// AllowedClientID reports whether id is a client metadata URL the resolver
// will fetch: https, an allowed host, default port, a path, no user info,
// query or fragment.
func (r *ClientResolver) AllowedClientID(id string) bool {
	if len(id) > 512 {
		return false
	}
	u, err := url.Parse(id)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Port() != "" {
		return false
	}
	if u.Path == "" || u.Path == "/" || u.String() != id {
		return false
	}
	_, ok := r.hosts[strings.ToLower(u.Hostname())]
	return ok
}

// Resolve returns the client for id, from a 10-minute cache or a fresh fetch.
func (r *ClientResolver) Resolve(ctx context.Context, id string) (*goidc.Client, error) {
	if !r.AllowedClientID(id) {
		return nil, ErrUnknownClient
	}
	r.mu.Lock()
	if c, ok := r.cache[id]; ok && r.now().Sub(c.at) < clientCacheTTL {
		r.mu.Unlock()
		cp := *c.c
		return &cp, nil
	}
	r.mu.Unlock()

	fctx, cancel := context.WithTimeout(ctx, clientFetchLimit)
	defer cancel()
	body, err := r.Fetch(fctx, id)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnknownClient, err)
	}
	c, err := clientFromDoc(id, body)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.cache[id] = cachedClient{c: c, at: r.now()}
	r.mu.Unlock()
	cp := *c
	return &cp, nil
}

func clientFromDoc(id string, body []byte) (*goidc.Client, error) {
	var d clientDoc
	if err := json.Unmarshal(body, &d); err != nil {
		return nil, fmt.Errorf("%w: document is not JSON", ErrUnknownClient)
	}
	// The document must name itself (the specification's MUST).
	if d.ClientID != id {
		return nil, fmt.Errorf("%w: document client_id does not match its address", ErrUnknownClient)
	}
	if len(d.RedirectURIs) == 0 || len(d.RedirectURIs) > 10 {
		return nil, fmt.Errorf("%w: document has no usable redirect_uris", ErrUnknownClient)
	}
	loopbackOnly := true
	for _, ru := range d.RedirectURIs {
		kind := redirectKind(ru)
		if kind == "" {
			return nil, fmt.Errorf("%w: redirect URI %q is neither https nor loopback", ErrUnknownClient, clip(ru, 100))
		}
		if kind == "https" {
			loopbackOnly = false
		}
	}
	name := cleanName(d.ClientName)
	if name == "" {
		u, _ := url.Parse(id)
		name = u.Hostname()
	}
	c := &goidc.Client{ID: id}
	c.Name = name
	c.RedirectURIs = append([]string(nil), d.RedirectURIs...)
	c.GrantTypes = []goidc.GrantType{goidc.GrantAuthorizationCode, goidc.GrantRefreshToken}
	c.ResponseTypes = []goidc.ResponseType{goidc.ResponseTypeCode}
	c.ScopeIDs = strings.Join(ScopeIDs(), " ")
	// Every AI app is a public client: PKCE proves the code exchange, and the
	// server advertises only "none" (Claude uses metadata documents only then).
	c.TokenAuthnMethod = goidc.AuthnMethodNone
	c.ApplicationType = goidc.ApplicationTypeWeb
	if loopbackOnly {
		// RFC 8252: a native app's loopback redirect may use any port.
		c.ApplicationType = goidc.ApplicationTypeNative
	}
	return c, nil
}

// redirectKind is "https", "loopback" or "" (refused).
func redirectKind(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Fragment != "" || u.Host == "" {
		return ""
	}
	switch u.Scheme {
	case "https":
		return "https"
	case "http":
		if h := u.Hostname(); h == "localhost" || h == "127.0.0.1" || h == "::1" {
			return "loopback"
		}
	}
	return ""
}

// IsLoopbackRedirect reports whether a redirect URI goes to this computer
// (the consent page warns: the specification's SHOULD).
func IsLoopbackRedirect(raw string) bool { return redirectKind(raw) == "loopback" }

// cleanName keeps a display name printable and short.
func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	return clip(s, 60)
}

// safeFetch GETs a client metadata document over https without following
// redirects, refusing private, loopback and link-local addresses.
func safeFetch(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := safeHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxClientDocBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxClientDocBytes {
		return nil, errors.New("document too large")
	}
	return b, nil
}

// sharedAddressSpace is 100.64.0.0/10 (RFC 6598: carrier-grade NAT, and the
// Tailscale range the API host itself is on), which net.IP.IsPrivate does not
// cover.
var sharedAddressSpace = &net.IPNet{IP: net.IPv4(100, 64, 0, 0).To4(), Mask: net.CIDRMask(10, 32)}

// refuseInternalAddress is the dialer's check on the address it is about to
// connect to (after DNS, so a name that resolves inside is refused too).
func refuseInternalAddress(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsUnspecified() || ip.IsMulticast() || sharedAddressSpace.Contains(ip) {
		return fmt.Errorf("refused address %s", host)
	}
	return nil
}

var safeHTTPClient = &http.Client{
	Timeout: clientFetchLimit,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
	Transport: &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout: clientFetchLimit,
			Control: func(_, address string, _ syscall.RawConn) error { return refuseInternalAddress(address) },
		}).DialContext,
		TLSHandshakeTimeout:   clientFetchLimit,
		ResponseHeaderTimeout: clientFetchLimit,
		MaxIdleConns:          4,
	},
}
