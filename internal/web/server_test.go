package web

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"github.com/shopspring/decimal"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/app"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/config"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/connect"
	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/notify"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/syncer"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wfwrite"
)

const appID = "6f1c2d3e-0000-4000-8000-000000000001"

// foreignEBRow, when set, is the sourceRecordId of an extra activity in
// a-cash imported for a bank account the sidecar no longer knows.
var foreignEBRow string

// manualRowDate is the date of a-cash's manual activity, as Wealthfolio stores it.
var manualRowDate = "2026-11-02T00:00:00+00:00"

// fakeWF answers the calls the UI makes to list mapping targets.
func fakeWF(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/api/v1")
		switch p {
		case "/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "wf_session", Value: "tok"})
			fmt.Fprint(w, `{"authenticated":true}`)
		case "/app/info":
			fmt.Fprint(w, `{"version":"3.13.1"}`)
		case "/profiles/get_profile_state":
			fmt.Fprint(w, `{"profiles":[{"id":"p1","name":"Main","lockEnabled":false}]}`)
		case "/profiles/unlock_profile":
			fmt.Fprint(w, `{"profileId":"p1","scopeId":"s1"}`)
		case "/accounts":
			fmt.Fprint(w, `[{"id":"a-cash","name":"Checking","accountType":"CASH","currency":"EUR","isActive":true,"trackingMode":"TRANSACTIONS"},
				{"id":"a-sec","name":"Broker","accountType":"SECURITIES","currency":"EUR","isActive":true,"trackingMode":"TRANSACTIONS"},
				{"id":"a-hold","name":"Cash holdings","accountType":"CASH","currency":"EUR","isActive":true,"trackingMode":"HOLDINGS"}]`)
		case "/activities/search":
			var req wf.SearchRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if len(req.AccountIDFilter) == 1 && req.AccountIDFilter[0] == "a-cash" {
				// Newest first: an activity the sidecar imported, then a manual one.
				extra, n := "", 2
				if foreignEBRow != "" {
					extra, n = fmt.Sprintf(`{"id":"f","accountId":"a-cash","date":"2026-11-13T00:00:00+00:00","status":"POSTED","activityType":"DEPOSIT","currency":"EUR","updatedAt":"u","sourceSystem":"ENABLE_BANKING","sourceRecordId":%q},`, foreignEBRow), 3
				}
				fmt.Fprintf(w, `{"data":[%s{"id":"eb","accountId":"a-cash","date":"2026-11-12T00:00:00+00:00","status":"POSTED","activityType":"DEPOSIT","currency":"EUR","updatedAt":"u","sourceSystem":"ENABLE_BANKING"},
					{"id":"x","accountId":"a-cash","date":%q,"status":"POSTED","activityType":"DEPOSIT","currency":"EUR","updatedAt":"u"}],"meta":{"totalRowCount":%d}}`, extra, manualRowDate, n)
				return
			}
			fmt.Fprint(w, `{"data":[],"meta":{"totalRowCount":0}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

type testEnv struct {
	server *Server
	srv    *httptest.Server
	client *http.Client
	app    *app.App
}

func newEnv(t *testing.T) *testEnv { return newEnvWith(t, nil) }

func newEnvWith(t *testing.T, tweak func(*config.Config)) *testEnv {
	t.Helper()
	ctx := context.Background()
	st, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	wfSrv := fakeWF(t)
	wfc, w, _ := wfwrite.Open(wf.Options{BaseURL: wfSrv.URL, Password: "pw"}, st)
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	ebc, _ := eb.New(eb.Options{AppID: appID, PrivateKey: key, BaseURL: "http://127.0.0.1:1"})
	cfg := config.Default()
	cfg.PublicBaseURL = "https://wfeb.example"
	cfg.Web.TrustedProxies = []string{"10.0.0.0/8"}
	if tweak != nil {
		tweak(&cfg)
	}
	a := &app.App{Config: &cfg, Log: slog.New(slog.DiscardHandler), Store: st, WF: wfc, WFUI: wfc, WFPassword: "pw",
		EB: eb.NewRegistry(nil), Location: time.UTC}
	a.EB.Set(appID, ebc, "Me")
	a.Connect = &connect.Service{Store: st, Apps: a.EB, PublicBaseURL: cfg.PublicBaseURL, ConsentMaxDays: 180}
	a.Engine = &syncer.Engine{Store: st, WF: wfc, W: w, EB: a.EB, Location: time.UTC, Log: a.Log}
	a.Notifier = &notify.Notifier{Store: st, Log: a.Log, Send: func(context.Context, string, string, string) error { return nil }}
	a.UseSettings(cfg.Settings())
	s, err := New(a)
	if err != nil {
		t.Fatal(err)
	}
	s.secure = false // httptest serves plain HTTP
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &testEnv{server: s, srv: srv, client: client, app: a}
}

func (e *testEnv) get(t *testing.T, path string) (*http.Response, string) {
	t.Helper()
	resp, err := e.client.Get(e.srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func (e *testEnv) post(t *testing.T, path string, form url.Values) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func (e *testEnv) login(t *testing.T) {
	t.Helper()
	resp, _ := e.post(t, "/login", url.Values{"password": {"pw"}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Fatalf("login: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestLoginRequiredAndPagesRender(t *testing.T) {
	e := newEnv(t)
	if resp, _ := e.get(t, "/"); resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("unauthenticated dashboard: %d", resp.StatusCode)
	}
	if resp, body := e.get(t, "/healthz"); resp.StatusCode != 200 || body != "ok" {
		t.Fatalf("healthz: %d %q", resp.StatusCode, body)
	}
	if resp, _ := e.post(t, "/login", url.Values{"password": {"nope"}}); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d", resp.StatusCode)
	}
	e.login(t)
	for _, p := range []string{"/", "/connect", "/accounts", "/runs", "/issues"} {
		resp, body := e.get(t, p)
		if resp.StatusCode != 200 || !strings.Contains(body, "</html>") {
			t.Errorf("%s: %d", p, resp.StatusCode)
		}
		if resp.Header.Get("Content-Security-Policy") == "" {
			t.Errorf("%s: no CSP", p)
		}
	}
	// Mapping targets: only eligible accounts, with the start-date suggestion.
	if _, err := e.app.Store.Q.UpsertBankAccount(context.Background(), db.UpsertBankAccountParams{IdentificationHash: "h", Currency: "EUR", DisplayName: store.Str("Current …1234")}); err != nil {
		t.Fatal(err)
	}
	_, body := e.get(t, "/accounts")
	if !strings.Contains(body, `data-last="2026-11-02" data-start="2026-11-03" >Main / Checking (CASH, EUR)<`) {
		t.Errorf("eligible target missing:\n%s", body)
	}
	if strings.Contains(body, "Broker") || strings.Contains(body, "Cash holdings") {
		t.Error("ineligible accounts listed")
	}
	// Logout invalidates the session.
	e.post(t, "/logout", nil)
	if resp, _ := e.get(t, "/"); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("after logout: %d", resp.StatusCode)
	}
}

func TestCrossOriginPostRejected(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/sync", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site POST: %d", resp.StatusCode)
	}
}

func TestMappingValidation(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	id, _ := e.app.Store.Q.UpsertBankAccount(ctx, db.UpsertBankAccountParams{IdentificationHash: "h", Currency: "EUR"})
	path := fmt.Sprintf("/accounts/%d/mapping", id)

	cases := []struct {
		form url.Values
		want string
	}{
		{url.Values{"target": {"p1|a-sec"}, "start_date": {"2026-11-05"}}, "eligible"},
		{url.Values{"target": {"p1|a-cash"}, "start_date": {"2026-11-01"}}, "overlaps"},
		{url.Values{"target": {"p1|a-cash"}, "start_date": {"nope"}}, "Invalid start date"},
	}
	for _, tc := range cases {
		resp, body := e.post(t, path, tc.form)
		if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, tc.want) {
			t.Errorf("%v: %d, no %q", tc.form, resp.StatusCode, tc.want)
		}
	}
	resp, _ := e.post(t, path, url.Values{"target": {"p1|a-cash"}, "start_date": {"2026-11-03"}, "enabled": {"on"}})
	if loc, _ := url.QueryUnescape(resp.Header.Get("Location")); !strings.Contains(loc, "Mapped to Main / Checking") {
		t.Fatalf("save: %q", loc)
	}
	m, err := e.app.Store.Q.GetMapping(ctx, id)
	if err != nil || m.WfAccountID != "a-cash" || m.WfAccountType != "CASH" || m.Enabled != 1 || m.ImportPending != 0 {
		t.Fatalf("mapping = %+v, %v", m, err)
	}
}

func TestClientIPAndPSUHeaders(t *testing.T) {
	s := &Server{trusted: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "10.0.0.2:5555" // trusted proxy
	req.Header.Set("X-Forwarded-For", "198.51.100.9, 10.0.0.3")
	req.Header.Set("User-Agent", "Firefox")
	req.Header.Set("Accept-Language", "fr")
	if ip := s.clientIP(req); ip.String() != "198.51.100.9" {
		t.Fatalf("client ip = %s", ip)
	}
	h := s.psuHeaders(req)
	if h["Psu-Ip-Address"] != "198.51.100.9" || h["Psu-User-Agent"] != "Firefox" || h["Psu-Accept-Language"] != "fr" {
		t.Fatalf("psu = %v", h)
	}
	// Untrusted peer: X-Forwarded-For is ignored; private IPs are not sent.
	req.RemoteAddr = "192.168.1.20:1234"
	if ip := s.clientIP(req); ip.String() != "192.168.1.20" {
		t.Fatalf("spoofed ip accepted: %s", ip)
	}
	if h := s.psuHeaders(req); h != nil {
		t.Fatalf("without a public IP the request must be unattended, got %v", h)
	}
}

func TestLoginRateLimit(t *testing.T) {
	l := newLoginLimiter(2, time.Minute)
	now := time.Now()
	if !l.allow("ip", now) || !l.allow("ip", now) || l.allow("ip", now) {
		t.Fatal("limiter")
	}
	if !l.allow("ip", now.Add(61*time.Second)) {
		t.Fatal("window not sliding")
	}
}

func TestIssuesPageOffersResolutions(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	q := e.app.Store.Q
	id, _ := q.UpsertBankAccount(ctx, db.UpsertBankAccountParams{IdentificationHash: "h", Currency: "EUR"})
	entryID, err := q.InsertLedgerEntry(ctx, db.InsertLedgerEntryParams{BankAccountID: id, RecordID: "r:B1:2026-11-13",
		SourceRecordID: "eb:x:r:B1", Status: "POSTED", State: "conflict", Fingerprint: "f", TxDate: "2026-11-13",
		Amount: "7", Direction: "DBIT", CounterpartyNorm: store.Str("cafe"), FirstSeenAt: "t", LastSeenAt: "t", RecordJson: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.InsertIssue(ctx, db.InsertIssueParams{Kind: "ambiguous", BankAccountID: &id, LedgerEntryID: &entryID,
		DetailJson: store.Str(`{"reason":"several pending transactions could be this booked one"}`), CreatedAt: "2026-11-18T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	resp, body := e.get(t, "/issues")
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	for _, want := range []string{"Which pending transaction is this?", "Create as a new activity", "Skip this transaction", "−7 · cafe"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
}

func TestVanishGuardIssueCanBeConfirmed(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	q := e.app.Store.Q
	id, _ := q.UpsertBankAccount(ctx, db.UpsertBankAccountParams{IdentificationHash: "h", Currency: "EUR"})
	p := "p1"
	if err := q.UpsertMapping(ctx, db.UpsertMappingParams{BankAccountID: id, WfProfileID: &p, WfAccountID: "a-cash",
		WfAccountType: "CASH", Currency: "EUR", StartDate: "2026-10-01", Enabled: 1, Now: "t"}); err != nil {
		t.Fatal(err)
	}
	issueID, _ := q.InsertIssue(ctx, db.InsertIssueParams{Kind: syncer.IssueVanishGuard, BankAccountID: &id,
		DetailJson: store.Str(`{"reason":"6 of the 10 activities imported for this account are no longer in Wealthfolio."}`), CreatedAt: "t"})
	_, body := e.get(t, "/issues")
	for _, want := range []string{"Imported activities vanished", "Yes, I deleted them"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	resp, _ := e.post(t, fmt.Sprintf("/issues/%d/confirm", issueID), nil)
	if resp.StatusCode != http.StatusSeeOther || !strings.Contains(resp.Header.Get("Location"), "msg=") {
		t.Fatalf("confirm: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if m, _ := q.GetMapping(ctx, id); m.OverrideVanish != 1 {
		t.Fatal("override not set")
	}
}

func TestLookalikeAndBreakerIssuesOfferTheirChoices(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	q := e.app.Store.Q
	id, _ := q.UpsertBankAccount(ctx, db.UpsertBankAccountParams{IdentificationHash: "h", Currency: "EUR"})
	entryID, _ := q.InsertLedgerEntry(ctx, db.InsertLedgerEntryParams{BankAccountID: id, RecordID: "r:F1:2026-11-10",
		SourceRecordID: "eb:x:r:F1", Status: "POSTED", State: "conflict", Fingerprint: "f", TxDate: "2026-11-10",
		Amount: "10", Direction: "DBIT", FirstSeenAt: "t", LastSeenAt: "t", RecordJson: "{}"})
	_, _ = q.InsertIssue(ctx, db.InsertIssueParams{Kind: syncer.IssueLookalike, BankAccountID: &id, LedgerEntryID: &entryID,
		DetailJson: store.Str(`{"reason":"identical","target":"41","target_record":"r:E1:2026-11-10"}`), CreatedAt: "t"})
	_, _ = q.InsertIssue(ctx, db.InsertIssueParams{Kind: syncer.IssueBreaker, BankAccountID: &id,
		DetailJson: store.Str(`{"reason":"The bank returned 6 transactions"}`), CreatedAt: "t"})
	_, body := e.get(t, "/issues")
	for _, want := range []string{"Already imported under another id?", "Same transaction", `name="target" value="41"`,
		"Different, import it", "Possible duplicates held back", "Import anyway"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(body, "Skip this transaction") {
		t.Error("lookalike issues offer Same / New only")
	}
}

func TestOverlapWarningIgnoresOwnImports(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	id, _ := e.app.Store.Q.UpsertBankAccount(ctx, db.UpsertBankAccountParams{IdentificationHash: "h", Currency: "EUR"})
	_, body := e.get(t, "/accounts")
	if !strings.Contains(body, `data-last="2026-11-02"`) {
		t.Fatalf("the sidecar's own imports must not count as manual history:\n%s", body)
	}
	// After the manual history: no confirmation needed, even though imported rows are newer.
	resp, _ := e.post(t, fmt.Sprintf("/accounts/%d/mapping", id), url.Values{"target": {"p1|a-cash"}, "start_date": {"2026-11-10"}})
	if loc, _ := url.QueryUnescape(resp.Header.Get("Location")); !strings.Contains(loc, "Mapped to") {
		t.Fatalf("save: %q", loc)
	}
}

func TestPreviewPageTicksSuggestedOnly(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	amt := "20"
	over := []wf.ActivityDetails{{ID: "m1", Date: "2026-11-10T00:00:00+00:00", Amount: &amt, ActivityType: "WITHDRAWAL"}}
	rec := func(id string) normalize.Record {
		return normalize.Record{ID: id, Date: "2026-11-10", Direction: "DBIT", Amount: decimal.RequireFromString("20"), Currency: "EUR", Status: "BOOK"}
	}
	token := e.server.putPreview(&storedPreview{BankAccountID: 1, Name: "Checking", Created: e.server.Now(), Preview: &syncer.Preview{
		Creates: []syncer.PreviewRow{{Record: rec("a"), Overlaps: over, Suggested: true}, {Record: rec("b"), Overlaps: over}}}})
	_, body := e.get(t, "/preview/"+token)
	if n := strings.Count(body, "checked"); n != 1 {
		t.Fatalf("checked boxes = %d, want 1", n)
	}
	for _, want := range []string{">Import <span data-import-count>1</span> of 2<", "/preview/" + token + "/import"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
}

func TestDashboardOffersImportWithoutPreview(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	q := e.app.Store.Q
	id, _ := q.UpsertBankAccount(ctx, db.UpsertBankAccountParams{IdentificationHash: "h", Currency: "EUR"})
	p := "p1"
	_ = q.UpsertMapping(ctx, db.UpsertMappingParams{BankAccountID: id, WfProfileID: &p, WfAccountID: "a-cash",
		WfAccountType: "CASH", Currency: "EUR", StartDate: "2026-11-03", Enabled: 1, Now: "t"})
	_, body := e.get(t, "/")
	for _, want := range []string{"Preview first import", "Import without preview", `name="skip_preview"`, "required"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	resp, _ := e.post(t, "/preview/nope/import", nil)
	if loc, _ := url.QueryUnescape(resp.Header.Get("Location")); !strings.Contains(loc, "expired") {
		t.Fatalf("unknown preview: %q", loc)
	}
}

// importedAccount creates a bank account whose ledger belongs to Wealthfolio
// account "a-old" and is no longer mapped.
func importedAccount(t *testing.T, e *testEnv) int64 {
	t.Helper()
	ctx := context.Background()
	q := e.app.Store.Q
	id, _ := q.UpsertBankAccount(ctx, db.UpsertBankAccountParams{IdentificationHash: "h", Currency: "EUR"})
	if _, err := q.InsertLedgerEntry(ctx, db.InsertLedgerEntryParams{BankAccountID: id, RecordID: "r:E1:2026-11-10",
		SourceRecordID: "eb:x:r:E1", Status: "POSTED", State: "written", Fingerprint: "f", TxDate: "2026-11-10",
		Amount: "10", Direction: "DBIT", FirstSeenAt: "t", LastSeenAt: "t", RecordJson: "{}"}); err != nil {
		t.Fatal(err)
	}
	old := "a-old"
	if err := q.SetLedgerAccount(ctx, db.SetLedgerAccountParams{LedgerWfAccountID: &old, ID: id}); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestRemapToOtherAccountRejected(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	id := importedAccount(t, e)
	if _, body := e.post(t, fmt.Sprintf("/accounts/%d/mapping", id), url.Values{"target": {"p1|a-cash"}, "start_date": {"2026-11-20"}}); !strings.Contains(body, "another Wealthfolio account") {
		t.Fatal("remap not refused")
	}
	if _, err := e.app.Store.Q.GetMapping(context.Background(), id); err == nil {
		t.Fatal("mapping saved")
	}
}

func TestUnmapForgetAllowsRemap(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	q := e.app.Store.Q
	id := importedAccount(t, e)
	p := "p1"
	_ = q.UpsertMapping(ctx, db.UpsertMappingParams{BankAccountID: id, WfProfileID: &p, WfAccountID: "a-old",
		WfAccountType: "CASH", Currency: "EUR", StartDate: "2026-11-03", Enabled: 1, Now: "t"})
	_, body := e.get(t, "/accounts")
	if !strings.Contains(body, ">Unlink and forget history<") {
		t.Fatal("forget option missing")
	}
	resp, _ := e.post(t, fmt.Sprintf("/accounts/%d/mapping", id), url.Values{"action": {"forget"}})
	if loc, _ := url.QueryUnescape(resp.Header.Get("Location")); !strings.Contains(loc, "forgotten") {
		t.Fatalf("forget: %q", loc)
	}
	if n, _ := q.CountLedgerEntries(ctx, id); n != 0 {
		t.Fatalf("ledger not cleared: %d", n)
	}
	resp, _ = e.post(t, fmt.Sprintf("/accounts/%d/mapping", id), url.Values{"target": {"p1|a-cash"}, "start_date": {"2026-11-20"}})
	if loc, _ := url.QueryUnescape(resp.Header.Get("Location")); !strings.Contains(loc, "Mapped to") {
		t.Fatalf("remap after forget: %q", loc)
	}
}

func TestStatusEndpoint(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "status_token")
	if err := os.WriteFile(tokenFile, []byte("s3cret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := newEnvWith(t, func(c *config.Config) { c.Web.StatusTokenFile = tokenFile })
	e.server.Now = func() time.Time { return time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC) }
	ctx := context.Background()
	q := e.app.Store.Q
	id, _ := q.UpsertBankAccount(ctx, db.UpsertBankAccountParams{IdentificationHash: "h", Currency: "EUR", DisplayName: store.Str("Current …1234")})
	p := "p1"
	_ = q.UpsertMapping(ctx, db.UpsertMappingParams{BankAccountID: id, WfProfileID: &p, WfAccountID: "a-cash",
		WfAccountType: "CASH", Currency: "EUR", StartDate: "2026-11-03", Enabled: 1, Now: "t"})
	_ = q.SetLastSuccess(ctx, db.SetLastSuccessParams{LastSuccessAt: store.Str("2026-11-19T05:00:09Z"), BankAccountID: id})
	runID, _ := q.InsertRun(ctx, db.InsertRunParams{Trigger: "schedule", StartedAt: "2026-11-19T05:00:00Z"})
	_ = q.FinishRun(ctx, db.FinishRunParams{FinishedAt: store.Str("2026-11-19T05:00:09Z"), Status: store.Str("ok"),
		ReportJson: store.Str(`{"accounts":[{"bank_account_id":1,"status":"skipped","reason":"backoff","created":0}]}`), ID: runID})

	get := func(auth string) (int, map[string]any) {
		req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/status", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	if code, _ := get(""); code != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", code)
	}
	if code, _ := get("Bearer wrong"); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", code)
	}
	code, out := get("Bearer s3cret-token")
	if code != http.StatusOK {
		t.Fatalf("token: %d", code)
	}
	b, _ := json.Marshal(out)
	for _, want := range []string{`"status":"ok"`, `"reason":"backoff"`, `"name":"Current …1234"`, `"open_issues":0`, `"version"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %s in %s", want, b)
		}
	}
	// A logged-in session works too (log in on the real clock: the cookie jar
	// drops cookies whose expiry is already past).
	pinned := e.server.Now
	e.server.Now = time.Now
	e.login(t)
	e.server.Now = pinned
	if code, _ := get(""); code != http.StatusOK {
		t.Fatalf("session: %d", code)
	}
	// A failed run, or no run for two days, answers 503 for monitors.
	failed, _ := q.InsertRun(ctx, db.InsertRunParams{Trigger: "schedule", StartedAt: "2026-11-19T06:00:00Z"})
	_ = q.FinishRun(ctx, db.FinishRunParams{FinishedAt: store.Str("2026-11-19T06:00:01Z"), Status: store.Str("error"),
		ReportJson: store.Str(`{"status":"error","error":"wealthfolio login failed","accounts":[]}`), ID: failed})
	if code, out := get(""); code != http.StatusServiceUnavailable || out["healthy"] != false {
		t.Fatalf("failed run: %d %v", code, out)
	}
	_ = q.FinishRun(ctx, db.FinishRunParams{FinishedAt: store.Str("2026-11-19T06:00:01Z"), Status: store.Str("ok"), ReportJson: store.Str(`{}`), ID: failed})
	e.server.Now = func() time.Time { return time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC) }
	if code, _ := get("Bearer s3cret-token"); code != http.StatusServiceUnavailable {
		t.Fatalf("stale: %d", code)
	}
}

func TestEveryIssueKindHasATitle(t *testing.T) {
	for _, kind := range []string{"invalid", "ambiguous", "changed", "economics", "pending_kept", "conflict", "balance_gap",
		"mapping_invalid", syncer.IssueVanishGuard, syncer.IssueLookalike, syncer.IssueBreaker, "deep_read_due",
		"psu_rejected", "history_short", syncer.IssueHistoryEmpty, "gap_possible", "no_direction", "skipped_rows",
		"pending_stale", syncer.IssueRedate, syncer.IssueTransferLink, syncer.IssueWriteRefused, syncer.IssueWFUnverified} {
		if issueTitles[kind] == "" {
			t.Errorf("no title for issue kind %q", kind)
		}
	}
}

func TestForgedFlashMessagesAreIgnored(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	if _, body := e.get(t, "/?err=Call+0800+support+now&msg=Your+bank+was+hacked"); strings.Contains(body, "Call 0800") || strings.Contains(body, "hacked") {
		t.Fatal("unsigned flash text rendered")
	}
	// Messages the server itself redirects with are shown.
	resp, _ := e.post(t, "/issues/999/confirm", nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if _, body := e.get(t, resp.Header.Get("Location")); !strings.Contains(body, "issue not found") {
		t.Fatalf("signed flash not rendered (%s)", resp.Header.Get("Location"))
	}
}

func TestLoginLimiterPrunes(t *testing.T) {
	l := newLoginLimiter(5, time.Minute)
	t0 := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	for i := range 20000 {
		l.allow(fmt.Sprintf("198.51.%d.%d", i/256, i%256), t0)
	}
	l.allow("203.0.113.9", t0.Add(2*time.Minute)) // every earlier entry expired
	if n := len(l.hits); n > 1 {
		t.Fatalf("limiter kept %d keys", n)
	}
}

func TestSessionIDsAreStoredHashed(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	u, _ := url.Parse(e.srv.URL)
	var cookie string
	for _, c := range e.client.Jar.Cookies(u) {
		cookie = c.Value
	}
	var stored string
	if err := e.app.Store.DB.QueryRow(`SELECT id FROM web_sessions`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if cookie == "" || stored == cookie {
		t.Fatalf("session id stored in clear (cookie %q)", cookie)
	}
	if resp, _ := e.get(t, "/"); resp.StatusCode != http.StatusOK {
		t.Fatalf("session not recognised: %d", resp.StatusCode)
	}
}

func TestStatusUnhealthyWithoutRuns(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "status_token")
	_ = os.WriteFile(tokenFile, []byte("tok"), 0o600)
	e := newEnvWith(t, func(c *config.Config) { c.Web.StatusTokenFile = tokenFile })
	req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/status", nil)
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("no run yet: %d", resp.StatusCode)
	}
}

func TestPendingIssuesOfferVoidAndKeep(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	q := e.app.Store.Q
	id, _ := q.UpsertBankAccount(ctx, db.UpsertBankAccountParams{IdentificationHash: "h", Currency: "EUR"})
	entryID, _ := q.InsertLedgerEntry(ctx, db.InsertLedgerEntryParams{BankAccountID: id, RecordID: "r:P1:2026-08-01",
		WfActivityID: store.Str("a1"), SourceRecordID: "eb:x:r:P1", Status: "PENDING", State: "written", Fingerprint: "f",
		TxDate: "2026-08-01", Amount: "9", Direction: "DBIT", FirstSeenAt: "t", LastSeenAt: "t", RecordJson: "{}"})
	_, _ = q.InsertIssue(ctx, db.InsertIssueParams{Kind: "pending_stale", BankAccountID: &id, LedgerEntryID: &entryID,
		DetailJson: store.Str(`{"reason":"older than 90 days"}`), CreatedAt: "t"})
	_, body := e.get(t, "/issues")
	for _, want := range []string{"Pending for too long", `value="void"`, "Delete this pending activity from Wealthfolio", `value="keep_pending"`, "Keep it as pending"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
}

// statusEnv maps one bank account, records a run whose report holds the
// given account reason, and the account's last success.
func statusEnv(t *testing.T, reason, lastSuccess string) *testEnv {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "status_token")
	_ = os.WriteFile(tokenFile, []byte("tok"), 0o600)
	e := newEnvWith(t, func(c *config.Config) { c.Web.StatusTokenFile = tokenFile })
	e.server.Now = func() time.Time { return time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC) }
	ctx := context.Background()
	q := e.app.Store.Q
	id, _ := q.UpsertBankAccount(ctx, db.UpsertBankAccountParams{IdentificationHash: "h", Currency: "EUR"})
	p := "p1"
	_ = q.UpsertMapping(ctx, db.UpsertMappingParams{BankAccountID: id, WfProfileID: &p, WfAccountID: "a-cash",
		WfAccountType: "CASH", Currency: "EUR", StartDate: "2026-11-03", Enabled: 1, Now: "2026-11-01T00:00:00Z"})
	_ = q.SetLastSuccess(ctx, db.SetLastSuccessParams{LastSuccessAt: store.Str(lastSuccess), BankAccountID: id})
	status := "ok"
	if syncer.PausedReasons[reason] {
		status = "partial"
	}
	runID, _ := q.InsertRun(ctx, db.InsertRunParams{Trigger: "schedule", StartedAt: "2026-11-19T05:00:00Z"})
	_ = q.FinishRun(ctx, db.FinishRunParams{FinishedAt: store.Str("2026-11-19T05:00:09Z"), Status: store.Str(status),
		ReportJson: store.Str(fmt.Sprintf(`{"status":%q,"accounts":[{"bank_account_id":%d,"status":"skipped","reason":%q}]}`, status, id, reason)), ID: runID})
	return e
}

func getStatus(t *testing.T, e *testEnv) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/status", nil)
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestStatusUnhealthyWhenPaused(t *testing.T) {
	e := statusEnv(t, "vanish_guard", "2026-11-19T05:00:00Z")
	code, body := getStatus(t, e)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, `"paused":true`) {
		t.Fatalf("%d %s", code, body)
	}
}

func TestStatusUnhealthyWhenStale(t *testing.T) {
	e := statusEnv(t, "backoff", "2026-11-16T06:00:00Z") // no success for three days
	code, body := getStatus(t, e)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, `"last_success":"2026-11-16T06:00:00Z"`) {
		t.Fatalf("%d %s", code, body)
	}
}

func TestStatusHealthyWithTransientSkip(t *testing.T) {
	e := statusEnv(t, "backoff", "2026-11-18T06:00:00Z") // skipped today, synced yesterday
	if code, body := getStatus(t, e); code != http.StatusOK || !strings.Contains(body, `"healthy":true`) {
		t.Fatalf("%d %s", code, body)
	}
}

// twoAccounts: bank account 1 ("Old card") was imported into a-cash; bank
// account 2 ("New card") is the same card under a new identity.
func twoAccounts(t *testing.T, e *testEnv) (int64, int64) {
	t.Helper()
	ctx := context.Background()
	q := e.app.Store.Q
	id1, _ := q.UpsertBankAccount(ctx, db.UpsertBankAccountParams{IdentificationHash: "h1", Currency: "EUR", DisplayName: store.Str("Old card")})
	_, _ = q.InsertLedgerEntry(ctx, db.InsertLedgerEntryParams{BankAccountID: id1, RecordID: "r:E1:2026-11-10",
		SourceRecordID: "eb:x:r:E1", Status: "POSTED", State: "written", Fingerprint: "f", TxDate: "2026-11-10",
		Amount: "10", Direction: "DBIT", FirstSeenAt: "t", LastSeenAt: "t", RecordJson: "{}"})
	owner := "a-cash"
	_ = q.SetLedgerAccount(ctx, db.SetLedgerAccountParams{LedgerWfAccountID: &owner, ID: id1})
	id2, _ := q.UpsertBankAccount(ctx, db.UpsertBankAccountParams{IdentificationHash: "h2", Currency: "EUR", DisplayName: store.Str("New card")})
	return id1, id2
}

func TestMappingRefusedWhenTargetHoldsOtherImports(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	_, id2 := twoAccounts(t, e)
	path := fmt.Sprintf("/accounts/%d/mapping", id2)
	_, body := e.post(t, path, url.Values{"target": {"p1|a-cash"}, "start_date": {"2026-11-20"}})
	if c := card(t, body, id2); !strings.Contains(c, "Old card") || !strings.Contains(c, "Same account as") {
		t.Fatalf("refusal:\n%s", c)
	}
	if _, err := e.app.Store.Q.GetMapping(context.Background(), id2); err == nil {
		t.Fatal("mapping saved")
	}
	resp, _ := e.post(t, path, url.Values{"target": {"p1|a-cash"}, "start_date": {"2026-11-20"}, "allow_shared": {"on"}})
	if loc, _ := url.QueryUnescape(resp.Header.Get("Location")); !strings.Contains(loc, "Mapped to") {
		t.Fatalf("with confirmation: %q", loc)
	}
}

func TestMappingRefusedWhenTargetHasForeignEBRows(t *testing.T) {
	foreignEBRow = "eb:0123456789ab:r:E1:2026-11-13"
	t.Cleanup(func() { foreignEBRow = "" })
	e := newEnv(t)
	e.login(t)
	id, _ := e.app.Store.Q.UpsertBankAccount(context.Background(), db.UpsertBankAccountParams{IdentificationHash: "h", Currency: "EUR"})
	if _, body := e.post(t, fmt.Sprintf("/accounts/%d/mapping", id), url.Values{"target": {"p1|a-cash"}, "start_date": {"2026-11-20"}}); !strings.Contains(body, "another bank account") {
		t.Fatal("foreign imports not detected")
	}
}

func TestMergeRoute(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	id1, id2 := twoAccounts(t, e)
	_, body := e.get(t, "/accounts")
	if !strings.Contains(body, fmt.Sprintf("/accounts/%d/merge", id2)) || !strings.Contains(body, "Same account as") {
		t.Fatal("merge option missing")
	}
	resp, _ := e.post(t, fmt.Sprintf("/accounts/%d/merge", id2), url.Values{"into": {fmt.Sprint(id1)}})
	if loc, _ := url.QueryUnescape(resp.Header.Get("Location")); !strings.Contains(loc, "attached to Old card") {
		t.Fatalf("merge: %q", loc)
	}
	if _, err := e.app.Store.Q.GetBankAccount(context.Background(), id2); err == nil {
		t.Fatal("not merged")
	}
}

func TestMergeOptionsExcludeSameConnection(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	q := e.app.Store.Q
	id1, id2 := twoAccounts(t, e)
	_ = q.UpsertSession(ctx, db.UpsertSessionParams{SessionID: "s", AppID: appID, AspspName: "B", AspspCountry: "FI", Status: "AUTHORIZED", ValidUntil: "2027-01-01T00:00:00Z"})
	_ = q.UpsertBankAccountSource(ctx, db.UpsertBankAccountSourceParams{BankAccountID: id1, SessionID: "s", AccountUid: store.Str("u1")})
	_ = q.UpsertBankAccountSource(ctx, db.UpsertBankAccountSourceParams{BankAccountID: id2, SessionID: "s", AccountUid: store.Str("u2")})
	if _, body := e.get(t, "/accounts"); strings.Contains(body, fmt.Sprintf("/accounts/%d/merge", id2)) {
		t.Fatal("offered to merge two accounts of the same connection")
	}
}

func TestStatusPausedSurvivesLaterSingleAccountRun(t *testing.T) {
	e := statusEnv(t, "breaker", "2026-11-19T05:00:00Z")
	q := e.app.Store.Q
	// A later run restricted to another account.
	runID, _ := q.InsertRun(context.Background(), db.InsertRunParams{Trigger: "manual", StartedAt: "2026-11-19T07:00:00Z"})
	_ = q.FinishRun(context.Background(), db.FinishRunParams{FinishedAt: store.Str("2026-11-19T07:00:05Z"), Status: store.Str("ok"),
		ReportJson: store.Str(`{"status":"ok","accounts":[{"bank_account_id":99,"status":"ok"}]}`), ID: runID})
	if code, body := getStatus(t, e); code != http.StatusServiceUnavailable || !strings.Contains(body, `"paused":true`) {
		t.Fatalf("%d %s", code, body)
	}
}

func TestAccountsShowBankHistory(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	q := e.app.Store.Q
	id, _ := q.UpsertBankAccount(ctx, db.UpsertBankAccountParams{IdentificationHash: "h", Currency: "EUR"})
	if resp, _ := e.post(t, fmt.Sprintf("/accounts/%d/mapping", id), url.Values{"target": {"p1|a-cash"}, "start_date": {"2026-11-10"}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("map: %d", resp.StatusCode)
	}
	set := func(earliest *string) {
		if err := q.SetHistory(ctx, db.SetHistoryParams{HistoryRequestedFrom: store.Str("2025-01-01"), HistoryEarliest: earliest,
			HistoryCheckedAt: store.Str("2026-11-17T06:00:00Z"), BankAccountID: id}); err != nil {
			t.Fatal(err)
		}
	}
	set(store.Str("2026-09-01"))
	if _, body := e.get(t, "/accounts"); !strings.Contains(body, "the bank gave transactions from 2026-09-01 (asked from 2025-01-01)") {
		t.Fatalf("history line missing:\n%s", body)
	}
	set(nil)
	if _, body := e.get(t, "/accounts"); !strings.Contains(body, "the bank gave no transactions (asked from 2025-01-01)") {
		t.Fatal("empty history line missing")
	}
}

func TestDashboardShowsAppDetails(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	q := e.app.Store.Q
	_ = q.UpsertEBApp(ctx, db.UpsertEBAppParams{AppID: "app-1", Owner: "Me"})
	_ = q.SetEBAppValidation(ctx, db.SetEBAppValidationParams{ValidatedAt: store.Str("t"), Name: store.Str("Home sync"),
		Environment: store.Str("SANDBOX"), AppID: "app-1"})
	if _, body := e.get(t, "/"); !strings.Contains(body, "Home sync · SANDBOX") {
		t.Fatalf("app details missing:\n%s", body)
	}
}

// With a single application nothing ever "changes" the holder selector, so
// the bank form must carry the selected application from the start.
func TestConnectFormCarriesTheSelectedApplication(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	_, body := e.get(t, "/connect")
	if !strings.Contains(body, `<input type="hidden" name="app" value="`+appID+`">`) {
		t.Fatalf("hidden app field empty:\n%s", body)
	}
	// A start without an application (old page) still uses the only one.
	resp, _ := e.post(t, "/connect", url.Values{"country": {"FR"}, "bank": {"Mock ASPSP"}, "days": {"10"}})
	if loc, _ := url.QueryUnescape(resp.Header.Get("Location")); strings.Contains(loc, "unknown Enable Banking application") {
		t.Fatalf("empty app rejected: %q", loc)
	}
}

func TestPreviewOffersOpeningDeposit(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	rec := normalize.Record{ID: "a", Date: "2026-11-10", Direction: "DBIT", Amount: decimal.RequireFromString("20"), Currency: "EUR", Status: "BOOK"}
	page := func(pv syncer.Preview) string {
		pv.Creates = []syncer.PreviewRow{{Record: rec}}
		token := e.server.putPreview(&storedPreview{BankAccountID: 1, Name: "Checking", Currency: "EUR", Created: e.server.Now(), Preview: &pv})
		_, body := e.get(t, "/preview/"+token)
		return body
	}
	if body := page(syncer.Preview{OpeningOffered: true}); !strings.Contains(body, `<input type="checkbox" name="opening" value="1" checked>`) {
		t.Fatalf("offered opening without the box:\n%s", body)
	}
	body := page(syncer.Preview{OpeningOffered: true, OpeningBalance: "CLBD 100.00 EUR on 2026-11-17", OpeningAmount: "150", OpeningType: "DEPOSIT"})
	if !strings.Contains(body, "deposit of 150 EUR") || !strings.Contains(body, "CLBD 100.00 EUR on 2026-11-17") {
		t.Fatalf("opening amount missing:\n%s", body)
	}
	body = page(syncer.Preview{OpeningOffered: true, OpeningApprox: true, OpeningBalance: "XPCD 100.00 EUR on 2026-11-17", OpeningAmount: "150", OpeningType: "DEPOSIT"})
	if !strings.Contains(body, `<input type="checkbox" name="opening" value="1">`) || !strings.Contains(body, "expected balance") {
		t.Fatalf("expected balance: box must be unticked, with a warning:\n%s", body)
	}
	body = page(syncer.Preview{OpeningReason: "the Wealthfolio account has other activities: enter the opening balance yourself"})
	if strings.Contains(body, `name="opening"`) || !strings.Contains(body, "Opening balance not offered: the Wealthfolio account has other activities") {
		t.Fatalf("refused opening:\n%s", body)
	}
	if body := page(syncer.Preview{}); strings.Contains(body, `name="opening"`) || strings.Contains(body, "Opening balance") {
		t.Fatal("incremental preview mentions the opening balance")
	}
}

func TestImportTriggerCarriesOpening(t *testing.T) {
	p := &storedPreview{BankAccountID: 7, Prefetch: &syncer.Prefetch{BankAccountID: 7}}
	if tr := importTrigger(p, url.Values{"opening": {"1"}}, nil, nil); !tr.OpeningDeposit || tr.Prefetched != p.Prefetch || tr.Only[0] != 7 {
		t.Fatalf("ticked: %+v", tr)
	}
	if tr := importTrigger(p, url.Values{}, nil, nil); tr.OpeningDeposit {
		t.Fatal("unticked box still asks for the opening balance")
	}
}

func TestRunPageShowsOpening(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	q := e.app.Store.Q
	add := func(report string) {
		id, _ := q.InsertRun(ctx, db.InsertRunParams{Trigger: "manual", StartedAt: "2026-11-21T10:00:00Z"})
		_ = q.FinishRun(ctx, db.FinishRunParams{FinishedAt: store.Str("2026-11-21T10:00:05Z"), Status: store.Str("ok"), ReportJson: store.Str(report), ID: id})
	}
	add(`{"accounts":[{"bank_account_id":1,"status":"ok","window":["2026-08-01","2026-11-21"],"backfill":true,"created":210,
		"opening":{"amount":"1250.00","type":"DEPOSIT","date":"2026-09-01"}}]}`)
	if _, body := e.get(t, "/runs"); !strings.Contains(body, "Opening balance: DEPOSIT 1250.00 on 2026-09-01") {
		t.Fatalf("opening not shown:\n%s", body)
	}
	add(`{"accounts":[{"bank_account_id":1,"status":"ok","window":["2026-08-01","2026-11-21"],"backfill":true,"created":3,
		"opening_skipped":"the bank balance has no reference date"}]}`)
	if _, body := e.get(t, "/runs"); !strings.Contains(body, "Opening balance not created: the bank balance has no reference date") {
		t.Fatal("opening skip reason not shown")
	}
}

// A refused "use the bank's version" offers to confirm deleting the splits.
func TestSplitConfirmationIsOffered(t *testing.T) {
	en := db.LedgerEntry{State: syncer.StateConflict, WfActivityID: store.Str("a1")}
	if got := resolutionActions(syncer.IssueWriteRefused, en); len(got) != 2 || got[0] != syncer.ResolveAcceptRemoveSplits {
		t.Fatalf("actions %v", got)
	}
	if resolvedTexts[syncer.ResolveAcceptRemoveSplits] == "" {
		t.Fatal("no confirmation text")
	}
}

// /status and the dashboard say when the last run's Wealthfolio version is
// not verified, without making the sidecar unhealthy for it.
func TestUnverifiedWealthfolioShown(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "status_token")
	_ = os.WriteFile(tokenFile, []byte("tok"), 0o600)
	e := newEnvWith(t, func(c *config.Config) { c.Web.StatusTokenFile = tokenFile })
	ctx := context.Background()
	q := e.app.Store.Q
	id, _ := q.InsertRun(ctx, db.InsertRunParams{Trigger: "scheduled", StartedAt: "2026-11-29T10:00:00Z"})
	_ = q.FinishRun(ctx, db.FinishRunParams{FinishedAt: store.Str("2026-11-29T10:01:00Z"), Status: store.Str("ok"),
		ReportJson: store.Str(`{"status":"ok","wf_version":"3.99.0","wf_unverified":true,"accounts":[]}`), ID: id})
	req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/status", nil)
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var body statusBody
	_ = json.NewDecoder(resp.Body).Decode(&body)
	resp.Body.Close()
	if !body.WealthfolioUnverified || body.WealthfolioVersion != "3.99.0" {
		t.Fatalf("status %+v", body)
	}
	e.login(t)
	if _, page := e.get(t, "/"); !strings.Contains(page, "Wealthfolio 3.99.0 is not a version") {
		t.Fatal("no warning on the dashboard")
	}
}
