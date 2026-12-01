package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/syncer"
)

// card returns the accounts-page section of one bank account.
func card(t *testing.T, body string, id int64) string {
	t.Helper()
	start := strings.Index(body, fmt.Sprintf(`id="acct-%d"`, id))
	if start < 0 {
		t.Fatalf("no card for account %d", id)
	}
	end := strings.Index(body[start:], "</section>")
	return body[start : start+end]
}

func TestMappingErrorStaysInItsCard(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	other := seedBankAccount(t, e, "h1", "Bank A", "…1111", "")
	id := seedBankAccount(t, e, "h2", "Bank B", "…2222", "")
	resp, body := e.post(t, fmt.Sprintf("/accounts/%d/mapping", id),
		url.Values{"target": {"p1|a-cash"}, "start_date": {"2026-11-01"}, "enabled": {"on"}})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422", resp.StatusCode)
	}
	c := card(t, body, id)
	if !strings.Contains(c, "overlaps existing Wealthfolio activities") || !strings.Contains(c, `class="flash err"`) {
		t.Errorf("error not in the card:\n%s", c)
	}
	if strings.Contains(body[:strings.Index(body, `id="acct-`)], "flash err") {
		t.Error("error also shown at the top")
	}
	if !strings.Contains(c, `value="2026-11-01"`) || !regexp.MustCompile(`value="p1\|a-cash"[^>]*selected`).MatchString(c) {
		t.Errorf("typed values lost:\n%s", c)
	}
	if regexp.MustCompile(`name="import_pending"[^>]*checked`).MatchString(c) || !regexp.MustCompile(`name="enabled"[^>]*checked`).MatchString(c) {
		t.Errorf("checkboxes not as posted:\n%s", c)
	}
	if strings.Contains(card(t, body, other), "flash err") {
		t.Error("error shown on another card")
	}
}

func TestConfirmationsShownOnlyWhenNeeded(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	_, id := twoAccounts(t, e)
	_, page := e.get(t, "/accounts")
	for _, name := range []string{`name="confirm_overlap"`, `name="allow_shared"`} {
		if strings.Contains(page, name) {
			t.Errorf("%s shown before any refusal", name)
		}
	}
	path := fmt.Sprintf("/accounts/%d/mapping", id)

	_, body := e.post(t, path, url.Values{"target": {"p1|a-cash"}, "start_date": {"2026-11-01"}})
	if c := card(t, body, id); !strings.Contains(c, `type="checkbox" name="confirm_overlap"`) || strings.Contains(c, `name="allow_shared"`) {
		t.Errorf("overlap refusal:\n%s", c)
	}

	// Overlap confirmed, then refused as shared: the overlap confirmation is kept.
	_, body = e.post(t, path, url.Values{"target": {"p1|a-cash"}, "start_date": {"2026-11-01"}, "confirm_overlap": {"on"}})
	c := card(t, body, id)
	if !strings.Contains(c, `type="checkbox" name="allow_shared"`) || !strings.Contains(c, `<input type="hidden" name="confirm_overlap" value="p1|a-cash|2026-11-01">`) {
		t.Errorf("shared refusal:\n%s", c)
	}
	if !strings.Contains(c, fmt.Sprintf(`href="#merge-%d"`, id)) || !strings.Contains(c, fmt.Sprintf(`id="merge-%d"`, id)) {
		t.Errorf("shared refusal does not point to the merge form:\n%s", c)
	}
}

func TestTargetOptionsCarryTheSuggestedStart(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	id := seedBankAccount(t, e, "h1", "Bank A", "…1111", "")
	c := card(t, func() string { _, b := e.get(t, "/accounts"); return b }(), id)
	if !strings.Contains(c, `<option value="p1|a-cash" data-last="2026-11-02" data-start="2026-11-03" >Main / Checking (CASH, EUR)</option>`) {
		t.Errorf("target option:\n%s", c)
	}
	if !strings.Contains(c, `data-start-hint`) {
		t.Error("no hint element for the suggested start")
	}
	// A target chosen (here, as posted) shows its hint without JavaScript.
	_, body := e.post(t, fmt.Sprintf("/accounts/%d/mapping", id), url.Values{"target": {"p1|a-cash"}, "start_date": {"2026-11-01"}})
	if c := card(t, body, id); !strings.Contains(c, "Last manual activity: 2026-11-02. Start on 2026-11-03 to avoid duplicates.") {
		t.Errorf("hint for the chosen target:\n%s", c)
	}
}

func TestSavedMappingPointsToTheFirstImport(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	id := seedBankAccount(t, e, "h1", "Bank A", "…1111", "")
	resp, _ := e.post(t, fmt.Sprintf("/accounts/%d/mapping", id), url.Values{"target": {"p1|a-cash"}, "start_date": {"2026-11-03"}, "enabled": {"on"}})
	loc := resp.Header.Get("Location")
	if !strings.HasSuffix(loc, fmt.Sprintf("#acct-%d", id)) || !strings.Contains(loc, fmt.Sprintf("acct=%d", id)) {
		t.Fatalf("location %q", loc)
	}
	_, body := e.get(t, strings.SplitN(loc, "#", 2)[0])
	c := card(t, body, id)
	if !strings.Contains(c, "Mapped to Main / Checking. Next: preview the first import.") || !strings.Contains(c, `action="/preview"`) {
		t.Errorf("card after saving:\n%s", c)
	}
	if strings.Contains(body[:strings.Index(body, `id="acct-`)], "Mapped to") {
		t.Error("message also shown at the top")
	}
}

// The ledger rebuild run after saving a mapping reports what it recovered,
// and says so when it failed instead of staying silent.
func TestRebuildAfterMappingIsReported(t *testing.T) {
	if got := rebuildNote(&syncer.RebuildResult{Added: 2}, nil); got != " Recovered 2 previously imported activit(ies) from Wealthfolio." {
		t.Errorf("recovered: %q", got)
	}
	if got := rebuildNote(&syncer.RebuildResult{}, nil); got != "" {
		t.Errorf("nothing to recover: %q", got)
	}
	got := rebuildNote(nil, syncer.ErrAlreadyRunning)
	if !strings.Contains(got, "could not be recovered") || !strings.Contains(got, "Rebuild records from Wealthfolio") {
		t.Errorf("failure: %q", got)
	}
}

func TestRedirectMsgKeepsQueryAndFragment(t *testing.T) {
	w := httptest.NewRecorder()
	redirectMsg(w, httptest.NewRequest("POST", "/", nil), "/accounts?acct=3#acct-3", "msg", "Saved.")
	u, err := url.Parse(w.Header().Get("Location"))
	if err != nil || u.Path != "/accounts" || u.Fragment != "acct-3" || u.Query().Get("acct") != "3" || u.Query().Get("msg") != "Saved." {
		t.Fatalf("location %q", w.Header().Get("Location"))
	}
}

func TestAccountCardActionsAndConsent(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	id := seedMapped(t, e, "1111")
	c := card(t, func() string { _, b := e.get(t, "/accounts"); return b }(), id)
	for _, want := range []string{">Unlink (keep history)<", "Sync this account automatically", `<span class="badge ok">consent until 2027-05-20</span>`} {
		if !strings.Contains(c, want) {
			t.Errorf("missing %q", want)
		}
	}
	adv := c[strings.Index(c, "<summary>Advanced</summary>"):]
	for _, want := range []string{">Unlink and forget history<", ">Rebuild records from Wealthfolio<", "The activities stay in Wealthfolio"} {
		if !strings.Contains(adv, want) {
			t.Errorf("Advanced lacks %q", want)
		}
	}

	if err := e.app.Store.Q.UpsertSession(context.Background(), db.UpsertSessionParams{SessionID: "s-1111", AppID: appID, AspspName: "Bank A",
		AspspCountry: "FR", Status: "EXPIRED", ValidUntil: "2026-01-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	c = card(t, func() string { _, b := e.get(t, "/accounts"); return b }(), id)
	if !strings.Contains(c, `<span class="badge err">consent expired</span>`) || !strings.Contains(c, `href="/connect?app=`+appID+`&amp;country=FR&amp;bank=Bank%20A">Re-authorise</a>`) {
		t.Errorf("expired consent:\n%s", c)
	}
}

// A confirmed overlap holds for the target and date it was given for only.
func TestOverlapConfirmationIsTiedToItsChoice(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	_, id := twoAccounts(t, e)
	path := fmt.Sprintf("/accounts/%d/mapping", id)
	_, body := e.post(t, path, url.Values{"target": {"p1|a-cash"}, "start_date": {"2026-11-01"}, "confirm_overlap": {"on"}})
	c := card(t, body, id)
	if !strings.Contains(c, `<input type="hidden" name="confirm_overlap" value="p1|a-cash|2026-11-01">`) {
		t.Fatalf("hidden confirmation:\n%s", c)
	}
	// The kept confirmation, sent with an earlier date, does not cover it.
	_, body = e.post(t, path, url.Values{"target": {"p1|a-cash"}, "start_date": {"2026-10-01"}, "allow_shared": {"on"},
		"confirm_overlap": {"p1|a-cash|2026-11-01"}})
	if !strings.Contains(card(t, body, id), "overlaps existing Wealthfolio activities") {
		t.Error("an old confirmation accepted a new start date")
	}
	resp, _ := e.post(t, path, url.Values{"target": {"p1|a-cash"}, "start_date": {"2026-11-01"}, "allow_shared": {"on"},
		"confirm_overlap": {"p1|a-cash|2026-11-01"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("matching confirmation refused: %d", resp.StatusCode)
	}
}
