package config

import (
	"encoding/json"
	"slices"
	"testing"
)

func rows(kv ...string) map[string]json.RawMessage {
	m := map[string]json.RawMessage{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = json.RawMessage(kv[i+1])
	}
	return m
}

func TestEffectiveOrder(t *testing.T) {
	cfg, err := Load(env("WFEB_SYNC_PENDING_MATCH_WINDOW_DAYS=3"))
	if err != nil {
		t.Fatal(err)
	}
	s, locks, ignored := Effective(rows(
		"sync.overscan_days", "5",
		"sync.pending.match_window_days", "9",
		"log.level", `"debug"`,
		"notifications.urls", `["discord://a@b"]`,
		"no.such.key", "1",
		"reconciliation.tolerance", "12", // wrong type: a string is expected
	), cfg)
	if s.OverscanDays != 5 || s.LogLevel != "debug" || len(s.NotifyURLs) != 1 {
		t.Errorf("database values not applied: %+v", s)
	}
	if s.MatchWindowDays != 3 || locks["sync.pending.match_window_days"] != "WFEB_SYNC_PENDING_MATCH_WINDOW_DAYS" {
		t.Errorf("environment does not win: %d, %v", s.MatchWindowDays, locks)
	}
	if s.VanishAfterDays != 10 || s.Tolerance != "0.00" {
		t.Errorf("defaults lost: %+v", s)
	}
	slices.Sort(ignored)
	if !slices.Equal(ignored, []string{"no.such.key", "reconciliation.tolerance"}) {
		t.Errorf("ignored = %v", ignored)
	}
}

func TestEffectiveTimesReplaceTheDefaultSchedule(t *testing.T) {
	cfg, _ := Load(env())
	s, _, _ := Effective(rows("sync.times", `["06:00","18:00"]`), cfg)
	if s.Schedule != "" || len(s.Times) != 2 {
		t.Fatalf("settings = %+v", s)
	}
	if errs := s.Validate(); len(errs) != 0 {
		t.Fatalf("invalid: %v", errs)
	}
}

func TestNotificationURLsFileLocksTheURLs(t *testing.T) {
	cfg, _ := Load(env("WFEB_NOTIFICATIONS_URLS_FILE=/run/secrets/urls"))
	s, locks, _ := Effective(rows("notifications.urls", `["discord://a@b"]`), cfg)
	if locks["notifications.urls"] != "WFEB_NOTIFICATIONS_URLS_FILE" || len(s.NotifyURLs) != 0 {
		t.Fatalf("locks = %v, urls = %v", locks, s.NotifyURLs)
	}
}

func TestEncodeRoundTripAndDiff(t *testing.T) {
	cfg, _ := Load(env())
	a := DefaultSettings()
	b := a
	b.OverscanDays, b.Times, b.Schedule, b.PSUExcluded = 20, []string{"07:00"}, "", []string{"Bank A"}
	b.TransfersLink, b.TransferKeywords, b.TransferWindowDays = true, []string{"TFR"}, 2
	enc := map[string]json.RawMessage{}
	for _, p := range SettingPaths() {
		raw, err := b.Encode(p)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		enc[p] = raw
	}
	back, _, ignored := Effective(enc, cfg)
	if len(ignored) != 0 || back.OverscanDays != 20 || back.Times[0] != "07:00" || back.PSUExcluded[0] != "Bank A" ||
		!back.TransfersLink || back.TransferKeywords[0] != "TFR" || back.TransferWindowDays != 2 {
		t.Fatalf("round trip = %+v, ignored %v", back, ignored)
	}
	got := b.Diff(a)
	slices.Sort(got)
	if !slices.Equal(got, []string{"enable_banking.psu_header_excluded_aspsps", "sync.overscan_days", "sync.schedule", "sync.times",
		"transfers.keywords", "transfers.link", "transfers.window_days"}) {
		t.Fatalf("diff = %v", got)
	}
}

func TestSetByPath(t *testing.T) {
	s := DefaultSettings()
	if err := s.Set("sync.overscan_days", json.RawMessage("12")); err != nil || s.OverscanDays != 12 {
		t.Fatalf("set: %v, %d", err, s.OverscanDays)
	}
	if err := s.Set("sync.overscan_days", json.RawMessage(`"x"`)); err == nil || s.OverscanDays != 12 {
		t.Fatalf("wrong type accepted: %v, %d", err, s.OverscanDays)
	}
	if err := s.Set("no.such", json.RawMessage("1")); err == nil {
		t.Fatal("unknown key accepted")
	}
}

// The schedule and the times of day are one choice: fixing either in the
// environment discards the other one stored in the database.
func TestEnvironmentScheduleDiscardsStoredTimes(t *testing.T) {
	cfg, _ := Load(env("WFEB_SYNC_SCHEDULE=0 7 * * *"))
	s, locks, _ := Effective(rows("sync.times", `["06:00"]`, "sync.schedule", `""`), cfg)
	if s.Schedule != "0 7 * * *" || len(s.Times) != 0 || locks["sync.times"] != "WFEB_SYNC_SCHEDULE" {
		t.Fatalf("settings = %+v, locks = %v", s, locks)
	}
	cfg, _ = Load(env("WFEB_SYNC_TIMES=05:00"))
	s, locks, _ = Effective(rows("sync.schedule", `"0 7 * * *"`), cfg)
	if s.Schedule != "" || len(s.Times) != 1 || locks["sync.schedule"] != "WFEB_SYNC_TIMES" {
		t.Fatalf("settings = %+v, locks = %v", s, locks)
	}
	if errs := s.Validate(); len(errs) != 0 {
		t.Fatalf("invalid: %v", errs)
	}
}
