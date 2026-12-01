package notify

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/syncer"
)

type sent struct{ url, title, msg string }

func newNotifier(t *testing.T, fail bool) (*Notifier, *[]sent) {
	t.Helper()
	st, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	var out []sent
	n := &Notifier{URLs: []string{"ntfy://ntfy.sh/topic", "generic://hook"}, Store: st, BaseURL: "https://wfeb.example",
		ConsentWarningDays: []int{14, 3}, Now: func() time.Time { return time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC) },
		Send: func(_ context.Context, url, title, msg string) error {
			if fail {
				return errors.New("down")
			}
			out = append(out, sent{url, title, msg})
			return nil
		}}
	return n, &out
}

func TestNotifyDedupesAndLinksUI(t *testing.T) {
	n, out := newNotifier(t, false)
	ctx := context.Background()
	for range 2 {
		if _, err := n.Notify(ctx, "k1", "T", "hello"); err != nil {
			t.Fatal(err)
		}
	}
	if len(*out) != 2 { // once, to both URLs
		t.Fatalf("sent %d messages", len(*out))
	}
	if !strings.HasSuffix((*out)[0].msg, "\nhttps://wfeb.example/") {
		t.Fatalf("message %q", (*out)[0].msg)
	}
}

func TestNotifyRetriesWhenNothingDelivered(t *testing.T) {
	n, _ := newNotifier(t, true)
	ctx := context.Background()
	ok, err := n.Notify(ctx, "k1", "T", "x")
	if ok || err == nil {
		t.Fatalf("expected failure, got %v %v", ok, err)
	}
	if strings.Contains(err.Error(), "topic") || strings.Contains(err.Error(), "hook") {
		t.Fatalf("URL details leaked into the error: %v", err)
	}
	n.Send = func(context.Context, string, string, string) error { return nil }
	if ok, _ := n.Notify(ctx, "k1", "T", "x"); !ok {
		t.Fatal("a failed notification must be retried")
	}
}

func TestAfterRun(t *testing.T) {
	n, out := newNotifier(t, false)
	ctx := context.Background()
	q := n.Store.Q
	id, _ := q.UpsertBankAccount(ctx, db.UpsertBankAccountParams{IdentificationHash: "h", Currency: "EUR", DisplayName: store.Str("Current …1234")})
	_, _ = q.InsertIssue(ctx, db.InsertIssueParams{Kind: "ambiguous", BankAccountID: &id, CreatedAt: "2026-11-18T11:00:00Z"})
	rep := &syncer.Report{RunID: 7, Started: "2026-11-18T10:59:00Z", Accounts: []syncer.AccountReport{
		{BankAccountID: id, Status: syncer.StatusError, Error: "enable banking GET /accounts/uid/transactions: HTTP 502 IBAN FR76…"},
	}}
	n.AfterRun(ctx, rep)
	n.AfterRun(ctx, rep) // same day / same run: nothing new
	var titles []string
	for _, s := range *out {
		titles = append(titles, s.title)
		if strings.Contains(s.msg, "FR76") || strings.Contains(s.msg, "502") {
			t.Fatalf("message leaks details: %q", s.msg)
		}
	}
	if len(*out) != 4 || titles[0] != "Bank sync failed" || titles[2] != "Bank sync needs your attention" {
		t.Fatalf("sent %v", titles)
	}
	if !strings.Contains((*out)[0].msg, "Current …1234") {
		t.Fatalf("account name missing: %q", (*out)[0].msg)
	}
}

func TestConsentWarningsClosestThresholdOnce(t *testing.T) {
	n, out := newNotifier(t, false)
	n.URLs = n.URLs[:1]
	ctx := context.Background()
	add := func(id, until string) {
		_ = n.Store.Q.UpsertSession(ctx, db.UpsertSessionParams{SessionID: id, AppID: "a", AspspName: "Bank " + id,
			AspspCountry: "FI", Status: "AUTHORIZED", ValidUntil: until})
	}
	add("soon", "2026-11-20T12:00:00Z")  // 2 days: only the 3-day warning
	add("later", "2026-11-28T12:00:00Z") // 10 days: 14-day warning
	add("far", "2027-03-01T00:00:00Z")   // nothing
	n.CheckConsents(ctx, []db.EbSession{{SessionID: "gone", AspspName: "Old Bank", Status: "REVOKED"}})
	n.CheckConsents(ctx, nil)
	got := map[string]int{}
	for _, s := range *out {
		got[s.title]++
	}
	if got["Bank connection lost"] != 1 || got["Bank connection expires soon"] != 2 || len(*out) != 3 {
		t.Fatalf("sent %+v", *out)
	}
	// Moving closer to expiry of "later" crosses the 3-day threshold: one more.
	n.Now = func() time.Time { return time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC) }
	n.CheckConsents(ctx, nil)
	if len(*out) != 4 {
		t.Fatalf("expected the 3-day warning, sent %d", len(*out))
	}
}

func TestReadURLs(t *testing.T) {
	p := filepath.Join(t.TempDir(), "urls")
	_ = os.WriteFile(p, []byte("# comment\n\nntfy://ntfy.sh/a\n  telegram://x@telegram?chats=1  \n"), 0o600)
	urls, err := ReadURLs(p)
	if err != nil || len(urls) != 2 || urls[1] != "telegram://x@telegram?chats=1" {
		t.Fatalf("%v %v", urls, err)
	}
}

func TestAfterRunBreakerAndGuards(t *testing.T) {
	n, out := newNotifier(t, false)
	ctx := context.Background()
	rep := &syncer.Report{RunID: 1, Started: "2026-11-18T06:00:00Z", Accounts: []syncer.AccountReport{
		{BankAccountID: 1, Status: syncer.StatusSkipped, Reason: "breaker"},
		{BankAccountID: 2, Status: syncer.StatusSkipped, Reason: "vanish_guard"},
		{BankAccountID: 3, Status: syncer.StatusSkipped, Reason: "mapping_invalid"},
	}}
	n.AfterRun(ctx, rep)
	n.AfterRun(ctx, rep) // same day: nothing new
	var titles []string
	for _, s := range *out {
		if s.url == "generic://hook" {
			titles = append(titles, s.title)
		}
	}
	want := []string{"Possible duplicate import held back", "Bank sync paused", "Bank sync paused"}
	if strings.Join(titles, "|") != strings.Join(want, "|") {
		t.Fatalf("titles %q", titles)
	}
}

func TestAfterRunNotifiesWholeRunFailure(t *testing.T) {
	n, out := newNotifier(t, false)
	ctx := context.Background()
	rep := &syncer.Report{RunID: 7, Status: syncer.StatusError, Error: "wealthfolio login: HTTP 401", Started: "2026-11-18T06:00:00Z"}
	n.AfterRun(ctx, rep)
	rep2 := *rep
	rep2.RunID = 8
	n.AfterRun(ctx, &rep2) // same day: once
	if len(*out) != 2 || (*out)[0].title != "Bank sync failed" || !strings.Contains((*out)[0].msg, "Wealthfolio") {
		t.Fatalf("sent %+v", *out)
	}
}
