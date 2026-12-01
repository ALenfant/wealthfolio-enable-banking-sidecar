package wealthfolio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeWF emulates the parts of the Wealthfolio server the client relies on:
// cookie-based login with Bearer acceptance, 401 on expired tokens, per-session
// profile grants with 423 on a stale scope, paginated search, 409 duplicates.
type fakeWF struct {
	t        *testing.T
	mu       sync.Mutex
	password string
	tokens   map[string]bool // valid session tokens
	logins   int
	grants   map[string]string // token → scope
	scopeN   int
	rows     []ActivityDetails
	keys     map[string]string // idempotency key → activity id
	version  string
	secure   bool // mark cookies Secure (as WF_COOKIE_SECURE would)
	profiles []Profile
}

func newFake(t *testing.T) (*fakeWF, *httptest.Server) {
	f := &fakeWF{
		t: t, password: "pw", tokens: map[string]bool{}, grants: map[string]string{},
		keys: map[string]string{}, version: "3.13.0",
		profiles: []Profile{{ID: "p1", Name: "Main"}, {ID: "p2", Name: "Camille", LockEnabled: true}},
	}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeWF) jsonErr(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"code":%d,"errorCode":%q,"message":"generic"}`, status, code)
}

func (f *fakeWF) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/api/v1")
	write := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	switch path {
	case "/auth/status":
		write(AuthStatus{RequiresPassword: true})
		return
	case "/auth/login":
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["password"] != f.password {
			f.jsonErr(w, 401, "")
			return
		}
		f.logins++
		tok := fmt.Sprintf("tok%d", f.logins)
		f.tokens[tok] = true
		ck := &http.Cookie{Name: "wf_session", Value: tok, Path: "/api", HttpOnly: true, Secure: f.secure}
		http.SetCookie(w, ck)
		write(map[string]any{"authenticated": true, "expiresIn": 3600})
		return
	}

	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !f.tokens[tok] {
		f.jsonErr(w, 401, "")
		return
	}

	switch path {
	case "/profiles/get_profile_state":
		write(ProfileState{Profiles: f.profiles})
		return
	case "/profiles/unlock_profile":
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["profileId"] == "p2" && body["proof"] != "camille-pw" {
			w.WriteHeader(http.StatusLocked)
			fmt.Fprint(w, "PROFILE_LOCKED: wrong proof")
			return
		}
		f.scopeN++
		scope := fmt.Sprintf("scope%d", f.scopeN)
		f.grants[tok] = scope
		write(ProfileSession{ProfileID: body["profileId"], ScopeID: scope})
		return
	}

	// Scoped routes: a scope header must match this session's grant.
	if s := r.Header.Get("x-wf-profile-scope"); s != "" && f.grants[tok] != s {
		w.WriteHeader(http.StatusLocked)
		fmt.Fprint(w, "PROFILE_LOCKED")
		return
	}

	switch {
	case path == "/app/info":
		write(AppInfo{Version: f.version})
	case path == "/accounts":
		write([]Account{{ID: "a1", Name: "Checking", AccountType: "CASH", Currency: "EUR", TrackingMode: "TRANSACTIONS"}})
	case path == "/activities" && r.Method == http.MethodPost:
		var a NewActivity
		_ = json.NewDecoder(r.Body).Decode(&a)
		if a.Amount == "0" {
			f.jsonErr(w, 400, "VALIDATION_FAILED")
			return
		}
		if _, dup := f.keys[a.IdempotencyKey]; dup {
			// Wealthfolio 3.13.0 behaviour (later releases: 409 DUPLICATE_ACTIVITY).
			f.jsonErr(w, 400, "internal_error")
			return
		}
		id := fmt.Sprintf("act%d", len(f.rows)+1)
		f.keys[a.IdempotencyKey] = id
		amt := a.Amount
		f.rows = append(f.rows, ActivityDetails{ID: id, AccountID: a.AccountID, ActivityType: a.ActivityType, Status: a.Status, Amount: &amt, Currency: a.Currency, UpdatedAt: "t1"})
		write(Activity{ID: id, AccountID: a.AccountID, Status: a.Status, UpdatedAt: "t1"})
	case path == "/activities/search":
		var req SearchRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		var match []ActivityDetails
		for _, row := range f.rows {
			if len(req.ActivityIDFilter) > 0 && row.ID != req.ActivityIDFilter[0] {
				continue
			}
			match = append(match, row)
		}
		resp := SearchResponse{}
		resp.Meta.TotalRowCount = len(match)
		start := min(req.Page*req.PageSize, len(match))
		end := min(start+req.PageSize, len(match))
		resp.Data = match[start:end]
		if resp.Data == nil {
			resp.Data = []ActivityDetails{}
		}
		write(resp)
	case path == "/activities/convert-to-transfer":
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		var out, in *ActivityDetails
		for i := range f.rows {
			switch f.rows[i].ID {
			case body["activityId"]:
				out = &f.rows[i]
			case body["counterpartActivityId"]:
				in = &f.rows[i]
			}
		}
		if out == nil || in == nil || out.ActivityType != TypeWithdrawal || in.ActivityType != TypeDeposit {
			f.jsonErr(w, 400, "INVALID_ACTIVITY_DATA")
			return
		}
		group := "g-" + out.ID
		out.ActivityType, in.ActivityType = TypeTransferOut, TypeTransferIn
		out.SourceGroupID, in.SourceGroupID = &group, &group
		out.UpdatedAt, in.UpdatedAt = "t2", "t2"
		conv := func(d *ActivityDetails) Activity {
			return Activity{ID: d.ID, AccountID: d.AccountID, ActivityType: d.ActivityType, Status: d.Status, Amount: d.Amount,
				Currency: d.Currency, SourceGroupID: d.SourceGroupID, UpdatedAt: d.UpdatedAt,
				Metadata: map[string]any{"flow": map[string]any{"is_external": false}}}
		}
		write(map[string]Activity{"transferOut": conv(out), "transferIn": conv(in)})
	case path == "/activities/import/check-duplicates":
		var body map[string][]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		dups := map[string]string{}
		for _, k := range body["idempotencyKeys"] {
			if id, ok := f.keys[k]; ok {
				dups[k] = id
			}
		}
		write(map[string]any{"duplicates": dups})
	default:
		f.jsonErr(w, 404, "NOT_FOUND")
	}
}

func newClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	c, err := New(Options{BaseURL: srv.URL, Password: "pw", ProfileProofs: map[string]string{"Camille": "camille-pw"}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestLoginLazilyAndReloginOn401(t *testing.T) {
	f, srv := newFake(t)
	f.secure = true // cookie marked Secure on a plain-HTTP hop must still be used
	c := newClient(t, srv)
	ctx := context.Background()

	if v, err := c.CheckVersion(ctx); err != nil || v != "3.13.0" {
		t.Fatalf("CheckVersion = %q, %v", v, err)
	}
	if f.logins != 1 {
		t.Fatalf("logins = %d, want 1", f.logins)
	}
	// Server forgets the token (expiry / restart) → one transparent re-login.
	f.mu.Lock()
	f.tokens = map[string]bool{}
	f.mu.Unlock()
	if _, err := c.Accounts(ctx, false); err != nil {
		t.Fatalf("Accounts after expiry: %v", err)
	}
	if f.logins != 2 {
		t.Fatalf("logins = %d, want 2", f.logins)
	}
}

func TestWrongPassword(t *testing.T) {
	_, srv := newFake(t)
	c, _ := New(Options{BaseURL: srv.URL, Password: "nope"})
	err := c.Login(context.Background())
	if !errors.Is(err, ErrUnauthorized) || !strings.Contains(err.Error(), "password_file") {
		t.Fatalf("expected unauthorized hint, got %v", err)
	}
	ok, err := c.VerifyPassword(context.Background(), "pw")
	if err != nil || !ok {
		t.Fatalf("VerifyPassword(pw) = %v, %v", ok, err)
	}
	ok, err = c.VerifyPassword(context.Background(), "bad")
	if err != nil || ok {
		t.Fatalf("VerifyPassword(bad) = %v, %v", ok, err)
	}
}

func TestVersionTooOld(t *testing.T) {
	f, srv := newFake(t)
	f.version = "3.12.4"
	if _, err := newClient(t, srv).CheckVersion(context.Background()); err == nil {
		t.Fatal("expected unsupported version error")
	}
}

func TestProfileSwitchingAndStaleScope(t *testing.T) {
	f, srv := newFake(t)
	c := newClient(t, srv)
	ctx := context.Background()

	c.UseProfile("p1")
	if _, err := c.Accounts(ctx, false); err != nil {
		t.Fatal(err)
	}
	c.UseProfile("p2") // lock-enabled: proof taken from ProfileProofs by name
	if _, err := c.Accounts(ctx, false); err != nil {
		t.Fatal(err)
	}
	if f.scopeN != 2 {
		t.Fatalf("unlocks = %d, want 2", f.scopeN)
	}
	// Grant replaced elsewhere (single grant per session) → 423 → re-unlock once.
	f.mu.Lock()
	for k := range f.grants {
		f.grants[k] = "someone-else"
	}
	f.mu.Unlock()
	if _, err := c.Accounts(ctx, false); err != nil {
		t.Fatalf("after stale scope: %v", err)
	}
	if f.scopeN != 3 {
		t.Fatalf("unlocks = %d, want 3", f.scopeN)
	}
}

func TestLockedProfileWithoutProof(t *testing.T) {
	_, srv := newFake(t)
	c, _ := New(Options{BaseURL: srv.URL, Password: "pw"})
	c.UseProfile("p2")
	_, err := c.Accounts(context.Background(), false)
	if err == nil || !strings.Contains(err.Error(), "Settings") {
		t.Fatalf("expected missing proof error, got %v", err)
	}
	// A password added while running is used on the next unlock.
	c.SetProfileProofs(map[string]string{"Camille": "camille-pw"})
	if _, err := c.Accounts(context.Background(), false); err != nil {
		t.Fatalf("after SetProfileProofs: %v", err)
	}
}

func TestSearchAllPaginates(t *testing.T) {
	f, srv := newFake(t)
	for i := range 450 {
		f.rows = append(f.rows, ActivityDetails{ID: fmt.Sprintf("r%03d", i)})
	}
	c := newClient(t, srv)
	rows, err := c.SearchAll(context.Background(), SearchRequest{AccountIDFilter: []string{"a1"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 450 || rows[449].ID != "r449" {
		t.Fatalf("got %d rows", len(rows))
	}
	got, err := c.GetActivity(context.Background(), "r123")
	if err != nil || got.ID != "r123" {
		t.Fatalf("GetActivity = %+v, %v", got, err)
	}
	if _, err := c.GetActivity(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"3.13.0", "3.13.0", 0}, {"3.13.1", "3.13.0", 1}, {"3.9.9", "3.13.0", -1},
		{"v3.14", "3.13.0", 1}, {"3.13.0-beta.1", "3.13.0", 0}, {"4", "3.13.0", 1},
	}
	for _, tc := range cases {
		if got := CompareVersions(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestSourceRecordKeyFormat(t *testing.T) {
	// Golden value computed independently:
	// printf 'source-record\x1fa1\x1feb:abc:ER1' | shasum -a 256
	// The contract test additionally checks it against Wealthfolio's own
	// computation (import with sourceRecordId, then check-duplicates).
	const want = "6714ea3f1e64b68569cfd66fc038e5bc90be7fdebcd2fa0bac626c3ef6813720"
	if got := SourceRecordKey("a1", "eb:abc:ER1"); got != want {
		t.Fatalf("SourceRecordKey = %s, want %s", got, want)
	}
}

func TestSupportsTransferConvert(t *testing.T) {
	for v, want := range map[string]bool{"3.13.0": false, "3.13.1": true, "3.14": true, "v3.12.9": false} {
		if got := SupportsTransferConvert(v); got != want {
			t.Errorf("%s: %v", v, got)
		}
	}
}
