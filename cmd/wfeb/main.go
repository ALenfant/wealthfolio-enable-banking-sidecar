// Command wfeb is the Enable Banking → Wealthfolio sync sidecar.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/app"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/buildinfo"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/config"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/connect"
	eb "github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/enablebanking"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/scheduler"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/syncer"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/web"
)

// Exit codes (DESIGN.md §12.1).
const (
	exitOK             = 0
	exitError          = 1
	exitPartial        = 2
	exitAlreadyRunning = 75
	exitConfig         = 78
)

const usage = `wfeb — sync bank transactions from Enable Banking into Wealthfolio

Usage:
  wfeb <command> [flags]

Commands:
  serve          Run the web UI (bank connections, mappings, Sync now)
  sync           Run one unattended sync and exit (-account id to limit it;
                 -no-preview allows first imports without the web preview)
  rebuild        Recreate an account's local records from Wealthfolio (-account id)
  undo           Delete the activities imported for one bank account and reset it
                 (-account id; lists them only, unless -yes; -include-edited also
                 deletes activities you edited)
  transfers      List the transfers between your synced accounts that the transfer
                 rule finds among the imported transactions (read-only)
  check-config   Validate the configuration and secret files, then exit
  healthcheck    Exit 0 if the local server answers /healthz (for Docker HEALTHCHECK)
  version        Print the version and exit

Settings: WFEB_* environment variables for the deployment (see README);
everything else is edited in the web UI (Settings).
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Environ(), os.Stdout, os.Stderr))
}

func run(ctx context.Context, args, environ []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stdout, usage)
		return exitOK
	}
	cmd, rest := args[0], args[1:]

	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "no longer supported: use WFEB_* environment variables")
	account := fs.Int64("account", 0, "sync: only this bank account id")
	noPreview := fs.Bool("no-preview", false, "sync: allow first imports without a preview")
	yes := fs.Bool("yes", false, "undo: really delete")
	includeEdited := fs.Bool("include-edited", false, "undo: also delete activities you edited")
	online := fs.Bool("online", false, "check-config: also check each Enable Banking application against the API")
	if err := fs.Parse(rest); err != nil {
		return exitConfig
	}

	if *configPath != "" {
		fmt.Fprintln(stderr, "-config is set, but configuration files are no longer read: "+
			"set WFEB_* environment variables instead and edit the other settings in the web UI (see README)")
		return exitConfig
	}

	switch cmd {
	case "version":
		fmt.Fprintln(stdout, buildinfo.String())
		return exitOK
	case "check-config":
		cfg, err := config.Load(environ)
		if err != nil {
			fmt.Fprintf(stderr, "configuration invalid:\n%v\n", err)
			return exitConfig
		}
		if err := checkSecrets(cfg); err != nil {
			fmt.Fprintf(stderr, "secrets invalid:\n%v\n", err)
			return exitConfig
		}
		fmt.Fprintln(stdout, "configuration OK")
		if *online {
			return checkApps(ctx, cfg, stdout, stderr)
		}
		return exitOK
	case "healthcheck":
		return healthcheck(ctx, environ, stderr)
	case "serve":
		return serve(ctx, environ, stderr)
	case "sync":
		return syncOnce(ctx, environ, *account, *noPreview, stdout, stderr)
	case "rebuild":
		return rebuild(ctx, environ, *account, stdout, stderr)
	case "transfers":
		return transfers(ctx, environ, stdout, stderr)
	case "undo":
		return undo(ctx, environ, *account, *yes, *includeEdited, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", cmd, usage)
		return exitConfig
	}
}

// checkSecrets verifies that every referenced secret file is readable and non-empty.
func checkSecrets(cfg *config.Config) error {
	var errs []error
	check := func(name, path string) {
		if path == "" {
			return
		}
		if _, err := config.ReadSecretFile(path); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	check("wealthfolio.password_file", cfg.Wealthfolio.PasswordFile)
	check("notifications.urls_file", cfg.Notifications.URLsFile)
	check("web.status_token_file", cfg.Web.StatusTokenFile)
	return errors.Join(errs...)
}

type storedApp struct {
	AppID, Owner, pem string
}

// storedApps reads the Enable Banking applications from the database in
// dataDir, read-only: it never creates or migrates a database.
func storedApps(ctx context.Context, dataDir string) ([]storedApp, error) {
	st, err := store.OpenReadOnly(ctx, dataDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer st.Close()
	rows, err := st.Q.ListEBApps(ctx)
	if err != nil {
		return nil, err
	}
	var out []storedApp
	for _, r := range rows {
		a := storedApp{AppID: r.AppID, Owner: r.Owner}
		if r.HasKey {
			k, err := st.Q.GetEBAppKey(ctx, r.AppID)
			if err != nil {
				return nil, err
			}
			a.pem = *k
		}
		out = append(out, a)
	}
	return out, nil
}

// ebBaseURL overrides the Enable Banking API in tests.
var ebBaseURL string

// checkApps asks Enable Banking about each configured application (GET
// /application) without touching the database. A network failure is only a
// or outage is only a warning; a rejected request (app id, key, clock), an
// inactive application or an unregistered redirect URL is an error.
func checkApps(ctx context.Context, cfg *config.Config, stdout, stderr io.Writer) int {
	redirect := strings.TrimRight(cfg.PublicBaseURL, "/") + connect.CallbackPath
	apps, err := storedApps(ctx, cfg.DataDir)
	if err != nil {
		fmt.Fprintf(stderr, "read the database: %v\n", err)
		return exitConfig
	}
	if len(apps) == 0 {
		fmt.Fprintln(stdout, "No Enable Banking application yet: add one in the web UI (Settings → Add account holder).")
		return exitOK
	}
	code := exitOK
	for _, ac := range apps {
		if ac.pem == "" {
			fmt.Fprintf(stderr, "%s: no private key stored: add it in the web UI (Settings)\n", ac.Owner)
			code = exitConfig
			continue
		}
		key, err := eb.ParsePrivateKey([]byte(ac.pem))
		if err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", ac.Owner, err)
			return exitConfig
		}
		c, err := eb.New(eb.Options{AppID: ac.AppID, PrivateKey: key, BaseURL: ebBaseURL})
		if err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", ac.Owner, err)
			return exitConfig
		}
		info, err := c.Application(ctx)
		var apiErr *eb.APIError
		if errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500 && apiErr.Status != http.StatusTooManyRequests {
			// Enable Banking rejected the request: wrong app id, key or clock.
			fmt.Fprintf(stderr, "%s: Enable Banking rejected the application check: %v (check app_id, the private key and the clock)\n", ac.Owner, err)
			code = exitConfig
			continue
		}
		if err != nil {
			fmt.Fprintf(stderr, "warning: could not check the Enable Banking application of %s: %v\n", ac.Owner, err)
			continue
		}
		fmt.Fprintf(stdout, "%s: %s (%s)\n", ac.Owner, info.Name, info.Environment)
		if problems := app.AppProblems(info, redirect); len(problems) > 0 {
			for _, p := range problems {
				fmt.Fprintf(stderr, "%s: %s\n", ac.Owner, p)
			}
			code = exitConfig
		} else {
			fmt.Fprintf(stdout, "%s: redirect URL %s is registered\n", ac.Owner, redirect)
		}
	}
	return code
}

func load(ctx context.Context, environ []string, stderr io.Writer) (*app.App, int) {
	cfg, err := config.Load(environ)
	if err != nil {
		fmt.Fprintf(stderr, "configuration invalid:\n%v\n", err)
		return nil, exitConfig
	}
	log, level := app.NewLogger(cfg.Log)
	a, err := app.New(ctx, cfg, log)
	if err != nil {
		fmt.Fprintf(stderr, "startup failed: %v\n", err)
		return nil, exitConfig
	}
	a.SetLogLevel(level)
	return a, exitOK
}

func serve(ctx context.Context, environ []string, stderr io.Writer) int {
	a, code := load(ctx, environ, stderr)
	if a == nil {
		return code
	}
	defer a.Close()
	if err := a.ValidateApps(ctx); err != nil {
		a.Log.Warn("Enable Banking application check failed", "error", err)
	}
	srv, err := web.New(a)
	if err != nil {
		fmt.Fprintf(stderr, "web: %v\n", err)
		return exitConfig
	}
	sched, err := scheduler.Start(ctx, a)
	if err != nil {
		fmt.Fprintf(stderr, "scheduler: %v\n", err)
		return exitConfig
	}
	defer func() { _ = sched.Stop() }()
	a.OnScheduleChange = sched.Reschedule
	srv.NextSync = sched.NextSync
	hs := &http.Server{
		Addr: a.Config.Listen, Handler: srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
	}
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	a.Log.Info("listening", "addr", a.Config.Listen, "version", buildinfo.String(), "public_url", a.Config.PublicBaseURL)
	select {
	case err := <-errc:
		a.Log.Error("server stopped", "error", err)
		return exitError
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = hs.Shutdown(shutdownCtx)
	a.Log.Info("stopped")
	return exitOK
}

func syncOnce(ctx context.Context, environ []string, account int64, noPreview bool, stdout, stderr io.Writer) int {
	a, code := load(ctx, environ, stderr)
	if a == nil {
		return code
	}
	defer a.Close()
	trig := syncer.Trigger{Name: "cli", SkipPreview: noPreview}
	if account > 0 {
		trig.Only = []int64{account}
	}
	rep, err := a.Engine.Run(ctx, trig)
	a.Notifier.AfterRun(ctx, rep)
	if errors.Is(err, syncer.ErrAlreadyRunning) {
		fmt.Fprintln(stderr, err)
		return exitAlreadyRunning
	}
	if rep != nil {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	}
	if err != nil {
		fmt.Fprintf(stderr, "sync failed: %v\n", err)
		return exitError
	}
	if hint, code := previewHint(rep); hint != "" {
		fmt.Fprintln(stderr, hint)
		return code
	}
	switch rep.Status {
	case syncer.StatusOK:
		return exitOK
	case syncer.StatusPartial:
		return exitPartial
	default:
		return exitError
	}
}

func rebuild(ctx context.Context, environ []string, account int64, stdout, stderr io.Writer) int {
	if account <= 0 {
		fmt.Fprintln(stderr, "rebuild needs -account <bank account id> (shown on the dashboard)")
		return exitConfig
	}
	a, code := load(ctx, environ, stderr)
	if a == nil {
		return code
	}
	defer a.Close()
	res, err := a.Engine.RebuildLedger(ctx, account)
	if errors.Is(err, syncer.ErrAlreadyRunning) {
		fmt.Fprintln(stderr, err)
		return exitAlreadyRunning
	}
	if err != nil {
		fmt.Fprintf(stderr, "rebuild failed: %v\n", err)
		return exitError
	}
	fmt.Fprintf(stdout, "found %d activities in Wealthfolio, restored %d records and %d aliases\n", res.Found, res.Added, res.Aliases)
	return exitOK
}

func undo(ctx context.Context, environ []string, account int64, apply, includeEdited bool, stdout, stderr io.Writer) int {
	if account <= 0 {
		fmt.Fprintln(stderr, "undo needs -account <bank account id> (shown on the dashboard)")
		return exitConfig
	}
	a, code := load(ctx, environ, stderr)
	if a == nil {
		return code
	}
	defer a.Close()
	res, err := a.Engine.Undo(ctx, account, apply, includeEdited)
	if errors.Is(err, syncer.ErrAlreadyRunning) {
		fmt.Fprintln(stderr, err)
		return exitAlreadyRunning
	}
	if res != nil {
		fmt.Fprintln(stdout, undoReport(res, apply))
	}
	if err != nil {
		fmt.Fprintf(stderr, "undo failed: %v\n", err)
		return exitError
	}
	return exitOK
}

// undoReport describes an undo (counts and dates only).
func undoReport(res *syncer.UndoResult, applied bool) string {
	var b strings.Builder
	if applied {
		fmt.Fprintf(&b, "deleted %d of %d imported activities; the account's sync state is reset and its next import starts with a preview", res.Deleted, res.Delete)
	} else {
		fmt.Fprintf(&b, "would delete %d imported activities", res.Delete)
		if res.Delete > 0 {
			fmt.Fprintf(&b, " dated %s to %s", res.From, res.To)
		}
		b.WriteString("; nothing changed yet, add -yes to delete them")
	}
	if res.KeptLinked > 0 {
		fmt.Fprintf(&b, "\nkept %d linked to other activities (e.g. a transfer) or retyped in Wealthfolio; delete those yourself if needed", res.KeptLinked)
	}
	if res.KeptEdited > 0 {
		fmt.Fprintf(&b, "\nkept %d you edited in Wealthfolio, or that cannot be proven unedited (add -include-edited to delete them too)", res.KeptEdited)
	}
	if res.KeptCategorized > 0 {
		fmt.Fprintf(&b, "\nkept %d you categorised, split or tagged in Wealthfolio (add -include-edited to delete them too)", res.KeptCategorized)
	}
	if res.KeptUnknown > 0 {
		fmt.Fprintf(&b, "\nkept %d that Wealthfolio's Spending does not list, so their categories, splits and events cannot be seen (add -include-edited to delete them too)", res.KeptUnknown)
	}
	if res.KeptUnreadable > 0 {
		fmt.Fprintf(&b, "\nkept %d that could not be read again; run undo again", res.KeptUnreadable)
	}
	return b.String()
}

// healthcheck queries the local server's /healthz. The address comes from
// WFEB_LISTEN (default :8080); it needs no config file so it works in a
// distroless image without a shell.
func healthcheck(ctx context.Context, environ []string, stderr io.Writer) int {
	addr := ":8080"
	for _, kv := range environ {
		if v, ok := strings.CutPrefix(kv, "WFEB_LISTEN="); ok && v != "" {
			addr = v
		}
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		fmt.Fprintf(stderr, "invalid listen address %q\n", addr)
		return exitError
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(host, port)+"/healthz", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(stderr, "healthz: HTTP %d\n", resp.StatusCode)
		return exitError
	}
	return exitOK
}

// previewHint explains accounts whose first import waits for a preview.
func previewHint(rep *syncer.Report) (string, int) {
	var ids []string
	for _, a := range rep.Accounts {
		if a.Reason == "preview_required" {
			ids = append(ids, strconv.FormatInt(a.BankAccountID, 10))
		}
	}
	if len(ids) == 0 {
		return "", exitOK
	}
	return fmt.Sprintf("bank account(s) %s need a first import: preview it in the web UI, or run "+
		"`wfeb sync -account <id> -no-preview` if the start date cannot overlap activities already in Wealthfolio",
		strings.Join(ids, ", ")), exitError
}
