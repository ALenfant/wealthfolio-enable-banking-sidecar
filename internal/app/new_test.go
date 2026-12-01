package app

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/config"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store"
	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

const testAppID = "6f1c2d3e-0000-4000-8000-000000000001"

func testPEM(t *testing.T) string {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(k)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// testConfig returns a deployment configuration using a temporary data dir.
func testConfig(t *testing.T, extra ...string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	pw := filepath.Join(dir, "wf_password")
	if err := os.WriteFile(pw, []byte("pw\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(append([]string{"WFEB_PUBLIC_BASE_URL=https://wfeb.example", "WFEB_WEALTHFOLIO_BASE_URL=http://wf.invalid:8088",
		"WFEB_WEALTHFOLIO_PASSWORD_FILE=" + pw, "WFEB_DATA_DIR=" + filepath.Join(dir, "data")}, extra...))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// seedApp stores an application before the app starts.
func seedApp(t *testing.T, cfg *config.Config, appID, owner string, key *string) {
	t.Helper()
	st, err := store.Open(context.Background(), cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Q.InsertEBApp(context.Background(), db.InsertEBAppParams{AppID: appID, Owner: owner, PrivateKeyPem: key}); err != nil {
		t.Fatal(err)
	}
}

func TestNewWithoutApplications(t *testing.T) {
	a, err := New(context.Background(), testConfig(t), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if a.EB.Len() != 0 {
		t.Fatalf("clients = %v", a.EB.IDs())
	}
}

func TestNewLoadsApplicationsFromTheDatabase(t *testing.T) {
	cfg := testConfig(t)
	key := testPEM(t)
	seedApp(t, cfg, testAppID, "Me", &key)
	seedApp(t, cfg, "0b7e2d3e-0000-4000-8000-000000000002", "Partner", nil)
	bad := "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"
	seedApp(t, cfg, "1c8f2d3e-0000-4000-8000-000000000003", "Other", &bad)

	a, err := New(context.Background(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, ok := a.EB.Get(testAppID); !ok || a.EB.Owner(testAppID) != "Me" || a.EB.Len() != 1 {
		t.Fatalf("clients = %v", a.EB.Owners())
	}
	apps, _ := a.Store.Q.ListEBApps(context.Background())
	for _, row := range apps {
		if row.Owner == "Other" && (row.LastError == nil || *row.LastError == "") {
			t.Errorf("unreadable key not reported: %+v", row)
		}
	}
}

func TestLoggerLevelChangesLive(t *testing.T) {
	cfg := testConfig(t)
	log, level := NewLogger(cfg.Log)
	if log.Enabled(context.Background(), slog.LevelDebug) {
		t.Fatal("debug enabled at info")
	}
	level.Set(slog.LevelDebug)
	if !log.Enabled(context.Background(), slog.LevelDebug) {
		t.Fatal("debug still disabled")
	}
}
