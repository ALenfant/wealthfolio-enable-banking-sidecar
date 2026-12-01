// Package config loads and validates the sidecar configuration (DESIGN.md §4).
//
// Deployment settings come from WFEB_* environment variables named after the
// key path (e.g. wealthfolio.base_url → WFEB_WEALTHFOLIO_BASE_URL). The other
// settings are edited in the web UI and stored in the database; a WFEB_*
// variable for one of them fixes its value. Secrets are never inlined: *_file
// keys point to files (usually Docker secrets).
package config

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// EnvPrefix is the prefix of environment variables overriding config keys.
const EnvPrefix = "WFEB_"

// Config is the root configuration.
type Config struct {
	PublicBaseURL  string               `env:"public_base_url"`
	Listen         string               `env:"listen"`
	Timezone       string               `env:"timezone"`
	DataDir        string               `env:"data_dir"`
	Wealthfolio    WealthfolioConfig    `env:"wealthfolio"`
	EnableBanking  EnableBankingConfig  `env:"enable_banking"`
	Sync           SyncConfig           `env:"sync"`
	Reconciliation ReconciliationConfig `env:"reconciliation"`
	Notifications  NotificationsConfig  `env:"notifications"`
	Transfers      TransfersConfig      `env:"transfers"`
	Web            WebConfig            `env:"web"`
	Log            LogConfig            `env:"log"`

	// Locked maps the key path of each setting given by an environment
	// variable to that variable's name.
	Locked map[string]string `env:"-"`
}

// WealthfolioConfig describes how to reach the Wealthfolio server.
type WealthfolioConfig struct {
	BaseURL      string `env:"base_url"`
	PasswordFile string `env:"password_file"`
	// Origin is sent as the Origin header when Wealthfolio restricts CORS origins.
	Origin string `env:"origin"`
}

// EnableBankingConfig holds the Enable Banking settings. The applications
// themselves are added in the web UI.
type EnableBankingConfig struct {
	ConsentMaxDays          int      `env:"consent_max_days"`
	PSUHeaderExcludedASPSPs []string `env:"psu_header_excluded_aspsps"`
}

// SyncConfig controls scheduling and the sync windows.
type SyncConfig struct {
	Schedule     string        `env:"schedule"`
	Times        []string      `env:"times"` // HH:MM, instead of Schedule
	OverscanDays int           `env:"overscan_days"`
	Pending      PendingConfig `env:"pending"`
}

// PendingConfig controls the pending-transaction lifecycle (DESIGN.md §9).
type PendingConfig struct {
	MatchWindowDays int `env:"match_window_days"`
	VanishAfterDays int `env:"vanish_after_days"`
}

// ReconciliationConfig controls the balance check (DESIGN.md §10.1).
type ReconciliationConfig struct {
	// Tolerance is an absolute decimal amount, kept as a string to avoid floats.
	Tolerance string `env:"tolerance"`
}

// NotificationsConfig configures Shoutrrr notifications.
type NotificationsConfig struct {
	URLsFile           string `env:"urls_file"`
	ConsentWarningDays []int  `env:"consent_warning_days"`
}

// TransfersConfig configures turning transfers between synced accounts into
// Wealthfolio transfers (DESIGN.md §7.4).
type TransfersConfig struct {
	Link       bool     `env:"link"`
	Keywords   []string `env:"keywords"`
	WindowDays int      `env:"window_days"`
}

// WebConfig configures the web UI.
type WebConfig struct {
	TrustedProxies       []string      `env:"trusted_proxies"`
	SessionTTL           time.Duration `env:"session_ttl"`
	AllowUnauthenticated bool          `env:"allow_unauthenticated"`
	StatusTokenFile      string        `env:"status_token_file"`
}

// LogConfig configures logging.
type LogConfig struct {
	Level  string `env:"level"`
	Format string `env:"format"`
}

// Default returns the configuration defaults documented in DESIGN.md §4.
func Default() Config {
	return Config{
		Listen:   ":8080",
		Timezone: "UTC",
		DataDir:  "/data",
		EnableBanking: EnableBankingConfig{
			ConsentMaxDays: 180,
		},
		Sync: SyncConfig{
			Schedule:     "0 6 * * *", // once a day: within the usual PSD2 limit of 4 background reads
			OverscanDays: 10,
			Pending:      PendingConfig{MatchWindowDays: 7, VanishAfterDays: 10},
		},
		Reconciliation: ReconciliationConfig{Tolerance: "0.00"},
		Notifications:  NotificationsConfig{ConsentWarningDays: []int{14, 3}},
		Transfers:      TransfersConfig{Keywords: []string{"VIR", "VIREMENT", "TRANSFER", "TRANSFERT"}, WindowDays: 3},
		Web:            WebConfig{SessionTTL: 12 * time.Hour},
		Log:            LogConfig{Level: "info", Format: "json"},
	}
}

// Load builds the configuration from the defaults and the WFEB_* variables in
// environ, then validates it.
func Load(environ []string) (*Config, error) {
	cfg := Default()
	if err := applyEnv(&cfg, environ); err != nil {
		return nil, err
	}
	if _, ok := cfg.Locked["sync.schedule"]; !ok && len(cfg.Sync.Times) > 0 {
		cfg.Sync.Schedule = ""
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

var (
	decimalRE  = regexp.MustCompile(`^\d+(\.\d+)?$`)
	logLevels  = map[string]bool{"debug": true, "info": true, "warn": true, "error": true}
	logFormats = map[string]bool{"json": true, "text": true}
)

// Validate checks the configuration and returns all problems at once.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if c.PublicBaseURL == "" {
		add("public_base_url is required (used for the Enable Banking redirect URL)")
	} else if u, err := url.Parse(c.PublicBaseURL); err != nil || u.Scheme != "https" || u.Host == "" {
		add("public_base_url must be an absolute https:// URL (Enable Banking requires HTTPS redirects), got %q", c.PublicBaseURL)
	}
	if c.Listen == "" {
		add("listen is required")
	}
	if _, err := time.LoadLocation(c.Timezone); err != nil {
		add("timezone %q is not a valid IANA zone: %v", c.Timezone, err)
	}
	if c.DataDir == "" {
		add("data_dir is required")
	}

	if c.Wealthfolio.BaseURL == "" {
		add("wealthfolio.base_url is required")
	} else if u, err := url.Parse(c.Wealthfolio.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		add("wealthfolio.base_url must be an absolute http(s) URL, got %q", c.Wealthfolio.BaseURL)
	}

	fields := c.Settings().Validate()
	for _, path := range slices.Sorted(maps.Keys(fields)) {
		add("%s %s", path, fields[path])
	}

	for _, p := range c.Web.TrustedProxies {
		if _, err := netip.ParsePrefix(p); err != nil {
			if _, err2 := netip.ParseAddr(p); err2 != nil {
				add("web.trusted_proxies entry %q is not an IP or CIDR", p)
			}
		}
	}
	if c.Web.SessionTTL < time.Minute {
		add("web.session_ttl must be at least 1m, got %s", c.Web.SessionTTL)
	}

	if !logFormats[c.Log.Format] {
		add("log.format must be json or text, got %q", c.Log.Format)
	}
	return errors.Join(errs...)
}

// ReadSecretFile reads a secret from a file, trimming a single trailing newline
// (as written by most editors and `echo`). Empty secrets are rejected.
func ReadSecretFile(path string) (string, error) {
	if path == "" {
		return "", errors.New("secret file path is empty")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read secret file: %w", err)
	}
	s := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	if s == "" {
		return "", fmt.Errorf("secret file %s is empty", path)
	}
	return s, nil
}
