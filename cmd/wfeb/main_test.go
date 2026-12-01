package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/syncer"
)

func TestVersion(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"version"}, nil, &out, &errb); code != exitOK {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if !strings.HasPrefix(out.String(), "wfeb ") {
		t.Fatalf("unexpected output %q", out.String())
	}
}

// testEnv writes a Wealthfolio password file and returns a deployment
// environment using a temporary data dir.
func testEnv(t *testing.T) (env []string, dir string) {
	t.Helper()
	dir = t.TempDir()
	pw := filepath.Join(dir, "wf_password")
	if err := os.WriteFile(pw, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return []string{"WFEB_PUBLIC_BASE_URL=https://wfeb.example", "WFEB_WEALTHFOLIO_BASE_URL=http://wealthfolio:8088",
		"WFEB_WEALTHFOLIO_PASSWORD_FILE=" + pw, "WFEB_DATA_DIR=" + filepath.Join(dir, "data")}, dir
}

// seedApp stores an Enable Banking application with a fresh key.
func seedApp(t *testing.T, dataDir string) {
	t.Helper()
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKCS8PrivateKey(k)
	key := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	st, err := store.Open(context.Background(), dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Q.InsertEBApp(context.Background(), db.InsertEBAppParams{AppID: "6f1c2d3e-0000-4000-8000-000000000001", Owner: "Me", PrivateKeyPem: &key}); err != nil {
		t.Fatal(err)
	}
}

func TestCheckConfig(t *testing.T) {
	env, dir := testEnv(t)
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"check-config"}, env, &out, &errb); code != exitOK {
		t.Fatalf("exit %d: %s", code, errb.String())
	}

	// Missing secret file → config exit code.
	errb.Reset()
	bad := append(env, "WFEB_WEALTHFOLIO_PASSWORD_FILE="+filepath.Join(dir, "missing"))
	if code := run(context.Background(), []string{"check-config"}, bad, &out, &errb); code != exitConfig {
		t.Fatalf("expected exit %d, got %d", exitConfig, code)
	}
	if !strings.Contains(errb.String(), "wealthfolio.password_file") {
		t.Fatalf("unexpected stderr %q", errb.String())
	}
}

func TestConfigFileFlagRefused(t *testing.T) {
	env, _ := testEnv(t)
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"check-config", "-config", "x.yaml"}, env, &out, &errb); code != exitConfig ||
		!strings.Contains(errb.String(), "configuration files are no longer read") {
		t.Fatalf("exit %d: %q", code, errb.String())
	}
}

func TestUnknownCommand(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"bogus"}, nil, &out, &errb); code != exitConfig {
		t.Fatalf("exit %d", code)
	}
}

func TestHealthcheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"healthcheck"}, []string{"WFEB_LISTEN=" + addr}, &out, &errb); code != exitOK {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	srv.Close()
	if code := run(context.Background(), []string{"healthcheck"}, []string{"WFEB_LISTEN=" + addr}, &out, &errb); code == exitOK {
		t.Fatal("expected failure when the server is down")
	}
}

func TestPreviewHint(t *testing.T) {
	rep := &syncer.Report{Status: syncer.StatusOK, Accounts: []syncer.AccountReport{
		{BankAccountID: 3, Status: syncer.StatusSkipped, Reason: "preview_required"}, {BankAccountID: 4, Status: syncer.StatusOK}}}
	hint, code := previewHint(rep)
	if code != exitError || !strings.Contains(hint, "-no-preview") || !strings.Contains(hint, "3") {
		t.Fatalf("hint %q code %d", hint, code)
	}
	if _, code := previewHint(&syncer.Report{Status: syncer.StatusOK}); code != exitOK {
		t.Fatal("no hint expected")
	}
}

func TestUndoNeedsAccount(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"undo"}, nil, &out, &errb); code != exitConfig || !strings.Contains(errb.String(), "-account") {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
}

func TestUndoReport(t *testing.T) {
	dry := undoReport(&syncer.UndoResult{Delete: 12, KeptEdited: 2, From: "2026-10-01", To: "2026-11-18"}, false)
	for _, want := range []string{"12", "2026-10-01", "2026-11-18", "2 you edited", "-yes"} {
		if !strings.Contains(dry, want) {
			t.Errorf("dry run report misses %q: %s", want, dry)
		}
	}
	if done := undoReport(&syncer.UndoResult{Delete: 12, Deleted: 12}, true); !strings.Contains(done, "deleted 12") {
		t.Errorf("report %q", done)
	}
}

func TestCheckConfigOnline(t *testing.T) {
	env, dir := testEnv(t)
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"check-config", "-online"}, env, &out, &errb); code != exitOK ||
		!strings.Contains(out.String(), "No Enable Banking application yet") {
		t.Fatalf("no apps: exit %d: %q %q", code, out.String(), errb.String())
	}
	seedApp(t, filepath.Join(dir, "data"))
	cfg := env
	redirects := `["https://wfeb.example/enablebanking/auth_callback"]`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/application" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"name":"Home","environment":"SANDBOX","active":true,"redirect_urls":%s}`, redirects)
	}))
	defer srv.Close()
	ebBaseURL = srv.URL
	defer func() { ebBaseURL = "" }()

	out.Reset()
	errb.Reset()
	if code := run(context.Background(), []string{"check-config", "-online"}, cfg, &out, &errb); code != exitOK ||
		!strings.Contains(out.String(), "Home") || !strings.Contains(out.String(), "SANDBOX") {
		t.Fatalf("exit %d: %q %q", code, out.String(), errb.String())
	}
	redirects = `["https://old.example/enablebanking/auth_callback"]`
	out.Reset()
	errb.Reset()
	if code := run(context.Background(), []string{"check-config", "-online"}, cfg, &out, &errb); code != exitConfig ||
		!strings.Contains(errb.String(), "https://wfeb.example/enablebanking/auth_callback") {
		t.Fatalf("unregistered redirect accepted: exit %d, %q", code, errb.String())
	}
	// A rejected key or app id is a configuration error.
	status := 0
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, `{"error":"UNAUTHORIZED","message":"bad jwt"}`)
	}))
	defer srv2.Close()
	ebBaseURL = srv2.URL
	for _, st := range []int{401, 403} {
		status = st
		out.Reset()
		errb.Reset()
		if code := run(context.Background(), []string{"check-config", "-online"}, cfg, &out, &errb); code != exitConfig {
			t.Fatalf("HTTP %d accepted: exit %d, %q", st, code, errb.String())
		}
	}
	// A bank-side outage is only a warning.
	status = 503
	errb.Reset()
	if code := run(context.Background(), []string{"check-config", "-online"}, cfg, &out, &errb); code != exitOK {
		t.Fatalf("HTTP 503: exit %d, %q", code, errb.String())
	}
	ebBaseURL = srv.URL
	// A network failure is only a warning: the configuration may still be right.
	srv.Close()
	out.Reset()
	errb.Reset()
	if code := run(context.Background(), []string{"check-config", "-online"}, cfg, &out, &errb); code != exitOK ||
		!strings.Contains(errb.String(), "could not check") {
		t.Fatalf("network failure: exit %d, %q", code, errb.String())
	}
}

func TestSyncRunsFromTheEnvironmentOnly(t *testing.T) {
	wfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "wf_session", Value: "s"})
			fmt.Fprint(w, `{"authenticated":true}`)
		case "/api/v1/app/info":
			fmt.Fprint(w, `{"version":"3.13.1"}`)
		case "/api/v1/profiles/get_profile_state":
			fmt.Fprint(w, `{"profiles":[]}`)
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
	defer wfSrv.Close()
	env, dir := testEnv(t)
	env = append(env, "WFEB_WEALTHFOLIO_BASE_URL="+wfSrv.URL)
	seedApp(t, filepath.Join(dir, "data"))
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"sync"}, env, &out, &errb); code != exitOK {
		t.Fatalf("exit %d: %s %s", code, out.String(), errb.String())
	}
}
