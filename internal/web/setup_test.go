package web

import (
	"context"
	"strings"
	"testing"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

func TestSetupChecklist(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	q := e.app.Store.Q
	_, body := e.get(t, "/")
	for _, want := range []string{"<h2>Getting started</h2>", "Add your Enable Banking application", "Connect a bank",
		"Map each bank account", "Import each account", `<a href="/connect">`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	if n := strings.Count(body, `class="step done"`); n != 0 {
		t.Errorf("%d steps done on an empty setup", n)
	}

	_ = q.UpsertEBApp(ctx, db.UpsertEBAppParams{AppID: appID, Owner: "Me"})
	_ = q.SetEBAppValidation(ctx, db.SetEBAppValidationParams{ValidatedAt: store.Str("t"), AppID: appID})
	id := seedMapped(t, e, "1111")
	_, body = e.get(t, "/")
	if n := strings.Count(body, `class="step done"`); n != 3 {
		t.Errorf("%d steps done, want 3 (all but the first import)", n)
	}

	_ = q.SetBackfillDone(ctx, db.SetBackfillDoneParams{BackfillDoneAt: store.Str("t"), UpdatedAt: "t", BankAccountID: id})
	if _, body = e.get(t, "/"); strings.Contains(body, "Getting started") {
		t.Error("checklist shown once everything is set up")
	}
}
