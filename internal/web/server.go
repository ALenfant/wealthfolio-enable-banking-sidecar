// Package web serves the sidecar's UI (DESIGN.md §11): server-rendered
// html/template pages with htmx, embedded in the binary.
package web

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/app"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/buildinfo"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/config"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/connect"
	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

const sessionCookie = "wfeb_session"

// Server is the web UI.
type Server struct {
	App         *app.App
	pages       map[string]*template.Template
	trusted     []netip.Prefix
	secure      bool   // Secure cookies (public URL is https)
	statusToken string // bearer token for GET /status (web.status_token_file)
	limiter     *loginLimiter
	syncMu      sync.Mutex
	Now         func() time.Time
	disabled    bool // no authentication (allow_unauthenticated)
	// NextSync reports the next scheduled sync (set by serve).
	NextSync func() time.Time

	previewMu sync.Mutex
	previews  map[string]*storedPreview

	// wfMu serialises use of the UI's Wealthfolio client: selecting a profile
	// and the calls that follow must not interleave between requests.
	wfMu sync.Mutex
}

// New builds the server.
func New(a *app.App) (*Server, error) {
	s := &Server{App: a, limiter: newLoginLimiter(5, time.Minute), Now: time.Now}
	for _, p := range a.Config.Web.TrustedProxies {
		if pre, err := netip.ParsePrefix(p); err == nil {
			s.trusted = append(s.trusted, pre)
		} else if addr, err := netip.ParseAddr(p); err == nil {
			s.trusted = append(s.trusted, netip.PrefixFrom(addr, addr.BitLen()))
		}
	}
	s.secure = strings.HasPrefix(a.Config.PublicBaseURL, "https://")
	if a.WFPassword == "" {
		if !a.Config.Web.AllowUnauthenticated {
			return nil, errors.New("the web UI login uses the Wealthfolio password, but none is configured; " +
				"set wealthfolio.password_file or web.allow_unauthenticated: true (LAN-only / proxy auth)")
		}
		s.disabled = true
	}
	if f := a.Config.Web.StatusTokenFile; f != "" {
		tok, err := config.ReadSecretFile(f)
		if err != nil {
			return nil, fmt.Errorf("web.status_token_file: %w", err)
		}
		s.statusToken = tok
	}
	if err := s.parseTemplates(); err != nil {
		return nil, err
	}
	return s, nil
}

var funcs = template.FuncMap{
	"lower":          strings.ToLower,
	"pathEscape":     url.PathEscape,
	"amount":         amount,
	"reasonText":     reasonText,
	"previewSummary": previewSummary,
	"typeText":       activityTypeText,
	"plural":         plural,
	"runSummary":     runSummary,
	"statusText":     statusText,
	"statusClass":    func(s string) string { return statusClasses[s] },
	"gapText":        gapText,
	"deref": func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	},
	"short": func(s string) string {
		if len(s) > 10 {
			return s[:10]
		}
		return s
	},
	"version": buildinfo.String,
}

func (s *Server) parseTemplates() error {
	s.pages = map[string]*template.Template{}
	entries, err := fs.ReadDir(templateFS, "templates")
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if name == "layout.html" {
			continue
		}
		t, err := template.New("layout.html").Funcs(funcs).Funcs(template.FuncMap{
			"since": func(ts string) string { return since(ts, s.Now().In(s.App.Location)) },
		}).ParseFS(templateFS, "templates/layout.html", "templates/"+name)
		if err != nil {
			return fmt.Errorf("template %s: %w", name, err)
		}
		s.pages[strings.TrimSuffix(name, ".html")] = t
	}
	return nil
}

// Handler returns the HTTP handler with middleware applied.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /status", s.status) // session or bearer token
	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("POST /login", s.loginSubmit)
	mux.HandleFunc("POST /logout", s.logout)
	// The callback is reachable without a session: the single-use state authenticates it.
	mux.HandleFunc("GET "+connect.CallbackPath, s.callback)

	auth := http.NewServeMux()
	auth.HandleFunc("GET /{$}", s.dashboard)
	auth.HandleFunc("GET /connect", s.connectPage)
	auth.HandleFunc("GET /connect/banks", s.connectBanks)
	auth.HandleFunc("POST /connect", s.connectStart)
	auth.HandleFunc("POST /connect/paste", s.connectPaste)
	auth.HandleFunc("GET /accounts", s.accountsPage)
	auth.HandleFunc("POST /accounts/{id}/mapping", s.saveMapping)
	auth.HandleFunc("POST /accounts/{id}/rebuild", s.rebuildLedger)
	auth.HandleFunc("POST /accounts/{id}/merge", s.mergeAccount)
	auth.HandleFunc("POST /accounts/{id}/sign", s.saveSign)
	auth.HandleFunc("POST /sync", s.syncNow)
	auth.HandleFunc("POST /connections/{id}/disconnect", s.disconnect)
	auth.HandleFunc("POST /notifications/test", s.testNotification)
	auth.HandleFunc("POST /preview", s.previewRun)
	auth.HandleFunc("GET /preview/{token}", s.previewPage)
	auth.HandleFunc("POST /preview/{token}/import", s.previewImport)
	auth.HandleFunc("GET /runs", s.runsPage)
	auth.HandleFunc("GET /issues", s.issuesPage)
	auth.HandleFunc("POST /issues/{id}/ack", s.ackIssue)
	auth.HandleFunc("POST /issues/{id}/confirm", s.confirmIssue)
	auth.HandleFunc("POST /issues/{id}/resolve", s.resolveIssue)
	auth.HandleFunc("GET /settings", s.settingsPage)
	auth.HandleFunc("GET /setup/app", s.wizardPage)
	auth.HandleFunc("POST /setup/app", s.addAccountHolder)
	auth.HandleFunc("POST /settings/schedule", s.saveSchedule)
	auth.HandleFunc("POST /settings/apps/{id}/check", s.checkAppNow)
	auth.HandleFunc("POST /settings/apps/{id}/key", s.replaceAppKey)
	auth.HandleFunc("POST /settings/apps/{id}/remove", s.removeApp)
	auth.HandleFunc("POST /settings/wealthfolio/profiles", s.saveProfilePassword)
	auth.HandleFunc("POST /settings/wealthfolio/profiles/{name}/delete", s.deleteProfilePassword)
	auth.HandleFunc("POST /settings/notifications/urls", s.saveDestinations)
	auth.HandleFunc("POST /settings/{section}", s.saveSettings)
	mux.Handle("/", s.requireSession(auth))

	csrf := http.NewCrossOriginProtection()
	return securityHeaders(csrf.Handler(mux))
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; frame-ancestors 'none'; form-action 'self' https:")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

// --- rendering --------------------------------------------------------------------

type pageData struct {
	Title string
	Nav   string
	Flash string
	Warn  string
	Error string
	// FlashPlaced: the page shows Flash itself, next to what it is about.
	FlashPlaced bool
	IssueCount  int // open issues, for the navigation
	LoggedIn    bool
	Data        any
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, page string, status int, d pageData) {
	t, ok := s.pages[page]
	if !ok {
		http.Error(w, "unknown page", http.StatusInternalServerError)
		return
	}
	if d.Flash == "" {
		d.Flash = flash(r, "msg")
	}
	if d.Error == "" {
		d.Error = flash(r, "err")
	}
	d.Warn = flash(r, "warn")
	d.LoggedIn = s.disabled || s.sessionValid(r)
	if d.LoggedIn {
		if issues, err := s.App.Store.Q.ListOpenIssues(r.Context()); err == nil {
			d.IssueCount = len(issues)
		}
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, d); err != nil {
		s.App.Log.Error("render", "page", page, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

// flashKey signs the messages carried by redirects, so a crafted link cannot
// display arbitrary text inside the UI (per process; old links just lose it).
var flashKey = func() []byte {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return b
}()

func flashSig(key, msg string) string {
	m := hmac.New(sha256.New, flashKey)
	m.Write([]byte(key + "\x00" + msg))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil)[:16])
}

func redirectMsg(w http.ResponseWriter, r *http.Request, path, key, msg string) {
	if msg != "" {
		if u, err := url.Parse(path); err == nil {
			q := u.Query()
			q.Set(key, msg)
			q.Set("sig", flashSig(key, msg))
			u.RawQuery = q.Encode()
			path = u.String()
		}
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

// flash returns a redirect message when its signature is valid.
func flash(r *http.Request, key string) string {
	q := r.URL.Query()
	msg := q.Get(key)
	if msg == "" || !hmac.Equal([]byte(q.Get("sig")), []byte(flashSig(key, msg))) {
		return ""
	}
	return msg
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.App.Store.DB.PingContext(ctx); err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte("ok"))
}

// --- sessions & login (DESIGN.md §11.1) ----------------------------------------------

func (s *Server) sessionValid(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return false
	}
	_, err = s.App.Store.Q.GetWebSession(r.Context(), db.GetWebSessionParams{ID: sessionKey(c.Value), ExpiresAt: s.Now().UTC().Format(time.RFC3339)})
	return err == nil
}

// sessionKey is how a session id is stored: a copy of the database does not
// hold usable session cookies.
func sessionKey(id string) string {
	h := sha256.Sum256([]byte(id))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

func (s *Server) requireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.disabled && !s.sessionValid(r) {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	if s.disabled {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.render(w, r, "login", http.StatusOK, pageData{Title: "Sign in"})
}

func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if !s.limiter.allow(ip.String(), s.Now()) {
		s.render(w, r, "login", http.StatusTooManyRequests, pageData{Title: "Sign in", Error: "Too many attempts. Wait a minute and try again."})
		return
	}
	pw := r.PostFormValue("password")
	if subtle.ConstantTimeCompare([]byte(pw), []byte(s.App.WFPassword)) != 1 {
		s.App.Log.Warn("failed UI login", "client", ip.String())
		s.render(w, r, "login", http.StatusUnauthorized, pageData{Title: "Sign in", Error: "Wrong password. Use your Wealthfolio password."})
		return
	}
	id := randomToken()
	now := s.Now().UTC()
	exp := now.Add(s.App.Config.Web.SessionTTL)
	if err := s.App.Store.Q.InsertWebSession(r.Context(), db.InsertWebSessionParams{
		ID: sessionKey(id), CreatedAt: now.Format(time.RFC3339), ExpiresAt: exp.Format(time.RFC3339),
	}); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	_ = s.App.Store.Q.DeleteExpiredWebSessions(r.Context(), now.Format(time.RFC3339))
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: id, Path: "/", Expires: exp,
		HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		_ = s.App.Store.Q.DeleteWebSession(r.Context(), sessionKey(c.Value))
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.secure})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

type loginLimiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	hits   map[string][]time.Time
	swept  time.Time
}

func newLoginLimiter(max int, window time.Duration) *loginLimiter {
	return &loginLimiter{max: max, window: window, hits: map[string][]time.Time{}}
}

func (l *loginLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.hits) > 1000 && now.Sub(l.swept) > 10*time.Second { // many addresses (scanners): drop expired ones
		l.swept = now
		for k, ts := range l.hits {
			if len(ts) == 0 || now.Sub(ts[len(ts)-1]) >= l.window {
				delete(l.hits, k)
			}
		}
	}
	var kept []time.Time
	for _, t := range l.hits[key] {
		if now.Sub(t) < l.window {
			kept = append(kept, t)
		}
	}
	if len(kept) >= l.max {
		l.hits[key] = kept
		return false
	}
	l.hits[key] = append(kept, now)
	return true
}

// --- client IP and PSU headers (DESIGN.md §6.4) --------------------------------------

// clientIP returns the browser's IP: the connection peer, or — when the peer
// is a trusted proxy — the right-most untrusted address of X-Forwarded-For.
func (s *Server) clientIP(r *http.Request) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	peer = peer.Unmap()
	if !s.isTrusted(peer) {
		return peer
	}
	hops := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		a = a.Unmap()
		if !s.isTrusted(a) {
			return a
		}
	}
	return peer
}

func (s *Server) isTrusted(a netip.Addr) bool {
	for _, p := range s.trusted {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// psuHeaders builds the PSU headers of a user-present request. A request only
// counts as user-present when the browser has a public IP: private, loopback
// and link-local addresses identify nothing to the bank, so without one the
// sync runs unattended, under the bank's daily limit (DESIGN.md §6.4).
func (s *Server) psuHeaders(r *http.Request) eb.PSUHeaders {
	ip := s.clientIP(r)
	if !ip.IsValid() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
		return nil
	}
	h := eb.PSUHeaders{"Psu-Ip-Address": ip.String()}
	if ua := r.UserAgent(); ua != "" {
		h["Psu-User-Agent"] = ua
	}
	for _, name := range []string{"Accept", "Accept-Language", "Accept-Encoding"} {
		if v := r.Header.Get(name); v != "" {
			h["Psu-"+name] = v
		}
	}
	return h
}

// amount formats a bank amount with at least two decimals.
func amount(d decimal.Decimal) string {
	if d.Exponent() >= -2 {
		return d.StringFixed(2)
	}
	return d.String()
}
