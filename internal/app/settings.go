package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/config"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/syncer"
)

// Settings returns the settings in use.
func (a *App) Settings() config.Settings {
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	return a.settings
}

// SetLogLevel attaches the logger's level so the log.level setting changes it.
func (a *App) SetLogLevel(level *slog.LevelVar) {
	a.LogLevel = level
	applyLevel(level, a.Settings().LogLevel)
}

func applyLevel(level *slog.LevelVar, name string) {
	var l slog.Level
	if level != nil && l.UnmarshalText([]byte(name)) == nil {
		level.Set(l)
	}
}

// transfersSinceKey stores when transfer linking was first turned on; it is
// kept by the sidecar, never edited.
const transfersSinceKey = "transfers.since"

// storedSettings returns the stored settings rows, without the internal
// transfers.since row, which it loads into the app.
func (a *App) storedSettings(ctx context.Context) (map[string]json.RawMessage, error) {
	rows, err := a.Store.Q.ListSettings(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]json.RawMessage{}
	for _, r := range rows {
		if r.Key == transfersSinceKey {
			if since, ok := parseTransfersSince(r.Value); ok {
				a.settingsMu.Lock()
				a.transfersSince = since
				a.settingsMu.Unlock()
			}
			continue
		}
		out[r.Key] = json.RawMessage(r.Value)
	}
	return out, nil
}

// parseTransfersSince reads a stored transfers.since: a JSON string holding
// an RFC 3339 time.
func parseTransfersSince(stored string) (string, bool) {
	var since string
	if json.Unmarshal([]byte(stored), &since) != nil {
		return "", false
	}
	if _, err := time.Parse(time.RFC3339, since); err != nil {
		return "", false
	}
	return since, true
}

// recordTransfersSince stores now as the start of transfer linking if s turns
// it on and no valid start is stored yet (another process may have stored
// one); it returns the start in use. A stored value that is not a time is
// replaced by now.
func (a *App) recordTransfersSince(ctx context.Context, q *db.Queries, s config.Settings, now string) (string, error) {
	a.settingsMu.Lock()
	since := a.transfersSince
	a.settingsMu.Unlock()
	if !s.TransfersLink || since != "" {
		return since, nil
	}
	v, _ := json.Marshal(now)
	stored, err := q.KeepFirstSetting(ctx, db.KeepFirstSettingParams{Key: transfersSinceKey, Value: string(v), UpdatedAt: now})
	if err != nil {
		return "", err
	}
	if since, ok := parseTransfersSince(stored); ok {
		return since, nil
	}
	a.Log.Warn("stored setting is not a time; transfers are linked from now", "key", transfersSinceKey)
	if err := q.SetSetting(ctx, db.SetSettingParams{Key: transfersSinceKey, Value: string(v), UpdatedAt: now}); err != nil {
		return "", err
	}
	return now, nil
}

func (a *App) setTransfersSince(since string) {
	a.settingsMu.Lock()
	a.transfersSince = since
	a.settingsMu.Unlock()
}

// UseSettings makes s the settings in use and passes them to the components
// that exist, without storing them.
func (a *App) UseSettings(s config.Settings) {
	a.settingsMu.Lock()
	a.settings = s
	since := a.transfersSince
	a.settingsMu.Unlock()
	tol, err := decimal.NewFromString(s.Tolerance)
	if err != nil {
		tol = decimal.Zero
	}
	if a.Engine != nil {
		a.Engine.SetTuning(syncer.Tuning{OverscanDays: s.OverscanDays, MatchWindowDays: s.MatchWindowDays,
			VanishAfterDays: s.VanishAfterDays, Tolerance: tol, PSUExcludedASPSPs: s.PSUExcluded,
			TransfersLink: s.TransfersLink, TransferKeywords: s.TransferKeywords, TransferWindowDays: s.TransferWindowDays,
			TransfersSince: since})
	}
	if a.Notifier != nil {
		urls := s.NotifyURLs
		if _, ok := a.Locks["notifications.urls"]; ok {
			urls = a.fileURLs
		}
		a.Notifier.SetTargets(urls, s.ConsentWarningDays)
	}
	if a.Connect != nil {
		a.Connect.SetConsentMaxDays(s.ConsentMaxDays)
	}
	applyLevel(a.LogLevel, s.LogLevel)
}

// ApplySettings validates s, stores what differs from the settings in use and
// applies it at once. Invalid or locked values are returned as field errors
// and nothing changes.
func (a *App) ApplySettings(ctx context.Context, s config.Settings) (config.FieldErrors, error) {
	return a.ApplySettingsFields(ctx, s, config.SettingPaths())
}

// ApplySettingsFields is ApplySettings for the given key paths only: their
// values are taken from s, the others stay as they are in use. Saves are
// serialised, so concurrent saves of different fields all take effect.
func (a *App) ApplySettingsFields(ctx context.Context, from config.Settings, paths []string) (config.FieldErrors, error) {
	a.applyMu.Lock()
	defer a.applyMu.Unlock()
	old := a.Settings()
	s := old
	for _, p := range paths {
		raw, err := from.Encode(p)
		if err != nil {
			return nil, err
		}
		if err := s.Set(p, raw); err != nil {
			return nil, err
		}
	}
	errs := s.Validate()
	changed := s.Diff(old)
	for _, path := range changed {
		if name, ok := a.Locks[path]; ok {
			errs[path] = fmt.Sprintf("is set by the environment (%s)", name)
		}
	}
	if len(errs) > 0 {
		return errs, nil
	}
	defaults := config.DefaultSettings()
	now := time.Now().UTC().Format(time.RFC3339)
	var since string
	err := a.Store.Tx(ctx, func(q *db.Queries) error {
		var err error
		if since, err = a.recordTransfersSince(ctx, q, s, now); err != nil {
			return err
		}
		for _, path := range changed {
			v, err := s.Encode(path)
			if err != nil {
				return err
			}
			if d, _ := defaults.Encode(path); string(d) == string(v) {
				if err := q.DeleteSetting(ctx, path); err != nil {
					return err
				}
				continue
			}
			if err := q.SetSetting(ctx, db.SetSettingParams{Key: path, Value: string(v), UpdatedAt: now}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	a.setTransfersSince(since)
	a.UseSettings(s)
	if a.OnScheduleChange != nil && (slices.Contains(changed, "sync.schedule") || slices.Contains(changed, "sync.times")) {
		if err := a.OnScheduleChange(s); err != nil {
			return nil, fmt.Errorf("the settings are saved, but the new schedule could not be applied: %w", err)
		}
	}
	return config.FieldErrors{}, nil
}
