package web

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/config"
)

func TestSettingsPageNeedsLogin(t *testing.T) {
	e := newEnv(t)
	if resp, _ := e.get(t, "/settings"); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("unauthenticated: %d", resp.StatusCode)
	}
}

func TestSettingsPageDeploymentCard(t *testing.T) {
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("tok-secret-xyz\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := newEnvWith(t, func(c *config.Config) {
		c.Web.StatusTokenFile = tok
		c.Locked = map[string]string{"public_base_url": "WFEB_PUBLIC_BASE_URL", "web.status_token_file": "WFEB_WEB_STATUS_TOKEN_FILE"}
	})
	e.login(t)
	resp, body := e.get(t, "/settings")
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if !strings.Contains(body, `<a href="/settings" aria-current="page">Settings</a>`) {
		t.Error("nav has no current Settings link")
	}
	dep := section(t, body, "deployment")
	for _, want := range []string{
		"https://wfeb.example", "https://wfeb.example/enablebanking/auth_callback", // public URL and redirect URL
		"<code>WFEB_PUBLIC_BASE_URL</code>", "default", "UTC",
		"a file is set", "<code>WFEB_WEB_STATUS_TOKEN_FILE</code>",
	} {
		if !strings.Contains(dep, want) {
			t.Errorf("deployment card lacks %q:\n%s", want, dep)
		}
	}
	if strings.Contains(body, "tok-secret-xyz") || strings.Contains(body, tok) {
		t.Error("the status token or its path is shown")
	}
}

// section returns one card of the settings page.
func section(t *testing.T, body, id string) string {
	t.Helper()
	start := strings.Index(body, `id="section-`+id+`"`)
	if start < 0 {
		t.Fatalf("no section %s", id)
	}
	end := strings.Index(body[start:], "</section>")
	return body[start : start+end]
}

func storedSetting(t *testing.T, e *testEnv, key string) (string, bool) {
	t.Helper()
	rows, err := e.app.Store.Q.ListSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Key == key {
			return r.Value, true
		}
	}
	return "", false
}

func TestSettingsSaveAppliesAtOnce(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	resp, _ := e.post(t, "/settings/balance", url.Values{"reconciliation.tolerance": {"0.05"}})
	if loc, _ := url.Parse(resp.Header.Get("Location")); resp.StatusCode != http.StatusSeeOther || loc.Path != "/settings" ||
		loc.Fragment != "section-balance" || loc.Query().Get("msg") != "Saved." {
		t.Fatalf("save: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if v, ok := storedSetting(t, e, "reconciliation.tolerance"); !ok || v != `"0.05"` {
		t.Fatalf("stored %q %v", v, ok)
	}
	if !e.app.Engine.TuningNow().Tolerance.Equal(decimal.RequireFromString("0.05")) {
		t.Fatal("tolerance not applied")
	}
	_, body := e.get(t, "/settings")
	if !strings.Contains(section(t, body, "balance"), `value="0.05"`) {
		t.Error("saved value not shown")
	}

	// An empty field goes back to the default.
	e.post(t, "/settings/balance", url.Values{"reconciliation.tolerance": {""}})
	if _, ok := storedSetting(t, e, "reconciliation.tolerance"); ok {
		t.Fatal("default stored instead of deleted")
	}
	_, body = e.get(t, "/settings")
	if !strings.Contains(section(t, body, "balance"), `placeholder="default: 0.00"`) {
		t.Error("no default placeholder")
	}
}

func TestSettingsErrorStaysInItsSection(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	resp, body := e.post(t, "/settings/pending", url.Values{"sync.pending.match_window_days": {"45"}, "sync.pending.vanish_after_days": {"12"}})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status %d", resp.StatusCode)
	}
	sec := section(t, body, "pending")
	if !strings.Contains(sec, "Must be between 0 and 30") || !strings.Contains(sec, `value="45"`) || !strings.Contains(sec, `value="12"`) {
		t.Errorf("error or values missing:\n%s", sec)
	}
	if _, ok := storedSetting(t, e, "sync.pending.vanish_after_days"); ok {
		t.Error("a refused form was partly saved")
	}
	resp, body = e.post(t, "/settings/pending", url.Values{"sync.pending.match_window_days": {"many"}})
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(section(t, body, "pending"), "whole number") {
		t.Errorf("non-number: %d", resp.StatusCode)
	}
}

func TestLockedSettingsCannotChange(t *testing.T) {
	e := newEnv(t)
	e.app.Locks = config.Locks{"sync.pending.match_window_days": "WFEB_SYNC_PENDING_MATCH_WINDOW_DAYS"}
	e.login(t)
	_, body := e.get(t, "/settings")
	sec := section(t, body, "pending")
	if !strings.Contains(sec, "Set by <code>WFEB_SYNC_PENDING_MATCH_WINDOW_DAYS</code>") ||
		!regexp.MustCompile(`name="sync.pending.match_window_days"[^>]*disabled`).MatchString(sec) {
		t.Errorf("locked field not shown as locked:\n%s", sec)
	}
	resp, body := e.post(t, "/settings/pending", url.Values{"sync.pending.match_window_days": {"9"}})
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "set by the environment") {
		t.Fatalf("crafted post: %d", resp.StatusCode)
	}
	if _, ok := storedSetting(t, e, "sync.pending.match_window_days"); ok {
		t.Fatal("locked setting stored")
	}
}

func TestSettingsSectionsExplainThemselves(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	_, body := e.get(t, "/settings")
	for id, help := range map[string]string{
		"sync":          "re-read before the last sync",
		"bank":          "How long the sidecar may read",
		"pending":       "pending payment",
		"balance":       "gap",
		"notifications": "before a bank consent expires",
		"logging":       "debug",
	} {
		if !strings.Contains(section(t, body, id), help) {
			t.Errorf("section %s lacks %q", id, help)
		}
	}
}

func TestSettingsPostNeedsSameOrigin(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/settings/balance", strings.NewReader("reconciliation.tolerance=1"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site post: %d", resp.StatusCode)
	}
}
