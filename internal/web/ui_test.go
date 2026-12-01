package web

import (
	"context"
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/normalize"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/syncer"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
)

func stylesheet(t *testing.T) string {
	t.Helper()
	b, err := fs.ReadFile(staticFS, "static/style.css")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// templateClasses returns every class name used in the templates, ignoring
// the parts written as template actions.
func templateClasses(t *testing.T) map[string]string {
	t.Helper()
	attr := regexp.MustCompile(`class="([^"]*)"`)
	action := regexp.MustCompile(`\{\{[^}]*\}\}`)
	out := map[string]string{}
	names, err := fs.Glob(templateFS, "templates/*.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		b, _ := fs.ReadFile(templateFS, name)
		for _, m := range attr.FindAllStringSubmatch(string(b), -1) {
			for _, c := range strings.Fields(action.ReplaceAllString(m[1], " ")) {
				out[c] = name
			}
		}
	}
	return out
}

func TestTemplateClassesAreStyled(t *testing.T) {
	css := stylesheet(t)
	for c, file := range templateClasses(t) {
		if !regexp.MustCompile(`\.` + regexp.QuoteMeta(c) + `\b`).MatchString(css) {
			t.Errorf("class %q (used in %s) has no style", c, file)
		}
	}
}

func TestStylesheetHasStates(t *testing.T) {
	css := stylesheet(t)
	for _, sel := range []string{".flash.warn", "button.danger", ":focus-visible", "[aria-busy", "tabular-nums", "--warn-bg"} {
		if !strings.Contains(css, sel) {
			t.Errorf("style.css lacks %s", sel)
		}
	}
}

// seedMapped adds a bank account mapped to a-cash, first import not done.
func seedMapped(t *testing.T, e *testEnv, hash string) int64 {
	t.Helper()
	id := seedBankAccount(t, e, hash, "Bank A", "…"+hash, "")
	p := "p1"
	if err := e.app.Store.Q.UpsertMapping(context.Background(), db.UpsertMappingParams{BankAccountID: id, WfProfileID: &p,
		WfAccountID: "a-cash", WfAccountType: "CASH", Currency: "EUR", StartDate: "2026-11-03", Enabled: 1, Now: "t"}); err != nil {
		t.Fatal(err)
	}
	return id
}

// formAround returns the <form …> opening tag that encloses the first
// occurrence of marker.
func formAround(t *testing.T, body, marker string) string {
	t.Helper()
	i := strings.Index(body, marker)
	if i < 0 {
		t.Fatalf("no %q in page", marker)
	}
	j := strings.LastIndex(body[:i], "<form")
	if j < 0 {
		t.Fatalf("%q is not in a form", marker)
	}
	return body[j : j+strings.Index(body[j:], ">")+1]
}

func TestUIScriptLoadedAndServed(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	if _, body := e.get(t, "/"); !strings.Contains(body, `<script src="/static/ui.js" defer></script>`) {
		t.Error("layout does not load ui.js")
	}
	if resp, body := e.get(t, "/static/ui.js"); resp.StatusCode != 200 || !strings.Contains(body, "data-confirm") {
		t.Errorf("ui.js: %d", resp.StatusCode)
	}
}

func TestSlowActionsShowProgress(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	seedMapped(t, e, "1111")
	_, body := e.get(t, "/")
	for _, marker := range []string{">Sync now<", ">Preview first import<"} {
		if f := formAround(t, body, marker); !strings.Contains(f, "data-busy=") {
			t.Errorf("%s form has no data-busy: %s", marker, f)
		}
	}
}

func TestDestructiveActionsAskFirst(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	seedMapped(t, e, "1111")
	_, dash := e.get(t, "/")
	_, accts := e.get(t, "/accounts")
	for _, c := range []struct{ body, marker string }{{dash, ">Disconnect<"}, {accts, ">Unlink and forget history<"}} {
		i := strings.Index(c.body, c.marker)
		start := strings.LastIndex(c.body[:i], "<button")
		tag := c.body[start : i+strings.Index(c.body[i:], ">")]
		if f := formAround(t, c.body, c.marker); !strings.Contains(f, "data-confirm=") && !strings.Contains(tag, "data-confirm=") {
			t.Errorf("%s asks no confirmation: %s / %s", c.marker, f, tag)
		}
		if !strings.Contains(tag, "danger") {
			t.Errorf("%s button is not styled as danger: %s", c.marker, tag)
		}
	}
}

// enclosingClass returns the class attribute of the nearest element opened
// before text.
func enclosingClass(t *testing.T, body, text string) string {
	t.Helper()
	i := strings.Index(body, text)
	if i < 0 {
		t.Fatalf("no %q in page", text)
	}
	m := regexp.MustCompile(`<(p|div)[^>]*class="([^"]*)"[^>]*>`).FindAllStringSubmatch(body[:i], -1)
	if len(m) == 0 {
		return ""
	}
	return m[len(m)-1][2]
}

func TestWarningsUseWarningColours(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	id := seedMapped(t, e, "1111")
	if err := e.app.Store.Q.SetReconciliation(context.Background(), db.SetReconciliationParams{BankBalance: store.Str("100"),
		BankBalanceDate: store.Str("2026-11-20"), WfBalance: store.Str("87.70"), BalanceGap: store.Str("12.30"), BankAccountID: id}); err != nil {
		t.Fatal(err)
	}
	_, accts := e.get(t, "/accounts")
	if c := enclosingClass(t, accts, "Balance check"); c != "flash warn" {
		t.Errorf("balance gap box: class %q", c)
	}

	amt := "20"
	rec := normalize.Record{ID: "a", Date: "2026-11-10", Direction: "DBIT", Amount: decimal.RequireFromString("20"), Currency: "EUR", Status: "BOOK"}
	token := e.server.putPreview(&storedPreview{BankAccountID: id, Name: "Checking", Currency: "EUR", Created: e.server.Now(), Preview: &syncer.Preview{
		Creates:        []syncer.PreviewRow{{Record: rec, Overlaps: []wf.ActivityDetails{{ID: "m1", Date: "2026-11-10", Amount: &amt, ActivityType: "WITHDRAWAL"}}}},
		OpeningOffered: true, OpeningApprox: true, OpeningBalance: "XPCD 100.00 EUR on 2026-11-17", OpeningAmount: "150", OpeningType: "DEPOSIT"}})
	_, pv := e.get(t, "/preview/"+token)
	for _, text := range []string{"may already be in Wealthfolio", "only an expected balance"} {
		if c := enclosingClass(t, pv, text); !strings.HasPrefix(c, "flash warn") {
			t.Errorf("%q: class %q", text, c)
		}
	}
}

func TestControlsHaveDescriptiveLabels(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	seedBankAccount(t, e, "h1", "Bank A", "…1111", "")
	importedAccount(t, e)
	_, accts := e.get(t, "/accounts")
	if !regexp.MustCompile(`<label>[^<]*<select name="into"`).MatchString(accts) {
		t.Error("merge select has no label")
	}

	rec := normalize.Record{ID: "a", Date: "2026-11-10", Direction: "DBIT", Amount: decimal.RequireFromString("12.30"), Currency: "EUR", Status: "BOOK", Counterparty: "Shop A"}
	token := e.server.putPreview(&storedPreview{BankAccountID: 1, Name: "Checking", Currency: "EUR", Created: e.server.Now(),
		Preview: &syncer.Preview{Creates: []syncer.PreviewRow{{Record: rec}}}})
	if _, pv := e.get(t, "/preview/"+token); !strings.Contains(pv, `aria-label="Exclude 2026-11-10 −12.30 EUR Shop A"`) {
		t.Errorf("preview checkbox label:\n%s", pv)
	}
}

// Every colour token of the light theme must be redefined for dark mode.
func TestDarkModeRedefinesEveryColour(t *testing.T) {
	css := stylesheet(t)
	block := func(start string) string {
		i := strings.Index(css, start)
		if i < 0 {
			t.Fatalf("no %q block", start)
		}
		return css[i : i+strings.Index(css[i:], "}")]
	}
	light, dark := block(":root {"), block("@media (prefers-color-scheme: dark)")
	token := regexp.MustCompile(`(--[a-z0-9-]+):\s*(#|hsl)`)
	for _, m := range token.FindAllStringSubmatch(light, -1) {
		if !strings.Contains(dark, m[1]+":") {
			t.Errorf("%s has no dark value", m[1])
		}
	}
}
