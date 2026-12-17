package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Registration states.
const (
	RegistrationPending  = "pending"
	RegistrationRejected = "rejected"
)

// Registration is an agent waiting to be approved, or rejected.
type Registration struct {
	ID          string
	Fingerprint string
	Certificate []byte
	Hostname    string
	Address     string
	Version     string
	Status      string
	CreatedAt   time.Time
	LastSeen    time.Time
}

const registrationColumns = `id, fingerprint, certificate, hostname, address, version, status, created_at, last_seen`

func scanRegistration(row interface{ Scan(...any) error }) (Registration, error) {
	var r Registration
	var created, seen int64
	err := row.Scan(&r.ID, &r.Fingerprint, &r.Certificate, &r.Hostname, &r.Address, &r.Version, &r.Status, &created, &seen)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	r.CreatedAt, r.LastSeen = time.Unix(created, 0), time.Unix(seen, 0)
	return r, err
}

// AddRegistration records a new pending registration, or updates what the
// agent with that certificate reports about itself. It returns the row and
// whether it is new.
func (s *Store) AddRegistration(ctx context.Context, r Registration) (Registration, bool, error) {
	now := time.Now().Unix()
	row := s.db.QueryRowContext(ctx, `INSERT INTO registrations (`+registrationColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (fingerprint) DO UPDATE SET hostname = excluded.hostname, address = excluded.address,
			version = excluded.version, last_seen = excluded.last_seen
		RETURNING `+registrationColumns,
		r.ID, r.Fingerprint, r.Certificate, r.Hostname, r.Address, r.Version, RegistrationPending, now, now)
	out, err := scanRegistration(row)
	return out, out.ID == r.ID, err
}

// SeenRegistration records that the agent asked about its registration and
// returns it.
func (s *Store) SeenRegistration(ctx context.Context, fingerprint string) (Registration, error) {
	return scanRegistration(s.db.QueryRowContext(ctx,
		`UPDATE registrations SET last_seen = ? WHERE fingerprint = ? RETURNING `+registrationColumns,
		time.Now().Unix(), fingerprint))
}

// Registrations lists them, oldest first.
func (s *Store) Registrations(ctx context.Context) (out []Registration, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+registrationColumns+` FROM registrations ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		r, err := scanRegistration(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteRegistrations drops every registration that is not approved.
func (s *Store) DeleteRegistrations(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM registrations`)
	return err
}
