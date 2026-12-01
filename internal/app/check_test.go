package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeEB answers GET /application with the given status and redirect URLs.
func fakeEB(t *testing.T, status *int, redirects *string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/application" {
			http.NotFound(w, r)
			return
		}
		if *status != 200 {
			w.WriteHeader(*status)
			fmt.Fprint(w, `{"error":"UNAUTHORIZED","message":"bad jwt"}`)
			return
		}
		fmt.Fprintf(w, `{"name":"Home","environment":"PRODUCTION","active":true,"redirect_urls":%s}`, *redirects)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestCheckApp(t *testing.T) {
	status, redirects := 200, `["https://wfeb.example/enablebanking/auth_callback"]`
	a := newApp(t, testConfig(t))
	a.EBBaseURL = fakeEB(t, &status, &redirects)
	ctx := context.Background()
	if err := a.AddApp(ctx, "Me", testAppID, testPEM(t)); err != nil {
		t.Fatal(err)
	}
	lastError := func() string {
		apps, _ := a.Store.Q.ListEBApps(ctx)
		if apps[0].LastError == nil {
			return ""
		}
		return *apps[0].LastError
	}

	if c := a.CheckApp(ctx, testAppID); c.Result != CheckOK || c.Name != "Home" || lastError() != "" {
		t.Fatalf("ok: %+v, last error %q", c, lastError())
	}
	redirects = `["https://old.example/cb"]`
	if c := a.CheckApp(ctx, testAppID); c.Result != CheckProblems || !strings.Contains(c.Message, "https://wfeb.example/enablebanking/auth_callback") ||
		!strings.Contains(lastError(), "not registered") {
		t.Fatalf("redirect: %+v", c)
	}
	status = 401
	if c := a.CheckApp(ctx, testAppID); c.Result != CheckRejected || !strings.Contains(lastError(), "rejected") {
		t.Fatalf("rejected: %+v", c)
	}
	status = 503
	if c := a.CheckApp(ctx, testAppID); c.Result != CheckUnreachable {
		t.Fatalf("outage: %+v", c)
	}
	if c := a.CheckApp(ctx, "0b7e2d3e-0000-4000-8000-000000000009"); c.Result != CheckUnreachable || !strings.Contains(c.Message, "no usable private key") {
		t.Fatalf("unknown app: %+v", c)
	}
}
