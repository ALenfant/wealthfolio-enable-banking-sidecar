package web

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

func TestRunsPageReadsAsSentences(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	ctx := context.Background()
	id := seedMapped(t, e, "1111")
	q := e.app.Store.Q
	run, _ := q.InsertRun(ctx, db.InsertRunParams{Trigger: "manual", StartedAt: "2026-11-21T10:00:00Z"})
	_ = q.FinishRun(ctx, db.FinishRunParams{FinishedAt: store.Str("2026-11-21T10:00:05Z"), Status: store.Str("partial"), ID: run,
		ReportJson: store.Str(`{"accounts":[{"bank_account_id":` + itoa(id) + `,"status":"ok","window":["2026-11-01","2026-11-21"],"created":3,"unchanged":2},
			{"bank_account_id":99,"status":"skipped","reason":"preview_required","window":["",""]}]}`)})
	_, body := e.get(t, "/runs")
	for _, want := range []string{
		`id="run-` + itoa(run) + `"`, `<span class="badge warn">partly done</span>`, `<span title="2026-11-21T10:00:00Z">`,
		"<strong>Bank A · …1111</strong>", "3 new (2 unchanged)",
		"<strong>account 99</strong>", "waiting for its first import preview",
		"<summary>Details</summary>", `title="Pending transactions now booked"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(body, "(preview_required)") {
		t.Error("raw reason shown")
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestSyncNowLandsOnItsRun(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	seedMapped(t, e, "1111")
	resp, _ := e.post(t, "/sync", nil)
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, "/runs?") || !strings.Contains(loc, "#run-") || !strings.Contains(loc, "open+Accounts") {
		t.Fatalf("location %q", loc)
	}
}
