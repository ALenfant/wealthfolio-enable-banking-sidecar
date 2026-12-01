package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ALenfant/wealthfolio-enable-banking-sidecar/internal/store/db"
)

func TestSettingsRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, err := OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	q := s.Q
	if err := q.SetSetting(ctx, db.SetSettingParams{Key: "sync.overscan_days", Value: "5", UpdatedAt: "t1"}); err != nil {
		t.Fatal(err)
	}
	if err := q.SetSetting(ctx, db.SetSettingParams{Key: "sync.overscan_days", Value: "7", UpdatedAt: "t2"}); err != nil {
		t.Fatal(err)
	}
	if err := q.SetSetting(ctx, db.SetSettingParams{Key: "log.level", Value: `"debug"`, UpdatedAt: "t2"}); err != nil {
		t.Fatal(err)
	}
	rows, err := q.ListSettings(ctx)
	if err != nil || len(rows) != 2 || rows[0].Key != "log.level" || rows[1].Value != "7" {
		t.Fatalf("settings = %+v, %v", rows, err)
	}
	if err := q.DeleteSetting(ctx, "log.level"); err != nil {
		t.Fatal(err)
	}
	if rows, _ := q.ListSettings(ctx); len(rows) != 1 {
		t.Fatalf("after delete: %+v", rows)
	}
}

func TestEBAppKeys(t *testing.T) {
	ctx := context.Background()
	s, err := OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	q := s.Q
	pem := "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"
	if err := q.InsertEBApp(ctx, db.InsertEBAppParams{AppID: "app-1", Owner: "Me", PrivateKeyPem: &pem, CreatedAt: Str("t")}); err != nil {
		t.Fatal(err)
	}
	if err := q.InsertEBApp(ctx, db.InsertEBAppParams{AppID: "app-1", Owner: "Other", PrivateKeyPem: &pem}); err == nil {
		t.Fatal("duplicate app id accepted")
	}
	apps, err := q.ListEBApps(ctx)
	if err != nil || len(apps) != 1 || apps[0].Owner != "Me" || !apps[0].HasKey {
		t.Fatalf("apps = %+v, %v", apps, err)
	}
	got, err := q.GetEBAppKey(ctx, "app-1")
	if err != nil || got == nil || *got != pem {
		t.Fatalf("key = %v, %v", got, err)
	}
	other := "-----BEGIN PRIVATE KEY-----\nBBBB\n-----END PRIVATE KEY-----\n"
	if err := q.SetEBAppKey(ctx, db.SetEBAppKeyParams{PrivateKeyPem: &other, AppID: "app-1"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := q.GetEBAppKey(ctx, "app-1"); *got != other {
		t.Fatal("key not replaced")
	}

	if err := q.UpsertSession(ctx, db.UpsertSessionParams{SessionID: "s1", AppID: "app-1", AspspName: "Bank A", AspspCountry: "FI",
		Status: "AUTHORIZED", ValidUntil: "2099-01-01T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	if n, err := q.CountActiveSessionsForApp(ctx, "app-1"); err != nil || n != 1 {
		t.Fatalf("active sessions = %d, %v", n, err)
	}
	if err := q.DeleteEBApp(ctx, "app-1"); err != nil {
		t.Fatal(err)
	}
	if apps, _ := q.ListEBApps(ctx); len(apps) != 0 {
		t.Fatalf("after delete: %+v", apps)
	}
}

func TestProfilePasswords(t *testing.T) {
	ctx := context.Background()
	s, err := OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	q := s.Q
	for _, p := range []db.SetProfilePasswordParams{{ProfileName: "B", Password: "pw-b", UpdatedAt: "t"}, {ProfileName: "A", Password: "pw-a", UpdatedAt: "t"},
		{ProfileName: "A", Password: "pw-a2", UpdatedAt: "t"}} {
		if err := q.SetProfilePassword(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	names, err := q.ListProfilePasswordNames(ctx)
	if err != nil || len(names) != 2 || names[0] != "A" {
		t.Fatalf("names = %v, %v", names, err)
	}
	all, _ := q.ListProfilePasswords(ctx)
	if len(all) != 2 || all[0].Password != "pw-a2" {
		t.Fatalf("passwords = %+v", all)
	}
	if err := q.DeleteProfilePassword(ctx, "A"); err != nil {
		t.Fatal(err)
	}
	if names, _ := q.ListProfilePasswordNames(ctx); len(names) != 1 {
		t.Fatalf("after delete: %v", names)
	}
}

// The database holds private keys: its file and SQLite's side files must be
// readable by the owner only.
func TestDatabaseFilesAreOwnerOnly(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Q.SetSetting(ctx, db.SetSettingParams{Key: "k", Value: "1", UpdatedAt: "t"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{FileName, FileName + "-wal", FileName + "-shm"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s mode = %o, want 600", name, perm)
		}
	}
}

func TestOwnerIsUnique(t *testing.T) {
	ctx := context.Background()
	s, err := OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Q.InsertEBApp(ctx, db.InsertEBAppParams{AppID: "app-1", Owner: "Me"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Q.InsertEBApp(ctx, db.InsertEBAppParams{AppID: "app-2", Owner: "me"}); err == nil {
		t.Fatal("second application for the same owner accepted")
	}
}
