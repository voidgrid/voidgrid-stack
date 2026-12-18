package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Host is an approved agent.
type Host struct {
	ID              string
	Name            string
	Address         string
	Hostname        string
	Certificate     []byte
	NextCertificate []byte
	EnrolledAt      time.Time
	LastSeen        time.Time // zero if never reached
	LastError       string
	Info            string
}

const hostColumns = `id, name, address, hostname, certificate, next_certificate, enrolled_at, last_seen, last_error, info`

func scanHost(row interface{ Scan(...any) error }) (Host, error) {
	var h Host
	var enrolled, seen int64
	err := row.Scan(&h.ID, &h.Name, &h.Address, &h.Hostname, &h.Certificate, &h.NextCertificate, &enrolled, &seen, &h.LastError, &h.Info)
	if errors.Is(err, sql.ErrNoRows) {
		return h, ErrNotFound
	}
	h.EnrolledAt = time.Unix(enrolled, 0)
	if seen > 0 {
		h.LastSeen = time.Unix(seen, 0)
	}
	return h, err
}

// Host returns one host.
func (s *Store) Host(ctx context.Context, id string) (Host, error) {
	return scanHost(s.db.QueryRowContext(ctx, `SELECT `+hostColumns+` FROM hosts WHERE id = ?`, id))
}

// Hosts lists them by name.
func (s *Store) Hosts(ctx context.Context) (out []Host, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+hostColumns+` FROM hosts ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		h, err := scanHost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// taken turns a broken uniqueness rule into ErrExists.
func taken(err error) error {
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed") {
		return ErrExists
	}
	return err
}

// Approve marks a pending registration approved with the certificate issued
// for it, and adds its host. With replace set, the host that already has h.ID
// keeps its name and gets the new agent.
func (s *Store) Approve(ctx context.Context, registrationID string, h Host, replace bool) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if rollback := tx.Rollback(); rollback != nil && !errors.Is(rollback, sql.ErrTxDone) {
			err = errors.Join(err, rollback)
		}
	}()
	if replace {
		// The agent being replaced loses its registration, and its
		// certificates stop being accepted.
		if _, err := tx.ExecContext(ctx, `DELETE FROM registrations WHERE host_id = ?`, h.ID); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE hosts SET address = ?, hostname = ?, certificate = ?, next_certificate = NULL,
			last_seen = 0, last_error = '', info = '' WHERE id = ?`, h.Address, h.Hostname, h.Certificate, h.ID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errors.Join(ErrNotFound, err)
		}
	} else if _, err := tx.ExecContext(ctx, `INSERT INTO hosts (id, name, address, hostname, certificate, enrolled_at)
		VALUES (?, ?, ?, ?, ?, ?)`, h.ID, h.Name, h.Address, h.Hostname, h.Certificate, time.Now().Unix()); err != nil {
		return taken(err)
	}
	res, err := tx.ExecContext(ctx, `UPDATE registrations SET status = ?, host_id = ?, issued = ? WHERE id = ? AND status = ?`,
		RegistrationApproved, h.ID, h.Certificate, registrationID, RegistrationPending)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(ErrNotFound, err)
	}
	return tx.Commit()
}

// EditHost changes a host's name and address.
func (s *Store) EditHost(ctx context.Context, id, name, address string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE hosts SET name = ?, address = ? WHERE id = ?`, name, address, id)
	if err != nil {
		return taken(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(ErrNotFound, err)
	}
	return nil
}

// DeleteHost forgets a host and returns its name.
func (s *Store) DeleteHost(ctx context.Context, id string) (string, error) {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM registrations WHERE host_id = ?`, id); err != nil {
		return "", err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM stack_settings WHERE host_id = ?`, id); err != nil {
		return "", err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM waivers WHERE host_id = ?`, id); err != nil {
		return "", err
	}
	var name string
	err := s.db.QueryRowContext(ctx, `DELETE FROM hosts WHERE id = ? RETURNING name`, id).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return name, err
}

// HostChecked records the result of reaching a host. A success gives info and
// an empty failure; a failure keeps what was last reported.
func (s *Store) HostChecked(ctx context.Context, id, info, failure string) error {
	if failure != "" {
		_, err := s.db.ExecContext(ctx, `UPDATE hosts SET last_error = ? WHERE id = ?`, failure, id)
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE hosts SET last_seen = ?, last_error = '', info = ? WHERE id = ?`,
		time.Now().Unix(), info, id)
	return err
}

// StartRenewal accepts next from the host as well as its current certificate.
func (s *Store) StartRenewal(ctx context.Context, id string, next []byte) error {
	_, err := s.db.ExecContext(ctx, `UPDATE hosts SET next_certificate = ? WHERE id = ?`, next, id)
	return err
}

// FinishRenewal makes cert the only certificate accepted from the host.
func (s *Store) FinishRenewal(ctx context.Context, id string, cert []byte) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE registrations SET issued = ? WHERE host_id = ?`, cert, id); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE hosts SET certificate = ?, next_certificate = NULL WHERE id = ?`, cert, id)
	return err
}
