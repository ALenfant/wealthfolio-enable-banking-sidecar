package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestProfilePasswords(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	_, body := e.get(t, "/settings")
	sec := section(t, body, "wealthfolio")
	for _, want := range []string{"No profile password saved", `name="profile"`, `type="password" name="password"`, `autocomplete="new-password"`} {
		if !strings.Contains(sec, want) {
			t.Errorf("missing %q", want)
		}
	}

	resp, _ := e.post(t, "/settings/wealthfolio/profiles", url.Values{"profile": {"Family Name"}, "password": {"pw-secret-xyz"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("save: %d", resp.StatusCode)
	}
	if !e.app.WFUI.HasProfileProof("Family Name") {
		t.Fatal("not applied")
	}
	_, body = e.get(t, "/settings")
	sec = section(t, body, "wealthfolio")
	if !strings.Contains(sec, "Family Name") || strings.Contains(body, "pw-secret-xyz") {
		t.Fatalf("list:\n%s", sec)
	}
	if f := formAround(t, sec, ">Remove<"); !strings.Contains(f, `action="/settings/wealthfolio/profiles/Family%20Name/delete"`) || !strings.Contains(f, "data-confirm=") {
		t.Errorf("remove form: %s", f)
	}

	resp, body = e.post(t, "/settings/wealthfolio/profiles", url.Values{"profile": {"Other"}, "password": {""}})
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(section(t, body, "wealthfolio"), "Enter the profile") {
		t.Fatalf("empty password: %d", resp.StatusCode)
	}

	if resp, _ := e.post(t, "/settings/wealthfolio/profiles/Family%20Name/delete", nil); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
	if e.app.WFUI.HasProfileProof("Family Name") {
		t.Fatal("still applied")
	}
}
