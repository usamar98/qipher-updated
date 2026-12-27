// Package store persists web-app state in SQLite: users, login sessions, API
// keys and sandbox usage. Secrets are never stored: passwords are bcrypt
// hashes, and session tokens and API keys are SHA-256 hashes.
package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

var (
	ErrNotFound    = errors.New("not found")
	ErrEmailTaken  = errors.New("email is already registered")
	ErrWalletTaken = errors.New("wallet is already registered")
	ErrBadLogin    = errors.New("invalid email or password")
)

// MinPasswordLen is the shortest accepted password.
const MinPasswordLen = 8

const schema = `
CREATE TABLE IF NOT EXISTS users (
	id             INTEGER PRIMARY KEY,
	email          TEXT    UNIQUE COLLATE NOCASE,
	password_hash  BLOB,
	wallet_address TEXT    UNIQUE,
	created_at     INTEGER NOT NULL,
	CHECK (email IS NOT NULL OR wallet_address IS NOT NULL)
);
CREATE TABLE IF NOT EXISTS sessions (
	token_hash BLOB    PRIMARY KEY,
	user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS api_keys (
	id           INTEGER PRIMARY KEY,
	user_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name         TEXT    NOT NULL,
	prefix       TEXT    NOT NULL,
	key_hash     BLOB    NOT NULL UNIQUE,
	created_at   INTEGER NOT NULL,
	last_used_at INTEGER
);
CREATE TABLE IF NOT EXISTS sandbox_sessions (
	sandbox_id TEXT    PRIMARY KEY,
	user_id    INTEGER NOT NULL,
	template   TEXT    NOT NULL,
	started_at INTEGER NOT NULL,
	ended_at   INTEGER,
	end_reason TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS sandbox_sessions_user ON sandbox_sessions (user_id, started_at);
`

// Store is a SQLite-backed store. It is safe for concurrent use.
type Store struct{ db *sql.DB }

// User is an account. It has an email (password login), a wallet address
// (MetaMask login), or both.
type User struct {
	ID            int64     `json:"id"`
	Email         string    `json:"email"`
	WalletAddress string    `json:"wallet_address,omitempty"` // lowercase 0x…
	CreatedAt     time.Time `json:"created_at"`
}

const userColumns = `id, email, wallet_address, created_at`

type scanner interface{ Scan(dest ...any) error }

func scanUser(row scanner) (User, error) {
	var u User
	var email, wallet sql.NullString
	var created int64
	if err := row.Scan(&u.ID, &email, &wallet, &created); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return User{}, ErrNotFound
		}
		return User{}, err
	}
	u.Email, u.WalletAddress, u.CreatedAt = email.String, wallet.String, fromMS(created)
	return u, nil
}

type APIKey struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"` // first characters, to recognise a key
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
}

type SandboxSession struct {
	SandboxID string     `json:"sandbox_id"`
	Template  string     `json:"template"`
	StartedAt time.Time  `json:"started_at"`
	EndedAt   *time.Time `json:"ended_at"`
	EndReason string     `json:"end_reason"`
}

type Usage struct {
	Sandboxes      int              `json:"sandboxes"`
	SandboxMinutes float64          `json:"sandbox_minutes"`
	Recent         []SandboxSession `json:"recent"`
}

// Open opens (creating if needed) the database at path.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite allows one writer; serialize in-process
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: migrate %s: %w", path, err)
	}
	if err := addWalletColumn(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: migrate %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

// addWalletColumn upgrades a users table from before wallet sign-in. Email and
// password become optional, which SQLite cannot change in place, so the table
// is rebuilt in one transaction with every existing row kept.
func addWalletColumn(db *sql.DB) error {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('users') WHERE name = 'wallet_address'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	// Foreign keys must be off while the referenced table is swapped; the
	// pragma cannot change inside a transaction. One pooled connection makes
	// these all run on the same connection.
	if _, err := db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		return err
	}
	defer db.Exec(`PRAGMA foreign_keys = ON`)
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		`CREATE TABLE users_new (
			id             INTEGER PRIMARY KEY,
			email          TEXT    UNIQUE COLLATE NOCASE,
			password_hash  BLOB,
			wallet_address TEXT    UNIQUE,
			created_at     INTEGER NOT NULL,
			CHECK (email IS NOT NULL OR wallet_address IS NOT NULL)
		)`,
		`INSERT INTO users_new (id, email, password_hash, created_at) SELECT id, email, password_hash, created_at FROM users`,
		`DROP TABLE users`,
		`ALTER TABLE users_new RENAME TO users`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) Close() error { return s.db.Close() }

func ms(t time.Time) int64 { return t.UnixMilli() }

func fromMS(v int64) time.Time { return time.UnixMilli(v).UTC() }

func fromNullMS(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := fromMS(v.Int64)
	return &t
}

func hash(secret string) []byte {
	h := sha256.Sum256([]byte(secret))
	return h[:]
}

func randomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// CreateUser registers a user. The email is case-insensitive.
func (s *Store) CreateUser(email, password string) (User, error) {
	email = strings.TrimSpace(email)
	if !strings.Contains(email, "@") || len(email) > 254 {
		return User{}, errors.New("a valid email is required")
	}
	if len(password) < MinPasswordLen || len(password) > 72 {
		return User{}, fmt.Errorf("password must be %d to 72 characters", MinPasswordLen)
	}
	pw, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return User{}, err
	}
	now := time.Now()
	res, err := s.db.Exec(`INSERT INTO users (email, password_hash, created_at) VALUES (?, ?, ?)`, email, pw, ms(now))
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return User{}, ErrEmailTaken
		}
		return User{}, err
	}
	id, _ := res.LastInsertId()
	return User{ID: id, Email: email, CreatedAt: fromMS(ms(now))}, nil
}

// dummyHash keeps login timing the same whether or not the email exists.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("timing-equalizer"), bcrypt.DefaultCost)

// Authenticate checks an email and password.
func (s *Store) Authenticate(email, password string) (User, error) {
	var u User
	var pw []byte
	var wallet sql.NullString
	var created int64
	err := s.db.QueryRow(`SELECT id, email, wallet_address, password_hash, created_at FROM users WHERE email = ?`,
		strings.TrimSpace(email)).Scan(&u.ID, &u.Email, &wallet, &pw, &created)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && pw == nil) {
		_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(password))
		return User{}, ErrBadLogin
	}
	if err != nil {
		return User{}, err
	}
	if bcrypt.CompareHashAndPassword(pw, []byte(password)) != nil {
		return User{}, ErrBadLogin
	}
	u.WalletAddress, u.CreatedAt = wallet.String, fromMS(created)
	return u, nil
}

// CreateSession starts a login session and returns its secret token.
func (s *Store) CreateSession(userID int64, ttl time.Duration) (string, error) {
	token := randomToken(32)
	_, err := s.db.Exec(`INSERT INTO sessions (token_hash, user_id, expires_at) VALUES (?, ?, ?)`,
		hash(token), userID, ms(time.Now().Add(ttl)))
	if err != nil {
		return "", err
	}
	// Opportunistic cleanup of expired sessions.
	_, _ = s.db.Exec(`DELETE FROM sessions WHERE expires_at < ?`, ms(time.Now()))
	return token, nil
}

// SessionUser returns the user of a valid, unexpired session.
func (s *Store) SessionUser(token string) (User, error) {
	return scanUser(s.db.QueryRow(`SELECT u.id, u.email, u.wallet_address, u.created_at
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ? AND s.expires_at > ?`, hash(token), ms(time.Now())))
}

// WalletUser returns the user that owns a wallet address.
func (s *Store) WalletUser(address string) (User, error) {
	return scanUser(s.db.QueryRow(`SELECT `+userColumns+` FROM users WHERE wallet_address = ?`, strings.ToLower(address)))
}

// CreateWalletUser registers a wallet-only user (no email, no password).
func (s *Store) CreateWalletUser(address string) (User, error) {
	address = strings.ToLower(address)
	now := time.Now()
	res, err := s.db.Exec(`INSERT INTO users (wallet_address, created_at) VALUES (?, ?)`, address, ms(now))
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return User{}, ErrWalletTaken
		}
		return User{}, err
	}
	id, _ := res.LastInsertId()
	return User{ID: id, WalletAddress: address, CreatedAt: fromMS(ms(now))}, nil
}

func (s *Store) DeleteSession(token string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE token_hash = ?`, hash(token))
	return err
}

// CreateAPIKey creates a key for a user and returns it with the secret,
// which is shown to the user once and never stored.
func (s *Store) CreateAPIKey(userID int64, name string) (APIKey, string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "default"
	}
	if len(name) > 64 {
		return APIKey{}, "", errors.New("name must be at most 64 characters")
	}
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	secret := "sk_" + hex.EncodeToString(b)
	k := APIKey{Name: name, Prefix: secret[:11], CreatedAt: fromMS(ms(time.Now()))}
	res, err := s.db.Exec(`INSERT INTO api_keys (user_id, name, prefix, key_hash, created_at) VALUES (?, ?, ?, ?, ?)`,
		userID, k.Name, k.Prefix, hash(secret), ms(k.CreatedAt))
	if err != nil {
		return APIKey{}, "", err
	}
	k.ID, _ = res.LastInsertId()
	return k, secret, nil
}

func (s *Store) ListAPIKeys(userID int64) ([]APIKey, error) {
	rows, err := s.db.Query(`SELECT id, name, prefix, created_at, last_used_at FROM api_keys
		WHERE user_id = ? ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []APIKey{}
	for rows.Next() {
		var k APIKey
		var created int64
		var last sql.NullInt64
		if err := rows.Scan(&k.ID, &k.Name, &k.Prefix, &created, &last); err != nil {
			return nil, err
		}
		k.CreatedAt, k.LastUsedAt = fromMS(created), fromNullMS(last)
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

func (s *Store) DeleteAPIKey(userID, keyID int64) error {
	res, err := s.db.Exec(`DELETE FROM api_keys WHERE id = ? AND user_id = ?`, keyID, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// APIKeyUser returns the owner of an API key and records its use.
func (s *Store) APIKeyUser(secret string) (int64, error) {
	var userID int64
	err := s.db.QueryRow(`UPDATE api_keys SET last_used_at = ? WHERE key_hash = ? RETURNING user_id`,
		ms(time.Now()), hash(secret)).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return userID, err
}

// StartSandbox records a sandbox start for usage reporting.
func (s *Store) StartSandbox(sandboxID string, userID int64, template string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO sandbox_sessions (sandbox_id, user_id, template, started_at) VALUES (?, ?, ?, ?)`,
		sandboxID, userID, template, ms(at))
	return err
}

// EndSandbox records why and when a sandbox ended. Ending twice is a no-op.
func (s *Store) EndSandbox(sandboxID, reason string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE sandbox_sessions SET ended_at = ?, end_reason = ? WHERE sandbox_id = ? AND ended_at IS NULL`,
		ms(at), reason, sandboxID)
	return err
}

// EndAllOpen closes sessions left open by a previous run (whose sandboxes
// were destroyed at startup).
func (s *Store) EndAllOpen(reason string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE sandbox_sessions SET ended_at = ?, end_reason = ? WHERE ended_at IS NULL`, ms(at), reason)
	return err
}

// Usage summarizes a user's sandboxes started since the given time.
func (s *Store) Usage(userID int64, since time.Time) (Usage, error) {
	now := ms(time.Now())
	var u Usage
	var totalMS sql.NullInt64
	err := s.db.QueryRow(`SELECT COUNT(*), SUM(COALESCE(ended_at, ?) - started_at) FROM sandbox_sessions
		WHERE user_id = ? AND started_at >= ?`, now, userID, ms(since)).Scan(&u.Sandboxes, &totalMS)
	if err != nil {
		return Usage{}, err
	}
	u.SandboxMinutes = float64(totalMS.Int64) / 60000

	rows, err := s.db.Query(`SELECT sandbox_id, template, started_at, ended_at, end_reason FROM sandbox_sessions
		WHERE user_id = ? ORDER BY started_at DESC LIMIT 20`, userID)
	if err != nil {
		return Usage{}, err
	}
	defer rows.Close()
	u.Recent = []SandboxSession{}
	for rows.Next() {
		var ss SandboxSession
		var started int64
		var ended sql.NullInt64
		if err := rows.Scan(&ss.SandboxID, &ss.Template, &started, &ended, &ss.EndReason); err != nil {
			return Usage{}, err
		}
		ss.StartedAt, ss.EndedAt = fromMS(started), fromNullMS(ended)
		u.Recent = append(u.Recent, ss)
	}
	return u, rows.Err()
}
