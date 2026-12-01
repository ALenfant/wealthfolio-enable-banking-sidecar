package app

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/config"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

func newApp(t *testing.T, cfg *config.Config) *App {
	t.Helper()
	a, err := New(context.Background(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

func storedSettings(t *testing.T, a *App) map[string]string {
	t.Helper()
	rows, err := a.Store.Q.ListSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, r := range rows {
		m[r.Key] = r.Value
	}
	return m
}

func TestNewUsesStoredSettingsUnderTheEnvironment(t *testing.T) {
	cfg := testConfig(t, "WFEB_SYNC_PENDING_MATCH_WINDOW_DAYS=3")
	a := newApp(t, cfg)
	for k, v := range map[string]string{"sync.overscan_days": "5", "sync.pending.match_window_days": "9", "reconciliation.tolerance": `"0.10"`} {
		if err := a.Store.Q.SetSetting(context.Background(), db.SetSettingParams{Key: k, Value: v, UpdatedAt: "t"}); err != nil {
			t.Fatal(err)
		}
	}
	a.Close()
	a = newApp(t, cfg)
	tu := a.Engine.TuningNow()
	if tu.OverscanDays != 5 || tu.MatchWindowDays != 3 || !tu.Tolerance.Equal(decimal.RequireFromString("0.10")) {
		t.Fatalf("tuning = %+v", tu)
	}
	if a.Locks["sync.pending.match_window_days"] != "WFEB_SYNC_PENDING_MATCH_WINDOW_DAYS" {
		t.Fatalf("locks = %v", a.Locks)
	}
}

func TestApplySettings(t *testing.T) {
	a := newApp(t, testConfig(t, "WFEB_SYNC_PENDING_MATCH_WINDOW_DAYS=3"))
	var scheduled []config.Settings
	a.OnScheduleChange = func(s config.Settings) error { scheduled = append(scheduled, s); return nil }

	s := a.Settings()
	s.OverscanDays, s.Tolerance, s.LogLevel, s.NotifyURLs = 20, "0.05", "debug", []string{"generic://hook"}
	if errs, err := a.ApplySettings(context.Background(), s); err != nil || len(errs) != 0 {
		t.Fatalf("apply: %v %v", errs, err)
	}
	if got := storedSettings(t, a); got["sync.overscan_days"] != "20" || got["reconciliation.tolerance"] != `"0.05"` || len(got) != 4 {
		t.Fatalf("stored = %v", got)
	}
	if a.Engine.TuningNow().OverscanDays != 20 || !a.Notifier.Enabled() || len(scheduled) != 0 {
		t.Fatalf("not applied live: %+v, notifier %v, scheduled %d", a.Engine.TuningNow(), a.Notifier.Enabled(), len(scheduled))
	}

	// Back to the default: the row goes away.
	s = a.Settings()
	s.OverscanDays = config.DefaultSettings().OverscanDays
	s.Schedule, s.Times = "", []string{"07:00"}
	if errs, err := a.ApplySettings(context.Background(), s); err != nil || len(errs) != 0 {
		t.Fatalf("apply: %v %v", errs, err)
	}
	got := storedSettings(t, a)
	if _, ok := got["sync.overscan_days"]; ok || got["sync.schedule"] != `""` || got["sync.times"] != `["07:00"]` {
		t.Fatalf("stored = %v", got)
	}
	if len(scheduled) != 1 || scheduled[0].Times[0] != "07:00" {
		t.Fatalf("schedule change not reported: %v", scheduled)
	}

	// Invalid values and locked keys are refused, nothing changes.
	s = a.Settings()
	s.OverscanDays, s.MatchWindowDays = 120, 9
	errs, err := a.ApplySettings(context.Background(), s)
	if err != nil || errs["sync.overscan_days"] == "" || errs["sync.pending.match_window_days"] == "" {
		t.Fatalf("errors = %v, %v", errs, err)
	}
	if a.Settings().OverscanDays != 10 {
		t.Fatal("refused settings were applied")
	}
}

func TestApplicationsLifecycle(t *testing.T) {
	a := newApp(t, testConfig(t))
	ctx := context.Background()
	key := testPEM(t)

	for _, c := range []struct{ owner, id, pem, field string }{
		{"", testAppID, key, "owner"},
		{"Me", "not-a-uuid", key, "app_id"},
		{"Me", testAppID, "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n", "private_key"},
	} {
		var ie *InputError
		if err := a.AddApp(ctx, c.owner, c.id, c.pem); !errors.As(err, &ie) || ie.Field != c.field {
			t.Errorf("%+v: err = %v", c, err)
		}
	}
	if err := a.AddApp(ctx, "Me", testAppID, key); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.EB.Get(testAppID); !ok || a.EB.Owner(testAppID) != "Me" {
		t.Fatal("not in the registry")
	}
	var ie *InputError
	if err := a.AddApp(ctx, "Me", "0b7e2d3e-0000-4000-8000-000000000002", key); !errors.As(err, &ie) || ie.Field != "owner" {
		t.Errorf("duplicate owner: %v", err)
	}
	if err := a.AddApp(ctx, "Partner", testAppID, key); !errors.As(err, &ie) || ie.Field != "app_id" {
		t.Errorf("duplicate app id: %v", err)
	}

	before, _ := a.EB.Get(testAppID)
	if err := a.ReplaceKey(ctx, testAppID, testPEM(t)); err != nil {
		t.Fatal(err)
	}
	if after, _ := a.EB.Get(testAppID); after == before {
		t.Fatal("client not rebuilt")
	}

	if err := a.Store.Q.UpsertSession(ctx, db.UpsertSessionParams{SessionID: "s1", AppID: testAppID, AspspName: "Bank A", AspspCountry: "FI",
		Status: "AUTHORIZED", ValidUntil: "2099-01-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	if err := a.RemoveApp(ctx, testAppID); !errors.Is(err, ErrAppInUse) {
		t.Fatalf("remove in use: %v", err)
	}
	if err := a.Store.Q.SetSessionStatus(ctx, db.SetSessionStatusParams{Status: "CLOSED", SessionID: "s1"}); err != nil {
		t.Fatal(err)
	}
	if err := a.RemoveApp(ctx, testAppID); err != nil {
		t.Fatal(err)
	}
	if a.EB.Len() != 0 {
		t.Fatal("still in the registry")
	}
}

func TestProfilePasswordsApplyLive(t *testing.T) {
	a := newApp(t, testConfig(t))
	ctx := context.Background()
	if err := a.SetProfilePassword(ctx, "Family", "pw-1"); err != nil {
		t.Fatal(err)
	}
	if names, _ := a.Store.Q.ListProfilePasswordNames(ctx); len(names) != 1 || names[0] != "Family" {
		t.Fatalf("names = %v", names)
	}
	if !a.WF.HasProfileProof("Family") || !a.WFUI.HasProfileProof("Family") {
		t.Fatal("not applied to both clients")
	}
	var ie *InputError
	if err := a.SetProfilePassword(ctx, " ", "pw"); !errors.As(err, &ie) {
		t.Fatalf("empty name: %v", err)
	}
	if err := a.DeleteProfilePassword(ctx, "Family"); err != nil {
		t.Fatal(err)
	}
	if a.WF.HasProfileProof("Family") {
		t.Fatal("still applied")
	}
}

// Saves of different fields at the same time must all end up in effect, as
// they are in the database.
func TestConcurrentSavesKeepEveryChange(t *testing.T) {
	a := newApp(t, testConfig(t))
	ctx := context.Background()
	done := make(chan struct{})
	for i := range 8 {
		go func() {
			defer func() { done <- struct{}{} }()
			s := a.Settings()
			if i%2 == 0 {
				s.OverscanDays = 20 + i
			} else {
				s.VanishAfterDays = 20 + i
			}
			_, _ = a.ApplySettingsFields(ctx, s, []string{map[bool]string{true: "sync.overscan_days", false: "sync.pending.vanish_after_days"}[i%2 == 0]})
		}()
	}
	for range 8 {
		<-done
	}
	stored, _ := a.storedSettings(ctx)
	want, _, _ := config.Effective(stored, a.Config)
	if got := a.Settings(); got.OverscanDays != want.OverscanDays || got.VanishAfterDays != want.VanishAfterDays ||
		got.OverscanDays == 10 || got.VanishAfterDays == 10 {
		t.Fatalf("in effect %d/%d, stored %d/%d", got.OverscanDays, got.VanishAfterDays, want.OverscanDays, want.VanishAfterDays)
	}
}

func TestDuplicateOwnerFromTheDatabaseIsAnInputError(t *testing.T) {
	a := newApp(t, testConfig(t))
	ctx := context.Background()
	if err := a.Store.Q.InsertEBApp(ctx, db.InsertEBAppParams{AppID: "app-1", Owner: "Me"}); err != nil {
		t.Fatal(err)
	}
	err := ownerTaken(a.Store.Q.InsertEBApp(ctx, db.InsertEBAppParams{AppID: "app-2", Owner: "Me"}))
	var ie *InputError
	if !errors.As(err, &ie) || ie.Field != "owner" {
		t.Fatalf("err = %v", err)
	}
	if ownerTaken(nil) != nil {
		t.Fatal("nil error changed")
	}
}

func TestTransferLinkingRecordsItsStartOnce(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	a := newApp(t, cfg)
	if a.Engine.TuningNow().TransfersLink || storedSettings(t, a)["transfers.since"] != "" {
		t.Fatal("linking on, or a start recorded, by default")
	}
	s := a.Settings()
	s.TransfersLink, s.TransferKeywords, s.TransferWindowDays = true, []string{"TFR"}, 2
	if errs, err := a.ApplySettings(ctx, s); err != nil || len(errs) != 0 {
		t.Fatalf("apply: %v %v", errs, err)
	}
	since := storedSettings(t, a)["transfers.since"]
	tu := a.Engine.TuningNow()
	if since == "" || !tu.TransfersLink || tu.TransferKeywords[0] != "TFR" || tu.TransferWindowDays != 2 || `"`+tu.TransfersSince+`"` != since {
		t.Fatalf("since %q, tuning %+v", since, tu)
	}

	// Off, then on again: the first start is kept.
	s.TransfersLink = false
	if _, err := a.ApplySettings(ctx, s); err != nil {
		t.Fatal(err)
	}
	s.TransfersLink = true
	if _, err := a.ApplySettings(ctx, s); err != nil {
		t.Fatal(err)
	}
	if got := storedSettings(t, a)["transfers.since"]; got != since {
		t.Fatalf("start changed: %s → %s", since, got)
	}

	// Restart: the start is read back, and is not an unknown setting.
	a.Close()
	var logs strings.Builder
	a2, err := New(ctx, cfg, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer a2.Close()
	if `"`+a2.Engine.TuningNow().TransfersSince+`"` != since || strings.Contains(logs.String(), "ignored") {
		t.Fatalf("after restart: tuning %+v, logs %s", a2.Engine.TuningNow(), logs.String())
	}
}

func TestTransferLinkingFromTheEnvironmentRecordsItsStart(t *testing.T) {
	a := newApp(t, testConfig(t, "WFEB_TRANSFERS_LINK=true"))
	if storedSettings(t, a)["transfers.since"] == "" || a.Engine.TuningNow().TransfersSince == "" {
		t.Fatal("no start recorded when the environment turns linking on")
	}
}

// damagedStarts are stored transfers.since values that are not a time.
var damagedStarts = []string{`not json`, `""`, `"x"`, `123`, `null`}

// validStart reports whether a stored transfers.since holds a recent time.
func validStart(t *testing.T, stored string) bool {
	t.Helper()
	var s string
	if json.Unmarshal([]byte(stored), &s) != nil {
		return false
	}
	at, err := time.Parse(time.RFC3339, s)
	return err == nil && time.Since(at) < time.Hour
}

// A damaged start (only a hand edit can make one) is replaced by now, with
// a warning, instead of stopping the sidecar.
func TestDamagedTransferStartIsReplacedAtStartup(t *testing.T) {
	ctx := context.Background()
	for _, bad := range damagedStarts {
		cfg := testConfig(t)
		a := newApp(t, cfg)
		if err := a.Store.Q.SetSetting(ctx, db.SetSettingParams{Key: "transfers.since", Value: bad, UpdatedAt: "t"}); err != nil {
			t.Fatal(err)
		}
		a.Close()
		on := testConfig(t, "WFEB_TRANSFERS_LINK=true")
		on.DataDir = cfg.DataDir
		var logs strings.Builder
		a2, err := New(ctx, on, slog.New(slog.NewTextHandler(&logs, nil)))
		if err != nil {
			t.Fatalf("%s: start failed: %v", bad, err)
		}
		stored := storedSettings(t, a2)["transfers.since"]
		if !validStart(t, stored) || `"`+a2.Engine.TuningNow().TransfersSince+`"` != stored || !strings.Contains(logs.String(), "transfers.since") {
			t.Errorf("%s: stored %s, tuning %q, logs %s", bad, stored, a2.Engine.TuningNow().TransfersSince, logs.String())
		}
		a2.Close()
	}
}

func TestDamagedTransferStartIsReplacedWhenLinkingIsTurnedOn(t *testing.T) {
	ctx := context.Background()
	for _, bad := range damagedStarts {
		a := newApp(t, testConfig(t))
		if err := a.Store.Q.SetSetting(ctx, db.SetSettingParams{Key: "transfers.since", Value: bad, UpdatedAt: "t"}); err != nil {
			t.Fatal(err)
		}
		s := a.Settings()
		s.TransfersLink = true
		if errs, err := a.ApplySettings(ctx, s); err != nil || len(errs) != 0 {
			t.Fatalf("%s: apply: %v %v", bad, errs, err)
		}
		if stored := storedSettings(t, a)["transfers.since"]; !validStart(t, stored) || `"`+a.Engine.TuningNow().TransfersSince+`"` != stored {
			t.Errorf("%s: stored %s, tuning %q", bad, stored, a.Engine.TuningNow().TransfersSince)
		}
	}
}

// Another process may have recorded the start meanwhile: it is kept.
func TestTransferStartWrittenElsewhereIsKept(t *testing.T) {
	ctx := context.Background()
	a := newApp(t, testConfig(t))
	if err := a.Store.Q.SetSetting(ctx, db.SetSettingParams{Key: "transfers.since", Value: `"2026-01-01T00:00:00Z"`, UpdatedAt: "t"}); err != nil {
		t.Fatal(err)
	}
	s := a.Settings()
	s.TransfersLink = true
	if _, err := a.ApplySettings(ctx, s); err != nil {
		t.Fatal(err)
	}
	if got := storedSettings(t, a)["transfers.since"]; got != `"2026-01-01T00:00:00Z"` || a.Engine.TuningNow().TransfersSince != "2026-01-01T00:00:00Z" {
		t.Fatalf("stored %s, tuning %q", got, a.Engine.TuningNow().TransfersSince)
	}
}
