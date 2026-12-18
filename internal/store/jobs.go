package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Job states.
const (
	JobRunning   = "running"
	JobSucceeded = "succeeded"
	JobFailed    = "failed"
	JobLost      = "lost" // the agent no longer knows the job
)

// keepJobs is how many jobs are kept.
const keepJobs = 200

// Job is an action done to a stack.
type Job struct {
	ID         string
	HostID     string
	HostName   string
	Project    string
	Dir        string
	Service    string
	Action     string
	Actor      string
	AgentJob   string
	Status     string
	ExitCode   int
	Error      string
	StartedAt  time.Time
	FinishedAt time.Time // zero while running
	Output     []byte
}

const jobColumns = `id, host_id, host_name, project, dir, service, action, actor, agent_job, status, exit_code, error, started_at, finished_at, output`

func scanJob(row interface{ Scan(...any) error }) (Job, error) {
	var j Job
	var started, finished int64
	err := row.Scan(&j.ID, &j.HostID, &j.HostName, &j.Project, &j.Dir, &j.Service, &j.Action, &j.Actor, &j.AgentJob,
		&j.Status, &j.ExitCode, &j.Error, &started, &finished, &j.Output)
	if errors.Is(err, sql.ErrNoRows) {
		return j, ErrNotFound
	}
	j.StartedAt = time.Unix(started, 0)
	if finished > 0 {
		j.FinishedAt = time.Unix(finished, 0)
	}
	return j, err
}

// AddJob records a job that has started, and drops the oldest finished ones.
func (s *Store) AddJob(ctx context.Context, j Job) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO jobs
		(id, host_id, host_name, project, dir, service, action, actor, agent_job, status, started_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		j.ID, j.HostID, j.HostName, j.Project, j.Dir, j.Service, j.Action, j.Actor, j.AgentJob, JobRunning, time.Now().Unix()); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM jobs WHERE status != ? AND id NOT IN
		(SELECT id FROM jobs ORDER BY started_at DESC, id DESC LIMIT ?)`, JobRunning, keepJobs)
	return err
}

// FinishJob records how a job ended.
func (s *Store) FinishJob(ctx context.Context, id, status string, exit int, failure string, output []byte) error {
	if output == nil {
		output = []byte{} // an empty value must not be stored as NULL
	}
	return s.one(ctx, `UPDATE jobs SET status = ?, exit_code = ?, error = ?, finished_at = ?, output = ? WHERE id = ? AND status = ?`,
		status, exit, failure, time.Now().Unix(), output, id, JobRunning)
}

// Job returns one job.
func (s *Store) Job(ctx context.Context, id string) (Job, error) {
	return scanJob(s.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE id = ?`, id))
}

// Jobs lists the newest first, without their output.
func (s *Store) Jobs(ctx context.Context, limit int) (out []Job, err error) {
	return s.jobs(ctx, `SELECT `+strings.Replace(jobColumns, "output", "x''", 1)+` FROM jobs ORDER BY started_at DESC, id DESC LIMIT ?`, limit)
}

// RunningJobs lists those that have not ended.
func (s *Store) RunningJobs(ctx context.Context) ([]Job, error) {
	return s.jobs(ctx, `SELECT `+strings.Replace(jobColumns, "output", "x''", 1)+` FROM jobs WHERE status = ? ORDER BY started_at`, JobRunning)
}

func (s *Store) jobs(ctx context.Context, query string, arg any) (out []Job, err error) {
	rows, err := s.db.QueryContext(ctx, query, arg)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// StackProfiles returns the profiles chosen for each stack of a host, by
// directory and project.
func (s *Store) StackProfiles(ctx context.Context, hostID string) (out map[[2]string][]string, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT dir, project, profiles FROM stack_settings WHERE host_id = ?`, hostID)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	out = map[[2]string][]string{}
	for rows.Next() {
		var dir, project, profiles string
		if err := rows.Scan(&dir, &project, &profiles); err != nil {
			return nil, err
		}
		out[[2]string{dir, project}] = strings.Split(profiles, ",")
	}
	return out, rows.Err()
}

// SetStackProfiles chooses the profiles for a stack; none removes the setting.
func (s *Store) SetStackProfiles(ctx context.Context, hostID, dir, project string, profiles []string) error {
	if len(profiles) == 0 {
		_, err := s.db.ExecContext(ctx, `DELETE FROM stack_settings WHERE host_id = ? AND dir = ? AND project = ?`, hostID, dir, project)
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO stack_settings (host_id, dir, project, profiles) VALUES (?, ?, ?, ?)
		ON CONFLICT (host_id, dir, project) DO UPDATE SET profiles = excluded.profiles`,
		hostID, dir, project, strings.Join(profiles, ","))
	return err
}
