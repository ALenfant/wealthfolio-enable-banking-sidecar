package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// validEnv is a minimal deployment configuration.
var validEnv = []string{
	"WFEB_PUBLIC_BASE_URL=https://wfeb.home.example",
	"WFEB_TIMEZONE=Europe/Paris",
	"WFEB_WEALTHFOLIO_BASE_URL=http://wealthfolio:8088",
	"WFEB_WEALTHFOLIO_PASSWORD_FILE=/run/secrets/wf_password",
	"WFEB_WEB_TRUSTED_PROXIES=172.16.0.0/12, 10.0.0.1",
	"WFEB_WEB_SESSION_TTL=30m",
}

func env(extra ...string) []string { return append(append([]string{}, validEnv...), extra...) }

func TestLoadFromEnvironment(t *testing.T) {
	cfg, err := Load(env())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Web.SessionTTL != 30*time.Minute || len(cfg.Web.TrustedProxies) != 2 || cfg.Timezone != "Europe/Paris" {
		t.Errorf("cfg = %+v", cfg)
	}
	if cfg.Sync.OverscanDays != 10 || cfg.Sync.Pending.VanishAfterDays != 10 || cfg.Listen != ":8080" {
		t.Errorf("defaults not applied: %+v", cfg.Sync)
	}
}

func TestEnvOverrides(t *testing.T) {
	cfg, err := Load(env(
		"WFEB_SYNC_PENDING_MATCH_WINDOW_DAYS=3",
		"WFEB_WEB_ALLOW_UNAUTHENTICATED=true",
		"WFEB_NOTIFICATIONS_CONSENT_WARNING_DAYS=30, 7,1",
		"WFEB_ENABLE_BANKING_PSU_HEADER_EXCLUDED_ASPSPS=Bank A",
		"PATH=/usr/bin", // ignored: no prefix
	))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Sync.Pending.MatchWindowDays != 3 || !cfg.Web.AllowUnauthenticated {
		t.Errorf("cfg = %+v", cfg)
	}
	if got := cfg.Notifications.ConsentWarningDays; len(got) != 3 || got[0] != 30 || got[2] != 1 {
		t.Errorf("consent_warning_days = %v", got)
	}
	if got := cfg.EnableBanking.PSUHeaderExcludedASPSPs; len(got) != 1 || got[0] != "Bank A" {
		t.Errorf("psu_header_excluded_aspsps = %v", got)
	}
}

func TestLockedRecordsEnvVariables(t *testing.T) {
	cfg, err := Load(env("WFEB_SYNC_SCHEDULE=0 7 * * *", "WFEB_SYNC_PENDING_MATCH_WINDOW_DAYS=3"))
	if err != nil {
		t.Fatal(err)
	}
	for path, name := range map[string]string{"sync.schedule": "WFEB_SYNC_SCHEDULE",
		"sync.pending.match_window_days": "WFEB_SYNC_PENDING_MATCH_WINDOW_DAYS", "public_base_url": "WFEB_PUBLIC_BASE_URL"} {
		if got := cfg.Locked[path]; got != name {
			t.Errorf("Locked[%s] = %q, want %q", path, got, name)
		}
	}
	if _, ok := cfg.Locked["sync.overscan_days"]; ok {
		t.Error("a default is reported as locked")
	}
}

func TestConfigFilesAreRefused(t *testing.T) {
	_, err := Load(env("WFEB_CONFIG=/config/config.yaml"))
	if err == nil || !strings.Contains(err.Error(), "configuration files are no longer read") {
		t.Fatalf("err = %v", err)
	}
}

func TestEnvRejectsUnknownAndUnsupported(t *testing.T) {
	for kv, want := range map[string]string{
		"WFEB_WEALTHFOLIO_BASEURL=x":                  "unknown environment variable",
		"WFEB_SYNC_OVERSCAN_DAYS=many":                "not an integer",
		"WFEB_ENABLE_BANKING_APPS=x":                  "set in the web UI",
		"WFEB_WEALTHFOLIO_PROFILE_PASSWORDS_FAMILY=x": "set in the web UI",
		"WFEB_SYNC_UNATTENDED_CALLS_PER_DAY=4":        "unknown environment variable",
	} {
		if _, err := Load(env(kv)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", kv, err, want)
		}
	}
}

func TestValidateReportsAllProblems(t *testing.T) {
	cfg := Default()
	cfg.PublicBaseURL = "http://insecure.example"
	cfg.Timezone = "Mars/Olympus"
	cfg.Reconciliation.Tolerance = "-1"
	cfg.Web.TrustedProxies = []string{"nope"}
	cfg.Sync.Schedule = "every day"
	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{
		"public_base_url must be an absolute https://",
		"timezone",
		"wealthfolio.base_url is required",
		"reconciliation.tolerance",
		"trusted_proxies",
		"sync.schedule",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
}

func TestReadSecretFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "s")
	if err := os.WriteFile(p, []byte("hunter2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadSecretFile(p); err != nil || got != "hunter2" {
		t.Fatalf("got %q, %v", got, err)
	}
	empty := filepath.Join(dir, "e")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadSecretFile(empty); err == nil {
		t.Fatal("expected error for empty secret")
	}
}

func TestDefaultScheduleIsDaily(t *testing.T) {
	if got := Default().Sync.Schedule; got != "0 6 * * *" {
		t.Fatalf("default schedule %q: one run a day keeps 2 of the 4 daily bank requests spare", got)
	}
}

func TestTransferSettingsFromEnvironment(t *testing.T) {
	cfg, err := Load(append(slices.Clone(validEnv), "WFEB_TRANSFERS_LINK=true", "WFEB_TRANSFERS_KEYWORDS=VIR,TFR", "WFEB_TRANSFERS_WINDOW_DAYS=1"))
	if err != nil {
		t.Fatal(err)
	}
	s := cfg.Settings()
	if !s.TransfersLink || strings.Join(s.TransferKeywords, ",") != "VIR,TFR" || s.TransferWindowDays != 1 {
		t.Fatalf("settings = %+v", s)
	}
	if cfg.Locked["transfers.link"] != "WFEB_TRANSFERS_LINK" || cfg.Locked["transfers.keywords"] != "WFEB_TRANSFERS_KEYWORDS" {
		t.Fatalf("locked = %v", cfg.Locked)
	}
}
