package connect

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

// fakeEB serves /aspsps, /auth and /sessions.
type fakeEB struct {
	deleted   []string
	lastAuth  eb.AuthRequest
	sessionN  int
	accounts  []eb.Account
	aspspName string
}

func (f *fakeEB) handler(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/aspsps":
		fmt.Fprint(w, `{"aspsps":[{"name":"Mock ASPSP","country":"FI","maximum_consent_validity":7776000}]}`)
	case "/auth":
		_ = json.NewDecoder(r.Body).Decode(&f.lastAuth)
		fmt.Fprint(w, `{"url":"https://auth.example/bank?x=1","authorization_id":"a1"}`)
	case "/sessions":
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["code"] != "good-code" {
			w.WriteHeader(422)
			fmt.Fprint(w, `{"message":"bad code","error":"WRONG_AUTHORIZATION_CODE"}`)
			return
		}
		f.sessionN++
		name := f.aspspName
		if name == "" {
			name = "Mock ASPSP"
		}
		_ = json.NewEncoder(w).Encode(eb.Session{
			SessionID: fmt.Sprintf("sess-%d", f.sessionN), Accounts: f.accounts,
			ASPSP: eb.ASPSPRef{Name: name, Country: "FI"}, Access: eb.Access{ValidUntil: "2027-02-15T12:00:00Z"},
		})
	default:
		if id, ok := strings.CutPrefix(r.URL.Path, "/sessions/"); ok {
			if r.Method == http.MethodDelete {
				f.deleted = append(f.deleted, id)
				fmt.Fprint(w, `{}`)
				return
			}
			switch id {
			case "revoked":
				fmt.Fprint(w, `{"status":"REVOKED"}`)
			case "gone":
				w.WriteHeader(401)
				fmt.Fprint(w, `{"message":"x","error":"EXPIRED_SESSION"}`)
			default:
				fmt.Fprint(w, `{"status":"AUTHORIZED"}`)
			}
			return
		}
		http.NotFound(w, r)
	}
}

func setup(t *testing.T) (*Service, *fakeEB, *time.Time) {
	t.Helper()
	ctx := context.Background()
	st, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := &fakeEB{accounts: []eb.Account{
		{UID: "uid-1", IdentificationHash: "hash-1", Currency: "eur", Name: "Current", CashAccountType: "CACC",
			AccountID: &eb.AccountIdentification{IBAN: "FI04 5523 1152 4535 47"}},
		{UID: "", IdentificationHash: "hash-closed", Currency: "EUR"}, // blocked: no uid
	}}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	c, err := eb.New(eb.Options{AppID: "6f1c2d3e-0000-4000-8000-000000000001", PrivateKey: key, BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	svc := &Service{Store: st, Apps: eb.NewRegistry(map[string]*eb.Client{c.AppID(): c}), PublicBaseURL: "https://localhost:8181/",
		ConsentMaxDays: 180, Now: func() time.Time { return now }}
	return svc, f, &now
}

func TestConsentDurationUnits(t *testing.T) {
	// Bank 90 days (in seconds) vs config 180 days → 90 days − 60 s.
	if got := ConsentDuration(7776000, 180, 0); got != 90*24*time.Hour-time.Minute {
		t.Fatalf("got %s", got)
	}
	// Config wins when lower; user request wins when lower still.
	if got := ConsentDuration(15552000, 30, 0); got != 30*24*time.Hour-time.Minute {
		t.Fatalf("got %s", got)
	}
	if got := ConsentDuration(15552000, 180, 7); got != 7*24*time.Hour-time.Minute {
		t.Fatalf("got %s", got)
	}
}

func TestFullFlowWithPastedURL(t *testing.T) {
	svc, f, now := setup(t)
	ctx := context.Background()
	authURL, err := svc.Start(ctx, StartRequest{AppID: "6f1c2d3e-0000-4000-8000-000000000001", Country: "fi", Bank: "Mock ASPSP"})
	if err != nil {
		t.Fatal(err)
	}
	if authURL != "https://auth.example/bank?x=1" {
		t.Fatalf("auth url %q", authURL)
	}
	if f.lastAuth.RedirectURL != "https://localhost:8181/enablebanking/auth_callback" {
		t.Errorf("redirect_url = %q", f.lastAuth.RedirectURL)
	}
	if !f.lastAuth.Access.Balances || !f.lastAuth.Access.Transactions || f.lastAuth.PSUType != "personal" {
		t.Errorf("access = %+v", f.lastAuth)
	}
	wantUntil := now.Add(90*24*time.Hour - time.Minute).Format(time.RFC3339)
	if f.lastAuth.Access.ValidUntil != wantUntil {
		t.Errorf("valid_until = %s, want %s", f.lastAuth.Access.ValidUntil, wantUntil)
	}

	pasted := "https://localhost:8181/enablebanking/auth_callback?state=" + url.QueryEscape(f.lastAuth.State) + "&code=good-code"
	res, err := svc.CompleteFromPaste(ctx, pasted)
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID != "sess-1" || len(res.Accounts) != 1 || res.ValidUntil != "2027-02-15T12:00:00Z" {
		t.Fatalf("result = %+v", res)
	}
	acct, err := svc.Store.Q.GetBankAccount(ctx, res.Accounts[0])
	if err != nil {
		t.Fatal(err)
	}
	if acct.Currency != "EUR" || *acct.IbanMasked != "…3547" || *acct.DisplayName != "Current …3547" {
		t.Errorf("account = %+v", acct)
	}
	// The same state cannot be replayed.
	if _, err := svc.CompleteFromPaste(ctx, pasted); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("replay: %v", err)
	}
}

func TestJointAccountTwoSessionsOneAccount(t *testing.T) {
	svc, f, _ := setup(t)
	ctx := context.Background()
	var ids []int64
	for range 2 {
		if _, err := svc.Start(ctx, StartRequest{AppID: "6f1c2d3e-0000-4000-8000-000000000001", Country: "FI", Bank: "Mock ASPSP"}); err != nil {
			t.Fatal(err)
		}
		res, err := svc.CompleteFromQuery(ctx, url.Values{"state": {f.lastAuth.State}, "code": {"good-code"}})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, res.Accounts...)
	}
	if ids[0] != ids[1] {
		t.Fatalf("same identification hash must map to one bank account: %v", ids)
	}
	srcs, err := svc.Store.Q.ListSourcesForAccount(ctx, ids[0])
	if err != nil || len(srcs) != 2 {
		t.Fatalf("sources = %+v, %v", srcs, err)
	}
}

func TestCallbackErrorsAndMismatch(t *testing.T) {
	svc, f, now := setup(t)
	ctx := context.Background()
	start := func() string {
		if _, err := svc.Start(ctx, StartRequest{AppID: "6f1c2d3e-0000-4000-8000-000000000001", Country: "FI", Bank: "Mock ASPSP"}); err != nil {
			t.Fatal(err)
		}
		return f.lastAuth.State
	}

	// User cancelled at the bank.
	st := start()
	_, err := svc.CompleteFromQuery(ctx, url.Values{"state": {st}, "error": {"access_denied"}, "error_description": {"Cancelled by user"}})
	var cb *CallbackError
	if !errors.As(err, &cb) || cb.Description != "Cancelled by user" {
		t.Fatalf("expected CallbackError, got %v", err)
	}

	// Bank mismatch.
	st = start()
	f.aspspName = "Other Bank"
	if _, err := svc.CompleteFromQuery(ctx, url.Values{"state": {st}, "code": {"good-code"}}); err == nil || !strings.Contains(err.Error(), "not the one chosen") {
		t.Fatalf("expected bank mismatch, got %v", err)
	}
	f.aspspName = ""

	// Expired state (> 1 h).
	st = start()
	*now = now.Add(61 * time.Minute)
	if _, err := svc.CompleteFromQuery(ctx, url.Values{"state": {st}, "code": {"good-code"}}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("expected expired state, got %v", err)
	}

	// Duplicate parameters are rejected.
	if _, err := svc.CompleteFromQuery(ctx, url.Values{"state": {"a", "b"}, "code": {"x"}}); err == nil {
		t.Fatal("expected error for two states")
	}
}

func TestParseRedirect(t *testing.T) {
	code, state, cbErr, err := ParseRedirect("  ?code=c1&state=s1 ")
	if err != nil || code != "c1" || state != "s1" || cbErr != nil {
		t.Fatalf("%q %q %v %v", code, state, cbErr, err)
	}
	if _, _, _, err := ParseRedirect("https://evil.example/other?code=c&state=s"); err == nil {
		t.Fatal("expected wrong path error")
	}
	_, _, cbErr, err = ParseRedirect("https://localhost:8181/enablebanking/auth_callback?state=s&error=access_denied")
	if err != nil || cbErr == nil || cbErr.Code != "access_denied" {
		t.Fatalf("%v %v", cbErr, err)
	}
}

func TestCheckSessions(t *testing.T) {
	svc, _, _ := setup(t)
	ctx := context.Background()
	add := func(id, until string) {
		if err := svc.Store.Q.UpsertSession(ctx, db.UpsertSessionParams{SessionID: id, AppID: "6f1c2d3e-0000-4000-8000-000000000001",
			AspspName: "Mock ASPSP", AspspCountry: "FI", Status: eb.SessionAuthorized, ValidUntil: until}); err != nil {
			t.Fatal(err)
		}
	}
	add("ok", "2027-01-01T00:00:00Z")
	add("revoked", "2027-01-01T00:00:00Z")
	add("gone", "2027-01-01T00:00:00Z")
	add("old", "2026-11-01T00:00:00Z") // past valid_until: no API call needed
	lost, err := svc.CheckSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, l := range lost {
		got[l.SessionID] = l.Status
	}
	want := map[string]string{"revoked": "REVOKED", "gone": "EXPIRED", "old": "EXPIRED"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("lost = %v, want %v", got, want)
	}
	if s, _ := svc.Store.Q.GetSession(ctx, "ok"); s.Status != eb.SessionAuthorized || s.LastCheckedAt == nil {
		t.Fatalf("ok session = %+v", s)
	}
}

func hashOf(fields string, digest string) string {
	return base64.StdEncoding.EncodeToString([]byte(fields)) + "." + digest
}

func TestAccountKeysIndependentOfOtherAccounts(t *testing.T) {
	ibanCur := hashOf(`[["account","account_id","iban"],["account","currency"]]`, "D1")
	ibanOnly := hashOf(`[["account","account_id","iban"]]`, "D2")
	cardPAN := hashOf(`[["account","account_id","other","scheme_name"],["account","account_id","other","identification"]]`, "PAN")
	current := eb.Account{UID: "u1", IdentificationHash: ibanCur, Currency: "EUR", CashAccountType: "CACC",
		IdentificationHashes: []string{ibanCur, ibanOnly}}
	card := eb.Account{UID: "u2", IdentificationHash: ibanCur, Currency: "EUR", CashAccountType: "CARD",
		IdentificationHashes: []string{ibanCur, ibanOnly, cardPAN}}

	alone := AccountKeys([]eb.Account{card})
	together := AccountKeys([]eb.Account{current, card})
	if alone[0] != together[1] {
		t.Fatalf("the card's key changed when its current account appeared: %q vs %q", alone[0], together[1])
	}
	if together[0] != ibanCur || together[1] != ibanCur+"#"+cardPAN {
		t.Fatalf("keys = %q", together)
	}
	// Re-authorisation (new uids, other order) keeps the keys.
	current.UID, card.UID = "x1", "x2"
	if again := AccountKeys([]eb.Account{card, current}); again[0] != together[1] || again[1] != together[0] {
		t.Fatalf("keys after re-authorisation = %q", again)
	}
	// Two cards without a specific hash: descriptive fallback, still distinct.
	c1 := eb.Account{UID: "a", IdentificationHash: ibanCur, Currency: "EUR", CashAccountType: "CARD", Name: "Visa", IdentificationHashes: []string{ibanCur, ibanOnly}}
	c2 := c1
	c2.UID, c2.Name = "b", "Mastercard"
	if k := AccountKeys([]eb.Account{c1, c2}); k[0] == k[1] || !strings.Contains(k[0], "#d:") {
		t.Fatalf("fallback keys = %q", k)
	}
	if k := AccountKeys([]eb.Account{{UID: "u4"}}); k[0] != "" {
		t.Fatal("accounts without a hash must get no key")
	}
}

func TestCardSharingIBANGetsItsOwnBankAccount(t *testing.T) {
	svc, f, _ := setup(t)
	ctx := context.Background()
	f.accounts = []eb.Account{
		{UID: "uid-cur", IdentificationHash: "hash-iban", IdentificationHashes: []string{"hash-iban"}, Currency: "EUR", CashAccountType: "CACC", Name: "Current"},
		{UID: "uid-card", IdentificationHash: "hash-iban", IdentificationHashes: []string{"hash-iban", "res-card"}, Currency: "EUR", CashAccountType: "CARD", Name: "Card"},
	}
	if _, err := svc.Start(ctx, StartRequest{AppID: "6f1c2d3e-0000-4000-8000-000000000001", Country: "FI", Bank: "Mock ASPSP"}); err != nil {
		t.Fatal(err)
	}
	res, err := svc.CompleteFromQuery(ctx, url.Values{"state": {f.lastAuth.State}, "code": {"good-code"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Accounts) != 2 || res.Accounts[0] == res.Accounts[1] {
		t.Fatalf("card merged into the current account: %v", res.Accounts)
	}
	card, _ := svc.Store.Q.GetBankAccount(ctx, res.Accounts[1])
	if card.IdentificationHash != "hash-iban#res-card" || card.IdentificationHashes == nil {
		t.Fatalf("card account = %+v", card)
	}
}

func TestReauthoriseSupersedesOldSession(t *testing.T) {
	svc, f, _ := setup(t)
	ctx := context.Background()
	for range 2 {
		if _, err := svc.Start(ctx, StartRequest{AppID: "6f1c2d3e-0000-4000-8000-000000000001", Country: "FI", Bank: "Mock ASPSP"}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.CompleteFromQuery(ctx, url.Values{"state": {f.lastAuth.State}, "code": {"good-code"}}); err != nil {
			t.Fatal(err)
		}
	}
	old, _ := svc.Store.Q.GetSession(ctx, "sess-1")
	if old.Status != SessionSuperseded || old.ClosedAt == nil {
		t.Fatalf("old session = %+v", old)
	}
	if strings.Join(f.deleted, ",") != "sess-1" {
		t.Fatalf("deleted at Enable Banking: %v", f.deleted)
	}
	if cur, _ := svc.Store.Q.GetSession(ctx, "sess-2"); cur.Status != eb.SessionAuthorized {
		t.Fatalf("new session = %+v", cur)
	}
	if lost, err := svc.CheckSessions(ctx); err != nil || len(lost) != 0 {
		t.Fatalf("a superseded session is not a lost connection: %+v %v", lost, err)
	}
}

func TestNewSessionWithFewerAccountsKeepsOldOne(t *testing.T) {
	svc, f, _ := setup(t)
	ctx := context.Background()
	connect := func() {
		if _, err := svc.Start(ctx, StartRequest{AppID: "6f1c2d3e-0000-4000-8000-000000000001", Country: "FI", Bank: "Mock ASPSP"}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.CompleteFromQuery(ctx, url.Values{"state": {f.lastAuth.State}, "code": {"good-code"}}); err != nil {
			t.Fatal(err)
		}
	}
	f.accounts = append(f.accounts, eb.Account{UID: "uid-2", IdentificationHash: "hash-2", Currency: "EUR", CashAccountType: "CACC"})
	connect()
	f.accounts = f.accounts[:1] // the user only shared one account this time
	connect()
	if old, _ := svc.Store.Q.GetSession(ctx, "sess-1"); old.Status != eb.SessionAuthorized {
		t.Fatalf("old session still needed for the other account: %+v", old)
	}
}

func TestReconnectWithAliasedHashReusesAccount(t *testing.T) {
	svc, f, _ := setup(t)
	ctx := context.Background()
	q := svc.Store.Q
	known, _ := q.UpsertBankAccount(ctx, db.UpsertBankAccountParams{IdentificationHash: "hash-known", Currency: "EUR"})
	if err := q.InsertBankAccountAlias(ctx, db.InsertBankAccountAliasParams{IdentificationHash: "hash-1", Currency: "EUR", BankAccountID: known}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Start(ctx, StartRequest{AppID: "6f1c2d3e-0000-4000-8000-000000000001", Country: "FI", Bank: "Mock ASPSP"}); err != nil {
		t.Fatal(err)
	}
	res, err := svc.CompleteFromQuery(ctx, url.Values{"state": {f.lastAuth.State}, "code": {"good-code"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Accounts) != 1 || res.Accounts[0] != known {
		t.Fatalf("accounts %v, want [%d]", res.Accounts, known)
	}
	all, _ := q.ListBankAccounts(ctx)
	if len(all) != 1 {
		t.Fatalf("a new bank account was created: %d accounts", len(all))
	}
}
