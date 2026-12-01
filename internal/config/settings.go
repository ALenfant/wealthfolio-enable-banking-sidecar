package config

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"github.com/robfig/cron/v3"
)

// MaxSyncTimes is the most times of day a sync can be scheduled at.
const MaxSyncTimes = 4

// Settings are the settings edited in the web UI. A WFEB_* variable for one
// of them fixes its value (DESIGN.md §4).
type Settings struct {
	ConsentMaxDays     int
	PSUExcluded        []string
	Schedule           string   // cron line; empty when Times is used
	Times              []string // HH:MM in the configured timezone
	OverscanDays       int
	MatchWindowDays    int
	VanishAfterDays    int
	Tolerance          string
	NotifyURLs         []string
	ConsentWarningDays []int
	LogLevel           string
	TransfersLink      bool
	TransferKeywords   []string // whole words, matched case-insensitively
	TransferWindowDays int
}

// MaxTransferKeywords is the most transfer words a list can hold.
const MaxTransferKeywords = 20

// DefaultSettings returns the built-in values.
func DefaultSettings() Settings {
	d := Default()
	return d.Settings()
}

// Settings returns the editable settings held in the configuration.
func (c *Config) Settings() Settings {
	return Settings{
		ConsentMaxDays:     c.EnableBanking.ConsentMaxDays,
		PSUExcluded:        c.EnableBanking.PSUHeaderExcludedASPSPs,
		Schedule:           c.Sync.Schedule,
		Times:              c.Sync.Times,
		OverscanDays:       c.Sync.OverscanDays,
		MatchWindowDays:    c.Sync.Pending.MatchWindowDays,
		VanishAfterDays:    c.Sync.Pending.VanishAfterDays,
		Tolerance:          c.Reconciliation.Tolerance,
		ConsentWarningDays: c.Notifications.ConsentWarningDays,
		LogLevel:           c.Log.Level,
		TransfersLink:      c.Transfers.Link,
		TransferKeywords:   c.Transfers.Keywords,
		TransferWindowDays: c.Transfers.WindowDays,
	}
}

// FieldErrors maps a setting's key path to what is wrong with it.
type FieldErrors map[string]string

var timeOfDayRE = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)

// Validate checks every setting and returns one message per invalid key.
func (s Settings) Validate() FieldErrors {
	errs := FieldErrors{}
	switch {
	case strings.TrimSpace(s.Schedule) != "" && len(s.Times) > 0:
		errs["sync.times"] = "and sync.schedule are both set: use either times of day or a cron line"
	case len(s.Times) > 0:
		seen := map[string]bool{}
		for _, t := range s.Times {
			switch {
			case !timeOfDayRE.MatchString(t):
				errs["sync.times"] = fmt.Sprintf("%q is not a time of day like 06:00", t)
			case seen[t]:
				errs["sync.times"] = fmt.Sprintf("%s is listed twice", t)
			}
			seen[t] = true
		}
		if len(s.Times) > MaxSyncTimes {
			errs["sync.times"] = fmt.Sprintf("lists %d times; at most %d are allowed", len(s.Times), MaxSyncTimes)
		}
	case strings.TrimSpace(s.Schedule) == "":
		errs["sync.schedule"] = "is required"
	default:
		if _, err := cron.ParseStandard(s.Schedule); err != nil {
			errs["sync.schedule"] = fmt.Sprintf("%q is not a valid 5-field cron expression: %v", s.Schedule, err)
		}
	}
	if s.OverscanDays < 0 || s.OverscanDays > 89 {
		errs["sync.overscan_days"] = fmt.Sprintf("must be between 0 and 89, got %d", s.OverscanDays)
	}
	if s.MatchWindowDays < 0 || s.MatchWindowDays > 30 {
		errs["sync.pending.match_window_days"] = fmt.Sprintf("must be between 0 and 30, got %d", s.MatchWindowDays)
	}
	if s.VanishAfterDays < 1 {
		errs["sync.pending.vanish_after_days"] = fmt.Sprintf("must be at least 1, got %d", s.VanishAfterDays)
	}
	if s.ConsentMaxDays < 1 || s.ConsentMaxDays > 730 {
		errs["enable_banking.consent_max_days"] = fmt.Sprintf("must be between 1 and 730, got %d", s.ConsentMaxDays)
	}
	if !decimalRE.MatchString(s.Tolerance) {
		errs["reconciliation.tolerance"] = fmt.Sprintf("must be a non-negative decimal like \"0.00\", got %q", s.Tolerance)
	}
	for _, d := range s.ConsentWarningDays {
		if d < 1 {
			errs["notifications.consent_warning_days"] = fmt.Sprintf("must be positive, got %d", d)
		}
	}
	for i, u := range s.NotifyURLs {
		if p, err := url.Parse(u); err != nil || p.Scheme == "" || !strings.Contains(u, "://") {
			errs["notifications.urls"] = fmt.Sprintf("line %d is not a notification URL like discord://token@id", i+1)
			break
		}
	}
	if s.TransferWindowDays < 0 || s.TransferWindowDays > 7 {
		errs["transfers.window_days"] = fmt.Sprintf("must be between 0 and 7, got %d", s.TransferWindowDays)
	}
	switch {
	case len(s.TransferKeywords) == 0:
		errs["transfers.keywords"] = "needs at least one word"
	case len(s.TransferKeywords) > MaxTransferKeywords:
		errs["transfers.keywords"] = fmt.Sprintf("lists %d words; at most %d are allowed", len(s.TransferKeywords), MaxTransferKeywords)
	default:
		for _, w := range s.TransferKeywords {
			if !lettersOnly(w) {
				errs["transfers.keywords"] = fmt.Sprintf("%q is not a single word of letters", w)
				break
			}
		}
	}
	if !logLevels[s.LogLevel] {
		errs["log.level"] = fmt.Sprintf("must be one of debug, info, warn, error, got %q", s.LogLevel)
	}
	return errs
}

func lettersOnly(w string) bool {
	if w == "" {
		return false
	}
	for _, r := range w {
		if !unicode.IsLetter(r) {
			return false
		}
	}
	return true
}
