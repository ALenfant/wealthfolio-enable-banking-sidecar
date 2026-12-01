// Package app wires the sidecar's components from the configuration.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/config"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/connect"
	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/notify"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/syncer"
	wf "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/wealthfolio/wfwrite"
)

// App holds the wired components.
type App struct {
	Config     *config.Config
	Log        *slog.Logger
	LogLevel   *slog.LevelVar // level of Log, changed by the settings
	Store      *store.Store
	WF         *wf.Client      // used by sync runs
	WFUI       *wf.Client      // separate login session for the web UI (profile grants are per session)
	W          *wfwrite.Writer // shares the WF session
	WFPassword string
	// Locks lists the settings fixed by the environment (key path → variable).
	Locks config.Locks
	// OnScheduleChange is called when saved settings change the sync schedule.
	OnScheduleChange func(config.Settings) error
	EB               *eb.Registry
	Connect          *connect.Service
	Engine           *syncer.Engine
	Notifier         *notify.Notifier
	Location         *time.Location
	EBBaseURL        string // Enable Banking API override (tests); empty for the real one

	settingsMu sync.Mutex
	applyMu    sync.Mutex // serialises ApplySettingsFields
	settings   config.Settings
	fileURLs   []string // from notifications.urls_file

	transfersSince string // RFC 3339; when transfer linking was first on (guarded by settingsMu)
}

// NewLogger builds the process logger from the log config. The returned level
// can be changed while the logger is in use.
func NewLogger(cfg config.LogConfig) (*slog.Logger, *slog.LevelVar) {
	level := new(slog.LevelVar)
	var lvl slog.Level
	_ = lvl.UnmarshalText([]byte(cfg.Level))
	level.Set(lvl)
	opts := &slog.HandlerOptions{Level: level}
	if cfg.Format == "text" {
		return slog.New(slog.NewTextHandler(os.Stderr, opts)), level
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, opts)), level
}

// New loads secrets, opens the database and builds the clients.
func New(ctx context.Context, cfg *config.Config, log *slog.Logger) (*App, error) {
	loc, err := time.LoadLocation(cfg.Timezone)
	if err != nil {
		return nil, err
	}
	a := &App{Config: cfg, Log: log, EB: eb.NewRegistry(nil), Location: loc}

	if cfg.Wealthfolio.PasswordFile != "" {
		if a.WFPassword, err = config.ReadSecretFile(cfg.Wealthfolio.PasswordFile); err != nil {
			return nil, fmt.Errorf("wealthfolio.password_file: %w", err)
		}
	}
	if a.Store, err = store.Open(ctx, cfg.DataDir); err != nil {
		return nil, err
	}
	proofs := map[string]string{}
	pws, err := a.Store.Q.ListProfilePasswords(ctx)
	if err != nil {
		a.Store.Close()
		return nil, err
	}
	for _, p := range pws {
		proofs[p.ProfileName] = p.Password
	}
	wfOpts := wf.Options{BaseURL: cfg.Wealthfolio.BaseURL, Password: a.WFPassword,
		Origin: cfg.Wealthfolio.Origin, ProfileProofs: proofs}
	if a.WF, a.W, err = wfwrite.Open(wfOpts, a.Store); err != nil {
		a.Store.Close()
		return nil, err
	}
	if a.WFUI, err = wf.New(wfOpts); err != nil {
		a.Store.Close()
		return nil, err
	}
	if err := a.loadApps(ctx); err != nil {
		a.Store.Close()
		return nil, err
	}

	stored, err := a.storedSettings(ctx)
	if err != nil {
		a.Store.Close()
		return nil, err
	}
	settings, locks, ignored := config.Effective(stored, cfg)
	for _, k := range ignored {
		log.Warn("stored setting ignored: unknown key or wrong type", "key", k)
	}
	a.Locks = locks
	if a.fileURLs, err = notify.ReadURLs(cfg.Notifications.URLsFile); err != nil {
		a.Store.Close()
		return nil, fmt.Errorf("notifications.urls_file: %w", err)
	}
	a.Connect = &connect.Service{Store: a.Store, Apps: a.EB, PublicBaseURL: cfg.PublicBaseURL}
	a.W.Location, a.W.Log = loc, log
	a.Engine = &syncer.Engine{Store: a.Store, WF: a.WF, W: a.W, EB: a.EB, Location: loc, Log: log}
	a.Notifier = &notify.Notifier{Store: a.Store, BaseURL: cfg.PublicBaseURL, Log: log, Send: notify.ShoutrrrSend}
	since, err := a.recordTransfersSince(ctx, a.Store.Q, settings, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		a.Store.Close()
		return nil, err
	}
	a.setTransfersSince(since)
	a.UseSettings(settings)
	return a, nil
}

// loadApps builds a client for each Enable Banking application stored with a
// private key. A key that no longer parses is recorded on its application.
func (a *App) loadApps(ctx context.Context) error {
	apps, err := a.Store.Q.ListEBApps(ctx)
	if err != nil {
		return err
	}
	for _, row := range apps {
		if !row.HasKey {
			continue
		}
		pemText, err := a.Store.Q.GetEBAppKey(ctx, row.AppID)
		if err != nil {
			return err
		}
		c, err := a.newClient(row.AppID, *pemText)
		if err != nil {
			msg := "the stored private key cannot be used: " + err.Error()
			now := time.Now().UTC().Format(time.RFC3339)
			_ = a.Store.Q.SetEBAppValidation(ctx, db.SetEBAppValidationParams{ValidatedAt: &now, LastError: &msg,
				Name: row.Name, Environment: row.Environment, AppID: row.AppID})
			a.Log.Warn("Enable Banking application unusable", "owner", row.Owner, "error", err)
			continue
		}
		a.EB.Set(row.AppID, c, row.Owner)
	}
	return nil
}

func (a *App) newClient(appID, pemText string) (*eb.Client, error) {
	key, err := eb.ParsePrivateKey([]byte(pemText))
	if err != nil {
		return nil, err
	}
	return eb.New(eb.Options{AppID: appID, PrivateKey: key, BaseURL: a.EBBaseURL})
}

// AppProblems lists what is wrong with an Enable Banking application for this
// deployment: inactive, or the callback URL we send is not registered (Enable
// Banking compares redirect URLs exactly, so connecting would fail).
func AppProblems(app *eb.Application, redirectURL string) []string {
	var p []string
	if !app.Active {
		p = append(p, "application is not active (link your accounts in the control panel)")
	}
	switch {
	case len(app.RedirectURLs) == 0:
		p = append(p, fmt.Sprintf("no redirect URL is registered: add %s to the application in the Enable Banking control panel", redirectURL))
	case !slices.ContainsFunc(app.RedirectURLs, func(u string) bool { return sameRedirect(u, redirectURL) }):
		p = append(p, fmt.Sprintf("redirect URL %s is not registered (registered: %s); Enable Banking compares them exactly, "+
			"so fix public_base_url or add it in the control panel", redirectURL, strings.Join(app.RedirectURLs, ", ")))
	}
	return p
}

// sameRedirect compares redirect URLs the way Enable Banking does: exactly,
// except for upper/lower case in the host name.
func sameRedirect(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil {
		return a == b
	}
	ha, hb := ua.Host, ub.Host
	ua.Host, ub.Host = "", ""
	return strings.EqualFold(ha, hb) && ua.String() == ub.String()
}

// CheckResult is the outcome of checking an application against the API.
type CheckResult int

const (
	CheckOK          CheckResult = iota
	CheckProblems                // inactive, or the redirect URL is not registered
	CheckRejected                // Enable Banking refused the app ID or key
	CheckUnreachable             // Enable Banking could not be asked
)

// AppCheck reports what Enable Banking says about an application.
type AppCheck struct {
	Result            CheckResult
	Name, Environment string
	Message           string // what is wrong, when Result is not CheckOK
}

// CheckApp asks Enable Banking about one application and records the answer.
func (a *App) CheckApp(ctx context.Context, appID string) AppCheck {
	c, ok := a.EB.Get(appID)
	if !ok {
		return AppCheck{Result: CheckUnreachable, Message: "this application has no usable private key"}
	}
	var out AppCheck
	info, err := c.Application(ctx)
	var apiErr *eb.APIError
	switch {
	case errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500 && apiErr.Status != http.StatusTooManyRequests:
		out = AppCheck{Result: CheckRejected, Message: "Enable Banking rejected the application ID and key: check that the key belongs to this application"}
	case err != nil:
		out = AppCheck{Result: CheckUnreachable, Message: "not checked: Enable Banking could not be reached (" + err.Error() + ")"}
	default:
		out = AppCheck{Result: CheckOK, Name: info.Name, Environment: info.Environment}
		if p := AppProblems(info, a.Connect.RedirectURL()); len(p) > 0 {
			out.Result, out.Message = CheckProblems, strings.Join(p, "; ")
		}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	p := db.SetEBAppValidationParams{ValidatedAt: &now, AppID: appID}
	if out.Message != "" {
		p.LastError = &out.Message
	}
	if out.Name != "" {
		p.Name, p.Environment = &out.Name, &out.Environment
	}
	_ = a.Store.Q.SetEBAppValidation(ctx, p)
	return out
}

// ValidateApps checks each Enable Banking application against the API and
// records the result; it returns the first problem (non-fatal for serving).
func (a *App) ValidateApps(ctx context.Context) error {
	var first error
	for _, appID := range a.EB.IDs() {
		if c := a.CheckApp(ctx, appID); c.Result != CheckOK && first == nil {
			first = fmt.Errorf("enable banking application of %s: %s", a.EB.Owner(appID), c.Message)
		}
	}
	return first
}

// Close releases resources.
func (a *App) Close() error { return a.Store.Close() }
