package web

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

// seedBankAccount adds an account listed by one connection to the given bank.
func seedBankAccount(t *testing.T, e *testEnv, hash, bank, mask, product string) int64 {
	t.Helper()
	ctx := context.Background()
	q := e.app.Store.Q
	id, err := q.UpsertBankAccount(ctx, db.UpsertBankAccountParams{IdentificationHash: hash, Currency: "EUR",
		DisplayName: store.Str("HOLDER " + mask), IbanMasked: store.Str(mask), Product: store.Str(product)})
	if err != nil {
		t.Fatal(err)
	}
	sess := "s-" + hash
	if err := q.UpsertSession(ctx, db.UpsertSessionParams{SessionID: sess, AppID: appID, AspspName: bank, AspspCountry: "FR",
		Status: "AUTHORIZED", ValidUntil: "2027-05-20T12:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	if err := q.UpsertBankAccountSource(ctx, db.UpsertBankAccountSourceParams{BankAccountID: id, SessionID: sess, AccountUid: store.Str("u-" + hash)}); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestAccountsShowBankAndConnection(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	_ = e.app.Store.Q.UpsertEBApp(context.Background(), db.UpsertEBAppParams{AppID: appID, Owner: "Me"})
	_ = e.app.Store.Q.SetEBAppValidation(context.Background(), db.SetEBAppValidationParams{ValidatedAt: store.Str("t"),
		Name: store.Str("Home sync"), AppID: appID})
	seedBankAccount(t, e, "h1", "Zeta Bank", "…1111", "Current account")
	seedBankAccount(t, e, "h2", "Alpha Bank", "…2222", "Savings account")

	for _, path := range []string{"/accounts", "/"} {
		_, body := e.get(t, path)
		for _, want := range []string{"Zeta Bank · …1111", "Alpha Bank · …2222", "Current account", "Savings account"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %q", path, want)
			}
		}
		a, z := strings.Index(body, "Alpha Bank · …2222"), strings.Index(body, "Zeta Bank · …1111")
		if a < 0 || z < 0 || a > z {
			t.Errorf("%s: accounts not sorted by bank", path)
		}
	}
	_, body := e.get(t, "/accounts")
	if !strings.Contains(body, `Connected by Me (app “Home sync”) · <span class="badge ok">consent until 2027-05-20</span>`) {
		t.Errorf("connection line missing:\n%s", body)
	}
}

func TestAccountsNameTheMappedWealthfolioAccount(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	q := e.app.Store.Q
	mapped := seedBankAccount(t, e, "h1", "Bank", "…1111", "")
	gone := seedBankAccount(t, e, "h2", "Bank", "…2222", "")
	p := "p1"
	for id, target := range map[int64]string{mapped: "a-cash", gone: "a-gone"} {
		if err := q.UpsertMapping(ctx, db.UpsertMappingParams{BankAccountID: id, WfProfileID: &p, WfAccountID: target,
			WfAccountType: "CASH", Currency: "EUR", StartDate: "2026-11-03", Enabled: 1, Now: "t"}); err != nil {
			t.Fatal(err)
		}
	}
	_, body := e.get(t, "/accounts")
	for _, want := range []string{"Mapped to: Main / Checking", "Mapped to: a-gone (not found in Wealthfolio)"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
}

// Wealthfolio stores a day entered in its UI or CSV import as local midnight
// in UTC: in Paris, the 3rd is 2T23:00:00Z.
func TestSuggestedStartUsesLocalDay(t *testing.T) {
	manualRowDate = "2026-11-02T23:00:00Z"
	t.Cleanup(func() { manualRowDate = "2026-11-02T00:00:00+00:00" })
	e := newEnv(t)
	loc, _ := time.LoadLocation("Europe/Paris")
	e.app.Location = loc
	e.login(t)
	seedBankAccount(t, e, "h1", "Bank", "…1111", "")
	if _, body := e.get(t, "/accounts"); !strings.Contains(body, `data-last="2026-11-03" data-start="2026-11-04"`) {
		t.Fatalf("suggested start:\n%s", body)
	}
}
