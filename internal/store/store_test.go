package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestUsersAndSessions(t *testing.T) {
	s := openTest(t)
	u, err := s.CreateUser("Alice@Example.com", "correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateUser("alice@example.com", "another pass"); !errors.Is(err, ErrEmailTaken) {
		t.Errorf("duplicate email (case-insensitive): err = %v", err)
	}
	if _, err := s.CreateUser("bob@example.com", "short"); err == nil {
		t.Error("short password accepted")
	}
	if _, err := s.Authenticate("alice@example.com", "wrong password"); !errors.Is(err, ErrBadLogin) {
		t.Errorf("wrong password: err = %v", err)
	}
	if _, err := s.Authenticate("nobody@example.com", "whatever1"); !errors.Is(err, ErrBadLogin) {
		t.Errorf("unknown email: err = %v", err)
	}
	got, err := s.Authenticate("ALICE@example.com", "correct horse")
	if err != nil || got.ID != u.ID {
		t.Fatalf("login: %+v %v", got, err)
	}

	token, err := s.CreateSession(u.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if su, err := s.SessionUser(token); err != nil || su.ID != u.ID {
		t.Errorf("session user = %+v, %v", su, err)
	}
	_ = s.DeleteSession(token)
	if _, err := s.SessionUser(token); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted session still valid: %v", err)
	}
	expired, _ := s.CreateSession(u.ID, -time.Second)
	if _, err := s.SessionUser(expired); !errors.Is(err, ErrNotFound) {
		t.Errorf("expired session still valid: %v", err)
	}
}

func TestWalletUsers(t *testing.T) {
	s := openTest(t)
	addr := "0xAbCdEf0000000000000000000000000000000001"
	if _, err := s.WalletUser(addr); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown wallet: %v", err)
	}
	u, err := s.CreateWalletUser(addr)
	if err != nil || u.WalletAddress != strings.ToLower(addr) || u.Email != "" {
		t.Fatalf("create = %+v, %v", u, err)
	}
	if _, err := s.CreateWalletUser(strings.ToLower(addr)); !errors.Is(err, ErrWalletTaken) {
		t.Errorf("duplicate wallet (case-insensitive): %v", err)
	}
	got, err := s.WalletUser(addr)
	if err != nil || got.ID != u.ID {
		t.Errorf("lookup = %+v, %v", got, err)
	}
	token, _ := s.CreateSession(u.ID, time.Hour)
	if su, err := s.SessionUser(token); err != nil || su.WalletAddress != u.WalletAddress {
		t.Errorf("session user = %+v, %v", su, err)
	}
	// A wallet-only account has no password, so email login can never match it.
	if _, err := s.Authenticate("", ""); !errors.Is(err, ErrBadLogin) {
		t.Errorf("empty login: %v", err)
	}
}

// TestMigrateFromEmailOnlySchema opens a database created before wallet
// sign-in (as on an already-deployed server) and checks nothing is lost.
func TestMigrateFromEmailOnlySchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := bcrypt.GenerateFromPassword([]byte("old-password"), bcrypt.MinCost)
	for _, stmt := range []string{
		`CREATE TABLE users (id INTEGER PRIMARY KEY, email TEXT NOT NULL UNIQUE COLLATE NOCASE, password_hash BLOB NOT NULL, created_at INTEGER NOT NULL)`,
		`CREATE TABLE sessions (token_hash BLOB PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, expires_at INTEGER NOT NULL)`,
		`CREATE TABLE api_keys (id INTEGER PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, name TEXT NOT NULL, prefix TEXT NOT NULL, key_hash BLOB NOT NULL UNIQUE, created_at INTEGER NOT NULL, last_used_at INTEGER)`,
	} {
		if _, err := old.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := old.Exec(`INSERT INTO users (id, email, password_hash, created_at) VALUES (7, 'old@x.io', ?, 1)`, pw); err != nil {
		t.Fatal(err)
	}
	old.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatalf("open old database: %v", err)
	}
	defer s.Close()
	u, err := s.Authenticate("old@x.io", "old-password")
	if err != nil || u.ID != 7 {
		t.Fatalf("existing user after migration: %+v, %v", u, err)
	}
	token, err := s.CreateSession(u.ID, time.Hour) // foreign key still points at users
	if err != nil {
		t.Fatal(err)
	}
	if su, err := s.SessionUser(token); err != nil || su.Email != "old@x.io" {
		t.Errorf("session after migration: %+v, %v", su, err)
	}
	if _, err := s.CreateWalletUser("0x0000000000000000000000000000000000000abc"); err != nil {
		t.Errorf("wallet user after migration: %v", err)
	}
	// Opening again must not migrate twice.
	s.Close()
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	s2.Close()
}

func TestAPIKeys(t *testing.T) {
	s := openTest(t)
	alice, _ := s.CreateUser("alice@example.com", "password1")
	bob, _ := s.CreateUser("bob@example.com", "password2")

	k, secret, err := s.CreateAPIKey(alice.ID, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(secret, k.Prefix) || len(secret) < 40 {
		t.Errorf("secret %q / prefix %q", secret, k.Prefix)
	}
	if owner, err := s.APIKeyUser(secret); err != nil || owner != alice.ID {
		t.Errorf("key owner = %d, %v", owner, err)
	}
	keys, _ := s.ListAPIKeys(alice.ID)
	if len(keys) != 1 || keys[0].LastUsedAt == nil {
		t.Errorf("keys = %+v (last_used_at should be set)", keys)
	}
	if err := s.DeleteAPIKey(bob.ID, k.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob deleted alice's key: %v", err)
	}
	if err := s.DeleteAPIKey(alice.ID, k.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.APIKeyUser(secret); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted key still works: %v", err)
	}
}

func TestUsage(t *testing.T) {
	s := openTest(t)
	start := time.Now().Add(-10 * time.Minute)
	_ = s.StartSandbox("sb1", 7, "base", start)
	_ = s.EndSandbox("sb1", "killed", start.Add(4*time.Minute))
	_ = s.EndSandbox("sb1", "timeout", start.Add(9*time.Minute)) // no-op: already ended
	_ = s.StartSandbox("sb2", 7, "code-interpreter", time.Now().Add(-time.Minute))
	_ = s.StartSandbox("other", 8, "base", start)

	u, err := s.Usage(7, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if u.Sandboxes != 2 || u.SandboxMinutes < 4.9 || u.SandboxMinutes > 5.2 {
		t.Errorf("usage = %d sandboxes, %.2f minutes; want 2 and ~5", u.Sandboxes, u.SandboxMinutes)
	}
	if len(u.Recent) != 2 || u.Recent[0].SandboxID != "sb2" || u.Recent[1].EndReason != "killed" {
		t.Errorf("recent = %+v", u.Recent)
	}

	_ = s.EndAllOpen("restart", time.Now())
	u, _ = s.Usage(7, time.Now().Add(-time.Hour))
	if u.Recent[0].EndedAt == nil || u.Recent[0].EndReason != "restart" {
		t.Errorf("open session not closed on restart: %+v", u.Recent[0])
	}
}
