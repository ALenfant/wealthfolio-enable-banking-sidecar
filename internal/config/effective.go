package config

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// settingKey describes one UI-editable setting: its key path, the field it
// fills, and the configuration keys whose environment variable fixes it.
type settingKey struct {
	path     string
	field    func(*Settings) any // pointer to the field
	lockedBy []string
}

var settingKeys = []settingKey{
	{"enable_banking.consent_max_days", func(s *Settings) any { return &s.ConsentMaxDays }, nil},
	{"enable_banking.psu_header_excluded_aspsps", func(s *Settings) any { return &s.PSUExcluded }, nil},
	{"sync.schedule", func(s *Settings) any { return &s.Schedule }, []string{"sync.times"}},
	{"sync.times", func(s *Settings) any { return &s.Times }, []string{"sync.schedule"}},
	{"sync.overscan_days", func(s *Settings) any { return &s.OverscanDays }, nil},
	{"sync.pending.match_window_days", func(s *Settings) any { return &s.MatchWindowDays }, nil},
	{"sync.pending.vanish_after_days", func(s *Settings) any { return &s.VanishAfterDays }, nil},
	{"reconciliation.tolerance", func(s *Settings) any { return &s.Tolerance }, nil},
	{"notifications.urls", func(s *Settings) any { return &s.NotifyURLs }, []string{"notifications.urls_file"}},
	{"notifications.consent_warning_days", func(s *Settings) any { return &s.ConsentWarningDays }, nil},
	{"log.level", func(s *Settings) any { return &s.LogLevel }, nil},
	{"transfers.link", func(s *Settings) any { return &s.TransfersLink }, nil},
	{"transfers.keywords", func(s *Settings) any { return &s.TransferKeywords }, nil},
	{"transfers.window_days", func(s *Settings) any { return &s.TransferWindowDays }, nil},
}

// SettingPaths lists the key paths of the UI-editable settings.
func SettingPaths() []string {
	out := make([]string, len(settingKeys))
	for i, k := range settingKeys {
		out[i] = k.path
	}
	return out
}

func lookupKey(path string) (settingKey, bool) {
	for _, k := range settingKeys {
		if k.path == path {
			return k, true
		}
	}
	return settingKey{}, false
}

// Locks maps the key path of each setting fixed by the environment to the
// variable that fixes it.
type Locks map[string]string

// Effective merges the settings: built-in defaults, then the values stored in
// the database (stored, JSON by key path), then the environment (cfg.Locked).
// Stored keys that are unknown or do not decode are left out and returned.
func Effective(stored map[string]json.RawMessage, cfg *Config) (Settings, Locks, []string) {
	env := cfg.Settings()
	s := DefaultSettings()
	locks := Locks{}
	var ignored []string
	scheduleSet := false
	for path, raw := range stored {
		k, ok := lookupKey(path)
		if !ok {
			ignored = append(ignored, path)
			continue
		}
		v := k.field(&Settings{})
		if err := json.Unmarshal(raw, v); err != nil {
			ignored = append(ignored, path)
			continue
		}
		if err := json.Unmarshal(raw, k.field(&s)); err != nil {
			ignored = append(ignored, path)
		}
		scheduleSet = scheduleSet || path == "sync.schedule"
	}
	for _, k := range settingKeys {
		for _, by := range append([]string{k.path}, k.lockedBy...) {
			name, ok := cfg.Locked[by]
			if !ok {
				continue
			}
			locks[k.path] = name
			if by == k.path {
				b, _ := json.Marshal(k.field(&env))
				_ = json.Unmarshal(b, k.field(&s))
			} else {
				b, _ := json.Marshal(k.field(&Settings{}))
				_ = json.Unmarshal(b, k.field(&s))
			}
			scheduleSet = scheduleSet || k.path == "sync.schedule"
			break
		}
	}
	if len(s.Times) > 0 && !scheduleSet {
		s.Schedule = ""
	}
	return s, locks, ignored
}

// Encode returns the JSON stored for one setting.
func (s Settings) Encode(path string) (json.RawMessage, error) {
	k, ok := lookupKey(path)
	if !ok {
		return nil, fmt.Errorf("unknown setting %s", path)
	}
	return json.Marshal(k.field(&s))
}

// Diff lists the key paths whose value differs from old.
func (s Settings) Diff(old Settings) []string {
	var out []string
	for _, k := range settingKeys {
		a, _ := json.Marshal(k.field(&s))
		b, _ := json.Marshal(k.field(&old))
		if !bytes.Equal(a, b) {
			out = append(out, k.path)
		}
	}
	return out
}

// Set decodes the JSON value of one setting into s.
func (s *Settings) Set(path string, raw json.RawMessage) error {
	k, ok := lookupKey(path)
	if !ok {
		return fmt.Errorf("unknown setting %s", path)
	}
	if err := json.Unmarshal(raw, k.field(&Settings{})); err != nil {
		return err
	}
	return json.Unmarshal(raw, k.field(s))
}
