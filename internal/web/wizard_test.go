package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

const callbackURL = "https://wfeb.example/enablebanking/auth_callback"

func wizardFields(owner, id string) map[string]string {
	return map[string]string{"owner": owner, "app_id": id}
}

func TestWizardPage(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	resp, body := e.get(t, "/setup/app")
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	for _, want := range []string{
		"<code id=\"redirect-url\">" + callbackURL + "</code>", `data-copy="#redirect-url"`,
		`href="https://enablebanking.com/cp/applications"`, `enctype="multipart/form-data"`,
		`name="owner"`, `name="app_id"`, `name="private_key_file"`, `name="private_key"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
}

func TestWizardOutcomes(t *testing.T) {
	e := newEnv(t)
	fake := &fakeEBApp{redirects: `["` + callbackURL + `"]`}
	e.app.EBBaseURL = fake.start(t)
	e.login(t)
	ctx := context.Background()
	key := newPEM(t)

	// Rejected by Enable Banking: nothing saved, owner and ID kept, key never echoed.
	fake.status = 401
	resp, body := e.postMultipart(t, "/setup/app", wizardFields("Partner", otherAppID), "private_key_file", key)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "Enable Banking rejected") ||
		!strings.Contains(body, `value="Partner"`) || !strings.Contains(body, `value="`+otherAppID+`"`) || strings.Contains(body, pemBody(key)) {
		t.Fatalf("rejected: %d", resp.StatusCode)
	}
	if apps, _ := e.app.Store.Q.ListEBApps(ctx); len(apps) != 0 {
		t.Fatalf("rejected app saved: %+v", apps)
	}

	// Accepted: saved, next step is connecting a bank.
	fake.status = 200
	resp, _ = e.postMultipart(t, "/setup/app", wizardFields("Partner", otherAppID), "private_key_file", key)
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusSeeOther || loc.Path != "/connect" || !strings.Contains(loc.Query().Get("msg"), "Next: connect a bank") {
		t.Fatalf("accepted: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if _, ok := e.app.EB.Get(otherAppID); !ok {
		t.Fatal("not in use")
	}

	// Redirect URL not registered: saved, with the fix as a warning.
	fake.redirects = `["https://old.example/cb"]`
	resp, _ = e.postMultipart(t, "/setup/app", wizardFields("Third", "1c8f2d3e-0000-4000-8000-000000000003"), "private_key_file", newPEM(t))
	loc, _ = url.Parse(resp.Header.Get("Location"))
	if loc.Path != "/settings" || !strings.Contains(loc.Query().Get("warn"), callbackURL) {
		t.Fatalf("problems: %s", resp.Header.Get("Location"))
	}
	_, body = e.get(t, resp.Header.Get("Location"))
	if c := enclosingClass(t, body, "is not registered"); c != "flash warn" {
		t.Errorf("warning class %q", c)
	}
}

func TestWizardUnreachable(t *testing.T) {
	e := newEnv(t)
	e.app.EBBaseURL = "http://127.0.0.1:1"
	e.login(t)
	resp, _ := e.postMultipart(t, "/setup/app", wizardFields("Partner", otherAppID), "", "")
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("no key: %d", resp.StatusCode)
	}
	resp, _ = e.postMultipart(t, "/setup/app", map[string]string{"owner": "Partner", "app_id": otherAppID, "private_key": newPEM(t)}, "", "")
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if !strings.Contains(loc.Query().Get("warn"), "could not be reached") {
		t.Fatalf("unreachable: %s", resp.Header.Get("Location"))
	}
	if _, ok := e.app.EB.Get(otherAppID); !ok {
		t.Fatal("not saved")
	}
}

func TestWizardInputErrors(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	for _, f := range []map[string]string{wizardFields("", otherAppID), wizardFields("Partner", "nope")} {
		f["private_key"] = newPEM(t)
		if resp, body := e.postMultipart(t, "/setup/app", f, "", ""); resp.StatusCode != http.StatusUnprocessableEntity ||
			!strings.Contains(body, `class="flash err"`) {
			t.Errorf("%v: %d", f, resp.StatusCode)
		}
	}
}

func TestFirstRunPointsToTheWizard(t *testing.T) {
	e := newEnv(t)
	e.app.EB.Delete(appID)
	e.login(t)
	_, dash := e.get(t, "/")
	if !strings.Contains(dash, `<a href="/setup/app">Add your Enable Banking application</a>`) {
		t.Error("checklist does not start with the wizard")
	}
	_, conn := e.get(t, "/connect")
	if !strings.Contains(conn, "Add an account holder first") || !strings.Contains(conn, `href="/setup/app"`) {
		t.Error("connect page does not point to the wizard")
	}
}
