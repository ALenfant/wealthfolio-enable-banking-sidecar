// Package transport is the connection to one Wealthfolio server: login,
// session cookies, the profile grant and retries. Only the packages below
// internal/wealthfolio can import it, so every request the sidecar sends to
// Wealthfolio goes through the read client or the writer built on it.
package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/buildinfo"
)

const (
	sessionCookie = "wf_session" // auth enabled: JWT, also accepted as Bearer
	browserCookie = "wf_browser" // auth disabled: anonymous session identity
	scopeHeader   = "x-wf-profile-scope"
	apiPrefix     = "/api/v1"

	maxResponseBytes = 64 << 20
)

// Options configures a Conn.
type Options struct {
	BaseURL  string // e.g. http://wealthfolio:8088
	Password string // server password; empty when Wealthfolio runs without auth
	// Origin, when set, is sent as the Origin header (needed if Wealthfolio
	// restricts origins with WF_CORS_ALLOW_ORIGINS).
	Origin string
	// ProfileProofs maps a profile name to its lock password (lock-enabled profiles).
	ProfileProofs map[string]string
	HTTPClient    *http.Client
}

// AuthStatus is the response of GET /api/v1/auth/status.
type AuthStatus struct {
	RequiresPassword bool `json:"requiresPassword"`
	OIDCEnabled      bool `json:"oidcEnabled"`
}

// Profile is one Wealthfolio profile.
type Profile struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	LockEnabled bool   `json:"lockEnabled"`
}

// ProfileSession is a profile grant; ScopeID goes in the x-wf-profile-scope header.
type ProfileSession struct {
	ProfileID string `json:"profileId"`
	ScopeID   string `json:"scopeId"`
}

// ProfileState is the response of POST /api/v1/profiles/get_profile_state.
type ProfileState struct {
	Profiles []Profile       `json:"profiles"`
	Session  *ProfileSession `json:"session"`
}

// Conn is one login session with one Wealthfolio server. It is safe for
// concurrent use, but Wealthfolio keeps a single profile grant per login
// session, so callers should work on one profile at a time (UseProfile).
type Conn struct {
	base    *url.URL
	opts    Options
	http    *http.Client
	mu      sync.Mutex
	cookies map[string]string // wf_session / wf_browser, captured regardless of the Secure flag
	proofs  map[string]string // lock passwords by profile name
	authed  bool
	// profile selection
	profileID string // desired profile ("" = server default)
	scopeID   string // current grant for profileID
	profiles  map[string]Profile
}

// New creates a connection. It performs no network calls.
func New(opts Options) (*Conn, error) {
	u, err := url.Parse(strings.TrimRight(opts.BaseURL, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid Wealthfolio base URL %q", opts.BaseURL)
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Minute} // import-like calls can be slow on large DBs
	}
	return &Conn{base: u, opts: opts, http: hc, cookies: map[string]string{}, proofs: maps.Clone(opts.ProfileProofs)}, nil
}

// SetProfileProofs replaces the lock passwords of lock-enabled profiles, by
// profile name.
func (c *Conn) SetProfileProofs(proofs map[string]string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.proofs = maps.Clone(proofs)
}

// HasProfileProof reports whether a lock password is set for a profile name.
func (c *Conn) HasProfileProof(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.proofs[name]
	return ok
}

// Get reads a resource of the current profile.
func (c *Conn) Get(ctx context.Context, path, rawQuery string, out any) error {
	return c.do(ctx, request{method: http.MethodGet, path: path, rawQuery: rawQuery}, out)
}

// Query sends a POST that only reads (search, check-duplicates, previews).
func (c *Conn) Query(ctx context.Context, path string, body, out any) error {
	return c.do(ctx, request{method: http.MethodPost, path: path, body: body}, out)
}

// Mutate sends a request that changes data in the current profile.
func (c *Conn) Mutate(ctx context.Context, method, path string, body, out any) error {
	return c.do(ctx, request{method: method, path: path, body: body}, out)
}

// Healthz checks the unauthenticated health endpoint.
func (c *Conn) Healthz(ctx context.Context) error {
	return c.roundTrip(ctx, request{method: http.MethodGet, path: "/healthz", noScope: true}, nil)
}

// --- low-level request handling ---------------------------------------------

type request struct {
	method   string
	path     string // below /api/v1
	body     any
	noScope  bool // profile commands and auth endpoints
	noRetry  bool // login itself
	rawQuery string
}

// do performs an API call, decoding a JSON response into out (if non-nil).
// It logs in lazily, re-logs in once on 401 and re-selects the profile once on
// 423 (PROFILE_LOCKED / stale scope).
func (c *Conn) do(ctx context.Context, r request, out any) error {
	if !r.noRetry {
		if err := c.ensureLogin(ctx); err != nil {
			return err
		}
		if !r.noScope {
			if err := c.ensureScope(ctx); err != nil {
				return err
			}
		}
	}
	err := c.roundTrip(ctx, r, out)
	if r.noRetry || err == nil {
		return err
	}
	switch {
	case errors.Is(err, ErrUnauthorized) && c.opts.Password != "":
		c.resetSession()
		if err := c.ensureLogin(ctx); err != nil {
			return err
		}
		if !r.noScope {
			if err := c.ensureScope(ctx); err != nil {
				return err
			}
		}
		return c.roundTrip(ctx, r, out)
	case errors.Is(err, ErrProfileLocked) && !r.noScope:
		c.mu.Lock()
		c.scopeID = ""
		c.mu.Unlock()
		if err := c.ensureScope(ctx); err != nil {
			return err
		}
		return c.roundTrip(ctx, r, out)
	}
	return err
}

func (c *Conn) roundTrip(ctx context.Context, r request, out any) error {
	u := *c.base
	u.Path = c.base.Path + apiPrefix + r.path
	u.RawQuery = r.rawQuery

	var body io.Reader
	if r.body != nil {
		buf, err := json.Marshal(r.body)
		if err != nil {
			return fmt.Errorf("encode %s %s: %w", r.method, r.path, err)
		}
		body = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, r.method, u.String(), body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", buildinfo.UserAgent())
	if r.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.opts.Origin != "" {
		req.Header.Set("Origin", c.opts.Origin)
	}
	c.mu.Lock()
	if tok := c.cookies[sessionCookie]; tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if id := c.cookies[browserCookie]; id != "" {
		req.AddCookie(&http.Cookie{Name: browserCookie, Value: id})
	}
	if !r.noScope && c.scopeID != "" {
		req.Header.Set(scopeHeader, c.scopeID)
	}
	c.mu.Unlock()

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("wealthfolio %s %s: %w", r.method, r.path, err)
	}
	defer resp.Body.Close()
	c.captureCookies(resp)

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("wealthfolio %s %s: read body: %w", r.method, r.path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return ParseAPIError(r.method, r.path, resp.StatusCode, data)
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("wealthfolio %s %s: decode response: %w", r.method, r.path, err)
		}
	}
	return nil
}

// captureCookies keeps the session cookies Wealthfolio sets (login, sliding
// refresh after 50% of the TTL, anonymous browser id). They may carry the
// Secure flag although the internal hop is plain HTTP, so they are stored and
// sent manually instead of through a cookie jar.
func (c *Conn) captureCookies(resp *http.Response) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ck := range resp.Cookies() {
		switch ck.Name {
		case sessionCookie, browserCookie:
			if ck.Value == "" || ck.MaxAge < 0 {
				delete(c.cookies, ck.Name)
			} else {
				c.cookies[ck.Name] = ck.Value
			}
		}
	}
}

func (c *Conn) resetSession() {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.cookies, sessionCookie)
	c.authed = false
	c.scopeID = "" // grants belong to the login session
}

// --- authentication -----------------------------------------------------------

// AuthStatus returns whether the server requires a password.
func (c *Conn) AuthStatus(ctx context.Context) (AuthStatus, error) {
	var st AuthStatus
	err := c.roundTrip(ctx, request{method: http.MethodGet, path: "/auth/status", noScope: true}, &st)
	return st, err
}

func (c *Conn) ensureLogin(ctx context.Context) error {
	c.mu.Lock()
	authed := c.authed
	c.mu.Unlock()
	if authed {
		return nil
	}
	return c.Login(ctx)
}

// Login authenticates with the configured password. Against a server without
// authentication it only checks that no password is required. Wealthfolio
// rate-limits logins (burst 5, then 1 per 12 s per IP), so callers should log
// in once per run.
func (c *Conn) Login(ctx context.Context) error {
	if c.opts.Password == "" {
		st, err := c.AuthStatus(ctx)
		if err != nil {
			return err
		}
		if st.RequiresPassword {
			return errors.New("wealthfolio requires a password but none is configured (wealthfolio.password_file)")
		}
	} else {
		var resp struct {
			Authenticated bool `json:"authenticated"`
		}
		err := c.roundTrip(ctx, request{
			method: http.MethodPost, path: "/auth/login", noScope: true, noRetry: true,
			body: map[string]string{"password": c.opts.Password},
		}, &resp)
		if err != nil {
			if errors.Is(err, ErrUnauthorized) {
				return fmt.Errorf("wealthfolio login rejected: check wealthfolio.password_file: %w", err)
			}
			return fmt.Errorf("wealthfolio login: %w", err)
		}
		c.mu.Lock()
		hasToken := c.cookies[sessionCookie] != ""
		c.mu.Unlock()
		if !resp.Authenticated || !hasToken {
			return errors.New("wealthfolio login: no session cookie in response")
		}
	}
	c.mu.Lock()
	c.authed = true
	c.scopeID = ""
	c.mu.Unlock()
	return nil
}

// VerifyPassword checks a candidate password against Wealthfolio's login
// endpoint without touching the client's own session.
func (c *Conn) VerifyPassword(ctx context.Context, password string) (bool, error) {
	probe := &Conn{base: c.base, opts: c.opts, http: c.http, cookies: map[string]string{}}
	probe.opts.Password = password
	err := probe.Login(ctx)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, ErrUnauthorized) {
		return false, nil
	}
	return false, err
}

// --- profiles -----------------------------------------------------------------

// ProfileState lists profiles and the current grant of this login session.
func (c *Conn) ProfileState(ctx context.Context) (ProfileState, error) {
	var st ProfileState
	err := c.do(ctx, request{method: http.MethodPost, path: "/profiles/get_profile_state", body: struct{}{}, noScope: true}, &st)
	if err == nil {
		c.mu.Lock()
		c.profiles = map[string]Profile{}
		for _, p := range st.Profiles {
			c.profiles[p.ID] = p
		}
		c.mu.Unlock()
	}
	return st, err
}

// UseProfile selects the profile subsequent calls act on ("" = the server's
// default, which only works with a single unlocked profile). The grant is
// obtained lazily and renewed on 423.
func (c *Conn) UseProfile(profileID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.profileID != profileID {
		c.profileID = profileID
		c.scopeID = ""
	}
}

func (c *Conn) ensureScope(ctx context.Context) error {
	c.mu.Lock()
	profileID, scopeID := c.profileID, c.scopeID
	c.mu.Unlock()
	if profileID == "" || scopeID != "" {
		return nil
	}
	c.mu.Lock()
	p, known := c.profiles[profileID]
	c.mu.Unlock()
	if !known {
		if _, err := c.ProfileState(ctx); err != nil {
			return err
		}
		c.mu.Lock()
		p, known = c.profiles[profileID]
		c.mu.Unlock()
		if !known {
			return fmt.Errorf("wealthfolio profile %s not found", profileID)
		}
	}
	body := map[string]string{"profileId": profileID}
	if p.LockEnabled {
		c.mu.Lock()
		proof, ok := c.proofs[p.Name]
		c.mu.Unlock()
		if !ok {
			return fmt.Errorf("wealthfolio profile %q is locked: add its password in the sidecar's Settings page", p.Name)
		}
		body["proof"] = proof
	}
	var sess ProfileSession
	if err := c.do(ctx, request{method: http.MethodPost, path: "/profiles/unlock_profile", body: body, noScope: true}, &sess); err != nil {
		return fmt.Errorf("unlock wealthfolio profile %q: %w", p.Name, err)
	}
	c.mu.Lock()
	if c.profileID == profileID {
		c.scopeID = sess.ScopeID
	}
	c.mu.Unlock()
	return nil
}
