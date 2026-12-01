package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

func newPEM(t *testing.T) string {
	t.Helper()
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKCS8PrivateKey(k)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// pemBody returns a recognisable part of a key's base64 body.
func pemBody(key string) string { return strings.Split(key, "\n")[2] }

// fakeEBApp serves GET /application for the applications added in a test.
type fakeEBApp struct {
	status    int
	redirects string
}

func (f *fakeEBApp) start(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/application" {
			http.NotFound(w, r)
			return
		}
		if f.status != 0 && f.status != 200 {
			w.WriteHeader(f.status)
			fmt.Fprint(w, `{"error":"UNAUTHORIZED","message":"bad jwt"}`)
			return
		}
		fmt.Fprintf(w, `{"name":"Home app","environment":"PRODUCTION","active":true,"redirect_urls":%s}`, f.redirects)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// postMultipart posts fields and an optional file as multipart/form-data.
func (e *testEnv) postMultipart(t *testing.T, path string, fields map[string]string, fileField, fileContent string) (*http.Response, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		_ = mw.WriteField(k, v)
	}
	if fileField != "" {
		fw, _ := mw.CreateFormFile(fileField, "key.pem")
		_, _ = io.WriteString(fw, fileContent)
	}
	mw.Close()
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

const otherAppID = "0b7e2d3e-0000-4000-8000-000000000002"

func TestAccountHoldersList(t *testing.T) {
	e := newEnv(t)
	fake := &fakeEBApp{redirects: `["https://wfeb.example/enablebanking/auth_callback"]`}
	e.app.EBBaseURL = fake.start(t)
	key := newPEM(t)
	if err := e.app.AddApp(context.Background(), "Partner", otherAppID, key); err != nil {
		t.Fatal(err)
	}
	if err := e.app.Store.Q.InsertEBApp(context.Background(), db.InsertEBAppParams{AppID: appID, Owner: "Me"}); err != nil {
		t.Fatal(err)
	}
	e.login(t)
	_, body := e.get(t, "/settings")
	sec := section(t, body, "apps")
	for _, want := range []string{"Partner", otherAppID, "Me", `<span class="badge err">key missing</span>`, `href="/setup/app"`} {
		if !strings.Contains(sec, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(body, pemBody(key)) {
		t.Fatal("a private key is shown")
	}

	resp, _ := e.post(t, "/settings/apps/"+otherAppID+"/check", nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("check: %d", resp.StatusCode)
	}
	_, body = e.get(t, "/settings")
	if sec := section(t, body, "apps"); !strings.Contains(sec, "Home app") || !strings.Contains(sec, `<span class="badge ok">OK</span>`) {
		t.Errorf("check result not shown:\n%s", sec)
	}
}

func TestReplaceKey(t *testing.T) {
	e := newEnv(t)
	e.app.EBBaseURL = (&fakeEBApp{redirects: `[]`}).start(t)
	if err := e.app.AddApp(context.Background(), "Partner", otherAppID, newPEM(t)); err != nil {
		t.Fatal(err)
	}
	e.login(t)
	before, _ := e.app.EB.Get(otherAppID)
	key := newPEM(t)
	resp, _ := e.postMultipart(t, "/settings/apps/"+otherAppID+"/key", nil, "private_key_file", key)
	if loc, _ := url.Parse(resp.Header.Get("Location")); resp.StatusCode != http.StatusSeeOther || loc.Query().Get("msg") != "Key replaced." {
		t.Fatalf("replace: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if after, _ := e.app.EB.Get(otherAppID); after == before {
		t.Fatal("client not rebuilt")
	}
	bad := "-----BEGIN PRIVATE KEY-----\nbad-key-body-xyz\n-----END PRIVATE KEY-----\n"
	resp, body := e.postMultipart(t, "/settings/apps/"+otherAppID+"/key", map[string]string{"private_key": bad}, "", "")
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(section(t, body, "apps"), "not a private key in PEM format") ||
		strings.Contains(body, "bad-key-body-xyz") {
		t.Fatalf("bad key: %d", resp.StatusCode)
	}
}

func TestRemoveAccountHolder(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := e.app.AddApp(ctx, "Partner", otherAppID, newPEM(t)); err != nil {
		t.Fatal(err)
	}
	if err := e.app.Store.Q.UpsertSession(ctx, db.UpsertSessionParams{SessionID: "s9", AppID: otherAppID, AspspName: "Bank Z", AspspCountry: "FI",
		Status: "AUTHORIZED", ValidUntil: "2099-01-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	e.login(t)
	_, body := e.get(t, "/settings")
	if f := formAround(t, section(t, body, "apps"), ">Remove<"); !strings.Contains(f, "data-confirm=") {
		t.Errorf("remove asks no confirmation: %s", f)
	}
	resp, body := e.post(t, "/settings/apps/"+otherAppID+"/remove", nil)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(section(t, body, "apps"), "Disconnect its bank connections first") ||
		!strings.Contains(section(t, body, "apps"), "Bank Z") {
		t.Fatalf("in use: %d", resp.StatusCode)
	}
	_ = e.app.Store.Q.SetSessionStatus(ctx, db.SetSessionStatusParams{Status: "CLOSED", SessionID: "s9"})
	if resp, _ := e.post(t, "/settings/apps/"+otherAppID+"/remove", nil); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("remove: %d", resp.StatusCode)
	}
	if _, ok := e.app.EB.Get(otherAppID); ok {
		t.Fatal("still in use")
	}
}
