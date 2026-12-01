// Package connect implements the Enable Banking authorisation flow
// (DESIGN.md §5.4–5.5): starting an authorisation, completing it from the
// callback (or a pasted redirect URL), and recording sessions and accounts.
package connect

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

// CallbackPath is the redirect path registered in the Enable Banking control panel.
const CallbackPath = "/enablebanking/auth_callback"

const (
	stateTTL      = time.Hour
	consentMargin = 60 * time.Second
)

// Service runs the flow for the configured applications.
type Service struct {
	Store          *store.Store
	Apps           *eb.Registry
	PublicBaseURL  string // e.g. https://wfeb.home.example
	ConsentMaxDays int    // initial value; SetConsentMaxDays replaces it

	consentDays atomic.Int64
	Now         func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// RedirectURL is the callback URL sent to Enable Banking.
func (s *Service) RedirectURL() string {
	return strings.TrimRight(s.PublicBaseURL, "/") + CallbackPath
}

func (s *Service) client(appID string) (*eb.Client, error) {
	c, ok := s.Apps.Get(appID)
	if !ok {
		return nil, fmt.Errorf("unknown Enable Banking application %s", appID)
	}
	return c, nil
}

// StartRequest describes a new bank authorisation.
type StartRequest struct {
	AppID   string
	Country string // ISO 3166 alpha-2
	Bank    string // ASPSP name as listed by /aspsps
	// ConsentDays requested by the user; capped by the bank maximum and config.
	ConsentDays int
	PSU         eb.PSUHeaders
}

// ConsentDuration returns the consent length: min(bank maximum, configured
// maximum, requested), all converted to seconds (DESIGN.md §5.4).
func ConsentDuration(bankMaxSeconds int64, configMaxDays, requestedDays int) time.Duration {
	d := time.Duration(configMaxDays) * 24 * time.Hour
	if requestedDays > 0 {
		d = min(d, time.Duration(requestedDays)*24*time.Hour)
	}
	if bankMaxSeconds > 0 {
		d = min(d, time.Duration(bankMaxSeconds)*time.Second)
	}
	return d - consentMargin
}

// Start creates a single-use state, asks Enable Banking for an authorisation
// URL and returns it. The user must be sent there.
func (s *Service) Start(ctx context.Context, req StartRequest) (string, error) {
	c, err := s.client(req.AppID)
	if err != nil {
		return "", err
	}
	country := strings.ToUpper(strings.TrimSpace(req.Country))
	banks, err := c.ASPSPs(ctx, country)
	if err != nil {
		return "", fmt.Errorf("list banks: %w", err)
	}
	var bank *eb.ASPSP
	for i := range banks {
		if banks[i].Name == req.Bank {
			bank = &banks[i]
			break
		}
	}
	if bank == nil {
		return "", fmt.Errorf("bank %q not found in %s", req.Bank, country)
	}
	now := s.now()
	validUntil := now.Add(ConsentDuration(bank.MaximumConsentValidity, s.consentMaxDays(), req.ConsentDays)).Truncate(time.Second)

	state, err := randomState()
	if err != nil {
		return "", err
	}
	if err := s.Store.Q.InsertAuthState(ctx, db.InsertAuthStateParams{
		State: state, AppID: req.AppID, AspspName: bank.Name, AspspCountry: country, PsuType: "personal",
		ValidUntil: validUntil.Format(time.RFC3339), CreatedAt: now.Format(time.RFC3339),
		ExpiresAt: now.Add(stateTTL).Format(time.RFC3339),
	}); err != nil {
		return "", err
	}
	resp, err := c.StartAuth(ctx, eb.AuthRequest{
		Access:      eb.Access{ValidUntil: validUntil.Format(time.RFC3339), Balances: true, Transactions: true},
		ASPSP:       eb.ASPSPRef{Name: bank.Name, Country: country},
		State:       state,
		RedirectURL: s.RedirectURL(),
		PSUType:     "personal",
	}, req.PSU)
	if err != nil {
		return "", fmt.Errorf("start authorisation: %w", err)
	}
	return resp.URL, nil
}

func randomState() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// CallbackError is an error reported by the bank or Enable Banking in the
// redirect (e.g. access_denied, "Cancelled by user").
type CallbackError struct{ Code, Description string }

func (e *CallbackError) Error() string {
	if e.Description != "" {
		return fmt.Sprintf("authorisation failed: %s (%s)", e.Description, e.Code)
	}
	return "authorisation failed: " + e.Code
}

// ErrInvalidState: the state is unknown, already used or expired.
var ErrInvalidState = errors.New("this authorisation link is unknown, already used or expired; start again")

// Result summarises a completed authorisation.
type Result struct {
	SessionID  string
	AppID      string
	Bank       string
	ValidUntil string
	Accounts   []int64 // bank_accounts ids
}

// ParseRedirect extracts code, state and error from a pasted redirect URL. It
// accepts the full URL (any host: the redirect may have failed to load) or
// just its query string.
func ParseRedirect(raw string) (code, state string, cbErr *CallbackError, err error) {
	raw = strings.TrimSpace(raw)
	query := raw
	if u, perr := url.Parse(raw); perr == nil && (u.Scheme != "" || u.RawQuery != "") {
		if u.Scheme != "" && u.Path != CallbackPath {
			return "", "", nil, fmt.Errorf("the pasted URL does not end in %s", CallbackPath)
		}
		query = u.RawQuery
	}
	query = strings.TrimPrefix(query, "?")
	v, perr := url.ParseQuery(query)
	if perr != nil {
		return "", "", nil, fmt.Errorf("cannot read the pasted URL: %w", perr)
	}
	return queryParts(v)
}

func queryParts(v url.Values) (code, state string, cbErr *CallbackError, err error) {
	if len(v["state"]) != 1 || v.Get("state") == "" {
		return "", "", nil, errors.New("the redirect must contain exactly one state parameter")
	}
	state = v.Get("state")
	if e := v.Get("error"); e != "" {
		return "", state, &CallbackError{Code: e, Description: v.Get("error_description")}, nil
	}
	if len(v["code"]) != 1 || v.Get("code") == "" {
		return "", "", nil, errors.New("the redirect must contain exactly one code parameter")
	}
	return v.Get("code"), state, nil, nil
}

// CompleteFromQuery completes an authorisation from the callback's query.
func (s *Service) CompleteFromQuery(ctx context.Context, v url.Values) (*Result, error) {
	code, state, cbErr, err := queryParts(v)
	if err != nil {
		return nil, err
	}
	return s.complete(ctx, code, state, cbErr)
}

// CompleteFromPaste completes an authorisation from a pasted redirect URL.
func (s *Service) CompleteFromPaste(ctx context.Context, raw string) (*Result, error) {
	code, state, cbErr, err := ParseRedirect(raw)
	if err != nil {
		return nil, err
	}
	return s.complete(ctx, code, state, cbErr)
}

func (s *Service) complete(ctx context.Context, code, state string, cbErr *CallbackError) (*Result, error) {
	now := s.now()
	st, err := s.Store.Q.ConsumeAuthState(ctx, db.ConsumeAuthStateParams{Now: store.Str(now.Format(time.RFC3339)), State: state})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrInvalidState
	}
	if err != nil {
		return nil, err
	}
	if cbErr != nil {
		return nil, cbErr
	}
	c, err := s.client(st.AppID)
	if err != nil {
		return nil, err
	}
	sess, err := c.CreateSession(ctx, code)
	if err != nil {
		return nil, fmt.Errorf("create session: %w", err)
	}
	if sess.ASPSP.Name != "" && (sess.ASPSP.Name != st.AspspName || !strings.EqualFold(sess.ASPSP.Country, st.AspspCountry)) {
		return nil, fmt.Errorf("the authorised bank (%s) is not the one chosen (%s)", sess.ASPSP.Name, st.AspspName)
	}
	validUntil := sess.Access.ValidUntil
	if validUntil == "" {
		validUntil = st.ValidUntil
	}
	res := &Result{SessionID: sess.SessionID, AppID: st.AppID, Bank: st.AspspName, ValidUntil: validUntil}
	err = s.Store.Tx(ctx, func(q *db.Queries) error {
		if err := q.UpsertSession(ctx, db.UpsertSessionParams{
			SessionID: sess.SessionID, AppID: st.AppID, AspspName: st.AspspName, AspspCountry: st.AspspCountry,
			Status: eb.SessionAuthorized, ValidUntil: validUntil, AuthorizedAt: store.Str(now.Format(time.RFC3339)),
		}); err != nil {
			return err
		}
		keys := AccountKeys(sess.Accounts)
		for i, a := range sess.Accounts {
			if keys[i] == "" || a.UID == "" {
				continue // blocked/closed accounts have no uid; unidentifiable accounts are skipped
			}
			var hashes *string
			if len(a.IdentificationHashes) > 0 {
				b, _ := json.Marshal(a.IdentificationHashes)
				hashes = store.Str(string(b))
			}
			// An identity the user already attached to a known account
			// ("same account as", after a re-authorisation changed it).
			if known, err := q.GetBankAccountByAlias(ctx, db.GetBankAccountByAliasParams{
				IdentificationHash: keys[i], Currency: strings.ToUpper(a.Currency)}); err == nil {
				if err := q.UpsertBankAccountSource(ctx, db.UpsertBankAccountSourceParams{
					BankAccountID: known, SessionID: sess.SessionID, AccountUid: store.Str(a.UID), PsuStatus: store.Str(a.PSUStatus),
				}); err != nil {
					return err
				}
				res.Accounts = append(res.Accounts, known)
				continue
			}
			id, err := q.UpsertBankAccount(ctx, db.UpsertBankAccountParams{
				IdentificationHash:   keys[i],
				IdentificationHashes: hashes,
				Currency:             strings.ToUpper(a.Currency),
				DisplayName:          store.Str(displayName(a, st.AspspName)),
				IbanMasked:           store.Str(maskIBAN(a)),
				CashAccountType:      store.Str(a.CashAccountType),
				Product:              store.Str(a.Product),
			})
			if err != nil {
				return err
			}
			if err := q.UpsertBankAccountSource(ctx, db.UpsertBankAccountSourceParams{
				BankAccountID: id, SessionID: sess.SessionID, AccountUid: store.Str(a.UID), PsuStatus: store.Str(a.PSUStatus),
			}); err != nil {
				return err
			}
			res.Accounts = append(res.Accounts, id)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.supersede(ctx, c, res)
	return res, nil
}

// supersede retires older authorised sessions of the same application and
// bank whose accounts are all covered by the new session (a re-authorisation):
// they are marked SUPERSEDED locally and closed at Enable Banking, so they are
// neither polled nor reported as lost when they expire. Joint accounts use one
// application per holder and are never affected. Best effort: errors are ignored.
func (s *Service) supersede(ctx context.Context, c *eb.Client, res *Result) {
	q := s.Store.Q
	covered := map[int64]bool{}
	for _, id := range res.Accounts {
		covered[id] = true
	}
	sessions, err := q.ListSessions(ctx)
	if err != nil {
		return
	}
	newSess, err := q.GetSession(ctx, res.SessionID)
	if err != nil {
		return
	}
	for _, old := range sessions {
		if old.SessionID == res.SessionID || old.Status != eb.SessionAuthorized || old.AppID != newSess.AppID ||
			old.AspspName != newSess.AspspName || !strings.EqualFold(old.AspspCountry, newSess.AspspCountry) {
			continue
		}
		accts, err := q.ListAccountsForSession(ctx, old.SessionID)
		if err != nil || len(accts) == 0 {
			continue
		}
		all := true
		for _, id := range accts {
			all = all && covered[id]
		}
		if !all {
			continue // the old consent still serves an account the new one does not
		}
		_ = q.SetSessionStatus(ctx, db.SetSessionStatusParams{Status: SessionSuperseded,
			LastCheckedAt: store.Str(s.now().Format(time.RFC3339)), ClosedAt: store.Str(s.now().Format(time.RFC3339)),
			SessionID: old.SessionID})
		_ = c.DeleteSession(ctx, old.SessionID)
	}
}

// SessionSuperseded marks a session replaced by a newer authorisation of the
// same application and bank covering all its accounts (re-authorisation).
const SessionSuperseded = "SUPERSEDED"

// AccountKeys returns the identity key of each account of a session.
//
// The primary identification_hash is usually the IBAN plus the currency, but it
// is not unique: a card can share its current account's IBAN, and currency
// wallets can share one IBAN. Keys must not depend on which other accounts a
// session happens to contain (a card connected alone, and later together with
// its current account, must keep its key), so:
//   - current accounts (CACC, or no type) use the primary hash;
//   - other account types (cards, savings, …) use the primary hash plus their
//     most specific alternative hash: the smallest one that is not the primary
//     hash and not derived from the IBAN alone (IBAN-only hashes are shared by
//     every product on that IBAN);
//   - only if keys still collide within the session (no specific alternative
//     hash) are the colliding accounts told apart by stable descriptive fields.
//
// Keys never depend on uids, which change with every session. An empty key
// means the account cannot be identified.
func AccountKeys(accounts []eb.Account) []string {
	keys := make([]string, len(accounts))
	for i, a := range accounts {
		if a.IdentificationHash == "" {
			continue
		}
		keys[i] = a.IdentificationHash
		if a.CashAccountType != "" && a.CashAccountType != "CACC" {
			if alt := specificHash(a); alt != "" {
				keys[i] = a.IdentificationHash + "#" + alt
			}
		}
	}
	groups := map[string][]int{}
	for i, a := range accounts {
		if keys[i] != "" {
			g := keys[i] + "|" + strings.ToUpper(a.Currency)
			groups[g] = append(groups[g], i)
		}
	}
	for _, members := range groups {
		if len(members) < 2 {
			continue
		}
		for _, i := range members {
			a := accounts[i]
			sum := sha256.Sum256([]byte(a.CashAccountType + "|" + a.Product + "|" + a.Name))
			keys[i] += "#d:" + hex.EncodeToString(sum[:8])
		}
	}
	return keys
}

// specificHash returns the smallest alternative hash that identifies the
// account itself rather than its IBAN.
func specificHash(a eb.Account) string {
	alts := append([]string(nil), a.IdentificationHashes...)
	sort.Strings(alts)
	for _, h := range alts {
		if h != a.IdentificationHash && !ibanOnlyHash(h) {
			return h
		}
	}
	return ""
}

// ibanOnlyHash reports whether a hash is computed from the IBAN (and currency)
// only. Hashes are "<base64 JSON field list>.<digest>".
func ibanOnlyHash(h string) bool {
	spec, _, ok := strings.Cut(h, ".")
	if !ok {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(spec)
	if err != nil {
		return false
	}
	var fields [][]string
	if json.Unmarshal(raw, &fields) != nil || len(fields) == 0 {
		return false
	}
	for _, f := range fields {
		p := strings.Join(f, ".")
		if p != "account.account_id.iban" && p != "account.currency" {
			return false
		}
	}
	return true
}

func displayName(a eb.Account, bank string) string {
	name := strings.TrimSpace(a.Name)
	if name == "" {
		name = strings.TrimSpace(a.Product)
	}
	if name == "" {
		name = bank
	}
	if m := maskIBAN(a); m != "" {
		name += " " + m
	}
	return name
}

// maskIBAN keeps only the last 4 characters of the account number.
func maskIBAN(a eb.Account) string {
	if a.AccountID == nil {
		return ""
	}
	n := strings.ReplaceAll(a.AccountID.IBAN, " ", "")
	if n == "" && a.AccountID.Other != nil {
		n = a.AccountID.Other.Identification
	}
	if len(n) < 4 {
		return ""
	}
	return "…" + n[len(n)-4:]
}

// CheckSessions refreshes the status of authorised sessions (DESIGN.md §5.5):
// sessions past valid_until are marked EXPIRED locally; others are queried
// (GET /sessions/{id}, which does not reach the bank). It returns the sessions
// that are no longer authorised.
func (s *Service) CheckSessions(ctx context.Context) ([]db.EbSession, error) {
	sessions, err := s.Store.Q.ListSessions(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	var lost []db.EbSession
	for _, sess := range sessions {
		if sess.Status != eb.SessionAuthorized {
			continue
		}
		status, lastErr := sess.Status, (*string)(nil)
		if sess.ValidUntil <= now.Format(time.RFC3339) {
			status = eb.SessionExpired
		} else if c, ok := s.Apps.Get(sess.AppID); ok {
			info, err := c.GetSession(ctx, sess.SessionID)
			switch {
			case errors.Is(err, eb.ErrSessionInvalid):
				status = eb.SessionExpired
			case err != nil:
				msg := err.Error()
				lastErr = &msg
			case info.Status != "":
				status = info.Status
			}
		}
		var closedAt *string
		if status != eb.SessionAuthorized {
			closedAt = store.Str(now.Format(time.RFC3339))
			sess.Status = status
			lost = append(lost, sess)
		}
		if err := s.Store.Q.SetSessionStatus(ctx, db.SetSessionStatusParams{
			Status: status, LastCheckedAt: store.Str(now.Format(time.RFC3339)), LastError: lastErr,
			ClosedAt: closedAt, SessionID: sess.SessionID,
		}); err != nil {
			return lost, err
		}
	}
	return lost, nil
}

// SetConsentMaxDays changes the consent length asked for new connections.
func (s *Service) SetConsentMaxDays(days int) { s.consentDays.Store(int64(days)) }

func (s *Service) consentMaxDays() int {
	if d := s.consentDays.Load(); d > 0 {
		return int(d)
	}
	return s.ConsentMaxDays
}
