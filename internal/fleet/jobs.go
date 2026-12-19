package fleet

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/voidgrid/voidgrid-stack/internal/outbuf"
	"github.com/voidgrid/voidgrid-stack/internal/proto/agentpb"
	"github.com/voidgrid/voidgrid-stack/internal/stacks"
	"github.com/voidgrid/voidgrid-stack/internal/store"
)

const (
	// storedOutput is how much of a job's output is kept in the database.
	storedOutput = 256 << 10
	liveOutput   = 1 << 20
	retry        = 5 * time.Second
	// giveUpAfter is how long an agent may stay unreachable before a job it was
	// running is written off.
	giveUpAfter = 30 * time.Minute
)

// Errors from starting a job.
var (
	ErrBusy    = errors.New("a job is already running for this stack")
	ErrNoStack = errors.New("that host has no such stack in its stack directories")
	ErrInvalid = errors.New("invalid request")
	ErrNoHost  = errors.New("no such host")
	ErrAgent   = errors.New("the agent could not be reached")
	// ErrChanged is a request made on what was reviewed, when that is no longer
	// what is there: a file that changed, or a plan that is not the same.
	ErrChanged = errors.New("out of date")
	// ErrConfirm is an apply that has a warning the caller has not confirmed.
	ErrConfirm = errors.New("confirmation needed")
)

var protoActions = map[stacks.Action]agentpb.Action{
	stacks.ActionUp:       agentpb.Action_ACTION_UP,
	stacks.ActionDown:     agentpb.Action_ACTION_DOWN,
	stacks.ActionStop:     agentpb.Action_ACTION_STOP,
	stacks.ActionStart:    agentpb.Action_ACTION_START,
	stacks.ActionRestart:  agentpb.Action_ACTION_RESTART,
	stacks.ActionPull:     agentpb.Action_ACTION_PULL,
	stacks.ActionRedeploy: agentpb.Action_ACTION_REDEPLOY,
	stacks.ActionApply:    agentpb.Action_ACTION_APPLY,
	stacks.ActionUpdate:   agentpb.Action_ACTION_UPDATE,
	stacks.ActionRollback: agentpb.Action_ACTION_ROLLBACK,
}

// JobRequest is an action on a stack, named as it was listed.
type JobRequest struct {
	HostID  string
	Project string
	Dir     string
	Action  stacks.Action
	Service string
	Actor   string
	// Plan and Confirmed are for an apply: what was reviewed, and whether its
	// warnings were confirmed.
	Plan      string
	Confirmed bool
	// UseTag is for an update: take the newer tag, editing the compose file.
	UseTag bool
}

// StartJob has the host's agent run the action, and follows the job until it
// ends, whether or not anyone is watching.
func (f *Fleet) StartJob(ctx context.Context, req JobRequest) (store.Job, error) {
	action, ok := protoActions[req.Action]
	if !ok {
		return store.Job{}, fmt.Errorf("%w: unknown action %q", ErrInvalid, req.Action)
	}
	h, err := f.db.Host(ctx, req.HostID)
	if errors.Is(err, store.ErrNotFound) {
		return store.Job{}, ErrNoHost
	}
	if err != nil {
		return store.Job{}, err
	}
	profiles, err := f.db.StackProfiles(ctx, h.ID)
	if err != nil {
		return store.Job{}, err
	}

	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var presented []byte
	conn, err := f.dial(h, &presented)
	if err != nil {
		return store.Job{}, err
	}
	defer func() {
		if err := conn.Close(); err != nil {
			slog.Debug("close the connection to a host", "err", err)
		}
	}()
	res, err := agentpb.NewAgentClient(conn).StartJob(callCtx, &agentpb.StartJobRequest{
		Project: req.Project, Dir: req.Dir, Action: action, Service: req.Service,
		Profiles: profiles[[2]string{req.Dir, req.Project}], Plan: req.Plan, Confirmed: req.Confirmed, UseTag: req.UseTag,
	})
	switch status.Code(err) {
	case codes.OK:
	case codes.Aborted:
		return store.Job{}, ErrBusy
	case codes.FailedPrecondition:
		return store.Job{}, fmt.Errorf("%w: %s", ErrChanged, status.Convert(err).Message())
	case codes.NotFound:
		return store.Job{}, ErrNoStack
	case codes.InvalidArgument:
		return store.Job{}, fmt.Errorf("%w: %s", ErrInvalid, status.Convert(err).Message())
	default:
		return store.Job{}, fmt.Errorf("%w: %s", ErrAgent, status.Convert(err).Message())
	}

	id, err := newID()
	if err != nil {
		return store.Job{}, err
	}
	job := store.Job{
		ID: id, HostID: h.ID, HostName: h.Name, Project: req.Project, Dir: req.Dir, Service: req.Service,
		Action: string(req.Action), Actor: req.Actor, AgentJob: res.GetJobId(),
	}
	if err := f.db.AddJob(ctx, job); err != nil {
		return store.Job{}, fmt.Errorf("record the job (it is running on the host): %w", err)
	}
	f.forgetUpdates(h.ID, req.Dir, req.Project) // the images are about to change
	f.follow(job)
	return f.db.Job(ctx, id)
}

func newID() (string, error) {
	b := make([]byte, 8)
	_, err := rand.Read(b)
	return hex.EncodeToString(b), err
}

// follow reads a job's output in the background until it ends.
func (f *Fleet) follow(j store.Job) {
	out := outbuf.New(liveOutput)
	f.mu.Lock()
	if _, following := f.live[j.ID]; following {
		f.mu.Unlock()
		return
	}
	f.live[j.ID] = out
	f.mu.Unlock()
	f.wg.Go(func() { f.followLoop(j, out) })
}

// result is how a job ended.
type result struct {
	status string
	exit   int
	err    string
}

func (f *Fleet) followLoop(j store.Job, out *outbuf.Buffer) {
	var offset int64
	var failingSince time.Time
	for f.base.Err() == nil {
		end, err := f.watch(j, &offset, out, func() { failingSince = time.Time{} })
		switch {
		case end != nil:
			f.finish(j, out, *end)
			return
		case status.Code(err) == codes.NotFound:
			f.finish(j, out, result{store.JobLost, 0, "the agent does not know this job any more: it was restarted"})
			return
		case errors.Is(err, store.ErrNotFound):
			f.finish(j, out, result{store.JobLost, 0, "the host was removed"})
			return
		case f.base.Err() != nil:
			return // shutting down: it is followed again at the next start
		}
		if failingSince.IsZero() {
			failingSince = time.Now()
		}
		if time.Since(failingSince) > giveUpAfter {
			f.finish(j, out, result{store.JobLost, 0, "the agent could not be reached: " + err.Error()})
			return
		}
		select {
		case <-f.base.Done():
		case <-time.After(retry):
		}
	}
}

// watch streams the job's output into out. It returns how the job ended, or why
// it could not be followed.
func (f *Fleet) watch(j store.Job, offset *int64, out *outbuf.Buffer, progressed func()) (*result, error) {
	h, err := f.db.Host(f.base, j.HostID)
	if err != nil {
		return nil, err
	}
	var presented []byte
	conn, err := f.dial(h, &presented)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := conn.Close(); err != nil {
			slog.Debug("close the connection to a host", "err", err)
		}
	}()
	stream, err := agentpb.NewAgentClient(conn).WatchJob(f.base, &agentpb.WatchJobRequest{JobId: j.AgentJob, FromOffset: *offset})
	if err != nil {
		return nil, err
	}
	for {
		ev, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil, errors.New("the agent ended the stream before the job finished")
		}
		if err != nil {
			return nil, err
		}
		progressed()
		if ev.GetDone() {
			end := result{status: store.JobSucceeded, exit: int(ev.GetExitCode()), err: ev.GetError()}
			if end.exit != 0 || end.err != "" {
				end.status = store.JobFailed
			}
			return &end, nil
		}
		if _, err := out.Write(ev.GetData()); err != nil {
			return nil, err
		}
		*offset = ev.GetOffset() + int64(len(ev.GetData()))
	}
}

// finish records the end of a job and refreshes its host's stacks, which it
// has just changed.
func (f *Fleet) finish(j store.Job, out *outbuf.Buffer, end result) {
	// The database first, so a reader that no longer finds the live output
	// finds it there.
	ctx := context.WithoutCancel(f.base)
	if err := f.db.FinishJob(ctx, j.ID, end.status, end.exit, end.err, out.Tail(storedOutput)); err != nil {
		slog.Error("record the end of a job", "job", j.ID, "err", err)
	}
	f.mu.Lock()
	delete(f.live, j.ID)
	f.mu.Unlock()
	slog.Info("job ended", "job", j.ID, "stack", j.Project, "status", end.status, "exit", end.exit)
	if h, err := f.db.Host(ctx, j.HostID); err == nil && f.base.Err() == nil {
		f.list(f.base, h)
		f.recheck(FileRef{HostID: j.HostID, Project: j.Project, Dir: j.Dir})
	}
}

// resume follows the jobs a restart interrupted.
func (f *Fleet) resume(ctx context.Context) {
	jobs, err := f.db.RunningJobs(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("list running jobs", "err", err)
		}
		return
	}
	for _, j := range jobs {
		f.follow(j)
	}
}

// Output returns the job and its output from position from, and the position to
// ask from next. While the job runs the positions are those of the live output.
func (f *Fleet) Output(ctx context.Context, id string, from int64) (store.Job, string, int64, error) {
	job, err := f.db.Job(ctx, id)
	if err != nil {
		return job, "", 0, err
	}
	f.mu.Lock()
	live := f.live[id]
	f.mu.Unlock()
	if live != nil {
		var sb strings.Builder
		for {
			data, next, _ := live.Read(from, 64<<10)
			if len(data) == 0 {
				return job, sb.String(), max(from, next), nil
			}
			sb.Write(data)
			from = next
		}
	}
	if job, err = f.db.Job(ctx, id); err != nil { // it may have ended meanwhile
		return job, "", 0, err
	}
	out := job.Output
	next := int64(len(out))
	if from >= next {
		return job, "", max(from, next), nil
	}
	return job, strings.ToValidUTF8(string(out[from:]), "\ufffd"), next, nil
}
