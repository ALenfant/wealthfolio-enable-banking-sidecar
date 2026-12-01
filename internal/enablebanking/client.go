// Package enablebanking is a client for the Enable Banking API (account
// information only), one instance per application (DESIGN.md §5).
package enablebanking

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/buildinfo"
)

// DefaultBaseURL is the Enable Banking API (sandbox and production apps alike).
const DefaultBaseURL = "https://api.enablebanking.com"

// MaxPages caps a single transactions fetch (DESIGN.md §6.2).
const MaxPages = 500

// PSUHeaders are forwarded on user-present requests so the bank's background
// limits do not apply (DESIGN.md §6.4). Keys are canonical header names
// (Psu-Ip-Address, Psu-User-Agent, …). Nil means an unattended request.
type PSUHeaders map[string]string

// Client calls Enable Banking on behalf of one application.
type Client struct {
	appID string
	key   *rsa.PrivateKey
	base  string
	http  *http.Client
	now   func() time.Time

	mu       sync.Mutex
	token    string
	tokenExp time.Time
}

// Options configures a Client.
type Options struct {
	AppID      string
	PrivateKey *rsa.PrivateKey
	BaseURL    string       // default DefaultBaseURL
	HTTPClient *http.Client // default: 60 s timeout
	Now        func() time.Time
}

// New creates a client. It performs no network calls.
func New(opts Options) (*Client, error) {
	if strings.TrimSpace(opts.AppID) == "" || opts.PrivateKey == nil {
		return nil, errors.New("enable banking: app id and private key are required")
	}
	c := &Client{
		appID: strings.TrimSpace(opts.AppID), key: opts.PrivateKey,
		base: strings.TrimRight(opts.BaseURL, "/"), http: opts.HTTPClient, now: opts.Now,
	}
	if c.base == "" {
		c.base = DefaultBaseURL
	}
	if c.http == nil {
		c.http = &http.Client{Timeout: 60 * time.Second}
	}
	if c.now == nil {
		c.now = time.Now
	}
	return c, nil
}

// AppID returns the application id.
func (c *Client) AppID() string { return c.appID }

func (c *Client) bearer() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if c.token != "" && c.tokenExp.Sub(now) > jwtTTL-jwtReuse {
		return c.token, nil
	}
	tok, exp, err := signToken(c.appID, c.key, now)
	if err != nil {
		return "", fmt.Errorf("enable banking: sign JWT: %w", err)
	}
	c.token, c.tokenExp = tok, exp
	return tok, nil
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, body any, psu PSUHeaders, out any) error {
	tok, err := c.bearer()
	if err != nil {
		return err
	}
	u := c.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", buildinfo.UserAgent())
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range psu {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// Network errors may embed the URL; it carries no secrets (token is a header).
		return fmt.Errorf("enable banking %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return fmt.Errorf("enable banking %s %s: read body: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return parseAPIError(method, path, resp.StatusCode, data)
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("enable banking %s %s: decode response: %w", method, path, err)
		}
	}
	return nil
}

// Application returns the application's registration (validates key + app id).
func (c *Client) Application(ctx context.Context) (*Application, error) {
	var a Application
	if err := c.do(ctx, http.MethodGet, "/application", nil, nil, nil, &a); err != nil {
		return nil, err
	}
	return &a, nil
}

// ASPSPs lists banks offering account information for personal accounts in a country.
func (c *Client) ASPSPs(ctx context.Context, country string) ([]ASPSP, error) {
	q := url.Values{"service": {"AIS"}, "psu_type": {"personal"}}
	if country != "" {
		q.Set("country", strings.ToUpper(country))
	}
	var resp struct {
		ASPSPs []ASPSP `json:"aspsps"`
	}
	if err := c.do(ctx, http.MethodGet, "/aspsps", q, nil, nil, &resp); err != nil {
		return nil, err
	}
	return resp.ASPSPs, nil
}

// StartAuth starts a bank authorisation; the user must be sent to the returned URL.
func (c *Client) StartAuth(ctx context.Context, req AuthRequest, psu PSUHeaders) (*AuthResponse, error) {
	var resp AuthResponse
	if err := c.do(ctx, http.MethodPost, "/auth", nil, req, psu, &resp); err != nil {
		return nil, err
	}
	if resp.URL == "" {
		return nil, errors.New("enable banking: /auth returned no URL")
	}
	return &resp, nil
}

// CreateSession exchanges the authorisation code from the redirect for a session.
func (c *Client) CreateSession(ctx context.Context, code string) (*Session, error) {
	var s Session
	if err := c.do(ctx, http.MethodPost, "/sessions", nil, map[string]string{"code": code}, nil, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// GetSession returns a session's status.
func (c *Client) GetSession(ctx context.Context, sessionID string) (*SessionInfo, error) {
	var s SessionInfo
	if err := c.do(ctx, http.MethodGet, "/sessions/"+url.PathEscape(sessionID), nil, nil, nil, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// DeleteSession closes a session (and the bank consent where possible).
func (c *Client) DeleteSession(ctx context.Context, sessionID string) error {
	return c.do(ctx, http.MethodDelete, "/sessions/"+url.PathEscape(sessionID), nil, nil, nil, nil)
}

// Balances returns an account's balances.
func (c *Client) Balances(ctx context.Context, accountUID string, psu PSUHeaders) ([]Balance, error) {
	var resp struct {
		Balances []Balance `json:"balances"`
	}
	if err := c.do(ctx, http.MethodGet, "/accounts/"+url.PathEscape(accountUID)+"/balances", nil, nil, psu, &resp); err != nil {
		return nil, err
	}
	return resp.Balances, nil
}

// PageFunc is called before each transactions page is requested (page is
// 1-based). Returning an error aborts the fetch; used for rate budgeting.
type PageFunc func(page int) error

// Transactions fetches every page of an account's transactions. Parameters stay
// identical across pages; empty pages carrying a key are followed. A repeated
// continuation key or more than MaxPages pages fails the whole fetch with a
// *PaginationError (never a silent truncation, DESIGN.md §6.2).
func (c *Client) Transactions(ctx context.Context, accountUID string, q TransactionsQuery, psu PSUHeaders, beforePage PageFunc) ([]Transaction, int, error) {
	base := url.Values{}
	if q.DateFrom != "" {
		base.Set("date_from", q.DateFrom)
	}
	if q.DateTo != "" {
		base.Set("date_to", q.DateTo)
	}
	if q.TransactionStatus != "" {
		base.Set("transaction_status", q.TransactionStatus)
	}
	if q.Strategy != "" {
		base.Set("strategy", q.Strategy)
	}
	path := "/accounts/" + url.PathEscape(accountUID) + "/transactions"

	var all []Transaction
	seen := map[string]bool{}
	key := ""
	for page := 1; ; page++ {
		if page > MaxPages {
			return nil, page - 1, &PaginationError{Reason: fmt.Sprintf("more than %d pages", MaxPages), Pages: page - 1}
		}
		if beforePage != nil {
			if err := beforePage(page); err != nil {
				return nil, page - 1, err
			}
		}
		qv := url.Values{}
		for k, v := range base {
			qv[k] = v
		}
		if key != "" {
			qv.Set("continuation_key", key)
		}
		var p transactionsPage
		if err := c.do(ctx, http.MethodGet, path, qv, nil, psu, &p); err != nil {
			return nil, page, err
		}
		all = append(all, p.Transactions...)
		if p.ContinuationKey == "" {
			return all, page, nil
		}
		if seen[p.ContinuationKey] {
			return nil, page, &PaginationError{Reason: "continuation key repeated", Pages: page}
		}
		seen[p.ContinuationKey] = true
		key = p.ContinuationKey
	}
}
