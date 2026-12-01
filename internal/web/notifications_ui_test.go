package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/config"
)

func TestNotificationDestinations(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	_, body := e.get(t, "/settings")
	sec := section(t, body, "notifications")
	for _, want := range []string{"No destinations yet", `<textarea name="notifications.urls"`, `action="/notifications/test"`} {
		if !strings.Contains(sec, want) {
			t.Errorf("missing %q", want)
		}
	}

	urls := "discord://tok-secret@1234\n\ngeneric://hooks.example/abc"
	resp, _ := e.post(t, "/settings/notifications/urls", url.Values{"notifications.urls": {urls}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("save: %d", resp.StatusCode)
	}
	if !e.app.Notifier.Enabled() || len(e.app.Settings().NotifyURLs) != 2 {
		t.Fatalf("not applied: %v", e.app.Settings().NotifyURLs)
	}
	_, body = e.get(t, "/settings")
	if !strings.Contains(section(t, body, "notifications"), "2 destinations set (discord, generic)") {
		t.Error("count and services not shown")
	}
	if strings.Contains(body, "tok-secret") || strings.Contains(body, "hooks.example") {
		t.Error("a URL is shown")
	}

	resp, body = e.post(t, "/settings/notifications/urls", url.Values{"notifications.urls": {"discord://a@b\nnot-a-url-secret"}})
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(section(t, body, "notifications"), "Line 2") ||
		strings.Contains(body, "not-a-url-secret") {
		t.Fatalf("bad line: %d", resp.StatusCode)
	}

	e.post(t, "/settings/notifications/urls", url.Values{"clear": {"1"}})
	if _, ok := storedSetting(t, e, "notifications.urls"); ok || e.app.Notifier.Enabled() {
		t.Fatal("destinations not removed")
	}
}

func TestNotificationDestinationsFromAFile(t *testing.T) {
	e := newEnv(t)
	e.app.Locks = config.Locks{"notifications.urls": "WFEB_NOTIFICATIONS_URLS_FILE"}
	e.login(t)
	_, body := e.get(t, "/settings")
	sec := section(t, body, "notifications")
	if !strings.Contains(sec, "Set by a file (<code>WFEB_NOTIFICATIONS_URLS_FILE</code>)") || strings.Contains(sec, "<textarea") {
		t.Fatalf("file lock not shown:\n%s", sec)
	}
	if resp, _ := e.post(t, "/settings/notifications/urls", url.Values{"notifications.urls": {"discord://a@b"}}); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("locked save: %d", resp.StatusCode)
	}
}

func TestTestNotificationReturnsToSettings(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	resp, _ := e.post(t, "/notifications/test", nil)
	if loc, _ := url.Parse(resp.Header.Get("Location")); loc.Path != "/settings" || loc.Fragment != "section-notifications" ||
		!strings.Contains(loc.Query().Get("err"), "Add a destination") {
		t.Fatalf("redirect %s", resp.Header.Get("Location"))
	}
	_, dash := e.get(t, "/")
	if !strings.Contains(dash, `href="/settings#section-notifications"`) || strings.Contains(dash, `action="/notifications/test"`) {
		t.Error("dashboard still holds the test button or lacks the link")
	}
}
