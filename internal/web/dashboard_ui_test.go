package web

import (
	"context"
	"strings"
	"testing"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

func TestDashboardSpeaksPlainly(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	q := e.app.Store.Q
	id := seedMapped(t, e, "1111")
	_ = q.SetReconciliation(ctx, db.SetReconciliationParams{BankBalance: store.Str("100"), BankBalanceDate: store.Str("2026-11-20"),
		WfBalance: store.Str("87.70"), BalanceGap: store.Str("12.3"), BankAccountID: id})
	run, _ := q.InsertRun(ctx, db.InsertRunParams{Trigger: "manual", StartedAt: "2026-11-21T10:00:00Z"})
	_ = q.FinishRun(ctx, db.FinishRunParams{FinishedAt: store.Str("2026-11-21T10:00:05Z"), Status: store.Str("ok"), ID: run, ReportJson: store.Str(`{"accounts":[]}`)})
	_, _ = q.InsertIssue(ctx, db.InsertIssueParams{Kind: "history_short", BankAccountID: &id, CreatedAt: "2026-11-21T00:00:00Z"})

	_, body := e.get(t, "/")
	for _, want := range []string{
		"Wealthfolio is 12.30 EUR lower than the bank", `href="/accounts#acct-` + itoa(id) + `"`,
		"<th>Synced up to</th>", `<span class="badge ok">consent until 2027-05-20</span>`,
		`href="/runs#run-` + itoa(run) + `"`, `<span class="badge ok">OK</span>`,
		`<a href="/issues">1 open issue</a>`, `Issues <span class="badge warn">1</span>`,
		"<h2>Notifications</h2>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	if c := enclosingClass(t, body, "1 open issue"); c != "flash warn" {
		t.Errorf("issue banner class %q", c)
	}
	if strings.Index(body, "1 open issue") > strings.Index(body, "<h1>") {
		t.Error("issue banner is not at the top")
	}
	// Every logged-in page shows the count in the navigation.
	if _, runs := e.get(t, "/runs"); !strings.Contains(runs, `Issues <span class="badge warn">1</span>`) {
		t.Error("nav count missing on /runs")
	}
}

func TestReauthoriseOfferedWhenConsentEnds(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	seedBankAccount(t, e, "h1", "Bank A", "…1111", "")
	if _, body := e.get(t, "/"); strings.Contains(body, ">Re-authorise<") {
		t.Error("Re-authorise offered for a long-valid consent")
	}
	_ = e.app.Store.Q.UpsertSession(context.Background(), db.UpsertSessionParams{SessionID: "s-h1", AppID: appID, AspspName: "Bank A",
		AspspCountry: "FR", Status: "EXPIRED", ValidUntil: "2026-01-01T00:00:00Z"})
	if _, body := e.get(t, "/"); !strings.Contains(body, ">Re-authorise<") {
		t.Error("Re-authorise not offered for an expired consent")
	}
}
