package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// ErrNotFound means there is no such row.
var ErrNotFound = errors.New("not found")

// ErrExists means a row with that name, or that state, is already there.
var ErrExists = errors.New("already exists")

// maxAudit bounds the audit log, which failed sign-ins can add to.
const maxAudit = 10000

// Setting returns the value saved under key, or "" if there is none.
func (s *Store) Setting(ctx context.Context, key string) (string, error) {
	var value string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return value, err
}

// SetSetting saves value under key.
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// Session is a signed-in browser.
type Session struct {
	Identity string
	Via      string
}

// AddSession records a session and drops the expired ones.
func (s *Store) AddSession(ctx context.Context, hash string, session Session, expires time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, time.Now().Unix()); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO sessions (token_hash, identity, via, expires_at) VALUES (?, ?, ?, ?)`,
		hash, session.Identity, session.Via, expires.Unix())
	return err
}

// Session returns the unexpired session with that hash.
func (s *Store) Session(ctx context.Context, hash string) (Session, error) {
	var out Session
	err := s.db.QueryRowContext(ctx, `SELECT identity, via FROM sessions WHERE token_hash = ? AND expires_at > ?`,
		hash, time.Now().Unix()).Scan(&out.Identity, &out.Via)
	if errors.Is(err, sql.ErrNoRows) {
		return out, ErrNotFound
	}
	return out, err
}

// DeleteSession ends one session.
func (s *Store) DeleteSession(ctx context.Context, hash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, hash)
	return err
}

// ReplaceRecoveryCodes drops every code and saves the new hashes. It also ends
// the sessions the old codes started. With onlyFirst it does nothing but return
// ErrExists when codes are already there.
func (s *Store) ReplaceRecoveryCodes(ctx context.Context, hashes []string, onlyFirst bool) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if rollback := tx.Rollback(); rollback != nil && !errors.Is(rollback, sql.ErrTxDone) {
			err = errors.Join(err, rollback)
		}
	}()
	if onlyFirst {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM recovery_codes`).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrExists
		}
	}
	for _, stmt := range []string{`DELETE FROM recovery_codes`, `DELETE FROM sessions WHERE via = 'recovery'`} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	for _, h := range hashes {
		if _, err := tx.ExecContext(ctx, `INSERT INTO recovery_codes (hash) VALUES (?)`, h); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UseRecoveryCode marks an unused code as used. It reports false for a code
// that is unknown or already used.
func (s *Store) UseRecoveryCode(ctx context.Context, hash string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE recovery_codes SET used_at = ? WHERE hash = ? AND used_at IS NULL`,
		time.Now().Unix(), hash)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// RecoveryCodes reports how many codes there are and how many are unused.
func (s *Store) RecoveryCodes(ctx context.Context) (total, unused int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT count(*), count(*) - count(used_at) FROM recovery_codes`).Scan(&total, &unused)
	return total, unused, err
}

// ResetAccess removes every recovery code and session, so setup can run again.
func (s *Store) ResetAccess(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM recovery_codes`); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions`)
	return err
}

// Token is an API token, without its secret.
type Token struct {
	ID         int64
	Name       string
	Scopes     []string
	CreatedAt  time.Time
	LastUsedAt time.Time // zero if never used
}

// AddToken saves a token's hash. Names are unique.
func (s *Store) AddToken(ctx context.Context, name, hash string, scopes []string) (Token, error) {
	now := time.Now()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO api_tokens (name, token_hash, scopes, created_at) VALUES (?, ?, ?, ?) ON CONFLICT (name) DO NOTHING`,
		name, hash, strings.Join(scopes, ","), now.Unix())
	if err != nil {
		return Token{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return Token{}, errors.Join(ErrExists, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Token{}, err
	}
	return Token{ID: id, Name: name, Scopes: scopes, CreatedAt: time.Unix(now.Unix(), 0)}, nil
}

// UseToken returns the token with that hash and records that it was used.
func (s *Store) UseToken(ctx context.Context, hash string) (Token, error) {
	var t Token
	var scopes string
	err := s.db.QueryRowContext(ctx, `UPDATE api_tokens SET last_used_at = ? WHERE token_hash = ? RETURNING id, name, scopes`,
		time.Now().Unix(), hash).Scan(&t.ID, &t.Name, &scopes)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	t.Scopes = strings.Split(scopes, ",")
	return t, err
}

// Tokens lists the API tokens by name.
func (s *Store) Tokens(ctx context.Context) (out []Token, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, scopes, created_at, last_used_at FROM api_tokens ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var t Token
		var scopes string
		var created int64
		var used sql.NullInt64
		if err := rows.Scan(&t.ID, &t.Name, &scopes, &created, &used); err != nil {
			return nil, err
		}
		t.Scopes, t.CreatedAt = strings.Split(scopes, ","), time.Unix(created, 0)
		if used.Valid {
			t.LastUsedAt = time.Unix(used.Int64, 0)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DeleteToken revokes a token and returns its name.
func (s *Store) DeleteToken(ctx context.Context, id int64) (string, error) {
	var name string
	err := s.db.QueryRowContext(ctx, `DELETE FROM api_tokens WHERE id = ? RETURNING name`, id).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return name, err
}

// Event is one line of the audit log.
type Event struct {
	At     time.Time
	Actor  string
	Action string
	Detail string
	Source string
}

// AddEvent appends to the audit log, keeping the newest maxAudit lines.
func (s *Store) AddEvent(ctx context.Context, e Event) error {
	res, err := s.db.ExecContext(ctx, `INSERT INTO audit (at, actor, action, detail, source) VALUES (?, ?, ?, ?, ?)`,
		time.Now().Unix(), e.Actor, e.Action, e.Detail, e.Source)
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM audit WHERE id <= ?`, id-maxAudit)
	return err
}

// Events returns the newest limit lines of the audit log.
func (s *Store) Events(ctx context.Context, limit int) (out []Event, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT at, actor, action, detail, source FROM audit ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var e Event
		var at int64
		if err := rows.Scan(&at, &e.Actor, &e.Action, &e.Detail, &e.Source); err != nil {
			return nil, err
		}
		e.At = time.Unix(at, 0)
		out = append(out, e)
	}
	return out, rows.Err()
}
