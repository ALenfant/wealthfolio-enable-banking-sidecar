package web

import (
	"errors"
	"io/fs"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// Table cells carry their column name, shown when tables stack on phones.
func TestTableCellsAreLabelled(t *testing.T) {
	names, _ := fs.Glob(templateFS, "templates/*.html")
	cell := regexp.MustCompile(`<td[ >]`)
	for _, name := range names {
		b, _ := fs.ReadFile(templateFS, name)
		for _, loc := range cell.FindAllStringIndex(string(b), -1) {
			tag := string(b[loc[0] : loc[0]+strings.Index(string(b[loc[0]:]), ">")+1])
			if !strings.Contains(tag, "data-label=") {
				t.Errorf("%s: %s has no data-label", name, tag)
			}
		}
	}
	if !strings.Contains(stylesheet(t), "attr(data-label)") {
		t.Error("style.css does not show the labels")
	}
}

func TestDashboardEmptyStates(t *testing.T) {
	e := newEnv(t)
	e.login(t)
	_, body := e.get(t, "/")
	if strings.Contains(body, "<th>Bank account</th>") {
		t.Error("empty accounts table drawn")
	}
	for _, want := range []string{"No application checked yet.", "No connection yet."} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
}

func TestErrorPageOffersTryAgain(t *testing.T) {
	e := newEnv(t)
	for referer, want := range map[string]string{
		"http://example.test/accounts?x=1": `href="/accounts?x=1">Try again</a>`,
		"https://elsewhere.test/accounts":  `href="/">Try again</a>`,
		"":                                 `href="/">Try again</a>`,
	} {
		r := httptest.NewRequest("GET", "http://example.test/x", nil)
		if referer != "" {
			r.Header.Set("Referer", referer)
		}
		w := httptest.NewRecorder()
		e.server.fail(w, r, errors.New("boom"))
		if !strings.Contains(w.Body.String(), want) || !strings.Contains(w.Body.String(), "boom") {
			t.Errorf("referer %q: no %s", referer, want)
		}
	}
}

func TestLoginPageLayout(t *testing.T) {
	e := newEnv(t)
	_, body := e.get(t, "/login")
	for _, want := range []string{`class="card narrow login"`, `<form class="stack" method="post" action="/login">`,
		`<button class="wide">Sign in</button>`, "Use the password of your Wealthfolio server."} {
		if !strings.Contains(body, want) {
			t.Errorf("login page lacks %s", want)
		}
	}
}
