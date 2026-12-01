package web

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/connect"
)

func TestConnectError(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&connect.CallbackError{Code: "access_denied", Description: "Cancelled by user"}, "You cancelled at the bank, or it refused access. Nothing was connected."},
		{&connect.CallbackError{Code: "server_error", Description: "Bank down"}, "The bank did not authorise access (Bank down). Nothing was connected."},
		{fmt.Errorf("wrap: %w", connect.ErrInvalidState), "This bank link was already used or has expired. Start again below."},
		{errors.New("start authorisation: HTTP 500"), "The bank connection failed. Try again; the logs have the details."},
		{errors.New(`bank "X" not found in FR`), `bank "X" not found in FR`},
	}
	for _, c := range cases {
		if got := connectError(c.err); got != c.want {
			t.Errorf("%v: %q, want %q", c.err, got, c.want)
		}
	}
}

func TestConnectPageIsSimple(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	_, body := e.get(t, "/connect")
	if strings.Contains(body, `<select name="app"`) || !strings.Contains(body, `<input type="hidden" name="app" value="`+appID+`">`) {
		t.Error("a single application still asks whose login it is")
	}
	for _, want := range []string{"How long the sidecar may read the account", "redirect page didn", "<details", "Loading banks…"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	e.app.EB.Set("other-app", nil, "Partner")
	if _, body = e.get(t, "/connect"); !strings.Contains(body, "Whose bank login?") || !strings.Contains(body, `<select name="app"`) {
		t.Error("two applications: no choice of login")
	}
	if _, body = e.get(t, "/connect?bank=Bank%20A"); !strings.Contains(body, "<h1>Renew access to Bank A</h1>") {
		t.Error("re-authorisation heading missing")
	}
}
