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
	RegistrationApproved = "approved"
)

// Registration is an agent that registered: waiting, rejected, or approved and
// possibly not yet collected.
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
	HostID      string // set when approved
	Issued      []byte // the certificate issued when approved
}

const registrationColumns = `id, fingerprint, certificate, hostname, address, version, status, created_at, last_seen, host_id, issued`

func scanRegistration(row interface{ Scan(...any) error }) (Registration, error) {
	var r Registration
	var created, seen int64
	err := row.Scan(&r.ID, &r.Fingerprint, &r.Certificate, &r.Hostname, &r.Address, &r.Version, &r.Status, &created, &seen, &r.HostID, &r.Issued)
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
	row := s.db.QueryRowContext(ctx, `INSERT INTO registrations
		(id, fingerprint, certificate, hostname, address, version, status, created_at, last_seen)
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

// Registration returns one by ID.
func (s *Store) Registration(ctx context.Context, id string) (Registration, error) {
	return scanRegistration(s.db.QueryRowContext(ctx, `SELECT `+registrationColumns+` FROM registrations WHERE id = ?`, id))
}

// Registrations lists those not approved, oldest first.
func (s *Store) Registrations(ctx context.Context) (out []Registration, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+registrationColumns+` FROM registrations WHERE status != ? ORDER BY created_at, id`,
		RegistrationApproved)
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
	_, err := s.db.ExecContext(ctx, `DELETE FROM registrations WHERE status != ?`, RegistrationApproved)
	return err
}

// RejectRegistration turns a pending registration down.
func (s *Store) RejectRegistration(ctx context.Context, id string) error {
	return s.one(ctx, `UPDATE registrations SET status = ? WHERE id = ? AND status = ?`,
		RegistrationRejected, id, RegistrationPending)
}

// ForgetRegistration deletes one that is not approved, so its agent can ask
// again.
func (s *Store) ForgetRegistration(ctx context.Context, id string) error {
	return s.one(ctx, `DELETE FROM registrations WHERE id = ? AND status != ?`, id, RegistrationApproved)
}

// one runs a statement that must change exactly one row.
func (s *Store) one(ctx context.Context, query string, args ...any) error {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(ErrNotFound, err)
	}
	return nil
}
