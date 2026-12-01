package config

import (
	"strings"
	"testing"
)

func TestDefaultSettingsAreValid(t *testing.T) {
	s := DefaultSettings()
	if errs := s.Validate(); len(errs) != 0 {
		t.Fatalf("defaults invalid: %v", errs)
	}
	if s.Schedule != "0 6 * * *" || s.OverscanDays != 10 || s.Tolerance != "0.00" || s.LogLevel != "info" {
		t.Fatalf("defaults = %+v", s)
	}
}

func TestSettingsValidate(t *testing.T) {
	cases := []struct {
		name  string
		edit  func(*Settings)
		field string
	}{
		{"bad cron", func(s *Settings) { s.Schedule = "every day" }, "sync.schedule"},
		{"no schedule", func(s *Settings) { s.Schedule = "" }, "sync.schedule"},
		{"short time", func(s *Settings) { s.Schedule, s.Times = "", []string{"6:00"} }, "sync.times"},
		{"bad hour", func(s *Settings) { s.Schedule, s.Times = "", []string{"25:00"} }, "sync.times"},
		{"duplicate time", func(s *Settings) { s.Schedule, s.Times = "", []string{"06:00", "06:00"} }, "sync.times"},
		{"five times", func(s *Settings) { s.Schedule, s.Times = "", []string{"01:00", "02:00", "03:00", "04:00", "05:00"} }, "sync.times"},
		{"both", func(s *Settings) { s.Times = []string{"06:00"} }, "sync.times"},
		{"overscan", func(s *Settings) { s.OverscanDays = 90 }, "sync.overscan_days"},
		{"match window", func(s *Settings) { s.MatchWindowDays = 31 }, "sync.pending.match_window_days"},
		{"vanish", func(s *Settings) { s.VanishAfterDays = 0 }, "sync.pending.vanish_after_days"},
		{"consent", func(s *Settings) { s.ConsentMaxDays = 731 }, "enable_banking.consent_max_days"},
		{"tolerance", func(s *Settings) { s.Tolerance = "-1" }, "reconciliation.tolerance"},
		{"warning days", func(s *Settings) { s.ConsentWarningDays = []int{14, 0} }, "notifications.consent_warning_days"},
		{"log level", func(s *Settings) { s.LogLevel = "loud" }, "log.level"},
		{"url", func(s *Settings) { s.NotifyURLs = []string{"discord://a@b", "nope"} }, "notifications.urls"},
		{"transfer window", func(s *Settings) { s.TransferWindowDays = 8 }, "transfers.window_days"},
		{"negative transfer window", func(s *Settings) { s.TransferWindowDays = -1 }, "transfers.window_days"},
		{"no transfer words", func(s *Settings) { s.TransferKeywords = nil }, "transfers.keywords"},
		{"transfer word with a space", func(s *Settings) { s.TransferKeywords = []string{"VIR INST"} }, "transfers.keywords"},
		{"transfer word with a digit", func(s *Settings) { s.TransferKeywords = []string{"VIR2"} }, "transfers.keywords"},
		{"too many transfer words", func(s *Settings) { s.TransferKeywords = strings.Fields(strings.Repeat("A ", 21)) }, "transfers.keywords"},
	}
	for _, c := range cases {
		s := DefaultSettings()
		c.edit(&s)
		errs := s.Validate()
		if _, ok := errs[c.field]; !ok || len(errs) != 1 {
			t.Errorf("%s: errors = %v, want one on %s", c.name, errs, c.field)
		}
	}
	ok := DefaultSettings()
	ok.Schedule, ok.Times = "", []string{"06:00", "18:30"}
	if errs := ok.Validate(); len(errs) != 0 {
		t.Errorf("times of day rejected: %v", errs)
	}
}

// A bad URL is reported by line, never echoed: it may hold a token.
func TestURLErrorDoesNotEchoTheURL(t *testing.T) {
	s := DefaultSettings()
	s.NotifyURLs = []string{"discord://a@b", "secret-token-123"}
	msg := s.Validate()["notifications.urls"]
	if !strings.Contains(msg, "line 2") || strings.Contains(msg, "secret-token-123") {
		t.Fatalf("message %q", msg)
	}
}

func TestConfigValidateIncludesSettings(t *testing.T) {
	cfg := Default()
	cfg.PublicBaseURL, cfg.Wealthfolio.BaseURL = "https://wfeb.example", "http://wf:8088"
	cfg.Sync.OverscanDays = 120
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "sync.overscan_days must be between 0 and 89, got 120") {
		t.Fatalf("err = %v", err)
	}
}

func TestTimesFromEnvironmentReplaceTheDefaultSchedule(t *testing.T) {
	cfg, err := Load(env("WFEB_SYNC_TIMES=06:00,18:00"))
	if err != nil {
		t.Fatal(err)
	}
	s := cfg.Settings()
	if s.Schedule != "" || len(s.Times) != 2 {
		t.Fatalf("settings = %+v", s)
	}
	if _, err := Load(env("WFEB_SYNC_TIMES=06:00", "WFEB_SYNC_SCHEDULE=0 6 * * *")); err == nil {
		t.Fatal("times and schedule both accepted")
	}
}

func TestTransferDefaults(t *testing.T) {
	s := DefaultSettings()
	if s.TransfersLink || s.TransferWindowDays != 3 || strings.Join(s.TransferKeywords, ",") != "VIR,VIREMENT,TRANSFER,TRANSFERT" {
		t.Fatalf("transfer defaults = %v %d %v", s.TransfersLink, s.TransferWindowDays, s.TransferKeywords)
	}
	ok := DefaultSettings()
	ok.TransferKeywords = []string{"Überweisung", "traspaso"}
	if errs := ok.Validate(); len(errs) != 0 {
		t.Errorf("words in other languages rejected: %v", errs)
	}
}
