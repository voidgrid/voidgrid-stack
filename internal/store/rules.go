package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/voidgrid/voidgrid-stack/internal/rules"
)

const rulesSeeded = "rules_seeded"

// SeedRules saves the rules that come with the program, once: a rule the user
// deletes stays deleted.
func (s *Store) SeedRules(ctx context.Context, defaults []rules.Rule) error {
	if done, err := s.Setting(ctx, rulesSeeded); err != nil || done != "" {
		return err
	}
	for _, r := range defaults {
		if err := s.PutRule(ctx, r); err != nil {
			return err
		}
	}
	return s.SetSetting(ctx, rulesSeeded, "1")
}

// RestoreRules sets the rules that come with the program back to what they were
// made as, and adds those that were deleted. The user's own rules stay.
func (s *Store) RestoreRules(ctx context.Context, defaults []rules.Rule) error {
	for _, r := range defaults {
		if err := s.PutRule(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

// Rules returns every rule, in the order they were made.
func (s *Store) Rules(ctx context.Context) ([]rules.Rule, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, title, scope, "check", message, enabled, builtin FROM rules ORDER BY position, id`)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	var out []rules.Rule
	for rows.Next() {
		var r rules.Rule
		var scope string
		var enabled, builtin int
		if err := rows.Scan(&r.ID, &r.Title, &scope, &r.Check, &r.Message, &enabled, &builtin); err != nil {
			return nil, err
		}
		r.Scope, r.Enabled, r.Builtin = rules.Scope(scope), enabled != 0, builtin != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

func flag(b bool) int {
	if b {
		return 1
	}
	return 0
}

// PutRule creates the rule, or replaces the one with its ID, which keeps its
// place in the order.
func (s *Store) PutRule(ctx context.Context, r rules.Rule) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO rules (id, title, scope, "check", message, enabled, builtin, position)
		VALUES (?, ?, ?, ?, ?, ?, ?, (SELECT coalesce(max(position), 0) + 1 FROM rules))
		ON CONFLICT (id) DO UPDATE SET title = excluded.title, scope = excluded.scope, "check" = excluded."check",
		message = excluded.message, enabled = excluded.enabled, builtin = excluded.builtin`,
		r.ID, r.Title, string(r.Scope), r.Check, r.Message, flag(r.Enabled), flag(r.Builtin))
	return err
}

// DeleteRule removes a rule, and the waivers that named it.
func (s *Store) DeleteRule(ctx context.Context, id string) error {
	if err := s.one(ctx, `DELETE FROM rules WHERE id = ?`, id); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM waivers WHERE rule_id = ?`, id)
	return err
}

// Waiver is a place where a rule is broken on purpose.
type Waiver struct {
	ID        string
	HostID    string
	Dir       string
	Project   string
	Rule      string
	Service   string // empty for the whole stack
	Reason    string
	Actor     string
	CreatedAt time.Time
	ExpiresAt time.Time // zero for never
}

// Expired reports whether the waiver has run out by now.
func (w Waiver) Expired(now time.Time) bool { return !w.ExpiresAt.IsZero() && !now.Before(w.ExpiresAt) }

const waiverColumns = `id, host_id, dir, project, rule_id, service, reason, actor, created_at, expires_at`

func scanWaiver(row interface{ Scan(...any) error }) (Waiver, error) {
	var w Waiver
	var created, expires int64
	err := row.Scan(&w.ID, &w.HostID, &w.Dir, &w.Project, &w.Rule, &w.Service, &w.Reason, &w.Actor, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return w, ErrNotFound
	}
	w.CreatedAt = time.Unix(created, 0)
	if expires > 0 {
		w.ExpiresAt = time.Unix(expires, 0)
	}
	return w, err
}

// Waivers returns the waivers of a host's stacks, newest first.
func (s *Store) Waivers(ctx context.Context, hostID string) (out []Waiver, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+waiverColumns+` FROM waivers WHERE host_id = ? ORDER BY created_at DESC, id`, hostID)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		w, err := scanWaiver(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// AddWaiver saves the waiver. One for the same rule, stack and service is
// replaced, so a reason or an expiry is changed by waiving again. The rule must
// exist.
func (s *Store) AddWaiver(ctx context.Context, w Waiver) error {
	var one int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM rules WHERE id = ?`, w.Rule).Scan(&one); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	var expires int64
	if !w.ExpiresAt.IsZero() {
		expires = w.ExpiresAt.Unix()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO waivers (`+waiverColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (host_id, dir, project, rule_id, service) DO UPDATE SET reason = excluded.reason, actor = excluded.actor,
		created_at = excluded.created_at, expires_at = excluded.expires_at`,
		w.ID, w.HostID, w.Dir, w.Project, w.Rule, w.Service, w.Reason, w.Actor, w.CreatedAt.Unix(), expires)
	return err
}

// Waiver returns one waiver.
func (s *Store) Waiver(ctx context.Context, id string) (Waiver, error) {
	return scanWaiver(s.db.QueryRowContext(ctx, `SELECT `+waiverColumns+` FROM waivers WHERE id = ?`, id))
}

// DeleteWaiver removes a waiver.
func (s *Store) DeleteWaiver(ctx context.Context, id string) error {
	return s.one(ctx, `DELETE FROM waivers WHERE id = ?`, id)
}
